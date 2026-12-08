package worktree

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// OperationKind identifies an active multi-step worktree operation (for example
// merge, rebase, cherry-pick, revert, patch application, bisect, notes-merge,
// or stash-apply). It is an open string type so native state-file codecs and
// custom caller workflows plug in without coupling [Worktree] to
// storage-specific state formats.
type OperationKind string

const (
	// OpMerge identifies an active merge operation.
	OpMerge OperationKind = OperationKind(statefiles.KindMerge)
	// OpRebase identifies an active merge-backend or apply-backend rebase.
	OpRebase OperationKind = OperationKind(statefiles.KindRebase)
	// OpCherryPick identifies an active cherry-pick step or sequence.
	OpCherryPick OperationKind = OperationKind(statefiles.KindCherryPick)
	// OpRevert identifies an active revert step or sequence.
	OpRevert OperationKind = OperationKind(statefiles.KindRevert)
	// OpAM identifies an active patch-mail series (`am`) operation.
	OpAM OperationKind = OperationKind(statefiles.KindAM)
	// OpBisect identifies an active bisection session.
	OpBisect OperationKind = OperationKind(statefiles.KindBisect)
	// OpNotesMerge identifies an active conflicted notes merge.
	OpNotesMerge OperationKind = OperationKind(statefiles.KindNotesMerge)
	// OpStashApply identifies an active in-memory conflicted stash application
	// frame.
	OpStashApply OperationKind = "stash-apply"
)

// OperationSummary is the mechanism-neutral projection of a worktree's active
// operation state consumed by [Worktree] and repository coordination.
type OperationSummary struct {
	Kinds             []OperationKind
	BlocksCheckout    bool
	ProtectedRefs     []reference.Name
	ReachabilityRoots []object.ID
	Native            *statefiles.State
}

// InProgress reports whether at least one operation is active in s.
func (s OperationSummary) InProgress() bool {
	return len(s.Kinds) > 0
}

// Clone returns a deep copy of s with independent slice backing arrays and
// cloned [statefiles.State] details.
func (s OperationSummary) Clone() OperationSummary {
	return OperationSummary{
		Kinds:             slices.Clone(s.Kinds),
		BlocksCheckout:    s.BlocksCheckout,
		ProtectedRefs:     slices.Clone(s.ProtectedRefs),
		ReachabilityRoots: slices.Clone(s.ReachabilityRoots),
		Native:            s.Native.Clone(),
	}
}

// StateSource reads the current [OperationSummary] of a worktree.
type StateSource interface {
	ReadState(ctx context.Context) (OperationSummary, error)
}

// StateStore reads and updates a worktree's active operation state through
// native state-file records without requiring an OS filesystem path.
type StateStore interface {
	StateSource
	statefiles.WritableStateTreeOpener
}

// StateSourceFunc adapts an ordinary function to [StateSource]. A nil
// StateSourceFunc reports no operation in progress.
type StateSourceFunc func(ctx context.Context) (OperationSummary, error)

// ReadState invokes f(ctx) and returns a defensive clone of the resulting
// [OperationSummary], or a zero summary when f is nil.
func (f StateSourceFunc) ReadState(ctx context.Context) (OperationSummary, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in StateSourceFunc.ReadState is misuse")
	}
	if err := ctx.Err(); err != nil {
		return OperationSummary{}, err
	}
	if f == nil {
		return OperationSummary{}, nil
	}
	st, err := f(ctx)
	if err != nil {
		return OperationSummary{}, err
	}
	return st.Clone(), nil
}

// MemStateSource is a concurrency-safe read-only in-memory [StateSource] for
// projecting an [OperationSummary] without writable state-file persistence.
type MemStateSource struct {
	mu    sync.RWMutex
	state OperationSummary
}

var _ StateSource = (*MemStateSource)(nil)

// NewMemStateSource constructs a [MemStateSource] initialized with a defensive
// copy of initial.
func NewMemStateSource(initial OperationSummary) *MemStateSource {
	return &MemStateSource{state: initial.Clone()}
}

// ReadState returns a defensive copy of the current [OperationSummary].
func (m *MemStateSource) ReadState(ctx context.Context) (OperationSummary, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in MemStateSource.ReadState is misuse")
	}
	if err := ctx.Err(); err != nil {
		return OperationSummary{}, err
	}
	m.mu.RLock()
	st := m.state.Clone()
	m.mu.RUnlock()
	return st, nil
}

