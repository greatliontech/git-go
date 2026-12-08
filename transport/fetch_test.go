package transport_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func buildLinearCommitChain(ctx context.Context, store *servingMemObjectStore, n int, baseTS int64, tag string) []object.ID {
	ids := make([]object.ID, n)
	var parents []object.ID
	for i := range n {
		b := store.putBlob(ctx, tag+"-blob-"+string(rune('A'+(i%26)))+string(rune('0'+(i/26))))
		tr := store.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b})
		cid := store.putCommitFull(ctx, tr, parents, baseTS+int64(i)*10, tag)
		ids[i] = cid
		parents = []object.ID{cid}
	}
	return ids
}

func TestClientFetchNegotiatorsRhythmShallowPromisorAndQuarantine(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-fetch-quarantine",
		"REQ-transport-client-fetch-receipt",
		"REQ-transport-client-fetch-format",
		"REQ-transport-client-fetch-id",
		"REQ-transport-client-fetch-name",
		"REQ-transport-client-fetch-features",
		"REQ-transport-client-fetch-no-widen",
		"REQ-transport-client-fetch-depth",
		"REQ-transport-client-fetch-boundary",
		"REQ-transport-client-fetch-update-shallow",
		"REQ-transport-client-fetch-shallow-publication",
		"REQ-transport-client-fetch-bounded",
		"REQ-transport-client-fetch-reject-shallow",
		"REQ-transport-client-fetch-refetch",
		"REQ-transport-client-fetch-filter",
		"REQ-transport-client-fetch-promisor",
		"REQ-transport-client-fetch-filter-auto",
		"REQ-transport-client-fetch-object-check",
		"REQ-transport-client-fetch-tags",
		"REQ-transport-client-fetch-complete",
		"REQ-transport-client-fetch-publish",
		"REQ-transport-client-fetch-unpublished",
		"REQ-transport-client-fetch-guarantee",
		"REQ-transport-client-fetch-failure",
		"REQ-transport-client-fetch-no-refs",
		"REQ-transport-client-negotiation-seeds",
		"REQ-transport-client-negotiation-include",
		"REQ-transport-client-negotiation-graph",
		"REQ-transport-client-consecutive",
		"REQ-transport-client-skipping",
		"REQ-transport-client-skipping-merge",
		"REQ-transport-client-noop",
		"REQ-transport-client-have-rhythm",
		"REQ-transport-client-have-v2",
		"REQ-transport-client-have-stop",
		"REQ-transport-client-have-acks",
		"REQ-transport-client-empty-fetch",
	)

	ctx := context.Background()

	// 1. Consecutive vs Skipping vs Noop negotiation + stream/stateless v0/v1/v2 fetch!
	srvRepo := newServingTestRepo(object.SHA1)
	sharedChain := buildLinearCommitChain(ctx, srvRepo.objs, 40, 1700000000, "shared")
	srvAhead := srvRepo.objs.putCommitFull(
		ctx,
		srvRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "ahead.txt", id: srvRepo.objs.putBlob(ctx, "ahead")}),
		[]object.ID{sharedChain[len(sharedChain)-1]},
		1700005000,
		"server-ahead\n",
	)
	annTagID := srvRepo.objs.putAnnotatedTag(ctx, srvAhead, object.KindCommit, "v2.0")
	srvRepo.refs.putDirect("refs/heads/main", srvAhead)
	srvRepo.refs.putDirect("refs/tags/v2.0", annTagID)

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srvRepo.objs
	upOpts.References = srvRepo.refs
	upOpts.Features.Shallow = true
	upOpts.Features.Filter = true
	upOpts.Features.RefInWant = true
	upOpts.Features.WaitForDone = true
	upOpts.Features.SidebandAll = true

	for _, algo := range []transport.NegotiationAlgorithm{
		transport.NegotiationConsecutive,
		transport.NegotiationSkipping,
		transport.NegotiationNoop,
	} {
		for _, ver := range []transport.ProtocolVersion{transport.ProtocolV0, transport.ProtocolV2} {
			for _, mode := range []transport.ConversationKind{transport.ConversationStream, transport.ConversationStateless} {
				clientRepo := newServingTestRepo(object.SHA1)
				for _, cid := range sharedChain[:35] {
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
				localDiverged := sharedChain[34]
				for i := range 20 {
					b := clientRepo.objs.putBlob(ctx, "local-div-"+string(rune('a'+i)))
					tr := clientRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "loc.txt", id: b})
					localDiverged = clientRepo.objs.putCommitFull(ctx, tr, []object.ID{localDiverged}, 1700001000+int64(i)*10, "loc")
				}

				peer, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
					Bounds:         transport.DefaultCarrierBounds(),
					Wire:           transport.DefaultWireLimits(),
					Mode:           mode,
					OfferedVersion: ver,
					UploadPack:     upOpts,
				})
				if err != nil {
					t.Fatalf("InMemoryDialer: %v", err)
				}

				fOpts := transport.DefaultFetchOptions()
				fOpts.Format = object.SHA1
				fOpts.Objects = clientRepo.objs
				fOpts.Persister = clientRepo.objs
				fOpts.Negotiator = algo
				fOpts.TagFollowing = transport.FetchTagsIncludeTag
				fOpts.LocalTips = []transport.NamedTip{{Name: reference.MustNewName("refs/heads/local"), ID: localDiverged}}
				if ver == transport.ProtocolV2 {
					fOpts.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
				} else {
					fOpts.WantIDs = []object.ID{srvAhead}
				}

				fRes, err := peer.Fetch(ctx, fOpts)
				_ = peer.Close()
				if err != nil {
					t.Fatalf("Fetch(algo=%v, ver=%v, mode=%v): %v", algo, ver, mode, err)
				}
				if algo == transport.NegotiationNoop && len(fRes.SentHaves) != 0 {
					t.Fatalf("NegotiationNoop sent haves: %v", fRes.SentHaves)
				}
				if algo == transport.NegotiationSkipping && len(fRes.SentHaves) >= 54 {
					t.Fatalf("NegotiationSkipping did not skip commits: sent %d haves", len(fRes.SentHaves))
				}
				if hasAhead, _ := clientRepo.objs.Has(ctx, srvAhead); !hasAhead {
					t.Fatalf("expected srvAhead persisted in client store")
				}
				if hasTag, _ := clientRepo.objs.Has(ctx, annTagID); !hasTag {
					t.Fatalf("expected include-tag annotated tag %s in client store", annTagID)
				}
			}
		}
	}

	// 2. Empty already-held fetch (`REQ-transport-client-empty-fetch`, including ancestor reachability!)
	// vs unreachable object isolation (`REQ-transport-client-negotiation-seeds`) vs Refetch (`REQ-transport-client-fetch-refetch`)!
	heldRepo := newServingTestRepo(object.SHA1)
	pInit, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	initOpts := transport.DefaultFetchOptions()
	initOpts.Format = object.SHA1
	initOpts.Objects = heldRepo.objs
	initOpts.Persister = heldRepo.objs
	initOpts.WantIDs = []object.ID{srvAhead}
	_, err := pInit.Fetch(ctx, initOpts)
	_ = pInit.Close()
	if err != nil {
		t.Fatalf("initial fetch: %v", err)
	}
	heldRepo.refs.putDirect("refs/heads/main", srvAhead)

	// Ancestor want `sharedChain[10]` (NOT equal to `srvAhead`, but an ancestor of `LocalTips={srvAhead}`)
	// MUST be recognized as already held without sending a network fetch!
	pAnc, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStream, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	ancFetchOpts := initOpts
	ancFetchOpts.WantIDs = []object.ID{sharedChain[10]}
	ancFetchOpts.LocalTips = []transport.NamedTip{{Name: reference.MustNewName("refs/heads/main"), ID: srvAhead}}
	ancRes, err := pAnc.Fetch(ctx, ancFetchOpts)
	_ = pAnc.Close()
	if err != nil {
		t.Fatalf("ancestor empty fetch: %v", err)
	}
	if len(ancRes.Receipts) != 0 || !slices.Contains(ancRes.AlreadyHeldIDs, sharedChain[10]) {
		t.Fatalf("expected ancestor want sharedChain[10] to short-circuit as AlreadyHeldIDs, got %+v", ancRes)
	}

	// Conversely, when `LocalTips` is empty (even if `heldRepo.objs` contains `srvAhead` as an unreachable object!),
	// `Fetch` MUST NOT advertise `srvAhead` or its ancestors as `have`s (`REQ-transport-client-negotiation-seeds`)!
	pUnreach, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV0, UploadPack: upOpts,
	})
	unreachOpts := initOpts
	unreachOpts.LocalTips = nil
	unreachOpts.WantIDs = []object.ID{srvAhead}
	unreachRes, err := pUnreach.Fetch(ctx, unreachOpts)
	_ = pUnreach.Close()
	if err != nil {
		t.Fatalf("fetch with empty LocalTips: %v", err)
	}
	if len(unreachRes.SentHaves) != 0 {
		t.Fatalf("unreachable store objects leaked into SentHaves when LocalTips was empty: %v", unreachRes.SentHaves)
	}

	// UnconditionalTips >= 16 with empty negotiator queue on stateless v0 MUST send `done` in Round 1!
	pUncond20, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV0, UploadPack: upOpts,
	})
	uncond20Opts := initOpts
	uncond20Opts.LocalTips = nil
	uncond20Opts.UnconditionalTips = slices.Clone(sharedChain[:20])
	uncond20Opts.WantIDs = []object.ID{srvAhead}
	uncond20Res, err := pUncond20.Fetch(ctx, uncond20Opts)
	_ = pUncond20.Close()
	if err != nil {
		t.Fatalf("stateless v0 fetch with 20 UnconditionalTips and empty negotiator: %v", err)
	}
	if uncond20Res.NegotiationRounds != 1 {
		t.Fatalf("expected 1 round (immediate done) when negotiator queue is empty, got %d", uncond20Res.NegotiationRounds)
	}

	// Refetch=true MUST negotiate with 0 haves and re-receive the pack!
	pRefetch, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStream, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	refetchOpts := ancFetchOpts
	refetchOpts.WantIDs = []object.ID{srvAhead}
	refetchOpts.Refetch = true
	refetchRes, err := pRefetch.Fetch(ctx, refetchOpts)
	_ = pRefetch.Close()
	if err != nil {
		t.Fatalf("refetch: %v", err)
	}
	if len(refetchRes.SentHaves) != 0 || len(refetchRes.Receipts) == 0 {
		t.Fatalf("Refetch must send 0 haves and receive pack, got haves=%d receipts=%d", len(refetchRes.SentHaves), len(refetchRes.Receipts))
	}

	// 3. Shallow fetch + ShallowRemoteRefused (both V0 and V2 Listing.Shallow!) + ShallowUpdateRefused subset publication!
	shallowSrv := newServingTestRepo(object.SHA1)
	shChain := buildLinearCommitChain(ctx, shallowSrv.objs, 4, 1700010000, "sh")
	shallowSrv.objs.shallowBoundary = []object.ID{shChain[1]}
	shallowSrv.refs.putDirect("refs/heads/shallow-br", shChain[3])
	normalTip := shallowSrv.objs.putCommit(ctx)
	shallowSrv.refs.putDirect("refs/heads/normal-br", normalTip)

	shUpOpts := transport.DefaultUploadPackOptions()
	shUpOpts.Format = object.SHA1
	shUpOpts.Objects = shallowSrv.objs
	shUpOpts.References = shallowSrv.refs
	shUpOpts.Shallow = shallowSrv.objs
	shUpOpts.Features.Shallow = true

	// 3a: RejectShallowRemote refuses shallow server on V0 advertisement AND on V2 Listing.Shallow!
	shClient1 := newServingTestRepo(object.SHA1)
	pRej, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV0, UploadPack: shUpOpts,
	})
	rejOpts := transport.DefaultFetchOptions()
	rejOpts.Format = object.SHA1
	rejOpts.Objects = shClient1.objs
	rejOpts.Persister = shClient1.objs
	rejOpts.Shallow = shClient1.objs
	rejOpts.RejectShallowRemote = true
	rejOpts.WantIDs = []object.ID{shChain[3]}
	_, rejErr := pRej.Fetch(ctx, rejOpts)
	_ = pRej.Close()
	if !errors.Is(rejErr, transport.ErrShallowRemoteRefused) {
		t.Fatalf("expected ErrShallowRemoteRefused on V0, got %v", rejErr)
	}

	pRejV2, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: shUpOpts,
	})
	rejV2Opts := rejOpts
	rejV2Opts.Listing = &transport.ListResult{Shallow: []object.ID{shChain[1]}}
	rejV2Opts.WantIDs = []object.ID{normalTip} // normalTip emits no new shallow-info, so Listing.Shallow MUST catch it!
	_, rejV2Err := pRejV2.Fetch(ctx, rejV2Opts)
	_ = pRejV2.Close()
	if !errors.Is(rejV2Err, transport.ErrShallowRemoteRefused) {
		t.Fatalf("expected ErrShallowRemoteRefused on V2 Listing.Shallow, got %v", rejV2Err)
	}

	// 3a.2: DeepenSince / DeepenNot on V0 when server lacks `shallow` MUST fail with ErrCapabilityMissing (`shallow`)!
	noShUpOpts := upOpts
	noShUpOpts.Features.Shallow = false
	pNoSh, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV0, UploadPack: noShUpOpts,
	})
	dsOpts := transport.DefaultFetchOptions()
	dsOpts.Format = object.SHA1
	dsOpts.Objects = shClient1.objs
	dsOpts.Persister = shClient1.objs
	dsOpts.Shallow = shClient1.objs
	dsOpts.Depth = transport.DepthSpec{DeepenSince: opt.Of[int64](1700000000)}
	dsOpts.WantIDs = []object.ID{srvAhead}
	_, dsErr := pNoSh.Fetch(ctx, dsOpts)
	_ = pNoSh.Close()
	if !errors.Is(dsErr, transport.ErrCapabilityMissing) {
		t.Fatalf("expected ErrCapabilityMissing on DeepenSince without shallow capability, got %v", dsErr)
	}

	// 3b: Without UpdateShallow or explicit Depth, complete client fetching both normalTip and shChain[3]
	// refuses shChain[3] with ErrShallowUpdateRefused while still publishing normalTip!
	shClient2 := newServingTestRepo(object.SHA1)
	pSub, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: shUpOpts,
	})
	subOpts := transport.DefaultFetchOptions()
	subOpts.Format = object.SHA1
	subOpts.Objects = shClient2.objs
	subOpts.Persister = shClient2.objs
	subOpts.Shallow = shClient2.objs
	subOpts.WantIDs = []object.ID{normalTip, shChain[3]}
	subRes, subErr := pSub.Fetch(ctx, subOpts)
	_ = pSub.Close()
	if subErr != nil {
		t.Fatalf("Fetch with shallow-refused want returned unexpected error: %v", subErr)
	}
	if len(subRes.ShallowRefusals) != 1 || subRes.ShallowRefusals[0].WantedID != shChain[3] || !errors.Is(&subRes.ShallowRefusals[0], transport.ErrShallowUpdateRefused) {
		t.Fatalf("expected shChain[3] in ShallowRefusals with ErrShallowUpdateRefused: %+v", subRes.ShallowRefusals)
	}
	if hasNormal, _ := shClient2.objs.Has(ctx, normalTip); !hasNormal {
		t.Fatalf("expected non-shallow want normalTip to be published!")
	}
	if hasShallowWant, _ := shClient2.objs.Has(ctx, shChain[3]); hasShallowWant {
		t.Fatalf("refused shallow want shChain[3] must NOT be published into complete client store!")
	}

	// 3c: With explicit Depth=2, shallow boundary is atomically published!
	shClient3 := newServingTestRepo(object.SHA1)
	pDepth, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStream, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	depthOpts := transport.DefaultFetchOptions()
	depthOpts.Format = object.SHA1
	depthOpts.Objects = shClient3.objs
	depthOpts.Persister = shClient3.objs
	depthOpts.Shallow = shClient3.objs
	depthOpts.Depth = transport.DepthSpec{Deepen: 2}
	depthOpts.WantIDs = []object.ID{srvAhead}
	depthRes, depthErr := pDepth.Fetch(ctx, depthOpts)
	_ = pDepth.Close()
	if depthErr != nil {
		t.Fatalf("Fetch(Depth=2): %v", depthErr)
	}
	if !depthRes.ShallowPublished || len(depthRes.ReplacementBoundary) == 0 {
		t.Fatalf("expected ShallowPublished with non-empty ReplacementBoundary, got %+v", depthRes)
	}

	// 4. Filtered partial-clone fetch (`FilterSpec: "blob:none"` with `.gitmodules` + `EnableObjectCheck: true`,
	// `FilterSpec: "auto"` + promisor remote acceptance + promisor object marking + shared-quarantine tag backfill merge)!
	gmBlob := srvRepo.objs.putBlob(ctx, "[submodule \"sub\"]\n\tpath = sub\n\turl = https://example.com/sub.git\n")
	gmTree := srvRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: ".gitmodules", id: gmBlob})
	gmCommit := srvRepo.objs.putCommitFull(ctx, gmTree, []object.ID{srvAhead}, 1700006000, "add gitmodules\n")
	backfillTag := srvRepo.objs.putAnnotatedTag(ctx, gmCommit, object.KindCommit, "v3.0-gm")
	srvRepo.refs.putDirect("refs/heads/gm", gmCommit)
	srvRepo.refs.putDirect("refs/tags/v3.0-gm", backfillTag)

	promBase := newServingMemObjectStore(object.SHA1)
	promStore := promisor.WrapStore(promBase)
	upProm := upOpts
	upProm.IDPolicy = transport.IDPolicyAnythingInStore
	upProm.Features.PromisorRemotes = []transport.PromisorRemoteInfo{
		{Name: "origin", URL: "https://prom.example.com/repo.git", PartialCloneFilter: "blob:none"},
	}
	pProm, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStream, OfferedVersion: transport.ProtocolV2, UploadPack: upProm,
	})
	promAcc := transport.DefaultPromisorAcceptOptions()
	promAcc.Policy = transport.PromisorAcceptAll
	promOpts := transport.DefaultFetchOptions()
	promOpts.Format = object.SHA1
	promOpts.Objects = promStore
	promOpts.Persister = promStore
	// Omit explicit `Promisor` field to prove `object.UnwrapAs[promisor.Persister]` unwrapping!
	promOpts.FilterSpec = "auto"
	promOpts.PromisorRemoteName = "origin"
	promOpts.PromisorAcceptance = &promAcc
	promOpts.EnableObjectCheck = true // Must exempt promised `.gitmodules` blob!
	promOpts.UnpromotedDelivery = true
	promOpts.WantIDs = []object.ID{gmCommit}

	unpromRes, err := pProm.Fetch(ctx, promOpts)
	if err != nil {
		_ = pProm.Close()
		t.Fatalf("Fetch(auto blob:none + .gitmodules + EnableObjectCheck + UnpromotedDelivery): %v", err)
	}
	if unpromRes.ResolvedFilterSpec != "blob:none" || !unpromRes.MarkPromisor || unpromRes.Quarantine == nil {
		_ = pProm.Close()
		t.Fatalf("unexpected auto-filter unpromoted result: %+v", unpromRes)
	}
	// Run a second tag-backfill Fetch into the SAME `unpromRes.Quarantine`:
	// primary `gmCommit` MUST remain in `Quarantine.AdmittedIDs()` alongside `backfillTag`!
	bfOpts := transport.DefaultFetchOptions()
	bfOpts.Format = object.SHA1
	bfOpts.Objects = promStore
	bfOpts.Quarantine = unpromRes.Quarantine
	bfOpts.UnpromotedDelivery = true
	bfOpts.WantIDs = []object.ID{backfillTag}
	if _, bfErr := pProm.Fetch(ctx, bfOpts); bfErr != nil {
		_ = pProm.Close()
		t.Fatalf("tag backfill Fetch into shared quarantine: %v", bfErr)
	}
	_ = pProm.Close()

	if hasBefore, _ := promBase.Has(ctx, gmCommit); hasBefore {
		t.Fatal("UnpromotedDelivery leaked objects into base store before promotion!")
	}
	if !slices.Contains(unpromRes.Quarantine.AdmittedIDs(), gmCommit) || !slices.Contains(unpromRes.Quarantine.AdmittedIDs(), backfillTag) {
		t.Fatalf("shared quarantine lost primary or backfill admitted IDs: %v", unpromRes.Quarantine.AdmittedIDs())
	}
	// Promote now:
	if err := transport.PromoteFetchQuarantine(ctx, unpromRes.Quarantine, transport.PromoteQuarantineOptions{
		Persister:      promStore,
		AllowWholePack: true,
	}, &unpromRes); err != nil {
		t.Fatalf("PromoteFetchQuarantine: %v", err)
	}
	promObjs, _ := promStore.PromisorObjects(ctx)
	if !slices.Contains(promObjs, gmCommit) || !slices.Contains(promObjs, backfillTag) {
		t.Fatalf("expected both gmCommit and backfillTag promoted as promisor objects, got %v", promObjs)
	}
	// Promoting an already-closed quarantine MUST fail with `object.ErrCapabilityUnavailable` BEFORE `ctx.Err()`!
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if closedErr := transport.PromoteFetchQuarantine(cancelledCtx, unpromRes.Quarantine, transport.DefaultPromoteQuarantineOptions(), nil); !errors.Is(closedErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("closed quarantine precedence = %v, want object.ErrCapabilityUnavailable before ctx.Err()", closedErr)
	}

	// 5. PackPublisher promotion works BOTH directly AND after `UnpromotedDelivery: true`!
	packDest := newServingMemObjectStore(object.SHA1)
	packDest.enablePublisher = true
	pPack, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	packFetchOpts := transport.DefaultFetchOptions()
	packFetchOpts.Format = object.SHA1
	packFetchOpts.Objects = packDest
	packFetchOpts.UnpromotedDelivery = true
	packFetchOpts.WantIDs = []object.ID{srvAhead}
	packRes, err := pPack.Fetch(ctx, packFetchOpts)
	_ = pPack.Close()
	if err != nil {
		t.Fatalf("Fetch(UnpromotedDelivery for PackPublisher): %v", err)
	}
	if err := transport.PromoteFetchQuarantine(ctx, packRes.Quarantine, transport.PromoteQuarantineOptions{
		Publisher:      packDest,
		KeepPack:       true,
		AllowWholePack: true,
	}, &packRes); err != nil {
		t.Fatalf("PromoteFetchQuarantine(PackPublisher only, Persister==nil): %v", err)
	}
	if !packRes.PublishedViaPack || len(packDest.publishedPacks) != 1 {
		t.Fatalf("expected PublishedViaPack=true and 1 published pack after UnpromotedDelivery, got res=%+v count=%d", packRes, len(packDest.publishedPacks))
	}

	// Plain zero `MaxPackBytes: 0` enforces literal 0 byte bound!
	pZeroMax, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	zeroMaxOpts := transport.DefaultFetchOptions()
	zeroMaxOpts.Format = object.SHA1
	zeroMaxOpts.Objects = newServingMemObjectStore(object.SHA1)
	zeroMaxOpts.Persister = zeroMaxOpts.Objects.(*servingMemObjectStore)
	zeroMaxOpts.MaxPackBytes = 0
	zeroMaxOpts.WantIDs = []object.ID{srvAhead}
	_, zeroMaxErr := pZeroMax.Fetch(ctx, zeroMaxOpts)
	_ = pZeroMax.Close()
	if zeroMaxErr == nil {
		t.Fatal("expected MaxPackBytes=0 to reject non-empty pack")
	}

	// 6. Receiving object check (`EnableObjectCheck`) rejects bad objects in quarantine BEFORE publication!
	chkDest := newServingMemObjectStore(object.SHA1)
	cat, err := check.NewCatalog(map[check.ID]check.Severity{
		check.ID("rejectAll"): check.SeverityError,
	})
	if err != nil {
		t.Fatalf("check.NewCatalog: %v", err)
	}
	pChk, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	chkOpts := transport.DefaultFetchOptions()
	chkOpts.Format = object.SHA1
	chkOpts.Objects = chkDest
	chkOpts.Persister = chkDest
	chkOpts.EnableObjectCheck = true
	chkOpts.ObjectCheck = transport.ArrivedObjectCheckOptions{
		Catalog: cat,
		RawInspector: transport.RawObjectInspectorFunc(func(_ context.Context, id object.ID, _ object.Kind, _ []byte) ([]transport.CheckedObjectFinding, error) {
			return []transport.CheckedObjectFinding{{
				Check:    check.ID("rejectAll"),
				ObjectID: id,
				Message:  "synthetic object check failure",
			}}, nil
		}),
	}
	chkOpts.WantIDs = []object.ID{srvAhead}
	_, chkErr := pChk.Fetch(ctx, chkOpts)
	_ = pChk.Close()
	if chkErr == nil {
		t.Fatal("expected EnableObjectCheck to reject object")
	}
	if hasLeaked, _ := chkDest.Has(ctx, srvAhead); hasLeaked {
		t.Fatal("rejected object leaked out of quarantine into receiving store!")
	}

	// 7. Local peer fetch (`TransferModeLocal`)!
	locPeer, err := transport.Local(transport.LocalPeerOptions{
		Format:     object.SHA1,
		Objects:    srvRepo.objs,
		References: srvRepo.refs,
	})
	if err != nil {
		t.Fatalf("Local: %v", err)
	}
	locDest := newServingMemObjectStore(object.SHA1)
	locOpts := transport.DefaultFetchOptions()
	locOpts.Format = object.SHA1
	locOpts.Objects = locDest
	locOpts.Persister = locDest
	locOpts.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
	locRes, err := locPeer.Fetch(ctx, locOpts)
	_ = locPeer.Close()
	if err != nil {
		t.Fatalf("Local.Fetch: %v", err)
	}
	if locRes.Mode != transport.TransferModeLocal {
		t.Fatalf("Local.Fetch Mode = %v, want TransferModeLocal", locRes.Mode)
	}
	if hasMain, _ := locDest.Has(ctx, srvAhead); !hasMain {
		t.Fatal("Local.Fetch did not persist srvAhead")
	}

	// 8. Skipping negotiator clock-skew merge test:
	// Unpopped parent `P` marked common via ACK on `C1` MUST NOT suppress clock-skewed newer grandparent `G` reachable via `B`!
	skewSrv := newServingTestRepo(object.SHA1)
	gCommit := skewSrv.objs.putCommitFull(ctx, skewSrv.objs.putTreeEntries(ctx), nil, 1700000500, "G-newer-skewed\n")              // ts=500
	pCommit := skewSrv.objs.putCommitFull(ctx, skewSrv.objs.putTreeEntries(ctx), []object.ID{gCommit}, 1700000100, "P-older\n")    // ts=100 < ts(G)!
	c1Commit := skewSrv.objs.putCommitFull(ctx, skewSrv.objs.putTreeEntries(ctx), []object.ID{pCommit}, 1700000900, "C1-common\n") // ts=900
	srvTarget := skewSrv.objs.putCommitFull(ctx, skewSrv.objs.putTreeEntries(ctx), []object.ID{c1Commit}, 1700001000, "target\n")
	skewSrv.refs.putDirect("refs/heads/main", srvTarget)

	skewClient := newServingTestRepo(object.SHA1)
	for _, cid := range []object.ID{gCommit, pCommit, c1Commit} {
		o, _ := skewSrv.objs.Object(ctx, cid)
		raw, _ := object.ReadAll(ctx, o)
		skewClient.objs.putRaw(ctx, o.Kind(), raw)
		cm := o.(object.Commit)
		tr, _ := cm.Tree(ctx)
		trRaw, _ := object.ReadAll(ctx, tr)
		skewClient.objs.putRaw(ctx, object.KindTree, trRaw)
	}
	// Branch B descends from G (NOT from C1) with 16 commits at ts 800..815 so Round 1 sends C1 (ts=900) + 15 commits from B,
	// leaving B[0] (ts=800) and G (ts=500) unpopped when Round 1 receives ACK on C1!
	bCur := gCommit
	for i := range 16 {
		bCur = skewClient.objs.putCommitFull(ctx, skewClient.objs.putTreeEntries(ctx), []object.ID{bCur}, 1700000800+int64(i), "B")
	}
	skewUp := transport.DefaultUploadPackOptions()
	skewUp.Format = object.SHA1
	skewUp.Objects = skewSrv.objs
	skewUp.References = skewSrv.refs
	pSkew, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(),
		Wire:   transport.DefaultWireLimits(),
		Mode:   transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: skewUp,
	})
	skewFo := transport.DefaultFetchOptions()
	skewFo.Format = object.SHA1
	skewFo.Objects = skewClient.objs
	skewFo.Persister = skewClient.objs
	skewFo.Negotiator = transport.NegotiationSkipping
	skewFo.LocalTips = []transport.NamedTip{
		{Name: reference.MustNewName("refs/heads/c1"), ID: c1Commit},
		{Name: reference.MustNewName("refs/heads/b"), ID: bCur},
	}
	skewFo.WantIDs = []object.ID{srvTarget}
	skewRes, err := pSkew.Fetch(ctx, skewFo)
	_ = pSkew.Close()
	if err != nil {
		t.Fatalf("skew skipping fetch: %v", err)
	}
	if !slices.Contains(skewRes.SentHaves, gCommit) {
		t.Fatalf("clock-skewed grandparent G (%s) was prematurely marked common via unpopped P! SentHaves=%v", gCommit, skewRes.SentHaves)
	}

	// 9. Rapid property: Consecutive negotiation emits commits in non-increasing committer-timestamp order for a linear chain!
	rapid.Check(t, func(rt *rapid.T) {
		chainLen := rapid.IntRange(2, 12).Draw(rt, "chainLen")
		localS := newServingTestRepo(object.SHA1)
		chain := buildLinearCommitChain(ctx, localS.objs, chainLen, 1700050000, "r")
		pRapid, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
			Bounds:         transport.DefaultCarrierBounds(),
			Wire:           transport.DefaultWireLimits(),
			Mode:           transport.ConversationStateless,
			OfferedVersion: transport.ProtocolV2,
			UploadPack:     upOpts,
		})
		if err != nil {
			rt.Fatalf("InMemoryDialer: %v", err)
		}
		fo := transport.DefaultFetchOptions()
		fo.Format = object.SHA1
		fo.Objects = localS.objs
		fo.Persister = localS.objs
		fo.Negotiator = transport.NegotiationConsecutive
		fo.LocalTips = []transport.NamedTip{{Name: reference.MustNewName("refs/heads/r"), ID: chain[chainLen-1]}}
		fo.WantIDs = []object.ID{srvAhead}
		fr, err := pRapid.Fetch(ctx, fo)
		_ = pRapid.Close()
		if err != nil {
			rt.Fatalf("Fetch: %v", err)
		}
		if len(fr.SentHaves) != chainLen {
			rt.Fatalf("SentHaves len = %d, want %d", len(fr.SentHaves), chainLen)
		}
		for i := range chainLen {
			if fr.SentHaves[i] != chain[chainLen-1-i] {
				rt.Fatalf("SentHaves[%d] = %s, want %s", i, fr.SentHaves[i], chain[chainLen-1-i])
			}
		}
	})
}

