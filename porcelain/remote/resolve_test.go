package remote_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubFetchPeer struct {
	format     object.Format
	listing    transport.ListResult
	listErr    error
	listCalls  int
	fetchCalls int
	lastFetch  transport.FetchOptions
	fetchFn    func(ctx context.Context, opts transport.FetchOptions) (transport.FetchResult, error)
}

func (p *stubFetchPeer) Format() object.Format { return p.format }

func (p *stubFetchPeer) ListRefs(ctx context.Context, _ transport.ListRefsOptions) (transport.ListResult, error) {
	if err := ctx.Err(); err != nil {
		return transport.ListResult{}, err
	}
	p.listCalls++
	return p.listing, p.listErr
}

func (p *stubFetchPeer) Fetch(ctx context.Context, opts transport.FetchOptions) (transport.FetchResult, error) {
	if err := ctx.Err(); err != nil {
		return transport.FetchResult{}, err
	}
	p.fetchCalls++
	p.lastFetch = opts
	if p.fetchFn != nil {
		return p.fetchFn(ctx, opts)
	}
	return transport.FetchResult{Quarantine: opts.Quarantine}, nil
}

func newRestrictedUploadPeer(t *testing.T, srv *testRepo, ver transport.ProtocolVersion, allowAnyWant bool) transport.Peer {
	t.Helper()
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = srv.format
	upOpts.Objects = srv.objs
	upOpts.References = srv.refs
	if allowAnyWant {
		upOpts.IDPolicy = transport.IDPolicyAnythingInStore
	} else {
		upOpts.IDPolicy = transport.IDPolicyTipsOnly
	}

	inMemOpts := transport.DefaultInMemoryDialerOptions()
	inMemOpts.OfferedVersion = ver
	inMemOpts.Format = srv.format
	inMemOpts.UploadPack = upOpts
	carrier := transport.NewInMemoryCarrier(inMemOpts)

	dOpts := transport.DefaultDialOptions()
	dOpts.Format = srv.format
	dOpts.OfferedVersion = ver
	dOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name:    "https",
		Carrier: carrier,
	})
	peer, err := transport.Dial(context.Background(), "https://example.com/org/repo.git", dOpts)
	if err != nil {
		t.Fatalf("transport.Dial: %v", err)
	}
	t.Cleanup(func() {
		_ = peer.Close()
	})
	return peer
}

func TestResolveRevisionValidationAndKindStrings(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-high-level",
		"REQ-porcelain-programmatic",
	)

	// ResolvedRevisionKind Valid / String coverage.
	kinds := []struct {
		k    remote.ResolvedRevisionKind
		ok   bool
		name string
	}{
		{0, false, "ResolvedRevisionKind(0)"},
		{remote.ResolvedAdvertisedRef, true, "advertised-ref"},
		{remote.ResolvedAdvertisedPrefix, true, "advertised-prefix"},
		{remote.ResolvedDirectOID, true, "direct-oid"},
		{remote.ResolvedSkeletonPrefix, true, "skeleton-prefix"},
		{remote.ResolvedRevisionKind(99), false, "ResolvedRevisionKind(99)"},
	}
	for _, tc := range kinds {
		if tc.k.Valid() != tc.ok || tc.k.String() != tc.name {
			t.Fatalf("kind %d: Valid=%v String=%q, want Valid=%v String=%q", tc.k, tc.k.Valid(), tc.k.String(), tc.ok, tc.name)
		}
	}

	ctx := context.Background()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil context panic in ResolveRevision")
			}
		}()
		var nilCtx context.Context
		_, _ = remote.ResolveRevision(nilCtx, nil, "HEAD", remote.DefaultResolveRevisionOptions())
	}()

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	peer := &stubFetchPeer{format: object.SHA1}

	// Option validation runs before ctx.Err().
	if _, err := remote.ResolveRevision(cancelledCtx, nil, "HEAD", remote.DefaultResolveRevisionOptions()); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("nil peer err = %v, want ErrInvalidRemotePlan", err)
	}
	for _, badRev := range []string{"", " ", "main\n", "main\t", "a\x00b", "a\x7fb"} {
		if _, err := remote.ResolveRevision(cancelledCtx, peer, badRev, remote.DefaultResolveRevisionOptions()); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
			t.Fatalf("bad rev %q err = %v, want ErrInvalidRemotePlan", badRev, err)
		}
	}

	negMin := remote.DefaultResolveRevisionOptions()
	negMin.MinPrefixLength = -1
	if _, err := remote.ResolveRevision(cancelledCtx, peer, "HEAD", negMin); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("negative MinPrefixLength err = %v, want ErrInvalidRemotePlan", err)
	}

	excessMin65 := remote.DefaultResolveRevisionOptions()
	excessMin65.MinPrefixLength = 65
	if _, err := remote.ResolveRevision(cancelledCtx, peer, "HEAD", excessMin65); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("MinPrefixLength=65 err = %v, want ErrInvalidRemotePlan", err)
	}

	excessMinSHA1 := remote.DefaultResolveRevisionOptions()
	excessMinSHA1.MinPrefixLength = 41
	if _, err := remote.ResolveRevision(ctx, peer, "HEAD", excessMinSHA1); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("MinPrefixLength=41 on SHA1 peer err = %v, want ErrInvalidRemotePlan", err)
	}

	negMax := remote.DefaultResolveRevisionOptions()
	negMax.MaxSkeletonTips = -1
	if _, err := remote.ResolveRevision(cancelledCtx, peer, "HEAD", negMax); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("negative MaxSkeletonTips err = %v, want ErrInvalidRemotePlan", err)
	}

	badFmt := remote.DefaultResolveRevisionOptions()
	badFmt.Format = object.Format(99)
	if _, err := remote.ResolveRevision(cancelledCtx, peer, "HEAD", badFmt); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("invalid Format err = %v, want ErrInvalidRemotePlan", err)
	}

	closedQuar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{Format: object.SHA1})
	if err != nil {
		t.Fatal(err)
	}
	_ = closedQuar.Discard()
	closedOpts := remote.DefaultResolveRevisionOptions()
	closedOpts.Quarantine = closedQuar
	if _, err := remote.ResolveRevision(cancelledCtx, peer, "HEAD", closedOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("closed Quarantine err = %v, want ErrInvalidRemotePlan", err)
	}

	// Valid options + cancelled context returns context.Canceled.
	if _, err := remote.ResolveRevision(cancelledCtx, peer, "HEAD", remote.DefaultResolveRevisionOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelledCtx err = %v, want context.Canceled", err)
	}

	// Format mismatch between peer and opts.Format.
	mismatchOpts := remote.DefaultResolveRevisionOptions()
	mismatchOpts.Format = object.SHA256
	if _, err := remote.ResolveRevision(ctx, peer, "HEAD", mismatchOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("format mismatch err = %v, want ErrFormatMismatch", err)
	}
}

