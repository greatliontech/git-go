package grep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp/syntax"
	"strings"
	"unicode/utf8"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
)

// ByteRange is a zero-based half-open non-empty byte span [Start, End) within a
// matched line.
type ByteRange struct {
	Start int
	End   int
}

// Expr is a node in a typed boolean grep pattern expression tree.
type Expr interface {
	isGrepExpr()
}

// Atom matches a single line against either Pattern (compiled using Dialect, or
// [Options.Dialect] when Dialect is empty) or a precompiled [regex.Matcher].
type Atom struct {
	Pattern string
	Dialect regex.Dialect
	Origin  string
	Matcher regex.Matcher
}

func (Atom) isGrepExpr() {}

// Not negates Child for whole-line boolean admission while swapping positive
// and inverted column accumulators.
type Not struct {
	Child Expr
}

func (Not) isGrepExpr() {}

// And conjoins Left and Right on a single line.
type And struct {
	Left  Expr
	Right Expr
}

func (And) isGrepExpr() {}

// Or disjoins Left and Right on a single line.
type Or struct {
	Left  Expr
	Right Expr
}

func (Or) isGrepExpr() {}

// SplitPatternLines splits raw at LF ('\n') into a right-associated [Or] chain
// of [Atom] predicates, preserving explicit empty lines (including `""` and
// `"a\n\nb"`) as empty-string atoms that match every existing line.
func SplitPatternLines(raw string, dialect regex.Dialect, origin string) Expr {
	parts := strings.Split(raw, "\n")
	return atomsToOrExpr(parts, dialect, origin)
}

// PatternsExpr combines zero or more multi-line pattern strings into a
// disjunctive [Expr] (splitting each entry at LF), returning nil when patterns
// is empty so an empty pattern list contributes no predicate.
func PatternsExpr(patterns []string, dialect regex.Dialect, origin string) Expr {
	if len(patterns) == 0 {
		return nil
	}
	var lines []string
	for _, p := range patterns {
		lines = append(lines, strings.Split(p, "\n")...)
	}
	return atomsToOrExpr(lines, dialect, origin)
}

func atomsToOrExpr(parts []string, dialect regex.Dialect, origin string) Expr {
	if len(parts) == 0 {
		return nil
	}
	expr := Expr(Atom{
		Pattern: parts[len(parts)-1],
		Dialect: dialect,
		Origin:  origin,
	})
	for i := len(parts) - 2; i >= 0; i-- {
		expr = Or{
			Left: Atom{
				Pattern: parts[i],
				Dialect: dialect,
				Origin:  origin,
			},
			Right: expr,
		}
	}
	return expr
}

// ClauseKind classifies a token in [BuildClauseExpr].
type ClauseKind uint8

const (
	// ClauseAtom is an atom pattern or matcher clause.
	ClauseAtom ClauseKind = iota + 1
	// ClauseNot is a unary prefix NOT operator.
	ClauseNot
	// ClauseAnd is a binary AND operator.
	ClauseAnd
	// ClauseOr is an explicit binary OR operator.
	ClauseOr
	// ClauseOpenParen opens a parenthesized sub-expression.
	ClauseOpenParen
	// ClauseCloseParen closes a parenthesized sub-expression.
	ClauseCloseParen
)

// Clause represents a single typed operator, parenthesis, or atom in an
// unparenthesized/parenthesized clause sequence passed to [BuildClauseExpr].
type Clause struct {
	Kind ClauseKind
	Atom Atom
}

// BuildClauseExpr assembles clauses into a typed [Expr] applying `NOT` before
// `AND` before `OR` (with adjacent atoms/groups implicitly disjoined by `OR`),
// failing with [*InvalidPatternError] on empty groups, unmatched parentheses,
// or missing operator operands.
func BuildClauseExpr(clauses []Clause) (Expr, error) {
	if len(clauses) == 0 {
		return nil, &InvalidPatternError{Detail: "empty pattern clause list"}
	}
	idx := 0
	expr, err := parseClauseOr(clauses, &idx)
	if err != nil {
		return nil, err
	}
	if idx < len(clauses) {
		return nil, &InvalidPatternError{
			Detail: fmt.Sprintf("unexpected clause %d at index %d", clauses[idx].Kind, idx),
		}
	}
	return expr, nil
}