type linkWalkingPersister struct {
	*servingMemObjectStore
}

func (p linkWalkingPersister) Persist(ctx context.Context, objs ...object.Object) error {
	for _, o := range objs {
		if cm, ok := o.(object.Commit); ok {
			if _, err := cm.Parents(ctx); err != nil {
				return err
			}
		}
	}
	return p.servingMemObjectStore.Persist(ctx, objs...)
}

func TestPromoteFetchQuarantineIncrementalUnionLinkResolution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := newServingTestRepo(object.SHA1)
	chain := buildLinearCommitChain(ctx, src.objs, 2, 1700060000, "inc")
	c1, c2 := chain[0], chain[1]

	// Seed destination with c1 (and its tree/blob) ONLY in baseObjects, so an
	// incremental local fetch of c2 stages c2 without re-staging c1.
	dst := newServingTestRepo(object.SHA1)
	c1Obj, err := src.objs.Object(ctx, c1)
	if err != nil {
		t.Fatal(err)
	}
	c1Raw, err := object.ReadAll(ctx, c1Obj)
	if err != nil {
		t.Fatal(err)
	}
	c1Tree, err := c1Obj.(object.Commit).Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c1TreeRaw, err := object.ReadAll(ctx, c1Tree)
	if err != nil {
		t.Fatal(err)
	}
	ents, err := c1Tree.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range ents {
		bObj, bErr := src.objs.Object(ctx, ent.TargetID())
		if bErr != nil {
			t.Fatal(bErr)
		}
		bRaw, bErr := object.ReadAll(ctx, bObj)
		if bErr != nil {
			t.Fatal(bErr)
		}
		dst.objs.putRaw(ctx, bObj.Kind(), bRaw)
	}
	dst.objs.putRaw(ctx, object.KindTree, c1TreeRaw)
	dst.objs.putRaw(ctx, object.KindCommit, c1Raw)

	lpOpts := transport.DefaultLocalPeerOptions()
	lpOpts.Format = object.SHA1
	lpOpts.Objects = src.objs
	lpOpts.References = src.refs
	peer, err := transport.Local(lpOpts)
	if err != nil {
		t.Fatalf("transport.Local: %v", err)
	}
	defer func() { _ = peer.Close() }()

	pers := linkWalkingPersister{servingMemObjectStore: dst.objs}
	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = dst.objs
	fOpts.Persister = pers
	fOpts.LocalTips = []transport.NamedTip{{Name: reference.MustNewName("refs/heads/main"), ID: c1}}
	fOpts.WantIDs = []object.ID{c2}

	res, err := peer.Fetch(ctx, fOpts)
	if err != nil {
		t.Fatalf("incremental localPeer.Fetch with link-walking Persister: %v", err)
	}
	if !res.ObjectsPublished {
		t.Fatalf("expected ObjectsPublished=true")
	}
	if ok, hErr := dst.objs.Has(ctx, c2); hErr != nil || !ok {
		t.Fatalf("expected c2 in dst store after promotion, got (%v, %v)", ok, hErr)
	}

	// Verify FetchQuarantine.UnionView() unwraps PrefixResolver across the base reader (`stagingBaseAdapter.UnwrapStore`).
	quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format:  object.SHA1,
		Objects: dst.objs,
	})
	if err != nil {
		t.Fatalf("NewFetchQuarantine: %v", err)
	}
	defer func() { _ = quar.Discard() }()
	pr, ok := object.UnwrapAs[object.PrefixResolver](quar.UnionView())
	if !ok || pr == nil {
		t.Fatalf("expected PrefixResolver on FetchQuarantine.UnionView()")
	}
	resolvedC2, err := pr.ResolvePrefix(ctx, c2.String()[:8])
	if err != nil || resolvedC2 != c2 {
		t.Fatalf("UnionView().ResolvePrefix(%q) = (%v, %v), want %v", c2.String()[:8], resolvedC2, err, c2)
	}

	// Standalone quarantine (Objects: nil, Opener: nil) resolves short prefixes over staged objects via UnionView().
	emptyQuar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("OpenFetchQuarantine(Objects: nil): %v", err)
	}
	defer func() { _ = emptyQuar.Discard() }()
	stagedBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("standalone-quarantine-blob\n"))
	if err := emptyQuar.Staging().Persist(ctx, stagedBlob); err != nil {
		t.Fatal(err)
	}
	emptyPR, ok := object.UnwrapAs[object.PrefixResolver](emptyQuar.UnionView())
	if !ok || emptyPR == nil {
		t.Fatalf("expected PrefixResolver on standalone FetchQuarantine.UnionView()")
	}
	resolvedStaged, err := emptyPR.ResolvePrefix(ctx, stagedBlob.ID().String()[:8])
	if err != nil || resolvedStaged != stagedBlob.ID() {
		t.Fatalf("standalone UnionView().ResolvePrefix = (%v, %v), want %v", resolvedStaged, err, stagedBlob.ID())
	}
}

