package gitdir_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/midx"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func exactBloomPathSelector(target string) diff.Selector {
	base := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Path == target {
			return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
		}
		if in.Kind == diff.SubjectDirectory && strings.HasPrefix(target, in.Path+"/") {
			return diff.Selection{Select: false, Descendants: diff.DescendantsInclude}, nil
		}
		if strings.HasPrefix(in.Path, target+"/") && in.Shape == diff.ShapeFilesOnly {
			return diff.Selection{Select: true, Descendants: diff.DescendantsInclude}, nil
		}
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	})
	return revision.WithBloomPaths(base, target)
}

func accelIdent(sec int64) object.Identity {
	return object.Identity{
		Name:  "Accel Author",
		Email: "accel@example.test",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
}

func persistTestCommit(
	t testing.TB,
	ctx context.Context,
	store object.Store,
	sec int64,
	parents []object.Commit,
	files map[string]string,
	msg string,
) object.Commit {
	t.Helper()
	format := store.Format()
	entries := make([]object.Entry, 0, len(files))
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	var objs []object.Object
	for _, name := range names {
		blob, err := object.NewBlob(ctx, format, object.NewStringContent(files[name]))
		if err != nil {
			t.Fatalf("NewBlob(%s): %v", name, err)
		}
		objs = append(objs, blob)
		ent, err := object.NewEntry(name, object.ModeRegular, blob)
		if err != nil {
			t.Fatalf("NewEntry(%s): %v", name, err)
		}
		entries = append(entries, ent)
	}
	tree, err := object.NewTree(ctx, format, entries)
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	objs = append(objs, tree)
	c, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    accelIdent(sec),
		Committer: accelIdent(sec),
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	objs = append(objs, c)
	for _, o := range objs {
		if err := store.Persist(ctx, o); err != nil {
			t.Fatalf("Persist(%s): %v", o.ID(), err)
		}
	}
	loaded, err := store.Object(ctx, c.ID())
	if err != nil {
		t.Fatalf("Object(%s): %v", c.ID(), err)
	}
	return loaded.(object.Commit)
}

func packObjectsIntoStore(
	t testing.TB,
	ctx context.Context,
	src object.Reader,
	dst *gitdir.ObjectStore,
	ids []object.ID,
	pubOpts objpack.PackPublishOptions,
) *objpack.Packfile {
	t.Helper()
	wRes, err := corepack.Write(ctx, src, ids, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("corepack.Write: %v", err)
	}
	pf, err := dst.PublishPackBytes(ctx, wRes.PackBytes, pubOpts)
	if err != nil {
		t.Fatalf("PublishPackBytes: %v", err)
	}
	return pf
}

func collectWalkCommitIDs(t testing.TB, ctx context.Context, def revision.WalkDefinition) []object.ID {
	t.Helper()
	var ids []object.ID
	_, err := revision.Walk(ctx, def, func(e revision.WalkEntry) error {
		ids = append(ids, e.Commit.ID())
		return nil
	})
	if err != nil {
		t.Fatalf("revision.Walk: %v", err)
	}
	return ids
}

func collectWalkObjectSet(
	t testing.TB,
	ctx context.Context,
	r object.Reader,
	def revision.ObjectWalkDefinition,
) ([]object.ID, revision.ObjectWalkReport) {
	t.Helper()
	var ids []object.ID
	rep, err := revision.WalkObjects(ctx, r, def, func(e revision.ObjectWalkEntry) error {
		ids = append(ids, e.ID)
		return nil
	})
	if err != nil {
		t.Fatalf("revision.WalkObjects: %v", err)
	}
	object.SortIDs(ids)
	return ids, rep
}

func TestAcceleratorOptionsValidationAndNilSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	defOpts := gitdir.DefaultObjectOptions()
	if !defOpts.ReadReverseIndex || !defOpts.ReadCommitGraph || !defOpts.ReadBitmaps || defOpts.DisableMultiPackIndex {
		t.Fatalf("unexpected DefaultObjectOptions: %+v", defOpts)
	}
	var zeroOpts gitdir.ObjectOptions
	if zeroOpts.ReadReverseIndex || zeroOpts.ReadCommitGraph || zeroOpts.ReadBitmaps || zeroOpts.DisableMultiPackIndex {
		t.Fatalf("expected all scalar booleans false on zero ObjectOptions: %+v", zeroOpts)
	}
	if err := gitdir.DefaultCommitGraphOptions().Validate(); err != nil {
		t.Fatalf("DefaultCommitGraphOptions.Validate: %v", err)
	}
	if err := gitdir.DefaultBitmapOptions().Validate(); err != nil {
		t.Fatalf("DefaultBitmapOptions.Validate: %v", err)
	}

	// Upfront option validation precedes EnsureDir / os.Stat / cancelled context.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	absentDir := filepath.Join(t.TempDir(), "does-not-exist", "objects")

	for _, tc := range []struct {
		name string
		opts gitdir.ObjectOptions
		kind error
	}{
		{
			name: "invalid-cg-trust",
			opts: gitdir.ObjectOptions{CommitGraph: gitdir.CommitGraphOptions{Trust: commitgraph.TrustMode(99)}},
			kind: commitgraph.ErrInvalidOptions,
		},
		{
			name: "invalid-cg-damage",
			opts: gitdir.ObjectOptions{CommitGraph: gitdir.CommitGraphOptions{Damage: commitgraph.DamagePolicy(99)}},
			kind: commitgraph.ErrInvalidOptions,
		},
		{
			name: "invalid-cg-bloom-version",
			opts: gitdir.ObjectOptions{CommitGraph: gitdir.CommitGraphOptions{BloomVersion: commitgraph.BloomHashVersion(99)}},
			kind: commitgraph.ErrInvalidOptions,
		},
		{
			name: "invalid-bitmap-trust",
			opts: gitdir.ObjectOptions{Bitmap: gitdir.BitmapOptions{Trust: bitmap.TrustMode(99)}},
			kind: bitmap.ErrInvalidOptions,
		},
		{
			name: "invalid-bitmap-damage",
			opts: gitdir.ObjectOptions{Bitmap: gitdir.BitmapOptions{Damage: bitmap.DamagePolicy(99)}},
			kind: bitmap.ErrInvalidOptions,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := openTestObjectsWithOptions(t, context.Background(), absentDir, object.SHA1, tc.opts); !errors.Is(err, tc.kind) {
				t.Fatalf("NewObjectStoreWithOptions(context.Background(), %s) = %v, want %v", tc.name, err, tc.kind)
			}
			if _, stErr := os.Stat(filepath.Dir(absentDir)); !errors.Is(stErr, os.ErrNotExist) {
				t.Fatalf("NewObjectStoreWithOptions(context.Background(), %s) created directory before option validation", tc.name)
			}
			if _, err := gitdir.OpenObjects(cancelledCtx, absentDir, object.SHA1, tc.opts); !errors.Is(err, tc.kind) {
				t.Fatalf("OpenObjects(cancelled, %s) = %v, want %v", tc.name, err, tc.kind)
			}
		})
	}

	// Nil *ObjectStore and nil *repository.Repository preflight & capability checks.
	var nilStore *gitdir.ObjectStore
	if nilStore.UnwrapStore() != nil {
		t.Fatal("nil ObjectStore.UnwrapStore() != nil")
	}
	if nilStore.InterceptedCapabilities() != nil {
		t.Fatal("nil ObjectStore.InterceptedCapabilities() != nil")
	}
	if nilStore.CommitGraphStore() != nil {
		t.Fatal("nil ObjectStore.CommitGraphStore() != nil")
	}
	if _, err := nilStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
		PackIndexes: []string{"../escape.idx"},
	}); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("nilStore.WriteCommitGraph(outside root) = %v, want ErrOutsideRoot", err)
	}
	if _, err := nilStore.WriteCommitGraph(ctx, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nilStore.WriteCommitGraph = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nilStore.VerifyCommitGraph = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilStore.ExpireCommitGraph(ctx, objcommitgraph.DefaultExpireOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nilStore.ExpireCommitGraph = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := gitdir.WriteRepositoryCommitGraph(ctx, nil, objcommitgraph.WriteOptions{
		PackIndexes: []string{"../escape.idx"},
	}); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("WriteRepositoryCommitGraph(nil, outside root) = %v, want ErrOutsideRoot", err)
	}
	if _, err := gitdir.WriteRepositoryCommitGraph(ctx, nil, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WriteRepositoryCommitGraph(nil) = %v, want ErrCapabilityUnavailable", err)
	}

	memRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatalf("refmem.New: %v", err)
	}
	memRepo, err := repository.New(newTestMemStore(object.SHA1), memRefs, repository.DefaultOptions())
	if err != nil {
		t.Fatalf("repository.New(mem): %v", err)
	}
	if _, err := gitdir.WriteRepositoryCommitGraph(ctx, memRepo, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WriteRepositoryCommitGraph(memRepo) = %v, want ErrCapabilityUnavailable", err)
	}
}

