package host_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubRunningProgram struct {
	stdinBuf  bytes.Buffer
	stdoutBuf *bytes.Reader
	stderr    []byte
	exitCode  int
	closed    bool
}

func newStubRunningProgram(stdout string) *stubRunningProgram {
	return &stubRunningProgram{
		stdoutBuf: bytes.NewReader([]byte(stdout)),
	}
}

func (s *stubRunningProgram) Stdin() io.WriteCloser {
	return nopWriteCloser{Writer: &s.stdinBuf}
}

func (s *stubRunningProgram) Stdout() io.ReadCloser {
	return io.NopCloser(s.stdoutBuf)
}

func (s *stubRunningProgram) Stderr() []byte {
	return slices.Clone(s.stderr)
}

func (s *stubRunningProgram) Wait() (int, error) {
	return s.exitCode, nil
}

func (s *stubRunningProgram) Close() error {
	s.closed = true
	return nil
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }

func TestExpandPercentPath(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-content-filter-single-command")

	cases := []struct {
		name     string
		template string
		relPath  string
		want     string
	}{
		{
			name:     "no percent",
			template: "cat",
			relPath:  "dir/file.txt",
			want:     "cat",
		},
		{
			name:     "single path placeholder",
			template: "my-filter --file=%f",
			relPath:  "dir/sub file.txt",
			want:     "my-filter --file='dir/sub file.txt'",
		},
		{
			name:     "path with single quote and exclamation",
			template: "my-filter %f %f",
			relPath:  "a'b!d.txt",
			want:     `my-filter 'a'\''b'\!'d.txt' 'a'\''b'\!'d.txt'`,
		},
		{
			name:     "escaped percent and unknown placeholders and trailing percent",
			template: "run %% %f %%%f %x %z %",
			relPath:  "notes.txt",
			want:     "run % 'notes.txt' %'notes.txt' %x %z %",
		},
		{
			name:     "empty path",
			template: "filter %f",
			relPath:  "",
			want:     "filter ''",
		},
	}

	for _, tc := range cases {
		if got := host.ExpandPercentPath(tc.template, tc.relPath); got != tc.want {
			t.Fatalf("%s: ExpandPercentPath(%q, %q) = %q, want %q", tc.name, tc.template, tc.relPath, got, tc.want)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		relPath := rapid.StringMatching(`[A-Za-z0-9_./ '!$-]{0,24}`).Draw(rt, "relPath")
		tokens := rapid.SliceOfN(
			rapid.SampledFrom([]string{"plain", " ", "%%", "%f", "%x", "%s", "%"}),
			0,
			10,
		).Draw(rt, "tokens")
		tmpl := strings.Join(tokens, "")

		// Reference step-by-step expansion oracle.
		var want strings.Builder
		for i := 0; i < len(tmpl); i++ {
			if tmpl[i] != '%' {
				want.WriteByte(tmpl[i])
				continue
			}
			if i+1 < len(tmpl) && tmpl[i+1] == '%' {
				want.WriteByte('%')
				i++
				continue
			}
			if i+1 < len(tmpl) && tmpl[i+1] == 'f' {
				want.WriteString(quote.SQQuote(relPath))
				i++
				continue
			}
			want.WriteByte('%')
		}
		if got := host.ExpandPercentPath(tmpl, relPath); got != want.String() {
			rt.Fatalf("ExpandPercentPath(%q, %q) = %q, want %q", tmpl, relPath, got, want.String())
		}
	})
}

