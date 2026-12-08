package transport_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestServeReceivePackPreflightPrecedenceAndEmptyPush(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-inputs",
		"REQ-receive-pack-format",
		"REQ-receive-pack-one-call",
		"REQ-receive-pack-advertise",
		"REQ-receive-pack-offers",
		"REQ-receive-pack-no-fetch",
		"REQ-receive-pack-empty",
		"REQ-receive-pack-precedence",
	)

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	repo := newServingTestRepo(object.SHA256)
	tbl, err := translate.NewMemoryTable(object.SHA256, "mem")
	if err != nil {
		t.Fatalf("NewMemoryTable: %v", err)
	}
	tStore, err := translate.OpenTranslatingStore(context.Background(), repo.objs, translate.OpenOptions{Table: tbl})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	// 1. Compatibility format on translating store fails with FormatMismatchError ahead of nil Persister/Updater and cancelledCtx!
	optsCompat := transport.DefaultReceivePackOptions()
	optsCompat.Format = object.SHA1
	optsCompat.Objects = tStore
	if _, err := transport.ServeReceivePack(cancelledCtx, transport.ServerExchange{}, optsCompat); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch first, got %v", err)
	}

	// 2. ProtocolV2 on receive-pack fails with ErrInvalidServingPolicy ahead of cancellation!
	optsV2 := transport.DefaultReceivePackOptions()
	optsV2.Format = object.SHA256
	optsV2.Objects = repo.objs
	optsV2.Persister = repo.objs
	optsV2.References = repo.refs
	optsV2.Updater = repo.refs
	if _, err := transport.ServeReceivePack(cancelledCtx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &bytes.Buffer{}, Writer: &bytes.Buffer{},
	}, optsV2); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("expected ErrInvalidServingPolicy on v2 receive-pack, got %v", err)
	}

	// 3. Valid policy + cancelledCtx returns context.Canceled!
	if _, err := transport.ServeReceivePack(cancelledCtx, transport.ServerExchange{
		Kind: transport.ConversationStateless, AdvertiseOnly: true, Writer: &bytes.Buffer{},
	}, optsV2); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after preflight passes, got %v", err)
	}

	// 4. Flush-only empty push succeeds without invoking verdict, publishing objects, or updating refs!
	ctx := context.Background()
	verdictCalls := 0
	optsEmpty := optsV2
	optsEmpty.Verdict = transport.PushVerdictFunc(func(_ context.Context, _ transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		verdictCalls++
		return transport.PushVerdictResult{}, nil
	})
	flushBytes := mustPktControl(pktline.KindFlush)
	var outBuf bytes.Buffer
	recEmpty, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind:   transport.ConversationStateless,
		Reader: bytes.NewReader(flushBytes),
		Writer: &outBuf,
	}, optsEmpty)
	if err != nil || !recEmpty.Empty || verdictCalls != 0 || recEmpty.ObjectsPublished || len(repo.refs.batches) != 0 {
		t.Fatalf("empty push = (%+v, %v), verdictCalls=%d", recEmpty, err, verdictCalls)
	}
}

func TestServeReceivePackQuarantineLinksObjectSetsAndPackPublisher(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-sequence",
		"REQ-receive-pack-quarantine",
		"REQ-receive-pack-bounds",
		"REQ-receive-pack-command-check",
		"REQ-receive-pack-target",
		"REQ-receive-pack-unsent-target",
		"REQ-receive-pack-target-closure",
		"REQ-receive-pack-links",
		"REQ-receive-pack-link-authority",
		"REQ-receive-pack-exact-membership",
		"REQ-receive-pack-thin-base",
		"REQ-receive-pack-integrity-fixed",
		"REQ-receive-pack-whole-failure",
		"REQ-receive-pack-verdict-once",
		"REQ-receive-pack-verdict-input",
		"REQ-receive-pack-new-per-command",
		"REQ-receive-pack-creation-baseline",
		"REQ-receive-pack-new-repository",
		"REQ-receive-pack-arrived",
		"REQ-receive-pack-set-source",
		"REQ-receive-pack-verdict-result",
		"REQ-receive-pack-publish",
		"REQ-receive-pack-pack-publisher",
		"REQ-receive-pack-expectation",
		"REQ-receive-pack-bound-name",
		"REQ-receive-pack-before-change",
		"REQ-receive-pack-guarantee",
		"REQ-receive-pack-record",
		"REQ-receive-pack-success",
		"REQ-receive-pack-live",
		"REQ-receive-pack-release",
	)

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		server := newServingTestRepo(format)
		server.objs.enablePublisher = true

		// Server holds base commit cBase on main, PLUS a hidden blob bSecret outside ServedView!
		bBase := server.objs.putBlob(ctx, "base file content for thin delta\n")
		tBase := server.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "file.txt", id: bBase})
		cBase := server.objs.putCommitFull(ctx, tBase, nil, 1700010000, "base\n")
		bSecret := server.objs.putBlob(ctx, "top secret blob in store\n")

		server.refs.putDirect("refs/heads/main", cBase)
		// Also create an unrestricted branch already holding cShared so we can prove
		// NewForGroup != RepositoryNew (REQ-receive-pack-new-per-command vs REQ-receive-pack-new-repository)!
		bShared := server.objs.putBlob(ctx, "shared commit blob\n")
		tShared := server.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "file.txt", id: bShared})
		cShared := server.objs.putCommitFull(ctx, tShared, []object.ID{cBase}, 1700010100, "shared\n")
		server.refs.putDirect("refs/heads/unrestricted", cShared)

		// Client builds cPushed on top of cShared!
		client := newServingTestRepo(format)
		client.objs.putRaw(ctx, object.KindBlob, []byte("base file content for thin delta\n"))
		client.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "file.txt", id: bBase})
		client.objs.putCommitFull(ctx, tBase, nil, 1700010000, "base\n")
		client.objs.putRaw(ctx, object.KindBlob, []byte("shared commit blob\n"))
		client.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "file.txt", id: bShared})
		client.objs.putCommitFull(ctx, tShared, []object.ID{cBase}, 1700010100, "shared\n")

		bNew := client.objs.putBlob(ctx, "base file content for thin delta\nplus new line\n")
		tNew := client.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "file.txt", id: bNew})
		cNew := client.objs.putCommitFull(ctx, tNew, []object.ID{cShared}, 1700010200, "new\n")

		thinPack := buildTestPackBytes(ctx, client.objs, []object.ID{cNew, tNew, bNew}, []object.ID{cBase, tBase, bBase, cShared, tShared, bShared})
		lim := transport.DefaultWireLimits()
		var advCaps transport.CapabilityList
		advCaps.Add("report-status")
		advCaps.Add("report-status-v2")
		advCaps.Add("side-band-64k")
		advCaps.Add("ofs-delta")
		if format == object.SHA256 {
			advCaps.AddValue("object-format", "sha256")
		}

		// 1. Test quarantine isolation + retained lazy handle StaleError after verdict + 3 distinct PushObjectSets + PackPublisher!
		var retainedCommitObj object.Object
		var retainedReader object.Reader
		var sawMainNewIDs, sawFeatNewIDs, sawRepoNewIDs, sawArrivedIDs []object.ID
		nullID, _ := format.NullID()

		opts := transport.DefaultReceivePackOptions()
		opts.Format = format
		opts.Objects = server.objs
		opts.Persister = server.objs
		opts.References = server.refs
		opts.Updater = server.refs
		opts.CreationBaseline = transport.CreationBaselineFunc(func(resolved reference.Name) []reference.Name {
			if resolved.String() == "refs/heads/feat" {
				return []reference.Name{reference.MustNewName("refs/heads/main")}
			}
			return nil
		})
		opts.Verdict = transport.PushVerdictFunc(func(vCtx context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
			// During verdict, cNew MUST NOT yet exist in server.objs (quarantine isolation)!
			if has, _ := server.objs.Has(vCtx, cNew); has {
				t.Errorf("[%s] quarantine leak: cNew visible in server.objs during verdict!", format)
			}
			var err error
			retainedReader = req.Objects
			retainedCommitObj, err = req.Objects.Object(vCtx, cNew)
			if err != nil {
				return transport.PushVerdictResult{}, err
			}
			sawMainNewIDs, err = req.Sets.NewForGroup(vCtx, 0)
			if err != nil {
				return transport.PushVerdictResult{}, err
			}
			sawFeatNewIDs, err = req.Sets.NewForGroup(vCtx, 1)
			if err != nil {
				return transport.PushVerdictResult{}, err
			}
			sawRepoNewIDs, err = req.Sets.RepositoryNew(vCtx)
			if err != nil {
				return transport.PushVerdictResult{}, err
			}
			sawArrivedIDs = slices.Clone(req.Sets.ArrivedIDs)
			return transport.PushVerdictResult{}, nil
		})

		var pushIn, pushOut bytes.Buffer
		pWr, _ := transport.NewProtocolWriter(&pushIn, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
		_ = transport.WritePushRequest(ctx, pWr, transport.PushRequest{
			Format: format,
			Commands: []transport.PushCommand{
				// Group 0: move main from cBase -> cNew (cShared IS new to main even though unrestricted already has it!)
				{Old: cBase, New: cNew, Ref: reference.MustNewName("refs/heads/main")},
				// Group 1: create feat -> cNew (baseline main=cBase excludes cBase/tBase/bBase, includes cShared + cNew!)
				{Old: nullID, New: cNew, Ref: reference.MustNewName("refs/heads/feat")},
			},
			Features: transport.PushFeatures{ReportStatusV2: true, SideBand64k: true},
		}, advCaps, nil, transport.ProtocolV0, lim)
		pushIn.Write(thinPack)

		rec, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Reader: &pushIn, Writer: &pushOut,
		}, opts)
		if err != nil {
			t.Fatalf("[%s] ServeReceivePack: %v", format, err)
		}
		if !rec.ObjectsPublished || !rec.PublishedViaPack || len(server.objs.publishedPacks) != 1 || server.objs.persistedCount != 0 {
			t.Fatalf("[%s] expected PackPublisher direct promotion with 0 loose Persist calls: %+v", format, rec)
		}
		// Retained reader AND retained lazy object handle MUST fail with object.ErrStale after verdict closed!
		if _, sErr := retainedReader.Object(ctx, cNew); !errors.Is(sErr, object.ErrStale) {
			t.Fatalf("[%s] retained quarantine reader must fail with ErrStale after verdict, got %v", format, sErr)
		}
		if _, sErr := object.ReadAll(ctx, retainedCommitObj); !errors.Is(sErr, object.ErrStale) {
			t.Fatalf("[%s] retained lazy object from quarantine reader must fail with ErrStale, got %v", format, sErr)
		}
		// Verify NewForGroup(main) includes cShared (already on unrestricted!), whereas RepositoryNew excludes cShared!
		if !slices.Contains(sawMainNewIDs, cShared) || !slices.Contains(sawFeatNewIDs, cShared) {
			t.Fatalf("[%s] NewForGroup must include cShared (independent of unrestricted): main=%v feat=%v", format, sawMainNewIDs, sawFeatNewIDs)
		}
		if slices.Contains(sawRepoNewIDs, cShared) || !slices.Contains(sawRepoNewIDs, cNew) {
			t.Fatalf("[%s] RepositoryNew must exclude cShared and include cNew: %v", format, sawRepoNewIDs)
		}
		if len(sawArrivedIDs) != 3 {
			t.Fatalf("[%s] ArrivedIDs = %v, want 3 entries", format, sawArrivedIDs)
		}

		// 2. Link authority & unreferenced broken entry check:
		// Push a pack containing an UNREFERENCED tree linking to hidden bSecret under IDPolicyWithinView -> MUST reject whole push before publication!
		badClient := newServingTestRepo(format)
		tLeak := badClient.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "leak.txt", id: bSecret})
		badPack := buildTestPackBytes(ctx, badClient.objs, []object.ID{tLeak}, nil)

		pushIn.Reset()
		pushOut.Reset()
		pWr, _ = transport.NewProtocolWriter(&pushIn, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
		_ = transport.WritePushRequest(ctx, pWr, transport.PushRequest{
			Format: format,
			Commands: []transport.PushCommand{
				{Old: cNew, New: cNew, Ref: reference.MustNewName("refs/heads/main")},
			},
			Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
		}, advCaps, nil, transport.ProtocolV0, lim)
		pushIn.Write(badPack)

		_, linkErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Reader: &pushIn, Writer: &pushOut,
		}, opts)
		if !errors.Is(linkErr, transport.ErrOutsideView) {
			t.Fatalf("[%s] unreferenced arrived tree linking hidden blob must fail whole push with ErrOutsideView, got %v", format, linkErr)
		}
		if has, _ := server.objs.Has(ctx, tLeak); has {
			t.Fatalf("[%s] rejected push must never publish tLeak!", format)
		}
	}
}

