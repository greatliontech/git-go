package bitmap_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func mustLoadCommit(t testing.TB, ctx context.Context, r object.Reader, id object.ID) object.Commit {
	t.Helper()
	obj, err := r.Object(ctx, id)
	if err != nil {
		t.Fatalf("Object(%s): %v", id, err)
	}
	return obj.(object.Commit)
}

func collectObjectWalk(
	ctx context.Context,
	objs object.Reader,
	def revision.ObjectWalkDefinition,
) ([]revision.ObjectWalkEntry, revision.ObjectWalkReport, error) {
	var entries []revision.ObjectWalkEntry
	rep, err := revision.WalkObjects(ctx, objs, def, func(e revision.ObjectWalkEntry) error {
		entries = append(entries, e)
		return nil
	})
	return entries, rep, err
}

func entryIDSet(entries []revision.ObjectWalkEntry) []object.ID {
	ids := make([]object.ID, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	object.SortIDs(ids)
	return ids
}

func commitSequence(entries []revision.ObjectWalkEntry) []object.ID {
	var out []object.ID
	for _, e := range entries {
		if e.Kind == object.KindCommit {
			out = append(out, e.ID)
		}
	}
	return out
}

func TestWalkReaderDiscoveryRestoreHistoryFiltersAndPseudoMerges(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-difference",
		"REQ-bitmap-fallback",
		"REQ-bitmap-walk-eligibility",
		"REQ-bitmap-commit-order",
		"REQ-bitmap-paths",
		"REQ-bitmap-filter",
		"REQ-bitmap-filter-combine",
		"REQ-bitmap-filter-fallback",
		"REQ-bitmap-pseudo-use",
		"REQ-bitmap-boundary-traversal",
		"REQ-bitmap-correspondence",
		"REQ-bitmap-entry-set",
		"REQ-bitmap-walk-endings",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)

	// 3-commit restore history:
	// c1 adds restore.txt ("hello-restored") and base.txt ("b")
	// c2 deletes restore.txt (keeps base.txt)
	// c3 restores restore.txt ("hello-restored")
	c1 := makeCommit(t, store, 100, nil, map[string]string{
		"base.txt":    "b",
		"restore.txt": "hello-restored",
	}, "c1\n")
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, map[string]string{
		"base.txt": "b",
	}, "c2\n")
	c3 := makeCommit(t, store, 300, []object.Commit{c2}, map[string]string{
		"base.txt":    "b",
		"restore.txt": "hello-restored",
	}, "c3\n")

	// Branch commits for pseudo-merge testing (cBranch1 and cBranch2 have NO ordinary bitmaps).
	cBranch1 := makeCommit(t, store, 250, []object.Commit{c1}, map[string]string{
		"base.txt": "b",
		"pm1.txt":  "pseudo-member-1-exclusive",
	}, "pm1\n")
	cBranch2 := makeCommit(t, store, 260, []object.Commit{c1}, map[string]string{
		"base.txt": "b",
		"pm2.txt":  "pseudo-member-2-exclusive-long-payload",
	}, "pm2\n")
	tg := makeTag(t, store, "v-pm2", cBranch2, 265)

	packedIDs := store.allIDs()
	_, space := buildPackIndexAndSpace(t, object.SHA1, packedIDs, 0x42)

	// Add an unpacked ("loose") commit on top of cBranch1 & cBranch2 AFTER building the pack space!
	cLooseMerge := makeCommit(t, store, 400, []object.Commit{cBranch1, cBranch2}, map[string]string{
		"base.txt":  "b",
		"pm1.txt":   "pseudo-member-1-exclusive",
		"pm2.txt":   "pseudo-member-2-exclusive-long-payload",
		"loose.txt": "outside-pack-target",
	}, "loose-merge\n")

	compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	// Only c2 and c3 get ordinary bitmaps; cBranch1 and cBranch2 are covered ONLY by a single 2-member pseudo-merge!
	wOpts.SelectedCommits = []object.ID{c2.ID(), c3.ID()}
	wOpts.RegexCompiler = compiler
	wOpts.References = []bitmap.ReferenceTip{
		{Name: "refs/remotes/origin/b1", TargetID: cBranch1.ID()},
		{Name: "refs/remotes/origin/b2", TargetID: cBranch2.ID()},
	}
	wOpts.PseudoMergeGroups = []bitmap.PseudoMergeGroup{
		{
			Name:           "origin",
			Pattern:        "refs/remotes/origin/",
			Decay:          1,
			SampleRate:     1,
			StableCutoff:   500,
			UnstableCutoff: 500,
			MaxMerges:      8,
			StableSize:     8,
		},
	}

	built, err := bitmap.Build(ctx, store, space, wOpts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if built.PseudoMergeCount != 1 {
		t.Fatalf("PseudoMergeCount = %d, want 1", built.PseudoMergeCount)
	}

	wrapped, err := bitmap.WrapReader(store, built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader: %v", err)
	}

	// 1. Restore history c3 ^c2:
	// Unaccelerated ExclusionPlain yields 3 objects; wrapped bitmap reader auto-discovered by WalkObjects yields 1 object (c3) with PathsUnavailable=true!
	c3Bound := mustLoadCommit(t, ctx, wrapped, c3.ID())
	c2Bound := mustLoadCommit(t, ctx, wrapped, c2.ID())
	if object.BoundReader(c3Bound) != wrapped {
		t.Fatalf("BoundReader(wrapped.Object) = %#v, want wrapped *bitmap.Reader", object.BoundReader(c3Bound))
	}
	plainEntries, _, err := collectObjectWalk(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}, Excludes: []object.Commit{c2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plainEntries) != 3 {
		t.Fatalf("unaccelerated restore plain walk len = %d, want 3", len(plainEntries))
	}

	bmEntries, bmRep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3Bound}, Excludes: []object.Commit{c2Bound}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bmRep.PathsUnavailable || len(bmEntries) != 1 || bmEntries[0].ID != c3.ID() {
		t.Fatalf("accelerated restore walk: PathsUnavailable=%v entries=%+v, want [c3]", bmRep.PathsUnavailable, bmEntries)
	}

	// 2. ObjectPathsRequired bypasses bitmap accelerator and yields path-bearing entries.
	reqPathEntries, reqPathRep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3Bound}, Excludes: []object.Commit{c2Bound}},
		Options: revision.ObjectWalkOptions{PathMode: revision.ObjectPathsRequired},
	})
	if err != nil {
		t.Fatal(err)
	}
	if reqPathRep.PathsUnavailable || len(reqPathEntries) != 3 {
		t.Fatalf("ObjectPathsRequired should fall back to path-bearing walk: rep=%+v len=%d", reqPathRep, len(reqPathEntries))
	}

	// 3. Pseudo-merge soundness (REQ-bitmap-pseudo-use):
	// Walking ONLY cBranch1 must NOT fire the {cBranch1, cBranch2} pseudo-merge (must not leak pm2.txt)!
	cBranch1Bound := mustLoadCommit(t, ctx, wrapped, cBranch1.ID())
	pmSingleEntries, pmSingleRep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cBranch1Bound}},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pmSingleRep.PathsUnavailable {
		t.Fatal("expected bitmap acceleration to run on cBranch1")
	}
	unaccelSingle, _, err := collectObjectWalk(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cBranch1}},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(entryIDSet(pmSingleEntries), entryIDSet(unaccelSingle)) {
		t.Fatal("single member walk leaked objects from unsatisfied pseudo-merge")
	}

	// Walking cLooseMerge (which is outside the pack and reaches BOTH cBranch1 and cBranch2)
	// satisfies the pseudo-merge during fill-in traversal AND includes loose objects + tag root!
	cLooseBound := mustLoadCommit(t, ctx, wrapped, cLooseMerge.ID())
	pmBothEntries, pmBothRep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{cLooseBound},
			Excludes: []object.Commit{mustLoadCommit(t, ctx, wrapped, c1.ID())},
			Options:  revision.WalkOptions{Order: revision.OrderTopological, Reverse: true},
		},
		Roots:   []revision.ExplicitRoot{revision.ExplicitIDRoot(tg.ID())},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pmBothRep.PathsUnavailable {
		t.Fatal("expected bitmap acceleration on cLooseMerge")
	}
	unaccelBoth, _, err := collectObjectWalk(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{cLooseMerge},
			Excludes: []object.Commit{c1},
			Options:  revision.WalkOptions{Order: revision.OrderTopological, Reverse: true},
		},
		Roots:   []revision.ExplicitRoot{revision.ExplicitIDRoot(tg.ID())},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(entryIDSet(pmBothEntries), entryIDSet(unaccelBoth)) {
		t.Fatal("pseudo-merge + loose tip + tag root set differed from exact walk")
	}
	if !slices.Equal(commitSequence(pmBothEntries), commitSequence(unaccelBoth)) {
		t.Fatalf("commit order mismatch: got %v, want %v", commitSequence(pmBothEntries), commitSequence(unaccelBoth))
	}

	// 4. BoundaryTraversal option on uncovered excluded tip cBranch1 (`cLooseMerge ^cBranch1`).
	btOpts := bitmap.DefaultReaderOptions()
	btOpts.BoundaryTraversal = true
	btWrapped, err := bitmap.WrapReader(store, built.Family, btOpts)
	if err != nil {
		t.Fatal(err)
	}
	btEntries, btRep, err := collectObjectWalk(ctx, btWrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{mustLoadCommit(t, ctx, btWrapped, cLooseMerge.ID())},
			Excludes: []object.Commit{mustLoadCommit(t, ctx, btWrapped, cBranch1.ID())},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !btRep.PathsUnavailable {
		t.Fatal("expected BoundaryTraversal walk to accelerate")
	}
	exactDiff, _, err := collectObjectWalk(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cLooseMerge}, Excludes: []object.Commit{cBranch1}},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Every object in exactDiff must be present in btEntries (REQ-object-walk-lower-bound).
	btMap := make(map[object.ID]bool, len(btEntries))
	for _, e := range btEntries {
		btMap[e.ID] = true
	}
	for _, want := range exactDiff {
		if !btMap[want.ID] {
			t.Fatalf("BoundaryTraversal omitted required object %s (%s)", want.ID, want.Kind)
		}
	}

	// 5. Bitmap-applicable filters + provided-root bypass vs fallback filters.
	fBlobLimit, _ := revision.FilterBlobLimit(25)
	fTree0, _ := revision.FilterTreeDepth(0)
	fObjBlob, _ := revision.FilterObjectType(object.KindBlob)
	fCombine, _ := revision.ParseFilterSpec(ctx, object.SHA1, "combine:blob:limit=30+object:type=blob", revision.DefaultParseFilterOptions())

	explicitLargeBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("pseudo-member-2-exclusive-long-payload"))
	for _, filterCase := range []struct {
		name           string
		filter         revision.ObjectFilter
		filterProvided bool
	}{
		{"blob:none", revision.FilterBlobNone(), false},
		{"blob:none-filter-provided", revision.FilterBlobNone(), true},
		{"blob:limit=25", fBlobLimit, false},
		{"tree:0", fTree0, false},
		{"object:type=blob", fObjBlob, false},
		{"combine", fCombine, false},
	} {
		t.Run(filterCase.name, func(t *testing.T) {
			def := revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{cLooseBound}},
				Roots:   []revision.ExplicitRoot{revision.ExplicitIDRoot(explicitLargeBlob.ID())},
				Options: revision.ObjectWalkOptions{
					Filter:                filterCase.filter,
					FilterProvidedObjects: filterCase.filterProvided,
					Exclusion:             revision.ExclusionExact,
				},
			}
			gotEntries, gotRep, err := collectObjectWalk(ctx, wrapped, def)
			if err != nil {
				t.Fatal(err)
			}
			if !gotRep.PathsUnavailable {
				t.Fatalf("expected filter %s to accelerate", filterCase.name)
			}

			defPlain := def
			defPlain.Commits.Starts = []object.Commit{cLooseMerge}
			wantEntries, _, err := collectObjectWalk(ctx, store, defPlain)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(entryIDSet(gotEntries), entryIDSet(wantEntries)) {
				t.Fatalf("filter %s mismatch:\ngot:  %v\nwant: %v", filterCase.name, entryIDSet(gotEntries), entryIDSet(wantEntries))
			}
		})
	}

	// Fallback cases: tree:1, sparse selection, ReportOmitted with blob:none, FirstParent, active replace, active shallow.
	fTree1, _ := revision.FilterTreeDepth(1)
	_, tree1Rep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3Bound}},
		Options: revision.ObjectWalkOptions{Filter: fTree1},
	})
	if err != nil || tree1Rep.PathsUnavailable {
		t.Fatalf("tree:1 should fall back to path-bearing walk: rep=%+v err=%v", tree1Rep, err)
	}

	sparseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("base.txt\n"))
	if err != nil {
		t.Fatal(err)
	}
	store.putWire(t, sparseBlob)
	fSparse, err := revision.FilterSparseBlob(sparseBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	_, sparseRep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3Bound}},
		Options: revision.ObjectWalkOptions{
			Filter:              fSparse,
			SparsePatternParser: wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions()),
		},
	})
	if err != nil || sparseRep.PathsUnavailable {
		t.Fatalf("sparse filter should fall back: rep=%+v err=%v", sparseRep, err)
	}

	_, omitRep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3Bound}},
		Options: revision.ObjectWalkOptions{Filter: revision.FilterBlobNone(), ReportOmitted: true},
	})
	if err != nil || omitRep.PathsUnavailable || len(omitRep.Omitted) == 0 {
		t.Fatalf("ReportOmitted+blob:none should fall back and populate Omitted: rep=%+v err=%v", omitRep, err)
	}

	// Active replacement overlay above wrapped reader prevents bitmap shortcut.
	cReplRoot := makeCommit(t, store, 50, nil, map[string]string{"repl.txt": "replaced"}, "repl\n")
	replMap, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: c1.ID(), TargetID: cReplRoot.ID()})
	if err != nil {
		t.Fatal(err)
	}
	replReader, err := replace.NewReader(wrapped, replMap)
	if err != nil {
		t.Fatal(err)
	}
	_, replRep, err := collectObjectWalk(ctx, replReader, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c3, replReader).(object.Commit)}},
	})
	if err != nil || replRep.PathsUnavailable {
		t.Fatalf("active replacement overlay must bypass bitmap accelerator: rep=%+v err=%v", replRep, err)
	}

	// Active shallow boundary prevents bitmap shortcut.
	shallowReader := shallow.WithBoundaries(wrapped, []object.ID{c2.ID()})
	_, shallowRep, err := collectObjectWalk(ctx, shallowReader, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{object.BindReader(c3, shallowReader).(object.Commit)}},
	})
	if err != nil || shallowRep.PathsUnavailable || !shallowRep.Shallow {
		t.Fatalf("active shallow boundary must bypass bitmap accelerator: rep=%+v err=%v", shallowRep, err)
	}
}

