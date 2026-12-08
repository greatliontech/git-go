package content

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
)

// DiffPredicate evaluates whether a TreeDifference is selected by a custom
// caller-supplied selection stage.
type DiffPredicate interface {
	MatchDiff(ctx context.Context, d diff.TreeDifference) (bool, error)
}

// DiffPredicateFunc adapts an ordinary function to DiffPredicate.
type DiffPredicateFunc func(ctx context.Context, d diff.TreeDifference) (bool, error)

// MatchDiff implements DiffPredicate.
func (f DiffPredicateFunc) MatchDiff(ctx context.Context, d diff.TreeDifference) (bool, error) {
	if f == nil {
		return false, nil
	}
	return f(ctx, d)
}

// OccurrenceMatcher counts non-overlapping occurrences of a target needle in
// content left-to-right, stopping early and returning limit when limit > 0 and
// the count reaches limit.
type OccurrenceMatcher interface {
	CountOccurrences(ctx context.Context, content []byte, limit uint64) (uint64, error)
}

// OccurrenceMatcherFunc adapts an ordinary function to OccurrenceMatcher.
type OccurrenceMatcherFunc func(ctx context.Context, content []byte, limit uint64) (uint64, error)

// CountOccurrences implements OccurrenceMatcher.
func (f OccurrenceMatcherFunc) CountOccurrences(ctx context.Context, content []byte, limit uint64) (uint64, error) {
	if f == nil {
		return 0, nil
	}
	return f(ctx, content, limit)
}

// PickaxeKind identifies the Git pickaxe content-search mode.
type PickaxeKind uint8

const (
	// PickaxeNone disables content search.
	PickaxeNone PickaxeKind = iota
	// PickaxeOccurrences (-S<block>) retains differences where the count of
	// non-overlapping occurrences of Needle differs between old and new content.
	PickaxeOccurrences
	// PickaxeChangedLines (-G<regex>) retains differences whose line diff has at
	// least one added or removed line matching Needle.
	PickaxeChangedLines
	// PickaxeObjects (--find-object=<id>) retains differences where a present
	// side's object ID is in Objects.
	PickaxeObjects
)

// String returns the canonical name of k.
func (k PickaxeKind) String() string {
	switch k {
	case PickaxeNone:
		return "none"
	case PickaxeOccurrences:
		return "occurrences"
	case PickaxeChangedLines:
		return "changed_lines"
	case PickaxeObjects:
		return "objects"
	default:
		return fmt.Sprintf("PickaxeKind(%d)", uint8(k))
	}
}

