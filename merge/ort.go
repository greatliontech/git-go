package merge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

type versionSpec struct {
	mode  object.Mode
	id    object.ID
	obj   object.Object
	entry object.Entry
}

func (v *versionSpec) resolveObject() object.Object {
	if v.obj != nil {
		return v.obj
	}
	if v.entry == nil {
		return nil
	}
	o, ok := v.entry.Object()
	if !ok || o == nil {
		return nil
	}
	v.obj = o
	return o
}

func (v *versionSpec) copyTargetFrom(src versionSpec) {
	v.id = src.id
	v.obj = src.obj
	v.entry = src.entry
}

func (v versionSpec) equalValue(other versionSpec) bool {
	return v.mode == other.mode && v.id == other.id
}

func entrySpec(e object.Entry) versionSpec {
	if e == nil {
		return versionSpec{}
	}
	return versionSpec{
		mode:  e.Mode(),
		id:    e.TargetID(),
		entry: e,
	}
}

func entriesMatch(a, b object.Entry) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Mode() == b.Mode() && a.TargetID() == b.TargetID()
}

type memOverlayReader struct {
	format object.Format
	base   object.Reader
	inMem  map[object.ID]object.Object
}

var (
	_ object.Reader         = (*memOverlayReader)(nil)
	_ object.Formatter      = (*memOverlayReader)(nil)
	_ object.Checker        = (*memOverlayReader)(nil)
	_ object.StoreUnwrapper = (*memOverlayReader)(nil)
)

func newMemOverlayReader(format object.Format, base object.Reader) *memOverlayReader {
	if ov, ok := base.(*memOverlayReader); ok && ov.format == format {
		return ov
	}
	return &memOverlayReader{
		format: format,
		base:   base,
		inMem:  make(map[object.ID]object.Object),
	}
}

func (m *memOverlayReader) Format() object.Format      { return m.format }
func (m *memOverlayReader) UnwrapStore() object.Reader { return m.base }

func (m *memOverlayReader) put(obj object.Object) object.Object {
	bound := object.BindReader(obj, m)
	m.inMem[bound.ID()] = bound
	return bound
}

func (m *memOverlayReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if _, ok := m.inMem[id]; ok {
		return true, nil
	}
	if m.base == nil {
		return false, nil
	}
	if c, ok := object.UnwrapAs[object.Checker](m.base); ok {
		return c.Has(ctx, id)
	}
	_, err := m.base.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
		return false, nil
	}
	return false, err
}

func (m *memOverlayReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if obj, ok := m.inMem[id]; ok {
		return obj, nil
	}
	if m.base == nil {
		return nil, &object.MissingObjectError{ID: id}
	}
	obj, err := m.base.Object(ctx, id)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	return object.BindReader(obj, m), nil
}

func wrapBuilderTreeError(path string, err error) error {
	if err == nil {
		return nil
	}
	var inv *object.InvalidObjectError
	if errors.As(err, &inv) && inv != nil {
		return &InvalidMergeTreeError{
			Path:   path,
			Check:  inv.Check,
			Field:  inv.Field,
			Detail: inv.Error(),
			Cause:  err,
		}
	}
	return &InvalidMergeTreeError{
		Path:   path,
		Check:  "tree_builder",
		Detail: err.Error(),
		Cause:  err,
	}
}

func wrapResolverBuilderError(seamName, path string, groupPaths []string, ans []PathAssignment, check, detail string, cause error) error {
	return &InvalidSeamAnswerError{
		Role:       "resolver",
		Seam:       seamName,
		Path:       path,
		Check:      check,
		Detail:     detail,
		GroupPaths: slices.Clone(groupPaths),
		Answer:     slices.Clone(ans),
		Cause:      cause,
	}
}

func validateTreeOptionsUpfront(opts TreeOptions) (mergetext.Options, string, error) {
	if opts.SimilarityMinimum < 0 || opts.SimilarityMinimum > diff.MaxGitScore {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "SimilarityMinimum",
			Reason: "similarity minimum score must be in [0, 60000]",
		}
	}
	if opts.BasenameFactor < 0 || opts.BasenameFactor > 100 {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "BasenameFactor",
			Reason: "basename factor must be in [0, 100]",
		}
	}
	if opts.RenameLimit < 0 {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "RenameLimit",
			Reason: "rename limit must be non-negative",
		}
	}
	if !opts.DirectoryRenames.Valid() {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "DirectoryRenames",
			Value:  opts.DirectoryRenames.String(),
			Reason: "directory rename policy must be false, true, or conflict",
		}
	}
	if opts.Depth < 0 {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "Depth",
			Reason: "recursion depth must be non-negative",
		}
	}
	if opts.Inner != (opts.Depth > 0) {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "Inner",
			Reason: "inner flag must be true if and only if depth > 0",
		}
	}
	subtreePrefix, err := normalizeSubtreePrefix(opts.SubtreePrefix)
	if err != nil {
		return mergetext.Options{}, "", err
	}
	if fn, ok := opts.DetectionPolicy.(diff.DetectionPolicyFunc); ok && fn == nil {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "DetectionPolicy",
			Reason: "nil DetectionPolicyFunc",
		}
	}
	if opts.DetectionPolicy != nil {
		if pv, ok := opts.DetectionPolicy.(diff.PolicyValidator); ok {
			if vErr := pv.Validate(); vErr != nil {
				return mergetext.Options{}, "", &InvalidMergeOptionsError{
					Option: "DetectionPolicy",
					Reason: vErr.Error(),
					Cause:  vErr,
				}
			}
		}
	}
	if fn, ok := opts.DirectoryPolicy.(DirectoryInferencePolicyFunc); ok && fn == nil {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "DirectoryPolicy",
			Reason: "nil DirectoryInferencePolicyFunc",
		}
	}
	if fn, ok := opts.Renormalizer.(RenormalizerFunc); ok && fn == nil {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "Renormalizer",
			Reason: "nil RenormalizerFunc",
		}
	}
	if opts.Renormalize && opts.Renormalizer == nil {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "Renormalizer",
			Reason: "Renormalize=true requires a non-nil Renormalizer",
		}
	}
	if fn, ok := opts.Submodules.(SubmoduleResolverFunc); ok && fn == nil {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "Submodules",
			Reason: "nil SubmoduleResolverFunc",
		}
	}
	if fn, ok := opts.Resolver.(PathResolverFunc); ok && fn == nil {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "Resolver",
			Reason: "nil PathResolverFunc",
		}
	}
	if fr, ok := opts.Resolver.(favorPathResolver); ok && !fr.favor.Valid() {
		return mergetext.Options{}, "", &InvalidMergeOptionsError{
			Option: "Resolver",
			Value:  fr.favor.String(),
			Reason: "favor must be none, ours, or theirs",
		}
	}
	contentOpts, err := resolveContentOptions(opts.Content, mergetext.ProfileTree)
	if err != nil {
		return mergetext.Options{}, "", err
	}
	return contentOpts, subtreePrefix, nil
}

func admitTreeInputs(r object.Reader, base, ours, theirs object.Tree) (object.Format, error) {
	if ours == nil {
		return object.FormatUnset, &InvalidMergeOptionsError{
			Option: "Ours",
			Reason: "ours tree must not be nil",
		}
	}
	if theirs == nil {
		return object.FormatUnset, &InvalidMergeOptionsError{
			Option: "Theirs",
			Reason: "theirs tree must not be nil",
		}
	}

	var format object.Format
	if r != nil {
		if f, ok := object.UnwrapAs[object.Formatter](r); ok && f.Format().Valid() {
			format = f.Format()
		}
	}
	checkTree := func(t object.Tree) error {
		if t == nil {
			return nil
		}
		tf := t.Format()
		if !tf.Valid() {
			return &object.InvalidIDError{Format: tf}
		}
		if !format.Valid() {
			format = tf
		} else if tf != format {
			return &object.FormatMismatchError{Expected: format, Actual: tf, ID: t.ID()}
		}
		tid := t.ID()
		if tid.IsSet() && tid.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: tid.Format(), ID: tid}
		}
		if tid.IsAbsent() {
			return &object.InvalidLookupArgumentError{ID: tid}
		}
		if t.Kind() != object.KindTree {
			return &object.UnexpectedObjectTypeError{
				ID:       tid,
				Expected: object.KindTree,
				Actual:   t.Kind(),
			}
		}
		return nil
	}
	if err := checkTree(base); err != nil {
		return object.FormatUnset, err
	}
	if err := checkTree(ours); err != nil {
		return object.FormatUnset, err
	}
	if err := checkTree(theirs); err != nil {
		return object.FormatUnset, err
	}
	return format, nil
}

// Trees merges base (which may be nil for an empty tree), ours, and theirs
// purely in memory using three-way tree merging, returning the unpersisted
// merged or partial [object.Tree] and structured [Conflict] descriptors.
func Trees(
	ctx context.Context,
	r object.Reader,
	base, ours, theirs object.Tree,
	opts TreeOptions,
) (TreeResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in Trees is misuse")
	}
	contentOpts, subtreePrefix, err := validateTreeOptionsUpfront(opts)
	if err != nil {
		return TreeResult{}, err
	}
	format, err := admitTreeInputs(r, base, ours, theirs)
	if err != nil {
		return TreeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeResult{}, err
	}

	if r == nil {
		for _, t := range [3]object.Tree{ours, theirs, base} {
			if br := object.BoundReader(t); br != nil {
				r = br
				break
			}
		}
	}
	overlay := newMemOverlayReader(format, r)
	return runORTNonRecursive(ctx, format, overlay, base, ours, theirs, opts, contentOpts, subtreePrefix)
}

// composedNode represents one resolved or reused entry fed into the shared
// PathResolver and bottom-up tree builder.
type composedNode struct {
	path      string
	dirName   string
	clean     bool
	omitted   bool
	reusedDir bool
	result    versionSpec
}

// treeComposer holds the shared tree composition, notice, resolver, and
// bottom-up builder state used by both three-way tree merges and ResolveStrategy.
type treeComposer struct {
	format       object.Format
	overlay      *memOverlayReader
	opts         TreeOptions
	contentOpts  mergetext.Options
	materialize  bool
	composed     map[string]*composedNode
	nodeSlab     []composedNode
	noticesByKey map[string][]Notice
	settlements  []PathSettlement
}

func (c *treeComposer) allocNode() *composedNode {
	if len(c.nodeSlab) == 0 {
		c.nodeSlab = make([]composedNode, 16)
	}
	n := &c.nodeSlab[0]
	c.nodeSlab = c.nodeSlab[1:]
	return n
}

func (c *treeComposer) emitNotice(t NoticeType, paths ...string) {
	if len(paths) == 0 {
		return
	}
	primary := paths[0]
	c.noticesByKey[primary] = append(c.noticesByKey[primary], Notice{
		Type:  t,
		Paths: slices.Clone(paths),
	})
}

func (c *treeComposer) sortedNotices() []Notice {
	if len(c.noticesByKey) == 0 {
		return nil
	}
	keys := make([]string, 0, len(c.noticesByKey))
	for k := range c.noticesByKey {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []Notice
	for _, k := range keys {
		out = append(out, c.noticesByKey[k]...)
	}
	return out
}

func (c *treeComposer) loadSubtreeByID(ctx context.Context, spec versionSpec) (object.Tree, error) {
	if obj := spec.resolveObject(); obj != nil {
		if t, ok := obj.(object.Tree); ok {
			return t, nil
		}
	}
	obj, err := c.overlay.Object(ctx, spec.id)
	if err != nil {
		return nil, object.AttachSourceErrorID(spec.id, err)
	}
	t, ok := obj.(object.Tree)
	if !ok {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       spec.id,
			Expected: object.KindTree,
			Actual:   obj.Kind(),
		}
	}
	return t, nil
}

// leafMergeState holds the three-way file state and resolution outcome for a
// single non-directory path during a three-way tree merge.
type leafMergeState struct {
	path      string
	base      versionSpec
	hasBase   bool
	ours      versionSpec
	hasOurs   bool
	theirs    versionSpec
	hasTheirs bool

	basePath   string
	oursPath   string
	theirsPath string

	renameSource     string
	divergentTargets []string
	forceConflict    bool
	isRenameDelete   bool

	clean             bool
	cleanBeforeDF     bool
	omitted           bool
	result            versionSpec
	dfActive          bool
	dfFileSide        int
	relocatedPath     string
	modeOnlyUnres     bool
	subMergeCommits   []object.ID
	pendingSettlement *PathSettlement

	// Distinct-mode outer materialization can emit two separate leaf files.
	distinctResolved bool
	distinctOursPath string
	distinctThrsPath string
}

func (l *leafMergeState) sideEntry(sideIdx int) (versionSpec, bool) {
	if sideIdx == 0 {
		return l.ours, l.hasOurs
	}
	return l.theirs, l.hasTheirs
}

func (l *leafMergeState) setSideEntry(sideIdx int, spec versionSpec, present bool, origPath string) {
	if sideIdx == 0 {
		l.ours = spec
		l.hasOurs = present
		l.oursPath = origPath
		return
	}
	l.theirs = spec
	l.hasTheirs = present
	l.theirsPath = origPath
}

func (l *leafMergeState) sidePath(sideIdx int) string {
	if sideIdx == 0 {
		return l.oursPath
	}
	return l.theirsPath
}

func (l *leafMergeState) labelsFor(fallback string) [3]string {
	bp := l.basePath
	if bp == "" {
		bp = fallback
	}
	op := l.oursPath
	if op == "" {
		op = fallback
	}
	tp := l.theirsPath
	if tp == "" {
		tp = fallback
	}
	return [3]string{bp, op, tp}
}

type fileRenamePair struct {
	oldPath string
	newPath string
	sideIdx int // 0 = ours, 1 = theirs
}

type treeMergeRunner struct {
	treeComposer

	baseLabel   string
	oursLabel   string
	theirsLabel string
	dirPolicy   DirectoryRenamePolicy

	leaves     map[string]*leafMergeState
	leafSlab   []leafMergeState
	copiedDirs map[string]versionSpec
	baseDirs   map[string]struct{}
	sideDirs   [2]map[string]struct{}

	evidence             []diff.DetectionEvidence
	renameLimit          *RenameLimitNotice
	warmSide             int // 0 = none, 1 = ours warm, 2 = theirs warm
	warmRenames          map[string]string
	warmConfirmedDeletes map[string]struct{}
	nextRenames          [2]map[string]string
	nextConfirmedDeletes [2]map[string]struct{}
	cacheValid           bool
}

