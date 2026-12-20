package apiserver

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

// Federated deployments are remembered by the federating cluster; this
// reconciler (run by the Raft leader) keeps every reachable member at the
// replica count it should have, and, for plans with failover, hands the
// replicas of a member that stopped answering to the other placed members
// until it is back.

const (
	federationCheckInterval     = 30 * time.Second
	federationFailureToFailover = 3 // consecutive failed checks
	federationCallTimeout       = 10 * time.Second
)

// FederationReconciler implements controller.Reconciler.
type FederationReconciler struct {
	svc      *federationService
	interval time.Duration
}

func (r *FederationReconciler) Name() string { return "federation-reconciler" }

func (r *FederationReconciler) Reconcile(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.svc.reconcilePlans(ctx)
		}
	}
}

// targetReplicas spreads the replicas of unreachable members (failover
// only) evenly over the reachable members that already have a non-zero
// placement, in name order for the remainder.
func targetReplicas(plan *v1.FederatedDeployment, unreachable map[string]bool) (map[string]int32, int32) {
	target := map[string]int32{}
	var moved int32
	var receivers []string
	for _, p := range plan.GetPlacements() {
		target[p.GetCluster()] = p.GetReplicas()
		if !plan.GetFailover() {
			continue
		}
		if unreachable[p.GetCluster()] {
			moved += p.GetReplicas()
		} else if p.GetReplicas() > 0 {
			receivers = append(receivers, p.GetCluster())
		}
	}
	if moved == 0 || len(receivers) == 0 {
		return target, 0
	}
	sort.Strings(receivers)
	n := int32(len(receivers))
	for i, c := range receivers {
		extra := moved / n
		if int32(i) < moved%n {
			extra++
		}
		target[c] += extra
	}
	return target, moved
}

func (svc *federationService) reconcilePlans(ctx context.Context) {
	plans, err := svc.plans.List(ctx, "")
	if err != nil {
		log.Printf("federation-reconciler: list plans: %v", err)
		return
	}
	for _, plan := range plans {
		if err := svc.reconcilePlan(ctx, plan); err != nil {
			log.Printf("federation-reconciler: %s/%s: %v", plan.GetDeployment().GetMetadata().GetNamespace(), plan.GetDeployment().GetMetadata().GetName(), err)
		}
	}
}

func (svc *federationService) reconcilePlan(ctx context.Context, plan *v1.FederatedDeployment) error {
	meta := plan.GetDeployment().GetMetadata()
	prev := map[string]*v1.FederatedClusterState{}
	for _, c := range plan.GetClusters() {
		prev[c.GetCluster()] = c
	}

	// Check every placed member.
	current := map[string]*v1.Deployment{}
	states := map[string]*v1.FederatedClusterState{}
	unreachable := map[string]bool{}
	for _, p := range plan.GetPlacements() {
		name := p.GetCluster()
		st := &v1.FederatedClusterState{Cluster: name, Failures: prev[name].GetFailures()}
		states[name] = st
		callCtx, cancel := context.WithTimeout(ctx, federationCallTimeout)
		d, err := svc.getMemberDeployment(callCtx, name, meta.GetNamespace(), meta.GetName())
		cancel()
		if err != nil {
			st.Failures++
		} else {
			st.Failures = 0
			st.Reachable = true
			current[name] = d // nil when absent
		}
		if st.Failures >= federationFailureToFailover {
			unreachable[name] = true
		}
	}

	target, moved := targetReplicas(plan, unreachable)
	var problems []string
	for _, p := range plan.GetPlacements() {
		name := p.GetCluster()
		st := states[name]
		if !st.GetReachable() {
			st.Replicas = prev[name].GetReplicas()
			if unreachable[name] {
				problems = append(problems, name+" unreachable")
			}
			continue
		}
		want := target[name]
		st.Replicas = want
		if err := svc.enforceMember(ctx, name, plan.GetDeployment(), current[name], want); err != nil {
			problems = append(problems, name+": "+err.Error())
		}
	}

	switch {
	case moved > 0:
		plan.Message = fmt.Sprintf("failed over %d replica(s) away from %s", moved, strings.Join(sortedKeys(unreachable), ", "))
	case len(problems) > 0:
		plan.Message = strings.Join(problems, "; ")
	default:
		plan.Message = "every member in line"
	}
	if len(problems) > 0 && moved > 0 {
		plan.Message += " (" + strings.Join(problems, "; ") + ")"
	}
	plan.Clusters = nil
	for _, p := range plan.GetPlacements() {
		plan.Clusters = append(plan.Clusters, states[p.GetCluster()])
	}
	return svc.plans.Put(ctx, meta.GetNamespace(), meta.GetName(), plan)
}