func TestPrepareShellCommand(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-content-filter-single-command")

	// Direct execution when rawCmd contains zero shell metacharacters.
	origExtra := []string{"--one", "--two"}
	prog, args := host.PrepareShellCommand("", "/usr/local/bin/my-filter", origExtra...)
	if prog != "/usr/local/bin/my-filter" || !slices.Equal(args, []string{"--one", "--two"}) {
		t.Fatalf("PrepareShellCommand direct = (%q, %v)", prog, args)
	}
	args[0] = "mutated"
	if origExtra[0] != "--one" {
		t.Fatalf("PrepareShellCommand aliased extraArgs: %v", origExtra)
	}

	prog, args = host.PrepareShellCommand("/custom/shell", "simple-tool")
	if prog != "simple-tool" || len(args) != 0 {
		t.Fatalf("PrepareShellCommand simple no-args = (%q, %v)", prog, args)
	}

	// Every POSIX shell syntax byte forces shell invocation.
	shellMeta := []byte{
		' ', '\t', '\n',
		'|', '&', ';', '<', '>', '(', ')',
		'\'', '"', '\\',
		'$', '`', '~', '=', '#', '*', '?', '[',
	}
	for _, b := range shellMeta {
		meta := string(b)
		raw := "cmd" + meta + "tail"

		pNoArgs, aNoArgs := host.PrepareShellCommand("", raw)
		if pNoArgs != "/bin/sh" || !slices.Equal(aNoArgs, []string{"-c", raw}) {
			t.Fatalf("meta %q no extraArgs = (%q, %v)", meta, pNoArgs, aNoArgs)
		}

		pExtra, aExtra := host.PrepareShellCommand("/custom/sh", raw, "x", "y")
		wantExtra := []string{"-c", raw + ` "$@"`, raw, "x", "y"}
		if pExtra != "/custom/sh" || !slices.Equal(aExtra, wantExtra) {
			t.Fatalf("meta %q with extraArgs = (%q, %v), want (/custom/sh, %v)", meta, pExtra, aExtra, wantExtra)
		}
	}

	// Verify runtime shell execution preserves rawCmd as $0 and extraArgs as $1, $2.
	rawScript := `printf '%s|%s|%s' "$0" "$1" "$2"; :`
	shProg, shArgs := host.PrepareShellCommand("", rawScript, "first-arg", "second-arg")
	shRes, shErr := host.ExecProgramRunner().RunProgram(context.Background(), host.ProgramRequest{
		Program: shProg,
		Role:    host.RoleFilter,
		Args:    shArgs,
	})
	if shErr != nil || shRes.ExitCode != 0 {
		t.Fatalf("PrepareShellCommand runtime execution = (%+v, %v)", shRes, shErr)
	}
	wantOut := rawScript + "|first-arg|second-arg"
	if string(shRes.Stdout) != wantOut {
		t.Fatalf("PrepareShellCommand $0/$1/$2 stdout = %q, want %q", string(shRes.Stdout), wantOut)
	}
}

