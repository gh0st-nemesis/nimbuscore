package controller

import (
	"context"
	"fmt"
	"log"
	"math"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
)

// VerticalAutoscaler sizes the memory and CPU requests of a deployment's
// containers from what its pods use.
//
// For each resource it follows a peak of the pods' usage that decays by half every
// peakHalfLife, so a spike counts for about a day and then fades, and
// recommends that peak plus headroom, rounded up and clamped to the
// deployment's bounds. In AUTO mode it writes the recommendation into the
// template when it differs enough from the current request and the last
// change is old enough; that edit is an ordinary rollout, so a size that
// makes the pods fail is rolled back like any other bad template.
type VerticalAutoscaler struct {
	deployments *registry.Registry[*v1.Deployment]
	pods        *registry.Registry[*v1.Pod]
	resync      time.Duration
	now         func() time.Time
}

const (
	peakHalfLife   = 24 * time.Hour
	vpaHeadroom    = 1.25
	vpaRoundTo     = 16 << 20 // 16 MiB
	vpaMinChange   = 0.2      // apply only beyond a 20% difference
	vpaCooldown    = 30 * time.Minute
	vpaFloorMemory = 32 << 20 // never recommend under 32 MiB
	vpaRoundCPU    = 10       // millicores
	vpaFloorCPU    = 10       // never recommend under 10m
)

func NewVerticalAutoscaler(deployments *registry.Registry[*v1.Deployment], pods *registry.Registry[*v1.Pod], resync time.Duration) *VerticalAutoscaler {
	if resync <= 0 {
		resync = 30 * time.Second
	}
	return &VerticalAutoscaler{deployments: deployments, pods: pods, resync: resync, now: time.Now}
}

func (r *VerticalAutoscaler) Name() string { return "vertical-autoscaler" }

func (r *VerticalAutoscaler) Reconcile(ctx context.Context) error {
	ticker := time.NewTicker(r.resync)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			deployments, err := r.deployments.List(ctx, "")
			if err != nil {
				log.Printf("vertical-autoscaler: list deployments: %v", err)
				continue
			}
			for _, d := range deployments {
				if err := r.reconcileOne(ctx, d); err != nil {
					log.Printf("vertical-autoscaler: %s/%s: %v", d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), err)
				}
			}
		}
	}
}

// decayedPeak is the peak observed at updated, decayed to now.
func decayedPeak(peak int64, updated, now time.Time) float64 {
	if peak <= 0 || updated.IsZero() {
		return 0
	}
	elapsed := now.Sub(updated)
	if elapsed <= 0 {
		return float64(peak)
	}
	return float64(peak) * math.Pow(0.5, float64(elapsed)/float64(peakHalfLife))
}

// recommendCPU turns a CPU peak (millicores) into a request.
func recommendCPU(peak float64, cfg *v1.VerticalAutoscaling) int64 {
	want := int64(math.Ceil(peak*vpaHeadroom/vpaRoundCPU)) * vpaRoundCPU
	if want < vpaFloorCPU {
		want = vpaFloorCPU
	}
	if min := cfg.GetMinCpuMillis(); min > 0 && want < min {
		want = min
	}
	if max := cfg.GetMaxCpuMillis(); max > 0 && want > max {
		want = max
	}
	return want
}

// recommendMemory turns a peak into a request.
func recommendMemory(peak float64, cfg *v1.VerticalAutoscaling) int64 {
	want := int64(math.Ceil(peak*vpaHeadroom/vpaRoundTo)) * vpaRoundTo
	if want < vpaFloorMemory {
		want = vpaFloorMemory
	}
	if min := cfg.GetMinMemoryBytes(); min > 0 && want < min {
		want = min
	}
	if max := cfg.GetMaxMemoryBytes(); max > 0 && want > max {
		want = max
	}
	return want
}

