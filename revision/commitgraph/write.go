package commitgraph

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

// SelectionMode controls how input commits are selected for commit-graph writing.
type SelectionMode uint8

const (
	// SelectAllHeld selects all commit objects held by the source's [object.Scanner]
	// and closes them under parent reachability, preserving scan/pack order for
	// [WriteOptions.MaxNewFilters].
	SelectAllHeld SelectionMode = 0
	// SelectCommits selects the explicitly supplied [WriteOptions.Commits]
	// (peeling tag objects to commits) and closes them under parent reachability.
	SelectCommits SelectionMode = 1
	// SelectReachable selects commits reachable from supplied reference target IDs
	// in [WriteOptions.Commits] (peeling tags to commits and ignoring non-commit
	// targets) and closes them under parent reachability.
	SelectReachable SelectionMode = 2
	// SelectPackCommits selects commits supplied in pack order in
	// [WriteOptions.Commits], closing them under parent reachability and ordering
	// new Bloom filter computation by input pack order.
	SelectPackCommits SelectionMode = 3
)

// Valid reports whether m is a defined [SelectionMode].
func (m SelectionMode) Valid() bool {
	return m <= SelectPackCommits
}

// String returns the human-readable name of m.
func (m SelectionMode) String() string {
	switch m {
	case SelectAllHeld:
		return "all-held"
	case SelectCommits:
		return "commits"
	case SelectReachable:
		return "reachable"
	case SelectPackCommits:
		return "packs"
	default:
		return fmt.Sprintf("SelectionMode(%d)", m)
	}
}

// SplitMode selects single-file vs. split-chain writing and layer merging.
type SplitMode uint8

const (
	// SplitNone writes a single standalone commit-graph file.
	SplitNone SplitMode = 0
	// SplitMerge writes a split chain layer and merges preceding local layers
	// according to SizeMultiple and MaxCommits.
	SplitMerge SplitMode = 1
	// SplitNoMerge writes a new tip layer onto all existing layers without merging.
	SplitNoMerge SplitMode = 2
	// SplitReplace merges all local layers into a single layer, stopping at the
	// first non-local alternate layer.
	SplitReplace SplitMode = 3
)

// Valid reports whether m is a defined [SplitMode].
func (m SplitMode) Valid() bool {
	return m <= SplitReplace
}

// String returns the human-readable name of m.
func (m SplitMode) String() string {
	switch m {
	case SplitNone:
		return "none"
	case SplitMerge:
		return "merge"
	case SplitNoMerge:
		return "no-merge"
	case SplitReplace:
		return "replace"
	default:
		return fmt.Sprintf("SplitMode(%d)", m)
	}
}

// SplitLayerInfo summarizes an existing split chain layer for [PlanSplit].
type SplitLayerInfo struct {
	NumCommits uint32
	Local      bool
}

// SplitPlan describes which existing chain layers are retained as bases and
// which trailing local layers are merged into the new tip layer.
type SplitPlan struct {
	RetainedCount int
	MergedIndices []int
}

// PlanSplit computes the split-chain base retention and local-layer merge plan
// for existing layers (in oldest-base-first order) and pendingCommits in the
// new tip layer.
func PlanSplit(
	layers []SplitLayerInfo,
	pendingCommits uint32,
	mode SplitMode,
	sizeMultiple int,
	maxCommits int,
) (SplitPlan, error) {
	if !mode.Valid() || mode == SplitNone {
		return SplitPlan{}, &InvalidOptionsError{
			Option: "Split",
			Value:  fmt.Sprintf("%d", mode),
			Reason: "split mode must be merge, no-merge, or replace",
		}
	}
	if sizeMultiple < 0 {
		return SplitPlan{}, &InvalidOptionsError{
			Option: "SizeMultiple",
			Value:  fmt.Sprintf("%d", sizeMultiple),
			Reason: "size multiple must be non-negative",
		}
	}
	if maxCommits < 0 {
		return SplitPlan{}, &InvalidOptionsError{
			Option: "MaxCommits",
			Value:  fmt.Sprintf("%d", maxCommits),
			Reason: "max commits must be non-negative",
		}
	}

	switch mode {
	case SplitNoMerge:
		return SplitPlan{RetainedCount: len(layers)}, nil

	case SplitReplace:
		retained := len(layers)
		for retained > 0 && layers[retained-1].Local {
			retained--
		}
		var merged []int
		for i := retained; i < len(layers); i++ {
			merged = append(merged, i)
		}
		return SplitPlan{RetainedCount: retained, MergedIndices: merged}, nil

	default: // SplitMerge
		mult := uint64(2)
		if sizeMultiple > 0 {
			mult = uint64(sizeMultiple)
		}
		maxC := uint64(maxCommits)
		pending := uint64(pendingCommits)
		retained := len(layers)

		for retained > 0 {
			top := layers[retained-1]
			if !top.Local {
				break
			}
			// Merge while baseCommits <= mult * pending OR (maxCommits > 0 && pending > maxCommits).
			var withinMultiple bool
			if pending > 0 && mult > math.MaxUint64/pending {
				withinMultiple = true
			} else {
				withinMultiple = uint64(top.NumCommits) <= mult*pending
			}
			exceedsMax := maxC > 0 && pending > maxC
			if !withinMultiple && !exceedsMax {
				break
			}
			if pending > math.MaxUint64-uint64(top.NumCommits) {
				return SplitPlan{}, &UnrepresentableGraphError{
					Limit:  "commit_count",
					Value:  math.MaxUint64,
					Max:    uint64(MaxCommitCount) - 1,
					Reason: "merged commit count overflows uint64",
				}
			}
			pending += uint64(top.NumCommits)
			retained--
		}

		var merged []int
		for i := retained; i < len(layers); i++ {
			merged = append(merged, i)
		}
		return SplitPlan{RetainedCount: retained, MergedIndices: merged}, nil
	}
}

// WriteOptions configures pure commit-graph construction in [Build] and [BuildSplit].
type WriteOptions struct {
	Format                object.Format
	Selection             SelectionMode
	Commits               []object.ID
	Append                bool
	OrderByInput          bool
	Shallow               shallow.Source
	Split                 SplitMode
	SizeMultiple          int
	MaxCommits            int
	ChangedPaths          ChangedPathsMode
	BloomHashVersion      BloomHashVersion
	BloomNumHashes        uint32
	BloomBitsPerEntry     uint32
	MaxNewFilters         int
	DisableGenerationData bool
	Location              string
}

// DefaultWriteOptions returns [WriteOptions] with standard defaults:
// [SelectAllHeld], [SplitNone], SizeMultiple 2, MaxCommits 0,
// [ChangedPathsInherit], [BloomVersionInherit], and unlimited MaxNewFilters (-1).
func DefaultWriteOptions() WriteOptions {
	return WriteOptions{
		Selection:        SelectAllHeld,
		Split:            SplitNone,
		SizeMultiple:     2,
		MaxCommits:       0,
		ChangedPaths:     ChangedPathsInherit,
		BloomHashVersion: BloomVersionInherit,
		MaxNewFilters:    -1,
	}
}

// BuildResult holds the output of a standalone [Build] invocation.
type BuildResult struct {
	NoOp           bool
	ShallowNoOp    bool
	EmptyNoOp      bool
	File           *File
	Bytes          []byte
	CoveredCommits []object.ID
}

