package wildmatch

import (
	"bytes"
	"strings"

	"github.com/greatliontech/git-go/pattern"
)

// MaxPatternFileSize is the 100 MiB upper bound on exclude and sparse-checkout
// pattern files and blobs.
const MaxPatternFileSize = pattern.MaxPatternFileSize

type pathPatternParser struct {
	opts PathPatternOptions
}

func (p pathPatternParser) ParsePathPatterns(data []byte) (pattern.PathPatternMatcher, error) {
	return ParsePathPatterns(data, p.opts), nil
}

// PathPatternParser returns a stateless [pattern.PathPatternParser] backed by
// [ParsePathPatterns] using opts.
func PathPatternParser(opts PathPatternOptions) pattern.PathPatternParser {
	return pathPatternParser{opts: opts}
}

// PathRuleMatch reports the outcome of matching a path against a
// [PathPatternList], carrying the one-based physical line (or one-based inline
// entry position) and trimmed pattern text of the deciding rule when matched.
type PathRuleMatch struct {
	Decision pattern.PatternDecision
	Line     int
	Pattern  string
}

// PathPatternOptions configures [ParsePathPatterns] and [ParseInlinePatterns].
type PathPatternOptions struct {
	// BasePrefix scopes all patterns in the list to paths strictly beneath the
	// given root-relative directory (for example, "a/b" or "a/b/" for an
	// "a/b/.gitignore" file). An empty BasePrefix applies patterns from the
	// repository root.
	BasePrefix string

	// CaseFold folds ASCII uppercase bytes ('A'..'Z') to lowercase ('a'..'z')
	// when matching base prefixes, basenames, and pathnames.
	CaseFold bool
}

// DefaultPathPatternOptions returns baseline [PathPatternOptions] rooted at ""
// with case-sensitive matching.
func DefaultPathPatternOptions() PathPatternOptions {
	return PathPatternOptions{}
}

type ruleMatchKind uint8

const (
	ruleNeverMatch ruleMatchKind = iota
	ruleBasenameLiteral
	ruleBasenameSuffix
	ruleBasenameGlob
	rulePathnameLiteral
	rulePathnamePrefixGlob
	rulePathnameGlob
)

type compiledPathRule struct {
	raw      string
	line     int
	kind     ruleMatchKind
	lit      string
	compiled *Pattern
	negative bool
	dirOnly  bool
	caseFold bool
}

// PathPatternList is an immutable compiled list of ignore and non-cone
// sparse-checkout path patterns, safe for concurrent use.
type PathPatternList struct {
	baseNoSlash string
	caseFold    bool
	rules       []compiledPathRule
}

// AttributePattern is an immutable compiled .gitattributes path pattern scoped
// to a directory base prefix.
type AttributePattern struct {
	baseNoSlash string
	caseFold    bool
	rule        compiledPathRule
	valid       bool
}

const utf8BOM = "\xef\xbb\xbf"

// ExceedsMaxPatternSize reports whether raw pattern source data exceeds the
// 100 MiB pattern size limit ([MaxPatternFileSize]).
func ExceedsMaxPatternSize(data []byte) bool {
	return len(data) > MaxPatternFileSize
}

// ParsePathPatterns parses raw newline-separated pattern bytes into an
// immutable [*PathPatternList], honoring UTF-8 BOM skipping, '#'-comment
// lines, trailing-CR stripping, NUL-byte line truncation, unescaped
// trailing-space trimming, '!'-negation, trailing-'/' directory-only matching,
// and basename-vs-anchored prefix and slash rules.
func ParsePathPatterns(data []byte, opts PathPatternOptions) *PathPatternList {
	base := strings.Trim(opts.BasePrefix, "/")
	pl := &PathPatternList{
		baseNoSlash: base,
		caseFold:    opts.CaseFold,
	}
	if len(data) >= len(utf8BOM) && string(data[:len(utf8BOM)]) == utf8BOM {
		data = data[len(utf8BOM):]
	}
	if len(data) == 0 {
		return pl
	}

	// Non-empty pattern buffers treat a missing final '\n' as an implicit line
	// terminator before scanning '\n'-delimited physical lines.
	rem := data
	lineno := 0
	for len(rem) > 0 {
		lineno++
		nlIdx := bytes.IndexByte(rem, '\n')
		var rawLine []byte
		if nlIdx >= 0 {
			rawLine = rem[:nlIdx]
			rem = rem[nlIdx+1:]
		} else {
			rawLine = rem
			rem = nil
		}

		// Empty '\n' lines and lines starting with '#' (before '\r' stripping)
		// are ignored while advancing physical line numbers.
		if len(rawLine) == 0 || rawLine[0] == '#' {
			continue
		}
		if len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\r' {
			rawLine = rawLine[:len(rawLine)-1]
		}
		if nulIdx := bytes.IndexByte(rawLine, 0); nulIdx >= 0 {
			rawLine = rawLine[:nulIdx]
		}

		trimmed := trimTrailingSpaces(string(rawLine))
		if trimmed == "" {
			continue
		}
		pl.rules = append(pl.rules, compileSinglePathRule(trimmed, lineno, opts.CaseFold))
	}
	return pl
}

