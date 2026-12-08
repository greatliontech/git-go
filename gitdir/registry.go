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
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/repository"
	wtfs "github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

// UnreachableReason classifies why a registered worktree's storage root could
// not be reached during listing.
type UnreachableReason string

const (
	// UnreachableNone indicates the worktree storage and `.git` link are reachable.
	UnreachableNone UnreachableReason = ""
	// UnreachableMissingTarget indicates the worktree directory or `.git` link target is absent.
	UnreachableMissingTarget UnreachableReason = "missing-target"
	// UnreachableInaccessible indicates storage access was denied or unreadable.
	UnreachableInaccessible UnreachableReason = "inaccessible"
	// UnreachableBacklinkMismatch indicates the target's `.git` does not point back to the registration.
	UnreachableBacklinkMismatch UnreachableReason = "backlink-mismatch"
	// UnreachableInvalidRegistration indicates the registration's `gitdir` backlink is missing or malformed.
	UnreachableInvalidRegistration UnreachableReason = "invalid-registration"
)

// Registration describes a discovered main or linked worktree registration.
type Registration struct {
	ID                string
	IsMain            bool
	GitDir            string
	WorktreePath      string
	GitDirLink        string
	Head              reference.Value
	HasHead           bool
	HeadBroken        bool
	Locked            bool
	LockReason        string
	Initializing      bool
	Removing          bool
	Unreachable       bool
	UnreachableReason UnreachableReason
}

// RegistryOptions configures a `.git` worktree [Registry] created via [NewRegistry].
//
// Zero-value scalar fields carry literal false/zero semantics;
// [DefaultRegistryOptions] supplies standard `.git` index and workspace defaults.
type RegistryOptions struct {
	Index        IndexOptions
	Workspace    wtfs.Options
	Ignore       worktree.Ignore
	Filter       worktree.Filter
	URLPolicy    urlpolicy.Policy
	TreeSupplier TreeSupplier
	Trust        TrustFunc
}

// DefaultRegistryOptions returns standard [RegistryOptions].
func DefaultRegistryOptions() RegistryOptions {
	return RegistryOptions{
		Index:     DefaultIndexOptions(),
		Workspace: wtfs.DefaultOptions(),
	}
}

var errRegistryClosed = fmt.Errorf("gitdir: registry is closed: %w", fs.ErrClosed)

type cachedWorkspace struct {
	ident fsio.FileIdentity
	ws    *wtfs.Workspace
}

type cachedIndexStore struct {
	ident fsio.FileIdentity
	idx   *IndexStore
}

type cachedRefStore struct {
	ident fsio.FileIdentity
	rs    *ReferenceStore
}

type cachedCoord struct {
	ident fsio.FileIdentity
	coord *worktree.Coordination
}

type registryCoord struct {
	mu          sync.Mutex
	activeShare int
	activeExcl  bool
	waitingExcl int
	activePath  string
	wake        chan struct{}
}

type activeRegCoordKey struct{}

func withActiveRegistryCoord(ctx context.Context, c *registryCoord) context.Context {
	return context.WithValue(ctx, activeRegCoordKey{}, c)
}

func hasActiveRegistryCoord(ctx context.Context, c *registryCoord) bool {
	if ctx == nil || c == nil {
		return false
	}
	got, _ := ctx.Value(activeRegCoordKey{}).(*registryCoord)
	return got == c
}

func (c *registryCoord) broadcastLocked() {
	if c.wake != nil {
		close(c.wake)
	}
	c.wake = make(chan struct{})
}

func (c *registryCoord) setPath(path string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.activeExcl {
		c.activePath = path
	}
	c.mu.Unlock()
}

func (c *registryCoord) acquireExclusive(ctx context.Context, waitBound time.Duration, path string) (context.Context, func(), error) {
	if c == nil || hasActiveRegistryCoord(ctx, c) {
		return ctx, func() {}, nil
	}
	if err := checkContext(ctx); err != nil {
		return ctx, nil, err
	}
	c.mu.Lock()
	if c.wake == nil {
		c.wake = make(chan struct{})
	}
	if !c.activeExcl && c.activeShare == 0 {
		c.activeExcl = true
		c.activePath = path
		c.mu.Unlock()
		var once sync.Once
		return withActiveRegistryCoord(ctx, c), func() {
			once.Do(func() {
				c.mu.Lock()
				c.activeExcl = false
				c.activePath = ""
				c.broadcastLocked()
				c.mu.Unlock()
			})
		}, nil
	}
	if waitBound <= 0 {
		obstruct := cmp.Or(c.activePath, path)
		c.mu.Unlock()
		return ctx, nil, &reference.LockHeldError{
			Resource: "worktree-registry",
			Path:     obstruct,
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
			return ctx, nil, ctx.Err()
		case <-timer.C:
			c.mu.Lock()
			c.waitingExcl--
			obstruct := cmp.Or(c.activePath, path)
			if c.waitingExcl == 0 && !c.activeExcl {
				c.broadcastLocked()
			}
			c.mu.Unlock()
			return ctx, nil, &reference.LockHeldError{
				Resource: "worktree-registry",
				Path:     obstruct,
			}
		case <-w:
			c.mu.Lock()
			if !c.activeExcl && c.activeShare == 0 {
				c.waitingExcl--
				c.activeExcl = true
				c.activePath = path
				c.mu.Unlock()
				var once sync.Once
				return withActiveRegistryCoord(ctx, c), func() {
					once.Do(func() {
						c.mu.Lock()
						c.activeExcl = false
						c.activePath = ""
						c.broadcastLocked()
						c.mu.Unlock()
					})
				}, nil
			}
		}
	}
}

