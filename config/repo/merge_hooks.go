package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
)

func normalizeHookProgramRole(role string) host.ProgramRole {
	if merge.HookRole(role).Valid() {
		return host.RoleHook
	}
	return host.ProgramRole(role)
}

// NewMergeProgramPermissionChecker adapts a [host.ProgramAuthorizer] into a
// [merge.ProgramPermissionChecker] for pre-persistence external hook and
// command authorization.
func NewMergeProgramPermissionChecker(auth host.ProgramAuthorizer, origin config.Origin) merge.ProgramPermissionChecker {
	return merge.ProgramPermissionCheckerFunc(func(ctx context.Context, prog string, role string) error {
		progRole := normalizeHookProgramRole(role)
		req := host.ProgramRequest{
			Program: prog,
			Role:    progRole,
			Origin:  origin,
		}
		if err := host.AuthorizeProgram(ctx, req, auth, true); err != nil {
			if errors.Is(err, host.ErrProgramRefused) {
				return &merge.ProgramRefusedError{
					Program: prog,
					Role:    role,
					Reason:  "external program execution refused",
					Cause:   err,
				}
			}
			return err
		}
		return nil
	})
}

// MergeHookAdapterOptions configures external hook script adapters over
// [host.ProgramAuthorizer] and [host.ProgramRunner].
type MergeHookAdapterOptions struct {
	Authorizer host.ProgramAuthorizer
	Runner     host.ProgramRunner
	WorkingDir string
	Env        []string
	TempDir    string
	Origin     config.Origin
}

// DefaultMergeHookAdapterOptions returns baseline zero-value [MergeHookAdapterOptions].
func DefaultMergeHookAdapterOptions() MergeHookAdapterOptions {
	return MergeHookAdapterOptions{}
}

func combineHookOutput(res host.ProgramResult) []byte {
	if len(res.Stdout) == 0 && len(res.Stderr) == 0 {
		return nil
	}
	out := make([]byte, 0, len(res.Stdout)+len(res.Stderr))
	out = append(out, res.Stdout...)
	out = append(out, res.Stderr...)
	return out
}

func runHookSubprocess(
	ctx context.Context,
	role merge.HookRole,
	scriptPath string,
	args []string,
	stdin []byte,
	opts MergeHookAdapterOptions,
) (host.ProgramResult, []byte, error) {
	req := host.ProgramRequest{
		Program:    scriptPath,
		Role:       host.RoleHook,
		Args:       slices.Clone(args),
		WorkingDir: opts.WorkingDir,
		Env:        slices.Clone(opts.Env),
		Origin:     opts.Origin,
	}
	if stdin != nil {
		req.Stdin = bytes.NewReader(stdin)
	}
	if err := checkMergeProgramAuth(ctx, req, opts.Authorizer, opts.Runner, ""); err != nil {
		return host.ProgramResult{}, nil, err
	}
	res, err := opts.Runner.RunProgram(ctx, req)
	if errors.Is(err, host.ErrProgramRefused) {
		return host.ProgramResult{}, nil, wrapMergeProgramRefusal(scriptPath, host.RoleHook, "", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return host.ProgramResult{}, nil, ctxErr
	}
	combined := combineHookOutput(res)
	if err != nil || res.ExitCode != 0 {
		return res, combined, &merge.HookRefusedError{
			Role:   role,
			Output: combined,
			Cause:  cmpError(err, fmt.Errorf("hook %s (%q) exited with status %d", role, scriptPath, res.ExitCode)),
		}
	}
	return res, combined, nil
}

type externalPreCommitHook struct {
	script string
	opts   MergeHookAdapterOptions
}

var (
	_ merge.PreCommitHook       = externalPreCommitHook{}
	_ merge.ExternalProgramHook = externalPreCommitHook{}
)

// NewPreCommitHook constructs an external `pre-commit` hook adapter
// implementing both [merge.PreCommitHook] and [merge.ExternalProgramHook].
func NewPreCommitHook(scriptPath string, opts MergeHookAdapterOptions) merge.PreCommitHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalPreCommitHook{script: scriptPath, opts: cp}
}

func (h externalPreCommitHook) ProgramName() string { return h.script }

