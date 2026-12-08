package gitignore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/worktree"
)

// MaxIgnoreSourceSize is the 100 MiB upper bound on ignore pattern files and
// blobs.
const MaxIgnoreSourceSize = wildmatch.MaxPatternFileSize

const maxInt64 = int64(^uint64(0) >> 1)

// EffectiveSourceSize computes the raw byte count checked against
// [MaxIgnoreSourceSize] and reports whether the limit is exceeded.
func EffectiveSourceSize(data []byte, actualRawSize int64) (effective int64, exceeded bool) {
	rawSize := max(int64(len(data)), actualRawSize)
	if rawSize <= 0 {
		return 0, false
	}
	return rawSize, rawSize > MaxIgnoreSourceSize
}

// TreeResult reports the outcome of reading an in-tree ignore source at a
// workspace-relative rule path.
type TreeResult struct {
	Available   bool
	Data        []byte
	ActualSize  int64
	Diagnostics []Diagnostic
}

// TreeSource reads in-tree .gitignore rule files from a caller-selected file
// tree, index snapshot, object tree, byte map, or fallback chain.
type TreeSource interface {
	ReadIgnoreFile(ctx context.Context, relRulePath string) (TreeResult, error)
}

// TreeSourceFunc adapts an ordinary function to [TreeSource]. A nil
// TreeSourceFunc reports all in-tree rule files as unavailable.
type TreeSourceFunc func(ctx context.Context, relRulePath string) (TreeResult, error)

// ReadIgnoreFile invokes f(ctx, relRulePath), returning an unavailable
// [TreeResult] when f is nil.
func (f TreeSourceFunc) ReadIgnoreFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in TreeSourceFunc.ReadIgnoreFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	if f == nil {
		return TreeResult{}, nil
	}
	return f(ctx, relRulePath)
}

// AncestorChecker is an optional capability implemented by file-tree
// [TreeSource] providers to reject subjects situated beyond a symbolic link
// before rules are read through that link.
type AncestorChecker interface {
	CheckAncestorDir(ctx context.Context, ancestorPath, subjectPath string) error
}

type workspaceTreeSource struct {
	ws worktree.Workspace
}

var (
	_ TreeSource      = (*workspaceTreeSource)(nil)
	_ AncestorChecker = (*workspaceTreeSource)(nil)
)

// WorkspaceTreeSource adapts a confined [worktree.Workspace] as an in-tree
// [TreeSource] and [AncestorChecker].
//
// WorkspaceTreeSource panics if ws is nil.
func WorkspaceTreeSource(ws worktree.Workspace) TreeSource {
	if ws == nil {
		panic("gitignore: nil worktree.Workspace in WorkspaceTreeSource is misuse")
	}
	return &workspaceTreeSource{ws: ws}
}

