package cosign

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseReference(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]Reference{
		"nginx":                    {Registry: dockerHubRegistry, Repository: "library/nginx", Tag: "latest"},
		"nginx:1.27":               {Registry: dockerHubRegistry, Repository: "library/nginx", Tag: "1.27"},
		"bitnami/redis:7":          {Registry: dockerHubRegistry, Repository: "bitnami/redis", Tag: "7"},
		"docker.io/library/alpine": {Registry: dockerHubRegistry, Repository: "library/alpine", Tag: "latest"},
		"ghcr.io/org/app:v1":       {Registry: "ghcr.io", Repository: "org/app", Tag: "v1"},
		"localhost:5000/app@" + d:  {Registry: "localhost:5000", Repository: "app", Digest: d},
		"reg.example/a/b/c:t@" + d: {Registry: "reg.example", Repository: "a/b/c", Tag: "t", Digest: d},
	} {
		got, err := ParseReference(in)
		if err != nil || got != want {
			t.Errorf("ParseReference(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"app@sha256:short", "Upper/Case", ""} {
		if _, err := ParseReference(bad); err == nil {
			t.Errorf("ParseReference(%q) accepted", bad)
		}
	}
}

// fakeRegistry serves one repository with one tagged image, and optionally
// a cosign signature for it, behind a Bearer token challenge.
type fakeRegistry struct {
	srv       *httptest.Server
	repo      string
	manifest  []byte
	digest    string
	sigTag    []byte // .sig manifest, nil for none
	blobs     map[string][]byte
	manifests atomic.Int32
}

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func newFakeRegistry(t *testing.T, repo string) *fakeRegistry {
	f := &fakeRegistry{repo: repo, blobs: map[string][]byte{}}
	f.manifest = []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[]}`)
	f.digest = digestOf(f.manifest)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.URL.Query().Get("scope") != "repository:"+f.repo+":pull" {
				http.Error(w, "bad scope", http.StatusBadRequest)
				return
			}
			w.Write([]byte(`{"token":"tok123"}`)) //nolint:errcheck
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok123" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		prefix := "/v2/" + f.repo + "/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, prefix)
		switch {
		case rest == "manifests/v1" || rest == "manifests/"+f.digest:
			f.manifests.Add(1)
			w.Write(f.manifest) //nolint:errcheck
		case rest == "manifests/"+strings.Replace(f.digest, ":", "-", 1)+".sig" && f.sigTag != nil:
			w.Write(f.sigTag) //nolint:errcheck
		case strings.HasPrefix(rest, "blobs/") && f.blobs[strings.TrimPrefix(rest, "blobs/")] != nil:
			w.Write(f.blobs[strings.TrimPrefix(rest, "blobs/")]) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRegistry) host() string { return strings.TrimPrefix(f.srv.URL, "http://") }

// sign attaches a cosign-format signature of payload made with key.
func (f *fakeRegistry) sign(t *testing.T, key *ecdsa.PrivateKey, payload []byte) {
	t.Helper()
	h := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, key, h[:])
	if err != nil {
		t.Fatal(err)
	}
	pd := digestOf(payload)
	f.blobs[pd] = payload
	m := map[string]any{"schemaVersion": 2, "layers": []map[string]any{{
		"mediaType":   "application/vnd.dev.cosign.simplesigning.v1+json",
		"digest":      pd,
		"size":        len(payload),
		"annotations": map[string]string{signatureAnnotation: base64.StdEncoding.EncodeToString(sig)},
	}}}
	f.sigTag, _ = json.Marshal(m)
}

func payloadFor(dockerRef, digest string) []byte {
	return []byte(`{"critical":{"identity":{"docker-reference":"` + dockerRef + `"},"image":{"docker-manifest-digest":"` + digest + `"},"type":"cosign container image signature"},"optional":null}`)
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func verifierFor(f *fakeRegistry, keys ...*ecdsa.PrivateKey) *Verifier {
	reg := NewRegistry()
	reg.PlainHTTP = map[string]bool{f.host(): true}
	var pubs []*ecdsa.PublicKey
	for _, k := range keys {
		pubs = append(pubs, &k.PublicKey)
	}
	return NewVerifier(pubs, reg)
}

func TestVerifierAcceptsValidSignature(t *testing.T) {
	f := newFakeRegistry(t, "org/app")
	key := newKey(t)
	f.sign(t, key, payloadFor(f.host()+"/org/app", f.digest))
	v := verifierFor(f, newKey(t), key) // any trusted key may match

	if err := v.Verify(context.Background(), f.host()+"/org/app:v1"); err != nil {
		t.Fatalf("Verify(tag): %v", err)
	}
	if err := v.Verify(context.Background(), f.host()+"/org/app@"+f.digest); err != nil {
		t.Fatalf("Verify(digest): %v", err)
	}
}

func TestVerifierRejects(t *testing.T) {
	trusted, other := newKey(t), newKey(t)
	cases := map[string]func(f *fakeRegistry){
		"unsigned":      func(f *fakeRegistry) {},
		"untrusted key": func(f *fakeRegistry) { f.sign(t, other, payloadFor(f.host()+"/org/app", f.digest)) },
		"other digest": func(f *fakeRegistry) {
			f.sign(t, trusted, payloadFor(f.host()+"/org/app", "sha256:"+strings.Repeat("b", 64)))
		},
		"other repository": func(f *fakeRegistry) { f.sign(t, trusted, payloadFor(f.host()+"/org/evil", f.digest)) },
		"wrong payload type": func(f *fakeRegistry) {
			f.sign(t, trusted, []byte(strings.Replace(string(payloadFor(f.host()+"/org/app", f.digest)), "cosign container image signature", "other", 1)))
		},
		"tampered payload blob": func(f *fakeRegistry) {
			f.sign(t, trusted, payloadFor(f.host()+"/org/app", f.digest))
			for d := range f.blobs {
				f.blobs[d] = payloadFor(f.host()+"/org/app", "sha256:"+strings.Repeat("c", 64))
			}
		},
	}
	for name, setup := range cases {
		f := newFakeRegistry(t, "org/app")
		setup(f)
		if err := verifierFor(f, trusted).Verify(context.Background(), f.host()+"/org/app:v1"); err == nil {
			t.Errorf("%s: Verify accepted the image", name)
		}
	}

	f := newFakeRegistry(t, "org/app")
	f.sign(t, trusted, payloadFor(f.host()+"/org/app", f.digest))
	if err := verifierFor(f, trusted).Verify(context.Background(), f.host()+"/org/app@sha256:"+strings.Repeat("d", 64)); err == nil {
		t.Error("a pinned digest the registry doesn't serve was accepted")
	}
}

func TestVerifierCachesSuccess(t *testing.T) {
	f := newFakeRegistry(t, "org/app")
	key := newKey(t)
	f.sign(t, key, payloadFor(f.host()+"/org/app", f.digest))
	v := verifierFor(f, key)
	now := time.Unix(1_800_000_000, 0)
	v.Now = func() time.Time { return now }
	img := f.host() + "/org/app:v1"
	for i := 0; i < 3; i++ {
		if err := v.Verify(context.Background(), img); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.manifests.Load(); got != 1 {
		t.Fatalf("registry hit %d times for 3 verifications within the cache TTL, want 1", got)
	}
	now = now.Add(v.CacheTTL + time.Second)
	if err := v.Verify(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	if got := f.manifests.Load(); got != 2 {
		t.Fatalf("cache not expired: %d registry hits, want 2", got)
	}
}

func TestLoadPublicKeys(t *testing.T) {
	k1, k2 := newKey(t), newKey(t)
	var pemBytes []byte
	for _, k := range []*ecdsa.PrivateKey{k1, k2} {
		der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
		pemBytes = append(pemBytes, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})...)
	}
	p := filepath.Join(t.TempDir(), "cosign.pub")
	os.WriteFile(p, pemBytes, 0o644) //nolint:errcheck
	keys, err := LoadPublicKeys(p)
	if err != nil || len(keys) != 2 {
		t.Fatalf("LoadPublicKeys = %d keys, %v", len(keys), err)
	}
	empty := filepath.Join(t.TempDir(), "empty.pub")
	os.WriteFile(empty, []byte("nothing"), 0o644) //nolint:errcheck
	if _, err := LoadPublicKeys(empty); err == nil {
		t.Error("a file without a key was accepted")
	}
}

func TestLoadDockerConfigSendsBasicAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		http.NotFound(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	cfg := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(cfg, []byte(`{"auths":{"https://`+host+`":{"auth":"dXNlcjpwYXNz"}}}`), 0o600) //nolint:errcheck
	reg := NewRegistry()
	reg.PlainHTTP = map[string]bool{host: true}
	if err := reg.LoadDockerConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ref, _ := ParseReference(host + "/org/app:v1")
	reg.ResolveDigest(context.Background(), ref) //nolint:errcheck
	if gotAuth != "Basic dXNlcjpwYXNz" {
		t.Errorf("Authorization = %q", gotAuth)
	}
}

func TestPinDigest(t *testing.T) {
	d := "sha256:" + strings.Repeat("e", 64)
	for in, want := range map[string]string{
		"nginx:1.27":            "nginx@" + d,
		"nginx":                 "nginx@" + d,
		"localhost:5000/app:v1": "localhost:5000/app@" + d,
		"ghcr.io/org/app@sha256:" + strings.Repeat("f", 64): "ghcr.io/org/app@" + d,
	} {
		if got := PinDigest(in, d); got != want {
			t.Errorf("PinDigest(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolvePinsTheVerifiedDigest(t *testing.T) {
	f := newFakeRegistry(t, "org/app")
	key := newKey(t)
	f.sign(t, key, payloadFor(f.host()+"/org/app", f.digest))
	pinned, err := verifierFor(f, key).Resolve(context.Background(), f.host()+"/org/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	if pinned != f.host()+"/org/app@"+f.digest {
		t.Fatalf("Resolve = %q", pinned)
	}
	// The pinned reference verifies too (and stays the same).
	again, err := verifierFor(f, key).Resolve(context.Background(), pinned)
	if err != nil || again != pinned {
		t.Fatalf("Resolve(pinned) = %q, %v", again, err)
	}
}
