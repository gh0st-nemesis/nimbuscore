package identity

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
)

// TestMTLSServerConfigOverHTTP mirrors how the agent's log and files
// endpoints are wired: the agent serves with MTLSServerConfig accepting only
// /control-plane/ identities, and the dashboard dials with ClientTLSConfig
// expecting a /node/ identity.
func TestMTLSServerConfigOverHTTP(t *testing.T) {
	ca, err := NewCA("nimbuscore.local")
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	td := ca.TrustDomain()
	nodeSVID := issueSVID(t, ca, "/node/worker-1")
	cpSVID := issueSVID(t, ca, "/control-plane/cp-1")
	otherNode := issueSVID(t, ca, "/node/worker-2")

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok") //nolint:errcheck
	}))
	// Wrap the listener ourselves: StartTLS would inject httptest's own
	// certificate ahead of the SVID.
	srv.Listener = tls.NewListener(srv.Listener, nodeSVID.MTLSServerConfig(MatchPathPrefix(td, "/control-plane/")))
	srv.Start()
	defer srv.Close()
	url := "https://" + srv.Listener.Addr().String()

	get := func(client *http.Client) error {
		resp, err := client.Get(url)
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}
	clientFor := func(s *SVID, expect spiffeid.Matcher) *http.Client {
		return &http.Client{Transport: &http.Transport{TLSClientConfig: s.ClientTLSConfig(expect)}}
	}

	if err := get(clientFor(cpSVID, MatchPathPrefix(td, "/node/"))); err != nil {
		t.Fatalf("control plane -> agent: %v, want success", err)
	}
	if err := get(clientFor(otherNode, MatchPathPrefix(td, "/node/"))); err == nil {
		t.Fatal("another node reached the agent endpoint, want rejection")
	}
	if err := get(&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}); err == nil {
		t.Fatal("a client without a certificate reached the agent endpoint, want rejection")
	}
	if err := get(clientFor(cpSVID, MatchPathPrefix(td, "/control-plane/"))); err == nil {
		t.Fatal("client accepted a server whose identity does not match its expectation")
	}

	otherCA, err := NewCA("nimbuscore.local")
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	if err := get(clientFor(issueSVID(t, otherCA, "/control-plane/cp-1"), spiffeid.MatchAny())); err == nil {
		t.Fatal("a certificate from another CA reached the agent endpoint, want rejection")
	}
}

func TestMatchPathPrefix(t *testing.T) {
	td := spiffeid.RequireTrustDomainFromString("nimbuscore.local")
	other := spiffeid.RequireTrustDomainFromString("evil.local")
	m := MatchPathPrefix(td, "/node/")
	if err := m(spiffeid.RequireFromPath(td, "/node/a")); err != nil {
		t.Errorf("same trust domain + prefix: %v", err)
	}
	if err := m(spiffeid.RequireFromPath(td, "/client/a")); err == nil {
		t.Error("wrong prefix accepted")
	}
	if err := m(spiffeid.RequireFromPath(other, "/node/a")); err == nil {
		t.Error("other trust domain accepted")
	}
}
