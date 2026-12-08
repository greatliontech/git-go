//go:build gitgo_oracle

package lines_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func extractOracleHunks(gitOut string) string {
	idx := strings.Index(gitOut, "\n@@ ")
	if idx >= 0 {
		return gitOut[idx+1:]
	}
	if strings.HasPrefix(gitOut, "@@ ") {
		return gitOut
	}
	return ""
}

type testFataler interface {
	Helper()
	Fatalf(format string, args ...any)
}

func runGitDiffNoIndex(t testFataler, ctx context.Context, h *testoracle.Harness, dir string, oldBytes, newBytes []byte, extraArgs ...string) string {
	t.Helper()
	oldPath := filepath.Join(dir, "old")
	newPath := filepath.Join(dir, "new")
	if err := os.WriteFile(oldPath, oldBytes, 0o600); err != nil {
		t.Fatalf("write old: %v", err)
	}
	if err := os.WriteFile(newPath, newBytes, 0o600); err != nil {
		t.Fatalf("write new: %v", err)
	}

	args := []string{"diff", "--no-index", "--no-color", "--no-ext-diff"}
	args = append(args, extraArgs...)
	args = append(args, "--", oldPath, newPath)

	stdout, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:  dir,
		Args: args,
	})
	// git diff --no-index exits 0 (no diff) or 1 (differences found).
	if err != nil && !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("git %v failed: %v\nstdout: %s\nstderr: %s", args, err, stdout, stderr)
	}
	return extractOracleHunks(string(stdout))
}

func countPatchEdits(unifiedHunks string) (added, removed int) {
	for _, line := range strings.Split(unifiedHunks, "\n") {
		if strings.HasPrefix(line, "@@ ") || strings.HasPrefix(line, "\\ ") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			added++
		} else if strings.HasPrefix(line, "-") {
			removed++
		}
	}
	return added, removed
}

func extractHunkHeaders(unifiedHunks string) []string {
	var headers []string
	for _, line := range strings.Split(unifiedHunks, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			headers = append(headers, line)
		}
	}
	return headers
}

// verifyGitApplyRoundTrip wraps formatted unified hunks into a git diff patch,
// applies it onto oldBytes using native `git apply`, and confirms the resulting
// bytes exactly match newBytes.
func verifyGitApplyRoundTrip(t testFataler, ctx context.Context, h *testoracle.Harness, workDir string, oldBytes, newBytes []byte, hunks string, contextLines int) {
	t.Helper()
	if hunks == "" {
		if !bytes.Equal(oldBytes, newBytes) {
			t.Fatalf("empty hunks for differing inputs: old=%q new=%q", string(oldBytes), string(newBytes))
		}
		return
	}

	targetPath := filepath.Join(workDir, "target.txt")
	if err := os.WriteFile(targetPath, oldBytes, 0o600); err != nil {
		t.Fatalf("write target.txt: %v", err)
	}

	var patch strings.Builder
	patch.WriteString("diff --git a/target.txt b/target.txt\n")
	patch.WriteString("--- a/target.txt\n")
	patch.WriteString("+++ b/target.txt\n")
	patch.WriteString(hunks)

	args := []string{"apply"}
	if contextLines == 0 {
		args = append(args, "--unidiff-zero")
	}
	args = append(args, "-")

	stdout, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:   workDir,
		Args:  args,
		Stdin: []byte(patch.String()),
	})
	if err != nil {
		t.Fatalf("git %v failed: %v\nstdout:\n%s\nstderr:\n%s\npatch:\n%s", args, err, stdout, stderr, patch.String())
	}

	gotBytes, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("read patched target.txt: %v", err)
	}
	if !bytes.Equal(gotBytes, newBytes) {
		t.Fatalf("git apply result mismatch:\ngot:  %q\nwant: %q\npatch:\n%s", string(gotBytes), string(newBytes), patch.String())
	}
}