func (h externalPreCommitHook) RunPreCommit(ctx context.Context, _ merge.HookContext) ([]byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in PreCommitHook.RunPreCommit is misuse")
	}
	_, out, err := runHookSubprocess(ctx, merge.HookPreCommit, h.script, nil, nil, h.opts)
	return out, err
}

type externalPrepareCommitMsgHook struct {
	script string
	opts   MergeHookAdapterOptions
}

var (
	_ merge.PrepareCommitMsgHook = externalPrepareCommitMsgHook{}
	_ merge.ExternalProgramHook  = externalPrepareCommitMsgHook{}
)

// NewPrepareCommitMsgHook constructs an external `prepare-commit-msg` hook
// adapter passing `<msg-file> [<provenance> [<commit-id>]]` and reading back
// any modified message bytes from `<msg-file>`.
func NewPrepareCommitMsgHook(scriptPath string, opts MergeHookAdapterOptions) merge.PrepareCommitMsgHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalPrepareCommitMsgHook{script: scriptPath, opts: cp}
}

func (h externalPrepareCommitMsgHook) ProgramName() string { return h.script }

func (h externalPrepareCommitMsgHook) RunPrepareCommitMsg(
	ctx context.Context,
	hctx merge.HookContext,
	msg []byte,
) ([]byte, []byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in PrepareCommitMsgHook.RunPrepareCommitMsg is misuse")
	}
	if err := checkMergeProgramAuth(ctx, host.ProgramRequest{
		Program:    h.script,
		Role:       host.RoleHook,
		WorkingDir: h.opts.WorkingDir,
		Origin:     h.opts.Origin,
	}, h.opts.Authorizer, h.opts.Runner, ""); err != nil {
		return nil, nil, err
	}
	effTempDir := resolveIsolatedTempDir(h.opts.TempDir, h.opts.WorkingDir, h.opts.Env)
	if effTempDir == "" {
		return nil, nil, &merge.StorageFailureError{
			Operation: "create-hook-msg",
			Cause:     errors.New("no isolated TempDir, WorkingDir, or TMPDIR/TMP/TEMP in Env configured"),
		}
	}
	f, err := fsio.CreateTempFile(effTempDir, ".COMMIT_EDITMSG_", 0o600)
	if err != nil {
		return nil, nil, &merge.StorageFailureError{Operation: "create-hook-msg", Cause: err}
	}
	msgFile := f.Name()
	defer func() { _ = os.Remove(msgFile) }()
	_, wErr := f.Write(msg)
	cErr := f.Close()
	if err := errors.Join(wErr, cErr); err != nil {
		return nil, nil, &merge.StorageFailureError{Operation: "write-hook-msg", Cause: err}
	}

	args := []string{msgFile}
	if hctx.Provenance != "" {
		args = append(args, string(hctx.Provenance))
		if hctx.Provenance == merge.ProvenanceCommit && hctx.SourceCommitID.IsSet() {
			args = append(args, strings.ToLower(hctx.SourceCommitID.String()))
		}
	}
	_, out, runErr := runHookSubprocess(ctx, merge.HookPrepareCommitMsg, h.script, args, nil, h.opts)
	if runErr != nil {
		return nil, out, runErr
	}
	_, updated, rErr := fsio.ReadNonDir(msgFile)
	if rErr != nil {
		return nil, out, &merge.StorageFailureError{Operation: "read-hook-msg", Cause: rErr}
	}
	return updated, out, nil
}

type externalCommitMsgHook struct {
	script string
	opts   MergeHookAdapterOptions
}

var (
	_ merge.CommitMsgHook       = externalCommitMsgHook{}
	_ merge.ExternalProgramHook = externalCommitMsgHook{}
)

// NewCommitMsgHook constructs an external `commit-msg` hook adapter passing
// `<msg-file>` and reading back any modified message bytes.
func NewCommitMsgHook(scriptPath string, opts MergeHookAdapterOptions) merge.CommitMsgHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalCommitMsgHook{script: scriptPath, opts: cp}
}

func (h externalCommitMsgHook) ProgramName() string { return h.script }

