package patch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestApplyEnumsDefaultsSelectionAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-inputs",
		"REQ-patch-apply-options",
		"REQ-patch-apply-selection",
		"REQ-patch-apply-precedence",
		"REQ-patch-apply-whitespace-action",
	)

	ctx := context.Background()

	// Plain zero-value ApplyOptions vs DefaultApplyOptions.
	var zero ApplyOptions
	if zero.StripComponents != 0 || zero.WhitespaceAction != WhitespaceNowarn || zero.ReduceContext || zero.TrustExecutableBit || zero.WhitespaceRule != (whitespace.Rule{}) {
		t.Fatalf("zero ApplyOptions not literal off/0: %+v", zero)
	}
	def := DefaultApplyOptions()
	if def3 := DefaultThreeWayOptions(); def3.Policy != ThreeWayNone || def3.Favor != ThreeWayFavorNone || def3.Merger != nil {
		t.Fatalf("DefaultThreeWayOptions() = %+v, want Policy=ThreeWayNone Favor=ThreeWayFavorNone Merger=nil", def3)
	}
	if def.StripComponents != 1 || def.WhitespaceAction != WhitespaceWarn || !def.TrustExecutableBit || def.WhitespaceRule != whitespace.DefaultRule() {
		t.Fatalf("DefaultApplyOptions mismatch: %+v", def)
	}

	// Plain zero-value WhitespaceRule (Flags: 0) with WhitespaceError performs zero checks
	// rather than silently injecting whitespace.DefaultRule()!
	trailingWire := []byte(
		"diff --git a/f.txt b/f.txt\n" +
			"--- a/f.txt\n" +
			"+++ b/f.txt\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-a\n" +
			"+a   \n",
	)
	plainZeroRuleOpts := ApplyOptions{
		StripComponents:  1,
		WhitespaceAction: WhitespaceError,
	}
	outZeroRule, err := ApplyWireBytes(ctx, FileState{Path: "f.txt", Present: true, Content: []byte("a\n")}, trailingWire, plainZeroRuleOpts)
	if err != nil || string(outZeroRule.ResultContent) != "a   \n" || len(outZeroRule.WhitespaceFindings) != 0 {
		t.Fatalf("plain zero WhitespaceRule should enable zero checks, got (%+v, %v)", outZeroRule, err)
	}

	// WhitespaceRuleResolver receives baseRule (`ApplyOptions.WhitespaceRule`) so `.gitattributes`
	// overlays `core.whitespace` rather than shadowing it!
	baseRuleOpts := DefaultApplyOptions()
	baseRuleOpts.WhitespaceAction = WhitespaceError
	baseRuleOpts.WhitespaceRule = whitespace.Rule{Flags: whitespace.TabInIndent, TabWidth: 4}
	var observedBase whitespace.Rule
	baseRuleOpts.WhitespaceResolver = WhitespaceRuleResolverFunc(func(_ context.Context, _ string, base whitespace.Rule) (whitespace.Rule, error) {
		observedBase = base
		base.Flags |= whitespace.BlankAtEOL
		return base, nil
	})
	_, wsOverlayErr := ApplyWireBytes(ctx, FileState{Path: "f.txt", Present: true, Content: []byte("a\n")}, trailingWire, baseRuleOpts)
	if !errors.Is(wsOverlayErr, ErrPatchNotApplicable) || observedBase.TabWidth != 4 || (observedBase.Flags&whitespace.TabInIndent) == 0 {
		t.Fatalf("WhitespaceRuleResolver did not receive baseRule: err=%v observedBase=%+v", wsOverlayErr, observedBase)
	}

	if !WhitespaceMatchExact.Valid() || !WhitespaceMatchSpaceChange.Valid() || !WhitespaceMatchAll.Valid() || WhitespaceMatch(9).Valid() {
		t.Fatalf("WhitespaceMatch.Valid mismatch")
	}
	if !WhitespaceNowarn.Valid() || !WhitespaceWarn.Valid() || !WhitespaceFix.Valid() || !WhitespaceError.Valid() || !WhitespaceErrorAll.Valid() || WhitespaceAction(9).Valid() {
		t.Fatalf("WhitespaceAction.Valid mismatch")
	}
	if !ThreeWayNone.Valid() || !ThreeWayFirst.Valid() || !ThreeWayFallbackAfterFailure.Valid() || ThreeWayPolicy(9).Valid() {
		t.Fatalf("ThreeWayPolicy.Valid mismatch")
	}
	if !ThreeWayFavorNone.Valid() || !ThreeWayFavorOurs.Valid() || !ThreeWayFavorTheirs.Valid() || ThreeWayFavor(9).Valid() {
		t.Fatalf("ThreeWayFavor.Valid mismatch")
	}

	comp := wildmatch.Compiler()
	mustMatch := func(path, prefix string, rules []PathSelectRule, c pattern.GlobCompiler) bool {
		t.Helper()
		ok, err := MatchSelectedPath(path, prefix, rules, c)
		if err != nil {
			t.Fatalf("MatchSelectedPath(%q): unexpected error %v", path, err)
		}
		return ok
	}
	rulesExcludeOnly := []PathSelectRule{ExcludePath("vendor/*")}
	if mustMatch("vendor/a/b.go", "", rulesExcludeOnly, comp) {
		t.Fatalf("expected vendor/* to match vendor/a/b.go without pathname mode")
	}
	if !mustMatch("pkg/main.go", "", rulesExcludeOnly, comp) {
		t.Fatalf("expected unmatched path to be included when no include rule exists")
	}
	if mustMatch("exact/path.go", "", []PathSelectRule{ExcludePath("exact/path.go")}, nil) {
		t.Fatalf("expected literal exclude rule to match without GlobCompiler")
	}

	rulesFirstWins := []PathSelectRule{
		ExcludePath("pkg/secret/*"),
		IncludePath("pkg/*"),
	}
	if mustMatch("pkg/secret/key.txt", "", rulesFirstWins, comp) {
		t.Fatalf("expected first matching exclude rule to win")
	}
	if !mustMatch("pkg/sub/ok.go", "", rulesFirstWins, comp) {
		t.Fatalf("expected pkg/* include rule to match pkg/sub/ok.go")
	}
	if mustMatch("other/file.go", "", rulesFirstWins, comp) {
		t.Fatalf("expected unmatched path to be excluded when at least one include rule exists")
	}
	if mustMatch("other/file.go", "pkg", []PathSelectRule{IncludePath("*")}, comp) {
		t.Fatalf("expected PathPrefix to filter out paths outside pkg/ before include rules")
	}
	globErr := errors.New("broken glob syntax")
	badComp := pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
		return nil, globErr
	})
	if _, err := MatchSelectedPath("vendor/a.go", "", rulesExcludeOnly, badComp); !errors.Is(err, ErrInvalidApplyOptions) || !errors.Is(err, globErr) {
		t.Fatalf("MatchSelectedPath(failing compiler) = %v, want ErrInvalidApplyOptions wrapping globErr", err)
	}
	if _, err := MatchSelectedPath("vendor/a.go", "", rulesExcludeOnly, nil); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("MatchSelectedPath(glob rule with nil compiler) = %v, want ErrInvalidApplyOptions", err)
	}

	// ValidateApplyOptions matrix.
	badCases := []struct {
		name string
		mod  func(*ApplyOptions)
	}{
		{"bad_format", func(o *ApplyOptions) { o.Format = object.Format(77) }},
		{"bad_profile", func(o *ApplyOptions) { o.TargetProfile = TargetProfile(77) }},
		{"neg_strip", func(o *ApplyOptions) { o.StripComponents = -1 }},
		{"neg_min_context", func(o *ApplyOptions) { o.MinContext = -2 }},
		{"bad_ws_match", func(o *ApplyOptions) { o.WhitespaceMatch = WhitespaceMatch(77) }},
		{"bad_ws_action", func(o *ApplyOptions) { o.WhitespaceAction = WhitespaceAction(77) }},
		{"bad_ws_rule_conflict", func(o *ApplyOptions) {
			o.WhitespaceRule = whitespace.Rule{Flags: whitespace.TabInIndent | whitespace.IndentWithNonTab, TabWidth: 8}
		}},
		{"bad_ws_tabwidth_zero_flags", func(o *ApplyOptions) {
			o.WhitespaceRule = whitespace.Rule{Flags: 0, TabWidth: 99}
		}},
		{"bad_directory_escape", func(o *ApplyOptions) { o.Directory = "../outside" }},
		{"bad_directory_abs", func(o *ApplyOptions) { o.Directory = "/abs" }},
		{"bad_path_prefix", func(o *ApplyOptions) { o.PathPrefix = "../outside" }},
		{"glob_selection_without_compiler", func(o *ApplyOptions) { o.Selection = []PathSelectRule{IncludePath("*.go")} }},
		{"nil_glob_compiler_func", func(o *ApplyOptions) { o.GlobCompiler = pattern.GlobCompilerFunc(nil) }},
		{"bad_threeway_policy", func(o *ApplyOptions) { o.ThreeWay.Policy = ThreeWayPolicy(77) }},
		{"threeway_missing_merger", func(o *ApplyOptions) { o.ThreeWay.Policy = ThreeWayFirst }},
		{"bad_threeway_favor", func(o *ApplyOptions) {
			o.ThreeWay.Policy = ThreeWayFirst
			o.ThreeWay.Merger = newTestThreeWayMerger()
			o.ThreeWay.Favor = ThreeWayFavor(77)
		}},
		{"favor_and_union", func(o *ApplyOptions) {
			o.ThreeWay.Policy = ThreeWayFirst
			o.ThreeWay.Merger = newTestThreeWayMerger()
			o.ThreeWay.Favor = ThreeWayFavorOurs
			o.ThreeWay.Union = true
		}},
		{"favor_without_threeway", func(o *ApplyOptions) { o.ThreeWay.Favor = ThreeWayFavorOurs }},
		{"reject_with_threeway", func(o *ApplyOptions) {
			o.Reject = true
			o.ThreeWay.Policy = ThreeWayFirst
			o.ThreeWay.Merger = newTestThreeWayMerger()
		}},
		{"nil_ws_resolver_func", func(o *ApplyOptions) { o.WhitespaceResolver = WhitespaceRuleResolverFunc(nil) }},
		{"nil_inbound_func", func(o *ApplyOptions) { o.InboundConverter = diff.InboundConverterFunc(nil) }},
		{"nil_safety_func", func(o *ApplyOptions) { o.PathSafety = PathSafetyPolicyFunc(nil) }},
		{"nil_hunk_selector_func", func(o *ApplyOptions) { o.HunkSelector = HunkSelectorFunc(nil) }},
		{"nil_threeway_merger_func", func(o *ApplyOptions) { o.ThreeWay.Merger = ThreeWayMergerFunc(nil) }},
		{"nil_threeway_presenter_func", func(o *ApplyOptions) { o.ThreeWay.Presenter = ThreeWayPresenterFunc(nil) }},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := DefaultApplyOptions()
			tc.mod(&o)
			err := ValidateApplyOptions(o)
			if !errors.Is(err, ErrInvalidApplyOptions) {
				t.Fatalf("ValidateApplyOptions(%s) = %v, want ErrInvalidApplyOptions", tc.name, err)
			}
		})
	}

	// Nil *Func adapter guards.
	if _, err := (WhitespaceRuleResolverFunc)(nil).ResolveWhitespaceRule(ctx, "a.txt", whitespace.DefaultRule()); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("nil WhitespaceRuleResolverFunc err = %v", err)
	}
	if err := (PathSafetyPolicyFunc)(nil).CheckApplyPath("a.txt", object.ModeRegular); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("nil PathSafetyPolicyFunc err = %v", err)
	}
	if _, err := (HunkSelectorFunc)(nil).SelectPatchHunks(ctx, HunkSelectionRequest{}); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("nil HunkSelectorFunc err = %v", err)
	}
	if _, err := (ThreeWayMergerFunc)(nil).MergePatchThreeWay(ctx, ThreeWayMergeRequest{Path: "a.txt"}); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("nil ThreeWayMergerFunc err = %v", err)
	}
	if _, _, err := (ThreeWayPresenterFunc)(nil).PresentThreeWayConflict(ctx, ThreeWayMergeRequest{Path: "a.txt"}, ThreeWayMergeResult{}); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("nil ThreeWayPresenterFunc err = %v", err)
	}
}

