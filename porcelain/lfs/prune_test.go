package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/object"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	lfsmem "github.com/greatliontech/git-go/stores/lfs/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

type pruneMemRefStub struct {
	mu   sync.RWMutex
	refs map[string]reference.Value
}

func newPruneMemRefStub() *pruneMemRefStub {
	return &pruneMemRefStub{refs: make(map[string]reference.Value)}
}

func (r *pruneMemRefStub) Set(name string, val reference.Value) {
	r.mu.Lock()
	r.refs[name] = val
	r.mu.Unlock()
}

func (r *pruneMemRefStub) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	r.mu.RLock()
	v, ok := r.refs[name.String()]
	r.mu.RUnlock()
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func (r *pruneMemRefStub) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.RLock()
	snap := maps.Clone(r.refs)
	r.mu.RUnlock()
	keys := make([]string, 0, len(snap))
	for k := range snap {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		n, err := reference.NewName(k)
		if err != nil {
			continue
		}
		if err := fn(reference.Ref{Name: k, ValidName: n, Value: snap[k]}); err != nil {
			return err
		}
	}
	return nil
}

type hookableRefScanner struct {
	base   *pruneMemRefStub
	onEach func()
}

func (h hookableRefScanner) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := h.base.Each(ctx, prefix, fn); err != nil {
		return err
	}
	if h.onEach != nil {
		h.onEach()
	}
	return nil
}

func (h hookableRefScanner) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return h.base.Lookup(ctx, name)
}

type pruneWorkspaceStub struct {
	files map[string][]byte
}

func (w pruneWorkspaceStub) Open(_ context.Context, path string) (io.ReadCloser, error) {
	raw, ok := w.files[path]
	if !ok {
		return nil, &lfs.OutsideRootError{Op: "workspace-open", Path: path, Reason: "not found"}
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(raw))), nil
}

func (w pruneWorkspaceStub) ReadDir(_ context.Context, dir string) ([]plfs.WorkspaceEntry, error) {
	var entries []plfs.WorkspaceEntry
	seenDirs := make(map[string]bool)
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	for p, raw := range w.files {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rem := p[len(prefix):]
		if idx := strings.IndexByte(rem, '/'); idx >= 0 {
			sub := rem[:idx]
			if !seenDirs[sub] {
				seenDirs[sub] = true
				entries = append(entries, plfs.WorkspaceEntry{
					Name: sub,
					Path: prefix + sub,
					Kind: plfs.WorkspaceKindDirectory,
				})
			}
			continue
		}
		entries = append(entries, plfs.WorkspaceEntry{
			Name: rem,
			Path: p,
			Kind: plfs.WorkspaceKindRegular,
			Size: uint64(len(raw)),
		})
	}
	return entries, nil
}

type pruneReflogStub struct {
	logs map[reference.Name][]reflog.Entry
}

func (r pruneReflogStub) History(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
	entries, ok := r.logs[name]
	if !ok {
		return nil, &reference.NotExistError{Name: name}
	}
	return slices.Clone(entries), nil
}

func (r pruneReflogStub) HistoryNames(_ context.Context) ([]reference.Name, error) {
	out := make([]reference.Name, 0, len(r.logs))
	for n := range r.logs {
		out = append(out, n)
	}
	return out, nil
}

type scriptedWorkspaceReader struct {
	entries map[string][]plfs.WorkspaceEntry
	files   map[string][]byte
}

func (r scriptedWorkspaceReader) Open(_ context.Context, path string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(r.files[path])), nil
}

func (r scriptedWorkspaceReader) ReadDir(_ context.Context, path string) ([]plfs.WorkspaceEntry, error) {
	return r.entries[path], nil
}

