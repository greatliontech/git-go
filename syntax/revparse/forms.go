package revparse

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

// CategoryDependency associates a single [revision.FormCategory] bit with the
// [Dependency] mask required if that category is admitted.
type CategoryDependency struct {
	Category     revision.FormCategory
	Dependencies Dependency
}

// FormInspection describes one semantic form node inside an [Expression],
// exposing all possible resolution categories (including lexical overlaps) and
// the dependencies of each category.
type FormInspection struct {
	Operand              string
	Form                 string
	Categories           revision.FormCategory
	CategoryDependencies []CategoryDependency
}

func cloneFormInspection(fi FormInspection) FormInspection {
	fi.CategoryDependencies = slices.Clone(fi.CategoryDependencies)
	return fi
}

// TrackingKind selects the branch-tracking relationship in a selector.
type TrackingKind uint8

const (
	// TrackingNone indicates no branch-tracking selector.
	TrackingNone TrackingKind = iota
	// TrackingUpstream selects `@{upstream}` / `@{u}`.
	TrackingUpstream
	// TrackingPush selects `@{push}`.
	TrackingPush
)

// Valid reports whether k is a defined [TrackingKind] value (including [TrackingNone]).
func (k TrackingKind) Valid() bool {
	return k <= TrackingPush
}

// String returns `"none"`, `"upstream"`, `"push"`, or `"TrackingKind(N)"`.
func (k TrackingKind) String() string {
	switch k {
	case TrackingNone:
		return "none"
	case TrackingUpstream:
		return "upstream"
	case TrackingPush:
		return "push"
	default:
		return "TrackingKind(" + strconv.FormatUint(uint64(k), 10) + ")"
	}
}

func (k TrackingKind) formLabel() string {
	switch k {
	case TrackingUpstream:
		return "@{upstream}"
	case TrackingPush:
		return "@{push}"
	default:
		return ""
	}
}

// PeelKind selects the target dereference mode of `R^{...}`.
type PeelKind uint8

const (
	peelInvalid PeelKind = iota
	// PeelEmpty dereferences tags until the first non-tag object (`R^{}`).
	PeelEmpty
	// PeelObject verifies object existence without dereferencing (`R^{object}`).
	PeelObject
	// PeelCommit dereferences tags to a commit (`R^{commit}`).
	PeelCommit
	// PeelTree dereferences tags and commits to a tree (`R^{tree}`).
	PeelTree
	// PeelBlob dereferences tags to a blob (`R^{blob}`).
	PeelBlob
	// PeelTag requires an annotated tag object without dereferencing (`R^{tag}`).
	PeelTag
)

// Valid reports whether k is one of [PeelEmpty]..[PeelTag].
func (k PeelKind) Valid() bool {
	return k >= PeelEmpty && k <= PeelTag
}

// String returns the canonical peel suffix for k (`"^{}"`, `"^{commit}"`, etc.).
func (k PeelKind) String() string {
	switch k {
	case PeelEmpty:
		return "^{}"
	case PeelObject:
		return "^{object}"
	case PeelCommit:
		return "^{commit}"
	case PeelTree:
		return "^{tree}"
	case PeelBlob:
		return "^{blob}"
	case PeelTag:
		return "^{tag}"
	default:
		return "PeelKind(" + strconv.FormatUint(uint64(k), 10) + ")"
	}
}

type selectorBaseKind uint8

const (
	baseZero selectorBaseKind = iota
	baseImplicitHEAD
	baseExplicitAt
	baseDirectRef
	baseRefSpelling
	basePriorCheckout
)

// SelectorBase identifies the starting reference or prior-checkout base of a
// tracking or reference-history selector.
type SelectorBase struct {
	kind     selectorBaseKind
	refName  reference.Name
	spelling string
	priorN   int
}

// IsZero reports whether b is the uninitialized zero [SelectorBase].
func (b SelectorBase) IsZero() bool {
	return b.kind == baseZero
}

// BaseHEAD returns the implicit `HEAD` base used when a selector omits a
// reference name (`@{0}`, `@{u}`).
func BaseHEAD() SelectorBase {
	return SelectorBase{kind: baseImplicitHEAD}
}

// BaseAt returns the explicit `@` selector base (`@@{0}`, `@@{u}`).
func BaseAt() SelectorBase {
	return SelectorBase{kind: baseExplicitAt}
}

// BaseReference constructs a direct literal [reference.Name] selector base that
// resolves without six-rule namespace expansion.
func BaseReference(name reference.Name) (SelectorBase, error) {
	raw := name.String()
	if name.IsZero() {
		return SelectorBase{}, &revision.InvalidExpressionError{
			Form:   "reference",
			Reason: "empty reference name",
		}
	}
	if _, err := reference.NewName(raw); err != nil {
		return SelectorBase{}, &revision.InvalidExpressionError{
			Operand: raw,
			Form:    "reference",
			Reason:  "invalid reference name framing",
		}
	}
	if isOperationSpelling(raw) {
		return SelectorBase{}, &revision.InvalidExpressionError{
			Operand: raw,
			Form:    "reference",
			Reason:  "operation-state pseudo-name is not a reference store name",
		}
	}
	return SelectorBase{
		kind:    baseDirectRef,
		refName: name,
	}, nil
}

// BaseSpelling constructs a six-rule Git reference-spelling selector base.
func BaseSpelling(spelling string) (SelectorBase, error) {
	if spelling == "" || strings.IndexByte(spelling, 0) >= 0 || strings.HasPrefix(spelling, "-") {
		return SelectorBase{}, &revision.InvalidExpressionError{
			Operand: spelling,
			Form:    "reference-spelling",
			Reason:  "invalid reference spelling",
		}
	}
	if strings.Contains(spelling, "@{") || strings.ContainsAny(spelling, ":~^") || isAmbiguousRefPath(spelling) {
		return SelectorBase{}, &revision.InvalidExpressionError{
			Operand: spelling,
			Form:    "reference-spelling",
			Reason:  "invalid reference spelling syntax",
		}
	}
	cats, _ := classifyRefSpellingForSelector(spelling)
	if cats == 0 {
		return SelectorBase{}, &revision.InvalidExpressionError{
			Operand: spelling,
			Form:    "reference-spelling",
			Reason:  "no valid reference candidate",
		}
	}
	return SelectorBase{
		kind:     baseRefSpelling,
		spelling: spelling,
	}, nil
}

