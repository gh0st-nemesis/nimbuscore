package dashboard

import (
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// loginLimiter throttles password guessing on /api/login: after
// maxFailures failed attempts from one client IP within window, that IP is
// locked out for lockout. A successful login clears its record. State is
// in memory only — a restart resets it, which is fine for a brake on
// online brute force.
type loginLimiter struct {
	maxFailures int
	window      time.Duration
	lockout     time.Duration
	now         func() time.Time

	mu      sync.Mutex
	clients map[string]*loginRecord
}

type loginRecord struct {
	failures    int
	windowStart time.Time
	lockedUntil time.Time
}

const loginLimiterMaxEntries = 10000

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		maxFailures: 5,
		window:      15 * time.Minute,
		lockout:     15 * time.Minute,
		now:         time.Now,
		clients:     make(map[string]*loginRecord),
	}
}

// clientIP is the TCP peer address. X-Forwarded-For is deliberately
// ignored: trusting it would let anyone pick a fresh "IP" per attempt.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// retryAfter returns how long ip must still wait, or 0 if it may try now.
func (l *loginLimiter) retryAfter(ip string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.clients[ip]
	if !ok {
		return 0
	}
	if wait := rec.lockedUntil.Sub(l.now()); wait > 0 {
		return wait
	}
	return 0
}

func (l *loginLimiter) recordFailure(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.clients) >= loginLimiterMaxEntries {
		l.evictLocked(now)
	}
	rec, ok := l.clients[ip]
	if !ok || now.Sub(rec.windowStart) > l.window {
		rec = &loginRecord{windowStart: now}
		l.clients[ip] = rec
	}
	rec.failures++
	if rec.failures >= l.maxFailures {
		rec.lockedUntil = now.Add(l.lockout)
		rec.failures = 0
		rec.windowStart = now
	}
}

func (l *loginLimiter) recordSuccess(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.clients, ip)
}

// evictLocked drops records that no longer influence anything, so a flood
// of distinct addresses cannot grow the map without bound.
func (l *loginLimiter) evictLocked(now time.Time) {
	for ip, rec := range l.clients {
		if now.After(rec.lockedUntil) && now.Sub(rec.windowStart) > l.window {
			delete(l.clients, ip)
		}
	}
}

func writeTooManyAttempts(w http.ResponseWriter, wait time.Duration) {
	secs := int(wait.Round(time.Second).Seconds())
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	http.Error(w, "too many failed sign-in attempts, try again later", http.StatusTooManyRequests)
}
