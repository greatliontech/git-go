package blame

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/regex"
)

// LineRange is a zero-based half-open line interval [Start, End).
type LineRange struct {
	Start int
	End   int
}

// Count returns the number of lines in r (End - Start).
func (r LineRange) Count() int {
	return r.End - r.Start
}

// AnchorKind classifies the starting endpoint or function selector of a
// [RangeSpec].
type AnchorKind uint8

const (
	// AnchorOmitted selects the beginning of the file (line 1).
	AnchorOmitted AnchorKind = iota
	// AnchorLine selects an explicit 1-based line number.
	AnchorLine
	// AnchorRegex selects the first line matching a POSIX BRE pattern from the
	// current anchor (or from line 1 when ResetAnchor is true).
	AnchorRegex
	// AnchorFuncname selects the extent of the first function whose header line
	// matches a POSIX BRE pattern from the current anchor (or from line 1 when
	// ResetAnchor is true).
	AnchorFuncname
)

// Valid reports whether k is a recognized [AnchorKind].
func (k AnchorKind) Valid() bool {
	return k <= AnchorFuncname
}

// String returns the human-readable name of k.
func (k AnchorKind) String() string {
	switch k {
	case AnchorOmitted:
		return "omitted"
	case AnchorLine:
		return "line"
	case AnchorRegex:
		return "regex"
	case AnchorFuncname:
		return "funcname"
	default:
		return fmt.Sprintf("AnchorKind(%d)", uint8(k))
	}
}

// EndKind classifies the ending endpoint of a non-funcname [RangeSpec].
type EndKind uint8

const (
	// EndOmitted extends the range through the end of the file.
	EndOmitted EndKind = iota
	// EndLine selects an explicit 1-based ending line number.
	EndLine
	// EndRegex selects the first line after the start line matching a POSIX BRE
	// pattern.
	EndRegex
	// EndOffset selects a non-zero signed line-count offset relative to the
	// start line (+N for N lines forward, -N for N lines ending at start).
	EndOffset
)

// Valid reports whether k is a recognized [EndKind].
func (k EndKind) Valid() bool {
	return k <= EndOffset
}

// String returns the human-readable name of k.
func (k EndKind) String() string {
	switch k {
	case EndOmitted:
		return "omitted"
	case EndLine:
		return "line"
	case EndRegex:
		return "regex"
	case EndOffset:
		return "offset"
	default:
		return fmt.Sprintf("EndKind(%d)", uint8(k))
	}
}

// RangeSpec describes one typed line-range selector before content resolution.
type RangeSpec struct {
	StartKind    AnchorKind
	StartLine    int
	StartPattern string
	ResetAnchor  bool

	EndKind    EndKind
	EndLine    int
	EndPattern string
	EndOffset  int
}

