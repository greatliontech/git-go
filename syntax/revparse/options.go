// Package revparse implements the opt-in Git revision-expression compatibility
// parser, typed programmatic expression constructors, form-category and
// dependency inspection, six-rule reference and abbreviated-ID disambiguation,
// reference-history and tracking selector evaluation, commit-message search,
// tree/index path resolution, and range/parent-set walk assembly.
//
// Parsing operates purely in memory without consulting a repository, clock,
// configuration, or host environment, resolving textual date selectors through
// an explicit [DateParser] callback seam while admitting numeric epoch cutoffs
// directly. Evaluation enforces caller [revision.FormCategory] allowlists and
// required [Dependency] checks ahead of context cancellation and repository
// reads.
package revparse

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
)

const panicNilContext = "revparse: nil context.Context is misuse"

func assertContext(ctx context.Context) {
	if ctx == nil {
		panic(panicNilContext)
	}
}

// Dependency is a bitmask identifying external capabilities required to
// evaluate admitted categories of an [Expression].
type Dependency uint16

const (
	// DepObjects requires a non-nil [object.Reader] (and prefix/scan capability
	// when abbreviated object IDs or describe spellings are admitted).
	DepObjects Dependency = 1 << iota
	// DepReferences requires a non-nil [reference.Reader] (and
	// [reference.Scanner] for global commit-message searches).
	DepReferences
	// DepHistory requires a non-nil [HistorySource] in [ResolveOptions.History].
	DepHistory
	// DepIndex requires a non-nil [index.Reader] in [ResolveOptions.Index].
	DepIndex
	// DepTracking requires a non-nil [revision.TrackingSource] in
	// [ResolveOptions.Tracking].
	DepTracking
	// DepDateParser requires a non-nil [DateParser] in
	// [ResolveOptions.DateParser] for unresolved textual date selectors.
	DepDateParser
	// DepOperationNames requires a non-nil [OperationNameSource] in
	// [ResolveOptions.OperationNames] for operation-state names.
	DepOperationNames

	// DepAll combines all seven defined [Dependency] bits.
	DepAll Dependency = (1 << 7) - 1
)

// Has reports whether d contains every bit in mask (and mask is non-zero).
func (d Dependency) Has(mask Dependency) bool {
	return mask != 0 && d&mask == mask
}

// Valid reports whether d contains no undefined dependency bits.
func (d Dependency) Valid() bool {
	return d&^DepAll == 0
}

// String formats d as `"none"`, `"all"`, or `"|"`-joined dependency names.
func (d Dependency) String() string {
	if d == 0 {
		return "none"
	}
	if d == DepAll {
		return "all"
	}
	names := make([]string, 0, 4)
	for _, entry := range []struct {
		bit  Dependency
		name string
	}{
		{DepObjects, "objects"},
		{DepReferences, "references"},
		{DepHistory, "history"},
		{DepIndex, "index"},
		{DepTracking, "tracking"},
		{DepDateParser, "date-parser"},
		{DepOperationNames, "operation-names"},
	} {
		if d&entry.bit != 0 {
			names = append(names, entry.name)
		}
	}
	if extra := d &^ DepAll; extra != 0 {
		names = append(names, fmt.Sprintf("0x%x", uint16(extra)))
	}
	return strings.Join(names, "|")
}

// DateParser translates textual date specifications inside `@{<date>}`
// selectors into UTC Unix timestamps in seconds.
type DateParser interface {
	ParseDate(spec string) (int64, error)
}

// DateParserFunc adapts an ordinary function to [DateParser].
// Calling ParseDate on a nil DateParserFunc fails with
// [*revision.MissingDependencyError].
type DateParserFunc func(spec string) (int64, error)

// ParseDate implements [DateParser].
func (f DateParserFunc) ParseDate(spec string) (int64, error) {
	if f == nil {
		return 0, &revision.MissingDependencyError{
			Form:       "@{<date>}",
			Dependency: "DateParser",
		}
	}
	return f(spec)
}

func hasDateParser(dp DateParser) bool {
	if dp == nil {
		return false
	}
	if fn, ok := dp.(DateParserFunc); ok && fn == nil {
		return false
	}
	return true
}

// HistorySource supplies reference history existence checks and newest-first
// entry reads.
type HistorySource interface {
	reflog.Reader
	reflog.Checker
}

