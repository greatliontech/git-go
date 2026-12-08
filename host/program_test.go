package host_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMain(m *testing.M) {
	if os.Getenv("GITGO_PROGRAM_TEST_HELPER") == "1" {
		runHelperProcess()
		return
	}
	if os.Getenv("GITGO_PROGRAM_STREAM_HELPER") == "1" {
		runStreamHelperProcess()
		return
	}
	os.Exit(m.Run())
}

func runStreamHelperProcess() {
	switch os.Getenv("STREAM_MODE") {
	case "hang":
		_, _ = io.WriteString(os.Stderr, "hang-stderr")
		_, _ = io.WriteString(os.Stdout, "ready\n")
		select {}
	case "early-exit":
		_ = os.Stdin.Close()
		_, _ = io.WriteString(os.Stdout, "early-out\n")
		_, _ = io.WriteString(os.Stderr, "early-err\n")
		code := 0
		if raw := os.Getenv("STREAM_EXIT_CODE"); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil {
				code = parsed
			}
		}
		os.Exit(code)
	case "env-wd":
		wd, _ := os.Getwd()
		_, _ = fmt.Fprintf(os.Stdout, "wd=%s|marker=%s|leaked=%s|args=%s",
			filepath.Base(wd),
			os.Getenv("HELPER_MARKER"),
			os.Getenv("PARENT_ONLY_SECRET"),
			strings.Join(os.Args[1:], ","),
		)
		os.Exit(0)
	default:
		echoStderr := os.Getenv("STREAM_ECHO_STDERR") == "1"
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := sc.Text()
			if echoStderr {
				_, _ = fmt.Fprintf(os.Stderr, "err:%s\n", line)
			}
			_, _ = fmt.Fprintf(os.Stdout, "%s\n", strings.ToUpper(line))
		}
		if finalStderr := os.Getenv("STREAM_FINAL_STDERR"); finalStderr != "" {
			_, _ = io.WriteString(os.Stderr, finalStderr)
		}
		if codeStr := os.Getenv("STREAM_EXIT_CODE"); codeStr != "" {
			code, err := strconv.Atoi(codeStr)
			if err != nil {
				os.Exit(3)
			}
			os.Exit(code)
		}
		os.Exit(0)
	}
}

func runHelperProcess() {
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "read stdin: %v", err)
		os.Exit(2)
	}
	wd, _ := os.Getwd()
	_, _ = fmt.Fprintf(os.Stdout, "stdin=%s|wd=%s|marker=%s|leaked=%s|args=%s",
		string(in),
		filepath.Base(wd),
		os.Getenv("HELPER_MARKER"),
		os.Getenv("PARENT_ONLY_SECRET"),
		strings.Join(os.Args[1:], ","),
	)
	if stderrMsg := os.Getenv("HELPER_STDERR"); stderrMsg != "" {
		_, _ = io.WriteString(os.Stderr, stderrMsg)
	}
	if codeStr := os.Getenv("HELPER_EXIT_CODE"); codeStr != "" {
		code, convErr := strconv.Atoi(codeStr)
		if convErr != nil {
			os.Exit(3)
		}
		os.Exit(code)
	}
	os.Exit(0)
}

