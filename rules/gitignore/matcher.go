// Package gitignore evaluates Git ignore rule sets across caller-supplied
// inline patterns, in-tree .gitignore files (from a confined file tree, index
// snapshot, object tree, byte map, or ordered fallback), repository-local
// info/exclude rules, and user or explicit external ignore sources, satisfying
// [worktree.Ignore] while reporting deciding [Origin] metadata and structured
// [Diagnostic] records.
//
// [NewMatcher] recognizes statically immutable rule sources ([BytesTreeSource],
// [NewBytesSource], and [FallbackTreeSource] over immutable sources) so
// compiled pattern lists are reused across queries without per-query reparsing,
// and attaches a per-query index snapshot cache only when a live index-backed
// [TreeSource] is configured.
package gitignore

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/worktree"
)

// Options configures a [Matcher] rule set.
type Options struct {
	// Tree supplies in-tree .gitignore files rooted at each containing
	// directory. When nil, no in-tree .gitignore files are consulted.
	Tree TreeSource

	// InlineSources supplies caller-provided pattern lists evaluated at the
	// highest precedence level, with later entries outranking earlier ones.
	InlineSources []InlineSource

	// ExternalSources supplies repository-local, user, and explicit external
	// ignore sources evaluated below in-tree .gitignore files, with later
	// entries outranking earlier ones.
	ExternalSources []Source

	// CaseFold enables ASCII case-insensitive pattern and directory-base matching.
	CaseFold bool

	// CacheSources caches compiled in-tree .gitignore rule lists and their
	// diagnostics across queries on the same [Matcher], and snapshots dynamic
	// external sources at assembly time. When false, file-backed and
	// callback-backed sources are read fresh per query.
	CacheSources bool
}

// DefaultOptions returns the default [Options] value (case-sensitive matching
// with uncached live source reads).
func DefaultOptions() Options {
	return Options{}
}

// Result reports the ignore classification, deciding [Origin] (when any rule
// matched, including a winning '!' inclusion), and non-fatal [Diagnostic]
// records collected from sources consulted for the query.
type Result struct {
	Ignored     bool
	HasOrigin   bool
	Origin      Origin
	Diagnostics []Diagnostic
}

type compiledFrame struct {
	kind   SourceKind
	source string
	list   *wildmatch.PathPatternList
}

type externalSlot struct {
	mu       sync.RWMutex
	kind     SourceKind
	source   string
	compiled *wildmatch.PathPatternList
	dynamic  Source
	hasMemo  bool
	memoRaw  []byte
	memoList *wildmatch.PathPatternList
}

type cachedTreeFrame struct {
	list        *wildmatch.PathPatternList
	diagnostics []Diagnostic
}

type cachedIgnoreDir struct {
	ancestorExcluded bool
	excludedOrigin   Origin
	treeFrames       []compiledFrame
	diagnostics      []Diagnostic
}

type liveTreeMemo struct {
	raw  []byte
	list *wildmatch.PathPatternList
}

// Matcher evaluates assembled ignore rules over workspace-relative tree paths
// and implements [worktree.Ignore].
//
// A Matcher is safe for concurrent use across goroutines.
type Matcher struct {
	tree            TreeSource
	inlineFrames    []compiledFrame
	staticExtFrames []compiledFrame
	externalSlots   []externalSlot
	caseFold        bool
	cacheSources    bool
	needsIdxCache   bool

	cacheMu   sync.RWMutex
	treeCache map[string]cachedTreeFrame
	dirCache  map[string]cachedIgnoreDir
	liveMemo  map[string]liveTreeMemo
}

var _ worktree.Ignore = (*Matcher)(nil)

