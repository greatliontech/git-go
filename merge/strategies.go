package merge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

// Built-in merge strategy names accepted by [RunStrategies].
const (
	StrategyNameOrt       = "ort"
	StrategyNameRecursive = "recursive"
	StrategyNameResolve   = "resolve"
	StrategyNameOurs      = "ours"
	StrategyNameOctopus   = "octopus"
	StrategyNameSubtree   = "subtree"
)

// StrategyStatus classifies the completion outcome of a [Strategy] invocation.
type StrategyStatus uint8

const (
	// StrategyClean indicates exit/status 0 (all conflicts resolved).
	StrategyClean StrategyStatus = 0
	// StrategyConflicted indicates exit/status 1 (merge handled with unresolved conflicts).
	StrategyConflicted StrategyStatus = 1
	// StrategyNotHandled indicates exit/status >= 2 (strategy declined to handle the merge).
	StrategyNotHandled StrategyStatus = 2
)

// Valid reports whether s is [StrategyClean], [StrategyConflicted], or [StrategyNotHandled].
func (s StrategyStatus) Valid() bool {
	return s <= StrategyNotHandled
}

// String returns the canonical name of s.
func (s StrategyStatus) String() string {
	switch s {
	case StrategyClean:
		return "clean"
	case StrategyConflicted:
		return "conflicted"
	case StrategyNotHandled:
		return "not_handled"
	default:
		return fmt.Sprintf("StrategyStatus(%d)", uint8(s))
	}
}

// StrategyAttempt summarizes one strategy attempt during [RunStrategies].
type StrategyAttempt struct {
	Name          string
	Status        StrategyStatus
	UnmergedCount int
	DiffCount     int
	Diagnostic    string
	Err           error
}

// StrategyScratchContext optionally exposes the initial candidate tree of an
// index/worktree context to custom strategies and multi-strategy diff scoring
// without coupling Tier 1 package merge to index or worktree packages.
type StrategyScratchContext interface {
	CandidateTree(ctx context.Context) (object.Tree, error)
}

// ResolveLabels holds the three temporary-file marker labels supplied to the
// per-file three-way content merge in [ResolveStrategy].
type ResolveLabels struct {
	Ours   string
	Base   string
	Theirs string
}

// StrategyRequest carries ours, ordered remote head commits, typed merge
// options (including optional pre-resolved base commits and label overrides on
// `Options`), and optional scratch context to a [Strategy].
type StrategyRequest struct {
	Ours           object.Commit
	Heads          []object.Commit
	HeadLabels     []string
	Options        CommitMergeOptions
	ResolveLabels  ResolveLabels
	ScratchContext StrategyScratchContext
}

// StrategyResult is the result returned by a [Strategy] invocation.
type StrategyResult struct {
	Status     StrategyStatus
	Diagnostic string
	CommitMergeResult
}

// Strategy executes a named merge strategy over an [object.Reader] and
// [StrategyRequest].
type Strategy interface {
	Name() string
	Merge(ctx context.Context, objs object.Reader, req StrategyRequest) (StrategyResult, error)
}

type multiStrategyRunKey struct{}

func withMultiStrategyRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, multiStrategyRunKey{}, true)
}

func isMultiStrategyRun(ctx context.Context) bool {
	v, _ := ctx.Value(multiStrategyRunKey{}).(bool)
	return v
}

type namedStrategyFunc struct {
	name string
	fn   func(ctx context.Context, objs object.Reader, req StrategyRequest) (StrategyResult, error)
}

// NamedStrategy wraps fn under name as a caller-supplied [Strategy].
func NamedStrategy(
	name string,
	fn func(ctx context.Context, objs object.Reader, req StrategyRequest) (StrategyResult, error),
) Strategy {
	return namedStrategyFunc{name: name, fn: fn}
}

func (s namedStrategyFunc) Name() string { return s.name }

func (s namedStrategyFunc) Merge(ctx context.Context, objs object.Reader, req StrategyRequest) (StrategyResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in NamedStrategy.Merge is misuse")
	}
	if s.fn == nil {
		return StrategyResult{}, &InvalidMergeOptionsError{
			Option: "Strategy",
			Value:  s.name,
			Reason: "nil NamedStrategy function",
		}
	}
	if err := ctx.Err(); err != nil {
		return StrategyResult{}, err
	}
	return s.fn(ctx, objs, req)
}

// OrtStrategy returns the built-in `"ort"` strategy (or `"recursive"` when
// aliasName is `"recursive"`).
func OrtStrategy(aliasName ...string) Strategy {
	name := StrategyNameOrt
	if len(aliasName) > 0 && aliasName[0] != "" {
		name = aliasName[0]
	}
	return ortStrategyImpl{name: name, subtree: false}
}

// SubtreeStrategy returns the built-in `"subtree"` strategy, selecting ort with
// automatic subtree shifting unless an explicit SubtreePrefix is set.
func SubtreeStrategy() Strategy {
	return ortStrategyImpl{name: StrategyNameSubtree, subtree: true}
}

type ortStrategyImpl struct {
	name    string
	subtree bool
}

func (s ortStrategyImpl) Name() string { return s.name }

func (s ortStrategyImpl) Merge(ctx context.Context, objs object.Reader, req StrategyRequest) (StrategyResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in OrtStrategy.Merge is misuse")
	}
	if len(req.Heads) != 1 {
		if !isMultiStrategyRun(ctx) {
			return StrategyResult{}, &InvalidMergeOptionsError{
				Option: "Heads",
				Reason: "ort strategy requires exactly one remote head",
			}
		}
		return StrategyResult{
			Status:     StrategyNotHandled,
			Diagnostic: "ort handles two-head merges only",
		}, nil
	}
	opts := req.Options
	appliedTree, err := opts.StrategyOverrides.Apply(opts.Tree)
	if err != nil {
		return StrategyResult{}, err
	}
	opts.Tree = appliedTree
	opts.StrategyOverrides = TreeStrategyOverrides{}
	if s.subtree && opts.Tree.SubtreePrefix == "" {
		opts.Tree.SubtreeAuto = true
	}
	if opts.Tree.TheirsLabel == "" && len(req.HeadLabels) > 0 && req.HeadLabels[0] != "" {
		opts.Tree.TheirsLabel = req.HeadLabels[0]
	}

	res, err := Commits(ctx, objs, req.Ours, req.Heads[0], opts)
	if err != nil {
		return StrategyResult{}, err
	}
	st := StrategyClean
	if !res.Clean() {
		st = StrategyConflicted
	}
	return StrategyResult{
		Status:            st,
		CommitMergeResult: res,
	}, nil
}

// OursStrategy returns the built-in `"ours"` strategy, returning the supplied
// ours tree unchanged and clean without inspecting other roots' content.
func OursStrategy() Strategy {
	return oursStrategyImpl{}
}

type oursStrategyImpl struct{}

func (oursStrategyImpl) Name() string { return StrategyNameOurs }