// BasePriorCheckout constructs an `@{-n}` prior-checkout selector base (`n >= 1`).
func BasePriorCheckout(n int) (SelectorBase, error) {
	if n <= 0 {
		return SelectorBase{}, &revision.InvalidExpressionError{
			Operand: fmt.Sprintf("@{-%d}", n),
			Form:    "@{-n}",
			Reason:  "prior-checkout ordinal must be >= 1",
		}
	}
	return SelectorBase{
		kind:   basePriorCheckout,
		priorN: n,
	}, nil
}

func (b SelectorBase) operandString() string {
	switch b.kind {
	case baseImplicitHEAD:
		return "HEAD"
	case baseExplicitAt:
		return "@"
	case baseDirectRef:
		return b.refName.String()
	case baseRefSpelling:
		return b.spelling
	case basePriorCheckout:
		return fmt.Sprintf("@{-%d}", b.priorN)
	default:
		return ""
	}
}

func (b SelectorBase) appendInspections(dst []FormInspection, forTracking bool) []FormInspection {
	switch b.kind {
	case baseImplicitHEAD:
		return append(dst, FormInspection{
			Operand:    "HEAD",
			Form:       "HEAD",
			Categories: revision.FormSpecialName,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormSpecialName, Dependencies: DepReferences},
			},
		})
	case baseExplicitAt:
		return append(dst, FormInspection{
			Operand:    "@",
			Form:       "@",
			Categories: revision.FormSpecialName,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormSpecialName, Dependencies: DepReferences},
			},
		})
	case baseDirectRef:
		raw := b.refName.String()
		cat := revision.FormReferenceName
		if forTracking && raw == "HEAD" {
			cat = revision.FormSpecialName
		} else if refpolicy.IsRootName(raw) {
			cat = revision.FormSpecialName
		}
		return append(dst, FormInspection{
			Operand:    raw,
			Form:       raw,
			Categories: cat,
			CategoryDependencies: []CategoryDependency{
				{Category: cat, Dependencies: DepReferences},
			},
		})
	case baseRefSpelling:
		if forTracking {
			if b.spelling == "HEAD" {
				return append(dst, FormInspection{
					Operand:    "HEAD",
					Form:       "HEAD",
					Categories: revision.FormSpecialName,
					CategoryDependencies: []CategoryDependency{
						{Category: revision.FormSpecialName, Dependencies: DepReferences},
					},
				})
			}
			return append(dst, FormInspection{
				Operand:    b.spelling,
				Form:       b.spelling,
				Categories: revision.FormReferenceName,
				CategoryDependencies: []CategoryDependency{
					{Category: revision.FormReferenceName, Dependencies: DepReferences},
				},
			})
		}
		cats, catDeps := classifyRefSpellingForSelector(b.spelling)
		return append(dst, FormInspection{
			Operand:              b.spelling,
			Form:                 b.spelling,
			Categories:           cats,
			CategoryDependencies: catDeps,
		})
	case basePriorCheckout:
		op := fmt.Sprintf("@{-%d}", b.priorN)
		return append(dst, FormInspection{
			Operand:    op,
			Form:       "@{-n}",
			Categories: revision.FormReferenceHistory,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
			},
		})
	default:
		return dst
	}
}

type historySelectorMode uint8

const (
	historyNone historySelectorMode = iota
	historyOrdinal
	historyInstant
	historyDateText
)

type singleKind uint8

const (
	singleInvalid singleKind = iota
	singleLiteralID
	singleShortID
	singleDirectRef
	singleImplicitHEAD
	singleAt
	singleOperationName
	singleAmbiguous
	singlePriorCheckout
	singleSelector
	singleIndexPath
	singleGlobalSearch
	singleParentStep
	singleAncestorStep
	singlePeelStep
	singleMessageSearchStep
	singleTreePath
)

type singleNode struct {
	kind    singleKind
	operand string

	format    object.Format
	literalID object.ID
	shortHex  string
	refName   reference.Name
	opName    OperationName

	// Ambiguous lexical spelling metadata.
	spelling    string
	fullID      object.ID
	hasFullID   bool
	describeHex string
	hasDescribe bool
	ambigCats   revision.FormCategory
	ambigDeps   []CategoryDependency

	// Selector chain metadata (@{-n}, @{u}/@{push}, @{n}/@{date}).
	selBase     SelectorBase
	tracking    TrackingKind
	histMode    historySelectorMode
	histOrdinal int
	histInstant int64
	histDateRaw string
	priorN      int

	// Index / tree path metadata.
	stage        int
	path         string
	components   []string
	literalComps bool

	// Search / step metadata.
	base       *singleNode
	stepN      int
	peel       PeelKind
	pattern    string
	predicate  revision.MessagePredicate
	hasPred    bool
	invert     bool
	inspected  []FormInspection
	categories revision.FormCategory
}

type rangeNode struct {
	kind              RangeKind
	first             *singleNode
	firstSpelling     string
	hasFirstSpelling  bool
	second            *singleNode
	secondSpelling    string
	hasSecondSpelling bool
	excludeN          int
	inspected         []FormInspection
	categories        revision.FormCategory
}

// Expression is an immutable, concurrency-safe semantic revision expression
// constructed directly from typed operands or parsed via [Parse] / [ParseBytes]
// / [ParseWithOptions].
type Expression struct {
	format      object.Format
	spelling    string
	hasSpelling bool
	single      *singleNode
	rng         *rangeNode
}

// IsZero reports whether e is the uninitialized zero [Expression].
func (e Expression) IsZero() bool {
	return e.single == nil && e.rng == nil
}

// IsRange reports whether e represents a range, negative tip, or parent-set
// commit-walk selection rather than a single-object revision.
func (e Expression) IsRange() bool {
	return e.rng != nil
}

// RangeKind returns the [RangeKind] and true when e is a range, negative tip,
// or parent-set expression, or `(0, false)` when e is zero or a single-object
// expression.
func (e Expression) RangeKind() (RangeKind, bool) {
	if e.rng == nil {
		return 0, false
	}
	return e.rng.kind, true
}

// NegativeTarget returns the inner single-object [Expression] and true when e
// is a [RangeNegative] (`^<rev>`) expression, or `(Expression{}, false)`
// otherwise.
func (e Expression) NegativeTarget() (Expression, bool) {
	if e.rng == nil || e.rng.kind != RangeNegative || e.rng.first == nil {
		return Expression{}, false
	}
	return Expression{
		format:      e.format,
		spelling:    e.rng.firstSpelling,
		hasSpelling: e.rng.hasFirstSpelling,
		single:      e.rng.first,
	}, true
}

