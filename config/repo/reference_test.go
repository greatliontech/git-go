package repo_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateReferenceOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-lock-timeout",
		"REQ-config-prefer-symlink-refs",
		"REQ-config-files-ref-timeouts",
		"REQ-config-reftable-translation",
		"REQ-config-core",
		"REQ-config-typed-options",
	)

	// 1. Defaults on nil and empty views.
	if wait, orig, err := repo.TranslateLockTimeoutMillis(nil, "core", "configLockTimeout", 1000*time.Millisecond); err != nil || orig != nil || wait != 1000*time.Millisecond {
		t.Fatalf("TranslateLockTimeoutMillis(nil) = (%v, %+v, %v)", wait, orig, err)
	}
	if _, _, err := repo.TranslateLockTimeoutMillis(nil, "", "configLockTimeout", time.Second); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("TranslateLockTimeoutMillis(empty section) err = %v, want ErrInvalidKey", err)
	}
	if pref, orig, err := repo.TranslatePreferSymlinkRefs(nil); err != nil || orig != nil || pref {
		t.Fatalf("TranslatePreferSymlinkRefs(nil) = (%v, %+v, %v)", pref, orig, err)
	}
	filesTimeouts, err := repo.TranslateFilesRefTimeouts(nil)
	if err != nil || filesTimeouts.LooseLockTimeout != 100*time.Millisecond || filesTimeouts.PackedLockTimeout != 1000*time.Millisecond {
		t.Fatalf("TranslateFilesRefTimeouts(nil) = %+v, err=%v", filesTimeouts, err)
	}
	rtDefaults, err := repo.TranslateReftableOptions(nil)
	if err != nil || rtDefaults.Writer.BlockSize != 4096 || rtDefaults.Writer.RestartInterval != 16 || !rtDefaults.Writer.WriteObjectIndex || rtDefaults.CompactionFactor != 2 || rtDefaults.LockTimeout != 100*time.Millisecond {
		t.Fatalf("TranslateReftableOptions(nil) = %+v, err=%v", rtDefaults, err)
	}

	emptyView := mustParseConfigView(t, config.ScopeLocal, "[user]\n\tname = Alice\n")
	if pref, orig, err := repo.TranslatePreferSymlinkRefs(emptyView); err != nil || orig != nil || pref {
		t.Fatalf("TranslatePreferSymlinkRefs(empty) = (%v, %+v, %v)", pref, orig, err)
	}

	// 2. Configured non-negative values and zero (one attempt / reftable zero-means-default).
	validView := mustParseConfigView(t, config.ScopeLocal, `
[core]
	configLockTimeout = 0
	preferSymlinkRefs = true
	filesRefLockTimeout = 250
	packedRefsTimeout = 0
[reftable]
	blockSize = 8192
	restartInterval = 32
	indexObjects = false
	geometricFactor = 4
	lockTimeout = 500
`)
	if wait, orig, err := repo.TranslateLockTimeoutMillis(validView, "core", "configLockTimeout", time.Second); err != nil || orig == nil || wait != 0 {
		t.Fatalf("TranslateLockTimeoutMillis(0) = (%v, %+v, %v)", wait, orig, err)
	}
	if pref, orig, err := repo.TranslatePreferSymlinkRefs(validView); err != nil || orig == nil || !pref {
		t.Fatalf("TranslatePreferSymlinkRefs(validView) = (%v, %+v, %v)", pref, orig, err)
	}
	ftGot, err := repo.TranslateFilesRefTimeouts(validView)
	if err != nil || ftGot.LooseLockTimeout != 250*time.Millisecond || ftGot.PackedLockTimeout != 0 {
		t.Fatalf("TranslateFilesRefTimeouts(validView) = %+v, err=%v", ftGot, err)
	}
	rtGot, err := repo.TranslateReftableOptions(validView)
	if err != nil || rtGot.Writer.BlockSize != 8192 || rtGot.Writer.RestartInterval != 32 || rtGot.Writer.WriteObjectIndex ||
		rtGot.CompactionFactor != 4 || rtGot.LockTimeout != 500*time.Millisecond {
		t.Fatalf("TranslateReftableOptions(validView) = %+v, err=%v", rtGot, err)
	}

	// Reftable zero values resolve to defaults (4096, 16, 2), and upper inclusive bounds succeed.
	zeroView := mustParseConfigView(t, config.ScopeLocal, `
[reftable]
	blockSize = 0
	restartInterval = 0
	geometricFactor = 0
	lockTimeout = 0
`)
	rtZero, err := repo.TranslateReftableOptions(zeroView)
	if err != nil || rtZero.Writer.BlockSize != 4096 || rtZero.Writer.RestartInterval != 16 || rtZero.CompactionFactor != 2 || rtZero.LockTimeout != 0 {
		t.Fatalf("TranslateReftableOptions(zero) = %+v, err=%v", rtZero, err)
	}
	maxView := mustParseConfigView(t, config.ScopeLocal, `
[reftable]
	blockSize = 16777215
	restartInterval = 65535
	geometricFactor = 255
`)
	rtMax, err := repo.TranslateReftableOptions(maxView)
	if err != nil || rtMax.Writer.BlockSize != 16777215 || rtMax.Writer.RestartInterval != 65535 || rtMax.CompactionFactor != 255 {
		t.Fatalf("TranslateReftableOptions(max) = %+v, err=%v", rtMax, err)
	}

	// 3. Negative timeouts (including -1), duration overflows, and out-of-range/malformed values fail with ErrInvalidConfig and Origin.
	overflowMillis := math.MaxInt64/int64(time.Millisecond) + 1
	badCases := []struct {
		raw string
		run func(*config.View) error
	}{
		{
			raw: "[core]\n\tconfigLockTimeout = -1\n",
			run: func(v *config.View) error {
				_, _, err := repo.TranslateLockTimeoutMillis(v, "core", "configLockTimeout", time.Second)
				return err
			},
		},
		{
			raw: fmt.Sprintf("[core]\n\tconfigLockTimeout = %d\n", overflowMillis),
			run: func(v *config.View) error {
				_, _, err := repo.TranslateLockTimeoutMillis(v, "core", "configLockTimeout", time.Second)
				return err
			},
		},
		{
			raw: "[core]\n\tpreferSymlinkRefs = notabool\n",
			run: func(v *config.View) error {
				_, _, err := repo.TranslatePreferSymlinkRefs(v)
				return err
			},
		},
		{
			raw: "[core]\n\tfilesRefLockTimeout = -1\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateFilesRefTimeouts(v)
				return err
			},
		},
		{
			raw: "[core]\n\tpackedRefsTimeout = -1\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateFilesRefTimeouts(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\tlockTimeout = -1\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\tblockSize = 16777216\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\tblockSize = -1\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\trestartInterval = 65536\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\trestartInterval = -1\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\tindexObjects = invalid-bool\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\tgeometricFactor = 256\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\tblockSize = abc\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\trestartInterval = abc\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\tgeometricFactor = abc\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
		{
			raw: "[reftable]\n\tgeometricFactor = -1\n",
			run: func(v *config.View) error {
				_, err := repo.TranslateReftableOptions(v)
				return err
			},
		},
	}

	for _, tc := range badCases {
		v := mustParseConfigView(t, config.ScopeLocal, tc.raw)
		cErr := tc.run(v)
		if !errors.Is(cErr, config.ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for %q, got %v", tc.raw, cErr)
		}
		var convErr *config.ConversionError
		if !errors.As(cErr, &convErr) || convErr.Origin.Name != "test.cfg" {
			t.Fatalf("expected *config.ConversionError with Origin for %q, got %T (%v)", tc.raw, cErr, cErr)
		}
	}
}

func TestRapidTranslateReferenceOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-prefer-symlink-refs",
		"REQ-config-files-ref-timeouts",
		"REQ-config-reftable-translation",
		"REQ-config-typed-options",
	)

	rapid.Check(t, func(rt *rapid.T) {
		preferSym := rapid.Bool().Draw(rt, "preferSym")
		looseMS := rapid.IntRange(0, 60_000).Draw(rt, "looseMS")
		packedMS := rapid.IntRange(0, 60_000).Draw(rt, "packedMS")
		blockSize := rapid.IntRange(0, 16_777_215).Draw(rt, "blockSize")
		restartInterval := rapid.IntRange(0, 65_535).Draw(rt, "restartInterval")
		indexObjects := rapid.Bool().Draw(rt, "indexObjects")
		geomFactor := rapid.IntRange(0, 255).Draw(rt, "geomFactor")
		rtLockMS := rapid.IntRange(0, 60_000).Draw(rt, "rtLockMS")

		raw := fmt.Sprintf(
			"[core]\n\tpreferSymlinkRefs = %v\n\tfilesRefLockTimeout = %d\n\tpackedRefsTimeout = %d\n[reftable]\n\tblockSize = %d\n\trestartInterval = %d\n\tindexObjects = %v\n\tgeometricFactor = %d\n\tlockTimeout = %d\n",
			preferSym, looseMS, packedMS, blockSize, restartInterval, indexObjects, geomFactor, rtLockMS,
		)
		src, err := config.Parse([]byte(raw), config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "rapid.cfg"})
		if err != nil {
			rt.Fatalf("Parse: %v", err)
		}
		view, err := config.NewView(src)
		if err != nil {
			rt.Fatalf("NewView: %v", err)
		}

		gotSym, orig, err := repo.TranslatePreferSymlinkRefs(&view)
		if err != nil || orig == nil || gotSym != preferSym {
			rt.Fatalf("TranslatePreferSymlinkRefs = (%v, %+v, %v), want %v", gotSym, orig, err, preferSym)
		}

		gotFT, err := repo.TranslateFilesRefTimeouts(&view)
		if err != nil {
			rt.Fatalf("TranslateFilesRefTimeouts: %v", err)
		}
		if gotFT.LooseLockTimeout != time.Duration(looseMS)*time.Millisecond ||
			gotFT.PackedLockTimeout != time.Duration(packedMS)*time.Millisecond {
			rt.Fatalf("TranslateFilesRefTimeouts = %+v, want (%dms, %dms)", gotFT, looseMS, packedMS)
		}

		gotRT, err := repo.TranslateReftableOptions(&view)
		if err != nil {
			rt.Fatalf("TranslateReftableOptions: %v", err)
		}
		wantBlock := blockSize
		if wantBlock == 0 {
			wantBlock = 4096
		}
		wantRestart := restartInterval
		if wantRestart == 0 {
			wantRestart = 16
		}
		wantGeom := geomFactor
		if wantGeom == 0 {
			wantGeom = 2
		}
		if gotRT.Writer.BlockSize != wantBlock ||
			gotRT.Writer.RestartInterval != wantRestart ||
			gotRT.Writer.WriteObjectIndex != indexObjects ||
			gotRT.CompactionFactor != wantGeom ||
			gotRT.LockTimeout != time.Duration(rtLockMS)*time.Millisecond {
			rt.Fatalf("TranslateReftableOptions = %+v", gotRT)
		}
	})
}

