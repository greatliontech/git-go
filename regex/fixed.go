package regex

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	fixedEngineName              = "fixed"
	malformedByteTokenBit uint32 = 1 << 31
)

type fixedCompiler struct{}

// NewFixedCompiler returns a [Compiler] for literal fixed-byte patterns
// ([DialectFixed]), supporting arbitrary bytes (including embedded NULs), full
// subject-interval slicing, C-locale ASCII case-insensitive matching, and
// C.UTF-8 single-codepoint uppercase case-insensitive matching.
func NewFixedCompiler() Compiler {
	return fixedCompiler{}
}

func (fixedCompiler) Compile(ctx context.Context, pattern string, opts CompileOptions) (Matcher, error) {
	if ctx == nil {
		panic("regex: nil context.Context in Compiler.Compile is misuse")
	}
	m, err := compileFixedValidated(pattern, opts)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m, nil
}

// CompileFixed compiles pattern as a literal byte substring matcher according
// to opts.
func CompileFixed(pattern string, opts CompileOptions) (Matcher, error) {
	return compileFixedValidated(pattern, opts)
}

func compileFixedValidated(pattern string, opts CompileOptions) (Matcher, error) {
	dialect := opts.Dialect
	if dialect == "" {
		dialect = DialectFixed
	}

	if err := opts.Limits.Validate(fixedEngineName, dialect, opts.Origin); err != nil {
		return nil, err
	}

	if opts.Dialect != "" && opts.Dialect != DialectFixed {
		return nil, &CapabilityUnavailableError{
			Capability: "dialect",
			Dialect:    opts.Dialect,
			Detail:     fmt.Sprintf("%s compiler does not support dialect %q", fixedEngineName, opts.Dialect),
		}
	}

	maxBytes := opts.Limits.MaxPatternBytes
	if maxBytes == 0 {
		maxBytes = defaultMaxPatternBytes
	}
	if int64(len(pattern)) > maxBytes {
		return nil, &PatternTooCostlyError{
			Engine:      fixedEngineName,
			Dialect:     dialect,
			Phase:       "compile",
			Limit:       "pattern_bytes",
			Bound:       maxBytes,
			Observed:    int64(len(pattern)),
			HasObserved: true,
			Origin:      opts.Origin,
		}
	}

	loc := EffectiveLocale(string(opts.Locale))
	switch loc {
	case LocaleC, "POSIX", LocaleUTF8, "UTF-8":
	default:
		return nil, &CapabilityUnavailableError{
			Capability: "locale",
			Dialect:    dialect,
			Detail:     fmt.Sprintf("unsupported fixed-matcher locale %q", opts.Locale),
		}
	}
	useUTF8 := opts.UTF8 || loc == LocaleUTF8 || loc == "UTF-8"

	if opts.CaseInsensitive {
		if useUTF8 {
			return &fixedMatcher{
				pattern:         pattern,
				utf8Tokens:      tokenizeUTF8Fold(pattern),
				caseInsensitive: true,
				utf8:            true,
				origin:          opts.Origin,
			}, nil
		}
		return &fixedMatcher{
			pattern:         asciiLowerString(pattern),
			caseInsensitive: true,
			origin:          opts.Origin,
		}, nil
	}

	return &fixedMatcher{
		pattern: pattern,
		utf8:    useUTF8,
		origin:  opts.Origin,
	}, nil
}

type fixedMatcher struct {
	pattern         string
	utf8Tokens      []uint32
	caseInsensitive bool
	utf8            bool
	origin          string
}

func (m *fixedMatcher) Capabilities() Capabilities {
	return Capabilities{
		Ranges:         true,
		Captures:       false,
		SubjectContext: true,
		UTF8:           m.utf8,
		ConcurrentSafe: true,
	}
}

