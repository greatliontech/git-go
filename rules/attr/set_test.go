package attr_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSetEnumsAssemblyAndQueryPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-explicit",
		"REQ-worktree-rules-assembly-success",
		"REQ-worktree-rules-assembly-outcomes",
		"REQ-worktree-rules-assembly-cancel",
		"REQ-worktree-rules-live-assembly",
		"REQ-worktree-rules-query-precedence",
		"REQ-worktree-rules-attr-outcomes",
		"REQ-worktree-rules-attr-unavailable",
		"REQ-worktree-rules-name-kind",
		"REQ-worktree-rules-name-data",
		"REQ-worktree-rules-value-stable",
		"REQ-worktree-rules-no-write",
	)

	// SubjectKind and ModeDirection enums.
	if attr.SubjectFile.String() != "file" || !attr.SubjectFile.Valid() ||
		attr.SubjectDirectory.String() != "directory" || !attr.SubjectDirectory.Valid() ||
		attr.SubjectKind(9).Valid() || attr.SubjectKind(9).String() != "SubjectKind(9)" {
		t.Fatal("SubjectKind enum mismatch")
	}
	if attr.ModeWorkingTree.String() != "working-tree" || !attr.ModeWorkingTree.Valid() ||
		attr.ModeIndex.String() != "index" || !attr.ModeIndex.Valid() ||
		attr.ModeDirection(9).Valid() || attr.ModeDirection(9).String() != "ModeDirection(9)" {
		t.Fatal("ModeDirection enum mismatch")
	}
	if def := attr.DefaultOptions(); def.CaseFold || def.CacheSources || def.ModeDirection != attr.ModeWorkingTree {
		t.Fatalf("DefaultOptions() = %+v", def)
	}

	ctx := context.Background()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Assembly cancellation precedes option validation and source access (REQ-worktree-rules-assembly-cancel).
	if _, err := attr.NewRuleSet(cancelCtx, attr.Options{ModeDirection: attr.ModeDirection(99)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewRuleSet(canceled, invalid ModeDirection) = %v, want context.Canceled", err)
	}
	if _, err := attr.NewRuleSet(ctx, attr.Options{ModeDirection: attr.ModeDirection(99)}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("NewRuleSet(invalid ModeDirection) = %v, want ErrUnavailable", err)
	}

	// Nil context panics on NewRuleSet, Query, QueryAll, and nil SubmoduleHEADProbeFunc.
	for _, fn := range []func(){
		func() {
			var nilCtx context.Context
			_, _ = attr.NewRuleSet(nilCtx, attr.DefaultOptions())
		},
		func() {
			var nilCtx context.Context
			var nilSet *attr.RuleSet
			_, _ = nilSet.Query(nilCtx, "a.go", attr.SubjectFile, []string{"text"})
		},
		func() {
			var nilCtx context.Context
			var nilSet *attr.RuleSet
			_, _ = nilSet.QueryAll(nilCtx, "a.go", attr.SubjectFile)
		},
		func() {
			var nilCtx context.Context
			var nilProbe attr.SubmoduleHEADProbeFunc
			_, _ = nilProbe.HasSubmoduleHEAD(nilCtx, "sub")
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic on nil context")
				}
			}()
			fn()
		}()
	}

	// Nil SubmoduleHEADProbeFunc returns (false, nil) on live ctx and ctx.Err() on cancelled ctx.
	var nilProbe attr.SubmoduleHEADProbeFunc
	if has, err := nilProbe.HasSubmoduleHEAD(ctx, "sub"); err != nil || has {
		t.Fatalf("nil SubmoduleHEADProbeFunc = (%v, %v), want (false, nil)", has, err)
	}
	if _, err := nilProbe.HasSubmoduleHEAD(cancelCtx, "sub"); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil SubmoduleHEADProbeFunc(canceled) = %v, want context.Canceled", err)
	}

	// Query precedence (REQ-worktree-rules-query-precedence):
	// 1. Outside root path BEFORE invalid name and BEFORE cancelled ctx and BEFORE source access!
	var sourceReads atomic.Int32
	boomSource := attr.NewSource(attr.SourceLocal, "info/attributes", func(context.Context) (attr.SourceData, error) {
		sourceReads.Add(1)
		return attr.SourceData{}, errors.New("unexpected source read")
	})
	localSlice := []attr.Source{boomSource}
	set, err := attr.NewRuleSet(ctx, attr.Options{LocalSources: localSlice})
	if err != nil {
		t.Fatalf("NewRuleSet: %v", err)
	}
	// Mutate caller slice after NewRuleSet to prove REQ-worktree-rules-value-stable.
	localSlice[0] = attr.NewBytesSource(attr.SourceLocal, "mutated", []byte("* text\n"))

	for _, badPath := range []string{"", "/abs", "trailing/", "a//b", ".", "..", "a/./b", "a/../b", "a\x00b"} {
		if _, err := set.Query(cancelCtx, badPath, attr.SubjectKind(99), []string{"-bad"}); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("Query(%q) = %v, want worktree.ErrOutsideRoot", badPath, err)
		}
		if _, err := set.QueryAll(cancelCtx, badPath, attr.SubjectKind(99)); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("QueryAll(%q) = %v, want worktree.ErrOutsideRoot", badPath, err)
		}
	}

	// 2. Invalid requested attribute name BEFORE invalid SubjectKind, cancelled ctx, and source access!
	_, err = set.Query(cancelCtx, "src/main.go", attr.SubjectKind(99), []string{"text", "-invalid"})
	var invErr *attr.InvalidNameError
	if !errors.Is(err, attr.ErrInvalidName) || !errors.As(err, &invErr) || invErr.Name != "-invalid" {
		t.Fatalf("Query(invalid name) = %v, want InvalidNameError{\"-invalid\"}", err)
	}

	// 3. Invalid SubjectKind rejected with ErrUnavailable.
	if _, err := set.Query(ctx, "src/main.go", attr.SubjectKind(99), []string{"text"}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Query(invalid SubjectKind) = %v, want ErrUnavailable", err)
	}
	if _, err := set.QueryAll(ctx, "src/main.go", attr.SubjectKind(99)); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("QueryAll(invalid SubjectKind) = %v, want ErrUnavailable", err)
	}

	// Custom attr.Source returning an unset/invalid SourceKind fails with ErrUnavailable.
	badKindSet, err := attr.NewRuleSet(ctx, attr.Options{
		LocalSources: []attr.Source{customKindSource{kind: 0, name: "custom-unset"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badKindSet.Query(ctx, "src/main.go", attr.SubjectFile, []string{"text"}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Query(custom unset SourceKind) = %v, want ErrUnavailable", err)
	}

	// 4. Already-raised cancellation BEFORE invalid SubjectKind and source access!
	if _, err := set.Query(cancelCtx, "src/main.go", attr.SubjectKind(99), []string{"text"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Query(canceled, invalid SubjectKind) = %v, want context.Canceled", err)
	}
	if _, err := set.QueryAll(cancelCtx, "src/main.go", attr.SubjectKind(99)); !errors.Is(err, context.Canceled) {
		t.Fatalf("QueryAll(canceled, invalid SubjectKind) = %v, want context.Canceled", err)
	}
	if sourceReads.Load() != 0 {
		t.Fatalf("sourceReads = %d before live query, want 0", sourceReads.Load())
	}

	// 5. Source read failure wraps in *UnavailableError with Path, Attr, Source, and Err (REQ-worktree-rules-attr-unavailable).
	_, err = set.Query(ctx, "src/main.go", attr.SubjectFile, []string{"text"})
	var unavail *attr.UnavailableError
	if !errors.Is(err, attr.ErrUnavailable) || !errors.As(err, &unavail) ||
		unavail.Path != "src/main.go" || unavail.Attr != "text" || unavail.Source != "info/attributes" || unavail.Err == nil {
		t.Fatalf("Query(failing source) = %#v", err)
	}

	// Nil *Set fails cleanly with ErrUnavailable after path/name/cancel validation.
	var nilSet *attr.RuleSet
	if _, err := nilSet.CheckAttrs(ctx, "src/main.go", []string{"text"}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("nilSet.CheckAttrs = %v, want ErrUnavailable", err)
	}
	if _, err := nilSet.QueryAll(ctx, "src/main.go", attr.SubjectFile); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("nilSet.QueryAll = %v, want ErrUnavailable", err)
	}
}

func TestPrecedenceStackPatternsSubjectKindsAndCaseFold(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-tree-files",
		"REQ-worktree-rules-local-files",
		"REQ-worktree-rules-external-base",
		"REQ-worktree-rules-directory-pattern",
		"REQ-worktree-rules-basename",
		"REQ-worktree-rules-anchored",
		"REQ-worktree-rules-prefix-match",
		"REQ-worktree-rules-case",
		"REQ-worktree-rules-attr-order",
		"REQ-worktree-rules-attr-unspecified",
		"REQ-worktree-rules-attr-no-inheritance",
		"REQ-worktree-rules-attr-default",
		"REQ-worktree-rules-attr-origin",
		"REQ-worktree-rules-subject-kind",
		"REQ-worktree-rules-live-query",
	)

	ctx := context.Background()

	// Build a full 5-tier stack:
	// System[0..1] < User[0..1] < Root .gitattributes < a/.gitattributes < a/b/.gitattributes < Local[0..1]
	readRulePaths := make(map[string]int)
	treeMap := map[string]string{
		".gitattributes": strings.Join([]string{
			"* tier=root root_only=1 blocked=from_root",
			"/only_root anchored_root=1",
			"dir_only/ export-ignore",
			"di**/leaf.txt prefix_keep=matched",
			"a/b/item.txt order_check=first order_check=second",
		}, "\n"),
		"a/.gitattributes": strings.Join([]string{
			"* tier=dir_a dir_a_only=1",
			"/b/item.txt rel_anchored=dir_a",
		}, "\n"),
		"a/b/.gitattributes": strings.Join([]string{
			"* tier=dir_ab !blocked",
			"# inside a/b/.gitattributes: should NOT be read when querying directory subject \"a/b\"!",
			"b self_dir_read=wrong",
		}, "\n"),
	}
	recordingTree := attr.TreeSourceFunc(func(_ context.Context, rel string) (attr.TreeResult, error) {
		readRulePaths[rel]++
		raw, ok := treeMap[rel]
		if !ok {
			return attr.TreeResult{Available: false}, nil
		}
		return attr.TreeResult{Available: true, Data: []byte(raw)}, nil
	})

	set, err := attr.NewRuleSet(ctx, attr.Options{
		Tree: recordingTree,
		SystemSources: []attr.Source{
			attr.NewBytesSource(attr.SourceSystem, "etc/1", []byte("* tier=sys1 sys_win=1 sys_only=yes\n")),
			attr.NewBytesSource(attr.SourceSystem, "etc/2", []byte("* tier=sys2 sys_win=2\n")),
		},
		UserSources: []attr.Source{
			attr.NewBytesSource(attr.SourceUser, "xdg/1", []byte("* tier=usr1 usr_win=1\n")),
			attr.NewBytesSource(attr.SourceUser, "xdg/2", []byte("* tier=usr2 usr_win=2\n")),
		},
		LocalSources: []attr.Source{
			attr.NewBytesSource(attr.SourceLocal, "info/1", []byte("local_target tier=loc1\n")),
			attr.NewBytesSource(attr.SourceLocal, "info/2", []byte("local_target tier=loc2\n")),
		},
	})
	if err != nil {
		t.Fatalf("NewRuleSet: %v", err)
	}

	// 1. Query "a/b/item.txt":
	// - tier decided by a/b/.gitattributes ("dir_ab")
	// - blocked decided as UnspecifiedState() by `!blocked` in a/b/.gitattributes (blocking root's `blocked=from_root`!)
	//   while STILL carrying its deciding `!blocked` Origin!
	// - unknown_attr answers UnspecifiedState() with ZERO Origin!
	// - order_check decided by the LAST assignment on the matching line ("second")
	// - sys_win="2", usr_win="2", sys_only="yes", rel_anchored="dir_a"
	qRes, err := set.Query(ctx, "a/b/item.txt", attr.SubjectFile, []string{
		"tier", "blocked", "unknown_attr", "order_check", "sys_win", "usr_win", "sys_only", "rel_anchored",
	})
	if err != nil {
		t.Fatalf("Query(a/b/item.txt): %v", err)
	}
	ansByName := make(map[string]attr.Answer, len(qRes.Answers))
	for _, a := range qRes.Answers {
		ansByName[a.Name] = a
	}
	if ansByName["tier"].State != attr.ValueState("dir_ab") ||
		ansByName["tier"].Origin.Kind != attr.SourceTree ||
		ansByName["tier"].Origin.Source != "a/b/.gitattributes" {
		t.Fatalf("tier answer = %+v", ansByName["tier"])
	}
	if ansByName["blocked"].State != attr.UnspecifiedState() ||
		ansByName["blocked"].Origin.IsZero() ||
		ansByName["blocked"].Origin.Source != "a/b/.gitattributes" {
		t.Fatalf("!blocked must answer UnspecifiedState with deciding origin: %+v", ansByName["blocked"])
	}
	if ansByName["unknown_attr"].State != attr.UnspecifiedState() || !ansByName["unknown_attr"].Origin.IsZero() {
		t.Fatalf("undecided unknown_attr must have zero Origin: %+v", ansByName["unknown_attr"])
	}
	if ansByName["order_check"].State != attr.ValueState("second") {
		t.Fatalf("same-line rightmost assignment must win: %+v", ansByName["order_check"])
	}
	if ansByName["sys_win"].State != attr.ValueState("2") ||
		ansByName["usr_win"].State != attr.ValueState("2") ||
		ansByName["sys_only"].State != attr.ValueState("yes") ||
		ansByName["rel_anchored"].State != attr.ValueState("dir_a") {
		t.Fatalf("multi-source answers = %+v", ansByName)
	}

	// LocalSources outrank all in-tree .gitattributes!
	locRes, err := set.Query(ctx, "a/b/local_target", attr.SubjectFile, []string{"tier"})
	if err != nil || locRes.Answers[0].State != attr.ValueState("loc2") || locRes.Answers[0].Origin.Kind != attr.SourceLocal {
		t.Fatalf("local override = (%+v, %v)", locRes, err)
	}

	// 2. Directory patterns, non-inheritance to descendants, and directory subject queries:
	// - "dir_only" as SubjectDirectory matches `dir_only/ export-ignore`
	// - "dir_only" as SubjectFile does NOT match `dir_only/`
	// - "dir_only/child.txt" does NOT inherit `export-ignore` (`REQ-worktree-rules-attr-no-inheritance`)!
	dirMatch, err := set.Query(ctx, "dir_only", attr.SubjectDirectory, []string{"export-ignore"})
	if err != nil || dirMatch.Answers[0].State != attr.SetState() {
		t.Fatalf("SubjectDirectory on dir_only = (%+v, %v)", dirMatch, err)
	}
	fileNonMatch, err := set.Query(ctx, "dir_only", attr.SubjectFile, []string{"export-ignore"})
	if err != nil || fileNonMatch.Answers[0].State != attr.UnspecifiedState() {
		t.Fatalf("SubjectFile on dir_only = (%+v, %v)", fileNonMatch, err)
	}
	childNonInherit, err := set.Query(ctx, "dir_only/child.txt", attr.SubjectFile, []string{"export-ignore"})
	if err != nil || childNonInherit.Answers[0].State != attr.UnspecifiedState() {
		t.Fatalf("descendant must not inherit directory attribute: (%+v, %v)", childNonInherit, err)
	}

	// Querying directory subject "a/b" reads ONLY "" and "a/.gitattributes", NEVER "a/b/.gitattributes"!
	clear(readRulePaths)
	abDirRes, err := set.Query(ctx, "a/b", attr.SubjectDirectory, []string{"tier", "self_dir_read"})
	if err != nil {
		t.Fatalf("Query(a/b, SubjectDirectory): %v", err)
	}
	if readRulePaths["a/b/.gitattributes"] != 0 {
		t.Fatalf("SubjectDirectory query on a/b must NOT read a/b/.gitattributes; reads=%v", readRulePaths)
	}
	if abDirRes.Answers[0].State != attr.ValueState("dir_a") || abDirRes.Answers[1].State != attr.UnspecifiedState() {
		t.Fatalf("Query(a/b, SubjectDirectory) = %+v", abDirRes.Answers)
	}

	// 3. Anchored root pattern `/only_root` matches `only_root`, not `sub/only_root`.
	// Prefix-retained glob `di**/leaf.txt` does NOT treat `**` as component-boundary wildcard (`dir/sub/leaf.txt` does NOT match, `dix/leaf.txt` DOES match)!
	if st, err := attr.Check(ctx, set, "only_root", "anchored_root"); err != nil || st[0] != attr.ValueState("1") {
		t.Fatalf("only_root = (%v, %v)", st, err)
	}
	if st, err := attr.Check(ctx, set, "sub/only_root", "anchored_root"); err != nil || st[0] != attr.UnspecifiedState() {
		t.Fatalf("sub/only_root = (%v, %v)", st, err)
	}
	if st, err := attr.Check(ctx, set, "dix/leaf.txt", "prefix_keep"); err != nil || st[0] != attr.ValueState("matched") {
		t.Fatalf("dix/leaf.txt against di**/leaf.txt = (%v, %v)", st, err)
	}
	if st, err := attr.Check(ctx, set, "dir/sub/leaf.txt", "prefix_keep"); err != nil || st[0] != attr.UnspecifiedState() {
		t.Fatalf("dir/sub/leaf.txt against di**/leaf.txt = (%v, %v), want UnspecifiedState", st, err)
	}

	// 4. CaseFold folds path & base prefix matching while keeping attribute names & values case-sensitive!
	icaseSet, err := attr.NewRuleSet(ctx, attr.Options{
		CaseFold: true,
		Tree: attr.BytesTreeSource(map[string]attr.ByteTreeEntry{
			".gitattributes":     {Data: []byte("*.TXT MixedAttr=MixedVal\n")},
			"src/.gitattributes": {Data: []byte("Main.GO go_attr=GoVal\n")},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	icaseRes, err := icaseSet.Query(ctx, "src/main.go", attr.SubjectFile, []string{"go_attr", "GO_ATTR"})
	if err != nil {
		t.Fatal(err)
	}
	if icaseRes.Answers[0].State != attr.ValueState("GoVal") || icaseRes.Answers[1].State != attr.UnspecifiedState() {
		t.Fatalf("CaseFold must preserve attribute name & value case: %+v", icaseRes.Answers)
	}
	txtRes, err := attr.Check(ctx, icaseSet, "dir/readme.txt", "MixedAttr", "mixedattr")
	if err != nil || txtRes[0] != attr.ValueState("MixedVal") || txtRes[1] != attr.UnspecifiedState() {
		t.Fatalf("CaseFold basename match = (%+v, %v)", txtRes, err)
	}
}

func TestMacrosBuiltinBinaryOriginChainsCyclesAndDeepStack(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-macro-definition",
		"REQ-worktree-rules-macro-scope",
		"REQ-worktree-rules-macro-precedence",
		"REQ-worktree-rules-binary",
		"REQ-worktree-rules-macro-expansion",
		"REQ-worktree-rules-attr-origin",
		"REQ-worktree-rules-attr-all",
		"REQ-worktree-rules-finite",
	)

	ctx := context.Background()

	// 1. Built-in `binary`, right-to-left LIFO expansion (`binary text` vs `text binary`),
	// forward macro definition (defined AFTER invocation line), higher-precedence macro
	// override, non-expanding `-macro` / `!macro` / `macro=val`, multi-hop MacroChain,
	// and cyclic macros (`[attr]cyc_a cyc_b` / `[attr]cyc_b cyc_a`)!
	rootAttrs := strings.Join([]string{
		"invoked_before_def fwd",
		"[attr]fwd from_fwd=root_v1 binary",
		"*.bin binary",
		"bin_then_text binary text",
		"text_then_bin text binary",
		"neg_macro -fwd",
		"unspec_macro !fwd",
		"val_macro fwd=custom",
		"[attr]cyc_a cyc_b leaf_a=1",
		"[attr]cyc_b cyc_a leaf_b=2",
		"cycle_file cyc_a",
	}, "\n")
	localOverride := "[attr]fwd from_fwd=local_v2 binary\n"

	set, err := attr.NewRuleSet(ctx, attr.Options{
		Tree: attr.BytesTreeSource(map[string]attr.ByteTreeEntry{
			".gitattributes":     {Data: []byte(rootAttrs)},
			"sub/.gitattributes": {Data: []byte("[attr]fwd disallowed=1\n*.sub fwd\n")},
		}),
		LocalSources: []attr.Source{
			attr.NewBytesSource(attr.SourceLocal, "info/attributes", []byte(localOverride)),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Check built-in `binary` via QueryAll on "img.bin".
	binAll, err := set.QueryAll(ctx, "img.bin", attr.SubjectFile)
	if err != nil {
		t.Fatal(err)
	}
	wantBinAll := map[string]attr.State{
		"binary": attr.SetState(),
		"diff":   attr.UnsetState(),
		"merge":  attr.UnsetState(),
		"text":   attr.UnsetState(),
	}
	if len(binAll.Answers) != 4 {
		t.Fatalf("QueryAll(img.bin) = %+v, want 4 answers", binAll.Answers)
	}
	for _, ans := range binAll.Answers {
		if wantBinAll[ans.Name] != ans.State {
			t.Fatalf("QueryAll(img.bin)[%s] = %v, want %v", ans.Name, ans.State, wantBinAll[ans.Name])
		}
	}

	// Right-to-left LIFO:
	// - "bin_then_text": `text` (rightmost) is decided as Set BEFORE `binary` expands `-text`!
	// - "text_then_bin": `binary` (rightmost) expands `-text` IMMEDIATELY before visiting `text` on left!
	btStates, err := attr.Check(ctx, set, "bin_then_text", "binary", "text", "diff")
	if err != nil || btStates[0] != attr.SetState() || btStates[1] != attr.SetState() || btStates[2] != attr.UnsetState() {
		t.Fatalf("bin_then_text = (%+v, %v), want [set, set, unset]", btStates, err)
	}
	tbStates, err := attr.Check(ctx, set, "text_then_bin", "binary", "text", "diff")
	if err != nil || tbStates[0] != attr.SetState() || tbStates[1] != attr.UnsetState() || tbStates[2] != attr.UnsetState() {
		t.Fatalf("text_then_bin = (%+v, %v), want [set, unset, unset]", tbStates, err)
	}

	// Forward-referenced macro overridden by info/attributes, with 2-hop MacroChain (`fwd` -> `binary` -> `-diff`)!
	fwdRes, err := set.Query(ctx, "invoked_before_def", attr.SubjectFile, []string{"from_fwd", "diff"})
	if err != nil {
		t.Fatal(err)
	}
	if fwdRes.Answers[0].State != attr.ValueState("local_v2") {
		t.Fatalf("from_fwd = %+v, want local_v2", fwdRes.Answers[0])
	}
	diffAns := fwdRes.Answers[1]
	if diffAns.State != attr.UnsetState() ||
		diffAns.Origin.Kind != attr.SourceTree ||
		diffAns.Origin.Source != ".gitattributes" ||
		diffAns.Origin.Line != 1 ||
		diffAns.Origin.Pattern != "invoked_before_def" ||
		len(diffAns.Origin.MacroChain) != 2 {
		t.Fatalf("2-hop macro origin for diff = %+v", diffAns)
	}
	if diffAns.Origin.MacroChain[0] != (attr.MacroStep{
		Name:       "fwd",
		Invocation: attr.SimpleOrigin{Kind: attr.SourceTree, Source: ".gitattributes", Line: 1, Pattern: "invoked_before_def"},
		Definition: attr.SimpleOrigin{Kind: attr.SourceLocal, Source: "info/attributes", Line: 1, Pattern: "[attr]fwd"},
	}) {
		t.Fatalf("MacroChain[0] = %+v", diffAns.Origin.MacroChain[0])
	}
	if diffAns.Origin.MacroChain[1] != (attr.MacroStep{
		Name:       "binary",
		Invocation: attr.SimpleOrigin{Kind: attr.SourceLocal, Source: "info/attributes", Line: 1, Pattern: "[attr]fwd"},
		Definition: attr.SimpleOrigin{Kind: attr.SourceBuiltin, Source: "[builtin]", Line: 1, Pattern: "[attr]binary"},
	}) {
		t.Fatalf("MacroChain[1] = %+v", diffAns.Origin.MacroChain[1])
	}

	// Subdirectory `[attr]fwd` emits DiagMacroDisallowed while `*.sub fwd` still expands active `fwd`!
	subRes, err := set.Query(ctx, "sub/x.sub", attr.SubjectFile, []string{"from_fwd"})
	if err != nil || subRes.Answers[0].State != attr.ValueState("local_v2") {
		t.Fatalf("sub/x.sub = (%+v, %v)", subRes, err)
	}
	if len(subRes.Diagnostics) != 1 || subRes.Diagnostics[0].Kind != attr.DiagMacroDisallowed || subRes.Diagnostics[0].Source != "sub/.gitattributes" {
		t.Fatalf("sub/x.sub diagnostics = %+v", subRes.Diagnostics)
	}

	// `-fwd`, `!fwd`, and `fwd=custom` do NOT expand `from_fwd` or `binary`.
	for _, p := range []string{"neg_macro", "unspec_macro", "val_macro"} {
		sts, cErr := attr.Check(ctx, set, p, "from_fwd", "diff")
		if cErr != nil || sts[0] != attr.UnspecifiedState() || sts[1] != attr.UnspecifiedState() {
			t.Fatalf("%s unexpectedly expanded macro: (%+v, %v)", p, sts, cErr)
		}
	}
	// `!fwd` is excluded from QueryAll because its state is UnspecifiedState.
	unspecAll, err := set.QueryAll(ctx, "unspec_macro", attr.SubjectFile)
	if err != nil || len(unspecAll.Answers) != 0 {
		t.Fatalf("QueryAll(unspec_macro) = (%+v, %v), want empty", unspecAll.Answers, err)
	}

	// Cyclic macros terminate cleanly and resolve all reachable attributes.
	cycAll, err := set.QueryAll(ctx, "cycle_file", attr.SubjectFile)
	if err != nil || len(cycAll.Answers) != 4 {
		t.Fatalf("QueryAll(cycle_file) = (%+v, %v), want 4 answers (cyc_a, cyc_b, leaf_a, leaf_b)", cycAll.Answers, err)
	}

	// Empty `[attr]binary` definition overrides built-in `[attr]binary -diff -merge -text`!
	emptyBinSet, err := attr.NewRuleSet(ctx, attr.Options{
		Tree: attr.BytesTreeSource(map[string]attr.ByteTreeEntry{
			".gitattributes": {Data: []byte("[attr]binary\n*.dat binary\n")},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ebStates, err := attr.Check(ctx, emptyBinSet, "x.dat", "binary", "diff", "merge", "text")
	if err != nil || ebStates[0] != attr.SetState() || ebStates[1] != attr.UnspecifiedState() || ebStates[2] != attr.UnspecifiedState() || ebStates[3] != attr.UnspecifiedState() {
		t.Fatalf("empty [attr]binary override = (%+v, %v)", ebStates, err)
	}

	// 2. 3,000-deep macro chain (`[attr]a0 a1` ... `[attr]a3000 -text`) executes on heap without stack overflow!
	const chainDepth = 3000
	var sb strings.Builder
	for i := 0; i < chainDepth; i++ {
		_, _ = fmt.Fprintf(&sb, "[attr]a%d a%d\n", i, i+1)
	}
	_, _ = fmt.Fprintf(&sb, "[attr]a%d -text\nfile a0\n", chainDepth)

	deepSet, err := attr.NewRuleSet(ctx, attr.Options{
		Tree: attr.BytesTreeSource(map[string]attr.ByteTreeEntry{
			".gitattributes": {Data: []byte(sb.String())},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	deepAll, err := deepSet.QueryAll(ctx, "file", attr.SubjectFile)
	if err != nil {
		t.Fatal(err)
	}
	// Expect a0..a3000 (3001 set macros) + text (unset) = 3002 answers, sorted ascending by Name!
	if len(deepAll.Answers) != chainDepth+2 {
		t.Fatalf("3000-deep QueryAll count = %d, want %d", len(deepAll.Answers), chainDepth+2)
	}
	if !slices.IsSortedFunc(deepAll.Answers, func(a, b attr.Answer) int { return cmp.Compare(a.Name, b.Name) }) {
		t.Fatal("QueryAll answers must be sorted ascending by Name")
	}
	deepText, err := deepSet.Query(ctx, "file", attr.SubjectFile, []string{"text"})
	if err != nil || deepText.Answers[0].State != attr.UnsetState() || len(deepText.Answers[0].Origin.MacroChain) != chainDepth+1 {
		t.Fatalf("3000-deep text answer = (state=%v, chainLen=%d, err=%v)",
			deepText.Answers[0].State, len(deepText.Answers[0].Origin.MacroChain), err)
	}
}

func TestCachingDiagnosticsAndLiveReplacement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-lazy",
		"REQ-worktree-rules-fresh-files",
		"REQ-worktree-rules-diagnostics",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	ws := mustWorkspace(t, object.SHA1, nil, store)

	if err := ws.WriteFile(ctx, ".gitattributes", strings.NewReader("!neg_skip text\n*.go eol=lf\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	var treeReads atomic.Int32
	countingTree := attr.TreeSourceFunc(func(ctx context.Context, rel string) (attr.TreeResult, error) {
		treeReads.Add(1)
		return attr.WorkspaceTreeSource(ws).ReadAttrFile(ctx, rel)
	})

	var localDynReads atomic.Int32
	countingLocal := attr.NewSource(attr.SourceLocal, "info/attributes", func(context.Context) (attr.SourceData, error) {
		localDynReads.Add(1)
		return attr.SourceData{Present: true, Data: []byte("*.local loc=1\n")}, nil
	})

	// 1. Cached Set populates lock-free during cold I/O (preserving re-entrant callback safety) and performs
	// zero additional source reads once warm while returning identical Answers, Origins, and Diagnostics.
	cachedSet, err := attr.NewRuleSet(ctx, attr.Options{
		Tree:         countingTree,
		LocalSources: []attr.Source{countingLocal},
		CacheSources: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if localDynReads.Load() != 0 || treeReads.Load() != 0 {
		t.Fatalf("NewRuleSet eagerly read sources before first query: localDyn=%d tree=%d",
			localDynReads.Load(), treeReads.Load())
	}

	const workers = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, qErr := cachedSet.Query(ctx, "main.go", attr.SubjectFile, []string{"eol"})
			if qErr != nil {
				errs <- qErr
				return
			}
			if res.Answers[0].State != attr.ValueState("lf") || len(res.Diagnostics) != 1 || res.Diagnostics[0].Kind != attr.DiagNegativePattern {
				errs <- fmt.Errorf("unexpected cached result: %+v", res)
				return
			}
			// Mutate returned Diagnostics slice to ensure cached copy is isolated.
			res.Diagnostics[0].Detail = "mutated-by-caller"
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for gErr := range errs {
		t.Fatal(gErr)
	}

	coldLocalReads := localDynReads.Load()
	coldTreeReads := treeReads.Load()
	if coldLocalReads < 1 || coldLocalReads > workers {
		t.Fatalf("cold cached dynamic LocalSources read count = %d, want in [1, %d]", coldLocalReads, workers)
	}
	if coldTreeReads < 1 || coldTreeReads > workers {
		t.Fatalf("cold cached Tree read count = %d, want in [1, %d]", coldTreeReads, workers)
	}

	// Replace .gitattributes in Workspace:
	// - cachedSet keeps cached snapshot + original Diagnostics with zero additional source reads
	// - liveSet (CacheSources: false) immediately observes updated file!
	if err := ws.WriteFile(ctx, ".gitattributes", strings.NewReader("*.go eol=crlf\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	for range workers {
		afterCached, qErr := cachedSet.Query(ctx, "main.go", attr.SubjectFile, []string{"eol"})
		if qErr != nil || afterCached.Answers[0].State != attr.ValueState("lf") ||
			len(afterCached.Diagnostics) != 1 || afterCached.Diagnostics[0].Detail == "mutated-by-caller" {
			t.Fatalf("cachedSet after mutation = (%+v, %v)", afterCached, qErr)
		}
	}

	if localDynReads.Load() != coldLocalReads {
		t.Fatalf("warm cached dynamic LocalSources read count = %d, want unchanged %d", localDynReads.Load(), coldLocalReads)
	}
	if treeReads.Load() != coldTreeReads {
		t.Fatalf("warm cached Tree read count = %d, want unchanged %d", treeReads.Load(), coldTreeReads)
	}

	liveSet, err := attr.NewRuleSet(ctx, attr.Options{
		Tree:         attr.WorkspaceTreeSource(ws),
		CacheSources: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := liveSet.Query(ctx, "main.go", attr.SubjectFile, []string{"eol"})
	if err != nil || res1.Answers[0].State != attr.ValueState("crlf") || len(res1.Diagnostics) != 0 {
		t.Fatalf("liveSet initial query = (%+v, %v)", res1, err)
	}
	if err := ws.WriteFile(ctx, ".gitattributes", strings.NewReader("*.go eol=lf\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	res2, err := liveSet.Query(ctx, "main.go", attr.SubjectFile, []string{"eol"})
	if err != nil || res2.Answers[0].State != attr.ValueState("lf") {
		t.Fatalf("liveSet after file replacement = (%+v, %v), want eol=lf", res2, err)
	}
}

func TestBuiltinObjectModeWorkingTreeAndIndex(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-objectmode",
		"REQ-worktree-rules-objectmode-directory",
		"REQ-worktree-rules-attr-all",
		"REQ-worktree-rules-attr-unavailable",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	ws := mustWorkspace(t, object.SHA1, nil, store)

	if err := ws.WriteFile(ctx, "reg.txt", strings.NewReader("a"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "exec.bin", strings.NewReader("b"), worktree.WriteOptions{Executable: true}); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "sym", "reg.txt", true); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "plain_dir"); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "indexed_sub"); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "indexed_regular_now_dir"); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "unindexed_sub_with_head"); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "unindexed_sub_no_head"); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "escape", "../outside", true); err != nil {
		t.Fatal(err)
	}

	b := mustBlob(t, store, "*.txt from_tree_source=yes\n")
	attrTree := mustTree(t, store, treeEntrySpec{Name: ".gitattributes", Mode: object.ModeRegular, Object: b})
	subCommitID := mustHexID(t, object.SHA1, 'a')
	sparseTree := mustTree(t, store, treeEntrySpec{Name: "f", Mode: object.ModeRegular, Object: b})

	idx := mustIndex(t, object.SHA1,
		index.Entry{Path: "reg.txt", Stage: index.StageMerged, Mode: object.ModeRegular, ID: b.ID()},
		index.Entry{Path: "exec.bin", Stage: index.StageMerged, Mode: object.ModeExecutable, ID: b.ID()},
		index.Entry{Path: "sym", Stage: index.StageMerged, Mode: object.ModeSymlink, ID: b.ID()},
		index.Entry{Path: "indexed_sub", Stage: index.StageMerged, Mode: object.ModeGitlink, ID: subCommitID},
		index.Entry{Path: "indexed_regular_now_dir", Stage: index.StageMerged, Mode: object.ModeRegular, ID: b.ID()},
		index.Entry{Path: "sparse_only/", Stage: index.StageMerged, Mode: object.ModeDir, ID: sparseTree.ID(), Flags: index.Flags{SkipWorktree: true}},
	)

	hookWS := &hookWorkspace{
		Workspace: ws,
		lstatHook: func(_ context.Context, path string) (worktree.WorkspaceEntry, error, bool) {
			if path == "fifo" {
				return worktree.WorkspaceEntry{Name: "fifo", Path: path, Kind: worktree.KindOther}, nil, true
			}
			return worktree.WorkspaceEntry{}, nil, false
		},
	}

	// 1. ModeWorkingTree: uses Workspace + Index + SubmoduleProbe regardless of selected Tree (ObjectTreeSource)!
	wtSet, err := attr.NewRuleSet(ctx, attr.Options{
		Tree:          attr.ObjectTreeSource(attrTree, store),
		ModeDirection: attr.ModeWorkingTree,
		Workspace:     hookWS,
		Index:         index.NewReader(idx),
		SubmoduleProbe: attr.SubmoduleHEADProbeFunc(func(_ context.Context, path string) (bool, error) {
			if path == "indexed_regular_now_dir" {
				return true, errors.New("SubmoduleProbe must NOT be called when path is already in stage-0 index")
			}
			return path == "unindexed_sub_with_head", nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	wtCases := []struct {
		path string
		want string
	}{
		{"reg.txt", "100644"},
		{"exec.bin", "100755"},
		{"sym", "120000"},
		{"plain_dir", "040000"},
		{"indexed_sub", "160000"},
		{"indexed_regular_now_dir", "040000"},
		{"unindexed_sub_with_head", "160000"},
		{"unindexed_sub_no_head", "040000"},
	}
	for _, tc := range wtCases {
		res, qErr := wtSet.Query(ctx, tc.path, attr.SubjectFile, []string{"builtin_objectmode", "from_tree_source", "builtin_unknown"})
		if qErr != nil {
			t.Fatalf("Query(%s) error: %v", tc.path, qErr)
		}
		if res.Answers[0].State != attr.ValueState(tc.want) || !res.Answers[0].Origin.IsZero() {
			t.Fatalf("Query(%s) builtin_objectmode = %+v, want %s with zero Origin", tc.path, res.Answers[0], tc.want)
		}
		if res.Answers[2].State != attr.UnspecifiedState() {
			t.Fatalf("Query(%s) builtin_unknown = %+v, want UnspecifiedState", tc.path, res.Answers[2])
		}
	}

	// QueryAll never includes builtin_objectmode!
	allReg, err := wtSet.QueryAll(ctx, "reg.txt", attr.SubjectFile)
	if err != nil || len(allReg.Answers) != 1 || allReg.Answers[0].Name != "from_tree_source" {
		t.Fatalf("QueryAll(reg.txt) = (%+v, %v), want only from_tree_source", allReg.Answers, err)
	}

	// Absent file in ModeWorkingTree fails with ErrUnavailable; leading escaping symlink fails with ErrOutsideRoot; KindOther fails with ErrUnavailable; nil Workspace fails with ErrUnavailable.
	if _, err := wtSet.Query(ctx, "missing.txt", attr.SubjectFile, []string{"builtin_objectmode"}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("absent ModeWorkingTree = %v, want ErrUnavailable", err)
	}
	if _, err := wtSet.Query(ctx, "escape/child", attr.SubjectFile, []string{"builtin_objectmode"}); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("escaping symlink ModeWorkingTree = %v, want worktree.ErrOutsideRoot", err)
	}
	if _, err := wtSet.Query(ctx, "fifo", attr.SubjectFile, []string{"builtin_objectmode"}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("KindOther ModeWorkingTree = %v, want ErrUnavailable", err)
	}
	noWSSet, err := attr.NewRuleSet(ctx, attr.Options{ModeDirection: attr.ModeWorkingTree})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noWSSet.Query(ctx, "reg.txt", attr.SubjectFile, []string{"builtin_objectmode"}); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("nil Workspace ModeWorkingTree = %v, want ErrUnavailable", err)
	}

	// 2. ModeIndex: reads stage-0 index entries; absent path or absent index answers UnspecifiedState!
	idxSet, err := attr.NewRuleSet(ctx, attr.Options{
		ModeDirection: attr.ModeIndex,
		Index:         index.NewReader(idx),
	})
	if err != nil {
		t.Fatal(err)
	}
	idxCases := []struct {
		path string
		kind attr.SubjectKind
		want attr.State
	}{
		{"reg.txt", attr.SubjectFile, attr.ValueState("100644")},
		{"exec.bin", attr.SubjectFile, attr.ValueState("100755")},
		{"sym", attr.SubjectFile, attr.ValueState("120000")},
		{"indexed_sub", attr.SubjectFile, attr.ValueState("160000")},
		{"plain_dir", attr.SubjectDirectory, attr.UnspecifiedState()},
		{"absent.txt", attr.SubjectFile, attr.UnspecifiedState()},
		{"sparse_only", attr.SubjectDirectory, attr.ValueState("040000")},
		{"sparse_only", attr.SubjectFile, attr.UnspecifiedState()},
	}
	for _, tc := range idxCases {
		res, qErr := idxSet.Query(ctx, tc.path, tc.kind, []string{"builtin_objectmode"})
		if qErr != nil || res.Answers[0].State != tc.want || !res.Answers[0].Origin.IsZero() {
			t.Fatalf("ModeIndex(%q, %v) = (%+v, %v), want %v", tc.path, tc.kind, res, qErr, tc.want)
		}
	}

	absentIdxSet, err := attr.NewRuleSet(ctx, attr.Options{
		ModeDirection: attr.ModeIndex,
		Index:         index.NewReader(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := attr.Check(ctx, absentIdxSet, "reg.txt", "builtin_objectmode"); err != nil || st[0] != attr.UnspecifiedState() {
		t.Fatalf("absent index ModeIndex = (%+v, %v), want UnspecifiedState", st, err)
	}
	noIdxSet, err := attr.NewRuleSet(ctx, attr.Options{ModeDirection: attr.ModeIndex})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attr.Check(ctx, noIdxSet, "reg.txt", "builtin_objectmode"); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("nil Index ModeIndex = %v, want ErrUnavailable", err)
	}
}

func TestRapidSetDifferentialModelAndCacheEquivalence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-attr-order",
		"REQ-worktree-rules-attr-unspecified",
		"REQ-worktree-rules-macro-precedence",
		"REQ-worktree-rules-macro-expansion",
		"REQ-worktree-rules-lazy",
		"REQ-worktree-rules-finite",
	)

	attrNames := []string{"text", "diff", "merge", "eol", "custom"}
	macroNames := []string{"m1", "m2", "binary"}

	type refRule struct {
		isMacro bool
		macro   string
		pat     wildmatch.AttributePattern
		assigns []attr.Assignment
	}

	rapid.Check(t, func(rt *rapid.T) {
		caseFold := rapid.Bool().Draw(rt, "caseFold")

		drawAssign := func(label string) attr.Assignment {
			allNames := append(slices.Clone(attrNames), macroNames...)
			nm := rapid.SampledFrom(allNames).Draw(rt, label+"_name")
			mode := rapid.IntRange(0, 3).Draw(rt, label+"_mode")
			switch mode {
			case 0:
				return attr.Assignment{Name: nm, State: attr.SetState()}
			case 1:
				return attr.Assignment{Name: nm, State: attr.UnsetState()}
			case 2:
				return attr.Assignment{Name: nm, State: attr.UnspecifiedState()}
			default:
				v := rapid.SampledFrom([]string{"lf", "crlf", "v1", ""}).Draw(rt, label+"_val")
				return attr.Assignment{Name: nm, State: attr.ValueState(v)}
			}
		}

		formatAssign := func(a attr.Assignment) string {
			switch a.State.Mode() {
			case attr.Set:
				return a.Name
			case attr.Unset:
				return "-" + a.Name
			case attr.Unspecified:
				return "!" + a.Name
			default:
				return a.Name + "=" + a.State.Value()
			}
		}

		drawSourceText := func(label, base string, allowMacros bool) (string, []refRule) {
			nLines := rapid.IntRange(0, 4).Draw(rt, label+"_lines")
			var sb strings.Builder
			var rules []refRule
			for i := range nLines {
				isMac := allowMacros && rapid.IntRange(0, 3).Draw(rt, fmt.Sprintf("%s_%d_mac", label, i)) == 0
				nAssign := rapid.IntRange(1, 3).Draw(rt, fmt.Sprintf("%s_%d_na", label, i))
				var assigns []attr.Assignment
				var toks []string
				for j := range nAssign {
					a := drawAssign(fmt.Sprintf("%s_%d_%d", label, i, j))
					assigns = append(assigns, a)
					toks = append(toks, formatAssign(a))
				}
				if isMac {
					mn := rapid.SampledFrom(macroNames).Draw(rt, fmt.Sprintf("%s_%d_mname", label, i))
					sb.WriteString("[attr]" + mn + " " + strings.Join(toks, " ") + "\n")
					rules = append(rules, refRule{isMacro: true, macro: mn, assigns: assigns})
				} else {
					pat := rapid.SampledFrom([]string{"*", "*.txt", "*.go", "sub/*", "dir/", "/a/f.txt"}).Draw(rt, fmt.Sprintf("%s_%d_pat", label, i))
					sb.WriteString(pat + " " + strings.Join(toks, " ") + "\n")
					ap, _ := wildmatch.CompileAttributePattern(pat, base, caseFold)
					rules = append(rules, refRule{pat: ap, assigns: assigns})
				}
			}
			return sb.String(), rules
		}

		sysTxt, sysRules := drawSourceText("sys", "", true)
		usrTxt, usrRules := drawSourceText("usr", "", true)
		rootTxt, rootRules := drawSourceText("root", "", true)
		dirATxt, dirARules := drawSourceText("dirA", "a", false)
		locTxt, locRules := drawSourceText("loc", "", true)

		opts := attr.Options{
			CaseFold: caseFold,
			Tree: attr.BytesTreeSource(map[string]attr.ByteTreeEntry{
				".gitattributes":   {Data: []byte(rootTxt)},
				"a/.gitattributes": {Data: []byte(dirATxt)},
			}),
			SystemSources: []attr.Source{attr.NewBytesSource(attr.SourceSystem, "sys", []byte(sysTxt))},
			UserSources:   []attr.Source{attr.NewBytesSource(attr.SourceUser, "usr", []byte(usrTxt))},
			LocalSources:  []attr.Source{attr.NewBytesSource(attr.SourceLocal, "loc", []byte(locTxt))},
		}

		ctx := context.Background()
		uncached, err := attr.NewRuleSet(ctx, opts)
		if err != nil {
			rt.Fatal(err)
		}
		opts.CacheSources = true
		cached, err := attr.NewRuleSet(ctx, opts)
		if err != nil {
			rt.Fatal(err)
		}

		builtinRules := []refRule{{
			isMacro: true,
			macro:   "binary",
			assigns: []attr.Assignment{
				{Name: "diff", State: attr.UnsetState()},
				{Name: "merge", State: attr.UnsetState()},
				{Name: "text", State: attr.UnsetState()},
			},
		}}

		for _, subj := range []struct {
			path  string
			kind  attr.SubjectKind
			inDir bool
		}{
			{"f.txt", attr.SubjectFile, false},
			{"a/f.txt", attr.SubjectFile, true},
			{"a/G.GO", attr.SubjectFile, true},
			{"dir", attr.SubjectDirectory, false},
			{"a", attr.SubjectDirectory, false},
		} {
			// Independent reference model over active stack frames.
			stack := [][]refRule{builtinRules, sysRules, usrRules, rootRules}
			if subj.inDir {
				stack = append(stack, dirARules)
			}
			stack = append(stack, locRules)

			macros := make(map[string][]attr.Assignment)
			for fi := len(stack) - 1; fi >= 0; fi-- {
				for ri := len(stack[fi]) - 1; ri >= 0; ri-- {
					r := stack[fi][ri]
					if r.isMacro {
						if _, ok := macros[r.macro]; !ok {
							macros[r.macro] = r.assigns
						}
					}
				}
			}
			want := make(map[string]attr.State)
			isDir := subj.kind == attr.SubjectDirectory
			for fi := len(stack) - 1; fi >= 0; fi-- {
				for ri := len(stack[fi]) - 1; ri >= 0; ri-- {
					r := stack[fi][ri]
					if r.isMacro || !r.pat.Match(subj.path, isDir) {
						continue
					}
					todo := slices.Clone(r.assigns)
					for len(todo) > 0 {
						item := todo[len(todo)-1]
						todo = todo[:len(todo)-1]
						if _, seen := want[item.Name]; seen {
							continue
						}
						want[item.Name] = item.State
						if item.State.Mode() == attr.Set {
							if exp, ok := macros[item.Name]; ok {
								todo = append(todo, exp...)
							}
						}
					}
				}
			}

			queryNames := append(slices.Clone(attrNames), macroNames...)
			uRes, err := uncached.Query(ctx, subj.path, subj.kind, queryNames)
			if err != nil {
				rt.Fatal(err)
			}
			cRes, err := cached.Query(ctx, subj.path, subj.kind, queryNames)
			if err != nil {
				rt.Fatal(err)
			}

			for i, qn := range queryNames {
				wantSt := want[qn]
				if uRes.Answers[i].State != wantSt {
					rt.Fatalf("uncached %s (%v) attr %s = %v, want %v", subj.path, subj.kind, qn, uRes.Answers[i].State, wantSt)
				}
				if cRes.Answers[i].State != uRes.Answers[i].State ||
					cRes.Answers[i].Origin.Kind != uRes.Answers[i].Origin.Kind ||
					cRes.Answers[i].Origin.Source != uRes.Answers[i].Origin.Source ||
					cRes.Answers[i].Origin.Line != uRes.Answers[i].Origin.Line ||
					!slices.Equal(cRes.Answers[i].Origin.MacroChain, uRes.Answers[i].Origin.MacroChain) {
					rt.Fatalf("cached vs uncached mismatch on %s attr %s: %+v vs %+v", subj.path, qn, cRes.Answers[i], uRes.Answers[i])
				}
			}

			uAll, err := uncached.QueryAll(ctx, subj.path, subj.kind)
			if err != nil {
				rt.Fatal(err)
			}
			cAll, err := cached.QueryAll(ctx, subj.path, subj.kind)
			if err != nil {
				rt.Fatal(err)
			}
			if len(uAll.Answers) != len(cAll.Answers) {
				rt.Fatalf("QueryAll length mismatch: %d vs %d", len(uAll.Answers), len(cAll.Answers))
			}
			for _, ans := range uAll.Answers {
				if ans.State.Mode() == attr.Unspecified || ans.State != want[ans.Name] {
					rt.Fatalf("QueryAll(%s) unexpected answer %+v (want %v)", subj.path, ans, want[ans.Name])
				}
			}

			// Verify short-circuit single-attribute and mixed builtin_* + subset Query / CheckAttrs agree with full evaluation!
			if subj.kind == attr.SubjectFile {
				for i, qn := range queryNames {
					singleQ, err := cached.Query(ctx, subj.path, subj.kind, []string{qn, "builtin_unknown"})
					if err != nil {
						rt.Fatal(err)
					}
					if singleQ.Answers[0].State != uRes.Answers[i].State ||
						singleQ.Answers[0].Origin.Kind != uRes.Answers[i].Origin.Kind ||
						singleQ.Answers[0].Origin.Source != uRes.Answers[i].Origin.Source ||
						singleQ.Answers[0].Origin.Line != uRes.Answers[i].Origin.Line ||
						!slices.Equal(singleQ.Answers[0].Origin.MacroChain, uRes.Answers[i].Origin.MacroChain) ||
						singleQ.Answers[1].State != attr.UnspecifiedState() {
						rt.Fatalf("short-circuit single Query(%s, %s) = %+v, want %+v", subj.path, qn, singleQ.Answers, uRes.Answers[i])
					}
					chkCached, err := cached.CheckAttrs(ctx, subj.path, []string{qn, "builtin_unknown"})
					if err != nil {
						rt.Fatal(err)
					}
					chkUncached, err := uncached.CheckAttrs(ctx, subj.path, []string{qn, "builtin_unknown"})
					if err != nil {
						rt.Fatal(err)
					}
					if chkCached[0] != want[qn] || chkUncached[0] != want[qn] || chkCached[1] != attr.UnspecifiedState() || chkUncached[1] != attr.UnspecifiedState() {
						rt.Fatalf("short-circuit CheckAttrs(%s, %s) = (cached=%v, uncached=%v), want %v", subj.path, qn, chkCached, chkUncached, want[qn])
					}
				}
			}
		}
	})
}

func TestRuleSetUncachedLiveMemoDynamicMetadataDeletionAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rootBuf := []byte("*.txt eol=lf\r\n!bad\n")
	dynSrc := &dynamicAttrSource{
		kind: attr.SourceUser,
		name: "user-v1",
		data: attr.SourceData{
			Present: true,
			Data:    rootBuf,
		},
	}

	var treeMu sync.RWMutex
	treeBuf := []byte("sub/*.txt filter=lfs\r\n")
	treeFiles := map[string]attr.TreeResult{
		".gitattributes": {
			Available: true,
			Data:      treeBuf,
		},
	}
	var treeReads atomic.Int64
	treeSrc := attr.TreeSourceFunc(func(_ context.Context, rel string) (attr.TreeResult, error) {
		treeReads.Add(1)
		treeMu.RLock()
		defer treeMu.RUnlock()
		return treeFiles[rel], nil
	})

	rs, err := attr.NewRuleSet(ctx, attr.Options{
		UserSources:  []attr.Source{dynSrc},
		Tree:         treeSrc,
		CacheSources: false,
	})
	if err != nil {
		t.Fatalf("NewRuleSet: %v", err)
	}

	// 1. Repeated queries hit live memo while reading fresh sources on every query.
	for i := range 3 {
		qRes, err := rs.Query(ctx, "sub/doc.txt", attr.SubjectFile, []string{"eol", "filter"})
		if err != nil {
			t.Fatalf("iter %d Query: %v", i, err)
		}
		if qRes.Answers[0].State != attr.ValueState("lf") ||
			qRes.Answers[0].Origin.Kind != attr.SourceUser ||
			qRes.Answers[0].Origin.Source != "user-v1" {
			t.Fatalf("iter %d eol answer = %+v", i, qRes.Answers[0])
		}
		if qRes.Answers[1].State != attr.ValueState("lfs") ||
			qRes.Answers[1].Origin.Kind != attr.SourceTree ||
			qRes.Answers[1].Origin.Source != ".gitattributes" {
			t.Fatalf("iter %d filter answer = %+v", i, qRes.Answers[1])
		}
		if len(qRes.Diagnostics) != 1 || qRes.Diagnostics[0].SourceKind != attr.SourceUser || qRes.Diagnostics[0].Source != "user-v1" {
			t.Fatalf("iter %d diagnostics = %+v", i, qRes.Diagnostics)
		}
	}
	if dynSrc.ReadCount() != 3 || treeReads.Load() != 6 {
		t.Fatalf("expected fresh reads on every query (dyn=3, tree=6), got dyn=%d tree=%d", dynSrc.ReadCount(), treeReads.Load())
	}

	// 2. Dynamic Source.Name() and Source.Kind() changes on identical bytes invalidate memo
	// and update both Origin.{Kind,Source} and Diagnostic.{SourceKind,Source}.
	dynSrc.Update(attr.SourceLocal, "local-v2", attr.SourceData{
		Present: true,
		Data:    rootBuf,
	})
	qMeta, err := rs.Query(ctx, "sub/doc.txt", attr.SubjectFile, []string{"eol"})
	if err != nil {
		t.Fatalf("Query after metadata update: %v", err)
	}
	if qMeta.Answers[0].Origin.Kind != attr.SourceLocal || qMeta.Answers[0].Origin.Source != "local-v2" {
		t.Fatalf("stale Origin after dynamic Kind/Name change: %+v", qMeta.Answers[0].Origin)
	}
	if len(qMeta.Diagnostics) != 1 || qMeta.Diagnostics[0].SourceKind != attr.SourceLocal || qMeta.Diagnostics[0].Source != "local-v2" {
		t.Fatalf("stale Diagnostic after dynamic Kind/Name change: %+v", qMeta.Diagnostics)
	}

	// 3. Unified CRLF stripping accepts 2047+CRLF lines consistently across root and tree sources.
	crlfBoundary := []byte("*.txt eol=" + strings.Repeat("x", attr.MaxAttrLineLength-1-len("*.txt eol=")) + "\r\n")
	dynSrc.Update(attr.SourceLocal, "local-v2", attr.SourceData{
		Present: true,
		Data:    crlfBoundary,
	})
	treeMu.Lock()
	treeFiles[".gitattributes"] = attr.TreeResult{
		Available: true,
		Data:      crlfBoundary,
	}
	treeMu.Unlock()

	qCRLF, err := rs.Query(ctx, "sub/doc.txt", attr.SubjectFile, []string{"eol"})
	if err != nil || qCRLF.Answers[0].State.Mode() != attr.Value || len(qCRLF.Diagnostics) != 0 {
		t.Fatalf("2047+CRLF: (%+v, %v), want Value with 0 diagnostics", qCRLF, err)
	}

	// 4. In-place mutation of caller-owned backing buffers updates rules immediately.
	treeMu.Lock()
	treeFiles[".gitattributes"] = attr.TreeResult{
		Available: true,
		Data:      treeBuf,
	}
	treeMu.Unlock()
	copy(rootBuf, "*.txt eol=cr\n\n!bad\n"[:len(rootBuf)])
	dynSrc.Update(attr.SourceUser, "user-v3", attr.SourceData{
		Present: true,
		Data:    rootBuf,
	})
	qMut, err := rs.Query(ctx, "sub/doc.txt", attr.SubjectFile, []string{"eol"})
	if err != nil || qMut.Answers[0].State != attr.ValueState("cr") {
		t.Fatalf("after in-place edit: (%+v, %v)", qMut, err)
	}

	// 5. Invalid Kind, oversized >=100MiB buffers, and source deletion cleanly evict & recover.
	dynSrc.Update(attr.SourceKind(99), "bad-kind", attr.SourceData{Present: true, Data: rootBuf})
	var unavail *attr.UnavailableError
	if _, err := rs.Query(ctx, "sub/doc.txt", attr.SubjectFile, []string{"eol"}); !errors.As(err, &unavail) {
		t.Fatalf("expected UnavailableError on invalid SourceKind, got %v", err)
	}

	// Oversized (>= MaxAttrSourceSize) emits DiagOversizedSource without pinning or applying rules.
	hugeSlice := make([]byte, attr.MaxAttrSourceSize)
	dynSrc.Update(attr.SourceUser, "huge-user", attr.SourceData{Present: true, Data: hugeSlice})
	treeMu.Lock()
	treeFiles[".gitattributes"] = attr.TreeResult{Available: true, Data: hugeSlice}
	treeMu.Unlock()

	qHuge, err := rs.Query(ctx, "sub/doc.txt", attr.SubjectFile, []string{"eol", "filter"})
	if err != nil {
		t.Fatalf("Query on oversized sources: %v", err)
	}
	if qHuge.Answers[0].State.Mode() != attr.Unspecified || qHuge.Answers[1].State.Mode() != attr.Unspecified || len(qHuge.Diagnostics) != 2 {
		t.Fatalf("oversized Query = %+v, want Unspecified + 2 DiagOversizedSource", qHuge)
	}

	// Deletion (Present: false / Available: false) leaves both answers Unspecified with 0 diagnostics.
	dynSrc.Update(attr.SourceUser, "gone", attr.SourceData{Present: false})
	treeMu.Lock()
	delete(treeFiles, ".gitattributes")
	treeMu.Unlock()

	qGone, err := rs.Query(ctx, "sub/doc.txt", attr.SubjectFile, []string{"eol", "filter"})
	if err != nil || qGone.Answers[0].State.Mode() != attr.Unspecified || qGone.Answers[1].State.Mode() != attr.Unspecified || len(qGone.Diagnostics) != 0 {
		t.Fatalf("after deletion = (%+v, %v)", qGone, err)
	}

	// 6. Concurrent Query/QueryAll racing with live metadata, content, and deletion updates.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := range 40 {
				if id == 0 {
					if step%4 == 0 {
						dynSrc.Update(attr.SourceUser, "u", attr.SourceData{Present: false})
					} else {
						kind := attr.SourceUser
						if step%2 == 1 {
							kind = attr.SourceSystem
						}
						dynSrc.Update(kind, fmt.Sprintf("src-%d", step%3), attr.SourceData{
							Present: true,
							Data:    []byte("[attr]m a=1\n*.txt m\n"),
						})
					}
					treeMu.Lock()
					if step%3 == 0 {
						delete(treeFiles, ".gitattributes")
					} else {
						treeFiles[".gitattributes"] = attr.TreeResult{
							Available: true,
							Data:      []byte("sub/*.txt b=2\n"),
						}
					}
					treeMu.Unlock()
					continue
				}
				if _, err := rs.Query(ctx, "sub/doc.txt", attr.SubjectFile, []string{"a", "b"}); err != nil {
					t.Errorf("concurrent Query: %v", err)
					return
				}
				if _, err := rs.QueryAll(ctx, "sub/doc.txt", attr.SubjectFile); err != nil {
					t.Errorf("concurrent QueryAll: %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

type countingAttrIndexReader struct {
	mu    sync.RWMutex
	idx   *index.Index
	reads atomic.Int64
}

func (r *countingAttrIndexReader) Format() object.Format {
	return object.SHA1
}

func (r *countingAttrIndexReader) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	r.reads.Add(1)
	r.mu.RLock()
	idx := r.idx
	r.mu.RUnlock()
	return index.NewReader(idx).ReadIndex(ctx)
}

func TestRuleSetIndexSnapshotPerQueryCacheShortCircuitAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	objs := newMemObjectStore(object.SHA1)

	rootAttrs := mustBlob(t, objs, strings.Join([]string{
		"[attr]mybin -diff -merge -text",
		"*.sameA -diff mybin",
		"*.sameB mybin -diff",
		"*.suppressed diff=hex",
	}, "\n")+"\n")
	subAttrs := mustBlob(t, objs, strings.Join([]string{
		"*.suppressed mybin",
		"sub/deep/*.suppressed -mybin",
		"*.go eol=lf text",
	}, "\n")+"\n")
	codeBlob := mustBlob(t, objs, "package p\n")

	idx1 := mustIndex(t, object.SHA1,
		index.Entry{Path: ".gitattributes", Stage: index.StageMerged, Mode: object.ModeRegular, ID: rootAttrs.ID()},
		index.Entry{Path: "a/b/.gitattributes", Stage: index.StageMerged, Mode: object.ModeRegular, ID: subAttrs.ID()},
		index.Entry{Path: "a/b/c/main.go", Stage: index.StageMerged, Mode: object.ModeExecutable, ID: codeBlob.ID()},
	)

	ws := mustWorkspace(t, object.SHA1, nil, objs)

	// 1. CacheSources: true snapshots Index once across BOTH FallbackTreeSource(Workspace, Index)
	//    AND builtin_objectmode (ModeIndex), serving concurrent CheckAttrs / Query / QueryAll calls with 0 extra index reads.
	cntCached := &countingAttrIndexReader{idx: idx1}
	rsCached, err := attr.NewRuleSet(ctx, attr.Options{
		Tree: attr.FallbackTreeSource(
			attr.WorkspaceTreeSource(ws),
			attr.IndexTreeSource(cntCached, objs),
		),
		ModeDirection: attr.ModeIndex,
		Index:         cntCached,
		CacheSources:  true,
	})
	if err != nil {
		t.Fatalf("NewRuleSet(cached): %v", err)
	}
	// At most 2 snapshot reads at construction (one for Tree index snapshot, one lazy on first builtin_objectmode) and constant across all subsequent queries.
	initSt, err := rsCached.CheckAttrs(ctx, "a/b/c/main.go", []string{"builtin_objectmode", "eol", "builtin_other"})
	if err != nil {
		t.Fatal(err)
	}
	if initSt[0] != attr.ValueState("100755") || initSt[1] != attr.ValueState("lf") || initSt[2] != attr.UnspecifiedState() {
		t.Fatalf("initial CheckAttrs = %v", initSt)
	}
	readsAfterWarm := cntCached.reads.Load()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := range 25 {
				switch (id + step) % 3 {
				case 0:
					st, cErr := rsCached.CheckAttrs(ctx, "a/b/c/main.go", []string{"builtin_objectmode", "eol", "text"})
					if cErr != nil || st[0] != attr.ValueState("100755") || st[1] != attr.ValueState("lf") || st[2] != attr.SetState() {
						t.Errorf("concurrent CheckAttrs = (%v, %v)", st, cErr)
						return
					}
				case 1:
					qr, qErr := rsCached.Query(ctx, "a/b/sub/deep/x.suppressed", attr.SubjectFile, []string{"diff", "mybin"})
					// Higher-precedence `-mybin` unsets macro `mybin` (suppressing `*.suppressed mybin` in a/b/.gitattributes),
					// allowing root `*.suppressed diff=hex` to win for `diff`!
					if qErr != nil || qr.Answers[0].State != attr.ValueState("hex") || qr.Answers[1].State != attr.UnsetState() {
						t.Errorf("macro suppression Query = (%+v, %v)", qr.Answers, qErr)
						return
					}
				default:
					qa, qErr := rsCached.Query(ctx, "x.sameA", attr.SubjectFile, []string{"diff"})
					qb, qErr2 := rsCached.Query(ctx, "x.sameB", attr.SubjectFile, []string{"diff"})
					if qErr != nil || qErr2 != nil || qa.Answers[0].State != attr.UnsetState() || qb.Answers[0].State != attr.UnsetState() {
						t.Errorf("same-line macro Query = (%+v, %+v, %v, %v)", qa, qb, qErr, qErr2)
						return
					}
					// In `*.sameA -diff mybin`, rightmost `mybin` wins so MacroChain is ["mybin"];
					// in `*.sameB mybin -diff`, rightmost `-diff` wins directly so MacroChain is empty!
					if len(qa.Answers[0].Origin.MacroChain) != 1 || qa.Answers[0].Origin.MacroChain[0].Name != "mybin" || len(qb.Answers[0].Origin.MacroChain) != 0 {
						t.Errorf("same-line MacroChain mismatch: sameA=%v sameB=%v", qa.Answers[0].Origin.MacroChain, qb.Answers[0].Origin.MacroChain)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	if got := cntCached.reads.Load(); got != readsAfterWarm {
		t.Fatalf("CacheSources=true ReadIndex grew during concurrent queries: got %d, want %d", got, readsAfterWarm)
	}

	// 2. CacheSources: false shares a single ReadIndex snapshot across both IndexTreeSource (4 ancestor probes)
	//    and builtin_objectmode within a single Query / CheckAttrs call, then re-reads fresh on the next call!
	cntLive := &countingAttrIndexReader{idx: idx1}
	rsLive, err := attr.NewRuleSet(ctx, attr.Options{
		Tree:          attr.IndexTreeSource(cntLive, objs),
		ModeDirection: attr.ModeIndex,
		Index:         cntLive,
		CacheSources:  false,
	})
	if err != nil {
		t.Fatal(err)
	}
	liveSt1, err := rsLive.CheckAttrs(ctx, "a/b/c/main.go", []string{"builtin_objectmode", "eol"})
	if err != nil || liveSt1[0] != attr.ValueState("100755") || liveSt1[1] != attr.ValueState("lf") {
		t.Fatalf("live CheckAttrs 1 = (%v, %v)", liveSt1, err)
	}
	if got := cntLive.reads.Load(); got != 1 {
		t.Fatalf("CacheSources=false ReadIndex count across 4-level tree + builtin_objectmode = %d, want 1", got)
	}

	// Update index mode to ModeRegular and drop a/b/.gitattributes; next call must re-read once!
	idx2 := mustIndex(t, object.SHA1,
		index.Entry{Path: ".gitattributes", Stage: index.StageMerged, Mode: object.ModeRegular, ID: rootAttrs.ID()},
		index.Entry{Path: "a/b/c/main.go", Stage: index.StageMerged, Mode: object.ModeRegular, ID: codeBlob.ID()},
	)
	cntLive.mu.Lock()
	cntLive.idx = idx2
	cntLive.mu.Unlock()

	liveSt2, err := rsLive.CheckAttrs(ctx, "a/b/c/main.go", []string{"builtin_objectmode", "eol"})
	if err != nil || liveSt2[0] != attr.ValueState("100644") || liveSt2[1] != attr.UnspecifiedState() {
		t.Fatalf("live CheckAttrs 2 = (%v, %v), want [100644, Unspecified]", liveSt2, err)
	}
	if got := cntLive.reads.Load(); got != 2 {
		t.Fatalf("CacheSources=false ReadIndex count across 2 calls = %d, want 2", got)
	}

	// 3. Re-entrant callback safety under CacheSources: true (neither loadRootSlot nor IndexTreeSource holds a lock across I/O).
	var rsReentrant *attr.RuleSet
	reentrantIdx := &reentrantAttrIndexReader{
		idx: idx1,
		onRead: func(rCtx context.Context) error {
			_, nErr := rsReentrant.CheckAttrs(rCtx, "nested.txt", []string{"text"})
			return nErr
		},
	}
	reentrantSrc := &reentrantAttrSource{
		onRead: func(rCtx context.Context) error {
			_, nErr := rsReentrant.CheckAttrs(rCtx, "nested2.txt", []string{"diff"})
			return nErr
		},
	}
	rsReentrant, err = attr.NewRuleSet(ctx, attr.Options{
		Tree:         attr.IndexTreeSource(reentrantIdx, objs),
		LocalSources: []attr.Source{reentrantSrc},
		CacheSources: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reSt, err := rsReentrant.CheckAttrs(ctx, "a/b/c/main.go", []string{"eol", "localattr"})
	if err != nil || reSt[0] != attr.ValueState("lf") || reSt[1] != attr.SetState() {
		t.Fatalf("reentrant CheckAttrs = (%v, %v), want [lf, Set]", reSt, err)
	}
}

type reentrantAttrIndexReader struct {
	entered atomic.Bool
	idx     *index.Index
	onRead  func(context.Context) error
}

func (r *reentrantAttrIndexReader) Format() object.Format { return object.SHA1 }

func (r *reentrantAttrIndexReader) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if r.entered.CompareAndSwap(false, true) && r.onRead != nil {
		if err := r.onRead(ctx); err != nil {
			return index.Snapshot{}, err
		}
	}
	return index.NewReader(r.idx).ReadIndex(ctx)
}

type reentrantAttrSource struct {
	entered atomic.Bool
	onRead  func(context.Context) error
}

func (s *reentrantAttrSource) Kind() attr.SourceKind { return attr.SourceLocal }
func (s *reentrantAttrSource) Name() string          { return "info/attributes" }

func (s *reentrantAttrSource) ReadSource(ctx context.Context) (attr.SourceData, error) {
	if s.entered.CompareAndSwap(false, true) && s.onRead != nil {
		if err := s.onRead(ctx); err != nil {
			return attr.SourceData{}, err
		}
	}
	return attr.SourceData{
		Present: true,
		Data:    []byte("* localattr\n"),
	}, nil
}
