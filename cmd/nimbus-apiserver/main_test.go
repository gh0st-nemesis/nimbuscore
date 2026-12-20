package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestValidateStartupFlags(t *testing.T) {
	ok := startupFlags{joinToken: "s3cret-token", dashboardAddr: ":8080", dashboardPassword: "pw"}
	if err := validateStartupFlags(ok); err != nil {
		t.Fatalf("valid flags rejected: %v", err)
	}

	cases := map[string]struct {
		mutate  func(*startupFlags)
		wantErr string
	}{
		"no join token":          {func(f *startupFlags) { f.joinToken = "" }, "-join-token is required"},
		"placeholder join token": {func(f *startupFlags) { f.joinToken = "CHANGEME" }, "placeholder"},
		"placeholder password":   {func(f *startupFlags) { f.dashboardPassword = "CHANGEME" }, "placeholder"},
		"no password":            {func(f *startupFlags) { f.dashboardPassword = "" }, "-dashboard-password is required"},
		"cert without key":       {func(f *startupFlags) { f.dashboardTLSCert = "c.pem" }, "must be set together"},
		"key without cert":       {func(f *startupFlags) { f.dashboardTLSKey = "k.pem" }, "must be set together"},
	}
	for name, c := range cases {
		f := ok
		c.mutate(&f)
		err := validateStartupFlags(f)
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, c.wantErr)
		}
	}

	allowed := map[string]func(*startupFlags){
		"insecure dev mode":  func(f *startupFlags) { f.dashboardPassword = ""; f.dashboardInsecureNoAuth = true },
		"dashboard disabled": func(f *startupFlags) { f.dashboardAddr = ""; f.dashboardPassword = "" },
		"https":              func(f *startupFlags) { f.dashboardTLSCert = "c.pem"; f.dashboardTLSKey = "k.pem" },
	}
	for name, mutate := range allowed {
		f := ok
		mutate(&f)
		if err := validateStartupFlags(f); err != nil {
			t.Errorf("%s: rejected: %v", name, err)
		}
	}
}

func TestResolveAdvertiseAPIAddr(t *testing.T) {
	for _, c := range []struct {
		explicit, api, raft, want string
		wantErr                   bool
	}{
		{"", ":7443", "10.0.0.5:7946", "10.0.0.5:7443", false},
		{"", "0.0.0.0:9000", "cp1.internal:7946", "cp1.internal:9000", false},
		{"", ":7443", "[fd00::5]:7946", "[fd00::5]:7443", false},
		{"lb.example:443", ":7443", "0.0.0.0:7946", "lb.example:443", false},
		{"", ":7443", "0.0.0.0:7946", "", true},
		{"", ":7443", ":7946", "", true},
		{"", "7443", "10.0.0.5:7946", "", true},
	} {
		got, err := resolveAdvertiseAPIAddr(c.explicit, c.api, c.raft)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("resolveAdvertiseAPIAddr(%q, %q, %q) = %q, %v; want %q (error: %v)", c.explicit, c.api, c.raft, got, err, c.want, c.wantErr)
		}
	}
}

type fixedVerifier struct{ err error }

func (f fixedVerifier) Verify(context.Context, string) error { return f.err }

func TestAnyImageVerifier(t *testing.T) {
	deny := fixedVerifier{errors.New("no")}
	if err := (anyImageVerifier{deny, fixedVerifier{}}).Verify(context.Background(), "img"); err != nil {
		t.Errorf("one passing verifier should admit: %v", err)
	}
	if err := (anyImageVerifier{deny, deny}).Verify(context.Background(), "img"); err == nil {
		t.Error("no passing verifier should refuse")
	}
}
