package merge

import (
	"context"
	"fmt"
	"slices"
	"strings"

	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

// NewVirtualCommit constructs an in-memory virtual [object.Commit] exposing
// tree, ordered parents, and author/committer timestamps zero without writing
// to any persistent object store or attaching a synthetic ID overlay.
func NewVirtualCommit(
	ctx context.Context,
	format object.Format,
	tree object.Tree,
	parents ...object.Commit,
) (object.Commit, error) {
	if ctx == nil {
		panic("merge: nil context.Context in NewVirtualCommit is misuse")
	}
	zeroIdent := object.Identity{
		Name:  "virtual",
		Email: "virtual",
		When:  object.RecordedTime{Seconds: 0, OffsetMinutes: 0},
	}
	return object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Parents:   slices.Clone(parents),
		Author:    zeroIdent,
		Committer: zeroIdent,
		Message:   object.NewStringContent("virtual merge base\n"),
	})
}

// CommitMergeOptions configures recursive commit merging ([Commits]) without
// consulting ambient configuration or `.git` state files.
//
// Label overrides (`BaseLabel`, `OursLabel`, `TheirsLabel`) live on `Tree`.
type CommitMergeOptions struct {
	Tree              TreeOptions
	StrategyOverrides TreeStrategyOverrides
	BaseAbbrevLen     int
	BaseAbbrevByID    map[object.ID]int
	Bases             []object.Commit
}

// DefaultCommitMergeOptions returns standard ort [CommitMergeOptions] with
// [DefaultTreeOptions] and default base abbreviation length `7`.
func DefaultCommitMergeOptions() CommitMergeOptions {
	return CommitMergeOptions{
		Tree:          DefaultTreeOptions(),
		BaseAbbrevLen: 7,
	}
}

// CommitMergeResult holds the completed result of [Commits], embedding
// [TreeResult] alongside the resolved base label, discovered merge bases,
// shallow/promisor ancestry facts, and inner virtual-base provenance.
type CommitMergeResult struct {
	TreeResult
	BaseLabel       string
	Bases           []object.Commit
	Shallow         bool
	PromisedCuts    []revision.PromisedCut
	InnerProvenance []InnerStepProvenance
}

func validateBaseAbbrevOptions(format object.Format, opts CommitMergeOptions) error {
	hexWidth := format.HexSize()
	if opts.BaseAbbrevLen != 0 && (opts.BaseAbbrevLen < 4 || opts.BaseAbbrevLen > hexWidth) {
		return &InvalidMergeOptionsError{
			Option: "BaseAbbrevLen",
			Value:  fmt.Sprintf("%d", opts.BaseAbbrevLen),
			Reason: fmt.Sprintf("base abbreviation length must be 0 (full width) or in [4, %d]", hexWidth),
		}
	}
	for id, width := range opts.BaseAbbrevByID {
		if id.IsSet() && id.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: id.Format(), ID: id}
		}
		if width < 4 || width > hexWidth {
			return &InvalidMergeOptionsError{
				Option: "BaseAbbrevByID",
				Value:  fmt.Sprintf("%d", width),
				Reason: fmt.Sprintf("per-base abbreviation length must be in [4, %d]", hexWidth),
			}
		}
	}
	return nil
}

func formatSoleBaseLabel(id object.ID, opts CommitMergeOptions) string {
	hexStr := strings.ToLower(id.String())
	if n, ok := opts.BaseAbbrevByID[id]; ok && n >= 4 && n <= len(hexStr) {
		return hexStr[:n]
	}
	if opts.BaseAbbrevLen >= 4 && opts.BaseAbbrevLen <= len(hexStr) {
		return hexStr[:opts.BaseAbbrevLen]
	}
	return hexStr
}

func admitCommitArg(r object.Reader, c object.Commit, expectedFormat *object.Format, optionName string) error {
	if c == nil {
		return &InvalidMergeOptionsError{
			Option: optionName,
			Reason: "commit must not be nil",
		}
	}
	cf := c.Format()
	if !cf.Valid() {
		return &object.InvalidIDError{Format: cf}
	}
	if !expectedFormat.Valid() {
		*expectedFormat = cf
	} else if cf != *expectedFormat {
		return &object.FormatMismatchError{Expected: *expectedFormat, Actual: cf, ID: c.ID()}
	}
	cid := c.ID()
	if cid.IsSet() && cid.Format() != *expectedFormat {
		return &object.FormatMismatchError{Expected: *expectedFormat, Actual: cid.Format(), ID: cid}
	}
	if cid.IsAbsent() {
		return &object.InvalidLookupArgumentError{ID: cid}
	}
	if c.Kind() != object.KindCommit {
		return &object.UnexpectedObjectTypeError{
			ID:       cid,
			Expected: object.KindCommit,
			Actual:   c.Kind(),
		}
	}
	_ = r
	return nil
}