func (s *workspaceTreeSource) CheckAncestorDir(ctx context.Context, ancestorPath, subjectPath string) error {
	if ctx == nil {
		panic("gitignore: nil context.Context in WorkspaceTreeSource.CheckAncestorDir is misuse")
	}
	if err := worktree.ValidatePath(subjectPath, false); err != nil {
		return &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "ignore",
			Path:  subjectPath,
			Cause: err,
		}
	}
	if err := worktree.ValidatePath(ancestorPath, false); err != nil {
		return &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "ignore",
			Path:  subjectPath,
			Cause: err,
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ent, err := s.ws.Lstat(ctx, ancestorPath)
	if err != nil {
		if errors.Is(err, worktree.ErrOutsideRoot) {
			return &worktree.WorkspaceError{
				Kind:  worktree.ErrOutsideRoot,
				Op:    "ignore",
				Path:  subjectPath,
				Cause: err,
			}
		}
		if errors.Is(err, worktree.ErrNoEntry) {
			return nil
		}
		return err
	}
	if ent.Kind == worktree.KindSymlink {
		_, pErr := s.ws.Lstat(ctx, subjectPath)
		if errors.Is(pErr, worktree.ErrOutsideRoot) {
			return &worktree.WorkspaceError{
				Kind:  worktree.ErrOutsideRoot,
				Op:    "ignore",
				Path:  subjectPath,
				Cause: pErr,
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(pErr, ctxErr) {
			return pErr
		}
		if errors.Is(pErr, context.Canceled) || errors.Is(pErr, context.DeadlineExceeded) {
			return pErr
		}
		return &worktree.WorkspaceError{
			Kind: worktree.ErrNoEntry,
			Op:   "ignore",
			Path: ancestorPath,
		}
	}
	return nil
}

func (s *workspaceTreeSource) ReadIgnoreFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in WorkspaceTreeSource.ReadIgnoreFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		ent, err := s.ws.Lstat(ctx, relRulePath)
		if err != nil {
			if errors.Is(err, worktree.ErrOutsideRoot) {
				return TreeResult{}, err
			}
			if errors.Is(err, worktree.ErrNoEntry) {
				return TreeResult{Available: false}, nil
			}
			return TreeResult{}, err
		}
		switch ent.Kind {
		case worktree.KindSymlink, worktree.KindOther:
			return TreeResult{Available: false}, nil
		case worktree.KindDirectory:
			return TreeResult{Available: true}, nil
		case worktree.KindRegular:
			rc, oErr := s.ws.Open(ctx, relRulePath)
			if oErr != nil {
				if errors.Is(oErr, worktree.ErrNoEntry) && attempt == 0 {
					continue
				}
				if errors.Is(oErr, worktree.ErrNoEntry) {
					return TreeResult{Available: false}, nil
				}
				return TreeResult{}, oErr
			}
			data, rErr := io.ReadAll(io.LimitReader(rc, MaxIgnoreSourceSize+1))
			actualSize := int64(len(data))
			if rErr == nil && actualSize > MaxIgnoreSourceSize {
				var statted bool
				if statter, ok := rc.(interface{ Stat() (fs.FileInfo, error) }); ok {
					if fi, sErr := statter.Stat(); sErr == nil {
						statted = true
						if fi.Size() > actualSize {
							actualSize = fi.Size()
						}
					}
				}
				if !statted {
					extra, dErr := drainStreamTail(ctx, rc)
					if dErr != nil {
						rErr = dErr
					} else {
						actualSize = saturatingAddInt64(actualSize, extra)
					}
				}
			}
			cErr := rc.Close()
			if rErr != nil {
				return TreeResult{}, rErr
			}
			if cErr != nil {
				return TreeResult{}, cErr
			}
			if actualSize > MaxIgnoreSourceSize {
				data = nil
			}
			return TreeResult{
				Available:  true,
				Data:       data,
				ActualSize: actualSize,
			}, nil
		default:
			return TreeResult{Available: false}, nil
		}
	}
	return TreeResult{Available: false}, nil
}

type indexTreeSource struct {
	idx                 index.Reader
	staticIdx           *index.Index
	staticPresent       bool
	useStatic           bool
	cacheSnap           bool
	objs                object.Reader
	requireSkipWorktree bool

	mu     sync.RWMutex
	cached bool
	snap   index.Snapshot
}

var _ TreeSource = (*indexTreeSource)(nil)

// IndexSkipWorktreeSource returns an in-tree [TreeSource] backed by stage-0
// index blob entries marked with [index.Flags.SkipWorktree] (including entries
// inside sparse-directory records).
//
// IndexSkipWorktreeSource panics if idx is nil.
func IndexSkipWorktreeSource(idx index.Reader, objs object.Reader) TreeSource {
	if idx == nil {
		panic("gitignore: nil index.Reader in IndexSkipWorktreeSource is misuse")
	}
	return &indexTreeSource{
		idx:                 idx,
		objs:                objs,
		requireSkipWorktree: true,
	}
}