func TestWalkTrustModesDamagePolicyAndStoreAuthority(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-authority",
		"REQ-bitmap-correspondence",
		"REQ-bitmap-damage",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, map[string]string{"a.txt": "alpha", "b.txt": "beta"}, "c1\n")
	extraBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("spurious-unreferenced-blob"))
	store.putWire(t, extraBlob)

	_, space := buildPackIndexAndSpace(t, object.SHA1, store.allIDs(), 0x71)
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = []object.ID{c1.ID()}
	wOpts.WriteHashCache = false
	built, err := bitmap.Build(ctx, store, space, wOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Tamper with entry 0's EWAH payload by adding spurious extraBlob bit, then recompute valid trailer checksum!
	origEnt, _ := built.File.Entry(0)
	spuriousBit, _ := space.BitPosition(extraBlob.ID())
	tamperedWS := bitmap.FromEWAH(origEnt.Payload)
	tamperedWS.Set(spuriousBit)
	tamperedBM, err := tamperedWS.ToEWAH()
	if err != nil {
		t.Fatal(err)
	}
	// Rebuild raw bitmap bytes with tampered payload and fresh trailer digest.
	var tamperedBuf bytes.Buffer
	tamperedBuf.Write(built.Bytes[:origEnt.Offset+6])
	tamperedBuf.Write(tamperedBM.Encode())
	tamperedBuf.Write(make([]byte, object.SHA1.RawSize()))
	tamperedBytes := recomputeBitmapTrailer(t, object.SHA1, tamperedBuf.Bytes())

	tamperedFile, err := bitmap.OpenFileAt(space, tamperedBytes, "tampered.bitmap")
	if err != nil {
		t.Fatalf("OpenFileAt(tampered): %v", err)
	}
	tamperedFam, err := bitmap.NewFamily(space, tamperedFile)
	if err != nil {
		t.Fatal(err)
	}

	// 1. TrustVerified + DamageFallback detects spurious bit and falls back to authoritative walk (NOT emitting extraBlob!).
	fbOpts := bitmap.DefaultReaderOptions()
	fbOpts.Trust = bitmap.TrustVerified
	fbWrap, err := bitmap.WrapReader(store, tamperedFam, fbOpts)
	if err != nil {
		t.Fatal(err)
	}
	fbEntries, fbRep, err := collectObjectWalk(ctx, fbWrap, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{mustLoadCommit(t, ctx, fbWrap, c1.ID())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fbRep.PathsUnavailable {
		t.Fatal("TrustVerified+DamageFallback should have fallen back to path-bearing walk")
	}
	for _, e := range fbEntries {
		if e.ID == extraBlob.ID() {
			t.Fatal("spurious extraBlob must not be emitted after fallback")
		}
	}

	// 2. TrustVerified + DamageError fails with ErrCorrupt.
	errOpts := bitmap.DefaultReaderOptions()
	errOpts.Trust = bitmap.TrustVerified
	errOpts.Damage = bitmap.DamageError
	errWrap, err := bitmap.WrapReader(store, tamperedFam, errOpts)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = collectObjectWalk(ctx, errWrap, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{mustLoadCommit(t, ctx, errWrap, c1.ID())}},
	})
	if !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("TrustVerified+DamageError = %v, want ErrCorrupt", err)
	}

	// 3. Store membership authority (REQ-bitmap-authority):
	// Under TrustNativeChecksum, delete extraBlob from store -> Has(extraBlob) is false!
	// Even with TrustNativeChecksum, absent extraBlob MUST NOT be emitted:
	// DamageError fails with ErrCorrupt; DamageFallback falls back cleanly.
	store.deleteObject(extraBlob.ID())

	nativeErrOpts := bitmap.ReaderOptions{
		Trust:  bitmap.TrustNativeChecksum,
		Damage: bitmap.DamageError,
	}
	nativeErrWrap, err := bitmap.WrapReader(store, tamperedFam, nativeErrOpts)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = collectObjectWalk(ctx, nativeErrWrap, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{mustLoadCommit(t, ctx, nativeErrWrap, c1.ID())}},
	})
	if !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("TrustNativeChecksum+DamageError on absent bitmapped object = %v, want ErrCorrupt", err)
	}

	nativeFBOpts := bitmap.ReaderOptions{
		Trust:  bitmap.TrustNativeChecksum,
		Damage: bitmap.DamageFallback,
	}
	nativeFBWrap, err := bitmap.WrapReader(store, tamperedFam, nativeFBOpts)
	if err != nil {
		t.Fatal(err)
	}
	nativeFBEntries, nativeFBRep, err := collectObjectWalk(ctx, nativeFBWrap, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{mustLoadCommit(t, ctx, nativeFBWrap, c1.ID())}},
	})
	if err != nil {
		t.Fatalf("TrustNativeChecksum+DamageFallback: %v", err)
	}
	if nativeFBRep.PathsUnavailable {
		t.Fatal("expected fallback when bitmapped object is absent from store")
	}
	for _, e := range nativeFBEntries {
		if e.ID == extraBlob.ID() {
			t.Fatal("absent extraBlob was falsely emitted")
		}
	}
	_ = ewah.New
}

func TestWalkDifferentialProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		store := newMemStore(object.SHA1)
		numCommits := rapid.IntRange(2, 8).Draw(rt, "numCommits")

		commits := make([]object.Commit, numCommits)
		for i := range numCommits {
			var parents []object.Commit
			if i > 0 {
				p1 := rapid.IntRange(0, i-1).Draw(rt, "p1")
				parents = append(parents, commits[p1])
				if i > 1 && rapid.Bool().Draw(rt, "isMerge") {
					p2 := rapid.IntRange(0, i-1).Draw(rt, "p2")
					if p2 != p1 {
						parents = append(parents, commits[p2])
					}
				}
			}
			fileCount := rapid.IntRange(1, 3).Draw(rt, "files")
			files := make(map[string]string, fileCount)
			for fIdx := range fileCount {
				name := fmt.Sprintf("dir%d/f%d.txt", fIdx%2, fIdx)
				val := fmt.Sprintf("v-%d-%d", rapid.IntRange(0, 4).Draw(rt, "ver"), fIdx)
				files[name] = val
			}
			commits[i] = makeCommit(t, store, int64(100+i*10), parents, files, "")
		}

		// Pack the first numCommits-1 commits (or all of them) so we test both packed and out-of-pack tips!
		leaveLoose := rapid.Bool().Draw(rt, "leaveLoose")
		var packedStore *memStore
		if leaveLoose && numCommits >= 3 {
			packedStore = newMemStore(object.SHA1)
			for i := range numCommits - 1 {
				// Copy closure of commits[0..numCommits-2] by recreating in packedStore?
				// Even simpler: collect all IDs in store BEFORE creating the final loose commit!
				_ = i
			}
		}
		_ = packedStore

		packedIDs := store.allIDs()
		if leaveLoose {
			looseCommit := makeCommit(t, store, int64(100+numCommits*10), []object.Commit{commits[numCommits-1]}, map[string]string{
				"loose/extra.txt": "loose-payload",
			}, "loose\n")
			commits = append(commits, looseCommit)
		}

		_, space := buildPackIndexAndSpace(t, object.SHA1, packedIDs, 0x61)

		// Bitmap a subset of packed commits.
		var selected []object.ID
		for i := range len(commits) {
			if leaveLoose && i == len(commits)-1 {
				continue
			}
			if rapid.Bool().Draw(rt, "selectCommit") {
				selected = append(selected, commits[i].ID())
			}
		}
		wOpts := bitmap.DefaultWriteOptions()
		wOpts.Selection = bitmap.SelectExplicit
		wOpts.SelectedCommits = selected
		built, err := bitmap.Build(ctx, store, space, wOpts)
		if err != nil {
			rt.Fatalf("Build: %v", err)
		}

		wrapped, err := bitmap.WrapReader(store, built.Family, bitmap.DefaultReaderOptions())
		if err != nil {
			rt.Fatal(err)
		}

		startIdx := rapid.IntRange(0, len(commits)-1).Draw(rt, "start")
		hasExclude := rapid.Bool().Draw(rt, "hasExclude")
		var excPlain, excAccel []object.Commit
		if hasExclude {
			excIdx := rapid.IntRange(0, len(commits)-1).Draw(rt, "exc")
			excPlain = []object.Commit{commits[excIdx]}
			excAccel = []object.Commit{mustLoadCommit(t, ctx, wrapped, commits[excIdx].ID())}
		}

		var filter revision.ObjectFilter
		switch rapid.IntRange(0, 3).Draw(rt, "filterChoice") {
		case 1:
			filter = revision.FilterBlobNone()
		case 2:
			filter, _ = revision.FilterBlobLimit(10)
		case 3:
			filter, _ = revision.FilterTreeDepth(0)
		}

		order := rapid.SampledFrom([]revision.WalkOrder{
			revision.OrderDefault,
			revision.OrderDate,
			revision.OrderTopological,
		}).Draw(rt, "order")
		reverse := rapid.Bool().Draw(rt, "reverse")

		plainDef := revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:   []object.Commit{commits[startIdx]},
				Excludes: excPlain,
				Options: revision.WalkOptions{
					Order:   order,
					Reverse: reverse,
				},
			},
			Options: revision.ObjectWalkOptions{
				Exclusion: revision.ExclusionExact,
				Filter:    filter,
			},
		}
		accelDef := plainDef
		accelDef.Commits.Starts = []object.Commit{mustLoadCommit(t, ctx, wrapped, commits[startIdx].ID())}
		accelDef.Commits.Excludes = excAccel

		wantEntries, _, err := collectObjectWalk(ctx, store, plainDef)
		if err != nil {
			rt.Fatal(err)
		}
		gotEntries, _, err := collectObjectWalk(ctx, wrapped, accelDef)
		if err != nil {
			rt.Fatal(err)
		}
		if !slices.Equal(entryIDSet(gotEntries), entryIDSet(wantEntries)) {
			rt.Fatalf("set mismatch:\ngot:  %v\nwant: %v", entryIDSet(gotEntries), entryIDSet(wantEntries))
		}
		if order == revision.OrderDefault && !reverse {
			gotCommits := commitSequence(gotEntries)
			wantCommits := commitSequence(wantEntries)
			object.SortIDs(gotCommits)
			object.SortIDs(wantCommits)
			if !slices.Equal(gotCommits, wantCommits) {
				rt.Fatalf("commit set mismatch:\ngot:  %v\nwant: %v", gotCommits, wantCommits)
			}
		} else if !slices.Equal(commitSequence(gotEntries), commitSequence(wantEntries)) {
			rt.Fatalf("commit order mismatch (order=%v reverse=%v):\ngot:  %v\nwant: %v", order, reverse, commitSequence(gotEntries), commitSequence(wantEntries))
		}
	})
}

type testPromisorReader struct {
	base object.Reader
}

func (r *testPromisorReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.base.Object(ctx, id)
}

func (r *testPromisorReader) UnwrapStore() object.Reader {
	return r.base
}

func (r *testPromisorReader) IsPromised(context.Context, object.ID) (object.ID, bool, error) {
	return object.ID{}, false, nil
}

