package objcommitgraph

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

const maxConsistentReadAttempts = 8

var errStoreClosed = fmt.Errorf("objcommitgraph: commit-graph store is closed: %w", fs.ErrClosed)

type sourceReader struct {
	reader filetree.Reader
	closer io.Closer
	owns   bool
	local  bool
	prefix string
}

func (sr sourceReader) location(relPath string) string {
	if sr.local || sr.prefix == "" {
		return relPath
	}
	return sr.prefix + "/" + relPath
}

type cachedGraphSnapshot struct {
	graph commitgraph.Graph
}

// Store is a directory commit-graph v1 accelerator and maintenance brick over a
// local [filetree.Tree], ordered read-only alternate [filetree.Reader] sources,
// an authoritative [object.Reader], and an optional [shallow.Source].
type Store struct {
	format     object.Format
	tree       filetree.Tree
	ownsTree   bool
	sources    []sourceReader
	base       object.Reader
	shallowSrc shallow.Source
	opts       Options
	reader     *commitgraph.Reader

	closed atomic.Bool

	cacheMu         sync.Mutex
	invalidationGen atomic.Uint64
	cache           atomic.Pointer[cachedGraphSnapshot]
}

var (
	_ object.Formatter             = (*Store)(nil)
	_ object.Reader                = (*Store)(nil)
	_ object.BoundObjectReader     = (*Store)(nil)
	_ object.StoreUnwrapper        = (*Store)(nil)
	_ object.CapabilityInterceptor = (*Store)(nil)
	_ revision.GraphAccelerator    = (*Store)(nil)
	_ commitgraph.Source           = (*Store)(nil)
	_ CommitGraphWriter            = (*Store)(nil)
	_ io.Closer                    = (*Store)(nil)
)

// OpenFile explicitly opens and validates a single commit-graph v1 file at path
// in tree against format, reporting [*object.FormatMismatchError] when the
// file's recognized hash identifier disagrees with format.
func OpenFile(
	ctx context.Context,
	tree filetree.Reader,
	path string,
	format object.Format,
) (*commitgraph.File, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if _, err := filetree.ValidatePath(path, false); err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "filetree.Reader",
			Subject:    "objcommitgraph.OpenFile",
		}
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, _, present, err := readConsistentFile(ctx, tree, path)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, &filetree.NoEntryError{Path: path, Reason: "commit-graph file does not exist"}
	}
	return commitgraph.OpenFileAt(format, data, path)
}

// Open opens an OS-backed commit-graph [Store] rooted at objectsDir with
// ordered read-only alternateDirs, hash format, authoritative base reader,
// optional shallowSrc, and opts.
func Open(
	ctx context.Context,
	objectsDir string,
	alternateDirs []string,
	format object.Format,
	base object.Reader,
	shallowSrc shallow.Source,
	opts Options,
) (*Store, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if err := validateHostDirPath(objectsDir); err != nil {
		return nil, err
	}
	for _, altDir := range alternateDirs {
		if err := validateHostDirPath(altDir); err != nil {
			return nil, err
		}
	}
	if base == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objcommitgraph.Open",
		}
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if err := validateBaseFormat(format, base); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	osTree, err := filetree.OpenOS(objectsDir, filetree.OSOptions{
		Perm:       opts.Perm,
		CreateRoot: opts.CreateParents,
	})
	if err != nil {
		return nil, translateTreeError(objectsDir, err)
	}

	sources := make([]sourceReader, 0, 1+len(alternateDirs))
	sources = append(sources, sourceReader{
		reader: osTree,
		closer: osTree,
		owns:   true,
		local:  true,
	})

	closeOwned := func() {
		for _, sr := range sources {
			if sr.owns && sr.closer != nil {
				_ = sr.closer.Close()
			}
		}
	}

	for _, altDir := range alternateDirs {
		altTree, aErr := filetree.OpenOS(altDir, filetree.OSOptions{
			Perm:       opts.Perm,
			CreateRoot: false,
		})
		if aErr != nil {
			closeOwned()
			return nil, translateTreeError(altDir, aErr)
		}
		sources = append(sources, sourceReader{
			reader: altTree,
			closer: altTree,
			owns:   true,
			local:  false,
			prefix: filepath.ToSlash(altDir),
		})
	}

	s, err := openWithSources(ctx, osTree, true, sources, format, base, shallowSrc, opts)
	if err != nil {
		closeOwned()
		return nil, err
	}
	return s, nil
}

