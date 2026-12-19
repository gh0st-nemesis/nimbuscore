package agent

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestValidPathElement(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", "../etc", `a\b`, "a\x00b"} {
		if validPathElement(bad) {
			t.Errorf("validPathElement(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{"default", "data", "my-app.v2", "..dots-inside.."} {
		if !validPathElement(good) {
			t.Errorf("validPathElement(%q) = false, want true", good)
		}
	}
}

func TestOpenVolumeRejectsMissingOrInvalidIdentity(t *testing.T) {
	base := t.TempDir()
	for _, c := range [][2]string{{"", "data"}, {"default", ""}, {"..", "data"}, {"../..", "etc"}, {"default", "../other"}} {
		if root, err := openVolume(base, c[0], c[1]); err == nil {
			root.Close()
			t.Errorf("openVolume(%q, %q) succeeded, want rejection", c[0], c[1])
		}
	}
}

func TestFilesHandlerWriteReadDeleteRoundTrip(t *testing.T) {
	dir := t.TempDir()
	handler := NewFilesHandler(dir)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	writeReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/files/write?namespace=default&name=data&path=index.html", bytes.NewBufferString("hello volume"))
	resp, err := http.DefaultClient.Do(writeReq)
	if err != nil {
		t.Fatalf("write request: %v", err)
	}
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("write status = %d, want 204", resp.StatusCode)
	}

	readResp, err := http.Get(srv.URL + "/files/read?namespace=default&name=data&path=index.html")
	if err != nil {
		t.Fatalf("read request: %v", err)
	}
	defer readResp.Body.Close()
	if readResp.StatusCode != http.StatusOK {
		t.Fatalf("read status = %d, want 200", readResp.StatusCode)
	}
	buf := make([]byte, 64)
	n, _ := readResp.Body.Read(buf)
	if string(buf[:n]) != "hello volume" {
		t.Errorf("read content = %q, want %q", string(buf[:n]), "hello volume")
	}

	listResp, err := http.Get(srv.URL + "/files/list?namespace=default&name=data")
	if err != nil {
		t.Fatalf("list request: %v", err)
	}
	defer listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d, want 200", listResp.StatusCode)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/files/delete?namespace=default&name=data&path=index.html", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("delete request: %v", err)
	}
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", delResp.StatusCode)
	}

	if _, err := os.Stat(filepath.Join(dir, "default", "data", "index.html")); !os.IsNotExist(err) {
		t.Error("file still exists on disk after delete")
	}
}

func TestFilesHandlerReadRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	// Write a file outside the volumes dir entirely, to make sure it can't be read through it.
	secretDir := t.TempDir()
	secretPath := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("top secret"), 0o644); err != nil {
		t.Fatalf("seed secret file: %v", err)
	}

	handler := NewFilesHandler(dir)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	rel := filepath.ToSlash(filepath.Join("..", "..", filepath.Base(secretDir), "secret.txt"))
	resp, err := http.Get(srv.URL + "/files/read?namespace=default&name=data&path=" + rel)
	if err != nil {
		t.Fatalf("read request: %v", err)
	}
	if resp.StatusCode == http.StatusOK {
		t.Fatal("read succeeded on a path-traversal attempt, want rejection")
	}
}

// TestFilesHandlerRejectsNamespaceTraversal covers the identity half of the
// request: a namespace like "../.." used to move the volume directory itself
// outside of the volumes dir, which the relative-path check never saw.
func TestFilesHandlerRejectsNamespaceTraversal(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "volumes")
	if err := os.MkdirAll(filepath.Join(parent, "outside"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside", "secret.txt"), []byte("top secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(NewFilesHandler(dir))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/files/read?namespace=..&name=outside&path=secret.txt")
	if err != nil {
		t.Fatalf("read request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("read status = %d, want 400 for a namespace-traversal attempt", resp.StatusCode)
	}
}

// TestFilesHandlerRejectsSymlinkEscape covers a container that mounts the
// volume and plants a symlink pointing outside of it: reads and writes
// through that link must be refused, while deleting the link itself works.
func TestFilesHandlerRejectsSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("top secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	volDir := filepath.Join(dir, "default", "data")
	if err := os.MkdirAll(volDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(volDir, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	srv := httptest.NewServer(NewFilesHandler(dir))
	defer srv.Close()

	readResp, err := http.Get(srv.URL + "/files/read?namespace=default&name=data&path=escape/secret.txt")
	if err != nil {
		t.Fatalf("read request: %v", err)
	}
	readResp.Body.Close()
	if readResp.StatusCode == http.StatusOK {
		t.Fatal("read through an escaping symlink succeeded, want rejection")
	}

	writeReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/files/write?namespace=default&name=data&path=escape/secret.txt", bytes.NewBufferString("pwned"))
	writeResp, err := http.DefaultClient.Do(writeReq)
	if err != nil {
		t.Fatalf("write request: %v", err)
	}
	writeResp.Body.Close()
	if writeResp.StatusCode == http.StatusNoContent {
		t.Fatal("write through an escaping symlink succeeded, want rejection")
	}
	if b, _ := os.ReadFile(secret); string(b) != "top secret" {
		t.Fatalf("file outside the volume was modified: %q", b)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/files/delete?namespace=default&name=data&path=escape", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("delete request: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete of the symlink itself: status = %d, want 204", delResp.StatusCode)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("deleting the symlink removed its target: %v", err)
	}
}