func TestPruneReachableScanGraceRootsLeasesAndIncompleteWalkSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-resolved",
		"REQ-lfs-collection",
		"REQ-lfs-view-scope",
		"REQ-lfs-view-isolation",
		"REQ-lfs-round-snapshot",
		"REQ-lfs-live",
		"REQ-lfs-pending-roots",
		"REQ-lfs-retention-fenced",
		"REQ-lfs-delete",
		"REQ-lfs-upload-root",
		"REQ-lfs-expiry",
		"REQ-lfs-observer",
		"REQ-lfs-observer-complete",
		"REQ-lfs-success",
	)

	ctx := context.Background()
	store := lfsmem.New(lfsmem.Options{})
	repo1 := lfs.NewRepositoryID("repo-1")
	repo2 := lfs.NewRepositoryID("repo-2")
	alice := lfs.NewPrincipalID("uid:alice")

	tNow := time.Unix(1700500000, 0).UTC()
	tOld := tNow.Add(-72 * time.Hour)
	tRecent := tNow.Add(-2 * time.Hour)

	putMedia := func(content string, at time.Time, regRoot bool) (lfs.PayloadPair, string, []byte) {
		pRes, err := store.PutPayload(ctx, bytes.NewReader([]byte(content)), lfs.PutPayloadOptions{
			Bounds:              lfs.DefaultIOBounds(),
			Repo:                repo1,
			Uploader:            alice,
			RecordAvailability:  true,
			RegisterPendingRoot: regRoot,
			Now:                 at,
		})
		if err != nil {
			t.Fatal(err)
		}
		ptrBytes, err := lfs.EncodePointer(pRes.Pair.OID, pRes.Pair.Size, nil)
		if err != nil {
			t.Fatal(err)
		}
		return pRes.Pair, pRes.PendingRootID, ptrBytes
	}

	pairReachable, _, ptrReachable := putMedia("reachable-in-main", tOld, false)
	pairSymHEAD, _, ptrSymHEAD := putMedia("reachable-via-symref-head", tOld, false)
	pairReflog, _, ptrReflog := putMedia("reachable-via-discovered-reflog", tOld, false)
	pairIndex, _, ptrIndex := putMedia("staged-in-index", tOld, false)
	pairIntentToAdd, _, ptrIntentToAdd := putMedia("intent-to-add-unreferenced", tOld, false)
	pairWorkspace, _, ptrWorkspace := putMedia("present-in-worktree", tOld, false)
	pairSharedRepo2, _, ptrSharedRepo2 := putMedia("reachable-in-repo2", tOld, false)
	pairGracePending, _, _ := putMedia("recent-pending-upload", tRecent, true)
	pairConcurrentPush, concurrentRootID, ptrConcurrentPush := putMedia("concurrent-push-withdrawn-root", tRecent, true)
	pairLeased, _, _ := putMedia("leased-by-push-verdict", tOld, false)
	pairUnreferencedOld, _, _ := putMedia("old-unreferenced-garbage", tOld, true)

	if _, err := store.AcquireRetentionLease(ctx, repo1, []lfs.PayloadPair{pairLeased}, tNow); err != nil {
		t.Fatal(err)
	}

	objs1, _ := objmem.New(object.SHA1, objmem.Options{})
	bReach, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrReachable))
	bSym, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrSymHEAD))
	bLog, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrReflog))
	bIdx, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrIndex))
	bITA, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrIntentToAdd))
	bConc, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrConcurrentPush))

	sig := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: tOld.Unix()}}
	makeSingleFileCommit := func(name string, b object.Blob) object.Commit {
		e, _ := object.NewEntry(name, object.ModeRegular, b)
		tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e})
		cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: tr, Author: sig, Committer: sig, Message: object.NewStringContent(name + "\n"),
		})
		_ = objs1.Persist(ctx, b, tr, cm)
		return cm
	}
	c1 := makeSingleFileCommit("media.bin", bReach)
	cSym := makeSingleFileCommit("sym.bin", bSym)
	cLog := makeSingleFileCommit("log.bin", bLog)
	cConc := makeSingleFileCommit("conc.bin", bConc)
	_ = objs1.Persist(ctx, bIdx, bITA)

	refs1 := newPruneMemRefStub()
	refs1.Set("refs/heads/main", reference.MustDirect(c1.ID()))
	hiddenTarget := reference.MustNewName("refs/worktree/private-head")
	refs1AllLookup := newPruneMemRefStub()
	refs1AllLookup.Set("refs/heads/main", reference.MustDirect(c1.ID()))
	refs1AllLookup.Set("HEAD", reference.MustSymbolic(hiddenTarget))
	refs1AllLookup.Set(hiddenTarget.String(), reference.MustDirect(cSym.ID()))

	// Reflogs with empty `ReflogRefs` discovered automatically via `reflog.Lister`!
	stashName := reference.MustNewName("refs/stash")
	reflogs1 := pruneReflogStub{
		logs: map[reference.Name][]reflog.Entry{
			stashName: {{
				OldID:     reference.NullID(object.SHA1),
				NewID:     cLog.ID(),
				Committer: object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: tRecent.Unix()}},
			}},
		},
	}

	// Index with normal staged entry (`bIdx`) + IntentToAdd entry (`bITA`, which `Index.RootIDs()` skips)!
	idx := index.New(object.SHA1)
	if err := idx.Set(index.Entry{Path: "staged.bin", Mode: object.ModeRegular, ID: bIdx.ID()}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Set(index.Entry{Path: "ita.bin", Mode: object.ModeRegular, ID: bITA.ID(), Flags: index.Flags{IntentToAdd: true}}); err != nil {
		t.Fatal(err)
	}
	ws1 := pruneWorkspaceStub{
		files: map[string][]byte{
			"sub/wt.ptr": ptrWorkspace,
		},
	}

	// Build repo2 Git graph (`refs/tags/v1` -> annotated tag -> commit -> ptrSharedRepo2)
	objs2, _ := objmem.New(object.SHA1, objmem.Options{})
	bShared, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(ptrSharedRepo2))
	eShared, _ := object.NewEntry("shared.bin", object.ModeRegular, bShared)
	tr2, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eShared})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr2, Author: sig, Committer: sig, Message: object.NewStringContent("c2\n"),
	})
	tag2, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: c2, Name: "v1", Tagger: opt.Of(sig), Message: object.NewStringContent("v1\n"),
	})
	_ = objs2.Persist(ctx, bShared, tr2, c2, tag2)
	refs2 := newPruneMemRefStub()
	refs2.Set("refs/tags/v1", reference.MustDirect(tag2.ID()))

	// 1. `REQ-lfs-observer-complete`: If ANY repository walk fails, ZERO payloads may be deleted!
	brokenOpts := plfs.DefaultPruneOptions()
	brokenOpts.Store = store
	brokenOpts.Clock = object.ClockFunc(func() time.Time { return tNow })
	brokenOpts.Repositories = []plfs.PruneRepositorySource{
		{Repo: repo1, Objects: objs1, References: refs1},
		{Repo: repo2, Objects: failingObjReader{err: errors.New("corrupt repo2 object")}, References: refs2},
	}
	if _, err := plfs.Prune(ctx, brokenOpts); err == nil {
		t.Fatalf("expected Prune to fail on incomplete repository walk")
	}
	if ok, _ := store.HasPayload(ctx, pairUnreferencedOld); !ok {
		t.Fatalf("incomplete walk must NEVER delete any payload (`REQ-lfs-observer-complete`)")
	}

	// 1b. Cyclic symbolic reference MUST abort Prune rather than silently treating the cycle as unborn (`REQ-lfs-observer-complete`)!
	cyclicRefs := newPruneMemRefStub()
	cyclicRefs.Set("refs/heads/cyc-a", reference.MustSymbolic(reference.MustNewName("refs/heads/cyc-b")))
	cyclicRefs.Set("refs/heads/cyc-b", reference.MustSymbolic(reference.MustNewName("refs/heads/cyc-a")))
	cyclicOpts := plfs.DefaultPruneOptions()
	cyclicOpts.Store = store
	cyclicOpts.Clock = object.ClockFunc(func() time.Time { return tNow })
	cyclicOpts.Repositories = []plfs.PruneRepositorySource{{
		Repo:       repo1,
		Objects:    objs1,
		References: cyclicRefs,
	}}
	if _, err := plfs.Prune(ctx, cyclicOpts); !errors.Is(err, reference.ErrUnresolvable) {
		t.Fatalf("cyclic symbolic reference in Prune = %v, want reference.ErrUnresolvable", err)
	}
	if ok, _ := store.HasPayload(ctx, pairUnreferencedOld); !ok {
		t.Fatalf("cyclic symref failure must not delete any payload")
	}

	// 2. Standalone `ScanReachablePointers` with `ReachabilityScanOptions`!
	scanOpts := plfs.DefaultReachabilityScanOptions()
	scanOpts.Clock = object.ClockFunc(func() time.Time { return tNow })
	scanOpts.Repositories = []plfs.PruneRepositorySource{{
		Repo:       repo1,
		Objects:    objs1,
		References: hookableRefScanner{base: refs1AllLookup},
		Reflogs:    reflogs1,
		Index:      index.NewReader(idx),
		Workspace:  ws1,
	}}
	scanMap, _, err := plfs.ScanReachablePointers(ctx, scanOpts)
	if err != nil {
		t.Fatalf("ScanReachablePointers: %v", err)
	}
	for _, wantReach := range []lfs.PayloadPair{pairReachable, pairSymHEAD, pairReflog, pairIndex, pairWorkspace} {
		if _, ok := scanMap[wantReach]; !ok {
			t.Fatalf("ScanReachablePointers missed %+v", wantReach)
		}
	}
	if _, ok := scanMap[pairIntentToAdd]; ok {
		t.Fatalf("IntentToAdd index placeholder must not retain payload")
	}

	// 2b. Duplicate directory entries in WorkspaceReader terminate cleanly without infinite loop,
	// while invalid "." / "" / "../escape" WorkspaceEntry fails fast with lfs.ErrOutsideRoot!
	dupWSOpts := plfs.DefaultReachabilityScanOptions()
	dupWSOpts.Clock = object.ClockFunc(func() time.Time { return tNow })
	dupWSOpts.Repositories = []plfs.PruneRepositorySource{{
		Repo: repo1,
		Workspace: scriptedWorkspaceReader{
			entries: map[string][]plfs.WorkspaceEntry{
				"":    {{Name: "sub", Kind: plfs.WorkspaceKindDirectory}, {Name: "sub", Path: "sub", Kind: plfs.WorkspaceKindDirectory}},
				"sub": {{Name: "wt.ptr", Kind: plfs.WorkspaceKindRegular, Size: uint64(len(ptrWorkspace))}},
			},
			files: map[string][]byte{"sub/wt.ptr": ptrWorkspace},
		},
	}}
	dupMap, _, err := plfs.ScanReachablePointers(ctx, dupWSOpts)
	if err != nil || len(dupMap) != 1 {
		t.Fatalf("duplicate dir WorkspaceReader ScanReachablePointers = (%v, %v)", dupMap, err)
	}
	badWSOpts := dupWSOpts
	badWSOpts.Repositories = []plfs.PruneRepositorySource{{
		Repo: repo1,
		Workspace: scriptedWorkspaceReader{
			entries: map[string][]plfs.WorkspaceEntry{
				"": {{Name: ".", Kind: plfs.WorkspaceKindDirectory}},
			},
		},
	}}
	if _, _, err := plfs.ScanReachablePointers(ctx, badWSOpts); !errors.Is(err, lfs.ErrOutsideRoot) {
		t.Fatalf("dot WorkspaceEntry ScanReachablePointers = %v, want lfs.ErrOutsideRoot", err)
	}

	// 3. Full `Prune` with simulated concurrent push updating `refs/heads/pushed` AND withdrawing `concurrentRootID`
	// right AFTER `refs1` is scanned (`REQ-lfs-round-snapshot` pre-scan pending-root protection)!
	withdrawnOnce := false
	racingRefs1 := hookableRefScanner{
		base: refs1AllLookup,
		onEach: func() {
			if !withdrawnOnce {
				withdrawnOnce = true
				refs1AllLookup.Set("refs/heads/pushed", reference.MustDirect(cConc.ID()))
				_ = store.WithdrawPendingRoot(ctx, concurrentRootID)
			}
		},
	}

	okOpts := plfs.DefaultPruneOptions()
	okOpts.Store = store
	okOpts.Clock = object.ClockFunc(func() time.Time { return tNow })
	okOpts.GraceWindow = 24 * time.Hour
	okOpts.Repositories = []plfs.PruneRepositorySource{
		{
			Repo:       repo1,
			Objects:    objs1,
			References: racingRefs1,
			Reflogs:    reflogs1,
			Index:      index.NewReader(idx),
			Workspace:  ws1,
		},
		{
			Repo:       repo2,
			Objects:    objs2,
			References: refs2,
		},
	}

	pruneRes, err := plfs.Prune(ctx, okOpts)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	for _, kept := range []lfs.PayloadPair{
		pairReachable,
		pairSymHEAD,
		pairReflog,
		pairIndex,
		pairWorkspace,
		pairSharedRepo2,
		pairGracePending,
		pairConcurrentPush,
		pairLeased,
	} {
		if ok, _ := store.HasPayload(ctx, kept); !ok {
			t.Fatalf("expected payload %+v to remain retained", kept)
		}
	}
	for _, deleted := range []lfs.PayloadPair{pairUnreferencedOld, pairIntentToAdd} {
		if ok, _ := store.HasPayload(ctx, deleted); ok {
			t.Fatalf("expected unreferenced payload %+v to be deleted", deleted)
		}
		if !slices.Contains(pruneRes.DeletedPayloads, deleted) {
			t.Fatalf("expected DeletedPayloads to contain %+v, got %+v", deleted, pruneRes.DeletedPayloads)
		}
	}
}