func (oursStrategyImpl) Merge(ctx context.Context, objs object.Reader, req StrategyRequest) (StrategyResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in OursStrategy.Merge is misuse")
	}
	var format object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			format = f.Format()
		}
	}
	if err := admitCommitArg(objs, req.Ours, &format, "Ours"); err != nil {
		return StrategyResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return StrategyResult{}, err
	}
	oursC := bindRealCommitIfUnbound(req.Ours, objs)
	oursTree, err := oursC.Tree(ctx)
	if err != nil {
		return StrategyResult{}, object.AttachSourceErrorID(req.Ours.ID(), err)
	}
	if object.BoundReader(oursTree) == nil && objs != nil {
		oursTree = object.BindReader(oursTree, objs).(object.Tree)
	}
	return StrategyResult{
		Status: StrategyClean,
		CommitMergeResult: CommitMergeResult{
			TreeResult: TreeResult{Tree: oursTree},
		},
	}, nil
}

// OctopusStep summarizes one pairwise merge step during [Octopus].
type OctopusStep struct {
	Head   object.Commit
	Result CommitMergeResult
}

// OctopusResult holds the result of [Octopus] multi-head folding.
type OctopusResult struct {
	CommitMergeResult
	Steps            []OctopusStep
	UnattemptedHeads []object.Commit
}

// Octopus folds heads in caller order against ours using recursive virtual-base
// ort rules and zero-time virtual-commit history accumulation, stopping at the
// first conflicted pair and returning any unattempted heads.
func Octopus(
	ctx context.Context,
	r object.Reader,
	ours object.Commit,
	heads []object.Commit,
	opts CommitMergeOptions,
) (OctopusResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in Octopus is misuse")
	}
	appliedTree, err := opts.StrategyOverrides.Apply(opts.Tree)
	if err != nil {
		return OctopusResult{}, err
	}
	opts.Tree = appliedTree
	opts.StrategyOverrides = TreeStrategyOverrides{}
	if _, _, err := validateTreeOptionsUpfront(opts.Tree); err != nil {
		return OctopusResult{}, err
	}
	var format object.Format
	if r != nil {
		if f, ok := object.UnwrapAs[object.Formatter](r); ok && f.Format().Valid() {
			format = f.Format()
		}
	}
	if err := admitCommitArg(r, ours, &format, "Ours"); err != nil {
		return OctopusResult{}, err
	}
	for i, h := range heads {
		if err := admitCommitArg(r, h, &format, fmt.Sprintf("Heads[%d]", i)); err != nil {
			return OctopusResult{}, err
		}
	}
	if err := validateBaseAbbrevOptions(format, opts); err != nil {
		return OctopusResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return OctopusResult{}, err
	}

	ours = bindRealCommitIfUnbound(ours, r)
	if len(heads) == 0 {
		oursTree, err := ours.Tree(ctx)
		if err != nil {
			return OctopusResult{}, object.AttachSourceErrorID(ours.ID(), err)
		}
		if object.BoundReader(oursTree) == nil && r != nil {
			oursTree = object.BindReader(oursTree, r).(object.Tree)
		}
		return OctopusResult{
			CommitMergeResult: CommitMergeResult{
				TreeResult: TreeResult{Tree: oursTree},
			},
		}, nil
	}

	overlay := newMemOverlayReader(format, r)
	acc := ours
	var steps []OctopusStep
	var lastRes CommitMergeResult

	for i, head := range heads {
		head = bindRealCommitIfUnbound(head, r)
		stepOpts := opts
		stepOpts.Bases = nil
		res, err := Commits(ctx, overlay, acc, head, stepOpts)
		if err != nil {
			return OctopusResult{}, err
		}
		steps = append(steps, OctopusStep{
			Head:   head,
			Result: res,
		})
		lastRes = res
		if !res.Clean() {
			return OctopusResult{
				CommitMergeResult: res,
				Steps:             steps,
				UnattemptedHeads:  slices.Clone(heads[i+1:]),
			}, nil
		}
		vc, err := NewVirtualCommit(ctx, format, res.Tree, acc, head)
		if err != nil {
			return OctopusResult{}, err
		}
		acc = vc
	}

	return OctopusResult{
		CommitMergeResult: lastRes,
		Steps:             steps,
	}, nil
}

// OctopusStrategy returns the built-in `"octopus"` strategy.
func OctopusStrategy() Strategy {
	return octopusStrategyImpl{}
}

type octopusStrategyImpl struct{}

func (octopusStrategyImpl) Name() string { return StrategyNameOctopus }

func (octopusStrategyImpl) Merge(ctx context.Context, objs object.Reader, req StrategyRequest) (StrategyResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in OctopusStrategy.Merge is misuse")
	}
	octRes, err := Octopus(ctx, objs, req.Ours, req.Heads, req.Options)
	if err != nil {
		return StrategyResult{}, err
	}
	st := StrategyClean
	if !octRes.Clean() {
		st = StrategyConflicted
	}
	return StrategyResult{
		Status:            st,
		CommitMergeResult: octRes.CommitMergeResult,
	}, nil
}

// RenormalizeOverrideMode classifies an explicit renormalization override on
// [TreeStrategyOverrides].
type RenormalizeOverrideMode uint8

const (
	// RenormalizeOverrideUnset leaves [TreeOptions.Renormalize] unchanged.
	RenormalizeOverrideUnset RenormalizeOverrideMode = 0
	// RenormalizeOverrideEnable forces merge renormalization on.
	RenormalizeOverrideEnable RenormalizeOverrideMode = 1
	// RenormalizeOverrideDisable forces merge renormalization off.
	RenormalizeOverrideDisable RenormalizeOverrideMode = 2
)

// Valid reports whether m is a defined [RenormalizeOverrideMode].
func (m RenormalizeOverrideMode) Valid() bool {
	return m <= RenormalizeOverrideDisable
}

// RenameOverrideMode classifies an explicit rename-detection override on
// [TreeStrategyOverrides].
type RenameOverrideMode uint8

const (
	// RenameOverrideUnset leaves rename detection settings on [TreeOptions] unchanged.
	RenameOverrideUnset RenameOverrideMode = 0
	// RenameOverrideDisable disables rename detection for the merge.
	RenameOverrideDisable RenameOverrideMode = 1
	// RenameOverrideDefault enables rename detection with the default similarity threshold.
	RenameOverrideDefault RenameOverrideMode = 2
	// RenameOverrideThreshold enables rename detection with [TreeStrategyOverrides.RenameScore].
	RenameOverrideThreshold RenameOverrideMode = 3
)

// Valid reports whether m is a defined [RenameOverrideMode].
func (m RenameOverrideMode) Valid() bool {
	return m <= RenameOverrideThreshold
}

// SubtreeOverrideMode classifies an explicit subtree-shift override on
// [TreeStrategyOverrides].
type SubtreeOverrideMode uint8

const (
	// SubtreeOverrideUnset leaves [TreeOptions.SubtreeAuto] and [TreeOptions.SubtreePrefix] unchanged.
	SubtreeOverrideUnset SubtreeOverrideMode = 0
	// SubtreeOverrideAuto enables automatic subtree prefix detection.
	SubtreeOverrideAuto SubtreeOverrideMode = 1
	// SubtreeOverridePrefix shifts trees using the explicit [TreeStrategyOverrides.SubtreePrefix].
	SubtreeOverridePrefix SubtreeOverrideMode = 2
)

