package transport_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestVersionSelectionDiscoveryAndCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-versions",
		"REQ-protocol-version-choice",
		"REQ-protocol-version-open",
		"REQ-protocol-extra-unknown",
		"REQ-protocol-version-invalid",
		"REQ-protocol-capability-selection",
		"REQ-protocol-capability-server",
		"REQ-protocol-capability-unknown",
		"REQ-protocol-capability-honour",
		"REQ-protocol-format",
		"REQ-protocol-id-spelling",
		"REQ-protocol-format-refusal",
		"REQ-protocol-format-unknown",
		"REQ-protocol-agent-session",
		"REQ-protocol-wire-ref",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()

	// EffectiveClientVersion reduces v2 -> v0 on receive-pack and upload-archive, preserves v1.
	eff, err := transport.EffectiveClientVersion(transport.ProtocolV2, transport.ServiceReceivePack)
	if err != nil || eff != transport.ProtocolV0 {
		t.Fatalf("EffectiveClientVersion(v2, receive-pack) = (%v, %v), want (0, nil)", eff, err)
	}
	eff, err = transport.EffectiveClientVersion(transport.ProtocolV1, transport.ServiceReceivePack)
	if err != nil || eff != transport.ProtocolV1 {
		t.Fatalf("EffectiveClientVersion(v1, receive-pack) = (%v, %v), want (1, nil)", eff, err)
	}
	if _, err := transport.EffectiveClientVersion(transport.ProtocolVersion(9), transport.ServiceUploadPack); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for invalid version, got %v", err)
	}

	// With version=1:version=2, upload-pack selects 2 and receive-pack selects 0 (not 1!).
	if got := transport.SelectServerVersion(transport.ServiceUploadPack, []string{"foo=bar:version=1:version=2:unknown"}); got != transport.ProtocolV2 {
		t.Fatalf("SelectServerVersion(upload-pack, v1:v2) = %v, want 2", got)
	}
	if got := transport.SelectServerVersion(transport.ServiceReceivePack, []string{"version=1:version=2"}); got != transport.ProtocolV0 {
		t.Fatalf("SelectServerVersion(receive-pack, v1:v2) = %v, want 0", got)
	}
	if got := transport.SelectServerVersion(transport.ServiceReceivePack, []string{"version=2:version=1"}); got != transport.ProtocolV0 {
		t.Fatalf("SelectServerVersion(receive-pack, v2:v1) = %v, want 0 (order-independent)", got)
	}

	envStr, err := transport.FormatGitProtocolEnv(transport.ProtocolV2, transport.ServiceUploadPack, []string{"session-id=abc123"})
	if err != nil || envStr != "version=2:session-id=abc123" {
		t.Fatalf("FormatGitProtocolEnv = (%q, %v)", envStr, err)
	}
	if _, err := transport.FormatGitProtocolEnv(transport.ProtocolV2, transport.ServiceUploadPack, []string{"bad:colon"}); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol on ':' in extra parameter, got %v", err)
	}
	parsedEnv := transport.ParseGitProtocolEnv(envStr)
	if len(parsedEnv) != 2 || parsedEnv[0] != "version=2" || parsedEnv[1] != "session-id=abc123" {
		t.Fatalf("ParseGitProtocolEnv(%q) = %v", envStr, parsedEnv)
	}

	// DiscoverVersion: v0, v1, v2, invalid version 3, v2 on receive-pack, ERR packet.
	var v1Buf bytes.Buffer
	v1Wr, _ := transport.NewProtocolWriter(&v1Buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV1), "version", lim)
	if err := transport.WriteServerVersionLine(ctx, v1Wr, transport.ServiceUploadPack, transport.ProtocolV1, lim); err != nil {
		t.Fatalf("WriteServerVersionLine(v1): %v", err)
	}
	v1Buf.Write(mustPktControl(pktline.KindFlush))
	v1Rd, _ := transport.NewProtocolReader(&v1Buf, transport.ServiceUploadPack, opt.Unset[transport.ProtocolVersion](), "version", lim)
	discVer, err := transport.DiscoverVersion(ctx, v1Rd, transport.ServiceUploadPack, lim)
	if err != nil || discVer != transport.ProtocolV1 {
		t.Fatalf("DiscoverVersion(v1) = (%v, %v)", discVer, err)
	}

	var v2ForRecv bytes.Buffer
	v2ForRecv.Write(mustPktText("version 2"))
	v2RecvRd, _ := transport.NewProtocolReader(&v2ForRecv, transport.ServiceReceivePack, opt.Unset[transport.ProtocolVersion](), "version", lim)
	if _, err := transport.DiscoverVersion(ctx, v2RecvRd, transport.ServiceReceivePack, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for version 2 on receive-pack, got %v", err)
	}

	var v3Buf bytes.Buffer
	v3Buf.Write(mustPktText("version 3"))
	v3Rd, _ := transport.NewProtocolReader(&v3Buf, transport.ServiceUploadPack, opt.Unset[transport.ProtocolVersion](), "version", lim)
	if _, err := transport.DiscoverVersion(ctx, v3Rd, transport.ServiceUploadPack, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for version 3, got %v", err)
	}

	var errPktBuf bytes.Buffer
	errPktBuf.Write(mustPktText("ERR repository offline"))
	errPktRd, _ := transport.NewProtocolReader(&errPktBuf, transport.ServiceUploadPack, opt.Unset[transport.ProtocolVersion](), "version", lim)
	if _, err := transport.DiscoverVersion(ctx, errPktRd, transport.ServiceUploadPack, lim); !errors.Is(err, transport.ErrRemote) {
		t.Fatalf("expected ErrRemote on ERR packet during DiscoverVersion, got %v", err)
	}

	// Object format resolution & mismatch precedence.
	advCaps, err := transport.ParseV1Capabilities("multi_ack object-format=sha256 agent=git/test unknown-cap=val", false, lim, pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV1, true, "adv", 0)
	if err != nil {
		t.Fatalf("ParseV1Capabilities: %v", err)
	}
	if v, ok := advCaps.Value("unknown-cap"); !ok || v != "val" {
		t.Fatalf("expected unknown capability preserved as data, got (%q, %v)", v, ok)
	}
	fmts, primary, err := transport.AdvertisedFormats(advCaps, pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV1, true, "adv")
	if err != nil || primary != object.SHA256 || len(fmts) != 1 {
		t.Fatalf("AdvertisedFormats = (%v, %v, %v)", fmts, primary, err)
	}
	blake3Sel := transport.NewCapabilityList(transport.Capability{Name: "object-format", Value: "blake3", HasValue: true})
	if _, err := transport.ResolveSelectedFormat(advCaps, blake3Sel, object.FormatUnset, pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV1, true, "req"); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol on unknown object-format blake3, got %v", err)
	}
	var fmtMismatch *object.FormatMismatchError
	sha256Sel := transport.NewCapabilityList(transport.Capability{Name: "object-format", Value: "sha256", HasValue: true})
	if _, err := transport.ResolveSelectedFormat(advCaps, sha256Sel, object.SHA1, pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV1, true, "req"); !errors.As(err, &fmtMismatch) {
		t.Fatalf("expected FormatMismatchError, got %v", err)
	}

	// ValidateWireID: format mismatch vs malformed hex, uppercase accepted on read, lowercase emitted on write.
	sha256Sample := testSHA256ID(7)
	if _, err := transport.ParseWireID(object.SHA1, sha256Sample.String(), "oid", pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV0, true, "adv", 0); !errors.As(err, &fmtMismatch) {
		t.Fatalf("expected FormatMismatchError parsing 64-hex SHA256 under SHA1, got %v", err)
	}
	sha1Sample := testSHA1ID(9)
	upperHex := bytes.ToUpper([]byte(sha1Sample.String()))
	parsedUpper, err := transport.ParseWireID(object.SHA1, string(upperHex), "oid", pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV0, true, "adv", 0)
	if err != nil || parsedUpper != sha1Sample {
		t.Fatalf("ParseWireID uppercase failed: (%v, %v)", parsedUpper, err)
	}
	formattedHex, err := transport.FormatWireID(object.SHA1, sha1Sample, "oid", transport.ServiceUploadPack, transport.ProtocolV0, true, "req")
	if err != nil || formattedHex != sha1Sample.String() {
		t.Fatalf("FormatWireID = (%q, %v)", formattedHex, err)
	}
	if _, err := transport.FormatWireID(object.SHA1, sha256Sample, "oid", transport.ServiceUploadPack, transport.ProtocolV0, true, "req"); !errors.As(err, &fmtMismatch) {
		t.Fatalf("expected FormatMismatchError formatting SHA256 ID under SHA1, got %v", err)
	}

	// ValidateAgentOrSessionID & ValidateClientCapabilities.
	if err := transport.ValidateAgentOrSessionID("agent", "git/custom-1.0", pktline.DirectionWrite, transport.ServiceUploadPack, transport.ProtocolV2, true, "req"); err != nil {
		t.Fatalf("ValidateAgentOrSessionID valid failed: %v", err)
	}
	if err := transport.ValidateAgentOrSessionID("agent", "bad space", pktline.DirectionWrite, transport.ServiceUploadPack, transport.ProtocolV2, true, "req"); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for whitespace in agent value, got %v", err)
	}
	unadvSelected := transport.NewCapabilityList(transport.Capability{Name: "unadvertised-feature"})
	if err := transport.ValidateClientCapabilities(advCaps, unadvSelected, pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV1, true, "req"); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol selecting unadvertised capability, got %v", err)
	}

	// ValidateWireRefName: HEAD and valid refs/* admitted, bare branch or traversal rejected.
	if _, err := transport.ValidateWireRefName("HEAD", "ref", pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV0, true, "adv", 0); err != nil {
		t.Fatalf("ValidateWireRefName(HEAD): %v", err)
	}
	if _, err := transport.ValidateWireRefName("refs/heads/main", "ref", pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV0, true, "adv", 0); err != nil {
		t.Fatalf("ValidateWireRefName(refs/heads/main): %v", err)
	}
	for _, badRef := range []string{"main", "refs/heads/../evil", "refs/heads/foo.lock", "refs/"} {
		if _, err := transport.ValidateWireRefName(badRef, "ref", pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV0, true, "adv", 0); !errors.Is(err, transport.ErrProtocol) {
			t.Fatalf("expected ErrProtocol for invalid wire ref %q, got %v", badRef, err)
		}
	}
}

func TestV1CapabilitiesRoundTripRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-v1-capabilities",
		"REQ-protocol-capability-unknown",
	)

	lim := transport.DefaultWireLimits()
	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(0, 12).Draw(rt, "count")
		items := make([]transport.Capability, 0, count)
		for range count {
			name := rapid.StringMatching(`[a-z][a-z0-9_-]{1,12}`).Draw(rt, "name")
			hasVal := rapid.Bool().Draw(rt, "hasVal")
			val := ""
			if hasVal {
				val = rapid.StringMatching(`[A-Za-z0-9._:/+-]{1,16}`).Draw(rt, "val")
			}
			items = append(items, transport.Capability{Name: name, Value: val, HasValue: hasVal})
		}
		caps := transport.NewCapabilityList(items...)
		wire, err := transport.FormatV1Capabilities(caps, lim, transport.ServiceUploadPack, transport.ProtocolV1, true, "adv")
		if err != nil {
			rt.Fatalf("FormatV1Capabilities: %v", err)
		}
		got, err := transport.ParseV1Capabilities(wire, false, lim, pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV1, true, "adv", 0)
		if err != nil {
			rt.Fatalf("ParseV1Capabilities(%q): %v", wire, err)
		}
		gotItems := got.Items()
		if len(gotItems) != len(items) {
			rt.Fatalf("len(got)=%d != len(items)=%d", len(gotItems), len(items))
		}
		for i := range items {
			if gotItems[i] != items[i] {
				rt.Fatalf("cap[%d] = %+v, want %+v", i, gotItems[i], items[i])
			}
		}
	})
}