type mapLogChecker map[string]bool

func (m mapLogChecker) HasHistory(_ context.Context, name reference.Name) (bool, error) {
	return m[name.String()], nil
}

type errLogChecker struct{ err error }

func (c errLogChecker) HasHistory(_ context.Context, _ reference.Name) (bool, error) {
	return false, c.err
}

func TestTranslateLogAllRefUpdatesAndTagHistoryMode(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-merge-commit-tag-history")

	// Unset defaults: bare -> false (tag mode if-exists unless createReflog); worktree -> true (tag mode STILL if-exists unless createReflog!).
	if mode, orig, err := repo.TranslateLogAllRefUpdates(nil, false); err != nil || orig != nil || mode != repo.LogAllRefUpdatesTrue {
		t.Fatalf("nil view worktree = (%v, %v, %v), want true", mode, orig, err)
	}
	if mode, orig, err := repo.TranslateLogAllRefUpdates(nil, true); err != nil || orig != nil || mode != repo.LogAllRefUpdatesFalse {
		t.Fatalf("nil view bare = (%v, %v, %v), want false", mode, orig, err)
	}

	emptyView := mustParseConfigView(t, config.ScopeLocal, "[core]\n")
	if tm, _, err := repo.TranslateTagHistoryMode(emptyView, false, false); err != nil || tm != reflog.HistoryIfExists {
		t.Fatalf("unset worktree tag mode = (%v, %v), want if-exists", tm, err)
	}
	if tm, _, err := repo.TranslateTagHistoryMode(emptyView, true, false); err != nil || tm != reflog.HistoryIfExists {
		t.Fatalf("unset bare tag mode = (%v, %v), want if-exists", tm, err)
	}
	if tm, _, err := repo.TranslateTagHistoryMode(emptyView, true, true); err != nil || tm != reflog.HistoryAlways {
		t.Fatalf("createReflog=true tag mode = (%v, %v), want always", tm, err)
	}

	for _, tc := range []struct {
		raw        string
		bare       bool
		create     bool
		wantLogAll repo.LogAllRefUpdates
		wantTag    reflog.HistoryMode
	}{
		{"[core]\n\tlogAllRefUpdates = false\n", false, false, repo.LogAllRefUpdatesFalse, reflog.HistoryIfExists},
		{"[core]\n\tlogAllRefUpdates = false\n", false, true, repo.LogAllRefUpdatesFalse, reflog.HistoryAlways},
		{"[core]\n\tlogAllRefUpdates = true\n", true, false, repo.LogAllRefUpdatesTrue, reflog.HistoryIfExists},
		{"[core]\n\tlogAllRefUpdates\n", true, false, repo.LogAllRefUpdatesTrue, reflog.HistoryIfExists},
		{"[core]\n\tlogAllRefUpdates = ALWAYS\n", true, false, repo.LogAllRefUpdatesAlways, reflog.HistoryAlways},
		{"[core]\n\tlogAllRefUpdates = always\n", false, false, repo.LogAllRefUpdatesAlways, reflog.HistoryAlways},
	} {
		v := mustParseConfigView(t, config.ScopeLocal, tc.raw)
		gotAll, orig, err := repo.TranslateLogAllRefUpdates(v, tc.bare)
		if err != nil || orig == nil || gotAll != tc.wantLogAll || !gotAll.Valid() {
			t.Fatalf("%q bare=%v TranslateLogAllRefUpdates = (%v, %v, %v), want %v", tc.raw, tc.bare, gotAll, orig, err, tc.wantLogAll)
		}
		gotTag, orig2, err := repo.TranslateTagHistoryMode(v, tc.bare, tc.create)
		if err != nil || orig2 == nil || gotTag != tc.wantTag {
			t.Fatalf("%q bare=%v create=%v TranslateTagHistoryMode = (%v, %v, %v), want %v", tc.raw, tc.bare, tc.create, gotTag, orig2, err, tc.wantTag)
		}
	}

	badView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tlogAllRefUpdates = invalid-mode\n")
	if _, _, err := repo.TranslateTagHistoryMode(badView, false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on invalid logAllRefUpdates, got %v", err)
	}
	if repo.LogAllRefUpdates(99).Valid() || repo.LogAllRefUpdates(99).String() != "unknown" {
		t.Fatalf("invalid LogAllRefUpdates metadata mismatch")
	}

	ctx := context.Background()
	checker := mapLogChecker{"refs/tags/existing": true}
	polFalse := repo.NewHistoryPolicy(repo.LogAllRefUpdatesFalse, checker)
	okMain, errMain := polFalse.ShouldLog(ctx, reference.MustNewName("refs/heads/main"), true)
	okEx, errEx := polFalse.ShouldLog(ctx, reference.MustNewName("refs/tags/existing"), true)
	if errMain != nil || okMain || errEx != nil || !okEx {
		t.Fatalf("LogAllRefUpdatesFalse policy mismatch: main=(%v,%v) existing=(%v,%v)", okMain, errMain, okEx, errEx)
	}
	polTrue := repo.NewHistoryPolicy(repo.LogAllRefUpdatesTrue, checker)
	for _, logged := range []string{"HEAD", "refs/heads/main", "refs/remotes/origin/main", "refs/notes/commits", "refs/tags/existing"} {
		if ok, err := polTrue.ShouldLog(ctx, reference.MustNewName(logged), false); err != nil || !ok {
			t.Fatalf("LogAllRefUpdatesTrue should log %s: (%v, %v)", logged, ok, err)
		}
	}
	if ok, err := polTrue.ShouldLog(ctx, reference.MustNewName("refs/tags/new"), false); err != nil || ok {
		t.Fatalf("LogAllRefUpdatesTrue must not auto-create log for refs/tags/new: (%v, %v)", ok, err)
	}
	polAlways := repo.NewHistoryPolicy(repo.LogAllRefUpdatesAlways, nil)
	if ok, err := polAlways.ShouldLog(ctx, reference.MustNewName("refs/tags/new"), false); err != nil || !ok {
		t.Fatalf("LogAllRefUpdatesAlways must log refs/tags/new: (%v, %v)", ok, err)
	}
	errBoom := errors.New("checker I/O error")
	polErr := repo.NewHistoryPolicy(repo.LogAllRefUpdatesFalse, errLogChecker{err: errBoom})
	if _, err := polErr.ShouldLog(ctx, reference.MustNewName("refs/tags/new"), false); !errors.Is(err, errBoom) {
		t.Fatalf("expected checker error propagation, got %v", err)
	}
}

