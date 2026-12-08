package lfs

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

const maxSymrefResolveDepth = 64

// WorkspaceEntryKind classifies an entry returned by [WorkspaceReader.ReadDir].
type WorkspaceEntryKind uint8

const (
	// WorkspaceKindRegular is a regular file.
	WorkspaceKindRegular WorkspaceEntryKind = iota + 1
	// WorkspaceKindDirectory is a directory.
	WorkspaceKindDirectory
	// WorkspaceKindSymlink is a symbolic link.
	WorkspaceKindSymlink
	// WorkspaceKindOther is any other non-regular, non-directory, non-symlink entry.
	WorkspaceKindOther
)

// Valid reports whether k is a defined [WorkspaceEntryKind].
func (k WorkspaceEntryKind) Valid() bool {
	return k >= WorkspaceKindRegular && k <= WorkspaceKindOther
}

// String returns the canonical name of k.
func (k WorkspaceEntryKind) String() string {
	switch k {
	case WorkspaceKindRegular:
		return "regular"
	case WorkspaceKindDirectory:
		return "directory"
	case WorkspaceKindSymlink:
		return "symlink"
	case WorkspaceKindOther:
		return "other"
	default:
		return "unknown"
	}
}

// WorkspaceEntry describes a single entry listed by [WorkspaceReader.ReadDir]
// during [ScanReachablePointers] or [Prune]. For [WorkspaceKindRegular]
// entries, Size is the file's byte length (`0` is skipped as empty and `>=
// lfs.MaxPointerBytes` is skipped).
type WorkspaceEntry struct {
	Name string
	Path string
	Kind WorkspaceEntryKind
	Size uint64
}

// WorkspaceReader is the narrow working-tree read capability used by
// [ScanReachablePointers] and [Prune] to inspect unindexed workspace pointer
// files without requiring a worktree session or write capabilities.
type WorkspaceReader interface {
	Open(ctx context.Context, path string) (io.ReadCloser, error)
	ReadDir(ctx context.Context, path string) ([]WorkspaceEntry, error)
}

// PruneRepositorySource supplies narrow Git read capabilities for one
// repository sharing an LFS store during [ScanReachablePointers] or [Prune]
// without requiring an assembled `repository.Repository` or holding an
// exclusive lock on the Git `object.Store`.
type PruneRepositorySource struct {
	Repo       lfs.RepositoryID
	Objects    object.Reader
	References reference.Scanner
	Reflogs    reflog.Reader
	ReflogRefs []reference.Name
	ExtraRoots []object.ID
	Index      index.Reader
	Workspace  WorkspaceReader
}

// ReachabilityScanOptions configures [ScanReachablePointers] using plain scalar
// fields paired with [DefaultReachabilityScanOptions].
type ReachabilityScanOptions struct {
	Repositories        []PruneRepositorySource
	RecentCommitsWindow time.Duration
	Clock               object.Clock
}

// DefaultReachabilityScanOptions returns [ReachabilityScanOptions] with a 7-day
// recent-commits retention window.
func DefaultReachabilityScanOptions() ReachabilityScanOptions {
	return ReachabilityScanOptions{
		RecentCommitsWindow: 7 * 24 * time.Hour,
	}
}

// PruneOptions configures [Prune] using plain scalar fields paired with
// [DefaultPruneOptions].
type PruneOptions struct {
	Store                   lfs.PrunePayloadStore
	Repositories            []PruneRepositorySource
	RecentCommitsWindow     time.Duration
	GraceWindow             time.Duration
	KeepExpiredPendingRoots bool
	DryRun                  bool
	Clock                   object.Clock
}

// DefaultPruneOptions returns [PruneOptions] with a 7-day recent-commits
// retention window and a 24-hour pending-upload grace window.
func DefaultPruneOptions() PruneOptions {
	return PruneOptions{
		RecentCommitsWindow: 7 * 24 * time.Hour,
		GraceWindow:         24 * time.Hour,
	}
}

// PruneResult summarizes a completed [ScanReachablePointers] or [Prune]
// execution.
type PruneResult struct {
	SnapshotAt             time.Time
	ScannedCommits         int
	ScannedTrees           int
	ScannedBlobs           int
	ReachablePayloads      []lfs.PayloadPair
	RetainedByGraceOrLease []lfs.PayloadPair
	DeletedPayloads        []lfs.PayloadPair
	ReclaimedBytes         int64
}

type capturedRepoSnapshot struct {
	objects           object.Reader
	rootIDs           []object.ID
	recentCutoff      time.Time
	hasRecentCutoff   bool
	indexBlobIDs      []object.ID
	workspacePointers [][]byte
}

