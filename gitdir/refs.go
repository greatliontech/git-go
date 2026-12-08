package gitdir

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	reffiles "github.com/greatliontech/git-go/stores/reference/files"
	refreftable "github.com/greatliontech/git-go/stores/reference/reftable"
)

// RefBackend identifies the physical reference storage backend assembled by
// [OpenReferences].
type RefBackend uint8

const (
	// RefBackendUnset leaves the reference storage backend unset (honoring
	// `<commonDir>/config` on [OpenOptions], or defaulting to [RefBackendFiles]
	// on [InitOptions] and [ReferenceOptions]).
	RefBackendUnset RefBackend = iota
	// RefBackendFiles selects loose reference files, packed-refs, and logs/ ([reffiles]).
	RefBackendFiles
	// RefBackendReftable selects immutable .ref tables and tables.list stacks ([refreftable]).
	RefBackendReftable
)

// Valid reports whether b is a supported reference storage backend
// ([RefBackendFiles] or [RefBackendReftable]).
func (b RefBackend) Valid() bool {
	return b == RefBackendFiles || b == RefBackendReftable
}

// String returns "unset", "files", "reftable", or a formatted numeric fallback.
func (b RefBackend) String() string {
	switch b {
	case RefBackendUnset:
		return "unset"
	case RefBackendFiles:
		return "files"
	case RefBackendReftable:
		return "reftable"
	default:
		return fmt.Sprintf("RefBackend(%d)", uint8(b))
	}
}

// ReferenceOptions configures [OpenReferences] for a repository or
// linked-worktree reference store view.
type ReferenceOptions struct {
	// StorageRoot optionally overrides the shared reference storage root
	// directory (for example, an `extensions.refStorage` `<backend>://<payload>`
	// directory) while keeping commonDir as the repository admin root for
	// HasDeclaredWorktrees and default Files.RepoDir. Defaults to commonDir
	// when empty.
	StorageRoot string
	// WorktreeDir is empty for the repository's own / main-worktree reference store,
	// or the per-worktree Git directory (typically <commonDir>/worktrees/<id>) for
	// a linked worktree view.
	WorktreeDir string
	// WorktreeID optionally identifies the linked worktree when qualifying
	// physical verification findings (e.g. "worktrees/<id>/HEAD"). When empty and
	// WorktreeDir's parent basename is "worktrees", filepath.Base(WorktreeDir) is used.
	WorktreeID string
	// Backend selects RefBackendFiles (default) or RefBackendReftable.
	Backend RefBackend
	// Files configures the underlying files store brick(s) when Backend == RefBackendFiles.
	Files reffiles.Options
	// Reftable configures the underlying reftable stack brick(s) when Backend == RefBackendReftable.
	Reftable refreftable.Options
	// PrivateNames optionally classifies per-worktree private reference names
	// routed to the worktree store view (returning true for private names).
	// Nil defaults to [IsWorktreePrivateName]; pass a non-nil predicate
	// to override per-worktree name partitioning.
	PrivateNames func(reference.Name) bool
}

// DefaultReferenceOptions returns default Git-directory reference store options
// using [RefBackendFiles], [reffiles.DefaultOptions], and
// [refreftable.DefaultOptions].
func DefaultReferenceOptions() ReferenceOptions {
	return ReferenceOptions{
		Backend:  RefBackendFiles,
		Files:    reffiles.DefaultOptions(),
		Reftable: refreftable.DefaultOptions(),
	}
}

type commonDirCoord struct {
	mu          sync.Mutex
	activeShare int
	activeExcl  bool
	waitingExcl int
	wake        chan struct{}

	// wtCoord coordinates worktree registry reads and mutations ahead of index.lock
	// and reference coordination.
	wtCoord registryCoord

	// switchMu guards physical on-disk reference replacement during Phases 2-4 of
	// MigrateRefFormat so concurrent standalone Lookup/Each/History calls observe
	// either the complete old store or the complete new store.
	switchMu sync.RWMutex

	regMu      sync.Mutex
	cores      []weak.Pointer[refStoreCore]
	registries []weak.Pointer[Registry]
}

func (c *commonDirCoord) registerCore(core *refStoreCore) {
	if c == nil || core == nil {
		return
	}
	c.regMu.Lock()
	n := 0
	already := false
	for _, w := range c.cores {
		v := w.Value()
		if v == nil {
			continue
		}
		if v == core {
			already = true
		}
		c.cores[n] = w
		n++
	}
	c.cores = c.cores[:n]
	if !already {
		c.cores = append(c.cores, weak.Make(core))
	}
	c.regMu.Unlock()
}

func (c *commonDirCoord) liveCores() []*refStoreCore {
	if c == nil {
		return nil
	}
	c.regMu.Lock()
	out := make([]*refStoreCore, 0, len(c.cores))
	n := 0
	for _, w := range c.cores {
		v := w.Value()
		if v == nil {
			continue
		}
		c.cores[n] = w
		n++
		out = append(out, v)
	}
	c.cores = c.cores[:n]
	c.regMu.Unlock()
	return out
}

func (c *commonDirCoord) registerRegistry(r *Registry) {
	if c == nil || r == nil {
		return
	}
	c.regMu.Lock()
	n := 0
	already := false
	for _, w := range c.registries {
		v := w.Value()
		if v == nil {
			continue
		}
		if v == r {
			already = true
		}
		c.registries[n] = w
		n++
	}
	c.registries = c.registries[:n]
	if !already {
		c.registries = append(c.registries, weak.Make(r))
	}
	c.regMu.Unlock()
}

func (c *commonDirCoord) liveRegistries() []*Registry {
	if c == nil {
		return nil
	}
	c.regMu.Lock()
	out := make([]*Registry, 0, len(c.registries))
	n := 0
	for _, w := range c.registries {
		v := w.Value()
		if v == nil {
			continue
		}
		c.registries[n] = w
		n++
		out = append(out, v)
	}
	c.registries = c.registries[:n]
	c.regMu.Unlock()
	return out
}

func newCommonDirCoord() *commonDirCoord {
	return &commonDirCoord{
		wake:    make(chan struct{}),
		wtCoord: registryCoord{wake: make(chan struct{})},
	}
}

func (c *commonDirCoord) broadcastLocked() {
	close(c.wake)
	c.wake = make(chan struct{})
}

var (
	commonDirCoordsMu sync.Mutex
	commonDirCoords   = make(map[string]*commonDirCoord)
)

func getCommonDirCoord(commonDir string) *commonDirCoord {
	key := fsio.CanonicalizeBestEffort(filepath.Clean(commonDir))
	commonDirCoordsMu.Lock()
	c, ok := commonDirCoords[key]
	if !ok {
		c = newCommonDirCoord()
		commonDirCoords[key] = c
	}
	commonDirCoordsMu.Unlock()
	return c
}

type (
	migCoordBypassKey struct{}
	activeSharedKey   struct{}
)

func withMigrationCoordBypass(ctx context.Context, c *commonDirCoord) context.Context {
	return context.WithValue(ctx, migCoordBypassKey{}, c)
}

func hasMigrationCoordBypass(ctx context.Context, c *commonDirCoord) bool {
	if ctx == nil || c == nil {
		return false
	}
	got, _ := ctx.Value(migCoordBypassKey{}).(*commonDirCoord)
	return got == c
}

func withActiveSharedCoord(ctx context.Context, c *commonDirCoord) context.Context {
	return context.WithValue(ctx, activeSharedKey{}, c)
}

func hasActiveSharedCoord(ctx context.Context, c *commonDirCoord) bool {
	if ctx == nil || c == nil {
		return false
	}
	got, _ := ctx.Value(activeSharedKey{}).(*commonDirCoord)
	return got == c
}

func (c *commonDirCoord) acquireExclusive(ctx context.Context, waitBound time.Duration, resource, path string) (func(), error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if !c.activeExcl && c.activeShare == 0 {
		c.activeExcl = true
		c.mu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				c.mu.Lock()
				c.activeExcl = false
				c.broadcastLocked()
				c.mu.Unlock()
			})
		}, nil
	}
	if waitBound <= 0 {
		c.mu.Unlock()
		return nil, &reference.LockHeldError{
			Resource: resource,
			Path:     path,
		}
	}
	c.waitingExcl++
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	for {
		w := c.wake
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			c.mu.Lock()
			c.waitingExcl--
			if c.waitingExcl == 0 && !c.activeExcl {
				c.broadcastLocked()
			}
			c.mu.Unlock()
			return nil, ctx.Err()
		case <-timer.C:
			c.mu.Lock()
			c.waitingExcl--
			if c.waitingExcl == 0 && !c.activeExcl {
				c.broadcastLocked()
			}
			c.mu.Unlock()
			return nil, &reference.LockHeldError{
				Resource: resource,
				Path:     path,
			}
		case <-w:
			c.mu.Lock()
			if !c.activeExcl && c.activeShare == 0 {
				c.waitingExcl--
				c.activeExcl = true
				c.mu.Unlock()
				var once sync.Once
				return func() {
					once.Do(func() {
						c.mu.Lock()
						c.activeExcl = false
						c.broadcastLocked()
						c.mu.Unlock()
					})
				}, nil
			}
		}
	}
}

