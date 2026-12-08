package transport_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/signature/sshsig"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestClientPushCASExpectationsCertificatesNegotiateAndReportV2(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-push-list",
		"REQ-transport-client-push-expect",
		"REQ-transport-client-push-command",
		"REQ-transport-client-push-cas",
		"REQ-transport-client-push-noop",
		"REQ-transport-client-push-features",
		"REQ-transport-client-push-report-feature",
		"REQ-transport-client-push-pack",
		"REQ-transport-client-push-negotiate",
		"REQ-transport-client-push-missing",
		"REQ-transport-client-push-certificate",
		"REQ-transport-client-push-certified-options",
		"REQ-transport-client-push-report",
		"REQ-transport-client-push-report-valid",
		"REQ-transport-client-push-rejected",
		"REQ-transport-client-push-uncertain",
		"REQ-transport-client-push-local",
	)

	ctx := context.Background()

	// Build shared history + client ahead commit.
	srvRepo := newServingTestRepo(object.SHA1)
	baseChain := buildLinearCommitChain(ctx, srvRepo.objs, 10, 1700000000, "base")
	srvRepo.refs.putDirect("refs/heads/main", baseChain[len(baseChain)-1])

	clientRepo := newServingTestRepo(object.SHA1)
	for _, cid := range baseChain {
		o, _ := srvRepo.objs.Object(ctx, cid)
		raw, _ := object.ReadAll(ctx, o)
		clientRepo.objs.putRaw(ctx, o.Kind(), raw)
		cm := o.(object.Commit)
		tr, _ := cm.Tree(ctx)
		trRaw, _ := object.ReadAll(ctx, tr)
		clientRepo.objs.putRaw(ctx, object.KindTree, trRaw)
		ents, _ := tr.Entries(ctx)
		for _, e := range ents {
			bo, _ := srvRepo.objs.Object(ctx, e.TargetID())
			bRaw, _ := object.ReadAll(ctx, bo)
			clientRepo.objs.putRaw(ctx, object.KindBlob, bRaw)
		}
	}
	clientNewBlob := clientRepo.objs.putBlob(ctx, "pushed-feature-payload")
	clientNewTree := clientRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "feature.txt", id: clientNewBlob})
	clientAhead := clientRepo.objs.putCommitFull(ctx, clientNewTree, []object.ID{baseChain[len(baseChain)-1]}, 1700010000, "client feature\n")

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srvRepo.objs
	upOpts.References = srvRepo.refs
	upOpts.Features.WaitForDone = true

	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = object.SHA1
	rpOpts.Objects = srvRepo.objs
	rpOpts.Persister = srvRepo.objs
	rpOpts.References = srvRepo.refs
	rpOpts.Updater = srvRepo.refs

	// 1. Strict pre-noop expectation check (`REQ-transport-client-push-expect`):
	pMismatch, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:      transport.DefaultCarrierBounds(),
		Wire:        transport.DefaultWireLimits(),
		Mode:        transport.ConversationStream,
		ReceivePack: rpOpts,
	})
	if err != nil {
		t.Fatalf("InMemoryDialer: %v", err)
	}
	misOpts := transport.DefaultPushOptions()
	misOpts.Format = object.SHA1
	misOpts.Objects = clientRepo.objs
	misOpts.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/main"),
			ExpectKind: transport.PushExpectAbsent,
			NewID:      baseChain[len(baseChain)-1],
		},
	}
	misRes, misErr := pMismatch.Push(ctx, misOpts)
	_ = pMismatch.Close()
	if !errors.Is(misErr, transport.ErrExpectationMismatch) {
		t.Fatalf("expected ErrExpectationMismatch before noop, got %v", misErr)
	}
	if len(misRes.SentCommands) != 0 {
		t.Fatalf("expected 0 sent commands on expectation mismatch, got %+v", misRes.SentCommands)
	}

	// 2. Empty effective push (`REQ-transport-client-push-noop`):
	pNoop, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:      transport.DefaultCarrierBounds(),
		Wire:        transport.DefaultWireLimits(),
		Mode:        transport.ConversationStream,
		ReceivePack: rpOpts,
	})
	noopOpts := transport.DefaultPushOptions()
	noopOpts.Format = object.SHA1
	noopOpts.Objects = clientRepo.objs
	noopOpts.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/main"),
			ExpectKind: transport.PushExpectID,
			ExpectedID: baseChain[len(baseChain)-1],
			NewID:      baseChain[len(baseChain)-1],
		},
		{
			Ref:        reference.MustNewName("refs/heads/absent"),
			ExpectKind: transport.PushExpectAbsent,
			Delete:     true,
		},
	}
	noopRes, noopErr := pNoop.Push(ctx, noopOpts)
	_ = pNoop.Close()
	if noopErr != nil {
		t.Fatalf("noop Push: %v", noopErr)
	}
	if len(noopRes.SentCommands) != 0 || noopRes.PackBytesSent != 0 || !noopRes.Commands[0].Unchanged || !noopRes.Commands[1].Unchanged {
		t.Fatalf("unexpected noop PushResult: %+v", noopRes)
	}

	// 3. Push with v2 `wait-for-done` common-object negotiation (`Negotiate: true`), `Atomic: true`,
	// `PushOptions`, and SSHSIG push certificate (`SigningTime` + `Pushee` preserving `.git` and redacting query/userinfo)!
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	sshPub, err := sshsig.PublicKeyFromCrypto(pub)
	if err != nil {
		t.Fatalf("PublicKeyFromCrypto: %v", err)
	}
	now := time.Unix(1700020000, 0).In(time.FixedZone("EET", 2*3600))
	rpSigned := rpOpts
	rpSigned.Nonce = transport.PushCertNonceOptions{
		Secret:      []byte("push-cert-hmac-secret"),
		Identity:    "/in-process/repo.git",
		Clock:       object.FixedClock(now),
		SlopSeconds: 300,
	}
	cancelledCtx, cancelPreflight := context.WithCancel(ctx)
	cancelPreflight()
	badNonceRP := rpSigned
	badNonceRP.Nonce.Clock = object.ClockFunc(nil)
	if _, pErr := transport.ServeReceivePack(cancelledCtx, transport.ServerExchange{
		Kind:   transport.ConversationStream,
		Reader: bytes.NewReader(nil),
		Writer: &bytes.Buffer{},
	}, badNonceRP); !errors.Is(pErr, transport.ErrInvalidServingPolicy) {
		t.Fatalf("ServeReceivePack(cancelled ctx, Nonce.Clock=ClockFunc(nil)) = %v, want ErrInvalidServingPolicy before ctx.Err()", pErr)
	}
	verifier, err := sshsig.NewVerifier(sshsig.TrustEvaluatorFunc(func(_ context.Context, cand sshsig.TrustCandidate) (sshsig.TrustVerdict, error) {
		if cand.PublicKey == sshPub {
			return sshsig.TrustVerdict{
				Trusted:    true,
				Principal:  "alice@example.com",
				TrustLevel: "fully",
			}, nil
		}
		return sshsig.TrustVerdict{Trusted: false}, nil
	}), sshsig.DefaultVerifyOptions())
	if err != nil {
		t.Fatalf("sshsig.NewVerifier: %v", err)
	}
	rpSigned.SignatureFormats = signature.DefaultFormats()
	rpSigned.SignatureVerifier = verifier
	rpSigned.TakeoverSelectors = transport.ParseTakeoverSelectors("refs/for/")
	rpSigned.Takeover = transport.PushTakeoverFunc(func(_ context.Context, req transport.PushTakeoverRequest) ([]transport.TakeoverCommandResult, error) {
		var out []transport.TakeoverCommandResult
		for _, g := range req.Groups {
			out = append(out, transport.TakeoverCommandResult{
				Ref:     g.ResolvedName,
				Outcome: transport.TakeoverOutcomeAccepted,
				Destinations: []transport.TakeoverDestinationReport{
					{
						Ref:          reference.MustNewName("refs/changes/01/101/1"),
						HasRef:       true,
						OldOID:       g.Old,
						HasOldOID:    true,
						NewOID:       g.New,
						HasNewOID:    true,
						ForcedUpdate: true,
					},
					{
						Ref:       reference.MustNewName("refs/changes/01/101/meta"),
						HasRef:    true,
						NewOID:    g.New,
						HasNewOID: true,
					},
				},
			})
		}
		return out, nil
	})

	waitForDoneCalls := 0
	upOpts.Approver = transport.RequestApproverFunc(func(_ context.Context, req transport.UploadApprovalRequest) (transport.UploadApprovalDecision, error) {
		if req.Command == "fetch" && req.WaitForDone {
			waitForDoneCalls++
		}
		return transport.UploadApprovalDecision{Approved: true}, nil
	})
	pCert, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStateless,
		OfferedVersion: transport.ProtocolV2,
		UploadPack:     upOpts,
		ReceivePack:    rpSigned,
	})
	if err != nil {
		t.Fatalf("InMemoryDialer(signed): %v", err)
	}
	var signedCertPayload string
	certPushOpts := transport.DefaultPushOptions()
	certPushOpts.Format = object.SHA1
	certPushOpts.Objects = clientRepo.objs
	certPushOpts.Atomic = true
	certPushOpts.Negotiate = true
	certPushOpts.PushOptions = []string{"review=1", "topic=auth"}
	certPushOpts.Cert = transport.PushCertSignOptions{
		Mode:             transport.PushSignRequired,
		Pusher:           "Alice <alice@example.com>",
		SigningTime:      now,
		Pushee:           opt.Of("https://alice:topsecret@example.com/repo.git/?token=qsec#fsec"),
		SignatureFormats: signature.DefaultFormats(),
		Signer: signature.SignerFunc(func(sCtx context.Context, payload []byte) ([]byte, error) {
			signedCertPayload = string(payload)
			return sshsig.SignArmored(sCtx, priv, payload, sshsig.DefaultSignOptions())
		}),
	}
	certPushOpts.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/main"),
			ExpectKind: transport.PushExpectID,
			ExpectedID: baseChain[len(baseChain)-1],
			NewID:      clientAhead,
		},
		{
			Ref:        reference.MustNewName("refs/for/main"),
			ExpectKind: transport.PushExpectAbsent,
			NewID:      clientAhead,
		},
	}

	certRes, certErr := pCert.Push(ctx, certPushOpts)
	_ = pCert.Close()
	if certErr != nil {
		t.Fatalf("certified Push: %v", certErr)
	}
	if !strings.Contains(signedCertPayload, "pusher Alice <alice@example.com> 1700020000 +0200\n") {
		t.Fatalf("signed payload missing formatted SigningTime pusher line:\n%s", signedCertPayload)
	}
	if !strings.Contains(signedCertPayload, "pushee https://example.com/repo.git/?token=REDACTED\n") ||
		strings.Contains(signedCertPayload, "topsecret") ||
		strings.Contains(signedCertPayload, "qsec") ||
		strings.Contains(signedCertPayload, "fsec") {
		t.Fatalf("signed payload pushee mangled `.git/` or leaked secrets:\n%s", signedCertPayload)
	}
	if !certRes.Certified || !certRes.ReportStatusV2 || len(certRes.NegotiatedCommonIDs) == 0 {
		t.Fatalf("expected Certified, ReportStatusV2, and NegotiatedCommonIDs, got %+v", certRes)
	}
	if waitForDoneCalls != 1 {
		t.Fatalf("expected 1 wait-for-done negotiation round when local history < 16 commits, got %d", waitForDoneCalls)
	}
	if len(certRes.Commands[1].ActualDestinations) != 2 ||
		certRes.Commands[1].ActualDestinations[0].Ref.String() != "refs/changes/01/101/1" ||
		certRes.Commands[1].ActualDestinations[1].Ref.String() != "refs/changes/01/101/meta" {
		t.Fatalf("expected 2 ActualDestinations on refs/for/main, got %+v", certRes.Commands[1].ActualDestinations)
	}
	mainVal, _ := srvRepo.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if !mainVal.IsDirect() || mainVal.TargetID() != clientAhead {
		t.Fatalf("server refs/heads/main = %v, want %s", mainVal, clientAhead)
	}

	// 4. Server advertising `no-thin` MUST receive a complete self-contained pack!
	sharedBlob := srvRepo.objs.putBlob(ctx, "shared-delta-base-content-for-no-thin-test-0123456789abcdef")
	sharedTree := srvRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "shared.txt", id: sharedBlob})
	sharedTip := srvRepo.objs.putCommitFull(ctx, sharedTree, []object.ID{clientAhead}, 1700015000, "shared\n")
	srvRepo.refs.putDirect("refs/heads/shared", sharedTip)
	// Copy sharedTip/Tree/Blob to client, then create a delta-friendly modified blob!
	for _, id := range []object.ID{sharedBlob, sharedTree, sharedTip} {
		o, _ := srvRepo.objs.Object(ctx, id)
		raw, _ := object.ReadAll(ctx, o)
		clientRepo.objs.putRaw(ctx, o.Kind(), raw)
	}
	modBlob := clientRepo.objs.putBlob(ctx, "shared-delta-base-content-for-no-thin-test-0123456789abcdef-modified")
	modTree := clientRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "shared.txt", id: modBlob})
	modCommit := clientRepo.objs.putCommitFull(ctx, modTree, []object.ID{sharedTip}, 1700016000, "mod\n")

	baseStateless := transport.NewReceivePackStatelessHandler(rpOpts)
	noThinHandler := transport.StatelessRoundHandlerFunc(func(rCtx context.Context, advertise bool, req io.Reader, resp io.Writer) error {
		if advertise {
			var advBuf bytes.Buffer
			if err := baseStateless.ServeRound(rCtx, true, req, &advBuf); err != nil {
				return err
			}
			raw := advBuf.Bytes()
			_, pLen, err := pktline.ParseHeader([4]byte(raw[:4]))
			if err != nil {
				return err
			}
			firstPayload := bytes.Replace(raw[4:4+pLen], []byte("report-status"), []byte("report-status no-thin"), 1)
			newHdr, err := pktline.FormatHeader(len(firstPayload))
			if err != nil {
				return err
			}
			if _, err := resp.Write(newHdr[:]); err != nil {
				return err
			}
			if _, err := resp.Write(firstPayload); err != nil {
				return err
			}
			_, err = resp.Write(raw[4+pLen:])
			return err
		}
		reqBytes, err := io.ReadAll(req)
		if err != nil {
			return err
		}
		pos := 0
		for pos+4 <= len(reqBytes) {
			k, pLen, hErr := pktline.ParseHeader([4]byte(reqBytes[pos : pos+4]))
			if hErr != nil {
				return hErr
			}
			pos += 4
			if k == pktline.KindFlush {
				break
			}
			pos += pLen
		}
		// Reject any thin delta (`AllowThin: false`, `BaseSource: nil`) before forwarding!
		if _, ingErr := pack.Ingest(rCtx, object.SHA1, bytes.NewReader(reqBytes[pos:]), pack.IngestOptions{
			AllowThin: false,
		}); ingErr != nil {
			return fmt.Errorf("server received thin pack despite advertising no-thin: %w", ingErr)
		}
		return baseStateless.ServeRound(rCtx, false, bytes.NewReader(reqBytes), resp)
	})
	noThinConv, err := transport.NewInMemoryStateless(ctx, transport.ServiceReceivePack, noThinHandler)
	if err != nil {
		t.Fatalf("NewInMemoryStateless: %v", err)
	}
	ntPush := transport.DefaultPushOptions()
	ntPush.Format = object.SHA1
	ntPush.Objects = clientRepo.objs
	ntPush.ThinPack = true // Caller asks for ThinPack, but server advertises `no-thin`!
	ntPush.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/shared"),
			ExpectKind: transport.PushExpectID,
			ExpectedID: sharedTip,
			NewID:      modCommit,
		},
	}
	_, ntErr := transport.PushConversation(ctx, noThinConv, ntPush)
	_ = noThinConv.Close()
	if ntErr != nil {
		t.Fatalf("Push against no-thin server sent thin pack and failed: %v", ntErr)
	}

	// 5. Missing promised object in push closure MUST fail as `promisor.ErrPromised` (`REQ-transport-client-push-missing`)!
	promBacking := newServingMemObjectStore(object.SHA1)
	promWrap := promisor.WrapStore(promBacking)
	omittedBlob := testSHA1ID(0x91)
	promTree := promBacking.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "omitted.bin", id: omittedBlob})
	promCommit := promBacking.putCommitFull(ctx, promTree, nil, 1700030000, "partial\n")
	cObj, _ := promBacking.Object(ctx, promCommit)
	tObj, _ := promBacking.Object(ctx, promTree)
	if err := promWrap.PersistPromisor(ctx, cObj, tObj); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}

	pPromFail, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:      transport.DefaultCarrierBounds(),
		Wire:        transport.DefaultWireLimits(),
		Mode:        transport.ConversationStateless,
		ReceivePack: rpOpts,
	})
	promPushOpts := transport.DefaultPushOptions()
	promPushOpts.Format = object.SHA1
	promPushOpts.Objects = promWrap
	promPushOpts.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/partial"),
			ExpectKind: transport.PushExpectAbsent,
			NewID:      promCommit,
		},
	}
	_, promPushErr := pPromFail.Push(ctx, promPushOpts)
	_ = pPromFail.Close()
	if !errors.Is(promPushErr, promisor.ErrPromised) {
		t.Fatalf("expected promisor.ErrPromised on missing promised blob in push closure, got %v", promPushErr)
	}

	// 6. Mid-report truncation / missing per-command report preserves established `ok` outcomes AND marks remaining sent commands `CommandStateOutcomeUnknown`!
	partialConv, partialSrv := transport.NewInMemoryStream(transport.ServiceReceivePack)
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		pw, _ := transport.NewProtocolWriter(partialSrv.Writer(), transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "advertisement", transport.DefaultWireLimits())
		var caps transport.CapabilityList
		caps.Add("report-status")
		caps.Add("delete-refs")
		_ = transport.WriteV0Advertisement(ctx, pw, transport.V0Advertisement{
			Version:      transport.ProtocolV0,
			Service:      transport.ServiceReceivePack,
			Format:       object.SHA1,
			Capabilities: caps,
			Refs: []transport.AdvertisedRef{
				{Name: reference.MustNewName("refs/heads/a"), ID: clientAhead},
				{Name: reference.MustNewName("refs/heads/b"), ID: clientAhead},
			},
		}, transport.DefaultWireLimits())
		srvRd := pktline.NewReader(partialSrv.Reader())
		for {
			pkt, rErr := srvRd.ReadPacket(ctx)
			if rErr != nil || pkt.Kind == pktline.KindFlush {
				break
			}
		}
		// Send `unpack ok` + `ok refs/heads/a`, then close stream BEFORE `ok refs/heads/b` or flush!
		_, _ = partialSrv.Writer().Write(mustPktData("unpack ok\n"))
		_, _ = partialSrv.Writer().Write(mustPktData("ok refs/heads/a\n"))
		_ = partialSrv.Close()
	}()
	uncOpts := transport.DefaultPushOptions()
	uncOpts.Format = object.SHA1
	uncOpts.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/a"),
			ExpectKind: transport.PushExpectID,
			ExpectedID: clientAhead,
			Delete:     true,
		},
		{
			Ref:        reference.MustNewName("refs/heads/b"),
			ExpectKind: transport.PushExpectID,
			ExpectedID: clientAhead,
			Delete:     true,
		},
	}
	uncRes, uncErr := transport.PushConversation(ctx, partialConv, uncOpts)
	_ = partialConv.Close()
	<-srvDone
	if !errors.Is(uncErr, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol on mid-report EOF, got %v", uncErr)
	}
	if uncRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("established command[0] (`ok refs/heads/a`) was erased: got %v, want CommandStateAppliedOrdinary", uncRes.Commands[0].State)
	}
	if uncRes.Commands[1].State != transport.CommandStateOutcomeUnknown {
		t.Fatalf("unresolved command[1] = %v, want CommandStateOutcomeUnknown", uncRes.Commands[1].State)
	}

	// 7. Local peer push (`TransferModeLocal`): supports `Publisher` without `Persister`, enforces `Worktrees` checked-out branch refusal, and rejects `PushOptions` / `PushSignRequired` with `ErrCapabilityMissing`!
	localDest := newServingTestRepo(object.SHA1)
	localDest.objs.enablePublisher = true
	localDest.refs.putDirect("refs/heads/checked-out", baseChain[0])
	wtRefs := newServingMemRefStore(object.SHA1)
	wtRefs.storeID = localDest.refs.storeID
	wtRefs.putSymbolic("HEAD", "refs/heads/checked-out")
	locPeer, err := transport.Local(transport.LocalPeerOptions{
		Format:     object.SHA1,
		Objects:    localDest.objs,
		Publisher:  localDest.objs, // Persister intentionally nil!
		References: localDest.refs,
		Updater:    localDest.refs,
		Worktrees: reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
			return []reference.CheckedOutWorktree{{
				HeadRef:    reference.MustNewName("HEAD"),
				References: wtRefs,
			}}, nil
		}),
	})
	if err != nil {
		t.Fatalf("Local: %v", err)
	}
	// 7a: PushOptions on localPeer fails with ErrCapabilityMissing!
	badPO := transport.DefaultPushOptions()
	badPO.Format = object.SHA1
	badPO.Objects = clientRepo.objs
	badPO.PushOptions = []string{"opt=1"}
	badPO.Commands = []transport.ClientPushCommand{{Ref: reference.MustNewName("refs/heads/pushed"), ExpectKind: transport.PushExpectAbsent, NewID: clientAhead}}
	if _, poErr := locPeer.Push(ctx, badPO); !errors.Is(poErr, transport.ErrCapabilityMissing) {
		t.Fatalf("localPeer.Push with PushOptions = %v, want ErrCapabilityMissing", poErr)
	}
	// 7b: Push to checked-out branch fails with ErrPushRejected while leaving ref untouched!
	coPO := transport.DefaultPushOptions()
	coPO.Format = object.SHA1
	coPO.Objects = clientRepo.objs
	coPO.Commands = []transport.ClientPushCommand{{Ref: reference.MustNewName("refs/heads/checked-out"), ExpectKind: transport.PushExpectID, ExpectedID: baseChain[0], NewID: clientAhead}}
	if _, coErr := locPeer.Push(ctx, coPO); !errors.Is(coErr, transport.ErrPushRejected) {
		t.Fatalf("localPeer.Push to checked-out branch = %v, want ErrPushRejected", coErr)
	}
	// 7b2: DryRun on localPeer validates without publishing objects or updating refs!
	locDryOpts := transport.DefaultPushOptions()
	locDryOpts.Format = object.SHA1
	locDryOpts.Objects = clientRepo.objs
	locDryOpts.DryRun = true
	locDryOpts.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/pushed"),
			ExpectKind: transport.PushExpectAbsent,
			NewID:      clientAhead,
		},
	}
	locDryRes, dryErr := locPeer.Push(ctx, locDryOpts)
	if dryErr != nil || len(localDest.objs.publishedPacks) != 0 {
		t.Fatalf("localPeer.Push(DryRun) = (%+v, %v), publishedPacks=%d", locDryRes, dryErr, len(localDest.objs.publishedPacks))
	}
	if _, lErr := localDest.refs.Lookup(ctx, reference.MustNewName("refs/heads/pushed")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("localPeer.Push(DryRun) mutated refs/heads/pushed: %v", lErr)
	}

	// 7c: Valid push publishes via Publisher!
	locPushOpts := transport.DefaultPushOptions()
	locPushOpts.Format = object.SHA1
	locPushOpts.Objects = clientRepo.objs
	locPushOpts.Atomic = true
	locPushOpts.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/pushed"),
			ExpectKind: transport.PushExpectAbsent,
			NewID:      clientAhead,
		},
	}
	locPushRes, err := locPeer.Push(ctx, locPushOpts)
	_ = locPeer.Close()
	if err != nil {
		t.Fatalf("localPeer.Push(Publisher): %v", err)
	}
	if locPushRes.Mode != transport.TransferModeLocal || len(localDest.objs.publishedPacks) != 1 {
		t.Fatalf("localPeer.Push Mode=%v publishedPacks=%d", locPushRes.Mode, len(localDest.objs.publishedPacks))
	}
	if gotVal, err := localDest.refs.Lookup(ctx, reference.MustNewName("refs/heads/pushed")); err != nil || gotVal.TargetID() != clientAhead {
		t.Fatalf("localDest refs/heads/pushed = (%v, %v)", gotVal, err)
	}

	// 8. Rapid property: any explicit expectation mismatch is ALWAYS caught before noop and leaves server refs untouched!
	rapid.Check(t, func(rt *rapid.T) {
		wrongSeed := rapid.ByteRange(1, 250).Draw(rt, "wrongSeed")
		wrongID := testSHA1ID(wrongSeed)
		if wrongID == clientAhead {
			return
		}
		p, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
			Bounds:      transport.DefaultCarrierBounds(),
			Wire:        transport.DefaultWireLimits(),
			Mode:        transport.ConversationStateless,
			ReceivePack: rpOpts,
		})
		if err != nil {
			rt.Fatalf("InMemoryDialer: %v", err)
		}
		po := transport.DefaultPushOptions()
		po.Format = object.SHA1
		po.Objects = clientRepo.objs
		po.Commands = []transport.ClientPushCommand{
			{
				Ref:        reference.MustNewName("refs/heads/main"),
				ExpectKind: transport.PushExpectID,
				ExpectedID: wrongID,
				NewID:      clientAhead,
			},
		}
		_, pErr := p.Push(ctx, po)
		_ = p.Close()
		if !errors.Is(pErr, transport.ErrExpectationMismatch) {
			rt.Fatalf("expected ErrExpectationMismatch, got %v", pErr)
		}
	})
	_ = bytes.Buffer{}
	_ = pktline.KindFlush
}

