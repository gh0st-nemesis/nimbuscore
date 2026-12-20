package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

// Rollouts and automatic rollback.
//
// Every pod a deployment creates carries the hash of the template it was
// made from. When the template changes, the controller replaces outdated
// pods one at a time, each only once the pods already on the new template
// are running. The new template becomes the deployment's stable template
// once every replica runs it. If instead the rollout fails — a new pod
// fails, crash-loops, or the rollout outlives its progress deadline — the
// controller puts the stable template back (unless the deployment opted
// out with disable_auto_rollback) and rolls that out instead.

// TemplateHashLabel holds the hash of the template a pod was created from.
const TemplateHashLabel = "nimbuscore.io/template-hash"

const (
	defaultProgressDeadline = 5 * time.Minute
	// crashLoopRestarts restarts of a pod on the new template count as a
	// failed rollout.
	crashLoopRestarts = 3
)

// TemplateHash identifies a pod template (deterministic encoding).
func TemplateHash(t *v1.PodSpec) string {
	if t == nil {
		t = &v1.PodSpec{}
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(t)
	if err != nil {
		// Marshalling a valid message does not fail; never let a hash
		// error look like "same template".
		return "invalid"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

func progressDeadline(d *v1.Deployment) time.Duration {
	if s := d.GetSpec().GetProgressDeadlineSeconds(); s > 0 {
		return time.Duration(s) * time.Second
	}
	return defaultProgressDeadline
}

// podHash is the template hash a pod was created from; pods created before
// rollouts existed carry none and count as running the current template.
func podHash(p *v1.Pod, current string) string {
	if h := p.GetMetadata().GetLabels()[TemplateHashLabel]; h != "" {
		return h
	}
	return current
}

type rolloutState struct {
	outdated []*v1.Pod // pods on another template
	fresh    []*v1.Pod // pods on the current template
	running  int       // fresh pods running
	failure  string    // why the rollout failed, "" if it hasn't
}

// evaluateRollout looks at the deployment's pods, including those just
// removed for having failed (phase FAILED), which count as a failure of
// their template but not as pods.
func evaluateRollout(d *v1.Deployment, owned []*v1.Pod, hash string, status *v1.DeploymentStatus, now time.Time) rolloutState {
	var st rolloutState
	for _, p := range owned {
		failed := p.GetStatus().GetPhase() == v1.PodPhase_POD_PHASE_FAILED
		if podHash(p, hash) != hash {
			if !failed {
				st.outdated = append(st.outdated, p)
			}
			continue
		}
		if !failed {
			st.fresh = append(st.fresh, p)
		}
		switch {
		case p.GetStatus().GetPhase() == v1.PodPhase_POD_PHASE_RUNNING:
			st.running++
		case p.GetStatus().GetPhase() == v1.PodPhase_POD_PHASE_FAILED && st.failure == "":
			st.failure = fmt.Sprintf("pod %s failed: %s", p.GetMetadata().GetName(), p.GetStatus().GetMessage())
		}
		if p.GetStatus().GetRestartCount() >= crashLoopRestarts && st.failure == "" {
			st.failure = fmt.Sprintf("pod %s restarted %d times", p.GetMetadata().GetName(), p.GetStatus().GetRestartCount())
		}
	}
	if st.failure == "" && status.GetRolloutStartedUnix() > 0 {
		if elapsed := now.Sub(time.Unix(status.GetRolloutStartedUnix(), 0)); elapsed > progressDeadline(d) {
			st.failure = fmt.Sprintf("not every replica was running after %s", progressDeadline(d))
		}
	}
	return st
}

// nextStatus works out the deployment's rollout status for this reconcile
// and, when the rollout failed and a rollback is due, the template to put
// back (nil otherwise).
func nextStatus(d *v1.Deployment, prev *v1.DeploymentStatus, st rolloutState, hash string, want int, now time.Time) (*v1.DeploymentStatus, *v1.PodSpec) {
	next := &v1.DeploymentStatus{
		TemplateHash:       prev.GetTemplateHash(),
		StableTemplateHash: prev.GetStableTemplateHash(),
		StableTemplate:     prev.GetStableTemplate(),
		RolloutStartedUnix: prev.GetRolloutStartedUnix(),
		Message:            prev.GetMessage(),
		RollbackCount:      prev.GetRollbackCount(),
	}
	if next.TemplateHash != hash {
		next.TemplateHash = hash
		next.RolloutStartedUnix = now.Unix()
		next.Message = "rolling out template " + hash
		return next, nil
	}
	if next.RolloutStartedUnix == 0 {
		return next, nil // nothing in progress
	}

	if st.failure != "" {
		next.RolloutStartedUnix = 0
		stable := next.StableTemplate
		if d.GetSpec().GetDisableAutoRollback() || stable == nil || next.StableTemplateHash == hash {
			next.Message = "rollout failed: " + st.failure
			return next, nil
		}
		next.RollbackCount++
		next.Message = fmt.Sprintf("rolled back to template %s: %s", next.StableTemplateHash, st.failure)
		// The stable template becomes the one to roll out (TemplateHash
		// follows on the next reconcile, from the spec).
		return next, proto.Clone(stable).(*v1.PodSpec)
	}

	if len(st.outdated) == 0 && len(st.fresh) == want && st.running == want {
		next.RolloutStartedUnix = 0
		next.StableTemplateHash = hash
		next.StableTemplate = proto.Clone(d.GetSpec().GetTemplate()).(*v1.PodSpec)
		next.Message = "rollout complete"
	}
	return next, nil
}