// RangeEndpoints returns the left and right child [Expression] values and true
// when e is a [RangeTwoDot] (`A..B`) or [RangeSymmetric] (`A...B`) expression,
// or `(Expression{}, Expression{}, false)` otherwise. Parsed ranges with an
// omitted endpoint yield an implicit `HEAD` child expression whose
// [Expression.Spelling] reports `("HEAD", true)`.
func (e Expression) RangeEndpoints() (first, second Expression, ok bool) {
	if e.rng == nil || (e.rng.kind != RangeTwoDot && e.rng.kind != RangeSymmetric) || e.rng.first == nil || e.rng.second == nil {
		return Expression{}, Expression{}, false
	}
	first = Expression{
		format:      e.format,
		spelling:    e.rng.firstSpelling,
		hasSpelling: e.rng.hasFirstSpelling,
		single:      e.rng.first,
	}
	second = Expression{
		format:      e.format,
		spelling:    e.rng.secondSpelling,
		hasSpelling: e.rng.hasSecondSpelling,
		single:      e.rng.second,
	}
	return first, second, true
}

// ParentSetTarget returns the target single-object [Expression], the excluded
// 1-based parent index (0 for [RangeAllParents] and [RangeCommitOnly], and
// `n >= 1` for [RangeExcludeParent]), and true when e is a parent-set
// expression, or `(Expression{}, 0, false)` otherwise.
func (e Expression) ParentSetTarget() (target Expression, excludedParent int, ok bool) {
	if e.rng == nil || e.rng.first == nil {
		return Expression{}, 0, false
	}
	switch e.rng.kind {
	case RangeAllParents, RangeCommitOnly:
		return Expression{
			format:      e.format,
			spelling:    e.rng.firstSpelling,
			hasSpelling: e.rng.hasFirstSpelling,
			single:      e.rng.first,
		}, 0, true
	case RangeExcludeParent:
		return Expression{
			format:      e.format,
			spelling:    e.rng.firstSpelling,
			hasSpelling: e.rng.hasFirstSpelling,
			single:      e.rng.first,
		}, e.rng.excludeN, true
	default:
		return Expression{}, 0, false
	}
}

// Spelling returns the original textual revision input and true when e was
// produced by [Parse], [ParseBytes], or [ParseWithOptions], or `("", false)`
// when e was constructed programmatically.
func (e Expression) Spelling() (string, bool) {
	if !e.hasSpelling {
		return "", false
	}
	return e.spelling, true
}

func (e Expression) exprLabel() string {
	if e.hasSpelling {
		return e.spelling
	}
	return ""
}

// Forms returns a defensive copy of the ordered [FormInspection] entries for
// every operand and operator in e.
func (e Expression) Forms() []FormInspection {
	var src []FormInspection
	switch {
	case e.single != nil:
		src = e.single.inspected
	case e.rng != nil:
		src = e.rng.inspected
	default:
		return nil
	}
	out := make([]FormInspection, len(src))
	for i, fi := range src {
		out[i] = cloneFormInspection(fi)
	}
	return out
}

// Categories returns the bitwise union of all [revision.FormCategory] bits
// present across [Expression.Forms].
func (e Expression) Categories() revision.FormCategory {
	switch {
	case e.single != nil:
		return e.single.categories
	case e.rng != nil:
		return e.rng.categories
	default:
		return 0
	}
}

// CheckAllowed verifies that allowed is a valid [revision.FormCategory] mask
// and that every form in e has at least one category admitted by allowed.
func (e Expression) CheckAllowed(allowed revision.FormCategory) error {
	if !allowed.Valid() {
		return &revision.InvalidExpressionError{
			Expression: e.exprLabel(),
			Reason:     "invalid allowed form category mask",
		}
	}
	if e.IsZero() {
		return &revision.InvalidExpressionError{
			Reason: "zero revision expression",
		}
	}
	var forms []FormInspection
	if e.single != nil {
		forms = e.single.inspected
	} else {
		forms = e.rng.inspected
	}
	for _, fi := range forms {
		if fi.Categories&allowed == 0 {
			return &revision.FormRefusedError{
				Expression: e.exprLabel(),
				Operand:    fi.Operand,
				Form:       fi.Form,
				Categories: fi.Categories,
			}
		}
	}
	return nil
}

// RequiredDependencies validates allowed via [Expression.CheckAllowed] and
// returns the union of [Dependency] bits required across ONLY the categories
// admitted by allowed.
func (e Expression) RequiredDependencies(allowed revision.FormCategory) (Dependency, error) {
	if err := e.CheckAllowed(allowed); err != nil {
		return 0, err
	}
	var forms []FormInspection
	if e.single != nil {
		forms = e.single.inspected
	} else {
		forms = e.rng.inspected
	}
	var deps Dependency
	for _, fi := range forms {
		for _, cd := range fi.CategoryDependencies {
			if cd.Category&allowed != 0 {
				deps |= cd.Dependencies
			}
		}
	}
	return deps, nil
}

func unionCategories(forms []FormInspection) revision.FormCategory {
	var cats revision.FormCategory
	for _, fi := range forms {
		cats |= fi.Categories
	}
	return cats
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isAllHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHexDigit(s[i]) {
			return false
		}
	}
	return true
}

func isOperationSpelling(raw string) bool {
	return raw == "FETCH_HEAD" || raw == "MERGE_HEAD"
}

func isAmbiguousRefPath(s string) bool {
	slash := true
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\x00':
			return slash
		case '/':
			if slash {
				return true
			}
			slash = true
		case '.':
			// Dot components do not clear slash state.
		default:
			slash = false
		}
	}
	return slash
}

const numRefExpansionRules = 6

func expandRefRule(rule int, raw string) string {
	switch rule {
	case 0:
		return raw
	case 1:
		return "refs/" + raw
	case 2:
		return "refs/tags/" + raw
	case 3:
		return "refs/heads/" + raw
	case 4:
		return "refs/remotes/" + raw
	case 5:
		return "refs/remotes/" + raw + "/HEAD"
	default:
		return ""
	}
}

