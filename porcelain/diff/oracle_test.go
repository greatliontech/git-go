//go:build gitgo_oracle

package diff_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleDiffModesMergeBaseStagesIntentToAddAndNoIndex(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-oracle",
		"REQ-porcelain-diff-compose",
		"REQ-porcelain-diff-merge-base",
		"REQ-porcelain-diff-stages",
		"REQ-porcelain-diff-intent-to-add",
		"REQ-porcelain-diff-refresh",
		"REQ-porcelain-diff-ignore-submodules",
		"REQ-porcelain-diff-no-index",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()
	root := t.TempDir()

	repoDir := filepath.Join(root, "repo")
	h.Run(ctx, root, "init", "--initial-branch=main", repoDir)
	h.Run(ctx, repoDir, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repoDir, "config", "user.email", "oracle@example.com")

	mustWrite := func(base, rel, data string) {
		t.Helper()
		full := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(repoDir, "shared.txt", "base\n")
	mustWrite(repoDir, "conflict.txt", "base-c\n")
	h.Run(ctx, repoDir, "add", ".")
	h.Run(ctx, repoDir, "commit", "-m", "base")

	h.Run(ctx, repoDir, "checkout", "-b", "side")
	mustWrite(repoDir, "side.txt", "side-only\n")
	mustWrite(repoDir, "conflict.txt", "side-c\n")
	h.Run(ctx, repoDir, "add", ".")
	h.Run(ctx, repoDir, "commit", "-m", "side")

	h.Run(ctx, repoDir, "checkout", "main")
	mustWrite(repoDir, "main.txt", "main-only\n")
	mustWrite(repoDir, "conflict.txt", "main-c\n")
	h.Run(ctx, repoDir, "add", ".")
	h.Run(ctx, repoDir, "commit", "-m", "main")

	openWT := func() porcdiff.Target {
		t.Helper()
		opened, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), gitdir.DefaultOpenOptions())
		if err != nil {
			t.Fatalf("gitdir.Open: %v", err)
		}
		t.Cleanup(func() { _ = gitdir.Close(opened) })
		wt, err := opened.Worktree(ctx)
		if err != nil {
			t.Fatalf("opened.Worktree: %v", err)
		}
		tgt, err := porcdiff.ForWorktree(wt)
		if err != nil {
			t.Fatal(err)
		}
		return tgt
	}

	// 1. Tree-to-tree, `--merge-base`, and symmetric `main...side` exact patch parity!
	tgt := openWT()
	for _, tc := range []struct {
		name    string
		gitArgs []string
		mutate  func(*porcdiff.Options)
	}{
		{
			name:    "two-tree",
			gitArgs: []string{"-c", "core.abbrev=no", "diff", "main", "side"},
			mutate: func(o *porcdiff.Options) {
				o.Operands = []string{"main", "side"}
				o.PatchRender.FullIndex = true
			},
		},
		{
			name:    "merge-base",
			gitArgs: []string{"-c", "core.abbrev=no", "diff", "--merge-base", "main", "side"},
			mutate: func(o *porcdiff.Options) {
				o.Operands = []string{"main", "side"}
				o.MergeBase = true
				o.PatchRender.FullIndex = true
			},
		},
		{
			name:    "symmetric",
			gitArgs: []string{"-c", "core.abbrev=no", "diff", "main...side"},
			mutate: func(o *porcdiff.Options) {
				o.Operands = []string{"main...side"}
				o.PatchRender.FullIndex = true
			},
		},
		{
			name:    "reverse-swap",
			gitArgs: []string{"-c", "core.abbrev=no", "diff", "-R", "main", "side"},
			mutate: func(o *porcdiff.Options) {
				o.Operands = []string{"main", "side"}
				o.Swap = true
				o.PatchRender.FullIndex = true
			},
		},
	} {
		want := h.Run(ctx, repoDir, tc.gitArgs...)
		opts := porcdiff.DefaultOptions()
		tc.mutate(&opts)
		got, err := porcdiff.Diff(ctx, tgt, opts)
		if err != nil {
			t.Fatalf("%s: Diff failed: %v", tc.name, err)
		}
		if !bytes.Equal(got.PatchBytes, want) {
			t.Fatalf("%s patch mismatch:\ngot:\n%s\nwant:\n%s", tc.name, got.PatchBytes, want)
		}
	}

	// 2. Intent-to-add (`git add -N`): default invisible vs `--ita-visible-in-index`!
	mustWrite(repoDir, "ita.txt", "hello-ita\n")
	h.Run(ctx, repoDir, "add", "-N", "ita.txt")
	tgtITA := openWT()

	wantITAInvis := h.Run(ctx, repoDir, "-c", "core.abbrev=no", "diff", "ita.txt")
	itaOpts := porcdiff.DefaultOptions()
	itaOpts.Pathspecs = []string{"ita.txt"}
	itaOpts.PatchRender.FullIndex = true
	gotITAInvis, err := porcdiff.Diff(ctx, tgtITA, itaOpts)
	if err != nil || !bytes.Equal(gotITAInvis.PatchBytes, wantITAInvis) {
		t.Fatalf("ITA default diff mismatch:\ngot (%v):\n%s\nwant:\n%s", err, gotITAInvis.PatchBytes, wantITAInvis)
	}

	wantITAVis := h.Run(ctx, repoDir, "-c", "core.abbrev=no", "diff", "--ita-visible-in-index", "--cached", "ita.txt")
	itaVisOpts := porcdiff.DefaultOptions()
	itaVisOpts.Cached = true
	itaVisOpts.IntentToAddVisible = true
	itaVisOpts.Pathspecs = []string{"ita.txt"}
	itaVisOpts.PatchRender.FullIndex = true
	gotITAVis, err := porcdiff.Diff(ctx, tgtITA, itaVisOpts)
	if err != nil || !bytes.Equal(gotITAVis.PatchBytes, wantITAVis) {
		t.Fatalf("ITA visible --cached mismatch:\ngot (%v):\n%s\nwant:\n%s", err, gotITAVis.PatchBytes, wantITAVis)
	}
	h.Run(ctx, repoDir, "reset", "-q", "ita.txt")
	_ = os.Remove(filepath.Join(repoDir, "ita.txt"))

	// 3. Conflict stages (`--base`, `--ours`, `--theirs`):
	_, _, _ = h.Execute(ctx, testoracle.RunRequest{Dir: repoDir, Args: []string{"merge", "side"}})
	mustWrite(repoDir, "conflict.txt", "resolved-candidate\n")
	tgtConf := openWT()

	for _, sc := range []struct {
		flag  string
		stage index.Stage
	}{
		{"--base", index.StageBase},
		{"--ours", index.StageOurs},
		{"--theirs", index.StageTheirs},
	} {
		wantStage := h.Run(ctx, repoDir, "-c", "core.abbrev=no", "diff", sc.flag, "conflict.txt")
		sOpts := porcdiff.DefaultOptions()
		sOpts.CompareStage = sc.stage
		sOpts.Pathspecs = []string{"conflict.txt"}
		sOpts.PatchRender.FullIndex = true
		gotStage, sErr := porcdiff.Diff(ctx, tgtConf, sOpts)
		if sErr != nil {
			t.Fatalf("Diff(%s): %v", sc.flag, sErr)
		}
		if len(gotStage.Conflicted) != 1 {
			t.Fatalf("expected 1 conflicted entry for %s, got %+v", sc.flag, gotStage.Conflicted)
		}
		if !bytes.Equal(gotStage.PatchBytes, wantStage) {
			t.Fatalf("%s patch mismatch:\ngot:\n%s\nwant:\n%s", sc.flag, gotStage.PatchBytes, wantStage)
		}
	}

	// 4. Standalone `--no-index` directory + file-vs-directory parity!
	noIdxDir := filepath.Join(root, "noindex")
	mustWrite(noIdxDir, "left/1.txt", "one\n")
	mustWrite(noIdxDir, "left/sub", "was-file\n")
	mustWrite(noIdxDir, "right/sub/child.txt", "now-dir\n")

	wsNoIdx, err := wtfs.Open(context.Background(), noIdxDir, wtfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsNoIdx.Close() })

	wantNoIdx, _, _ := h.Execute(ctx, testoracle.RunRequest{
		Dir:  noIdxDir,
		Args: []string{"-c", "core.abbrev=no", "diff", "--no-index", "left", "right"},
	})
	noIdxOpts := porcdiff.DefaultNoIndexOptions()
	noIdxOpts.PatchRender.FullIndex = true
	gotNoIdx, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(wsNoIdx, "left", "left"),
		porcdiff.PathSide(wsNoIdx, "right", "right"),
		noIdxOpts,
	)
	if err != nil {
		t.Fatalf("NoIndex: %v", err)
	}
	if strings.TrimSpace(string(gotNoIdx.PatchBytes)) != strings.TrimSpace(string(wantNoIdx)) {
		t.Fatalf("NoIndex patch mismatch:\ngot:\n%s\nwant:\n%s", gotNoIdx.PatchBytes, wantNoIdx)
	}

	// 5. Index stat refresh (`REQ-porcelain-diff-refresh`) and submodule ignore modes (`REQ-porcelain-diff-ignore-submodules`) against pinned Git!
	h.Run(ctx, repoDir, "merge", "--abort")
	future := time.Now().Add(10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(repoDir, "shared.txt"), future, future); err != nil {
		t.Fatal(err)
	}
	tgtNoRefresh := openWT()
	noRefOpts := porcdiff.DefaultOptions()
	noRefOpts.AutoRefreshIndex = false
	gotNoRefresh, err := porcdiff.Diff(ctx, tgtNoRefresh, noRefOpts)
	if err != nil || gotNoRefresh.IndexRefreshed || len(gotNoRefresh.Diffs) != 0 {
		t.Fatalf("AutoRefreshIndex=false on stat-dirty clean file = (refreshed=%v, diffs=%d, err=%v)", gotNoRefresh.IndexRefreshed, len(gotNoRefresh.Diffs), err)
	}
	if dfOut := h.Run(ctx, repoDir, "diff-files"); len(bytes.TrimSpace(dfOut)) == 0 {
		t.Fatalf("expected git diff-files to still see stat-dirty shared.txt when AutoRefreshIndex=false")
	}

	tgtRefresh := openWT()
	gotRefresh, err := porcdiff.Diff(ctx, tgtRefresh, porcdiff.DefaultOptions())
	if err != nil || !gotRefresh.IndexRefreshed || len(gotRefresh.Diffs) != 0 {
		t.Fatalf("AutoRefreshIndex=true on stat-dirty clean file = (refreshed=%v, diffs=%d, err=%v)", gotRefresh.IndexRefreshed, len(gotRefresh.Diffs), err)
	}
	if dfOut := h.Run(ctx, repoDir, "diff-files"); len(bytes.TrimSpace(dfOut)) != 0 {
		t.Fatalf("expected git diff-files empty after AutoRefreshIndex=true refresh, got %q", dfOut)
	}

	// Real submodule gitlink across `--ignore-submodules=all`, `dirty`, `untracked`, and `none`.
	subSrcDir := filepath.Join(root, "subsrc")
	h.Run(ctx, root, "init", "--initial-branch=main", subSrcDir)
	h.Run(ctx, subSrcDir, "config", "user.name", "Oracle Tester")
	h.Run(ctx, subSrcDir, "config", "user.email", "oracle@example.com")
	mustWrite(subSrcDir, "lib.txt", "v1\n")
	h.Run(ctx, subSrcDir, "add", ".")
	h.Run(ctx, subSrcDir, "commit", "-m", "sub-v1")

	h.Run(ctx, repoDir, "-c", "protocol.file.allow=always", "submodule", "add", subSrcDir, "sub")
	h.Run(ctx, repoDir, "commit", "-m", "add-sub")

	subCheckoutDir := filepath.Join(repoDir, "sub")
	h.Run(ctx, subCheckoutDir, "config", "user.name", "Oracle Tester")
	h.Run(ctx, subCheckoutDir, "config", "user.email", "oracle@example.com")
	mustWrite(subCheckoutDir, "lib.txt", "v2\n")
	h.Run(ctx, subCheckoutDir, "add", "lib.txt")
	h.Run(ctx, subCheckoutDir, "commit", "-m", "sub-v2")
	subNewHex := strings.TrimSpace(string(h.Run(ctx, subCheckoutDir, "rev-parse", "HEAD")))
	subNewID, err := object.ParseID(object.SHA1, subNewHex)
	if err != nil {
		t.Fatal(err)
	}
	// Add untracked content inside the populated submodule checkout.
	mustWrite(subCheckoutDir, "untracked.tmp", "scratch\n")

	tgtSub := openWT().WithSubmodules(porcdiff.SubmoduleInspectorFunc(func(_ context.Context, path string, recordedID object.ID) (porcdiff.SubmoduleInspection, error) {
		if path != "sub" {
			return porcdiff.SubmoduleInspection{}, nil
		}
		return porcdiff.SubmoduleInspection{
			Name:             "sub",
			ActualCommitID:   subNewID,
			NewCommits:       subNewID != recordedID,
			ModifiedContent:  false,
			UntrackedContent: true,
		}, nil
	}))

	for _, sm := range []struct {
		flag string
		mode submodule.IgnoreMode
	}{
		{"all", submodule.IgnoreAll},
		{"dirty", submodule.IgnoreDirty},
		{"untracked", submodule.IgnoreUntracked},
		{"none", submodule.IgnoreNone},
	} {
		wantSub := h.Run(ctx, repoDir, "-c", "core.abbrev=no", "diff", "--ignore-submodules="+sm.flag, "sub")
		smOpts := porcdiff.DefaultOptions()
		smOpts.IgnoreSubmodules = sm.mode
		smOpts.Pathspecs = []string{"sub"}
		smOpts.PatchRender.FullIndex = true
		gotSub, smErr := porcdiff.Diff(ctx, tgtSub, smOpts)
		if smErr != nil {
			t.Fatalf("Diff(--ignore-submodules=%s): %v", sm.flag, smErr)
		}
		if !bytes.Equal(gotSub.PatchBytes, wantSub) {
			t.Fatalf("--ignore-submodules=%s mismatch:\ngot:\n%s\nwant:\n%s", sm.flag, gotSub.PatchBytes, wantSub)
		}
	}

	// 6. Blob-to-worktree (`HEAD:shared.txt` vs worktree file) and `HEAD^!` range diff parity!
	mustWrite(repoDir, "wt_only.txt", "worktree-side-content\n")
	tgtFinal := openWT()

	wantB2W := h.Run(ctx, repoDir, "-c", "core.abbrev=no", "diff", "HEAD:shared.txt", "wt_only.txt")
	b2wOpts := porcdiff.DefaultOptions()
	b2wOpts.Operands = []string{"HEAD:shared.txt"}
	b2wOpts.New = porcdiff.WorktreeEndpoint("wt_only.txt")
	b2wOpts.PatchRender.FullIndex = true
	gotB2W, err := porcdiff.Diff(ctx, tgtFinal, b2wOpts)
	if err != nil || !bytes.Equal(gotB2W.PatchBytes, wantB2W) {
		t.Fatalf("ModeBlobToWorktree oracle mismatch:\ngot (%v):\n%s\nwant:\n%s", err, gotB2W.PatchBytes, wantB2W)
	}

	wantBang := h.Run(ctx, repoDir, "-c", "core.abbrev=no", "diff", "HEAD^!")
	bangOpts := porcdiff.DefaultOptions()
	bangOpts.Operands = []string{"HEAD^!"}
	bangOpts.PatchRender.FullIndex = true
	gotBang, err := porcdiff.Diff(ctx, tgtFinal, bangOpts)
	if err != nil || !bytes.Equal(gotBang.PatchBytes, wantBang) {
		t.Fatalf("HEAD^! oracle mismatch:\ngot (%v):\n%s\nwant:\n%s", err, gotBang.PatchBytes, wantBang)
	}
}