// SplitBuildResult holds the output of a split-chain [BuildSplit] invocation.
type SplitBuildResult struct {
	NoOp              bool
	ShallowNoOp       bool
	EmptyNoOp         bool
	Chain             *Chain
	RetainedBases     []LayerInput
	MergedLocalLayers []LayerInput
	NewLayer          *File
	NewLayerBytes     []byte
	ChainBytes        []byte
	CoveredCommits    []object.ID
}

func preflightWriteInputs(
	ctx context.Context,
	source object.Reader,
	opts WriteOptions,
	requireSplit bool,
) (object.Format, error) {
	if ctx == nil {
		panic("commitgraph: nil context.Context is misuse")
	}
	subject := "commitgraph.Build"
	if requireSplit {
		subject = "commitgraph.BuildSplit"
	}
	if source == nil {
		return object.FormatUnset, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    subject,
		}
	}
	if opts.Selection == SelectAllHeld && len(opts.Commits) == 0 {
		authReader := UnwrapAuthoritativeReader(source)
		if _, ok := object.UnwrapAs[object.Scanner](authReader); !ok {
			if _, okOrig := object.UnwrapAs[object.Scanner](source); !okOrig {
				return object.FormatUnset, &object.CapabilityUnavailableError{
					Capability: "object.Scanner",
					Subject:    subject,
				}
			}
		}
	}

	// Validate options before ID checks or context cancellation.
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Format",
			Value:  fmt.Sprintf("%d", opts.Format),
			Reason: "unknown object hash format",
		}
	}
	if !opts.Selection.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Selection",
			Value:  fmt.Sprintf("%d", opts.Selection),
			Reason: "unknown commit selection mode",
		}
	}
	if opts.Selection == SelectAllHeld && len(opts.Commits) > 0 {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Commits",
			Reason: "explicit commit IDs require SelectCommits, SelectReachable, or SelectPackCommits",
		}
	}
	if !opts.Split.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Split",
			Value:  fmt.Sprintf("%d", opts.Split),
			Reason: "unknown split mode",
		}
	}
	if !requireSplit && opts.Split != SplitNone {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Split",
			Value:  fmt.Sprintf("%d", opts.Split),
			Reason: "Build requires SplitNone; use BuildSplit for split modes",
		}
	}
	if requireSplit && opts.Split == SplitNone {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Split",
			Value:  fmt.Sprintf("%d", opts.Split),
			Reason: "BuildSplit requires SplitMerge, SplitNoMerge, or SplitReplace",
		}
	}
	if opts.SizeMultiple < 0 {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "SizeMultiple",
			Value:  fmt.Sprintf("%d", opts.SizeMultiple),
			Reason: "size multiple must be non-negative",
		}
	}
	if opts.MaxCommits < 0 {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "MaxCommits",
			Value:  fmt.Sprintf("%d", opts.MaxCommits),
			Reason: "max commits must be non-negative",
		}
	}
	if !opts.ChangedPaths.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "ChangedPaths",
			Value:  fmt.Sprintf("%d", opts.ChangedPaths),
			Reason: "unknown changed-paths mode",
		}
	}
	if !opts.BloomHashVersion.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "BloomHashVersion",
			Value:  fmt.Sprintf("%d", opts.BloomHashVersion),
			Reason: "Bloom hash version must be inherit (0), 1, or 2",
		}
	}

	var srcFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](source); ok {
		srcFmt = f.Format()
	}
	if srcFmt.Valid() && opts.Format.Valid() && srcFmt != opts.Format {
		return object.FormatUnset, &object.FormatMismatchError{
			Expected: srcFmt,
			Actual:   opts.Format,
		}
	}
	format := srcFmt
	if !format.Valid() {
		format = opts.Format
	}
	if !format.Valid() {
		return object.FormatUnset, &object.InvalidIDError{Format: format}
	}

	// Check wrong-format IDs before absent/null IDs, then context cancellation.
	if err := validateBoundaryIDs(format, opts.Commits); err != nil {
		return object.FormatUnset, err
	}
	if err := ctx.Err(); err != nil {
		return object.FormatUnset, err
	}
	return format, nil
}

func hasNonEmptyShallowBoundary(
	ctx context.Context,
	format object.Format,
	source object.Reader,
	explicit shallow.Source,
) (bool, error) {
	b, err := shallow.ResolveBoundary(ctx, format, explicit, source)
	if err != nil {
		return false, err
	}
	return len(b) > 0, nil
}

type parsedCommitNode struct {
	id               object.ID
	commit           object.Commit
	tree             object.Tree
	treeID           object.ID
	parents          []object.ID
	committerSeconds int64
	inputOrder       int
	topoLevel        uint32
	correctedDate    uint64
}

