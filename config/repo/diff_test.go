package repo_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func validateDetectionOptions(opts diff.GitDetectionOptions) error {
	return diff.GitDetectionPolicy(opts).(diff.PolicyValidator).Validate()
}

func TestTranslateLineDiffConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-config",
		"REQ-config-typed-options",
	)

	// 1. Defaults with nil view.
	defBundle, err := repo.TranslateLineDiffConfig(nil)
	if err != nil {
		t.Fatalf("TranslateLineDiffConfig(nil): %v", err)
	}
	if defBundle.ContextLines != 3 || defBundle.InterHunkLines != 0 ||
		!defBundle.IndentHeuristic || defBundle.BigFileThreshold != 512*1024*1024 {
		t.Fatalf("unexpected defaults: %+v", defBundle)
	}
	if named, ok := defBundle.ConfiguredAlgorithm.(lines.NamedAlgorithm); !ok || named.Name() != "myers" {
		t.Fatalf("default ConfiguredAlgorithm = %v, want myers", defBundle.ConfiguredAlgorithm)
	}

	// 2. Valid configuration (`REQ-line-diff-config`).
	view := mustParseConfigView(t, config.ScopeLocal, `
[diff]
	context = 5
	interHunkContext = 2
	algorithm = histogram
	indentHeuristic = false
[core]
	bigFileThreshold = 1m
`)
	bundle, err := repo.TranslateLineDiffConfig(view)
	if err != nil {
		t.Fatalf("TranslateLineDiffConfig: %v", err)
	}
	if bundle.ContextLines != 5 || bundle.InterHunkLines != 2 ||
		bundle.IndentHeuristic || bundle.BigFileThreshold != 1024*1024 {
		t.Fatalf("unexpected translated bundle: %+v", bundle)
	}
	if named, ok := bundle.ConfiguredAlgorithm.(lines.NamedAlgorithm); !ok || named.Name() != "histogram" {
		t.Fatalf("ConfiguredAlgorithm = %v, want histogram", bundle.ConfiguredAlgorithm)
	}
	patchOpts := bundle.PatchLineOptions()
	if patchOpts.ContextLines != 5 ||
		patchOpts.InterHunkContextLines != 2 ||
		patchOpts.IndentHeuristic {
		t.Fatalf("PatchLineOptions() = %+v", patchOpts)
	}

	// 3. ParseAlgorithmName accepts all 4 algorithms + "default" (case-insensitive) and rejects unknown names.
	for _, tc := range []struct {
		raw      string
		wantName string
		wantOK   bool
	}{
		{raw: "myers", wantName: "myers", wantOK: true},
		{raw: "DEFAULT", wantName: "myers", wantOK: true},
		{raw: "minimal", wantName: "minimal", wantOK: true},
		{raw: "Patience", wantName: "patience", wantOK: true},
		{raw: "HISTOGRAM", wantName: "histogram", wantOK: true},
		{raw: "bogus", wantOK: false},
	} {
		alg, ok := repo.ParseAlgorithmName(tc.raw)
		if ok != tc.wantOK {
			t.Fatalf("ParseAlgorithmName(%q) ok = %v, want %v", tc.raw, ok, tc.wantOK)
		}
		if ok {
			if named, nOK := alg.(lines.NamedAlgorithm); !nOK || named.Name() != tc.wantName {
				t.Fatalf("ParseAlgorithmName(%q) = %v, want %q", tc.raw, alg, tc.wantName)
			}
		}
	}

	// 4. Malformed config values fail with `*config.ConversionError` and Origin.
	badConfigs := []string{
		"[diff]\n\tcontext = -1\n",
		"[diff]\n\tcontext = 2147483648\n",
		"[diff]\n\tcontext = abc\n",
		"[diff]\n\tinterHunkContext = -2\n",
		"[diff]\n\tinterHunkContext = 2147483648\n",
		"[diff]\n\tinterHunkContext = abc\n",
		"[diff]\n\talgorithm = bogus\n",
		"[diff]\n\talgorithm\n",
		"[diff]\n\tindentHeuristic = notabool\n",
		"[core]\n\tbigFileThreshold = -5\n",
	}
	for _, raw := range badConfigs {
		v := mustParseConfigView(t, config.ScopeLocal, raw)
		_, cErr := repo.TranslateLineDiffConfig(v)
		if !errors.Is(cErr, config.ErrInvalidConfig) {
			t.Fatalf("raw %q expected ErrInvalidConfig, got %v", raw, cErr)
		}
		var convErr *config.ConversionError
		if !errors.As(cErr, &convErr) || convErr.Origin.Name != "test.cfg" {
			t.Fatalf("raw %q expected *config.ConversionError with Origin, got %T (%v)", raw, cErr, cErr)
		}
	}
}

func TestTranslateBinaryCompressionConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-compression-config",
		"REQ-config-typed-options",
	)

	// Binary compression precedence (`REQ-patch-compression-config`):
	// `core.looseCompression` > `core.compression` > default 1.
	lvlDef, origDef, err := repo.TranslateBinaryCompressionConfig(nil)
	if err != nil || origDef != nil || lvlDef != 1 {
		t.Fatalf("default compression = (%d, %v, %v)", lvlDef, origDef, err)
	}
	emptyCompView := mustParseConfigView(t, config.ScopeLocal, "[user]\n\tname = Alice\n")
	if lvlEmpty, origEmpty, err := repo.TranslateBinaryCompressionConfig(emptyCompView); err != nil || origEmpty != nil || lvlEmpty != 1 {
		t.Fatalf("empty view compression = (%d, %v, %v)", lvlEmpty, origEmpty, err)
	}
	compView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tcompression = -1\n")
	lvlComp, origComp, err := repo.TranslateBinaryCompressionConfig(compView)
	if err != nil || origComp == nil || lvlComp != -1 {
		t.Fatalf("core.compression=-1 -> (%d, %v, %v)", lvlComp, origComp, err)
	}
	bothView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tcompression = 6\n\tlooseCompression = 9\n")
	lvlBoth, origBoth, err := repo.TranslateBinaryCompressionConfig(bothView)
	if err != nil || origBoth == nil || lvlBoth != 9 {
		t.Fatalf("core.looseCompression=9 override -> (%d, %v, %v)", lvlBoth, origBoth, err)
	}
	for _, badRaw := range []string{
		"[core]\n\tlooseCompression = 10\n",
		"[core]\n\tlooseCompression = -2\n",
		"[core]\n\tcompression = bogus\n",
	} {
		badCompView := mustParseConfigView(t, config.ScopeLocal, badRaw)
		if _, _, cErr := repo.TranslateBinaryCompressionConfig(badCompView); !errors.Is(cErr, config.ErrInvalidConfig) {
			t.Fatalf("%q expected ErrInvalidConfig, got %v", badRaw, cErr)
		}
	}
}

func TestTranslatePatchRenderConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-render-config",
		"REQ-config-typed-options",
	)

	roDef, qpDef, err := repo.TranslatePatchRenderConfig(nil, repo.PatchRenderConfigInput{})
	if err != nil || !qpDef || !roDef.QuotePath || roDef.SuppressBlankEmpty ||
		roDef.SrcPrefix != patch.DefaultSrcPrefix || roDef.DstPrefix != patch.DefaultDstPrefix {
		t.Fatalf("TranslatePatchRenderConfig(nil) = (%+v, %v, %v)", roDef, qpDef, err)
	}

	view := mustParseConfigView(t, config.ScopeLocal, `
[core]
	quotePath = false
[diff]
	mnemonicPrefix = true
	srcPrefix = custom-a/
	dstPrefix = custom-b/
	suppressBlankEmpty = true
[format]
	noPrefix = true
`)

	// 1. Non-format-patch: `diff.mnemonicPrefix = true` wins over `diff.srcPrefix`/`dstPrefix`
	// and uses the caller's mnemonic pair (`i/`, `w/`).
	ro, quotePath, err := repo.TranslatePatchRenderConfig(view, repo.PatchRenderConfigInput{
		MnemonicSrcPrefix: "i/",
		MnemonicDstPrefix: "w/",
	})
	if err != nil {
		t.Fatalf("TranslatePatchRenderConfig: %v", err)
	}
	if quotePath || ro.QuotePath {
		t.Fatal("expected quotePath == false")
	}
	if !ro.SuppressBlankEmpty {
		t.Fatal("expected SuppressBlankEmpty == true")
	}
	if ro.SrcPrefix != "i/" || ro.DstPrefix != "w/" {
		t.Fatalf("expected mnemonic prefixes i/ and w/, got %q and %q", ro.SrcPrefix, ro.DstPrefix)
	}

	// 2. Custom `diff.srcPrefix` / `diff.dstPrefix` when `diff.mnemonicPrefix` and `diff.noPrefix` are false.
	customPrefView := mustParseConfigView(t, config.ScopeLocal, `
[diff]
	srcPrefix = old/
	dstPrefix = new/
`)
	roCustom, qpCustom, err := repo.TranslatePatchRenderConfig(customPrefView, repo.PatchRenderConfigInput{})
	if err != nil {
		t.Fatalf("TranslatePatchRenderConfig(custom prefixes): %v", err)
	}
	if !qpCustom || !roCustom.QuotePath || roCustom.SrcPrefix != "old/" || roCustom.DstPrefix != "new/" {
		t.Fatalf("unexpected custom prefixes: %+v (quotePath=%v)", roCustom, qpCustom)
	}

	// 3. `diff.noPrefix = true` wins over `diff.mnemonicPrefix = true`.
	noPrefOverMnemView := mustParseConfigView(t, config.ScopeLocal, `
[diff]
	noPrefix = true
	mnemonicPrefix = true
`)
	roNoPref, _, err := repo.TranslatePatchRenderConfig(noPrefOverMnemView, repo.PatchRenderConfigInput{
		MnemonicSrcPrefix: "i/",
		MnemonicDstPrefix: "w/",
	})
	if err != nil || roNoPref.SrcPrefix != "" || roNoPref.DstPrefix != "" {
		t.Fatalf("expected diff.noPrefix=true to clear prefixes, got (%+v, %v)", roNoPref, err)
	}

	// 4. `format-patch` mode ignores `diff.noPrefix`, `diff.mnemonicPrefix`, `diff.srcPrefix`, `diff.dstPrefix`
	// and honors `format.noPrefix = true` (`REQ-patch-render-config`).
	roFmt, _, err := repo.TranslatePatchRenderConfig(view, repo.PatchRenderConfigInput{
		FormatPatch: true,
	})
	if err != nil {
		t.Fatalf("TranslatePatchRenderConfig(FormatPatch): %v", err)
	}
	if roFmt.SrcPrefix != "" || roFmt.DstPrefix != "" {
		t.Fatalf("expected FormatPatch with format.noPrefix=true to set empty prefixes, got %+v", roFmt)
	}

	// 5. Malformed boolean/string render config settings fail with ErrInvalidConfig.
	for _, tc := range []struct {
		raw string
		fmt bool
	}{
		{raw: "[core]\n\tquotePath = bogus\n"},
		{raw: "[diff]\n\tsuppressBlankEmpty = bogus\n"},
		{raw: "[format]\n\tnoPrefix = bogus\n", fmt: true},
		{raw: "[diff]\n\tnoPrefix = bogus\n"},
		{raw: "[diff]\n\tmnemonicPrefix = bogus\n"},
		{raw: "[diff]\n\tsrcPrefix\n"},
		{raw: "[diff]\n\tdstPrefix\n"},
	} {
		v := mustParseConfigView(t, config.ScopeLocal, tc.raw)
		if _, _, rErr := repo.TranslatePatchRenderConfig(v, repo.PatchRenderConfigInput{FormatPatch: tc.fmt}); !errors.Is(rErr, config.ErrInvalidConfig) {
			t.Fatalf("raw %q expected ErrInvalidConfig, got %v", tc.raw, rErr)
		}
	}
}

func TestTranslateDiffDriversConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-driver-config",
		"REQ-config-typed-options",
	)

	if nilDrvs, err := repo.TranslateDiffDriversConfig(nil); err != nil || len(nilDrvs) != 0 {
		t.Fatalf("TranslateDiffDriversConfig(nil) = (%+v, %v)", nilDrvs, err)
	}

	// Built-in `golang` cloned and overridden, plus custom drivers (`REQ-patch-driver-config`).
	view := mustParseConfigView(t, config.ScopeLocal, `
[diff "golang"]
	algorithm = patience
	binary = auto
[diff "custom"]
	funcname = ^func
	xfuncname = ^pub fn
	binary = false
	textconv = /usr/bin/custom-textconv
	cachetextconv = true
[diff "breonly"]
	funcname = ^def
	binary = true
`)
	drivers, err := repo.TranslateDiffDriversConfig(view)
	if err != nil {
		t.Fatalf("TranslateDiffDriversConfig: %v", err)
	}
	goDrv, ok := drivers["golang"]
	if !ok {
		t.Fatal("expected overridden builtin driver 'golang'")
	}
	if goDrv.Funcname.Pattern == "" || goDrv.Binary != diff.BinaryAuto {
		t.Fatalf("expected cloned builtin golang fields preserved, got %+v", goDrv)
	}
	if named, ok := goDrv.Algorithm.(lines.NamedAlgorithm); !ok || named.Name() != "patience" {
		t.Fatalf("golang driver algorithm = %v, want patience", goDrv.Algorithm)
	}

	customDrv, ok := drivers["custom"]
	if !ok {
		t.Fatal("expected custom driver")
	}
	if customDrv.Funcname.Pattern != "^pub fn" ||
		customDrv.Funcname.Dialect != regex.DialectERE ||
		customDrv.Binary != diff.BinaryText ||
		customDrv.TextconvCommand != "/usr/bin/custom-textconv" ||
		!customDrv.CacheTextconv {
		t.Fatalf("unexpected custom driver: %+v", customDrv)
	}

	breDrv, ok := drivers["breonly"]
	if !ok || breDrv.Funcname.Dialect != regex.DialectBRE || breDrv.Funcname.Pattern != "^def" || breDrv.Binary != diff.BinaryBinary {
		t.Fatalf("unexpected breonly driver: %+v", breDrv)
	}

	// Empty `diff.<driver>.textconv = ""` and malformed driver settings fail with ErrInvalidConfig.
	for _, badRaw := range []string{
		"[diff \"bad\"]\n\ttextconv = \"\"\n",
		"[diff \"bad\"]\n\ttextconv\n",
		"[diff \"bad\"]\n\tfuncname\n",
		"[diff \"bad\"]\n\txfuncname\n",
		"[diff \"bad\"]\n\tbinary = bogus\n",
		"[diff \"bad\"]\n\tcachetextconv = bogus\n",
		"[diff \"bad\"]\n\talgorithm = bogus\n",
	} {
		if _, tcErr := repo.TranslateDiffDriversConfig(mustParseConfigView(t, config.ScopeLocal, badRaw)); !errors.Is(tcErr, config.ErrInvalidConfig) {
			t.Fatalf("%q expected ErrInvalidConfig, got %v", badRaw, tcErr)
		}
	}
}

