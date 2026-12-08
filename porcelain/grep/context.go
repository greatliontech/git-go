package grep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
)

// LineKind classifies a record in [FileResult.Lines].
type LineKind uint8

const (
	// LineMatch is a selected matching line.
	LineMatch LineKind = iota + 1
	// LineContext is an ordinary surrounding context or function-body line.
	LineContext
	// LineFunctionHeading is an attached preceding function-heading line.
	LineFunctionHeading
)

// String returns the canonical name of k.
func (k LineKind) String() string {
	switch k {
	case LineMatch:
		return "match"
	case LineContext:
		return "context"
	case LineFunctionHeading:
		return "function-heading"
	default:
		return "unknown"
	}
}

// SourceLine is a 1-based LF-delimited line split from raw or text-converted
// file bytes.
type SourceLine struct {
	Number     int
	Text       string
	Bytes      []byte
	HasFinalLF bool
}

// SplitLines splits data at LF ('\n') without including LF in line bytes,
// retaining CR and all other bytes, numbering lines from 1, treating a
// non-empty unterminated suffix as the final line, and creating no extra line
// after a final LF or for empty content.
func SplitLines(data []byte) []SourceLine {
	if len(data) == 0 {
		return nil
	}
	nLines := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		nLines++
	}
	out := make([]SourceLine, 0, nLines)
	pos := 0
	lineNo := 1
	for pos < len(data) {
		rel := bytes.IndexByte(data[pos:], '\n')
		if rel < 0 {
			raw := slices.Clone(data[pos:])
			out = append(out, SourceLine{
				Number:     lineNo,
				Text:       string(raw),
				Bytes:      raw,
				HasFinalLF: false,
			})
			break
		}
		raw := slices.Clone(data[pos : pos+rel])
		out = append(out, SourceLine{
			Number:     lineNo,
			Text:       string(raw),
			Bytes:      raw,
			HasFinalLF: true,
		})
		pos += rel + 1
		lineNo++
	}
	return out
}

// splitLinesBorrowed splits owned file bytes at LF ('\n') identically to
// [SplitLines], slicing each line from fullText and data without per-line
// heap allocations. Callers must not mutate data while the returned slice is
// live and must clone Bytes when retaining individual emitted records.
func splitLinesBorrowed(data []byte, fullText string) []SourceLine {
	if len(data) == 0 {
		return nil
	}
	nLines := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		nLines++
	}
	out := make([]SourceLine, 0, nLines)
	pos := 0
	lineNo := 1
	for pos < len(data) {
		rel := bytes.IndexByte(data[pos:], '\n')
		if rel < 0 {
			out = append(out, SourceLine{
				Number:     lineNo,
				Text:       fullText[pos:],
				Bytes:      data[pos:len(data):len(data)],
				HasFinalLF: false,
			})
			break
		}
		end := pos + rel
		out = append(out, SourceLine{
			Number:     lineNo,
			Text:       fullText[pos:end],
			Bytes:      data[pos:end:end],
			HasFinalLF: true,
		})
		pos = end + 1
		lineNo++
	}
	return out
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIISpaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

func isBlankLineBytes(b []byte) bool {
	for _, c := range b {
		if !isASCIISpaceByte(c) {
			return false
		}
	}
	return true
}

func defaultIsFuncnameLine(line string) bool {
	if len(line) == 0 {
		return false
	}
	c := line[0]
	return isASCIILetter(c) || c == '_' || c == '$'
}

type fileFuncMatcher struct {
	finder  lines.FuncnameFinder
	dialect regex.Dialect
}