func classifyRefSpellingForSelector(raw string) (revision.FormCategory, []CategoryDependency) {
	if raw == "" || isAmbiguousRefPath(raw) {
		return 0, nil
	}
	var cats revision.FormCategory
	var deps []CategoryDependency
	if refpolicy.IsRootName(raw) {
		cats |= revision.FormSpecialName
		deps = append(deps, CategoryDependency{
			Category:     revision.FormSpecialName,
			Dependencies: DepReferences,
		})
	} else if !isOperationSpelling(raw) && refpolicy.IsValidNativeRefSyntax(raw, true) {
		cats |= revision.FormReferenceName
	}
	for rule := 1; rule < numRefExpansionRules; rule++ {
		cand := expandRefRule(rule, raw)
		if refpolicy.IsValidRefName(cand) {
			cats |= revision.FormReferenceName
			break
		}
	}
	if cats&revision.FormReferenceName != 0 {
		deps = append(deps, CategoryDependency{
			Category:     revision.FormReferenceName,
			Dependencies: DepReferences,
		})
	}
	return cats, deps
}

func extractDescribeHex(format object.Format, raw string) (string, bool) {
	if !format.Valid() || len(raw) < 7 {
		return "", false
	}
	gPos := -1
	for i := len(raw) - 1; i >= 2; i-- {
		if !isHexDigit(raw[i]) {
			if raw[i] == 'g' && raw[i-1] == '-' {
				gPos = i
			}
			break
		}
	}
	if gPos < 2 {
		return "", false
	}
	hexPart := raw[gPos+1:]
	if len(hexPart) < object.MinAbbrevLen || len(hexPart) > format.HexSize() {
		return "", false
	}
	beforeG := raw[:gPos-1]
	if len(beforeG) < 3 || !isHexDigit(beforeG[len(beforeG)-1]) {
		return "", false
	}
	dash := -1
	for i := len(beforeG) - 2; i > 0; i-- {
		if beforeG[i] == '-' {
			dash = i
			break
		}
		if !isHexDigit(beforeG[i]) {
			return "", false
		}
	}
	if dash <= 0 {
		return "", false
	}
	refPart := beforeG[:dash]
	if !refpolicy.IsValidNativeRefSyntax(refPart, true) {
		return "", false
	}
	return strings.ToLower(hexPart), true
}

type classifiedAtom struct {
	fullID      object.ID
	hasFullID   bool
	describeHex string
	hasDescribe bool
	cats        revision.FormCategory
	catDeps     []CategoryDependency
}

func classifyAmbiguousAtom(format object.Format, raw string) (classifiedAtom, bool) {
	if !format.Valid() || raw == "" || strings.IndexByte(raw, 0) >= 0 || strings.HasPrefix(raw, "-") {
		return classifiedAtom{}, false
	}
	if raw == "@" || strings.Contains(raw, "@{") || strings.ContainsAny(raw, ":~^") {
		return classifiedAtom{}, false
	}

	var out classifiedAtom
	hexSize := format.HexSize()

	// 1. Exact hash-format-length hexadecimal ID.
	if len(raw) == hexSize && isAllHex(raw) {
		if parsed, err := object.ParseID(format, raw); err == nil {
			out.fullID = parsed
			out.hasFullID = true
			out.cats |= revision.FormFullID
			out.catDeps = append(out.catDeps, CategoryDependency{
				Category:     revision.FormFullID,
				Dependencies: 0,
			})
		}
	}

	// 2. Six-rule reference lookup (Rule 0 + Rules 1..5).
	if !isAmbiguousRefPath(raw) {
		if isOperationSpelling(raw) {
			out.cats |= revision.FormSpecialName
			out.catDeps = append(out.catDeps, CategoryDependency{
				Category:     revision.FormSpecialName,
				Dependencies: DepOperationNames,
			})
		} else if refpolicy.IsRootName(raw) {
			out.cats |= revision.FormSpecialName
			out.catDeps = append(out.catDeps, CategoryDependency{
				Category:     revision.FormSpecialName,
				Dependencies: DepReferences,
			})
		} else if refpolicy.IsValidNativeRefSyntax(raw, true) {
			out.cats |= revision.FormReferenceName
		}

		for rule := 1; rule < numRefExpansionRules; rule++ {
			cand := expandRefRule(rule, raw)
			if refpolicy.IsValidRefName(cand) {
				out.cats |= revision.FormReferenceName
				break
			}
		}
		if out.cats&revision.FormReferenceName != 0 {
			out.catDeps = append(out.catDeps, CategoryDependency{
				Category:     revision.FormReferenceName,
				Dependencies: DepReferences,
			})
		}
	}

	// 3. Describe spelling `<ref>-<count>-g<hex>`.
	if descHex, ok := extractDescribeHex(format, raw); ok {
		out.describeHex = descHex
		out.hasDescribe = true
		out.cats |= revision.FormDescribeSpelling
		out.catDeps = append(out.catDeps, CategoryDependency{
			Category:     revision.FormDescribeSpelling,
			Dependencies: DepObjects,
		})
	}

	// 4. Short hexadecimal ID prefix in [4, hexSize).
	if len(raw) >= object.MinAbbrevLen && len(raw) < hexSize && isAllHex(raw) {
		out.cats |= revision.FormShortID
		out.catDeps = append(out.catDeps, CategoryDependency{
			Category:     revision.FormShortID,
			Dependencies: DepObjects,
		})
	}

	if out.cats == 0 {
		return classifiedAtom{}, false
	}
	return out, true
}

func implicitHEADSingle() *singleNode {
	forms := []FormInspection{
		{
			Operand:    "HEAD",
			Form:       "HEAD",
			Categories: revision.FormSpecialName,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormSpecialName, Dependencies: DepReferences},
			},
		},
	}
	return &singleNode{
		kind:       singleImplicitHEAD,
		operand:    "HEAD",
		inspected:  forms,
		categories: revision.FormSpecialName,
	}
}

func hasMessagePredicate(p revision.MessagePredicate) bool {
	if p == nil {
		return false
	}
	if fn, ok := p.(revision.MessagePredicateFunc); ok && fn == nil {
		return false
	}
	return true
}

func requireSingleBase(base Expression, form string) (*singleNode, error) {
	if base.IsZero() {
		return nil, &revision.InvalidExpressionError{
			Form:   form,
			Reason: "empty base expression",
		}
	}
	if base.IsRange() {
		return nil, &revision.InvalidExpressionError{
			Form:   form,
			Reason: "range expression cannot be used as single-object operand",
		}
	}
	return base.single, nil
}

func mergeExprFormats(a, b object.Format, form string) (object.Format, error) {
	if a.Valid() && b.Valid() && a != b {
		return object.FormatUnset, &revision.InvalidExpressionError{
			Form:   form,
			Reason: "conflicting object hash formats across operands",
		}
	}
	return cmp.Or(a, b), nil
}

