package repo_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateCommitGraphConfigAndOverrides(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-config",
		"REQ-config-core",
		"REQ-config-typed-options",
	)

	// 1. Plain zero value vs DefaultCommitGraphConfig and nil/empty view.
	var zero repo.CommitGraphConfig
	if zero.Enabled || zero.GCWrite || zero.FetchWrite || zero.GenerationVersion != 0 || zero.MaxNewFilters != 0 {
		t.Fatalf("expected plain scalar zero values, got %+v", zero)
	}
	def := repo.DefaultCommitGraphConfig()
	if !def.Enabled || !def.GCWrite || def.FetchWrite ||
		def.GenerationVersion != 2 ||
		def.ChangedPaths != commitgraph.ChangedPathsInherit ||
		def.ReadBloomVersion != commitgraph.BloomVersionInherit ||
		def.DisableReadBloom ||
		def.WriteBloomVersion != commitgraph.BloomVersionInherit ||
		def.MaxNewFilters != -1 ||
		def.DisableCorrectedDate() ||
		def.DisableGenerationData() {
		t.Fatalf("unexpected DefaultCommitGraphConfig: %+v", def)
	}

	gotNil, err := repo.TranslateCommitGraphConfig(nil)
	if err != nil || gotNil != def {
		t.Fatalf("TranslateCommitGraphConfig(nil) = (%+v, %v), want (%+v, nil)", gotNil, err, def)
	}
	gotEmpty, err := repo.TranslateCommitGraphConfig(mustParseConfigView(t, config.ScopeLocal, "[core]\n\tbare = true\n"))
	if err != nil || gotEmpty != def {
		t.Fatalf("TranslateCommitGraphConfig(empty) = (%+v, %v), want (%+v, nil)", gotEmpty, err, def)
	}

	// 2. GenerationVersion=1 disables corrected-date reading and generation-data writing;
	//    changedPaths=true -> Enabled, changedPaths=false -> Inherit;
	//    changedPathsVersion matrix (-1, 0, 1, 2) and readChangedPaths fallback.
	for _, tc := range []struct {
		name              string
		raw               string
		wantEnabled       bool
		wantGCWrite       bool
		wantFetchWrite    bool
		wantGenVer        int
		wantChangedPaths  commitgraph.ChangedPathsMode
		wantReadBloomVer  commitgraph.BloomHashVersion
		wantDisableBloom  bool
		wantWriteBloomVer commitgraph.BloomHashVersion
		wantMaxNewFilters int
	}{
		{
			name: "generation-v1-changed-paths-true-version-2-max-filters",
			raw: `
[core]
	commitGraph = false
[gc]
	writeCommitGraph = false
[fetch]
	writeCommitGraph = true
[commitGraph]
	generationVersion = 1
	changedPaths = true
	changedPathsVersion = 2
	maxNewFilters = 42
`,
			wantEnabled:       false,
			wantGCWrite:       false,
			wantFetchWrite:    true,
			wantGenVer:        1,
			wantChangedPaths:  commitgraph.ChangedPathsEnabled,
			wantReadBloomVer:  commitgraph.BloomVersion2,
			wantDisableBloom:  false,
			wantWriteBloomVer: commitgraph.BloomVersion2,
			wantMaxNewFilters: 42,
		},
		{
			name: "changed-paths-false-resolves-to-inherit-and-readChangedPaths-false-resolves-to-0",
			raw: `
[commitGraph]
	changedPaths = false
	readChangedPaths = false
	maxNewFilters = 0
`,
			wantEnabled:       true,
			wantGCWrite:       true,
			wantFetchWrite:    false,
			wantGenVer:        2,
			wantChangedPaths:  commitgraph.ChangedPathsInherit,
			wantReadBloomVer:  commitgraph.BloomVersionInherit,
			wantDisableBloom:  true,
			wantWriteBloomVer: commitgraph.BloomVersion1,
			wantMaxNewFilters: 0,
		},
		{
			name: "changedPathsVersion-overrides-readChangedPaths-false-with-minus-1",
			raw: `
[commitGraph]
	readChangedPaths = false
	changedPathsVersion = -1
`,
			wantEnabled:       true,
			wantGCWrite:       true,
			wantFetchWrite:    false,
			wantGenVer:        2,
			wantChangedPaths:  commitgraph.ChangedPathsInherit,
			wantReadBloomVer:  commitgraph.BloomVersionInherit,
			wantDisableBloom:  false,
			wantWriteBloomVer: commitgraph.BloomVersionInherit,
			wantMaxNewFilters: -1,
		},
		{
			name: "changedPathsVersion-0-overrides-readChangedPaths-true",
			raw: `
[commitGraph]
	readChangedPaths = true
	changedPathsVersion = 0
`,
			wantEnabled:       true,
			wantGCWrite:       true,
			wantFetchWrite:    false,
			wantGenVer:        2,
			wantChangedPaths:  commitgraph.ChangedPathsInherit,
			wantReadBloomVer:  commitgraph.BloomVersionInherit,
			wantDisableBloom:  true,
			wantWriteBloomVer: commitgraph.BloomVersion1,
			wantMaxNewFilters: -1,
		},
		{
			name: "changedPathsVersion-1",
			raw: `
[commitGraph]
	changedPathsVersion = 1
	maxNewFilters = -5
`,
			wantEnabled:       true,
			wantGCWrite:       true,
			wantFetchWrite:    false,
			wantGenVer:        2,
			wantChangedPaths:  commitgraph.ChangedPathsInherit,
			wantReadBloomVer:  commitgraph.BloomVersion1,
			wantDisableBloom:  false,
			wantWriteBloomVer: commitgraph.BloomVersion1,
			wantMaxNewFilters: -5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := mustParseConfigView(t, config.ScopeLocal, tc.raw)
			got, err := repo.TranslateCommitGraphConfig(view)
			if err != nil {
				t.Fatalf("TranslateCommitGraphConfig: %v", err)
			}
			want := repo.CommitGraphConfig{
				Enabled:           tc.wantEnabled,
				GCWrite:           tc.wantGCWrite,
				FetchWrite:        tc.wantFetchWrite,
				GenerationVersion: tc.wantGenVer,
				ChangedPaths:      tc.wantChangedPaths,
				ReadBloomVersion:  tc.wantReadBloomVer,
				DisableReadBloom:  tc.wantDisableBloom,
				WriteBloomVersion: tc.wantWriteBloomVer,
				MaxNewFilters:     tc.wantMaxNewFilters,
			}
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}

			rOpts := got.ApplyToReaderOptions(commitgraph.DefaultReaderOptions())
			if rOpts.BloomVersion != tc.wantReadBloomVer ||
				rOpts.DisableBloom != tc.wantDisableBloom ||
				rOpts.DisableCorrectedDate != (tc.wantGenVer < 2) {
				t.Fatalf("ApplyToReaderOptions = %+v", rOpts)
			}
			wOpts := got.ApplyToWriteOptions(commitgraph.DefaultWriteOptions())
			if wOpts.ChangedPaths != tc.wantChangedPaths ||
				wOpts.BloomHashVersion != tc.wantWriteBloomVer ||
				wOpts.MaxNewFilters != tc.wantMaxNewFilters ||
				wOpts.DisableGenerationData != (tc.wantGenVer != 2) {
				t.Fatalf("ApplyToWriteOptions = %+v", wOpts)
			}
		})
	}

	// 3. Invalid generationVersion and changedPathsVersion fail with BOTH
	//    config.ErrInvalidConfig (*config.ConversionError carrying Origin) AND
	//    commitgraph.ErrInvalidOptions (*commitgraph.InvalidOptionsError).
	for _, raw := range []string{
		"[commitGraph]\n\tgenerationVersion = 0\n",
		"[commitGraph]\n\tgenerationVersion = 3\n",
		"[commitGraph]\n\tgenerationVersion = -1\n",
		"[commitGraph]\n\tgenerationVersion = bogus\n",
		"[commitGraph]\n\tgenerationVersion\n",
		"[commitGraph]\n\tchangedPathsVersion = -2\n",
		"[commitGraph]\n\tchangedPathsVersion = 3\n",
		"[commitGraph]\n\tchangedPathsVersion = bogus\n",
		"[commitGraph]\n\tchangedPathsVersion\n",
	} {
		view := mustParseConfigView(t, config.ScopeLocal, raw)
		_, err := repo.TranslateCommitGraphConfig(view)
		var convErr *config.ConversionError
		var writeErr *commitgraph.InvalidOptionsError
		if !errors.Is(err, config.ErrInvalidConfig) ||
			!errors.Is(err, commitgraph.ErrInvalidOptions) ||
			!errors.As(err, &convErr) ||
			!errors.As(err, &writeErr) ||
			convErr.Origin.Name != "test.cfg" {
			t.Fatalf("TranslateCommitGraphConfig(%q) err = %v, want ConversionError(test.cfg) wrapping InvalidOptionsError", raw, err)
		}
	}

	// 4. Other invalid config values fail with config.ErrInvalidConfig.
	for _, raw := range []string{
		"[core]\n\tcommitGraph = not-a-bool\n",
		"[gc]\n\twriteCommitGraph = not-a-bool\n",
		"[fetch]\n\twriteCommitGraph = not-a-bool\n",
		"[commitGraph]\n\tchangedPaths = not-a-bool\n",
		"[commitGraph]\n\treadChangedPaths = not-a-bool\n",
		"[commitGraph]\n\tmaxNewFilters = not-an-int\n",
		"[commitGraph]\n\tmaxNewFilters\n",
	} {
		view := mustParseConfigView(t, config.ScopeLocal, raw)
		_, err := repo.TranslateCommitGraphConfig(view)
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateCommitGraphConfig(%q) err = %v, want ErrInvalidConfig", raw, err)
		}
	}

	// 5. Explicit caller overrides win over config keys (including bypassing malformed keys)
	//    and validate explicit override values.
	badKeysView := mustParseConfigView(t, config.ScopeLocal, `
[core]
	commitGraph = bad-bool
[gc]
	writeCommitGraph = bad-bool
[fetch]
	writeCommitGraph = bad-bool
[commitGraph]
	generationVersion = 99
	changedPaths = bad-bool
	readChangedPaths = bad-bool
	changedPathsVersion = 99
	maxNewFilters = bad-int
`)
	overridden, err := repo.TranslateCommitGraphConfigWithOverrides(badKeysView, repo.CommitGraphOverrides{
		Enabled:           opt.ToggleFalse,
		GCWrite:           opt.ToggleFalse,
		FetchWrite:        opt.ToggleTrue,
		GenerationVersion: opt.Of(1),
		ChangedPaths:      opt.Of(commitgraph.ChangedPathsDisabled),
		ReadBloomVersion:  opt.Of(commitgraph.BloomVersion2),
		DisableReadBloom:  opt.ToggleTrue,
		WriteBloomVersion: opt.Of(commitgraph.BloomVersion1),
		MaxNewFilters:     opt.Of(17),
	})
	if err != nil {
		t.Fatalf("TranslateCommitGraphConfigWithOverrides(all overridden): %v", err)
	}
	if overridden.Enabled || overridden.GCWrite || !overridden.FetchWrite ||
		overridden.GenerationVersion != 1 ||
		overridden.ChangedPaths != commitgraph.ChangedPathsDisabled ||
		overridden.ReadBloomVersion != commitgraph.BloomVersion2 ||
		!overridden.DisableReadBloom ||
		overridden.WriteBloomVersion != commitgraph.BloomVersion1 ||
		overridden.MaxNewFilters != 17 {
		t.Fatalf("unexpected overridden config: %+v", overridden)
	}

	for _, badOv := range []repo.CommitGraphOverrides{
		{GenerationVersion: opt.Of(0)},
		{GenerationVersion: opt.Of(3)},
		{ChangedPaths: opt.Of(commitgraph.ChangedPathsMode(99))},
		{ReadBloomVersion: opt.Of(commitgraph.BloomHashVersion(99))},
		{WriteBloomVersion: opt.Of(commitgraph.BloomHashVersion(99))},
	} {
		if _, err := repo.TranslateCommitGraphConfigWithOverrides(nil, badOv); !errors.Is(err, commitgraph.ErrInvalidOptions) {
			t.Fatalf("TranslateCommitGraphConfigWithOverrides(%+v) = %v, want ErrInvalidOptions", badOv, err)
		}
	}
}

func TestRapidTranslateCommitGraphConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-commit-graph-config")

	rapid.Check(t, func(rt *rapid.T) {
		enabled := rapid.Bool().Draw(rt, "enabled")
		gcWrite := rapid.Bool().Draw(rt, "gcWrite")
		fetchWrite := rapid.Bool().Draw(rt, "fetchWrite")
		genVer := rapid.SampledFrom([]int{1, 2}).Draw(rt, "genVer")
		changedPaths := rapid.Bool().Draw(rt, "changedPaths")
		readChangedPaths := rapid.Bool().Draw(rt, "readChangedPaths")
		hasCPV := rapid.Bool().Draw(rt, "hasCPV")
		cpv := rapid.IntRange(-1, 2).Draw(rt, "cpv")
		maxFilters := rapid.IntRange(-5, 500).Draw(rt, "maxFilters")

		raw := fmt.Sprintf(
			"[core]\n\tcommitGraph = %v\n[gc]\n\twriteCommitGraph = %v\n[fetch]\n\twriteCommitGraph = %v\n[commitGraph]\n\tgenerationVersion = %d\n\tchangedPaths = %v\n\treadChangedPaths = %v\n\tmaxNewFilters = %d\n",
			enabled, gcWrite, fetchWrite, genVer, changedPaths, readChangedPaths, maxFilters,
		)
		if hasCPV {
			raw += fmt.Sprintf("\tchangedPathsVersion = %d\n", cpv)
		}

		srcOrigin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "rapid-cg.cfg"}
		view := mustParseConfigView(t, srcOrigin.Scope, raw)

		ov := repo.CommitGraphOverrides{
			ChangedPaths: opt.FromCond(rapid.SampledFrom([]commitgraph.ChangedPathsMode{
				commitgraph.ChangedPathsInherit,
				commitgraph.ChangedPathsDisabled,
				commitgraph.ChangedPathsEnabled,
			}).Draw(rt, "ovChangedPathsVal"), rapid.Bool().Draw(rt, "ovChangedPaths")),
			MaxNewFilters: opt.FromCond(rapid.IntRange(-1, 100).Draw(rt, "ovMaxFiltersVal"), rapid.Bool().Draw(rt, "ovMaxFilters")),
		}

		got, err := repo.TranslateCommitGraphConfigWithOverrides(view, ov)
		if err != nil {
			rt.Fatalf("TranslateCommitGraphConfigWithOverrides: %v", err)
		}
		if got.Enabled != enabled || got.GCWrite != gcWrite || got.FetchWrite != fetchWrite || got.GenerationVersion != genVer {
			rt.Fatalf("scalar mismatch: got %+v", got)
		}
		if got.DisableCorrectedDate() != (genVer < 2) || got.DisableGenerationData() != (genVer != 2) {
			rt.Fatalf("generation helpers mismatch: %+v", got)
		}

		wantCP := commitgraph.ChangedPathsInherit
		if changedPaths {
			wantCP = commitgraph.ChangedPathsEnabled
		}
		if cpOv, ok := ov.ChangedPaths.Get(); ok {
			wantCP = cpOv
		}
		if got.ChangedPaths != wantCP {
			rt.Fatalf("ChangedPaths = %v, want %v", got.ChangedPaths, wantCP)
		}

		effVer := -1
		if !readChangedPaths {
			effVer = 0
		}
		if hasCPV {
			effVer = cpv
		}
		switch effVer {
		case -1:
			if got.DisableReadBloom || got.ReadBloomVersion != commitgraph.BloomVersionInherit || got.WriteBloomVersion != commitgraph.BloomVersionInherit {
				rt.Fatalf("effVer=-1 mismatch: %+v", got)
			}
		case 0:
			if !got.DisableReadBloom || got.ReadBloomVersion != commitgraph.BloomVersionInherit || got.WriteBloomVersion != commitgraph.BloomVersion1 {
				rt.Fatalf("effVer=0 mismatch: %+v", got)
			}
		case 1:
			if got.DisableReadBloom || got.ReadBloomVersion != commitgraph.BloomVersion1 || got.WriteBloomVersion != commitgraph.BloomVersion1 {
				rt.Fatalf("effVer=1 mismatch: %+v", got)
			}
		case 2:
			if got.DisableReadBloom || got.ReadBloomVersion != commitgraph.BloomVersion2 || got.WriteBloomVersion != commitgraph.BloomVersion2 {
				rt.Fatalf("effVer=2 mismatch: %+v", got)
			}
		}

		wantMax := ov.MaxNewFilters.ValueOr(maxFilters)
		if got.MaxNewFilters != wantMax {
			rt.Fatalf("MaxNewFilters = %d, want %d", got.MaxNewFilters, wantMax)
		}
	})
}