func buildFileFuncMatcher(
	ctx context.Context,
	explicit opt.Val[content.FuncnamePattern],
	profile content.PathProfile,
	compiler regex.Compiler,
	locale regex.Locale,
) (*fileFuncMatcher, error) {
	var fp content.FuncnamePattern
	var ok bool
	if v, hasExplicit := explicit.Get(); hasExplicit {
		fp = v
		ok = true
	} else {
		fp, ok = content.ResolveEffectiveFuncname(nil, profile, content.PathProfile{})
	}
	if !ok {
		return &fileFuncMatcher{}, nil
	}
	effDialect := fp.Dialect
	if effDialect == "" {
		effDialect = regex.DialectERE
	}
	comp := compiler
	if fn, isFn := comp.(regex.CompilerFunc); isFn && fn == nil {
		comp = nil
	}
	locStr := string(regex.EffectiveLocale(string(locale)))

	switch effDialect {
	case regex.DialectGo:
		if comp != nil {
			finder, err := content.CompileFuncname(ctx, comp, fp, locStr)
			if err == nil {
				return &fileFuncMatcher{finder: finder, dialect: effDialect}, nil
			}
			var capErr *regex.CapabilityUnavailableError
			if !errors.As(err, &capErr) || capErr.Capability != "dialect" {
				return nil, wrapFuncnameCompileError(fp, effDialect, err)
			}
		}
		finder, err := content.CompileFuncname(ctx, stdlib.NewCompiler(stdlib.Options{}), fp, locStr)
		if err != nil {
			return nil, wrapFuncnameCompileError(fp, effDialect, err)
		}
		return &fileFuncMatcher{finder: finder, dialect: effDialect}, nil

	case regex.DialectFixed:
		if comp != nil {
			finder, err := content.CompileFuncname(ctx, comp, fp, locStr)
			if err == nil {
				return &fileFuncMatcher{finder: finder, dialect: effDialect}, nil
			}
			var capErr *regex.CapabilityUnavailableError
			if !errors.As(err, &capErr) || capErr.Capability != "dialect" {
				return nil, wrapFuncnameCompileError(fp, effDialect, err)
			}
		}
		finder, err := content.CompileFuncname(ctx, regex.NewFixedCompiler(), fp, locStr)
		if err != nil {
			return nil, wrapFuncnameCompileError(fp, effDialect, err)
		}
		return &fileFuncMatcher{finder: finder, dialect: effDialect}, nil

	case regex.DialectBRE, regex.DialectERE, regex.DialectPerl:
		targetComp := comp
		if targetComp == nil {
			targetComp = regex.CompilerFunc(nil)
		}
		finder, err := content.CompileFuncname(ctx, targetComp, fp, locStr)
		if err != nil {
			return nil, wrapFuncnameCompileError(fp, effDialect, err)
		}
		return &fileFuncMatcher{finder: finder, dialect: effDialect}, nil

	default:
		return nil, &InvalidOptionsError{
			Option: "Funcname",
			Reason: fmt.Sprintf("unknown funcname pattern dialect %q", effDialect),
		}
	}
}

func wrapFuncnameCompileError(fp content.FuncnamePattern, dialect regex.Dialect, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var dCap *diff.CapabilityUnavailableError
	if errors.As(err, &dCap) {
		if dCap.Cause == nil {
			cp := *dCap
			cp.Cause = &regex.CapabilityUnavailableError{
				Capability: dCap.Capability,
				Dialect:    dialect,
				Detail:     dCap.Reason,
			}
			return &cp
		}
		return err
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) || errors.Is(err, regex.ErrPatternTooCostly) {
		return err
	}
	var rInv *regex.InvalidPatternError
	if errors.As(err, &rInv) {
		pat := rInv.Pattern
		if pat == "" {
			pat = fp.Pattern
		}
		return &InvalidPatternError{
			Engine:    rInv.Engine,
			Dialect:   dialect,
			Pattern:   pat,
			Origin:    string(lines.RoleFuncname),
			Offset:    rInv.Offset,
			HasOffset: rInv.HasOffset,
			Detail:    rInv.Detail,
			Cause:     err,
		}
	}
	var cInv *content.InvalidPatternError
	if errors.As(err, &cInv) {
		return &InvalidPatternError{
			Dialect: dialect,
			Pattern: cInv.Pattern,
			Origin:  string(lines.RoleFuncname),
			Detail:  cInv.Reason,
			Cause:   err,
		}
	}
	if errors.Is(err, regex.ErrInvalidPattern) {
		return &InvalidPatternError{
			Dialect: dialect,
			Pattern: fp.Pattern,
			Origin:  string(lines.RoleFuncname),
			Cause:   err,
		}
	}
	var rEng *regex.EngineFailedError
	if errors.As(err, &rEng) {
		return &EngineFailedError{
			Engine:  rEng.Engine,
			Dialect: dialect,
			Origin:  string(lines.RoleFuncname),
			Detail:  rEng.Detail,
			Cause:   err,
		}
	}
	return &EngineFailedError{
		Dialect: dialect,
		Origin:  string(lines.RoleFuncname),
		Detail:  err.Error(),
		Cause:   err,
	}
}

