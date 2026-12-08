package index

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func TestLoadTreeResetPathsAndBuildTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	b1 := store.mustPersistBlob(t, "alpha\n")
	b2 := store.mustPersistBlob(t, "beta\n")
	b3 := store.mustPersistBlob(t, "gamma\n")
	subCommitID := mustID(t, object.SHA1, "5555555555555555555555555555555555555555")

	idx := New(object.SHA1)
	if err := idx.Set(Entry{Path: "README.md", Mode: object.ModeRegular, ID: b1.ID(), Stage: StageMerged}); err != nil {
		t.Fatalf("Set README.md: %v", err)
	}
	if err := idx.Set(Entry{Path: "bin/run.sh", Mode: object.ModeExecutable, ID: b2.ID(), Stage: StageMerged}); err != nil {
		t.Fatalf("Set bin/run.sh: %v", err)
	}
	if err := idx.Set(Entry{Path: "sub/mod", Mode: object.ModeGitlink, ID: subCommitID, Stage: StageMerged}); err != nil {
		t.Fatalf("Set sub/mod: %v", err)
	}
	// Intent-to-add entry must be omitted from BuildTree and invalidate its directory in CacheTree (REQ-index-tree).
	if err := idx.Set(Entry{
		Path:  "ita.txt",
		Mode:  object.ModeRegular,
		ID:    b3.ID(),
		Stage: StageMerged,
		Flags: Flags{IntentToAdd: true},
	}); err != nil {
		t.Fatalf("Set ita.txt: %v", err)
	}

	rootTree, err := idx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	if has, err := store.Has(ctx, rootTree.ID()); err != nil || !has {
		t.Fatalf("expected rootTree to be persisted in store: has=%v err=%v", has, err)
	}
	// ita.txt must not appear in rootTree.
	if _, err := rootTree.Entry(ctx, "ita.txt"); !errors.Is(err, object.ErrMissingField) {
		t.Fatalf("expected ita.txt to be omitted from built tree, got %v", err)
	}
	// CacheTree has invalidated root (because root had ita.txt), while "bin" subtree is valid!
	ct := idx.CacheTree()
	if ct == nil || ct.EntryCount != -1 || len(ct.Subtrees) != 2 {
		t.Fatalf("CacheTree after BuildTree with root ITA = %+v", ct)
	}

	// Removing ita.txt and rebuilding yields a valid root CacheTree with EntryCount == 3.
	if _, err := idx.Remove("ita.txt"); err != nil {
		t.Fatalf("Remove ita.txt: %v", err)
	}
	rootTree2, err := idx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree(2): %v", err)
	}
	if rootTree2.ID() != rootTree.ID() {
		t.Fatalf("expected same tree ID after removing ITA entry")
	}
	if idx.CacheTree().EntryCount != 3 || idx.CacheTree().ID != rootTree2.ID() {
		t.Fatalf("expected valid root CacheTree with EntryCount=3, got %+v", idx.CacheTree())
	}

	// LoadTree populates stage-0 entries without fingerprints and primes CacheTree (REQ-index-tree).
	loaded := New(object.SHA1)
	if err := loaded.LoadTree(ctx, rootTree2); err != nil {
		t.Fatalf("LoadTree: %v", err)
	}
	if !loaded.EqualLogical(idx) {
		t.Fatalf("loaded entries = %+v, want %+v", loaded.Entries(), idx.Entries())
	}
	if loaded.CacheTree() == nil || loaded.CacheTree().ID != rootTree2.ID() {
		t.Fatalf("LoadTree CacheTree = %+v", loaded.CacheTree())
	}

	// ResetPaths preserves fingerprints on unchanged entries and entries outside match,
	// while clearing fingerprints on changed entries (REQ-index-change-reset).
	_, err = loaded.SetStat(Entry{
		Path:  "README.md",
		Mode:  object.ModeRegular,
		ID:    b1.ID(),
		Stage: StageMerged,
		Stat:  Stat{Size: 6, MTimeSec: 777},
	}, false)
	if err != nil {
		t.Fatalf("SetStat README.md: %v", err)
	}
	_, err = loaded.SetStat(Entry{
		Path:  "bin/run.sh",
		Mode:  object.ModeExecutable,
		ID:    b3.ID(), // changed ID vs rootTree2 (b2)
		Stage: StageMerged,
		Stat:  Stat{Size: 6, MTimeSec: 888},
	}, false)
	if err != nil {
		t.Fatalf("SetStat bin/run.sh: %v", err)
	}
	if err := loaded.Set(Entry{
		Path:  "extra/temp.txt",
		Mode:  object.ModeRegular,
		ID:    b3.ID(),
		Stage: StageMerged,
	}); err != nil {
		t.Fatalf("Set extra/temp.txt: %v", err)
	}

	resetRes, err := loaded.ResetPaths(ctx, rootTree2, func(p string) bool {
		return p == "README.md" || p == "bin/run.sh" || p == "extra/temp.txt"
	})
	if err != nil {
		t.Fatalf("ResetPaths: %v", err)
	}
	if !slices.Equal(resetRes.Updated, []string{"bin/run.sh"}) || !slices.Equal(resetRes.Removed, []string{"extra/temp.txt"}) {
		t.Fatalf("ResetPaths result = %+v", resetRes)
	}
	// README.md was unchanged vs rootTree2, so its Stat fingerprint must be preserved!
	readmeEnt, _ := loaded.Entry("README.md")
	if readmeEnt.Stat.MTimeSec != 777 {
		t.Fatalf("expected unchanged README.md Stat to be preserved, got %+v", readmeEnt.Stat)
	}
	// Updated entry under "bin/" switched to b2, so its Stat fingerprint must be cleared!
	runEnt, _ := loaded.Entry("bin/run.sh")
	if runEnt.ID != b2.ID() || !StatIsZero(runEnt.Stat) {
		t.Fatalf("expected reset bin/run.sh to have ID b2 and zero Stat, got %+v", runEnt)
	}

	// ResetPaths must not delete unselected entries on D/F conflict, and must leave idx untouched on error.
	dfReset := New(object.SHA1)
	_ = dfReset.Set(Entry{Path: "bin", Mode: object.ModeRegular, ID: b1.ID(), Stage: StageMerged})
	_ = dfReset.Set(Entry{Path: "stale.txt", Mode: object.ModeRegular, ID: b3.ID(), Stage: StageMerged})
	beforeDFReset := dfReset.Clone()
	if _, err := dfReset.ResetPaths(ctx, rootTree2, func(p string) bool {
		// Select stale.txt and the nested entry under "bin/", but NOT "bin" itself!
		return p == "stale.txt" || p == "bin/run.sh"
	}); !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("expected ResetPaths with unselected D/F conflict to fail with ErrInvalidEntry, got %v", err)
	}
	if !dfReset.EqualValue(beforeDFReset) {
		t.Fatalf("failed ResetPaths mutated index: got %+v, want %+v", dfReset.Entries(), beforeDFReset.Entries())
	}

	// BuildTree on an index with conflicted paths fails with ErrUnmerged (REQ-index-tree-unmerged).
	if err := loaded.Set(Entry{Path: "conflict.txt", Mode: object.ModeRegular, ID: b1.ID(), Stage: StageOurs}); err != nil {
		t.Fatalf("Set conflict.txt: %v", err)
	}
	var unmergedErr *UnmergedError
	if _, err := loaded.BuildTree(ctx, store); !errors.Is(err, ErrUnmerged) || !errors.As(err, &unmergedErr) || unmergedErr.Path != "conflict.txt" {
		t.Fatalf("BuildTree on conflicted index = %v, want *UnmergedError for conflict.txt", err)
	}

	// Pre-cancelled context fails immediately with context.Canceled (REQ-index-cancel).
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := loaded.LoadTree(cctx, rootTree2); !errors.Is(err, context.Canceled) {
		t.Fatalf("LoadTree(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := loaded.ResetPaths(cctx, rootTree2, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResetPaths(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := loaded.BuildTree(cctx, store); !errors.Is(err, context.Canceled) {
		t.Fatalf("BuildTree(cancelled) = %v, want context.Canceled", err)
	}
}

