package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeBackup(t *testing.T, f backupFile) string {
	t.Helper()
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "b.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadBackupFileValidates(t *testing.T) {
	good := backupFile{Kind: backupKind, Version: 1, CreatedAt: time.Now(), Entries: []backupEntry{{Key: "/registry/secrets/default/db", Value: []byte("x")}}}
	f, err := readBackupFile(writeBackup(t, good))
	if err != nil || len(f.Entries) != 1 || string(f.Entries[0].Value) != "x" {
		t.Fatalf("readBackupFile(valid) = %+v, %v", f, err)
	}
	for name, bad := range map[string]backupFile{
		"wrong kind":    {Kind: "Other", Version: 1},
		"wrong version": {Kind: backupKind, Version: 2},
		"internal key":  {Kind: backupKind, Version: 1, Entries: []backupEntry{{Key: "\x00nimbus/keyring/x"}}},
	} {
		if _, err := readBackupFile(writeBackup(t, bad)); err == nil {
			t.Errorf("%s: readBackupFile accepted it", name)
		}
	}
}

func TestPrintBackupSummaryCountsKinds(t *testing.T) {
	var buf bytes.Buffer
	printBackupSummary(&buf, []backupEntry{
		{Key: "/registry/deployments/default/a"}, {Key: "/registry/deployments/default/b"}, {Key: "/registry/nodes/n1"},
	})
	out := buf.String()
	if !strings.Contains(out, "deployments  2") || !strings.Contains(out, "nodes        1") {
		t.Errorf("summary:\n%s", out)
	}
}

func TestConfirm(t *testing.T) {
	for in, want := range map[string]bool{"y\n": true, "oui\n": true, "\n": false, "n\n": false, "": false} {
		if got := confirm(strings.NewReader(in), &bytes.Buffer{}, "?"); got != want {
			t.Errorf("confirm(%q) = %v, want %v", in, got, want)
		}
	}
}