type scannerOnlyObjectReader struct {
	objs map[object.ID]object.Object
}

func (r *scannerOnlyObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := r.objs[id]
	if !ok {
		return nil, object.ErrNotFound
	}
	return obj, nil
}

func (r *scannerOnlyObjectReader) Each(ctx context.Context, fn func(object.ID) error) error {
	for id := range r.objs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

type readerOnlyObjectReader struct {
	objs map[object.ID]object.Object
}

func (r *readerOnlyObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := r.objs[id]
	if !ok {
		return nil, object.ErrNotFound
	}
	return obj, nil
}

type narrowQuarantineStore struct {
	objs map[object.ID]object.Object
}

func (s *narrowQuarantineStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := s.objs[id]
	if !ok {
		return nil, object.ErrNotFound
	}
	return obj, nil
}

func (s *narrowQuarantineStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.objs == nil {
		s.objs = make(map[object.ID]object.Object, len(objs))
	}
	for _, obj := range objs {
		s.objs[obj.ID()] = obj
	}
	return nil
}

func TestOpenFetchQuarantineCustomOpenerCompositeResolvePrefix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-fetch-quarantine",
		"REQ-receive-pack-quarantine",
	)
	ctx := context.Background()

	mkBlob := func(payload string) object.Blob {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(payload)))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}
		return b
	}
	bStage := mkBlob("stage-only-blob")
	bShared := mkBlob("shared-across-layers")
	bBase := mkBlob("base-only-blob")
	bAbsent := mkBlob("absent-everywhere")

	openWithOpener := func(stage transport.QuarantineStore, base object.Reader) (object.PrefixResolver, func()) {
		quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
			Format:  object.SHA1,
			Objects: base,
			Opener: transport.QuarantineOpenerFunc(func(_ context.Context, _ object.Format) (transport.QuarantineSession, error) {
				return transport.QuarantineSession{Store: stage}, nil
			}),
		})
		if err != nil {
			t.Fatalf("OpenFetchQuarantine: %v", err)
		}
		pr, ok := object.UnwrapAs[object.PrefixResolver](quar.UnionView())
		if !ok || pr == nil {
			t.Fatalf("expected PrefixResolver on custom-Opener UnionView()")
		}
		return pr, func() { _ = quar.Discard() }
	}

	// 1. PrefixResolver stage + Scanner-only base + cross-layer deduplication.
	stagePR := newServingMemObjectStore(object.SHA1)
	if err := stagePR.Persist(ctx, bStage, bShared); err != nil {
		t.Fatal(err)
	}
	baseScan := &scannerOnlyObjectReader{
		objs: map[object.ID]object.Object{
			bShared.ID(): bShared,
			bBase.ID():   bBase,
		},
	}
	prScan, closeScan := openWithOpener(stagePR, baseScan)
	defer closeScan()

	// PrefixResolver stage hit:
	stagePfx := bStage.ID().String()[:10]
	if got, err := prScan.ResolvePrefix(ctx, stagePfx); err != nil || got != bStage.ID() {
		t.Fatalf("ResolvePrefix(stage %q) = (%v, %v), want %v", stagePfx, got, err, bStage.ID())
	}
	// Scanner-only base hit:
	basePfx := bBase.ID().String()[:10]
	if got, err := prScan.ResolvePrefix(ctx, basePfx); err != nil || got != bBase.ID() {
		t.Fatalf("ResolvePrefix(scanner base %q) = (%v, %v), want %v", basePfx, got, err, bBase.ID())
	}
	// Cross-layer deduplication on shared object:
	sharedPfx := bShared.ID().String()[:10]
	if got, err := prScan.ResolvePrefix(ctx, sharedPfx); err != nil || got != bShared.ID() {
		t.Fatalf("ResolvePrefix(shared %q) = (%v, %v), want deduplicated %v", sharedPfx, got, err, bShared.ID())
	}

	// 2. Cross-layer AmbiguousPrefixError: find two blobs sharing at least a 1-hex-char prefix, one in stage, one in base.
	var bAmbBase object.Blob
	targetNibble := bStage.ID().String()[:1]
	for i := range 256 {
		cand := mkBlob("amb-cand-" + string(rune('a'+(i%26))) + string(rune('0'+(i/26))))
		if cand.ID() != bStage.ID() && cand.ID().String()[:1] == targetNibble {
			bAmbBase = cand
			break
		}
	}
	if bAmbBase == nil {
		t.Fatal("failed to construct colliding first-nibble blob")
	}
	prAmb, closeAmb := openWithOpener(
		func() transport.QuarantineStore {
			s := newServingMemObjectStore(object.SHA1)
			_ = s.Persist(ctx, bStage)
			return s
		}(),
		&scannerOnlyObjectReader{objs: map[object.ID]object.Object{bAmbBase.ID(): bAmbBase}},
	)
	defer closeAmb()
	_, err := prAmb.ResolvePrefix(ctx, targetNibble)
	var ambErr *object.AmbiguousPrefixError
	if !errors.As(err, &ambErr) || !errors.Is(err, object.ErrAmbiguousPrefix) {
		t.Fatalf("expected AmbiguousPrefixError on cross-layer prefix %q, got %v", targetNibble, err)
	}
	wantCands := []object.ID{bStage.ID(), bAmbBase.ID()}
	object.SortIDs(wantCands)
	if !slices.Equal(ambErr.Candidates, wantCands) {
		t.Fatalf("ambErr.Candidates = %v, want sorted %v", ambErr.Candidates, wantCands)
	}

	// 3. Full-OID Reader-only (narrow stage without PrefixResolver/Scanner/Checker + narrow base Reader-only)
	//    succeeds on 40-char OID and fails with CapabilityUnavailableError on short prefix!
	narrowStage := &narrowQuarantineStore{
		objs: map[object.ID]object.Object{bStage.ID(): bStage},
	}
	narrowBase := &readerOnlyObjectReader{
		objs: map[object.ID]object.Object{bBase.ID(): bBase},
	}
	prNarrow, closeNarrow := openWithOpener(narrowStage, narrowBase)
	defer closeNarrow()

	if got, err := prNarrow.ResolvePrefix(ctx, bStage.ID().String()); err != nil || got != bStage.ID() {
		t.Fatalf("ResolvePrefix(full OID in narrow stage) = (%v, %v), want %v", got, err, bStage.ID())
	}
	if got, err := prNarrow.ResolvePrefix(ctx, bBase.ID().String()); err != nil || got != bBase.ID() {
		t.Fatalf("ResolvePrefix(full OID in narrow base) = (%v, %v), want %v", got, err, bBase.ID())
	}
	if _, err := prNarrow.ResolvePrefix(ctx, bAbsent.ID().String()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ResolvePrefix(absent full OID) = %v, want ErrNotFound", err)
	}
	if _, err := prNarrow.ResolvePrefix(ctx, bStage.ID().String()[:8]); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ResolvePrefix(short prefix on narrow stage) = %v, want ErrCapabilityUnavailable", err)
	}

	// Also verify PrefixResolver stage + narrow Reader-only base still fails on short prefix with CapabilityUnavailableError.
	prMixedNarrow, closeMixedNarrow := openWithOpener(stagePR, narrowBase)
	defer closeMixedNarrow()
	if _, err := prMixedNarrow.ResolvePrefix(ctx, bStage.ID().String()[:8]); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ResolvePrefix(short prefix with narrow Reader-only base) = %v, want ErrCapabilityUnavailable", err)
	}
}