// ContentSearchOptions configures the pickaxe / content-search selection stage.
// Zero values represent literal off/zero settings; use
// DefaultContentSearchOptions for standard content and line-comparison
// defaults.
type ContentSearchOptions struct {
	// Kind selects the pickaxe mode when no direct Predicate, OccurrenceMatcher,
	// or ChangedLineMatcher is supplied.
	Kind PickaxeKind
	// Needle is the search string or regular expression for PickaxeOccurrences
	// (-S) or PickaxeChangedLines (-G).
	Needle string
	// PickaxeRegex (--pickaxe-regex) treats Needle as a regular expression for
	// PickaxeOccurrences (-S), using Dialect (defaulting to [regex.DialectERE]).
	// Combining PickaxeRegex with PickaxeChangedLines (-G) fails with
	// diff.ErrInvalidComparisonOptions.
	PickaxeRegex bool
	// Dialect optionally selects the regular expression dialect (such as
	// [regex.DialectPerl] for PCRE2 or [regex.DialectBRE]) when compiling Needle
	// for PickaxeChangedLines (-G) or PickaxeOccurrences (-S) with PickaxeRegex.
	// When empty, [regex.DialectERE] is used.
	Dialect regex.Dialect
	// Objects is the target object ID set for PickaxeObjects (--find-object).
	Objects []object.ID
	// AllOrNone (--pickaxe-all) retains the entire difference slice when at least
	// one difference matches, or none otherwise. Combining AllOrNone with
	// PickaxeObjects fails with diff.ErrInvalidComparisonOptions.
	AllOrNone bool
	// IgnoreCase (-i / --regexp-ignore-case) enables case folding for
	// PickaxeOccurrences and PickaxeChangedLines.
	IgnoreCase bool

	// Predicate optionally supplies a direct difference predicate over
	// TreeDifference without requiring a regex provider.
	Predicate DiffPredicate
	// OccurrenceMatcher optionally supplies a direct occurrence-counting matcher
	// for -S without requiring a regex provider.
	OccurrenceMatcher OccurrenceMatcher
	// ChangedLineMatcher optionally supplies a direct line predicate for -G without
	// requiring a regex provider.
	ChangedLineMatcher lines.LineMatcher

	// Source optionally supplies blob sizes and content bytes via
	// [LoadSideContent] (see [diff.ReaderContentSource] and
	// [diff.EntryContentSource]).
	Source diff.ContentSource
	// InboundConverter optionally normalizes worktree regular-file bytes.
	InboundConverter diff.InboundConverter
	// WorktreeOldSide and WorktreeNewSide mark sides backed by worktree files.
	WorktreeOldSide bool
	WorktreeNewSide bool
	// Content configures binary classification, line comparison (context,
	// inter-hunk context, max comparison size), per-path Profiles (including
	// textconv), RegexCompiler, Locale, ForceText, AllowTextconv, and
	// AllowProgramExec.
	Content Options
}

// DefaultContentSearchOptions returns ContentSearchOptions with content search
// disabled (PickaxeNone) and standard content/line-comparison defaults.
func DefaultContentSearchOptions() ContentSearchOptions {
	return ContentSearchOptions{
		Content: DefaultOptions(),
	}
}

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func normalizeContentSearchOptions(opts ContentSearchOptions) ContentSearchOptions {
	if fn, ok := opts.Predicate.(DiffPredicateFunc); ok && fn == nil {
		opts.Predicate = nil
	}
	if fn, ok := opts.OccurrenceMatcher.(OccurrenceMatcherFunc); ok && fn == nil {
		opts.OccurrenceMatcher = nil
	}
	if fn, ok := opts.ChangedLineMatcher.(lines.LineMatcherFunc); ok && fn == nil {
		opts.ChangedLineMatcher = nil
	}
	if fn, ok := opts.InboundConverter.(diff.InboundConverterFunc); ok && fn == nil {
		opts.InboundConverter = nil
	}
	if fn, ok := opts.Content.BinaryClassifier.(diff.BinaryClassifierFunc); ok && fn == nil {
		opts.Content.BinaryClassifier = nil
	}
	if fn, ok := opts.Content.Profiles.(ProfileResolverFunc); ok && fn == nil {
		opts.Content.Profiles = nil
	}
	if fn, ok := opts.Content.RegexCompiler.(regex.CompilerFunc); ok && fn == nil {
		opts.Content.RegexCompiler = nil
	}
	return opts
}

