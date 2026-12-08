//go:build gitgo_oracle

package text_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func parseOracleExitCode(t testFataller, err error, stderr []byte) int {
	t.Helper()
	if err == nil {
		return 0
	}
	const prefix = "exit status "
	msg := err.Error()
	if idx := strings.LastIndex(msg, prefix); idx >= 0 {
		code, convErr := strconv.Atoi(strings.TrimSpace(msg[idx+len(prefix):]))
		if convErr == nil {
			return code
		}
	}
	t.Fatalf("unexpected oracle execution failure: %v\nstderr: %s", err, stderr)
	return -1
}

type mergeFileOracleArgs struct {
	algFlag     string
	styleFlag   string
	modeFlag    string
	markerSize  int
	oursLabel   string
	baseLabel   string
	theirsLabel string
}

func runGitMergeFile(
	t testFataller,
	ctx context.Context,
	h *testoracle.Harness,
	dir string,
	base, ours, theirs []byte,
	cfg mergeFileOracleArgs,
) ([]byte, int) {
	t.Helper()
	oursPath := filepath.Join(dir, "ours.txt")
	basePath := filepath.Join(dir, "base.txt")
	theirsPath := filepath.Join(dir, "theirs.txt")
	if err := os.WriteFile(oursPath, ours, 0o600); err != nil {
		t.Fatalf("write ours: %v", err)
	}
	if err := os.WriteFile(basePath, base, 0o600); err != nil {
		t.Fatalf("write base: %v", err)
	}
	if err := os.WriteFile(theirsPath, theirs, 0o600); err != nil {
		t.Fatalf("write theirs: %v", err)
	}

	args := []string{"merge-file", "-p", "--diff-algorithm=" + cfg.algFlag}
	if cfg.styleFlag != "" {
		args = append(args, cfg.styleFlag)
	}
	if cfg.modeFlag != "" {
		args = append(args, cfg.modeFlag)
	}
	if cfg.markerSize > 0 {
		args = append(args, fmt.Sprintf("--marker-size=%d", cfg.markerSize))
	}
	args = append(args,
		"-L", cfg.oursLabel,
		"-L", cfg.baseLabel,
		"-L", cfg.theirsLabel,
		oursPath, basePath, theirsPath,
	)

	stdout, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:  dir,
		Args: args,
	})
	code := parseOracleExitCode(t, err, stderr)
	if code < 0 || code > 127 {
		t.Fatalf("git %v exited with error status %d\nstderr: %s", args, code, stderr)
	}
	return stdout, code
}

func TestOracleGitMergeFileMatrixAndRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-defaults",
		"REQ-merge-content-count",
		"REQ-merge-content-regions",
		"REQ-merge-content-append",
		"REQ-merge-content-refinement",
		"REQ-merge-content-profile",
		"REQ-merge-content-diff3-regions",
		"REQ-merge-content-favor",
		"REQ-merge-content-union-newline",
		"REQ-merge-content-markers",
		"REQ-merge-content-base-marker",
		"REQ-merge-content-marker-eol",
		"REQ-merge-content-final-newline",
		"REQ-merge-content-native-file",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	tmpDir := t.TempDir()

	corpora := []struct {
		name   string
		base   []byte
		ours   []byte
		theirs []byte
	}{
		{
			name:   "all_empty",
			base:   nil,
			ours:   nil,
			theirs: nil,
		},
		{
			name:   "separated_commuting_edits",
			base:   []byte("a\nb\nc\nd\ne\n"),
			ours:   []byte("A_OURS\nb\nc\nd\ne\n"),
			theirs: []byte("a\nb\nc\nd\nE_THEIRS\n"),
		},
		{
			name:   "punctuation_4_line_gap_coalesced_in_standalone",
			base:   []byte("old1\nold2\n"),
			ours:   []byte("OURS_1\n}\n{\n---\n;\nOURS_2\n"),
			theirs: []byte("THEIRS_1\n}\n{\n---\n;\nTHEIRS_2\n"),
		},
		{
			name:   "alphanumeric_5_line_gap_split_into_2_conflicts",
			base:   []byte("old1\nold2\n"),
			ours:   []byte("OURS_1\nsame1\nsame2\nsame3\nsame4\nsame5\nOURS_2\n"),
			theirs: []byte("THEIRS_1\nsame1\nsame2\nsame3\nsame4\nsame5\nTHEIRS_2\n"),
		},
		{
			name:   "crlf_all_three_sides",
			base:   []byte("hdr\r\norig\r\nftr\r\n"),
			ours:   []byte("hdr\r\nours\r\nftr\r\n"),
			theirs: []byte("hdr\r\ntheirs\r\nftr\r\n"),
		},
		{
			name:   "mixed_lf_base_crlf_postimages_uses_lf_markers",
			base:   []byte("hdr\norig\n"),
			ours:   []byte("hdr\r\nours\r\n"),
			theirs: []byte("hdr\r\ntheirs\r\n"),
		},
		{
			name:   "incomplete_final_lines_in_conflicts_and_tail",
			base:   []byte("top\nmid\ntail_no_lf"),
			ours:   []byte("OURS_TOP\nmid\ntail_no_lf"),
			theirs: []byte("THEIRS_TOP\nmid\ntail_no_lf"),
		},
		{
			name:   "incomplete_conflict_at_eof",
			base:   []byte("hdr\r\nbase_eof"),
			ours:   []byte("hdr\r\nours_eof"),
			theirs: []byte("hdr\r\ntheirs_eof"),
		},
	}

	algs := []struct {
		flag string
		alg  lines.Algorithm
	}{
		{flag: "myers", alg: lines.Myers()},
		{flag: "minimal", alg: lines.Minimal()},
		{flag: "patience", alg: lines.Patience()},
		{flag: "histogram", alg: lines.Histogram()},
	}

	styles := []struct {
		flag  string
		style text.ConflictStyle
	}{
		{flag: "", style: text.StyleMerge},
		{flag: "--diff3", style: text.StyleDiff3},
		{flag: "--zdiff3", style: text.StyleZDiff3},
	}

	modes := []struct {
		flag    string
		favor   text.Favor
		isUnion bool
	}{
		{flag: "", favor: text.FavorNone},
		{flag: "--ours", favor: text.FavorOurs},
		{flag: "--theirs", favor: text.FavorTheirs},
		{flag: "--union", isUnion: true},
	}

	for _, corp := range corpora {
		for _, alg := range algs {
			for _, st := range styles {
				for _, md := range modes {
					markerSize := 7
					oursLbl, baseLbl, theirsLbl := "ours-lbl", "base-lbl", "theirs-lbl"
					if st.style == text.StyleZDiff3 && md.flag == "" {
						markerSize = 9
						oursLbl, baseLbl, theirsLbl = "", "", ""
					}
					wantBytes, wantExit := runGitMergeFile(t, ctx, h, tmpDir, corp.base, corp.ours, corp.theirs, mergeFileOracleArgs{
						algFlag:     alg.flag,
						styleFlag:   st.flag,
						modeFlag:    md.flag,
						markerSize:  markerSize,
						oursLabel:   oursLbl,
						baseLabel:   baseLbl,
						theirsLabel: theirsLbl,
					})

					opts := text.DefaultOptions()
					opts.Profile = text.ProfileStandalone
					opts.Algorithm = alg.alg
					opts.Style = st.style
					opts.MarkerSize = markerSize
					opts.Favor = md.favor
					if md.isUnion {
						opts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("union")})
					}

					got, err := text.Merge(ctx, opts, text.Request{
						Base:        corp.base,
						Ours:        corp.ours,
						Theirs:      corp.theirs,
						Path:        "file.txt",
						OursLabel:   oursLbl,
						BaseLabel:   baseLbl,
						TheirsLabel: theirsLbl,
					})
					if err != nil {
						t.Fatalf("%s/%s/%v/%s: Merge failed: %v", corp.name, alg.flag, st.style, md.flag, err)
					}
					if !bytes.Equal(got.Content, wantBytes) {
						t.Fatalf("%s/%s/%v/%s: byte mismatch:\ngot:\n%q\nwant:\n%q",
							corp.name, alg.flag, st.style, md.flag, got.Content, wantBytes)
					}
					capped := min(got.ConflictCount, 127)
					if capped != wantExit {
						t.Fatalf("%s/%s/%v/%s: capped conflict count = %d (uncapped=%d), want exit %d",
							corp.name, alg.flag, st.style, md.flag, capped, got.ConflictCount, wantExit)
					}
				}
			}
		}
	}

	// Verify empty-base CRLF add/add matches git merge-file on --ours/--theirs/--union
	// (when complete lines are given) and uses CRLF markers per REQ-merge-content-marker-eol
	// on default/diff3/zdiff3.
	for _, alg := range algs {
		for _, st := range styles {
			for _, md := range modes {
				opts := text.DefaultOptions()
				opts.Profile = text.ProfileStandalone
				opts.Algorithm = alg.alg
				opts.Style = st.style
				opts.Favor = md.favor
				if md.isUnion {
					opts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("union")})
				}
				got, err := text.Merge(ctx, opts, text.Request{
					Base:        nil,
					Ours:        []byte("ours\r\n"),
					Theirs:      []byte("theirs\r\n"),
					Path:        "add_add_crlf.txt",
					OursLabel:   "ours-lbl",
					BaseLabel:   "base-lbl",
					TheirsLabel: "theirs-lbl",
				})
				if err != nil {
					t.Fatalf("empty_base_crlf/%s/%v/%s: Merge failed: %v", alg.flag, st.style, md.flag, err)
				}
				if md.favor != text.FavorNone || md.isUnion {
					wantBytes, wantExit := runGitMergeFile(t, ctx, h, tmpDir, nil, []byte("ours\r\n"), []byte("theirs\r\n"), mergeFileOracleArgs{
						algFlag:     alg.flag,
						styleFlag:   st.flag,
						modeFlag:    md.flag,
						markerSize:  7,
						oursLabel:   "ours-lbl",
						baseLabel:   "base-lbl",
						theirsLabel: "theirs-lbl",
					})
					if wantExit != 0 || !got.Clean || !bytes.Equal(got.Content, wantBytes) {
						t.Fatalf("empty_base_crlf/%s/%v/%s: got=(clean=%v, %q), want=(exit=%d, %q)",
							alg.flag, st.style, md.flag, got.Clean, got.Content, wantExit, wantBytes)
					}
					continue
				}
				if got.ConflictCount != 1 {
					t.Fatalf("empty_base_crlf/%s/%v: ConflictCount = %d, want 1", alg.flag, st.style, got.ConflictCount)
				}
				verifyRenderedConflicts(t, nil, []byte("ours\r\n"), []byte("theirs\r\n"), got, st.style, 7, "ours-lbl", "base-lbl", "theirs-lbl")
				if !strings.Contains(string(got.Content), "<<<<<<< ours-lbl\r\n") {
					t.Fatalf("empty_base_crlf/%s/%v: expected CRLF conflict markers, got %q", alg.flag, st.style, got.Content)
				}
			}
		}
	}
	// Union with empty base and incomplete CRLF ours terminates ours with CRLF per
	// REQ-merge-content-union-newline + REQ-merge-content-marker-eol.
	{
		uOpts := text.DefaultOptions()
		uOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("union")})
		gotU, err := text.Merge(ctx, uOpts, text.Request{
			Base:   nil,
			Ours:   []byte("ours\r\nno_lf"),
			Theirs: []byte("theirs\r\n"),
			Path:   "add_add_crlf_union.txt",
		})
		if err != nil || !gotU.Clean || string(gotU.Content) != "ours\r\nno_lf\r\ntheirs\r\n" {
			t.Fatalf("empty_base_crlf_union = (clean=%v, %q, err=%v), want %q",
				gotU.Clean, gotU.Content, err, "ours\r\nno_lf\r\ntheirs\r\n")
		}
	}

	// Verify uncapped conflict count > 127 while native git merge-file caps exit status at 127!
	var b130, o130, t130 strings.Builder
	for i := range 130 {
		fmt.Fprintf(&b130, "base_%d\nsameA_%d\nsameB_%d\nsameC_%d\nsameD_%d\n", i, i, i, i, i)
		fmt.Fprintf(&o130, "OURS_%d\nsameA_%d\nsameB_%d\nsameC_%d\nsameD_%d\n", i, i, i, i, i)
		fmt.Fprintf(&t130, "THEIRS_%d\nsameA_%d\nsameB_%d\nsameC_%d\nsameD_%d\n", i, i, i, i, i)
	}
	want130, exit130 := runGitMergeFile(t, ctx, h, tmpDir, []byte(b130.String()), []byte(o130.String()), []byte(t130.String()), mergeFileOracleArgs{
		algFlag:     "histogram",
		markerSize:  7,
		oursLabel:   "O",
		baseLabel:   "B",
		theirsLabel: "T",
	})
	got130, err := text.Merge(ctx, text.DefaultOptions(), text.Request{
		Base:        []byte(b130.String()),
		Ours:        []byte(o130.String()),
		Theirs:      []byte(t130.String()),
		Path:        "many.txt",
		OursLabel:   "O",
		BaseLabel:   "B",
		TheirsLabel: "T",
	})
	if err != nil {
		t.Fatalf("130-conflict Merge failed: %v", err)
	}
	if exit130 != 127 || got130.ConflictCount != 130 || !bytes.Equal(got130.Content, want130) {
		t.Fatalf("130-conflict mismatch: exit=%d uncapped=%d equalBytes=%v",
			exit130, got130.ConflictCount, bytes.Equal(got130.Content, want130))
	}

	// Differential rapid property test against git merge-file -p on arbitrary
	// three-way inputs: checks exact parity on unambiguous clean/identity cases,
	// favor/union clean settlement parity, and full conflict-marker structural
	// & range invariants across all algorithms, styles, modes, and marker sizes.
	rapidDir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		sample := genThreeWaySample().Draw(rt, "sample")
		algIdx := rapid.IntRange(0, len(algs)-1).Draw(rt, "alg")
		stIdx := rapid.IntRange(0, len(styles)-1).Draw(rt, "style")
		mdIdx := rapid.IntRange(0, len(modes)-1).Draw(rt, "mode")
		marker := rapid.IntRange(5, 10).Draw(rt, "marker")

		wantB, wantCode := runGitMergeFile(rt, ctx, h, rapidDir, sample.Base, sample.Ours, sample.Theirs, mergeFileOracleArgs{
			algFlag:     algs[algIdx].flag,
			styleFlag:   styles[stIdx].flag,
			modeFlag:    modes[mdIdx].flag,
			markerSize:  marker,
			oursLabel:   "ours",
			baseLabel:   "base",
			theirsLabel: "theirs",
		})

		opts := text.DefaultOptions()
		opts.Algorithm = algs[algIdx].alg
		opts.Style = styles[stIdx].style
		opts.MarkerSize = marker
		opts.Favor = modes[mdIdx].favor
		if modes[mdIdx].isUnion {
			opts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("union")})
		}

		req := text.Request{
			Base:        sample.Base,
			Ours:        sample.Ours,
			Theirs:      sample.Theirs,
			Path:        "rapid.txt",
			OursLabel:   "ours",
			BaseLabel:   "base",
			TheirsLabel: "theirs",
		}
		gotRes, err := text.Merge(ctx, opts, req)
		if err != nil {
			rt.Fatalf("Merge failed: %v", err)
		}
		assertValidResultInvariants(rt, req, gotRes)

		if modes[mdIdx].favor != text.FavorNone || modes[mdIdx].isUnion {
			if !gotRes.Clean || wantCode != 0 {
				rt.Fatalf("favor/union expected clean: gotClean=%v wantCode=%d", gotRes.Clean, wantCode)
			}
		}

		// Exact byte parity with native git merge-file whenever inputs satisfy an
		// unambiguous clean-merge identity (one side unchanged or both sides equal).
		if bytes.Equal(sample.Ours, sample.Base) ||
			bytes.Equal(sample.Theirs, sample.Base) ||
			bytes.Equal(sample.Ours, sample.Theirs) {
			if !gotRes.Clean || wantCode != 0 || !bytes.Equal(gotRes.Content, wantB) {
				rt.Fatalf("identity clean-merge mismatch:\nbase=%q\nours=%q\ntheirs=%q\ngot=(clean=%v,%q)\nwant=(code=%d,%q)",
					sample.Base, sample.Ours, sample.Theirs, gotRes.Clean, gotRes.Content, wantCode, wantB)
			}
		}

		verifyRenderedConflicts(rt, sample.Base, sample.Ours, sample.Theirs, gotRes, styles[stIdx].style, marker, "ours", "base", "theirs")
	})

	// Structured unambiguous rapid differential test: unique anchor blocks frame
	// separated edits and isolated conflicts so native git merge-file and git-go
	// must agree byte-for-byte across all algorithms, styles, modes, and markers.
	rapid.Check(t, func(rt *rapid.T) {
		eol := "\n"
		if rapid.IntRange(0, 3).Draw(rt, "crlf") == 0 {
			eol = "\r\n"
		}
		nSeg := rapid.IntRange(1, 5).Draw(rt, "nSeg")
		var baseBuf, oursBuf, theirsBuf strings.Builder
		// Leading anchor guarantees base is non-empty with consistent EOL.
		baseBuf.WriteString("ANCHOR_HEAD" + eol)
		oursBuf.WriteString("ANCHOR_HEAD" + eol)
		theirsBuf.WriteString("ANCHOR_HEAD" + eol)

		for i := range nSeg {
			kind := rapid.IntRange(0, 4).Draw(rt, fmt.Sprintf("seg_%d", i))
			bLine := fmt.Sprintf("base_seg_%d%s", i, eol)
			oLine := fmt.Sprintf("ours_seg_%d%s", i, eol)
			tLine := fmt.Sprintf("theirs_seg_%d%s", i, eol)
			switch kind {
			case 0: // unchanged
				baseBuf.WriteString(bLine)
				oursBuf.WriteString(bLine)
				theirsBuf.WriteString(bLine)
			case 1: // ours-only edit
				baseBuf.WriteString(bLine)
				oursBuf.WriteString(oLine)
				theirsBuf.WriteString(bLine)
			case 2: // theirs-only edit
				baseBuf.WriteString(bLine)
				oursBuf.WriteString(bLine)
				theirsBuf.WriteString(tLine)
			case 3: // equal edit
				baseBuf.WriteString(bLine)
				oursBuf.WriteString(oLine)
				theirsBuf.WriteString(oLine)
			case 4: // isolated conflict
				baseBuf.WriteString(bLine)
				oursBuf.WriteString(oLine)
				theirsBuf.WriteString(tLine)
			}
			// 4 unique alphanumeric anchor lines prevent any heuristic coalescing difference.
			for k := range 4 {
				anc := fmt.Sprintf("ANCHOR_%d_%d%s", i, k, eol)
				baseBuf.WriteString(anc)
				oursBuf.WriteString(anc)
				theirsBuf.WriteString(anc)
			}
		}

		algIdx := rapid.IntRange(0, len(algs)-1).Draw(rt, "alg")
		stIdx := rapid.IntRange(0, len(styles)-1).Draw(rt, "style")
		mdIdx := rapid.IntRange(0, len(modes)-1).Draw(rt, "mode")
		marker := rapid.IntRange(5, 10).Draw(rt, "marker")

		baseBytes := []byte(baseBuf.String())
		oursBytes := []byte(oursBuf.String())
		theirsBytes := []byte(theirsBuf.String())

		wantB, wantCode := runGitMergeFile(rt, ctx, h, rapidDir, baseBytes, oursBytes, theirsBytes, mergeFileOracleArgs{
			algFlag:     algs[algIdx].flag,
			styleFlag:   styles[stIdx].flag,
			modeFlag:    modes[mdIdx].flag,
			markerSize:  marker,
			oursLabel:   "ours",
			baseLabel:   "base",
			theirsLabel: "theirs",
		})

		opts := text.DefaultOptions()
		opts.Algorithm = algs[algIdx].alg
		opts.Style = styles[stIdx].style
		opts.MarkerSize = marker
		opts.Favor = modes[mdIdx].favor
		if modes[mdIdx].isUnion {
			opts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("union")})
		}

		gotRes, err := text.Merge(ctx, opts, text.Request{
			Base:        baseBytes,
			Ours:        oursBytes,
			Theirs:      theirsBytes,
			Path:        "structured.txt",
			OursLabel:   "ours",
			BaseLabel:   "base",
			TheirsLabel: "theirs",
		})
		if err != nil {
			rt.Fatalf("structured Merge failed: %v", err)
		}
		if !bytes.Equal(gotRes.Content, wantB) || min(gotRes.ConflictCount, 127) != wantCode {
			rt.Fatalf("structured byte parity mismatch:\ngot=(count=%d,%q)\nwant=(code=%d,%q)",
				gotRes.ConflictCount, gotRes.Content, wantCode, wantB)
		}
	})
}