func TestResolveRevisionStagesAndQuarantineLifecycle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-high-level",
		"REQ-porcelain-programmatic",
	)

	ctx := context.Background()
	srv := newTestRepo(object.SHA1)

	b1 := srv.objs.putBlob(ctx, strings.Repeat("ancestor blob payload\n", 16))
	t1 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "file.txt", id: b1})
	c1 := srv.objs.putCommit(ctx, t1, nil, 1700010000, "ancestor commit\n")

	b2 := srv.objs.putBlob(ctx, strings.Repeat("tip blob payload\n", 16))
	t2 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "file.txt", id: b2})
	c2 := srv.objs.putCommit(ctx, t2, []object.ID{c1}, 1700020000, "tip commit\n")

	bUnref := srv.objs.putBlob(ctx, "dangling commit payload\n")
	tUnref := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "u.txt", id: bUnref})
	cUnref := srv.objs.putCommit(ctx, tUnref, nil, 1700030000, "unreachable commit\n")

	tagID := srv.objs.putAnnotatedTag(ctx, c2, object.KindCommit, "v1.0.0")

	// Ambiguous shorthand: both refs/tags/dup and refs/heads/dup exist; DWIM prefers tags before heads.
	srv.refs.putDirect("refs/heads/main", c2)
	srv.refs.putDirect("refs/tags/v1.0.0", tagID)
	srv.refs.putDirect("refs/tags/dup", tagID)
	srv.refs.putDirect("refs/heads/dup", c2)
	srv.refs.putSymbolic("HEAD", "refs/heads/main")

	peer := newRestrictedUploadPeer(t, srv, transport.ProtocolV2, true)

	// Step 1a: HEAD via symbolic target.
	resHead, err := remote.ResolveRevision(ctx, peer, "HEAD", remote.DefaultResolveRevisionOptions())
	if err != nil {
		t.Fatalf("ResolveRevision(HEAD): %v", err)
	}
	if resHead.Kind != remote.ResolvedAdvertisedRef || resHead.ID != c2 || resHead.MatchedRef.String() != "HEAD" || resHead.Fetched {
		t.Fatalf("unexpected HEAD result: %+v", resHead)
	}

	// Step 1b: DWIM shorthand precedence ("dup" -> refs/tags/dup before refs/heads/dup) + PeeledID.
	resDup, err := remote.ResolveRevision(ctx, peer, "dup", remote.DefaultResolveRevisionOptions())
	if err != nil {
		t.Fatalf("ResolveRevision(dup): %v", err)
	}
	if resDup.Kind != remote.ResolvedAdvertisedRef || resDup.ID != tagID || resDup.MatchedRef.String() != "refs/tags/dup" || resDup.PeeledID != c2 || resDup.Fetched {
		t.Fatalf("unexpected DWIM dup result: %+v", resDup)
	}

	// Step 1c: Synthetic SymrefTarget-only HEAD in pre-fetched Listing skips ListRefs.
	symStub := &stubFetchPeer{format: object.SHA1}
	preListing := &transport.ListResult{
		Format: object.SHA1,
		Refs: []transport.ServedRef{
			{Name: reference.MustNewName("HEAD"), HasSymref: true, SymrefTarget: reference.MustNewName("refs/heads/main")},
			{Name: reference.MustNewName("refs/heads/main"), ID: c2},
		},
	}
	preOpts := remote.DefaultResolveRevisionOptions()
	preOpts.Listing = preListing
	resSymOnly, err := remote.ResolveRevision(ctx, symStub, "HEAD", preOpts)
	if err != nil {
		t.Fatalf("ResolveRevision(pre-listed symref HEAD): %v", err)
	}
	if symStub.listCalls != 0 || symStub.fetchCalls != 0 || resSymOnly.ID != c2 || resSymOnly.Kind != remote.ResolvedAdvertisedRef {
		t.Fatalf("unexpected pre-listed HEAD result: calls=(%d,%d) res=%+v", symStub.listCalls, symStub.fetchCalls, resSymOnly)
	}

	// Step 2a: Unique advertised prefix (matching c2, which is both refs/heads/main ID and tag PeeledID — must deduplicate!).
	c2Prefix := findUniquePrefix(c2, tagID)
	resAdvPref, err := remote.ResolveRevision(ctx, peer, strings.ToUpper(c2Prefix), remote.DefaultResolveRevisionOptions())
	if err != nil {
		t.Fatalf("ResolveRevision(advertised prefix %s): %v", c2Prefix, err)
	}
	if resAdvPref.Kind != remote.ResolvedAdvertisedPrefix || resAdvPref.ID != c2 || resAdvPref.Fetched {
		t.Fatalf("unexpected advertised prefix result: %+v", resAdvPref)
	}

	// Step 2b: Ambiguous advertised prefix returns *object.AmbiguousPrefixError with zero fetches.
	idA := mustParseHexID(t, object.SHA1, "abcd111111111111111111111111111111111111")
	idB := mustParseHexID(t, object.SHA1, "abcd222222222222222222222222222222222222")
	ambStub := &stubFetchPeer{
		format: object.SHA1,
		listing: transport.ListResult{
			Format: object.SHA1,
			Refs: []transport.ServedRef{
				{Name: reference.MustNewName("refs/heads/a"), ID: idA},
				{Name: reference.MustNewName("refs/heads/b"), ID: idB},
			},
		},
	}
	_, err = remote.ResolveRevision(ctx, ambStub, "abcd", remote.DefaultResolveRevisionOptions())
	var ambErr *object.AmbiguousPrefixError
	if !errors.As(err, &ambErr) || !errors.Is(err, object.ErrAmbiguousPrefix) || ambStub.fetchCalls != 0 {
		t.Fatalf("expected AmbiguousPrefixError with 0 fetches, got err=%v fetchCalls=%d", err, ambStub.fetchCalls)
	}

	// Step 2c: Non-hex unknown ref or too-short prefix returns UnknownRevisionError with zero fetches.
	if _, err := remote.ResolveRevision(ctx, ambStub, "nonexistent-branch", remote.DefaultResolveRevisionOptions()); !errors.Is(err, revision.ErrUnknownRevision) || ambStub.fetchCalls != 0 {
		t.Fatalf("expected ErrUnknownRevision on unknown branch, got err=%v fetchCalls=%d", err, ambStub.fetchCalls)
	}
	if _, err := remote.ResolveRevision(ctx, ambStub, "abc", remote.DefaultResolveRevisionOptions()); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("expected ErrUnknownRevision on 3-char hex prefix, got %v", err)
	}

	// Step 3a: Full OID already present in local Objects fast-paths without fetching.
	localBase := newTestMemObjectStore(object.SHA1)
	cUnrefObj, err := srv.objs.Object(ctx, cUnref)
	if err != nil {
		t.Fatal(err)
	}
	if err := localBase.Persist(ctx, cUnrefObj); err != nil {
		t.Fatal(err)
	}
	localFastOpts := remote.DefaultResolveRevisionOptions()
	localFastOpts.Objects = localBase
	localFastOpts.Listing = &ambStub.listing
	resLocalFast, err := remote.ResolveRevision(ctx, ambStub, cUnref.String(), localFastOpts)
	if err != nil {
		t.Fatalf("ResolveRevision(local fast path): %v", err)
	}
	if resLocalFast.Kind != remote.ResolvedDirectOID || resLocalFast.ID != cUnref || resLocalFast.Fetched || ambStub.fetchCalls != 0 {
		t.Fatalf("unexpected local fast-path result: %+v fetchCalls=%d", resLocalFast, ambStub.fetchCalls)
	}

	// Step 3b: AllowDirectFetch=false returns ErrNotFound without network fetch.
	noDirectOpts := remote.DefaultResolveRevisionOptions()
	noDirectOpts.AllowDirectFetch = false
	noDirectOpts.Listing = &ambStub.listing
	if _, err := remote.ResolveRevision(ctx, ambStub, cUnref.String(), noDirectOpts); !errors.Is(err, object.ErrNotFound) || ambStub.fetchCalls != 0 {
		t.Fatalf("AllowDirectFetch=false err=%v fetchCalls=%d, want ErrNotFound and 0 fetches", err, ambStub.fetchCalls)
	}

	// Step 3c: Direct full-OID fetch into ephemeral quarantine (KeepQuarantine=false discards quarantine; KeepQuarantine=true retains it without blobs).
	resDirectDiscard, err := remote.ResolveRevision(ctx, peer, cUnref.String(), remote.DefaultResolveRevisionOptions())
	if err != nil {
		t.Fatalf("ResolveRevision(direct OID discard): %v", err)
	}
	if resDirectDiscard.Kind != remote.ResolvedDirectOID || resDirectDiscard.ID != cUnref || !resDirectDiscard.Fetched || resDirectDiscard.Quarantine != nil {
		t.Fatalf("unexpected direct OID discard result: %+v", resDirectDiscard)
	}

	keepOpts := remote.DefaultResolveRevisionOptions()
	keepOpts.KeepQuarantine = true
	resDirectKeep, err := remote.ResolveRevision(ctx, peer, c1.String(), keepOpts)
	if err != nil {
		t.Fatalf("ResolveRevision(direct OID keep quarantine): %v", err)
	}
	if resDirectKeep.Kind != remote.ResolvedDirectOID || resDirectKeep.ID != c1 || !resDirectKeep.Fetched || resDirectKeep.Quarantine == nil || resDirectKeep.Quarantine.IsClosed() {
		t.Fatalf("unexpected direct OID keep result: %+v", resDirectKeep)
	}
	defer func() { _ = resDirectKeep.Quarantine.Discard() }()
	// Verify blob b1 was NOT fetched under blob:none!
	if _, bErr := resDirectKeep.Quarantine.UnionView().Object(object.WithoutPromisorFetch(ctx), b1); !errors.Is(bErr, object.ErrNotFound) {
		t.Fatalf("expected blob:none quarantine to omit blob b1, got err=%v", bErr)
	}

	// Step 3d: Reusing caller-supplied Quarantine fast-paths without a second network fetch.
	reuseOpts := remote.DefaultResolveRevisionOptions()
	reuseOpts.Quarantine = resDirectKeep.Quarantine
	resReuse, err := remote.ResolveRevision(ctx, peer, c1.String(), reuseOpts)
	if err != nil {
		t.Fatalf("ResolveRevision(reused quarantine): %v", err)
	}
	if resReuse.Kind != remote.ResolvedDirectOID || resReuse.Fetched || resReuse.Quarantine != resDirectKeep.Quarantine {
		t.Fatalf("unexpected reused quarantine result: %+v", resReuse)
	}
	if resDirectKeep.Quarantine.IsClosed() {
		t.Fatal("caller-supplied Quarantine must not be closed by ResolveRevision")
	}

	// Step 3 -> Step 4 Fallback: Server with AllowAnySHA1InWant=false rejects unadvertised direct OID want,
	// failing when AllowTipSkeleton=false and succeeding via Step 4 skeleton fetch on the same peer when AllowTipSkeleton=true!
	restrictedPeer := newRestrictedUploadPeer(t, srv, transport.ProtocolV2, false)
	if _, err := remote.ResolveRevision(ctx, restrictedPeer, c1.String(), remote.DefaultResolveRevisionOptions()); err == nil {
		t.Fatal("expected unadvertised full OID want to fail when AllowAnySHA1InWant=false and AllowTipSkeleton=false")
	}

	fallbackOpts := remote.DefaultResolveRevisionOptions()
	fallbackOpts.AllowTipSkeleton = true
	resFallback, err := remote.ResolveRevision(ctx, restrictedPeer, c1.String(), fallbackOpts)
	if err != nil {
		t.Fatalf("ResolveRevision(Step 3 -> Step 4 fallback): %v", err)
	}
	if resFallback.Kind != remote.ResolvedSkeletonPrefix || resFallback.ID != c1 || !resFallback.Fetched || resFallback.Quarantine != nil {
		t.Fatalf("unexpected Step 3 -> Step 4 fallback result: %+v", resFallback)
	}

	// Step 4a: Short prefix of unadvertised ancestor commit c1 fails when AllowTipSkeleton=false, succeeds when AllowTipSkeleton=true.
	c1Short := findUniquePrefix(c1, c2, tagID, t1, t2)
	if _, err := remote.ResolveRevision(ctx, restrictedPeer, c1Short, remote.DefaultResolveRevisionOptions()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("short unadvertised prefix with AllowTipSkeleton=false = %v, want ErrNotFound", err)
	}

	skelKeepOpts := remote.DefaultResolveRevisionOptions()
	skelKeepOpts.AllowTipSkeleton = true
	skelKeepOpts.KeepQuarantine = true
	skelKeepOpts.MaxSkeletonTips = 2
	resSkel, err := remote.ResolveRevision(ctx, restrictedPeer, c1Short, skelKeepOpts)
	if err != nil {
		t.Fatalf("ResolveRevision(Step 4 short prefix %s): %v", c1Short, err)
	}
	if resSkel.Kind != remote.ResolvedSkeletonPrefix || resSkel.ID != c1 || !resSkel.Fetched || resSkel.Quarantine == nil {
		t.Fatalf("unexpected Step 4 result: %+v", resSkel)
	}
	defer func() { _ = resSkel.Quarantine.Discard() }()
	// Verify blobs were never downloaded into quarantine!
	if _, bErr := resSkel.Quarantine.UnionView().Object(object.WithoutPromisorFetch(ctx), b2); !errors.Is(bErr, object.ErrNotFound) {
		t.Fatalf("expected Step 4 skeleton quarantine to omit blob b2, got err=%v", bErr)
	}

	// Step 4b: Peer lacking "filter" capability must fail with ErrCapabilityMissing (never widening to full blob fetch!).
	noFilterStub := &stubFetchPeer{
		format: object.SHA1,
		listing: transport.ListResult{
			Mode:       transport.TransferModeProtocol,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Format:     object.SHA1,
			Refs: []transport.ServedRef{
				{Name: reference.MustNewName("refs/heads/main"), ID: c2},
			},
		},
	}
	noFilterOpts := remote.DefaultResolveRevisionOptions()
	noFilterOpts.AllowTipSkeleton = true
	_, err = remote.ResolveRevision(ctx, noFilterStub, c1Short, noFilterOpts)
	var capMiss *transport.CapabilityMissingError
	if !errors.As(err, &capMiss) || !errors.Is(err, transport.ErrCapabilityMissing) || capMiss.Feature != "filter" || noFilterStub.fetchCalls != 0 {
		t.Fatalf("expected CapabilityMissingError(filter) with 0 fetches, got err=%v fetchCalls=%d", err, noFilterStub.fetchCalls)
	}

	// Step 4c: UnionView PrefixResolver resolves prefixes across both fetched quarantine and opts.Objects base reader!
	baseWithUnref := newTestMemObjectStore(object.SHA1)
	if err := baseWithUnref.Persist(ctx, cUnrefObj); err != nil {
		t.Fatal(err)
	}
	cUnrefShort := findUniquePrefix(cUnref, c1, c2, tagID, t1, t2)
	unionOpts := remote.DefaultResolveRevisionOptions()
	unionOpts.AllowTipSkeleton = true
	unionOpts.Objects = baseWithUnref
	resUnionBase, err := remote.ResolveRevision(ctx, restrictedPeer, cUnrefShort, unionOpts)
	if err != nil {
		t.Fatalf("ResolveRevision(Step 4 UnionView base prefix %s): %v", cUnrefShort, err)
	}
	if resUnionBase.Kind != remote.ResolvedSkeletonPrefix || resUnionBase.ID != cUnref {
		t.Fatalf("unexpected UnionView base prefix result: %+v", resUnionBase)
	}
}

func TestResolveRevisionProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-high-level",
		"REQ-porcelain-programmatic",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		srv := newTestRepo(object.SHA1)
		nCommits := rapid.IntRange(2, 5).Draw(rt, "nCommits")

		commits := make([]object.ID, 0, nCommits)
		var parents []object.ID
		for i := range nCommits {
			b := srv.objs.putBlob(ctx, fmt.Sprintf("blob-%d-%d\n", i, rapid.IntRange(0, 1000).Draw(rt, "salt")))
			tr := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b})
			c := srv.objs.putCommit(ctx, tr, parents, int64(1700000000+i*60), fmt.Sprintf("commit %d\n", i))
			commits = append(commits, c)
			parents = []object.ID{c}
		}

		branchShort := rapid.SampledFrom([]string{"main", "dev", "release"}).Draw(rt, "branch")
		tip := commits[len(commits)-1]
		srv.refs.putDirect("refs/heads/"+branchShort, tip)
		srv.refs.putSymbolic("HEAD", "refs/heads/"+branchShort)

		peer := newRestrictedUploadPeer(t, srv, transport.ProtocolV2, false)

		opts := remote.DefaultResolveRevisionOptions()
		opts.AllowTipSkeleton = true

		// Branch shorthand resolves via Step 1.
		rBranch, err := remote.ResolveRevision(ctx, peer, branchShort, opts)
		if err != nil || rBranch.ID != tip || rBranch.Kind != remote.ResolvedAdvertisedRef || rBranch.Fetched {
			rt.Fatalf("shorthand %q: res=%+v err=%v, want tip %s", branchShort, rBranch, err, tip)
		}

		// Ancestor full OID resolves via Step 3 -> Step 4 fallback against restricted peer.
		anc := commits[0]
		rAnc, err := remote.ResolveRevision(ctx, peer, anc.String(), opts)
		if err != nil || rAnc.ID != anc || rAnc.Kind != remote.ResolvedSkeletonPrefix || !rAnc.Fetched {
			rt.Fatalf("ancestor %s: res=%+v err=%v", anc, rAnc, err)
		}
	})
}

