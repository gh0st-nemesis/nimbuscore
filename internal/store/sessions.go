package store

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// revokedSessionPrefix holds the ids of dashboard sessions signed out before
// their expiry (internal, hidden from Get/List and so from backups). The
// value is the session's expiry in Unix seconds; past it the entry is
// useless and swept away.
const revokedSessionPrefix = "\x00nimbus/revoked-sessions/"

// RevokeSession records a signed-out session until expiresAt, on every
// replica (on a follower the write is forwarded like any other), and drops
// entries that have expired.
func (s *RaftStore) RevokeSession(ctx context.Context, id string, expiresAt time.Time) error {
	now := time.Now().Unix()
	for key, v := range s.fsm.list(revokedSessionPrefix) {
		if exp, err := strconv.ParseInt(string(v), 10, 64); err == nil && exp < now {
			if err := s.apply(ctx, command{Op: "delete", Key: key}); err != nil {
				return err
			}
		}
	}
	return s.apply(ctx, command{
		Op:    "put",
		Key:   revokedSessionPrefix + id,
		Value: []byte(strconv.FormatInt(expiresAt.Unix(), 10)),
	})
}

// SessionRevoked reports whether the session id was signed out.
func (s *RaftStore) SessionRevoked(id string) bool {
	if id == "" || strings.ContainsRune(id, '/') {
		return false
	}
	_, err := s.fsm.get(revokedSessionPrefix + id)
	return err == nil
}