// OpenTree opens a commit-graph [Store] over an existing confined [filetree.Tree]
// and ordered read-only alternateTrees without taking Close ownership of them.
func OpenTree(
	ctx context.Context,
	tree filetree.Tree,
	alternateTrees []filetree.Reader,
	format object.Format,
	base object.Reader,
	shallowSrc shallow.Source,
	opts Options,
) (*Store, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if tree == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "filetree.Tree",
			Subject:    "objcommitgraph.OpenTree",
		}
	}
	for _, alt := range alternateTrees {
		if alt == nil {
			return nil, &object.CapabilityUnavailableError{
				Capability: "filetree.Reader",
				Subject:    "objcommitgraph.OpenTree",
			}
		}
	}
	if base == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objcommitgraph.OpenTree",
		}
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if err := validateBaseFormat(format, base); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sources := make([]sourceReader, 0, 1+len(alternateTrees))
	sources = append(sources, sourceReader{
		reader: tree,
		owns:   false,
		local:  true,
	})
	for i, alt := range alternateTrees {
		sources = append(sources, sourceReader{
			reader: alt,
			owns:   false,
			local:  false,
			prefix: fmt.Sprintf("alternate[%d]", i),
		})
	}
	return openWithSources(ctx, tree, false, sources, format, base, shallowSrc, opts)
}

func openWithSources(
	ctx context.Context,
	tree filetree.Tree,
	ownsTree bool,
	sources []sourceReader,
	format object.Format,
	base object.Reader,
	shallowSrc shallow.Source,
	opts Options,
) (*Store, error) {
	if fn, ok := shallowSrc.(shallow.SourceFunc); ok && fn == nil {
		shallowSrc = nil
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		opts.Clock = nil
	}

	if shallowSrc != nil {
		if _, err := shallow.ResolveBoundary(ctx, format, shallowSrc, nil); err != nil {
			return nil, err
		}
	}

	s := &Store{
		format:     format,
		tree:       tree,
		ownsTree:   ownsTree,
		sources:    sources,
		base:       base,
		shallowSrc: shallowSrc,
		opts:       opts,
	}
	r, err := commitgraph.WrapReader(base, s, opts.readerOptions(format, shallowSrc))
	if err != nil {
		return nil, err
	}
	s.reader = r

	if !opts.DeferInitialDiscovery {
		// Resolve initial discovery so file-opening errors under DamageError surface at Open.
		if _, err := s.CommitGraph(ctx); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Format returns the object hash format served by s.
func (s *Store) Format() object.Format {
	if s == nil {
		return object.FormatUnset
	}
	return s.format
}

// UnwrapStore returns the underlying authoritative [object.Reader] wrapped by s.
func (s *Store) UnwrapStore() object.Reader {
	if s == nil {
		return nil
	}
	return s.base
}

// Close closes s and any owned [filetree.Tree] handles opened by [Open].
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	if s.closed.Swap(true) {
		return nil
	}

	s.InvalidateCache()

	var firstErr error
	for _, sr := range s.sources {
		if sr.owns && sr.closer != nil {
			if err := sr.closer.Close(); err != nil && firstErr == nil {
				firstErr = translateTreeError(sr.prefix, err)
			}
		}
	}
	return firstErr
}

func (s *Store) now() time.Time {
	if s != nil && s.opts.Clock != nil {
		return s.opts.Clock.Now()
	}
	return time.Now()
}

func (s *Store) checkClosed(location string) error {
	if s == nil {
		return &object.CapabilityUnavailableError{
			Capability: "objcommitgraph.Store",
			Subject:    location,
		}
	}
	if s.closed.Load() || s.tree == nil {
		return &object.StorageFailureError{
			Location: location,
			Cause:    errStoreClosed,
		}
	}
	return nil
}

// InvalidateCache clears the cached commit-graph snapshot so subsequent reads
// rediscover on-disk commit-graph files across local and alternate sources.
func (s *Store) InvalidateCache() {
	if s == nil {
		return
	}
	s.cacheMu.Lock()
	s.invalidationGen.Add(1)
	s.cache.Store(nil)
	s.cacheMu.Unlock()
}

// Refresh invalidates the cached commit-graph snapshot and immediately
// rediscovers the active commit-graph across local and alternate sources.
func (s *Store) Refresh(ctx context.Context) error {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return &object.CapabilityUnavailableError{
			Capability: "objcommitgraph.Store",
			Subject:    "objcommitgraph.Store.Refresh",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return err
	}
	s.InvalidateCache()
	_, err := s.CommitGraph(ctx)
	return err
}

// Object implements [object.Reader], serving accelerated commit projections when
// a valid commit-graph covers id and falling back to the underlying reader otherwise.
func (s *Store) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return s.ObjectBoundTo(ctx, id, nil)
}

