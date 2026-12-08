package repo_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateRerereConfigAndCutoffs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-enable",
		"REQ-rerere-config",
		"REQ-rerere-cutoffs",
		"REQ-rerere-cutoff-invalid",
	)
	ctx := context.Background()

	// 1. Unset rerere.enabled inspects whether commonTree has an `rr-cache` directory.
	memTree := filetree.NewMem(filetree.MemOptions{})
	cfg0, err := repo.TranslateRerereConfig(ctx, nil, memTree, repo.RerereConfigOverrides{})
	if err != nil || cfg0.Enabled || cfg0.AutoUpdate {
		t.Fatalf("empty tree TranslateRerereConfig = (%+v, %v), want disabled/false", cfg0, err)
	}
	// Regular file named `rr-cache` is NOT a directory -> remains disabled.
	_ = memTree.PublishFile(ctx, "rr-cache", []byte("not-a-dir"), filetree.WriteOptions{})
	cfgFile, err := repo.TranslateRerereConfig(ctx, nil, memTree, repo.RerereConfigOverrides{})
	if err != nil || cfgFile.Enabled {
		t.Fatalf("file rr-cache TranslateRerereConfig = (%+v, %v), want disabled", cfgFile, err)
	}
	_ = memTree.Remove(ctx, "rr-cache")
	_ = memTree.MkdirAll(ctx, "rr-cache")
	cfgDir, err := repo.TranslateRerereConfig(ctx, nil, memTree, repo.RerereConfigOverrides{})
	if err != nil || !cfgDir.Enabled {
		t.Fatalf("dir rr-cache TranslateRerereConfig = (%+v, %v), want enabled", cfgDir, err)
	}

	// 2. Explicit rerere.enabled=false disables even when rr-cache directory exists!
	vFalse := mustParseLocalConfigView(t, "[rerere]\n\tenabled = false\n\tautoupdate = true\n")
	cfgFalse, err := repo.TranslateRerereConfig(ctx, vFalse, memTree, repo.RerereConfigOverrides{})
	if err != nil || cfgFalse.Enabled || !cfgFalse.AutoUpdate {
		t.Fatalf("rerere.enabled=false TranslateRerereConfig = (%+v, %v), want Enabled=false, AutoUpdate=true", cfgFalse, err)
	}

	// 3. Explicit caller overrides win over config values.
	cfgOvr, err := repo.TranslateRerereConfig(ctx, vFalse, memTree, repo.RerereConfigOverrides{
		Enabled:    opt.ToggleTrue,
		AutoUpdate: opt.ToggleFalse,
	})
	if err != nil || !cfgOvr.Enabled || cfgOvr.AutoUpdate {
		t.Fatalf("overrides TranslateRerereConfig = (%+v, %v), want Enabled=true, AutoUpdate=false", cfgOvr, err)
	}

	// 4. Cutoffs: defaults 60 / 15 days, numeric 0 -> now.Unix(), "now" -> ExpiryAll, "never" -> ExpiryNever.
	now := time.Unix(1_700_000_000, 0).UTC()
	defCut, err := repo.TranslateRerereCutoffs(nil, now, repo.RerereCutoffOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if defCut.Resolved != (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: now.Unix() - 60*86400}) {
		t.Fatalf("default Resolved = %+v", defCut.Resolved)
	}
	if defCut.Unresolved != (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: now.Unix() - 15*86400}) {
		t.Fatalf("default Unresolved = %+v", defCut.Unresolved)
	}

	vZeroAndNow := mustParseLocalConfigView(t, "[gc]\n\trerereResolved = 0\n\trerereUnresolved = now\n")
	cutZN, err := repo.TranslateRerereCutoffs(vZeroAndNow, now, repo.RerereCutoffOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cutZN.Resolved != (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: now.Unix()}) {
		t.Fatalf("numeric 0 Resolved = %+v, want ExpiryInstant(%d)", cutZN.Resolved, now.Unix())
	}
	if cutZN.Unresolved.Kind != gitdate.ExpiryAll {
		t.Fatalf(`"now" Unresolved = %+v, want ExpiryAll`, cutZN.Unresolved)
	}

	vNever := mustParseLocalConfigView(t, "[gc]\n\trerereResolved = never\n\trerereUnresolved = 5.days.ago\n")
	cutNever, err := repo.TranslateRerereCutoffs(vNever, now, repo.RerereCutoffOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cutNever.Resolved.Kind != gitdate.ExpiryNever {
		t.Fatalf(`"never" Resolved = %+v, want ExpiryNever`, cutNever.Resolved)
	}
	if cutNever.Unresolved != (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: now.Unix() - 5*86400}) {
		t.Fatalf(`"5.days.ago" Unresolved = %+v`, cutNever.Unresolved)
	}

	// 5. Invalid cutoff fails with *config.ConversionError (`config.ErrInvalidConfig`) preserving key, origin, and original value!
	vBad := mustParseLocalConfigView(t, "[gc]\n\trerereResolved = definitely-not-a-date\n")
	_, err = repo.TranslateRerereCutoffs(vBad, now, repo.RerereCutoffOverrides{})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("invalid cutoff error = %v, want config.ErrInvalidConfig", err)
	}
	var convErr *config.ConversionError
	if !errors.As(err, &convErr) || convErr.Key.Name() != "rerereresolved" || convErr.Origin.Name != ".git/config" || convErr.Value != "definitely-not-a-date" {
		t.Fatalf("ConversionError = %+v, want key/origin/value preserved", convErr)
	}
}

func TestTranslateRerereCutoffsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-rerere-cutoffs", "REQ-rerere-cutoff-invalid")
	rapid.Check(t, func(rt *rapid.T) {
		nowSec := rapid.Int64Range(1_000_000, 2_000_000_000).Draw(rt, "nowSec")
		days := rapid.Int64Range(-10_000, 10_000).Draw(rt, "days")
		now := time.Unix(nowSec, 0).UTC()
		raw := fmt.Sprintf("[gc]\n\trerereResolved = %d\n", days)
		src, err := config.Parse([]byte(raw), config.Origin{Scope: config.ScopeLocal})
		if err != nil {
			rt.Fatal(err)
		}
		v, err := config.NewView(src)
		if err != nil {
			rt.Fatal(err)
		}
		cut, err := repo.TranslateRerereCutoffs(&v, now, repo.RerereCutoffOverrides{})
		if err != nil {
			rt.Fatal(err)
		}
		want := nowSec - days*86400
		if cut.Resolved.Kind != gitdate.ExpiryInstant || cut.Resolved.Unix != want {
			rt.Fatalf("days=%d -> got %+v, want instant %d", days, cut.Resolved, want)
		}
	})
}