func validateScanOptions(op string, opts ReachabilityScanOptions) error {
	if opts.RecentCommitsWindow < 0 {
		return &lfs.InvalidOptionsError{
			Op:     op,
			Option: "RecentCommitsWindow",
			Reason: "RecentCommitsWindow must be non-negative",
		}
	}
	for _, src := range opts.Repositories {
		if src.Objects == nil && (src.References != nil || len(src.ExtraRoots) > 0 || src.Index != nil || src.Reflogs != nil) {
			return &lfs.InvalidOptionsError{
				Op:     op,
				Option: "Repositories.Objects",
				Value:  src.Repo.String(),
				Reason: "Objects reader is required when scanning repository references, reflogs, roots, or index",
			}
		}
	}
	return nil
}

func resolveSymbolicRefTarget(ctx context.Context, rd reference.Reader, selfName, target reference.Name) (object.ID, bool, error) {
	if !selfName.IsZero() && selfName == target {
		return object.ID{}, false, &reference.UnresolvableError{
			Start:   selfName,
			Chain:   []reference.Name{selfName, target},
			IsCycle: true,
		}
	}
	res, err := reference.ResolveWithOptions(ctx, rd, target, reference.ResolveOptions{MaxSymrefDepth: maxSymrefResolveDepth})
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return object.ID{}, false, nil
		}
		return object.ID{}, false, err
	}
	if res.Unborn {
		return object.ID{}, false, nil
	}
	if !selfName.IsZero() && slices.Contains(res.Chain, selfName) {
		return object.ID{}, false, &reference.UnresolvableError{
			Start:   selfName,
			Chain:   append([]reference.Name{selfName}, res.Chain...),
			IsCycle: true,
		}
	}
	return res.ID, true, nil
}

func collectWorkspacePointers(ctx context.Context, ws WorkspaceReader) ([][]byte, error) {
	var out [][]byte
	visited := map[string]struct{}{"": {}}
	queue := []string{""}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		entries, err := ws.ReadDir(ctx, dir)
		if err != nil {
			return nil, err
		}
		for _, ent := range entries {
			relPath := ent.Path
			if relPath == "" {
				if dir == "" {
					relPath = ent.Name
				} else {
					relPath = dir + "/" + ent.Name
				}
			}
			if err := lfs.ValidateLockPath(relPath); err != nil {
				return nil, err
			}
			switch ent.Kind {
			case WorkspaceKindDirectory:
				if _, seen := visited[relPath]; !seen {
					visited[relPath] = struct{}{}
					queue = append(queue, relPath)
				}
			case WorkspaceKindRegular:
				if ent.Size == 0 || ent.Size >= lfs.MaxPointerBytes {
					continue
				}
				rc, oErr := ws.Open(ctx, relPath)
				if oErr != nil {
					return nil, oErr
				}
				raw, rErr := io.ReadAll(io.LimitReader(rc, lfs.MaxPointerBytes+1))
				cErr := rc.Close()
				if rErr != nil {
					return nil, rErr
				}
				if cErr != nil {
					return nil, cErr
				}
				if len(raw) > 0 && len(raw) < lfs.MaxPointerBytes {
					out = append(out, raw)
				}
			}
		}
	}
	return out, nil
}

// ScanReachablePointers captures a point-in-time
// reference/reflog/index/workspace snapshot across all configured repositories
// and walks all reachable commits, trees, and candidate blobs via
// [object.Reader] without mutating LFS storage.
func ScanReachablePointers(ctx context.Context, opts ReachabilityScanOptions) (map[lfs.PayloadPair]struct{}, PruneResult, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in ScanReachablePointers is misuse")
	}
	if err := validateScanOptions("scan", opts); err != nil {
		return nil, PruneResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, PruneResult{}, err
	}
	now := time.Now().UTC()
	if opts.Clock != nil {
		now = opts.Clock.Now().UTC()
	}
	return scanReachablePointersAt(ctx, opts, now)
}