func (c *registryCoord) acquireShared(ctx context.Context, waitBound time.Duration, fallbackPath string) (context.Context, func(), error) {
	if c == nil || hasActiveRegistryCoord(ctx, c) {
		return ctx, func() {}, nil
	}
	if err := checkContext(ctx); err != nil {
		return ctx, nil, err
	}
	c.mu.Lock()
	if c.wake == nil {
		c.wake = make(chan struct{})
	}
	if !c.activeExcl && c.waitingExcl == 0 {
		c.activeShare++
		c.mu.Unlock()
		var once sync.Once
		return withActiveRegistryCoord(ctx, c), func() {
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
		obstruct := cmp.Or(c.activePath, fallbackPath)
		c.mu.Unlock()
		return ctx, nil, &reference.LockHeldError{
			Resource: "worktree-registry",
			Path:     obstruct,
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
			c.mu.Lock()
			obstruct := cmp.Or(c.activePath, fallbackPath)
			c.mu.Unlock()
			return ctx, nil, &reference.LockHeldError{
				Resource: "worktree-registry",
				Path:     obstruct,
			}
		case <-w:
			c.mu.Lock()
			if !c.activeExcl && c.waitingExcl == 0 {
				c.activeShare++
				c.mu.Unlock()
				var once sync.Once
				return withActiveRegistryCoord(ctx, c), func() {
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

// Registry implements [repository.WorktreeRegistry] and
// [repository.WorktreeManager] over `<CommonDir>` and
// `<CommonDir>/worktrees/<id>/`.
type Registry struct {
	layout           Layout
	objs             object.Store
	refs             reference.Store
	peerRefStore     *ReferenceStore
	ownsPeerRefStore bool
	opts             RegistryOptions

	mu         sync.Mutex
	closed     bool
	repo       *repository.Repository
	closers    []io.Closer
	workspaces map[string]cachedWorkspace
	indexes    map[string]cachedIndexStore
	wtRefs     map[string]cachedRefStore
	coords     map[string]cachedCoord
}

var (
	_ repository.WorktreeRegistry = (*Registry)(nil)
	_ repository.WorktreeManager  = (*Registry)(nil)
	_ repository.Binder           = (*Registry)(nil)
)

// NewRegistry constructs a [Registry] over layout, objs, and refs with opts.
func NewRegistry(layout Layout, objs object.Store, refs reference.Store, opts RegistryOptions) (*Registry, error) {
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Store",
			Subject:    "gitdir.NewRegistry",
		}
	}
	if refs == nil {
		return nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "gitdir.NewRegistry",
		}
	}
	objFmt := objs.Format()
	if !objFmt.Valid() {
		return nil, &object.InvalidIDError{Format: objFmt}
	}
	refFmt := refs.Format()
	if !refFmt.Valid() {
		return nil, &object.InvalidIDError{Format: refFmt}
	}
	if objFmt != refFmt {
		return nil, &repository.InconsistentPartsError{
			Part:           "references",
			ExpectedFormat: objFmt,
			ActualFormat:   refFmt,
			Reason:         fmt.Sprintf("reference store format %q disagrees with object store format %q", refFmt, objFmt),
		}
	}
	if opts.Index.WorktreeID != "" {
		return nil, &InvalidRepositoryInputError{
			Path:   cmp.Or(layout.CommonDir, layout.GitDir),
			Field:  "Index.WorktreeID",
			Value:  opts.Index.WorktreeID,
			Reason: "Index.WorktreeID must not be set on RegistryOptions; WorktreeID is determined per worktree",
		}
	}
	if err := opts.Index.Validate(); err != nil {
		return nil, err
	}

	normLayout := layout
	if normLayout.CommonDir == "" {
		normLayout.CommonDir = normLayout.GitDir
	}
	if normLayout.GitDir == "" {
		normLayout.GitDir = normLayout.CommonDir
	}
	if normLayout.CommonDir == "" || strings.IndexByte(normLayout.CommonDir, 0) >= 0 {
		return nil, &InvalidRepositoryInputError{
			Field:  "Layout.CommonDir",
			Value:  normLayout.CommonDir,
			Reason: "CommonDir must be a non-empty path without NUL bytes",
		}
	}
	normLayout.CommonDir = filepath.Clean(normLayout.CommonDir)
	normLayout.GitDir = filepath.Clean(normLayout.GitDir)

	var peerRS *ReferenceStore
	var ownsPeerRS bool
	if rs, ok := reference.UnwrapAs[*ReferenceStore](refs); ok && rs != nil {
		peerRS = rs.mainView()
		ownsPeerRS = peerRS != nil && peerRS != rs
	}

	reg := &Registry{
		layout:           normLayout,
		objs:             objs,
		refs:             refs,
		peerRefStore:     peerRS,
		ownsPeerRefStore: ownsPeerRS,
		opts:             opts,
		workspaces:       make(map[string]cachedWorkspace),
		indexes:          make(map[string]cachedIndexStore),
		wtRefs:           make(map[string]cachedRefStore),
		coords:           make(map[string]cachedCoord),
	}
	getCommonDirCoord(normLayout.CommonDir).registerRegistry(reg)
	return reg, nil
}

// BindRepository attaches repo so worktree sessions and sparse-index readers
// opened by r inherit repo's object-reader decorations and repository-wide
// reference guards.
func (r *Registry) BindRepository(repo *repository.Repository) error {
	if r == nil {
		return &InvalidRepositoryInputError{
			Field:  "Registry",
			Reason: "nil Registry receiver in BindRepository",
		}
	}
	if err := r.checkClosed("bind-repository"); err != nil {
		return err
	}
	if repo != nil && repo.Format() != r.objs.Format() {
		return &repository.InconsistentPartsError{
			Part:           "repository",
			ExpectedFormat: r.objs.Format(),
			ActualFormat:   repo.Format(),
			Reason:         fmt.Sprintf("bound repository format %q disagrees with registry object store format %q", repo.Format(), r.objs.Format()),
		}
	}

	var staleIndexes []*IndexStore
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return r.closedError("bind-repository")
	}
	if r.repo != repo {
		r.repo = repo
		for _, cached := range r.indexes {
			if cached.idx != nil {
				staleIndexes = append(staleIndexes, cached.idx)
			}
		}
		clear(r.indexes)
	}
	r.mu.Unlock()
	for _, idx := range staleIndexes {
		idx.releaseEvicted()
	}
	return nil
}

type registryObjectReader struct {
	r *Registry
}

func (ro registryObjectReader) Format() object.Format {
	return ro.r.effectiveObjects().Format()
}

func (ro registryObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return ro.r.effectiveObjects().Object(ctx, id)
}

func (ro registryObjectReader) UnwrapStore() object.Reader {
	return ro.r.effectiveObjects()
}

func (r *Registry) boundRepository() *repository.Repository {
	r.mu.Lock()
	repo := r.repo
	r.mu.Unlock()
	return repo
}

func (r *Registry) effectiveObjects() object.Store {
	if repo := r.boundRepository(); repo != nil {
		return repo.Objects()
	}
	return r.objs
}

func sameRefStoreValue(a, b reference.Store) bool {
	if a == nil || b == nil {
		return false
	}
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

func (r *Registry) closedError(op string) error {
	return &StorageFailureError{
		Path:  r.layout.CommonDir,
		Op:    op,
		Cause: errRegistryClosed,
	}
}

func (r *Registry) checkClosed(op string) error {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return r.closedError(op)
	}
	return nil
}

func (r *Registry) attachCloser(c io.Closer) {
	if c == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		_ = c.Close()
		return
	}
	r.closers = append(r.closers, c)
}

// Layout returns the [Layout] attached to r.
func (r *Registry) Layout() Layout {
	if r == nil {
		return Layout{}
	}
	r.mu.Lock()
	layout := r.layout
	r.mu.Unlock()
	return layout
}

func (r *Registry) setMigratedFormat(format RepositoryFormat) {
	if r == nil {
		return
	}
	var staleRefs []*ReferenceStore
	r.mu.Lock()
	prev := r.layout.Format
	r.layout.Format = format
	if prev.RefBackend != format.RefBackend ||
		prev.HasRefStoragePayload != format.HasRefStoragePayload ||
		prev.RefStoragePayload != format.RefStoragePayload {
		for _, cr := range r.wtRefs {
			if cr.rs != nil {
				staleRefs = append(staleRefs, cr.rs)
			}
		}
		clear(r.wtRefs)
	}
	r.mu.Unlock()
	for _, rs := range staleRefs {
		_ = rs.Close()
	}
}

// URLPolicy returns the [urlpolicy.Policy] supplied when opening r's
// repository, if any.
func (r *Registry) URLPolicy() urlpolicy.Policy {
	if r == nil {
		return nil
	}
	return r.opts.URLPolicy
}

// TreeSupplier returns the confined [TreeSupplier] supplied when opening r's
// repository, if any.
func (r *Registry) TreeSupplier() TreeSupplier {
	if r == nil {
		return nil
	}
	return r.opts.TreeSupplier
}

// Trust returns the discovery [TrustFunc] supplied when opening r's repository,
// if any.
func (r *Registry) Trust() TrustFunc {
	if r == nil {
		return nil
	}
	return r.opts.Trust
}

// Close closes any confined trees, workspaces, index stores, and attached
// repository resources owned by r.
func (r *Registry) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	closers := r.closers
	r.closers = nil
	wsList := make([]*wtfs.Workspace, 0, len(r.workspaces))
	for _, cw := range r.workspaces {
		if cw.ws != nil {
			wsList = append(wsList, cw.ws)
		}
	}
	idxList := make([]*IndexStore, 0, len(r.indexes))
	for _, ci := range r.indexes {
		if ci.idx != nil {
			idxList = append(idxList, ci.idx)
		}
	}
	refList := make([]*ReferenceStore, 0, len(r.wtRefs))
	for _, cr := range r.wtRefs {
		if cr.rs != nil {
			refList = append(refList, cr.rs)
		}
	}
	clear(r.workspaces)
	clear(r.indexes)
	clear(r.wtRefs)
	clear(r.coords)
	r.mu.Unlock()

	var errs []error
	for _, ws := range wsList {
		if err := ws.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	for _, idx := range idxList {
		if err := idx.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	for _, rs := range refList {
		if err := rs.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if r.ownsPeerRefStore && r.peerRefStore != nil {
		if err := r.peerRefStore.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	for i := len(closers) - 1; i >= 0; i-- {
		if err := closers[i].Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func isInitializingReason(reason string) bool {
	return reason == "initializing\n" || reason == "initializing\r\n" || reason == "initializing"
}

func readLockFileState(adminDir string) (locked bool, reason string, err error) {
	lockedPath := filepath.Join(adminDir, "locked")
	_, raw, rErr := fsio.ReadNonDir(lockedPath)
	if rErr != nil {
		if fsio.IsMissingOrNotDir(rErr) {
			return false, "", nil
		}
		return false, "", &StorageFailureError{
			Path:  lockedPath,
			Op:    "read",
			Cause: rErr,
		}
	}
	return true, string(raw), nil
}

func hasMarkerFile(adminDir, name string) (bool, error) {
	markerPath := filepath.Join(adminDir, name)
	_, err := os.Lstat(markerPath)
	if err == nil {
		return true, nil
	}
	if fsio.IsMissingOrNotDir(err) {
		return false, nil
	}
	return false, &StorageFailureError{
		Path:  markerPath,
		Op:    "lstat",
		Cause: err,
	}
}

func parseBacklinkGitDirBytes(raw []byte, gitdirFile string) (string, error) {
	trimmed := strings.TrimRight(string(raw), " \t\r\n")
	if trimmed == "" {
		return "", &CorruptError{
			Path:   gitdirFile,
			Field:  "gitdir",
			Reason: "empty gitdir backlink",
		}
	}
	if idx := strings.IndexAny(trimmed, "\x00\r\n"); idx >= 0 {
		return "", &CorruptError{
			Path:   gitdirFile,
			Offset: int64(idx),
			Field:  "gitdir",
			Reason: "embedded NUL or newline in gitdir backlink",
		}
	}
	return trimmed, nil
}

func readBacklinkGitDir(regDir string) (gitDirLink, worktreePath string, err error) {
	gitdirFile := filepath.Join(regDir, "gitdir")
	_, raw, rErr := fsio.ReadNonDir(gitdirFile)
	if rErr != nil {
		if errors.Is(rErr, os.ErrNotExist) {
			return "", "", &CorruptError{
				Path:   gitdirFile,
				Field:  "gitdir",
				Reason: "missing gitdir backlink",
				Cause:  rErr,
			}
		}
		if fi, stErr := os.Stat(gitdirFile); stErr == nil && fi.IsDir() {
			return "", "", &CorruptError{
				Path:   gitdirFile,
				Field:  "gitdir",
				Reason: "gitdir backlink is a directory",
				Cause:  rErr,
			}
		}
		return "", "", &StorageFailureError{
			Path:  gitdirFile,
			Op:    "read-gitdir",
			Cause: rErr,
		}
	}
	trimmed, pErr := parseBacklinkGitDirBytes(raw, gitdirFile)
	if pErr != nil {
		return "", "", pErr
	}
	if filepath.IsAbs(trimmed) {
		gitDirLink = filepath.Clean(trimmed)
	} else {
		gitDirLink = fsio.CanonicalizeBestEffort(filepath.Join(regDir, trimmed))
	}
	if filepath.Base(gitDirLink) == ".git" {
		worktreePath = fsio.CanonicalizeBestEffort(filepath.Dir(gitDirLink))
	} else {
		worktreePath = fsio.CanonicalizeBestEffort(gitDirLink)
	}
	return gitDirLink, worktreePath, nil
}

func classifyMainReachability(worktreePath string) (unreachable bool, reason UnreachableReason) {
	fi, err := os.Stat(worktreePath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return true, UnreachableInaccessible
		}
		if fsio.IsMissingOrNotDir(err) {
			return true, UnreachableMissingTarget
		}
		return true, UnreachableInaccessible
	}
	if !fi.IsDir() {
		return true, UnreachableBacklinkMismatch
	}
	ok, aErr := checkRealUserSearchAccess(worktreePath)
	if aErr != nil || !ok {
		return true, UnreachableInaccessible
	}
	return false, UnreachableNone
}

func classifyLinkedReachability(regDir, gitDirLink, worktreePath string) (unreachable bool, reason UnreachableReason) {
	fi, err := os.Stat(worktreePath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return true, UnreachableInaccessible
		}
		if fsio.IsMissingOrNotDir(err) {
			return true, UnreachableMissingTarget
		}
		return true, UnreachableInaccessible
	}
	if !fi.IsDir() {
		return true, UnreachableBacklinkMismatch
	}
	ok, aErr := checkRealUserSearchAccess(worktreePath)
	if aErr != nil || !ok {
		return true, UnreachableInaccessible
	}

	backTarget, isDir, gfErr := ReadGitFile(gitDirLink)
	if gfErr != nil {
		if errors.Is(gfErr, os.ErrNotExist) {
			return true, UnreachableMissingTarget
		}
		if errors.Is(gfErr, ErrCorrupt) {
			return true, UnreachableBacklinkMismatch
		}
		return true, UnreachableInaccessible
	}
	if isDir {
		return true, UnreachableBacklinkMismatch
	}
	canonTarget := fsio.CanonicalizeBestEffort(backTarget)
	canonReg := fsio.CanonicalizeBestEffort(regDir)
	if canonTarget != canonReg {
		return true, UnreachableBacklinkMismatch
	}
	return false, UnreachableNone
}

func (r *Registry) resolveMainWorktreePath() (string, bool, error) {
	layout := r.Layout()
	commonDir := layout.CommonDir
	if !layout.IsLinkedWorktree() {
		if layout.WorktreeRoot != "" {
			return layout.WorktreeRoot, true, nil
		}
		if layout.Bare {
			return "", false, nil
		}
	}

	fmtOut, wtCfg, err := readRepositoryFormatAndWorktreeSettings(filepath.Join(commonDir, "config"))
	if err != nil {
		return "", false, err
	}
	if fmtOut.WorktreeConfig {
		wtCfg, err = overlayWorktreeConfigFile(filepath.Join(commonDir, "config.worktree"), wtCfg)
		if err != nil {
			return "", false, err
		}
	}
	if wtCfg.hasBare && wtCfg.bare {
		return "", false, nil
	}
	if wtCfg.hasWorktree {
		if strings.IndexByte(wtCfg.worktreePath, 0) >= 0 {
			return "", false, &InvalidRepositoryInputError{
				Path:   commonDir,
				Field:  "core.worktree",
				Value:  wtCfg.worktreePath,
				Reason: "core.worktree contains NUL byte",
			}
		}
		if filepath.IsAbs(wtCfg.worktreePath) {
			return fsio.CanonicalizeBestEffort(filepath.Clean(wtCfg.worktreePath)), true, nil
		}
		return fsio.CanonicalizeBestEffort(filepath.Join(commonDir, wtCfg.worktreePath)), true, nil
	}
	if filepath.Base(commonDir) == ".git" {
		return fsio.CanonicalizeBestEffort(filepath.Dir(commonDir)), true, nil
	}
	return "", false, nil
}

func (r *Registry) mainReferenceView() reference.Store {
	layout := r.Layout()
	if !layout.IsLinkedWorktree() {
		return r.refs
	}
	if rs, ok := reference.UnwrapAs[*ReferenceStore](r.refs); ok && rs != nil && !rs.IsLinkedWorktree() {
		return r.refs
	}
	if r.peerRefStore != nil {
		return r.peerRefStore
	}
	return r.refs
}

// CommonReferences returns the unpartitioned common-directory [reference.Store]
// view (including `<CommonDir>/HEAD` and `<CommonDir>/refs/worktree/*` even when
// r was opened from a linked worktree of a bare repository).
func (r *Registry) CommonReferences() reference.Store {
	if r == nil {
		return nil
	}
	return r.mainReferenceView()
}

func (r *Registry) linkedPrivateRefDir(id string) string {
	layout := r.Layout()
	if layout.Format.HasRefStoragePayload {
		return filepath.Join(layout.ReferenceStorageRoot(), "worktrees", id)
	}
	return filepath.Join(layout.CommonDir, "worktrees", id)
}

type missingPrivateRefStore struct {
	format object.Format
	path   string
}

func (m *missingPrivateRefStore) Format() object.Format { return m.format }

func (m *missingPrivateRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in missingPrivateRefStore.Lookup is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return reference.Value{}, err
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func (m *missingPrivateRefStore) Each(ctx context.Context, _ string, _ func(reference.Ref) error) error {
	if ctx == nil {
		panic("gitdir: nil context.Context in missingPrivateRefStore.Each is misuse")
	}
	return checkContext(ctx)
}

func (m *missingPrivateRefStore) Update(ctx context.Context, _ reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in missingPrivateRefStore.Update is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return reference.BatchResult{}, err
	}
	return reference.BatchResult{}, &reference.StorageFailureError{
		Path: m.path,
		Op:   "update-missing-private-store",
		Err:  os.ErrNotExist,
	}
}

func (r *Registry) isolatedMissingLinkedRefView(checkPath string) reference.Store {
	missing := &missingPrivateRefStore{
		format: r.objs.Format(),
		path:   checkPath,
	}
	shared := r.mainReferenceView()
	if pProv, ok := reference.UnwrapAs[partition.Provider](shared); ok && pProv != nil {
		if _, sh := pProv.Partitions(); sh != nil {
			shared = sh
		}
	}
	return partition.New(shared, partition.Options{
		Private:      missing,
		PrivateNames: pattern.Func(IsWorktreePrivatePath),
	})
}

func (r *Registry) openLinkedReferenceViewEphemeral(ctx context.Context, id string) (reference.Store, bool, func(), error) {
	noop := func() {}
	layout := r.Layout()
	if r.peerRefStore == nil {
		if layout.IsLinkedWorktree() && layout.WorktreeID == id {
			return r.refs, true, noop, nil
		}
		wtRefDir := r.linkedPrivateRefDir(id)
		return r.isolatedMissingLinkedRefView(wtRefDir), false, noop, nil
	}
	wtRefDir := r.linkedPrivateRefDir(id)
	checkPath := wtRefDir
	if r.peerRefStore.Backend() == RefBackendReftable {
		checkPath = filepath.Join(wtRefDir, "reftable")
	}
	fi, err := os.Stat(checkPath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return r.isolatedMissingLinkedRefView(checkPath), false, noop, nil
		}
		return nil, false, noop, &StorageFailureError{
			Path:  checkPath,
			Op:    "stat",
			Cause: err,
		}
	}
	if !fi.IsDir() {
		return r.isolatedMissingLinkedRefView(checkPath), false, noop, nil
	}
	if layout.IsLinkedWorktree() && layout.WorktreeID == id {
		if rs, ok := reference.UnwrapAs[*ReferenceStore](r.refs); ok && rs != nil && rs.IsLinkedWorktree() && rs.WorktreeID() == id {
			return r.refs, true, noop, nil
		}
	}
	wtStore, err := r.peerRefStore.OpenWorktree(ctx, wtRefDir, id)
	if err != nil {
		return nil, false, noop, err
	}
	wtStore.requireRegistration = true
	var once sync.Once
	return wtStore, true, func() {
		once.Do(func() {
			_ = wtStore.Close()
		})
	}, nil
}

func (r *Registry) openOrReuseLinkedReferenceView(ctx context.Context, id, regDir string) (reference.Store, bool, fsio.FileIdentity, error) {
	if err := r.checkClosed("open-linked-references"); err != nil {
		return nil, false, fsio.FileIdentity{}, err
	}
	layout := r.Layout()
	if r.peerRefStore == nil {
		if layout.IsLinkedWorktree() && layout.WorktreeID == id {
			return r.refs, true, fsio.FileIdentity{}, nil
		}
		wtRefDir := r.linkedPrivateRefDir(id)
		return r.isolatedMissingLinkedRefView(wtRefDir), false, fsio.FileIdentity{}, nil
	}
	wtRefDir := r.linkedPrivateRefDir(id)
	backend := r.peerRefStore.Backend()
	checkPath := wtRefDir
	if backend == RefBackendReftable {
		checkPath = filepath.Join(wtRefDir, "reftable")
	}
	cacheKey := id + "\x00" + regDir
	evictStaleKey := func() {
		var stale *ReferenceStore
		r.mu.Lock()
		if cr, ok := r.wtRefs[cacheKey]; ok {
			stale = cr.rs
			delete(r.wtRefs, cacheKey)
		}
		r.mu.Unlock()
		if stale != nil {
			_ = stale.Close()
		}
	}
	fi, err := os.Stat(checkPath)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			evictStaleKey()
			return r.isolatedMissingLinkedRefView(checkPath), false, fsio.FileIdentity{}, nil
		}
		return nil, false, fsio.FileIdentity{}, &StorageFailureError{
			Path:  checkPath,
			Op:    "stat",
			Cause: err,
		}
	}
	if !fi.IsDir() {
		evictStaleKey()
		return r.isolatedMissingLinkedRefView(checkPath), false, fsio.FileIdentity{}, nil
	}
	if layout.IsLinkedWorktree() && layout.WorktreeID == id {
		if rs, ok := reference.UnwrapAs[*ReferenceStore](r.refs); ok && rs != nil && rs.IsLinkedWorktree() && rs.WorktreeID() == id {
			return r.refs, true, fsio.FileIdentity{}, nil
		}
	}
	_, ident, regErr := fsio.StatWithIdentity(regDir)
	if regErr != nil {
		if fsio.IsMissingOrNotDir(regErr) {
			evictStaleKey()
		}
		return nil, false, fsio.FileIdentity{}, regErr
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, false, fsio.FileIdentity{}, r.closedError("open-linked-references")
	}
	if cached, ok := r.wtRefs[cacheKey]; ok && cached.rs != nil &&
		!cached.rs.core.isClosed() &&
		cached.rs.Backend() == backend &&
		ident.Valid() && cached.ident.SameAs(ident) {
		r.mu.Unlock()
		return cached.rs, true, ident, nil
	}
	r.mu.Unlock()

	wtStore, err := r.peerRefStore.OpenWorktree(ctx, wtRefDir, id)
	if err != nil {
		return nil, false, fsio.FileIdentity{}, err
	}
	wtStore.requireRegistration = true

	var staleRS *ReferenceStore
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = wtStore.Close()
		return nil, false, fsio.FileIdentity{}, r.closedError("open-linked-references")
	}
	if existing, ok := r.wtRefs[cacheKey]; ok && existing.rs != nil {
		if !existing.rs.core.isClosed() && existing.rs.Backend() == backend && ident.Valid() && existing.ident.SameAs(ident) {
			r.mu.Unlock()
			_ = wtStore.Close()
			return existing.rs, true, ident, nil
		}
		staleRS = existing.rs
	}
	r.wtRefs[cacheKey] = cachedRefStore{ident: ident, rs: wtStore}
	r.mu.Unlock()
	if staleRS != nil {
		_ = staleRS.Close()
	}
	return wtStore, true, ident, nil
}

