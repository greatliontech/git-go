package lfs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/iobound"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ProcessRequest describes an external LFS extension subprocess invocation
// passed to [ProgramAuthorizer] and [ProcessStreamer].
type ProcessRequest struct {
	Program    string
	Args       []string
	Env        []string
	WorkingDir string
	Role       string
}

// RunningProcess represents an active streaming LFS extension subprocess whose
// method set matches [github.com/greatliontech/git-go/host.RunningProgram] for
// zero-boilerplate composition.
type RunningProcess interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() []byte
	Wait() (exitCode int, err error)
	Close() error
}

// ProgramAuthorizer decides whether an external LFS extension [ProcessRequest]
// is permitted to execute.
type ProgramAuthorizer interface {
	AuthorizeProgram(ctx context.Context, req ProcessRequest) (bool, error)
}

// ProgramAuthorizerFunc adapts an ordinary function to [ProgramAuthorizer]. A
// nil function denies all subprocess execution.
type ProgramAuthorizerFunc func(ctx context.Context, req ProcessRequest) (bool, error)

// AuthorizeProgram invokes f(ctx, req), returning (false, nil) when f is nil.
func (f ProgramAuthorizerFunc) AuthorizeProgram(ctx context.Context, req ProcessRequest) (bool, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in ProgramAuthorizerFunc.AuthorizeProgram is misuse")
	}
	if f == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f(ctx, req)
}

// ProcessStreamer starts an authorized LFS extension subprocess.
type ProcessStreamer interface {
	StartProcess(ctx context.Context, req ProcessRequest) (RunningProcess, error)
}

// ProcessStreamerFunc adapts an ordinary function to [ProcessStreamer].
type ProcessStreamerFunc func(ctx context.Context, req ProcessRequest) (RunningProcess, error)

// StartProcess invokes f(ctx, req), failing with [*ProgramRefusedError] when f is nil.
func (f ProcessStreamerFunc) StartProcess(ctx context.Context, req ProcessRequest) (RunningProcess, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in ProcessStreamerFunc.StartProcess is misuse")
	}
	if f == nil {
		return nil, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Reason:  "nil ProcessStreamerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

// FilterDirection selects clean (working-tree to Git blob) or smudge (Git blob
// to working-tree) conversion for [FilterRequest] and [FilterDriver].
type FilterDirection uint8

const (
	// FilterClean converts working-tree file bytes into an LFS pointer.
	FilterClean FilterDirection = iota + 1
	// FilterSmudge materializes an LFS pointer into working-tree file bytes.
	FilterSmudge
)

// Valid reports whether d is a defined [FilterDirection].
func (d FilterDirection) Valid() bool {
	return d == FilterClean || d == FilterSmudge
}

// String returns "clean" or "smudge".
func (d FilterDirection) String() string {
	switch d {
	case FilterClean:
		return "clean"
	case FilterSmudge:
		return "smudge"
	default:
		return fmt.Sprintf("FilterDirection(%d)", d)
	}
}

// FilterRequest describes a single file conversion passed to [FilterDriver].
type FilterRequest struct {
	Path           string
	Direction      FilterDirection
	ComparisonOnly bool
}

// FilterDriver executes in-process clean or smudge conversion for `filter=lfs`
// without requiring a worktree session or spawning `git-lfs`.
type FilterDriver interface {
	Convert(ctx context.Context, req FilterRequest, src io.Reader) (io.ReadCloser, error)
}

// FilterDriverFunc adapts a function to [FilterDriver].
type FilterDriverFunc func(ctx context.Context, req FilterRequest, src io.Reader) (io.ReadCloser, error)

// Convert invokes f(ctx, req, src), failing with [*InvalidOptionsError] when f,
// req.Direction, or src is invalid ahead of already-raised cancellation.
func (f FilterDriverFunc) Convert(ctx context.Context, req FilterRequest, src io.Reader) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in FilterDriverFunc.Convert is misuse")
	}
	if f == nil {
		return nil, &InvalidOptionsError{Op: "filter", Option: "FilterDriverFunc", Reason: "nil FilterDriverFunc"}
	}
	if !req.Direction.Valid() {
		return nil, &InvalidOptionsError{
			Op:     "filter",
			Option: "Direction",
			Value:  req.Direction.String(),
			Reason: "unsupported filter direction",
		}
	}
	if src == nil {
		return nil, &InvalidOptionsError{Op: "filter", Option: "Input", Reason: "nil input reader"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req, src)
}

// PathSelection selects root-relative slash paths matching `Include` (or all
// paths when `Include` is empty) and matching none of `Exclude`.
type PathSelection struct {
	Include []pattern.Matcher
	Exclude []pattern.Matcher
}

// Selects reports whether path is selected by s.
func (s PathSelection) Selects(path string) bool {
	path = strings.TrimPrefix(path, "/")
	for _, ex := range s.Exclude {
		if ex != nil && ex.Match(path) {
			return false
		}
	}
	if len(s.Include) == 0 {
		return true
	}
	for _, in := range s.Include {
		if in != nil && in.Match(path) {
			return true
		}
	}
	return false
}

