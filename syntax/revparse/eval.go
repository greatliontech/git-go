package revparse

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
)

// Alternative describes a non-winning candidate match in an admitted category
// observed alongside a successful name or full-ID resolution.
type Alternative struct {
	Reference         reference.Name
	ResolvedReference reference.Name
	ID                object.ID
	Kind              object.Kind
	IsObjectPrefix    bool
}

// HistoryTruncation reports that a `@{<date>}` selector preceded all retained
// history entries and fell back to the earliest retained entry.
type HistoryTruncation struct {
	Truncated         bool
	EarliestTimestamp int64
	EarliestTZMinutes int
}

// ObjectResult holds the outcome of evaluating a single-object revision
// expression.
type ObjectResult struct {
	ID                object.ID
	Path              string
	Mode              object.Mode
	MatchedReference  reference.Name
	ResolvedReference reference.Name
	Alternatives      []Alternative
	HistoryTruncation HistoryTruncation
	PromisedCuts      []revision.PromisedCut
}

// RangeKind classifies the commit-walk selection form produced by a range or
// parent-set expression.
type RangeKind uint8

const (
	rangeInvalid RangeKind = iota
	// RangeTwoDot represents `A..B` (`B` reachable, `A` excluded).
	RangeTwoDot
	// RangeSymmetric represents `A...B` (`A` left, `B` right, merge bases excluded).
	RangeSymmetric
	// RangeNegative represents `^A` (`A` excluded, no implicit positive tip).
	RangeNegative
	// RangeAllParents represents `R^@` (all parents of `R` as positive tips).
	RangeAllParents
	// RangeCommitOnly represents `R^!` (`R` positive, all parents of `R` excluded).
	RangeCommitOnly
	// RangeExcludeParent represents `R^-n` (`R` positive, nth parent of `R` excluded).
	RangeExcludeParent
)

// Valid reports whether k is one of [RangeTwoDot]..[RangeExcludeParent].
func (k RangeKind) Valid() bool {
	return k >= RangeTwoDot && k <= RangeExcludeParent
}

// String returns the canonical name of k.
func (k RangeKind) String() string {
	switch k {
	case RangeTwoDot:
		return "two-dot"
	case RangeSymmetric:
		return "symmetric"
	case RangeNegative:
		return "negative"
	case RangeAllParents:
		return "all-parents"
	case RangeCommitOnly:
		return "commit-only"
	case RangeExcludeParent:
		return "exclude-parent"
	default:
		return "RangeKind(" + strconv.FormatUint(uint64(k), 10) + ")"
	}
}

// RangeResult holds the commit-walk definition, optional symmetric endpoint and
// merge-base data, shallow-boundary status, and absent promised-commit cuts
// produced by evaluating a range or parent-set expression.
type RangeResult struct {
	Kind         RangeKind
	Walk         revision.WalkDefinition
	Left         object.Commit
	Right        object.Commit
	MergeBases   []object.Commit
	Shallow      bool
	PromisedCuts []revision.PromisedCut
}

// SearchPredicateError wraps a commit-message predicate or regular-expression
// search failure with the [object.ID] of the commit being evaluated.
type SearchPredicateError struct {
	CommitID object.ID
	Err      error
}

// Error formats the commit message search predicate error message.
func (e *SearchPredicateError) Error() string {
	if e == nil {
		return "revparse: commit message predicate failed"
	}
	return fmt.Sprintf("revparse: message predicate failed on commit %s: %v", e.CommitID, e.Err)
}