func TestProgramPermissionSkipAndInProcessCallback(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-program-permission",
		"REQ-host-program-refused",
		"REQ-host-no-silent-skip",
		"REQ-host-skip-explicit",
		"REQ-host-own-function",
		"REQ-config-like-git-programs",
		"REQ-host-truthful",
		"REQ-host-error-data",
	)

	// Verify all defined ProgramRole values are distinct and non-empty.
	allRoles := []host.ProgramRole{
		host.RoleHook,
		host.RoleCredentialHelper,
		host.RoleFilter,
		host.RoleTextconv,
		host.RoleMergeDriver,
		host.RoleMergeStrategy,
		host.RoleSigner,
		host.RoleSSH,
		host.RolePackObjectsHook,
		host.RoleFsMonitor,
		host.RoleRemoteHelper,
		host.RoleGitProxy,
		host.RoleArchiveFilter,
		host.RoleLFSTransfer,
	}
	seenRoles := make(map[host.ProgramRole]struct{}, len(allRoles))
	for _, role := range allRoles {
		if role == "" {
			t.Fatal("ProgramRole constant must not be empty")
		}
		if _, dup := seenRoles[role]; dup {
			t.Fatalf("duplicate ProgramRole constant %q", role)
		}
		seenRoles[role] = struct{}{}
	}

	ctx := context.Background()
	origArgs := []string{"pre-commit", "--hook-arg"}
	req := host.ProgramRequest{
		Program: "custom-hook",
		Role:    host.RoleHook,
		Args:    origArgs,
		Origin:  config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/hooks/pre-commit"},
	}

	runnerCalls := 0
	stubRunner := host.ProgramRunnerFunc(func(_ context.Context, r host.ProgramRequest) (host.ProgramResult, error) {
		runnerCalls++
		return host.ProgramResult{Stdout: []byte("ran " + r.Program)}, nil
	})

	// 1. Denied program fails with *ProgramRefusedError carrying Program, Role, cloned Args, and Origin.
	_, ran, err := host.ExecuteOrSkipProgram(ctx, false, nil, req, host.DenyAllPrograms(), stubRunner)
	if !errors.Is(err, host.ErrProgramRefused) || ran || runnerCalls != 0 {
		t.Fatalf("ExecuteOrSkipProgram denied = (ran=%v, calls=%d, err=%v), want ErrProgramRefused", ran, runnerCalls, err)
	}
	var refused *host.ProgramRefusedError
	if !errors.As(err, &refused) ||
		refused.Program != "custom-hook" ||
		refused.Role != host.RoleHook ||
		!slices.Equal(refused.Args, []string{"pre-commit", "--hook-arg"}) ||
		refused.Origin.Name != ".git/hooks/pre-commit" {
		t.Fatalf("refused error data = %+v", refused)
	}
	refused.Args[0] = "mutated"
	if req.Args[0] != "pre-commit" {
		t.Fatalf("ProgramRefusedError.Args aliased ProgramRequest.Args: %v", req.Args)
	}

	// 2. Nil authorizer refuses external program execution.
	_, ran, err = host.ExecuteOrSkipProgram(ctx, false, nil, req, nil, stubRunner)
	if !errors.Is(err, host.ErrProgramRefused) || ran || runnerCalls != 0 {
		t.Fatalf("ExecuteOrSkipProgram nil auth = (ran=%v, calls=%d, err=%v), want ErrProgramRefused", ran, runnerCalls, err)
	}

	// 3. Nil runner refuses external program execution even when AllowAllPrograms permits the role,
	// never spawning an implicit host subprocess.
	nonexistentReq := host.ProgramRequest{
		Program: "/nonexistent/git-go-must-not-exec",
		Role:    host.RoleHook,
		Args:    []string{"arg1"},
		Origin:  req.Origin,
	}
	_, ran, err = host.ExecuteOrSkipProgram(ctx, false, nil, nonexistentReq, host.AllowAllPrograms(), nil)
	if !errors.Is(err, host.ErrProgramRefused) || ran {
		t.Fatalf("ExecuteOrSkipProgram nil runner = (ran=%v, err=%v), want (false, ErrProgramRefused)", ran, err)
	}
	var nilRunnerRefused *host.ProgramRefusedError
	if !errors.As(err, &nilRunnerRefused) ||
		nilRunnerRefused.Program != nonexistentReq.Program ||
		nilRunnerRefused.Role != host.RoleHook ||
		!slices.Equal(nilRunnerRefused.Args, []string{"arg1"}) {
		t.Fatalf("nil runner refused data = %+v", nilRunnerRefused)
	}

	// 4. RefuseProgramRunner refuses execution both directly and through ExecuteOrSkipProgram.
	directRes, directErr := host.RefuseProgramRunner().RunProgram(ctx, nonexistentReq)
	if !errors.Is(directErr, host.ErrProgramRefused) || len(directRes.Stdout) != 0 {
		t.Fatalf("RefuseProgramRunner direct = (%+v, %v), want ErrProgramRefused", directRes, directErr)
	}
	_, ran, err = host.ExecuteOrSkipProgram(ctx, false, nil, nonexistentReq, host.AllowAllPrograms(), host.RefuseProgramRunner())
	if !errors.Is(err, host.ErrProgramRefused) || ran {
		t.Fatalf("ExecuteOrSkipProgram RefuseProgramRunner = (ran=%v, err=%v), want (false, ErrProgramRefused)", ran, err)
	}

	// 5. Explicit skip neither runs the program nor fails with program refused.
	res, ran, err := host.ExecuteOrSkipProgram(ctx, true, nil, req, host.DenyAllPrograms(), nil)
	if err != nil || ran || runnerCalls != 0 || len(res.Stdout) != 0 {
		t.Fatalf("ExecuteOrSkipProgram skip=true = (%+v, ran=%v, err=%v)", res, ran, err)
	}

	// 6. In-process Go callback runs directly without consulting auth or runner.
	inProcCalled := false
	res, ran, err = host.ExecuteOrSkipProgram(
		ctx,
		false,
		func(context.Context) (host.ProgramResult, error) {
			inProcCalled = true
			return host.ProgramResult{Stdout: []byte("in-process-ok")}, nil
		},
		req,
		host.DenyAllPrograms(),
		nil,
	)
	if err != nil || !ran || !inProcCalled || runnerCalls != 0 || string(res.Stdout) != "in-process-ok" {
		t.Fatalf("ExecuteOrSkipProgram in-process = (%+v, ran=%v, inProc=%v, calls=%d, err=%v)",
			res, ran, inProcCalled, runnerCalls, err)
	}

	// In-process callback errors propagate truthfully without masquerading as ErrProgramRefused.
	cbSentinel := errors.New("in-process callback failed")
	_, ran, err = host.ExecuteOrSkipProgram(
		ctx,
		false,
		func(context.Context) (host.ProgramResult, error) {
			return host.ProgramResult{ExitCode: 9}, cbSentinel
		},
		req,
		host.DenyAllPrograms(),
		nil,
	)
	if !errors.Is(err, cbSentinel) || errors.Is(err, host.ErrProgramRefused) || !ran {
		t.Fatalf("ExecuteOrSkipProgram in-process error = (ran=%v, err=%v), want (true, cbSentinel)", ran, err)
	}

	// 7. AllowProgramRoles permits only matching roles.
	roleAuth := host.AllowProgramRoles(host.RoleSigner, host.RoleSSH)
	_, ran, err = host.ExecuteOrSkipProgram(ctx, false, nil, req, roleAuth, stubRunner)
	if !errors.Is(err, host.ErrProgramRefused) || ran || runnerCalls != 0 {
		t.Fatalf("ExecuteOrSkipProgram non-matching role = (ran=%v, calls=%d, err=%v), want ErrProgramRefused", ran, runnerCalls, err)
	}

	signReq := host.ProgramRequest{
		Program: "gpg",
		Role:    host.RoleSigner,
	}
	res, ran, err = host.ExecuteOrSkipProgram(ctx, false, nil, signReq, roleAuth, stubRunner)
	if err != nil || !ran || runnerCalls != 1 || string(res.Stdout) != "ran gpg" {
		t.Fatalf("ExecuteOrSkipProgram matching role = (%+v, ran=%v, calls=%d, err=%v)", res, ran, runnerCalls, err)
	}

	// 8. Non-refusal authorizer error propagates without reporting ErrProgramRefused.
	authBoom := errors.New("authorizer backend unavailable")
	errAuth := host.ProgramAuthorizerFunc(func(context.Context, host.ProgramRequest) (bool, error) {
		return false, authBoom
	})
	_, ran, err = host.ExecuteOrSkipProgram(ctx, false, nil, signReq, errAuth, stubRunner)
	if !errors.Is(err, authBoom) || errors.Is(err, host.ErrProgramRefused) || ran {
		t.Fatalf("ExecuteOrSkipProgram auth error = (ran=%v, err=%v), want (false, authBoom)", ran, err)
	}
}