func runORTNonRecursive(
	ctx context.Context,
	format object.Format,
	overlay *memOverlayReader,
	base, ours, theirs object.Tree,
	opts TreeOptions,
	contentOpts mergetext.Options,
	subtreePrefix string,
) (TreeResult, error) {
	if opts.SubtreeAuto || subtreePrefix != "" {
		var err error
		theirs, err = shiftTreeObject(ctx, format, overlay, ours, theirs, opts.SubtreeAuto, subtreePrefix)
		if err != nil {
			return TreeResult{}, err
		}
		baseForShift := base
		if baseForShift == nil {
			baseForShift, err = object.NewTree(ctx, format, nil)
			if err != nil {
				return TreeResult{}, err
			}
			baseForShift = overlay.put(baseForShift).(object.Tree)
		}
		base, err = shiftTreeObject(ctx, format, overlay, ours, baseForShift, opts.SubtreeAuto, subtreePrefix)
		if err != nil {
			return TreeResult{}, err
		}
	}

	baseLabel := opts.BaseLabel
	if baseLabel == "" {
		if base == nil {
			baseLabel = "empty tree"
		} else {
			baseLabel = "base"
		}
	}
	oursLabel := opts.OursLabel
	if oursLabel == "" {
		oursLabel = "ours"
	}
	theirsLabel := opts.TheirsLabel
	if theirsLabel == "" {
		theirsLabel = "theirs"
	}
	dirPolicy := opts.DirectoryRenames
	materialize := opts.MaterializeConflicts
	if opts.Inner {
		oursLabel = "Temporary merge branch 1"
		theirsLabel = "Temporary merge branch 2"
		dirPolicy = DirectoryRenamesFalse
		contentOpts.Favor = mergetext.FavorNone
		materialize = true
	}

	cache := opts.RenameCache

	var baseID object.ID
	if base != nil {
		baseID = base.ID()
	} else {
		emptyT, err := object.NewTree(ctx, format, nil)
		if err != nil {
			return TreeResult{}, err
		}
		baseID = emptyT.ID()
	}

	cacheEligible := cache != nil &&
		opts.DetectRenames &&
		dirPolicy != DirectoryRenamesFalse &&
		!opts.Inner &&
		opts.DetectionPolicy == nil &&
		opts.DirectoryPolicy == nil &&
		!opts.SubtreeAuto &&
		subtreePrefix == ""

	warmSide := 0
	var warmRenames map[string]string
	var warmConfirmedDeletes map[string]struct{}
	if cacheEligible && cache.active &&
		cache.format == format &&
		cache.similarityMinimum == opts.SimilarityMinimum &&
		cache.basenameFactor == opts.BasenameFactor &&
		cache.renameLimit == opts.RenameLimit {
		switch {
		case baseID == cache.prevTheirs && ours.ID() == cache.prevResult:
			warmSide = 1
			warmRenames = maps.Clone(cache.renames[0])
			warmConfirmedDeletes = maps.Clone(cache.confirmedDeletes[0])
		case baseID == cache.prevOurs && theirs.ID() == cache.prevResult:
			warmSide = 2
			warmRenames = maps.Clone(cache.renames[1])
			warmConfirmedDeletes = maps.Clone(cache.confirmedDeletes[1])
		}
	}

	// O(1) root fast-path when two input trees have identical object IDs.
	if !opts.SubtreeAuto && subtreePrefix == "" {
		var trivialWinner object.Tree
		switch {
		case ours.ID() == theirs.ID():
			trivialWinner = ours
		case theirs.ID() == baseID:
			trivialWinner = ours
		case ours.ID() == baseID:
			trivialWinner = theirs
		}
		if trivialWinner != nil {
			for _, rt := range [3]object.Tree{base, ours, theirs} {
				if rt != nil {
					if _, err := rt.Size(ctx); err != nil {
						return TreeResult{}, object.AttachSourceErrorID(rt.ID(), err)
					}
				}
			}
			if object.BoundReader(trivialWinner) == nil && overlay.base != nil {
				trivialWinner = object.BindReader(trivialWinner, overlay.base).(object.Tree)
			}
			if cache != nil {
				if cacheEligible {
					var nextRen [2]map[string]string
					var nextDel [2]map[string]struct{}
					if warmSide > 0 {
						nextRen[warmSide-1] = warmRenames
						nextDel[warmSide-1] = warmConfirmedDeletes
					}
					cache.commit(format, opts, baseID, ours.ID(), theirs.ID(), trivialWinner.ID(), nextRen, nextDel)
				} else {
					cache.resetAll()
				}
			}
			return TreeResult{
				Tree:                trivialWinner,
				MaterializedMarkers: materialize,
			}, nil
		}
	}

	nextRen := [2]map[string]string{make(map[string]string), make(map[string]string)}
	nextDel := [2]map[string]struct{}{make(map[string]struct{}), make(map[string]struct{})}
	if warmSide > 0 {
		if warmRenames != nil {
			nextRen[warmSide-1] = maps.Clone(warmRenames)
		}
		if warmConfirmedDeletes != nil {
			nextDel[warmSide-1] = maps.Clone(warmConfirmedDeletes)
		}
	}

	runner := &treeMergeRunner{
		treeComposer: treeComposer{
			format:       format,
			overlay:      overlay,
			opts:         opts,
			contentOpts:  contentOpts,
			materialize:  materialize,
			composed:     make(map[string]*composedNode),
			noticesByKey: make(map[string][]Notice),
		},
		baseLabel:            baseLabel,
		oursLabel:            oursLabel,
		theirsLabel:          theirsLabel,
		dirPolicy:            dirPolicy,
		leaves:               make(map[string]*leafMergeState),
		copiedDirs:           make(map[string]versionSpec),
		baseDirs:             make(map[string]struct{}),
		sideDirs:             [2]map[string]struct{}{make(map[string]struct{}), make(map[string]struct{})},
		warmSide:             warmSide,
		warmRenames:          warmRenames,
		warmConfirmedDeletes: warmConfirmedDeletes,
		nextRenames:          nextRen,
		nextConfirmedDeletes: nextDel,
		cacheValid:           cacheEligible,
	}

	// Phase 1: Walk three-way trees, copying provably unchanged subtrees whole.
	if err := runner.collectLevel(ctx, "", base, ours, theirs); err != nil {
		return TreeResult{}, err
	}

	// Phase 2: Detect file renames, infer directory renames, and align leaves.
	if opts.DetectRenames {
		if err := runner.resolveRenames(ctx); err != nil {
			return TreeResult{}, err
		}
	}

	// Phase 3: Batch-prefetch promised blobs, merge leaves, resolve D/F collisions,
	// run PathResolver, and build the unpersisted result tree.
	resultTree, conflicts, err := runner.resolveAndCompose(ctx)
	if err != nil {
		return TreeResult{}, err
	}

	res := TreeResult{
		Tree:                resultTree,
		Conflicts:           conflicts,
		Settlements:         runner.settlements,
		Notices:             runner.sortedNotices(),
		RenameLimit:         runner.renameLimit,
		DetectionEvidence:   runner.evidence,
		MaterializedMarkers: materialize,
	}
	if cache != nil {
		if runner.cacheValid && res.Clean() && len(res.Settlements) == 0 && runner.renameLimit == nil {
			cache.commit(format, opts, baseID, ours.ID(), theirs.ID(), resultTree.ID(), runner.nextRenames, runner.nextConfirmedDeletes)
		} else {
			cache.resetAll()
		}
	}
	return res, nil
}

// -----------------------------------------------------------------------------
// Phase 1: Clean three-way recursive tree collection
// -----------------------------------------------------------------------------

type threeWayLevelRow struct {
	name   string
	base   object.Entry
	ours   object.Entry
	theirs object.Entry
}

