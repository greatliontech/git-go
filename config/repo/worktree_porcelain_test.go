package repo_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTranslateSwitchCleanAndStashConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-stash-config")

	raw := `[checkout]
	guess = false
	defaultRemote = upstream
[submodule]
	recurse = true
[clean]
	requireForce = false
[stash]
	index = true
	showPatch = true
	showIncludeUntracked = true
[core]
	abbrev = 10
[i18n]
	commitEncoding = ISO-8859-1
[rerere]
	enabled = true
	autoUpdate = true
`
	origin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"}
	parsed, err := config.Parse([]byte(raw), origin)
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	view, err := config.NewView(config.Source{Origin: origin, Entries: parsed.Entries})
	if err != nil {
		t.Fatalf("NewView: %v", err)
	}

	sw, err := repo.TranslateSwitchConfig(&view)
	if err != nil || sw.Guess || sw.DefaultRemote != "upstream" || !sw.RecurseSubmodules {
		t.Fatalf("TranslateSwitchConfig = (%+v, %v)", sw, err)
	}

	// Stream-order checkout.guess rejects an earlier malformed boolean even if later overridden,
	// whereas effective checkout.defaultRemote honors a later valid override!
	badGuessParsed, _ := config.Parse([]byte("[checkout]\n\tguess = bad\n\tguess = false\n"), origin)
	badGuessView, _ := config.NewView(config.Source{Origin: origin, Entries: badGuessParsed.Entries})
	if _, err := repo.TranslateSwitchConfig(&badGuessView); err == nil {
		t.Fatal("TranslateSwitchConfig(overridden bad checkout.guess) = nil, want error")
	}
	overrideDefRemParsed, _ := config.Parse([]byte("[checkout]\n\tdefaultRemote\n\tdefaultRemote = origin\n"), origin)
	overrideDefRemView, _ := config.NewView(config.Source{Origin: origin, Entries: overrideDefRemParsed.Entries})
	if ovSW, err := repo.TranslateSwitchConfig(&overrideDefRemView); err != nil || ovSW.DefaultRemote != "origin" {
		t.Fatalf("TranslateSwitchConfig(overridden valueless defaultRemote) = (%+v, %v), want origin", ovSW, err)
	}

	cl, err := repo.TranslateCleanConfig(&view)
	if err != nil || cl.RequireForce {
		t.Fatalf("TranslateCleanConfig = (%+v, %v)", cl, err)
	}

	st, err := repo.TranslateStashConfig(&view)
	if err != nil {
		t.Fatalf("TranslateStashConfig: %v", err)
	}
	if !st.RestoreIndex || !st.ShowStat || !st.ShowPatch || !st.ShowIncludeUntracked || st.AbbrevLen != 10 || st.Abbreviator == nil || st.CommitEncoding != "ISO-8859-1" || !st.HasRerereEnabled || !st.RerereEnabled || !st.RerereAutoUpdate {
		t.Fatalf("unexpected StashConfig: %+v", st)
	}

	defSt, err := repo.TranslateStashConfig(nil)
	if err != nil || defSt.RestoreIndex || !defSt.ShowStat || defSt.ShowPatch || defSt.AbbrevLen != -1 || defSt.Abbreviator == nil {
		t.Fatalf("TranslateStashConfig(nil) = (%+v, %v)", defSt, err)
	}

	// Verify core.abbrev false/off/no/0, auto, SHA-256 hex length, and upper-bound rejection.
	for _, falseTok := range []string{"false", "off", "no", "0"} {
		pFalse, pErr := config.Parse([]byte("[core]\n\tabbrev = "+falseTok+"\n"), origin)
		if pErr != nil {
			t.Fatal(pErr)
		}
		vFalse, vErr := config.NewView(config.Source{Origin: origin, Entries: pFalse.Entries})
		if vErr != nil {
			t.Fatal(vErr)
		}
		stSHA1, sErr := repo.TranslateStashConfigWithAbbrev(&vFalse, nil, 0, object.SHA1)
		if sErr != nil || stSHA1.AbbrevLen != 40 {
			t.Fatalf("core.abbrev=%s SHA-1 = (%+v, %v), want AbbrevLen=40", falseTok, stSHA1, sErr)
		}
		stSHA256, sErr := repo.TranslateStashConfigWithAbbrev(&vFalse, nil, 0, object.SHA256)
		if sErr != nil || stSHA256.AbbrevLen != 64 {
			t.Fatalf("core.abbrev=%s SHA-256 = (%+v, %v), want AbbrevLen=64", falseTok, stSHA256, sErr)
		}
	}

	pHigh, err := config.Parse([]byte("[core]\n\tabbrev = 99\n"), origin)
	if err != nil {
		t.Fatal(err)
	}
	vHigh, err := config.NewView(config.Source{Origin: origin, Entries: pHigh.Entries})
	if err != nil {
		t.Fatal(err)
	}
	var convErr *config.ConversionError
	if _, err := repo.TranslateStashConfig(&vHigh); !errors.As(err, &convErr) {
		t.Fatalf("core.abbrev=99 = %v, want *config.ConversionError", err)
	}
}