func bindRealCommitIfUnbound(c object.Commit, r object.Reader) object.Commit {
	if c == nil || r == nil || object.BoundReader(c) != nil || object.HasInMemoryPayload(c) {
		return c
	}
	return object.BindReader(c, r).(object.Commit)
}

// Commits merges ours and theirs using recursive virtual-base ort folding over
// [revision.MergeBases], returning the merged or partial [object.Tree],
// structured [Conflict] descriptors, discovered merge bases, shallow/promisor
// ancestry reports, and inner virtual-base provenance.
func Commits(
	ctx context.Context,
	r object.Reader,
	ours, theirs object.Commit,
	opts CommitMergeOptions,
) (CommitMergeResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in Commits is misuse")
	}
	if opts.Tree.Depth != 0 || opts.Tree.Inner {
		return CommitMergeResult{}, &InvalidMergeOptionsError{
			Option: "Tree.Depth",
			Reason: "outer Commits call must have Depth=0 and Inner=false",
		}
	}
	appliedTree, err := opts.StrategyOverrides.Apply(opts.Tree)
	if err != nil {
		return CommitMergeResult{}, err
	}
	opts.Tree = appliedTree
	opts.StrategyOverrides = TreeStrategyOverrides{}
	contentOpts, subtreePrefix, err := validateTreeOptionsUpfront(opts.Tree)
	if err != nil {
		return CommitMergeResult{}, err
	}

	var format object.Format
	if r != nil {
		if f, ok := object.UnwrapAs[object.Formatter](r); ok && f.Format().Valid() {
			format = f.Format()
		}
	}
	if err := admitCommitArg(r, ours, &format, "Ours"); err != nil {
		return CommitMergeResult{}, err
	}
	if err := admitCommitArg(r, theirs, &format, "Theirs"); err != nil {
		return CommitMergeResult{}, err
	}
	for i, b := range opts.Bases {
		if err := admitCommitArg(r, b, &format, fmt.Sprintf("Bases[%d]", i)); err != nil {
			return CommitMergeResult{}, err
		}
	}
	if err := validateBaseAbbrevOptions(format, opts); err != nil {
		return CommitMergeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return CommitMergeResult{}, err
	}

	overlay := newMemOverlayReader(format, r)
	sharedCache := opts.Tree.RenameCache
	if sharedCache == nil {
		sharedCache = NewRenameCache()
	}

	ours = bindRealCommitIfUnbound(ours, r)
	theirs = bindRealCommitIfUnbound(theirs, r)
	var preSupplied []object.Commit
	if opts.Bases != nil {
		preSupplied = make([]object.Commit, len(opts.Bases))
		for i, b := range opts.Bases {
			preSupplied[i] = bindRealCommitIfUnbound(b, r)
		}
	}

	return mergeCommitsRecursive(
		ctx,
		format,
		r,
		overlay,
		sharedCache,
		preSupplied,
		opts.Bases != nil,
		ours,
		theirs,
		opts,
		contentOpts,
		subtreePrefix,
		0,
	)
}