func (m *fixedMatcher) Search(ctx context.Context, req Request) (Match, error) {
	if ctx == nil {
		panic("regex: nil context.Context in Matcher.Search is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Match{}, err
	}
	start, end, ok := req.Bounds()
	if !ok {
		iv := req.Interval.ValueOrZero()
		return Match{}, &EngineFailedError{
			Engine:  fixedEngineName,
			Dialect: DialectFixed,
			Origin:  m.origin,
			Detail:  fmt.Sprintf("invalid request interval [%d, %d] for subject length %d", iv.Start, iv.End, len(req.Subject)),
		}
	}

	sub := req.Subject[start:end]
	var idx, matchLen int
	switch {
	case len(m.pattern) == 0:
		idx, matchLen = 0, 0
	case !m.caseInsensitive:
		idx = strings.Index(sub, m.pattern)
		matchLen = len(m.pattern)
	case m.utf8:
		idx, matchLen = indexUTF8CaseFold(sub, m.utf8Tokens)
	default:
		idx = indexASCIICaseFold(sub, m.pattern)
		matchLen = len(m.pattern)
	}

	if err := ctx.Err(); err != nil {
		return Match{}, err
	}
	if idx < 0 {
		return Match{}, nil
	}
	whole := Span{
		Start:   start + idx,
		End:     start + idx + matchLen,
		Matched: true,
	}
	return Match{
		Matched: true,
		Range:   whole,
	}, nil
}

func nextUTF8FoldToken(s string) (uint32, int) {
	if s[0] < utf8.RuneSelf {
		b := s[0]
		if b >= 'a' && b <= 'z' {
			b -= 'a' - 'A'
		}
		return uint32(b), 1
	}
	r, w := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && w == 1 {
		return malformedByteTokenBit | uint32(s[0]), 1
	}
	return uint32(unicode.ToUpper(r)), w
}

func tokenizeUTF8Fold(s string) []uint32 {
	if len(s) == 0 {
		return nil
	}
	tokens := make([]uint32, 0, len(s))
	for pos := 0; pos < len(s); {
		tok, w := nextUTF8FoldToken(s[pos:])
		tokens = append(tokens, tok)
		pos += w
	}
	return tokens
}

// indexUTF8CaseFold returns the byte start offset and matched byte length of the
// first UTF-8 character-aligned occurrence in s whose single-codepoint
// uppercased tokens equal needleTokens (with malformed UTF-8 bytes treated as
// opaque single bytes distinct from valid codepoints), or (-1, 0) if absent.
func indexUTF8CaseFold(s string, needleTokens []uint32) (int, int) {
	if len(needleTokens) == 0 {
		return 0, 0
	}
	if len(s) == 0 {
		return -1, 0
	}
	first := needleTokens[0]
	for pos := 0; pos < len(s); {
		tok, w := nextUTF8FoldToken(s[pos:])
		if tok == first {
			cur := pos + w
			matched := true
			for j := 1; j < len(needleTokens); j++ {
				if cur >= len(s) {
					matched = false
					break
				}
				t2, w2 := nextUTF8FoldToken(s[cur:])
				if t2 != needleTokens[j] {
					matched = false
					break
				}
				cur += w2
			}
			if matched {
				return pos, cur - pos
			}
		}
		pos += w
	}
	return -1, 0
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func asciiLowerString(s string) string {
	hasUpper := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if !hasUpper {
		return s
	}
	buf := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		buf[i] = asciiLowerByte(s[i])
	}
	return string(buf)
}

// indexASCIICaseFold returns the byte index of the first occurrence in s whose
// ASCII-lowercased bytes equal lowerNeedle (which is already ASCII-lowercased),
// or -1 if absent. Non-ASCII bytes (including invalid UTF-8 and U+212A) are
// compared verbatim without Unicode case folding.
func indexASCIICaseFold(s, lowerNeedle string) int {
	n := len(lowerNeedle)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	first := lowerNeedle[0]
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		if asciiLowerByte(s[i]) != first {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			if asciiLowerByte(s[i+j]) != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}