func loadSortedLevelEntries(ctx context.Context, t object.Tree) ([]object.Entry, error) {
	if t == nil {
		return nil, nil
	}
	raw, err := t.Entries(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(t.ID(), err)
	}
	strictlySorted := true
	for i := 1; i < len(raw); i++ {
		if raw[i-1].Name() >= raw[i].Name() {
			strictlySorted = false
			break
		}
	}
	if strictlySorted {
		return raw, nil
	}
	sorted := slices.Clone(raw)
	slices.SortFunc(sorted, func(a, b object.Entry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	for i := 1; i < len(sorted); i++ {
		if sorted[i-1].Name() == sorted[i].Name() {
			return nil, &object.MalformedObjectError{
				ID:     t.ID(),
				Field:  sorted[i].Name(),
				Detail: "duplicate entry name in tree",
			}
		}
	}
	return sorted, nil
}

func groupThreeTreeLevel(ctx context.Context, t0, t1, t2 object.Tree) ([]threeWayLevelRow, error) {
	e0, err := loadSortedLevelEntries(ctx, t0)
	if err != nil {
		return nil, err
	}
	var e1 []object.Entry
	if t0 != nil && t1 != nil && t0.ID() == t1.ID() && object.HasInMemoryPayload(t0) == object.HasInMemoryPayload(t1) {
		e1 = e0
	} else {
		e1, err = loadSortedLevelEntries(ctx, t1)
		if err != nil {
			return nil, err
		}
	}
	var e2 []object.Entry
	switch {
	case t0 != nil && t2 != nil && t0.ID() == t2.ID() && object.HasInMemoryPayload(t0) == object.HasInMemoryPayload(t2):
		e2 = e0
	case t1 != nil && t2 != nil && t1.ID() == t2.ID() && object.HasInMemoryPayload(t1) == object.HasInMemoryPayload(t2):
		e2 = e1
	default:
		e2, err = loadSortedLevelEntries(ctx, t2)
		if err != nil {
			return nil, err
		}
	}

	lists := [3][]object.Entry{e0, e1, e2}
	var idx [3]int
	rows := make([]threeWayLevelRow, 0, max(len(e0), len(e1), len(e2)))

	for idx[0] < len(lists[0]) || idx[1] < len(lists[1]) || idx[2] < len(lists[2]) {
		first := ""
		hasFirst := false
		for s := range 3 {
			if idx[s] >= len(lists[s]) {
				continue
			}
			nm := lists[s][idx[s]].Name()
			if !hasFirst || nm < first {
				first = nm
				hasFirst = true
			}
		}
		row := threeWayLevelRow{name: first}
		if idx[0] < len(lists[0]) && lists[0][idx[0]].Name() == first {
			row.base = lists[0][idx[0]]
			idx[0]++
		}
		if idx[1] < len(lists[1]) && lists[1][idx[1]].Name() == first {
			row.ours = lists[1][idx[1]]
			idx[1]++
		}
		if idx[2] < len(lists[2]) && lists[2][idx[2]].Name() == first {
			row.theirs = lists[2][idx[2]]
			idx[2]++
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func splitDirAndBase(p string) (string, string) {
	idx := strings.LastIndexByte(p, '/')
	if idx < 0 {
		return "", p
	}
	return p[:idx], p[idx+1:]
}

func (m *treeMergeRunner) getOrCreateLeaf(path string) *leafMergeState {
	l := m.leaves[path]
	if l == nil {
		if len(m.leafSlab) == 0 {
			m.leafSlab = make([]leafMergeState, 16)
		}
		l = &m.leafSlab[0]
		m.leafSlab = m.leafSlab[1:]
		l.path = path
		l.basePath = path
		l.oursPath = path
		l.theirsPath = path
		m.leaves[path] = l
	}
	return l
}

func (m *treeMergeRunner) collectLevel(ctx context.Context, dirPrefix string, tBase, tOurs, tTheirs object.Tree) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rows, err := groupThreeTreeLevel(ctx, tBase, tOurs, tTheirs)
	if err != nil {
		return err
	}
	for _, row := range rows {
		fullPath := joinPath(dirPrefix, row.name)
		if !isValidTreeEntryName(row.name) {
			return &InvalidMergeTreeError{
				Path:   fullPath,
				Check:  "badTree",
				Field:  row.name,
				Detail: fmt.Sprintf("invalid tree entry name %q", row.name),
			}
		}

		bDir := row.base != nil && row.base.Mode() == object.ModeDir
		oDir := row.ours != nil && row.ours.Mode() == object.ModeDir
		tDir := row.theirs != nil && row.theirs.Mode() == object.ModeDir

		if bDir {
			m.baseDirs[fullPath] = struct{}{}
		}
		if oDir {
			m.sideDirs[0][fullPath] = struct{}{}
		}
		if tDir {
			m.sideDirs[1][fullPath] = struct{}{}
		}

		// Fast-path: identical directory in all three trees can be copied whole
		// without descending.
		if bDir && oDir && tDir &&
			row.base.TargetID() == row.ours.TargetID() &&
			row.ours.TargetID() == row.theirs.TargetID() {
			m.copiedDirs[fullPath] = entrySpec(row.ours)
			continue
		}

		// Fast-path when rename detection is disabled: any subtree matching on
		// both sides (with no file conflict) or changed on only one side can be
		// copied or dropped whole.
		if !m.opts.DetectRenames {
			bFile := row.base != nil && !bDir
			oFile := row.ours != nil && !oDir
			tFile := row.theirs != nil && !tDir
			if !bFile && !oFile && !tFile {
				switch {
				case oDir && tDir && row.ours.TargetID() == row.theirs.TargetID():
					m.copiedDirs[fullPath] = entrySpec(row.ours)
					continue
				case bDir && oDir && row.base.TargetID() == row.ours.TargetID():
					if tDir {
						m.copiedDirs[fullPath] = entrySpec(row.theirs)
					}
					continue
				case bDir && tDir && row.base.TargetID() == row.theirs.TargetID():
					if oDir {
						m.copiedDirs[fullPath] = entrySpec(row.ours)
					}
					continue
				}
			}
		}

		// Fast-path: identical non-directory leaf in all three trees can be
		// placed directly into the composed output without rename or content work.
		if row.base != nil && !bDir &&
			row.ours != nil && !oDir &&
			row.theirs != nil && !tDir &&
			entriesMatch(row.base, row.ours) &&
			entriesMatch(row.ours, row.theirs) {
			m.putComposedLeaf(fullPath, entrySpec(row.ours), true)
			continue
		}

		// Record any non-directory leaf entries present at this path.
		if (row.base != nil && !bDir) || (row.ours != nil && !oDir) || (row.theirs != nil && !tDir) {
			l := m.getOrCreateLeaf(fullPath)
			if row.base != nil && !bDir {
				l.base = entrySpec(row.base)
				l.hasBase = true
			}
			if row.ours != nil && !oDir {
				l.ours = entrySpec(row.ours)
				l.hasOurs = true
			}
			if row.theirs != nil && !tDir {
				l.theirs = entrySpec(row.theirs)
				l.hasTheirs = true
			}
		}

		// Descend into any directory entries at this path.
		if bDir || oDir || tDir {
			var subB, subO, subT object.Tree
			if bDir {
				subB, err = resolveSubtreeFromEntry(ctx, m.overlay, tBase, row.base)
				if err != nil {
					return err
				}
			}
			if oDir {
				subO, err = resolveSubtreeFromEntry(ctx, m.overlay, tOurs, row.ours)
				if err != nil {
					return err
				}
			}
			if tDir {
				subT, err = resolveSubtreeFromEntry(ctx, m.overlay, tTheirs, row.theirs)
				if err != nil {
					return err
				}
			}
			if err := m.collectLevel(ctx, fullPath, subB, subO, subT); err != nil {
				return err
			}
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Phase 2: Clean rename & directory-rename resolution
// -----------------------------------------------------------------------------

func (m *treeMergeRunner) resolveRenames(ctx context.Context) error {
	var removedDirs [2]map[string]diff.RemovedDirDecision
	removedDirs[0] = m.computeRemovedDirs(0)
	removedDirs[1] = m.computeRemovedDirs(1)

	var sideRenames [2][]fileRenamePair
	var dirVotes [2]map[string]map[string]int
	for sideIdx := range 2 {
		pairs, votes, err := m.detectSideRenames(ctx, sideIdx, removedDirs[sideIdx])
		if err != nil {
			return err
		}
		sideRenames[sideIdx] = pairs
		dirVotes[sideIdx] = votes
	}

	if m.dirPolicy != DirectoryRenamesFalse {
		if err := m.inferAndApplyDirRenames(ctx, removedDirs, dirVotes, &sideRenames); err != nil {
			return err
		}
	}

	return m.applyResolvedFileRenames(ctx, sideRenames)
}

func (m *treeMergeRunner) computeRemovedDirs(sideIdx int) map[string]diff.RemovedDirDecision {
	out := make(map[string]diff.RemovedDirDecision)
	for d := range m.baseDirs {
		if _, kept := m.sideDirs[sideIdx][d]; !kept {
			out[d] = diff.DirNotRelevant
		}
	}
	if len(out) == 0 || m.dirPolicy == DirectoryRenamesFalse {
		return out
	}

	// Step 1: Mark every removed ancestor of a leaf added on the opposite side
	// as DirRelevantForSelf so votes for that directory are tallied.
	otherIdx := 1 - sideIdx
	for p, l := range m.leaves {
		if l.hasBase {
			continue
		}
		if _, addedOther := l.sideEntry(otherIdx); !addedOther {
			continue
		}
		cur, _ := splitDirAndBase(p)
		for cur != "" {
			if _, removed := out[cur]; removed {
				out[cur] = diff.DirRelevantForSelf
			}
			cur, _ = splitDirAndBase(cur)
		}
	}

	// Step 2: Propagate downward — mark removed descendants of any
	// DirRelevantForSelf directory as DirRelevantForAncestor so file renames
	// inside nested subdirectories propagate their votes upward.
	for d, state := range out {
		if state != diff.DirNotRelevant {
			continue
		}
		cur, _ := splitDirAndBase(d)
		for cur != "" {
			if ancState, ok := out[cur]; ok && ancState == diff.DirRelevantForSelf {
				out[d] = diff.DirRelevantForAncestor
				break
			}
			cur, _ = splitDirAndBase(cur)
		}
	}
	return out
}

func (m *treeMergeRunner) isLocationRelevant(path string, removedDirs map[string]diff.RemovedDirDecision) bool {
	if len(removedDirs) == 0 || m.dirPolicy == DirectoryRenamesFalse {
		return false
	}
	cur, _ := splitDirAndBase(path)
	for cur != "" {
		if state, ok := removedDirs[cur]; ok && state != diff.DirNotRelevant {
			return true
		}
		cur, _ = splitDirAndBase(cur)
	}
	return false
}

func (m *treeMergeRunner) makeDetectionContentSource() diff.ContentSource {
	return diff.FuncContentSource{
		SizeFunc: func(ctx context.Context, side diff.Side) (uint64, error) {
			obj, err := m.overlay.Object(ctx, side.ID)
			if err != nil {
				return 0, object.AttachSourceErrorID(side.ID, err)
			}
			if obj.Kind() != object.KindBlob {
				return 0, &object.UnexpectedObjectTypeError{
					ID:       side.ID,
					Expected: object.KindBlob,
					Actual:   obj.Kind(),
				}
			}
			sz, err := obj.Size(ctx)
			if err != nil {
				return 0, object.AttachSourceErrorID(side.ID, err)
			}
			return sz, nil
		},
		ReadFunc: func(ctx context.Context, side diff.Side) ([]byte, error) {
			return m.readBlobBytes(ctx, side.ID, side.Path)
		},
	}
}

func (m *treeMergeRunner) detectSideRenames(
	ctx context.Context,
	sideIdx int,
	removedDirs map[string]diff.RemovedDirDecision,
) ([]fileRenamePair, map[string]map[string]int, error) {
	otherIdx := 1 - sideIdx
	sortedPaths := make([]string, 0, len(m.leaves))
	for p := range m.leaves {
		sortedPaths = append(sortedPaths, p)
	}
	slices.Sort(sortedPaths)

	deleted := make(map[string]versionSpec)
	added := make(map[string]versionSpec)
	relevant := make(map[string]diff.RelevantSourceReason)

	for _, p := range sortedPaths {
		l := m.leaves[p]
		curSpec, hasCur := l.sideEntry(sideIdx)
		othSpec, hasOth := l.sideEntry(otherIdx)

		if l.hasBase && !hasCur {
			deleted[p] = l.base
			contentMod := !hasOth || !othSpec.equalValue(l.base)
			locRel := m.isLocationRelevant(p, removedDirs)
			switch {
			case contentMod:
				relevant[p] = diff.RelevantContent
			case locRel:
				relevant[p] = diff.RelevantLocation
			}
		} else if !l.hasBase && hasCur {
			added[p] = curSpec
		}
	}

	// Apply cached pairs from a warm sequential RenameCache step.
	var confirmed []fileRenamePair
	var knownPairs []diff.KnownPair
	cachedTargets := make(map[string]struct{})
	cachedSources := make(map[string]struct{})

	if m.warmSide == sideIdx+1 {
		warmKeys := make([]string, 0, len(m.warmRenames))
		for oldP := range m.warmRenames {
			warmKeys = append(warmKeys, oldP)
		}
		slices.Sort(warmKeys)
		for _, oldP := range warmKeys {
			newP := m.warmRenames[oldP]
			if _, isDel := deleted[oldP]; !isDel {
				continue
			}
			if _, isAdd := added[newP]; !isAdd {
				continue
			}
			confirmed = append(confirmed, fileRenamePair{oldPath: oldP, newPath: newP, sideIdx: sideIdx})
			knownPairs = append(knownPairs, diff.KnownPair{OldPath: oldP, NewPath: newP})
			cachedSources[oldP] = struct{}{}
			cachedTargets[newP] = struct{}{}
			delete(relevant, oldP)
		}
		delKeys := make([]string, 0, len(m.warmConfirmedDeletes))
		for oldP := range m.warmConfirmedDeletes {
			delKeys = append(delKeys, oldP)
		}
		slices.Sort(delKeys)
		for _, oldP := range delKeys {
			if _, isDel := deleted[oldP]; !isDel {
				continue
			}
			if reason, isRel := relevant[oldP]; !isRel || reason != diff.RelevantContent {
				cachedSources[oldP] = struct{}{}
				knownPairs = append(knownPairs, diff.KnownPair{OldPath: oldP, NewPath: ""})
				delete(relevant, oldP)
			}
		}
	}

	// Build unmatched diff inputs for rename detection.
	var unmatched []diff.TreeDifference
	hasUncachedAdd := false
	hasUncachedDel := false
	for _, p := range sortedPaths {
		if spec, ok := deleted[p]; ok {
			if _, skip := cachedSources[p]; !skip {
				hasUncachedDel = true
				unmatched = append(unmatched, diff.TreeDifference{
					Path: p,
					Old: diff.Side{
						Present: true,
						Path:    p,
						Mode:    spec.mode,
						ID:      spec.id,
					},
					Status: diff.StatusDeleted,
				})
			}
		}
		if spec, ok := added[p]; ok {
			if _, skip := cachedTargets[p]; !skip {
				hasUncachedAdd = true
				unmatched = append(unmatched, diff.TreeDifference{
					Path: p,
					New: diff.Side{
						Present: true,
						Path:    p,
						Mode:    spec.mode,
						ID:      spec.id,
					},
					Status: diff.StatusAdded,
				})
			}
		}
	}

	// Skip detection when there is no uncached relevant source or no candidate
	// pair to compare.
	if len(relevant) == 0 || !hasUncachedDel || !hasUncachedAdd {
		votes := tallyDirectoryRenameVotes(confirmed, removedDirs)
		return confirmed, votes, nil
	}

	policy := m.opts.DetectionPolicy
	if policy == nil {
		policy = diff.GitDetectionPolicy(diff.GitDetectionOptions{
			Mode:           diff.DetectRenames,
			MinimumScore:   m.opts.SimilarityMinimum,
			BasenameFactor: m.opts.BasenameFactor,
			RenameLimit:    m.opts.RenameLimit,
			Merge: &diff.MergeDetectionConfig{
				RelevantSources:     relevant,
				RemovedDirs:         removedDirs,
				KnownPairs:          knownPairs,
				KeepDirRenameCounts: true,
			},
		})
	}

	report, err := diff.Detect(ctx, unmatched, diff.DetectionOptions{
		Policy:  policy,
		Content: m.makeDetectionContentSource(),
		Bounds:  diff.DefaultDetectionBounds(),
	})
	if err != nil {
		return nil, nil, err
	}
	m.evidence = append(m.evidence, report.Evidence)
	if report.Evidence.ExhaustiveSkipped {
		m.cacheValid = false
		if m.renameLimit == nil || report.Evidence.SuggestedLimit > m.renameLimit.SuggestedLimit {
			m.renameLimit = &RenameLimitNotice{
				ObservedSources:      report.Evidence.RemainingSources,
				ObservedDestinations: report.Evidence.RemainingDestinations,
				ConfiguredLimit:      report.Evidence.ConfiguredLimit,
				SuggestedLimit:       report.Evidence.SuggestedLimit,
			}
		}
	}

	for _, d := range report.Differences {
		st := d.Status
		if st == 0 {
			st = diff.ComputeStructuralStatus(d)
		}
		switch st {
		case diff.StatusRenamed:
			confirmed = append(confirmed, fileRenamePair{
				oldPath: d.Old.Path,
				newPath: d.New.Path,
				sideIdx: sideIdx,
			})
			m.nextRenames[sideIdx][d.Old.Path] = d.New.Path
		case diff.StatusDeleted:
			if !report.Evidence.ExhaustiveSkipped {
				if reason, wasRel := relevant[d.Old.Path]; wasRel && reason == diff.RelevantContent {
					m.nextConfirmedDeletes[sideIdx][d.Old.Path] = struct{}{}
				}
			}
		}
	}

	votes := report.DirRenameCounts
	if votes == nil {
		votes = tallyDirectoryRenameVotes(confirmed, removedDirs)
	}
	return confirmed, votes, nil
}

func tallyDirectoryRenameVotes(
	pairs []fileRenamePair,
	removedDirs map[string]diff.RemovedDirDecision,
) map[string]map[string]int {
	if len(removedDirs) == 0 || len(pairs) == 0 {
		return nil
	}
	counts := make(map[string]map[string]int)
	for _, p := range pairs {
		oldDir, newDir := p.oldPath, p.newPath
		first := true
		for {
			var oldBase, newBase string
			oldDir, oldBase = splitDirAndBase(oldDir)
			flag, ok := removedDirs[oldDir]
			if !ok {
				break
			}
			newDir, newBase = splitDirAndBase(newDir)
			if !first && oldBase != newBase {
				break
			}
			if first || flag == diff.DirRelevantForSelf {
				dstCounts := counts[oldDir]
				if dstCounts == nil {
					dstCounts = make(map[string]int)
					counts[oldDir] = dstCounts
				}
				dstCounts[newDir]++
			}
			first = false
			if flag == diff.DirNotRelevant || oldDir == "" || newDir == "" {
				break
			}
		}
	}
	return counts
}

func selectMajorityDirRenames(counts map[string]map[string]int) (map[string]string, []string) {
	if len(counts) == 0 {
		return nil, nil
	}
	renames := make(map[string]string)
	var splits []string

	srcDirs := make([]string, 0, len(counts))
	for d := range counts {
		srcDirs = append(srcDirs, d)
	}
	slices.Sort(srcDirs)

	for _, srcDir := range srcDirs {
		dstMap := counts[srcDir]
		bestDst := ""
		bestCnt := 0
		tied := false
		for dstDir, cnt := range dstMap {
			if cnt <= 0 {
				continue
			}
			switch {
			case cnt > bestCnt:
				bestCnt = cnt
				bestDst = dstDir
				tied = false
			case cnt == bestCnt:
				tied = true
			}
		}
		if bestCnt == 0 {
			continue
		}
		if tied {
			splits = append(splits, srcDir)
			continue
		}
		if bestDst != srcDir {
			renames[srcDir] = bestDst
		}
	}
	return renames, splits
}

func (m *treeMergeRunner) inferAndApplyDirRenames(
	ctx context.Context,
	removedDirs [2]map[string]diff.RemovedDirDecision,
	dirVotes [2]map[string]map[string]int,
	sideRenames *[2][]fileRenamePair,
) error {
	var inferred [2]map[string]string
	var splits [2]map[string]struct{}
	for sideIdx := range 2 {
		splits[sideIdx] = make(map[string]struct{})
		if len(dirVotes[sideIdx]) == 0 {
			continue
		}
		var rawRenames map[string]string
		var rawSplits []string
		if m.opts.DirectoryPolicy != nil {
			clonedCounts := make(map[string]map[string]int, len(dirVotes[sideIdx]))
			for src, dsts := range dirVotes[sideIdx] {
				clonedCounts[src] = maps.Clone(dsts)
			}
			ans, err := m.opts.DirectoryPolicy.InferDirectoryRenames(ctx, DirectoryInferenceRequest{
				Side:   sideIdx + 1,
				Counts: clonedCounts,
			})
			if err != nil {
				return err
			}
			rawRenames = ans.Renames
			rawSplits = ans.SplitSource
		} else {
			rawRenames, rawSplits = selectMajorityDirRenames(dirVotes[sideIdx])
		}
		inferred[sideIdx] = make(map[string]string, len(rawRenames))
		for srcDir, dstDir := range rawRenames {
			if _, removed := removedDirs[sideIdx][srcDir]; !removed {
				continue
			}
			if dstDir != srcDir {
				inferred[sideIdx][srcDir] = dstDir
			}
		}
		for _, sd := range rawSplits {
			if _, removed := removedDirs[sideIdx][sd]; removed {
				splits[sideIdx][sd] = struct{}{}
			}
		}
	}

	// Relocate eligible additions and rename destinations on each side based on
	// the opposite side's inferred directory renames and report unclear splits
	// only when an opposite-side addition actually falls under a split directory.
	// Snapshot occupancy and candidates for both sides up front so side-0 moves
	// never skew side-1 eligibility or blocking checks.
	type plannedMove struct {
		origPath   string
		targetPath string
		oldDir     string
		newDir     string
	}

	var occupiedFiles [2]map[string]struct{}
	var occupiedDirs [2]map[string]struct{}
	var candPathsBySide [2][]string
	var fileRenameSrcByDst [2]map[string]string
	baseFiles := make(map[string]struct{})
	for p, l := range m.leaves {
		if l.hasBase {
			baseFiles[p] = struct{}{}
		}
	}
	for p, n := range m.composed {
		if n != nil && !n.omitted && n.result.mode != object.ModeDir {
			baseFiles[p] = struct{}{}
		}
	}

	for addSideIdx := range 2 {
		renSideIdx := 1 - addSideIdx
		if len(inferred[renSideIdx]) == 0 && len(splits[renSideIdx]) == 0 {
			continue
		}
		occF := make(map[string]struct{})
		occD := make(map[string]struct{})
		for d := range m.sideDirs[addSideIdx] {
			occD[d] = struct{}{}
		}
		for p, n := range m.composed {
			if n == nil || n.omitted || n.result.mode == object.ModeDir {
				continue
			}
			occF[p] = struct{}{}
			cur, _ := splitDirAndBase(p)
			for cur != "" {
				occD[cur] = struct{}{}
				cur, _ = splitDirAndBase(cur)
			}
		}
		var cands []string
		for p, l := range m.leaves {
			if _, present := l.sideEntry(addSideIdx); present {
				occF[p] = struct{}{}
				cur, _ := splitDirAndBase(p)
				for cur != "" {
					occD[cur] = struct{}{}
					cur, _ = splitDirAndBase(cur)
				}
				if !l.hasBase {
					cands = append(cands, p)
				}
			}
		}
		slices.Sort(cands)
		occupiedFiles[addSideIdx] = occF
		occupiedDirs[addSideIdx] = occD
		candPathsBySide[addSideIdx] = cands

		srcByDst := make(map[string]string, len(sideRenames[addSideIdx]))
		for _, rp := range sideRenames[addSideIdx] {
			srcByDst[rp.newPath] = rp.oldPath
		}
		fileRenameSrcByDst[addSideIdx] = srcByDst
	}

	for renSideIdx := range 2 {
		if len(inferred[renSideIdx]) == 0 && len(splits[renSideIdx]) == 0 {
			continue
		}
		addSideIdx := 1 - renSideIdx
		occFiles := occupiedFiles[addSideIdx]
		occDirs := occupiedDirs[addSideIdx]
		candPaths := candPathsBySide[addSideIdx]
		renSrcByDst := fileRenameSrcByDst[addSideIdx]

		var moves []plannedMove
		targetSources := make(map[string][]string)

		for _, p := range candPaths {
			// Walk parent directories bottom-up to find the deepest renamed or
			// split ancestor.
			oldDir, newDir, suffix, isSplit, found := findDeepestDirOutcome(p, inferred[renSideIdx], splits[renSideIdx])
			if !found {
				continue
			}
			if isSplit {
				m.emitNotice(NoticeConflictDirRenameUnclearSplit, p, oldDir)
				continue
			}
			// Skip transitive re-renames when the opposite side renamed the
			// destination directory (or one of its ancestors).
			if isTargetDirRenamed(newDir, inferred[addSideIdx]) {
				m.emitNotice(NoticeDirRenameSkippedBothSides, oldDir, p, newDir)
				continue
			}
			targetPath := joinPath(newDir, suffix)
			if targetPath == p {
				continue
			}
			moves = append(moves, plannedMove{
				origPath:   p,
				targetPath: targetPath,
				oldDir:     oldDir,
				newDir:     newDir,
			})
			targetSources[targetPath] = append(targetSources[targetPath], p)
		}

		emittedCollision := make(map[string]bool)
		emittedBlocked := make(map[string]bool)

		for _, mv := range moves {
			if err := m.expandCopiedDirAncestors(ctx, mv.targetPath, &occupiedFiles, &occupiedDirs, baseFiles); err != nil {
				return err
			}
			_, inBase := baseFiles[mv.targetPath]
			baseBlocked := inBase && renSrcByDst[mv.origPath] != mv.targetPath
			if isPathBlockedOnSide(mv.targetPath, occFiles, occDirs) || baseBlocked {
				if !emittedBlocked[mv.targetPath] {
					emittedBlocked[mv.targetPath] = true
					srcs := slices.Clone(targetSources[mv.targetPath])
					slices.Sort(srcs)
					m.emitNotice(NoticeConflictDirRenameFileInWay, append([]string{mv.targetPath}, srcs...)...)
				}
				continue
			}
			if len(targetSources[mv.targetPath]) > 1 {
				if !emittedCollision[mv.targetPath] {
					emittedCollision[mv.targetPath] = true
					srcs := slices.Clone(targetSources[mv.targetPath])
					slices.Sort(srcs)
					m.emitNotice(NoticeConflictDirRenameCollision, append([]string{mv.targetPath}, srcs...)...)
				}
				continue
			}

			// Execute clean relocation from mv.origPath -> mv.targetPath on addSideIdx.
			srcLeaf := m.leaves[mv.origPath]
			if srcLeaf == nil {
				continue
			}
			movedSpec, hasMoved := srcLeaf.sideEntry(addSideIdx)
			if !hasMoved {
				continue
			}
			movedOrigPath := srcLeaf.sidePath(addSideIdx)
			srcLeaf.setSideEntry(addSideIdx, versionSpec{}, false, "")
			if !srcLeaf.hasBase && !srcLeaf.hasOurs && !srcLeaf.hasTheirs {
				delete(m.leaves, mv.origPath)
			}

			dstLeaf := m.getOrCreateLeaf(mv.targetPath)
			dstLeaf.setSideEntry(addSideIdx, movedSpec, true, movedOrigPath)
			if dstLeaf.renameSource == "" {
				dstLeaf.renameSource = mv.origPath
			}

			// Update any file rename pair on addSideIdx that landed at mv.origPath.
			wasFileRenameDst := false
			for i := range sideRenames[addSideIdx] {
				if sideRenames[addSideIdx][i].newPath == mv.origPath {
					sideRenames[addSideIdx][i].newPath = mv.targetPath
					wasFileRenameDst = true
				}
			}
			// Record relocated addition in renSideIdx's cache so sequential warm
			// steps know origPath moved to targetPath on renSideIdx.
			if !wasFileRenameDst {
				m.nextRenames[renSideIdx][mv.origPath] = mv.targetPath
			}

			// Mark destination path and ancestor directories as occupied on addSideIdx.
			occFiles[mv.targetPath] = struct{}{}
			cur, _ := splitDirAndBase(mv.targetPath)
			for cur != "" {
				m.sideDirs[addSideIdx][cur] = struct{}{}
				occDirs[cur] = struct{}{}
				cur, _ = splitDirAndBase(cur)
			}

			if m.dirPolicy == DirectoryRenamesConflict {
				dstLeaf.forceConflict = true
				m.emitNotice(NoticeConflictDirRenameSuggested, mv.targetPath, mv.origPath)
			} else {
				m.emitNotice(NoticePathUpdatedDirRename, mv.targetPath, mv.origPath)
			}
		}
	}
	return nil
}

func isTargetDirRenamed(targetDir string, otherRenames map[string]string) bool {
	if len(otherRenames) == 0 || targetDir == "" {
		return false
	}
	cur := targetDir
	for cur != "" {
		if _, renamed := otherRenames[cur]; renamed {
			return true
		}
		cur, _ = splitDirAndBase(cur)
	}
	return false
}

func (m *treeMergeRunner) expandCopiedDirAncestors(
	ctx context.Context,
	targetPath string,
	occupiedFiles, occupiedDirs *[2]map[string]struct{},
	baseFiles map[string]struct{},
) error {
	var ancestors []string
	cur, _ := splitDirAndBase(targetPath)
	for cur != "" {
		ancestors = append(ancestors, cur)
		cur, _ = splitDirAndBase(cur)
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		anc := ancestors[i]
		spec, isCopied := m.copiedDirs[anc]
		if !isCopied {
			continue
		}
		sub, err := m.loadSubtreeByID(ctx, spec)
		if err != nil {
			return err
		}
		entries, err := loadSortedLevelEntries(ctx, sub)
		if err != nil {
			return err
		}
		delete(m.copiedDirs, anc)
		for _, e := range entries {
			if !isValidTreeEntryName(e.Name()) {
				return &InvalidMergeTreeError{
					Path:   anc + "/" + e.Name(),
					Check:  "badTree",
					Field:  e.Name(),
					Detail: fmt.Sprintf("invalid tree entry name %q", e.Name()),
				}
			}
			childPath := anc + "/" + e.Name()
			es := entrySpec(e)
			if e.Mode() == object.ModeDir {
				m.baseDirs[childPath] = struct{}{}
				m.sideDirs[0][childPath] = struct{}{}
				m.sideDirs[1][childPath] = struct{}{}
				m.copiedDirs[childPath] = es
				for s := range 2 {
					if occupiedDirs[s] != nil {
						occupiedDirs[s][childPath] = struct{}{}
					}
				}
			} else {
				l := m.getOrCreateLeaf(childPath)
				l.base = es
				l.hasBase = true
				l.ours = es
				l.hasOurs = true
				l.theirs = es
				l.hasTheirs = true
				baseFiles[childPath] = struct{}{}
				for s := range 2 {
					if occupiedFiles[s] != nil {
						occupiedFiles[s][childPath] = struct{}{}
					}
				}
			}
		}
	}
	return nil
}

func findDeepestDirOutcome(
	path string,
	dirRenames map[string]string,
	splitDirs map[string]struct{},
) (oldDir, newDir, suffix string, isSplit, found bool) {
	dir, base := splitDirAndBase(path)
	suffix = base
	for dir != "" {
		if dst, exists := dirRenames[dir]; exists {
			return dir, dst, suffix, false, true
		}
		if _, split := splitDirs[dir]; split {
			return dir, "", suffix, true, true
		}
		parent, comp := splitDirAndBase(dir)
		suffix = comp + "/" + suffix
		dir = parent
	}
	return "", "", "", false, false
}

func isPathBlockedOnSide(targetPath string, occupiedFiles, occupiedDirs map[string]struct{}) bool {
	if _, ok := occupiedFiles[targetPath]; ok {
		return true
	}
	if _, ok := occupiedDirs[targetPath]; ok {
		return true
	}
	// Blocked if any ancestor of targetPath is a file on that side.
	cur, _ := splitDirAndBase(targetPath)
	for cur != "" {
		if _, isFile := occupiedFiles[cur]; isFile {
			return true
		}
		cur, _ = splitDirAndBase(cur)
	}
	return false
}

func (m *treeMergeRunner) applyResolvedFileRenames(ctx context.Context, sideRenames [2][]fileRenamePair) error {
	oursByOld := make(map[string]string, len(sideRenames[0]))
	theirsByOld := make(map[string]string, len(sideRenames[1]))
	oursByNew := make(map[string]string, len(sideRenames[0]))
	theirsByNew := make(map[string]string, len(sideRenames[1]))

	for _, p := range sideRenames[0] {
		if p.oldPath == p.newPath {
			continue
		}
		oursByOld[p.oldPath] = p.newPath
		oursByNew[p.newPath] = p.oldPath
	}
	for _, p := range sideRenames[1] {
		if p.oldPath == p.newPath {
			continue
		}
		theirsByOld[p.oldPath] = p.newPath
		theirsByNew[p.newPath] = p.oldPath
	}

	// Collect all renamed old paths in deterministic sorted order.
	oldSet := make(map[string]struct{}, len(oursByOld)+len(theirsByOld))
	for p := range oursByOld {
		oldSet[p] = struct{}{}
	}
	for p := range theirsByOld {
		oldSet[p] = struct{}{}
	}
	oldPaths := make([]string, 0, len(oldSet))
	for p := range oldSet {
		oldPaths = append(oldPaths, p)
	}
	slices.Sort(oldPaths)

	handledOld := make(map[string]bool, len(oldPaths))

	// Pass 1: Process two-sided renames (1-to-1 same-target and 1-to-2 divergent)
	// first so single-side/2-to-1 pairing never hijacks a 1-to-2 rename source.
	for _, oldPath := range oldPaths {
		if err := ctx.Err(); err != nil {
			return err
		}
		oursDst, hasOursRen := oursByOld[oldPath]
		theirsDst, hasTheirsRen := theirsByOld[oldPath]
		if !hasOursRen || !hasTheirsRen {
			continue
		}
		srcLeaf := m.leaves[oldPath]
		if srcLeaf == nil || !srcLeaf.hasBase {
			continue
		}

		// Case 1: Both sides renamed oldPath -> same destination.
		if oursDst == theirsDst {
			handledOld[oldPath] = true
			dstLeaf := m.getOrCreateLeaf(oursDst)
			dstLeaf.base = srcLeaf.base
			dstLeaf.hasBase = true
			dstLeaf.basePath = oldPath
			if dstLeaf.renameSource == "" {
				dstLeaf.renameSource = oldPath
			}
			delete(m.leaves, oldPath)
			m.cacheValid = false
			continue
		}

		// Case 2: 1-to-2 divergent rename (oldPath -> oursDst on ours, theirsDst on theirs).
		handledOld[oldPath] = true
		dstOurs := m.getOrCreateLeaf(oursDst)
		dstTheirs := m.getOrCreateLeaf(theirsDst)
		oSpec := srcLeaf.base
		aSpec := dstOurs.ours
		bSpec := dstTheirs.theirs

		m.emitNotice(NoticeConflictRenameRename, oldPath, oursDst, theirsDst)

		var preMerged versionSpec
		usePremerged := false
		if sameEntryKind(aSpec.mode, bSpec.mode) {
			extraMarker := 1 + 2*m.opts.Depth
			var preClean, preBin bool
			var err error
			preMerged, preClean, preBin, _, _, _, err = m.handleContentMerge(
				ctx,
				oldPath,
				oSpec,
				aSpec,
				bSpec,
				[3]string{oldPath, oursDst, theirsDst},
				extraMarker,
				true,
			)
			if err != nil {
				return err
			}
			usePremerged = !preMerged.id.IsAbsent() && (preClean || (!preBin && isRegularFileMode(aSpec.mode) && isRegularFileMode(bSpec.mode)))
		}

		// Retain base-only conflict anchor at oldPath referencing both destinations.
		srcLeaf.hasOurs = false
		srcLeaf.ours = versionSpec{}
		srcLeaf.hasTheirs = false
		srcLeaf.theirs = versionSpec{}
		srcLeaf.divergentTargets = []string{oursDst, theirsDst}
		srcLeaf.forceConflict = true

		if usePremerged {
			dstOurs.ours = preMerged
			dstTheirs.theirs = preMerged
		}
		dstOurs.renameSource = oldPath
		dstOurs.oursPath = oursDst
		dstOurs.forceConflict = true

		dstTheirs.renameSource = oldPath
		dstTheirs.theirsPath = theirsDst
		dstTheirs.forceConflict = true
		m.cacheValid = false
	}

	// Pass 2: Process remaining single-side renames and 2-to-1 colliding renames.
	for _, oldPath := range oldPaths {
		if handledOld[oldPath] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		oursDst, hasOursRen := oursByOld[oldPath]
		theirsDst, hasTheirsRen := theirsByOld[oldPath]

		srcLeaf := m.leaves[oldPath]
		if srcLeaf == nil || !srcLeaf.hasBase {
			continue
		}

		// Single-side rename: determine which side renamed oldPath -> dst.
		renSide := 0
		dst := oursDst
		if !hasOursRen {
			if !hasTheirsRen {
				continue
			}
			renSide = 1
			dst = theirsDst
		}

		// Case 3: 2-to-1 colliding rename (ours renamed old1 -> dst AND theirs renamed old2 -> dst).
		var otherOld string
		var isTwoToOne bool
		if renSide == 0 {
			otherOld, isTwoToOne = theirsByNew[dst]
		} else {
			otherOld, isTwoToOne = oursByNew[dst]
		}
		if isTwoToOne && otherOld != oldPath && !handledOld[otherOld] {
			handledOld[oldPath] = true
			handledOld[otherOld] = true

			old1, old2 := oldPath, otherOld
			if renSide == 1 {
				old1, old2 = otherOld, oldPath
			}
			if err := m.applyTwoToOneRename(ctx, old1, old2, dst); err != nil {
				return err
			}
			continue
		}

		handledOld[oldPath] = true
		if err := m.applySingleSideRename(ctx, renSide, oldPath, dst); err != nil {
			return err
		}
	}
	return nil
}

func (m *treeMergeRunner) applyTwoToOneRename(ctx context.Context, oldOurs, oldTheirs, dst string) error {
	dstLeaf := m.getOrCreateLeaf(dst)
	leaf1 := m.leaves[oldOurs]
	leaf2 := m.leaves[oldTheirs]

	var preOurs versionSpec
	preOursOK := false
	if leaf1 != nil && leaf1.hasBase {
		if leaf1.hasTheirs {
			if !sameEntryKind(dstLeaf.ours.mode, leaf1.theirs.mode) {
				// Other side replaced oldOurs with a distinct entry kind; keep
				// that type-changed entry at oldOurs rather than content-merging
				// mismatched entry kinds.
				leaf1.hasBase = false
				leaf1.base = versionSpec{}
			} else {
				merged1, clean1, _, _, _, _, err := m.handleContentMerge(
					ctx,
					dst,
					leaf1.base,
					dstLeaf.ours,
					leaf1.theirs,
					[3]string{oldOurs, dst, oldOurs},
					1+2*m.opts.Depth,
					true,
				)
				if err != nil {
					return err
				}
				if !clean1 {
					m.emitNotice(NoticeConflictRenameCollides, dst, oldOurs)
					dstLeaf.forceConflict = true
				}
				if !merged1.id.IsAbsent() {
					preOurs = merged1
					preOursOK = true
				}
				delete(m.leaves, oldOurs)
			}
		} else {
			m.emitNotice(NoticeConflictRenameDelete, dst, oldOurs)
			dstLeaf.forceConflict = true
			delete(m.leaves, oldOurs)
		}
	}

	var preTheirs versionSpec
	preTheirsOK := false
	if leaf2 != nil && leaf2.hasBase {
		if leaf2.hasOurs {
			if !sameEntryKind(leaf2.ours.mode, dstLeaf.theirs.mode) {
				leaf2.hasBase = false
				leaf2.base = versionSpec{}
			} else {
				merged2, clean2, _, _, _, _, err := m.handleContentMerge(
					ctx,
					dst,
					leaf2.base,
					leaf2.ours,
					dstLeaf.theirs,
					[3]string{oldTheirs, oldTheirs, dst},
					1+2*m.opts.Depth,
					true,
				)
				if err != nil {
					return err
				}
				if !clean2 {
					m.emitNotice(NoticeConflictRenameCollides, dst, oldTheirs)
					dstLeaf.forceConflict = true
				}
				if !merged2.id.IsAbsent() {
					preTheirs = merged2
					preTheirsOK = true
				}
				delete(m.leaves, oldTheirs)
			}
		} else {
			m.emitNotice(NoticeConflictRenameDelete, dst, oldTheirs)
			dstLeaf.forceConflict = true
			delete(m.leaves, oldTheirs)
		}
	}

	dstLeaf.hasBase = false
	dstLeaf.base = versionSpec{}
	if preOursOK {
		dstLeaf.ours = preOurs
	}
	if preTheirsOK {
		dstLeaf.theirs = preTheirs
	}
	dstLeaf.renameSource = oldOurs
	dstLeaf.oursPath = dst
	dstLeaf.theirsPath = dst
	m.cacheValid = false
	return nil
}

func (m *treeMergeRunner) applySingleSideRename(ctx context.Context, renSide int, oldPath, dst string) error {
	otherSide := 1 - renSide
	srcLeaf := m.leaves[oldPath]
	dstLeaf := m.getOrCreateLeaf(dst)

	baseSpec := srcLeaf.base
	renSpec, _ := dstLeaf.sideEntry(renSide)
	otherAtSrc, hasOtherAtSrc := srcLeaf.sideEntry(otherSide)
	otherAtDst, hasOtherAtDst := dstLeaf.sideEntry(otherSide)

	// Subcase A: Rename/delete (other side deleted oldPath).
	if !hasOtherAtSrc {
		delete(m.leaves, oldPath)
		m.emitNotice(NoticeConflictRenameDelete, dst, oldPath)
		dstLeaf.renameSource = oldPath
		dstLeaf.forceConflict = true
		dstLeaf.isRenameDelete = true
		if !hasOtherAtDst {
			// Pure rename/delete at dst.
			dstLeaf.base = baseSpec
			dstLeaf.hasBase = true
			dstLeaf.basePath = oldPath
			dstLeaf.setSideEntry(renSide, renSpec, true, dst)
			dstLeaf.setSideEntry(otherSide, versionSpec{}, false, oldPath)
		} else {
			// Rename/delete + add/add collision at dst.
			dstLeaf.hasBase = false
			dstLeaf.base = versionSpec{}
			dstLeaf.setSideEntry(renSide, renSpec, true, dst)
			dstLeaf.setSideEntry(otherSide, otherAtDst, true, dst)
		}
		return nil
	}

	// Subcase B: Rename-vs-type-change — if other side replaced oldPath with a
	// distinct entry kind, leave that type-changed entry cleanly at oldPath and
	// process dst against base (ordinary 3-way merge when dst is occupied on
	// otherSide, or modify/delete conflict when dst is absent on otherSide).
	if !sameEntryKind(otherAtSrc.mode, renSpec.mode) {
		srcLeaf.hasBase = false
		srcLeaf.base = versionSpec{}
		dstLeaf.base = baseSpec
		dstLeaf.hasBase = true
		dstLeaf.basePath = oldPath
		dstLeaf.renameSource = oldPath
		if !hasOtherAtDst {
			dstLeaf.forceConflict = true
		}
		return nil
	}

	// Subcase C: Rename/add collision (other side both kept/edited oldPath AND
	// independently added dst).
	if hasOtherAtDst {
		delete(m.leaves, oldPath)
		var oSpec, aSpec, bSpec versionSpec
		var labels [3]string
		oSpec = baseSpec
		if renSide == 0 {
			aSpec = renSpec
			bSpec = otherAtSrc
			labels = [3]string{oldPath, dst, oldPath}
		} else {
			aSpec = otherAtSrc
			bSpec = renSpec
			labels = [3]string{oldPath, oldPath, dst}
		}
		preMerged, preClean, _, _, _, _, err := m.handleContentMerge(
			ctx,
			dst,
			oSpec,
			aSpec,
			bSpec,
			labels,
			1+2*m.opts.Depth,
			true,
		)
		if err != nil {
			return err
		}
		if !preClean {
			m.emitNotice(NoticeConflictRenameCollides, dst, oldPath)
			dstLeaf.forceConflict = true
		}
		if !preMerged.id.IsAbsent() {
			dstLeaf.setSideEntry(renSide, preMerged, true, dst)
		}
		dstLeaf.hasBase = false
		dstLeaf.base = versionSpec{}
		dstLeaf.setSideEntry(otherSide, otherAtDst, true, dst)
		dstLeaf.renameSource = oldPath
		return nil
	}

	// Subcase D: Normal single-side rename (other side kept or edited oldPath;
	// dst is unoccupied on other side).
	delete(m.leaves, oldPath)
	dstLeaf.base = baseSpec
	dstLeaf.hasBase = true
	dstLeaf.basePath = oldPath
	dstLeaf.setSideEntry(renSide, renSpec, true, dst)
	dstLeaf.setSideEntry(otherSide, otherAtSrc, true, oldPath)
	if dstLeaf.renameSource == "" {
		dstLeaf.renameSource = oldPath
	}
	return nil
}

// -----------------------------------------------------------------------------
// Phase 3: Promisor prefetch, leaf resolution, content merge, D/F & conflicts
// -----------------------------------------------------------------------------

func (m *treeMergeRunner) prefetchContentBlobs(ctx context.Context, sortedPaths []string) error {
	seen := make(map[object.ID]struct{})
	var batch []object.ID
	add := func(id object.ID) {
		if id.IsAbsent() {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		batch = append(batch, id)
	}
	for _, p := range sortedPaths {
		l := m.leaves[p]
		if !l.hasOurs || !l.hasTheirs {
			continue
		}
		if !isRegularFileMode(l.ours.mode) || !isRegularFileMode(l.theirs.mode) {
			continue
		}
		if l.ours.id == l.theirs.id {
			continue
		}
		if l.hasBase && sameEntryKind(l.base.mode, l.ours.mode) && (l.ours.id == l.base.id || l.theirs.id == l.base.id) {
			continue
		}
		if l.hasBase && isRegularFileMode(l.base.mode) {
			add(l.base.id)
		}
		add(l.ours.id)
		add(l.theirs.id)
	}
	if len(batch) == 0 {
		return nil
	}
	return promisor.Prefetch(ctx, m.overlay, batch...)
}

func (m *treeMergeRunner) resolveAndCompose(ctx context.Context) (object.Tree, []Conflict, error) {
	sortedPaths := make([]string, 0, len(m.leaves))
	for p := range m.leaves {
		sortedPaths = append(sortedPaths, p)
	}
	slices.Sort(sortedPaths)

	if err := m.prefetchContentBlobs(ctx, sortedPaths); err != nil {
		return nil, nil, err
	}

	// Resolve every leaf independently first.
	for _, p := range sortedPaths {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if err := m.resolveSingleLeaf(ctx, m.leaves[p]); err != nil {
			return nil, nil, err
		}
	}

	// Build the set of active directories containing at least one surviving
	// (clean or conflicted) descendant or copied subtree.
	activeDirs := make(map[string]struct{})
	markAncestors := func(p string) {
		cur, _ := splitDirAndBase(p)
		for cur != "" {
			if _, ok := activeDirs[cur]; ok {
				return
			}
			activeDirs[cur] = struct{}{}
			cur, _ = splitDirAndBase(cur)
		}
	}
	for dirPath := range m.copiedDirs {
		activeDirs[dirPath] = struct{}{}
		markAncestors(dirPath)
	}
	for p, n := range m.composed {
		if n == nil || n.omitted {
			continue
		}
		markAncestors(p)
	}
	for _, p := range sortedPaths {
		l := m.leaves[p]
		// A cleanly deleted leaf does not keep ancestor directories alive.
		if l.omitted && l.clean {
			continue
		}
		// Base-only divergent rename anchors are omitted from the tree and do
		// not occupy a directory.
		if len(l.divergentTargets) > 0 && !l.hasOurs && !l.hasTheirs {
			continue
		}
		markAncestors(p)
	}

	// Build set of occupied paths for unique conflict relocation names.
	occupied := make(map[string]struct{}, len(sortedPaths)+len(activeDirs)+len(m.composed))
	for d := range activeDirs {
		occupied[d] = struct{}{}
	}
	for p, n := range m.composed {
		if n != nil && !n.omitted {
			occupied[p] = struct{}{}
		}
	}
	for _, p := range sortedPaths {
		l := m.leaves[p]
		if !l.omitted || !l.clean {
			occupied[p] = struct{}{}
		}
	}

	// Detect file/directory collisions and finalize relocation paths (including
	// distinct-mode entries) in a single pass.
	for _, p := range sortedPaths {
		l := m.leaves[p]
		if l.omitted && l.clean {
			continue
		}
		if len(l.divergentTargets) > 0 && !l.hasOurs && !l.hasTheirs {
			continue
		}
		if _, isDir := activeDirs[p]; isDir {
			l.cleanBeforeDF = l.clean
			l.dfActive = true
			l.clean = false
			_, oursHasDir := m.sideDirs[0][p]
			_, theirsHasDir := m.sideDirs[1][p]
			switch {
			case oursHasDir && !theirsHasDir:
				l.dfFileSide = 1
			case theirsHasDir && !oursHasDir:
				l.dfFileSide = 0
			case !l.hasOurs && l.hasTheirs:
				l.dfFileSide = 1
			default:
				l.dfFileSide = 0
			}
		}
		if l.distinctResolved {
			if m.opts.Inner {
				if l.dfActive && !l.omitted {
					l.relocatedPath = allocateUniquePath(p, m.baseLabel, occupied)
				}
				continue
			}
			if !m.materialize {
				if l.dfActive {
					m.emitNotice(NoticeConflictFileDirectory, p)
				}
				m.emitNotice(NoticeConflictDistinctModes, p)
				continue
			}
			if l.dfActive {
				l.distinctOursPath = allocateUniquePath(p, m.oursLabel, occupied)
				l.distinctThrsPath = allocateUniquePath(p, m.theirsLabel, occupied)
				dfPath := l.distinctOursPath
				if l.dfFileSide == 1 {
					dfPath = l.distinctThrsPath
				}
				m.emitNotice(NoticeConflictFileDirectory, dfPath, p)
				m.emitNotice(NoticeConflictDistinctModes, p, l.distinctOursPath, l.distinctThrsPath)
				continue
			}
			switch {
			case isRegularFileMode(l.ours.mode):
				l.distinctOursPath = allocateUniquePath(p, m.oursLabel, occupied)
				l.distinctThrsPath = p
				m.emitNotice(NoticeConflictDistinctModes, p, l.distinctOursPath)
			case isRegularFileMode(l.theirs.mode):
				l.distinctOursPath = p
				l.distinctThrsPath = allocateUniquePath(p, m.theirsLabel, occupied)
				m.emitNotice(NoticeConflictDistinctModes, p, l.distinctThrsPath)
			default:
				l.distinctOursPath = allocateUniquePath(p, m.oursLabel, occupied)
				l.distinctThrsPath = allocateUniquePath(p, m.theirsLabel, occupied)
				m.emitNotice(NoticeConflictDistinctModes, p, l.distinctOursPath, l.distinctThrsPath)
			}
			continue
		}
		if !l.dfActive {
			continue
		}
		if m.materialize {
			lbl := m.oursLabel
			if l.dfFileSide == 1 {
				lbl = m.theirsLabel
			}
			reloc := allocateUniquePath(p, lbl, occupied)
			l.relocatedPath = reloc
			m.emitNotice(NoticeConflictFileDirectory, reloc, p)
		} else {
			l.omitted = true
			m.emitNotice(NoticeConflictFileDirectory, p)
		}
	}

	// Populate treeComposer.composed nodes and build rawConflictRecords.
	var rawConflicts []rawConflictRecord
	for dirPath, spec := range m.copiedDirs {
		parent, _ := splitDirAndBase(dirPath)
		n := m.allocNode()
		n.path = dirPath
		n.dirName = parent
		n.clean = true
		n.reusedDir = true
		n.result = spec
		m.composed[dirPath] = n
	}

	divergentByPath := make(map[string][]string)
	for _, p := range sortedPaths {
		l := m.leaves[p]
		if len(l.divergentTargets) > 0 {
			divergentByPath[p] = l.divergentTargets
		}

		if l.distinctResolved {
			if m.opts.Inner {
				dest := p
				if l.relocatedPath != "" {
					dest = l.relocatedPath
				}
				var tent []PathAssignment
				if !l.omitted && !l.result.id.IsAbsent() {
					m.putComposedLeaf(dest, l.result, false)
					tent = append(tent, PathAssignment{
						Path:    dest,
						Present: true,
						Mode:    l.result.mode,
						ID:      l.result.id,
					})
				}
				if m.opts.Resolver == nil {
					continue
				}
				kind := ConflictMetadata
				var dirCtx []string
				if l.dfActive {
					kind = ConflictDirectoryFile
					dirCtx = []string{p}
				}
				var reloc []string
				if dest != p {
					reloc = []string{dest}
				}
				var basePtr *StageEntry
				if l.hasBase {
					basePtr = makeStagePtr(p, l.basePath, l.base, false)
				}
				rawConflicts = append(rawConflicts, rawConflictRecord{
					conflict: Conflict{
						Kind:             kind,
						Path:             p,
						RelocatedPaths:   reloc,
						RenameSourcePath: l.renameSource,
						Base:             basePtr,
						Ours:             makeStagePtr(p, l.oursPath, l.ours, false),
						Theirs:           makeStagePtr(p, l.theirsPath, l.theirs, false),
					},
					tentativeEntries: tent,
					dirContext:       dirCtx,
				})
				continue
			}
			if m.materialize {
				m.putComposedLeaf(l.distinctOursPath, l.ours, false)
				m.putComposedLeaf(l.distinctThrsPath, l.theirs, false)
			}
			oStagePath, tStagePath := p, p
			var reloc []string
			var tent []PathAssignment
			if m.materialize {
				oStagePath = l.distinctOursPath
				tStagePath = l.distinctThrsPath
				if oStagePath != p {
					reloc = append(reloc, oStagePath)
				}
				if tStagePath != p {
					reloc = append(reloc, tStagePath)
				}
				tent = append(tent,
					PathAssignment{Path: oStagePath, Present: true, Mode: l.ours.mode, ID: l.ours.id},
					PathAssignment{Path: tStagePath, Present: true, Mode: l.theirs.mode, ID: l.theirs.id},
				)
			}
			var basePtr *StageEntry
			if l.hasBase {
				switch {
				case sameEntryKind(l.base.mode, l.ours.mode):
					basePtr = makeStagePtr(oStagePath, l.basePath, l.base, false)
				case sameEntryKind(l.base.mode, l.theirs.mode):
					basePtr = makeStagePtr(tStagePath, l.basePath, l.base, false)
				default:
					basePtr = makeStagePtr(p, l.basePath, l.base, true)
				}
			}
			kind := ConflictMetadata
			var dirCtx []string
			if l.dfActive {
				kind = ConflictDirectoryFile
				dirCtx = []string{p}
			}
			rawConflicts = append(rawConflicts, rawConflictRecord{
				conflict: Conflict{
					Kind:             kind,
					Path:             p,
					RelocatedPaths:   reloc,
					RenameSourcePath: l.renameSource,
					Base:             basePtr,
					Ours:             makeStagePtr(oStagePath, l.oursPath, l.ours, false),
					Theirs:           makeStagePtr(tStagePath, l.theirsPath, l.theirs, false),
				},
				tentativeEntries: tent,
				dirContext:       dirCtx,
			})
			continue
		}

		effectivePath := p
		if l.relocatedPath != "" {
			effectivePath = l.relocatedPath
		}
		if !l.omitted && (l.clean || m.materialize) && !l.result.id.IsAbsent() {
			m.putComposedLeaf(effectivePath, l.result, l.clean)
		}
		if l.clean && !l.dfActive && l.pendingSettlement != nil {
			m.settlements = append(m.settlements, *l.pendingSettlement)
		}

		if l.clean || (m.opts.Inner && m.opts.Resolver == nil) {
			continue
		}

		rawConflicts = append(rawConflicts, m.buildConflictRecord(l, effectivePath))
	}

	rawConflicts = coalesce1to2RenameConflicts(rawConflicts, divergentByPath)
	unresolved, err := m.runPathResolver(ctx, rawConflicts)
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(unresolved, func(a, b Conflict) int {
		return cmp.Compare(a.Path, b.Path)
	})

	rootTree, err := m.buildResultTree(ctx)
	if err != nil {
		return nil, nil, err
	}
	return rootTree, unresolved, nil
}

func (m *treeMergeRunner) putComposedLeaf(path string, spec versionSpec, clean bool) {
	parent, _ := splitDirAndBase(path)
	n := m.allocNode()
	n.path = path
	n.dirName = parent
	n.clean = clean
	n.omitted = false
	n.result = spec
	m.composed[path] = n
}

func allocateUniquePath(basePath, label string, occupied map[string]struct{}) string {
	sanitized := strings.ReplaceAll(label, "/", "_")
	candidate := basePath + "~" + sanitized
	if _, exists := occupied[candidate]; !exists {
		occupied[candidate] = struct{}{}
		return candidate
	}
	for n := 0; ; n++ {
		alt := candidate + "_" + strconv.Itoa(n)
		if _, exists := occupied[alt]; !exists {
			occupied[alt] = struct{}{}
			return alt
		}
	}
}

func (m *treeMergeRunner) resolveSingleLeaf(ctx context.Context, l *leafMergeState) error {
	// Case 1: Only base present (deleted on both sides, or 1-to-2 rename anchor).
	if !l.hasOurs && !l.hasTheirs {
		l.omitted = true
		l.clean = !l.forceConflict && len(l.divergentTargets) == 0
		return nil
	}

	// Case 2: Added on one side only (absent in base).
	if !l.hasBase && l.hasOurs != l.hasTheirs {
		if l.hasOurs {
			l.result = l.ours
		} else {
			l.result = l.theirs
		}
		l.omitted = false
		l.clean = !l.forceConflict
		return nil
	}

	// Case 3: Present in base and exactly one side (deletion or modify/delete).
	if l.hasBase && l.hasOurs != l.hasTheirs {
		kept := l.ours
		if !l.hasOurs {
			kept = l.theirs
		}
		contentUnchanged := kept.id == l.base.id
		if !contentUnchanged && m.opts.Renormalize && isRegularFileMode(l.base.mode) && isRegularFileMode(kept.mode) {
			baseBytes, err := m.readBlobBytes(ctx, l.base.id, l.path)
			if err != nil {
				return err
			}
			keptBytes, err := m.readBlobBytes(ctx, kept.id, l.path)
			if err != nil {
				return err
			}
			rnBase, err := m.opts.Renormalizer.Renormalize(ctx, l.path, baseBytes)
			if err != nil {
				return err
			}
			rnKept, err := m.opts.Renormalizer.Renormalize(ctx, l.path, keptBytes)
			if err != nil {
				return err
			}
			if bytes.Equal(rnBase, rnKept) {
				contentUnchanged = true
			}
		}
		unchanged := contentUnchanged && kept.mode == l.base.mode

		if unchanged && !l.isRenameDelete && !l.forceConflict {
			l.clean = true
			l.omitted = true
			return nil
		}

		// Modify/delete or rename/delete conflict.
		if !l.isRenameDelete || !contentUnchanged {
			m.emitNotice(NoticeConflictModifyDelete, l.path)
		}
		l.clean = false
		if m.opts.Inner {
			l.result = l.base
			l.omitted = false
		} else {
			l.result = kept
			l.omitted = !m.materialize
		}
		return nil
	}

	// Case 4: Both ours and theirs present (with or without base).
	if l.ours.equalValue(l.theirs) {
		l.result = l.ours
		l.omitted = false
		l.clean = !l.forceConflict
		return nil
	}
	if l.hasBase && l.ours.equalValue(l.base) {
		l.result = l.theirs
		l.omitted = false
		l.clean = !l.forceConflict
		return nil
	}
	if l.hasBase && l.theirs.equalValue(l.base) {
		l.result = l.ours
		l.omitted = false
		l.clean = !l.forceConflict
		return nil
	}

	// Distinct entry kinds (regular vs symlink vs gitlink).
	if !sameEntryKind(l.ours.mode, l.theirs.mode) {
		l.distinctResolved = true
		l.clean = false
		if m.opts.Inner {
			if l.hasBase {
				l.result = l.base
				l.omitted = false
			} else {
				l.omitted = true
			}
		} else {
			l.omitted = !m.materialize
		}
		return nil
	}

	// Same entry kind: run content/symlink/submodule merge.
	var baseSpec versionSpec
	if l.hasBase {
		baseSpec = l.base
	}
	merged, clean, _, modeOnly, subCommits, symSettlement, err := m.handleContentMerge(
		ctx,
		l.path,
		baseSpec,
		l.ours,
		l.theirs,
		l.labelsFor(l.path),
		2*m.opts.Depth,
		false,
	)
	if err != nil {
		return err
	}
	l.result = merged
	l.modeOnlyUnres = modeOnly
	l.subMergeCommits = subCommits
	l.pendingSettlement = symSettlement
	l.clean = clean && !l.forceConflict
	l.omitted = !l.clean && !m.materialize
	if !clean {
		m.emitNotice(NoticeConflictContents, l.path)
	}
	return nil
}

func (m *treeMergeRunner) buildConflictRecord(l *leafMergeState, effectivePath string) rawConflictRecord {
	kind := classifyConflictKind(l)
	var relocated []string
	if effectivePath != l.path {
		relocated = []string{effectivePath}
	}
	stagePath := l.path
	if m.materialize {
		stagePath = effectivePath
	}

	var basePtr, oursPtr, theirsPtr *StageEntry
	if l.dfActive && l.cleanBeforeDF && !l.result.id.IsAbsent() {
		if l.dfFileSide == 1 {
			theirsPtr = makeStagePtr(stagePath, l.theirsPath, l.result, false)
		} else {
			oursPtr = makeStagePtr(stagePath, l.oursPath, l.result, false)
		}
	} else {
		if l.hasBase {
			basePtr = makeStagePtr(stagePath, l.basePath, l.base, false)
		}
		if l.hasOurs {
			oursPtr = makeStagePtr(stagePath, l.oursPath, l.ours, false)
		}
		if l.hasTheirs {
			theirsPtr = makeStagePtr(stagePath, l.theirsPath, l.theirs, false)
		}
	}

	var tent []PathAssignment
	if m.materialize && !l.omitted && !l.result.id.IsAbsent() {
		tent = append(tent, PathAssignment{
			Path:    effectivePath,
			Present: true,
			Mode:    l.result.mode,
			ID:      l.result.id,
		})
	}
	var dirCtx []string
	if l.dfActive {
		dirCtx = []string{l.path}
	}

	return rawConflictRecord{
		conflict: Conflict{
			Kind:                  kind,
			Path:                  l.path,
			RelocatedPaths:        relocated,
			RenameSourcePath:      l.renameSource,
			Base:                  basePtr,
			Ours:                  oursPtr,
			Theirs:                theirsPtr,
			SubmoduleMergeCommits: slices.Clone(l.subMergeCommits),
		},
		tentativeEntries: tent,
		dirContext:       dirCtx,
	}
}

func makeStagePtr(stagePath, srcPath string, spec versionSpec, omitHigher bool) *StageEntry {
	if spec.id.IsAbsent() {
		return nil
	}
	if srcPath == "" {
		srcPath = stagePath
	}
	return &StageEntry{
		Path:            stagePath,
		SourcePath:      srcPath,
		Mode:            spec.mode,
		ID:              spec.id,
		omitHigherStage: omitHigher,
	}
}

func classifyConflictKind(l *leafMergeState) ConflictKind {
	if l.dfActive {
		return ConflictDirectoryFile
	}
	switch {
	case l.hasBase && l.hasOurs && l.hasTheirs:
		if !sameEntryKind(l.ours.mode, l.theirs.mode) ||
			!sameEntryKind(l.base.mode, l.ours.mode) ||
			l.ours.mode == object.ModeSymlink ||
			l.modeOnlyUnres {
			return ConflictMetadata
		}
		return ConflictBothModified
	case !l.hasBase && l.hasOurs && l.hasTheirs:
		if !sameEntryKind(l.ours.mode, l.theirs.mode) || l.modeOnlyUnres {
			return ConflictMetadata
		}
		return ConflictAddAdd
	case l.hasBase && (l.hasOurs != l.hasTheirs):
		return ConflictModifyDelete
	default:
		return ConflictMetadata
	}
}

// -----------------------------------------------------------------------------
// Content, binary, symlink, and submodule merge helpers
// -----------------------------------------------------------------------------

type resolvedBlobSide struct {
	obj       object.Object
	size      uint64
	fullBytes []byte
	hasFull   bool
	hasNUL    bool
	sniffed   bool
}

func (c *treeComposer) resolveBlobSide(ctx context.Context, id object.ID, path string) (resolvedBlobSide, error) {
	if id.IsAbsent() {
		return resolvedBlobSide{fullBytes: nil, hasFull: true, sniffed: true}, nil
	}
	obj, err := c.overlay.Object(ctx, id)
	if err != nil {
		c.emitNotice(NoticeErrorObjectReadFailed, path)
		return resolvedBlobSide{}, object.AttachSourceErrorID(id, err)
	}
	if obj.Kind() != object.KindBlob {
		c.emitNotice(NoticeErrorObjectNotABlob, path)
		return resolvedBlobSide{}, &object.UnexpectedObjectTypeError{
			ID:       id,
			Expected: object.KindBlob,
			Actual:   obj.Kind(),
		}
	}
	sz, err := obj.Size(ctx)
	if err != nil {
		c.emitNotice(NoticeErrorObjectReadFailed, path)
		return resolvedBlobSide{}, object.AttachSourceErrorID(id, err)
	}
	if sz == 0 {
		return resolvedBlobSide{obj: obj, size: 0, fullBytes: []byte{}, hasFull: true, sniffed: true}, nil
	}
	return resolvedBlobSide{obj: obj, size: sz}, nil
}

func (c *treeComposer) sniffBlobPrefixNUL(ctx context.Context, side *resolvedBlobSide, id object.ID, path string) (bool, error) {
	if side.sniffed {
		return side.hasNUL, nil
	}
	if side.size <= uint64(mergetext.BinarySniffWindow) {
		data, err := object.ReadAll(ctx, side.obj)
		if err != nil {
			c.emitNotice(NoticeErrorObjectReadFailed, path)
			return false, object.AttachSourceErrorID(id, err)
		}
		side.fullBytes = data
		side.hasFull = true
		side.hasNUL = bytes.IndexByte(data, 0) >= 0
		side.sniffed = true
		return side.hasNUL, nil
	}
	rc, err := side.obj.Open(ctx)
	if err != nil {
		c.emitNotice(NoticeErrorObjectReadFailed, path)
		return false, object.AttachSourceErrorID(id, err)
	}
	var buf [mergetext.BinarySniffWindow]byte
	n, rErr := io.ReadFull(rc, buf[:])
	cErr := rc.Close()
	if rErr != nil {
		c.emitNotice(NoticeErrorObjectReadFailed, path)
		if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
			return false, &object.CorruptError{
				ID:     id,
				Detail: fmt.Sprintf("blob stream ended after %d bytes, declared size %d", n, side.size),
			}
		}
		return false, object.AttachSourceErrorID(id, errors.Join(rErr, cErr))
	}
	if cErr != nil {
		c.emitNotice(NoticeErrorObjectReadFailed, path)
		return false, object.AttachSourceErrorID(id, cErr)
	}
	side.hasNUL = bytes.IndexByte(buf[:n], 0) >= 0
	side.sniffed = true
	return side.hasNUL, nil
}

func (c *treeComposer) loadFullBlobSide(ctx context.Context, side *resolvedBlobSide, id object.ID, path string) ([]byte, error) {
	if side.hasFull {
		return side.fullBytes, nil
	}
	data, err := object.ReadAll(ctx, side.obj)
	if err != nil {
		c.emitNotice(NoticeErrorObjectReadFailed, path)
		return nil, object.AttachSourceErrorID(id, err)
	}
	side.fullBytes = data
	side.hasFull = true
	return data, nil
}

func (c *treeComposer) readBlobBytes(ctx context.Context, id object.ID, path string) ([]byte, error) {
	if id.IsAbsent() {
		return nil, nil
	}
	side, err := c.resolveBlobSide(ctx, id, path)
	if err != nil {
		return nil, err
	}
	return c.loadFullBlobSide(ctx, &side, id, path)
}

func isRegularFileMode(m object.Mode) bool {
	return m == object.ModeRegular || m == object.ModeExecutable
}

func sameEntryKind(m1, m2 object.Mode) bool {
	if isRegularFileMode(m1) && isRegularFileMode(m2) {
		return true
	}
	return m1 == m2 && m1 != 0
}

func (m *treeMergeRunner) handleContentMerge(
	ctx context.Context,
	path string,
	o, a, b versionSpec,
	pathnames [3]string,
	extraMarkerSize int,
	forceRecordBlob bool,
) (merged versionSpec, clean bool, binaryConflict bool, modeOnlyUnres bool, subMerges []object.ID, symSettlement *PathSettlement, err error) {
	if err := ctx.Err(); err != nil {
		return versionSpec{}, false, false, false, nil, nil, err
	}
	clean = true
	if a.mode == b.mode || a.mode == o.mode {
		merged.mode = b.mode
	} else {
		merged.mode = a.mode
		clean = b.mode == o.mode
	}

	sameBaseKind := !o.id.IsAbsent() && sameEntryKind(o.mode, a.mode)
	if a.id == b.id || (sameBaseKind && a.id == o.id) {
		merged.copyTargetFrom(b)
		modeOnlyUnres = !clean
		return merged, clean, false, modeOnlyUnres, nil, nil, nil
	}
	if sameBaseKind && b.id == o.id {
		merged.copyTargetFrom(a)
		modeOnlyUnres = !clean
		return merged, clean, false, modeOnlyUnres, nil, nil, nil
	}

	switch {
	case isRegularFileMode(a.mode):
		twoWay := !sameEntryKind(o.mode, a.mode)
		basePresent := !twoWay && !o.id.IsAbsent()
		var baseID object.ID
		var oSide resolvedBlobSide
		if basePresent {
			baseID = o.id
			oSide, err = m.resolveBlobSide(ctx, o.id, path)
			if err != nil {
				return versionSpec{}, false, false, false, nil, nil, err
			}
		} else {
			oSide = resolvedBlobSide{fullBytes: nil, hasFull: true, sniffed: true}
		}
		aSide, err := m.resolveBlobSide(ctx, a.id, path)
		if err != nil {
			return versionSpec{}, false, false, false, nil, nil, err
		}
		bSide, err := m.resolveBlobSide(ctx, b.id, path)
		if err != nil {
			return versionSpec{}, false, false, false, nil, nil, err
		}

		bLbl, oLbl, tLbl := m.baseLabel, m.oursLabel, m.theirsLabel
		if pathnames[0] != pathnames[1] || pathnames[1] != pathnames[2] {
			bLbl = m.baseLabel + ":" + pathnames[0]
			oLbl = m.oursLabel + ":" + pathnames[1]
			tLbl = m.theirsLabel + ":" + pathnames[2]
		}

		// Fast path for built-in binary fallback without full-blob buffering when no
		// renormalizer or custom driver/selector is active.
		callOpts := m.contentOpts
		if !m.opts.Renormalize && m.contentOpts.Drivers == nil && m.contentOpts.Selector == nil {
			var attrs mergetext.PathAttributes
			if m.contentOpts.Attributes != nil {
				attrs, err = m.contentOpts.Attributes.ResolveMergeAttributes(ctx, path)
				if err != nil {
					if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
						err = ctxErr
					}
					m.emitNotice(NoticeErrorThreeWayContentMergeFailed, pathnames[0], pathnames[1], pathnames[2])
					return versionSpec{}, false, false, false, nil, nil, err
				}
				if !attrs.Merge.Mode().Valid() {
					optErr := &mergetext.InvalidMergeOptionsError{
						Path:   path,
						Option: "Attributes.Merge",
						Value:  attrs.Merge.Mode().String(),
						Reason: "invalid merge attribute mode",
					}
					m.emitNotice(NoticeErrorThreeWayContentMergeFailed, pathnames[0], pathnames[1], pathnames[2])
					return versionSpec{}, false, false, false, nil, nil, optErr
				}
				if attrs.MarkerSize < 0 || attrs.MarkerSize > math.MaxInt32 {
					optErr := &mergetext.InvalidMergeOptionsError{
						Path:   path,
						Option: "Attributes.MarkerSize",
						Value:  fmt.Sprintf("%d", attrs.MarkerSize),
						Reason: "resolved attribute marker size must be in [0, 2147483647]",
					}
					m.emitNotice(NoticeErrorThreeWayContentMergeFailed, pathnames[0], pathnames[1], pathnames[2])
					return versionSpec{}, false, false, false, nil, nil, optErr
				}
				callOpts.Attributes = mergetext.StaticAttributes(attrs)
			}
			baseMarker := m.contentOpts.MarkerSize
			if attrs.MarkerSize > 0 {
				baseMarker = attrs.MarkerSize
			}
			if extraMarkerSize < 0 || extraMarkerSize > math.MaxInt32 || baseMarker > math.MaxInt32-extraMarkerSize {
				optErr := &mergetext.InvalidMergeOptionsError{
					Path:   path,
					Option: "MarkerSize",
					Reason: "effective marker size overflows 32-bit signed integer",
				}
				m.emitNotice(NoticeErrorThreeWayContentMergeFailed, pathnames[0], pathnames[1], pathnames[2])
				return versionSpec{}, false, false, false, nil, nil, optErr
			}

			isBin := false
			isUnion := false
			switch attrs.Merge.Mode() {
			case mergetext.MergeAttrUnset:
				isBin = true
			case mergetext.MergeAttrValue:
				switch attrs.Merge.Value() {
				case mergetext.DriverBinary:
					isBin = true
				case mergetext.DriverUnion:
					isUnion = true
				}
			}
			if !isBin {
				effMaxInput := mergetext.DefaultMaxInputSize
				if v, ok := m.contentOpts.MaxInputSize.Get(); ok {
					effMaxInput = min(v, mergetext.DefaultMaxInputSize)
				}
				switch {
				case m.contentOpts.Classification == mergetext.ClassifyBinary:
					isBin = true
				case (basePresent && oSide.size > uint64(effMaxInput)) ||
					aSide.size > uint64(effMaxInput) ||
					bSide.size > uint64(effMaxInput):
					isBin = true
				case m.contentOpts.Classification == mergetext.ClassifyAuto:
					if basePresent {
						nul, nErr := m.sniffBlobPrefixNUL(ctx, &oSide, o.id, path)
						if nErr != nil {
							return versionSpec{}, false, false, false, nil, nil, nErr
						}
						isBin = nul
					}
					if !isBin {
						nul, nErr := m.sniffBlobPrefixNUL(ctx, &aSide, a.id, path)
						if nErr != nil {
							return versionSpec{}, false, false, false, nil, nil, nErr
						}
						isBin = nul
					}
					if !isBin {
						nul, nErr := m.sniffBlobPrefixNUL(ctx, &bSide, b.id, path)
						if nErr != nil {
							return versionSpec{}, false, false, false, nil, nil, nErr
						}
						isBin = nul
					}
				}
			}

			if isBin {
				if err := ctx.Err(); err != nil {
					m.emitNotice(NoticeErrorThreeWayContentMergeFailed, pathnames[0], pathnames[1], pathnames[2])
					return versionSpec{}, false, false, false, nil, nil, err
				}
				effFavor := m.contentOpts.Favor
				if m.opts.Inner || isUnion {
					effFavor = mergetext.FavorNone
				}
				var chosenID object.ID
				var chosenObj object.Object
				var chosenSize uint64
				binClean := false
				switch {
				case m.opts.Inner:
					binClean = true
					if basePresent {
						chosenID = o.id
						chosenObj = oSide.obj
						chosenSize = oSide.size
					}
				case effFavor == mergetext.FavorOurs:
					binClean = true
					chosenID = a.id
					chosenObj = aSide.obj
					chosenSize = aSide.size
				case effFavor == mergetext.FavorTheirs:
					binClean = true
					chosenID = b.id
					chosenObj = bSide.obj
					chosenSize = bSide.size
				default:
					chosenID = a.id
					chosenObj = aSide.obj
					chosenSize = aSide.size
				}

				effMaxResult := mergetext.DefaultMaxResultSize
				if v, ok := m.contentOpts.MaxResultSize.Get(); ok {
					effMaxResult = v
				}
				if chosenSize > uint64(effMaxResult) {
					obsSize := int64(math.MaxInt64)
					if chosenSize <= uint64(math.MaxInt64) {
						obsSize = int64(chosenSize)
					}
					tlErr := &mergetext.DriverResultTooLargeError{
						Path:   path,
						Driver: mergetext.DriverBinary,
						Size:   obsSize,
						Bound:  effMaxResult,
					}
					m.emitNotice(NoticeErrorThreeWayContentMergeFailed, pathnames[0], pathnames[1], pathnames[2])
					return versionSpec{}, false, false, false, nil, nil, tlErr
				}
				if !binClean {
					binaryConflict = true
					m.emitNotice(NoticeConflictBinary, path)
					clean = false
				} else if !clean {
					modeOnlyUnres = true
				}
				if binClean || m.materialize || forceRecordBlob {
					if chosenObj == nil {
						emptyBlob, bErr := object.NewBlob(ctx, m.format, object.NewBytesContent(nil))
						if bErr != nil {
							m.emitNotice(NoticeErrorObjectWriteFailed, pathnames[0], pathnames[1], pathnames[2])
							return versionSpec{}, false, false, false, nil, nil, bErr
						}
						chosenObj = m.overlay.put(emptyBlob)
						chosenID = chosenObj.ID()
					}
					merged.id = chosenID
					merged.obj = chosenObj
				}
				m.emitNotice(NoticeAutoMerging, path)
				return merged, clean, binaryConflict, modeOnlyUnres, nil, nil, nil
			}
		}

		var baseBytes []byte
		if basePresent {
			baseBytes, err = m.loadFullBlobSide(ctx, &oSide, o.id, path)
			if err != nil {
				return versionSpec{}, false, false, false, nil, nil, err
			}
		}
		oursBytes, err := m.loadFullBlobSide(ctx, &aSide, a.id, path)
		if err != nil {
			return versionSpec{}, false, false, false, nil, nil, err
		}
		theirsBytes, err := m.loadFullBlobSide(ctx, &bSide, b.id, path)
		if err != nil {
			return versionSpec{}, false, false, false, nil, nil, err
		}

		if m.opts.Renormalize {
			if basePresent {
				baseBytes, err = m.opts.Renormalizer.Renormalize(ctx, path, baseBytes)
				if err != nil {
					return versionSpec{}, false, false, false, nil, nil, err
				}
			}
			oursBytes, err = m.opts.Renormalizer.Renormalize(ctx, path, oursBytes)
			if err != nil {
				return versionSpec{}, false, false, false, nil, nil, err
			}
			theirsBytes, err = m.opts.Renormalizer.Renormalize(ctx, path, theirsBytes)
			if err != nil {
				return versionSpec{}, false, false, false, nil, nil, err
			}
		}

		mRes, mErr := mergetext.Merge(ctx, callOpts, mergetext.Request{
			Base:            baseBytes,
			Ours:            oursBytes,
			Theirs:          theirsBytes,
			BasePresent:     opt.ToggleOf(basePresent),
			BaseID:          baseID,
			OursID:          a.id,
			TheirsID:        b.id,
			Path:            path,
			BaseLabel:       bLbl,
			OursLabel:       oLbl,
			TheirsLabel:     tLbl,
			Inner:           m.opts.Inner,
			Depth:           m.opts.Depth,
			ExtraMarkerSize: extraMarkerSize,
		})
		if mErr != nil {
			m.emitNotice(NoticeErrorThreeWayContentMergeFailed, pathnames[0], pathnames[1], pathnames[2])
			return versionSpec{}, false, false, false, nil, nil, mErr
		}
		if mRes.BinaryConflict {
			binaryConflict = true
			m.emitNotice(NoticeConflictBinary, path)
		}
		if !mRes.Clean {
			clean = false
		} else if !clean {
			modeOnlyUnres = true
		}

		if mRes.Clean || m.materialize || forceRecordBlob {
			blob, bErr := object.NewBlob(ctx, m.format, object.NewBytesContent(mRes.Content))
			if bErr != nil {
				m.emitNotice(NoticeErrorObjectWriteFailed, pathnames[0], pathnames[1], pathnames[2])
				return versionSpec{}, false, false, false, nil, nil, bErr
			}
			boundBlob := m.overlay.put(blob)
			merged.id = boundBlob.ID()
			merged.obj = boundBlob
		}
		m.emitNotice(NoticeAutoMerging, path)
		return merged, clean, binaryConflict, modeOnlyUnres, nil, nil, nil

	case a.mode == object.ModeGitlink:
		twoWay := !sameEntryKind(o.mode, a.mode)
		subOut, subErr := mergeSubmoduleEntry(
			ctx,
			m.opts.Submodules,
			pathnames[0],
			o.id,
			!twoWay && !o.id.IsAbsent(),
			a.id,
			b.id,
			m.opts.Inner,
		)
		if subOut.notice != "" {
			m.emitNotice(subOut.notice, pathnames[0])
		}
		if subErr != nil {
			return versionSpec{}, false, false, false, nil, nil, subErr
		}
		clean = subOut.clean
		merged.id = subOut.resultID
		if m.opts.Inner && twoWay && !clean {
			merged.mode = o.mode
			merged.copyTargetFrom(o)
		}
		return merged, clean, false, false, subOut.candidates, nil, nil

	case a.mode == object.ModeSymlink:
		if m.opts.Inner {
			clean = false
			merged.mode = o.mode
			merged.copyTargetFrom(o)
			return merged, false, false, false, nil, nil, nil
		}
		switch m.contentOpts.Favor {
		case mergetext.FavorOurs:
			merged.copyTargetFrom(a)
			var st *PathSettlement
			if !forceRecordBlob {
				st = &PathSettlement{
					Resolver: "favor:ours",
					Assignments: []PathAssignment{{
						Path:    path,
						Present: true,
						Mode:    a.mode,
						ID:      a.id,
					}},
				}
			}
			return merged, true, false, false, nil, st, nil
		case mergetext.FavorTheirs:
			merged.copyTargetFrom(b)
			var st *PathSettlement
			if !forceRecordBlob {
				st = &PathSettlement{
					Resolver: "favor:theirs",
					Assignments: []PathAssignment{{
						Path:    path,
						Present: true,
						Mode:    b.mode,
						ID:      b.id,
					}},
				}
			}
			return merged, true, false, false, nil, st, nil
		default:
			merged.copyTargetFrom(a)
			return merged, false, false, false, nil, nil, nil
		}

	default:
		return versionSpec{}, false, false, false, nil, nil, &InvalidMergeTreeError{
			Path:   path,
			Check:  "badFilemode",
			Detail: "unsupported tree entry mode",
		}
	}
}

// -----------------------------------------------------------------------------
// Phase 4: Conflict coalescing, PathResolver settlement, and bottom-up builder
// -----------------------------------------------------------------------------

type rawConflictRecord struct {
	conflict         Conflict
	tentativeEntries []PathAssignment
	dirContext       []string
}

func coalesce1to2RenameConflicts(records []rawConflictRecord, divergentByPath map[string][]string) []rawConflictRecord {
	byPath := make(map[string]int, len(records))
	for i, r := range records {
		if len(r.conflict.RelocatedPaths) == 0 && len(r.dirContext) == 0 {
			byPath[r.conflict.Path] = i
		}
	}
	consumed := make(map[int]bool)
	replacements := make(map[int]rawConflictRecord)
	for i, r := range records {
		targets := divergentByPath[r.conflict.Path]
		if len(targets) == 2 && r.conflict.Base != nil && r.conflict.Ours == nil && r.conflict.Theirs == nil {
			p1, p2 := targets[0], targets[1]
			idx1, ok1 := byPath[p1]
			idx2, ok2 := byPath[p2]
			if ok1 && ok2 && !consumed[idx1] && !consumed[idx2] {
				r1 := records[idx1]
				r2 := records[idx2]
				if r1.conflict.Base == nil && r1.conflict.Ours != nil && r1.conflict.Theirs == nil &&
					r2.conflict.Base == nil && r2.conflict.Ours == nil && r2.conflict.Theirs != nil {
					consumed[idx1] = true
					consumed[idx2] = true
					tent := append(slices.Clone(r1.tentativeEntries), r2.tentativeEntries...)
					replacements[i] = rawConflictRecord{
						conflict: Conflict{
							Kind:             ConflictMetadata,
							Path:             r.conflict.Path,
							RelocatedPaths:   []string{p1, p2},
							RenameSourcePath: r.conflict.Path,
							Base:             r.conflict.Base,
							Ours:             r1.conflict.Ours,
							Theirs:           r2.conflict.Theirs,
						},
						tentativeEntries: tent,
					}
					continue
				}
			}
			r.conflict.RelocatedPaths = []string{p1, p2}
			replacements[i] = r
		}
	}
	out := make([]rawConflictRecord, 0, len(records)-len(consumed))
	for i, r := range records {
		if consumed[i] {
			continue
		}
		if rep, ok := replacements[i]; ok {
			out = append(out, rep)
		} else {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b rawConflictRecord) int {
		return cmp.Compare(a.conflict.Path, b.conflict.Path)
	})
	return out
}

func (c *treeComposer) collectDescendantsUnderDir(ctx context.Context, dirPrefix string, records []rawConflictRecord) ([]string, error) {
	var leaves []string
	seen := make(map[string]struct{})
	addLeaf := func(p string) {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			leaves = append(leaves, p)
		}
	}
	prefixSlash := dirPrefix + "/"
	for _, rec := range records {
		if strings.HasPrefix(rec.conflict.Path, prefixSlash) {
			addLeaf(rec.conflict.Path)
		}
		for _, rp := range rec.conflict.RelocatedPaths {
			if strings.HasPrefix(rp, prefixSlash) {
				addLeaf(rp)
			}
		}
		if rec.conflict.Base != nil && strings.HasPrefix(rec.conflict.Base.Path, prefixSlash) {
			addLeaf(rec.conflict.Base.Path)
		}
		if rec.conflict.Ours != nil && strings.HasPrefix(rec.conflict.Ours.Path, prefixSlash) {
			addLeaf(rec.conflict.Ours.Path)
		}
		if rec.conflict.Theirs != nil && strings.HasPrefix(rec.conflict.Theirs.Path, prefixSlash) {
			addLeaf(rec.conflict.Theirs.Path)
		}
	}
	for p, n := range c.composed {
		if !strings.HasPrefix(p, prefixSlash) || n == nil || n.omitted {
			continue
		}
		if n.result.mode == object.ModeDir && n.reusedDir {
			sub, err := c.loadSubtreeByID(ctx, n.result)
			if err != nil {
				return nil, err
			}
			if err := appendTreeLeaves(ctx, c.overlay, sub, p, seen, &leaves); err != nil {
				return nil, err
			}
		} else if n.result.mode != 0 && n.result.mode != object.ModeDir {
			addLeaf(p)
		}
	}
	if n := c.composed[dirPrefix]; n != nil && !n.omitted && n.reusedDir {
		sub, err := c.loadSubtreeByID(ctx, n.result)
		if err != nil {
			return nil, err
		}
		if err := appendTreeLeaves(ctx, c.overlay, sub, dirPrefix, seen, &leaves); err != nil {
			return nil, err
		}
	}
	slices.Sort(leaves)
	return leaves, nil
}

func appendTreeLeaves(
	ctx context.Context,
	r object.Reader,
	t object.Tree,
	prefix string,
	seen map[string]struct{},
	out *[]string,
) error {
	if t == nil {
		return nil
	}
	entries, err := t.Entries(ctx)
	if err != nil {
		return object.AttachSourceErrorID(t.ID(), err)
	}
	for _, e := range entries {
		full := joinPath(prefix, e.Name())
		if e.Mode() == object.ModeDir {
			sub, err := resolveSubtreeFromEntry(ctx, r, t, e)
			if err != nil {
				return err
			}
			if err := appendTreeLeaves(ctx, r, sub, full, seen, out); err != nil {
				return err
			}
		} else if _, ok := seen[full]; !ok {
			seen[full] = struct{}{}
			*out = append(*out, full)
		}
	}
	return nil
}

func (c *treeComposer) collectAllCleanLeaves(ctx context.Context) (map[string]versionSpec, error) {
	clean := make(map[string]versionSpec)
	for p, n := range c.composed {
		if n == nil || !n.clean || n.omitted {
			continue
		}
		if n.result.mode == object.ModeDir {
			if n.reusedDir {
				seen := make(map[string]struct{})
				sub, err := c.loadSubtreeByID(ctx, n.result)
				if err != nil {
					return nil, err
				}
				if err := appendTreeLeafSpecs(ctx, c.overlay, sub, p, seen, clean); err != nil {
					return nil, err
				}
			}
			continue
		}
		clean[p] = n.result
	}
	return clean, nil
}

func appendTreeLeafSpecs(
	ctx context.Context,
	r object.Reader,
	t object.Tree,
	prefix string,
	seen map[string]struct{},
	out map[string]versionSpec,
) error {
	if t == nil {
		return nil
	}
	entries, err := t.Entries(ctx)
	if err != nil {
		return object.AttachSourceErrorID(t.ID(), err)
	}
	for _, e := range entries {
		full := joinPath(prefix, e.Name())
		if e.Mode() == object.ModeDir {
			sub, err := resolveSubtreeFromEntry(ctx, r, t, e)
			if err != nil {
				return err
			}
			if err := appendTreeLeafSpecs(ctx, r, sub, full, seen, out); err != nil {
				return err
			}
		} else if _, ok := seen[full]; !ok {
			seen[full] = struct{}{}
			out[full] = entrySpec(e)
		}
	}
	return nil
}

func (c *treeComposer) runPathResolver(ctx context.Context, records []rawConflictRecord) ([]Conflict, error) {
	if len(records) == 0 {
		return nil, nil
	}
	if c.opts.Resolver == nil {
		unresolved := make([]Conflict, len(records))
		for i, r := range records {
			unresolved[i] = r.conflict
		}
		return unresolved, nil
	}

	n := len(records)
	footprints := make([][]string, n)
	dirContexts := make([][]string, n)
	for i, r := range records {
		pathSet := make(map[string]struct{})
		pathSet[r.conflict.Path] = struct{}{}
		for _, rp := range r.conflict.RelocatedPaths {
			pathSet[rp] = struct{}{}
		}
		if r.conflict.Base != nil && r.conflict.Base.Path != "" {
			pathSet[r.conflict.Base.Path] = struct{}{}
		}
		if r.conflict.Ours != nil && r.conflict.Ours.Path != "" {
			pathSet[r.conflict.Ours.Path] = struct{}{}
		}
		if r.conflict.Theirs != nil && r.conflict.Theirs.Path != "" {
			pathSet[r.conflict.Theirs.Path] = struct{}{}
		}
		for _, dc := range r.dirContext {
			desc, err := c.collectDescendantsUnderDir(ctx, dc, records)
			if err != nil {
				return nil, err
			}
			for _, d := range desc {
				pathSet[d] = struct{}{}
			}
		}
		fp := make([]string, 0, len(pathSet))
		for p := range pathSet {
			fp = append(fp, p)
		}
		slices.Sort(fp)
		footprints[i] = fp
		dirContexts[i] = slices.Clone(r.dirContext)
	}

	// Connected components over shared affected leaf paths.
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[rb] = ra
		}
	}
	ownerByPath := make(map[string]int)
	for i, fp := range footprints {
		for _, p := range fp {
			if prev, exists := ownerByPath[p]; exists {
				union(prev, i)
			} else {
				ownerByPath[p] = i
			}
		}
	}

	type conflictGroup struct {
		indices       []int
		affectedPaths []string
		dirContext    []string
		leastPath     string
	}
	groupsByRoot := make(map[int]*conflictGroup)
	for i := range n {
		root := find(i)
		g := groupsByRoot[root]
		if g == nil {
			g = &conflictGroup{}
			groupsByRoot[root] = g
		}
		g.indices = append(g.indices, i)
	}
	groups := make([]*conflictGroup, 0, len(groupsByRoot))
	for _, g := range groupsByRoot {
		pSet := make(map[string]struct{})
		dSet := make(map[string]struct{})
		for _, idx := range g.indices {
			for _, p := range footprints[idx] {
				pSet[p] = struct{}{}
			}
			for _, d := range dirContexts[idx] {
				dSet[d] = struct{}{}
			}
		}
		for p := range pSet {
			g.affectedPaths = append(g.affectedPaths, p)
		}
		slices.Sort(g.affectedPaths)
		for d := range dSet {
			g.dirContext = append(g.dirContext, d)
		}
		slices.Sort(g.dirContext)
		g.leastPath = g.affectedPaths[0]
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(a, b *conflictGroup) int {
		return cmp.Compare(a.leastPath, b.leastPath)
	})

	cleanLeaves, err := c.collectAllCleanLeaves(ctx)
	if err != nil {
		return nil, err
	}

	var unresolved []Conflict
	for _, g := range groups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		groupConflicts := make([]Conflict, len(g.indices))
		tentByPath := make(map[string]PathAssignment, len(g.affectedPaths))
		for _, p := range g.affectedPaths {
			if spec, ok := cleanLeaves[p]; ok {
				tentByPath[p] = PathAssignment{Path: p, Present: true, Mode: spec.mode, ID: spec.id}
			} else {
				tentByPath[p] = PathAssignment{Path: p, Present: false}
			}
		}
		for k, idx := range g.indices {
			groupConflicts[k] = records[idx].conflict.Clone()
			for _, t := range records[idx].tentativeEntries {
				tentByPath[t.Path] = t
			}
		}
		tentative := make([]PathAssignment, len(g.affectedPaths))
		for k, p := range g.affectedPaths {
			tentative[k] = tentByPath[p]
		}

		ans, rErr := c.opts.Resolver.ResolvePaths(ctx, PathResolveRequest{
			Conflicts:        groupConflicts,
			AffectedPaths:    slices.Clone(g.affectedPaths),
			DirectoryContext: slices.Clone(g.dirContext),
			Tentative:        tentative,
			Inner:            c.opts.Inner,
			Depth:            c.opts.Depth,
		})
		if rErr != nil {
			return nil, rErr
		}
		if !ans.Settled {
			for _, idx := range g.indices {
				unresolved = append(unresolved, records[idx].conflict)
			}
			continue
		}

		seamName := ans.Resolver
		if seamName == "" {
			seamName = "custom"
		}
		resolvedObjs, vErr := c.validateGroupSettlement(ctx, seamName, g.affectedPaths, ans.Assignments, cleanLeaves)
		if vErr != nil {
			return nil, vErr
		}

		for _, a := range ans.Assignments {
			if a.Present {
				cleanLeaves[a.Path] = versionSpec{
					mode: a.Mode,
					id:   a.ID,
					obj:  resolvedObjs[a.Path],
				}
			} else {
				delete(cleanLeaves, a.Path)
			}
			if err := c.applyResolvedAssignment(ctx, a, resolvedObjs[a.Path]); err != nil {
				return nil, err
			}
		}

		origGroupConflicts := make([]Conflict, len(g.indices))
		for k, idx := range g.indices {
			origGroupConflicts[k] = records[idx].conflict.Clone()
		}
		c.settlements = append(c.settlements, PathSettlement{
			Resolver:    seamName,
			Conflicts:   origGroupConflicts,
			Assignments: slices.Clone(ans.Assignments),
		})
	}
	return unresolved, nil
}

func (c *treeComposer) validateGroupSettlement(
	ctx context.Context,
	seamName string,
	affectedPaths []string,
	assignments []PathAssignment,
	cleanLeaves map[string]versionSpec,
) (map[string]object.Object, error) {
	allowed := make(map[string]struct{}, len(affectedPaths))
	for _, p := range affectedPaths {
		allowed[p] = struct{}{}
	}
	seen := make(map[string]PathAssignment, len(assignments))
	for _, a := range assignments {
		if _, ok := allowed[a.Path]; !ok {
			return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "containment", "assignment path is outside group affected paths", nil)
		}
		if _, dup := seen[a.Path]; dup {
			return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "duplicateEntries", "duplicate path assignment in settlement", nil)
		}
		seen[a.Path] = a
	}
	for _, p := range affectedPaths {
		if _, covered := seen[p]; !covered {
			return nil, wrapResolverBuilderError(seamName, p, affectedPaths, assignments, "incompleteSettlement", "settlement omitted affected path", nil)
		}
	}

	resolvedObjs := make(map[string]object.Object)
	proposedLeaves := maps.Clone(cleanLeaves)
	for _, p := range affectedPaths {
		delete(proposedLeaves, p)
	}

	for _, a := range assignments {
		if !a.Present {
			continue
		}
		if !a.Mode.Valid() || a.Mode == object.ModeDir {
			return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "badFilemode", "settlement leaf mode must be regular, executable, symlink, or gitlink", nil)
		}
		if a.ID.IsAbsent() || a.ID.Format() != c.format {
			return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "invalidID", "settlement target ID must be non-absent and match merge hash format", nil)
		}
		dirPrefix, baseComp := splitDirAndBase(a.Path)

		if a.Mode == object.ModeGitlink {
			if _, err := object.NewGitlink(c.format, baseComp, a.ID); err != nil {
				return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "entryAdmission", err.Error(), err)
			}
			if c.opts.Submodules != nil {
				subSrc, avail, err := c.opts.Submodules.ResolveSubmodule(ctx, a.Path)
				if err != nil {
					return nil, err
				}
				if avail && subSrc.Objects != nil {
					_, okCommit, cErr := peelSubmoduleCommit(ctx, subSrc.Objects, a.ID)
					if cErr != nil {
						if errors.Is(cErr, object.ErrUnexpectedObjectType) {
							return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "targetType", cErr.Error(), cErr)
						}
						return nil, cErr
					}
					if !okCommit {
						return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "missingTarget", "gitlink commit missing from submodule object source", nil)
					}
				}
			}
		} else {
			obj, err := c.overlay.Object(ctx, a.ID)
			if err != nil {
				if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "missingTarget", "assigned target blob is missing", err)
				}
				return nil, err
			}
			if obj.Kind() != object.KindBlob {
				return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "targetType", "assigned non-gitlink entry target is not a blob", nil)
			}
			if _, err := object.NewEntry(baseComp, a.Mode, obj); err != nil {
				return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "entryAdmission", err.Error(), err)
			}
			resolvedObjs[a.Path] = obj
		}

		if dirPrefix != "" {
			dummyTree, _ := object.NewTree(ctx, c.format, nil)
			for rem := dirPrefix; ; {
				dirComp := rem
				if sl := strings.IndexByte(rem, '/'); sl >= 0 {
					dirComp = rem[:sl]
					rem = rem[sl+1:]
				} else {
					rem = ""
				}
				if _, err := object.NewEntry(dirComp, object.ModeDir, dummyTree); err != nil {
					return nil, wrapResolverBuilderError(seamName, a.Path, affectedPaths, assignments, "entryAdmission", err.Error(), err)
				}
				if rem == "" {
					break
				}
			}
		}
		proposedLeaves[a.Path] = versionSpec{mode: a.Mode, id: a.ID, obj: resolvedObjs[a.Path]}
	}

	allLeafPaths := make([]string, 0, len(proposedLeaves))
	for p := range proposedLeaves {
		allLeafPaths = append(allLeafPaths, p)
	}
	slices.Sort(allLeafPaths)
	for i := 1; i < len(allLeafPaths); i++ {
		prev := allLeafPaths[i-1]
		cur := allLeafPaths[i]
		if strings.HasPrefix(cur, prev+"/") {
			clashPath := cur
			if _, inGroup := allowed[prev]; inGroup {
				clashPath = prev
			}
			return nil, wrapResolverBuilderError(seamName, clashPath, affectedPaths, assignments, "fileDirectoryClash", "settlement creates a file/directory path collision", nil)
		}
	}

	return resolvedObjs, nil
}