func TestParseDirstatParams(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-dirstat-params",
	)

	// Default options -> 30 permille, changes, noncumulative.
	opts, err := repo.ParseDirstatParams(content.DefaultDirstatOptions())
	if err != nil {
		t.Fatalf("ParseDirstatParams default: %v", err)
	}
	if opts.Mode != content.DirstatChanges || opts.Cumulative || opts.Permille != content.DefaultDirstatPermille {
		t.Fatalf("default dirstat opts = %+v", opts)
	}

	// Plain zero-value DirstatOptions{} preserves literal 0 permille unless overridden.
	optsZeroBase, err := repo.ParseDirstatParams(content.DirstatOptions{})
	if err != nil || optsZeroBase.Permille != 0 {
		t.Fatalf("ParseDirstatParams zero base = (%+v, %v), want Permille=0", optsZeroBase, err)
	}

	// Empty string list item is a no-op over base.
	optsEmpty, err := repo.ParseDirstatParams(content.DefaultDirstatOptions(), "")
	if err != nil {
		t.Fatalf("ParseDirstatParams(\"\"): %v", err)
	}
	if optsEmpty.Mode != content.DirstatChanges || optsEmpty.Cumulative || optsEmpty.Permille != content.DefaultDirstatPermille {
		t.Fatalf("empty param list opts = %+v", optsEmpty)
	}

	// Precedence and first fractional digit truncation:
	// "lines,cumulative,12.345", "noncumulative,files,0.59" -> files, noncumulative, 5 permille.
	opts, err = repo.ParseDirstatParams(content.DefaultDirstatOptions(), "lines,cumulative,12.345", "noncumulative,files,0.59")
	if err != nil {
		t.Fatalf("ParseDirstatParams override: %v", err)
	}
	if opts.Mode != content.DirstatFiles || opts.Cumulative || opts.Permille != 5 {
		t.Fatalf("overridden dirstat opts = %+v, want files/noncumulative/5 permille", opts)
	}

	// Single fractional truncation check: 12.345 -> 123 permille.
	optsFrac, err := repo.ParseDirstatParams(content.DefaultDirstatOptions(), "12.345")
	if err != nil || optsFrac.Permille != 123 {
		t.Fatalf("ParseDirstatParams(\"12.345\") = (%+v, %v), want Permille=123", optsFrac, err)
	}

	// Zero cut-off and 100% cut-off.
	optsZero, err := repo.ParseDirstatParams(content.DefaultDirstatOptions(), "0")
	if err != nil || optsZero.Permille != 0 {
		t.Fatalf("ParseDirstatParams(\"0\") = (%+v, %v)", optsZero, err)
	}

	opts, err = repo.ParseDirstatParams(content.DefaultDirstatOptions(), "100,changes,cumulative")
	if err != nil {
		t.Fatalf("ParseDirstatParams 100: %v", err)
	}
	if opts.Permille != 1000 || !opts.Cumulative || opts.Mode != content.DirstatChanges {
		t.Fatalf("100%% dirstat opts = %+v", opts)
	}

	// Invalid base options fail upfront with stat.ErrInvalidOptions.
	for _, badBase := range []content.DirstatOptions{
		{Mode: content.DirstatMode(99)},
		{Permille: -1},
		{Permille: 1001},
	} {
		if _, bErr := repo.ParseDirstatParams(badBase); !errors.Is(bErr, content.ErrInvalidStatOptions) {
			t.Fatalf("ParseDirstatParams(badBase=%+v) err = %v, want stat.ErrInvalidOptions", badBase, bErr)
		}
	}

	// Invalid parameter strings fail with *stat.InvalidOptionsError / stat.ErrInvalidOptions.
	invalidCases := []string{
		"bogus",
		"lines,",
		",files",
		"101",
		"100.1",
		"12.",
		"12.a",
		"12.3a",
		"-5",
	}
	for _, tc := range invalidCases {
		_, pErr := repo.ParseDirstatParams(content.DefaultDirstatOptions(), tc)
		if !errors.Is(pErr, content.ErrInvalidStatOptions) {
			t.Fatalf("ParseDirstatParams(%q) err = %v, want stat.ErrInvalidOptions", tc, pErr)
		}
		var invOpt *content.InvalidStatOptionsError
		if !errors.As(pErr, &invOpt) || invOpt.Kind() != content.ErrInvalidStatOptions {
			t.Fatalf("ParseDirstatParams(%q) expected *stat.InvalidOptionsError, got %T (%v)", tc, pErr, pErr)
		}
	}
}