// getMemberDeployment returns the member's copy (nil if it has none), or
// an error if the member could not be asked.
func (svc *federationService) getMemberDeployment(ctx context.Context, cluster, namespace, name string) (*v1.Deployment, error) {
	conn, err := svc.conn(ctx, cluster)
	if err != nil {
		return nil, err
	}
	d, err := v1.NewDeploymentServiceClient(conn).GetDeployment(ctx, &v1.GetDeploymentRequest{Namespace: namespace, Name: name})
	if status.Code(err) == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		// The connection may be stale (member restarted with a new CA,
		// expired identity): reconnect on the next check.
		svc.forget(cluster)
		return nil, err
	}
	return d, nil
}

// enforceMember makes the member run want replicas of d (none: absent).
// Only presence and replica count are enforced; a member whose copy has
// horizontal autoscaling keeps the count its autoscaler chose.
func (svc *federationService) enforceMember(ctx context.Context, cluster string, d *v1.Deployment, have *v1.Deployment, want int32) error {
	ctx, cancel := context.WithTimeout(ctx, federationCallTimeout)
	defer cancel()
	conn, err := svc.conn(ctx, cluster)
	if err != nil {
		return err
	}
	client := v1.NewDeploymentServiceClient(conn)
	meta := d.GetMetadata()
	switch {
	case want == 0 && have == nil:
		return nil
	case want == 0:
		_, err := client.DeleteDeployment(ctx, &v1.DeleteDeploymentRequest{Namespace: meta.GetNamespace(), Name: meta.GetName()})
		return err
	case have != nil && (have.GetSpec().GetReplicas() == want || have.GetSpec().GetMaxReplicas() > 0):
		return nil
	}
	copyD := proto.Clone(d).(*v1.Deployment)
	if have != nil {
		// Keep what the member already runs (e.g. its image pinned by its
		// own admission); only the replica count changes.
		copyD = proto.Clone(have).(*v1.Deployment)
	}
	if copyD.Spec == nil {
		copyD.Spec = &v1.DeploymentSpec{}
	}
	copyD.Spec.Replicas = want
	copyD.Status = nil
	_, err = client.CreateDeployment(ctx, &v1.CreateDeploymentRequest{Deployment: copyD})
	return err
}

// Members lists the member clusters (never their join tokens), for the
// dashboard.
func (r *FederationReconciler) Members(ctx context.Context) ([]*v1.RemoteCluster, error) {
	resp, err := r.svc.ListClusters(ctx, &v1.ListClustersRequest{})
	if err != nil {
		return nil, err
	}
	return resp.GetItems(), nil
}

// Plans lists the federated deployments with each member's last known
// state, without contacting the members.
func (r *FederationReconciler) Plans(ctx context.Context) ([]*v1.FederatedDeployment, error) {
	plans, err := r.svc.plans.List(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, p := range plans {
		redactPlanCloneTokens(p)
	}
	sort.Slice(plans, func(i, j int) bool {
		a, b := plans[i].GetDeployment().GetMetadata(), plans[j].GetDeployment().GetMetadata()
		return a.GetNamespace()+"/"+a.GetName() < b.GetNamespace()+"/"+b.GetName()
	})
	return plans, nil
}

func redactPlanCloneTokens(p *v1.FederatedDeployment) {
	for _, c := range p.GetDeployment().GetSpec().GetTemplate().GetContainers() {
		if c.GetBuildSource() != nil {
			c.BuildSource.CloneToken = ""
		}
	}
}
