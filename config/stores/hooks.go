package stores

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ResolveHooksDir resolves the effective hooks directory from `core.hooksPath`
// in view (expanding `~`/`~user/` and handling `:(optional)` via e) or falls
// back to `<commonDir>/hooks`.
func ResolveHooksDir(
	ctx context.Context,
	view *config.View,
	e host.Environment,
	commonDir string,
) (string, error) {
	if ctx == nil {
		panic("config/stores: nil context.Context in ResolveHooksDir is misuse")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	baseDir := cmp.Or(e.WorkingDir(), commonDir)
	if view != nil {
		entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "hooksPath"), config.SelectAllValues())
		if err != nil {
			return "", err
		}
		if ok {
			pctx := e.PathContext()
			if origExists := pctx.PathExists; origExists != nil && baseDir != "" {
				pctx.PathExists = func(pCtx context.Context, expanded string) (bool, error) {
					target := expanded
					if target != "" && !filepath.IsAbs(target) {
						target = filepath.Join(baseDir, target)
					}
					return origExists(pCtx, target)
				}
			}
			resolved, present, pErr := entry.Path(ctx, pctx)
			if pErr != nil {
				return "", pErr
			}
			if present {
				if resolved == "" {
					return "", nil
				}
				if filepath.IsAbs(resolved) {
					return filepath.Clean(resolved), nil
				}
				if baseDir != "" {
					return filepath.Clean(filepath.Join(baseDir, resolved)), nil
				}
				return filepath.Clean(resolved), nil
			}
		}
	}

	if commonDir == "" {
		return "", nil
	}
	return filepath.Join(filepath.Clean(commonDir), "hooks"), nil
}

// RefTransactionHookOptions configures [NewRefTransactionHook].
//
// Zero-value scalar fields carry literal false/zero semantics (`Format ==
// object.FormatUnset` defaults to [object.SHA1]; `NativeUnits: false` delivers
// one hook run per phase). Use [DefaultRefTransactionHookOptions] for explicit
// defaults.
type RefTransactionHookOptions struct {
	Format      object.Format
	HooksDir    string
	WorkingDir  string
	Env         []string
	Origin      config.Origin
	NativeUnits bool
}

// DefaultRefTransactionHookOptions returns standard [RefTransactionHookOptions]
// (`Format: object.SHA1`).
func DefaultRefTransactionHookOptions() RefTransactionHookOptions {
	return RefTransactionHookOptions{
		Format: object.SHA1,
	}
}

type refTransactionHook struct {
	auth   host.ProgramAuthorizer
	runner host.ProgramRunner
	opts   RefTransactionHookOptions
}

var (
	_ reference.TransactionHook       = (*refTransactionHook)(nil)
	_ reference.TransactionAuthorizer = (*refTransactionHook)(nil)
)

// NewRefTransactionHook constructs a stateless, concurrency-safe
// [reference.TransactionHook] (also implementing
// [reference.TransactionAuthorizer]) that invokes an installed executable
// `<HooksDir>/reference-transaction` hook program across `preparing`,
// `prepared`, `committed`, and `aborted` phases via auth and runner.
func NewRefTransactionHook(
	auth host.ProgramAuthorizer,
	runner host.ProgramRunner,
	opts RefTransactionHookOptions,
) reference.TransactionHook {
	opts.Env = slices.Clone(opts.Env)
	return &refTransactionHook{
		auth:   auth,
		runner: runner,
		opts:   opts,
	}
}

func resolveHookFormat(f object.Format) (object.Format, error) {
	if f == object.FormatUnset {
		return object.SHA1, nil
	}
	if !f.Valid() {
		return object.FormatUnset, &object.InvalidIDError{Format: f}
	}
	return f, nil
}

func isNilProgramRunner(r host.ProgramRunner) bool {
	if r == nil {
		return true
	}
	fn, ok := r.(host.ProgramRunnerFunc)
	return ok && fn == nil
}

func (h *refTransactionHook) AuthorizeTransaction(ctx context.Context) error {
	if ctx == nil {
		panic("config/stores: nil context.Context in AuthorizeTransaction is misuse")
	}
	if _, err := resolveHookFormat(h.opts.Format); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	hookPath, installed := host.FindHookExecutable(h.opts.HooksDir, "reference-transaction")
	if !installed {
		return nil
	}
	args := []string{string(reference.PhasePreparing)}
	req := host.ProgramRequest{
		Program:    hookPath,
		Role:       host.RoleHook,
		Args:       args,
		WorkingDir: h.opts.WorkingDir,
		Env:        slices.Clone(h.opts.Env),
		Origin:     h.opts.Origin,
	}
	return host.AuthorizeProgram(ctx, req, h.auth, !isNilProgramRunner(h.runner))
}

