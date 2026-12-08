package clone_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPopulateInMemoryModesHeadSelectionRevisionFilterAndBundle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clone-populate",
		"REQ-porcelain-clone-selection",
		"REQ-porcelain-clone-revision",
		"REQ-porcelain-clone-head",
		"REQ-porcelain-clone-filter-auto",
		"REQ-porcelain-clone-bundles",
		"REQ-porcelain-clone-shallow-options",
		"REQ-porcelain-clone-config",
		"REQ-porcelain-clone-reject-shallow",
		"REQ-porcelain-clone-data",
		"REQ-porcelain-events",
		"REQ-repository-populate-inputs",
		"REQ-repository-populate-result",
	)

	ctx := context.Background()

	// Target construction & EventSink validation.
	if _, err := clone.ForRepository(nil); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	mem := newMemRepoFixture(t, object.SHA1)
	if _, err := clone.ForWorktree(nil, mem.wt); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil, wt) = %v, want ErrInvalidOptions", err)
	}
	if _, err := clone.ForWorktree(mem.repo, nil); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(repo, nil) = %v, want ErrInvalidOptions", err)
	}
	var nilSink clone.EventSinkFunc
	nilSink.OnEvent(ctx, clone.Event{Kind: clone.EventNotice})
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil ctx panic in EventSinkFunc.OnEvent")
			}
		}()
		var nilCtx context.Context
		nilSink.OnEvent(nilCtx, clone.Event{Kind: clone.EventNotice})
	}()
	if clone.EventKind(0).Valid() || clone.EventKind(0).String() != "unset" || !clone.EventPhaseStart.Valid() {
		t.Fatal("unexpected EventKind enum behavior")
	}

	// Build a rich in-memory source repository with zero `.git` directory or `.gitconfig`.
	src := newMemRepoFixture(t, object.SHA1)
	c1 := src.writeCommit(t, ctx, map[string]string{
		"README.md":     "hello populate\n",
		"sub/nested.go": "package sub\n",
	}, nil, "initial")
	c2 := src.writeCommit(t, ctx, map[string]string{
		"README.md":     "hello v2\n",
		"sub/nested.go": "package sub\n",
	}, []object.Commit{c1}, "second")
	cRel := src.writeCommit(t, ctx, map[string]string{
		"RELEASE.md": "1.0\n",
	}, []object.Commit{c1}, "release")
	cPR := src.writeCommit(t, ctx, map[string]string{
		"PR.md": "pr 42\n",
	}, []object.Commit{c2}, "pr42")
	annTag := src.writeAnnotatedTag(t, ctx, "v1.0", cRel, "tag v1.0\n")

	src.setDirectRef(t, ctx, "refs/heads/main", c2.ID())
	src.setDirectRef(t, ctx, "refs/heads/release", cRel.ID())
	src.setDirectRef(t, ctx, "refs/tags/v1.0", annTag.ID())
	src.setDirectRef(t, ctx, "refs/pull/42/head", cPR.ID())
	src.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	// 1. Ordinary in-memory Populate with Worktree checkout, Events, and ProposedConfig.
	dst1 := newMemRepoFixture(t, object.SHA1)
	tgt1, err := clone.ForWorktree(dst1.repo, dst1.wt)
	if err != nil {
		t.Fatal(err)
	}
	var events []clone.Event
	opts1 := clone.DefaultPopulateOptions()
	opts1.DisplaySourceURL = "https://example.test/org/repo.git"
	opts1.Committer = dst1.committer
	opts1.Events = clone.EventSinkFunc(func(_ context.Context, ev clone.Event) {
		events = append(events, ev)
	})
	res1, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgt1, opts1)
	if err != nil {
		t.Fatalf("Populate(ordinary): %v", err)
	}
	if res1.HeadDetached || res1.HeadUnborn || res1.EmptyRemote {
		t.Fatalf("unexpected HEAD flags: %+v", res1)
	}
	if res1.ProposedConfig.BranchShortName != "main" || res1.ProposedConfig.BranchRemote != "origin" || res1.ProposedConfig.BranchMerge != "refs/heads/main" {
		t.Fatalf("unexpected ProposedConfig: %+v", res1.ProposedConfig)
	}
	rc, err := dst1.ws.Open(ctx, "README.md")
	if err != nil {
		t.Fatalf("checked out README.md missing in TreeWorkspace: %v", err)
	}
	gotBody, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotBody) != "hello v2\n" {
		t.Fatalf("checked out README.md = %q, want %q", gotBody, "hello v2\n")
	}
	if len(events) == 0 {
		t.Fatal("expected phase/transport events to be emitted")
	}

	// 2. Bare & Mirror in-memory Populate (via FromRepository and FromStores).
	dstBare := newMemRepoFixture(t, object.SHA1)
	tgtBare, _ := clone.ForRepository(dstBare.repo)
	optsBare := clone.DefaultPopulateOptions()
	optsBare.DisplaySourceURL = "https://example.test/org/repo.git"
	optsBare.Bare = true
	resBare, err := clone.Populate(ctx, clone.FromRepository(src.repo), tgtBare, optsBare)
	if err != nil {
		t.Fatalf("Populate(bare): %v", err)
	}
	if resBare.Checkout != nil {
		t.Fatal("expected nil Checkout on bare Populate")
	}
	if _, lErr := dstBare.refs.Lookup(ctx, reference.MustNewName("refs/heads/release")); lErr != nil {
		t.Fatalf("expected refs/heads/release in bare Populate: %v", lErr)
	}

	dstMirror := newMemRepoFixture(t, object.SHA1)
	tgtMirror, _ := clone.ForRepository(dstMirror.repo)
	optsMirror := clone.DefaultPopulateOptions()
	optsMirror.DisplaySourceURL = "https://example.test/org/repo.git"
	optsMirror.Mirror = true
	resMirror, err := clone.Populate(ctx, clone.FromStores(src.objs, src.refs), tgtMirror, optsMirror)
	if err != nil {
		t.Fatalf("Populate(mirror): %v", err)
	}
	if !resMirror.ProposedConfig.Mirror {
		t.Fatal("expected ProposedConfig.Mirror == true")
	}
	if _, lErr := dstMirror.refs.Lookup(ctx, reference.MustNewName("refs/pull/42/head")); lErr != nil {
		t.Fatalf("expected refs/pull/42/head in mirror Populate: %v", lErr)
	}

	// 3. Tag `--branch v1.0` and typed `BranchRef` (`refs/tags/v1.0` and `refs/heads/release`)!
	dstTag := newMemRepoFixture(t, object.SHA1)
	tgtTag, _ := clone.ForWorktree(dstTag.repo, dstTag.wt)
	optsTag := clone.DefaultPopulateOptions()
	optsTag.DisplaySourceURL = "https://example.test/org/repo.git"
	optsTag.Branch = "v1.0"
	resTag, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtTag, optsTag)
	if err != nil {
		t.Fatalf("Populate(tag): %v", err)
	}
	if !resTag.HeadDetached || resTag.HeadRef.TargetID() != cRel.ID() {
		t.Fatalf("expected detached HEAD at %s, got detached=%v head=%+v", cRel.ID(), resTag.HeadDetached, resTag.HeadRef)
	}

	dstBrRef := newMemRepoFixture(t, object.SHA1)
	tgtBrRef, _ := clone.ForWorktree(dstBrRef.repo, dstBrRef.wt)
	optsBrRef := clone.DefaultPopulateOptions()
	optsBrRef.BranchRef = reference.MustNewName("refs/heads/release")
	resBrRef, err := clone.Populate(ctx, clone.FromRepository(src.repo), tgtBrRef, optsBrRef)
	if err != nil {
		t.Fatalf("Populate(BranchRef=refs/heads/release): %v", err)
	}
	if resBrRef.HeadDetached || resBrRef.HeadRef.Target().String() != "refs/heads/release" {
		t.Fatalf("Populate(BranchRef) head = %+v, want symbolic refs/heads/release", resBrRef.HeadRef)
	}

	// 4. Target `Revision` (`refs/pull/42/head` and hex OID) and typed `RevisionID` detach HEAD with empty FetchSpecs.
	for _, rev := range []string{"refs/pull/42/head", cPR.ID().String()} {
		dstRev := newMemRepoFixture(t, object.SHA1)
		tgtRev, _ := clone.ForWorktree(dstRev.repo, dstRev.wt)
		optsRev := clone.DefaultPopulateOptions()
		optsRev.DisplaySourceURL = "https://example.test/org/repo.git"
		optsRev.Revision = rev
		resRev, rErr := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtRev, optsRev)
		if rErr != nil {
			t.Fatalf("Populate(Revision=%q): %v", rev, rErr)
		}
		if !resRev.HeadDetached || resRev.HeadRef.TargetID() != cPR.ID() {
			t.Fatalf("Populate(Revision=%q) head = %+v, want detached %s", rev, resRev.HeadRef, cPR.ID())
		}
		if len(resRev.ProposedConfig.FetchSpecs) != 0 || resRev.ProposedConfig.RemoteURL != optsRev.DisplaySourceURL {
			t.Fatalf("expected RemoteURL with empty FetchSpecs for Revision, got %+v", resRev.ProposedConfig)
		}
	}
	dstRevID := newMemRepoFixture(t, object.SHA1)
	tgtRevID, _ := clone.ForWorktree(dstRevID.repo, dstRevID.wt)
	optsRevID := clone.DefaultPopulateOptions()
	optsRevID.RevisionID = cPR.ID()
	resRevID, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtRevID, optsRevID)
	if err != nil {
		t.Fatalf("Populate(RevisionID): %v", err)
	}
	if !resRevID.HeadDetached || resRevID.HeadRef.TargetID() != cPR.ID() {
		t.Fatalf("Populate(RevisionID) head = %+v, want detached %s", resRevID.HeadRef, cPR.ID())
	}

	// 5. FilterSpec "auto" (`--filter=auto` -> `blob:none`) & typed Transfer.Filter & BranchScopeSingle & TagsNone.
	dstFilter := newMemRepoFixture(t, object.SHA1)
	tgtFilter, _ := clone.ForRepository(dstFilter.repo)
	optsFilter := clone.DefaultPopulateOptions()
	optsFilter.DisplaySourceURL = "https://example.test/org/repo.git"
	optsFilter.Transfer.FilterSpec = "auto"
	optsFilter.BranchScope = clone.BranchScopeSingle
	optsFilter.TagMode = settings.TagsNone
	optsFilter.NoCheckout = true
	resFilter, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtFilter, optsFilter)
	if err != nil {
		t.Fatalf("Populate(FilterSpec=auto): %v", err)
	}
	if !resFilter.ProposedConfig.Promisor || resFilter.ProposedConfig.PartialCloneFilter != "auto" || resFilter.ProposedConfig.TagMode != settings.TagsNone {
		t.Fatalf("unexpected FilterSpec=auto ProposedConfig: %+v", resFilter.ProposedConfig)
	}
	if _, lErr := dstFilter.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/release")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("did not expect refs/remotes/origin/release under BranchScopeSingle, got err=%v", lErr)
	}

	dstTypedFilter := newMemRepoFixture(t, object.SHA1)
	tgtTypedFilter, _ := clone.ForRepository(dstTypedFilter.repo)
	optsTypedFilter := clone.DefaultPopulateOptions()
	optsTypedFilter.Transfer.Filter = revision.FilterBlobNone()
	optsTypedFilter.NoCheckout = true
	resTypedFilter, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtTypedFilter, optsTypedFilter)
	if err != nil {
		t.Fatalf("Populate(Transfer.Filter=FilterBlobNone): %v", err)
	}
	if !resTypedFilter.ProposedConfig.Promisor || resTypedFilter.ProposedConfig.PartialCloneFilter != "blob:none" {
		t.Fatalf("unexpected typed filter ProposedConfig: %+v", resTypedFilter.ProposedConfig)
	}

	// 5b. DeepenSince (`REQ-porcelain-clone-shallow-options`) defaults single-branch selection on unless BranchScopeAll overrides it.
	dstSince := newMemRepoFixture(t, object.SHA1)
	tgtSince, _ := clone.ForRepository(dstSince.repo)
	optsSince := clone.DefaultPopulateOptions()
	optsSince.DisplaySourceURL = "https://example.test/org/repo.git"
	optsSince.Transfer.Depth = transport.DepthSpec{DeepenSince: opt.Of[int64](1699999900)}
	optsSince.NoCheckout = true
	if _, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtSince, optsSince); err != nil {
		t.Fatalf("Populate(DeepenSince): %v", err)
	}
	if _, lErr := dstSince.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/release")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected DeepenSince to default single-branch on, got release lookup err=%v", lErr)
	}

	dstAllShallow := newMemRepoFixture(t, object.SHA1)
	tgtAllShallow, _ := clone.ForRepository(dstAllShallow.repo)
	optsAllShallow := optsSince
	optsAllShallow.BranchScope = clone.BranchScopeAll
	if _, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtAllShallow, optsAllShallow); err != nil {
		t.Fatalf("Populate(DeepenSince + BranchScopeAll): %v", err)
	}
	if _, lErr := dstAllShallow.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/release")); lErr != nil {
		t.Fatalf("expected BranchScopeAll to fetch refs/remotes/origin/release even when shallow: %v", lErr)
	}

	// 5c. Non-"HEAD" PopulateTarget.HeadRef() (linked worktree head ref) updates custom HeadRef without mutating "HEAD"!
	customHeadDst := newMemRepoFixture(t, object.SHA1)
	customHeadRef := reference.MustNewName("worktrees/linked/HEAD")
	linkedWT, err := worktree.OpenWithOptions(customHeadDst.objs, customHeadDst.refs, customHeadDst.ws, customHeadDst.idx, worktree.Options{
		ID:      "linked",
		HeadRef: customHeadRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgtLinked, _ := clone.ForWorktree(customHeadDst.repo, linkedWT)
	if tgtLinked.HeadRef() != customHeadRef {
		t.Fatalf("PopulateTarget.HeadRef() = %q, want %q", tgtLinked.HeadRef(), customHeadRef)
	}
	customHeadSrc := newMemRepoFixture(t, object.SHA1)
	chCommit := customHeadSrc.writeCommit(t, ctx, map[string]string{"linked.txt": "linked head\n"}, nil, "linked")
	customHeadSrc.setDirectRef(t, ctx, "refs/heads/feature", chCommit.ID())
	customHeadSrc.setSymRef(t, ctx, "worktrees/src/HEAD", "refs/heads/feature")
	if _, err := clone.Populate(
		ctx,
		clone.FromStores(customHeadSrc.objs, customHeadSrc.refs).WithHeadRef(reference.MustNewName("worktrees/src/HEAD")),
		tgtLinked,
		clone.DefaultPopulateOptions(),
	); err != nil {
		t.Fatalf("Populate(custom source & target HeadRef): %v", err)
	}
	linkedHV, err := customHeadDst.refs.Lookup(ctx, customHeadRef)
	if err != nil || linkedHV.Target().String() != "refs/heads/feature" {
		t.Fatalf("worktrees/linked/HEAD = (%+v, %v), want symbolic refs/heads/feature", linkedHV, err)
	}
	if _, mainHeadErr := customHeadDst.refs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(mainHeadErr, reference.ErrNotExist) {
		t.Fatalf("expected main HEAD untouched when PopulateTarget.HeadRef() is worktrees/linked/HEAD, got err=%v", mainHeadErr)
	}

	// 6. Empty remote sets unborn HEAD + upstream branch tracking config.
	emptySrc := newMemRepoFixture(t, object.SHA1)
	emptySrc.setSymRef(t, ctx, "HEAD", "refs/heads/develop")
	dstEmpty := newMemRepoFixture(t, object.SHA1)
	tgtEmpty, _ := clone.ForWorktree(dstEmpty.repo, dstEmpty.wt)
	optsEmpty := clone.DefaultPopulateOptions()
	optsEmpty.DisplaySourceURL = "https://example.test/org/empty.git"
	resEmpty, err := clone.Populate(ctx, clone.FromPeer(emptySrc.wirePeer(t)), tgtEmpty, optsEmpty)
	if err != nil {
		t.Fatalf("Populate(empty): %v", err)
	}
	if !resEmpty.EmptyRemote || !resEmpty.HeadUnborn {
		t.Fatalf("expected EmptyRemote && HeadUnborn, got %+v", resEmpty)
	}
	if resEmpty.ProposedConfig.BranchShortName != "develop" || resEmpty.ProposedConfig.BranchRemote != "origin" {
		t.Fatalf("expected tracking config on unborn empty clone, got %+v", resEmpty.ProposedConfig)
	}

	// 7. Remote HEAD target unavailable leaves HEAD unborn while keeping fetched remote-tracking refs.
	brokenHeadSrc := newMemRepoFixture(t, object.SHA1)
	bc := brokenHeadSrc.writeCommit(t, ctx, map[string]string{"b.txt": "present\n"}, nil, "existing branch")
	brokenHeadSrc.setDirectRef(t, ctx, "refs/heads/existing", bc.ID())
	brokenHeadSrc.setSymRef(t, ctx, "HEAD", "refs/heads/nonexistent")
	dstBroken := newMemRepoFixture(t, object.SHA1)
	tgtBroken, _ := clone.ForWorktree(dstBroken.repo, dstBroken.wt)
	optsBroken := clone.DefaultPopulateOptions()
	optsBroken.DisplaySourceURL = "https://example.test/org/broken.git"
	optsBroken.InitialBranch = reference.MustNewName("refs/heads/init")
	resBroken, err := clone.Populate(ctx, clone.FromPeer(brokenHeadSrc.wirePeer(t)), tgtBroken, optsBroken)
	if err != nil {
		t.Fatalf("Populate(unavailable HEAD): %v", err)
	}
	if !resBroken.RemoteHeadUnavailable || !resBroken.HeadUnborn || len(resBroken.Notices) == 0 {
		t.Fatalf("expected RemoteHeadUnavailable + notice, got %+v", resBroken)
	}
	if _, lErr := dstBroken.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/existing")); lErr != nil {
		t.Fatalf("expected refs/remotes/origin/existing to be preserved: %v", lErr)
	}

	// 8. RejectShallowRemote against shallow remote fails with ErrPreconditionFailed.
	shallowSrc := newMemRepoFixture(t, object.SHA1)
	sc := shallowSrc.writeCommit(t, ctx, map[string]string{"a.txt": "1\n"}, nil, "shallow")
	shallowSrc.setDirectRef(t, ctx, "refs/heads/main", sc.ID())
	shallowSrc.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	_, _ = shallowSrc.shStore.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{sc.ID()},
	})
	dstRej := newMemRepoFixture(t, object.SHA1)
	tgtRej, _ := clone.ForRepository(dstRej.repo)
	optsRej := clone.DefaultPopulateOptions()
	optsRej.DisplaySourceURL = "https://example.test/org/shallow.git"
	optsRej.Bare = true
	optsRej.Transfer.RejectShallowRemote = true
	if _, err := clone.Populate(ctx, clone.FromPeer(shallowSrc.wirePeer(t)), tgtRej, optsRej); !errors.Is(err, clone.ErrPreconditionFailed) {
		t.Fatalf("Populate(RejectShallowRemote) = %v, want ErrPreconditionFailed", err)
	}

	// 9. Explicit BundleURI bootstrap over HTTP imports bundle objects ONCE and incremental fetch finishes cleanly.
	var bundleBuf bytes.Buffer
	bWriteOpts := bundle.DefaultWriteOptions()
	bWriteOpts.Header = bundle.Header{
		Version: bundle.Version2,
		Format:  object.SHA1,
		Heads:   []bundle.Head{{ID: c1.ID(), Name: "refs/heads/main"}},
	}
	bWriteOpts.ExpectedFormat = object.SHA1
	bWriteOpts.Objects = src.objs
	if _, bErr := bundle.WriteBundle(ctx, &bundleBuf, bWriteOpts); bErr != nil {
		t.Fatalf("WriteBundle: %v", bErr)
	}
	var bundleDownloads int
	bundleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		bundleDownloads++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bundleBuf.Bytes())
	}))
	defer bundleSrv.Close()

	dstBundle := newMemRepoFixture(t, object.SHA1)
	tgtBundle, _ := clone.ForRepository(dstBundle.repo)
	optsBundle := clone.DefaultPopulateOptions()
	optsBundle.DisplaySourceURL = "https://example.test/org/repo.git"
	optsBundle.Bare = true
	optsBundle.Transfer.BundleURI = bundleSrv.URL + "/seed.bundle"
	optsBundle.Transfer.BundleOpener = transport.BundleURIOpenerFunc(func(_ context.Context, uri string, _ urlpolicy.Origin) (io.ReadCloser, error) {
		resp, gErr := http.Get(uri)
		if gErr != nil {
			return nil, gErr
		}
		return resp.Body, nil
	})
	optsBundle.Dial.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
	resBundle, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtBundle, optsBundle)
	if err != nil {
		t.Fatalf("Populate(BundleURI): %v", err)
	}
	if resBundle.BundleBootstrap == nil {
		t.Fatal("expected non-nil BundleBootstrap result")
	}
	if bundleDownloads != 1 {
		t.Fatalf("bundle downloads = %d, want 1 (no double bootstrap)", bundleDownloads)
	}

	// 10. Invalid option & source combinations fail with ErrInvalidOptions.
	if _, err := clone.Populate(ctx, clone.Source{}, tgtBare, clone.DefaultPopulateOptions()); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("Populate(zero Source) = %v, want ErrInvalidOptions", err)
	}
	for _, bad := range []clone.PopulateOptions{
		{Transfer: remote.FetchTransferOptions{Depth: transport.DepthSpec{Deepen: -1}}},
		{CheckoutLockWaitBound: -1},
		{BranchScope: clone.BranchScope(99)},
		{Revision: "HEAD", Branch: "main"},
		{BranchRef: reference.MustNewName("refs/heads/main"), Branch: "main"},
		{BranchRef: reference.MustNewName("refs/remotes/origin/main")},
		{Revision: "HEAD", Mirror: true},
		{RevisionID: c2.ID(), Mirror: true},
		{Transfer: remote.FetchTransferOptions{BundleURI: bundleSrv.URL + "/seed.bundle", Depth: transport.DepthSpec{Deepen: 1}}},
		{Transfer: remote.FetchTransferOptions{Filter: revision.FilterBlobNone(), FilterSpec: "tree:0"}},
		{RemoteName: "-bad"},
	} {
		if _, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), tgtBare, bad); !errors.Is(err, clone.ErrInvalidOptions) {
			t.Fatalf("Populate(%+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// 11. Registry-backed ForRepository (`wt == nil`) Populate with NoCheckout succeeds without ErrCheckedOutBranch,
	// unborn remote HEAD `refs/heads/trunk` preserves `trunk`, absent HEAD falls back to InitialBranch when present,
	// and unmodified DefaultPopulateOptions() dials smart-HTTP directly via FromURL!
	regDst := newMemRepoFixture(t, object.SHA1)
	regDst.setSymRef(t, ctx, "HEAD", "refs/heads/master")
	regRepo, err := repository.New(regDst.objs, regDst.refs, repository.Options{
		Registry: singleMainWTRegistry{main: regDst.wt},
	})
	if err != nil {
		t.Fatal(err)
	}
	regTgt, _ := clone.ForRepository(regRepo)
	regOpts := clone.DefaultPopulateOptions()
	regOpts.DisplaySourceURL = "https://example.test/org/repo.git"
	regOpts.NoCheckout = true
	if _, err := clone.Populate(ctx, clone.FromPeer(src.wirePeer(t)), regTgt, regOpts); err != nil {
		t.Fatalf("Populate(registry-backed ForRepository): %v", err)
	}

	// Non-empty remote with unborn HEAD -> refs/heads/trunk sets HEAD to refs/heads/trunk and proposes tracking trunk!
	unbornHeadSrc := newMemRepoFixture(t, object.SHA1)
	uc := unbornHeadSrc.writeCommit(t, ctx, map[string]string{"u.txt": "side\n"}, nil, "side")
	unbornHeadSrc.setDirectRef(t, ctx, "refs/heads/side", uc.ID())
	unbornHeadSrc.setSymRef(t, ctx, "HEAD", "refs/heads/trunk")
	dstTrunk := newMemRepoFixture(t, object.SHA1)
	tgtTrunk, _ := clone.ForWorktree(dstTrunk.repo, dstTrunk.wt)
	optsTrunk := clone.DefaultPopulateOptions()
	optsTrunk.DisplaySourceURL = "https://example.test/org/trunk.git"
	resTrunk, err := clone.Populate(ctx, clone.FromPeer(unbornHeadSrc.wirePeer(t)), tgtTrunk, optsTrunk)
	if err != nil {
		t.Fatalf("Populate(unborn trunk HEAD): %v", err)
	}
	if resTrunk.HeadRef.Target().String() != "refs/heads/trunk" || resTrunk.ProposedConfig.BranchShortName != "trunk" {
		t.Fatalf("expected HEAD -> refs/heads/trunk and BranchShortName=trunk, got head=%+v cfg=%+v", resTrunk.HeadRef, resTrunk.ProposedConfig)
	}

	// Non-empty remote with absent HEAD selects InitialBranch when InitialBranch exists on remote!
	noHeadSrc := newMemRepoFixture(t, object.SHA1)
	nc := noHeadSrc.writeCommit(t, ctx, map[string]string{"n.txt": "init\n"}, nil, "init")
	noHeadSrc.setDirectRef(t, ctx, "refs/heads/trunk", nc.ID())
	dstNoHead := newMemRepoFixture(t, object.SHA1)
	tgtNoHead, _ := clone.ForWorktree(dstNoHead.repo, dstNoHead.wt)
	optsNoHead := clone.DefaultPopulateOptions()
	optsNoHead.DisplaySourceURL = "https://example.test/org/nohead.git"
	optsNoHead.InitialBranch = reference.MustNewName("refs/heads/trunk")
	resNoHead, err := clone.Populate(ctx, clone.FromPeer(noHeadSrc.wirePeer(t)), tgtNoHead, optsNoHead)
	if err != nil {
		t.Fatalf("Populate(absent HEAD with matching InitialBranch): %v", err)
	}
	if resNoHead.RemoteHeadUnavailable || resNoHead.HeadUnborn || resNoHead.HeadRef.Target().String() != "refs/heads/trunk" {
		t.Fatalf("expected attached refs/heads/trunk on matching InitialBranch, got %+v", resNoHead)
	}

	// Smart-HTTP server dialed via unmodified DefaultPopulateOptions() + FromURL!
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = src.format
	upOpts.Objects = src.objs
	upOpts.References = src.refs
	upOpts.IDPolicy = transport.IDPolicyAnythingInStore
	httpSrvOpts := transport.DefaultHTTPServerOptions()
	httpSrvOpts.SmartHandler = transport.NewUploadPackHandler(upOpts)
	gitHTTPSrv := httptest.NewServer(transport.NewHTTPHandler(httpSrvOpts, nil))
	defer gitHTTPSrv.Close()

	dstHTTP := newMemRepoFixture(t, object.SHA1)
	tgtHTTP, _ := clone.ForWorktree(dstHTTP.repo, dstHTTP.wt)
	optsHTTP := clone.DefaultPopulateOptions()
	if _, err := clone.Populate(ctx, clone.FromURL(gitHTTPSrv.URL), tgtHTTP, optsHTTP); err != nil {
		t.Fatalf("Populate(smart-HTTP via DefaultPopulateOptions): %v", err)
	}
}

func TestPopulateRapidInMemoryBranchAndModeInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clone-populate",
		"REQ-porcelain-clone-selection",
		"REQ-porcelain-clone-head",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		src := newMemRepoFixture(t, object.SHA1)

		numBranches := rapid.IntRange(1, 4).Draw(rt, "numBranches")
		branchNames := make([]string, 0, numBranches)
		branchTip := make(map[string]object.ID, numBranches)
		for i := range numBranches {
			bName := fmt.Sprintf("branch-%d", i)
			cm := src.writeCommit(t, ctx, map[string]string{
				"file.txt": fmt.Sprintf("payload-%d\n", i),
			}, nil, fmt.Sprintf("commit-%d\n", i))
			src.setDirectRef(t, ctx, "refs/heads/"+bName, cm.ID())
			branchNames = append(branchNames, bName)
			branchTip[bName] = cm.ID()
		}
		headIdx := rapid.IntRange(0, numBranches-1).Draw(rt, "headIdx")
		headBranch := branchNames[headIdx]
		src.setSymRef(t, ctx, "HEAD", "refs/heads/"+headBranch)

		bare := rapid.Bool().Draw(rt, "bare")
		singleBranch := rapid.Bool().Draw(rt, "singleBranch")
		explicitBranch := rapid.Bool().Draw(rt, "explicitBranch")
		chosenBranch := headBranch
		if explicitBranch {
			chosenIdx := rapid.IntRange(0, numBranches-1).Draw(rt, "chosenIdx")
			chosenBranch = branchNames[chosenIdx]
		}

		dst := newMemRepoFixture(t, object.SHA1)
		var tgt clone.PopulateTarget
		var err error
		if bare {
			tgt, err = clone.ForRepository(dst.repo)
		} else {
			tgt, err = clone.ForWorktree(dst.repo, dst.wt)
		}
		if err != nil {
			rt.Fatal(err)
		}

		peer := src.wirePeer(t)
		defer func() { _ = peer.Close() }()

		opts := clone.DefaultPopulateOptions()
		opts.DisplaySourceURL = "https://example.test/rapid.git"
		opts.Bare = bare
		if singleBranch {
			opts.BranchScope = clone.BranchScopeSingle
		} else {
			opts.BranchScope = clone.BranchScopeAll
		}
		if explicitBranch {
			opts.Branch = chosenBranch
		}

		res, err := clone.Populate(ctx, clone.FromPeer(peer), tgt, opts)
		if err != nil {
			rt.Fatalf("Populate failed: %v", err)
		}

		resolvedHead, err := reference.Resolve(ctx, dst.refs, reference.MustNewName("HEAD"))
		if err != nil {
			rt.Fatalf("Resolve(HEAD): %v", err)
		}
		if resolvedHead.ID != branchTip[chosenBranch] {
			rt.Fatalf("HEAD resolved to %s, want %s", resolvedHead.ID, branchTip[chosenBranch])
		}
		if !bare && res.Checkout == nil {
			rt.Fatal("expected non-nil Checkout on non-bare Populate")
		}
		if singleBranch && !bare && numBranches > 1 {
			for _, bn := range branchNames {
				if bn == chosenBranch {
					continue
				}
				if _, lErr := dst.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/"+bn)); !errors.Is(lErr, reference.ErrNotExist) {
					rt.Fatalf("unexpected non-selected branch %q under SingleBranch (err=%v)", bn, lErr)
				}
			}
		}
		_ = slices.Clone(branchNames)
	})
}