// NewLiteralID constructs a literal full [object.ID] expression. Null or unset
// IDs fail with [*revision.InvalidExpressionError].
func NewLiteralID(id object.ID) (Expression, error) {
	if !id.Format().Valid() || !id.IsSet() || id.IsNull() {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: id.String(),
			Form:    "full-id",
			Reason:  "literal object id must be valid and non-null",
		}
	}
	hexStr := id.String()
	forms := []FormInspection{
		{
			Operand:    hexStr,
			Form:       "full-id",
			Categories: revision.FormFullID,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormFullID, Dependencies: 0},
			},
		},
	}
	return Expression{
		format: id.Format(),
		single: &singleNode{
			kind:       singleLiteralID,
			operand:    hexStr,
			format:     id.Format(),
			literalID:  id,
			inspected:  forms,
			categories: revision.FormFullID,
		},
	}, nil
}

// NewShortID constructs an explicit abbreviated hexadecimal object-ID
// expression without reference-name lookup.
func NewShortID(format object.Format, hexPrefix string) (Expression, error) {
	if !format.Valid() {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: hexPrefix,
			Form:    "short-id",
			Reason:  "invalid object hash format",
		}
	}
	if len(hexPrefix) < object.MinAbbrevLen || len(hexPrefix) >= format.HexSize() || !isAllHex(hexPrefix) {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: hexPrefix,
			Form:    "short-id",
			Reason:  "short object id must be hexadecimal with length in [4, fullLength)",
		}
	}
	norm := strings.ToLower(hexPrefix)
	forms := []FormInspection{
		{
			Operand:    hexPrefix,
			Form:       "short-id",
			Categories: revision.FormShortID,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormShortID, Dependencies: DepObjects},
			},
		},
	}
	return Expression{
		format: format,
		single: &singleNode{
			kind:       singleShortID,
			operand:    hexPrefix,
			format:     format,
			shortHex:   norm,
			inspected:  forms,
			categories: revision.FormShortID,
		},
	}, nil
}

// NewReference constructs a direct literal [reference.Name] expression that
// resolves only that exact name in [reference.Reader] without namespace
// expansion, object-prefix lookup, or describe-spelling interpretation.
func NewReference(name reference.Name) (Expression, error) {
	raw := name.String()
	if name.IsZero() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "reference",
			Reason: "empty reference name",
		}
	}
	if _, err := reference.NewName(raw); err != nil {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: raw,
			Form:    "reference",
			Reason:  "invalid reference name framing",
		}
	}
	if isOperationSpelling(raw) {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: raw,
			Form:    "reference",
			Reason:  "operation-state pseudo-name must use NewOperationName",
		}
	}
	cat := revision.FormReferenceName
	if refpolicy.IsRootName(raw) {
		cat = revision.FormSpecialName
	}
	forms := []FormInspection{
		{
			Operand:    raw,
			Form:       raw,
			Categories: cat,
			CategoryDependencies: []CategoryDependency{
				{Category: cat, Dependencies: DepReferences},
			},
		},
	}
	return Expression{
		single: &singleNode{
			kind:       singleDirectRef,
			operand:    raw,
			refName:    name,
			inspected:  forms,
			categories: cat,
		},
	}, nil
}

// NewAt constructs the bare `@` special-name expression.
func NewAt() Expression {
	forms := []FormInspection{
		{
			Operand:    "@",
			Form:       "@",
			Categories: revision.FormSpecialName,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormSpecialName, Dependencies: DepReferences},
			},
		},
	}
	return Expression{
		single: &singleNode{
			kind:       singleAt,
			operand:    "@",
			inspected:  forms,
			categories: revision.FormSpecialName,
		},
	}
}

// NewOperationName constructs an explicit `FETCH_HEAD` or `MERGE_HEAD`
// operation-state expression.
func NewOperationName(op OperationName) (Expression, error) {
	if !op.Valid() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "operation-name",
			Reason: "unknown operation-state name",
		}
	}
	raw := op.String()
	forms := []FormInspection{
		{
			Operand:    raw,
			Form:       raw,
			Categories: revision.FormSpecialName,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormSpecialName, Dependencies: DepOperationNames},
			},
		},
	}
	return Expression{
		single: &singleNode{
			kind:       singleOperationName,
			operand:    raw,
			opName:     op,
			inspected:  forms,
			categories: revision.FormSpecialName,
		},
	}, nil
}

// NewAmbiguousSpelling constructs the explicit Git-style lexically ambiguous
// atom form over format and spelling.
func NewAmbiguousSpelling(format object.Format, spelling string) (Expression, error) {
	if !format.Valid() {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: spelling,
			Form:    "ambiguous-spelling",
			Reason:  "invalid object hash format",
		}
	}
	if spelling == "@" {
		return NewAt(), nil
	}
	atom, ok := classifyAmbiguousAtom(format, spelling)
	if !ok {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: spelling,
			Form:    "ambiguous-spelling",
			Reason:  "spelling matches no valid revision atom category",
		}
	}
	forms := []FormInspection{
		{
			Operand:              spelling,
			Form:                 spelling,
			Categories:           atom.cats,
			CategoryDependencies: atom.catDeps,
		},
	}
	return Expression{
		format: format,
		single: &singleNode{
			kind:        singleAmbiguous,
			operand:     spelling,
			format:      format,
			spelling:    spelling,
			fullID:      atom.fullID,
			hasFullID:   atom.hasFullID,
			describeHex: atom.describeHex,
			hasDescribe: atom.hasDescribe,
			ambigCats:   atom.cats,
			ambigDeps:   atom.catDeps,
			inspected:   forms,
			categories:  atom.cats,
		},
	}, nil
}

// NewPriorCheckout constructs an `@{-n}` prior-checkout expression (`n >= 1`).
func NewPriorCheckout(n int) (Expression, error) {
	if n <= 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: fmt.Sprintf("@{-%d}", n),
			Form:    "@{-n}",
			Reason:  "prior-checkout ordinal must be >= 1",
		}
	}
	op := fmt.Sprintf("@{-%d}", n)
	forms := []FormInspection{
		{
			Operand:    op,
			Form:       "@{-n}",
			Categories: revision.FormReferenceHistory,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
			},
		},
	}
	return Expression{
		single: &singleNode{
			kind:       singlePriorCheckout,
			operand:    op,
			priorN:     n,
			inspected:  forms,
			categories: revision.FormReferenceHistory,
		},
	}, nil
}

