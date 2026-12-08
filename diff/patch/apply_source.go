package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
)

const maxTargetSourceUnwrapDepth = 64

// TargetProfile selects how patch application inspects working/tree vs. index
// entry views.
type TargetProfile uint8

const (
	// TargetFiles (the zero value) reads and targets working/tree entries only
	// (matching `git apply` without `--index` or `--cached`).
	TargetFiles TargetProfile = 0
	// TargetCached reads and targets the index/staged view only (`--cached`).
	TargetCached TargetProfile = 1
	// TargetIndexAndFiles requires index and working entries to agree at every
	// relevant path and targets both (`--index`, and implied by `--3way`).
	TargetIndexAndFiles TargetProfile = 2
)

// Valid reports whether p is a defined TargetProfile.
func (p TargetProfile) Valid() bool {
	switch p {
	case TargetFiles, TargetCached, TargetIndexAndFiles:
		return true
	default:
		return false
	}
}

// String returns the canonical name of p.
func (p TargetProfile) String() string {
	switch p {
	case TargetFiles:
		return "files"
	case TargetCached:
		return "cached"
	case TargetIndexAndFiles:
		return "index"
	default:
		return fmt.Sprintf("TargetProfile(%d)", uint8(p))
	}
}

// TargetView selects which side of a [TargetSource] is queried during patch
// application.
type TargetView uint8

const (
	// TargetViewWorking queries the working-tree / single-tree view.
	TargetViewWorking TargetView = 0
	// TargetViewIndex queries the staged index view.
	TargetViewIndex TargetView = 1
)

// Valid reports whether v is TargetViewWorking or TargetViewIndex.
func (v TargetView) Valid() bool {
	return v == TargetViewWorking || v == TargetViewIndex
}

// String returns the canonical name of v.
func (v TargetView) String() string {
	switch v {
	case TargetViewWorking:
		return "working"
	case TargetViewIndex:
		return "index"
	default:
		return fmt.Sprintf("TargetView(%d)", uint8(v))
	}
}

// FileState represents a single path's preimage state for byte-buffer and
// in-memory patch application without requiring an [object.Tree] or
// [diff.ContentSource].
type FileState struct {
	Path    string
	Present bool
	Mode    object.Mode
	Content []byte
	ID      object.ID
}

// TargetEntry describes an entry returned by [TargetSource.LookupTarget].
type TargetEntry struct {
	Present        bool
	Mode           object.Mode
	ID             object.ID
	Content        []byte
	IntentToAdd    bool
	HasMatchCheck  bool
	MatchesWorking bool
}

// TargetSource is the narrow read-only capability through which [Apply] and
// [ApplyWire] inspect working/tree and optional index entries without importing
// `index` or `worktree`.
type TargetSource interface {
	LookupTarget(ctx context.Context, view TargetView, path string) (TargetEntry, error)
}

// TargetSourceFunc adapts an ordinary function to [TargetSource].
type TargetSourceFunc func(ctx context.Context, view TargetView, path string) (TargetEntry, error)