// HistoryFromReferences extracts a [HistorySource] from refs via
// [reference.UnwrapAs], returning nil when refs is nil or carries no history
// capability.
func HistoryFromReferences(refs reference.Reader) HistorySource {
	if refs == nil {
		return nil
	}
	if rl, ok := reference.UnwrapAs[reflog.Reader](refs); ok {
		if hs, isHS := rl.(HistorySource); isHS {
			return hs
		}
		if chk, hasChk := reference.UnwrapAs[reflog.Checker](refs); hasChk {
			return combinedHistorySource{r: rl, c: chk}
		}
		return HistoryFromReflogs(rl)
	}
	if hs, ok := reference.UnwrapAs[HistorySource](refs); ok {
		return hs
	}
	return nil
}

type combinedHistorySource struct {
	r reflog.Reader
	c reflog.Checker
}

var (
	_ HistorySource                  = combinedHistorySource{}
	_ reference.ValidatorReporter    = combinedHistorySource{}
	_ reference.DecoratorUnwrapper   = combinedHistorySource{}
	_ reference.CapabilityRestrictor = combinedHistorySource{}
)

func (a combinedHistorySource) UnwrapDecorator() any           { return a.r }
func (a combinedHistorySource) Validator() reference.Validator { return reference.ValidatorOf(a.r) }

func (a combinedHistorySource) CapabilityRestrictions() reference.CapabilityRestriction {
	return historyAdapterCapabilityRestrictions
}

func (a combinedHistorySource) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	entries, err := a.r.History(ctx, name)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return entries, nil
}

func (a combinedHistorySource) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return a.c.HasHistory(ctx, name)
}

// HistoryFromReflogs adapts rl to [HistorySource], delegating HasHistory to
// [reflog.Checker] when rl supports it and otherwise checking whether History
// returns at least one entry (returning false on [reference.ErrNotExist]).
func HistoryFromReflogs(rl reflog.Reader) HistorySource {
	if rl == nil {
		return nil
	}
	if hs, ok := rl.(HistorySource); ok {
		return hs
	}
	return reflogHistoryAdapter{r: rl}
}

type reflogHistoryAdapter struct {
	r reflog.Reader
}

var (
	_ HistorySource                  = reflogHistoryAdapter{}
	_ reference.ValidatorReporter    = reflogHistoryAdapter{}
	_ reference.DecoratorUnwrapper   = reflogHistoryAdapter{}
	_ reference.CapabilityRestrictor = reflogHistoryAdapter{}
)

func (a reflogHistoryAdapter) UnwrapDecorator() any           { return a.r }
func (a reflogHistoryAdapter) Validator() reference.Validator { return reference.ValidatorOf(a.r) }

func (a reflogHistoryAdapter) CapabilityRestrictions() reference.CapabilityRestriction {
	return historyAdapterCapabilityRestrictions
}

func (a reflogHistoryAdapter) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	entries, err := a.r.History(ctx, name)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return entries, nil
}

func (a reflogHistoryAdapter) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if chk, ok := reference.UnwrapAs[reflog.Checker](a.r); ok {
		return chk.HasHistory(ctx, name)
	}
	entries, err := a.r.History(ctx, name)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return len(entries) > 0, nil
}

// AliasHead wraps refs so lookups, validator checks, and unwrapped history
// capabilities addressing literal `"HEAD"` resolve against headRef instead,
// while preserving underlying store capabilities via [reference.UnwrapAs].
// When refs is nil, headRef is zero, or headRef is `"HEAD"`, refs is returned
// unchanged.
func AliasHead(refs reference.Reader, headRef reference.Name) reference.Reader {
	if refs == nil || headRef.IsZero() || headRef.String() == "HEAD" {
		return refs
	}
	return &headAliasedReader{base: refs, headRef: headRef}
}

// AliasHeadHistory wraps h so History and HasHistory queries for `"HEAD"`
// delegate to headRef. When h is nil, headRef is zero, or headRef is `"HEAD"`,
// h is returned unchanged.
func AliasHeadHistory(h HistorySource, headRef reference.Name) HistorySource {
	if h == nil || headRef.IsZero() || headRef.String() == "HEAD" {
		return h
	}
	return &headAliasedHistoryReader{reader: h, checker: h, headRef: headRef}
}

// AliasHeadReflogs wraps r so History (and HasHistory when r supports
// [reflog.Checker]) queries for `"HEAD"` delegate to headRef. When r is nil,
// headRef is zero, or headRef is `"HEAD"`, r is returned unchanged.
func AliasHeadReflogs(r reflog.Reader, headRef reference.Name) reflog.Reader {
	if r == nil || headRef.IsZero() || headRef.String() == "HEAD" {
		return r
	}
	if chk, ok := reference.UnwrapAs[reflog.Checker](r); ok {
		return &headAliasedHistoryReader{reader: r, checker: chk, headRef: headRef}
	}
	return &headAliasedReflogReader{base: r, headRef: headRef}
}

