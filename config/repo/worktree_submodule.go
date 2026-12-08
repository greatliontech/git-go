package repo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// MissingSubmoduleKeyError reports that a required configuration key was absent
// from all searched configuration sources.
type MissingSubmoduleKeyError struct {
	Key      config.Key
	Searched []config.Origin
}

// Error formats the missing submodule configuration key error message.
func (e *MissingSubmoduleKeyError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if len(e.Searched) == 0 {
		return fmt.Sprintf("config: missing required key %s (no sources searched)", e.Key)
	}
	labels := make([]string, len(e.Searched))
	for i, orig := range e.Searched {
		switch {
		case orig.Name != "" && orig.Kind != config.OriginKindUnknown:
			labels[i] = orig.Kind.String() + ":" + orig.Name
		case orig.Name != "":
			labels[i] = orig.Name
		default:
			labels[i] = orig.Scope.String()
		}
	}
	return fmt.Sprintf("config: missing required key %s (searched: %s)", e.Key, strings.Join(labels, ", "))
}

// Is reports whether target matches [config.ErrInvalidConfig].
func (e *MissingSubmoduleKeyError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == config.ErrInvalidConfig
}

// ResolveSubmoduleChoice resolves a submodule's effective URL, URL provenance,
// update strategy, ignore mode, branch, shallow recommendation, fetch-recurse
// mode, and active decision from decl and parent configuration view.
func ResolveSubmoduleChoice(
	ctx context.Context,
	view *config.View,
	decl submodule.Declaration,
	subPath string,
	attrs attr.Reader,
) (submodule.Choice, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ResolveSubmoduleChoice is misuse")
	}
	if err := ctx.Err(); err != nil {
		return submodule.Choice{}, err
	}

	choice := submodule.Choice{
		Name: decl.Name,
	}
	if decl.HasURL {
		choice.URL = decl.URL
		choice.HasURL = true
		choice.URLOrigin = urlpolicy.Origin{
			Kind:   urlpolicy.OriginSubmodule,
			Source: cmp.Or(decl.Origin.Name, ".gitmodules"),
			Key:    submoduleDisplayKey(decl.Name, "url"),
		}
	}
	if decl.HasUpdate && decl.Update.Valid() && decl.Update.Kind != submodule.UpdateCommand {
		choice.Update = decl.Update
	}
	if decl.HasIgnore && decl.Ignore.Valid() {
		choice.Ignore = decl.Ignore
	}
	if decl.HasBranch {
		choice.Branch = decl.Branch
		choice.HasBranch = true
	}
	if decl.HasShallow {
		choice.RecommendShallow = decl.Shallow
		choice.HasRecommendShallow = true
	}
	if decl.HasFetchRecurse && decl.FetchRecurse.Valid() {
		choice.FetchRecurse = decl.FetchRecurse
	}

	if view == nil {
		return choice, nil
	}

	urlKey, err := submoduleConfigKey(decl.Name, "url")
	if err != nil {
		return submodule.Choice{}, err
	}
	updateKey, err := submoduleConfigKey(decl.Name, "update")
	if err != nil {
		return submodule.Choice{}, err
	}
	ignoreKey, err := submoduleConfigKey(decl.Name, "ignore")
	if err != nil {
		return submodule.Choice{}, err
	}
	branchKey, err := submoduleConfigKey(decl.Name, "branch")
	if err != nil {
		return submodule.Choice{}, err
	}
	activeKey, err := submoduleConfigKey(decl.Name, "active")
	if err != nil {
		return submodule.Choice{}, err
	}
	shallowKey, err := submoduleConfigKey(decl.Name, "recommendShallow")
	if err != nil {
		return submodule.Choice{}, err
	}
	fetchRecKey, err := submoduleConfigKey(decl.Name, "fetchRecurseSubmodules")
	if err != nil {
		return submodule.Choice{}, err
	}

	hasViewURL := false
	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, urlKey, config.SelectAllValues()); lErr != nil {
		return submodule.Choice{}, lErr
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return submodule.Choice{}, convErr
		}
		choice.URL = val
		choice.HasURL = true
		choice.HasConfiguredURL = true
		choice.URLOrigin = urlpolicy.Origin{
			Kind:   urlpolicy.OriginSubmodule,
			Source: entry.Origin.Name,
			Key:    urlKey.String(),
		}
		hasViewURL = true
	}

	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, updateKey, config.SelectAllValues()); lErr != nil {
		return submodule.Choice{}, lErr
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return submodule.Choice{}, convErr
		}
		strat, valid := submodule.ParseUpdateStrategy(val)
		if !valid {
			return submodule.Choice{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "submodule.update",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("invalid submodule update strategy %q", val),
			}
		}
		choice.Update = strat
		choice.HasConfiguredUpdate = true
	}

	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, ignoreKey, config.SelectAllValues()); lErr != nil {
		return submodule.Choice{}, lErr
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return submodule.Choice{}, convErr
		}
		mode, valid := submodule.ParseIgnoreMode(val)
		if !valid {
			return submodule.Choice{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "submodule.ignore",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("invalid submodule ignore mode %q", val),
			}
		}
		choice.Ignore = mode
	}

	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, branchKey, config.SelectAllValues()); lErr != nil {
		return submodule.Choice{}, lErr
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return submodule.Choice{}, convErr
		}
		choice.Branch = val
		choice.HasBranch = true
		choice.HasConfiguredBranch = true
	}

	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, shallowKey, config.SelectAllValues()); lErr != nil {
		return submodule.Choice{}, lErr
	} else if ok {
		recShallow, convErr := entry.Bool()
		if convErr != nil {
			return submodule.Choice{}, convErr
		}
		choice.RecommendShallow = recShallow
		choice.HasRecommendShallow = true
	}

	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, fetchRecKey, config.SelectAllValues()); lErr != nil {
		return submodule.Choice{}, lErr
	} else if ok {
		mode, valid := submodule.ParseFetchRecurseMode(entry.Value, entry.Valueless)
		if !valid {
			return submodule.Choice{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "submodule.fetchRecurseSubmodules",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("invalid submodule fetchRecurseSubmodules %q", entry.Value),
			}
		}
		choice.FetchRecurse = mode
	}

	// Active decision order:
	// 1. submodule.<name>.active
	// 2. submodule.active multi-value pathspec
	// 3. presence of submodule.<name>.url in view
	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, activeKey, config.SelectAllValues()); lErr != nil {
		return submodule.Choice{}, lErr
	} else if ok {
		active, convErr := entry.Bool()
		if convErr != nil {
			return submodule.Choice{}, convErr
		}
		choice.Active = active
		choice.HasActive = true
		return choice, nil
	}

	activePatternsKey := config.MustNewKey("submodule", "", "active")
	activeEntries, _, err := config.LookupAllEffectiveContext(ctx, *view, activePatternsKey, config.SelectAllValues())
	if err != nil {
		return submodule.Choice{}, err
	}
	if len(activeEntries) > 0 {
		patterns := make([]string, len(activeEntries))
		for i, entry := range activeEntries {
			val, convErr := entry.StringValue()
			if convErr != nil {
				return submodule.Choice{}, convErr
			}
			patterns[i] = val
		}
		ps, parseErr := pathspec.Parse(ctx, "", pathspec.ScopeWholeTree, patterns...)
		if parseErr != nil {
			if err := ctx.Err(); err != nil {
				return submodule.Choice{}, err
			}
			badEntry := activeEntries[len(activeEntries)-1]
			badCause := parseErr
			for i, entry := range activeEntries {
				if _, singleErr := pathspec.Parse(ctx, "", pathspec.ScopeWholeTree, patterns[i]); singleErr != nil {
					if err := ctx.Err(); err != nil {
						return submodule.Choice{}, err
					}
					badEntry = entry
					badCause = singleErr
					break
				}
			}
			return submodule.Choice{}, &config.ConversionError{
				Key:    badEntry.Key,
				Type:   "pathspec",
				Value:  badEntry.Value,
				Origin: badEntry.Origin,
				Detail: "invalid submodule.active pathspec",
				Err:    badCause,
			}
		}
		decision, matchErr := ps.Match(ctx, subPath, diff.SubjectSubmodule, attrs)
		if matchErr != nil {
			return submodule.Choice{}, matchErr
		}
		choice.Active = decision.Matched()
		return choice, nil
	}

	choice.Active = hasViewURL
	return choice, nil
}

