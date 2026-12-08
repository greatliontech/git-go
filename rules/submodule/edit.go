package submodule

import (
	"bytes"
	"context"
	"errors"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/worktree"
)

// DeclarationEdit specifies the tracked.gitmodules settings written by
// [SetDeclaration]. When Branch is non-empty, `submodule.<Name>.branch` is
// written; when Branch is empty, no branch entry is added.
type DeclarationEdit struct {
	Name   string
	Path   string
	URL    string
	Branch string
}

// SetDeclaration sets `submodule.<Name>.path`, `submodule.<Name>.url`, and
// (when edit.Branch != "") `submodule.<Name>.branch` in gitmodules while
// preserving comments, whitespace, and unrelated sections.
//
// SetDeclaration panics if ctx is nil.
func SetDeclaration(ctx context.Context, gitmodules []byte, edit DeclarationEdit) ([]byte, error) {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in SetDeclaration is misuse")
	}
	if cause, ok := CheckName(edit.Name); !ok {
		return nil, &UnsafeDeclarationError{
			Submodule: edit.Name,
			Path:      edit.Path,
			URL:       edit.URL,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if cause, ok := CheckPath(edit.Path); !ok {
		return nil, &UnsafeDeclarationError{
			Submodule: edit.Name,
			Path:      edit.Path,
			URL:       edit.URL,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if cause, ok := CheckURL(edit.URL); !ok {
		return nil, &UnsafeDeclarationError{
			Submodule: edit.Name,
			Path:      edit.Path,
			URL:       edit.URL,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if unsafeErr := checkExistingSectionSafety(gitmodules, edit.Name); unsafeErr != nil {
		return nil, unsafeErr
	}

	if edit.Path == "" || strings.IndexByte(edit.Path, 0) >= 0 {
		return nil, &LifecycleRefusedError{
			Submodule: edit.Name,
			Check:     "declaration-path",
			Path:      edit.Path,
			Detail:    "submodule path must be non-empty and contain no NUL bytes",
		}
	}
	if err := worktree.ValidatePath(edit.Path, false); err != nil {
		return nil, &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "submodule",
			Path:  edit.Path,
			Cause: err,
		}
	}
	if edit.URL == "" || strings.IndexByte(edit.URL, 0) >= 0 {
		return nil, &LifecycleRefusedError{
			Submodule: edit.Name,
			Check:     "declaration-url",
			Value:     edit.URL,
			Detail:    "submodule URL must be non-empty and contain no NUL bytes",
		}
	}
	if strings.IndexByte(edit.Branch, 0) >= 0 {
		return nil, &LifecycleRefusedError{
			Submodule: edit.Name,
			Check:     "declaration-branch",
			Value:     edit.Branch,
			Detail:    "submodule branch must contain no NUL bytes",
		}
	}

	pathKey, err := config.NewKey("submodule", edit.Name, "path")
	if err != nil {
		return nil, err
	}
	urlKey, err := config.NewKey("submodule", edit.Name, "url")
	if err != nil {
		return nil, err
	}
	var branchKey config.Key
	if edit.Branch != "" {
		branchKey, err = config.NewKey("submodule", edit.Name, "branch")
		if err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	origin := gitmodulesEditOrigin()
	out, err := config.EditBytesContext(ctx, gitmodules, origin, config.EditOp{
		Kind:  config.EditSet,
		Key:   pathKey,
		Value: edit.Path,
	})
	if err != nil {
		return nil, err
	}
	out, err = config.EditBytesContext(ctx, out, origin, config.EditOp{
		Kind:  config.EditSet,
		Key:   urlKey,
		Value: edit.URL,
	})
	if err != nil {
		return nil, err
	}
	if edit.Branch != "" {
		out, err = config.EditBytesContext(ctx, out, origin, config.EditOp{
			Kind:  config.EditSet,
			Key:   branchKey,
			Value: edit.Branch,
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SetDeclarationURL updates `submodule.<subName>.url` in gitmodules, refusing
// unsafe names or URLs ahead of cancellation and returning [*UndeclaredError]
// when `[submodule "<subName>"]` is absent.
//
// SetDeclarationURL panics if ctx is nil.
func SetDeclarationURL(ctx context.Context, gitmodules []byte, subName, newURL string) ([]byte, error) {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in SetDeclarationURL is misuse")
	}
	if cause, ok := CheckName(subName); !ok {
		return nil, &UnsafeDeclarationError{
			Submodule: subName,
			URL:       newURL,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if cause, ok := CheckURL(newURL); !ok {
		return nil, &UnsafeDeclarationError{
			Submodule: subName,
			URL:       newURL,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if unsafeErr := checkExistingSectionSafety(gitmodules, subName); unsafeErr != nil {
		return nil, unsafeErr
	}

	if newURL == "" || strings.IndexByte(newURL, 0) >= 0 {
		return nil, &LifecycleRefusedError{
			Submodule: subName,
			Check:     "set-url",
			Value:     newURL,
			Detail:    "submodule URL must be non-empty and contain no NUL bytes",
		}
	}
	urlKey, err := config.NewKey("submodule", subName, "url")
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	declared, err := hasSubmoduleSection(gitmodules, subName)
	if err != nil {
		return nil, err
	}
	if !declared {
		return nil, &UndeclaredError{Submodule: subName}
	}

	return config.EditBytesContext(ctx, gitmodules, gitmodulesEditOrigin(), config.EditOp{
		Kind:  config.EditSet,
		Key:   urlKey,
		Value: newURL,
	})
}

// SetDeclarationBranch updates or unsets `submodule.<subName>.branch` in
// gitmodules, refusing contradictory branch/default combinations with
// [*LifecycleRefusedError] and absent sections with [*UndeclaredError].
//
// SetDeclarationBranch panics if ctx is nil.
func SetDeclarationBranch(
	ctx context.Context,
	gitmodules []byte,
	subName string,
	branch string,
	setDefault bool,
) ([]byte, error) {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in SetDeclarationBranch is misuse")
	}
	if cause, ok := CheckName(subName); !ok {
		return nil, &UnsafeDeclarationError{
			Submodule: subName,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if unsafeErr := checkExistingSectionSafety(gitmodules, subName); unsafeErr != nil {
		return nil, unsafeErr
	}

	if branch != "" && setDefault {
		return nil, &LifecycleRefusedError{
			Submodule: subName,
			Check:     "set-branch",
			Value:     branch,
			Detail:    "cannot specify both an explicit branch and default branch removal",
		}
	}
	if branch == "" && !setDefault {
		return nil, &LifecycleRefusedError{
			Submodule: subName,
			Check:     "set-branch",
			Detail:    "branch name must be non-empty unless setDefault is true",
		}
	}
	if strings.IndexByte(branch, 0) >= 0 {
		return nil, &LifecycleRefusedError{
			Submodule: subName,
			Check:     "set-branch",
			Value:     branch,
			Detail:    "branch name must contain no NUL bytes",
		}
	}
	branchKey, err := config.NewKey("submodule", subName, "branch")
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	declared, err := hasSubmoduleSection(gitmodules, subName)
	if err != nil {
		return nil, err
	}
	if !declared {
		return nil, &UndeclaredError{Submodule: subName}
	}

	origin := gitmodulesEditOrigin()
	if !setDefault {
		return config.EditBytesContext(ctx, gitmodules, origin, config.EditOp{
			Kind:  config.EditSet,
			Key:   branchKey,
			Value: branch,
		})
	}

	edited, err := config.EditBytesContext(ctx, gitmodules, origin, config.EditOp{
		Kind: config.EditUnsetAll,
		Key:  branchKey,
	})
	if err != nil {
		var ce *config.ConflictError
		if errors.As(err, &ce) && ce.Matches == 0 {
			return bytes.Clone(gitmodules), nil
		}
		return nil, err
	}
	return edited, nil
}

// SetDeclarationPath updates `submodule.<subName>.path` in gitmodules, refusing
// unsafe names/paths and unconfined paths ahead of cancellation and returning
// [*UndeclaredError] when `[submodule "<subName>"]` is absent.
//
// SetDeclarationPath panics if ctx is nil.
func SetDeclarationPath(ctx context.Context, gitmodules []byte, subName, newPath string) ([]byte, error) {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in SetDeclarationPath is misuse")
	}
	if cause, ok := CheckName(subName); !ok {
		return nil, &UnsafeDeclarationError{
			Submodule: subName,
			Path:      newPath,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if cause, ok := CheckPath(newPath); !ok {
		return nil, &UnsafeDeclarationError{
			Submodule: subName,
			Path:      newPath,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if unsafeErr := checkExistingSectionSafety(gitmodules, subName); unsafeErr != nil {
		return nil, unsafeErr
	}

	if err := worktree.ValidatePath(newPath, false); err != nil {
		return nil, &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "submodule",
			Path:  newPath,
			Cause: err,
		}
	}
	pathKey, err := config.NewKey("submodule", subName, "path")
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	declared, err := hasSubmoduleSection(gitmodules, subName)
	if err != nil {
		return nil, err
	}
	if !declared {
		return nil, &UndeclaredError{Submodule: subName}
	}

	return config.EditBytesContext(ctx, gitmodules, gitmodulesEditOrigin(), config.EditOp{
		Kind:  config.EditSet,
		Key:   pathKey,
		Value: newPath,
	})
}

// RemoveDeclaration removes `[submodule "<subName>"]` from gitmodules,
// returning `(clonedInput, false, nil)` when the section was absent or
// `(edited, true, nil)` when removed.
//
// RemoveDeclaration panics if ctx is nil.
func RemoveDeclaration(ctx context.Context, gitmodules []byte, subName string) ([]byte, bool, error) {
	if ctx == nil {
		panic("rules/submodule: nil context.Context in RemoveDeclaration is misuse")
	}
	if cause, ok := CheckName(subName); !ok {
		return nil, false, &UnsafeDeclarationError{
			Submodule: subName,
			Cause:     cause,
			Detail:    unsafeCauseDetail(cause),
		}
	}
	if unsafeErr := checkExistingSectionSafety(gitmodules, subName); unsafeErr != nil {
		return nil, false, unsafeErr
	}
	secKey, err := config.NewSection("submodule", subName)
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	edited, err := config.EditBytesContext(ctx, gitmodules, gitmodulesEditOrigin(), config.EditOp{
		Kind:       config.EditRemoveSection,
		OldSection: secKey,
	})
	if err != nil {
		var ce *config.ConflictError
		if errors.As(err, &ce) && ce.Matches == 0 {
			return bytes.Clone(gitmodules), false, nil
		}
		return nil, false, err
	}
	return edited, true, nil
}

func gitmodulesEditOrigin() config.Origin {
	return config.Origin{
		Scope: config.ScopeUnknown,
		Kind:  config.OriginKindFile,
		Name:  ".gitmodules",
	}
}

func hasSubmoduleSection(gitmodules []byte, subName string) (bool, error) {
	events, _, err := config.ParseEvents(gitmodules, gitmodulesEditOrigin())
	if err != nil {
		return false, err
	}
	for _, ev := range events {
		if ev.Kind == config.EventSection &&
			ev.Section.Section() == "submodule" &&
			ev.Section.HasSubsection() &&
			ev.Section.Subsection() == subName {
			return true, nil
		}
	}
	return false, nil
}

func checkExistingSectionSafety(gitmodules []byte, subName string) *UnsafeDeclarationError {
	if len(gitmodules) == 0 {
		return nil
	}
	events, entries, err := config.ParseEvents(gitmodules, gitmodulesEditOrigin())
	if err != nil {
		return nil
	}
	var lastPath string
	var lastURL string
	var foundUnsafe *UnsafeDeclarationError
	for _, ev := range events {
		if ev.Kind != config.EventEntry || ev.EntryIndex < 0 || ev.EntryIndex >= len(entries) {
			continue
		}
		e := entries[ev.EntryIndex]
		if e.Key.Section() != "submodule" || !e.Key.HasSubsection() || e.Key.Subsection() != subName || e.Valueless {
			continue
		}
		switch e.Key.Name() {
		case "path":
			lastPath = e.Value
			if cause, ok := CheckPath(e.Value); !ok && foundUnsafe == nil {
				foundUnsafe = &UnsafeDeclarationError{
					Submodule: subName,
					Path:      e.Value,
					URL:       lastURL,
					Cause:     cause,
					Detail:    unsafeCauseDetail(cause),
				}
			}
		case "url":
			lastURL = e.Value
			if cause, ok := CheckURL(e.Value); !ok && foundUnsafe == nil {
				foundUnsafe = &UnsafeDeclarationError{
					Submodule: subName,
					Path:      lastPath,
					URL:       e.Value,
					Cause:     cause,
					Detail:    unsafeCauseDetail(cause),
				}
			}
		case "update":
			if strat, ok := ParseUpdateStrategy(e.Value); ok && strat.Kind == UpdateCommand && foundUnsafe == nil {
				foundUnsafe = &UnsafeDeclarationError{
					Submodule: subName,
					Path:      lastPath,
					URL:       lastURL,
					Cause:     UnsafeCommandUpdate,
					Detail:    unsafeCauseDetail(UnsafeCommandUpdate),
				}
			}
		}
	}
	if foundUnsafe != nil {
		if foundUnsafe.Path == "" && lastPath != "" {
			foundUnsafe.Path = lastPath
		}
		if foundUnsafe.URL == "" && lastURL != "" {
			foundUnsafe.URL = lastURL
		}
	}
	return foundUnsafe
}
