package apiserver

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/admission"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

// memberCluster is an in-process member: real Deployment and Pod
// services over their own store, reached through bufconn.
type memberCluster struct {
	store store.Store
	lis   *bufconn.Listener
}

func startMember(t *testing.T) *memberCluster {
	t.Helper()
	m := &memberCluster{store: store.NewMemStore(), lis: bufconn.Listen(1 << 20)}
	srv := grpc.NewServer()
	chain := admission.NewChain()
	v1.RegisterDeploymentServiceServer(srv, NewDeploymentService(m.store, chain))
	v1.RegisterPodServiceServer(srv, NewPodService(m.store, chain))
	go srv.Serve(m.lis) //nolint:errcheck
	t.Cleanup(srv.Stop)
	return m
}

func dialerFor(t *testing.T, members map[string]*memberCluster, dials *atomic.Int32) remoteDialer {
	return func(ctx context.Context, fm *v1.FederationMembership) (grpc.ClientConnInterface, func(), error) {
		dials.Add(1)
		if fm.GetJoinToken() != "good-token" {
			return nil, nil, errors.New("enrollment refused: bad join token")
		}
		m, ok := members[fm.GetApiAddr()]
		if !ok {
			return nil, nil, errors.New("unreachable")
		}
		conn, err := grpc.NewClient("passthrough:///"+fm.GetApiAddr(),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return m.lis.Dial() }),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, nil, err
		}
		return conn, func() { conn.Close() }, nil
	}
}

func TestFederationMembersPersistAndDeploymentsArePlaced(t *testing.T) {
	ctx := context.Background()
	paris, berlin := startMember(t), startMember(t)
	members := map[string]*memberCluster{"paris:7443": paris, "berlin:7443": berlin}
	var dials atomic.Int32
	hub := store.NewMemStore()
	svc := newFederationService(hub, dialerFor(t, members, &dials))

	if _, err := svc.RegisterCluster(ctx, &v1.RegisterClusterRequest{Name: "paris", ApiAddr: "paris:7443", JoinToken: "good-token"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterCluster(ctx, &v1.RegisterClusterRequest{Name: "berlin", ApiAddr: "berlin:7443", JoinToken: "good-token"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterCluster(ctx, &v1.RegisterClusterRequest{Name: "evil", ApiAddr: "paris:7443", JoinToken: "wrong"}); err == nil {
		t.Fatal("a cluster that refused enrollment was registered")
	}

	list, _ := svc.ListClusters(ctx, &v1.ListClustersRequest{})
	if len(list.GetItems()) != 2 {
		t.Fatalf("ListClusters = %v", list.GetItems())
	}

	d := &v1.Deployment{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.DeploymentSpec{Template: &v1.PodSpec{Containers: []*v1.Container{{Name: "web", Image: "nginx"}}}},
	}
	resp, err := svc.ApplyFederatedDeployment(ctx, &v1.ApplyFederatedDeploymentRequest{Deployment: d, Placements: []*v1.FederatedPlacement{
		{Cluster: "paris", Replicas: 3}, {Cluster: "berlin", Replicas: 1}, {Cluster: "tokyo", Replicas: 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	errsByCluster := map[string]string{}
	for _, r := range resp.GetResults() {
		errsByCluster[r.GetCluster()] = r.GetError()
	}
	if errsByCluster["paris"] != "" || errsByCluster["berlin"] != "" || errsByCluster["tokyo"] == "" {
		t.Fatalf("results = %v (tokyo is not a member and must fail alone)", errsByCluster)
	}

	// A fresh service over the same store (restart, or another replica
	// becoming leader) still knows the members and reconnects lazily.
	restarted := newFederationService(hub, dialerFor(t, members, &dials))
	fed, err := restarted.ListFederatedDeployments(ctx, &v1.ListFederatedDeploymentsRequest{Namespace: "default"})
	if err != nil {
		t.Fatal(err)
	}
	replicas := map[string]int32{}
	for _, r := range fed.GetResults() {
		if r.GetError() != "" {
			t.Fatalf("%s: %s", r.GetCluster(), r.GetError())
		}
		for _, it := range r.GetItems() {
			replicas[r.GetCluster()] = it.GetSpec().GetReplicas()
		}
	}
	if replicas["paris"] != 3 || replicas["berlin"] != 1 {
		t.Fatalf("replicas per cluster = %v, want paris=3 berlin=1", replicas)
	}

	// Replicas 0 removes it from that cluster.
	if _, err := restarted.ApplyFederatedDeployment(ctx, &v1.ApplyFederatedDeploymentRequest{Deployment: d, Placements: []*v1.FederatedPlacement{{Cluster: "berlin", Replicas: 0}}}); err != nil {
		t.Fatal(err)
	}
	fed, _ = restarted.ListFederatedDeployments(ctx, &v1.ListFederatedDeploymentsRequest{Namespace: "default"})
	for _, r := range fed.GetResults() {
		if r.GetCluster() == "berlin" && len(r.GetItems()) != 0 {
			t.Fatal("placement with 0 replicas did not remove the deployment from berlin")
		}
	}

	if _, err := restarted.UnregisterCluster(ctx, &v1.UnregisterClusterRequest{Name: "berlin"}); err != nil {
		t.Fatal(err)
	}
	if list, _ := restarted.ListClusters(ctx, &v1.ListClustersRequest{}); len(list.GetItems()) != 1 {
		t.Fatalf("after unregister: %v", list.GetItems())
	}
}

func TestFederationValidatesPlacements(t *testing.T) {
	svc := newFederationService(store.NewMemStore(), func(context.Context, *v1.FederationMembership) (grpc.ClientConnInterface, func(), error) {
		return nil, nil, errors.New("unused")
	})
	d := &v1.Deployment{Metadata: &v1.ObjectMeta{Name: "web"}}
	for _, placements := range [][]*v1.FederatedPlacement{
		nil,
		{{Cluster: "", Replicas: 1}},
		{{Cluster: "a", Replicas: -1}},
		{{Cluster: "a", Replicas: 1}, {Cluster: "a", Replicas: 2}},
	} {
		if _, err := svc.ApplyFederatedDeployment(context.Background(), &v1.ApplyFederatedDeploymentRequest{Deployment: d, Placements: placements}); err == nil {
			t.Errorf("placements %v accepted", placements)
		}
	}
}

func TestFederationNeverReturnsJoinTokens(t *testing.T) {
	hub := store.NewMemStore()
	svc := newFederationService(hub, func(context.Context, *v1.FederationMembership) (grpc.ClientConnInterface, func(), error) {
		return nil, func() {}, nil
	})
	rc, err := svc.RegisterCluster(context.Background(), &v1.RegisterClusterRequest{Name: "a", ApiAddr: "a:7443", JoinToken: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if rc.String() != (&v1.RemoteCluster{Name: "a", ApiAddr: "a:7443"}).String() {
		t.Errorf("RegisterCluster returned %v", rc)
	}
}