func loadCommitNode(ctx context.Context, authSource object.Reader, id object.ID, inputOrder int) (*parsedCommitNode, error) {
	obj, err := authSource.Object(ctx, id)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if obj.Kind() != object.KindCommit {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       id,
			Expected: object.KindCommit,
			Actual:   obj.Kind(),
		}
	}
	c := obj.(object.Commit)
	tr, err := c.Tree(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	ps, err := c.Parents(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	ident, err := c.Committer(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	pids := make([]object.ID, len(ps))
	for i, p := range ps {
		pids[i] = p.ID()
	}
	return &parsedCommitNode{
		id:               id,
		commit:           object.BindReader(c, authSource).(object.Commit),
		tree:             object.BindReader(tr, authSource).(object.Tree),
		treeID:           tr.ID(),
		parents:          pids,
		committerSeconds: ident.When.Seconds,
		inputOrder:       inputOrder,
	}, nil
}

func collectSeedCommits(
	ctx context.Context,
	authSource object.Reader,
	opts WriteOptions,
	newestExistingLayer *File,
) (seeds []object.ID, inputPos map[object.ID]int, orderByInput bool, err error) {
	inputPos = make(map[object.ID]int)
	seen := make(map[object.ID]bool)
	nextOrder := 0
	recordSeed := func(id object.ID) {
		if _, hasOrder := inputPos[id]; !hasOrder {
			inputPos[id] = nextOrder
			nextOrder++
		}
		if !seen[id] {
			seen[id] = true
			seeds = append(seeds, id)
		}
	}

	// append adds every commit recorded in the existing graph's newest layer (that
	// still exists in source) before closing.
	if opts.Append && newestExistingLayer != nil {
		checker, hasChecker := object.UnwrapAs[object.Checker](authSource)
		for i := uint32(0); i < newestExistingLayer.NumCommits(); i++ {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
			cid, err := newestExistingLayer.CommitID(i)
			if err != nil {
				return nil, nil, false, err
			}
			if hasChecker {
				held, err := checker.Has(ctx, cid)
				if err != nil {
					return nil, nil, false, err
				}
				if !held {
					continue
				}
			} else {
				obj, err := authSource.Object(ctx, cid)
				if err != nil || obj.Kind() != object.KindCommit {
					continue
				}
			}
			recordSeed(cid)
		}
	}

	switch opts.Selection {
	case SelectAllHeld:
		orderByInput = true
		sc, ok := object.UnwrapAs[object.Scanner](authSource)
		if !ok {
			return nil, nil, false, &object.CapabilityUnavailableError{
				Capability: "object.Scanner",
				Subject:    "commitgraph.Build",
			}
		}
		err := sc.Each(ctx, func(id object.ID) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			obj, err := authSource.Object(ctx, id)
			if err != nil {
				return err
			}
			if obj.Kind() == object.KindCommit {
				recordSeed(id)
			}
			return nil
		})
		if err != nil {
			return nil, nil, false, err
		}

	case SelectPackCommits:
		orderByInput = true
		for _, id := range opts.Commits {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
			obj, err := authSource.Object(ctx, id)
			if err != nil {
				return nil, nil, false, object.AttachSourceErrorID(id, err)
			}
			if obj.Kind() == object.KindCommit {
				recordSeed(id)
			}
		}

	case SelectCommits:
		orderByInput = opts.OrderByInput
		for _, id := range opts.Commits {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
			obj, err := authSource.Object(ctx, id)
			if err != nil {
				return nil, nil, false, object.AttachSourceErrorID(id, err)
			}
			bound := object.BindReader(obj, authSource)
			if bound.Kind() == object.KindTag {
				peeled, pErr := revision.PeelNonTag(ctx, bound)
				if pErr != nil {
					return nil, nil, false, pErr
				}
				bound = peeled
			}
			if bound.Kind() == object.KindCommit {
				recordSeed(bound.ID())
			}
		}

	case SelectReachable:
		orderByInput = opts.OrderByInput
		for _, id := range opts.Commits {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
			obj, err := authSource.Object(ctx, id)
			if err != nil {
				return nil, nil, false, object.AttachSourceErrorID(id, err)
			}
			bound := object.BindReader(obj, authSource)
			if bound.Kind() == object.KindTag {
				peeled, pErr := revision.PeelNonTag(ctx, bound)
				if pErr != nil {
					return nil, nil, false, pErr
				}
				bound = peeled
			}
			if bound.Kind() == object.KindCommit {
				recordSeed(bound.ID())
			}
		}
	}

	return seeds, inputPos, orderByInput, nil
}

// Build constructs and encodes a standalone single-file commit-graph v1 layer
// from source, optionally inheriting Bloom settings, reusable filters, and
// [WriteOptions.Append] tip commits from existing (which may be nil).
func Build(
	ctx context.Context,
	source object.Reader,
	existing Source,
	opts WriteOptions,
) (BuildResult, error) {
	format, err := preflightWriteInputs(ctx, source, opts, false)
	if err != nil {
		return BuildResult{}, err
	}

	isShallow, err := hasNonEmptyShallowBoundary(ctx, format, source, opts.Shallow)
	if err != nil {
		return BuildResult{}, err
	}
	if isShallow {
		return BuildResult{NoOp: true, ShallowNoOp: true}, nil
	}

	var existingGraph Graph
	var newestLayer *File
	var existingBloomPtr *BloomSettings
	if existing != nil {
		g, gErr := existing.CommitGraph(ctx)
		if gErr != nil {
			return BuildResult{}, gErr
		}
		if g != nil && g.Format() == format {
			existingGraph = g
			if layers := g.Layers(); len(layers) > 0 {
				newestLayer = layers[len(layers)-1]
			}
			if bs, ok := g.BloomSettings(); ok {
				existingBloomPtr = &bs
			}
		}
	}

	bloomEnabled, bloomSettings, err := ResolveBloomWriteSettings(
		opts.ChangedPaths,
		opts.BloomHashVersion,
		opts.BloomNumHashes,
		opts.BloomBitsPerEntry,
		existingBloomPtr,
	)
	if err != nil {
		return BuildResult{}, err
	}

	authSource := UnwrapAuthoritativeReader(source)
	seeds, inputPos, orderByInput, err := collectSeedCommits(ctx, authSource, opts, newestLayer)
	if err != nil {
		return BuildResult{}, err
	}
	if len(seeds) == 0 {
		return BuildResult{NoOp: true, EmptyNoOp: true}, nil
	}

	nodesByID := make(map[object.ID]*parsedCommitNode, len(seeds))
	queue := slices.Clone(seeds)
	nextOrder := len(inputPos)
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return BuildResult{}, err
		}
		cid := queue[0]
		queue = queue[1:]
		if _, loaded := nodesByID[cid]; loaded {
			continue
		}
		ord, hasOrd := inputPos[cid]
		if !hasOrd {
			ord = nextOrder
			inputPos[cid] = ord
			nextOrder++
		}
		node, err := loadCommitNode(ctx, authSource, cid, ord)
		if err != nil {
			return BuildResult{}, err
		}
		nodesByID[cid] = node
		for _, pid := range node.parents {
			if _, loaded := nodesByID[pid]; !loaded {
				queue = append(queue, pid)
			}
		}
	}

	if uint64(len(nodesByID)) >= uint64(MaxCommitCount) {
		return BuildResult{}, &UnrepresentableGraphError{
			Limit:  "commit_count",
			Value:  uint64(len(nodesByID)),
			Max:    uint64(MaxCommitCount) - 1,
			Reason: fmt.Sprintf("commit count %d reaches format limit %d", len(nodesByID), MaxCommitCount),
		}
	}

	sortedNodes := sortedCommitNodes(nodesByID)
	writeGenData := !opts.DisableGenerationData

	if err := validateTimesCyclesAndComputeGenerations(sortedNodes, nodesByID, nil, true, writeGenData); err != nil {
		return BuildResult{}, err
	}

	var bloomByCommit map[object.ID][]byte
	reusedFromExisting := false
	if bloomEnabled {
		bloomByCommit, reusedFromExisting, err = computeLayerBloomFilters(
			ctx,
			authSource,
			sortedNodes,
			nodesByID,
			existingGraph,
			bloomSettings,
			opts.MaxNewFilters,
			orderByInput,
			writeGenData,
		)
		if err != nil {
			return BuildResult{}, err
		}
	}

	encoded, err := encodeLayerBytes(format, sortedNodes, nil, writeGenData, bloomEnabled, bloomSettings, bloomByCommit)
	if err != nil {
		return BuildResult{}, err
	}
	f, err := OpenFileAt(format, encoded, opts.Location)
	if err != nil {
		return BuildResult{}, err
	}
	if root, hasOv, rErr := inspectReaderProvenanceRoot(ctx, format, authSource); rErr == nil && !hasOv && root != nil {
		if !reusedFromExisting || allGraphLayersVerifiedForReader(existingGraph, root) {
			f.markVerifiedForReader(root)
		}
	}

	covered := make([]object.ID, len(sortedNodes))
	for i, n := range sortedNodes {
		covered[i] = n.id
	}
	return BuildResult{
		File:           f,
		Bytes:          encoded,
		CoveredCommits: covered,
	}, nil
}

