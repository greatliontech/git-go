//go:build gitgo_oracle

package log_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	diffcontent "github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleLogShowLineRangesCountDiskUsageAndLastModified(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-oracle",
		"REQ-porcelain-log-compose",
		"REQ-porcelain-show-compose",
		"REQ-porcelain-log-follow",
		"REQ-porcelain-log-line-ranges",
		"REQ-porcelain-log-line-history",
		"REQ-porcelain-rev-list-count",
		"REQ-porcelain-rev-list-disk-usage",
		"REQ-porcelain-last-modified",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "repo")

	h.Run(ctx, filepath.Dir(repoDir), "init", "--initial-branch=main", repoDir)
	h.Run(ctx, repoDir, "config", "user.name", "Oracle Author")
	h.Run(ctx, repoDir, "config", "user.email", "oracle@example.com")

	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("orig.txt", "alpha\nbeta-v1\ngamma\ndelta\nepsilon\n")
	mustWrite("keep.txt", "untouched\n")
	h.Run(ctx, repoDir, "add", ".")
	h.Run(ctx, repoDir, "commit", "-m", "c1: initial")

	h.Run(ctx, repoDir, "mv", "orig.txt", "moved.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c2: rename orig to moved")

	mustWrite("moved.txt", "alpha\nbeta-v2\ngamma\ndelta\nepsilon\n")
	h.Run(ctx, repoDir, "add", "moved.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c3: update beta line")

	h.Run(ctx, repoDir, "tag", "-a", "-m", "tag v1.0", "v1.0")

	// Also create a side branch for `--count --left-right` and repack to test packed + loose `--disk-usage`!
	h.Run(ctx, repoDir, "checkout", "-b", "side", "HEAD~1")
	mustWrite("side.txt", "side-branch\n")
	h.Run(ctx, repoDir, "add", "side.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c-side")
	h.Run(ctx, repoDir, "checkout", "main")
	h.Run(ctx, repoDir, "repack", "-d")
	mustWrite("extra-loose.txt", "loose-after-pack\n")
	h.Run(ctx, repoDir, "add", "extra-loose.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c4: add loose commit")

	opened, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("gitdir.Open: %v", err)
	}
	t.Cleanup(func() { _ = gitdir.Close(opened) })

	tgt, err := porclog.ForRepository(opened)
	if err != nil {
		t.Fatal(err)
	}

	parseIDLines := func(raw string) []object.ID {
		var out []object.ID
		for _, ln := range strings.Split(strings.TrimSpace(raw), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" {
				continue
			}
			id, pErr := object.ParseID(object.SHA1, ln)
			if pErr != nil {
				t.Fatalf("ParseID(%q): %v", ln, pErr)
			}
			out = append(out, id)
		}
		return out
	}

	// 1. `git log --follow --format=%H -- moved.txt` commit-ID parity!
	wantFollow := parseIDLines(h.RunTrimmed(ctx, repoDir, "log", "--follow", "--format=%H", "--", "moved.txt"))
	fOpts := porclog.DefaultOptions()
	fOpts.Follow = true
	fOpts.Pathspecs = []string{"moved.txt"}
	gotFollow, err := porclog.Log(ctx, tgt, fOpts)
	if err != nil {
		t.Fatalf("Log(--follow): %v", err)
	}
	var gotFollowIDs []object.ID
	for _, r := range gotFollow.Commits {
		gotFollowIDs = append(gotFollowIDs, r.ID)
	}
	if !slices.Equal(gotFollowIDs, wantFollow) {
		t.Fatalf("--follow IDs = %v, oracle = %v", gotFollowIDs, wantFollow)
	}

	// 2. `git log -L 2,2:moved.txt` AND `-L ,2:moved.txt` commit-ID AND clipped patch parity!
	for _, rangeArg := range []string{"2,2:moved.txt", ",2:moved.txt"} {
		wantRaw := h.Run(ctx, repoDir, "log", "--full-index", "--format=COMMIT:%H", "-L", rangeArg)
		lOpts := porclog.DefaultOptions()
		specs, pErr := porclog.ParseLineRangeArgs(rangeArg)
		if pErr != nil {
			t.Fatalf("ParseLineRangeArgs(%q): %v", rangeArg, pErr)
		}
		lOpts.LineRanges = specs
		lOpts.PatchRender.FullIndex = true
		lOpts.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
		gotLineLog, lErr := porclog.Log(ctx, tgt, lOpts)
		if lErr != nil {
			t.Fatalf("Log(-L %s): %v", rangeArg, lErr)
		}
		var gotFormatted strings.Builder
		for _, r := range gotLineLog.Commits {
			gotFormatted.WriteString("COMMIT:" + r.ID.String() + "\n\n")
			for _, comp := range r.Comparisons {
				gotFormatted.Write(comp.PatchBytes)
			}
		}
		if strings.TrimSpace(gotFormatted.String()) != strings.TrimSpace(string(wantRaw)) {
			t.Fatalf("-L %s patch mismatch:\ngot:\n%s\n\noracle:\n%s", rangeArg, gotFormatted.String(), wantRaw)
		}
	}

	// 3. `git rev-list --count --left-right main...side` parity!
	wantLR := strings.Fields(h.RunTrimmed(ctx, repoDir, "rev-list", "--count", "--left-right", "main...side"))
	wantLeft, _ := strconv.Atoi(wantLR[0])
	wantRight, _ := strconv.Atoi(wantLR[1])
	cOpts := porclog.DefaultRevisionQueryOptions()
	cOpts.Operands = []string{"main...side"}
	cOpts.TrackSides = true
	gotCnt, err := porclog.RevListCount(ctx, tgt, cOpts)
	if err != nil || gotCnt.Left != wantLeft || gotCnt.Right != wantRight {
		t.Fatalf("RevListCount(main...side) = (%+v, %v), oracle = (%d, %d)", gotCnt, err, wantLeft, wantRight)
	}

	// 4. `git rev-list --disk-usage --objects --all` EXACT byte-sum parity across packed + loose objects!
	wantDU, err := strconv.ParseUint(h.RunTrimmed(ctx, repoDir, "rev-list", "--disk-usage", "--objects", "--all"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	duOpts := porclog.DefaultDiskUsageOptions()
	duOpts.IncludeObjects = true
	duOpts.Selectors = []porclog.RevisionSelector{{Kind: porclog.SelectorAll}}
	gotDU, err := porclog.DiskUsage(ctx, tgt, duOpts)
	if err != nil || gotDU.Bytes != wantDU {
		t.Fatalf("DiskUsage(--objects --all) = (%+v, %v), oracle = %d", gotDU, err, wantDU)
	}

	// 5. `Show` annotated tag `v1.0` + `LastModified` recursive attribution parity against `git last-modified -r HEAD`!
	showOpts := porclog.DefaultShowOptions()
	showOpts.Operands = []string{"v1.0"}
	showRes, err := porclog.Show(ctx, tgt, showOpts)
	if err != nil || len(showRes.Records) != 1 || showRes.Records[0].Tag == nil || showRes.Records[0].Tag.Target == nil {
		t.Fatalf("Show(v1.0) = (%+v, %v)", showRes, err)
	}

	rawLM := h.RunTrimmed(ctx, repoDir, "last-modified", "-r", "HEAD")
	wantLM := make(map[string]string)
	for _, ln := range strings.Split(rawLM, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		cid, p, ok := strings.Cut(ln, "\t")
		if ok {
			wantLM[p] = strings.TrimPrefix(cid, "^")
		}
	}
	lmOpts := porclog.DefaultLastModifiedOptions()
	lmOpts.Recursive = true
	gotLM, err := porclog.LastModified(ctx, tgt, lmOpts)
	if err != nil {
		t.Fatalf("LastModified(-r HEAD): %v", err)
	}
	if len(gotLM.Entries) != len(wantLM) {
		t.Fatalf("LastModified entry count = %d, oracle = %d (%v)", len(gotLM.Entries), len(wantLM), wantLM)
	}
	for _, ent := range gotLM.Entries {
		if wantLM[ent.Path] != ent.CommitID.String() {
			t.Fatalf("LastModified[%q] = %s, oracle = %s", ent.Path, ent.CommitID, wantLM[ent.Path])
		}
	}

	// 6. Pickaxe (`-S`) commit selection without `-p` + pure-addition `-L` clipped sub-hunk OldStart parity!
	wantPickIDs := strings.Fields(h.RunTrimmed(ctx, repoDir, "log", "--format=%H", "-S", "beta-v2", "HEAD"))
	pickOpts := porclog.DefaultOptions()
	pickOpts.Pipeline.Search.Kind = diffcontent.PickaxeOccurrences
	pickOpts.Pipeline.Search.Needle = "beta-v2"
	gotPick, err := porclog.Log(ctx, tgt, pickOpts)
	if err != nil {
		t.Fatalf("Log(-S beta-v2): %v", err)
	}
	var gotPickIDs []string
	for _, r := range gotPick.Commits {
		gotPickIDs = append(gotPickIDs, r.ID.String())
	}
	if !slices.Equal(gotPickIDs, wantPickIDs) {
		t.Fatalf("Log(-S beta-v2) = %v, oracle = %v", gotPickIDs, wantPickIDs)
	}

	wantShowEmpty := h.RunTrimmed(ctx, repoDir, "show", "--oneline", "-S", "UNMATCHED_TOKEN", "HEAD")
	showPick := porclog.DefaultShowOptions()
	showPick.IncludePatch = false
	showPick.Operands = []string{"HEAD"}
	showPick.Pipeline.Search.Kind = diffcontent.PickaxeOccurrences
	showPick.Pipeline.Search.Needle = "UNMATCHED_TOKEN"
	gotShowPick, err := porclog.Show(ctx, tgt, showPick)
	if err != nil || len(gotShowPick.Records) != 0 || wantShowEmpty != "" {
		t.Fatalf("Show(-S UNMATCHED) = (%d, %v), oracle = %q", len(gotShowPick.Records), err, wantShowEmpty)
	}

	// Pure addition inside existing non-empty file at line 3 (`@@ -2,0 +3,1 @@` vs `@@ -3,0 +3,1 @@` exact oracle check):
	mustWrite("moved.txt", "alpha\nbeta-v2\ninserted-line\ngamma\ndelta\nepsilon\n")
	h.Run(ctx, repoDir, "add", "moved.txt")
	h.Run(ctx, repoDir, "commit", "-m", "c4: pure insertion at line 3")

	repo2, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gitdir.Close(repo2) })
	tgt2, err := porclog.ForRepository(repo2)
	if err != nil {
		t.Fatal(err)
	}
	wantPureAdd := h.Run(ctx, repoDir, "-c", "core.abbrev=no", "log", "-n", "1", "--format=COMMIT:%H", "-L", "3,3:moved.txt", "HEAD")
	pureAddOpts := porclog.DefaultOptions()
	pureAddOpts.MaxCount = 1
	pureSpecs, err := porclog.ParseLineRangeArgs("3,3:moved.txt")
	if err != nil {
		t.Fatal(err)
	}
	pureAddOpts.LineRanges = pureSpecs
	pureAddOpts.PatchRender.FullIndex = true
	gotPureAdd, err := porclog.Log(ctx, tgt2, pureAddOpts)
	if err != nil || len(gotPureAdd.Commits) != 1 {
		t.Fatalf("Log(-n 1 -L 3,3:moved.txt): (%+v, %v)", gotPureAdd, err)
	}
	gotPureStr := "COMMIT:" + gotPureAdd.Commits[0].ID.String() + "\n\n" + string(gotPureAdd.Commits[0].Comparisons[0].PatchBytes)
	if strings.TrimSpace(gotPureStr) != strings.TrimSpace(string(wantPureAdd)) {
		t.Fatalf("pure-addition -L patch mismatch:\ngot:\n%s\n\noracle:\n%s", gotPureStr, wantPureAdd)
	}

	// 7. `git log -g -n 2 -p` (`ReflogWalk` with `IncludePatch: true`) parent-diff parity!
	wantReflogPatch := h.Run(ctx, repoDir, "-c", "core.abbrev=no", "log", "-g", "-n", "2", "--format=COMMIT:%H", "-p", "HEAD")
	rlPatchOpts := porclog.DefaultOptions()
	rlPatchOpts.ReflogWalk = true
	rlPatchOpts.MaxCount = 2
	rlPatchOpts.IncludePatch = true
	rlPatchOpts.PatchRender.FullIndex = true
	rlPatchOpts.Operands = []string{"HEAD"}
	gotReflogPatch, err := porclog.Log(ctx, tgt2, rlPatchOpts)
	if err != nil {
		t.Fatalf("Log(-g -n 2 -p): %v", err)
	}
	var gotRLBuilder strings.Builder
	for _, r := range gotReflogPatch.Commits {
		gotRLBuilder.WriteString("COMMIT:" + r.ID.String() + "\n")
		for _, comp := range r.Comparisons {
			if len(comp.PatchBytes) > 0 {
				gotRLBuilder.WriteByte('\n')
				gotRLBuilder.Write(comp.PatchBytes)
			}
		}
	}
	if strings.TrimSpace(gotRLBuilder.String()) != strings.TrimSpace(string(wantReflogPatch)) {
		t.Fatalf("-g -p patch mismatch:\ngot:\n%s\n\noracle:\n%s", gotRLBuilder.String(), wantReflogPatch)
	}
}