func formatMarkerLine(ch byte, size int, label, eol string) string {
	if label == "" {
		return strings.Repeat(string(ch), size) + eol
	}
	return strings.Repeat(string(ch), size) + " " + label + eol
}

func formatPortionLines(ls []lines.Line, r lines.Range, eol string) string {
	part := ls[r.Start:r.End()]
	if len(part) == 0 {
		return ""
	}
	var b strings.Builder
	for _, l := range part {
		b.WriteString(l.Raw)
	}
	if !part[len(part)-1].HasFinalLF() {
		b.WriteString(eol)
	}
	return b.String()
}

// specMarkerEOL computes the expected conflict-marker line ending independently
// of text.MarkerEOL from REQ-merge-content-marker-eol.
func specMarkerEOL(baseLines, oursLines, theirsLines []lines.Line, oursStart, theirsStart int) string {
	probe := func(ls []lines.Line, idx int) string {
		if len(ls) == 0 {
			return ""
		}
		if idx < 0 {
			idx = 0
		}
		if idx >= len(ls) {
			idx = len(ls) - 1
		}
		raw := ls[idx].Raw
		if !strings.HasSuffix(raw, "\n") {
			if idx == 0 {
				return ""
			}
			raw = ls[idx-1].Raw
		}
		if strings.HasSuffix(raw, "\r\n") {
			return "\r\n"
		}
		if strings.HasSuffix(raw, "\n") {
			return "\n"
		}
		return ""
	}
	sawCRLF := false
	for _, obs := range []string{
		probe(oursLines, max(0, oursStart)-1),
		probe(theirsLines, max(0, theirsStart)-1),
		probe(baseLines, 0),
	} {
		if obs == "\n" {
			return "\n"
		}
		if obs == "\r\n" {
			sawCRLF = true
		}
	}
	if sawCRLF {
		return "\r\n"
	}
	return "\n"
}