// LookupTarget invokes f(ctx, view, path), or fails with [ErrInvalidApplyOptions]
// when f is nil.
func (f TargetSourceFunc) LookupTarget(ctx context.Context, view TargetView, path string) (TargetEntry, error) {
	if ctx == nil {
		panic("patch: nil context.Context in TargetSourceFunc.LookupTarget is misuse")
	}
	if f == nil {
		return TargetEntry{}, &InvalidApplyOptionsError{
			Path:   path,
			Option: "TargetSource",
			Reason: "nil TargetSourceFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return TargetEntry{}, err
	}
	return f(ctx, view, path)
}

// TargetSourceUnwrapper is implemented by [TargetSource] decorators so optional
// capabilities ([object.Formatter], [BoundTreeSource], [HasIndexSource]) remain
// discoverable through [TargetSourceAs].
type TargetSourceUnwrapper interface {
	UnwrapTargetSource() TargetSource
}

// TargetSourceAs walks src and any [TargetSourceUnwrapper] chain to discover an
// optional capability T without stripping capabilities across decorators.
func TargetSourceAs[T any](src TargetSource) (T, bool) {
	var zero T
	cur := src
	for range maxTargetSourceUnwrapDepth {
		if cur == nil {
			return zero, false
		}
		if fn, ok := cur.(TargetSourceFunc); ok && fn == nil {
			return zero, false
		}
		if matched, ok := any(cur).(T); ok {
			return matched, true
		}
		u, ok := cur.(TargetSourceUnwrapper)
		if !ok {
			return zero, false
		}
		cur = u.UnwrapTargetSource()
	}
	return zero, false
}

// BoundTreeSource is an optional capability implemented by [TargetSource]
// values bound to a specific [object.Tree] snapshot so [ApplicationReport] can
// record `BoundTreeID` for [InstallTree] staleness verification.
type BoundTreeSource interface {
	BoundTreeID(format object.Format) (object.ID, bool)
}

// HasIndexSource is an optional capability implemented by [TargetSource] values
// that expose an index view (so `TargetCached`, `TargetIndexAndFiles`, and
// `IntentToAdd` know whether an index target is present).
type HasIndexSource interface {
	HasIndexView() bool
}

type memoryTargetSource struct {
	working  map[string]FileState
	dirs     map[string]bool
	index    map[string]TargetEntry
	hasIndex bool
	format   object.Format
}

func mergeUnanimousFormat(cur object.Format, conflict *bool, cand object.Format) object.Format {
	if *conflict || !cand.Valid() {
		return cur
	}
	if !cur.Valid() {
		return cand
	}
	if cur != cand {
		*conflict = true
		return object.FormatUnset
	}
	return cur
}

// MemoryTargetSource constructs an in-memory [TargetSource] over working files
// (treating ancestor path prefixes of present entries as directories).
func MemoryTargetSource(files map[string]FileState) TargetSource {
	w := make(map[string]FileState, len(files))
	dirs := make(map[string]bool)
	var fmtInferred object.Format
	var conflict bool
	for p, st := range files {
		if !st.Present {
			continue
		}
		cp := st
		cp.Path = p
		cp.Content = bytes.Clone(st.Content)
		if cp.Mode == 0 {
			cp.Mode = object.ModeRegular
		}
		w[p] = cp
		recordParentDirs(dirs, p)
		fmtInferred = mergeUnanimousFormat(fmtInferred, &conflict, st.ID.Format())
	}
	return &memoryTargetSource{
		working: w,
		dirs:    dirs,
		format:  fmtInferred,
	}
}

// MemoryIndexAndFilesTargetSource constructs an in-memory [TargetSource]
// exposing both an index view and a working-files view for testing and
// pure-memory `--index` / `--cached` / `--intent-to-add` compositions.
func MemoryIndexAndFilesTargetSource(index map[string]TargetEntry, working map[string]FileState) TargetSource {
	base := MemoryTargetSource(working).(*memoryTargetSource)
	var fmtInferred object.Format
	var conflict bool
	for _, st := range base.working {
		fmtInferred = mergeUnanimousFormat(fmtInferred, &conflict, st.ID.Format())
	}
	idxCopy := make(map[string]TargetEntry, len(index))
	for p, e := range index {
		cp := e
		cp.Content = bytes.Clone(e.Content)
		idxCopy[p] = cp
		if e.Present {
			fmtInferred = mergeUnanimousFormat(fmtInferred, &conflict, e.ID.Format())
		}
	}
	base.index = idxCopy
	base.hasIndex = true
	base.format = fmtInferred
	return base
}

func (s *memoryTargetSource) Format() object.Format {
	if s == nil {
		return object.FormatUnset
	}
	return s.format
}

func recordParentDirs(dirs map[string]bool, path string) {
	for {
		sl := strings.LastIndexByte(path, '/')
		if sl <= 0 {
			return
		}
		path = path[:sl]
		dirs[path] = true
	}
}

func (s *memoryTargetSource) HasIndexView() bool {
	return s != nil && s.hasIndex
}

func (s *memoryTargetSource) LookupTarget(ctx context.Context, view TargetView, path string) (TargetEntry, error) {
	if ctx == nil {
		panic("patch: nil context.Context in MemoryTargetSource.LookupTarget is misuse")
	}
	if err := ctx.Err(); err != nil {
		return TargetEntry{}, err
	}
	if view == TargetViewIndex {
		if !s.hasIndex {
			return TargetEntry{}, nil
		}
		e, ok := s.index[path]
		if !ok || !e.Present {
			return TargetEntry{}, nil
		}
		e.Content = bytes.Clone(e.Content)
		return e, nil
	}
	if st, ok := s.working[path]; ok && st.Present {
		return TargetEntry{
			Present: true,
			Mode:    st.Mode,
			ID:      st.ID,
			Content: bytes.Clone(st.Content),
		}, nil
	}
	if s.dirs[path] {
		return TargetEntry{
			Present: true,
			Mode:    object.ModeDir,
		}, nil
	}
	return TargetEntry{}, nil
}

type treeTargetSource struct {
	tree   object.Tree
	objs   object.Reader
	format object.Format
	rootID object.ID
	hasID  bool
}

// TreeTargetSource adapts an [object.Tree] (which may be nil for an empty tree)
// and optional [object.Reader] into a [TargetSource] exposing both working and
// index views over that immutable tree snapshot.
func TreeTargetSource(tree object.Tree, objs object.Reader) TargetSource {
	var fmtUse object.Format
	var rootID object.ID
	var hasID bool
	bound := tree
	if tree != nil {
		fmtUse = tree.Format()
		rootID = tree.ID()
		hasID = true
		if objs != nil {
			bound = object.BindReader(tree, objs).(object.Tree)
		}
	} else if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			fmtUse = f.Format()
			rootID = computeRawObjectID(fmtUse, object.KindTree, nil)
			hasID = rootID.IsSet()
		}
	}
	return &treeTargetSource{
		tree:   bound,
		objs:   objs,
		format: fmtUse,
		rootID: rootID,
		hasID:  hasID,
	}
}

