package revision

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
)

// PatternEngine selects the pattern grammar used to compile string patterns in
// [MessageFilter].
type PatternEngine uint8

const (
	// PatternBRE compiles POSIX Basic Regular Expressions (default).
	PatternBRE PatternEngine = iota
	// PatternERE compiles POSIX Extended Regular Expressions.
	PatternERE
	// PatternFixed matches literal fixed byte substrings.
	PatternFixed
	// PatternPCRE compiles Perl-compatible regular expressions.
	PatternPCRE
)

// Valid reports whether e is a recognized [PatternEngine].
func (e PatternEngine) Valid() bool {
	return e <= PatternPCRE
}

// String returns the human-readable name of e.
func (e PatternEngine) String() string {
	switch e {
	case PatternBRE:
		return "bre"
	case PatternERE:
		return "ere"
	case PatternFixed:
		return "fixed"
	case PatternPCRE:
		return "pcre"
	default:
		return fmt.Sprintf("PatternEngine(%d)", uint8(e))
	}
}

func (e PatternEngine) dialect() regex.Dialect {
	switch e {
	case PatternBRE:
		return regex.DialectBRE
	case PatternERE:
		return regex.DialectERE
	case PatternFixed:
		return regex.DialectFixed
	case PatternPCRE:
		return regex.DialectPerl
	default:
		return ""
	}
}

// MessagePredicate evaluates exact extracted commit field bytes without
// regular-expression syntax or compilation.
type MessagePredicate interface {
	MatchMessage(ctx context.Context, data []byte) (bool, error)
}

// MessagePredicateFunc adapts an ordinary function to [MessagePredicate].
type MessagePredicateFunc func(ctx context.Context, data []byte) (bool, error)

// MatchMessage implements [MessagePredicate].
func (f MessagePredicateFunc) MatchMessage(ctx context.Context, data []byte) (bool, error) {
	if f == nil {
		return true, nil
	}
	return f(ctx, data)
}

func hasMessagePredicate(p MessagePredicate) bool {
	if p == nil {
		return false
	}
	if fn, ok := p.(MessagePredicateFunc); ok && fn == nil {
		return false
	}
	return true
}

// EncodingConverter transcodes raw commit bytes from srcEncoding into
// dstEncoding when commit message re-encoding is active.
type EncodingConverter interface {
	ConvertEncoding(ctx context.Context, srcEncoding, dstEncoding string, data []byte) ([]byte, error)
}

// EncodingConverterFunc adapts an ordinary function to [EncodingConverter].
type EncodingConverterFunc func(ctx context.Context, srcEncoding, dstEncoding string, data []byte) ([]byte, error)

// ConvertEncoding implements [EncodingConverter].
func (f EncodingConverterFunc) ConvertEncoding(ctx context.Context, srcEncoding, dstEncoding string, data []byte) ([]byte, error) {
	if f == nil {
		return bytes.Clone(data), nil
	}
	return f(ctx, srcEncoding, dstEncoding, data)
}

func hasEncodingConverter(c EncodingConverter) bool {
	if c == nil {
		return false
	}
	if fn, ok := c.(EncodingConverterFunc); ok && fn == nil {
		return false
	}
	return true
}

// IdentityMapper rewrites an unfolded "Name <email> timestamp" header payload
// (such as via a mailmap) before author/committer header matching.
type IdentityMapper interface {
	MapIdentityHeader(ctx context.Context, identValue string) (string, error)
}

// IdentityMapperFunc adapts an ordinary function to [IdentityMapper].
type IdentityMapperFunc func(ctx context.Context, identValue string) (string, error)

// MapIdentityHeader implements [IdentityMapper].
func (f IdentityMapperFunc) MapIdentityHeader(ctx context.Context, identValue string) (string, error) {
	if f == nil {
		return identValue, nil
	}
	return f(ctx, identValue)
}

func hasIdentityMapper(m IdentityMapper) bool {
	if m == nil {
		return false
	}
	if fn, ok := m.(IdentityMapperFunc); ok && fn == nil {
		return false
	}
	return true
}

// NoteLookup supplies optional commit-note text (already in the target
// encoding) to append after a commit's message body during message filtering.
type NoteLookup interface {
	LookupCommitNote(ctx context.Context, commitID object.ID) ([]byte, bool, error)
}