func TestTranslateDirstatWhitespaceAndDetectionConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-dirstat-params",
		"REQ-patch-check-inputs",
		"REQ-tree-compare-detection-default",
		"REQ-tree-compare-limit-defaults",
		"REQ-config-typed-options",
	)

	view := mustParseConfigView(t, config.ScopeLocal, `
[diff]
	dirstat = files,10,cumulative
	dirstat = lines,noncumulative,25
	renames = copies
	renameLimit = 500
[merge]
	renameLimit = 1200
[core]
	whitespace = trailing-space,-space-before-tab,indent-with-non-tab,tabwidth=4
`)

	// 1. Dirstat options (`REQ-patch-dirstat-params`).
	dsDef, dsDefOrig, err := repo.TranslateDirstatConfig(nil)
	if err != nil || dsDefOrig != nil || dsDef.Mode != content.DirstatChanges || dsDef.Permille != content.DefaultDirstatPermille || dsDef.Cumulative {
		t.Fatalf("TranslateDirstatConfig(nil) = (%+v, %v, %v)", dsDef, dsDefOrig, err)
	}

	dsOpts, dsOrig, err := repo.TranslateDirstatConfig(view)
	if err != nil || dsOrig == nil {
		t.Fatalf("TranslateDirstatConfig: orig=%v err=%v", dsOrig, err)
	}
	if dsOpts.Mode != content.DirstatLines || dsOpts.Cumulative || dsOpts.Permille != 250 {
		t.Fatalf("unexpected DirstatOptions: %+v", dsOpts)
	}

	badDsView := mustParseConfigView(t, config.ScopeLocal, "[diff]\n\tdirstat = bogus-param\n")
	if _, _, dsErr := repo.TranslateDirstatConfig(badDsView); !errors.Is(dsErr, config.ErrInvalidConfig) {
		t.Fatalf("invalid diff.dirstat err = %v, want ErrInvalidConfig", dsErr)
	}
	if _, _, dsValErr := repo.TranslateDirstatConfig(mustParseConfigView(t, config.ScopeLocal, "[diff]\n\tdirstat\n")); !errors.Is(dsValErr, config.ErrInvalidConfig) {
		t.Fatalf("valueless diff.dirstat err = %v, want ErrInvalidConfig", dsValErr)
	}

	// 2. Whitespace check config (`REQ-patch-check-inputs`).
	wsDef, wsDefOrig, err := repo.TranslateWhitespaceCheckConfig(nil)
	if err != nil || wsDefOrig != nil || wsDef != whitespace.DefaultRule() {
		t.Fatalf("TranslateWhitespaceCheckConfig(nil) = (%+v, %v, %v)", wsDef, wsDefOrig, err)
	}
	wsRule, wsOrigin, err := repo.TranslateWhitespaceCheckConfig(view)
	if err != nil || wsOrigin == nil {
		t.Fatalf("TranslateWhitespaceCheckConfig: orig=%v err=%v", wsOrigin, err)
	}
	if wsRule.TabWidth != 4 || wsRule.Flags&whitespace.BlankAtEOL == 0 ||
		wsRule.Flags&whitespace.SpaceBeforeTab != 0 || wsRule.Flags&whitespace.IndentWithNonTab == 0 {
		t.Fatalf("unexpected whitespace.Rule: %+v", wsRule)
	}
	for _, badWS := range []string{
		"[core]\n\twhitespace\n",
		"[core]\n\twhitespace = tabwidth=0\n",
	} {
		if _, _, wsErr := repo.TranslateWhitespaceCheckConfig(mustParseConfigView(t, config.ScopeLocal, badWS)); !errors.Is(wsErr, config.ErrInvalidConfig) {
			t.Fatalf("%q expected ErrInvalidConfig, got %v", badWS, wsErr)
		}
	}

	// 3. Detection config (`diff.renames`, `merge.renames`, `diff.renameLimit`, `merge.renameLimit`).
	detNilDiff, err := repo.TranslateDetectionConfig(nil, false)
	if err != nil || detNilDiff.Mode != diff.DetectRenames || detNilDiff.RenameLimit != diff.DefaultDiffRenameLimit ||
		detNilDiff.MinimumScore != diff.DefaultSimilarityMinimum || detNilDiff.BasenameFactor != diff.DefaultBasenameFactor ||
		detNilDiff.Merge != nil {
		t.Fatalf("TranslateDetectionConfig(nil, false) = (%+v, %v)", detNilDiff, err)
	}
	if err := validateDetectionOptions(detNilDiff); err != nil {
		t.Fatalf("Validate(detNilDiff): %v", err)
	}
	detNilMerge, err := repo.TranslateDetectionConfig(nil, true)
	if err != nil || detNilMerge.Mode != diff.DetectRenames || detNilMerge.RenameLimit != diff.DefaultMergeRenameLimit ||
		detNilMerge.MinimumScore != diff.DefaultSimilarityMinimum || detNilMerge.BasenameFactor != diff.DefaultBasenameFactor ||
		detNilMerge.Merge == nil {
		t.Fatalf("TranslateDetectionConfig(nil, true) = (%+v, %v)", detNilMerge, err)
	}
	if err := validateDetectionOptions(detNilMerge); err != nil {
		t.Fatalf("Validate(detNilMerge): %v", err)
	}

	detDiff, err := repo.TranslateDetectionConfig(view, false)
	if err != nil {
		t.Fatalf("TranslateDetectionConfig(diff): %v", err)
	}
	if detDiff.Mode != diff.DetectCopies || detDiff.RenameLimit != 500 ||
		detDiff.BasenameFactor != diff.DefaultBasenameFactor || detDiff.Merge != nil {
		t.Fatalf("unexpected diff GitDetectionOptions: %+v", detDiff)
	}
	if err := validateDetectionOptions(detDiff); err != nil {
		t.Fatalf("Validate(detDiff): %v", err)
	}

	// In merge mode, copy-like true values clamp to DetectRenames so the policy validates cleanly.
	detMerge, err := repo.TranslateDetectionConfig(view, true)
	if err != nil {
		t.Fatalf("TranslateDetectionConfig(merge): %v", err)
	}
	if detMerge.Mode != diff.DetectRenames || detMerge.RenameLimit != 1200 || detMerge.Merge == nil {
		t.Fatalf("unexpected merge GitDetectionOptions: %+v", detMerge)
	}
	if err := validateDetectionOptions(detMerge); err != nil {
		t.Fatalf("Validate(detMerge): %v", err)
	}

	// merge.renames overrides diff.renames, and merge.renameLimit <= 0 normalizes to DefaultMergeRenameLimit (7000).
	mergeOverrideView := mustParseConfigView(t, config.ScopeLocal, `
[diff]
	renames = true
	renameLimit = 500
[merge]
	renames = false
	renameLimit = 0
`)
	detMergeOverride, err := repo.TranslateDetectionConfig(mergeOverrideView, true)
	if err != nil {
		t.Fatalf("TranslateDetectionConfig(mergeOverride): %v", err)
	}
	if detMergeOverride.Mode != diff.DetectNone || detMergeOverride.RenameLimit != diff.DefaultMergeRenameLimit {
		t.Fatalf("unexpected mergeOverride GitDetectionOptions: %+v", detMergeOverride)
	}
	if err := validateDetectionOptions(detMergeOverride); err != nil {
		t.Fatalf("Validate(detMergeOverride): %v", err)
	}

	// Merge falls back to diff.renameLimit when merge.renameLimit is unset, normalizing <= 0 to 7000.
	fallbackMergeView := mustParseConfigView(t, config.ScopeLocal, "[diff]\n\trenameLimit = 750\n")
	detMergeFallback, err := repo.TranslateDetectionConfig(fallbackMergeView, true)
	if err != nil || detMergeFallback.RenameLimit != 750 {
		t.Fatalf("merge fallback to diff.renameLimit = (%+v, %v), want 750", detMergeFallback, err)
	}
	zeroDiffLimitView := mustParseConfigView(t, config.ScopeLocal, "[diff]\n\trenameLimit = 0\n")
	detMergeZeroFallback, err := repo.TranslateDetectionConfig(zeroDiffLimitView, true)
	if err != nil || detMergeZeroFallback.RenameLimit != diff.DefaultMergeRenameLimit {
		t.Fatalf("merge fallback on diff.renameLimit=0 = (%+v, %v), want %d", detMergeZeroFallback, err, diff.DefaultMergeRenameLimit)
	}

	valuelessRenamesView := mustParseConfigView(t, config.ScopeLocal, "[diff]\n\trenames\n")
	detValueless, err := repo.TranslateDetectionConfig(valuelessRenamesView, false)
	if err != nil || detValueless.Mode != diff.DetectRenames {
		t.Fatalf("valueless diff.renames = (%+v, %v), want DetectRenames", detValueless, err)
	}

	falseRenamesView := mustParseConfigView(t, config.ScopeLocal, "[diff]\n\trenames = false\n")
	detFalse, err := repo.TranslateDetectionConfig(falseRenamesView, false)
	if err != nil || detFalse.Mode != diff.DetectNone {
		t.Fatalf("diff.renames=false = (%+v, %v), want DetectNone", detFalse, err)
	}

	for _, badDetCfg := range []string{
		"[diff]\n\trenames = bogus\n",
		"[diff]\n\trenameLimit = -1\n",
		"[diff]\n\trenameLimit = bogus\n",
	} {
		badDetView := mustParseConfigView(t, config.ScopeLocal, badDetCfg)
		if _, dErr := repo.TranslateDetectionConfig(badDetView, false); !errors.Is(dErr, config.ErrInvalidConfig) {
			t.Fatalf("raw %q expected ErrInvalidConfig, got %v", badDetCfg, dErr)
		}
	}
	for _, badMergeCfg := range []string{
		"[merge]\n\trenames = bogus\n",
		"[merge]\n\trenameLimit = bogus\n",
		"[diff]\n\trenames = bogus\n[merge]\n\trenames = false\n",
		"[diff]\n\trenameLimit = bogus\n[merge]\n\trenameLimit = 1200\n",
	} {
		if _, mErr := repo.TranslateDetectionConfig(mustParseConfigView(t, config.ScopeLocal, badMergeCfg), true); !errors.Is(mErr, config.ErrInvalidConfig) {
			t.Fatalf("raw %q expected ErrInvalidConfig, got %v", badMergeCfg, mErr)
		}
	}
}

func TestRapidTranslateDiffProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-config",
		"REQ-patch-render-config",
		"REQ-patch-dirstat-params",
		"REQ-tree-compare-detection-default",
		"REQ-tree-compare-limit-defaults",
	)

	type renamesCase struct {
		cfg  string
		want diff.DetectionMode
	}

	rapid.Check(t, func(rt *rapid.T) {
		ctxLines := rapid.IntRange(0, 50).Draw(rt, "ctxLines")
		interLines := rapid.IntRange(0, 20).Draw(rt, "interLines")
		indent := rapid.Bool().Draw(rt, "indent")
		algName := rapid.SampledFrom([]string{"myers", "minimal", "patience", "histogram"}).Draw(rt, "algName")
		quotePath := rapid.Bool().Draw(rt, "quotePath")
		noPrefix := rapid.Bool().Draw(rt, "noPrefix")
		suppress := rapid.Bool().Draw(rt, "suppress")

		dsMode := rapid.SampledFrom([]content.DirstatMode{
			content.DirstatChanges,
			content.DirstatLines,
			content.DirstatFiles,
		}).Draw(rt, "dsMode")
		dsCum := rapid.Bool().Draw(rt, "dsCum")
		dsInt := rapid.IntRange(0, 99).Draw(rt, "dsInt")
		dsFrac := rapid.IntRange(0, 9).Draw(rt, "dsFrac")
		dsExtraDigits := rapid.StringMatching("[0-9]{0,3}").Draw(rt, "dsExtraDigits")
		cumToken := "noncumulative"
		if dsCum {
			cumToken = "cumulative"
		}
		dsParam := fmt.Sprintf("%s,%s,%d.%d%s", dsMode.String(), cumToken, dsInt, dsFrac, dsExtraDigits)
		wantPermille := dsInt*10 + dsFrac

		renCase := rapid.SampledFrom([]renamesCase{
			{cfg: "false", want: diff.DetectNone},
			{cfg: "true", want: diff.DetectRenames},
			{cfg: "copy", want: diff.DetectCopies},
			{cfg: "copies", want: diff.DetectCopies},
		}).Draw(rt, "renCase")
		diffLimit := rapid.IntRange(0, 5000).Draw(rt, "diffLimit")
		mergeLimit := rapid.IntRange(0, 10000).Draw(rt, "mergeLimit")

		parsedDs, err := repo.ParseDirstatParams(content.DefaultDirstatOptions(), dsParam)
		if err != nil {
			rt.Fatalf("ParseDirstatParams(%q): %v", dsParam, err)
		}
		if parsedDs.Mode != dsMode || parsedDs.Cumulative != dsCum || parsedDs.Permille != wantPermille {
			rt.Fatalf("ParseDirstatParams(%q) = %+v, want mode=%v cum=%v permille=%d", dsParam, parsedDs, dsMode, dsCum, wantPermille)
		}

		rawCfg := fmt.Sprintf(
			"[core]\n\tquotePath = %v\n[diff]\n\tcontext = %d\n\tinterHunkContext = %d\n\tindentHeuristic = %v\n\talgorithm = %s\n\tnoPrefix = %v\n\tsuppressBlankEmpty = %v\n\tdirstat = %s\n\trenames = %s\n\trenameLimit = %d\n[merge]\n\trenameLimit = %d\n",
			quotePath, ctxLines, interLines, indent, algName, noPrefix, suppress, dsParam, renCase.cfg, diffLimit, mergeLimit,
		)
		src, err := config.Parse([]byte(rawCfg), config.Origin{Scope: config.ScopeLocal, Name: "rapid.cfg"})
		if err != nil {
			rt.Fatalf("Parse: %v", err)
		}
		view, err := config.NewView(src)
		if err != nil {
			rt.Fatalf("NewView: %v", err)
		}

		bundle, err := repo.TranslateLineDiffConfig(&view)
		if err != nil {
			rt.Fatalf("TranslateLineDiffConfig: %v", err)
		}
		if bundle.ContextLines != ctxLines || bundle.InterHunkLines != interLines || bundle.IndentHeuristic != indent {
			rt.Fatalf("unexpected bundle: %+v", bundle)
		}
		if named, ok := bundle.ConfiguredAlgorithm.(lines.NamedAlgorithm); !ok || named.Name() != algName {
			rt.Fatalf("ConfiguredAlgorithm = %v, want %q", bundle.ConfiguredAlgorithm, algName)
		}

		ro, qp, err := repo.TranslatePatchRenderConfig(&view, repo.PatchRenderConfigInput{})
		if err != nil {
			rt.Fatalf("TranslatePatchRenderConfig: %v", err)
		}
		wantSrc, wantDst := patch.DefaultSrcPrefix, patch.DefaultDstPrefix
		if noPrefix {
			wantSrc, wantDst = "", ""
		}
		if qp != quotePath || ro.QuotePath != quotePath || ro.SuppressBlankEmpty != suppress ||
			ro.SrcPrefix != wantSrc || ro.DstPrefix != wantDst {
			rt.Fatalf("unexpected render options: %+v (qp=%v)", ro, qp)
		}

		dsCfg, dsOrig, err := repo.TranslateDirstatConfig(&view)
		if err != nil || dsOrig == nil {
			rt.Fatalf("TranslateDirstatConfig: orig=%v err=%v", dsOrig, err)
		}
		if dsCfg.Mode != dsMode || dsCfg.Cumulative != dsCum || dsCfg.Permille != wantPermille {
			rt.Fatalf("TranslateDirstatConfig = %+v, want mode=%v cum=%v permille=%d", dsCfg, dsMode, dsCum, wantPermille)
		}

		detDiff, err := repo.TranslateDetectionConfig(&view, false)
		if err != nil {
			rt.Fatalf("TranslateDetectionConfig(false): %v", err)
		}
		if detDiff.Mode != renCase.want || detDiff.RenameLimit != diffLimit || detDiff.Merge != nil {
			rt.Fatalf("TranslateDetectionConfig(false) = %+v", detDiff)
		}
		if err := validateDetectionOptions(detDiff); err != nil {
			rt.Fatalf("Validate(detDiff): %v", err)
		}

		detMerge, err := repo.TranslateDetectionConfig(&view, true)
		if err != nil {
			rt.Fatalf("TranslateDetectionConfig(true): %v", err)
		}
		wantMergeMode := renCase.want
		if wantMergeMode == diff.DetectCopies {
			wantMergeMode = diff.DetectRenames
		}
		wantMergeLimit := mergeLimit
		if wantMergeLimit <= 0 {
			wantMergeLimit = diff.DefaultMergeRenameLimit
		}
		if detMerge.Mode != wantMergeMode || detMerge.RenameLimit != wantMergeLimit || detMerge.Merge == nil {
			rt.Fatalf("TranslateDetectionConfig(true) = %+v, want mode=%v limit=%d", detMerge, wantMergeMode, wantMergeLimit)
		}
		if err := validateDetectionOptions(detMerge); err != nil {
			rt.Fatalf("Validate(detMerge): %v", err)
		}
	})
}
