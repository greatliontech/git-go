package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"

	"github.com/greatliontech/git-go/config"
)

// ProgramRole identifies the role in which an operation spawns an external program.
type ProgramRole string

const (
	// RoleHook is a repository lifecycle hook (such as pre-commit or update).
	RoleHook ProgramRole = "hook"
	// RoleCredentialHelper is an external git credential helper.
	RoleCredentialHelper ProgramRole = "credential-helper"
	// RoleFilter is a clean/smudge content filter subprocess.
	RoleFilter ProgramRole = "filter"
	// RoleTextconv is a diff textconv driver subprocess.
	RoleTextconv ProgramRole = "textconv"
	// RoleMergeDriver is a custom merge driver subprocess.
	RoleMergeDriver ProgramRole = "merge-driver"
	// RoleMergeStrategy is an external merge strategy subprocess (`git-merge-<name>`).
	RoleMergeStrategy ProgramRole = "merge-strategy"
	// RoleSigner is an external commit/tag signing program (such as gpg or ssh-keygen).
	RoleSigner ProgramRole = "signer"
	// RoleSSH is an SSH transport command (such as core.sshCommand or GIT_SSH_COMMAND).
	RoleSSH ProgramRole = "ssh"
	// RolePackObjectsHook is uploadpack.packObjectsHook.
	RolePackObjectsHook ProgramRole = "pack-objects-hook"
	// RoleFsMonitor is core.fsmonitor hook subprocess.
	RoleFsMonitor ProgramRole = "fsmonitor"
	// RoleRemoteHelper is a remote-helper or ext:: transport subprocess.
	RoleRemoteHelper ProgramRole = "remote-helper"
	// RoleGitProxy is a core.gitProxy / GIT_PROXY_COMMAND TCP proxy subprocess.
	RoleGitProxy ProgramRole = "git-proxy"
	// RoleArchiveFilter is a configured tar.<format>.command archive stream filter.
	RoleArchiveFilter ProgramRole = "archive-filter"
	// RoleLFSTransfer is a custom LFS transfer agent or LFS SSH command subprocess.
	RoleLFSTransfer ProgramRole = "lfs-transfer"
)

// ProgramRequest describes an external subprocess invocation.
type ProgramRequest struct {
	Program    string
	Role       ProgramRole
	Args       []string
	WorkingDir string
	Env        []string
	Stdin      io.Reader
	Origin     config.Origin
}

// ProgramResult holds the captured output of an external subprocess execution.
type ProgramResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// ProgramAuthorizer decides whether an operation is permitted to spawn req.
type ProgramAuthorizer interface {
	AuthorizeProgram(ctx context.Context, req ProgramRequest) (allowed bool, err error)
}

// ProgramAuthorizerFunc adapts a function to [ProgramAuthorizer].
type ProgramAuthorizerFunc func(ctx context.Context, req ProgramRequest) (bool, error)

