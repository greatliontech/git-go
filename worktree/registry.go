package worktree

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Target identifies a registered worktree in a repository's worktree registry
// by explicit main-worktree selection, linked registration ID, or registered
// worktree storage path.
type Target struct {
	Main bool
	ID   string
	Path string
}

// MainTarget returns a [Target] selecting the repository's main worktree.
func MainTarget() Target {
	return Target{Main: true}
}

// TargetID returns a [Target] selecting the linked registration with id.
func TargetID(id string) Target {
	return Target{ID: id}
}

// TargetPath returns a [Target] selecting the registration rooted at path.
func TargetPath(path string) Target {
	return Target{Path: path}
}

// IsZero reports whether t names neither the main worktree, an ID, nor a path.
func (t Target) IsZero() bool {
	return !t.Main && t.ID == "" && t.Path == ""
}

// HasContradiction reports whether t combines mutually exclusive selectors
// (Main together with ID, Main together with Path, or both ID and Path).
func (t Target) HasContradiction() bool {
	count := 0
	if t.Main {
		count++
	}
	if t.ID != "" {
		count++
	}
	if t.Path != "" {
		count++
	}
	return count > 1
}

// Label returns a diagnostic label describing t for error reporting.
func (t Target) Label() string {
	switch {
	case t.ID != "":
		return t.ID
	case t.Path != "":
		return t.Path
	case t.Main:
		return "main"
	default:
		return ""
	}
}

// RegistrationInfo describes one main or linked worktree registration yielded
// by listing a worktree registry.
type RegistrationInfo struct {
	ID           string
	IsMain       bool
	Path         string
	Head         reference.Value
	HasHead      bool
	HeadBroken   bool
	Locked       bool
	LockReason   string
	Initializing bool
	Removing     bool
	Reachable    bool
}

// AddWorktreeOptions configures adding a linked worktree to a worktree registry
// using plain scalar values.
//
// Exactly one of Branch (symbolic HEAD) or Commit (detached HEAD) must be set.
// Zero-value scalar fields carry literal false/empty semantics;
// [DefaultAddWorktreeOptions] returns zero-value defaults.
type AddWorktreeOptions struct {
	Path            string
	ID              string
	Branch          reference.Name
	Commit          object.ID
	AllowCheckedOut bool
	Lock            bool
	LockReason      string
}

// DefaultAddWorktreeOptions returns standard [AddWorktreeOptions].
func DefaultAddWorktreeOptions() AddWorktreeOptions {
	return AddWorktreeOptions{}
}

// RemoveWorktreeOptions configures removing a registered linked worktree.
//
// Zero-value Force refuses discarding uncommitted workspace files, staged
// changes, or an operation in progress with [ErrWouldLoseWork].
type RemoveWorktreeOptions struct {
	Force bool
}

// DefaultRemoveWorktreeOptions returns standard [RemoveWorktreeOptions]
// (`Force: false`).
func DefaultRemoveWorktreeOptions() RemoveWorktreeOptions {
	return RemoveWorktreeOptions{}
}

// PruneRetainKind classifies why pruning left a registration in place.
type PruneRetainKind string

const (
	// PruneKeepReachable indicates the worktree's storage is still reachable.
	PruneKeepReachable PruneRetainKind = "reachable"
	// PruneKeepLocked indicates the registration is locked.
	PruneKeepLocked PruneRetainKind = "locked"
	// PruneKeepNewerThanCutoff indicates the registration's index mtime is newer than cutoff.
	PruneKeepNewerThanCutoff PruneRetainKind = "newer-than-cutoff"
	// PruneKeepUnreadable indicates registration links or root records could not be decoded.
	PruneKeepUnreadable PruneRetainKind = "unreadable"
)

// PrunedWorktree describes a registration removed by pruning.
type PrunedWorktree struct {
	ID   string
	Path string
}

// RetainedWorktreeInfo describes a registration left in place by pruning.
type RetainedWorktreeInfo struct {
	ID         string
	Path       string
	Reason     PruneRetainKind
	LockReason string
	Err        error
}

// PruneResult reports registrations withdrawn and retained by pruning.
type PruneResult struct {
	Withdrawn   []PrunedWorktree
	Retained    []RetainedWorktreeInfo
	Failed      []string
	Unattempted []string
}

// PruneCutoffInfinity returns the unbounded worktree prune cutoff instant
// corresponding to pruning without an `--expire` age restriction.
func PruneCutoffInfinity() time.Time {
	return time.Unix(1<<62, 999_999_999).UTC()
}

// NormalizePruneCutoff maps Go's zero [time.Time] (`0001-01-01T00:00:00Z`) to
// Unix epoch zero (`1970-01-01T00:00:00Z`) so zero cutoff admits absent indexes
// and indexes dated no later than epoch zero.
func NormalizePruneCutoff(cutoff time.Time) time.Time {
	if cutoff.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return cutoff
}

// RelocationBoundary declares how a non-directory [StorageProvider] relocates
// worktree storage and publishes its updated registration location.
type RelocationBoundary uint8

