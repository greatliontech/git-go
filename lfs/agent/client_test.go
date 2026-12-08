package agent_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs/agent"
	"github.com/greatliontech/stipulator/stipulate"
)

type pipedAgentProcess struct {
	stdinW   *io.PipeWriter
	stdinR   *io.PipeReader
	stdoutR  *io.PipeReader
	stdoutW  *io.PipeWriter
	stderrR  io.Reader
	exitCode int
	done     chan struct{}
}

func (p *pipedAgentProcess) Stdin() io.WriteCloser { return p.stdinW }
func (p *pipedAgentProcess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *pipedAgentProcess) Stderr() io.Reader     { return p.stderrR }
func (p *pipedAgentProcess) Wait() (int, error) {
	<-p.done
	return p.exitCode, nil
}
func (p *pipedAgentProcess) Close() error {
	_ = p.stdinW.Close()
	_ = p.stdinR.Close()
	_ = p.stdoutR.Close()
	_ = p.stdoutW.Close()
	<-p.done
	return nil
}

func makeInProcessStarter(
	t *testing.T,
	standaloneWire bool,
	postTerminateExit int,
	stderrLine string,
	onInit func(agent.InitRequest) *agent.WireError,
	onItem func(ctx context.Context, req agent.ItemRequest, report agent.ProgressReporter) (agent.ServerItemResult, error),
) agent.ProcessStarter {
	t.Helper()
	return agent.ProcessStarterFunc(func(ctx context.Context, _ agent.ProcessRequest) (agent.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		srv := &testAgentServer{
			fn: onItem,
		}
		proc := &pipedAgentProcess{
			stdinW:   inW,
			stdinR:   inR,
			stdoutR:  outR,
			stdoutW:  outW,
			stderrR:  strings.NewReader(stderrLine),
			exitCode: postTerminateExit,
			done:     done,
		}
		go func() {
			close(started)
			defer close(done)
			defer func() { _ = outW.Close() }()
			sOpts := agent.DefaultServeOptions()
			sOpts.StandaloneFileWire = standaloneWire
			if onInit != nil {
				_ = agent.Serve(ctx, inR, outW, &initWrappingServer{onInit: onInit, onItem: onItem}, sOpts)
				return
			}
			_ = agent.Serve(ctx, inR, outW, srv, sOpts)
		}()
		<-started
		t.Cleanup(func() { _ = proc.Close() })
		return proc, nil
	})
}

type initWrappingServer struct {
	onInit func(agent.InitRequest) *agent.WireError
	onItem func(ctx context.Context, req agent.ItemRequest, report agent.ProgressReporter) (agent.ServerItemResult, error)
}

func (s *initWrappingServer) Init(_ context.Context, req agent.InitRequest) *agent.WireError {
	return s.onInit(req)
}

func (s *initWrappingServer) Transfer(ctx context.Context, req agent.ItemRequest, report agent.ProgressReporter) (agent.ServerItemResult, error) {
	return s.onItem(ctx, req, report)
}