// BuildSplit plans and constructs a split commit-graph update over existing
// layers (in oldest-base-first order), applying split base retention, local
// layer merging (stopping at non-local alternate layers), generation-v2 chain
// propagation, and changed-path Bloom inheritance/reuse.
func BuildSplit(
	ctx context.Context,
	source object.Reader,
	existing []LayerInput,
	opts WriteOptions,
) (SplitBuildResult, error) {
	format, err := preflightWriteInputs(ctx, source, opts, true)
	if err != nil {
		return SplitBuildResult{}, err
	}

	isShallow, err := hasNonEmptyShallowBoundary(ctx, format, source, opts.Shallow)
	if err != nil {
		return SplitBuildResult{}, err
	}
	if isShallow {
		return SplitBuildResult{NoOp: true, ShallowNoOp: true}, nil
	}

	var existingChain *Chain
	var newestLayer *File
	var existingBloomPtr *BloomSettings
	if len(existing) > 0 {
		existingChain, err = OpenChain(format, existing)
		if err != nil {
			return SplitBuildResult{}, err
		}
		newestLayer = existing[len(existing)-1].File
		if bs, ok := existingChain.BloomSettings(); ok {
			existingBloomPtr = &bs
		}
	}

	bloomEnabled, bloomSettings, err := ResolveBloomWriteSettings(
		opts.ChangedPaths,
		opts.BloomHashVersion,
		opts.BloomNumHashes,
		opts.BloomBitsPerEntry,
		existingBloomPtr,
	)
	if err != nil {
		return SplitBuildResult{}, err
	}

	authSource := UnwrapAuthoritativeReader(source)
	seeds, inputPos, orderByInput, err := collectSeedCommits(ctx, authSource, opts, newestLayer)
	if err != nil {
		return SplitBuildResult{}, err
	}

	// Expand reachable commits. Under SplitMerge / SplitNoMerge, stop expanding
	// at commits already present in existingChain; under SplitReplace, expand the
	// full closure so all local layers can be replaced.
	nodesByID := make(map[object.ID]*parsedCommitNode, len(seeds))
	queue := slices.Clone(seeds)
	nextOrder := len(inputPos)
	expandThroughExisting := opts.Split == SplitReplace || existingChain == nil

	var initialPending []object.ID
	seenInitial := make(map[object.ID]bool)
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return SplitBuildResult{}, err
		}
		cid := queue[0]
		queue = queue[1:]
		if seenInitial[cid] {
			continue
		}
		seenInitial[cid] = true

		inExisting := false
		if existingChain != nil {
			_, inExisting = existingChain.Lookup(cid)
		}
		if inExisting && !expandThroughExisting {
			continue
		}

		ord, hasOrd := inputPos[cid]
		if !hasOrd {
			ord = nextOrder
			inputPos[cid] = ord
			nextOrder++
		}
		node, err := loadCommitNode(ctx, authSource, cid, ord)
		if err != nil {
			return SplitBuildResult{}, err
		}
		nodesByID[cid] = node
		initialPending = append(initialPending, cid)
		for _, pid := range node.parents {
			if !seenInitial[pid] {
				queue = append(queue, pid)
			}
		}
	}

	if len(initialPending) == 0 && opts.Split != SplitReplace {
		if len(existing) == 0 {
			return SplitBuildResult{NoOp: true, EmptyNoOp: true}, nil
		}
		chainBytes, err := FormatChainFile(format, existingChain.Checksums())
		if err != nil {
			return SplitBuildResult{}, err
		}
		return SplitBuildResult{
			NoOp:          true,
			Chain:         existingChain,
			RetainedBases: slices.Clone(existing),
			ChainBytes:    chainBytes,
		}, nil
	}
	if len(initialPending) == 0 && len(existing) == 0 {
		return SplitBuildResult{NoOp: true, EmptyNoOp: true}, nil
	}

	layerSizes := make([]SplitLayerInfo, len(existing))
	for i, li := range existing {
		layerSizes[i] = SplitLayerInfo{
			NumCommits: li.File.NumCommits(),
			Local:      li.Local,
		}
	}
	plan, err := PlanSplit(layerSizes, uint32(len(initialPending)), opts.Split, opts.SizeMultiple, opts.MaxCommits)
	if err != nil {
		return SplitBuildResult{}, err
	}

	retainedInputs := slices.Clone(existing[:plan.RetainedCount])
	mergedInputs := slices.Clone(existing[plan.RetainedCount:])

	var retainedChain *Chain
	if len(retainedInputs) > 0 {
		retainedChain, err = OpenChain(format, retainedInputs)
		if err != nil {
			return SplitBuildResult{}, err
		}
	}

	// Under SplitMerge (or SplitNoMerge, where mergedInputs is empty), fold still-held
	// commits from merged local layers into the pending tip set, and omit any
	// commits already covered by retainedChain.
	checker, hasChecker := object.UnwrapAs[object.Checker](authSource)
	if opts.Split != SplitReplace {
		for i := len(mergedInputs) - 1; i >= 0; i-- {
			mf := mergedInputs[i].File
			for pos := uint32(0); pos < mf.NumCommits(); pos++ {
				if err := ctx.Err(); err != nil {
					return SplitBuildResult{}, err
				}
				cid, err := mf.CommitID(pos)
				if err != nil {
					return SplitBuildResult{}, err
				}
				if retainedChain != nil {
					if _, inRetained := retainedChain.Lookup(cid); inRetained {
						continue
					}
				}
				if _, already := nodesByID[cid]; already {
					continue
				}
				if hasChecker {
					held, err := checker.Has(ctx, cid)
					if err != nil {
						return SplitBuildResult{}, err
					}
					if !held {
						continue
					}
				}
				ord, hasOrd := inputPos[cid]
				if !hasOrd {
					ord = nextOrder
					inputPos[cid] = ord
					nextOrder++
				}
				node, err := loadCommitNode(ctx, authSource, cid, ord)
				if err != nil {
					if !hasChecker {
						continue
					}
					return SplitBuildResult{}, err
				}
				nodesByID[cid] = node
			}
		}
	}

	// Ensure full parent closure above retainedChain (in case SplitReplace omitted
	// retained alternate bases or merged commits reference unvisited local parents).
	closureQueue := make([]object.ID, 0, len(nodesByID))
	for cid := range nodesByID {
		if retainedChain != nil {
			if _, inRetained := retainedChain.Lookup(cid); inRetained {
				delete(nodesByID, cid)
				continue
			}
		}
		closureQueue = append(closureQueue, cid)
	}
	object.SortIDs(closureQueue)
	for len(closureQueue) > 0 {
		if err := ctx.Err(); err != nil {
			return SplitBuildResult{}, err
		}
		cid := closureQueue[0]
		closureQueue = closureQueue[1:]
		node := nodesByID[cid]
		for _, pid := range node.parents {
			if retainedChain != nil {
				if _, inRetained := retainedChain.Lookup(pid); inRetained {
					continue
				}
			}
			if _, loaded := nodesByID[pid]; loaded {
				continue
			}
			ord, hasOrd := inputPos[pid]
			if !hasOrd {
				ord = nextOrder
				inputPos[pid] = ord
				nextOrder++
			}
			pNode, err := loadCommitNode(ctx, authSource, pid, ord)
			if err != nil {
				return SplitBuildResult{}, err
			}
			nodesByID[pid] = pNode
			closureQueue = append(closureQueue, pid)
		}
	}

	if len(nodesByID) == 0 && len(retainedInputs) == 0 {
		return SplitBuildResult{NoOp: true, EmptyNoOp: true}, nil
	}
	if len(nodesByID) == 0 && len(mergedInputs) == 0 {
		chainBytes, err := FormatChainFile(format, retainedChain.Checksums())
		if err != nil {
			return SplitBuildResult{}, err
		}
		return SplitBuildResult{
			NoOp:          true,
			Chain:         retainedChain,
			RetainedBases: retainedInputs,
			ChainBytes:    chainBytes,
		}, nil
	}
	if len(retainedInputs)+1 > maxChainLayers {
		return SplitBuildResult{}, &UnrepresentableGraphError{
			Limit:  "base_graph_count",
			Value:  uint64(len(retainedInputs)),
			Max:    maxChainLayers - 1,
			Reason: fmt.Sprintf("split chain would exceed %d layers", maxChainLayers),
		}
	}

	var baseCommits uint32
	if retainedChain != nil {
		baseCommits = retainedChain.NumCommits()
	}
	totalCommits := uint64(baseCommits) + uint64(len(nodesByID))
	if totalCommits >= uint64(MaxCommitCount) {
		return SplitBuildResult{}, &UnrepresentableGraphError{
			Limit:  "commit_count",
			Value:  totalCommits,
			Max:    uint64(MaxCommitCount) - 1,
			Reason: fmt.Sprintf("total chain commit count %d reaches format limit %d", totalCommits, MaxCommitCount),
		}
	}

	// write generation-v2 data when there is no retained base or when the retained
	// tip base has generation-v2 data present.
	writeGenData := !opts.DisableGenerationData
	if len(retainedInputs) > 0 {
		tipRetained := retainedInputs[len(retainedInputs)-1].File
		if !tipRetained.HasGenerationData() {
			writeGenData = false
		}
	}
	trustBaseGenV2 := retainedChain != nil && retainedChain.UsesCorrectedDates()

	// If retained bases have mixed generations (e.g. v1 base + v2 middle + new v2 tip),
	// load base commits as needed so corrected dates can be computed accurately.
	extraAncestors := make(map[object.ID]*parsedCommitNode)
	if writeGenData && retainedChain != nil && !trustBaseGenV2 {
		if err := loadRetainedAncestors(ctx, authSource, nodesByID, extraAncestors); err != nil {
			return SplitBuildResult{}, err
		}
	}

	sortedNodes := sortedCommitNodes(nodesByID)
	allNodesForGen := make(map[object.ID]*parsedCommitNode, len(nodesByID)+len(extraAncestors))
	for k, v := range extraAncestors {
		allNodesForGen[k] = v
	}
	for k, v := range nodesByID {
		allNodesForGen[k] = v
	}

	if err := validateTimesCyclesAndComputeGenerations(sortedNodes, allNodesForGen, retainedChain, trustBaseGenV2, writeGenData); err != nil {
		return SplitBuildResult{}, err
	}

	var existingSource Graph
	if existingChain != nil {
		existingSource = existingChain
	}
	var bloomByCommit map[object.ID][]byte
	reusedFromExisting := false
	if bloomEnabled {
		bloomByCommit, reusedFromExisting, err = computeLayerBloomFilters(
			ctx,
			authSource,
			sortedNodes,
			allNodesForGen,
			existingSource,
			bloomSettings,
			opts.MaxNewFilters,
			orderByInput,
			writeGenData,
		)
		if err != nil {
			return SplitBuildResult{}, err
		}
	}

	newLayerBytes, err := encodeLayerBytes(format, sortedNodes, retainedChain, writeGenData, bloomEnabled, bloomSettings, bloomByCommit)
	if err != nil {
		return SplitBuildResult{}, err
	}
	newLayerFile, err := OpenFileAt(format, newLayerBytes, opts.Location)
	if err != nil {
		return SplitBuildResult{}, err
	}

	finalInputs := make([]LayerInput, 0, len(retainedInputs)+1)
	finalInputs = append(finalInputs, retainedInputs...)
	finalInputs = append(finalInputs, LayerInput{
		File:     newLayerFile,
		Location: opts.Location,
		Local:    true,
	})
	finalChain, err := OpenChain(format, finalInputs)
	if err != nil {
		return SplitBuildResult{}, err
	}
	if root, hasOv, rErr := inspectReaderProvenanceRoot(ctx, format, authSource); rErr == nil && !hasOv && root != nil {
		reuseOK := !reusedFromExisting || allGraphLayersVerifiedForReader(existingSource, root)
		basesOK := true
		for _, rb := range retainedInputs {
			if !isGraphProvenanceVerified(rb.File, root) {
				basesOK = false
				break
			}
		}
		if reuseOK && basesOK {
			newLayerFile.markVerifiedForReader(root)
			finalChain.markVerifiedForReader(root)
		}
	}

	chainBytes, err := FormatChainFile(format, finalChain.Checksums())
	if err != nil {
		return SplitBuildResult{}, err
	}

	coveredSet := make(map[object.ID]struct{}, finalChain.NumCommits())
	for _, li := range finalInputs {
		for pos := uint32(0); pos < li.File.NumCommits(); pos++ {
			cid, err := li.File.CommitID(pos)
			if err != nil {
				return SplitBuildResult{}, err
			}
			coveredSet[cid] = struct{}{}
		}
	}
	covered := make([]object.ID, 0, len(coveredSet))
	for cid := range coveredSet {
		covered = append(covered, cid)
	}
	object.SortIDs(covered)

	return SplitBuildResult{
		Chain:             finalChain,
		RetainedBases:     retainedInputs,
		MergedLocalLayers: mergedInputs,
		NewLayer:          newLayerFile,
		NewLayerBytes:     newLayerBytes,
		ChainBytes:        chainBytes,
		CoveredCommits:    covered,
	}, nil
}

