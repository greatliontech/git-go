package stores

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/reference"
)

// ConeSparsePatterns is the initial cone-mode sparse-checkout pattern file
// payload, selecting top-level files (`/*`) while excluding subdirectories
// (`!/*/`).
const ConeSparsePatterns = "/*\n!/*/\n"

// ProposeConeSparseCheckoutEdits returns the pure backend-agnostic
// [config.ScopeLocal] and [config.ScopeWorktree] configuration edits that
// enable cone-mode sparse-checkout (`extensions.worktreeConfig=true`,
// `core.sparseCheckout=true`, and `core.sparseCheckoutCone=true`).
func ProposeConeSparseCheckoutEdits() (localOps, worktreeOps []config.EditOp) {
	localOps = []config.EditOp{
		{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("core", "", "repositoryformatversion"),
			Value: "1",
		},
		{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("extensions", "", "worktreeConfig"),
			Value: "true",
		},
	}
	worktreeOps = []config.EditOp{
		{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("core", "", "sparseCheckout"),
			Value: "true",
		},
		{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("core", "", "sparseCheckoutCone"),
			Value: "true",
		},
	}
	return localOps, worktreeOps
}

// InitConeSparseCheckout performs cone-mode sparse-checkout initialization on a
// prepared or live directory-backed repository:
//  1. Enables `extensions.worktreeConfig=true` in `<commonDir>/config` via
//     [gitdir.EnableWorktreeConfig] (relocating `core.bare=true` and
//     `core.worktree` to `<commonDir>/config.worktree` when present).
//  2. Writes `core.sparseCheckout=true` and `core.sparseCheckoutCone=true` into
//     `<worktreeGitDir>/config.worktree` via [cfgfile.EditFile] under
//     `config.worktree.lock`.
//  3. Publishes [ConeSparsePatterns] (`"/*\n!/*/\n"`) to
//     `<worktreeGitDir>/info/sparse-checkout` atomically via
//     [gitdir.PublishSparseCheckoutPatterns].
func InitConeSparseCheckout(
	ctx context.Context,
	commonDir string,
	worktreeGitDir string,
	opts cfgfile.EditOptions,
) error {
	if ctx == nil {
		panic("config/stores: nil context.Context in InitConeSparseCheckout is misuse")
	}
	if opts.WaitBound < 0 {
		return &config.InvalidEditError{
			Reason: fmt.Sprintf("negative lock wait bound %v", opts.WaitBound),
		}
	}
	if opts.LockfilePID && opts.PID <= 0 {
		return &config.InvalidEditError{
			Reason: fmt.Sprintf("non-positive PID %d with LockfilePID enabled", opts.PID),
		}
	}
	if commonDir == "" || strings.IndexByte(commonDir, 0) >= 0 {
		return &gitdir.InvalidWorktreeInputError{
			Path:   commonDir,
			Field:  "commonDir",
			Value:  commonDir,
			Reason: "commonDir must be non-empty without NUL bytes",
		}
	}
	if worktreeGitDir == "" || strings.IndexByte(worktreeGitDir, 0) >= 0 {
		return &gitdir.InvalidWorktreeInputError{
			Path:   worktreeGitDir,
			Field:  "worktreeGitDir",
			Value:  worktreeGitDir,
			Reason: "worktreeGitDir must be non-empty without NUL bytes",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var companionPID int
	if opts.LockfilePID {
		companionPID = opts.PID
	}
	writeOpts := gitdir.ConfigWriteOptions{
		WaitBound:    opts.WaitBound,
		Perm:         opts.Perm,
		CompanionPID: companionPID,
	}

	if err := gitdir.EnableWorktreeConfig(ctx, commonDir, writeOpts); err != nil {
		return normalizeSparseLockHeld(err)
	}

	_, wtOps := ProposeConeSparseCheckoutEdits()
	wtEditOpts := opts
	wtEditOpts.Scope = config.ScopeWorktree
	wtConfigPath := filepath.Join(filepath.Clean(worktreeGitDir), "config.worktree")
	if _, err := cfgfile.EditFile(
		ctx,
		wtConfigPath,
		wtEditOpts,
		wtOps...,
	); err != nil {
		return normalizeSparseLockHeld(err)
	}

	return normalizeSparseLockHeld(gitdir.PublishSparseCheckoutPatterns(ctx, worktreeGitDir, []byte(ConeSparsePatterns), writeOpts))
}

func normalizeSparseLockHeld(err error) error {
	if err == nil {
		return nil
	}
	var refLH *reference.LockHeldError
	if errors.As(err, &refLH) && refLH != nil && !errors.Is(err, cfgfile.ErrLockHeld) {
		return &cfgfile.LockHeldError{
			Path: refLH.Path,
			Err:  refLH.Cause,
		}
	}
	return err
}