// NewTracking constructs a `[branch]@{upstream}` or `[branch]@{push}` selector
// expression.
func NewTracking(base SelectorBase, kind TrackingKind) (Expression, error) {
	if base.IsZero() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "tracking",
			Reason: "empty selector base",
		}
	}
	if kind != TrackingUpstream && kind != TrackingPush {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "tracking",
			Reason: "tracking kind must be upstream or push",
		}
	}
	var forms []FormInspection
	forms = base.appendInspections(forms, true)
	label := kind.formLabel()
	op := base.operandString() + label
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       label,
		Categories: revision.FormTracking,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormTracking, Dependencies: DepTracking | DepReferences},
		},
	})
	return Expression{
		single: &singleNode{
			kind:       singleSelector,
			operand:    op,
			selBase:    base,
			tracking:   kind,
			histMode:   historyNone,
			inspected:  forms,
			categories: unionCategories(forms),
		},
	}, nil
}

// NewHistoryOrdinal constructs a direct reference-history ordinal selector (`n
// >= 0`), retaining ordinal semantics regardless of numeric magnitude.
func NewHistoryOrdinal(base SelectorBase, tracking TrackingKind, ordinal int) (Expression, error) {
	if base.IsZero() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "@{n}",
			Reason: "empty selector base",
		}
	}
	if !tracking.Valid() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "@{n}",
			Reason: "invalid tracking kind",
		}
	}
	if ordinal < 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "@{n}",
			Reason: "history ordinal must be >= 0",
		}
	}
	var forms []FormInspection
	forms = base.appendInspections(forms, tracking != TrackingNone)
	op := base.operandString()
	if tracking != TrackingNone {
		tLabel := tracking.formLabel()
		op += tLabel
		forms = append(forms, FormInspection{
			Operand:    op,
			Form:       tLabel,
			Categories: revision.FormTracking,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormTracking, Dependencies: DepTracking | DepReferences},
			},
		})
	}
	op += fmt.Sprintf("@{%d}", ordinal)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "@{n}",
		Categories: revision.FormReferenceHistory,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
		},
	})
	return Expression{
		single: &singleNode{
			kind:        singleSelector,
			operand:     op,
			selBase:     base,
			tracking:    tracking,
			histMode:    historyOrdinal,
			histOrdinal: ordinal,
			inspected:   forms,
			categories:  unionCategories(forms),
		},
	}, nil
}

// NewHistoryInstant constructs a direct reference-history timestamp selector at
// explicit UTC epoch seconds without requiring a [DateParser].
func NewHistoryInstant(base SelectorBase, tracking TrackingKind, unixSeconds int64) (Expression, error) {
	if base.IsZero() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "@{<instant>}",
			Reason: "empty selector base",
		}
	}
	if !tracking.Valid() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "@{<instant>}",
			Reason: "invalid tracking kind",
		}
	}
	var forms []FormInspection
	forms = base.appendInspections(forms, tracking != TrackingNone)
	op := base.operandString()
	if tracking != TrackingNone {
		tLabel := tracking.formLabel()
		op += tLabel
		forms = append(forms, FormInspection{
			Operand:    op,
			Form:       tLabel,
			Categories: revision.FormTracking,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormTracking, Dependencies: DepTracking | DepReferences},
			},
		})
	}
	op += fmt.Sprintf("@{%d}", unixSeconds)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "@{<instant>}",
		Categories: revision.FormReferenceHistory,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormReferenceHistory, Dependencies: DepHistory | DepReferences},
		},
	})
	return Expression{
		single: &singleNode{
			kind:        singleSelector,
			operand:     op,
			selBase:     base,
			tracking:    tracking,
			histMode:    historyInstant,
			histInstant: unixSeconds,
			inspected:   forms,
			categories:  unionCategories(forms),
		},
	}, nil
}

// NewIndexPath constructs an index-path lookup expression at stage (`0..3`) and
// path.
func NewIndexPath(stage int, path string) (Expression, error) {
	if stage < 0 || stage > 3 {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: path,
			Form:    ":<stage>:<path>",
			Reason:  "index stage must be in [0, 3]",
		}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: path,
			Form:    ":<path>",
			Reason:  "index path contains NUL",
		}
	}
	op := fmt.Sprintf(":%d:%s", stage, path)
	if stage == 0 {
		op = ":" + path
	}
	forms := []FormInspection{
		{
			Operand:    op,
			Form:       ":<path>",
			Categories: revision.FormIndexPath,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormIndexPath, Dependencies: DepIndex},
			},
		},
	}
	return Expression{
		single: &singleNode{
			kind:       singleIndexPath,
			operand:    op,
			stage:      stage,
			path:       path,
			inspected:  forms,
			categories: revision.FormIndexPath,
		},
	}, nil
}

// NewGlobalSearchPattern constructs a global commit-message ERE search
// (`:/text`) across all references including `HEAD`.
func NewGlobalSearchPattern(pattern string, invert bool) (Expression, error) {
	if strings.IndexByte(pattern, 0) >= 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: pattern,
			Form:    ":/",
			Reason:  "search pattern contains NUL",
		}
	}
	op := ":/" + pattern
	if invert {
		op = ":/!-" + pattern
	}
	forms := []FormInspection{
		{
			Operand:    op,
			Form:       ":/",
			Categories: revision.FormMessageSearch,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormMessageSearch, Dependencies: DepObjects | DepReferences},
			},
		},
	}
	return Expression{
		single: &singleNode{
			kind:       singleGlobalSearch,
			operand:    op,
			pattern:    pattern,
			invert:     invert,
			inspected:  forms,
			categories: revision.FormMessageSearch,
		},
	}, nil
}

// NewGlobalSearchPredicate constructs a global commit-message search over all
// references including `HEAD` using pred directly without requiring a regex
// compiler.
func NewGlobalSearchPredicate(pred revision.MessagePredicate, invert bool) (Expression, error) {
	if !hasMessagePredicate(pred) {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   ":/",
			Reason: "nil commit-message predicate",
		}
	}
	forms := []FormInspection{
		{
			Operand:    ":/<predicate>",
			Form:       ":/",
			Categories: revision.FormMessageSearch,
			CategoryDependencies: []CategoryDependency{
				{Category: revision.FormMessageSearch, Dependencies: DepObjects | DepReferences},
			},
		},
	}
	return Expression{
		single: &singleNode{
			kind:       singleGlobalSearch,
			operand:    ":/<predicate>",
			predicate:  pred,
			hasPred:    true,
			invert:     invert,
			inspected:  forms,
			categories: revision.FormMessageSearch,
		},
	}, nil
}