var _ promisor.Checker = (*testPromisorReader)(nil)

func TestReaderNilSafetyAndContextMisuse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, map[string]string{"a.txt": "alpha"}, "c1\n")
	_, space := buildPackIndexAndSpace(t, object.SHA1, store.allIDs(), 0x11)
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = []object.ID{c1.ID()}
	built, err := bitmap.Build(ctx, store, space, wOpts)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := bitmap.WrapReader(store, built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatal(err)
	}

	var nilReader *bitmap.Reader
	if _, err := nilReader.Object(ctx, c1.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nilReader.Object = %v, want ErrCapabilityUnavailable", err)
	}
	var zeroReader bitmap.Reader
	if _, err := zeroReader.Object(ctx, c1.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("zeroReader.Object = %v, want ErrCapabilityUnavailable", err)
	}
	if _, ok, err := nilReader.AccelerateObjectWalk(ctx, revision.ObjectAccelerationRequest{}); err != nil || ok {
		t.Fatalf("nilReader.AccelerateObjectWalk = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	missingID, _ := object.ParseID(object.SHA1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	_, mErr := wrapped.Object(ctx, missingID)
	var missErr *object.MissingObjectError
	if !errors.As(mErr, &missErr) || missErr.ID != missingID {
		t.Fatalf("wrapped.Object(missing) = %#v, want MissingObjectError with ID %s", mErr, missingID)
	}

	loaded, err := wrapped.Object(ctx, c1.ID())
	if err != nil {
		t.Fatal(err)
	}
	if object.BoundReader(loaded) != wrapped {
		t.Fatalf("BoundReader(loaded) = %#v, want wrapped *bitmap.Reader", object.BoundReader(loaded))
	}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"Reader.Object(nil)", func() {
			//nolint:staticcheck // Intentionally testing nil context panic.
			_, _ = wrapped.Object(nil, c1.ID())
		}},
		{"Reader.AccelerateObjectWalk(nil)", func() {
			//nolint:staticcheck // Intentionally testing nil context panic.
			_, _, _ = wrapped.AccelerateObjectWalk(nil, revision.ObjectAccelerationRequest{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != "bitmap: nil context.Context is misuse" {
					t.Fatalf("panic = %v, want exact misuse message", r)
				}
			}()
			tc.fn()
		})
	}
}

func TestWalkProvenanceOverlaysShallowInnerAndTagCycles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, map[string]string{"a.txt": "alpha"}, "c1\n")
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, map[string]string{"a.txt": "alpha", "b.txt": "beta"}, "c2\n")
	_, space := buildPackIndexAndSpace(t, object.SHA1, store.allIDs(), 0x22)

	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = []object.ID{c1.ID(), c2.ID()}
	built, err := bitmap.Build(ctx, store, space, wOpts)
	if err != nil {
		t.Fatal(err)
	}

	// 1. *bitmap.Reader wrapping an INNER shallow reader must suppress objAccel in revision.WalkObjects!
	shallowInner := shallow.WithBoundaries(store, []object.ID{c2.ID()})
	wrappedOverShallow, err := bitmap.WrapReader(shallowInner, built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatal(err)
	}
	c2Shallow := mustLoadCommit(t, ctx, wrappedOverShallow, c2.ID())
	shEntries, shRep, err := collectObjectWalk(ctx, wrappedOverShallow, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c2Shallow}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if shRep.PathsUnavailable || !shRep.Shallow {
		t.Fatalf("outer bitmap.Reader wrapping inner shallow reader must decline acceleration: rep=%+v", shRep)
	}
	for _, e := range shEntries {
		if e.ID == c1.ID() {
			t.Fatal("shallow boundary leaked parent commit c1")
		}
	}

	// 2. Direct Accelerator.AccelerateObjectWalk declines when commits/roots carry foreign store, overlay, or promisor provenance.
	accel, err := bitmap.NewAccelerator(built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatal(err)
	}
	otherStore := newMemStore(object.SHA1)
	otherStore.putWire(t, c2)
	c2Foreign := mustLoadCommit(t, ctx, otherStore, c2.ID())

	cRepl := makeCommit(t, store, 50, nil, map[string]string{"r.txt": "r"}, "repl\n")
	replMap, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: c1.ID(), TargetID: cRepl.ID()})
	if err != nil {
		t.Fatal(err)
	}
	replReader, err := replace.NewReader(store, replMap)
	if err != nil {
		t.Fatal(err)
	}
	c2Repl := object.BindReader(c2, replReader).(object.Commit)
	c2ShallowBound := object.BindReader(c2, shallowInner).(object.Commit)
	promReader := &testPromisorReader{base: store}
	c2Prom := object.BindReader(c2, promReader).(object.Commit)

	for _, tc := range []struct {
		name string
		req  revision.ObjectAccelerationRequest
	}{
		{
			name: "foreign-selected-commit",
			req: revision.ObjectAccelerationRequest{
				Format:          object.SHA1,
				Objects:         store,
				Commits:         revision.WalkDefinition{Starts: []object.Commit{c2}},
				SelectedCommits: []object.Commit{c2Foreign},
			},
		},
		{
			name: "replace-bound-start-commit",
			req: revision.ObjectAccelerationRequest{
				Format:          object.SHA1,
				Objects:         store,
				Commits:         revision.WalkDefinition{Starts: []object.Commit{c2Repl}},
				SelectedCommits: []object.Commit{c2},
			},
		},
		{
			name: "shallow-bound-exclude-commit",
			req: revision.ObjectAccelerationRequest{
				Format:          object.SHA1,
				Objects:         store,
				Commits:         revision.WalkDefinition{Starts: []object.Commit{c2}, Excludes: []object.Commit{c2ShallowBound}},
				SelectedCommits: nil,
			},
		},
		{
			name: "promisor-bound-explicit-root",
			req: revision.ObjectAccelerationRequest{
				Format:          object.SHA1,
				Objects:         store,
				ExplicitRoots:   []revision.ExplicitRoot{revision.ExplicitObjectRoot(c2Prom)},
				SelectedCommits: []object.Commit{c2},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok, err := accel.AccelerateObjectWalk(ctx, tc.req)
			if err != nil || ok {
				t.Fatalf("AccelerateObjectWalk(%s) = (ok=%v, err=%v), want (false, nil)", tc.name, ok, err)
			}
		})
	}

	// 3. Cyclic tag chain (tagA -> tagB -> tagA) in ExplicitRoots fails with *revision.GraphCycleError instead of hanging!
	tagA, _ := object.ParseID(object.SHA1, "1010101010101010101010101010101010101010")
	tagB, _ := object.ParseID(object.SHA1, "2020202020202020202020202020202020202020")
	rawTagA := fmt.Sprintf("object %s\ntype tag\ntag cycle-a\ntagger T <t@example.test> 100 +0000\n\ncycle a\n", tagB)
	rawTagB := fmt.Sprintf("object %s\ntype tag\ntag cycle-b\ntagger T <t@example.test> 100 +0000\n\ncycle b\n", tagA)
	store.putRawBytes(t, tagA, object.KindTag, []byte(rawTagA))
	store.putRawBytes(t, tagB, object.KindTag, []byte(rawTagB))

	_, _, err = accel.AccelerateObjectWalk(ctx, revision.ObjectAccelerationRequest{
		Format:        object.SHA1,
		Objects:       store,
		ExplicitRoots: []revision.ExplicitRoot{revision.ExplicitIDRoot(tagB)},
	})
	var cycleErr *revision.GraphCycleError
	if !errors.As(err, &cycleErr) {
		t.Fatalf("cyclic tag AccelerateObjectWalk err = %v, want *revision.GraphCycleError", err)
	}
	wantCycle := []object.ID{tagA, tagB, tagA}
	if !slices.Equal(cycleErr.Cycle, wantCycle) {
		t.Fatalf("GraphCycleError.Cycle = %v, want %v", cycleErr.Cycle, wantCycle)
	}
}