// ValidateRangeSpec checks structural invariants of spec that do not depend on
// file content.
func ValidateRangeSpec(spec RangeSpec) error {
	if !spec.StartKind.Valid() {
		return &InvalidOptionsError{
			Option: "Ranges.StartKind",
			Value:  spec.StartKind.String(),
			Reason: "unknown range start anchor kind",
		}
	}
	if !spec.EndKind.Valid() {
		return &InvalidOptionsError{
			Option: "Ranges.EndKind",
			Value:  spec.EndKind.String(),
			Reason: "unknown range end selector kind",
		}
	}
	if spec.ResetAnchor && spec.StartKind != AnchorRegex && spec.StartKind != AnchorFuncname {
		return &InvalidOptionsError{
			Option: "Ranges.ResetAnchor",
			Reason: "ResetAnchor is only valid with regex or funcname start anchors",
		}
	}
	if spec.StartLine != 0 && spec.StartKind != AnchorLine {
		return &InvalidOptionsError{
			Option: "Ranges.StartLine",
			Value:  strconv.Itoa(spec.StartLine),
			Reason: "StartLine is only valid with AnchorLine",
		}
	}
	if spec.StartPattern != "" && spec.StartKind != AnchorRegex && spec.StartKind != AnchorFuncname {
		return &InvalidOptionsError{
			Option: "Ranges.StartPattern",
			Value:  spec.StartPattern,
			Reason: "StartPattern is only valid with AnchorRegex or AnchorFuncname",
		}
	}

	switch spec.StartKind {
	case AnchorOmitted:
	case AnchorLine:
		if spec.StartLine <= 0 {
			return &InvalidOptionsError{
				Option: "Ranges.StartLine",
				Value:  strconv.Itoa(spec.StartLine),
				Reason: "start line number must be positive",
			}
		}
	case AnchorRegex:
	case AnchorFuncname:
		if spec.StartPattern == "" {
			return &InvalidOptionsError{
				Option: "Ranges.StartPattern",
				Reason: "function-name selector pattern must not be empty",
			}
		}
		if spec.EndKind != EndOmitted {
			return &InvalidOptionsError{
				Option: "Ranges.EndKind",
				Value:  spec.EndKind.String(),
				Reason: "function-name selector cannot be combined with an explicit end selector",
			}
		}
	}

	if spec.EndLine != 0 && spec.EndKind != EndLine {
		return &InvalidOptionsError{
			Option: "Ranges.EndLine",
			Value:  strconv.Itoa(spec.EndLine),
			Reason: "EndLine is only valid with EndLine",
		}
	}
	if spec.EndPattern != "" && spec.EndKind != EndRegex {
		return &InvalidOptionsError{
			Option: "Ranges.EndPattern",
			Value:  spec.EndPattern,
			Reason: "EndPattern is only valid with EndRegex",
		}
	}
	if spec.EndOffset != 0 && spec.EndKind != EndOffset {
		return &InvalidOptionsError{
			Option: "Ranges.EndOffset",
			Value:  strconv.Itoa(spec.EndOffset),
			Reason: "EndOffset is only valid with EndOffset",
		}
	}

	switch spec.EndKind {
	case EndOmitted:
	case EndLine:
		if spec.EndLine <= 0 {
			return &InvalidOptionsError{
				Option: "Ranges.EndLine",
				Value:  strconv.Itoa(spec.EndLine),
				Reason: "end line number must be positive",
			}
		}
	case EndRegex:
	case EndOffset:
		if spec.EndOffset == 0 {
			return &InvalidOptionsError{
				Option: "Ranges.EndOffset",
				Value:  "0",
				Reason: "empty range offset",
			}
		}
	}
	return nil
}

