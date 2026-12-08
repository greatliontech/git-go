// Package wildmatch implements Git's byte-level shell wildcard matcher with
// compile-once pattern reuse, linear-time matching, and a
// [pattern.GlobCompiler] provider.
//
// Unlike general UTF-8 glob engines, wildmatch operates on raw unsigned bytes
// (0x00..0xFF), supports component-aware "**" under [Options.Pathname], treats
// both "[!...]" and "[^...]" as negated bracket classes, supports the twelve
// ASCII POSIX character classes ("[:alnum:]" through "[:xdigit:]"), and treats
// malformed bracket expressions as non-matching patterns rather than syntax
// errors.
//
// [Compile] parses an expression once into a sequence of compiled tokens where
// every bracket expression is precomputed into a 256-bit ([4]uint64) byte
// lookup table, evaluating (*Pattern).Match via a linear-time state-set NFA
// and (*Pattern).CanMatchInSubtree without reparsing pattern syntax on each
// call. [Compiler] adapts [Compile] to [pattern.GlobCompiler].
package wildmatch

import (
	"math/bits"
	"strings"

	"github.com/greatliontech/git-go/pattern"
)

var (
	_ pattern.Matcher            = (*Pattern)(nil)
	_ pattern.SubtreeMatcher     = (*Pattern)(nil)
	_ pattern.GlobCompiler       = globCompiler{}
	_ pattern.PathPatternMatcher = (*PathPatternList)(nil)
	_ pattern.PathPatternParser  = pathPatternParser{}
)

// Options configures [Compile] and [Match].
type Options struct {
	// Pathname prevents '*', '?', and '[...]' from matching '/', while
	// allowing component-bounded '**' ('**/', '/**/', '/**') to match zero
	// or more slash-delimited directory components.
	Pathname bool

	// CaseFold folds ASCII uppercase bytes ('A'..'Z') to lowercase ('a'..'z')
	// during matching.
	CaseFold bool
}

// DefaultOptions returns baseline [Options] with Pathname and CaseFold disabled.
func DefaultOptions() Options {
	return Options{}
}

type globCompiler struct{}

func (globCompiler) CompileGlob(expr string, opts pattern.GlobOptions) (pattern.Matcher, error) {
	return Compile(expr, Options{
		Pathname: opts.Pathname,
		CaseFold: opts.CaseFold,
	}), nil
}

// Compiler returns a stateless [pattern.GlobCompiler] backed by [Compile].
// Every [pattern.Matcher] returned by CompileGlob is a [*Pattern] and
// therefore also satisfies [pattern.SubtreeMatcher].
func Compiler() pattern.GlobCompiler {
	return globCompiler{}
}

// Pattern is a compiled immutable wildmatch pattern safe for concurrent use.
type Pattern struct {
	tokens      []token
	pathname    bool
	caseFold    bool
	unmatchable bool

	// Precomputed epsilon-entry state masks for patterns with len(tokens) <= 63
	// so Match runs with zero heap allocations in O(|tokens| * |subject|).
	enterMasks []uint64

	comps                       [][]token
	firstStarStar               int
	lastStarStar                int
	leadingTrySkip              int
	firstStar                   int
	hasConsecutiveForcedSlashes bool
	trailingForcedSlash         bool
}

type tokenKind uint8

const (
	tokLiteral tokenKind = iota
	tokQuestion
	tokClass
	tokStar
	tokInvalid
)

type token struct {
	kind         tokenKind
	ch           byte
	matchSlash   bool
	trySkipSlash bool
	mask         [4]uint64
}