// SetState atomically replaces the stored [OperationSummary] with a defensive
// copy of next.
func (m *MemStateSource) SetState(next OperationSummary) {
	m.mu.Lock()
	m.state = next.Clone()
	m.mu.Unlock()
}

// MemStateStore is a concurrency-safe in-memory [StateStore] backed by an
// in-memory [statefiles.WritableStateTree] for virtual, standalone, and
// [TreeWorkspace]-backed worktrees.
//
// Its zero value is an empty, ready-to-use store.
type MemStateStore struct {
	tree memWritableStateTree
}

var _ StateStore = (*MemStateStore)(nil)

// NewMemStateStore constructs an empty in-memory [MemStateStore]. When bound
// to a [Worktree] or [github.com/greatliontech/git-go/repository.ProviderRegistry], authoritative per-worktree references
// and object format are supplied from that owner's single source of truth via
// [ReadStateSource].
func NewMemStateStore() *MemStateStore {
	return &MemStateStore{}
}

// ReadState decodes the current [OperationSummary] stored in m's in-memory
// state tree.
func (m *MemStateStore) ReadState(ctx context.Context) (OperationSummary, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in MemStateStore.ReadState is misuse")
	}
	if err := ctx.Err(); err != nil {
		return OperationSummary{}, err
	}
	if m == nil {
		return OperationSummary{}, &object.CapabilityUnavailableError{
			Capability: "worktree.StateStore",
			Subject:    "worktree.MemStateStore",
		}
	}
	if !m.tree.hasAnyFiles() {
		return OperationSummary{}, nil
	}
	return ReadNativeSummary(ctx, &m.tree, nil, object.FormatUnset)
}

// ReadStateSource reads an [OperationSummary] from src, combining src's
// writable state tree with the caller's authoritative refs and format when src
// implements [statefiles.WritableStateTreeOpener], and delegating to
// [StateSource.ReadState] otherwise.
func ReadStateSource(ctx context.Context, src StateSource, refs reference.Reader, format object.Format) (OperationSummary, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in ReadStateSource is misuse")
	}
	if err := ctx.Err(); err != nil {
		return OperationSummary{}, err
	}
	if src == nil {
		return OperationSummary{}, nil
	}
	if opener, ok := src.(statefiles.WritableStateTreeOpener); ok {
		tree, closer, err := opener.OpenWritableStateTree(ctx)
		if err != nil {
			if errors.Is(err, statefiles.ErrNoEntry) {
				return ReadNativeSummary(ctx, &memWritableStateTree{}, refs, format)
			}
			return OperationSummary{}, translateNativeStateReadErr(err)
		}
		if closer != nil {
			defer func() { _ = closer.Close() }()
		}
		return ReadNativeSummary(ctx, tree, refs, format)
	}
	return src.ReadState(ctx)
}

// OpenWritableStateTree returns m's concurrency-safe in-memory
// [statefiles.WritableStateTree].
func (m *MemStateStore) OpenWritableStateTree(ctx context.Context) (statefiles.WritableStateTree, io.Closer, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in MemStateStore.OpenWritableStateTree is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if m == nil {
		return nil, nil, &object.CapabilityUnavailableError{
			Capability: "worktree.StateStore",
			Subject:    "worktree.MemStateStore",
		}
	}
	return &m.tree, nopCloser{}, nil
}

// Coordination holds the in-process operation exclusion and transient
// multi-step recovery frames shared across [*Worktree] handles referring to the
// same logical worktree.
type Coordination struct {
	opCh               chan struct{}
	frameMu            sync.RWMutex
	activeTransition   *TransitionRecord
	stashFrame         *StashFrame
	sequenceImages     map[string]SavedPathState
	sequenceStartIndex *index.Index
}

// NewCoordination constructs an unlocked [Coordination] handle.
func NewCoordination() *Coordination {
	opCh := make(chan struct{}, 1)
	opCh <- struct{}{}
	return &Coordination{opCh: opCh}
}