// AuthorizeProgram implements [ProgramAuthorizer].
func (f ProgramAuthorizerFunc) AuthorizeProgram(ctx context.Context, req ProgramRequest) (bool, error) {
	if ctx == nil {
		panic("host: nil context.Context in AuthorizeProgram is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, nil
	}
	return f(ctx, req)
}

// DenyAllPrograms returns a [ProgramAuthorizer] that refuses all external programs.
func DenyAllPrograms() ProgramAuthorizer {
	return ProgramAuthorizerFunc(func(ctx context.Context, _ ProgramRequest) (bool, error) {
		if ctx == nil {
			panic("host: nil context.Context in AuthorizeProgram is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, nil
	})
}

// AllowAllPrograms returns a [ProgramAuthorizer] that permits all external programs.
func AllowAllPrograms() ProgramAuthorizer {
	return ProgramAuthorizerFunc(func(ctx context.Context, _ ProgramRequest) (bool, error) {
		if ctx == nil {
			panic("host: nil context.Context in AuthorizeProgram is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return true, nil
	})
}

// AllowProgramRoles returns a [ProgramAuthorizer] that permits only the listed roles.
func AllowProgramRoles(roles ...ProgramRole) ProgramAuthorizer {
	allowed := make(map[ProgramRole]struct{}, len(roles))
	for _, r := range roles {
		allowed[r] = struct{}{}
	}
	return ProgramAuthorizerFunc(func(ctx context.Context, req ProgramRequest) (bool, error) {
		if ctx == nil {
			panic("host: nil context.Context in AuthorizeProgram is misuse")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		_, ok := allowed[req.Role]
		return ok, nil
	})
}

// ProgramRunner executes an authorized [ProgramRequest].
type ProgramRunner interface {
	RunProgram(ctx context.Context, req ProgramRequest) (ProgramResult, error)
}

// ProgramRunnerFunc adapts a function to [ProgramRunner].
type ProgramRunnerFunc func(ctx context.Context, req ProgramRequest) (ProgramResult, error)

// RunProgram implements [ProgramRunner].
func (f ProgramRunnerFunc) RunProgram(ctx context.Context, req ProgramRequest) (ProgramResult, error) {
	if ctx == nil {
		panic("host: nil context.Context in RunProgram is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return ProgramResult{}, err
		}
		return ProgramResult{}, &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Origin:  req.Origin,
		}
	}
	return f(ctx, req)
}

// RefuseProgramRunner returns a [ProgramRunner] that refuses all external
// subprocess execution with [*ProgramRefusedError] without spawning any process.
func RefuseProgramRunner() ProgramRunner {
	return ProgramRunnerFunc(nil)
}

// ExecProgramRunner returns a [ProgramRunner] backed by [os/exec.CommandContext].
func ExecProgramRunner() ProgramRunner {
	return ProgramRunnerFunc(func(ctx context.Context, req ProgramRequest) (ProgramResult, error) {
		if ctx == nil {
			panic("host: nil context.Context in RunProgram is misuse")
		}
		if err := ctx.Err(); err != nil {
			return ProgramResult{}, err
		}
		var (
			stdout, stderr bytes.Buffer
			exitCode       = -1
		)
		err := retryOnTextFileBusy(ctx, func() (bool, error) {
			cmd, bErr := buildExecCommand(ctx, req)
			if bErr != nil {
				exitCode = -1
				return false, bErr
			}
			stdout.Reset()
			stderr.Reset()
			if req.Stdin != nil {
				cmd.Stdin = req.Stdin
			}
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			rErr := cmd.Run()
			if cmd.ProcessState != nil {
				exitCode = cmd.ProcessState.ExitCode()
			} else if rErr != nil {
				exitCode = -1
			} else {
				exitCode = 0
			}
			return cmd.Process != nil, rErr
		})
		return ProgramResult{
			Stdout:   stdout.Bytes(),
			Stderr:   stderr.Bytes(),
			ExitCode: exitCode,
		}, err
	})
}

// AuthorizeProgram evaluates auth and hasExecutor for req, returning nil when
// execution is permitted and an executor is present, context cancellation when
// ctx is cancelled, [*ProgramRefusedError] when auth is nil, denies req,
// returns [ErrProgramRefused], or hasExecutor is false, and propagating any
// other non-refusal error from auth truthfully.
func AuthorizeProgram(
	ctx context.Context,
	req ProgramRequest,
	auth ProgramAuthorizer,
	hasExecutor bool,
) error {
	if ctx == nil {
		panic("host: nil context.Context in AuthorizeProgram is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	refused := func() error {
		return &ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Origin:  req.Origin,
		}
	}
	if auth == nil {
		return refused()
	}
	allowed, err := auth.AuthorizeProgram(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrProgramRefused) {
			var pRef *ProgramRefusedError
			if errors.As(err, &pRef) && pRef != nil {
				return err
			}
			return refused()
		}
		return err
	}
	if !allowed || !hasExecutor {
		return refused()
	}
	return nil
}

// ExecuteOrSkipProgram runs inProcessCallback directly when non-nil (without
// requiring external program permission), skips execution without error when
// skip is true, or authorizes and executes req via auth and runner, failing
// with [*ProgramRefusedError] when external program execution is not permitted
// or no runner was supplied.
func ExecuteOrSkipProgram(
	ctx context.Context,
	skip bool,
	inProcessCallback func(context.Context) (ProgramResult, error),
	req ProgramRequest,
	auth ProgramAuthorizer,
	runner ProgramRunner,
) (ProgramResult, bool, error) {
	if ctx == nil {
		panic("host: nil context.Context in ExecuteOrSkipProgram is misuse")
	}
	if err := ctx.Err(); err != nil {
		return ProgramResult{}, false, err
	}
	if skip {
		return ProgramResult{}, false, nil
	}
	if inProcessCallback != nil {
		res, err := inProcessCallback(ctx)
		return res, true, err
	}
	if err := AuthorizeProgram(ctx, req, auth, runner != nil); err != nil {
		return ProgramResult{}, false, err
	}
	res, err := runner.RunProgram(ctx, req)
	if errors.Is(err, ErrProgramRefused) {
		return ProgramResult{}, false, err
	}
	return res, true, err
}