func parseClauseOr(clauses []Clause, idx *int) (Expr, error) {
	left, err := parseClauseAnd(clauses, idx)
	if err != nil {
		return nil, err
	}
	if *idx >= len(clauses) || clauses[*idx].Kind == ClauseCloseParen {
		return left, nil
	}
	if clauses[*idx].Kind == ClauseOr {
		*idx++
		if *idx >= len(clauses) || clauses[*idx].Kind == ClauseCloseParen {
			return nil, &InvalidPatternError{Detail: "OR operator not followed by pattern expression"}
		}
	}
	right, err := parseClauseOr(clauses, idx)
	if err != nil {
		return nil, err
	}
	return Or{Left: left, Right: right}, nil
}

func parseClauseAnd(clauses []Clause, idx *int) (Expr, error) {
	left, err := parseClauseNot(clauses, idx)
	if err != nil {
		return nil, err
	}
	if *idx < len(clauses) && clauses[*idx].Kind == ClauseAnd {
		*idx++
		if *idx >= len(clauses) {
			return nil, &InvalidPatternError{Detail: "AND operator not followed by pattern expression"}
		}
		right, err := parseClauseAnd(clauses, idx)
		if err != nil {
			return nil, err
		}
		return And{Left: left, Right: right}, nil
	}
	return left, nil
}

func parseClauseNot(clauses []Clause, idx *int) (Expr, error) {
	if *idx >= len(clauses) {
		return nil, &InvalidPatternError{Detail: "unexpected end of pattern clauses"}
	}
	if clauses[*idx].Kind == ClauseNot {
		*idx++
		if *idx >= len(clauses) {
			return nil, &InvalidPatternError{Detail: "NOT operator not followed by pattern expression"}
		}
		child, err := parseClauseNot(clauses, idx)
		if err != nil {
			return nil, err
		}
		return Not{Child: child}, nil
	}
	return parseClausePrimary(clauses, idx)
}

func parseClausePrimary(clauses []Clause, idx *int) (Expr, error) {
	if *idx >= len(clauses) {
		return nil, &InvalidPatternError{Detail: "expected pattern atom or '('"}
	}
	c := clauses[*idx]
	switch c.Kind {
	case ClauseAtom:
		*idx++
		return c.Atom, nil
	case ClauseOpenParen:
		*idx++
		if *idx < len(clauses) && clauses[*idx].Kind == ClauseCloseParen {
			return nil, &InvalidPatternError{Detail: "empty parenthesized expression group"}
		}
		inner, err := parseClauseOr(clauses, idx)
		if err != nil {
			return nil, err
		}
		if *idx >= len(clauses) || clauses[*idx].Kind != ClauseCloseParen {
			return nil, &InvalidPatternError{Detail: "unmatched '(' in pattern expression"}
		}
		*idx++
		return inner, nil
	default:
		return nil, &InvalidPatternError{
			Detail: fmt.Sprintf("expected pattern expression, got clause kind %d", c.Kind),
		}
	}
}

type compiledAtom struct {
	matcher           regex.Matcher
	caps              regex.Capabilities
	dialect           regex.Dialect
	origin            string
	pattern           string
	wordMatch         bool
	requiredLiteral   []byte
	shippedInfallible bool
}

type compiledNode interface {
	isCompiledNode()
}

type atomNode struct {
	atom *compiledAtom
}

func (*atomNode) isCompiledNode() {}

type notNode struct {
	child compiledNode
}

func (*notNode) isCompiledNode() {}

type andNode struct {
	left  compiledNode
	right compiledNode
}

func (*andNode) isCompiledNode() {}

type orNode struct {
	left  compiledNode
	right compiledNode
}

func (*orNode) isCompiledNode() {}

type compiledExpr struct {
	root                  compiledNode
	topOrOperands         []compiledNode
	atoms                 []*compiledAtom
	pureDisjunction       bool
	allHaveRanges         bool
	allHaveSubjectContext bool
	allShippedInfallible  bool
}