// ValidateContentSearchOptions validates that opts specifies a consistent
// pickaxe mode, search predicate or matcher, and content comparison options.
func ValidateContentSearchOptions(opts ContentSearchOptions) error {
	opts = normalizeContentSearchOptions(opts)
	activeKinds := 0
	if opts.Predicate != nil {
		activeKinds++
	}
	if opts.OccurrenceMatcher != nil {
		activeKinds++
	}
	if opts.ChangedLineMatcher != nil {
		activeKinds++
	}
	switch opts.Kind {
	case PickaxeNone:
		if len(opts.Objects) > 0 {
			return &diff.InvalidComparisonOptionsError{
				Option: "Objects",
				Reason: "Objects requires Kind == PickaxeObjects",
			}
		}
		if opts.Needle != "" && opts.OccurrenceMatcher == nil && opts.ChangedLineMatcher == nil && opts.Predicate == nil {
			return &diff.InvalidComparisonOptionsError{
				Option: "Needle",
				Value:  opts.Needle,
				Reason: "Needle requires PickaxeOccurrences or PickaxeChangedLines",
			}
		}
	case PickaxeOccurrences:
		if opts.OccurrenceMatcher == nil {
			activeKinds++
		}
		if len(opts.Objects) > 0 {
			activeKinds++
		}
	case PickaxeChangedLines:
		if opts.ChangedLineMatcher == nil {
			activeKinds++
		}
		if len(opts.Objects) > 0 {
			activeKinds++
		}
	case PickaxeObjects:
		activeKinds++
		if opts.Needle != "" {
			activeKinds++
		}
	default:
		return &diff.InvalidComparisonOptionsError{
			Option: "Kind",
			Value:  opts.Kind.String(),
			Reason: "unknown pickaxe content search kind",
		}
	}

	if activeKinds > 1 {
		return &diff.InvalidComparisonOptionsError{
			Option: "Kind",
			Reason: "at most one content search kind (-S, -G, --find-object, or direct matcher) may be specified",
		}
	}

	effectiveG := opts.Kind == PickaxeChangedLines || opts.ChangedLineMatcher != nil
	effectiveObj := opts.Kind == PickaxeObjects
	effectiveS := opts.Kind == PickaxeOccurrences || opts.OccurrenceMatcher != nil

	if opts.Dialect != "" && effectiveObj {
		return &diff.InvalidComparisonOptionsError{
			Option: "Dialect",
			Value:  string(opts.Dialect),
			Reason: "Dialect cannot be combined with --find-object (PickaxeObjects)",
		}
	}
	if opts.Kind == PickaxeOccurrences && !opts.PickaxeRegex && opts.Dialect != "" && opts.Dialect != regex.DialectFixed {
		return &diff.InvalidComparisonOptionsError{
			Option: "Dialect",
			Value:  string(opts.Dialect),
			Reason: "non-fixed Dialect with -S (PickaxeOccurrences) requires PickaxeRegex",
		}
	}

	if opts.PickaxeRegex && effectiveG {
		return &diff.InvalidComparisonOptionsError{
			Option: "PickaxeRegex",
			Reason: "--pickaxe-regex cannot be combined with -G (PickaxeChangedLines)",
		}
	}
	if opts.PickaxeRegex && !effectiveS && opts.Kind != PickaxeNone {
		return &diff.InvalidComparisonOptionsError{
			Option: "PickaxeRegex",
			Reason: "--pickaxe-regex may only be used with -S (PickaxeOccurrences)",
		}
	}
	if opts.AllOrNone && effectiveObj {
		return &diff.InvalidComparisonOptionsError{
			Option: "AllOrNone",
			Reason: "--pickaxe-all cannot be combined with --find-object (PickaxeObjects)",
		}
	}

	if opts.Kind == PickaxeOccurrences && opts.OccurrenceMatcher == nil && opts.Needle == "" {
		return &diff.InvalidComparisonOptionsError{
			Option: "Needle",
			Reason: "-S (PickaxeOccurrences) requires a non-empty needle or OccurrenceMatcher",
		}
	}
	if opts.Kind == PickaxeChangedLines && opts.ChangedLineMatcher == nil && opts.Needle == "" {
		return &diff.InvalidComparisonOptionsError{
			Option: "Needle",
			Reason: "-G (PickaxeChangedLines) requires a non-empty needle or ChangedLineMatcher",
		}
	}
	if opts.Kind == PickaxeObjects && len(opts.Objects) == 0 {
		return &diff.InvalidComparisonOptionsError{
			Option: "Objects",
			Reason: "--find-object (PickaxeObjects) requires at least one object ID",
		}
	}
	for i, id := range opts.Objects {
		if !id.IsSet() || id.IsNull() {
			return &diff.InvalidComparisonOptionsError{
				Option: fmt.Sprintf("Objects[%d]", i),
				Value:  id.String(),
				Reason: "target object ID must be non-zero and valid",
			}
		}
	}

	if err := lines.ValidateOptions(opts.Content.Lines); err != nil {
		var invLine *lines.InvalidLineOptionsError
		if errors.As(err, &invLine) {
			return &diff.InvalidComparisonOptionsError{
				Option: invLine.Option,
				Value:  invLine.Value,
				Reason: invLine.Reason,
				Cause:  err,
			}
		}
		return err
	}
	if opts.Content.BinarySizeThreshold < 0 {
		return &diff.InvalidComparisonOptionsError{
			Option: "BinarySizeThreshold",
			Value:  fmt.Sprintf("%d", opts.Content.BinarySizeThreshold),
			Reason: "binary size threshold must be non-negative",
		}
	}
	return nil
}

