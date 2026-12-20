package cosign

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// simpleSigning is cosign's signed payload.
type simpleSigning struct {
	Critical struct {
		Identity struct {
			DockerReference string `json:"docker-reference"`
		} `json:"identity"`
		Image struct {
			DockerManifestDigest string `json:"docker-manifest-digest"`
		} `json:"image"`
		Type string `json:"type"`
	} `json:"critical"`
}

const simpleSigningType = "cosign container image signature"

// Verifier admits an image when one of its cosign signatures, made for its
// exact manifest digest and repository, verifies with one of the keys.
type Verifier struct {
	Keys     []*ecdsa.PublicKey
	Registry *Registry
	// CacheTTL keeps a successful verification of a tag for that long, so
	// scaling a deployment doesn't hit the registry for every pod.
	CacheTTL time.Duration
	Now      func() time.Time

	mu    sync.Mutex
	cache map[string]cachedVerification // image ref -> result
}

type cachedVerification struct {
	digest string
	until  time.Time
}

// NewVerifier verifies with keys, through reg.
func NewVerifier(keys []*ecdsa.PublicKey, reg *Registry) *Verifier {
	return &Verifier{Keys: keys, Registry: reg, CacheTTL: 5 * time.Minute, Now: time.Now, cache: map[string]cachedVerification{}}
}

// Verify implements admission.ImageVerifier.
func (v *Verifier) Verify(ctx context.Context, image string) error {
	_, err := v.verifiedDigest(ctx, image)
	return err
}

// Resolve verifies image and returns it pinned to the digest that was
// verified (repository@sha256:…), so the node runs exactly what was
// checked even if the tag moves afterwards. Implements
// admission.ImageResolver.
func (v *Verifier) Resolve(ctx context.Context, image string) (string, error) {
	digest, err := v.verifiedDigest(ctx, image)
	if err != nil {
		return "", err
	}
	return PinDigest(image, digest), nil
}

// PinDigest rewrites image to name@digest, dropping any tag.
func PinDigest(image, digest string) string {
	name := image
	if i := strings.Index(name, "@"); i >= 0 {
		name = name[:i]
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name + "@" + digest
}

func (v *Verifier) verifiedDigest(ctx context.Context, image string) (string, error) {
	v.mu.Lock()
	c, cached := v.cache[image]
	v.mu.Unlock()
	if cached && v.Now().Before(c.until) {
		return c.digest, nil
	}

	ref, err := ParseReference(image)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	digest, err := v.Registry.ResolveDigest(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("cosign: %w", err)
	}
	sigs, err := v.Registry.signatures(ctx, ref, digest)
	if err != nil {
		return "", fmt.Errorf("cosign: fetch signatures of %s: %w", ref, err)
	}
	if len(sigs) == 0 {
		return "", fmt.Errorf("cosign: %s (%s) has no cosign signature", ref, digest)
	}
	var lastErr error
	for _, s := range sigs {
		if lastErr = v.check(s, ref, digest); lastErr == nil {
			v.mu.Lock()
			v.cache[image] = cachedVerification{digest: digest, until: v.Now().Add(v.CacheTTL)}
			v.mu.Unlock()
			return digest, nil
		}
	}
	return "", fmt.Errorf("cosign: no valid signature for %s (%s): %w", ref, digest, lastErr)
}

func (v *Verifier) check(s signedPayload, ref Reference, digest string) error {
	h := sha256.Sum256(s.payload)
	verified := false
	for _, k := range v.Keys {
		if ecdsa.VerifyASN1(k, h[:], s.signature) {
			verified = true
			break
		}
	}
	if !verified {
		return errors.New("signature does not match any trusted key")
	}
	// Only now that the payload is known to come from a key holder is it
	// worth reading: it must name this very image.
	var p simpleSigning
	if err := json.Unmarshal(s.payload, &p); err != nil {
		return fmt.Errorf("signed payload: %w", err)
	}
	if p.Critical.Type != simpleSigningType {
		return fmt.Errorf("signed payload has type %q", p.Critical.Type)
	}
	if p.Critical.Image.DockerManifestDigest != digest {
		return fmt.Errorf("signature is for %s, not %s", p.Critical.Image.DockerManifestDigest, digest)
	}
	if got := p.Critical.Identity.DockerReference; got != "" && got != ref.dockerReference() && got != ref.Registry+"/"+ref.Repository {
		return fmt.Errorf("signature is for repository %s, not %s", got, ref.dockerReference())
	}
	return nil
}

// LoadPublicKeys reads one or more PEM "PUBLIC KEY" blocks (ECDSA, as
// written by cosign generate-key-pair) from each file.
func LoadPublicKeys(paths ...string) ([]*ecdsa.PublicKey, error) {
	var keys []*ecdsa.PublicKey
	for _, path := range paths {
		rest, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		found := 0
		for {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if block.Type != "PUBLIC KEY" {
				continue
			}
			pub, err := x509.ParsePKIXPublicKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("cosign: %s: %w", path, err)
			}
			ec, ok := pub.(*ecdsa.PublicKey)
			if !ok {
				return nil, fmt.Errorf("cosign: %s: only ECDSA keys are supported (cosign's default)", path)
			}
			keys = append(keys, ec)
			found++
		}
		if found == 0 {
			return nil, fmt.Errorf("cosign: %s holds no PUBLIC KEY block", path)
		}
	}
	return keys, nil
}