// ObjectBoundTo reads id from s and binds outgoing object references on the
// returned [object.Object] directly to bound (or s when bound is nil).
func (s *Store) ObjectBoundTo(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objcommitgraph.Store.Object",
		}
	}
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if bound == nil {
		bound = s
	}
	return s.reader.ObjectBoundTo(ctx, id, bound)
}

// CommitterTime implements [revision.GraphAccelerator].
func (s *Store) CommitterTime(ctx context.Context, id object.ID) (int64, bool, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return 0, false, &object.CapabilityUnavailableError{
			Capability: "revision.GraphAccelerator",
			Subject:    "objcommitgraph.Store.CommitterTime",
		}
	}
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return 0, false, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return 0, false, object.AttachSourceErrorID(id, err)
	}
	return s.reader.CommitterTime(ctx, id)
}

func hasShallowSource(src shallow.Source) bool {
	if src == nil {
		return false
	}
	if fn, ok := src.(shallow.SourceFunc); ok && fn == nil {
		return false
	}
	return true
}

type storeShallowSource struct {
	s *Store
}

func (ss storeShallowSource) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ss.s.checkClosed(SingleGraphPath); err != nil {
		return nil, err
	}
	return shallow.ResolveBoundary(ctx, ss.s.format, ss.s.shallowSrc, nil)
}

// InterceptedCapabilities conditionally exposes a [shallow.Source]
// when s was opened with a non-nil shallowSrc, preserving underlying store
// capabilities and decorator ordering when unset.
func (s *Store) InterceptedCapabilities() []any {
	if s == nil || !hasShallowSource(s.shallowSrc) {
		return nil
	}
	return []any{storeShallowSource{s: s}}
}

func (s *Store) shallowBoundary(ctx context.Context) ([]object.ID, error) {
	return shallow.ResolveBoundary(ctx, s.format, s.shallowSrc, s.base)
}

// CommitGeneration implements [revision.GraphAccelerator].
func (s *Store) CommitGeneration(ctx context.Context, id object.ID) (uint32, uint64, bool, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return 0, 0, false, &object.CapabilityUnavailableError{
			Capability: "revision.GraphAccelerator",
			Subject:    "objcommitgraph.Store.CommitGeneration",
		}
	}
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return 0, 0, false, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return 0, 0, false, object.AttachSourceErrorID(id, err)
	}
	return s.reader.CommitGeneration(ctx, id)
}

// MayContainChangedPath implements [revision.GraphAccelerator].
func (s *Store) MayContainChangedPath(ctx context.Context, id object.ID, path string) (bool, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return true, &object.CapabilityUnavailableError{
			Capability: "revision.GraphAccelerator",
			Subject:    "objcommitgraph.Store.MayContainChangedPath",
		}
	}
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return true, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return true, object.AttachSourceErrorID(id, err)
	}
	return s.reader.MayContainChangedPath(ctx, id, path)
}

// CommitGraph implements [commitgraph.Source], returning the cached active
// [commitgraph.Graph] snapshot and discovering from storage on first access or
// after [Store.InvalidateCache], [Store.Refresh], [Store.Write], or [Store.Expire].
func (s *Store) CommitGraph(ctx context.Context) (commitgraph.Graph, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "commitgraph.Source",
			Subject:    "objcommitgraph.Store.CommitGraph",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return nil, err
	}

	if snap := s.cache.Load(); snap != nil {
		return snap.graph, nil
	}

	genBefore := s.invalidationGen.Load()
	g, err := s.discoverGraph(ctx, s.opts.Damage)
	if err != nil {
		return nil, err
	}
	s.cacheMu.Lock()
	if !s.closed.Load() && s.invalidationGen.Load() == genBefore {
		s.cache.Store(&cachedGraphSnapshot{graph: g})
	}
	s.cacheMu.Unlock()
	return g, nil
}