// DemandFetcher acquires a missing payload into the local [PayloadStore] when
// smudge fetch-on-demand is explicitly enabled.
type DemandFetcher interface {
	FetchPayload(ctx context.Context, path string, pair PayloadPair) error
}

// DemandFetcherFunc adapts a function to [DemandFetcher].
type DemandFetcherFunc func(ctx context.Context, path string, pair PayloadPair) error

// FetchPayload invokes f(ctx, path, pair), failing with [*PayloadMissingError]
// when f is nil.
func (f DemandFetcherFunc) FetchPayload(ctx context.Context, path string, pair PayloadPair) error {
	if ctx == nil {
		panic("lfs: nil context.Context in DemandFetcherFunc.FetchPayload is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return &PayloadMissingError{Op: "demand-fetch", Pair: pair, Path: path}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, path, pair)
}

// ExtensionStageFunc transforms a payload stream in memory or via streaming for
// one clean or smudge extension step without requiring program permission.
type ExtensionStageFunc func(ctx context.Context, path string, r io.Reader) ([]byte, error)

// Apply invokes f(ctx, path, r), failing with [*InvalidOptionsError] when f is nil.
func (f ExtensionStageFunc) Apply(ctx context.Context, path string, r io.Reader) ([]byte, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in ExtensionStageFunc.Apply is misuse")
	}
	if f == nil {
		return nil, &InvalidOptionsError{Op: "extension", Option: "ExtensionStageFunc", Reason: "nil ExtensionStageFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, path, r)
}

// ExtensionSpec configures one named LFS pointer extension transformation
// (`ext-<order>-<Name>`) with either in-process functions (`CleanFunc` /
// `SmudgeFunc`) or external program command strings (`CleanCommand` /
// `SmudgeCommand`, gated by `Authorizer` and `Streamer`).
type ExtensionSpec struct {
	Name          string
	Priority      int
	CleanFunc     ExtensionStageFunc
	SmudgeFunc    ExtensionStageFunc
	CleanCommand  string
	SmudgeCommand string
}

// FormatExtensionCommand splits cmd at literal ASCII spaces, uses the first
// field as the executable and the remaining fields as arguments (preserving
// empty fields and literal quotes), and substitutes `%f` with path in each
// argument without shell evaluation or re-splitting.
func FormatExtensionCommand(cmd string, path string) (exe string, args []string, ok bool) {
	if cmd == "" {
		return "", nil, false
	}
	fields := strings.Split(cmd, " ")
	if len(fields) == 0 || fields[0] == "" {
		return "", nil, false
	}
	exe = fields[0]
	if len(fields) > 1 {
		args = make([]string, len(fields)-1)
		for i, rawArg := range fields[1:] {
			args[i] = strings.ReplaceAll(rawArg, "%f", path)
		}
	}
	return exe, args, true
}

// SmudgeFallbackFinding records one recoverable smudge materialization failure
// converted into canonical pointer passthrough under `SkipDownloadErrors`.
type SmudgeFallbackFinding struct {
	Path  string
	Pair  PayloadPair
	Cause error
}

// SmudgeFallbackCollector accumulates [SmudgeFallbackFinding] records across a
// multi-file checkout or filter-process session and optionally emits per-path
// notice callbacks.
type SmudgeFallbackCollector struct {
	mu       sync.Mutex
	findings []SmudgeFallbackFinding
	onNotice func(SmudgeFallbackFinding)
}

// NewSmudgeFallbackCollector constructs an empty [*SmudgeFallbackCollector]
// with an optional per-finding notice callback.
func NewSmudgeFallbackCollector(onNotice func(SmudgeFallbackFinding)) *SmudgeFallbackCollector {
	return &SmudgeFallbackCollector{onNotice: onNotice}
}

// Record appends f to c and invokes any configured notice callback.
func (c *SmudgeFallbackCollector) Record(f SmudgeFallbackFinding) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.findings = append(c.findings, f)
	cb := c.onNotice
	c.mu.Unlock()
	if cb != nil {
		cb(f)
	}
}

// Findings returns a copy of all recorded [SmudgeFallbackFinding] values.
func (c *SmudgeFallbackCollector) Findings() []SmudgeFallbackFinding {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.findings)
}

// FilterOptions configures in-process [Clean], [Smudge], and [NewFilterDriver]
// using plain scalar fields paired with [DefaultFilterOptions].
type FilterOptions struct {
	Store               FilterPayloadStore
	Bounds              IOBounds
	ComparisonOnly      bool
	RegisterPendingRoot bool
	FetchOnDemand       bool
	Fetcher             DemandFetcher
	SkipDownloadErrors  bool
	Fallbacks           *SmudgeFallbackCollector
	Selection           PathSelection
	Extensions          []ExtensionSpec
	Authorizer          ProgramAuthorizer
	Streamer            ProcessStreamer
	WorkingDir          string
	Env                 []string
	Clock               object.Clock
}

// DefaultFilterOptions returns [FilterOptions] initialized with
// [DefaultIOBounds] and `RegisterPendingRoot: true`.
func DefaultFilterOptions() FilterOptions {
	return FilterOptions{
		Bounds:              DefaultIOBounds(),
		RegisterPendingRoot: true,
	}
}

func hasInvalidCommandChars(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// ValidateExtensions validates extension names, command templates, and ensures
// configured extension priorities are non-negative and distinct before
// conversion begins.
func ValidateExtensions(exts []ExtensionSpec) ([]ExtensionSpec, error) {
	if len(exts) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(exts)
	seenPrio := make(map[int]string, len(sorted))
	seenName := make(map[string]struct{}, len(sorted))
	for _, ext := range sorted {
		if ext.Name == "" || !utf8.ValidString(ext.Name) {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.Name",
				Value:  ext.Name,
				Reason: "invalid LFS extension name",
			}
		}
		if _, _, ok := parsePointerExtensionKey("ext-0-" + ext.Name); !ok {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.Name",
				Value:  ext.Name,
				Reason: "invalid LFS extension name",
			}
		}
		if ext.Priority < 0 {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.Priority",
				Value:  fmt.Sprintf("%d", ext.Priority),
				Reason: "extension priority must be non-negative",
			}
		}
		if ext.CleanFunc != nil && ext.CleanCommand != "" {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.Clean",
				Value:  ext.Name,
				Reason: "cannot specify both CleanFunc and CleanCommand on the same extension",
			}
		}
		if ext.SmudgeFunc != nil && ext.SmudgeCommand != "" {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.Smudge",
				Value:  ext.Name,
				Reason: "cannot specify both SmudgeFunc and SmudgeCommand on the same extension",
			}
		}
		if hasInvalidCommandChars(ext.CleanCommand) {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.CleanCommand",
				Value:  ext.Name,
				Reason: "extension clean command contains invalid UTF-8 or control characters",
			}
		}
		if hasInvalidCommandChars(ext.SmudgeCommand) {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.SmudgeCommand",
				Value:  ext.Name,
				Reason: "extension smudge command contains invalid UTF-8 or control characters",
			}
		}
		if prev, dup := seenPrio[ext.Priority]; dup {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.Priority",
				Value:  fmt.Sprintf("%d", ext.Priority),
				Reason: fmt.Sprintf("duplicate extension priority %d (%q and %q)", ext.Priority, prev, ext.Name),
			}
		}
		if _, dupName := seenName[ext.Name]; dupName {
			return nil, &InvalidOptionsError{
				Op:     "extensions",
				Option: "Extension.Name",
				Value:  ext.Name,
				Reason: "duplicate extension name",
			}
		}
		seenPrio[ext.Priority] = ext.Name
		seenName[ext.Name] = struct{}{}
	}
	slices.SortFunc(sorted, func(a, b ExtensionSpec) int {
		return cmp.Compare(a.Priority, b.Priority)
	})
	return sorted, nil
}

