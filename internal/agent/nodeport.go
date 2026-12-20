package agent

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/mesh"
)

// NodePort proxy, with service-mesh behaviour at layer 4.
//
// Each node listens on every Service's NodePort and spreads connections
// over all the Service's pods: those on this node first, then those on
// other nodes (reached on their own pod port, pods using the host
// network). A connection that cannot be established is retried on another
// pod (safe: nothing has been sent yet), and a pod whose connections keep
// failing is skipped for a while by a circuit breaker. Once established, a
// connection is a plain byte pipe: there is no request-level retry and no
// application mTLS, which would need a sidecar or the planned eBPF
// dataplane.

const (
	dialTimeout     = 2 * time.Second
	maxDialAttempts = 3
	breakerFailures = 3
	breakerCooldown = 15 * time.Second
)

type backendPool struct {
	mu       sync.Mutex
	local    []string
	remote   []string
	next     int
	breakers map[string]*mesh.CircuitBreaker
}

func newBackendPool() *backendPool {
	return &backendPool{breakers: map[string]*mesh.CircuitBreaker{}}
}

func (p *backendPool) set(local, remote []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.local, p.remote = local, remote
	keep := map[string]bool{}
	for _, b := range append(append([]string{}, local...), remote...) {
		keep[b] = true
		if p.breakers[b] == nil {
			p.breakers[b] = mesh.NewCircuitBreaker(breakerFailures, breakerCooldown)
		}
	}
	for b := range p.breakers {
		if !keep[b] {
			delete(p.breakers, b)
		}
	}
}

func (p *backendPool) empty() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.local)+len(p.remote) == 0
}

// candidates is the order to try backends in for one connection: local
// ones, then remote ones, each group rotated round-robin, skipping
// backends whose breaker is open (unless that leaves none).
func (p *backendPool) candidates() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next++
	rotate := func(list []string) []string {
		if len(list) == 0 {
			return nil
		}
		out := make([]string, 0, len(list))
		for i := range list {
			out = append(out, list[(p.next+i)%len(list)])
		}
		return out
	}
	all := append(rotate(p.local), rotate(p.remote)...)
	var allowed []string
	for _, b := range all {
		if p.breakers[b].Allow() {
			allowed = append(allowed, b)
		}
	}
	if len(allowed) == 0 {
		return all // everything is tripped: try anyway rather than refuse
	}
	return allowed
}

func (p *backendPool) result(backend string, err error) {
	p.mu.Lock()
	cb := p.breakers[backend]
	p.mu.Unlock()
	if cb == nil {
		return
	}
	if err != nil {
		cb.RecordFailure()
	} else {
		cb.RecordSuccess()
	}
}

type portProxy struct {
	listener net.Listener
	pool     *backendPool
	cancel   context.CancelFunc
}

type nodePortManager struct {
	mu     sync.Mutex
	active map[int32]*portProxy
}

func newNodePortManager() *nodePortManager {
	return &nodePortManager{active: make(map[int32]*portProxy)}
}

func (m *nodePortManager) reconcile(services []*v1.Service, selfIP string) {
	type backends struct{ local, remote []string }
	desired := make(map[int32]*backends)

	for _, s := range services {
		nodePort := s.GetSpec().GetNodePort()
		if nodePort == 0 {
			continue
		}
		targetPort := s.GetSpec().GetTargetPort()
		if targetPort == 0 {
			targetPort = s.GetSpec().GetPort()
		}
		if targetPort == 0 {
			continue
		}
		b := &backends{}
		port := strconv.Itoa(int(targetPort))
		for _, ep := range s.GetStatus().GetEndpoints() {
			switch ip := ep.GetNodeIp(); {
			case ip == "":
			case ip == selfIP:
				addr := net.JoinHostPort("127.0.0.1", port)
				if !slices.Contains(b.local, addr) {
					b.local = append(b.local, addr)
				}
			default:
				addr := net.JoinHostPort(ip, port)
				if !slices.Contains(b.remote, addr) {
					b.remote = append(b.remote, addr)
				}
			}
		}
		if len(b.local)+len(b.remote) > 0 {
			slices.Sort(b.local)
			slices.Sort(b.remote)
			desired[nodePort] = b
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	for port, b := range desired {
		if existing, ok := m.active[port]; ok {
			existing.pool.set(b.local, b.remote)
			continue
		}
		pool := newBackendPool()
		pool.set(b.local, b.remote)
		p, err := startPortProxy(port, pool)
		if err != nil {
			log.Printf("agent: nodeport %d: %v", port, err)
			continue
		}
		m.active[port] = p
		log.Printf("agent: nodeport proxy listening on :%d (%d local, %d remote endpoints)", port, len(b.local), len(b.remote))
	}

	for port, p := range m.active {
		if _, ok := desired[port]; !ok {
			p.cancel()
			p.listener.Close()
			delete(m.active, port)
			log.Printf("agent: nodeport proxy on :%d stopped (no longer needed)", port)
		}
	}
}

func (m *nodePortManager) stopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for port, p := range m.active {
		p.cancel()
		p.listener.Close()
		delete(m.active, port)
	}
}

func startPortProxy(port int32, pool *backendPool) (*portProxy, error) {
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go proxyConn(ctx, conn, pool)
		}
	}()

	return &portProxy{listener: lis, pool: pool, cancel: cancel}, nil
}

// dialBackend connects to the first backend that answers, in the pool's
// order, trying at most maxDialAttempts of them.
func dialBackend(ctx context.Context, pool *backendPool) (net.Conn, error) {
	var lastErr error
	dialer := net.Dialer{Timeout: dialTimeout}
	for i, backend := range pool.candidates() {
		if i == maxDialAttempts {
			break
		}
		conn, err := dialer.DialContext(ctx, "tcp", backend)
		pool.result(backend, err)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no endpoint")
	}
	return nil, lastErr
}

func proxyConn(ctx context.Context, src net.Conn, pool *backendPool) {
	defer src.Close()

	dst, err := dialBackend(ctx, pool)
	if err != nil {
		return
	}
	defer dst.Close()

	done := make(chan struct{}, 2)
	go func() { io.Copy(dst, src); done <- struct{}{} }() //nolint:errcheck
	go func() { io.Copy(src, dst); done <- struct{}{} }() //nolint:errcheck

	select {
	case <-done:
	case <-ctx.Done():
	}
}