// PrecompileContentSearch validates opts and compiles any pattern-based
// occurrence (-S) or changed-line (-G) matcher once so the returned
// [ContentSearchOptions] can be reused across multiple [ContentSearch] or
// [RunPipeline] calls without recompiling regular expressions on each call.
func PrecompileContentSearch(ctx context.Context, opts ContentSearchOptions) (ContentSearchOptions, error) {
	if ctx == nil {
		panic("content: nil context.Context in PrecompileContentSearch is misuse")
	}
	opts = normalizeContentSearchOptions(opts)
	if err := ValidateContentSearchOptions(opts); err != nil {
		return ContentSearchOptions{}, err
	}
	compileCtx := context.Background()
	if ctx.Err() == nil {
		compileCtx = ctx
	}
	if opts.OccurrenceMatcher == nil && opts.Kind == PickaxeOccurrences {
		occMatcher, err := buildOccurrenceMatcher(compileCtx, opts)
		if err != nil {
			return ContentSearchOptions{}, err
		}
		opts.OccurrenceMatcher = occMatcher
	}
	if opts.ChangedLineMatcher == nil && opts.Kind == PickaxeChangedLines {
		rawLineMatcher, err := buildChangedLineMatcher(compileCtx, opts)
		if err != nil {
			return ContentSearchOptions{}, err
		}
		opts.ChangedLineMatcher = lines.LineMatcherFunc(func(mCtx context.Context, lineStr string) (bool, error) {
			if !strings.HasSuffix(lineStr, "\n") {
				lineStr += "\n"
			}
			return rawLineMatcher.MatchLine(mCtx, lineStr)
		})
	}
	if err := ctx.Err(); err != nil {
		return ContentSearchOptions{}, err
	}
	return opts, nil
}

