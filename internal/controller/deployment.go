package controller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
	"github.com/gh0st-nemesis/nimbuscore/internal/scheduler"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

const OwnerDeploymentLabel = "nimbuscore.io/owner-deployment"

type DeploymentReconciler struct {
	deployments *registry.Registry[*v1.Deployment]
	pods        *registry.Registry[*v1.Pod]
	nodes       *registry.Registry[*v1.Node]
	volumes     *registry.Registry[*v1.Volume]
	scheduler   scheduler.Scheduler
	resync      time.Duration
	now         func() time.Time
}

func NewDeploymentReconciler(
	deployments *registry.Registry[*v1.Deployment],
	pods *registry.Registry[*v1.Pod],
	nodes *registry.Registry[*v1.Node],
	volumes *registry.Registry[*v1.Volume],
	sched scheduler.Scheduler,
	resync time.Duration,
) *DeploymentReconciler {
	if resync <= 0 {
		resync = 5 * time.Second
	}
	return &DeploymentReconciler{deployments: deployments, pods: pods, nodes: nodes, volumes: volumes, scheduler: sched, resync: resync, now: time.Now}
}

func (r *DeploymentReconciler) Name() string { return "deployment-controller" }

func (r *DeploymentReconciler) Reconcile(ctx context.Context) error {
	ticker := time.NewTicker(r.resync)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.reconcileAll(ctx)
		}
	}
}

func (r *DeploymentReconciler) reconcileAll(ctx context.Context) {
	deployments, err := r.deployments.List(ctx, "")
	if err != nil {
		log.Printf("deployment-controller: list deployments: %v", err)
		return
	}
	for _, d := range deployments {
		if err := r.reconcileOne(ctx, d); err != nil {
			log.Printf("deployment-controller: %s/%s: %v", d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), err)
		}
	}
}

