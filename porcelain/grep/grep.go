package grep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
)

// BinaryHandling selects how binary files are handled during grep.
type BinaryHandling uint8

const (
	// BinaryDefault evaluates lines for match presence and SelectedLineCount
	// while withholding line content records from [FileResult.Lines].
	BinaryDefault BinaryHandling = iota
	// BinarySkip treats binary files as non-matching without evaluating line
	// patterns.
	BinarySkip
	// BinaryText searches and reports binary files as ordinary text.
	BinaryText
)

// String returns the canonical name of m.
func (m BinaryHandling) String() string {
	switch m {
	case BinaryDefault:
		return "default"
	case BinarySkip:
		return "skip"
	case BinaryText:
		return "text"
	default:
		return fmt.Sprintf("binary-handling(%d)", uint8(m))
	}
}

// Valid reports whether m is a defined [BinaryHandling] value.
func (m BinaryHandling) Valid() bool {
	return m <= BinaryText
}

// EventSink receives completed [FileResult] items in deterministic source order
// as they become ready.
type EventSink interface {
	OnFileResult(ctx context.Context, res FileResult) error
}

// EventSinkFunc adapts an ordinary function to [EventSink].
type EventSinkFunc func(ctx context.Context, res FileResult) error

// OnFileResult invokes f(ctx, res), or returns nil if f is nil and ctx is
// live.
func (f EventSinkFunc) OnFileResult(ctx context.Context, res FileResult) error {
	if ctx == nil {
		panic("grep: nil context.Context in EventSinkFunc.OnFileResult is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f == nil {
		return nil
	}
	return f(ctx, res)
}

// LineResult holds a single match, context, or function-heading line record
// within a [FileResult].
type LineResult struct {
	Kind              LineKind
	Line              int
	Column            int
	HasColumn         bool
	Bytes             []byte
	HasFinalLF        bool
	Ranges            []ByteRange
	RangesUnavailable bool
	Group             int
	GroupStart        bool
}

// FileResult holds the structured search outcome for one matched file.
type FileResult struct {
	Source            SourceIdentity
	Path              string
	SubtreePath       string
	Binary            bool
	Textconv          bool
	TextconvIdentity  string
	Matched           bool
	SelectedLineCount int
	CountLimited      bool
	Lines             []LineResult
}

// Result holds the complete ordered outcome of [Search].
type Result struct {
	Files             []FileResult
	SkippedSubmodules []SkippedSubmodule
}

// QuietResult holds the outcome of [Quiet], distinguishing short-circuit match
// detection from an exhaustive non-matching scan.
type QuietResult struct {
	Matched           bool
	ShortCircuited    bool
	Exhausted         bool
	SkippedSubmodules []SkippedSubmodule
}

// Options configures a pure grep operation.
type Options struct {
	Source              Source
	Expr                Expr
	Dialect             regex.Dialect
	Compiler            regex.Compiler
	CaseInsensitive     bool
	WordRegexp          bool
	Invert              bool
	AllMatch            bool
	Binary              BinaryHandling
	BeforeContext       int
	AfterContext        int
	ShowFunction        bool
	FunctionContext     bool
	Funcname            opt.Val[content.FuncnamePattern]
	OnlyMatching        bool
	WantColumn          bool
	SubtreePrefix       string
	Selector            diff.Selector
	Pathspec            opt.Val[pathspec.Pathspec]
	Attrs               attr.Reader
	ProfileResolver     content.ProfileResolver
	AllowTextconv       bool
	AllowProgramExec    bool
	Locale              regex.Locale
	NativeCompatibility bool
	Untracked           bool
	Ignore              IgnoreMode
	RecurseSubmodules   bool
	Submodules          SubmoduleResolver
	MaxFileBytes        int64
	MaxCount            int
	MaxDepth            int
	Workers             int
	RegexLimits         regex.Limits
	EventSink           EventSink
}

// DefaultOptions returns [Options] with [regex.DialectGo], unlimited
// `MaxFileBytes` (`-1`), `MaxCount` (`-1`), and `MaxDepth` (`-1`), and
// automatic worker selection (`Workers: 0`).
func DefaultOptions() Options {
	return Options{
		Dialect:      regex.DialectGo,
		MaxFileBytes: -1,
		MaxCount:     -1,
		MaxDepth:     -1,
	}
}

func (opts Options) sourceOptions() SourceOptions {
	return SourceOptions{
		Source:            opts.Source,
		Untracked:         opts.Untracked,
		Ignore:            opts.Ignore,
		RecurseSubmodules: opts.RecurseSubmodules,
		SubtreePrefix:     opts.SubtreePrefix,
		Selector:          opts.Selector,
		Pathspec:          opts.Pathspec,
		MaxDepth:          opts.MaxDepth,
		Attrs:             opts.Attrs,
		ProfileResolver:   opts.ProfileResolver,
		Submodules:        opts.Submodules,
	}
}

// ValidateOptions validates source, numeric-bound, and expression presence
// rules on opts ahead of compilation and cancellation checks.
func ValidateOptions(opts Options) error {
	if _, err := validateSourceOptions(opts.sourceOptions()); err != nil {
		return err
	}
	if !opts.Binary.Valid() {
		return &InvalidOptionsError{
			Option: "Binary",
			Reason: fmt.Sprintf("invalid BinaryHandling value %d", opts.Binary),
		}
	}
	if opts.BeforeContext < 0 {
		return &InvalidOptionsError{
			Option: "BeforeContext",
			Reason: fmt.Sprintf("BeforeContext %d must be non-negative", opts.BeforeContext),
		}
	}
	if opts.AfterContext < 0 {
		return &InvalidOptionsError{
			Option: "AfterContext",
			Reason: fmt.Sprintf("AfterContext %d must be non-negative", opts.AfterContext),
		}
	}
	if opts.MaxFileBytes < -1 {
		return &InvalidOptionsError{
			Option: "MaxFileBytes",
			Reason: fmt.Sprintf("MaxFileBytes %d must be >= -1", opts.MaxFileBytes),
		}
	}
	if opts.MaxCount < -1 {
		return &InvalidOptionsError{
			Option: "MaxCount",
			Reason: fmt.Sprintf("MaxCount %d must be >= -1", opts.MaxCount),
		}
	}
	if opts.Workers < 0 {
		return &InvalidOptionsError{
			Option: "Workers",
			Reason: fmt.Sprintf("Workers %d must be non-negative", opts.Workers),
		}
	}
	if opts.Expr == nil {
		return &InvalidOptionsError{
			Option: "Expr",
			Reason: "missing pattern expression",
		}
	}
	return nil
}

type fileTask struct {
	subj     Subject
	resultCh chan fileOutcome
}

var fileTaskPool = sync.Pool{
	New: func() any {
		return &fileTask{
			resultCh: make(chan fileOutcome, 1),
		}
	},
}

var defaultFuncMatcher = &fileFuncMatcher{}

type fileOutcome struct {
	res FileResult
	err error
}

type streamEvent struct {
	task       *fileTask
	skippedSub *SkippedSubmodule
	enumErr    error
}

// Stream delivers completed [FileResult] items in deterministic source order
// without buffering the entire repository search result first.
type Stream struct {
	parentCtx context.Context
	streamCtx context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	events    chan streamEvent
	sink      EventSink
	skipped   []SkippedSubmodule
	terminal  bool
	closeOnce sync.Once
}

// OpenStream validates opts, compiles the boolean pattern expression, and
// starts an ordered bounded-worker grep stream.
func OpenStream(ctx context.Context, opts Options) (*Stream, error) {
	if ctx == nil {
		panic("grep: nil context.Context in OpenStream is misuse")
	}
	return openStreamInternal(ctx, opts, false)
}

func openStreamInternal(ctx context.Context, opts Options, quietMode bool) (*Stream, error) {
	// 1. Option admission before expression compilation and cancellation check.
	if err := ValidateOptions(opts); err != nil {
		return nil, err
	}
	vScope, err := validateSourceOptions(opts.sourceOptions())
	if err != nil {
		return nil, err
	}

	// 2. Expression parsing & engine compilation before initial cancellation check.
	ce, err := compileExpression(ctx, opts)
	if err != nil {
		return nil, err
	}
	var explicitFM *fileFuncMatcher
	if opts.Funcname.IsSet() {
		checkCtx := ctx
		if ctx.Err() != nil {
			checkCtx = context.Background()
		}
		var fErr error
		explicitFM, fErr = buildFileFuncMatcher(checkCtx, opts.Funcname, content.DefaultProfile(), opts.Compiler, opts.Locale)
		if fErr != nil {
			if errors.Is(fErr, context.Canceled) || errors.Is(fErr, context.DeadlineExceeded) {
				return nil, &CanceledError{Cause: fErr}
			}
			return nil, fErr
		}
	}

	// 3. Initial cancellation check before source reads.
	if err := ctx.Err(); err != nil {
		return nil, &CanceledError{Cause: err}
	}

	workers := opts.Workers
	if workers == 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	if workers < 1 {
		workers = 1
	}
	window := max(workers*2, 4)

	sink := opts.EventSink
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		sink = nil
	}

	streamCtx, cancel := context.WithCancel(ctx)
	jobs := make(chan *fileTask, workers)
	events := make(chan streamEvent, window)

	runner := &fileSearcher{
		opts:                opts,
		expr:                ce,
		quietMode:           quietMode,
		explicitFuncMatcher: explicitFM,
	}

	st := &Stream{
		parentCtx: ctx,
		streamCtx: streamCtx,
		cancel:    cancel,
		events:    events,
		sink:      sink,
	}

	var workerWG sync.WaitGroup
	for range workers {
		workerWG.Add(1)
		st.wg.Add(1)
		go func() {
			defer st.wg.Done()
			defer workerWG.Done()
			for task := range jobs {
				if err := streamCtx.Err(); err != nil {
					task.resultCh <- fileOutcome{err: err}
					continue
				}
				res, sErr := runner.searchSubject(streamCtx, task.subj)
				task.resultCh <- fileOutcome{res: res, err: sErr}
			}
		}()
	}

	st.wg.Add(1)
	go func() {
		defer st.wg.Done()
		defer close(events)
		defer func() {
			close(jobs)
			workerWG.Wait()
		}()

		srcOpts := opts.sourceOptions()
		// Guard non-concurrent-safe attr.Reader calls inside enumeration (single goroutine).
		walker := &subjectWalker{
			opts:       srcOpts,
			normPrefix: vScope.normPrefix,
			sel:        vScope.sel,
			selWild:    vScope.selWild,
			selAnchors: vScope.selAnchors,
			ps:         vScope.ps,
			hasPS:      vScope.hasPS,
			emitSubject: func(subj Subject) error {
				t := fileTaskPool.Get().(*fileTask)
				t.subj = subj
				select {
				case <-streamCtx.Done():
					t.subj = Subject{}
					fileTaskPool.Put(t)
					return streamCtx.Err()
				case events <- streamEvent{task: t}:
				}
				select {
				case <-streamCtx.Done():
					t.resultCh <- fileOutcome{err: streamCtx.Err()}
					return streamCtx.Err()
				case jobs <- t:
					return nil
				}
			},
			emitSubmodule: func(sk SkippedSubmodule) {
				cp := sk
				select {
				case <-streamCtx.Done():
				case events <- streamEvent{skippedSub: &cp}:
				}
			},
		}
		if wErr := walker.run(streamCtx); wErr != nil {
			select {
			case <-streamCtx.Done():
			case events <- streamEvent{enumErr: wErr}:
			}
		}
	}()

	return st, nil
}

