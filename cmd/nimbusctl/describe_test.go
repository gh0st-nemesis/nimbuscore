package main

import (
	"encoding/json"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

func TestManifestJSONRoundTripsThroughApply(t *testing.T) {
	d := &v1.Deployment{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.DeploymentSpec{Replicas: 3},
	}
	out, err := manifestJSON(d, "Deployment")
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	if envelope.Kind != "Deployment" {
		t.Errorf("kind = %q, want Deployment", envelope.Kind)
	}
	back := &v1.Deployment{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(out, back); err != nil {
		t.Fatalf("apply could not read the manifest back: %v", err)
	}
	if back.GetMetadata().GetName() != "web" || back.GetSpec().GetReplicas() != 3 {
		t.Errorf("round trip lost data: %v", back)
	}

	empty, err := manifestJSON(&v1.Node{}, "Node")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(empty, &envelope); err != nil || envelope.Kind != "Node" {
		t.Fatalf("empty object: %v / %q", err, empty)
	}
}

func TestEditorCommandPrecedence(t *testing.T) {
	t.Setenv("NIMBUS_EDITOR", "")
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "nano -w")
	if got := editorCommand(); len(got) != 2 || got[0] != "nano" || got[1] != "-w" {
		t.Errorf("editorCommand() = %v, want [nano -w]", got)
	}
	t.Setenv("NIMBUS_EDITOR", "code --wait")
	if got := editorCommand(); got[0] != "code" {
		t.Errorf("editorCommand() = %v, want NIMBUS_EDITOR to win", got)
	}
}

func TestParsePlacements(t *testing.T) {
	got, err := parsePlacements("paris=3, berlin=0")
	if err != nil || len(got) != 2 || got[0].GetCluster() != "paris" || got[0].GetReplicas() != 3 || got[1].GetReplicas() != 0 {
		t.Fatalf("parsePlacements = %v, %v", got, err)
	}
	for _, bad := range []string{"", "paris", "paris=-1", "=2", "paris=x"} {
		if _, err := parsePlacements(bad); err == nil {
			t.Errorf("parsePlacements(%q) accepted", bad)
		}
	}
}
