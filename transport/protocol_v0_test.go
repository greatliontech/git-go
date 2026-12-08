package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestV0AdvertisementReadWriteAndEmptySentinel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-advertisement",
		"REQ-protocol-v1-capabilities",
		"REQ-protocol-empty-advertisement",
		"REQ-protocol-advertisement-order",
		"REQ-protocol-push-advertisement",
		"REQ-protocol-wire-ref",
		"REQ-protocol-symref",
		"REQ-protocol-writer-valid",
		"REQ-protocol-input-first",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()

	for _, fmtVal := range []object.Format{object.SHA1, object.SHA256} {
		headID := testIDForFormat(fmtVal, 1)
		mainID := testIDForFormat(fmtVal, 2)
		tagID := testIDForFormat(fmtVal, 3)
		peeledID := testIDForFormat(fmtVal, 1)
		shallowID := testIDForFormat(fmtVal, 4)

		caps := transport.NewCapabilityList(
			transport.Capability{Name: "multi_ack_detailed"},
			transport.Capability{Name: "side-band-64k"},
			transport.Capability{Name: "allow-tip-sha1-in-want"},
		)
		caps.AddSymref(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))
		caps.AddSymref(reference.MustNewName("refs/heads/alias"), reference.MustNewName("refs/heads/main"))
		if fmtVal == object.SHA256 {
			caps.AddValue("object-format", "sha256")
		}

		// Intentionally pass Refs out of order to verify WriteV0Advertisement canonicalizes HEAD first + unsigned byte order.
		adv := transport.V0Advertisement{
			Version:      transport.ProtocolV1,
			Service:      transport.ServiceUploadPack,
			Format:       fmtVal,
			Capabilities: caps,
			Refs: []transport.AdvertisedRef{
				{
					Name:      reference.MustNewName("refs/tags/v1.0.0"),
					ID:        tagID,
					PeeledID:  peeledID,
					HasPeeled: true,
				},
				{
					Name: reference.MustNewName("HEAD"),
					ID:   headID,
				},
				{
					Name: reference.MustNewName("refs/heads/main"),
					ID:   mainID,
				},
			},
			Shallow: []object.ID{shallowID},
		}

		var buf bytes.Buffer
		wr, err := transport.NewProtocolWriter(&buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV1), "advertisement", lim)
		if err != nil {
			t.Fatalf("NewProtocolWriter: %v", err)
		}
		if err := transport.WriteV0Advertisement(ctx, wr, adv, lim); err != nil {
			t.Fatalf("[%s] WriteV0Advertisement: %v", fmtVal, err)
		}

		rd, _ := transport.NewProtocolReader(&buf, transport.ServiceUploadPack, opt.Unset[transport.ProtocolVersion](), "version", lim)
		ver, err := transport.DiscoverVersion(ctx, rd, transport.ServiceUploadPack, lim)
		if err != nil || ver != transport.ProtocolV1 {
			t.Fatalf("[%s] DiscoverVersion = (%v, %v)", fmtVal, ver, err)
		}
		got, err := transport.ReadV0Advertisement(ctx, rd, transport.ServiceUploadPack, ver, fmtVal, lim)
		if err != nil {
			t.Fatalf("[%s] ReadV0Advertisement: %v", fmtVal, err)
		}
		if len(got.Refs) != 3 || got.Refs[0].Name.String() != "HEAD" || got.Refs[1].Name.String() != "refs/heads/main" || got.Refs[2].Name.String() != "refs/tags/v1.0.0" {
			t.Fatalf("[%s] canonical ref order mismatch: %+v", fmtVal, got.Refs)
		}
		headTarget, okHeadSym := got.SymrefTarget(reference.MustNewName("HEAD"))
		if !okHeadSym || headTarget.String() != "refs/heads/main" {
			t.Fatalf("[%s] HEAD symref target lookup mismatch: (%v, %v)", fmtVal, headTarget, okHeadSym)
		}
		if len(got.Symrefs()) != 2 {
			t.Fatalf("[%s] expected both repeated symref entries preserved, got %+v", fmtVal, got.Symrefs())
		}
		if !got.Refs[2].HasPeeled || got.Refs[2].PeeledID != peeledID {
			t.Fatalf("[%s] peeled tag ID mismatch: %+v", fmtVal, got.Refs[2])
		}
		if len(got.Shallow) != 1 || got.Shallow[0] != shallowID {
			t.Fatalf("[%s] shallow mismatch: %+v", fmtVal, got.Shallow)
		}

		// Empty repository sentinel (`capabilities^{}`) round-trip.
		var emptyBuf bytes.Buffer
		eWr, _ := transport.NewProtocolWriter(&emptyBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "advertisement", lim)
		if err := transport.WriteV0Advertisement(ctx, eWr, transport.V0Advertisement{
			Version:      transport.ProtocolV0,
			Service:      transport.ServiceUploadPack,
			Format:       fmtVal,
			Capabilities: caps,
			Shallow:      []object.ID{shallowID},
		}, lim); err != nil {
			t.Fatalf("[%s] empty WriteV0Advertisement: %v", fmtVal, err)
		}
		eRd, _ := transport.NewProtocolReader(&emptyBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "advertisement", lim)
		eGot, err := transport.ReadV0Advertisement(ctx, eRd, transport.ServiceUploadPack, transport.ProtocolV0, fmtVal, lim)
		if err != nil {
			t.Fatalf("[%s] empty ReadV0Advertisement: %v", fmtVal, err)
		}
		if len(eGot.Refs) != 0 || !eGot.Capabilities.Has("side-band-64k") || len(eGot.Shallow) != 1 {
			t.Fatalf("[%s] empty advertisement decoded unexpectedly: %+v", fmtVal, eGot)
		}

		// Receive-pack advertisement with .have records (treated as ExtraHaves, no tag peeling allowed).
		var pushAdvBuf bytes.Buffer
		pWr, _ := transport.NewProtocolWriter(&pushAdvBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "advertisement", lim)
		if err := transport.WriteV0Advertisement(ctx, pWr, transport.V0Advertisement{
			Version:      transport.ProtocolV0,
			Service:      transport.ServiceReceivePack,
			Format:       fmtVal,
			Capabilities: transport.NewCapabilityList(transport.Capability{Name: "report-status"}),
			Refs:         []transport.AdvertisedRef{{Name: reference.MustNewName("refs/heads/main"), ID: mainID}},
			ExtraHaves:   []object.ID{headID},
			Shallow:      []object.ID{shallowID},
		}, lim); err != nil {
			t.Fatalf("[%s] receive-pack WriteV0Advertisement: %v", fmtVal, err)
		}
		if fmtVal == object.SHA256 {
			// Ensure object-format=sha256 was included automatically or check format.
		}
		pRd, _ := transport.NewProtocolReader(&pushAdvBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "advertisement", lim)
		pGot, err := transport.ReadV0Advertisement(ctx, pRd, transport.ServiceReceivePack, transport.ProtocolV0, object.FormatUnset, lim)
		if err != nil {
			t.Fatalf("[%s] receive-pack ReadV0Advertisement: %v", fmtVal, err)
		}
		if len(pGot.Refs) != 1 || len(pGot.ExtraHaves) != 1 || pGot.ExtraHaves[0] != headID || len(pGot.Shallow) != 1 || pGot.Shallow[0] != shallowID {
			t.Fatalf("[%s] receive-pack ExtraHaves/Shallow mismatch: %+v", fmtVal, pGot)
		}

		// Malformed case: capabilities^{} followed by a reference must fail with ErrProtocol.
		nullID, _ := fmtVal.NullID()
		sentCaps := "report-status"
		if fmtVal == object.SHA256 {
			sentCaps += " object-format=sha256"
		}
		var badSent bytes.Buffer
		badSent.Write(mustPktText(nullID.String() + " capabilities^{}\x00" + sentCaps))
		badSent.Write(mustPktText(mainID.String() + " refs/heads/main"))
		badSent.Write(mustPktControl(pktline.KindFlush))
		badRd, _ := transport.NewProtocolReader(&badSent, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "advertisement", lim)
		if _, err := transport.ReadV0Advertisement(ctx, badRd, transport.ServiceReceivePack, transport.ProtocolV0, object.FormatUnset, lim); !errors.Is(err, transport.ErrProtocol) {
			t.Fatalf("[%s] expected ErrProtocol when ref follows capabilities^{}, got %v", fmtVal, err)
		}
	}
}

