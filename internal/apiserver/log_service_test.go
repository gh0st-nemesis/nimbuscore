package apiserver_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/apiserver"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

func TestLogServiceRelaysAgentLogs(t *testing.T) {
	var gotQuery string
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		if r.URL.Query().Get("name") == "missing" {
			http.Error(w, "no logs found for this pod yet", http.StatusNotFound)
			return
		}
		w.Write([]byte("line 1\nline 2\n")) //nolint:errcheck
	}))
	defer agent.Close()
	host, portStr, _ := net.SplitHostPort(agent.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)

	s := store.NewMemStore()
	pods := registry.New(s, "pods", func() *v1.Pod { return &v1.Pod{} })
	nodes := registry.New(s, "nodes", func() *v1.Node { return &v1.Node{} })
	ctx := t.Context()
	nodes.Put(ctx, "", "node-1", &v1.Node{Metadata: &v1.ObjectMeta{Name: "node-1"}, Status: &v1.NodeStatus{InternalIp: host}}) //nolint:errcheck
	for _, name := range []string{"web", "missing"} {
		pods.Put(ctx, "default", name, &v1.Pod{Metadata: &v1.ObjectMeta{Name: name, Namespace: "default"}, Spec: &v1.PodSpec{NodeName: "node-1"}}) //nolint:errcheck
	}
	pods.Put(ctx, "default", "pending", &v1.Pod{Metadata: &v1.ObjectMeta{Name: "pending", Namespace: "default"}, Spec: &v1.PodSpec{}}) //nolint:errcheck

	svc := apiserver.NewLogService(pods, nodes, nil, port)

	resp, err := svc.GetPodLogs(ctx, &v1.GetPodLogsRequest{Name: "web", Tail: 50, Build: true})
	if err != nil {
		t.Fatalf("GetPodLogs: %v", err)
	}
	if resp.GetContent() != "line 1\nline 2\n" || resp.GetNodeName() != "node-1" {
		t.Fatalf("GetPodLogs = %+v", resp)
	}
	if gotQuery != "name=web&namespace=default&stream=build&tail=50" {
		t.Errorf("agent query = %q", gotQuery)
	}

	for name, want := range map[string]codes.Code{
		"missing": codes.NotFound,           // agent has no logs
		"nope":    codes.NotFound,           // no such pod
		"pending": codes.FailedPrecondition, // not scheduled
		"":        codes.InvalidArgument,
	} {
		_, err := svc.GetPodLogs(ctx, &v1.GetPodLogsRequest{Namespace: "default", Name: name})
		if status.Code(err) != want {
			t.Errorf("GetPodLogs(%q): code = %v (%v), want %v", name, status.Code(err), err, want)
		}
	}
}
