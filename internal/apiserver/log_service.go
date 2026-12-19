package apiserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
)

// maxPodLogBytes bounds what one GetPodLogs call relays (the agent already
// caps its own reads at 1 MiB; this leaves headroom for line framing).
const maxPodLogBytes = 2 << 20

type logService struct {
	v1.UnimplementedLogServiceServer
	pods    *registry.Registry[*v1.Pod]
	nodes   *registry.Registry[*v1.Node]
	client  *http.Client
	scheme  string
	logPort int
}

// NewLogService serves pod logs by fetching them from the agent of the
// node running the pod. agentTLS is this apiserver's client mTLS config
// (the agent's log endpoint only accepts control-plane identities); nil
// means plain HTTP and is for tests only.
func NewLogService(pods *registry.Registry[*v1.Pod], nodes *registry.Registry[*v1.Node], agentTLS *tls.Config, agentLogPort int) v1.LogServiceServer {
	svc := &logService{pods: pods, nodes: nodes, scheme: "http", logPort: agentLogPort, client: &http.Client{Timeout: 15 * time.Second}}
	if agentTLS != nil {
		svc.scheme = "https"
		svc.client.Transport = &http.Transport{TLSClientConfig: agentTLS}
	}
	return svc
}

func (svc *logService) GetPodLogs(ctx context.Context, req *v1.GetPodLogsRequest) (*v1.GetPodLogsResponse, error) {
	namespace := req.GetNamespace()
	if namespace == "" {
		namespace = "default"
	}
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	pod, err := svc.pods.Get(ctx, namespace, req.GetName())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "pod %s/%s not found", namespace, req.GetName())
		}
		return nil, status.Errorf(codes.Internal, "get pod: %v", err)
	}
	nodeName := pod.GetSpec().GetNodeName()
	if nodeName == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "pod %s/%s is not scheduled on a node yet", namespace, req.GetName())
	}
	node, err := svc.nodes.Get(ctx, "", nodeName)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "node %s of pod %s/%s: %v", nodeName, namespace, req.GetName(), err)
	}
	ip := node.GetStatus().GetInternalIp()
	if ip == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "node %s has no internal IP recorded", nodeName)
	}

	q := url.Values{"namespace": {namespace}, "name": {req.GetName()}}
	if req.GetTail() > 0 {
		q.Set("tail", strconv.Itoa(int(req.GetTail())))
	}
	if req.GetBuild() {
		q.Set("stream", "build")
	}
	u := fmt.Sprintf("%s://%s/logs?%s", svc.scheme, net.JoinHostPort(ip, strconv.Itoa(svc.logPort)), q.Encode())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	resp, err := svc.client.Do(httpReq)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "fetch logs from node %s: %v", nodeName, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPodLogBytes))
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read logs from node %s: %v", nodeName, err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, status.Errorf(codes.NotFound, "no logs for pod %s/%s on node %s yet", namespace, req.GetName(), nodeName)
	case resp.StatusCode != http.StatusOK:
		return nil, status.Errorf(codes.Unavailable, "node %s answered %d: %s", nodeName, resp.StatusCode, body)
	}
	return &v1.GetPodLogsResponse{Content: string(body), NodeName: nodeName}, nil
}
