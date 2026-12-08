package stores

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgrepo "github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/object"
)

// PreAutoGCHookOptions configures [NewPreAutoGCHook].
type PreAutoGCHookOptions struct {
	HooksDir   string
	WorkingDir string
	Env        []string
	Origin     config.Origin
	Stdout     io.Writer
	Stderr     io.Writer
}

// DefaultPreAutoGCHookOptions returns standard [PreAutoGCHookOptions].
func DefaultPreAutoGCHookOptions() PreAutoGCHookOptions {
	return PreAutoGCHookOptions{}
}

// PreAutoGCHook executes an installed native `<HooksDir>/pre-auto-gc` hook
// script under [host.ProgramAuthorizer] and [host.ProgramRunner].
//
// `*PreAutoGCHook` satisfies `porcelain/maintenance.NativePreAutoGCRunner`
// implicitly without cross-importing `porcelain/maintenance`.
type PreAutoGCHook struct {
	auth   host.ProgramAuthorizer
	runner host.ProgramRunner
	opts   PreAutoGCHookOptions
}

// NewPreAutoGCHook constructs a stateless, concurrency-safe [*PreAutoGCHook].
func NewPreAutoGCHook(
	auth host.ProgramAuthorizer,
	runner host.ProgramRunner,
	opts PreAutoGCHookOptions,
) *PreAutoGCHook {
	opts.Env = slices.Clone(opts.Env)
	return &PreAutoGCHook{
		auth:   auth,
		runner: runner,
		opts:   opts,
	}
}

// RunPreAutoGC checks whether `<HooksDir>/pre-auto-gc` is installed and
// executable: if absent or non-executable, it returns `(true, 0, nil, nil,
// nil)` without requiring program permission; if installed, it authorizes and
// invokes the script, forwarding any stdout/stderr to the configured
// destinations and returning `allowed == false` with `err == nil` on nonzero
// exit refusal, or a non-nil error on permission refusal, cancellation, or
// execution failure.
func (h *PreAutoGCHook) RunPreAutoGC(ctx context.Context) (allowed bool, exitCode int, stdout, stderr []byte, err error) {
	if ctx == nil {
		panic("config/stores: nil context.Context in PreAutoGCHook.RunPreAutoGC is misuse")
	}
	if h == nil {
		return false, 0, nil, nil, &object.CapabilityUnavailableError{
			Capability: "config/repo.PreAutoGCHook",
			Subject:    "PreAutoGCHook.RunPreAutoGC",
		}
	}
	if err := ctx.Err(); err != nil {
		return false, 0, nil, nil, err
	}

	hookPath, installed := host.FindHookExecutable(h.opts.HooksDir, "pre-auto-gc")
	if !installed {
		return true, 0, nil, nil, nil
	}

	req := host.ProgramRequest{
		Program:    hookPath,
		Role:       host.RoleHook,
		WorkingDir: h.opts.WorkingDir,
		Env:        slices.Clone(h.opts.Env),
		Origin:     h.opts.Origin,
	}
	res, _, runErr := host.ExecuteOrSkipProgram(ctx, false, nil, req, h.auth, h.runner)
	if len(res.Stdout) > 0 && h.opts.Stdout != nil {
		_, _ = h.opts.Stdout.Write(res.Stdout)
	}
	if len(res.Stderr) > 0 && h.opts.Stderr != nil {
		_, _ = h.opts.Stderr.Write(res.Stderr)
	}
	if runErr != nil {
		if errors.Is(runErr, host.ErrProgramRefused) ||
			errors.Is(runErr, context.Canceled) ||
			errors.Is(runErr, context.DeadlineExceeded) ||
			res.ExitCode < 0 {
			return false, res.ExitCode, slices.Clone(res.Stdout), slices.Clone(res.Stderr), runErr
		}
		if res.ExitCode != 0 {
			return false, res.ExitCode, slices.Clone(res.Stdout), slices.Clone(res.Stderr), nil
		}
		return false, res.ExitCode, slices.Clone(res.Stdout), slices.Clone(res.Stderr), runErr
	}
	if res.ExitCode != 0 {
		return false, res.ExitCode, slices.Clone(res.Stdout), slices.Clone(res.Stderr), nil
	}
	return true, 0, slices.Clone(res.Stdout), slices.Clone(res.Stderr), nil
}