func TestWalkDeferredUncoveredBlobAndSkippedCommitTreeReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemStore(object.SHA1)

	cBase := makeCommit(t, store, 100, nil, map[string]string{"base.txt": "base"}, "base\n")
	inTargetUncoveredBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("in-target-uncovered-blob"))
	if err != nil {
		t.Fatal(err)
	}
	store.putWire(t, inTargetUncoveredBlob)

	// Pack cBase + inTargetUncoveredBlob, only bitmapping cBase.
	_, space := buildPackIndexAndSpace(t, object.SHA1, store.allIDs(), 0x33)
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = []object.ID{cBase.ID()}
	wOpts.WriteHashCache = false
	built, err := bitmap.Build(ctx, store, space, wOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Build an uncovered tip commit referencing BOTH inTargetUncoveredBlob AND an out-of-target blob,
	// then DELETE both uncovered blobs from store to prove blob:none and object:type=commit never touch them!
	outOfTargetBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("out-of-target-uncovered-blob"))
	if err != nil {
		t.Fatal(err)
	}
	e1, _ := object.NewEntry("in.txt", object.ModeRegular, inTargetUncoveredBlob)
	e2, _ := object.NewEntry("out.txt", object.ModeRegular, outOfTargetBlob)
	tipTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{e1, e2})
	if err != nil {
		t.Fatal(err)
	}
	store.putWire(t, tipTree)
	cTipRaw, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tipTree,
		Parents:   []object.Commit{cBase},
		Author:    testIdentity("Author", 200),
		Committer: testIdentity("Committer", 200),
		Message:   object.NewStringContent("uncovered-tip\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.putWire(t, cTipRaw)

	// Remove both uncovered blobs from the backing store!
	store.deleteObject(inTargetUncoveredBlob.ID())
	store.deleteObject(outOfTargetBlob.ID())

	// Use TrustNativeChecksum so initial verifyFamilyAgainstAuthoritative does not scan inTargetUncoveredBlob.
	rOpts := bitmap.ReaderOptions{
		Trust:  bitmap.TrustNativeChecksum,
		Damage: bitmap.DamageError,
	}
	wrapped, err := bitmap.WrapReader(store, built.Family, rOpts)
	if err != nil {
		t.Fatal(err)
	}
	cTip := mustLoadCommit(t, ctx, wrapped, cTipRaw.ID())

	store.mu.Lock()
	clear(store.objectCalls)
	store.mu.Unlock()

	// 1. object:type=commit skips reading tipTree AND uncovered blobs completely!
	fCommitOnly, _ := revision.FilterObjectType(object.KindCommit)
	commitEntries, commitRep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cTip}},
		Options: revision.ObjectWalkOptions{Filter: fCommitOnly},
	})
	if err != nil {
		t.Fatalf("object:type=commit walk failed: %v", err)
	}
	if !commitRep.PathsUnavailable || len(commitEntries) != 2 {
		t.Fatalf("object:type=commit rep=%+v len=%d, want accelerated 2 commits", commitRep, len(commitEntries))
	}
	store.mu.RLock()
	treeReads := store.objectCalls[tipTree.ID()]
	inBlobReads := store.objectCalls[inTargetUncoveredBlob.ID()]
	outBlobReads := store.objectCalls[outOfTargetBlob.ID()]
	store.mu.RUnlock()
	if treeReads != 0 || inBlobReads != 0 || outBlobReads != 0 {
		t.Fatalf("object:type=commit read tree=%d inBlob=%d outBlob=%d, want all 0", treeReads, inBlobReads, outBlobReads)
	}

	// 2. blob:none reads tipTree, skips reading BOTH absent uncovered blobs, and succeeds!
	bnEntries, bnRep, err := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cTip}},
		Options: revision.ObjectWalkOptions{Filter: revision.FilterBlobNone()},
	})
	if err != nil {
		t.Fatalf("blob:none walk failed despite blob filter: %v", err)
	}
	if !bnRep.PathsUnavailable || len(bnEntries) != 4 {
		t.Fatalf("blob:none rep=%+v entries=%+v, want 2 commits + 2 trees", bnRep, bnEntries)
	}
	store.mu.RLock()
	inBlobReads = store.objectCalls[inTargetUncoveredBlob.ID()]
	outBlobReads = store.objectCalls[outOfTargetBlob.ID()]
	store.mu.RUnlock()
	if inBlobReads != 0 || outBlobReads != 0 {
		t.Fatalf("blob:none read inBlob=%d outBlob=%d, want 0", inBlobReads, outBlobReads)
	}

	// 3. Unfiltered walk keeps uncovered blobs and MUST fail with ErrNotFound on absent in-target uncovered blob,
	// and once restored, MUST fail with ErrNotFound on absent out-of-target extOrder blob, and fail with
	// UnexpectedObjectTypeError if out-of-target blob ID actually stores a tree!
	_, _, err = collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cTip}},
	})
	if !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("unfiltered walk with absent in-target uncovered blob = %v, want ErrNotFound", err)
	}

	store.putWire(t, inTargetUncoveredBlob)
	_, _, err = collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cTip}},
	})
	if !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("unfiltered walk with absent out-of-target extOrder blob = %v, want ErrNotFound", err)
	}

	// Corrupt store by storing empty tree bytes under outOfTargetBlob.ID() with KindTree.
	emptyTree, _ := object.NewTree(ctx, object.SHA1, nil)
	emptyTreeRaw, _ := object.ReadAll(ctx, emptyTree)
	store.putRawBytes(t, outOfTargetBlob.ID(), object.KindTree, emptyTreeRaw)
	_, _, err = collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{cTip}},
	})
	if !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("unfiltered walk with wrong-kind extOrder entry = %v, want ErrUnexpectedObjectType", err)
	}

	// 4. Positive ExplicitTreeRoot under tree:0 and object:type=commit:
	//    - FilterProvidedObjects=true skips reading an absent ExplicitTreeRoot completely (0 Object calls).
	//    - FilterProvidedObjects=false validates & emits only the explicit root tree without reading its
	//      child ModeDir subtree (even when that child subtree is absent!), matching unaccelerated WalkObjects!
	fTree0, err := revision.FilterTreeDepth(0)
	if err != nil {
		t.Fatal(err)
	}
	absentExplicitTreeID, _ := object.ParseID(object.SHA1, "dededededededededededededededededededede")

	childSubBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("nested-sub-blob"))
	childSubEntry, _ := object.NewEntry("nested.txt", object.ModeRegular, childSubBlob)
	absentChildSubtree, err := object.NewTree(ctx, object.SHA1, []object.Entry{childSubEntry})
	if err != nil {
		t.Fatal(err)
	}
	subDirEntry, err := object.NewEntry("subdir", object.ModeDir, absentChildSubtree)
	if err != nil {
		t.Fatal(err)
	}
	explicitRootTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{subDirEntry})
	if err != nil {
		t.Fatal(err)
	}
	// Store explicitRootTree ONLY, leaving absentChildSubtree and childSubBlob absent from store!
	store.putWire(t, explicitRootTree)

	cBaseBound := mustLoadCommit(t, ctx, wrapped, cBase.ID())
	for _, fSpec := range []struct {
		name   string
		filter revision.ObjectFilter
	}{
		{"tree:0", fTree0},
		{"object:type=commit", fCommitOnly},
	} {
		t.Run("explicit-tree-"+fSpec.name, func(t *testing.T) {
			store.mu.Lock()
			clear(store.objectCalls)
			store.mu.Unlock()

			// (a) FilterProvidedObjects: true with absent ExplicitTreePathRoot -> 0 reads on absentExplicitTreeID!
			defFiltered := revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{cBaseBound}},
				Roots:   []revision.ExplicitRoot{revision.ExplicitTreePathRoot(absentExplicitTreeID, "")},
				Options: revision.ObjectWalkOptions{
					Filter:                fSpec.filter,
					FilterProvidedObjects: true,
				},
			}
			gotFilt, repFilt, err := collectObjectWalk(ctx, wrapped, defFiltered)
			if err != nil {
				t.Fatalf("FilterProvidedObjects=true (%s): %v", fSpec.name, err)
			}
			if !repFilt.PathsUnavailable {
				t.Fatalf("expected bitmap acceleration for %s (FilterProvidedObjects=true)", fSpec.name)
			}
			store.mu.RLock()
			absentReads := store.objectCalls[absentExplicitTreeID]
			store.mu.RUnlock()
			if absentReads != 0 {
				t.Fatalf("FilterProvidedObjects=true (%s) read absentExplicitTreeID %d times, want 0", fSpec.name, absentReads)
			}
			defPlainFiltered := defFiltered
			defPlainFiltered.Commits.Starts = []object.Commit{cBase}
			wantFilt, _, err := collectObjectWalk(ctx, store, defPlainFiltered)
			if err != nil {
				t.Fatalf("unaccelerated FilterProvidedObjects=true (%s): %v", fSpec.name, err)
			}
			if !slices.Equal(entryIDSet(gotFilt), entryIDSet(wantFilt)) {
				t.Fatalf("FilterProvidedObjects=true (%s) mismatch: got %v, want %v", fSpec.name, entryIDSet(gotFilt), entryIDSet(wantFilt))
			}

			// (b) FilterProvidedObjects: false with explicitRootTree whose ModeDir child is absent ->
			// emits explicitRootTree, reads absentChildSubtree 0 times, and matches unaccelerated WalkObjects!
			store.mu.Lock()
			clear(store.objectCalls)
			store.mu.Unlock()

			defBypass := revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{cBaseBound}},
				Roots:   []revision.ExplicitRoot{revision.ExplicitTreePathRoot(explicitRootTree.ID(), "")},
				Options: revision.ObjectWalkOptions{
					Filter:                fSpec.filter,
					FilterProvidedObjects: false,
				},
			}
			gotBypass, repBypass, err := collectObjectWalk(ctx, wrapped, defBypass)
			if err != nil {
				t.Fatalf("FilterProvidedObjects=false (%s): %v", fSpec.name, err)
			}
			if !repBypass.PathsUnavailable {
				t.Fatalf("expected bitmap acceleration for %s (FilterProvidedObjects=false)", fSpec.name)
			}
			store.mu.RLock()
			childSubtreeReads := store.objectCalls[absentChildSubtree.ID()]
			store.mu.RUnlock()
			if childSubtreeReads != 0 {
				t.Fatalf("FilterProvidedObjects=false (%s) read child ModeDir subtree %d times, want 0", fSpec.name, childSubtreeReads)
			}
			defPlainBypass := defBypass
			defPlainBypass.Commits.Starts = []object.Commit{cBase}
			wantBypass, _, err := collectObjectWalk(ctx, store, defPlainBypass)
			if err != nil {
				t.Fatalf("unaccelerated FilterProvidedObjects=false (%s): %v", fSpec.name, err)
			}
			if !slices.Equal(entryIDSet(gotBypass), entryIDSet(wantBypass)) {
				t.Fatalf("FilterProvidedObjects=false (%s) mismatch: got %v, want %v", fSpec.name, entryIDSet(gotBypass), entryIDSet(wantBypass))
			}
			if !slices.Contains(entryIDSet(gotBypass), explicitRootTree.ID()) {
				t.Fatalf("expected explicitRootTree %s to be emitted", explicitRootTree.ID())
			}
		})
	}
}