// Next returns the next matched [FileResult] in source order, returning
// `(FileResult{}, io.EOF)` when the search completes normally. Once Next
// returns `io.EOF` or a non-nil error (or after [Stream.Close]), subsequent
// calls yield `(FileResult{}, io.EOF)` and never emit further matches.
func (s *Stream) Next() (FileResult, error) {
	if s == nil || s.terminal {
		return FileResult{}, io.EOF
	}

	for {
		if err := s.parentCtx.Err(); err != nil {
			s.shutdown()
			return FileResult{}, &CanceledError{Cause: err}
		}

		ev, ok := <-s.events
		if !ok {
			if err := s.parentCtx.Err(); err != nil {
				s.shutdown()
				return FileResult{}, &CanceledError{Cause: err}
			}
			s.shutdown()
			return FileResult{}, io.EOF
		}

		if ev.skippedSub != nil {
			s.skipped = append(s.skipped, *ev.skippedSub)
			continue
		}
		if ev.enumErr != nil {
			err := s.normalizeStreamError(ev.enumErr)
			s.shutdown()
			return FileResult{}, err
		}

		var out fileOutcome
		select {
		case <-s.streamCtx.Done():
			err := s.normalizeStreamError(s.streamCtx.Err())
			s.shutdown()
			return FileResult{}, err
		case out = <-ev.task.resultCh:
			ev.task.subj = Subject{}
			fileTaskPool.Put(ev.task)
		}
		if out.err != nil {
			err := s.normalizeStreamError(out.err)
			s.shutdown()
			return FileResult{}, err
		}
		if err := s.parentCtx.Err(); err != nil {
			s.shutdown()
			return FileResult{}, &CanceledError{Cause: err}
		}
		if !out.res.Matched {
			continue
		}
		if s.sink != nil {
			if sinkErr := s.sink.OnFileResult(s.parentCtx, cloneFileResult(out.res)); sinkErr != nil {
				err := s.normalizeStreamError(sinkErr)
				s.shutdown()
				return FileResult{}, err
			}
		}
		return out.res, nil
	}
}