func (c *commonDirCoord) acquireShared(ctx context.Context, waitBound time.Duration, resource, path string) (context.Context, func(), error) {
	if c == nil || hasMigrationCoordBypass(ctx, c) || hasActiveSharedCoord(ctx, c) {
		return ctx, func() {}, nil
	}
	if err := checkContext(ctx); err != nil {
		return ctx, nil, err
	}
	c.mu.Lock()
	if !c.activeExcl && c.waitingExcl == 0 {
		c.activeShare++
		c.mu.Unlock()
		var once sync.Once
		return withActiveSharedCoord(ctx, c), func() {
			once.Do(func() {
				c.mu.Lock()
				c.activeShare--
				if c.activeShare == 0 {
					c.broadcastLocked()
				}
				c.mu.Unlock()
			})
		}, nil
	}
	if waitBound <= 0 {
		c.mu.Unlock()
		return ctx, nil, &reference.LockHeldError{
			Resource: resource,
			Path:     path,
		}
	}
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	for {
		w := c.wake
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx, nil, ctx.Err()
		case <-timer.C:
			return ctx, nil, &reference.LockHeldError{
				Resource: resource,
				Path:     path,
			}
		case <-w:
			c.mu.Lock()
			if !c.activeExcl && c.waitingExcl == 0 {
				c.activeShare++
				c.mu.Unlock()
				var once sync.Once
				return withActiveSharedCoord(ctx, c), func() {
					once.Do(func() {
						c.mu.Lock()
						c.activeShare--
						if c.activeShare == 0 {
							c.broadcastLocked()
						}
						c.mu.Unlock()
					})
				}, nil
			}
		}
	}
}

type refOpenConfig struct {
	commonDir string
	format    object.Format
	opts      ReferenceOptions
}

type refStoreCore struct {
	mu         sync.RWMutex
	backend    RefBackend
	basePart   *partition.Store
	openCfg    refOpenConfig
	coord      *commonDirCoord
	ownsShared bool
	closed     bool
}

// ReferenceStore is a Git-directory [reference.Store] routing per-worktree
// private names and repository-wide shared names across [reffiles] or
// [refreftable] store bricks via [partition.Store], exposing optional backend
// capabilities through [reference.UnwrapAs].
type ReferenceStore struct {
	core                *refStoreCore
	format              object.Format
	commonDir           string
	storageRoot         string
	worktreeDir         string
	worktreeID          string
	requireRegistration bool
	accessBoundary      string
	rawCleared          bool
	migSourceCleared    bool
	hasBoundVal         bool
	boundVal            reference.Validator
}

var (
	_ reference.Store                    = (*ReferenceStore)(nil)
	_ reference.BatchCoordinator         = (*ReferenceStore)(nil)
	_ reference.ValidatorReporter        = (*ReferenceStore)(nil)
	_ reference.ValidatorBindable        = (*ReferenceStore)(nil)
	_ reference.RawViewProvider          = (*ReferenceStore)(nil)
	_ reference.StoreIdentityReporter    = (*ReferenceStore)(nil)
	_ reference.StoreRegionReporter      = (*ReferenceStore)(nil)
	_ partition.Provider                 = (*ReferenceStore)(nil)
	_ io.Closer                          = (*ReferenceStore)(nil)
	_ partition.PhysicalViewProvider     = (*ReferenceStore)(nil)
	_ reference.CapabilityInterceptor    = (*ReferenceStore)(nil)
	_ repository.WorktreeStorageReporter = (*ReferenceStore)(nil)
)

func combineIgnorePaths(a, b func(string, bool) bool) func(string, bool) bool {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return func(relPath string, isDir bool) bool {
		return a(relPath, isDir) || b(relPath, isDir)
	}
}

func combineRetainEmptyDirs(a, b func(string) bool) func(string) bool {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return func(relPath string) bool {
		return a(relPath) || b(relPath)
	}
}

func isGitDirStructuralRefsDir(relPath string) bool {
	return relPath == "refs"
}

// IsMetadataPath reports whether relPath (slash-separated relative to a `.git`
// or worktree admin directory) names a standard `.git` structural metadata
// file or directory neighbor rather than a reference.
func IsMetadataPath(relPath string) bool {
	if relPath == "" {
		return false
	}
	top := relPath
	if slash := strings.IndexByte(relPath, '/'); slash >= 0 {
		top = relPath[:slash]
	}
	if strings.HasPrefix(top, "sharedindex.") {
		return true
	}
	switch top {
	case "objects", "reftable", "worktrees", "logs", "info", "hooks",
		"modules", "branches", "rr-cache", "svn", "rebase-merge",
		"rebase-apply", "sequencer", "lost-found", "remotes",
		"NOTES_MERGE_WORKTREE", "fsmonitor--daemon", "fsmonitor--daemon.ipc",
		"config", "config.worktree", "index", "packed-refs", "shallow",
		"commondir", "gitdir", "description", "locked", "gc.pid", "gc.log",
		"common", "FETCH_HEAD", "MERGE_HEAD", "MERGE_RR", "MERGE_MODE",
		"MERGE_MSG", "SQUASH_MSG", "COMMIT_EDITMSG", "TAG_EDITMSG",
		"NOTES_EDITMSG", "EDIT_DESCRIPTION",
		"BISECT_LOG", "BISECT_START", "BISECT_NAMES", "BISECT_TERMS",
		"BISECT_ANCESTORS_OK", "BISECT_RUN", "BISECT_FIRST_PARENT",
		"BISECT_RESET_WHEN_FOUND":
		return true
	default:
		return false
	}
}

// IsRootRefSyntax reports whether raw is non-empty and consists solely of ASCII
// uppercase letters, '-', and '_'.
func IsRootRefSyntax(raw string) bool {
	return repository.IsRootReferenceSyntax(raw)
}

// IsWorktreePrivatePath reports whether raw routes to the per-worktree
// reference store rather than the shared common store under physical `.git`
// worktree layout rules.
func IsWorktreePrivatePath(raw string) bool {
	return repository.IsWorktreePrivateReference(raw)
}

// IsWorktreePrivateName reports whether n routes to the per-worktree reference
// store rather than the shared common store.
func IsWorktreePrivateName(n reference.Name) bool {
	return IsWorktreePrivatePath(n.String())
}

func isGitDirStructuralMetadata(relPath string, _ bool) bool {
	if IsMetadataPath(relPath) {
		return true
	}
	top := relPath
	if slash := strings.IndexByte(relPath, '/'); slash >= 0 {
		top = relPath[:slash]
	}
	return strings.HasPrefix(top, "ref_migration.")
}

// OpenReferences opens a repository or linked-worktree [ReferenceStore] view
// at commonDir for format without mutating existing files or stacks.
func OpenReferences(ctx context.Context, commonDir string, format object.Format, opts ReferenceOptions) (*ReferenceStore, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in OpenReferences is misuse")
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	privateNames := opts.PrivateNames
	if privateNames == nil {
		privateNames = IsWorktreePrivateName
	}

	if opts.Backend == RefBackendUnset {
		opts.Backend = RefBackendFiles
	}
	if !opts.Backend.Valid() {
		return nil, &reference.StorageFailureError{
			Path: commonDir,
			Op:   "open",
			Err:  fmt.Errorf("unsupported reference backend %v", opts.Backend),
		}
	}

	var trackedSymref, retargetSymref reference.Name
	if opts.Backend == RefBackendFiles {
		trackedSymref = opts.Files.TrackedSymref
		retargetSymref = opts.Files.RetargetSymref
	} else {
		trackedSymref = opts.Reftable.TrackedSymref
		retargetSymref = opts.Reftable.RetargetSymref
	}
	for _, symOpt := range []reference.Name{trackedSymref, retargetSymref} {
		if !symOpt.IsZero() {
			if _, err := reference.NewName(symOpt.String()); err != nil {
				return nil, err
			}
			if opts.Backend == RefBackendFiles && !files.IsSafeRelativeRefPath(symOpt.String()) {
				return nil, &reference.InvalidNameError{
					Name:   symOpt.String(),
					Reason: "unsafe files-layout reference path",
				}
			}
		}
	}
	if opts.Backend == RefBackendReftable {
		if err := refreftable.ValidateOptions(opts.Reftable); err != nil {
			return nil, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if commonDir == "" || strings.IndexByte(commonDir, 0) >= 0 {
		return nil, &reference.StorageFailureError{Path: commonDir, Op: "open", Err: os.ErrInvalid}
	}
	if strings.IndexByte(opts.StorageRoot, 0) >= 0 {
		return nil, &reference.StorageFailureError{Path: opts.StorageRoot, Op: "open", Err: os.ErrInvalid}
	}
	if strings.IndexByte(opts.WorktreeDir, 0) >= 0 {
		return nil, &reference.StorageFailureError{Path: opts.WorktreeDir, Op: "open", Err: os.ErrInvalid}
	}

	cleanCommon := filepath.Clean(commonDir)
	cleanStorageRoot := cleanCommon
	if opts.StorageRoot != "" {
		cleanStorageRoot = filepath.Clean(opts.StorageRoot)
	}
	var cleanWorktree, wtID string
	var qualify func(string) string
	if opts.WorktreeDir != "" {
		cleanWorktree = filepath.Clean(opts.WorktreeDir)
		wtID = opts.WorktreeID
		if wtID == "" && filepath.Base(filepath.Dir(cleanWorktree)) == "worktrees" {
			wtID = filepath.Base(cleanWorktree)
		}
		qualID := cmp.Or(wtID, filepath.Base(cleanWorktree))
		qualify = func(raw string) string { return "worktrees/" + qualID + "/" + raw }
	}

	savedOpts := opts
	savedOpts.StorageRoot = cleanStorageRoot
	savedOpts.WorktreeDir = cleanWorktree
	savedOpts.WorktreeID = wtID
	savedOpts.PrivateNames = privateNames
	savedOpts.Files.Validator = reference.NormalizeValidator(savedOpts.Files.Validator)
	savedOpts.Reftable.Validator = reference.NormalizeValidator(savedOpts.Reftable.Validator)
	savedCfg := refOpenConfig{
		commonDir: cleanCommon,
		format:    format,
		opts:      savedOpts,
	}

	core := &refStoreCore{
		backend:    opts.Backend,
		openCfg:    savedCfg,
		coord:      getCommonDirCoord(cleanCommon),
		ownsShared: true,
	}
	s := &ReferenceStore{
		core:           core,
		format:         format,
		commonDir:      cleanCommon,
		storageRoot:    cleanStorageRoot,
		worktreeDir:    cleanWorktree,
		worktreeID:     wtID,
		accessBoundary: opts.Files.AccessBoundary,
	}

	part, err := openPartitionFromNormalizedConfig(ctx, savedCfg, qualify)
	if err != nil {
		return nil, err
	}
	core.basePart = part
	core.coord.registerCore(core)
	return s, nil
}

func openPartitionFromNormalizedConfig(
	ctx context.Context,
	cfg refOpenConfig,
	qualify func(string) string,
) (*partition.Store, error) {
	opts := cfg.opts
	if qualify == nil && opts.WorktreeDir != "" {
		qualID := cmp.Or(opts.WorktreeID, filepath.Base(opts.WorktreeDir))
		qualify = func(raw string) string { return "worktrees/" + qualID + "/" + raw }
	}
	switch opts.Backend {
	case RefBackendFiles:
		fOpts := opts.Files
		fOpts.Validator = reference.NormalizeValidator(fOpts.Validator)
		fOpts.IgnorePath = combineIgnorePaths(fOpts.IgnorePath, isGitDirStructuralMetadata)
		fOpts.RetainEmptyDir = combineRetainEmptyDirs(fOpts.RetainEmptyDir, isGitDirStructuralRefsDir)
		if fOpts.RepoDir == "" {
			fOpts.RepoDir = cfg.commonDir
		}
		var privBoundary string
		if opts.WorktreeDir != "" && fOpts.AccessBoundary == "" && fsio.IsPathWithinRoot(opts.WorktreeDir, opts.StorageRoot) {
			privBoundary = opts.StorageRoot
		}
		return reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			PrivateDir:            opts.WorktreeDir,
			SharedDir:             opts.StorageRoot,
			Format:                cfg.format,
			Files:                 fOpts,
			PrivateAccessBoundary: privBoundary,
			PrivateNames:          opts.PrivateNames,
			QualifyPrivate:        qualify,
			SharedUnexamined:      "<common>",
		})

	case RefBackendReftable:
		rOpts := opts.Reftable
		rOpts.Validator = reference.NormalizeValidator(rOpts.Validator)
		var privStackDir, privStackLabel string
		if opts.WorktreeDir != "" {
			privStackDir = filepath.Join(opts.WorktreeDir, "reftable")
			privStackLabel = "worktrees/" + cmp.Or(opts.WorktreeID, filepath.Base(opts.WorktreeDir)) + "/reftable"
		}
		return refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
			PrivateStackDir:   privStackDir,
			SharedStackDir:    filepath.Join(opts.StorageRoot, "reftable"),
			Format:            cfg.format,
			Reftable:          rOpts,
			PrivateNames:      opts.PrivateNames,
			QualifyPrivate:    qualify,
			PrivateStackLabel: privStackLabel,
			SharedUnexamined:  "reftable/<merged-refs>",
		})
	}
	return nil, os.ErrInvalid
}