// RecentObjectsHookFailureError reports a nonzero exit status or malformed
// output line from a configured `gc.recentObjectsHook` shell command.
type RecentObjectsHookFailureError struct {
	Command  string
	Origin   config.Origin
	ExitCode int
	Line     int
	RawLine  string
	Reason   string
	Stderr   []byte
	Cause    error
}

// Error formats the `gc.recentObjectsHook` failure error message.
func (e *RecentObjectsHookFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Line > 0 {
		return fmt.Sprintf("gc.recentObjectsHook %q (line %d): %s", e.Command, e.Line, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("gc.recentObjectsHook %q: %s", e.Command, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("gc.recentObjectsHook %q: %v", e.Command, e.Cause)
	}
	return fmt.Sprintf("gc.recentObjectsHook %q exited with status %d", e.Command, e.ExitCode)
}

// Unwrap returns the underlying execution error, if any.
func (e *RecentObjectsHookFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// RecentObjectsHookOptions configures [NewRecentObjectsHook].
type RecentObjectsHookOptions struct {
	Format     object.Format
	Commands   []cfgrepo.HookCommand
	ShellPath  string
	WorkingDir string
	Env        []string
	Stderr     io.Writer
}

// DefaultRecentObjectsHookOptions returns standard [RecentObjectsHookOptions]
// (`Format: object.SHA1`, `ShellPath: "/bin/sh"`).
func DefaultRecentObjectsHookOptions() RecentObjectsHookOptions {
	return RecentObjectsHookOptions{
		Format:    object.SHA1,
		ShellPath: "/bin/sh",
	}
}

// RecentObjectsHook runs each configured `gc.recentObjectsHook` command through
// the shell under [host.ProgramAuthorizer] and parses its stdout as full
// hexadecimal object IDs.
//
// `*RecentObjectsHook` satisfies `porcelain/maintenance.RecentObjectsSource`
// implicitly without cross-importing `porcelain/maintenance`.
type RecentObjectsHook struct {
	auth   host.ProgramAuthorizer
	runner host.ProgramRunner
	opts   RecentObjectsHookOptions
}

// NewRecentObjectsHook constructs a stateless, concurrency-safe [*RecentObjectsHook].
func NewRecentObjectsHook(
	auth host.ProgramAuthorizer,
	runner host.ProgramRunner,
	opts RecentObjectsHookOptions,
) *RecentObjectsHook {
	opts.Commands = slices.Clone(opts.Commands)
	opts.Env = slices.Clone(opts.Env)
	return &RecentObjectsHook{
		auth:   auth,
		runner: runner,
		opts:   opts,
	}
}

// RecentObjects executes each configured `gc.recentObjectsHook` command in
// order through the shell, validating every output line as an exact full hex
// [object.ID] for Format.
func (h *RecentObjectsHook) RecentObjects(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("config/stores: nil context.Context in RecentObjectsHook.RecentObjects is misuse")
	}
	if h == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "config/repo.RecentObjectsHook",
			Subject:    "RecentObjectsHook.RecentObjects",
		}
	}
	effFormat, err := resolveHookFormat(h.opts.Format)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(h.opts.Commands) == 0 {
		return nil, nil
	}

	hexLen := effFormat.HexSize()
	var ids []object.ID

	for _, cmd := range h.opts.Commands {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		prog, args := host.PrepareShellCommand(h.opts.ShellPath, cmd.Command)
		req := host.ProgramRequest{
			Program:    prog,
			Role:       host.RoleHook,
			Args:       args,
			WorkingDir: h.opts.WorkingDir,
			Env:        slices.Clone(h.opts.Env),
			Origin:     cmd.Origin,
		}
		res, _, runErr := host.ExecuteOrSkipProgram(ctx, false, nil, req, h.auth, h.runner)
		if len(res.Stderr) > 0 && h.opts.Stderr != nil {
			_, _ = h.opts.Stderr.Write(res.Stderr)
		}
		if runErr != nil {
			if errors.Is(runErr, host.ErrProgramRefused) ||
				errors.Is(runErr, context.Canceled) ||
				errors.Is(runErr, context.DeadlineExceeded) {
				return nil, runErr
			}
			return nil, &RecentObjectsHookFailureError{
				Command:  cmd.Command,
				Origin:   cmd.Origin,
				ExitCode: res.ExitCode,
				Stderr:   slices.Clone(res.Stderr),
				Cause:    runErr,
			}
		}
		if res.ExitCode != 0 {
			return nil, &RecentObjectsHookFailureError{
				Command:  cmd.Command,
				Origin:   cmd.Origin,
				ExitCode: res.ExitCode,
				Stderr:   slices.Clone(res.Stderr),
				Reason:   fmt.Sprintf("exited with status %d", res.ExitCode),
			}
		}

		if len(res.Stdout) == 0 {
			continue
		}
		rawOut := string(res.Stdout)
		lines := strings.Split(rawOut, "\n")
		if strings.HasSuffix(rawOut, "\n") {
			lines = lines[:len(lines)-1]
		}
		for idx, rawLine := range lines {
			line := strings.TrimSuffix(rawLine, "\r")
			if len(line) != hexLen {
				return nil, &RecentObjectsHookFailureError{
					Command: cmd.Command,
					Origin:  cmd.Origin,
					Line:    idx + 1,
					RawLine: line,
					Reason:  fmt.Sprintf("expected %d-character hexadecimal object ID, got %q", hexLen, line),
				}
			}
			parsed, pErr := object.ParseID(effFormat, line)
			if pErr != nil || parsed.IsNull() {
				return nil, &RecentObjectsHookFailureError{
					Command: cmd.Command,
					Origin:  cmd.Origin,
					Line:    idx + 1,
					RawLine: line,
					Reason:  fmt.Sprintf("invalid hexadecimal object ID %q", line),
					Cause:   pErr,
				}
			}
			ids = append(ids, parsed)
		}
	}

	return object.NormalizeIDSet(ids), nil
}