// ContentSearch filters diffs according to opts, preserving incoming order
// among retained differences.
func ContentSearch(ctx context.Context, diffs []diff.TreeDifference, opts ContentSearchOptions) ([]diff.TreeDifference, error) {
	if ctx == nil {
		panic("content: nil context.Context in ContentSearch is misuse")
	}
	opts = normalizeContentSearchOptions(opts)
	if err := ValidateContentSearchOptions(opts); err != nil {
		return nil, err
	}

	// If no search is active, return a cloned slice after checking cancellation.
	if opts.Predicate == nil &&
		opts.OccurrenceMatcher == nil &&
		opts.ChangedLineMatcher == nil &&
		opts.Kind == PickaxeNone {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return slices.Clone(diffs), nil
	}

	// Compile any required regex upfront (ahead of initial cancellation when
	// pattern syntax or provider capability is invalid).
	compileCtx := context.Background()
	if ctx.Err() == nil {
		compileCtx = ctx
	}

	occMatcher := opts.OccurrenceMatcher
	lineMatcher := opts.ChangedLineMatcher
	fromGPattern := false

	if occMatcher == nil && opts.Kind == PickaxeOccurrences {
		var err error
		occMatcher, err = buildOccurrenceMatcher(compileCtx, opts)
		if err != nil {
			return nil, err
		}
	}
	if lineMatcher == nil && opts.Kind == PickaxeChangedLines {
		var err error
		lineMatcher, err = buildChangedLineMatcher(compileCtx, opts)
		if err != nil {
			return nil, err
		}
		fromGPattern = true
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return contentSearchPrecompiled(ctx, diffs, opts, occMatcher, lineMatcher, fromGPattern)
}

func contentSearchPrecompiled(
	ctx context.Context,
	diffs []diff.TreeDifference,
	opts ContentSearchOptions,
	occMatcher OccurrenceMatcher,
	lineMatcher lines.LineMatcher,
	fromGPattern bool,
) ([]diff.TreeDifference, error) {
	if len(diffs) == 0 {
		return nil, nil
	}

	var objSet map[object.ID]struct{}
	if opts.Kind == PickaxeObjects {
		objSet = make(map[object.ID]struct{}, len(opts.Objects))
		for _, id := range opts.Objects {
			objSet[id] = struct{}{}
		}
	}

	if opts.AllOrNone {
		for _, d := range diffs {
			matched, err := matchSingleDiff(ctx, d, opts, objSet, occMatcher, lineMatcher, fromGPattern)
			if err != nil {
				return nil, err
			}
			if matched {
				return slices.Clone(diffs), nil
			}
		}
		return nil, nil
	}

	out := make([]diff.TreeDifference, 0, len(diffs))
	for _, d := range diffs {
		matched, err := matchSingleDiff(ctx, d, opts, objSet, occMatcher, lineMatcher, fromGPattern)
		if err != nil {
			return nil, err
		}
		if matched {
			out = append(out, d)
		}
	}
	return out, nil
}

func mapPickaxeCompileError(ctx context.Context, dialect regex.Dialect, role, pattern, invalidReason string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx.Err() != nil && errors.Is(err, ctx.Err())) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var capErr *diff.CapabilityUnavailableError
	if errors.As(err, &capErr) {
		return err
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) {
		return &diff.CapabilityUnavailableError{
			Capability: dialectCapabilityName(dialect),
			Role:       role,
			Reason:     err.Error(),
			Cause:      err,
		}
	}
	if errors.Is(err, regex.ErrPatternTooCostly) || errors.Is(err, regex.ErrEngineFailed) {
		return err
	}
	return &InvalidPatternError{
		Role:    role,
		Pattern: pattern,
		Reason:  invalidReason,
		Cause:   err,
	}
}