func clearValidatorAndExcludeKeepMemberFilter(p *partition.Store) *partition.Store {
	if p == nil {
		return nil
	}
	priv, shared := p.Partitions()
	cleanBrick := func(st reference.Store) reference.Store {
		if st == nil {
			return nil
		}
		if fs, ok := reference.UnwrapAs[*reffiles.Store](st); ok && fs != nil {
			return fs.BindValidator(nil).WithExcludeNames(nil)
		}
		return reference.RawView(st)
	}
	return partition.New(cleanBrick(shared), partition.Options{
		Private:       cleanBrick(priv),
		PrivateNames:  p.PrivateNames(),
		StoreIdentity: p.StoreIdentity(),
		Regions:       p.StoreRegions(),
	})
}

func (s *ReferenceStore) currentPart() *partition.Store {
	if s == nil || s.core == nil {
		return nil
	}
	s.core.mu.RLock()
	p := s.core.basePart
	s.core.mu.RUnlock()
	if p == nil {
		return nil
	}
	if s.rawCleared {
		p = p.RawStore().(*partition.Store)
	} else if s.migSourceCleared {
		p = clearValidatorAndExcludeKeepMemberFilter(p)
	}
	if s.hasBoundVal {
		p = p.BindValidator(s.boundVal)
	}
	return p
}

func (c *refStoreCore) openConfigSnapshot() refOpenConfig {
	if c == nil {
		return refOpenConfig{}
	}
	c.mu.RLock()
	cfg := c.openCfg
	c.mu.RUnlock()
	return cfg
}

func closeOwnedPartition(part *partition.Store, ownsShared bool) error {
	if part == nil {
		return nil
	}
	priv, shared := part.Partitions()
	var errs []error
	if c, ok := reference.UnwrapAs[io.Closer](priv); ok && c != nil {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if ownsShared {
		if c, ok := reference.UnwrapAs[io.Closer](shared); ok && c != nil {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (c *refStoreCore) isClosed() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	return closed
}

func (c *refStoreCore) evictReftableCaches() {
	if c == nil {
		return
	}
	c.mu.RLock()
	part := c.basePart
	c.mu.RUnlock()
	if part == nil {
		return
	}
	priv, shared := part.Partitions()
	if rt, ok := reference.UnwrapAs[*refreftable.Store](priv); ok && rt != nil {
		rt.InvalidateCache()
	}
	if rt, ok := reference.UnwrapAs[*refreftable.Store](shared); ok && rt != nil {
		rt.InvalidateCache()
	}
}

func (c *refStoreCore) evictPrivateReftableCache() {
	if c == nil {
		return
	}
	c.mu.RLock()
	part := c.basePart
	c.mu.RUnlock()
	if part == nil {
		return
	}
	priv, _ := part.Partitions()
	if rt, ok := reference.UnwrapAs[*refreftable.Store](priv); ok && rt != nil {
		rt.InvalidateCache()
	}
}

func (c *refStoreCore) evictAllCaches() {
	if c == nil {
		return
	}
	c.mu.RLock()
	part := c.basePart
	c.mu.RUnlock()
	if part == nil {
		return
	}
	priv, shared := part.Partitions()
	for _, st := range []reference.Store{priv, shared} {
		if st == nil {
			continue
		}
		if rt, ok := reference.UnwrapAs[*refreftable.Store](st); ok && rt != nil {
			rt.InvalidateCache()
		}
		if fs, ok := reference.UnwrapAs[*reffiles.Store](st); ok && fs != nil {
			fs.InvalidateCache()
		}
	}
}

// InvalidateCache clears cached open reftable handles and packed-refs snapshots
// on s's private and shared reference partitions so subsequent reads reload
// from disk.
func (s *ReferenceStore) InvalidateCache() {
	if s == nil || s.core == nil {
		return
	}
	s.core.evictAllCaches()
}

func (c *refStoreCore) swapMigratedBackend(newBackend RefBackend, newCfg refOpenConfig, newPart *partition.Store) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = closeOwnedPartition(newPart, true)
		return
	}
	oldPart := c.basePart
	oldOwnsShared := c.ownsShared
	c.backend = newBackend
	c.basePart = newPart
	newCfg.opts.Backend = newBackend
	c.openCfg = newCfg
	c.ownsShared = true
	c.mu.Unlock()
	if oldPart != nil && oldPart != newPart {
		_ = closeOwnedPartition(oldPart, oldOwnsShared)
	}
}

func (s *ReferenceStore) checkClosed(op string) error {
	if s == nil || s.core == nil || !s.core.isClosed() {
		return nil
	}
	path := s.storageRoot
	if s.worktreeDir != "" {
		path = s.worktreeDir
	}
	return &reference.StorageFailureError{
		Path: path,
		Op:   op,
		Err:  fs.ErrClosed,
	}
}

func (s *ReferenceStore) openConfigSnapshot() refOpenConfig {
	if s == nil || s.core == nil {
		return refOpenConfig{}
	}
	return s.core.openConfigSnapshot()
}

func (s *ReferenceStore) defaultLockWait() time.Duration {
	if s == nil || s.core == nil {
		return 0
	}
	s.core.mu.RLock()
	backend := s.core.backend
	fWait := s.core.openCfg.opts.Files.CoordinationLockTimeout
	rWait := s.core.openCfg.opts.Reftable.CoordinationLockTimeout
	s.core.mu.RUnlock()
	if backend == RefBackendReftable {
		return rWait
	}
	return fWait
}

func (s *ReferenceStore) holdSwitchRead(ctx context.Context) func() {
	if s == nil || s.core == nil || s.core.coord == nil || hasMigrationCoordBypass(ctx, s.core.coord) {
		return func() {}
	}
	s.core.coord.switchMu.RLock()
	return s.core.coord.switchMu.RUnlock
}

func (s *ReferenceStore) validateFilesLockTimeout(override opt.Val[time.Duration]) error {
	if d, ok := override.Get(); ok && d < 0 {
		return &reference.StorageFailureError{
			Path: s.storageRoot,
			Op:   "validate-lock-timeout",
			Err:  errors.New("negative lock timeout"),
		}
	}
	return nil
}

func (s *ReferenceStore) acquireMutationCoord(ctx context.Context, override opt.Val[time.Duration]) (context.Context, func(), error) {
	if s == nil || s.core == nil || s.core.coord == nil {
		return ctx, func() {}, nil
	}
	bound := s.defaultLockWait()
	if d, ok := override.Get(); ok {
		if d < 0 {
			if s.Backend() == RefBackendReftable {
				_, err := reftable.ValidateStackLockTimeout(d)
				return ctx, nil, err
			}
			return ctx, nil, s.validateFilesLockTimeout(override)
		}
		bound = d
	}
	coordCtx, release, err := s.core.coord.acquireShared(ctx, bound, "reference-coordination", s.commonDir)
	if err != nil {
		return coordCtx, nil, err
	}
	if s.worktreeDir != "" {
		if wtInfo, stErr := os.Stat(s.worktreeDir); stErr != nil || !wtInfo.IsDir() {
			release()
			cause := stErr
			if cause == nil {
				cause = os.ErrNotExist
			}
			return coordCtx, nil, &reference.StorageFailureError{
				Path: s.worktreeDir,
				Op:   "check-worktree-dir",
				Err:  cause,
			}
		}
		if s.requireRegistration && s.worktreeID != "" {
			regPath := filepath.Join(s.commonDir, "worktrees", s.worktreeID)
			regInfo, stErr := os.Stat(regPath)
			if stErr != nil || !regInfo.IsDir() {
				release()
				cause := stErr
				if cause == nil {
					cause = os.ErrNotExist
				}
				return coordCtx, nil, &reference.StorageFailureError{
					Path: regPath,
					Op:   "check-worktree-registration",
					Err:  cause,
				}
			}
			if removing, rmErr := hasMarkerFile(regPath, "removing"); rmErr != nil || removing {
				release()
				cause := rmErr
				if cause == nil {
					cause = os.ErrNotExist
				}
				return coordCtx, nil, &reference.StorageFailureError{
					Path: regPath,
					Op:   "check-worktree-removing",
					Err:  cause,
				}
			}
		}
	}
	return coordCtx, release, nil
}

// AcquireBatchCoordination acquires shared mutation coordination across s's
// common Git directory so repository-level batch preparation and history
// operations exclude concurrent [MigrateRefFormat] runs, implementing
// [reference.BatchCoordinator].
func (s *ReferenceStore) AcquireBatchCoordination(ctx context.Context, lockTimeout opt.Val[time.Duration]) (context.Context, func(), error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in AcquireBatchCoordination is misuse")
	}
	return s.acquireMutationCoord(ctx, lockTimeout)
}