// NoteLookupFunc adapts an ordinary function to [NoteLookup].
type NoteLookupFunc func(ctx context.Context, commitID object.ID) ([]byte, bool, error)

// LookupCommitNote implements [NoteLookup].
func (f NoteLookupFunc) LookupCommitNote(ctx context.Context, commitID object.ID) ([]byte, bool, error) {
	if f == nil {
		return nil, false, nil
	}
	return f(ctx, commitID)
}

func hasNoteLookup(n NoteLookup) bool {
	if n == nil {
		return false
	}
	if fn, ok := n.(NoteLookupFunc); ok && fn == nil {
		return false
	}
	return true
}

// MessageFilter configures commit header and message-body filtering on a
// commit walk.
type MessageFilter struct {
	Patterns          []string
	AuthorPatterns    []string
	CommitterPatterns []string
	ReflogPatterns    []string

	Engine        PatternEngine
	RegexCompiler regex.Compiler
	CaseFold      bool
	AllMatch      bool
	Invert        bool
	Locale        regex.Locale
	UTF8          bool

	TargetEncoding    string
	EncodingConverter EncodingConverter
	IdentityMapper    IdentityMapper
	NoteLookup        NoteLookup

	AuthorPredicate        MessagePredicate
	CommitterPredicate     MessagePredicate
	MessagePredicate       MessagePredicate
	ReflogMessagePredicate MessagePredicate
}

func (f *MessageFilter) hasReflogConstraint() bool {
	if f == nil {
		return false
	}
	return len(f.ReflogPatterns) > 0 || hasMessagePredicate(f.ReflogMessagePredicate)
}

func (f *MessageFilter) isActive() bool {
	if f == nil {
		return false
	}
	return len(f.Patterns) > 0 ||
		len(f.AuthorPatterns) > 0 ||
		len(f.CommitterPatterns) > 0 ||
		len(f.ReflogPatterns) > 0 ||
		hasMessagePredicate(f.AuthorPredicate) ||
		hasMessagePredicate(f.CommitterPredicate) ||
		hasMessagePredicate(f.MessagePredicate) ||
		hasMessagePredicate(f.ReflogMessagePredicate)
}

func canonicalEncodingKey(enc string) string {
	s := strings.TrimSpace(enc)
	if s == "" {
		return "utf8"
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "utf") {
		return "utf" + strings.TrimPrefix(lower[3:], "-")
	}
	return lower
}

func sameEncodingName(a, b string) bool {
	return canonicalEncodingKey(a) == canonicalEncodingKey(b)
}

func isUTF8Encoding(enc string) bool {
	return canonicalEncodingKey(enc) == "utf8"
}

type compiledMessageFilter struct {
	cfg *MessageFilter

	bodyMatchers      []regex.Matcher
	authorMatchers    []regex.Matcher
	committerMatchers []regex.Matcher
	reflogMatchers    []regex.Matcher

	targetEncoding string
	useReflog      bool
}