// Unwrap returns the underlying predicate evaluation error.
func (e *SearchPredicateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Result holds either a single-object [ObjectResult] (`IsRange == false`) or a
// [RangeResult] (`IsRange == true`).
type Result struct {
	IsRange bool
	Object  ObjectResult
	Range   RangeResult
}

type evalContext struct {
	objs          object.Reader
	refs          reference.Reader
	opts          ResolveOptions
	format        object.Format
	exprStr       string
	resolvedDates map[*singleNode]int64
}

func hasRegexCompiler(c regex.Compiler) bool {
	if c == nil {
		return false
	}
	if fn, ok := c.(regex.CompilerFunc); ok && fn == nil {
		return false
	}
	return true
}

func collectUnresolvedDateNodes(n *singleNode, dst *[]*singleNode) {
	if n == nil {
		return
	}
	if n.base != nil {
		collectUnresolvedDateNodes(n.base, dst)
	}
	if n.kind == singleSelector && n.histMode == historyDateText {
		*dst = append(*dst, n)
	}
}

func validateEvalPreconditions(
	objs object.Reader,
	refs reference.Reader,
	expr Expression,
	opts ResolveOptions,
	requireObjectsForCaller bool,
) (object.Format, Dependency, error) {
	exprStr := expr.exprLabel()

	if !opts.AllowedForms.Valid() {
		return object.FormatUnset, 0, &revision.InvalidExpressionError{
			Expression: exprStr,
			Reason:     "invalid allowed form category mask",
		}
	}

	// 1. Form permission check ahead of option, dependency, and cancellation
	// checks.
	if err := expr.CheckAllowed(opts.AllowedForms); err != nil {
		return object.FormatUnset, 0, err
	}

	if !opts.Disambiguate.Valid() {
		return object.FormatUnset, 0, &revision.InvalidExpressionError{
			Expression: exprStr,
			Reason:     "invalid disambiguation hint",
		}
	}

	// 2. Dependency check across admitted categories ahead of cancellation and
	// dependency/repository access.
	var forms []FormInspection
	if expr.single != nil {
		forms = expr.single.inspected
	} else {
		forms = expr.rng.inspected
	}

	var admittedDeps Dependency
	for _, fi := range forms {
		for _, cd := range fi.CategoryDependencies {
			if cd.Category&opts.AllowedForms == 0 {
				continue
			}
			d := cd.Dependencies
			admittedDeps |= d
			if d.Has(DepObjects) {
				if objs == nil {
					return object.FormatUnset, 0, &revision.MissingDependencyError{
						Expression: exprStr,
						Operand:    fi.Operand,
						Form:       fi.Form,
						Dependency: "Objects",
					}
				}
				if (cd.Category == revision.FormShortID || cd.Category == revision.FormDescribeSpelling) && !hasPrefixCapability(objs) {
					return object.FormatUnset, 0, &revision.MissingDependencyError{
						Expression: exprStr,
						Operand:    fi.Operand,
						Form:       fi.Form,
						Dependency: "Objects",
					}
				}
			}
			if d.Has(DepReferences) {
				if refs == nil {
					return object.FormatUnset, 0, &revision.MissingDependencyError{
						Expression: exprStr,
						Operand:    fi.Operand,
						Form:       fi.Form,
						Dependency: "References",
					}
				}
				if fi.Form == ":/" {
					if _, ok := reference.UnwrapAs[reference.Scanner](refs); !ok {
						return object.FormatUnset, 0, &revision.MissingDependencyError{
							Expression: exprStr,
							Operand:    fi.Operand,
							Form:       fi.Form,
							Dependency: "References",
						}
					}
				}
			}
			if d.Has(DepHistory) && opts.History == nil {
				return object.FormatUnset, 0, &revision.MissingDependencyError{
					Expression: exprStr,
					Operand:    fi.Operand,
					Form:       fi.Form,
					Dependency: "History",
				}
			}
			if d.Has(DepIndex) && opts.Index == nil {
				return object.FormatUnset, 0, &revision.MissingDependencyError{
					Expression: exprStr,
					Operand:    fi.Operand,
					Form:       fi.Form,
					Dependency: "Index",
				}
			}
			if d.Has(DepTracking) && !hasTrackingSource(opts.Tracking) {
				return object.FormatUnset, 0, &revision.MissingDependencyError{
					Expression: exprStr,
					Operand:    fi.Operand,
					Form:       fi.Form,
					Dependency: "Tracking",
				}
			}
			if d.Has(DepDateParser) && !hasDateParser(opts.DateParser) {
				return object.FormatUnset, 0, &revision.MissingDependencyError{
					Expression: exprStr,
					Operand:    fi.Operand,
					Form:       fi.Form,
					Dependency: "DateParser",
				}
			}
			if d.Has(DepOperationNames) && !hasOperationNameSource(opts.OperationNames) {
				return object.FormatUnset, 0, &revision.MissingDependencyError{
					Expression: exprStr,
					Operand:    fi.Operand,
					Form:       fi.Form,
					Dependency: "OperationNames",
				}
			}
		}
	}

	if requireObjectsForCaller {
		admittedDeps |= DepObjects
		if objs == nil {
			return object.FormatUnset, 0, &revision.MissingDependencyError{
				Expression: exprStr,
				Form:       "^{commit}",
				Dependency: "Objects",
			}
		}
	}

	// Check hash-format agreement across expression and dependencies required by
	// admitted categories (ignoring FormatUnset).
	effectiveFmt := expr.format
	checkFmt := func(depFmt object.Format) error {
		if depFmt == object.FormatUnset {
			return nil
		}
		if !depFmt.Valid() {
			return &object.InvalidIDError{Format: depFmt}
		}
		if !effectiveFmt.Valid() {
			effectiveFmt = depFmt
			return nil
		}
		if depFmt != effectiveFmt {
			return &object.FormatMismatchError{Expected: effectiveFmt, Actual: depFmt}
		}
		return nil
	}
	if admittedDeps.Has(DepObjects) && objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
			if err := checkFmt(f.Format()); err != nil {
				return object.FormatUnset, 0, err
			}
		}
	}
	if admittedDeps.Has(DepReferences) && refs != nil {
		if f, ok := reference.UnwrapAs[reference.Formatter](refs); ok {
			if err := checkFmt(f.Format()); err != nil {
				return object.FormatUnset, 0, err
			}
		}
	}
	if admittedDeps.Has(DepIndex) && opts.Index != nil {
		if err := checkFmt(opts.Index.Format()); err != nil {
			return object.FormatUnset, 0, err
		}
	}
	if !effectiveFmt.Valid() {
		effectiveFmt = object.SHA1
	}
	return effectiveFmt, admittedDeps, nil
}

func prepareEvalContext(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	expr Expression,
	opts ResolveOptions,
	requireObjectsForCaller bool,
) (*evalContext, context.Context, error) {
	assertContext(ctx)
	exprStr := expr.exprLabel()
	effectiveFmt, _, err := validateEvalPreconditions(objs, refs, expr, opts, requireObjectsForCaller)
	if err != nil {
		return nil, nil, err
	}

	// 3. Check context cancellation after permission and missing-dependency checks
	// and before invoking any supplied dependency or accessing the repository.
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	// 4. Resolve any unparsed textual date selectors via opts.DateParser before
	// repository or history reads.
	var dateNodes []*singleNode
	if expr.single != nil {
		collectUnresolvedDateNodes(expr.single, &dateNodes)
	} else if expr.rng != nil {
		collectUnresolvedDateNodes(expr.rng.first, &dateNodes)
		collectUnresolvedDateNodes(expr.rng.second, &dateNodes)
	}
	var resolvedDates map[*singleNode]int64
	if len(dateNodes) > 0 {
		resolvedDates = make(map[*singleNode]int64, len(dateNodes))
		for _, dn := range dateNodes {
			ts, err := opts.DateParser.ParseDate(dn.histDateRaw)
			if err != nil {
				return nil, nil, &revision.InvalidExpressionError{
					Expression: exprStr,
					Operand:    dn.histDateRaw,
					Form:       "@{<date>}",
					Reason:     err.Error(),
				}
			}
			resolvedDates[dn] = ts
		}
	}

	opCtx := ctx
	if !opts.AllowPromisorFetch {
		opCtx = promisor.WithoutFetch(ctx)
	}
	return &evalContext{
		objs:          objs,
		refs:          refs,
		opts:          opts,
		format:        effectiveFmt,
		exprStr:       exprStr,
		resolvedDates: resolvedDates,
	}, opCtx, nil
}

func inferFormat(format object.Format, objs object.Reader, refs reference.Reader, idx index.Reader) object.Format {
	if format != object.FormatUnset {
		return format
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format() != object.FormatUnset {
			return f.Format()
		}
	}
	if refs != nil {
		if f, ok := reference.UnwrapAs[reference.Formatter](refs); ok && f.Format() != object.FormatUnset {
			return f.Format()
		}
	}
	if idx != nil && idx.Format() != object.FormatUnset {
		return idx.Format()
	}
	return object.SHA1
}