// ParseRangeSpec parses a single textual line-range selector expression into a
// typed [RangeSpec].
func ParseRangeSpec(raw string) (RangeSpec, error) {
	if strings.HasPrefix(raw, ":") || strings.HasPrefix(raw, "^:") {
		reset := false
		rest := raw
		if strings.HasPrefix(rest, "^:") {
			reset = true
			rest = rest[1:]
		}
		i := 1
		for i < len(rest) && rest[i] != ':' {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
			}
			i++
		}
		if i == 1 {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "empty function-name selector pattern",
			}
		}
		if i < len(rest) {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "unexpected trailing delimiter in function-name selector",
			}
		}
		spec := RangeSpec{
			StartKind:    AnchorFuncname,
			StartPattern: rest[1:i],
			ResetAnchor:  reset,
		}
		if err := ValidateRangeSpec(spec); err != nil {
			return RangeSpec{}, err
		}
		return spec, nil
	}

	var spec RangeSpec
	pos := 0

	if num, nextPos, ok, err := parseLeadingSignedInt(raw, pos); err != nil {
		return RangeSpec{}, &InvalidOptionsError{
			Option: "Ranges",
			Value:  raw,
			Reason: "invalid start line number",
			Cause:  err,
		}
	} else if ok {
		if num <= 0 {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: fmt.Sprintf("invalid line number: %d", num),
			}
		}
		spec.StartKind = AnchorLine
		spec.StartLine = num
		pos = nextPos
	} else {
		reset := false
		if pos < len(raw) && raw[pos] == '^' {
			reset = true
			pos++
			if pos >= len(raw) || raw[pos] != '/' {
				return RangeSpec{}, &InvalidOptionsError{
					Option: "Ranges",
					Value:  raw,
					Reason: "expected '/pattern/' after '^' anchor reset",
				}
			}
		}
		if pos < len(raw) && raw[pos] == '/' {
			pat, nextPos, ok := scanSlashRegex(raw, pos)
			if !ok {
				return RangeSpec{}, &InvalidOptionsError{
					Option: "Ranges",
					Value:  raw,
					Reason: "unterminated regular expression in start selector",
				}
			}
			spec.StartKind = AnchorRegex
			spec.StartPattern = pat
			spec.ResetAnchor = reset
			pos = nextPos
		} else if pos == len(raw) || raw[pos] == ',' {
			spec.StartKind = AnchorOmitted
		} else {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "invalid range start selector",
			}
		}
	}

	if pos == len(raw) {
		spec.EndKind = EndOmitted
		if err := ValidateRangeSpec(spec); err != nil {
			return RangeSpec{}, err
		}
		return spec, nil
	}
	if raw[pos] != ',' {
		return RangeSpec{}, &InvalidOptionsError{
			Option: "Ranges",
			Value:  raw,
			Reason: "unexpected characters after range start selector",
		}
	}
	pos++ // consume ','

	if pos == len(raw) {
		spec.EndKind = EndOmitted
		if err := ValidateRangeSpec(spec); err != nil {
			return RangeSpec{}, err
		}
		return spec, nil
	}

	if raw[pos] == '+' || raw[pos] == '-' {
		sign := 1
		if raw[pos] == '-' {
			sign = -1
		}
		mag, nextPos, ok, err := parseLeadingUnsignedInt(raw, pos+1)
		if err != nil {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "invalid relative range offset",
				Cause:  err,
			}
		}
		if !ok || nextPos != len(raw) {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "invalid range end selector",
			}
		}
		if mag == 0 {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "empty range offset",
			}
		}
		spec.EndKind = EndOffset
		spec.EndOffset = sign * mag
	} else if isASCIIDigit(raw[pos]) {
		num, nextPos, ok, err := parseLeadingUnsignedInt(raw, pos)
		if err != nil {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "invalid end line number",
				Cause:  err,
			}
		}
		if !ok || nextPos != len(raw) {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "unexpected characters after end line number",
			}
		}
		if num <= 0 {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: fmt.Sprintf("invalid line number: %d", num),
			}
		}
		spec.EndKind = EndLine
		spec.EndLine = num
	} else if raw[pos] == '/' {
		pat, nextPos, ok := scanSlashRegex(raw, pos)
		if !ok || nextPos != len(raw) {
			return RangeSpec{}, &InvalidOptionsError{
				Option: "Ranges",
				Value:  raw,
				Reason: "invalid or unterminated regular expression in end selector",
			}
		}
		spec.EndKind = EndRegex
		spec.EndPattern = pat
	} else {
		return RangeSpec{}, &InvalidOptionsError{
			Option: "Ranges",
			Value:  raw,
			Reason: "invalid range end selector",
		}
	}

	if err := ValidateRangeSpec(spec); err != nil {
		return RangeSpec{}, err
	}
	return spec, nil
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func parseLeadingSignedInt(s string, pos int) (val int, nextPos int, ok bool, err error) {
	if pos >= len(s) {
		return 0, pos, false, nil
	}
	p := pos
	if s[p] == '+' || s[p] == '-' {
		p++
	}
	if p >= len(s) || !isASCIIDigit(s[p]) {
		return 0, pos, false, nil
	}
	for p < len(s) && isASCIIDigit(s[p]) {
		p++
	}
	n, convErr := strconv.Atoi(s[pos:p])
	if convErr != nil {
		return 0, pos, false, convErr
	}
	return n, p, true, nil
}

func parseLeadingUnsignedInt(s string, pos int) (val int, nextPos int, ok bool, err error) {
	if pos >= len(s) || !isASCIIDigit(s[pos]) {
		return 0, pos, false, nil
	}
	p := pos
	for p < len(s) && isASCIIDigit(s[p]) {
		p++
	}
	n, convErr := strconv.Atoi(s[pos:p])
	if convErr != nil {
		return 0, pos, false, convErr
	}
	return n, p, true, nil
}

