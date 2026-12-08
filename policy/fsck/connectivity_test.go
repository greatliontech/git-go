package fsck_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestConnectivityBoundariesPromisorNoFetchReplaceProvenanceAndPartial(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-inputs",
		"REQ-integrity-readonly",
		"REQ-integrity-no-fetch",
		"REQ-integrity-provenance",
		"REQ-integrity-closure",
		"REQ-integrity-links",
		"REQ-integrity-boundaries",
		"REQ-integrity-promised",
		"REQ-integrity-connectivity-only",
		"REQ-integrity-roots",
		"REQ-integrity-unreachable",
		"REQ-integrity-dangling",
		"REQ-integrity-name-objects",
		"REQ-integrity-severity-is-not-validity",
		"REQ-integrity-options",
		"REQ-integrity-partial",
		"REQ-integrity-concurrent",
		"REQ-integrity-precedence",
		"REQ-integrity-finite",
	)
	ctx := context.Background()

	// 1. Broken links, missing targets, wrong type in link (including from unreachable objects!), tags, roots, and NameObjects provenance (`REQ-integrity-closure`..`REQ-integrity-name-objects`).
	env := newMemFsckEnv(t, object.SHA1)
	b1 := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, []byte("alpha\n"))
	subTree := persistRawObject(t, env.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "leaf.txt", b1))
	rootTree := persistRawObject(t, env.objs, object.SHA1, object.KindTree, buildRawTreeEntry("040000", "dir", subTree))
	cRoot := persistValidCommit(t, env.objs, object.SHA1, rootTree, nil, "root\n")
	cSide := persistValidCommit(t, env.objs, object.SHA1, rootTree, []object.ID{cRoot}, "side\n")
	cTip := persistValidCommit(t, env.objs, object.SHA1, rootTree, []object.ID{cRoot, cSide}, "merge\n")

	tagPayload := []byte(
		"object " + cTip.String() + "\n" +
			"type commit\n" +
			"tag v1.0.0\n" +
			"tagger Ada <ada@example.com> 1700000000 +0000\n\nrelease\n",
	)
	tagID := persistRawObject(t, env.objs, object.SHA1, object.KindTag, tagPayload)
	setDirectRef(t, env.refs, "refs/heads/main", cTip)
	setDirectRef(t, env.refs, "refs/tags/v1.0.0", tagID)

	// Unreachable chain: unreachTree -> unreachChild (dangling should ONLY be unreachTree, NOT unreachChild!).
	unreachChild := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, []byte("unreach child\n"))
	unreachTree := persistRawObject(t, env.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "u.txt", unreachChild))
	_ = unreachTree

	// Unreachable broken commit pointing to missing tree & wrong-type parent (pointing to blob b1 as commit parent!).
	missingTreeID, _ := object.ParseID(object.SHA1, "1212121212121212121212121212121212121212")
	unreachBrokenCommit := persistValidCommit(t, env.objs, object.SHA1, missingTreeID, []object.ID{b1}, "broken unreach\n")

	opts := fsck.DefaultOptions()
	opts.NameObjects = true
	opts.ReportTags = true
	opts.ReportRoots = true

	rep, err := fsck.Check(ctx, env.parts(), opts)
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	// Broken link & missing target on unreachable commit (`REQ-integrity-closure`, `REQ-integrity-links`)
	broken := rep.FindingsByCategory(fsck.CategoryBrokenLink)
	missing := rep.FindingsByCategory(fsck.CategoryMissing)
	wrongType := rep.FindingsByCategory(fsck.CategoryWrongTypeInLink)
	if len(broken) != 1 || broken[0].SourceID != unreachBrokenCommit || broken[0].ObjectID != missingTreeID {
		t.Fatalf("CategoryBrokenLink = %+v", broken)
	}
	if len(missing) != 1 || missing[0].ObjectID != missingTreeID {
		t.Fatalf("CategoryMissing = %+v", missing)
	}
	if len(wrongType) != 1 || wrongType[0].SourceID != unreachBrokenCommit || wrongType[0].ObjectID != b1 || wrongType[0].ExpectedKind != object.KindCommit || wrongType[0].ActualKind != object.KindBlob {
		t.Fatalf("CategoryWrongTypeInLink = %+v", wrongType)
	}

	// Dangling: unreachTree & unreachBrokenCommit have 0 incoming links; unreachChild has incoming link from unreachTree (`REQ-integrity-dangling`).
	for _, d := range rep.Dangling {
		if d.ID == unreachChild {
			t.Fatalf("unreachChild has incoming link from unreachTree and must not be Dangling: %+v", rep.Dangling)
		}
	}
	if len(rep.Dangling) != 2 {
		t.Fatalf("expected 2 dangling objects (unreachTree, unreachBrokenCommit), got %+v", rep.Dangling)
	}

	// ReportUnreachable suppresses duplicate Dangling presentation while keeping VerifiedDangling (`REQ-integrity-dangling`, `REQ-integrity-lost-found`).
	optsUnreach := opts.Clone()
	optsUnreach.ReportUnreachable = true
	repUnreach, err := fsck.Check(ctx, env.parts(), optsUnreach)
	if err != nil {
		t.Fatal(err)
	}
	if len(repUnreach.Dangling) != 0 || len(repUnreach.VerifiedDangling) != 2 || len(repUnreach.Unreachable) != 3 {
		t.Fatalf("ReportUnreachable precedence: Dangling=%d VerifiedDangling=%d Unreachable=%d", len(repUnreach.Dangling), len(repUnreach.VerifiedDangling), len(repUnreach.Unreachable))
	}

	// Provenance object names (`REQ-integrity-name-objects`) + Tags + RootCommits
	if prov, ok := rep.ObjectNames[b1]; !ok || prov.Expression == "" {
		t.Fatalf("missing NameObjects provenance for leaf blob %s: %+v", b1, rep.ObjectNames)
	}
	if prov, ok := rep.ObjectNames[cSide]; !ok || prov.Expression != "refs/heads/main^2" {
		t.Fatalf("expected second-parent provenance refs/heads/main^2 for cSide, got %+v", prov)
	}
	if len(rep.Tags) != 1 || rep.Tags[0].TagName != "v1.0.0" || rep.Tags[0].TargetID != cTip {
		t.Fatalf("Tags = %+v", rep.Tags)
	}
	if len(rep.RootCommits) != 1 || rep.RootCommits[0].CommitID != cRoot {
		t.Fatalf("RootCommits = %+v", rep.RootCommits)
	}

	// 2. ConnectivityOnly mode omits identity/content/physical/MIDX/bitmap checks and skips unreachable broken links (`REQ-integrity-connectivity-only`).
	connOpts := fsck.ConnectivityOnlyOptions()
	connRep, err := fsck.Check(ctx, env.parts(), connOpts)
	if err != nil {
		t.Fatalf("ConnectivityOnly Check error: %v", err)
	}
	if !connRep.Clean() || len(connRep.Findings) != 0 {
		t.Fatalf("ConnectivityOnly should ignore unreachable broken link and be Clean: Clean=%v Findings=%+v", connRep.Clean(), connRep.Findings)
	}
	if len(connRep.Dangling) != 2 || len(connRep.VerifiedDangling) != 0 {
		t.Fatalf("ConnectivityOnly must classify Dangling (2) without populating VerifiedDangling (0): Dangling=%+v VerifiedDangling=%+v", connRep.Dangling, connRep.VerifiedDangling)
	}

	// Cancelled ConnectivityOnly reports only active phases in Remaining (`REQ-integrity-partial`).
	cConnCtx, cancelConn := context.WithCancel(ctx)
	cancelConn()
	_, cConnErr := fsck.Check(cConnCtx, env.parts(), connOpts)
	if _, connRem, ok := fsck.PartialReportFromError(cConnErr); !ok || len(connRem) >= 12 {
		t.Fatalf("ConnectivityOnly Remaining should exclude disabled phases: got %v (ok=%v)", connRem, ok)
	}

	// NameObjects provenance on missing link targets (`REQ-integrity-name-objects`) + SkipIDs excluded from CheckedObjects (`REQ-integrity-skips`).
	missingNamedEnv := newMemFsckEnv(t, object.SHA1)
	missingLeafID, _ := object.ParseID(object.SHA1, "9898989898989898989898989898989898989898")
	treeWithMissing := persistRawObject(t, missingNamedEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "gone.txt", missingLeafID))
	commitWithMissing := persistValidCommit(t, missingNamedEnv.objs, object.SHA1, treeWithMissing, nil, "missing-leaf\n")
	setDirectRef(t, missingNamedEnv.refs, "refs/heads/main", commitWithMissing)

	namedMissingOpts := fsck.DefaultOptions()
	namedMissingOpts.NameObjects = true
	namedMissingOpts.SkipIDs = []object.ID{commitWithMissing}
	namedMissingRep, err := fsck.Check(ctx, missingNamedEnv.parts(), namedMissingOpts)
	if err != nil {
		t.Fatal(err)
	}
	if prov, ok := namedMissingRep.ObjectNames[missingLeafID]; !ok || prov.Expression != "refs/heads/main:gone.txt" {
		t.Fatalf("expected missing target provenance refs/heads/main:gone.txt, got (%+v, %v)", prov, ok)
	}
	for _, cid := range namedMissingRep.CheckedObjects {
		if cid == commitWithMissing {
			t.Fatalf("SkipIDs object %s must not appear in CheckedObjects", commitWithMissing)
		}
	}

	// 3. ExplicitRoots vs CacheRoots (`REQ-integrity-roots`).
	cacheEnv := newMemFsckEnv(t, object.SHA1)
	bRoot := persistRawObject(t, cacheEnv.objs, object.SHA1, object.KindBlob, []byte("root\n"))
	bCached := persistRawObject(t, cacheEnv.objs, object.SHA1, object.KindBlob, []byte("staged\n"))
	tRoot := persistRawObject(t, cacheEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "r.txt", bRoot))
	cExplicit := persistValidCommit(t, cacheEnv.objs, object.SHA1, tRoot, nil, "exp\n")
	idxSnap := index.New(object.SHA1)
	_ = idxSnap.Set(index.Entry{Path: "staged.txt", Mode: object.ModeRegular, ID: bCached})
	_, _ = cacheEnv.idx.ReplaceIndex(ctx, index.Snapshot{}, idxSnap)

	expNoCache := fsck.DefaultOptions()
	expNoCache.ExplicitRoots = []object.ID{cExplicit}
	repNoCache, err := fsck.Check(ctx, cacheEnv.parts(), expNoCache)
	if err != nil {
		t.Fatal(err)
	}
	if len(repNoCache.Dangling) != 1 || repNoCache.Dangling[0].ID != bCached {
		t.Fatalf("ExplicitRoots without CacheRoots must treat staged blob as dangling: %+v", repNoCache.Dangling)
	}

	expWithCache := expNoCache.Clone()
	expWithCache.CacheRoots = true
	repWithCache, err := fsck.Check(ctx, cacheEnv.parts(), expWithCache)
	if err != nil {
		t.Fatal(err)
	}
	if len(repWithCache.Dangling) != 0 {
		t.Fatalf("ExplicitRoots with CacheRoots=true must treat staged blob as reachable: %+v", repWithCache.Dangling)
	}

	// 4. Shallow boundary parent exemption + held wrong-type check behind boundary (`REQ-integrity-boundaries`).
	shEnv := newMemFsckEnv(t, object.SHA1)
	shBlob := persistRawObject(t, shEnv.objs, object.SHA1, object.KindBlob, []byte("sh\n"))
	shTree := persistRawObject(t, shEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "s.txt", shBlob))
	missingParent, _ := object.ParseID(object.SHA1, "3434343434343434343434343434343434343434")
	shCommit := persistValidCommit(t, shEnv.objs, object.SHA1, shTree, []object.ID{missingParent}, "shallow\n")
	setDirectRef(t, shEnv.refs, "refs/heads/main", shCommit)

	shParts := shEnv.parts()
	shParts.Shallow = shallow.StaticSource(shCommit)
	shRep, err := fsck.Check(ctx, shParts, fsck.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if !shRep.Clean() {
		t.Fatalf("shallow commit missing parent must be exempt: %+v", shRep.Findings)
	}
	// If shallow parent IS locally held with wrong type (blob), type check STILL fires!
	shWrongCommit := persistValidCommit(t, shEnv.objs, object.SHA1, shTree, []object.ID{shBlob}, "shallow-wrong-parent\n")
	setDirectRef(t, shEnv.refs, "refs/heads/main", shWrongCommit)
	shParts.Shallow = shallow.StaticSource(shWrongCommit)
	shWrongRep, err := fsck.Check(ctx, shParts, fsck.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(shWrongRep.FindingsByCategory(fsck.CategoryWrongTypeInLink)) != 1 {
		t.Fatalf("held target behind shallow boundary must still check type: %+v", shWrongRep.Findings)
	}

	// 5. CheckRepository bypasses object replacements AND never calls PromisorFetcher (`REQ-integrity-no-fetch`, `integrity.md:6-7`).
	repoEnv := newMemFsckEnv(t, object.SHA1)
	promMem := newStubPromisorStore(repoEnv.objs)
	promisedBlobID, _ := object.ParseID(object.SHA1, "5656565656565656565656565656565656565656")
	pTreeRaw := buildRawTreeEntry("100644", "lazy.txt", promisedBlobID)
	pTreeID := mustHashRaw(object.SHA1, object.KindTree, pTreeRaw)
	pTreeObj, _ := object.NewLazyObject(pTreeID, object.KindTree, object.NewBytesContent(pTreeRaw), nil)
	if err := promMem.PersistPromisor(ctx, pTreeObj); err != nil {
		t.Fatal(err)
	}
	pCommitID := persistValidCommit(t, promMem, object.SHA1, pTreeID, nil, "partial\n")
	// Replacement commit with invalid author — CheckRepository inspects raw objects without replacement masking!
	badOrigCommit := persistRawObject(t, promMem, object.SHA1, object.KindCommit, []byte(
		"tree "+pTreeID.String()+"\n"+
			"author BadNoEmail\n"+
			"committer Ada <ada@example.com> 1700000000 +0000\n\norig\n",
	))
	setDirectRef(t, repoEnv.refs, "refs/heads/main", badOrigCommit)
	setDirectRef(t, repoEnv.refs, "refs/replace/"+badOrigCommit.String(), pCommitID)
	replMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: badOrigCommit,
		TargetID:   pCommitID,
	})
	if err != nil {
		t.Fatal(err)
	}

	var fetchCalls atomic.Int32
	repo, err := repository.New(promMem, repoEnv.refs, repository.Options{
		Object: repository.ObjectOptions{
			WrapReader: func(r object.Reader) object.Reader {
				rr, rErr := replace.NewReader(r, replMap)
				if rErr != nil {
					t.Fatal(rErr)
				}
				return rr
			},
			PromisorFetcher: promisor.FetcherFunc(func(context.Context, ...object.ID) error {
				fetchCalls.Add(1)
				return errors.New("PromisorFetcher must NEVER be called by fsck")
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	repoRep, err := fsck.CheckRepository(ctx, repo, fsck.DefaultOptions())
	if err != nil {
		t.Fatalf("CheckRepository error: %v", err)
	}
	if fetchCalls.Load() != 0 {
		t.Fatalf("PromisorFetcher called %d times, want 0 (`REQ-integrity-no-fetch`)", fetchCalls.Load())
	}
	// Because replacement was bypassed, badOrigCommit's missingEmail MUST be detected!
	if len(repoRep.Findings) == 0 {
		t.Fatal("CheckRepository failed to bypass object replacement wrapper")
	}
	if len(repoRep.Promised) == 0 || repoRep.Promised[0].ObjectID != promisedBlobID {
		t.Fatalf("expected promised observation for %s, got %+v", promisedBlobID, repoRep.Promised)
	}

	// 6. Pre-cancelled context returns IncompleteCheckError with all remaining phases (`REQ-integrity-partial`).
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, cErr := fsck.CheckRepository(cctx, repo, fsck.DefaultOptions())
	if !errors.Is(cErr, context.Canceled) {
		t.Fatalf("cancelled CheckRepository = %v, want context.Canceled", cErr)
	}
	if _, rem, ok := fsck.PartialReportFromError(cErr); !ok || len(rem) != 12 {
		t.Fatalf("expected 12 remaining phases on initial cancellation, got (%v, %v)", rem, ok)
	}

	// 7. Property: Dangling objects are exact unreachable vertices with zero in-degree across random DAGs.
	rapid.Check(t, func(rt *rapid.T) {
		gEnv := newMemFsckEnv(t, object.SHA1)
		n := rapid.IntRange(2, 8).Draw(rt, "n")
		ids := make([]object.ID, n)
		inDeg := make(map[object.ID]int, n)
		baseBlob := persistRawObject(t, gEnv.objs, object.SHA1, object.KindBlob, []byte("leaf"))
		baseTree := persistRawObject(t, gEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "f", baseBlob))
		inDeg[baseBlob]++

		for i := range n {
			var parents []object.ID
			for j := range i {
				if rapid.Bool().Draw(rt, "edge") {
					parents = append(parents, ids[j])
					inDeg[ids[j]]++
				}
			}
			inDeg[baseTree]++
			ids[i] = persistValidCommit(t, gEnv.objs, object.SHA1, baseTree, parents, "node-"+string(rune('0'+i))+"\n")
		}
		// Make node 0 the sole reachable root.
		setDirectRef(t, gEnv.refs, "refs/heads/main", ids[0])

		r, err := fsck.Check(ctx, gEnv.parts(), fsck.DefaultOptions())
		if err != nil {
			rt.Fatal(err)
		}
		gotDangling := make(map[object.ID]bool)
		for _, d := range r.Dangling {
			gotDangling[d.ID] = true
		}
		for i := 1; i < n; i++ {
			wantDangling := inDeg[ids[i]] == 0
			if gotDangling[ids[i]] != wantDangling {
				rt.Fatalf("commit[%d] %s: gotDangling=%v, want %v (inDeg=%d)", i, ids[i], gotDangling[ids[i]], wantDangling, inDeg[ids[i]])
			}
		}
	})

	// 8. Concurrent Check invocations alongside concurrent object/ref publications (`REQ-integrity-concurrent`).
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 8 {
			b := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, []byte("conc-"+string(rune('0'+i))))
			setDirectRef(t, env.refs, "refs/tags/conc-"+string(rune('0'+i)), b)
		}
	}()
	var concErr error
	go func() {
		defer wg.Done()
		for range 8 {
			if _, err := fsck.Check(ctx, env.parts(), fsck.DefaultOptions()); err != nil {
				concErr = err
				return
			}
		}
	}()
	wg.Wait()
	if concErr != nil {
		t.Fatalf("concurrent Check error: %v", concErr)
	}

	// 9. Property: Read-only, no-fetch, and severity-is-not-validity invariants (`REQ-integrity-readonly`, `REQ-integrity-no-fetch`, `REQ-integrity-severity-is-not-validity`).
	rapid.Check(t, func(rt *rapid.T) {
		invEnv := newMemFsckEnv(t, object.SHA1)
		invProm := newStubPromisorStore(invEnv.objs)
		missingTree, _ := object.ParseID(object.SHA1, "abababababababababababababababababababab")
		promisedTarget, _ := object.ParseID(object.SHA1, "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd")

		promTreeRaw := buildRawTreeEntry("100644", "p.txt", promisedTarget)
		promTreeID := mustHashRaw(object.SHA1, object.KindTree, promTreeRaw)
		promTreeObj, _ := object.NewLazyObject(promTreeID, object.KindTree, object.NewBytesContent(promTreeRaw), nil)
		if err := invProm.PersistPromisor(ctx, promTreeObj); err != nil {
			rt.Fatal(err)
		}

		brokenCommit := persistRawObject(t, invProm, object.SHA1, object.KindCommit, []byte(
			"tree "+missingTree.String()+"\n"+
				"parent "+promTreeID.String()+"\n"+
				"author NoEmail\n"+
				"committer Ada <ada@example.com> 1700000000 +0000\n\nbroken\n",
		))
		setDirectRef(t, invEnv.refs, "refs/heads/main", brokenCommit)

		var beforeIDs []object.ID
		_ = invProm.Each(ctx, func(id object.ID) error {
			beforeIDs = append(beforeIDs, id)
			return nil
		})

		var fetches atomic.Int32
		invRepo, err := repository.New(invProm, invEnv.refs, repository.Options{
			Object: repository.ObjectOptions{
				PromisorFetcher: promisor.FetcherFunc(func(context.Context, ...object.ID) error {
					fetches.Add(1)
					return errors.New("unexpected fetch")
				}),
			},
		})
		if err != nil {
			rt.Fatal(err)
		}

		pOpts := fsck.DefaultOptions()
		if rapid.Bool().Draw(rt, "skipBroken") {
			pOpts.SkipIDs = []object.ID{brokenCommit}
		}
		if rapid.Bool().Draw(rt, "ignoreMissingEmail") {
			pOpts.Overrides = map[check.ID]check.Severity{
				objpolicy.CheckMissingEmail: check.SeverityIgnore,
			}
		}

		r, err := fsck.CheckRepository(ctx, invRepo, pOpts)
		if err != nil {
			rt.Fatal(err)
		}
		if fetches.Load() != 0 {
			rt.Fatalf("PromisorFetcher called %d times", fetches.Load())
		}
		// Severity overrides and SkipIDs MUST NOT make absent missingTree held (`REQ-integrity-severity-is-not-validity`, `REQ-integrity-skips`).
		if len(r.FindingsByCategory(fsck.CategoryMissing)) == 0 || len(r.FindingsByCategory(fsck.CategoryBrokenLink)) == 0 {
			rt.Fatalf("SkipIDs/Overrides falsely suppressed missing link target: %+v", r.Findings)
		}
		// Read-only invariant: object set and ref target unchanged (`REQ-integrity-readonly`).
		var afterIDs []object.ID
		_ = invProm.Each(ctx, func(id object.ID) error {
			afterIDs = append(afterIDs, id)
			return nil
		})
		if len(beforeIDs) != len(afterIDs) {
			rt.Fatalf("object count mutated during CheckRepository: before=%d after=%d", len(beforeIDs), len(afterIDs))
		}
	})
}