// WithParent appends an `^n` nth-parent step (`n >= 0`) onto base.
func WithParent(base Expression, n int) (Expression, error) {
	bNode, err := requireSingleBase(base, "^")
	if err != nil {
		return Expression{}, err
	}
	if n < 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "^",
			Reason: "parent step must be >= 0",
		}
	}
	op := fmt.Sprintf("%s^%d", bNode.operand, n)
	forms := slices.Clone(bNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "^",
		Categories: revision.FormParentStep,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormParentStep, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: base.format,
		single: &singleNode{
			kind:       singleParentStep,
			operand:    op,
			format:     base.format,
			base:       bNode,
			stepN:      n,
			inspected:  forms,
			categories: bNode.categories | revision.FormParentStep,
		},
	}, nil
}

// WithAncestor appends a `~n` first-parent generation step (`n >= 0`) onto
// base.
func WithAncestor(base Expression, n int) (Expression, error) {
	bNode, err := requireSingleBase(base, "~")
	if err != nil {
		return Expression{}, err
	}
	if n < 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "~",
			Reason: "ancestor step must be >= 0",
		}
	}
	op := fmt.Sprintf("%s~%d", bNode.operand, n)
	forms := slices.Clone(bNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "~",
		Categories: revision.FormAncestorStep,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormAncestorStep, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: base.format,
		single: &singleNode{
			kind:       singleAncestorStep,
			operand:    op,
			format:     base.format,
			base:       bNode,
			stepN:      n,
			inspected:  forms,
			categories: bNode.categories | revision.FormAncestorStep,
		},
	}, nil
}

// WithPeel appends a `^{...}` dereference step onto base.
func WithPeel(base Expression, kind PeelKind) (Expression, error) {
	bNode, err := requireSingleBase(base, "^{}")
	if err != nil {
		return Expression{}, err
	}
	if !kind.Valid() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "^{}",
			Reason: "invalid peel kind",
		}
	}
	suffix := kind.String()
	op := bNode.operand + suffix
	forms := slices.Clone(bNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       suffix,
		Categories: revision.FormPeeling,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormPeeling, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: base.format,
		single: &singleNode{
			kind:       singlePeelStep,
			operand:    op,
			format:     base.format,
			base:       bNode,
			peel:       kind,
			inspected:  forms,
			categories: bNode.categories | revision.FormPeeling,
		},
	}, nil
}

// WithMessageSearchPattern appends an anchored `R^{/text}` commit-message ERE
// search onto base.
func WithMessageSearchPattern(base Expression, pattern string, invert bool) (Expression, error) {
	bNode, err := requireSingleBase(base, "^{/}")
	if err != nil {
		return Expression{}, err
	}
	if strings.IndexByte(pattern, 0) >= 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: pattern,
			Form:    "^{/}",
			Reason:  "search pattern contains NUL",
		}
	}
	op := bNode.operand + "^{/" + pattern + "}"
	if invert {
		op = bNode.operand + "^{/!-" + pattern + "}"
	}
	forms := slices.Clone(bNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "^{/}",
		Categories: revision.FormMessageSearch,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormMessageSearch, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: base.format,
		single: &singleNode{
			kind:       singleMessageSearchStep,
			operand:    op,
			format:     base.format,
			base:       bNode,
			pattern:    pattern,
			invert:     invert,
			inspected:  forms,
			categories: bNode.categories | revision.FormMessageSearch,
		},
	}, nil
}

// WithMessageSearchPredicate appends an anchored commit-message search onto
// base using pred directly without requiring a regex compiler.
func WithMessageSearchPredicate(base Expression, pred revision.MessagePredicate, invert bool) (Expression, error) {
	bNode, err := requireSingleBase(base, "^{/}")
	if err != nil {
		return Expression{}, err
	}
	if !hasMessagePredicate(pred) {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "^{/}",
			Reason: "nil commit-message predicate",
		}
	}
	op := bNode.operand + "^{/<predicate>}"
	forms := slices.Clone(bNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "^{/}",
		Categories: revision.FormMessageSearch,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormMessageSearch, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: base.format,
		single: &singleNode{
			kind:       singleMessageSearchStep,
			operand:    op,
			format:     base.format,
			base:       bNode,
			predicate:  pred,
			hasPred:    true,
			invert:     invert,
			inspected:  forms,
			categories: bNode.categories | revision.FormMessageSearch,
		},
	}, nil
}

// WithTreeComponents appends a direct literal tree-component lookup onto base
// without colon splitting, command-prefix expansion, or dot-component
// navigation.
func WithTreeComponents(base Expression, components []string) (Expression, error) {
	bNode, err := requireSingleBase(base, ":")
	if err != nil {
		return Expression{}, err
	}
	for _, c := range components {
		if strings.IndexByte(c, 0) >= 0 {
			return Expression{}, &revision.InvalidExpressionError{
				Operand: c,
				Form:    ":",
				Reason:  "tree component contains NUL",
			}
		}
	}
	cloned := slices.Clone(components)
	joined := strings.Join(cloned, "/")
	op := bNode.operand + ":" + joined
	forms := slices.Clone(bNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    joined,
		Form:       ":",
		Categories: revision.FormTreePath,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormTreePath, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: base.format,
		single: &singleNode{
			kind:         singleTreePath,
			operand:      op,
			format:       base.format,
			base:         bNode,
			path:         joined,
			components:   cloned,
			literalComps: true,
			inspected:    forms,
			categories:   bNode.categories | revision.FormTreePath,
		},
	}, nil
}

// WithTreePath appends a `<rev>:<path>` tree-path lookup onto base, honoring
// single-trailing-slash directory selection and relative `./` / `../` command
// prefix resolution.
func WithTreePath(base Expression, path string) (Expression, error) {
	bNode, err := requireSingleBase(base, ":")
	if err != nil {
		return Expression{}, err
	}
	if strings.IndexByte(path, 0) >= 0 {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: path,
			Form:    ":",
			Reason:  "tree path contains NUL",
		}
	}
	op := bNode.operand + ":" + path
	forms := slices.Clone(bNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    path,
		Form:       ":",
		Categories: revision.FormTreePath,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormTreePath, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: base.format,
		single: &singleNode{
			kind:       singleTreePath,
			operand:    op,
			format:     base.format,
			base:       bNode,
			path:       path,
			inspected:  forms,
			categories: bNode.categories | revision.FormTreePath,
		},
	}, nil
}