// SavedPathState captures the before or after state of a workspace path for
// recovery and saved-image abandonment.
//
// When ReproducibleFromBlob is true, the workspace image is reproduced from
// BlobID (applying Smudged outbound conversion when Smudged is true) rather
// than storing duplicate file bytes; ExactBytes is populated only when no held
// blob with a deterministic conversion reproduces the file.
type SavedPathState struct {
	Present              bool
	Kind                 EntryKind
	Mode                 object.Mode
	ReproducibleFromBlob bool
	BlobID               object.ID
	Smudged              bool
	HasExactBytes        bool
	ExactBytes           []byte
	SymlinkTarget        string
	ReadOnly             bool
	HasStat              bool
	Stat                 index.ObservedStat
}

// Clone returns a deep copy of s.
func (s SavedPathState) Clone() SavedPathState {
	out := s
	if s.ExactBytes != nil {
		out.ExactBytes = bytes.Clone(s.ExactBytes)
	}
	return out
}

// UntrackedRestoreSkip describes an untracked path from a stash's U parent that
// was not restored because the destination path was already occupied.
type UntrackedRestoreSkip struct {
	Path   string
	Reason string
}

// StashFrame holds the in-memory operation frame for a non-committing stash
// installation.
type StashFrame struct {
	StashCommitID       object.ID
	BaseTreeID          object.ID
	RestoreIndex        bool
	IndexRestored       bool
	IndexIncomplete     bool
	RestoreUntracked    bool
	UntrackedRestored   bool
	UntrackedIncomplete bool
	SkippedUntracked    []UntrackedRestoreSkip
	OursLabel           string
	TheirsLabel         string
	BaseLabel           string
	RerereSelected      bool
	RerereRan           bool
	AutostashOwner      OperationKind
	PriorAutoMerge      object.ID
	InstalledAutoMerge  object.ID
	BeforeIndex         *index.Index
	AfterIndexDigest    object.ID
	InstalledConflicts  []index.Entry
	BeforePaths         map[string]SavedPathState
}

// Clone returns a deep copy of f.
func (f *StashFrame) Clone() *StashFrame {
	if f == nil {
		return nil
	}
	out := *f
	out.SkippedUntracked = slices.Clone(f.SkippedUntracked)
	if f.BeforeIndex != nil {
		out.BeforeIndex = f.BeforeIndex.Clone()
	}
	out.InstalledConflicts = slices.Clone(f.InstalledConflicts)
	if f.BeforePaths != nil {
		out.BeforePaths = make(map[string]SavedPathState, len(f.BeforePaths))
		for k, v := range f.BeforePaths {
			out.BeforePaths[k] = v.Clone()
		}
	}
	return &out
}

// TransitionRecord captures an active or interrupted in-process worktree
// transition for crash/interruption recovery and saved-image abandonment.
type TransitionRecord struct {
	Operation            OperationKind
	Phase                TransitionPhase
	Step                 string
	ExpectedHeadName     reference.Name
	ExpectedHeadSymbolic bool
	ExpectedHeadID       object.ID
	TargetHeadName       reference.Name
	TargetHeadSymbolic   bool
	TargetHeadID         object.ID
	ConcludingCommitID   object.ID
	BeforeIndex          *index.Index
	AfterIndex           *index.Index
	BeforePaths          map[string]SavedPathState
	AfterPaths           map[string]SavedPathState
	PendingBatches       []reference.Batch
	AppliedBatchCount    int
	RerereSelected       bool
	RerereRan            bool
	RerereClearSelected  bool
	MergeRRBytes         []byte
	HasMergeRR           bool
	LastReadyMarker      string
	clearRecorder        ConflictRecorder
	resumeReady          *TransitionRecord
	completeHook         func(context.Context) error
	undoHook             func(context.Context) error
}

// Clone returns a deep copy of r.
func (r *TransitionRecord) Clone() *TransitionRecord {
	if r == nil {
		return nil
	}
	out := *r
	if r.BeforeIndex != nil {
		out.BeforeIndex = r.BeforeIndex.Clone()
	}
	if r.AfterIndex != nil {
		out.AfterIndex = r.AfterIndex.Clone()
	}
	if r.BeforePaths != nil {
		out.BeforePaths = make(map[string]SavedPathState, len(r.BeforePaths))
		for k, v := range r.BeforePaths {
			out.BeforePaths[k] = v.Clone()
		}
	}
	if r.AfterPaths != nil {
		out.AfterPaths = make(map[string]SavedPathState, len(r.AfterPaths))
		for k, v := range r.AfterPaths {
			out.AfterPaths[k] = v.Clone()
		}
	}
	if len(r.PendingBatches) > 0 {
		out.PendingBatches = make([]reference.Batch, len(r.PendingBatches))
		for i, b := range r.PendingBatches {
			bc := b
			bc.Updates = slices.Clone(b.Updates)
			out.PendingBatches[i] = bc
		}
	}
	if r.MergeRRBytes != nil {
		out.MergeRRBytes = bytes.Clone(r.MergeRRBytes)
	}
	if r.resumeReady != nil {
		out.resumeReady = r.resumeReady.Clone()
	}
	return &out
}