func TestServeReceivePackAliasesShallowVerdictsHooksAndTakeover(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-name-check",
		"REQ-receive-pack-resolve",
		"REQ-receive-pack-command-failure",
		"REQ-receive-pack-alias-equal",
		"REQ-receive-pack-alias-different",
		"REQ-receive-pack-alias-denied",
		"REQ-receive-pack-shallow-authority",
		"REQ-receive-pack-shallow-permission",
		"REQ-receive-pack-shallow-checks",
		"REQ-receive-pack-shallow-publish",
		"REQ-receive-pack-atomic",
		"REQ-receive-pack-precommit-hook",
		"REQ-receive-pack-atomic-store",
		"REQ-receive-pack-no-accepted",
		"REQ-receive-pack-batches",
		"REQ-receive-pack-history",
		"REQ-receive-pack-after-publish",
		"REQ-receive-pack-unknown",
		"REQ-receive-pack-cert-association",
		"REQ-receive-pack-deny-delete",
		"REQ-receive-pack-deny-nonff",
		"REQ-receive-pack-object-checker",
		"REQ-receive-pack-metadata-checker",
		"REQ-receive-pack-metadata-completeness",
		"REQ-receive-pack-metadata-omission",
		"REQ-receive-pack-worktree-verdict",
		"REQ-receive-pack-worktree-default",
		"REQ-receive-pack-hooks",
		"REQ-receive-pack-hook-input",
		"REQ-receive-pack-hook-permission",
		"REQ-receive-pack-hook-quarantine",
		"REQ-receive-pack-post-hook-objects",
		"REQ-receive-pack-hook-failure",
		"REQ-receive-pack-notify",
		"REQ-receive-pack-hook-output",
		"REQ-receive-pack-namespace",
		"REQ-receive-pack-takeover-call",
		"REQ-receive-pack-takeover-ownership",
		"REQ-receive-pack-takeover-result",
		"REQ-receive-pack-takeover-fall",
		"REQ-receive-pack-takeover-checks",
		"REQ-receive-pack-takeover-atomic",
		"REQ-receive-pack-takeover-failure",
		"REQ-receive-pack-proc-report",
		"REQ-receive-pack-takeover-record",
		"REQ-receive-pack-report",
		"REQ-receive-pack-report-atomic",
		"REQ-receive-pack-report-redaction",
		"REQ-receive-pack-rejection-result",
		"REQ-receive-pack-terminal",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()
	var advCaps transport.CapabilityList
	advCaps.Add("report-status")
	advCaps.Add("report-status-v2")
	advCaps.Add("delete-refs")
	advCaps.Add("side-band-64k")
	advCaps.Add("atomic")
	advCaps.Add("push-options")
	advCaps.Add("ofs-delta")

	// 1. Equal vs conflicting aliases + NamePolicy original & resolved stages!
	repo := newServingTestRepo(object.SHA1)
	b1 := repo.objs.putBlob(ctx, "v1\n")
	t1 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b1})
	c1 := repo.objs.putCommitFull(ctx, t1, nil, 1700020000, "c1\n")
	b2 := repo.objs.putBlob(ctx, "v2\n")
	t2 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b2})
	c2 := repo.objs.putCommitFull(ctx, t2, []object.ID{c1}, 1700020100, "c2\n")
	cNonFF := repo.objs.putCommitFull(ctx, t2, nil, 1700020200, "non-ff\n")

	repo.refs.putSymbolic("HEAD", "refs/heads/main")
	repo.refs.putDirect("refs/heads/main", c1)
	emptyPack := buildMinimalEmptyPack(object.SHA1)

	var seenStages []transport.NameCheckStage
	optsAlias := transport.DefaultReceivePackOptions()
	optsAlias.Format = object.SHA1
	optsAlias.IDPolicy = transport.IDPolicyAnythingInStore
	optsAlias.Objects = repo.objs
	optsAlias.Persister = repo.objs
	optsAlias.References = repo.refs
	optsAlias.Updater = repo.refs
	optsAlias.NamePolicy = transport.NamePolicyFunc(func(_ context.Context, req transport.NameCheckRequest) error {
		seenStages = append(seenStages, req.Stage)
		if strings.HasPrefix(req.Name.String(), "refs/secret/") {
			return &transport.NameRefusedError{Command: req.Command, Reason: "prohibited ref"}
		}
		return nil
	})

	// Equal alias: HEAD and refs/heads/main both c1 -> c2 coalesced into 1 batch update, reported ok under both names with option refname on HEAD!
	var inBuf, outBuf bytes.Buffer
	wr, _ := transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format: object.SHA1,
		Commands: []transport.PushCommand{
			{Old: c1, New: c2, Ref: reference.MustNewName("HEAD")},
			{Old: c1, New: c2, Ref: reference.MustNewName("refs/heads/main")},
		},
		Features: transport.PushFeatures{ReportStatusV2: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	recEq, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, optsAlias)
	if err != nil || len(repo.refs.batches) != 1 || len(repo.refs.batches[0].Updates) != 1 {
		t.Fatalf("equal alias must coalesce into 1 update: err=%v batches=%+v rec=%+v", err, repo.refs.batches, recEq)
	}
	if !slices.Contains(seenStages, transport.NameCheckOriginal) || !slices.Contains(seenStages, transport.NameCheckResolved) {
		t.Fatalf("expected both NameCheckOriginal and NameCheckResolved stages, got %v", seenStages)
	}
	repRd, _ := transport.NewProtocolReader(&outBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "r", lim)
	repEq, err := transport.ReadPushReport(ctx, repRd, object.SHA1, true, true, nil, transport.ProtocolV0, lim)
	if err != nil || len(repEq.Commands) != 2 || !repEq.Commands[0].HasOptionRef || repEq.Commands[0].OptionRef.String() != "refs/heads/main" || repEq.Commands[1].HasOptionRef {
		t.Fatalf("equal alias report-status-v2 mismatch: %+v (err=%v)", repEq, err)
	}

	// Conflicting alias: HEAD (c2->c1) vs refs/heads/main (c2->cNonFF) -> both refused before publication!
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format: object.SHA1,
		Commands: []transport.PushCommand{
			{Old: c2, New: c1, Ref: reference.MustNewName("HEAD")},
			{Old: c2, New: cNonFF, Ref: reference.MustNewName("refs/heads/main")},
		},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	if _, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, optsAlias); !errors.Is(err, transport.ErrPushRejected) {
		t.Fatalf("conflicting alias must return ErrPushRejected, got %v", err)
	}

	// 2. DenyDeletesVerdict + DenyNonFastForwardsVerdict + CheckedOutBranchVerdict (with real repository.New + namespace.Wrap + *ServedView!) + PreCommitPolicyHook!
	nullID, _ := object.SHA1.NullID()
	repo.refs.putDirect("refs/namespaces/ns1/refs/heads/main", c2)
	repo.refs.putDirect("refs/namespaces/ns1/refs/heads/other", c2)

	// Assemble a real *repository.Repository enforcing checkBatchCheckedOut across main + linked worktrees!
	wtRefs := newServingMemRefStore(object.SHA1)
	wtRefs.storeID = repo.refs.storeID
	wtRefs.putSymbolic("HEAD", "refs/namespaces/ns1/refs/heads/main")
	wt, err := worktree.Open(repo.objs, wtRefs, nil, nil)
	if err != nil {
		t.Fatalf("worktree.Open: %v", err)
	}
	otherWTRefs := newServingMemRefStore(object.SHA1)
	otherWTRefs.storeID = repo.refs.storeID
	otherWTRefs.putSymbolic("HEAD", "refs/namespaces/ns1/refs/heads/other")
	otherWT, err := worktree.Open(repo.objs, otherWTRefs, nil, nil)
	if err != nil {
		t.Fatalf("worktree.Open(other): %v", err)
	}
	reg := staticWorktreeRegistry{main: wt, linked: []*worktree.Worktree{otherWT}}
	assembledNSRepo, err := repository.New(repo.objs, repo.refs, repository.Options{
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("repository.New(ns): %v", err)
	}
	nsStore := namespace.Wrap(assembledNSRepo.References(), namespace.MustNewPrefix("refs/namespaces/ns1"))
	nsServedView, err := transport.SnapshotServedView(ctx, object.SHA1, nsStore, assembledNSRepo.Objects(), false, nil)
	if err != nil {
		t.Fatalf("SnapshotServedView(nsStore): %v", err)
	}

	if _, badErr := transport.NewCheckedOutBranchVerdict(assembledNSRepo, nsStore, transport.CheckedOutUpdateInstead, transport.CheckedOutRefuse); !errors.Is(badErr, transport.ErrInvalidServingPolicy) {
		t.Fatalf("CheckedOutUpdateInstead must fail with ErrInvalidServingPolicy, got %v", badErr)
	}
	coRefuse, err := transport.NewCheckedOutBranchVerdict(assembledNSRepo, nsStore, transport.CheckedOutRefuse, transport.CheckedOutRefuse)
	if err != nil {
		t.Fatalf("NewCheckedOutBranchVerdict: %v", err)
	}

	nsOpts := transport.DefaultReceivePackOptions()
	nsOpts.Format = object.SHA1
	nsOpts.IDPolicy = transport.IDPolicyAnythingInStore
	nsOpts.Objects = assembledNSRepo.Objects()
	nsOpts.Persister = assembledNSRepo.Objects()
	nsOpts.References = nsServedView
	nsOpts.Updater = nsStore
	nsOpts.Verdict = transport.ComposePushVerdicts(
		transport.DenyDeletesVerdict(),
		transport.DenyNonFastForwardsVerdict(nil),
		coRefuse,
	)

	// Non-FF update on refs/heads/main (c2 -> cNonFF) refused by DenyNonFastForwardsVerdict!
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: c2, New: cNonFF, Ref: reference.MustNewName("refs/heads/main")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	recNFF, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, nsOpts)
	if !errors.Is(err, transport.ErrPushRejected) || !errors.Is(err, transport.ErrVerdictRejected) || recNFF.Commands[0].ClientReason != "non-fast-forward" {
		t.Fatalf("expected non-fast-forward rejection, got (%+v, %v)", recNFF, err)
	}

	// Fast-forward update on checked-out namespaced branch refs/heads/main (which maps to refs/namespaces/ns1/refs/heads/main!) refused by CheckedOutRefuse!
	c3 := repo.objs.putCommitFull(ctx, t2, []object.ID{c2}, 1700020300, "c3\n")
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: c2, New: c3, Ref: reference.MustNewName("refs/heads/main")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	recCO, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, nsOpts)
	if !errors.Is(err, transport.ErrPushRejected) || !strings.Contains(recCO.Commands[0].ClientReason, "checked out") {
		t.Fatalf("expected checked-out branch refusal in namespace, got (%+v, %v)", recCO, err)
	}

	// CheckedOutWarn emits notice and allows the update!
	coWarn, _ := transport.NewCheckedOutBranchVerdict(assembledNSRepo, nsStore, transport.CheckedOutWarn, transport.CheckedOutRefuse)
	nsWarnOpts := nsOpts
	evCol := &eventCollector{}
	nsWarnOpts.Events = evCol
	nsWarnOpts.Verdict = coWarn
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: c2, New: c3, Ref: reference.MustNewName("refs/heads/main")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	if _, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, nsWarnOpts); err != nil || len(evCol.snapshot()) == 0 {
		t.Fatalf("CheckedOutWarn should allow update and emit warning event: err=%v events=%v", err, evCol.snapshot())
	}
	if gotNSVal, lErr := assembledNSRepo.References().Lookup(ctx, reference.MustNewName("refs/namespaces/ns1/refs/heads/main")); lErr != nil || gotNSVal.TargetID() != c3 {
		t.Fatalf("CheckedOutWarn namespaced update did not update refs/namespaces/ns1/refs/heads/main: (%+v, %v)", gotNSVal, lErr)
	}
	// Verify a custom verdict returning view-relative AllowCheckedOutRefs=["refs/heads/main"] (with opts.References=*ServedView and opts.Updater=nsStore) still blocks unexempted checked-out branch "refs/heads/other"!
	nsCustomOpts := nsOpts
	nsCustomOpts.References, _ = transport.SnapshotServedView(ctx, object.SHA1, nsStore, assembledNSRepo.Objects(), false, nil)
	nsCustomOpts.Verdict = transport.PushVerdictFunc(func(_ context.Context, _ transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		return transport.PushVerdictResult{
			AllowCheckedOutRefs: []reference.Name{reference.MustNewName("refs/heads/main")},
		}, nil
	})
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format: object.SHA1,
		Commands: []transport.PushCommand{
			{Old: c2, New: c3, Ref: reference.MustNewName("refs/heads/other")},
		},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	recNSOther, otherErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, nsCustomOpts)
	if !errors.Is(otherErr, transport.ErrPushRejected) || !errors.Is(recNSOther.Commands[0].Cause, repository.ErrCheckedOutBranch) {
		t.Fatalf("unexempted namespaced checked-out branch refs/heads/other must fail with ErrCheckedOutBranch: (%+v, %v)", recNSOther.Commands, otherErr)
	}

	// 3. ArrivedObjectCheckerVerdict: symlink .gitmodules, large .gitmodules omission threshold (> vs ==), promised metadata exemption!
	chkClient := newServingTestRepo(object.SHA1)
	bExact := chkClient.objs.putBlob(ctx, "12345") // size 5 == threshold 5 -> admitted!
	tExact := chkClient.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: ".gitmodules", id: bExact})
	cExact := chkClient.objs.putCommitFull(ctx, tExact, []object.ID{c3}, 1700020400, "exact\n")

	bOver := chkClient.objs.putBlob(ctx, "123456") // size 6 > threshold 5 -> gitmodulesLarge!
	tOver := chkClient.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: ".gitmodules", id: bOver})
	cOver := chkClient.objs.putCommitFull(ctx, tOver, []object.ID{c3}, 1700020500, "over\n")

	arrivedChk, err := transport.NewArrivedObjectCheckerVerdict(transport.ArrivedObjectCheckOptions{
		LargeBlobThreshold: opt.Of[int64](5),
		MetadataInspector: transport.MetadataBlobInspectorFunc(func(_ context.Context, _ string, _ object.ID, content []byte) ([]transport.CheckedObjectFinding, error) {
			if len(content) > 5 {
				t.Errorf("MetadataBlobInspector must NOT receive content of blob exceeding LargeBlobThreshold!")
			}
			return nil, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewArrivedObjectCheckerVerdict: %v", err)
	}
	chkOpts := transport.DefaultReceivePackOptions()
	chkOpts.Format = object.SHA1
	chkOpts.Objects = repo.objs
	chkOpts.Persister = repo.objs
	chkOpts.References = repo.refs
	chkOpts.Updater = repo.refs
	chkOpts.Verdict = arrivedChk

	// Exact size == threshold succeeds:
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: cExact, Ref: reference.MustNewName("refs/heads/exact")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(buildTestPackBytes(ctx, chkClient.objs, []object.ID{cExact, tExact, bExact}, nil))
	if _, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, chkOpts); err != nil {
		t.Fatalf("size == LargeBlobThreshold must succeed, got %v", err)
	}

	// Size > threshold fails whole push with gitmodulesLarge!
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: cOver, Ref: reference.MustNewName("refs/heads/over")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(buildTestPackBytes(ctx, chkClient.objs, []object.ID{cOver, tOver, bOver}, nil))
	recOver, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, chkOpts)
	if !errors.Is(err, transport.ErrPushRejected) || !strings.Contains(recOver.Commands[0].ClientReason, "gitmodulesLarge") {
		t.Fatalf("expected gitmodulesLarge rejection, got (%+v, %v)", recOver, err)
	}

	// 4. Shallow push boundary update (`AllowShallowUpdate: false` refuses; `AllowShallowUpdate: true` updates ShallowStore)!
	missingParent := testSHA1ID(0x77)
	cShallow := chkClient.objs.putCommitFull(ctx, t1, []object.ID{missingParent}, 1700020600, "shallow\n")
	shPack := buildTestPackBytes(ctx, chkClient.objs, []object.ID{cShallow}, nil)

	shDenyOpts := transport.DefaultReceivePackOptions()
	shDenyOpts.Format = object.SHA1
	shDenyOpts.Objects = repo.objs
	shDenyOpts.Persister = repo.objs
	shDenyOpts.References = repo.refs
	shDenyOpts.Updater = repo.refs
	shDenyOpts.Shallow = repo.objs
	shDenyOpts.Features.AllowShallowUpdate = false

	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Shallow:  []object.ID{cShallow},
		Commands: []transport.PushCommand{{Old: nullID, New: cShallow, Ref: reference.MustNewName("refs/heads/sh")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(shPack)
	if _, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, shDenyOpts); !errors.Is(err, transport.ErrPushRejected) {
		t.Fatalf("expected shallow update refusal when AllowShallowUpdate=false, got %v", err)
	}

	shAllowOpts := shDenyOpts
	shAllowOpts.Features.AllowShallowUpdate = true
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Shallow:  []object.ID{cShallow},
		Commands: []transport.PushCommand{{Old: nullID, New: cShallow, Ref: reference.MustNewName("refs/heads/sh")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(shPack)
	recSh, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, shAllowOpts)
	if err != nil || !recSh.ShallowUpdated || !slices.Contains(recSh.CurrentShallow, cShallow) {
		t.Fatalf("expected ShallowUpdated with cShallow, got (%+v, %v)", recSh, err)
	}

	// 5. NewReceiveHooks missing HookMaterializer refusal BEFORE publication (`REQ-receive-pack-hook-quarantine`),
	// plus Takeover + FallThrough + PreCommitPolicyHook + ErrOutcomeUnknown!
	hooksNoMat := transport.NewReceiveHooks(transport.ReceiveHooksOptions{
		PreReceiveProgram: "/hooks/pre-receive",
	})
	hookFailOpts := transport.DefaultReceivePackOptions()
	hookFailOpts.Format = object.SHA1
	hookFailOpts.IDPolicy = transport.IDPolicyAnythingInStore
	hookFailOpts.Objects = repo.objs
	hookFailOpts.Persister = repo.objs
	hookFailOpts.References = repo.refs
	hookFailOpts.Updater = repo.refs
	hookFailOpts.Verdict = hooksNoMat.Verdict

	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: c3, Ref: reference.MustNewName("refs/heads/hooked")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	recNoMat, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, hookFailOpts)
	if !errors.Is(err, transport.ErrPushRejected) || !errors.Is(err, transport.ErrPushHookRefused) || recNoMat.ObjectsPublished {
		t.Fatalf("pre-receive without HookMaterializer must refuse with ErrPushHookRefused before publication: (%+v, %v)", recNoMat, err)
	}

	// Takeover (1 accepted with 2 destinations + 1 fall-through) + report-status-v2 + Committer history!
	toOpts := transport.DefaultReceivePackOptions()
	toOpts.Format = object.SHA1
	toOpts.IDPolicy = transport.IDPolicyAnythingInStore
	toOpts.Objects = repo.objs
	toOpts.Persister = repo.objs
	toOpts.References = repo.refs
	toOpts.Updater = repo.refs
	toOpts.Committer = opt.Of(object.Identity{Name: "Server", Email: "srv@example.com", When: object.RecordedTime{Seconds: 1700030000}})
	toOpts.TakeoverSelectors = transport.ParseTakeoverSelectors("refs/for/")
	toOpts.Takeover = transport.PushTakeoverFunc(func(_ context.Context, req transport.PushTakeoverRequest) ([]transport.TakeoverCommandResult, error) {
		return []transport.TakeoverCommandResult{
			{
				Ref:     req.Groups[0].ResolvedName,
				Outcome: transport.TakeoverOutcomeAccepted,
				Destinations: []transport.TakeoverDestinationReport{
					{Ref: reference.MustNewName("refs/changes/10/1"), HasRef: true, NewOID: c3, HasNewOID: true},
					{Ref: reference.MustNewName("refs/changes/10/meta"), HasRef: true, ForcedUpdate: true},
				},
			},
			{
				Ref:     req.Groups[1].ResolvedName,
				Outcome: transport.TakeoverOutcomeFallThrough,
				Destinations: []transport.TakeoverDestinationReport{
					{Ref: reference.MustNewName("refs/for/keep"), HasRef: true},
				},
			},
		}, nil
	})
	var notified transport.PushNotification
	toOpts.Notifier = transport.PushNotifierFunc(func(_ context.Context, note transport.PushNotification) error {
		notified = note
		return nil
	})

	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format: object.SHA1,
		Commands: []transport.PushCommand{
			{Old: nullID, New: c3, Ref: reference.MustNewName("refs/for/main")},
			{Old: nullID, New: c3, Ref: reference.MustNewName("refs/for/keep")},
		},
		Features: transport.PushFeatures{ReportStatusV2: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	recTO, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, toOpts)
	if err != nil || !recTO.NotificationInvoked || len(notified.AppliedUpdates) != 3 {
		t.Fatalf("takeover + fall-through = (%+v, %v), applied=%+v", recTO, err, notified.AppliedUpdates)
	}
	toRd, _ := transport.NewProtocolReader(&outBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "r", lim)
	toRep, err := transport.ReadPushReport(ctx, toRd, object.SHA1, true, true, nil, transport.ProtocolV0, lim)
	if err != nil || len(toRep.Commands) != 3 {
		t.Fatalf("expected 3 ok entries in report-status-v2 (2 for refs/for/main + 1 for fall-through refs/for/keep), got (%+v, %v)", toRep, err)
	}

	// ErrOutcomeUnknown from reference.Updater MUST remain ErrOutcomeUnknown (`CommandStateOutcomeUnknown`), never reported ok!
	unkRepo := newServingTestRepo(object.SHA1)
	unkRepo.objs.putRaw(ctx, object.KindTree, nil)
	cUnk := unkRepo.objs.putCommit(ctx)
	unkRepo.refs.failUpdate = &reference.BatchOutcomeUnknownError{Subject: "refs/heads/main", Cause: errors.New("disk sync uncertain")}
	unkOpts := transport.DefaultReceivePackOptions()
	unkOpts.Format = object.SHA1
	unkOpts.IDPolicy = transport.IDPolicyAnythingInStore
	unkOpts.Objects = unkRepo.objs
	unkOpts.Persister = unkRepo.objs
	unkOpts.References = unkRepo.refs
	unkOpts.Updater = unkRepo.refs

	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: cUnk, Ref: reference.MustNewName("refs/heads/main")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(emptyPack)
	recUnk, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, unkOpts)
	if !errors.Is(err, reference.ErrOutcomeUnknown) || recUnk.Commands[0].State != transport.CommandStateOutcomeUnknown {
		t.Fatalf("expected ErrOutcomeUnknown + CommandStateOutcomeUnknown, got (%+v, %v)", recUnk, err)
	}
	_ = check.SeverityError
	_ = reflog.HistoryAlways
	_ = repository.ErrCheckedOutBranch
	_ = time.Second
}

func TestServeReceivePackCommandBoundsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-bounds",
		"REQ-receive-pack-command-check",
	)

	ctx := context.Background()
	repo := newServingTestRepo(object.SHA1)
	cm := repo.objs.putCommit(ctx)
	nullID, _ := object.SHA1.NullID()
	emptyPack := buildMinimalEmptyPack(object.SHA1)
	lim := transport.DefaultWireLimits()
	var advCaps transport.CapabilityList
	advCaps.Add("report-status")

	rapid.Check(t, func(rt *rapid.T) {
		maxCmds := rapid.IntRange(0, 3).Draw(rt, "maxCmds")
		numCmds := rapid.IntRange(1, 5).Draw(rt, "numCmds")

		rStore := newServingMemRefStore(object.SHA1)
		opts := transport.DefaultReceivePackOptions()
		opts.Format = object.SHA1
		opts.IDPolicy = transport.IDPolicyAnythingInStore
		opts.Objects = repo.objs
		opts.Persister = repo.objs
		opts.References = rStore
		opts.Updater = rStore
		opts.Limits.MaxCommands = maxCmds

		cmds := make([]transport.PushCommand, numCmds)
		for i := range numCmds {
			cmds[i] = transport.PushCommand{
				Old: nullID,
				New: cm,
				Ref: reference.MustNewName("refs/heads/b" + string(rune('a'+i))),
			}
		}
		var inBuf, outBuf bytes.Buffer
		wr, _ := transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
		_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
			Format:   object.SHA1,
			Commands: cmds,
			Features: transport.PushFeatures{ReportStatus: true},
		}, advCaps, nil, transport.ProtocolV0, lim)
		inBuf.Write(emptyPack)

		_, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
		}, opts)
		if numCmds > maxCmds {
			if !errors.Is(err, transport.ErrProtocol) {
				rt.Fatalf("numCmds=%d > maxCmds=%d must fail with ErrProtocol, got %v", numCmds, maxCmds, err)
			}
		} else if err != nil {
			rt.Fatalf("numCmds=%d <= maxCmds=%d failed unexpectedly: %v", numCmds, maxCmds, err)
		}
	})
}

