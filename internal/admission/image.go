package admission

import (
	"context"
	"fmt"
)

type ImageVerifier interface {
	Verify(ctx context.Context, imageRef string) error
}

// ImageResolver is an ImageVerifier that can also say which immutable
// reference (name@digest) it verified. The policy then writes that
// reference into the spec, so nodes run exactly the verified image.
type ImageResolver interface {
	Resolve(ctx context.Context, imageRef string) (string, error)
}

type ImageSignaturePolicy struct {
	verifier ImageVerifier
}

func NewImageSignaturePolicy(verifier ImageVerifier) *ImageSignaturePolicy {
	return &ImageSignaturePolicy{verifier: verifier}
}

func (p *ImageSignaturePolicy) Admit(ctx context.Context, req *Request) error {
	resolver, canPin := p.verifier.(ImageResolver)
	for _, c := range req.Spec.GetContainers() {
		if canPin {
			pinned, err := resolver.Resolve(ctx, c.GetImage())
			if err != nil {
				return fmt.Errorf("container %q: image %q: %w", c.GetName(), c.GetImage(), err)
			}
			c.Image = pinned
			continue
		}
		if err := p.verifier.Verify(ctx, c.GetImage()); err != nil {
			return fmt.Errorf("container %q: image %q: %w", c.GetName(), c.GetImage(), err)
		}
	}
	return nil
}