func (s *treeTargetSource) Format() object.Format {
	if s == nil {
		return object.FormatUnset
	}
	return s.format
}

func (s *treeTargetSource) BoundTreeID(format object.Format) (object.ID, bool) {
	if s == nil {
		return object.ID{}, false
	}
	if s.hasID {
		return s.rootID, true
	}
	if s.tree == nil && format.Valid() {
		id := computeRawObjectID(format, object.KindTree, nil)
		return id, id.IsSet()
	}
	return object.ID{}, false
}

func (s *treeTargetSource) HasIndexView() bool {
	return true
}

func (s *treeTargetSource) LookupTarget(ctx context.Context, view TargetView, path string) (TargetEntry, error) {
	if ctx == nil {
		panic("patch: nil context.Context in TreeTargetSource.LookupTarget is misuse")
	}
	if err := ctx.Err(); err != nil {
		return TargetEntry{}, err
	}
	if s.tree == nil {
		return TargetEntry{}, nil
	}
	entry, err := object.LookupPath(ctx, s.tree, path)
	if err != nil {
		if errors.Is(err, object.ErrMissingField) {
			return TargetEntry{}, nil
		}
		return TargetEntry{}, err
	}
	mode := entry.Mode()
	if mode == object.ModeDir {
		if view == TargetViewIndex {
			return TargetEntry{}, nil
		}
		return TargetEntry{
			Present:        true,
			Mode:           object.ModeDir,
			ID:             entry.TargetID(),
			HasMatchCheck:  true,
			MatchesWorking: true,
		}, nil
	}
	if mode == object.ModeGitlink {
		return TargetEntry{
			Present:        true,
			Mode:           mode,
			ID:             entry.TargetID(),
			HasMatchCheck:  true,
			MatchesWorking: true,
		}, nil
	}
	src := diff.ReaderContentSource(s.objs)
	data, err := src.Read(ctx, diff.Side{
		Present: true,
		Path:    path,
		Mode:    mode,
		ID:      entry.TargetID(),
		Entry:   entry,
	})
	if err != nil {
		return TargetEntry{}, err
	}
	return TargetEntry{
		Present:        true,
		Mode:           mode,
		ID:             entry.TargetID(),
		Content:        data,
		HasMatchCheck:  true,
		MatchesWorking: true,
	}, nil
}