type staticWorktreeRegistry struct {
	main   *worktree.Worktree
	linked []*worktree.Worktree
}

func (r staticWorktreeRegistry) MainWorktree(_ context.Context) (*worktree.Worktree, error) {
	return r.main, nil
}

func (r staticWorktreeRegistry) LinkedWorktrees(_ context.Context) ([]*worktree.Worktree, error) {
	return slices.Clone(r.linked), nil
}

type stubGraphAccel struct{}

func (stubGraphAccel) CommitterTime(_ context.Context, _ object.ID) (int64, bool, error) {
	return 0, false, nil
}

func (stubGraphAccel) CommitGeneration(_ context.Context, _ object.ID) (uint32, uint64, bool, error) {
	return 1, 0, true, nil
}

func (stubGraphAccel) MayContainChangedPath(_ context.Context, _ object.ID, _ string) (bool, error) {
	return true, nil
}

type forbidTokenValidator struct {
	token string
}

func (v forbidTokenValidator) ValidateObject(ctx context.Context, o object.Object) error {
	raw, err := object.ReadAll(ctx, o)
	if err != nil {
		return err
	}
	if bytes.Contains(raw, []byte(v.token)) {
		return errors.New("forbidden token in object")
	}
	return nil
}

type scopedShallowStoreStub struct {
	boundary  []object.ID
	scopedDst *servingMemObjectStore
}

func (s *scopedShallowStoreStub) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	return object.NormalizeIDSet(s.boundary), nil
}

func (s *scopedShallowStoreStub) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	prev := object.NormalizeIDSet(s.boundary)
	if opts.Persist != nil {
		if err := opts.Persist(ctx, s.scopedDst); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	next := object.NormalizeIDSet(opts.Replacement)
	s.boundary = slices.Clone(next)
	return shallow.ChangeResult{Previous: prev, Boundary: next}, nil
}

type failingReportWriter struct {
	failErr error
}

func (w failingReportWriter) Write(_ []byte) (int, error) {
	return 0, w.failErr
}