func TestScanReachablePointersOnGitdirWorkspaceExcludesDotGit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := filepath.Join(t.TempDir(), "lfs-scan-repo")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := gitdir.Init(ctx, repoDir, initOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	adminPointer := "version https://git-lfs.github.com/spec/v1\noid sha256:1111111111111111111111111111111111111111111111111111111111111111\nsize 42\n"
	workPointer := "version https://git-lfs.github.com/spec/v1\noid sha256:2222222222222222222222222222222222222222222222222222222222222222\nsize 99\n"
	if err := os.MkdirAll(filepath.Join(repoDir, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "info", "fake-lfs-pointer"), []byte(adminPointer), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.bin"), []byte(workPointer), 0o644); err != nil {
		t.Fatal(err)
	}

	wt, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scanOpts := plfs.DefaultReachabilityScanOptions()
	scanOpts.Repositories = []plfs.PruneRepositorySource{{
		Repo:       lfs.NewRepositoryID("main"),
		Objects:    repo.Objects(),
		References: repo.References(),
		Workspace:  worktreeWorkspaceAdapter{ws: wt.Workspace()},
	}}
	_, scanRes, err := plfs.ScanReachablePointers(ctx, scanOpts)
	if err != nil {
		t.Fatalf("ScanReachablePointers: %v", err)
	}
	if len(scanRes.ReachablePayloads) != 1 ||
		scanRes.ReachablePayloads[0].OID.String() != "2222222222222222222222222222222222222222222222222222222222222222" {
		t.Fatalf("ReachablePayloads = %+v, want only working-tree pointer (never .git/ internals)", scanRes.ReachablePayloads)
	}
}

type worktreeWorkspaceAdapter struct {
	ws worktree.Workspace
}

func (a worktreeWorkspaceAdapter) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return a.ws.Open(ctx, path)
}

func (a worktreeWorkspaceAdapter) ReadDir(ctx context.Context, path string) ([]plfs.WorkspaceEntry, error) {
	entries, err := a.ws.ReadDir(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make([]plfs.WorkspaceEntry, len(entries))
	for i, e := range entries {
		var kind plfs.WorkspaceEntryKind
		switch e.Kind {
		case worktree.KindRegular:
			kind = plfs.WorkspaceKindRegular
		case worktree.KindDirectory:
			kind = plfs.WorkspaceKindDirectory
		case worktree.KindSymlink:
			kind = plfs.WorkspaceKindSymlink
		default:
			kind = plfs.WorkspaceKindOther
		}
		out[i] = plfs.WorkspaceEntry{
			Name: e.Name,
			Path: e.Path,
			Kind: kind,
			Size: e.Size,
		}
	}
	return out, nil
}