// verifyRenderedConflicts parses conflict blocks directly from res.Content and
// verifies that marker syntax, marker EOLs, labels, base/ours/theirs slices,
// and Result line ranges match res.Conflicts exactly, with zero stray markers
// outside conflict blocks.
func verifyRenderedConflicts(
	t testFataller,
	base, ours, theirs []byte,
	res text.Result,
	style text.ConflictStyle,
	markerSize int,
	oursLabel, baseLabel, theirsLabel string,
) {
	t.Helper()
	baseLines := lines.SplitLines(base)
	oursLines := lines.SplitLines(ours)
	theirsLines := lines.SplitLines(theirs)
	resLines := lines.SplitLines(res.Content)

	openPrefix := strings.Repeat("<", markerSize)
	basePrefix := strings.Repeat("|", markerSize)
	sepPrefix := strings.Repeat("=", markerSize)
	closePrefix := strings.Repeat(">", markerSize)

	inConflict := make([]bool, len(resLines))
	for i, c := range res.Conflicts {
		eol := specMarkerEOL(baseLines, oursLines, theirsLines, c.Ours.Start, c.Theirs.Start)
		var want strings.Builder
		want.WriteString(formatMarkerLine('<', markerSize, oursLabel, eol))
		want.WriteString(formatPortionLines(oursLines, c.Ours, eol))
		if style == text.StyleDiff3 || style == text.StyleZDiff3 {
			want.WriteString(formatMarkerLine('|', markerSize, baseLabel, eol))
			want.WriteString(formatPortionLines(baseLines, c.Base, eol))
		}
		want.WriteString(formatMarkerLine('=', markerSize, "", eol))
		want.WriteString(formatPortionLines(theirsLines, c.Theirs, eol))
		want.WriteString(formatMarkerLine('>', markerSize, theirsLabel, eol))

		got := joinLines(resLines[c.Result.Start:c.Result.End()])
		if got != want.String() {
			t.Fatalf("conflict[%d] rendered block mismatch:\ngot:\n%q\nwant:\n%q", i, got, want.String())
		}
		for ln := c.Result.Start; ln < c.Result.End(); ln++ {
			inConflict[ln] = true
		}
	}

	// No stray conflict markers may appear outside recorded Conflict ranges.
	for ln, l := range resLines {
		if inConflict[ln] {
			continue
		}
		if strings.HasPrefix(l.Raw, openPrefix) ||
			strings.HasPrefix(l.Raw, basePrefix) ||
			strings.HasPrefix(l.Raw, sepPrefix) ||
			strings.HasPrefix(l.Raw, closePrefix) {
			t.Fatalf("stray conflict marker outside res.Conflicts at line %d: %q", ln, l.Raw)
		}
	}
}