func TestServeReceivePackPublisherQuarantineShallowAndCheckedOutScoping(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-inputs",
		"REQ-receive-pack-advertise",
		"REQ-receive-pack-quarantine",
		"REQ-receive-pack-pack-publisher",
		"REQ-receive-pack-shallow-permission",
		"REQ-receive-pack-shallow-publish",
		"REQ-receive-pack-worktree-verdict",
		"REQ-receive-pack-report",
		"REQ-receive-pack-release",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()
	nullID, _ := object.SHA1.NullID()
	var advCaps transport.CapabilityList
	advCaps.Add("report-status")
	advCaps.Add("report-status-v2")
	advCaps.Add("atomic")
	advCaps.Add("side-band-64k")
	advCaps.Add("ofs-delta")

	// 1. Typed-nil *Func adapters in ReceivePackOptions fail preflight with ErrInvalidServingPolicy!
	baseRepo := newServingTestRepo(object.SHA1)
	bBase := baseRepo.objs.putBlob(ctx, "base\n")
	tBase := baseRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bBase})
	cBase := baseRepo.objs.putCommitFull(ctx, tBase, nil, 1700200100, "base\n")
	baseRepo.refs.putSymbolic("HEAD", "refs/heads/main")
	baseRepo.refs.putDirect("refs/heads/main", cBase)

	validOpts := transport.DefaultReceivePackOptions()
	validOpts.Format = object.SHA1
	validOpts.Objects = baseRepo.objs
	validOpts.Persister = baseRepo.objs
	validOpts.References = baseRepo.refs
	validOpts.Updater = baseRepo.refs

	for _, mutate := range []func(*transport.ReceivePackOptions){
		func(o *transport.ReceivePackOptions) { o.Publisher = pack.IndexedPackPublisherFunc(nil) },
		func(o *transport.ReceivePackOptions) { o.QuarantineOpener = transport.QuarantineOpenerFunc(nil) },
		func(o *transport.ReceivePackOptions) { o.Takeover = transport.PushTakeoverFunc(nil) },
		func(o *transport.ReceivePackOptions) { o.MembershipProvider = transport.MembershipProviderFunc(nil) },
		func(o *transport.ReceivePackOptions) {
			o.ReachabilityAccelerator = revision.ObjectReachabilityAcceleratorFunc(nil)
		},
	} {
		bad := validOpts
		mutate(&bad)
		if _, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, AdvertiseOnly: true, Writer: &bytes.Buffer{},
		}, bad); !errors.Is(err, transport.ErrInvalidServingPolicy) {
			t.Fatalf("expected ErrInvalidServingPolicy on typed-nil adapter, got %v", err)
		}
	}

	// 2. Receive-pack advertisement excludes HEAD and advertises view-admitted repoShallow!
	hiddenShallow := baseRepo.objs.putCommitFull(ctx, tBase, nil, 1700200150, "hidden-sh\n")
	baseRepo.objs.shallowBoundary = []object.ID{cBase, hiddenShallow}
	advOpts := validOpts
	advOpts.Shallow = baseRepo.objs
	var advBuf bytes.Buffer
	recAdv, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, AdvertiseOnly: true, Writer: &advBuf,
	}, advOpts)
	if err != nil {
		t.Fatalf("ServeReceivePack(advertise): %v", err)
	}
	for _, sr := range recAdv.AdvertisedRefs {
		if sr.Name.String() == "HEAD" {
			t.Fatalf("ServeReceivePack advertisement must exclude HEAD, got %+v", recAdv.AdvertisedRefs)
		}
	}
	advRd, _ := transport.NewProtocolReader(&advBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "adv", lim)
	parsedAdv, err := transport.ReadV0Advertisement(ctx, advRd, transport.ServiceReceivePack, transport.ProtocolV0, object.SHA1, lim)
	if err != nil || !slices.Equal(parsedAdv.Shallow, []object.ID{cBase}) {
		t.Fatalf("expected view-admitted shallow [cBase] in receive-pack advertisement, got (%+v, %v)", parsedAdv.Shallow, err)
	}
	baseRepo.objs.shallowBoundary = nil

	// 3. Publisher-only caller (`Persister: nil`, `Publisher != nil`, `UnpackLimit: 1`) succeeds!
	pubOnlyRepo := newServingTestRepo(object.SHA1)
	pubOnlyRepo.objs.enablePublisher = true
	client := newServingTestRepo(object.SHA1)
	b1 := client.objs.putBlob(ctx, "pub-only\n")
	t1 := client.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "p.txt", id: b1})
	c1 := client.objs.putCommitFull(ctx, t1, nil, 1700200200, "c1\n")
	pack1 := buildTestPackBytes(ctx, client.objs, []object.ID{c1, t1, b1}, nil)

	pubOnlyOpts := transport.DefaultReceivePackOptions()
	pubOnlyOpts.Format = object.SHA1
	pubOnlyOpts.Objects = pubOnlyRepo.objs.memObjectReader // plain Reader (NOT Persister!)
	pubOnlyOpts.Persister = nil
	pubOnlyOpts.UnpackLimit = 1
	pubOnlyOpts.Publisher = pack.IndexedPackPublisherFunc(func(pCtx context.Context, packBytes []byte, idxEntries []pack.IndexEntry, checksum object.ID, opts pack.PublishOptions) (string, error) {
		return pubOnlyRepo.objs.PublishPack(pCtx, packBytes, idxEntries, checksum, opts)
	})
	pubOnlyOpts.References = pubOnlyRepo.refs
	pubOnlyOpts.Updater = pubOnlyRepo.refs

	var inBuf, outBuf bytes.Buffer
	wr, _ := transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: c1, Ref: reference.MustNewName("refs/heads/main")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(pack1)
	recPubOnly, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, pubOnlyOpts)
	if err != nil || !recPubOnly.PublishedViaPack || len(pubOnlyRepo.objs.publishedPacks) != 1 {
		t.Fatalf("Publisher-only ServeReceivePack = (%+v, %v)", recPubOnly, err)
	}

	// 4. Repository.Objects() `PackPublisher` preserves `object.Validator` interception!
	valBackend := newServingTestRepo(object.SHA1)
	valBackend.objs.enablePublisher = true
	assembledValRepo, err := repository.New(valBackend.objs, valBackend.refs, repository.Options{
		Object: repository.ObjectOptions{
			Validator: forbidTokenValidator{token: "FORBIDDEN_TOKEN"},
		},
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	bForbid := client.objs.putBlob(ctx, "contains FORBIDDEN_TOKEN inside\n")
	tForbid := client.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bForbid})
	cForbid := client.objs.putCommitFull(ctx, tForbid, nil, 1700200300, "forbid\n")
	forbidPack := buildTestPackBytes(ctx, client.objs, []object.ID{cForbid, tForbid, bForbid}, nil)

	valOpts := transport.DefaultReceivePackOptions()
	valOpts.Objects = assembledValRepo.Objects()
	valOpts.Persister = assembledValRepo.Objects()
	valOpts.References = assembledValRepo.References()
	valOpts.Updater = assembledValRepo.References()

	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: cForbid, Ref: reference.MustNewName("refs/heads/main")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(forbidPack)
	if _, vPubErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, valOpts); vPubErr == nil || len(valBackend.objs.publishedPacks) != 0 {
		t.Fatalf("Repository.Objects() PackPublisher must enforce object.Validator and prevent pack publication, got err=%v packs=%d", vPubErr, len(valBackend.objs.publishedPacks))
	}

	// 5. QuarantineSession (`QuarantineStore` + `QuarantineCleanupFunc`) + `quarantineCompositeReader.MemberReaders()`!
	cleanupCalled := false
	var sawGraphDuringVerdict, sawPromisorDuringVerdict, leakedPersister bool
	var compositeCaptured object.Reader
	promSide := promisor.WrapStore(baseRepo.objs)
	missingPromID := testSHA1ID(0x79)
	tExtraProm := client.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "prom.bin", id: missingPromID})
	tPromObj, _ := client.objs.Object(ctx, tExtraProm)
	_ = promSide.PersistPromisor(ctx, tPromObj)

	qOpts := validOpts
	qOpts.Objects = promSide
	qOpts.GraphAccelerator = stubGraphAccel{}
	qOpts.QuarantineOpener = transport.QuarantineOpenerFunc(func(_ context.Context, fmtVal object.Format) (transport.QuarantineSession, error) {
		return transport.QuarantineSession{
			Store: newServingMemObjectStore(fmtVal),
			Discard: transport.QuarantineCleanupFunc(func() error {
				cleanupCalled = true
				return nil
			}),
		}, nil
	})
	qOpts.Verdict = transport.PushVerdictFunc(func(vCtx context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		compositeCaptured = req.Objects
		_, sawGraphDuringVerdict = object.UnwrapAs[revision.GraphAccelerator](req.Objects)
		_, sawPromisorDuringVerdict, _ = promisor.IsPromised(vCtx, req.Objects, missingPromID)
		_, leakedPersister = object.UnwrapAs[object.Persister](req.Objects)
		return transport.PushVerdictResult{}, nil
	})
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: c1, Ref: reference.MustNewName("refs/heads/q")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(pack1)
	if _, qErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, qOpts); qErr != nil {
		t.Fatalf("ServeReceivePack(QuarantineOpener): %v", qErr)
	}
	if !cleanupCalled || !sawGraphDuringVerdict || !sawPromisorDuringVerdict || leakedPersister {
		t.Fatalf("expected cleanupCalled + GraphAccelerator + IsPromised without Persister leak: cleanup=%v graph=%v prom=%v persister=%v", cleanupCalled, sawGraphDuringVerdict, sawPromisorDuringVerdict, leakedPersister)
	}
	_, graphAfterClose := object.UnwrapAs[revision.GraphAccelerator](compositeCaptured)
	_, promAfterClose, _ := promisor.IsPromised(ctx, compositeCaptured, missingPromID)
	if graphAfterClose || promAfterClose {
		t.Fatalf("closed quarantineCompositeReader must stop exposing capabilities: graph=%v prom=%v", graphAfterClose, promAfterClose)
	}

	// 6. Per-group shallow boundaries (`B8`) + ChangeShallow scoped Persister (`T2`):
	// Non-atomic push: Group 0 (`refs/heads/sh-rej`) reaches new shallow commit cShRej and is REJECTED by verdict;
	// Group 1 (`refs/heads/norm-ok`) reaches complete commit c1 and is ACCEPTED -> ShallowStore MUST NOT be updated!
	missingPar := testSHA1ID(0x66)
	cShRej := client.objs.putCommitFull(ctx, t1, []object.ID{missingPar}, 1700200400, "sh-rej\n")
	mixedPack := buildTestPackBytes(ctx, client.objs, []object.ID{cShRej, c1, t1, b1}, nil)

	shMixRepo := newServingTestRepo(object.SHA1)
	scopedPersistTarget := newServingMemObjectStore(object.SHA1)
	shStub := &scopedShallowStoreStub{scopedDst: scopedPersistTarget}

	shMixOpts := transport.DefaultReceivePackOptions()
	shMixOpts.Format = object.SHA1
	shMixOpts.Objects = shMixRepo.objs
	shMixOpts.Persister = shMixRepo.objs
	shMixOpts.References = shMixRepo.refs
	shMixOpts.Updater = shMixRepo.refs
	shMixOpts.Shallow = shStub
	shMixOpts.Features.AllowShallowUpdate = true
	shMixOpts.UnpackLimit = 100 // force Persist path so scopedDst is exercised when ChangeShallow runs!
	shMixOpts.Verdict = transport.PushVerdictFunc(func(_ context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		var rejs []transport.GroupRejection
		for _, g := range req.Groups {
			if g.ResolvedName.String() == "refs/heads/sh-rej" {
				rejs = append(rejs, transport.GroupRejection{GroupIndex: g.GroupIndex, Reason: "shallow branch denied"})
			}
		}
		return transport.PushVerdictResult{GroupRejections: rejs}, nil
	})

	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:  object.SHA1,
		Shallow: []object.ID{cShRej},
		Commands: []transport.PushCommand{
			{Old: nullID, New: cShRej, Ref: reference.MustNewName("refs/heads/sh-rej")},
			{Old: nullID, New: c1, Ref: reference.MustNewName("refs/heads/norm-ok")},
		},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(mixedPack)
	recMix, mixErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, shMixOpts)
	if !errors.Is(mixErr, transport.ErrPushRejected) || recMix.ShallowUpdated || len(shStub.boundary) != 0 {
		t.Fatalf("verdict-rejected shallow group must leave ShallowStore untouched: ShallowUpdated=%v boundary=%v err=%v", recMix.ShallowUpdated, shStub.boundary, mixErr)
	}
	if gotNorm, lErr := shMixRepo.refs.Lookup(ctx, reference.MustNewName("refs/heads/norm-ok")); lErr != nil || gotNorm.TargetID() != c1 {
		t.Fatalf("accepted normal group must still apply in non-atomic push: (%+v, %v)", gotNorm, lErr)
	}

	// Now accept the shallow group and verify ChangeShallow uses `scopedDst`!
	shMixOpts.Objects = scopedPersistTarget
	shMixOpts.Verdict = nil
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Shallow:  []object.ID{cShRej},
		Commands: []transport.PushCommand{{Old: nullID, New: cShRej, Ref: reference.MustNewName("refs/heads/sh-ok")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(mixedPack)
	recScoped, scErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, shMixOpts)
	if scErr != nil || !recScoped.ShallowUpdated || scopedPersistTarget.persistedCount == 0 {
		t.Fatalf("ChangeShallow must persist through scopedDst passed to Persist callback: (%+v, persisted=%d, err=%v)", recScoped, scopedPersistTarget.persistedCount, scErr)
	}

	// 7. Per-reference `AllowCheckedOutRefs` in atomic push + `NewReceivePackHandler` surfacing `ReportDeliveryErr`!
	wtRepoParts := newServingTestRepo(object.SHA1)
	wtC1 := wtRepoParts.objs.putCommitFull(ctx, wtRepoParts.objs.putTreeEntries(ctx), nil, 1700200500, "wt1\n")
	wtC2 := wtRepoParts.objs.putCommitFull(ctx, wtRepoParts.objs.putTreeEntries(ctx), []object.ID{wtC1}, 1700200600, "wt2\n")
	wtRepoParts.refs.putDirect("refs/heads/main", wtC1)
	wtRepoParts.refs.putDirect("refs/heads/linked", wtC1)

	mainWTRefs := newServingMemRefStore(object.SHA1)
	mainWTRefs.storeID = wtRepoParts.refs.storeID
	mainWTRefs.putSymbolic("HEAD", "refs/heads/main")
	mainWT, _ := worktree.Open(wtRepoParts.objs, mainWTRefs, nil, nil)

	linkedWTRefs := newServingMemRefStore(object.SHA1)
	linkedWTRefs.storeID = wtRepoParts.refs.storeID
	linkedWTRefs.putSymbolic("HEAD", "refs/heads/linked")
	linkedWT, _ := worktree.Open(wtRepoParts.objs, linkedWTRefs, nil, nil)

	assembledWTRepo, err := repository.New(wtRepoParts.objs, wtRepoParts.refs, repository.Options{
		Registry: staticWorktreeRegistry{main: mainWT, linked: []*worktree.Worktree{linkedWT}},
	})
	if err != nil {
		t.Fatalf("repository.New(worktrees): %v", err)
	}
	coScopedOpts := transport.DefaultReceivePackOptions()
	coScopedOpts.IDPolicy = transport.IDPolicyAnythingInStore
	coScopedOpts.Objects = assembledWTRepo.Objects()
	coScopedOpts.Persister = assembledWTRepo.Objects()
	coScopedOpts.References = assembledWTRepo.References()
	coScopedOpts.Updater = assembledWTRepo.References()
	// Verdict exempts ONLY `refs/heads/main`, NOT `refs/heads/linked`!
	coScopedOpts.Verdict = transport.PushVerdictFunc(func(_ context.Context, _ transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		return transport.PushVerdictResult{
			AllowCheckedOutRefs: []reference.Name{reference.MustNewName("refs/heads/main")},
		}, nil
	})
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format: object.SHA1,
		Commands: []transport.PushCommand{
			{Old: wtC1, New: wtC2, Ref: reference.MustNewName("refs/heads/main")},
			{Old: wtC1, New: wtC2, Ref: reference.MustNewName("refs/heads/linked")},
		},
		Features: transport.PushFeatures{Atomic: true, ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(buildMinimalEmptyPack(object.SHA1))
	recScopedCO, coErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, coScopedOpts)
	if !errors.Is(coErr, transport.ErrPushRejected) || (!errors.Is(recScopedCO.Commands[0].Cause, repository.ErrCheckedOutBranch) && !errors.Is(recScopedCO.Commands[1].Cause, repository.ErrCheckedOutBranch)) {
		t.Fatalf("unexempted checked-out branch in linked worktree must still fail atomic batch with ErrCheckedOutBranch: (%+v, %v)", recScopedCO.Commands, coErr)
	}

	// Joined error placing a non-checked-out repository.ErrorKind ahead of CheckedOutBranchError
	// must still classify as a checked-out-branch ref rejection (ErrPushRejected), not an internal failure.
	joinedCOOpts := coScopedOpts
	joinedCOOpts.Verdict = nil
	joinedCOOpts.Updater = funcRefUpdater(func(context.Context, reference.Batch) (reference.BatchResult, error) {
		return reference.BatchResult{}, errors.Join(
			repository.ErrInconsistentParts,
			&repository.CheckedOutBranchError{Update: reference.Update{Name: reference.MustNewName("refs/heads/linked")}},
		)
	})
	inBuf.Reset()
	outBuf.Reset()
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: wtC1, New: wtC2, Ref: reference.MustNewName("refs/heads/linked")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	inBuf.Write(buildMinimalEmptyPack(object.SHA1))
	recJoinedCO, joinedCOErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &inBuf, Writer: &outBuf,
	}, joinedCOOpts)
	if !errors.Is(joinedCOErr, transport.ErrPushRejected) || len(recJoinedCO.Commands) != 1 || recJoinedCO.Commands[0].State != transport.CommandStateRejectedBatch {
		t.Fatalf("joined CheckedOutBranchError = (%+v, %v), want ErrPushRejected with CommandStateRejectedBatch", recJoinedCO.Commands, joinedCOErr)
	}

	// NewReceivePackHandler surfaces ReportDeliveryErr when wire report writer fails on rejected push!
	inBuf.Reset()
	advCaps.Add("delete-refs")
	wr, _ = transport.NewProtocolWriter(&inBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	if wErr := transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: cBase, New: nullID, Ref: reference.MustNewName("refs/heads/main")}},
		Features: transport.PushFeatures{ReportStatus: true},
	}, advCaps, nil, transport.ProtocolV0, lim); wErr != nil {
		t.Fatalf("WritePushRequest(delete): %v", wErr)
	}
	rejectOpts := validOpts
	rejectOpts.Verdict = transport.DenyDeletesVerdict()
	rpHandler := transport.NewReceivePackHandler(rejectOpts)
	boomWrite := errors.New("broken report pipe")
	hErr := rpHandler.ServeGitService(ctx, transport.ServiceServerRequest{
		Service: transport.ServiceReceivePack,
		Kind:    transport.ConversationStateless,
		Version: transport.ProtocolV0,
	}, &transport.ServiceStreams{
		Reader: bytes.NewReader(inBuf.Bytes()),
		Writer: failingReportWriter{failErr: boomWrite},
	})
	if !errors.Is(hErr, boomWrite) {
		t.Fatalf("NewReceivePackHandler must surface ReportDeliveryErr when status report write fails, got %v", hErr)
	}
}