type memFullStore struct {
	*memStore
}

func (s *memFullStore) ResolvePrefix(_ context.Context, _ string) (object.ID, error) {
	return object.ID{}, &object.MissingObjectError{}
}

func (s *memFullStore) Each(_ context.Context, fn func(object.ID) error) error {
	for _, id := range s.allIDs() {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *memFullStore) Persist(ctx context.Context, objs ...object.Object) error {
	for _, obj := range objs {
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return err
		}
		lazy, err := object.NewLazyObject(obj.ID(), obj.Kind(), trackedContent{
			store: s.memStore,
			id:    obj.ID(),
			raw:   bytes.Clone(raw),
		}, nil)
		if err != nil {
			return err
		}
		s.mu.Lock()
		if _, exists := s.objects[obj.ID()]; !exists {
			s.scanOrder = append(s.scanOrder, obj.ID())
		}
		s.objects[obj.ID()] = lazy
		s.mu.Unlock()
	}
	return nil
}

func (s *memFullStore) Delete(_ context.Context, ids ...object.ID) error {
	for _, id := range ids {
		s.deleteObject(id)
	}
	return nil
}

type configuredPromisorStore struct {
	*promisor.Store
	configured bool
}

func (s *configuredPromisorStore) PromisorConfigured() bool { return s.configured }

func TestWalkBitmapEligibilityWithInactiveVsActivePromisorStores(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bitmap-walk-eligibility")

	ctx := context.Background()
	mem := newMemStore(object.SHA1)
	c1 := makeCommit(t, mem, 100, nil, map[string]string{"a.txt": "alpha", "r.txt": "restored"}, "c1\n")
	c2 := makeCommit(t, mem, 200, []object.Commit{c1}, map[string]string{"a.txt": "alpha"}, "c2\n")
	c3 := makeCommit(t, mem, 300, []object.Commit{c2}, map[string]string{"a.txt": "alpha", "r.txt": "restored"}, "c3\n")

	_, space := buildPackIndexAndSpace(t, object.SHA1, mem.allIDs(), 0x77)
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = []object.ID{c2.ID(), c3.ID()}
	built, err := bitmap.Build(ctx, mem, space, wOpts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Wrap mem with promisor.WrapStore + promisor.WrapClassifier (implementing
	// PromisorStore, PromisorSource, PromisorChecker, and HasPromisorEvidence)
	// with ZERO promisor objects and PromisorConfigured() == false: MUST accelerate!
	promStore := promisor.WrapStore(&memFullStore{memStore: mem})
	classified := promisor.WrapClassifier(promStore)
	cfgStore := &configuredPromisorStore{Store: promStore, configured: false}
	wrapped, err := bitmap.WrapReader(promisor.NewClassifierReader(cfgStore), built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader: %v", err)
	}
	if _, ok := object.UnwrapAs[promisor.Source](wrapped); !ok {
		t.Fatal("expected wrapped store to expose PromisorSource")
	}
	if _, ok := object.UnwrapAs[promisor.Checker](wrapped); !ok {
		t.Fatal("expected wrapped store to expose PromisorChecker")
	}

	runRestoreWalk := func(r object.Reader) ([]revision.ObjectWalkEntry, revision.ObjectWalkReport) {
		t.Helper()
		entries, rep, wErr := collectObjectWalk(ctx, r, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:   []object.Commit{mustLoadCommit(t, ctx, r, c3.ID())},
				Excludes: []object.Commit{mustLoadCommit(t, ctx, r, c2.ID())},
			},
		})
		if wErr != nil {
			t.Fatalf("WalkObjects: %v", wErr)
		}
		return entries, rep
	}

	entries, rep := runRestoreWalk(wrapped)
	if !rep.PathsUnavailable || len(entries) != 1 || entries[0].ID != c3.ID() {
		t.Fatalf("inactive promisor store did not accelerate: PathsUnavailable=%v len=%d", rep.PathsUnavailable, len(entries))
	}

	// Setting PromisorConfigured() == true declines bitmap acceleration -> plain walk yields 3 objects.
	cfgStore.configured = true
	entriesCfg, repCfg := runRestoreWalk(wrapped)
	if repCfg.PathsUnavailable || len(entriesCfg) != 3 {
		t.Fatalf("PromisorConfigured=true unexpectedly accelerated: PathsUnavailable=%v len=%d", repCfg.PathsUnavailable, len(entriesCfg))
	}
	cfgStore.configured = false

	// Attaching a non-nil Fetcher or SizeFetcher declines bitmap acceleration.
	withFetch, err := bitmap.WrapReader(
		promisor.NewReader(classified, promisor.FetcherFunc(func(context.Context, ...object.ID) error { return nil })),
		built.Family,
		bitmap.DefaultReaderOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, repF := runRestoreWalk(withFetch); repF.PathsUnavailable {
		t.Fatal("non-nil Fetcher unexpectedly accelerated")
	}
	withSize, err := bitmap.WrapReader(
		promisor.WithSizeFetcher(classified, promisor.SizeFetcherFunc(func(context.Context, ...object.ID) (map[object.ID]uint64, error) { return nil, nil })),
		built.Family,
		bitmap.DefaultReaderOptions(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, repSF := runRestoreWalk(withSize); repSF.PathsUnavailable {
		t.Fatal("non-nil SizeFetcher unexpectedly accelerated")
	}

	// Persisting an actual promisor object activates promisor evidence and declines bitmap acceleration;
	// deleting that promisor object restores bitmap eligibility.
	promBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promisor-held-blob"))
	if err := promStore.PersistPromisor(ctx, promBlob); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}
	if _, repProm := runRestoreWalk(wrapped); repProm.PathsUnavailable {
		t.Fatal("store holding promisor object unexpectedly accelerated")
	}
	del, ok := object.UnwrapAs[object.Deleter](promStore)
	if !ok {
		t.Fatal("expected Deleter on promStore")
	}
	if err := del.Delete(ctx, promBlob.ID()); err != nil {
		t.Fatalf("Delete(promBlob): %v", err)
	}
	if entriesAfter, repAfter := runRestoreWalk(wrapped); !repAfter.PathsUnavailable || len(entriesAfter) != 1 {
		t.Fatalf("expected bitmap eligibility restored after deleting sole promisor object: PathsUnavailable=%v len=%d", repAfter.PathsUnavailable, len(entriesAfter))
	}
}

type failHasStore struct {
	*memStore
}

func (f *failHasStore) Has(context.Context, object.ID) (bool, error) {
	return false, errors.New("unexpected Has call on inventory-bound bitmap walk")
}

func TestComputeReachabilityPreWalkAndInventoryBoundStreaming(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemStore(object.SHA1)

	c0 := makeCommit(t, store, 100, nil, map[string]string{"a.txt": "v0"}, "c0\n")
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, map[string]string{"a.txt": "v1"}, "c1\n")
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, map[string]string{"a.txt": "v2", "b.txt": "x"}, "c2\n")

	_, space := buildPackIndexAndSpace(t, object.SHA1, store.allIDs(), 0x71)
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = []object.ID{c0.ID(), c1.ID(), c2.ID()}
	built, err := bitmap.Build(ctx, store, space, wOpts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Bind inventory reader to failHasStore: streaming must NOT invoke Has per bit!
	noHas := &failHasStore{memStore: store}
	var liveInventory atomic.Bool
	liveInventory.Store(true)
	built.Family.BindInventoryReader(noHas, liveInventory.Load)
	if !built.Family.IsInventoryBound(noHas) {
		t.Fatal("expected IsInventoryBound(noHas) == true")
	}

	acc, err := bitmap.NewAccelerator(built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("NewAccelerator: %v", err)
	}
	wrapped, err := bitmap.WrapReader(noHas, built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader: %v", err)
	}

	// 1. ComputeReachability(Starts=[c2], Excludes=[c1]) returns exact closure minus c1's closure,
	// including when req.Objects is omitted on (*Reader).ComputeReachability.
	reachRes, ok, err := wrapped.ComputeReachability(ctx, bitmap.ReachabilityRequest{
		Starts:   []object.Commit{mustLoadCommit(t, ctx, wrapped, c2.ID())},
		Excludes: []object.Commit{mustLoadCommit(t, ctx, wrapped, c1.ID())},
	})
	if err != nil || !ok {
		t.Fatalf("Reader.ComputeReachability(omitted Objects) = (%v, %v), want ok=true", ok, err)
	}
	reachAccRes, okAcc, errAcc := acc.ComputeReachability(ctx, bitmap.ReachabilityRequest{
		Objects:  wrapped,
		Format:   object.SHA1,
		Starts:   []object.Commit{mustLoadCommit(t, ctx, wrapped, c2.ID())},
		Excludes: []object.Commit{mustLoadCommit(t, ctx, wrapped, c1.ID())},
	})
	if errAcc != nil || !okAcc || !reachAccRes.Bits.Equals(reachRes.Bits) {
		t.Fatalf("Accelerator.ComputeReachability = (%v, %v)", okAcc, errAcc)
	}
	var reachIDs []object.ID
	reachRes.Bits.ForEachSetBit(func(pos uint32) bool {
		id, okID := reachRes.Family.Space().IDAtBit(pos)
		if !okID {
			t.Fatalf("IDAtBit(%d) not found", pos)
		}
		reachIDs = append(reachIDs, id)
		return true
	})
	for _, u := range reachRes.Uncovered {
		reachIDs = append(reachIDs, u.ID)
	}
	wantEntries, _, err := collectObjectWalk(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{c2},
			Excludes: []object.Commit{c1},
		},
		Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	object.SortIDs(reachIDs)
	if !slices.Equal(reachIDs, entryIDSet(wantEntries)) {
		t.Fatalf("ComputeReachability IDs = %v, want %v", reachIDs, entryIDSet(wantEntries))
	}

	// 2. Pre-walk acceleration + kind-level quick-skip (FilterBlobNone / FilterTreeDepth(0))
	// skips reading c0's commit body AND skips Has calls on inventory-bound reader!
	store.deleteObject(c0.ID()) // c0 is covered by c2's bitmap; pre-walk never reads c0!
	for _, tc := range []struct {
		name      string
		flt       revision.ObjectFilter
		wantKinds []object.Kind
	}{
		{"blob:none", revision.FilterBlobNone(), []object.Kind{object.KindCommit, object.KindTree}},
		{"tree:0", func() revision.ObjectFilter { f, _ := revision.FilterTreeDepth(0); return f }(), []object.Kind{object.KindCommit}},
	} {
		got, rep, wErr := collectObjectWalk(ctx, wrapped, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts: []object.Commit{mustLoadCommit(t, ctx, wrapped, c2.ID())},
			},
			Options: revision.ObjectWalkOptions{
				Filter: tc.flt,
			},
		})
		if wErr != nil || !rep.PathsUnavailable || len(got) == 0 {
			t.Fatalf("pre-walk inventory-bound filtered walk (%s) = (len=%d, rep=%+v, err=%v)",
				tc.name, len(got), rep, wErr)
		}
		for _, e := range got {
			if !slices.Contains(tc.wantKinds, e.Kind) {
				t.Fatalf("%s unexpectedly emitted kind %v (%s)", tc.name, e.Kind, e.ID)
			}
		}
	}
}