// OpenWorktree opens a linked-worktree [ReferenceStore] view sharing s's common
// reference brick (including in-process coordination and packed-refs caching)
// while routing private names to worktreeDir.
func (s *ReferenceStore) OpenWorktree(ctx context.Context, worktreeDir, worktreeID string) (*ReferenceStore, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in OpenWorktree is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed("open-worktree"); err != nil {
		return nil, err
	}
	part := s.currentPart()
	if s == nil || part == nil || worktreeDir == "" || strings.IndexByte(worktreeDir, 0) >= 0 {
		return nil, &reference.StorageFailureError{Path: worktreeDir, Op: "open-worktree", Err: os.ErrInvalid}
	}
	cleanWorktree := filepath.Clean(worktreeDir)
	wtID := worktreeID
	if wtID == "" && filepath.Base(filepath.Dir(cleanWorktree)) == "worktrees" {
		wtID = filepath.Base(cleanWorktree)
	}
	qualID := cmp.Or(wtID, filepath.Base(cleanWorktree))
	qualify := func(raw string) string { return "worktrees/" + qualID + "/" + raw }

	backend := s.Backend()
	wtCfg := s.openConfigSnapshot()
	wtCfg.opts.WorktreeDir = cleanWorktree
	wtCfg.opts.WorktreeID = wtID

	wtCore := &refStoreCore{
		backend: backend,
		openCfg: wtCfg,
		coord:   s.core.coord,
	}
	wt := &ReferenceStore{
		core:           wtCore,
		format:         s.format,
		commonDir:      s.commonDir,
		storageRoot:    s.storageRoot,
		worktreeDir:    cleanWorktree,
		worktreeID:     wtID,
		accessBoundary: s.accessBoundary,
	}

	switch backend {
	case RefBackendFiles:
		var privBoundary string
		if s.accessBoundary == "" && fsio.IsPathWithinRoot(cleanWorktree, s.storageRoot) {
			privBoundary = s.storageRoot
		}
		fp, err := reffiles.OpenPeer(ctx, part, reffiles.PeerOptions{
			PrivateDir:       cleanWorktree,
			AccessBoundary:   privBoundary,
			QualifyPrivate:   qualify,
			SharedUnexamined: "<common>",
		})
		if err != nil {
			return nil, err
		}
		wtCore.basePart = fp
		wtCore.coord.registerCore(wtCore)
		return wt, nil

	case RefBackendReftable:
		rp, err := refreftable.OpenPeer(ctx, part, refreftable.PeerOptions{
			PrivateStackDir:   filepath.Join(cleanWorktree, "reftable"),
			QualifyPrivate:    qualify,
			PrivateStackLabel: "worktrees/" + qualID + "/reftable",
			SharedUnexamined:  "reftable/<merged-refs>",
		})
		if err != nil {
			return nil, err
		}
		wtCore.basePart = rp
		wtCore.coord.registerCore(wtCore)
		return wt, nil
	}
	return nil, os.ErrInvalid
}

func (s *ReferenceStore) mainView() *ReferenceStore {
	part := s.currentPart()
	if s == nil || part == nil {
		return nil
	}
	if s.worktreeDir == "" {
		return s
	}
	backend := s.Backend()
	_, sharedPart := part.Partitions()
	mainCfg := s.openConfigSnapshot()
	mainCfg.opts.WorktreeDir = ""
	mainCfg.opts.WorktreeID = ""

	switch backend {
	case RefBackendFiles:
		baseShared, ok := reference.UnwrapAs[*reffiles.Store](sharedPart)
		if !ok {
			return s
		}
		unfiltered := baseShared.BindValidator(s.Validator()).WithPartitionFilter(nil)
		mp := partition.New(unfiltered, partition.Options{
			PrivateNames:     part.PrivateNames(),
			Validator:        s.Validator(),
			SharedUnexamined: "<common>",
		})
		mc := &refStoreCore{
			backend:  backend,
			basePart: mp,
			openCfg:  mainCfg,
			coord:    s.core.coord,
		}
		if mc.coord != nil {
			mc.coord.registerCore(mc)
		}
		return &ReferenceStore{
			core:           mc,
			format:         s.format,
			commonDir:      s.commonDir,
			storageRoot:    s.storageRoot,
			accessBoundary: s.accessBoundary,
		}
	case RefBackendReftable:
		baseShared, ok := reference.UnwrapAs[*refreftable.Store](sharedPart)
		if !ok {
			return s
		}
		unfiltered := baseShared.BindValidator(s.Validator()).WithPartitionFilter(nil)
		mp := partition.New(unfiltered, partition.Options{
			PrivateNames:     part.PrivateNames(),
			Validator:        s.Validator(),
			SharedUnexamined: "reftable/<merged-refs>",
		})
		mc := &refStoreCore{
			backend:  backend,
			basePart: mp,
			openCfg:  mainCfg,
			coord:    s.core.coord,
		}
		if mc.coord != nil {
			mc.coord.registerCore(mc)
		}
		return &ReferenceStore{
			core:           mc,
			format:         s.format,
			commonDir:      s.commonDir,
			storageRoot:    s.storageRoot,
			accessBoundary: s.accessBoundary,
		}
	default:
		return s
	}
}

// Backend returns the physical reference storage backend of s.
func (s *ReferenceStore) Backend() RefBackend {
	if s == nil || s.core == nil {
		return RefBackendFiles
	}
	s.core.mu.RLock()
	b := s.core.backend
	s.core.mu.RUnlock()
	return b
}

// Format returns the repository hash format of s.
func (s *ReferenceStore) Format() object.Format {
	if s == nil {
		return object.FormatUnset
	}
	if s.format.Valid() {
		return s.format
	}
	part := s.currentPart()
	if part == nil {
		return object.FormatUnset
	}
	return part.Format()
}

// CommonDir returns the clean path of the common Git directory.
func (s *ReferenceStore) CommonDir() string {
	if s == nil {
		return ""
	}
	return s.commonDir
}

// StorageRoot returns the clean path of the shared reference storage root
// directory (equal to [ReferenceStore.CommonDir] when
// [ReferenceOptions.StorageRoot] was empty).
func (s *ReferenceStore) StorageRoot() string {
	if s == nil {
		return ""
	}
	return s.storageRoot
}

// WorktreeDir returns the clean path of the linked worktree Git directory, or
// empty string for the repository's main reference store.
func (s *ReferenceStore) WorktreeDir() string {
	if s == nil {
		return ""
	}
	return s.worktreeDir
}

// WorktreeID returns the linked worktree identifier used for verification
// qualification, or empty string for the main reference store.
func (s *ReferenceStore) WorktreeID() string {
	if s == nil {
		return ""
	}
	return s.worktreeID
}

// IsLinkedWorktree reports whether s is a linked worktree view.
func (s *ReferenceStore) IsLinkedWorktree() bool { return s != nil && s.worktreeDir != "" }

// HasDeclaredWorktrees reports whether `<commonDir>/worktrees/` contains any
// non-dotfile worktree directory entry, implementing
// [repository.WorktreeStorageReporter].
func (s *ReferenceStore) HasDeclaredWorktrees() (bool, error) {
	if s == nil || s.commonDir == "" {
		return false, nil
	}
	worktreesDir := filepath.Join(s.commonDir, "worktrees")
	entries, err := fsio.ReadDir(worktreesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, &reference.StorageFailureError{
			Path: worktreesDir,
			Op:   "readdir",
			Err:  err,
		}
	}
	for _, e := range entries {
		name := e.Name()
		if name == "" || strings.HasPrefix(name, ".") {
			continue
		}
		if e.IsDir() {
			return true, nil
		}
	}
	return false, nil
}

// Partitions returns the private (nil when unpartitioned or main view) and
// shared [reference.Store] bricks underlying s, implementing [partition.Provider].
func (s *ReferenceStore) Partitions() (private, shared reference.Store) {
	part := s.currentPart()
	if part == nil {
		return nil, nil
	}
	return part.Partitions()
}

