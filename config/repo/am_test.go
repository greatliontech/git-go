package repo_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateAMConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-mail-config",
	)

	// 1. Defaults on nil view.
	def, err := repo.TranslateAMConfig(nil, repo.DefaultAMConfigInput())
	if err != nil {
		t.Fatalf("TranslateAMConfig(nil): %v", err)
	}
	if def.ThreeWay || def.KeepCR || def.MessageID || def.MailInfo.QuotedCR != repo.QuotedCRWarn || def.Apply.ThreeWay.Policy != patch.ThreeWayNone {
		t.Fatalf("unexpected DefaultAMConfig: %+v", def)
	}

	// 2. Full `am.*` + `mailinfo.*` + `apply.*` translation.
	view := mustParseLocalConfigView(t, `
[am]
	threeWay = true
	keepcr = true
	messageid = true
[mailinfo]
	scissors = true
	quotedCR = strip
[apply]
	whitespace = fix
`)
	got, err := repo.TranslateAMConfig(view, repo.DefaultAMConfigInput())
	if err != nil {
		t.Fatalf("TranslateAMConfig(all keys): %v", err)
	}
	if !got.ThreeWay || !got.KeepCR || !got.MessageID || !got.MailInfo.Scissors ||
		got.MailInfo.QuotedCR != repo.QuotedCRStrip || got.Apply.WhitespaceAction != patch.WhitespaceFix ||
		got.Apply.ThreeWay.Policy != patch.ThreeWayFallbackAfterFailure {
		t.Fatalf("translated AMConfig mismatch: %+v", got)
	}

	// 3. Explicit caller overrides win over `am.*` config.
	in := repo.DefaultAMConfigInput()
	in.ThreeWay = opt.ToggleFalse
	in.KeepCR = opt.ToggleFalse
	in.MessageID = opt.ToggleFalse
	gotExplicit, err := repo.TranslateAMConfig(view, in)
	if err != nil || gotExplicit.ThreeWay || gotExplicit.KeepCR || gotExplicit.MessageID {
		t.Fatalf("TranslateAMConfig(explicit false) = (%+v, %v)", gotExplicit, err)
	}

	badView := mustParseLocalConfigView(t, "[am]\n\tthreeWay = not-a-bool\n")
	if _, err := repo.TranslateAMConfig(badView, repo.DefaultAMConfigInput()); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateAMConfig(invalid bool) = %v, want ErrInvalidConfig", err)
	}
}

func TestPropertyTranslateAMConfigExplicitPrecedence(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		tw := rapid.Bool().Draw(rt, "tw")
		kc := rapid.Bool().Draw(rt, "kc")
		mid := rapid.Bool().Draw(rt, "mid")
		view := mustParseLocalConfigView(t, "[am]\n\tthreeWay = true\n\tkeepcr = true\n\tmessageid = true\n")
		in := repo.DefaultAMConfigInput()
		in.ThreeWay = opt.ToggleOf(tw)
		in.KeepCR = opt.ToggleOf(kc)
		in.MessageID = opt.ToggleOf(mid)
		got, err := repo.TranslateAMConfig(view, in)
		if err != nil {
			rt.Fatal(err)
		}
		if got.ThreeWay != tw || got.KeepCR != kc || got.MessageID != mid {
			rt.Fatalf("explicit precedence violated: got (%v, %v, %v), want (%v, %v, %v)",
				got.ThreeWay, got.KeepCR, got.MessageID, tw, kc, mid)
		}
	})
}