const (
	// RelocationAtomic indicates storage relocation and registration location
	// publication occur together in one atomic step via [AtomicStorageRelocator].
	RelocationAtomic RelocationBoundary = iota
	// RelocationPhased indicates storage relocation and registration location
	// publication execute in two ordered phases via [PhasedStorageRelocator].
	RelocationPhased
)

// Valid reports whether b is a defined [RelocationBoundary].
func (b RelocationBoundary) Valid() bool {
	return b == RelocationAtomic || b == RelocationPhased
}

// String returns the canonical name of b.
func (b RelocationBoundary) String() string {
	switch b {
	case RelocationAtomic:
		return "atomic"
	case RelocationPhased:
		return "phased"
	default:
		return "unknown"
	}
}

// ProviderParts bundles the storage-backed parts allocated by a non-directory
// [StorageProvider] for a linked worktree without inventing `.git` link files.
type ProviderParts struct {
	Workspace   Workspace
	IndexStore  index.Store
	PrivateRefs reference.Store
	State       StateSource
}

// StorageProvider supplies storage allocation, reachability checks, and removal
// for non-directory worktrees without `.git` link files; relocation is supplied
// by implementing either [AtomicStorageRelocator] or [PhasedStorageRelocator].
type StorageProvider interface {
	// HasOccupiedPath reports whether path already holds non-empty storage
	// outside the registry's own listings.
	HasOccupiedPath(ctx context.Context, path string) (bool, error)
	// Reachable reports whether the worktree storage at path can be reached.
	Reachable(ctx context.Context, id, path string) (bool, error)
	// CreateLinked allocates empty workspace, index, private-reference, and
	// optional state parts for a newly claimed linked worktree without writing
	// working files.
	CreateLinked(ctx context.Context, id, path string, format object.Format) (ProviderParts, error)
	// RemoveLinked deletes the workspace, index, operation state, and private
	// reference storage owned by id at path.
	RemoveLinked(ctx context.Context, id, path string) ([]string, error)
}

// AtomicStorageRelocator is implemented by a [StorageProvider] whose storage
// relocation and location publication occur together in one atomic step
// ([RelocationAtomic]).
type AtomicStorageRelocator interface {
	RelocateAndPublish(ctx context.Context, id, oldPath, newPath string) (Workspace, error)
}

// PhasedStorageRelocator is implemented by a [StorageProvider] whose storage
// relocation and location publication execute in two ordered phases with
// recoverable location data ([RelocationPhased]).
type PhasedStorageRelocator interface {
	RelocateStorage(ctx context.Context, id, oldPath, newPath string) (Workspace, error)
	PublishLocation(ctx context.Context, id, oldPath, newPath string) error
}

// RelocationBoundaryOf inspects p and returns its single unambiguous
// [RelocationBoundary] (`(RelocationAtomic, true)` when p implements
// [AtomicStorageRelocator] only, `(RelocationPhased, true)` when p implements
// [PhasedStorageRelocator] only, and `(0, false)` when p is nil, implements
// neither, or implements both ambiguously).
func RelocationBoundaryOf(p StorageProvider) (RelocationBoundary, bool) {
	if p == nil {
		return 0, false
	}
	_, isAtomic := p.(AtomicStorageRelocator)
	_, isPhased := p.(PhasedStorageRelocator)
	switch {
	case isAtomic && !isPhased:
		return RelocationAtomic, true
	case isPhased && !isAtomic:
		return RelocationPhased, true
	default:
		return 0, false
	}
}

