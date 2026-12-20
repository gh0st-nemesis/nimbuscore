package dashboard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func newTestSessionAuth() *sessionAuth {
	return newSessionAuth("admin", "s3cret", fstest.MapFS{
		"login.html": &fstest.MapFile{Data: []byte("<html>login</html>")},
	}, nil, false, nil)
}

func TestSessionTokenRoundTrip(t *testing.T) {
	s := newTestSessionAuth()
	token := s.issueToken()
	if !s.validToken(token) {
		t.Fatal("a freshly issued token was rejected")
	}
}

func TestSessionTokenRejectsExpired(t *testing.T) {
	s := newTestSessionAuth()
	// Sign an already-expired timestamp using the exact same scheme as issueToken,
	// exercising via the package-internal secret (this test lives in package dashboard).
	expiry := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	token := "someid." + expiry + "." + s.signSession("someid", expiry)
	if s.validToken(token) {
		t.Fatal("an expired token was accepted")
	}
}

func TestSessionTokenRejectsTamperedSignature(t *testing.T) {
	s := newTestSessionAuth()
	token := s.issueToken()
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		t.Fatalf("unexpected token shape: %q", token)
	}
	tampered := parts[0] + ".AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if s.validToken(tampered) {
		t.Fatal("a token with a tampered signature was accepted")
	}
}

func TestSessionTokenRejectsGarbage(t *testing.T) {
	s := newTestSessionAuth()
	for _, bad := range []string{"", "no-dot-here", "123.not-base64!!", "..", "123."} {
		if s.validToken(bad) {
			t.Errorf("validToken(%q) = true, want false", bad)
		}
	}
}

func TestSignStateRoundTrip(t *testing.T) {
	s := newTestSessionAuth()
	token := s.signState("github-oauth", 10*time.Minute)
	if !s.verifyState("github-oauth", token) {
		t.Fatal("a freshly signed state token was rejected")
	}
}

func TestSignStateRejectsWrongPurpose(t *testing.T) {
	s := newTestSessionAuth()
	token := s.signState("github-oauth", 10*time.Minute)
	if s.verifyState("some-other-purpose", token) {
		t.Fatal("a state token was accepted under the wrong purpose")
	}
}

func TestSignStateRejectsExpired(t *testing.T) {
	s := newTestSessionAuth()
	token := s.signState("github-oauth", -time.Minute)
	if s.verifyState("github-oauth", token) {
		t.Fatal("an expired state token was accepted")
	}
}

func TestSignStateRejectsTampered(t *testing.T) {
	s := newTestSessionAuth()
	token := s.signState("github-oauth", 10*time.Minute)
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		t.Fatalf("unexpected token shape: %q", token)
	}
	tampered := parts[0] + ".AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if s.verifyState("github-oauth", tampered) {
		t.Fatal("a state token with a tampered signature was accepted")
	}
}

func TestSignStateRejectsGarbage(t *testing.T) {
	s := newTestSessionAuth()
	for _, bad := range []string{"", "no-dot-here", "123.not-base64!!"} {
		if s.verifyState("github-oauth", bad) {
			t.Errorf("verifyState(%q) = true, want false", bad)
		}
	}
}

func TestRequireSessionReturns401ForAPIWithoutCookie(t *testing.T) {
	s := newTestSessionAuth()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := httptest.NewServer(s.requireSession(next))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/nodes")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
}

func TestRequireSessionRedirectsNonAPIWithoutCookie(t *testing.T) {
	s := newTestSessionAuth()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	srv := httptest.NewServer(s.requireSession(next))
	defer srv.Close()

	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status = %d, want 302", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/login" {
		t.Errorf("location = %q, want /login", loc)
	}
}

func TestRequireSessionAllowsValidCookie(t *testing.T) {
	s := newTestSessionAuth()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := httptest.NewServer(s.requireSession(next))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/nodes", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: s.issueToken()})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func postLogin(s *sessionAuth, remote, user, pass string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"`+user+`","password":"`+pass+`"}`))
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	s.handleLogin(rec, req)
	return rec
}