func TestOracleLineDiffMatrix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-algorithm-native",
		"REQ-line-diff-anchors",
		"REQ-line-diff-all-space",
		"REQ-line-diff-space-change",
		"REQ-line-diff-space-eol",
		"REQ-line-diff-cr-eol",
		"REQ-line-diff-blank",
		"REQ-line-diff-blank-context",
		"REQ-line-diff-tail",
		"REQ-line-diff-compact",
		"REQ-line-diff-context",
		"REQ-line-diff-interhunk",
		"REQ-line-diff-function-context",
		"REQ-line-diff-function-text",
		"REQ-line-diff-counts",
		"REQ-line-diff-empty",
		"REQ-line-diff-native",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)
	tmpDir := t.TempDir()
	applyDir := t.TempDir()

	commonTail := bytes.Repeat([]byte("tail_common_0123456789abcdef\n"), 200) // > 4 KiB

	corpora := []struct {
		name string
		old  []byte
		new  []byte
	}{
		{
			name: "both_empty",
			old:  nil,
			new:  nil,
		},
		{
			name: "old_empty",
			old:  nil,
			new:  []byte("alpha\nbeta\n"),
		},
		{
			name: "new_empty",
			old:  []byte("alpha\nbeta\n"),
			new:  nil,
		},
		{
			name: "identical",
			old:  []byte("alpha\nbeta\ngamma\n"),
			new:  []byte("alpha\nbeta\ngamma\n"),
		},
		{
			name: "crlf_and_incomplete_lines",
			old:  []byte("x\r\ny\nz"),
			new:  []byte("x\ny  \nz\r"),
		},
		{
			name: "indent_slider_and_functions",
			old:  []byte("func first() {\n    if a {\n        step1()\n    }\n\n    return\n}\n\nfunc second() {\n    oldCall()\n}\n"),
			new:  []byte("func first() {\n    if a {\n        step1()\n    }\n\n    if b {\n        step2()\n    }\n\n    return\n}\n\nfunc second() {\n    newCall()\n}\n"),
		},
		{
			name: "repeated_blocks_with_anchors",
			old:  []byte("header\nblock\nanchor_A\nblock\nanchor_B\nblock\nfooter\n"),
			new:  []byte("header\nblock\nanchor_B\nblock\nanchor_A\nblock\nfooter\n"),
		},
		{
			name: "blank_insertions_and_whitespace",
			old:  []byte("a  b\n\nc\n   \nd\n"),
			new:  []byte("a\tb \n\n\nc\n\nd\r\n"),
		},
		{
			name: "common_tail_over_4kib",
			old:  append([]byte("top\nold_line\n"), commonTail...),
			new:  append([]byte("top\nnew_line\n"), commonTail...),
		},
		{
			name: "separated_edits_for_interhunk",
			old:  []byte("func top() {\n    edit1_old()\n    ctx1()\n    ctx2()\n    ctx3()\n    edit2_old()\n}\n"),
			new:  []byte("func top() {\n    edit1_new()\n    ctx1()\n    ctx2()\n    ctx3()\n    edit2_new()\n}\n"),
		},
	}

	algConfigs := []struct {
		name string
		flag string
		alg  lines.Algorithm
	}{
		{name: "myers", flag: "--diff-algorithm=myers", alg: lines.Myers()},
		{name: "minimal", flag: "--diff-algorithm=minimal", alg: lines.Minimal()},
		{name: "patience", flag: "--diff-algorithm=patience", alg: lines.Patience()},
		{name: "histogram", flag: "--diff-algorithm=histogram", alg: lines.Histogram()},
	}

	wsConfigs := []struct {
		name  string
		flags []string
		ws    lines.WhitespaceFlags
	}{
		{name: "exact", flags: nil, ws: lines.WhitespaceNone},
		{name: "cr_at_eol", flags: []string{"--ignore-cr-at-eol"}, ws: lines.IgnoreCRAtEOL},
		{name: "space_at_eol", flags: []string{"--ignore-space-at-eol"}, ws: lines.IgnoreSpaceAtEOL},
		{name: "space_change", flags: []string{"-b"}, ws: lines.IgnoreSpaceChange},
		{name: "all_space", flags: []string{"-w"}, ws: lines.IgnoreAllSpace},
		{name: "blank_lines", flags: []string{"--ignore-blank-lines"}, ws: lines.IgnoreBlankLines},
		{name: "space_change_and_blank", flags: []string{"-b", "--ignore-blank-lines"}, ws: lines.IgnoreSpaceChange | lines.IgnoreBlankLines},
	}

	for _, c := range corpora {
		for _, ac := range algConfigs {
			for _, wc := range wsConfigs {
				for _, heur := range []bool{true, false} {
					for _, u := range []int{0, 3} {
						var gitArgs []string
						gitArgs = append(gitArgs, ac.flag, "-U"+strconv.Itoa(u))
						if heur {
							gitArgs = append(gitArgs, "--indent-heuristic")
						} else {
							gitArgs = append(gitArgs, "--no-indent-heuristic")
						}
						gitArgs = append(gitArgs, wc.flags...)

						oracleHunks := runGitDiffNoIndex(t, ctx, h, tmpDir, c.old, c.new, gitArgs...)
						opts := lines.DefaultOptions()
						opts.Algorithm = ac.alg
						opts.Whitespace = wc.ws
						opts.IndentHeuristic = heur
						opts.ContextLines = u
						res, err := lines.CompareBytes(ctx, c.old, c.new, opts)
						if err != nil {
							t.Fatalf("%s/%s/%s/heur=%v/U=%d: CompareBytes failed: %v",
								c.name, ac.name, wc.name, heur, u, err)
						}
						got := formatUnifiedHunks(res)

						// Empty-diff parity must match native Git across every whitespace and suppression mode.
						if (got == "") != (oracleHunks == "") {
							t.Fatalf("%s/%s/%s/heur=%v/U=%d empty-diff mismatch:\ngot:\n%s\noracle:\n%s",
								c.name, ac.name, wc.name, heur, u, got, oracleHunks)
						}

						// Displayed counts must match formatted hunk lines.
						gotAdd, gotRem := countPatchEdits(got)
						if gotAdd != res.AddedLines || gotRem != res.RemovedLines {
							t.Fatalf("%s/%s/%s: count mismatch result=(+%d/-%d) formatted=(+%d/-%d)",
								c.name, ac.name, wc.name, res.AddedLines, res.RemovedLines, gotAdd, gotRem)
						}

						// Under exact identity without suppression, native `git apply` must cleanly
						// reconstruct new bytes from old bytes using our formatted hunks.
						if wc.ws == lines.WhitespaceNone {
							verifyGitApplyRoundTrip(t, ctx, h, applyDir, c.old, c.new, got, u)
							if c.name == "indent_slider_and_functions" || c.name == "separated_edits_for_interhunk" {
								if gotHdr, wantHdr := extractHunkHeaders(got), extractHunkHeaders(oracleHunks); strings.Join(gotHdr, "\n") != strings.Join(wantHdr, "\n") {
									t.Fatalf("%s/%s/heur=%v/U=%d hunk header/heading mismatch:\ngot:  %v\nwant: %v",
										c.name, ac.name, heur, u, gotHdr, wantHdr)
								}
							}
							if ac.name == "minimal" {
								oraAdd, oraRem := countPatchEdits(oracleHunks)
								if gotAdd+gotRem != oraAdd+oraRem {
									t.Fatalf("%s/minimal/heur=%v/U=%d edit count = %d, oracle minimal = %d",
										c.name, heur, u, gotAdd+gotRem, oraAdd+oraRem)
								}
							}
						}
					}
				}
			}
		}

		// Verify --function-context (-W), --inter-hunk-context=2, and --anchored
		// apply cleanly via native git apply and match native Git hunk headers/extents.
		oracleW := runGitDiffNoIndex(t, ctx, h, tmpDir, c.old, c.new, "-W", "-U1")
		optsW := lines.DefaultOptions()
		optsW.ContextLines = 1
		optsW.FunctionContext = true
		resW, err := lines.CompareBytes(ctx, c.old, c.new, optsW)
		if err != nil {
			t.Fatalf("%s -W failed: %v", c.name, err)
		}
		gotW := formatUnifiedHunks(resW)
		if (gotW == "") != (oracleW == "") {
			t.Fatalf("%s -W empty-diff mismatch:\ngot:\n%s\noracle:\n%s", c.name, gotW, oracleW)
		}
		if c.name == "indent_slider_and_functions" || c.name == "separated_edits_for_interhunk" {
			if gotHdr, wantHdr := extractHunkHeaders(gotW), extractHunkHeaders(oracleW); strings.Join(gotHdr, "\n") != strings.Join(wantHdr, "\n") {
				t.Fatalf("%s -W hunk header mismatch:\ngot:  %v\nwant: %v", c.name, gotHdr, wantHdr)
			}
		}
		verifyGitApplyRoundTrip(t, ctx, h, applyDir, c.old, c.new, gotW, 1)

		oracleInter := runGitDiffNoIndex(t, ctx, h, tmpDir, c.old, c.new, "-U1", "--inter-hunk-context=2")
		optsInter := lines.DefaultOptions()
		optsInter.ContextLines = 1
		optsInter.InterHunkContextLines = 2
		resInter, err := lines.CompareBytes(ctx, c.old, c.new, optsInter)
		if err != nil {
			t.Fatalf("%s --inter-hunk-context failed: %v", c.name, err)
		}
		gotInter := formatUnifiedHunks(resInter)
		if (gotInter == "") != (oracleInter == "") {
			t.Fatalf("%s --inter-hunk-context empty-diff mismatch:\ngot:\n%s\noracle:\n%s", c.name, gotInter, oracleInter)
		}
		if c.name == "separated_edits_for_interhunk" {
			// Verify -U1 alone produces 2 hunks while -U1 --inter-hunk-context=2 merges into 1 matching native Git.
			optsNoInter := lines.DefaultOptions()
			optsNoInter.ContextLines = 1
			resNoInter, err := lines.CompareBytes(ctx, c.old, c.new, optsNoInter)
			if err != nil {
				t.Fatalf("%s -U1 failed: %v", c.name, err)
			}
			if len(resNoInter.Hunks) != 2 || len(resInter.Hunks) != 1 {
				t.Fatalf("%s inter-hunk merge expected 2 -> 1 hunks, got %d -> %d", c.name, len(resNoInter.Hunks), len(resInter.Hunks))
			}
			if gotHdr, wantHdr := extractHunkHeaders(gotInter), extractHunkHeaders(oracleInter); strings.Join(gotHdr, "\n") != strings.Join(wantHdr, "\n") {
				t.Fatalf("%s --inter-hunk-context header mismatch:\ngot:  %v\nwant: %v", c.name, gotHdr, wantHdr)
			}
		}
		verifyGitApplyRoundTrip(t, ctx, h, applyDir, c.old, c.new, gotInter, 1)

		optsAnchored := lines.DefaultOptions()
		optsAnchored.Algorithm = lines.Patience("anchor_A", "func ")
		resAnchored, err := lines.CompareBytes(ctx, c.old, c.new, optsAnchored)
		if err != nil {
			t.Fatalf("%s --anchored failed: %v", c.name, err)
		}
		gotAnchored := formatUnifiedHunks(resAnchored)
		verifyGitApplyRoundTrip(t, ctx, h, applyDir, c.old, c.new, gotAnchored, 3)

		if c.name == "repeated_blocks_with_anchors" {
			// Verify Patience("anchor_A") pins anchor_A as matched (context) while
			// Patience("anchor_B") pins anchor_B as matched, matching native --anchored.
			for _, tc := range []struct {
				pin   string
				other string
			}{
				{pin: "anchor_A", other: "anchor_B"},
				{pin: "anchor_B", other: "anchor_A"},
			} {
				optsPin := lines.DefaultOptions()
				optsPin.Algorithm = lines.Patience(tc.pin)
				resPin, err := lines.CompareBytes(ctx, c.old, c.new, optsPin)
				if err != nil {
					t.Fatalf("Patience(%s) failed: %v", tc.pin, err)
				}
				gotPin := formatUnifiedHunks(resPin)
				verifyGitApplyRoundTrip(t, ctx, h, applyDir, c.old, c.new, gotPin, 3)
				if strings.Contains(gotPin, "-"+tc.pin+"\n") || strings.Contains(gotPin, "+"+tc.pin+"\n") {
					t.Fatalf("Patience(%s) did not pin %s:\n%s", tc.pin, tc.pin, gotPin)
				}
				if !strings.Contains(gotPin, "-"+tc.other+"\n") || !strings.Contains(gotPin, "+"+tc.other+"\n") {
					t.Fatalf("Patience(%s) expected %s to move:\n%s", tc.pin, tc.other, gotPin)
				}
			}
		}
	}
}

