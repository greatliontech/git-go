//go:build unix

package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRetryOnTextFileBusy(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 0. Pre-canceled context returns immediately without invoking attempt.
	preCanceled, cancelPre := context.WithCancel(ctx)
	cancelPre()
	calls := 0
	err := retryOnTextFileBusy(preCanceled, func() (bool, error) {
		calls++
		return false, nil
	})
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("pre-canceled ETXTBSY retry = (%v, calls=%d), want (context.Canceled, 0)", err, calls)
	}

	// 1. Transient wrapped ETXTBSY before child process starts retries and succeeds.
	calls = 0
	err = retryOnTextFileBusy(ctx, func() (bool, error) {
		calls++
		if calls < 3 {
			return false, fmt.Errorf("fork/exec /tmp/hook: %w", unix.ETXTBSY)
		}
		return true, nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("transient ETXTBSY retry = (%v, calls=%d), want (nil, 3)", err, calls)
	}

	// 2. Once child process has started, ETXTBSY is never retried.
	calls = 0
	err = retryOnTextFileBusy(ctx, func() (bool, error) {
		calls++
		return true, unix.ETXTBSY
	})
	if !errors.Is(err, unix.ETXTBSY) || calls != 1 {
		t.Fatalf("started ETXTBSY = (%v, calls=%d), want (ETXTBSY, 1)", err, calls)
	}

	// 3. Non-ETXTBSY errors are never retried.
	calls = 0
	err = retryOnTextFileBusy(ctx, func() (bool, error) {
		calls++
		return false, os.ErrPermission
	})
	if !errors.Is(err, os.ErrPermission) || calls != 1 {
		t.Fatalf("non-ETXTBSY = (%v, calls=%d), want (ErrPermission, 1)", err, calls)
	}

	// 4. Persistent ETXTBSY stops after maxTextFileBusyRetries attempts.
	calls = 0
	err = retryOnTextFileBusy(ctx, func() (bool, error) {
		calls++
		return false, unix.ETXTBSY
	})
	if !errors.Is(err, unix.ETXTBSY) || calls != maxTextFileBusyRetries {
		t.Fatalf("persistent ETXTBSY = (%v, calls=%d), want (ETXTBSY, %d)", err, calls, maxTextFileBusyRetries)
	}

	// 5. Context cancellation stops backoff immediately.
	cancelCtx, cancel := context.WithCancel(ctx)
	calls = 0
	err = retryOnTextFileBusy(cancelCtx, func() (bool, error) {
		calls++
		cancel()
		return false, unix.ETXTBSY
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled ETXTBSY = (%v, calls=%d), want (context.Canceled, 1)", err, calls)
	}
}

func TestExecProgramRunnerAndStreamerRetryOnETXTBSY(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		// Linux deterministically returns ETXTBSY from execve while an O_WRONLY FD is open.
		return
	}

	ctx := context.Background()
	script := filepath.Join(t.TempDir(), "echo-hook")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. ExecProgramRunner recovers from transient ETXTBSY without consuming req.Stdin before retry.
	wf1, err := os.OpenFile(script, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		time.Sleep(10 * time.Millisecond)
		_ = wf1.Close()
	}()
	res, err := ExecProgramRunner().RunProgram(ctx, ProgramRequest{
		Program: script,
		Role:    RoleHook,
		Stdin:   strings.NewReader("stdin-intact\n"),
	})
	<-done1
	if err != nil || res.ExitCode != 0 || string(res.Stdout) != "stdin-intact\n" {
		t.Fatalf("ExecProgramRunner(ETXTBSY) = (%+v, %v), want exit 0 stdout %q", res, err, "stdin-intact\n")
	}

	// 2. ExecProgramStreamer recovers from transient ETXTBSY with clean stdio pipes.
	wf2, err := os.OpenFile(script, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		time.Sleep(10 * time.Millisecond)
		_ = wf2.Close()
	}()
	prog, err := ExecProgramStreamer().StartProgram(ctx, ProgramRequest{
		Program: script,
		Role:    RoleHook,
	})
	<-done2
	if err != nil {
		t.Fatalf("ExecProgramStreamer(ETXTBSY): %v", err)
	}
	defer func() { _ = prog.Close() }()
	if _, err := io.WriteString(prog.Stdin(), "stream-intact\n"); err != nil {
		t.Fatalf("prog.Stdin().Write: %v", err)
	}
	if err := prog.Stdin().Close(); err != nil {
		t.Fatalf("prog.Stdin().Close: %v", err)
	}
	out, err := io.ReadAll(prog.Stdout())
	if err != nil {
		t.Fatalf("ReadAll(stdout): %v", err)
	}
	code, waitErr := prog.Wait()
	if waitErr != nil || code != 0 || string(out) != "stream-intact\n" {
		t.Fatalf("ExecProgramStreamer Wait = (code=%d, err=%v, out=%q), want (0, nil, %q)", code, waitErr, string(out), "stream-intact\n")
	}
}