// CleanResult summarizes a completed [Clean] conversion.
type CleanResult struct {
	PointerBytes     []byte
	Pointer          Pointer
	Passthrough      bool
	PayloadPublished bool
	PutResult        PutPayloadResult
}

// SmudgeResult summarizes a completed [Smudge] conversion.
type SmudgeResult struct {
	Passthrough     bool
	Excluded        bool
	FetchedOnDemand bool
	UsedFallback    bool
	Fallback        *SmudgeFallbackFinding
}

func runExtensionStage(
	ctx context.Context,
	opts FilterOptions,
	ext ExtensionSpec,
	dir FilterDirection,
	path string,
	input []byte,
) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var stageFn ExtensionStageFunc
	var cmdStr string
	switch dir {
	case FilterClean:
		stageFn = ext.CleanFunc
		cmdStr = ext.CleanCommand
	case FilterSmudge:
		stageFn = ext.SmudgeFunc
		cmdStr = ext.SmudgeCommand
	}

	if stageFn != nil {
		out, err := stageFn.Apply(ctx, path, bytes.NewReader(input))
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, &ExtensionProgramFailedError{
				Path:      path,
				Direction: dir.String(),
				Extension: ext.Name,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		return out, nil
	}

	if cmdStr == "" {
		return nil, &ExtensionProgramFailedError{
			Path:      path,
			Direction: dir.String(),
			Extension: ext.Name,
			Reason:    fmt.Sprintf("extension %q has no %s transformation configured", ext.Name, dir),
		}
	}

	exe, args, ok := FormatExtensionCommand(cmdStr, path)
	if !ok {
		return nil, &ExtensionProgramFailedError{
			Path:      path,
			Direction: dir.String(),
			Extension: ext.Name,
			Reason:    fmt.Sprintf("extension %q has empty %s command", ext.Name, dir),
		}
	}

	req := ProcessRequest{
		Role:       "lfs-extension-" + dir.String(),
		Program:    exe,
		Args:       args,
		Env:        slices.Clone(opts.Env),
		WorkingDir: opts.WorkingDir,
	}
	if opts.Authorizer == nil {
		return nil, &ProgramRefusedError{
			Program: exe,
			Role:    req.Role,
			Args:    slices.Clone(args),
			Reason:  "extension program denied: no ProgramAuthorizer configured",
		}
	}
	if fn, ok := opts.Authorizer.(ProgramAuthorizerFunc); ok && fn == nil {
		return nil, &ProgramRefusedError{
			Program: exe,
			Role:    req.Role,
			Args:    slices.Clone(args),
			Reason:  "nil ProgramAuthorizerFunc",
		}
	}
	allowed, authErr := opts.Authorizer.AuthorizeProgram(ctx, req)
	if authErr != nil {
		if errors.Is(authErr, context.Canceled) || errors.Is(authErr, context.DeadlineExceeded) {
			return nil, authErr
		}
		if errors.Is(authErr, ErrProgramRefused) {
			return nil, authErr
		}
		var pr interface {
			error
			IsProgramRefusal() bool
		}
		if errors.As(authErr, &pr) && pr.IsProgramRefusal() {
			return nil, &ProgramRefusedError{
				Program: exe,
				Role:    req.Role,
				Args:    slices.Clone(args),
				Reason:  RedactDiagnostic(authErr.Error()),
				Cause:   authErr,
			}
		}
		return nil, authErr
	}
	if !allowed {
		return nil, &ProgramRefusedError{
			Program: exe,
			Role:    req.Role,
			Args:    slices.Clone(args),
			Reason:  "extension program refused by caller policy",
		}
	}
	if opts.Streamer == nil {
		return nil, &ProgramRefusedError{
			Program: exe,
			Role:    req.Role,
			Args:    slices.Clone(args),
			Reason:  "no ProcessStreamer configured for extension program",
		}
	}
	if fn, ok := opts.Streamer.(ProcessStreamerFunc); ok && fn == nil {
		return nil, &ProgramRefusedError{
			Program: exe,
			Role:    req.Role,
			Args:    slices.Clone(args),
			Reason:  "nil ProcessStreamerFunc",
		}
	}

	proc, startErr := opts.Streamer.StartProcess(ctx, req)
	if startErr != nil {
		if errors.Is(startErr, context.Canceled) || errors.Is(startErr, context.DeadlineExceeded) {
			return nil, startErr
		}
		if errors.Is(startErr, ErrProgramRefused) {
			return nil, startErr
		}
		if IsProgramRefusal(startErr) {
			return nil, &ProgramRefusedError{
				Program: exe,
				Role:    req.Role,
				Args:    slices.Clone(args),
				Reason:  RedactDiagnostic(startErr.Error()),
				Cause:   startErr,
			}
		}
		return nil, &ExtensionProgramFailedError{
			Path:      path,
			Direction: dir.String(),
			Extension: ext.Name,
			Reason:    startErr.Error(),
			Cause:     startErr,
		}
	}

	stdinW := proc.Stdin()
	stdoutR := proc.Stdout()

	var writeErr error
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		if stdinW != nil {
			_, writeErr = stdinW.Write(input)
			if cErr := stdinW.Close(); writeErr == nil {
				writeErr = cErr
			}
		}
	}()

	var outBuf bytes.Buffer
	var readErr error
	if stdoutR != nil {
		_, readErr = ConsumeAndVerifyInput(ctx, "extension-"+dir.String(), stdoutR, PayloadPair{}, opts.Bounds, &outBuf)
		_ = stdoutR.Close()
	}
	if readErr != nil {
		if stdinW != nil {
			_ = stdinW.Close()
		}
		_ = proc.Close()
	}

	var waitTimedOut bool
	var waitTimer *time.Timer
	var timerMu sync.Mutex
	if readErr == nil && opts.Bounds.IdleTimeout > 0 {
		waitTimer = time.AfterFunc(opts.Bounds.IdleTimeout, func() {
			timerMu.Lock()
			waitTimedOut = true
			timerMu.Unlock()
			if stdinW != nil {
				_ = stdinW.Close()
			}
			_ = proc.Close()
		})
	}
	var stopCancel func() bool
	var afterDone chan struct{}
	if ctx.Done() != nil {
		afterDone = make(chan struct{})
		stopCancel = context.AfterFunc(ctx, func() {
			defer close(afterDone)
			if stdinW != nil {
				_ = stdinW.Close()
			}
			_ = proc.Close()
		})
	}

	<-writeDone
	exitCode, waitErr := proc.Wait()
	_ = proc.Close()

	if waitTimer != nil {
		waitTimer.Stop()
	}
	if stopCancel != nil && !stopCancel() {
		<-afterDone
	}

	timerMu.Lock()
	didWaitTimeout := waitTimedOut
	timerMu.Unlock()
	if readErr == nil {
		if cErr := ctx.Err(); cErr != nil {
			return nil, cErr
		}
		if didWaitTimeout {
			return nil, &LimitExceededError{
				Op:        "extension-" + dir.String(),
				LimitName: "IdleTimeout",
				Limit:     opts.Bounds.IdleTimeout.Milliseconds(),
				Reason:    "extension program wait exceeded IdleTimeout",
			}
		}
	}

	boundedStderr := func() string {
		raw := proc.Stderr()
		if len(raw) > 4096 {
			raw = raw[:4096]
		}
		return RedactDiagnostic(strings.TrimSpace(string(raw)))
	}

	if readErr != nil {
		if errors.Is(readErr, context.Canceled) ||
			errors.Is(readErr, context.DeadlineExceeded) ||
			errors.Is(readErr, ErrLimitExceeded) ||
			errors.Is(readErr, ErrInvalidOptions) {
			return nil, readErr
		}
		return nil, &ExtensionProgramFailedError{
			Path:      path,
			Direction: dir.String(),
			Extension: ext.Name,
			ExitCode:  exitCode,
			HasExit:   exitCode != 0,
			Reason:    readErr.Error(),
			Cause:     readErr,
		}
	}
	if exitCode != 0 {
		return nil, &ExtensionProgramFailedError{
			Path:      path,
			Direction: dir.String(),
			Extension: ext.Name,
			ExitCode:  exitCode,
			HasExit:   true,
			Reason:    boundedStderr(),
		}
	}
	if waitErr != nil {
		if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) {
			return nil, waitErr
		}
		return nil, &ExtensionProgramFailedError{
			Path:      path,
			Direction: dir.String(),
			Extension: ext.Name,
			Reason:    waitErr.Error(),
			Cause:     waitErr,
		}
	}
	if writeErr != nil {
		return nil, &ExtensionProgramFailedError{
			Path:      path,
			Direction: dir.String(),
			Extension: ext.Name,
			Reason:    writeErr.Error(),
			Cause:     writeErr,
		}
	}
	return outBuf.Bytes(), nil
}