// ResolveMaintenanceRepoPath resolves the canonical filesystem path registered
// in `maintenance.repo` for layout: the canonical worktree root for a non-bare
// repository, or the canonical Git directory for a bare repository.
func ResolveMaintenanceRepoPath(layout gitdir.Layout) (string, error) {
	raw := cmp.Or(layout.WorktreeRoot, layout.GitDir)
	if strings.TrimSpace(raw) == "" {
		return "", &config.InvalidEditError{
			Reason: "layout has neither WorktreeRoot nor GitDir",
		}
	}
	absPath, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	if evalPath, eErr := filepath.EvalSymlinks(absPath); eErr == nil {
		return filepath.Clean(evalPath), nil
	}
	return filepath.Clean(absPath), nil
}

// MaintenanceConfigEditorOptions configures [NewMaintenanceConfigEditor] over
// backend-agnostic [config.SourceLoader] and [config.Editor] capabilities.
type MaintenanceConfigEditorOptions struct {
	SourceLoader       config.SourceLoader
	Editor             config.Editor
	BaseSources        []config.Source
	ExtraSources       []config.Source
	TargetScope        config.Scope
	RealHomeDir        string
	IncludeLoader      config.IncludeLoader
	ConditionEvaluator config.ConditionEvaluator
	PathContext        config.PathContext
}

// DefaultMaintenanceConfigEditorOptions returns standard
// [MaintenanceConfigEditorOptions] with `TargetScope: config.ScopeGlobal`.
func DefaultMaintenanceConfigEditorOptions() MaintenanceConfigEditorOptions {
	return MaintenanceConfigEditorOptions{
		TargetScope: config.ScopeGlobal,
	}
}

// FileMaintenanceConfigEditorOptions configures
// [NewFileMaintenanceConfigEditor] over a repository's local `.gitconfig` and a
// target (global or custom) `.gitconfig` file.
type FileMaintenanceConfigEditorOptions struct {
	BaseSources       []config.Source
	ExtraSources      []config.Source
	TargetScope       config.Scope
	RealHomeDir       string
	IncludeAuthorizer cfgfile.IncludeAuthorizer
	PathContext       config.PathContext
	Edit              cfgfile.EditOptions
}

// DefaultFileMaintenanceConfigEditorOptions returns standard
// [FileMaintenanceConfigEditorOptions] with `TargetScope: config.ScopeGlobal`
// and parent-directory creation enabled for target edits.
func DefaultFileMaintenanceConfigEditorOptions() FileMaintenanceConfigEditorOptions {
	return FileMaintenanceConfigEditorOptions{
		TargetScope: config.ScopeGlobal,
		Edit: cfgfile.EditOptions{
			CreateParents: true,
		},
	}
}