type memPopulateSubConfig struct {
	urls    map[string]string
	actives map[string]bool
	gitdirs map[string]string
}

func newMemPopulateSubConfig() *memPopulateSubConfig {
	return &memPopulateSubConfig{
		urls:    make(map[string]string),
		actives: make(map[string]bool),
		gitdirs: make(map[string]string),
	}
}

func (m *memPopulateSubConfig) ResolveSubmoduleState(_ context.Context, decl rulesub.Declaration, _ string, _ attr.Reader) (rulesub.Choice, error) {
	u, hasCfgU := m.urls[decl.Name]
	hasU := hasCfgU
	if !hasCfgU && decl.HasURL {
		u = decl.URL
		hasU = true
	}
	act, hasAct := m.actives[decl.Name]
	if !hasAct && hasCfgU {
		act = u != ""
	}
	return rulesub.Choice{
		Name:             decl.Name,
		Active:           act,
		HasActive:        hasAct,
		URL:              u,
		HasURL:           hasU,
		HasConfiguredURL: hasCfgU,
		Update:           decl.Update,
		Ignore:           decl.Ignore,
		Branch:           decl.Branch,
		HasBranch:        decl.HasBranch,
	}, nil
}
func (m *memPopulateSubConfig) MatchesAddActive(context.Context, string) (bool, bool, error) {
	return false, false, nil
}
func (m *memPopulateSubConfig) ResolveDefaultRemote(context.Context, reference.Name) (rulesub.DefaultRemoteInfo, error) {
	return rulesub.DefaultRemoteInfo{
		Name: "origin",
		URL:  opt.Of("https://example.test/org/super.git"),
	}, nil
}
func (m *memPopulateSubConfig) ReadLayoutFlags(context.Context) (rulesub.LayoutFlags, error) {
	return rulesub.LayoutFlags{}, nil
}
func (m *memPopulateSubConfig) LookupGitDir(_ context.Context, subName string) (rulesub.GitDirMapping, error) {
	v, ok := m.gitdirs[subName]
	if !ok {
		return rulesub.GitDirMapping{}, &rulesub.LifecycleRefusedError{Submodule: subName, Check: "missing-gitdir"}
	}
	return rulesub.GitDirMapping{Mapping: v}, nil
}
func (m *memPopulateSubConfig) ListGitDirs(context.Context) (map[string]string, error) {
	return maps.Clone(m.gitdirs), nil
}
func (m *memPopulateSubConfig) SetSubmoduleValues(_ context.Context, patch rulesub.ValuesPatch) error {
	if rawURL, ok := patch.URL.Get(); ok {
		m.urls[patch.Name] = rawURL
	}
	if activeVal, ok := patch.Active.Get(); ok {
		m.actives[patch.Name] = activeVal
	}
	if gitDir, ok := patch.GitDir.Get(); ok {
		m.gitdirs[patch.Name] = gitDir
	}
	return nil
}
func (m *memPopulateSubConfig) RemoveSubmoduleSection(_ context.Context, subName string, _ bool, _ time.Duration) (bool, error) {
	_, had := m.urls[subName]
	delete(m.urls, subName)
	delete(m.actives, subName)
	delete(m.gitdirs, subName)
	return had, nil
}
func (m *memPopulateSubConfig) PrecheckSubmodulePathConfigMigration(context.Context) error {
	return nil
}
func (m *memPopulateSubConfig) EnableSubmodulePathConfigExtension(context.Context, time.Duration) error {
	return nil
}

