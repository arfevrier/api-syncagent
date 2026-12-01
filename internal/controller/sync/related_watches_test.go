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

package sync

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"

	"github.com/kcp-dev/api-syncagent/internal/discovery"
	syncagentv1alpha1 "github.com/kcp-dev/api-syncagent/sdk/apis/syncagent/v1alpha1"

	kcpapisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	mccontroller "sigs.k8s.io/multicluster-runtime/pkg/controller"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcsource "sigs.k8s.io/multicluster-runtime/pkg/source"
)

// TestKcpRelatedWatchDiscoveryBeforeEngagement verifies that discovery errors fail setup
// retryably, and that later workspace engagements do not require another discovery lookup.
func TestKcpRelatedWatchDiscoveryBeforeEngagement(t *testing.T) {
	var available atomic.Bool
	var discoveryRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		discoveryRequests.Add(1)
		if r.URL.Path != "/virtual-workspace/clusters/*/apis/kcp.example.com/v1" {
			t.Errorf("Unexpected discovery path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if !available.Load() {
			http.Error(w, "discovery temporarily unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(&metav1.APIResourceList{
			GroupVersion: "kcp.example.com/v1",
			APIResources: []metav1.APIResource{{Name: "backupswithstatus", Kind: "BackupWithStatus"}},
		}); err != nil {
			t.Errorf("Failed to encode discovery response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	endpointSlice := &kcpapisv1alpha1.APIExportEndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "test-export"},
		Status: kcpapisv1alpha1.APIExportEndpointSliceStatus{
			APIExportEndpoints: []kcpapisv1alpha1.APIExportEndpoint{{URL: server.URL + "/virtual-workspace"}},
		},
	}
	scheme := runtime.NewScheme()
	if err := kcpapisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	client := fakectrlruntimeclient.NewClientBuilder().WithScheme(scheme).WithObjects(endpointSlice).Build()
	prober := discovery.NewResourceProber(&rest.Config{Host: server.URL}, client, endpointSlice.Name)
	pubRes := &syncagentv1alpha1.PublishedResource{
		Spec: syncagentv1alpha1.PublishedResourceSpec{
			Related: []syncagentv1alpha1.RelatedResourceSpec{{
				Origin:   syncagentv1alpha1.RelatedResourceOriginKcp,
				Group:    "kcp.example.com",
				Version:  "v1",
				Resource: "backupswithstatus",
				Watch: &syncagentv1alpha1.RelatedResourceWatch{
					ByOwner: &syncagentv1alpha1.RelatedResourceWatchByOwner{},
				},
			}},
		},
	}
	controller := &recordingWatchController{}
	dummy := &unstructured.Unstructured{}
	log := zap.NewNop().Sugar()

	if err := setupRelatedResourceWatches(t.Context(), controller, nil, prober, pubRes, dummy, dummy, log); err == nil {
		t.Fatal("Expected discovery failure during controller setup")
	}
	if len(controller.sources) != 0 {
		t.Fatal("A watch was registered despite failed discovery")
	}

	available.Store(true)
	if err := setupRelatedResourceWatches(t.Context(), controller, nil, prober, pubRes, dummy, dummy, log); err != nil {
		t.Fatalf("Setup did not recover when discovery became available: %v", err)
	}
	if len(controller.sources) != 1 {
		t.Fatalf("Expected one related-resource watch, got %d", len(controller.sources))
	}

	available.Store(false)
	requestsBeforeEngagement := discoveryRequests.Load()
	for _, name := range []multicluster.ClusterName{"existing-workspace", "new-workspace"} {
		// A nil cluster makes any attempted workspace RESTMapper lookup fail the test.
		if _, engage, err := controller.sources[0].ForCluster(name, nil); err != nil || !engage {
			t.Fatalf("Failed to prepare watch for workspace %q: engage=%v, error=%v", name, engage, err)
		}
	}
	if got := discoveryRequests.Load(); got != requestsBeforeEngagement {
		t.Errorf("Workspace engagement triggered discovery: requests increased from %d to %d", requestsBeforeEngagement, got)
	}
}

type recordingWatchController struct {
	mccontroller.Controller
	sources []mcsource.Source
}

func (c *recordingWatchController) MultiClusterWatch(src mcsource.Source) error {
	c.sources = append(c.sources, src)
	return nil
}