func TestBuildTreeSinglePassCacheReuseAndStaleTreeRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	b1 := store.mustPersistBlob(t, "one\n")
	b2 := store.mustPersistBlob(t, "two\n")
	b3 := store.mustPersistBlob(t, "three\n")

	idx := New(object.SHA1)
	_, err := idx.SetBatch([]Entry{
		{Path: "keep/a.txt", Mode: object.ModeRegular, ID: b1.ID(), Stage: StageMerged},
		{Path: "keep/nested/b.txt", Mode: object.ModeRegular, ID: b2.ID(), Stage: StageMerged},
		{Path: "edit/c.txt", Mode: object.ModeRegular, ID: b1.ID(), Stage: StageMerged},
	}, SetOptions{})
	if err != nil {
		t.Fatalf("SetBatch: %v", err)
	}

	// 1. Unverified SetCacheTree (e.g. stale on-disk TREE pointing to a blob) MUST NOT be trusted by BuildTree (REQ-index-file-derived-read)!
	idx.SetCacheTree(&CacheTree{
		EntryCount: 3,
		ID:         b1.ID(),
		Subtrees: []CacheTreeSubtree{
			{Name: "keep", Tree: &CacheTree{EntryCount: 2, ID: b1.ID()}},
		},
	})
	root1, err := idx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree over stale SetCacheTree: %v", err)
	}
	if root1.ID() == b1.ID() {
		t.Fatal("BuildTree trusted unverified stale SetCacheTree ID!")
	}

	// 2. Verified CacheTree from BuildTree IS reused on subsequent partial edits when held in store,
	// AND falls back cleanly to rebuilding all subtrees when persisting to a fresh empty store!
	if err := idx.Set(Entry{Path: "edit/c.txt", Mode: object.ModeRegular, ID: b3.ID(), Stage: StageMerged}); err != nil {
		t.Fatal(err)
	}
	root2, err := idx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree incremental: %v", err)
	}
	freshStore := newMemObjectStore(object.SHA1)
	rootFresh, err := idx.BuildTree(ctx, freshStore)
	if err != nil {
		t.Fatalf("BuildTree into fresh empty store: %v", err)
	}
	if rootFresh.ID() != root2.ID() {
		t.Fatalf("rootFresh ID %s != root2 ID %s", rootFresh.ID(), root2.ID())
	}
	keepEntry, err := rootFresh.Entry(ctx, "keep")
	if err != nil {
		t.Fatal(err)
	}
	if hasKeep, _ := freshStore.Has(ctx, keepEntry.TargetID()); !hasKeep {
		t.Fatal("expected fresh empty store to receive rebuilt 'keep' subtree when not previously held")
	}

	// 3. Repeated BuildTree on an unchanged index reuses the cached root and returns a readable Tree capability.
	rootAgain, err := idx.BuildTree(ctx, freshStore)
	if err != nil {
		t.Fatalf("repeated BuildTree: %v", err)
	}
	if rootAgain.ID() != rootFresh.ID() {
		t.Fatalf("rootAgain ID %s != rootFresh ID %s", rootAgain.ID(), rootFresh.ID())
	}
	if ents, err := rootAgain.Entries(ctx); err != nil || len(ents) != 2 {
		t.Fatalf("rootAgain.Entries = (%v, %v), want 2 entries", ents, err)
	}
}