func scanSlashRegex(s string, pos int) (pattern string, nextPos int, ok bool) {
	if pos >= len(s) || s[pos] != '/' {
		return "", pos, false
	}
	j := pos + 1
	for j < len(s) && s[j] != '/' {
		if s[j] == '\\' {
			j++
			if j >= len(s) {
				return "", pos, false
			}
		}
		j++
	}
	if j >= len(s) || s[j] != '/' {
		return "", pos, false
	}
	return s[pos+1 : j], j + 1, true
}

// RangeResolveOptions configures regular-expression compilation, dialect,
// locale, and function-heading recognition for [ResolveRanges].
type RangeResolveOptions struct {
	Compiler regex.Compiler
	Dialect  regex.Dialect
	Locale   regex.Locale
	Funcname lines.FuncnameFinder
}

// DefaultRangeResolveOptions returns [RangeResolveOptions] with standard
// defaults (POSIX BRE dialect and C locale).
func DefaultRangeResolveOptions() RangeResolveOptions {
	return RangeResolveOptions{
		Dialect: regex.DialectBRE,
		Locale:  regex.LocaleC,
	}
}

// ResolveRanges resolves specs sequentially against contentBytes into sorted,
// merged, non-overlapping zero-based [LineRange] intervals. When specs is empty,
// empty content yields nil and non-empty content selects [0, totalLines).
func ResolveRanges(ctx context.Context, contentBytes []byte, specs []RangeSpec, opts RangeResolveOptions) ([]LineRange, error) {
	assertContext(ctx)

	if fn, ok := opts.Compiler.(regex.CompilerFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{
			Option: "Compiler",
			Reason: "nil CompilerFunc",
		}
	}
	if fn, ok := opts.Funcname.(lines.FuncnameFinderFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{
			Option: "Funcname",
			Reason: "nil FuncnameFinderFunc",
		}
	}
	dialect := opts.Dialect
	if dialect == "" {
		dialect = regex.DialectBRE
	} else {
		switch dialect {
		case regex.DialectBRE, regex.DialectERE, regex.DialectPerl, regex.DialectGo, regex.DialectFixed:
		default:
			return nil, &InvalidOptionsError{
				Option: "Dialect",
				Value:  string(opts.Dialect),
				Reason: "unknown regex dialect",
			}
		}
	}

	needsCompiler := false
	for _, spec := range specs {
		if err := ValidateRangeSpec(spec); err != nil {
			return nil, err
		}
		if spec.StartKind == AnchorRegex || spec.StartKind == AnchorFuncname || spec.EndKind == EndRegex {
			needsCompiler = true
		}
	}
	if needsCompiler && opts.Compiler == nil {
		return nil, &InvalidOptionsError{
			Option: "RegexCompiler",
			Reason: "regex compiler is required for regex or funcname range selectors",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	fileLines := lines.SplitLines(contentBytes)
	totalLines := len(fileLines)
	if len(specs) == 0 {
		if totalLines == 0 {
			return nil, nil
		}
		return []LineRange{{Start: 0, End: totalLines}}, nil
	}

	lineStarts := computeLineStartsFromLines(fileLines, len(contentBytes))
	contentStr := string(contentBytes)
	nthLineOffset := func(lno0 int) int {
		if lno0 <= 0 {
			return 0
		}
		if lno0 >= len(lineStarts) {
			return len(contentStr)
		}
		return lineStarts[lno0]
	}

	locale := regex.EffectiveLocale(string(opts.Locale))
	finder := opts.Funcname
	if finder == nil {
		finder = lines.DefaultFuncnameFinder()
	}

	anchor := 1
	resolved := make([]LineRange, 0, len(specs))

	for _, spec := range specs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		effAnchor := anchor
		if effAnchor < 1 {
			effAnchor = 1
		}
		if effAnchor > totalLines {
			effAnchor = totalLines + 1
		}

		var begin1, end1 int
		if spec.StartKind == AnchorFuncname {
			searchAnchor := effAnchor
			if spec.ResetAnchor {
				searchAnchor = 1
			}
			matcher, err := compileRangeRegex(ctx, opts.Compiler, dialect, spec.StartPattern, locale, "range_funcname")
			if err != nil {
				return nil, err
			}

			pos := nthLineOffset(searchAnchor - 1)
			matchedBol := -1
			for pos < len(contentStr) {
				req := regex.NewRequest(contentStr[pos:])
				match, err := matcher.Search(ctx, req)
				if err != nil {
					if isContextErr(ctx, err) {
						return nil, ctx.Err()
					}
					return nil, err
				}
				if err := regex.ValidateMatch(req, matcher.Capabilities(), match); err != nil {
					return nil, err
				}
				if !match.Matched {
					break
				}
				bol := pos + match.Range.Start
				for bol > pos {
					bol--
					if contentStr[bol] == '\n' {
						break
					}
				}
				if bol < len(contentStr) && contentStr[bol] == '\n' {
					bol++
				}
				eol := pos + match.Range.End
				for eol < len(contentStr) && contentStr[eol] != '\n' {
					eol++
				}
				if eol < len(contentStr) && contentStr[eol] == '\n' {
					eol++
				}
				_, isFunc, err := finder.FindFuncname(ctx, contentStr[bol:eol])
				if err != nil {
					return nil, err
				}
				if isFunc {
					matchedBol = bol
					break
				}
				pos = eol
			}
			if matchedBol < 0 {
				return nil, &InvalidOptionsError{
					Option: "Ranges",
					Value:  spec.StartPattern,
					Reason: fmt.Sprintf("no function matching %q starting at line %d", spec.StartPattern, searchAnchor),
				}
			}

			begin0 := 0
			for begin0 < totalLines && matchedBol > nthLineOffset(begin0) {
				begin0++
			}
			if begin0 >= totalLines {
				return nil, &InvalidOptionsError{
					Option: "Ranges",
					Value:  spec.StartPattern,
					Reason: fmt.Sprintf("function pattern %q matched at end of file", spec.StartPattern),
				}
			}

			end0 := begin0 + 1
			for end0 < totalLines {
				_, isFunc, err := finder.FindFuncname(ctx, fileLines[end0].Raw)
				if err != nil {
					return nil, err
				}
				if isFunc {
					break
				}
				end0++
			}
			begin1 = begin0 + 1
			end1 = end0
		} else {
			switch spec.StartKind {
			case AnchorOmitted:
				begin1 = 0
			case AnchorLine:
				begin1 = spec.StartLine
			case AnchorRegex:
				searchAnchor := effAnchor
				if spec.ResetAnchor {
					searchAnchor = 1
				}
				line1, err := resolveRegexAnchorLine(ctx, opts.Compiler, dialect, spec.StartPattern, locale, contentStr, nthLineOffset, totalLines, searchAnchor)
				if err != nil {
					return nil, err
				}
				begin1 = line1
			}

			endBase := begin1 + 1
			switch spec.EndKind {
			case EndOmitted:
				end1 = 0
			case EndLine:
				end1 = spec.EndLine
			case EndOffset:
				if spec.EndOffset > 0 {
					end1 = endBase + spec.EndOffset - 2
				} else {
					v := endBase + spec.EndOffset
					if v > 0 {
						end1 = v
					} else {
						end1 = 1
					}
				}
			case EndRegex:
				line1, err := resolveRegexAnchorLine(ctx, opts.Compiler, dialect, spec.EndPattern, locale, contentStr, nthLineOffset, totalLines, endBase)
				if err != nil {
					return nil, err
				}
				end1 = line1
			}

			if begin1 > 0 && end1 > 0 && end1 < begin1 {
				begin1, end1 = end1, begin1
			}
		}

		if (totalLines == 0 && (begin1 != 0 || end1 != 0)) || totalLines < begin1 {
			return nil, &InvalidOptionsError{
				Option: "Ranges",
				Reason: fmt.Sprintf("file has only %d lines", totalLines),
			}
		}
		if begin1 < 1 {
			begin1 = 1
		}
		if end1 < 1 || totalLines < end1 {
			end1 = totalLines
		}
		resolved = append(resolved, LineRange{Start: begin1 - 1, End: end1})
		anchor = end1 + 1
	}

	return sortAndMergeRanges(resolved), nil
}

func compileRangeRegex(ctx context.Context, compiler regex.Compiler, dialect regex.Dialect, pattern string, locale regex.Locale, origin string) (regex.Matcher, error) {
	m, err := compiler.Compile(ctx, pattern, regex.CompileOptions{
		Dialect: dialect,
		Newline: true,
		Locale:  locale,
		Origin:  origin,
	})
	if err != nil {
		if isContextErr(ctx, err) {
			return nil, ctx.Err()
		}
		if errors.Is(err, regex.ErrPatternTooCostly) || errors.Is(err, regex.ErrEngineFailed) || errors.Is(err, regex.ErrCapabilityUnavailable) {
			return nil, err
		}
		return nil, &InvalidOptionsError{
			Option: "Ranges",
			Value:  pattern,
			Reason: "invalid regular expression in range selector",
			Cause:  err,
		}
	}
	if m == nil {
		return nil, &regex.CapabilityUnavailableError{
			Capability: "matcher",
			Dialect:    dialect,
			Detail:     "compiler returned nil matcher",
		}
	}
	if !m.Capabilities().Ranges {
		return nil, &regex.CapabilityUnavailableError{
			Capability: "ranges",
			Dialect:    dialect,
			Detail:     "matcher does not report match byte ranges",
		}
	}
	return m, nil
}

func resolveRegexAnchorLine(
	ctx context.Context,
	compiler regex.Compiler,
	dialect regex.Dialect,
	pattern string,
	locale regex.Locale,
	contentStr string,
	nthLineOffset func(int) int,
	totalLines int,
	startLine1 int,
) (int, error) {
	matcher, err := compileRangeRegex(ctx, compiler, dialect, pattern, locale, "range_regex")
	if err != nil {
		return 0, err
	}
	b0 := startLine1 - 1
	subStart := nthLineOffset(b0)
	req := regex.NewRequest(contentStr[subStart:])
	match, err := matcher.Search(ctx, req)
	if err != nil {
		if isContextErr(ctx, err) {
			return 0, ctx.Err()
		}
		return 0, err
	}
	if err := regex.ValidateMatch(req, matcher.Capabilities(), match); err != nil {
		return 0, err
	}
	if !match.Matched {
		return 0, &InvalidOptionsError{
			Option: "Ranges",
			Value:  pattern,
			Reason: fmt.Sprintf("no match for %q starting at line %d", pattern, b0+1),
		}
	}

	cp := subStart + match.Range.Start
	lineOff := subStart
	for {
		wasLess := b0 < totalLines
		b0++
		if !wasLess {
			break
		}
		nlineOff := nthLineOffset(b0)
		if lineOff <= cp && cp < nlineOff {
			break
		}
		lineOff = nlineOff
	}
	return b0, nil
}

func sortAndMergeRanges(in []LineRange) []LineRange {
	if len(in) == 0 {
		return nil
	}
	sorted := slices.Clone(in)
	slices.SortFunc(sorted, func(a, b LineRange) int {
		if c := cmp.Compare(a.Start, b.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.End, b.End)
	})

	out := make([]LineRange, 0, len(sorted))
	for _, r := range sorted {
		if r.Start >= r.End {
			continue
		}
		if len(out) > 0 && r.Start <= out[len(out)-1].End {
			if out[len(out)-1].End < r.End {
				out[len(out)-1].End = r.End
			}
		} else {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func computeLineStartsFromLines(fileLines []lines.Line, totalBytes int) []int {
	starts := make([]int, len(fileLines)+1)
	off := 0
	for i, l := range fileLines {
		starts[i] = off
		off += len(l.Raw)
	}
	starts[len(fileLines)] = totalBytes
	return starts
}

func computeLineStarts(data []byte) []int {
	if len(data) == 0 {
		return []int{0}
	}
	fileLines := lines.SplitLines(data)
	return computeLineStartsFromLines(fileLines, len(data))
}

func isContextErr(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(ctx.Err() != nil && errors.Is(err, ctx.Err()))
}