type headAliasedReader struct {
	base    reference.Reader
	headRef reference.Name
}

var (
	_ reference.Reader                = (*headAliasedReader)(nil)
	_ reference.ValidatorReporter     = (*headAliasedReader)(nil)
	_ reference.DecoratorUnwrapper    = (*headAliasedReader)(nil)
	_ reference.CapabilityInterceptor = (*headAliasedReader)(nil)
	_ reference.CapabilityRestrictor  = (*headAliasedReader)(nil)
)

const (
	historyAdapterCapabilityRestrictions = reference.RestrictConcrete |
		reference.RestrictMutations |
		reference.RestrictLookupAndHistory |
		reference.RestrictRawUnwrap
	headAliasCapabilityRestrictions = reference.RestrictConcrete |
		reference.RestrictMutations |
		reference.RestrictLookupAndHistory |
		reference.RestrictRawUnwrap
)

func aliasedValidatorOf(base any, headRef reference.Name) reference.Validator {
	baseVal := reference.ValidatorOf(base)
	if baseVal == nil {
		return nil
	}
	return &headAliasValidator{base: baseVal, headRef: headRef}
}

func (r *headAliasedReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if name.String() == "HEAD" {
		return r.base.Lookup(ctx, r.headRef)
	}
	return r.base.Lookup(ctx, name)
}

func (r *headAliasedReader) UnwrapDecorator() any {
	return r.base
}

func (r *headAliasedReader) CapabilityRestrictions() reference.CapabilityRestriction {
	return headAliasCapabilityRestrictions
}

func (r *headAliasedReader) Validator() reference.Validator {
	return aliasedValidatorOf(r.base, r.headRef)
}

func (r *headAliasedReader) InterceptedCapabilities() []any {
	var caps []any
	if sc, hasSc := reference.UnwrapAs[reference.Scanner](r.base); hasSc {
		if fm, hasFm := reference.UnwrapAs[reference.Formatter](r.base); hasFm {
			caps = append(caps, &headAliasedSource{
				headAliasedReader: r,
				scanner:           sc,
				formatter:         fm,
			})
		}
	}
	rr, hasRR := reference.UnwrapAs[reflog.Reader](r.base)
	chk, hasChk := reference.UnwrapAs[reflog.Checker](r.base)
	switch {
	case hasRR && hasChk:
		hr := &headAliasedHistoryReader{
			reader:  rr,
			checker: chk,
			headRef: r.headRef,
		}
		if lister, hasLister := reference.UnwrapAs[reflog.Lister](r.base); hasLister {
			caps = append(caps, &headAliasedFullHistoryReader{
				headAliasedHistoryReader: hr,
				lister:                   lister,
			})
		} else {
			caps = append(caps, hr)
		}
	case hasRR:
		caps = append(caps, AliasHeadReflogs(rr, r.headRef))
	case hasChk:
		caps = append(caps, &headAliasedReflogChecker{
			base:    chk,
			headRef: r.headRef,
		})
	}
	return caps
}

type headAliasedSource struct {
	*headAliasedReader
	scanner   reference.Scanner
	formatter reference.Formatter
}

var _ reference.Source = (*headAliasedSource)(nil)

func (s *headAliasedSource) Format() object.Format {
	return s.formatter.Format()
}

func (s *headAliasedSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.scanner.Each(ctx, prefix, fn)
}

type headAliasValidator struct {
	base    reference.Validator
	headRef reference.Name
}

var (
	_ reference.Validator                    = (*headAliasValidator)(nil)
	_ reference.ValidationProfileReporter    = (*headAliasValidator)(nil)
	_ reference.NoDerefResolvedExpectationer = (*headAliasValidator)(nil)
	_ reference.EnumerationFilter            = (*headAliasValidator)(nil)
	_ reference.MetadataClassifier           = (*headAliasValidator)(nil)
	_ reference.NonMemberOperandAdmitter     = (*headAliasValidator)(nil)
)

func (v *headAliasValidator) ProfileName() string {
	if pr, ok := v.base.(reference.ValidationProfileReporter); ok {
		return pr.ProfileName()
	}
	return ""
}

func (v *headAliasValidator) CompareResolvedOnNoDeref() bool {
	if nr, ok := v.base.(reference.NoDerefResolvedExpectationer); ok {
		return nr.CompareResolvedOnNoDeref()
	}
	return false
}

func (v *headAliasValidator) IncludeInScan(raw string) bool {
	return reference.IncludeInScan(v.base, raw)
}

func (v *headAliasValidator) IsNonReferenceMetadata(raw string) bool {
	return reference.IsNonReferenceMetadata(v.base, raw)
}

