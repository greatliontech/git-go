package stores_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateIndexOptionsVersionPrecedenceAndStatSettings(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-inputs",
		"REQ-index-file-config-version",
		"REQ-index-file-stat-options",
		"REQ-index-file-stat-default",
		"REQ-index-file-stat-minimal",
	)

	emptyEnv := host.NewEnvironment(host.EnvironmentOptions{})

	// 1. Default when unset: Version == 0, FileName == "index", WriteCacheTree == true,
	// MaxSplitPercent == DefaultMaxSplitPercent (20), CheckStatFull, TrustCTime=true.
	opts0, err := cfgstores.TranslateIndexOptions(nil, emptyEnv, 0)
	if err != nil {
		t.Fatalf("TranslateIndexOptions default: %v", err)
	}
	if err := opts0.Validate(); err != nil {
		t.Fatalf("TranslateIndexOptions default Validate(): %v", err)
	}
	if opts0.Version != 0 || opts0.SkipHash || opts0.SplitIndex || !opts0.WriteCacheTree ||
		opts0.FileName != "index" || opts0.MaxSplitPercent != idxfile.DefaultMaxSplitPercent {
		t.Fatalf("unexpected default options: %+v", opts0)
	}
	if opts0.StatOptions.CheckStat != index.CheckStatFull || !opts0.StatOptions.TrustCTime || !opts0.StatOptions.CheckExecutable || !opts0.StatOptions.SupportSymlinks {
		t.Fatalf("unexpected default StatOptions: %+v", opts0.StatOptions)
	}

	// 2. feature.manyFiles=true selects Version=4 when index.version and GIT_INDEX_VERSION are unset (REQ-index-file-config-version).
	vMany := mustParseConfigView(t, config.ScopeLocal, "[feature]\n\tmanyFiles = true\n")
	optsMany, err := cfgstores.TranslateIndexOptions(vMany, emptyEnv, 0)
	if err != nil {
		t.Fatalf("TranslateIndexOptions manyFiles: %v", err)
	}
	if optsMany.Version != 4 {
		t.Fatalf("expected Version=4 from feature.manyFiles=true, got %d", optsMany.Version)
	}

	// 3. index.version overrides feature.manyFiles; splitIndex.maxPercentChange translates 0..100.
	vIdxVer := mustParseConfigView(t, config.ScopeLocal, "[feature]\n\tmanyFiles = true\n[index]\n\tversion = 2\n\tskipHash = true\n[core]\n\tsplitIndex = true\n\tcheckStat = minimal\n\ttrustctime = false\n\tfileMode = false\n\tsymlinks = false\n[splitIndex]\n\tmaxPercentChange = 35\n")
	optsCfg, err := cfgstores.TranslateIndexOptions(vIdxVer, emptyEnv, 0)
	if err != nil {
		t.Fatalf("TranslateIndexOptions config: %v", err)
	}
	if optsCfg.Version != 2 || !optsCfg.SkipHash || !optsCfg.SplitIndex || optsCfg.MaxSplitPercent != 35 {
		t.Fatalf("unexpected optsCfg: %+v", optsCfg)
	}
	if optsCfg.StatOptions.CheckStat != index.CheckStatMinimal || optsCfg.StatOptions.TrustCTime || optsCfg.StatOptions.CheckExecutable || optsCfg.StatOptions.SupportSymlinks {
		t.Fatalf("unexpected optsCfg.StatOptions: %+v", optsCfg.StatOptions)
	}

	// Boundary values for splitIndex.maxPercentChange: 0, 20, 100 succeed; -1 and 101 fail with ErrInvalidOption.
	for _, validPct := range []int{0, 20, 100} {
		vPct := mustParseConfigView(t, config.ScopeLocal, fmt.Sprintf("[splitIndex]\n\tmaxPercentChange = %d\n", validPct))
		gotOpts, pErr := cfgstores.TranslateIndexOptions(vPct, emptyEnv, 0)
		if pErr != nil {
			t.Fatalf("TranslateIndexOptions(maxPercentChange=%d): %v", validPct, pErr)
		}
		if gotOpts.MaxSplitPercent != validPct {
			t.Fatalf("MaxSplitPercent = %d, want %d", gotOpts.MaxSplitPercent, validPct)
		}
	}
	for _, invalidPct := range []int{-1, 101} {
		vBadPct := mustParseConfigView(t, config.ScopeLocal, fmt.Sprintf("[splitIndex]\n\tmaxPercentChange = %d\n", invalidPct))
		_, pErr := cfgstores.TranslateIndexOptions(vBadPct, emptyEnv, 0)
		if !errors.Is(pErr, index.ErrInvalidOption) {
			t.Fatalf("TranslateIndexOptions(maxPercentChange=%d) = %v, want ErrInvalidOption", invalidPct, pErr)
		}
		var ioe *index.InvalidOptionError
		if !errors.As(pErr, &ioe) || ioe.Field != "splitIndex.maxPercentChange" {
			t.Fatalf("expected InvalidOptionError{Field: \"splitIndex.maxPercentChange\"}, got %+v", ioe)
		}
	}

	// 4. GIT_INDEX_VERSION overrides index.version and feature.manyFiles.
	envV3 := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_INDEX_VERSION": "3"},
	})
	optsEnv, err := cfgstores.TranslateIndexOptions(vIdxVer, envV3, 0)
	if err != nil {
		t.Fatalf("TranslateIndexOptions env: %v", err)
	}
	if optsEnv.Version != 3 {
		t.Fatalf("expected Version=3 from GIT_INDEX_VERSION, got %d", optsEnv.Version)
	}

	// 5. Explicit version argument overrides GIT_INDEX_VERSION, index.version, and feature.manyFiles.
	optsExplicit, err := cfgstores.TranslateIndexOptions(vIdxVer, envV3, 4)
	if err != nil {
		t.Fatalf("TranslateIndexOptions explicit: %v", err)
	}
	if optsExplicit.Version != 4 {
		t.Fatalf("expected Version=4 from explicitVersion, got %d", optsExplicit.Version)
	}

	// 6. Invalid explicit version, GIT_INDEX_VERSION, index.version, or core.checkStat fails with index.ErrInvalidOption.
	if _, err := cfgstores.TranslateIndexOptions(vIdxVer, emptyEnv, 5); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for explicitVersion=5, got %v", err)
	}
	badEnv := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_INDEX_VERSION": "1"},
	})
	if _, err := cfgstores.TranslateIndexOptions(vIdxVer, badEnv, 0); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for GIT_INDEX_VERSION=1, got %v", err)
	}
	badVerView := mustParseConfigView(t, config.ScopeLocal, "[index]\n\tversion = 9\n")
	if _, err := cfgstores.TranslateIndexOptions(badVerView, emptyEnv, 0); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for index.version=9, got %v", err)
	}
	badStatView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tcheckStat = bogus\n")
	if _, err := cfgstores.TranslateIndexOptions(badStatView, emptyEnv, 0); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for core.checkStat=bogus, got %v", err)
	}

	// 7. core.lockfilePid and core.sharedRepository translate into CompanionPID and Perm.
	vLockPID := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tlockfilePid = true\n\tsharedRepository = group\n")
	optsPIDZero, err := cfgstores.TranslateIndexOptions(vLockPID, emptyEnv, 0)
	if err != nil || optsPIDZero.CompanionPID != 0 || optsPIDZero.Perm.Kind != fsio.SharedPermGroup {
		t.Fatalf("TranslateIndexOptions(lockfilePid=true, sharedRepository=group, PID=0) = (%+v, %v)", optsPIDZero, err)
	}
	envWithPID := host.NewEnvironment(host.EnvironmentOptions{PID: 5678})
	optsPIDSet, err := cfgstores.TranslateIndexOptions(vLockPID, envWithPID, 0)
	if err != nil || optsPIDSet.CompanionPID != 5678 || optsPIDSet.Perm.Kind != fsio.SharedPermGroup {
		t.Fatalf("TranslateIndexOptions(lockfilePid=true, PID=5678) = (%+v, %v), want CompanionPID=5678 Perm=group", optsPIDSet, err)
	}
	badLockPID := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tlockfilePid = not-a-bool\n")
	if _, err := cfgstores.TranslateIndexOptions(badLockPID, envWithPID, 0); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid core.lockfilePid, got %v", err)
	}
	badSharedRepo := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tsharedRepository = 0444\n")
	if _, err := cfgstores.TranslateIndexOptions(badSharedRepo, envWithPID, 0); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid core.sharedRepository=0444, got %v", err)
	}
}

func TestTranslateIndexOptionsPropertyRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-inputs",
		"REQ-index-file-config-version",
		"REQ-index-file-stat-options",
	)

	rapid.Check(t, func(rt *rapid.T) {
		explicit := rapid.SampledFrom([]uint32{0, 2, 3, 4}).Draw(rt, "explicit")
		envVer := rapid.SampledFrom([]string{"", "2", "3", "4"}).Draw(rt, "envVer")
		cfgVer := rapid.SampledFrom([]string{"", "2", "3", "4"}).Draw(rt, "cfgVer")
		manyFiles := rapid.Bool().Draw(rt, "manyFiles")
		hasMaxPct := rapid.Bool().Draw(rt, "hasMaxPct")
		maxPct := rapid.IntRange(-50, 150).Draw(rt, "maxPct")

		var cfgText string
		if manyFiles {
			cfgText += "[feature]\n\tmanyFiles = true\n"
		}
		if cfgVer != "" {
			cfgText += "[index]\n\tversion = " + cfgVer + "\n"
		}
		if hasMaxPct {
			cfgText += fmt.Sprintf("[splitIndex]\n\tmaxPercentChange = %d\n", maxPct)
		}
		view := mustParseConfigView(rt, config.ScopeLocal, cfgText)
		vars := map[string]string{}
		if envVer != "" {
			vars["GIT_INDEX_VERSION"] = envVer
		}
		e := host.NewEnvironment(host.EnvironmentOptions{Env: vars})

		opts, err := cfgstores.TranslateIndexOptions(view, e, explicit)
		if hasMaxPct && (maxPct < 0 || maxPct > 100) {
			if !errors.Is(err, index.ErrInvalidOption) {
				rt.Fatalf("expected ErrInvalidOption for maxPercentChange=%d, got %v", maxPct, err)
			}
			return
		}
		if err != nil {
			rt.Fatalf("TranslateIndexOptions: %v", err)
		}

		wantMaxPct := idxfile.DefaultMaxSplitPercent
		if hasMaxPct {
			wantMaxPct = maxPct
		}
		if opts.MaxSplitPercent != wantMaxPct {
			rt.Fatalf("opts.MaxSplitPercent = %d, want %d", opts.MaxSplitPercent, wantMaxPct)
		}

		var want uint32
		switch {
		case explicit != 0:
			want = explicit
		case envVer == "2":
			want = 2
		case envVer == "3":
			want = 3
		case envVer == "4":
			want = 4
		case cfgVer == "2":
			want = 2
		case cfgVer == "3":
			want = 3
		case cfgVer == "4":
			want = 4
		case manyFiles:
			want = 4
		default:
			want = 0
		}
		if opts.Version != want {
			rt.Fatalf("opts.Version = %d, want %d (explicit=%d env=%q cfg=%q manyFiles=%v)",
				opts.Version, want, explicit, envVer, cfgVer, manyFiles)
		}
	})
}