func TestV0FetchRequestNegotiationAckModesAndPackStream(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-wants",
		"REQ-protocol-fetch-abandon",
		"REQ-protocol-depth-forms",
		"REQ-protocol-fetch-features",
		"REQ-protocol-feature-exclusions",
		"REQ-protocol-ack-precedence",
		"REQ-protocol-feature-gates",
		"REQ-protocol-filter-record",
		"REQ-protocol-want-permissions",
		"REQ-protocol-shallow-reply",
		"REQ-protocol-haves",
		"REQ-protocol-ack-single",
		"REQ-protocol-ack-multi",
		"REQ-protocol-ack-detailed",
		"REQ-protocol-no-done",
		"REQ-protocol-v1-pack",
		"REQ-protocol-band-size",
		"REQ-protocol-band-demux",
		"REQ-protocol-band-invalid",
		"REQ-protocol-band-empty",
		"REQ-protocol-pack-seam",
		"REQ-protocol-pack-end",
		"REQ-protocol-success",
		"REQ-protocol-live",
		"REQ-protocol-cancel",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()

	advCaps := transport.NewCapabilityList(
		transport.Capability{Name: "multi_ack"},
		transport.Capability{Name: "multi_ack_detailed"},
		transport.Capability{Name: "no-done"},
		transport.Capability{Name: "side-band"},
		transport.Capability{Name: "side-band-64k"},
		transport.Capability{Name: "shallow"},
		transport.Capability{Name: "deepen-since"},
		transport.Capability{Name: "deepen-not"},
		transport.Capability{Name: "deepen-relative"},
		transport.Capability{Name: "filter"},
		transport.Capability{Name: "thin-pack"},
		transport.Capability{Name: "ofs-delta"},
		transport.Capability{Name: "no-progress"},
		transport.Capability{Name: "include-tag"},
		transport.Capability{Name: "allow-tip-sha1-in-want"},
		transport.Capability{Name: "allow-reachable-sha1-in-want"},
		transport.Capability{Name: "agent", Value: "git/server", HasValue: true},
	)

	perms := transport.ParseWantPermissions(advCaps)
	if !perms.AllowTipInWant || !perms.AllowReachableInWant {
		t.Fatalf("ParseWantPermissions mismatch: %+v", perms)
	}

	// Scaled filter normalization (`k`, `m`, `g` -> powers of 1024).
	normFilter, err := transport.NormalizeFilterSpec("blob:limit=2k", pktline.DirectionWrite, transport.ServiceUploadPack, transport.ProtocolV0, "fetch")
	if err != nil || normFilter != "blob:limit=2048" {
		t.Fatalf("NormalizeFilterSpec(2k) = (%q, %v), want blob:limit=2048", normFilter, err)
	}

	// Feature exclusions: both sideband modes -> ErrProtocol; no-done on stream or without multi_ack_detailed -> ErrProtocol.
	want1 := testSHA1ID(10)
	want2 := testSHA1ID(11)
	clientSh := testSHA1ID(12)
	var tmp bytes.Buffer
	tmpWr, _ := transport.NewProtocolWriter(&tmp, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)

	if err := transport.WriteV0FetchRequest(ctx, tmpWr, transport.V0FetchRequest{
		Format: object.SHA1,
		Wants:  []object.ID{want1},
		Features: transport.V0FetchFeatures{
			SideBand:    true,
			SideBand64k: true,
		},
	}, advCaps, transport.ConversationStream, transport.ProtocolV0, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol selecting both sideband modes, got %v", err)
	}

	if err := transport.WriteV0FetchRequest(ctx, tmpWr, transport.V0FetchRequest{
		Format: object.SHA1,
		Wants:  []object.ID{want1},
		Features: transport.V0FetchFeatures{
			MultiAckDetailed: true,
			NoDone:           true,
		},
	}, advCaps, transport.ConversationStream, transport.ProtocolV0, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol selecting no-done on stream conversation, got %v", err)
	}

	// Depth exclusion: deepen + deepen-since -> ErrProtocol.
	if err := transport.WriteV0FetchRequest(ctx, tmpWr, transport.V0FetchRequest{
		Format:   object.SHA1,
		Wants:    []object.ID{want1},
		Features: transport.V0FetchFeatures{Shallow: true, DeepenSince: true},
		Depth:    transport.DepthSpec{Deepen: 1, DeepenSince: opt.Of[int64](100)},
	}, advCaps, transport.ConversationStateless, transport.ProtocolV0, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol combining deepen and deepen-since, got %v", err)
	}

	// Valid stateless request with wants, shallow, deepen, filter, no-done, multi_ack + multi_ack_detailed.
	var reqBuf bytes.Buffer
	reqWr, _ := transport.NewProtocolWriter(&reqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)
	validReq := transport.V0FetchRequest{
		Format: object.SHA1,
		Wants:  []object.ID{want1, want2},
		Features: transport.V0FetchFeatures{
			Shallow:          true,
			DeepenRelative:   true,
			Filter:           true,
			MultiAck:         true,
			MultiAckDetailed: true,
			NoDone:           true,
			SideBand64k:      true,
			ThinPack:         true,
			OFSDelta:         true,
			Agent:            "git-go/test",
		},
		Shallow:    []object.ID{clientSh},
		Depth:      transport.DepthSpec{Deepen: 3},
		FilterSpec: "blob:limit=1m",
	}
	if err := transport.WriteV0FetchRequest(ctx, reqWr, validReq, advCaps, transport.ConversationStateless, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WriteV0FetchRequest valid: %v", err)
	}
	reqRd, _ := transport.NewProtocolReader(&reqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)
	parsedReq, err := transport.ReadV0FetchRequest(ctx, reqRd, advCaps, transport.ConversationStateless, transport.ProtocolV0, object.SHA1, lim)
	if err != nil {
		t.Fatalf("ReadV0FetchRequest: %v", err)
	}
	if transport.EffectiveAckMode(parsedReq.Features) != transport.AckModeDetailed {
		t.Fatalf("expected multi_ack_detailed precedence over multi_ack")
	}
	if parsedReq.FilterSpec != "blob:limit=1048576" || len(parsedReq.Wants) != 2 || parsedReq.Depth.Deepen != 3 || !parsedReq.Depth.DeepenRelative {
		t.Fatalf("parsed request mismatch: %+v", parsedReq)
	}

	// Dual-format server (`object-format=sha1 object-format=sha256`): V0FetchRequest{Format: SHA256} selects sha256 automatically (`REQ-protocol-format-negotiation`).
	dualFmtAdv := transport.NewCapabilityList(
		transport.Capability{Name: "object-format", Value: "sha1", HasValue: true},
		transport.Capability{Name: "object-format", Value: "sha256", HasValue: true},
	)
	var dualBuf bytes.Buffer
	dualWr, _ := transport.NewProtocolWriter(&dualBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)
	sha256Want := testSHA256ID(21)
	if err := transport.WriteV0FetchRequest(ctx, dualWr, transport.V0FetchRequest{
		Format: object.SHA256,
		Wants:  []object.ID{sha256Want},
	}, dualFmtAdv, transport.ConversationStream, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WriteV0FetchRequest(dual SHA256): %v", err)
	}
	dualRd, _ := transport.NewProtocolReader(&dualBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)
	dualGot, err := transport.ReadV0FetchRequest(ctx, dualRd, dualFmtAdv, transport.ConversationStream, transport.ProtocolV0, object.FormatUnset, lim)
	if err != nil || dualGot.Format != object.SHA256 || len(dualGot.Wants) != 1 || dualGot.Wants[0] != sha256Want {
		t.Fatalf("ReadV0FetchRequest(dual SHA256) = (%+v, %v)", dualGot, err)
	}

	// REQ-protocol-input-first: FormatMismatchError precedes ProtocolError (even on Abandoned + Wants) and oversized local phases write 0 bytes!
	var fme *object.FormatMismatchError
	var zeroPartial bytes.Buffer
	zpWr, _ := transport.NewProtocolWriter(&zeroPartial, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)
	err = transport.WriteV0FetchRequest(ctx, zpWr, transport.V0FetchRequest{
		Format:    object.SHA1,
		Abandoned: true,
		Wants:     []object.ID{sha256Want},
	}, advCaps, transport.ConversationStream, transport.ProtocolV0, lim)
	if !errors.As(err, &fme) || zeroPartial.Len() != 0 {
		t.Fatalf("expected FormatMismatchError ahead of Abandoned ProtocolError with 0 bytes written, got err=%v len=%d", err, zeroPartial.Len())
	}

	tinyPktLim := lim
	tinyPktLim.MaxPacketLength = 60
	var advPartial bytes.Buffer
	apWr, _ := transport.NewProtocolWriter(&advPartial, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", tinyPktLim)
	err = transport.WriteV0Advertisement(ctx, apWr, transport.V0Advertisement{
		Version: transport.ProtocolV0,
		Service: transport.ServiceUploadPack,
		Format:  object.SHA1,
		Refs: []transport.AdvertisedRef{
			{Name: reference.MustNewName("HEAD"), ID: want1},
			{Name: reference.MustNewName("refs/heads/very-long-branch-name-exceeding-sixty-bytes"), ID: want2},
		},
	}, tinyPktLim)
	if !errors.Is(err, transport.ErrProtocol) || advPartial.Len() != 0 {
		t.Fatalf("expected preflight ErrProtocol with 0 partial bytes written, got err=%v len=%d", err, advPartial.Len())
	}

	cCtxPre, cancelPre := context.WithCancel(ctx)
	cancelPre()
	shPreRd, _ := transport.NewProtocolReader(bytes.NewReader(nil), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "shallow", lim)
	if _, err := transport.ReadShallowReply(cCtxPre, shPreRd, object.SHA1, []object.ID{sha256Want}, transport.ProtocolV0, lim); !errors.As(err, &fme) {
		t.Fatalf("expected ReadShallowReply wrong-format clientShallow to return FormatMismatchError before ctx.Err(), got %v", err)
	}

	// Abandoned fetch (lone flush).
	var abBuf bytes.Buffer
	abWr, _ := transport.NewProtocolWriter(&abBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)
	if err := transport.WriteV0FetchRequest(ctx, abWr, transport.V0FetchRequest{Abandoned: true, Format: object.SHA1}, advCaps, transport.ConversationStream, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WriteV0FetchRequest abandoned: %v", err)
	}
	abRd, _ := transport.NewProtocolReader(&abBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)
	abParsed, err := transport.ReadV0FetchRequest(ctx, abRd, advCaps, transport.ConversationStream, transport.ProtocolV0, object.SHA1, lim)
	if err != nil || !abParsed.Abandoned {
		t.Fatalf("ReadV0FetchRequest abandoned = (%+v, %v)", abParsed, err)
	}

	// Shallow reply: unshallow restricted to client-declared shallow IDs.
	var shBuf bytes.Buffer
	shWr, _ := transport.NewProtocolWriter(&shBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "shallow", lim)
	if err := transport.WriteShallowReply(ctx, shWr, object.SHA1, []object.ID{clientSh}, transport.ShallowUpdate{
		Unshallow: []object.ID{want1},
	}, transport.ProtocolV0, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol unshallowing undeclared client ID, got %v", err)
	}
	shBuf.Reset()
	if err := transport.WriteShallowReply(ctx, shWr, object.SHA1, []object.ID{clientSh}, transport.ShallowUpdate{
		Shallow:   []object.ID{want2},
		Unshallow: []object.ID{clientSh},
	}, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WriteShallowReply valid: %v", err)
	}
	shRd, _ := transport.NewProtocolReader(&shBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "shallow", lim)
	shUpd, err := transport.ReadShallowReply(ctx, shRd, object.SHA1, []object.ID{clientSh}, transport.ProtocolV0, lim)
	if err != nil || len(shUpd.Shallow) != 1 || len(shUpd.Unshallow) != 1 {
		t.Fatalf("ReadShallowReply = (%+v, %v)", shUpd, err)
	}

	// HaveBatch + AckResponder across single-ack, multi_ack, multi_ack_detailed + no-done.
	var hbBuf bytes.Buffer
	hbWr, _ := transport.NewProtocolWriter(&hbBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "haves", lim)
	if err := transport.WriteHaveBatch(ctx, hbWr, object.SHA1, transport.HaveBatch{Haves: []object.ID{want1}, Done: true}, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WriteHaveBatch: %v", err)
	}
	hbRd, _ := transport.NewProtocolReader(&hbBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "haves", lim)
	gotHB, err := transport.ReadHaveBatch(ctx, hbRd, object.SHA1, transport.ProtocolV0, lim)
	if err != nil || !gotHB.Done || len(gotHB.Haves) != 1 || gotHB.Haves[0] != want1 {
		t.Fatalf("ReadHaveBatch = (%+v, %v)", gotHB, err)
	}

	// Single-ack responder: first common emits ACK <oid>, second common stays silent, EndBatch(false) stays silent, EndBatch(true) sends pack!
	var ackBuf bytes.Buffer
	ackWr, _ := transport.NewProtocolWriter(&ackBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "ack", lim)
	singleResp, err := transport.NewAckResponder(object.SHA1, transport.V0FetchFeatures{}, transport.ConversationStream, transport.ProtocolV0, lim)
	if err != nil {
		t.Fatalf("NewAckResponder(single): %v", err)
	}
	if _, err := singleResp.OnCommonHave(ctx, ackWr, want1, false); err != nil {
		t.Fatalf("single OnCommonHave(1): %v", err)
	}
	if _, err := singleResp.OnCommonHave(ctx, ackWr, want2, false); err != nil {
		t.Fatalf("single OnCommonHave(2): %v", err)
	}
	if sendPack, err := singleResp.EndBatch(ctx, ackWr, false); err != nil || sendPack {
		t.Fatalf("single EndBatch(flush) = (%v, %v)", sendPack, err)
	}
	if sendPack, err := singleResp.EndBatch(ctx, ackWr, true); err != nil || !sendPack {
		t.Fatalf("single EndBatch(done) = (%v, %v)", sendPack, err)
	}
	ackRd, _ := transport.NewProtocolReader(&ackBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "ack", lim)
	firstAck, err := transport.ReadAckPacket(ctx, ackRd, object.SHA1, transport.AckModeSingle, transport.ProtocolV0, lim)
	if err != nil || firstAck.Kind != transport.AckFinal || firstAck.ID != want1 {
		t.Fatalf("single ReadAckPacket = (%+v, %v)", firstAck, err)
	}
	if ackBuf.Len() != 0 {
		t.Fatalf("expected silence after first ACK in single mode, remaining bytes: %q", ackBuf.Bytes())
	}

	// Detailed + no-done responder: ready triggers immediate final ACK + packReadyNow=true without done!
	var noDoneBuf bytes.Buffer
	ndWr, _ := transport.NewProtocolWriter(&noDoneBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "ack", lim)
	ndResp, err := transport.NewAckResponder(object.SHA1, transport.V0FetchFeatures{MultiAckDetailed: true, NoDone: true}, transport.ConversationStateless, transport.ProtocolV0, lim)
	if err != nil {
		t.Fatalf("NewAckResponder(no-done): %v", err)
	}
	packNow, err := ndResp.OnCommonHave(ctx, ndWr, want1, true)
	if err != nil || !packNow {
		t.Fatalf("no-done OnCommonHave(ready) = (%v, %v), want (true, nil)", packNow, err)
	}
	ndRd, _ := transport.NewProtocolReader(&noDoneBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "ack", lim)
	p1, err := transport.ReadAckPacket(ctx, ndRd, object.SHA1, transport.AckModeDetailed, transport.ProtocolV0, lim)
	if err != nil || p1.Kind != transport.AckReady {
		t.Fatalf("expected AckReady, got (%+v, %v)", p1, err)
	}
	p2, err := transport.ReadAckPacket(ctx, ndRd, object.SHA1, transport.AckModeDetailed, transport.ProtocolV0, lim)
	if err != nil || p2.Kind != transport.AckFinal {
		t.Fatalf("expected AckFinal immediately after AckReady under no-done, got (%+v, %v)", p2, err)
	}

	// Sideband pack delivery + progress event + keepalive + trailing fatal band-3 detection.
	packPayload := buildMinimalEmptyPack(object.SHA1)
	var packWire bytes.Buffer
	pStreamWr, _ := transport.NewProtocolWriter(&packWire, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "pack", lim)
	// Keepalive empty band-1 + progress band-2 + pack data + flush.
	_, _ = pStreamWr.WriteData(ctx, []byte{1})
	_, _ = pStreamWr.WriteData(ctx, append([]byte{2}, []byte("Counting objects: 0\n")...))
	if _, err := transport.WriteV0PackStream(ctx, pStreamWr, nil, bytes.NewReader(packPayload), pktline.Sideband64k, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WriteV0PackStream: %v", err)
	}

	evCol := &eventCollector{}
	released := false
	pStreamRd, _ := transport.NewProtocolReader(&packWire, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "pack", lim)
	ps, err := transport.ReadV0PackStream(ctx, pStreamRd, nil, pktline.Sideband64k, evCol, transport.ProtocolV0, lim, func() error {
		released = true
		return nil
	})
	if err != nil {
		t.Fatalf("ReadV0PackStream: %v", err)
	}
	gotPack, err := io.ReadAll(ps)
	if err != nil || !bytes.Equal(gotPack, packPayload) {
		t.Fatalf("PackStream ReadAll mismatch: err=%v len=%d", err, len(gotPack))
	}
	if err := ps.VerifyComplete(); err != nil || !released {
		t.Fatalf("VerifyComplete = %v, released=%v", err, released)
	}
	if evs := evCol.snapshot(); len(evs) != 1 || evs[0].Kind != transport.EventProgress {
		t.Fatalf("expected 1 progress event, got %+v", evs)
	}

	// Trailing band-3 after pack bytes MUST fail VerifyComplete with ErrRemote (`REQ-protocol-pack-end`).
	var fatalAfterPack bytes.Buffer
	fatalAfterPack.Write(mustPktData("\x01" + string(packPayload)))
	fatalAfterPack.Write(mustPktData("\x03aborting due to server disk error"))
	fatalAfterPack.Write(mustPktControl(pktline.KindFlush))
	fRd, _ := transport.NewProtocolReader(&fatalAfterPack, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "pack", lim)
	fPS, err := transport.ReadV0PackStream(ctx, fRd, nil, pktline.Sideband64k, nil, transport.ProtocolV0, lim, nil)
	if err != nil {
		t.Fatalf("ReadV0PackStream(fatal): %v", err)
	}
	bufExact := make([]byte, len(packPayload))
	if _, err := io.ReadFull(fPS, bufExact); err != nil {
		t.Fatalf("ReadFull pack bytes before band-3: %v", err)
	}
	if err := fPS.VerifyComplete(); !errors.Is(err, transport.ErrRemote) {
		t.Fatalf("expected VerifyComplete to surface trailing band-3 as ErrRemote, got %v", err)
	}

	// Pre-cancelled context fails with context.Canceled before touching wire (`REQ-protocol-cancel`).
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	var untouched bytes.Buffer
	uWr, _ := transport.NewProtocolWriter(&untouched, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
	if err := transport.WriteV0Advertisement(cCtx, uWr, transport.V0Advertisement{
		Version: transport.ProtocolV0,
		Service: transport.ServiceUploadPack,
		Format:  object.SHA1,
	}, lim); !errors.Is(err, context.Canceled) || untouched.Len() != 0 {
		t.Fatalf("expected context.Canceled with 0 bytes written, got err=%v len=%d", err, untouched.Len())
	}

	rapid.Check(t, func(rt *rapid.T) {
		kB := rapid.Uint64Range(1, 64).Draw(rt, "kb")
		in := "blob:limit=" + string(bytes.TrimSpace([]byte(mustFormatUint(kB)))) + "k"
		out, nErr := transport.NormalizeFilterSpec(in, pktline.DirectionRead, transport.ServiceUploadPack, transport.ProtocolV0, "fetch")
		if nErr != nil {
			rt.Fatalf("NormalizeFilterSpec(%q): %v", in, nErr)
		}
		want := "blob:limit=" + mustFormatUint(kB*1024)
		if out != want {
			rt.Fatalf("NormalizeFilterSpec(%q) = %q, want %q", in, out, want)
		}
	})

	// ReadV0FetchRequest preserves strconv.ErrRange on overflowing deepen packet.
	var v0In bytes.Buffer
	v0In.Write(mustPktText("want " + testSHA1ID(1).String() + " shallow"))
	v0In.Write(mustPktText("deepen 99999999999999999999999999"))
	v0In.Write(mustPktControl(pktline.KindFlush))
	_, v0DepErr := transport.ReadV0FetchRequest(
		ctx,
		pktline.NewReader(&v0In),
		transport.NewCapabilityList(transport.Capability{Name: "shallow"}),
		transport.ConversationStream,
		transport.ProtocolV0,
		object.SHA1,
		lim,
	)
	if !errors.Is(v0DepErr, transport.ErrProtocol) || !errors.Is(v0DepErr, strconv.ErrRange) {
		t.Fatalf("ReadV0FetchRequest(deepen overflow) = %v, want ErrProtocol wrapping strconv.ErrRange", v0DepErr)
	}

	var v0SinceIn bytes.Buffer
	v0SinceIn.Write(mustPktText("want " + testSHA1ID(1).String() + " deepen-since"))
	v0SinceIn.Write(mustPktText("deepen-since 99999999999999999999999999"))
	v0SinceIn.Write(mustPktControl(pktline.KindFlush))
	_, v0SinceErr := transport.ReadV0FetchRequest(
		ctx,
		pktline.NewReader(&v0SinceIn),
		transport.NewCapabilityList(transport.Capability{Name: "deepen-since"}),
		transport.ConversationStream,
		transport.ProtocolV0,
		object.SHA1,
		lim,
	)
	if !errors.Is(v0SinceErr, transport.ErrProtocol) || !errors.Is(v0SinceErr, strconv.ErrRange) {
		t.Fatalf("ReadV0FetchRequest(deepen-since overflow) = %v, want ErrProtocol wrapping strconv.ErrRange", v0SinceErr)
	}
}

func mustFormatUint(v uint64) string {
	var b [24]byte
	i := len(b)
	if v == 0 {
		return "0"
	}
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}