// FilesStores returns the underlying private (nil when unpartitioned or main view)
// and shared [reffiles.Store] bricks when Backend == [RefBackendFiles].
func (s *ReferenceStore) FilesStores() (private, shared *reffiles.Store) {
	if s.Backend() != RefBackendFiles {
		return nil, nil
	}
	p, sh := s.Partitions()
	privFiles, _ := reference.UnwrapAs[*reffiles.Store](p)
	sharedFiles, _ := reference.UnwrapAs[*reffiles.Store](sh)
	return privFiles, sharedFiles
}

// ReftableStores returns the underlying private (nil when unpartitioned or main view)
// and shared [refreftable.Store] bricks when Backend == [RefBackendReftable].
func (s *ReferenceStore) ReftableStores() (private, shared *refreftable.Store) {
	if s.Backend() != RefBackendReftable {
		return nil, nil
	}
	p, sh := s.Partitions()
	privRT, _ := reference.UnwrapAs[*refreftable.Store](p)
	sharedRT, _ := reference.UnwrapAs[*refreftable.Store](sh)
	return privRT, sharedRT
}

// Close releases any owned backend store resources (such as cached open
// reftable handles) held by s and marks s closed so subsequent read, mutation,
// and maintenance operations fail with [reference.ErrStorageFailure] wrapping
// [io/fs.ErrClosed]. Shallow views created via [ReferenceStore.BindValidator],
// [ReferenceStore.WithValidator], and [ReferenceStore.RawStore] share the same
// underlying close lifecycle. Worktree peer views opened via
// [ReferenceStore.OpenWorktree] close only their own private store without
// closing the borrowed shared store. Close is idempotent and safe to call on
// a nil receiver.
func (s *ReferenceStore) Close() error {
	if s == nil || s.core == nil {
		return nil
	}
	s.core.mu.Lock()
	if s.core.closed {
		s.core.mu.Unlock()
		return nil
	}
	s.core.closed = true
	part := s.core.basePart
	ownsShared := s.core.ownsShared
	s.core.mu.Unlock()
	return closeOwnedPartition(part, ownsShared)
}

// Validator returns the active [reference.Validator] bound to s, if any.
func (s *ReferenceStore) Validator() reference.Validator {
	if s == nil || s.core == nil || s.rawCleared || s.migSourceCleared {
		return nil
	}
	if s.hasBoundVal {
		return reference.NormalizeValidator(s.boundVal)
	}
	snap := s.core.openConfigSnapshot()
	if snap.opts.Backend == RefBackendReftable {
		return snap.opts.Reftable.Validator
	}
	return snap.opts.Files.Validator
}

// WithValidator returns a shallow view over s sharing the same underlying bricks
// and coordination while using v for admission, implementing [reference.ValidatorBindable].
func (s *ReferenceStore) WithValidator(v reference.Validator) reference.Store {
	return s.BindValidator(v)
}

// BindValidator returns a typed shallow view over s sharing the same underlying
// bricks and coordination while using v for admission.
func (s *ReferenceStore) BindValidator(v reference.Validator) *ReferenceStore {
	cp := *s
	cp.hasBoundVal = true
	cp.boundVal = reference.NormalizeValidator(v)
	return &cp
}

// RawStore returns an unvalidated view over s sharing the same underlying
// bricks and coordination while clearing Validator, caller ExcludeNames, and
// Files.MemberFilter, preserving structural `.git` IgnorePath and PrivateNames
// partitioning, implementing [reference.RawViewProvider].
func (s *ReferenceStore) RawStore() reference.Store {
	cp := *s
	cp.rawCleared = true
	cp.migSourceCleared = false
	cp.hasBoundVal = false
	cp.boundVal = nil
	return &cp
}

func (s *ReferenceStore) migrationSourceView() reference.Store {
	cp := *s
	cp.migSourceCleared = true
	cp.rawCleared = false
	cp.hasBoundVal = false
	cp.boundVal = nil
	return &cp
}

// PhysicalViewSpec describes the physical stores and path-qualification rules
// backing s, implementing [partition.PhysicalViewProvider].
func (s *ReferenceStore) PhysicalViewSpec() partition.PhysicalViewSpec {
	return s.currentPart().PhysicalViewSpec()
}

// InterceptedCapabilities returns optional capability adapters supported by s's
// underlying store bricks so [reference.UnwrapAs] exposes only capabilities that
// are actually available while preserving repository-level coordination and
// live backend swaps across [MigrateRefFormat].
func (s *ReferenceStore) InterceptedCapabilities() []any {
	part := s.currentPart()
	if part == nil {
		return nil
	}
	var caps []any
	if _, ok := reference.UnwrapAs[reference.PropertyReporter](part); ok {
		caps = append(caps, &refStorePropsCap{s: s})
	}
	if _, ok := reference.UnwrapAs[reference.PeeledScanner](part); ok {
		caps = append(caps, &refStorePeeledCap{s: s})
	}
	if _, ok := reference.UnwrapAs[reference.ObjectIndexReader](part); ok {
		caps = append(caps, &refStoreObjectIndexCap{s: s})
	}
	if _, ok := reference.UnwrapAs[reference.ExtraRootSource](part); ok {
		caps = append(caps, &refStoreExtraRootCap{s: s})
	}
	if _, ok := reference.UnwrapAs[reflog.PropertyReporter](part); ok {
		caps = append(caps, &refStoreLogPropsCap{s: s})
	}
	switch s.Backend() {
	case RefBackendFiles:
		if _, shared := s.FilesStores(); shared != nil {
			caps = append(caps, &refStoreFilesPackCap{s: s})
		}
	case RefBackendReftable:
		if _, shared := s.ReftableStores(); shared != nil {
			caps = append(caps, &refStoreReftableCompactCap{s: s})
		}
	}
	if _, ok := reference.UnwrapAs[reflog.Store](part); ok {
		caps = append(caps, &refStoreFullLogCap{s: s})
		return caps
	}
	if _, ok := reference.UnwrapAs[reflog.HistoryReader](part); ok {
		caps = append(caps, &refStoreHistoryReaderCap{s: s})
	} else {
		if _, ok := reference.UnwrapAs[reflog.Reader](part); ok {
			caps = append(caps, &refStoreLogReaderCap{s: s})
		}
		if _, ok := reference.UnwrapAs[reflog.Checker](part); ok {
			caps = append(caps, &refStoreLogCheckerCap{s: s})
		}
		if _, ok := reference.UnwrapAs[reflog.Lister](part); ok {
			caps = append(caps, &refStoreLogListerCap{s: s})
		}
	}
	if _, ok := reference.UnwrapAs[reflog.BatchUpdater](part); ok {
		caps = append(caps, &refStoreBatchUpdaterCap{s: s})
	}
	if _, ok := reference.UnwrapAs[reflog.Appender](part); ok {
		caps = append(caps, &refStoreAppenderCap{s: s})
	}
	if _, ok := reference.UnwrapAs[reflog.Importer](part); ok {
		caps = append(caps, &refStoreImporterCap{s: s})
	}
	if _, ok := reference.UnwrapAs[reflog.Deleter](part); ok {
		caps = append(caps, &refStoreDeleterCap{s: s})
	}
	if _, ok := reference.UnwrapAs[reflog.Transferrer](part); ok {
		caps = append(caps, &refStoreTransferrerCap{s: s})
	}
	return caps
}

// StoreIdentity returns a comparable token identifying s's view so [reference.Migrate]
// refuses self-migration across validator views, duplicate handles, or symlinked paths.
func (s *ReferenceStore) StoreIdentity() reference.StoreID {
	return s.currentPart().StoreIdentity()
}

// StoreRegions returns the underlying physical storage regions backing s,
// implementing [reference.StoreRegionReporter].
func (s *ReferenceStore) StoreRegions() []reference.StoreRegion {
	return s.currentPart().StoreRegions()
}

// ResolveSlotIdentity maps rawName to its backing private or shared slot,
// implementing [reference.SlotIdentityResolver].
func (s *ReferenceStore) ResolveSlotIdentity(rawName string) reference.SlotIdentity {
	if s == nil {
		return reference.SlotIdentity{FullName: rawName}
	}
	return reference.ResolveSlotIdentity(s.currentPart(), rawName)
}

// Lookup reads name's current value without following symbolic references,
// routing private names to the worktree brick and shared names to the common
// brick.
func (s *ReferenceStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Lookup is misuse")
	}
	defer s.holdSwitchRead(ctx)()
	if s.core != nil && s.core.isClosed() {
		if err := reference.ValidateName(context.WithoutCancel(ctx), reference.ValidateOpLookup, name, s.Validator()); err != nil {
			return reference.Value{}, err
		}
		if err := checkContext(ctx); err != nil {
			return reference.Value{}, err
		}
		return reference.Value{}, s.checkClosed("lookup")
	}
	return s.currentPart().Lookup(ctx, name)
}

// Each scans references matching prefix in unsigned-byte Name order, merging
// the linked worktree's private names with the common brick's shared names while
// excluding the main worktree's private names.
func (s *ReferenceStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("gitdir: nil callback in Each is misuse")
	}
	defer s.holdSwitchRead(ctx)()
	if s.core != nil && s.core.isClosed() {
		if err := checkContext(ctx); err != nil {
			return err
		}
		return s.checkClosed("each")
	}
	return s.currentPart().Each(ctx, prefix, fn)
}

