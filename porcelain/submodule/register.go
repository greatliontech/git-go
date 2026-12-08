package submodule

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

func readWorkspaceGitmodules(ctx context.Context, ws worktree.Workspace) ([]byte, bool, error) {
	if ws == nil {
		return nil, false, nil
	}
	st, err := ws.Lstat(ctx, ".gitmodules")
	if err != nil {
		if errors.Is(err, worktree.ErrNoEntry) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if st.Kind != worktree.KindRegular {
		return nil, false, &rulesub.LifecycleRefusedError{
			Check:  "gitmodules-file",
			Path:   ".gitmodules",
			Detail: ".gitmodules in workspace is not a regular file",
		}
	}
	rc, err := ws.Open(ctx, ".gitmodules")
	if err != nil {
		return nil, false, err
	}
	data, rErr := io.ReadAll(rc)
	_ = rc.Close()
	if rErr != nil {
		return nil, false, rErr
	}
	return data, true, nil
}

func writeWorkspaceGitmodules(ctx context.Context, ws worktree.Workspace, data []byte) error {
	if ws == nil {
		return &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    ".gitmodules",
		}
	}
	return ws.WriteFile(ctx, ".gitmodules", bytes.NewReader(data), worktree.WriteOptions{})
}

func hasUnmergedGitmodules(idx *index.Index) bool {
	if idx == nil {
		return false
	}
	for _, ent := range idx.Entries() {
		if ent.Path == ".gitmodules" && ent.Stage != index.StageMerged {
			return true
		}
	}
	return false
}

// checkUnstagedGitmodules refuses unstaged workspace edits against a stage-0
// `.gitmodules` index entry.
func checkUnstagedGitmodules(ctx context.Context, t Target, idx *index.Index) error {
	if idx == nil || t.wt == nil || t.wt.Workspace() == nil {
		return nil
	}
	stg0, hasStg0 := idx.EntryStage(".gitmodules", index.StageMerged)
	if !hasStg0 {
		return nil
	}
	raw, exists, err := readWorkspaceGitmodules(ctx, t.wt.Workspace())
	if err != nil {
		return err
	}
	if !exists {
		return &rulesub.LifecycleRefusedError{
			Check:  "gitmodules-unstaged",
			Path:   ".gitmodules",
			Detail: "tracked .gitmodules is missing from workspace",
		}
	}
	wsID, err := object.HashObject(ctx, t.format(), object.KindBlob, int64(len(raw)), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if wsID != stg0.ID {
		return &rulesub.LifecycleRefusedError{
			Check:  "gitmodules-unstaged",
			Path:   ".gitmodules",
			Detail: "please stage your changes to .gitmodules or stash them to proceed",
		}
	}
	return nil
}

func normalizeRelativeSubmodulePath(rawPath, op, subName, rawURL string) (string, error) {
	if cause, ok := rulesub.CheckPath(rawPath); !ok {
		return "", &rulesub.UnsafeDeclarationError{
			Submodule: subName,
			Path:      rawPath,
			URL:       rawURL,
			Cause:     cause,
			Detail:    fmt.Sprintf("unsafe submodule path (%s)", cause),
		}
	}
	if rawPath == "" {
		return "", &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     op + "-path",
			Detail:    "submodule path must not be empty",
		}
	}
	if strings.HasPrefix(rawPath, "/") || strings.ContainsRune(rawPath, '\\') || strings.IndexByte(rawPath, 0) >= 0 {
		return "", &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    op,
			Path:  rawPath,
			Cause: worktree.ValidatePath(rawPath, false),
		}
	}
	for _, seg := range strings.Split(rawPath, "/") {
		if seg == ".." {
			return "", &worktree.WorkspaceError{
				Kind:  worktree.ErrOutsideRoot,
				Op:    op,
				Path:  rawPath,
				Cause: worktree.ValidatePath(rawPath, false),
			}
		}
	}
	cleaned := path.Clean(rawPath)
	if cleaned == "." || cleaned == "" || cleaned == "/" {
		return "", &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     op + "-path",
			Path:      rawPath,
			Detail:    "submodule path must name a relative path inside the worktree",
		}
	}
	if cause, ok := rulesub.CheckPath(cleaned); !ok {
		return "", &rulesub.UnsafeDeclarationError{
			Submodule: subName,
			Path:      cleaned,
			URL:       rawURL,
			Cause:     cause,
			Detail:    fmt.Sprintf("unsafe submodule path (%s)", cause),
		}
	}
	if err := worktree.ValidatePath(cleaned, false); err != nil {
		return "", &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    op,
			Path:  cleaned,
			Cause: err,
		}
	}
	return cleaned, nil
}

// ensureSubmoduleGitDirMapping validates an existing
// `submodule.<subName>.gitdir` mapping or selects and durably writes a default
// `.git/modules/<leaf>` mapping when `subPathCfg` is true.
func ensureSubmoduleGitDirMapping(
	ctx context.Context,
	t Target,
	cfgStore ConfigStore,
	subName string,
	subPath string,
	worktreeScope bool,
	subPathCfg bool,
	caseFold bool,
) (mapping string, created bool, err error) {
	if !subPathCfg {
		return "", false, nil
	}
	if cfgStore == nil {
		return "", false, &object.CapabilityUnavailableError{
			Capability: "submodule.ConfigStore",
			Subject:    subName,
		}
	}
	if t.resolver == nil {
		return "", false, &object.CapabilityUnavailableError{
			Capability: "submodule.Resolver",
			Subject:    subName,
		}
	}
	allMappings, err := cfgStore.ListGitDirs(ctx)
	if err != nil {
		return "", false, err
	}
	if _, hasExisting := allMappings[subName]; hasExisting {
		val, orig, _, lErr := t.lookupConfiguredGitDir(ctx, subName, true, allMappings, true)
		if lErr != nil {
			return "", false, lErr
		}
		h, rErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
			Name:                subName,
			HasDeclaration:      true,
			Path:                subPath,
			ForWrite:            true,
			SubmodulePathConfig: true,
			ConfiguredMapping:   opt.Of(val),
			MappingOrigin:       orig,
			AllMappings:         allMappings,
			CaseFold:            caseFold,
		})
		if rErr != nil {
			return "", false, rErr
		}
		if h != nil {
			if fErr := h.CheckForeign(ctx); fErr != nil {
				return "", false, fErr
			}
		}
		return val, false, nil
	}

	sel, ok := t.resolver.(DefaultGitDirSelector)
	if !ok || sel == nil {
		return "", false, &object.CapabilityUnavailableError{
			Capability: "submodule.DefaultGitDirSelector",
			Subject:    subName,
		}
	}
	_, selMap, _, err := sel.SelectDefaultGitDirMapping(ctx, subName, t.format(), allMappings, caseFold)
	if err != nil {
		return "", false, err
	}
	if err := cfgStore.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
		Name:          subName,
		WorktreeScope: worktreeScope,
		GitDir:        opt.Of(selMap),
		WaitBound:     t.effectiveWaitBound(),
	}); err != nil {
		return "", false, err
	}
	return selMap, true, nil
}

// InitOptions configures [Init].
type InitOptions struct {
	Paths         []string
	Selector      diff.Selector
	WorktreeScope bool
	Declarations  DeclarationSource
}

// DefaultInitOptions returns standard [InitOptions].
func DefaultInitOptions() InitOptions {
	return InitOptions{
		Declarations: SourceAuto,
	}
}

// InitRecord describes one submodule registered by [Init].
type InitRecord struct {
	Submodule     string
	Path          string
	RegisteredURL string
	WroteURL      bool
	Update        string
	WroteUpdate   bool
	WroteActive   bool
	GitDirMapping string
	WroteGitDir   bool
}

// InitResult reports all records and ordered execution steps of [Init].
type InitResult struct {
	Records []InitRecord
	Steps   []StepRecord
}

func isInitSelectedWithoutPathspec(ctx context.Context, t Target, declSet *rulesub.DeclarationSet, glPath string, hasGlobalActivePatterns bool) (bool, error) {
	if !hasGlobalActivePatterns {
		return true, nil
	}
	decl, ok := declSet.ByPath(glPath)
	if ok && decl.Safe() {
		ch, err := t.resolveChoice(ctx, decl, glPath)
		if err != nil {
			return false, err
		}
		return ch.Active, nil
	}
	if t.cfg == nil {
		return false, nil
	}
	_, matched, err := t.cfg.MatchesAddActive(ctx, glPath)
	if err != nil {
		return false, err
	}
	return matched, nil
}

