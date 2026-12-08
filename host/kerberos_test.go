package host_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/credential"
	hostpkg "github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubAddressLookup struct {
	addrs    map[string][]string
	addrErr  error
	names    map[string][]string
	namesErr error
}

func (s stubAddressLookup) LookupHostAddrs(_ context.Context, host string) ([]string, error) {
	if s.addrErr != nil {
		return nil, s.addrErr
	}
	return s.addrs[host], nil
}

func (s stubAddressLookup) LookupAddrNames(_ context.Context, addr string) ([]string, error) {
	if s.namesErr != nil {
		return nil, s.namesErr
	}
	return s.names[addr], nil
}

func TestResolveKerberosSettings(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-negotiate-like-git",
	)

	ctx := context.Background()

	// 1. KRB5_CONFIG exists + KRB5CCNAME carries FILE: prefix.
	e1 := hostpkg.NewEnvironment(hostpkg.EnvironmentOptions{
		Env: map[string]string{
			"KRB5_CONFIG": "/custom/krb5.conf",
			"KRB5CCNAME":  "FILE:/run/user/1000/krb5cc",
		},
		EffectiveUID: opt.Of[uint32](1000),
		StatOptional: func(_ context.Context, path string) (bool, error) {
			return path == "/custom/krb5.conf", nil
		},
	})
	s1, err := hostpkg.ResolveKerberosSettings(ctx, e1)
	if err != nil {
		t.Fatalf("ResolveKerberosSettings: %v", err)
	}
	if s1.ConfigPath != "/custom/krb5.conf" || !s1.HasCCache || s1.CCachePath != "/run/user/1000/krb5cc" || !s1.FASTDisabled {
		t.Fatalf("got %+v", s1)
	}

	// 2. KRB5_CONFIG missing on disk + KRB5CCNAME without FILE: prefix falls back to /etc/krb5.conf and /tmp/krb5cc_<uid>.
	e2 := hostpkg.NewEnvironment(hostpkg.EnvironmentOptions{
		Env: map[string]string{
			"KRB5_CONFIG": "/nonexistent/krb5.conf",
			"KRB5CCNAME":  "KEYRING:persistent:1000",
		},
		EffectiveUID: opt.Of[uint32](4242),
		StatOptional: func(_ context.Context, _ string) (bool, error) {
			return false, nil
		},
	})
	s2, err := hostpkg.ResolveKerberosSettings(ctx, e2)
	if err != nil {
		t.Fatalf("ResolveKerberosSettings fallback: %v", err)
	}
	if s2.ConfigPath != hostpkg.DefaultKerberosConfigPath || !s2.HasCCache || s2.CCachePath != "/tmp/krb5cc_4242" || !s2.FASTDisabled {
		t.Fatalf("got %+v", s2)
	}

	// 3. Unknown UID without FILE: KRB5CCNAME leaves HasCCache false.
	e3 := hostpkg.NewEnvironment(hostpkg.EnvironmentOptions{})
	s3, err := hostpkg.ResolveKerberosSettings(ctx, e3)
	if err != nil {
		t.Fatalf("ResolveKerberosSettings no uid: %v", err)
	}
	if s3.ConfigPath != hostpkg.DefaultKerberosConfigPath || s3.HasCCache || s3.CCachePath != "" || !s3.FASTDisabled {
		t.Fatalf("got %+v", s3)
	}

	// 4. Empty FILE: value does not silently fall back to /tmp/krb5cc_<uid>.
	e4 := hostpkg.NewEnvironment(hostpkg.EnvironmentOptions{
		Env:          map[string]string{"KRB5CCNAME": "FILE:"},
		EffectiveUID: opt.Of[uint32](1000),
	})
	s4, err := hostpkg.ResolveKerberosSettings(ctx, e4)
	if err != nil {
		t.Fatalf("ResolveKerberosSettings FILE: empty: %v", err)
	}
	if s4.HasCCache || s4.CCachePath != "" {
		t.Fatalf("expected empty FILE: to report HasCCache=false, got %+v", s4)
	}
}

