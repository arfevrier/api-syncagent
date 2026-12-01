/*
Copyright 2026 The KCP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package discovery

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	kcpapisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestResourceProberKindFor(t *testing.T) {
	projectedGVR := schema.GroupVersionResource{Group: "kcp.example.com", Version: "v1", Resource: "backupswithstatus"}
	tests := []struct {
		name       string
		gvr        schema.GroupVersionResource
		kinds      []string
		statusCode int
		wantKind   string
		wantError  string
	}{
		{
			name:     "projected Kind agrees across endpoints",
			gvr:      projectedGVR,
			kinds:    []string{"BackupWithStatus", "BackupWithStatus"},
			wantKind: "BackupWithStatus",
		},
		{
			name:     "core resource",
			gvr:      schema.GroupVersionResource{Version: "v1", Resource: "secrets"},
			kinds:    []string{"Secret"},
			wantKind: "Secret",
		},
		{
			name:      "endpoints not ready",
			gvr:       projectedGVR,
			wantError: "no virtual workspace endpoints available",
		},
		{
			name:      "resource missing from one endpoint",
			gvr:       projectedGVR,
			kinds:     []string{"BackupWithStatus", ""},
			wantError: "resource unavailable",
		},
		{
			name:      "endpoints disagree on Kind",
			gvr:       projectedGVR,
			kinds:     []string{"BackupWithStatus", "CronTabWithStatus"},
			wantError: "inconsistent Kinds",
		},
		{
			name:       "discovery unavailable",
			gvr:        projectedGVR,
			kinds:      []string{"BackupWithStatus"},
			statusCode: http.StatusInternalServerError,
			wantError:  "failed to discover resource",
		},
		{
			name:       "API version missing",
			gvr:        projectedGVR,
			kinds:      []string{"BackupWithStatus"},
			statusCode: http.StatusNotFound,
			wantError:  "failed to discover resource",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			endpointSlice := &kcpapisv1alpha1.APIExportEndpointSlice{
				ObjectMeta: metav1.ObjectMeta{Name: "test-export"},
			}
			for i, kind := range tt.kinds {
				endpointPath := "/first"
				if i == 1 {
					endpointPath = "/second"
				}
				endpointSlice.Status.APIExportEndpoints = append(endpointSlice.Status.APIExportEndpoints,
					kcpapisv1alpha1.APIExportEndpoint{URL: server.URL + endpointPath + "/"})

				apiPath := "/apis/" + tt.gvr.GroupVersion().String()
				if tt.gvr.Group == "" {
					apiPath = "/api/" + tt.gvr.Version
				}
				mux.HandleFunc(endpointPath+"/clusters/*"+apiPath, func(w http.ResponseWriter, _ *http.Request) {
					if tt.statusCode != 0 {
						http.Error(w, "discovery failed", tt.statusCode)
						return
					}
					resources := &metav1.APIResourceList{
						GroupVersion: tt.gvr.GroupVersion().String(),
					}
					if kind != "" {
						resources.APIResources = []metav1.APIResource{{Name: tt.gvr.Resource, Kind: kind}}
					}
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(resources); err != nil {
						t.Errorf("Failed to encode discovery response: %v", err)
					}
				})
			}

			scheme := runtime.NewScheme()
			if err := kcpapisv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			client := fakectrlruntimeclient.NewClientBuilder().WithScheme(scheme).WithObjects(endpointSlice).Build()
			prober := NewResourceProber(&rest.Config{Host: server.URL}, client, endpointSlice.Name)

			gvk, err := prober.KindFor(t.Context(), tt.gvr)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("Expected error containing %q, got %v", tt.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Failed to resolve Kind: %v", err)
			}
			if want := tt.gvr.GroupVersion().WithKind(tt.wantKind); gvk != want {
				t.Errorf("Expected GVK %v, got %v", want, gvk)
			}
		})
	}
}
