package attr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// TreeResult reports the outcome of reading an in-tree `.gitattributes` path
// from a [TreeSource].
type TreeResult struct {
	Available   bool
	Data        []byte
	Diagnostics []Diagnostic
}

// TreeSource reads in-tree `.gitattributes` content at root-relative rule paths
// from a selected workspace, index snapshot, tree object, or fallback chain.
type TreeSource interface {
	ReadAttrFile(ctx context.Context, relRulePath string) (TreeResult, error)
}

// TreeSourceFunc adapts an ordinary function to [TreeSource].
type TreeSourceFunc func(ctx context.Context, relRulePath string) (TreeResult, error)

// ReadAttrFile implements [TreeSource].
func (f TreeSourceFunc) ReadAttrFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("attr: nil context.Context in TreeSourceFunc.ReadAttrFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	if f == nil {
		return TreeResult{Available: false}, nil
	}
	return f(ctx, relRulePath)
}

// WorkspaceTreeSource returns a [TreeSource] backed by ws that follows symbolic
// links in leading directory components within the workspace root, refuses to
// dereference a final symbolic link component, treats a directory at the rule
// path as an available empty source, and reads regular files from a single open
// handle.
func WorkspaceTreeSource(ws worktree.Workspace) TreeSource {
	if ws == nil {
		panic("attr: nil worktree.Workspace in WorkspaceTreeSource is misuse")
	}
	return &workspaceTreeSource{ws: ws}
}

type workspaceTreeSource struct {
	ws worktree.Workspace
}

func (s *workspaceTreeSource) ReadAttrFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("attr: nil context.Context in WorkspaceTreeSource.ReadAttrFile is misuse")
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
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
				return TreeResult{}, err
			}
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
			rc, openErr := s.ws.Open(ctx, relRulePath)
			if openErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(openErr, ctxErr) {
					return TreeResult{}, openErr
				}
				if errors.Is(openErr, worktree.ErrOutsideRoot) {
					return TreeResult{}, openErr
				}
				if errors.Is(openErr, worktree.ErrNoEntry) {
					if attempt == 0 {
						continue
					}
					return TreeResult{Available: false}, nil
				}
				return TreeResult{}, openErr
			}
			data, readErr := io.ReadAll(io.LimitReader(rc, MaxAttrSourceSize))
			closeErr := rc.Close()
			if readErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(readErr, ctxErr) {
					return TreeResult{}, readErr
				}
				return TreeResult{}, readErr
			}
			if closeErr != nil {
				return TreeResult{}, closeErr
			}
			return TreeResult{
				Available: true,
				Data:      data,
			}, nil
		default:
			return TreeResult{Available: false}, nil
		}
	}
	return TreeResult{Available: false}, nil
}

// IndexTreeSource returns a [TreeSource] that reads `.gitattributes` blobs from
// stage 0 (or stage 2 when conflicted) of idx, including paths inside stage-0
// `040000` sparse-directory entries when present.
func IndexTreeSource(idx index.Reader, objs object.Reader) TreeSource {
	if idx == nil {
		panic("attr: nil index.Reader in IndexTreeSource is misuse")
	}
	return &indexTreeSource{idx: idx, objs: objs}
}

// IndexSnapshotSource returns an immutable [TreeSource] backed by a cloned
// snapshot of idx that reads `.gitattributes` blobs from stage 0 (or stage 2
// when conflicted), including paths inside stage-0 `040000` sparse-directory
// entries when present. A nil idx acts as an absent index.
func IndexSnapshotSource(idx *index.Index, objs object.Reader) TreeSource {
	if idx == nil {
		return &indexTreeSource{useStatic: true, objs: objs}
	}
	return &indexTreeSource{
		staticIdx:     idx.Clone(),
		staticPresent: true,
		useStatic:     true,
		objs:          objs,
	}
}

type indexTreeSource struct {
	idx           index.Reader
	staticIdx     *index.Index
	staticPresent bool
	useStatic     bool
	cacheSnap     bool
	objs          object.Reader

	mu     sync.RWMutex
	cached bool
	snap   index.Snapshot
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
			idx:       t.idx,
			objs:      t.objs,
			cacheSnap: true,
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

func (s *indexTreeSource) ReadAttrFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("attr: nil context.Context in IndexTreeSource.ReadAttrFile is misuse")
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

	blob, found, err := index.LookupBlobOrSparseEntry(ctx, idxVal, s.objs, relRulePath, relRulePath)
	if err != nil || !found {
		return TreeResult{Available: false}, err
	}
	data, err := readBlobLimited(ctx, blob)
	if err != nil {
		return TreeResult{}, err
	}
	return TreeResult{
		Available: true,
		Data:      data,
	}, nil
}

// ObjectTreeSource returns a [TreeSource] that resolves `.gitattributes` blobs
// inside root using objs when lazy subtrees or blobs must be loaded.
func ObjectTreeSource(root object.Tree, objs object.Reader) TreeSource {
	return &objectTreeSource{root: root, objs: objs}
}

type objectTreeSource struct {
	root object.Tree
	objs object.Reader
}

func (s *objectTreeSource) ReadAttrFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("attr: nil context.Context in ObjectTreeSource.ReadAttrFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	if s.root == nil {
		return TreeResult{Available: false}, nil
	}
	blob, found, err := object.LookupTreeBlob(ctx, s.root, s.objs, relRulePath, relRulePath)
	if err != nil || !found {
		return TreeResult{Available: false}, err
	}
	data, err := readBlobLimited(ctx, blob)
	if err != nil {
		return TreeResult{}, err
	}
	return TreeResult{
		Available: true,
		Data:      data,
	}, nil
}