func compileExpression(ctx context.Context, opts Options) (*compiledExpr, error) {
	ce := &compiledExpr{
		pureDisjunction:       true,
		allHaveRanges:         true,
		allHaveSubjectContext: true,
		allShippedInfallible:  true,
	}
	// Run admission and compilation against an uncancelled background context first
	// when ctx is already cancelled so syntax/option/capability failures take
	// deterministic precedence over initial cancellation, while passing ctx if live
	// so long compilations remain cancellable.
	compileCtx := ctx
	if ctx.Err() != nil {
		compileCtx = context.Background()
	}

	root, err := ce.buildNode(compileCtx, opts.Expr, opts)
	if err != nil {
		return nil, err
	}
	ce.root = root
	ce.topOrOperands = collectTopLevelOrOperands(root)

	if opts.WordRegexp {
		if !ce.allHaveRanges {
			return nil, &regex.CapabilityUnavailableError{
				Capability: "ranges",
				Detail:     "word-boundary matching requires occurrence range capability on all matchers",
			}
		}
		if !ce.allHaveSubjectContext {
			return nil, &regex.CapabilityUnavailableError{
				Capability: "subject_context",
				Detail:     "word-boundary matching requires NotBOL subject-context capability on all matchers",
			}
		}
	}
	if opts.OnlyMatching {
		if !ce.allHaveRanges {
			return nil, &regex.CapabilityUnavailableError{
				Capability: "ranges",
				Detail:     "only-matching range extraction requires occurrence range capability on all matchers",
			}
		}
		if !ce.allHaveSubjectContext {
			return nil, &regex.CapabilityUnavailableError{
				Capability: "subject_context",
				Detail:     "only-matching suffix rematching requires NotBOL subject-context capability on all matchers",
			}
		}
	}
	if opts.WantColumn && !ce.allHaveRanges {
		return nil, &regex.CapabilityUnavailableError{
			Capability: "ranges",
			Detail:     "column computation requires occurrence range capability on all matchers",
		}
	}
	return ce, nil
}

func collectTopLevelOrOperands(n compiledNode) []compiledNode {
	if on, ok := n.(*orNode); ok {
		out := collectTopLevelOrOperands(on.left)
		return append(out, collectTopLevelOrOperands(on.right)...)
	}
	return []compiledNode{n}
}

func (ce *compiledExpr) buildNode(ctx context.Context, expr Expr, opts Options) (compiledNode, error) {
	if expr == nil {
		return nil, &InvalidPatternError{Detail: "nil expression node"}
	}
	switch v := expr.(type) {
	case Atom:
		if v.Matcher == nil && strings.IndexByte(v.Pattern, '\n') >= 0 {
			return ce.buildNode(ctx, SplitPatternLines(v.Pattern, v.Dialect, v.Origin), opts)
		}
		ca, err := compileSingleAtom(ctx, v, opts)
		if err != nil {
			return nil, err
		}
		ce.atoms = append(ce.atoms, ca)
		if !ca.caps.Ranges {
			ce.allHaveRanges = false
		}
		if !ca.caps.SubjectContext {
			ce.allHaveSubjectContext = false
		}
		if !ca.shippedInfallible {
			ce.allShippedInfallible = false
		}
		return &atomNode{atom: ca}, nil
	case *Atom:
		if v == nil {
			return nil, &InvalidPatternError{Detail: "nil *Atom node"}
		}
		return ce.buildNode(ctx, *v, opts)
	case Not:
		ce.pureDisjunction = false
		if v.Child == nil {
			return nil, &InvalidPatternError{Detail: "NOT node has nil Child"}
		}
		c, err := ce.buildNode(ctx, v.Child, opts)
		if err != nil {
			return nil, err
		}
		return &notNode{child: c}, nil
	case *Not:
		if v == nil || v.Child == nil {
			return nil, &InvalidPatternError{Detail: "NOT node has nil Child"}
		}
		return ce.buildNode(ctx, *v, opts)
	case And:
		ce.pureDisjunction = false
		if v.Left == nil || v.Right == nil {
			return nil, &InvalidPatternError{Detail: "AND node has nil operand"}
		}
		l, err := ce.buildNode(ctx, v.Left, opts)
		if err != nil {
			return nil, err
		}
		r, err := ce.buildNode(ctx, v.Right, opts)
		if err != nil {
			return nil, err
		}
		return &andNode{left: l, right: r}, nil
	case *And:
		if v == nil || v.Left == nil || v.Right == nil {
			return nil, &InvalidPatternError{Detail: "AND node has nil operand"}
		}
		return ce.buildNode(ctx, *v, opts)
	case Or:
		if v.Left == nil || v.Right == nil {
			return nil, &InvalidPatternError{Detail: "OR node has nil operand"}
		}
		l, err := ce.buildNode(ctx, v.Left, opts)
		if err != nil {
			return nil, err
		}
		r, err := ce.buildNode(ctx, v.Right, opts)
		if err != nil {
			return nil, err
		}
		return &orNode{left: l, right: r}, nil
	case *Or:
		if v == nil || v.Left == nil || v.Right == nil {
			return nil, &InvalidPatternError{Detail: "OR node has nil operand"}
		}
		return ce.buildNode(ctx, *v, opts)
	default:
		return nil, &InvalidOptionsError{
			Option: "Expr",
			Reason: fmt.Sprintf("unsupported Expr type %T", expr),
		}
	}
}