// Eval evaluates expr against objs, refs, and opts, returning either a
// single-object [ObjectResult] or a [RangeResult].
func Eval(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	expr Expression,
	opts ResolveOptions,
) (Result, error) {
	ec, opCtx, err := prepareEvalContext(ctx, objs, refs, expr, opts, false)
	if err != nil {
		return Result{}, err
	}
	if expr.IsRange() {
		rRes, rErr := ec.evalRange(opCtx, expr.rng)
		if rErr != nil {
			return Result{}, rErr
		}
		return Result{IsRange: true, Range: rRes}, nil
	}
	oRes, oErr := ec.evalSingle(opCtx, expr.single, ec.opts.Disambiguate)
	if oErr != nil {
		if len(oRes.PromisedCuts) > 0 {
			return Result{Object: ObjectResult{PromisedCuts: oRes.PromisedCuts}}, oErr
		}
		return Result{}, oErr
	}
	return Result{Object: oRes}, nil
}

// Resolve parses input for format (inferring format from objs, refs, or
// opts.Index when format is [object.FormatUnset], defaulting to [object.SHA1])
// and evaluates the resulting [Expression].
func Resolve(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	format object.Format,
	input string,
	opts ResolveOptions,
) (Result, error) {
	assertContext(ctx)
	fmtUse := inferFormat(format, objs, refs, opts.Index)
	expr, err := ParseWithOptions(fmtUse, input, ParseOptions{AllowedForms: opts.AllowedForms})
	if err != nil {
		return Result{}, err
	}
	return Eval(ctx, objs, refs, expr, opts)
}

func resolveObjectWithHint(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	expr Expression,
	opts ResolveOptions,
	outerHint revision.DisambiguationHint,
) (ObjectResult, error) {
	assertContext(ctx)
	if !opts.AllowedForms.Valid() {
		return ObjectResult{}, &revision.InvalidExpressionError{
			Expression: expr.exprLabel(),
			Reason:     "invalid allowed form category mask",
		}
	}
	if err := expr.CheckAllowed(opts.AllowedForms); err != nil {
		return ObjectResult{}, err
	}
	if expr.IsRange() {
		return ObjectResult{}, &revision.InvalidExpressionError{
			Expression: expr.exprLabel(),
			Reason:     "expected single-object revision expression, got range",
		}
	}
	ec, opCtx, err := prepareEvalContext(ctx, objs, refs, expr, opts, false)
	if err != nil {
		return ObjectResult{}, err
	}
	oRes, oErr := ec.evalSingle(opCtx, expr.single, outerHint)
	if oErr != nil {
		if len(oRes.PromisedCuts) > 0 {
			return ObjectResult{PromisedCuts: oRes.PromisedCuts}, oErr
		}
		return ObjectResult{}, oErr
	}
	return oRes, nil
}

// ResolveObject evaluates expr as a single-object revision, failing with
// [*revision.InvalidExpressionError] if expr is a range or parent-set
// expression.
func ResolveObject(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	expr Expression,
	opts ResolveOptions,
) (ObjectResult, error) {
	return resolveObjectWithHint(ctx, objs, refs, expr, opts, opts.Disambiguate)
}

// ResolveCommit evaluates expr as a single-object revision under top-level
// [revision.HintCommittish] disambiguation (preserving
// [ResolveOptions.Disambiguate] for nested context-resetting peel operators)
// and peels the resolved object to an [object.Commit].
func ResolveCommit(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	expr Expression,
	opts ResolveOptions,
) (object.Commit, ObjectResult, error) {
	assertContext(ctx)
	if !opts.AllowedForms.Valid() {
		return nil, ObjectResult{}, &revision.InvalidExpressionError{
			Expression: expr.exprLabel(),
			Reason:     "invalid allowed form category mask",
		}
	}
	if err := expr.CheckAllowed(opts.AllowedForms); err != nil {
		return nil, ObjectResult{}, err
	}
	if expr.IsRange() {
		return nil, ObjectResult{}, &revision.InvalidExpressionError{
			Expression: expr.exprLabel(),
			Reason:     "expected single-object revision expression, got range",
		}
	}
	ec, opCtx, err := prepareEvalContext(ctx, objs, refs, expr, opts, true)
	if err != nil {
		return nil, ObjectResult{}, err
	}
	oRes, oErr := ec.evalSingle(opCtx, expr.single, revision.HintCommittish)
	if oErr != nil {
		if len(oRes.PromisedCuts) > 0 {
			return nil, ObjectResult{PromisedCuts: oRes.PromisedCuts}, oErr
		}
		return nil, ObjectResult{}, oErr
	}
	boundObj, lErr := ec.loadBoundObject(opCtx, oRes.ID)
	if lErr != nil {
		return nil, ObjectResult{}, lErr
	}
	commitObj, pErr := revision.PeelToCommit(opCtx, boundObj)
	if pErr != nil {
		return nil, ObjectResult{}, pErr
	}
	return commitObj, oRes, nil
}

// ResolveRange evaluates expr as a range or parent-set commit-walk selection,
// failing with [*revision.InvalidExpressionError] if expr is a single-object
// expression.
func ResolveRange(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	expr Expression,
	opts ResolveOptions,
) (RangeResult, error) {
	assertContext(ctx)
	if !opts.AllowedForms.Valid() {
		return RangeResult{}, &revision.InvalidExpressionError{
			Expression: expr.exprLabel(),
			Reason:     "invalid allowed form category mask",
		}
	}
	if err := expr.CheckAllowed(opts.AllowedForms); err != nil {
		return RangeResult{}, err
	}
	if !expr.IsRange() {
		return RangeResult{}, &revision.InvalidExpressionError{
			Expression: expr.exprLabel(),
			Reason:     "expected range or parent-set expression, got single-object revision",
		}
	}
	ec, opCtx, err := prepareEvalContext(ctx, objs, refs, expr, opts, false)
	if err != nil {
		return RangeResult{}, err
	}
	return ec.evalRange(opCtx, expr.rng)
}

type blobExprResolver struct {
	objs object.Reader
	refs reference.Reader
	opts ResolveOptions
}

func (r blobExprResolver) CheckBlobExpression(
	format object.Format,
	expr string,
	allowed revision.FormCategory,
) error {
	parsed, err := ParseWithOptions(format, expr, ParseOptions{AllowedForms: allowed})
	if err != nil {
		return err
	}
	if parsed.IsRange() {
		return &revision.InvalidExpressionError{
			Expression: parsed.exprLabel(),
			Reason:     "expected single-object revision expression, got range",
		}
	}
	callOpts := r.opts
	callOpts.AllowedForms = allowed
	callOpts.Disambiguate = revision.HintBlob
	_, _, err = validateEvalPreconditions(r.objs, r.refs, parsed, callOpts, false)
	return err
}