func (s *ReferenceStore) lazyBrokenProbe(
	ctx context.Context,
	preCtx context.Context,
	updates []reference.Update,
	lockTimeout opt.Val[time.Duration],
	onCoordAcquired func(context.Context, func()),
) func(string) (bool, error) {
	var (
		coordDone bool
		scanned   bool
		broken    map[string]bool
	)
	return func(raw string) (bool, error) {
		if !coordDone {
			probeCoordCtx := ctx
			probeTimeout := lockTimeout
			if ctx.Err() != nil {
				probeCoordCtx = preCtx
				probeTimeout = opt.Of(time.Duration(0))
			}
			cCtx, rel, cErr := s.acquireMutationCoord(probeCoordCtx, probeTimeout)
			if cErr != nil {
				if len(updates) > 0 {
					cErr = reference.AttachBatchError(cErr, updates, 0, nil, s.commonDir)
				}
				return false, cErr
			}
			coordDone = true
			if onCoordAcquired != nil {
				onCoordAcquired(cCtx, rel)
			}
		}
		defer s.holdSwitchRead(preCtx)()
		if err := s.checkClosed("probe-broken"); err != nil {
			return false, err
		}
		part := s.currentPart()
		if part == nil {
			return false, nil
		}
		rawPart := part.RawStore()
		val := s.Validator()
		if nObj, nErr := reference.NewName(raw); nErr == nil && rawPart != nil {
			v, lErr := rawPart.Lookup(preCtx, nObj)
			if lErr != nil {
				if errors.Is(lErr, reference.ErrCorrupt) && reference.IncludeInScan(val, raw) {
					return true, nil
				}
				if !errors.Is(lErr, reference.ErrNotExist) && !errors.Is(lErr, reference.ErrCorrupt) {
					return false, lErr
				}
			} else if val != nil {
				if vErr := reference.ValidateName(preCtx, reference.ValidateOpLookup, nObj, val); vErr != nil {
					if errors.Is(vErr, reference.ErrInvalidName) && reference.IncludeInScan(val, raw) {
						return true, nil
					}
					if !errors.Is(vErr, reference.ErrInvalidName) {
						return false, vErr
					}
				} else if v.IsSymbolic() {
					if sErr := reference.ValidateStoredSymbolicTarget(preCtx, nObj, v.Target().String(), val); sErr != nil {
						if errors.Is(sErr, reference.ErrCorrupt) && reference.IncludeInScan(val, raw) {
							return true, nil
						}
						if !errors.Is(sErr, reference.ErrCorrupt) {
							return false, sErr
						}
					}
				}
			}
		}
		if !scanned {
			if err := part.Each(preCtx, "", func(r reference.Ref) error {
				if r.Broken {
					if broken == nil {
						broken = make(map[string]bool)
					}
					broken[r.Name] = true
				}
				return nil
			}); err != nil {
				return false, err
			}
			scanned = true
		}
		return broken[raw], nil
	}
}

func (s *ReferenceStore) reflogPropsForPrecheck() reflog.Properties {
	if s == nil {
		return reflog.Properties{}
	}
	if props, ok := reflog.PropertiesOf(s.currentPart()); ok {
		return props
	}
	snap := s.openConfigSnapshot()
	if s.Backend() == RefBackendReftable {
		return reflog.Properties{
			TrackedSymref:  snap.opts.Reftable.TrackedSymref,
			RetargetSymref: snap.opts.Reftable.RetargetSymref,
		}
	}
	return reflog.Properties{
		TrackedSymref:  snap.opts.Files.TrackedSymref,
		RetargetSymref: snap.opts.Files.RetargetSymref,
	}
}

func (s *ReferenceStore) precheckBatchInvalidFirst(
	ctx context.Context,
	updates []reference.Update,
	partial bool,
	lockTimeout opt.Val[time.Duration],
	extraPreCancel func(preCtx context.Context, val reference.Validator) error,
) (earlyCoordCtx context.Context, earlyRelease func(), err error) {
	preCtx := context.WithoutCancel(ctx)
	var (
		gotCoordCtx context.Context
		gotRelease  func()
		keepCoord   bool
	)
	defer func() {
		if !keepCoord && gotRelease != nil {
			gotRelease()
		}
	}()

	if s.Backend() == RefBackendReftable {
		if _, err := reftable.ResolveLockTimeoutOverride(lockTimeout, 0); err != nil {
			return nil, nil, err
		}
	}
	val := s.Validator()
	probe := s.lazyBrokenProbe(ctx, preCtx, updates, lockTimeout, func(cCtx context.Context, rel func()) {
		gotCoordCtx = cCtx
		gotRelease = rel
	})
	if err := reference.ValidateBatchOperandNames(preCtx, updates, val, probe); err != nil {
		return nil, nil, err
	}
	if extraPreCancel != nil {
		if err := extraPreCancel(preCtx, val); err != nil {
			return nil, nil, err
		}
	}
	if !partial || ctx.Err() != nil {
		fmtVal := s.Format()
		for i, u := range updates {
			if err := reference.CheckBatchNewValue(preCtx, fmtVal, u, reference.Name{}, false, true, i, nil); err != nil {
				return nil, nil, err
			}
		}
	}
	if err := s.validateFilesLockTimeout(lockTimeout); err != nil {
		return nil, nil, err
	}
	keepCoord = true
	return gotCoordCtx, gotRelease, nil
}

// Update applies batch across s's reference view.
func (s *ReferenceStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Update is misuse")
	}
	earlyCtx, earlyRelease, err := s.precheckBatchInvalidFirst(ctx, batch.Updates, batch.Partial, batch.LockTimeout, nil)
	if err != nil {
		return reference.BatchResult{}, err
	}
	if earlyRelease != nil {
		defer earlyRelease()
	}
	if err := checkContext(ctx); err != nil {
		return reference.BatchResult{}, err
	}
	if err := s.checkClosed("update"); err != nil {
		if len(batch.Updates) > 0 {
			err = reference.AttachBatchError(err, batch.Updates, 0, nil, s.commonDir)
		}
		return reference.BatchResult{}, err
	}
	baseCtx := ctx
	if earlyCtx != nil {
		baseCtx = earlyCtx
	}
	sess, sCtx := reference.EnsureTransactionSession(baseCtx, batch)
	if res, err := sess.Preparing(sCtx, "gitdir-update-preparing"); err != nil {
		return res, err
	}
	cCtx, release, err := s.acquireMutationCoord(sCtx, batch.LockTimeout)
	if err != nil {
		noteErr := sess.AbortInitial(sCtx)
		if len(batch.Updates) > 0 {
			err = reference.AttachBatchError(err, batch.Updates, 0, nil, s.commonDir)
		}
		return reference.BatchResult{NotificationErr: noteErr}, err
	}
	defer release()
	if err := s.checkClosed("update"); err != nil {
		noteErr := sess.AbortInitial(cCtx)
		if len(batch.Updates) > 0 {
			err = reference.AttachBatchError(err, batch.Updates, 0, nil, s.commonDir)
		}
		return reference.BatchResult{NotificationErr: noteErr}, err
	}
	return s.currentPart().Update(cCtx, batch)
}

func (s *ReferenceStore) updateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in UpdateWithLog is misuse")
	}
	refBatch := reflog.ToRefBatch(batch)
	props := s.reflogPropsForPrecheck()
	earlyCtx, earlyRelease, err := s.precheckBatchInvalidFirst(ctx, refBatch.Updates, batch.Partial, batch.LockTimeout, func(preCtx context.Context, val reference.Validator) error {
		_, _, tErr := reflog.AdmitTrackedSymref(preCtx, batch, props, val)
		return tErr
	})
	if err != nil {
		return reflog.BatchResult{}, err
	}
	if earlyRelease != nil {
		defer earlyRelease()
	}
	if err := checkContext(ctx); err != nil {
		return reflog.BatchResult{}, err
	}
	if err := s.checkClosed("update-with-log"); err != nil {
		if len(refBatch.Updates) > 0 {
			err = reference.AttachBatchError(err, refBatch.Updates, 0, nil, s.commonDir)
		}
		return reflog.BatchResult{}, err
	}
	baseCtx := ctx
	if earlyCtx != nil {
		baseCtx = earlyCtx
	}
	sess, sCtx := reference.EnsureTransactionSession(baseCtx, refBatch)
	if res, err := sess.Preparing(sCtx, "gitdir-update-preparing"); err != nil {
		return reflog.BatchResult{NotificationErr: res.NotificationErr}, err
	}
	cCtx, release, err := s.acquireMutationCoord(sCtx, batch.LockTimeout)
	if err != nil {
		noteErr := sess.AbortInitial(sCtx)
		if len(refBatch.Updates) > 0 {
			err = reference.AttachBatchError(err, refBatch.Updates, 0, nil, s.commonDir)
		}
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	defer release()
	if err := s.checkClosed("update-with-log"); err != nil {
		noteErr := sess.AbortInitial(cCtx)
		if len(refBatch.Updates) > 0 {
			err = reference.AttachBatchError(err, refBatch.Updates, 0, nil, s.commonDir)
		}
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	bu, ok := reference.UnwrapAs[reflog.BatchUpdater](s.currentPart())
	if !ok {
		noteErr := sess.AbortInitial(cCtx)
		return reflog.BatchResult{NotificationErr: noteErr}, &reference.CapabilityUnavailableError{Capability: "reflog.BatchUpdater"}
	}
	return bu.UpdateWithLog(cCtx, batch)
}

func (s *ReferenceStore) history(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in History is misuse")
	}
	defer s.holdSwitchRead(ctx)()
	if s.core != nil && s.core.isClosed() {
		if err := reference.ValidateName(context.WithoutCancel(ctx), reference.ValidateOpHistory, name, s.Validator()); err != nil {
			return nil, err
		}
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		return nil, s.checkClosed("history")
	}
	r, ok := reference.UnwrapAs[reflog.Reader](s.currentPart())
	if !ok {
		return nil, &reference.CapabilityUnavailableError{Capability: "reflog.Reader"}
	}
	return r.History(ctx, name)
}

