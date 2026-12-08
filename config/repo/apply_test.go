package repo_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTranslatePatchApplyConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-config",
		"REQ-patch-apply-whitespace-action",
		"REQ-config-typed-options",
	)

	// 1. Nil view: normal apply defaults to WhitespaceWarn; CheckOnly defaults to WhitespaceNowarn!
	defOpts, err := repo.TranslatePatchApplyConfig(nil, repo.DefaultPatchApplyConfigInput())
	if err != nil {
		t.Fatalf("TranslatePatchApplyConfig(nil): %v", err)
	}
	if defOpts.WhitespaceAction != patch.WhitespaceWarn || defOpts.WhitespaceMatch != patch.WhitespaceMatchExact || defOpts.WhitespaceRule != whitespace.DefaultRule() {
		t.Fatalf("unexpected defaults: %+v", defOpts)
	}

	chkIn := repo.DefaultPatchApplyConfigInput()
	chkIn.Base.CheckOnly = true
	chkOpts, err := repo.TranslatePatchApplyConfig(nil, chkIn)
	if err != nil || chkOpts.WhitespaceAction != patch.WhitespaceNowarn {
		t.Fatalf("CheckOnly default WhitespaceAction = (%v, %v), want WhitespaceNowarn", chkOpts.WhitespaceAction, err)
	}

	// Caller-customized Base fields (`WhitespaceAction`, `WhitespaceMatch`, `WhitespaceRule`)
	// are preserved when corresponding config keys are absent!
	customBaseIn := repo.DefaultPatchApplyConfigInput()
	customBaseIn.Base.WhitespaceAction = patch.WhitespaceError
	customBaseIn.Base.WhitespaceMatch = patch.WhitespaceMatchSpaceChange
	customRule := whitespace.Rule{Flags: whitespace.BlankAtEOL, TabWidth: 2}
	customBaseIn.Base.WhitespaceRule = customRule
	preserved, err := repo.TranslatePatchApplyConfig(nil, customBaseIn)
	if err != nil {
		t.Fatalf("TranslatePatchApplyConfig(customBase, nil): %v", err)
	}
	if preserved.WhitespaceAction != patch.WhitespaceError || preserved.WhitespaceMatch != patch.WhitespaceMatchSpaceChange || preserved.WhitespaceRule != customRule {
		t.Fatalf("custom Base options clobbered when config keys absent: %+v", preserved)
	}

	// 2. Valid `apply.whitespace = strip` (alias for `fix`), `apply.ignoreWhitespace = change`, and `core.whitespace`!
	view := mustParseConfigView(t, config.ScopeLocal, `
[apply]
	whitespace = strip
	ignoreWhitespace = change
[core]
	whitespace = tab-in-indent,tabwidth=4
`)
	got, err := repo.TranslatePatchApplyConfig(view, repo.DefaultPatchApplyConfigInput())
	if err != nil {
		t.Fatalf("TranslatePatchApplyConfig(strip/change): %v", err)
	}
	if got.WhitespaceAction != patch.WhitespaceFix || got.WhitespaceMatch != patch.WhitespaceMatchSpaceChange || got.WhitespaceRule.TabWidth != 4 || (got.WhitespaceRule.Flags&whitespace.TabInIndent) == 0 {
		t.Fatalf("unexpected translated apply options: %+v", got)
	}

	// 3. Explicit caller overrides take precedence over config!
	overrideIn := repo.DefaultPatchApplyConfigInput()
	overrideIn.WhitespaceAction = opt.Of(patch.WhitespaceErrorAll)
	overrideIn.WhitespaceMatch = opt.Of(patch.WhitespaceMatchExact)
	overrideIn.WhitespaceRule = opt.Of(customRule)
	overridden, err := repo.TranslatePatchApplyConfig(view, overrideIn)
	if err != nil {
		t.Fatalf("TranslatePatchApplyConfig(overrides): %v", err)
	}
	if overridden.WhitespaceAction != patch.WhitespaceErrorAll || overridden.WhitespaceMatch != patch.WhitespaceMatchExact || overridden.WhitespaceRule != customRule {
		t.Fatalf("explicit overrides not honored: %+v", overridden)
	}

	// 4. All ignoreWhitespace false aliases (`no`, `false`, `never`, `none`) and whitespace action modes!
	for _, s := range []string{"no", `false`, "never", "none"} {
		m, ok := repo.ParseApplyIgnoreWhitespace(s)
		if !ok || m != patch.WhitespaceMatchExact {
			t.Fatalf("ParseApplyIgnoreWhitespace(%q) = (%v, %v)", s, m, ok)
		}
	}
	for raw, want := range map[string]patch.WhitespaceAction{
		"nowarn":    patch.WhitespaceNowarn,
		"warn":      patch.WhitespaceWarn,
		"fix":       patch.WhitespaceFix,
		"strip":     patch.WhitespaceFix,
		"error":     patch.WhitespaceError,
		"error-all": patch.WhitespaceErrorAll,
	} {
		act, ok := repo.ParseApplyWhitespaceAction(raw)
		if !ok || act != want {
			t.Fatalf("ParseApplyWhitespaceAction(%q) = (%v, %v), want (%v, true)", raw, act, ok, want)
		}
	}

	// 5. Invalid `apply.whitespace` and `apply.ignoreWhitespace` retain Origin in *config.ConversionError!
	badWSView := mustParseConfigView(t, config.ScopeGlobal, "[apply]\n\twhitespace = bogus\n")
	_, badWSErr := repo.TranslatePatchApplyConfig(badWSView, repo.DefaultPatchApplyConfigInput())
	var convErr *config.ConversionError
	if !errors.As(badWSErr, &convErr) || convErr.Origin.Scope != config.ScopeGlobal || convErr.Origin.Name != "test.cfg" {
		t.Fatalf("invalid apply.whitespace err = %v (conv=%+v), want ConversionError with Origin", badWSErr, convErr)
	}

	badIgnView := mustParseConfigView(t, config.ScopeSystem, "[apply]\n\tignoreWhitespace = all\n")
	_, badIgnErr := repo.TranslatePatchApplyConfig(badIgnView, repo.DefaultPatchApplyConfigInput())
	if !errors.As(badIgnErr, &convErr) || convErr.Origin.Scope != config.ScopeSystem {
		t.Fatalf("invalid apply.ignoreWhitespace err = %v (conv=%+v)", badIgnErr, convErr)
	}
}