func scanReachablePointersAt(ctx context.Context, opts ReachabilityScanOptions, now time.Time) (map[lfs.PayloadPair]struct{}, PruneResult, error) {
	snaps := make([]capturedRepoSnapshot, 0, len(opts.Repositories))
	for _, src := range opts.Repositories {
		if err := ctx.Err(); err != nil {
			return nil, PruneResult{}, err
		}
		var snap capturedRepoSnapshot
		snap.objects = src.Objects
		if opts.RecentCommitsWindow > 0 {
			snap.recentCutoff = now.Add(-opts.RecentCommitsWindow)
			snap.hasRecentCutoff = true
		}

		seenRoots := make(map[object.ID]struct{})
		addRoot := func(id object.ID) {
			if id.IsSet() && !id.IsNull() {
				if _, dup := seenRoots[id]; !dup {
					seenRoots[id] = struct{}{}
					snap.rootIDs = append(snap.rootIDs, id)
				}
			}
		}

		var scannedRefNames []reference.Name
		if src.References != nil {
			refReader, hasRefReader := reference.UnwrapAs[reference.Reader](src.References)
			if err := src.References.Each(ctx, "", func(r reference.Ref) error {
				if !r.ValidName.IsZero() {
					scannedRefNames = append(scannedRefNames, r.ValidName)
				} else if parsedN, nErr := reference.NewName(r.Name); nErr == nil {
					scannedRefNames = append(scannedRefNames, parsedN)
				}
				if r.Value.IsDirect() {
					addRoot(r.Value.TargetID())
					return nil
				}
				if r.Value.IsSymbolic() && hasRefReader {
					selfName := r.ValidName
					if selfName.IsZero() {
						selfName, _ = reference.NewName(r.Name)
					}
					targetID, ok, rErr := resolveSymbolicRefTarget(ctx, refReader, selfName, r.Value.Target())
					if rErr != nil {
						return rErr
					}
					if ok {
						addRoot(targetID)
					}
				}
				return nil
			}); err != nil {
				return nil, PruneResult{}, err
			}
		}
		for _, id := range src.ExtraRoots {
			addRoot(id)
		}
		if src.Reflogs != nil && snap.hasRecentCutoff {
			reflogNames := slices.Clone(src.ReflogRefs)
			if len(reflogNames) == 0 {
				seenNames := make(map[reference.Name]struct{})
				addName := func(n reference.Name) {
					if !n.IsZero() {
						if _, dup := seenNames[n]; !dup {
							seenNames[n] = struct{}{}
							reflogNames = append(reflogNames, n)
						}
					}
				}
				if lister, ok := reference.UnwrapAs[reflog.Lister](src.Reflogs); ok {
					listed, lErr := lister.HistoryNames(ctx)
					if lErr != nil {
						return nil, PruneResult{}, lErr
					}
					for _, n := range listed {
						addName(n)
					}
				}
				for _, n := range scannedRefNames {
					addName(n)
				}
				if headName, hErr := reference.NewName("HEAD"); hErr == nil {
					addName(headName)
				}
			}
			for _, refName := range reflogNames {
				entries, rErr := src.Reflogs.History(ctx, refName)
				if rErr != nil {
					if errors.Is(rErr, reference.ErrNotExist) {
						continue
					}
					return nil, PruneResult{}, rErr
				}
				for _, ent := range entries {
					entTime := time.Unix(ent.Committer.When.Seconds, 0).UTC()
					if !entTime.Before(snap.recentCutoff) {
						addRoot(ent.OldID)
						addRoot(ent.NewID)
					}
				}
			}
		}
		if src.Index != nil {
			idxSnap, iErr := src.Index.ReadIndex(ctx)
			if iErr != nil {
				return nil, PruneResult{}, iErr
			}
			if idxSnap.Present && idxSnap.Index != nil {
				snap.indexBlobIDs = idxSnap.Index.RootIDs()
			}
		}
		if src.Workspace != nil {
			wsPtrs, wErr := collectWorkspacePointers(ctx, src.Workspace)
			if wErr != nil {
				return nil, PruneResult{}, wErr
			}
			snap.workspacePointers = wsPtrs
		}
		snaps = append(snaps, snap)
	}

	// Phase 2: Complete walk of all captured snapshots.
	retained := make(map[lfs.PayloadPair]struct{})
	res := PruneResult{SnapshotAt: now}

	recordPointer := func(ptr lfs.Pointer) {
		if ptr.IsZeroSize() {
			return
		}
		pair := ptr.Pair()
		if pair.ValidateForStorage("prune") == nil {
			retained[pair] = struct{}{}
		}
	}

	for _, snap := range snaps {
		for _, rawPtr := range snap.workspacePointers {
			if err := ctx.Err(); err != nil {
				return nil, PruneResult{}, err
			}
			if ptr, ok := lfs.RecognizePointer(rawPtr); ok {
				recordPointer(ptr)
			}
		}
		if snap.objects == nil {
			continue
		}

		visitedCommits := make(map[object.ID]struct{})
		visitedTrees := make(map[object.ID]struct{})
		visitedBlobs := make(map[object.ID]struct{})

		inspectBlobID := func(id object.ID) error {
			if _, seen := visitedBlobs[id]; seen {
				return nil
			}
			visitedBlobs[id] = struct{}{}
			obj, err := snap.objects.Object(ctx, id)
			if err != nil {
				return err
			}
			if obj.Kind() != object.KindBlob {
				return nil
			}
			res.ScannedBlobs++
			ptr, isPtr, err := lfs.InspectBlobPointer(ctx, obj)
			if err != nil {
				return err
			}
			if isPtr {
				recordPointer(ptr)
			}
			return nil
		}

		var walkTree func(id object.ID) error
		walkTree = func(id object.ID) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, seen := visitedTrees[id]; seen {
				return nil
			}
			visitedTrees[id] = struct{}{}
			obj, err := snap.objects.Object(ctx, id)
			if err != nil {
				return err
			}
			obj = object.BindReader(obj, snap.objects)
			tr, ok := obj.(object.Tree)
			if !ok {
				return nil
			}
			res.ScannedTrees++
			entries, err := tr.Entries(ctx)
			if err != nil {
				return err
			}
			for _, ent := range entries {
				switch ent.Mode() {
				case object.ModeDir:
					if err := walkTree(ent.TargetID()); err != nil {
						return err
					}
				case object.ModeGitlink:
					continue
				default:
					if err := inspectBlobID(ent.TargetID()); err != nil {
						return err
					}
				}
			}
			return nil
		}

		queue := slices.Clone(snap.rootIDs)
		for len(queue) > 0 {
			if err := ctx.Err(); err != nil {
				return nil, PruneResult{}, err
			}
			curID := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			if !curID.IsSet() || curID.IsNull() {
				continue
			}
			if _, seen := visitedCommits[curID]; seen {
				continue
			}
			obj, err := snap.objects.Object(ctx, curID)
			if err != nil {
				return nil, PruneResult{}, err
			}
			obj = object.BindReader(obj, snap.objects)
			switch o := obj.(type) {
			case object.Commit:
				visitedCommits[curID] = struct{}{}
				res.ScannedCommits++
				tr, err := o.Tree(ctx)
				if err != nil {
					return nil, PruneResult{}, err
				}
				if err := walkTree(tr.ID()); err != nil {
					return nil, PruneResult{}, err
				}
				parents, err := o.Parents(ctx)
				if err != nil {
					return nil, PruneResult{}, err
				}
				for _, p := range parents {
					queue = append(queue, p.ID())
				}
			case object.Tree:
				if err := walkTree(o.ID()); err != nil {
					return nil, PruneResult{}, err
				}
			case object.Tag:
				visitedCommits[curID] = struct{}{}
				target, err := o.Target(ctx)
				if err != nil {
					return nil, PruneResult{}, err
				}
				queue = append(queue, target.ID())
			case object.Blob:
				if err := inspectBlobID(o.ID()); err != nil {
					return nil, PruneResult{}, err
				}
			}
		}

		for _, blobID := range snap.indexBlobIDs {
			if err := inspectBlobID(blobID); err != nil {
				return nil, PruneResult{}, err
			}
		}
	}

	res.ReachablePayloads = sortedPairsMap(retained)
	return retained, res, nil
}