func writeOracleFile(t *testing.T, repo, rel string, content []byte, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
}

func TestCheckWhitespaceOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-check-inputs",
		"REQ-patch-check-scan",
		"REQ-patch-check-result",
		"REQ-patch-live",
		"REQ-patch-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	h.Run(ctx, repo, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repo, "config", "user.email", "oracle@example.com")

	textOld := []byte("alpha one\nbeta two\ngamma three\ndelta four\n")
	binOld := []byte{0x00, 0x01, 0x02, 0x03}
	writeOracleFile(t, repo, "dir/text.txt", textOld, 0o644)
	writeOracleFile(t, repo, "bin/small.bin", binOld, 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "c1")
	c1Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

	textNew := []byte("alpha one\nbeta changed\ngamma three\ndelta four\nepsilon five   \n")
	binNew := []byte{0x00, 0x01, 0x02, 0x99, ' ', ' ', '\n'}
	writeOracleFile(t, repo, "dir/text.txt", textNew, 0o755)
	writeOracleFile(t, repo, "bin/small.bin", binNew, 0o644)
	h.Run(ctx, repo, "add", "-A")
	h.Run(ctx, repo, "commit", "-m", "c2")
	c2Hex := h.RunTrimmed(ctx, repo, "rev-parse", "HEAD")

	eTextOld, bTextOld := makeBlobEntry("text.txt", object.ModeRegular, textOld)
	eBinOld, bBinOld := makeBlobEntry("small.bin", object.ModeRegular, binOld)
	tree1 := newTestTree(
		object.SHA1,
		makeDirTreeEntry("bin", newTestTree(object.SHA1, eBinOld)),
		makeDirTreeEntry("dir", newTestTree(object.SHA1, eTextOld)),
	)

	eTextNew, bTextNew := makeBlobEntry("text.txt", object.ModeExecutable, textNew)
	eBinNew, bBinNew := makeBlobEntry("small.bin", object.ModeRegular, binNew)
	tree2 := newTestTree(
		object.SHA1,
		makeDirTreeEntry("bin", newTestTree(object.SHA1, eBinNew)),
		makeDirTreeEntry("dir", newTestTree(object.SHA1, eTextNew)),
	)

	store := newTestObjectReader(object.SHA1, bTextOld, bBinOld, bTextNew, bBinNew)
	pairs, err := diff.Trees(ctx, tree1, tree2, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatalf("tree.Trees: %v", err)
	}

	cleanOut := h.Run(ctx, repo, "diff", "--no-color", "--check", c1Hex, c1Hex)
	if len(cleanOut) != 0 {
		t.Fatalf("expected empty --check output on identical commits, got %q", string(cleanOut))
	}
	checkOpts := porcdiff.DefaultCheckOptions()
	checkOpts.Source = diff.ReaderContentSource(store)

	resClean, err := porcdiff.CheckWhitespace(ctx, nil, checkOpts)
	if err != nil {
		t.Fatalf("CheckWhitespace(clean): %v", err)
	}
	if resClean.HasErrors || len(resClean.Findings) != 0 {
		t.Fatalf("expected clean CheckWhitespace result, got %+v", resClean)
	}

	resCheck, err := porcdiff.CheckWhitespace(ctx, pairs, checkOpts)
	if err != nil {
		t.Fatalf("CheckWhitespace: %v", err)
	}
	if !resCheck.HasErrors || len(resCheck.Findings) != 1 {
		t.Fatalf("expected CheckWhitespace HasErrors=true with 1 finding, got %+v", resCheck)
	}
	gotFinding := resCheck.Findings[0]
	wantFinding := porcdiff.WhitespaceFinding{
		Kind:      porcdiff.FindingWhitespace,
		Path:      "dir/text.txt",
		Line:      5,
		Flags:     whitespace.BlankAtEOL,
		AddedLine: "epsilon five   ",
	}
	if gotFinding != wantFinding {
		t.Fatalf("CheckWhitespace finding = %+v, want %+v", gotFinding, wantFinding)
	}

	oracleCheckOut, _, oracleCheckErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repo,
		Args: []string{"diff", "--no-color", "--check", c1Hex, c2Hex},
	})
	if oracleCheckErr == nil {
		t.Fatalf("expected git diff --check to exit non-zero on trailing whitespace, stdout=%q", string(oracleCheckOut))
	}
	wantPrefix := gotFinding.Path + ":" + strconv.Itoa(gotFinding.Line) + ": "
	if !strings.HasPrefix(string(oracleCheckOut), wantPrefix) {
		t.Fatalf("git diff --check output %q missing prefix %q", string(oracleCheckOut), wantPrefix)
	}
}