// Valid reports whether m is a defined [SubtreeOverrideMode].
func (m SubtreeOverrideMode) Valid() bool {
	return m <= SubtreeOverridePrefix
}

// TreeStrategyOverrides carries explicit typed strategy-specific overrides
// applied on top of base [TreeOptions] by [OrtStrategy] and [SubtreeStrategy]
// and refused by [ResolveStrategy]. Its zero value leaves base [TreeOptions]
// unchanged (`IsZero == true`).
type TreeStrategyOverrides struct {
	Favor         mergetext.Favor
	Whitespace    lines.WhitespaceFlags
	Renormalize   RenormalizeOverrideMode
	Renames       RenameOverrideMode
	RenameScore   int
	Subtree       SubtreeOverrideMode
	SubtreePrefix string
	Algorithm     lines.Algorithm
}

// IsZero reports whether o specifies no strategy-specific overrides.
func (o TreeStrategyOverrides) IsZero() bool {
	return o.Favor == mergetext.FavorNone &&
		o.Whitespace == 0 &&
		o.Renormalize == RenormalizeOverrideUnset &&
		o.Renames == RenameOverrideUnset &&
		o.RenameScore == 0 &&
		o.Subtree == SubtreeOverrideUnset &&
		o.SubtreePrefix == "" &&
		o.Algorithm == nil
}

// Apply validates o and returns base overlaid with o's non-zero overrides.
func (o TreeStrategyOverrides) Apply(base TreeOptions) (TreeOptions, error) {
	if !o.Favor.Valid() {
		return TreeOptions{}, &InvalidMergeOptionsError{
			Option: "StrategyOverrides.Favor",
			Value:  o.Favor.String(),
			Reason: "unknown merge favor",
		}
	}
	if !o.Renormalize.Valid() {
		return TreeOptions{}, &InvalidMergeOptionsError{
			Option: "StrategyOverrides.Renormalize",
			Value:  fmt.Sprintf("%d", uint8(o.Renormalize)),
			Reason: "unknown RenormalizeOverrideMode",
		}
	}
	if !o.Renames.Valid() {
		return TreeOptions{}, &InvalidMergeOptionsError{
			Option: "StrategyOverrides.Renames",
			Value:  fmt.Sprintf("%d", uint8(o.Renames)),
			Reason: "unknown RenameOverrideMode",
		}
	}
	if o.Renames == RenameOverrideThreshold && (o.RenameScore <= 0 || o.RenameScore > diff.MaxGitScore) {
		return TreeOptions{}, &InvalidMergeOptionsError{
			Option: "StrategyOverrides.RenameScore",
			Value:  fmt.Sprintf("%d", o.RenameScore),
			Reason: "rename score must be in (0, 60000]",
		}
	}
	if o.Renames != RenameOverrideThreshold && o.RenameScore != 0 {
		return TreeOptions{}, &InvalidMergeOptionsError{
			Option: "StrategyOverrides.RenameScore",
			Value:  fmt.Sprintf("%d", o.RenameScore),
			Reason: "RenameScore requires RenameOverrideThreshold",
		}
	}
	if !o.Subtree.Valid() {
		return TreeOptions{}, &InvalidMergeOptionsError{
			Option: "StrategyOverrides.Subtree",
			Value:  fmt.Sprintf("%d", uint8(o.Subtree)),
			Reason: "unknown SubtreeOverrideMode",
		}
	}
	if o.Subtree != SubtreeOverridePrefix && o.SubtreePrefix != "" {
		return TreeOptions{}, &InvalidMergeOptionsError{
			Option: "StrategyOverrides.SubtreePrefix",
			Value:  o.SubtreePrefix,
			Reason: "SubtreePrefix requires SubtreeOverridePrefix",
		}
	}
	if o.IsZero() {
		return base, nil
	}

	out := base
	if o.Favor != mergetext.FavorNone {
		out.Content.Favor = o.Favor
	}
	if o.Whitespace != 0 {
		out.Content.Identity = lines.WhitespaceIdentity(o.Whitespace)
	}
	switch o.Renormalize {
	case RenormalizeOverrideEnable:
		out.Renormalize = true
	case RenormalizeOverrideDisable:
		out.Renormalize = false
	}
	switch o.Renames {
	case RenameOverrideDisable:
		out.DetectRenames = false
		out.SimilarityMinimum = 0
	case RenameOverrideDefault:
		out.DetectRenames = true
		out.SimilarityMinimum = diff.DefaultSimilarityMinimum
	case RenameOverrideThreshold:
		out.DetectRenames = true
		out.SimilarityMinimum = o.RenameScore
	}
	switch o.Subtree {
	case SubtreeOverrideAuto:
		out.SubtreeAuto = true
		out.SubtreePrefix = ""
	case SubtreeOverridePrefix:
		out.SubtreeAuto = o.SubtreePrefix == ""
		out.SubtreePrefix = o.SubtreePrefix
	}
	if o.Algorithm != nil {
		out.Content.Algorithm = o.Algorithm
	}
	return out, nil
}

// FormatTokens serializes non-zero overrides on o into canonical
// strategy-option wire tokens (`strategy_opts` / `--strategy-option`) suitable
// for round-tripping through [ParseTreeStrategyOverrides]. Sub-1% positive
// `RenameScore` values (`1..599`) clamp to `"find-renames=1%"` so continuation
// parsing stays within `(0, 100]`.
func (o TreeStrategyOverrides) FormatTokens() []string {
	if o.IsZero() {
		return nil
	}
	var out []string
	switch o.Favor {
	case mergetext.FavorOurs:
		out = append(out, "ours")
	case mergetext.FavorTheirs:
		out = append(out, "theirs")
	}
	if o.Whitespace&lines.IgnoreSpaceChange != 0 {
		out = append(out, "ignore-space-change")
	}
	if o.Whitespace&lines.IgnoreAllSpace != 0 {
		out = append(out, "ignore-all-space")
	}
	if o.Whitespace&lines.IgnoreSpaceAtEOL != 0 {
		out = append(out, "ignore-space-at-eol")
	}
	if o.Whitespace&lines.IgnoreCRAtEOL != 0 {
		out = append(out, "ignore-cr-at-eol")
	}
	switch o.Renormalize {
	case RenormalizeOverrideEnable:
		out = append(out, "renormalize")
	case RenormalizeOverrideDisable:
		out = append(out, "no-renormalize")
	}
	switch o.Renames {
	case RenameOverrideDisable:
		out = append(out, "no-renames")
	case RenameOverrideDefault:
		out = append(out, "find-renames")
	case RenameOverrideThreshold:
		pct := max(1, (o.RenameScore*100)/diff.MaxGitScore)
		out = append(out, fmt.Sprintf("find-renames=%d%%", pct))
	}
	switch o.Subtree {
	case SubtreeOverrideAuto:
		out = append(out, "subtree")
	case SubtreeOverridePrefix:
		out = append(out, "subtree="+o.SubtreePrefix)
	}
	if o.Algorithm != nil {
		if algName := lines.AlgorithmName(o.Algorithm); algName != "" {
			out = append(out, "diff-algorithm="+algName)
		}
	}
	return out
}