// Compile parses expr once under opts into a reusable [Pattern].
// Malformed wildcard expressions (such as unclosed brackets, trailing
// backslashes, or unknown POSIX character classes) never return an error;
// they compile into patterns that yield false on [Pattern.Match].
func Compile(expr string, opts Options) *Pattern {
	var tokens []token
	unmatchable := false

	for i := 0; i < len(expr); {
		switch expr[i] {
		case '\\':
			if i+1 >= len(expr) {
				unmatchable = true
				tokens = append(tokens, token{kind: tokInvalid})
				i++
				continue
			}
			ch := expr[i+1]
			if opts.CaseFold && isASCIIUpper(ch) {
				// Escaped uppercase bytes do not fold while subject bytes do,
				// making this literal unreachable under CaseFold.
				unmatchable = true
			}
			tokens = append(tokens, token{kind: tokLiteral, ch: ch})
			i += 2

		case '?':
			tokens = append(tokens, token{kind: tokQuestion})
			i++

		case '*':
			start := i
			for i < len(expr) && expr[i] == '*' {
				i++
			}
			matchSlash := !opts.Pathname
			trySkipSlash := false
			if opts.Pathname && i-start >= 2 {
				leftBoundary := start == 0 || expr[start-1] == '/'
				rightSlash := i < len(expr) && expr[i] == '/'
				rightEscapedSlash := i+1 < len(expr) && expr[i] == '\\' && expr[i+1] == '/'
				rightBoundary := i == len(expr) || rightSlash || rightEscapedSlash
				if leftBoundary && rightBoundary {
					matchSlash = true
					trySkipSlash = rightSlash
				}
			}
			tokens = append(tokens, token{
				kind:         tokStar,
				matchSlash:   matchSlash,
				trySkipSlash: trySkipSlash,
			})

		case '[':
			mask, nextIdx, ok := parseBracketClass(expr, i+1, opts)
			if !ok {
				unmatchable = true
				tokens = append(tokens, token{kind: tokInvalid})
				i = len(expr)
				continue
			}
			if mask == ([4]uint64{}) {
				unmatchable = true
			}
			tokens = append(tokens, token{kind: tokClass, mask: mask})
			i = nextIdx

		default:
			ch := expr[i]
			if opts.CaseFold && isASCIIUpper(ch) {
				ch = toASCIILower(ch)
			}
			tokens = append(tokens, token{kind: tokLiteral, ch: ch})
			i++
		}
	}

	p := &Pattern{
		tokens:        tokens,
		pathname:      opts.Pathname,
		caseFold:      opts.CaseFold,
		unmatchable:   unmatchable,
		firstStarStar: -1,
		lastStarStar:  -1,
		firstStar:     -1,
	}

	if !unmatchable && len(tokens) <= 63 {
		p.enterMasks = computeEnterMasks(tokens)
	}

	if !unmatchable && len(tokens) > 0 {
		if opts.Pathname {
			p.initPathnameSubtreeIndex()
		} else {
			p.initDefaultSubtreeIndex()
		}
	}
	return p
}

func computeEnterMasks(tokens []token) []uint64 {
	n := len(tokens)
	masks := make([]uint64, n+1)
	masks[n] = uint64(1) << uint(n)
	for i := n - 1; i >= 0; i-- {
		m := uint64(1) << uint(i)
		if tokens[i].kind == tokStar {
			m |= masks[i+1]
			if tokens[i].trySkipSlash && i+1 < n {
				m |= masks[i+2]
			}
		}
		masks[i] = m
	}
	return masks
}

func (p *Pattern) initPathnameSubtreeIndex() {
	var comps [][]token
	start := 0
	for i, tok := range p.tokens {
		if tok.kind == tokLiteral && tok.ch == '/' {
			comps = append(comps, p.tokens[start:i])
			start = i + 1
		}
	}
	comps = append(comps, p.tokens[start:])
	p.comps = comps

	for s, comp := range comps {
		for _, tok := range comp {
			if tok.kind == tokStar && tok.matchSlash {
				if p.firstStarStar < 0 {
					p.firstStarStar = s
				}
				p.lastStarStar = s
				break
			}
		}
	}
	for s := range comps {
		if len(comps[s]) == 1 && comps[s][0].kind == tokStar && comps[s][0].trySkipSlash {
			p.leadingTrySkip++
		} else {
			break
		}
	}
}