func readBlobLimited(ctx context.Context, blob object.Blob) ([]byte, error) {
	rc, err := blob.Open(ctx)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(rc, MaxAttrSourceSize))
	closeErr := rc.Close()
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(readErr, ctxErr) {
			return nil, readErr
		}
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return data, nil
}

// ByteTreeEntry describes an in-memory `.gitattributes` entry supplied to
// [BytesTreeSource].
type ByteTreeEntry struct {
	Data  []byte
	IsDir bool
}

// BytesTreeSource returns an immutable in-memory [TreeSource] backed by a deep
// clone of files (keyed by root-relative rule path such as `".gitattributes"`
// or `"sub/.gitattributes"`).
func BytesTreeSource(files map[string]ByteTreeEntry) TreeSource {
	var cloned map[string]ByteTreeEntry
	if len(files) > 0 {
		cloned = make(map[string]ByteTreeEntry, len(files))
		for k, v := range files {
			cloned[k] = ByteTreeEntry{
				Data:  slices.Clone(v.Data),
				IsDir: v.IsDir,
			}
		}
	}
	return &bytesTreeSource{files: cloned}
}

type bytesTreeSource struct {
	files map[string]ByteTreeEntry
}

func (s *bytesTreeSource) ReadAttrFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("attr: nil context.Context in BytesTreeSource.ReadAttrFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}
	ent, ok := s.files[relRulePath]
	if !ok {
		return TreeResult{Available: false}, nil
	}
	if ent.IsDir {
		return TreeResult{
			Available: true,
		}, nil
	}
	return TreeResult{
		Available: true,
		Data:      slices.Clone(ent.Data),
	}, nil
}

// FallbackTreeSource composes sources in priority order: at each rule path it
// returns the first available source (including an empty readable file or a
// directory), proceeding past absent, final-symlink, and size-skipped sources
// while stopping immediately on any read error.
func FallbackTreeSource(sources ...TreeSource) TreeSource {
	var active []TreeSource
	for _, src := range sources {
		if src != nil {
			active = append(active, src)
		}
	}
	return &fallbackTreeSource{sources: active}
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

func (s *fallbackTreeSource) ReadAttrFile(ctx context.Context, relRulePath string) (TreeResult, error) {
	if ctx == nil {
		panic("attr: nil context.Context in FallbackTreeSource.ReadAttrFile is misuse")
	}
	if err := worktree.ValidatePath(relRulePath, false); err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}

	var diags []Diagnostic
	for _, src := range s.sources {
		res, err := src.ReadAttrFile(ctx, relRulePath)
		if err != nil {
			return TreeResult{}, err
		}
		diags = append(diags, res.Diagnostics...)
		if !res.Available {
			continue
		}
		if len(res.Data) >= MaxAttrSourceSize {
			diags = append(diags, Diagnostic{
				Kind:       DiagOversizedSource,
				SourceKind: SourceTree,
				Source:     relRulePath,
				Detail:     "attribute source exceeds maximum size",
			})
			continue
		}
		return TreeResult{
			Available:   true,
			Data:        res.Data,
			Diagnostics: diags,
		}, nil
	}
	return TreeResult{
		Available:   false,
		Diagnostics: diags,
	}, nil
}

// SourceData holds the raw content returned by a root-scoped attribute [Source].
type SourceData struct {
	Present bool
	Data    []byte
}

// Source represents a root-scoped attribute rule source such as
// repository-local `info/attributes`, user attributes, system attributes, or
// caller-supplied bytes.
type Source interface {
	Kind() SourceKind
	Name() string
	ReadSource(ctx context.Context) (SourceData, error)
}

// NewBytesSource returns an immutable root-scoped [Source] backed by a deep
// clone of data.
func NewBytesSource(kind SourceKind, name string, data []byte) Source {
	return &bytesSource{
		kind: kind,
		name: name,
		data: slices.Clone(data),
	}
}

type bytesSource struct {
	kind SourceKind
	name string
	data []byte
}

func (s *bytesSource) Kind() SourceKind { return s.kind }
func (s *bytesSource) Name() string     { return s.name }

func (s *bytesSource) ReadSource(ctx context.Context) (SourceData, error) {
	if ctx == nil {
		panic("attr: nil context.Context in Source.ReadSource is misuse")
	}
	if err := ctx.Err(); err != nil {
		return SourceData{}, err
	}
	if !s.kind.Valid() {
		return SourceData{}, fmt.Errorf("invalid attribute source kind %v", s.kind)
	}
	return SourceData{
		Present: true,
		Data:    slices.Clone(s.data),
	}, nil
}

// NewSource returns a root-scoped [Source] that invokes read on demand.
func NewSource(
	kind SourceKind,
	name string,
	read func(ctx context.Context) (SourceData, error),
) Source {
	if read == nil {
		panic("attr: nil read function in NewSource is misuse")
	}
	return &funcSource{
		kind: kind,
		name: name,
		read: read,
	}
}

type funcSource struct {
	kind SourceKind
	name string
	read func(ctx context.Context) (SourceData, error)
}

func (s *funcSource) Kind() SourceKind { return s.kind }
func (s *funcSource) Name() string     { return s.name }

func (s *funcSource) ReadSource(ctx context.Context) (SourceData, error) {
	if ctx == nil {
		panic("attr: nil context.Context in Source.ReadSource is misuse")
	}
	if err := ctx.Err(); err != nil {
		return SourceData{}, err
	}
	if !s.kind.Valid() {
		return SourceData{}, fmt.Errorf("invalid attribute source kind %v", s.kind)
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
