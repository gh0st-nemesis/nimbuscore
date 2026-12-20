package agent

import (
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

func echoServer(t *testing.T) (addr string, stop func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				io.Copy(c, c) //nolint:errcheck
			}(conn)
		}
	}()
	_, portStr, _ := net.SplitHostPort(lis.Addr().String())
	return portStr, func() { lis.Close() }
}

func dialAndEcho(t *testing.T, addr, msg string) string {
	t.Helper()
	var conn net.Conn
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, err = net.Dial("tcp", addr)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(buf)
}

func TestNodePortManagerProxiesToMatchingLocalEndpoint(t *testing.T) {
	targetPort, stop := echoServer(t)
	defer stop()

	targetPortInt, err := strconv.Atoi(targetPort)
	if err != nil {
		t.Fatalf("parse target port: %v", err)
	}

	nodePort := freeTCPPort(t)

	svc := &v1.Service{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.ServiceSpec{Port: 80, TargetPort: int32(targetPortInt), NodePort: nodePort},
		Status: &v1.ServiceStatus{
			Endpoints: []*v1.ServiceEndpoint{{PodName: "web-0", NodeIp: "127.0.0.1", NodePort: nodePort}},
		},
	}

	m := newNodePortManager()
	defer m.stopAll()
	m.reconcile([]*v1.Service{svc}, "127.0.0.1")

	got := dialAndEcho(t, fmt.Sprintf("127.0.0.1:%d", nodePort), "hello")
	if got != "hello" {
		t.Errorf("echoed = %q, want %q", got, "hello")
	}
}

// listenOn starts an echo server on a specific loopback address (Linux
// routes all of 127.0.0.0/8 to lo), standing in for a pod on another node.
func listenOn(t *testing.T, ip string, port int) (stop func()) {
	t.Helper()
	lis, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		t.Skipf("cannot listen on %s (not Linux loopback?): %v", ip, err)
	}
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }() //nolint:errcheck
		}
	}()
	return func() { lis.Close() }
}

func TestNodePortManagerProxiesToPodsOnOtherNodes(t *testing.T) {
	targetPort, stop := echoServer(t)
	stop() // only used to get a free port number
	port, _ := strconv.Atoi(targetPort)
	defer listenOn(t, "127.0.0.2", port)()

	nodePort := freeTCPPort(t)
	svc := &v1.Service{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.ServiceSpec{Port: 80, TargetPort: int32(port), NodePort: nodePort},
		Status: &v1.ServiceStatus{Endpoints: []*v1.ServiceEndpoint{
			{PodName: "web-0", NodeIp: "127.0.0.2", NodePort: nodePort},
		}},
	}
	m := newNodePortManager()
	defer m.stopAll()
	m.reconcile([]*v1.Service{svc}, "10.9.9.9")

	if got := dialAndEcho(t, fmt.Sprintf("127.0.0.1:%d", nodePort), "remote"); got != "remote" {
		t.Errorf("echoed = %q", got)
	}
}

func TestNodePortRetriesOnAnotherPodAndTripsTheBreaker(t *testing.T) {
	targetPort, stop := echoServer(t)
	stop()
	port, _ := strconv.Atoi(targetPort)
	defer listenOn(t, "127.0.0.2", port)()
	// 127.0.0.3 has nothing listening on that port: a dead pod.

	nodePort := freeTCPPort(t)
	svc := &v1.Service{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.ServiceSpec{Port: 80, TargetPort: int32(port), NodePort: nodePort},
		Status: &v1.ServiceStatus{Endpoints: []*v1.ServiceEndpoint{
			{PodName: "web-0", NodeIp: "127.0.0.2", NodePort: nodePort},
			{PodName: "web-1", NodeIp: "127.0.0.3", NodePort: nodePort},
		}},
	}
	m := newNodePortManager()
	defer m.stopAll()
	m.reconcile([]*v1.Service{svc}, "10.9.9.9")

	for i := 0; i < 8; i++ {
		if got := dialAndEcho(t, fmt.Sprintf("127.0.0.1:%d", nodePort), "x"); got != "x" {
			t.Fatalf("connection %d: echoed %q, want every connection to land on the live pod", i, got)
		}
	}
	m.mu.Lock()
	pool := m.active[nodePort].pool
	m.mu.Unlock()
	dead := net.JoinHostPort("127.0.0.3", strconv.Itoa(port))
	if pool.breakers[dead].State() == 0 {
		t.Error("the dead pod's circuit breaker never opened")
	}
	for _, c := range pool.candidates() {
		if c == dead {
			t.Error("a pod with an open breaker is still offered")
		}
	}
}

func TestBackendPoolPrefersLocalPods(t *testing.T) {
	p := newBackendPool()
	p.set([]string{"127.0.0.1:80"}, []string{"10.0.0.2:80", "10.0.0.3:80"})
	for i := 0; i < 5; i++ {
		if c := p.candidates(); c[0] != "127.0.0.1:80" || len(c) != 3 {
			t.Fatalf("candidates = %v, want the local pod first", c)
		}
	}
	p.set(nil, []string{"10.0.0.2:80", "10.0.0.3:80"})
	first := map[string]bool{}
	for i := 0; i < 4; i++ {
		first[p.candidates()[0]] = true
	}
	if len(first) != 2 {
		t.Errorf("remote pods not rotated: %v", first)
	}
}

func TestNodePortManagerIgnoresServicesWithoutEndpoints(t *testing.T) {
	nodePort := freeTCPPort(t)
	svc := &v1.Service{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.ServiceSpec{Port: 80, TargetPort: 8080, NodePort: nodePort},
	}
	m := newNodePortManager()
	defer m.stopAll()
	m.reconcile([]*v1.Service{svc}, "127.0.0.1")
	if _, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", nodePort)); err == nil {
		t.Error("proxy is listening for a service with no endpoint at all")
	}
}

func TestNodePortManagerStopsRemovedService(t *testing.T) {
	targetPort, stop := echoServer(t)
	defer stop()

	targetPortInt, err := strconv.Atoi(targetPort)
	if err != nil {
		t.Fatalf("parse target port: %v", err)
	}

	nodePort := freeTCPPort(t)
	svc := &v1.Service{
		Metadata: &v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:     &v1.ServiceSpec{Port: 80, TargetPort: int32(targetPortInt), NodePort: nodePort},
		Status: &v1.ServiceStatus{
			Endpoints: []*v1.ServiceEndpoint{{PodName: "web-0", NodeIp: "127.0.0.1", NodePort: nodePort}},
		},
	}

	m := newNodePortManager()
	defer m.stopAll()
	m.reconcile([]*v1.Service{svc}, "127.0.0.1")
	dialAndEcho(t, fmt.Sprintf("127.0.0.1:%d", nodePort), "hi")

	m.reconcile(nil, "127.0.0.1")
	time.Sleep(100 * time.Millisecond)

	if _, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", nodePort)); err == nil {
		t.Error("proxy still listening after the service was removed")
	}
}

func freeTCPPort(t *testing.T) int32 {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()
	return int32(lis.Addr().(*net.TCPAddr).Port)
}
