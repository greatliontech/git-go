package filterproto_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCapabilitiesAndDirections(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-process-request",
	)

	if filterproto.ProtocolVersion != 2 ||
		filterproto.ClientGreeting != "git-filter-client" ||
		filterproto.ServerGreeting != "git-filter-server" {
		t.Fatal("unexpected protocol greeting/version constants")
	}

	if filterproto.AllCapabilities != (filterproto.CapClean | filterproto.CapSmudge | filterproto.CapDelay) {
		t.Fatalf("AllCapabilities = %#x", uint8(filterproto.AllCapabilities))
	}
	if filterproto.AllCapabilities.Has(0) {
		t.Fatal("Capability.Has(0) must be false")
	}
	if !filterproto.AllCapabilities.Has(filterproto.CapClean | filterproto.CapDelay) {
		t.Fatal("expected AllCapabilities.Has(CapClean|CapDelay)")
	}
	if filterproto.Capability(0).String() != "none" {
		t.Fatalf("Capability(0).String() = %q, want none", filterproto.Capability(0).String())
	}
	if filterproto.AllCapabilities.String() != "clean|smudge|delay" {
		t.Fatalf("AllCapabilities.String() = %q", filterproto.AllCapabilities.String())
	}
	badCap := filterproto.Capability(0x80)
	if badCap.Valid() || !strings.Contains(badCap.String(), "0x80") {
		t.Fatalf("bad Capability(0x80): Valid=%v String=%q", badCap.Valid(), badCap.String())
	}

	for _, name := range []string{"clean", "smudge", "delay"} {
		c, ok := filterproto.ParseCapability(name)
		if !ok || !c.Valid() || c.String() != name {
			t.Fatalf("ParseCapability(%q) = (%v, %v)", name, c, ok)
		}
	}
	if _, ok := filterproto.ParseCapability("unknown"); ok {
		t.Fatal("expected ParseCapability(unknown) == false")
	}

	if !filterproto.DirectionClean.Valid() || filterproto.DirectionClean.String() != "clean" || filterproto.DirectionClean.Capability() != filterproto.CapClean {
		t.Fatal("DirectionClean mismatch")
	}
	if !filterproto.DirectionSmudge.Valid() || filterproto.DirectionSmudge.String() != "smudge" || filterproto.DirectionSmudge.Capability() != filterproto.CapSmudge {
		t.Fatal("DirectionSmudge mismatch")
	}
	if filterproto.Direction(0).Valid() || filterproto.Direction(0).String() != "unknown" || filterproto.Direction(0).Capability() != 0 {
		t.Fatal("Direction(0) mismatch")
	}
	if filterproto.Direction(9).Valid() || !strings.Contains(filterproto.Direction(9).String(), "Direction(9)") {
		t.Fatal("Direction(9) mismatch")
	}
	if d, ok := filterproto.ParseDirection("clean"); !ok || d != filterproto.DirectionClean {
		t.Fatalf("ParseDirection(clean) = (%v, %v)", d, ok)
	}
	if d, ok := filterproto.ParseDirection("smudge"); !ok || d != filterproto.DirectionSmudge {
		t.Fatalf("ParseDirection(smudge) = (%v, %v)", d, ok)
	}
	if _, ok := filterproto.ParseDirection("list_available_blobs"); ok {
		t.Fatal("ParseDirection(list_available_blobs) must be false")
	}
}

func TestHandshakeClientAndServerValidationAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-precedence",
		"REQ-content-filter-cancel-request",
	)

	r := pktline.NewReader(strings.NewReader(""))
	w := pktline.NewWriter(&bytes.Buffer{})

	assertNilCtxPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic on nil context", name)
			}
		}()
		fn()
	}
	var nilCtx context.Context
	assertNilCtxPanic("HandshakeClient", func() {
		_, _ = filterproto.HandshakeClient(nilCtx, r, w, "drv", filterproto.AllCapabilities)
	})
	assertNilCtxPanic("HandshakeServer", func() {
		_, _ = filterproto.HandshakeServer(nilCtx, r, w, filterproto.AllCapabilities)
	})
	assertNilCtxPanic("ReadStatusList", func() {
		_, _ = filterproto.ReadStatusList(nilCtx, r, "drv", "p", filterproto.DirectionClean, "")
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Invalid options take precedence over already-cancelled context.
	if _, err := filterproto.HandshakeClient(canceledCtx, nil, w, "drv", filterproto.AllCapabilities); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("HandshakeClient(nil r) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.HandshakeClient(canceledCtx, r, nil, "drv", filterproto.AllCapabilities); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("HandshakeClient(nil w) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.HandshakeClient(canceledCtx, r, w, "drv", filterproto.Capability(0x40)); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("HandshakeClient(bad caps) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.HandshakeServer(canceledCtx, nil, w, filterproto.AllCapabilities); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("HandshakeServer(nil r) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.HandshakeServer(canceledCtx, r, nil, filterproto.AllCapabilities); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("HandshakeServer(nil w) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.HandshakeServer(canceledCtx, r, w, filterproto.Capability(0x40)); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("HandshakeServer(bad caps) = %v, want ErrInvalidOptions", err)
	}
	if _, err := filterproto.ReadStatusList(canceledCtx, nil, "drv", "p", filterproto.DirectionClean, ""); !errors.Is(err, filterproto.ErrInvalidOptions) {
		t.Fatalf("ReadStatusList(nil r) = %v, want ErrInvalidOptions", err)
	}

	// Valid options with cancelled context return context.Canceled directly.
	if _, err := filterproto.HandshakeClient(canceledCtx, r, w, "drv", filterproto.AllCapabilities); !errors.Is(err, context.Canceled) {
		t.Fatalf("HandshakeClient(canceled) = %v, want context.Canceled", err)
	}
	if _, err := filterproto.HandshakeServer(canceledCtx, r, w, filterproto.AllCapabilities); !errors.Is(err, context.Canceled) {
		t.Fatalf("HandshakeServer(canceled) = %v, want context.Canceled", err)
	}
	if _, err := filterproto.ReadStatusList(canceledCtx, r, "drv", "p", filterproto.DirectionClean, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadStatusList(canceled) = %v, want context.Canceled", err)
	}
}

func TestHandshakeWireFailuresAndIgnoredMetadata(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-packets",
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-process-broken",
	)

	ctx := context.Background()

	// Client ignores non-capability= lines in server capability reply.
	srvGood := buildTextPackets(t,
		"git-filter-server",
		"version=2",
		"0000",
		"note=informational",
		"capability=clean",
		"capability=delay",
		"0000",
	)
	var clientOut bytes.Buffer
	gotCaps, err := filterproto.HandshakeClient(
		ctx,
		pktline.NewReader(bytes.NewReader(srvGood)),
		pktline.NewWriter(&clientOut),
		"lfs",
		filterproto.AllCapabilities,
	)
	if err != nil || gotCaps != (filterproto.CapClean|filterproto.CapDelay) {
		t.Fatalf("HandshakeClient = (%v, %v), want (clean|delay, nil)", gotCaps, err)
	}
	wantClientWire := string(buildTextPackets(t,
		"git-filter-client",
		"version=2",
		"0000",
		"capability=clean",
		"capability=smudge",
		"capability=delay",
		"0000",
	))
	if clientOut.String() != wantClientWire {
		t.Fatalf("client handshake wire =\n%q\nwant:\n%q", clientOut.String(), wantClientWire)
	}

	badServerReplies := []struct {
		name  string
		bytes []byte
	}{
		{"empty-eof", nil},
		{"wrong-greeting", buildTextPackets(t, "git-filter-wrong", "version=2", "0000")},
		{"flush-greeting", buildTextPackets(t, "0000")},
		{"wrong-version", buildTextPackets(t, "git-filter-server", "version=3", "0000")},
		{"extra-version-line", buildTextPackets(t, "git-filter-server", "version=2", "version=3", "0000")},
		{"unknown-cap", buildTextPackets(t, "git-filter-server", "version=2", "0000", "capability=bogus", "0000")},
		{"unoffered-cap", buildTextPackets(t, "git-filter-server", "version=2", "0000", "capability=delay", "0000")},
		{"delim-in-caps", buildTextPackets(t, "git-filter-server", "version=2", "0000", "0001")},
		{"malformed-pkt", []byte("0003")},
	}
	for _, tc := range badServerReplies {
		_, hErr := filterproto.HandshakeClient(
			ctx,
			pktline.NewReader(bytes.NewReader(tc.bytes)),
			pktline.NewWriter(&bytes.Buffer{}),
			"lfs",
			filterproto.CapClean,
		)
		var ferr *filterproto.FilterError
		if !errors.As(hErr, &ferr) || ferr.Reason != filterproto.FailureHandshake {
			t.Fatalf("%s: HandshakeClient err = %v, want *FilterError(FailureHandshake)", tc.name, hErr)
		}
	}

	// Server accepts multi-version client and unknown future client capabilities.
	clientMulti := buildTextPackets(t,
		"git-filter-client",
		"version=42",
		"version=2",
		"0000",
		"capability=clean",
		"capability=smudge",
		"capability=future-ext",
		"0000",
	)
	var srvOut bytes.Buffer
	srvCaps, err := filterproto.HandshakeServer(
		ctx,
		pktline.NewReader(bytes.NewReader(clientMulti)),
		pktline.NewWriter(&srvOut),
		filterproto.CapSmudge|filterproto.CapDelay,
	)
	if err != nil || srvCaps != filterproto.CapSmudge {
		t.Fatalf("HandshakeServer = (%v, %v), want (smudge, nil)", srvCaps, err)
	}

	badClientOpenings := []struct {
		name  string
		bytes []byte
	}{
		{"empty-eof", nil},
		{"wrong-greeting", buildTextPackets(t, "git-filter-server", "version=2", "0000")},
		{"no-versions", buildTextPackets(t, "git-filter-client", "0000")},
		{"missing-v2", buildTextPackets(t, "git-filter-client", "version=1", "0000")},
		{"non-numeric-version", buildTextPackets(t, "git-filter-client", "version=two", "0000")},
		{"delim-in-version", buildTextPackets(t, "git-filter-client", "version=2", "0001")},
		{"bad-cap-line", buildTextPackets(t, "git-filter-client", "version=2", "0000", "bogus=1", "0000")},
		{"empty-cap-name", buildTextPackets(t, "git-filter-client", "version=2", "0000", "capability=", "0000")},
	}
	for _, tc := range badClientOpenings {
		_, sErr := filterproto.HandshakeServer(
			ctx,
			pktline.NewReader(bytes.NewReader(tc.bytes)),
			pktline.NewWriter(&bytes.Buffer{}),
			filterproto.AllCapabilities,
		)
		var ferr *filterproto.FilterError
		if !errors.As(sErr, &ferr) || ferr.Reason != filterproto.FailureHandshake {
			t.Fatalf("%s: HandshakeServer err = %v, want *FilterError(FailureHandshake)", tc.name, sErr)
		}
	}
}

func TestReadStatusListLastWinsAndDefaults(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-response",
		"REQ-content-filter-process-status-fields",
	)

	ctx := context.Background()

	wire := buildTextPackets(t,
		"extra=ignored",
		"status=error",
		"another=value=with=equals",
		"status=success",
		"0000",
	)
	got, err := filterproto.ReadStatusList(ctx, pktline.NewReader(bytes.NewReader(wire)), "drv", "a.txt", filterproto.DirectionClean, "")
	if err != nil || got != "success" {
		t.Fatalf("ReadStatusList(last-wins) = (%q, %v), want (\"success\", nil)", got, err)
	}

	emptyFlush := buildTextPackets(t, "unknown=1", "0000")
	gotDefault, err := filterproto.ReadStatusList(ctx, pktline.NewReader(bytes.NewReader(emptyFlush)), "drv", "a.txt", filterproto.DirectionClean, "success")
	if err != nil || gotDefault != "success" {
		t.Fatalf("ReadStatusList(default=success) = (%q, %v), want (\"success\", nil)", gotDefault, err)
	}

	_, eofErr := filterproto.ReadStatusList(ctx, pktline.NewReader(bytes.NewReader(nil)), "drv", "a.txt", filterproto.DirectionClean, "")
	var ferr *filterproto.FilterError
	if !errors.As(eofErr, &ferr) || ferr.Reason != filterproto.FailureProcessBroken {
		t.Fatalf("ReadStatusList(EOF) = %v, want FailureProcessBroken", eofErr)
	}

	delimBytes := buildTextPackets(t, "0001")
	_, delimErr := filterproto.ReadStatusList(ctx, pktline.NewReader(bytes.NewReader(delimBytes)), "drv", "a.txt", filterproto.DirectionClean, "")
	if !errors.As(delimErr, &ferr) || ferr.Reason != filterproto.FailureProtocol {
		t.Fatalf("ReadStatusList(delim) = %v, want FailureProtocol", delimErr)
	}
}

func TestHandshakeNegotiationRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-packets",
		"REQ-content-filter-process-handshake",
	)

	rapid.Check(t, func(rt *rapid.T) {
		offered := filterproto.Capability(rapid.Uint8Range(0, uint8(filterproto.AllCapabilities)).Draw(rt, "offered"))
		supported := filterproto.Capability(rapid.Uint8Range(0, uint8(filterproto.AllCapabilities)).Draw(rt, "supported"))

		ctx := context.Background()
		cPipe, sPipe := pktline.NewMemoryPipe()

		var wg sync.WaitGroup
		var srvCaps filterproto.Capability
		var srvErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			srvCaps, srvErr = filterproto.HandshakeServer(
				ctx,
				pktline.NewReader(sPipe),
				pktline.NewWriter(sPipe),
				supported,
			)
		}()

		cliCaps, cliErr := filterproto.HandshakeClient(
			ctx,
			pktline.NewReader(cPipe),
			pktline.NewWriter(cPipe),
			"prop-drv",
			offered,
		)
		wg.Wait()
		_ = cPipe.Close()
		_ = sPipe.Close()

		if cliErr != nil || srvErr != nil {
			rt.Fatalf("handshake failed: cliErr=%v srvErr=%v", cliErr, srvErr)
		}
		want := offered & supported
		if cliCaps != want || srvCaps != want {
			rt.Fatalf("negotiated = (cli=%v, srv=%v), want %v", cliCaps, srvCaps, want)
		}
	})
}