// MatchesAddActivePatterns evaluates `submodule.active` entries in view against
// subPath using wildmatch without directory-boundary pathname restrictions, as
// used when deciding whether `submodule add` must record an explicit
// `submodule.<name>.active=true` override.
func MatchesAddActivePatterns(view *config.View, subPath string) (configured bool, matched bool, err error) {
	if view == nil {
		return false, false, nil
	}
	activePatternsKey := config.MustNewKey("submodule", "", "active")
	entries, _, err := config.LookupAllEffective(*view, activePatternsKey, config.SelectAllValues())
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		return false, false, nil
	}
	for _, entry := range entries {
		pat, convErr := entry.StringValue()
		if convErr != nil {
			return true, false, convErr
		}
		if wildmatch.Match(pat, subPath, wildmatch.Options{Pathname: false, CaseFold: false}) {
			return true, true, nil
		}
	}
	return true, false, nil
}

// LookupSubmoduleGitDir resolves and validates `submodule.<subName>.gitdir`
// from parent configuration view under `extensions.submodulePathConfig`.
func LookupSubmoduleGitDir(view *config.View, subName string) (gitDir string, origin config.Origin, err error) {
	if cause, ok := submodule.CheckName(subName); !ok {
		return "", config.Origin{}, &submodule.UnsafeDeclarationError{
			Submodule: subName,
			Cause:     cause,
			Detail:    fmt.Sprintf("unsafe submodule name (%s)", cause),
		}
	}
	key, err := config.NewKey("submodule", subName, "gitdir")
	if err != nil {
		return "", config.Origin{}, err
	}
	if view == nil {
		return "", config.Origin{}, &MissingSubmoduleKeyError{Key: key}
	}
	entry, ok, _, err := config.LookupEffective(*view, key, config.SelectAllValues())
	if err != nil {
		return "", config.Origin{}, err
	}
	if !ok {
		return "", config.Origin{}, &MissingSubmoduleKeyError{
			Key:      key,
			Searched: searchedOrigins(*view),
		}
	}
	val, err := entry.StringValue()
	if err != nil {
		return "", entry.Origin, err
	}
	if err := submodule.ValidateConfiguredGitDir(subName, key.String(), val); err != nil {
		return "", entry.Origin, err
	}
	return val, entry.Origin, nil
}

