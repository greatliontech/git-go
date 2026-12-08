package file_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSelectLocalAndWorktreeTarget(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-edit-local-source",
		"REQ-config-edit-worktree-source",
		"REQ-config-error-origin",
	)

	commonDir := filepath.FromSlash("/repo/.git")
	wtGitDir := filepath.FromSlash("/repo/.git/worktrees/wt1")

	// 1. Local target always selects common "config" (REQ-config-edit-local-source).
	got, err := cfgfile.SelectLocalTarget(cfgfile.TargetOptions{
		GitDir:                wtGitDir,
		CommonDir:             commonDir,
		WorktreeConfigEnabled: true,
		LinkedWorktrees:       []string{"wt1"},
	})
	if err != nil || got != filepath.Join(commonDir, "config") {
		t.Fatalf("SelectLocalTarget = (%q, %v), want %q", got, err, filepath.Join(commonDir, "config"))
	}

	// Local target falls back to GitDir when CommonDir is empty.
	got, err = cfgfile.SelectLocalTarget(cfgfile.TargetOptions{GitDir: commonDir})
	if err != nil || got != filepath.Join(commonDir, "config") {
		t.Fatalf("SelectLocalTarget(GitDir only) = (%q, %v), want %q", got, err, filepath.Join(commonDir, "config"))
	}

	// 2. Worktree target with worktreeConfig enabled selects GitDir/config.worktree
	//    (or CommonDir/config.worktree when GitDir is empty).
	got, err = cfgfile.SelectWorktreeTarget(cfgfile.TargetOptions{
		GitDir:                wtGitDir,
		CommonDir:             commonDir,
		WorktreeConfigEnabled: true,
		LinkedWorktrees:       []string{"wt1"},
	})
	if err != nil || got != filepath.Join(wtGitDir, "config.worktree") {
		t.Fatalf("SelectWorktreeTarget(enabled) = (%q, %v), want %q", got, err, filepath.Join(wtGitDir, "config.worktree"))
	}
	got, err = cfgfile.SelectWorktreeTarget(cfgfile.TargetOptions{
		CommonDir:             commonDir,
		WorktreeConfigEnabled: true,
	})
	if err != nil || got != filepath.Join(commonDir, "config.worktree") {
		t.Fatalf("SelectWorktreeTarget(enabled, CommonDir only) = (%q, %v), want %q", got, err, filepath.Join(commonDir, "config.worktree"))
	}

	// 3. Worktree target with worktreeConfig disabled and no linked worktrees
	//    falls back to CommonDir/config.
	got, err = cfgfile.SelectWorktreeTarget(cfgfile.TargetOptions{
		GitDir:                commonDir,
		CommonDir:             commonDir,
		WorktreeConfigEnabled: false,
	})
	if err != nil || got != filepath.Join(commonDir, "config") {
		t.Fatalf("SelectWorktreeTarget(disabled, no linked wt) = (%q, %v), want %q", got, err, filepath.Join(commonDir, "config"))
	}

	// 4. Worktree target with worktreeConfig disabled and a linked worktree
	//    fails with ErrConflict naming the linked worktree (REQ-config-edit-worktree-source).
	_, err = cfgfile.SelectWorktreeTarget(cfgfile.TargetOptions{
		GitDir:                wtGitDir,
		CommonDir:             commonDir,
		WorktreeConfigEnabled: false,
		LinkedWorktrees:       []string{"wt1"},
	})
	if !errors.Is(err, config.ErrConflict) {
		t.Fatalf("SelectWorktreeTarget(disabled, linked wt) err = %v, want ErrConflict", err)
	}
	var confErr *config.ConflictError
	if !errors.As(err, &confErr) || confErr.WorktreeID != "wt1" || confErr.Origin.Name != filepath.Join(wtGitDir, "config.worktree") {
		t.Fatalf("ConflictError = %+v, want WorktreeID=wt1 and Origin.Name=%q", confErr, filepath.Join(wtGitDir, "config.worktree"))
	}

	// Empty linked worktree ID uses "<linked-worktree>" placeholder.
	_, err = cfgfile.SelectWorktreeTarget(cfgfile.TargetOptions{
		GitDir:          wtGitDir,
		CommonDir:       commonDir,
		LinkedWorktrees: []string{""},
	})
	confErr = nil
	if !errors.Is(err, config.ErrConflict) || !errors.As(err, &confErr) || confErr.WorktreeID != "<linked-worktree>" {
		t.Fatalf("SelectWorktreeTarget(empty wtID) = %+v (%v), want WorktreeID=<linked-worktree>", confErr, err)
	}

	// 5. Unsupported scope and missing directories fail with *config.InvalidEditError (ErrInvalidConfig).
	for _, badScope := range []config.Scope{config.ScopeUnknown, config.ScopeSystem, config.ScopeGlobal} {
		var invEdit *config.InvalidEditError
		if _, err := cfgfile.SelectTarget(badScope, cfgfile.TargetOptions{CommonDir: commonDir}); !errors.Is(err, config.ErrInvalidConfig) || !errors.As(err, &invEdit) {
			t.Fatalf("SelectTarget(%s) err = %v, want *InvalidEditError", badScope, err)
		}
	}
	for _, emptyCall := range []struct {
		name string
		fn   func() (string, error)
	}{
		{"SelectLocalTarget(empty)", func() (string, error) { return cfgfile.SelectLocalTarget(cfgfile.TargetOptions{}) }},
		{"SelectWorktreeTarget(empty, disabled)", func() (string, error) { return cfgfile.SelectWorktreeTarget(cfgfile.TargetOptions{}) }},
		{"SelectWorktreeTarget(empty, enabled)", func() (string, error) {
			return cfgfile.SelectWorktreeTarget(cfgfile.TargetOptions{WorktreeConfigEnabled: true})
		}},
	} {
		var invEdit *config.InvalidEditError
		if _, err := emptyCall.fn(); !errors.Is(err, config.ErrInvalidConfig) || !errors.As(err, &invEdit) {
			t.Fatalf("%s err = %v, want *InvalidEditError", emptyCall.name, err)
		}
	}
}

func TestSelectTargetRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-edit-local-source",
		"REQ-config-edit-worktree-source",
		"REQ-config-error-origin",
	)

	dirSample := rapid.SampledFrom([]string{
		"",
		filepath.FromSlash("/repo/.git"),
		filepath.FromSlash("/repo/.git/worktrees/wt1"),
	})
	scopeSample := rapid.SampledFrom([]config.Scope{
		config.ScopeUnknown,
		config.ScopeSystem,
		config.ScopeGlobal,
		config.ScopeLocal,
		config.ScopeWorktree,
	})

	rapid.Check(t, func(rt *rapid.T) {
		gitDir := dirSample.Draw(rt, "gitDir")
		commonDir := dirSample.Draw(rt, "commonDir")
		wtEnabled := rapid.Bool().Draw(rt, "wtEnabled")
		numLinked := rapid.IntRange(0, 2).Draw(rt, "numLinked")
		var linked []string
		for range numLinked {
			linked = append(linked, rapid.SampledFrom([]string{"wt1", "wt2", ""}).Draw(rt, "wtID"))
		}
		scope := scopeSample.Draw(rt, "scope")

		opts := cfgfile.TargetOptions{
			GitDir:                gitDir,
			CommonDir:             commonDir,
			WorktreeConfigEnabled: wtEnabled,
			LinkedWorktrees:       linked,
		}
		got, err := cfgfile.SelectTarget(scope, opts)

		effCommon := commonDir
		if effCommon == "" {
			effCommon = gitDir
		}
		effGit := gitDir
		if effGit == "" {
			effGit = effCommon
		}

		switch scope {
		case config.ScopeLocal:
			localGot, localErr := cfgfile.SelectLocalTarget(opts)
			if localGot != got || (localErr == nil) != (err == nil) {
				rt.Fatalf("SelectLocalTarget mismatch with SelectTarget(ScopeLocal): (%q,%v) vs (%q,%v)", localGot, localErr, got, err)
			}
			if effCommon == "" {
				if !errors.Is(err, config.ErrInvalidConfig) {
					rt.Fatalf("ScopeLocal empty dirs err = %v, want ErrInvalidConfig", err)
				}
			} else if err != nil || got != filepath.Join(effCommon, "config") {
				rt.Fatalf("ScopeLocal = (%q, %v), want %q", got, err, filepath.Join(effCommon, "config"))
			}

		case config.ScopeWorktree:
			wtGot, wtErr := cfgfile.SelectWorktreeTarget(opts)
			if wtGot != got || (wtErr == nil) != (err == nil) {
				rt.Fatalf("SelectWorktreeTarget mismatch with SelectTarget(ScopeWorktree): (%q,%v) vs (%q,%v)", wtGot, wtErr, got, err)
			}
			switch {
			case wtEnabled && effGit == "":
				if !errors.Is(err, config.ErrInvalidConfig) {
					rt.Fatalf("ScopeWorktree(enabled, empty) err = %v, want ErrInvalidConfig", err)
				}
			case wtEnabled:
				if err != nil || got != filepath.Join(effGit, "config.worktree") {
					rt.Fatalf("ScopeWorktree(enabled) = (%q, %v), want %q", got, err, filepath.Join(effGit, "config.worktree"))
				}
			case len(linked) > 0:
				if !errors.Is(err, config.ErrConflict) {
					rt.Fatalf("ScopeWorktree(disabled, linked) err = %v, want ErrConflict", err)
				}
			case effCommon == "":
				if !errors.Is(err, config.ErrInvalidConfig) {
					rt.Fatalf("ScopeWorktree(disabled, empty) err = %v, want ErrInvalidConfig", err)
				}
			default:
				if err != nil || got != filepath.Join(effCommon, "config") {
					rt.Fatalf("ScopeWorktree(disabled, fallback) = (%q, %v), want %q", got, err, filepath.Join(effCommon, "config"))
				}
			}

		default:
			if !errors.Is(err, config.ErrInvalidConfig) {
				rt.Fatalf("unsupported scope %s err = %v, want ErrInvalidConfig", scope, err)
			}
		}
	})
}