func compileWithShippedFallback(
	ctx context.Context,
	primary regex.Compiler,
	shipped regex.Compiler,
	pattern string,
	opts regex.CompileOptions,
) (regex.Matcher, error) {
	if primary != nil {
		m, err := primary.Compile(ctx, pattern, opts)
		if err == nil {
			return m, nil
		}
		var capErr *regex.CapabilityUnavailableError
		if !errors.As(err, &capErr) || capErr.Capability != "dialect" {
			return nil, err
		}
	}
	return shipped.Compile(ctx, pattern, opts)
}

func compileSingleAtom(ctx context.Context, a Atom, opts Options) (*compiledAtom, error) {
	if a.Matcher != nil {
		if a.Pattern != "" || a.Dialect != "" {
			return nil, &InvalidOptionsError{
				Option: "Atom",
				Reason: "Atom cannot specify both precompiled Matcher and Pattern/Dialect",
			}
		}
		safe := regex.Serialize(a.Matcher)
		return &compiledAtom{
			matcher:   safe,
			caps:      safe.Capabilities(),
			origin:    a.Origin,
			wordMatch: opts.WordRegexp,
		}, nil
	}

	dialect := a.Dialect
	if dialect == "" {
		dialect = opts.Dialect
	}
	if dialect == "" {
		dialect = regex.DialectGo
	}

	if err := opts.RegexLimits.Validate("grep", dialect, a.Origin); err != nil {
		return nil, wrapCompileError(a.Pattern, dialect, a.Origin, err)
	}

	// Under the native compatibility profile, fixed-byte, BRE, and ERE reject
	// NUL-containing patterns as invalid grep pattern.
	if (dialect == regex.DialectBRE || dialect == regex.DialectERE || (opts.NativeCompatibility && dialect == regex.DialectFixed)) &&
		strings.IndexByte(a.Pattern, 0) >= 0 {
		nulIdx := strings.IndexByte(a.Pattern, 0)
		return nil, &InvalidPatternError{
			Dialect:   dialect,
			Pattern:   a.Pattern,
			Origin:    a.Origin,
			Offset:    nulIdx,
			HasOffset: true,
			Detail:    "pattern contains NUL byte",
		}
	}

	comp := opts.Compiler
	if fn, ok := comp.(regex.CompilerFunc); ok && fn == nil {
		comp = nil
	}
	loc := regex.EffectiveLocale(string(opts.Locale))
	utf8Mode := loc == regex.LocaleUTF8 || loc == "UTF-8"

	var m regex.Matcher
	var err error

	switch dialect {
	case regex.DialectFixed:
		compOpts := regex.CompileOptions{
			Dialect:         regex.DialectFixed,
			CaseInsensitive: opts.CaseInsensitive,
			Newline:         true,
			UTF8:            utf8Mode,
			Locale:          loc,
			Origin:          a.Origin,
			Limits:          opts.RegexLimits.WithDefaults(regex.DefaultLimits()),
		}
		m, err = compileWithShippedFallback(ctx, comp, regex.NewFixedCompiler(), a.Pattern, compOpts)

	case regex.DialectGo:
		compOpts := regex.CompileOptions{
			Dialect:         regex.DialectGo,
			CaseInsensitive: opts.CaseInsensitive,
			Newline:         true,
			UTF8:            true,
			Locale:          loc,
			Origin:          a.Origin,
			Limits:          opts.RegexLimits.WithDefaults(regex.DefaultLimits()),
		}
		m, err = compileWithShippedFallback(ctx, comp, stdlib.NewCompiler(stdlib.Options{}), a.Pattern, compOpts)

	case regex.DialectBRE, regex.DialectERE:
		if comp == nil {
			return nil, &regex.CapabilityUnavailableError{
				Capability: "compiler",
				Dialect:    dialect,
				Detail:     fmt.Sprintf("no regex.Compiler supplied for dialect %q", dialect),
			}
		}
		compOpts := regex.CompileOptions{
			Dialect:         dialect,
			CaseInsensitive: opts.CaseInsensitive,
			Newline:         true,
			UTF8:            utf8Mode,
			Locale:          loc,
			Origin:          a.Origin,
			Limits:          opts.RegexLimits.WithDefaults(regex.DefaultLimits()),
		}
		m, err = comp.Compile(ctx, a.Pattern, compOpts)

	case regex.DialectPerl:
		if comp == nil {
			return nil, &regex.CapabilityUnavailableError{
				Capability: "compiler",
				Dialect:    regex.DialectPerl,
				Detail:     "no Perl-compatible regex.Compiler supplied",
			}
		}
		compOpts := regex.CompileOptions{
			Dialect:         regex.DialectPerl,
			CaseInsensitive: opts.CaseInsensitive,
			Newline:         true,
			UTF8:            utf8Mode,
			Locale:          loc,
			Origin:          a.Origin,
			Limits:          opts.RegexLimits,
		}
		m, err = comp.Compile(ctx, a.Pattern, compOpts)

	default:
		return nil, &InvalidOptionsError{
			Option: "Dialect",
			Reason: fmt.Sprintf("unknown pattern dialect %q", dialect),
		}
	}

	if err != nil {
		return nil, wrapCompileError(a.Pattern, dialect, a.Origin, err)
	}
	if m == nil {
		return nil, &EngineFailedError{
			Dialect: dialect,
			Origin:  a.Origin,
			Detail:  "compiler returned nil Matcher without error",
		}
	}
	safe := regex.Serialize(m)
	var reqLit []byte
	shippedInfallible := comp == nil && (dialect == regex.DialectFixed || dialect == regex.DialectGo)
	if shippedInfallible && !opts.CaseInsensitive && len(a.Pattern) > 0 {
		switch dialect {
		case regex.DialectFixed:
			reqLit = []byte(a.Pattern)
		case regex.DialectGo:
			reqLit = extractRequiredGoLiteral(a.Pattern)
		}
	}
	return &compiledAtom{
		matcher:           safe,
		caps:              safe.Capabilities(),
		dialect:           dialect,
		origin:            a.Origin,
		pattern:           a.Pattern,
		wordMatch:         opts.WordRegexp,
		requiredLiteral:   reqLit,
		shippedInfallible: shippedInfallible,
	}, nil
}

