package revision

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern"
)

// ObjectFilterKind classifies an [ObjectFilter].
type ObjectFilterKind uint8

const (
	// FilterKindNone is the zero-value absence of filtering.
	FilterKindNone ObjectFilterKind = iota
	// FilterKindBlobNone omits all filtered blobs ("blob:none").
	FilterKindBlobNone
	// FilterKindBlobLimit omits filtered blobs with size >= threshold ("blob:limit=<n>").
	FilterKindBlobLimit
	// FilterKindTreeDepth omits filtered trees and blobs at depth >= threshold ("tree:<d>").
	FilterKindTreeDepth
	// FilterKindObjectType retains only one object kind among filtered objects ("object:type=<kind>").
	FilterKindObjectType
	// FilterKindSparseBlob filters blobs by patterns read from a blob ID ("sparse:oid=<id>").
	FilterKindSparseBlob
	// FilterKindSparseSelection filters blobs by an in-memory [SparseSelection].
	FilterKindSparseSelection
	// FilterKindCombine combines multiple subfilters event-wise ("combine:<f1>+...+<fn>").
	FilterKindCombine
	// FilterKindCustom delegates filtering to a local [FilterProvider].
	FilterKindCustom
)

// Valid reports whether k is a recognized [ObjectFilterKind].
func (k ObjectFilterKind) Valid() bool {
	return k <= FilterKindCustom
}

// String returns the human-readable name of k.
func (k ObjectFilterKind) String() string {
	switch k {
	case FilterKindNone:
		return "none"
	case FilterKindBlobNone:
		return "blob:none"
	case FilterKindBlobLimit:
		return "blob:limit"
	case FilterKindTreeDepth:
		return "tree"
	case FilterKindObjectType:
		return "object:type"
	case FilterKindSparseBlob:
		return "sparse:oid"
	case FilterKindSparseSelection:
		return "sparse:selection"
	case FilterKindCombine:
		return "combine"
	case FilterKindCustom:
		return "custom"
	default:
		return fmt.Sprintf("ObjectFilterKind(%d)", uint8(k))
	}
}

// FilterSituation identifies the traversal event delivered to a [FilterSession].
type FilterSituation uint8

const (
	// FilterSituationTag visits an annotated tag object.
	FilterSituationTag FilterSituation = iota
	// FilterSituationCommit visits a commit object.
	FilterSituationCommit
	// FilterSituationBeginTree visits a tree object before descending into its entries.
	FilterSituationBeginTree
	// FilterSituationEndTree visits a tree object after descending into its entries.
	FilterSituationEndTree
	// FilterSituationBlob visits a blob object.
	FilterSituationBlob
)

// Valid reports whether s is a recognized [FilterSituation].
func (s FilterSituation) Valid() bool {
	return s <= FilterSituationBlob
}

// String returns the human-readable name of s.
func (s FilterSituation) String() string {
	switch s {
	case FilterSituationTag:
		return "tag"
	case FilterSituationCommit:
		return "commit"
	case FilterSituationBeginTree:
		return "begin-tree"
	case FilterSituationEndTree:
		return "end-tree"
	case FilterSituationBlob:
		return "blob"
	default:
		return fmt.Sprintf("FilterSituation(%d)", uint8(s))
	}
}

// SubtreeInterest expresses whether a [FilterSession] wants [WalkObjects] to
// descend into a tree's entries on [FilterSituationBeginTree].
type SubtreeInterest uint8

const (
	// SubtreeInterestUnknown (the zero value) permits subtree traversal.
	SubtreeInterestUnknown SubtreeInterest = 0
	// SubtreeInterestTraverse explicitly requests subtree traversal.
	SubtreeInterestTraverse SubtreeInterest = 1
	// SubtreeInterestSkip skips reading and traversing the tree's entries.
	SubtreeInterestSkip SubtreeInterest = 2
)

// Valid reports whether s is a recognized [SubtreeInterest].
func (s SubtreeInterest) Valid() bool {
	return s <= SubtreeInterestSkip
}

// PermitsTraversal reports whether s allows descending into the subtree.
func (s SubtreeInterest) PermitsTraversal() bool {
	return s != SubtreeInterestSkip
}

// String returns the human-readable name of s.
func (s SubtreeInterest) String() string {
	switch s {
	case SubtreeInterestUnknown:
		return "unknown"
	case SubtreeInterestTraverse:
		return "traverse"
	case SubtreeInterestSkip:
		return "skip"
	default:
		return fmt.Sprintf("SubtreeInterest(%d)", uint8(s))
	}
}

// FilterEvent describes one traversal event presented to a local [FilterSession].
type FilterEvent struct {
	Situation      FilterSituation
	ID             object.ID
	Kind           object.Kind
	Path           string
	HasPath        bool
	Depth          int
	CollectOmitted bool
	Objects        object.Reader
	_              [0]func()
}

// FilterDecision records a [FilterSession]'s decision for a [FilterEvent].
type FilterDecision struct {
	// Emit controls whether the object is yielded (if not already emitted).
	Emit bool
	// MarkSeen marks the object ID seen in this filter so subsequent encounters
	// are suppressed. Leaving MarkSeen false allows shallower or alternate-path
	// revisits.
	MarkSeen bool
	// Subtree controls descent on FilterSituationBeginTree; SubtreeInterestUnknown
	// (the zero value) permits traversal.
	Subtree SubtreeInterest
	// Omit records ID in this filter's omitted set when CollectOmitted is true
	// and Emit is false; when Emit is true, ID is removed from this filter's
	// omitted set.
	Omit bool
}

// FilterSession evaluates traversal events for a single [WalkObjects] invocation.
type FilterSession interface {
	Decide(ctx context.Context, event FilterEvent) (FilterDecision, error)
}

// FilterSessionFunc adapts an ordinary function to [FilterSession].
type FilterSessionFunc func(ctx context.Context, event FilterEvent) (FilterDecision, error)

// Decide implements [FilterSession].
func (f FilterSessionFunc) Decide(ctx context.Context, event FilterEvent) (FilterDecision, error) {
	if f == nil {
		return FilterDecision{}, nil
	}
	return f(ctx, event)
}

// FilterProvider constructs independent per-walk [FilterSession] instances for
// a custom local [ObjectFilter].
type FilterProvider interface {
	NewFilterSession(ctx context.Context, objs object.Reader, collectOmitted bool) (FilterSession, error)
}

// FilterProviderFunc adapts an ordinary function to [FilterProvider].
type FilterProviderFunc func(ctx context.Context, objs object.Reader, collectOmitted bool) (FilterSession, error)

// NewFilterSession implements [FilterProvider].
func (f FilterProviderFunc) NewFilterSession(ctx context.Context, objs object.Reader, collectOmitted bool) (FilterSession, error) {
	if f == nil {
		return nil, &InvalidObjectFilterError{Reason: "nil custom FilterProviderFunc"}
	}
	return f(ctx, objs, collectOmitted)
}

// SparseSelection evaluates non-cone sparse path inclusion for directories and
// blobs during an object walk without requiring an object-store pattern blob or
// expression round trip.
//
// Returning [pattern.DecisionUndecided] inherits the enclosing directory's
// inclusion state (which starts as excluded above the root tree "").
type SparseSelection interface {
	MatchSparse(ctx context.Context, path string, isDir bool) (pattern.PatternDecision, error)
}

// SparseSelectionFunc adapts an ordinary function to [SparseSelection].
type SparseSelectionFunc func(ctx context.Context, path string, isDir bool) (pattern.PatternDecision, error)