func (h externalCommitMsgHook) RunCommitMsg(
	ctx context.Context,
	_ merge.HookContext,
	msg []byte,
) ([]byte, []byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in CommitMsgHook.RunCommitMsg is misuse")
	}
	if err := checkMergeProgramAuth(ctx, host.ProgramRequest{
		Program:    h.script,
		Role:       host.RoleHook,
		WorkingDir: h.opts.WorkingDir,
		Origin:     h.opts.Origin,
	}, h.opts.Authorizer, h.opts.Runner, ""); err != nil {
		return nil, nil, err
	}
	effTempDir := resolveIsolatedTempDir(h.opts.TempDir, h.opts.WorkingDir, h.opts.Env)
	if effTempDir == "" {
		return nil, nil, &merge.StorageFailureError{
			Operation: "create-hook-msg",
			Cause:     errors.New("no isolated TempDir, WorkingDir, or TMPDIR/TMP/TEMP in Env configured"),
		}
	}
	f, err := fsio.CreateTempFile(effTempDir, ".COMMIT_EDITMSG_", 0o600)
	if err != nil {
		return nil, nil, &merge.StorageFailureError{Operation: "create-hook-msg", Cause: err}
	}
	msgFile := f.Name()
	defer func() { _ = os.Remove(msgFile) }()
	_, wErr := f.Write(msg)
	cErr := f.Close()
	if err := errors.Join(wErr, cErr); err != nil {
		return nil, nil, &merge.StorageFailureError{Operation: "write-hook-msg", Cause: err}
	}

	_, out, runErr := runHookSubprocess(ctx, merge.HookCommitMsg, h.script, []string{msgFile}, nil, h.opts)
	if runErr != nil {
		return nil, out, runErr
	}
	_, updated, rErr := fsio.ReadNonDir(msgFile)
	if rErr != nil {
		return nil, out, &merge.StorageFailureError{Operation: "read-hook-msg", Cause: rErr}
	}
	return updated, out, nil
}

type externalPostCommitHook struct {
	script string
	opts   MergeHookAdapterOptions
}

var (
	_ merge.PostCommitHook      = externalPostCommitHook{}
	_ merge.ExternalProgramHook = externalPostCommitHook{}
)

// NewPostCommitHook constructs an external `post-commit` hook adapter
// implementing both [merge.PostCommitHook] and [merge.ExternalProgramHook].
func NewPostCommitHook(scriptPath string, opts MergeHookAdapterOptions) merge.PostCommitHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalPostCommitHook{script: scriptPath, opts: cp}
}

func (h externalPostCommitHook) ProgramName() string { return h.script }

func (h externalPostCommitHook) RunPostCommit(ctx context.Context, _ merge.HookContext, _ object.ID) ([]byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in PostCommitHook.RunPostCommit is misuse")
	}
	_, out, err := runHookSubprocess(ctx, merge.HookPostCommit, h.script, nil, nil, h.opts)
	return out, err
}

type externalPostRewriteHook struct {
	script string
	opts   MergeHookAdapterOptions
}

var (
	_ merge.PostRewriteHook     = externalPostRewriteHook{}
	_ merge.ExternalProgramHook = externalPostRewriteHook{}
)

// NewPostRewriteHook constructs an external `post-rewrite` hook adapter passing
// `<cause>` (`"amend"` or `"rebase"`) and feeding `<old-id> <new-id>\n` lines
// on standard input.
func NewPostRewriteHook(scriptPath string, opts MergeHookAdapterOptions) merge.PostRewriteHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalPostRewriteHook{script: scriptPath, opts: cp}
}

func (h externalPostRewriteHook) ProgramName() string { return h.script }

func (h externalPostRewriteHook) RunPostRewrite(ctx context.Context, cause string, pairs []merge.RewritePair) ([]byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in PostRewriteHook.RunPostRewrite is misuse")
	}
	var stdin bytes.Buffer
	for _, p := range pairs {
		stdin.WriteString(strings.ToLower(p.OldID.String()))
		stdin.WriteByte(' ')
		stdin.WriteString(strings.ToLower(p.NewID.String()))
		stdin.WriteByte('\n')
	}
	_, out, err := runHookSubprocess(ctx, merge.HookPostRewrite, h.script, []string{cause}, stdin.Bytes(), h.opts)
	return out, err
}

type externalPreRebaseHook struct {
	script string
	opts   MergeHookAdapterOptions
}

var (
	_ merge.PreRebaseHook       = externalPreRebaseHook{}
	_ merge.ExternalProgramHook = externalPreRebaseHook{}
)