func TestRunBatchConcurrencyReductionItemErrorsStderrRedactionAndTerminateFindings(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-agent-package",
		"REQ-lfs-transfer-agent-permission",
		"REQ-lfs-transfer-agent-concurrency",
		"REQ-lfs-transfer-agent-lines",
		"REQ-lfs-transfer-agent-bounds",
		"REQ-lfs-transfer-agent-init",
		"REQ-lfs-transfer-agent-request",
		"REQ-lfs-transfer-agent-progress",
		"REQ-lfs-transfer-agent-complete",
		"REQ-lfs-transfer-agent-error",
		"REQ-lfs-transfer-agent-upload-complete",
		"REQ-lfs-transfer-agent-terminate",
		"REQ-lfs-transfer-standalone-exchange",
		"REQ-lfs-transfer-standalone-file-wire",
		"REQ-lfs-transfer-precedence",
		"REQ-lfs-transfer-release",
	)

	ctx := context.Background()
	oid1 := strings.Repeat("1a", 32)
	oid2 := strings.Repeat("2b", 32)
	oid3 := strings.Repeat("3c", 32)

	// 1. Program permission withheld -> fails as ErrProgramRefused BEFORE starting (`REQ-lfs-transfer-agent-permission`).
	denyOpts := agent.DefaultBatchOptions()
	denyOpts.AgentName = "s3"
	denyOpts.Program = "/opt/git-lfs-s3"
	denyOpts.Operation = agent.OperationUpload
	denyOpts.Remote = "origin"
	denyOpts.Items = []agent.ItemRequest{{OID: oid1, Size: 10, Path: "/tmp/a"}}
	denyOpts.Authorizer = agent.ProcessAuthorizerFunc(func(context.Context, agent.ProcessRequest) (bool, error) {
		return false, nil
	})
	if _, err := agent.RunBatch(ctx, denyOpts); !errors.Is(err, agent.ErrProgramRefused) {
		t.Fatalf("denied agent expected ErrProgramRefused, got %v", err)
	}

	// 2. `Concurrent: false` with `Concurrency: 4` -> spawns 1 worker, sends `concurrent:false, concurrenttransfers:4` (`REQ-lfs-transfer-agent-concurrency`, `REQ-lfs-transfer-agent-init`),
	//    assigns 1 item at a time, redacts stderr secrets, and retains post-terminate non-zero exit (exit 7) as `TerminateFinding` WITHOUT failing completed transfers (`REQ-lfs-transfer-agent-terminate`)!
	var sawConcurrentTransfers int
	var sawConcurrentFlag bool
	var activeItems atomic.Int32
	var maxActive atomic.Int32
	var progressCount atomic.Int32
	var redactedStderr []string
	var stderrMu sync.Mutex

	allowAll := agent.ProcessAuthorizerFunc(func(context.Context, agent.ProcessRequest) (bool, error) {
		return true, nil
	})
	secret := "top-secret-s3-key"
	batchOpts := agent.DefaultBatchOptions()
	batchOpts.AgentName = "s3"
	batchOpts.Program = "/opt/git-lfs-s3"
	batchOpts.Operation = agent.OperationDownload
	batchOpts.Remote = "origin"
	batchOpts.Concurrent = false
	batchOpts.Concurrency = 4
	batchOpts.Items = []agent.ItemRequest{
		{OID: oid1, Size: 100},
		{OID: oid2, Size: 200},
		{OID: oid3, Size: 300},
	}
	batchOpts.Authorizer = allowAll
	batchOpts.OnProgress = func(_ agent.ProgressEvent) {
		progressCount.Add(1)
	}
	batchOpts.OnStderr = func(_ string, _ int, line string) {
		stderrMu.Lock()
		redactedStderr = append(redactedStderr, line)
		stderrMu.Unlock()
	}
	batchOpts.Starter = makeInProcessStarter(
		t,
		false,
		7, // non-zero exit AFTER normal terminate!
		"connecting to https://admin:"+secret+"@s3.example.com/bucket Authorization: Bearer "+secret+"\n",
		func(req agent.InitRequest) *agent.WireError {
			sawConcurrentFlag = req.Concurrent
			sawConcurrentTransfers = req.ConcurrentTransfers
			return nil
		},
		func(_ context.Context, req agent.ItemRequest, report agent.ProgressReporter) (agent.ServerItemResult, error) {
			cur := activeItems.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer activeItems.Add(-1)
			_ = report(req.Size/2, req.Size/2)
			_ = report(req.Size, req.Size-req.Size/2)
			return agent.ServerItemResult{DownloadPath: fmt.Sprintf("/tmp/dl-%s", req.OID[:6])}, nil
		},
	)

	res, err := agent.RunBatch(ctx, batchOpts)
	if err != nil {
		t.Fatalf("RunBatch: %v", err)
	}
	if res.WorkersStarted != 1 || sawConcurrentFlag || sawConcurrentTransfers != 4 || maxActive.Load() != 1 {
		t.Fatalf("unexpected concurrency behavior: workers=%d concurrent=%v concurrenttransfers=%d maxActive=%d",
			res.WorkersStarted, sawConcurrentFlag, sawConcurrentTransfers, maxActive.Load())
	}
	if progressCount.Load() != 6 {
		t.Fatalf("expected 6 progress events, got %d", progressCount.Load())
	}
	if len(res.TerminateFindings) != 1 || res.TerminateFindings[0].ExitCode != 7 {
		t.Fatalf("expected post-terminate exit=7 finding without failing completed items, got %+v", res.TerminateFindings)
	}
	for i, out := range res.Outcomes {
		if !out.Succeeded || out.DownloadPath == "" {
			t.Fatalf("item %d outcome = %+v", i, out)
		}
	}
	stderrMu.Lock()
	joinedStderr := strings.Join(redactedStderr, "\n")
	stderrMu.Unlock()
	if strings.Contains(joinedStderr, secret) {
		t.Fatalf("secret leaked in OnStderr callback: %s", joinedStderr)
	}

	// 3. Per-item error on item 0 fails ONLY item 0 (`ErrAgentFailed`) while item 1 still succeeds on the same healthy worker (`REQ-lfs-transfer-agent-error`)!
	itemErrOpts := batchOpts
	itemErrOpts.Items = []agent.ItemRequest{
		{OID: oid1, Size: 50},
		{OID: oid2, Size: 60},
	}
	itemErrOpts.Starter = makeInProcessStarter(
		t,
		false,
		0,
		"",
		nil,
		func(_ context.Context, req agent.ItemRequest, _ agent.ProgressReporter) (agent.ServerItemResult, error) {
			if req.OID == oid1 {
				return agent.ServerItemResult{Error: &agent.WireError{Code: 404, Message: "not found"}}, nil
			}
			return agent.ServerItemResult{DownloadPath: "/tmp/ok-2"}, nil
		},
	)
	itemErrRes, err := agent.RunBatch(ctx, itemErrOpts)
	if !errors.Is(err, agent.ErrAgentFailed) {
		t.Fatalf("expected ErrAgentFailed when item 0 failed, got %v", err)
	}

	// Conflicting StandaloneFileWire: true && Concurrent: true is rejected upfront with InvalidOptionsError!
	conflictOpts := agent.DefaultBatchOptions()
	conflictOpts.AgentName = "lfs-standalone-file"
	conflictOpts.Program = "/bin/lfs-standalone-file"
	conflictOpts.Operation = agent.OperationUpload
	conflictOpts.Remote = "file:///tmp/repo.git"
	conflictOpts.StandaloneFileWire = true
	if _, cErr := agent.RunBatch(ctx, conflictOpts); !errors.Is(cErr, agent.ErrInvalidOptions) {
		t.Fatalf("RunBatch(StandaloneFileWire && Concurrent) = %v, want ErrInvalidOptions", cErr)
	}
	if itemErrRes.Outcomes[0].Succeeded || !errors.Is(itemErrRes.Outcomes[0].Err, agent.ErrAgentFailed) || !itemErrRes.Outcomes[1].Succeeded {
		t.Fatalf("expected item 0 failed and item 1 succeeded on healthy worker, got %+v", itemErrRes.Outcomes)
	}

	// 4. Broken upload exchange before `complete` reports `ErrOutcomeUnknown` (`REQ-lfs-transfer-agent-upload-complete`)!
	brokenUpOpts := agent.DefaultBatchOptions()
	brokenUpOpts.AgentName = "s3"
	brokenUpOpts.Program = "/opt/git-lfs-s3"
	brokenUpOpts.Operation = agent.OperationUpload
	brokenUpOpts.Remote = "origin"
	brokenUpOpts.Authorizer = allowAll
	brokenUpOpts.Items = []agent.ItemRequest{{OID: oid1, Size: 12, Path: "/tmp/up-1"}}
	brokenUpOpts.Starter = agent.ProcessStarterFunc(func(_ context.Context, _ agent.ProcessRequest) (agent.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		proc := &pipedAgentProcess{
			stdinW:   inW,
			stdinR:   inR,
			stdoutR:  outR,
			stdoutW:  outW,
			stderrR:  bytes.NewReader(nil),
			exitCode: 1,
			done:     done,
		}
		go func() {
			close(started)
			defer close(done)
			buf := make([]byte, 4096)
			// Read init line, reply `{}`, read upload line, then crash/EOF before complete!
			_, _ = inR.Read(buf)
			_, _ = outW.Write([]byte("{}\n"))
			_, _ = inR.Read(buf)
			_ = outW.Close()
			_ = inR.Close()
		}()
		<-started
		t.Cleanup(func() { _ = proc.Close() })
		return proc, nil
	})
	brokenRes, err := agent.RunBatch(ctx, brokenUpOpts)
	if !errors.Is(err, agent.ErrOutcomeUnknown) || !errors.Is(brokenRes.Outcomes[0].Err, agent.ErrOutcomeUnknown) {
		t.Fatalf("broken upload before complete expected ErrOutcomeUnknown, got err=%v outcomes=%+v", err, brokenRes.Outcomes)
	}

	// 5. Cancelled context mid-batch MUST return context.Canceled and populate every unstarted item's Err!
	cancelCtx, cancelNow := context.WithCancel(ctx)
	cancelOpts := agent.DefaultBatchOptions()
	cancelOpts.AgentName = "s3"
	cancelOpts.Program = "/opt/git-lfs-s3"
	cancelOpts.Operation = agent.OperationDownload
	cancelOpts.Remote = "origin"
	cancelOpts.Concurrent = false
	cancelOpts.Authorizer = allowAll
	cancelOpts.Items = []agent.ItemRequest{
		{OID: oid1, Size: 12},
		{OID: oid2, Size: 12},
	}
	cancelOpts.Starter = makeInProcessStarter(t, false, 0, "", nil, func(_ context.Context, req agent.ItemRequest, _ agent.ProgressReporter) (agent.ServerItemResult, error) {
		cancelNow()
		return agent.ServerItemResult{DownloadPath: "/tmp/" + req.OID[:6]}, nil
	})
	cancelRes, err := agent.RunBatch(cancelCtx, cancelOpts)
	if !errors.Is(err, context.Canceled) || cancelRes.Outcomes[1].Err == nil {
		t.Fatalf("cancelled batch must return context.Canceled and mark item 1 Err, got err=%v outcomes=%+v", err, cancelRes.Outcomes)
	}

	// 6. Upload idle timeout after sending item MUST wrap ErrLimitExceeded inside ErrOutcomeUnknown!
	idleUpOpts := brokenUpOpts
	idleUpOpts.Bounds.IdleTimeout = 15 * time.Millisecond
	idleUpOpts.Bounds.TerminateTimeout = 20 * time.Millisecond
	idleUpOpts.Starter = agent.ProcessStarterFunc(func(_ context.Context, _ agent.ProcessRequest) (agent.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		errR, errW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		proc := &pipedAgentProcess{
			stdinW:   inW,
			stdinR:   inR,
			stdoutR:  outR,
			stdoutW:  outW,
			stderrR:  errR,
			exitCode: 1,
			done:     done,
		}
		go func() {
			close(started)
			defer close(done)
			defer func() { _ = errW.Close() }()
			buf := make([]byte, 4096)
			_, _ = inR.Read(buf)
			_, _ = outW.Write([]byte("{}\n"))
			// Read upload request, then hang with open stdout & stderr until proc.Close() closes pipes!
			_, _ = inR.Read(buf)
			_, _ = inR.Read(buf)
		}()
		<-started
		t.Cleanup(func() {
			_ = errW.Close()
			_ = proc.Close()
		})
		return proc, nil
	})
	idleRes, err := agent.RunBatch(ctx, idleUpOpts)
	if !errors.Is(err, agent.ErrOutcomeUnknown) || !errors.Is(idleRes.Outcomes[0].Err, agent.ErrLimitExceeded) {
		t.Fatalf("upload IdleTimeout expected ErrOutcomeUnknown wrapping ErrLimitExceeded, got err=%v itemErr=%v", err, idleRes.Outcomes[0].Err)
	}

	// 7. Stdin write failure (`MaxTotalBytes` exceeded on item after `{}` init reply) terminates cleanly without deadlocking!
	tinyWriteOpts := brokenUpOpts
	tinyWriteOpts.Bounds = agent.DefaultBounds()
	tinyWriteOpts.Bounds.MaxLineBytes = 150
	tinyWriteOpts.Bounds.MaxTotalBytes = 160
	tinyWriteOpts.Starter = makeInProcessStarter(t, false, 0, "", nil, func(context.Context, agent.ItemRequest, agent.ProgressReporter) (agent.ServerItemResult, error) {
		return agent.ServerItemResult{}, nil
	})
	tinyWriteRes, err := agent.RunBatch(ctx, tinyWriteOpts)
	if !errors.Is(err, agent.ErrOutcomeUnknown) || !errors.Is(tinyWriteRes.Outcomes[0].Err, agent.ErrLimitExceeded) {
		t.Fatalf("stdin MaxTotalBytes on upload item expected ErrOutcomeUnknown wrapping ErrLimitExceeded, got err=%v itemErr=%v", err, tinyWriteRes.Outcomes[0].Err)
	}

	// Nil adapter guards.
	var nilAuth agent.ProcessAuthorizerFunc
	if ok, err := nilAuth.AuthorizeProcess(ctx, agent.ProcessRequest{}); err != nil || ok {
		t.Fatalf("nil ProcessAuthorizerFunc = (%v, %v)", ok, err)
	}
	var nilStart agent.ProcessStarterFunc
	if _, err := nilStart.StartProcess(ctx, agent.ProcessRequest{Program: "x"}); !errors.Is(err, agent.ErrProgramRefused) {
		t.Fatalf("nil ProcessStarterFunc = %v, want ErrProgramRefused", err)
	}

	// 8. TerminateTimeout: 0 with a non-exiting process on ctx cancel aborts promptly via proc.Close()!
	zeroTermCtx, cancelZeroTerm := context.WithCancel(ctx)
	zeroTermOpts := agent.DefaultBatchOptions()
	zeroTermOpts.AgentName = "s3"
	zeroTermOpts.Program = "/opt/git-lfs-s3"
	zeroTermOpts.Operation = agent.OperationDownload
	zeroTermOpts.Remote = "origin"
	zeroTermOpts.Concurrent = false
	zeroTermOpts.Authorizer = allowAll
	zeroTermOpts.Bounds.TerminateTimeout = 0
	zeroTermOpts.Items = []agent.ItemRequest{{OID: oid1, Size: 12}}
	zeroTermOpts.Starter = agent.ProcessStarterFunc(func(_ context.Context, _ agent.ProcessRequest) (agent.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		errR, errW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		proc := &pipedAgentProcess{
			stdinW:   inW,
			stdinR:   inR,
			stdoutR:  outR,
			stdoutW:  outW,
			stderrR:  errR,
			exitCode: 1,
			done:     done,
		}
		go func() {
			close(started)
			defer close(done)
			defer func() { _ = errW.Close() }()
			buf := make([]byte, 4096)
			_, _ = inR.Read(buf)
			_, _ = outW.Write([]byte("{}\n"))
			// Cancel context while item is in flight; process exits ONLY when proc.Close() closes inR!
			cancelZeroTerm()
			for {
				if _, rErr := inR.Read(buf); rErr != nil {
					return
				}
			}
		}()
		<-started
		t.Cleanup(func() {
			_ = errW.Close()
			_ = proc.Close()
			<-done
		})
		return proc, nil
	})
	if _, zErr := agent.RunBatch(zeroTermCtx, zeroTermOpts); !errors.Is(zErr, context.Canceled) {
		t.Fatalf("RunBatch(TerminateTimeout=0, ctx cancel) = %v, want context.Canceled", zErr)
	}

	// 9. Early-exit init writing JSON {"error":...} while closing stdin surfaces structured init Code and Message!
	earlyInitOpts := agent.DefaultBatchOptions()
	earlyInitOpts.AgentName = "s3"
	earlyInitOpts.Program = "/opt/git-lfs-s3"
	earlyInitOpts.Operation = agent.OperationDownload
	earlyInitOpts.Remote = strings.Repeat("https://example.com/very-large-remote-padding/", 4000) // >160 KiB init line to trigger pipe EPIPE
	earlyInitOpts.Concurrent = false
	earlyInitOpts.Authorizer = allowAll
	earlyInitOpts.Items = []agent.ItemRequest{{OID: oid1, Size: 12}}
	earlyInitOpts.Starter = agent.ProcessStarterFunc(func(_ context.Context, _ agent.ProcessRequest) (agent.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		errR, errW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		proc := &pipedAgentProcess{
			stdinW:   inW,
			stdinR:   inR,
			stdoutR:  outR,
			stdoutW:  outW,
			stderrR:  errR,
			exitCode: 2,
			done:     done,
		}
		go func() {
			close(started)
			defer close(done)
			defer func() { _ = errW.Close() }()
			_ = inR.Close()
			_, _ = outW.Write([]byte("{\"error\":{\"code\":42,\"message\":\"bad custom agent config\"}}\n"))
			_ = outW.Close()
		}()
		<-started
		t.Cleanup(func() {
			_ = errW.Close()
			_ = proc.Close()
			<-done
		})
		return proc, nil
	})
	_, earlyInitErr := agent.RunBatch(ctx, earlyInitOpts)
	var initFailed *agent.FailedError
	if !errors.As(earlyInitErr, &initFailed) || !initFailed.HasCode || initFailed.Code != 42 || !strings.Contains(initFailed.Message, "bad custom agent config") {
		t.Fatalf("early-exit init EPIPE = %+v (err=%v), want Code=42 'bad custom agent config'", initFailed, earlyInitErr)
	}

	// 10. Structured *agent.ProgramRefusedError from Authorizer is preserved without double-wrapping!
	origRefusal := &agent.ProgramRefusedError{Agent: "s3", Program: "/opt/git-lfs-s3", Reason: "explicit policy refusal"}
	refuseOpts := zeroTermOpts
	refuseOpts.Authorizer = agent.ProcessAuthorizerFunc(func(context.Context, agent.ProcessRequest) (bool, error) {
		return false, origRefusal
	})
	if _, rErr := agent.RunBatch(ctx, refuseOpts); rErr != origRefusal {
		t.Fatalf("RunBatch(Authorizer *ProgramRefusedError) = %v, want exact origRefusal without double-wrap", rErr)
	}

	// 11. Normal shutdown with TerminateTimeout == 0 under context.Background() closes hung process and records TerminateFinding without hanging!
	normZeroTermOpts := zeroTermOpts
	normZeroTermOpts.Authorizer = allowAll
	normZeroTermOpts.Starter = agent.ProcessStarterFunc(func(_ context.Context, _ agent.ProcessRequest) (agent.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		errR, errW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		proc := &pipedAgentProcess{
			stdinW:   inW,
			stdinR:   inR,
			stdoutR:  outR,
			stdoutW:  outW,
			stderrR:  errR,
			exitCode: 9,
			done:     done,
		}
		go func() {
			close(started)
			defer close(done)
			defer func() { _ = errW.Close() }()
			buf := make([]byte, 4096)
			_, _ = inR.Read(buf)
			_, _ = outW.Write([]byte("{}\n"))
			_, _ = inR.Read(buf)
			_, _ = outW.Write([]byte("{\"event\":\"complete\",\"oid\":\"" + oid1 + "\",\"path\":\"/tmp/dl\"}\n"))
			// Drain terminate + stdin EOF, then ignore exit until proc.Close() closes outR and unblocks outW.Write!
			_, _ = io.Copy(io.Discard, inR)
			_, _ = outW.Write([]byte("post-terminate-blocked-without-reader\n"))
		}()
		<-started
		t.Cleanup(func() {
			_ = errW.Close()
			_ = proc.Close()
			<-done
		})
		return proc, nil
	})
	normZeroRes, normZeroErr := agent.RunBatch(ctx, normZeroTermOpts)
	if normZeroErr != nil || len(normZeroRes.Outcomes) != 1 || !normZeroRes.Outcomes[0].Succeeded || len(normZeroRes.TerminateFindings) != 1 || !errors.Is(normZeroRes.TerminateFindings[0].Err, agent.ErrLimitExceeded) {
		t.Fatalf("RunBatch(normal shutdown TerminateTimeout=0) = (%+v, %v), want succeeded item + 1 TerminateFinding(ErrLimitExceeded)", normZeroRes, normZeroErr)
	}
}