// CheckWouldLoseWork inspects wt's active operation state, baseline HEAD vs
// index entries, and (when wt.Reachable and wt.Workspace != nil) workspace
// files (including untracked and ignored entries), returning
// [*WouldLoseWorkError] if removing wt without force would discard work, or
// propagating any underlying HEAD, index, workspace, or operation-state read
// failure.
func CheckWouldLoseWork(ctx context.Context, wt *Worktree) error {
	if ctx == nil {
		panic("worktree: nil context.Context in CheckWouldLoseWork is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if wt == nil {
		return &InvalidOptionsError{
			Option: "Worktree",
			Reason: "nil Worktree",
		}
	}

	opSum, err := wt.OperationState(ctx)
	if err != nil {
		return err
	}
	var activeOp OperationKind
	if len(opSum.Kinds) > 0 {
		activeOp = opSum.Kinds[0]
	}

	if wt.Reachable() && wt.Workspace() != nil {
		st, sErr := wt.Status(ctx, StatusOptions{
			Untracked:             UntrackedAll,
			Ignored:               IgnoredMatching,
			UseStatCache:          false,
			HonorEntryFlags:       true,
			VerifyExcludedEntries: true,
		})
		if sErr != nil {
			return sErr
		}
		hasStaged := len(st.Staged) > 0 || len(st.Conflicts) > 0
		var paths []string
		seen := make(map[string]struct{})
		addPath := func(p string) {
			if p == "" {
				return
			}
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				paths = append(paths, p)
			}
		}
		for _, ch := range st.Staged {
			addPath(ch.Path)
		}
		for _, cf := range st.Conflicts {
			addPath(cf.Path)
		}
		for _, ch := range st.Unstaged {
			if ch.IntentToAdd {
				hasStaged = true
				addPath(ch.Path)
				continue
			}
			if ch.Status == diff.StatusDeleted {
				continue
			}
			addPath(ch.Path)
		}
		for _, ur := range st.Untracked {
			addPath(ur.Path)
		}
		for _, ig := range st.Ignored {
			addPath(ig.Path)
		}
		slices.Sort(paths)
		if len(paths) > 0 || hasStaged || activeOp != "" {
			return &WouldLoseWorkError{
				Paths:            paths,
				HasStagedChanges: hasStaged,
				Operation:        activeOp,
			}
		}
		return nil
	}

	// Workspace is unavailable: check HEAD vs index and operation state without
	// requiring working files.
	_, _, _, _, headTree, err := wt.resolveHeadState(ctx)
	if err != nil {
		return err
	}
	idx, err := wt.Index(ctx)
	if err != nil {
		return err
	}

	var (
		hasStaged bool
		paths     []string
		seen      = make(map[string]struct{})
	)
	addPath := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			paths = append(paths, p)
		}
	}

	var headFlat []StagedEntryView
	if headTree != nil {
		if err := collectFlatTreeEntries(ctx, wt.objs, headTree, "", nil, &headFlat); err != nil {
			return err
		}
	}
	headMap := make(map[string]StagedEntryView, len(headFlat))
	for _, he := range headFlat {
		headMap[he.Path] = he
	}

	allEntries := idx.Entries()
	stage0Seen := make(map[string]struct{}, len(allEntries))
	for _, ie := range allEntries {
		if ie.Stage != index.StageMerged {
			hasStaged = true
			addPath(ie.Path)
			continue
		}
		stage0Seen[ie.Path] = struct{}{}
		if ie.Flags.IntentToAdd {
			hasStaged = true
			addPath(ie.Path)
			continue
		}
		he, ok := headMap[ie.Path]
		if !ok || he.Mode != ie.Mode || he.ID != ie.ID {
			hasStaged = true
			addPath(ie.Path)
		}
	}
	for p := range headMap {
		if _, ok := stage0Seen[p]; !ok {
			hasStaged = true
			addPath(p)
		}
	}

	slices.Sort(paths)
	if hasStaged || activeOp != "" {
		return &WouldLoseWorkError{
			Paths:            paths,
			HasStagedChanges: hasStaged,
			Operation:        activeOp,
		}
	}
	return nil
}

// ValidateRegistrationID reports whether id is a single safe worktree
// registration identifier component (non-empty, neither "." nor "..", not
// beginning with ".", and containing no '/', '\\' path separator or NUL byte).
func ValidateRegistrationID(id string) bool {
	if id == "" || id == "." || id == ".." || strings.HasPrefix(id, ".") {
		return false
	}
	for i := 0; i < len(id); i++ {
		switch id[i] {
		case 0, '/', '\\':
			return false
		}
	}
	return true
}

// SanitizeWorktreeID transforms a path basename into a valid worktree
// registration identifier using reference-component character sanitization:
// replacing control bytes (<= 0x20, 0x7f) and ':', '?', '[', '\\', '^', '~',
// '*' with '-', replacing '{' immediately following '@' with '-', collapsing
// consecutive '.' runs to a single '.', replacing a leading '.' or standalone
// "@" with '-', and stripping trailing ".lock" suffixes repeatedly.
func SanitizeWorktreeID(name string) string {
	trimmed := strings.TrimRight(name, "/")
	if slash := strings.LastIndexByte(trimmed, '/'); slash >= 0 {
		trimmed = trimmed[slash+1:]
	}
	if trimmed == "" || trimmed == "@" {
		return "-"
	}

	buf := make([]byte, 0, len(trimmed))
	var last byte
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if ch == 0 || ch == '/' {
			buf = append(buf, '-')
			last = ch
			continue
		}
		switch {
		case ch == '.':
			if last != '.' {
				buf = append(buf, '.')
			}
		case ch == '{' && last == '@':
			buf = append(buf, '-')
		case ch <= ' ' || ch == 0x7f || ch == ':' || ch == '?' || ch == '[' || ch == '\\' || ch == '^' || ch == '~' || ch == '*':
			buf = append(buf, '-')
		default:
			buf = append(buf, ch)
		}
		last = ch
	}

	if len(buf) == 0 {
		return "-"
	}
	if trimmed[0] == '.' {
		buf[0] = '-'
	}
	out := string(buf)
	if strings.HasSuffix(trimmed, ".lock") {
		for strings.HasSuffix(out, ".lock") {
			out = strings.TrimSuffix(out, ".lock")
		}
	}
	if out == "" || out == "." || out == ".." || strings.HasPrefix(out, ".") {
		return "-"
	}
	return out
}