func TestCommitGraphWiringRawBypassTruncatedTimeAndAlternates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-precedence",
		"REQ-commit-graph-alternate-layers",
		"REQ-conformance-graph-evidence",
		"REQ-conformance-graph-native-profile",
	)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			objectsDir := filepath.Join(t.TempDir(), "objects")
			store, err := openTestObjects(t, context.Background(), objectsDir, format)
			if err != nil {
				t.Fatalf("NewObjectStore: %v", err)
			}
			defer func() { _ = store.Close() }()

			if store.CommitGraphStore() == nil {
				t.Fatal("expected non-nil CommitGraphStore when ReadCommitGraph is true")
			}
			if _, ok := object.UnwrapAs[revision.GraphAccelerator](store); !ok {
				t.Fatal("expected revision.GraphAccelerator on default ObjectStore")
			}
			if _, ok := object.UnwrapAs[commitgraph.Source](store); !ok {
				t.Fatal("expected commitgraph.Source on default ObjectStore")
			}

			stage := newTestMemStore(format)
			c1 := persistTestCommit(t, ctx, stage, 1_700_000_100, nil, map[string]string{"a.txt": "v1\n"}, "c1\n")
			c2 := persistTestCommit(t, ctx, stage, 1_700_000_200, []object.Commit{c1}, map[string]string{"a.txt": "v1\n", "b.txt": "v2\n"}, "c2\n")
			var stagedIDs []object.ID
			_ = stage.Each(ctx, func(id object.ID) error {
				stagedIDs = append(stagedIDs, id)
				return nil
			})
			pf := packObjectsIntoStore(t, ctx, stage, store, stagedIDs, objpack.PackPublishOptions{
				WriteReverseIndex: true,
			})

			wOpts := objcommitgraph.DefaultWriteOptions()
			wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
			wRes, err := store.WriteCommitGraph(ctx, wOpts)
			if err != nil || wRes.NoOp {
				t.Fatalf("WriteCommitGraph: res=%+v err=%v", wRes, err)
			}

			// First lookup establishes commit and Bloom correspondence under TrustVerified.
			gotC2, err := store.Object(ctx, c2.ID())
			if err != nil {
				t.Fatalf("store.Object(c2): %v", err)
			}
			if ps, err := gotC2.(object.Commit).Parents(ctx); err != nil || len(ps) != 1 || ps[0].ID() != c1.ID() {
				t.Fatalf("c2.Parents = (%v, %v), want [%s]", ps, err, c1.ID())
			}
			ga, _ := object.UnwrapAs[revision.GraphAccelerator](store)
			if may, err := ga.MayContainChangedPath(ctx, c2.ID(), "untouched.txt"); err != nil || may {
				t.Fatalf("initial MayContainChangedPath(untouched.txt) = (%v, %v), want (false, nil)", may, err)
			}

			// Corrupt c2's compressed entry payload inside the .pack file while preserving
			// the pack header, trailer checksum, and .idx so store.Has(ctx, c2) remains true:
			// store.Object(c2) MUST serve commit-graph projections without reading .pack bytes!
			idxPos, c2Entry, ok := pf.Lookup(c2.ID())
			if !ok {
				t.Fatal("expected c2 in pack index")
			}
			c2End := pf.NextOffset()[idxPos]
			origPackBytes, err := os.ReadFile(pf.PackPath())
			if err != nil {
				t.Fatal(err)
			}
			corruptPackBytes := slices.Clone(origPackBytes)
			for off := c2Entry.Offset; off < c2End; off++ {
				corruptPackBytes[off] = 0xff
			}
			_ = os.Chmod(pf.PackPath(), 0o644)
			if err := os.WriteFile(pf.PackPath(), corruptPackBytes, 0o444); err != nil {
				t.Fatal(err)
			}

			cachedC2, err := store.Object(ctx, c2.ID())
			if err != nil {
				t.Fatalf("store.Object(c2) unexpectedly read corrupt pack entry: %v", err)
			}
			tr2, err := cachedC2.(object.Commit).Tree(ctx)
			if err != nil {
				t.Fatalf("cachedC2.Tree: %v", err)
			}
			origTr2, _ := c2.Tree(ctx)
			if tr2.ID() != origTr2.ID() {
				t.Fatalf("cachedC2.Tree = %s, want %s", tr2.ID(), origTr2.ID())
			}
			if may, err := ga.MayContainChangedPath(ctx, c2.ID(), "untouched.txt"); err != nil || may {
				t.Fatalf("cached MayContainChangedPath(untouched.txt) = (%v, %v), want (false, nil)", may, err)
			}

			// Under TrustNativeChecksum, even a cold OpenObjects serves c2's projection and Bloom
			// filter without reading .pack bytes, while VerifyCommitGraph and PersistValidated
			// unwrap past store to authoritativeStoreView / readRawObject and detect raw corruption!
			nativeOpts := gitdir.DefaultObjectOptions()
			nativeOpts.CommitGraph.Trust = commitgraph.TrustNativeChecksum
			nativeStore, err := gitdir.OpenObjects(ctx, objectsDir, format, nativeOpts)
			if err != nil {
				t.Fatalf("OpenObjects(TrustNativeChecksum): %v", err)
			}
			defer func() { _ = nativeStore.Close() }()

			coldC2, err := nativeStore.Object(ctx, c2.ID())
			if err != nil {
				t.Fatalf("cold TrustNativeChecksum Object(c2) unexpectedly read pack entry: %v", err)
			}
			if coldTr2, err := coldC2.(object.Commit).Tree(ctx); err != nil || coldTr2.ID() != origTr2.ID() {
				t.Fatalf("coldC2.Tree = (%v, %v), want %s", coldTr2, err, origTr2.ID())
			}
			coldGA, _ := object.UnwrapAs[revision.GraphAccelerator](nativeStore)
			if may, err := coldGA.MayContainChangedPath(ctx, c2.ID(), "untouched.txt"); err != nil || may {
				t.Fatalf("cold TrustNativeChecksum MayContainChangedPath = (%v, %v), want (false, nil)", may, err)
			}

			vRep, err := nativeStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{})
			if err != nil {
				t.Fatalf("VerifyCommitGraph: %v", err)
			}
			if vRep.Clean() {
				t.Fatal("VerifyCommitGraph unexpectedly passed over corrupted raw commit object")
			}
			nativeCGSrc, ok := object.UnwrapAs[commitgraph.Source](nativeStore)
			if !ok {
				t.Fatal("expected commitgraph.Source on nativeStore")
			}
			extVRep, err := commitgraph.VerifyAgainstObjects(ctx, nativeCGSrc, nativeStore, commitgraph.VerifyOptions{})
			if err != nil {
				t.Fatalf("VerifyAgainstObjects(nativeStore): %v", err)
			}
			if extVRep.Clean() {
				t.Fatal("VerifyAgainstObjects(nativeStore) did not unwrap past ObjectStore projection")
			}
			if _, err := commitgraph.UnwrapAuthoritativeReader(nativeStore).Object(ctx, c2.ID()); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("UnwrapAuthoritativeReader(nativeStore).Object(c2) = %v, want ErrCorrupt", err)
			}

			// PersistValidated must also read raw physical objects rather than trusting TrustNativeChecksum.
			if err := nativeStore.PersistValidated(ctx, c2); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("PersistValidated with corrupt existing packed commit = %v, want ErrCorrupt", err)
			}

			// Restore valid .pack bytes.
			_ = os.Chmod(pf.PackPath(), 0o644)
			if err := os.WriteFile(pf.PackPath(), origPackBytes, 0o444); err != nil {
				t.Fatal(err)
			}
			cleanRep, err := nativeStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{})
			if err != nil || !cleanRep.Clean() {
				t.Fatalf("VerifyCommitGraph after restore = (%+v, %v), want clean", cleanRep, err)
			}

			// ReadCommitGraph: false omits GraphAccelerator & CommitGraphStore, ignores damaged
			// commit-graph files on OpenObjects, and still supports explicit maintenance calls.
			cgPath := filepath.Join(objectsDir, "info", "commit-graph")
			validCGBytes, err := os.ReadFile(cgPath)
			if err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(cgPath, 0o644)
			if err := os.WriteFile(cgPath, []byte("damaged-commit-graph"), 0o444); err != nil {
				t.Fatal(err)
			}

			errOpts := gitdir.DefaultObjectOptions()
			errOpts.CommitGraph.Damage = commitgraph.DamageError
			if _, err := gitdir.OpenObjects(ctx, objectsDir, format, errOpts); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("OpenObjects(ReadCommitGraph=true, DamageError) on damaged graph = %v, want ErrCorrupt", err)
			}

			disabledOpts := gitdir.DefaultObjectOptions()
			disabledOpts.ReadCommitGraph = false
			disabledOpts.CommitGraph.Damage = commitgraph.DamageError
			disabledStore, err := gitdir.OpenObjects(ctx, objectsDir, format, disabledOpts)
			if err != nil {
				t.Fatalf("OpenObjects(ReadCommitGraph=false) failed on damaged graph: %v", err)
			}
			defer func() { _ = disabledStore.Close() }()
			if disabledStore.CommitGraphStore() != nil || disabledStore.UnwrapStore() != nil {
				t.Fatal("expected nil CommitGraphStore and UnwrapStore when ReadCommitGraph is false")
			}
			if _, ok := object.UnwrapAs[revision.GraphAccelerator](disabledStore); ok {
				t.Fatal("unexpected GraphAccelerator when ReadCommitGraph is false")
			}
			// Explicit VerifyCommitGraph and WriteCommitGraph still work when ReadCommitGraph is false!
			badRep, err := disabledStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{})
			if err != nil || badRep.Clean() {
				t.Fatalf("disabledStore.VerifyCommitGraph on damaged graph = (%+v, %v), want findings", badRep, err)
			}
			_ = os.Chmod(cgPath, 0o644)
			if err := os.WriteFile(cgPath, validCGBytes, 0o444); err != nil {
				t.Fatal(err)
			}

			// 34-bit truncated committer timestamp (>= 2^34): native-checksum profile serves
			// truncated 34-bit timestamp whereas verified profile falls back or errors!
			truncDir := filepath.Join(t.TempDir(), "objects")
			truncStore, err := openTestObjects(t, context.Background(), truncDir, format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = truncStore.Close() }()
			const fullLargeSec = (int64(1) << 34) + 777
			cTrunc := persistTestCommit(t, ctx, truncStore, fullLargeSec, nil, map[string]string{"t.txt": "34bit\n"}, "large-ts\n")
			truncGraphBytes := buildTruncatedSingleCommitGraphBytes(t, ctx, format, cTrunc)
			if err := os.WriteFile(filepath.Join(truncDir, "info", "commit-graph"), truncGraphBytes, 0o444); err != nil {
				t.Fatal(err)
			}
			if err := truncStore.CommitGraphStore().Refresh(ctx); err != nil {
				t.Fatalf("truncStore Refresh: %v", err)
			}

			// (a) TrustVerified + DamageFallback falls back to full authoritative time!
			truncVerOpts := gitdir.DefaultObjectOptions()
			truncVerOpts.CommitGraph.Trust = commitgraph.TrustVerified
			truncVerified, err := gitdir.OpenObjects(ctx, truncDir, format, truncVerOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = truncVerified.Close() }()
			gaVerified, _ := object.UnwrapAs[revision.GraphAccelerator](truncVerified)
			if ts, ok, err := gaVerified.CommitterTime(ctx, cTrunc.ID()); err != nil || !ok || ts != fullLargeSec {
				t.Fatalf("TrustVerified+DamageFallback CommitterTime = (%d, %v, %v), want (%d, true, nil)", ts, ok, err, fullLargeSec)
			}
			// (b) Default TrustNativeChecksum returns the 34-bit truncated timestamp (777)!
			gaNative, _ := object.UnwrapAs[revision.GraphAccelerator](truncStore)
			if ts, ok, err := gaNative.CommitterTime(ctx, cTrunc.ID()); err != nil || !ok || ts != 777 {
				t.Fatalf("TrustNativeChecksum CommitterTime = (%d, %v, %v), want (777, true, nil)", ts, ok, err)
			}
			// (c) TrustVerified + DamageError fails with ErrCorrupt!
			truncErrOpts := gitdir.DefaultObjectOptions()
			truncErrOpts.CommitGraph.Trust = commitgraph.TrustVerified
			truncErrOpts.CommitGraph.Damage = commitgraph.DamageError
			truncErrStore, err := gitdir.OpenObjects(ctx, truncDir, format, truncErrOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = truncErrStore.Close() }()
			gaErr, _ := object.UnwrapAs[revision.GraphAccelerator](truncErrStore)
			if _, _, err := gaErr.CommitterTime(ctx, cTrunc.ID()); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("TrustVerified+DamageError CommitterTime = %v, want ErrCorrupt", err)
			}

			// Alternates split commit-graph layer resolution + EditAlternates dynamic reload.
			altDir := filepath.Join(t.TempDir(), "alt-objects")
			altStore, err := openTestObjects(t, context.Background(), altDir, format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = altStore.Close() }()
			cAltBase := persistTestCommit(t, ctx, altStore, 1_700_010_000, nil, map[string]string{"base.txt": "alt\n"}, "alt-base\n")
			if _, err := altStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
				Selection: commitgraph.SelectAllHeld,
				Split:     commitgraph.SplitNoMerge,
			}); err != nil {
				t.Fatalf("altStore split WriteCommitGraph: %v", err)
			}

			borrowDir := filepath.Join(t.TempDir(), "borrow-objects")
			borrowStore, err := openTestObjects(t, context.Background(), borrowDir, format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = borrowStore.Close() }()
			if _, err := borrowStore.EditAlternates(ctx, nil, []gitdir.AlternateEdit{
				{Op: gitdir.AlternateAdd, Path: altDir},
			}, time.Second, time.Second); err != nil {
				t.Fatalf("EditAlternates: %v", err)
			}
			// Before writing any local graph, borrowStore discovers altStore's graph!
			cgSrc, _ := object.UnwrapAs[commitgraph.Source](borrowStore)
			if g, err := cgSrc.CommitGraph(ctx); err != nil || g == nil || g.NumCommits() != 1 {
				t.Fatalf("expected alternate commit-graph discovered after EditAlternates: g=%v err=%v", g, err)
			}
			// Write a local commit building on cAltBase as a split layer retaining altStore's base layer!
			altBaseLoaded, err := borrowStore.Object(ctx, cAltBase.ID())
			if err != nil {
				t.Fatal(err)
			}
			cBorrowTip := persistTestCommit(t, ctx, borrowStore, 1_700_010_100, []object.Commit{altBaseLoaded.(object.Commit)}, map[string]string{"base.txt": "alt\n", "tip.txt": "local\n"}, "borrow-tip\n")
			splitRes, err := borrowStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
				Selection: commitgraph.SelectCommits,
				Commits:   []object.ID{cBorrowTip.ID()},
				Split:     commitgraph.SplitNoMerge,
			})
			if err != nil || splitRes.Chain == nil || len(splitRes.Chain.Layers()) != 2 {
				t.Fatalf("borrowStore split WriteCommitGraph = (%+v, %v), want 2-layer chain across alternate+local", splitRes, err)
			}
			vBorrow, err := borrowStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{})
			if err != nil || !vBorrow.Clean() {
				t.Fatalf("borrowStore.VerifyCommitGraph = (%+v, %v), want clean", vBorrow, err)
			}
			// Convert borrowStore back to standalone commit-graph and run ExpireCommitGraph!
			if _, err := borrowStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
				Selection: commitgraph.SelectCommits,
				Commits:   []object.ID{cBorrowTip.ID()},
				Split:     commitgraph.SplitNone,
			}); err != nil {
				t.Fatalf("borrowStore standalone WriteCommitGraph: %v", err)
			}
			expSum, err := borrowStore.ExpireCommitGraph(ctx, objcommitgraph.ExpireOptions{
				ExpireBefore: time.Now().Add(time.Hour),
			})
			if err != nil || len(expSum.Removed) < 2 {
				t.Fatalf("borrowStore.ExpireCommitGraph = (%+v, %v), want >= 2 removed split files", expSum, err)
			}
		})
	}
}