func mustParseHexID(t *testing.T, format object.Format, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%q): %v", hexStr, err)
	}
	return id
}

func findUniquePrefix(target object.ID, others ...object.ID) string {
	full := target.String()
	for n := 4; n <= len(full); n++ {
		cand := full[:n]
		conflict := false
		for _, o := range others {
			if o != target && strings.HasPrefix(o.String(), cand) {
				conflict = true
				break
			}
		}
		if !conflict {
			return cand
		}
	}
	return full
}

type narrowResolveObjectReader struct {
	objs map[object.ID]object.Object
}

type narrowResolveQuarantineStore struct {
	objs map[object.ID]object.Object
}

func (s *narrowResolveQuarantineStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := s.objs[id]
	if !ok {
		return nil, object.ErrNotFound
	}
	return obj, nil
}

func (s *narrowResolveQuarantineStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, o := range objs {
		s.objs[o.ID()] = o
	}
	return nil
}

func (r *narrowResolveObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := r.objs[id]
	if !ok {
		return nil, object.ErrNotFound
	}
	return obj, nil
}

type scannerResolveObjectReader struct {
	objs map[object.ID]object.Object
}

func (r *scannerResolveObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := r.objs[id]
	if !ok {
		return nil, object.ErrNotFound
	}
	return obj, nil
}