func buildOccurrenceMatcher(ctx context.Context, opts ContentSearchOptions) (OccurrenceMatcher, error) {
	needsRegex := opts.PickaxeRegex || (opts.IgnoreCase && hasNonASCII(opts.Needle))
	if !needsRegex {
		needleBytes := []byte(opts.Needle)
		if opts.IgnoreCase {
			lowerNeedle := asciiLowerBytes(needleBytes)
			return OccurrenceMatcherFunc(func(ctx context.Context, data []byte, limit uint64) (uint64, error) {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				return countASCIICaseInsensitive(data, lowerNeedle, limit), nil
			}), nil
		}
		return OccurrenceMatcherFunc(func(ctx context.Context, data []byte, limit uint64) (uint64, error) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			return countExactBytes(data, needleBytes, limit), nil
		}), nil
	}

	// Range capability is required for regex occurrence counting.
	if opts.Content.RegexCompiler == nil {
		return nil, &diff.CapabilityUnavailableError{
			Capability: "regex_range",
			Role:       "pickaxe_regex",
			Reason:     "no regex.Compiler provided for regex occurrence counting",
		}
	}

	patternStr := opts.Needle
	dialect := opts.Dialect
	if dialect == "" {
		dialect = regex.DialectERE
	}
	if !opts.PickaxeRegex {
		// Non-ASCII needle with -i uses quoted BRE in newline + case-insensitive mode.
		patternStr = quote.BasicRegexQuote(opts.Needle)
		dialect = regex.DialectBRE
	}
	compileOpts := regex.CompileOptions{
		Dialect:         dialect,
		CaseInsensitive: opts.IgnoreCase,
		Newline:         true,
		Locale:          regex.EffectiveLocale(opts.Content.Locale),
		Origin:          "pickaxe_regex",
	}
	matcher, err := opts.Content.RegexCompiler.Compile(ctx, patternStr, compileOpts)
	if err != nil {
		return nil, mapPickaxeCompileError(ctx, dialect, "pickaxe_regex", opts.Needle, "invalid pickaxe regular expression", err)
	}
	if matcher == nil {
		return nil, &diff.CapabilityUnavailableError{
			Capability: "regex_range",
			Role:       "pickaxe_regex",
			Reason:     "compiler returned nil matcher",
		}
	}
	caps := matcher.Capabilities()
	if !caps.Ranges {
		return nil, &diff.CapabilityUnavailableError{
			Capability: "regex_range",
			Role:       "pickaxe_regex",
			Reason:     "matcher lacks match range capability required for occurrence counting",
		}
	}
	if !caps.SubjectContext {
		return nil, &diff.CapabilityUnavailableError{
			Capability: "subject_context",
			Role:       "pickaxe_regex",
			Reason:     "matcher lacks subject context capability required for occurrence counting",
		}
	}
	safe := regex.Serialize(matcher)
	return OccurrenceMatcherFunc(func(ctx context.Context, data []byte, limit uint64) (uint64, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return countRegexOccurrences(ctx, safe, data, limit)
	}), nil
}

func buildChangedLineMatcher(ctx context.Context, opts ContentSearchOptions) (lines.LineMatcher, error) {
	return CompileLineMatcherWithOptions(ctx, opts.Content.RegexCompiler, opts.Needle, LineMatcherOptions{
		Dialect:         opts.Dialect,
		Locale:          opts.Content.Locale,
		CaseInsensitive: opts.IgnoreCase,
		Role:            "pickaxe_g",
	})
}

func countExactBytes(data, needle []byte, limit uint64) uint64 {
	if len(needle) == 0 || len(data) == 0 {
		return 0
	}
	var cnt uint64
	rem := data
	for len(rem) >= len(needle) {
		idx := bytes.Index(rem, needle)
		if idx < 0 {
			break
		}
		rem = rem[idx+len(needle):]
		cnt++
		if limit > 0 && cnt == limit {
			return cnt
		}
	}
	return cnt
}

func asciiLowerBytes(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return out
}

func countASCIICaseInsensitive(data, lowerNeedle []byte, limit uint64) uint64 {
	nLen := len(lowerNeedle)
	if nLen == 0 || len(data) < nLen {
		return 0
	}
	var cnt uint64
	first := lowerNeedle[0]
	i := 0
	maxStart := len(data) - nLen
	for i <= maxStart {
		c := data[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			i++
			continue
		}
		matched := true
		for j := 1; j < nLen; j++ {
			cj := data[i+j]
			if cj >= 'A' && cj <= 'Z' {
				cj += 'a' - 'A'
			}
			if cj != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			cnt++
			if limit > 0 && cnt == limit {
				return cnt
			}
			i += nLen
		} else {
			i++
		}
	}
	return cnt
}

