package apiserver_test

import (
	"context"
	"crypto/rand"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"github.com/gh0st-nemesis/nimbuscore/internal/apiserver"
	"github.com/gh0st-nemesis/nimbuscore/internal/identity"
	"github.com/gh0st-nemesis/nimbuscore/internal/rbac"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	return lis.Addr().String()
}

type forwardReplica struct {
	id      string
	store   *store.RaftStore
	apiAddr string
}

// startForwardReplica starts a RaftStore plus a real mTLS gRPC server with
// the production auth interceptor and RaftForwardService, wired exactly
// like nimbus-apiserver does.
func startForwardReplica(t *testing.T, ca *identity.CA, id string, bootstrap bool, master []byte) (*forwardReplica, string) {
	t.Helper()
	raftAddr := freeTCPAddr(t)
	st, err := store.NewRaftStore(store.RaftConfig{NodeID: id, BindAddr: raftAddr, DataDir: t.TempDir(), Bootstrap: bootstrap, EncryptionKey: master})
	if err != nil {
		t.Fatalf("NewRaftStore %s: %v", id, err)
	}
	t.Cleanup(func() { st.Shutdown() })

	svid := issueTestSVID(t, ca, "/control-plane/"+id)
	td := ca.TrustDomain()
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(svid.ServerTLSConfig())),
		grpc.UnaryInterceptor(apiserver.AuthInterceptor(spiffeid.MatchMemberOf(td), rbac.NewAuthorizer(apiserver.DefaultRBACBindings()...))),
	)
	apiserver.RegisterRaftForwardService(srv, st)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(lis) //nolint:errcheck
	t.Cleanup(srv.Stop)

	fwd := apiserver.NewForwarder(st, svid.ClientTLSConfig(identity.MatchPathPrefix(td, "/control-plane/")))
	t.Cleanup(fwd.Close)
	st.SetForwarder(func(ctx context.Context, leaderID string, cmd []byte) error {
		return fwd.Forward(ctx, leaderID, cmd, st.LeaderID)
	})
	return &forwardReplica{id: id, store: st, apiAddr: lis.Addr().String()}, raftAddr
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestFollowerWritesAreForwardedToLeader(t *testing.T) {
	ctx := context.Background()
	ca, err := identity.NewCA("nimbuscore.local")
	if err != nil {
		t.Fatal(err)
	}
	master := make([]byte, store.EncryptionKeySize)
	rand.Read(master) //nolint:errcheck

	leader, _ := startForwardReplica(t, ca, "cp-1", true, master)
	waitFor(t, "leader election", leader.store.IsLeader)
	follower, followerRaft := startForwardReplica(t, ca, "cp-2", false, master)
	if err := leader.store.AddVoter("cp-2", followerRaft); err != nil {
		t.Fatalf("AddVoter: %v", err)
	}

	// Both replicas advertise their address; the follower's own
	// registration is itself a forwarded write.
	if err := leader.store.RegisterAPIAddr(ctx, leader.id, leader.apiAddr); err != nil {
		t.Fatalf("leader RegisterAPIAddr: %v", err)
	}
	waitFor(t, "follower to learn the leader", func() bool {
		_, ok := follower.store.APIAddr(leader.id)
		return ok && follower.store.LeaderID() == leader.id
	})
	if err := follower.store.RegisterAPIAddr(ctx, follower.id, follower.apiAddr); err != nil {
		t.Fatalf("follower RegisterAPIAddr (forwarded): %v", err)
	}

	if err := follower.store.Put(ctx, "/registry/deployments/default/web", []byte("spec")); err != nil {
		t.Fatalf("Put on follower: %v", err)
	}
	got, err := leader.store.Get(ctx, "/registry/deployments/default/web")
	if err != nil || string(got) != "spec" {
		t.Fatalf("leader Get = %q, %v; want the value written on the follower", got, err)
	}
	if err := follower.store.Delete(ctx, "/registry/deployments/default/web"); err != nil {
		t.Fatalf("Delete on follower: %v", err)
	}
	if _, err := leader.store.Get(ctx, "/registry/deployments/default/web"); err == nil {
		t.Fatal("value still present on the leader after a forwarded delete")
	}
	if addr, ok := leader.store.APIAddr(follower.id); !ok || addr != follower.apiAddr {
		t.Fatalf("leader APIAddr(%s) = %q, %v", follower.id, addr, ok)
	}
}

func TestRaftForwardServiceRequiresControlPlaneIdentity(t *testing.T) {
	ca, err := identity.NewCA("nimbuscore.local")
	if err != nil {
		t.Fatal(err)
	}
	leader, _ := startForwardReplica(t, ca, "cp-1", true, nil)
	waitFor(t, "leader election", leader.store.IsLeader)

	for _, path := range []string{"/node/worker-1", "/client/alice"} {
		svid := issueTestSVID(t, ca, path)
		conn, err := grpc.NewClient(leader.apiAddr, grpc.WithTransportCredentials(credentials.NewTLS(svid.ClientTLSConfig(spiffeid.MatchMemberOf(ca.TrustDomain())))))
		if err != nil {
			t.Fatal(err)
		}
		err = conn.Invoke(context.Background(), "/nimbuscore.v1.RaftForwardService/Apply",
			wrapperspb.Bytes([]byte(`{"op":"put","key":"/registry/x","value":"eA=="}`)), new(emptypb.Empty))
		conn.Close()
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s calling RaftForwardService/Apply: err = %v, want PermissionDenied", path, err)
		}
	}
	if _, err := leader.store.Get(context.Background(), "/registry/x"); err == nil {
		t.Fatal("a non-control-plane identity managed to write through the forwarding service")
	}
}
