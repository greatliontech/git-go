// Package stdlib adapts Go's standard-library RE2 [regexp] engine to the
// [github.com/greatliontech/git-go/regex] provider contract.
//
// Compiled matchers pool per-call Thompson NFA execution states and reusable
// step-counter buffers across searches so concurrent callers share one
// immutable compiled automaton with bounded per-position step accounting and
// minimal per-search heap allocation.
package stdlib

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/greatliontech/git-go/regex"
)

const engineName = "go-regexp"

// Options configures the Go standard-library [regexp] compiler adapter.
type Options struct {
	// AllowPOSIXDialects opts into accepting [regex.DialectERE] and
	// [regex.DialectBRE] on the Go RE2 engine. When false (the default), only
	// empty Dialect and [regex.DialectGo] are accepted so Go RE2 never silently
	// claims POSIX, native-libc, or PCRE2 compatibility.
	AllowPOSIXDialects bool
}

// DefaultOptions returns [Options] with strict Go-only dialect admission.
func DefaultOptions() Options {
	return Options{}
}

type compiler struct {
	opts Options
}

// NewCompiler returns a [regex.Compiler] backed by Go's standard-library RE2
// [regexp] package with leftmost-longest match selection enabled, enforcing
// [regex.Limits.MaxPatternBytes], [regex.Limits.MaxNesting], `regexp/syntax`
// program/repetition size caps, and per-start-position
// [regex.Limits.MaxMatchSteps].
func NewCompiler(opts Options) regex.Compiler {
	return &compiler{opts: opts}
}

