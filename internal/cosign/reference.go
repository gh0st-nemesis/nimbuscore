// Package cosign verifies container image signatures made with cosign's
// key-pair mode (cosign sign --key): the signature lives in the image's own
// registry, as the tag sha256-<digest>.sig, and signs a "simple signing"
// payload that names the image's manifest digest. Keyless signatures
// (Fulcio certificates and the Rekor transparency log) are not supported.
package cosign

import (
	"fmt"
	"regexp"
	"strings"
)

// Reference is a parsed image reference.
type Reference struct {
	Registry   string // host[:port], "registry-1.docker.io" for Docker Hub
	Repository string // e.g. "library/nginx"
	Tag        string // empty when Digest is set and no tag was given
	Digest     string // "sha256:<hex>", empty unless pinned
}

const dockerHubRegistry = "registry-1.docker.io"

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// ParseReference understands the forms containerd accepts: "nginx",
// "nginx:1.27", "org/app:v1", "ghcr.io/org/app:v1", "host:5000/app@sha256:…".
func ParseReference(ref string) (Reference, error) {
	var r Reference
	rest := ref
	if strings.TrimSpace(ref) == "" {
		return Reference{}, fmt.Errorf("cosign: empty image reference")
	}
	if i := strings.Index(rest, "@"); i >= 0 {
		r.Digest = rest[i+1:]
		rest = rest[:i]
		if !digestRE.MatchString(r.Digest) {
			return Reference{}, fmt.Errorf("cosign: invalid digest in %q", ref)
		}
	}
	// A tag is after the last ':' that comes after the last '/'.
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		r.Tag = rest[i+1:]
		rest = rest[:i]
	}
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	first, remainder, hasSlash := strings.Cut(rest, "/")
	if hasSlash && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Registry, r.Repository = first, remainder
	} else {
		r.Registry, r.Repository = dockerHubRegistry, rest
		if !strings.Contains(rest, "/") {
			r.Repository = "library/" + rest
		}
	}
	if r.Registry == "docker.io" || r.Registry == "index.docker.io" {
		r.Registry = dockerHubRegistry
	}
	if r.Repository == "" || strings.HasSuffix(r.Repository, "/") || strings.ToLower(r.Repository) != r.Repository {
		return Reference{}, fmt.Errorf("cosign: invalid repository in %q", ref)
	}
	return r, nil
}

// String is the canonical form, used in error messages.
func (r Reference) String() string {
	s := r.Registry + "/" + r.Repository
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// dockerReference is how cosign names the repository in its payload.
func (r Reference) dockerReference() string {
	if r.Registry == dockerHubRegistry {
		return "index.docker.io/" + r.Repository
	}
	return r.Registry + "/" + r.Repository
}