func (c *treeComposer) expandReusedAncestorIfNeeded(ctx context.Context, targetPath string) error {
	var ancestors []string
	cur := targetPath
	for {
		slash := strings.LastIndexByte(cur, '/')
		if slash < 0 {
			break
		}
		cur = cur[:slash]
		ancestors = append(ancestors, cur)
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		anc := ancestors[i]
		n := c.composed[anc]
		if n == nil || !n.reusedDir {
			continue
		}
		sub, err := c.loadSubtreeByID(ctx, n.result)
		if err != nil {
			return err
		}
		entries, err := sub.Entries(ctx)
		if err != nil {
			return object.AttachSourceErrorID(sub.ID(), err)
		}
		n.reusedDir = false
		n.result = versionSpec{mode: object.ModeDir}
		for _, e := range entries {
			childPath := anc + "/" + e.Name()
			if _, exists := c.composed[childPath]; exists {
				continue
			}
			child := &composedNode{
				path:      childPath,
				dirName:   anc,
				clean:     true,
				omitted:   false,
				reusedDir: e.Mode() == object.ModeDir,
				result:    entrySpec(e),
			}
			c.composed[childPath] = child
		}
	}
	return nil
}

func (c *treeComposer) applyResolvedAssignment(ctx context.Context, a PathAssignment, resolvedObj object.Object) error {
	if err := c.expandReusedAncestorIfNeeded(ctx, a.Path); err != nil {
		return err
	}
	if !a.Present {
		if existing := c.composed[a.Path]; existing != nil {
			if existing.result.mode == object.ModeDir && !existing.omitted && !existing.reusedDir {
				return nil
			}
			delete(c.composed, a.Path)
		}
		return nil
	}

	cur := a.Path
	for {
		slash := strings.LastIndexByte(cur, '/')
		if slash < 0 {
			break
		}
		cur = cur[:slash]
		if existing, ok := c.composed[cur]; ok {
			existing.omitted = false
			existing.clean = true
			existing.reusedDir = false
			existing.result = versionSpec{mode: object.ModeDir}
		} else {
			parent, _ := splitDirAndBase(cur)
			c.composed[cur] = &composedNode{
				path:    cur,
				dirName: parent,
				clean:   true,
				omitted: false,
				result:  versionSpec{mode: object.ModeDir},
			}
		}
	}

	descPrefix := a.Path + "/"
	for p := range c.composed {
		if strings.HasPrefix(p, descPrefix) {
			delete(c.composed, p)
		}
	}

	parentDir, _ := splitDirAndBase(a.Path)
	c.composed[a.Path] = &composedNode{
		path:    a.Path,
		dirName: parentDir,
		clean:   true,
		omitted: false,
		result: versionSpec{
			mode: a.Mode,
			id:   a.ID,
			obj:  resolvedObj,
		},
	}
	return nil
}