type fileMaintStore struct {
	localPath   string
	targetPath  string
	targetScope config.Scope
	editOpts    cfgfile.EditOptions
}

func (s *fileMaintStore) LoadSource(ctx context.Context, scope config.Scope) (config.Source, bool, error) {
	eff := cmp.Or(scope, config.ScopeLocal)
	switch {
	case eff == s.targetScope && s.targetPath != "":
		return cfgfile.Load(ctx, s.targetPath, eff, true)
	case eff == config.ScopeLocal && s.localPath != "":
		return cfgfile.Load(ctx, s.localPath, config.ScopeLocal, true)
	default:
		if err := ctx.Err(); err != nil {
			return config.Source{}, false, err
		}
		return config.Source{Origin: config.Origin{Scope: eff, Kind: config.OriginKindFile}}, false, nil
	}
}

func (s *fileMaintStore) Edit(ctx context.Context, scope config.Scope, ops ...config.EditOp) (bool, error) {
	eff := cmp.Or(scope, config.ScopeLocal)
	switch {
	case eff == s.targetScope:
		if s.targetPath == "" {
			return false, &object.CapabilityUnavailableError{
				Capability: "TargetConfigPath",
				Subject:    "MaintenanceConfigEditor",
			}
		}
		edOpts := s.editOpts
		edOpts.Scope = eff
		return cfgfile.EditFile(ctx, s.targetPath, edOpts, ops...)
	case eff == config.ScopeLocal:
		if s.localPath == "" {
			return false, &object.CapabilityUnavailableError{
				Capability: "LocalConfigPath",
				Subject:    "MaintenanceConfigEditor.EditLocal",
			}
		}
		edOpts := s.editOpts
		edOpts.Scope = config.ScopeLocal
		return cfgfile.EditFile(ctx, s.localPath, edOpts, ops...)
	default:
		return false, &object.CapabilityUnavailableError{
			Capability: "config.Editor",
			Subject:    "MaintenanceConfigEditor",
		}
	}
}

// NewFileMaintenanceConfigEditor constructs a file-backed
// [*MaintenanceConfigEditor] over localConfigPath and targetConfigPath.
func NewFileMaintenanceConfigEditor(
	localConfigPath string,
	targetConfigPath string,
	opts FileMaintenanceConfigEditorOptions,
) *MaintenanceConfigEditor {
	targetScope := cmp.Or(opts.TargetScope, config.ScopeGlobal)
	if targetScope == config.ScopeLocal && localConfigPath != "" && targetConfigPath != "" && localConfigPath != targetConfigPath {
		// Preserve distinct local vs `--config-file` target routing when the caller
		// leaves TargetScope as ScopeLocal for a custom file.
		targetScope = config.ScopeGlobal
	}
	incAuth := opts.IncludeAuthorizer
	if fn, ok := incAuth.(cfgfile.IncludeAuthorizerFunc); ok && fn == nil {
		incAuth = nil
	}
	var localGitDir string
	if localConfigPath != "" {
		localGitDir = filepath.Dir(localConfigPath)
	}
	if incAuth == nil {
		var roots []string
		if localGitDir != "" {
			roots = append(roots, localGitDir)
		}
		if targetConfigPath != "" {
			roots = append(roots, filepath.Dir(targetConfigPath))
		}
		incAuth = cfgfile.AllowRoots(roots...)
	}
	stdCtx, _ := cfgfile.BuildStandardConditionContext(
		context.Background(),
		cfgfile.IsolatedProfile(cfgfile.DefaultIsolatedOptions()),
		opts.PathContext,
		localGitDir,
		localGitDir,
		"",
		cfgfile.GitDirHEADBranch(localGitDir),
	)
	if opts.RealHomeDir != "" {
		stdCtx.RealHomeDir = filepath.ToSlash(opts.RealHomeDir)
	}
	fs := &fileMaintStore{
		localPath:   localConfigPath,
		targetPath:  targetConfigPath,
		targetScope: targetScope,
		editOpts:    opts.Edit,
	}
	return NewMaintenanceConfigEditor(MaintenanceConfigEditorOptions{
		SourceLoader:       fs,
		Editor:             fs,
		BaseSources:        opts.BaseSources,
		ExtraSources:       opts.ExtraSources,
		TargetScope:        targetScope,
		RealHomeDir:        opts.RealHomeDir,
		IncludeLoader:      cfgfile.NewIncludeLoader(incAuth),
		ConditionEvaluator: config.StandardConditions(stdCtx),
		PathContext:        opts.PathContext,
	})
}

