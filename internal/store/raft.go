package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
)

var ErrNotLeader = errors.New("store: not the raft leader")

type command struct {
	Op    string `json:"op"`
	Key   string `json:"key"`
	Value []byte `json:"value,omitempty"`
}

type RaftConfig struct {
	NodeID string

	BindAddr string

	DataDir string

	Bootstrap bool

	EncryptionKey []byte
}

type RaftStore struct {
	raft      *raft.Raft
	transport *raft.NetworkTransport
	fsm       *fsm
	logStore  *raftboltdb.BoltStore

	// masterKey wraps the data keys of the keyring (see keyring.go); it
	// is the key persisted at bootstrap and never changes.
	masterKey []byte

	dataKeyMu sync.Mutex
	dataKeys  map[string][]byte // unwrapped data keys, by ID

	forwarder atomic.Pointer[Forwarder]
}

// Forwarder sends an encoded command to the current leader, which applies
// it with ApplyForwarded. See SetForwarder.
type Forwarder func(ctx context.Context, leaderID string, cmd []byte) error

func NewRaftStore(cfg RaftConfig) (*RaftStore, error) {
	if cfg.NodeID == "" {
		return nil, errors.New("store: NodeID is required")
	}
	if len(cfg.EncryptionKey) == 0 {
		log.Printf("store: WARNING no encryption key configured — values will be replicated and persisted in plaintext (dev only)")
	} else if len(cfg.EncryptionKey) != EncryptionKeySize {
		return nil, fmt.Errorf("store: encryption key must be %d bytes, got %d", EncryptionKeySize, len(cfg.EncryptionKey))
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, fmt.Errorf("store: create data dir: %w", err)
	}

	addr, err := net.ResolveTCPAddr("tcp", cfg.BindAddr)
	if err != nil {
		return nil, fmt.Errorf("store: resolve bind addr: %w", err)
	}
	transport, err := raft.NewTCPTransport(cfg.BindAddr, addr, 3, 10*time.Second, os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("store: create transport: %w", err)
	}

	snapshots, err := raft.NewFileSnapshotStore(cfg.DataDir, 2, os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("store: create snapshot store: %w", err)
	}

	logStore, err := raftboltdb.New(raftboltdb.Options{Path: filepath.Join(cfg.DataDir, "raft-log.bolt")})
	if err != nil {
		return nil, fmt.Errorf("store: create log store: %w", err)
	}

	f := &fsm{data: make(map[string][]byte), keyring: make(map[string][]byte)}

	raftCfg := raft.DefaultConfig()
	raftCfg.LocalID = raft.ServerID(cfg.NodeID)

	r, err := raft.NewRaft(raftCfg, f, logStore, logStore, snapshots, transport)
	if err != nil {
		return nil, fmt.Errorf("store: start raft: %w", err)
	}

	if cfg.Bootstrap {
		hasState, err := raft.HasExistingState(logStore, logStore, snapshots)
		if err != nil {
			return nil, fmt.Errorf("store: check existing state: %w", err)
		}
		if !hasState {
			bootstrapCfg := raft.Configuration{
				Servers: []raft.Server{{ID: raftCfg.LocalID, Address: transport.LocalAddr()}},
			}
			if err := r.BootstrapCluster(bootstrapCfg).Error(); err != nil {
				return nil, fmt.Errorf("store: bootstrap cluster: %w", err)
			}
		}
	}

	return &RaftStore{raft: r, transport: transport, fsm: f, logStore: logStore, masterKey: cfg.EncryptionKey, dataKeys: make(map[string][]byte)}, nil
}

func (s *RaftStore) IsLeader() bool {
	return s.raft.State() == raft.Leader
}

func (s *RaftStore) LeaderAddr() string {
	addr, _ := s.raft.LeaderWithID()
	return string(addr)
}

func (s *RaftStore) AddVoter(nodeID, addr string) error {
	if !s.IsLeader() {
		return ErrNotLeader
	}
	return s.raft.AddVoter(raft.ServerID(nodeID), raft.ServerAddress(addr), 0, 10*time.Second).Error()
}

func (s *RaftStore) Shutdown() error {
	if err := s.raft.Shutdown().Error(); err != nil {
		return err
	}
	return s.logStore.Close()
}

// SetForwarder makes writes on a follower transparent: instead of failing
// with ErrNotLeader, the encoded command is handed to fwd along with the
// leader's node ID. Values are encrypted before forwarding, so the command
// is exactly what the leader would have appended itself.
func (s *RaftStore) SetForwarder(fwd Forwarder) {
	s.forwarder.Store(&fwd)
}

// LeaderID is the Raft server ID (the apiserver -node-id) of the current
// leader, or "" while there is none.
func (s *RaftStore) LeaderID() string {
	_, id := s.raft.LeaderWithID()
	return string(id)
}

