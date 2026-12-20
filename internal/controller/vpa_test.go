package controller

import (
	"context"
	"math"
	"testing"
	"time"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

type vpaHarness struct {
	t           *testing.T
	ctx         context.Context
	r           *VerticalAutoscaler
	deployments *registry.Registry[*v1.Deployment]
	pods        *registry.Registry[*v1.Pod]
	now         time.Time
}

func newVPAHarness(t *testing.T, mode v1.VerticalAutoscalingMode, requestMiB int64) *vpaHarness {
	s := store.NewMemStore()
	h := &vpaHarness{
		t: t, ctx: context.Background(), now: time.Unix(1_800_000_000, 0),
		deployments: registry.New(s, "deployments", func() *v1.Deployment { return &v1.Deployment{} }),
		pods:        registry.New(s, "pods", func() *v1.Pod { return &v1.Pod{} }),
	}
	h.r = NewVerticalAutoscaler(h.deployments, h.pods, 0)
	h.r.now = func() time.Time { return h.now }
	c := &v1.Container{Name: "app", Image: "app:1"}
	if requestMiB > 0 {
		c.Resources = &v1.ResourceRequirements{Requests: &v1.ResourceList{MemoryBytes: requestMiB << 20}}
	}
	h.deployments.Put(h.ctx, "default", "app", &v1.Deployment{ //nolint:errcheck
		Metadata: &v1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: &v1.DeploymentSpec{
			Replicas:            1,
			Template:            &v1.PodSpec{Containers: []*v1.Container{c}},
			VerticalAutoscaling: &v1.VerticalAutoscaling{Mode: mode},
		},
	})
	return h
}

func (h *vpaHarness) usage(mib int64) {
	h.pods.Put(h.ctx, "default", "app-0", &v1.Pod{ //nolint:errcheck
		Metadata: &v1.ObjectMeta{Name: "app-0", Namespace: "default", Labels: map[string]string{OwnerDeploymentLabel: "app"}},
		Status:   &v1.PodStatus{Phase: v1.PodPhase_POD_PHASE_RUNNING, MemoryUsageBytes: mib << 20},
	})
}

func (h *vpaHarness) tick(d time.Duration) *v1.Deployment {
	h.t.Helper()
	h.now = h.now.Add(d)
	dep, _ := h.deployments.Get(h.ctx, "default", "app")
	if err := h.r.reconcileOne(h.ctx, dep); err != nil {
		h.t.Fatal(err)
	}
	dep, _ = h.deployments.Get(h.ctx, "default", "app")
	return dep
}

func requestMiB(d *v1.Deployment) int64 {
	return d.GetSpec().GetTemplate().GetContainers()[0].GetResources().GetRequests().GetMemoryBytes() >> 20
}

func TestVPARecommendModeOnlyRecommends(t *testing.T) {
	h := newVPAHarness(t, v1.VerticalAutoscalingMode_VERTICAL_AUTOSCALING_MODE_RECOMMEND, 64)
	h.usage(200)
	d := h.tick(time.Hour)
	d = h.tick(time.Hour)
	// 200 MiB * 1.25 = 250, rounded up to a multiple of 16 MiB = 256.
	if got := d.Status.GetRecommendedMemoryBytes() >> 20; got != 256 {
		t.Fatalf("recommendation = %d MiB, want 256", got)
	}
	if requestMiB(d) != 64 {
		t.Fatal("RECOMMEND mode changed the template")
	}
}

func TestVPAAutoAppliesAfterCooldown(t *testing.T) {
	h := newVPAHarness(t, v1.VerticalAutoscalingMode_VERTICAL_AUTOSCALING_MODE_AUTO, 64)
	h.usage(200)
	if d := h.tick(time.Minute); requestMiB(d) != 64 {
		t.Fatal("applied on the very first observation")
	}
	d := h.tick(vpaCooldown)
	if requestMiB(d) != 256 {
		t.Fatalf("request after the cooldown = %d MiB, want 256", requestMiB(d))
	}
	// Usage barely moves: no churn.
	h.usage(210)
	if d := h.tick(vpaCooldown + time.Minute); requestMiB(d) != 256 {
		t.Fatalf("a change under %v%% rewrote the template: %d MiB", vpaMinChange*100, requestMiB(d))
	}
}

func TestVPAAutoStaysOffWithHorizontalAutoscaling(t *testing.T) {
	h := newVPAHarness(t, v1.VerticalAutoscalingMode_VERTICAL_AUTOSCALING_MODE_AUTO, 64)
	d, _ := h.deployments.Get(h.ctx, "default", "app")
	d.Spec.MaxReplicas = 5
	h.deployments.Put(h.ctx, "default", "app", d) //nolint:errcheck
	h.usage(200)
	h.tick(time.Minute)
	if d := h.tick(2 * vpaCooldown); requestMiB(d) != 64 || d.Status.GetRecommendedMemoryBytes() == 0 {
		t.Fatalf("with HPA on, AUTO should only recommend: request %d MiB, recommendation %d", requestMiB(d), d.Status.GetRecommendedMemoryBytes())
	}
}

func TestVPAPeakDecaysAndBoundsApply(t *testing.T) {
	if got := decayedPeak(1000, time.Unix(0, 0), time.Unix(0, 0).Add(peakHalfLife)); math.Abs(got-500) > 1 {
		t.Fatalf("peak after one half-life = %.0f, want 500", got)
	}
	cfg := &v1.VerticalAutoscaling{MinMemoryBytes: 128 << 20, MaxMemoryBytes: 512 << 20}
	if got := recommendMemory(10<<20, cfg) >> 20; got != 128 {
		t.Errorf("min bound: %d MiB", got)
	}
	if got := recommendMemory(2<<30, cfg) >> 20; got != 512 {
		t.Errorf("max bound: %d MiB", got)
	}
	if got := recommendMemory(1<<20, nil) >> 20; got != vpaFloorMemory>>20 {
		t.Errorf("floor: %d MiB", got)
	}
}

func TestVPAOffDoesNothing(t *testing.T) {
	h := newVPAHarness(t, v1.VerticalAutoscalingMode_VERTICAL_AUTOSCALING_MODE_OFF, 64)
	h.usage(500)
	if d := h.tick(time.Hour); d.GetStatus().GetRecommendedMemoryBytes() != 0 {
		t.Fatal("OFF mode wrote a recommendation")
	}
}

func TestVPARecommendsAndAppliesCPU(t *testing.T) {
	h := newVPAHarness(t, v1.VerticalAutoscalingMode_VERTICAL_AUTOSCALING_MODE_AUTO, 256)
	h.pods.Put(h.ctx, "default", "app-0", &v1.Pod{ //nolint:errcheck
		Metadata: &v1.ObjectMeta{Name: "app-0", Namespace: "default", Labels: map[string]string{OwnerDeploymentLabel: "app"}},
		Status:   &v1.PodStatus{Phase: v1.PodPhase_POD_PHASE_RUNNING, MemoryUsageBytes: 200 << 20, CpuMillicores: 400},
	})
	h.tick(time.Minute)
	d := h.tick(vpaCooldown)
	// 400m * 1.25 = 500m.
	if got := d.GetStatus().GetRecommendedCpuMillis(); got != 500 {
		t.Fatalf("CPU recommendation = %dm, want 500m", got)
	}
	if got := d.GetSpec().GetTemplate().GetContainers()[0].GetResources().GetRequests().GetCpuMillis(); got != 500 {
		t.Fatalf("CPU request after AUTO = %dm, want 500m", got)
	}
	if recommendCPU(1, &v1.VerticalAutoscaling{MaxCpuMillis: 300}) != vpaFloorCPU {
		t.Error("floor not applied")
	}
	if recommendCPU(10000, &v1.VerticalAutoscaling{MaxCpuMillis: 300}) != 300 {
		t.Error("max bound not applied")
	}
}