func countRegexOccurrences(ctx context.Context, matcher regex.Matcher, data []byte, limit uint64) (uint64, error) {
	if len(data) == 0 {
		return 0, nil
	}
	text := string(data)
	caps := matcher.Capabilities()
	var cnt uint64
	notBOL := false
	for len(text) > 0 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		req := regex.Request{
			Subject:   text,
			NotBOL:    notBOL,
			MaxGroups: 0,
		}
		res, err := matcher.Search(ctx, req)
		if err != nil {
			if errors.Is(err, regex.ErrCapabilityUnavailable) {
				return 0, &diff.CapabilityUnavailableError{
					Capability: "subject_context",
					Role:       "pickaxe_regex",
					Reason:     err.Error(),
					Cause:      err,
				}
			}
			return 0, err
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := regex.ValidateMatch(req, caps, res); err != nil {
			return 0, err
		}
		if !res.Matched {
			break
		}
		notBOL = true
		so := res.Range.Start
		eo := res.Range.End
		text = text[eo:]
		if so == eo && len(text) > 0 {
			text = text[1:]
		}
		cnt++
		if limit > 0 && cnt == limit {
			return cnt, nil
		}
	}
	return cnt, nil
}

func matchSingleDiff(
	ctx context.Context,
	d diff.TreeDifference,
	opts ContentSearchOptions,
	objSet map[object.ID]struct{},
	occMatcher OccurrenceMatcher,
	lineMatcher lines.LineMatcher,
	fromGPattern bool,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	if opts.Predicate != nil {
		return opts.Predicate.MatchDiff(ctx, d)
	}

	// Skip unmerged pairs.
	if d.Status == diff.StatusUnmerged || (!d.Old.Present && !d.New.Present) {
		return false, nil
	}

	// Object search (--find-object) checks present side IDs directly without
	// reading content.
	if opts.Kind == PickaxeObjects {
		if d.Old.Present {
			if _, ok := objSet[d.Old.ID]; ok {
				return true, nil
			}
		}
		if d.New.Present {
			if _, ok := objSet[d.New.ID]; ok {
				return true, nil
			}
		}
		return false, nil
	}

	oldProf := DefaultProfile()
	if d.Old.Present {
		var err error
		oldProf, err = ResolveSideProfile(ctx, opts.Content.Profiles, d.Old.Path)
		if err != nil {
			return false, err
		}
	}
	newProf := DefaultProfile()
	if d.New.Present {
		if d.Old.Present && d.New.Path == d.Old.Path {
			newProf = oldProf
		} else {
			var err error
			newProf, err = ResolveSideProfile(ctx, opts.Content.Profiles, d.New.Path)
			if err != nil {
				return false, err
			}
		}
	}

	hasOldTC := opts.Content.AllowTextconv && d.Old.Present && d.Old.Mode != object.ModeSymlink && oldProf.Textconv != nil
	hasNewTC := opts.Content.AllowTextconv && d.New.Present && d.New.Mode != object.ModeSymlink && newProf.Textconv != nil
	sameTC := !hasOldTC && !hasNewTC
	if hasOldTC && hasNewTC && oldProf.TextconvIdentity != "" && oldProf.TextconvIdentity == newProf.TextconvIdentity {
		sameTC = true
	}

	// Skip same-path unmodified pairs unless the two sides select different text
	// conversions.
	if sameTC && isUnmodifiedPair(d) {
		return false, nil
	}

	// Non-blob entries (directories, gitlinks) have no blob content to load.
	if (d.Old.Present && !diff.IsBlobEntryMode(d.Old.Mode)) || (d.New.Present && !diff.IsBlobEntryMode(d.New.Mode)) {
		return false, nil
	}

	if occMatcher != nil {
		// -S (PickaxeOccurrences): absent side counts 0; binary content is searched
		// like text.
		var c1 uint64
		if d.Old.Present {
			oldBytes, _, err := loadPickaxeSide(ctx, false, d.Old, oldProf, true, opts)
			if err != nil {
				return false, err
			}
			c1, err = occMatcher.CountOccurrences(ctx, oldBytes, 0)
			if err != nil {
				return false, err
			}
		}
		var c2 uint64
		if d.New.Present {
			newBytes, _, err := loadPickaxeSide(ctx, true, d.New, newProf, true, opts)
			if err != nil {
				return false, err
			}
			c2, err = occMatcher.CountOccurrences(ctx, newBytes, c1+1)
			if err != nil {
				return false, err
			}
		}
		return c1 != c2, nil
	}

	if lineMatcher != nil {
		// -G (PickaxeChangedLines): skip pair if either present side without enabled
		// textconv is classified as binary unless ForceText is set.
		var oldBytes []byte
		if d.Old.Present {
			var isBin bool
			var err error
			oldBytes, isBin, err = loadPickaxeSide(ctx, false, d.Old, oldProf, false, opts)
			if err != nil {
				return false, err
			}
			if isBin {
				return false, nil
			}
		}
		var newBytes []byte
		if d.New.Present {
			var isBin bool
			var err error
			newBytes, isBin, err = loadPickaxeSide(ctx, true, d.New, newProf, false, opts)
			if err != nil {
				return false, err
			}
			if isBin {
				return false, nil
			}
		}

		// Compute line diff with comparison's context, inter-hunk context, and zero
		// whitespace/indent flags.
		lineOpts := lines.Options{
			Algorithm:             lines.Myers(),
			Whitespace:            lines.WhitespaceNone,
			IndentHeuristic:       false,
			ContextLines:          opts.Content.Lines.ContextLines,
			InterHunkContextLines: opts.Content.Lines.InterHunkContextLines,
			Funcname:              nil,
			MaxComparisonSize:     opts.Content.Lines.MaxComparisonSize,
		}
		res, err := lines.CompareBytes(ctx, oldBytes, newBytes, lineOpts)
		if err != nil {
			return false, err
		}
		for _, hunk := range res.Hunks {
			for _, hl := range hunk.Lines {
				if hl.Kind != lines.HunkLineRemoved && hl.Kind != lines.HunkLineAdded {
					continue
				}
				lineStr := hl.Line.Raw
				if fromGPattern && !strings.HasSuffix(lineStr, "\n") {
					lineStr += "\n"
				}
				hit, err := lineMatcher.MatchLine(ctx, lineStr)
				if err != nil {
					return false, err
				}
				if hit {
					return true, nil
				}
			}
		}
		return false, nil
	}

	return false, nil
}