// IndexSnapshotSkipWorktreeSource returns an immutable in-tree [TreeSource]
// backed by a cloned snapshot of idx's stage-0 blob entries marked with
// [index.Flags.SkipWorktree] (including entries inside sparse-directory
// records). A nil idx acts as an absent index.
func IndexSnapshotSkipWorktreeSource(idx *index.Index, objs object.Reader) TreeSource {
	if idx == nil {
		return &indexTreeSource{
			useStatic:           true,
			objs:                objs,
			requireSkipWorktree: true,
		}
	}
	return &indexTreeSource{
		staticIdx:           idx.Clone(),
		staticPresent:       true,
		useStatic:           true,
		objs:                objs,
		requireSkipWorktree: true,
	}
}

// IndexTreeSource returns an in-tree [TreeSource] backed by stage-0 index blob
// entries (regardless of [index.Flags.SkipWorktree], including entries inside
// sparse-directory records).
//
// IndexTreeSource panics if idx is nil.
func IndexTreeSource(idx index.Reader, objs object.Reader) TreeSource {
	if idx == nil {
		panic("gitignore: nil index.Reader in IndexTreeSource is misuse")
	}
	return &indexTreeSource{
		idx:  idx,
		objs: objs,
	}
}

// IndexSnapshotSource returns an immutable in-tree [TreeSource] backed by a
// cloned snapshot of idx's stage-0 blob entries (regardless of
// [index.Flags.SkipWorktree], including entries inside sparse-directory
// records). A nil idx acts as an absent index.
func IndexSnapshotSource(idx *index.Index, objs object.Reader) TreeSource {
	if idx == nil {
		return &indexTreeSource{
			useStatic: true,
			objs:      objs,
		}
	}
	return &indexTreeSource{
		staticIdx:     idx.Clone(),
		staticPresent: true,
		useStatic:     true,
		objs:          objs,
	}
}

func (s *indexTreeSource) resolveIndexSnapshot(ctx context.Context) (*index.Index, bool, error) {
	if s.useStatic {
		return s.staticIdx, s.staticPresent && s.staticIdx != nil, nil
	}
	if s.cacheSnap {
		s.mu.RLock()
		if s.cached {
			snap := s.snap
			s.mu.RUnlock()
			return snap.Index, snap.Present && snap.Index != nil, nil
		}
		s.mu.RUnlock()

		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		snap, err := s.idx.ReadIndex(ctx)
		if err != nil {
			return nil, false, err
		}
		s.mu.Lock()
		if !s.cached {
			s.snap = snap
			s.cached = true
		} else {
			snap = s.snap
		}
		s.mu.Unlock()
		return snap.Index, snap.Present && snap.Index != nil, nil
	}
	snap, err := index.ReadIndexCached(ctx, s.idx)
	if err != nil {
		return nil, false, err
	}
	return snap.Index, snap.Present && snap.Index != nil, nil
}

func cacheIndexTreeSources(src TreeSource) TreeSource {
	wrapped, _ := wrapCachedIndexTreeSources(src)
	return wrapped
}

func wrapCachedIndexTreeSources(src TreeSource) (TreeSource, bool) {
	switch t := src.(type) {
	case *indexTreeSource:
		if t == nil || t.useStatic || t.cacheSnap {
			return src, false
		}
		return &indexTreeSource{
			idx:                 t.idx,
			objs:                t.objs,
			requireSkipWorktree: t.requireSkipWorktree,
			cacheSnap:           true,
		}, true
	case *fallbackTreeSource:
		if t == nil || len(t.sources) == 0 {
			return src, false
		}
		changed := false
		cloned := make([]TreeSource, len(t.sources))
		for i, sub := range t.sources {
			wrapped, subChanged := wrapCachedIndexTreeSources(sub)
			cloned[i] = wrapped
			if subChanged {
				changed = true
			}
		}
		if !changed {
			return src, false
		}
		return &fallbackTreeSource{sources: cloned}, true
	default:
		return src, false
	}
}

func (s *indexTreeSource) ReadIgnoreFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in IndexTreeSource.ReadIgnoreFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	idxVal, present, err := s.resolveIndexSnapshot(ctx)
	if err != nil {
		return TreeResult{}, err
	}
	if !present || idxVal == nil {
		return TreeResult{Available: false}, nil
	}

	blob, found, err := index.LookupStage0BlobOrSparseEntry(ctx, idxVal, s.objs, relRulePath, relRulePath, s.requireSkipWorktree)
	if err != nil || !found {
		return TreeResult{Available: false}, err
	}
	return readBlobResult(ctx, blob)
}

