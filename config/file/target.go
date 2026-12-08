package file

import (
	"fmt"
	"path/filepath"

	"github.com/greatliontech/git-go/config"
)

// TargetOptions supplies the repository directory layout and worktree state
// needed to select the target file for a local or worktree configuration edit.
type TargetOptions struct {
	// GitDir is the selected worktree's repository directory (for example,
	// "/repo/.git" or "/repo/.git/worktrees/wt1").
	GitDir string
	// CommonDir is the common repository directory (for example, "/repo/.git").
	// When empty, GitDir is used.
	CommonDir string
	// WorktreeConfigEnabled reports whether extensions.worktreeConfig is enabled
	// for the repository.
	WorktreeConfigEnabled bool
	// LinkedWorktrees lists the registered linked worktree identifiers under
	// CommonDir/worktrees.
	LinkedWorktrees []string
}

// DefaultTargetOptions returns baseline zero-value [TargetOptions].
func DefaultTargetOptions() TargetOptions {
	return TargetOptions{}
}

// SelectLocalTarget returns the configuration file path for a local-scope edit
// (common "config").
func SelectLocalTarget(opts TargetOptions) (string, error) {
	return SelectTarget(config.ScopeLocal, opts)
}

// SelectWorktreeTarget returns the configuration file path for a worktree-scope
// edit:
//   - When WorktreeConfigEnabled is true, it targets GitDir/config.worktree.
//   - When WorktreeConfigEnabled is false and LinkedWorktrees is empty, it
//     targets CommonDir/config.
//   - When WorktreeConfigEnabled is false and LinkedWorktrees is non-empty, it
//     fails with [*config.ConflictError] naming the linked worktree registration.
func SelectWorktreeTarget(opts TargetOptions) (string, error) {
	return SelectTarget(config.ScopeWorktree, opts)
}

// SelectTarget resolves the configuration file path for editing scope under
// opts.
func SelectTarget(scope config.Scope, opts TargetOptions) (string, error) {
	commonDir := opts.CommonDir
	if commonDir == "" {
		commonDir = opts.GitDir
	}
	gitDir := opts.GitDir
	if gitDir == "" {
		gitDir = commonDir
	}

	switch scope {
	case config.ScopeLocal:
		if commonDir == "" {
			return "", &config.InvalidEditError{Reason: "missing CommonDir for local config edit"}
		}
		return filepath.Join(commonDir, "config"), nil

	case config.ScopeWorktree:
		if opts.WorktreeConfigEnabled {
			if gitDir == "" {
				return "", &config.InvalidEditError{Reason: "missing GitDir for worktree config edit"}
			}
			return filepath.Join(gitDir, "config.worktree"), nil
		}
		if len(opts.LinkedWorktrees) > 0 {
			wtID := opts.LinkedWorktrees[0]
			if wtID == "" {
				wtID = "<linked-worktree>"
			}
			return "", &config.ConflictError{
				Origin: config.Origin{
					Scope: config.ScopeWorktree,
					Kind:  config.OriginKindFile,
					Name:  filepath.Join(gitDir, "config.worktree"),
				},
				WorktreeID: wtID,
				Reason:     "cannot edit worktree config while extensions.worktreeConfig is disabled and linked worktrees exist",
			}
		}
		if commonDir == "" {
			return "", &config.InvalidEditError{Reason: "missing CommonDir for worktree config fallback edit"}
		}
		return filepath.Join(commonDir, "config"), nil

	default:
		return "", &config.InvalidEditError{
			Reason: fmt.Sprintf("unsupported repository target scope %s", scope),
		}
	}
}