// ParseInlinePatterns compiles caller-supplied inline pattern strings into an
// immutable [*PathPatternList], recording each entry's one-based slice position
// as [PathRuleMatch.Line]. Unlike file parsing, inline patterns do not strip
// leading '#' bytes, UTF-8 BOMs, or trailing spaces; NUL bytes truncate an
// entry and empty entries contribute no rule.
func ParseInlinePatterns(patterns []string, opts PathPatternOptions) *PathPatternList {
	base := strings.Trim(opts.BasePrefix, "/")
	pl := &PathPatternList{
		baseNoSlash: base,
		caseFold:    opts.CaseFold,
	}
	for i, raw := range patterns {
		if nulIdx := strings.IndexByte(raw, 0); nulIdx >= 0 {
			raw = raw[:nulIdx]
		}
		if raw == "" {
			continue
		}
		pl.rules = append(pl.rules, compileSinglePathRule(raw, i+1, opts.CaseFold))
	}
	return pl
}

// CompileAttributePattern compiles a non-macro .gitattributes pattern scoped to
// basePrefix. It returns false when pattern is empty or begins with '!'
// (negative patterns are rejected in attribute files; '\!' escapes a literal
// leading exclamation mark).
func CompileAttributePattern(pattern, basePrefix string, caseFold bool) (AttributePattern, bool) {
	if pattern == "" || pattern[0] == '!' {
		return AttributePattern{}, false
	}
	return AttributePattern{
		baseNoSlash: strings.Trim(basePrefix, "/"),
		caseFold:    caseFold,
		rule:        compileSinglePathRule(pattern, 0, caseFold),
		valid:       true,
	}, true
}

// Match reports whether ap matches the root-relative path with directory kind
// isDir.
func (ap AttributePattern) Match(path string, isDir bool) bool {
	if !ap.valid {
		return false
	}
	rel, base, ok := resolveRelativeSubject(path, ap.baseNoSlash, ap.caseFold)
	if !ok {
		return false
	}
	return ap.rule.matches(rel, base, isDir)
}

// trimTrailingSpaces removes unescaped trailing ASCII spaces (' ') from s.
// A trailing backslash with no following byte terminates trimming cleanly
// without stripping spaces.
func trimTrailingSpaces(s string) string {
	end := len(s)
	trailingRunStart := -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ':
			if trailingRunStart < 0 {
				trailingRunStart = i
			}
		case '\\':
			if i+1 >= len(s) {
				return s
			}
			i++
			trailingRunStart = -1
		default:
			trailingRunStart = -1
		}
	}
	if trailingRunStart >= 0 {
		end = trailingRunStart
	}
	return s[:end]
}

func isGlobSpecialByte(c byte) bool {
	return c == '*' || c == '?' || c == '[' || c == '\\'
}

func simplePrefixLength(s string) int {
	for i := range len(s) {
		if isGlobSpecialByte(s[i]) {
			return i
		}
	}
	return len(s)
}

func compileSinglePathRule(raw string, line int, caseFold bool) compiledPathRule {
	p := raw
	var negative, dirOnly bool
	if strings.HasPrefix(p, "!") {
		negative = true
		p = p[1:]
	}
	if strings.HasSuffix(p, "/") {
		dirOnly = true
		p = p[:len(p)-1]
	}
	noDir := strings.IndexByte(p, '/') < 0
	prefixLen := simplePrefixLength(p)

	r := compiledPathRule{
		raw:      raw,
		line:     line,
		negative: negative,
		dirOnly:  dirOnly,
		caseFold: caseFold,
	}

	if noDir {
		if p == "" {
			r.kind = ruleNeverMatch
			return r
		}
		if prefixLen == len(p) {
			r.kind = ruleBasenameLiteral
			r.lit = p
			return r
		}
		if p[0] == '*' && simplePrefixLength(p[1:]) == len(p)-1 {
			r.kind = ruleBasenameSuffix
			r.lit = p[1:]
			return r
		}
		r.kind = ruleBasenameGlob
		r.compiled = Compile(p, Options{
			Pathname: false,
			CaseFold: caseFold,
		})
		return r
	}

	if strings.HasPrefix(p, "/") {
		p = p[1:]
		if prefixLen > 0 {
			prefixLen--
		}
	}
	if p == "" {
		r.kind = ruleNeverMatch
		return r
	}
	if prefixLen == len(p) {
		r.kind = rulePathnameLiteral
		r.lit = p
		return r
	}
	if prefixLen > 0 {
		r.kind = rulePathnamePrefixGlob
		r.lit = p[:prefixLen]
		r.compiled = Compile(p, Options{
			Pathname: true,
			CaseFold: caseFold,
		})
		return r
	}
	r.kind = rulePathnameGlob
	r.compiled = Compile(p, Options{
		Pathname: true,
		CaseFold: caseFold,
	})
	return r
}