func stashFrameIsLive(frame *StashFrame, idx *index.Index) bool {
	if frame == nil || idx == nil {
		return false
	}
	var unmerged []index.Entry
	for _, e := range idx.Entries() {
		if e.Stage.IsConflict() {
			unmerged = append(unmerged, e)
		}
	}
	if len(unmerged) == 0 {
		return false
	}
	for _, u := range unmerged {
		matched := false
		for _, inst := range frame.InstalledConflicts {
			if inst.Path == u.Path && inst.Stage == u.Stage && inst.Mode == u.Mode && inst.ID == u.ID {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func computeIndexLogicalDigest(format object.Format, idx *index.Index) object.ID {
	if !format.Valid() {
		format = object.SHA1
	}
	h, err := object.NewRawHasher(format)
	if err != nil {
		return object.ID{}
	}
	if idx != nil {
		var scratch [256]byte
		var rawID [object.SHA256RawSize]byte
		b := scratch[:0]
		for _, e := range idx.Entries() {
			var flagByte byte
			if e.Flags.AssumeValid {
				flagByte |= 1
			}
			if e.Flags.IntentToAdd {
				flagByte |= 2
			}
			if e.Flags.SkipWorktree {
				flagByte |= 4
			}
			b = append(b[:0], e.Path...)
			b = append(b, 0)
			b = strconv.AppendUint(b, uint64(e.Stage), 10)
			b = append(b, 0)
			b = strconv.AppendUint(b, uint64(uint32(e.Mode)), 8)
			b = append(b, 0)
			b = hex.AppendEncode(b, e.ID.AppendRawBytes(rawID[:0]))
			b = append(b, 0)
			b = strconv.AppendUint(b, uint64(flagByte), 10)
			b = append(b, '\n')
			_, _ = h.Write(b)
		}
	}
	id, err := h.SumID()
	if err != nil {
		return object.ID{}
	}
	return id
}

// memWritableStateTree implements [statefiles.WritableStateTree] in memory for
// standalone or [TreeWorkspace]-backed worktrees whose [StateSource] does not
// provide a directory-backed [statefiles.WritableStateTreeOpener].
type memWritableStateTree struct {
	mu    sync.RWMutex
	files map[string][]byte
	dirs  map[string]struct{}
	locks map[string]struct{}
}

var _ statefiles.WritableStateTree = (*memWritableStateTree)(nil)

func (t *memWritableStateTree) ensureMapsLocked() {
	if t.files == nil {
		t.files = make(map[string][]byte)
	}
	if t.dirs == nil {
		t.dirs = make(map[string]struct{})
	}
	if t.locks == nil {
		t.locks = make(map[string]struct{})
	}
}

func cleanMemStatePath(path string, allowRoot bool) (string, error) {
	if path == "" || path == "." {
		if allowRoot {
			return "", nil
		}
		return "", &statefiles.OutsideRootError{Path: path, Op: "validate"}
	}
	if strings.ContainsRune(path, '\x00') || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return "", &statefiles.OutsideRootError{Path: path, Op: "validate"}
	}
	parts := strings.Split(path, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", &statefiles.OutsideRootError{Path: path, Op: "validate"}
		}
	}
	return path, nil
}

func (t *memWritableStateTree) hasAnyFiles() bool {
	t.mu.RLock()
	n := len(t.files) + len(t.dirs)
	t.mu.RUnlock()
	return n > 0
}

func (t *memWritableStateTree) snapshotFiles() (map[string][]byte, map[string]struct{}) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	fc := make(map[string][]byte, len(t.files))
	for k, v := range t.files {
		fc[k] = bytes.Clone(v)
	}
	dc := maps.Clone(t.dirs)
	return fc, dc
}

func (t *memWritableStateTree) addParentDirsLocked(norm string) {
	for slash := strings.IndexByte(norm, '/'); slash >= 0; {
		t.dirs[norm[:slash]] = struct{}{}
		next := strings.IndexByte(norm[slash+1:], '/')
		if next < 0 {
			break
		}
		slash += 1 + next
	}
}

func (t *memWritableStateTree) Lstat(ctx context.Context, path string) (statefiles.EntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return statefiles.EntryInfo{}, err
	}
	norm, err := cleanMemStatePath(path, true)
	if err != nil {
		return statefiles.EntryInfo{}, err
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if norm == "" {
		return statefiles.EntryInfo{Name: "", Kind: statefiles.EntryDir}, nil
	}
	base := norm
	if idx := strings.LastIndexByte(norm, '/'); idx >= 0 {
		base = norm[idx+1:]
	}
	if data, ok := t.files[norm]; ok {
		return statefiles.EntryInfo{
			Name: base,
			Kind: statefiles.EntryRegular,
			Size: int64(len(data)),
		}, nil
	}
	if _, ok := t.dirs[norm]; ok {
		return statefiles.EntryInfo{Name: base, Kind: statefiles.EntryDir}, nil
	}
	prefix := norm + "/"
	for k := range t.files {
		if strings.HasPrefix(k, prefix) {
			return statefiles.EntryInfo{Name: base, Kind: statefiles.EntryDir}, nil
		}
	}
	return statefiles.EntryInfo{}, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, path)
}

