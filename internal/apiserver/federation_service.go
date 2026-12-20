package apiserver

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/spiffe/go-spiffe/v2/spiffeid"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/identity"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

// Federation: this cluster acts as a control plane over member clusters.
//
// Members are stored in the replicated store (with the join token used to
// enroll there, encrypted at rest like everything else), so they survive
// restarts and leader changes. Connections are opened lazily, enrolling a
// client identity with the member and renewing it before it expires.

// remoteDialer opens a connection to a member cluster; tests replace it.
type remoteDialer func(ctx context.Context, m *v1.FederationMembership) (grpc.ClientConnInterface, func(), error)

type remoteConn struct {
	conn  grpc.ClientConnInterface
	close func()
}

type federationService struct {
	v1.UnimplementedFederationServiceServer
	members *registry.Registry[*v1.FederationMembership]
	plans   *registry.Registry[*v1.FederatedDeployment]
	dial    remoteDialer

	mu    sync.Mutex
	conns map[string]*remoteConn
}

// NewFederationService keeps its members and federated deployments in s.
// The returned reconciler keeps members in line and fails over; register
// it with the controller manager (it runs on the leader only).
func NewFederationService(s store.Store) (v1.FederationServiceServer, *FederationReconciler) {
	svc := newFederationService(s, enrollAndDial)
	return svc, &FederationReconciler{svc: svc, interval: federationCheckInterval}
}

func newFederationService(s store.Store, dial remoteDialer) *federationService {
	return &federationService{
		members: registry.New(s, "federationmembers", func() *v1.FederationMembership { return &v1.FederationMembership{} }),
		plans:   registry.New(s, "federateddeployments", func() *v1.FederatedDeployment { return &v1.FederatedDeployment{} }),
		dial:    dial,
		conns:   make(map[string]*remoteConn),
	}
}

// enrollAndDial enrolls a client identity with the member cluster and keeps
// it renewed (re-enrolling at half its lifetime) for as long as the
// connection is open.
func enrollAndDial(ctx context.Context, m *v1.FederationMembership) (grpc.ClientConnInterface, func(), error) {
	cfg := identity.EnrollConfig{
		ControlPlaneAddr: m.GetApiAddr(),
		JoinToken:        m.GetJoinToken(),
		Name:             "federation-" + m.GetName(),
		Role:             v1.SVIDRole_SVID_ROLE_CLIENT,
	}
	svid, _, err := identity.Enroll(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("enroll with member cluster %q: %w", m.GetName(), err)
	}
	selfID, err := svid.ID()
	if err != nil {
		return nil, nil, err
	}
	conn, err := grpc.NewClient(m.GetApiAddr(),
		grpc.WithTransportCredentials(credentials.NewTLS(svid.ClientTLSConfig(spiffeid.MatchMemberOf(selfID.TrustDomain())))),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("dial member cluster %q: %w", m.GetName(), err)
	}
	rotateCtx, cancel := context.WithCancel(context.Background())
	identity.StartReenrollRotateLoop(rotateCtx, svid, cfg, identity.DefaultSVIDTTL)
	return conn, func() { cancel(); conn.Close() }, nil
}

func (svc *federationService) conn(ctx context.Context, name string) (grpc.ClientConnInterface, error) {
	svc.mu.Lock()
	if c, ok := svc.conns[name]; ok {
		svc.mu.Unlock()
		return c.conn, nil
	}
	svc.mu.Unlock()

	m, err := svc.members.Get(ctx, "", name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("cluster %q is not a member of the federation", name)
		}
		return nil, err
	}
	conn, closeFn, err := svc.dial(ctx, m)
	if err != nil {
		return nil, err
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if existing, ok := svc.conns[name]; ok { // lost a race: keep the first
		closeFn()
		return existing.conn, nil
	}
	svc.conns[name] = &remoteConn{conn: conn, close: closeFn}
	return conn, nil
}

func (svc *federationService) forget(name string) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if c, ok := svc.conns[name]; ok {
		c.close()
		delete(svc.conns, name)
	}
}