func submoduleConfigKey(subName, varName string) (config.Key, error) {
	if subName == "" {
		return config.NewKeyWithEmptySubsection("submodule", varName)
	}
	return config.NewKey("submodule", subName, varName)
}

func submoduleDisplayKey(subName, varName string) string {
	return "submodule." + subName + "." + varName
}

// ConfiguredSubmoduleSettings reports which per-submodule settings are
// explicitly present in effective parent configuration view.
type ConfiguredSubmoduleSettings struct {
	HasURL       bool
	URL          string
	URLOrigin    config.Origin
	HasUpdate    bool
	Update       submodule.UpdateStrategy
	UpdateOrigin config.Origin
	HasActive    bool
	Active       bool
	HasBranch    bool
	Branch       string
}

// LookupConfiguredSubmoduleSettings inspects effective parent configuration
// view for `submodule.<subName>.url`, `submodule.<subName>.update`,
// `submodule.<subName>.active`, and `submodule.<subName>.branch` without
// inheriting `.gitmodules` defaults.
func LookupConfiguredSubmoduleSettings(ctx context.Context, view *config.View, subName string) (ConfiguredSubmoduleSettings, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in LookupConfiguredSubmoduleSettings is misuse")
	}
	if err := ctx.Err(); err != nil {
		return ConfiguredSubmoduleSettings{}, err
	}
	if view == nil {
		return ConfiguredSubmoduleSettings{}, nil
	}
	urlKey, err := submoduleConfigKey(subName, "url")
	if err != nil {
		return ConfiguredSubmoduleSettings{}, err
	}
	updateKey, err := submoduleConfigKey(subName, "update")
	if err != nil {
		return ConfiguredSubmoduleSettings{}, err
	}
	activeKey, err := submoduleConfigKey(subName, "active")
	if err != nil {
		return ConfiguredSubmoduleSettings{}, err
	}
	branchKey, err := submoduleConfigKey(subName, "branch")
	if err != nil {
		return ConfiguredSubmoduleSettings{}, err
	}

	var out ConfiguredSubmoduleSettings
	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, urlKey, config.SelectAllValues()); lErr != nil {
		return ConfiguredSubmoduleSettings{}, lErr
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return ConfiguredSubmoduleSettings{}, convErr
		}
		out.HasURL = true
		out.URL = val
		out.URLOrigin = entry.Origin
	}
	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, updateKey, config.SelectAllValues()); lErr != nil {
		return ConfiguredSubmoduleSettings{}, lErr
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return ConfiguredSubmoduleSettings{}, convErr
		}
		strat, valid := submodule.ParseUpdateStrategy(val)
		if !valid {
			return ConfiguredSubmoduleSettings{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "submodule.update",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: fmt.Sprintf("invalid submodule update strategy %q", val),
			}
		}
		out.HasUpdate = true
		out.Update = strat
		out.UpdateOrigin = entry.Origin
	}
	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, activeKey, config.SelectAllValues()); lErr != nil {
		return ConfiguredSubmoduleSettings{}, lErr
	} else if ok {
		active, convErr := entry.Bool()
		if convErr != nil {
			return ConfiguredSubmoduleSettings{}, convErr
		}
		out.HasActive = true
		out.Active = active
	}
	if entry, ok, _, lErr := config.LookupEffectiveContext(ctx, *view, branchKey, config.SelectAllValues()); lErr != nil {
		return ConfiguredSubmoduleSettings{}, lErr
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return ConfiguredSubmoduleSettings{}, convErr
		}
		out.HasBranch = true
		out.Branch = val
	}
	return out, nil
}

