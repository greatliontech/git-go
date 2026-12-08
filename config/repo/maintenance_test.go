package repo_test

import (
	"context"
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"pgregory.net/rapid"
)

func parseMaintView(t *testing.T, name, raw string) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  name,
	})
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("config.NewView: %v", err)
	}
	return &v
}

func TestTranslateMaintenanceConfigFullCatalogPrecedenceAndOrigins(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-fetch-graph",
		"REQ-maintenance-strategy",
		"REQ-maintenance-strategy-invalid",
		"REQ-maintenance-schedule-select",
		"REQ-maintenance-config",
		"REQ-maintenance-pack-config",
		"REQ-maintenance-expiry",
		"REQ-maintenance-config-execution",
		"REQ-maintenance-repack-search",
		"REQ-maintenance-repack-switches",
		"REQ-maintenance-unmapped-config",
		"REQ-maintenance-layer-options",
	)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	defCfg := repo.DefaultMaintenanceConfig(now)
	if defCfg.GCAuto != 6700 || defCfg.GCAutoPackLimit != 50 || !defCfg.MaintenanceAuto || !defCfg.ReceiveAutoGC {
		t.Fatalf("unexpected defaults: %+v", defCfg)
	}

	raw := `
[gc]
	auto = 1200
	autoPackLimit = 25
	pruneExpire = 7.days.ago
	worktreePruneExpire = 1.month.ago
	reflogExpire = 14.days.ago
	reflogExpireUnreachable = 45.days.ago
	rerereResolved = 20
	rerereUnresolved = 5
	packRefs = notbare
	cruftPacks = false
	maxCruftSize = 10m
	bigPackThreshold = 50m
	aggressiveWindow = 300
	aggressiveDepth = 60
	repackFilter = blob:limit=1m
	repackFilterTo = /tmp/filter-packs/pack
	autoDetach = false
	logExpiry = 2.days.ago
	recentObjectsHook = /usr/bin/hook-a
	recentObjectsHook = /usr/bin/hook-b
[gc "refs/heads/tmp/*"]
	reflogExpire = 3.days.ago
[maintenance]
	auto = false
	strategy = INCREMENTAL
	repo = /repos/one
	repo = /repos/two
[maintenance "loose-objects"]
	auto = 250
	enabled = true
	schedule = hourly
	batchSize = 10k
[maintenance "geometric-repack"]
	splitFactor = 4
	schedule = unknown-custom
[core]
	compression = 3
	commitGraph = true
	multiPackIndex = true
[fetch]
	writeCommitGraph = true
[feature]
	experimental = true
[pack]
	compression = 7
	window = 20
	depth = 40
	threads = 4
	windowMemory = 64m
	packSizeLimit = 128m
	indexVersion = 2
	allowPackReuse = multi
	deltaCacheSize = 32m
	deltaCacheLimit = 500
	readReverseIndex = false
	writeReverseIndex = true
	writeBitmaps = false
	island = refs/heads/([a-z]+)
	islandCore = main
[repack]
	writeBitmaps = true
	useDeltaBaseOffset = false
	packKeptObjects = true
	updateServerInfo = false
	midxMustContainCruft = false
	midxSplitFactor = 3
	midxNewLayerThreshold = 12
	useDeltaIslands = true
	cruftWindow = 15
	cruftDepth = 25
	cruftThreads = 2
	cruftWindowMemory = 16m
[receive]
	autogc = false
`
	view := parseMaintView(t, ".git/config", raw)
	got, notices, err := repo.TranslateMaintenanceConfig(ctx, view, now, stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true}), repo.MaintenanceOverrides{})
	if err != nil {
		t.Fatalf("TranslateMaintenanceConfig: %v (notices=%+v)", err, notices)
	}

	if got.GCAuto != 1200 || got.GCAutoPackLimit != 25 || got.MaintenanceAuto || got.ReceiveAutoGC {
		t.Fatalf("thresholds/switches mismatch: %+v", got)
	}
	if got.Strategy != "incremental" || !got.HasStrategy || got.StrategyOrigin == nil || got.StrategyOrigin.Name != ".git/config" {
		t.Fatalf("strategy mismatch: %+v", got)
	}
	if got.GCAutoDetach || got.MaintenanceAutoDetach {
		t.Fatalf("expected gc.autoDetach=false to propagate to MaintenanceAutoDetach: %+v", got)
	}
	if got.PackRefs != repo.GCPackRefsNotBare || got.CruftPacks || got.MaxCruftSize != 10<<20 || got.BigPackThreshold != 50<<20 {
		t.Fatalf("GC repack settings mismatch: %+v", got)
	}
	// `pack.compression` (7) overrides `core.compression` (3).
	if got.PackCompression != 7 || !got.HasPackCompression {
		t.Fatalf("PackCompression = %d, want 7", got.PackCompression)
	}
	if got.AllowPackReuse != repo.PackReuseMulti || got.DeltaCacheSize != 32<<20 || got.DeltaCacheLimit != 500 {
		t.Fatalf("no-op accepted pack settings mismatch: %+v", got)
	}
	if !got.UsePathWalk || !got.UseDeltaIslands || len(got.Islands.Rules) != 1 || got.Islands.Rules[0].Pattern != "^refs/heads/([a-z]+)" || got.Islands.CoreIsland != "main" || !got.Islands.HasCoreIsland {
		t.Fatalf("path-walk / island settings mismatch: %+v", got)
	}
	// `repack.writeBitmaps=true` appeared after `pack.writeBitmaps=false`, so last-seen wins in `got.Bitmap`!
	if !got.Bitmap.WriteBitmaps || !got.Bitmap.HasWriteBitmaps {
		t.Fatalf("Bitmap.WriteBitmaps = (%v, %v), want (true, true)", got.Bitmap.WriteBitmaps, got.Bitmap.HasWriteBitmaps)
	}
	if len(got.RecentObjectsHooks) != 2 || len(got.RegisteredRepos) != 2 {
		t.Fatalf("hooks/repos mismatch: hooks=%+v repos=%+v", got.RecentObjectsHooks, got.RegisteredRepos)
	}
	// Unknown configured schedule maps to `"none"` (`REQ-maintenance-schedule-select`).
	if got.TaskSchedule["geometric-repack"] != "none" || got.TaskSchedule["loose-objects"] != "hourly" {
		t.Fatalf("TaskSchedule = %+v", got.TaskSchedule)
	}
	if !got.CommitGraph.FetchWrite || got.LooseBatchSize != 10*1024 || got.GeometricSplitFactor != 4 || got.MIDXSplitFactor != 3 || got.MIDXNewLayerThreshold != 12 {
		t.Fatalf("layer/batch/fetch-graph mismatch: %+v", got)
	}
	wantRerereResolved := gitdate.DaysAgoCutoff(now, 20)
	wantRerereUnresolved := gitdate.DaysAgoCutoff(now, 5)
	if got.RerereResolved != wantRerereResolved || got.RerereUnresolved != wantRerereUnresolved {
		t.Fatalf("rerere cutoffs = (%+v, %+v), want (%+v, %+v)", got.RerereResolved, got.RerereUnresolved, wantRerereResolved, wantRerereUnresolved)
	}

	// Standalone prune without explicit override selects `ExpiryAll` (zero grace) rather than 2 weeks (`REQ-maintenance-expiry`)!
	stdPrune, _, err := repo.TranslateMaintenanceConfig(ctx, view, now, nil, repo.MaintenanceOverrides{
		StandalonePrune: true,
		UseDeltaIslands: opt.ToggleFalse,
		PackCompression: opt.Of(2),
	})
	if err != nil {
		t.Fatalf("TranslateMaintenanceConfig(StandalonePrune): %v", err)
	}
	if stdPrune.PruneExpire.Kind != gitdate.ExpiryAll || stdPrune.PruneGrace != 0 || stdPrune.PackCompression != 2 {
		t.Fatalf("StandalonePrune / explicit override mismatch: %+v", stdPrune)
	}

	// Invalid configured values fail with `config.ErrInvalidConfig` preserving `Origin`!
	for _, badINI := range []string{
		"[maintenance]\n\tstrategy = none\n",
		"[maintenance]\n\tstrategy = bogus\n",
		"[maintenance \"geometric-repack\"]\n\tsplitFactor = 1\n",
		"[repack]\n\tmidxSplitFactor = 1\n",
		"[repack]\n\tmidxNewLayerThreshold = 0\n",
		"[pack]\n\tindexVersion = 3\n",
		"[pack]\n\tcompression = 12\n",
		"[gc]\n\tpackRefs = invalid\n",
		"[gc]\n\trerereResolved = not-a-date\n",
		"[repack]\n\tuseDeltaIslands = true\n[pack]\n\tisland = [unclosed\n",
	} {
		badView := parseMaintView(t, "bad.cfg", badINI)
		_, _, bErr := repo.TranslateMaintenanceConfig(ctx, badView, now, stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true}), repo.MaintenanceOverrides{})
		var convErr *config.ConversionError
		if !errors.Is(bErr, config.ErrInvalidConfig) || !errors.As(bErr, &convErr) || convErr.Origin.Name != "bad.cfg" {
			t.Fatalf("badINI %q: err = %v, want *ConversionError with Origin.Name=bad.cfg", badINI, bErr)
		}
	}
}

func TestResolvePruneGraceProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-expiry",
	)

	rapid.Check(t, func(rt *rapid.T) {
		roundSec := rapid.Int64Range(1_000_000, 2_000_000_000).Draw(rt, "roundSec")
		cutSec := rapid.Int64Range(1_000_000, 2_000_000_000).Draw(rt, "cutSec")
		roundStart := time.Unix(roundSec, 0).UTC()

		gNever, retainNever := repo.ResolvePruneGrace(gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever}, roundStart)
		if !retainNever || gNever != 0 {
			rt.Fatalf("ExpiryNever = (%v, %v)", gNever, retainNever)
		}
		gAll, retainAll := repo.ResolvePruneGrace(gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}, roundStart)
		if retainAll || gAll != 0 {
			rt.Fatalf("ExpiryAll = (%v, %v)", gAll, retainAll)
		}
		gInst, retainInst := repo.ResolvePruneGrace(gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: cutSec}, roundStart)
		if retainInst {
			rt.Fatalf("ExpiryInstant unexpectedly retained all")
		}
		want := max(time.Duration(0), time.Duration(roundSec-cutSec)*time.Second)
		if gInst != want {
			rt.Fatalf("round=%d cut=%d: got %v, want %v", roundSec, cutSec, gInst, want)
		}
	})
}

func TestResolveRepackSwitchesPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-repack-switches",
		"REQ-maintenance-repack-admission",
	)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// 1. Default config + explicit WriteBitmaps without MIDX -> CopyKeptObjects defaults to true (`REQ-maintenance-repack-switches`).
	base := repo.DefaultMaintenanceConfig(now)
	base.MultiPackIndex = false
	ch1 := repo.ResolveRepackSwitches(base, repo.RepackSwitchOverrides{
		WriteBitmaps: opt.ToggleTrue,
	})
	if !ch1.WriteBitmaps || !ch1.CopyKeptObjects || ch1.WriteMIDX != repo.RepackMIDXNone {
		t.Fatalf("explicit WriteBitmaps without MIDX: %+v", ch1)
	}

	// 2. Configured `repack.writeBitmaps=true` with `core.multiPackIndex=false` on incremental/geometric
	// preserves `WriteBitmaps: true` so `porcelain/maintenance.Repack` refuses incremental bitmap output without MIDX!
	cfgBM := repo.DefaultMaintenanceConfig(now)
	cfgBM.MultiPackIndex = false
	cfgBM.Bitmap.WriteBitmaps = true
	cfgBM.Bitmap.HasWriteBitmaps = true
	ch2 := repo.ResolveRepackSwitches(cfgBM, repo.RepackSwitchOverrides{
		Geometric: true,
	})
	if !ch2.WriteBitmaps || ch2.WriteMIDX != repo.RepackMIDXNone || ch2.CopyKeptObjects {
		t.Fatalf("configured WriteBitmaps on geometric without MIDX: %+v", ch2)
	}

	// 3. Promisor eviction suppresses configured `repack.writeBitmaps=true`, while preserving explicit `WriteBitmaps=true` for rejection.
	ch3 := repo.ResolveRepackSwitches(cfgBM, repo.RepackSwitchOverrides{
		DropFiltered: true,
	})
	if ch3.WriteBitmaps {
		t.Fatalf("expected configured WriteBitmaps to be suppressed on DropFiltered: %+v", ch3)
	}
	ch4 := repo.ResolveRepackSwitches(cfgBM, repo.RepackSwitchOverrides{
		DropFiltered: true,
		WriteBitmaps: opt.ToggleTrue,
	})
	if !ch4.WriteBitmaps {
		t.Fatalf("expected explicit WriteBitmaps=true to remain set for DropFiltered admission refusal: %+v", ch4)
	}

	// 4. Configured `core.multiPackIndex=true` on geometric mode selects `RepackMIDXSingle` unless explicitly overridden.
	cfgMIDX := repo.DefaultMaintenanceConfig(now)
	cfgMIDX.MultiPackIndex = true
	ch5 := repo.ResolveRepackSwitches(cfgMIDX, repo.RepackSwitchOverrides{
		Geometric: true,
	})
	if ch5.WriteMIDX != repo.RepackMIDXSingle {
		t.Fatalf("expected RepackMIDXSingle on geometric with core.multiPackIndex=true, got %+v", ch5)
	}
	ch6 := repo.ResolveRepackSwitches(cfgMIDX, repo.RepackSwitchOverrides{
		Geometric: true,
		WriteMIDX: opt.Of(repo.RepackMIDXNone),
	})
	if ch6.WriteMIDX != repo.RepackMIDXNone {
		t.Fatalf("expected explicit RepackMIDXNone override to win, got %+v", ch6)
	}

	// 5. Explicit `MaintenanceOverrides{WriteBitmaps: opt.ToggleTrue}` passed into
	// `TranslateMaintenanceConfig` (`WriteBitmapsOrigin == nil`) is honored as explicit bitmap selection
	// by `ResolveRepackSwitches` for both `CopyKeptObjects` inference and `DropFiltered` preservation!
	vNoMIDX := parseMaintView(t, ".git/config", "[core]\n\tmultiPackIndex = false\n[repack]\n\twriteBitmaps = false\n")
	cfgExplicitBM, _, err := repo.TranslateMaintenanceConfig(context.Background(), vNoMIDX, now, nil, repo.MaintenanceOverrides{
		WriteBitmaps: opt.ToggleTrue,
	})
	if err != nil {
		t.Fatalf("TranslateMaintenanceConfig(explicit WriteBitmaps): %v", err)
	}
	ch7 := repo.ResolveRepackSwitches(cfgExplicitBM, repo.RepackSwitchOverrides{})
	if !ch7.WriteBitmaps || !ch7.CopyKeptObjects || ch7.WriteMIDX != repo.RepackMIDXNone {
		t.Fatalf("ResolveRepackSwitches with MaintenanceOverrides.WriteBitmaps=true: got %+v, want WriteBitmaps=true CopyKeptObjects=true", ch7)
	}
	ch8 := repo.ResolveRepackSwitches(cfgExplicitBM, repo.RepackSwitchOverrides{DropFiltered: true})
	if !ch8.WriteBitmaps {
		t.Fatalf("ResolveRepackSwitches(DropFiltered) suppressed explicit MaintenanceOverrides.WriteBitmaps: %+v", ch8)
	}

	// Zero-value `gitdate.ExpiryCutoff{}` (`ExpiryUnset`) treats unset grace as retain-all rather than 1970 epoch.
	if grace, retainAll := repo.ResolvePruneGrace(gitdate.ExpiryCutoff{}, now); grace != 0 || !retainAll {
		t.Fatalf("ResolvePruneGrace(ExpiryUnset) = (%v, %v), want (0, true)", grace, retainAll)
	}
}