func (v *headAliasValidator) AdmitsNonMemberOperands() bool {
	return reference.AdmitsNonMemberOperands(v.base)
}

func (v *headAliasValidator) Validate(ctx context.Context, req reference.ValidationRequest) error {
	if (req.Op == reference.ValidateOpLookup ||
		req.Op == reference.ValidateOpHistory ||
		req.Op == reference.ValidateOpStoredTarget) &&
		req.OriginalName.String() == "HEAD" {
		req.OriginalName = v.headRef
	}
	return v.base.Validate(ctx, req)
}

type headAliasedHistoryReader struct {
	reader  reflog.Reader
	checker reflog.Checker
	headRef reference.Name
}

var (
	_ HistorySource                   = (*headAliasedHistoryReader)(nil)
	_ reference.ValidatorReporter     = (*headAliasedHistoryReader)(nil)
	_ reference.DecoratorUnwrapper    = (*headAliasedHistoryReader)(nil)
	_ reference.CapabilityInterceptor = (*headAliasedHistoryReader)(nil)
	_ reference.CapabilityRestrictor  = (*headAliasedHistoryReader)(nil)
)

func (h *headAliasedHistoryReader) UnwrapDecorator() any {
	return h.reader
}

func (h *headAliasedHistoryReader) Validator() reference.Validator {
	return aliasedValidatorOf(h.reader, h.headRef)
}

func (h *headAliasedHistoryReader) CapabilityRestrictions() reference.CapabilityRestriction {
	return headAliasCapabilityRestrictions
}

func (h *headAliasedHistoryReader) InterceptedCapabilities() []any {
	if lister, ok := reference.UnwrapAs[reflog.Lister](h.reader); ok {
		return []any{&headAliasedFullHistoryReader{
			headAliasedHistoryReader: h,
			lister:                   lister,
		}}
	}
	return nil
}

type headAliasedFullHistoryReader struct {
	*headAliasedHistoryReader
	lister reflog.Lister
}

var _ reflog.HistoryReader = (*headAliasedFullHistoryReader)(nil)

func (h *headAliasedFullHistoryReader) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return h.lister.HistoryNames(ctx)
}

func (h *headAliasedHistoryReader) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if name.String() == "HEAD" {
		name = h.headRef
	}
	return h.reader.History(ctx, name)
}

func (h *headAliasedHistoryReader) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if name.String() == "HEAD" {
		name = h.headRef
	}
	return h.checker.HasHistory(ctx, name)
}

type headAliasedReflogReader struct {
	base    reflog.Reader
	headRef reference.Name
}

var (
	_ reflog.Reader                  = (*headAliasedReflogReader)(nil)
	_ reference.ValidatorReporter    = (*headAliasedReflogReader)(nil)
	_ reference.DecoratorUnwrapper   = (*headAliasedReflogReader)(nil)
	_ reference.CapabilityRestrictor = (*headAliasedReflogReader)(nil)
)

func (r *headAliasedReflogReader) UnwrapDecorator() any {
	return r.base
}

func (r *headAliasedReflogReader) Validator() reference.Validator {
	return aliasedValidatorOf(r.base, r.headRef)
}

func (r *headAliasedReflogReader) CapabilityRestrictions() reference.CapabilityRestriction {
	return headAliasCapabilityRestrictions
}

func (r *headAliasedReflogReader) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if name.String() == "HEAD" {
		name = r.headRef
	}
	return r.base.History(ctx, name)
}

type headAliasedReflogChecker struct {
	base    reflog.Checker
	headRef reference.Name
}

var (
	_ reflog.Checker                 = (*headAliasedReflogChecker)(nil)
	_ reference.ValidatorReporter    = (*headAliasedReflogChecker)(nil)
	_ reference.DecoratorUnwrapper   = (*headAliasedReflogChecker)(nil)
	_ reference.CapabilityRestrictor = (*headAliasedReflogChecker)(nil)
)

func (c *headAliasedReflogChecker) UnwrapDecorator() any {
	return c.base
}

func (c *headAliasedReflogChecker) Validator() reference.Validator {
	return aliasedValidatorOf(c.base, c.headRef)
}

func (c *headAliasedReflogChecker) CapabilityRestrictions() reference.CapabilityRestriction {
	return headAliasCapabilityRestrictions
}

func (c *headAliasedReflogChecker) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if name.String() == "HEAD" {
		name = c.headRef
	}
	return c.base.HasHistory(ctx, name)
}

// OperationName identifies an operation-state pseudo-name resolved outside the
// reference store.
type OperationName uint8