// buildTruncatedSingleCommitGraphBytes builds a valid checksummed commit-graph
// v1 file for a single root commit whose committer timestamp exceeds 34 bits by
// encoding a surrogate timestamp (low 34 bits) and patching OIDL/CDAT + trailer.
func buildTruncatedSingleCommitGraphBytes(
	t testing.TB,
	ctx context.Context,
	format object.Format,
	targetCommit object.Commit,
) []byte {
	t.Helper()
	tr, err := targetCommit.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ident, err := targetCommit.Committer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	low34 := int64(uint64(ident.When.Seconds) & commitgraph.MaxCommitterTime)
	mem := newTestMemStore(format)
	if err := mem.Persist(ctx, tr); err != nil {
		t.Fatal(err)
	}
	surrogate, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tr,
		Author:    accelIdent(low34),
		Committer: accelIdent(low34),
		Message:   object.NewStringContent("surrogate\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Persist(ctx, surrogate); err != nil {
		t.Fatal(err)
	}
	wOpts := commitgraph.DefaultWriteOptions()
	wOpts.Format = format
	wOpts.DisableGenerationData = true
	built, err := commitgraph.Build(ctx, mem, nil, wOpts)
	if err != nil {
		t.Fatalf("surrogate commitgraph.Build: %v", err)
	}
	raw := bytes.Clone(built.Bytes)
	rawSize := format.RawSize()
	// Patch fanout and single OIDL digest from surrogate.ID() to targetCommit.ID().
	rep := commitgraph.InspectBytes(raw)
	var oidfOff, oidlOff uint64
	for _, ch := range rep.Chunks {
		switch ch.ID {
		case commitgraph.ChunkOIDFanout:
			oidfOff = ch.Offset
		case commitgraph.ChunkOIDLookup:
			oidlOff = ch.Offset
		}
	}
	firstByte := int(targetCommit.ID().RawBytes()[0])
	for i := range 256 {
		var count uint32
		if i >= firstByte {
			count = 1
		}
		binary.BigEndian.PutUint32(raw[int(oidfOff)+i*4:int(oidfOff)+(i+1)*4], count)
	}
	copy(raw[oidlOff:int(oidlOff)+rawSize], targetCommit.ID().RawBytes())

	trailerStart := len(raw) - rawSize
	sum, err := corepack.ComputeRawStreamDigest(format, raw[:trailerStart])
	if err != nil {
		t.Fatal(err)
	}
	copy(raw[trailerStart:], sum.RawBytes())
	if _, err := commitgraph.OpenFile(format, raw); err != nil {
		t.Fatalf("OpenFile on patched 34-bit commit-graph failed: %v", err)
	}
	return raw
}