func (p *Pattern) initDefaultSubtreeIndex() {
	for i, tok := range p.tokens {
		if tok.kind == tokStar && p.firstStar < 0 {
			p.firstStar = i
		}
		if i+1 < len(p.tokens) && isTokenForcedSlash(p.tokens[i]) && isTokenForcedSlash(p.tokens[i+1]) {
			p.hasConsecutiveForcedSlashes = true
		}
	}
	last := p.tokens[len(p.tokens)-1]
	if last.kind != tokStar && isTokenForcedSlash(last) {
		p.trailingForcedSlash = true
	}
}

// CanMatchInSubtree implements [pattern.SubtreeMatcher] using the token and
// component metadata precomputed during [Compile] without reparsing raw
// pattern bytes.
func (p *Pattern) CanMatchInSubtree(dirPrefix string) bool {
	if p == nil || p.unmatchable || len(p.tokens) == 0 {
		return false
	}
	if dirPrefix != "" && (!strings.HasSuffix(dirPrefix, "/") || strings.Contains(dirPrefix, "//")) {
		return true
	}
	if p.pathname {
		return p.canMatchInSubtreePathname(dirPrefix)
	}
	return p.canMatchInSubtreeDefault(dirPrefix)
}

func (p *Pattern) canMatchInSubtreePathname(dirPrefix string) bool {
	var dirParts []string
	if dirPrefix != "" {
		dirParts = strings.Split(dirPrefix[:len(dirPrefix)-1], "/")
	}
	m := len(dirParts)
	comps := p.comps
	k := len(comps) - 1

	if p.firstStarStar < 0 {
		if k < m {
			return false
		}
		for j := range m {
			if !tokensMatchComponent(comps[j], dirParts[j], p.caseFold) {
				return false
			}
		}
		for j := m; j <= k; j++ {
			if len(comps[j]) == 0 {
				return false
			}
		}
		return true
	}

	limit := min(m, p.firstStarStar)
	for j := range limit {
		if !tokensMatchComponent(comps[j], dirParts[j], p.caseFold) {
			return false
		}
	}
	for j := m; j < p.firstStarStar; j++ {
		if len(comps[j]) == 0 {
			return false
		}
	}
	for j := p.lastStarStar + 1; j <= k; j++ {
		if len(comps[j]) == 0 {
			if !(j < k && j <= p.leadingTrySkip && m >= 1 && dirParts[0] == "" && k-j >= m) {
				return false
			}
			for d := 1; d < m; d++ {
				if !tokensMatchComponent(comps[j+d], dirParts[d], p.caseFold) {
					return false
				}
			}
		}
	}
	return true
}

func (p *Pattern) canMatchInSubtreeDefault(dirPrefix string) bool {
	if p.hasConsecutiveForcedSlashes || p.trailingForcedSlash {
		return false
	}
	tokens := p.tokens
	if p.firstStar < 0 {
		if len(tokens) <= len(dirPrefix) {
			return false
		}
		for i := range len(dirPrefix) {
			if !singleTokenMatches(tokens[i], dirPrefix[i], false, p.caseFold) {
				return false
			}
		}
		return !isTokenForcedSlash(tokens[len(dirPrefix)])
	}

	limit := min(len(dirPrefix), p.firstStar)
	for i := range limit {
		if !singleTokenMatches(tokens[i], dirPrefix[i], false, p.caseFold) {
			return false
		}
	}
	if p.firstStar > len(dirPrefix) && isTokenForcedSlash(tokens[len(dirPrefix)]) {
		return false
	}
	return true
}

func isTokenForcedSlash(tok token) bool {
	if tok.kind == tokLiteral {
		return tok.ch == '/'
	}
	if tok.kind == tokClass {
		var slashOnly [4]uint64
		slashOnly['/'>>6] = uint64(1) << ('/' & 63)
		return tok.mask == slashOnly
	}
	return false
}

func singleTokenMatches(tok token, b byte, pathname, caseFold bool) bool {
	switch tok.kind {
	case tokLiteral:
		if caseFold && isASCIIUpper(b) {
			b = toASCIILower(b)
		}
		return b == tok.ch
	case tokQuestion:
		return !pathname || b != '/'
	case tokClass:
		return tok.mask[b>>6]&(uint64(1)<<(b&63)) != 0
	case tokStar:
		return !pathname || tok.matchSlash || b != '/'
	default:
		return false
	}
}