type contentTargetSource struct {
	sides  map[string]diff.Side
	dirs   map[string]bool
	src    diff.ContentSource
	format object.Format
}

// ContentTargetSource adapts a map of path metadata ([diff.Side]) and a
// [diff.ContentSource] into a [TargetSource].
func ContentTargetSource(entries map[string]diff.Side, src diff.ContentSource) TargetSource {
	sides := make(map[string]diff.Side, len(entries))
	dirs := make(map[string]bool)
	var fmtUse object.Format
	for p, sd := range entries {
		if !sd.Present {
			continue
		}
		cp := sd
		cp.Path = p
		sides[p] = cp
		if !fmtUse.Valid() && sd.ID.Format().Valid() {
			fmtUse = sd.ID.Format()
		}
		recordParentDirs(dirs, p)
	}
	return &contentTargetSource{
		sides:  sides,
		dirs:   dirs,
		src:    src,
		format: fmtUse,
	}
}

func (s *contentTargetSource) Format() object.Format {
	if s == nil {
		return object.FormatUnset
	}
	return s.format
}

func (s *contentTargetSource) HasIndexView() bool {
	return true
}

func (s *contentTargetSource) LookupTarget(ctx context.Context, view TargetView, path string) (TargetEntry, error) {
	if ctx == nil {
		panic("patch: nil context.Context in ContentTargetSource.LookupTarget is misuse")
	}
	if err := ctx.Err(); err != nil {
		return TargetEntry{}, err
	}
	sd, ok := s.sides[path]
	if !ok || !sd.Present {
		if view != TargetViewIndex && s.dirs[path] {
			return TargetEntry{Present: true, Mode: object.ModeDir}, nil
		}
		return TargetEntry{}, nil
	}
	if sd.Mode == object.ModeDir {
		if view == TargetViewIndex {
			return TargetEntry{}, nil
		}
		return TargetEntry{
			Present:        true,
			Mode:           object.ModeDir,
			ID:             sd.ID,
			HasMatchCheck:  true,
			MatchesWorking: true,
		}, nil
	}
	if sd.Mode == object.ModeGitlink {
		return TargetEntry{
			Present:        true,
			Mode:           sd.Mode,
			ID:             sd.ID,
			HasMatchCheck:  true,
			MatchesWorking: true,
		}, nil
	}
	if s.src == nil {
		return TargetEntry{}, &diff.CapabilityUnavailableError{
			Capability: "content_source",
			Role:       "patch_apply",
			Reason:     fmt.Sprintf("nil ContentSource when reading %q", path),
		}
	}
	data, err := s.src.Read(ctx, sd)
	if err != nil {
		return TargetEntry{}, err
	}
	return TargetEntry{
		Present:        true,
		Mode:           sd.Mode,
		ID:             sd.ID,
		Content:        data,
		HasMatchCheck:  true,
		MatchesWorking: true,
	}, nil
}

func nullObjectID(format object.Format) object.ID {
	if !format.Valid() {
		format = object.SHA1
	}
	id, _ := format.NullID()
	return id
}

func computeRawObjectID(format object.Format, kind object.Kind, payload []byte) object.ID {
	if !format.Valid() {
		format = object.SHA1
	}
	h, err := object.NewRawHasher(format)
	if err != nil {
		return object.ID{}
	}
	hdr := fmt.Sprintf("%s %d\x00", kind.String(), len(payload))
	_, _ = h.Write([]byte(hdr))
	_, _ = h.Write(payload)
	id, err := h.SumID()
	if err != nil {
		return object.ID{}
	}
	return id
}

func newMemoryBlob(ctx context.Context, format object.Format, data []byte) (object.Blob, error) {
	if !format.Valid() {
		format = object.SHA1
	}
	return object.NewBlob(ctx, format, object.NewBytesContent(data))
}