// MaintenanceConfigEditor performs atomic configuration inspection and editing
// for `maintenance register` and `maintenance unregister`.
//
// `*MaintenanceConfigEditor` satisfies `porcelain/maintenance.ConfigEditor`
// implicitly without cross-importing `porcelain/maintenance`.
type MaintenanceConfigEditor struct {
	opts MaintenanceConfigEditorOptions
}

// NewMaintenanceConfigEditor constructs a [*MaintenanceConfigEditor].
func NewMaintenanceConfigEditor(opts MaintenanceConfigEditorOptions) *MaintenanceConfigEditor {
	cloned := opts
	cloned.BaseSources = slices.Clone(opts.BaseSources)
	cloned.ExtraSources = slices.Clone(opts.ExtraSources)
	return &MaintenanceConfigEditor{opts: cloned}
}

func (e *MaintenanceConfigEditor) expandSources(ctx context.Context, sources []config.Source) (config.View, error) {
	return cfgfile.ExpandRepositorySources(ctx, sources, cfgfile.RepositoryExpandOptions{
		RealHomeDir:        e.opts.RealHomeDir,
		IncludeLoader:      e.opts.IncludeLoader,
		ConditionEvaluator: e.opts.ConditionEvaluator,
		PathContext:        e.opts.PathContext,
	})
}

// ReadState inspects whether `maintenance.strategy` is configured, collects
// `maintenance.repo` across all scopes (expanding `[include]` / `[includeIf]`
// directives when a [config.IncludeLoader] is configured), and collects
// `maintenance.repo` entries present in the target scope.
func (e *MaintenanceConfigEditor) ReadState(ctx context.Context) (hasStrategy bool, allScopeRepos []string, targetRepos []string, err error) {
	if ctx == nil {
		panic("config/stores: nil context.Context in MaintenanceConfigEditor.ReadState is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, nil, nil, err
	}
	if e == nil {
		return false, nil, nil, &object.CapabilityUnavailableError{
			Capability: "config/repo.MaintenanceConfigEditor",
			Subject:    "MaintenanceConfigEditor.ReadState",
		}
	}

	loader := e.opts.SourceLoader
	if fn, ok := loader.(config.SourceLoaderFunc); ok && fn == nil {
		loader = nil
	}
	targetScope := cmp.Or(e.opts.TargetScope, config.ScopeGlobal)

	var allSources []config.Source
	allSources = append(allSources, e.opts.BaseSources...)

	var targetSrc config.Source
	var hasTargetSrc bool
	if loader != nil {
		if targetScope != config.ScopeLocal {
			tSrc, ok, tErr := loader.LoadSource(ctx, targetScope)
			if tErr != nil {
				return false, nil, nil, tErr
			}
			if ok {
				allSources = append(allSources, tSrc)
				targetSrc = tSrc
				hasTargetSrc = true
			}
		}
		lSrc, ok, lErr := loader.LoadSource(ctx, config.ScopeLocal)
		if lErr != nil {
			return false, nil, nil, lErr
		}
		if ok {
			allSources = append(allSources, lSrc)
			if targetScope == config.ScopeLocal {
				targetSrc = lSrc
				hasTargetSrc = true
			}
		}
	}
	allSources = append(allSources, e.opts.ExtraSources...)

	stratKey := config.MustNewKey("maintenance", "", "strategy")
	repoKey := config.MustNewKey("maintenance", "", "repo")

	allView, err := e.expandSources(ctx, allSources)
	if err != nil {
		return false, nil, nil, err
	}
	if _, ok, _, sErr := config.LookupEffectiveContext(ctx, allView, stratKey, config.SelectAllValues()); sErr != nil {
		return false, nil, nil, sErr
	} else if ok {
		hasStrategy = true
	}
	entries, _, gErr := allView.GetAllContext(ctx, repoKey, config.SelectAllValues())
	if gErr != nil {
		return false, nil, nil, gErr
	}
	for _, ent := range entries {
		s, vErr := ent.StringValue()
		if vErr != nil {
			return false, nil, nil, vErr
		}
		if !slices.Contains(allScopeRepos, s) {
			allScopeRepos = append(allScopeRepos, s)
		}
	}

	if hasTargetSrc {
		tgtView, tErr := e.expandSources(ctx, []config.Source{targetSrc})
		if tErr != nil {
			return false, nil, nil, tErr
		}
		tgtEntries, _, tgErr := tgtView.GetAllContext(ctx, repoKey, config.SelectAllValues())
		if tgErr != nil {
			return false, nil, nil, tgErr
		}
		for _, ent := range tgtEntries {
			s, vErr := ent.StringValue()
			if vErr != nil {
				return false, nil, nil, vErr
			}
			targetRepos = append(targetRepos, s)
		}
	}

	return hasStrategy, allScopeRepos, targetRepos, nil
}

func (e *MaintenanceConfigEditor) requireEditor(subject string) (config.Editor, error) {
	if e == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "config.Editor",
			Subject:    subject,
		}
	}
	ed := e.opts.Editor
	if fn, ok := ed.(config.EditorFunc); ok && fn == nil {
		ed = nil
	}
	if ed == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "config.Editor",
			Subject:    subject,
		}
	}
	return ed, nil
}

