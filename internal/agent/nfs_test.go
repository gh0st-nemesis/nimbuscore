package agent

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

func TestNFSMounterMountsOnceAndReusesTheMount(t *testing.T) {
	volumesDir := filepath.Join(t.TempDir(), "volumes")
	mounted := map[string]bool{}
	var calls []string
	m := &nfsMounter{
		mount: func(source, target string, options []string) error {
			calls = append(calls, source+" "+target+" "+strings.Join(options, ","))
			mounted[target] = true
			return nil
		},
		isMounted: func(dir string) (bool, error) { return mounted[dir], nil },
	}
	src := &v1.NFSVolumeSource{Server: "nas.lan", Path: "/exports/app"}

	dir1, err := m.ensure(volumesDir, src)
	if err != nil {
		t.Fatal(err)
	}
	dir2, err := m.ensure(volumesDir, src)
	if err != nil {
		t.Fatal(err)
	}
	if dir1 != dir2 || len(calls) != 1 {
		t.Fatalf("expected one mount reused: dirs %s / %s, calls %v", dir1, dir2, calls)
	}
	if !strings.Contains(calls[0], "nas.lan:/exports/app") || !strings.Contains(calls[0], "vers=4.1") {
		t.Errorf("mount call = %q", calls[0])
	}
	if strings.HasPrefix(dir1, volumesDir+string(filepath.Separator)) {
		t.Errorf("NFS mount point %s is inside volumes-dir, where it could clash with a namespace", dir1)
	}

	other, _ := m.ensure(volumesDir, &v1.NFSVolumeSource{Server: "nas.lan", Path: "/exports/other", Version: "3"})
	if other == dir1 {
		t.Fatal("two different shares share a mount point")
	}
	if !strings.Contains(calls[1], "vers=3") {
		t.Errorf("version not passed: %q", calls[1])
	}
}

func TestNFSMounterReportsMountFailure(t *testing.T) {
	m := &nfsMounter{
		mount:     func(string, string, []string) error { return errors.New("access denied by server") },
		isMounted: func(string) (bool, error) { return false, nil },
	}
	if _, err := m.ensure(t.TempDir(), &v1.NFSVolumeSource{Server: "nas", Path: "/x"}); err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnescapeMountinfo(t *testing.T) {
	if got := unescapeMountinfo(`/mnt/with\040space`); got != "/mnt/with space" {
		t.Errorf("got %q", got)
	}
}

func TestEnsureVolumeDirRejectsTraversal(t *testing.T) {
	r := newProcessRuntime()
	r.volumesDir = t.TempDir()
	for _, c := range [][2]string{{"default", "../../etc"}, {"..", "x"}, {"default", "a/b"}} {
		if _, err := r.ensureVolumeDir(c[0], c[1]); err == nil {
			t.Errorf("ensureVolumeDir(%q, %q) accepted", c[0], c[1])
		}
	}
	if _, err := r.ensureVolumeDir("default", "data"); err != nil {
		t.Fatal(err)
	}
}

func TestVolumeSourceUsesNFSWhenSet(t *testing.T) {
	r := newProcessRuntime()
	r.volumesDir = filepath.Join(t.TempDir(), "volumes")
	r.nfs = &nfsMounter{
		mount:     func(string, string, []string) error { return nil },
		isMounted: func(string) (bool, error) { return false, nil },
	}
	nfsDir, err := r.volumeSource("default", &v1.VolumeMount{VolumeName: "shared", Nfs: &v1.NFSVolumeSource{Server: "nas", Path: "/x"}})
	if err != nil || !strings.Contains(nfsDir, "nfs-mounts") {
		t.Fatalf("NFS mount: %q, %v", nfsDir, err)
	}
	localDir, err := r.volumeSource("default", &v1.VolumeMount{VolumeName: "data"})
	if err != nil || !strings.HasSuffix(localDir, filepath.Join("default", "data")) {
		t.Fatalf("local volume: %q, %v", localDir, err)
	}
}