func mergeCommitsRecursive(
	ctx context.Context,
	format object.Format,
	rawReader object.Reader,
	overlay *memOverlayReader,
	sharedCache *RenameCache,
	suppliedBases []object.Commit,
	hasSuppliedBases bool,
	h1, h2 object.Commit,
	opts CommitMergeOptions,
	contentOpts mergetext.Options,
	subtreePrefix string,
	depth int,
) (CommitMergeResult, error) {
	if err := ctx.Err(); err != nil {
		return CommitMergeResult{}, err
	}

	var discovered []object.Commit
	var foldOrder []object.Commit
	var shallow bool
	var promisedCuts []revision.PromisedCut

	if hasSuppliedBases {
		discovered = slices.Clone(suppliedBases)
		foldOrder = slices.Clone(suppliedBases)
		slices.Reverse(foldOrder)
	} else {
		mbRes, err := revision.MergeBases(ctx, h1, h2)
		if err != nil {
			return CommitMergeResult{}, err
		}
		discovered = slices.Clone(mbRes.Bases)
		foldOrder = slices.Clone(mbRes.Bases)
		slices.Reverse(foldOrder)
		shallow = mbRes.Shallow
		promisedCuts = slices.Clone(mbRes.PromisedCuts)
	}

	var acc object.Commit
	var ancestorName string
	if len(foldOrder) == 0 {
		if depth == 0 && opts.Tree.BaseLabel != "" {
			ancestorName = opts.Tree.BaseLabel
		} else {
			ancestorName = "empty tree"
		}
	} else {
		acc = foldOrder[0]
		if len(foldOrder) > 1 {
			if depth == 0 && opts.Tree.BaseLabel != "" {
				ancestorName = opts.Tree.BaseLabel
			} else {
				ancestorName = "merged common ancestors"
			}
		} else if depth == 0 && opts.Tree.BaseLabel != "" {
			ancestorName = opts.Tree.BaseLabel
		} else {
			ancestorName = formatSoleBaseLabel(acc.ID(), opts)
		}
	}

	var innerProv []InnerStepProvenance
	for i := 1; i < len(foldOrder); i++ {
		nextBase := foldOrder[i]
		prev := acc

		innerRes, err := mergeCommitsRecursive(
			ctx,
			format,
			rawReader,
			overlay,
			sharedCache,
			nil,
			false,
			prev,
			nextBase,
			opts,
			contentOpts,
			"", // subtree shift applies to the outer merge, not inner base folds
			depth+1,
		)
		if err != nil {
			return CommitMergeResult{}, err
		}
		if innerRes.Shallow {
			shallow = true
		}
		promisedCuts = mergePromisedCuts(promisedCuts, innerRes.PromisedCuts)
		innerProv = append(innerProv, innerRes.InnerProvenance...)
		innerProv = append(innerProv, InnerStepProvenance{
			Depth:       depth + 1,
			BaseLabel:   innerRes.BaseLabel,
			Settlements: innerRes.Settlements,
			Notices:     innerRes.Notices,
		})

		vc, err := NewVirtualCommit(ctx, format, innerRes.Tree, prev, nextBase)
		if err != nil {
			return CommitMergeResult{}, err
		}
		acc = vc
	}

	var baseTree object.Tree
	if acc != nil {
		var err error
		baseTree, err = acc.Tree(ctx)
		if err != nil {
			return CommitMergeResult{}, object.AttachSourceErrorID(acc.ID(), err)
		}
		if object.BoundReader(baseTree) == nil && rawReader != nil {
			baseTree = object.BindReader(baseTree, rawReader).(object.Tree)
		}
	}
	oursTree, err := h1.Tree(ctx)
	if err != nil {
		return CommitMergeResult{}, object.AttachSourceErrorID(h1.ID(), err)
	}
	if object.BoundReader(oursTree) == nil && rawReader != nil {
		oursTree = object.BindReader(oursTree, rawReader).(object.Tree)
	}
	theirsTree, err := h2.Tree(ctx)
	if err != nil {
		return CommitMergeResult{}, object.AttachSourceErrorID(h2.ID(), err)
	}
	if object.BoundReader(theirsTree) == nil && rawReader != nil {
		theirsTree = object.BindReader(theirsTree, rawReader).(object.Tree)
	}

	stepOpts := opts.Tree
	stepOpts.Inner = depth > 0
	stepOpts.Depth = depth
	stepOpts.BaseLabel = ancestorName
	if depth > 0 {
		stepOpts.SubtreeAuto = false
		stepOpts.SubtreePrefix = ""
	}
	stepOpts.RenameCache = sharedCache

	treeRes, err := runORTNonRecursive(
		ctx,
		format,
		overlay,
		baseTree,
		oursTree,
		theirsTree,
		stepOpts,
		contentOpts,
		subtreePrefix,
	)
	if err != nil {
		return CommitMergeResult{}, err
	}

	return CommitMergeResult{
		TreeResult:      treeRes,
		BaseLabel:       ancestorName,
		Bases:           discovered,
		Shallow:         shallow,
		PromisedCuts:    promisedCuts,
		InnerProvenance: innerProv,
	}, nil
}

func mergePromisedCuts(a, b []revision.PromisedCut) []revision.PromisedCut {
	if len(b) == 0 {
		return a
	}
	if len(a) == 0 {
		return slices.Clone(b)
	}
	byID := make(map[object.ID]revision.PromisedCut, len(a)+len(b))
	for _, c := range a {
		byID[c.ID] = c
	}
	for _, c := range b {
		if prev, exists := byID[c.ID]; exists {
			prev.Started = prev.Started || c.Started
			prev.Excluded = prev.Excluded || c.Excluded
			byID[c.ID] = prev
		} else {
			byID[c.ID] = c
		}
	}
	ids := make([]object.ID, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	out := make([]revision.PromisedCut, len(ids))
	for i, id := range ids {
		out[i] = byID[id]
	}
	return out
}