type memPopulateSubChild struct {
	name       string
	path       string
	populated  bool
	repo       *repository.Repository
	wt         *worktree.Worktree
	remoteURLs map[string][]string
}

func (h *memPopulateSubChild) SubmoduleName() string                      { return h.name }
func (h *memPopulateSubChild) SubmodulePath() string                      { return h.path }
func (h *memPopulateSubChild) Populated() bool                            { return h.populated }
func (h *memPopulateSubChild) RetainedGitDirExists() bool                 { return h.repo != nil }
func (h *memPopulateSubChild) PathExists() bool                           { return h.populated }
func (h *memPopulateSubChild) PathIsDir() bool                            { return h.populated }
func (h *memPopulateSubChild) CheckForeign(context.Context) error         { return nil }
func (h *memPopulateSubChild) CheckCreationOverlap(context.Context) error { return nil }
func (h *memPopulateSubChild) Open(context.Context) (*repository.Repository, *worktree.Worktree, func() error, error) {
	return h.repo, h.wt, func() error { return nil }, nil
}
func (h *memPopulateSubChild) ChildTarget(_ context.Context, _ *repository.Repository, childWT *worktree.Worktree, _ submodule.Target) (submodule.Target, error) {
	return submodule.ForWorktree(childWT)
}
func (h *memPopulateSubChild) ReadRemotes(context.Context) (map[string][]string, map[string]string, error) {
	return h.remoteURLs, nil, nil
}
func (h *memPopulateSubChild) SetRemoteURL(_ context.Context, rName, u string, _ time.Duration) error {
	h.remoteURLs[rName] = []string{u}
	return nil
}
func (h *memPopulateSubChild) DepopulateWorktree(context.Context, bool) ([]string, error) {
	h.populated = false
	return []string{h.path}, nil
}

