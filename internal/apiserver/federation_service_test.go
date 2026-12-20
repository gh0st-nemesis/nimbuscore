package apiserver

import (
	"context"
	"errors"
	"net"
	"strings"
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
	srv   *grpc.Server
	down  atomic.Bool
}

func startMember(t *testing.T) *memberCluster {
	t.Helper()
	m := &memberCluster{store: store.NewMemStore()}
	m.serve(t)
	return m
}

func (m *memberCluster) serve(t *testing.T) {
	m.lis = bufconn.Listen(1 << 20)
	m.srv = grpc.NewServer()
	chain := admission.NewChain()
	v1.RegisterDeploymentServiceServer(m.srv, NewDeploymentService(m.store, chain))
	v1.RegisterPodServiceServer(m.srv, NewPodService(m.store, chain))
	go m.srv.Serve(m.lis) //nolint:errcheck
	t.Cleanup(m.srv.Stop)
	m.down.Store(false)
}

// stop takes the member offline; serve brings it back with its data.
func (m *memberCluster) stop() {
	m.down.Store(true)
	m.srv.Stop()
}

func dialerFor(t *testing.T, members map[string]*memberCluster, dials *atomic.Int32) remoteDialer {
	return func(ctx context.Context, fm *v1.FederationMembership) (grpc.ClientConnInterface, func(), error) {
		dials.Add(1)
		if fm.GetJoinToken() != "good-token" {
			return nil, nil, errors.New("enrollment refused: bad join token")
		}
		m, ok := members[fm.GetApiAddr()]
		if !ok || m.down.Load() {
			return nil, nil, errors.New("unreachable")
		}
		lis := m.lis
		conn, err := grpc.NewClient("passthrough:///"+fm.GetApiAddr(),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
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

func memberReplicas(t *testing.T, m *memberCluster, name string) int32 {
	t.Helper()
	d, err := NewDeploymentService(m.store, admission.NewChain()).GetDeployment(context.Background(), &v1.GetDeploymentRequest{Namespace: "default", Name: name})
	if err != nil {
		return -1
	}
	return d.GetSpec().GetReplicas()
}

func TestFederationFailsOverAndGivesReplicasBack(t *testing.T) {
	ctx := context.Background()
	paris, berlin := startMember(t), startMember(t)
	members := map[string]*memberCluster{"paris:7443": paris, "berlin:7443": berlin}
	var dials atomic.Int32
	svc := newFederationService(store.NewMemStore(), dialerFor(t, members, &dials))
	for name, addr := range map[string]string{"paris": "paris:7443", "berlin": "berlin:7443"} {
		if _, err := svc.RegisterCluster(ctx, &v1.RegisterClusterRequest{Name: name, ApiAddr: addr, JoinToken: "good-token"}); err != nil {
			t.Fatal(err)
		}
	}
	d := &v1.Deployment{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.DeploymentSpec{Template: &v1.PodSpec{Containers: []*v1.Container{{Name: "web", Image: "nginx"}}}},
	}
	if _, err := svc.ApplyFederatedDeployment(ctx, &v1.ApplyFederatedDeploymentRequest{Deployment: d, Failover: true,
		Placements: []*v1.FederatedPlacement{{Cluster: "paris", Replicas: 2}, {Cluster: "berlin", Replicas: 3}}}); err != nil {
		t.Fatal(err)
	}

	berlin.stop()
	for i := 0; i < federationFailureToFailover-1; i++ {
		svc.reconcilePlans(ctx)
	}
	if got := memberReplicas(t, paris, "web"); got != 2 {
		t.Fatalf("failed over too early: paris has %d replicas", got)
	}
	svc.reconcilePlans(ctx)
	if got := memberReplicas(t, paris, "web"); got != 5 {
		t.Fatalf("paris has %d replicas after berlin went down, want 5 (2 + berlin's 3)", got)
	}
	plan, _ := svc.plans.Get(ctx, "default", "web")
	if !strings.Contains(plan.GetMessage(), "failed over 3") {
		t.Errorf("plan message = %q", plan.GetMessage())
	}

	berlin.serve(t)
	svc.reconcilePlans(ctx)
	if got := memberReplicas(t, paris, "web"); got != 2 {
		t.Fatalf("paris kept %d replicas after berlin came back, want 2", got)
	}
	if got := memberReplicas(t, berlin, "web"); got != 3 {
		t.Fatalf("berlin has %d replicas after coming back, want 3", got)
	}
	plan, _ = svc.plans.Get(ctx, "default", "web")
	if plan.GetMessage() != "every member in line" {
		t.Errorf("plan message = %q", plan.GetMessage())
	}
}

func TestFederationWithoutFailoverKeepsPlacements(t *testing.T) {
	plan := &v1.FederatedDeployment{Placements: []*v1.FederatedPlacement{{Cluster: "a", Replicas: 2}, {Cluster: "b", Replicas: 3}}}
	target, moved := targetReplicas(plan, map[string]bool{"b": true})
	if moved != 0 || target["a"] != 2 {
		t.Fatalf("without failover: target %v, moved %d", target, moved)
	}
}

func TestTargetReplicasSpreadsEvenly(t *testing.T) {
	plan := &v1.FederatedDeployment{Failover: true, Placements: []*v1.FederatedPlacement{
		{Cluster: "a", Replicas: 1}, {Cluster: "b", Replicas: 1}, {Cluster: "c", Replicas: 5}, {Cluster: "d", Replicas: 0},
	}}
	target, moved := targetReplicas(plan, map[string]bool{"c": true})
	// 5 moved over a and b (d had 0: not a receiver): 3 + 2.
	if moved != 5 || target["a"] != 4 || target["b"] != 3 || target["d"] != 0 {
		t.Fatalf("target = %v, moved = %d", target, moved)
	}
}