func (r *VerticalAutoscaler) reconcileOne(ctx context.Context, d *v1.Deployment) error {
	cfg := d.GetSpec().GetVerticalAutoscaling()
	if cfg.GetMode() == v1.VerticalAutoscalingMode_VERTICAL_AUTOSCALING_MODE_OFF {
		return nil
	}
	now := r.now()

	all, err := r.pods.List(ctx, d.GetMetadata().GetNamespace())
	if err != nil {
		return err
	}
	// Per container: the agents report one figure per pod, so divide it
	// evenly among the pod's containers.
	containers := len(d.GetSpec().GetTemplate().GetContainers())
	if containers == 0 {
		return nil
	}
	var sample, cpuSample int64
	for _, p := range all {
		if p.GetMetadata().GetLabels()[OwnerDeploymentLabel] != d.GetMetadata().GetName() ||
			p.GetStatus().GetPhase() != v1.PodPhase_POD_PHASE_RUNNING {
			continue
		}
		if m := p.GetStatus().GetMemoryUsageBytes() / int64(containers); m > sample {
			sample = m
		}
		if c := p.GetStatus().GetCpuMillicores() / int64(containers); c > cpuSample {
			cpuSample = c
		}
	}

	current, err := r.deployments.Get(ctx, d.GetMetadata().GetNamespace(), d.GetMetadata().GetName())
	if err != nil {
		return fmt.Errorf("re-fetch deployment: %w", err)
	}
	if current.Status == nil {
		current.Status = &v1.DeploymentStatus{}
	}
	st := current.Status
	lastUpdate := time.Unix(st.GetMemoryPeakUpdatedUnix(), 0)
	peak := decayedPeak(st.GetMemoryPeakBytes(), lastUpdate, now)
	cpuPeak := decayedPeak(st.GetCpuPeakMillicores(), lastUpdate, now)
	if float64(cpuSample) > cpuPeak {
		cpuPeak = float64(cpuSample)
	}
	if st.GetMemoryPeakUpdatedUnix() == 0 {
		// First observation: start the cooldown, so nothing is applied
		// before the peak has been watched for a while.
		st.VerticalAppliedUnix = now.Unix()
	}
	if float64(sample) > peak {
		peak = float64(sample)
	}
	if peak <= 0 {
		return nil // nothing running yet
	}
	st.MemoryPeakBytes = int64(peak)
	st.CpuPeakMillicores = int64(cpuPeak)
	st.MemoryPeakUpdatedUnix = now.Unix()
	st.RecommendedMemoryBytes = recommendMemory(peak, cfg)
	st.RecommendedCpuMillis = 0
	if cpuPeak > 0 {
		st.RecommendedCpuMillis = recommendCPU(cpuPeak, cfg)
	}

	ns, name := d.GetMetadata().GetNamespace(), d.GetMetadata().GetName()
	if cfg.GetMode() == v1.VerticalAutoscalingMode_VERTICAL_AUTOSCALING_MODE_AUTO {
		switch {
		case current.GetSpec().GetMaxReplicas() > 0:
			// Both autoscalers read memory: resizing the pods would make
			// the horizontal one change replicas for the same signal.
			log.Printf("vertical-autoscaler: %s/%s: AUTO ignored while horizontal autoscaling (max_replicas) is on; recommending only", ns, name)
		case now.Sub(time.Unix(st.GetVerticalAppliedUnix(), 0)) < vpaCooldown:
			// Too soon after the last change, or after observing started:
			// the peak needs time to mean something.
		case st.GetRolloutStartedUnix() > 0:
			// Let the rollout in progress finish first.
		default:
			if r.apply(current, st.RecommendedMemoryBytes, st.RecommendedCpuMillis) {
				st.VerticalAppliedUnix = now.Unix()
				log.Printf("vertical-autoscaler: %s/%s: requests set to %d MiB / %dm CPU per container (peaks %d MiB / %dm)",
					ns, name, st.RecommendedMemoryBytes>>20, st.RecommendedCpuMillis, int64(peak)>>20, int64(cpuPeak))
			}
		}
	}
	return r.deployments.Put(ctx, ns, name, current)
}

// apply sets each container's memory request (and CPU request when a CPU
// recommendation exists) where it differs from the recommendation by more
// than vpaMinChange; limits below a new request are raised with it. It
// reports whether the template changed.
func (r *VerticalAutoscaler) apply(d *v1.Deployment, wantMem, wantCPU int64) bool {
	tmpl := proto.Clone(d.GetSpec().GetTemplate()).(*v1.PodSpec)
	changed := false
	differs := func(have, want int64) bool {
		return want > 0 && (have <= 0 || math.Abs(float64(want-have))/float64(have) > vpaMinChange)
	}
	for _, c := range tmpl.GetContainers() {
		if c.Resources == nil {
			c.Resources = &v1.ResourceRequirements{}
		}
		if c.Resources.Requests == nil {
			c.Resources.Requests = &v1.ResourceList{}
		}
		req, lim := c.Resources.Requests, c.Resources.GetLimits()
		if differs(req.GetMemoryBytes(), wantMem) {
			req.MemoryBytes = wantMem
			if lim != nil && lim.GetMemoryBytes() > 0 && lim.GetMemoryBytes() < wantMem {
				lim.MemoryBytes = wantMem
			}
			changed = true
		}
		if differs(req.GetCpuMillis(), wantCPU) {
			req.CpuMillis = wantCPU
			if lim != nil && lim.GetCpuMillis() > 0 && lim.GetCpuMillis() < wantCPU {
				lim.CpuMillis = wantCPU
			}
			changed = true
		}
	}
	if changed {
		d.Spec.Template = tmpl
	}
	return changed
}