func inspectHeadValue(ctx context.Context, view reference.Store) (val reference.Value, hasHead, broken bool, err error) {
	if view == nil {
		return reference.Value{}, false, false, nil
	}
	raw := reference.RawView(view)
	headName := reference.MustNewName("HEAD")
	v, lErr := raw.Lookup(ctx, headName)
	if lErr == nil {
		return v, true, false, nil
	}
	if errors.Is(lErr, reference.ErrNotExist) {
		return reference.Value{}, false, false, nil
	}
	if errors.Is(lErr, reference.ErrCorrupt) {
		return reference.Value{}, false, true, nil
	}
	return reference.Value{}, false, false, lErr
}

func (r *Registry) openOrReuseWorkspace(ctx context.Context, worktreePath string) (*wtfs.Workspace, fsio.FileIdentity, error) {
	if err := r.checkClosed("open-workspace"); err != nil {
		return nil, fsio.FileIdentity{}, err
	}
	_, ident, err := fsio.StatWithIdentity(worktreePath)
	if err != nil {
		return nil, fsio.FileIdentity{}, err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, fsio.FileIdentity{}, r.closedError("open-workspace")
	}
	if cached, ok := r.workspaces[worktreePath]; ok && cached.ws != nil && ident.Valid() && cached.ident.SameAs(ident) {
		r.mu.Unlock()
		return cached.ws, ident, nil
	}
	r.mu.Unlock()

	wsOpts := r.opts.Workspace
	if wsOpts.ExcludeTopLevelEntry == "" {
		wsOpts.ExcludeTopLevelEntry = ".git"
	}
	ws, err := wtfs.Open(ctx, worktreePath, wsOpts)
	if err != nil {
		return nil, fsio.FileIdentity{}, err
	}

	var staleWS *wtfs.Workspace
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = ws.Close()
		return nil, fsio.FileIdentity{}, r.closedError("open-workspace")
	}
	if existing, ok := r.workspaces[worktreePath]; ok && existing.ws != nil {
		if ident.Valid() && existing.ident.SameAs(ident) {
			r.mu.Unlock()
			_ = ws.Close()
			return existing.ws, ident, nil
		}
		staleWS = existing.ws
	}
	r.workspaces[worktreePath] = cachedWorkspace{ident: ident, ws: ws}
	r.mu.Unlock()
	if staleWS != nil {
		_ = staleWS.Close()
	}
	return ws, ident, nil
}

