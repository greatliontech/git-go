package log_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/object"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"pgregory.net/rapid"
)

func TestLineRangeParsingResolutionFuncnameAndHistorySimplification(t *testing.T) {
	t.Parallel()
	rig := newLogRig(t)

	// c1 introduces calc.go with two functions `Alpha` and `Beta` (10 lines total).
	srcV1 := strings.Join([]string{
		"package calc",
		"",
		"func Alpha() int {",
		"\treturn 1",
		"}",
		"",
		"func Beta() int {",
		"\treturn 10",
		"}",
		"",
	}, "\n")
	t1 := rig.putTree(t, map[string]string{"calc.go": srcV1})
	c1 := rig.putCommit(t, t1, nil, "add Alpha and Beta\n", 100)

	// c2 modifies ONLY Alpha (leaving Beta untouched!).
	srcV2 := strings.Join([]string{
		"package calc",
		"",
		"func Alpha() int {",
		"\tx := 2",
		"\treturn x",
		"}",
		"",
		"func Beta() int {",
		"\treturn 10",
		"}",
		"",
	}, "\n")
	t2 := rig.putTree(t, map[string]string{"calc.go": srcV2})
	c2 := rig.putCommit(t, t2, []object.Commit{c1}, "update Alpha only\n", 200)

	// c3 modifies Beta (`return 20`).
	srcV3 := strings.Join([]string{
		"package calc",
		"",
		"func Alpha() int {",
		"\tx := 2",
		"\treturn x",
		"}",
		"",
		"func Beta() int {",
		"\treturn 20",
		"}",
		"",
	}, "\n")
	t3 := rig.putTree(t, map[string]string{"calc.go": srcV3})
	c3 := rig.putCommit(t, t3, []object.Commit{c2}, "update Beta\n", 300)

	// c4 merges a side branch that did not touch Beta -> merge must simplify to first unchanged parent!
	tSide := rig.putTree(t, map[string]string{
		"calc.go":   srcV3,
		"README.md": "docs\n",
	})
	cSide := rig.putCommit(t, tSide, []object.Commit{c3}, "docs only\n", 350)
	cMerge := rig.putCommit(t, tSide, []object.Commit{c3, cSide}, "merge docs\n", 400)
	rig.setRef(t, "refs/heads/main", cMerge.ID())

	tgt, err := porclog.ForRepository(rig.repo)
	if err != nil {
		t.Fatal(err)
	}

	goDrv, ok := driver.BuiltinDriver("golang")
	if !ok {
		t.Fatalf("expected builtin golang driver")
	}
	attrReader := attr.ReaderFunc(func(_ context.Context, path string, names []string) ([]attr.State, error) {
		out := make([]attr.State, len(names))
		for i, name := range names {
			if strings.HasSuffix(path, ".go") && name == "diff" {
				out[i] = attr.ValueState("golang")
			} else {
				out[i] = attr.UnspecifiedState()
			}
		}
		return out, nil
	})
	compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	// 1. Execute function-name selector `-L :Beta:calc.go` with `*.go diff=golang`:
	// Selects ONLY `c3` and `c1`, clips hunks strictly to Beta (no Alpha lines leaked!),
	// keeps immediate parent `[c2]` on `c3` when `RewriteParents == false`, and rewrites to `[c1]` when `RewriteParents == true`!
	fnOpts := porclog.DefaultOptions()
	fnOpts.LineRanges = mustLineRanges(t, ":Beta:calc.go")
	fnOpts.RegexCompiler = compiler
	fnOpts.Drivers = map[string]driver.Driver{"golang": goDrv}
	fnOpts.Attrs = attrReader
	fnRes, err := porclog.Log(rig.ctx, tgt, fnOpts)
	if err != nil {
		t.Fatalf("Log(-L :Beta:calc.go): %v", err)
	}
	if len(fnRes.Commits) != 2 || fnRes.Commits[0].ID != c3.ID() || fnRes.Commits[1].ID != c1.ID() {
		t.Fatalf("expected -L :Beta:calc.go history [c3, c1], got %d commits", len(fnRes.Commits))
	}
	c3Patch := string(fnRes.Commits[0].Comparisons[0].PatchBytes)
	c1Patch := string(fnRes.Commits[1].Comparisons[0].PatchBytes)
	if !strings.Contains(c3Patch, "@@ -7,3 +7,3 @@") && !strings.Contains(c3Patch, "@@ -8,3 +8,3 @@") {
		t.Fatalf("unexpected c3 hunk header:\n%s", c3Patch)
	}
	if !strings.Contains(c3Patch, " func Beta() int {\n-\treturn 10\n+\treturn 20\n }\n") ||
		strings.Contains(c3Patch, "\n func Alpha") ||
		strings.Contains(c3Patch, "\n+func Alpha") ||
		strings.Contains(c3Patch, "\n-func Alpha") {
		t.Fatalf("c3 patch body not clipped strictly to Beta:\n%s", c3Patch)
	}
	if !strings.Contains(c1Patch, "@@ -0,0 +7,3 @@") || strings.Contains(c1Patch, "\n+func Alpha") {
		t.Fatalf("root c1 patch must clip strictly to Beta (lines 7..9), got:\n%s", c1Patch)
	}
	if !slices.Equal(fnRes.Commits[0].Parents, []object.ID{c2.ID()}) {
		t.Fatalf("expected unrewritten linear parent [c2] when RewriteParents=false, got %v", fnRes.Commits[0].Parents)
	}

	fnRewrite := fnOpts
	fnRewrite.RewriteParents = true
	fnRewriteRes, err := porclog.Log(rig.ctx, tgt, fnRewrite)
	if err != nil || !slices.Equal(fnRewriteRes.Commits[0].Parents, []object.ID{c1.ID()}) {
		t.Fatalf("expected RewriteParents=true to collapse linear parent to [c1], got (%v, %v)", fnRewriteRes.Commits[0].Parents, err)
	}

	// 2. Regex + offset `-L /func Beta/,+3:calc.go`, omitted start `,1:calc.go`, and reversed bounds `10,8:calc.go`:
	numOpts := porclog.DefaultOptions()
	numOpts.LineRanges = mustLineRanges(t, "/func Beta/,+3:calc.go")
	numOpts.RegexCompiler = compiler
	numRes, err := porclog.Log(rig.ctx, tgt, numOpts)
	if err != nil || len(numRes.Commits) != 2 {
		t.Fatalf("Log(-L /func Beta/,+3:calc.go) = (%d, %v)", len(numRes.Commits), err)
	}

	omittedStartOpts := porclog.DefaultOptions()
	omittedStartOpts.LineRanges = mustLineRanges(t, ",1:calc.go")
	omittedRes, err := porclog.Log(rig.ctx, tgt, omittedStartOpts)
	if err != nil || len(omittedRes.Commits) != 1 || omittedRes.Commits[0].ID != c1.ID() {
		t.Fatalf("Log(-L ,1:calc.go) = (%d, %v), want [c1]", len(omittedRes.Commits), err)
	}
	if !strings.Contains(string(omittedRes.Commits[0].Comparisons[0].PatchBytes), "@@ -0,0 +1,1 @@\n+package calc\n") {
		t.Fatalf("expected root hunk clipped to @@ -0,0 +1,1 @@, got:\n%s", omittedRes.Commits[0].Comparisons[0].PatchBytes)
	}

	revOpts := porclog.DefaultOptions()
	revOpts.LineRanges = mustLineRanges(t, "10,8:calc.go")
	revRes, err := porclog.Log(rig.ctx, tgt, revOpts)
	if err != nil || len(revRes.Commits) != 2 {
		t.Fatalf("Log(-L 10,8:calc.go) = (%d, %v), want 2 commits", len(revRes.Commits), err)
	}

	// 3. Post-filtering (`Until` / `GrepPatterns`): `Until: 150` filters out `c3 (ts=300)` AFTER `activeRanges` propagates through `c3` to `c1 (ts=100)`!
	untilOpts := fnOpts
	untilOpts.Until = time.Unix(150, 0).UTC()
	untilRes, err := porclog.Log(rig.ctx, tgt, untilOpts)
	if err != nil || len(untilRes.Commits) != 1 || untilRes.Commits[0].ID != c1.ID() {
		t.Fatalf("Log(-L :Beta:calc.go --until=150) = (%+v, %v), want [c1]", untilRes.Commits, err)
	}

	// 4. Non-simplified merge modifying tracked range relative to BOTH parents emits 2 `Comparisons` by default!
	srcConflictMerge := strings.Join([]string{
		"package calc",
		"",
		"func Alpha() int {",
		"\tx := 2",
		"\treturn x",
		"}",
		"",
		"func Beta() int {",
		"\treturn 99",
		"}",
		"",
	}, "\n")
	tSideBeta := rig.putTree(t, map[string]string{
		"calc.go": strings.ReplaceAll(srcV3, "return 20", "return 30"),
	})
	cSideBeta := rig.putCommit(t, tSideBeta, []object.Commit{c2}, "side Beta 30\n", 320)
	tEvilMerge := rig.putTree(t, map[string]string{"calc.go": srcConflictMerge})
	cEvilMerge := rig.putCommit(t, tEvilMerge, []object.Commit{c3, cSideBeta}, "evil merge Beta 99\n", 450)
	rig.setRef(t, "refs/heads/evil", cEvilMerge.ID())

	evilOpts := fnOpts
	evilOpts.Operands = []string{"evil"}
	evilRes, err := porclog.Log(rig.ctx, tgt, evilOpts)
	if err != nil || len(evilRes.Commits) == 0 || evilRes.Commits[0].ID != cEvilMerge.ID() || len(evilRes.Commits[0].Comparisons) != 2 {
		t.Fatalf("expected non-simplified -L merge to emit 2 parent comparisons by default, got (%+v, %v)", evilRes.Commits, err)
	}

	// 5. Validation & precedence: negative MaxCount/Skip, accompanying pathspecs, lines past EOF, unmatched regex, or FullDiff fail as ErrInvalidOptions BEFORE canceled ctx!
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	for _, bad := range []func(*porclog.Options){
		func(o *porclog.Options) {
			o.LineRanges = mustLineRanges(t, "1,2:calc.go")
			o.MaxCount = -2
		},
		func(o *porclog.Options) { o.LineRanges = mustLineRanges(t, "1,2:calc.go"); o.Skip = -1 },
		func(o *porclog.Options) {
			o.LineRanges = mustLineRanges(t, "1,2:calc.go")
			o.Pathspecs = []string{"calc.go"}
		},
		func(o *porclog.Options) { o.LineRanges = mustLineRanges(t, "1,2:../escape.go") },
		func(o *porclog.Options) { o.LineRanges = mustLineRanges(t, "1,2:calc.go"); o.FullDiff = true },
		func(o *porclog.Options) {
			o.LineRanges = []porclog.LineRangeSpec{
				{
					Path:  "calc.go",
					Range: blame.RangeSpec{StartKind: blame.AnchorLine, StartLine: 0, EndKind: blame.EndLine, EndLine: 2},
				},
			}
		},
	} {
		bo := porclog.DefaultOptions()
		bad(&bo)
		if _, bErr := porclog.Log(canceledCtx, tgt, bo); !errors.Is(bErr, porclog.ErrInvalidOptions) {
			t.Fatalf("expected ErrInvalidOptions before context.Canceled for invalid -L option, got %v", bErr)
		}
	}
	for _, bad := range []func(*porclog.Options){
		func(o *porclog.Options) { o.LineRanges = mustLineRanges(t, "999,1000:calc.go") },
		func(o *porclog.Options) {
			o.LineRanges = mustLineRanges(t, "/NO_SUCH_REGEX/,+1:calc.go")
			o.RegexCompiler = compiler
		},
	} {
		bo := porclog.DefaultOptions()
		bad(&bo)
		if _, bErr := porclog.Log(rig.ctx, tgt, bo); !errors.Is(bErr, porclog.ErrInvalidOptions) {
			t.Fatalf("expected ErrInvalidOptions for unresolved -L range, got %v", bErr)
		}
	}

	// 6. Pure-addition clipped sub-hunk in non-empty file emits exact 1-based OldStart (`@@ -3,0 +3,1 @@`),
	//    clock-skewed diamond merge traverses topologically so base commit is not lost, and Pipeline.Search filters -L commits!
	srcAddBase := "line1\nline2\nline4\n"
	srcAddChild := "line1\nline2\ninserted\nline4\n"
	cAddBase := rig.putCommit(t, rig.putTree(t, map[string]string{"add.txt": srcAddBase}), nil, "base\n", 250)
	// Clock-skewed diamond: P1(ts=350) keeps base unchanged while P2(ts=200 < base 250!) adds `inserted`, merged at M(ts=400).
	cSkewP1 := rig.putCommit(t, rig.putTree(t, map[string]string{"add.txt": srcAddBase, "other.txt": "p1\n"}), []object.Commit{cAddBase}, "p1\n", 350)
	cSkewP2 := rig.putCommit(t, rig.putTree(t, map[string]string{"add.txt": srcAddChild}), []object.Commit{cAddBase}, "p2\n", 200)
	cSkewMerge := rig.putCommit(t, rig.putTree(t, map[string]string{"add.txt": srcAddChild, "other.txt": "p1\n"}), []object.Commit{cSkewP1, cSkewP2}, "merge\n", 400)
	rig.setRef(t, "refs/heads/skew-lr", cSkewMerge.ID())

	// Pure addition at new line 3 after two preceding preimage lines emits 1-based OldStart 3 (`@@ -3,0 +3,1 @@`).
	pureAddOpts := porclog.DefaultOptions()
	pureAddOpts.Operands = []string{"skew-lr"}
	pureAddOpts.LineRanges = mustLineRanges(t, "3,3:add.txt")
	pureAddRes, err := porclog.Log(rig.ctx, tgt, pureAddOpts)
	if err != nil || len(pureAddRes.Commits) != 1 || pureAddRes.Commits[0].ID != cSkewP2.ID() {
		t.Fatalf("Log(-L 3,3:add.txt skew-lr) = (%+v, %v), want [cSkewP2]", pureAddRes.Commits, err)
	}
	if !strings.Contains(string(pureAddRes.Commits[0].Comparisons[0].PatchBytes), "@@ -3,0 +3,1 @@\n+inserted\n") {
		t.Fatalf("pure-addition clipped sub-hunk OldStart mismatch:\n%s", pureAddRes.Commits[0].Comparisons[0].PatchBytes)
	}

	// Clock-skewed diamond tracking line 1 (`line1` from cAddBase(ts=250) through cSkewP2(ts=200)):
	// P1 dropped `track.txt`, P2 modified `track.txt` over Base(250), M took P2's `track.txt`!
	cDiaBase := rig.putCommit(t, rig.putTree(t, map[string]string{"track.txt": "orig\nkeep\n"}), nil, "dia-base\n", 250)
	cDiaP1 := rig.putCommit(t, rig.putTree(t, map[string]string{"other.txt": "x\n"}), []object.Commit{cDiaBase}, "dia-p1\n", 350)
	cDiaP2 := rig.putCommit(t, rig.putTree(t, map[string]string{"track.txt": "mod\nkeep\n"}), []object.Commit{cDiaBase}, "dia-p2\n", 200)
	cDiaMerge := rig.putCommit(t, rig.putTree(t, map[string]string{"track.txt": "mod\nkeep\n", "other.txt": "x\n"}), []object.Commit{cDiaP1, cDiaP2}, "dia-merge\n", 400)
	rig.setRef(t, "refs/heads/dia-lr", cDiaMerge.ID())

	diaOpts := porclog.DefaultOptions()
	diaOpts.Operands = []string{"dia-lr"}
	diaOpts.LineRanges = mustLineRanges(t, "2,2:track.txt")
	diaRes, err := porclog.Log(rig.ctx, tgt, diaOpts)
	if err != nil || len(diaRes.Commits) != 1 || diaRes.Commits[0].ID != cDiaBase.ID() {
		t.Fatalf("clock-skewed diamond -L lost cDiaBase: (%+v, %v)", diaRes.Commits, err)
	}

	// Pipeline.Search (`-S`) filters `-L` commits before MaxCount!
	pickLR := fnOpts
	pickLR.Operands = []string{"main"}
	pickLR.MaxCount = 1
	pickLR.Pipeline.Search.Kind = content.PickaxeOccurrences
	pickLR.Pipeline.Search.Needle = "return 10"
	pickLRRes, err := porclog.Log(rig.ctx, tgt, pickLR)
	if err != nil || len(pickLRRes.Commits) != 1 || pickLRRes.Commits[0].ID != c3.ID() {
		t.Fatalf("Log(-L + -S -n 1) = (%+v, %v), want [c3]", pickLRRes.Commits, err)
	}
	pickNoMatch := pickLR
	pickNoMatch.Pipeline.Search.Needle = "DOES_NOT_EXIST_ANYWHERE"
	pickNoMatchRes, err := porclog.Log(rig.ctx, tgt, pickNoMatch)
	if err != nil || len(pickNoMatchRes.Commits) != 0 {
		t.Fatalf("-L + unmatched -S = (%d commits, %v), want 0", len(pickNoMatchRes.Commits), err)
	}

	// `FindCopiesHarder: true` with `CopySources == nil` and `Break.Enabled: true` work cleanly in `-L`,
	// and `ReflogGrepPatterns` without `ReflogWalk` is rejected upfront before canceled ctx!
	harderDet := diff.DefaultGitDetectionOptions()
	harderDet.Mode = diff.DetectCopies
	harderDet.FindCopiesHarder = true
	harderLR := fnOpts
	harderLR.Operands = []string{"main"}
	harderLR.Pipeline.Detection.Policy = diff.GitDetectionPolicy(harderDet)
	harderLR.Pipeline.Break.Enabled = true
	if harderRes, err := porclog.Log(rig.ctx, tgt, harderLR); err != nil || len(harderRes.Commits) != 2 {
		t.Fatalf("Log(-L + FindCopiesHarder + Break) = (%d commits, %v), want 2", len(harderRes.Commits), err)
	}

	// Complete >50% in-place file rewrite (>= 400 bytes `MinBreakSize`!) under `Break.Enabled: true`
	// (both with Detection.Policy and with Detection.Policy == nil) must rejoin unpaired broken halves
	// via `detect.MergeBroken`, preserving `Old.Present == true` and continuing to the ancestor commit!
	cRwBase := rig.putCommit(t, rig.putTree(t, map[string]string{
		"rw.txt": strings.Repeat("alpha_beta_gamma_original_content_line_padding\n", 12),
	}), nil, "rw-base\n", 500)
	cRwFull := rig.putCommit(t, rig.putTree(t, map[string]string{
		"rw.txt": strings.Repeat("completely_distinct_rewritten_replacement_text\n", 12),
	}), []object.Commit{cRwBase}, "rw-full\n", 600)
	rig.setRef(t, "refs/heads/rw-tip", cRwFull.ID())

	for _, withPolicy := range []bool{true, false} {
		rwOpts := porclog.DefaultOptions()
		rwOpts.Operands = []string{"rw-tip"}
		rwOpts.LineRanges = mustLineRanges(t, "1,2:rw.txt")
		rwOpts.Pipeline.Break.Enabled = true
		if !withPolicy {
			rwOpts.Pipeline.Detection.Policy = nil
		}
		rwRes, rwErr := porclog.Log(rig.ctx, tgt, rwOpts)
		if rwErr != nil || len(rwRes.Commits) != 2 || rwRes.Commits[0].ID != cRwFull.ID() || rwRes.Commits[1].ID != cRwBase.ID() {
			t.Fatalf("Log(-L + Break in-place rewrite, withPolicy=%v) = (%+v, %v), want [cRwFull, cRwBase]", withPolicy, rwRes.Commits, rwErr)
		}
		if len(rwRes.Commits[0].Comparisons) != 1 || len(rwRes.Commits[0].Comparisons[0].Diffs) != 1 || !rwRes.Commits[0].Comparisons[0].Diffs[0].Old.Present {
			t.Fatalf("Log(-L + Break in-place rewrite, withPolicy=%v) severed Old.Present: %+v", withPolicy, rwRes.Commits[0].Comparisons)
		}
	}
	canceledLR, cancelLR := context.WithCancel(rig.ctx)
	cancelLR()
	badReflogGrepLR := fnOpts
	badReflogGrepLR.Operands = []string{"main"}
	badReflogGrepLR.ReflogGrepPatterns = []string{"x"}
	if _, err := porclog.Log(canceledLR, tgt, badReflogGrepLR); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Log(-L + ReflogGrepPatterns, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
}

func TestParseLineRangeArgs(t *testing.T) {
	t.Parallel()

	empty, err := porclog.ParseLineRangeArgs()
	if err != nil || empty != nil {
		t.Fatalf("ParseLineRangeArgs() = (%v, %v), want (nil, nil)", empty, err)
	}

	multi, err := porclog.ParseLineRangeArgs("1,2:a.go", ":Func:b.go")
	if err != nil || len(multi) != 2 || multi[0].Path != "a.go" || multi[1].Path != "b.go" {
		t.Fatalf("ParseLineRangeArgs(multi) = (%+v, %v)", multi, err)
	}

	if _, err := porclog.ParseLineRangeArgs("1,2:a.go", "missing-colon"); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("ParseLineRangeArgs(invalid) = %v, want ErrInvalidOptions", err)
	}
}

func mustLineRanges(t *testing.T, raw ...string) []porclog.LineRangeSpec {
	t.Helper()
	specs, err := porclog.ParseLineRangeArgs(raw...)
	if err != nil {
		t.Fatalf("ParseLineRangeArgs(%v): %v", raw, err)
	}
	return specs
}

func TestParseLineRangeArgProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		start := rapid.IntRange(1, 500).Draw(rt, "start")
		end := rapid.IntRange(1, 500).Draw(rt, "end")
		file := rapid.SampledFrom([]string{"a.go", "dir/sub/file.txt", "c:colon.txt"}).Draw(rt, "file")
		spec, err := porclog.ParseLineRangeArg(
			strings.Join([]string{
				itoaTest(start) + "," + itoaTest(end),
				file,
			}, ":"),
		)
		if err != nil {
			rt.Fatalf("ParseLineRangeArg failed: %v", err)
		}
		if spec.Path != file ||
			spec.Range.StartKind != blame.AnchorLine ||
			spec.Range.StartLine != start ||
			spec.Range.EndKind != blame.EndLine ||
			spec.Range.EndLine != end {
			rt.Fatalf("unexpected parsed spec: %+v", spec)
		}
	})
}

func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