// NewMatcher validates and assembles an ignore [Matcher] from opts.
//
// NewMatcher panics if ctx is nil.
func NewMatcher(ctx context.Context, opts Options) (*Matcher, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in NewMatcher is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var inlineFrames []compiledFrame
	if len(opts.InlineSources) > 0 {
		inlineFrames = make([]compiledFrame, len(opts.InlineSources))
		for i, inl := range opts.InlineSources {
			inlineFrames[i] = compiledFrame{
				kind:   SourceInline,
				source: inl.Name,
				list: wildmatch.ParseInlinePatterns(inl.Patterns, wildmatch.PathPatternOptions{
					BasePrefix: "",
					CaseFold:   opts.CaseFold,
				}),
			}
		}
	}

	var externalSlots []externalSlot
	allExtStatic := true
	for _, src := range opts.ExternalSources {
		if src == nil {
			continue
		}
		kind := src.Kind()
		if !kind.Valid() {
			return nil, fmt.Errorf("gitignore: invalid source kind %v for %q", kind, src.Name())
		}
		pl, err := compileExternalSource(ctx, src, opts.CaseFold)
		if err != nil {
			return nil, err
		}
		_, isStaticBytes := src.(*bytesSource)
		if opts.CacheSources || isStaticBytes {
			externalSlots = append(externalSlots, externalSlot{
				kind:     kind,
				source:   src.Name(),
				compiled: pl,
			})
		} else {
			allExtStatic = false
			externalSlots = append(externalSlots, externalSlot{
				kind:    kind,
				source:  src.Name(),
				dynamic: src,
			})
		}
	}

	var staticExtFrames []compiledFrame
	if allExtStatic && len(externalSlots) > 0 {
		staticExtFrames = make([]compiledFrame, len(externalSlots))
		for i := range externalSlots {
			staticExtFrames[i] = compiledFrame{
				kind:   externalSlots[i].kind,
				source: externalSlots[i].source,
				list:   externalSlots[i].compiled,
			}
		}
		externalSlots = nil
	}

	treeSrc := opts.Tree
	effectiveCache := opts.CacheSources || (allExtStatic && isImmutableTreeSource(treeSrc))
	needsIdxCache := !effectiveCache && (len(externalSlots) > 0 || treeSourceMayReadLiveIndex(treeSrc))
	var treeCache map[string]cachedTreeFrame
	var dirCache map[string]cachedIgnoreDir
	var liveMemo map[string]liveTreeMemo
	if effectiveCache {
		dirCache = make(map[string]cachedIgnoreDir)
		if treeSrc != nil {
			if opts.CacheSources {
				treeSrc = cacheIndexTreeSources(treeSrc)
			}
			treeCache = make(map[string]cachedTreeFrame)
		}
	} else if treeSrc != nil {
		liveMemo = make(map[string]liveTreeMemo)
	}

	return &Matcher{
		tree:            treeSrc,
		inlineFrames:    inlineFrames,
		staticExtFrames: staticExtFrames,
		externalSlots:   externalSlots,
		caseFold:        opts.CaseFold,
		cacheSources:    effectiveCache,
		needsIdxCache:   needsIdxCache,
		treeCache:       treeCache,
		dirCache:        dirCache,
		liveMemo:        liveMemo,
	}, nil
}

func compileExternalSource(ctx context.Context, src Source, caseFold bool) (*wildmatch.PathPatternList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sd, err := src.ReadSource(ctx)
	if err != nil {
		return nil, err
	}
	if !sd.Present {
		return nil, nil
	}
	effSize, exceeded := EffectiveSourceSize(sd.Data, sd.ActualSize)
	if exceeded {
		return nil, &LimitExceededError{
			Source: src.Name(),
			Size:   effSize,
			Limit:  MaxIgnoreSourceSize,
		}
	}
	if sd.ActualSize > int64(len(sd.Data)) {
		return nil, fmt.Errorf("gitignore: truncated source data (%d of %d bytes) for %q", len(sd.Data), sd.ActualSize, src.Name())
	}
	return wildmatch.ParsePathPatterns(sd.Data, wildmatch.PathPatternOptions{
		BasePrefix: "",
		CaseFold:   caseFold,
	}), nil
}