func (t *memWritableStateTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanMemStatePath(path, false)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	data, ok := t.files[norm]
	t.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, path)
	}
	return bytes.Clone(data), nil
}

func (t *memWritableStateTree) ReadDir(ctx context.Context, path string) ([]statefiles.EntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanMemStatePath(path, true)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	defer t.mu.RUnlock()

	if norm != "" {
		_, isExplicitDir := t.dirs[norm]
		hasChild := false
		pfx := norm + "/"
		for k := range t.files {
			if strings.HasPrefix(k, pfx) {
				hasChild = true
				break
			}
		}
		if !isExplicitDir && !hasChild {
			return nil, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, path)
		}
	}

	prefix := ""
	if norm != "" {
		prefix = norm + "/"
	}
	children := make(map[string]statefiles.EntryInfo)
	for k, v := range t.files {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok || rest == "" {
			continue
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			dirName := rest[:slash]
			children[dirName] = statefiles.EntryInfo{Name: dirName, Kind: statefiles.EntryDir}
		} else {
			children[rest] = statefiles.EntryInfo{Name: rest, Kind: statefiles.EntryRegular, Size: int64(len(v))}
		}
	}
	for d := range t.dirs {
		rest, ok := strings.CutPrefix(d, prefix)
		if !ok || rest == "" {
			continue
		}
		dirName := rest
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			dirName = rest[:slash]
		}
		if _, exists := children[dirName]; !exists {
			children[dirName] = statefiles.EntryInfo{Name: dirName, Kind: statefiles.EntryDir}
		}
	}
	out := make([]statefiles.EntryInfo, 0, len(children))
	for _, info := range children {
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b statefiles.EntryInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (t *memWritableStateTree) WriteFileAtomic(ctx context.Context, path string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanMemStatePath(path, false)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.ensureMapsLocked()
	t.addParentDirsLocked(norm)
	delete(t.dirs, norm)
	t.files[norm] = bytes.Clone(data)
	t.mu.Unlock()
	return nil
}

type memStateLock struct {
	tree      *memWritableStateTree
	target    string
	lockPath  string
	buf       bytes.Buffer
	finalized bool
}

func (l *memStateLock) Write(p []byte) (int, error) {
	if l.finalized {
		return 0, errors.New("lock already finalized")
	}
	return l.buf.Write(p)
}

func (l *memStateLock) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.tree.mu.Lock()
	defer l.tree.mu.Unlock()
	if l.finalized {
		return errors.New("lock already finalized")
	}
	l.finalized = true
	l.tree.ensureMapsLocked()
	delete(l.tree.locks, l.lockPath)
	l.tree.addParentDirsLocked(l.target)
	delete(l.tree.dirs, l.target)
	l.tree.files[l.target] = bytes.Clone(l.buf.Bytes())
	return nil
}

func (l *memStateLock) Rollback() error {
	l.tree.mu.Lock()
	defer l.tree.mu.Unlock()
	if l.finalized {
		return nil
	}
	l.finalized = true
	delete(l.tree.locks, l.lockPath)
	return nil
}