func extractRequiredGoLiteral(pattern string) []byte {
	if !utf8.ValidString(pattern) {
		return nil
	}
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	return requiredLiteralFromSyntax(re.Simplify())
}

func requiredLiteralFromSyntax(re *syntax.Regexp) []byte {
	if re == nil {
		return nil
	}
	switch re.Op {
	case syntax.OpLiteral:
		if re.Flags&syntax.FoldCase != 0 || len(re.Rune) == 0 {
			return nil
		}
		return []byte(string(re.Rune))
	case syntax.OpCapture, syntax.OpPlus:
		if len(re.Sub) == 1 {
			return requiredLiteralFromSyntax(re.Sub[0])
		}
		return nil
	case syntax.OpConcat:
		var best []byte
		for _, sub := range re.Sub {
			cand := requiredLiteralFromSyntax(sub)
			if len(cand) > len(best) {
				best = cand
			}
		}
		return best
	default:
		return nil
	}
}

func canMatchBuffer(node compiledNode, data []byte) bool {
	switch n := node.(type) {
	case *atomNode:
		if len(n.atom.requiredLiteral) > 0 {
			return bytes.Contains(data, n.atom.requiredLiteral)
		}
		return true
	case *notNode:
		return true
	case *andNode:
		return canMatchBuffer(n.left, data) && canMatchBuffer(n.right, data)
	case *orNode:
		return canMatchBuffer(n.left, data) || canMatchBuffer(n.right, data)
	default:
		return true
	}
}