// NewPreRebaseHook constructs an external `pre-rebase` hook adapter passing
// `<upstream>` and optional `<branch>` arguments.
func NewPreRebaseHook(scriptPath string, opts MergeHookAdapterOptions) merge.PreRebaseHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalPreRebaseHook{script: scriptPath, opts: cp}
}

func (h externalPreRebaseHook) ProgramName() string { return h.script }

func (h externalPreRebaseHook) RunPreRebase(ctx context.Context, upstreamArg string, branchArg string, hasBranchArg bool) ([]byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in PreRebaseHook.RunPreRebase is misuse")
	}
	args := []string{upstreamArg}
	if hasBranchArg {
		args = append(args, branchArg)
	}
	_, out, err := runHookSubprocess(ctx, merge.HookPreRebase, h.script, args, nil, h.opts)
	return out, err
}

// ShellExecOptions configures [NewShellExecRunner] for rebase `exec` shell
// commands.
type ShellExecOptions struct {
	Authorizer   host.ProgramAuthorizer
	Runner       host.ProgramRunner
	ShellProgram string
	WorkingDir   string
	Env          []string
	Origin       config.Origin
}

// DefaultShellExecOptions returns [ShellExecOptions] defaulting ShellProgram to "sh".
func DefaultShellExecOptions() ShellExecOptions {
	return ShellExecOptions{
		ShellProgram: "sh",
	}
}

type shellExecRunner struct {
	opts ShellExecOptions
}

var (
	_ merge.ExecRunner          = shellExecRunner{}
	_ merge.ExternalProgramHook = shellExecRunner{}
)

// NewShellExecRunner constructs a [merge.ExecRunner] executing rebase `exec`
// command lines via `sh -c <command>` under [host.ProgramAuthorizer] and
// [host.ProgramRunner] containment.
func NewShellExecRunner(opts ShellExecOptions) merge.ExecRunner {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	if cp.ShellProgram == "" {
		cp.ShellProgram = "sh"
	}
	return shellExecRunner{opts: cp}
}

func (r shellExecRunner) ProgramName() string { return r.opts.ShellProgram }

func (r shellExecRunner) RunExec(ctx context.Context, req merge.ExecRequest) (merge.ExecResult, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ShellExecRunner.RunExec is misuse")
	}
	cmdStr := string(req.Command)
	execReq := host.ProgramRequest{
		Program:    r.opts.ShellProgram,
		Role:       host.RoleHook,
		Args:       []string{"-c", cmdStr},
		WorkingDir: r.opts.WorkingDir,
		Env:        slices.Clone(r.opts.Env),
		Origin:     r.opts.Origin,
	}
	if err := checkMergeProgramAuth(ctx, execReq, r.opts.Authorizer, r.opts.Runner, ""); err != nil {
		return merge.ExecResult{}, err
	}
	res, err := r.opts.Runner.RunProgram(ctx, execReq)
	if errors.Is(err, host.ErrProgramRefused) {
		return merge.ExecResult{}, wrapMergeProgramRefusal(r.opts.ShellProgram, host.RoleHook, "", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return merge.ExecResult{}, ctxErr
	}
	combined := combineHookOutput(res)
	if err != nil || res.ExitCode != 0 {
		return merge.ExecResult{Output: combined}, &merge.SequenceFuncFailedError{
			Position: req.Position,
			Command:  slices.Clone(req.Command),
			Output:   combined,
			Cause:    cmpError(err, fmt.Errorf("exec command %q exited with status %d", cmdStr, res.ExitCode)),
		}
	}
	return merge.ExecResult{Output: combined}, nil
}

type externalApplypatchMsgHook struct {
	script          string
	finalCommitPath string
	opts            MergeHookAdapterOptions
}

var (
	_ merge.ApplypatchMsgHook   = externalApplypatchMsgHook{}
	_ merge.ExternalProgramHook = externalApplypatchMsgHook{}
)

// NewApplypatchMsgHook constructs an external `applypatch-msg` hook adapter
// passing `final-commit`'s path as its sole argument and reading back any
// modified message bytes.
func NewApplypatchMsgHook(scriptPath string, finalCommitPath string, opts MergeHookAdapterOptions) merge.ApplypatchMsgHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalApplypatchMsgHook{
		script:          scriptPath,
		finalCommitPath: finalCommitPath,
		opts:            cp,
	}
}