// Init registers selected submodules in parent local configuration without
// cloning, fetching, checking out, or modifying `.gitmodules` or the index.
func Init(ctx context.Context, t Target, opts InitOptions) (InitResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Init is misuse")
	}
	if !opts.Declarations.Valid() {
		return InitResult{}, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := validateSubmodulePathSelection(opts.Paths, opts.Selector); err != nil {
		return InitResult{}, err
	}
	hasExplicit := len(opts.Paths) > 0 || hasPathSelector(opts.Selector)
	if err := t.checkValid("Init", false); err != nil {
		return InitResult{}, err
	}
	cfgStore, err := t.requireConfigStore("submodule.Init")
	if err != nil {
		return InitResult{}, err
	}

	// Read declarations & check safety on selected submodules BEFORE cancellation.
	bg := context.Background()
	if allGL, effSrcPre, iErr := t.collectGitlinks(bg, opts.Declarations); iErr == nil {
		if declSetPre, dErr := t.readDeclarations(bg, effSrcPre); dErr == nil {
			var checkGL []indexGitlink
			if hasExplicit {
				if sel, sErr := selectGitlinks(bg, allGL, opts.Paths, opts.Selector, t.attrs); sErr == nil {
					checkGL = sel
				}
			} else {
				hasGlob, _, gErr := cfgStore.MatchesAddActive(bg, "")
				if gErr == nil {
					for _, gl := range allGL {
						if selOK, sErr := isInitSelectedWithoutPathspec(bg, t, declSetPre, gl.Path, hasGlob); sErr == nil && selOK {
							checkGL = append(checkGL, gl)
						}
					}
				} else {
					checkGL = allGL
				}
			}
			for _, gl := range checkGL {
				subName := ""
				if d, ok := declSetPre.ByPath(gl.Path); ok {
					subName = d.Name
					if !d.Safe() {
						return InitResult{}, checkDeclarationSafety(d)
					}
				}
				if sErr := t.checkWorkspaceSymlinkSafety(subName, gl.Path); sErr != nil {
					return InitResult{}, sErr
				}
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return InitResult{}, err
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return InitResult{}, err
	}
	defer releaseOp()

	allGitlinks, effSrc, err := t.collectGitlinks(ctx, opts.Declarations)
	if err != nil {
		return InitResult{}, err
	}
	selected, err := selectGitlinks(ctx, allGitlinks, opts.Paths, opts.Selector, t.attrs)
	if err != nil {
		return InitResult{}, err
	}
	declSet, err := t.readDeclarations(ctx, effSrc)
	if err != nil {
		return InitResult{}, err
	}

	flags, err := cfgStore.ReadLayoutFlags(ctx)
	if err != nil {
		return InitResult{}, err
	}
	subPathCfg := flags.SubmodulePathConfig
	caseFold := t.caseFold || flags.IgnoreCase

	hasGlobalActivePatterns := false
	if !hasExplicit {
		hasGlobalActivePatterns, _, err = cfgStore.MatchesAddActive(ctx, "")
		if err != nil {
			return InitResult{}, err
		}
	}

	// Prevalidate all selected declarations before first write.
	type plannedInit struct {
		gl          indexGitlink
		decl        rulesub.Declaration
		choice      rulesub.Choice
		resolvedURL string
		needURL     bool
		needUpdate  bool
		updStrat    rulesub.UpdateStrategy
		needActive  bool
	}
	var plans []plannedInit
	for _, gl := range selected {
		// Default selection (`!hasExplicit`) selects only currently active submodules
		// when `submodule.active` is configured, leaving unselected inactive entries
		// untouched.
		if !hasExplicit && hasGlobalActivePatterns {
			selOK, sErr := isInitSelectedWithoutPathspec(ctx, t, declSet, gl.Path, true)
			if sErr != nil {
				return InitResult{}, sErr
			}
			if !selOK {
				continue
			}
		}

		decl, ok := declSet.ByPath(gl.Path)
		if !ok {
			return InitResult{}, &rulesub.UndeclaredError{Path: gl.Path}
		}
		if err := checkDeclarationSafety(decl); err != nil {
			return InitResult{}, err
		}
		if err := t.checkWorkspaceSymlinkSafety(decl.Name, gl.Path); err != nil {
			return InitResult{}, err
		}
		if t.resolver != nil {
			if _, rErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
				Name:           decl.Name,
				HasDeclaration: true,
				Path:           gl.Path,
				CaseFold:       caseFold,
			}); rErr != nil {
				var uErr *rulesub.UnsafeDeclarationError
				if errors.As(rErr, &uErr) {
					return InitResult{}, uErr
				}
			}
		}
		ch, cErr := t.resolveChoice(ctx, decl, gl.Path)
		if cErr != nil {
			return InitResult{}, cErr
		}

		p := plannedInit{
			gl:     gl,
			decl:   decl,
			choice: ch,
		}
		if !ch.HasConfiguredURL {
			if !decl.HasURL || decl.URL == "" {
				return InitResult{}, &rulesub.LifecycleRefusedError{
					Submodule: decl.Name,
					Check:     "missing-url",
					Path:      gl.Path,
					Detail:    "no submodule URL found in .gitmodules or parent configuration",
				}
			}
			resURL, _, uErr := t.resolveEffectiveSubmoduleURL(ctx, decl.URL, gl.Path, false)
			if uErr != nil {
				return InitResult{}, uErr
			}
			p.needURL = true
			p.resolvedURL = resURL
		}
		if !ch.HasConfiguredUpdate && decl.HasUpdate && decl.Update.Valid() {
			p.needUpdate = true
			p.updStrat = decl.Update
		}
		if !ch.Active {
			p.needActive = true
		}
		plans = append(plans, p)
	}

	waitBound := t.effectiveWaitBound()
	var res InitResult
	for i, p := range plans {
		if cErr := ctx.Err(); cErr != nil {
			for _, rem := range plans[i:] {
				res.Steps = append(res.Steps, StepRecord{
					Submodule: rem.decl.Name,
					Path:      rem.gl.Path,
					Step:      "init-config",
					Status:    StepUnattempted,
				})
			}
			return res, cErr
		}
		emitEvent(ctx, t.events, Event{
			Kind:      EventStepStart,
			Operation: "init",
			Submodule: p.decl.Name,
			Path:      p.gl.Path,
			Step:      "init-config",
		})

		var gitDirMap string
		var wroteGitDir bool
		if subPathCfg {
			var mErr error
			gitDirMap, wroteGitDir, mErr = ensureSubmoduleGitDirMapping(ctx, t, cfgStore, p.decl.Name, p.gl.Path, opts.WorktreeScope, true, caseFold)
			if mErr != nil {
				res.Steps = append(res.Steps, StepRecord{
					Submodule: p.decl.Name,
					Path:      p.gl.Path,
					Step:      "init-gitdir",
					Status:    StepFailed,
					Detail:    mErr.Error(),
				})
				for _, rem := range plans[i+1:] {
					res.Steps = append(res.Steps, StepRecord{
						Submodule: rem.decl.Name,
						Path:      rem.gl.Path,
						Step:      "init-config",
						Status:    StepUnattempted,
					})
				}
				return res, mErr
			}
		}

		if p.needURL || p.needUpdate || p.needActive {
			patch := rulesub.ValuesPatch{
				Name:          p.decl.Name,
				WorktreeScope: opts.WorktreeScope,
				WaitBound:     waitBound,
			}
			if p.needURL {
				patch.URL = opt.Of(p.resolvedURL)
			}
			if p.needUpdate {
				patch.Update = opt.Of(p.updStrat)
			}
			if p.needActive {
				patch.Active = opt.ToggleTrue
			}
			if sErr := cfgStore.SetSubmoduleValues(ctx, patch); sErr != nil {
				res.Steps = append(res.Steps, StepRecord{
					Submodule: p.decl.Name,
					Path:      p.gl.Path,
					Step:      "init-config",
					Status:    StepFailed,
					Detail:    sErr.Error(),
				})
				for _, rem := range plans[i+1:] {
					res.Steps = append(res.Steps, StepRecord{
						Submodule: rem.decl.Name,
						Path:      rem.gl.Path,
						Step:      "init-config",
						Status:    StepUnattempted,
					})
				}
				return res, sErr
			}
		}

		var updStr string
		if p.needUpdate {
			updStr = p.updStrat.String()
		}
		rec := InitRecord{
			Submodule:     p.decl.Name,
			Path:          p.gl.Path,
			RegisteredURL: p.resolvedURL,
			WroteURL:      p.needURL,
			Update:        updStr,
			WroteUpdate:   p.needUpdate,
			WroteActive:   p.needActive,
			GitDirMapping: gitDirMap,
			WroteGitDir:   wroteGitDir,
		}
		if !p.needURL {
			rec.RegisteredURL = p.choice.URL
		}
		res.Records = append(res.Records, rec)
		res.Steps = append(res.Steps, StepRecord{
			Submodule: p.decl.Name,
			Path:      p.gl.Path,
			Step:      "init-config",
			Status:    StepApplied,
		})
		emitEvent(ctx, t.events, Event{
			Kind:      EventStepDone,
			Operation: "init",
			Submodule: p.decl.Name,
			Path:      p.gl.Path,
			Step:      "init-config",
		})
	}
	return res, nil
}

// AddOptions configures [Add].
type AddOptions struct {
	URL            string
	Path           string
	Name           string
	Branch         string
	ReferenceRepos []string
	RefBackend     gitdir.RefBackend
	Depth          int
	Filter         revision.ObjectFilter
	FilterSpec     string
	Force          bool
	Dissociate     bool
	WorktreeScope  bool
}

// DefaultAddOptions returns standard [AddOptions].
func DefaultAddOptions() AddOptions {
	return AddOptions{}
}

// AddResult reports the completed registration, repository location, and staged
// gitlink of [Add].
type AddResult struct {
	Submodule     string
	Path          string
	OriginalURL   string
	ResolvedURL   string
	Branch        string
	GitDir        string
	GitDirMapping string
	CommitID      object.ID
	ReusedInPlace bool
	ReusedGitDir  bool
	WroteActive   bool
	RecordedURLs  []string
	Steps         []StepRecord
}

func isAdmittedNonRelativeAddURL(raw string) bool {
	if strings.HasPrefix(raw, "/") {
		return true
	}
	return strings.Contains(raw, ":")
}