func isValidTreeEntryName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		strings.IndexByte(name, 0) < 0 && strings.IndexByte(name, '/') < 0
}

func (c *treeComposer) buildLeafOrDirEntry(baseName, fullPath string, n *composedNode) (object.Entry, error) {
	mode := n.result.mode
	if mode == object.ModeGitlink {
		if n.result.entry != nil &&
			isValidTreeEntryName(baseName) &&
			!n.result.id.IsAbsent() &&
			n.result.id.Format() == c.format &&
			n.result.entry.Format() == c.format &&
			n.result.entry.Name() == baseName &&
			n.result.entry.Mode() == object.ModeGitlink &&
			n.result.entry.TargetID() == n.result.id {
			if _, hasObj := n.result.entry.Object(); !hasObj {
				return n.result.entry, nil
			}
		}
		ent, err := object.NewGitlink(c.format, baseName, n.result.id)
		if err != nil {
			return nil, wrapBuilderTreeError(fullPath, err)
		}
		return ent, nil
	}
	expectedKind, kindOK := mode.TargetKind()
	if n.result.obj == nil && n.result.entry != nil &&
		kindOK &&
		isValidTreeEntryName(baseName) &&
		!n.result.id.IsAbsent() &&
		n.result.id.Format() == c.format &&
		n.result.entry.Format() == c.format &&
		n.result.entry.Name() == baseName &&
		n.result.entry.Mode() == mode &&
		n.result.entry.TargetID() == n.result.id {
		if target := n.result.resolveObject(); target != nil &&
			target.Format() == c.format &&
			target.ID() == n.result.id &&
			target.Kind() == expectedKind {
			return n.result.entry, nil
		}
	}
	target := n.result.resolveObject()
	if target == nil {
		expected := object.KindBlob
		if mode == object.ModeDir {
			expected = object.KindTree
		}
		lazy, err := object.NewLazyObject(n.result.id, expected, nil, c.overlay)
		if err != nil {
			return nil, wrapBuilderTreeError(fullPath, err)
		}
		target = lazy
	}
	ent, err := object.NewEntry(baseName, mode, target)
	if err != nil {
		return nil, wrapBuilderTreeError(fullPath, err)
	}
	if n.result.entry != nil && target.ID() != n.result.id {
		return nil, &InvalidMergeTreeError{
			Path:   fullPath,
			Check:  "badTree",
			Field:  baseName,
			Detail: fmt.Sprintf("invalid object: badTree (%s)", baseName),
		}
	}
	return ent, nil
}