func (s *Store) discoverGraph(
	ctx context.Context,
	damage commitgraph.DamagePolicy,
) (commitgraph.Graph, error) {
	for _, sr := range s.sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// 1. Prefer info/commit-graph over info/commit-graphs/commit-graph-chain within each source.
		singleLoc := sr.location(SingleGraphPath)
		singleData, _, singlePresent, err := readConsistentFile(ctx, sr.reader, SingleGraphPath)
		if err != nil {
			return nil, translateTreeError(singleLoc, err)
		}
		if singlePresent {
			f, fErr := openDirectoryLayerFile(s.format, singleData, singleLoc)
			if fErr == nil && f.NumBaseGraphs() > 0 {
				fErr = &object.CorruptError{
					Location: singleLoc,
					Detail:   "standalone commit-graph file declares non-zero base graph count",
				}
			}
			if fErr == nil {
				return f, nil
			}
			if damage == commitgraph.DamageError {
				return nil, fErr
			}
		}

		// 2. Try info/commit-graphs/commit-graph-chain in this source.
		chainLoc := sr.location(ChainFilePath)
		chainData, _, chainPresent, err := readConsistentFile(ctx, sr.reader, ChainFilePath)
		if err != nil {
			return nil, translateTreeError(chainLoc, err)
		}
		if !chainPresent {
			continue
		}

		checksums, pErr := commitgraph.ParseChainFile(s.format, chainData, chainLoc)
		if pErr != nil {
			if damage == commitgraph.DamageError {
				return nil, toCorruptError(chainLoc, pErr)
			}
			continue
		}

		chain, cErr := s.resolveChainLayers(ctx, checksums, damage)
		if cErr != nil {
			return nil, cErr
		}
		if chain != nil {
			return chain, nil
		}
	}

	return nil, nil
}

func (s *Store) resolveChainLayers(
	ctx context.Context,
	checksums []object.ID,
	damage commitgraph.DamagePolicy,
) (*commitgraph.Chain, error) {
	inputs := make([]commitgraph.LayerInput, 0, len(checksums))

	for _, csum := range checksums {
		relLayer := LayerFilePath(csum)
		var (
			loadedFile  *commitgraph.File
			loadedLoc   string
			loadedLocal bool
			firstBadErr error
		)

		// search local store first, then alternates in order.
		for _, lSR := range s.sources {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			loc := lSR.location(relLayer)
			data, _, present, err := readConsistentFile(ctx, lSR.reader, relLayer)
			if err != nil {
				return nil, translateTreeError(loc, err)
			}
			if !present {
				continue
			}

			f, fErr := openDirectoryLayerFile(s.format, data, loc)
			if fErr == nil && f.Checksum() != csum {
				fErr = &object.CorruptError{
					Location: loc,
					Detail:   fmt.Sprintf("layer trailer checksum %s does not match chain checksum %s", f.Checksum(), csum),
				}
			}
			if fErr != nil {
				if damage == commitgraph.DamageError {
					return nil, fErr
				}
				if firstBadErr == nil {
					firstBadErr = fErr
				}
				continue
			}

			loadedFile = f
			loadedLoc = loc
			loadedLocal = lSR.local
			break
		}

		if loadedFile == nil {
			if damage == commitgraph.DamageError {
				if firstBadErr != nil {
					return nil, firstBadErr
				}
				return nil, &object.CorruptError{
					Location: relLayer,
					Detail:   fmt.Sprintf("missing commit-graph chain layer %s", csum),
				}
			}
			return nil, nil
		}

		inputs = append(inputs, commitgraph.LayerInput{
			File:     loadedFile,
			Location: loadedLoc,
			Local:    loadedLocal,
		})
	}

	chain, err := commitgraph.OpenChain(s.format, inputs)
	if err != nil {
		if damage == commitgraph.DamageError {
			var ce *object.CorruptError
			if errors.As(err, &ce) && ce.Location != "" {
				return nil, ce
			}
			loc := inputs[len(inputs)-1].Location
			return nil, toCorruptError(loc, err)
		}
		return nil, nil
	}
	return chain, nil
}

// VerifyCommitGraph satisfies [commitgraph.StoreVerifier] by delegating to [Store.Verify].
func (s *Store) VerifyCommitGraph(ctx context.Context, opts commitgraph.VerifyOptions) (commitgraph.VerifyReport, error) {
	return s.Verify(ctx, opts)
}