func TestPopulateInMemoryRecurseSubmodulesAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clone-populate",
		"REQ-porcelain-clone-compose",
		"REQ-porcelain-clone-submodule-inputs",
	)

	ctx := context.Background()

	childUp := newMemRepoFixture(t, object.SHA1)
	childC1 := childUp.writeCommit(t, ctx, map[string]string{"mod.go": "package mod // v1\n"}, nil, "child v1\n")
	childC2 := childUp.writeCommit(t, ctx, map[string]string{"mod.go": "package mod // v2\n"}, []object.Commit{childC1}, "child v2\n")
	childUp.setDirectRef(t, ctx, "refs/heads/main", childC2.ID())
	childUp.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	// Build superproject commit recording `.gitmodules` and gitlink `vendor/mod` -> `childC1` (older than child HEAD `childC2`!).
	superSrc := newMemRepoFixture(t, object.SHA1)
	gmBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("[submodule \"mod\"]\n\tpath = vendor/mod\n\turl = https://example.test/org/mod.git\n"))
	if err != nil {
		t.Fatal(err)
	}
	readmeBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("super\n"))
	if err != nil {
		t.Fatal(err)
	}
	gmEntry, _ := object.NewEntry(".gitmodules", object.ModeRegular, gmBlob)
	rmEntry, _ := object.NewEntry("README.md", object.ModeRegular, readmeBlob)
	modGitlink, _ := object.NewGitlink(object.SHA1, "mod", childC1.ID())
	vendorTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{modGitlink})
	if err != nil {
		t.Fatal(err)
	}
	vendorDirEntry, _ := object.NewEntry("vendor", object.ModeDir, vendorTree)
	rootTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{gmEntry, rmEntry, vendorDirEntry})
	if err != nil {
		t.Fatal(err)
	}
	superCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree,
		Author:    superSrc.committer,
		Committer: superSrc.committer,
		Message:   object.NewStringContent("super with submodule\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := superSrc.objs.Persist(ctx, gmBlob, readmeBlob, vendorTree, rootTree, superCommit); err != nil {
		t.Fatal(err)
	}
	superSrc.setDirectRef(t, ctx, "refs/heads/main", superCommit.ID())
	superSrc.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	dst := newMemRepoFixture(t, object.SHA1)
	tgt, err := clone.ForWorktree(dst.repo, dst.wt)
	if err != nil {
		t.Fatal(err)
	}

	subCfg := newMemPopulateSubConfig()
	byPath := make(map[string]*memPopulateSubChild)
	subRes := submodule.ResolverFunc(func(_ context.Context, req submodule.ResolveRequest) (submodule.ChildHandle, error) {
		if h, ok := byPath[req.Path]; ok {
			return h, nil
		}
		h := &memPopulateSubChild{
			name:       req.Name,
			path:       req.Path,
			remoteURLs: make(map[string][]string),
		}
		byPath[req.Path] = h
		return h, nil
	})

	// 1. Fail-fast `ErrInvalidOptions` when `RecurseSubmodules: true` and `SubmoduleResolver == nil` (or typed-nil ResolverFunc),
	//    `SubmoduleConfig == nil`, or `ForRepository` (`Worktree() == nil`) without `Bare`/`NoCheckout`.
	superURL := clone.FromURL("https://example.test/org/super.git")
	missingResOpts := clone.DefaultPopulateOptions()
	missingResOpts.RecurseSubmodules = true
	missingResOpts.SubmoduleConfig = subCfg
	if _, err := clone.Populate(ctx, superURL, tgt, missingResOpts); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("Populate(RecurseSubmodules without SubmoduleResolver) = %v, want ErrInvalidOptions", err)
	}

	typedNilResOpts := missingResOpts
	typedNilResOpts.SubmoduleResolver = submodule.ResolverFunc(nil)
	if _, err := clone.Populate(ctx, superURL, tgt, typedNilResOpts); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("Populate(RecurseSubmodules with ResolverFunc(nil)) = %v, want ErrInvalidOptions", err)
	}

	repoOnlyTgt, err := clone.ForRepository(dst.repo)
	if err != nil {
		t.Fatal(err)
	}
	nonBareRepoOnlyOpts := clone.DefaultPopulateOptions()
	if _, err := clone.Populate(ctx, superURL, repoOnlyTgt, nonBareRepoOnlyOpts); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("Populate(ForRepository with Bare=false, NoCheckout=false) = %v, want ErrInvalidOptions", err)
	}

	// Bare and NoCheckout with RecurseSubmodules: true succeed without submodule hooks and record SubmoduleActive / SubmoduleRecurse!
	bareSubDst := newMemRepoFixture(t, object.SHA1)
	bareSubTgt, _ := clone.ForRepository(bareSubDst.repo)
	bareSubOpts := clone.DefaultPopulateOptions()
	bareSubOpts.DisplaySourceURL = "https://example.test/org/super.git"
	bareSubOpts.Bare = true
	bareSubOpts.RecurseSubmodules = true
	bareSubOpts.StickyRecursiveClone = true
	bareSubRes, err := clone.Populate(ctx, clone.FromPeer(superSrc.wirePeer(t)), bareSubTgt, bareSubOpts)
	if err != nil {
		t.Fatalf("Populate(Bare + RecurseSubmodules without hooks): %v", err)
	}
	if !bareSubRes.ProposedConfig.SubmoduleRecurse || !slices.Equal(bareSubRes.ProposedConfig.SubmoduleActive, []string{"."}) {
		t.Fatalf("Populate(Bare + RecurseSubmodules) ProposedConfig = %+v", bareSubRes.ProposedConfig)
	}

	noCoSubDst := newMemRepoFixture(t, object.SHA1)
	noCoSubTgt, _ := clone.ForRepository(noCoSubDst.repo)
	noCoSubOpts := clone.DefaultPopulateOptions()
	noCoSubOpts.DisplaySourceURL = "https://example.test/org/super.git"
	noCoSubOpts.NoCheckout = true
	noCoSubOpts.RecurseSubmodules = true
	noCoSubRes, err := clone.Populate(ctx, clone.FromPeer(superSrc.wirePeer(t)), noCoSubTgt, noCoSubOpts)
	if err != nil {
		t.Fatalf("Populate(NoCheckout + RecurseSubmodules without hooks): %v", err)
	}
	if !slices.Equal(noCoSubRes.ProposedConfig.SubmoduleActive, []string{"."}) {
		t.Fatalf("Populate(NoCheckout + RecurseSubmodules) ProposedConfig = %+v", noCoSubRes.ProposedConfig)
	}

	missingCfgOpts := clone.DefaultPopulateOptions()
	missingCfgOpts.RecurseSubmodules = true
	missingCfgOpts.SubmoduleResolver = subRes
	if _, err := clone.Populate(ctx, superURL, tgt, missingCfgOpts); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("Populate(RecurseSubmodules without SubmoduleConfig) = %v, want ErrInvalidOptions", err)
	}

	negSubJobsOpts := clone.DefaultPopulateOptions()
	negSubJobsOpts.SubmoduleJobs = -1
	if _, err := clone.Populate(ctx, superURL, tgt, negSubJobsOpts); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("Populate(SubmoduleJobs=-1) = %v, want ErrInvalidOptions", err)
	}

	// 2. Pure `.git`-free recursive submodule population in memory!
	var clonedDstChild *memRepoFixture
	subCloner := submodule.ClonerFunc(func(cCtx context.Context, req submodule.CloneRequest) (*repository.Repository, func() error, error) {
		vh := req.Child.(*memPopulateSubChild)
		clonedDstChild = newMemRepoFixture(t, req.Format)
		cTgt, _ := clone.ForWorktree(clonedDstChild.repo, clonedDstChild.wt)
		cOpts := clone.DefaultPopulateOptions()
		cOpts.DisplaySourceURL = req.URL
		cOpts.NoCheckout = req.NoCheckout
		if _, pErr := clone.Populate(cCtx, clone.FromPeer(childUp.wirePeer(t)), cTgt, cOpts); pErr != nil {
			return nil, nil, pErr
		}
		vh.repo = clonedDstChild.repo
		vh.wt = clonedDstChild.wt
		vh.populated = true
		vh.remoteURLs["origin"] = []string{req.URL}
		return clonedDstChild.repo, func() error { return nil }, nil
	})

	popOpts := clone.DefaultPopulateOptions()
	popOpts.DisplaySourceURL = "https://example.test/org/super.git"
	popOpts.RecurseSubmodules = true
	popOpts.StickyRecursiveClone = true
	popOpts.SubmoduleResolver = subRes
	popOpts.SubmoduleConfig = subCfg
	popOpts.SubmoduleCloner = subCloner
	popOpts.Dial.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
	popOpts.Committer = dst.committer

	pRes, err := clone.Populate(ctx, clone.FromPeer(superSrc.wirePeer(t)), tgt, popOpts)
	if err != nil {
		t.Fatalf("Populate(in-memory RecurseSubmodules): %v", err)
	}
	if pRes.SubmoduleInit == nil || len(pRes.SubmoduleInit.Records) != 1 {
		t.Fatalf("expected 1 SubmoduleInit record, got %+v", pRes.SubmoduleInit)
	}
	if pRes.SubmoduleUpdate == nil || len(pRes.SubmoduleUpdate.Records) != 1 || pRes.SubmoduleUpdate.Records[0].NewHeadID != childC1.ID() {
		t.Fatalf("expected SubmoduleUpdate checked out at recorded gitlink %s, got %+v", childC1.ID(), pRes.SubmoduleUpdate)
	}
	if !pRes.ProposedConfig.SubmoduleRecurse || !slices.Equal(pRes.ProposedConfig.SubmoduleActive, []string{"."}) {
		t.Fatalf("unexpected ProposedConfig submodule fields: %+v", pRes.ProposedConfig)
	}
	rcMod, err := clonedDstChild.ws.Open(ctx, "mod.go")
	if err != nil {
		t.Fatalf("open child TreeWorkspace mod.go: %v", err)
	}
	modData, _ := io.ReadAll(rcMod)
	_ = rcMod.Close()
	if string(modData) != "package mod // v1\n" {
		t.Fatalf("child mod.go = %q, want v1", modData)
	}
}