func TestBitmapDiscoveryPrecedenceDisableMIDXAlternatesAndPromisor(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-one",
		"REQ-bitmap-alternates",
		"REQ-bitmap-walk-eligibility",
	)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			// Build a 3-commit restore history so accelerated walks return 1 object (c3)
			// with PathsUnavailable=true while unaccelerated plain walks return 3 objects.
			stageMem := newTestMemStore(format)
			c1 := persistTestCommit(t, ctx, stageMem, 100, nil, map[string]string{"base.txt": "b\n", "restore.txt": "same\n"}, "c1\n")
			c2 := persistTestCommit(t, ctx, stageMem, 200, []object.Commit{c1}, map[string]string{"base.txt": "b\n"}, "c2\n")
			c3 := persistTestCommit(t, ctx, stageMem, 300, []object.Commit{c2}, map[string]string{"base.txt": "b\n", "restore.txt": "same\n"}, "c3\n")
			var allIDs []object.ID
			_ = stageMem.Each(ctx, func(id object.ID) error {
				allIDs = append(allIDs, id)
				return nil
			})

			// 0. Standalone *objpack.Store without promisor packs is eligible for bitmap acceleration!
			standalonePackDir := filepath.Join(t.TempDir(), "pack")
			if err := os.MkdirAll(standalonePackDir, 0o777); err != nil {
				t.Fatal(err)
			}
			standalonePackStore, err := objpack.Open(context.Background(), standalonePackDir, format, objpack.DefaultOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = standalonePackStore.Close() }()
			pfStandalone, err := standalonePackStore.WriteAndPublishPackWithOptions(ctx, stageMem, allIDs, corepack.DefaultWriteOptions(), objpack.PackPublishOptions{
				WriteReverseIndex: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			pbmRes, err := standalonePackStore.WritePackBitmap(ctx, standalonePackStore, pfStandalone.Name(), objpack.DefaultBitmapWriteOptions())
			if err != nil {
				t.Fatalf("WritePackBitmap: %v", err)
			}
			wrappedPackStore, err := bitmap.WrapReader(standalonePackStore, pbmRes.Family, bitmap.DefaultReaderOptions())
			if err != nil {
				t.Fatal(err)
			}
			pC3, _ := wrappedPackStore.Object(ctx, c3.ID())
			pC2, _ := wrappedPackStore.Object(ctx, c2.ID())
			gotPackIDs, packRep := collectWalkObjectSet(t, ctx, wrappedPackStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{pC3.(object.Commit)},
					Excludes: []object.Commit{pC2.(object.Commit)},
				},
			})
			if !packRep.PathsUnavailable || !slices.Equal(gotPackIDs, []object.ID{c3.ID()}) {
				t.Fatalf("standalone *objpack.Store did not bitmap-accelerate: rep=%+v ids=%v", packRep, gotPackIDs)
			}

			// 1. Local MIDX .bitmap preferred over local pack .bitmap, and DisableMultiPackIndex skips MIDX .bitmap.
			localDir := filepath.Join(t.TempDir(), "local-objects")
			localStore, err := openTestObjects(t, context.Background(), localDir, format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = localStore.Close() }()
			pfLocal := packObjectsIntoStore(t, ctx, stageMem, localStore, allIDs, objpack.PackPublishOptions{
				WriteReverseIndex: true,
			})
			packBMRes, err := localStore.PackStore().WritePackBitmap(ctx, localStore, pfLocal.Name(), objpack.DefaultBitmapWriteOptions())
			if err != nil {
				t.Fatalf("WritePackBitmap: %v", err)
			}
			midxRes, err := localStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
				PreferredPack:     pfLocal.Name() + ".pack",
				WriteReverseIndex: true,
			})
			if err != nil {
				t.Fatalf("WriteMIDX: %v", err)
			}
			midxBMRes, err := localStore.MIDXStore().WriteActiveBitmap(ctx, localStore, objmidx.DefaultBitmapWriteOptions())
			if err != nil {
				t.Fatalf("MIDXStore.WriteActiveBitmap: %v", err)
			}

			bmSrc, ok := object.UnwrapAs[bitmap.Source](localStore)
			if !ok {
				t.Fatal("expected bitmap.Source on localStore")
			}
			famDefault, err := bmSrc.BitmapFamily(ctx)
			if err != nil || famDefault == nil || famDefault.Space().TargetChecksum() != midxRes.Checksum {
				t.Fatalf("BitmapFamily default = (%v, %v), want MIDX target %s", famDefault, err, midxRes.Checksum)
			}

			// WalkObjects and ReachabilityProvider.ComputeReachability over localStore accelerate directly!
			lC3, _ := localStore.Object(ctx, c3.ID())
			lC2, _ := localStore.Object(ctx, c2.ID())
			rp, ok := object.UnwrapAs[bitmap.ReachabilityProvider](localStore)
			if !ok {
				t.Fatal("expected bitmap.ReachabilityProvider on localStore")
			}
			reachRes, reachOK, reachErr := rp.ComputeReachability(ctx, bitmap.ReachabilityRequest{
				Starts:   []object.Commit{lC3.(object.Commit)},
				Excludes: []object.Commit{lC2.(object.Commit)},
			})
			if reachErr != nil || !reachOK || reachRes.Bits.PopCount() == 0 {
				t.Fatalf("localStore ComputeReachability(omitted Objects) = (ok=%v, pop=%d, err=%v)", reachOK, reachRes.Bits.PopCount(), reachErr)
			}
			cctx, cancel := context.WithCancel(ctx)
			cancel()
			if _, _, badErr := rp.ComputeReachability(cctx, bitmap.ReachabilityRequest{
				Starts: []object.Commit{nil},
			}); !errors.Is(badErr, object.ErrInvalidLookupArgument) {
				t.Fatalf("localStore ComputeReachability(canceled, nil commit) = %v, want ErrInvalidLookupArgument", badErr)
			}
			gotLocalIDs, localRep := collectWalkObjectSet(t, ctx, localStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{lC3.(object.Commit)},
					Excludes: []object.Commit{lC2.(object.Commit)},
				},
			})
			if !localRep.PathsUnavailable || !slices.Equal(gotLocalIDs, []object.ID{c3.ID()}) {
				t.Fatalf("localStore WalkObjects did not accelerate: rep=%+v ids=%v", localRep, gotLocalIDs)
			}

			// DisableMultiPackIndex: true skips MIDXStore in MemberReaders and selects pack .bitmap!
			noMIDXOpts := gitdir.DefaultObjectOptions()
			noMIDXOpts.DisableMultiPackIndex = true
			noMIDXStore, err := gitdir.OpenObjects(ctx, localDir, format, noMIDXOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = noMIDXStore.Close() }()
			for _, mr := range noMIDXStore.MemberReaders() {
				if mr == noMIDXStore.MIDXStore() {
					t.Fatal("DisableMultiPackIndex=true still exposed MIDXStore in MemberReaders")
				}
			}
			noMIDXBMSrc, _ := object.UnwrapAs[bitmap.Source](noMIDXStore)
			famNoMIDX, err := noMIDXBMSrc.BitmapFamily(ctx)
			if err != nil || famNoMIDX == nil || famNoMIDX.Space().TargetChecksum() != packBMRes.TargetChecksum {
				t.Fatalf("BitmapFamily(DisableMultiPackIndex=true) = (%v, %v), want pack target %s", famNoMIDX, err, packBMRes.TargetChecksum)
			}

			// ReadBitmaps: false disables ObjectReachabilityAccelerator and bitmap.Source.
			noBMOpts := gitdir.DefaultObjectOptions()
			noBMOpts.ReadBitmaps = false
			noBMStore, err := gitdir.OpenObjects(ctx, localDir, format, noBMOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = noBMStore.Close() }()
			if _, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](noBMStore); ok {
				t.Fatal("unexpected ObjectReachabilityAccelerator when ReadBitmaps is false")
			}
			if _, ok := object.UnwrapAs[bitmap.Source](noBMStore); ok {
				t.Fatal("unexpected bitmap.Source when ReadBitmaps is false")
			}

			// Corrupting local MIDX .bitmap falls through to local pack .bitmap under DamageFallback,
			// and fails with ErrCorrupt under DamageError!
			_ = os.Chmod(midxBMRes.Path, 0o644)
			if err := os.WriteFile(midxBMRes.Path, []byte("corrupt-midx-bitmap"), 0o444); err != nil {
				t.Fatal(err)
			}
			famFallback, err := bmSrc.BitmapFamily(ctx)
			if err != nil || famFallback == nil || famFallback.Space().TargetChecksum() != packBMRes.TargetChecksum {
				t.Fatalf("BitmapFamily(DamageFallback on corrupt MIDX bitmap) = (%v, %v), want pack target %s", famFallback, err, packBMRes.TargetChecksum)
			}
			bmErrOpts := gitdir.DefaultObjectOptions()
			bmErrOpts.Bitmap.Damage = bitmap.DamageError
			bmErrStore, err := gitdir.OpenObjects(ctx, localDir, format, bmErrOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = bmErrStore.Close() }()
			bmErrSrc, _ := object.UnwrapAs[bitmap.Source](bmErrStore)
			if _, err := bmErrSrc.BitmapFamily(ctx); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("BitmapFamily(DamageError) = %v, want ErrCorrupt", err)
			}

			// 2. Local vs Alternates precedence (REQ-bitmap-one & REQ-bitmap-alternates):
			//    - Alternate holds c1..c3 with a MIDX .bitmap.
			//    - Borrower initially holds only loose commit c4 (on top of c3) without any local bitmap ->
			//      uses alternate's MIDX .bitmap and fill-in walks c4!
			//    - Once borrower writes a local pack .bitmap, borrower stops at local pack .bitmap
			//      rather than using alternate's MIDX .bitmap!
			altBMDir := filepath.Join(t.TempDir(), "alt-bm-objects")
			altBMStore, err := openTestObjects(t, context.Background(), altBMDir, format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = altBMStore.Close() }()
			pfAlt := packObjectsIntoStore(t, ctx, stageMem, altBMStore, allIDs, objpack.PackPublishOptions{
				WriteReverseIndex: true,
			})
			altMIDXRes, err := altBMStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
				PreferredPack:     pfAlt.Name() + ".pack",
				WriteReverseIndex: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := altBMStore.MIDXStore().WriteActiveBitmap(ctx, altBMStore, objmidx.DefaultBitmapWriteOptions()); err != nil {
				t.Fatal(err)
			}

			borrowBMDir := filepath.Join(t.TempDir(), "borrow-bm-objects")
			borrowBMStore, err := openTestObjects(t, context.Background(), borrowBMDir, format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = borrowBMStore.Close() }()
			if _, err := borrowBMStore.EditAlternates(ctx, nil, []gitdir.AlternateEdit{
				{Op: gitdir.AlternateAdd, Path: altBMDir},
			}, time.Second, time.Second); err != nil {
				t.Fatal(err)
			}

			bC3, _ := borrowBMStore.Object(ctx, c3.ID())
			c4 := persistTestCommit(t, ctx, borrowBMStore, 400, []object.Commit{bC3.(object.Commit)}, map[string]string{
				"base.txt":    "b\n",
				"restore.txt": "same\n",
				"local.txt":   "borrow-local\n",
			}, "c4\n")
			borrowBMSrc, _ := object.UnwrapAs[bitmap.Source](borrowBMStore)
			famFromAlt, err := borrowBMSrc.BitmapFamily(ctx)
			if err != nil || famFromAlt == nil || famFromAlt.Space().TargetChecksum() != altMIDXRes.Checksum {
				t.Fatalf("borrower BitmapFamily without local bitmap = (%v, %v), want alternate MIDX %s", famFromAlt, err, altMIDXRes.Checksum)
			}
			bC2, _ := borrowBMStore.Object(ctx, c2.ID())
			_, borrowRep := collectWalkObjectSet(t, ctx, borrowBMStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{c4},
					Excludes: []object.Commit{bC2.(object.Commit)},
				},
			})
			if !borrowRep.PathsUnavailable {
				t.Fatal("expected borrower walk to accelerate using alternate MIDX bitmap")
			}

			// Write a self-contained local pack + pack .bitmap in borrower -> local pack .bitmap wins over alternate MIDX!
			var c4Closure []object.ID
			_ = stageMem.Each(ctx, func(id object.ID) error {
				c4Closure = append(c4Closure, id)
				return nil
			})
			_ = borrowBMStore.LocalEach(ctx, func(id object.ID) error {
				c4Closure = append(c4Closure, id)
				return nil
			})
			pfBorrow := packObjectsIntoStore(t, ctx, borrowBMStore, borrowBMStore, c4Closure, objpack.PackPublishOptions{
				WriteReverseIndex: true,
			})
			localPackBM, err := borrowBMStore.PackStore().WritePackBitmap(ctx, borrowBMStore, pfBorrow.Name(), objpack.DefaultBitmapWriteOptions())
			if err != nil {
				t.Fatal(err)
			}
			famLocalWins, err := borrowBMSrc.BitmapFamily(ctx)
			if err != nil || famLocalWins == nil || famLocalWins.Space().TargetChecksum() != localPackBM.TargetChecksum {
				t.Fatalf("borrower BitmapFamily with local pack bitmap = (%v, %v), want local pack %s", famLocalWins, err, localPackBM.TargetChecksum)
			}

			// PromisorConfigured: true on ObjectStore declines bitmap walk acceleration.
			promOpts := gitdir.DefaultObjectOptions()
			promOpts.PromisorConfigured = true
			promStore, err := gitdir.OpenObjects(ctx, borrowBMDir, format, promOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = promStore.Close() }()
			prC4, _ := promStore.Object(ctx, c4.ID())
			prC2, _ := promStore.Object(ctx, c2.ID())
			_, promRep := collectWalkObjectSet(t, ctx, promStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{prC4.(object.Commit)},
					Excludes: []object.Commit{prC2.(object.Commit)},
				},
			})
			if promRep.PathsUnavailable {
				t.Fatal("PromisorConfigured=true unexpectedly bitmap-accelerated")
			}
		})
	}
}