func (s *Stream) normalizeStreamError(err error) error {
	if pErr := s.parentCtx.Err(); pErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return &CanceledError{Cause: pErr}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &CanceledError{Cause: err}
	}
	return err
}

func attachResultPrefix(err error, files []FileResult) error {
	if len(files) == 0 {
		return err
	}
	prefix := cloneFileResults(files)
	var cancErr *CanceledError
	if errors.As(err, &cancErr) && cancErr != nil {
		cp := *cancErr
		cp.Prefix = prefix
		return &cp
	}
	var readErr *ReadError
	if errors.As(err, &readErr) && readErr != nil {
		cp := *readErr
		cp.Prefix = prefix
		return &cp
	}
	var szErr *SizeExceededError
	if errors.As(err, &szErr) && szErr != nil {
		cp := *szErr
		cp.Prefix = prefix
		return &cp
	}
	return err
}

// SkippedSubmodules returns the skipped submodules observed so far (or across
// the completed stream once exhausted).
func (s *Stream) SkippedSubmodules() []SkippedSubmodule {
	if s == nil {
		return nil
	}
	return slices.Clone(s.skipped)
}

func (s *Stream) shutdown() {
	s.terminal = true
	s.closeOnce.Do(func() {
		s.cancel()
		s.wg.Wait()
	})
}

// Close stops and joins all owned worker and enumeration goroutines without
// closing caller-owned sources.
func (s *Stream) Close() error {
	if s == nil {
		return nil
	}
	s.shutdown()
	return nil
}