func tokensMatchComponent(comp []token, text string, caseFold bool) bool {
	ti, xi := 0, 0
	starTi, starXi := -1, 0
	for xi < len(text) {
		if ti < len(comp) && comp[ti].kind == tokStar {
			starTi = ti
			starXi = xi
			ti++
			continue
		}
		if ti < len(comp) && singleTokenMatches(comp[ti], text[xi], true, caseFold) {
			ti++
			xi++
			continue
		}
		if starTi >= 0 {
			starXi++
			xi = starXi
			ti = starTi + 1
			continue
		}
		return false
	}
	for ti < len(comp) && comp[ti].kind == tokStar {
		ti++
	}
	return ti == len(comp)
}

// Match reports whether subject matches the compiled pattern p in linear time
// O(|tokens| * |subject|).
func (p *Pattern) Match(subject string) bool {
	if p == nil || p.unmatchable {
		return false
	}
	if len(p.tokens) == 0 {
		return len(subject) == 0
	}
	if p.enterMasks != nil {
		return p.matchSmall(subject)
	}
	return p.matchLarge(subject)
}

// Match reports whether subject matches expr under opts.
func Match(expr, subject string, opts Options) bool {
	return Compile(expr, opts).Match(subject)
}

func (p *Pattern) matchSmall(subject string) bool {
	tokens := p.tokens
	enterMasks := p.enterMasks
	acceptBit := uint64(1) << uint(len(tokens))
	active := enterMasks[0]

	for i := 0; i < len(subject) && active != 0; i++ {
		b := subject[i]
		folded := b
		if p.caseFold && isASCIIUpper(folded) {
			folded = toASCIILower(folded)
		}
		var next uint64
		for states := active &^ acceptBit; states != 0; states &= states - 1 {
			ti := bits.TrailingZeros64(states)
			tok := &tokens[ti]
			switch tok.kind {
			case tokLiteral:
				if folded == tok.ch {
					next |= enterMasks[ti+1]
				}
			case tokQuestion:
				if !p.pathname || b != '/' {
					next |= enterMasks[ti+1]
				}
			case tokClass:
				if tok.mask[b>>6]&(uint64(1)<<(b&63)) != 0 {
					next |= enterMasks[ti+1]
				}
			case tokStar:
				if tok.matchSlash || b != '/' {
					// Stay in star state without re-triggering trySkipSlash,
					// and allow exiting to ti+1 on subsequent input.
					next |= (uint64(1) << uint(ti)) | enterMasks[ti+1]
				}
			}
		}
		active = next
	}
	return active&acceptBit != 0
}