func wrapCompileError(pattern string, dialect regex.Dialect, origin string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &CanceledError{Cause: err}
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) || errors.Is(err, regex.ErrPatternTooCostly) {
		return err
	}
	var inv *regex.InvalidPatternError
	if errors.As(err, &inv) {
		return &InvalidPatternError{
			Engine:    inv.Engine,
			Dialect:   dialect,
			Pattern:   pattern,
			Origin:    origin,
			Offset:    inv.Offset,
			HasOffset: inv.HasOffset,
			Detail:    inv.Detail,
			Cause:     err,
		}
	}
	if errors.Is(err, regex.ErrInvalidPattern) {
		return &InvalidPatternError{
			Dialect: dialect,
			Pattern: pattern,
			Origin:  origin,
			Cause:   err,
		}
	}
	var eng *regex.EngineFailedError
	if errors.As(err, &eng) {
		return &EngineFailedError{
			Engine:  eng.Engine,
			Dialect: dialect,
			Origin:  origin,
			Detail:  eng.Detail,
			Cause:   err,
		}
	}
	return &EngineFailedError{
		Dialect: dialect,
		Origin:  origin,
		Detail:  err.Error(),
		Cause:   err,
	}
}

func wrapMatchError(atom *compiledAtom, path string, lineNo int, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) {
		return err
	}
	var costly *regex.PatternTooCostlyError
	if errors.As(err, &costly) {
		return &PatternTooCostlyError{
			Engine:      costly.Engine,
			Dialect:     atom.dialect,
			Phase:       costly.Phase,
			Limit:       costly.Limit,
			Bound:       costly.Bound,
			Observed:    costly.Observed,
			HasObserved: costly.HasObserved,
			Origin:      atom.origin,
			Path:        path,
			Line:        lineNo,
			Cause:       err,
		}
	}
	if errors.Is(err, regex.ErrPatternTooCostly) {
		return &PatternTooCostlyError{
			Dialect: atom.dialect,
			Phase:   "match",
			Origin:  atom.origin,
			Path:    path,
			Line:    lineNo,
			Cause:   err,
		}
	}
	var eng *regex.EngineFailedError
	if errors.As(err, &eng) {
		return &EngineFailedError{
			Engine:  eng.Engine,
			Dialect: atom.dialect,
			Origin:  atom.origin,
			Path:    path,
			Line:    lineNo,
			Detail:  eng.Detail,
			Cause:   err,
		}
	}
	return &EngineFailedError{
		Dialect: atom.dialect,
		Origin:  atom.origin,
		Path:    path,
		Line:    lineNo,
		Detail:  err.Error(),
		Cause:   err,
	}
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// matchOnSuffix evaluates a single atom against subject (a line or line
// suffix), applying ASCII word-boundary checking and suffix retry when
// wordMatch is enabled.
func (a *compiledAtom) matchOnSuffix(
	ctx context.Context,
	path string,
	lineNo int,
	subject string,
	notBOL bool,
) (regex.Match, error) {
	bol := 0
	curNotBOL := notBOL
	for {
		req := regex.Request{
			Subject: subject[bol:],
			NotBOL:  curNotBOL,
		}
		res, err := a.matcher.Search(ctx, req)
		if err != nil {
			return regex.Match{}, wrapMatchError(a, path, lineNo, err)
		}
		if vErr := regex.ValidateMatch(req, a.caps, res); vErr != nil {
			return regex.Match{}, wrapMatchError(a, path, lineNo, vErr)
		}
		if !res.Matched {
			return regex.Match{}, nil
		}
		if !a.wordMatch {
			if a.caps.Ranges {
				res.Range.Start += bol
				res.Range.End += bol
			}
			return res, nil
		}

		so := bol + res.Range.Start
		eo := bol + res.Range.End
		leftOK := so == 0 || !isASCIIWordByte(subject[so-1])
		rightOK := eo == len(subject) || !isASCIIWordByte(subject[eo])
		nonEmpty := eo > so
		if leftOK && rightOK && nonEmpty {
			return regex.Match{
				Matched: true,
				Range: regex.Span{
					Start:   so,
					End:     eo,
					Matched: true,
				},
			}, nil
		}

		// advance one byte past start, then to the next position following a non-word
		// byte, retrying only before end of line and without treating that position as
		// BOL.
		next := so + 1
		if next >= len(subject) {
			return regex.Match{}, nil
		}
		for next < len(subject) && isASCIIWordByte(subject[next-1]) {
			next++
		}
		if next >= len(subject) {
			return regex.Match{}, nil
		}
		bol = next
		curNotBOL = true
	}
}

