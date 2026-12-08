package attr

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

const builtinMacroLine = "[attr]binary -diff -merge -text\n"

// SubjectKind classifies whether a path query names a file or directory
// subject.
type SubjectKind uint8

const (
	// SubjectFile evaluates rules for a non-directory path subject.
	SubjectFile SubjectKind = iota
	// SubjectDirectory evaluates rules for a directory path subject
	// (corresponding to native attribute queries ending in '/').
	SubjectDirectory
)

// Valid reports whether k is [SubjectFile] or [SubjectDirectory].
func (k SubjectKind) Valid() bool {
	return k <= SubjectDirectory
}

// String returns a human-readable name for k.
func (k SubjectKind) String() string {
	switch k {
	case SubjectFile:
		return "file"
	case SubjectDirectory:
		return "directory"
	default:
		return fmt.Sprintf("SubjectKind(%d)", uint8(k))
	}
}

// ModeDirection selects whether `builtin_objectmode` inspects non-dereferencing
// working-tree metadata or stage-0 index entries.
type ModeDirection uint8

const (
	// ModeWorkingTree computes `builtin_objectmode` from [Options.Workspace]
	// (plus [Options.Index] and [Options.SubmoduleProbe] for directories).
	ModeWorkingTree ModeDirection = iota
	// ModeIndex computes `builtin_objectmode` from stage 0 of [Options.Index].
	ModeIndex
)

// Valid reports whether d is [ModeWorkingTree] or [ModeIndex].
func (d ModeDirection) Valid() bool {
	return d <= ModeIndex
}

// String returns a human-readable name for d.
func (d ModeDirection) String() string {
	switch d {
	case ModeWorkingTree:
		return "working-tree"
	case ModeIndex:
		return "index"
	default:
		return fmt.Sprintf("ModeDirection(%d)", uint8(d))
	}
}

// SubmoduleHEADProbe reports whether a working-tree directory path without a
// stage-0 index entry has a resolvable submodule `HEAD` for check-in
// `builtin_objectmode` classification.
type SubmoduleHEADProbe interface {
	HasSubmoduleHEAD(ctx context.Context, path string) (bool, error)
}

// SubmoduleHEADProbeFunc adapts an ordinary function to [SubmoduleHEADProbe].
type SubmoduleHEADProbeFunc func(ctx context.Context, path string) (bool, error)

// HasSubmoduleHEAD implements [SubmoduleHEADProbe].
func (f SubmoduleHEADProbeFunc) HasSubmoduleHEAD(ctx context.Context, path string) (bool, error) {
	if ctx == nil {
		panic("attr: nil context.Context in SubmoduleHEADProbeFunc.HasSubmoduleHEAD is misuse")
	}
	if err := worktree.ValidatePath(path, false); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f == nil {
		return false, nil
	}
	return f(ctx, path)
}

// Options configures an attribute rule [RuleSet] using pure typed Go inputs
// without ambient configuration or host environment reads.
type Options struct {
	// Tree supplies in-tree `.gitattributes` files along the root and ancestor
	// directories of each queried path.
	Tree TreeSource
	// LocalSources supplies repository-local root-scoped sources (such as
	// `info/attributes`), evaluated at highest precedence; later entries
	// outrank earlier entries.
	LocalSources []Source
	// UserSources supplies user-level root-scoped sources, evaluated below
	// in-tree `.gitattributes` and above SystemSources; later entries outrank
	// earlier entries.
	UserSources []Source
	// SystemSources supplies system-level root-scoped sources, evaluated below
	// UserSources and above built-in macro definitions; later entries outrank
	// earlier entries.
	SystemSources []Source
	// CaseFold enables ASCII case-insensitive path and glob matching while
	// keeping attribute names and values case-sensitive.
	CaseFold bool
	// CacheSources caches parsed in-tree `.gitattributes` frames and root-scoped
	// attribute sources across queries on the RuleSet while preserving
	// diagnostics; leave false to read live sources on every query.
	CacheSources bool
	// ModeDirection selects working-tree vs. index lookup for
	// `builtin_objectmode` regardless of Tree.
	ModeDirection ModeDirection
	// Workspace supplies non-dereferencing working-tree metadata for
	// `builtin_objectmode` when ModeDirection == ModeWorkingTree.
	Workspace worktree.Workspace
	// Index supplies stage-0 index metadata for `builtin_objectmode` (directly
	// under ModeIndex, and for directory submodule detection under
	// ModeWorkingTree).
	Index index.Reader
	// SubmoduleProbe optionally checks whether an unindexed working-tree
	// directory has a resolvable repository HEAD for `builtin_objectmode`.
	SubmoduleProbe SubmoduleHEADProbe
}

// DefaultOptions returns baseline [Options] with case-sensitive matching,
// uncached live source reads, and [ModeWorkingTree] object-mode lookup.
func DefaultOptions() Options {
	return Options{}
}

// Answer holds the resolved [State] and deciding [Origin] for one attribute
// name.
type Answer struct {
	Name   string
	State  State
	Origin Origin
}

// QueryResult holds the per-attribute answers and structured source/line
// diagnostics produced by [RuleSet.Query] or [RuleSet.QueryAll].
type QueryResult struct {
	Answers     []Answer
	Diagnostics []Diagnostic
}

type attrFrame struct {
	kind        SourceKind
	source      string
	hasMacros   bool
	rules       []ParsedRule
	diagnostics []Diagnostic
}

func frameHasMacros(rules []ParsedRule) bool {
	for i := range rules {
		if rules[i].IsMacro {
			return true
		}
	}
	return false
}

type cachedAttrTreeDir struct {
	frames      []attrFrame
	diagnostics []Diagnostic
}

type cachedAttrDir struct {
	frames      []attrFrame
	macros      map[string]macroDef
	diagnostics []Diagnostic
}

type macroDef struct {
	origin      SimpleOrigin
	assignments []Assignment
}

type evalTodoItem struct {
	assignment Assignment
	ruleOrigin SimpleOrigin
	stepOrigin SimpleOrigin
	macroChain []MacroStep
}