func checkIndexAddPathConflicts(idx *index.Index, subName, subPath string, force bool) error {
	if idx == nil {
		return nil
	}
	for _, ent := range idx.Entries() {
		if ent.Path == subPath || strings.HasPrefix(ent.Path, subPath+"/") || strings.HasPrefix(subPath, ent.Path+"/") {
			if !force {
				return &rulesub.LifecycleRefusedError{
					Submodule: subName,
					Check:     "index-exists",
					Path:      subPath,
					Detail:    fmt.Sprintf("path %q already exists in the index", ent.Path),
				}
			}
			if ent.Path != subPath || ent.Stage != index.StageMerged || ent.Mode != object.ModeGitlink {
				return &rulesub.LifecycleRefusedError{
					Submodule: subName,
					Check:     "index-non-gitlink",
					Path:      subPath,
					Detail:    fmt.Sprintf("path %q already exists in the index and is not a stage-0 gitlink", ent.Path),
				}
			}
		}
	}
	return nil
}

// Add registers and populates a submodule at `opts.Path`, staging its gitlink
// and `.gitmodules` entry in the parent index without moving parent `HEAD`.
func Add(ctx context.Context, t Target, opts AddOptions) (AddResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Add is misuse")
	}

	// Derive/normalize path & name and run prospective declaration safety BEFORE
	// cancellation.
	var subPath string
	if opts.Path == "" {
		derived, dErr := rulesub.DefaultPathFromURL(opts.URL)
		if dErr != nil {
			if cause, ok := rulesub.CheckURL(opts.URL); !ok {
				return AddResult{}, &rulesub.UnsafeDeclarationError{
					URL:    opts.URL,
					Cause:  cause,
					Detail: fmt.Sprintf("unsafe submodule URL (%s)", cause),
				}
			}
			return AddResult{}, dErr
		}
		norm, nErr := normalizeRelativeSubmodulePath(derived, "submodule-add", opts.Name, opts.URL)
		if nErr != nil {
			return AddResult{}, nErr
		}
		subPath = norm
	} else {
		norm, nErr := normalizeRelativeSubmodulePath(opts.Path, "submodule-add", opts.Name, opts.URL)
		if nErr != nil {
			return AddResult{}, nErr
		}
		subPath = norm
	}
	subName := opts.Name
	if subName == "" {
		subName = subPath
	}

	if cause, ok := rulesub.CheckName(subName); !ok {
		return AddResult{}, &rulesub.UnsafeDeclarationError{
			Submodule: subName,
			Path:      subPath,
			URL:       opts.URL,
			Cause:     cause,
			Detail:    fmt.Sprintf("unsafe submodule name (%s)", cause),
		}
	}
	if cause, ok := rulesub.CheckURL(opts.URL); !ok {
		return AddResult{}, &rulesub.UnsafeDeclarationError{
			Submodule: subName,
			Path:      subPath,
			URL:       opts.URL,
			Cause:     cause,
			Detail:    fmt.Sprintf("unsafe submodule URL (%s)", cause),
		}
	}
	if opts.Depth < 0 {
		return AddResult{}, &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     "depth",
			Path:      subPath,
			Value:     strconv.Itoa(opts.Depth),
			Detail:    "Depth must not be negative",
		}
	}
	if opts.RefBackend != gitdir.RefBackendUnset && !opts.RefBackend.Valid() {
		return AddResult{}, &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     "ref-storage",
			Path:      subPath,
			Value:     opts.RefBackend.String(),
			Detail:    "invalid RefBackend",
		}
	}
	if _, fltErr := resolveSubmoduleFilterSpec(opts.Filter, opts.FilterSpec, subName, subPath); fltErr != nil {
		return AddResult{}, fltErr
	}

	if err := t.checkValid("Add", true); err != nil {
		return AddResult{}, err
	}
	cfgStore, err := t.requireConfigStore("submodule.Add")
	if err != nil {
		return AddResult{}, err
	}
	if t.resolver == nil {
		return AddResult{}, &object.CapabilityUnavailableError{
			Capability: "submodule.Resolver",
			Subject:    "submodule.Add",
		}
	}
	if t.wt.Workspace() == nil {
		return AddResult{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    "submodule.Add",
		}
	}
	persister, err := t.requireObjectPersister("submodule.Add")
	if err != nil {
		return AddResult{}, err
	}

	// Check symlink component on subPath ahead of cancellation.
	if err := t.checkWorkspaceSymlinkSafety(subName, subPath); err != nil {
		return AddResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return AddResult{}, err
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return AddResult{}, err
	}
	defer releaseOp()

	// Resolve URL and check URL policy.
	var (
		resolvedURL    string
		childRemoteURL string
		urlOrigin      urlpolicy.Origin
	)
	if rulesub.IsRelativeURL(opts.URL) {
		var uErr error
		resolvedURL, urlOrigin, uErr = t.resolveEffectiveSubmoduleURL(ctx, opts.URL, subPath, false)
		if uErr != nil {
			return AddResult{}, uErr
		}
		childRemoteURL, _, uErr = t.resolveEffectiveSubmoduleURL(ctx, opts.URL, subPath, true)
		if uErr != nil {
			return AddResult{}, uErr
		}
	} else {
		if !isAdmittedNonRelativeAddURL(opts.URL) {
			return AddResult{}, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "add-url",
				Path:      subPath,
				Value:     opts.URL,
				Detail:    "relative URL must start with './' or '../'",
			}
		}
		resolvedURL = opts.URL
		childRemoteURL = opts.URL
		urlOrigin = urlpolicy.Origin{
			Kind:   urlpolicy.OriginSubmodule,
			Source: "submodule.Add",
		}
	}
	if err := t.checkURLAllowed(ctx, resolvedURL, urlOrigin); err != nil {
		return AddResult{}, err
	}

	// Check index & `.gitmodules` preconditions.
	idx, err := t.readIndex(ctx)
	if err != nil {
		return AddResult{}, err
	}
	if hasUnmergedGitmodules(idx) {
		return AddResult{}, &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     "gitmodules-unmerged",
			Path:      ".gitmodules",
			Detail:    "cannot edit unmerged .gitmodules",
		}
	}
	rawGitmodules, gmExists, err := readWorkspaceGitmodules(ctx, t.wt.Workspace())
	if err != nil {
		return AddResult{}, err
	}
	if _, trackedGM := idx.EntryStage(".gitmodules", index.StageMerged); trackedGM && !gmExists {
		return AddResult{}, &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     "gitmodules-absent",
			Path:      ".gitmodules",
			Detail:    "tracked .gitmodules is missing from workspace",
		}
	}

	if !opts.Force && t.wt.Ignore() != nil {
		ignored, igErr := t.wt.Ignore().IsIgnored(ctx, subPath, true)
		if igErr != nil {
			return AddResult{}, igErr
		}
		if ignored {
			return AddResult{}, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "ignored-path",
				Path:      subPath,
				Detail:    "submodule path is ignored; pass Force to add anyway",
			}
		}
	}

	if err := checkIndexAddPathConflicts(idx, subName, subPath, opts.Force); err != nil {
		return AddResult{}, err
	}

	declSet, err := rulesub.ParseDeclarations(rawGitmodules, rulesub.ParseOptions{})
	if err != nil {
		return AddResult{}, err
	}
	flags, err := cfgStore.ReadLayoutFlags(ctx)
	if err != nil {
		return AddResult{}, err
	}
	subPathCfg := flags.SubmodulePathConfig
	caseFold := t.caseFold || flags.IgnoreCase
	allMappings, err := cfgStore.ListGitDirs(ctx)
	if err != nil {
		return AddResult{}, err
	}

	if existingDecl, exists := declSet.ByName(subName); exists && existingDecl.Path != subPath {
		if !opts.Force {
			return AddResult{}, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "duplicate-name",
				Path:      subPath,
				Value:     existingDecl.Path,
				Detail:    fmt.Sprintf("submodule name %q is already used for path %q", subName, existingDecl.Path),
			}
		}
		baseName := subName
		for n := 1; ; n++ {
			candName := baseName + strconv.Itoa(n)
			if d, ok := declSet.ByName(candName); ok && d.Path != subPath {
				continue
			}
			if _, ok := allMappings[candName]; ok {
				continue
			}
			if _, ok := rulesub.CheckName(candName); !ok {
				continue
			}
			subName = candName
			break
		}
	}

	// Prevalidate `.gitmodules` edit in memory before any filesystem/config write!
	if _, err := rulesub.SetDeclaration(ctx, rawGitmodules, rulesub.DeclarationEdit{
		Name:   subName,
		Path:   subPath,
		URL:    opts.URL,
		Branch: opts.Branch,
	}); err != nil {
		return AddResult{}, err
	}

	// Determine effective probe mapping BEFORE writing config so retained-gitdir
	// refusals never mutate parent configuration.
	probeReq := ResolveRequest{
		Name:                subName,
		HasDeclaration:      true,
		Path:                subPath,
		ForWrite:            true,
		SubmodulePathConfig: subPathCfg,
		AllMappings:         allMappings,
		CaseFold:            caseFold,
	}
	if subPathCfg {
		m, orig, hasMap, mErr := t.lookupConfiguredGitDir(ctx, subName, true, allMappings, false)
		if mErr != nil {
			return AddResult{}, mErr
		}
		if hasMap {
			probeReq.ConfiguredMapping = opt.Of(m)
			probeReq.MappingOrigin = orig
		} else {
			sel, ok := t.resolver.(DefaultGitDirSelector)
			if !ok || sel == nil {
				return AddResult{}, &object.CapabilityUnavailableError{
					Capability: "submodule.DefaultGitDirSelector",
					Subject:    subName,
				}
			}
			_, selMap, _, sErr := sel.SelectDefaultGitDirMapping(ctx, subName, t.format(), allMappings, caseFold)
			if sErr != nil {
				return AddResult{}, sErr
			}
			probeReq.ConfiguredMapping = opt.Of(selMap)
		}
	}

	probeHandle, err := t.resolver.ResolveSubmodule(ctx, probeReq)
	if err != nil {
		return AddResult{}, err
	}
	if err := probeHandle.CheckForeign(ctx); err != nil {
		return AddResult{}, err
	}

	var (
		preCheckedCommit     object.ID
		recordedRetainedURLs []string
		cloneBranch          string
	)
	if probeHandle.PathExists() {
		if !probeHandle.PathIsDir() {
			return AddResult{}, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "path-obstruction",
				Path:      subPath,
				Detail:    "existing non-directory obstructs submodule path",
			}
		}
		if !probeHandle.Populated() {
			return AddResult{}, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "existing-directory",
				Path:      subPath,
				Detail:    "existing directory at submodule path is not a populated non-bare repository",
			}
		}
		cRepo, cWT, closeChild, oErr := probeHandle.Open(ctx)
		if oErr != nil {
			return AddResult{}, oErr
		}
		if cRepo.Format() != t.format() {
			callCloser(closeChild)
			return AddResult{}, &object.FormatMismatchError{
				Expected: t.format(),
				Actual:   cRepo.Format(),
			}
		}
		if cWT == nil {
			callCloser(closeChild)
			return AddResult{}, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "existing-bare-repository",
				Path:      subPath,
				Detail:    "existing directory at submodule path holds a bare repository",
			}
		}
		hRef := effectiveChildHeadRef(cRepo, cWT)
		hRes, hErr := reference.Resolve(ctx, cRepo.References(), hRef)
		callCloser(closeChild)
		if hErr != nil || hRes.Unborn || hRes.ID.IsAbsent() {
			return AddResult{}, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "child-unborn-head",
				Path:      subPath,
				Detail:    "existing repository at submodule path has no checked-out commit",
			}
		}
		preCheckedCommit = hRes.ID
	} else {
		if probeHandle.RetainedGitDirExists() {
			remMap, _, rErr := probeHandle.ReadRemotes(ctx)
			if rErr != nil {
				return AddResult{}, rErr
			}
			for _, uList := range remMap {
				recordedRetainedURLs = append(recordedRetainedURLs, uList...)
			}
			slices.Sort(recordedRetainedURLs)
			if !opts.Force {
				return AddResult{
					Submodule:    subName,
					Path:         subPath,
					OriginalURL:  opts.URL,
					ResolvedURL:  resolvedURL,
					Branch:       opts.Branch,
					RecordedURLs: recordedRetainedURLs,
				}, &rulesub.LifecycleRefusedError{
					Submodule:      subName,
					Check:          "retained-gitdir",
					Path:           subPath,
					RepositoryPath: childGitDirPath(probeHandle),
					Value:          resolvedURL,
					Detail:         fmt.Sprintf("a git directory for %q is found locally with remote(s) %v (proposed %q); pass Force to reuse", subName, recordedRetainedURLs, resolvedURL),
				}
			}
			retRepo, retWT, closeRet, oErr := probeHandle.Open(ctx)
			if oErr != nil {
				return AddResult{}, oErr
			}
			if retRepo.Format() != t.format() {
				callCloser(closeRet)
				return AddResult{}, &object.FormatMismatchError{
					Expected: t.format(),
					Actual:   retRepo.Format(),
				}
			}
			hRes, hErr := reference.Resolve(ctx, retRepo.References(), effectiveChildHeadRef(retRepo, retWT))
			callCloser(closeRet)
			if hErr != nil || hRes.Unborn || hRes.ID.IsAbsent() {
				return AddResult{}, &rulesub.LifecycleRefusedError{
					Submodule: subName,
					Check:     "retained-unborn-head",
					Path:      subPath,
					Detail:    "retained submodule repository has no commit at HEAD",
				}
			}
		} else {
			if err := probeHandle.CheckCreationOverlap(ctx); err != nil {
				return AddResult{}, err
			}
			cloneBranch = opts.Branch
			if cloneBranch == "." {
				pBr, bErr := t.currentBranch(ctx)
				if bErr != nil {
					return AddResult{}, bErr
				}
				if pBr.IsZero() {
					return AddResult{}, &rulesub.LifecycleRefusedError{
						Submodule: subName,
						Check:     "add-branch-dot",
						Path:      subPath,
						Detail:    "submodule branch is '.' while superproject HEAD is detached",
					}
				}
				cloneBranch, _ = strings.CutPrefix(pBr.String(), "refs/heads/")
			}
		}
		if !probeHandle.RetainedGitDirExists() && t.cloner == nil {
			return AddResult{}, &object.CapabilityUnavailableError{
				Capability: "submodule.Cloner",
				Subject:    subName,
			}
		}
	}

	// Step 1: Initialise gitdir mapping when `subPathCfg` is true.
	var res AddResult
	res.Submodule = subName
	res.Path = subPath
	res.OriginalURL = opts.URL
	res.ResolvedURL = resolvedURL
	res.Branch = opts.Branch
	res.RecordedURLs = recordedRetainedURLs

	if subPathCfg {
		gitDirMapping, _, mErr := ensureSubmoduleGitDirMapping(ctx, t, cfgStore, subName, subPath, opts.WorktreeScope, true, caseFold)
		if mErr != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "init-gitdir", Status: StepFailed, Detail: mErr.Error()})
			return res, mErr
		}
		res.GitDirMapping = gitDirMapping
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "init-gitdir", Status: StepApplied})

		allMappings, err = cfgStore.ListGitDirs(ctx)
		if err != nil {
			return res, err
		}
		mVal, mOrig, _, lErr := t.lookupConfiguredGitDir(ctx, subName, true, allMappings, true)
		if lErr != nil {
			return res, lErr
		}
		probeHandle, err = t.resolver.ResolveSubmodule(ctx, ResolveRequest{
			Name:                subName,
			HasDeclaration:      true,
			Path:                subPath,
			ForWrite:            true,
			SubmodulePathConfig: true,
			ConfiguredMapping:   opt.Of(mVal),
			MappingOrigin:       mOrig,
			AllMappings:         allMappings,
			CaseFold:            caseFold,
		})
		if err != nil {
			return res, err
		}
		if err := probeHandle.CheckForeign(ctx); err != nil {
			return res, err
		}
	}

	// Step 2: Reuse or materialize child repository.
	waitBound := t.effectiveWaitBound()
	switch {
	case probeHandle.Populated():
		res.CommitID = preCheckedCommit
		actualGitDir := cmp.Or(childGitDirPath(probeHandle), childWorktreePath(probeHandle))
		if childInPlaceGitDir(probeHandle) {
			actualGitDir = cmp.Or(childExpectedInPlaceGitDir(probeHandle), actualGitDir)
		} else if popHandle, pErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
			Path:        subPath,
			ForWrite:    false,
			AllMappings: allMappings,
			CaseFold:    caseFold,
		}); pErr == nil && popHandle != nil && childGitDirPath(popHandle) != "" {
			actualGitDir = childGitDirPath(popHandle)
		}
		res.GitDir = actualGitDir
		res.ReusedInPlace = childInPlaceGitDir(probeHandle)
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "reuse-populated", Status: StepApplied})

	case probeHandle.RetainedGitDirExists():
		res.ReusedGitDir = true
		res.GitDir = childGitDirPath(probeHandle)
		if _, err := probeHandle.DepopulateWorktree(ctx, true); err != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "reactivate-gitdir", Status: StepFailed, Detail: err.Error()})
			return res, err
		}
		if err := childWriteAbsorbedLinks(ctx, probeHandle, subPath, waitBound); err != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "write-links", Status: StepFailed, Detail: err.Error()})
			return res, err
		}
		reHandle, rErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
			Name:           subName,
			HasDeclaration: true,
			Path:           subPath,
			CaseFold:       caseFold,
		})
		if rErr != nil {
			return res, rErr
		}
		cRepo, cWT, closeChild, oErr := reHandle.Open(ctx)
		if oErr != nil {
			return res, oErr
		}
		if cRepo.Format() != t.format() {
			callCloser(closeChild)
			return res, &object.FormatMismatchError{
				Expected: t.format(),
				Actual:   cRepo.Format(),
			}
		}
		hRes, hErr := reference.Resolve(ctx, cRepo.References(), effectiveChildHeadRef(cRepo, cWT))
		if hErr != nil || hRes.Unborn || hRes.ID.IsAbsent() {
			callCloser(closeChild)
			return res, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "retained-unborn-head",
				Path:      subPath,
				Detail:    "retained submodule repository has no commit at HEAD",
			}
		}
		if cWT != nil {
			childCtx, releaseChildOp, holdErr := cWT.HoldOperation(ctx, waitBound)
			if holdErr != nil {
				callCloser(closeChild)
				return res, holdErr
			}
			cObj, cErr := cRepo.Objects().Object(childCtx, hRes.ID)
			if cErr != nil {
				releaseChildOp()
				callCloser(closeChild)
				return res, cErr
			}
			cCommit, ok := cObj.(object.Commit)
			if !ok {
				releaseChildOp()
				callCloser(closeChild)
				return res, &rulesub.LifecycleRefusedError{
					Submodule: subName,
					Check:     "retained-non-commit-head",
					Path:      subPath,
					Detail:    "retained submodule HEAD does not resolve to a commit",
				}
			}
			cTree, tErr := cCommit.Tree(childCtx)
			if tErr != nil {
				releaseChildOp()
				callCloser(closeChild)
				res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "reactivate-gitdir", Status: StepFailed, Detail: tErr.Error()})
				return res, tErr
			}
			co := worktree.DefaultCheckoutOptions()
			co.Mode = worktree.CheckoutReset
			co.TargetTree = cTree
			co.AllowOverwriteAll = true
			if _, coErr := cWT.Checkout(childCtx, co); coErr != nil {
				releaseChildOp()
				callCloser(closeChild)
				res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "reactivate-gitdir", Status: StepFailed, Detail: coErr.Error()})
				return res, coErr
			}
			releaseChildOp()
		}
		callCloser(closeChild)
		res.CommitID = hRes.ID
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "reactivate-gitdir", Status: StepApplied})

	default:
		res.GitDir = childGitDirPath(probeHandle)
		clonedRepo, closeCloned, cErr := t.cloner.CloneSubmodule(ctx, CloneRequest{
			Submodule:      subName,
			Path:           subPath,
			Child:          probeHandle,
			URL:            resolvedURL,
			ChildRemoteURL: childRemoteURL,
			URLOrigin:      urlOrigin,
			URLPolicy:      t.urlPolicy,
			SchemePolicy:   t.schemePolicy,
			GitDir:         childGitDirPath(probeHandle),
			WorktreeDir:    childWorktreePath(probeHandle),
			Branch:         cloneBranch,
			ReferenceRepos: slices.Clone(opts.ReferenceRepos),
			Dissociate:     opts.Dissociate,
			Format:         t.format(),
			RefBackend:     opts.RefBackend,
			Depth:          opts.Depth,
			Filter:         opts.Filter,
			FilterSpec:     opts.FilterSpec,
			LockWaitBound:  opt.Of(t.effectiveWaitBound()),
		})
		if cErr != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "clone", Status: StepFailed, Detail: cErr.Error()})
			return res, cErr
		}
		if clonedRepo.Format() != t.format() {
			callCloser(closeCloned)
			return res, &object.FormatMismatchError{
				Expected: t.format(),
				Actual:   clonedRepo.Format(),
			}
		}
		hRes, hErr := reference.Resolve(ctx, clonedRepo.References(), effectiveChildHeadRef(clonedRepo, nil))
		callCloser(closeCloned)
		if hErr != nil || hRes.Unborn || hRes.ID.IsAbsent() {
			return res, &rulesub.LifecycleRefusedError{
				Submodule: subName,
				Check:     "cloned-unborn-head",
				Path:      subPath,
				Detail:    "cloned submodule repository has no checked-out commit",
			}
		}
		res.CommitID = hRes.ID
		if lErr := childWriteAbsorbedLinks(ctx, probeHandle, subPath, waitBound); lErr != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "write-links", Status: StepFailed, Detail: lErr.Error()})
			return res, lErr
		}
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "clone", Status: StepApplied})
	}

	if cErr := ctx.Err(); cErr != nil {
		return res, cErr
	}

	if t.wt.IndexStore() == nil {
		return res, &object.CapabilityUnavailableError{
			Capability: "index.Store",
			Subject:    "submodule.Add",
		}
	}

	// Acquire `index.lock` and revalidate `.gitmodules` and index entries right
	// before writing `.gitmodules`, parent config, and staging entries.
	lease, lErr := t.wt.IndexStore().LockIndex(ctx, waitBound)
	if lErr != nil {
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "stage-index", Status: StepFailed, Detail: lErr.Error()})
		return res, lErr
	}
	committed := false
	defer func() {
		if !committed {
			_ = lease.Rollback()
		}
	}()

	workIdx := index.New(t.format())
	if snap := lease.Snapshot(); snap.Index != nil {
		workIdx = snap.Index.Clone()
	}
	if validator := t.wt.PathValidator(); validator != nil && workIdx.Validator() == nil {
		workIdx.SetValidator(validator)
	}
	if hasUnmergedGitmodules(workIdx) {
		return res, &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     "gitmodules-unmerged",
			Path:      ".gitmodules",
			Detail:    "cannot edit unmerged .gitmodules",
		}
	}
	if err := checkIndexAddPathConflicts(workIdx, subName, subPath, opts.Force); err != nil {
		return res, err
	}
	freshGM, freshExists, gmErr := readWorkspaceGitmodules(ctx, t.wt.Workspace())
	if gmErr != nil {
		return res, gmErr
	}
	if _, trackedGM := workIdx.EntryStage(".gitmodules", index.StageMerged); trackedGM && !freshExists {
		return res, &rulesub.LifecycleRefusedError{
			Submodule: subName,
			Check:     "gitmodules-absent",
			Path:      ".gitmodules",
			Detail:    "tracked .gitmodules is missing from workspace",
		}
	}
	editedGM, err := rulesub.SetDeclaration(ctx, freshGM, rulesub.DeclarationEdit{
		Name:   subName,
		Path:   subPath,
		URL:    opts.URL,
		Branch: opts.Branch,
	})
	if err != nil {
		return res, err
	}

	// Step 3: Write `.gitmodules` in workspace.
	if err := writeWorkspaceGitmodules(ctx, t.wt.Workspace(), editedGM); err != nil {
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "write-gitmodules", Status: StepFailed, Detail: err.Error()})
		return res, err
	}
	res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "write-gitmodules", Status: StepApplied})

	// Step 4: Set local `submodule.<name>.url` and conditional
	// `submodule.<name>.active=true`.
	hasPat, patMatched, err := cfgStore.MatchesAddActive(ctx, subPath)
	if err != nil {
		return res, err
	}
	needActive := !hasPat || !patMatched
	addPatch := rulesub.ValuesPatch{
		Name:          subName,
		WorktreeScope: opts.WorktreeScope,
		URL:           opt.Of(resolvedURL),
		WaitBound:     waitBound,
	}
	if needActive {
		addPatch.Active = opt.ToggleTrue
	}
	if err := cfgStore.SetSubmoduleValues(ctx, addPatch); err != nil {
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "write-config", Status: StepFailed, Detail: err.Error()})
		return res, err
	}
	res.WroteActive = needActive
	res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "write-config", Status: StepApplied})

	// Step 5: Persist `.gitmodules` blob and atomically stage both gitlink and
	// `.gitmodules`.
	gmBlob, err := object.NewBlob(ctx, t.format(), object.NewBytesContent(editedGM))
	if err != nil {
		return res, err
	}
	if err := persister.Persist(ctx, gmBlob); err != nil {
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "persist-gitmodules", Status: StepFailed, Detail: err.Error()})
		return res, err
	}
	gmMode := object.ModeRegular
	if curGM, ok := workIdx.EntryStage(".gitmodules", index.StageMerged); ok && curGM.Mode.Valid() {
		gmMode = curGM.Mode
	}
	for _, e := range []index.Entry{
		{
			Path:  subPath,
			Mode:  object.ModeGitlink,
			ID:    res.CommitID,
			Stage: index.StageMerged,
		},
		{
			Path:  ".gitmodules",
			Mode:  gmMode,
			ID:    gmBlob.ID(),
			Stage: index.StageMerged,
		},
	} {
		if _, sErr := workIdx.SetWithOptions(e, index.SetOptions{
			ReplaceDirectoryFile: opts.Force,
			KeepStat:             false,
		}); sErr != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "stage-index", Status: StepFailed, Detail: sErr.Error()})
			return res, sErr
		}
	}
	if _, cErr := lease.Commit(ctx, workIdx); cErr != nil {
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "stage-index", Status: StepFailed, Detail: cErr.Error()})
		return res, cErr
	}
	committed = true
	res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: subPath, Step: "stage-index", Status: StepApplied})
	return res, nil
}