const (
	// OperationFetchHead names `FETCH_HEAD`.
	OperationFetchHead OperationName = 1
	// OperationMergeHead names `MERGE_HEAD`.
	OperationMergeHead OperationName = 2
)

// Valid reports whether n is a defined [OperationName].
func (n OperationName) Valid() bool {
	return n == OperationFetchHead || n == OperationMergeHead
}

// String returns `"FETCH_HEAD"`, `"MERGE_HEAD"`, or `"OperationName(N)"`.
func (n OperationName) String() string {
	switch n {
	case OperationFetchHead:
		return "FETCH_HEAD"
	case OperationMergeHead:
		return "MERGE_HEAD"
	default:
		return "OperationName(" + strconv.FormatUint(uint64(n), 10) + ")"
	}
}

// FetchHeadRecord represents one `FETCH_HEAD` record with its merge-eligibility
// marker.
type FetchHeadRecord struct {
	ID          object.ID
	NotForMerge bool
}

// OperationNameSource resolves `FETCH_HEAD` and `MERGE_HEAD` from
// caller-supplied operation-state values.
type OperationNameSource interface {
	LookupOperationName(name OperationName) (object.ID, bool)
}

// OperationNameSourceFunc adapts an ordinary function to [OperationNameSource].
// A nil function yields `(object.ID{}, false)`.
type OperationNameSourceFunc func(name OperationName) (object.ID, bool)

// LookupOperationName implements [OperationNameSource].
func (f OperationNameSourceFunc) LookupOperationName(name OperationName) (object.ID, bool) {
	if f == nil {
		return object.ID{}, false
	}
	return f(name)
}

func hasOperationNameSource(src OperationNameSource) bool {
	if src == nil {
		return false
	}
	if fn, ok := src.(OperationNameSourceFunc); ok && fn == nil {
		return false
	}
	return true
}

// OperationNames implements [OperationNameSource] over structured `FETCH_HEAD`
// and `MERGE_HEAD` slices.
//
// For [OperationFetchHead], LookupOperationName selects the first non-null
// record with `NotForMerge == false`, falling back to the first non-null record
// overall when all records are marked not-for-merge. For [OperationMergeHead],
// LookupOperationName selects the first non-null ID in MergeHeads.
type OperationNames struct {
	FetchHead  []FetchHeadRecord
	MergeHeads []object.ID
}

// LookupOperationName implements [OperationNameSource].
func (o OperationNames) LookupOperationName(name OperationName) (object.ID, bool) {
	switch name {
	case OperationFetchHead:
		var fallback object.ID
		hasFallback := false
		for _, r := range o.FetchHead {
			if !r.ID.IsSet() || r.ID.IsNull() {
				continue
			}
			if !r.NotForMerge {
				return r.ID, true
			}
			if !hasFallback {
				fallback = r.ID
				hasFallback = true
			}
		}
		if hasFallback {
			return fallback, true
		}
		return object.ID{}, false
	case OperationMergeHead:
		for _, id := range o.MergeHeads {
			if id.IsSet() && !id.IsNull() {
				return id, true
			}
		}
		return object.ID{}, false
	default:
		return object.ID{}, false
	}
}

// ParseOptions configures [ParseWithOptions] using plain value fields. Its zero
// value leaves AllowedForms equal to 0, refusing all revision forms; use
// [DefaultParseOptions] to admit all forms.
type ParseOptions struct {
	AllowedForms revision.FormCategory
	DateParser   DateParser
}

// DefaultParseOptions returns [ParseOptions] admitting [revision.FormAll].
func DefaultParseOptions() ParseOptions {
	return ParseOptions{
		AllowedForms: revision.FormAll,
	}
}

// ResolveOptions configures [Eval], [Resolve], [ResolveObject], [ResolveCommit],
// [ResolveRange], and [NewBlobExpressionResolver] using plain scalar and
// narrow-interface fields. Its zero value leaves AllowedForms equal to 0,
// refusing all revision forms; use [DefaultResolveOptions] to admit all forms.
type ResolveOptions struct {
	AllowedForms       revision.FormCategory
	Disambiguate       revision.DisambiguationHint
	History            HistorySource
	Index              index.Reader
	Tracking           revision.TrackingSource
	DateParser         DateParser
	OperationNames     OperationNameSource
	RegexCompiler      regex.Compiler
	RegexLocale        regex.Locale
	CommandPrefix      string
	AllowPromisorFetch bool
}

// DefaultResolveOptions returns [ResolveOptions] admitting [revision.FormAll].
func DefaultResolveOptions() ResolveOptions {
	return ResolveOptions{
		AllowedForms: revision.FormAll,
	}
}
