package store

import (
	"context"
	"crypto/rand"
	"testing"
	"time"
)

func randomKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, EncryptionKeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

// TestRotatedKeySurvivesRestart: nimbus-apiserver always restarts with the
// key persisted at bootstrap. Data re-encrypted by a rotation must still be
// readable after that restart.
func TestRotatedKeySurvivesRestart(t *testing.T) {
	ctx := context.Background()
	master := randomKey(t)
	dir := t.TempDir()
	addr := freeAddr(t)

	s, err := NewRaftStore(RaftConfig{NodeID: "node-1", BindAddr: addr, DataDir: dir, Bootstrap: true, EncryptionKey: master})
	if err != nil {
		t.Fatalf("NewRaftStore: %v", err)
	}
	waitForLeader(t, s)
	if err := s.Put(ctx, "/registry/secrets/default/foo", []byte("bar")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.RotateEncryptionKey(randomKey(t)); err != nil {
		t.Fatalf("RotateEncryptionKey: %v", err)
	}
	if _, err := s.ReencryptAll(ctx); err != nil {
		t.Fatalf("ReencryptAll: %v", err)
	}
	if err := s.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	s2, err := NewRaftStore(RaftConfig{NodeID: "node-1", BindAddr: addr, DataDir: dir, Bootstrap: true, EncryptionKey: master})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Shutdown()
	waitForLeader(t, s2)
	got, err := s2.Get(ctx, "/registry/secrets/default/foo")
	if err != nil {
		t.Fatalf("Get after restart: %v — data re-encrypted under a rotated key is unreadable", err)
	}
	if string(got) != "bar" {
		t.Fatalf("Get after restart = %q, want %q", got, "bar")
	}
}

// TestKeyringIsHiddenAndCleanedUp: keyring entries never leak through List
// or Get (backups, ReencryptAll), and old data keys are dropped once
// nothing references them.
func TestKeyringIsHiddenAndCleanedUp(t *testing.T) {
	ctx := context.Background()
	s, err := NewRaftStore(RaftConfig{NodeID: "node-1", BindAddr: freeAddr(t), DataDir: t.TempDir(), Bootstrap: true, EncryptionKey: randomKey(t)})
	if err != nil {
		t.Fatalf("NewRaftStore: %v", err)
	}
	defer s.Shutdown()
	waitForLeader(t, s)

	if err := s.Put(ctx, "/registry/pods/default/a", []byte("a")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := s.RotateEncryptionKey(randomKey(t)); err != nil {
			t.Fatalf("rotate %d: %v", i, err)
		}
		if _, err := s.ReencryptAll(ctx); err != nil {
			t.Fatalf("reencrypt %d: %v", i, err)
		}
	}

	all, err := s.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("List returned %d entries, want only the one user value: %v", len(all), all)
	}
	if got := len(s.fsm.list(keyringPrefix)); got != keysToKeep {
		t.Errorf("keyring holds %d data keys after 4 rotations, want %d", got, keysToKeep)
	}
	if v, err := s.Get(ctx, "/registry/pods/default/a"); err != nil || string(v) != "a" {
		t.Fatalf("Get = %q, %v", v, err)
	}
}

// TestLegacyValuesStayReadable: values written before the keyring existed
// (sealed directly with the master key) remain readable after a rotation,
// even before ReencryptAll rewrites them.
func TestLegacyValuesStayReadable(t *testing.T) {
	ctx := context.Background()
	s, err := NewRaftStore(RaftConfig{NodeID: "node-1", BindAddr: freeAddr(t), DataDir: t.TempDir(), Bootstrap: true, EncryptionKey: randomKey(t)})
	if err != nil {
		t.Fatalf("NewRaftStore: %v", err)
	}
	defer s.Shutdown()
	waitForLeader(t, s)

	if err := s.Put(ctx, "/registry/secrets/default/old", []byte("legacy")); err != nil {
		t.Fatal(err)
	}
	raw, _ := s.fsm.get("/registry/secrets/default/old")
	if _, _, ok := splitEnvelope(raw); ok {
		t.Fatal("a value written before any rotation already uses the envelope format")
	}
	if err := s.RotateEncryptionKey(randomKey(t)); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Get(ctx, "/registry/secrets/default/old"); err != nil || string(v) != "legacy" {
		t.Fatalf("legacy value after rotation: %q, %v", v, err)
	}
}

// TestFollowerReadsAfterRotation: the rotated key reaches followers through
// the Raft log, so they keep reading what the leader writes after it.
func TestFollowerReadsAfterRotation(t *testing.T) {
	ctx := context.Background()
	master := randomKey(t)
	leader, err := NewRaftStore(RaftConfig{NodeID: "node-1", BindAddr: freeAddr(t), DataDir: t.TempDir(), Bootstrap: true, EncryptionKey: master})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Shutdown()
	waitForLeader(t, leader)

	followerAddr := freeAddr(t)
	follower, err := NewRaftStore(RaftConfig{NodeID: "node-2", BindAddr: followerAddr, DataDir: t.TempDir(), EncryptionKey: master})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Shutdown()
	if err := leader.AddVoter("node-2", followerAddr); err != nil {
		t.Fatalf("AddVoter: %v", err)
	}

	if err := leader.RotateEncryptionKey(randomKey(t)); err != nil {
		t.Fatal(err)
	}
	if err := leader.Put(ctx, "/registry/secrets/default/k", []byte("v")); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := follower.Get(ctx, "/registry/secrets/default/k")
		if err == nil {
			if string(got) != "v" {
				t.Fatalf("follower Get = %q, want %q", got, "v")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("follower never read the post-rotation value: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRevokedSessionsAreReplicatedAndSwept(t *testing.T) {
	ctx := context.Background()
	s, err := NewRaftStore(RaftConfig{NodeID: "node-1", BindAddr: freeAddr(t), DataDir: t.TempDir(), Bootstrap: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown()
	waitForLeader(t, s)

	if err := s.RevokeSession(ctx, "old", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeSession(ctx, "abc", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !s.SessionRevoked("abc") {
		t.Fatal("revoked session not reported as revoked")
	}
	if s.SessionRevoked("other") {
		t.Fatal("unknown session reported as revoked")
	}
	if s.SessionRevoked("old") {
		t.Fatal("an expired revocation was not swept")
	}
	if all, _ := s.List(ctx, ""); len(all) != 0 {
		t.Fatalf("revocations leak through List (and so into backups): %v", all)
	}
}
