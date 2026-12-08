package host

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/lib/quote"
)

const defaultShellPath = "/bin/sh"

// needsShellDispatch reports whether cmd contains any POSIX shell syntax
// character (whitespace, operator, redirection, grouping, quoting, expansion,
// assignment, glob, or comment introducer) requiring execution through a shell.
func needsShellDispatch(cmd string) bool {
	for i := 0; i < len(cmd); i++ {
		switch cmd[i] {
		case ' ', '\t', '\n':
			return true
		case '|', '&', ';', '<', '>', '(', ')':
			return true
		case '\'', '"', '\\':
			return true
		case '$', '`', '~', '=', '#', '*', '?', '[':
			return true
		}
	}
	return false
}

// ExpandPercentPath expands command-template placeholders for a repository-relative
// path, substituting "%%" with "%" and "%f" with [quote.SQQuote](relPath) while
// leaving any other "%x" sequence or trailing "%" literal.
func ExpandPercentPath(cmdTemplate, relPath string) string {
	if strings.IndexByte(cmdTemplate, '%') < 0 {
		return cmdTemplate
	}
	var b strings.Builder
	b.Grow(len(cmdTemplate) + len(relPath) + 2)
	for i := 0; i < len(cmdTemplate); i++ {
		if cmdTemplate[i] != '%' {
			b.WriteByte(cmdTemplate[i])
			continue
		}
		if i+1 < len(cmdTemplate) {
			switch cmdTemplate[i+1] {
			case '%':
				b.WriteByte('%')
				i++
				continue
			case 'f':
				b.WriteString(quote.SQQuote(relPath))
				i++
				continue
			}
		}
		b.WriteByte('%')
	}
	return b.String()
}

// PrepareShellCommand resolves rawCmd and extraArgs into an executable program
// and argument slice using shell command dispatch rules: commands containing
// shell metacharacters run under shellPath (defaulting to "/bin/sh" when empty)
// with "-c", whereas plain command names without metacharacters execute directly.
func PrepareShellCommand(shellPath, rawCmd string, extraArgs ...string) (prog string, args []string) {
	if shellPath == "" {
		shellPath = defaultShellPath
	}
	if needsShellDispatch(rawCmd) {
		if len(extraArgs) == 0 {
			return shellPath, []string{"-c", rawCmd}
		}
		out := make([]string, 0, 3+len(extraArgs))
		out = append(out, "-c", rawCmd+" \"$@\"", rawCmd)
		out = append(out, extraArgs...)
		return shellPath, out
	}
	return rawCmd, slices.Clone(extraArgs)
}

// PrepareShellCommandPrefix splits rawCmd into a direct `(program, baseArgs,
// false)` prefix via [quote.SplitSimpleShellCommand] when rawCmd contains no
// shell operators, expansions, or globs, or wraps it as `(shellPath, ["-c",
// rawCmd + " \"$@\"", rawCmd], true)` so callers that append positional
// arguments at invocation time pass them safely through `"$@"`.
func PrepareShellCommandPrefix(shellPath, rawCmd string) (prog string, baseArgs []string, useShell bool) {
	if shellPath == "" {
		shellPath = defaultShellPath
	}
	if words, ok := splitDirectShellCommand(rawCmd); ok {
		return words[0], words[1:], false
	}
	return shellPath, []string{"-c", rawCmd + " \"$@\"", rawCmd}, true
}

// RunningProgram represents an active streaming subprocess with bidirectional
// standard input/output pipes and captured standard error.
type RunningProgram interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() []byte
	Wait() (exitCode int, err error)
	Close() error
}

// ProgramStreamer starts an authorized [ProgramRequest] with attached streaming
// standard input and output pipes.
type ProgramStreamer interface {
	StartProgram(ctx context.Context, req ProgramRequest) (RunningProgram, error)
}

// ProgramStreamerFunc adapts a function to [ProgramStreamer].
type ProgramStreamerFunc func(ctx context.Context, req ProgramRequest) (RunningProgram, error)

// StartProgram implements [ProgramStreamer].
func (f ProgramStreamerFunc) StartProgram(ctx context.Context, req ProgramRequest) (RunningProgram, error) {
	if ctx == nil {
		panic("host: nil context.Context in StartProgram is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Origin:  req.Origin,
		}
	}
	return f(ctx, req)
}

// RefuseProgramStreamer returns a [ProgramStreamer] that refuses all external
// subprocess execution with [*ProgramRefusedError] without spawning any process.
func RefuseProgramStreamer() ProgramStreamer {
	return ProgramStreamerFunc(nil)
}

type onceWriteCloser struct {
	w    io.WriteCloser
	once sync.Once
	err  error
}

func (c *onceWriteCloser) Write(p []byte) (int, error) {
	return c.w.Write(p)
}

func (c *onceWriteCloser) Close() error {
	c.once.Do(func() {
		err := c.w.Close()
		if !errors.Is(err, os.ErrClosed) {
			c.err = err
		}
	})
	return c.err
}

type onceReadCloser struct {
	r    io.ReadCloser
	once sync.Once
	err  error
}