func TestProgramContextCancellationAndNilContextMisuse(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-truthful",
		"REQ-host-program-permission",
	)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	req := host.ProgramRequest{Program: "gpg", Role: host.RoleSigner}

	for name, auth := range map[string]host.ProgramAuthorizer{
		"DenyAllPrograms":   host.DenyAllPrograms(),
		"AllowAllPrograms":  host.AllowAllPrograms(),
		"AllowProgramRoles": host.AllowProgramRoles(host.RoleSigner),
	} {
		allowed, err := auth.AuthorizeProgram(canceledCtx, req)
		if !errors.Is(err, context.Canceled) || errors.Is(err, host.ErrProgramRefused) || allowed {
			t.Fatalf("%s(canceledCtx) = (%v, %v), want (false, context.Canceled)", name, allowed, err)
		}
	}

	for name, runner := range map[string]host.ProgramRunner{
		"RefuseProgramRunner": host.RefuseProgramRunner(),
		"ExecProgramRunner":   host.ExecProgramRunner(),
	} {
		_, err := runner.RunProgram(canceledCtx, req)
		if !errors.Is(err, context.Canceled) || errors.Is(err, host.ErrProgramRefused) {
			t.Fatalf("%s(canceledCtx) err = %v, want context.Canceled", name, err)
		}
	}

	_, ran, err := host.ExecuteOrSkipProgram(canceledCtx, false, nil, req, host.AllowAllPrograms(), host.RefuseProgramRunner())
	if !errors.Is(err, context.Canceled) || errors.Is(err, host.ErrProgramRefused) || ran {
		t.Fatalf("ExecuteOrSkipProgram(canceledCtx) = (ran=%v, err=%v), want (false, context.Canceled)", ran, err)
	}

	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _, _ = host.ExecuteOrSkipProgram(nil, false, nil, req, host.DenyAllPrograms(), host.RefuseProgramRunner())
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = host.DenyAllPrograms().AuthorizeProgram(nil, req)
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = host.AllowAllPrograms().AuthorizeProgram(nil, req)
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = host.AllowProgramRoles(host.RoleHook).AuthorizeProgram(nil, req)
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = host.RefuseProgramRunner().RunProgram(nil, req)
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = host.ExecProgramRunner().RunProgram(nil, req)
	})
}

