package apiserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

// Raft write forwarding.
//
// Only the Raft leader can append to the log. Rather than failing every
// write that lands on a follower — a gRPC call from nimbusctl or an agent,
// or the follower's own dashboard, which calls the services in-process —
// the follower's store hands the already-encoded (and already-encrypted)
// command to the leader's RaftForwardService, which appends it as-is.
//
// The service is described by hand rather than generated from a .proto:
// it carries opaque bytes and is internal to the control plane. It goes
// through the same AuthInterceptor as everything else, and only the
// control-plane role may call it (RBAC resource "admin", verb "apply").

const raftForwardApplyMethod = "/nimbuscore.v1.RaftForwardService/Apply"

// ForwardApplier is the leader side of forwarding (store.RaftStore).
type ForwardApplier interface {
	ApplyForwarded(cmd []byte) error
}

type raftForwardServer interface {
	Apply(context.Context, *wrapperspb.BytesValue) (*emptypb.Empty, error)
}

type raftForwardService struct {
	store ForwardApplier
}

func (svc *raftForwardService) Apply(_ context.Context, req *wrapperspb.BytesValue) (*emptypb.Empty, error) {
	if err := svc.store.ApplyForwarded(req.GetValue()); err != nil {
		if errors.Is(err, store.ErrNotLeader) {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	return &emptypb.Empty{}, nil
}

var raftForwardServiceDesc = grpc.ServiceDesc{
	ServiceName: "nimbuscore.v1.RaftForwardService",
	HandlerType: (*raftForwardServer)(nil),
	Methods: []grpc.MethodDesc{{
		MethodName: "Apply",
		Handler: func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
			in := new(wrapperspb.BytesValue)
			if err := dec(in); err != nil {
				return nil, err
			}
			if interceptor == nil {
				return srv.(raftForwardServer).Apply(ctx, in)
			}
			info := &grpc.UnaryServerInfo{Server: srv, FullMethod: raftForwardApplyMethod}
			return interceptor(ctx, in, info, func(ctx context.Context, req any) (any, error) {
				return srv.(raftForwardServer).Apply(ctx, req.(*wrapperspb.BytesValue))
			})
		},
	}},
	Metadata: "nimbuscore/raftforward",
}

// RegisterRaftForwardService exposes the leader side of write forwarding.
func RegisterRaftForwardService(s *grpc.Server, st ForwardApplier) {
	s.RegisterService(&raftForwardServiceDesc, &raftForwardService{store: st})
}

// APIAddrResolver maps a Raft node ID to the gRPC address of that replica.
type APIAddrResolver interface {
	APIAddr(nodeID string) (string, bool)
}

// Forwarder is the follower side: it implements store.Forwarder by calling
// the leader's RaftForwardService over mTLS with this replica's SVID.
type Forwarder struct {
	resolver APIAddrResolver
	tls      *tls.Config

	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
}

// NewForwarder builds a Forwarder. clientTLS must present this replica's
// control-plane SVID and only accept control-plane peers.
func NewForwarder(resolver APIAddrResolver, clientTLS *tls.Config) *Forwarder {
	return &Forwarder{resolver: resolver, tls: clientTLS, conns: make(map[string]*grpc.ClientConn)}
}

const (
	forwardAttempts = 4
	forwardBackoff  = 250 * time.Millisecond
	forwardTimeout  = 10 * time.Second
)

// Forward sends cmd to leaderID. A leader that just stepped down answers
// Unavailable; the call is then retried a few times, re-resolving the
// leader through leaderIDFn, which is how a write survives a failover.
func (f *Forwarder) Forward(ctx context.Context, leaderID string, cmd []byte, leaderIDFn func() string) error {
	var lastErr error
	for attempt := 0; attempt < forwardAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(forwardBackoff * time.Duration(attempt)):
			}
			if id := leaderIDFn(); id != "" {
				leaderID = id
			}
		}
		lastErr = f.forwardOnce(ctx, leaderID, cmd)
		if lastErr == nil {
			return nil
		}
		if c := status.Code(lastErr); c != codes.Unavailable && c != codes.DeadlineExceeded && !errors.Is(lastErr, errUnknownLeaderAddr) {
			return lastErr
		}
	}
	return fmt.Errorf("forward write to raft leader: %w", lastErr)
}

var errUnknownLeaderAddr = errors.New("leader has not advertised its API address yet")

func (f *Forwarder) forwardOnce(ctx context.Context, leaderID string, cmd []byte) error {
	addr, ok := f.resolver.APIAddr(leaderID)
	if !ok {
		return fmt.Errorf("%w (node %s)", errUnknownLeaderAddr, leaderID)
	}
	conn, err := f.conn(addr)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, forwardTimeout)
	defer cancel()
	return conn.Invoke(callCtx, raftForwardApplyMethod, wrapperspb.Bytes(cmd), new(emptypb.Empty))
}

func (f *Forwarder) conn(addr string) (*grpc.ClientConn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.conns[addr]; ok {
		return c, nil
	}
	c, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(f.tls)))
	if err != nil {
		return nil, fmt.Errorf("dial raft leader at %s: %w", addr, err)
	}
	f.conns[addr] = c
	return c, nil
}

// Close closes the cached connections.
func (f *Forwarder) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for addr, c := range f.conns {
		c.Close()
		delete(f.conns, addr)
	}
}