func (c *onceReadCloser) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *onceReadCloser) Close() error {
	c.once.Do(func() {
		err := c.r.Close()
		if !errors.Is(err, os.ErrClosed) {
			c.err = err
		}
	})
	return c.err
}

type execRunningProgram struct {
	cmd        *exec.Cmd
	stdin      *onceWriteCloser
	stdout     *onceReadCloser
	stderrPipe io.ReadCloser

	stderrMu   sync.Mutex
	stderrBuf  []byte
	stderrDone chan struct{}

	waitOnce  sync.Once
	waited    atomic.Bool
	exitCode  int
	waitErr   error
	closeOnce sync.Once
}

func (p *execRunningProgram) Stdin() io.WriteCloser { return p.stdin }
func (p *execRunningProgram) Stdout() io.ReadCloser { return p.stdout }

func (p *execRunningProgram) Stderr() []byte {
	p.stderrMu.Lock()
	out := slices.Clone(p.stderrBuf)
	p.stderrMu.Unlock()
	return out
}

func (p *execRunningProgram) drainStderr() {
	defer close(p.stderrDone)
	var chunk [4096]byte
	for {
		n, err := p.stderrPipe.Read(chunk[:])
		if n > 0 {
			p.stderrMu.Lock()
			p.stderrBuf = append(p.stderrBuf, chunk[:n]...)
			p.stderrMu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (p *execRunningProgram) Wait() (int, error) {
	p.waitOnce.Do(func() {
		<-p.stderrDone
		p.waitErr = p.cmd.Wait()
		if p.cmd.ProcessState != nil {
			p.exitCode = p.cmd.ProcessState.ExitCode()
		} else if p.waitErr != nil {
			p.exitCode = -1
		}
		p.waited.Store(true)
	})
	return p.exitCode, p.waitErr
}

func (p *execRunningProgram) Close() error {
	p.closeOnce.Do(func() {
		if !p.waited.Load() && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.stdin.Close()
		_ = p.stdout.Close()
		_ = p.stderrPipe.Close()
		_, _ = p.Wait()
	})
	return nil
}

// ExecProgramStreamer returns a [ProgramStreamer] backed by [os/exec.CommandContext].
func ExecProgramStreamer() ProgramStreamer {
	return ProgramStreamerFunc(func(ctx context.Context, req ProgramRequest) (RunningProgram, error) {
		if ctx == nil {
			panic("host: nil context.Context in StartProgram is misuse")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var (
			startedCmd *exec.Cmd
			stdinPipe  io.WriteCloser
			stdoutPipe io.ReadCloser
			stderrPipe io.ReadCloser
		)
		err := retryOnTextFileBusy(ctx, func() (bool, error) {
			cmd, bErr := buildExecCommand(ctx, req)
			if bErr != nil {
				return false, bErr
			}
			inP, pErr := cmd.StdinPipe()
			if pErr != nil {
				return false, pErr
			}
			outP, pErr := cmd.StdoutPipe()
			if pErr != nil {
				_ = inP.Close()
				return false, pErr
			}
			errP, pErr := cmd.StderrPipe()
			if pErr != nil {
				_ = inP.Close()
				_ = outP.Close()
				return false, pErr
			}
			if sErr := cmd.Start(); sErr != nil {
				_ = inP.Close()
				_ = outP.Close()
				_ = errP.Close()
				return cmd.Process != nil, sErr
			}
			startedCmd = cmd
			stdinPipe = inP
			stdoutPipe = outP
			stderrPipe = errP
			return true, nil
		})
		if err != nil {
			return nil, err
		}
		prog := &execRunningProgram{
			cmd:        startedCmd,
			stdin:      &onceWriteCloser{w: stdinPipe},
			stdout:     &onceReadCloser{r: stdoutPipe},
			stderrPipe: stderrPipe,
			stderrDone: make(chan struct{}),
		}
		go prog.drainStderr()
		return prog, nil
	})
}

// StartOrSkipProgram runs inProcessCallback directly when non-nil (without
// requiring external program permission), skips execution without error when
// skip is true, or authorizes and starts req via auth and streamer, failing
// with [*ProgramRefusedError] when external program execution is not permitted
// or no streamer was supplied.
func StartOrSkipProgram(
	ctx context.Context,
	skip bool,
	inProcessCallback func(context.Context) (RunningProgram, error),
	req ProgramRequest,
	auth ProgramAuthorizer,
	streamer ProgramStreamer,
) (RunningProgram, bool, error) {
	if ctx == nil {
		panic("host: nil context.Context in StartOrSkipProgram is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if skip {
		return nil, false, nil
	}
	if inProcessCallback != nil {
		prog, err := inProcessCallback(ctx)
		return prog, true, err
	}
	hasStreamer := streamer != nil
	if fn, ok := streamer.(ProgramStreamerFunc); ok && fn == nil {
		hasStreamer = false
	}
	if err := AuthorizeProgram(ctx, req, auth, hasStreamer); err != nil {
		return nil, false, err
	}
	prog, err := streamer.StartProgram(ctx, req)
	if errors.Is(err, ErrProgramRefused) {
		return nil, false, err
	}
	return prog, true, err
}