func evalCompiledNode(
	ctx context.Context,
	node compiledNode,
	path string,
	lineNo int,
	line string,
	fullEval bool,
	col *int,
	icol *int,
) (bool, error) {
	switch n := node.(type) {
	case *atomNode:
		res, err := n.atom.matchOnSuffix(ctx, path, lineNo, line, false)
		if err != nil {
			return false, err
		}
		if res.Matched && n.atom.caps.Ranges {
			if *col < 0 || res.Range.Start < *col {
				*col = res.Range.Start
			}
		}
		return res.Matched, nil

	case *notNode:
		h, err := evalCompiledNode(ctx, n.child, path, lineNo, line, fullEval, icol, col)
		if err != nil {
			return false, err
		}
		return !h, nil

	case *andNode:
		lh, err := evalCompiledNode(ctx, n.left, path, lineNo, line, fullEval, col, icol)
		if err != nil {
			return false, err
		}
		if !lh && !fullEval {
			return false, nil
		}
		rh, err := evalCompiledNode(ctx, n.right, path, lineNo, line, fullEval, col, icol)
		if err != nil {
			return false, err
		}
		return lh && rh, nil

	case *orNode:
		lh, err := evalCompiledNode(ctx, n.left, path, lineNo, line, fullEval, col, icol)
		if err != nil {
			return false, err
		}
		if lh && !fullEval {
			return true, nil
		}
		rh, err := evalCompiledNode(ctx, n.right, path, lineNo, line, fullEval, col, icol)
		if err != nil {
			return false, err
		}
		return lh || rh, nil

	default:
		return false, nil
	}
}

// extractNonoverlappingRanges extracts non-overlapping positive-length match
// byte spans across ce.atoms on a selected line.
func (ce *compiledExpr) extractNonoverlappingRanges(
	ctx context.Context,
	path string,
	lineNo int,
	line string,
) ([]ByteRange, error) {
	if len(line) == 0 || !ce.allHaveRanges || !ce.allHaveSubjectContext {
		return nil, nil
	}
	var ranges []ByteRange
	offset := 0
	notBOL := false
	for offset < len(line) {
		suffix := line[offset:]
		bestStart := -1
		bestEnd := -1
		for _, atom := range ce.atoms {
			res, err := atom.matchOnSuffix(ctx, path, lineNo, suffix, notBOL)
			if err != nil {
				return nil, err
			}
			if !res.Matched {
				continue
			}
			s, e := res.Range.Start, res.Range.End
			if bestStart < 0 || s < bestStart || (s == bestStart && e > bestEnd) {
				bestStart = s
				bestEnd = e
			}
		}
		if bestStart < 0 {
			break
		}
		// stop immediately at the first selected zero-width occurrence, emit no bytes
		// for it, and resume only on a later line.
		if bestStart == bestEnd {
			break
		}
		ranges = append(ranges, ByteRange{
			Start: offset + bestStart,
			End:   offset + bestEnd,
		})
		offset += bestEnd
		notBOL = true
	}
	return ranges, nil
}
