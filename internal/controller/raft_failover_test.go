package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
	"github.com/gh0st-nemesis/nimbuscore/internal/scheduler"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

// routingStore stands in for what a resilient client of the cluster must do:
// find whoever currently holds Raft leadership and retry through them, since
// only the leader accepts writes and leadership moves whenever a node dies.
// In production, nimbus-apiserver forwards follower writes to the leader at
// the store level (store.RaftStore.SetForwarder, apiserver.Forwarder); this
// test exercises the reconcilers against raw RaftStores without that gRPC
// plumbing, so it routes writes itself.
type routingStore struct {
	mu   sync.RWMutex
	live []*store.RaftStore
}

func newRoutingStore(nodes ...*store.RaftStore) *routingStore {
	return &routingStore{live: nodes}
}

func (r *routingStore) setLive(nodes []*store.RaftStore) {
	r.mu.Lock()
	r.live = nodes
	r.mu.Unlock()
}

// leader busy-polls until some live node reports itself as Raft leader, or
// the deadline passes.
func (r *routingStore) leader(deadline time.Time) (*store.RaftStore, error) {
	for {
		r.mu.RLock()
		nodes := append([]*store.RaftStore(nil), r.live...)
		r.mu.RUnlock()
		for _, n := range nodes {
			if n.IsLeader() {
				return n, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("routingStore: no leader available before deadline")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// do runs fn against whoever is currently leader, retrying on leadership
// churn (a node stepping down mid-call, or no leader during an election).
// A genuine store.ErrNotFound is never retried — it's a real answer, not a
// symptom of talking to the wrong node.
func (r *routingStore) do(fn func(*store.RaftStore) error, allowNotFound bool) error {
	deadline := time.Now().Add(15 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		n, err := r.leader(deadline)
		if err != nil {
			lastErr = err
			break
		}
		err = fn(n)
		if err == nil {
			return nil
		}
		if allowNotFound && errors.Is(err, store.ErrNotFound) {
			return err
		}
		lastErr = err
		time.Sleep(10 * time.Millisecond)
	}
	return lastErr
}

func (r *routingStore) Get(ctx context.Context, key string) ([]byte, error) {
	var v []byte
	err := r.do(func(n *store.RaftStore) error {
		var innerErr error
		v, innerErr = n.Get(ctx, key)
		return innerErr
	}, true)
	return v, err
}

func (r *routingStore) Put(ctx context.Context, key string, value []byte) error {
	return r.do(func(n *store.RaftStore) error { return n.Put(ctx, key, value) }, false)
}

func (r *routingStore) Delete(ctx context.Context, key string) error {
	return r.do(func(n *store.RaftStore) error { return n.Delete(ctx, key) }, false)
}

func (r *routingStore) List(ctx context.Context, prefix string) (map[string][]byte, error) {
	var v map[string][]byte
	err := r.do(func(n *store.RaftStore) error {
		var innerErr error
		v, innerErr = n.List(ctx, prefix)
		return innerErr
	}, true)
	return v, err
}

type failoverNode struct {
	id   string
	addr string
	rs   *store.RaftStore
}

func startFailoverNode(t *testing.T, id string, bootstrap bool) *failoverNode {
	t.Helper()
	addr := freeAddrForKeyRotationTest(t)
	s, err := store.NewRaftStore(store.RaftConfig{
		NodeID:    id,
		BindAddr:  addr,
		DataDir:   t.TempDir(),
		Bootstrap: bootstrap,
	})
	if err != nil {
		t.Fatalf("start node %s: %v", id, err)
	}
	return &failoverNode{id: id, addr: addr, rs: s}
}

// TestClusterSurvivesLeaderFailoverDuringScaling drives continuous
// deployment-scaling load against a 3-node Raft cluster, kills the current
// leader mid-flight, and asserts that once a new leader takes over and the
// dust settles, the owned pod set is neither short nor has collided
// duplicates. This is the failure mode fixed in the deployment reconciler
// for a single-node store (see the "colliding with survivors" fix in
// deployment.go) revisited under an actual control-plane crash, not just a
// deleted-in-the-middle replica.
func TestClusterSurvivesLeaderFailoverDuringScaling(t *testing.T) {
	n1 := startFailoverNode(t, "node-1", true)
	defer n1.rs.Shutdown()

	deadline := time.Now().Add(5 * time.Second)
	for !n1.rs.IsLeader() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !n1.rs.IsLeader() {
		t.Fatal("node-1 never became leader of a fresh single-node cluster")
	}

	n2 := startFailoverNode(t, "node-2", false)
	defer n2.rs.Shutdown()
	n3 := startFailoverNode(t, "node-3", false)
	defer n3.rs.Shutdown()

	if err := n1.rs.AddVoter(n2.id, n2.addr); err != nil {
		t.Fatalf("add node-2 as voter: %v", err)
	}
	if err := n1.rs.AddVoter(n3.id, n3.addr); err != nil {
		t.Fatalf("add node-3 as voter: %v", err)
	}

	all := []*store.RaftStore{n1.rs, n2.rs, n3.rs}
	rs := newRoutingStore(all...)
	ctx := context.Background()

	// Prove the 3-node cluster is fully replicating before piling on load:
	// write a sentinel through the routing store and wait for it to show up
	// on every raw node's local FSM.
	if err := rs.Put(ctx, "/sentinel", []byte("ok")); err != nil {
		t.Fatalf("sentinel put: %v", err)
	}
	for _, fn := range []*failoverNode{n1, n2, n3} {
		replicated := false
		d := time.Now().Add(5 * time.Second)
		for time.Now().Before(d) {
			if v, err := fn.rs.Get(ctx, "/sentinel"); err == nil && string(v) == "ok" {
				replicated = true
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !replicated {
			t.Fatalf("sentinel never replicated to %s — cluster isn't stable", fn.id)
		}
	}

	deployments := registry.New(rs, "deployments", func() *v1.Deployment { return &v1.Deployment{} })
	pods := registry.New(rs, "pods", func() *v1.Pod { return &v1.Pod{} })
	nodes := registry.New(rs, "nodes", func() *v1.Node { return &v1.Node{} })
	volumes := registry.New(rs, "volumes", func() *v1.Volume { return &v1.Volume{} })
	reconciler := NewDeploymentReconciler(deployments, pods, nodes, volumes, scheduler.New(), 0)

	seedReadyNode(t, ctx, nodes, "compute-1")

	d := &v1.Deployment{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: &v1.DeploymentSpec{
			Replicas:    6,
			MinReplicas: 1,
			MaxReplicas: 20,
			Selector:    map[string]string{"app": "web"},
			Template:    &v1.PodSpec{Containers: []*v1.Container{{Name: "web"}}},
		},
	}
	if err := deployments.Put(ctx, "default", "web", d); err != nil {
		t.Fatalf("seed deployment: %v", err)
	}
	if err := reconciler.reconcileOne(ctx, d); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}

	// Load generator: keeps churning the replica count and reconciling,
	// standing in for scaling traffic hitting the cluster continuously,
	// while the leader gets killed out from under it mid-flight.
	replicaSeq := []int32{6, 10, 4, 9, 3, 8, 5, 7}
	var loadErrs atomic.Int32
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			current, err := deployments.Get(ctx, "default", "web")
			if err != nil {
				loadErrs.Add(1)
				time.Sleep(20 * time.Millisecond)
				continue
			}
			current.Spec.Replicas = replicaSeq[i%len(replicaSeq)]
			if err := deployments.Put(ctx, "default", "web", current); err != nil {
				loadErrs.Add(1)
				time.Sleep(20 * time.Millisecond)
				continue
			}
			if err := reconciler.reconcileOne(ctx, current); err != nil {
				loadErrs.Add(1)
			}
			time.Sleep(15 * time.Millisecond)
		}
	})

	// Let load run for a bit, then kill the current leader mid-flight.
	time.Sleep(250 * time.Millisecond)

	victim, err := rs.leader(time.Now().Add(2 * time.Second))
	if err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("find leader to kill: %v", err)
	}
	var victimID string
	var survivors []*store.RaftStore
	for _, fn := range []*failoverNode{n1, n2, n3} {
		if fn.rs == victim {
			victimID = fn.id
		} else {
			survivors = append(survivors, fn.rs)
		}
	}
	t.Logf("killing raft leader %s mid-load", victimID)
	if err := victim.Shutdown(); err != nil {
		t.Fatalf("shutdown leader %s: %v", victimID, err)
	}
	rs.setLive(survivors)

	if _, err := rs.leader(time.Now().Add(10 * time.Second)); err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("no new leader elected among survivors after killing %s: %v", victimID, err)
	}
	t.Logf("new leader elected among survivors after killing %s", victimID)

	// Keep load running a bit longer against the new leader, then stop.
	time.Sleep(500 * time.Millisecond)
	close(stop)
	wg.Wait()
	t.Logf("load generator hit %d transient errors during failover (expected while no leader was available)", loadErrs.Load())

	// Settle: converge a few more passes in case the last write landed
	// mid-transition and needs a follow-up reconcile to finish.
	var finalDeployment *v1.Deployment
	for range 5 {
		finalDeployment, err = deployments.Get(ctx, "default", "web")
		if err != nil {
			t.Fatalf("get deployment for final settle: %v", err)
		}
		if err := reconciler.reconcileOne(ctx, finalDeployment); err != nil {
			t.Fatalf("final reconcile: %v", err)
		}
		time.Sleep(30 * time.Millisecond)
	}
	finalDeployment, err = deployments.Get(ctx, "default", "web")
	if err != nil {
		t.Fatalf("get final deployment: %v", err)
	}

	allPods, err := pods.List(ctx, "default")
	if err != nil {
		t.Fatalf("list pods: %v", err)
	}

	seen := make(map[string]bool)
	var owned int
	for _, p := range allPods {
		if p.GetMetadata().GetLabels()[OwnerDeploymentLabel] != "web" {
			continue
		}
		owned++
		name := p.GetMetadata().GetName()
		if seen[name] {
			t.Errorf("duplicate pod name %s survived the failover — a replacement collided with a survivor", name)
		}
		seen[name] = true
	}

	wantReplicas := int(finalDeployment.GetSpec().GetReplicas())
	if owned != wantReplicas {
		t.Errorf("owned pod count = %d after failover, want %d (final replica count) — pods were lost or duplicated across the leader change", owned, wantReplicas)
	}
}