func compileMessageFilter(ctx context.Context, f *MessageFilter, isReflogWalk bool) (*compiledMessageFilter, error) {
	if f == nil || !f.isActive() {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	targetEnc := strings.TrimSpace(f.TargetEncoding)
	if targetEnc == "" {
		targetEnc = "UTF-8"
	}
	targetIsUTF8 := isUTF8Encoding(targetEnc)

	hasRegexPatterns := len(f.Patterns) > 0 ||
		len(f.AuthorPatterns) > 0 ||
		len(f.CommitterPatterns) > 0 ||
		len(f.ReflogPatterns) > 0

	var compiler regex.Compiler
	var compOpts regex.CompileOptions
	if hasRegexPatterns {
		if f.Engine == PatternFixed {
			compiler = regex.NewFixedCompiler()
			compOpts = regex.CompileOptions{
				Dialect:         regex.DialectFixed,
				CaseInsensitive: f.CaseFold,
				Newline:         true,
				UTF8:            false,
				Locale:          regex.LocaleC,
			}
		} else {
			dialect := f.Engine.dialect()
			if f.RegexCompiler == nil {
				return nil, &regex.CapabilityUnavailableError{
					Capability: "compiler",
					Dialect:    dialect,
					Detail:     "MessageFilter requires RegexCompiler for non-fixed pattern engines",
				}
			}
			if fn, ok := f.RegexCompiler.(regex.CompilerFunc); ok && fn == nil {
				return nil, &regex.CapabilityUnavailableError{
					Capability: "compiler",
					Dialect:    dialect,
					Detail:     "nil regex.CompilerFunc",
				}
			}
			compiler = f.RegexCompiler
			locale := regex.EffectiveLocale(string(f.Locale))
			utf8Mode := f.UTF8
			if !targetIsUTF8 {
				locale = regex.LocaleC
				utf8Mode = false
			}
			compOpts = regex.CompileOptions{
				Dialect:         dialect,
				CaseInsensitive: f.CaseFold,
				Newline:         true,
				UTF8:            utf8Mode,
				Locale:          locale,
			}
		}
	}

	compileSlice := func(origin string, pats []string) ([]regex.Matcher, error) {
		if len(pats) == 0 {
			return nil, nil
		}
		out := make([]regex.Matcher, len(pats))
		opts := compOpts
		opts.Origin = origin
		for i, pat := range pats {
			m, err := compiler.Compile(ctx, pat, opts)
			if err != nil {
				return nil, err
			}
			out[i] = m
		}
		return out, nil
	}

	bodyM, err := compileSlice("grep", f.Patterns)
	if err != nil {
		return nil, err
	}
	authM, err := compileSlice("author", f.AuthorPatterns)
	if err != nil {
		return nil, err
	}
	commM, err := compileSlice("committer", f.CommitterPatterns)
	if err != nil {
		return nil, err
	}
	reflogM, err := compileSlice("reflog", f.ReflogPatterns)
	if err != nil {
		return nil, err
	}

	return &compiledMessageFilter{
		cfg:               f,
		bodyMatchers:      bodyM,
		authorMatchers:    authM,
		committerMatchers: commM,
		reflogMatchers:    reflogM,
		targetEncoding:    targetEnc,
		useReflog:         isReflogWalk && f.hasReflogConstraint(),
	}, nil
}

func stripIdentityTimestamp(val []byte) []byte {
	if idx := bytes.LastIndexByte(val, '>'); idx >= 0 {
		return val[:idx+1]
	}
	return val
}

// replaceOrRemoveEncodingHeader updates or removes the "encoding " header line
// on a re-encoded raw commit payload (omitting it when dstEncoding is UTF-8).
func replaceOrRemoveEncodingHeader(raw []byte, dstEncoding string) []byte {
	headerPart, bodyPart, hasSep := bytes.Cut(raw, []byte("\n\n"))
	lines := bytes.Split(headerPart, []byte{'\n'})
	dstIsUTF8 := isUTF8Encoding(dstEncoding)
	var out bytes.Buffer
	out.Grow(len(raw) + 16)
	first := true
	for _, line := range lines {
		if bytes.HasPrefix(line, []byte("encoding ")) {
			if dstIsUTF8 {
				continue
			}
			line = append([]byte("encoding "), []byte(dstEncoding)...)
		}
		if !first {
			out.WriteByte('\n')
		}
		first = false
		out.Write(line)
	}
	if hasSep {
		out.WriteString("\n\n")
		out.Write(bodyPart)
	}
	return out.Bytes()
}

func extractCommitEncodingHeader(headerBytes []byte) string {
	for _, line := range bytes.Split(headerBytes, []byte{'\n'}) {
		if after, ok := bytes.CutPrefix(line, []byte("encoding ")); ok {
			return strings.TrimSpace(string(after))
		}
	}
	return ""
}

func rewriteMailmapHeaders(ctx context.Context, headerBytes []byte, mapper IdentityMapper) ([]byte, error) {
	lines := bytes.Split(headerBytes, []byte{'\n'})
	var out bytes.Buffer
	out.Grow(len(headerBytes))
	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		if rest, ok := bytes.CutPrefix(line, []byte("author ")); ok {
			mapped, err := mapper.MapIdentityHeader(ctx, string(rest))
			if err != nil {
				return nil, err
			}
			out.WriteString("author ")
			out.WriteString(mapped)
			continue
		}
		if rest, ok := bytes.CutPrefix(line, []byte("committer ")); ok {
			mapped, err := mapper.MapIdentityHeader(ctx, string(rest))
			if err != nil {
				return nil, err
			}
			out.WriteString("committer ")
			out.WriteString(mapped)
			continue
		}
		out.Write(line)
	}
	return out.Bytes(), nil
}

