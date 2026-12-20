package agent

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

// NFS volumes: the agent mounts each share once on the node, under
// <volumes-dir>/../nfs-mounts, and bind-mounts that directory into the
// containers using it, like a local volume directory. The node needs an NFS
// client (nfs-common on Debian/Ubuntu).

// nfsMounter mounts a share; replaced in tests.
type nfsMounter struct {
	mu sync.Mutex
	// mount runs mount(8); isMounted reports whether a directory is a mount
	// point. Both are swappable for tests.
	mount     func(source, target string, options []string) error
	isMounted func(dir string) (bool, error)
}

func newNFSMounter() *nfsMounter {
	return &nfsMounter{mount: execMount, isMounted: isMountPoint}
}

func execMount(source, target string, options []string) error {
	// Arguments are passed as separate argv entries (no shell), and the
	// apiserver validated server/path/version on volume creation.
	out, err := exec.Command("mount", "-t", "nfs", "-o", strings.Join(options, ","), source, target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mount -t nfs %s %s: %v: %s", source, target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// isMountPoint looks dir up in /proc/self/mountinfo.
func isMountPoint(dir string) (bool, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false, err
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 4 && unescapeMountinfo(fields[4]) == abs {
			return true, nil
		}
	}
	return false, sc.Err()
}

// unescapeMountinfo undoes the octal escapes (\040 for a space...) the
// kernel uses in mountinfo paths.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			var v int
			if _, err := fmt.Sscanf(s[i+1:i+4], "%03o", &v); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func nfsSourceString(src *v1.NFSVolumeSource) string {
	return src.GetServer() + ":" + src.GetPath()
}

// nfsMountDir is where the share is mounted on the node: one directory per
// server and path, named so that two shares never collide.
func nfsMountDir(volumesDir string, src *v1.NFSVolumeSource) string {
	sum := sha256.Sum256([]byte(nfsSourceString(src)))
	name := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '_'
	}, src.GetServer())
	return filepath.Join(filepath.Dir(filepath.Clean(volumesDir)), "nfs-mounts", name+"-"+hex.EncodeToString(sum[:])[:12])
}

// ensure mounts the share if it isn't yet and returns the node directory.
func (m *nfsMounter) ensure(volumesDir string, src *v1.NFSVolumeSource) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir, err := filepath.Abs(nfsMountDir(volumesDir, src))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("agent: create NFS mount point %s: %w", dir, err)
	}
	mounted, err := m.isMounted(dir)
	if err != nil {
		return "", fmt.Errorf("agent: check NFS mount %s: %w", dir, err)
	}
	if mounted {
		return dir, nil
	}
	version := src.GetVersion()
	if version == "" {
		version = "4.1"
	}
	if err := m.mount(nfsSourceString(src), dir, []string{"vers=" + version, "hard", "noatime"}); err != nil {
		return "", fmt.Errorf("agent: %w", err)
	}
	return dir, nil
}