func (r *Registry) openOrReuseIndexStore(ctx context.Context, wtGitDir, wtID string) (*IndexStore, fsio.FileIdentity, error) {
	if err := r.checkClosed("open-index"); err != nil {
		return nil, fsio.FileIdentity{}, err
	}
	_, ident, err := fsio.StatWithIdentity(wtGitDir)
	if err != nil {
		return nil, fsio.FileIdentity{}, err
	}
	cacheKey := wtID + "\x00" + wtGitDir

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, fsio.FileIdentity{}, r.closedError("open-index")
	}
	if cached, ok := r.indexes[cacheKey]; ok && cached.idx != nil && ident.Valid() && cached.ident.SameAs(ident) {
		r.mu.Unlock()
		return cached.idx, ident, nil
	}
	r.mu.Unlock()

	effObjs := r.effectiveObjects()
	idxOpts := r.opts.Index
	if filepath.Clean(wtGitDir) != filepath.Clean(r.layout.GitDir) {
		idxOpts.IndexDir = ""
		idxOpts.IndexTree = nil
		idxOpts.File.FileName = ""
	}
	if idxOpts.ObjectReader == nil {
		idxOpts.ObjectReader = registryObjectReader{r: r}
	}
	idxOpts.WorktreeID = wtID
	if wtID != "" {
		idxOpts.File.CreateParents = false
		commonDir := r.layout.CommonDir
		regPath := filepath.Join(commonDir, "worktrees", wtID)
		idxOpts.regCoord = &getCommonDirCoord(commonDir).wtCoord
		idxOpts.regPath = regPath
		if idxOpts.RegistrationCheck == nil {
			idxOpts.RegistrationCheck = func(_ context.Context, id string) error {
				p := filepath.Join(commonDir, "worktrees", id)
				regInfo, stErr := os.Stat(p)
				if stErr != nil {
					if fsio.IsMissingOrNotDir(stErr) {
						return &worktree.NotRegisteredError{Name: id}
					}
					return &StorageFailureError{Path: p, Op: "stat", Cause: stErr}
				}
				if !regInfo.IsDir() {
					return &worktree.NotRegisteredError{Name: id}
				}
				removing, rmErr := hasMarkerFile(p, "removing")
				if rmErr != nil {
					return rmErr
				}
				if removing {
					return &worktree.NotRegisteredError{Name: id, Reason: "worktree removal in progress"}
				}
				return nil
			}
		}
	}

	idxStore, err := OpenIndex(ctx, wtGitDir, effObjs.Format(), idxOpts)
	if err != nil {
		return nil, fsio.FileIdentity{}, err
	}

	var staleIdx *IndexStore
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = idxStore.Close()
		return nil, fsio.FileIdentity{}, r.closedError("open-index")
	}
	if existing, ok := r.indexes[cacheKey]; ok && existing.idx != nil {
		if ident.Valid() && existing.ident.SameAs(ident) {
			r.mu.Unlock()
			_ = idxStore.Close()
			return existing.idx, ident, nil
		}
		staleIdx = existing.idx
	}
	r.indexes[cacheKey] = cachedIndexStore{ident: ident, idx: idxStore}
	r.mu.Unlock()
	if staleIdx != nil {
		staleIdx.releaseEvicted()
	}
	return idxStore, ident, nil
}