func (r *DeploymentReconciler) reconcileOne(ctx context.Context, d *v1.Deployment) error {
	owned, failedPods, err := r.ownedPodsAndFailures(ctx, d)
	if err != nil {
		return fmt.Errorf("list owned pods: %w", err)
	}

	allMounts := d.GetSpec().GetTemplate().GetVolumes()
	// Only node-local volumes pin a deployment to one node and one replica;
	// NFS volumes are reachable from every node.
	mounts, nfsSources, err := r.splitVolumes(ctx, d.GetMetadata().GetNamespace(), allMounts)
	if err != nil {
		return fmt.Errorf("resolve volumes: %w", err)
	}

	want := int(d.GetSpec().GetReplicas())
	if len(mounts) > 0 && want > 1 {
		log.Printf("deployment-controller: %s/%s: clamping replicas %d to 1, volume-backed deployments cannot scale beyond a single replica",
			d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), want)
		want = 1
	}
	have := len(owned)

	switch {
	case have < want:
		claimedNode := ""
		if len(mounts) > 0 {
			node, err := r.resolveVolumeNode(ctx, d.GetMetadata().GetNamespace(), mounts)
			if err != nil {
				return fmt.Errorf("resolve volume node: %w", err)
			}
			claimedNode = node
		}
		// Fill the first free ordinal indices rather than starting from
		// len(owned): if a non-last replica was deleted (e.g. pod -1 out of
		// -0/-1/-2), len(owned) is still 2, and using that as the next index
		// would generate "-2" again — colliding with (and silently
		// overwriting, since Put is an upsert) the pod that's still there,
		// leaving the actual gap at "-1" unfilled forever.
		occupied := make(map[int]bool, len(owned))
		prefix := d.GetMetadata().GetName() + "-"
		for _, p := range owned {
			if idx, err := strconv.Atoi(strings.TrimPrefix(p.GetMetadata().GetName(), prefix)); err == nil {
				occupied[idx] = true
			}
		}
		toCreate := want - have
		for i := 0; toCreate > 0; i++ {
			if occupied[i] {
				continue
			}
			pod := r.newPod(d, i)
			attachNFSSources(pod, nfsSources)
			if claimedNode != "" {
				pod.Spec.NodeName = claimedNode
			}
			if err := r.pods.Put(ctx, pod.GetMetadata().GetNamespace(), pod.GetMetadata().GetName(), pod); err != nil {
				return fmt.Errorf("create pod: %w", err)
			}
			log.Printf("deployment-controller: %s/%s: created %s", d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), pod.GetMetadata().GetName())
			toCreate--
		}
	case have > want:
		for i := want; i < have; i++ {
			p := owned[i]
			if err := r.pods.Delete(ctx, p.GetMetadata().GetNamespace(), p.GetMetadata().GetName()); err != nil {
				return fmt.Errorf("delete pod: %w", err)
			}
			log.Printf("deployment-controller: %s/%s: deleted %s", d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), p.GetMetadata().GetName())
		}
	}

	owned, err = r.ownedPods(ctx, d)
	if err != nil {
		return fmt.Errorf("re-list owned pods: %w", err)
	}

	if err := r.scheduleUnassigned(ctx, owned); err != nil {
		log.Printf("deployment-controller: %s/%s: schedule: %v", d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), err)
	}

	if len(mounts) > 0 {
		if err := r.claimVolumeNodes(ctx, d, mounts, owned); err != nil {
			log.Printf("deployment-controller: %s/%s: claim volume node: %v", d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), err)
		}
	}

	var ready int32
	for _, p := range owned {
		if p.GetStatus().GetPhase() == v1.PodPhase_POD_PHASE_RUNNING && p.GetStatus().GetReady() {
			ready++
		}
	}

	hash := TemplateHash(d.GetSpec().GetTemplate())
	now := r.now()
	if err := r.labelLegacyPods(ctx, d, owned, hash); err != nil {
		return fmt.Errorf("label pods created before rollouts: %w", err)
	}
	rollout := evaluateRollout(d, append(owned, failedPods...), hash, d.GetStatus(), now)

	current, err := r.deployments.Get(ctx, d.GetMetadata().GetNamespace(), d.GetMetadata().GetName())
	if err != nil {
		return fmt.Errorf("re-fetch deployment before status update: %w", err)
	}
	if TemplateHash(current.GetSpec().GetTemplate()) != hash {
		// Edited while we were working: the next reconcile starts over
		// from the new template.
		return nil
	}
	// current, just re-read: its status carries what other controllers
	// wrote since d was listed.
	status, rollbackTo := nextStatus(current, current.GetStatus(), rollout, hash, want, now)
	status.Replicas = int32(len(owned))
	status.ReadyReplicas = ready
	current.Status = status

	ns, name := d.GetMetadata().GetNamespace(), d.GetMetadata().GetName()
	if rollbackTo != nil {
		log.Printf("deployment-controller: %s/%s: %s", ns, name, status.GetMessage())
		current.Spec.Template = rollbackTo
		if err := r.deployments.Put(ctx, ns, name, current); err != nil {
			return err
		}
		// Remove the failing pods now rather than one by one: they are
		// what the rollback is getting away from.
		for _, p := range rollout.fresh {
			if err := r.pods.Delete(ctx, p.GetMetadata().GetNamespace(), p.GetMetadata().GetName()); err != nil {
				return fmt.Errorf("delete pod of the failed template: %w", err)
			}
		}
		return nil
	}
	if status.GetMessage() != d.GetStatus().GetMessage() {
		log.Printf("deployment-controller: %s/%s: %s", ns, name, status.GetMessage())
	}

	// Rolling replacement: one outdated pod at a time, and only once every
	// pod already on the new template is running, so a broken template
	// never takes down more than one replica before it is caught.
	if len(rollout.outdated) > 0 && rollout.failure == "" && rollout.running == len(rollout.fresh) {
		p := rollout.outdated[0]
		if err := r.pods.Delete(ctx, p.GetMetadata().GetNamespace(), p.GetMetadata().GetName()); err != nil {
			return fmt.Errorf("replace outdated pod: %w", err)
		}
		log.Printf("deployment-controller: %s/%s: replacing %s (template %s -> %s)", ns, name, p.GetMetadata().GetName(), podHash(p, hash), hash)
	}

	return r.deployments.Put(ctx, ns, name, current)
}

func (r *DeploymentReconciler) ownedPods(ctx context.Context, d *v1.Deployment) ([]*v1.Pod, error) {
	owned, _, err := r.ownedPodsAndFailures(ctx, d)
	return owned, err
}