func TestRepositoryReplacementsParentOverridesShallowAndEdgeInputs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-accelerator",
		"REQ-replace-graph-write",
		"REQ-commit-graph-grafts",
		"REQ-commit-graph-shallow-read",
		"REQ-conformance-graph-evidence",
	)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			repoDir := filepath.Join(t.TempDir(), "repo.git")
			initOpts := gitdir.DefaultInitOptions()
			initOpts.Bare = true
			initOpts.Format = format
			if _, err := gitdir.Init(ctx, repoDir, initOpts); err != nil {
				t.Fatalf("gitdir.Init: %v", err)
			}

			// 1. Empty unborn repository: WriteRepositoryCommitGraph with SelectReachable succeeds as EmptyNoOp!
			emptyRepo, err := gitdir.Open(ctx, repoDir, gitdir.DefaultOpenOptions())
			if err != nil {
				t.Fatalf("gitdir.Open(empty): %v", err)
			}
			emptyWriteRes, err := gitdir.WriteRepositoryCommitGraph(ctx, emptyRepo, objcommitgraph.WriteOptions{
				Selection: commitgraph.SelectReachable,
			})
			if err != nil || !emptyWriteRes.NoOp || !emptyWriteRes.EmptyNoOp {
				t.Fatalf("WriteRepositoryCommitGraph(empty unborn) = (%+v, %v), want EmptyNoOp", emptyWriteRes, err)
			}

			rawStore, ok := object.UnwrapAs[*gitdir.ObjectStore](emptyRepo.RawObjects())
			if !ok {
				t.Fatal("expected *gitdir.ObjectStore on RawObjects")
			}

			// Build original history: cOrigRoot -> cOrigMid -> cTip, plus replacement history: cReplRoot -> cReplMid.
			// Notice cOrigMid only touches "orig.txt" (so its Bloom filter says DefinitelyNot for "secret-replaced.txt"!),
			// whereas cReplMid touches "secret-replaced.txt" and has higher generation / different committer time!
			cOrigRoot := persistTestCommit(t, ctx, rawStore, 1000, nil, map[string]string{"base.txt": "1\n"}, "orig-root\n")
			cOrigMid := persistTestCommit(t, ctx, rawStore, 2000, []object.Commit{cOrigRoot}, map[string]string{"base.txt": "1\n", "orig.txt": "2\n"}, "orig-mid\n")
			cTip := persistTestCommit(t, ctx, rawStore, 3000, []object.Commit{cOrigMid}, map[string]string{"base.txt": "1\n", "orig.txt": "2\n", "tip.txt": "3\n"}, "tip\n")

			cReplParent := persistTestCommit(t, ctx, rawStore, 1500, nil, map[string]string{"base.txt": "1\n"}, "repl-parent\n")
			cReplMid := persistTestCommit(t, ctx, rawStore, 2500, []object.Commit{cReplParent}, map[string]string{
				"base.txt":            "1\n",
				"orig.txt":            "2\n",
				"secret-replaced.txt": "injected-by-replacement\n",
			}, "repl-mid\n")

			tagIdent := accelIdent(3100)
			tagTip, err := object.NewTag(ctx, format, object.TagSpec{
				Target:  cTip,
				Name:    "v1.0",
				Tagger:  opt.Of(tagIdent),
				Message: object.NewStringContent("release tag\n"),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := rawStore.Persist(ctx, tagTip); err != nil {
				t.Fatal(err)
			}
			extraBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("non-commit-ref-target\n"))
			if err := rawStore.Persist(ctx, extraBlob); err != nil {
				t.Fatal(err)
			}
			cTaggedOrig := persistTestCommit(t, ctx, rawStore, 3200, nil, map[string]string{"tagged.txt": "orig\n"}, "tagged-orig\n")
			tagOrig, err := object.NewTag(ctx, format, object.TagSpec{
				Target:  cTaggedOrig,
				Name:    "replaced-tag",
				Tagger:  opt.Of(tagIdent),
				Message: object.NewStringContent("original tag to commit\n"),
			})
			if err != nil {
				t.Fatal(err)
			}
			tagRepl, err := object.NewTag(ctx, format, object.TagSpec{
				Target:  extraBlob,
				Name:    "replaced-tag",
				Tagger:  opt.Of(tagIdent),
				Message: object.NewStringContent("replacement tag to blob\n"),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := rawStore.Persist(ctx, tagOrig, tagRepl); err != nil {
				t.Fatal(err)
			}

			// Pack all objects and write a pack .bitmap covering cTip and cOrigRoot BEFORE installing refs/replace!
			var allHeld []object.ID
			_ = rawStore.Each(ctx, func(id object.ID) error {
				allHeld = append(allHeld, id)
				return nil
			})
			pf := packObjectsIntoStore(t, ctx, rawStore, rawStore, allHeld, objpack.PackPublishOptions{
				WriteReverseIndex: true,
			})
			pbmOpts := objpack.DefaultBitmapWriteOptions()
			pbmOpts.Build.Selection = bitmap.SelectExplicit
			pbmOpts.Build.SelectedCommits = []object.ID{cOrigRoot.ID(), cTip.ID()}
			if _, err := rawStore.PackStore().WritePackBitmap(ctx, rawStore, pf.Name(), pbmOpts); err != nil {
				t.Fatalf("WritePackBitmap: %v", err)
			}

			// Install refs/heads/main -> cTip, refs/tags/v1.0 -> tagTip, refs/blobs/raw -> extraBlob,
			// and refs/replace/<cOrigMid> -> cReplMid, plus a dangling raw ref file.
			replRefName := reference.MustNewName("refs/replace/" + cOrigMid.ID().String())
			if _, err := emptyRepo.References().Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: reference.MustNewName("refs/heads/main"), Old: reference.ExpectNoRef(), New: reference.SetDirect(cTip.ID())},
					{Name: reference.MustNewName("refs/tags/v1.0"), Old: reference.ExpectNoRef(), New: reference.SetDirect(tagTip.ID())},
					{Name: reference.MustNewName("refs/tags/replaced-tag"), Old: reference.ExpectNoRef(), New: reference.SetDirect(tagOrig.ID())},
					{Name: reference.MustNewName("refs/blobs/raw"), Old: reference.ExpectNoRef(), New: reference.SetDirect(extraBlob.ID())},
					{Name: replRefName, Old: reference.ExpectNoRef(), New: reference.SetDirect(cReplMid.ID())},
					{Name: reference.MustNewName("refs/replace/" + tagOrig.ID().String()), Old: reference.ExpectNoRef(), New: reference.SetDirect(tagRepl.ID())},
				},
			}); err != nil {
				t.Fatalf("Update refs: %v", err)
			}
			// Plant a dangling loose ref on disk so WriteRepositoryCommitGraph verifies dangling-ref tolerance.
			danglingID, _ := object.ParseID(format, strings.Repeat("e", format.HexSize()))
			danglingPath := filepath.Join(repoDir, "refs", "heads", "dangling")
			if err := os.MkdirAll(filepath.Dir(danglingPath), 0o777); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(danglingPath, []byte(danglingID.String()+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = gitdir.Close(emptyRepo)

			// 2. Re-open with EnableReplacements: true and write reachable commit-graph via WriteRepositoryCommitGraph!
			openOpts := gitdir.DefaultOpenOptions()
			openOpts.EnableReplacements = true
			replRepo, err := gitdir.Open(ctx, repoDir, openOpts)
			if err != nil {
				t.Fatalf("gitdir.Open(EnableReplacements=true): %v", err)
			}
			defer func() { _ = gitdir.Close(replRepo) }()

			cgWriteRes, err := gitdir.WriteRepositoryCommitGraph(ctx, replRepo, objcommitgraph.WriteOptions{
				Selection:    commitgraph.SelectReachable,
				ChangedPaths: commitgraph.ChangedPathsEnabled,
			})
			if err != nil || cgWriteRes.NoOp || cgWriteRes.File == nil {
				t.Fatalf("WriteRepositoryCommitGraph with active replacement ref = (%+v, %v)", cgWriteRes, err)
			}

			// Verify written commit-graph recorded cOrigMid's UNWRAPPED parent (cOrigRoot), NOT cReplParent!
			posOrigMid, inCG := cgWriteRes.File.Lookup(cOrigMid.ID())
			if !inCG {
				t.Fatalf("expected cOrigMid in written commit-graph")
			}
			recOrigMid, err := cgWriteRes.File.CommitDataAt(posOrigMid)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(recOrigMid.ParentIDs, []object.ID{cOrigRoot.ID()}) {
				t.Fatalf("commit-graph recorded parents %v for cOrigMid, want unwrapped [%s]", recOrigMid.ParentIDs, cOrigRoot.ID())
			}
			if _, ok := cgWriteRes.File.Lookup(cTaggedOrig.ID()); !ok {
				t.Fatalf("expected cTaggedOrig peeled via unwrapped tagOrig in written commit-graph")
			}

			// Verify history walk over replRepo.Objects() bypasses commit-graph generations, Bloom filters,
			// and bitmaps under active replacements (REQ-replace-accelerator)!
			tipRepl, err := replRepo.Objects().Object(ctx, cTip.ID())
			if err != nil {
				t.Fatal(err)
			}
			walkIDs := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
				Starts: []object.Commit{tipRepl.(object.Commit)},
			})
			wantReplWalk := []object.ID{cTip.ID(), cOrigMid.ID(), cReplParent.ID()}
			if !slices.Equal(walkIDs, wantReplWalk) {
				t.Fatalf("replacement-aware walk = %v, want %v", walkIDs, wantReplWalk)
			}

			// Pathspec walk for "secret-replaced.txt" MUST NOT be pruned by cOrigMid's Bloom filter!
			pathWalkIDs := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
				Starts: []object.Commit{tipRepl.(object.Commit)},
				Options: revision.WalkOptions{
					PathSelector: exactBloomPathSelector("secret-replaced.txt"),
				},
			})
			if !slices.Contains(pathWalkIDs, cOrigMid.ID()) {
				t.Fatalf("Bloom filter falsely pruned replaced commit cOrigMid on secret-replaced.txt: got %v", pathWalkIDs)
			}

			// Object walk over replRepo.Objects() MUST bypass bitmaps (PathsUnavailable=false) and include cReplParent's closure!
			objWalkIDs, objWalkRep := collectWalkObjectSet(t, ctx, replRepo.Objects(), revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{tipRepl.(object.Commit)}},
			})
			if objWalkRep.PathsUnavailable {
				t.Fatal("bitmap accelerator was not bypassed under active replacements")
			}
			if !slices.Contains(objWalkIDs, cReplParent.ID()) || slices.Contains(objWalkIDs, cOrigRoot.ID()) {
				t.Fatalf("replacement object walk IDs = %v, want cReplParent included and cOrigRoot excluded", objWalkIDs)
			}

			// pack.ReadStoredEntry over replRepo.Objects() refuses raw reuse on replaced cOrigMid while reusing unreplaced cTip!
			if _, availReplaced, rErr := corepack.ReadStoredEntry(ctx, replRepo.Objects(), cOrigMid.ID()); rErr != nil || availReplaced {
				t.Fatalf("ReadStoredEntry(replaced cOrigMid) = (avail=%v, err=%v), want (false, nil)", availReplaced, rErr)
			}
			if entUnrep, availUnrep, rErr := corepack.ReadStoredEntry(ctx, replRepo.Objects(), cTip.ID()); rErr != nil || !availUnrep {
				t.Fatalf("ReadStoredEntry(unreplaced cTip) = (avail=%v, err=%v), want (true, nil)", availUnrep, rErr)
			} else {
				_ = entUnrep.Stream.Close()
				_ = entUnrep.Pin.Release()
			}

			// 3. WithParentOverrides, shallow boundary, invalid IDs, and cancelled context on ObjectStore.
			replRawStore, _ := object.UnwrapAs[*gitdir.ObjectStore](replRepo.RawObjects())
			overrideReader := shallow.WithParentOverrides(replRawStore, map[object.ID][]object.ID{
				cTip.ID(): {cOrigRoot.ID()},
			})
			tipOverridden, err := overrideReader.Object(ctx, cTip.ID())
			if err != nil {
				t.Fatal(err)
			}
			overrideIDs := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
				Starts: []object.Commit{tipOverridden.(object.Commit)},
			})
			if !slices.Equal(overrideIDs, []object.ID{cTip.ID(), cOrigRoot.ID()}) {
				t.Fatalf("WithParentOverrides walk = %v, want [%s %s]", overrideIDs, cTip.ID(), cOrigRoot.ID())
			}

			// Shallow boundary: ChangeShallow makes cOrigMid a shallow boundary -> commit-graph remains readable
			// for non-boundary fields while walk stops at cOrigMid, bitmaps decline, and WriteCommitGraph is ShallowNoOp!
			if _, err := replRawStore.ChangeShallow(ctx, shallow.ChangeOptions{
				Expected:    nil,
				Replacement: []object.ID{cOrigMid.ID()},
			}); err != nil {
				t.Fatalf("ChangeShallow: %v", err)
			}
			rawTip, _ := replRawStore.Object(ctx, cTip.ID())
			shallowWalkIDs := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
				Starts: []object.Commit{rawTip.(object.Commit)},
			})
			if !slices.Equal(shallowWalkIDs, []object.ID{cTip.ID(), cOrigMid.ID()}) {
				t.Fatalf("shallow walk = %v, want [%s %s]", shallowWalkIDs, cTip.ID(), cOrigMid.ID())
			}
			_, shallowObjRep := collectWalkObjectSet(t, ctx, replRawStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{rawTip.(object.Commit)}},
			})
			if shallowObjRep.PathsUnavailable {
				t.Fatal("shallow store unexpectedly used bitmap acceleration")
			}
			shWriteRes, err := gitdir.WriteRepositoryCommitGraph(ctx, replRepo, objcommitgraph.WriteOptions{
				Selection: commitgraph.SelectReachable,
			})
			if err != nil || !shWriteRes.NoOp || !shWriteRes.ShallowNoOp {
				t.Fatalf("WriteRepositoryCommitGraph on shallow repo = (%+v, %v), want ShallowNoOp", shWriteRes, err)
			}

			// Invalid IDs and cancelled context on ObjectStore + GraphAccelerator + BitmapSource.
			ga, _ := object.UnwrapAs[revision.GraphAccelerator](replRawStore)
			bmSrc, _ := object.UnwrapAs[bitmap.Source](replRawStore)
			nullID, _ := format.NullID()
			otherFmt := object.SHA256
			if format == object.SHA256 {
				otherFmt = object.SHA1
			}
			wrongFmtID, _ := object.ParseID(otherFmt, strings.Repeat("a", otherFmt.HexSize()))

			if _, _, err := ga.CommitterTime(ctx, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
				t.Fatalf("CommitterTime(unset) = %v, want ErrInvalidLookupArgument", err)
			}
			if _, _, err := ga.CommitterTime(ctx, nullID); !errors.Is(err, object.ErrInvalidLookupArgument) {
				t.Fatalf("CommitterTime(null) = %v, want ErrInvalidLookupArgument", err)
			}
			if _, _, err := ga.CommitterTime(ctx, wrongFmtID); !errors.Is(err, object.ErrFormatMismatch) {
				t.Fatalf("CommitterTime(wrongFmt) = %v, want ErrFormatMismatch", err)
			}
			if _, _, _, err := ga.CommitGeneration(ctx, nullID); !errors.Is(err, object.ErrInvalidLookupArgument) {
				t.Fatalf("CommitGeneration(null) = %v, want ErrInvalidLookupArgument", err)
			}
			if _, err := ga.MayContainChangedPath(ctx, wrongFmtID, "a.txt"); !errors.Is(err, object.ErrFormatMismatch) {
				t.Fatalf("MayContainChangedPath(wrongFmt) = %v, want ErrFormatMismatch", err)
			}

			cancelledCtx, cancel := context.WithCancel(ctx)
			cancel()
			if _, _, err := ga.CommitterTime(cancelledCtx, cTip.ID()); !errors.Is(err, context.Canceled) {
				t.Fatalf("CommitterTime(cancelled) = %v, want context.Canceled", err)
			}
			if _, err := bmSrc.BitmapFamily(cancelledCtx); !errors.Is(err, context.Canceled) {
				t.Fatalf("BitmapFamily(cancelled) = %v, want context.Canceled", err)
			}
		})
	}
}