func loadRetainedAncestors(
	ctx context.Context,
	authSource object.Reader,
	pending map[object.ID]*parsedCommitNode,
	extra map[object.ID]*parsedCommitNode,
) error {
	var queue []object.ID
	for _, n := range pending {
		for _, pid := range n.parents {
			if _, inPending := pending[pid]; !inPending {
				queue = append(queue, pid)
			}
		}
	}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		cid := queue[0]
		queue = queue[1:]
		if _, inPending := pending[cid]; inPending {
			continue
		}
		if _, inExtra := extra[cid]; inExtra {
			continue
		}
		node, err := loadCommitNode(ctx, authSource, cid, 0)
		if err != nil {
			return err
		}
		extra[cid] = node
		for _, pid := range node.parents {
			if _, inPending := pending[pid]; !inPending {
				if _, inExtra := extra[pid]; !inExtra {
					queue = append(queue, pid)
				}
			}
		}
	}
	return nil
}

func sortedCommitNodes(nodesByID map[object.ID]*parsedCommitNode) []*parsedCommitNode {
	out := make([]*parsedCommitNode, 0, len(nodesByID))
	for _, n := range nodesByID {
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b *parsedCommitNode) int {
		return object.CompareID(a.id, b.id)
	})
	return out
}

func validateTimesCyclesAndComputeGenerations(
	sortedLayerNodes []*parsedCommitNode,
	allNodes map[object.ID]*parsedCommitNode,
	retainedChain *Chain,
	trustRetainedCorrDate bool,
	writeGenData bool,
) error {
	// 1. Validate unsigned 34-bit committer time on every commit to be written.
	for _, n := range sortedLayerNodes {
		if n.committerSeconds < 0 || uint64(n.committerSeconds) > MaxCommitterTime {
			return &UnrepresentableGraphError{
				ID:               n.id,
				CommitterTime:    n.committerSeconds,
				HasCommitterTime: true,
				Limit:            "committer_time",
				Max:              MaxCommitterTime,
				Reason:           fmt.Sprintf("committer timestamp %d outside unsigned 34-bit range [0, %d]", n.committerSeconds, MaxCommitterTime),
			}
		}
	}

	// 2. Cycle detection and topological / corrected-date DFS in OIDL order.
	const (
		stateUnvisited uint8 = 0
		stateVisiting  uint8 = 1
		stateVisited   uint8 = 2
	)
	state := make(map[object.ID]uint8, len(allNodes))
	var stack []object.ID

	var compute func(cid object.ID) (topo uint32, corr uint64, err error)
	compute = func(cid object.ID) (uint32, uint64, error) {
		node, inMem := allNodes[cid]
		if !inMem {
			if retainedChain == nil {
				return 0, 0, &object.MissingObjectError{ID: cid}
			}
			pos, ok := retainedChain.Lookup(cid)
			if !ok {
				return 0, 0, &object.MissingObjectError{ID: cid}
			}
			data, err := retainedChain.CommitDataAt(pos)
			if err != nil {
				return 0, 0, err
			}
			return data.TopologicalLevel, data.CorrectedDate, nil
		}

		switch state[cid] {
		case stateVisited:
			return node.topoLevel, node.correctedDate, nil
		case stateVisiting:
			idx := slices.Index(stack, cid)
			cycle := make([]object.ID, 0, len(stack)-idx+1)
			cycle = append(cycle, stack[idx:]...)
			cycle = append(cycle, cid)
			return 0, 0, &UnrepresentableGraphError{
				ID:     cid,
				Limit:  "cycle",
				Cycle:  cycle,
				Reason: "commit graph contains a parent cycle",
			}
		}

		state[cid] = stateVisiting
		stack = append(stack, cid)

		var maxParentTopo uint32
		var baseTime uint64
		if node.committerSeconds > 0 {
			baseTime = uint64(node.committerSeconds)
		}
		maxCorr := max(baseTime, uint64(1))

		for _, pid := range node.parents {
			var pTopo uint32
			var pCorr uint64
			var err error
			if retainedChain != nil {
				if pos, inRet := retainedChain.Lookup(pid); inRet {
					data, dErr := retainedChain.CommitDataAt(pos)
					if dErr != nil {
						return 0, 0, dErr
					}
					pTopo = data.TopologicalLevel
					if trustRetainedCorrDate && data.HasCorrectedDate {
						pCorr = data.CorrectedDate
					} else if writeGenData {
						_, pCorr, err = compute(pid)
						if err != nil {
							return 0, 0, err
						}
					}
					if pTopo == 0 {
						pTopo, _, err = compute(pid)
						if err != nil {
							return 0, 0, err
						}
					}
				} else {
					pTopo, pCorr, err = compute(pid)
					if err != nil {
						return 0, 0, err
					}
				}
			} else {
				pTopo, pCorr, err = compute(pid)
				if err != nil {
					return 0, 0, err
				}
			}

			if pTopo > maxParentTopo {
				maxParentTopo = pTopo
			}
			if writeGenData {
				if pCorr == math.MaxUint64 {
					return 0, 0, &UnrepresentableGraphError{
						ID:     cid,
						Limit:  "corrected_date",
						Value:  pCorr,
						Max:    math.MaxUint64,
						Reason: "corrected committer date overflows uint64",
					}
				}
				if pCorr+1 > maxCorr {
					maxCorr = pCorr + 1
				}
			}
		}

		stack = stack[:len(stack)-1]
		state[cid] = stateVisited

		if len(node.parents) == 0 {
			node.topoLevel = 1
		} else if maxParentTopo >= MaxTopologicalLevel {
			node.topoLevel = MaxTopologicalLevel
		} else {
			node.topoLevel = maxParentTopo + 1
		}
		node.correctedDate = maxCorr
		return node.topoLevel, node.correctedDate, nil
	}

	for _, n := range sortedLayerNodes {
		if _, _, err := compute(n.id); err != nil {
			return err
		}
	}
	return nil
}