// ownedPodsAndFailures is ownedPods that also returns the pods it just
// removed for having failed, which the rollout logic counts as a failure of
// the template they ran.
func (r *DeploymentReconciler) ownedPodsAndFailures(ctx context.Context, d *v1.Deployment) ([]*v1.Pod, []*v1.Pod, error) {
	var failed []*v1.Pod
	all, err := r.pods.List(ctx, d.GetMetadata().GetNamespace())
	if err != nil {
		return nil, nil, err
	}

	owned := all[:0]
	for _, p := range all {
		if p.GetMetadata().GetLabels()[OwnerDeploymentLabel] != d.GetMetadata().GetName() {
			continue
		}

		if nodeName := p.GetSpec().GetNodeName(); nodeName != "" {
			ready, err := r.nodeReady(ctx, nodeName)
			if err != nil {
				return nil, nil, err
			}
			if !ready {
				log.Printf("deployment-controller: %s/%s: evicting %s from dead node %s",
					d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), p.GetMetadata().GetName(), nodeName)
				if err := r.pods.Delete(ctx, p.GetMetadata().GetNamespace(), p.GetMetadata().GetName()); err != nil {
					return nil, nil, err
				}
				continue
			}
		}

		if phase := p.GetStatus().GetPhase(); phase == v1.PodPhase_POD_PHASE_SUCCEEDED || phase == v1.PodPhase_POD_PHASE_FAILED {
			log.Printf("deployment-controller: %s/%s: replacing %s, reached terminal phase %s",
				d.GetMetadata().GetNamespace(), d.GetMetadata().GetName(), p.GetMetadata().GetName(), phase)
			if err := r.pods.Delete(ctx, p.GetMetadata().GetNamespace(), p.GetMetadata().GetName()); err != nil {
				return nil, nil, err
			}
			if phase == v1.PodPhase_POD_PHASE_FAILED {
				failed = append(failed, p)
			}
			continue
		}

		owned = append(owned, p)
	}
	return owned, failed, nil
}

func (r *DeploymentReconciler) nodeReady(ctx context.Context, name string) (bool, error) {
	node, err := r.nodes.Get(ctx, "", name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return node.GetStatus().GetReady(), nil
}

type nodeResourceUsage struct {
	cpuMillis    int64
	memoryBytes  int64
	accelerators map[string]int64
	ports        map[int32]bool
}

func (r *DeploymentReconciler) nodeUsage(ctx context.Context) (map[string]nodeResourceUsage, error) {
	return computeNodeUsage(ctx, r.pods)
}

func computeNodeUsage(ctx context.Context, pods *registry.Registry[*v1.Pod]) (map[string]nodeResourceUsage, error) {
	all, err := pods.List(ctx, "")
	if err != nil {
		return nil, err
	}

	usage := make(map[string]nodeResourceUsage)
	for _, p := range all {
		nodeName := p.GetSpec().GetNodeName()
		if nodeName == "" {
			continue
		}
		u := usage[nodeName]
		if u.accelerators == nil {
			u.accelerators = make(map[string]int64)
		}
		if u.ports == nil {
			u.ports = make(map[int32]bool)
		}
		for _, c := range p.GetSpec().GetContainers() {
			u.cpuMillis += c.GetResources().GetRequests().GetCpuMillis()
			u.memoryBytes += c.GetResources().GetRequests().GetMemoryBytes()
			for name, count := range c.GetResources().GetRequests().GetAccelerators() {
				u.accelerators[name] += count
			}
			for _, port := range c.GetContainerPorts() {
				u.ports[port] = true
			}
		}
		usage[nodeName] = u
	}
	return usage, nil
}

func (r *DeploymentReconciler) scheduleUnassigned(ctx context.Context, pods []*v1.Pod) error {
	var unassigned []*v1.Pod
	for _, p := range pods {
		if p.GetSpec().GetNodeName() == "" {
			unassigned = append(unassigned, p)
		}
	}
	if len(unassigned) == 0 {
		return nil
	}

	usage, err := r.nodeUsage(ctx)
	if err != nil {
		return fmt.Errorf("compute node usage: %w", err)
	}

	candidates, err := buildNodeCandidates(ctx, r.nodes, usage)
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}

	for _, p := range unassigned {
		if err := schedulePod(ctx, r.pods, r.scheduler, candidates, p); err != nil {
			return err
		}
	}
	return nil
}

// resolveVolumeNode returns the node a set of VolumeMounts is already pinned
// to, if any of the referenced Volumes has already been claimed by a node.
// Hostpath volumes are node-local, so once claimed every pod using them must
// land on that same node.
func (r *DeploymentReconciler) resolveVolumeNode(ctx context.Context, namespace string, mounts []*v1.VolumeMount) (string, error) {
	for _, m := range mounts {
		vol, err := r.volumes.Get(ctx, namespace, m.GetVolumeName())
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return "", err
		}
		if nodeName := vol.GetStatus().GetNodeName(); nodeName != "" {
			return nodeName, nil
		}
	}
	return "", nil
}