func TestLoginLocksOutAfterRepeatedFailures(t *testing.T) {
	s := newTestSessionAuth()
	now := time.Unix(1_800_000_000, 0)
	s.limiter.now = func() time.Time { return now }

	for i := 0; i < s.limiter.maxFailures; i++ {
		if rec := postLogin(s, "10.0.0.1:1234", "admin", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i, rec.Code)
		}
	}
	// Locked out now, even with the right password.
	rec := postLogin(s, "10.0.0.1:5555", "admin", "s3cret")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status after lockout = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 response has no Retry-After header")
	}
	// Another client is not affected.
	if rec := postLogin(s, "10.0.0.2:1234", "admin", "s3cret"); rec.Code != http.StatusNoContent {
		t.Fatalf("other client: status = %d, want 204", rec.Code)
	}
	// After the lockout expires, the right password works again.
	now = now.Add(s.limiter.lockout + time.Second)
	if rec := postLogin(s, "10.0.0.1:1234", "admin", "s3cret"); rec.Code != http.StatusNoContent {
		t.Fatalf("after lockout: status = %d, want 204", rec.Code)
	}
}

func TestLoginSuccessResetsFailureCount(t *testing.T) {
	s := newTestSessionAuth()
	for i := 0; i < s.limiter.maxFailures-1; i++ {
		postLogin(s, "10.0.0.1:1", "admin", "wrong")
	}
	if rec := postLogin(s, "10.0.0.1:1", "admin", "s3cret"); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	for i := 0; i < s.limiter.maxFailures-1; i++ {
		if rec := postLogin(s, "10.0.0.1:1", "admin", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d after a success: status = %d, want 401 (count should have been reset)", i, rec.Code)
		}
	}
}

func TestPersistentSessionSecretSurvivesRestart(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	a := newSessionAuth("admin", "s3cret", fstest.MapFS{}, secret, false, nil)
	b := newSessionAuth("admin", "s3cret", fstest.MapFS{}, secret, false, nil)
	if !b.validToken(a.issueToken()) {
		t.Fatal("a token from one instance was rejected by another instance sharing the same secret")
	}
	c := newSessionAuth("admin", "s3cret", fstest.MapFS{}, nil, false, nil)
	if c.validToken(a.issueToken()) {
		t.Fatal("an instance with a random secret accepted a foreign token")
	}
}

func TestSecureCookiesFlag(t *testing.T) {
	s := newSessionAuth("admin", "s3cret", fstest.MapFS{}, nil, true, nil)
	rec := postLogin(s, "10.0.0.1:1", "admin", "s3cret")
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("session cookie Secure flag not set: %+v", cookies)
	}
}

func TestLogoutRevokesTheSession(t *testing.T) {
	s := newTestSessionAuth()
	token := s.issueToken()
	if !s.validToken(token) {
		t.Fatal("fresh token rejected")
	}
	other := s.issueToken()

	req := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	s.handleLogout(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204", rec.Code)
	}
	if s.validToken(token) {
		t.Fatal("a copy of the cookie still works after logout")
	}
	if !s.validToken(other) {
		t.Fatal("logging out one session revoked another")
	}
}

type failingRevoker struct{}

func (failingRevoker) RevokeSession(context.Context, string, time.Time) error {
	return errors.New("store unavailable")
}
func (failingRevoker) SessionRevoked(string) bool { return false }

func TestLogoutReportsRevocationFailure(t *testing.T) {
	s := newSessionAuth("admin", "s3cret", fstest.MapFS{}, nil, false, failingRevoker{})
	req := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: s.issueToken()})
	rec := httptest.NewRecorder()
	s.handleLogout(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 when the revocation could not be recorded", rec.Code)
	}
	if c := rec.Result().Cookies(); len(c) != 1 || c[0].MaxAge >= 0 {
		t.Fatal("the cookie was not cleared")
	}
}