func reusableFilterFromExisting(g Graph, id object.ID) ([]byte, BloomSettings, bool) {
	if g == nil {
		return nil, BloomSettings{}, false
	}
	switch src := g.(type) {
	case *File:
		pos, ok := src.Lookup(id)
		if !ok {
			return nil, BloomSettings{}, false
		}
		raw, settings, ok := src.bloomSliceAt(pos)
		if !ok || len(raw) == 0 {
			return nil, BloomSettings{}, false
		}
		return raw, settings, true
	case *Chain:
		return src.reusableBloomForCommit(id)
	default:
		pos, ok := g.Lookup(id)
		if !ok {
			return nil, BloomSettings{}, false
		}
		bf, ok := g.BloomFilterFor(pos)
		if !ok || bf.IsUncomputed() {
			return nil, BloomSettings{}, false
		}
		return bf.Bytes(), bf.Settings(), true
	}
}

type bloomTreeCacheReader struct {
	base  object.Reader
	trees map[object.ID]object.Tree
}

func (r *bloomTreeCacheReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.base); ok {
		return f.Format()
	}
	return object.FormatUnset
}

func (r *bloomTreeCacheReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tr, ok := r.trees[id]; ok {
		return tr, nil
	}
	obj, err := object.ReadObjectBoundTo(ctx, r.base, id, r)
	if err != nil {
		return nil, err
	}
	if obj.Kind() == object.KindTree {
		if tr, ok := obj.(object.Tree); ok {
			r.trees[id] = tr
			return tr, nil
		}
	}
	return obj, nil
}

func computeLayerBloomFilters(
	ctx context.Context,
	authSource object.Reader,
	sortedNodes []*parsedCommitNode,
	allNodes map[object.ID]*parsedCommitNode,
	existingGraph Graph,
	settings BloomSettings,
	maxNewFilters int,
	orderByInput bool,
	writeGenData bool,
) (map[object.ID][]byte, bool, error) {
	ordered := slices.Clone(sortedNodes)
	if orderByInput {
		slices.SortFunc(ordered, func(a, b *parsedCommitNode) int {
			return cmp.Or(cmp.Compare(a.inputOrder, b.inputOrder), object.CompareID(a.id, b.id))
		})
	} else {
		slices.SortFunc(ordered, func(a, b *parsedCommitNode) int {
			var genA, genB uint64
			if writeGenData {
				genA, genB = a.correctedDate, b.correctedDate
			} else {
				genA, genB = uint64(a.topoLevel), uint64(b.topoLevel)
			}
			return cmp.Or(
				cmp.Compare(genA, genB),
				cmp.Compare(a.committerSeconds, b.committerSeconds),
				object.CompareID(a.id, b.id),
			)
		})
	}

	out := make(map[object.ID][]byte, len(sortedNodes))
	highBitMemo := make(map[object.ID]bool)
	treeReader := &bloomTreeCacheReader{
		base:  authSource,
		trees: make(map[object.ID]object.Tree, len(sortedNodes)*2),
	}
	bindBloomTree := func(tr object.Tree) object.Tree {
		if tr == nil {
			return nil
		}
		if cached, ok := treeReader.trees[tr.ID()]; ok {
			return cached
		}
		return object.BindReader(tr, treeReader).(object.Tree)
	}
	computedNew := 0
	reusedAny := false

	resolveFirstParentTree := func(n *parsedCommitNode) (object.Tree, error) {
		if len(n.parents) == 0 {
			return nil, nil
		}
		pid := n.parents[0]
		if pNode, ok := allNodes[pid]; ok {
			return bindBloomTree(pNode.tree), nil
		}
		pObj, err := authSource.Object(ctx, pid)
		if err != nil {
			return nil, object.AttachSourceErrorID(pid, err)
		}
		if pObj.Kind() != object.KindCommit {
			return nil, &object.UnexpectedObjectTypeError{ID: pid, Expected: object.KindCommit, Actual: pObj.Kind()}
		}
		pCommit := object.BindReader(pObj, treeReader).(object.Commit)
		pTree, err := pCommit.Tree(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(pid, err)
		}
		return bindBloomTree(pTree), nil
	}

	for _, n := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		curTree := bindBloomTree(n.tree)
		if raw, oldSettings, ok := reusableFilterFromExisting(existingGraph, n.id); ok &&
			oldSettings.NumHashes == settings.NumHashes &&
			oldSettings.BitsPerEntry == settings.BitsPerEntry {
			if oldSettings.HashVersion == settings.HashVersion {
				out[n.id] = bytes.Clone(raw)
				reusedAny = true
				continue
			}
			// Check whether v1 <-> v2 upgrade reuse is valid (all tree entry names ASCII < 0x80).
			canComputeOrUpgrade := maxNewFilters < 0 || computedNew < maxNewFilters
			if canComputeOrUpgrade {
				hasHighCur, err := treeHasHighBitEntry(ctx, curTree, highBitMemo)
				if err != nil {
					return nil, false, err
				}
				if !hasHighCur {
					pTree, err := resolveFirstParentTree(n)
					if err != nil {
						return nil, false, err
					}
					hasHighParent, err := treeHasHighBitEntry(ctx, pTree, highBitMemo)
					if err != nil {
						return nil, false, err
					}
					if !hasHighParent {
						// Upgraded without counting against MaxNewFilters!
						out[n.id] = bytes.Clone(raw)
						reusedAny = true
						continue
					}
				}
			}
		}

		if maxNewFilters >= 0 && computedNew >= maxNewFilters {
			// Leave filterless (0-byte slice -> equal adjacent BIDX offsets).
			continue
		}

		pTree, err := resolveFirstParentTree(n)
		if err != nil {
			return nil, false, err
		}
		bf, err := ComputeCommitBloomFilter(ctx, curTree, pTree, settings)
		if err != nil {
			return nil, false, err
		}
		out[n.id] = bf.Bytes()
		computedNew++
	}

	return out, reusedAny, nil
}