func (c *compiler) Compile(ctx context.Context, pattern string, opts regex.CompileOptions) (regex.Matcher, error) {
	if ctx == nil {
		panic("regex/stdlib: nil context.Context in Compiler.Compile is misuse")
	}

	dialect := opts.Dialect
	if dialect == "" {
		dialect = regex.DialectGo
	}

	if err := opts.Limits.Validate(engineName, dialect, opts.Origin); err != nil {
		return nil, err
	}

	if !c.supportsDialect(opts.Dialect) {
		return nil, &regex.CapabilityUnavailableError{
			Capability: "dialect",
			Dialect:    opts.Dialect,
			Detail:     fmt.Sprintf("%s compiler does not support dialect %q", engineName, opts.Dialect),
		}
	}

	if (dialect == regex.DialectBRE || dialect == regex.DialectERE) &&
		(opts.UTF8 || regex.EffectiveLocale(string(opts.Locale)) != regex.LocaleC) {
		return nil, &regex.CapabilityUnavailableError{
			Capability: "locale",
			Dialect:    dialect,
			Detail:     fmt.Sprintf("%s POSIX adapter supports only %q locale", engineName, regex.LocaleC),
		}
	}

	defaults := regex.DefaultLimits()
	maxBytes := opts.Limits.MaxPatternBytes
	if maxBytes == 0 {
		maxBytes = defaults.MaxPatternBytes
	}
	if int64(len(pattern)) > maxBytes {
		return nil, &regex.PatternTooCostlyError{
			Engine:      engineName,
			Dialect:     dialect,
			Phase:       "compile",
			Limit:       "pattern_bytes",
			Bound:       maxBytes,
			Observed:    int64(len(pattern)),
			HasObserved: true,
			Origin:      opts.Origin,
		}
	}

	if nulIdx := strings.IndexByte(pattern, 0); nulIdx >= 0 {
		return nil, &regex.InvalidPatternError{
			Engine:    engineName,
			Dialect:   dialect,
			Pattern:   pattern,
			Origin:    opts.Origin,
			Offset:    nulIdx,
			HasOffset: true,
			Detail:    "pattern contains NUL byte",
		}
	}

	if dialect == regex.DialectGo {
		if badUTF8Off, hasBadUTF8 := firstInvalidUTF8Offset(pattern); hasBadUTF8 {
			return nil, &regex.InvalidPatternError{
				Engine:    engineName,
				Dialect:   dialect,
				Pattern:   pattern,
				Origin:    opts.Origin,
				Offset:    badUTF8Off,
				HasOffset: true,
				Detail:    "invalid UTF-8 byte sequence in pattern",
			}
		}
	}

	maxNesting := opts.Limits.MaxNesting
	if maxNesting == 0 {
		maxNesting = defaults.MaxNesting
	}
	maxHeap := opts.Limits.MaxCompileHeap
	if maxHeap == 0 {
		maxHeap = defaults.MaxCompileHeap
	}

	isPOSIX := dialect == regex.DialectBRE || dialect == regex.DialectERE
	reBody := pattern
	progBody := pattern
	numSubexp := 0
	hasWordSideAnchors := false
	if isPOSIX {
		var depth int
		var err error
		reBody, progBody, depth, numSubexp, hasWordSideAnchors, err = translatePOSIXToRE2(
			pattern,
			dialect,
			opts.Newline,
			opts.CaseInsensitive,
			opts.Origin,
		)
		if err != nil {
			return nil, err
		}
		if depth > maxNesting {
			return nil, &regex.PatternTooCostlyError{
				Engine:      engineName,
				Dialect:     dialect,
				Phase:       "compile",
				Limit:       "nesting",
				Bound:       int64(maxNesting),
				Observed:    int64(depth),
				HasObserved: true,
				Origin:      opts.Origin,
			}
		}
		if _, err := syntax.Parse(progBody, syntax.Perl); err != nil {
			return nil, classifySyntaxError(pattern, dialect, opts.Origin, maxNesting, maxHeap, err)
		}
	} else {
		if _, err := syntax.Parse(pattern, syntax.Perl); err != nil {
			return nil, classifySyntaxError(pattern, dialect, opts.Origin, maxNesting, maxHeap, err)
		}
		if depth := maxOpenGroupDepth(pattern); depth > maxNesting {
			return nil, &regex.PatternTooCostlyError{
				Engine:      engineName,
				Dialect:     dialect,
				Phase:       "compile",
				Limit:       "nesting",
				Bound:       int64(maxNesting),
				Observed:    int64(depth),
				HasObserved: true,
				Origin:      opts.Origin,
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var flags strings.Builder
	if isPOSIX {
		if opts.Newline {
			flags.WriteByte('m')
		}
	} else {
		if opts.CaseInsensitive {
			flags.WriteByte('i')
		}
		if opts.Newline {
			flags.WriteByte('m')
		} else {
			flags.WriteByte('s')
		}
	}

	var re *regexp.Regexp
	if !hasWordSideAnchors {
		expr := reBody
		if flags.Len() > 0 {
			expr = "(?" + flags.String() + ")" + reBody
		}
		var err error
		re, err = regexp.Compile(expr)
		if err != nil {
			return nil, classifySyntaxError(pattern, dialect, opts.Origin, maxNesting, maxHeap, err)
		}
		re.Longest()
		if !isPOSIX {
			numSubexp = re.NumSubexp()
		}
	}

	var progExpr string
	anchorPrefix := "__gitgo_posix_"
	if isPOSIX {
		if opts.Newline {
			progExpr = "(?m)" + progBody
		} else {
			progExpr = progBody
		}
	} else {
		expr := progBody
		if flags.Len() > 0 {
			expr = "(?" + flags.String() + ")" + progBody
		}
		progExpr, anchorPrefix = rewriteGoSingleLineAnchors(expr)
	}
	prog, realGroupSlot, parentSlot, err := compileProgWithCustomAnchors(progExpr, isPOSIX, numSubexp, anchorPrefix)
	if err != nil {
		return nil, classifySyntaxError(pattern, dialect, opts.Origin, maxNesting, maxHeap, err)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return &matcher{
		re:            re,
		prog:          prog,
		realGroupSlot: realGroupSlot,
		parentSlot:    parentSlot,
		numSubexp:     numSubexp,
		dialect:       dialect,
		origin:        opts.Origin,
		isPOSIX:       isPOSIX,
		byteMode:      isPOSIX,
		forceProg:     hasWordSideAnchors,
		maxMatchSteps: opts.Limits.MaxMatchSteps,
	}, nil
}

func (c *compiler) supportsDialect(d regex.Dialect) bool {
	switch d {
	case "", regex.DialectGo:
		return true
	case regex.DialectERE, regex.DialectBRE:
		return c.opts.AllowPOSIXDialects
	default:
		return false
	}
}

func classifySyntaxError(pattern string, dialect regex.Dialect, origin string, maxNesting int, maxHeap int64, err error) error {
	var synErr *syntax.Error
	if errors.As(err, &synErr) {
		switch synErr.Code {
		case syntax.ErrNestingDepth:
			depth := maxOpenGroupDepth(pattern)
			return &regex.PatternTooCostlyError{
				Engine:      engineName,
				Dialect:     dialect,
				Phase:       "compile",
				Limit:       "nesting",
				Bound:       int64(maxNesting),
				Observed:    int64(depth),
				HasObserved: depth > 0,
				Origin:      origin,
				Err:         err,
			}
		case syntax.ErrLarge:
			return &regex.PatternTooCostlyError{
				Engine:  engineName,
				Dialect: dialect,
				Phase:   "compile",
				Limit:   "compile_heap",
				Bound:   maxHeap,
				Origin:  origin,
				Err:     err,
			}
		case syntax.ErrInvalidRepeatSize:
			if dialect == regex.DialectBRE || dialect == regex.DialectERE {
				return &regex.PatternTooCostlyError{
					Engine:  engineName,
					Dialect: dialect,
					Phase:   "compile",
					Limit:   "repeat_count",
					Bound:   1000,
					Origin:  origin,
					Err:     err,
				}
			}
		case syntax.ErrInternalError:
			return &regex.EngineFailedError{
				Engine:  engineName,
				Dialect: dialect,
				Origin:  origin,
				Detail:  err.Error(),
				Err:     err,
			}
		case syntax.ErrInvalidUTF8:
			off, hasOff := firstInvalidUTF8Offset(pattern)
			return &regex.InvalidPatternError{
				Engine:    engineName,
				Dialect:   dialect,
				Pattern:   pattern,
				Origin:    origin,
				Offset:    off,
				HasOffset: hasOff,
				Detail:    err.Error(),
				Err:       err,
			}
		}
		off, hasOff := 0, false
		if synErr.Expr != "" {
			if idx := strings.Index(pattern, synErr.Expr); idx >= 0 {
				off = idx
				hasOff = true
			}
		}
		return &regex.InvalidPatternError{
			Engine:    engineName,
			Dialect:   dialect,
			Pattern:   pattern,
			Origin:    origin,
			Offset:    off,
			HasOffset: hasOff,
			Detail:    err.Error(),
			Err:       err,
		}
	}
	return &regex.InvalidPatternError{
		Engine:  engineName,
		Dialect: dialect,
		Pattern: pattern,
		Origin:  origin,
		Detail:  err.Error(),
		Err:     err,
	}
}

func firstInvalidUTF8Offset(s string) (int, bool) {
	for i := 0; i < len(s); {
		r, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width == 1 {
			return i, true
		}
		i += width
	}
	return 0, false
}

type posixOpenGroup struct {
	groupIdx  int
	patOffset int
	outOffset int
	progOff   int
}

// translatePOSIXToRE2 translates a C-locale POSIX.1-2017 / GNU BRE or ERE
// pattern into Go RE2 expressions for fast unanchored matching (reOut) and
// custom-anchor PikeVM execution (progOut), returning the maximum open-group
// nesting depth, total capture group count, and whether GNU word-side anchors
// (\< or \>) require progOut execution; backreferences fail with
// [*regex.CapabilityUnavailableError].
func translatePOSIXToRE2(
	pattern string,
	dialect regex.Dialect,
	newline bool,
	caseInsensitive bool,
	origin string,
) (reOut string, progOut string, maxGroupDepth int, totalGroups int, hasWordSideAnchors bool, err error) {
	isBRE := dialect == regex.DialectBRE
	invAt := func(off int, detail string) error {
		return &regex.InvalidPatternError{
			Engine:    engineName,
			Dialect:   dialect,
			Pattern:   pattern,
			Origin:    origin,
			Offset:    off,
			HasOffset: true,
			Detail:    detail,
		}
	}

	dotAtom := "[^\x00]"
	if newline {
		dotAtom = "[^\x00\n]"
	}

	var reBuf strings.Builder
	var progBuf strings.Builder
	reBuf.Grow(len(pattern) + 8)
	progBuf.Grow(len(pattern) + 16)
	var groupStack []posixOpenGroup
	nextGroupIdx := 0
	var completedMask uint16
	maxDepth := 0
	hasWordSide := false

	atBranchStart := true
	canRepeat := false
	justRepeated := false
	lastReAtomPos := 0
	lastProgAtomPos := 0

	emitAtom := func(re2Atom string) {
		lastReAtomPos = reBuf.Len()
		lastProgAtomPos = progBuf.Len()
		reBuf.WriteString(re2Atom)
		progBuf.WriteString(re2Atom)
		atBranchStart = false
		canRepeat = true
		justRepeated = false
	}

	emitLiteralByte := func(b byte) {
		if caseInsensitive && isASCIILetterByte(b) {
			emitAtom("[" + string(asciiLowerByte(b)) + string(asciiUpperByte(b)) + "]")
			return
		}
		if b >= 0x80 {
			emitAtom(formatHexByte(b))
			return
		}
		emitAtom(regexp.QuoteMeta(string(rune(b))))
	}

	emitAnchorBoth := func(reAnchor, progAnchor string) {
		reBuf.WriteString(reAnchor)
		progBuf.WriteString(progAnchor)
		atBranchStart = false
		canRepeat = false
		justRepeated = false
	}

	emitLineStartAnchor := func() {
		if newline {
			emitAnchorBoth("^", "^")
		} else {
			emitAnchorBoth("^", "(?P<__gitgo_posix_sbol>)")
		}
	}

	emitLineEndAnchor := func() {
		if newline {
			emitAnchorBoth("$", "$")
		} else {
			emitAnchorBoth("$", "(?P<__gitgo_posix_seol>)")
		}
	}

	wrapLastAtom := func(buf *strings.Builder, pos int, q string) {
		full := buf.String()
		atom := full[pos:]
		buf.Reset()
		buf.WriteString(full[:pos])
		buf.WriteString("(?:")
		buf.WriteString(atom)
		buf.WriteByte(')')
		buf.WriteString(q)
	}

	emitQuantifier := func(q string, isInterval bool, patOff int) error {
		if justRepeated {
			if isBRE && (q == "*" || isInterval) {
				return invAt(patOff, "invalid consecutive BRE repetition")
			}
			wrapLastAtom(&reBuf, lastReAtomPos, q)
			wrapLastAtom(&progBuf, lastProgAtomPos, q)
		} else {
			reBuf.WriteString(q)
			progBuf.WriteString(q)
		}
		atBranchStart = false
		canRepeat = true
		justRepeated = true
		return nil
	}

	for i := 0; i < len(pattern); {
		ch := pattern[i]
		if ch == '[' {
			brExpr, nextIdx, bErr := parsePOSIXBracket(pattern, i, newline, caseInsensitive, dialect, origin)
			if bErr != nil {
				return "", "", 0, 0, false, bErr
			}
			emitAtom(brExpr)
			i = nextIdx
			continue
		}

		if ch == '\\' {
			if i+1 >= len(pattern) {
				return "", "", 0, 0, false, invAt(i, "trailing backslash")
			}
			esc := pattern[i+1]
			if esc >= '1' && esc <= '9' {
				target := int(esc - '0')
				if (completedMask & (1 << target)) == 0 {
					return "", "", 0, 0, false, invAt(i, fmt.Sprintf("invalid backreference \\%c", esc))
				}
				return "", "", 0, 0, false, &regex.CapabilityUnavailableError{
					Capability: "backreferences",
					Dialect:    dialect,
					Detail:     "go-regexp does not support POSIX backreferences",
				}
			}
			switch esc {
			case '<':
				hasWordSide = true
				emitAnchorBoth("", "(?P<__gitgo_posix_ws>)")
				i += 2
				continue
			case '>':
				hasWordSide = true
				emitAnchorBoth("", "(?P<__gitgo_posix_we>)")
				i += 2
				continue
			case '`':
				emitAnchorBoth(`\A`, `\A`)
				i += 2
				continue
			case '\'':
				emitAnchorBoth(`\z`, `\z`)
				i += 2
				continue
			case 'b', 'B':
				a := `\` + string(esc)
				emitAnchorBoth(a, a)
				i += 2
				continue
			case 'w', 'W':
				emitAtom(`\` + string(esc))
				i += 2
				continue
			case 's':
				emitAtom("[\t\n\v\f\r ]")
				i += 2
				continue
			case 'S':
				emitAtom("[^\t\n\v\f\r ]")
				i += 2
				continue
			}

			if isBRE {
				switch esc {
				case '(':
					nextGroupIdx++
					groupStack = append(groupStack, posixOpenGroup{
						groupIdx:  nextGroupIdx,
						patOffset: i,
						outOffset: reBuf.Len(),
						progOff:   progBuf.Len(),
					})
					if len(groupStack) > maxDepth {
						maxDepth = len(groupStack)
					}
					reBuf.WriteByte('(')
					progBuf.WriteByte('(')
					atBranchStart = true
					canRepeat = false
					justRepeated = false
					i += 2
					continue
				case ')':
					if len(groupStack) == 0 {
						return "", "", 0, 0, false, invAt(i, "unmatched \\)")
					}
					top := groupStack[len(groupStack)-1]
					groupStack = groupStack[:len(groupStack)-1]
					if top.groupIdx <= 9 {
						completedMask |= 1 << top.groupIdx
					}
					reBuf.WriteByte(')')
					progBuf.WriteByte(')')
					lastReAtomPos = top.outOffset
					lastProgAtomPos = top.progOff
					atBranchStart = false
					canRepeat = true
					justRepeated = false
					i += 2
					continue
				case '|':
					reBuf.WriteByte('|')
					progBuf.WriteByte('|')
					atBranchStart = true
					canRepeat = false
					justRepeated = false
					i += 2
					continue
				case '+', '?':
					if !canRepeat {
						emitAtom(regexp.QuoteMeta(string(esc)))
					} else if qErr := emitQuantifier(string(esc), false, i); qErr != nil {
						return "", "", 0, 0, false, qErr
					}
					i += 2
					continue
				case '{':
					if !canRepeat {
						return "", "", 0, 0, false, invAt(i, "nothing to repeat")
					}
					q, consumed, qErr := parsePOSIXInterval(pattern, i, true, dialect, origin)
					if qErr != nil {
						return "", "", 0, 0, false, qErr
					}
					if qErr := emitQuantifier(q, true, i); qErr != nil {
						return "", "", 0, 0, false, qErr
					}
					i += consumed
					continue
				}
			}

			emitLiteralByte(esc)
			i += 2
			continue
		}

		if isBRE {
			switch ch {
			case '.':
				emitAtom(dotAtom)
				i++
			case '^':
				if atBranchStart {
					emitLineStartAnchor()
				} else {
					emitAtom(`\^`)
				}
				i++
			case '$':
				if i+1 == len(pattern) ||
					(i+2 < len(pattern) && pattern[i+1] == '\\' && (pattern[i+2] == ')' || pattern[i+2] == '|')) {
					emitLineEndAnchor()
				} else {
					emitAtom(`\$`)
				}
				i++
			case '*':
				if !canRepeat {
					emitAtom(`\*`)
				} else if qErr := emitQuantifier("*", false, i); qErr != nil {
					return "", "", 0, 0, false, qErr
				}
				i++
			default:
				emitLiteralByte(ch)
				i++
			}
			continue
		}

		// DialectERE
		switch ch {
		case '.':
			emitAtom(dotAtom)
			i++
		case '^':
			emitLineStartAnchor()
			i++
		case '$':
			emitLineEndAnchor()
			i++
		case '(':
			nextGroupIdx++
			groupStack = append(groupStack, posixOpenGroup{
				groupIdx:  nextGroupIdx,
				patOffset: i,
				outOffset: reBuf.Len(),
				progOff:   progBuf.Len(),
			})
			if len(groupStack) > maxDepth {
				maxDepth = len(groupStack)
			}
			reBuf.WriteByte('(')
			progBuf.WriteByte('(')
			atBranchStart = true
			canRepeat = false
			justRepeated = false
			i++
		case ')':
			if len(groupStack) == 0 {
				// Unmatched ')' in POSIX ERE is literal.
				emitAtom(`\)`)
				i++
				continue
			}
			top := groupStack[len(groupStack)-1]
			groupStack = groupStack[:len(groupStack)-1]
			if top.groupIdx <= 9 {
				completedMask |= 1 << top.groupIdx
			}
			reBuf.WriteByte(')')
			progBuf.WriteByte(')')
			lastReAtomPos = top.outOffset
			lastProgAtomPos = top.progOff
			atBranchStart = false
			canRepeat = true
			justRepeated = false
			i++
		case '|':
			reBuf.WriteByte('|')
			progBuf.WriteByte('|')
			atBranchStart = true
			canRepeat = false
			justRepeated = false
			i++
		case '*', '+', '?':
			if !canRepeat {
				return "", "", 0, 0, false, invAt(i, "nothing to repeat")
			}
			if qErr := emitQuantifier(string(ch), false, i); qErr != nil {
				return "", "", 0, 0, false, qErr
			}
			i++
		case '{':
			if !canRepeat {
				return "", "", 0, 0, false, invAt(i, "nothing to repeat")
			}
			q, consumed, qErr := parsePOSIXInterval(pattern, i, false, dialect, origin)
			if qErr != nil {
				return "", "", 0, 0, false, qErr
			}
			if qErr := emitQuantifier(q, true, i); qErr != nil {
				return "", "", 0, 0, false, qErr
			}
			i += consumed
		case '}':
			emitAtom(`\}`)
			i++
		default:
			emitLiteralByte(ch)
			i++
		}
	}

	if len(groupStack) > 0 {
		return "", "", 0, 0, false, invAt(groupStack[len(groupStack)-1].patOffset, "missing closing parenthesis")
	}
	return reBuf.String(), progBuf.String(), maxDepth, nextGroupIdx, hasWordSide, nil
}

const maxPOSIXIntervalBound = 32767

func parsePOSIXInterval(pattern string, start int, isBRE bool, dialect regex.Dialect, origin string) (string, int, error) {
	inv := func(detail string) error {
		return &regex.InvalidPatternError{
			Engine:    engineName,
			Dialect:   dialect,
			Pattern:   pattern,
			Origin:    origin,
			Offset:    start,
			HasOffset: true,
			Detail:    detail,
		}
	}

	var body string
	var consumed int
	if isBRE {
		rest := pattern[start+2:]
		end := strings.Index(rest, `\}`)
		if end < 0 {
			return "", 0, inv("unclosed BRE interval \\{")
		}
		body = rest[:end]
		consumed = 2 + end + 2
	} else {
		rest := pattern[start+1:]
		end := strings.IndexByte(rest, '}')
		if end < 0 {
			return "", 0, inv("unclosed ERE interval {")
		}
		body = rest[:end]
		consumed = 1 + end + 1
	}

	parseBound := func(s string) (int, bool) {
		if len(s) == 0 {
			return 0, false
		}
		val := 0
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return 0, false
			}
			val = val*10 + int(s[i]-'0')
			if val > maxPOSIXIntervalBound {
				return 0, false
			}
		}
		return val, true
	}

	comma := strings.IndexByte(body, ',')
	if comma < 0 {
		m, ok := parseBound(body)
		if !ok {
			return "", 0, inv("invalid interval count")
		}
		return fmt.Sprintf("{%d}", m), consumed, nil
	}

	loStr := body[:comma]
	hiStr := body[comma+1:]
	if strings.IndexByte(hiStr, ',') >= 0 {
		return "", 0, inv("invalid interval syntax")
	}

	lo := 0
	if loStr != "" {
		var ok bool
		lo, ok = parseBound(loStr)
		if !ok {
			return "", 0, inv("invalid interval lower bound")
		}
	}
	if hiStr == "" {
		if lo == 0 {
			return "*", consumed, nil
		}
		return fmt.Sprintf("{%d,}", lo), consumed, nil
	}
	hi, ok := parseBound(hiStr)
	if !ok || lo > hi {
		return "", 0, inv("invalid interval upper bound")
	}
	return fmt.Sprintf("{%d,%d}", lo, hi), consumed, nil
}

type posixBracketItemKind uint8

const (
	posixBracketChar posixBracketItemKind = iota
	posixBracketDash
	posixBracketClass
)

type posixBracketItem struct {
	kind   posixBracketItemKind
	ch     byte
	offset int
	re2    string
}

func parsePOSIXBracket(
	pattern string,
	start int,
	newline bool,
	caseInsensitive bool,
	dialect regex.Dialect,
	origin string,
) (string, int, error) {
	invAt := func(off int, detail string) error {
		return &regex.InvalidPatternError{
			Engine:    engineName,
			Dialect:   dialect,
			Pattern:   pattern,
			Origin:    origin,
			Offset:    off,
			HasOffset: true,
			Detail:    detail,
		}
	}

	i := start + 1
	negated := false
	if i < len(pattern) && pattern[i] == '^' {
		negated = true
		i++
	}

	var items []posixBracketItem
	if i < len(pattern) && pattern[i] == ']' {
		items = append(items, posixBracketItem{
			kind:   posixBracketChar,
			ch:     ']',
			offset: i,
			re2:    `\]`,
		})
		i++
	}

	closed := false
	for i < len(pattern) {
		if pattern[i] == ']' {
			i++
			closed = true
			break
		}
		if pattern[i] == '[' && i+1 < len(pattern) {
			sub := pattern[i+1]
			if sub == ':' || sub == '.' || sub == '=' {
				j := i + 2
				for {
					if j+1 >= len(pattern) {
						return "", 0, invAt(start, "missing closing ]")
					}
					if pattern[j] == sub && pattern[j+1] == ']' {
						break
					}
					j++
				}
				elem := pattern[i+2 : j]
				if sub == ':' {
					if !isValidPOSIXCharClass(elem) {
						return "", 0, invAt(i, fmt.Sprintf("invalid POSIX character class [:%s:]", elem))
					}
					clsName := elem
					if caseInsensitive && (clsName == "lower" || clsName == "upper") {
						clsName = "alpha"
					}
					items = append(items, posixBracketItem{
						kind:   posixBracketClass,
						offset: i,
						re2:    "[:" + clsName + ":]",
					})
					i = j + 2
					continue
				}
				if len(elem) != 1 {
					return "", 0, invAt(i, fmt.Sprintf("invalid bracket element %q", elem))
				}
				ch := elem[0]
				kind := posixBracketChar
				if sub == '=' {
					kind = posixBracketClass
				}
				items = append(items, posixBracketItem{
					kind:   kind,
					ch:     ch,
					offset: i,
					re2:    formatPOSIXBracketByte(ch, caseInsensitive),
				})
				i = j + 2
				continue
			}
		}

		if pattern[i] == '-' {
			items = append(items, posixBracketItem{
				kind:   posixBracketDash,
				ch:     '-',
				offset: i,
				re2:    `\-`,
			})
			i++
			continue
		}

		b := pattern[i]
		items = append(items, posixBracketItem{
			kind:   posixBracketChar,
			ch:     b,
			offset: i,
			re2:    formatPOSIXBracketByte(b, caseInsensitive),
		})
		i++
	}

	if !closed {
		return "", 0, invAt(start, "missing closing ]")
	}

	var out strings.Builder
	out.WriteByte('[')
	if negated {
		out.WriteByte('^')
	}

	for idx := 0; idx < len(items); {
		if idx+2 < len(items) && items[idx+1].kind == posixBracketDash {
			left := items[idx]
			dash := items[idx+1]
			right := items[idx+2]
			if left.kind == posixBracketClass || right.kind == posixBracketClass {
				return "", 0, invAt(dash.offset, "character class or equivalence class cannot be range endpoint")
			}
			if idx+3 < len(items) && items[idx+3].kind == posixBracketDash && idx+3 < len(items)-1 {
				return "", 0, invAt(items[idx+3].offset, "invalid overlapping character range")
			}
			if left.ch > right.ch {
				return "", 0, invAt(dash.offset, "descending character range")
			}
			out.WriteString(formatPOSIXBracketRange(left.ch, right.ch, caseInsensitive))
			idx += 3
			continue
		}
		out.WriteString(items[idx].re2)
		idx++
	}

	if newline && negated {
		out.WriteString(`\n`)
	}
	out.WriteByte(']')
	return out.String(), i, nil
}

const hexDigits = "0123456789abcdef"

func formatHexByte(b byte) string {
	return string([]byte{'\\', 'x', hexDigits[b>>4], hexDigits[b&0x0f]})
}

func isASCIILetterByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b - 'A' + 'a'
	}
	return b
}

func asciiUpperByte(b byte) byte {
	if b >= 'a' && b <= 'z' {
		return b - 'a' + 'A'
	}
	return b
}

func formatPOSIXBracketByte(b byte, caseInsensitive bool) string {
	if caseInsensitive && isASCIILetterByte(b) {
		return string([]byte{asciiLowerByte(b), asciiUpperByte(b)})
	}
	return escapeRE2BracketByte(b)
}

func formatPOSIXBracketRange(lo, hi byte, caseInsensitive bool) string {
	base := escapeRE2BracketByte(lo) + "-" + escapeRE2BracketByte(hi)
	if !caseInsensitive {
		return base
	}
	var sb strings.Builder
	sb.WriteString(base)
	if uLo, uHi := max(lo, byte('A')), min(hi, byte('Z')); uLo <= uHi {
		sb.WriteByte(uLo - 'A' + 'a')
		sb.WriteByte('-')
		sb.WriteByte(uHi - 'A' + 'a')
	}
	if lLo, lHi := max(lo, byte('a')), min(hi, byte('z')); lLo <= lHi {
		sb.WriteByte(lLo - 'a' + 'A')
		sb.WriteByte('-')
		sb.WriteByte(lHi - 'a' + 'A')
	}
	return sb.String()
}

func escapeRE2BracketByte(b byte) string {
	if b >= 0x80 {
		return formatHexByte(b)
	}
	switch b {
	case '\\':
		return `\\`
	case ']':
		return `\]`
	case '-':
		return `\-`
	case '^':
		return `\^`
	case '[':
		return `\[`
	default:
		return string(rune(b))
	}
}

func isValidPOSIXCharClass(name string) bool {
	switch name {
	case "alnum", "alpha", "blank", "cntrl", "digit", "graph", "lower", "print", "punct", "space", "upper", "xdigit":
		return true
	default:
		return false
	}
}

// maxOpenGroupDepth returns the maximum number of simultaneously open
// parenthesized groups in an RE2 pattern, ignoring parentheses inside '\Q...\E'
// literal spans, backslash escapes, and '[...]' character classes.
func maxOpenGroupDepth(pattern string) int {
	open := 0
	maxDepth := 0
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '\\':
			if i+1 < len(pattern) && pattern[i+1] == 'Q' {
				i += 2
				if end := strings.Index(pattern[i:], `\E`); end >= 0 {
					i += end + 2
				} else {
					return maxDepth
				}
				continue
			}
			if i+1 < len(pattern) {
				i += 2
			} else {
				i++
			}
		case '[':
			i++
			if i < len(pattern) && pattern[i] == '^' {
				i++
			}
			if i < len(pattern) && pattern[i] == ']' {
				i++
			}
			for i < len(pattern) {
				if pattern[i] == '\\' {
					if i+1 < len(pattern) {
						i += 2
					} else {
						i++
					}
					continue
				}
				if pattern[i] == '[' && i+1 < len(pattern) && pattern[i+1] == ':' {
					j := i + 2
					if j < len(pattern) && pattern[j] == '^' {
						j++
					}
					for j < len(pattern) && pattern[j] != ':' && pattern[j] != ']' {
						j++
					}
					if j+1 < len(pattern) && pattern[j] == ':' && pattern[j+1] == ']' {
						i = j + 2
						continue
					}
				}
				if pattern[i] == ']' {
					i++
					break
				}
				i++
			}
		case '(':
			open++
			if open > maxDepth {
				maxDepth = open
			}
			i++
		case ')':
			if open > 0 {
				open--
			}
			i++
		default:
			i++
		}
	}
	return maxDepth
}

type matcher struct {
	re            *regexp.Regexp
	prog          *syntax.Prog
	realGroupSlot []int
	parentSlot    []int
	numSubexp     int
	dialect       regex.Dialect
	origin        string
	isPOSIX       bool
	byteMode      bool
	forceProg     bool
	maxMatchSteps int64
	machinePool   sync.Pool
}

// WrapRegexp adapts an existing compiled [*regexp.Regexp] to [regex.Matcher]
// without mutating re. Returns nil when re is nil.
//
// Because Go's [regexp.Regexp] always anchors '^', '$', '\A', '\z', and '\b'
// against the passed string's boundaries, the returned matcher declares
// SubjectContext == false and refuses sub-interval slicing, NotBOL, and NotEOL
// with [*regex.CapabilityUnavailableError].
func WrapRegexp(re *regexp.Regexp) regex.Matcher {
	if re == nil {
		return nil
	}
	return &matcher{
		re:        re,
		numSubexp: re.NumSubexp(),
		dialect:   regex.DialectGo,
	}
}

func (m *matcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{
		Ranges:         true,
		Captures:       true,
		SubjectContext: m.prog != nil,
		UTF8:           !m.byteMode,
		ConcurrentSafe: true,
	}
}

type latin1ByteReader struct {
	s   string
	pos int
}

func (r *latin1ByteReader) ReadRune() (rune, int, error) {
	if r.pos >= len(r.s) {
		return 0, 0, io.EOF
	}
	b := r.s[r.pos]
	r.pos++
	return rune(b), 1, nil
}

func hasHighByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func (m *matcher) findIndex(s string) []int {
	if m.byteMode && hasHighByte(s) {
		return m.re.FindReaderIndex(&latin1ByteReader{s: s})
	}
	return m.re.FindStringIndex(s)
}

func (m *matcher) findSubmatchIndex(s string) []int {
	if m.byteMode && hasHighByte(s) {
		return m.re.FindReaderSubmatchIndex(&latin1ByteReader{s: s})
	}
	return m.re.FindStringSubmatchIndex(s)
}

func (m *matcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	if ctx == nil {
		panic("regex/stdlib: nil context.Context in Matcher.Search is misuse")
	}
	if err := ctx.Err(); err != nil {
		return regex.Match{}, err
	}
	start, end, ok := req.Bounds()
	if !ok {
		iv := req.Interval.ValueOrZero()
		return regex.Match{}, &regex.EngineFailedError{
			Engine:  engineName,
			Dialect: m.dialect,
			Origin:  m.origin,
			Detail:  fmt.Sprintf("invalid request interval [%d, %d] for subject length %d", iv.Start, iv.End, len(req.Subject)),
		}
	}
	needsContext := (req.Interval.IsSet() && (start != 0 || end != len(req.Subject))) || req.NotBOL || req.NotEOL
	if m.prog == nil {
		if needsContext {
			return regex.Match{}, &regex.CapabilityUnavailableError{
				Capability: "subject_context",
				Dialect:    m.dialect,
				Detail:     "wrapped *regexp.Regexp matcher requires full-subject unanchored context",
			}
		}
	} else {
		needsPOSIXSubmatch := m.isPOSIX && m.numSubexp > 0 && (req.MaxGroups < 0 || req.MaxGroups > 1)
		defaultMaxSteps := regex.DefaultLimits().MaxMatchSteps
		customMaxSteps := m.maxMatchSteps > 0 && m.maxMatchSteps != defaultMaxSteps
		spanSteps := 2*int64(end-start) + 3
		instCount := int64(len(m.prog.Inst))
		mayExceedDefaultSteps := instCount > 0 && spanSteps > defaultMaxSteps/instCount
		if needsContext || m.forceProg || needsPOSIXSubmatch || customMaxSteps || mayExceedDefaultSteps {
			return m.searchProg(ctx, req, start, end, needsPOSIXSubmatch)
		}
	}

	if req.MaxGroups == 0 || req.MaxGroups == 1 {
		loc := m.findIndex(req.Subject)
		if err := ctx.Err(); err != nil {
			return regex.Match{}, err
		}
		if loc == nil {
			return regex.Match{}, nil
		}
		whole := regex.Span{Start: loc[0], End: loc[1], Matched: true}
		if req.MaxGroups == 0 {
			return regex.Match{Matched: true, Range: whole}, nil
		}
		return regex.Match{Matched: true, Range: whole, Groups: []regex.Span{whole}}, nil
	}

	idx := m.findSubmatchIndex(req.Subject)
	if err := ctx.Err(); err != nil {
		return regex.Match{}, err
	}
	if idx == nil {
		return regex.Match{}, nil
	}

	numPairs := len(idx) / 2
	if req.MaxGroups > 0 && numPairs > req.MaxGroups {
		numPairs = req.MaxGroups
	}
	whole := regex.Span{Start: idx[0], End: idx[1], Matched: true}
	groups := make([]regex.Span, numPairs)
	groups[0] = whole
	for i := 1; i < numPairs; i++ {
		so, eo := idx[2*i], idx[2*i+1]
		if so >= 0 {
			groups[i] = regex.Span{Start: so, End: eo, Matched: true}
		}
	}
	return regex.Match{
		Matched: true,
		Range:   whole,
		Groups:  groups,
	}, nil
}