func TestAcceleratedObjectStoreEquivalenceProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-precedence",
		"REQ-commit-graph-alternate-layers",
		"REQ-bitmap-one",
		"REQ-bitmap-alternates",
		"REQ-conformance-graph-evidence",
	)
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		numAltCommits := rapid.IntRange(1, 3).Draw(rt, "numAltCommits")
		numLocalCommits := rapid.IntRange(1, 4).Draw(rt, "numLocalCommits")
		readCG := rapid.Bool().Draw(rt, "readCommitGraph")
		readBM := rapid.Bool().Draw(rt, "readBitmaps")
		disableMIDX := rapid.Bool().Draw(rt, "disableMIDX")
		splitCG := rapid.Bool().Draw(rt, "splitCG")
		useMIDXBM := rapid.Bool().Draw(rt, "useMIDXBM")

		baseTmp := t.TempDir()
		altDir := filepath.Join(baseTmp, "alt")
		localDir := filepath.Join(baseTmp, "local")

		altStore, err := openTestObjects(t, context.Background(), altDir, format)
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = altStore.Close() }()

		var commits []object.Commit
		for i := range numAltCommits {
			var parents []object.Commit
			if i > 0 {
				pIdx := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("altParent_%d", i))
				parents = append(parents, commits[pIdx])
			}
			c := persistTestCommit(t, ctx, altStore, int64(1000+i*100), parents, map[string]string{
				fmt.Sprintf("f_%d.txt", i): fmt.Sprintf("alt-%d\n", i),
			}, fmt.Sprintf("alt-%d\n", i))
			commits = append(commits, c)
		}
		var altIDs []object.ID
		_ = altStore.LocalEach(ctx, func(id object.ID) error {
			altIDs = append(altIDs, id)
			return nil
		})
		pfAlt := packObjectsIntoStore(t, ctx, altStore, altStore, altIDs, objpack.PackPublishOptions{
			WriteReverseIndex: true,
		})
		if useMIDXBM {
			if _, err := altStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
				PreferredPack:     pfAlt.Name() + ".pack",
				WriteReverseIndex: true,
			}); err != nil {
				rt.Fatal(err)
			}
			if _, err := altStore.MIDXStore().WriteActiveBitmap(ctx, altStore, objmidx.DefaultBitmapWriteOptions()); err != nil {
				rt.Fatal(err)
			}
		} else {
			if _, err := altStore.PackStore().WritePackBitmap(ctx, altStore, pfAlt.Name(), objpack.DefaultBitmapWriteOptions()); err != nil {
				rt.Fatal(err)
			}
		}
		if _, err := altStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
			Selection:    commitgraph.SelectAllHeld,
			ChangedPaths: commitgraph.ChangedPathsEnabled,
			Split:        commitgraph.SplitNoMerge,
		}); err != nil {
			rt.Fatal(err)
		}

		// Build local store borrowing from altStore.
		writerStore, err := openTestObjects(t, context.Background(), localDir, format)
		if err != nil {
			rt.Fatal(err)
		}
		if _, err := writerStore.EditAlternates(ctx, nil, []gitdir.AlternateEdit{
			{Op: gitdir.AlternateAdd, Path: altDir},
		}, time.Second, time.Second); err != nil {
			_ = writerStore.Close()
			rt.Fatal(err)
		}
		for j := range numLocalCommits {
			idx := numAltCommits + j
			p1 := rapid.IntRange(0, len(commits)-1).Draw(rt, fmt.Sprintf("locP1_%d", j))
			p1Obj, err := writerStore.Object(ctx, commits[p1].ID())
			if err != nil {
				_ = writerStore.Close()
				rt.Fatal(err)
			}
			parents := []object.Commit{p1Obj.(object.Commit)}
			if len(commits) > 1 && rapid.Bool().Draw(rt, fmt.Sprintf("merge_%d", j)) {
				p2 := rapid.IntRange(0, len(commits)-1).Draw(rt, fmt.Sprintf("locP2_%d", j))
				if p2 != p1 {
					p2Obj, _ := writerStore.Object(ctx, commits[p2].ID())
					parents = append(parents, p2Obj.(object.Commit))
				}
			}
			c := persistTestCommit(t, ctx, writerStore, int64(2000+j*100), parents, map[string]string{
				fmt.Sprintf("loc_%d.txt", j): fmt.Sprintf("local-%d\n", idx),
			}, fmt.Sprintf("local-%d\n", j))
			commits = append(commits, c)
		}
		splitMode := commitgraph.SplitNone
		if splitCG {
			splitMode = commitgraph.SplitNoMerge
		}
		if _, err := writerStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
			Selection:    commitgraph.SelectCommits,
			Commits:      []object.ID{commits[len(commits)-1].ID()},
			ChangedPaths: commitgraph.ChangedPathsEnabled,
			Split:        splitMode,
		}); err != nil {
			_ = writerStore.Close()
			rt.Fatal(err)
		}
		_ = writerStore.Close()

		// Compare configured store against completely unaccelerated reference store.
		plainStore, err := gitdir.OpenObjects(ctx, localDir, format, gitdir.ObjectOptions{
			ReadReverseIndex:      true,
			ReadCommitGraph:       false,
			ReadBitmaps:           false,
			DisableMultiPackIndex: true,
		})
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = plainStore.Close() }()

		accelStore, err := gitdir.OpenObjects(ctx, localDir, format, gitdir.ObjectOptions{
			ReadReverseIndex:      true,
			ReadCommitGraph:       readCG,
			ReadBitmaps:           readBM,
			DisableMultiPackIndex: disableMIDX,
			CommitGraph:           gitdir.DefaultCommitGraphOptions(),
			Bitmap:                gitdir.DefaultBitmapOptions(),
		})
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = accelStore.Close() }()

		startIdx := rapid.IntRange(numAltCommits, len(commits)-1).Draw(rt, "startIdx")
		exclIdx := rapid.IntRange(0, startIdx-1).Draw(rt, "exclIdx")

		pStart, _ := plainStore.Object(ctx, commits[startIdx].ID())
		pExcl, _ := plainStore.Object(ctx, commits[exclIdx].ID())
		aStart, _ := accelStore.Object(ctx, commits[startIdx].ID())
		aExcl, _ := accelStore.Object(ctx, commits[exclIdx].ID())

		wantCommits := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
			Starts:   []object.Commit{pStart.(object.Commit)},
			Excludes: []object.Commit{pExcl.(object.Commit)},
			Options:  revision.WalkOptions{Order: revision.OrderTopological},
		})
		gotCommits := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
			Starts:   []object.Commit{aStart.(object.Commit)},
			Excludes: []object.Commit{aExcl.(object.Commit)},
			Options:  revision.WalkOptions{Order: revision.OrderTopological},
		})
		if !slices.Equal(gotCommits, wantCommits) {
			rt.Fatalf("commit walk mismatch: got %v, want %v", gotCommits, wantCommits)
		}

		// Also compare path-filtered commit walk (exercising changed-path Bloom filters).
		targetPath := fmt.Sprintf("loc_%d.txt", startIdx-numAltCommits)
		wantPathCommits := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
			Starts:  []object.Commit{pStart.(object.Commit)},
			Options: revision.WalkOptions{PathSelector: exactBloomPathSelector(targetPath)},
		})
		gotPathCommits := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
			Starts:  []object.Commit{aStart.(object.Commit)},
			Options: revision.WalkOptions{PathSelector: exactBloomPathSelector(targetPath)},
		})
		if !slices.Equal(gotPathCommits, wantPathCommits) {
			rt.Fatalf("path walk mismatch on %q: got %v, want %v", targetPath, gotPathCommits, wantPathCommits)
		}

		// Compare exact object reachability sets.
		wantObjs, _ := collectWalkObjectSet(t, ctx, plainStore, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:   []object.Commit{pStart.(object.Commit)},
				Excludes: []object.Commit{pExcl.(object.Commit)},
			},
			Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
		})
		gotObjs, _ := collectWalkObjectSet(t, ctx, accelStore, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:   []object.Commit{aStart.(object.Commit)},
				Excludes: []object.Commit{aExcl.(object.Commit)},
			},
			Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
		})
		if !slices.Equal(gotObjs, wantObjs) {
			rt.Fatalf("exact object walk mismatch:\ngot:  %v\nwant: %v", gotObjs, wantObjs)
		}
	})
}