// Clean converts workspace content from src into canonical LFS pointer bytes
// (or passes already-recognized pointer or empty content through unchanged),
// honoring `ComparisonOnly` without touching storage and publishing non-empty
// payloads atomically before emitting pointer bytes.
func Clean(ctx context.Context, path string, src io.Reader, opts FilterOptions) (CleanResult, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in Clean is misuse")
	}
	if err := ValidateIOBounds("clean", opts.Bounds); err != nil {
		return CleanResult{}, err
	}
	sortedExts, err := ValidateExtensions(opts.Extensions)
	if err != nil {
		return CleanResult{}, err
	}
	if !opts.ComparisonOnly && opts.Store == nil {
		return CleanResult{}, &InvalidOptionsError{
			Op:     "clean",
			Option: "Store",
			Reason: "PayloadStore is required when ComparisonOnly is false",
		}
	}
	if src == nil {
		return CleanResult{}, &InvalidOptionsError{
			Op:     "clean",
			Option: "Reader",
			Reason: "nil input reader",
		}
	}
	if err := ctx.Err(); err != nil {
		return CleanResult{}, err
	}

	headIdleR := NewIdleBoundedReader(ctx, "clean", opts.Bounds.IdleTimeout, src)

	// Read up to MaxPointerBytes (1024) first to check empty or already-pointer passthrough
	// without requiring payload storage!
	var headBuf [MaxPointerBytes]byte
	headLen := 0
	hitEOF := false
	for headLen < MaxPointerBytes {
		n, rErr := headIdleR.Read(headBuf[headLen:MaxPointerBytes])
		headLen += n
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				hitEOF = true
				break
			}
			_ = headIdleR.Close()
			return CleanResult{}, rErr
		}
	}
	_ = headIdleR.Close()
	prefix := bytes.Clone(headBuf[:headLen])

	// empty content or already-recognized (<1024 byte) pointer passes through
	// unchanged!
	if hitEOF {
		if len(prefix) == 0 {
			ptr, _ := ParsePointer(nil)
			return CleanResult{
				PointerBytes: []byte{},
				Pointer:      ptr,
				Passthrough:  true,
			}, nil
		}
		if ptr, isPtr := RecognizePointer(prefix); isPtr {
			return CleanResult{
				PointerBytes: prefix,
				Pointer:      ptr,
				Passthrough:  true,
			}, nil
		}
	}

	combined := &prefixReadCloser{
		prefix: bytes.NewReader(prefix),
		rest:   src,
	}

	var extRecords []ExtensionRecord
	var finalPair PayloadPair
	var putRes PutPayloadResult
	var published bool

	if len(sortedExts) > 0 {
		var rawBuf bytes.Buffer
		inPair, cErr := ConsumeAndVerifyInput(ctx, "clean", combined, PayloadPair{}, opts.Bounds, &rawBuf)
		if cErr != nil {
			return CleanResult{}, cErr
		}
		curBytes := rawBuf.Bytes()
		curPair := inPair
		order := 0
		for _, ext := range sortedExts {
			nextBytes, eErr := runExtensionStage(ctx, opts, ext, FilterClean, path, curBytes)
			if eErr != nil {
				return CleanResult{}, eErr
			}
			nextPair, hErr := HashBytes(nextBytes)
			if hErr != nil {
				return CleanResult{}, hErr
			}
			// record only steps whose input and output digests differ!
			if nextPair.OID != curPair.OID {
				extRecords = append(extRecords, ExtensionRecord{
					Priority: order,
					Name:     ext.Name,
					InputOID: curPair.OID,
				})
				order++
			}
			curBytes = nextBytes
			curPair = nextPair
		}
		finalPair = curPair
		// Validate pointer encoding BEFORE storing payload if ComparisonOnly or oversized pointer!
		if _, pErr := EncodePointer(finalPair.OID, finalPair.Size, extRecords); pErr != nil {
			return CleanResult{}, pErr
		}
		if !opts.ComparisonOnly && finalPair.Size > 0 {
			now := time.Now().UTC()
			if opts.Clock != nil {
				now = opts.Clock.Now().UTC()
			}
			pRes, pErr := opts.Store.PutPayload(ctx, bytes.NewReader(curBytes), PutPayloadOptions{
				Expected:            finalPair,
				Bounds:              opts.Bounds,
				RegisterPendingRoot: opts.RegisterPendingRoot,
				Now:                 now,
			})
			if pErr != nil {
				return CleanResult{}, pErr
			}
			putRes = pRes
			published = true
		}
	} else if opts.ComparisonOnly {
		// compute identical pointer bytes while writing nothing!
		pair, cErr := ConsumeAndVerifyInput(ctx, "clean", combined, PayloadPair{}, opts.Bounds, nil)
		if cErr != nil {
			return CleanResult{}, cErr
		}
		finalPair = pair
	} else {
		now := time.Now().UTC()
		if opts.Clock != nil {
			now = opts.Clock.Now().UTC()
		}
		pRes, pErr := opts.Store.PutPayload(ctx, combined, PutPayloadOptions{
			Bounds:              opts.Bounds,
			RegisterPendingRoot: opts.RegisterPendingRoot,
			Now:                 now,
		})
		if pErr != nil {
			return CleanResult{}, pErr
		}
		finalPair = pRes.Pair
		putRes = pRes
		published = finalPair.Size > 0
	}

	ptrBytes, err := EncodePointer(finalPair.OID, finalPair.Size, extRecords)
	if err != nil {
		return CleanResult{}, err
	}
	parsedPtr, err := ParsePointer(ptrBytes)
	if err != nil {
		return CleanResult{}, err
	}
	return CleanResult{
		PointerBytes:     ptrBytes,
		Pointer:          parsedPtr,
		PayloadPublished: published,
		PutResult:        putRes,
	}, nil
}