// Search executes grep over opts and collects all matched [FileResult] records
// in deterministic source order.
func Search(ctx context.Context, opts Options) (Result, error) {
	if ctx == nil {
		panic("grep: nil context.Context in Search is misuse")
	}
	st, err := OpenStream(ctx, opts)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = st.Close() }()

	var files []FileResult
	for {
		fr, nErr := st.Next()
		if errors.Is(nErr, io.EOF) {
			return Result{
				Files:             files,
				SkippedSubmodules: st.SkippedSubmodules(),
			}, nil
		}
		if nErr != nil {
			return Result{}, attachResultPrefix(nErr, files)
		}
		files = append(files, fr)
	}
}

// Quiet executes grep in short-circuit mode, returning `Matched: true,
// ShortCircuited: true` as soon as the first admitted file matches and
// releasing all owned workers, or `Matched: false, Exhausted: true` only after
// complete exhaustion.
func Quiet(ctx context.Context, opts Options) (QuietResult, error) {
	if ctx == nil {
		panic("grep: nil context.Context in Quiet is misuse")
	}
	opts.EventSink = nil
	st, err := openStreamInternal(ctx, opts, true)
	if err != nil {
		return QuietResult{}, err
	}
	defer func() { _ = st.Close() }()

	_, nErr := st.Next()
	if nErr == nil {
		skipped := st.SkippedSubmodules()
		_ = st.Close()
		return QuietResult{
			Matched:           true,
			ShortCircuited:    true,
			Exhausted:         false,
			SkippedSubmodules: skipped,
		}, nil
	}
	if errors.Is(nErr, io.EOF) {
		return QuietResult{
			Matched:           false,
			ShortCircuited:    false,
			Exhausted:         true,
			SkippedSubmodules: st.SkippedSubmodules(),
		}, nil
	}
	return QuietResult{}, nErr
}

type fileSearcher struct {
	opts                Options
	expr                *compiledExpr
	quietMode           bool
	explicitFuncMatcher *fileFuncMatcher
	funcMatchers        sync.Map
}

func (fs *fileSearcher) getOrBuildFuncMatcher(ctx context.Context, profile content.PathProfile) (*fileFuncMatcher, error) {
	if fs.explicitFuncMatcher != nil {
		return fs.explicitFuncMatcher, nil
	}
	fp, ok := content.ResolveEffectiveFuncname(nil, profile, content.PathProfile{})
	if !ok {
		return defaultFuncMatcher, nil
	}
	if cached, hit := fs.funcMatchers.Load(fp); hit {
		return cached.(*fileFuncMatcher), nil
	}
	built, err := buildFileFuncMatcher(ctx, opt.Of(fp), profile, fs.opts.Compiler, fs.opts.Locale)
	if err != nil {
		return nil, err
	}
	actual, _ := fs.funcMatchers.LoadOrStore(fp, built)
	return actual.(*fileFuncMatcher), nil
}

func (fs *fileSearcher) resolveProfile(ctx context.Context, subj Subject) (content.PathProfile, error) {
	resolver := subj.ProfileResolver
	if resolver == nil {
		resolver = fs.opts.ProfileResolver
	}
	if fn, ok := resolver.(content.ProfileResolverFunc); ok && fn == nil {
		resolver = nil
	}
	if resolver == nil {
		return content.DefaultProfile(), nil
	}
	p, err := content.ResolveSideProfile(ctx, resolver, subj.LocalPath)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return content.PathProfile{}, err
		}
		return content.PathProfile{}, &ReadError{
			Source: subj.Source,
			Path:   subj.Path,
			Cause:  err,
		}
	}
	return p, nil
}

func (fs *fileSearcher) loadAndClassify(ctx context.Context, subj Subject) ([]byte, content.PathProfile, bool, bool, string, error) {
	profile, err := fs.resolveProfile(ctx, subj)
	if err != nil {
		return nil, content.PathProfile{}, false, false, "", err
	}
	raw, err := subj.ReadRaw(ctx, fs.opts.MaxFileBytes)
	if err != nil {
		return nil, content.PathProfile{}, false, false, "", err
	}

	if fs.opts.AllowTextconv && profile.Textconv != nil {
		converted, tErr := profile.Textconv(ctx, content.TextconvInput{
			Path:             subj.LocalPath,
			SideID:           subj.Source.ObjectID,
			Content:          raw,
			AllowProgramExec: fs.opts.AllowProgramExec,
		})
		if tErr != nil {
			if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) {
				return nil, content.PathProfile{}, false, false, "", tErr
			}
			return nil, content.PathProfile{}, false, false, "", &ReadError{
				Source: subj.Source,
				Path:   subj.Path,
				Cause:  tErr,
			}
		}
		if fs.opts.MaxFileBytes >= 0 && int64(len(converted)) > fs.opts.MaxFileBytes {
			return nil, content.PathProfile{}, false, false, "", &SizeExceededError{
				Source:   subj.Source,
				Path:     subj.Path,
				Bound:    fs.opts.MaxFileBytes,
				Observed: int64(len(converted)),
				Textconv: true,
			}
		}
		return converted, profile, false, true, profile.TextconvIdentity, nil
	}

	isBinary := false
	if fs.opts.Binary != BinaryText {
		switch profile.Binary {
		case diff.BinaryText:
			isBinary = false
		case diff.BinaryBinary:
			isBinary = true
		default:
			scanLen := min(len(raw), diff.BinaryPrefixScanLen)
			isBinary = bytes.IndexByte(raw[:scanLen], 0) >= 0
		}
	}
	return raw, profile, isBinary, false, "", nil
}