// Prune executes a self-contained reachable-pointer scan across all configured
// repositories sharing `opts.Store` and deletes unreferenced payloads outside
// active pending-upload roots, grace windows, and push-verdict retention leases
// under the store's collection lock.
func Prune(ctx context.Context, opts PruneOptions) (PruneResult, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in Prune is misuse")
	}
	if opts.Store == nil {
		return PruneResult{}, &lfs.InvalidOptionsError{
			Op:     "prune",
			Option: "Store",
			Reason: "PrunePayloadStore is required",
		}
	}
	if opts.GraceWindow < 0 {
		return PruneResult{}, &lfs.InvalidOptionsError{
			Op:     "prune",
			Option: "GraceWindow",
			Reason: "GraceWindow must be non-negative",
		}
	}
	scanOpts := ReachabilityScanOptions{
		Repositories:        opts.Repositories,
		RecentCommitsWindow: opts.RecentCommitsWindow,
		Clock:               opts.Clock,
	}
	if err := validateScanOptions("prune", scanOpts); err != nil {
		return PruneResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return PruneResult{}, err
	}

	now := time.Now().UTC()
	if opts.Clock != nil {
		now = opts.Clock.Now().UTC()
	}

	var graceCutoff time.Time
	if !opts.KeepExpiredPendingRoots {
		graceCutoff = now.Add(-opts.GraceWindow)
	}

	// Phase 0: Under the collection lock BEFORE snapshotting Git references,
	// capture `StoredPayloads`, `PendingRoots`, and `ActiveRetentionLeases` so any
	// payload protected by a pre-scan pending root or lease remains retained for
	// the round even if a concurrent push updates a Git reference and withdraws its
	// pending root during Phase 1!
	var candidatesBeforeScan []lfs.PayloadPair
	protectedBeforeScan := make(map[lfs.PayloadPair]struct{})
	if err := opts.Store.RunUnderCollectionLock(ctx, func(lctx context.Context) error {
		var err error
		candidatesBeforeScan, err = opts.Store.StoredPayloads(lctx)
		if err != nil {
			return err
		}
		leases, err := opts.Store.ActiveRetentionLeases(lctx)
		if err != nil {
			return err
		}
		for _, l := range leases {
			for _, p := range l.Pairs {
				protectedBeforeScan[p] = struct{}{}
			}
		}
		roots, err := opts.Store.PendingRoots(lctx)
		if err != nil {
			return err
		}
		for _, rt := range roots {
			if graceCutoff.IsZero() || !rt.CreatedAt.Before(graceCutoff) {
				protectedBeforeScan[rt.Pair] = struct{}{}
			}
		}
		return nil
	}); err != nil {
		return PruneResult{}, err
	}

	retained, res, err := scanReachablePointersAt(ctx, scanOpts, now)
	if err != nil {
		// incomplete or cancelled walk grants zero authority to delete!
		return PruneResult{}, err
	}

	delOpts := lfs.DeletePayloadOptions{GraceCutoff: graceCutoff}

	// Expire pending roots older than GraceCutoff (when enabled) under the
	// collection lock first, preserving any root relied upon by an active verdict
	// lease.
	if !graceCutoff.IsZero() && !opts.DryRun {
		if _, err := opts.Store.ExpirePendingRoots(ctx, graceCutoff); err != nil {
			return PruneResult{}, err
		}
	}

	for _, pair := range candidatesBeforeScan {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if _, isReachable := retained[pair]; isReachable {
			continue
		}
		if _, wasProtectedPreScan := protectedBeforeScan[pair]; wasProtectedPreScan {
			res.RetainedByGraceOrLease = append(res.RetainedByGraceOrLease, pair)
			continue
		}
		if opts.DryRun {
			protected, pErr := isProtectedInStore(ctx, opts.Store, pair, delOpts)
			if pErr != nil {
				return PruneResult{}, pErr
			}
			if protected {
				res.RetainedByGraceOrLease = append(res.RetainedByGraceOrLease, pair)
			} else {
				res.DeletedPayloads = append(res.DeletedPayloads, pair)
				res.ReclaimedBytes += pair.Size
			}
			continue
		}

		delRes, dErr := opts.Store.DeletePayload(ctx, pair, delOpts)
		if dErr != nil {
			return res, dErr
		}
		switch delRes.Outcome {
		case lfs.DeleteRemoved:
			res.DeletedPayloads = append(res.DeletedPayloads, pair)
			res.ReclaimedBytes += pair.Size
		case lfs.DeleteRetainedProtected:
			res.RetainedByGraceOrLease = append(res.RetainedByGraceOrLease, pair)
		}
	}
	return res, nil
}

func isProtectedInStore(ctx context.Context, store lfs.PrunePayloadStore, pair lfs.PayloadPair, opts lfs.DeletePayloadOptions) (bool, error) {
	leases, err := store.ActiveRetentionLeases(ctx)
	if err != nil {
		return false, err
	}
	for _, l := range leases {
		if slices.Contains(l.Pairs, pair) {
			return true, nil
		}
	}
	roots, err := store.PendingRoots(ctx)
	if err != nil {
		return false, err
	}
	for _, rt := range roots {
		if rt.Pair != pair {
			continue
		}
		if opts.GraceCutoff.IsZero() || !rt.CreatedAt.Before(opts.GraceCutoff) {
			return true, nil
		}
	}
	return false, nil
}

func sortedPairsMap(m map[lfs.PayloadPair]struct{}) []lfs.PayloadPair {
	if len(m) == 0 {
		return nil
	}
	out := make([]lfs.PayloadPair, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b lfs.PayloadPair) int {
		if c := cmp.Compare(a.OID.Hex(), b.OID.Hex()); c != 0 {
			return c
		}
		return cmp.Compare(a.Size, b.Size)
	})
	return out
}