func (svc *federationService) RegisterCluster(ctx context.Context, req *v1.RegisterClusterRequest) (*v1.RemoteCluster, error) {
	if req.GetName() == "" || req.GetApiAddr() == "" || req.GetJoinToken() == "" {
		return nil, status.Error(codes.InvalidArgument, "name, api_addr, and join_token are required")
	}
	m := &v1.FederationMembership{Name: req.GetName(), ApiAddr: req.GetApiAddr(), JoinToken: req.GetJoinToken(), RegisteredUnix: time.Now().Unix()}
	// Connect first: a member we cannot enroll with is not registered.
	conn, closeFn, err := svc.dial(ctx, m)
	if err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "%v", err)
	}
	if err := svc.members.Put(ctx, "", m.GetName(), m); err != nil {
		closeFn()
		return nil, status.Errorf(codes.Internal, "store member cluster: %v", err)
	}
	svc.forget(m.GetName())
	svc.mu.Lock()
	svc.conns[m.GetName()] = &remoteConn{conn: conn, close: closeFn}
	svc.mu.Unlock()
	return &v1.RemoteCluster{Name: m.GetName(), ApiAddr: m.GetApiAddr()}, nil
}

func (svc *federationService) UnregisterCluster(ctx context.Context, req *v1.UnregisterClusterRequest) (*v1.UnregisterClusterResponse, error) {
	if err := svc.members.Delete(ctx, "", req.GetName()); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.Internal, "remove member cluster: %v", err)
	}
	svc.forget(req.GetName())
	return &v1.UnregisterClusterResponse{}, nil
}

func (svc *federationService) memberList(ctx context.Context) ([]*v1.FederationMembership, error) {
	members, err := svc.members.List(ctx, "")
	if err != nil {
		return nil, err
	}
	sort.Slice(members, func(i, j int) bool { return members[i].GetName() < members[j].GetName() })
	return members, nil
}

func (svc *federationService) ListClusters(ctx context.Context, _ *v1.ListClustersRequest) (*v1.ListClustersResponse, error) {
	members, err := svc.memberList(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list member clusters: %v", err)
	}
	resp := &v1.ListClustersResponse{}
	for _, m := range members {
		resp.Items = append(resp.Items, &v1.RemoteCluster{Name: m.GetName(), ApiAddr: m.GetApiAddr()}) // never the token
	}
	return resp, nil
}