func (fm *fileFuncMatcher) match(ctx context.Context, path string, lineNo int, line string) (bool, error) {
	if fm == nil || fm.finder == nil {
		return defaultIsFuncnameLine(line), nil
	}
	_, matched, err := fm.finder.FindFuncname(ctx, line)
	if err != nil {
		return false, wrapFuncnameMatchError(fm.dialect, path, lineNo, err)
	}
	return matched, nil
}

func wrapFuncnameMatchError(dialect regex.Dialect, path string, lineNo int, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var dCap *diff.CapabilityUnavailableError
	if errors.As(err, &dCap) {
		if dCap.Cause == nil {
			cp := *dCap
			cp.Cause = &regex.CapabilityUnavailableError{
				Capability: dCap.Capability,
				Dialect:    dialect,
				Detail:     dCap.Reason,
			}
			return &cp
		}
		return err
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) {
		return err
	}
	var costly *regex.PatternTooCostlyError
	if errors.As(err, &costly) {
		return &PatternTooCostlyError{
			Engine:      costly.Engine,
			Dialect:     dialect,
			Phase:       costly.Phase,
			Limit:       costly.Limit,
			Bound:       costly.Bound,
			Observed:    costly.Observed,
			HasObserved: costly.HasObserved,
			Origin:      string(lines.RoleFuncname),
			Path:        path,
			Line:        lineNo,
			Cause:       err,
		}
	}
	if errors.Is(err, regex.ErrPatternTooCostly) {
		return &PatternTooCostlyError{
			Dialect: dialect,
			Origin:  string(lines.RoleFuncname),
			Path:    path,
			Line:    lineNo,
			Cause:   err,
		}
	}
	var eng *regex.EngineFailedError
	if errors.As(err, &eng) {
		return &EngineFailedError{
			Engine:  eng.Engine,
			Dialect: dialect,
			Origin:  string(lines.RoleFuncname),
			Path:    path,
			Line:    lineNo,
			Detail:  eng.Detail,
			Cause:   err,
		}
	}
	return &EngineFailedError{
		Dialect: dialect,
		Origin:  string(lines.RoleFuncname),
		Path:    path,
		Line:    lineNo,
		Detail:  err.Error(),
		Cause:   err,
	}
}

type contextEmitter struct {
	path            string
	srcLines        []SourceLine
	beforeContext   int
	afterContext    int
	showFunction    bool
	functionContext bool
	hasGroups       bool
	funcMatcher     *fileFuncMatcher

	records        []LineResult
	lastShown      int
	lastHit        int
	inFunctionBody bool
	peekLno        int
	currentGroup   int
}

func newContextEmitter(
	path string,
	srcLines []SourceLine,
	beforeContext int,
	afterContext int,
	showFunction bool,
	functionContext bool,
	funcMatcher *fileFuncMatcher,
) *contextEmitter {
	return &contextEmitter{
		path:            path,
		srcLines:        srcLines,
		beforeContext:   beforeContext,
		afterContext:    afterContext,
		showFunction:    showFunction,
		functionContext: functionContext,
		hasGroups:       beforeContext > 0 || afterContext > 0 || functionContext,
		funcMatcher:     funcMatcher,
	}
}

func (ce *contextEmitter) appendRecord(lno int, kind LineKind, col int, hasCol bool, ranges []ByteRange, rangesUnavail bool) {
	sl := ce.srcLines[lno-1]
	groupStart := false
	if len(ce.records) == 0 {
		ce.currentGroup = 0
		groupStart = true
	} else if ce.hasGroups && lno > ce.lastShown+1 {
		ce.currentGroup++
		groupStart = true
	}
	ce.lastShown = lno
	ce.records = append(ce.records, LineResult{
		Kind:              kind,
		Line:              lno,
		Column:            col,
		HasColumn:         hasCol,
		Bytes:             slices.Clone(sl.Bytes),
		HasFinalLF:        sl.HasFinalLF,
		Ranges:            ranges,
		RangesUnavailable: rangesUnavail,
		Group:             ce.currentGroup,
		GroupStart:        groupStart,
	})
}