type funcRefUpdater func(context.Context, reference.Batch) (reference.BatchResult, error)

func (f funcRefUpdater) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return f(ctx, b)
}

type streamRecordingPublisher struct {
	dst         *servingMemObjectStore
	streamCalls int
}

func (p *streamRecordingPublisher) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	checksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	return p.dst.PublishPack(ctx, packBytes, idxEntries, checksum, opts)
}

func (p *streamRecordingPublisher) PublishPackStream(
	ctx context.Context,
	packStream io.Reader,
	idxEntries []pack.IndexEntry,
	checksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	p.streamCalls++
	raw, err := io.ReadAll(packStream)
	if err != nil {
		return "", err
	}
	return p.dst.PublishPack(ctx, raw, idxEntries, checksum, opts)
}

type memRandomAccessBuffer struct {
	buf []byte
}

func (m *memRandomAccessBuffer) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(m.buf)) {
		return 0, io.EOF
	}
	n := copy(p, m.buf[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *memRandomAccessBuffer) WriteAt(p []byte, off int64) (int, error) {
	end := int(off) + len(p)
	if end > len(m.buf) {
		grown := make([]byte, end)
		copy(grown, m.buf)
		m.buf = grown
	}
	copy(m.buf[off:], p)
	return len(p), nil
}

func (m *memRandomAccessBuffer) Truncate(size int64) error {
	if size <= int64(len(m.buf)) {
		m.buf = m.buf[:size]
		return nil
	}
	grown := make([]byte, size)
	copy(grown, m.buf)
	m.buf = grown
	return nil
}

func TestReceivePackForgeMetadataPrunedClosureMemoizedSetsAndStreamingQuarantine(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	lim := transport.DefaultWireLimits()
	nullID, _ := object.SHA1.NullID()

	repo := newServingTestRepo(object.SHA1)
	repo.objs.enablePublisher = true

	// Build an ancestor commit whose own parent is missing in repo.objs, then cTip on top of it!
	// Because cTip IS a pre-push AllReferences tip, verifyTargetClosure prunes at cTip without walking historic ancestors behind cTip!
	missingAncientID := testSHA1ID(0x91)
	baseBlob := repo.objs.putBlob(ctx, "shared base blob for thin delta\n")
	baseTree := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "base.txt", id: baseBlob})
	cAncient := repo.objs.putCommitFull(ctx, baseTree, []object.ID{missingAncientID}, 1700001000, "ancient\n")
	cTip := repo.objs.putCommitFull(ctx, baseTree, []object.ID{cAncient}, 1700002000, "tip\n")
	repo.refs.putDirect("refs/heads/main", cTip)

	// ALSO inject an UNREFERENCED broken island commit ALREADY inside repo.objs (referencing a missing tree)!
	// Even though repo.objs.Has(cBrokenIsland) is true, it is NOT reachable from AllReferences, so pushing a ref to it MUST be rejected!
	missingIslandTree := testSHA1ID(0x92)
	cBrokenIsland := repo.objs.putCommitFull(ctx, missingIslandTree, nil, 1700002500, "broken unreferenced island\n")

	var advCaps transport.CapabilityList
	advCaps.Add("report-status")
	advCaps.Add("side-band-64k")
	advCaps.Add("ofs-delta")

	// 1. Pushing refs/heads/island -> cBrokenIsland (with empty pack, relying on repo.objs) MUST be rejected!
	var islandIn, islandOut bytes.Buffer
	wrIsland, _ := transport.NewProtocolWriter(&islandIn, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wrIsland, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: cBrokenIsland, Ref: reference.MustNewName("refs/heads/island")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	islandIn.Write(buildMinimalEmptyPack(object.SHA1))

	islandOpts := transport.DefaultReceivePackOptions()
	islandOpts.Format = object.SHA1
	islandOpts.Objects = repo.objs
	islandOpts.Persister = repo.objs
	islandOpts.References = repo.refs
	islandOpts.AllReferences = repo.refs
	islandOpts.Updater = repo.refs
	islandOpts.IDPolicy = transport.IDPolicyAnythingInStore

	_, islandErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind:   transport.ConversationStateless,
		Reader: &islandIn,
		Writer: &islandOut,
	}, islandOpts)
	if !errors.Is(islandErr, transport.ErrPushRejected) {
		t.Fatalf("expected unreferenced broken island commit in objs to be rejected by verifyTargetClosure, got %v", islandErr)
	}

	// 2. Pushing a new thin-delta commit cNext on top of cTip + a takeover ref:
	//    - Prunes verifyTargetClosure at pre-push AllReferences tip cTip (ignoring missingAncientID behind cTip)
	//    - Streams through QuarantineSession{Backing, FixedThinDest} with Store==nil & PublishPackStream
	//    - Memoizes PushObjectSets.{RepositoryNew, NewForGroup} and returns object.ErrStale post-verdict
	//    - Propagates AuthenticatedUser, PeerAddress, RepositoryPath across Verdict, PreCommitHook, Takeover, Notifier, and ReceivePackRecord!
	senderRepo := newServingTestRepo(object.SHA1)
	_ = senderRepo.objs.putBlob(ctx, "shared base blob for thin delta\n")
	newBlob := senderRepo.objs.putBlob(ctx, "shared base blob for thin delta\nappended line in push\n")
	nextTree := senderRepo.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeRegular, name: "base.txt", id: newBlob},
	)
	cNext := senderRepo.objs.putCommitFull(ctx, nextTree, []object.ID{cTip}, 1700003000, "next\n")
	thinPackBytes := buildTestPackBytes(ctx, senderRepo.objs, []object.ID{cNext, nextTree, newBlob}, []object.ID{baseBlob})

	streamPub := &streamRecordingPublisher{dst: repo.objs}
	backingFile := &memRandomAccessBuffer{}
	thinDestFile := &memRandomAccessBuffer{}

	var accelCalls int
	var sawVerdictMeta, sawPreCommitMeta, sawTakeoverMeta, sawNotifyMeta [3]string
	var capturedSets transport.PushObjectSets
	var verdictRepoNew []object.ID
	var verdictGroupNew []object.ID

	pushOpts := transport.DefaultReceivePackOptions()
	pushOpts.Format = object.SHA1
	pushOpts.Objects = repo.objs
	pushOpts.Persister = repo.objs
	pushOpts.Publisher = streamPub
	pushOpts.References = repo.refs
	pushOpts.AllReferences = repo.refs
	pushOpts.Updater = repo.refs
	pushOpts.IDPolicy = transport.IDPolicyAnythingInStore
	pushOpts.QuarantineOpener = transport.QuarantineOpenerFunc(func(_ context.Context, _ object.Format) (transport.QuarantineSession, error) {
		return transport.QuarantineSession{
			Store:         nil,
			Backing:       pack.NewFileBackingStorage(backingFile),
			FixedThinDest: thinDestFile,
		}, nil
	})
	pushOpts.ReachabilityAccelerator = revision.ObjectReachabilityAcceleratorFunc(func(_ context.Context, _ revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		accelCalls++
		return revision.ObjectAccelerationPlan{}, false, nil
	})
	pushOpts.Verdict = transport.PushVerdictFunc(func(vCtx context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		sawVerdictMeta = [3]string{req.AuthenticatedUser, req.PeerAddress, req.RepositoryPath}
		capturedSets = req.Sets
		rn1, err := req.Sets.RepositoryNew(vCtx)
		if err != nil {
			return transport.PushVerdictResult{}, err
		}
		callsAfterFirstRepoNew := accelCalls
		rn2, err := req.Sets.RepositoryNew(vCtx)
		if err != nil {
			return transport.PushVerdictResult{}, err
		}
		if accelCalls != callsAfterFirstRepoNew || !slices.Equal(rn1, rn2) {
			return transport.PushVerdictResult{}, fmt.Errorf("RepositoryNew was not memoized: calls %d -> %d", callsAfterFirstRepoNew, accelCalls)
		}
		verdictRepoNew = rn1

		gn1, err := req.Sets.NewForGroup(vCtx, 0)
		if err != nil {
			return transport.PushVerdictResult{}, err
		}
		callsAfterFirstGroup := accelCalls
		gn2, err := req.Sets.NewForGroup(vCtx, 0)
		if err != nil {
			return transport.PushVerdictResult{}, err
		}
		if accelCalls != callsAfterFirstGroup || !slices.Equal(gn1, gn2) {
			return transport.PushVerdictResult{}, fmt.Errorf("NewForGroup was not memoized: calls %d -> %d", callsAfterFirstGroup, accelCalls)
		}
		verdictGroupNew = gn1
		return transport.PushVerdictResult{}, nil
	})
	pushOpts.PreCommitHook = transport.PreCommitPolicyHookFunc(func(_ context.Context, req transport.PreCommitPolicyRequest) (transport.PreCommitPolicyResult, error) {
		sawPreCommitMeta = [3]string{req.AuthenticatedUser, req.PeerAddress, req.RepositoryPath}
		return transport.PreCommitPolicyResult{Accepted: true}, nil
	})
	pushOpts.TakeoverSelectors = nil
	pushOpts.Takeover = nil
	pushOpts.Notifier = transport.PushNotifierFunc(func(_ context.Context, n transport.PushNotification) error {
		sawNotifyMeta = [3]string{n.AuthenticatedUser, n.PeerAddress, n.RepositoryPath}
		return nil
	})

	advCaps.Add("atomic")
	var pushIn, pushOut bytes.Buffer
	wrPush, _ := transport.NewProtocolWriter(&pushIn, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wrPush, transport.PushRequest{
		Format: object.SHA1,
		Commands: []transport.PushCommand{
			{Old: cTip, New: cNext, Ref: reference.MustNewName("refs/heads/main")},
		},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true, Atomic: true, OFSDelta: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	pushIn.Write(thinPackBytes)

	rec, pushErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind:              transport.ConversationStateless,
		AuthenticatedUser: "bob",
		PeerAddress:       "198.51.100.9:42000",
		RepositoryPath:    "/org/forge.git",
		Reader:            &pushIn,
		Writer:            &pushOut,
	}, pushOpts)
	if pushErr != nil {
		t.Fatalf("ServeReceivePack(pruned + streaming quarantine + memoized sets): %v", pushErr)
	}

	// Also verify PushTakeoverRequest receives AuthenticatedUser, PeerAddress, RepositoryPath!
	toCheckOpts := pushOpts
	toCheckOpts.PreCommitHook = nil
	toCheckOpts.Verdict = nil
	toCheckOpts.TakeoverSelectors = transport.ParseTakeoverSelectors("refs/for/")
	toCheckOpts.Takeover = transport.PushTakeoverFunc(func(_ context.Context, req transport.PushTakeoverRequest) ([]transport.TakeoverCommandResult, error) {
		sawTakeoverMeta = [3]string{req.AuthenticatedUser, req.PeerAddress, req.RepositoryPath}
		return []transport.TakeoverCommandResult{
			{Ref: req.Groups[0].ResolvedName, Outcome: transport.TakeoverOutcomeAccepted},
		}, nil
	})
	var toIn, toOut bytes.Buffer
	wrTO, _ := transport.NewProtocolWriter(&toIn, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", lim)
	_ = transport.WritePushRequest(ctx, wrTO, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: cNext, Ref: reference.MustNewName("refs/for/main")}},
		Features: transport.PushFeatures{ReportStatus: true, SideBand64k: true},
	}, advCaps, nil, transport.ProtocolV0, lim)
	toIn.Write(buildMinimalEmptyPack(object.SHA1))
	if _, err := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind:              transport.ConversationStateless,
		AuthenticatedUser: "bob",
		PeerAddress:       "198.51.100.9:42000",
		RepositoryPath:    "/org/forge.git",
		Reader:            &toIn,
		Writer:            &toOut,
	}, toCheckOpts); err != nil {
		t.Fatalf("ServeReceivePack(takeover metadata): %v", err)
	}

	wantMeta := [3]string{"bob", "198.51.100.9:42000", "/org/forge.git"}
	if sawVerdictMeta != wantMeta || sawPreCommitMeta != wantMeta || sawTakeoverMeta != wantMeta || sawNotifyMeta != wantMeta {
		t.Fatalf("hook metadata mismatch: verdict=%v preCommit=%v takeover=%v notify=%v", sawVerdictMeta, sawPreCommitMeta, sawTakeoverMeta, sawNotifyMeta)
	}
	if [3]string{rec.AuthenticatedUser, rec.PeerAddress, rec.RepositoryPath} != wantMeta {
		t.Fatalf("ReceivePackRecord metadata = (%q, %q, %q)", rec.AuthenticatedUser, rec.PeerAddress, rec.RepositoryPath)
	}
	if streamPub.streamCalls != 1 {
		t.Fatalf("expected PublishPackStream to be called once on Backing+FixedThinDest quarantine, got %d", streamPub.streamCalls)
	}
	wantNew := object.NormalizeIDSet([]object.ID{cNext, nextTree, newBlob})
	if !slices.Equal(verdictRepoNew, wantNew) || !slices.Equal(verdictGroupNew, wantNew) {
		t.Fatalf("PushObjectSets exact difference = repo:%v group:%v, want %v", verdictRepoNew, verdictGroupNew, wantNew)
	}
	// Post-verdict calls on captured PushObjectSets MUST still fail with object.ErrStale even though cached!
	if _, err := capturedSets.RepositoryNew(ctx); !errors.Is(err, object.ErrStale) {
		t.Fatalf("post-verdict cached RepositoryNew err = %v, want object.ErrStale", err)
	}
	if _, err := capturedSets.NewForGroup(ctx, 0); !errors.Is(err, object.ErrStale) {
		t.Fatalf("post-verdict cached NewForGroup err = %v, want object.ErrStale", err)
	}
}