func TestLiveInventoryRevocationValidationInMemoryFallbackAndTipTypeChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemStore(object.SHA1)

	c0 := makeCommit(t, store, 100, nil, map[string]string{"a.txt": "v0"}, "c0\n")
	c1 := makeCommit(t, store, 200, []object.Commit{c0}, map[string]string{"a.txt": "v1"}, "c1\n")
	c2 := makeCommit(t, store, 300, []object.Commit{c1}, map[string]string{"a.txt": "v2", "extra.txt": "payload"}, "c2\n")
	t2, err := c2.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var heldBlobID object.ID
	entries, err := t2.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if ent.Name() == "extra.txt" {
			obj, _ := ent.Object()
			heldBlobID = obj.ID()
			break
		}
	}
	if !heldBlobID.IsSet() {
		t.Fatal("missing extra.txt blob")
	}

	_, space := buildPackIndexAndSpace(t, object.SHA1, store.allIDs(), 0x72)
	wOpts := bitmap.DefaultWriteOptions()
	wOpts.Selection = bitmap.SelectExplicit
	wOpts.SelectedCommits = []object.ID{c0.ID(), c1.ID(), c2.ID()}
	built, err := bitmap.Build(ctx, store, space, wOpts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	var live atomic.Bool
	live.Store(true)
	built.Family.BindInventoryReader(store, live.Load)

	wrappedFallback, err := bitmap.WrapReader(store, built.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatal(err)
	}
	rOptsErr := bitmap.DefaultReaderOptions()
	rOptsErr.Damage = bitmap.DamageError
	wrappedErr, err := bitmap.WrapReader(store, built.Family, rOptsErr)
	if err != nil {
		t.Fatal(err)
	}
	rOptsBoundary := bitmap.DefaultReaderOptions()
	rOptsBoundary.BoundaryTraversal = true
	wrappedBoundary, err := bitmap.WrapReader(store, built.Family, rOptsBoundary)
	if err != nil {
		t.Fatal(err)
	}

	// 1. ComputeReachability & ValidateReachabilityRequest validate inputs ahead of canceled ctx
	// without panicking on nil commits.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	sha256Store := newMemStore(object.SHA256)
	c256 := makeCommit(t, sha256Store, 100, nil, map[string]string{"z": "1"}, "c256\n")
	sparse256, _ := revision.FilterSparseBlob(c256.ID())

	for _, tc := range []struct {
		name string
		req  bitmap.ReachabilityRequest
		want error
	}{
		{
			name: "nil Objects on standalone Accelerator",
			req:  bitmap.ReachabilityRequest{},
			want: object.ErrInvalidLookupArgument,
		},
		{
			name: "nil Start commit with FilterProvidedObjects=false",
			req: bitmap.ReachabilityRequest{
				Objects: wrappedFallback,
				Starts:  []object.Commit{nil},
			},
			want: object.ErrInvalidLookupArgument,
		},
		{
			name: "nil Exclude commit",
			req: bitmap.ReachabilityRequest{
				Objects:  wrappedFallback,
				Excludes: []object.Commit{nil},
			},
			want: object.ErrInvalidLookupArgument,
		},
		{
			name: "invalid Format",
			req: bitmap.ReachabilityRequest{
				Objects: wrappedFallback,
				Format:  object.Format(99),
			},
			want: object.ErrInvalidID,
		},
		{
			name: "cross-format commit",
			req: bitmap.ReachabilityRequest{
				Objects: wrappedFallback,
				Starts:  []object.Commit{c256},
			},
			want: object.ErrFormatMismatch,
		},
		{
			name: "cross-format sparse filter",
			req: bitmap.ReachabilityRequest{
				Objects: wrappedFallback,
				Filter:  sparse256,
			},
			want: object.ErrFormatMismatch,
		},
		{
			name: "unset ExplicitRoot ID",
			req: bitmap.ReachabilityRequest{
				Objects:       wrappedFallback,
				ExplicitRoots: []revision.ExplicitRoot{revision.ExplicitPathRoot(object.ID{}, object.KindBlob, "x")},
			},
			want: object.ErrInvalidLookupArgument,
		},
	} {
		if err := bitmap.ValidateReachabilityRequest(tc.req); !errors.Is(err, tc.want) {
			t.Fatalf("ValidateReachabilityRequest(%s) = %v, want %v", tc.name, err, tc.want)
		}
		acc, _ := bitmap.NewAccelerator(built.Family, bitmap.DefaultReaderOptions())
		if _, _, err := acc.ComputeReachability(cctx, tc.req); !errors.Is(err, tc.want) {
			t.Fatalf("Accelerator.ComputeReachability(canceled, %s) = %v, want %v", tc.name, err, tc.want)
		}
	}

	// 2. Held non-commit object wrapped via LazyCommit in Excludes fails with UnexpectedObjectTypeError
	// under both inventoryBound=true and inventoryBound=false, across empty Starts and BoundaryTraversal.
	badBlobCommit, err := revision.LazyCommit(heldBlobID, wrappedFallback)
	if err != nil {
		t.Fatal(err)
	}
	badBlobCommitBoundary, err := revision.LazyCommit(heldBlobID, wrappedBoundary)
	if err != nil {
		t.Fatal(err)
	}
	for _, boundState := range []bool{true, false} {
		live.Store(boundState)
		if _, _, err := collectObjectWalk(ctx, wrappedFallback, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Excludes: []object.Commit{badBlobCommit},
			},
		}); !errors.Is(err, object.ErrUnexpectedObjectType) {
			t.Fatalf("WalkObjects(bound=%v, Excludes=[blob]) = %v, want ErrUnexpectedObjectType", boundState, err)
		}
		if _, _, err := collectObjectWalk(ctx, wrappedBoundary, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Excludes: []object.Commit{badBlobCommitBoundary},
			},
			Roots: []revision.ExplicitRoot{revision.ExplicitTreePathRoot(t2.ID(), "")},
		}); !errors.Is(err, object.ErrUnexpectedObjectType) {
			t.Fatalf("WalkObjects(bound=%v, BoundaryTraversal Excludes=[blob]) = %v, want ErrUnexpectedObjectType", boundState, err)
		}
		if _, _, err := wrappedFallback.ComputeReachability(ctx, bitmap.ReachabilityRequest{
			Excludes: []object.Commit{badBlobCommit},
		}); !errors.Is(err, object.ErrUnexpectedObjectType) {
			t.Fatalf("ComputeReachability(bound=%v, Excludes=[blob]) = %v, want ErrUnexpectedObjectType", boundState, err)
		}
	}
	live.Store(true)

	// 3. Unpersisted in-memory commit/tag/blob handles decline bitmap acceleration cleanly and
	// succeed via unaccelerated WalkObjects instead of failing with MissingObjectError.
	cMem, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t2,
		Parents:   []object.Commit{c2},
		Author:    testIdentity("Mem", 400),
		Committer: testIdentity("Mem", 400),
		Message:   object.NewStringContent("unpersisted virtual commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	bMem, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ephemeral blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	tagMem, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c2,
		Name:    "v-ephemeral",
		Tagger:  opt.Of(testIdentity("Tagger", 401)),
		Message: object.NewStringContent("ephemeral tag\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unbound cMem, store-bound cMem, ExplicitObjectRoot(cMem), and ExplicitObjectRoot(tagMem -> c2).
	for _, tc := range []struct {
		name   string
		def    revision.ObjectWalkDefinition
		expect []object.ID
	}{
		{
			name: "unbound in-memory Start commit",
			def: revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{cMem},
					Excludes: []object.Commit{mustLoadCommit(t, ctx, wrappedFallback, c2.ID())},
				},
			},
			expect: []object.ID{cMem.ID()},
		},
		{
			name: "BindReader-wrapped unpersisted Start commit",
			def: revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{object.BindReader(cMem, wrappedFallback).(object.Commit)},
					Excludes: []object.Commit{mustLoadCommit(t, ctx, wrappedFallback, c2.ID())},
				},
			},
			expect: []object.ID{cMem.ID()},
		},
		{
			name: "ExplicitObjectRoot unpersisted commit + tag",
			def: revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Excludes: []object.Commit{mustLoadCommit(t, ctx, wrappedFallback, c2.ID())},
				},
				Roots: []revision.ExplicitRoot{
					revision.ExplicitObjectRoot(cMem),
					revision.ExplicitObjectRoot(tagMem),
				},
			},
			expect: []object.ID{cMem.ID(), tagMem.ID()},
		},
	} {
		got, rep, wErr := collectObjectWalk(ctx, wrappedFallback, tc.def)
		if wErr != nil {
			t.Fatalf("%s failed: %v", tc.name, wErr)
		}
		if rep.PathsUnavailable {
			t.Fatalf("%s unexpectedly used bitmap acceleration on unpersisted in-memory object", tc.name)
		}
		wantSorted := slices.Clone(tc.expect)
		object.SortIDs(wantSorted)
		if !slices.Equal(entryIDSet(got), wantSorted) {
			t.Fatalf("%s IDs = %v, want %v", tc.name, entryIDSet(got), wantSorted)
		}
	}
	if _, ok, err := wrappedFallback.ComputeReachability(ctx, bitmap.ReachabilityRequest{
		Starts:        []object.Commit{cMem},
		ExplicitRoots: []revision.ExplicitRoot{revision.ExplicitObjectRoot(bMem)},
	}); err != nil || ok {
		t.Fatalf("ComputeReachability(unpersisted cMem + bMem) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// 4. Live inventory revocation:
	// Delete an object reachable only from c0 (already excluded when walking c2 ^c1? No: delete heldBlobID,
	// which is in c2! And also test mid-flight revocation between AccelerateObjectWalkPreWalk and plan.Run).
	// First: delete c0's blob (unreachable from c2 ^c1, or delete heldBlobID reachable from c2):
	// Suppose extra.txt (heldBlobID) is deleted from store and live flips to false!
	// Under DamageFallback, WalkObjects falls back to authoritative traversal (which fails with MissingObjectError
	// rather than silently emitting deleted heldBlobID!). Under DamageError, it fails with ErrCorrupt.
	store.deleteObject(heldBlobID)

	// Mid-flight revocation: plan is constructed while live==true, then live flips to false BEFORE plan.Run!
	wC2 := mustLoadCommit(t, ctx, wrappedFallback, c2.ID())
	wC1 := mustLoadCommit(t, ctx, wrappedFallback, c1.ID())
	live.Store(true)
	midReq := revision.ObjectAccelerationRequest{
		Objects: store,
		Format:  object.SHA1,
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{wC2},
			Excludes: []object.Commit{wC1},
		},
	}
	accFallback, _ := bitmap.NewAccelerator(built.Family, bitmap.DefaultReaderOptions())
	planFB, okFB, errFB := accFallback.AccelerateObjectWalkPreWalk(ctx, midReq)
	if errFB != nil || !okFB {
		t.Fatalf("AccelerateObjectWalkPreWalk(live=true) = (%v, %v)", okFB, errFB)
	}
	accErr, _ := bitmap.NewAccelerator(built.Family, rOptsErr)
	planErr, okErr, errPlan := accErr.AccelerateObjectWalkPreWalk(ctx, midReq)
	if errPlan != nil || !okErr {
		t.Fatalf("AccelerateObjectWalkPreWalk(DamageError, live=true) = (%v, %v)", okErr, errPlan)
	}

	// Flip live -> false simulating pack retirement before plan.Run executes!
	live.Store(false)
	if built.Family.IsInventoryBound(store) {
		t.Fatal("expected IsInventoryBound(store) == false after live=false")
	}
	if _, runErr := planFB.Run(ctx, func(e revision.ObjectWalkEntry) error {
		if e.ID == heldBlobID {
			t.Fatalf("planFB.Run emitted deleted blob %s after inventory revocation", heldBlobID)
		}
		return nil
	}); !errors.Is(runErr, object.ErrNotFound) {
		t.Fatalf("planFB.Run(after revocation, deleted blob) = %v, want ErrNotFound", runErr)
	}
	if _, runErr := planErr.Run(ctx, func(revision.ObjectWalkEntry) error { return nil }); !errors.Is(runErr, object.ErrCorrupt) {
		t.Fatalf("planErr.Run(after revocation, DamageError) = %v, want ErrCorrupt", runErr)
	}

	// Pre-planning revocation (live == false before WalkObjects / ComputeReachability):
	if _, _, err := collectObjectWalk(ctx, wrappedFallback, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{wC2}, Excludes: []object.Commit{wC1}},
	}); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("WalkObjects(DamageFallback after revocation) = %v, want ErrNotFound", err)
	}
	if _, _, err := collectObjectWalk(ctx, wrappedErr, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{wC2}, Excludes: []object.Commit{wC1}},
	}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("WalkObjects(DamageError after revocation) = %v, want ErrCorrupt", err)
	}
	if _, ok, err := wrappedFallback.ComputeReachability(ctx, bitmap.ReachabilityRequest{
		Starts:   []object.Commit{wC2},
		Excludes: []object.Commit{wC1},
	}); err != nil || ok {
		t.Fatalf("ComputeReachability(DamageFallback after revocation) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}