func parseRenameThresholdOverride(optName, rawVal string) (int, error) {
	trimmed := strings.TrimSuffix(rawVal, "%")
	if trimmed == "" {
		return 0, &InvalidMergeOptionsError{
			Option: optName,
			Value:  rawVal,
			Reason: "empty rename threshold",
		}
	}
	pct, err := strconv.Atoi(trimmed)
	if err != nil || pct <= 0 || pct > 100 {
		return 0, &InvalidMergeOptionsError{
			Option: optName,
			Value:  rawVal,
			Reason: "rename threshold percentage must be in (0, 100]",
		}
	}
	if pct == 100 {
		return diff.MaxGitScore, nil
	}
	return (pct * diff.MaxGitScore) / 100, nil
}

// ParseTreeStrategyOverrides parses ordered `-X` / `strategy_opts` tokens (with
// any leading `"--"` stripped) onto base for strategyName, refusing
// strategy-specific options on `"resolve"` with [*InvalidMergeOptionsError]
// rather than silently applying them.
func ParseTreeStrategyOverrides(strategyName string, base TreeStrategyOverrides, xopts []string) (TreeStrategyOverrides, error) {
	if len(xopts) == 0 {
		return base, nil
	}
	if strategyName == StrategyNameResolve {
		return TreeStrategyOverrides{}, &InvalidMergeOptionsError{
			Option: "StrategyOptions",
			Value:  xopts[0],
			Reason: "resolve strategy does not accept strategy-specific options",
		}
	}
	out := base
	for _, rawOpt := range xopts {
		opt := strings.TrimPrefix(rawOpt, "--")
		switch {
		case opt == "ours":
			out.Favor = mergetext.FavorOurs
		case opt == "theirs":
			out.Favor = mergetext.FavorTheirs
		case opt == "ignore-space-change":
			out.Whitespace |= lines.IgnoreSpaceChange
		case opt == "ignore-all-space":
			out.Whitespace |= lines.IgnoreAllSpace
		case opt == "ignore-space-at-eol":
			out.Whitespace |= lines.IgnoreSpaceAtEOL
		case opt == "ignore-cr-at-eol":
			out.Whitespace |= lines.IgnoreCRAtEOL
		case opt == "renormalize":
			out.Renormalize = RenormalizeOverrideEnable
		case opt == "no-renormalize":
			out.Renormalize = RenormalizeOverrideDisable
		case opt == "no-renames":
			out.Renames = RenameOverrideDisable
			out.RenameScore = 0
		case opt == "find-renames":
			out.Renames = RenameOverrideDefault
			out.RenameScore = 0
		case strings.HasPrefix(opt, "find-renames="), strings.HasPrefix(opt, "rename-threshold="):
			optName, rawVal, _ := strings.Cut(opt, "=")
			score, err := parseRenameThresholdOverride(optName, rawVal)
			if err != nil {
				return TreeStrategyOverrides{}, err
			}
			out.Renames = RenameOverrideThreshold
			out.RenameScore = score
		case opt == "subtree":
			out.Subtree = SubtreeOverrideAuto
			out.SubtreePrefix = ""
		case strings.HasPrefix(opt, "subtree="):
			prefix := strings.TrimPrefix(opt, "subtree=")
			if prefix == "" {
				out.Subtree = SubtreeOverrideAuto
				out.SubtreePrefix = ""
			} else {
				out.Subtree = SubtreeOverridePrefix
				out.SubtreePrefix = prefix
			}
		case opt == "patience":
			out.Algorithm = lines.Patience()
		case opt == "histogram":
			out.Algorithm = lines.Histogram()
		case strings.HasPrefix(opt, "diff-algorithm="):
			algName := strings.TrimPrefix(opt, "diff-algorithm=")
			switch algName {
			case "myers", "default":
				out.Algorithm = lines.Myers()
			case "minimal":
				out.Algorithm = lines.Minimal()
			case "patience":
				out.Algorithm = lines.Patience()
			case "histogram":
				out.Algorithm = lines.Histogram()
			default:
				return TreeStrategyOverrides{}, &InvalidMergeOptionsError{
					Option: "diff-algorithm",
					Value:  algName,
					Reason: "unknown diff algorithm",
				}
			}
		default:
			return TreeStrategyOverrides{}, &InvalidMergeOptionsError{
				Option: "StrategyOptions",
				Value:  rawOpt,
				Reason: "unknown merge strategy option",
			}
		}
	}
	return out, nil
}

// ResolveStrategy returns the built-in `"resolve"` strategy implementing
// aggressive multi-base three-way path settlement followed by standalone
// per-file three-way content merging without rename detection or virtual-base
// folding.
func ResolveStrategy() Strategy {
	return resolveStrategyImpl{}
}

type resolveStrategyImpl struct{}

func (resolveStrategyImpl) Name() string { return StrategyNameResolve }

func (resolveStrategyImpl) Merge(ctx context.Context, objs object.Reader, req StrategyRequest) (StrategyResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in ResolveStrategy.Merge is misuse")
	}
	declineOrFail := func(optName, reason string) (StrategyResult, error) {
		if !isMultiStrategyRun(ctx) {
			return StrategyResult{}, &InvalidMergeOptionsError{
				Option: optName,
				Reason: reason,
			}
		}
		return StrategyResult{
			Status:     StrategyNotHandled,
			Diagnostic: reason,
		}, nil
	}

	if !req.Options.StrategyOverrides.IsZero() {
		return declineOrFail("Options.StrategyOverrides", "resolve strategy does not accept strategy-specific options")
	}
	if len(req.Heads) != 1 {
		return declineOrFail("Heads", "resolve strategy requires exactly two heads")
	}

	var format object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			format = f.Format()
		}
	}
	if err := admitCommitArg(objs, req.Ours, &format, "Ours"); err != nil {
		return StrategyResult{}, err
	}
	if err := admitCommitArg(objs, req.Heads[0], &format, "Heads[0]"); err != nil {
		return StrategyResult{}, err
	}

	var baseCommits []object.Commit
	var baseTrees []object.Tree
	if len(req.Options.Bases) > 0 {
		for _, bc := range req.Options.Bases {
			if err := admitCommitArg(objs, bc, &format, "Bases"); err != nil {
				return StrategyResult{}, err
			}
			baseCommits = append(baseCommits, bc)
			bt, err := bindRealCommitIfUnbound(bc, objs).Tree(ctx)
			if err != nil {
				return StrategyResult{}, object.AttachSourceErrorID(bc.ID(), err)
			}
			baseTrees = append(baseTrees, bt)
		}
	} else {
		oursC := bindRealCommitIfUnbound(req.Ours, objs)
		theirsC := bindRealCommitIfUnbound(req.Heads[0], objs)
		mb, err := revision.MergeBases(ctx, oursC, theirsC)
		if err != nil {
			return StrategyResult{}, err
		}
		baseCommits = slices.Clone(mb.Bases)
		for _, bc := range mb.Bases {
			bt, tErr := bc.Tree(ctx)
			if tErr != nil {
				return StrategyResult{}, object.AttachSourceErrorID(bc.ID(), tErr)
			}
			baseTrees = append(baseTrees, bt)
		}
	}

	if len(baseTrees) == 0 {
		return declineOrFail("Bases", "resolve strategy requires at least one merge base")
	}

	oursTree, err := bindRealCommitIfUnbound(req.Ours, objs).Tree(ctx)
	if err != nil {
		return StrategyResult{}, object.AttachSourceErrorID(req.Ours.ID(), err)
	}
	theirsTree, err := bindRealCommitIfUnbound(req.Heads[0], objs).Tree(ctx)
	if err != nil {
		return StrategyResult{}, object.AttachSourceErrorID(req.Heads[0].ID(), err)
	}
	format, err = admitTreeInputs(objs, baseTrees[0], oursTree, theirsTree)
	if err != nil {
		return StrategyResult{}, err
	}
	for _, bt := range baseTrees[1:] {
		if _, err := admitTreeInputs(objs, bt, oursTree, theirsTree); err != nil {
			return StrategyResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return StrategyResult{}, err
	}

	overlay := newMemOverlayReader(format, objs)
	tRes, err := runResolveMerge(ctx, format, overlay, baseTrees, oursTree, theirsTree, req.Options.Tree, req.ResolveLabels)
	if err != nil {
		return StrategyResult{}, err
	}
	st := StrategyClean
	if !tRes.Clean() {
		st = StrategyConflicted
	}
	return StrategyResult{
		Status: st,
		CommitMergeResult: CommitMergeResult{
			TreeResult: tRes,
			Bases:      baseCommits,
		},
	}, nil
}