func (r blobExprResolver) ResolveBlobExpression(
	ctx context.Context,
	format object.Format,
	expr string,
	allowed revision.FormCategory,
) (revision.BlobExpressionResult, error) {
	assertContext(ctx)
	parsed, err := ParseWithOptions(format, expr, ParseOptions{AllowedForms: allowed})
	if err != nil {
		return revision.BlobExpressionResult{}, err
	}
	callOpts := r.opts
	callOpts.AllowedForms = allowed
	objRes, err := resolveObjectWithHint(ctx, r.objs, r.refs, parsed, callOpts, revision.HintBlob)
	if err != nil {
		return revision.BlobExpressionResult{}, err
	}
	if r.objs != nil && objRes.ID.IsSet() && !objRes.ID.IsNull() {
		opCtx := ctx
		if !callOpts.AllowPromisorFetch {
			opCtx = promisor.WithoutFetch(ctx)
		}
		obj, oErr := r.objs.Object(opCtx, objRes.ID)
		if oErr == nil {
			return revision.BlobExpressionResult{
				ID:        objRes.ID,
				Kind:      obj.Kind(),
				KindKnown: true,
			}, nil
		}
		if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
			return revision.BlobExpressionResult{ID: objRes.ID}, nil
		}
		return revision.BlobExpressionResult{}, object.AttachSourceErrorID(objRes.ID, oErr)
	}
	return revision.BlobExpressionResult{ID: objRes.ID}, nil
}

// NewBlobExpressionResolver constructs a [revision.BlobExpressionResolver] that
// evaluates Pack Protocol v2 `"sparse:oid=<value>"` expressions under
// [revision.HintBlob] and the caller's allowed [revision.FormCategory] mask.
func NewBlobExpressionResolver(
	objs object.Reader,
	refs reference.Reader,
	opts ResolveOptions,
) revision.BlobExpressionResolver {
	return blobExprResolver{
		objs: objs,
		refs: refs,
		opts: opts,
	}
}

func (ec *evalContext) loadBoundObject(ctx context.Context, id object.ID) (object.Object, error) {
	if !id.IsSet() || id.IsNull() {
		return nil, &object.MissingObjectError{ID: id}
	}
	obj, err := ec.objs.Object(ctx, id)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	return object.BindReader(obj, ec.objs), nil
}

func (ec *evalContext) attachUnknownProvenance(err error, operand, form string) error {
	var unk *revision.UnknownRevisionError
	if errors.As(err, &unk) {
		cp := *unk
		if cp.Expression == "" {
			cp.Expression = ec.exprStr
		}
		if cp.Operand == "" {
			cp.Operand = operand
		}
		if cp.Form == "" {
			cp.Form = form
		}
		return &cp
	}
	return err
}

