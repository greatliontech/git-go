package repo_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTranslatePorcelainDiffConfigAndSubmoduleIgnoreLevels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-diff-config",
		"REQ-porcelain-diff-ignore-submodules",
		"REQ-porcelain-diff-refresh",
		"REQ-porcelain-config",
	)

	// 1. Nil view returns standard defaults (`AutoRefreshIndex: true`, `IgnoreSubmodules: 0`, `ConfiguredIgnoreSubmodules: submodule.IgnoreUntracked`, `Relative: false`).
	defBundle, err := repo.TranslatePorcelainDiffConfig(nil, repo.PorcelainDiffConfigInput{})
	if err != nil {
		t.Fatalf("TranslatePorcelainDiffConfig(nil): %v", err)
	}
	if defBundle.Relative || !defBundle.AutoRefreshIndex || defBundle.IgnoreSubmodules != 0 || defBundle.ConfiguredIgnoreSubmodules != submodule.IgnoreUntracked || defBundle.HasConfiguredIgnoreSubmodules {
		t.Fatalf("unexpected default bundle: %+v", defBundle)
	}

	// 2. Full configuration translation including `diff.relative`, `diff.autoRefreshIndex`, `diff.ignoreSubmodules` (rank 4), and `submodule.<name>.ignore` (rank 2).
	src, err := config.Parse([]byte(`
[diff]
	relative = true
	autoRefreshIndex = false
	ignoreSubmodules = dirty
	algorithm = histogram
	renames = copies
	renameLimit = 321
	mnemonicPrefix = true
[submodule "vendor/lib"]
	ignore = all
`), config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"})
	if err != nil {
		t.Fatal(err)
	}
	view, err := config.NewView(src)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := repo.TranslatePorcelainDiffConfig(&view, repo.PorcelainDiffConfigInput{
		Render: repo.PatchRenderConfigInput{
			MnemonicSrcPrefix: "i/",
			MnemonicDstPrefix: "w/",
		},
	})
	if err != nil {
		t.Fatalf("TranslatePorcelainDiffConfig: %v", err)
	}
	if !bundle.Relative || bundle.AutoRefreshIndex || bundle.IgnoreSubmodules != 0 || !bundle.HasConfiguredIgnoreSubmodules || bundle.ConfiguredIgnoreSubmodules != submodule.IgnoreDirty {
		t.Fatalf("unexpected porcelain diff flags: %+v", bundle)
	}
	if bundle.PerSubmoduleIgnore["vendor/lib"] != submodule.IgnoreAll {
		t.Fatalf("expected PerSubmoduleIgnore[vendor/lib]=all, got %+v", bundle.PerSubmoduleIgnore)
	}
	// Rank preservation: without explicit override (`bundle.IgnoreSubmodules == 0`), `submodule.<name>.ignore = all` (rank 2) beats `diff.ignoreSubmodules = dirty` (rank 4).
	if got := submodule.ResolveIgnoreMode(bundle.IgnoreSubmodules, bundle.PerSubmoduleIgnore["vendor/lib"], 0, bundle.ConfiguredIgnoreSubmodules); got != submodule.IgnoreAll {
		t.Fatalf("ResolveIgnoreMode(configured only) = %v, want IgnoreAll", got)
	}
	if gotOther := submodule.ResolveIgnoreMode(bundle.IgnoreSubmodules, bundle.PerSubmoduleIgnore["other"], 0, bundle.ConfiguredIgnoreSubmodules); gotOther != submodule.IgnoreDirty {
		t.Fatalf("ResolveIgnoreMode(unlisted submodule) = %v, want IgnoreDirty", gotOther)
	}
	if lines.AlgorithmName(bundle.LineDiff.ConfiguredAlgorithm) != "histogram" || bundle.Detection.Mode != diff.DetectCopies || bundle.Detection.RenameLimit != 321 {
		t.Fatalf("unexpected line/detection config: %+v / %+v", bundle.LineDiff, bundle.Detection)
	}
	if bundle.PatchRender.SrcPrefix != "i/" || bundle.PatchRender.DstPrefix != "w/" {
		t.Fatalf("unexpected mnemonic render prefixes: %+v", bundle.PatchRender)
	}

	// 3. Explicit caller overrides win ahead of both `diff.ignoreSubmodules` and `submodule.<name>.ignore` (`REQ-porcelain-config`, `REQ-porcelain-diff-ignore-submodules`).
	overridden, err := repo.TranslatePorcelainDiffConfig(&view, repo.PorcelainDiffConfigInput{
		Relative:         opt.ToggleFalse,
		AutoRefreshIndex: opt.ToggleTrue,
		IgnoreSubmodules: opt.Of(submodule.IgnoreNone),
	})
	if err != nil {
		t.Fatalf("TranslatePorcelainDiffConfig(overrides): %v", err)
	}
	if overridden.Relative || !overridden.AutoRefreshIndex || overridden.IgnoreSubmodules != submodule.IgnoreNone || overridden.ConfiguredIgnoreSubmodules != submodule.IgnoreDirty {
		t.Fatalf("explicit caller overrides not honored: %+v", overridden)
	}
	if got := submodule.ResolveIgnoreMode(overridden.IgnoreSubmodules, overridden.PerSubmoduleIgnore["vendor/lib"], 0, overridden.ConfiguredIgnoreSubmodules); got != submodule.IgnoreNone {
		t.Fatalf("ResolveIgnoreMode(explicit override) = %v, want IgnoreNone", got)
	}
	if _, badOvErr := repo.TranslatePorcelainDiffConfig(&view, repo.PorcelainDiffConfigInput{
		IgnoreSubmodules: opt.Of(submodule.IgnoreMode(99)),
	}); !errors.Is(badOvErr, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid IgnoreSubmodules override, got %v", badOvErr)
	}

	// 4. Invalid `diff.ignoreSubmodules` and `submodule.<name>.ignore` surface ConversionError with origin provenance.
	for _, raw := range []string{
		"[diff]\n\tignoreSubmodules = invalid\n",
		"[submodule \"sub\"]\n\tignore = invalid\n",
	} {
		badSrc, pErr := config.Parse([]byte(raw), config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "user-gitconfig"})
		if pErr != nil {
			t.Fatal(pErr)
		}
		badView, vErr := config.NewView(badSrc)
		if vErr != nil {
			t.Fatal(vErr)
		}
		_, cErr := repo.TranslatePorcelainDiffConfig(&badView, repo.PorcelainDiffConfigInput{})
		var convErr *config.ConversionError
		if !errors.As(cErr, &convErr) || convErr.Origin.Name != "user-gitconfig" {
			t.Fatalf("expected ConversionError with origin user-gitconfig for %q, got %v", raw, cErr)
		}
	}
}
