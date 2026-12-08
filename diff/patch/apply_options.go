package patch

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
)

// WhitespaceMatch selects how hunk context and removed lines match target
// lines.
type WhitespaceMatch uint8

const (
	// WhitespaceMatchExact (the zero value) requires exact byte-for-byte line
	// matching (unless WhitespaceFix repairs preimage whitespace errors).
	WhitespaceMatchExact WhitespaceMatch = 0
	// WhitespaceMatchSpaceChange (`--ignore-space-change`) treats runs of one or
	// more ASCII whitespace characters as equivalent and ignores line-ending
	// differences (`\r`/`\n`) while retaining target context spelling.
	WhitespaceMatchSpaceChange WhitespaceMatch = 1
	// WhitespaceMatchAll (`--ignore-whitespace`) ignores whitespace changes when
	// matching context lines while retaining target context spelling.
	WhitespaceMatchAll WhitespaceMatch = 2
)

// Valid reports whether m is a defined WhitespaceMatch.
func (m WhitespaceMatch) Valid() bool {
	switch m {
	case WhitespaceMatchExact, WhitespaceMatchSpaceChange, WhitespaceMatchAll:
		return true
	default:
		return false
	}
}

// String returns the canonical name of m.
func (m WhitespaceMatch) String() string {
	switch m {
	case WhitespaceMatchExact:
		return "exact"
	case WhitespaceMatchSpaceChange:
		return "space-change"
	case WhitespaceMatchAll:
		return "all"
	default:
		return fmt.Sprintf("WhitespaceMatch(%d)", uint8(m))
	}
}

// WhitespaceAction selects how newly added lines with whitespace violations are
// handled.
type WhitespaceAction uint8

const (
	// WhitespaceNowarn (the zero value) performs no whitespace error action.
	WhitespaceNowarn WhitespaceAction = 0
	// WhitespaceWarn records structured whitespace findings without refusing or
	// rewriting added bytes (the default set by DefaultApplyOptions).
	WhitespaceWarn WhitespaceAction = 1
	// WhitespaceFix records structured whitespace findings and rewrites added
	// lines (and repairs preimage/context whitespace mismatches when needed).
	WhitespaceFix WhitespaceAction = 2
	// WhitespaceError records all structured whitespace findings and refuses
	// application with ErrPatchNotApplicable when any violation is found.
	WhitespaceError WhitespaceAction = 3
	// WhitespaceErrorAll records all structured whitespace findings without
	// squelching and refuses application with ErrPatchNotApplicable when any
	// violation is found.
	WhitespaceErrorAll WhitespaceAction = 4
)

// Valid reports whether a is a defined WhitespaceAction.
func (a WhitespaceAction) Valid() bool {
	switch a {
	case WhitespaceNowarn, WhitespaceWarn, WhitespaceFix, WhitespaceError, WhitespaceErrorAll:
		return true
	default:
		return false
	}
}

// String returns the canonical name of a.
func (a WhitespaceAction) String() string {
	switch a {
	case WhitespaceNowarn:
		return "nowarn"
	case WhitespaceWarn:
		return "warn"
	case WhitespaceFix:
		return "fix"
	case WhitespaceError:
		return "error"
	case WhitespaceErrorAll:
		return "error-all"
	default:
		return fmt.Sprintf("WhitespaceAction(%d)", uint8(a))
	}
}

// WhitespaceRuleResolver resolves the effective [whitespace.Rule] for path by
// overlaying path-scoped rules (such as `.gitattributes` `whitespace` settings)
// onto baseRule ([ApplyOptions.WhitespaceRule]).
type WhitespaceRuleResolver interface {
	ResolveWhitespaceRule(ctx context.Context, path string, baseRule whitespace.Rule) (whitespace.Rule, error)
}

// WhitespaceRuleResolverFunc adapts an ordinary function to [WhitespaceRuleResolver].
type WhitespaceRuleResolverFunc func(ctx context.Context, path string, baseRule whitespace.Rule) (whitespace.Rule, error)