func (c *treeComposer) buildResultTree(ctx context.Context) (object.Tree, error) {
	childrenByDir := make(map[string][]*composedNode)
	allDirs := map[string]struct{}{"": {}}

	for p, n := range c.composed {
		if n == nil || n.omitted {
			continue
		}
		if !n.clean && !c.materialize {
			continue
		}
		if n.result.mode == object.ModeDir && !n.reusedDir {
			allDirs[p] = struct{}{}
			continue
		}
		if n.result.mode == 0 || n.result.id.IsAbsent() {
			continue
		}
		childrenByDir[n.dirName] = append(childrenByDir[n.dirName], n)
		cur := n.dirName
		for cur != "" {
			allDirs[cur] = struct{}{}
			cur, _ = splitDirAndBase(cur)
		}
	}

	dirs := make([]string, 0, len(allDirs))
	for d := range allDirs {
		dirs = append(dirs, d)
	}
	// Build deepest directories first so child trees are ready for parent trees.
	slices.SortFunc(dirs, func(a, b string) int {
		da := strings.Count(a, "/")
		db := strings.Count(b, "/")
		if a == "" {
			da = -1
		}
		if b == "" {
			db = -1
		}
		if da != db {
			return cmp.Compare(db, da)
		}
		return cmp.Compare(b, a)
	})

	builtTrees := make(map[string]object.Tree, len(dirs))
	for _, dirPath := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rawKids := childrenByDir[dirPath]
		entries := make([]object.Entry, 0, len(rawKids))
		for _, kid := range rawKids {
			baseName := kid.path
			if dlen := len(kid.dirName); dlen > 0 && len(kid.path) > dlen && kid.path[dlen] == '/' && kid.path[:dlen] == kid.dirName {
				baseName = kid.path[dlen+1:]
			}
			ent, err := c.buildLeafOrDirEntry(baseName, kid.path, kid)
			if err != nil {
				return nil, err
			}
			entries = append(entries, ent)
		}
		if len(entries) == 0 && dirPath != "" {
			continue
		}
		t, err := object.NewTree(ctx, c.format, entries)
		if err != nil {
			return nil, wrapBuilderTreeError(dirPath, err)
		}
		boundTree := c.overlay.put(t).(object.Tree)
		builtTrees[dirPath] = boundTree
		if dirPath != "" {
			parentDir, _ := splitDirAndBase(dirPath)
			dirNode := c.allocNode()
			dirNode.path = dirPath
			dirNode.dirName = parentDir
			dirNode.clean = true
			dirNode.result = versionSpec{
				mode: object.ModeDir,
				id:   boundTree.ID(),
				obj:  boundTree,
			}
			childrenByDir[parentDir] = append(childrenByDir[parentDir], dirNode)
		}
	}

	root := builtTrees[""]
	if root == nil {
		empty, err := object.NewTree(ctx, c.format, nil)
		if err != nil {
			return nil, err
		}
		root = c.overlay.put(empty).(object.Tree)
	}
	return root, nil
}