func (fs *fileSearcher) checkAllMatch(ctx context.Context, path string, srcLines []SourceLine) (bool, error) {
	operands := fs.expr.topOrOperands
	hits := make([]bool, len(operands))
	remaining := len(operands)
	for _, sl := range srcLines {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		for i, op := range operands {
			if hits[i] {
				continue
			}
			col, icol := -1, -1
			h, err := evalCompiledNode(ctx, op, path, sl.Number, sl.Text, false, &col, &icol)
			if err != nil {
				return false, err
			}
			if h {
				hits[i] = true
				remaining--
				if remaining == 0 {
					return true, nil
				}
			}
		}
	}
	return remaining == 0, nil
}

func (fs *fileSearcher) searchSubject(ctx context.Context, subj Subject) (FileResult, error) {
	data, profile, isBinary, usedTextconv, textconvID, err := fs.loadAndClassify(ctx, subj)
	if err != nil {
		return FileResult{}, err
	}

	if isBinary && fs.opts.Binary == BinarySkip {
		return FileResult{
			Source:           subj.Source,
			Path:             subj.Path,
			SubtreePath:      subj.SubtreePath,
			Binary:           true,
			Textconv:         usedTextconv,
			TextconvIdentity: textconvID,
		}, nil
	}

	if len(data) == 0 {
		return FileResult{
			Source:           subj.Source,
			Path:             subj.Path,
			SubtreePath:      subj.SubtreePath,
			Binary:           isBinary,
			Textconv:         usedTextconv,
			TextconvIdentity: textconvID,
		}, nil
	}

	if fs.expr.allShippedInfallible {
		if err := ctx.Err(); err != nil {
			return FileResult{}, err
		}
		if fs.opts.AllMatch {
			for _, op := range fs.expr.topOrOperands {
				if !canMatchBuffer(op, data) {
					return FileResult{
						Source:           subj.Source,
						Path:             subj.Path,
						SubtreePath:      subj.SubtreePath,
						Binary:           isBinary,
						Textconv:         usedTextconv,
						TextconvIdentity: textconvID,
					}, nil
				}
			}
		} else if !fs.opts.Invert && !canMatchBuffer(fs.expr.root, data) {
			return FileResult{
				Source:           subj.Source,
				Path:             subj.Path,
				SubtreePath:      subj.SubtreePath,
				Binary:           isBinary,
				Textconv:         usedTextconv,
				TextconvIdentity: textconvID,
			}, nil
		}
	}

	srcLines := splitLinesBorrowed(data, string(data))
	if len(srcLines) == 0 {
		return FileResult{
			Source:           subj.Source,
			Path:             subj.Path,
			SubtreePath:      subj.SubtreePath,
			Binary:           isBinary,
			Textconv:         usedTextconv,
			TextconvIdentity: textconvID,
		}, nil
	}

	if fs.opts.AllMatch {
		admitted, aErr := fs.checkAllMatch(ctx, subj.Path, srcLines)
		if aErr != nil {
			return FileResult{}, aErr
		}
		if !admitted {
			return FileResult{
				Source:           subj.Source,
				Path:             subj.Path,
				SubtreePath:      subj.SubtreePath,
				Binary:           isBinary,
				Textconv:         usedTextconv,
				TextconvIdentity: textconvID,
			}, nil
		}
	}

	withholdLines := (isBinary && fs.opts.Binary == BinaryDefault) || fs.quietMode

	var emitter *contextEmitter
	if !withholdLines {
		var funcMatcher *fileFuncMatcher
		if fs.opts.ShowFunction || fs.opts.FunctionContext {
			var fErr error
			funcMatcher, fErr = fs.getOrBuildFuncMatcher(ctx, profile)
			if fErr != nil {
				return FileResult{}, fErr
			}
		}
		emitter = newContextEmitter(
			subj.Path,
			srcLines,
			fs.opts.BeforeContext,
			fs.opts.AfterContext,
			fs.opts.ShowFunction,
			fs.opts.FunctionContext,
			funcMatcher,
		)
	}

	wantCol := fs.expr.allHaveRanges && !withholdLines
	rangesAvail := fs.expr.allHaveRanges && fs.expr.allHaveSubjectContext
	maxCount := fs.opts.MaxCount

	selectedCount := 0
	countLimited := false

	for idx, sl := range srcLines {
		// check cancellation between lines.
		if err := ctx.Err(); err != nil {
			return FileResult{}, err
		}

		if maxCount >= 0 && selectedCount >= maxCount {
			if emitter == nil || !emitter.needsTrailingContext(sl.Number) {
				countLimited = true
				break
			}
		}

		col, icol := -1, -1
		hit, evalErr := evalCompiledNode(ctx, fs.expr.root, subj.Path, sl.Number, sl.Text, wantCol, &col, &icol)
		if evalErr != nil {
			return FileResult{}, evalErr
		}
		if fs.opts.Invert {
			hit = !hit
		}

		if hit {
			if maxCount >= 0 && selectedCount >= maxCount {
				countLimited = true
				if emitter != nil {
					if cErr := emitter.onNonMatchLine(ctx, sl.Number); cErr != nil {
						return FileResult{}, cErr
					}
				}
				continue
			}
			selectedCount++
			if fs.quietMode {
				return FileResult{
					Source:            subj.Source,
					Path:              subj.Path,
					SubtreePath:       subj.SubtreePath,
					Binary:            isBinary,
					Textconv:          usedTextconv,
					TextconvIdentity:  textconvID,
					Matched:           true,
					SelectedLineCount: selectedCount,
				}, nil
			}
			if !withholdLines {
				var cno int
				hasCol := false
				if wantCol {
					rawCol := col
					if fs.opts.Invert {
						rawCol = icol
					}
					if rawCol < 0 {
						rawCol = 0
					}
					cno = rawCol + 1
					hasCol = true
				}
				var ranges []ByteRange
				if rangesAvail {
					var rErr error
					ranges, rErr = fs.expr.extractNonoverlappingRanges(ctx, subj.Path, sl.Number, sl.Text)
					if rErr != nil {
						return FileResult{}, rErr
					}
				}
				if cErr := emitter.onMatchLine(ctx, sl.Number, cno, hasCol, ranges, !rangesAvail); cErr != nil {
					return FileResult{}, cErr
				}
			}
			if maxCount >= 0 && selectedCount >= maxCount && idx+1 < len(srcLines) {
				if emitter == nil || !emitter.needsTrailingContext(sl.Number+1) {
					countLimited = true
					break
				}
			}
			continue
		}

		if emitter != nil {
			if cErr := emitter.onNonMatchLine(ctx, sl.Number); cErr != nil {
				return FileResult{}, cErr
			}
		}
	}

	res := FileResult{
		Source:            subj.Source,
		Path:              subj.Path,
		SubtreePath:       subj.SubtreePath,
		Binary:            isBinary,
		Textconv:          usedTextconv,
		TextconvIdentity:  textconvID,
		Matched:           selectedCount > 0,
		SelectedLineCount: selectedCount,
		CountLimited:      countLimited,
	}
	if emitter != nil && selectedCount > 0 {
		res.Lines = emitter.records
	}
	return res, nil
}