// IsIgnored implements [worktree.Ignore] by delegating to [Matcher.Check] and
// returning [Result.Ignored].
func (m *Matcher) IsIgnored(ctx context.Context, path string, isDir bool) (bool, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in Matcher.IsIgnored is misuse")
	}
	res, err := m.Check(ctx, path, isDir)
	if err != nil {
		return false, err
	}
	return res.Ignored, nil
}

func parentDir(path string) string {
	if idx := strings.LastIndexByte(path, '/'); idx >= 0 {
		return path[:idx]
	}
	return ""
}

// Check evaluates whether workspace-relative path (with directory subject kind
// isDir) is ignored, returning the deciding [Origin] and any [Diagnostic]
// records collected while loading the required sources.
//
// Check panics if ctx is nil.
func (m *Matcher) Check(ctx context.Context, path string, isDir bool) (Result, error) {
	if ctx == nil {
		panic("gitignore: nil context.Context in Matcher.Check is misuse")
	}
	if err := worktree.ValidatePath(path, false); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if m == nil {
		return Result{}, nil
	}

	if m.cacheSources {
		dirState, err := m.resolveDirCached(ctx, parentDir(path), path)
		if err != nil {
			return Result{}, err
		}
		diags := slices.Clone(dirState.diagnostics)
		if dirState.ancestorExcluded {
			return Result{
				Ignored:     true,
				HasOrigin:   true,
				Origin:      dirState.excludedOrigin,
				Diagnostics: diags,
			}, nil
		}
		origin, dec := evaluateFrames(path, isDir, m.inlineFrames, dirState.treeFrames, m.staticExtFrames)
		switch dec {
		case pattern.DecisionInclude:
			return Result{
				Ignored:     true,
				HasOrigin:   true,
				Origin:      origin,
				Diagnostics: diags,
			}, nil
		case pattern.DecisionExclude:
			return Result{
				Ignored:     false,
				HasOrigin:   true,
				Origin:      origin,
				Diagnostics: diags,
			}, nil
		default:
			return Result{
				Ignored:     false,
				HasOrigin:   false,
				Diagnostics: diags,
			}, nil
		}
	}

	if m.needsIdxCache {
		ctx = index.WithQueryCache(ctx)
	}

	if ac, ok := m.tree.(AncestorChecker); ok {
		for i := 0; i < len(path); i++ {
			if path[i] != '/' {
				continue
			}
			if err := ac.CheckAncestorDir(ctx, path[:i], path); err != nil {
				return Result{}, err
			}
		}
	}

	extFrames, err := m.resolveExternalFrames(ctx)
	if err != nil {
		return Result{}, err
	}

	var diags []Diagnostic
	var treeFrames []compiledFrame

	if m.tree != nil {
		rootFrame, rErr := m.loadTreeFrame(ctx, ".gitignore", "")
		if rErr != nil {
			return Result{}, rErr
		}
		diags = append(diags, rootFrame.diagnostics...)
		if rootFrame.list != nil {
			treeFrames = append(treeFrames, compiledFrame{
				kind:   SourceTree,
				source: ".gitignore",
				list:   rootFrame.list,
			})
		}
	}

	for i := 0; i < len(path); i++ {
		if path[i] != '/' {
			continue
		}
		anc := path[:i]
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if ancOrigin, ancDec := evaluateFrames(anc, true, m.inlineFrames, treeFrames, extFrames); ancDec == pattern.DecisionInclude {
			return Result{
				Ignored:     true,
				HasOrigin:   true,
				Origin:      ancOrigin,
				Diagnostics: diags,
			}, nil
		}
		if m.tree != nil {
			relRule := anc + "/.gitignore"
			ancFrame, aErr := m.loadTreeFrame(ctx, relRule, anc)
			if aErr != nil {
				return Result{}, aErr
			}
			diags = append(diags, ancFrame.diagnostics...)
			if ancFrame.list != nil {
				treeFrames = append(treeFrames, compiledFrame{
					kind:   SourceTree,
					source: relRule,
					list:   ancFrame.list,
				})
			}
		}
	}

	origin, dec := evaluateFrames(path, isDir, m.inlineFrames, treeFrames, extFrames)
	switch dec {
	case pattern.DecisionInclude:
		return Result{
			Ignored:     true,
			HasOrigin:   true,
			Origin:      origin,
			Diagnostics: diags,
		}, nil
	case pattern.DecisionExclude:
		return Result{
			Ignored:     false,
			HasOrigin:   true,
			Origin:      origin,
			Diagnostics: diags,
		}, nil
	default:
		return Result{
			Ignored:     false,
			HasOrigin:   false,
			Diagnostics: diags,
		}, nil
	}
}