func isUnmodifiedPair(d diff.TreeDifference) bool {
	if d.Status == diff.StatusUnmerged {
		return false
	}
	if !d.Old.Present || !d.New.Present {
		return false
	}
	if d.Old.Mode != d.New.Mode || d.Old.Path != d.New.Path {
		return false
	}
	if d.Old.ID.IsSet() && !d.Old.ID.IsNull() && d.New.ID.IsSet() && !d.New.ID.IsNull() {
		return d.Old.ID == d.New.ID
	}
	return false
}

func loadPickaxeSide(
	ctx context.Context,
	isNew bool,
	side diff.Side,
	profile PathProfile,
	forceReadBinary bool,
	opts ContentSearchOptions,
) ([]byte, bool, error) {
	if !side.Present {
		return nil, false, nil
	}
	hasActiveTC := opts.Content.AllowTextconv && side.Mode != object.ModeSymlink && profile.Textconv != nil
	forcedText := opts.Content.ForceText || profile.Binary == diff.BinaryText
	if !forceReadBinary && !hasActiveTC && !forcedText && profile.Binary == diff.BinaryBinary {
		return nil, true, nil
	}

	worktreeSide := opts.WorktreeOldSide
	if isNew {
		worktreeSide = opts.WorktreeNewSide
	}

	loaded, err := LoadSideContent(ctx, isNew, side, profile, SideLoadOptions{
		Source:           opts.Source,
		Content:          opts.Content,
		InboundConverter: opts.InboundConverter,
		WorktreeSide:     worktreeSide,
		ForceReadBinary:  forceReadBinary,
	})
	if err != nil {
		return nil, false, err
	}
	if !forceReadBinary && loaded.IsBinary {
		return nil, true, nil
	}
	if loaded.TextConverted {
		return loaded.TextBytes, false, nil
	}
	return loaded.RawBytes, false, nil
}