// claimVolumeNodes stamps the node a Deployment's volumes were scheduled onto
// back onto the Volume objects themselves (first pod to use a volume claims
// it for that node, permanently), and records ownership so a volume can't be
// silently shared between two different Deployments.
func (r *DeploymentReconciler) claimVolumeNodes(ctx context.Context, d *v1.Deployment, mounts []*v1.VolumeMount, owned []*v1.Pod) error {
	if len(mounts) == 0 {
		return nil
	}
	namespace := d.GetMetadata().GetNamespace()

	var nodeName string
	for _, p := range owned {
		if n := p.GetSpec().GetNodeName(); n != "" {
			nodeName = n
			break
		}
	}
	if nodeName == "" {
		return nil
	}

	for _, m := range mounts {
		vol, err := r.volumes.Get(ctx, namespace, m.GetVolumeName())
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return err
		}
		if vol.GetStatus().GetNodeName() != "" {
			continue
		}
		if vol.Status == nil {
			vol.Status = &v1.VolumeStatus{}
		}
		vol.Status.NodeName = nodeName
		if vol.Metadata.Labels == nil {
			vol.Metadata.Labels = make(map[string]string, 1)
		}
		vol.Metadata.Labels[OwnerDeploymentLabel] = d.GetMetadata().GetName()
		if err := r.volumes.Put(ctx, namespace, vol.GetMetadata().GetName(), vol); err != nil {
			return err
		}
		log.Printf("deployment-controller: %s/%s: claimed volume %s onto node %s", namespace, d.GetMetadata().GetName(), m.GetVolumeName(), nodeName)
	}
	return nil
}

// labelLegacyPods gives pods created before rollouts existed (no template
// hash) the hash of the template they were running when first seen: the
// last one the controller recorded, or the current one on the very first
// reconcile after the upgrade. Without a persisted label they would match
// whatever the template becomes and never be replaced.
func (r *DeploymentReconciler) labelLegacyPods(ctx context.Context, d *v1.Deployment, owned []*v1.Pod, current string) error {
	adopt := d.GetStatus().GetTemplateHash()
	if adopt == "" {
		adopt = current
	}
	for _, p := range owned {
		if p.GetMetadata().GetLabels()[TemplateHashLabel] != "" {
			continue
		}
		if p.Metadata.Labels == nil {
			p.Metadata.Labels = map[string]string{}
		}
		p.Metadata.Labels[TemplateHashLabel] = adopt
		if err := r.pods.Put(ctx, p.GetMetadata().GetNamespace(), p.GetMetadata().GetName(), p); err != nil {
			return err
		}
	}
	return nil
}

// splitVolumes separates a template's mounts into node-local ones and the
// NFS sources of the others, by volume name. A mount whose Volume doesn't
// exist (yet) counts as node-local, as before NFS volumes existed.
func (r *DeploymentReconciler) splitVolumes(ctx context.Context, namespace string, mounts []*v1.VolumeMount) ([]*v1.VolumeMount, map[string]*v1.NFSVolumeSource, error) {
	var local []*v1.VolumeMount
	nfs := map[string]*v1.NFSVolumeSource{}
	for _, m := range mounts {
		vol, err := r.volumes.Get(ctx, namespace, m.GetVolumeName())
		switch {
		case err == nil && vol.GetSpec().GetNfs() != nil:
			nfs[m.GetVolumeName()] = vol.GetSpec().GetNfs()
		case err == nil || errors.Is(err, store.ErrNotFound):
			local = append(local, m)
		default:
			return nil, nil, err
		}
	}
	return local, nfs, nil
}

// attachNFSSources tells the agent which mounts are NFS shares.
func attachNFSSources(pod *v1.Pod, sources map[string]*v1.NFSVolumeSource) {
	for _, m := range pod.GetSpec().GetVolumes() {
		if src, ok := sources[m.GetVolumeName()]; ok {
			m.Nfs = proto.Clone(src).(*v1.NFSVolumeSource)
		}
	}
}

func (r *DeploymentReconciler) newPod(d *v1.Deployment, index int) *v1.Pod {
	labels := make(map[string]string, len(d.GetSpec().GetSelector())+2)
	maps.Copy(labels, d.GetSpec().GetSelector())
	labels[OwnerDeploymentLabel] = d.GetMetadata().GetName()
	labels[TemplateHashLabel] = TemplateHash(d.GetSpec().GetTemplate())

	return &v1.Pod{
		Metadata: &v1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%d", d.GetMetadata().GetName(), index),
			Namespace: d.GetMetadata().GetNamespace(),
			Labels:    labels,
		},
		// Cloned so each pod owns its Spec independently — callers (e.g. volume
		// node-pinning) set fields like NodeName per-pod before Put, and every
		// replica would otherwise share the exact same template pointer.
		Spec: proto.Clone(d.GetSpec().GetTemplate()).(*v1.PodSpec),
		Status: &v1.PodStatus{
			Phase: v1.PodPhase_POD_PHASE_PENDING,
		},
	}
}