type objectTreeSource struct {
	root object.Tree
	objs object.Reader
}

var _ TreeSource = (*objectTreeSource)(nil)

// ObjectTreeSource returns an in-tree [TreeSource] that walks [object.ModeDir]
// subtrees of root and reads blob entries. A nil root acts as an empty tree.
func ObjectTreeSource(root object.Tree, objs object.Reader) TreeSource {
	return &objectTreeSource{
		root: root,
		objs: objs,
	}
}

func (s *objectTreeSource) ReadIgnoreFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in ObjectTreeSource.ReadIgnoreFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	if s.root == nil || s.root.Kind() != object.KindTree {
		return TreeResult{Available: false}, nil
	}
	blob, found, err := object.LookupTreeBlob(ctx, s.root, s.objs, relRulePath, relRulePath)
	if err != nil || !found {
		return TreeResult{Available: false}, err
	}
	return readBlobResult(ctx, blob)
}

func readBlobResult(ctx context.Context, blob object.Blob) (TreeResult, error) {
	if blob == nil {
		return TreeResult{Available: false}, nil
	}
	sz, err := blob.Size(ctx)
	if err != nil {
		return TreeResult{}, err
	}
	declared := clampUint64ToInt64(sz)
	if declared > MaxIgnoreSourceSize {
		return TreeResult{
			Available:  true,
			ActualSize: declared,
		}, nil
	}
	rc, err := blob.Open(ctx)
	if err != nil {
		return TreeResult{}, err
	}
	data, rErr := io.ReadAll(io.LimitReader(rc, MaxIgnoreSourceSize+1))
	actualSize := max(int64(len(data)), declared)
	if rErr == nil && int64(len(data)) > MaxIgnoreSourceSize {
		extra, dErr := drainStreamTail(ctx, rc)
		if dErr != nil {
			rErr = dErr
		} else {
			actualSize = max(actualSize, saturatingAddInt64(int64(len(data)), extra))
		}
	}
	cErr := rc.Close()
	if rErr != nil {
		return TreeResult{}, rErr
	}
	if cErr != nil {
		return TreeResult{}, cErr
	}
	if actualSize > MaxIgnoreSourceSize {
		data = nil
	}
	return TreeResult{
		Available:  true,
		Data:       data,
		ActualSize: actualSize,
	}, nil
}

func clampUint64ToInt64(v uint64) int64 {
	if v > uint64(maxInt64) {
		return maxInt64
	}
	return int64(v)
}

func saturatingAddInt64(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > maxInt64-b {
		return maxInt64
	}
	return a + b
}

func drainStreamTail(ctx context.Context, r io.Reader) (extra int64, err error) {
	var buf [32 * 1024]byte
	for {
		if err := ctx.Err(); err != nil {
			return extra, err
		}
		n, rErr := r.Read(buf[:])
		if n > 0 {
			extra = saturatingAddInt64(extra, int64(n))
		}
		if rErr == io.EOF {
			return extra, nil
		}
		if rErr != nil {
			return extra, rErr
		}
	}
}

// ByteTreeEntry describes an in-memory entry in [BytesTreeSource].
type ByteTreeEntry struct {
	Data  []byte
	IsDir bool
}

type bytesTreeSource struct {
	files map[string]ByteTreeEntry
}

var _ TreeSource = (*bytesTreeSource)(nil)

// BytesTreeSource constructs an immutable in-memory [TreeSource] by
// deep-cloning files at construction time.
func BytesTreeSource(files map[string]ByteTreeEntry) TreeSource {
	cloned := make(map[string]ByteTreeEntry, len(files))
	for k, v := range files {
		var dataCopy []byte
		if !v.IsDir && len(v.Data) > 0 {
			dataCopy = slices.Clone(v.Data)
		}
		cloned[k] = ByteTreeEntry{
			Data:  dataCopy,
			IsDir: v.IsDir,
		}
	}
	return &bytesTreeSource{files: cloned}
}