func (m *Matcher) resolveDirCached(ctx context.Context, dir, subjectPath string) (cachedIgnoreDir, error) {
	m.cacheMu.RLock()
	entry, ok := m.dirCache[dir]
	m.cacheMu.RUnlock()
	if ok {
		return entry, nil
	}

	if ac, hasAC := m.tree.(AncestorChecker); hasAC {
		for i := 0; i < len(subjectPath); i++ {
			if subjectPath[i] != '/' {
				continue
			}
			anc := subjectPath[:i]
			m.cacheMu.RLock()
			_, ancOK := m.dirCache[anc]
			m.cacheMu.RUnlock()
			if !ancOK {
				if err := ac.CheckAncestorDir(ctx, anc, subjectPath); err != nil {
					return cachedIgnoreDir{}, err
				}
			}
		}
	}

	m.cacheMu.RLock()
	cur, rootOK := m.dirCache[""]
	m.cacheMu.RUnlock()
	if !rootOK {
		var rootFrames []compiledFrame
		var rootDiags []Diagnostic
		if m.tree != nil {
			rf, rErr := m.loadTreeFrame(ctx, ".gitignore", "")
			if rErr != nil {
				return cachedIgnoreDir{}, rErr
			}
			rootDiags = slices.Clone(rf.diagnostics)
			if rf.list != nil {
				rootFrames = []compiledFrame{{
					kind:   SourceTree,
					source: ".gitignore",
					list:   rf.list,
				}}
			}
		}
		cur = cachedIgnoreDir{
			treeFrames:  rootFrames,
			diagnostics: rootDiags,
		}
		m.cacheMu.Lock()
		if existing, exists := m.dirCache[""]; exists {
			cur = existing
		} else {
			m.dirCache[""] = cur
		}
		m.cacheMu.Unlock()
	}

	for i := 0; i < len(subjectPath); i++ {
		if subjectPath[i] != '/' {
			continue
		}
		anc := subjectPath[:i]
		m.cacheMu.RLock()
		cachedAnc, ancOK := m.dirCache[anc]
		m.cacheMu.RUnlock()
		if ancOK {
			cur = cachedAnc
			continue
		}
		if err := ctx.Err(); err != nil {
			return cachedIgnoreDir{}, err
		}
		var next cachedIgnoreDir
		if cur.ancestorExcluded {
			next = cur
		} else if ancOrigin, ancDec := evaluateFrames(anc, true, m.inlineFrames, cur.treeFrames, m.staticExtFrames); ancDec == pattern.DecisionInclude {
			next = cachedIgnoreDir{
				ancestorExcluded: true,
				excludedOrigin:   ancOrigin,
				diagnostics:      cur.diagnostics,
			}
		} else {
			treeFrames := cur.treeFrames
			diags := cur.diagnostics
			if m.tree != nil {
				relRule := anc + "/.gitignore"
				ancFrame, aErr := m.loadTreeFrame(ctx, relRule, anc)
				if aErr != nil {
					return cachedIgnoreDir{}, aErr
				}
				if len(ancFrame.diagnostics) > 0 {
					diags = slices.Clip(append(slices.Clone(diags), ancFrame.diagnostics...))
				}
				if ancFrame.list != nil {
					treeFrames = slices.Clip(append(slices.Clone(treeFrames), compiledFrame{
						kind:   SourceTree,
						source: relRule,
						list:   ancFrame.list,
					}))
				}
			}
			next = cachedIgnoreDir{
				treeFrames:  treeFrames,
				diagnostics: diags,
			}
		}
		m.cacheMu.Lock()
		if existing, exists := m.dirCache[anc]; exists {
			cur = existing
		} else {
			m.dirCache[anc] = next
			cur = next
		}
		m.cacheMu.Unlock()
	}

	return cur, nil
}

