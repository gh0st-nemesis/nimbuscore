package admission

import (
	"context"
	"errors"
	"testing"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

type pinningVerifier struct{ fail bool }

func (p pinningVerifier) Verify(context.Context, string) error { return nil }
func (p pinningVerifier) Resolve(_ context.Context, image string) (string, error) {
	if p.fail {
		return "", errors.New("unsigned")
	}
	return image + "@sha256:abc", nil
}

type plainVerifier struct{}

func (plainVerifier) Verify(context.Context, string) error { return nil }

func TestImageSignaturePolicyPinsResolvedImages(t *testing.T) {
	spec := &v1.PodSpec{Containers: []*v1.Container{{Name: "app", Image: "app"}}}
	if err := NewImageSignaturePolicy(pinningVerifier{}).Admit(context.Background(), &Request{Spec: spec}); err != nil {
		t.Fatal(err)
	}
	if spec.Containers[0].Image != "app@sha256:abc" {
		t.Fatalf("image = %q, want it pinned to the verified digest", spec.Containers[0].Image)
	}

	spec = &v1.PodSpec{Containers: []*v1.Container{{Name: "app", Image: "app"}}}
	if err := NewImageSignaturePolicy(pinningVerifier{fail: true}).Admit(context.Background(), &Request{Spec: spec}); err == nil {
		t.Fatal("an unverifiable image was admitted")
	}

	spec = &v1.PodSpec{Containers: []*v1.Container{{Name: "app", Image: "app:v1"}}}
	if err := NewImageSignaturePolicy(plainVerifier{}).Admit(context.Background(), &Request{Spec: spec}); err != nil || spec.Containers[0].Image != "app:v1" {
		t.Fatalf("a verifier that cannot pin changed the image: %q, %v", spec.Containers[0].Image, err)
	}
}