func TestOracleRapidLineDiff(t *testing.T) {
	stipulate.Covers(t, "REQ-line-diff-algorithm-native", "REQ-line-diff-compact", "REQ-line-diff-native")
	ctx := context.Background()
	h := testoracle.NewHarness(t)
	tmpDir := t.TempDir()
	applyDir := t.TempDir()

	rapid.Check(t, func(rt *rapid.T) {
		oldBytes := genDiffText().Draw(rt, "old")
		newBytes := genDiffText().Draw(rt, "new")
		algIdx := rapid.IntRange(0, 3).Draw(rt, "alg")
		u := rapid.SampledFrom([]int{0, 1, 3}).Draw(rt, "u")
		interHunk := rapid.IntRange(0, 2).Draw(rt, "interHunk")
		heur := rapid.Bool().Draw(rt, "heur")

		var alg lines.Algorithm
		var algFlag string
		switch algIdx {
		case 0:
			alg = lines.Myers()
			algFlag = "--diff-algorithm=myers"
		case 1:
			alg = lines.Minimal()
			algFlag = "--diff-algorithm=minimal"
		case 2:
			alg = lines.Patience()
			algFlag = "--diff-algorithm=patience"
		case 3:
			alg = lines.Histogram()
			algFlag = "--diff-algorithm=histogram"
		}

		opts := lines.DefaultOptions()
		opts.Algorithm = alg
		opts.IndentHeuristic = heur
		opts.ContextLines = u
		opts.InterHunkContextLines = interHunk
		res, err := lines.CompareBytes(ctx, oldBytes, newBytes, opts)
		if err != nil {
			rt.Fatalf("CompareBytes failed: %v", err)
		}
		got := formatUnifiedHunks(res)
		verifyGitApplyRoundTrip(rt, ctx, h, applyDir, oldBytes, newBytes, got, u)

		if algIdx == 1 {
			gitArgs := []string{algFlag, "-U" + strconv.Itoa(u)}
			oracleHunks := runGitDiffNoIndex(rt, ctx, h, tmpDir, oldBytes, newBytes, gitArgs...)
			oraAdd, oraRem := countPatchEdits(oracleHunks)
			if res.AddedLines+res.RemovedLines != oraAdd+oraRem {
				rt.Fatalf("minimal edit count = %d, oracle = %d\nold=%q\nnew=%q\ngot:\n%s\noracle:\n%s",
					res.AddedLines+res.RemovedLines, oraAdd+oraRem, string(oldBytes), string(newBytes), got, oracleHunks)
			}
		}
	})
}