func (m *Matcher) resolveExternalFrames(ctx context.Context) ([]compiledFrame, error) {
	if len(m.staticExtFrames) > 0 {
		return m.staticExtFrames, nil
	}
	if len(m.externalSlots) == 0 {
		return nil, nil
	}
	frames := make([]compiledFrame, len(m.externalSlots))
	for i := range m.externalSlots {
		slot := &m.externalSlots[i]
		pl := slot.compiled
		if slot.dynamic != nil {
			var err error
			pl, err = m.compileDynamicSlot(ctx, slot)
			if err != nil {
				return nil, err
			}
		}
		frames[i] = compiledFrame{
			kind:   slot.kind,
			source: slot.source,
			list:   pl,
		}
	}
	return frames, nil
}

func clearDynamicSlotMemo(slot *externalSlot) {
	slot.mu.Lock()
	if slot.hasMemo {
		slot.hasMemo = false
		slot.memoRaw = nil
		slot.memoList = nil
	}
	slot.mu.Unlock()
}

func (m *Matcher) evictLiveTreeMemo(relRulePath string) {
	if m.cacheSources || m.liveMemo == nil {
		return
	}
	m.cacheMu.RLock()
	_, ok := m.liveMemo[relRulePath]
	m.cacheMu.RUnlock()
	if !ok {
		return
	}
	m.cacheMu.Lock()
	delete(m.liveMemo, relRulePath)
	m.cacheMu.Unlock()
}

func (m *Matcher) compileDynamicSlot(ctx context.Context, slot *externalSlot) (*wildmatch.PathPatternList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	src := slot.dynamic
	sd, err := src.ReadSource(ctx)
	if err != nil {
		return nil, err
	}
	if !sd.Present {
		clearDynamicSlotMemo(slot)
		return nil, nil
	}
	effSize, exceeded := EffectiveSourceSize(sd.Data, sd.ActualSize)
	if exceeded {
		clearDynamicSlotMemo(slot)
		return nil, &LimitExceededError{
			Source: src.Name(),
			Size:   effSize,
			Limit:  MaxIgnoreSourceSize,
		}
	}
	if sd.ActualSize > int64(len(sd.Data)) {
		clearDynamicSlotMemo(slot)
		return nil, fmt.Errorf("gitignore: truncated source data (%d of %d bytes) for %q", len(sd.Data), sd.ActualSize, src.Name())
	}
	slot.mu.RLock()
	if slot.hasMemo && bytes.Equal(slot.memoRaw, sd.Data) {
		pl := slot.memoList
		slot.mu.RUnlock()
		return pl, nil
	}
	slot.mu.RUnlock()

	pl := wildmatch.ParsePathPatterns(sd.Data, wildmatch.PathPatternOptions{
		BasePrefix: "",
		CaseFold:   m.caseFold,
	})
	slot.mu.Lock()
	slot.hasMemo = true
	slot.memoRaw = bytes.Clone(sd.Data)
	slot.memoList = pl
	slot.mu.Unlock()
	return pl, nil
}