func splitBufferLines(b []byte) [][]byte {
	if len(b) == 0 {
		return nil
	}
	trimmed := bytes.TrimSuffix(b, []byte{'\n'})
	return bytes.Split(trimmed, []byte{'\n'})
}

func matchAnyLineMatcher(ctx context.Context, lines [][]byte, matchers []regex.Matcher) (bool, error) {
	for _, line := range lines {
		req := regex.NewRequest(string(line))
		for _, m := range matchers {
			res, err := m.Search(ctx, req)
			if err != nil {
				return false, err
			}
			if res.Matched {
				return true, nil
			}
		}
	}
	return false, nil
}

func (cm *compiledMessageFilter) matchesCommit(
	ctx context.Context,
	commit object.Commit,
	reflogInfo *ReflogWalkInfo,
) (bool, error) {
	if cm == nil {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	raw, err := object.ReadAll(ctx, commit)
	if err != nil {
		return false, err
	}

	headerBytes, _, _ := bytes.Cut(raw, []byte("\n\n"))
	srcEnc := extractCommitEncodingHeader(headerBytes)
	if srcEnc == "" {
		srcEnc = "UTF-8"
	}
	if !sameEncodingName(srcEnc, cm.targetEncoding) && hasEncodingConverter(cm.cfg.EncodingConverter) {
		converted, err := cm.cfg.EncodingConverter.ConvertEncoding(ctx, srcEnc, cm.targetEncoding, raw)
		if err != nil {
			return false, object.AttachSourceErrorID(commit.ID(), err)
		}
		raw = replaceOrRemoveEncodingHeader(converted, cm.targetEncoding)
	}

	if cm.useReflog && reflogInfo != nil {
		msg := strings.TrimSuffix(reflogInfo.Entry.Message, "\n")
		prefix := make([]byte, 0, len("reflog ")+len(msg)+1+len(raw))
		prefix = append(prefix, "reflog "...)
		prefix = append(prefix, msg...)
		prefix = append(prefix, '\n')
		prefix = append(prefix, raw...)
		raw = prefix
	}

	headerPart, bodyPart, hasSep := bytes.Cut(raw, []byte("\n\n"))
	if !hasSep {
		// Fallback when commit raw data ended right after headers with single LF.
		headerPart = bytes.TrimSuffix(raw, []byte{'\n'})
		bodyPart = nil
	}

	needHeaderMailmap := hasIdentityMapper(cm.cfg.IdentityMapper) &&
		(len(cm.authorMatchers) > 0 || len(cm.committerMatchers) > 0 ||
			hasMessagePredicate(cm.cfg.AuthorPredicate) || hasMessagePredicate(cm.cfg.CommitterPredicate))
	if needHeaderMailmap {
		rewritten, err := rewriteMailmapHeaders(ctx, headerPart, cm.cfg.IdentityMapper)
		if err != nil {
			return false, object.AttachSourceErrorID(commit.ID(), err)
		}
		headerPart = rewritten
	}

	if hasNoteLookup(cm.cfg.NoteLookup) {
		noteBytes, hasNote, err := cm.cfg.NoteLookup.LookupCommitNote(ctx, commit.ID())
		if err != nil {
			return false, object.AttachSourceErrorID(commit.ID(), err)
		}
		if hasNote && len(noteBytes) > 0 {
			combined := make([]byte, 0, len(bodyPart)+len(noteBytes)+1)
			combined = append(combined, bodyPart...)
			if len(combined) > 0 && combined[len(combined)-1] != '\n' {
				combined = append(combined, '\n')
			}
			combined = append(combined, noteBytes...)
			bodyPart = combined
		}
	}

	// Extract per-field header values from headerPart.
	var (
		authorVals    [][]byte
		committerVals [][]byte
		reflogVals    [][]byte
	)
	for _, hline := range splitBufferLines(headerPart) {
		if rest, ok := bytes.CutPrefix(hline, []byte("author ")); ok {
			authorVals = append(authorVals, stripIdentityTimestamp(rest))
		} else if rest, ok := bytes.CutPrefix(hline, []byte("committer ")); ok {
			committerVals = append(committerVals, stripIdentityTimestamp(rest))
		} else if rest, ok := bytes.CutPrefix(hline, []byte("reflog ")); ok {
			reflogVals = append(reflogVals, rest)
		}
	}

	// 1. Author patterns & predicate (header patterns are NEVER inverted by Invert).
	if len(cm.authorMatchers) > 0 {
		ok, err := matchAnyLineMatcher(ctx, authorVals, cm.authorMatchers)
		if err != nil {
			return false, object.AttachSourceErrorID(commit.ID(), err)
		}
		if !ok {
			return false, nil
		}
	}
	if hasMessagePredicate(cm.cfg.AuthorPredicate) {
		matched := false
		for _, val := range authorVals {
			ok, err := cm.cfg.AuthorPredicate.MatchMessage(ctx, bytes.Clone(val))
			if err != nil {
				return false, object.AttachSourceErrorID(commit.ID(), err)
			}
			if ok {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}

	// 2. Committer patterns & predicate.
	if len(cm.committerMatchers) > 0 {
		ok, err := matchAnyLineMatcher(ctx, committerVals, cm.committerMatchers)
		if err != nil {
			return false, object.AttachSourceErrorID(commit.ID(), err)
		}
		if !ok {
			return false, nil
		}
	}
	if hasMessagePredicate(cm.cfg.CommitterPredicate) {
		matched := false
		for _, val := range committerVals {
			ok, err := cm.cfg.CommitterPredicate.MatchMessage(ctx, bytes.Clone(val))
			if err != nil {
				return false, object.AttachSourceErrorID(commit.ID(), err)
			}
			if ok {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}

	// 3. Reflog-message patterns & predicate.
	if len(cm.reflogMatchers) > 0 {
		ok, err := matchAnyLineMatcher(ctx, reflogVals, cm.reflogMatchers)
		if err != nil {
			return false, object.AttachSourceErrorID(commit.ID(), err)
		}
		if !ok {
			return false, nil
		}
	}
	if hasMessagePredicate(cm.cfg.ReflogMessagePredicate) {
		matched := false
		for _, val := range reflogVals {
			ok, err := cm.cfg.ReflogMessagePredicate.MatchMessage(ctx, bytes.Clone(val))
			if err != nil {
				return false, object.AttachSourceErrorID(commit.ID(), err)
			}
			if ok {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}

	// 4. Body message patterns & predicate.
	hasBodyPatterns := len(cm.bodyMatchers) > 0
	hasBodyPred := hasMessagePredicate(cm.cfg.MessagePredicate)
	if !hasBodyPatterns && !hasBodyPred {
		return true, nil
	}

	if hasBodyPatterns {
		bodyLines := splitBufferLines(bodyPart)
		if cm.cfg.Invert {
			// Under inversion, pass iff NO line matches ANY body pattern.
			anyHit, err := matchAnyLineMatcher(ctx, bodyLines, cm.bodyMatchers)
			if err != nil {
				return false, object.AttachSourceErrorID(commit.ID(), err)
			}
			if anyHit {
				return false, nil
			}
		} else if cm.cfg.AllMatch {
			// Under all-match, EVERY body pattern must match at least one line.
			for _, m := range cm.bodyMatchers {
				ok, err := matchAnyLineMatcher(ctx, bodyLines, []regex.Matcher{m})
				if err != nil {
					return false, object.AttachSourceErrorID(commit.ID(), err)
				}
				if !ok {
					return false, nil
				}
			}
		} else {
			anyHit, err := matchAnyLineMatcher(ctx, bodyLines, cm.bodyMatchers)
			if err != nil {
				return false, object.AttachSourceErrorID(commit.ID(), err)
			}
			if !anyHit {
				return false, nil
			}
		}
	}

	if hasBodyPred {
		ok, err := cm.cfg.MessagePredicate.MatchMessage(ctx, bytes.Clone(bodyPart))
		if err != nil {
			return false, object.AttachSourceErrorID(commit.ID(), err)
		}
		if cm.cfg.Invert {
			if ok {
				return false, nil
			}
		} else if !ok {
			return false, nil
		}
	}

	return true, nil
}