// NewTwoDotRange constructs an `exclude..start` two-dot commit range. Either
// endpoint (but not both) may be the zero [Expression] to mean implicit `HEAD`.
func NewTwoDotRange(exclude, start Expression) (Expression, error) {
	if exclude.IsRange() || start.IsRange() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "..",
			Reason: "range endpoint must be a single-object expression",
		}
	}
	if exclude.IsZero() && start.IsZero() {
		return Expression{}, &revision.InvalidExpressionError{
			Expression: "..",
			Form:       "..",
			Reason:     "two-dot range requires at least one explicit endpoint",
		}
	}
	mergedFmt, err := mergeExprFormats(exclude.format, start.format, "..")
	if err != nil {
		return Expression{}, err
	}
	exNode := exclude.single
	if exNode == nil {
		exNode = implicitHEADSingle()
	}
	stNode := start.single
	if stNode == nil {
		stNode = implicitHEADSingle()
	}
	op := exNode.operand + ".." + stNode.operand
	var forms []FormInspection
	forms = append(forms, exNode.inspected...)
	forms = append(forms, stNode.inspected...)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "..",
		Categories: revision.FormRange,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormRange, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: mergedFmt,
		rng: &rangeNode{
			kind:              RangeTwoDot,
			first:             exNode,
			firstSpelling:     exclude.spelling,
			hasFirstSpelling:  exclude.hasSpelling,
			second:            stNode,
			secondSpelling:    start.spelling,
			hasSecondSpelling: start.hasSpelling,
			inspected:         forms,
			categories:        unionCategories(forms),
		},
	}, nil
}

// NewSymmetricRange constructs a `left...right` symmetric difference range.
// Either or both endpoints may be the zero [Expression] to mean implicit
// `HEAD`.
func NewSymmetricRange(left, right Expression) (Expression, error) {
	if left.IsRange() || right.IsRange() {
		return Expression{}, &revision.InvalidExpressionError{
			Form:   "...",
			Reason: "range endpoint must be a single-object expression",
		}
	}
	mergedFmt, err := mergeExprFormats(left.format, right.format, "...")
	if err != nil {
		return Expression{}, err
	}
	lNode := left.single
	if lNode == nil {
		lNode = implicitHEADSingle()
	}
	rNode := right.single
	if rNode == nil {
		rNode = implicitHEADSingle()
	}
	op := lNode.operand + "..." + rNode.operand
	var forms []FormInspection
	forms = append(forms, lNode.inspected...)
	forms = append(forms, rNode.inspected...)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "...",
		Categories: revision.FormRange,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormRange, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: mergedFmt,
		rng: &rangeNode{
			kind:              RangeSymmetric,
			first:             lNode,
			firstSpelling:     left.spelling,
			hasFirstSpelling:  left.hasSpelling,
			second:            rNode,
			secondSpelling:    right.spelling,
			hasSecondSpelling: right.hasSpelling,
			inspected:         forms,
			categories:        unionCategories(forms),
		},
	}, nil
}

// NewNegative constructs a `^target` commit exclusion expression.
func NewNegative(target Expression) (Expression, error) {
	tNode, err := requireSingleBase(target, "^<rev>")
	if err != nil {
		return Expression{}, err
	}
	op := "^" + tNode.operand
	forms := slices.Clone(tNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "^<rev>",
		Categories: revision.FormRange,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormRange, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: target.format,
		rng: &rangeNode{
			kind:             RangeNegative,
			first:            tNode,
			firstSpelling:    target.spelling,
			hasFirstSpelling: target.hasSpelling,
			inspected:        forms,
			categories:       tNode.categories | revision.FormRange,
		},
	}, nil
}

// NewAllParentsSet constructs a `target^@` parent-set expression selecting all
// parents of target as positive tips.
func NewAllParentsSet(target Expression) (Expression, error) {
	tNode, err := requireSingleBase(target, "^@")
	if err != nil {
		return Expression{}, err
	}
	op := tNode.operand + "^@"
	forms := slices.Clone(tNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "^@",
		Categories: revision.FormParentSet,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormParentSet, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: target.format,
		rng: &rangeNode{
			kind:             RangeAllParents,
			first:            tNode,
			firstSpelling:    target.spelling,
			hasFirstSpelling: target.hasSpelling,
			inspected:        forms,
			categories:       tNode.categories | revision.FormParentSet,
		},
	}, nil
}

// NewCommitOnlySet constructs a `target^!` parent-set expression selecting
// target positively and excluding all its parents.
func NewCommitOnlySet(target Expression) (Expression, error) {
	tNode, err := requireSingleBase(target, "^!")
	if err != nil {
		return Expression{}, err
	}
	op := tNode.operand + "^!"
	forms := slices.Clone(tNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "^!",
		Categories: revision.FormParentSet,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormParentSet, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: target.format,
		rng: &rangeNode{
			kind:             RangeCommitOnly,
			first:            tNode,
			firstSpelling:    target.spelling,
			hasFirstSpelling: target.hasSpelling,
			inspected:        forms,
			categories:       tNode.categories | revision.FormParentSet,
		},
	}, nil
}

// NewExcludeParentSet constructs a `target^-n` parent-set expression (`n >= 1`)
// selecting target positively and excluding its nth parent.
func NewExcludeParentSet(target Expression, n int) (Expression, error) {
	tNode, err := requireSingleBase(target, "^-")
	if err != nil {
		return Expression{}, err
	}
	if n < 1 {
		return Expression{}, &revision.InvalidExpressionError{
			Operand: fmt.Sprintf("%s^-%d", tNode.operand, n),
			Form:    "^-",
			Reason:  "excluded parent index must be >= 1",
		}
	}
	op := fmt.Sprintf("%s^-%d", tNode.operand, n)
	forms := slices.Clone(tNode.inspected)
	forms = append(forms, FormInspection{
		Operand:    op,
		Form:       "^-",
		Categories: revision.FormParentSet,
		CategoryDependencies: []CategoryDependency{
			{Category: revision.FormParentSet, Dependencies: DepObjects},
		},
	})
	return Expression{
		format: target.format,
		rng: &rangeNode{
			kind:             RangeExcludeParent,
			first:            tNode,
			firstSpelling:    target.spelling,
			hasFirstSpelling: target.hasSpelling,
			excludeN:         n,
			inspected:        forms,
			categories:       tNode.categories | revision.FormParentSet,
		},
	}, nil
}