func encodeLayerBytes(
	format object.Format,
	sortedNodes []*parsedCommitNode,
	retainedChain *Chain,
	writeGenData bool,
	bloomEnabled bool,
	bloomSettings BloomSettings,
	bloomByCommit map[object.ID][]byte,
) ([]byte, error) {
	rawSize := format.RawSize()
	n := len(sortedNodes)

	var baseCommits uint32
	var baseChecksums []object.ID
	if retainedChain != nil {
		baseCommits = retainedChain.NumCommits()
		baseChecksums = retainedChain.Checksums()
	}

	localIndex := make(map[object.ID]uint32, n)
	for i, node := range sortedNodes {
		localIndex[node.id] = uint32(i)
	}

	resolveParentPos := func(childID, parentID object.ID) (uint32, error) {
		var pos uint32
		if localIdx, ok := localIndex[parentID]; ok {
			pos = baseCommits + localIdx
		} else if retainedChain != nil {
			basePos, ok := retainedChain.Lookup(parentID)
			if !ok {
				return 0, &object.MissingObjectError{ID: parentID}
			}
			pos = basePos
		} else {
			return 0, &object.MissingObjectError{ID: parentID}
		}
		if pos > MaxParentPosition {
			return 0, &UnrepresentableGraphError{
				ID:     childID,
				Limit:  "parent_position",
				Value:  uint64(pos),
				Max:    uint64(MaxParentPosition),
				Reason: fmt.Sprintf("parent position 0x%x exceeds maximum 0x%x", pos, MaxParentPosition),
			}
		}
		return pos, nil
	}

	// 1. OIDF (1024 bytes) & OIDL (N * H bytes)
	oidf := make([]byte, oidFanoutBytes)
	oidl := make([]byte, n*rawSize)
	curIdx := 0
	for b := range oidFanoutCount {
		for curIdx < n {
			raw := sortedNodes[curIdx].id.RawBytes()
			if int(raw[0]) != b {
				break
			}
			copy(oidl[curIdx*rawSize:(curIdx+1)*rawSize], raw)
			curIdx++
		}
		binary.BigEndian.PutUint32(oidf[b*4:(b+1)*4], uint32(curIdx))
	}

	// 2. CDAT (N * (H + 16) bytes) & optional EDGE
	rowWidth := rawSize + 16
	cdat := make([]byte, n*rowWidth)
	var edgeWords []uint32

	for i, node := range sortedNodes {
		row := cdat[i*rowWidth : (i+1)*rowWidth]
		copy(row[:rawSize], node.treeID.RawBytes())

		p1Word := ParentNone
		p2Word := ParentNone
		if len(node.parents) >= 1 {
			p1Pos, err := resolveParentPos(node.id, node.parents[0])
			if err != nil {
				return nil, err
			}
			p1Word = p1Pos
		}
		if len(node.parents) == 2 {
			p2Pos, err := resolveParentPos(node.id, node.parents[1])
			if err != nil {
				return nil, err
			}
			p2Word = p2Pos
		} else if len(node.parents) >= 3 {
			if uint64(len(edgeWords)) > uint64(EdgePositionMask) {
				return nil, &UnrepresentableGraphError{
					ID:     node.id,
					Limit:  "extra_edges",
					Value:  uint64(len(edgeWords)),
					Max:    uint64(EdgePositionMask),
					Reason: "extra-edges index overflows 31 bits",
				}
			}
			p2Word = ExtraEdgesMask | uint32(len(edgeWords))
			for j := 1; j < len(node.parents); j++ {
				pjPos, err := resolveParentPos(node.id, node.parents[j])
				if err != nil {
					return nil, err
				}
				if j == len(node.parents)-1 {
					pjPos |= LastEdgeMask
				}
				edgeWords = append(edgeWords, pjPos)
			}
		}

		rawTime := uint64(node.committerSeconds)
		wordA := (node.topoLevel << 2) | uint32((rawTime>>32)&0x3)
		wordT := uint32(rawTime)

		binary.BigEndian.PutUint32(row[rawSize:rawSize+4], p1Word)
		binary.BigEndian.PutUint32(row[rawSize+4:rawSize+8], p2Word)
		binary.BigEndian.PutUint32(row[rawSize+8:rawSize+12], wordA)
		binary.BigEndian.PutUint32(row[rawSize+12:rawSize+16], wordT)
	}

	// 3. Optional GDA2 & GDO2
	var gda2 []byte
	var gdo2 []byte
	if writeGenData {
		gda2 = make([]byte, n*4)
		var overflows []uint64
		for i, node := range sortedNodes {
			offset := node.correctedDate - uint64(node.committerSeconds)
			var gword uint32
			if offset > maxInlineGenerationOffset {
				gword = generationOffsetOverflowBit | uint32(len(overflows))
				overflows = append(overflows, offset)
			} else {
				gword = uint32(offset)
			}
			binary.BigEndian.PutUint32(gda2[i*4:(i+1)*4], gword)
		}
		if len(overflows) > 0 {
			gdo2 = make([]byte, len(overflows)*8)
			for i, ov := range overflows {
				binary.BigEndian.PutUint64(gdo2[i*8:(i+1)*8], ov)
			}
		}
	}

	// 4. Optional EDGE bytes
	var edge []byte
	if len(edgeWords) > 0 {
		edge = make([]byte, len(edgeWords)*4)
		for i, w := range edgeWords {
			binary.BigEndian.PutUint32(edge[i*4:(i+1)*4], w)
		}
	}

	// 5. Optional BIDX & BDAT
	var bidx []byte
	var bdat []byte
	if bloomEnabled {
		bidx = make([]byte, n*4)
		var totalFilterBytes uint64
		for _, node := range sortedNodes {
			totalFilterBytes += uint64(len(bloomByCommit[node.id]))
		}
		if totalFilterBytes > uint64(math.MaxUint32) || uint64(bloomHeaderBytes)+totalFilterBytes > uint64(math.MaxInt) {
			return nil, &UnrepresentableGraphError{
				Limit:  "bloom_data_size",
				Value:  totalFilterBytes,
				Max:    math.MaxUint32,
				Reason: "total Bloom filter payload exceeds 32-bit BIDX offset limit",
			}
		}
		bdat = make([]byte, bloomHeaderBytes+int(totalFilterBytes))
		binary.BigEndian.PutUint32(bdat[0:4], bloomSettings.HashVersion)
		binary.BigEndian.PutUint32(bdat[4:8], bloomSettings.NumHashes)
		binary.BigEndian.PutUint32(bdat[8:12], bloomSettings.BitsPerEntry)

		var curOff uint32
		for i, node := range sortedNodes {
			fb := bloomByCommit[node.id]
			if len(fb) > 0 {
				copy(bdat[bloomHeaderBytes+int(curOff):bloomHeaderBytes+int(curOff)+len(fb)], fb)
				curOff += uint32(len(fb))
			}
			binary.BigEndian.PutUint32(bidx[i*4:(i+1)*4], curOff)
		}
	}

	// 6. Optional BASE
	var base []byte
	if len(baseChecksums) > 0 {
		base = make([]byte, len(baseChecksums)*rawSize)
		for i, bid := range baseChecksums {
			copy(base[i*rawSize:(i+1)*rawSize], bid.RawBytes())
		}
	}

	// Canonical chunk order: OIDF, OIDL, CDAT, optional GDA2, optional GDO2,
	// optional EDGE, optional BIDX & BDAT, optional BASE.
	type encodedChunk struct {
		id   uint32
		data []byte
	}
	chunks := []encodedChunk{
		{ChunkOIDFanout, oidf},
		{ChunkOIDLookup, oidl},
		{ChunkCommitData, cdat},
	}
	if writeGenData {
		chunks = append(chunks, encodedChunk{ChunkGenerationData, gda2})
		if len(gdo2) > 0 {
			chunks = append(chunks, encodedChunk{ChunkGenerationDataOverflow, gdo2})
		}
	}
	if len(edge) > 0 {
		chunks = append(chunks, encodedChunk{ChunkExtraEdges, edge})
	}
	if bloomEnabled {
		chunks = append(chunks,
			encodedChunk{ChunkBloomIndexes, bidx},
			encodedChunk{ChunkBloomData, bdat},
		)
	}
	if len(base) > 0 {
		chunks = append(chunks, encodedChunk{ChunkBaseGraphs, base})
	}

	tocSize := (len(chunks) + 1) * tocEntrySize
	payloadStart := uint64(headerSize + tocSize)
	totalLen := payloadStart + uint64(rawSize)
	for _, ch := range chunks {
		totalLen += uint64(len(ch.data))
	}

	buf := make([]byte, 0, totalLen)
	var hdr [headerSize]byte
	binary.BigEndian.PutUint32(hdr[0:4], graphMagic)
	hdr[4] = graphVersion
	hdr[5] = uint8(format.HashAlgorithmID())
	hdr[6] = uint8(len(chunks))
	hdr[7] = uint8(len(baseChecksums))
	buf = append(buf, hdr[:]...)

	curOffset := payloadStart
	var tocEntry [tocEntrySize]byte
	for _, ch := range chunks {
		binary.BigEndian.PutUint32(tocEntry[0:4], ch.id)
		binary.BigEndian.PutUint64(tocEntry[4:12], curOffset)
		buf = append(buf, tocEntry[:]...)
		curOffset += uint64(len(ch.data))
	}
	binary.BigEndian.PutUint32(tocEntry[0:4], 0)
	binary.BigEndian.PutUint64(tocEntry[4:12], curOffset)
	buf = append(buf, tocEntry[:]...)

	for _, ch := range chunks {
		buf = append(buf, ch.data...)
	}

	hasher, err := object.NewRawHasher(format)
	if err != nil {
		return nil, err
	}
	_, _ = hasher.Write(buf)
	trailerID, err := hasher.SumID()
	if err != nil {
		return nil, err
	}
	buf = append(buf, trailerID.RawBytes()...)
	return buf, nil
}

