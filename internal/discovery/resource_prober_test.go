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
	"sync/atomic"
	"testing"

	kcpapisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func serveResourceDiscovery(t *testing.T, w http.ResponseWriter, r *http.Request, kind string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	var response any
	switch r.URL.Path {
	case "/clusters/*/api":
		response = metav1.APIVersions{Versions: []string{}}
	case "/clusters/*/apis":
		response = metav1.APIGroupList{Groups: []metav1.APIGroup{{
			Name: "projected.example",
			Versions: []metav1.GroupVersionForDiscovery{{
				GroupVersion: "projected.example/v1", Version: "v1",
			}},
		}}}
	case "/clusters/*/apis/projected.example/v1":
		resources := []metav1.APIResource{}
		if kind != "" {
			resources = append(resources, metav1.APIResource{Name: "backups", Kind: kind})
		}
		response = metav1.APIResourceList{GroupVersion: "projected.example/v1", APIResources: resources}
	default:
		http.NotFound(w, r)
		return
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		t.Error(err)
	}
}

func newTestResourceProber(t *testing.T, endpoints []kcpapisv1alpha1.APIExportEndpoint) *ResourceProber {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := kcpapisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	endpointSlice := &kcpapisv1alpha1.APIExportEndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Status: kcpapisv1alpha1.APIExportEndpointSliceStatus{
			APIExportEndpoints: endpoints,
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(endpointSlice).Build()
	return NewResourceProber(&rest.Config{}, client, endpointSlice.Name)
}

func TestResolveGVK(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "projected.example", Version: "v1", Resource: "backups"}
	for _, tc := range []struct {
		name    string
		kinds   []string
		ready   bool
		wantErr string
	}{
		{name: "no endpoints"},
		{name: "projected Kind", kinds: []string{"Backup"}, ready: true},
		{name: "all endpoints ready", kinds: []string{"Backup", "Backup"}, ready: true},
		{name: "resource missing", kinds: []string{""}},
		{name: "resource missing on one endpoint", kinds: []string{"Backup", ""}},
		{name: "inconsistent Kinds", kinds: []string{"Backup", "OtherBackup"}, wantErr: "inconsistent resource Kinds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var endpoints []kcpapisv1alpha1.APIExportEndpoint
			for _, kind := range tc.kinds {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					serveResourceDiscovery(t, w, r, kind)
				}))
				t.Cleanup(server.Close)
				endpoints = append(endpoints, kcpapisv1alpha1.APIExportEndpoint{URL: server.URL})
			}
			prober := newTestResourceProber(t, endpoints)
			gvk, ready, err := prober.ResolveGVK(t.Context(), gvr)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if ready != tc.ready {
				t.Fatalf("ready = %v, want %v", ready, tc.ready)
			}
			wantGVK := schema.GroupVersionKind{}
			if tc.ready {
				wantGVK = schema.GroupVersionKind{Group: gvr.Group, Version: gvr.Version, Kind: "Backup"}
			}
			if gvk != wantGVK {
				t.Fatalf("GVK = %v, want %v", gvk, wantGVK)
			}
		})
	}
}

func TestResolveGVKRetry(t *testing.T) {
	var available atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "discovery unavailable", http.StatusServiceUnavailable)
			return
		}
		serveResourceDiscovery(t, w, r, "Backup")
	}))
	t.Cleanup(server.Close)
	prober := newTestResourceProber(t, []kcpapisv1alpha1.APIExportEndpoint{{URL: server.URL}})
	gvr := schema.GroupVersionResource{Group: "projected.example", Version: "v1", Resource: "backups"}
	if _, ready, err := prober.ResolveGVK(t.Context(), gvr); err == nil || ready {
		t.Fatalf("expected retryable discovery error, got ready = %v, error = %v", ready, err)
	}
	available.Store(true)
	gvk, ready, err := prober.ResolveGVK(t.Context(), gvr)
	if err != nil || !ready || gvk.Kind != "Backup" {
		t.Fatalf("retry: GVK = %v, ready = %v, error = %v", gvk, ready, err)
	}
}