func TestExecProgramRunnerSubprocessIOAndExitCode(t *testing.T) {
	stipulate.Covers(t,
		"REQ-host-program-permission",
		"REQ-config-like-git-programs",
		"REQ-host-truthful",
	)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("PARENT_ONLY_SECRET", "must-not-leak-when-env-explicit")

	workDir := filepath.Join(t.TempDir(), "sub-workdir")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	ctx := context.Background()
	okRes, ran, err := host.ExecuteOrSkipProgram(
		ctx,
		false,
		nil,
		host.ProgramRequest{
			Program:    exe,
			Role:       host.RoleHook,
			Args:       []string{"alpha", "beta"},
			WorkingDir: workDir,
			Env: []string{
				"GITGO_PROGRAM_TEST_HELPER=1",
				"HELPER_MARKER=clean-env",
				"HELPER_STDERR=warn-line",
			},
			Stdin: strings.NewReader("payload-in"),
		},
		host.AllowAllPrograms(),
		host.ExecProgramRunner(),
	)
	if err != nil || !ran || okRes.ExitCode != 0 {
		t.Fatalf("ExecProgramRunner zero exit = (%+v, ran=%v, err=%v)", okRes, ran, err)
	}
	wantStdout := "stdin=payload-in|wd=sub-workdir|marker=clean-env|leaked=|args=alpha,beta"
	if string(okRes.Stdout) != wantStdout {
		t.Fatalf("ExecProgramRunner Stdout = %q, want %q", string(okRes.Stdout), wantStdout)
	}
	if string(okRes.Stderr) != "warn-line" {
		t.Fatalf("ExecProgramRunner Stderr = %q, want %q", string(okRes.Stderr), "warn-line")
	}

	failRes, ran, err := host.ExecuteOrSkipProgram(
		ctx,
		false,
		nil,
		host.ProgramRequest{
			Program: exe,
			Role:    host.RoleFilter,
			Env: []string{
				"GITGO_PROGRAM_TEST_HELPER=1",
				"HELPER_STDERR=filter-rejected",
				"HELPER_EXIT_CODE=7",
			},
			Stdin: strings.NewReader("bad-input"),
		},
		host.AllowProgramRoles(host.RoleFilter),
		host.ExecProgramRunner(),
	)
	if err == nil || errors.Is(err, host.ErrProgramRefused) || !ran {
		t.Fatalf("ExecProgramRunner non-zero exit = (ran=%v, err=%v), want (true, non-refusal error)", ran, err)
	}
	if failRes.ExitCode != 7 || string(failRes.Stderr) != "filter-rejected" {
		t.Fatalf("ExecProgramRunner non-zero result = %+v", failRes)
	}
}