func runResolveMerge(
	ctx context.Context,
	format object.Format,
	overlay *memOverlayReader,
	baseTrees []object.Tree,
	oursTree, theirsTree object.Tree,
	treeOpts TreeOptions,
	labels ResolveLabels,
) (TreeResult, error) {
	// Resolve uses standalone merge-file defaults without ort attribute drivers,
	// whitespace identity overrides, or ort diff-algorithm substitution.
	contentOpts := mergetext.DefaultOptions()
	contentOpts.Profile = mergetext.ProfileStandalone
	if treeOpts.Content.Style != 0 {
		contentOpts.Style = treeOpts.Content.Style
	}
	if treeOpts.Content.MarkerSize > 0 {
		contentOpts.MarkerSize = treeOpts.Content.MarkerSize
	}
	if treeOpts.Content.Presenter != nil {
		contentOpts.Presenter = treeOpts.Content.Presenter
	}
	if err := mergetext.ValidateOptions(contentOpts, mergetext.Request{}); err != nil {
		return TreeResult{}, &InvalidMergeOptionsError{
			Option: "Content",
			Reason: err.Error(),
			Cause:  err,
		}
	}

	baseMaps := make([]map[string]versionSpec, len(baseTrees))
	baseDirs := make([]map[string]bool, len(baseTrees))
	allPaths := make(map[string]struct{})

	collectTreeMap := func(t object.Tree) (map[string]versionSpec, map[string]bool, error) {
		leaves := make(map[string]versionSpec)
		dirs := make(map[string]bool)
		seen := make(map[string]struct{})
		if err := appendTreeLeafSpecs(ctx, overlay, t, "", seen, leaves); err != nil {
			return nil, nil, err
		}
		for p := range leaves {
			allPaths[p] = struct{}{}
			cur := p
			for {
				slash := strings.LastIndexByte(cur, '/')
				if slash < 0 {
					break
				}
				cur = cur[:slash]
				dirs[cur] = true
			}
		}
		return leaves, dirs, nil
	}

	for i, bt := range baseTrees {
		lm, dm, err := collectTreeMap(bt)
		if err != nil {
			return TreeResult{}, err
		}
		baseMaps[i] = lm
		baseDirs[i] = dm
	}
	oursLeaves, oursDirs, err := collectTreeMap(oursTree)
	if err != nil {
		return TreeResult{}, err
	}
	theirsLeaves, theirsDirs, err := collectTreeMap(theirsTree)
	if err != nil {
		return TreeResult{}, err
	}

	sortedPaths := make([]string, 0, len(allPaths))
	for p := range allPaths {
		sortedPaths = append(sortedPaths, p)
	}
	slices.Sort(sortedPaths)

	specSame := func(a, b versionSpec, okA, okB bool) bool {
		return okA && okB && a.mode == b.mode && a.id == b.id
	}

	oursLbl := labels.Ours
	if oursLbl == "" {
		oursLbl = ".merge_file_ours"
	}
	baseLbl := labels.Base
	if baseLbl == "" {
		baseLbl = ".merge_file_base"
	}
	theirsLbl := labels.Theirs
	if theirsLbl == "" {
		theirsLbl = ".merge_file_theirs"
	}

	st := &treeComposer{
		format:       format,
		overlay:      overlay,
		opts:         treeOpts,
		contentOpts:  contentOpts,
		materialize:  treeOpts.MaterializeConflicts,
		composed:     make(map[string]*composedNode),
		noticesByKey: make(map[string][]Notice),
	}

	var rawConflicts []rawConflictRecord

	putLeafInState := func(p string, spec versionSpec, clean bool) {
		cur := p
		for {
			slash := strings.LastIndexByte(cur, '/')
			if slash < 0 {
				break
			}
			cur = cur[:slash]
			if _, exists := st.composed[cur]; !exists {
				parent, _ := splitDirAndBase(cur)
				st.composed[cur] = &composedNode{
					path:    cur,
					dirName: parent,
					clean:   true,
					omitted: false,
					result:  versionSpec{mode: object.ModeDir},
				}
			}
		}
		parent, _ := splitDirAndBase(p)
		st.composed[p] = &composedNode{
			path:    p,
			dirName: parent,
			clean:   clean,
			omitted: spec.mode == 0 || spec.id.IsAbsent() || (!clean && !st.materialize),
			result:  spec,
		}
	}

	type deferredDFCandidate struct {
		path          string
		head          versionSpec
		hasHead       bool
		remote        versionSpec
		hasRemote     bool
		stage1        versionSpec
		hasStage1     bool
		survivingSide versionSpec
		cleanIfNoDir  bool
	}

	resolvedLeaves := make(map[string]versionSpec)
	tentativeLeaves := make(map[string]versionSpec)
	var deferredDF []deferredDFCandidate

	// First pass: evaluate aggressive multi-base trivial resolution and
	// per-path three-way file merging across all leaf paths.
	for _, p := range sortedPaths {
		if err := ctx.Err(); err != nil {
			return TreeResult{}, err
		}
		head, hasHead := oursLeaves[p]
		remote, hasRemote := theirsLeaves[p]
		dfHead := oursDirs[p]
		dfRemote := theirsDirs[p]
		if dfHead {
			hasHead = false
		}
		if dfRemote {
			hasRemote = false
		}

		anyAncMissing := false
		noAncExists := true
		for i := range baseMaps {
			_, hasB := baseMaps[i][p]
			if !hasB || baseDirs[i][p] {
				anyAncMissing = true
			} else {
				noAncExists = false
			}
		}

		headMatch := 0
		remoteMatch := 0
		if !specSame(remote, head, hasRemote, hasHead) {
			for i := range baseMaps {
				bSpec, hasB := baseMaps[i][p]
				if baseDirs[i][p] {
					hasB = false
				}
				if specSame(bSpec, head, hasB, hasHead) {
					headMatch = i + 1
				}
				if specSame(bSpec, remote, hasB, hasRemote) {
					remoteMatch = i + 1
				}
			}
		}

		// Remote modified while head matches a base and no directory exists on head.
		if hasRemote && !dfHead && headMatch > 0 && remoteMatch == 0 {
			resolvedLeaves[p] = remote
			continue
		}
		if hasHead {
			// Both sides present with identical mode and ID.
			if specSame(head, remote, hasHead, hasRemote) {
				resolvedLeaves[p] = head
				continue
			}
			// Head modified while remote matches a base and no directory exists on remote.
			if !dfRemote && remoteMatch > 0 && headMatch == 0 {
				resolvedLeaves[p] = head
				continue
			}
		}
		// Absent on both sides with at least one absent base.
		if !hasHead && !hasRemote && anyAncMissing {
			continue
		}
		// Aggressive trivial deletions (unchanged surviving side deleted by the other side).
		if (!hasHead && !hasRemote) ||
			(!hasHead && hasRemote && remoteMatch > 0) ||
			(!hasRemote && hasHead && headMatch > 0) {
			continue
		}
		if noAncExists && hasHead && hasRemote && specSame(head, remote, true, true) {
			resolvedLeaves[p] = head
			continue
		}

		var stage1 versionSpec
		hasStage1 := false
		if headMatch == 0 || remoteMatch == 0 {
			for i := range baseMaps {
				bSpec, hasB := baseMaps[i][p]
				if hasB && !baseDirs[i][p] {
					stage1 = bSpec
					hasStage1 = true
					break
				}
			}
		}

		if dfHead || dfRemote {
			surviving := head
			if hasRemote {
				surviving = remote
			}
			cleanIfNoDir := (!hasStage1 && (hasHead != hasRemote)) ||
				(hasRemote && headMatch > 0 && remoteMatch == 0) ||
				(hasHead && remoteMatch > 0 && headMatch == 0)
			deferredDF = append(deferredDF, deferredDFCandidate{
				path:          p,
				head:          head,
				hasHead:       hasHead,
				remote:        remote,
				hasRemote:     hasRemote,
				stage1:        stage1,
				hasStage1:     hasStage1,
				survivingSide: surviving,
				cleanIfNoDir:  cleanIfNoDir,
			})
			continue
		}

		// Deleted on both sides, or deleted on one side with unchanged blob ID on the other.
		if hasStage1 && ((!hasHead && !hasRemote) ||
			(!hasHead && hasRemote && remote.id == stage1.id) ||
			(!hasRemote && hasHead && head.id == stage1.id)) {
			if (!hasHead && hasRemote && remote.mode != stage1.mode) ||
				(!hasRemote && hasHead && head.mode != stage1.mode) {
				var tent []PathAssignment
				if hasHead && st.materialize {
					tentativeLeaves[p] = head
					tent = []PathAssignment{{Path: p, Present: true, Mode: head.mode, ID: head.id}}
				}
				rawConflicts = append(rawConflicts, rawConflictRecord{
					conflict: Conflict{
						Kind:   ConflictModifyDelete,
						Path:   p,
						Base:   makeStagePtr(p, p, stage1, false),
						Ours:   stageIfPresent(p, head, hasHead),
						Theirs: stageIfPresent(p, remote, hasRemote),
					},
					tentativeEntries: tent,
				})
			}
			continue
		}

		// One-sided addition with no base entry.
		if !hasStage1 && (hasHead != hasRemote) {
			if hasHead {
				resolvedLeaves[p] = head
			} else {
				resolvedLeaves[p] = remote
			}
			continue
		}

		// Two-sided addition with identical blob ID.
		if !hasStage1 && hasHead && hasRemote && head.id == remote.id {
			if head.mode != remote.mode {
				var tent []PathAssignment
				if st.materialize {
					tentativeLeaves[p] = head
					tent = []PathAssignment{{Path: p, Present: true, Mode: head.mode, ID: head.id}}
				}
				rawConflicts = append(rawConflicts, rawConflictRecord{
					conflict: Conflict{
						Kind:   ConflictMetadata,
						Path:   p,
						Ours:   makeStagePtr(p, p, head, false),
						Theirs: makeStagePtr(p, p, remote, false),
					},
					tentativeEntries: tent,
				})
				continue
			}
			resolvedLeaves[p] = head
			continue
		}

		// Both sides present with differing entries.
		if hasHead && hasRemote {
			if !isRegularFileMode(head.mode) || !isRegularFileMode(remote.mode) {
				kind := ConflictMetadata
				if !hasStage1 && sameEntryKind(head.mode, remote.mode) {
					kind = ConflictAddAdd
				}
				var tent []PathAssignment
				if st.materialize {
					tentativeLeaves[p] = head
					tent = []PathAssignment{{Path: p, Present: true, Mode: head.mode, ID: head.id}}
				}
				rawConflicts = append(rawConflicts, rawConflictRecord{
					conflict: Conflict{
						Kind:   kind,
						Path:   p,
						Base:   stageIfPresent(p, stage1, hasStage1),
						Ours:   makeStagePtr(p, p, head, false),
						Theirs: makeStagePtr(p, p, remote, false),
					},
					tentativeEntries: tent,
				})
				continue
			}

			basePresent := hasStage1 && isRegularFileMode(stage1.mode)
			var baseID object.ID
			var baseBytes []byte
			if basePresent {
				baseID = stage1.id
				baseBytes, err = st.readBlobBytes(ctx, stage1.id, p)
				if err != nil {
					return TreeResult{}, err
				}
			}
			oursBytes, err := st.readBlobBytes(ctx, head.id, p)
			if err != nil {
				return TreeResult{}, err
			}
			theirsBytes, err := st.readBlobBytes(ctx, remote.id, p)
			if err != nil {
				return TreeResult{}, err
			}
			mRes, err := mergetext.Merge(ctx, contentOpts, mergetext.Request{
				Base:        baseBytes,
				Ours:        oursBytes,
				Theirs:      theirsBytes,
				BasePresent: opt.ToggleOf(basePresent),
				BaseID:      baseID,
				OursID:      head.id,
				TheirsID:    remote.id,
				Path:        p,
				BaseLabel:   baseLbl,
				OursLabel:   oursLbl,
				TheirsLabel: theirsLbl,
			})
			if err != nil {
				return TreeResult{}, err
			}
			clean := mRes.Clean && hasStage1 && head.mode == remote.mode
			var mergedSpec versionSpec
			if clean || st.materialize {
				contentToStore := mRes.Content
				if mRes.BinaryConflict {
					contentToStore = oursBytes
				}
				blob, bErr := object.NewBlob(ctx, format, object.NewBytesContent(contentToStore))
				if bErr != nil {
					return TreeResult{}, bErr
				}
				boundBlob := overlay.put(blob)
				mergedSpec = versionSpec{
					mode: head.mode,
					id:   boundBlob.ID(),
					obj:  boundBlob,
				}
			}
			if clean {
				resolvedLeaves[p] = mergedSpec
				continue
			}
			kind := ConflictBothModified
			if !hasStage1 {
				kind = ConflictAddAdd
			} else if mRes.Clean && head.mode != remote.mode {
				kind = ConflictMetadata
			}
			var tent []PathAssignment
			if st.materialize && !mergedSpec.id.IsAbsent() {
				tentativeLeaves[p] = mergedSpec
				tent = []PathAssignment{{Path: p, Present: true, Mode: mergedSpec.mode, ID: mergedSpec.id}}
			}
			rawConflicts = append(rawConflicts, rawConflictRecord{
				conflict: Conflict{
					Kind:   kind,
					Path:   p,
					Base:   stageIfPresent(p, stage1, hasStage1),
					Ours:   makeStagePtr(p, p, head, false),
					Theirs: makeStagePtr(p, p, remote, false),
				},
				tentativeEntries: tent,
			})
			continue
		}

		// Remaining modify/delete conflict.
		kind := ConflictModifyDelete
		if !hasStage1 {
			kind = ConflictMetadata
		}
		var tent []PathAssignment
		if hasHead && st.materialize {
			tentativeLeaves[p] = head
			tent = []PathAssignment{{Path: p, Present: true, Mode: head.mode, ID: head.id}}
		}
		rawConflicts = append(rawConflicts, rawConflictRecord{
			conflict: Conflict{
				Kind:   kind,
				Path:   p,
				Base:   stageIfPresent(p, stage1, hasStage1),
				Ours:   stageIfPresent(p, head, hasHead),
				Theirs: stageIfPresent(p, remote, hasRemote),
			},
			tentativeEntries: tent,
		})
	}

	// Build the set of directories that actually retain surviving entries
	// (clean OR conflicted) after aggressive trivial deletions.
	survivingDirs := make(map[string]bool)
	markDirAncestors := func(p string) {
		cur := p
		for {
			slash := strings.LastIndexByte(cur, '/')
			if slash < 0 {
				break
			}
			cur = cur[:slash]
			survivingDirs[cur] = true
		}
	}
	for p := range resolvedLeaves {
		markDirAncestors(p)
	}
	for p := range tentativeLeaves {
		markDirAncestors(p)
	}
	for _, rc := range rawConflicts {
		markDirAncestors(rc.conflict.Path)
	}

	// Settle deferred directory/file candidates now that survivingDirs is known.
	for _, cand := range deferredDF {
		if survivingDirs[cand.path] {
			rawConflicts = append(rawConflicts, rawConflictRecord{
				conflict: Conflict{
					Kind:   ConflictDirectoryFile,
					Path:   cand.path,
					Base:   stageIfPresent(cand.path, cand.stage1, cand.hasStage1),
					Ours:   stageIfPresent(cand.path, cand.head, cand.hasHead),
					Theirs: stageIfPresent(cand.path, cand.remote, cand.hasRemote),
				},
				dirContext: []string{cand.path},
			})
			continue
		}
		if cand.cleanIfNoDir {
			resolvedLeaves[cand.path] = cand.survivingSide
			markDirAncestors(cand.path)
			continue
		}
		var tent []PathAssignment
		if cand.hasHead && st.materialize {
			tentativeLeaves[cand.path] = cand.head
			tent = []PathAssignment{{Path: cand.path, Present: true, Mode: cand.head.mode, ID: cand.head.id}}
		}
		kind := ConflictModifyDelete
		if !cand.hasStage1 {
			kind = ConflictMetadata
		}
		rawConflicts = append(rawConflicts, rawConflictRecord{
			conflict: Conflict{
				Kind:   kind,
				Path:   cand.path,
				Base:   stageIfPresent(cand.path, cand.stage1, cand.hasStage1),
				Ours:   stageIfPresent(cand.path, cand.head, cand.hasHead),
				Theirs: stageIfPresent(cand.path, cand.remote, cand.hasRemote),
			},
			tentativeEntries: tent,
		})
		markDirAncestors(cand.path)
	}

	// Demote any resolved leaf that collides with a surviving directory of another leaf.
	for p := range resolvedLeaves {
		if survivingDirs[p] {
			delete(resolvedLeaves, p)
			head, hasHead := oursLeaves[p]
			remote, hasRemote := theirsLeaves[p]
			rawConflicts = append(rawConflicts, rawConflictRecord{
				conflict: Conflict{
					Kind:   ConflictDirectoryFile,
					Path:   p,
					Ours:   stageIfPresent(p, head, hasHead),
					Theirs: stageIfPresent(p, remote, hasRemote),
				},
				dirContext: []string{p},
			})
		}
	}

	for p, spec := range resolvedLeaves {
		putLeafInState(p, spec, true)
	}
	for p, spec := range tentativeLeaves {
		if !survivingDirs[p] {
			putLeafInState(p, spec, false)
		}
	}

	unresolved, err := st.runPathResolver(ctx, rawConflicts)
	if err != nil {
		return TreeResult{}, err
	}
	slices.SortFunc(unresolved, func(a, b Conflict) int {
		return cmp.Compare(a.Path, b.Path)
	})
	rootTree, err := st.buildResultTree(ctx)
	if err != nil {
		return TreeResult{}, err
	}
	return TreeResult{
		Tree:                rootTree,
		Conflicts:           unresolved,
		Settlements:         st.settlements,
		MaterializedMarkers: st.materialize,
	}, nil
}