// DeinitOptions configures [Deinit].
type DeinitOptions struct {
	Paths         []string
	Selector      diff.Selector
	All           bool
	Force         bool
	WorktreeScope bool
	Declarations  DeclarationSource
}

// DefaultDeinitOptions returns standard [DeinitOptions].
func DefaultDeinitOptions() DeinitOptions {
	return DeinitOptions{
		Declarations: SourceAuto,
	}
}

// DeinitRecord describes one submodule processed by [Deinit].
type DeinitRecord struct {
	Submodule      string
	Path           string
	SkippedMissing bool
	WasPopulated   bool
	Absorbed       bool
	RemovedPaths   []string
	RemovedConfig  bool
}

// DeinitResult reports all records and ordered steps of [Deinit].
type DeinitResult struct {
	Records []DeinitRecord
	Steps   []StepRecord
}

// Deinit depopulates selected submodule worktrees (absorbing any in-place
// `.git` directory first), leaves an empty directory at each path, unsets the
// retained child's `core.worktree`, and removes parent local
// `submodule.<name>.*` configuration while preserving `.gitmodules` and the
// parent index.
func Deinit(ctx context.Context, t Target, opts DeinitOptions) (DeinitResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in Deinit is misuse")
	}
	if !opts.Declarations.Valid() {
		return DeinitResult{}, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := validateSubmodulePathSelection(opts.Paths, opts.Selector); err != nil {
		return DeinitResult{}, err
	}
	hasExplicit := len(opts.Paths) > 0 || hasPathSelector(opts.Selector)
	if hasExplicit == opts.All {
		return DeinitResult{}, &rulesub.LifecycleRefusedError{
			Check:  "deinit-selection",
			Detail: "Deinit requires either explicit Paths/Selector or All=true, not neither or both",
		}
	}
	if err := t.checkValid("Deinit", true); err != nil {
		return DeinitResult{}, err
	}
	cfgStore, err := t.requireConfigStore("submodule.Deinit")
	if err != nil {
		return DeinitResult{}, err
	}
	if t.resolver == nil {
		return DeinitResult{}, &object.CapabilityUnavailableError{
			Capability: "submodule.Resolver",
			Subject:    "submodule.Deinit",
		}
	}

	// Safety-first declaration & workspace symlink check ahead of cancellation.
	bg := context.Background()
	if declSetPre, dErr := t.readDeclarations(bg, opts.Declarations); dErr == nil {
		if idxPre, iErr := t.readIndex(bg); iErr == nil {
			allGL := collectIndexGitlinks(idxPre)
			var checkGL []indexGitlink
			if opts.All {
				checkGL = allGL
			} else if sel, sErr := selectGitlinks(bg, allGL, opts.Paths, opts.Selector, t.attrs); sErr == nil {
				checkGL = sel
			}
			for _, gl := range checkGL {
				if d, ok := declSetPre.ByPath(gl.Path); ok {
					if !d.Safe() {
						return DeinitResult{}, checkDeclarationSafety(d)
					}
					if sErr := t.checkWorkspaceSymlinkSafety(d.Name, gl.Path); sErr != nil {
						return DeinitResult{}, sErr
					}
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return DeinitResult{}, err
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return DeinitResult{}, err
	}
	defer releaseOp()

	idx, err := t.readIndex(ctx)
	if err != nil {
		return DeinitResult{}, err
	}
	allGitlinks := collectIndexGitlinks(idx)
	var selected []indexGitlink
	if opts.All {
		selected = allGitlinks
	} else {
		selected, err = selectGitlinks(ctx, allGitlinks, opts.Paths, opts.Selector, t.attrs)
		if err != nil {
			return DeinitResult{}, err
		}
	}

	declSet, err := t.readDeclarations(ctx, opts.Declarations)
	if err != nil {
		return DeinitResult{}, err
	}
	_, headTree, hasHead, err := t.headCommitAndTree(ctx)
	if err != nil {
		return DeinitResult{}, err
	}
	headTreeMap := make(map[string]flatTreeEntry)
	if hasHead && headTree != nil {
		if err := flattenTreeEntries(ctx, t.objs, headTree, "", headTreeMap); err != nil {
			return DeinitResult{}, err
		}
	}
	flags, err := cfgStore.ReadLayoutFlags(ctx)
	if err != nil {
		return DeinitResult{}, err
	}
	subPathCfg := flags.SubmodulePathConfig
	caseFold := t.caseFold || flags.IgnoreCase
	allMappings, err := cfgStore.ListGitDirs(ctx)
	if err != nil {
		return DeinitResult{}, err
	}

	// Precheck safety and nonforced dirtiness BEFORE absorbing or mutating.
	type deinitItem struct {
		gl      indexGitlink
		decl    *rulesub.Declaration
		handle  ChildHandle
		skipped bool
	}
	var items []deinitItem
	for _, gl := range selected {
		decl, ok := declSet.ByPath(gl.Path)
		if !ok {
			items = append(items, deinitItem{gl: gl, skipped: true})
			continue
		}
		if err := checkDeclarationSafety(decl); err != nil {
			return DeinitResult{}, err
		}
		if err := t.checkWorkspaceSymlinkSafety(decl.Name, gl.Path); err != nil {
			return DeinitResult{}, err
		}
		req := ResolveRequest{
			Name:                decl.Name,
			HasDeclaration:      true,
			Path:                gl.Path,
			ForWrite:            false,
			SubmodulePathConfig: subPathCfg,
			AllMappings:         allMappings,
			CaseFold:            caseFold,
		}
		if subPathCfg {
			m, orig, hasMap, mErr := t.lookupConfiguredGitDir(ctx, decl.Name, true, allMappings, false)
			if mErr != nil {
				return DeinitResult{}, mErr
			}
			if hasMap {
				req.ConfiguredMapping = opt.Of(m)
				req.MappingOrigin = orig
			} else {
				// If unpopulated without a configured mapping under `submodulePathConfig`,
				// `ResolveSubmodule` would fail name-based lookup unless we resolve path-only
				// when no retained repository can be located without a mapping! Wait: check if
				// populated first via `ResolveSubmodule` ONLY if populated; if unpopulated and
				// `submodule.<name>.gitdir` is absent, deinit admits an already-depopulated
				// path.
				popH, pErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
					Path:     gl.Path,
					ForWrite: false,
					CaseFold: caseFold,
				})
				if pErr != nil {
					return DeinitResult{}, pErr
				}
				if popH == nil || !popH.Populated() {
					dCopy := decl
					items = append(items, deinitItem{gl: gl, decl: &dCopy, handle: popH})
					continue
				}
			}
		}
		h, rErr := t.resolver.ResolveSubmodule(ctx, req)
		if rErr != nil {
			return DeinitResult{}, rErr
		}
		if !opts.Force {
			if dErr := checkSubmoduleCleanForRemoval(ctx, gl, headTreeMap, h, false); dErr != nil {
				return DeinitResult{}, dErr
			}
		}
		dCopy := decl
		items = append(items, deinitItem{gl: gl, decl: &dCopy, handle: h})
	}

	waitBound := t.effectiveWaitBound()
	var res DeinitResult
	for i, it := range items {
		if cErr := ctx.Err(); cErr != nil {
			for _, rem := range items[i:] {
				name := ""
				if rem.decl != nil {
					name = rem.decl.Name
				}
				res.Steps = append(res.Steps, StepRecord{Submodule: name, Path: rem.gl.Path, Step: "deinit", Status: StepUnattempted})
			}
			return res, cErr
		}
		if it.skipped {
			res.Records = append(res.Records, DeinitRecord{
				Path:           it.gl.Path,
				SkippedMissing: true,
			})
			continue
		}

		subName := it.decl.Name
		rec := DeinitRecord{
			Submodule:    subName,
			Path:         it.gl.Path,
			WasPopulated: it.handle != nil && it.handle.Populated(),
		}

		// Absorb in-place child or descendants before depopulating.
		if it.handle != nil && it.handle.Populated() {
			needsAbsorb := childInPlaceGitDir(it.handle)
			if !needsAbsorb {
				if descs, dErr := childFindDescendants(ctx, it.handle); dErr == nil {
					for _, d := range descs {
						if d.InPlaceGitDir {
							needsAbsorb = true
							break
						}
					}
				}
			}
			if needsAbsorb {
				if _, aErr := Absorb(ctx, t, AbsorbOptions{
					Paths:        []string{it.gl.Path},
					Recursive:    true,
					Declarations: opts.Declarations,
				}); aErr != nil {
					res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: it.gl.Path, Step: "absorb", Status: StepFailed, Detail: aErr.Error()})
					return res, aErr
				}
				rec.Absorbed = true
				res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: it.gl.Path, Step: "absorb", Status: StepApplied})
				reH, rErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
					Name:           subName,
					HasDeclaration: true,
					Path:           it.gl.Path,
					CaseFold:       caseFold,
				})
				if rErr != nil {
					return res, rErr
				}
				it.handle = reH
			}
		}

		if it.handle != nil {
			removedPaths, dpErr := it.handle.DepopulateWorktree(ctx, true)
			if dpErr != nil {
				res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: it.gl.Path, Step: "depopulate", Status: StepFailed, Detail: dpErr.Error()})
				return res, dpErr
			}
			rec.RemovedPaths = removedPaths
			if rec.WasPopulated || it.handle.RetainedGitDirExists() {
				if wc, ok := it.handle.(WorktreeConfigChild); ok && wc != nil {
					if cwErr := wc.SetCoreWorktree(ctx, "", true, waitBound); cwErr != nil {
						res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: it.gl.Path, Step: "unset-core-worktree", Status: StepFailed, Detail: cwErr.Error()})
						return res, cwErr
					}
				}
			}
		}

		removedCfg, rmErr := cfgStore.RemoveSubmoduleSection(ctx, subName, opts.WorktreeScope, waitBound)
		if rmErr != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: it.gl.Path, Step: "remove-config", Status: StepFailed, Detail: rmErr.Error()})
			return res, rmErr
		}
		rec.RemovedConfig = removedCfg
		res.Records = append(res.Records, rec)
		res.Steps = append(res.Steps, StepRecord{Submodule: subName, Path: it.gl.Path, Step: "deinit", Status: StepApplied})
	}
	return res, nil
}