func (s *bytesTreeSource) ReadIgnoreFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in BytesTreeSource.ReadIgnoreFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	entry, ok := s.files[relRulePath]
	if !ok {
		return TreeResult{Available: false}, nil
	}
	if entry.IsDir {
		return TreeResult{Available: true}, nil
	}
	data := slices.Clone(entry.Data)
	return TreeResult{
		Available:  true,
		Data:       data,
		ActualSize: int64(len(data)),
	}, nil
}

func isImmutableTreeSource(src TreeSource) bool {
	switch s := src.(type) {
	case nil, *bytesTreeSource:
		return true
	case *fallbackTreeSource:
		for _, child := range s.sources {
			if !isImmutableTreeSource(child) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func treeSourceMayReadLiveIndex(src TreeSource) bool {
	switch s := src.(type) {
	case nil, *workspaceTreeSource, *objectTreeSource, *bytesTreeSource:
		return false
	case *indexTreeSource:
		return !s.useStatic
	case *fallbackTreeSource:
		for _, child := range s.sources {
			if treeSourceMayReadLiveIndex(child) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

type fallbackTreeSource struct {
	sources []TreeSource
}

var (
	_ TreeSource      = (*fallbackTreeSource)(nil)
	_ AncestorChecker = (*fallbackTreeSource)(nil)
)

// FallbackTreeSource composes sources in priority order, selecting the first
// available non-oversized source at each rule path, continuing past unavailable
// or size-skipped sources (while retaining their [DiagOversizedSource]
// diagnostics), and failing immediately on any source read error.
func FallbackTreeSource(sources ...TreeSource) TreeSource {
	var active []TreeSource
	for _, src := range sources {
		if src != nil {
			active = append(active, src)
		}
	}
	return &fallbackTreeSource{sources: active}
}

func (s *fallbackTreeSource) CheckAncestorDir(ctx context.Context, ancestorPath, subjectPath string) error {
	if ctx == nil {
		panic("gitignore: nil context.Context in FallbackTreeSource.CheckAncestorDir is misuse")
	}
	if err := worktree.ValidatePath(subjectPath, false); err != nil {
		return &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "ignore",
			Path:  subjectPath,
			Cause: err,
		}
	}
	if err := worktree.ValidatePath(ancestorPath, false); err != nil {
		return &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "ignore",
			Path:  subjectPath,
			Cause: err,
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, src := range s.sources {
		if ac, ok := src.(AncestorChecker); ok {
			if err := ac.CheckAncestorDir(ctx, ancestorPath, subjectPath); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *fallbackTreeSource) ReadIgnoreFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in FallbackTreeSource.ReadIgnoreFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	var diags []Diagnostic
	for _, src := range s.sources {
		res, err := src.ReadIgnoreFile(ctx, relRulePath)
		if err != nil {
			return TreeResult{}, err
		}
		diags = append(diags, res.Diagnostics...)
		if !res.Available {
			continue
		}
		effSize, exceeded := EffectiveSourceSize(res.Data, res.ActualSize)
		if exceeded {
			diags = append(diags, Diagnostic{
				Kind:       DiagOversizedSource,
				SourceKind: SourceTree,
				Source:     relRulePath,
				Size:       effSize,
				Limit:      MaxIgnoreSourceSize,
			})
			continue
		}
		if res.ActualSize > int64(len(res.Data)) {
			return TreeResult{}, fmt.Errorf("gitignore: truncated source data (%d of %d bytes) for %q", len(res.Data), res.ActualSize, relRulePath)
		}
		return TreeResult{
			Available:   true,
			Data:        res.Data,
			ActualSize:  res.ActualSize,
			Diagnostics: diags,
		}, nil
	}
	return TreeResult{
		Available:   false,
		Diagnostics: diags,
	}, nil
}

// InlineSource supplies caller-provided inline ignore pattern entries rooted at
// the repository root.
type InlineSource struct {
	Name     string
	Patterns []string
}

// SourceData holds the raw content read from a non-tree ignore [Source].
type SourceData struct {
	Present    bool
	Data       []byte
	ActualSize int64
}

// Source supplies a repository-local, user, or explicitly requested external
// ignore rule source rooted at the tree root.
type Source interface {
	Kind() SourceKind
	Name() string
	ReadSource(ctx context.Context) (SourceData, error)
}

type bytesSource struct {
	kind SourceKind
	name string
	data []byte
}

var _ Source = (*bytesSource)(nil)

// NewBytesSource constructs an immutable byte-backed [Source] by deep-cloning
// data at construction time.
func NewBytesSource(kind SourceKind, name string, data []byte) Source {
	return &bytesSource{
		kind: kind,
		name: name,
		data: slices.Clone(data),
	}
}

func (s *bytesSource) Kind() SourceKind { return s.kind }
func (s *bytesSource) Name() string     { return s.name }

func (s *bytesSource) ReadSource(ctx context.Context) (SourceData, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in Source.ReadSource is misuse")
	}
	if err := ctx.Err(); err != nil {
		return SourceData{}, err
	}
	if !s.kind.Valid() {
		return SourceData{}, fmt.Errorf("gitignore: invalid source kind %v", s.kind)
	}
	cp := slices.Clone(s.data)
	return SourceData{
		Present:    true,
		Data:       cp,
		ActualSize: int64(len(cp)),
	}, nil
}

type funcSource struct {
	kind SourceKind
	name string
	read func(ctx context.Context) (SourceData, error)
}

var _ Source = (*funcSource)(nil)

// NewSource constructs a callback-backed [Source]. NewSource panics if read is nil.
func NewSource(kind SourceKind, name string, read func(ctx context.Context) (SourceData, error)) Source {
	if read == nil {
		panic("gitignore: nil read function in NewSource is misuse")
	}
	return &funcSource{
		kind: kind,
		name: name,
		read: read,
	}
}

func (s *funcSource) Kind() SourceKind { return s.kind }
func (s *funcSource) Name() string     { return s.name }

func (s *funcSource) ReadSource(ctx context.Context) (SourceData, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in Source.ReadSource is misuse")
	}
	if err := ctx.Err(); err != nil {
		return SourceData{}, err
	}
	if !s.kind.Valid() {
		return SourceData{}, fmt.Errorf("gitignore: invalid source kind %v", s.kind)
	}
	sd, err := s.read(ctx)
	if err != nil {
		return SourceData{}, err
	}
	if !sd.Present {
		return SourceData{Present: false}, nil
	}
	return sd, nil
}

// ExternalEntry represents an ordered entry in compatibility ignore source
// assembly: either an explicit external [Source] or a [StandardExcludes]
// expansion marker.
type ExternalEntry struct {
	standard bool
	src      Source
}

// IsStandard reports whether e is a [StandardExcludes] expansion marker.
func (e ExternalEntry) IsStandard() bool {
	return e.standard
}

// Source returns the explicit external [Source] wrapped by e, or nil when e is
// a [StandardExcludes] marker.
func (e ExternalEntry) Source() Source {
	return e.src
}

// ExplicitExternal returns an [ExternalEntry] wrapping an explicit external
// ignore [Source].
func ExplicitExternal(src Source) ExternalEntry {
	return ExternalEntry{src: src}
}

// StandardExcludes returns an [ExternalEntry] marker that expands in place into
// the user ignore source followed by repository info/exclude.
func StandardExcludes() ExternalEntry {
	return ExternalEntry{standard: true}
}

// ExpandExternalEntries expands entries in supplied order, replacing each
// [StandardExcludes] marker in place with userSource followed by localSource
// and omitting nil sources.
func ExpandExternalEntries(entries []ExternalEntry, userSource, localSource Source) []Source {
	var out []Source
	for _, entry := range entries {
		if entry.standard {
			if userSource != nil {
				out = append(out, userSource)
			}
			if localSource != nil {
				out = append(out, localSource)
			}
			continue
		}
		if entry.src != nil {
			out = append(out, entry.src)
		}
	}
	return out
}