func (s *RaftStore) apply(ctx context.Context, cmd command) error {
	b, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	if s.IsLeader() {
		return s.raft.Apply(b, 10*time.Second).Error()
	}
	fwd := s.forwarder.Load()
	if fwd == nil {
		return ErrNotLeader
	}
	leaderID := s.LeaderID()
	if leaderID == "" {
		return fmt.Errorf("%w (no leader elected yet)", ErrNotLeader)
	}
	return (*fwd)(ctx, leaderID, b)
}

// ApplyForwarded appends a command forwarded by a follower's Forwarder. It
// never forwards again: if this node has lost leadership in the meantime it
// returns ErrNotLeader and the follower retries against the new leader.
func (s *RaftStore) ApplyForwarded(cmd []byte) error {
	var c command
	if err := json.Unmarshal(cmd, &c); err != nil {
		return fmt.Errorf("store: invalid forwarded command: %w", err)
	}
	if c.Op != "put" && c.Op != "delete" {
		return fmt.Errorf("store: invalid forwarded command op %q", c.Op)
	}
	if !s.IsLeader() {
		return ErrNotLeader
	}
	return s.raft.Apply(cmd, 10*time.Second).Error()
}

// apiAddrPrefix records, for each apiserver replica, the gRPC address the
// other replicas can reach it on (internal, hidden from Get/List).
const apiAddrPrefix = "\x00nimbus/apiservers/"

// RegisterAPIAddr records nodeID's advertised gRPC address, if it changed.
// On a follower the write goes through the Forwarder like any other.
func (s *RaftStore) RegisterAPIAddr(ctx context.Context, nodeID, addr string) error {
	if cur, ok := s.APIAddr(nodeID); ok && cur == addr {
		return nil
	}
	return s.apply(ctx, command{Op: "put", Key: apiAddrPrefix + nodeID, Value: []byte(addr)})
}

// APIAddr returns the advertised gRPC address of apiserver nodeID.
func (s *RaftStore) APIAddr(nodeID string) (string, bool) {
	v, err := s.fsm.get(apiAddrPrefix + nodeID)
	if err != nil {
		return "", false
	}
	return string(v), true
}

func (s *RaftStore) Get(_ context.Context, key string) ([]byte, error) {
	if isInternalKey(key) {
		return nil, ErrNotFound
	}
	stored, err := s.fsm.get(key)
	if err != nil {
		return nil, err
	}
	return s.decrypt(stored)
}

func (s *RaftStore) Put(ctx context.Context, key string, value []byte) error {
	stored, err := s.encrypt(value)
	if err != nil {
		return err
	}
	return s.apply(ctx, command{Op: "put", Key: key, Value: stored})
}

func (s *RaftStore) Delete(ctx context.Context, key string) error {
	return s.apply(ctx, command{Op: "delete", Key: key})
}

func (s *RaftStore) List(_ context.Context, prefix string) (map[string][]byte, error) {
	stored := s.fsm.list(prefix)
	out := make(map[string][]byte, len(stored))
	for k, v := range stored {
		if isInternalKey(k) {
			continue
		}
		plain, err := s.decrypt(v)
		if err != nil {
			return nil, fmt.Errorf("store: decrypt %s: %w", k, err)
		}
		out[k] = plain
	}
	return out, nil
}

func (s *RaftStore) encrypt(plaintext []byte) ([]byte, error) {
	if len(s.masterKey) == 0 {
		return plaintext, nil
	}
	id := s.fsm.currentKeyID()
	if id == "" {
		// No rotation yet: keep the pre-keyring format.
		return encryptValue(s.masterKey, plaintext)
	}
	dataKey, err := s.dataKey(id)
	if err != nil {
		return nil, err
	}
	return sealEnvelope(id, dataKey, plaintext)
}

func (s *RaftStore) decrypt(stored []byte) ([]byte, error) {
	if len(s.masterKey) == 0 {
		return stored, nil
	}
	id, payload, ok := splitEnvelope(stored)
	if !ok {
		return decryptValue(s.masterKey, stored)
	}
	dataKey, err := s.dataKey(id)
	if err != nil {
		return nil, err
	}
	return decryptValue(dataKey, payload)
}

// dataKey returns the unwrapped data key with the given ID, from the cache
// or by unwrapping its keyring entry with the master key.
func (s *RaftStore) dataKey(id string) ([]byte, error) {
	s.dataKeyMu.Lock()
	defer s.dataKeyMu.Unlock()
	if k, ok := s.dataKeys[id]; ok {
		return k, nil
	}
	wrapped, ok := s.fsm.wrappedKey(id)
	if !ok {
		return nil, fmt.Errorf("%w %s", errUnknownDataKey, id)
	}
	k, err := decryptValue(s.masterKey, wrapped)
	if err != nil {
		return nil, fmt.Errorf("store: unwrap data key %s: %w", id, err)
	}
	s.dataKeys[id] = k
	return k, nil
}