// MatchSparse implements [SparseSelection].
func (f SparseSelectionFunc) MatchSparse(ctx context.Context, path string, isDir bool) (pattern.PatternDecision, error) {
	if f == nil {
		return pattern.DecisionUndecided, nil
	}
	return f(ctx, path, isDir)
}

type patternListSparseSelection struct {
	patterns pattern.PathPatternMatcher
}

func (s patternListSparseSelection) MatchSparse(ctx context.Context, path string, isDir bool) (pattern.PatternDecision, error) {
	if err := ctx.Err(); err != nil {
		return pattern.DecisionUndecided, err
	}
	if s.patterns == nil {
		return pattern.DecisionUndecided, nil
	}
	return s.patterns.Match(path, isDir), nil
}

// NewSparsePatternSelection adapts a compiled [pattern.PathPatternMatcher] into
// a [SparseSelection].
func NewSparsePatternSelection(patterns pattern.PathPatternMatcher) SparseSelection {
	return patternListSparseSelection{patterns: patterns}
}

func isNilSparsePatternParser(p pattern.PathPatternParser) bool {
	if p == nil {
		return true
	}
	fn, ok := p.(pattern.PathPatternParserFunc)
	return ok && fn == nil
}

func filterRequiresSparseParser(f ObjectFilter) bool {
	switch f.kind {
	case FilterKindSparseBlob:
		return true
	case FilterKindCombine:
		for _, sf := range f.subfilters {
			if filterRequiresSparseParser(sf) {
				return true
			}
		}
	}
	return false
}

// BlobExpressionResult carries the resolved object ID (and optional verified
// object kind) returned by a [BlobExpressionResolver].
type BlobExpressionResult struct {
	ID        object.ID
	Kind      object.Kind
	KindKnown bool
}

// BlobExpressionResolver evaluates a Pack Protocol v2 "sparse:oid=<value>"
// revision expression with the blob disambiguation hint and caller-supplied
// [FormCategory] allowlist.
type BlobExpressionResolver interface {
	ResolveBlobExpression(ctx context.Context, format object.Format, expr string, allowed FormCategory) (BlobExpressionResult, error)
}

// BlobExpressionChecker is an optional capability on [BlobExpressionResolver]
// that validates expression syntax, form-category permissions, and resolver
// dependencies ahead of context cancellation and store I/O across composite
// "combine:" filters.
type BlobExpressionChecker interface {
	CheckBlobExpression(format object.Format, expr string, allowed FormCategory) error
}

// BlobExpressionResolverFunc adapts an ordinary function to [BlobExpressionResolver].
type BlobExpressionResolverFunc func(ctx context.Context, format object.Format, expr string, allowed FormCategory) (BlobExpressionResult, error)

// ResolveBlobExpression implements [BlobExpressionResolver].
func (f BlobExpressionResolverFunc) ResolveBlobExpression(ctx context.Context, format object.Format, expr string, allowed FormCategory) (BlobExpressionResult, error) {
	if f == nil {
		return BlobExpressionResult{}, &MissingDependencyError{Expression: expr, Form: expr, Dependency: "BlobExpressionResolver"}
	}
	return f(ctx, format, expr, allowed)
}

// ParseFilterOptions configures [ParseFilterSpec] using plain scalar and
// narrow-interface fields. Its zero value sets AllowedForms to 0 (refusing all
// revision expression forms on "sparse:oid=<value>"); use
// [DefaultParseFilterOptions] to admit all forms.
type ParseFilterOptions struct {
	BlobResolver BlobExpressionResolver
	AllowedForms FormCategory
	_            [0]func()
}

// DefaultParseFilterOptions returns [ParseFilterOptions] admitting [FormAll].
func DefaultParseFilterOptions() ParseFilterOptions {
	return ParseFilterOptions{
		AllowedForms: FormAll,
	}
}

// ObjectFilter is an immutable, concurrency-safe object-walk filter value. The
// zero value represents no filter ([FilterKindNone]).
type ObjectFilter struct {
	kind       ObjectFilterKind
	blobLimit  int64
	treeDepth  int
	objKind    object.Kind
	sparseID   object.ID
	sparseSel  SparseSelection
	subfilters []ObjectFilter
	custom     FilterProvider
}

// Kind returns f's [ObjectFilterKind].
func (f ObjectFilter) Kind() ObjectFilterKind {
	return f.kind
}

// IsZero reports whether f is the zero-value unfiltered [ObjectFilter].
func (f ObjectFilter) IsZero() bool {
	return f.kind == FilterKindNone
}

// BlobLimit returns the non-negative byte threshold when f.Kind() is
// [FilterKindBlobLimit].
func (f ObjectFilter) BlobLimit() (int64, bool) {
	if f.kind != FilterKindBlobLimit {
		return 0, false
	}
	return f.blobLimit, true
}

// TreeDepth returns the non-negative depth limit when f.Kind() is
// [FilterKindTreeDepth].
func (f ObjectFilter) TreeDepth() (int, bool) {
	if f.kind != FilterKindTreeDepth {
		return 0, false
	}
	return f.treeDepth, true
}

// ObjectType returns the retained [object.Kind] when f.Kind() is
// [FilterKindObjectType].
func (f ObjectFilter) ObjectType() (object.Kind, bool) {
	if f.kind != FilterKindObjectType {
		return 0, false
	}
	return f.objKind, true
}

// SparseBlobID returns the pattern blob ID when f.Kind() is
// [FilterKindSparseBlob].
func (f ObjectFilter) SparseBlobID() (object.ID, bool) {
	if f.kind != FilterKindSparseBlob {
		return object.ID{}, false
	}
	return f.sparseID, true
}

// SparseSelection returns the [SparseSelection] when f.Kind() is
// [FilterKindSparseSelection].
func (f ObjectFilter) SparseSelection() (SparseSelection, bool) {
	if f.kind != FilterKindSparseSelection {
		return nil, false
	}
	return f.sparseSel, true
}

// Subfilters returns a defensive copy of f's ordered subfilters when f.Kind()
// is [FilterKindCombine].
func (f ObjectFilter) Subfilters() []ObjectFilter {
	if f.kind != FilterKindCombine {
		return nil
	}
	return slices.Clone(f.subfilters)
}

// CustomProvider returns the [FilterProvider] when f.Kind() is
// [FilterKindCustom].
func (f ObjectFilter) CustomProvider() (FilterProvider, bool) {
	if f.kind != FilterKindCustom {
		return nil, false
	}
	return f.custom, true
}

// FilterBlobNone returns an [ObjectFilter] that omits every filtered blob
// without reading blob content or sizes.
func FilterBlobNone() ObjectFilter {
	return ObjectFilter{kind: FilterKindBlobNone}
}

// FilterBlobLimit returns an [ObjectFilter] that omits filtered blobs whose
// uncompressed size is at least maxBytes (admitting 0).
func FilterBlobLimit(maxBytes int64) (ObjectFilter, error) {
	if maxBytes < 0 {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: fmt.Sprintf("negative blob limit %d", maxBytes),
		}
	}
	return ObjectFilter{
		kind:      FilterKindBlobLimit,
		blobLimit: maxBytes,
	}, nil
}

// FilterTreeDepth returns an [ObjectFilter] that omits filtered trees and blobs
// whose minimum encountered depth is at least maxDepth (admitting 0).
func FilterTreeDepth(maxDepth int) (ObjectFilter, error) {
	if maxDepth < 0 {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: fmt.Sprintf("negative tree depth %d", maxDepth),
		}
	}
	return ObjectFilter{
		kind:      FilterKindTreeDepth,
		treeDepth: maxDepth,
	}, nil
}

