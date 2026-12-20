package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
)

type rolloutHarness struct {
	t           *testing.T
	ctx         context.Context
	r           *DeploymentReconciler
	deployments *registry.Registry[*v1.Deployment]
	pods        *registry.Registry[*v1.Pod]
	now         time.Time
}

func newRolloutHarness(t *testing.T, replicas int32) *rolloutHarness {
	r, deployments, pods, nodes := newTestReconciler()
	h := &rolloutHarness{t: t, ctx: context.Background(), r: r, deployments: deployments, pods: pods, now: time.Unix(1_800_000_000, 0)}
	r.now = func() time.Time { return h.now }
	seedReadyNode(t, h.ctx, nodes, "node-1")
	d := &v1.Deployment{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: &v1.DeploymentSpec{
			Replicas: replicas,
			Selector: map[string]string{"app": "web"},
			Template: template("nginx:1"),
		},
	}
	if err := deployments.Put(h.ctx, "default", "web", d); err != nil {
		t.Fatal(err)
	}
	return h
}

func template(image string) *v1.PodSpec {
	return &v1.PodSpec{Containers: []*v1.Container{{Name: "web", Image: image}}}
}

func (h *rolloutHarness) deployment() *v1.Deployment {
	d, err := h.deployments.Get(h.ctx, "default", "web")
	if err != nil {
		h.t.Fatal(err)
	}
	return d
}

func (h *rolloutHarness) reconcile() {
	h.t.Helper()
	h.now = h.now.Add(5 * time.Second)
	if err := h.r.reconcileOne(h.ctx, h.deployment()); err != nil {
		h.t.Fatalf("reconcileOne: %v", err)
	}
}

// runAll marks every pod running (what the agent would report).
func (h *rolloutHarness) runAll() {
	pods, _ := h.pods.List(h.ctx, "default")
	for _, p := range pods {
		if p.Status.Phase != v1.PodPhase_POD_PHASE_RUNNING || !p.Status.Ready {
			p.Status.Phase = v1.PodPhase_POD_PHASE_RUNNING
			p.Status.Ready = true
			h.pods.Put(h.ctx, "default", p.Metadata.Name, p) //nolint:errcheck
		}
	}
}

func (h *rolloutHarness) settle(rounds int) {
	for i := 0; i < rounds; i++ {
		h.reconcile()
		h.runAll()
	}
}

func (h *rolloutHarness) images() map[string]int {
	pods, _ := h.pods.List(h.ctx, "default")
	out := map[string]int{}
	for _, p := range pods {
		out[p.Spec.Containers[0].Image]++
	}
	return out
}

func (h *rolloutHarness) setImage(image string) {
	d := h.deployment()
	d.Spec.Template = template(image)
	if err := h.deployments.Put(h.ctx, "default", "web", d); err != nil {
		h.t.Fatal(err)
	}
}

func TestRolloutCompletesAndRecordsStableTemplate(t *testing.T) {
	h := newRolloutHarness(t, 3)
	h.settle(3)
	st := h.deployment().Status
	if st.GetMessage() != "rollout complete" || st.GetStableTemplateHash() != TemplateHash(template("nginx:1")) {
		t.Fatalf("after first rollout: %+v", st)
	}

	h.setImage("nginx:2")
	h.reconcile()
	if got := h.images(); got["nginx:1"] != 2 {
		t.Fatalf("first step replaced more than one pod at once: %v", got)
	}
	h.reconcile() // recreates the replaced pod on the new template
	h.reconcile() // the new pod is not running yet: nothing else is replaced
	if got := h.images(); got["nginx:1"] != 2 || got["nginx:2"] != 1 {
		t.Fatalf("replaced another pod before the new one was running: %v", got)
	}
	h.settle(8)
	if got := h.images(); got["nginx:2"] != 3 {
		t.Fatalf("rollout did not finish: %v", got)
	}
	st = h.deployment().Status
	if st.GetMessage() != "rollout complete" || st.GetStableTemplateHash() != TemplateHash(template("nginx:2")) || st.GetRolloutStartedUnix() != 0 {
		t.Fatalf("after second rollout: %+v", st)
	}
}

func TestCrashLoopingRolloutIsRolledBack(t *testing.T) {
	h := newRolloutHarness(t, 2)
	h.settle(3)

	h.setImage("nginx:broken")
	h.reconcile() // replaces one pod
	h.reconcile() // creates it on the broken template
	pods, _ := h.pods.List(h.ctx, "default")
	for _, p := range pods {
		if p.Spec.Containers[0].Image == "nginx:broken" {
			p.Status.Phase = v1.PodPhase_POD_PHASE_RUNNING
			p.Status.Ready = true
			p.Status.RestartCount = crashLoopRestarts
			h.pods.Put(h.ctx, "default", p.Metadata.Name, p) //nolint:errcheck
		}
	}
	h.reconcile()

	d := h.deployment()
	if d.Spec.Template.Containers[0].Image != "nginx:1" {
		t.Fatalf("template after a crash-looping rollout = %s, want it rolled back to nginx:1", d.Spec.Template.Containers[0].Image)
	}
	if !strings.HasPrefix(d.Status.GetMessage(), "rolled back") || d.Status.GetRollbackCount() != 1 {
		t.Fatalf("status = %+v", d.Status)
	}
	if got := h.images(); got["nginx:broken"] != 0 {
		t.Fatalf("pods of the failed template left running: %v", got)
	}
	h.settle(6)
	if got := h.images(); got["nginx:1"] != 2 {
		t.Fatalf("not back to two healthy replicas: %v", got)
	}
	if h.deployment().Status.GetMessage() != "rollout complete" {
		t.Fatalf("rollback's own rollout did not complete: %+v", h.deployment().Status)
	}
}