// RotateEncryptionKey makes newKey the data key used for every subsequent
// write. The key is stored in the replicated keyring, wrapped by the master
// key, so every replica can read what is written with it, and so can this
// one after a restart. Existing values keep their key until ReencryptAll.
func (s *RaftStore) RotateEncryptionKey(newKey []byte) error {
	if len(newKey) != EncryptionKeySize {
		return fmt.Errorf("store: encryption key must be %d bytes, got %d", EncryptionKeySize, len(newKey))
	}
	if len(s.masterKey) == 0 {
		return errors.New("store: encryption at rest is disabled (no master key), nothing to rotate")
	}
	id := newKeyID(time.Now())
	if cur := s.fsm.currentKeyID(); id <= cur {
		// Clock went backwards: stay strictly after the current key.
		id = newKeyID(time.Unix(0, int64(mustParseKeyID(cur))+1))
	}
	wrapped, err := encryptValue(s.masterKey, newKey)
	if err != nil {
		return err
	}
	if err := s.apply(context.Background(), command{Op: "put", Key: keyringPrefix + id, Value: wrapped}); err != nil {
		return fmt.Errorf("store: persist rotated data key: %w", err)
	}
	s.dataKeyMu.Lock()
	s.dataKeys[id] = append([]byte(nil), newKey...)
	s.dataKeyMu.Unlock()
	return nil
}

func mustParseKeyID(id string) uint64 {
	var v uint64
	fmt.Sscanf(id, "%x", &v) //nolint:errcheck
	return v
}

// ReencryptAll rewrites every value under the current data key, then drops
// the data keys nothing should reference anymore (all but the newest
// keysToKeep).
func (s *RaftStore) ReencryptAll(ctx context.Context) (int, error) {
	all, err := s.List(ctx, "")
	if err != nil {
		return 0, fmt.Errorf("store: list values to re-encrypt: %w", err)
	}

	count := 0
	for key, value := range all {
		if err := s.Put(ctx, key, value); err != nil {
			return count, fmt.Errorf("store: re-encrypt %s: %w", key, err)
		}
		count++
	}

	for _, id := range s.fsm.staleKeyIDs() {
		if err := s.apply(ctx, command{Op: "delete", Key: keyringPrefix + id}); err != nil {
			return count, fmt.Errorf("store: drop stale data key %s: %w", id, err)
		}
		s.dataKeyMu.Lock()
		delete(s.dataKeys, id)
		s.dataKeyMu.Unlock()
	}

	return count, nil
}

type fsm struct {
	mu   sync.RWMutex
	data map[string][]byte
	// keyring indexes the data-key entries of data (keyringPrefix + ID ->
	// wrapped key), so finding the current key doesn't scan every value.
	keyring map[string][]byte
}

func (f *fsm) Apply(raftLog *raft.Log) any {
	var cmd command
	if err := json.Unmarshal(raftLog.Data, &cmd); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	switch cmd.Op {
	case "put":
		f.data[cmd.Key] = cmd.Value
		f.indexKeyringLocked(cmd.Key, cmd.Value, false)
	case "delete":
		_, existed := f.data[cmd.Key]
		delete(f.data, cmd.Key)
		f.indexKeyringLocked(cmd.Key, nil, true)
		if existed {
			log.Printf("store: applied delete for %q (raft index=%d term=%d)", cmd.Key, raftLog.Index, raftLog.Term)
		}
	}
	return nil
}

func (f *fsm) get(key string) ([]byte, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	v, ok := f.data[key]
	if !ok {
		return nil, ErrNotFound
	}
	return v, nil
}

func (f *fsm) list(prefix string) map[string][]byte {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make(map[string][]byte)
	for k, v := range f.data {
		if strings.HasPrefix(k, prefix) {
			out[k] = v
		}
	}
	return out
}

func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	clone := make(map[string][]byte, len(f.data))
	maps.Copy(clone, f.data)
	return &fsmSnapshot{data: clone}, nil
}

func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	data := make(map[string][]byte)
	if err := json.NewDecoder(rc).Decode(&data); err != nil {
		return err
	}
	f.mu.Lock()
	f.data = data
	f.keyring = make(map[string][]byte)
	for k, v := range data {
		f.indexKeyringLocked(k, v, false)
	}
	f.mu.Unlock()
	return nil
}

type fsmSnapshot struct {
	data map[string][]byte
}

func (s *fsmSnapshot) Persist(sink raft.SnapshotSink) error {
	if err := json.NewEncoder(sink).Encode(s.data); err != nil {
		sink.Cancel()
		return err
	}
	return sink.Close()
}

func (s *fsmSnapshot) Release() {}