func (r *scannerResolveObjectReader) Each(ctx context.Context, fn func(object.ID) error) error {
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

func TestResolveRevisionMinPrefixStandaloneQuarantineAndNarrowReader(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-high-level",
		"REQ-porcelain-programmatic",
	)
	ctx := context.Background()

	// 1. MinPrefixLength: 2 succeeds on 2-hex-char advertised prefix.
	id2Char := mustParseHexID(t, object.SHA1, "9e11111111111111111111111111111111111111")
	min2Peer := &stubFetchPeer{
		format: object.SHA1,
		listing: transport.ListResult{
			Format: object.SHA1,
			Refs: []transport.ServedRef{
				{Name: reference.MustNewName("refs/heads/main"), ID: id2Char},
			},
		},
	}
	min2Opts := remote.DefaultResolveRevisionOptions()
	min2Opts.MinPrefixLength = 2
	res2, err := remote.ResolveRevision(ctx, min2Peer, "9e", min2Opts)
	if err != nil || res2.ID != id2Char || res2.Kind != remote.ResolvedAdvertisedPrefix {
		t.Fatalf("ResolveRevision(MinPrefixLength=2, \"9e\") = (%+v, %v), want %s", res2, err, id2Char)
	}
	// 1-char prefix still rejected as UnknownRevisionError when MinPrefixLength=2.
	if _, err := remote.ResolveRevision(ctx, min2Peer, "9", min2Opts); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("ResolveRevision(MinPrefixLength=2, \"9\") = %v, want ErrUnknownRevision", err)
	}

	// Build a remote server with ancestor c1 -> tip c2 so we can test Step 3 & Step 4 with standalone Quarantine + Objects.
	srv := newTestRepo(object.SHA1)
	b1 := srv.objs.putBlob(ctx, "ancestor-blob\n")
	t1 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b1})
	c1 := srv.objs.putCommit(ctx, t1, nil, 1700010000, "ancestor\n")
	b2 := srv.objs.putBlob(ctx, "tip-blob\n")
	t2 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b2})
	c2 := srv.objs.putCommit(ctx, t2, []object.ID{c1}, 1700020000, "tip\n")
	srv.refs.putDirect("refs/heads/main", c2)

	restrictedPeer := newRestrictedUploadPeer(t, srv, transport.ProtocolV2, false)

	// Local-only object stored ONLY in opts.Objects (with standalone opts.Quarantine having BaseObjects() == nil!).
	localOnlyBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("local-only-object-payload\n")))
	if err != nil {
		t.Fatal(err)
	}
	standaloneQuar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format: object.SHA1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = standaloneQuar.Discard() }()
	if standaloneQuar.BaseObjects() != nil {
		t.Fatalf("expected standalone quarantine BaseObjects() == nil")
	}

	// 2. Step 3: standalone opts.Quarantine (BaseObjects()==nil) + opts.Objects holding localOnlyBlob
	//    fast-paths without network fetch and preserves Quarantine in result!
	noNetPeer := &stubFetchPeer{
		format: object.SHA1,
		listing: transport.ListResult{
			Mode:   transport.TransferModeLocal,
			Format: object.SHA1,
			Refs:   []transport.ServedRef{{Name: reference.MustNewName("refs/heads/main"), ID: c2}},
		},
	}
	step3ComboOpts := remote.DefaultResolveRevisionOptions()
	step3ComboOpts.Quarantine = standaloneQuar
	step3ComboOpts.Objects = &narrowResolveObjectReader{
		objs: map[object.ID]object.Object{localOnlyBlob.ID(): localOnlyBlob},
	}
	resStep3Combo, err := remote.ResolveRevision(ctx, noNetPeer, localOnlyBlob.ID().String(), step3ComboOpts)
	if err != nil {
		t.Fatalf("Step 3 standalone Quarantine + Objects failed: %v", err)
	}
	if resStep3Combo.ID != localOnlyBlob.ID() || resStep3Combo.Kind != remote.ResolvedDirectOID || resStep3Combo.Fetched || resStep3Combo.Quarantine != standaloneQuar || noNetPeer.fetchCalls != 0 {
		t.Fatalf("unexpected Step 3 combo result: %+v fetchCalls=%d", resStep3Combo, noNetPeer.fetchCalls)
	}

	// 3. Step 4 pre-fetch check: narrow Reader-only opts.Objects fails fast with ErrCapabilityUnavailable BEFORE peer.Fetch!
	narrowStep4Opts := remote.DefaultResolveRevisionOptions()
	narrowStep4Opts.AllowTipSkeleton = true
	narrowStep4Opts.Objects = &narrowResolveObjectReader{
		objs: map[object.ID]object.Object{localOnlyBlob.ID(): localOnlyBlob},
	}
	c1Short := findUniquePrefix(c1, c2, t1, t2, localOnlyBlob.ID())
	_, err = remote.ResolveRevision(ctx, noNetPeer, c1Short, narrowStep4Opts)
	if !errors.Is(err, object.ErrCapabilityUnavailable) || noNetPeer.fetchCalls != 0 {
		t.Fatalf("expected fast-fail ErrCapabilityUnavailable with 0 fetchCalls, got err=%v fetchCalls=%d", err, noNetPeer.fetchCalls)
	}

	// 3b. Step 4 pre-fetch check: narrow Reader+Persister Quarantine.Staging() fails fast with ErrCapabilityUnavailable BEFORE peer.Fetch!
	narrowOpenerQuar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format: object.SHA1,
		Opener: transport.QuarantineOpenerFunc(func(_ context.Context, _ object.Format) (transport.QuarantineSession, error) {
			return transport.QuarantineSession{
				Store: &narrowResolveQuarantineStore{objs: make(map[object.ID]object.Object)},
			}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = narrowOpenerQuar.Discard() }()
	narrowStageOpts := remote.DefaultResolveRevisionOptions()
	narrowStageOpts.AllowTipSkeleton = true
	narrowStageOpts.Quarantine = narrowOpenerQuar
	_, err = remote.ResolveRevision(ctx, noNetPeer, c1Short, narrowStageOpts)
	if !errors.Is(err, object.ErrCapabilityUnavailable) || noNetPeer.fetchCalls != 0 {
		t.Fatalf("expected narrow Quarantine.Staging() fast-fail ErrCapabilityUnavailable with 0 fetchCalls, got err=%v fetchCalls=%d", err, noNetPeer.fetchCalls)
	}

	// 4. Step 4 post-fetch: standalone opts.Quarantine (BaseObjects()==nil) + Scanner-only opts.Objects
	//    resolves short prefix from opts.Objects AND detects cross-store AmbiguousPrefixError!
	// Construct a local blob colliding on first nibble with c1.
	targetNibble := c1.String()[:1]
	var collidingBlob object.Blob
	for i := range 256 {
		cand, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("collide-%d", i))))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if cand.ID() != c1 && cand.ID() != c2 && strings.HasPrefix(cand.ID().String(), targetNibble) {
			collidingBlob = cand
			break
		}
	}
	if collidingBlob == nil {
		t.Fatal("failed to construct colliding local blob")
	}

	scannerObjs := &scannerResolveObjectReader{
		objs: map[object.ID]object.Object{
			localOnlyBlob.ID(): localOnlyBlob,
			collidingBlob.ID(): collidingBlob,
		},
	}
	localShort := findUniquePrefix(localOnlyBlob.ID(), c1, c2, t1, t2, collidingBlob.ID())
	step4ComboOpts := remote.DefaultResolveRevisionOptions()
	step4ComboOpts.AllowTipSkeleton = true
	step4ComboOpts.MinPrefixLength = 1
	step4ComboOpts.Quarantine = standaloneQuar
	step4ComboOpts.Objects = scannerObjs

	resStep4Local, err := remote.ResolveRevision(ctx, restrictedPeer, localShort, step4ComboOpts)
	if err != nil {
		t.Fatalf("Step 4 standalone Quarantine + Scanner Objects (local match): %v", err)
	}
	if resStep4Local.ID != localOnlyBlob.ID() || resStep4Local.Kind != remote.ResolvedSkeletonPrefix || resStep4Local.Quarantine != standaloneQuar {
		t.Fatalf("unexpected Step 4 local match result: %+v", resStep4Local)
	}

	// Cross-store AmbiguousPrefixError between fetched quarantine (c1) and opts.Objects (collidingBlob):
	// Use a peer whose advertised tip c2 does NOT start with targetNibble if c2 also starts with targetNibble.
	if !strings.HasPrefix(c2.String(), targetNibble) {
		_, err = remote.ResolveRevision(ctx, restrictedPeer, targetNibble, step4ComboOpts)
		var ambErr *object.AmbiguousPrefixError
		if !errors.As(err, &ambErr) || !errors.Is(err, object.ErrAmbiguousPrefix) {
			t.Fatalf("expected cross-store AmbiguousPrefixError on %q, got %v", targetNibble, err)
		}
		if !slices.Contains(ambErr.Candidates, c1) || !slices.Contains(ambErr.Candidates, collidingBlob.ID()) {
			t.Fatalf("ambErr.Candidates = %v, expected both %s and %s", ambErr.Candidates, c1, collidingBlob.ID())
		}
	} else {
		// Find a 1-char nibble matching t1 (fetched into quarantine, unadvertised!) and construct a matching local blob.
		t1Nibble := t1.String()[:1]
		if strings.HasPrefix(c2.String(), t1Nibble) {
			// Use 2-char prefix of c1 that differs from c2!
			pfx2 := c1.String()[:2]
			for n := 2; n < 8 && strings.HasPrefix(c2.String(), pfx2); n++ {
				pfx2 = c1.String()[:n+1]
			}
			var col2 object.Blob
			for i := range 65536 {
				cand, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("col2-%d", i))))
				if cand.ID() != c1 && strings.HasPrefix(cand.ID().String(), pfx2) {
					col2 = cand
					break
				}
			}
			if col2 == nil {
				t.Fatalf("failed to find local blob matching prefix %q", pfx2)
			}
			scannerObjs.objs[col2.ID()] = col2
			_, err = remote.ResolveRevision(ctx, restrictedPeer, pfx2, step4ComboOpts)
			var ambErr *object.AmbiguousPrefixError
			if !errors.As(err, &ambErr) || !errors.Is(err, object.ErrAmbiguousPrefix) || !slices.Contains(ambErr.Candidates, c1) || !slices.Contains(ambErr.Candidates, col2.ID()) {
				t.Fatalf("expected cross-store AmbiguousPrefixError on %q, got %v", pfx2, err)
			}
		} else {
			var colT1 object.Blob
			for i := range 256 {
				cand, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("colT1-%d", i))))
				if cand.ID() != t1 && strings.HasPrefix(cand.ID().String(), t1Nibble) {
					colT1 = cand
					break
				}
			}
			if colT1 == nil {
				t.Fatalf("failed to find local blob matching prefix %q", t1Nibble)
			}
			scannerObjs.objs[colT1.ID()] = colT1
			_, err = remote.ResolveRevision(ctx, restrictedPeer, t1Nibble, step4ComboOpts)
			var ambErr *object.AmbiguousPrefixError
			if !errors.As(err, &ambErr) || !errors.Is(err, object.ErrAmbiguousPrefix) || !slices.Contains(ambErr.Candidates, t1) || !slices.Contains(ambErr.Candidates, colT1.ID()) {
				t.Fatalf("expected cross-store AmbiguousPrefixError on %q, got %v", t1Nibble, err)
			}
		}
	}
}