func (p *Pattern) matchLarge(subject string) bool {
	tokens := p.tokens
	n := len(tokens)
	wordCount := (n + 64) / 64
	active := make([]uint64, wordCount)
	stay := make([]uint64, wordCount)
	enter := make([]uint64, wordCount)

	// closeEnter computes the forward epsilon closure over enter in O(|tokens|).
	closeEnter := func(set []uint64) {
		for idx := range n {
			if set[idx>>6]&(uint64(1)<<uint(idx&63)) == 0 {
				continue
			}
			if tokens[idx].kind == tokStar {
				next1 := idx + 1
				set[next1>>6] |= uint64(1) << uint(next1&63)
				if tokens[idx].trySkipSlash && idx+1 < n {
					next2 := idx + 2
					set[next2>>6] |= uint64(1) << uint(next2&63)
				}
			}
		}
	}

	active[0] = 1
	closeEnter(active)

	for i := range len(subject) {
		b := subject[i]
		folded := b
		if p.caseFold && isASCIIUpper(folded) {
			folded = toASCIILower(folded)
		}
		clear(stay)
		clear(enter)
		anyNext := false
		for wIdx, word := range active {
			for word != 0 {
				bit := bits.TrailingZeros64(word)
				word &= word - 1
				ti := wIdx*64 + bit
				if ti >= n {
					continue
				}
				tok := &tokens[ti]
				switch tok.kind {
				case tokLiteral:
					if folded == tok.ch {
						next1 := ti + 1
						enter[next1>>6] |= uint64(1) << uint(next1&63)
						anyNext = true
					}
				case tokQuestion:
					if !p.pathname || b != '/' {
						next1 := ti + 1
						enter[next1>>6] |= uint64(1) << uint(next1&63)
						anyNext = true
					}
				case tokClass:
					if tok.mask[b>>6]&(uint64(1)<<(b&63)) != 0 {
						next1 := ti + 1
						enter[next1>>6] |= uint64(1) << uint(next1&63)
						anyNext = true
					}
				case tokStar:
					if tok.matchSlash || b != '/' {
						stay[ti>>6] |= uint64(1) << uint(ti&63)
						next1 := ti + 1
						enter[next1>>6] |= uint64(1) << uint(next1&63)
						anyNext = true
					}
				}
			}
		}
		if !anyNext {
			return false
		}
		closeEnter(enter)
		for w := range wordCount {
			active[w] = stay[w] | enter[w]
		}
	}
	return active[n>>6]&(uint64(1)<<uint(n&63)) != 0
}

type bracketAtomKind uint8

const (
	atomByte bracketAtomKind = iota
	atomRange
	atomClass
)

type posixClass uint8

const (
	classAlnum posixClass = iota
	classAlpha
	classBlank
	classCntrl
	classDigit
	classGraph
	classLower
	classPrint
	classPunct
	classSpace
	classUpper
	classXdigit
)

type bracketAtom struct {
	kind  bracketAtomKind
	lo    byte
	hi    byte
	class posixClass
}

// parseBracketClass parses a bracket expression beginning right after '[' at
// expr[start:]. It returns the 256-bit byte membership mask, the index after
// the closing ']', and ok=true on well-formed expressions.
func parseBracketClass(expr string, start int, opts Options) ([4]uint64, int, bool) {
	var zero [4]uint64
	if start >= len(expr) {
		return zero, len(expr), false
	}

	pos := start
	negated := false
	if expr[pos] == '!' || expr[pos] == '^' {
		negated = true
		pos++
		if pos >= len(expr) {
			return zero, len(expr), false
		}
	}

	var atoms []bracketAtom
	firstMember := true
	hasRangeStart := false
	var rangeStart byte

	for pos < len(expr) {
		if !firstMember && expr[pos] == ']' {
			return buildBracketMask(atoms, negated, opts), pos + 1, true
		}
		firstMember = false

		// Range operator '-' when preceded by a single byte and followed by a member.
		if expr[pos] == '-' && hasRangeStart && pos+1 < len(expr) && expr[pos+1] != ']' {
			pos++
			hi := expr[pos]
			if hi == '\\' {
				pos++
				if pos >= len(expr) {
					return zero, len(expr), false
				}
				hi = expr[pos]
			}
			// Replace the previously appended single-byte atom so inverted ranges
			// (lo > hi) remain empty instead of matching lo.
			atoms[len(atoms)-1] = bracketAtom{kind: atomRange, lo: rangeStart, hi: hi}
			hasRangeStart = false
			pos++
			continue
		}

		// Backslash-escaped literal byte inside bracket expression.
		if expr[pos] == '\\' {
			pos++
			if pos >= len(expr) {
				return zero, len(expr), false
			}
			ch := expr[pos]
			atoms = append(atoms, bracketAtom{kind: atomByte, lo: ch})
			rangeStart = ch
			hasRangeStart = true
			pos++
			continue
		}

		// POSIX character class [:name:].
		if expr[pos] == '[' && pos+1 < len(expr) && expr[pos+1] == ':' {
			relEnd := strings.IndexByte(expr[pos+2:], ']')
			if relEnd < 0 {
				return zero, len(expr), false
			}
			closeIdx := pos + 2 + relEnd
			if closeIdx > pos+2 && expr[closeIdx-1] == ':' {
				cls, ok := parsePOSIXClassName(expr[pos+2 : closeIdx-1])
				if !ok {
					return zero, len(expr), false
				}
				atoms = append(atoms, bracketAtom{kind: atomClass, class: cls})
				hasRangeStart = false
				pos = closeIdx + 1
				continue
			}
			// No closing ":]" before ']'; treat '[' as an ordinary literal byte.
		}

		ch := expr[pos]
		atoms = append(atoms, bracketAtom{kind: atomByte, lo: ch})
		rangeStart = ch
		hasRangeStart = true
		pos++
	}

	return zero, len(expr), false
}

