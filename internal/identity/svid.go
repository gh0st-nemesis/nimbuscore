package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
)

type svidMaterial struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

type SVID struct {
	material atomic.Pointer[svidMaterial]
	bundle   *x509.CertPool
}

func NewSVID(key *ecdsa.PrivateKey, cert *x509.Certificate, bundle *x509.CertPool) *SVID {
	s := &SVID{bundle: bundle}
	s.material.Store(&svidMaterial{key: key, cert: cert})
	return s
}

func GenerateKey() (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("identity: generate key: %w", err)
	}
	return key, nil
}

func GenerateCSR(commonName string) (csrDER []byte, key *ecdsa.PrivateKey, err error) {
	key, err = GenerateKey()
	if err != nil {
		return nil, nil, err
	}

	tmpl := &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: commonName},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	csrDER, err = x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		return nil, nil, fmt.Errorf("identity: create CSR: %w", err)
	}
	return csrDER, key, nil
}

func (s *SVID) Rotate(key *ecdsa.PrivateKey, cert *x509.Certificate) {
	s.material.Store(&svidMaterial{key: key, cert: cert})
}

func (s *SVID) Materials() (*ecdsa.PrivateKey, *x509.Certificate) {
	m := s.material.Load()
	return m.key, m.cert
}

func (s *SVID) ID() (spiffeid.ID, error) {
	_, cert := s.Materials()
	if len(cert.URIs) != 1 {
		return spiffeid.ID{}, errors.New("identity: SVID certificate must carry exactly one URI SAN")
	}
	return spiffeid.FromURI(cert.URIs[0])
}

func (s *SVID) tlsCertificate() (tls.Certificate, error) {
	key, cert := s.Materials()
	if cert == nil {
		return tls.Certificate{}, errors.New("identity: SVID has no certificate yet")
	}
	return tls.Certificate{
		Certificate: [][]byte{cert.Raw},
		PrivateKey:  key,
		Leaf:        cert,
	}, nil
}

func (s *SVID) ServerTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			cert, err := s.tlsCertificate()
			if err != nil {
				return nil, err
			}
			return &cert, nil
		},
		ClientAuth: tls.VerifyClientCertIfGiven,
		ClientCAs:  s.bundle,
	}
}

// MTLSServerConfig is ServerTLSConfig for endpoints that must never be
// reached anonymously: the client certificate is mandatory, has to chain to
// the trust bundle, and its SPIFFE ID must satisfy expect (for example
// MatchPathPrefix(td, "/control-plane/") on a node's agent endpoints).
func (s *SVID) MTLSServerConfig(expect spiffeid.Matcher) *tls.Config {
	cfg := s.ServerTLSConfig()
	// RequireAnyClientCert + VerifyPeerCertificate rather than
	// RequireAndVerifyClientCert: SVIDs carry no DNS names, and the chain
	// and SPIFFE ID checks are exactly what verifyPeerSPIFFE does.
	cfg.ClientAuth = tls.RequireAnyClientCert
	cfg.ClientCAs = nil
	cfg.VerifyPeerCertificate = verifyPeerSPIFFE(s.bundle, expect)
	return cfg
}

// MatchPathPrefix accepts SPIFFE IDs of trust domain td whose path starts
// with prefix, e.g. "/node/" or "/control-plane/".
func MatchPathPrefix(td spiffeid.TrustDomain, prefix string) spiffeid.Matcher {
	return func(id spiffeid.ID) error {
		if !id.MemberOf(td) {
			return fmt.Errorf("identity: %s is not a member of trust domain %s", id, td)
		}
		if !strings.HasPrefix(id.Path(), prefix) {
			return fmt.Errorf("identity: %s does not have path prefix %q", id, prefix)
		}
		return nil
	}
}

func (s *SVID) ClientTLSConfig(expect spiffeid.Matcher) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := s.tlsCertificate()
			if err != nil {
				return nil, err
			}
			return &cert, nil
		},
		RootCAs: s.bundle,

		InsecureSkipVerify:    true,
		VerifyPeerCertificate: verifyPeerSPIFFE(s.bundle, expect),
	}
}

func verifyPeerSPIFFE(bundle *x509.CertPool, expect spiffeid.Matcher) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errors.New("identity: peer presented no certificate")
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return fmt.Errorf("identity: parse peer certificate: %w", err)
		}

		intermediates := x509.NewCertPool()
		for _, raw := range rawCerts[1:] {
			cert, err := x509.ParseCertificate(raw)
			if err != nil {
				return fmt.Errorf("identity: parse peer certificate: %w", err)
			}
			intermediates.AddCert(cert)
		}

		if _, err := leaf.Verify(x509.VerifyOptions{
			Roots:         bundle,
			Intermediates: intermediates,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
		}); err != nil {
			return fmt.Errorf("identity: verify peer chain: %w", err)
		}

		if len(leaf.URIs) != 1 {
			return errors.New("identity: peer certificate must carry exactly one URI SAN")
		}
		id, err := spiffeid.FromURI(leaf.URIs[0])
		if err != nil {
			return fmt.Errorf("identity: peer certificate URI is not a SPIFFE ID: %w", err)
		}
		if err := expect(id); err != nil {
			return fmt.Errorf("identity: peer %s rejected: %w", id, err)
		}
		return nil
	}
}