type rootSourceSlot struct {
	mu        sync.RWMutex
	src       Source
	cacheable bool
	cached    bool
	hasRules  bool
	frame     attrFrame
	hasMemo   bool
	memoRaw   []byte
	memoFrame attrFrame
	memoRules bool
}

type liveAttrMemo struct {
	raw         []byte
	allowMacros bool
	rules       []ParsedRule
	diagnostics []Diagnostic
}

// RuleSet evaluates path attributes over an ordered stack of system, user,
// in-tree, and repository-local attribute sources.
type RuleSet struct {
	builtin        attrFrame
	tree           TreeSource
	localSlots     []rootSourceSlot
	userSlots      []rootSourceSlot
	systemSlots    []rootSourceSlot
	caseFold       bool
	cacheSources   bool
	treeImmutable  bool
	stackImmutable bool
	needsIdxCache  bool
	modeDir        ModeDirection
	ws             worktree.Workspace
	idx            index.Reader
	subProbe       SubmoduleHEADProbe

	mu            sync.RWMutex
	treeCache     map[string]attrFrame
	treeDirCache  map[string]cachedAttrTreeDir
	dirCache      map[string]cachedAttrDir
	preTreeCached bool
	preTreeFrames []attrFrame
	preTreeDiags  []Diagnostic
	localCached   bool
	localFrames   []attrFrame
	localDiags    []Diagnostic
	rootMacros    map[string]macroDef
	hasCachedIdx  bool
	cachedIdxSnap index.Snapshot
	liveMemo      map[string]liveAttrMemo
}

var _ Reader = (*RuleSet)(nil)

// NewRuleSet assembles an attribute rule [RuleSet] from opts.
func NewRuleSet(ctx context.Context, opts Options) (*RuleSet, error) {
	if ctx == nil {
		panic("attr: nil context.Context in NewRuleSet is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !opts.ModeDirection.Valid() {
		return nil, &UnavailableError{
			Detail: fmt.Sprintf("invalid ModeDirection %v", opts.ModeDirection),
		}
	}

	builtinParsed := ParseSource([]byte(builtinMacroLine), ParseOptions{
		SourceKind:  SourceBuiltin,
		Source:      "[builtin]",
		AllowMacros: true,
		CaseFold:    opts.CaseFold,
	})

	treeSrc := opts.Tree
	if opts.CacheSources && treeSrc != nil {
		treeSrc = cacheIndexTreeSources(treeSrc)
	}

	localSlots := buildRootSlots(opts.LocalSources, opts.CacheSources)
	userSlots := buildRootSlots(opts.UserSources, opts.CacheSources)
	systemSlots := buildRootSlots(opts.SystemSources, opts.CacheSources)
	treeImmutable := opts.CacheSources || isImmutableTreeSource(treeSrc)
	stackImmutable := treeImmutable && allSlotsCacheable(localSlots) && allSlotsCacheable(userSlots) && allSlotsCacheable(systemSlots)
	needsIdxCache := !opts.CacheSources && (opts.Index != nil || (!stackImmutable && (treeSourceMayReadLiveIndex(treeSrc) || !allSlotsCacheable(localSlots) || !allSlotsCacheable(userSlots) || !allSlotsCacheable(systemSlots))))

	s := &RuleSet{
		builtin: attrFrame{
			kind:      SourceBuiltin,
			source:    "[builtin]",
			hasMacros: frameHasMacros(builtinParsed.Rules),
			rules:     builtinParsed.Rules,
		},
		tree:           treeSrc,
		localSlots:     localSlots,
		userSlots:      userSlots,
		systemSlots:    systemSlots,
		caseFold:       opts.CaseFold,
		cacheSources:   opts.CacheSources,
		treeImmutable:  treeImmutable,
		stackImmutable: stackImmutable,
		needsIdxCache:  needsIdxCache,
		modeDir:        opts.ModeDirection,
		ws:             opts.Workspace,
		idx:            opts.Index,
		subProbe:       opts.SubmoduleProbe,
	}
	if treeImmutable && treeSrc != nil {
		s.treeCache = make(map[string]attrFrame)
	}
	if stackImmutable {
		s.treeDirCache = make(map[string]cachedAttrTreeDir)
		s.dirCache = make(map[string]cachedAttrDir)
	} else if !treeImmutable && treeSrc != nil {
		s.liveMemo = make(map[string]liveAttrMemo)
	}
	return s, nil
}

func allSlotsCacheable(slots []rootSourceSlot) bool {
	for i := range slots {
		if !slots[i].cacheable {
			return false
		}
	}
	return true
}

func buildRootSlots(in []Source, cacheAll bool) []rootSourceSlot {
	n := 0
	for _, src := range in {
		if src != nil {
			n++
		}
	}
	if n == 0 {
		return nil
	}
	out := make([]rootSourceSlot, n)
	idx := 0
	for _, src := range in {
		if src == nil {
			continue
		}
		_, isStaticBytes := src.(*bytesSource)
		out[idx].src = src
		out[idx].cacheable = cacheAll || isStaticBytes
		idx++
	}
	return out
}

func parentDir(path string) string {
	if idx := strings.LastIndexByte(path, '/'); idx >= 0 {
		return path[:idx]
	}
	return ""
}

func buildWantSet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	var want map[string]struct{}
	for _, n := range names {
		if strings.HasPrefix(n, attrReservedPrefix) {
			continue
		}
		if want == nil {
			want = make(map[string]struct{}, len(names))
		}
		want[n] = struct{}{}
	}
	return want
}