func mergePromisedCuts(slicesIn ...[]revision.PromisedCut) []revision.PromisedCut {
	var byID map[object.ID]revision.PromisedCut
	for _, s := range slicesIn {
		for _, c := range s {
			if !c.ID.IsSet() || c.ID.IsNull() {
				continue
			}
			if byID == nil {
				byID = make(map[object.ID]revision.PromisedCut)
			}
			prev := byID[c.ID]
			byID[c.ID] = revision.PromisedCut{
				ID:       c.ID,
				Started:  prev.Started || c.Started,
				Excluded: prev.Excluded || c.Excluded,
			}
		}
	}
	if len(byID) == 0 {
		return nil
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

func extractPromisedID(err error, fallbackID object.ID) (object.ID, bool) {
	if !errors.Is(err, promisor.ErrPromised) {
		return object.ID{}, false
	}
	var pe *promisor.PromisedError
	if errors.As(err, &pe) && pe.ID.IsSet() && !pe.ID.IsNull() {
		return pe.ID, true
	}
	return fallbackID, fallbackID.IsSet() && !fallbackID.IsNull()
}

func (ec *evalContext) evalSingle(
	ctx context.Context,
	n *singleNode,
	hint revision.DisambiguationHint,
) (ObjectResult, error) {
	switch n.kind {
	case singleLiteralID:
		return ObjectResult{ID: n.literalID}, nil

	case singleShortID:
		id, err := resolveShortPrefix(ctx, ec.objs, ec.format, n.shortHex, hint, ec.exprStr, n.operand)
		if err != nil {
			return ObjectResult{}, err
		}
		return ObjectResult{ID: id}, nil

	case singleDirectRef:
		return resolveDirectRef(ctx, ec.refs, n.refName, ec.exprStr, n.operand)

	case singleImplicitHEAD, singleAt:
		return resolveDirectRef(ctx, ec.refs, reference.MustNewName("HEAD"), ec.exprStr, n.operand)

	case singleOperationName:
		id, ok := ec.opts.OperationNames.LookupOperationName(n.opName)
		if !ok || !id.IsSet() || id.IsNull() {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       n.opName.String(),
				Reason:     "operation-state name not present",
			}
		}
		return ObjectResult{ID: id}, nil

	case singleAmbiguous:
		return ec.evalAmbiguous(ctx, n, hint)

	case singlePriorCheckout:
		return ec.evalPriorCheckout(ctx, n)

	case singleSelector:
		return ec.evalSelector(ctx, n)

	case singleIndexPath:
		return ec.evalIndexPath(ctx, n)

	case singleGlobalSearch:
		return ec.evalGlobalSearch(ctx, n)

	case singleParentStep:
		baseRes, err := ec.evalSingle(ctx, n.base, revision.HintCommittish)
		if err != nil {
			return baseRes, err
		}
		boundObj, err := ec.loadBoundObject(ctx, baseRes.ID)
		if err != nil {
			return ObjectResult{}, err
		}
		commitObj, err := revision.PeelToCommit(ctx, boundObj)
		if err != nil {
			return ObjectResult{}, err
		}
		outCommit, err := revision.StepParent(ctx, commitObj, n.stepN)
		if err != nil {
			return ObjectResult{}, ec.attachUnknownProvenance(err, n.operand, "^")
		}
		return ObjectResult{
			ID:           outCommit.ID(),
			PromisedCuts: baseRes.PromisedCuts,
		}, nil

	case singleAncestorStep:
		baseRes, err := ec.evalSingle(ctx, n.base, revision.HintCommittish)
		if err != nil {
			return baseRes, err
		}
		boundObj, err := ec.loadBoundObject(ctx, baseRes.ID)
		if err != nil {
			return ObjectResult{}, err
		}
		commitObj, err := revision.PeelToCommit(ctx, boundObj)
		if err != nil {
			return ObjectResult{}, err
		}
		outCommit, err := revision.StepAncestor(ctx, commitObj, n.stepN)
		if err != nil {
			return ObjectResult{}, ec.attachUnknownProvenance(err, n.operand, "~")
		}
		return ObjectResult{
			ID:           outCommit.ID(),
			PromisedCuts: baseRes.PromisedCuts,
		}, nil

	case singlePeelStep:
		subHint := ec.opts.Disambiguate
		switch n.peel {
		case PeelCommit:
			subHint = revision.HintCommittish
		case PeelTree:
			subHint = revision.HintTreeish
		}
		baseRes, err := ec.evalSingle(ctx, n.base, subHint)
		if err != nil {
			return baseRes, err
		}
		boundObj, err := ec.loadBoundObject(ctx, baseRes.ID)
		if err != nil {
			return ObjectResult{}, err
		}
		var peeled object.Object
		switch n.peel {
		case PeelEmpty:
			peeled, err = revision.PeelNonTag(ctx, boundObj)
		case PeelObject:
			peeled, err = revision.PeelObject(ctx, boundObj)
		case PeelCommit:
			peeled, err = revision.PeelToKind(ctx, boundObj, object.KindCommit)
		case PeelTree:
			peeled, err = revision.PeelToKind(ctx, boundObj, object.KindTree)
		case PeelBlob:
			peeled, err = revision.PeelToKind(ctx, boundObj, object.KindBlob)
		case PeelTag:
			peeled, err = revision.PeelToKind(ctx, boundObj, object.KindTag)
		default:
			return ObjectResult{}, &revision.InvalidExpressionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Reason:     "unknown peel kind",
			}
		}
		if err != nil {
			return ObjectResult{}, err
		}
		out := ObjectResult{
			ID:           peeled.ID(),
			PromisedCuts: baseRes.PromisedCuts,
		}
		if peeled.ID() == baseRes.ID {
			out.Path = baseRes.Path
			out.Mode = baseRes.Mode
		}
		return out, nil

	case singleMessageSearchStep:
		return ec.evalAnchoredSearch(ctx, n)

	case singleTreePath:
		baseRes, err := ec.evalSingle(ctx, n.base, revision.HintTreeish)
		if err != nil {
			return baseRes, err
		}
		boundObj, err := ec.loadBoundObject(ctx, baseRes.ID)
		if err != nil {
			return ObjectResult{}, err
		}
		treeObj, err := revision.PeelToTree(ctx, boundObj)
		if err != nil {
			return ObjectResult{}, err
		}
		var pathRes revision.TreePathResult
		var resolvedPath string
		if n.literalComps {
			pathRes, err = revision.LookupTreeComponents(ctx, treeObj, n.components)
			resolvedPath = strings.Join(n.components, "/")
		} else {
			pathRes, err = revision.LookupTreePathWithPrefix(ctx, treeObj, ec.opts.CommandPrefix, n.path)
			if err == nil {
				if comps, _, pErr := revision.ResolveTreePrefixPath(ec.opts.CommandPrefix, n.path); pErr == nil {
					resolvedPath = strings.Join(comps, "/")
				} else {
					resolvedPath = strings.TrimSuffix(n.path, "/")
				}
			}
		}
		if err != nil {
			return ObjectResult{}, ec.attachUnknownProvenance(err, n.path, ":")
		}
		return ObjectResult{
			ID:           pathRes.ID,
			Path:         resolvedPath,
			Mode:         pathRes.Mode,
			PromisedCuts: baseRes.PromisedCuts,
		}, nil

	default:
		return ObjectResult{}, &revision.InvalidExpressionError{
			Expression: ec.exprStr,
			Reason:     "unknown revision expression node",
		}
	}
}

func (ec *evalContext) evalIndexPath(ctx context.Context, n *singleNode) (ObjectResult, error) {
	lookupPath := n.path
	if strings.HasPrefix(lookupPath, "./") || strings.HasPrefix(lookupPath, "../") {
		comps, requireDir, err := revision.ResolveTreePrefixPath(ec.opts.CommandPrefix, lookupPath)
		if err != nil {
			return ObjectResult{}, ec.attachUnknownProvenance(err, n.operand, ":<path>")
		}
		if requireDir || len(comps) == 0 {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       ":<path>",
				Reason:     "directory path does not name an index blob entry",
			}
		}
		lookupPath = strings.Join(comps, "/")
	}

	snap, err := ec.opts.Index.ReadIndex(ctx)
	if err != nil {
		return ObjectResult{}, err
	}
	if snap.Index == nil {
		return ObjectResult{}, &revision.UnknownRevisionError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Form:       ":<path>",
			Reason:     "index snapshot is absent",
		}
	}
	entry, ok := snap.Index.EntryStage(lookupPath, index.Stage(n.stage))
	if !ok || entry.Mode == object.ModeDir {
		return ObjectResult{}, &revision.UnknownRevisionError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Form:       ":<path>",
			Reason:     "path and stage not found in index",
		}
	}
	return ObjectResult{
		ID:   entry.ID,
		Path: lookupPath,
		Mode: entry.Mode,
	}, nil
}

type compiledCommitSearch struct {
	hasPred      bool
	pred         revision.MessagePredicate
	matcher      regex.Matcher
	emptyPattern bool
	invert       bool
}

func (ec *evalContext) compileSearch(ctx context.Context, n *singleNode) (compiledCommitSearch, error) {
	if n.hasPred {
		return compiledCommitSearch{
			hasPred: true,
			pred:    n.predicate,
			invert:  n.invert,
		}, nil
	}
	if !hasRegexCompiler(ec.opts.RegexCompiler) {
		return compiledCommitSearch{}, &regex.CapabilityUnavailableError{
			Capability: "compiler",
			Dialect:    regex.DialectERE,
			Detail:     "revision message search requires RegexCompiler",
		}
	}
	if n.pattern == "" {
		return compiledCommitSearch{
			emptyPattern: true,
			invert:       n.invert,
		}, nil
	}
	m, err := ec.opts.RegexCompiler.Compile(ctx, n.pattern, regex.CompileOptions{
		Dialect:         regex.DialectERE,
		CaseInsensitive: false,
		Newline:         false,
		Locale:          regex.EffectiveLocale(string(ec.opts.RegexLocale)),
		Origin:          "revparse",
	})
	if err != nil {
		return compiledCommitSearch{}, err
	}
	return compiledCommitSearch{
		matcher: regex.Serialize(m),
		invert:  n.invert,
	}, nil
}