type minimalRawObject struct {
	id   object.ID
	kind object.Kind
	raw  []byte
}

func (m minimalRawObject) ID() object.ID                        { return m.id }
func (m minimalRawObject) Format() object.Format                { return m.id.Format() }
func (m minimalRawObject) Kind() object.Kind                    { return m.kind }
func (m minimalRawObject) Size(context.Context) (uint64, error) { return uint64(len(m.raw)), nil }
func (m minimalRawObject) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m.raw)), nil
}

type minimalRawReaderWithAccel struct {
	base       *servingMemObjectStore
	accelCalls int
}

func (r *minimalRawReaderWithAccel) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	raw, err := object.ReadAll(ctx, obj)
	if err != nil {
		return nil, err
	}
	return minimalRawObject{id: id, kind: obj.Kind(), raw: raw}, nil
}

func (r *minimalRawReaderWithAccel) AccelerateObjectWalk(_ context.Context, _ revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
	r.accelCalls++
	return revision.ObjectAccelerationPlan{}, false, nil
}

type formattedReaderWithAccel struct {
	*minimalRawReaderWithAccel
}

func (r formattedReaderWithAccel) Format() object.Format { return r.base.Format() }

type erroringShallowStore struct {
	err error
}

func (s erroringShallowStore) ShallowBoundary(context.Context) ([]object.ID, error) {
	return nil, s.err
}

