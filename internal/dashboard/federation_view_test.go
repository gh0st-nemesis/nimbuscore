package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/admission"
	"github.com/gh0st-nemesis/nimbuscore/internal/apiserver"
	"github.com/gh0st-nemesis/nimbuscore/internal/dashboard"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

type fakeFederation struct{}

func (fakeFederation) Members(context.Context) ([]*v1.RemoteCluster, error) {
	return []*v1.RemoteCluster{{Name: "paris", ApiAddr: "10.1.0.5:7443"}}, nil
}

func (fakeFederation) Plans(context.Context) ([]*v1.FederatedDeployment, error) {
	return []*v1.FederatedDeployment{{
		Deployment: &v1.Deployment{Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"}},
		Placements: []*v1.FederatedPlacement{{Cluster: "paris", Replicas: 2}, {Cluster: "berlin", Replicas: 1}},
		Failover:   true,
		Clusters:   []*v1.FederatedClusterState{{Cluster: "paris", Reachable: true, Replicas: 3}, {Cluster: "berlin", Replicas: 1}},
		Message:    "failed over 1 replica(s) away from berlin",
	}}, nil
}

func newHandlerWith(t *testing.T, fed dashboard.FederationView) (http.Handler, v1.DeploymentServiceServer) {
	t.Helper()
	s := store.NewMemStore()
	deploySvc := apiserver.NewDeploymentService(s, admission.NewChain())
	h, err := dashboard.NewHandler(dashboard.Config{
		Nodes:         registry.New(s, "nodes", func() *v1.Node { return &v1.Node{} }),
		Pods:          registry.New(s, "pods", func() *v1.Pod { return &v1.Pod{} }),
		DeploymentSvc: deploySvc,
		Services:      apiserver.NewServiceService(s),
		Namespaces:    apiserver.NewNamespaceService(s),
		SecretSvc:     apiserver.NewSecretService(s),
		Federation:    fed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h, deploySvc
}

func TestFederationEndpoint(t *testing.T) {
	h, _ := newHandlerWith(t, fakeFederation{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/federation", nil))
	var got struct {
		Configured bool `json:"configured"`
		Members    []struct {
			Name string `json:"name"`
		} `json:"members"`
		Plans []struct {
			Name     string `json:"name"`
			Failover bool   `json:"failover"`
			Message  string `json:"message"`
			Clusters []struct {
				Cluster   string `json:"cluster"`
				Reachable bool   `json:"reachable"`
				Replicas  int32  `json:"replicas"`
			} `json:"clusters"`
		} `json:"plans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body)
	}
	if !got.Configured || len(got.Members) != 1 || len(got.Plans) != 1 {
		t.Fatalf("response = %+v", got)
	}
	cl := got.Plans[0].Clusters
	if len(cl) != 2 || cl[0].Replicas != 3 || !cl[0].Reachable || cl[1].Reachable {
		t.Fatalf("clusters = %+v", cl)
	}

	h, _ = newHandlerWith(t, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/federation", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Configured {
		t.Fatalf("without federation: %s", rec.Body)
	}
}

func TestCICDShowsRolloutState(t *testing.T) {
	h, svc := newHandlerWith(t, nil)
	ctx := context.Background()
	if _, err := svc.CreateDeployment(ctx, &v1.CreateDeploymentRequest{Deployment: &v1.Deployment{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.DeploymentSpec{Replicas: 1, Template: &v1.PodSpec{Containers: []*v1.Container{{Name: "web", Image: "nginx"}}}},
	}}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cicd", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got struct {
		Deployments []map[string]any `json:"deployments"`
	}
	json.Unmarshal(rec.Body.Bytes(), &got) //nolint:errcheck
	if len(got.Deployments) != 1 {
		t.Fatalf("deployments = %v", got.Deployments)
	}
	for _, k := range []string{"rolloutMessage", "rollbackCount", "rolling"} {
		if _, ok := got.Deployments[0][k]; !ok {
			t.Errorf("missing %q in %v", k, got.Deployments[0])
		}
	}
}