func TestResolveNegotiateSPNHost(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-negotiate-host",
		"REQ-lfs-transfer-precedence",
	)

	ctx := context.Background()
	dest, err := credential.NewDestination("https", "lfs.example.com:8443", "org/repo.git")
	if err != nil {
		t.Fatalf("NewDestination: %v", err)
	}

	// Canonical reverse-DNS strips trailing dots while leaving dest unchanged.
	lookup := stubAddressLookup{
		addrs: map[string][]string{"lfs.example.com": {"192.0.2.10", "192.0.2.11"}},
		names: map[string][]string{"192.0.2.10": {" backend01.corp.example.com... ", "ignored.example.com."}},
	}
	lookup.names["192.0.2.10"][0] = "backend01.corp.example.com..."
	spnHost, err := hostpkg.ResolveNegotiateSPNHost(ctx, dest, "", lookup)
	if err != nil || spnHost != "backend01.corp.example.com" {
		t.Fatalf("ResolveNegotiateSPNHost = (%q, %v), want backend01.corp.example.com", spnHost, err)
	}
	if dest.Hostname() != "lfs.example.com" || dest.EffectivePort() != 8443 {
		t.Fatalf("Destination mutated: %+v", dest)
	}

	// Empty forward or reverse lookup retains original hostname (with trailing dot stripped).
	passthroughHost, err := hostpkg.ResolveNegotiateSPNHost(ctx, dest, "lfs.example.com.", hostpkg.PassthroughAddressLookup())
	if err != nil || passthroughHost != "lfs.example.com" {
		t.Fatalf("Passthrough ResolveNegotiateSPNHost = (%q, %v), want lfs.example.com", passthroughHost, err)
	}

	emptyPTR := stubAddressLookup{
		addrs: map[string][]string{"lfs.example.com": {"192.0.2.10"}},
		names: map[string][]string{},
	}
	noPTRHost, err := hostpkg.ResolveNegotiateSPNHost(ctx, dest, "lfs.example.com", emptyPTR)
	if err != nil || noPTRHost != "lfs.example.com" {
		t.Fatalf("Empty PTR ResolveNegotiateSPNHost = (%q, %v), want lfs.example.com", noPTRHost, err)
	}

	// Forward or reverse lookup failure returns *credential.SourceFailedError rather than falling back!
	if _, err := hostpkg.ResolveNegotiateSPNHost(ctx, dest, "lfs.example.com", stubAddressLookup{addrErr: errors.New("dns timeout")}); !errors.Is(err, credential.ErrSourceFailed) {
		t.Fatalf("forward lookup error = %v, want credential.ErrSourceFailed", err)
	}
	if _, err := hostpkg.ResolveNegotiateSPNHost(ctx, dest, "lfs.example.com", stubAddressLookup{
		addrs:    map[string][]string{"lfs.example.com": {"192.0.2.10"}},
		namesErr: errors.New("ptr servfail"),
	}); !errors.Is(err, credential.ErrSourceFailed) {
		t.Fatalf("reverse lookup error = %v, want credential.ErrSourceFailed", err)
	}

	// Empty hostname fails before already-cancelled context.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := hostpkg.ResolveNegotiateSPNHost(cancelledCtx, credential.Destination{}, "", hostpkg.PassthroughAddressLookup()); !errors.Is(err, credential.ErrSourceFailed) {
		t.Fatalf("empty host on cancelled ctx = %v, want credential.ErrSourceFailed", err)
	}
}

func TestRapidKerberosAndNegotiateHostInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-negotiate-like-git",
		"REQ-lfs-transfer-negotiate-host",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		cfgExists := rapid.Bool().Draw(rt, "cfgExists")
		useFilePrefix := rapid.Bool().Draw(rt, "useFilePrefix")
		uid := rapid.Uint32Range(0, 65535).Draw(rt, "uid")
		ccVal := "/tmp/custom_cc"
		if useFilePrefix {
			ccVal = "FILE:" + ccVal
		} else {
			ccVal = "DIR:" + ccVal
		}
		e := hostpkg.NewEnvironment(hostpkg.EnvironmentOptions{
			Env: map[string]string{
				"KRB5_CONFIG": "/opt/krb5.conf",
				"KRB5CCNAME":  ccVal,
			},
			EffectiveUID: opt.Of(uid),
			StatOptional: func(_ context.Context, _ string) (bool, error) {
				return cfgExists, nil
			},
		})
		got, err := hostpkg.ResolveKerberosSettings(ctx, e)
		if err != nil {
			rt.Fatalf("ResolveKerberosSettings: %v", err)
		}
		if !got.FASTDisabled {
			rt.Fatalf("FASTDisabled must always be true")
		}
		if cfgExists && got.ConfigPath != "/opt/krb5.conf" {
			rt.Fatalf("ConfigPath = %q, want /opt/krb5.conf", got.ConfigPath)
		}
		if !cfgExists && got.ConfigPath != hostpkg.DefaultKerberosConfigPath {
			rt.Fatalf("ConfigPath = %q, want %q", got.ConfigPath, hostpkg.DefaultKerberosConfigPath)
		}
		if useFilePrefix && got.CCachePath != "/tmp/custom_cc" {
			rt.Fatalf("CCachePath = %q, want /tmp/custom_cc", got.CCachePath)
		}
		if !useFilePrefix && !strings.HasPrefix(got.CCachePath, "/tmp/krb5cc_") {
			rt.Fatalf("CCachePath = %q, want /tmp/krb5cc_<uid>", got.CCachePath)
		}

		dots := rapid.IntRange(0, 4).Draw(rt, "dots")
		ptr := "canon.example.internal" + strings.Repeat(".", dots)
		spn, sErr := hostpkg.ResolveNegotiateSPNHost(ctx, credential.Destination{}, "orig.example.internal", stubAddressLookup{
			addrs: map[string][]string{"orig.example.internal": {"10.0.0.1"}},
			names: map[string][]string{"10.0.0.1": {ptr}},
		})
		if sErr != nil || spn != "canon.example.internal" {
			rt.Fatalf("ResolveNegotiateSPNHost(%q) = (%q, %v)", ptr, spn, sErr)
		}
	})
}
