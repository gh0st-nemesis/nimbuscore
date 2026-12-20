package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

// Health checks. Each pod with a readiness or liveness probe gets a worker
// goroutine that runs its probes on their period. The reconcile loop reads
// readiness when it reports the pod's status, and a liveness failure is
// sent to the agent's main loop, which restarts the container.

const (
	defaultProbePeriod  = 10 * time.Second
	defaultProbeTimeout = 1 * time.Second
	defaultProbeFailure = 3
)

// probeTarget is the address probes connect to; tests point it elsewhere.
var probeHost = "127.0.0.1"

func probePeriod(p *v1.Probe) time.Duration {
	if s := p.GetPeriodSeconds(); s > 0 {
		return time.Duration(s) * time.Second
	}
	return defaultProbePeriod
}

func probeTimeout(p *v1.Probe) time.Duration {
	if s := p.GetTimeoutSeconds(); s > 0 {
		return time.Duration(s) * time.Second
	}
	return defaultProbeTimeout
}

func probeFailureThreshold(p *v1.Probe) int {
	if n := p.GetFailureThreshold(); n > 0 {
		return int(n)
	}
	return defaultProbeFailure
}

// runProbe performs one check: HTTP GET when http_path is set (2xx/3xx
// passes, redirects are not followed), TCP connect otherwise.
func runProbe(ctx context.Context, p *v1.Probe) error {
	if p.GetPort() <= 0 || p.GetPort() > 65535 {
		return fmt.Errorf("probe has no valid port")
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout(p))
	defer cancel()
	addr := net.JoinHostPort(probeHost, strconv.Itoa(int(p.GetPort())))
	if p.GetHttpPath() == "" {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	path := p.GetHttpPath()
	if path[0] != '/' {
		path = "/" + path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "nimbus-agent-probe")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

type probeWorker struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	ready  bool
}

type prober struct {
	mu      sync.Mutex
	workers map[string]*probeWorker
	// unhealthy receives the key of a pod whose liveness probe failed
	// failure_threshold times in a row.
	unhealthy chan string
	run       func(ctx context.Context, p *v1.Probe) error
}

func newProber() *prober {
	return &prober{workers: map[string]*probeWorker{}, unhealthy: make(chan string, 16), run: runProbe}
}

func firstContainerProbes(pod *v1.Pod) (readiness, liveness *v1.Probe) {
	cs := pod.GetSpec().GetContainers()
	if len(cs) == 0 {
		return nil, nil
	}
	return cs[0].GetReadinessProbe(), cs[0].GetLivenessProbe()
}

// ensure starts the worker for key if the pod has probes and none runs.
func (pr *prober) ensure(key string, pod *v1.Pod) {
	readiness, liveness := firstContainerProbes(pod)
	if readiness == nil && liveness == nil {
		return
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if _, ok := pr.workers[key]; ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &probeWorker{cancel: cancel}
	pr.workers[key] = w
	if readiness != nil {
		go pr.loop(ctx, key, readiness, func(ok bool) {
			w.mu.Lock()
			w.ready = ok
			w.mu.Unlock()
		}, false)
	}
	if liveness != nil {
		go pr.loop(ctx, key, liveness, nil, true)
	}
}

// loop runs one probe until ctx ends. For readiness it reports pass/fail
// (ready after one success, unready after failure_threshold failures); for
// liveness it signals unhealthy after failure_threshold failures, once.
func (pr *prober) loop(ctx context.Context, key string, p *v1.Probe, setReady func(bool), liveness bool) {
	if d := time.Duration(p.GetInitialDelaySeconds()) * time.Second; d > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
	failures := 0
	ticker := time.NewTicker(probePeriod(p))
	defer ticker.Stop()
	for {
		err := pr.run(ctx, p)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			failures = 0
			if setReady != nil {
				setReady(true)
			}
		} else {
			failures++
			if failures >= probeFailureThreshold(p) {
				if setReady != nil {
					setReady(false)
				}
				if liveness {
					select {
					case pr.unhealthy <- key:
					default:
					}
					return // the restart resets the worker
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ready reports whether a running pod should receive traffic: true without
// a readiness probe, otherwise the probe's last verdict.
func (pr *prober) ready(key string, pod *v1.Pod) bool {
	readiness, _ := firstContainerProbes(pod)
	if readiness == nil {
		return true
	}
	pr.mu.Lock()
	w, ok := pr.workers[key]
	pr.mu.Unlock()
	if !ok {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ready
}

// forget stops key's worker (pod stopped, or restarted: ensure starts a
// fresh one, not ready until its probe passes again).
func (pr *prober) forget(key string) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if w, ok := pr.workers[key]; ok {
		w.cancel()
		delete(pr.workers, key)
	}
}

// retain stops the workers of pods not in keep.
func (pr *prober) retain(keep map[string]bool) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for key, w := range pr.workers {
		if !keep[key] {
			w.cancel()
			delete(pr.workers, key)
		}
	}
}