func (cs compiledCommitSearch) matchesCommit(ctx context.Context, commit object.Commit) (bool, error) {
	if _, err := commit.Committer(ctx); err != nil {
		return false, object.AttachSourceErrorID(commit.ID(), err)
	}
	raw, err := object.ReadAll(ctx, commit)
	if err != nil {
		return false, object.AttachSourceErrorID(commit.ID(), err)
	}
	_, body, hasSep := bytes.Cut(raw, []byte("\n\n"))

	if cs.hasPred {
		var arg []byte
		if hasSep {
			arg = bytes.Clone(body)
		}
		matched, pErr := cs.pred.MatchMessage(ctx, arg)
		if pErr != nil {
			return false, &SearchPredicateError{
				CommitID: commit.ID(),
				Err:      object.AttachSourceErrorID(commit.ID(), pErr),
			}
		}
		if cs.invert {
			return !matched, nil
		}
		return matched, nil
	}

	if cs.emptyPattern {
		if !cs.invert {
			return true, nil
		}
		return !hasSep, nil
	}

	if !hasSep {
		return cs.invert, nil
	}
	mRes, mErr := cs.matcher.Search(ctx, regex.NewRequest(string(body)))
	if mErr != nil {
		return false, &SearchPredicateError{
			CommitID: commit.ID(),
			Err:      object.AttachSourceErrorID(commit.ID(), mErr),
		}
	}
	if cs.invert {
		return !mRes.Matched, nil
	}
	return mRes.Matched, nil
}

type searchQueueItem struct {
	commit       object.Commit
	committerSec int64
	seq          uint64
}

type searchPrioQueue struct {
	items []searchQueueItem
	seq   uint64
}

func searchItemHigherPriority(a, b searchQueueItem) bool {
	return cmp.Or(cmp.Compare(b.committerSec, a.committerSec), cmp.Compare(a.seq, b.seq)) < 0
}

func (pq *searchPrioQueue) push(c object.Commit, committerSec int64) {
	item := searchQueueItem{
		commit:       c,
		committerSec: committerSec,
		seq:          pq.seq,
	}
	pq.seq++
	pq.items = append(pq.items, item)
	i := len(pq.items) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if !searchItemHigherPriority(pq.items[i], pq.items[parent]) {
			break
		}
		pq.items[i], pq.items[parent] = pq.items[parent], pq.items[i]
		i = parent
	}
}

func (pq *searchPrioQueue) pop() (object.Commit, bool) {
	if len(pq.items) == 0 {
		return nil, false
	}
	top := pq.items[0].commit
	last := len(pq.items) - 1
	pq.items[0] = pq.items[last]
	pq.items = pq.items[:last]
	i := 0
	for {
		left := 2*i + 1
		if left >= len(pq.items) {
			break
		}
		best := left
		right := left + 1
		if right < len(pq.items) && searchItemHigherPriority(pq.items[right], pq.items[left]) {
			best = right
		}
		if !searchItemHigherPriority(pq.items[best], pq.items[i]) {
			break
		}
		pq.items[i], pq.items[best] = pq.items[best], pq.items[i]
		i = best
	}
	return top, true
}

func (ec *evalContext) peelSeedForSearch(
	ctx context.Context,
	tracker *revision.GraphTracker,
	targetID object.ID,
	skipNonCommit bool,
) (object.Commit, []revision.PromisedCut, bool, error) {
	if !targetID.IsSet() || targetID.IsNull() {
		if skipNonCommit {
			return nil, nil, false, nil
		}
		return nil, nil, false, &object.MissingObjectError{ID: targetID}
	}
	obj, err := ec.objs.Object(ctx, targetID)
	if err != nil {
		if promID, isProm := extractPromisedID(err, targetID); isProm {
			if lazyC, lErr := revision.LazyCommit(promID, ec.objs); lErr == nil {
				_, _ = tracker.ProbePresent(ctx, lazyC, true, false)
			}
			return nil, []revision.PromisedCut{{ID: promID, Started: true}}, false, nil
		}
		return nil, nil, false, object.AttachSourceErrorID(targetID, err)
	}
	bound := object.BindReader(obj, ec.objs)
	untagged, pErr := revision.PeelNonTag(ctx, bound)
	if pErr != nil {
		if promID, isProm := extractPromisedID(pErr, targetID); isProm {
			if lazyC, lErr := revision.LazyCommit(promID, ec.objs); lErr == nil {
				_, _ = tracker.ProbePresent(ctx, lazyC, true, false)
			}
			return nil, []revision.PromisedCut{{ID: promID, Started: true}}, false, nil
		}
		return nil, nil, false, pErr
	}
	if untagged.Kind() != object.KindCommit {
		if skipNonCommit {
			return nil, nil, false, nil
		}
		return nil, nil, false, &object.UnexpectedObjectTypeError{
			ID:       untagged.ID(),
			Expected: object.KindCommit,
			Actual:   untagged.Kind(),
		}
	}
	return untagged.(object.Commit), nil, true, nil
}