func isFatalForSmudgeFallback(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrInvalidOptions) ||
		errors.Is(err, ErrProgramRefused) ||
		errors.Is(err, urlpolicy.ErrURLRefused) ||
		errors.Is(err, urlpolicy.ErrInvalidURL) ||
		errors.Is(err, credential.ErrCleartextRefused) ||
		errors.Is(err, credential.ErrServerUnverified) ||
		errors.Is(err, credential.ErrInvalidCredential) ||
		errors.Is(err, credential.ErrProgramRefused) {
		return true
	}
	return matchesErrorTree(err, func(e error) bool {
		if pr, ok := e.(interface{ IsProgramRefusal() bool }); ok && pr.IsProgramRefusal() {
			return true
		}
		if su, ok := e.(interface{ IsServerUnverified() bool }); ok && su.IsServerUnverified() {
			return true
		}
		if ic, ok := e.(interface{ IsInvalidClientRequest() bool }); ok && ic.IsInvalidClientRequest() {
			return true
		}
		return false
	})
}

// Smudge materializes workspace file content from src into dst, passing
// non-pointer bytes through untouched, honoring `Selection` (returning original
// pointer bytes when excluded), materializing zero-size pointers without store
// or network access, supporting explicit `FetchOnDemand` and
// `SkipDownloadErrors` fallback, and verifying inverse extension outputs
// against recorded pointer digests.
func Smudge(ctx context.Context, path string, src io.Reader, dst io.Writer, opts FilterOptions) (SmudgeResult, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in Smudge is misuse")
	}
	if err := ValidateIOBounds("smudge", opts.Bounds); err != nil {
		return SmudgeResult{}, err
	}
	validatedExts, err := ValidateExtensions(opts.Extensions)
	if err != nil {
		return SmudgeResult{}, err
	}
	if src == nil {
		return SmudgeResult{}, &InvalidOptionsError{Op: "smudge", Option: "Reader", Reason: "nil input reader"}
	}
	if dst == nil {
		return SmudgeResult{}, &InvalidOptionsError{Op: "smudge", Option: "Writer", Reason: "nil output writer"}
	}
	if err := ctx.Err(); err != nil {
		return SmudgeResult{}, err
	}

	idleSrc := NewIdleBoundedReader(ctx, "smudge", opts.Bounds.IdleTimeout, src)
	defer func() { _ = idleSrc.Close() }()

	var headBuf [MaxPointerBytes]byte
	headLen := 0
	hitEOF := false
	for headLen < MaxPointerBytes {
		n, rErr := idleSrc.Read(headBuf[headLen:MaxPointerBytes])
		headLen += n
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				hitEOF = true
				break
			}
			return SmudgeResult{}, rErr
		}
	}
	prefix := headBuf[:headLen]

	// Non-pointer content (>= 1024 bytes or non-matching grammar) passes straight
	// through without payload/network access!
	if !hitEOF {
		if _, wErr := dst.Write(prefix); wErr != nil {
			return SmudgeResult{}, wErr
		}
		if _, cErr := io.Copy(dst, idleSrc); cErr != nil {
			return SmudgeResult{}, cErr
		}
		return SmudgeResult{Passthrough: true}, nil
	}

	if len(prefix) == 0 {
		// Empty input -> empty output.
		return SmudgeResult{}, nil
	}

	ptr, isPtr := RecognizePointer(prefix)
	if !isPtr {
		if _, wErr := dst.Write(prefix); wErr != nil {
			return SmudgeResult{}, wErr
		}
		return SmudgeResult{Passthrough: true}, nil
	}

	// excluded paths return original pointer bytes even when cached or zero-size!
	if !opts.Selection.Selects(path) {
		if _, wErr := dst.Write(ptr.RawBytes()); wErr != nil {
			return SmudgeResult{}, wErr
		}
		return SmudgeResult{Excluded: true}, nil
	}

	// size-0 pointer materializes as empty bytes without store or network access!
	if ptr.IsZeroSize() {
		return SmudgeResult{}, nil
	}

	if opts.Store == nil {
		return SmudgeResult{}, &InvalidOptionsError{
			Op:     "smudge",
			Option: "Store",
			Reason: "PayloadStore is required to smudge positive-size LFS pointers",
		}
	}

	pair := ptr.Pair()
	if err := pair.ValidateForStorage("smudge"); err != nil {
		return SmudgeResult{}, err
	}
	if err := CheckKnownSizeAdmission("smudge", pair.Size, opts.Bounds); err != nil {
		return handleSmudgeFailure(path, ptr, dst, opts, err)
	}

	extMap := make(map[string]ExtensionSpec, len(validatedExts))
	for _, ext := range validatedExts {
		extMap[ext.Name] = ext
	}

	// Check local presence or fetch on demand.
	var fetched bool
	hasLocal, err := opts.Store.HasPayload(ctx, pair)
	if err != nil {
		return handleSmudgeFailure(path, ptr, dst, opts, err)
	}
	if !hasLocal {
		if !opts.FetchOnDemand {
			return handleSmudgeFailure(path, ptr, dst, opts, &PayloadMissingError{
				Op:   "smudge",
				Pair: pair,
				Path: path,
			})
		}
		if opts.Fetcher == nil {
			return SmudgeResult{}, &InvalidOptionsError{
				Op:     "smudge",
				Option: "Fetcher",
				Reason: "DemandFetcher is required when FetchOnDemand is true",
			}
		}
		if fErr := opts.Fetcher.FetchPayload(ctx, path, pair); fErr != nil {
			return handleSmudgeFailure(path, ptr, dst, opts, fErr)
		}
		fetched = true
	}

	ptrExts := ptr.Extensions()
	if len(ptrExts) == 0 {
		// When SkipDownloadErrors is true, buffer and verify the payload before
		// writing to dst so dst never receives partial payload bytes ahead of
		// fallback pointer bytes.
		rc, oErr := opts.Store.OpenPayload(ctx, pair, opts.Bounds)
		if oErr != nil {
			return handleSmudgeFailure(path, ptr, dst, opts, oErr)
		}
		if opts.SkipDownloadErrors {
			data, rErr := io.ReadAll(rc)
			_ = rc.Close()
			if rErr != nil {
				return handleSmudgeFailure(path, ptr, dst, opts, rErr)
			}
			if _, wErr := dst.Write(data); wErr != nil {
				// Output stream failure is ALWAYS fatal!
				return SmudgeResult{}, wErr
			}
			return SmudgeResult{FetchedOnDemand: fetched}, nil
		}
		_, copyErr := io.Copy(dst, rc)
		closeErr := rc.Close()
		if copyErr != nil {
			return SmudgeResult{}, copyErr
		}
		if closeErr != nil {
			return SmudgeResult{}, closeErr
		}
		return SmudgeResult{FetchedOnDemand: fetched}, nil
	}

	// Pointer carries extension records: verify all required inverses BEFORE
	// streaming, read verified stored payload, and apply inverse stages in REVERSE
	// pointer order!
	rc, oErr := opts.Store.OpenPayload(ctx, pair, opts.Bounds)
	if oErr != nil {
		return handleSmudgeFailure(path, ptr, dst, opts, oErr)
	}
	curBytes, rErr := io.ReadAll(rc)
	_ = rc.Close()
	if rErr != nil {
		return handleSmudgeFailure(path, ptr, dst, opts, rErr)
	}

	for i := len(ptrExts) - 1; i >= 0; i-- {
		rec := ptrExts[i]
		spec, configured := extMap[rec.Name]
		if !configured {
			return handleSmudgeFailure(path, ptr, dst, opts, &ExtensionUnavailableError{
				Path:      path,
				Extension: rec.Name,
				Priority:  rec.Priority,
			})
		}
		outBytes, sErr := runExtensionStage(ctx, opts, spec, FilterSmudge, path, curBytes)
		if sErr != nil {
			return handleSmudgeFailure(path, ptr, dst, opts, sErr)
		}
		outPair, hErr := HashBytes(outBytes)
		if hErr != nil {
			return SmudgeResult{}, hErr
		}
		if outPair.OID != rec.InputOID {
			return handleSmudgeFailure(path, ptr, dst, opts, &PayloadCorruptError{
				Op:           "smudge-extension",
				Path:         path,
				Expected:     PayloadPair{OID: rec.InputOID, Size: outPair.Size},
				ActualOID:    outPair.OID,
				HasActualOID: true,
				Reason:       fmt.Sprintf("extension %q output digest mismatch", rec.Name),
			})
		}
		curBytes = outBytes
	}

	if _, wErr := dst.Write(curBytes); wErr != nil {
		return SmudgeResult{}, wErr
	}
	return SmudgeResult{FetchedOnDemand: fetched}, nil
}