// FilterObjectType returns an [ObjectFilter] that emits only kind among
// filtered objects while traversing other kinds as needed.
func FilterObjectType(kind object.Kind) (ObjectFilter, error) {
	if err := object.ValidateKind(kind); err != nil {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: fmt.Sprintf("invalid object kind %v", kind),
		}
	}
	return ObjectFilter{
		kind:    FilterKindObjectType,
		objKind: kind,
	}, nil
}

// FilterSparseBlob returns an [ObjectFilter] that reads non-cone
// sparse-checkout patterns from blobID on the walk's object source without a
// revision-expression round trip.
func FilterSparseBlob(blobID object.ID) (ObjectFilter, error) {
	if !blobID.Format().Valid() || !blobID.IsSet() || blobID.IsNull() {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: "invalid or zero sparse pattern blob ID",
		}
	}
	return ObjectFilter{
		kind:     FilterKindSparseBlob,
		sparseID: blobID,
	}, nil
}

// FilterSparseSelection returns an [ObjectFilter] driven directly by sel
// without any pattern blob or expression evaluation.
func FilterSparseSelection(sel SparseSelection) (ObjectFilter, error) {
	if sel == nil {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: "nil SparseSelection",
		}
	}
	if fn, ok := sel.(SparseSelectionFunc); ok && fn == nil {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: "nil SparseSelectionFunc",
		}
	}
	return ObjectFilter{
		kind:      FilterKindSparseSelection,
		sparseSel: sel,
	}, nil
}

// FilterCombine returns an [ObjectFilter] that evaluates subfilters event-wise
// in order, requiring every subfilter to accept an event with its own seen and
// skipped-subtree state.
func FilterCombine(subfilters ...ObjectFilter) (ObjectFilter, error) {
	if len(subfilters) == 0 {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: "combine filter requires at least one subfilter",
		}
	}
	cloned := make([]ObjectFilter, len(subfilters))
	for i, sub := range subfilters {
		if sub.IsZero() {
			return ObjectFilter{}, &InvalidObjectFilterError{
				Reason: fmt.Sprintf("combine subfilter at index %d is unset", i),
			}
		}
		if err := validateObjectFilterValue(sub); err != nil {
			return ObjectFilter{}, err
		}
		cloned[i] = sub
	}
	return ObjectFilter{
		kind:       FilterKindCombine,
		subfilters: cloned,
	}, nil
}

// FilterCustom returns a local [ObjectFilter] backed by provider.
func FilterCustom(provider FilterProvider) (ObjectFilter, error) {
	if provider == nil {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: "nil FilterProvider",
		}
	}
	if fn, ok := provider.(FilterProviderFunc); ok && fn == nil {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Reason: "nil FilterProviderFunc",
		}
	}
	return ObjectFilter{
		kind:   FilterKindCustom,
		custom: provider,
	}, nil
}

func validateObjectFilterValue(f ObjectFilter) error {
	switch f.kind {
	case FilterKindNone, FilterKindBlobNone:
		return nil
	case FilterKindBlobLimit:
		if f.blobLimit < 0 {
			return &InvalidObjectFilterError{Reason: "negative blob limit"}
		}
		return nil
	case FilterKindTreeDepth:
		if f.treeDepth < 0 {
			return &InvalidObjectFilterError{Reason: "negative tree depth"}
		}
		return nil
	case FilterKindObjectType:
		if err := object.ValidateKind(f.objKind); err != nil {
			return &InvalidObjectFilterError{Reason: "invalid object kind"}
		}
		return nil
	case FilterKindSparseBlob:
		if !f.sparseID.Format().Valid() || !f.sparseID.IsSet() || f.sparseID.IsNull() {
			return &InvalidObjectFilterError{Reason: "invalid sparse blob ID"}
		}
		return nil
	case FilterKindSparseSelection:
		if f.sparseSel == nil {
			return &InvalidObjectFilterError{Reason: "nil SparseSelection"}
		}
		if fn, ok := f.sparseSel.(SparseSelectionFunc); ok && fn == nil {
			return &InvalidObjectFilterError{Reason: "nil SparseSelectionFunc"}
		}
		return nil
	case FilterKindCombine:
		if len(f.subfilters) == 0 {
			return &InvalidObjectFilterError{Reason: "empty combine filter"}
		}
		for _, sub := range f.subfilters {
			if sub.IsZero() {
				return &InvalidObjectFilterError{Reason: "unset combine subfilter"}
			}
			if err := validateObjectFilterValue(sub); err != nil {
				return err
			}
		}
		return nil
	case FilterKindCustom:
		if f.custom == nil {
			return &InvalidObjectFilterError{Reason: "nil FilterProvider"}
		}
		if fn, ok := f.custom.(FilterProviderFunc); ok && fn == nil {
			return &InvalidObjectFilterError{Reason: "nil FilterProviderFunc"}
		}
		return nil
	default:
		return &InvalidObjectFilterError{Reason: fmt.Sprintf("unknown filter kind %d", uint8(f.kind))}
	}
}

func checkFilterFormat(f ObjectFilter, expectedFmt *object.Format) error {
	switch f.kind {
	case FilterKindSparseBlob:
		sFmt := f.sparseID.Format()
		if !sFmt.Valid() {
			return &object.InvalidIDError{Format: sFmt}
		}
		if expectedFmt != nil {
			if !expectedFmt.Valid() {
				*expectedFmt = sFmt
			} else if sFmt != *expectedFmt {
				return &object.FormatMismatchError{Expected: *expectedFmt, Actual: sFmt, ID: f.sparseID}
			}
		}
	case FilterKindCombine:
		for _, sub := range f.subfilters {
			if err := checkFilterFormat(sub, expectedFmt); err != nil {
				return err
			}
		}
	}
	return nil
}

// reservedCombineChars lists ASCII punctuation characters that must be
// percent-escaped inside combine: subfilter tokens.
const reservedCombineChars = "~`!@#$^&*()[]{}\\;'\",<>?"

func allowUnencodedCombineByte(b byte) bool {
	if b <= ' ' || b >= 0x7f || b == '%' || b == '+' {
		return false
	}
	return strings.IndexByte(reservedCombineChars, b) < 0
}

func encodeCombineSubspec(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if allowUnencodedCombineByte(ch) {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02x", ch)
		}
	}
	return b.String()
}

func decodeCombineSubspec(outerSpec, subspec string) (string, error) {
	if subspec == "" {
		return "", &InvalidObjectFilterError{
			Spec:   outerSpec,
			Reason: "empty subfilter in combine filter",
		}
	}
	for i := 0; i < len(subspec); i++ {
		ch := subspec[i]
		if ch <= ' ' || ch >= 0x7f || strings.IndexByte(reservedCombineChars, ch) >= 0 {
			return "", &InvalidObjectFilterError{
				Spec:   outerSpec,
				Reason: fmt.Sprintf("unescaped reserved character %q in combine subfilter", ch),
			}
		}
	}

	var out strings.Builder
	out.Grow(len(subspec))
	for i := 0; i < len(subspec); i++ {
		ch := subspec[i]
		if ch != '%' {
			out.WriteByte(ch)
			continue
		}
		if i+2 >= len(subspec) {
			return "", &InvalidObjectFilterError{
				Spec:   outerSpec,
				Reason: "truncated percent escape in combine subfilter",
			}
		}
		hi, ok1 := fromHexDigit(subspec[i+1])
		lo, ok2 := fromHexDigit(subspec[i+2])
		if !ok1 || !ok2 {
			return "", &InvalidObjectFilterError{
				Spec:   outerSpec,
				Reason: fmt.Sprintf("invalid percent escape %q in combine subfilter", subspec[i:i+3]),
			}
		}
		val := (hi << 4) | lo
		if val == 0 {
			return "", &InvalidObjectFilterError{
				Spec:   outerSpec,
				Reason: "NUL byte (%00) is invalid in combine subfilter",
			}
		}
		out.WriteByte(val)
		i += 2
	}
	return out.String(), nil
}

func fromHexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

type parsedFilterAST struct {
	kind      ObjectFilterKind
	blobLimit int64
	treeDepth int
	objKind   object.Kind
	sparseRaw string
	subs      []parsedFilterAST
}

func parseFilterSyntax(outerSpec, spec string) (parsedFilterAST, error) {
	if spec == "" || strings.IndexByte(spec, 0) >= 0 {
		return parsedFilterAST{}, &InvalidObjectFilterError{
			Spec:   outerSpec,
			Reason: "empty or NUL-containing filter specification",
		}
	}
	if spec == "auto" {
		return parsedFilterAST{}, &InvalidObjectFilterError{
			Spec:   outerSpec,
			Reason: "'auto' filter is not a valid protocol or walk filter",
		}
	}
	if spec == "blob:none" {
		return parsedFilterAST{kind: FilterKindBlobNone}, nil
	}
	if rest, ok := strings.CutPrefix(spec, "blob:limit="); ok {
		n, err := parseBlobLimitValue(outerSpec, rest)
		if err != nil {
			return parsedFilterAST{}, err
		}
		return parsedFilterAST{kind: FilterKindBlobLimit, blobLimit: n}, nil
	}
	if rest, ok := strings.CutPrefix(spec, "tree:"); ok {
		d, err := parseTreeDepthValue(outerSpec, rest)
		if err != nil {
			return parsedFilterAST{}, err
		}
		return parsedFilterAST{kind: FilterKindTreeDepth, treeDepth: d}, nil
	}
	if strings.HasPrefix(spec, "sparse:path=") {
		return parsedFilterAST{}, &InvalidObjectFilterError{
			Spec:   outerSpec,
			Reason: "sparse:path filters are unsupported",
		}
	}
	if rest, ok := strings.CutPrefix(spec, "sparse:oid="); ok {
		return parsedFilterAST{kind: FilterKindSparseBlob, sparseRaw: rest}, nil
	}
	if rest, ok := strings.CutPrefix(spec, "object:type="); ok {
		k, err := object.ParseKind(rest)
		if err != nil {
			return parsedFilterAST{}, &InvalidObjectFilterError{
				Spec:   outerSpec,
				Reason: fmt.Sprintf("unknown object type %q", rest),
			}
		}
		return parsedFilterAST{kind: FilterKindObjectType, objKind: k}, nil
	}
	if rest, ok := strings.CutPrefix(spec, "combine:"); ok {
		if rest == "" {
			return parsedFilterAST{}, &InvalidObjectFilterError{
				Spec:   outerSpec,
				Reason: "expected subfilter after combine:",
			}
		}
		parts := strings.Split(rest, "+")
		subs := make([]parsedFilterAST, len(parts))
		for i, part := range parts {
			decoded, err := decodeCombineSubspec(outerSpec, part)
			if err != nil {
				return parsedFilterAST{}, err
			}
			subAST, err := parseFilterSyntax(outerSpec, decoded)
			if err != nil {
				return parsedFilterAST{}, err
			}
			subs[i] = subAST
		}
		return parsedFilterAST{kind: FilterKindCombine, subs: subs}, nil
	}
	return parsedFilterAST{}, &InvalidObjectFilterError{
		Spec:   outerSpec,
		Reason: "unknown filter specification",
	}
}

func parseBlobLimitValue(outerSpec, s string) (int64, error) {
	if s == "" {
		return 0, &InvalidObjectFilterError{Spec: outerSpec, Reason: "empty blob:limit value"}
	}
	var factor uint64 = 1
	digits := s
	switch s[len(s)-1] {
	case 'k', 'K':
		factor = 1024
		digits = s[:len(s)-1]
	case 'm', 'M':
		factor = 1024 * 1024
		digits = s[:len(s)-1]
	case 'g', 'G':
		factor = 1024 * 1024 * 1024
		digits = s[:len(s)-1]
	}
	if digits == "" {
		return 0, &InvalidObjectFilterError{Spec: outerSpec, Reason: "missing digits in blob:limit"}
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, &InvalidObjectFilterError{Spec: outerSpec, Reason: fmt.Sprintf("invalid blob:limit value %q", s)}
		}
	}
	val, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || val > uint64(math.MaxInt64)/factor {
		return 0, &InvalidObjectFilterError{Spec: outerSpec, Reason: fmt.Sprintf("blob:limit value %q out of range", s)}
	}
	return int64(val * factor), nil
}

func parseTreeDepthValue(outerSpec, s string) (int, error) {
	if s == "" {
		return 0, &InvalidObjectFilterError{Spec: outerSpec, Reason: "empty tree:<depth> value"}
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, &InvalidObjectFilterError{Spec: outerSpec, Reason: fmt.Sprintf("invalid tree:<depth> value %q", s)}
		}
	}
	val, err := strconv.ParseUint(s, 10, 64)
	if err != nil || val > uint64(math.MaxInt) {
		return 0, &InvalidObjectFilterError{Spec: outerSpec, Reason: fmt.Sprintf("tree:<depth> value %q out of range", s)}
	}
	return int(val), nil
}