// ListSubmoduleGitDirs returns all effective `submodule.<name>.gitdir` mappings
// in view keyed by submodule name.
func ListSubmoduleGitDirs(view *config.View) (map[string]string, error) {
	out := make(map[string]string)
	if view == nil {
		return out, nil
	}
	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "submodule" || !entry.Key.HasSubsection() || entry.Key.Name() != "gitdir" {
			continue
		}
		val, convErr := entry.StringValue()
		if convErr != nil {
			return nil, convErr
		}
		out[entry.Key.Subsection()] = val
	}
	return out, nil
}

// ResolveDefaultRemoteURL resolves a repository's default remote name and first
// configured `remote.<name>.url` (applying any `url.<base>.insteadOf` longest
// prefix rewrite while preserving indirect [urlpolicy.Origin] provenance) from
// view:
//  1. `branch.<currentBranchShort>.remote` when currentBranchShort is non-empty
//     and configured;
//  2. the sole configured remote when view defines exactly one `remote.<name>.*`
//     subsection;
//  3. `"origin"` otherwise.
func ResolveDefaultRemoteURL(view *config.View, currentBranchShort string) (remoteName string, remoteURL string, origin config.Origin, urlOrigin urlpolicy.Origin, hasURL bool, err error) {
	if view == nil {
		return "origin", "", config.Origin{}, urlpolicy.Origin{}, false, nil
	}
	insteadOf, _, err := config.TranslateURLRewrites(*view)
	if err != nil {
		return "", "", config.Origin{}, urlpolicy.Origin{}, false, err
	}
	entries, _ := view.Entries()
	if currentBranchShort != "" {
		if brKey, kErr := config.NewKey("branch", currentBranchShort, "remote"); kErr == nil {
			if ent, ok, _, lErr := config.LookupEffective(*view, brKey, config.SelectAllValues()); lErr != nil {
				return "", "", config.Origin{}, urlpolicy.Origin{}, false, lErr
			} else if ok {
				val, sErr := ent.StringValue()
				if sErr != nil {
					return "", "", config.Origin{}, urlpolicy.Origin{}, false, sErr
				}
				if val != "" {
					remoteName = val
				}
			}
		}
	}
	if remoteName == "" {
		seenRemotes := make(map[string]struct{})
		var sole string
		for _, ent := range entries {
			if ent.Key.Section() == "remote" && ent.Key.HasSubsection() && ent.Key.Subsection() != "" {
				r := ent.Key.Subsection()
				seenRemotes[r] = struct{}{}
				sole = r
			}
		}
		if len(seenRemotes) == 1 {
			remoteName = sole
		} else {
			remoteName = "origin"
		}
	}
	urlKey, kErr := config.NewKey("remote", remoteName, "url")
	if kErr != nil {
		return remoteName, "", config.Origin{}, urlpolicy.Origin{}, false, nil
	}
	allURLs, _, gErr := view.GetAll(urlKey, config.SelectAllValues())
	if gErr != nil {
		return "", "", config.Origin{}, urlpolicy.Origin{}, false, gErr
	}
	if len(allURLs) == 0 {
		return remoteName, "", config.Origin{}, urlpolicy.Origin{}, false, nil
	}
	first := allURLs[0]
	rawURL, sErr := first.StringValue()
	if sErr != nil {
		return "", "", first.Origin, urlpolicy.Origin{}, false, sErr
	}
	baseOrigin := urlpolicy.Origin{
		Kind:   urlpolicy.OriginRemoteConfig,
		Source: first.Origin.Name,
		Key:    urlKey.String(),
	}
	rewritten, _, changed := config.RewriteURL(rawURL, insteadOf)
	if changed {
		baseOrigin = urlpolicy.ResolvePreservingOrigin(urlpolicy.URLCheckRequest{
			Target: rawURL,
			Origin: baseOrigin,
		}, rewritten).Origin
	}
	return remoteName, rewritten, first.Origin, baseOrigin, true, nil
}