type externalCGStoreAdapter struct {
	object.Store
	cg *objcommitgraph.Store
}

func (a externalCGStoreAdapter) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return a.cg.Object(ctx, id)
}

func (a externalCGStoreAdapter) UnwrapStore() object.Reader {
	return a.cg
}

func TestExternalRepositoryAssemblyWriteCommitGraph(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-replace-graph-write",
	)
	ctx := context.Background()

	memObjs := newTestMemStore(object.SHA1)
	c1 := persistTestCommit(t, ctx, memObjs, 1000, nil, map[string]string{"a.txt": "1\n"}, "c1\n")
	c2 := persistTestCommit(t, ctx, memObjs, 2000, []object.Commit{c1}, map[string]string{"a.txt": "1\n", "b.txt": "2\n"}, "c2\n")
	cRepl := persistTestCommit(t, ctx, memObjs, 2500, nil, map[string]string{"repl.txt": "r\n"}, "repl\n")
	tagIdent := accelIdent(2100)
	tagC2, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c2,
		Name:    "v1.0",
		Tagger:  opt.Of(tagIdent),
		Message: object.NewStringContent("v1.0\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := memObjs.Persist(ctx, tagC2); err != nil {
		t.Fatal(err)
	}

	cgTree, err := filetree.OpenOS(t.TempDir(), filetree.OSOptions{CreateRoot: true})
	if err != nil {
		t.Fatalf("filetree.OpenOS: %v", err)
	}
	defer func() { _ = cgTree.Close() }()

	cgBrick, err := objcommitgraph.OpenTree(ctx, cgTree, nil, object.SHA1, memObjs, nil, objcommitgraph.DefaultOptions())
	if err != nil {
		t.Fatalf("objcommitgraph.OpenTree: %v", err)
	}
	defer func() { _ = cgBrick.Close() }()

	refs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/tags/v1.0"), Old: reference.ExpectNoRef(), New: reference.SetDirect(tagC2.ID())},
			{Name: reference.MustNewName("HEAD"), Old: reference.ExpectNoRef(), New: reference.SetSymbolic(reference.MustNewName("refs/tags/v1.0"))},
			{Name: reference.MustNewName("refs/replace/" + c2.ID().String()), Old: reference.ExpectNoRef(), New: reference.SetDirect(cRepl.ID())},
		},
	}); err != nil {
		t.Fatalf("refs.Update: %v", err)
	}

	replMap, err := replace.LoadFromRefs(ctx, object.SHA1, refs)
	if err != nil {
		t.Fatal(err)
	}
	repoOpts := repository.DefaultOptions()
	repoOpts.Object.WrapReader = func(base object.Reader) object.Reader {
		rr, rErr := replace.NewReader(base, replMap)
		if rErr != nil {
			t.Fatal(rErr)
		}
		return rr
	}
	extRepo, err := repository.New(externalCGStoreAdapter{Store: memObjs, cg: cgBrick}, refs, repoOpts)
	if err != nil {
		t.Fatalf("repository.New(external): %v", err)
	}

	// Preflight runs before reference enumeration on external repository assemblies too.
	badOpts := objcommitgraph.WriteOptions{
		Selection:    commitgraph.SelectReachable,
		SizeMultiple: -1,
	}
	if _, err := gitdir.WriteRepositoryCommitGraph(ctx, extRepo, badOpts); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("WriteRepositoryCommitGraph(invalid SizeMultiple) = %v, want ErrInvalidOptions", err)
	}

	res, err := gitdir.WriteRepositoryCommitGraph(ctx, extRepo, objcommitgraph.WriteOptions{
		Selection: commitgraph.SelectReachable,
	})
	if err != nil || res.NoOp || res.File == nil {
		t.Fatalf("WriteRepositoryCommitGraph(extRepo) = (%+v, %v)", res, err)
	}
	posC2, ok := res.File.Lookup(c2.ID())
	if !ok {
		t.Fatal("expected c2 in commit-graph written via external repository")
	}
	recC2, err := res.File.CommitDataAt(posC2)
	if err != nil || !slices.Equal(recC2.ParentIDs, []object.ID{c1.ID()}) {
		t.Fatalf("c2 recorded parents = (%v, %v), want [%s]", recC2.ParentIDs, err, c1.ID())
	}
}