// HandleSmudgeFallback applies [FilterOptions.SkipDownloadErrors] fallback
// rules for a failed smudge of ptr at path, returning cause unchanged when
// SkipDownloadErrors is false or cause is a fatal policy/verification/options
// failure, otherwise writing canonical pointer bytes to dst and recording the
// fallback finding.
func HandleSmudgeFallback(path string, ptr Pointer, dst io.Writer, opts FilterOptions, cause error) (SmudgeResult, error) {
	if dst == nil {
		return SmudgeResult{}, &InvalidOptionsError{
			Op:     "smudge",
			Option: "Writer",
			Reason: "nil output writer",
		}
	}
	if cause == nil {
		return SmudgeResult{}, nil
	}
	return handleSmudgeFailure(path, ptr, dst, opts, cause)
}

func handleSmudgeFailure(path string, ptr Pointer, dst io.Writer, opts FilterOptions, cause error) (SmudgeResult, error) {
	if !opts.SkipDownloadErrors || isFatalForSmudgeFallback(cause) {
		return SmudgeResult{}, cause
	}
	// emit canonical pointer bytes and record finding!
	canonBytes, err := EncodePointer(ptr.OID(), ptr.Size(), ptr.Extensions())
	if err != nil {
		return SmudgeResult{}, err
	}
	if _, wErr := dst.Write(canonBytes); wErr != nil {
		// Output stream failure remains fatal.
		return SmudgeResult{}, wErr
	}
	finding := SmudgeFallbackFinding{
		Path:  path,
		Pair:  ptr.Pair(),
		Cause: cause,
	}
	if opts.Fallbacks != nil {
		opts.Fallbacks.Record(finding)
	}
	return SmudgeResult{
		UsedFallback: true,
		Fallback:     &finding,
	}, nil
}