func (h externalApplypatchMsgHook) ProgramName() string { return h.script }

func (h externalApplypatchMsgHook) RunApplypatchMsg(
	ctx context.Context,
	_ merge.AMHookContext,
	msg []byte,
) ([]byte, []byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ApplypatchMsgHook.RunApplypatchMsg is misuse")
	}
	if err := checkMergeProgramAuth(ctx, host.ProgramRequest{
		Program:    h.script,
		Role:       host.RoleHook,
		WorkingDir: h.opts.WorkingDir,
		Origin:     h.opts.Origin,
	}, h.opts.Authorizer, h.opts.Runner, ""); err != nil {
		return nil, nil, err
	}

	msgPath := h.finalCommitPath
	var cleanupDir string
	if msgPath == "" {
		effTempDir := resolveIsolatedTempDir(h.opts.TempDir, h.opts.WorkingDir, h.opts.Env)
		if effTempDir == "" {
			return nil, nil, &merge.StorageFailureError{
				Operation: "create-hook-dir",
				Cause:     errors.New("no isolated TempDir, WorkingDir, or TMPDIR/TMP/TEMP in Env configured"),
			}
		}
		dir, err := os.MkdirTemp(effTempDir, ".am_hook_*")
		if err != nil {
			return nil, nil, &merge.StorageFailureError{Operation: "create-hook-dir", Cause: err}
		}
		cleanupDir = dir
		defer func() { _ = os.RemoveAll(cleanupDir) }()
		msgPath = filepath.Join(dir, "final-commit")
	}
	if err := fsio.WriteFileNoFollow(msgPath, msg, 0o600); err != nil {
		return nil, nil, &merge.StorageFailureError{Operation: "write-final-commit", Cause: err}
	}

	_, out, runErr := runHookSubprocess(ctx, merge.HookApplypatchMsg, h.script, []string{msgPath}, nil, h.opts)
	if runErr != nil {
		return nil, out, runErr
	}
	_, updated, rErr := fsio.ReadNonDir(msgPath)
	if rErr != nil {
		return nil, out, &merge.StorageFailureError{Operation: "read-final-commit", Cause: rErr}
	}
	return updated, out, nil
}

type externalPreApplypatchHook struct {
	script string
	opts   MergeHookAdapterOptions
}

var (
	_ merge.PreApplypatchHook   = externalPreApplypatchHook{}
	_ merge.ExternalProgramHook = externalPreApplypatchHook{}
)

// NewPreApplypatchHook constructs an external `pre-applypatch` hook adapter
// passing no arguments.
func NewPreApplypatchHook(scriptPath string, opts MergeHookAdapterOptions) merge.PreApplypatchHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalPreApplypatchHook{script: scriptPath, opts: cp}
}

func (h externalPreApplypatchHook) ProgramName() string { return h.script }

func (h externalPreApplypatchHook) RunPreApplypatch(ctx context.Context, _ merge.AMHookContext) ([]byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in PreApplypatchHook.RunPreApplypatch is misuse")
	}
	_, out, err := runHookSubprocess(ctx, merge.HookPreApplypatch, h.script, nil, nil, h.opts)
	return out, err
}

type externalPostApplypatchHook struct {
	script string
	opts   MergeHookAdapterOptions
}

var (
	_ merge.PostApplypatchHook  = externalPostApplypatchHook{}
	_ merge.ExternalProgramHook = externalPostApplypatchHook{}
)

// NewPostApplypatchHook constructs an external `post-applypatch` hook adapter
// passing no arguments.
func NewPostApplypatchHook(scriptPath string, opts MergeHookAdapterOptions) merge.PostApplypatchHook {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	return externalPostApplypatchHook{script: scriptPath, opts: cp}
}

func (h externalPostApplypatchHook) ProgramName() string { return h.script }

func (h externalPostApplypatchHook) RunPostApplypatch(ctx context.Context, _ merge.AMHookContext, _ object.ID) ([]byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in PostApplypatchHook.RunPostApplypatch is misuse")
	}
	_, out, err := runHookSubprocess(ctx, merge.HookPostApplypatch, h.script, nil, nil, h.opts)
	return out, err
}