func stageIfPresent(path string, spec versionSpec, present bool) *StageEntry {
	if !present {
		return nil
	}
	return makeStagePtr(path, path, spec, false)
}

func validateStrategySeamResult(
	expectedFmt object.Format,
	seamName string,
	res StrategyResult,
) error {
	if !res.Status.Valid() {
		return &InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   seamName,
			Check:  "status",
			Detail: "strategy returned out-of-domain status",
		}
	}
	if res.Status == StrategyNotHandled {
		return nil
	}
	if res.Tree == nil {
		return &InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   seamName,
			Check:  "tree",
			Detail: "handled strategy result returned nil Tree",
		}
	}
	if res.Tree.Kind() != object.KindTree {
		return &InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   seamName,
			Check:  "tree_kind",
			Detail: "strategy result Tree does not report KindTree",
		}
	}
	if expectedFmt.Valid() && res.Tree.Format() != expectedFmt {
		return &InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   seamName,
			Check:  "format",
			Detail: "strategy result Tree format mismatches request format",
		}
	}
	if res.Tree.ID().IsAbsent() || (expectedFmt.Valid() && res.Tree.ID().Format() != expectedFmt) {
		return &InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   seamName,
			Check:  "tree_id",
			Detail: "strategy result Tree has absent or format-mismatched ID",
		}
	}
	for _, c := range res.Conflicts {
		if !c.Kind.Valid() {
			return &InvalidSeamAnswerError{
				Role:   "strategy",
				Seam:   seamName,
				Path:   c.Path,
				Check:  "conflict_kind",
				Detail: "strategy conflict has invalid ConflictKind",
			}
		}
		if c.Path == "" || strings.HasPrefix(c.Path, "/") || strings.HasSuffix(c.Path, "/") || strings.Contains(c.Path, "\x00") {
			return &InvalidSeamAnswerError{
				Role:   "strategy",
				Seam:   seamName,
				Path:   c.Path,
				Check:  "conflict_path",
				Detail: "strategy conflict has invalid path",
			}
		}
		hasStage := false
		for _, st := range []*StageEntry{c.Base, c.Ours, c.Theirs} {
			if st == nil {
				continue
			}
			hasStage = true
			if !st.Mode.Valid() || st.Mode == object.ModeDir {
				return &InvalidSeamAnswerError{
					Role:   "strategy",
					Seam:   seamName,
					Path:   c.Path,
					Check:  "stage_mode",
					Detail: "strategy conflict stage has invalid or directory mode",
				}
			}
			if st.ID.IsAbsent() || (expectedFmt.Valid() && st.ID.Format() != expectedFmt) {
				return &InvalidSeamAnswerError{
					Role:   "strategy",
					Seam:   seamName,
					Path:   c.Path,
					Check:  "stage_id",
					Detail: "strategy conflict stage has absent or format-mismatched ID",
				}
			}
		}
		if !hasStage {
			return &InvalidSeamAnswerError{
				Role:   "strategy",
				Seam:   seamName,
				Path:   c.Path,
				Check:  "empty_stages",
				Detail: "strategy conflict must populate at least one stage entry",
			}
		}
	}
	if res.Status == StrategyClean && !res.Clean() {
		return &InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   seamName,
			Check:  "clean_with_conflicts",
			Detail: "strategy reported clean status alongside unresolved conflicts",
		}
	}
	if res.Status == StrategyConflicted && res.Clean() {
		return &InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   seamName,
			Check:  "conflicted_without_conflicts",
			Detail: "strategy reported conflicted status without any unresolved conflicts",
		}
	}
	return nil
}