func (ec *evalContext) runCommitSearch(
	ctx context.Context,
	tracker *revision.GraphTracker,
	seeds []object.Commit,
	priorCuts []revision.PromisedCut,
	cs compiledCommitSearch,
	operandStr, formStr string,
) (ObjectResult, error) {
	var pq searchPrioQueue
	seen := make(map[object.ID]struct{}, len(seeds))
	var directCuts []revision.PromisedCut

	for _, s := range seeds {
		sid := s.ID()
		if _, dup := seen[sid]; dup {
			continue
		}
		seen[sid] = struct{}{}
		ts, present, err := tracker.CommitterTime(ctx, s, true, false)
		if err != nil {
			return ObjectResult{}, err
		}
		if !present {
			continue
		}
		pq.push(s, ts)
	}

	for {
		if err := ctx.Err(); err != nil {
			return ObjectResult{}, err
		}
		cur, ok := pq.pop()
		if !ok {
			break
		}

		parents, present, err := tracker.ExpandParents(ctx, cur, revision.ExpandParentsOptions{
			Started:     true,
			CheckCycles: true,
		})
		if err != nil {
			return ObjectResult{}, err
		}
		if !present {
			continue
		}

		matched, mErr := cs.matchesCommit(ctx, cur)
		if mErr != nil {
			if promID, isProm := extractPromisedID(mErr, cur.ID()); isProm {
				directCuts = append(directCuts, revision.PromisedCut{ID: promID, Started: true})
				if lazyC, lErr := revision.LazyCommit(promID, ec.objs); lErr == nil {
					_, _ = tracker.ProbePresent(ctx, lazyC, true, false)
				}
				continue
			}
			return ObjectResult{}, mErr
		}
		if matched {
			cuts := mergePromisedCuts(priorCuts, directCuts, tracker.PromisedCuts())
			return ObjectResult{
				ID:           cur.ID(),
				PromisedCuts: cuts,
			}, nil
		}

		for _, p := range parents {
			pid := p.ID()
			if _, dup := seen[pid]; dup {
				continue
			}
			seen[pid] = struct{}{}
			ts, pPresent, tErr := tracker.CommitterTime(ctx, p, true, false)
			if tErr != nil {
				return ObjectResult{}, tErr
			}
			if !pPresent {
				continue
			}
			pq.push(p, ts)
		}
	}

	cuts := mergePromisedCuts(priorCuts, directCuts, tracker.PromisedCuts())
	return ObjectResult{PromisedCuts: cuts}, &revision.UnknownRevisionError{
		Expression: ec.exprStr,
		Operand:    operandStr,
		Form:       formStr,
		Reason:     "no commit message matched",
	}
}

func (ec *evalContext) evalAnchoredSearch(ctx context.Context, n *singleNode) (ObjectResult, error) {
	cs, err := ec.compileSearch(ctx, n)
	if err != nil {
		return ObjectResult{}, err
	}
	baseRes, err := ec.evalSingle(ctx, n.base, revision.HintCommittish)
	if err != nil {
		return baseRes, err
	}

	tracker := revision.NewGraphTracker()
	seedCommit, seedCuts, ok, err := ec.peelSeedForSearch(ctx, tracker, baseRes.ID, false)
	if err != nil {
		return ObjectResult{}, err
	}
	var seeds []object.Commit
	if ok {
		seeds = []object.Commit{seedCommit}
	}
	return ec.runCommitSearch(ctx, tracker, seeds, mergePromisedCuts(baseRes.PromisedCuts, seedCuts), cs, n.operand, "^{/}")
}

func (ec *evalContext) evalGlobalSearch(ctx context.Context, n *singleNode) (ObjectResult, error) {
	cs, err := ec.compileSearch(ctx, n)
	if err != nil {
		return ObjectResult{}, err
	}
	scanner, ok := reference.UnwrapAs[reference.Scanner](ec.refs)
	if !ok {
		return ObjectResult{}, &revision.MissingDependencyError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Form:       ":/",
			Dependency: "References",
		}
	}

	tracker := revision.NewGraphTracker()
	var seeds []object.Commit
	var seedCuts []revision.PromisedCut

	// 1. Seed HEAD first so equal-committer-time tie-breaking matches native
	// prepended linked-list insertion order.
	headName := reference.MustNewName("HEAD")
	if headRes, hErr := reference.Resolve(ctx, ec.refs, headName); hErr == nil {
		if !headRes.Unborn && headRes.ID.IsSet() && !headRes.ID.IsNull() {
			c, sCuts, hasCommit, pErr := ec.peelSeedForSearch(ctx, tracker, headRes.ID, true)
			if pErr != nil {
				return ObjectResult{}, pErr
			}
			seedCuts = append(seedCuts, sCuts...)
			if hasCommit {
				seeds = append(seeds, c)
			}
		}
	} else if !errors.Is(hErr, reference.ErrNotExist) {
		return ObjectResult{}, hErr
	}

	// 2. Collect scanned references in lexicographic order and seed in reverse
	// lexicographic order after HEAD.
	var scanned []reference.Ref
	if err := scanner.Each(ctx, "", func(r reference.Ref) error {
		if r.Broken {
			return &reference.CorruptError{Location: r.Name, Detail: r.BrokenDetail}
		}
		scanned = append(scanned, r)
		return nil
	}); err != nil {
		return ObjectResult{}, err
	}

	for i := len(scanned) - 1; i >= 0; i-- {
		r := scanned[i]
		if r.Name == "HEAD" {
			continue
		}
		var targetID object.ID
		if r.Value.IsDirect() {
			targetID = r.Value.TargetID()
		} else {
			res, rErr := reference.Resolve(ctx, ec.refs, r.ValidName)
			if rErr != nil {
				if errors.Is(rErr, reference.ErrNotExist) {
					continue
				}
				return ObjectResult{}, rErr
			}
			if res.Unborn {
				continue
			}
			targetID = res.ID
		}
		if !targetID.IsSet() || targetID.IsNull() {
			continue
		}
		c, sCuts, hasCommit, pErr := ec.peelSeedForSearch(ctx, tracker, targetID, true)
		if pErr != nil {
			return ObjectResult{}, pErr
		}
		seedCuts = append(seedCuts, sCuts...)
		if hasCommit {
			seeds = append(seeds, c)
		}
	}

	return ec.runCommitSearch(ctx, tracker, seeds, seedCuts, cs, n.operand, ":/")
}

func (ec *evalContext) resolveRangeEndpoint(
	ctx context.Context,
	tracker *revision.GraphTracker,
	n *singleNode,
	started, excluded bool,
) (object.Commit, []revision.PromisedCut, error) {
	res, err := ec.evalSingle(ctx, n, revision.HintCommittish)
	if err != nil {
		return nil, nil, err
	}
	obj, oErr := ec.objs.Object(ctx, res.ID)
	if oErr != nil {
		if promID, isProm := extractPromisedID(oErr, res.ID); isProm {
			lazyC, lErr := revision.LazyCommit(promID, ec.objs)
			if lErr != nil {
				return nil, nil, lErr
			}
			if _, pErr := tracker.ProbePresent(ctx, lazyC, started, excluded); pErr != nil {
				return nil, nil, pErr
			}
			cuts := mergePromisedCuts(res.PromisedCuts, []revision.PromisedCut{{
				ID:       promID,
				Started:  started,
				Excluded: excluded,
			}})
			return lazyC, cuts, nil
		}
		return nil, nil, object.AttachSourceErrorID(res.ID, oErr)
	}
	bound := object.BindReader(obj, ec.objs)
	commitObj, pErr := revision.PeelToCommit(ctx, bound)
	if pErr != nil {
		if promID, isProm := extractPromisedID(pErr, res.ID); isProm {
			lazyC, lErr := revision.LazyCommit(promID, ec.objs)
			if lErr != nil {
				return nil, nil, lErr
			}
			if _, prErr := tracker.ProbePresent(ctx, lazyC, started, excluded); prErr != nil {
				return nil, nil, prErr
			}
			cuts := mergePromisedCuts(res.PromisedCuts, []revision.PromisedCut{{
				ID:       promID,
				Started:  started,
				Excluded: excluded,
			}})
			return lazyC, cuts, nil
		}
		return nil, nil, pErr
	}
	if err := tracker.InspectCommits(ctx, commitObj); err != nil {
		return nil, nil, err
	}
	return commitObj, res.PromisedCuts, nil
}