func TestDialAndResolveRevision(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-high-level",
		"REQ-porcelain-programmatic",
	)

	ctx := context.Background()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil context panic in DialAndResolveRevision")
			}
		}()
		var nilCtx context.Context
		_, _ = remote.DialAndResolveRevision(nilCtx, "https://example.com/repo.git", transport.DefaultDialOptions(), "HEAD", remote.DefaultResolveRevisionOptions())
	}()

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Empty URL and invalid options are rejected before checking ctx.Err() or dialing.
	if _, err := remote.DialAndResolveRevision(cancelledCtx, "", transport.DefaultDialOptions(), "HEAD", remote.DefaultResolveRevisionOptions()); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("DialAndResolveRevision(empty URL) = %v, want ErrInvalidRemotePlan", err)
	}
	if _, err := remote.DialAndResolveRevision(cancelledCtx, "https://example.com/repo.git", transport.DefaultDialOptions(), "", remote.DefaultResolveRevisionOptions()); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("DialAndResolveRevision(empty rev) = %v, want ErrInvalidRemotePlan", err)
	}
	if _, err := remote.DialAndResolveRevision(cancelledCtx, "https://example.com/repo.git", transport.DefaultDialOptions(), "HEAD", remote.DefaultResolveRevisionOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("DialAndResolveRevision(cancelledCtx) = %v, want context.Canceled", err)
	}

	srv := newTestRepo(object.SHA1)
	_, c2, tagID := buildSampleGraph(ctx, srv)
	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)

	resHead, err := remote.DialAndResolveRevision(ctx, rawURL, dialOpts, "HEAD", remote.DefaultResolveRevisionOptions())
	if err != nil {
		t.Fatalf("DialAndResolveRevision(HEAD): %v", err)
	}
	if resHead.ID != c2 || resHead.Kind != remote.ResolvedAdvertisedRef {
		t.Fatalf("unexpected DialAndResolveRevision(HEAD) = %+v, want %s", resHead, c2)
	}
	resTag, err := remote.DialAndResolveRevision(ctx, rawURL, dialOpts, "v1.0.0", remote.DefaultResolveRevisionOptions())
	if err != nil {
		t.Fatalf("DialAndResolveRevision(v1.0.0): %v", err)
	}
	if resTag.ID != tagID || resTag.PeeledID != c2 {
		t.Fatalf("unexpected DialAndResolveRevision(v1.0.0) = %+v", resTag)
	}
}