// EditLocal atomically sets `maintenance.auto=false` (and
// `maintenance.strategy=incremental` when setIncrementalStrategy is true) in
// [config.ScopeLocal].
func (e *MaintenanceConfigEditor) EditLocal(ctx context.Context, setIncrementalStrategy bool) error {
	if ctx == nil {
		panic("config/stores: nil context.Context in MaintenanceConfigEditor.EditLocal is misuse")
	}
	ed, err := e.requireEditor("MaintenanceConfigEditor.EditLocal")
	if err != nil {
		return err
	}
	ops := []config.EditOp{{
		Kind:     config.EditReplaceAll,
		Key:      config.MustNewKey("maintenance", "", "auto"),
		Value:    "false",
		Selector: config.SelectAllValues(),
	}}
	if setIncrementalStrategy {
		ops = append(ops, config.EditOp{
			Kind:     config.EditReplaceAll,
			Key:      config.MustNewKey("maintenance", "", "strategy"),
			Value:    "incremental",
			Selector: config.SelectAllValues(),
		})
	}
	_, err = ed.Edit(ctx, config.ScopeLocal, ops...)
	return err
}

// AddTargetRepo atomically appends `maintenance.repo = canonicalPath` to the
// configured target scope.
func (e *MaintenanceConfigEditor) AddTargetRepo(ctx context.Context, canonicalPath string) error {
	if ctx == nil {
		panic("config/stores: nil context.Context in MaintenanceConfigEditor.AddTargetRepo is misuse")
	}
	ed, err := e.requireEditor("MaintenanceConfigEditor.AddTargetRepo")
	if err != nil {
		return err
	}
	_, err = ed.Edit(ctx, cmp.Or(e.opts.TargetScope, config.ScopeGlobal), config.EditOp{
		Kind:     config.EditAdd,
		Key:      config.MustNewKey("maintenance", "", "repo"),
		Value:    canonicalPath,
		Selector: config.SelectAllValues(),
	})
	return err
}

// RemoveTargetRepo atomically removes all exact `maintenance.repo` entries
// matching canonicalPath from the configured target scope.
func (e *MaintenanceConfigEditor) RemoveTargetRepo(ctx context.Context, canonicalPath string) (bool, error) {
	if ctx == nil {
		panic("config/stores: nil context.Context in MaintenanceConfigEditor.RemoveTargetRepo is misuse")
	}
	ed, err := e.requireEditor("MaintenanceConfigEditor.RemoveTargetRepo")
	if err != nil {
		return false, err
	}
	changed, err := ed.Edit(ctx, cmp.Or(e.opts.TargetScope, config.ScopeGlobal), config.EditOp{
		Kind:     config.EditUnsetAll,
		Key:      config.MustNewKey("maintenance", "", "repo"),
		Selector: config.SelectFixedValue(canonicalPath),
	})
	var conflictErr *config.ConflictError
	if errors.As(err, &conflictErr) && conflictErr != nil && conflictErr.Matches == 0 {
		return false, nil
	}
	return changed, err
}