func TestPropertyMatchSelectedPathAndDirectoryRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-selection",
		"REQ-patch-apply-options",
	)

	comp := wildmatch.Compiler()
	rapid.Check(t, func(rt *rapid.T) {
		segs := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9_]{1,6}`), 1, 4).Draw(rt, "segs")
		path := strings.Join(segs, "/")
		prefixDepth := rapid.IntRange(0, len(segs)).Draw(rt, "prefixDepth")
		var prefix string
		if prefixDepth > 0 && prefixDepth < len(segs) {
			prefix = strings.Join(segs[:prefixDepth], "/")
		}

		// First-match-wins: prepending an exact ExcludePath(path) ALWAYS excludes path;
		// prepending an exact IncludePath(path) ALWAYS includes path (when inside prefix).
		tailRules := []PathSelectRule{
			IncludePath("*"),
			ExcludePath("*"),
		}
		if sel, err := MatchSelectedPath(path, prefix, append([]PathSelectRule{ExcludePath(path)}, tailRules...), comp); err != nil || sel {
			rt.Fatalf("first-match ExcludePath(%q) failed to exclude: (%v, %v)", path, sel, err)
		}
		if sel, err := MatchSelectedPath(path, prefix, append([]PathSelectRule{IncludePath(path)}, tailRules...), comp); err != nil || !sel {
			rt.Fatalf("first-match IncludePath(%q) failed to include under prefix %q: (%v, %v)", path, prefix, sel, err)
		}

		// Directory normalization rejects any escaping `..` prefix and normalizes internal `.` and `//`.
		norm, err := normalizeApplyDirectory(path + "//./")
		if err != nil || norm != path {
			rt.Fatalf("normalizeApplyDirectory(%q) = (%q, %v), want (%q, nil)", path+"//./", norm, err, path)
		}
	})
}