func (r *Registry) coordFor(wtID, wtGitDir string, regIdent fsio.FileIdentity) *worktree.Coordination {
	if !regIdent.Valid() {
		_, id, err := fsio.StatWithIdentity(wtGitDir)
		if err != nil || !id.Valid() {
			return worktree.NewCoordination()
		}
		regIdent = id
	}
	key := wtID + "\x00" + filepath.Clean(wtGitDir)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.coords == nil {
		r.coords = make(map[string]cachedCoord)
	}
	if existing, ok := r.coords[key]; ok && existing.coord != nil && existing.ident.SameAs(regIdent) {
		return existing.coord
	}
	c := worktree.NewCoordination()
	r.coords[key] = cachedCoord{ident: regIdent, coord: c}
	return c
}

func (r *Registry) stateSourceFor(wtGitDir string, wtRefs reference.Reader) worktree.StateStore {
	format := r.effectiveObjects().Format()
	return &worktreeDirStateSource{
		wtGitDir: wtGitDir,
		refs:     wtRefs,
		opts:     OperationStateOptions{Format: format},
		writeOpts: WritableStateTreeOptions{
			Perm: r.opts.Index.File.Perm,
		},
	}
}

func (r *Registry) buildWorktreeSession(
	ctx context.Context,
	id string,
	worktreePath string,
	wtGitDir string,
	wtRefs reference.Store,
	hasHeadSlot bool,
	locked bool,
	lockReason string,
	unreachable bool,
) (*worktree.Worktree, error) {
	wt, _, _, err := r.buildWorktreeSessionTracked(
		ctx,
		id,
		worktreePath,
		wtGitDir,
		wtRefs,
		hasHeadSlot,
		locked,
		lockReason,
		unreachable,
	)
	return wt, err
}

func (r *Registry) buildWorktreeSessionTracked(
	ctx context.Context,
	id string,
	worktreePath string,
	wtGitDir string,
	wtRefs reference.Store,
	hasHeadSlot bool,
	locked bool,
	lockReason string,
	unreachable bool,
) (*worktree.Worktree, fsio.FileIdentity, fsio.FileIdentity, error) {
	var (
		ws      worktree.Workspace
		wsIdent fsio.FileIdentity
	)
	if !unreachable && worktreePath != "" {
		openedWS, ident, wsErr := r.openOrReuseWorkspace(ctx, worktreePath)
		if wsErr != nil {
			if errors.Is(wsErr, ErrStorageFailure) || errors.Is(wsErr, context.Canceled) || errors.Is(wsErr, context.DeadlineExceeded) {
				return nil, fsio.FileIdentity{}, fsio.FileIdentity{}, wsErr
			}
			unreachable = true
		} else {
			ws = openedWS
			wsIdent = ident
		}
	}

	var (
		idx      index.Store
		regIdent fsio.FileIdentity
	)
	if openedIdx, ident, idxErr := r.openOrReuseIndexStore(ctx, wtGitDir, id); idxErr == nil {
		idx = openedIdx
		regIdent = ident
	} else if !fsio.IsMissingOrNotDir(idxErr) {
		return nil, wsIdent, fsio.FileIdentity{}, idxErr
	}

	effObjs := r.effectiveObjects()
	effRefs := wtRefs
	if repo := r.boundRepository(); repo != nil {
		if sameRefStoreValue(wtRefs, repo.RawReferences()) {
			effRefs = repo.References()
		} else {
			wrapped, wErr := repo.WrapWorktreeReferences(wtRefs)
			if wErr != nil {
				return nil, wsIdent, regIdent, wErr
			}
			effRefs = wrapped
		}
	}

	var headRef reference.Name
	if hasHeadSlot {
		headRef = reference.MustNewName("HEAD")
	}

	wt, err := worktree.OpenWithOptions(effObjs, effRefs, ws, idx, worktree.Options{
		ID:           id,
		Path:         worktreePath,
		HeadRef:      headRef,
		Locked:       locked,
		LockReason:   lockReason,
		Unreachable:  unreachable,
		State:        r.stateSourceFor(wtGitDir, effRefs),
		Coordination: r.coordFor(id, wtGitDir, regIdent),
		Ignore:       r.opts.Ignore,
		Filter:       r.opts.Filter,
	})
	return wt, wsIdent, regIdent, err
}

// CheckedOutWorktrees implements [reference.CheckedOutWorktreeSource] over r.
func (r *Registry) CheckedOutWorktrees(ctx context.Context) ([]reference.CheckedOutWorktree, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.CheckedOutWorktrees is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	mainWT, err := r.MainWorktree(ctx)
	if err != nil {
		return nil, err
	}
	linked, err := r.LinkedWorktrees(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]reference.CheckedOutWorktree, 0, 1+len(linked))
	if mainWT != nil {
		out = append(out, reference.CheckedOutWorktree{
			ID:         mainWT.ID(),
			Path:       mainWT.Path(),
			HeadRef:    mainWT.HeadRef(),
			References: mainWT.References(),
		})
	}
	for _, wt := range linked {
		if wt != nil {
			out = append(out, reference.CheckedOutWorktree{
				ID:         wt.ID(),
				Path:       wt.Path(),
				HeadRef:    wt.HeadRef(),
				References: wt.References(),
			})
		}
	}
	return out, nil
}