type recordedNegotiator struct {
	inner        transport.Negotiator
	knownCalls   int
	tipCalls     int
	nextCalls    int
	ackCalls     int
	haveSentCall int
}

func (r *recordedNegotiator) KnownCommon(ctx context.Context, cm object.Commit) error {
	r.knownCalls++
	return r.inner.KnownCommon(ctx, cm)
}
func (r *recordedNegotiator) AddTip(ctx context.Context, cm object.Commit) error {
	r.tipCalls++
	return r.inner.AddTip(ctx, cm)
}
func (r *recordedNegotiator) Next(ctx context.Context) (object.ID, bool, error) {
	r.nextCalls++
	return r.inner.Next(ctx)
}
func (r *recordedNegotiator) Ack(ctx context.Context, id object.ID) (bool, bool, error) {
	r.ackCalls++
	return r.inner.Ack(ctx, id)
}
func (r *recordedNegotiator) RecordHaveSent(ctx context.Context, cm object.Commit) error {
	r.haveSentCall++
	return r.inner.RecordHaveSent(ctx, cm)
}

func TestNegotiatorSeamCutoffAndSkippingMerge(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-consecutive",
		"REQ-transport-client-skipping",
		"REQ-transport-client-skipping-merge",
		"REQ-transport-client-have-rhythm",
		"REQ-transport-client-have-v2",
		"REQ-transport-client-have-stop",
		"REQ-transport-client-invalid",
	)

	ctx := context.Background()

	// 1. Build a server repo and a client repo sharing an ancestor + a long unproductive side branch.
	srvRepo := newServingTestRepo(object.SHA1)
	shared := buildLinearCommitChain(ctx, srvRepo.objs, 10, 1700500000, "sh")
	srvTip := srvRepo.objs.putCommitFull(ctx, srvRepo.objs.putTreeEntries(ctx), []object.ID{shared[9]}, 1700501000, "srv")
	srvUnrelated := srvRepo.objs.putCommitFull(ctx, srvRepo.objs.putTreeEntries(ctx), nil, 1700502000, "srv-unrelated")
	srvRepo.refs.putDirect("refs/heads/main", srvTip)
	srvRepo.refs.putDirect("refs/heads/base", shared[5])
	srvRepo.refs.putDirect("refs/heads/unrelated", srvUnrelated)

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srvRepo.objs
	upOpts.References = srvRepo.refs

	makeClientWithSideChain := func(sideLen int) (*servingTestRepo, object.ID) {
		cl := newServingTestRepo(object.SHA1)
		for _, cid := range shared {
			o, _ := srvRepo.objs.Object(ctx, cid)
			raw, _ := object.ReadAll(ctx, o)
			cl.objs.putRaw(ctx, o.Kind(), raw)
			cm := o.(object.Commit)
			tr, _ := cm.Tree(ctx)
			trRaw, _ := object.ReadAll(ctx, tr)
			cl.objs.putRaw(ctx, object.KindTree, trRaw)
			ents, _ := tr.Entries(ctx)
			for _, e := range ents {
				bo, _ := srvRepo.objs.Object(ctx, e.TargetID())
				bRaw, _ := object.ReadAll(ctx, bo)
				cl.objs.putRaw(ctx, object.KindBlob, bRaw)
			}
		}
		// Unrelated side branch with timestamps BELOW shared[5] so shared[5] is ACKed in round 1
		// and all subsequent side-branch haves are unproductive!
		cur := cl.objs.putCommitFull(ctx, cl.objs.putTreeEntries(ctx), nil, 1699000000, "side-0")
		for i := 1; i < sideLen; i++ {
			cur = cl.objs.putCommitFull(ctx, cl.objs.putTreeEntries(ctx), []object.ID{cur}, 1699000000+int64(i)*10, "side")
		}
		return cl, cur
	}

	// 2. Custom NegotiatorFactoryFunc is invoked for KnownCommon, AddTip, Next, Ack, and RecordHaveSent.
	clCustom, sideTip := makeClientWithSideChain(5)
	recNeg := &recordedNegotiator{}
	pCustom, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStateless,
		OfferedVersion: transport.ProtocolV2,
		UploadPack:     upOpts,
	})
	if err != nil {
		t.Fatalf("InMemoryDialer: %v", err)
	}
	customFo := transport.DefaultFetchOptions()
	customFo.Format = object.SHA1
	customFo.Objects = clCustom.objs
	customFo.Persister = clCustom.objs
	customFo.WantIDs = []object.ID{srvTip}
	customFo.LocalTips = []transport.NamedTip{
		{Name: reference.MustNewName("refs/heads/base"), ID: shared[5]},
		{Name: reference.MustNewName("refs/heads/side"), ID: sideTip},
	}
	customFo.UnconditionalTips = []object.ID{shared[0]}
	customFo.Negotiator = transport.NegotiatorFactoryFunc(func(objs object.Reader) transport.Negotiator {
		recNeg.inner = transport.NegotiationConsecutive.NewNegotiator(objs)
		return recNeg
	})
	if _, err := pCustom.Fetch(ctx, customFo); err != nil {
		t.Fatalf("Fetch(custom NegotiatorFactoryFunc): %v", err)
	}
	_ = pCustom.Close()
	if recNeg.knownCalls == 0 || recNeg.tipCalls == 0 || recNeg.nextCalls == 0 || recNeg.ackCalls == 0 || recNeg.haveSentCall == 0 {
		t.Fatalf("expected all Negotiator methods invoked, got %+v", recNeg)
	}

	// 3. Preflight validation rejects typed-nil NegotiatorFactoryFunc, invalid NegotiationAlgorithm,
	//    nil returned Negotiator, and negative MaxUnproductiveHaves for both Fetch and Push.
	for _, tc := range []struct {
		name string
		neg  transport.NegotiatorFactory
		cap  int
	}{
		{"typed-nil-func", transport.NegotiatorFactoryFunc(nil), 256},
		{"unknown-alg", transport.NegotiationAlgorithm(99), 256},
		{"negative-cap", transport.NegotiationConsecutive, -1},
	} {
		badFo := transport.DefaultFetchOptions()
		badFo.Format = object.SHA1
		badFo.Objects = clCustom.objs
		badFo.Persister = clCustom.objs
		badFo.WantIDs = []object.ID{srvTip}
		badFo.Negotiator = tc.neg
		badFo.MaxUnproductiveHaves = tc.cap
		if _, fErr := transport.FetchConversation(ctx, nil, badFo); !errors.Is(fErr, transport.ErrInvalidClientRequest) {
			t.Fatalf("Fetch(%s) err = %v, want ErrInvalidClientRequest", tc.name, fErr)
		}

		badPo := transport.DefaultPushOptions()
		badPo.Format = object.SHA1
		badPo.Objects = clCustom.objs
		badPo.Negotiator = tc.neg
		badPo.MaxUnproductiveHaves = tc.cap
		if _, pErr := transport.PushConversation(ctx, nil, badPo); !errors.Is(pErr, transport.ErrInvalidClientRequest) {
			t.Fatalf("Push(%s) err = %v, want ErrInvalidClientRequest", tc.name, pErr)
		}
	}
	nilRetPeer, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStateless,
		OfferedVersion: transport.ProtocolV2,
		UploadPack:     upOpts,
	})
	nilRetFo := transport.DefaultFetchOptions()
	nilRetFo.Format = object.SHA1
	nilRetFo.Objects = clCustom.objs
	nilRetFo.Persister = clCustom.objs
	nilRetFo.WantIDs = []object.ID{srvTip}
	nilRetFo.Negotiator = transport.NegotiatorFactoryFunc(func(object.Reader) transport.Negotiator { return nil })
	if _, err := nilRetPeer.Fetch(ctx, nilRetFo); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("Fetch(factory returning nil) err = %v, want ErrInvalidClientRequest", err)
	}
	_ = nilRetPeer.Close()

	// 4. Uniform MaxUnproductiveHaves cutoff across v2, stateless v0, and stream v0:
	//    with a 120-commit unproductive side branch and MaxUnproductiveHaves=20, negotiation stops early
	//    (proving replayed common ACKs in v2/stateless v0 do NOT spuriously reset the unproductive counter),
	//    while MaxUnproductiveHaves=0 disables early cutoff and traverses the entire side branch!
	for _, tc := range []struct {
		name string
		ver  transport.ProtocolVersion
		mode transport.ConversationKind
	}{
		{"v2-stateless", transport.ProtocolV2, transport.ConversationStateless},
		{"v0-stateless", transport.ProtocolV0, transport.ConversationStateless},
		{"v0-stream", transport.ProtocolV0, transport.ConversationStream},
	} {
		clCut, cutSide := makeClientWithSideChain(120)
		pCut, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
			Bounds:         transport.DefaultCarrierBounds(),
			Wire:           transport.DefaultWireLimits(),
			Mode:           tc.mode,
			OfferedVersion: tc.ver,
			UploadPack:     upOpts,
		})
		cutFo := transport.DefaultFetchOptions()
		cutFo.Format = object.SHA1
		cutFo.Objects = clCut.objs
		cutFo.Persister = clCut.objs
		cutFo.WantIDs = []object.ID{srvTip, srvUnrelated}
		cutFo.LocalTips = []transport.NamedTip{
			{Name: reference.MustNewName("refs/heads/base"), ID: shared[5]},
			{Name: reference.MustNewName("refs/heads/side"), ID: cutSide},
		}
		cutFo.MaxUnproductiveHaves = 20
		cutRes, err := pCut.Fetch(ctx, cutFo)
		_ = pCut.Close()
		if err != nil {
			t.Fatalf("[%s] Fetch(MaxUnproductiveHaves=20): %v", tc.name, err)
		}
		if len(cutRes.SentHaves) >= 100 {
			t.Fatalf("[%s] MaxUnproductiveHaves=20 did not stop early: SentHaves=%d", tc.name, len(cutRes.SentHaves))
		}

		clUnlim, unlimSide := makeClientWithSideChain(120)
		pUnlim, _ := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
			Bounds:         transport.DefaultCarrierBounds(),
			Wire:           transport.DefaultWireLimits(),
			Mode:           tc.mode,
			OfferedVersion: tc.ver,
			UploadPack:     upOpts,
		})
		unlimFo := transport.DefaultFetchOptions()
		unlimFo.Format = object.SHA1
		unlimFo.Objects = clUnlim.objs
		unlimFo.Persister = clUnlim.objs
		unlimFo.WantIDs = []object.ID{srvTip, srvUnrelated}
		unlimFo.LocalTips = []transport.NamedTip{
			{Name: reference.MustNewName("refs/heads/base"), ID: shared[5]},
			{Name: reference.MustNewName("refs/heads/side"), ID: unlimSide},
		}
		unlimFo.MaxUnproductiveHaves = 0
		unlimRes, err := pUnlim.Fetch(ctx, unlimFo)
		_ = pUnlim.Close()
		if err != nil {
			t.Fatalf("[%s] Fetch(MaxUnproductiveHaves=0): %v", tc.name, err)
		}
		if len(unlimRes.SentHaves) <= len(cutRes.SentHaves) {
			t.Fatalf("[%s] MaxUnproductiveHaves=0 should traverse further than capped (%d vs %d)", tc.name, len(unlimRes.SentHaves), len(cutRes.SentHaves))
		}
	}

	// 5. Skipping negotiator min-countdown merge on converging fork:
	//    long branch (25 commits, large stride) + short branch (1 commit above shared X)
	//    MUST probe near X rather than inheriting the long branch's large skip!
	mergeStore := newServingMemObjectStore(object.SHA1)
	tr := mergeStore.putTreeEntries(ctx)
	tail := buildLinearCommitChain(ctx, mergeStore, 10, 1700600000, "tail")
	sharedX := tail[9]
	longCur := sharedX
	for i := range 25 {
		longCur = mergeStore.putCommitFull(ctx, tr, []object.ID{longCur}, 1700601000+int64(i)*10, "long")
	}
	shortTip := mergeStore.putCommitFull(ctx, tr, []object.ID{sharedX}, 1700600500, "short")
	skipNeg := transport.NegotiationSkipping.NewNegotiator(mergeStore)
	longObj, _ := mergeStore.Object(ctx, longCur)
	shortObj, _ := mergeStore.Object(ctx, shortTip)
	_ = skipNeg.AddTip(ctx, longObj.(object.Commit))
	_ = skipNeg.AddTip(ctx, shortObj.(object.Commit))
	var emitted []object.ID
	seenEmit := make(map[object.ID]bool)
	for {
		id, ok, err := skipNeg.Next(ctx)
		if err != nil {
			t.Fatalf("skipNeg.Next: %v", err)
		}
		if !ok {
			break
		}
		if seenEmit[id] {
			t.Fatalf("skipping negotiator emitted duplicate %s", id)
		}
		seenEmit[id] = true
		emitted = append(emitted, id)
	}
	if !seenEmit[shortTip] || !seenEmit[tail[0]] {
		t.Fatalf("skipping negotiator failed to emit short tip or root: emitted=%d", len(emitted))
	}
	if !seenEmit[tail[8]] && !seenEmit[sharedX] {
		t.Fatalf("min-skip merge should probe near shared ancestor X (tail[9]/tail[8]), emitted=%v", emitted)
	}

	// 6. Stateless v0 WITHOUT `no-done` MUST terminate cleanly in Round 2 when Round 1 receives
	//    `ACK <id> ready`, MUST replay `UnconditionalTips` on rounds 2+, and MUST NOT reset
	//    `unproductive` on replayed `AckContinue` / `AckReady` packets!
	{
		lim := transport.DefaultWireLimits()
		clNoDone, sideNoDone := makeClientWithSideChain(80)
		// Construct a stateless v0 server advertising `multi_ack_detailed` WITHOUT `no-done`!
		packPayload := buildTestPackBytes(ctx, srvRepo.objs, []object.ID{srvTip}, nil)
		roundNum := 0
		var roundHaveLists [][]object.ID
		var roundDoneFlags []bool
		noDoneHandler := transport.StatelessRoundHandlerFunc(func(rCtx context.Context, advertise bool, r io.Reader, w io.Writer) error {
			pw, err := transport.NewProtocolWriter(w, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "nd", lim)
			if err != nil {
				return err
			}
			if advertise {
				var caps transport.CapabilityList
				caps.Add("multi_ack_detailed")
				caps.Add("side-band-64k")
				return transport.WriteV0Advertisement(rCtx, pw, transport.V0Advertisement{
					Version:      transport.ProtocolV0,
					Service:      transport.ServiceUploadPack,
					Format:       object.SHA1,
					Capabilities: caps,
					Refs:         []transport.AdvertisedRef{{Name: reference.MustNewName("refs/heads/main"), ID: srvTip}},
				}, lim)
			}
			pr, err := transport.NewProtocolReader(r, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "nd-req", lim)
			if err != nil {
				return err
			}
			var caps transport.CapabilityList
			caps.Add("multi_ack_detailed")
			caps.Add("side-band-64k")
			if _, err := transport.ReadV0FetchRequest(rCtx, pr, caps, transport.ConversationStateless, transport.ProtocolV0, object.SHA1, lim); err != nil {
				return err
			}
			batch, err := transport.ReadHaveBatch(rCtx, pr, object.SHA1, transport.ProtocolV0, lim)
			if err != nil {
				return err
			}
			roundNum++
			roundHaveLists = append(roundHaveLists, slices.Clone(batch.Haves))
			roundDoneFlags = append(roundDoneFlags, batch.Done)
			if !batch.Done {
				_ = transport.WriteAckPacket(rCtx, pw, object.SHA1, transport.AckModeDetailed, transport.AckPacket{Kind: transport.AckCommon, ID: shared[5]}, transport.ProtocolV0, lim)
				_ = transport.WriteAckPacket(rCtx, pw, object.SHA1, transport.AckModeDetailed, transport.AckPacket{Kind: transport.AckReady, ID: shared[5]}, transport.ProtocolV0, lim)
				return transport.WriteAckPacket(rCtx, pw, object.SHA1, transport.AckModeDetailed, transport.AckPacket{Kind: transport.AckNAK}, transport.ProtocolV0, lim)
			}
			if err := transport.WriteAckPacket(rCtx, pw, object.SHA1, transport.AckModeDetailed, transport.AckPacket{Kind: transport.AckFinal, ID: shared[5]}, transport.ProtocolV0, lim); err != nil {
				return err
			}
			mux, _ := pktline.NewSidebandMux(pw, pktline.Sideband64k)
			_, _ = mux.WriteBand(rCtx, pktline.BandData, packPayload)
			return pw.WriteFlush(rCtx)
		})
		conv, err := transport.NewInMemoryStateless(ctx, transport.ServiceUploadPack, noDoneHandler)
		if err != nil {
			t.Fatalf("NewInMemoryStateless: %v", err)
		}
		ndFo := transport.DefaultFetchOptions()
		ndFo.Format = object.SHA1
		ndFo.Objects = clNoDone.objs
		ndFo.Persister = clNoDone.objs
		ndFo.WantIDs = []object.ID{srvTip}
		ndFo.LocalTips = []transport.NamedTip{
			{Name: reference.MustNewName("refs/heads/base"), ID: shared[5]},
			{Name: reference.MustNewName("refs/heads/side"), ID: sideNoDone},
		}
		ndFo.UnconditionalTips = []object.ID{shared[0]}
		ndRes, err := transport.FetchConversation(ctx, conv, ndFo)
		_ = conv.Close()
		if err != nil {
			t.Fatalf("FetchConversation(stateless v0 without no-done): %v", err)
		}
		if roundNum != 2 || ndRes.NegotiationRounds != 2 {
			t.Fatalf("expected exactly 2 rounds (Round 1 ready -> Round 2 done), got serverRounds=%d resRounds=%d", roundNum, ndRes.NegotiationRounds)
		}
		if roundDoneFlags[0] || !roundDoneFlags[1] {
			t.Fatalf("expected roundDoneFlags=[false true], got %v", roundDoneFlags)
		}
		// Round 2 MUST replay UnconditionalTips (`shared[0]`) and MUST NOT draw additional negotiator haves!
		if !slices.Contains(roundHaveLists[1], shared[0]) {
			t.Fatalf("Round 2 stateless v0 omitted UnconditionalTips shared[0]: %v", roundHaveLists[1])
		}
		if len(roundHaveLists[1]) > 2 {
			t.Fatalf("Round 2 after ready drew extra negotiator haves instead of sending only commonReplay+uncondIDs: %v", roundHaveLists[1])
		}
	}

	// 6b. Stream v0 `multi_ack` (`AckContinue` replay of an already-common commit) MUST NOT reset `unproductive`,
	//     so `MaxUnproductiveHaves` still stops negotiation early!
	{
		lim := transport.DefaultWireLimits()
		clMulti, sideMulti := makeClientWithSideChain(120)
		packPayload := buildTestPackBytes(ctx, srvRepo.objs, []object.ID{srvTip}, nil)
		clientConv, srvStream := transport.NewInMemoryStream(transport.ServiceUploadPack)
		errCh := make(chan error, 1)
		go func() {
			defer func() { _ = srvStream.Close() }()
			pw, _ := transport.NewProtocolWriter(srvStream.Writer(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "ma-adv", lim)
			pr, _ := transport.NewProtocolReader(srvStream.Reader(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "ma-req", lim)
			var caps transport.CapabilityList
			caps.Add("multi_ack")
			caps.Add("side-band-64k")
			if err := transport.WriteV0Advertisement(ctx, pw, transport.V0Advertisement{
				Version:      transport.ProtocolV0,
				Service:      transport.ServiceUploadPack,
				Format:       object.SHA1,
				Capabilities: caps,
				Refs:         []transport.AdvertisedRef{{Name: reference.MustNewName("refs/heads/main"), ID: srvTip}},
			}, lim); err != nil {
				errCh <- err
				return
			}
			if _, err := transport.ReadV0FetchRequest(ctx, pr, caps, transport.ConversationStream, transport.ProtocolV0, object.SHA1, lim); err != nil {
				errCh <- err
				return
			}
			for {
				batch, err := transport.ReadHaveBatch(ctx, pr, object.SHA1, transport.ProtocolV0, lim)
				if err != nil {
					errCh <- err
					return
				}
				if batch.Done {
					_ = transport.WriteAckPacket(ctx, pw, object.SHA1, transport.AckModeMulti, transport.AckPacket{Kind: transport.AckFinal, ID: shared[5]}, transport.ProtocolV0, lim)
					mux, _ := pktline.NewSidebandMux(pw, pktline.Sideband64k)
					_, _ = mux.WriteBand(ctx, pktline.BandData, packPayload)
					errCh <- pw.WriteFlush(ctx)
					return
				}
				// Repeatedly emit `ACK shared[5] continue` on EVERY flush round to prove replayed AckContinue does NOT reset unproductive!
				_ = transport.WriteAckPacket(ctx, pw, object.SHA1, transport.AckModeMulti, transport.AckPacket{Kind: transport.AckContinue, ID: shared[5]}, transport.ProtocolV0, lim)
				_ = transport.WriteAckPacket(ctx, pw, object.SHA1, transport.AckModeMulti, transport.AckPacket{Kind: transport.AckNAK}, transport.ProtocolV0, lim)
			}
		}()
		maFo := transport.DefaultFetchOptions()
		maFo.Format = object.SHA1
		maFo.Objects = clMulti.objs
		maFo.Persister = clMulti.objs
		maFo.WantIDs = []object.ID{srvTip}
		maFo.LocalTips = []transport.NamedTip{
			{Name: reference.MustNewName("refs/heads/base"), ID: shared[5]},
			{Name: reference.MustNewName("refs/heads/side"), ID: sideMulti},
		}
		maFo.MaxUnproductiveHaves = 20
		maRes, err := transport.FetchConversation(ctx, clientConv, maFo)
		_ = clientConv.Close()
		srvErr := <-errCh
		if err != nil || srvErr != nil {
			t.Fatalf("stream multi_ack replay test failed: client=%v server=%v", err, srvErr)
		}
		if len(maRes.SentHaves) >= 100 {
			t.Fatalf("replayed AckContinue reset unproductive counter: SentHaves=%d", len(maRes.SentHaves))
		}
	}

	// 7. Rapid property: both built-in negotiators emit no duplicate commit IDs across arbitrary DAGs
	//    with clock skew, and suppress all strict ancestors of acknowledged commits on monotonic DAGs
	//    (and direct parents / already-seen ancestors even under clock skew).
	rapid.Check(t, func(rt *rapid.T) {
		nCommits := rapid.IntRange(4, 24).Draw(rt, "nCommits")
		useSkip := rapid.Bool().Draw(rt, "skipping")
		clockSkew := rapid.Bool().Draw(rt, "clockSkew")
		st := newServingMemObjectStore(object.SHA1)
		tID := st.putTreeEntries(ctx)
		ids := make([]object.ID, nCommits)
		parentIdx := make([][]int, nCommits)
		for i := range nCommits {
			var parents []object.ID
			if i > 0 {
				pCount := rapid.IntRange(1, min(2, i)).Draw(rt, "pCount")
				for range pCount {
					pIdx := rapid.IntRange(0, i-1).Draw(rt, "pIdx")
					if !slices.Contains(parents, ids[pIdx]) {
						parents = append(parents, ids[pIdx])
						parentIdx[i] = append(parentIdx[i], pIdx)
					}
				}
			}
			ts := int64(1700700000) + int64(i)*10
			if clockSkew {
				ts = int64(1700700000) + int64(rapid.IntRange(-500, 500).Draw(rt, "tsJitter"))
			}
			ids[i] = st.putCommitFull(ctx, tID, parents, ts, "dag")
		}
		idxByID := make(map[object.ID]int, nCommits)
		for i, id := range ids {
			idxByID[id] = i
		}
		collectStrictAncestors := func(start int) map[object.ID]bool {
			anc := make(map[object.ID]bool)
			stack := slices.Clone(parentIdx[start])
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if anc[ids[cur]] {
					continue
				}
				anc[ids[cur]] = true
				stack = append(stack, parentIdx[cur]...)
			}
			return anc
		}

		alg := transport.NegotiationConsecutive
		if useSkip {
			alg = transport.NegotiationSkipping
		}
		neg := alg.NewNegotiator(st)
		tipObj, _ := st.Object(ctx, ids[nCommits-1])
		if err := neg.AddTip(ctx, tipObj.(object.Commit)); err != nil {
			rt.Fatalf("AddTip: %v", err)
		}
		emittedSet := make(map[object.ID]bool)
		forbidden := make(map[object.ID]bool)
		ackStep := rapid.IntRange(0, nCommits-1).Draw(rt, "ackStep")
		step := 0
		for {
			id, ok, err := neg.Next(ctx)
			if err != nil {
				rt.Fatalf("Next: %v", err)
			}
			if !ok {
				break
			}
			if emittedSet[id] {
				rt.Fatalf("duplicate emission of %s (skip=%v skew=%v)", id, useSkip, clockSkew)
			}
			if forbidden[id] {
				rt.Fatalf("emitted strict ancestor %s after its descendant was ACKed (skip=%v skew=%v)", id, useSkip, clockSkew)
			}
			emittedSet[id] = true
			if step == ackStep {
				wasCommon, recognized, aErr := neg.Ack(ctx, id)
				if aErr != nil || !recognized || wasCommon {
					rt.Fatalf("first Ack(%s) = (wasCommon=%v, recognized=%v, err=%v)", id, wasCommon, recognized, aErr)
				}
				// Second Ack of the same commit must report wasCommon=true!
				wasCommon2, recognized2, aErr2 := neg.Ack(ctx, id)
				if aErr2 != nil || !recognized2 || !wasCommon2 {
					rt.Fatalf("second Ack(%s) = (wasCommon=%v, recognized=%v, err=%v), want wasCommon=true", id, wasCommon2, recognized2, aErr2)
				}
				if !clockSkew {
					for ancID := range collectStrictAncestors(idxByID[id]) {
						forbidden[ancID] = true
					}
				} else {
					for _, pIdx := range parentIdx[idxByID[id]] {
						forbidden[ids[pIdx]] = true
					}
				}
			}
			step++
		}
		if !emittedSet[ids[nCommits-1]] {
			rt.Fatalf("tip commit %s was never emitted", ids[nCommits-1])
		}
	})
}