func (s erroringShallowStore) ChangeShallow(context.Context, shallow.ChangeOptions) (shallow.ChangeResult, error) {
	return shallow.ChangeResult{}, s.err
}

func TestPushMinimalReaderDisableBitmapsAndShallowError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := newServingTestRepo(object.SHA1)
	chain := buildLinearCommitChain(ctx, src.objs, 3, 1700000000, "min")
	minReader := &minimalRawReaderWithAccel{base: src.objs}

	var optAccelCalls int
	optAccel := revision.ObjectReachabilityAcceleratorFunc(func(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		optAccelCalls++
		return revision.ObjectAccelerationPlan{}, false, nil
	})

	// 1. LocalPeer.Push with minimal object.Reader (returning plain object.Object) + DisableBitmaps=true + erroring destination ShallowStore:
	//    - wraps minimal commit tips via NewLazyObject so objects are copied,
	//    - suppresses both opts.ReachabilityAccelerator and reader-embedded ObjectReachabilityAccelerator when DisableBitmaps=true,
	//    - treats an erroring destination ShallowStore as unsafe for ref-tip exclusion so ancestor objects missing from dest are still copied!
	dest := newServingTestRepo(object.SHA1)
	// Seed ONLY chain[1] in dest without its parent chain[0] (simulating a shallow boundary whose ShallowBoundary() errors).
	c1Obj, _ := src.objs.Object(ctx, chain[1])
	_ = dest.objs.Persist(ctx, c1Obj)
	dest.refs.putDirect("refs/heads/main", chain[1])

	lp, err := transport.Local(transport.LocalPeerOptions{
		Format:     object.SHA1,
		Objects:    dest.objs,
		Persister:  dest.objs,
		References: dest.refs,
		Updater:    dest.refs,
		Shallow:    erroringShallowStore{err: errors.New("shallow read I/O failure")},
	})
	if err != nil {
		t.Fatal(err)
	}
	pushOpts := transport.DefaultPushOptions()
	pushOpts.Format = object.SHA1
	pushOpts.Objects = minReader
	pushOpts.DisableBitmaps = true
	pushOpts.ReachabilityAccelerator = optAccel
	pushOpts.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/main"),
		ExpectKind: transport.PushExpectID,
		ExpectedID: chain[1],
		NewID:      chain[2],
	}}
	res, err := lp.Push(ctx, pushOpts)
	_ = lp.Close()
	if err != nil {
		t.Fatalf("localPeer.Push(minimal reader): %v", err)
	}
	if res.PackObjectsSent == 0 {
		t.Fatal("localPeer.Push copied 0 objects from minimal object.Reader")
	}
	if hasRoot, _ := dest.objs.Has(ctx, chain[0]); !hasRoot {
		t.Fatal("localPeer.Push excluded chain[1] history despite erroring destination ShallowStore")
	}
	if minReader.accelCalls != 0 || optAccelCalls != 0 {
		t.Fatalf("localPeer.Push(DisableBitmaps=true) invoked accelerators: reader=%d opt=%d", minReader.accelCalls, optAccelCalls)
	}

	// 2. Protocol Push with DisableBitmaps=true also suppresses both opts.ReachabilityAccelerator and reader-embedded ObjectReachabilityAccelerator!
	srv := newServingTestRepo(object.SHA1)
	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = object.SHA1
	rpOpts.Objects = srv.objs
	rpOpts.Persister = srv.objs
	rpOpts.References = srv.refs
	rpOpts.Updater = srv.refs
	wirePeer, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:      transport.DefaultCarrierBounds(),
		Wire:        transport.DefaultWireLimits(),
		Mode:        transport.ConversationStream,
		ReceivePack: rpOpts,
	})
	if err != nil {
		t.Fatal(err)
	}
	wirePushOpts := pushOpts
	wirePushOpts.Objects = formattedReaderWithAccel{minimalRawReaderWithAccel: minReader}
	wirePushOpts.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/main"),
		ExpectKind: transport.PushExpectAbsent,
		NewID:      chain[2],
	}}
	if _, err := wirePeer.Push(ctx, wirePushOpts); err != nil {
		_ = wirePeer.Close()
		t.Fatalf("wirePeer.Push(DisableBitmaps=true): %v", err)
	}
	_ = wirePeer.Close()
	if minReader.accelCalls != 0 || optAccelCalls != 0 {
		t.Fatalf("wirePeer.Push(DisableBitmaps=true) invoked accelerators: reader=%d opt=%d", minReader.accelCalls, optAccelCalls)
	}
}
