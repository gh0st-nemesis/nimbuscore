package controller

import (
	"context"
	"testing"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

func TestNFSVolumeAllowsSeveralReplicasOnAnyNode(t *testing.T) {
	ctx := context.Background()
	r, deployments, pods, nodes := newTestReconciler()
	seedReadyNode(t, ctx, nodes, "node-1")
	seedReadyNode(t, ctx, nodes, "node-2")
	r.volumes.Put(ctx, "default", "shared", &v1.Volume{ //nolint:errcheck
		Metadata: &v1.ObjectMeta{Name: "shared", Namespace: "default"},
		Spec:     &v1.VolumeSpec{Nfs: &v1.NFSVolumeSource{Server: "nas.lan", Path: "/exports/app"}},
	})
	d := &v1.Deployment{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: &v1.DeploymentSpec{
			Replicas: 3,
			Template: &v1.PodSpec{
				Containers: []*v1.Container{{Name: "web", Image: "nginx"}},
				Volumes:    []*v1.VolumeMount{{VolumeName: "shared", MountPath: "/data"}},
			},
		},
	}
	deployments.Put(ctx, "default", "web", d) //nolint:errcheck
	if err := r.reconcileOne(ctx, d); err != nil {
		t.Fatal(err)
	}
	got, _ := pods.List(ctx, "default")
	if len(got) != 3 {
		t.Fatalf("%d pods, want 3: an NFS volume must not clamp replicas to 1", len(got))
	}
	for _, p := range got {
		m := p.GetSpec().GetVolumes()[0]
		if m.GetNfs().GetServer() != "nas.lan" {
			t.Errorf("pod %s: NFS source not passed to the agent: %v", p.GetMetadata().GetName(), m)
		}
	}
	vol, _ := r.volumes.Get(ctx, "default", "shared")
	if vol.GetStatus().GetNodeName() != "" {
		t.Errorf("NFS volume was claimed onto node %s", vol.GetStatus().GetNodeName())
	}
	tmpl, _ := deployments.Get(ctx, "default", "web")
	if tmpl.GetSpec().GetTemplate().GetVolumes()[0].GetNfs() != nil {
		t.Error("the NFS source leaked into the deployment's template (it would change its hash)")
	}
}