func TestStartOrSkipProgramDecisionMatrixAndCancellation(t *testing.T) {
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

	ctx := context.Background()
	req := host.ProgramRequest{
		Program: "filter-proc",
		Role:    host.RoleFilter,
		Args:    []string{"--serve"},
		Origin:  config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"},
	}

	// Nil streamer or RefuseProgramStreamer refuses with cloned Args.
	_, started, err := host.StartOrSkipProgram(ctx, false, nil, req, host.AllowAllPrograms(), nil)
	if !errors.Is(err, host.ErrProgramRefused) || started {
		t.Fatalf("StartOrSkipProgram nil streamer = (started=%v, err=%v), want ErrProgramRefused", started, err)
	}
	var refErr *host.ProgramRefusedError
	if !errors.As(err, &refErr) || !refErr.IsProgramRefusal() || !slices.Equal(refErr.Args, []string{"--serve"}) {
		t.Fatalf("refused error = %+v", refErr)
	}
	refErr.Args[0] = "changed"
	if req.Args[0] != "--serve" {
		t.Fatalf("ProgramRefusedError.Args aliased req.Args: %v", req.Args)
	}

	directProg, directErr := host.RefuseProgramStreamer().StartProgram(ctx, req)
	if !errors.Is(directErr, host.ErrProgramRefused) || directProg != nil {
		t.Fatalf("RefuseProgramStreamer direct = (%v, %v), want (nil, ErrProgramRefused)", directProg, directErr)
	}

	// Cancelled context returns context.Canceled ahead of refusal.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for name, streamer := range map[string]host.ProgramStreamer{
		"RefuseProgramStreamer": host.RefuseProgramStreamer(),
		"ExecProgramStreamer":   host.ExecProgramStreamer(),
	} {
		_, sErr := streamer.StartProgram(canceledCtx, req)
		if !errors.Is(sErr, context.Canceled) || errors.Is(sErr, host.ErrProgramRefused) {
			t.Fatalf("%s(canceledCtx) = %v, want context.Canceled", name, sErr)
		}
	}
	_, started, err = host.StartOrSkipProgram(canceledCtx, false, nil, req, host.AllowAllPrograms(), host.RefuseProgramStreamer())
	if !errors.Is(err, context.Canceled) || started {
		t.Fatalf("StartOrSkipProgram(canceledCtx) = (started=%v, err=%v), want (false, context.Canceled)", started, err)
	}

	// Nil context panics.
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _, _ = host.StartOrSkipProgram(nil, false, nil, req, host.DenyAllPrograms(), host.RefuseProgramStreamer())
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = host.RefuseProgramStreamer().StartProgram(nil, req)
	})
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = host.ExecProgramStreamer().StartProgram(nil, req)
	})

	// Property test over full decision matrix.
	roles := []host.ProgramRole{
		host.RoleHook,
		host.RoleFilter,
		host.RoleSigner,
		host.RoleSSH,
	}
	rapid.Check(t, func(rt *rapid.T) {
		reqRole := rapid.SampledFrom(roles).Draw(rt, "reqRole")
		permitted := rapid.SliceOfDistinct(rapid.SampledFrom(roles), func(r host.ProgramRole) host.ProgramRole { return r }).Draw(rt, "permitted")
		skip := rapid.Bool().Draw(rt, "skip")
		hasInProc := rapid.Bool().Draw(rt, "hasInProc")
		authMode := rapid.IntRange(0, 3).Draw(rt, "authMode")
		streamMode := rapid.IntRange(0, 2).Draw(rt, "streamMode")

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
		var inProc func(context.Context) (host.RunningProgram, error)
		if hasInProc {
			inProc = func(context.Context) (host.RunningProgram, error) {
				inProcCalls++
				return newStubRunningProgram("inproc"), nil
			}
		}

		streamCalls := 0
		var streamer host.ProgramStreamer
		switch streamMode {
		case 0:
			streamer = nil
		case 1:
			streamer = host.RefuseProgramStreamer()
		case 2:
			streamer = host.ProgramStreamerFunc(func(_ context.Context, r host.ProgramRequest) (host.RunningProgram, error) {
				streamCalls++
				return newStubRunningProgram("stream:" + r.Program), nil
			})
		}

		r := host.ProgramRequest{
			Program: "proc",
			Role:    reqRole,
			Args:    []string{"a1"},
		}
		rp, ok, sErr := host.StartOrSkipProgram(ctx, skip, inProc, r, auth, streamer)
		switch {
		case skip:
			if sErr != nil || ok || rp != nil || inProcCalls != 0 || streamCalls != 0 {
				rt.Fatalf("skip: got (rp=%v, ok=%v, inProc=%d, stream=%d, err=%v)", rp, ok, inProcCalls, streamCalls, sErr)
			}
		case hasInProc:
			if sErr != nil || !ok || rp == nil || inProcCalls != 1 || streamCalls != 0 {
				rt.Fatalf("inProc: got (rp=%v, ok=%v, inProc=%d, stream=%d, err=%v)", rp, ok, inProcCalls, streamCalls, sErr)
			}
			_ = rp.Close()
		case !rolePermitted || streamMode != 2:
			if !errors.Is(sErr, host.ErrProgramRefused) || ok || rp != nil {
				rt.Fatalf("refusal: got (rp=%v, ok=%v, err=%v)", rp, ok, sErr)
			}
		default:
			if sErr != nil || !ok || rp == nil || streamCalls != 1 {
				rt.Fatalf("stream: got (rp=%v, ok=%v, stream=%d, err=%v)", rp, ok, streamCalls, sErr)
			}
			_ = rp.Close()
		}
	})
}