func TestCloneSourceFromWorktreeAndPopulateTargetWithHeadRef(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clone-populate",
		"REQ-repository-populate-inputs",
	)

	ctx := context.Background()
	src := newMemRepoFixture(t, object.SHA1)
	cMain := src.writeCommit(t, ctx, map[string]string{"f.txt": "main\n"}, nil, "main\n")
	cWT := src.writeCommit(t, ctx, map[string]string{"f.txt": "wt\n"}, nil, "wt\n")
	src.setDirectRef(t, ctx, "refs/heads/main", cMain.ID())
	src.setDirectRef(t, ctx, "refs/heads/wt-branch", cWT.ID())
	src.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	srcWTHead := reference.MustNewName("worktrees/src-wt/HEAD")
	src.setSymRef(t, ctx, srcWTHead.String(), "refs/heads/wt-branch")

	srcWT, err := worktree.OpenWithOptions(src.objs, src.refs, src.ws, src.idx, worktree.Options{
		ID:      "src-wt",
		HeadRef: srcWTHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	if clone.FromWorktree(nil).Valid() {
		t.Fatal("expected FromWorktree(nil) to be invalid")
	}
	wtSrc := clone.FromWorktree(srcWT)
	if !wtSrc.Valid() || wtSrc.HeadRef() != srcWTHead {
		t.Fatalf("FromWorktree HeadRef = %q (Valid=%v), want %q", wtSrc.HeadRef(), wtSrc.Valid(), srcWTHead)
	}
	if clone.FromStores(src.objs, src.refs).HeadRef().String() != "HEAD" {
		t.Fatal("expected default CloneSource.HeadRef() == HEAD")
	}

	// PopulateTarget.WithHeadRef normalizes zero to `"HEAD"` and detaches Worktree() when headRef differs from wt.HeadRef().
	dst := newMemRepoFixture(t, object.SHA1)
	dstWTHead := reference.MustNewName("worktrees/dst-wt/HEAD")
	dstWT, err := worktree.OpenWithOptions(dst.objs, dst.refs, dst.ws, dst.idx, worktree.Options{
		ID:      "dst-wt",
		HeadRef: dstWTHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	wtTarget, err := clone.ForWorktree(dst.repo, dstWT)
	if err != nil {
		t.Fatal(err)
	}
	if wtTarget.HeadRef() != dstWTHead || wtTarget.Worktree() != dstWT {
		t.Fatalf("ForWorktree = (wt=%v, head=%q)", wtTarget.Worktree(), wtTarget.HeadRef())
	}
	sameTarget := wtTarget.WithHeadRef(dstWTHead)
	if sameTarget.Worktree() != dstWT || sameTarget.HeadRef() != dstWTHead {
		t.Fatalf("WithHeadRef(same) = (wt=%v, head=%q)", sameTarget.Worktree(), sameTarget.HeadRef())
	}
	zeroReset := wtTarget.WithHeadRef(reference.Name{})
	if zeroReset.HeadRef().String() != "HEAD" || zeroReset.Worktree() != nil {
		t.Fatalf("WithHeadRef(zero on custom wt) = (wt=%v, head=%q), want (nil, HEAD)", zeroReset.Worktree(), zeroReset.HeadRef())
	}

	otherHead := reference.MustNewName("worktrees/other/HEAD")
	detachedTarget := wtTarget.WithHeadRef(otherHead)
	if detachedTarget.HeadRef() != otherHead || detachedTarget.Worktree() != nil {
		t.Fatalf("WithHeadRef(other) = (wt=%v, head=%q), want (nil, %q)", detachedTarget.Worktree(), detachedTarget.HeadRef(), otherHead)
	}
	// Non-bare checkout onto detached PopulateTarget fails cleanly with ErrInvalidOptions.
	if _, err := clone.Populate(ctx, wtSrc, detachedTarget, clone.DefaultPopulateOptions()); !errors.Is(err, clone.ErrInvalidOptions) {
		t.Fatalf("Populate(detached PopulateTarget without NoCheckout/Bare) = %v, want ErrInvalidOptions", err)
	}

	// NoCheckout population from FromWorktree(srcWT) into detachedTarget writes otherHead -> refs/heads/wt-branch!
	noCOOpts := clone.DefaultPopulateOptions()
	noCOOpts.NoCheckout = true
	res, err := clone.Populate(ctx, wtSrc, detachedTarget, noCOOpts)
	if err != nil {
		t.Fatalf("Populate(FromWorktree -> WithHeadRef NoCheckout): %v", err)
	}
	if !res.HeadRef.IsSymbolic() || res.HeadRef.Target().String() != "refs/heads/wt-branch" {
		t.Fatalf("Populate HeadRef = %v, want symbolic -> refs/heads/wt-branch", res.HeadRef)
	}
	if hv, lErr := dst.refs.Lookup(ctx, otherHead); lErr != nil || !hv.IsSymbolic() || hv.Target().String() != "refs/heads/wt-branch" {
		t.Fatalf("dst %s = (%v, %v), want symbolic -> refs/heads/wt-branch", otherHead, hv, lErr)
	}
	if _, lErr := dst.refs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected dst root HEAD untouched, got %v", lErr)
	}

	// ForRepository on a repository with a primary worktree automatically attaches wt so checkout Populate works directly!
	nonBareDst := newMemRepoFixture(t, object.SHA1)
	primaryWT, err := worktree.Open(nonBareDst.objs, nonBareDst.refs, nonBareDst.ws, nonBareDst.idx)
	if err != nil {
		t.Fatal(err)
	}
	nonBareRepo, err := repository.New(nonBareDst.objs, nonBareDst.refs, repository.Options{
		Registry: singleMainWTRegistry{main: primaryWT},
	})
	if err != nil {
		t.Fatal(err)
	}
	autoTarget, err := clone.ForRepository(nonBareRepo)
	if err != nil {
		t.Fatalf("ForRepository(nonBareRepo): %v", err)
	}
	if autoTarget.Worktree() != primaryWT {
		t.Fatalf("expected ForRepository to attach primary worktree, got %v", autoTarget.Worktree())
	}
	autoRes, err := clone.Populate(ctx, clone.FromRepository(src.repo), autoTarget, clone.DefaultPopulateOptions())
	if err != nil {
		t.Fatalf("Populate(ForRepository non-bare checkout): %v", err)
	}
	if autoRes.Checkout == nil {
		t.Fatalf("expected non-nil Checkout result from ForRepository(nonBareRepo), got %+v", autoRes)
	}
}