func (s *ReferenceStore) hasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in HasHistory is misuse")
	}
	defer s.holdSwitchRead(ctx)()
	if s.core != nil && s.core.isClosed() {
		if err := reference.ValidateName(context.WithoutCancel(ctx), reference.ValidateOpHistory, name, s.Validator()); err != nil {
			return false, err
		}
		if err := checkContext(ctx); err != nil {
			return false, err
		}
		return false, s.checkClosed("has-history")
	}
	c, ok := reference.UnwrapAs[reflog.Checker](s.currentPart())
	if !ok {
		return false, &reference.CapabilityUnavailableError{Capability: "reflog.Checker"}
	}
	return c.HasHistory(ctx, name)
}

func (s *ReferenceStore) historyNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in HistoryNames is misuse")
	}
	defer s.holdSwitchRead(ctx)()
	if s.core != nil && s.core.isClosed() {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		return nil, s.checkClosed("history-names")
	}
	l, ok := reference.UnwrapAs[reflog.Lister](s.currentPart())
	if !ok {
		return nil, &reference.CapabilityUnavailableError{Capability: "reflog.Lister"}
	}
	return l.HistoryNames(ctx)
}

func (s *ReferenceStore) appendHistory(ctx context.Context, req reflog.AppendRequest) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in AppendHistory is misuse")
	}
	preCtx := context.WithoutCancel(ctx)
	if s.Backend() == RefBackendReftable {
		if _, err := reftable.ResolveLockTimeoutOverride(req.LockTimeout, 0); err != nil {
			return err
		}
	}
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, req.Name, s.Validator()); err != nil {
		return err
	}
	fmtVal := s.Format()
	if req.OldID.IsSet() && req.OldID.Format() != fmtVal {
		return &reflog.InvalidHistoryEntryError{Name: req.Name, Reason: "old ID hash format mismatch"}
	}
	if req.NewID.IsSet() && req.NewID.Format() != fmtVal {
		return &reflog.InvalidHistoryEntryError{Name: req.Name, Reason: "new ID hash format mismatch"}
	}
	entry := reflog.Entry{
		OldID:     req.OldID,
		NewID:     req.NewID,
		Committer: req.Committer,
		Message:   req.Message,
	}
	if !entry.OldID.IsSet() {
		entry.OldID = reference.NullID(fmtVal)
	}
	if !entry.NewID.IsSet() {
		entry.NewID = reference.NullID(fmtVal)
	}
	if err := reflog.ValidateEntry(fmtVal, req.Name, entry, s.reflogPropsForPrecheck().MaxEntryBytes); err != nil {
		return err
	}
	if err := s.validateFilesLockTimeout(req.LockTimeout); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed("append-history"); err != nil {
		return err
	}
	cCtx, release, err := s.acquireMutationCoord(ctx, req.LockTimeout)
	if err != nil {
		return err
	}
	defer release()
	if err := s.checkClosed("append-history"); err != nil {
		return err
	}
	app, ok := reference.UnwrapAs[reflog.Appender](s.currentPart())
	if !ok {
		return &reference.CapabilityUnavailableError{Capability: "reflog.Appender"}
	}
	return app.AppendHistory(cCtx, req)
}

func (s *ReferenceStore) importHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in ImportHistory is misuse")
	}
	preCtx := context.WithoutCancel(ctx)
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, name, s.Validator()); err != nil {
		return err
	}
	fmtVal := s.Format()
	maxBytes := s.reflogPropsForPrecheck().MaxEntryBytes
	for _, e := range oldestFirst {
		if e.OldID.IsSet() && e.OldID.Format() != fmtVal {
			return &reflog.InvalidHistoryEntryError{Name: name, Entry: e, Reason: "old ID hash format mismatch"}
		}
		if e.NewID.IsSet() && e.NewID.Format() != fmtVal {
			return &reflog.InvalidHistoryEntryError{Name: name, Entry: e, Reason: "new ID hash format mismatch"}
		}
		norm := e
		if !norm.OldID.IsSet() {
			norm.OldID = reference.NullID(fmtVal)
		}
		if !norm.NewID.IsSet() {
			norm.NewID = reference.NullID(fmtVal)
		}
		if err := reflog.ValidateEntry(fmtVal, name, norm, maxBytes); err != nil {
			return err
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed("import-history"); err != nil {
		return err
	}
	cCtx, release, err := s.acquireMutationCoord(ctx, opt.Val[time.Duration]{})
	if err != nil {
		return err
	}
	defer release()
	if err := s.checkClosed("import-history"); err != nil {
		return err
	}
	imp, ok := reference.UnwrapAs[reflog.Importer](s.currentPart())
	if !ok {
		return &reference.CapabilityUnavailableError{Capability: "reflog.Importer"}
	}
	return imp.ImportHistory(cCtx, name, oldestFirst)
}

func (s *ReferenceStore) deleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in DeleteHistory is misuse")
	}
	preCtx := context.WithoutCancel(ctx)
	if s.Backend() == RefBackendReftable {
		if _, err := reftable.ResolveLockTimeoutOverride(req.LockTimeout, 0); err != nil {
			return reflog.Result{}, err
		}
	}
	val := s.Validator()
	fmtVal := s.Format()
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, req.Name, val); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(preCtx, req.Name, req.ExpectedRef, val); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(fmtVal, req.Name, req.ExpectedRef); err != nil {
		return reflog.Result{}, err
	}
	if req.ExpectedHistory.IsSet() {
		for _, e := range req.ExpectedHistory.Entries() {
			if (e.OldID.IsSet() && e.OldID.Format() != fmtVal) || (e.NewID.IsSet() && e.NewID.Format() != fmtVal) {
				return reflog.Result{}, &reflog.InvalidHistoryEntryError{
					Name:   req.Name,
					Entry:  e,
					Reason: "expected history entry ID hash format mismatch",
				}
			}
		}
	}
	if err := s.validateFilesLockTimeout(req.LockTimeout); err != nil {
		return reflog.Result{}, err
	}
	if err := checkContext(ctx); err != nil {
		return reflog.Result{}, err
	}
	if err := s.checkClosed("delete-history"); err != nil {
		return reflog.Result{}, err
	}
	cCtx, release, err := s.acquireMutationCoord(ctx, req.LockTimeout)
	if err != nil {
		return reflog.Result{}, err
	}
	defer release()
	if err := s.checkClosed("delete-history"); err != nil {
		return reflog.Result{}, err
	}
	del, ok := reference.UnwrapAs[reflog.Deleter](s.currentPart())
	if !ok {
		return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Deleter"}
	}
	return del.DeleteHistory(cCtx, req)
}

func (s *ReferenceStore) transferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in TransferHistory is misuse")
	}
	preCtx := context.WithoutCancel(ctx)
	if s.Backend() == RefBackendReftable {
		if _, err := reftable.ResolveLockTimeoutOverride(req.LockTimeout, 0); err != nil {
			return reflog.Result{}, err
		}
	}
	val := s.Validator()
	fmtVal := s.Format()
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, req.Source, val); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateName(preCtx, reference.ValidateOpHistory, req.Destination, val); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(preCtx, req.Source, req.OldSource, val); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(fmtVal, req.Source, req.OldSource); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(preCtx, req.Destination, req.OldDestination, val); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(fmtVal, req.Destination, req.OldDestination); err != nil {
		return reflog.Result{}, err
	}
	if _, _, err := reflog.AdmitRetargetSymref(preCtx, req, s.reflogPropsForPrecheck(), val); err != nil {
		return reflog.Result{}, err
	}
	if err := s.validateFilesLockTimeout(req.LockTimeout); err != nil {
		return reflog.Result{}, err
	}
	if err := checkContext(ctx); err != nil {
		return reflog.Result{}, err
	}
	if err := s.checkClosed("transfer-history"); err != nil {
		return reflog.Result{}, err
	}
	cCtx, release, err := s.acquireMutationCoord(ctx, req.LockTimeout)
	if err != nil {
		return reflog.Result{}, err
	}
	defer release()
	if err := s.checkClosed("transfer-history"); err != nil {
		return reflog.Result{}, err
	}
	tr, ok := reference.UnwrapAs[reflog.Transferrer](s.currentPart())
	if !ok {
		return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Transferrer"}
	}
	return tr.TransferHistory(cCtx, req)
}

type refStorePropsCap struct{ s *ReferenceStore }

func (c *refStorePropsCap) Properties() reference.StoreProperties {
	if pr, ok := reference.UnwrapAs[reference.PropertyReporter](c.s.currentPart()); ok {
		return pr.Properties()
	}
	return reference.StoreProperties{}
}

type refStorePeeledCap struct{ s *ReferenceStore }

func (c *refStorePeeledCap) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in EachPeeled is misuse")
	}
	if fn == nil {
		panic("gitdir: nil callback in EachPeeled is misuse")
	}
	defer c.s.holdSwitchRead(ctx)()
	if c.s.core != nil && c.s.core.isClosed() {
		if err := checkContext(ctx); err != nil {
			return err
		}
		return c.s.checkClosed("each-peeled")
	}
	ps, ok := reference.UnwrapAs[reference.PeeledScanner](c.s.currentPart())
	if !ok {
		return &reference.CapabilityUnavailableError{Capability: "reference.PeeledScanner"}
	}
	return ps.EachPeeled(ctx, prefix, fn)
}

type refStoreObjectIndexCap struct{ s *ReferenceStore }

func (c *refStoreObjectIndexCap) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in RefsForObject is misuse")
	}
	defer c.s.holdSwitchRead(ctx)()
	if c.s.core != nil && c.s.core.isClosed() {
		if err := object.AdmitLookup(ctx, c.s.Format(), id); err != nil {
			return nil, err
		}
		return nil, c.s.checkClosed("refs-for-object")
	}
	oi, ok := reference.UnwrapAs[reference.ObjectIndexReader](c.s.currentPart())
	if !ok {
		return nil, &reference.CapabilityUnavailableError{Capability: "reference.ObjectIndexReader"}
	}
	return oi.RefsForObject(ctx, id)
}