// SetURLOptions configures [SetURL].
type SetURLOptions struct {
	Path          string
	URL           string
	WorktreeScope bool
}

// DefaultSetURLOptions returns standard [SetURLOptions].
func DefaultSetURLOptions() SetURLOptions {
	return SetURLOptions{}
}

// SetURLResult reports the declaration edit and synchronization outcome of [SetURL].
type SetURLResult struct {
	Submodule string
	Path      string
	OldURL    string
	NewURL    string
	Sync      SyncResult
	Steps     []StepRecord
}

// SetURL validates and updates `submodule.<name>.url` in `.gitmodules` for one
// declared path and synchronizes local/child URLs under [Sync] without staging
// `.gitmodules`, cloning, or fetching.
func SetURL(ctx context.Context, t Target, opts SetURLOptions) (SetURLResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in SetURL is misuse")
	}
	cleanPath := strings.TrimSuffix(opts.Path, "/")
	if cause, ok := rulesub.CheckPath(cleanPath); !ok {
		return SetURLResult{}, &rulesub.UnsafeDeclarationError{
			Path:   cleanPath,
			URL:    opts.URL,
			Cause:  cause,
			Detail: fmt.Sprintf("unsafe submodule path (%s)", cause),
		}
	}
	if cause, ok := rulesub.CheckURL(opts.URL); !ok {
		return SetURLResult{}, &rulesub.UnsafeDeclarationError{
			Path:   cleanPath,
			URL:    opts.URL,
			Cause:  cause,
			Detail: fmt.Sprintf("unsafe submodule URL (%s)", cause),
		}
	}
	if err := t.checkValid("SetURL", true); err != nil {
		return SetURLResult{}, err
	}
	if _, err := t.requireConfigStore("submodule.SetURL"); err != nil {
		return SetURLResult{}, err
	}
	if t.wt.Workspace() == nil {
		return SetURLResult{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    "submodule.SetURL",
		}
	}

	// Read `.gitmodules` and run declaration + workspace symlink safety check ahead
	// of cancellation and writes.
	bg := context.Background()
	subNamePre := ""
	rawGM, gmExists, rErr := readWorkspaceGitmodules(bg, t.wt.Workspace())
	if rErr == nil && gmExists {
		if ds, pErr := rulesub.ParseDeclarations(rawGM, rulesub.ParseOptions{}); pErr == nil {
			if d, ok := ds.ByPath(cleanPath); ok {
				subNamePre = d.Name
				if !d.Safe() {
					return SetURLResult{}, checkDeclarationSafety(d)
				}
			}
		}
	}
	if cleanPath != "" {
		if err := t.checkWorkspaceSymlinkSafety(subNamePre, cleanPath); err != nil {
			return SetURLResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return SetURLResult{}, err
	}
	if cleanPath == "" {
		return SetURLResult{}, &rulesub.LifecycleRefusedError{
			Check:  "set-url-path",
			Detail: "submodule path must not be empty",
		}
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return SetURLResult{}, err
	}
	defer releaseOp()

	rawGM, gmExists, err = readWorkspaceGitmodules(ctx, t.wt.Workspace())
	if err != nil {
		return SetURLResult{}, err
	}
	if !gmExists {
		return SetURLResult{}, &rulesub.UndeclaredError{Path: cleanPath}
	}
	declSet, err := rulesub.ParseDeclarations(rawGM, rulesub.ParseOptions{})
	if err != nil {
		return SetURLResult{}, err
	}
	decl, ok := declSet.ByPath(cleanPath)
	if !ok {
		return SetURLResult{}, &rulesub.UndeclaredError{Path: cleanPath}
	}
	if err := checkDeclarationSafety(decl); err != nil {
		return SetURLResult{}, err
	}
	if err := t.checkWorkspaceSymlinkSafety(decl.Name, cleanPath); err != nil {
		return SetURLResult{}, err
	}

	edited, err := rulesub.SetDeclarationURL(ctx, rawGM, decl.Name, opts.URL)
	if err != nil {
		return SetURLResult{}, err
	}
	if err := writeWorkspaceGitmodules(ctx, t.wt.Workspace(), edited); err != nil {
		return SetURLResult{}, err
	}

	res := SetURLResult{
		Submodule: decl.Name,
		Path:      cleanPath,
		OldURL:    decl.URL,
		NewURL:    opts.URL,
		Steps: []StepRecord{
			{Submodule: decl.Name, Path: cleanPath, Step: "edit-gitmodules", Status: StepApplied},
		},
	}
	syncRes, sErr := Sync(ctx, t, SyncOptions{
		Paths:         []string{cleanPath},
		WorktreeScope: opts.WorktreeScope,
		Declarations:  SourceWorkspace,
	})
	res.Sync = syncRes
	if sErr != nil {
		res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: cleanPath, Step: "sync", Status: StepFailed, Detail: sErr.Error()})
		return res, sErr
	}
	res.Steps = append(res.Steps, StepRecord{Submodule: decl.Name, Path: cleanPath, Step: "sync", Status: StepApplied})
	return res, nil
}