// RunStrategies tries each strategy in strategies in order against objs and the
// same initial request until one returns [StrategyClean], otherwise returning
// the [StrategyConflicted] result with the lowest `(unmerged entries +
// candidate tree differences)` count (with later attempts winning ties), or
// failing with [*StrategyFailedError] when none handled the merge.
func RunStrategies(
	ctx context.Context,
	objs object.Reader,
	strategies []Strategy,
	req StrategyRequest,
) (StrategyResult, []StrategyAttempt, error) {
	if ctx == nil {
		panic("merge: nil context.Context in RunStrategies is misuse")
	}
	if len(strategies) == 0 {
		return StrategyResult{}, nil, &InvalidMergeOptionsError{
			Option: "Strategies",
			Reason: "at least one strategy must be provided",
		}
	}
	for i, st := range strategies {
		if st == nil {
			return StrategyResult{}, nil, &InvalidMergeOptionsError{
				Option: fmt.Sprintf("Strategies[%d]", i),
				Reason: "strategy must not be nil",
			}
		}
		if ns, ok := st.(namedStrategyFunc); ok && ns.fn == nil {
			return StrategyResult{}, nil, &InvalidMergeOptionsError{
				Option: fmt.Sprintf("Strategies[%d]", i),
				Value:  ns.name,
				Reason: "nil NamedStrategy function",
			}
		}
	}

	var expectedFmt object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			expectedFmt = f.Format()
		}
	}
	if req.Ours != nil && !expectedFmt.Valid() && req.Ours.Format().Valid() {
		expectedFmt = req.Ours.Format()
	}

	if err := ctx.Err(); err != nil {
		return StrategyResult{}, nil, err
	}

	var refTree object.Tree
	if req.ScratchContext != nil {
		var err error
		refTree, err = req.ScratchContext.CandidateTree(ctx)
		if err != nil {
			return StrategyResult{}, nil, &StorageFailureError{
				Operation: "candidate_tree",
				Cause:     err,
			}
		}
	} else if req.Ours != nil {
		var err error
		refTree, err = bindRealCommitIfUnbound(req.Ours, objs).Tree(ctx)
		if err != nil {
			return StrategyResult{}, nil, object.AttachSourceErrorID(req.Ours.ID(), err)
		}
	}

	callCtx := ctx
	if len(strategies) > 1 {
		callCtx = withMultiStrategyRun(ctx)
	}

	var attempts []StrategyAttempt
	var bestRes StrategyResult
	hasBest := false
	bestScore := -1
	names := make([]string, len(strategies))
	for i, s := range strategies {
		names[i] = s.Name()
	}

	for _, strat := range strategies {
		if err := ctx.Err(); err != nil {
			return StrategyResult{}, attempts, err
		}
		res, err := strat.Merge(callCtx, objs, req)
		if err != nil {
			if errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) ||
				errors.Is(err, ErrProgramRefused) ||
				errors.Is(err, ErrInvalidSeamAnswer) ||
				errors.Is(err, ErrStorageFailure) ||
				(len(strategies) == 1 && errors.Is(err, ErrInvalidMergeOptions)) {
				return StrategyResult{}, attempts, err
			}
			var pr interface{ IsProgramRefusal() bool }
			if errors.As(err, &pr) && pr != nil && pr.IsProgramRefusal() {
				return StrategyResult{}, attempts, err
			}
			attempts = append(attempts, StrategyAttempt{
				Name:       strat.Name(),
				Status:     StrategyNotHandled,
				Diagnostic: err.Error(),
				Err:        err,
			})
			return StrategyResult{}, attempts, &StrategyFailedError{
				Strategies: []string{strat.Name()},
				Diagnostic: err.Error(),
				Attempts:   attempts,
				Cause:      err,
			}
		}

		if vErr := validateStrategySeamResult(expectedFmt, strat.Name(), res); vErr != nil {
			return StrategyResult{}, attempts, vErr
		}

		switch res.Status {
		case StrategyClean:
			attempts = append(attempts, StrategyAttempt{
				Name:       strat.Name(),
				Status:     StrategyClean,
				Diagnostic: res.Diagnostic,
			})
			return res, attempts, nil

		case StrategyConflicted:
			unmerged := len(res.HigherStages())
			diffCnt := 0
			if len(strategies) > 1 && refTree != nil {
				diffs, dErr := diff.Trees(ctx, refTree, res.Tree, diff.DefaultTreeWalkOptions())
				if dErr != nil {
					return StrategyResult{}, attempts, dErr
				}
				diffCnt = len(diffs)
			}
			score := unmerged + diffCnt
			attempts = append(attempts, StrategyAttempt{
				Name:          strat.Name(),
				Status:        StrategyConflicted,
				UnmergedCount: unmerged,
				DiffCount:     diffCnt,
				Diagnostic:    res.Diagnostic,
			})
			if !hasBest || score <= bestScore {
				hasBest = true
				bestScore = score
				bestRes = res
			}

		case StrategyNotHandled:
			attempts = append(attempts, StrategyAttempt{
				Name:       strat.Name(),
				Status:     StrategyNotHandled,
				Diagnostic: res.Diagnostic,
			})
		}
	}

	if hasBest {
		return bestRes, attempts, nil
	}
	return StrategyResult{}, attempts, &StrategyFailedError{
		Strategies: names,
		Diagnostic: "no merge strategy handled the merge",
		Attempts:   attempts,
	}
}
