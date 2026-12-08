package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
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

func TestV2AdvertisementPromisorLsRefsObjectInfoAndBundleURI(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-v2-advertisement",
		"REQ-protocol-v2-request",
		"REQ-protocol-v2-dispatch",
		"REQ-protocol-v2-stateless",
		"REQ-protocol-v2-options",
		"REQ-protocol-v2-ls-args",
		"REQ-protocol-v2-ls-reply",
		"REQ-protocol-v2-ls-prefix",
		"REQ-protocol-v2-info-args",
		"REQ-protocol-v2-info-legacy",
		"REQ-protocol-v2-info-reply",
		"REQ-protocol-v2-info-parse",
		"REQ-protocol-v2-bundle-args",
		"REQ-protocol-v2-bundle-reply",
		"REQ-protocol-v2-bundle-unknown",
		"REQ-protocol-v2-promisor-advertise",
		"REQ-protocol-v2-promisor-reply",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()

	// 1. Promisor remote percent-encoding, unknown-field skipping, and unadvertised notice (`REQ-protocol-v2-promisor-*`).
	promVal, err := transport.FormatPromisorRemoteCapability([]transport.PromisorRemoteInfo{
		{
			Name:               "origin;1",
			URL:                "https://cdn.example.com/a,b%25",
			PartialCloneFilter: "blob:none",
			Token:              "tok=1;2",
		},
	})
	if err != nil {
		t.Fatalf("FormatPromisorRemoteCapability: %v", err)
	}
	parsedProms, err := transport.ParsePromisorRemoteCapability(promVal + ";name=second,url=https://two.example.com/r,extraField=ignored,baretoken;name=,url=https://discarded.example.com")
	if err != nil || len(parsedProms) != 2 {
		t.Fatalf("ParsePromisorRemoteCapability = (%+v, %v)", parsedProms, err)
	}
	if parsedProms[0].Name != "origin;1" || parsedProms[0].URL != "https://cdn.example.com/a,b%25" || parsedProms[0].Token != "tok=1;2" {
		t.Fatalf("promisor[0] round-trip mismatch: %+v", parsedProms[0])
	}

	if replyVal, hasPkt, err := transport.FormatPromisorRemoteReply(nil); err != nil || hasPkt || replyVal != "" {
		t.Fatalf("empty promisor reply must emit no packet, got (%q, %v, %v)", replyVal, hasPkt, err)
	}
	replyVal, hasPkt, err := transport.FormatPromisorRemoteReply([]string{"origin;1", "unadvertised-cdn"})
	if err != nil || !hasPkt {
		t.Fatalf("FormatPromisorRemoteReply: (%q, %v, %v)", replyVal, hasPkt, err)
	}
	evCol := &eventCollector{}
	acceptedNames, err := transport.ParsePromisorRemoteReply(replyVal, parsedProms, evCol)
	if err != nil || !slices.Equal(acceptedNames, []string{"origin;1", "unadvertised-cdn"}) {
		t.Fatalf("ParsePromisorRemoteReply = (%v, %v)", acceptedNames, err)
	}
	if evs := evCol.snapshot(); len(evs) != 1 || evs[0].Kind != transport.EventNotice {
		t.Fatalf("expected notice event for unadvertised promisor remote, got %+v", evs)
	}

	// 2. V2 Advertisement + Command Request with repeated server-option & promisor-remote.
	advCaps := transport.NewCapabilityList(
		transport.Capability{Name: "agent", Value: "git/server", HasValue: true},
		transport.Capability{Name: "ls-refs", Value: "unborn", HasValue: true},
		transport.Capability{Name: "fetch", Value: "shallow filter ref-in-want sideband-all packfile-uris wait-for-done", HasValue: true},
		transport.Capability{Name: "server-option"},
		transport.Capability{Name: "object-info"}, // legacy bare form -> offers size!
		transport.Capability{Name: "bundle-uri", Value: "future-hint", HasValue: true},
		transport.Capability{Name: "promisor-remote", Value: promVal, HasValue: true},
	)

	var advBuf bytes.Buffer
	aWr, _ := transport.NewProtocolWriter(&advBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
	if err := transport.WriteV2Advertisement(ctx, aWr, transport.V2Advertisement{
		Service:      transport.ServiceUploadPack,
		Format:       object.SHA256,
		Capabilities: advCaps,
	}, lim); err != nil {
		t.Fatalf("WriteV2Advertisement: %v", err)
	}
	aRd, _ := transport.NewProtocolReader(&advBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
	gotAdv, err := transport.ReadV2Advertisement(ctx, aRd, transport.ServiceUploadPack, object.SHA256, lim)
	if err != nil || gotAdv.Format != object.SHA256 {
		t.Fatalf("ReadV2Advertisement = (%+v, %v)", gotAdv, err)
	}

	lsArgsWire, err := transport.EncodeV2LsRefsArgs(transport.V2LsRefsArgs{
		Symrefs:     true,
		Peel:        true,
		Unborn:      true,
		RefPrefixes: []string{"refs/heads/", "HEAD"},
	}, gotAdv.Capabilities)
	if err != nil {
		t.Fatalf("EncodeV2LsRefsArgs: %v", err)
	}

	var cmdBuf bytes.Buffer
	cWr, _ := transport.NewProtocolWriter(&cmdBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", lim)
	if err := transport.WriteV2CommandRequest(ctx, cWr, transport.V2CommandRequest{
		Command:               "ls-refs",
		Format:                object.SHA256,
		ServerOptions:         []string{"opt-one", "opt-two"},
		AcceptedPromisorNames: []string{"origin;1"},
		Args:                  lsArgsWire,
	}, gotAdv.Capabilities, lim); err != nil {
		t.Fatalf("WriteV2CommandRequest: %v", err)
	}
	// Append a lone flush to verify EOF command-loop termination.
	if err := transport.WriteV2CommandRequest(ctx, cWr, transport.V2CommandRequest{EOF: true}, gotAdv.Capabilities, lim); err != nil {
		t.Fatalf("WriteV2CommandRequest(EOF): %v", err)
	}

	cRd, _ := transport.NewProtocolReader(&cmdBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", lim)
	gotCmd, err := transport.ReadV2CommandRequest(ctx, cRd, gotAdv.Capabilities, object.SHA256, parsedProms, nil, lim)
	if err != nil {
		t.Fatalf("ReadV2CommandRequest: %v", err)
	}
	if !slices.Equal(gotCmd.ServerOptions, []string{"opt-one", "opt-two"}) || !slices.Equal(gotCmd.AcceptedPromisorNames, []string{"origin;1"}) {
		t.Fatalf("command options/promisor mismatch: %+v", gotCmd)
	}
	if gotCmd.Capabilities.Has("server-option") || gotCmd.Capabilities.Has("promisor-remote") {
		t.Fatalf("expected server-option and promisor-remote excluded from V2CommandRequest.Capabilities, got %+v", gotCmd.Capabilities)
	}
	// Re-serializing gotCmd round-trips identically without duplicating server-option or promisor-remote packets!
	var rtCmdBuf bytes.Buffer
	rtWr, _ := transport.NewProtocolWriter(&rtCmdBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", lim)
	if err := transport.WriteV2CommandRequest(ctx, rtWr, gotCmd, gotAdv.Capabilities, lim); err != nil {
		t.Fatalf("round-trip WriteV2CommandRequest: %v", err)
	}
	rtRd, _ := transport.NewProtocolReader(&rtCmdBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", lim)
	rtCmd, err := transport.ReadV2CommandRequest(ctx, rtRd, gotAdv.Capabilities, object.SHA256, parsedProms, nil, lim)
	if err != nil || !slices.Equal(rtCmd.ServerOptions, gotCmd.ServerOptions) || !slices.Equal(rtCmd.AcceptedPromisorNames, gotCmd.AcceptedPromisorNames) {
		t.Fatalf("round-trip ReadV2CommandRequest = (%+v, %v)", rtCmd, err)
	}
	// Passing server-option or promisor-remote inside Capabilities is rejected on write.
	var dupCapBuf bytes.Buffer
	dcWr, _ := transport.NewProtocolWriter(&dupCapBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", lim)
	if err := transport.WriteV2CommandRequest(ctx, dcWr, transport.V2CommandRequest{
		Command:      "ls-refs",
		Format:       object.SHA256,
		Capabilities: transport.NewCapabilityList(transport.Capability{Name: "server-option", Value: "x", HasValue: true}),
	}, gotAdv.Capabilities, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol when server-option is placed in V2CommandRequest.Capabilities, got %v", err)
	}
	// Unadvertised promisor-remote capability is rejected BEFORE emitting any EventNotice (`REQ-protocol-v2-command`).
	noPromAdv := transport.NewCapabilityList(
		transport.Capability{Name: "object-format", Value: "sha256", HasValue: true},
		transport.Capability{Name: "ls-refs"},
	)
	var unadvPromWire bytes.Buffer
	unadvPromWire.Write(mustPktText("command=ls-refs"))
	unadvPromWire.Write(mustPktText("promisor-remote=origin"))
	unadvPromWire.Write(mustPktControl(pktline.KindFlush))
	upRd, _ := transport.NewProtocolReader(&unadvPromWire, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", lim)
	upEvents := &eventCollector{}
	if _, err := transport.ReadV2CommandRequest(ctx, upRd, noPromAdv, object.SHA256, nil, upEvents, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for unadvertised promisor-remote, got %v", err)
	}
	if len(upEvents.snapshot()) != 0 {
		t.Fatalf("expected zero events when promisor-remote capability itself was unadvertised, got %+v", upEvents.snapshot())
	}
	decodedLsArgs, err := transport.DecodeV2LsRefsArgs(gotCmd.Args, gotAdv.Capabilities)
	if err != nil || !decodedLsArgs.Unborn || !decodedLsArgs.Peel || !decodedLsArgs.Symrefs {
		t.Fatalf("DecodeV2LsRefsArgs = (%+v, %v)", decodedLsArgs, err)
	}
	gotEOF, err := transport.ReadV2CommandRequest(ctx, cRd, gotAdv.Capabilities, object.SHA256, nil, nil, lim)
	if err != nil || !gotEOF.EOF {
		t.Fatalf("expected EOF command request, got (%+v, %v)", gotEOF, err)
	}

	// 3. ls-refs reply: unborn HEAD + peeled tag + extra reference outside prefix accepted.
	mainID := testSHA256ID(1)
	tagID := testSHA256ID(2)
	var lsReplyBuf bytes.Buffer
	lsWr, _ := transport.NewProtocolWriter(&lsReplyBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls-refs", lim)
	if err := transport.WriteV2LsRefsReply(ctx, lsWr, object.SHA256, true, []transport.V2LsRefRecord{
		{
			Name:         reference.MustNewName("HEAD"),
			Unborn:       true,
			SymrefTarget: reference.MustNewName("refs/heads/main"),
			HasSymref:    true,
		},
		{
			Name:      reference.MustNewName("refs/tags/v1.0.0"),
			ID:        tagID,
			PeeledID:  mainID,
			HasPeeled: true,
		},
		{
			Name: reference.MustNewName("refs/other/unfiltered"),
			ID:   mainID,
		},
	}, lim); err != nil {
		t.Fatalf("WriteV2LsRefsReply: %v", err)
	}
	lsRd, _ := transport.NewProtocolReader(&lsReplyBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls-refs", lim)
	gotLsRecs, err := transport.ReadV2LsRefsReply(ctx, lsRd, object.SHA256, true, lim)
	if err != nil || len(gotLsRecs) != 3 || !gotLsRecs[0].Unborn || !gotLsRecs[1].HasPeeled {
		t.Fatalf("ReadV2LsRefsReply = (%+v, %v)", gotLsRecs, err)
	}

	// 4. object-info legacy bare capability (`size` offered, `type` refused) + full `size type` reply with unavailable `oid `.
	offersCmd, offersSz, offersTyp := transport.AdvertisedObjectInfoAttributes(gotAdv.Capabilities)
	if !offersCmd || !offersSz || offersTyp {
		t.Fatalf("legacy object-info attributes = (%v, %v, %v), want (true, true, false)", offersCmd, offersSz, offersTyp)
	}
	if _, err := transport.EncodeV2ObjectInfoArgs(object.SHA256, transport.V2ObjectInfoArgs{
		WantType: true,
		IDs:      []object.ID{mainID},
	}, gotAdv.Capabilities); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol requesting unadvertised object-info type attribute, got %v", err)
	}

	fullInfoAdv := transport.NewCapabilityList(
		transport.Capability{Name: "object-format", Value: "sha256", HasValue: true},
		transport.Capability{Name: "object-info", Value: "size type unknownattr", HasValue: true},
	)
	infoArgs := transport.V2ObjectInfoArgs{
		WantSize: true,
		WantType: true,
		IDs:      []object.ID{mainID, tagID},
	}
	rawInfoArgs, err := transport.EncodeV2ObjectInfoArgs(object.SHA256, infoArgs, fullInfoAdv)
	if err != nil {
		t.Fatalf("EncodeV2ObjectInfoArgs: %v", err)
	}
	decInfoArgs, err := transport.DecodeV2ObjectInfoArgs(rawInfoArgs, object.SHA256, fullInfoAdv)
	if err != nil || !decInfoArgs.WantSize || !decInfoArgs.WantType || len(decInfoArgs.IDs) != 2 {
		t.Fatalf("DecodeV2ObjectInfoArgs = (%+v, %v)", decInfoArgs, err)
	}

	var infoReplyBuf bytes.Buffer
	iWr, _ := transport.NewProtocolWriter(&infoReplyBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "object-info", lim)
	if err := transport.WriteV2ObjectInfoReply(ctx, iWr, object.SHA256, decInfoArgs, []transport.ObjectInfoEntry{
		{ID: mainID, Available: true, Size: 512, Kind: object.KindCommit},
		{ID: tagID, Available: false},
	}, lim); err != nil {
		t.Fatalf("WriteV2ObjectInfoReply: %v", err)
	}
	iRd, _ := transport.NewProtocolReader(&infoReplyBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "object-info", lim)
	gotInfo, err := transport.ReadV2ObjectInfoReply(ctx, iRd, object.SHA256, decInfoArgs, lim)
	if err != nil || len(gotInfo) != 2 || !gotInfo[0].Available || gotInfo[0].Size != 512 || gotInfo[0].Kind != object.KindCommit || gotInfo[1].Available {
		t.Fatalf("ReadV2ObjectInfoReply = (%+v, %v)", gotInfo, err)
	}

	// Duplicate requested OIDs `[mainID, mainID]` succeed on two lines and fail on truncated one-line reply (`REQ-protocol-v2-info-reply`, `REQ-protocol-v2-info-parse`).
	dupArgs := transport.V2ObjectInfoArgs{
		WantSize: true,
		IDs:      []object.ID{mainID, mainID},
	}
	var dupReplyBuf bytes.Buffer
	dWr, _ := transport.NewProtocolWriter(&dupReplyBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "object-info", lim)
	if err := transport.WriteV2ObjectInfoReply(ctx, dWr, object.SHA256, dupArgs, []transport.ObjectInfoEntry{
		{ID: mainID, Available: true, Size: 512},
		{ID: mainID, Available: true, Size: 512},
	}, lim); err != nil {
		t.Fatalf("WriteV2ObjectInfoReply(duplicate OIDs): %v", err)
	}
	dRd, _ := transport.NewProtocolReader(&dupReplyBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "object-info", lim)
	gotDupInfo, err := transport.ReadV2ObjectInfoReply(ctx, dRd, object.SHA256, dupArgs, lim)
	if err != nil || len(gotDupInfo) != 2 || gotDupInfo[0].Size != 512 || gotDupInfo[1].Size != 512 {
		t.Fatalf("ReadV2ObjectInfoReply(duplicate OIDs) = (%+v, %v)", gotDupInfo, err)
	}
	var truncDupBuf bytes.Buffer
	truncDupBuf.Write(mustPktText("size"))
	truncDupBuf.Write(mustPktText(mainID.String() + " 512"))
	truncDupBuf.Write(mustPktControl(pktline.KindFlush))
	tdRd, _ := transport.NewProtocolReader(&truncDupBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "object-info", lim)
	if _, err := transport.ReadV2ObjectInfoReply(ctx, tdRd, object.SHA256, dupArgs, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol when duplicate-OID reply omits second line, got %v", err)
	}

	// REQ-protocol-input-first: FormatMismatchError precedes Unborn+HasPeeled ProtocolError in WriteV2LsRefsReply and precedes ctx.Err() in ReadV2ObjectInfoReply!
	var fme *object.FormatMismatchError
	sha1ID := testSHA1ID(77)
	var lsPreBuf bytes.Buffer
	lsPreWr, _ := transport.NewProtocolWriter(&lsPreBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls-refs", lim)
	err = transport.WriteV2LsRefsReply(ctx, lsPreWr, object.SHA256, true, []transport.V2LsRefRecord{
		{Name: reference.MustNewName("HEAD"), Unborn: true, HasPeeled: true, PeeledID: sha1ID},
	}, lim)
	if !errors.As(err, &fme) || lsPreBuf.Len() != 0 {
		t.Fatalf("expected FormatMismatchError ahead of Unborn+HasPeeled ProtocolError, got %v", err)
	}
	cCtxPre, cancelPre := context.WithCancel(ctx)
	cancelPre()
	preInfoRd, _ := transport.NewProtocolReader(bytes.NewReader(nil), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "object-info", lim)
	if _, err := transport.ReadV2ObjectInfoReply(cCtxPre, preInfoRd, object.SHA256, transport.V2ObjectInfoArgs{WantSize: true, IDs: []object.ID{sha1ID}}, lim); !errors.As(err, &fme) {
		t.Fatalf("expected ReadV2ObjectInfoReply wrong-format IDs to return FormatMismatchError before ctx.Err(), got %v", err)
	}

	// Wrong attribute echo order (`type` before `size`) MUST fail with ErrProtocol (`REQ-protocol-v2-info-parse`).
	var badOrderBuf bytes.Buffer
	badOrderBuf.Write(mustPktText("type"))
	badOrderBuf.Write(mustPktText("size"))
	badOrderBuf.Write(mustPktText(mainID.String() + " commit 512"))
	badOrderBuf.Write(mustPktControl(pktline.KindFlush))
	boRd, _ := transport.NewProtocolReader(&badOrderBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "object-info", lim)
	if _, err := transport.ReadV2ObjectInfoReply(ctx, boRd, object.SHA256, decInfoArgs, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol when echoed object-info attributes are type before size, got %v", err)
	}

	// 5. bundle-uri request & version-1 vs version-2 reply (`REQ-protocol-v2-bundle-*`).
	if _, err := transport.EncodeV2BundleURIArgs(nil, gotAdv.Capabilities); err != nil {
		t.Fatalf("EncodeV2BundleURIArgs(empty): %v", err)
	}
	if _, err := transport.EncodeV2BundleURIArgs([]string{"unexpected"}, gotAdv.Capabilities); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol on non-empty bundle-uri args, got %v", err)
	}

	var bBuf bytes.Buffer
	bWr, _ := transport.NewProtocolWriter(&bBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "bundle-uri", lim)
	if err := transport.WriteV2BundleURIReply(ctx, bWr, []transport.KeyValue{
		{Key: "bundle.version", Value: "1"},
		{Key: "bundle.mode", Value: "any"},
		{Key: "bundle.heuristic", Value: "creationToken"},
		{Key: "bundle.base.uri", Value: "https://cdn.example.com/base.bundle"},
		{Key: "bundle.base.creationToken", Value: "42"},
		{Key: "bundle.unknownFutureKey", Value: "ignored-location"},
	}, lim); err != nil {
		t.Fatalf("WriteV2BundleURIReply: %v", err)
	}
	bRd, _ := transport.NewProtocolReader(&bBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "bundle-uri", lim)
	gotBundle, err := transport.ReadV2BundleURIReply(ctx, bRd, lim)
	if err != nil || !gotBundle.SupportedV1 || len(gotBundle.Bundles) != 1 || gotBundle.Bundles[0].CreationToken != 42 || len(gotBundle.UnknownKeys) != 1 {
		t.Fatalf("ReadV2BundleURIReply(v1) = (%+v, %v)", gotBundle, err)
	}

	// bundle.version=2 -> SupportedV1 == false, Bundles empty, Pairs retained (`REQ-protocol-v2-bundle-unknown`).
	bBuf.Reset()
	_ = transport.WriteV2BundleURIReply(ctx, bWr, []transport.KeyValue{
		{Key: "bundle.version", Value: "2"},
		{Key: "bundle.base.uri", Value: "https://cdn.example.com/v2.bundle"},
	}, lim)
	bRd2, _ := transport.NewProtocolReader(&bBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "bundle-uri", lim)
	gotBundleV2, err := transport.ReadV2BundleURIReply(ctx, bRd2, lim)
	if err != nil || gotBundleV2.SupportedV1 || len(gotBundleV2.Bundles) != 0 || len(gotBundleV2.Pairs) != 2 {
		t.Fatalf("ReadV2BundleURIReply(v2) = (%+v, %v)", gotBundleV2, err)
	}
}

func TestV2FetchGrammarSectionsSwappedOrderSidebandAllAndDeliberateDifferences(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-v2-fetch-args",
		"REQ-protocol-v2-fetch-extensions",
		"REQ-protocol-v2-fetch-sections",
		"REQ-protocol-v2-fetch-section-read",
		"REQ-protocol-v2-acks",
		"REQ-protocol-v2-ready-pack",
		"REQ-protocol-v2-no-haves-read",
		"REQ-protocol-v2-no-haves-write",
		"REQ-protocol-v2-no-haves-serve",
		"REQ-protocol-v2-done",
		"REQ-protocol-v2-wait",
		"REQ-protocol-v2-wait-write",
		"REQ-protocol-v2-empty-write",
		"REQ-protocol-v2-empty-serve",
		"REQ-protocol-v2-shallow",
		"REQ-protocol-v2-wanted",
		"REQ-protocol-v2-uris",
		"REQ-protocol-v2-pack",
		"REQ-protocol-v2-sideband-all",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()
	adv := transport.NewCapabilityList(
		transport.Capability{Name: "fetch", Value: "shallow filter ref-in-want sideband-all packfile-uris wait-for-done", HasValue: true},
	)

	wantID := testSHA1ID(1)
	haveID := testSHA1ID(2)
	shID := testSHA1ID(3)
	uriChecksum := testSHA1ID(4)
	emptyPack := buildMinimalEmptyPack(object.SHA1)

	// 1. Client write invariants:
	// - wants with no haves and Done=false -> ErrProtocol (`REQ-protocol-v2-no-haves-write`).
	if _, err := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
		Wants: []object.ID{wantID},
		Done:  false,
	}, adv); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol writing v2 fetch with no haves and Done=false, got %v", err)
	}
	// - wait-for-done with no haves and Done=false -> ErrProtocol (`REQ-protocol-v2-wait-write`).
	if _, err := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
		Wants:       []object.ID{wantID},
		WaitForDone: true,
		Done:        false,
	}, adv); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol writing wait-for-done with no haves, got %v", err)
	}
	// - neither wants nor wait-for-done -> ErrProtocol (`REQ-protocol-v2-empty-write`).
	if _, err := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
		Haves: []object.ID{haveID},
		Done:  true,
	}, adv); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol writing empty fetch request, got %v", err)
	}

	// 2. Server receiving neither wants nor wait-for-done emits `ERR empty fetch request` + ErrProtocol (`REQ-protocol-v2-empty-serve`).
	var errOut bytes.Buffer
	errWr, _ := transport.NewProtocolWriter(&errOut, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	if _, err := transport.DecodeV2FetchArgs(ctx, []string{"done"}, object.SHA1, adv, errWr); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol decoding empty fetch request on server, got %v", err)
	}
	errRd, _ := transport.NewProtocolReader(&errOut, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	if _, _, rErr := errRd.ReadText(ctx, true); !errors.Is(rErr, pktline.ErrRemote) {
		t.Fatalf("expected ERR empty fetch request packet on wire, got %v", rErr)
	}

	// 3. Server wait-for-done without done & empty common set -> acknowledgments NAK + flush (`REQ-protocol-v2-wait`).
	waitArgs := transport.V2FetchArgs{
		Wants:       []object.ID{wantID},
		WaitForDone: true,
		Done:        false,
	}
	var waitRespBuf bytes.Buffer
	wWr, _ := transport.NewProtocolWriter(&waitRespBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	if err := transport.WriteV2FetchResponse(ctx, wWr, object.SHA1, waitArgs, transport.V2FetchResponse{
		HasAcknowledgments: true,
		Acknowledgments:    transport.V2Acknowledgments{NAK: true},
	}, nil, lim); err != nil {
		t.Fatalf("WriteV2FetchResponse(wait-for-done NAK): %v", err)
	}
	wRd, _ := transport.NewProtocolReader(&waitRespBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	gotWaitResp, err := transport.ReadV2FetchResponse(ctx, wRd, object.SHA1, waitArgs, nil, lim, nil)
	if err != nil || !gotWaitResp.HasAcknowledgments || !gotWaitResp.Acknowledgments.NAK || gotWaitResp.HasPackfile() {
		t.Fatalf("ReadV2FetchResponse(wait-for-done) = (%+v, %v)", gotWaitResp, err)
	}

	// 4. Full canonical write with `sideband-all`, `shallow-info`, `wanted-refs`, `packfile-uris`, `packfile`, and `filter`.
	fullArgs := transport.V2FetchArgs{
		WantRefs:             []reference.Name{reference.MustNewName("refs/heads/main")},
		Haves:                []object.ID{haveID},
		Shallow:              []object.ID{shID},
		Depth:                transport.DepthSpec{Deepen: 1},
		FilterSpec:           "blob:none",
		SidebandAll:          true,
		PackfileURIProtocols: []string{"https"},
	}
	encodedFullArgs, err := transport.EncodeV2FetchArgs(object.SHA1, fullArgs, adv)
	if err != nil {
		t.Fatalf("EncodeV2FetchArgs(full): %v", err)
	}
	if _, err := transport.DecodeV2FetchArgs(ctx, encodedFullArgs, object.SHA1, adv, nil); err != nil {
		t.Fatalf("DecodeV2FetchArgs(full): %v", err)
	}
	var fullBuf bytes.Buffer
	fWr, _ := transport.NewProtocolWriter(&fullBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	if err := transport.WriteV2FetchResponse(ctx, fWr, object.SHA1, fullArgs, transport.V2FetchResponse{
		HasAcknowledgments: true,
		Acknowledgments:    transport.V2Acknowledgments{ACKs: []object.ID{haveID}, Ready: true},
		HasShallowInfo:     true,
		ShallowInfo:        transport.ShallowUpdate{Shallow: []object.ID{wantID}, Unshallow: []object.ID{shID}},
		HasWantedRefs:      true,
		WantedRefs:         []transport.WantedRef{{Name: reference.MustNewName("refs/heads/main"), ID: wantID}},
		HasPackfileURIs:    true,
		PackfileURIs:       []transport.PackfileURI{{Checksum: uriChecksum, URI: "https://cdn.example.com/p.pack"}},
	}, bytes.NewReader(emptyPack), lim); err != nil {
		t.Fatalf("WriteV2FetchResponse(full sideband-all): %v", err)
	}
	// Inject a band-2 progress packet right before the final flush to verify sideband-all pack progress reports Phase=="pack"!
	rawBytes := fullBuf.Bytes()
	withoutFlush := rawBytes[:len(rawBytes)-4]
	fullBuf.Reset()
	fullBuf.Write(withoutFlush)
	fullBuf.Write(mustPktData("\x02Compressing: 100%\n"))
	fullBuf.Write(mustPktControl(pktline.KindFlush))

	sbEvents := &eventCollector{}
	fRd, _ := transport.NewProtocolReader(&fullBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	gotFull, err := transport.ReadV2FetchResponse(ctx, fRd, object.SHA1, fullArgs, sbEvents, lim, nil)
	if err != nil || !gotFull.HasPackfile() {
		t.Fatalf("ReadV2FetchResponse(full sideband-all): %v", err)
	}
	gotPackBytes, err := io.ReadAll(gotFull.Pack)
	if err != nil || !bytes.Equal(gotPackBytes, emptyPack) {
		t.Fatalf("ReadV2FetchResponse pack mismatch: err=%v", err)
	}
	if err := gotFull.Pack.VerifyComplete(); err != nil {
		t.Fatalf("Pack.VerifyComplete: %v", err)
	}
	evs := sbEvents.snapshot()
	if len(evs) != 1 || evs[0].Phase != "pack" {
		t.Fatalf("expected sideband-all pack progress event with Phase='pack', got %+v", evs)
	}

	// Setting both resp.Pack and packReader in WriteV2FetchResponse is rejected; setting resp.Pack with nil packReader works!
	rawPSForWrite, _ := transport.ReadV0PackStream(ctx, nil, bytes.NewReader(emptyPack), pktline.SidebandNone, nil, transport.ProtocolV0, lim, nil)
	var bothPackBuf bytes.Buffer
	bpWr, _ := transport.NewProtocolWriter(&bothPackBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	if err := transport.WriteV2FetchResponse(ctx, bpWr, object.SHA1, fullArgs, transport.V2FetchResponse{Pack: rawPSForWrite}, bytes.NewReader(emptyPack), lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol when both resp.Pack and packReader are set, got %v", err)
	}
	_ = rawPSForWrite.Close()

	// 5. Swapped section order (`wanted-refs` BEFORE `shallow-info`) + wants with no haves & no acknowledgments (`REQ-protocol-v2-fetch-section-read`, `REQ-protocol-v2-no-haves-read`).
	swappedArgs := transport.V2FetchArgs{
		WantRefs: []reference.Name{reference.MustNewName("refs/heads/main")},
		Depth:    transport.DepthSpec{Deepen: 1},
	}
	var swappedWire bytes.Buffer
	swappedWire.Write(mustPktText("wanted-refs"))
	swappedWire.Write(mustPktText(wantID.String() + " refs/heads/main"))
	swappedWire.Write(mustPktControl(pktline.KindDelim))
	swappedWire.Write(mustPktText("shallow-info"))
	swappedWire.Write(mustPktText("shallow " + wantID.String()))
	swappedWire.Write(mustPktControl(pktline.KindDelim))
	swappedWire.Write(mustPktText("packfile"))
	swappedWire.Write(mustPktData("\x01" + string(emptyPack)))
	swappedWire.Write(mustPktControl(pktline.KindFlush))

	sRd, _ := transport.NewProtocolReader(&swappedWire, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	gotSwapped, err := transport.ReadV2FetchResponse(ctx, sRd, object.SHA1, swappedArgs, nil, lim, nil)
	if err != nil || !gotSwapped.HasWantedRefs || !gotSwapped.HasShallowInfo || !gotSwapped.HasPackfile() {
		t.Fatalf("ReadV2FetchResponse(swapped wanted-refs/shallow-info) = (%+v, %v)", gotSwapped, err)
	}
	_, _ = io.ReadAll(gotSwapped.Pack)
	if err := gotSwapped.Pack.VerifyComplete(); err != nil {
		t.Fatalf("swapped Pack.VerifyComplete: %v", err)
	}

	// 6. Shallow server emitting `shallow-info` when client request has no `shallow` or `deepen*` arguments (`REQ-protocol-v2-shallow`).
	nonDeepenArgs := transport.V2FetchArgs{
		Wants: []object.ID{wantID},
		Done:  true,
	}
	var shSrvBuf bytes.Buffer
	shSrvWr, _ := transport.NewProtocolWriter(&shSrvBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	if err := transport.WriteV2FetchResponse(ctx, shSrvWr, object.SHA1, nonDeepenArgs, transport.V2FetchResponse{
		HasShallowInfo: true,
		ShallowInfo:    transport.ShallowUpdate{Shallow: []object.ID{wantID}},
	}, bytes.NewReader(emptyPack), lim); err != nil {
		t.Fatalf("WriteV2FetchResponse(shallow server without client deepen): %v", err)
	}
	shSrvRd, _ := transport.NewProtocolReader(&shSrvBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
	gotShSrv, err := transport.ReadV2FetchResponse(ctx, shSrvRd, object.SHA1, nonDeepenArgs, nil, lim, nil)
	if err != nil || !gotShSrv.HasShallowInfo || len(gotShSrv.ShallowInfo.Shallow) != 1 || gotShSrv.ShallowInfo.Shallow[0] != wantID {
		t.Fatalf("ReadV2FetchResponse(shallow server without client deepen) = (%+v, %v)", gotShSrv, err)
	}
	_, _ = io.ReadAll(gotShSrv.Pack)
	if err := gotShSrv.Pack.VerifyComplete(); err != nil {
		t.Fatalf("gotShSrv.Pack.VerifyComplete: %v", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		rName := rapid.StringMatching(`[A-Za-z0-9;,%=_-]{1,20}`).Draw(rt, "rName")
		rURL := "https://example.com/" + rapid.StringMatching(`[A-Za-z0-9;,%=_/-]{1,24}`).Draw(rt, "rPath")
		encoded, fErr := transport.FormatPromisorRemoteCapability([]transport.PromisorRemoteInfo{
			{Name: rName, URL: rURL},
		})
		if fErr != nil {
			rt.Fatalf("FormatPromisorRemoteCapability: %v", fErr)
		}
		decoded, pErr := transport.ParsePromisorRemoteCapability(encoded)
		if pErr != nil || len(decoded) != 1 || decoded[0].Name != rName || decoded[0].URL != rURL {
			rt.Fatalf("promisor round-trip (%q, %q) -> %q -> (%+v, %v)", rName, rURL, encoded, decoded, pErr)
		}
	})

	// 6. Dual-format advertisement membership (`REQ-protocol-format`) & preflight-before-cancellation (`REQ-protocol-input-first`).
	dualV2Caps := transport.NewCapabilityList(
		transport.Capability{Name: "ls-refs"},
		transport.Capability{Name: "object-format", Value: "sha1", HasValue: true},
		transport.Capability{Name: "object-format", Value: "sha256", HasValue: true},
	)
	var dualV2Buf bytes.Buffer
	dv2Wr, _ := transport.NewProtocolWriter(&dualV2Buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
	if err := transport.WriteV2Advertisement(ctx, dv2Wr, transport.V2Advertisement{
		Service:      transport.ServiceUploadPack,
		Format:       object.SHA1,
		Capabilities: dualV2Caps,
	}, lim); err != nil {
		t.Fatalf("WriteV2Advertisement(dual): %v", err)
	}
	dv2Rd, _ := transport.NewProtocolReader(&dualV2Buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
	gotDualV2, err := transport.ReadV2Advertisement(ctx, dv2Rd, transport.ServiceUploadPack, object.SHA256, lim)
	if err != nil || gotDualV2.Format != object.SHA1 {
		t.Fatalf("ReadV2Advertisement(dual with required SHA256) = (%+v, %v)", gotDualV2, err)
	}

	// Primary SHA256 + secondary SHA1: client requesting SHA1 auto-attaches object-format=sha1 (`REQ-protocol-v2-request`).
	sha256FirstCaps := transport.NewCapabilityList(
		transport.Capability{Name: "ls-refs"},
		transport.Capability{Name: "object-format", Value: "sha256", HasValue: true},
		transport.Capability{Name: "object-format", Value: "sha1", HasValue: true},
	)
	var reqOutBuf bytes.Buffer
	reqOutWr, _ := transport.NewProtocolWriter(&reqOutBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "command", lim)
	if err := transport.WriteV2CommandRequest(ctx, reqOutWr, transport.V2CommandRequest{
		Command: "ls-refs",
		Format:  object.SHA1,
	}, sha256FirstCaps, lim); err != nil {
		t.Fatalf("WriteV2CommandRequest(SHA1 against SHA256-first server): %v", err)
	}
	reqInRd, _ := transport.NewProtocolReader(&reqOutBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "command", lim)
	gotCmdReq, err := transport.ReadV2CommandRequest(ctx, reqInRd, sha256FirstCaps, object.FormatUnset, nil, nil, lim)
	if err != nil || gotCmdReq.Format != object.SHA1 {
		t.Fatalf("ReadV2CommandRequest(SHA1 against SHA256-first server) = (%+v, %v)", gotCmdReq, err)
	}

	var dualV0Caps transport.CapabilityList
	dualV0Caps.AddValue("object-format", "sha1")
	dualV0Caps.AddValue("object-format", "sha256")
	var dualV0Buf bytes.Buffer
	dv0Wr, _ := transport.NewProtocolWriter(&dualV0Buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
	if err := transport.WriteV0Advertisement(ctx, dv0Wr, transport.V0Advertisement{
		Service:      transport.ServiceUploadPack,
		Format:       object.SHA1,
		Capabilities: dualV0Caps,
		Refs:         []transport.AdvertisedRef{{ID: wantID, Name: reference.MustNewName("refs/heads/main")}},
	}, lim); err != nil {
		t.Fatalf("WriteV0Advertisement(dual): %v", err)
	}
	dv0Rd, _ := transport.NewProtocolReader(&dualV0Buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
	if _, err := transport.ReadV0Advertisement(ctx, dv0Rd, transport.ServiceUploadPack, transport.ProtocolV0, object.SHA256, lim); err != nil {
		t.Fatalf("ReadV0Advertisement(dual with required SHA256): %v", err)
	}

	cancelledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	smallLim := lim
	smallLim.MaxPhasePackets = 1
	plainWr := pktline.NewWriter(&bytes.Buffer{})
	if err := transport.WriteV2BundleURIReply(cancelledCtx, plainWr, []transport.KeyValue{{Key: "bundle.uri", Value: "https://example.com/a.bundle"}}, smallLim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("WriteV2BundleURIReply(MaxPhasePackets=1 on cancelledCtx) = %v, want ErrProtocol", err)
	}
	zeroPhaseLim := lim
	zeroPhaseLim.MaxPhasePackets = 0
	if err := transport.WriteServerVersionLine(cancelledCtx, plainWr, transport.ServiceUploadPack, transport.ProtocolV1, zeroPhaseLim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("WriteServerVersionLine(MaxPhasePackets=0 on cancelledCtx) = %v, want ErrProtocol", err)
	}
	if err := transport.WriteServerVersionLine(cancelledCtx, plainWr, transport.ServiceUploadPack, transport.ProtocolV0, transport.WireLimits{MaxPacketLength: -1}); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("WriteServerVersionLine(negative limit) = %v, want ErrProtocol", err)
	}
	if _, err := transport.DiscoverVersion(cancelledCtx, pktline.NewReader(bytes.NewReader(nil)), transport.ServiceUploadPack, transport.WireLimits{MaxPacketLength: -1}); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("DiscoverVersion(negative limit) = %v, want ErrProtocol", err)
	}
	if err := transport.WriteAckPacket(cancelledCtx, plainWr, object.SHA1, transport.AckModeSingle, transport.AckPacket{Kind: transport.AckNAK}, transport.ProtocolV0, zeroPhaseLim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("WriteAckPacket(MaxPhasePackets=0 on cancelledCtx) = %v, want ErrProtocol", err)
	}

	// DecodeV2FetchArgs preserves strconv.ErrRange on overflowing deepen argument.
	_, depErr := transport.DecodeV2FetchArgs(
		context.Background(),
		[]string{"deepen 99999999999999999999999999"},
		object.SHA1,
		transport.NewCapabilityList(transport.Capability{Name: "fetch", Value: "shallow", HasValue: true}),
		nil,
	)
	if !errors.Is(depErr, transport.ErrProtocol) || !errors.Is(depErr, strconv.ErrRange) {
		t.Fatalf("DecodeV2FetchArgs(deepen overflow) = %v, want ErrProtocol wrapping strconv.ErrRange", depErr)
	}

	_, sinceErr := transport.DecodeV2FetchArgs(
		context.Background(),
		[]string{"deepen-since 99999999999999999999999999"},
		object.SHA1,
		transport.NewCapabilityList(transport.Capability{Name: "fetch", Value: "shallow", HasValue: true}),
		nil,
	)
	if !errors.Is(sinceErr, transport.ErrProtocol) || !errors.Is(sinceErr, strconv.ErrRange) {
		t.Fatalf("DecodeV2FetchArgs(deepen-since overflow) = %v, want ErrProtocol wrapping strconv.ErrRange", sinceErr)
	}
}
