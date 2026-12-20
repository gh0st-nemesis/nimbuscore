package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

func portOf(t *testing.T, addr string) int32 {
	_, p, _ := net.SplitHostPort(addr)
	n, _ := strconv.Atoi(p)
	return int32(n)
}

func TestRunProbeHTTPAndTCP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/moved":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	port := portOf(t, srv.Listener.Addr().String())
	ctx := context.Background()

	if err := runProbe(ctx, &v1.Probe{HttpPath: "/healthz", Port: port}); err != nil {
		t.Errorf("healthy HTTP probe failed: %v", err)
	}
	if err := runProbe(ctx, &v1.Probe{HttpPath: "moved", Port: port}); err != nil {
		t.Errorf("a 3xx should pass (and not be followed): %v", err)
	}
	if err := runProbe(ctx, &v1.Probe{HttpPath: "/broken", Port: port}); err == nil {
		t.Error("a 503 passed")
	}
	if err := runProbe(ctx, &v1.Probe{Port: port}); err != nil {
		t.Errorf("TCP probe on a listening port failed: %v", err)
	}
	srv.Close()
	if err := runProbe(ctx, &v1.Probe{Port: port}); err == nil {
		t.Error("TCP probe on a closed port passed")
	}
	if err := runProbe(ctx, &v1.Probe{}); err == nil {
		t.Error("a probe without a port passed")
	}
}

func podWithProbes(readiness, liveness *v1.Probe) *v1.Pod {
	return &v1.Pod{Spec: &v1.PodSpec{Containers: []*v1.Container{{Name: "c", ReadinessProbe: readiness, LivenessProbe: liveness}}}}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProberReadiness(t *testing.T) {
	var healthy atomic.Bool
	pr := newProber()
	pr.run = func(context.Context, *v1.Probe) error {
		if healthy.Load() {
			return nil
		}
		return errors.New("down")
	}
	pod := podWithProbes(&v1.Probe{Port: 80, PeriodSeconds: 1, FailureThreshold: 1}, nil)

	if !pr.ready("ns/none", podWithProbes(nil, nil)) {
		t.Fatal("a pod without readiness probe should be ready")
	}
	pr.ensure("ns/p", pod)
	if pr.ready("ns/p", pod) {
		t.Fatal("ready before its probe passed")
	}
	healthy.Store(true)
	waitUntil(t, "the pod becomes ready", func() bool { return pr.ready("ns/p", pod) })
	healthy.Store(false)
	waitUntil(t, "the pod becomes unready", func() bool { return !pr.ready("ns/p", pod) })

	pr.retain(map[string]bool{})
	if pr.ready("ns/p", pod) {
		t.Fatal("a forgotten pod is still ready")
	}
}

func TestProberLivenessSignalsOnce(t *testing.T) {
	pr := newProber()
	var calls atomic.Int32
	pr.run = func(context.Context, *v1.Probe) error { calls.Add(1); return errors.New("down") }
	pr.ensure("ns/p", podWithProbes(nil, &v1.Probe{Port: 80, PeriodSeconds: 1, FailureThreshold: 2}))

	select {
	case key := <-pr.unhealthy:
		if key != "ns/p" {
			t.Fatalf("unhealthy key = %q", key)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("liveness failure never signalled")
	}
	if calls.Load() < 2 {
		t.Errorf("signalled after %d failures, threshold is 2", calls.Load())
	}
	select {
	case <-pr.unhealthy:
		t.Fatal("signalled twice without a restart")
	case <-time.After(1500 * time.Millisecond):
	}
	pr.forget("ns/p")
}

func TestMillicoresBetween(t *testing.T) {
	t0 := time.Unix(100, 0)
	prev := cpuSample{pid: 1, seconds: 10, at: t0}
	if got := millicoresBetween(prev, cpuSample{pid: 1, seconds: 10.5, at: t0.Add(2 * time.Second)}, true); got != 250 {
		t.Errorf("0.5 s of CPU over 2 s = %d millicores, want 250", got)
	}
	if got := millicoresBetween(prev, cpuSample{pid: 2, seconds: 1, at: t0.Add(time.Second)}, true); got != 0 {
		t.Errorf("a new PID (restart) must not produce a delta: %d", got)
	}
	if got := millicoresBetween(cpuSample{}, prev, false); got != 0 {
		t.Errorf("first sample: %d", got)
	}
}