type lfsFilterDriver struct {
	opts FilterOptions
}

func (d lfsFilterDriver) Convert(ctx context.Context, req FilterRequest, src io.Reader) (io.ReadCloser, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in FilterDriver.Convert is misuse")
	}
	switch req.Direction {
	case FilterClean:
		callOpts := d.opts
		if req.ComparisonOnly {
			callOpts.ComparisonOnly = true
		}
		res, err := Clean(ctx, req.Path, src, callOpts)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(res.PointerBytes)), nil
	case FilterSmudge:
		var out bytes.Buffer
		if _, err := Smudge(ctx, req.Path, src, &out, d.opts); err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(out.Bytes())), nil
	default:
		return nil, &InvalidOptionsError{
			Op:     "filter",
			Option: "Direction",
			Value:  req.Direction.String(),
			Reason: "unsupported filter direction",
		}
	}
}

// NewFilterDriver adapts [Clean] and [Smudge] into an in-process [FilterDriver]
// usable with content-conversion pipelines without spawning `git-lfs`.
func NewFilterDriver(opts FilterOptions) (FilterDriver, error) {
	if err := ValidateIOBounds("filter", opts.Bounds); err != nil {
		return nil, err
	}
	if _, err := ValidateExtensions(opts.Extensions); err != nil {
		return nil, err
	}
	cloned := opts
	cloned.Extensions = slices.Clone(opts.Extensions)
	cloned.Env = slices.Clone(opts.Env)
	cloned.Selection = PathSelection{
		Include: slices.Clone(opts.Selection.Include),
		Exclude: slices.Clone(opts.Selection.Exclude),
	}
	return lfsFilterDriver{opts: cloned}, nil
}

type prefixReadCloser struct {
	prefix *bytes.Reader
	rest   io.Reader
}

func (p *prefixReadCloser) Read(b []byte) (int, error) {
	if p.prefix != nil && p.prefix.Len() > 0 {
		n, err := p.prefix.Read(b)
		if err == io.EOF {
			p.prefix = nil
			err = nil
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
	return p.rest.Read(b)
}

func (p *prefixReadCloser) SetReadDeadline(t time.Time) error {
	if rds, ok := p.rest.(iobound.ReadDeadlineSetter); ok {
		return rds.SetReadDeadline(t)
	}
	return errors.New("SetReadDeadline unsupported")
}

func (p *prefixReadCloser) Close() error {
	if rc, ok := p.rest.(io.Closer); ok {
		return rc.Close()
	}
	return nil
}