func (m *Matcher) loadTreeFrame(ctx context.Context, relRulePath, basePrefix string) (cachedTreeFrame, error) {
	if err := ctx.Err(); err != nil {
		return cachedTreeFrame{}, err
	}
	if m.cacheSources {
		m.cacheMu.RLock()
		cached, ok := m.treeCache[relRulePath]
		m.cacheMu.RUnlock()
		if ok {
			return cached, nil
		}
	}

	res, err := m.tree.ReadIgnoreFile(ctx, relRulePath)
	if err != nil {
		return cachedTreeFrame{}, err
	}

	diags := slices.Clone(res.Diagnostics)
	var pl *wildmatch.PathPatternList
	if res.Available {
		effSize, exceeded := EffectiveSourceSize(res.Data, res.ActualSize)
		if exceeded {
			m.evictLiveTreeMemo(relRulePath)
			diags = append(diags, Diagnostic{
				Kind:       DiagOversizedSource,
				SourceKind: SourceTree,
				Source:     relRulePath,
				Size:       effSize,
				Limit:      MaxIgnoreSourceSize,
			})
		} else if res.ActualSize > int64(len(res.Data)) {
			m.evictLiveTreeMemo(relRulePath)
			return cachedTreeFrame{}, fmt.Errorf("gitignore: truncated source data (%d of %d bytes) for %q", len(res.Data), res.ActualSize, relRulePath)
		} else {
			if !m.cacheSources && m.liveMemo != nil {
				m.cacheMu.RLock()
				memo, ok := m.liveMemo[relRulePath]
				m.cacheMu.RUnlock()
				if ok && bytes.Equal(memo.raw, res.Data) {
					pl = memo.list
				}
			}
			if pl == nil {
				pl = wildmatch.ParsePathPatterns(res.Data, wildmatch.PathPatternOptions{
					BasePrefix: basePrefix,
					CaseFold:   m.caseFold,
				})
				if !m.cacheSources && m.liveMemo != nil {
					m.cacheMu.Lock()
					m.liveMemo[relRulePath] = liveTreeMemo{
						raw:  bytes.Clone(res.Data),
						list: pl,
					}
					m.cacheMu.Unlock()
				}
			}
		}
	} else {
		m.evictLiveTreeMemo(relRulePath)
	}

	frame := cachedTreeFrame{
		list:        pl,
		diagnostics: slices.Clip(diags),
	}
	if m.cacheSources {
		m.cacheMu.Lock()
		m.treeCache[relRulePath] = frame
		m.cacheMu.Unlock()
	}
	return frame, nil
}

func evaluateFrames(subject string, isDir bool, inlineFrames, treeFrames, extFrames []compiledFrame) (Origin, pattern.PatternDecision) {
	for i := len(inlineFrames) - 1; i >= 0; i-- {
		if orig, dec, ok := matchFrame(inlineFrames[i], subject, isDir); ok {
			return orig, dec
		}
	}
	for i := len(treeFrames) - 1; i >= 0; i-- {
		if orig, dec, ok := matchFrame(treeFrames[i], subject, isDir); ok {
			return orig, dec
		}
	}
	for i := len(extFrames) - 1; i >= 0; i-- {
		if orig, dec, ok := matchFrame(extFrames[i], subject, isDir); ok {
			return orig, dec
		}
	}
	return Origin{}, pattern.DecisionUndecided
}

func matchFrame(frame compiledFrame, subject string, isDir bool) (Origin, pattern.PatternDecision, bool) {
	if frame.list == nil {
		return Origin{}, pattern.DecisionUndecided, false
	}
	detail := frame.list.MatchDetail(subject, isDir)
	if detail.Decision == pattern.DecisionUndecided {
		return Origin{}, pattern.DecisionUndecided, false
	}
	return Origin{
		Kind:     frame.kind,
		Source:   frame.source,
		Line:     detail.Line,
		Pattern:  detail.Pattern,
		Negative: detail.Decision == pattern.DecisionExclude,
	}, detail.Decision, true
}