// MainWorktree returns the main [*worktree.Worktree] sharing the repository's
// main reference view when the common directory's effective main-worktree
// settings identify one, or `(nil, nil)` for a bare repository.
func (r *Registry) MainWorktree(ctx context.Context) (*worktree.Worktree, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.MainWorktree is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := r.checkClosed("main-worktree"); err != nil {
		return nil, err
	}
	// Coherent stamp-verified read without acquiring Level-1 `wtCoord` so callers
	// holding `index.lock` (#3) or reference coordination (#4) never invert the
	// worktree directory lock acquisition order.
	bound := r.defaultWaitBound()
	deadline := time.Now().Add(bound)
	lockPath := filepath.Join(r.layout.CommonDir, "locked")
	for {
		preLock := statRegFileStamp(lockPath)
		worktreePath, hasMain, err := r.resolveMainWorktreePath()
		if err != nil || !hasMain {
			return nil, err
		}
		locked, lockReason, err := readLockFileState(r.layout.CommonDir)
		if err != nil {
			return nil, err
		}
		postLock := statRegFileStamp(lockPath)
		if sameRegFileStamp(preLock, postLock) {
			unreachable, _ := classifyMainReachability(worktreePath)
			mainRefs := r.mainReferenceView()
			return r.buildWorktreeSession(
				ctx,
				"",
				worktreePath,
				r.layout.CommonDir,
				mainRefs,
				true,
				locked,
				lockReason,
				unreachable,
			)
		}
		if bound <= 0 || !time.Now().Before(deadline) {
			return nil, &reference.LockHeldError{
				Resource: "worktree-registry",
				Path:     r.layout.CommonDir,
			}
		}
		waitStep := min(time.Until(deadline), 2*time.Millisecond)
		t := time.NewTimer(waitStep)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func listWorktreeEntryNames(commonDir string) ([]os.DirEntry, error) {
	worktreesDir := filepath.Join(commonDir, "worktrees")
	entries, err := os.ReadDir(worktreesDir)
	if err != nil {
		if fsio.IsMissingOrNotDir(err) {
			return nil, nil
		}
		return nil, &StorageFailureError{
			Path:  worktreesDir,
			Op:    "readdir",
			Cause: err,
		}
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	return entries, nil
}

// LinkedWorktrees returns the linked worktree sessions declared under
// `<CommonDir>/worktrees/<id>/` in deterministic ID order without pruning or
// repairing unavailable entries.
func (r *Registry) LinkedWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	return r.linkedWorktreesWithHook(ctx, nil)
}

func (r *Registry) reconcileLinkedScanEviction(
	id string,
	worktreePath string,
	wsIdent fsio.FileIdentity,
	regDir string,
	regIdent fsio.FileIdentity,
	preReg regFileStamp,
	preRemoving regFileStamp,
	preGitdir regFileStamp,
	postReg regFileStamp,
	postRemoving regFileStamp,
	postGitdir regFileStamp,
	missingErr bool,
) {
	evictReg := missingErr || !sameRegDirIdentity(preReg, postReg) || preRemoving.exists || postRemoving.exists
	evictWS := evictReg
	if !evictWS && !sameRegFileStamp(preGitdir, postGitdir) && worktreePath != "" {
		if _, postWTPath, bErr := readBacklinkGitDir(regDir); bErr != nil || postWTPath != worktreePath {
			evictWS = true
		}
	}
	if evictWS || evictReg {
		r.evictWorktreeCachesFenced(id, worktreePath, evictWS, wsIdent, regDir, evictReg, regIdent)
	}
}

func (r *Registry) linkedWorktreesWithHook(
	ctx context.Context,
	onAfterSession func(attempt int, id, regDir, worktreePath string),
) ([]*worktree.Worktree, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.LinkedWorktrees is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := r.checkClosed("linked-worktrees"); err != nil {
		return nil, err
	}
	// Coherent stamp-verified read without acquiring Level-1 `wtCoord` so callers
	// holding `index.lock` (#3) or reference coordination (#4) never invert the
	// worktree directory lock acquisition order.
	bound := r.defaultWaitBound()
	deadline := time.Now().Add(bound)
	worktreesDir := filepath.Join(r.layout.CommonDir, "worktrees")

	for attempt := 0; ; attempt++ {
		preWTDir := statRegFileStamp(worktreesDir)
		entries, err := listWorktreeEntryNames(r.layout.CommonDir)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			postWTDir := statRegFileStamp(worktreesDir)
			if sameRegFileStamp(preWTDir, postWTDir) {
				return nil, nil
			}
		} else {
			out := make([]*worktree.Worktree, 0, len(entries))
			crossedPath := ""
			for _, entry := range entries {
				if err := checkContext(ctx); err != nil {
					return nil, err
				}
				id := entry.Name()
				if id == "" || strings.HasPrefix(id, ".") {
					continue
				}
				regDir := filepath.Join(r.layout.CommonDir, "worktrees", id)
				preReg := statRegFileStamp(regDir)
				preLocked := statRegFileStamp(filepath.Join(regDir, "locked"))
				preRemoving := statRegFileStamp(filepath.Join(regDir, "removing"))
				preGitdir := statRegFileStamp(filepath.Join(regDir, "gitdir"))

				fi, stErr := os.Stat(regDir)
				if stErr != nil {
					if fsio.IsMissingOrNotDir(stErr) {
						crossedPath = regDir
						break
					}
					return nil, &StorageFailureError{Path: regDir, Op: "stat", Cause: stErr}
				}
				if !fi.IsDir() {
					continue
				}

				locked, lockReason, lErr := readLockFileState(regDir)
				if lErr != nil {
					return nil, lErr
				}

				gitDirLink, worktreePath, bErr := readBacklinkGitDir(regDir)
				var unreachable bool
				if bErr != nil {
					unreachable = true
				} else {
					unreachable, _ = classifyLinkedReachability(regDir, gitDirLink, worktreePath)
				}

				wtRefs, hasPrivateRefs, refRegIdent, refErr := r.openOrReuseLinkedReferenceView(ctx, id, regDir)
				if refErr != nil {
					if fsio.IsMissingOrNotDir(refErr) {
						crossedPath = regDir
						break
					}
					return nil, refErr
				}

				postRegEarly := statRegFileStamp(regDir)
				postLockedEarly := statRegFileStamp(filepath.Join(regDir, "locked"))
				postRemovingEarly := statRegFileStamp(filepath.Join(regDir, "removing"))
				postGitdirEarly := statRegFileStamp(filepath.Join(regDir, "gitdir"))
				if !sameRegDirIdentity(preReg, postRegEarly) ||
					!sameRegFileStamp(preLocked, postLockedEarly) ||
					!sameRegFileStamp(preRemoving, postRemovingEarly) ||
					!sameRegFileStamp(preGitdir, postGitdirEarly) {
					effEarlyIdent := refRegIdent
					if !effEarlyIdent.Valid() {
						effEarlyIdent = preReg.ident
					}
					r.reconcileLinkedScanEviction(
						id,
						worktreePath,
						fsio.FileIdentity{},
						regDir,
						effEarlyIdent,
						preReg,
						preRemoving,
						preGitdir,
						postRegEarly,
						postRemovingEarly,
						postGitdirEarly,
						false,
					)
					crossedPath = regDir
					break
				}

				wt, wsIdent, sessionRegIdent, wErr := r.buildWorktreeSessionTracked(
					ctx,
					id,
					worktreePath,
					regDir,
					wtRefs,
					hasPrivateRefs,
					locked,
					lockReason,
					unreachable,
				)
				effRegIdent := sessionRegIdent
				if !effRegIdent.Valid() {
					effRegIdent = refRegIdent
				}
				if !effRegIdent.Valid() {
					effRegIdent = preReg.ident
				}
				if wErr != nil {
					postReg := statRegFileStamp(regDir)
					postRemoving := statRegFileStamp(filepath.Join(regDir, "removing"))
					postGitdir := statRegFileStamp(filepath.Join(regDir, "gitdir"))
					missingErr := fsio.IsMissingOrNotDir(wErr)
					r.reconcileLinkedScanEviction(
						id,
						worktreePath,
						wsIdent,
						regDir,
						effRegIdent,
						preReg,
						preRemoving,
						preGitdir,
						postReg,
						postRemoving,
						postGitdir,
						missingErr,
					)
					if missingErr {
						crossedPath = regDir
						break
					}
					return nil, wErr
				}

				if onAfterSession != nil {
					onAfterSession(attempt, id, regDir, worktreePath)
				}

				postReg := statRegFileStamp(regDir)
				postLocked := statRegFileStamp(filepath.Join(regDir, "locked"))
				postRemoving := statRegFileStamp(filepath.Join(regDir, "removing"))
				postGitdir := statRegFileStamp(filepath.Join(regDir, "gitdir"))
				if !sameRegDirIdentity(preReg, postReg) ||
					!sameRegFileStamp(preLocked, postLocked) ||
					!sameRegFileStamp(preRemoving, postRemoving) ||
					!sameRegFileStamp(preGitdir, postGitdir) {
					r.reconcileLinkedScanEviction(
						id,
						worktreePath,
						wsIdent,
						regDir,
						effRegIdent,
						preReg,
						preRemoving,
						preGitdir,
						postReg,
						postRemoving,
						postGitdir,
						false,
					)
					crossedPath = regDir
					break
				}
				out = append(out, wt)
			}
			postWTDir := statRegFileStamp(worktreesDir)
			if crossedPath == "" && sameRegFileStamp(preWTDir, postWTDir) {
				return out, nil
			}
			if crossedPath == "" {
				crossedPath = worktreesDir
			}
			if bound <= 0 || !time.Now().Before(deadline) {
				return nil, &reference.LockHeldError{
					Resource: "worktree-registry",
					Path:     crossedPath,
				}
			}
			waitStep := min(time.Until(deadline), 2*time.Millisecond)
			t := time.NewTimer(waitStep)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, ctx.Err()
			case <-t.C:
			}
			continue
		}

		if bound <= 0 || !time.Now().Before(deadline) {
			return nil, &reference.LockHeldError{
				Resource: "worktree-registry",
				Path:     worktreesDir,
			}
		}
		waitStep := min(time.Until(deadline), 2*time.Millisecond)
		t := time.NewTimer(waitStep)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// ListOptions configures [Registry.ListRegistrationsWithOptions].
//
// Zero-value WaitBound (`0`) performs a single immediate read attempt;
// [DefaultListOptions] supplies standard wait bounds (`time.Second`).
type ListOptions struct {
	WaitBound time.Duration
	onScan    func(attempt int)
}

// DefaultListOptions returns standard [ListOptions] (`WaitBound: time.Second`).
func DefaultListOptions() ListOptions {
	return ListOptions{
		WaitBound: time.Second,
	}
}

func (r *Registry) defaultWaitBound() time.Duration {
	if r != nil && r.opts.Index.File.WaitBound > 0 {
		return r.opts.Index.File.WaitBound
	}
	return time.Second
}

type regFileStamp struct {
	exists  bool
	ident   fsio.FileIdentity
	size    int64
	modTime time.Time
}

func statRegFileStamp(path string) regFileStamp {
	fi, id, err := fsio.LstatWithIdentity(path)
	if err != nil {
		return regFileStamp{}
	}
	return regFileStamp{
		exists:  true,
		ident:   id,
		size:    fi.Size(),
		modTime: fi.ModTime(),
	}
}

func sameRegFileStamp(a, b regFileStamp) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return a.ident.SameAs(b.ident) && a.size == b.size && a.modTime.Equal(b.modTime)
}

// sameRegDirIdentity reports whether two directory stamps refer to the same
// existing directory instance. Unlike regular registration marker files
// (`locked`, `removing`, `gitdir`), a worktree's Git directory (`regDir`) sees
// legitimate mtime and size updates from concurrent index, reference, and
// operation-state lockfiles while remaining the same registered directory.
func sameRegDirIdentity(a, b regFileStamp) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return a.ident.SameAs(b.ident)
}

