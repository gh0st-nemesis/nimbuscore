package cosign

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

const (
	maxManifestBytes = 4 << 20
	maxPayloadBytes  = 1 << 20
)

var manifestAccept = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// errNotFound means the registry answered 404 (no such tag or blob).
var errNotFound = errors.New("not found")

// Registry talks to OCI distribution registries, anonymously or with the
// credentials of a Docker config file, following the Bearer token
// challenge most public registries use.
type Registry struct {
	HTTP *http.Client
	// PlainHTTP lists registries reached over http:// instead of https://
	// (tests, local registries).
	PlainHTTP map[string]bool
	auths     map[string]string // registry host -> base64("user:password")

	mu     sync.Mutex
	tokens map[string]string // registry + scope -> bearer token
}

// NewRegistry returns a client using http.DefaultClient's transport.
func NewRegistry() *Registry {
	return &Registry{HTTP: &http.Client{}, tokens: map[string]string{}, auths: map[string]string{}}
}

// LoadDockerConfig reads registry credentials from a Docker config.json
// ({"auths": {"ghcr.io": {"auth": "base64(user:pass)"}}}).
func (c *Registry) LoadDockerConfig(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfg struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("cosign: parse %s: %w", path, err)
	}
	for host, a := range cfg.Auths {
		host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
		host = strings.TrimSuffix(strings.SplitN(host, "/", 2)[0], "/")
		if host == "index.docker.io" || host == "docker.io" {
			host = dockerHubRegistry
		}
		c.auths[host] = a.Auth
	}
	return nil
}

func (c *Registry) baseURL(registry string) string {
	if c.PlainHTTP[registry] {
		return "http://" + registry
	}
	return "https://" + registry
}

// do sends req, answering a 401 Bearer challenge once with a token.
func (c *Registry) do(ctx context.Context, registry, repository, method, path, accept string) (*http.Response, error) {
	scope := "repository:" + repository + ":pull"
	send := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL(registry)+path, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		c.mu.Lock()
		token := c.tokens[registry+" "+scope]
		c.mu.Unlock()
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else if auth := c.auths[registry]; auth != "" {
			req.Header.Set("Authorization", "Basic "+auth)
		}
		return c.HTTP.Do(req)
	}
	resp, err := send()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	resp.Body.Close()
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return nil, fmt.Errorf("registry %s: unauthorized", registry)
	}
	token, err := c.fetchToken(ctx, registry, challenge, scope)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.tokens[registry+" "+scope] = token
	c.mu.Unlock()
	return send()
}

func parseChallenge(h string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(h[len("bearer "):], ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			out[strings.ToLower(k)] = strings.Trim(v, `"`)
		}
	}
	return out
}

func (c *Registry) fetchToken(ctx context.Context, registry, challenge, scope string) (string, error) {
	params := parseChallenge(challenge)
	realm := params["realm"]
	u, err := url.Parse(realm)
	if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && c.PlainHTTP[registry])) {
		return "", fmt.Errorf("registry %s: unusable token realm %q", registry, realm)
	}
	q := u.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", scope)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	if auth := c.auths[registry]; auth != "" {
		req.Header.Set("Authorization", "Basic "+auth)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("registry %s: token: %w", registry, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry %s: token endpoint answered %d", registry, resp.StatusCode)
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok); err != nil {
		return "", fmt.Errorf("registry %s: token: %w", registry, err)
	}
	if tok.Token == "" {
		tok.Token = tok.AccessToken
	}
	if tok.Token == "" {
		return "", fmt.Errorf("registry %s: empty token", registry)
	}
	return tok.Token, nil
}

// get fetches path and returns its body (at most limit bytes).
func (c *Registry) get(ctx context.Context, ref Reference, path, accept string, limit int64) ([]byte, http.Header, error) {
	resp, err := c.do(ctx, ref.Registry, ref.Repository, http.MethodGet, path, accept)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("registry %s: GET %s: status %d", ref.Registry, path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(body)) > limit {
		return nil, nil, fmt.Errorf("registry %s: %s is larger than %d bytes", ref.Registry, path, limit)
	}
	return body, resp.Header, nil
}

// ResolveDigest returns the manifest digest ref points to: its own digest
// if pinned, otherwise the one the registry serves for its tag. The digest
// is always recomputed from the manifest bytes, never taken on the
// registry's word alone.
func (c *Registry) ResolveDigest(ctx context.Context, ref Reference) (string, error) {
	target := ref.Tag
	if ref.Digest != "" {
		target = ref.Digest
	}
	body, _, err := c.get(ctx, ref, "/v2/"+ref.Repository+"/manifests/"+target, manifestAccept, maxManifestBytes)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return "", fmt.Errorf("image %s not found in its registry", ref)
		}
		return "", err
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if ref.Digest != "" && digest != ref.Digest {
		return "", fmt.Errorf("registry %s served a manifest whose digest is %s, not the pinned %s", ref.Registry, digest, ref.Digest)
	}
	return digest, nil
}

// signatureLayer is one cosign signature in the .sig manifest.
type signatureLayer struct {
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations"`
}

const signatureAnnotation = "dev.cosignproject.cosign/signature"

// signatures lists the (payload, signature) pairs attached to digest.
func (c *Registry) signatures(ctx context.Context, ref Reference, digest string) ([]signedPayload, error) {
	tag := strings.Replace(digest, ":", "-", 1) + ".sig"
	body, _, err := c.get(ctx, ref, "/v2/"+ref.Repository+"/manifests/"+tag, "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json", maxManifestBytes)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var m struct {
		Layers []signatureLayer `json:"layers"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("parse signature manifest: %w", err)
	}
	var out []signedPayload
	for _, l := range m.Layers {
		sigB64 := l.Annotations[signatureAnnotation]
		if sigB64 == "" || !digestRE.MatchString(l.Digest) || l.Size > maxPayloadBytes {
			continue
		}
		sig, err := base64.StdEncoding.DecodeString(sigB64)
		if err != nil {
			continue
		}
		payload, _, err := c.get(ctx, ref, "/v2/"+ref.Repository+"/blobs/"+l.Digest, "", maxPayloadBytes)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(payload)
		if "sha256:"+hex.EncodeToString(sum[:]) != l.Digest {
			continue // the registry served something else than the layer named
		}
		out = append(out, signedPayload{payload: payload, signature: sig})
	}
	return out, nil
}

type signedPayload struct {
	payload   []byte
	signature []byte
}