func TestTranslateHideRefRules(t *testing.T) {
	t.Parallel()
	if rules, err := repo.TranslateHideRefRules(nil, "fetch"); err != nil || rules != nil {
		t.Fatalf("TranslateHideRefRules(nil) = (%+v, %v), want (nil, nil)", rules, err)
	}
	src, err := config.Parse([]byte("[transfer]\n\thideRefs = refs/secret/\n[fetch]\n\thideRefs = !refs/secret/pub\n[receive]\n\thideRefs = refs/other\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  ".git/config",
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := config.NewView(src)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := repo.TranslateHideRefRules(&view, "fetch")
	if err != nil || len(rules) != 2 || rules[0].Prefix != "refs/secret" || !rules[1].Negated || rules[1].Prefix != "refs/secret/pub" {
		t.Fatalf("TranslateHideRefRules = (%+v, %v)", rules, err)
	}
	badSrc, err := config.Parse([]byte("[transfer]\n\thideRefs\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  ".git/config",
	})
	if err != nil {
		t.Fatal(err)
	}
	badView, err := config.NewView(badSrc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.TranslateHideRefRules(&badView, "fetch"); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("valueless hideRefs = %v, want ErrInvalidConfig", err)
	}
}

func TestResolveNamespacePrefix(t *testing.T) {
	t.Parallel()
	if pfx, err := repo.ResolveNamespacePrefix(""); err != nil || !pfx.IsZero() {
		t.Fatalf("ResolveNamespacePrefix(\"\") = (%q, %v), want (zero, nil)", pfx, err)
	}
	pfx, err := repo.ResolveNamespacePrefix("tenant/sub/")
	if err != nil || pfx.String() != "refs/namespaces/tenant/refs/namespaces/sub/" {
		t.Fatalf("ResolveNamespacePrefix(tenant/sub/) = (%q, %v)", pfx, err)
	}
	// Raw namespace beginning with refs/namespaces/ still expands each component uniformly.
	pfxNested, err := repo.ResolveNamespacePrefix("refs/namespaces/leaf")
	if err != nil || pfxNested.String() != "refs/namespaces/refs/refs/namespaces/namespaces/refs/namespaces/leaf/" {
		t.Fatalf("ResolveNamespacePrefix(refs/namespaces/leaf) = (%q, %v)", pfxNested, err)
	}
	for _, bad := range []string{"///", "bad..name", "a/../b", "bad.lock"} {
		if _, err := repo.ResolveNamespacePrefix(bad); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("ResolveNamespacePrefix(%q) = %v, want ErrInvalidConfig", bad, err)
		}
	}
}