type narrowPersisterOnly struct {
	format object.Format
	pers   map[object.ID][]byte
}

func (p *narrowPersisterOnly) Format() object.Format { return p.format }
func (p *narrowPersisterOnly) Persist(ctx context.Context, objs ...object.Object) error {
	for _, o := range objs {
		if object.HasInMemoryPayload(o) {
			b, err := object.ReadAll(ctx, o)
			if err != nil {
				return err
			}
			p.pers[o.ID()] = b
		}
	}
	return nil
}

func TestLoadTreeNonCanonicalRebuildAndSparseDirNarrowPersister(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	b1 := store.mustPersistBlob(t, "one\n")
	b2 := store.mustPersistBlob(t, "two\n")

	// 1. Construct a raw non-canonical wire tree (unsorted: "z.txt" before "a.txt") and persist raw bytes in store.
	var rawBuf []byte
	rawBuf = append(rawBuf, []byte("100644 z.txt\x00")...)
	rawBuf = append(rawBuf, b2.ID().RawBytes()...)
	rawBuf = append(rawBuf, []byte("100644 a.txt\x00")...)
	rawBuf = append(rawBuf, b1.ID().RawBytes()...)
	rawID, err := object.HashObject(ctx, object.SHA1, object.KindTree, int64(len(rawBuf)), bytes.NewReader(rawBuf))
	if err != nil {
		t.Fatal(err)
	}
	rawTreeObj, err := object.NewLazyObject(rawID, object.KindTree, object.NewBytesContent(rawBuf), store)
	if err != nil {
		t.Fatalf("NewLazyObject(non-canonical tree): %v", err)
	}
	store.objs[rawID] = rawTreeObj

	// LoadTree must NOT mark rawTreeObj as verified, so BuildTree builds the canonical tree rather than reusing rawID!
	idx := New(object.SHA1)
	if err := idx.LoadTree(ctx, rawTreeObj.(object.Tree)); err != nil {
		t.Fatalf("LoadTree(non-canonical): %v", err)
	}
	builtCanon, err := idx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree after LoadTree(non-canonical): %v", err)
	}
	if builtCanon.ID() == rawID {
		t.Fatalf("BuildTree reused non-canonical raw tree ID %s instead of canonical tree", rawID)
	}

	// 2. BuildTree with a 040000 sparse directory succeeds over a narrow object.Persister (without object.Reader).
	sparseIdx := New(object.SHA1)
	if _, err := sparseIdx.SetWithOptions(Entry{
		Path:  "sub/",
		Mode:  object.ModeDir,
		ID:    builtCanon.ID(),
		Stage: StageMerged,
		Flags: Flags{SkipWorktree: true},
	}, SetOptions{AllowSparseDir: true}); err != nil {
		t.Fatal(err)
	}
	if err := sparseIdx.Set(Entry{Path: "root.txt", Mode: object.ModeRegular, ID: b1.ID(), Stage: StageMerged}); err != nil {
		t.Fatal(err)
	}
	narrow := &narrowPersisterOnly{format: object.SHA1, pers: make(map[object.ID][]byte)}
	sparseRoot, err := sparseIdx.BuildTree(ctx, narrow)
	if err != nil {
		t.Fatalf("BuildTree(sparse dir over narrow Persister): %v", err)
	}
	if _, ok := narrow.pers[sparseRoot.ID()]; !ok {
		t.Fatal("expected narrow Persister to receive built root tree")
	}
}