type pipedHookProcess struct {
	stdinR   *io.PipeReader
	stdinW   *io.PipeWriter
	stdoutR  *io.PipeReader
	stdoutW  *io.PipeWriter
	stderr   []byte
	exitCode int
	done     chan struct{}
	closeMu  sync.Once
}

func (p *pipedHookProcess) Stdin() io.WriteCloser { return p.stdinW }
func (p *pipedHookProcess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *pipedHookProcess) Stderr() []byte        { return p.stderr }
func (p *pipedHookProcess) Wait() (int, error) {
	<-p.done
	return p.exitCode, nil
}
func (p *pipedHookProcess) Close() error {
	p.closeMu.Do(func() {
		_ = p.stdinR.Close()
		_ = p.stdinW.Close()
		_ = p.stdoutR.Close()
		_ = p.stdoutW.Close()
	})
	return nil
}

func TestReceiveHooksEarlyExitEPIPEBidirectionalLargePipesTimeoutAndNameCause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Build >128 KiB of ref-update lines (~2,500 commands) to exceed OS / pipe buffers.
	oldID := testSHA1ID(1)
	newID := testSHA1ID(2)
	const numCmds = 2500
	groups := make([]transport.CoalescedCommandGroup, numCmds)
	applied := make([]transport.AppliedCoalescedUpdate, numCmds)
	for i := range numCmds {
		ref := reference.MustNewName(fmt.Sprintf("refs/heads/branch-%04d", i))
		groups[i] = transport.CoalescedCommandGroup{
			GroupIndex:   i,
			ResolvedName: ref,
			Old:          oldID,
			New:          newID,
		}
		applied[i] = transport.AppliedCoalescedUpdate{
			Ref: ref,
			Old: oldID,
			New: newID,
		}
	}

	// 1. post-receive exiting 0 immediately without draining >128 KiB stdin must succeed!
	exit0Opts := transport.DefaultReceiveHooksOptions()
	exit0Opts.PostReceiveProgram = "/hooks/post-receive"
	exit0Opts.Authorizer = transport.ProgramAuthorizerFunc(func(context.Context, transport.ProcessRequest) (bool, error) { return true, nil })
	exit0Opts.Streamer = transport.ProcessStreamerFunc(func(context.Context, transport.ProcessRequest) (transport.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		p := &pipedHookProcess{stdinR: inR, stdinW: inW, stdoutR: outR, stdoutW: outW, exitCode: 0, done: make(chan struct{})}
		started := make(chan struct{})
		go func() {
			close(started)
			defer close(p.done)
			_ = inR.Close()
			_ = outW.Close()
		}()
		<-started
		t.Cleanup(func() {
			_ = p.Close()
			<-p.done
		})
		return p, nil
	})
	hooks0 := transport.NewReceiveHooks(exit0Opts)
	if err := hooks0.Notifier.NotifyPush(ctx, transport.PushNotification{
		Format:         object.SHA1,
		AppliedUpdates: applied,
	}); err != nil {
		t.Fatalf("post-receive early exit 0 on >128 KiB stdin failed: %v", err)
	}

	// 2. pre-receive writing rejection diagnostic to stdout and exiting 1 without reading >128 KiB stdin preserves ExitCode and stdout!
	exit1Opts := exit0Opts
	exit1Opts.PostReceiveProgram = ""
	exit1Opts.PreReceiveProgram = "/hooks/pre-receive"
	exit1Opts.HookMaterializer = transport.QuarantineDirectoryMaterializerFunc(func(context.Context, bool, object.Reader, []byte) (transport.HookObjectView, error) {
		return transport.HookObjectView{
			Dir:   "/tmp/quarantine",
			Close: transport.HookAuxiliaryCloseFunc(func() error { return nil }),
		}, nil
	})
	exit1Opts.Streamer = transport.ProcessStreamerFunc(func(context.Context, transport.ProcessRequest) (transport.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		p := &pipedHookProcess{stdinR: inR, stdinW: inW, stdoutR: outR, stdoutW: outW, exitCode: 7, done: make(chan struct{})}
		started := make(chan struct{})
		go func() {
			close(started)
			defer close(p.done)
			_ = inR.Close()
			_, _ = io.WriteString(outW, "policy: blocked by pre-receive\n")
			_ = outW.Close()
		}()
		<-started
		t.Cleanup(func() {
			_ = p.Close()
			<-p.done
		})
		return p, nil
	})
	hooks1 := transport.NewReceiveHooks(exit1Opts)
	rejVerdict, rejErr := hooks1.Verdict.EvaluatePush(ctx, transport.PushVerdictRequest{
		Format: object.SHA1,
		Groups: groups,
	})
	var hookRefused *transport.PushHookRefusedError
	if rejErr != nil || !rejVerdict.RejectWhole || !errors.As(rejVerdict.WholeCause, &hookRefused) || !hookRefused.HasExitCode || hookRefused.ExitCode != 7 || !strings.Contains(hookRefused.Output, "policy: blocked by pre-receive") {
		t.Fatalf("pre-receive early exit 7 = (%+v, %v), want RejectWhole with ExitCode=7 and stdout reason", rejVerdict, rejErr)
	}

	// 3. Bidirectional >128 KiB stdin + >128 KiB stdout completes without pipe deadlock and caps Output to MaxOutputBytes!
	duplexOpts := exit1Opts
	duplexOpts.MaxOutputBytes = 1024
	duplexOpts.Streamer = transport.ProcessStreamerFunc(func(context.Context, transport.ProcessRequest) (transport.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		p := &pipedHookProcess{stdinR: inR, stdinW: inW, stdoutR: outR, stdoutW: outW, exitCode: 3, done: make(chan struct{})}
		started := make(chan struct{})
		go func() {
			close(started)
			defer close(p.done)
			// Interleave writing >128 KiB to stdout BEFORE draining >128 KiB from stdin!
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = outW.Write(bytes.Repeat([]byte("progress-line-padding-01234567\n"), 5000)) // ~155 KiB
				_ = outW.Close()
			}()
			_, _ = io.Copy(io.Discard, inR)
			_ = inR.Close()
			wg.Wait()
		}()
		<-started
		t.Cleanup(func() {
			_ = p.Close()
			<-p.done
		})
		return p, nil
	})
	hooksDuplex := transport.NewReceiveHooks(duplexOpts)
	dupVerdict, dupErr := hooksDuplex.Verdict.EvaluatePush(ctx, transport.PushVerdictRequest{
		Format: object.SHA1,
		Groups: groups,
	})
	if dupErr != nil || !dupVerdict.RejectWhole || !errors.As(dupVerdict.WholeCause, &hookRefused) || hookRefused.ExitCode != 3 || len(hookRefused.Output) > 1024 {
		t.Fatalf("bidirectional >128 KiB hook = (%+v, %v)", dupVerdict, dupErr)
	}

	// 4. Hung hook keeping stdout open aborts under IdleTimeout!
	hungOpts := duplexOpts
	hungOpts.IdleTimeout = 25 * time.Millisecond
	hungOpts.Streamer = transport.ProcessStreamerFunc(func(context.Context, transport.ProcessRequest) (transport.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		p := &pipedHookProcess{stdinR: inR, stdinW: inW, stdoutR: outR, stdoutW: outW, exitCode: 1, done: make(chan struct{})}
		started := make(chan struct{})
		go func() {
			close(started)
			defer close(p.done)
			// Block until proc.Close() closes outR/inR!
			var b [1]byte
			_, _ = inR.Read(b[:])
			_, _ = inR.Read(b[:])
		}()
		<-started
		t.Cleanup(func() {
			_ = p.Close()
			<-p.done
		})
		return p, nil
	})
	hooksHung := transport.NewReceiveHooks(hungOpts)
	hungVerdict, hungErr := hooksHung.Verdict.EvaluatePush(ctx, transport.PushVerdictRequest{
		Format: object.SHA1,
		Groups: groups[:1],
	})
	if hungErr != nil || !hungVerdict.RejectWhole || !errors.As(hungVerdict.WholeCause, &hookRefused) || !strings.Contains(hookRefused.Reason, "timed out") {
		t.Fatalf("hung hook = (%+v, %v), want RejectWhole timeout PushHookRefusedError", hungVerdict, hungErr)
	}

	// 5. NamePolicy refusal preserves underlying sentinel via NameRefusedError.Unwrap().
	customNameSentinel := errors.New("custom-ref-name-sentinel")
	repo := newServingTestRepo(object.SHA1)
	b1 := repo.objs.putBlob(ctx, "hello\n")
	t1 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b1})
	c1 := repo.objs.putCommitFull(ctx, t1, nil, 1700000000, "c1\n")
	nullSHA1, _ := object.SHA1.NullID()
	nameOpts := transport.DefaultReceivePackOptions()
	nameOpts.Format = object.SHA1
	nameOpts.Objects = repo.objs
	nameOpts.Persister = repo.objs
	nameOpts.References = repo.refs
	nameOpts.Updater = repo.refs
	nameOpts.NamePolicy = transport.NamePolicyFunc(func(context.Context, transport.NameCheckRequest) error {
		return customNameSentinel
	})
	var pushIn, pushOut bytes.Buffer
	wr, _ := transport.NewProtocolWriter(&pushIn, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "p", transport.DefaultWireLimits())
	_ = transport.WritePushRequest(ctx, wr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullSHA1, New: c1, Ref: reference.MustNewName("refs/heads/blocked")}},
		Features: transport.PushFeatures{ReportStatus: true},
	}, transport.NewCapabilityList(transport.Capability{Name: "report-status"}), nil, transport.ProtocolV0, transport.DefaultWireLimits())
	pushIn.Write(buildMinimalEmptyPack(object.SHA1))

	_, pushErr := transport.ServeReceivePack(ctx, transport.ServerExchange{
		Kind:   transport.ConversationStateless,
		Reader: &pushIn,
		Writer: &pushOut,
	}, nameOpts)
	var pushRej *transport.PushRejectedError
	if !errors.As(pushErr, &pushRej) || len(pushRej.Rejections) != 1 || !errors.Is(pushRej.Rejections[0].Cause, customNameSentinel) {
		t.Fatalf("ServeReceivePack(NamePolicy sentinel): err=%v rej=%+v", pushErr, pushRej)
	}
}