func TestStalledRolloutIsRolledBackAfterDeadline(t *testing.T) {
	h := newRolloutHarness(t, 1)
	h.settle(3)
	d := h.deployment()
	d.Spec.ProgressDeadlineSeconds = 60
	d.Spec.Template = template("nginx:never-starts")
	h.deployments.Put(h.ctx, "default", "web", d) //nolint:errcheck

	for i := 0; i < 10; i++ { // 50s: still within the deadline
		h.reconcile()
	}
	if h.deployment().Spec.Template.Containers[0].Image != "nginx:never-starts" {
		t.Fatal("rolled back before the progress deadline")
	}
	for i := 0; i < 4; i++ {
		h.reconcile()
	}
	if got := h.deployment().Spec.Template.Containers[0].Image; got != "nginx:1" {
		t.Fatalf("template = %s after the deadline, want nginx:1", got)
	}
}

func TestFailedRolloutWithoutAutoRollbackStaysPut(t *testing.T) {
	h := newRolloutHarness(t, 1)
	h.settle(3)
	d := h.deployment()
	d.Spec.DisableAutoRollback = true
	d.Spec.Template = template("nginx:broken")
	h.deployments.Put(h.ctx, "default", "web", d) //nolint:errcheck
	h.reconcile()
	h.reconcile()
	pods, _ := h.pods.List(h.ctx, "default")
	for _, p := range pods {
		p.Status.Phase = v1.PodPhase_POD_PHASE_FAILED
		h.pods.Put(h.ctx, "default", p.Metadata.Name, p) //nolint:errcheck
	}
	h.reconcile()
	d = h.deployment()
	if d.Spec.Template.Containers[0].Image != "nginx:broken" {
		t.Fatal("rolled back although disable_auto_rollback is set")
	}
	if !strings.HasPrefix(d.Status.GetMessage(), "rollout failed") {
		t.Fatalf("status message = %q", d.Status.GetMessage())
	}
}

func TestPodsWithoutTemplateHashAreAdoptedWithoutRestart(t *testing.T) {
	h := newRolloutHarness(t, 2)
	for i, name := range []string{"web-0", "web-1"} {
		_ = i
		h.pods.Put(h.ctx, "default", name, &v1.Pod{ //nolint:errcheck
			Metadata: &v1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{OwnerDeploymentLabel: "web", "app": "web"}},
			Spec:     template("nginx:1"),
			Status:   &v1.PodStatus{Phase: v1.PodPhase_POD_PHASE_RUNNING, Ready: true},
		})
	}
	h.reconcile()
	h.reconcile()
	for _, name := range []string{"web-0", "web-1"} {
		if _, err := h.pods.Get(h.ctx, "default", name); err != nil {
			t.Fatalf("pre-existing pod %s was restarted on upgrade: %v", name, err)
		}
	}
	if h.deployment().Status.GetMessage() != "rollout complete" {
		t.Fatalf("status = %+v", h.deployment().Status)
	}

	// Adopted pods must still be replaced by a later template change.
	h.setImage("nginx:2")
	h.settle(10)
	if got := h.images(); got["nginx:1"] != 0 || got["nginx:2"] != 2 {
		t.Fatalf("adopted pods were not rolled to the new template: %v", got)
	}
}

func TestTemplateHashIsStable(t *testing.T) {
	a := &v1.PodSpec{Containers: []*v1.Container{{Name: "c", Image: "x", Env: map[string]string{"A": "1", "B": "2", "C": "3"}}}}
	for i := 0; i < 20; i++ {
		b := &v1.PodSpec{Containers: []*v1.Container{{Name: "c", Image: "x", Env: map[string]string{"C": "3", "A": "1", "B": "2"}}}}
		if TemplateHash(a) != TemplateHash(b) {
			t.Fatal("hash depends on map order")
		}
	}
	if TemplateHash(a) == TemplateHash(template("x")) {
		t.Fatal("different templates share a hash")
	}
}

func TestRolloutWaitsForReadiness(t *testing.T) {
	h := newRolloutHarness(t, 2)
	h.settle(4)
	h.setImage("nginx:2")
	h.reconcile() // replaces one pod
	h.reconcile() // recreates it on the new template
	pods, _ := h.pods.List(h.ctx, "default")
	for _, p := range pods {
		if p.Spec.Containers[0].Image == "nginx:2" {
			p.Status.Phase = v1.PodPhase_POD_PHASE_RUNNING
			p.Status.Ready = false                           // running, but its readiness probe fails
			h.pods.Put(h.ctx, "default", p.Metadata.Name, p) //nolint:errcheck
		}
	}
	for i := 0; i < 5; i++ {
		h.reconcile()
	}
	if got := h.images(); got["nginx:1"] != 1 {
		t.Fatalf("replaced another pod while the new one was running but not ready: %v", got)
	}
}