func TestDisabledReadCommitGraphMaintenanceCloseAlternatesDamageAndExportPacks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-preflight",
		"REQ-commit-graph-authority",
		"REQ-commit-graph-precedence",
	)
	ctx := context.Background()

	// 1. ReadCommitGraph == false: cancelled context, malformed .git/shallow, and DamageError.
	gitDir := t.TempDir()
	objectsDir := filepath.Join(gitDir, "objects")
	seedStore, err := openTestObjectsWithOptions(t, context.Background(), objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:       gitDir,
		ReadCommitGraph: true,
		CommitGraph:     gitdir.DefaultCommitGraphOptions(),
	})
	if err != nil {
		t.Fatal(err)
	}
	cSeed := persistTestCommit(t, ctx, seedStore, 1000, nil, map[string]string{"seed.txt": "1\n"}, "seed\n")
	if _, err := seedStore.WriteCommitGraph(ctx, objcommitgraph.DefaultWriteOptions()); err != nil {
		t.Fatal(err)
	}
	_ = seedStore.Close()

	disabledErrOpts := gitdir.ObjectOptions{
		SharedDir:       gitDir,
		ReadCommitGraph: false,
		CommitGraph:     gitdir.CommitGraphOptions{Damage: commitgraph.DamageError},
	}
	disabledStore, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, disabledErrOpts)
	if err != nil {
		t.Fatalf("OpenObjects(ReadCommitGraph=false): %v", err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := disabledStore.WriteCommitGraph(cancelledCtx, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("disabledStore.WriteCommitGraph(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := disabledStore.VerifyCommitGraph(cancelledCtx, commitgraph.VerifyOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("disabledStore.VerifyCommitGraph(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := disabledStore.ExpireCommitGraph(cancelledCtx, objcommitgraph.DefaultExpireOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("disabledStore.ExpireCommitGraph(cancelled) = %v, want context.Canceled", err)
	}

	// Write a malformed .git/shallow file: preflight errors, VerifyCommitGraph, and ExpireCommitGraph
	// must NOT fail on malformed .git/shallow, whereas valid WriteCommitGraph truthfully surfaces ErrCorrupt.
	shallowFile := filepath.Join(gitDir, "shallow")
	if err := os.WriteFile(shallowFile, []byte("malformed-shallow-line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := disabledStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
		PackIndexes: []string{"../escape.idx"},
	}); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("disabledStore.WriteCommitGraph(outside root with bad shallow) = %v, want ErrOutsideRoot", err)
	}
	if _, err := disabledStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
		Selection: commitgraph.SelectionMode(99),
	}); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("disabledStore.WriteCommitGraph(bad Selection with bad shallow) = %v, want ErrInvalidOptions", err)
	}
	if rep, err := disabledStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{}); err != nil || !rep.Clean() {
		t.Fatalf("disabledStore.VerifyCommitGraph(with bad shallow) = (%+v, %v), want clean", rep, err)
	}
	if _, err := disabledStore.ExpireCommitGraph(ctx, objcommitgraph.DefaultExpireOptions()); err != nil {
		t.Fatalf("disabledStore.ExpireCommitGraph(with bad shallow) = %v, want nil", err)
	}
	if _, err := disabledStore.WriteCommitGraph(ctx, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("disabledStore.WriteCommitGraph(valid opts with bad shallow) = %v, want ErrCorrupt", err)
	}
	_ = os.Remove(shallowFile)

	// Corrupt info/commit-graph under ReadCommitGraph=false + DamageError:
	// (a) When info/commit-graphs/ is absent, ExpireCommitGraph returns empty summary without ErrCorrupt.
	// (b) When info/commit-graph.lock is held, WriteCommitGraph and ExpireCommitGraph return ErrLockHeld.
	// (c) When unlocked and info/commit-graphs/ exists, VerifyCommitGraph returns findings while
	//     WriteCommitGraph and ExpireCommitGraph honor DamageError!
	cgPath := filepath.Join(objectsDir, "info", "commit-graph")
	cgLockPath := filepath.Join(objectsDir, "info", "commit-graph.lock")
	_ = os.Chmod(cgPath, 0o644)
	if err := os.WriteFile(cgPath, []byte("corrupt-graph"), 0o444); err != nil {
		t.Fatal(err)
	}
	if expEmpty, err := disabledStore.ExpireCommitGraph(ctx, objcommitgraph.DefaultExpireOptions()); err != nil || len(expEmpty.Removed) != 0 {
		t.Fatalf("disabledStore.ExpireCommitGraph(corrupt single, no split dir) = (%+v, %v), want empty/nil", expEmpty, err)
	}
	if err := os.WriteFile(cgLockPath, []byte("locked"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := disabledStore.WriteCommitGraph(ctx, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("disabledStore.WriteCommitGraph(lock held, corrupt graph) = %v, want ErrLockHeld", err)
	}
	if _, err := disabledStore.ExpireCommitGraph(ctx, objcommitgraph.DefaultExpireOptions()); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("disabledStore.ExpireCommitGraph(lock held, corrupt graph) = %v, want ErrLockHeld", err)
	}
	if err := os.Remove(cgLockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(objectsDir, "info", "commit-graphs"), 0o777); err != nil {
		t.Fatal(err)
	}
	if rep, err := disabledStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{}); err != nil || rep.Clean() {
		t.Fatalf("disabledStore.VerifyCommitGraph(corrupt, DamageError) = (%+v, %v), want findings", rep, err)
	}
	if _, err := disabledStore.WriteCommitGraph(ctx, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("disabledStore.WriteCommitGraph(corrupt, DamageError) = %v, want ErrCorrupt", err)
	}
	if _, err := disabledStore.ExpireCommitGraph(ctx, objcommitgraph.DefaultExpireOptions()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("disabledStore.ExpireCommitGraph(corrupt, DamageError) = %v, want ErrCorrupt", err)
	}
	if err := disabledStore.Close(); err != nil {
		t.Fatalf("disabledStore.Close: %v", err)
	}
	// Post-Close() on ReadCommitGraph == false returns ErrStorageFailure!
	if _, err := disabledStore.Object(ctx, cSeed.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed disabledStore.Object = %v, want ErrStorageFailure", err)
	}
	if _, err := disabledStore.WriteCommitGraph(ctx, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed disabledStore.WriteCommitGraph = %v, want ErrStorageFailure", err)
	}
	if _, err := disabledStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed disabledStore.VerifyCommitGraph = %v, want ErrStorageFailure", err)
	}
	if _, err := disabledStore.ExpireCommitGraph(ctx, objcommitgraph.DefaultExpireOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed disabledStore.ExpireCommitGraph = %v, want ErrStorageFailure", err)
	}

	// 2. EditAlternates with corrupt alternate commit-graph under DamageError preserves alternates
	//    and enforces DamageError until repaired, plus Close() lifecycle on ReadCommitGraph == true.
	alt1Dir := filepath.Join(t.TempDir(), "alt1-objects")
	alt1Store, err := openTestObjects(t, context.Background(), alt1Dir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alt1Store.Close() }()
	cAlt1 := persistTestCommit(t, ctx, alt1Store, 1100, nil, map[string]string{"alt1.txt": "1\n"}, "alt1\n")

	alt2Dir := filepath.Join(t.TempDir(), "alt2-objects")
	alt2Store, err := openTestObjects(t, context.Background(), alt2Dir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alt2Store.Close() }()
	alt2CGPath := filepath.Join(alt2Dir, "info", "commit-graph")
	if err := os.WriteFile(alt2CGPath, []byte("corrupt-alt2-commit-graph"), 0o444); err != nil {
		t.Fatal(err)
	}

	borrowDir := filepath.Join(t.TempDir(), "borrow-objects")
	borrowOpts := gitdir.DefaultObjectOptions()
	borrowOpts.CommitGraph.Damage = commitgraph.DamageError
	borrowStore, err := openTestObjectsWithOptions(t, context.Background(), borrowDir, object.SHA1, borrowOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := borrowStore.EditAlternates(ctx, nil, []gitdir.AlternateEdit{
		{Op: gitdir.AlternateAdd, Path: alt1Dir},
	}, time.Second, time.Second); err != nil {
		t.Fatalf("EditAlternates(add alt1): %v", err)
	}
	// Adding alt2 (with corrupt info/commit-graph) fails with ErrCorrupt under DamageError,
	// while retaining [alt1, alt2] for Has() and continuing to enforce DamageError on Object()!
	if _, err := borrowStore.EditAlternates(ctx, []string{alt1Dir}, []gitdir.AlternateEdit{
		{Op: gitdir.AlternateAdd, Path: alt2Dir},
	}, time.Second, time.Second); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("EditAlternates(add corrupt alt2) = %v, want ErrCorrupt", err)
	}
	if gotAlts := borrowStore.Alternates(); len(gotAlts) != 2 {
		t.Fatalf("borrowStore.Alternates() after cgErr = %v, want 2 alternates", gotAlts)
	}
	if hasAlt1, err := borrowStore.Has(ctx, cAlt1.ID()); err != nil || !hasAlt1 {
		t.Fatalf("borrowStore.Has(cAlt1) after cgErr = (%v, %v), want (true, nil)", hasAlt1, err)
	}
	if _, err := borrowStore.Object(ctx, cAlt1.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("borrowStore.Object(cAlt1) bypassed DamageError: %v, want ErrCorrupt", err)
	}
	// Removing the corrupt graph in alt2 allows borrowStore.Object to recover automatically!
	_ = os.Chmod(alt2CGPath, 0o644)
	if err := os.Remove(alt2CGPath); err != nil {
		t.Fatal(err)
	}
	if gotObj, err := borrowStore.Object(ctx, cAlt1.ID()); err != nil || gotObj.ID() != cAlt1.ID() {
		t.Fatalf("borrowStore.Object(cAlt1) after removing corrupt graph = (%v, %v), want cAlt1", gotObj, err)
	}
	if borrowStore.CommitGraphStore() == nil {
		t.Fatal("expected non-nil CommitGraphStore after recovery")
	}

	// Close() on ReadCommitGraph == true preserves non-nil CommitGraphStore returning ErrStorageFailure!
	if err := borrowStore.Close(); err != nil {
		t.Fatalf("borrowStore.Close: %v", err)
	}
	closedCG := borrowStore.CommitGraphStore()
	if closedCG == nil {
		t.Fatal("expected CommitGraphStore() to remain non-nil after Close()")
	}
	if _, err := closedCG.CommitGraph(ctx); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed CommitGraphStore().CommitGraph = %v, want ErrStorageFailure", err)
	}
	if _, err := borrowStore.Object(ctx, cAlt1.ID()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed borrowStore.Object = %v, want ErrStorageFailure", err)
	}
	if _, err := borrowStore.WriteCommitGraph(ctx, objcommitgraph.DefaultWriteOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed borrowStore.WriteCommitGraph = %v, want ErrStorageFailure", err)
	}
	if _, err := borrowStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed borrowStore.VerifyCommitGraph = %v, want ErrStorageFailure", err)
	}
	if _, err := borrowStore.ExpireCommitGraph(ctx, objcommitgraph.DefaultExpireOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed borrowStore.ExpireCommitGraph = %v, want ErrStorageFailure", err)
	}
	borrowBMSrc, ok := object.UnwrapAs[bitmap.Source](borrowStore)
	if !ok {
		t.Fatal("expected bitmap.Source on borrowStore")
	}
	if _, err := borrowBMSrc.BitmapFamily(ctx); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed borrowStore BitmapFamily = %v, want ErrStorageFailure", err)
	}
	borrowBMAccel, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](borrowStore)
	if !ok {
		t.Fatal("expected ObjectReachabilityAccelerator on borrowStore")
	}
	if _, _, err := borrowBMAccel.AccelerateObjectWalk(ctx, revision.ObjectAccelerationRequest{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("closed borrowStore AccelerateObjectWalk = %v, want ErrStorageFailure", err)
	}
	if locks := borrowStore.PackLocksTaken(); locks != 0 {
		t.Fatalf("closed borrowStore PackLocksTaken = %d, want 0", locks)
	}

	// 3. ExportPacks under TrustNativeChecksum reads physical bytes (authoritativeStoreView) even
	//    when a forged commit-graph lists a loose blob's ID as a commit!
	forgedDir := filepath.Join(t.TempDir(), "forged-objects")
	forgedOpts := gitdir.DefaultObjectOptions()
	forgedOpts.CommitGraph.Trust = commitgraph.TrustNativeChecksum
	forgedStore, err := openTestObjectsWithOptions(t, context.Background(), forgedDir, object.SHA1, forgedOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = forgedStore.Close() }()

	cDummy := persistTestCommit(t, ctx, forgedStore, 1200, nil, map[string]string{"d.txt": "d\n"}, "dummy\n")
	bPhysical, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("authoritative-physical-blob-payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := forgedStore.Persist(ctx, bPhysical); err != nil {
		t.Fatal(err)
	}
	// Build a valid-checksum commit-graph file whose OIDL entry claims bPhysical.ID() is a commit!
	forgedGraphBytes := buildForgedIDSingleCommitGraphBytes(t, ctx, object.SHA1, cDummy, bPhysical.ID())
	if err := os.WriteFile(filepath.Join(forgedDir, "info", "commit-graph"), forgedGraphBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := forgedStore.CommitGraphStore().Refresh(ctx); err != nil {
		t.Fatalf("forgedStore Refresh: %v", err)
	}
	// Confirm forgedStore.Object under TrustNativeChecksum projects bPhysical.ID() as KindCommit...
	projObj, err := forgedStore.Object(ctx, bPhysical.ID())
	if err != nil || projObj.Kind() != object.KindCommit {
		t.Fatalf("expected TrustNativeChecksum projection KindCommit, got (%v, %v)", projObj, err)
	}
	// ...while ExportPacks reads authoritativeStoreView and exports the physical blob cleanly!
	exportDir := filepath.Join(t.TempDir(), "exported-packs")
	if err := os.MkdirAll(exportDir, 0o777); err != nil {
		t.Fatal(err)
	}
	expRes, err := forgedStore.ExportPacks(ctx, objpack.ExportOptions{
		DestPrefix:   filepath.Join(exportDir, "pack"),
		IDs:          []object.ID{bPhysical.ID()},
		Format:       object.SHA1,
		WriteOptions: corepack.DefaultWriteOptions(),
	})
	if err != nil || len(expRes.Packs) != 1 {
		t.Fatalf("forgedStore.ExportPacks = (%+v, %v), want 1 exported pack", expRes, err)
	}
	expPackStore, err := objpack.Open(context.Background(), exportDir, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = expPackStore.Close() }()
	expObj, err := expPackStore.Object(ctx, bPhysical.ID())
	if err != nil || expObj.Kind() != object.KindBlob {
		t.Fatalf("exported object = (%v, %v), want KindBlob", expObj, err)
	}
	expBytes, err := object.ReadAll(ctx, expObj)
	if err != nil || string(expBytes) != "authoritative-physical-blob-payload\n" {
		t.Fatalf("exported blob bytes = (%q, %v)", expBytes, err)
	}
}

func buildForgedIDSingleCommitGraphBytes(
	t testing.TB,
	ctx context.Context,
	format object.Format,
	templateCommit object.Commit,
	forgedID object.ID,
) []byte {
	t.Helper()
	tr, err := templateCommit.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mem := newTestMemStore(format)
	if err := mem.Persist(ctx, tr, templateCommit); err != nil {
		t.Fatal(err)
	}
	wOpts := commitgraph.DefaultWriteOptions()
	wOpts.Format = format
	built, err := commitgraph.Build(ctx, mem, nil, wOpts)
	if err != nil {
		t.Fatal(err)
	}
	raw := bytes.Clone(built.Bytes)
	rawSize := format.RawSize()
	rep := commitgraph.InspectBytes(raw)
	var oidfOff, oidlOff uint64
	for _, ch := range rep.Chunks {
		switch ch.ID {
		case commitgraph.ChunkOIDFanout:
			oidfOff = ch.Offset
		case commitgraph.ChunkOIDLookup:
			oidlOff = ch.Offset
		}
	}
	firstByte := int(forgedID.RawBytes()[0])
	for i := range 256 {
		var count uint32
		if i >= firstByte {
			count = 1
		}
		binary.BigEndian.PutUint32(raw[int(oidfOff)+i*4:int(oidfOff)+(i+1)*4], count)
	}
	copy(raw[oidlOff:int(oidlOff)+rawSize], forgedID.RawBytes())
	trailerStart := len(raw) - rawSize
	sum, err := corepack.ComputeRawStreamDigest(format, raw[:trailerStart])
	if err != nil {
		t.Fatal(err)
	}
	copy(raw[trailerStart:], sum.RawBytes())
	return raw
}

func TestObjectStoreInterceptedCapabilitiesReturnsFreshSlice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	opts := gitdir.DefaultObjectOptions()
	opts.CreateDirs = true
	opts.ReadCommitGraph = true
	opts.ReadBitmaps = false
	s, err := gitdir.OpenObjects(ctx, filepath.Join(t.TempDir(), "objects"), object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	caps := s.InterceptedCapabilities()
	if len(caps) != 1 {
		t.Fatalf("len(InterceptedCapabilities) = %d, want 1", len(caps))
	}
	caps[0] = nil
	if _, ok := object.UnwrapAs[revision.GraphAccelerator](s); !ok {
		t.Fatal("mutating returned InterceptedCapabilities slice corrupted store capabilities")
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 50 {
				ext := append(s.InterceptedCapabilities(), id)
				if len(ext) != 2 || ext[1] != id {
					t.Errorf("concurrent append over InterceptedCapabilities = %v", ext)
				}
			}
		}(g)
	}
	wg.Wait()
}
