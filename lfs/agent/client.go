package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

// ProcessRequest describes a custom transfer agent subprocess launch request
// without importing `os/exec` inside `lfs/agent`.
type ProcessRequest struct {
	Agent       string
	Program     string
	Args        []string
	Env         []string
	WorkingDir  string
	WorkerIndex int
}

// RunningProcess represents one active custom transfer agent worker process.
type RunningProcess interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() io.Reader
	Wait() (exitCode int, err error)
	Close() error
}

// ProcessAuthorizer gates custom transfer agent subprocess execution.
type ProcessAuthorizer interface {
	AuthorizeProcess(ctx context.Context, req ProcessRequest) (bool, error)
}

// ProcessAuthorizerFunc adapts a plain function to [ProcessAuthorizer]. A nil
// function denies all subprocess starts.
type ProcessAuthorizerFunc func(ctx context.Context, req ProcessRequest) (bool, error)

// AuthorizeProcess invokes f(ctx, req), returning `(false, nil)` when f is nil.
func (f ProcessAuthorizerFunc) AuthorizeProcess(ctx context.Context, req ProcessRequest) (bool, error) {
	if ctx == nil {
		panic("lfs/agent: nil context.Context in ProcessAuthorizerFunc.AuthorizeProcess is misuse")
	}
	if f == nil {
		return false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f(ctx, req)
}

// ProcessStarter starts an authorized custom transfer agent worker process.
type ProcessStarter interface {
	StartProcess(ctx context.Context, req ProcessRequest) (RunningProcess, error)
}

// ProcessStarterFunc adapts a plain function to [ProcessStarter].
type ProcessStarterFunc func(ctx context.Context, req ProcessRequest) (RunningProcess, error)

// StartProcess invokes f(ctx, req), failing with [*ProgramRefusedError] when f is nil.
func (f ProcessStarterFunc) StartProcess(ctx context.Context, req ProcessRequest) (RunningProcess, error) {
	if ctx == nil {
		panic("lfs/agent: nil context.Context in ProcessStarterFunc.StartProcess is misuse")
	}
	if f == nil {
		return nil, &ProgramRefusedError{
			Agent:   req.Agent,
			Program: req.Program,
			Args:    slices.Clone(req.Args),
			Reason:  "nil ProcessStarterFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

// ProgressCallback receives validated per-item progress notifications.
type ProgressCallback func(ev ProgressEvent)

// StderrCallback receives bounded, redacted diagnostic lines read from an
// agent's stderr stream.
type StderrCallback func(agentName string, workerIndex int, line string)

// TerminateFinding records a non-zero agent exit status observed after a normal
// `{"event":"terminate"}` shutdown without failing completed item transfers.
type TerminateFinding struct {
	Agent       string
	WorkerIndex int
	ExitCode    int
	Stderr      string
	Err         error
}

// ItemOutcome records the per-item transfer outcome returned by [RunBatch].
type ItemOutcome struct {
	Index        int
	OID          string
	Size         int64
	Succeeded    bool
	DownloadPath string // set on successful download
	Err          error
}

// BatchOptions configures [RunBatch] using plain scalar fields paired with
// [DefaultBatchOptions].
type BatchOptions struct {
	AgentName          string
	Program            string
	Args               []string
	Env                []string
	WorkingDir         string
	Operation          Operation
	Remote             string
	Concurrent         bool
	Concurrency        int
	StandaloneFileWire bool
	Bounds             Bounds
	Items              []ItemRequest
	Authorizer         ProcessAuthorizer
	Starter            ProcessStarter
	OnProgress         ProgressCallback
	OnStderr           StderrCallback
}

// DefaultBatchOptions returns [BatchOptions] initialized with
// `Concurrent: true`, `Concurrency: 8`, and [DefaultBounds].
func DefaultBatchOptions() BatchOptions {
	return BatchOptions{
		Concurrent:  true,
		Concurrency: 8,
		Bounds:      DefaultBounds(),
	}
}

// BatchResult summarizes a completed [RunBatch] execution.
type BatchResult struct {
	WorkersStarted    int
	Outcomes          []ItemOutcome
	TerminateFindings []TerminateFinding
}

// RunBatch executes `opts.Items` across a bounded pool of custom transfer agent
// worker processes (`1` worker when `Concurrent` is false or
// `StandaloneFileWire` is true, and up to `opts.Concurrency` workers
// otherwise), assigning at most one active item per worker at a time and
// retaining established per-item outcomes and post-terminate exit findings.
func RunBatch(ctx context.Context, opts BatchOptions) (BatchResult, error) {
	if ctx == nil {
		panic("lfs/agent: nil context.Context in RunBatch is misuse")
	}
	if err := ValidateBounds("batch", opts.Bounds); err != nil {
		return BatchResult{}, err
	}
	if opts.AgentName == "" {
		return BatchResult{}, &InvalidOptionsError{Op: "batch", Option: "AgentName", Reason: "AgentName is required"}
	}
	if opts.Program == "" {
		return BatchResult{}, &InvalidOptionsError{Op: "batch", Option: "Program", Reason: "Program executable is required"}
	}
	if !opts.Operation.Valid() {
		return BatchResult{}, &InvalidOptionsError{Op: "batch", Option: "Operation", Value: string(opts.Operation), Reason: "Operation must be upload or download"}
	}
	if opts.Remote == "" {
		return BatchResult{}, &InvalidOptionsError{Op: "batch", Option: "Remote", Reason: "Remote is required"}
	}
	if opts.Concurrency < 0 {
		return BatchResult{}, &InvalidOptionsError{Op: "batch", Option: "Concurrency", Reason: "Concurrency must be non-negative"}
	}
	if opts.StandaloneFileWire && opts.Concurrent {
		return BatchResult{}, &InvalidOptionsError{
			Op:     "batch",
			Option: "Concurrent",
			Value:  "true",
			Reason: "StandaloneFileWire requires Concurrent=false",
		}
	}
	if len(opts.Items) > 0 && opts.Concurrency == 0 {
		return BatchResult{}, &LimitExceededError{
			Op:          "batch",
			LimitName:   "Concurrency",
			Limit:       0,
			Observed:    int64(len(opts.Items)),
			HasObserved: true,
			Reason:      "Concurrency=0 admits no non-empty agent transfers",
		}
	}

	// Validate all item requests (including UTF-8 upload paths) BEFORE starting any
	// process!
	encodedItems := make([][]byte, len(opts.Items))
	for i, it := range opts.Items {
		it.Event = opts.Operation
		line, err := FormatItemRequestLine(it)
		if err != nil {
			return BatchResult{}, err
		}
		if int64(len(line)) > opts.Bounds.MaxLineBytes {
			return BatchResult{}, &LimitExceededError{
				Op:          "batch",
				LimitName:   "MaxLineBytes",
				Limit:       opts.Bounds.MaxLineBytes,
				Observed:    int64(len(line)),
				HasObserved: true,
				Reason:      "item request line exceeds MaxLineBytes",
			}
		}
		encodedItems[i] = line
	}

	initLine, err := FormatInitLine(InitRequest{
		Operation:           opts.Operation,
		Remote:              opts.Remote,
		Concurrent:          opts.Concurrent,
		ConcurrentTransfers: opts.Concurrency,
	}, opts.StandaloneFileWire)
	if err != nil {
		return BatchResult{}, err
	}
	if int64(len(initLine)) > opts.Bounds.MaxLineBytes {
		return BatchResult{}, &LimitExceededError{
			Op:          "batch",
			LimitName:   "MaxLineBytes",
			Limit:       opts.Bounds.MaxLineBytes,
			Observed:    int64(len(initLine)),
			HasObserved: true,
			Reason:      "init line exceeds MaxLineBytes",
		}
	}

	if err := ctx.Err(); err != nil {
		return BatchResult{}, err
	}
	if len(opts.Items) == 0 {
		return BatchResult{}, nil
	}

	workerCount := 1
	if opts.Concurrent && !opts.StandaloneFileWire {
		workerCount = min(opts.Concurrency, len(opts.Items))
	}

	outcomes := make([]ItemOutcome, len(opts.Items))
	for i, it := range opts.Items {
		outcomes[i] = ItemOutcome{
			Index: i,
			OID:   it.OID,
			Size:  it.Size,
		}
	}

	jobCh := make(chan int, len(opts.Items))
	for i := range opts.Items {
		jobCh <- i
	}
	close(jobCh)

	var (
		mu       sync.Mutex
		findings []TerminateFinding
		fatalErr error
		started  int
	)
	recordFatal := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		if fatalErr == nil {
			fatalErr = err
		}
		mu.Unlock()
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	var wg sync.WaitGroup
	for wIdx := 0; wIdx < workerCount; wIdx++ {
		workerIndex := wIdx
		wg.Add(1)
		go func() {
			defer wg.Done()
			runAgentWorker(
				workerCtx,
				cancelWorkers,
				workerIndex,
				opts,
				initLine,
				encodedItems,
				jobCh,
				outcomes,
				&mu,
				&started,
				&findings,
				recordFatal,
			)
		}()
	}
	wg.Wait()

	// Ensure every unstarted item receives an explicit error when the worker pool
	// stopped early due to cancellation, refusal, or fatal worker abort.
	for i := range outcomes {
		if !outcomes[i].Succeeded && outcomes[i].Err == nil {
			fallback := fatalErr
			if fallback == nil {
				fallback = ctx.Err()
			}
			if fallback == nil {
				for _, o := range outcomes {
					if o.Err != nil {
						fallback = o.Err
						break
					}
				}
			}
			if fallback == nil {
				fallback = &FailedError{
					Op:      opts.Operation.String(),
					Phase:   "schedule",
					Agent:   opts.AgentName,
					OID:     opts.Items[i].OID,
					Size:    opts.Items[i].Size,
					Message: "agent worker pool stopped before item completed",
				}
			}
			outcomes[i].Err = fallback
		}
	}

	res := BatchResult{
		WorkersStarted:    started,
		Outcomes:          outcomes,
		TerminateFindings: findings,
	}

	if fatalErr != nil {
		return res, fatalErr
	}
	for _, out := range outcomes {
		if out.Err != nil {
			return res, out.Err
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	return res, nil
}

func runAgentWorker(
	ctx context.Context,
	cancelPool context.CancelFunc,
	workerIndex int,
	opts BatchOptions,
	initLine []byte,
	encodedItems [][]byte,
	jobCh <-chan int,
	outcomes []ItemOutcome,
	mu *sync.Mutex,
	started *int,
	findings *[]TerminateFinding,
	recordFatal func(error),
) {
	if err := ctx.Err(); err != nil {
		recordFatal(err)
		return
	}

	procReq := ProcessRequest{
		Agent:       opts.AgentName,
		Program:     opts.Program,
		Args:        slices.Clone(opts.Args),
		Env:         slices.Clone(opts.Env),
		WorkingDir:  opts.WorkingDir,
		WorkerIndex: workerIndex,
	}

	// Check program permission BEFORE each process start!
	if opts.Authorizer == nil {
		err := &ProgramRefusedError{
			Agent:   opts.AgentName,
			Program: opts.Program,
			Args:    slices.Clone(opts.Args),
			Reason:  "agent execution denied: no ProcessAuthorizer configured",
		}
		recordFatal(err)
		cancelPool()
		return
	}
	if fn, ok := opts.Authorizer.(ProcessAuthorizerFunc); ok && fn == nil {
		err := &ProgramRefusedError{
			Agent:   opts.AgentName,
			Program: opts.Program,
			Args:    slices.Clone(opts.Args),
			Reason:  "nil ProcessAuthorizerFunc",
		}
		recordFatal(err)
		cancelPool()
		return
	}
	allowed, authErr := opts.Authorizer.AuthorizeProcess(ctx, procReq)
	if authErr != nil {
		if !errors.Is(authErr, context.Canceled) &&
			!errors.Is(authErr, context.DeadlineExceeded) &&
			!errors.Is(authErr, ErrProgramRefused) {
			authErr = &ProgramRefusedError{
				Agent:   opts.AgentName,
				Program: opts.Program,
				Args:    slices.Clone(opts.Args),
				Reason:  authErr.Error(),
				Cause:   authErr,
			}
		}
		recordFatal(authErr)
		cancelPool()
		return
	}
	if !allowed {
		err := &ProgramRefusedError{
			Agent:   opts.AgentName,
			Program: opts.Program,
			Args:    slices.Clone(opts.Args),
			Reason:  "agent execution denied by caller policy",
		}
		recordFatal(err)
		cancelPool()
		return
	}
	if opts.Starter == nil {
		err := &ProgramRefusedError{
			Agent:   opts.AgentName,
			Program: opts.Program,
			Args:    slices.Clone(opts.Args),
			Reason:  "no ProcessStarter configured",
		}
		recordFatal(err)
		cancelPool()
		return
	}
	if fn, ok := opts.Starter.(ProcessStarterFunc); ok && fn == nil {
		err := &ProgramRefusedError{
			Agent:   opts.AgentName,
			Program: opts.Program,
			Args:    slices.Clone(opts.Args),
			Reason:  "nil ProcessStarterFunc",
		}
		recordFatal(err)
		cancelPool()
		return
	}

	proc, startErr := opts.Starter.StartProcess(ctx, procReq)
	if startErr != nil {
		if !errors.Is(startErr, context.Canceled) &&
			!errors.Is(startErr, context.DeadlineExceeded) &&
			!errors.Is(startErr, ErrProgramRefused) &&
			!errors.Is(startErr, ErrLimitExceeded) {
			var crossRefusal interface{ IsProgramRefusal() bool }
			if errors.As(startErr, &crossRefusal) && crossRefusal.IsProgramRefusal() {
				startErr = &ProgramRefusedError{
					Agent:   opts.AgentName,
					Program: opts.Program,
					Args:    slices.Clone(opts.Args),
					Reason:  startErr.Error(),
					Cause:   startErr,
				}
			} else {
				startErr = &FailedError{
					Op:      "start",
					Phase:   "start",
					Agent:   opts.AgentName,
					Message: startErr.Error(),
					Cause:   startErr,
				}
			}
		}
		recordFatal(startErr)
		cancelPool()
		return
	}
	mu.Lock()
	*started++
	mu.Unlock()

	stdin := proc.Stdin()
	stdout := proc.Stdout()
	stderrR := proc.Stderr()

	var stderrBuf bytes.Buffer
	var stderrErr error
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		stderrErr = drainBoundedStderr(stderrR, opts.Bounds.MaxStderrBytes, opts.AgentName, workerIndex, opts.OnStderr, &stderrBuf)
	}()

	var lr *LineReader
	forceShutdown := func() (int, bool) {
		if stdin != nil {
			_ = stdin.Close()
		}
		if stdout != nil {
			_ = stdout.Close()
		}
		if ctx.Err() != nil || opts.Bounds.TerminateTimeout <= 0 {
			_ = proc.Close()
		}
		code, wErr := waitBounded(ctx, proc, opts.Bounds.TerminateTimeout)
		_ = proc.Close()
		lr.closeAndJoin()
		if c, ok := stderrR.(io.Closer); ok {
			_ = c.Close()
		}
		<-stderrDone
		return code, wErr == nil
	}

	var err error
	lr, err = NewLineReader(stdout, opts.Bounds)
	if err != nil {
		_, _ = forceShutdown()
		recordFatal(err)
		cancelPool()
		return
	}

	var bytesWritten int64
	writeStdin := func(line []byte) error {
		if stdin == nil {
			return &FailedError{Op: "write", Phase: "write", Agent: opts.AgentName, Message: "nil agent stdin"}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if opts.Bounds.IdleTimeout <= 0 {
			return &LimitExceededError{
				Op:        "write",
				LimitName: "IdleTimeout",
				Limit:     0,
				Reason:    "zero IdleTimeout permits no waiting on agent stdin",
			}
		}
		if bytesWritten+int64(len(line)) > opts.Bounds.MaxTotalBytes {
			return &LimitExceededError{
				Op:          "write",
				LimitName:   "MaxTotalBytes",
				Limit:       opts.Bounds.MaxTotalBytes,
				Observed:    bytesWritten + int64(len(line)),
				HasObserved: true,
				Reason:      "agent stdin exceeded MaxTotalBytes",
			}
		}

		var (
			wTimedOut  bool
			wTimerMu   sync.Mutex
			wTimer     *time.Timer
			stopCancel func() bool
			afterDone  chan struct{}
		)
		if opts.Bounds.IdleTimeout > 0 {
			wTimer = time.AfterFunc(opts.Bounds.IdleTimeout, func() {
				wTimerMu.Lock()
				wTimedOut = true
				wTimerMu.Unlock()
				_ = stdin.Close()
				_ = proc.Close()
			})
		}
		if ctx.Done() != nil {
			afterDone = make(chan struct{})
			stopCancel = context.AfterFunc(ctx, func() {
				defer close(afterDone)
				_ = stdin.Close()
				_ = proc.Close()
			})
		}
		n, wErr := stdin.Write(line)
		if wTimer != nil {
			wTimer.Stop()
		}
		if stopCancel != nil && !stopCancel() {
			<-afterDone
		}
		bytesWritten += int64(n)
		if wErr != nil {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			wTimerMu.Lock()
			didTimeout := wTimedOut
			wTimerMu.Unlock()
			if didTimeout {
				return &LimitExceededError{
					Op:        "write",
					LimitName: "IdleTimeout",
					Limit:     opts.Bounds.IdleTimeout.Milliseconds(),
					Reason:    "agent stdin write exceeded IdleTimeout",
				}
			}
			return &FailedError{Op: "write", Phase: "write", Agent: opts.AgentName, Message: wErr.Error(), Cause: wErr}
		}
		return nil
	}

	// Step 1: Send `init` and read `{}` or `{error}` BEFORE sending any item.
	if err := writeStdin(initLine); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrLimitExceeded) {
			if earlyReply, earlyEOF, rErr := lr.ReadObjectLine(ctx, opts.AgentName); rErr == nil && !earlyEOF {
				if errRaw, hasErr := earlyReply["error"]; hasErr {
					wErr, dErr := decodeWireErrorField(errRaw, opts.AgentName)
					_, _ = forceShutdown()
					if dErr != nil {
						recordFatal(dErr)
					} else if wErr != nil {
						recordFatal(&FailedError{
							Op:      "init",
							Phase:   "init",
							Agent:   opts.AgentName,
							Code:    wErr.Code,
							HasCode: wErr.HasCode,
							Message: wErr.Message,
						})
					} else {
						recordFatal(&FailedError{Op: "init", Phase: "init", Agent: opts.AgentName, Message: "invalid init error reply"})
					}
					cancelPool()
					return
				}
			}
		}
		exitCode, hasExit := forceShutdown()
		var af *FailedError
		if hasExit && errors.As(err, &af) {
			af.Phase = "init"
			af.ExitCode = exitCode
			af.HasExitCode = true
		}
		recordFatal(err)
		cancelPool()
		return
	}
	initReply, eof, err := lr.ReadObjectLine(ctx, opts.AgentName)
	if err != nil {
		_, _ = forceShutdown()
		recordFatal(err)
		cancelPool()
		return
	}
	if eof {
		exitCode, hasExit := forceShutdown()
		recordFatal(&FailedError{
			Op:          "init",
			Phase:       "init",
			Agent:       opts.AgentName,
			ExitCode:    exitCode,
			HasExitCode: hasExit,
			Message:     "agent exited before init reply",
		})
		cancelPool()
		return
	}
	if errRaw, hasErr := initReply["error"]; hasErr {
		wErr, dErr := decodeWireErrorField(errRaw, opts.AgentName)
		_, _ = forceShutdown()
		if dErr != nil {
			recordFatal(dErr)
		} else if wErr != nil {
			recordFatal(&FailedError{
				Op:      "init",
				Phase:   "init",
				Agent:   opts.AgentName,
				Code:    wErr.Code,
				HasCode: wErr.HasCode,
				Message: wErr.Message,
			})
		} else {
			recordFatal(&FailedError{Op: "init", Phase: "init", Agent: opts.AgentName, Message: "invalid init error reply"})
		}
		cancelPool()
		return
	}
	if len(initReply) != 0 {
		// Successful init replies are an empty JSON object (`{}`); reject an
		// unexpected `event` field in place of `{}`.
		if _, hasEv := initReply["event"]; hasEv {
			_, _ = forceShutdown()
			recordFatal(&FailedError{Op: "init", Phase: "init", Agent: opts.AgentName, Message: "unexpected event field in init reply"})
			cancelPool()
			return
		}
	}

	// Step 2: Process items sequentially on this worker (`1` active item per
	// worker).
	healthy := true
	var prematureExitTarget *FailedError
	for {
		if err := ctx.Err(); err != nil {
			recordFatal(err)
			healthy = false
			break
		}
		idx, ok := <-jobCh
		if !ok {
			break
		}
		if err := ctx.Err(); err != nil {
			mu.Lock()
			outcomes[idx].Err = err
			mu.Unlock()
			recordFatal(err)
			healthy = false
			break
		}

		item := opts.Items[idx]
		if err := writeStdin(encodedItems[idx]); err != nil {
			var itemErr error
			if opts.Operation == OperationUpload {
				itemErr = &OutcomeUnknownError{
					Agent:  opts.AgentName,
					OID:    item.OID,
					Size:   item.Size,
					Reason: err.Error(),
					Cause:  err,
				}
			} else {
				itemErr = err
			}
			mu.Lock()
			outcomes[idx].Err = itemErr
			mu.Unlock()
			recordFatal(itemErr)
			healthy = false
			break
		}

		// Read zero or more `progress` lines followed by exactly one matching `complete` line!
		completed := false
		for !completed {
			fields, rEOF, rErr := lr.ReadObjectLine(ctx, opts.AgentName)
			if rErr != nil || rEOF {
				if rEOF {
					af := &FailedError{
						Op:      opts.Operation.String(),
						Phase:   "item",
						Agent:   opts.AgentName,
						OID:     item.OID,
						Size:    item.Size,
						Message: "premature EOF before complete reply",
					}
					prematureExitTarget = af
					rErr = af
				}
				mu.Lock()
				if opts.Operation == OperationUpload {
					outcomes[idx].Err = &OutcomeUnknownError{
						Agent:  opts.AgentName,
						OID:    item.OID,
						Size:   item.Size,
						Reason: rErr.Error(),
						Cause:  rErr,
					}
				} else {
					outcomes[idx].Err = rErr
				}
				mu.Unlock()
				recordFatal(outcomes[idx].Err)
				healthy = false
				break
			}

			progEv, compEv, pErr := ParseReplyMessage(fields, opts.AgentName)
			if pErr != nil {
				mu.Lock()
				if opts.Operation == OperationUpload {
					outcomes[idx].Err = &OutcomeUnknownError{
						Agent:  opts.AgentName,
						OID:    item.OID,
						Size:   item.Size,
						Reason: pErr.Error(),
						Cause:  pErr,
					}
				} else {
					outcomes[idx].Err = pErr
				}
				mu.Unlock()
				recordFatal(outcomes[idx].Err)
				healthy = false
				break
			}

			if progEv != nil {
				if progEv.OID != item.OID {
					mismatchErr := &FailedError{
						Op:      "progress",
						Phase:   "progress",
						Agent:   opts.AgentName,
						OID:     progEv.OID,
						Size:    item.Size,
						Message: fmt.Sprintf("progress oid %s does not match active item %s", progEv.OID, item.OID),
					}
					mu.Lock()
					if opts.Operation == OperationUpload {
						outcomes[idx].Err = &OutcomeUnknownError{
							Agent:  opts.AgentName,
							OID:    item.OID,
							Size:   item.Size,
							Reason: mismatchErr.Error(),
							Cause:  mismatchErr,
						}
					} else {
						outcomes[idx].Err = mismatchErr
					}
					mu.Unlock()
					recordFatal(outcomes[idx].Err)
					healthy = false
					break
				}
				if opts.OnProgress != nil {
					opts.OnProgress(*progEv)
				}
				continue
			}

			if compEv != nil {
				if compEv.OID != item.OID {
					mismatchErr := &FailedError{
						Op:      "complete",
						Phase:   "complete",
						Agent:   opts.AgentName,
						OID:     compEv.OID,
						Size:    item.Size,
						Message: fmt.Sprintf("complete oid %s does not match active item %s", compEv.OID, item.OID),
					}
					mu.Lock()
					if opts.Operation == OperationUpload {
						outcomes[idx].Err = &OutcomeUnknownError{
							Agent:  opts.AgentName,
							OID:    item.OID,
							Size:   item.Size,
							Reason: mismatchErr.Error(),
							Cause:  mismatchErr,
						}
					} else {
						outcomes[idx].Err = mismatchErr
					}
					mu.Unlock()
					recordFatal(outcomes[idx].Err)
					healthy = false
					break
				}

				if compEv.Error != nil {
					// Per-item error fails ONLY this item while allowing later items on this
					// healthy worker!
					mu.Lock()
					outcomes[idx].Err = &FailedError{
						Op:      opts.Operation.String(),
						Phase:   "complete",
						Agent:   opts.AgentName,
						OID:     item.OID,
						Size:    item.Size,
						Code:    compEv.Error.Code,
						HasCode: compEv.Error.HasCode,
						Message: compEv.Error.Message,
					}
					mu.Unlock()
					completed = true
					continue
				}

				if opts.Operation == OperationDownload && compEv.Path == "" {
					mu.Lock()
					outcomes[idx].Err = &FailedError{
						Op:      "download",
						Phase:   "complete",
						Agent:   opts.AgentName,
						OID:     item.OID,
						Size:    item.Size,
						Message: "successful download complete reply missing path",
					}
					mu.Unlock()
					recordFatal(outcomes[idx].Err)
					healthy = false
					break
				}

				mu.Lock()
				outcomes[idx].Succeeded = true
				outcomes[idx].DownloadPath = compEv.Path
				mu.Unlock()
				completed = true
			}
		}

		if !healthy {
			cancelPool()
			break
		}
	}

	if !healthy {
		exitCode, hasExit := forceShutdown()
		if hasExit && prematureExitTarget != nil {
			mu.Lock()
			prematureExitTarget.ExitCode = exitCode
			prematureExitTarget.HasExitCode = true
			mu.Unlock()
		}
		if stderrErr != nil {
			recordFatal(stderrErr)
		}
		return
	}

	// Step 3: Normal shutdown: send `{"event":"terminate"}\n`, close stdin, join
	// within TerminateTimeout BEFORE waiting on stderrDone (so a hung process
	// keeping stderr open is bounded by TerminateTimeout and closed), and retain
	// non-zero exit after terminate as a `TerminateFinding` rather than failing
	// completed transfers!
	termErr := writeStdin(FormatTerminateLine())
	if stdin != nil {
		if cErr := stdin.Close(); termErr == nil {
			termErr = cErr
		}
	}
	exitCode, waitErr := waitBounded(ctx, proc, opts.Bounds.TerminateTimeout)
	if stdout != nil {
		_ = stdout.Close()
	}
	_ = proc.Close()
	lr.closeAndJoin()
	if c, ok := stderrR.(io.Closer); ok {
		_ = c.Close()
	}
	<-stderrDone

	if stderrErr != nil {
		recordFatal(stderrErr)
		return
	}
	if exitCode != 0 || waitErr != nil || termErr != nil {
		mu.Lock()
		*findings = append(*findings, TerminateFinding{
			Agent:       opts.AgentName,
			WorkerIndex: workerIndex,
			ExitCode:    exitCode,
			Stderr:      RedactText(stderrBuf.String()),
			Err:         errors.Join(termErr, waitErr),
		})
		mu.Unlock()
	}
}

func waitBounded(ctx context.Context, proc RunningProcess, timeout time.Duration) (int, error) {
	type waitRes struct {
		code int
		err  error
	}
	ch := make(chan waitRes, 1)
	go func() {
		c, err := proc.Wait()
		ch <- waitRes{code: c, err: err}
	}()
	if timeout <= 0 {
		select {
		case res := <-ch:
			return res.code, res.err
		default:
		}
		if err := ctx.Err(); err != nil {
			_ = proc.Close()
			res := <-ch
			return res.code, err
		}
		_ = proc.Close()
		res := <-ch
		if err := ctx.Err(); err != nil {
			return res.code, err
		}
		return res.code, &LimitExceededError{
			Op:        "terminate",
			LimitName: "TerminateTimeout",
			Limit:     0,
			Reason:    "agent process did not exit within TerminateTimeout",
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.code, res.err
	case <-ctx.Done():
		_ = proc.Close()
		res := <-ch
		return res.code, ctx.Err()
	case <-timer.C:
		_ = proc.Close()
		res := <-ch
		return res.code, &LimitExceededError{
			Op:        "terminate",
			LimitName: "TerminateTimeout",
			Limit:     timeout.Milliseconds(),
			Reason:    "agent process did not exit within TerminateTimeout",
		}
	}
}

func drainBoundedStderr(
	r io.Reader,
	maxBytes int64,
	agentName string,
	workerIdx int,
	cb StderrCallback,
	captured *bytes.Buffer,
) error {
	if r == nil {
		return nil
	}
	br := bufio.NewReaderSize(r, 4096)
	var total int64
	var line []byte
	emit := func(raw []byte) {
		redacted := RedactText(string(bytes.TrimRight(raw, "\r")))
		if captured.Len() < 4096 {
			if captured.Len() > 0 {
				captured.WriteByte('\n')
			}
			captured.WriteString(redacted)
		}
		if cb != nil && redacted != "" {
			cb(agentName, workerIdx, redacted)
		}
	}
	for {
		b, err := br.ReadByte()
		if err != nil {
			if len(line) > 0 {
				emit(line)
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return nil
		}
		total++
		if total > maxBytes {
			// Drain remaining stderr bytes without buffering so the child process
			// never blocks writing to a full stderr pipe before exiting/completing.
			_, _ = io.Copy(io.Discard, br)
			return &LimitExceededError{
				Op:          "stderr",
				LimitName:   "MaxStderrBytes",
				Limit:       maxBytes,
				Observed:    total,
				HasObserved: true,
				Reason:      "agent stderr exceeded MaxStderrBytes",
			}
		}
		if b == '\n' {
			emit(line)
			line = line[:0]
			continue
		}
		line = append(line, b)
	}
}