// CompatibleFileError records a per-file load or conversion failure observed
// during [SearchCompatible] when `ContinueOnReadError` is enabled.
type CompatibleFileError struct {
	Source SourceIdentity
	Path   string
	Err    error
}

// CompatibleOptions configures the explicit exact-Git search composition
// [SearchCompatible], retaining complete file buffers for native buffer
// look-ahead, final-LF phantom empty-line evaluation, and optional
// continuation past per-file read failures.
type CompatibleOptions struct {
	Options
	BufferLookahead     bool
	ContinueOnReadError bool
}

// DefaultCompatibleOptions returns [CompatibleOptions] with buffer look-ahead
// and per-file read-error continuation enabled.
func DefaultCompatibleOptions() CompatibleOptions {
	base := DefaultOptions()
	base.NativeCompatibility = true
	return CompatibleOptions{
		Options:             base,
		BufferLookahead:     true,
		ContinueOnReadError: true,
	}
}

// CompatibleResult holds the structured outcome of [SearchCompatible],
// separating matched files from per-file load/conversion failures.
type CompatibleResult struct {
	Files             []FileResult
	Errors            []CompatibleFileError
	SkippedSubmodules []SkippedSubmodule
}

// SearchCompatible executes the explicit exact-Git grep profile over opts,
// retaining full file buffers for buffer-relative look-ahead and final-LF
// empty-line coordinates, and recording per-file load errors in
// [CompatibleResult.Errors] when `ContinueOnReadError` is enabled.
func SearchCompatible(ctx context.Context, opts CompatibleOptions) (CompatibleResult, error) {
	if ctx == nil {
		panic("grep: nil context.Context in SearchCompatible is misuse")
	}
	if err := ValidateOptions(opts.Options); err != nil {
		return CompatibleResult{}, err
	}
	ce, err := compileExpression(ctx, opts.Options)
	if err != nil {
		return CompatibleResult{}, err
	}
	var explicitFM *fileFuncMatcher
	if opts.Funcname.IsSet() {
		checkCtx := ctx
		if ctx.Err() != nil {
			checkCtx = context.Background()
		}
		var fErr error
		explicitFM, fErr = buildFileFuncMatcher(checkCtx, opts.Funcname, content.DefaultProfile(), opts.Compiler, opts.Locale)
		if fErr != nil {
			if errors.Is(fErr, context.Canceled) || errors.Is(fErr, context.DeadlineExceeded) {
				return CompatibleResult{}, &CanceledError{Cause: fErr}
			}
			return CompatibleResult{}, fErr
		}
	}
	subjects, skipped, err := EnumerateSubjects(ctx, opts.Options.sourceOptions())
	if err != nil {
		return CompatibleResult{}, err
	}

	sink := opts.EventSink
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		sink = nil
	}

	fs := &fileSearcher{
		opts:                opts.Options,
		expr:                ce,
		explicitFuncMatcher: explicitFM,
	}

	var files []FileResult
	var fileErrs []CompatibleFileError

	for _, subj := range subjects {
		if cErr := ctx.Err(); cErr != nil {
			return CompatibleResult{}, &CanceledError{
				Prefix: cloneFileResults(files),
				Cause:  cErr,
			}
		}
		res, fErr := searchCompatibleSubject(ctx, fs, subj, opts, ce.pureDisjunction)
		if fErr != nil {
			if errors.Is(fErr, context.Canceled) || errors.Is(fErr, context.DeadlineExceeded) {
				cause := fErr
				if pErr := ctx.Err(); pErr != nil {
					cause = pErr
				}
				return CompatibleResult{}, &CanceledError{
					Prefix: cloneFileResults(files),
					Cause:  cause,
				}
			}
			var rErr *ReadError
			if opts.ContinueOnReadError && errors.As(fErr, &rErr) {
				fileErrs = append(fileErrs, CompatibleFileError{
					Source: subj.Source,
					Path:   subj.Path,
					Err:    rErr.Cause,
				})
				continue
			}
			if errors.As(fErr, &rErr) {
				cp := *rErr
				cp.Prefix = cloneFileResults(files)
				return CompatibleResult{}, &cp
			}
			var szErr *SizeExceededError
			if errors.As(fErr, &szErr) {
				cp := *szErr
				cp.Prefix = cloneFileResults(files)
				return CompatibleResult{}, &cp
			}
			return CompatibleResult{}, fErr
		}
		if res.Matched {
			if sink != nil {
				if sErr := sink.OnFileResult(ctx, cloneFileResult(res)); sErr != nil {
					if errors.Is(sErr, context.Canceled) || errors.Is(sErr, context.DeadlineExceeded) {
						cause := sErr
						if pErr := ctx.Err(); pErr != nil {
							cause = pErr
						}
						return CompatibleResult{}, &CanceledError{
							Prefix: cloneFileResults(files),
							Cause:  cause,
						}
					}
					var rErr *ReadError
					if errors.As(sErr, &rErr) {
						cp := *rErr
						cp.Prefix = cloneFileResults(files)
						return CompatibleResult{}, &cp
					}
					var szErr *SizeExceededError
					if errors.As(sErr, &szErr) {
						cp := *szErr
						cp.Prefix = cloneFileResults(files)
						return CompatibleResult{}, &cp
					}
					return CompatibleResult{}, sErr
				}
			}
			files = append(files, cloneFileResult(res))
		}
	}

	return CompatibleResult{
		Files:             cloneFileResults(files),
		Errors:            fileErrs,
		SkippedSubmodules: skipped,
	}, nil
}