func (r *compiledPathRule) matches(rel, base string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	switch r.kind {
	case ruleNeverMatch:
		return false
	case ruleBasenameLiteral:
		return len(base) == len(r.lit) && equalASCIIPath(r.lit, base, r.caseFold)
	case ruleBasenameSuffix:
		return len(base) >= len(r.lit) && equalASCIIPath(r.lit, base[len(base)-len(r.lit):], r.caseFold)
	case ruleBasenameGlob:
		return r.compiled.Match(base)
	case rulePathnameLiteral:
		return len(rel) == len(r.lit) && equalASCIIPath(r.lit, rel, r.caseFold)
	case rulePathnamePrefixGlob:
		if len(rel) < len(r.lit) || !equalASCIIPath(r.lit, rel[:len(r.lit)], r.caseFold) {
			return false
		}
		return r.compiled.Match(rel)
	case rulePathnameGlob:
		if len(rel) == 0 {
			return false
		}
		return r.compiled.Match(rel)
	default:
		return false
	}
}

func resolveRelativeSubject(path, baseNoSlash string, caseFold bool) (rel, base string, ok bool) {
	rel = path
	if baseNoSlash != "" {
		bLen := len(baseNoSlash)
		if len(path) <= bLen || path[bLen] != '/' || !equalASCIIPath(path[:bLen], baseNoSlash, caseFold) {
			return "", "", false
		}
		rel = path[bLen+1:]
	}
	base = rel
	if slashIdx := strings.LastIndexByte(rel, '/'); slashIdx >= 0 {
		base = rel[slashIdx+1:]
	}
	return rel, base, true
}

// Len returns the number of compiled rules in pl.
func (pl *PathPatternList) Len() int {
	if pl == nil {
		return 0
	}
	return len(pl.rules)
}

// MatchDetail evaluates path (a root-relative path without leading or trailing
// '/', or "" for the root tree itself) against pl in last-matching-rule-wins
// order, returning the [pattern.PatternDecision] alongside the one-based line
// and trimmed pattern text of the deciding rule.
func (pl *PathPatternList) MatchDetail(path string, isDir bool) PathRuleMatch {
	if pl == nil || len(pl.rules) == 0 {
		return PathRuleMatch{Decision: pattern.DecisionUndecided}
	}
	rel, base, ok := resolveRelativeSubject(path, pl.baseNoSlash, pl.caseFold)
	if !ok {
		return PathRuleMatch{Decision: pattern.DecisionUndecided}
	}
	for i := len(pl.rules) - 1; i >= 0; i-- {
		r := &pl.rules[i]
		if r.matches(rel, base, isDir) {
			dec := pattern.DecisionInclude
			if r.negative {
				dec = pattern.DecisionExclude
			}
			return PathRuleMatch{
				Decision: dec,
				Line:     r.line,
				Pattern:  r.raw,
			}
		}
	}
	return PathRuleMatch{Decision: pattern.DecisionUndecided}
}

// Match evaluates path (a root-relative path without leading or trailing '/',
// or "" for the root tree itself) against pl in last-matching-rule-wins order.
func (pl *PathPatternList) Match(path string, isDir bool) pattern.PatternDecision {
	return pl.MatchDetail(path, isDir).Decision
}

// StepDir computes the inherited sparse-checkout inclusion state for directory
// dirPath given parentIncluded (which starts as false above the root tree "").
func (pl *PathPatternList) StepDir(dirPath string, parentIncluded bool) bool {
	switch pl.Match(dirPath, true) {
	case pattern.DecisionInclude:
		return true
	case pattern.DecisionExclude:
		return false
	default:
		return parentIncluded
	}
}

// MatchSparsePath evaluates non-cone sparse-checkout inclusion for a standalone
// root-relative path by stepping from the root tree ("") down through every
// parent directory component and then evaluating path itself.
func (pl *PathPatternList) MatchSparsePath(path string, isDir bool) bool {
	included := pl.StepDir("", false)
	if path == "" {
		return included
	}
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			included = pl.StepDir(path[:i], included)
		}
	}
	switch pl.Match(path, isDir) {
	case pattern.DecisionInclude:
		return true
	case pattern.DecisionExclude:
		return false
	default:
		return included
	}
}

func equalASCIIPath(a, b string, caseFold bool) bool {
	if len(a) != len(b) {
		return false
	}
	if !caseFold {
		return a == b
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if isASCIIUpper(ca) {
			ca = toASCIILower(ca)
		}
		if isASCIIUpper(cb) {
			cb = toASCIILower(cb)
		}
		if ca != cb {
			return false
		}
	}
	return true
}