// VerifyLocal inspects only s's primary (local) object directory for
// `info/commit-graph` or `info/commit-graphs/commit-graph-chain`, resolving any
// referenced split-chain base layers across s's configured sources without
// falling through to verify an alternate directory's top-level graph.
func (s *Store) VerifyLocal(ctx context.Context, opts commitgraph.VerifyOptions) (commitgraph.VerifyReport, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return commitgraph.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "objcommitgraph.Store",
			Subject:    "objcommitgraph.Store.VerifyLocal",
		}
	}
	if err := ctx.Err(); err != nil {
		return commitgraph.VerifyReport{}, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return commitgraph.VerifyReport{}, err
	}
	if len(s.sources) == 0 {
		return commitgraph.VerifyReport{Absent: true}, nil
	}
	sr := s.sources[0]
	singleLoc := sr.location(SingleGraphPath)
	singleData, _, singlePresent, err := readConsistentFile(ctx, sr.reader, SingleGraphPath)
	if err != nil {
		return commitgraph.VerifyReport{}, translateTreeError(singleLoc, err)
	}
	if singlePresent {
		return commitgraph.VerifyBytesAgainstObjects(ctx, s.format, singleData, singleLoc, s.base, opts)
	}

	chainLoc := sr.location(ChainFilePath)
	chainData, _, chainPresent, err := readConsistentFile(ctx, sr.reader, ChainFilePath)
	if err != nil {
		return commitgraph.VerifyReport{}, translateTreeError(chainLoc, err)
	}
	if chainPresent {
		loader := commitgraph.LayerLoaderFunc(func(ctx context.Context, csum object.ID) (commitgraph.RawLayerData, error) {
			relLayer := LayerFilePath(csum)
			for _, lSR := range s.sources {
				if err := ctx.Err(); err != nil {
					return commitgraph.RawLayerData{}, err
				}
				loc := lSR.location(relLayer)
				data, _, present, rErr := readConsistentFile(ctx, lSR.reader, relLayer)
				if rErr != nil {
					return commitgraph.RawLayerData{}, translateTreeError(loc, rErr)
				}
				if present {
					return commitgraph.RawLayerData{
						ExpectedChecksum: csum,
						Location:         loc,
						Data:             data,
					}, nil
				}
			}
			return commitgraph.RawLayerData{
				ExpectedChecksum: csum,
				Location:         relLayer,
				Missing:          true,
			}, nil
		})
		return commitgraph.VerifyChainBytesAgainstObjects(ctx, s.format, chainData, chainLoc, loader, s.base, opts)
	}
	return commitgraph.VerifyReport{Absent: true}, nil
}

// Verify inspects the discovered commit-graph file or split chain structurally
// and against authoritative objects in s, returning findings as data without
// modifying any file.
func (s *Store) Verify(ctx context.Context, opts commitgraph.VerifyOptions) (commitgraph.VerifyReport, error) {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if s == nil {
		return commitgraph.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "objcommitgraph.Store",
			Subject:    "objcommitgraph.Store.Verify",
		}
	}
	if err := ctx.Err(); err != nil {
		return commitgraph.VerifyReport{}, err
	}
	if err := s.checkClosed(SingleGraphPath); err != nil {
		return commitgraph.VerifyReport{}, err
	}

	for _, sr := range s.sources {
		if err := ctx.Err(); err != nil {
			return commitgraph.VerifyReport{}, err
		}

		singleLoc := sr.location(SingleGraphPath)
		singleData, _, singlePresent, err := readConsistentFile(ctx, sr.reader, SingleGraphPath)
		if err != nil {
			return commitgraph.VerifyReport{}, translateTreeError(singleLoc, err)
		}
		if singlePresent {
			return commitgraph.VerifyBytesAgainstObjects(ctx, s.format, singleData, singleLoc, s.base, opts)
		}

		chainLoc := sr.location(ChainFilePath)
		chainData, _, chainPresent, err := readConsistentFile(ctx, sr.reader, ChainFilePath)
		if err != nil {
			return commitgraph.VerifyReport{}, translateTreeError(chainLoc, err)
		}
		if chainPresent {
			loader := commitgraph.LayerLoaderFunc(func(ctx context.Context, csum object.ID) (commitgraph.RawLayerData, error) {
				relLayer := LayerFilePath(csum)
				for _, lSR := range s.sources {
					if err := ctx.Err(); err != nil {
						return commitgraph.RawLayerData{}, err
					}
					loc := lSR.location(relLayer)
					data, _, present, rErr := readConsistentFile(ctx, lSR.reader, relLayer)
					if rErr != nil {
						return commitgraph.RawLayerData{}, translateTreeError(loc, rErr)
					}
					if present {
						return commitgraph.RawLayerData{
							ExpectedChecksum: csum,
							Location:         loc,
							Data:             data,
						}, nil
					}
				}
				return commitgraph.RawLayerData{
					ExpectedChecksum: csum,
					Location:         relLayer,
					Missing:          true,
				}, nil
			})
			return commitgraph.VerifyChainBytesAgainstObjects(ctx, s.format, chainData, chainLoc, loader, s.base, opts)
		}
	}

	return commitgraph.VerifyReport{Absent: true}, nil
}