// SetBranchOptions configures [SetBranch].
type SetBranchOptions struct {
	Path    string
	Branch  string
	Default bool
}

// DefaultSetBranchOptions returns standard [SetBranchOptions].
func DefaultSetBranchOptions() SetBranchOptions {
	return SetBranchOptions{}
}

// SetBranchResult reports the declaration edit applied by [SetBranch].
type SetBranchResult struct {
	Submodule string
	Path      string
	OldBranch string
	NewBranch string
	Default   bool
	Steps     []StepRecord
}

// SetBranch updates or removes `submodule.<name>.branch` in `.gitmodules` for
// one declared path without staging, fetching, or changing checkouts.
func SetBranch(ctx context.Context, t Target, opts SetBranchOptions) (SetBranchResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in SetBranch is misuse")
	}
	cleanPath := strings.TrimSuffix(opts.Path, "/")
	if cause, ok := rulesub.CheckPath(cleanPath); !ok {
		return SetBranchResult{}, &rulesub.UnsafeDeclarationError{
			Path:   cleanPath,
			Cause:  cause,
			Detail: fmt.Sprintf("unsafe submodule path (%s)", cause),
		}
	}
	if err := t.checkValid("SetBranch", true); err != nil {
		return SetBranchResult{}, err
	}
	if t.wt.Workspace() == nil {
		return SetBranchResult{}, &object.CapabilityUnavailableError{
			Capability: "worktree.Workspace",
			Subject:    "submodule.SetBranch",
		}
	}

	bg := context.Background()
	subNamePre := ""
	rawGM, gmExists, rErr := readWorkspaceGitmodules(bg, t.wt.Workspace())
	if rErr == nil && gmExists {
		if ds, pErr := rulesub.ParseDeclarations(rawGM, rulesub.ParseOptions{}); pErr == nil {
			if d, ok := ds.ByPath(cleanPath); ok {
				subNamePre = d.Name
				if !d.Safe() {
					return SetBranchResult{}, checkDeclarationSafety(d)
				}
			}
		}
	}
	if cleanPath != "" {
		if err := t.checkWorkspaceSymlinkSafety(subNamePre, cleanPath); err != nil {
			return SetBranchResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return SetBranchResult{}, err
	}
	if cleanPath == "" {
		return SetBranchResult{}, &rulesub.LifecycleRefusedError{
			Check:  "set-branch-path",
			Detail: "submodule path must not be empty",
		}
	}
	if (opts.Branch != "") == opts.Default {
		return SetBranchResult{}, &rulesub.LifecycleRefusedError{
			Check:  "set-branch-options",
			Path:   cleanPath,
			Value:  opts.Branch,
			Detail: "SetBranch requires exactly one of non-empty Branch or Default=true",
		}
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return SetBranchResult{}, err
	}
	defer releaseOp()

	rawGM, gmExists, err = readWorkspaceGitmodules(ctx, t.wt.Workspace())
	if err != nil {
		return SetBranchResult{}, err
	}
	if !gmExists {
		return SetBranchResult{}, &rulesub.UndeclaredError{Path: cleanPath}
	}
	declSet, err := rulesub.ParseDeclarations(rawGM, rulesub.ParseOptions{})
	if err != nil {
		return SetBranchResult{}, err
	}
	decl, ok := declSet.ByPath(cleanPath)
	if !ok {
		return SetBranchResult{}, &rulesub.UndeclaredError{Path: cleanPath}
	}
	if err := checkDeclarationSafety(decl); err != nil {
		return SetBranchResult{}, err
	}
	if err := t.checkWorkspaceSymlinkSafety(decl.Name, cleanPath); err != nil {
		return SetBranchResult{}, err
	}

	edited, err := rulesub.SetDeclarationBranch(ctx, rawGM, decl.Name, opts.Branch, opts.Default)
	if err != nil {
		return SetBranchResult{}, err
	}
	if err := writeWorkspaceGitmodules(ctx, t.wt.Workspace(), edited); err != nil {
		return SetBranchResult{}, err
	}
	return SetBranchResult{
		Submodule: decl.Name,
		Path:      cleanPath,
		OldBranch: decl.Branch,
		NewBranch: opts.Branch,
		Default:   opts.Default,
		Steps: []StepRecord{
			{Submodule: decl.Name, Path: cleanPath, Step: "set-branch", Status: StepApplied},
		},
	}, nil
}