// RewriteSubmoduleURL applies `url.<base>.insteadOf` prefix-rewrite rules from
// view to rawURL while preserving prior indirect [urlpolicy.Origin] provenance.
func RewriteSubmoduleURL(view *config.View, rawURL string, priorOrigin urlpolicy.Origin) (rewritten string, origin urlpolicy.Origin, err error) {
	if view == nil {
		return rawURL, priorOrigin, nil
	}
	insteadOf, _, err := config.TranslateURLRewrites(*view)
	if err != nil {
		return "", urlpolicy.Origin{}, err
	}
	rewritten, rwOrigin, changed := config.RewriteURL(rawURL, insteadOf)
	if !changed {
		return rawURL, priorOrigin, nil
	}
	if priorOrigin.Kind != "" {
		resolved := urlpolicy.ResolvePreservingOrigin(urlpolicy.URLCheckRequest{
			Target: rawURL,
			Origin: priorOrigin,
		}, rewritten)
		return rewritten, resolved.Origin, nil
	}
	return rewritten, rwOrigin, nil
}

// SubmoduleCommandRunnerOptions configures [NewSubmoduleCommandRunner].
type SubmoduleCommandRunnerOptions struct {
	Authorizer   host.ProgramAuthorizer
	Runner       host.ProgramRunner
	ShellProgram string
	Env          []string
	Origin       config.Origin
}

// DefaultSubmoduleCommandRunnerOptions returns standard
// [SubmoduleCommandRunnerOptions] (`ShellProgram: "sh"`).
func DefaultSubmoduleCommandRunnerOptions() SubmoduleCommandRunnerOptions {
	return SubmoduleCommandRunnerOptions{
		ShellProgram: "sh",
	}
}

// SubmoduleCommandRunner executes authorized `!<command>` submodule update
// strategies through [host.ExecuteOrSkipProgram].
//
// `*SubmoduleCommandRunner` satisfies `porcelain/submodule.CommandRunner`
// implicitly without cross-importing `porcelain/submodule`.
type SubmoduleCommandRunner struct {
	opts SubmoduleCommandRunnerOptions
}

// NewSubmoduleCommandRunner constructs a [*SubmoduleCommandRunner].
func NewSubmoduleCommandRunner(opts SubmoduleCommandRunnerOptions) *SubmoduleCommandRunner {
	return &SubmoduleCommandRunner{opts: opts}
}

// RunUpdateCommand authorizes and executes `sh -c '<command> "$@"' <command>
// <commitHex>` inside worktreeDir, returning [*host.ProgramRefusedError] when
// denied and [*submodule.ProgramFailedError] when execution fails to start or
// exits non-zero.
func (r *SubmoduleCommandRunner) RunUpdateCommand(
	ctx context.Context,
	subName string,
	_ string,
	worktreeDir string,
	command string,
	commitHex string,
) error {
	if ctx == nil {
		panic("config/repo: nil context.Context in SubmoduleCommandRunner.RunUpdateCommand is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var opts SubmoduleCommandRunnerOptions
	if r != nil {
		opts = r.opts
	}
	shell := opts.ShellProgram
	if shell == "" {
		shell = "sh"
	}
	req := host.ProgramRequest{
		Program:    shell,
		Role:       host.RoleHook,
		Args:       []string{"-c", command + ` "$@"`, command, commitHex},
		WorkingDir: worktreeDir,
		Env:        slices.Clone(opts.Env),
		Origin:     opts.Origin,
	}
	res, _, err := host.ExecuteOrSkipProgram(ctx, false, nil, req, opts.Authorizer, opts.Runner)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, host.ErrProgramRefused) {
			return err
		}
		if res.ExitCode > 0 {
			return &submodule.ProgramFailedError{
				Submodule: subName,
				Program:   command,
				ExitCode:  res.ExitCode,
				Started:   true,
				Err:       err,
			}
		}
		return &submodule.ProgramFailedError{
			Submodule: subName,
			Program:   command,
			Started:   false,
			Err:       err,
		}
	}
	if res.ExitCode != 0 {
		return &submodule.ProgramFailedError{
			Submodule: subName,
			Program:   command,
			ExitCode:  res.ExitCode,
			Started:   true,
		}
	}
	return nil
}

func searchedOrigins(view config.View) []config.Origin {
	entries, _ := view.Entries()
	type sourceID struct {
		scope config.Scope
		kind  config.OriginKind
		name  string
	}
	seen := make(map[sourceID]struct{})
	var out []config.Origin
	for _, entry := range entries {
		id := sourceID{
			scope: entry.Origin.Scope,
			kind:  entry.Origin.Kind,
			name:  entry.Origin.Name,
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, config.Origin{
			Scope: entry.Origin.Scope,
			Kind:  entry.Origin.Kind,
			Name:  entry.Origin.Name,
		})
	}
	return out
}