func TestExecProgramStreamerDuplexStreamingStderrExitAndEarlyClose(t *testing.T) {
	stipulate.Covers(t,
		"REQ-host-program-permission",
		"REQ-config-like-git-programs",
		"REQ-host-truthful",
	)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("PARENT_ONLY_SECRET", "do-not-leak")
	ctx := context.Background()

	// 1. Full-duplex line-by-line exchange BEFORE closing Stdin, plus concurrent Stderr() reads.
	rp, started, err := host.StartOrSkipProgram(
		ctx,
		false,
		nil,
		host.ProgramRequest{
			Program: exe,
			Role:    host.RoleFilter,
			Env: []string{
				"GITGO_PROGRAM_STREAM_HELPER=1",
				"STREAM_ECHO_STDERR=1",
				"STREAM_FINAL_STDERR=done-err",
			},
		},
		host.AllowProgramRoles(host.RoleFilter),
		host.ExecProgramStreamer(),
	)
	if err != nil || !started {
		t.Fatalf("StartOrSkipProgram duplex = (started=%v, err=%v)", started, err)
	}

	var stderrPollWG sync.WaitGroup
	stopPoll := make(chan struct{})
	stderrPollWG.Add(1)
	go func() {
		defer stderrPollWG.Done()
		for {
			select {
			case <-stopPoll:
				return
			default:
				_ = rp.Stderr()
			}
		}
	}()

	outReader := bufio.NewReader(rp.Stdout())
	for _, item := range []struct {
		send string
		want string
	}{
		{"alpha\n", "ALPHA\n"},
		{"beta\n", "BETA\n"},
		{"gamma\n", "GAMMA\n"},
	} {
		if _, wErr := io.WriteString(rp.Stdin(), item.send); wErr != nil {
			close(stopPoll)
			stderrPollWG.Wait()
			_ = rp.Close()
			t.Fatalf("write %q: %v", item.send, wErr)
		}
		gotLine, rErr := outReader.ReadString('\n')
		if rErr != nil || gotLine != item.want {
			close(stopPoll)
			stderrPollWG.Wait()
			_ = rp.Close()
			t.Fatalf("read after %q = (%q, %v), want (%q, nil)", item.send, gotLine, rErr, item.want)
		}
	}
	if cErr := rp.Stdin().Close(); cErr != nil {
		close(stopPoll)
		stderrPollWG.Wait()
		_ = rp.Close()
		t.Fatalf("Stdin().Close: %v", cErr)
	}
	rest, rErr := io.ReadAll(outReader)
	if rErr != nil || len(rest) != 0 {
		close(stopPoll)
		stderrPollWG.Wait()
		_ = rp.Close()
		t.Fatalf("ReadAll remainder = (%q, %v)", string(rest), rErr)
	}

	exitCode, waitErr := rp.Wait()
	close(stopPoll)
	stderrPollWG.Wait()
	if waitErr != nil || exitCode != 0 {
		_ = rp.Close()
		t.Fatalf("Wait() = (%d, %v), want (0, nil)", exitCode, waitErr)
	}
	// Idempotent second Wait() and Close().
	exitCode2, waitErr2 := rp.Wait()
	if waitErr2 != nil || exitCode2 != 0 {
		_ = rp.Close()
		t.Fatalf("second Wait() = (%d, %v), want (0, nil)", exitCode2, waitErr2)
	}
	wantStderr := "err:alpha\nerr:beta\nerr:gamma\ndone-err"
	if gotStderr := string(rp.Stderr()); gotStderr != wantStderr {
		_ = rp.Close()
		t.Fatalf("Stderr() = %q, want %q", gotStderr, wantStderr)
	}
	if err := rp.Close(); err != nil {
		t.Fatalf("first Close() = %v", err)
	}
	if err := rp.Close(); err != nil {
		t.Fatalf("second Close() = %v", err)
	}

	// 2. WorkingDir, explicit Env isolation, and non-zero exit code.
	workDir := filepath.Join(t.TempDir(), "stream-wd")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	envRP, _, err := host.StartOrSkipProgram(
		ctx,
		false,
		nil,
		host.ProgramRequest{
			Program:    exe,
			Role:       host.RoleFilter,
			Args:       []string{"one", "two"},
			WorkingDir: workDir,
			Env: []string{
				"GITGO_PROGRAM_STREAM_HELPER=1",
				"STREAM_MODE=env-wd",
				"HELPER_MARKER=ok",
			},
		},
		host.AllowAllPrograms(),
		host.ExecProgramStreamer(),
	)
	if err != nil {
		t.Fatalf("StartOrSkipProgram env-wd: %v", err)
	}
	envOut, err := io.ReadAll(envRP.Stdout())
	if err != nil {
		_ = envRP.Close()
		t.Fatalf("ReadAll env-wd: %v", err)
	}
	if code, wErr := envRP.Wait(); wErr != nil || code != 0 {
		_ = envRP.Close()
		t.Fatalf("env-wd Wait = (%d, %v)", code, wErr)
	}
	_ = envRP.Close()
	if want := "wd=stream-wd|marker=ok|leaked=|args=one,two"; string(envOut) != want {
		t.Fatalf("env-wd stdout = %q, want %q", string(envOut), want)
	}

	failRP, _, err := host.StartOrSkipProgram(
		ctx,
		false,
		nil,
		host.ProgramRequest{
			Program: exe,
			Role:    host.RoleFilter,
			Env: []string{
				"GITGO_PROGRAM_STREAM_HELPER=1",
				"STREAM_FINAL_STDERR=bad-stream",
				"STREAM_EXIT_CODE=11",
			},
		},
		host.AllowAllPrograms(),
		host.ExecProgramStreamer(),
	)
	if err != nil {
		t.Fatalf("StartOrSkipProgram failRP: %v", err)
	}
	_ = failRP.Stdin().Close()
	_, _ = io.ReadAll(failRP.Stdout())
	failCode, failErr := failRP.Wait()
	if failErr == nil || errors.Is(failErr, host.ErrProgramRefused) || failCode != 11 {
		_ = failRP.Close()
		t.Fatalf("failRP Wait = (%d, %v), want (11, non-refusal error)", failCode, failErr)
	}
	if string(failRP.Stderr()) != "bad-stream" {
		_ = failRP.Close()
		t.Fatalf("failRP Stderr = %q, want %q", string(failRP.Stderr()), "bad-stream")
	}
	_ = failRP.Close()

	// 3. Early Close() terminates a hung subprocess that ignores Stdin EOF and joins Wait().
	hangRP, _, err := host.StartOrSkipProgram(
		ctx,
		false,
		nil,
		host.ProgramRequest{
			Program: exe,
			Role:    host.RoleFilter,
			Env: []string{
				"GITGO_PROGRAM_STREAM_HELPER=1",
				"STREAM_MODE=hang",
			},
		},
		host.AllowAllPrograms(),
		host.ExecProgramStreamer(),
	)
	if err != nil {
		t.Fatalf("StartOrSkipProgram hangRP: %v", err)
	}
	hangReader := bufio.NewReader(hangRP.Stdout())
	readyLine, err := hangReader.ReadString('\n')
	if err != nil || readyLine != "ready\n" {
		_ = hangRP.Close()
		t.Fatalf("hangRP ready = (%q, %v)", readyLine, err)
	}
	if err := hangRP.Close(); err != nil {
		t.Fatalf("hangRP Close() = %v", err)
	}
	if _, wErr := hangRP.Wait(); wErr == nil {
		t.Fatal("hangRP Wait() after forced Close() returned nil error, want signal error")
	}

	// 4. Bare program name resolution honors explicit req.Env PATH and req.WorkingDir
	// rather than leaking the parent process's ambient PATH.
	isoRoot := t.TempDir()
	customBinDir := filepath.Join(isoRoot, "custom-bin")
	relWorkDir := filepath.Join(isoRoot, "work")
	relBinDir := filepath.Join(relWorkDir, "local-bin")
	emptyBinDir := filepath.Join(isoRoot, "empty-bin")
	for _, d := range []string{customBinDir, relBinDir, emptyBinDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	linkOrCopyExecutable := func(src, dst string) {
		if err := os.Link(src, dst); err == nil {
			return
		}
		raw, rErr := os.ReadFile(src)
		if rErr != nil {
			t.Fatalf("ReadFile(%s): %v", src, rErr)
		}
		if wErr := os.WriteFile(dst, raw, 0o755); wErr != nil {
			t.Fatalf("WriteFile(%s): %v", dst, wErr)
		}
	}
	exeExt := ""
	if runtime.GOOS == "windows" {
		exeExt = ".exe"
	}
	linkOrCopyExecutable(exe, filepath.Join(customBinDir, "gitgo-custom-tool"+exeExt))
	linkOrCopyExecutable(exe, filepath.Join(relBinDir, "gitgo-rel-tool"+exeExt))

	// ExecProgramRunner resolves bare name from req.Env PATH (not in parent os.Getenv("PATH")).
	runRes, runErr := host.ExecProgramRunner().RunProgram(ctx, host.ProgramRequest{
		Program:    "gitgo-custom-tool",
		Role:       host.RoleFilter,
		Args:       []string{"argA"},
		WorkingDir: relWorkDir,
		Env: []string{
			"PATH=" + customBinDir,
			"GITGO_PROGRAM_STREAM_HELPER=1",
			"STREAM_MODE=env-wd",
			"HELPER_MARKER=from-req-path",
		},
	})
	if runErr != nil || runRes.ExitCode != 0 {
		t.Fatalf("ExecProgramRunner bare tool in req.Env PATH = (%+v, %v)", runRes, runErr)
	}
	if want := "wd=work|marker=from-req-path|leaked=|args=argA"; string(runRes.Stdout) != want {
		t.Fatalf("ExecProgramRunner bare tool stdout = %q, want %q", string(runRes.Stdout), want)
	}

	// ExecProgramStreamer resolves relative PATH entry ("local-bin") against req.WorkingDir.
	relRP, err := host.ExecProgramStreamer().StartProgram(ctx, host.ProgramRequest{
		Program:    "gitgo-rel-tool",
		Role:       host.RoleFilter,
		Args:       []string{"relArg"},
		WorkingDir: relWorkDir,
		Env: []string{
			"PATH=local-bin",
			"GITGO_PROGRAM_STREAM_HELPER=1",
			"STREAM_MODE=env-wd",
			"HELPER_MARKER=rel-path",
		},
	})
	if err != nil {
		t.Fatalf("ExecProgramStreamer relative PATH = %v", err)
	}
	relOut, _ := io.ReadAll(relRP.Stdout())
	_, _ = relRP.Wait()
	_ = relRP.Close()
	if want := "wd=work|marker=rel-path|leaked=|args=relArg"; string(relOut) != want {
		t.Fatalf("ExecProgramStreamer relative PATH stdout = %q, want %q", string(relOut), want)
	}

	// Truly downward relative req.WorkingDir ("work" from t.Chdir(isoRoot)) does not
	// double-join WorkingDir before child chdir(cmd.Dir) on either "./..." Program or
	// bare Program in relative/dot PATH.
	t.Chdir(isoRoot)
	relSlashRes, relSlashErr := host.ExecProgramRunner().RunProgram(ctx, host.ProgramRequest{
		Program:    filepath.Join(".", "local-bin", "gitgo-rel-tool"),
		Role:       host.RoleFilter,
		Args:       []string{"slashRel"},
		WorkingDir: "work",
		Env: []string{
			"GITGO_PROGRAM_STREAM_HELPER=1",
			"STREAM_MODE=env-wd",
			"HELPER_MARKER=slash-rel-wd",
		},
	})
	if relSlashErr != nil || relSlashRes.ExitCode != 0 {
		t.Fatalf("ExecProgramRunner relative WorkingDir + ./local-bin/tool = (%+v, %v)", relSlashRes, relSlashErr)
	}
	if want := "wd=work|marker=slash-rel-wd|leaked=|args=slashRel"; string(relSlashRes.Stdout) != want {
		t.Fatalf("ExecProgramRunner relative WorkingDir slash stdout = %q, want %q", string(relSlashRes.Stdout), want)
	}
	relBareRes, relBareErr := host.ExecProgramRunner().RunProgram(ctx, host.ProgramRequest{
		Program:    "gitgo-rel-tool",
		Role:       host.RoleFilter,
		Args:       []string{"bareRel"},
		WorkingDir: "work",
		Env: []string{
			"PATH=local-bin",
			"GITGO_PROGRAM_STREAM_HELPER=1",
			"STREAM_MODE=env-wd",
			"HELPER_MARKER=bare-rel-wd",
		},
	})
	if relBareErr != nil || relBareRes.ExitCode != 0 {
		t.Fatalf("ExecProgramRunner relative WorkingDir + bare tool in PATH=local-bin = (%+v, %v)", relBareRes, relBareErr)
	}
	if want := "wd=work|marker=bare-rel-wd|leaked=|args=bareRel"; string(relBareRes.Stdout) != want {
		t.Fatalf("ExecProgramRunner relative WorkingDir bare stdout = %q, want %q", string(relBareRes.Stdout), want)
	}

	// Restricted req.Env PATH does NOT leak ambient host PATH binaries (such as "sh").
	if _, leakErr := host.ExecProgramRunner().RunProgram(ctx, host.ProgramRequest{
		Program: "sh",
		Role:    host.RoleFilter,
		Args:    []string{"-c", "exit 0"},
		Env:     []string{"PATH=" + emptyBinDir},
	}); leakErr == nil {
		t.Fatal("ExecProgramRunner resolved bare 'sh' from ambient host PATH despite restricted req.Env PATH")
	}
	if _, leakErr := host.ExecProgramStreamer().StartProgram(ctx, host.ProgramRequest{
		Program: "sh",
		Role:    host.RoleFilter,
		Args:    []string{"-c", "exit 0"},
		Env:     []string{"PATH=" + emptyBinDir},
	}); leakErr == nil {
		t.Fatal("ExecProgramStreamer resolved bare 'sh' from ambient host PATH despite restricted req.Env PATH")
	}
}

func TestExecProgramRunnerAndStreamerLargeStdinEarlyExit(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx := context.Background()
	largePayload := bytes.Repeat([]byte("0123456789abcdef"), 24*1024) // 384 KiB (> OS pipe buffer)

	// 1. ExecProgramRunner with >256 KiB stdin and immediate exit 0 / exit 1 child.
	res0, err0 := host.ExecProgramRunner().RunProgram(ctx, host.ProgramRequest{
		Program: exe,
		Role:    host.RoleFilter,
		Stdin:   bytes.NewReader(largePayload),
		Env: []string{
			"GITGO_PROGRAM_STREAM_HELPER=1",
			"STREAM_MODE=early-exit",
			"STREAM_EXIT_CODE=0",
		},
	})
	if err0 != nil || res0.ExitCode != 0 || string(res0.Stdout) != "early-out\n" {
		t.Fatalf("ExecProgramRunner(early exit 0, 384 KiB stdin) = (%+v, %v)", res0, err0)
	}

	res1, err1 := host.ExecProgramRunner().RunProgram(ctx, host.ProgramRequest{
		Program: exe,
		Role:    host.RoleFilter,
		Stdin:   bytes.NewReader(largePayload),
		Env: []string{
			"GITGO_PROGRAM_STREAM_HELPER=1",
			"STREAM_MODE=early-exit",
			"STREAM_EXIT_CODE=1",
		},
	})
	if err1 == nil || res1.ExitCode != 1 || string(res1.Stderr) != "early-err\n" {
		t.Fatalf("ExecProgramRunner(early exit 1, 384 KiB stdin) = (%+v, %v), want exit 1", res1, err1)
	}

	// 2. ExecProgramStreamer with >256 KiB stdin and immediate exit 0 / exit 1 child.
	for _, wantCode := range []int{0, 1} {
		codeEnv := "0"
		if wantCode == 1 {
			codeEnv = "1"
		}
		rp, sErr := host.ExecProgramStreamer().StartProgram(ctx, host.ProgramRequest{
			Program: exe,
			Role:    host.RoleFilter,
			Env: []string{
				"GITGO_PROGRAM_STREAM_HELPER=1",
				"STREAM_MODE=early-exit",
				"STREAM_EXIT_CODE=" + codeEnv,
			},
		})
		if sErr != nil {
			t.Fatalf("StartProgram(exit %d): %v", wantCode, sErr)
		}
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = rp.Stdin().Write(largePayload)
			_ = rp.Stdin().Close()
		}()
		outBytes, _ := io.ReadAll(rp.Stdout())
		<-writeDone
		gotCode, waitErr := rp.Wait()
		_ = rp.Close()
		if gotCode != wantCode || (wantCode == 0 && waitErr != nil) || (wantCode == 1 && waitErr == nil) {
			t.Fatalf("ExecProgramStreamer(exit %d) = (code=%d, out=%q, err=%v)", wantCode, gotCode, outBytes, waitErr)
		}
	}

	// 3. PrepareShellCommandPrefix splits simple commands directly and wraps shell metacharacters with "$@".
	pProg, pArgs, pShell := host.PrepareShellCommandPrefix("/bin/sh", `ssh -i '/my key/id_ed25519' -p 2222`)
	if pShell || pProg != "ssh" || !slices.Equal(pArgs, []string{"-i", "/my key/id_ed25519", "-p", "2222"}) {
		t.Fatalf("PrepareShellCommandPrefix(simple quoted) = (%q, %v, %v)", pProg, pArgs, pShell)
	}
	mProg, mArgs, mShell := host.PrepareShellCommandPrefix("/custom/sh", "FOO=1 ssh")
	if !mShell || mProg != "/custom/sh" || !slices.Equal(mArgs, []string{"-c", `FOO=1 ssh "$@"`, "FOO=1 ssh"}) {
		t.Fatalf("PrepareShellCommandPrefix(meta) = (%q, %v, %v)", mProg, mArgs, mShell)
	}
}