func buildBracketMask(atoms []bracketAtom, negated bool, opts Options) [4]uint64 {
	var mask [4]uint64
	for b := range 256 {
		raw := byte(b)
		if opts.Pathname && raw == '/' {
			continue
		}
		folded := raw
		if opts.CaseFold && isASCIIUpper(folded) {
			folded = toASCIILower(folded)
		}
		if bracketMatchesByte(atoms, folded, opts.CaseFold) != negated {
			mask[b>>6] |= uint64(1) << uint(b&63)
		}
	}
	return mask
}

func bracketMatchesByte(atoms []bracketAtom, b byte, caseFold bool) bool {
	for _, atom := range atoms {
		switch atom.kind {
		case atomByte:
			if b == atom.lo {
				return true
			}
		case atomRange:
			if b >= atom.lo && b <= atom.hi {
				return true
			}
			if caseFold && isASCIILower(b) {
				u := toASCIIUpper(b)
				if u >= atom.lo && u <= atom.hi {
					return true
				}
			}
		case atomClass:
			if inPOSIXClass(atom.class, b, caseFold) {
				return true
			}
		}
	}
	return false
}

func parsePOSIXClassName(name string) (posixClass, bool) {
	switch name {
	case "alnum":
		return classAlnum, true
	case "alpha":
		return classAlpha, true
	case "blank":
		return classBlank, true
	case "cntrl":
		return classCntrl, true
	case "digit":
		return classDigit, true
	case "graph":
		return classGraph, true
	case "lower":
		return classLower, true
	case "print":
		return classPrint, true
	case "punct":
		return classPunct, true
	case "space":
		return classSpace, true
	case "upper":
		return classUpper, true
	case "xdigit":
		return classXdigit, true
	default:
		return 0, false
	}
}

func inPOSIXClass(cls posixClass, c byte, caseFold bool) bool {
	switch cls {
	case classAlnum:
		return isASCIIAlpha(c) || isASCIIDigit(c)
	case classAlpha:
		return isASCIIAlpha(c)
	case classBlank:
		return c == ' ' || c == '\t'
	case classCntrl:
		return c < 0x20 || c == 0x7f
	case classDigit:
		return isASCIIDigit(c)
	case classGraph:
		return c >= 0x21 && c <= 0x7e
	case classLower:
		return isASCIILower(c)
	case classPrint:
		return c >= 0x20 && c <= 0x7e
	case classPunct:
		return isASCIIPrint(c) && !isASCIIAlpha(c) && !isASCIIDigit(c) && !isASCIISpace(c)
	case classSpace:
		return isASCIISpace(c)
	case classUpper:
		return isASCIIUpper(c) || (caseFold && isASCIILower(c))
	case classXdigit:
		return isASCIIDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	default:
		return false
	}
}

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }
func isASCIILower(c byte) bool { return c >= 'a' && c <= 'z' }
func isASCIIUpper(c byte) bool { return c >= 'A' && c <= 'Z' }
func isASCIIAlpha(c byte) bool { return isASCIILower(c) || isASCIIUpper(c) }
func isASCIIPrint(c byte) bool { return c >= 0x20 && c <= 0x7e }
func isASCIISpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
func toASCIILower(c byte) byte { return c + ('a' - 'A') }
func toASCIIUpper(c byte) byte { return c - ('a' - 'A') }