// MigrateOptions configures [MigrateGitDirs].
type MigrateOptions struct {
	Names        []string
	Declarations DeclarationSource
}

// DefaultMigrateOptions returns standard [MigrateOptions].
func DefaultMigrateOptions() MigrateOptions {
	return MigrateOptions{
		Declarations: SourceAuto,
	}
}

// MigrateResult reports the completed and unattempted names of
// [MigrateGitDirs].
type MigrateResult struct {
	CompletedNames   []string
	PreservedNames   []string
	UnattemptedNames []string
	Mappings         map[string]string
	ExtensionEnabled bool
	Steps            []StepRecord
}

// MigrateGitDirs prevalidates version-1 extensions, records
// `.git/modules/<name>` mappings for legacy submodule repositories, and
// atomically enables `core.repositoryformatversion=1` and
// `extensions.submodulePathConfig=true`.
func MigrateGitDirs(ctx context.Context, t Target, opts MigrateOptions) (MigrateResult, error) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in MigrateGitDirs is misuse")
	}
	if !opts.Declarations.Valid() {
		return MigrateResult{}, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  opts.Declarations.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	if err := t.checkValid("MigrateGitDirs", false); err != nil {
		return MigrateResult{}, err
	}
	cfgStore, err := t.requireConfigStore("submodule.MigrateGitDirs")
	if err != nil {
		return MigrateResult{}, err
	}
	if t.resolver == nil {
		return MigrateResult{}, &object.CapabilityUnavailableError{
			Capability: "submodule.Resolver",
			Subject:    "submodule.MigrateGitDirs",
		}
	}

	// Safety-first on declarations ahead of cancellation.
	bg := context.Background()
	if dsPre, dErr := t.readDeclarations(bg, opts.Declarations); dErr == nil {
		for _, d := range dsPre.Declarations() {
			if len(opts.Names) == 0 || slices.Contains(opts.Names, d.Name) {
				if !d.Safe() {
					return MigrateResult{}, checkDeclarationSafety(d)
				}
				if sErr := t.checkWorkspaceSymlinkSafety(d.Name, d.Path); sErr != nil {
					return MigrateResult{}, sErr
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return MigrateResult{}, err
	}

	ctx, releaseOp, err := t.holdParentOperation(ctx)
	if err != nil {
		return MigrateResult{}, err
	}
	defer releaseOp()

	// Step 1: Prevalidate resulting version-1 extension set BEFORE any write.
	if err := cfgStore.PrecheckSubmodulePathConfigMigration(ctx); err != nil {
		return MigrateResult{}, err
	}

	declSet, err := t.readDeclarations(ctx, opts.Declarations)
	if err != nil {
		return MigrateResult{}, err
	}
	scanner, ok := t.resolver.(LegacyModuleScanner)
	if !ok || scanner == nil {
		return MigrateResult{}, &object.CapabilityUnavailableError{
			Capability: "submodule.LegacyModuleScanner",
			Subject:    "submodule.MigrateGitDirs",
		}
	}
	_, existingRepos, err := scanner.ScanLegacyModules(ctx)
	if err != nil {
		return MigrateResult{}, err
	}
	existingMappings, err := cfgStore.ListGitDirs(ctx)
	if err != nil {
		return MigrateResult{}, err
	}
	flags, err := cfgStore.ReadLayoutFlags(ctx)
	if err != nil {
		return MigrateResult{}, err
	}
	caseFold := t.caseFold || flags.IgnoreCase

	// Determine candidate declaration names to migrate, refusing incomplete
	// selections that omit any declared submodule lacking an already-admitted
	// mapping or any existing legacy `modules/<repo>`.
	var selectedNames []string
	if len(opts.Names) > 0 {
		for _, nm := range opts.Names {
			d, ok := declSet.ByName(nm)
			if !ok {
				return MigrateResult{}, &rulesub.UndeclaredError{Submodule: nm}
			}
			if err := checkDeclarationSafety(d); err != nil {
				return MigrateResult{}, err
			}
			if !slices.Contains(selectedNames, nm) {
				selectedNames = append(selectedNames, nm)
			}
		}
		// Any omitted declaration must ALREADY have an admitted mapping in `existingMappings`!
		for _, d := range declSet.Declarations() {
			if slices.Contains(selectedNames, d.Name) {
				continue
			}
			if _, hasMap := existingMappings[d.Name]; !hasMap {
				return MigrateResult{}, &rulesub.LifecycleRefusedError{
					Submodule: d.Name,
					Check:     "migrate-incomplete",
					Value:     d.Name,
					Detail:    fmt.Sprintf("declared submodule %q is omitted from selection and has no existing gitdir mapping", d.Name),
				}
			}
			if err := checkDeclarationSafety(d); err != nil {
				return MigrateResult{}, err
			}
			selectedNames = append(selectedNames, d.Name)
		}
	} else {
		for _, d := range declSet.Declarations() {
			if err := checkDeclarationSafety(d); err != nil {
				return MigrateResult{}, err
			}
			if !slices.Contains(selectedNames, d.Name) {
				selectedNames = append(selectedNames, d.Name)
			}
		}
	}

	for _, repoRel := range existingRepos {
		if !slices.Contains(selectedNames, repoRel) {
			return MigrateResult{}, &rulesub.LifecycleRefusedError{
				Submodule: repoRel,
				Check:     "migrate-incomplete",
				Value:     repoRel,
				Detail:    fmt.Sprintf("legacy module repository %q is not covered by selected submodule declarations", repoRel),
			}
		}
	}

	// Precheck every selected name's default string `.git/modules/<name>` or
	// existing mapping BEFORE any write.
	type migratePlan struct {
		name     string
		path     string
		mapping  string
		preserve bool
	}
	planned := make([]migratePlan, 0, len(selectedNames))
	proposedAll := make(map[string]string, len(existingMappings)+len(selectedNames))
	for k, v := range existingMappings {
		proposedAll[k] = v
	}
	for _, nm := range selectedNames {
		d, hasD := declSet.ByName(nm)
		subPath := ""
		if hasD {
			subPath = d.Path
		}
		legacyH, lErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
			Name:                nm,
			HasDeclaration:      true,
			Path:                subPath,
			ForWrite:            true,
			SubmodulePathConfig: false,
			CaseFold:            caseFold,
		})
		if lErr != nil {
			return MigrateResult{}, lErr
		}
		legacyGitDir := childCanonicalGitDir(legacyH)

		if _, hasEx := existingMappings[nm]; hasEx {
			exMap, exOrig, _, mErr := t.lookupConfiguredGitDir(ctx, nm, true, existingMappings, true)
			if mErr != nil {
				return MigrateResult{}, mErr
			}
			key := "submodule." + nm + ".gitdir"
			cfgH, cErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
				Name:                nm,
				HasDeclaration:      true,
				Path:                subPath,
				ForWrite:            true,
				SubmodulePathConfig: true,
				ConfiguredMapping:   opt.Of(exMap),
				MappingOrigin:       exOrig,
				AllMappings:         proposedAll,
				CaseFold:            caseFold,
			})
			if cErr != nil {
				return MigrateResult{}, cErr
			}
			if fErr := cfgH.CheckForeign(ctx); fErr != nil {
				return MigrateResult{}, fErr
			}
			if childCanonicalGitDir(cfgH) != legacyGitDir {
				return MigrateResult{}, &rulesub.LifecycleRefusedError{
					Submodule:      nm,
					Check:          "migrate-inconsistent-mapping",
					Key:            key,
					Value:          exMap,
					RepositoryPath: childGitDirPath(cfgH),
					Detail:         "existing gitdir mapping disagrees with legacy module repository location",
				}
			}
			planned = append(planned, migratePlan{name: nm, path: subPath, mapping: exMap, preserve: true})
			continue
		}

		defMap := ".git/modules/" + nm
		key := "submodule." + nm + ".gitdir"
		if vErr := rulesub.ValidateConfiguredGitDir(nm, key, defMap); vErr != nil {
			return MigrateResult{}, vErr
		}
		proposedAll[nm] = defMap
		cfgH, cErr := t.resolver.ResolveSubmodule(ctx, ResolveRequest{
			Name:                nm,
			HasDeclaration:      true,
			Path:                subPath,
			ForWrite:            true,
			SubmodulePathConfig: true,
			ConfiguredMapping:   opt.Of(defMap),
			AllMappings:         proposedAll,
			CaseFold:            caseFold,
		})
		if cErr != nil {
			return MigrateResult{}, cErr
		}
		if fErr := cfgH.CheckForeign(ctx); fErr != nil {
			return MigrateResult{}, fErr
		}
		planned = append(planned, migratePlan{name: nm, path: subPath, mapping: defMap, preserve: false})
	}

	waitBound := t.effectiveWaitBound()
	res := MigrateResult{
		Mappings: make(map[string]string, len(planned)),
	}
	for i, p := range planned {
		if cErr := ctx.Err(); cErr != nil {
			for _, rem := range planned[i:] {
				res.UnattemptedNames = append(res.UnattemptedNames, rem.name)
				res.Steps = append(res.Steps, StepRecord{Submodule: rem.name, Path: rem.path, Step: "write-mapping", Status: StepUnattempted})
			}
			return res, cErr
		}
		if p.preserve {
			res.PreservedNames = append(res.PreservedNames, p.name)
			res.Mappings[p.name] = p.mapping
			res.Steps = append(res.Steps, StepRecord{Submodule: p.name, Path: p.path, Step: "preserve-mapping", Status: StepApplied})
			continue
		}
		if err := cfgStore.SetSubmoduleValues(ctx, rulesub.ValuesPatch{
			Name:      p.name,
			GitDir:    opt.Of(p.mapping),
			WaitBound: waitBound,
		}); err != nil {
			res.Steps = append(res.Steps, StepRecord{Submodule: p.name, Path: p.path, Step: "write-mapping", Status: StepFailed, Detail: err.Error()})
			for _, rem := range planned[i+1:] {
				res.UnattemptedNames = append(res.UnattemptedNames, rem.name)
				res.Steps = append(res.Steps, StepRecord{Submodule: rem.name, Path: rem.path, Step: "write-mapping", Status: StepUnattempted})
			}
			return res, err
		}
		res.CompletedNames = append(res.CompletedNames, p.name)
		res.Mappings[p.name] = p.mapping
		res.Steps = append(res.Steps, StepRecord{Submodule: p.name, Path: p.path, Step: "write-mapping", Status: StepApplied})
	}

	if cErr := ctx.Err(); cErr != nil {
		res.Steps = append(res.Steps, StepRecord{Step: "enable-extension", Status: StepUnattempted})
		return res, cErr
	}
	if err := cfgStore.EnableSubmodulePathConfigExtension(ctx, waitBound); err != nil {
		res.Steps = append(res.Steps, StepRecord{Step: "enable-extension", Status: StepFailed, Detail: err.Error()})
		return res, err
	}
	res.ExtensionEnabled = true
	res.Steps = append(res.Steps, StepRecord{Step: "enable-extension", Status: StepApplied})
	return res, nil
}