func (h *refTransactionHook) OnTransaction(ctx context.Context, event reference.TransactionEvent) error {
	if ctx == nil {
		panic("config/stores: nil context.Context in OnTransaction is misuse")
	}
	effFormat, err := resolveHookFormat(h.opts.Format)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	hookPath, installed := host.FindHookExecutable(h.opts.HooksDir, "reference-transaction")
	if !installed {
		return nil
	}

	if !h.opts.NativeUnits {
		return h.runSingleInvocation(ctx, hookPath, effFormat, event.Phase, event.Updates)
	}

	switch event.Phase {
	case reference.PhasePreparing:
		return h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhasePreparing, event.Updates)

	case reference.PhasePrepared:
		var started [][]reference.TransactionUpdate
		for _, unit := range event.LayoutUnits {
			unitUpdates := selectUnitUpdates(event.Updates, unit)
			if err := h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhasePreparing, unitUpdates); err != nil {
				_ = h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhaseAborted, unitUpdates)
				for _, prev := range started {
					_ = h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhaseAborted, prev)
				}
				return err
			}
			if err := h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhasePrepared, unitUpdates); err != nil {
				_ = h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhaseAborted, unitUpdates)
				for _, prev := range started {
					_ = h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhaseAborted, prev)
				}
				return err
			}
			started = append(started, unitUpdates)
		}
		if err := h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhasePrepared, event.Updates); err != nil {
			for _, prev := range started {
				_ = h.runSingleInvocation(ctx, hookPath, effFormat, reference.PhaseAborted, prev)
			}
			return err
		}
		return nil

	case reference.PhaseCommitted, reference.PhaseAborted:
		for _, unit := range event.LayoutUnits {
			uSlice := selectUnitUpdates(event.Updates, unit)
			if err := h.runSingleInvocation(ctx, hookPath, effFormat, event.Phase, uSlice); err != nil {
				return err
			}
		}
		return h.runSingleInvocation(ctx, hookPath, effFormat, event.Phase, event.Updates)

	default:
		return h.runSingleInvocation(ctx, hookPath, effFormat, event.Phase, event.Updates)
	}
}

func selectUnitUpdates(all []reference.TransactionUpdate, unit reference.TransactionUnit) []reference.TransactionUpdate {
	out := make([]reference.TransactionUpdate, 0, len(unit.UpdateIndices))
	for _, idx := range unit.UpdateIndices {
		if idx >= 0 && idx < len(all) {
			tu := all[idx]
			tu.Original = reference.CloneUpdate(tu.Original)
			if unit.Kind == "packed-refs" {
				// In the files backend's inner packed-refs transaction unit, deletions
				// are queued without an expected old value on the resolved target refname, so
				// FormatHookLines emits "<zero-oid> <zero-oid> <resolved-target-ref>\n".
				tu.Original.Old = reference.ExpectAny()
				tu.CurrentExists = false
				tu.CurrentValue = reference.Value{}
				if !tu.TargetName.IsZero() {
					tu.Original.Name = tu.TargetName
				}
			}
			out = append(out, tu)
		}
	}
	return out
}

func (h *refTransactionHook) runSingleInvocation(
	ctx context.Context,
	hookPath string,
	format object.Format,
	phase reference.TransactionPhase,
	updates []reference.TransactionUpdate,
) error {
	stdinBytes := reference.FormatHookLines(format, phase, updates)
	req := host.ProgramRequest{
		Program:    hookPath,
		Role:       host.RoleHook,
		Args:       []string{string(phase)},
		WorkingDir: h.opts.WorkingDir,
		Env:        slices.Clone(h.opts.Env),
		Stdin:      bytes.NewReader(stdinBytes),
		Origin:     h.opts.Origin,
	}
	res, _, err := host.ExecuteOrSkipProgram(ctx, false, nil, req, h.auth, h.runner)
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, host.ErrProgramRefused) {
		return err
	}
	switch phase {
	case reference.PhasePreparing, reference.PhasePrepared:
		if err != nil || res.ExitCode != 0 {
			reason := strings.TrimSpace(string(res.Stderr))
			if reason == "" && err != nil {
				reason = err.Error()
			}
			if reason == "" {
				reason = fmt.Sprintf("reference-transaction hook exited with status %d", res.ExitCode)
			}
			return &reference.HookRefusedError{
				Phase:  phase,
				Reason: reason,
				Cause:  err,
			}
		}
		return nil

	case reference.PhaseCommitted, reference.PhaseAborted:
		// Nonzero exit codes from committed and aborted hook runs are ignored.
		return nil

	default:
		return err
	}
}