func runGit(t testing.TB, ctx context.Context, h *testoracle.Harness, dir string, args ...string) string {
	t.Helper()
	stdout, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:  dir,
		Args: args,
	})
	if err != nil {
		t.Fatalf("git %v failed: %v\nstdout: %s\nstderr: %s", args, err, stdout, stderr)
	}
	return strings.TrimSpace(string(stdout))
}

func runGitMergeTreeFileBlob(
	t testing.TB,
	ctx context.Context,
	h *testoracle.Harness,
	baseContent, oursContent, theirsContent []byte,
	gitattributes string,
	configs map[string]string,
	extraArgs ...string,
) []byte {
	t.Helper()
	repoDir := t.TempDir()
	runGit(t, ctx, h, repoDir, "init", "-q", "-b", "main")

	writeStep := func(content []byte) {
		if gitattributes != "" {
			if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte(gitattributes), 0o600); err != nil {
				t.Fatalf("write .gitattributes: %v", err)
			}
			runGit(t, ctx, h, repoDir, "add", ".gitattributes")
		}
		if err := os.WriteFile(filepath.Join(repoDir, "target"), content, 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		runGit(t, ctx, h, repoDir, "add", "target")
	}

	writeStep(baseContent)
	runGit(t, ctx, h, repoDir, "commit", "-q", "-m", "base")
	baseOID := runGit(t, ctx, h, repoDir, "rev-parse", "HEAD")

	runGit(t, ctx, h, repoDir, "checkout", "-q", "-b", "ours", baseOID)
	writeStep(oursContent)
	runGit(t, ctx, h, repoDir, "commit", "-q", "--allow-empty", "-m", "ours")

	runGit(t, ctx, h, repoDir, "checkout", "-q", "-b", "theirs", baseOID)
	writeStep(theirsContent)
	runGit(t, ctx, h, repoDir, "commit", "-q", "--allow-empty", "-m", "theirs")

	args := []string{"merge-tree", "--write-tree"}
	args = append(args, extraArgs...)
	args = append(args, "ours", "theirs")
	stdout, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:     repoDir,
		Configs: configs,
		Args:    args,
	})
	code := parseOracleExitCode(t, err, stderr)
	if code != 0 && code != 1 {
		t.Fatalf("git %v exited %d\nstderr: %s", args, code, stderr)
	}
	linesOut := strings.Split(strings.TrimSpace(string(stdout)), "\n")
	treeOID := strings.TrimSpace(linesOut[0])

	blobOut, blobErr, bErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: []string{"cat-file", "blob", treeOID + ":target"},
	})
	if bErr != nil {
		t.Fatalf("cat-file blob %s:target failed: %v\nstderr: %s", treeOID, bErr, blobErr)
	}
	return blobOut
}