func checkFilterASTPreconditions(
	format object.Format,
	outerSpec string,
	ast parsedFilterAST,
	opts ParseFilterOptions,
	hasResolver bool,
) error {
	switch ast.kind {
	case FilterKindSparseBlob:
		return checkSparseExpressionPreconditions(format, outerSpec, ast.sparseRaw, opts, hasResolver)
	case FilterKindCombine:
		for _, subAST := range ast.subs {
			if err := checkFilterASTPreconditions(format, outerSpec, subAST, opts, hasResolver); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

func checkSparseExpressionPreconditions(
	format object.Format,
	_ string,
	expr string,
	opts ParseFilterOptions,
	hasResolver bool,
) error {
	if expr == "" || strings.IndexByte(expr, 0) >= 0 {
		return &InvalidExpressionError{
			Expression: expr,
			Operand:    expr,
			Reason:     "empty or NUL-containing revision expression",
		}
	}
	if hasResolver {
		if checker, ok := opts.BlobResolver.(BlobExpressionChecker); ok {
			return checker.CheckBlobExpression(format, expr, opts.AllowedForms)
		}
		return nil
	}
	if len(expr) == format.HexSize() {
		if _, pErr := object.ParseID(format, expr); pErr == nil {
			if opts.AllowedForms.Has(FormFullID) {
				return nil
			}
			if !opts.AllowedForms.Has(FormReferenceName) {
				return &FormRefusedError{
					Expression: expr,
					Operand:    expr,
					Form:       "full-id",
					Categories: FormFullID | FormReferenceName,
				}
			}
		}
	}
	if opts.AllowedForms == 0 {
		return &FormRefusedError{
			Expression: expr,
			Operand:    expr,
			Form:       expr,
			Categories: FormAll,
		}
	}
	return &MissingDependencyError{
		Expression: expr,
		Operand:    expr,
		Form:       expr,
		Dependency: "BlobExpressionResolver",
	}
}

func resolveFilterAST(
	ctx context.Context,
	format object.Format,
	outerSpec string,
	ast parsedFilterAST,
	opts ParseFilterOptions,
	hasResolver bool,
) (ObjectFilter, error) {
	switch ast.kind {
	case FilterKindBlobNone:
		return FilterBlobNone(), nil
	case FilterKindBlobLimit:
		return FilterBlobLimit(ast.blobLimit)
	case FilterKindTreeDepth:
		return FilterTreeDepth(ast.treeDepth)
	case FilterKindObjectType:
		return FilterObjectType(ast.objKind)
	case FilterKindSparseBlob:
		return resolveSparseExpression(ctx, format, outerSpec, ast.sparseRaw, opts, hasResolver)
	case FilterKindCombine:
		subs := make([]ObjectFilter, len(ast.subs))
		for i, subAST := range ast.subs {
			subF, err := resolveFilterAST(ctx, format, outerSpec, subAST, opts, hasResolver)
			if err != nil {
				return ObjectFilter{}, err
			}
			subs[i] = subF
		}
		return FilterCombine(subs...)
	default:
		return ObjectFilter{}, &InvalidObjectFilterError{Spec: outerSpec, Reason: "unsupported filter"}
	}
}

func resolveSparseExpression(
	ctx context.Context,
	format object.Format,
	outerSpec string,
	expr string,
	opts ParseFilterOptions,
	hasResolver bool,
) (ObjectFilter, error) {
	if hasResolver {
		res, err := opts.BlobResolver.ResolveBlobExpression(ctx, format, expr, opts.AllowedForms)
		if err != nil {
			return ObjectFilter{}, err
		}
		if err := ctx.Err(); err != nil {
			return ObjectFilter{}, err
		}
		if res.ID.IsSet() && res.ID.Format() != format {
			return ObjectFilter{}, &object.FormatMismatchError{
				Expected: format,
				Actual:   res.ID.Format(),
				ID:       res.ID,
			}
		}
		if res.KindKnown && res.Kind != object.KindBlob {
			return ObjectFilter{}, &InvalidObjectFilterError{
				Spec:   outerSpec,
				Reason: fmt.Sprintf("sparse:oid %q resolved to %s rather than blob", expr, res.Kind),
			}
		}
		if !res.ID.IsSet() || res.ID.IsNull() {
			return ObjectFilter{}, &InvalidObjectFilterError{
				Spec:   outerSpec,
				Reason: fmt.Sprintf("sparse:oid %q resolved to empty or zero ID", expr),
			}
		}
		return FilterSparseBlob(res.ID)
	}

	if err := ctx.Err(); err != nil {
		return ObjectFilter{}, err
	}
	id, err := object.ParseID(format, expr)
	if err != nil {
		return ObjectFilter{}, &InvalidExpressionError{
			Expression: expr,
			Reason:     "invalid sparse:oid hexadecimal identifier",
		}
	}
	if id.IsNull() {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Spec:   outerSpec,
			Reason: fmt.Sprintf("sparse:oid %q resolved to zero ID", expr),
		}
	}
	return FilterSparseBlob(id)
}

// ParseFilterSpec decodes a Pack Protocol v2 filter specification string into a
// typed [ObjectFilter].
func ParseFilterSpec(
	ctx context.Context,
	format object.Format,
	spec string,
	opts ParseFilterOptions,
) (ObjectFilter, error) {
	assertContext(ctx)
	if !format.Valid() {
		return ObjectFilter{}, &object.InvalidIDError{Format: format}
	}
	if !opts.AllowedForms.Valid() {
		return ObjectFilter{}, &InvalidObjectFilterError{
			Spec:   spec,
			Reason: "AllowedForms contains undefined category bits",
		}
	}
	// Pass 1: validate all filter syntax and numeric/type bounds across the entire
	// tree ahead of expression checks and cancellation.
	ast, err := parseFilterSyntax(spec, spec)
	if err != nil {
		return ObjectFilter{}, err
	}

	hasResolver := opts.BlobResolver != nil
	if fn, ok := opts.BlobResolver.(BlobExpressionResolverFunc); ok && fn == nil {
		hasResolver = false
	}

	// Pass 2: validate sparse expression form permissions, syntax, and
	// missing-dependency preconditions across all subfilters ahead of cancellation
	// and BlobResolver invocation.
	if err := checkFilterASTPreconditions(format, spec, ast, opts, hasResolver); err != nil {
		return ObjectFilter{}, err
	}

	// Pass 3: materialize typed ObjectFilter values, invoking BlobResolver when
	// supplied, and check cancellation on non-sparse specs before returning.
	f, err := resolveFilterAST(ctx, format, spec, ast, opts, hasResolver)
	if err != nil {
		return ObjectFilter{}, err
	}
	if err := ctx.Err(); err != nil {
		return ObjectFilter{}, err
	}
	return f, nil
}

// FormatFilterSpec encodes f into its canonical Pack Protocol v2 filter wire
// string, failing with [*object.CapabilityUnavailableError] if f is unset or
// contains a local-only filter such as [FilterSparseSelection] or
// [FilterCustom].
func FormatFilterSpec(f ObjectFilter) (string, error) {
	if err := validateObjectFilterValue(f); err != nil {
		return "", err
	}
	switch f.kind {
	case FilterKindNone:
		return "", &object.CapabilityUnavailableError{
			Capability:         "FormatFilterSpec",
			Subject:            "none",
			RequestedSemantics: "Pack Protocol v2 filter wire encoding requires a non-empty filter",
		}
	case FilterKindBlobNone:
		return "blob:none", nil
	case FilterKindBlobLimit:
		return fmt.Sprintf("blob:limit=%d", f.blobLimit), nil
	case FilterKindTreeDepth:
		return fmt.Sprintf("tree:%d", f.treeDepth), nil
	case FilterKindObjectType:
		return "object:type=" + f.objKind.String(), nil
	case FilterKindSparseBlob:
		return "sparse:oid=" + f.sparseID.String(), nil
	case FilterKindSparseSelection:
		return "", &object.CapabilityUnavailableError{
			Capability:         "FormatFilterSpec",
			Subject:            "sparse:selection",
			RequestedSemantics: "in-memory SparseSelection has no Pack Protocol v2 wire encoding",
		}
	case FilterKindCustom:
		return "", &object.CapabilityUnavailableError{
			Capability:         "FormatFilterSpec",
			Subject:            "custom",
			RequestedSemantics: "custom local FilterProvider has no Pack Protocol v2 wire encoding",
		}
	case FilterKindCombine:
		var b strings.Builder
		b.WriteString("combine:")
		for i, sub := range f.subfilters {
			subSpec, err := FormatFilterSpec(sub)
			if err != nil {
				return "", err
			}
			if i > 0 {
				b.WriteByte('+')
			}
			b.WriteString(encodeCombineSubspec(subSpec))
		}
		return b.String(), nil
	default:
		return "", &InvalidObjectFilterError{Reason: "unknown filter kind"}
	}
}

// --- Per-walk filter runtime state ---

type filterActionBits uint8

const (
	actionNone     filterActionBits = 0
	actionMarkSeen filterActionBits = 1 << 0
	actionShow     filterActionBits = 1 << 1
	actionSkipTree filterActionBits = 1 << 2
)

type filterBlobProbeHooks struct {
	missingPolicy      MissingPolicy
	isPromisedLeaf     func(ctx context.Context, id object.ID) (bool, error)
	onPromised         func(id object.ID, expected object.Kind, path string, hasPath bool, unclassified bool)
	onUnclassifiedOmit func(id object.ID)
	onMissing          func(id object.ID, expected object.Kind, path string, hasPath bool)
}

type filterStepOutcome struct {
	bits         filterActionBits
	suppressEmit bool
	promised     bool
	unclassified bool
	missing      bool
}

type runtimeFilterNode interface {
	step(ctx context.Context, event FilterEvent, omits map[object.ID]struct{}, hooks *filterBlobProbeHooks) (filterStepOutcome, error)
	finalizeOmits(dst map[object.ID]struct{})
}

type filterRuntime struct {
	root           runtimeFilterNode
	collectOmitted bool
	omits          map[object.ID]struct{}
}

func newFilterRuntime(
	ctx context.Context,
	objs object.Reader,
	f ObjectFilter,
	collectOmitted bool,
	sparseParser pattern.PathPatternParser,
) (*filterRuntime, error) {
	if f.IsZero() {
		return nil, nil
	}
	node, err := buildRuntimeFilterNode(ctx, objs, f, collectOmitted, sparseParser)
	if err != nil {
		return nil, err
	}
	var omits map[object.ID]struct{}
	if collectOmitted {
		omits = make(map[object.ID]struct{})
	}
	return &filterRuntime{
		root:           node,
		collectOmitted: collectOmitted,
		omits:          omits,
	}, nil
}

func (rt *filterRuntime) eval(
	ctx context.Context,
	userGivenBypass bool,
	event FilterEvent,
	hooks *filterBlobProbeHooks,
) (filterStepOutcome, error) {
	if rt == nil || userGivenBypass {
		if event.Situation == FilterSituationEndTree {
			return filterStepOutcome{bits: actionNone}, nil
		}
		return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
	}
	event.CollectOmitted = rt.collectOmitted
	out, err := rt.root.step(ctx, event, rt.omits, hooks)
	if err != nil {
		return filterStepOutcome{}, err
	}
	if hooks != nil {
		if out.promised && hooks.onPromised != nil {
			hooks.onPromised(event.ID, event.Kind, event.Path, event.HasPath, out.unclassified)
		}
		if out.missing && hooks.missingPolicy == MissingReport && hooks.onMissing != nil {
			hooks.onMissing(event.ID, event.Kind, event.Path, event.HasPath)
		}
	}
	return out, nil
}

func (rt *filterRuntime) omittedIDs() []object.ID {
	if rt == nil || !rt.collectOmitted {
		return nil
	}
	rt.root.finalizeOmits(rt.omits)
	if len(rt.omits) == 0 {
		return nil
	}
	ids := make([]object.ID, 0, len(rt.omits))
	for id := range rt.omits {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	return ids
}

func buildRuntimeFilterNode(
	ctx context.Context,
	objs object.Reader,
	f ObjectFilter,
	collectOmitted bool,
	sparseParser pattern.PathPatternParser,
) (runtimeFilterNode, error) {
	switch f.kind {
	case FilterKindBlobNone:
		return blobNoneNode{}, nil
	case FilterKindBlobLimit:
		return blobLimitNode{maxBytes: uint64(f.blobLimit)}, nil
	case FilterKindTreeDepth:
		return &treeDepthNode{
			excludeDepth: f.treeDepth,
			seenAtDepth:  make(map[object.ID]int),
		}, nil
	case FilterKindObjectType:
		return objectTypeNode{targetKind: f.objKind}, nil
	case FilterKindSparseBlob:
		sel, err := loadSparseBlobSelection(ctx, objs, f.sparseID, sparseParser)
		if err != nil {
			return nil, err
		}
		return newSparseNode(sel), nil
	case FilterKindSparseSelection:
		return newSparseNode(f.sparseSel), nil
	case FilterKindCustom:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sess, err := f.custom.NewFilterSession(ctx, objs, collectOmitted)
		if err != nil {
			return nil, err
		}
		if sess == nil {
			return nil, &InvalidObjectFilterError{Reason: "FilterProvider returned nil FilterSession"}
		}
		return &customFilterNode{session: sess}, nil
	case FilterKindCombine:
		subs := make([]combineSubState, len(f.subfilters))
		for i, sf := range f.subfilters {
			child, err := buildRuntimeFilterNode(ctx, objs, sf, collectOmitted, sparseParser)
			if err != nil {
				return nil, err
			}
			var subOmits map[object.ID]struct{}
			if collectOmitted {
				subOmits = make(map[object.ID]struct{})
			}
			subs[i] = combineSubState{
				node:  child,
				seen:  make(map[object.ID]struct{}),
				omits: subOmits,
			}
		}
		return &combineNode{subs: subs}, nil
	default:
		return nil, &InvalidObjectFilterError{Reason: "unsupported filter kind"}
	}
}

func loadSparseBlobSelection(ctx context.Context, objs object.Reader, blobID object.ID, sparseParser pattern.PathPatternParser) (SparseSelection, error) {
	if isNilSparsePatternParser(sparseParser) {
		return nil, &object.CapabilityUnavailableError{
			Capability:         "sparse-pattern-parser",
			Subject:            "ObjectWalkOptions.SparsePatternParser",
			RequestedSemantics: "non-cone sparse-checkout pattern parsing for FilterKindSparseBlob",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, err := objs.Object(ctx, blobID)
	if err != nil {
		return nil, object.AttachSourceErrorID(blobID, err)
	}
	if obj.Kind() != object.KindBlob {
		return nil, &InvalidObjectFilterError{
			Spec:   "sparse:oid=" + blobID.String(),
			Reason: fmt.Sprintf("sparse object %s is a %s, expected blob", blobID, obj.Kind()),
		}
	}
	sz, err := obj.Size(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(blobID, err)
	}
	if sz > pattern.MaxPatternFileSize {
		return nil, &InvalidObjectFilterError{
			Spec:   "sparse:oid=" + blobID.String(),
			Reason: fmt.Sprintf("sparse pattern blob %s exceeds maximum allowed size (%d bytes)", blobID, pattern.MaxPatternFileSize),
		}
	}
	data, err := object.ReadAll(ctx, obj)
	if err != nil {
		return nil, object.AttachSourceErrorID(blobID, err)
	}
	if len(data) > pattern.MaxPatternFileSize {
		return nil, &InvalidObjectFilterError{
			Spec:   "sparse:oid=" + blobID.String(),
			Reason: fmt.Sprintf("sparse pattern blob %s exceeds maximum allowed size (%d bytes)", blobID, pattern.MaxPatternFileSize),
		}
	}
	parsed, err := sparseParser.ParsePathPatterns(data)
	if err != nil {
		return nil, &InvalidObjectFilterError{
			Spec:   "sparse:oid=" + blobID.String(),
			Reason: err.Error(),
			Cause:  err,
		}
	}
	if parsed == nil {
		return nil, &InvalidObjectFilterError{
			Spec:   "sparse:oid=" + blobID.String(),
			Reason: "SparsePatternParser returned nil PathPatternMatcher",
		}
	}
	if fn, ok := parsed.(pattern.PathPatternMatcherFunc); ok && fn == nil {
		return nil, &InvalidObjectFilterError{
			Spec:   "sparse:oid=" + blobID.String(),
			Reason: "SparsePatternParser returned nil PathPatternMatcherFunc",
		}
	}
	return NewSparsePatternSelection(parsed), nil
}

// 1. blob:none
type blobNoneNode struct{}

func (blobNoneNode) step(_ context.Context, event FilterEvent, omits map[object.ID]struct{}, _ *filterBlobProbeHooks) (filterStepOutcome, error) {
	switch event.Situation {
	case FilterSituationTag, FilterSituationCommit, FilterSituationBeginTree:
		return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
	case FilterSituationEndTree:
		return filterStepOutcome{bits: actionNone}, nil
	case FilterSituationBlob:
		if omits != nil {
			omits[event.ID] = struct{}{}
		}
		return filterStepOutcome{bits: actionMarkSeen}, nil
	default:
		return filterStepOutcome{}, nil
	}
}

func (blobNoneNode) finalizeOmits(map[object.ID]struct{}) {}

// 2. blob:limit=<n>
type blobLimitNode struct {
	maxBytes uint64
}

func (n blobLimitNode) step(ctx context.Context, event FilterEvent, omits map[object.ID]struct{}, hooks *filterBlobProbeHooks) (filterStepOutcome, error) {
	switch event.Situation {
	case FilterSituationTag, FilterSituationCommit, FilterSituationBeginTree:
		return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
	case FilterSituationEndTree:
		return filterStepOutcome{bits: actionNone}, nil
	case FilterSituationBlob:
		if err := ctx.Err(); err != nil {
			return filterStepOutcome{}, err
		}
		obj, err := event.Objects.Object(ctx, event.ID)
		if err == nil {
			if obj.Kind() != object.KindBlob {
				return filterStepOutcome{}, &object.UnexpectedObjectTypeError{
					ID:       event.ID,
					Expected: object.KindBlob,
					Actual:   obj.Kind(),
				}
			}
			var sz uint64
			sz, err = obj.Size(ctx)
			if err == nil {
				if sz < n.maxBytes {
					if omits != nil {
						delete(omits, event.ID)
					}
					return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
				}
				if omits != nil {
					omits[event.ID] = struct{}{}
				}
				return filterStepOutcome{bits: actionMarkSeen}, nil
			}
		}

		// Handle promised or policy-admitted missing blob during size check.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return filterStepOutcome{}, err
		}
		if pid, ok := isPromisedErr(err, event.ID); ok && pid == event.ID {
			if n.maxBytes == 0 {
				// Every blob has uncompressed size >= 0 even without size evidence.
				if omits != nil {
					omits[event.ID] = struct{}{}
				}
				return filterStepOutcome{
					bits:         actionMarkSeen,
					suppressEmit: true,
					promised:     true,
					unclassified: false,
				}, nil
			}
			if sf, hasSF := object.UnwrapAs[promisor.SizeFetcher](event.Objects); hasSF && (hooks == nil || hooks.missingPolicy == MissingFail) {
				sizes, sfErr := sf.FetchSizes(ctx, event.ID)
				if sfErr != nil {
					return filterStepOutcome{}, object.AttachSourceErrorID(event.ID, sfErr)
				}
				if sz, found := sizes[event.ID]; found {
					if sz < n.maxBytes {
						if omits != nil {
							delete(omits, event.ID)
						}
						return filterStepOutcome{
							bits:         actionMarkSeen | actionShow,
							suppressEmit: true,
							promised:     true,
							unclassified: false,
						}, nil
					}
					if omits != nil {
						omits[event.ID] = struct{}{}
					}
					return filterStepOutcome{
						bits:         actionMarkSeen,
						suppressEmit: true,
						promised:     true,
						unclassified: false,
					}, nil
				}
			}
			if omits != nil {
				delete(omits, event.ID)
				if hooks != nil && hooks.onUnclassifiedOmit != nil {
					hooks.onUnclassifiedOmit(event.ID)
				}
			}
			return filterStepOutcome{
				bits:         actionMarkSeen | actionShow,
				suppressEmit: true,
				promised:     true,
				unclassified: true,
			}, nil
		}
		if hooks != nil && hooks.missingPolicy != MissingFail && errors.Is(err, object.ErrNotFound) {
			if omits != nil {
				delete(omits, event.ID)
			}
			return filterStepOutcome{
				bits:         actionMarkSeen | actionShow,
				suppressEmit: true,
				missing:      true,
			}, nil
		}
		return filterStepOutcome{}, object.AttachSourceErrorID(event.ID, err)
	default:
		return filterStepOutcome{}, nil
	}
}

func (blobLimitNode) finalizeOmits(map[object.ID]struct{}) {}

// 3. tree:<d>
type treeDepthNode struct {
	excludeDepth int
	currentDepth int
	seenAtDepth  map[object.ID]int
}

func updateTreeDepthOmits(id object.ID, omits map[object.ID]struct{}, include bool) bool {
	if omits == nil {
		return false
	}
	_, existed := omits[id]
	if include {
		delete(omits, id)
	} else {
		omits[id] = struct{}{}
	}
	return existed
}

func (n *treeDepthNode) step(_ context.Context, event FilterEvent, omits map[object.ID]struct{}, _ *filterBlobProbeHooks) (filterStepOutcome, error) {
	include := n.currentDepth < n.excludeDepth

	switch event.Situation {
	case FilterSituationTag, FilterSituationCommit:
		return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil

	case FilterSituationEndTree:
		n.currentDepth--
		return filterStepOutcome{bits: actionNone}, nil

	case FilterSituationBlob:
		updateTreeDepthOmits(event.ID, omits, include)
		if include {
			return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
		}
		return filterStepOutcome{bits: actionNone}, nil

	case FilterSituationBeginTree:
		prevDepth, seen := n.seenAtDepth[event.ID]
		alreadySeen := seen && n.currentDepth >= prevDepth

		var res filterActionBits
		if alreadySeen {
			res = actionSkipTree
		} else {
			beenOmitted := updateTreeDepthOmits(event.ID, omits, include)
			n.seenAtDepth[event.ID] = n.currentDepth
			if include {
				res = actionShow
			} else if omits != nil && !beenOmitted {
				res = actionNone
			} else {
				res = actionSkipTree
			}
		}
		n.currentDepth++
		return filterStepOutcome{bits: res}, nil

	default:
		return filterStepOutcome{}, nil
	}
}

func (*treeDepthNode) finalizeOmits(map[object.ID]struct{}) {}

// 4. object:type=<kind>
type objectTypeNode struct {
	targetKind object.Kind
}

func (n objectTypeNode) step(_ context.Context, event FilterEvent, _ map[object.ID]struct{}, _ *filterBlobProbeHooks) (filterStepOutcome, error) {
	switch event.Situation {
	case FilterSituationTag:
		if n.targetKind == object.KindTag {
			return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
		}
		return filterStepOutcome{bits: actionMarkSeen}, nil

	case FilterSituationCommit:
		if n.targetKind == object.KindCommit {
			return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
		}
		return filterStepOutcome{bits: actionMarkSeen}, nil

	case FilterSituationBeginTree:
		if n.targetKind == object.KindCommit || n.targetKind == object.KindTag {
			return filterStepOutcome{bits: actionSkipTree}, nil
		}
		if n.targetKind == object.KindTree {
			return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
		}
		return filterStepOutcome{bits: actionMarkSeen}, nil

	case FilterSituationBlob:
		if n.targetKind == object.KindBlob {
			return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
		}
		return filterStepOutcome{bits: actionMarkSeen}, nil

	case FilterSituationEndTree:
		return filterStepOutcome{bits: actionNone}, nil

	default:
		return filterStepOutcome{}, nil
	}
}

func (objectTypeNode) finalizeOmits(map[object.ID]struct{}) {}

// 5. sparse:oid / SparseSelection
type sparseFrame struct {
	defaultMatch    bool
	provisionalOmit bool
}

type sparseNode struct {
	sel             SparseSelection
	frames          []sparseFrame
	shownButRevisit map[object.ID]bool
}

func newSparseNode(sel SparseSelection) *sparseNode {
	return &sparseNode{
		sel:             sel,
		frames:          []sparseFrame{{defaultMatch: false, provisionalOmit: false}},
		shownButRevisit: make(map[object.ID]bool),
	}
}

func (n *sparseNode) step(ctx context.Context, event FilterEvent, omits map[object.ID]struct{}, hooks *filterBlobProbeHooks) (filterStepOutcome, error) {
	switch event.Situation {
	case FilterSituationTag, FilterSituationCommit:
		return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil

	case FilterSituationBeginTree:
		if err := ctx.Err(); err != nil {
			return filterStepOutcome{}, err
		}
		dec, err := n.sel.MatchSparse(ctx, event.Path, true)
		if err != nil {
			return filterStepOutcome{}, err
		}
		var included bool
		switch dec {
		case pattern.DecisionInclude:
			included = true
		case pattern.DecisionExclude:
			included = false
		default:
			included = n.frames[len(n.frames)-1].defaultMatch
		}
		n.frames = append(n.frames, sparseFrame{
			defaultMatch:    included,
			provisionalOmit: false,
		})
		if n.shownButRevisit[event.ID] {
			return filterStepOutcome{bits: actionNone}, nil
		}
		n.shownButRevisit[event.ID] = true
		return filterStepOutcome{bits: actionShow}, nil

	case FilterSituationEndTree:
		top := n.frames[len(n.frames)-1]
		n.frames = n.frames[:len(n.frames)-1]
		if top.provisionalOmit {
			n.frames[len(n.frames)-1].provisionalOmit = true
			return filterStepOutcome{bits: actionNone}, nil
		}
		return filterStepOutcome{bits: actionMarkSeen}, nil

	case FilterSituationBlob:
		if err := ctx.Err(); err != nil {
			return filterStepOutcome{}, err
		}
		if !event.HasPath && hooks != nil && hooks.isPromisedLeaf != nil {
			isProm, pErr := hooks.isPromisedLeaf(ctx, event.ID)
			if pErr != nil {
				return filterStepOutcome{}, pErr
			}
			if isProm {
				return filterStepOutcome{
					bits:         actionNone,
					suppressEmit: true,
					promised:     true,
					unclassified: true,
				}, nil
			}
		}
		frame := &n.frames[len(n.frames)-1]
		dec, err := n.sel.MatchSparse(ctx, event.Path, false)
		if err != nil {
			return filterStepOutcome{}, err
		}
		var included bool
		switch dec {
		case pattern.DecisionInclude:
			included = true
		case pattern.DecisionExclude:
			included = false
		default:
			included = frame.defaultMatch
		}
		if included {
			if omits != nil {
				delete(omits, event.ID)
			}
			return filterStepOutcome{bits: actionMarkSeen | actionShow}, nil
		}
		if omits != nil {
			omits[event.ID] = struct{}{}
		}
		frame.provisionalOmit = true
		return filterStepOutcome{bits: actionNone}, nil

	default:
		return filterStepOutcome{}, nil
	}
}

func (*sparseNode) finalizeOmits(map[object.ID]struct{}) {}

// 6. Custom FilterProvider
type customFilterNode struct {
	session FilterSession
}

func (n *customFilterNode) step(ctx context.Context, event FilterEvent, omits map[object.ID]struct{}, _ *filterBlobProbeHooks) (filterStepOutcome, error) {
	if err := ctx.Err(); err != nil {
		return filterStepOutcome{}, err
	}
	dec, err := n.session.Decide(ctx, event)
	if err != nil {
		return filterStepOutcome{}, err
	}
	if !dec.Subtree.Valid() {
		return filterStepOutcome{}, &InvalidObjectFilterError{
			Reason: fmt.Sprintf("custom filter returned invalid SubtreeInterest %d", uint8(dec.Subtree)),
		}
	}
	var bits filterActionBits
	if dec.Emit {
		bits |= actionShow
	}
	if dec.MarkSeen {
		bits |= actionMarkSeen
	}
	if event.Situation == FilterSituationBeginTree && !dec.Subtree.PermitsTraversal() {
		bits |= actionSkipTree
	}
	if omits != nil {
		if dec.Emit {
			delete(omits, event.ID)
		} else if dec.Omit {
			omits[event.ID] = struct{}{}
		}
	}
	return filterStepOutcome{bits: bits}, nil
}

func (*customFilterNode) finalizeOmits(map[object.ID]struct{}) {}

// 7. combine:<f1>+...+<fn>
type combineSubState struct {
	node           runtimeFilterNode
	seen           map[object.ID]struct{}
	omits          map[object.ID]struct{}
	skipTree       object.ID
	isSkippingTree bool
}

type combineNode struct {
	subs []combineSubState
}

func (n *combineNode) processSub(
	ctx context.Context,
	event FilterEvent,
	sub *combineSubState,
	hooks *filterBlobProbeHooks,
) (filterStepOutcome, error) {
	if sub.isSkippingTree {
		if event.Situation == FilterSituationEndTree && event.ID == sub.skipTree {
			sub.isSkippingTree = false
		} else {
			return filterStepOutcome{bits: actionNone}, nil
		}
	}
	if _, already := sub.seen[event.ID]; already {
		return filterStepOutcome{bits: actionNone}, nil
	}

	subEvent := event
	subEvent.CollectOmitted = sub.omits != nil
	out, err := sub.node.step(ctx, subEvent, sub.omits, hooks)
	if err != nil {
		return filterStepOutcome{}, err
	}
	if out.bits&actionMarkSeen != 0 {
		sub.seen[event.ID] = struct{}{}
	}
	if out.bits&actionSkipTree != 0 {
		sub.isSkippingTree = true
		sub.skipTree = event.ID
	}
	return out, nil
}

func (n *combineNode) step(ctx context.Context, event FilterEvent, _ map[object.ID]struct{}, hooks *filterBlobProbeHooks) (filterStepOutcome, error) {
	combined := actionShow | actionMarkSeen | actionSkipTree
	suppress := false
	promised := false
	anyUnclassified := false
	missing := false
	definiteOmitRecorded := false
	definiteRejectShow := false

	for i := range n.subs {
		subOut, err := n.processSub(ctx, event, &n.subs[i], hooks)
		if err != nil {
			return filterStepOutcome{}, err
		}
		if subOut.suppressEmit {
			suppress = true
		}
		if subOut.promised {
			promised = true
		}
		if subOut.unclassified {
			anyUnclassified = true
		}
		if subOut.missing {
			missing = true
		}
		if subOut.bits&actionShow == 0 {
			combined &^= actionShow
			if !subOut.unclassified {
				definiteRejectShow = true
				if n.subs[i].omits != nil {
					if _, inOmits := n.subs[i].omits[event.ID]; inOmits {
						definiteOmitRecorded = true
					}
				}
			}
		}
		if subOut.bits&actionMarkSeen == 0 {
			combined &^= actionMarkSeen
		}
		if !n.subs[i].isSkippingTree {
			combined &^= actionSkipTree
		}
	}

	unclassified := anyUnclassified
	if unclassified && definiteRejectShow && (!event.CollectOmitted || definiteOmitRecorded) {
		unclassified = false
	}
	return filterStepOutcome{
		bits:         combined,
		suppressEmit: suppress,
		promised:     promised,
		unclassified: unclassified,
		missing:      missing,
	}, nil
}

func (n *combineNode) finalizeOmits(dst map[object.ID]struct{}) {
	if dst == nil {
		return
	}
	for i := range n.subs {
		n.subs[i].node.finalizeOmits(n.subs[i].omits)
		for id := range n.subs[i].omits {
			dst[id] = struct{}{}
		}
		clear(n.subs[i].omits)
	}
}