type scannedRefEntry struct {
	val    reference.Value
	broken bool
	detail string
}

type scannedRefMapReader map[string]scannedRefEntry

func (m scannedRefMapReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	ent, ok := m[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	if ent.broken {
		return reference.Value{}, &reference.CorruptError{Location: name.String(), Detail: ent.detail}
	}
	return ent.val, nil
}

// CollectReachableTips enumerates refs, resolves symbolic reference chains, and
// peels tag chains over the authoritative reader unwrapped from objs (without
// triggering on-demand promisor fetching), returning deduplicated held commit
// IDs in encounter order.
//
// Broken scanned entries, unborn or unresolvable symbolic chains, and dangling,
// missing, promised, cyclic-tag, or non-commit targets are skipped; context
// cancellation, hash-format mismatches, corruption, and storage failures are
// propagated.
func CollectReachableTips(
	ctx context.Context,
	refs reference.Scanner,
	objs object.Reader,
) ([]object.ID, error) {
	if ctx == nil {
		panic("commitgraph: nil context.Context is misuse")
	}
	if refs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    "commitgraph.CollectReachableTips",
		}
	}
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "commitgraph.CollectReachableTips",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	authObjs := UnwrapAuthoritativeReader(objs)
	localCtx := promisor.WithoutFetch(ctx)
	refReader, hasRefReader := reference.UnwrapAs[reference.Reader](refs)
	var fallbackReader scannedRefMapReader

	resolveReader := func() (reference.Reader, error) {
		if hasRefReader {
			return refReader, nil
		}
		if fallbackReader != nil {
			return fallbackReader, nil
		}
		m := make(scannedRefMapReader)
		if err := refs.Each(localCtx, "", func(r reference.Ref) error {
			if err := localCtx.Err(); err != nil {
				return err
			}
			if r.Broken {
				m[r.Name] = scannedRefEntry{broken: true, detail: r.BrokenDetail}
			} else if r.Value.IsDirect() || r.Value.IsSymbolic() {
				m[r.Name] = scannedRefEntry{val: r.Value}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		fallbackReader = m
		return fallbackReader, nil
	}

	var tips []object.ID
	seen := make(map[object.ID]struct{})
	err := refs.Each(localCtx, "", func(ref reference.Ref) error {
		if err := localCtx.Err(); err != nil {
			return err
		}
		if ref.Broken {
			return nil
		}
		var targetID object.ID
		if ref.Value.IsDirect() {
			targetID = ref.Value.TargetID()
		} else if ref.Value.IsSymbolic() {
			startName := ref.ValidName
			if startName.IsZero() {
				var nErr error
				startName, nErr = reference.NewName(ref.Name)
				if nErr != nil {
					return nil
				}
			}
			rr, lErr := resolveReader()
			if lErr != nil {
				return lErr
			}
			res, rErr := reference.Resolve(localCtx, rr, startName)
			if rErr != nil {
				if errors.Is(rErr, reference.ErrNotExist) ||
					errors.Is(rErr, reference.ErrUnresolvable) ||
					errors.Is(rErr, reference.ErrInvalidName) {
					return nil
				}
				return rErr
			}
			if res.Unborn {
				return nil
			}
			targetID = res.ID
		} else {
			return nil
		}

		if !targetID.IsSet() || targetID.IsNull() {
			return nil
		}
		obj, oErr := authObjs.Object(localCtx, targetID)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				return nil
			}
			return oErr
		}
		peeled, pErr := revision.PeelNonTag(localCtx, object.BindReader(obj, authObjs))
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) ||
				errors.Is(pErr, promisor.ErrPromised) ||
				errors.Is(pErr, revision.ErrGraphCycle) {
				return nil
			}
			return pErr
		}
		if peeled.Kind() == object.KindCommit {
			cid := peeled.ID()
			if _, ok := seen[cid]; !ok {
				seen[cid] = struct{}{}
				tips = append(tips, cid)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tips, nil
}