func searchCompatibleSubject(
	ctx context.Context,
	fs *fileSearcher,
	subj Subject,
	opts CompatibleOptions,
	isPureDisjunction bool,
) (FileResult, error) {
	data, profile, isBinary, usedTextconv, textconvID, err := fs.loadAndClassify(ctx, subj)
	if err != nil {
		return FileResult{}, err
	}
	if isBinary && opts.Binary == BinarySkip {
		return FileResult{
			Source:           subj.Source,
			Path:             subj.Path,
			SubtreePath:      subj.SubtreePath,
			Binary:           true,
			Textconv:         usedTextconv,
			TextconvIdentity: textconvID,
		}, nil
	}
	if len(data) == 0 {
		return FileResult{
			Source:           subj.Source,
			Path:             subj.Path,
			SubtreePath:      subj.SubtreePath,
			Binary:           isBinary,
			Textconv:         usedTextconv,
			TextconvIdentity: textconvID,
		}, nil
	}

	buf := string(data)
	srcLines := splitLinesBorrowed(data, buf)
	// When native buffer look-ahead is active on a non-inverted, non-all-match
	// disjunction and the file ends with LF, append the potential trailing
	// empty-line slot at len(data) so context indexing covers phantom line N+1 when
	// look-ahead lands at bol == len(data).
	tryLookahead := opts.BufferLookahead && isPureDisjunction && !opts.Invert && !opts.AllMatch && fs.expr.allHaveRanges
	if tryLookahead && data[len(data)-1] == '\n' {
		srcLines = append(srcLines, SourceLine{
			Number:     len(srcLines) + 1,
			Text:       "",
			Bytes:      []byte{},
			HasFinalLF: false,
		})
	}

	if opts.AllMatch {
		admitted, aErr := fs.checkAllMatch(ctx, subj.Path, srcLines)
		if aErr != nil {
			return FileResult{}, aErr
		}
		if !admitted {
			return FileResult{
				Source:           subj.Source,
				Path:             subj.Path,
				SubtreePath:      subj.SubtreePath,
				Binary:           isBinary,
				Textconv:         usedTextconv,
				TextconvIdentity: textconvID,
			}, nil
		}
	}

	withholdLines := isBinary && opts.Binary == BinaryDefault
	var emitter *contextEmitter
	if !withholdLines {
		var funcMatcher *fileFuncMatcher
		if opts.ShowFunction || opts.FunctionContext {
			var fErr error
			funcMatcher, fErr = fs.getOrBuildFuncMatcher(ctx, profile)
			if fErr != nil {
				return FileResult{}, fErr
			}
		}
		emitter = newContextEmitter(
			subj.Path,
			srcLines,
			opts.BeforeContext,
			opts.AfterContext,
			opts.ShowFunction,
			opts.FunctionContext,
			funcMatcher,
		)
	}

	wantCol := fs.expr.allHaveRanges && !withholdLines
	rangesAvail := fs.expr.allHaveRanges && fs.expr.allHaveSubjectContext

	bol := 0
	left := len(buf)
	lno := 1
	selectedCount := 0
	countLimited := false

	for left > 0 {
		if cErr := ctx.Err(); cErr != nil {
			return FileResult{}, cErr
		}
		if opts.MaxCount >= 0 && selectedCount >= opts.MaxCount {
			if emitter == nil || !emitter.needsTrailingContext(lno) {
				countLimited = true
				break
			}
		}

		if tryLookahead && (emitter == nil || !emitter.needsTrailingContext(lno)) {
			earliest := -1
			rem := buf[bol : bol+left]
			for _, atom := range fs.expr.atoms {
				req := regex.Request{Subject: rem}
				m, mErr := atom.matcher.Search(ctx, req)
				if mErr != nil {
					return FileResult{}, wrapMatchError(atom, subj.Path, lno, mErr)
				}
				if vErr := regex.ValidateMatch(req, atom.caps, m); vErr != nil {
					return FileResult{}, wrapMatchError(atom, subj.Path, lno, vErr)
				}
				if !m.Matched {
					continue
				}
				cand := bol + m.Range.Start
				if earliest < 0 || cand < earliest {
					earliest = cand
				}
			}
			if earliest < 0 {
				break
			}
			sp := earliest
			for sp > bol && buf[sp-1] != '\n' {
				sp--
			}
			for k := bol; k < sp; k++ {
				if buf[k] == '\n' {
					lno++
				}
			}
			left -= sp - bol
			bol = sp
		}

		eol := bol + left
		if nl := bytes.IndexByte(data[bol:bol+left], '\n'); nl >= 0 {
			eol = bol + nl
			left -= nl
		} else {
			left = 0
		}

		lineText := buf[bol:eol]
		col, icol := -1, -1
		hit, evalErr := evalCompiledNode(ctx, fs.expr.root, subj.Path, lno, lineText, wantCol, &col, &icol)
		if evalErr != nil {
			return FileResult{}, evalErr
		}
		if opts.Invert {
			hit = !hit
		}

		if hit {
			if opts.MaxCount >= 0 && selectedCount >= opts.MaxCount {
				countLimited = true
				if emitter != nil {
					if cErr := emitter.onNonMatchLine(ctx, lno); cErr != nil {
						return FileResult{}, cErr
					}
				}
			} else {
				selectedCount++
				if !withholdLines {
					var cno int
					hasCol := false
					if wantCol {
						rawCol := col
						if opts.Invert {
							rawCol = icol
						}
						if rawCol < 0 {
							rawCol = 0
						}
						cno = rawCol + 1
						hasCol = true
					}
					var ranges []ByteRange
					if rangesAvail {
						var rErr error
						ranges, rErr = fs.expr.extractNonoverlappingRanges(ctx, subj.Path, lno, lineText)
						if rErr != nil {
							return FileResult{}, rErr
						}
					}
					if cErr := emitter.onMatchLine(ctx, lno, cno, hasCol, ranges, !rangesAvail); cErr != nil {
						return FileResult{}, cErr
					}
				}
			}
		} else if emitter != nil {
			if cErr := emitter.onNonMatchLine(ctx, lno); cErr != nil {
				return FileResult{}, cErr
			}
		}

		if left == 0 {
			break
		}
		bol = eol + 1
		left--
		lno++
	}

	res := FileResult{
		Source:            subj.Source,
		Path:              subj.Path,
		SubtreePath:       subj.SubtreePath,
		Binary:            isBinary,
		Textconv:          usedTextconv,
		TextconvIdentity:  textconvID,
		Matched:           selectedCount > 0,
		SelectedLineCount: selectedCount,
		CountLimited:      countLimited,
	}
	if emitter != nil && selectedCount > 0 {
		res.Lines = emitter.records
	}
	return res, nil
}

func cloneFileResult(fr FileResult) FileResult {
	cp := fr
	if len(fr.Lines) > 0 {
		cp.Lines = make([]LineResult, len(fr.Lines))
		for j, lr := range fr.Lines {
			lcp := lr
			lcp.Bytes = slices.Clone(lr.Bytes)
			lcp.Ranges = slices.Clone(lr.Ranges)
			cp.Lines[j] = lcp
		}
	}
	return cp
}

func cloneFileResults(in []FileResult) []FileResult {
	if len(in) == 0 {
		return nil
	}
	out := make([]FileResult, len(in))
	for i, fr := range in {
		out[i] = cloneFileResult(fr)
	}
	return out
}