// ResolveWhitespaceRule invokes f(ctx, path, baseRule), or fails with
// [ErrInvalidApplyOptions] when f is nil.
func (f WhitespaceRuleResolverFunc) ResolveWhitespaceRule(ctx context.Context, path string, baseRule whitespace.Rule) (whitespace.Rule, error) {
	if ctx == nil {
		panic("patch: nil context.Context in WhitespaceRuleResolverFunc.ResolveWhitespaceRule is misuse")
	}
	if f == nil {
		return whitespace.Rule{}, &InvalidApplyOptionsError{
			Path:   path,
			Option: "WhitespaceResolver",
			Reason: "nil WhitespaceRuleResolverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return whitespace.Rule{}, err
	}
	return f(ctx, path, baseRule)
}

type staticWhitespaceResolver struct {
	rule whitespace.Rule
}

func (s staticWhitespaceResolver) ResolveWhitespaceRule(ctx context.Context, _ string, _ whitespace.Rule) (whitespace.Rule, error) {
	if ctx == nil {
		panic("patch: nil context.Context in StaticWhitespaceRule.ResolveWhitespaceRule is misuse")
	}
	if err := ctx.Err(); err != nil {
		return whitespace.Rule{}, err
	}
	return s.rule, nil
}

// StaticWhitespaceRule wraps a constant [whitespace.Rule] as a
// [WhitespaceRuleResolver].
func StaticWhitespaceRule(rule whitespace.Rule) WhitespaceRuleResolver {
	return staticWhitespaceResolver{rule: rule}
}

// PathSafetyPolicy validates whether a path and mode are admitted beyond
// structural confinement (for example, `.git`/HFS+/NTFS and symlinked
// `.gitmodules`/`.gitattributes`/`.gitignore` checks in `policy/objpolicy`).
type PathSafetyPolicy interface {
	CheckApplyPath(path string, mode object.Mode) error
}

// PathSafetyPolicyFunc adapts an ordinary function to [PathSafetyPolicy].
type PathSafetyPolicyFunc func(path string, mode object.Mode) error

// CheckApplyPath invokes f(path, mode), or fails with [ErrInvalidApplyOptions]
// when f is nil.
func (f PathSafetyPolicyFunc) CheckApplyPath(path string, mode object.Mode) error {
	if f == nil {
		return &InvalidApplyOptionsError{
			Path:   path,
			Option: "PathSafety",
			Reason: "nil PathSafetyPolicyFunc",
		}
	}
	return f(path, mode)
}

// PathSelectRule represents one ordered `--include` or `--exclude` pattern rule
// evaluated with case-sensitive non-pathname wildmatch (`*` may match `/`).
type PathSelectRule struct {
	Pattern string
	Exclude bool
}

// IncludePath constructs an `--include=<pattern>` selection rule.
func IncludePath(pattern string) PathSelectRule {
	return PathSelectRule{Pattern: pattern, Exclude: false}
}

// ExcludePath constructs an `--exclude=<pattern>` selection rule.
func ExcludePath(pattern string) PathSelectRule {
	return PathSelectRule{Pattern: pattern, Exclude: true}
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[\\")
}

type compiledSelectRule struct {
	pattern string
	exclude bool
	matcher pattern.Matcher
}

type compiledPathSelection struct {
	prefix     string
	hasInclude bool
	rules      []compiledSelectRule
}

func compilePathSelection(pathPrefix string, rules []PathSelectRule, compiler pattern.GlobCompiler, errOption string) (compiledPathSelection, error) {
	if fn, ok := compiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		compiler = nil
	}
	var pfx string
	if pathPrefix != "" {
		pfx = strings.TrimRight(pathPrefix, "/") + "/"
	}
	out := compiledPathSelection{
		prefix: pfx,
		rules:  make([]compiledSelectRule, len(rules)),
	}
	globOpts := pattern.GlobOptions{Pathname: false, CaseFold: false}
	for i, r := range rules {
		if !r.Exclude {
			out.hasInclude = true
		}
		cr := compiledSelectRule{
			pattern: r.Pattern,
			exclude: r.Exclude,
		}
		if hasGlobMeta(r.Pattern) {
			if compiler == nil {
				return compiledPathSelection{}, &InvalidApplyOptionsError{
					Option: "GlobCompiler",
					Value:  r.Pattern,
					Reason: "selection rule contains glob metacharacters; provide a pattern.GlobCompiler",
				}
			}
			m, err := compiler.CompileGlob(r.Pattern, globOpts)
			if err != nil {
				return compiledPathSelection{}, &InvalidApplyOptionsError{
					Option: errOption,
					Value:  r.Pattern,
					Reason: fmt.Sprintf("invalid selection glob %q: %v", r.Pattern, err),
					Cause:  err,
				}
			}
			if m == nil {
				return compiledPathSelection{}, &InvalidApplyOptionsError{
					Option: errOption,
					Value:  r.Pattern,
					Reason: fmt.Sprintf("glob compiler returned nil matcher for %q", r.Pattern),
				}
			}
			cr.matcher = m
		}
		out.rules[i] = cr
	}
	return out, nil
}

func (s compiledPathSelection) match(path string) bool {
	if s.prefix != "" {
		rest, ok := strings.CutPrefix(path, s.prefix)
		if !ok || rest == "" {
			return false
		}
	}
	for _, r := range s.rules {
		matched := false
		if r.matcher != nil {
			matched = r.matcher.Match(path)
		} else {
			matched = r.pattern == path
		}
		if matched {
			return !r.exclude
		}
	}
	return !s.hasInclude
}

// MatchSelectedPath reports whether path is selected under pathPrefix and
// ordered `--include`/`--exclude` rules using compiler for glob rules
// (`Pathname: false, CaseFold: false`) and exact comparison for literal rules,
// returning [*InvalidApplyOptionsError] if compiler rejects a glob pattern or
// returns a nil matcher.
func MatchSelectedPath(path, pathPrefix string, rules []PathSelectRule, compiler pattern.GlobCompiler) (bool, error) {
	if pathPrefix != "" {
		pfx := strings.TrimRight(pathPrefix, "/") + "/"
		rest, ok := strings.CutPrefix(path, pfx)
		if !ok || rest == "" {
			return false, nil
		}
	}
	sel, err := compilePathSelection("", rules, compiler, "Selection")
	if err != nil {
		return false, err
	}
	return sel.match(path), nil
}

// HunkSelectionRequest carries a selected path's decoded [FilePatch] and its
// 1-based ordinal in the patchset to a [HunkSelector].
type HunkSelectionRequest struct {
	PatchOrdinal int
	File         FilePatch
}

// HunkSelection describes the caller's chosen subset or edited replacement for
// one [FilePatch] returned by a [HunkSelector].
type HunkSelection struct {
	// Selected reports whether any change for this path is selected. When false,
	// the path is left completely unchanged with zero header or content effects.
	Selected bool
	// Replacement supplies the filtered/split/edited FilePatch when ReplacementWire
	// is empty.
	Replacement FilePatch
	// ReplacementWire optionally supplies raw patch wire bytes to parse and
	// validate under the strict patch grammar instead of Replacement.
	ReplacementWire []byte
	// OriginalHunkOrdinals optionally maps each hunk in Replacement (0-based)
	// back to its 1-based original hunk ordinal for provenance reporting.
	OriginalHunkOrdinals []int
}

// HunkSelector filters, splits, or edits a selected path's patch before
// applicability checks.
type HunkSelector interface {
	SelectPatchHunks(ctx context.Context, req HunkSelectionRequest) (HunkSelection, error)
}

// HunkSelectorFunc adapts an ordinary function to [HunkSelector].
type HunkSelectorFunc func(ctx context.Context, req HunkSelectionRequest) (HunkSelection, error)

// SelectPatchHunks invokes f(ctx, req), or fails with [ErrInvalidApplyOptions]
// when f is nil.
func (f HunkSelectorFunc) SelectPatchHunks(ctx context.Context, req HunkSelectionRequest) (HunkSelection, error) {
	if ctx == nil {
		panic("patch: nil context.Context in HunkSelectorFunc.SelectPatchHunks is misuse")
	}
	if f == nil {
		return HunkSelection{}, &InvalidApplyOptionsError{
			Option: "HunkSelector",
			Reason: "nil HunkSelectorFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return HunkSelection{}, err
	}
	return f(ctx, req)
}

// ApplyOptions configures destination-free patch application with plain scalar
// fields whose zero values mean literal off/`false`/`0` (`StripComponents == 0`
// means `-p0`, `WhitespaceAction == WhitespaceNowarn` means `nowarn`,
// `WhitespaceRule == whitespace.Rule{}` enables zero whitespace checks,
// `ReduceContext == false` retains all context); use [DefaultApplyOptions] for
// standard Git defaults.
type ApplyOptions struct {
	Format             object.Format
	TargetProfile      TargetProfile
	Reverse            bool
	StripComponents    int
	Directory          string
	PathPrefix         string
	Selection          []PathSelectRule
	GlobCompiler       pattern.GlobCompiler
	ReduceContext      bool
	MinContext         int
	AllowZeroContext   bool
	AllowOverlap       bool
	NoAdd              bool
	WhitespaceMatch    WhitespaceMatch
	WhitespaceAction   WhitespaceAction
	WhitespaceRule     whitespace.Rule
	WhitespaceResolver WhitespaceRuleResolver
	InaccurateEOF      bool
	Recount            bool
	Reject             bool
	AllowEmpty         bool
	CheckOnly          bool
	IntentToAdd        bool
	TrustExecutableBit bool
	ExpectedPostimages map[string][]byte
	InboundConverter   diff.InboundConverter
	PathSafety         PathSafetyPolicy
	HunkSelector       HunkSelector
	ThreeWay           ThreeWayOptions
}

// DefaultApplyOptions returns Git's standard patch application options:
// `StripComponents: 1` (`-p1`), `WhitespaceAction: WhitespaceWarn`,
// `WhitespaceRule: whitespace.DefaultRule`, and `TrustExecutableBit: true`.
func DefaultApplyOptions() ApplyOptions {
	return ApplyOptions{
		StripComponents:    DefaultStripComponents,
		WhitespaceAction:   WhitespaceWarn,
		WhitespaceRule:     whitespace.DefaultRule(),
		TrustExecutableBit: true,
	}
}

func normalizeWhitespaceRule(rule whitespace.Rule) whitespace.Rule {
	if rule.TabWidth == 0 {
		rule.TabWidth = whitespace.DefaultTabWidth
	}
	return rule
}

// ValidateApplyOptions validates opts for structural domain consistency ahead
// of context cancellation or content reads.
func ValidateApplyOptions(opts ApplyOptions) error {
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return &InvalidApplyOptionsError{
			Option: "Format",
			Value:  fmt.Sprintf("%d", opts.Format),
			Reason: "unknown object hash format",
		}
	}
	if !opts.TargetProfile.Valid() {
		return &InvalidApplyOptionsError{
			Option: "TargetProfile",
			Value:  opts.TargetProfile.String(),
			Reason: "unknown target profile",
		}
	}
	if opts.StripComponents < 0 {
		return &InvalidApplyOptionsError{
			Option: "StripComponents",
			Value:  strconv.Itoa(opts.StripComponents),
			Reason: "strip component count (-p) must be non-negative",
		}
	}
	if opts.MinContext < 0 {
		return &InvalidApplyOptionsError{
			Option: "MinContext",
			Value:  strconv.Itoa(opts.MinContext),
			Reason: "minimum context line count (-C) must be non-negative",
		}
	}
	if !opts.WhitespaceMatch.Valid() {
		return &InvalidApplyOptionsError{
			Option: "WhitespaceMatch",
			Value:  opts.WhitespaceMatch.String(),
			Reason: "unknown whitespace matching mode",
		}
	}
	if !opts.WhitespaceAction.Valid() {
		return &InvalidApplyOptionsError{
			Option: "WhitespaceAction",
			Value:  opts.WhitespaceAction.String(),
			Reason: "unknown whitespace action mode",
		}
	}
	if err := whitespace.ValidateRule(normalizeWhitespaceRule(opts.WhitespaceRule)); err != nil {
		return &InvalidApplyOptionsError{
			Option: "WhitespaceRule",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	if opts.Directory != "" {
		if _, err := normalizeApplyDirectory(opts.Directory); err != nil {
			return err
		}
	}
	if opts.PathPrefix != "" {
		if _, err := normalizeApplyDirectory(opts.PathPrefix); err != nil {
			return &InvalidApplyOptionsError{
				Option: "PathPrefix",
				Value:  opts.PathPrefix,
				Reason: "path prefix escapes root or contains invalid components",
			}
		}
	}
	if fn, ok := opts.GlobCompiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return &InvalidApplyOptionsError{
			Option: "GlobCompiler",
			Reason: "nil pattern.GlobCompilerFunc",
		}
	}
	if _, err := compilePathSelection("", opts.Selection, opts.GlobCompiler, "GlobCompiler"); err != nil {
		return err
	}
	if !opts.ThreeWay.Policy.Valid() {
		return &InvalidApplyOptionsError{
			Option: "ThreeWay.Policy",
			Value:  opts.ThreeWay.Policy.String(),
			Reason: "unknown three-way policy",
		}
	}
	if !opts.ThreeWay.Favor.Valid() {
		return &InvalidApplyOptionsError{
			Option: "ThreeWay.Favor",
			Value:  opts.ThreeWay.Favor.String(),
			Reason: "unknown three-way favor",
		}
	}
	if opts.ThreeWay.Favor != ThreeWayFavorNone && opts.ThreeWay.Union {
		return &InvalidApplyOptionsError{
			Option: "ThreeWay.Union",
			Reason: "cannot combine explicit favor (ours/theirs) with union merge",
		}
	}
	if (opts.ThreeWay.Favor != ThreeWayFavorNone || opts.ThreeWay.Union) && opts.ThreeWay.Policy == ThreeWayNone {
		return &InvalidApplyOptionsError{
			Option: "ThreeWay",
			Reason: "favor or union requires an active three-way policy",
		}
	}
	if opts.Reject && opts.ThreeWay.Policy != ThreeWayNone {
		return &InvalidApplyOptionsError{
			Option: "Reject",
			Reason: "reject mode and three-way merge cannot be used together",
		}
	}
	if fn, ok := opts.WhitespaceResolver.(WhitespaceRuleResolverFunc); ok && fn == nil {
		return &InvalidApplyOptionsError{
			Option: "WhitespaceResolver",
			Reason: "nil WhitespaceRuleResolverFunc",
		}
	}
	if fn, ok := opts.InboundConverter.(diff.InboundConverterFunc); ok && fn == nil {
		return &InvalidApplyOptionsError{
			Option: "InboundConverter",
			Reason: "nil InboundConverterFunc",
		}
	}
	if fn, ok := opts.PathSafety.(PathSafetyPolicyFunc); ok && fn == nil {
		return &InvalidApplyOptionsError{
			Option: "PathSafety",
			Reason: "nil PathSafetyPolicyFunc",
		}
	}
	if fn, ok := opts.HunkSelector.(HunkSelectorFunc); ok && fn == nil {
		return &InvalidApplyOptionsError{
			Option: "HunkSelector",
			Reason: "nil HunkSelectorFunc",
		}
	}
	if fn, ok := opts.ThreeWay.Merger.(ThreeWayMergerFunc); ok && fn == nil {
		return &InvalidApplyOptionsError{
			Option: "ThreeWay.Merger",
			Reason: "nil ThreeWayMergerFunc",
		}
	}
	if opts.ThreeWay.Policy != ThreeWayNone && opts.ThreeWay.Merger == nil {
		return &InvalidApplyOptionsError{
			Option: "ThreeWay.Merger",
			Reason: "active three-way policy requires a non-nil ThreeWayMerger",
		}
	}
	if fn, ok := opts.ThreeWay.Presenter.(ThreeWayPresenterFunc); ok && fn == nil {
		return &InvalidApplyOptionsError{
			Option: "ThreeWay.Presenter",
			Reason: "nil ThreeWayPresenterFunc",
		}
	}
	return nil
}

func normalizeApplyDirectory(dir string) (string, error) {
	if strings.ContainsRune(dir, '\x00') || strings.HasPrefix(dir, "/") {
		return "", &InvalidApplyOptionsError{
			Option: "Directory",
			Value:  dir,
			Reason: "directory must be a relative path without NUL bytes",
		}
	}
	parts := strings.Split(dir, "/")
	var stack []string
	for _, p := range parts {
		switch p {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return "", &InvalidApplyOptionsError{
					Option: "Directory",
					Value:  dir,
					Reason: "directory escapes root",
				}
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, p)
		}
	}
	if len(stack) == 0 {
		return "", nil
	}
	return strings.Join(stack, "/"), nil
}