// openDirectoryLayerFile maps header hash-format mismatches on
// directory-discovered files to *object.CorruptError rather than
// FormatMismatchError.
func openDirectoryLayerFile(format object.Format, data []byte, location string) (*commitgraph.File, error) {
	f, err := commitgraph.OpenFileAt(format, data, location)
	if err != nil {
		return nil, toCorruptError(location, err)
	}
	return f, nil
}

func toCorruptError(location string, err error) *object.CorruptError {
	var ce *object.CorruptError
	if errors.As(err, &ce) && ce != nil {
		cp := *ce
		if cp.Location == "" {
			cp.Location = location
		}
		return &cp
	}
	return &object.CorruptError{
		Location: location,
		Detail:   err.Error(),
	}
}

func readConsistentFile(
	ctx context.Context,
	r filetree.Reader,
	relPath string,
) ([]byte, filetree.EntryInfo, bool, error) {
	for range maxConsistentReadAttempts {
		if err := ctx.Err(); err != nil {
			return nil, filetree.EntryInfo{}, false, err
		}
		infoBefore, err := r.Lstat(ctx, relPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				return nil, filetree.EntryInfo{}, false, nil
			}
			return nil, filetree.EntryInfo{}, false, err
		}
		if infoBefore.Kind != filetree.KindRegular {
			return nil, filetree.EntryInfo{}, false, &object.StorageFailureError{
				Location: relPath,
				Cause:    fmt.Errorf("commit-graph path %q has non-regular kind %s", relPath, infoBefore.Kind),
			}
		}

		data, err := r.ReadFile(ctx, relPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				continue
			}
			return nil, filetree.EntryInfo{}, false, err
		}

		infoAfter, err := r.Lstat(ctx, relPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				continue
			}
			return nil, filetree.EntryInfo{}, false, err
		}
		if sameEntrySnapshot(infoBefore, infoAfter, len(data)) {
			return data, infoAfter, true, nil
		}
	}
	return nil, filetree.EntryInfo{}, false, &object.StorageFailureError{
		Location: relPath,
		Cause:    errors.New("commit-graph file concurrently replaced across bounded read attempts"),
	}
}

func sameEntryMetadata(a, b filetree.EntryInfo) bool {
	if a.Kind != b.Kind || a.Size != b.Size {
		return false
	}
	if a.HasIdentity != b.HasIdentity {
		return false
	}
	if a.HasIdentity && !filetree.SameFile(a, b) {
		return false
	}
	if a.HasModTime && b.HasModTime && !a.ModTime.Equal(b.ModTime) {
		return false
	}
	if a.HasChangeTime && b.HasChangeTime && !a.ChangeTime.Equal(b.ChangeTime) {
		return false
	}
	return true
}

func sameEntrySnapshot(before, after filetree.EntryInfo, readLen int) bool {
	if after.Kind != filetree.KindRegular {
		return false
	}
	if before.Size != after.Size || before.Size != uint64(readLen) {
		return false
	}
	return sameEntryMetadata(before, after)
}

func translateTreeError(location string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, object.ErrOutcomeUnknown) || errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrLockHeld) || errors.Is(err, object.ErrCorrupt) {
		return err
	}
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindOutsideRoot:
		return err
	case filetree.KindLockHeld:
		return &object.LockHeldError{Lock: location}
	case filetree.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{
			Subject:         location,
			RenameCompleted: c.RenameCompleted,
			Cause:           cmp.Or(c.CombinedCause(), errors.New(err.Error())),
		}
	default:
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{
				Location:   location,
				Cause:      c.CleanupErr,
				PriorCause: c.PriorErr,
			}
		}
		return &object.StorageFailureError{
			Location: location,
			Cause:    cmp.Or(c.CombinedCause(), errors.New(err.Error())),
		}
	}
}