func (t *memWritableStateTree) AcquireLock(ctx context.Context, targetPath string, waitBound time.Duration) (statefiles.StateLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanMemStatePath(targetPath, false)
	if err != nil {
		return nil, err
	}
	lockPath := norm + ".lock"
	deadline := time.Now().Add(max(waitBound, 0))
	for {
		t.mu.Lock()
		t.ensureMapsLocked()
		if _, held := t.locks[lockPath]; !held {
			t.locks[lockPath] = struct{}{}
			t.mu.Unlock()
			return &memStateLock{tree: t, target: norm, lockPath: lockPath}, nil
		}
		t.mu.Unlock()
		if waitBound <= 0 || !time.Now().Before(deadline) {
			return nil, &statefiles.LockHeldError{Path: lockPath}
		}
		timer := time.NewTimer(min(5*time.Millisecond, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (t *memWritableStateTree) MkdirAll(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanMemStatePath(path, true)
	if err != nil || norm == "" {
		return err
	}
	t.mu.Lock()
	t.ensureMapsLocked()
	t.addParentDirsLocked(norm)
	t.dirs[norm] = struct{}{}
	t.mu.Unlock()
	return nil
}

func (t *memWritableStateTree) RemoveFile(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanMemStatePath(path, false)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.files[norm]; !ok {
		return fmt.Errorf("%w: %s", statefiles.ErrNoEntry, path)
	}
	delete(t.files, norm)
	return nil
}

func (t *memWritableStateTree) RemoveDirAll(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanMemStatePath(path, false)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.files, norm)
	delete(t.dirs, norm)
	prefix := norm + "/"
	for k := range t.files {
		if strings.HasPrefix(k, prefix) {
			delete(t.files, k)
		}
	}
	for d := range t.dirs {
		if strings.HasPrefix(d, prefix) {
			delete(t.dirs, d)
		}
	}
	return nil
}

func (t *memWritableStateTree) SyncDir(ctx context.Context, _ string) error {
	return ctx.Err()
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

func translateNativeStateReadErr(err error) error {
	return translateNativeStateErr(err, "read-state")
}

func translateNativeStateErr(err error, op string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ore *statefiles.OutsideRootError
	if errors.As(err, &ore) && ore != nil {
		return &WorkspaceError{Kind: ErrOutsideRoot, Op: op, Path: ore.Path, Cause: err}
	}
	var ce *statefiles.CorruptStateError
	if errors.As(err, &ce) && ce != nil {
		return &CorruptStateError{
			Operation: OperationKind(ce.Operation),
			Path:      ce.Path,
			Reason:    ce.Reason,
			Cause:     err,
		}
	}
	var ue *statefiles.UnknownOperationError
	if errors.As(err, &ue) && ue != nil {
		return &UnknownOperationError{
			Paths:   slices.Clone(ue.Paths),
			Feature: ue.Feature,
			Cause:   err,
		}
	}
	var se *statefiles.StorageFailureError
	if errors.As(err, &se) && se != nil {
		return &WorkspaceError{Kind: ErrStorageFailure, Op: op, Path: se.Path, Cause: err}
	}
	return err
}

func summaryFromStatefiles(st statefiles.State) OperationSummary {
	rawKinds := st.Kinds()
	var kinds []OperationKind
	if len(rawKinds) > 0 {
		kinds = make([]OperationKind, len(rawKinds))
		for i, k := range rawKinds {
			kinds[i] = OperationKind(k)
		}
	}
	return OperationSummary{
		Kinds:             kinds,
		BlocksCheckout:    st.BlocksCheckout(),
		ProtectedRefs:     st.ProtectedRefs(),
		ReachabilityRoots: st.ReachabilityRoots(),
		Native:            st.Clone(),
	}
}

// ReadNativeSummary reads native per-worktree operation state from tree and
// refs via [statefiles.ReadNative], translating state-file read errors into
// typed [worktree] errors and projecting the decoded state into an
// [OperationSummary].
func ReadNativeSummary(ctx context.Context, tree statefiles.StateTree, refs reference.Reader, format object.Format) (OperationSummary, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in ReadNativeSummary is misuse")
	}
	st, err := statefiles.ReadNative(ctx, tree, refs, statefiles.ReadOptions{Format: format})
	if err != nil {
		return OperationSummary{}, translateNativeStateReadErr(err)
	}
	return summaryFromStatefiles(st), nil
}