// CheckAttrs implements [Reader] for file subjects with [SubjectFile].
func (s *RuleSet) CheckAttrs(ctx context.Context, path string, names []string) ([]State, error) {
	if ctx == nil {
		panic("attr: nil context.Context in RuleSet.CheckAttrs is misuse")
	}
	if err := worktree.ValidatePath(path, false); err != nil {
		return nil, err
	}
	for _, name := range names {
		if !IsValidName(name) {
			return nil, &InvalidNameError{Name: name}
		}
	}
	var firstAttr string
	if len(names) > 0 {
		firstAttr = names[0]
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &UnavailableError{
			Path:   path,
			Attr:   firstAttr,
			Detail: "attribute lookup requires a non-nil *attr.RuleSet",
		}
	}

	var (
		frames []attrFrame
		macros map[string]macroDef
		err    error
	)
	if s.needsIdxCache {
		ctx = index.WithQueryCache(ctx)
	}
	if s.stackImmutable {
		frames, macros, _, err = s.loadStackCached(ctx, path, firstAttr, false)
	} else {
		frames, _, err = s.loadStack(ctx, path, firstAttr)
		if err == nil {
			macros = extractMacros(frames)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return []State{}, nil
	}

	wantSet := buildWantSet(names)
	var decided map[string]State
	if len(wantSet) > 0 {
		decided = evaluateTargetStates(frames, macros, path, false, wantSet)
	}

	var objMode State
	var computedObjMode bool
	states := make([]State, len(names))
	for i, name := range names {
		if st, ok := decided[name]; ok {
			states[i] = st
			continue
		}
		if name == "builtin_objectmode" {
			if !computedObjMode {
				st, mErr := s.resolveObjectMode(ctx, path, SubjectFile)
				if mErr != nil {
					return nil, mErr
				}
				objMode = st
				computedObjMode = true
			}
			states[i] = objMode
			continue
		}
		states[i] = UnspecifiedState()
	}
	return states, nil
}

// Query evaluates the requested attribute names on path for kind, returning one
// [Answer] per requested name in request order alongside all diagnostics from
// consulted sources.
func (s *RuleSet) Query(ctx context.Context, path string, kind SubjectKind, names []string) (QueryResult, error) {
	if ctx == nil {
		panic("attr: nil context.Context in RuleSet.Query is misuse")
	}
	if err := worktree.ValidatePath(path, false); err != nil {
		return QueryResult{}, err
	}
	for _, name := range names {
		if !IsValidName(name) {
			return QueryResult{}, &InvalidNameError{Name: name}
		}
	}
	var firstAttr string
	if len(names) > 0 {
		firstAttr = names[0]
	}
	if err := ctx.Err(); err != nil {
		return QueryResult{}, err
	}
	if !kind.Valid() {
		return QueryResult{}, &UnavailableError{
			Path:   path,
			Attr:   firstAttr,
			Detail: fmt.Sprintf("invalid SubjectKind %v", kind),
		}
	}
	if s == nil {
		return QueryResult{}, &UnavailableError{
			Path:   path,
			Attr:   firstAttr,
			Detail: "attribute lookup requires a non-nil *attr.RuleSet",
		}
	}

	var (
		frames []attrFrame
		macros map[string]macroDef
		diags  []Diagnostic
		err    error
	)
	if s.needsIdxCache {
		ctx = index.WithQueryCache(ctx)
	}
	if s.stackImmutable {
		frames, macros, diags, err = s.loadStackCached(ctx, path, firstAttr, true)
	} else {
		frames, diags, err = s.loadStack(ctx, path, firstAttr)
		if err == nil {
			macros = extractMacros(frames)
		}
	}
	if err != nil {
		return QueryResult{}, err
	}

	wantSet := buildWantSet(names)
	var decided map[string]Answer
	if len(wantSet) > 0 {
		decided = evaluateStack(frames, macros, path, kind == SubjectDirectory, wantSet)
	}

	var objMode State
	var computedObjMode bool

	answers := make([]Answer, len(names))
	for i, name := range names {
		if ans, ok := decided[name]; ok {
			answers[i] = cloneAnswer(ans)
			continue
		}
		if name == "builtin_objectmode" {
			if !computedObjMode {
				st, mErr := s.resolveObjectMode(ctx, path, kind)
				if mErr != nil {
					return QueryResult{}, mErr
				}
				objMode = st
				computedObjMode = true
			}
			answers[i] = Answer{
				Name:  name,
				State: objMode,
			}
			continue
		}
		answers[i] = Answer{
			Name:  name,
			State: UnspecifiedState(),
		}
	}

	return QueryResult{
		Answers:     answers,
		Diagnostics: diags,
	}, nil
}

// QueryAll evaluates all non-unspecified ordinary attributes (including set
// macro names, excluding `builtin_objectmode`) on path for kind, returning
// answers sorted ascending by attribute name alongside all diagnostics from
// consulted sources.
func (s *RuleSet) QueryAll(ctx context.Context, path string, kind SubjectKind) (QueryResult, error) {
	if ctx == nil {
		panic("attr: nil context.Context in RuleSet.QueryAll is misuse")
	}
	if err := worktree.ValidatePath(path, false); err != nil {
		return QueryResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return QueryResult{}, err
	}
	if !kind.Valid() {
		return QueryResult{}, &UnavailableError{
			Path:   path,
			Detail: fmt.Sprintf("invalid SubjectKind %v", kind),
		}
	}
	if s == nil {
		return QueryResult{}, &UnavailableError{
			Path:   path,
			Detail: "attribute lookup requires a non-nil *attr.RuleSet",
		}
	}

	var (
		frames []attrFrame
		macros map[string]macroDef
		diags  []Diagnostic
		err    error
	)
	if s.needsIdxCache {
		ctx = index.WithQueryCache(ctx)
	}
	if s.stackImmutable {
		frames, macros, diags, err = s.loadStackCached(ctx, path, "", true)
	} else {
		frames, diags, err = s.loadStack(ctx, path, "")
		if err == nil {
			macros = extractMacros(frames)
		}
	}
	if err != nil {
		return QueryResult{}, err
	}
	answers := evaluateAllAnswers(frames, macros, path, kind == SubjectDirectory)

	return QueryResult{
		Answers:     answers,
		Diagnostics: diags,
	}, nil
}

func clearRootSlotMemo(slot *rootSourceSlot) {
	if slot.cacheable {
		return
	}
	slot.mu.Lock()
	if slot.hasMemo {
		slot.hasMemo = false
		slot.memoRaw = nil
		slot.memoFrame = attrFrame{}
		slot.memoRules = false
	}
	slot.mu.Unlock()
}

func (s *RuleSet) evictLiveAttrMemo(relRulePath string) {
	if s.treeImmutable || s.liveMemo == nil {
		return
	}
	s.mu.RLock()
	_, ok := s.liveMemo[relRulePath]
	s.mu.RUnlock()
	if !ok {
		return
	}
	s.mu.Lock()
	delete(s.liveMemo, relRulePath)
	s.mu.Unlock()
}

func cloneAnswer(a Answer) Answer {
	if len(a.Origin.MacroChain) > 0 {
		a.Origin.MacroChain = slices.Clone(a.Origin.MacroChain)
	}
	return a
}

func (s *RuleSet) loadPreTreeCached(ctx context.Context, path, firstAttr string) ([]attrFrame, []Diagnostic, error) {
	s.mu.RLock()
	if s.preTreeCached {
		frames, diags := s.preTreeFrames, s.preTreeDiags
		s.mu.RUnlock()
		return frames, diags, nil
	}
	s.mu.RUnlock()

	frames := make([]attrFrame, 0, 2+len(s.systemSlots)+len(s.userSlots))
	frames = append(frames, s.builtin)
	var diags []Diagnostic

	for i := range s.systemSlots {
		fr, ok, err := s.loadRootSlot(ctx, path, firstAttr, &s.systemSlots[i])
		if err != nil {
			return nil, nil, err
		}
		diags = append(diags, fr.diagnostics...)
		if ok {
			frames = append(frames, fr)
		}
	}

	for i := range s.userSlots {
		fr, ok, err := s.loadRootSlot(ctx, path, firstAttr, &s.userSlots[i])
		if err != nil {
			return nil, nil, err
		}
		diags = append(diags, fr.diagnostics...)
		if ok {
			frames = append(frames, fr)
		}
	}

	if s.tree != nil {
		rootFr, err := s.loadTreeFrame(ctx, path, firstAttr, ".gitattributes", "", true)
		if err != nil {
			return nil, nil, err
		}
		diags = append(diags, rootFr.diagnostics...)
		if len(rootFr.rules) > 0 {
			frames = append(frames, rootFr)
		}
	}

	frames = slices.Clip(frames)
	diags = slices.Clip(diags)

	s.mu.Lock()
	if !s.preTreeCached {
		s.preTreeFrames = frames
		s.preTreeDiags = diags
		s.preTreeCached = true
	} else {
		frames = s.preTreeFrames
		diags = s.preTreeDiags
	}
	s.mu.Unlock()
	return frames, diags, nil
}

func (s *RuleSet) loadLocalCached(ctx context.Context, path, firstAttr string, preTreeFrames []attrFrame) ([]attrFrame, []Diagnostic, map[string]macroDef, error) {
	s.mu.RLock()
	if s.localCached {
		frames, diags, macros := s.localFrames, s.localDiags, s.rootMacros
		s.mu.RUnlock()
		return frames, diags, macros, nil
	}
	s.mu.RUnlock()

	var frames []attrFrame
	var diags []Diagnostic
	for i := range s.localSlots {
		fr, ok, err := s.loadRootSlot(ctx, path, firstAttr, &s.localSlots[i])
		if err != nil {
			return nil, nil, nil, err
		}
		diags = append(diags, fr.diagnostics...)
		if ok {
			frames = append(frames, fr)
		}
	}

	frames = slices.Clip(frames)
	diags = slices.Clip(diags)
	macros := extractMacrosRootAndLocal(preTreeFrames, frames)

	s.mu.Lock()
	if !s.localCached {
		s.localFrames = frames
		s.localDiags = diags
		s.rootMacros = macros
		s.localCached = true
	} else {
		frames = s.localFrames
		diags = s.localDiags
		macros = s.rootMacros
	}
	s.mu.Unlock()
	return frames, diags, macros, nil
}

func (s *RuleSet) loadStackCached(ctx context.Context, path, firstAttr string, wantDiags bool) ([]attrFrame, map[string]macroDef, []Diagnostic, error) {
	dir := parentDir(path)
	s.mu.RLock()
	entry, ok := s.dirCache[dir]
	s.mu.RUnlock()
	if ok {
		var diags []Diagnostic
		if wantDiags {
			diags = slices.Clone(entry.diagnostics)
		}
		return entry.frames, entry.macros, diags, nil
	}

	preFrames, preDiags, err := s.loadPreTreeCached(ctx, path, firstAttr)
	if err != nil {
		return nil, nil, nil, err
	}

	curTree := cachedAttrTreeDir{
		frames:      preFrames,
		diagnostics: preDiags,
	}
	if s.tree != nil {
		for i := 0; i < len(path); i++ {
			if path[i] != '/' {
				continue
			}
			anc := path[:i]
			s.mu.RLock()
			cachedTree, treeOK := s.treeDirCache[anc]
			s.mu.RUnlock()
			if treeOK {
				curTree = cachedTree
				continue
			}
			relRulePath := anc + "/.gitattributes"
			dirFr, dErr := s.loadTreeFrame(ctx, path, firstAttr, relRulePath, anc, false)
			if dErr != nil {
				return nil, nil, nil, dErr
			}
			nextFrames := curTree.frames
			nextDiags := curTree.diagnostics
			if len(dirFr.rules) > 0 {
				nextFrames = slices.Clip(append(slices.Clone(nextFrames), dirFr))
			}
			if len(dirFr.diagnostics) > 0 {
				nextDiags = slices.Clip(append(slices.Clone(nextDiags), dirFr.diagnostics...))
			}
			nextTree := cachedAttrTreeDir{
				frames:      nextFrames,
				diagnostics: nextDiags,
			}
			s.mu.Lock()
			if existing, exists := s.treeDirCache[anc]; exists {
				curTree = existing
			} else {
				s.treeDirCache[anc] = nextTree
				curTree = nextTree
			}
			s.mu.Unlock()
		}
	}

	locFrames, locDiags, macros, err := s.loadLocalCached(ctx, path, firstAttr, preFrames)
	if err != nil {
		return nil, nil, nil, err
	}

	fullFrames := curTree.frames
	if len(locFrames) > 0 {
		fullFrames = slices.Concat(curTree.frames, locFrames)
	}
	fullDiags := curTree.diagnostics
	if len(locDiags) > 0 {
		fullDiags = slices.Concat(curTree.diagnostics, locDiags)
	}
	built := cachedAttrDir{
		frames:      fullFrames,
		macros:      macros,
		diagnostics: fullDiags,
	}

	s.mu.Lock()
	if existing, exists := s.dirCache[dir]; exists {
		built = existing
	} else {
		s.dirCache[dir] = built
	}
	s.mu.Unlock()

	var diags []Diagnostic
	if wantDiags {
		diags = slices.Clone(built.diagnostics)
	}
	return built.frames, built.macros, diags, nil
}

func (s *RuleSet) loadStack(ctx context.Context, path, firstAttr string) ([]attrFrame, []Diagnostic, error) {
	frames := make([]attrFrame, 0, 2+len(s.systemSlots)+len(s.userSlots)+len(s.localSlots))
	frames = append(frames, s.builtin)

	var diags []Diagnostic

	for i := range s.systemSlots {
		fr, ok, err := s.loadRootSlot(ctx, path, firstAttr, &s.systemSlots[i])
		if err != nil {
			return nil, nil, err
		}
		diags = append(diags, fr.diagnostics...)
		if ok {
			frames = append(frames, fr)
		}
	}

	for i := range s.userSlots {
		fr, ok, err := s.loadRootSlot(ctx, path, firstAttr, &s.userSlots[i])
		if err != nil {
			return nil, nil, err
		}
		diags = append(diags, fr.diagnostics...)
		if ok {
			frames = append(frames, fr)
		}
	}

	if s.tree != nil {
		rootFr, err := s.loadTreeFrame(ctx, path, firstAttr, ".gitattributes", "", true)
		if err != nil {
			return nil, nil, err
		}
		diags = append(diags, rootFr.diagnostics...)
		if len(rootFr.rules) > 0 {
			frames = append(frames, rootFr)
		}

		for i := 0; i < len(path); i++ {
			if path[i] != '/' {
				continue
			}
			dir := path[:i]
			relRulePath := dir + "/.gitattributes"
			dirFr, dErr := s.loadTreeFrame(ctx, path, firstAttr, relRulePath, dir, false)
			if dErr != nil {
				return nil, nil, dErr
			}
			diags = append(diags, dirFr.diagnostics...)
			if len(dirFr.rules) > 0 {
				frames = append(frames, dirFr)
			}
		}
	}

	for i := range s.localSlots {
		fr, ok, err := s.loadRootSlot(ctx, path, firstAttr, &s.localSlots[i])
		if err != nil {
			return nil, nil, err
		}
		diags = append(diags, fr.diagnostics...)
		if ok {
			frames = append(frames, fr)
		}
	}

	return frames, diags, nil
}

func (s *RuleSet) loadRootSlot(ctx context.Context, path, firstAttr string, slot *rootSourceSlot) (attrFrame, bool, error) {
	if err := ctx.Err(); err != nil {
		return attrFrame{}, false, err
	}
	if slot.cacheable {
		slot.mu.RLock()
		if slot.cached {
			fr, ok := slot.frame, slot.hasRules
			slot.mu.RUnlock()
			return fr, ok, nil
		}
		slot.mu.RUnlock()
	}

	src := slot.src
	srcName := src.Name()
	kind := src.Kind()
	if !kind.Valid() {
		clearRootSlotMemo(slot)
		return attrFrame{}, false, &UnavailableError{
			Path:   path,
			Attr:   firstAttr,
			Source: srcName,
			Detail: fmt.Sprintf("invalid SourceKind %v", kind),
		}
	}
	sd, err := src.ReadSource(ctx)
	if err != nil {
		return attrFrame{}, false, wrapSourceErr(ctx, path, firstAttr, srcName, "attribute source read failed", err)
	}
	var fr attrFrame
	var hasRules bool
	if sd.Present {
		if !slot.cacheable && len(sd.Data) < MaxAttrSourceSize {
			slot.mu.RLock()
			if slot.hasMemo && slot.memoFrame.kind == kind && slot.memoFrame.source == srcName && bytes.Equal(slot.memoRaw, sd.Data) {
				fr, ok := slot.memoFrame, slot.memoRules
				slot.mu.RUnlock()
				return fr, ok, nil
			}
			slot.mu.RUnlock()
		}
		parsed := ParseSource(sd.Data, ParseOptions{
			SourceKind:  kind,
			Source:      srcName,
			BasePrefix:  "",
			AllowMacros: true,
			CaseFold:    s.caseFold,
		})
		fr = attrFrame{
			kind:        kind,
			source:      srcName,
			hasMacros:   frameHasMacros(parsed.Rules),
			rules:       parsed.Rules,
			diagnostics: slices.Clip(parsed.Diagnostics),
		}
		hasRules = len(parsed.Rules) > 0
		if !slot.cacheable {
			if parsed.Oversized {
				clearRootSlotMemo(slot)
			} else {
				slot.mu.Lock()
				slot.hasMemo = true
				slot.memoRaw = bytes.Clone(sd.Data)
				slot.memoFrame = fr
				slot.memoRules = hasRules
				slot.mu.Unlock()
			}
		}
	} else {
		clearRootSlotMemo(slot)
	}

	if slot.cacheable {
		slot.mu.Lock()
		if !slot.cached {
			slot.frame = fr
			slot.hasRules = hasRules
			slot.cached = true
		} else {
			fr = slot.frame
			hasRules = slot.hasRules
		}
		slot.mu.Unlock()
	}
	return fr, hasRules, nil
}

func (s *RuleSet) loadTreeFrame(
	ctx context.Context,
	subjectPath string,
	firstAttr string,
	relRulePath string,
	basePrefix string,
	allowMacros bool,
) (attrFrame, error) {
	if s.treeImmutable {
		s.mu.RLock()
		cached, ok := s.treeCache[relRulePath]
		s.mu.RUnlock()
		if ok {
			return cached, nil
		}
	}

	res, err := s.tree.ReadAttrFile(ctx, relRulePath)
	if err != nil {
		return attrFrame{}, wrapSourceErr(ctx, subjectPath, firstAttr, relRulePath, "attribute source read failed", err)
	}

	fr := attrFrame{
		kind:        SourceTree,
		source:      relRulePath,
		diagnostics: slices.Clone(res.Diagnostics),
	}
	if res.Available {
		var parsedRules []ParsedRule
		var parsedDiags []Diagnostic
		usedMemo := false
		if !s.treeImmutable && s.liveMemo != nil && len(res.Data) < MaxAttrSourceSize {
			s.mu.RLock()
			memo, ok := s.liveMemo[relRulePath]
			s.mu.RUnlock()
			if ok && memo.allowMacros == allowMacros && bytes.Equal(memo.raw, res.Data) {
				parsedRules = memo.rules
				parsedDiags = memo.diagnostics
				usedMemo = true
			}
		}
		if !usedMemo {
			parsed := ParseSource(res.Data, ParseOptions{
				SourceKind:  SourceTree,
				Source:      relRulePath,
				BasePrefix:  basePrefix,
				AllowMacros: allowMacros,
				CaseFold:    s.caseFold,
			})
			parsedRules = parsed.Rules
			parsedDiags = slices.Clip(parsed.Diagnostics)
			if !s.treeImmutable && s.liveMemo != nil {
				if parsed.Oversized {
					s.evictLiveAttrMemo(relRulePath)
				} else {
					s.mu.Lock()
					s.liveMemo[relRulePath] = liveAttrMemo{
						raw:         bytes.Clone(res.Data),
						allowMacros: allowMacros,
						rules:       parsedRules,
						diagnostics: parsedDiags,
					}
					s.mu.Unlock()
				}
			}
		}
		fr.hasMacros = allowMacros && frameHasMacros(parsedRules)
		fr.rules = parsedRules
		fr.diagnostics = append(fr.diagnostics, parsedDiags...)
	} else {
		s.evictLiveAttrMemo(relRulePath)
	}
	fr.diagnostics = slices.Clip(fr.diagnostics)

	if s.treeImmutable {
		s.mu.Lock()
		if existing, ok := s.treeCache[relRulePath]; ok {
			s.mu.Unlock()
			return existing, nil
		}
		s.treeCache[relRulePath] = fr
		s.mu.Unlock()
	}
	return fr, nil
}

func extractMacros(frames []attrFrame) map[string]macroDef {
	var macros map[string]macroDef
	for fi := len(frames) - 1; fi >= 0; fi-- {
		fr := &frames[fi]
		if !fr.hasMacros {
			continue
		}
		for ri := len(fr.rules) - 1; ri >= 0; ri-- {
			r := &fr.rules[ri]
			if !r.IsMacro {
				continue
			}
			if macros == nil {
				macros = make(map[string]macroDef)
			}
			if _, exists := macros[r.MacroName]; !exists {
				macros[r.MacroName] = macroDef{
					origin: SimpleOrigin{
						Kind:    fr.kind,
						Source:  fr.source,
						Line:    r.Line,
						Pattern: r.RawPattern,
					},
					assignments: r.Assignments,
				}
			}
		}
	}
	return macros
}

func extractMacrosRootAndLocal(preTreeFrames, localFrames []attrFrame) map[string]macroDef {
	if len(localFrames) == 0 {
		return extractMacros(preTreeFrames)
	}
	combined := make([]attrFrame, 0, len(preTreeFrames)+len(localFrames))
	combined = append(combined, preTreeFrames...)
	combined = append(combined, localFrames...)
	return extractMacros(combined)
}

func ruleCanAffectStates(
	assignments []Assignment,
	wantSet map[string]struct{},
	decided map[string]State,
	macros map[string]macroDef,
) bool {
	for i := range assignments {
		name := assignments[i].Name
		if _, already := decided[name]; already {
			continue
		}
		if _, wanted := wantSet[name]; wanted {
			return true
		}
		if _, isMacro := macros[name]; isMacro {
			return true
		}
	}
	return false
}

func ruleCanAffectAnswers(
	assignments []Assignment,
	wantSet map[string]struct{},
	decided map[string]Answer,
	macros map[string]macroDef,
) bool {
	for i := range assignments {
		name := assignments[i].Name
		if _, already := decided[name]; already {
			continue
		}
		if _, wanted := wantSet[name]; wanted {
			return true
		}
		if _, isMacro := macros[name]; isMacro {
			return true
		}
	}
	return false
}

func evaluateTargetStates(
	frames []attrFrame,
	macros map[string]macroDef,
	path string,
	isDir bool,
	wantSet map[string]struct{},
) map[string]State {
	remaining := len(wantSet)
	if remaining == 0 {
		return nil
	}
	decided := make(map[string]State, remaining+len(macros))
	var todoBuf [16]Assignment
	todo := todoBuf[:0]

	for fi := len(frames) - 1; fi >= 0; fi-- {
		fr := &frames[fi]
		for ri := len(fr.rules) - 1; ri >= 0; ri-- {
			r := &fr.rules[ri]
			if r.IsMacro || len(r.Assignments) == 0 {
				continue
			}
			if !ruleCanAffectStates(r.Assignments, wantSet, decided, macros) {
				continue
			}
			if !r.Pattern.Match(path, isDir) {
				continue
			}

			todo = append(todo[:0], r.Assignments...)
			for len(todo) > 0 {
				a := todo[len(todo)-1]
				todo = todo[:len(todo)-1]

				name := a.Name
				if _, already := decided[name]; already {
					continue
				}
				decided[name] = a.State
				if _, wanted := wantSet[name]; wanted {
					remaining--
					if remaining == 0 {
						return decided
					}
				}
				if a.State.Mode() == Set {
					if mDef, isMacro := macros[name]; isMacro && len(mDef.assignments) > 0 {
						todo = append(todo, mDef.assignments...)
					}
				}
			}
		}
	}
	return decided
}

func evaluateStack(
	frames []attrFrame,
	macros map[string]macroDef,
	path string,
	isDir bool,
	wantSet map[string]struct{},
) map[string]Answer {
	hasTargetFilter := wantSet != nil
	remaining := len(wantSet)
	if hasTargetFilter && remaining == 0 {
		return nil
	}

	decided := make(map[string]Answer, remaining+len(macros))
	var todoBuf [16]evalTodoItem
	todo := todoBuf[:0]

	for fi := len(frames) - 1; fi >= 0; fi-- {
		fr := &frames[fi]
		for ri := len(fr.rules) - 1; ri >= 0; ri-- {
			r := &fr.rules[ri]
			if r.IsMacro || len(r.Assignments) == 0 {
				continue
			}
			if hasTargetFilter && !ruleCanAffectAnswers(r.Assignments, wantSet, decided, macros) {
				continue
			}
			if !r.Pattern.Match(path, isDir) {
				continue
			}

			ruleOrig := SimpleOrigin{
				Kind:    fr.kind,
				Source:  fr.source,
				Line:    r.Line,
				Pattern: r.RawPattern,
			}
			todo = todo[:0]
			for _, a := range r.Assignments {
				todo = append(todo, evalTodoItem{
					assignment: a,
					ruleOrigin: ruleOrig,
					stepOrigin: ruleOrig,
				})
			}

			for len(todo) > 0 {
				item := todo[len(todo)-1]
				todo = todo[:len(todo)-1]

				name := item.assignment.Name
				if _, already := decided[name]; already {
					continue
				}

				decided[name] = Answer{
					Name:  name,
					State: item.assignment.State,
					Origin: Origin{
						Kind:       item.ruleOrigin.Kind,
						Source:     item.ruleOrigin.Source,
						Line:       item.ruleOrigin.Line,
						Pattern:    item.ruleOrigin.Pattern,
						MacroChain: item.macroChain,
					},
				}
				if hasTargetFilter {
					if _, wanted := wantSet[name]; wanted {
						remaining--
						if remaining == 0 {
							return decided
						}
					}
				}

				if item.assignment.State.Mode() == Set {
					if mDef, isMacro := macros[name]; isMacro && len(mDef.assignments) > 0 {
						nextChain := make([]MacroStep, len(item.macroChain)+1)
						copy(nextChain, item.macroChain)
						nextChain[len(item.macroChain)] = MacroStep{
							Name:       name,
							Invocation: item.stepOrigin,
							Definition: mDef.origin,
						}
						for _, ma := range mDef.assignments {
							todo = append(todo, evalTodoItem{
								assignment: ma,
								ruleOrigin: item.ruleOrigin,
								stepOrigin: mDef.origin,
								macroChain: nextChain,
							})
						}
					}
				}
			}
		}
	}
	return decided
}

func evaluateAllAnswers(
	frames []attrFrame,
	macros map[string]macroDef,
	path string,
	isDir bool,
) []Answer {
	var decidedBuf [16]Answer
	decided := decidedBuf[:0]
	var decidedSet map[string]struct{}
	var todoBuf [16]evalTodoItem
	todo := todoBuf[:0]

	alreadyDecided := func(name string) bool {
		if decidedSet != nil {
			_, ok := decidedSet[name]
			return ok
		}
		for i := range decided {
			if decided[i].Name == name {
				return true
			}
		}
		return false
	}

	for fi := len(frames) - 1; fi >= 0; fi-- {
		fr := &frames[fi]
		for ri := len(fr.rules) - 1; ri >= 0; ri-- {
			r := &fr.rules[ri]
			if r.IsMacro || len(r.Assignments) == 0 {
				continue
			}
			if !r.Pattern.Match(path, isDir) {
				continue
			}

			ruleOrig := SimpleOrigin{
				Kind:    fr.kind,
				Source:  fr.source,
				Line:    r.Line,
				Pattern: r.RawPattern,
			}
			todo = todo[:0]
			for _, a := range r.Assignments {
				todo = append(todo, evalTodoItem{
					assignment: a,
					ruleOrigin: ruleOrig,
					stepOrigin: ruleOrig,
				})
			}

			for len(todo) > 0 {
				item := todo[len(todo)-1]
				todo = todo[:len(todo)-1]

				name := item.assignment.Name
				if alreadyDecided(name) {
					continue
				}

				if decidedSet == nil && len(decided) == len(decidedBuf) {
					decidedSet = make(map[string]struct{}, len(decidedBuf)*2)
					for i := range decided {
						decidedSet[decided[i].Name] = struct{}{}
					}
				}
				if decidedSet != nil {
					decidedSet[name] = struct{}{}
				}
				decided = append(decided, Answer{
					Name:  name,
					State: item.assignment.State,
					Origin: Origin{
						Kind:       item.ruleOrigin.Kind,
						Source:     item.ruleOrigin.Source,
						Line:       item.ruleOrigin.Line,
						Pattern:    item.ruleOrigin.Pattern,
						MacroChain: item.macroChain,
					},
				})

				if item.assignment.State.Mode() == Set {
					if mDef, isMacro := macros[name]; isMacro && len(mDef.assignments) > 0 {
						nextChain := make([]MacroStep, len(item.macroChain)+1)
						copy(nextChain, item.macroChain)
						nextChain[len(item.macroChain)] = MacroStep{
							Name:       name,
							Invocation: item.stepOrigin,
							Definition: mDef.origin,
						}
						for _, ma := range mDef.assignments {
							todo = append(todo, evalTodoItem{
								assignment: ma,
								ruleOrigin: item.ruleOrigin,
								stepOrigin: mDef.origin,
								macroChain: nextChain,
							})
						}
					}
				}
			}
		}
	}

	nonUnspec := 0
	for i := range decided {
		if decided[i].State.Mode() != Unspecified {
			nonUnspec++
		}
	}
	answers := make([]Answer, 0, nonUnspec)
	for i := range decided {
		if decided[i].State.Mode() == Unspecified {
			continue
		}
		answers = append(answers, decided[i])
	}
	slices.SortFunc(answers, func(a, b Answer) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return answers
}

func (s *RuleSet) readIndexForMode(ctx context.Context) (index.Snapshot, error) {
	if s.cacheSources {
		s.mu.RLock()
		if s.hasCachedIdx {
			snap := s.cachedIdxSnap
			s.mu.RUnlock()
			return snap, nil
		}
		s.mu.RUnlock()

		snap, err := s.idx.ReadIndex(ctx)
		if err != nil {
			return index.Snapshot{}, err
		}
		s.mu.Lock()
		if !s.hasCachedIdx {
			s.cachedIdxSnap = snap
			s.hasCachedIdx = true
		} else {
			snap = s.cachedIdxSnap
		}
		s.mu.Unlock()
		return snap, nil
	}
	return index.ReadIndexCached(ctx, s.idx)
}

func (s *RuleSet) resolveObjectMode(ctx context.Context, path string, kind SubjectKind) (State, error) {
	const modeAttr = "builtin_objectmode"
	switch s.modeDir {
	case ModeWorkingTree:
		if s.ws == nil {
			return UnspecifiedState(), &UnavailableError{
				Path:   path,
				Attr:   modeAttr,
				Source: "workspace",
				Detail: "working-tree object mode lookup requires a Workspace",
			}
		}
		ent, err := s.ws.Lstat(ctx, path)
		if err != nil {
			return UnspecifiedState(), wrapSourceErr(ctx, path, modeAttr, "workspace", "working-tree object mode lookup failed", err)
		}
		switch ent.Kind {
		case worktree.KindRegular:
			if ent.Executable {
				return ValueState("100755"), nil
			}
			return ValueState("100644"), nil
		case worktree.KindSymlink:
			return ValueState("120000"), nil
		case worktree.KindDirectory:
			indexed := false
			if s.idx != nil {
				snap, iErr := s.readIndexForMode(ctx)
				if iErr != nil {
					return UnspecifiedState(), wrapSourceErr(ctx, path, modeAttr, "index", "index lookup for directory object mode failed", iErr)
				}
				if snap.Present && snap.Index != nil {
					if ie, ok := snap.Index.Entry(path); ok {
						indexed = true
						if ie.Mode == object.ModeGitlink {
							return ValueState("160000"), nil
						}
						return ValueState("040000"), nil
					}
				}
			}
			if !indexed && s.subProbe != nil {
				hasHEAD, pErr := s.subProbe.HasSubmoduleHEAD(ctx, path)
				if pErr != nil {
					return UnspecifiedState(), wrapSourceErr(ctx, path, modeAttr, "submodule", "submodule HEAD lookup failed", pErr)
				}
				if hasHEAD {
					return ValueState("160000"), nil
				}
			}
			return ValueState("040000"), nil
		default:
			return UnspecifiedState(), &UnavailableError{
				Path:   path,
				Attr:   modeAttr,
				Source: "workspace",
				Detail: fmt.Sprintf("unsupported working-tree entry kind %s", ent.Kind),
			}
		}

	case ModeIndex:
		if s.idx == nil {
			return UnspecifiedState(), &UnavailableError{
				Path:   path,
				Attr:   modeAttr,
				Source: "index",
				Detail: "index object mode lookup requires an index.Reader",
			}
		}
		snap, err := s.readIndexForMode(ctx)
		if err != nil {
			return UnspecifiedState(), wrapSourceErr(ctx, path, modeAttr, "index", "index object mode lookup failed", err)
		}
		if !snap.Present || snap.Index == nil {
			return UnspecifiedState(), nil
		}
		ie, ok := snap.Index.Entry(path)
		if !ok && kind == SubjectDirectory && snap.Index.HasSparseDirs() {
			ie, ok = snap.Index.Entry(path + "/")
		}
		if !ok {
			return UnspecifiedState(), nil
		}
		switch ie.Mode {
		case object.ModeDir:
			return ValueState("040000"), nil
		case object.ModeRegular, object.ModeDeprecatedGroupWritable:
			return ValueState("100644"), nil
		case object.ModeExecutable:
			return ValueState("100755"), nil
		case object.ModeSymlink:
			return ValueState("120000"), nil
		case object.ModeGitlink:
			return ValueState("160000"), nil
		default:
			return UnspecifiedState(), &UnavailableError{
				Path:   path,
				Attr:   modeAttr,
				Source: "index",
				Detail: fmt.Sprintf("unsupported index entry mode %06o", uint32(ie.Mode)),
			}
		}

	default:
		return UnspecifiedState(), &UnavailableError{
			Path:   path,
			Attr:   modeAttr,
			Detail: fmt.Sprintf("invalid ModeDirection %v", s.modeDir),
		}
	}
}

func wrapSourceErr(ctx context.Context, path, firstAttr, srcName, detail string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
	if errors.Is(err, worktree.ErrOutsideRoot) {
		return err
	}
	var existing *UnavailableError
	if errors.As(err, &existing) && existing != nil {
		cp := *existing
		if cp.Path == "" {
			cp.Path = path
		}
		if cp.Attr == "" {
			cp.Attr = firstAttr
		}
		if cp.Source == "" {
			cp.Source = srcName
		}
		return &cp
	}
	return &UnavailableError{
		Path:   path,
		Attr:   firstAttr,
		Source: srcName,
		Detail: detail,
		Err:    err,
	}
}
