package store

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Envelope encryption for values at rest.
//
// The key nimbus-apiserver persists at bootstrap (RaftConfig.EncryptionKey)
// is the master key. It never changes, and since rotation was introduced it
// only wraps data keys. Data keys live in the replicated store itself,
// under keyringPrefix, wrapped by the master key — so a rotation reaches
// every replica through the Raft log and survives restarts and snapshots,
// instead of existing only in the leader's memory.
//
// A value encrypted under a data key is stored as
//
//	valueMagic | keyID (keyIDLen ASCII hex chars) | nonce | AES-GCM ciphertext
//
// Values without valueMagic predate the keyring and are encrypted directly
// with the master key; they stay readable, and the next rotation
// re-encrypts them under a data key.

const (
	// keyringPrefix starts with a NUL byte, which no registry key ever
	// does: these entries are internal and are filtered out of List.
	keyringPrefix = "\x00nimbus/keyring/"
	keyIDLen      = 16
	// keysToKeep is how many of the newest data keys survive the cleanup
	// at the end of ReencryptAll: the current one, plus the previous one
	// for a write that was encrypted on a follower just before a rotation
	// and committed just after it.
	keysToKeep = 2
)

var valueMagic = []byte("NK1\x00")

func isInternalKey(key string) bool { return strings.HasPrefix(key, "\x00") }

// newKeyID returns a fixed-width, lexically sortable identifier, so the
// greatest ID in the keyring is always the newest key.
func newKeyID(now time.Time) string {
	return fmt.Sprintf("%0*x", keyIDLen, uint64(now.UnixNano()))
}

func splitEnvelope(stored []byte) (keyID string, payload []byte, ok bool) {
	if !bytes.HasPrefix(stored, valueMagic) || len(stored) < len(valueMagic)+keyIDLen {
		return "", nil, false
	}
	id := string(stored[len(valueMagic) : len(valueMagic)+keyIDLen])
	if _, err := hex.DecodeString(id); err != nil {
		return "", nil, false
	}
	return id, stored[len(valueMagic)+keyIDLen:], true
}

func sealEnvelope(keyID string, dataKey, plaintext []byte) ([]byte, error) {
	ct, err := encryptValue(dataKey, plaintext)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(valueMagic)+keyIDLen+len(ct))
	out = append(out, valueMagic...)
	out = append(out, keyID...)
	return append(out, ct...), nil
}

// currentKeyID is the newest data key ID, or "" when the keyring is empty
// (no rotation has happened yet: values are still sealed with the master).
func (f *fsm) currentKeyID() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.newestKeyLocked()
}

func (f *fsm) newestKeyLocked() string {
	newest := ""
	for id := range f.keyring {
		if id > newest {
			newest = id
		}
	}
	return newest
}

func (f *fsm) wrappedKey(id string) ([]byte, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	w, ok := f.keyring[id]
	return w, ok
}

// staleKeyIDs lists every data key except the keysToKeep newest ones.
func (f *fsm) staleKeyIDs() []string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	ids := make([]string, 0, len(f.keyring))
	for id := range f.keyring {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) <= keysToKeep {
		return nil
	}
	return ids[:len(ids)-keysToKeep]
}

// indexKeyringLocked keeps f.keyring in sync with the keyring entries of
// f.data; called for every applied command and after a snapshot restore.
func (f *fsm) indexKeyringLocked(key string, value []byte, deleted bool) {
	if !strings.HasPrefix(key, keyringPrefix) {
		return
	}
	id := strings.TrimPrefix(key, keyringPrefix)
	if deleted {
		delete(f.keyring, id)
		return
	}
	f.keyring[id] = value
}

var errUnknownDataKey = errors.New("store: value sealed with an unknown data key")