func TestExecuteOrSkipProgramDecisionMatrixProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-program-permission",
		"REQ-host-program-refused",
		"REQ-host-no-silent-skip",
		"REQ-host-skip-explicit",
		"REQ-host-own-function",
		"REQ-host-truthful",
		"REQ-host-error-data",
	)

	roles := []host.ProgramRole{
		host.RoleHook,
		host.RoleCredentialHelper,
		host.RoleFilter,
		host.RoleTextconv,
		host.RoleMergeDriver,
		host.RoleMergeStrategy,
		host.RoleSigner,
		host.RoleSSH,
		host.RolePackObjectsHook,
		host.RoleFsMonitor,
		host.RoleRemoteHelper,
		host.RoleGitProxy,
		host.RoleArchiveFilter,
		host.RoleLFSTransfer,
	}

	rapid.Check(t, func(rt *rapid.T) {
		reqRole := rapid.SampledFrom(roles).Draw(rt, "reqRole")
		permitted := rapid.SliceOfDistinct(rapid.SampledFrom(roles), func(r host.ProgramRole) host.ProgramRole { return r }).Draw(rt, "permitted")
		progName := rapid.StringMatching(`[a-z][a-z0-9-]{0,12}`).Draw(rt, "progName")
		args := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9=-]{1,8}`), 0, 4).Draw(rt, "args")
		skip := rapid.Bool().Draw(rt, "skip")
		hasInProcess := rapid.Bool().Draw(rt, "hasInProcess")
		authMode := rapid.IntRange(0, 3).Draw(rt, "authMode")     // 0=nil, 1=deny, 2=allowAll, 3=allowRoles
		runnerMode := rapid.IntRange(0, 2).Draw(rt, "runnerMode") // 0=nil, 1=refuse, 2=stub

		var auth host.ProgramAuthorizer
		rolePermitted := false
		switch authMode {
		case 0:
			auth = nil
		case 1:
			auth = host.DenyAllPrograms()
		case 2:
			auth = host.AllowAllPrograms()
			rolePermitted = true
		case 3:
			auth = host.AllowProgramRoles(permitted...)
			rolePermitted = slices.Contains(permitted, reqRole)
		}

		inProcCalls := 0
		var inProc func(context.Context) (host.ProgramResult, error)
		if hasInProcess {
			inProc = func(context.Context) (host.ProgramResult, error) {
				inProcCalls++
				return host.ProgramResult{Stdout: []byte("cb")}, nil
			}
		}

		runnerCalls := 0
		var runner host.ProgramRunner
		switch runnerMode {
		case 0:
			runner = nil
		case 1:
			runner = host.RefuseProgramRunner()
		case 2:
			runner = host.ProgramRunnerFunc(func(_ context.Context, r host.ProgramRequest) (host.ProgramResult, error) {
				runnerCalls++
				return host.ProgramResult{Stdout: []byte("exec:" + r.Program)}, nil
			})
		}

		argsCopy := slices.Clone(args)
		req := host.ProgramRequest{
			Program: progName,
			Role:    reqRole,
			Args:    argsCopy,
			Origin:  config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "config"},
		}

		res, ran, err := host.ExecuteOrSkipProgram(context.Background(), skip, inProc, req, auth, runner)

		switch {
		case skip:
			if err != nil || ran || inProcCalls != 0 || runnerCalls != 0 {
				rt.Fatalf("skip=true: got (ran=%v, inProc=%d, runner=%d, err=%v)", ran, inProcCalls, runnerCalls, err)
			}
		case hasInProcess:
			if err != nil || !ran || inProcCalls != 1 || runnerCalls != 0 || string(res.Stdout) != "cb" {
				rt.Fatalf("inProcess: got (res=%+v, ran=%v, inProc=%d, runner=%d, err=%v)", res, ran, inProcCalls, runnerCalls, err)
			}
		case !rolePermitted || runnerMode != 2:
			if !errors.Is(err, host.ErrProgramRefused) || ran || inProcCalls != 0 || runnerCalls != 0 {
				rt.Fatalf("expected refusal: got (ran=%v, inProc=%d, runner=%d, err=%v)", ran, inProcCalls, runnerCalls, err)
			}
			var refErr *host.ProgramRefusedError
			if !errors.As(err, &refErr) || refErr.Program != progName || refErr.Role != reqRole || !slices.Equal(refErr.Args, args) {
				rt.Fatalf("refused error data mismatch: %+v", refErr)
			}
		default:
			if err != nil || !ran || inProcCalls != 0 || runnerCalls != 1 || string(res.Stdout) != "exec:"+progName {
				rt.Fatalf("expected execution: got (res=%+v, ran=%v, inProc=%d, runner=%d, err=%v)", res, ran, inProcCalls, runnerCalls, err)
			}
		}
	})
}