type refStoreExtraRootCap struct{ s *ReferenceStore }

func (c *refStoreExtraRootCap) ExtraRoots(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in ExtraRoots is misuse")
	}
	defer c.s.holdSwitchRead(ctx)()
	if c.s.core != nil && c.s.core.isClosed() {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		return nil, c.s.checkClosed("extra-roots")
	}
	er, ok := reference.UnwrapAs[reference.ExtraRootSource](c.s.currentPart())
	if !ok {
		return nil, nil
	}
	return er.ExtraRoots(ctx)
}

type refStoreLogPropsCap struct{ s *ReferenceStore }

func (c *refStoreLogPropsCap) ReflogProperties() reflog.Properties {
	if pr, ok := reference.UnwrapAs[reflog.PropertyReporter](c.s.currentPart()); ok {
		return pr.ReflogProperties()
	}
	return reflog.Properties{}
}

type refStoreFullLogCap struct{ s *ReferenceStore }

func (c *refStoreFullLogCap) Format() object.Format { return c.s.Format() }
func (c *refStoreFullLogCap) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return c.s.Lookup(ctx, name)
}
func (c *refStoreFullLogCap) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return c.s.Each(ctx, prefix, fn)
}
func (c *refStoreFullLogCap) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return c.s.Update(ctx, batch)
}
func (c *refStoreFullLogCap) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return c.s.updateWithLog(ctx, batch)
}
func (c *refStoreFullLogCap) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return c.s.history(ctx, name)
}
func (c *refStoreFullLogCap) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return c.s.hasHistory(ctx, name)
}
func (c *refStoreFullLogCap) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return c.s.historyNames(ctx)
}
func (c *refStoreFullLogCap) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return c.s.appendHistory(ctx, req)
}
func (c *refStoreFullLogCap) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return c.s.importHistory(ctx, name, oldestFirst)
}
func (c *refStoreFullLogCap) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return c.s.deleteHistory(ctx, req)
}
func (c *refStoreFullLogCap) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return c.s.transferHistory(ctx, req)
}

type refStoreHistoryReaderCap struct{ s *ReferenceStore }

func (c *refStoreHistoryReaderCap) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return c.s.history(ctx, name)
}
func (c *refStoreHistoryReaderCap) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return c.s.hasHistory(ctx, name)
}
func (c *refStoreHistoryReaderCap) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return c.s.historyNames(ctx)
}

type refStoreLogReaderCap struct{ s *ReferenceStore }

func (c *refStoreLogReaderCap) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return c.s.history(ctx, name)
}

type refStoreLogCheckerCap struct{ s *ReferenceStore }

func (c *refStoreLogCheckerCap) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return c.s.hasHistory(ctx, name)
}

type refStoreLogListerCap struct{ s *ReferenceStore }

func (c *refStoreLogListerCap) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return c.s.historyNames(ctx)
}

type refStoreBatchUpdaterCap struct{ s *ReferenceStore }

func (c *refStoreBatchUpdaterCap) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return c.s.updateWithLog(ctx, batch)
}

type refStoreAppenderCap struct{ s *ReferenceStore }

func (c *refStoreAppenderCap) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return c.s.appendHistory(ctx, req)
}

type refStoreImporterCap struct{ s *ReferenceStore }

func (c *refStoreImporterCap) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return c.s.importHistory(ctx, name, oldestFirst)
}

type refStoreDeleterCap struct{ s *ReferenceStore }

func (c *refStoreDeleterCap) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return c.s.deleteHistory(ctx, req)
}

type refStoreTransferrerCap struct{ s *ReferenceStore }

func (c *refStoreTransferrerCap) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return c.s.transferHistory(ctx, req)
}

type refStoreFilesPackCap struct{ s *ReferenceStore }

func (c *refStoreFilesPackCap) MeasurePackRefs(ctx context.Context, opts reffiles.MeasurePackOptions) (reffiles.PackMeasurement, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in MeasurePackRefs is misuse")
	}
	defer c.s.holdSwitchRead(ctx)()
	if c.s.core != nil && c.s.core.isClosed() {
		if opts.Objects == nil {
			return reffiles.PackMeasurement{}, &reference.CapabilityUnavailableError{
				Capability: "object.Checker",
				Subject:    "MeasurePackRefs",
			}
		}
		if err := checkContext(ctx); err != nil {
			return reffiles.PackMeasurement{}, err
		}
		return reffiles.PackMeasurement{}, c.s.checkClosed("measure-pack-refs")
	}
	_, shared := c.s.FilesStores()
	if shared == nil {
		return reffiles.PackMeasurement{}, &reference.CapabilityUnavailableError{
			Capability: "packed-refs",
			Subject:    "MeasurePackRefs",
		}
	}
	return shared.MeasurePackRefs(ctx, opts)
}

func (c *refStoreFilesPackCap) PackRefs(ctx context.Context, opts reffiles.PackOptions) (reffiles.PackResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in PackRefs is misuse")
	}
	if err := c.s.validateFilesLockTimeout(opts.LooseLockTimeout); err != nil {
		return reffiles.PackResult{}, err
	}
	if err := c.s.validateFilesLockTimeout(opts.PackedLockTimeout); err != nil {
		return reffiles.PackResult{}, err
	}
	if c.s.core != nil && c.s.core.isClosed() {
		if err := checkContext(ctx); err != nil {
			return reffiles.PackResult{}, err
		}
		return reffiles.PackResult{}, c.s.checkClosed("pack-refs")
	}
	coordCtx, release, err := c.s.acquireMutationCoord(ctx, opts.PackedLockTimeout)
	if err != nil {
		return reffiles.PackResult{}, err
	}
	defer release()
	defer c.s.holdSwitchRead(coordCtx)()
	if err := c.s.checkClosed("pack-refs"); err != nil {
		return reffiles.PackResult{}, err
	}
	_, shared := c.s.FilesStores()
	if shared == nil {
		return reffiles.PackResult{}, &reference.CapabilityUnavailableError{
			Capability: "packed-refs",
			Subject:    "PackRefs",
		}
	}
	return shared.PackRefs(coordCtx, opts)
}

type refStoreReftableCompactCap struct{ s *ReferenceStore }

func (c *refStoreReftableCompactCap) SelectAutoCompaction(ctx context.Context, factor int) (reftable.CompactionSelection, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in SelectAutoCompaction is misuse")
	}
	defer c.s.holdSwitchRead(ctx)()
	if c.s.core != nil && c.s.core.isClosed() {
		resolvedFactor, err := reftable.ValidateCompactionFactor(factor)
		if err != nil {
			return reftable.CompactionSelection{}, err
		}
		if err := checkContext(ctx); err != nil {
			return reftable.CompactionSelection{Factor: resolvedFactor}, err
		}
		return reftable.CompactionSelection{Factor: resolvedFactor}, c.s.checkClosed("select-auto-compaction")
	}
	_, shared := c.s.ReftableStores()
	if shared == nil {
		return reftable.CompactionSelection{}, &reference.CapabilityUnavailableError{
			Capability: "reftable-compaction",
			Subject:    "SelectAutoCompaction",
		}
	}
	return shared.SelectAutoCompaction(ctx, factor)
}

func (c *refStoreReftableCompactCap) Compact(ctx context.Context, opts reftable.CompactOptions) (reftable.CompactResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Compact is misuse")
	}
	if _, _, _, err := reftable.ValidateCompactOptions(opts, reftable.WriterOptions{}, reftable.DefaultCompactionFactor, 0); err != nil {
		return reftable.CompactResult{}, err
	}
	if c.s.core != nil && c.s.core.isClosed() {
		if err := checkContext(ctx); err != nil {
			return reftable.CompactResult{}, err
		}
		return reftable.CompactResult{}, c.s.checkClosed("compact")
	}
	coordCtx, release, err := c.s.acquireMutationCoord(ctx, opts.LockTimeout)
	if err != nil {
		return reftable.CompactResult{}, err
	}
	defer release()
	defer c.s.holdSwitchRead(coordCtx)()
	if err := c.s.checkClosed("compact"); err != nil {
		return reftable.CompactResult{}, err
	}
	_, shared := c.s.ReftableStores()
	if shared == nil {
		return reftable.CompactResult{}, &reference.CapabilityUnavailableError{
			Capability: "reftable-compaction",
			Subject:    "Compact",
		}
	}
	return shared.Compact(coordCtx, opts)
}

func (c *refStoreReftableCompactCap) CleanUnlisted(ctx context.Context, opts reftable.CleanupOptions) (reftable.CleanupResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in CleanUnlisted is misuse")
	}
	if _, err := reftable.ResolveLockTimeoutOverride(opts.LockTimeout, 0); err != nil {
		return reftable.CleanupResult{}, err
	}
	if c.s.core != nil && c.s.core.isClosed() {
		if err := checkContext(ctx); err != nil {
			return reftable.CleanupResult{}, err
		}
		return reftable.CleanupResult{}, c.s.checkClosed("clean-unlisted")
	}
	coordCtx, release, err := c.s.acquireMutationCoord(ctx, opts.LockTimeout)
	if err != nil {
		return reftable.CleanupResult{}, err
	}
	defer release()
	defer c.s.holdSwitchRead(coordCtx)()
	if err := c.s.checkClosed("clean-unlisted"); err != nil {
		return reftable.CleanupResult{}, err
	}
	_, shared := c.s.ReftableStores()
	if shared == nil {
		return reftable.CleanupResult{}, &reference.CapabilityUnavailableError{
			Capability: "reftable-cleanup",
			Subject:    "CleanUnlisted",
		}
	}
	return shared.CleanUnlisted(coordCtx, opts)
}