func TestOracleGitMergeTreeLowLevelAndVirtualAncestor(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-profile",
		"REQ-merge-content-unchanged-script",
		"REQ-merge-content-inner-favor",
		"REQ-merge-content-inner-resolvers",
		"REQ-merge-content-binary-decision",
		"REQ-merge-content-binary",
		"REQ-merge-content-union-driver",
		"REQ-merge-content-marker-attribute",
		"REQ-merge-content-native-tree",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	// 1. Tree profile vs standalone profile on 4-line punctuation-only gap:
	// ProfileTree preserves 2 separate conflicts across punctuation-only separators.
	bPunct := []byte("old1\nold2\n")
	oPunct := []byte("OURS_1\n}\n{\n---\n;\nOURS_2\n")
	tPunct := []byte("THEIRS_1\n}\n{\n---\n;\nTHEIRS_2\n")
	wantTreePunct := runGitMergeTreeFileBlob(t, ctx, h, bPunct, oPunct, tPunct, "", nil)

	treeOpts := text.DefaultOptions()
	treeOpts.Profile = text.ProfileTree
	gotTreePunct, err := text.Merge(ctx, treeOpts, text.Request{
		Base:        bPunct,
		Ours:        oPunct,
		Theirs:      tPunct,
		Path:        "target",
		OursLabel:   "ours",
		TheirsLabel: "theirs",
	})
	if err != nil {
		t.Fatalf("ProfileTree Merge failed: %v", err)
	}
	if gotTreePunct.ConflictCount != 2 || !bytes.Equal(gotTreePunct.Content, wantTreePunct) {
		t.Fatalf("ProfileTree mismatch against git merge-tree:\ngot (%d):\n%s\nwant:\n%s",
			gotTreePunct.ConflictCount, gotTreePunct.Content, wantTreePunct)
	}

	// 2. Whitespace options (-Xignore-space-change, -Xignore-all-space, -Xignore-space-at-eol, -Xignore-cr-at-eol).
	wsCases := []struct {
		xarg string
		flag lines.WhitespaceFlags
		base []byte
		ours []byte
		thrs []byte
	}{
		{
			xarg: "-Xignore-space-change",
			flag: lines.IgnoreSpaceChange,
			base: []byte("a  1\nchange\nc  2\n"),
			ours: []byte("a   1\nSAME  X\nc\t2\n"),
			thrs: []byte("a 1\nSAME\tX\nOTHER\n"),
		},
		{
			xarg: "-Xignore-all-space",
			flag: lines.IgnoreAllSpace,
			base: []byte("hello world\nkeep\n"),
			ours: []byte("helloworld\nkeep\n"),
			thrs: []byte("hello   world\nMOD\n"),
		},
		{
			xarg: "-Xignore-space-at-eol",
			flag: lines.IgnoreSpaceAtEOL,
			base: []byte("line1\nline2\n"),
			ours: []byte("line1   \nOURS2\n"),
			thrs: []byte("line1\t\nline2\n"),
		},
		{
			xarg: "-Xignore-cr-at-eol",
			flag: lines.IgnoreCRAtEOL,
			base: []byte("line1\nline2\n"),
			ours: []byte("line1\r\nOURS2\r\n"),
			thrs: []byte("line1\r\nline2\r\n"),
		},
	}
	for _, tc := range wsCases {
		wantWS := runGitMergeTreeFileBlob(t, ctx, h, tc.base, tc.ours, tc.thrs, "", nil, tc.xarg)
		opts := text.DefaultOptions()
		opts.Profile = text.ProfileTree
		opts.Identity = lines.WhitespaceIdentity(tc.flag)
		gotWS, err := text.Merge(ctx, opts, text.Request{
			Base:        tc.base,
			Ours:        tc.ours,
			Theirs:      tc.thrs,
			Path:        "target",
			OursLabel:   "ours",
			TheirsLabel: "theirs",
		})
		if err != nil {
			t.Fatalf("%s Merge failed: %v", tc.xarg, err)
		}
		if !bytes.Equal(gotWS.Content, wantWS) {
			t.Fatalf("%s mismatch:\ngot:\n%q\nwant:\n%q", tc.xarg, gotWS.Content, wantWS)
		}
	}

	// 3. Binary NUL content + union binary fallback ignoring -Xtheirs + conflict-marker-size attributes.
	bBin := []byte("base\x00content")
	oBin := []byte("ours\x00content")
	tBin := []byte("theirs\x00content")

	wantBinTheirs := runGitMergeTreeFileBlob(t, ctx, h, bBin, oBin, tBin, "", nil, "-Xtheirs")
	binTheirsOpts := text.DefaultOptions()
	binTheirsOpts.Profile = text.ProfileTree
	binTheirsOpts.Favor = text.FavorTheirs
	gotBinTheirs, err := text.Merge(ctx, binTheirsOpts, text.Request{Base: bBin, Ours: oBin, Theirs: tBin, Path: "target"})
	if err != nil || !bytes.Equal(gotBinTheirs.Content, wantBinTheirs) {
		t.Fatalf("binary -Xtheirs mismatch: got=%q want=%q err=%v", gotBinTheirs.Content, wantBinTheirs, err)
	}

	// Under `target merge=union` AND `-Xtheirs`, NUL binary input falls back to binary with FavorNone -> keeps OURS!
	wantUnionBin := runGitMergeTreeFileBlob(t, ctx, h, bBin, oBin, tBin, "target merge=union\n", nil, "-Xtheirs")
	unionBinOpts := text.DefaultOptions()
	unionBinOpts.Profile = text.ProfileTree
	unionBinOpts.Favor = text.FavorTheirs
	unionBinOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("union")})
	gotUnionBin, err := text.Merge(ctx, unionBinOpts, text.Request{Base: bBin, Ours: oBin, Theirs: tBin, Path: "target"})
	if err != nil || !bytes.Equal(gotUnionBin.Content, wantUnionBin) {
		t.Fatalf("merge=union binary fallback mismatch: got=%q want=%q err=%v", gotUnionBin.Content, wantUnionBin, err)
	}

	// `conflict-marker-size` attribute values: positive (9), zero (0 -> 7), negative (-5 -> 7), invalid (bogus -> 7).
	for _, rawAttr := range []string{"9", "0", "-5", "bogus"} {
		wantAttr := runGitMergeTreeFileBlob(
			t, ctx, h,
			[]byte("base\n"), []byte("ours\n"), []byte("theirs\n"),
			"target conflict-marker-size="+rawAttr+"\n",
			map[string]string{"merge.conflictStyle": "zdiff3"},
		)
		parsedSize, _ := text.ParseMarkerSizeAttribute("target", rawAttr)
		attrOpts := text.DefaultOptions()
		attrOpts.Profile = text.ProfileTree
		attrOpts.Style = text.StyleZDiff3
		attrOpts.Attributes = text.StaticAttributes(text.PathAttributes{MarkerSize: parsedSize})
		// Base label in git merge-tree for single base commit: extract from wantAttr's ||||||| line to compare exact marker formatting.
		var baseLbl string
		for _, ln := range strings.Split(string(wantAttr), "\n") {
			if idx := strings.Index(ln, "| "); idx >= 0 && strings.HasPrefix(ln, "|||||||") {
				baseLbl = ln[idx+2:]
				break
			}
		}
		gotAttr, err := text.Merge(ctx, attrOpts, text.Request{
			Base:        []byte("base\n"),
			Ours:        []byte("ours\n"),
			Theirs:      []byte("theirs\n"),
			Path:        "target",
			BaseLabel:   baseLbl,
			OursLabel:   "ours",
			TheirsLabel: "theirs",
		})
		if err != nil || !bytes.Equal(gotAttr.Content, wantAttr) {
			t.Fatalf("conflict-marker-size=%s mismatch:\ngot:\n%s\nwant:\n%s", rawAttr, gotAttr.Content, wantAttr)
		}
	}

	// 4. Criss-cross merge with virtual ancestor (Inner=true, Depth=1, ExtraMarkerSize=2, FavorOurs suppressed in inner merge!):
	ccDir := t.TempDir()
	runGit(t, ctx, h, ccDir, "init", "-q", "-b", "main")
	writeFileAndCommit := func(content, msg string) string {
		if err := os.WriteFile(filepath.Join(ccDir, "target"), []byte(content), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		runGit(t, ctx, h, ccDir, "add", "target")
		runGit(t, ctx, h, ccDir, "commit", "-q", "-m", msg)
		return runGit(t, ctx, h, ccDir, "rev-parse", "HEAD")
	}

	rootOID := writeFileAndCommit("root\n", "root")
	runGit(t, ctx, h, ccDir, "checkout", "-q", "-b", "b1", rootOID)
	b1OID := writeFileAndCommit("base1\n", "b1")
	runGit(t, ctx, h, ccDir, "checkout", "-q", "-b", "b2", rootOID)
	b2OID := writeFileAndCommit("base2\n", "b2")

	// Merge b1 and b2 in criss-cross fashion to create two merge bases (b1 and b2) for head1 and head2.
	runGit(t, ctx, h, ccDir, "checkout", "-q", "-b", "head1", b1OID)
	runGit(t, ctx, h, ccDir, "merge", "-q", "-s", "ours", "-m", "h1", b2OID)
	if err := os.WriteFile(filepath.Join(ccDir, "target"), []byte("HEAD1_LINE\n"), 0o600); err != nil {
		t.Fatalf("write head1: %v", err)
	}
	runGit(t, ctx, h, ccDir, "commit", "-q", "-a", "--amend", "-m", "h1")

	runGit(t, ctx, h, ccDir, "checkout", "-q", "-b", "head2", b2OID)
	runGit(t, ctx, h, ccDir, "merge", "-q", "-s", "ours", "-m", "h2", b1OID)
	if err := os.WriteFile(filepath.Join(ccDir, "target"), []byte("HEAD2_LINE\n"), 0o600); err != nil {
		t.Fatalf("write head2: %v", err)
	}
	runGit(t, ctx, h, ccDir, "commit", "-q", "-a", "--amend", "-m", "h2")

	// Run git merge-tree --write-tree with diff3 so the virtual-base content (with inner 9-char markers!) is visible inside ||||||| merged common ancestors!
	mtOut, mtErr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:     ccDir,
		Configs: map[string]string{"merge.conflictStyle": "diff3"},
		Args:    []string{"merge-tree", "--write-tree", "head1", "head2"},
	})
	if code := parseOracleExitCode(t, err, mtErr); code != 1 {
		t.Fatalf("criss-cross merge-tree exit=%d, want 1\nstderr: %s", code, mtErr)
	}
	ccTreeOID := strings.TrimSpace(strings.Split(strings.TrimSpace(string(mtOut)), "\n")[0])
	wantCCBlob, ccBlobErr, bErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  ccDir,
		Args: []string{"cat-file", "blob", ccTreeOID + ":target"},
	})
	if bErr != nil {
		t.Fatalf("cat-file criss-cross blob: %v (%s)", bErr, ccBlobErr)
	}

	// Extract the exact abbreviated rootOID base label used by git in the inner diff3 marker (`||||||||| <abbrev>`).
	var innerRootAbbrev string
	for _, ln := range strings.Split(string(wantCCBlob), "\n") {
		if strings.HasPrefix(ln, "||||||||| ") {
			innerRootAbbrev = strings.TrimPrefix(ln, "||||||||| ")
			break
		}
	}
	// Check which order git folded (b1, b2) vs (b2, b1) from the inner first line after `<<<<<<<<< Temporary merge branch 1`.
	innerB1, innerB2 := []byte("base1\n"), []byte("base2\n")
	if strings.Contains(string(wantCCBlob), "<<<<<<<<< Temporary merge branch 1\nbase2\n") {
		innerB1, innerB2 = []byte("base2\n"), []byte("base1\n")
	}

	ccOpts := text.DefaultOptions()
	ccOpts.Profile = text.ProfileTree
	ccOpts.Style = text.StyleDiff3

	// Step 1: Inner virtual-base content merge at Depth=1, Inner=true, ExtraMarkerSize=2!
	virtualBaseRes, err := text.Merge(ctx, ccOpts, text.Request{
		Base:            []byte("root\n"),
		Ours:            innerB1,
		Theirs:          innerB2,
		Path:            "target",
		BaseLabel:       innerRootAbbrev,
		OursLabel:       "Temporary merge branch 1",
		TheirsLabel:     "Temporary merge branch 2",
		Inner:           true,
		Depth:           1,
		ExtraMarkerSize: 2,
	})
	if err != nil {
		t.Fatalf("inner virtual base merge failed: %v", err)
	}

	// Step 2: Outer merge using virtualBaseRes.Content as Base!
	outerCCRes, err := text.Merge(ctx, ccOpts, text.Request{
		Base:        virtualBaseRes.Content,
		Ours:        []byte("HEAD1_LINE\n"),
		Theirs:      []byte("HEAD2_LINE\n"),
		Path:        "target",
		BaseLabel:   "merged common ancestors",
		OursLabel:   "head1",
		TheirsLabel: "head2",
	})
	if err != nil {
		t.Fatalf("outer criss-cross merge failed: %v", err)
	}
	if !bytes.Equal(outerCCRes.Content, wantCCBlob) {
		t.Fatalf("criss-cross virtual-ancestor mismatch:\ngot:\n%s\nwant:\n%s", outerCCRes.Content, wantCCBlob)
	}
}