// ListRegistrations enumerates the main worktree (when present) followed by
// linked registrations under `<CommonDir>/worktrees/<id>/`, combining each
// view's `HEAD`, persistent lock reason, `initializing` and `removing` markers,
// and classified reachability without pruning or repairing any registration.
func (r *Registry) ListRegistrations(ctx context.Context) ([]Registration, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.ListRegistrations is misuse")
	}
	return r.ListRegistrationsWithOptions(ctx, ListOptions{WaitBound: r.defaultWaitBound()})
}

// ListRegistrationsWithOptions enumerates worktree registrations under opts,
// retrying within `opts.WaitBound` when crossed by a cooperating registration
// change and creating zero coordination files on disk.
func (r *Registry) ListRegistrationsWithOptions(ctx context.Context, opts ListOptions) ([]Registration, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.ListRegistrationsWithOptions is misuse")
	}
	if opts.WaitBound < 0 {
		return nil, &InvalidWorktreeInputError{
			Path:   r.layout.CommonDir,
			Field:  "WaitBound",
			Value:  opts.WaitBound.String(),
			Reason: "negative WaitBound",
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := r.checkClosed("list-registrations"); err != nil {
		return nil, err
	}

	worktreesDir := filepath.Join(r.layout.CommonDir, "worktrees")
	deadline := time.Now().Add(opts.WaitBound)
	coord := getCommonDirCoord(r.layout.CommonDir)

	for attempt := 0; ; attempt++ {
		rem := time.Duration(0)
		if opts.WaitBound > 0 {
			rem = time.Until(deadline)
			if rem <= 0 && attempt > 0 {
				return nil, &reference.LockHeldError{
					Resource: "worktree-registry",
					Path:     worktreesDir,
				}
			}
			if rem < 0 {
				rem = 0
			}
		}

		readCtx, release, cErr := coord.wtCoord.acquireShared(ctx, rem, worktreesDir)
		if cErr != nil {
			return nil, cErr
		}
		regs, crossedPath, err := r.scanRegistrationsOnce(readCtx, opts.onScan, attempt)
		release()
		if err != nil {
			return nil, err
		}
		if crossedPath == "" {
			return regs, nil
		}
		if opts.WaitBound <= 0 || !time.Now().Before(deadline) {
			return nil, &reference.LockHeldError{
				Resource: "worktree-registry",
				Path:     crossedPath,
			}
		}
		waitStep := min(time.Until(deadline), 2*time.Millisecond)
		if waitStep <= 0 {
			return nil, &reference.LockHeldError{
				Resource: "worktree-registry",
				Path:     crossedPath,
			}
		}
		t := time.NewTimer(waitStep)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func (r *Registry) scanRegistrationsOnce(
	ctx context.Context,
	onScan func(attempt int),
	attempt int,
) (regs []Registration, crossedPath string, err error) {
	mainPath, hasMain, err := r.resolveMainWorktreePath()
	if err != nil {
		return nil, "", err
	}
	if hasMain {
		preLock := statRegFileStamp(filepath.Join(r.layout.CommonDir, "locked"))
		locked, lockReason, lErr := readLockFileState(r.layout.CommonDir)
		if lErr != nil {
			return nil, "", lErr
		}
		unreachable, uReason := classifyMainReachability(mainPath)
		headVal, hasHead, headBroken, hErr := inspectHeadValue(ctx, r.mainReferenceView())
		if hErr != nil {
			return nil, "", hErr
		}
		postLock := statRegFileStamp(filepath.Join(r.layout.CommonDir, "locked"))
		if !sameRegFileStamp(preLock, postLock) {
			return nil, r.layout.CommonDir, nil
		}
		regs = append(regs, Registration{
			IsMain:            true,
			GitDir:            r.layout.CommonDir,
			WorktreePath:      mainPath,
			Head:              headVal,
			HasHead:           hasHead,
			HeadBroken:        headBroken,
			Locked:            locked,
			LockReason:        lockReason,
			Initializing:      locked && isInitializingReason(lockReason),
			Unreachable:       unreachable,
			UnreachableReason: uReason,
		})
	}

	worktreesDir := filepath.Join(r.layout.CommonDir, "worktrees")
	preWorktreesDir := statRegFileStamp(worktreesDir)
	entries, err := listWorktreeEntryNames(r.layout.CommonDir)
	if err != nil {
		return nil, "", err
	}
	invokedHook := false
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return nil, "", err
		}
		id := entry.Name()
		if id == "" || strings.HasPrefix(id, ".") {
			continue
		}
		regDir := filepath.Join(r.layout.CommonDir, "worktrees", id)
		preReg := statRegFileStamp(regDir)
		if !preReg.exists {
			return nil, regDir, nil
		}
		fi, stErr := os.Stat(regDir)
		if stErr != nil {
			if fsio.IsMissingOrNotDir(stErr) {
				return nil, regDir, nil
			}
			return nil, "", &StorageFailureError{Path: regDir, Op: "stat", Cause: stErr}
		}
		if !fi.IsDir() {
			continue
		}

		preLocked := statRegFileStamp(filepath.Join(regDir, "locked"))
		preRemoving := statRegFileStamp(filepath.Join(regDir, "removing"))
		preGitdir := statRegFileStamp(filepath.Join(regDir, "gitdir"))
		if onScan != nil && !invokedHook {
			invokedHook = true
			onScan(attempt)
		}

		locked, lockReason, lErr := readLockFileState(regDir)
		if lErr != nil {
			return nil, "", lErr
		}
		removing, rmErr := hasMarkerFile(regDir, "removing")
		if rmErr != nil {
			return nil, "", rmErr
		}

		gitDirLink, worktreePath, bErr := readBacklinkGitDir(regDir)
		var (
			unreachable bool
			uReason     UnreachableReason
		)
		if bErr != nil {
			unreachable = true
			if errors.Is(bErr, os.ErrPermission) {
				uReason = UnreachableInaccessible
			} else {
				uReason = UnreachableInvalidRegistration
			}
		} else {
			unreachable, uReason = classifyLinkedReachability(regDir, gitDirLink, worktreePath)
		}

		var (
			headVal    reference.Value
			hasHead    bool
			headBroken bool
		)
		wtRefs, hasPrivateRefs, closeWTRefs, refErr := r.openLinkedReferenceViewEphemeral(ctx, id)
		if refErr != nil {
			if fsio.IsMissingOrNotDir(refErr) {
				return nil, regDir, nil
			}
			return nil, "", refErr
		}
		if hasPrivateRefs {
			var hErr error
			headVal, hasHead, headBroken, hErr = inspectHeadValue(ctx, wtRefs)
			closeWTRefs()
			if hErr != nil {
				if fsio.IsMissingOrNotDir(hErr) {
					return nil, regDir, nil
				}
				return nil, "", hErr
			}
		} else {
			closeWTRefs()
		}

		postReg := statRegFileStamp(regDir)
		postLocked := statRegFileStamp(filepath.Join(regDir, "locked"))
		postRemoving := statRegFileStamp(filepath.Join(regDir, "removing"))
		postGitdir := statRegFileStamp(filepath.Join(regDir, "gitdir"))
		if !sameRegDirIdentity(preReg, postReg) ||
			!sameRegFileStamp(preLocked, postLocked) ||
			!sameRegFileStamp(preRemoving, postRemoving) ||
			!sameRegFileStamp(preGitdir, postGitdir) {
			return nil, regDir, nil
		}

		regs = append(regs, Registration{
			ID:                id,
			IsMain:            false,
			GitDir:            regDir,
			WorktreePath:      worktreePath,
			GitDirLink:        gitDirLink,
			Head:              headVal,
			HasHead:           hasHead,
			HeadBroken:        headBroken,
			Locked:            locked,
			LockReason:        lockReason,
			Initializing:      locked && isInitializingReason(lockReason),
			Removing:          removing,
			Unreachable:       unreachable,
			UnreachableReason: uReason,
		})
	}

	if onScan != nil && !invokedHook {
		onScan(attempt)
	}
	postWorktreesDir := statRegFileStamp(worktreesDir)
	if !sameRegFileStamp(preWorktreesDir, postWorktreesDir) {
		return nil, worktreesDir, nil
	}
	postEntries, err := listWorktreeEntryNames(r.layout.CommonDir)
	if err != nil {
		return nil, "", err
	}
	if len(postEntries) != len(entries) {
		return nil, filepath.Join(r.layout.CommonDir, "worktrees"), nil
	}
	for i := range entries {
		if entries[i].Name() != postEntries[i].Name() {
			return nil, filepath.Join(r.layout.CommonDir, "worktrees", postEntries[i].Name()), nil
		}
	}
	return regs, "", nil
}

// MaxPruneCutoff returns the unbounded upper cutoff timestamp corresponding to
// native `git worktree prune` without `--expire`.
func MaxPruneCutoff() time.Time {
	return worktree.PruneCutoffInfinity()
}

// Prune retention reasons re-exported as [worktree.PruneRetainKind] values.
const (
	PruneRetainReachable       worktree.PruneRetainKind = worktree.PruneKeepReachable
	PruneRetainLocked          worktree.PruneRetainKind = worktree.PruneKeepLocked
	PruneRetainNewerThanCutoff worktree.PruneRetainKind = worktree.PruneKeepNewerThanCutoff
	PruneRetainUnreadable      worktree.PruneRetainKind = worktree.PruneKeepUnreadable
)

// EligibleWorktree describes a linked worktree registration eligible for
// pruning.
type EligibleWorktree struct {
	ID           string
	RegDir       string
	GitDirLink   string
	WorktreePath string
	HasIndex     bool
	IndexModTime time.Time
}

// RetainedWorktree describes a linked worktree registration retained during
// [Registry.InquirePrune] or [Registry.Prune].
type RetainedWorktree struct {
	ID           string
	RegDir       string
	GitDirLink   string
	WorktreePath string
	Reason       worktree.PruneRetainKind
	LockReason   string
	HasIndex     bool
	IndexModTime time.Time
	Err          error
}

// NativePruneCandidate describes an entry under `<CommonDir>/worktrees/` that
// native `git worktree prune` would select, retaining any underlying read error
// as evidence rather than execution permission.
type NativePruneCandidate struct {
	ID     string
	RegDir string
	Reason string
	Err    error
}

// PruneInquiry reports read-only worktree prune observations across
// `<CommonDir>/worktrees/`.
type PruneInquiry struct {
	Eligible         []EligibleWorktree
	Retained         []RetainedWorktree
	NativeCandidates []NativePruneCandidate
}

func evaluateNativePruneEntry(id, regDir string, cutoff time.Time) (NativePruneCandidate, bool) {
	fi, err := os.Stat(regDir)
	if err != nil {
		return NativePruneCandidate{
			ID:     id,
			RegDir: regDir,
			Reason: "not a valid directory",
			Err:    err,
		}, true
	}
	if !fi.IsDir() {
		return NativePruneCandidate{
			ID:     id,
			RegDir: regDir,
			Reason: "not a valid directory",
		}, true
	}

	lockedPath := filepath.Join(regDir, "locked")
	if _, lErr := os.Lstat(lockedPath); lErr == nil {
		return NativePruneCandidate{}, false
	}

	gitdirFile := filepath.Join(regDir, "gitdir")
	gdInfo, gdStatErr := os.Stat(gitdirFile)
	if gdStatErr != nil {
		var evErr error
		if !fsio.IsMissingOrNotDir(gdStatErr) {
			evErr = gdStatErr
		}
		return NativePruneCandidate{
			ID:     id,
			RegDir: regDir,
			Reason: "gitdir file does not exist",
			Err:    evErr,
		}, true
	}
	if gdInfo.IsDir() {
		return NativePruneCandidate{
			ID:     id,
			RegDir: regDir,
			Reason: "unable to read gitdir file",
			Err:    &os.PathError{Op: "read", Path: gitdirFile, Err: errors.New("is a directory")},
		}, true
	}

	_, raw, rErr := fsio.ReadNonDir(gitdirFile)
	if rErr != nil {
		return NativePruneCandidate{
			ID:     id,
			RegDir: regDir,
			Reason: "unable to read gitdir file",
			Err:    rErr,
		}, true
	}
	trimmed, pErr := parseBacklinkGitDirBytes(raw, gitdirFile)
	if pErr != nil {
		return NativePruneCandidate{
			ID:     id,
			RegDir: regDir,
			Reason: "invalid gitdir file",
		}, true
	}

	var dotgit string
	if filepath.IsAbs(trimmed) {
		dotgit = filepath.Clean(trimmed)
	} else {
		dotgit = fsio.CanonicalizeBestEffort(filepath.Join(regDir, trimmed))
	}

	if _, targetErr := os.Lstat(dotgit); targetErr != nil {
		indexPath := filepath.Join(regDir, "index")
		idxInfo, idxErr := os.Stat(indexPath)
		if idxErr != nil {
			var evErr error
			if !fsio.IsMissingOrNotDir(idxErr) {
				evErr = idxErr
			}
			return NativePruneCandidate{
				ID:     id,
				RegDir: regDir,
				Reason: "gitdir file points to non-existent location",
				Err:    evErr,
			}, true
		}
		if !idxInfo.ModTime().After(cutoff) {
			return NativePruneCandidate{
				ID:     id,
				RegDir: regDir,
				Reason: "gitdir file points to non-existent location",
			}, true
		}
	}
	return NativePruneCandidate{}, false
}

// InquirePrune inspects `<CommonDir>/worktrees/<id>/` against cutoff without
// creating locks, modifying timestamps, or deleting any files.
func (r *Registry) InquirePrune(ctx context.Context, cutoff time.Time) (PruneInquiry, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in Registry.InquirePrune is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return PruneInquiry{}, err
	}
	if err := r.checkClosed("inquire-prune"); err != nil {
		return PruneInquiry{}, err
	}
	cutoff = worktree.NormalizePruneCutoff(cutoff)
	entries, err := listWorktreeEntryNames(r.layout.CommonDir)
	if err != nil {
		return PruneInquiry{}, err
	}

	var out PruneInquiry
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return PruneInquiry{}, err
		}
		id := entry.Name()
		if id == "" || id == "." || id == ".." {
			continue
		}
		regDir := filepath.Join(r.layout.CommonDir, "worktrees", id)

		if natCand, ok := evaluateNativePruneEntry(id, regDir, cutoff); ok {
			out.NativeCandidates = append(out.NativeCandidates, natCand)
		}

		regInfo, stErr := os.Lstat(regDir)
		if stErr != nil {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:     id,
				RegDir: regDir,
				Reason: PruneRetainUnreadable,
				Err:    stErr,
			})
			continue
		}
		if !regInfo.IsDir() {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:     id,
				RegDir: regDir,
				Reason: PruneRetainUnreadable,
				Err: &CorruptError{
					Path:   regDir,
					Field:  "worktree",
					Reason: "registration entry is not a directory",
				},
			})
			continue
		}

		locked, lockReason, lErr := readLockFileState(regDir)
		if lErr != nil {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:     id,
				RegDir: regDir,
				Reason: PruneRetainUnreadable,
				Err:    lErr,
			})
			continue
		}
		if locked {
			gitDirLink, worktreePath, _ := readBacklinkGitDir(regDir)
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gitDirLink,
				WorktreePath: worktreePath,
				Reason:       PruneRetainLocked,
				LockReason:   lockReason,
			})
			continue
		}

		gitDirLink, worktreePath, bErr := readBacklinkGitDir(regDir)
		if bErr != nil {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:     id,
				RegDir: regDir,
				Reason: PruneRetainUnreadable,
				Err:    bErr,
			})
			continue
		}

		// Both the gitdir target AND the worktree storage root must be definitely
		// missing.
		_, linkErr := os.Lstat(gitDirLink)
		if linkErr == nil {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gitDirLink,
				WorktreePath: worktreePath,
				Reason:       PruneRetainReachable,
			})
			continue
		}
		if !fsio.IsMissingOrNotDir(linkErr) {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gitDirLink,
				WorktreePath: worktreePath,
				Reason:       PruneRetainUnreadable,
				Err:          linkErr,
			})
			continue
		}

		_, wtErr := os.Lstat(worktreePath)
		if wtErr == nil {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gitDirLink,
				WorktreePath: worktreePath,
				Reason:       PruneRetainReachable,
			})
			continue
		}
		if !fsio.IsMissingOrNotDir(wtErr) {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gitDirLink,
				WorktreePath: worktreePath,
				Reason:       PruneRetainUnreadable,
				Err:          wtErr,
			})
			continue
		}

		indexPath := filepath.Join(regDir, "index")
		idxInfo, idxErr := os.Stat(indexPath)
		if idxErr != nil {
			if fsio.IsMissingOrNotDir(idxErr) {
				out.Eligible = append(out.Eligible, EligibleWorktree{
					ID:           id,
					RegDir:       regDir,
					GitDirLink:   gitDirLink,
					WorktreePath: worktreePath,
					HasIndex:     false,
				})
				continue
			}
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gitDirLink,
				WorktreePath: worktreePath,
				Reason:       PruneRetainUnreadable,
				Err:          idxErr,
			})
			continue
		}

		modTime := idxInfo.ModTime()
		if modTime.After(cutoff) {
			out.Retained = append(out.Retained, RetainedWorktree{
				ID:           id,
				RegDir:       regDir,
				GitDirLink:   gitDirLink,
				WorktreePath: worktreePath,
				Reason:       PruneRetainNewerThanCutoff,
				HasIndex:     true,
				IndexModTime: modTime,
			})
			continue
		}
		out.Eligible = append(out.Eligible, EligibleWorktree{
			ID:           id,
			RegDir:       regDir,
			GitDirLink:   gitDirLink,
			WorktreePath: worktreePath,
			HasIndex:     true,
			IndexModTime: modTime,
		})
	}
	return out, nil
}