func (ec *evalContext) collectEffectiveParentsForSet(
	ctx context.Context,
	commitR object.Commit,
) ([]object.Commit, error) {
	if _, err := revision.StepParent(ctx, commitR, 0); err != nil {
		return nil, err
	}
	var parents []object.Commit
	for idx := 1; ; idx++ {
		p, err := revision.StepParent(ctx, commitR, idx)
		if err != nil {
			if errors.Is(err, revision.ErrUnknownRevision) {
				break
			}
			return nil, err
		}
		parents = append(parents, p)
	}
	return parents, nil
}

func (ec *evalContext) evalRange(ctx context.Context, r *rangeNode) (RangeResult, error) {
	tracker := revision.NewGraphTracker()

	switch r.kind {
	case RangeTwoDot:
		excludeC, cutsA, err := ec.resolveRangeEndpoint(ctx, tracker, r.first, false, true)
		if err != nil {
			return RangeResult{}, err
		}
		startC, cutsB, err := ec.resolveRangeEndpoint(ctx, tracker, r.second, true, false)
		if err != nil {
			return RangeResult{}, err
		}
		cuts := mergePromisedCuts(cutsA, cutsB, tracker.PromisedCuts())
		return RangeResult{
			Kind: RangeTwoDot,
			Walk: revision.WalkDefinition{
				Starts:   []object.Commit{startC},
				Excludes: []object.Commit{excludeC},
			},
			Shallow:      tracker.Shallow(),
			PromisedCuts: cuts,
		}, nil

	case RangeSymmetric:
		leftC, cutsL, err := ec.resolveRangeEndpoint(ctx, tracker, r.first, true, false)
		if err != nil {
			return RangeResult{}, err
		}
		rightC, cutsR, err := ec.resolveRangeEndpoint(ctx, tracker, r.second, true, false)
		if err != nil {
			return RangeResult{}, err
		}
		mbRes, err := revision.MergeBases(ctx, leftC, rightC)
		if err != nil {
			return RangeResult{}, err
		}
		cuts := mergePromisedCuts(cutsL, cutsR, tracker.PromisedCuts(), mbRes.PromisedCuts)
		bases := slices.Clone(mbRes.Bases)
		return RangeResult{
			Kind: RangeSymmetric,
			Walk: revision.WalkDefinition{
				Excludes: bases,
				Symmetric: &revision.SymmetricPair{
					Left:  leftC,
					Right: rightC,
				},
			},
			Left:         leftC,
			Right:        rightC,
			MergeBases:   slices.Clone(bases),
			Shallow:      tracker.Shallow() || mbRes.Shallow,
			PromisedCuts: cuts,
		}, nil

	case RangeNegative:
		excludeC, cutsA, err := ec.resolveRangeEndpoint(ctx, tracker, r.first, false, true)
		if err != nil {
			return RangeResult{}, err
		}
		cuts := mergePromisedCuts(cutsA, tracker.PromisedCuts())
		return RangeResult{
			Kind: RangeNegative,
			Walk: revision.WalkDefinition{
				Excludes: []object.Commit{excludeC},
			},
			Shallow:      tracker.Shallow(),
			PromisedCuts: cuts,
		}, nil

	case RangeAllParents, RangeCommitOnly, RangeExcludeParent:
		baseRes, err := ec.evalSingle(ctx, r.first, revision.HintCommittish)
		if err != nil {
			return RangeResult{}, err
		}
		boundObj, err := ec.loadBoundObject(ctx, baseRes.ID)
		if err != nil {
			return RangeResult{}, err
		}
		commitR, err := revision.PeelToCommit(ctx, boundObj)
		if err != nil {
			return RangeResult{}, err
		}
		if err := tracker.InspectCommits(ctx, commitR); err != nil {
			return RangeResult{}, err
		}

		switch r.kind {
		case RangeAllParents:
			parents, pErr := ec.collectEffectiveParentsForSet(ctx, commitR)
			if pErr != nil {
				return RangeResult{}, pErr
			}
			return RangeResult{
				Kind: RangeAllParents,
				Walk: revision.WalkDefinition{
					Starts: parents,
				},
				Shallow:      tracker.Shallow(),
				PromisedCuts: baseRes.PromisedCuts,
			}, nil

		case RangeCommitOnly:
			parents, pErr := ec.collectEffectiveParentsForSet(ctx, commitR)
			if pErr != nil {
				return RangeResult{}, pErr
			}
			return RangeResult{
				Kind: RangeCommitOnly,
				Walk: revision.WalkDefinition{
					Starts:   []object.Commit{commitR},
					Excludes: parents,
				},
				Shallow:      tracker.Shallow(),
				PromisedCuts: baseRes.PromisedCuts,
			}, nil

		default: // RangeExcludeParent
			if _, zErr := revision.StepParent(ctx, commitR, 0); zErr != nil {
				return RangeResult{}, zErr
			}
			exclP, pErr := revision.StepParent(ctx, commitR, r.excludeN)
			if pErr != nil {
				return RangeResult{}, ec.attachUnknownProvenance(pErr, r.first.operand, "^-")
			}
			return RangeResult{
				Kind: RangeExcludeParent,
				Walk: revision.WalkDefinition{
					Starts:   []object.Commit{commitR},
					Excludes: []object.Commit{exclP},
				},
				Shallow:      tracker.Shallow(),
				PromisedCuts: baseRes.PromisedCuts,
			}, nil
		}

	default:
		return RangeResult{}, &revision.InvalidExpressionError{
			Expression: ec.exprStr,
			Reason:     "unknown range expression kind",
		}
	}
}