func (ce *contextEmitter) emitPrecedingFuncname(ctx context.Context, beforeLno int) error {
	for k := beforeLno - 1; k >= 1; k-- {
		if k <= ce.lastShown {
			return nil
		}
		isFn, err := ce.funcMatcher.match(ctx, ce.path, k, ce.srcLines[k-1].Text)
		if err != nil {
			return err
		}
		if isFn {
			ce.appendRecord(k, LineFunctionHeading, 0, false, nil, false)
			return nil
		}
	}
	return nil
}

func (ce *contextEmitter) emitPreContext(ctx context.Context, lno int) error {
	if ce.beforeContext == 0 && !ce.functionContext {
		if ce.showFunction {
			return ce.emitPrecedingFuncname(ctx, lno)
		}
		return nil
	}

	cur := lno
	from := 1
	if ce.beforeContext < lno {
		from = lno - ce.beforeContext
	}
	if from <= ce.lastShown {
		from = ce.lastShown + 1
	}
	origFrom := from
	funcnameLno := 0
	funcnameNeeded := ce.showFunction
	commentNeeded := false

	if ce.functionContext {
		isHitFn, err := ce.funcMatcher.match(ctx, ce.path, lno, ce.srcLines[lno-1].Text)
		if err != nil {
			return err
		}
		if isHitFn {
			commentNeeded = true
		} else {
			funcnameNeeded = true
		}
		from = ce.lastShown + 1
	}

	for cur > 1 && cur > from {
		cur--
		sl := ce.srcLines[cur-1]
		if commentNeeded {
			blank := isBlankLineBytes(sl.Bytes)
			var isFn bool
			if !blank {
				var err error
				isFn, err = ce.funcMatcher.match(ctx, ce.path, cur, sl.Text)
				if err != nil {
					return err
				}
			}
			if blank || isFn {
				commentNeeded = false
				from = origFrom
				if cur < from {
					cur++
					break
				}
			}
		}
		if funcnameNeeded {
			isFn, err := ce.funcMatcher.match(ctx, ce.path, cur, sl.Text)
			if err != nil {
				return err
			}
			if isFn {
				funcnameLno = cur
				funcnameNeeded = false
				if ce.functionContext {
					commentNeeded = true
				} else {
					from = origFrom
				}
			}
		}
	}

	if ce.showFunction && funcnameNeeded {
		if err := ce.emitPrecedingFuncname(ctx, cur); err != nil {
			return err
		}
	}

	for cur < lno {
		kind := LineContext
		if cur == funcnameLno {
			kind = LineFunctionHeading
		}
		ce.appendRecord(cur, kind, 0, false, nil, false)
		cur++
	}
	return nil
}

func (ce *contextEmitter) onMatchLine(
	ctx context.Context,
	lno int,
	col int,
	hasCol bool,
	ranges []ByteRange,
	rangesUnavail bool,
) error {
	if err := ce.emitPreContext(ctx, lno); err != nil {
		return err
	}
	ce.appendRecord(lno, LineMatch, col, hasCol, ranges, rangesUnavail)
	ce.lastHit = lno
	if ce.functionContext {
		ce.inFunctionBody = true
	}
	return nil
}

func (ce *contextEmitter) onNonMatchLine(ctx context.Context, lno int) error {
	if ce.inFunctionBody && (ce.peekLno == 0 || ce.peekLno < lno) {
		ce.peekLno = lno
		for ce.peekLno <= len(ce.srcLines) && isBlankLineBytes(ce.srcLines[ce.peekLno-1].Bytes) {
			ce.peekLno++
		}
		if ce.peekLno > len(ce.srcLines) {
			ce.inFunctionBody = false
		} else {
			isFn, err := ce.funcMatcher.match(ctx, ce.path, ce.peekLno, ce.srcLines[ce.peekLno-1].Text)
			if err != nil {
				return err
			}
			if isFn {
				ce.inFunctionBody = false
			}
		}
	}
	if ce.inFunctionBody || (ce.lastHit > 0 && lno <= ce.lastHit+ce.afterContext) {
		ce.appendRecord(lno, LineContext, 0, false, nil, false)
	}
	return nil
}

func (ce *contextEmitter) needsTrailingContext(nextLno int) bool {
	if ce.inFunctionBody {
		return true
	}
	return ce.lastHit > 0 && nextLno <= ce.lastHit+ce.afterContext
}