// forEachMember runs fn concurrently for every member, with its connection.
func (svc *federationService) forEachMember(ctx context.Context, fn func(ctx context.Context, name string, conn grpc.ClientConnInterface) error) (map[string]error, error) {
	members, err := svc.memberList(ctx)
	if err != nil {
		return nil, err
	}
	errs := make(map[string]error, len(members))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, m := range members {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			conn, err := svc.conn(callCtx, name)
			if err == nil {
				err = fn(callCtx, name, conn)
			}
			mu.Lock()
			errs[name] = err
			mu.Unlock()
		}(m.GetName())
	}
	wg.Wait()
	return errs, nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (svc *federationService) ListFederatedPods(ctx context.Context, req *v1.ListFederatedPodsRequest) (*v1.ListFederatedPodsResponse, error) {
	var mu sync.Mutex
	items := map[string][]*v1.Pod{}
	errs, err := svc.forEachMember(ctx, func(ctx context.Context, name string, conn grpc.ClientConnInterface) error {
		resp, err := v1.NewPodServiceClient(conn).ListPods(ctx, &v1.ListPodsRequest{Namespace: req.GetNamespace()})
		if err != nil {
			return err
		}
		mu.Lock()
		items[name] = resp.GetItems()
		mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	resp := &v1.ListFederatedPodsResponse{}
	for _, name := range sortedKeys(errs) {
		resp.Results = append(resp.Results, &v1.FederatedPods{Cluster: name, Items: items[name], Error: errString(errs[name])})
	}
	return resp, nil
}

func (svc *federationService) ListFederatedDeployments(ctx context.Context, req *v1.ListFederatedDeploymentsRequest) (*v1.ListFederatedDeploymentsResponse, error) {
	var mu sync.Mutex
	items := map[string][]*v1.Deployment{}
	errs, err := svc.forEachMember(ctx, func(ctx context.Context, name string, conn grpc.ClientConnInterface) error {
		resp, err := v1.NewDeploymentServiceClient(conn).ListDeployments(ctx, &v1.ListDeploymentsRequest{Namespace: req.GetNamespace()})
		if err != nil {
			return err
		}
		mu.Lock()
		items[name] = resp.GetItems()
		mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	resp := &v1.ListFederatedDeploymentsResponse{}
	for _, name := range sortedKeys(errs) {
		resp.Results = append(resp.Results, &v1.FederatedDeployments{Cluster: name, Items: items[name], Error: errString(errs[name])})
	}
	plans, err := svc.plans.List(ctx, req.GetNamespace())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list federated deployments: %v", err)
	}
	resp.Plans = plans
	return resp, nil
}

// ApplyFederatedDeployment writes the deployment to each placed cluster
// with that cluster's replica count; a count of 0 deletes it there. Every
// placement is attempted; failures are reported per cluster.
func (svc *federationService) ApplyFederatedDeployment(ctx context.Context, req *v1.ApplyFederatedDeploymentRequest) (*v1.ApplyFederatedDeploymentResponse, error) {
	d := req.GetDeployment()
	if d.GetMetadata().GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "deployment.metadata.name is required")
	}
	if len(req.GetPlacements()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one placement is required")
	}
	seen := map[string]bool{}
	for _, p := range req.GetPlacements() {
		if p.GetCluster() == "" || p.GetReplicas() < 0 || seen[p.GetCluster()] {
			return nil, status.Errorf(codes.InvalidArgument, "invalid placement %v (cluster required and unique, replicas >= 0)", p)
		}
		seen[p.GetCluster()] = true
	}

	// Remember the plan, so members are kept in line (and failed over)
	// after this call.
	plan := &v1.FederatedDeployment{Deployment: proto.Clone(d).(*v1.Deployment), Placements: req.GetPlacements(), Failover: req.GetFailover()}
	plan.Deployment.Status = nil
	if prev, err := svc.plans.Get(ctx, d.GetMetadata().GetNamespace(), d.GetMetadata().GetName()); err == nil {
		plan.Clusters = prev.GetClusters()
	}
	if err := svc.plans.Put(ctx, d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), plan); err != nil {
		return nil, status.Errorf(codes.Internal, "store federated deployment: %v", err)
	}

	results := make([]*v1.FederatedApplyResult, len(req.GetPlacements()))
	var wg sync.WaitGroup
	for i, p := range req.GetPlacements() {
		wg.Add(1)
		go func(i int, p *v1.FederatedPlacement) {
			defer wg.Done()
			res := &v1.FederatedApplyResult{Cluster: p.GetCluster(), Replicas: p.GetReplicas()}
			results[i] = res
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			conn, err := svc.conn(callCtx, p.GetCluster())
			if err != nil {
				res.Error = err.Error()
				return
			}
			client := v1.NewDeploymentServiceClient(conn)
			meta := d.GetMetadata()
			if p.GetReplicas() == 0 {
				_, err = client.DeleteDeployment(callCtx, &v1.DeleteDeploymentRequest{Namespace: meta.GetNamespace(), Name: meta.GetName()})
				if status.Code(err) == codes.NotFound {
					err = nil
				}
			} else {
				copyD := proto.Clone(d).(*v1.Deployment)
				if copyD.Spec == nil {
					copyD.Spec = &v1.DeploymentSpec{}
				}
				copyD.Spec.Replicas = p.GetReplicas()
				copyD.Status = nil
				_, err = client.CreateDeployment(callCtx, &v1.CreateDeploymentRequest{Deployment: copyD})
			}
			res.Error = errString(err)
		}(i, p)
	}
	wg.Wait()

	// Placed nowhere any more: nothing left to keep in line.
	allZero := true
	for _, p := range req.GetPlacements() {
		if p.GetReplicas() > 0 {
			allZero = false
		}
	}
	if allZero {
		if err := svc.plans.Delete(ctx, d.GetMetadata().GetNamespace(), d.GetMetadata().GetName()); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.Internal, "forget federated deployment: %v", err)
		}
	}
	return &v1.ApplyFederatedDeploymentResponse{Results: results}, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
