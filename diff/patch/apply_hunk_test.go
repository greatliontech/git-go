package patch

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestHunkSearchOffsetsAnchorsOverlapAndContextReduction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-hunk-order",
		"REQ-patch-apply-search",
		"REQ-patch-apply-context",
		"REQ-patch-apply-zero-context",
		"REQ-patch-apply-eof",
		"REQ-patch-apply-reject",
	)

	ctx := context.Background()

	// 1. Expanding nearest-distance offset search preferring forward (+d) over backward (-d):
	// Declared NewStart is line 4 (0-based index 3). Place equidistant matches at
	// index 1 (offset -2) and index 5 (offset +2) -> forward (+2, line 6) MUST win!
	wireShift := []byte(
		"diff --git a/s.txt b/s.txt\n" +
			"--- a/s.txt\n" +
			"+++ b/s.txt\n" +
			"@@ -4,3 +4,3 @@\n" +
			" ctxA\n" +
			"-target\n" +
			"+REPLACED\n" +
			" ctxB\n",
	)
	targetBuf := []byte("hdr0\nctxA\ntarget\nctxB\nmid\nctxA\ntarget\nctxB\ntail\n")
	outShift, err := ApplyWireBytes(ctx, FileState{Path: "s.txt", Present: true, Content: targetBuf}, wireShift, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("ApplyWireBytes offset search failed: %v", err)
	}
	if len(outShift.Hunks) != 1 || outShift.Hunks[0].AppliedLine != 6 || outShift.Hunks[0].LineOffset != 2 {
		t.Fatalf("expected forward +2 match at line 6 (offset +2), got %+v", outShift.Hunks)
	}
	if string(outShift.ResultContent) != "hdr0\nctxA\ntarget\nctxB\nmid\nctxA\nREPLACED\nctxB\ntail\n" {
		t.Fatalf("unexpected forward-match content: %q", outShift.ResultContent)
	}
	// Companion nearest-distance test: backward -1 (index 2) MUST beat forward +2 (index 5).
	nearBackBuf := []byte("hdr0\nhdr1\nctxA\ntarget\nctxB\nctxA\ntarget\nctxB\ntail\n")
	outBack, err := ApplyWireBytes(ctx, FileState{Path: "s.txt", Present: true, Content: nearBackBuf}, wireShift, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("ApplyWireBytes nearer-backward search failed: %v", err)
	}
	if len(outBack.Hunks) != 1 || outBack.Hunks[0].AppliedLine != 3 || outBack.Hunks[0].LineOffset != -1 {
		t.Fatalf("expected backward -1 match at line 3 (offset -1), got %+v", outBack.Hunks)
	}

	// 2. Context reduction (`-C1`): outer context lines changed, inner 1 context line matches;
	// equal 2/2 context reduces BOTH sides simultaneously to 1/1!
	wireCtx2 := []byte(
		"diff --git a/c.txt b/c.txt\n" +
			"--- a/c.txt\n" +
			"+++ b/c.txt\n" +
			"@@ -2,5 +2,5 @@\n" +
			" old_outer_top\n" +
			" keep_inner_top\n" +
			"-mid\n" +
			"+MID_NEW\n" +
			" keep_inner_bot\n" +
			" old_outer_bot\n",
	)
	// Note: 2+1+2 = 5 old, 5 new.
	targetCtx := []byte("0\nDIFFERENT_TOP\nkeep_inner_top\nmid\nkeep_inner_bot\nDIFFERENT_BOT\n9\n")
	if _, err := ApplyWireBytes(ctx, FileState{Path: "c.txt", Present: true, Content: targetCtx}, wireCtx2, DefaultApplyOptions()); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected ErrPatchNotApplicable without ReduceContext, got %v", err)
	}
	redOpts := DefaultApplyOptions()
	redOpts.ReduceContext = true
	redOpts.MinContext = 1
	outCtx, err := ApplyWireBytes(ctx, FileState{Path: "c.txt", Present: true, Content: targetCtx}, wireCtx2, redOpts)
	if err != nil {
		t.Fatalf("ApplyWireBytes with ReduceContext(MinContext=1) failed: %v", err)
	}
	if !outCtx.Hunks[0].ContextReduced || outCtx.Hunks[0].ReducedLeading != 1 || outCtx.Hunks[0].ReducedTrailing != 1 || outCtx.Hunks[0].LineOffset != 0 {
		t.Fatalf("expected context reduced to 1/1 with LineOffset 0, got %+v", outCtx.Hunks[0])
	}
	if string(outCtx.ResultContent) != "0\nDIFFERENT_TOP\nkeep_inner_top\nMID_NEW\nkeep_inner_bot\nDIFFERENT_BOT\n9\n" {
		t.Fatalf("unexpected reduced-context result: %q", outCtx.ResultContent)
	}

	// Leading-context reduction from NewStart=1 must advance expected position (pos++)
	// rather than going negative and jumping to EOF: place a decoy copy at the end
	// of the file and verify the unshifted occurrence at line 2 wins with LineOffset=0.
	wireTop1 := []byte(
		"diff --git a/top.txt b/top.txt\n" +
			"--- a/top.txt\n" +
			"+++ b/top.txt\n" +
			"@@ -1,4 +1,4 @@\n" +
			" old_top\n" +
			" keep_top\n" +
			"-mid\n" +
			"+MID_TOP\n" +
			" keep_bot\n",
	)
	targetTop1 := []byte("CHANGED_TOP\nkeep_top\nmid\nkeep_bot\nspacer1\nspacer2\nkeep_top\nmid\nkeep_bot\n")
	outTop1, err := ApplyWireBytes(ctx, FileState{Path: "top.txt", Present: true, Content: targetTop1}, wireTop1, redOpts)
	if err != nil {
		t.Fatalf("ApplyWireBytes(NewStart=1 leading reduction) failed: %v", err)
	}
	if outTop1.Hunks[0].AppliedLine != 2 || outTop1.Hunks[0].LineOffset != 0 ||
		outTop1.Hunks[0].ReducedLeading != 1 || outTop1.Hunks[0].ReducedTrailing != 1 {
		t.Fatalf("expected leading reduction at line 2 (LineOffset=0, 1/1), got %+v", outTop1.Hunks[0])
	}

	// Asymmetric trailing > leading reduction (1 leading, 2 trailing -> trims trailing only to 1/1).
	wireTrail := []byte(
		"diff --git a/tr.txt b/tr.txt\n" +
			"--- a/tr.txt\n" +
			"+++ b/tr.txt\n" +
			"@@ -2,4 +2,4 @@\n" +
			" keep_top\n" +
			"-mid\n" +
			"+MID_TR\n" +
			" keep_bot\n" +
			" old_bot\n",
	)
	targetTrail := []byte("hdr\nkeep_top\nmid\nkeep_bot\nCHANGED_BOT\n")
	outTrail, err := ApplyWireBytes(ctx, FileState{Path: "tr.txt", Present: true, Content: targetTrail}, wireTrail, redOpts)
	if err != nil {
		t.Fatalf("ApplyWireBytes(trailing reduction) failed: %v", err)
	}
	if outTrail.Hunks[0].AppliedLine != 2 || outTrail.Hunks[0].LineOffset != 0 ||
		outTrail.Hunks[0].ReducedLeading != 1 || outTrail.Hunks[0].ReducedTrailing != 1 {
		t.Fatalf("expected trailing-only reduction at line 2 (LineOffset=0, 1/1), got %+v", outTrail.Hunks[0])
	}

	// Equal-side simultaneous reduction (`2/2 -> 1/1` in one step rather than `2/2 -> 1/2`):
	// near declared line 2, both outer context lines diverged (`1/1` match), while
	// farther down at line 7 a decoy happens to match `1/2` (`keep_inner_top..old_outer_bot`).
	// Simultaneous equal-side reduction drops `2/2` straight to `1/1` and patches line 3!
	targetSimul := []byte(
		"0\n" +
			"DIFFERENT_TOP\n" +
			"keep_inner_top\n" +
			"mid\n" +
			"keep_inner_bot\n" +
			"DIFFERENT_BOT\n" +
			"DECOY_TOP\n" +
			"keep_inner_top\n" +
			"mid\n" +
			"keep_inner_bot\n" +
			"old_outer_bot\n",
	)
	outSimul, err := ApplyWireBytes(ctx, FileState{Path: "c.txt", Present: true, Content: targetSimul}, wireCtx2, redOpts)
	if err != nil {
		t.Fatalf("ApplyWireBytes simultaneous 2/2->1/1 reduction failed: %v", err)
	}
	if outSimul.Hunks[0].AppliedLine != 3 || outSimul.Hunks[0].ReducedLeading != 1 || outSimul.Hunks[0].ReducedTrailing != 1 {
		t.Fatalf("expected simultaneous 2/2->1/1 match at line 3, got %+v", outSimul.Hunks[0])
	}

	// 3. Zero-context (`--unidiff-zero`): a -U0 patch with `@@ -1,1 +1,1 @@` (0 trailing context)
	// fails on a multi-line file without AllowZeroContext (because trailing==0 anchors to EOF!),
	// and succeeds with AllowZeroContext!
	u0Wire := []byte(
		"diff --git a/u0.txt b/u0.txt\n" +
			"--- a/u0.txt\n" +
			"+++ b/u0.txt\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-first\n" +
			"+FIRST\n",
	)
	u0Target := FileState{Path: "u0.txt", Present: true, Content: []byte("first\nsecond\n")}
	if _, err := ApplyWireBytes(ctx, u0Target, u0Wire, DefaultApplyOptions()); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected -U0 patch without AllowZeroContext to fail EOF anchor, got %v", err)
	}
	u0Opts := DefaultApplyOptions()
	u0Opts.AllowZeroContext = true
	u0Out, err := ApplyWireBytes(ctx, u0Target, u0Wire, u0Opts)
	if err != nil || string(u0Out.ResultContent) != "FIRST\nsecond\n" {
		t.Fatalf("AllowZeroContext result = (%q, %v)", u0Out.ResultContent, err)
	}

	// 4. Overlap refusal vs AllowOverlap.
	overlapWire := []byte(
		"diff --git a/ov.txt b/ov.txt\n" +
			"--- a/ov.txt\n" +
			"+++ b/ov.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			"-a\n" +
			"+b\n" +
			" c\n" +
			"@@ -1,2 +1,2 @@\n" +
			" b\n" +
			"-c\n" +
			"+d\n",
	)
	ovTarget := FileState{Path: "ov.txt", Present: true, Content: []byte("a\nc\n")}
	if _, err := ApplyWireBytes(ctx, ovTarget, overlapWire, DefaultApplyOptions()); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected overlapping hunks to fail by default, got %v", err)
	}
	ovOpts := DefaultApplyOptions()
	ovOpts.AllowOverlap = true
	ovOut, err := ApplyWireBytes(ctx, ovTarget, overlapWire, ovOpts)
	if err != nil || string(ovOut.ResultContent) != "b\nd\n" {
		t.Fatalf("AllowOverlap result = (%q, %v)", ovOut.ResultContent, err)
	}

	// 5. InaccurateEOF: patch lacks `\ No newline at end of file` while target lacks final LF.
	inaccWire := []byte(
		"diff --git a/eof.txt b/eof.txt\n" +
			"--- a/eof.txt\n" +
			"+++ b/eof.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			"-old\n" +
			"+new\n" +
			" tail_no_lf\n",
	)
	inaccTarget := FileState{Path: "eof.txt", Present: true, Content: []byte("old\ntail_no_lf")}
	if _, err := ApplyWireBytes(ctx, inaccTarget, inaccWire, DefaultApplyOptions()); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected missing-LF mismatch without InaccurateEOF, got %v", err)
	}
	eofOpts := DefaultApplyOptions()
	eofOpts.InaccurateEOF = true
	eofOut, err := ApplyWireBytes(ctx, inaccTarget, inaccWire, eofOpts)
	if err != nil || string(eofOut.ResultContent) != "new\ntail_no_lf" {
		t.Fatalf("InaccurateEOF result = (%q, %v), want \"new\\ntail_no_lf\"", eofOut.ResultContent, err)
	}
	// Under WhitespaceMatchExact, InaccurateEOF must preserve target's trailing LF when exact,
	// and MUST NOT prefix-match trailing spaces `"tail_no_lf   \n"`!
	eofWithLFOut, err := ApplyWireBytes(ctx, FileState{Path: "eof.txt", Present: true, Content: []byte("old\ntail_no_lf\n")}, inaccWire, eofOpts)
	if err != nil || string(eofWithLFOut.ResultContent) != "new\ntail_no_lf\n" {
		t.Fatalf("InaccurateEOF with LF target = (%q, %v)", eofWithLFOut.ResultContent, err)
	}
	if _, err := ApplyWireBytes(ctx, FileState{Path: "eof.txt", Present: true, Content: []byte("old\ntail_no_lf   \nnext\n")}, inaccWire, eofOpts); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected InaccurateEOF under WhitespaceMatchExact to reject trailing-space mismatch, got %v", err)
	}

	// 5b. InaccurateEOF + WhitespaceMatchSpaceChange/All must restore trailing LF on
	// newline-terminated targets (including mid-file edits without concatenating lines).
	inaccWSWire := []byte(
		"diff --git a/wseof.txt b/wseof.txt\n" +
			"--- a/wseof.txt\n" +
			"+++ b/wseof.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			" ctx 1\n" +
			"-old last\n" +
			"+new last\n",
	)
	for _, m := range []WhitespaceMatch{WhitespaceMatchSpaceChange, WhitespaceMatchAll} {
		o := DefaultApplyOptions()
		o.InaccurateEOF = true
		o.AllowZeroContext = true
		o.WhitespaceMatch = m
		resEOF, err := ApplyWireBytes(ctx, FileState{Path: "wseof.txt", Present: true, Content: []byte("ctx  1\nold  last\n")}, inaccWSWire, o)
		if err != nil || string(resEOF.ResultContent) != "ctx  1\nnew last\n" {
			t.Fatalf("InaccurateEOF+%v at EOF = (%q, %v), want %q", m, resEOF.ResultContent, err, "ctx  1\nnew last\n")
		}
		resMid, err := ApplyWireBytes(ctx, FileState{Path: "wseof.txt", Present: true, Content: []byte("ctx  1\nold  last\nnext\n")}, inaccWSWire, o)
		if err != nil || string(resMid.ResultContent) != "ctx  1\nnew last\nnext\n" {
			t.Fatalf("InaccurateEOF+%v mid-file = (%q, %v), want %q", m, resMid.ResultContent, err, "ctx  1\nnew last\nnext\n")
		}
	}

	// 5c. InaccurateEOF + WhitespaceFix matches LF-terminated target with trailing-space
	// context, and does not synthesize a spurious blank line after BlankAtEOF trimming or
	// explicit `\ No newline at end of file` removals.
	inaccFixWire := []byte(
		"diff --git a/fixeof.txt b/fixeof.txt\n" +
			"--- a/fixeof.txt\n" +
			"+++ b/fixeof.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			" ctx\n" +
			"-old\n" +
			"+new\n",
	)
	inaccFixOpts := DefaultApplyOptions()
	inaccFixOpts.InaccurateEOF = true
	inaccFixOpts.WhitespaceAction = WhitespaceFix
	resInaccFix, err := ApplyWireBytes(ctx, FileState{Path: "fixeof.txt", Present: true, Content: []byte("ctx   \nold\n")}, inaccFixWire, inaccFixOpts)
	if err != nil || string(resInaccFix.ResultContent) != "ctx\nnew\n" {
		t.Fatalf("InaccurateEOF+WhitespaceFix = (%q, %v), want %q", resInaccFix.ResultContent, err, "ctx\nnew\n")
	}

	// InaccurateEOF + WhitespaceFix on CRLF target under CRAtEOL must preserve '\r\n'.
	inaccFixCRLFWire := []byte(
		"diff --git a/crlf.txt b/crlf.txt\n" +
			"--- a/crlf.txt\n" +
			"+++ b/crlf.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			" ctx\r\n" +
			"-old\r\n" +
			"+new\r\n",
	)
	resInaccFixCRLF, err := ApplyWireBytes(ctx, FileState{Path: "crlf.txt", Present: true, Content: []byte("ctx   \r\nold\r\n")}, inaccFixCRLFWire, inaccFixOpts)
	if err != nil || string(resInaccFixCRLF.ResultContent) != "ctx\r\nnew\r\n" {
		t.Fatalf("InaccurateEOF+WhitespaceFix(CRLF) = (%q, %v), want %q", resInaccFixCRLF.ResultContent, err, "ctx\r\nnew\r\n")
	}

	// InaccurateEOF + ReduceContext(MinContext=0) on a leading-context pure-insertion
	// hunk must restore '\n' onto the inserted line when trimming empties preimage.
	inaccPureInsWire := []byte(
		"diff --git a/ins.txt b/ins.txt\n" +
			"--- a/ins.txt\n" +
			"+++ b/ins.txt\n" +
			"@@ -1,1 +1,2 @@\n" +
			" old_ctx\n" +
			"+added\n",
	)
	inaccPureInsOpts := DefaultApplyOptions()
	inaccPureInsOpts.InaccurateEOF = true
	inaccPureInsOpts.ReduceContext = true
	inaccPureInsOpts.MinContext = 0
	resPureIns, err := ApplyWireBytes(ctx, FileState{Path: "ins.txt", Present: true, Content: []byte("CHANGED\nnext\n")}, inaccPureInsWire, inaccPureInsOpts)
	if err != nil || string(resPureIns.ResultContent) != "CHANGED\nadded\nnext\n" {
		t.Fatalf("InaccurateEOF+ReduceContext(MinContext=0) pure insert = (%q, %v), want %q", resPureIns.ResultContent, err, "CHANGED\nadded\nnext\n")
	}

	blankEOFWire := []byte(
		"diff --git a/b.txt b/b.txt\n" +
			"--- a/b.txt\n" +
			"+++ b/b.txt\n" +
			"@@ -1,1 +1,3 @@\n" +
			" keep\n" +
			"+added\n" +
			"+\n",
	)
	blankEOFOpts := inaccFixOpts
	blankEOFOpts.AllowZeroContext = true
	resBlankEOF, err := ApplyWireBytes(ctx, FileState{Path: "b.txt", Present: true, Content: []byte("keep\n")}, blankEOFWire, blankEOFOpts)
	if err != nil || string(resBlankEOF.ResultContent) != "keep\nadded\n" {
		t.Fatalf("InaccurateEOF+BlankAtEOF fix = (%q, %v), want %q", resBlankEOF.ResultContent, err, "keep\nadded\n")
	}

	noNLDelWire := []byte(
		"diff --git a/nnl.txt b/nnl.txt\n" +
			"--- a/nnl.txt\n" +
			"+++ b/nnl.txt\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-old\n" +
			"\\ No newline at end of file\n" +
			"+new\n",
	)
	noNLDelOpts := DefaultApplyOptions()
	noNLDelOpts.InaccurateEOF = true
	noNLDelOpts.AllowZeroContext = true
	if _, err := ApplyWireBytes(ctx, FileState{Path: "nnl.txt", Present: true, Content: []byte("old\n")}, noNLDelWire, noNLDelOpts); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected \\ No newline removal against LF target not to inject spurious blank line, got err=%v", err)
	}

	// 5d. Context-only hunk under Recount + ReduceContext(MinContext=1) must NOT drain
	// preimage to empty and vacuously match unrelated target content.
	ctxOnlyWire := []byte(
		"diff --git a/ctxonly.txt b/ctxonly.txt\n" +
			"--- a/ctxonly.txt\n" +
			"+++ b/ctxonly.txt\n" +
			"@@ -1,3 +1,3 @@\n" +
			" a\n" +
			" b\n" +
			" c\n",
	)
	ctxOnlyOpts := DefaultApplyOptions()
	ctxOnlyOpts.Recount = true
	ctxOnlyOpts.ReduceContext = true
	ctxOnlyOpts.MinContext = 1
	if _, err := ApplyWireBytes(ctx, FileState{Path: "ctxonly.txt", Present: true, Content: []byte("x\ny\nz\n")}, ctxOnlyWire, ctxOnlyOpts); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected context-only hunk on unrelated content to fail with ErrPatchNotApplicable, got %v", err)
	}

	// 6. Reject mode: hunk 1 applies, hunk 2 fails -> partial report with RejectedHunks and formatted .rej text in memory.
	rejWire := []byte(
		"diff --git a/r.txt b/r.txt\n" +
			"--- a/r.txt\n" +
			"+++ b/r.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			"-one\n" +
			"+ONE\n" +
			" two\n" +
			"@@ -4,2 +4,2 @@\n" +
			" missing_ctx\n" +
			"-four\n" +
			"+FOUR\n",
	)
	rejOpts := DefaultApplyOptions()
	rejOpts.Reject = true
	rejRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"r.txt": {Present: true, Content: []byte("one\ntwo\nthree\nfour\n")},
	}), nil, rejWire, rejOpts)
	if err != nil {
		t.Fatalf("Reject mode failed: %v", err)
	}
	if !rejRep.HasRejects() || rejRep.Clean() || len(rejRep.Paths[0].RejectedHunks) != 1 {
		t.Fatalf("unexpected Reject report: %+v", rejRep)
	}
	if string(rejRep.Paths[0].ResultContent) != "ONE\ntwo\nthree\nfour\n" {
		t.Fatalf("unexpected partial content in Reject mode: %q", rejRep.Paths[0].ResultContent)
	}
	rejText := string(RejectedPatchText(rejRep.Paths[0]))
	if !strings.HasPrefix(rejText, "diff a/r.txt b/r.txt\t(rejected hunks)\n") || !strings.Contains(rejText, "-four\n+FOUR\n") {
		t.Fatalf("unexpected RejectedPatchText:\n%s", rejText)
	}
}

func TestWhitespaceMatchAndActionsUncappedCountAndBinaryVerification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-whitespace-match",
		"REQ-patch-apply-whitespace-action",
		"REQ-patch-apply-whitespace-count",
		"REQ-patch-apply-binary",
	)

	ctx := context.Background()

	// 1. WhitespaceMatchSpaceChange / WhitespaceMatchAll retains target context spelling!
	wsMatchWire := []byte(
		"diff --git a/ws.txt b/ws.txt\n" +
			"--- a/ws.txt\n" +
			"+++ b/ws.txt\n" +
			"@@ -1,3 +1,3 @@\n" +
			" alpha   beta\n" +
			"-old  val\n" +
			"+new  val\n" +
			" gamma delta\n",
	)
	wsTarget := FileState{Path: "ws.txt", Present: true, Content: []byte("alpha\tbeta\r\nold\tval\r\ngamma\t\tdelta\r\n")}
	for _, m := range []WhitespaceMatch{WhitespaceMatchSpaceChange, WhitespaceMatchAll} {
		o := DefaultApplyOptions()
		o.WhitespaceMatch = m
		res, err := ApplyWireBytes(ctx, wsTarget, wsMatchWire, o)
		if err != nil {
			t.Fatalf("ApplyWireBytes(%v) failed: %v", m, err)
		}
		// Context lines retain target's exact tabs & CRLF, added line keeps its own bytes!
		want := "alpha\tbeta\r\nnew  val\ngamma\t\tdelta\r\n"
		if string(res.ResultContent) != want {
			t.Fatalf("ApplyWireBytes(%v) got %q, want %q", m, res.ResultContent, want)
		}
	}
	// Ensure "a b" does NOT fuzzy-match "ab"!
	noCollapseTarget := FileState{Path: "ws.txt", Present: true, Content: []byte("alphabeta\nold  val\ngamma delta\n")}
	oSpace := DefaultApplyOptions()
	oSpace.WhitespaceMatch = WhitespaceMatchSpaceChange
	if _, err := ApplyWireBytes(ctx, noCollapseTarget, wsMatchWire, oSpace); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected 'alpha   beta' NOT to match 'alphabeta', got %v", err)
	}

	// 2. Whitespace actions (`warn`, `fix`, `error`, `error-all`) and uncapped count (> 6 findings + BlankAtEOF)!
	var manyAdded strings.Builder
	manyAdded.WriteString("diff --git a/many.txt b/many.txt\n--- a/many.txt\n+++ b/many.txt\n@@ -1,1 +1,9 @@\n base\n")
	for i := 1; i <= 7; i++ {
		manyAdded.WriteString("+ \tline_with_trailing   \n")
	}
	manyAdded.WriteString("+\n") // trailing blank line at EOF -> 8th finding!
	manyWire := []byte(manyAdded.String())
	manySrc := MemoryTargetSource(map[string]FileState{
		"many.txt": {Present: true, Content: []byte("base\n")},
	})

	// `warn`: succeeds and reports ALL 8 findings without squelching/capping!
	warnRep, err := ApplyWire(ctx, manySrc, nil, manyWire, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("warn mode failed: %v", err)
	}
	if warnRep.WhitespaceCount() != 8 || len(warnRep.WhitespaceFindings) != 8 {
		t.Fatalf("warn WhitespaceCount = %d (len=%d), want 8 uncapped findings", warnRep.WhitespaceCount(), len(warnRep.WhitespaceFindings))
	}

	// `fix`: strips trailing spaces, fixes space-before-tab (`" \t"` -> `"\t"`), AND drops trailing blank line at EOF!
	fixOpts := DefaultApplyOptions()
	fixOpts.WhitespaceAction = WhitespaceFix
	fixRep, err := ApplyWire(ctx, manySrc, nil, manyWire, fixOpts)
	if err != nil {
		t.Fatalf("fix mode failed: %v", err)
	}
	wantFixed := "base\n" + strings.Repeat("\tline_with_trailing\n", 7)
	if string(fixRep.Paths[0].ResultContent) != wantFixed {
		t.Fatalf("fix ResultContent = %q, want %q", fixRep.Paths[0].ResultContent, wantFixed)
	}
	if fixRep.WhitespaceCount() != 8 {
		t.Fatalf("fix WhitespaceCount = %d, want 8", fixRep.WhitespaceCount())
	}

	// `error` and `error-all`: refuse with ErrPatchNotApplicable(ConditionWhitespaceError) carrying all 8 findings!
	for _, act := range []WhitespaceAction{WhitespaceError, WhitespaceErrorAll} {
		eOpts := DefaultApplyOptions()
		eOpts.WhitespaceAction = act
		_, wErr := ApplyWire(ctx, manySrc, nil, manyWire, eOpts)
		var na *NotApplicableError
		if !errors.As(wErr, &na) || na.Condition != ConditionWhitespaceError || len(na.WhitespaceFindings) != 8 {
			t.Fatalf("action %v err = %v (na=%+v), want 8 whitespace findings", act, wErr, na)
		}
	}

	// 3. Binary literal and pack-delta patch application + full-OID verification!
	oldBin := make([]byte, 512)
	for i := range oldBin {
		oldBin[i] = byte((i*73 + 19) ^ (i >> 2))
	}
	oldBin[0] = 0x00
	newBin := append(bytes.Clone(oldBin), 0x88, 0x99, 0xAA)
	bp, err := BuildBinaryPatch(oldBin, newBin, DefaultBinaryCompressionLevel)
	if err != nil {
		t.Fatalf("BuildBinaryPatch: %v", err)
	}
	if bp.Forward.Kind != BinaryKindDelta {
		t.Fatalf("expected pack-delta forward body, got %q", bp.Forward.Kind)
	}
	oldID := computeObjectID(object.SHA1, object.KindBlob, oldBin)
	newID := computeObjectID(object.SHA1, object.KindBlob, newBin)
	fpBin := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "b.bin", Mode: object.ModeRegular, ID: oldID},
			New:    diff.Side{Present: true, Path: "b.bin", Mode: object.ModeRegular, ID: newID},
		},
		IsBinary:         true,
		HasBinaryPayload: true,
		Binary:           bp,
	}
	binOut, err := ApplyBytes(ctx, FileState{Path: "b.bin", Present: true, Mode: object.ModeRegular, Content: oldBin}, fpBin, DefaultApplyOptions())
	if err != nil || !bytes.Equal(binOut.ResultContent, newBin) {
		t.Fatalf("ApplyBytes binary delta = (%x, %v)", binOut.ResultContent, err)
	}

	// Binary preimage mismatch -> ConditionBinaryPreimageMismatch.
	_, badPreErr := ApplyBytes(ctx, FileState{Path: "b.bin", Present: true, Mode: object.ModeRegular, Content: []byte{0x00, 0xFF}}, fpBin, DefaultApplyOptions())
	var binNA *NotApplicableError
	if !errors.As(badPreErr, &binNA) || binNA.Condition != ConditionBinaryPreimageMismatch {
		t.Fatalf("binary preimage mismatch err = %v, want ConditionBinaryPreimageMismatch", badPreErr)
	}

	// Binary notice without payload -> ConditionBinaryMissingPayload.
	noticeWire := []byte(
		"diff --git a/b.bin b/b.bin\n" +
			"index " + oldID.String() + ".." + newID.String() + " 100644\n" +
			"Binary files a/b.bin and b/b.bin differ\n",
	)
	_, noticeErr := ApplyWireBytes(ctx, FileState{Path: "b.bin", Present: true, Content: oldBin}, noticeWire, DefaultApplyOptions())
	if !errors.As(noticeErr, &binNA) || binNA.Condition != ConditionBinaryMissingPayload {
		t.Fatalf("binary notice err = %v, want ConditionBinaryMissingPayload", noticeErr)
	}

	// Binary patch with abbreviated index OIDs -> ConditionBinaryMissingFullIndex.
	abbrevBinTxt, err := FormatBinaryPatch(bp, DefaultBinaryCompressionLevel, true)
	if err != nil {
		t.Fatalf("FormatBinaryPatch: %v", err)
	}
	abbrevBinWire := []byte(
		"diff --git a/b.bin b/b.bin\n" +
			"index " + oldID.String()[:7] + ".." + newID.String()[:7] + " 100644\n" +
			abbrevBinTxt,
	)
	_, abbrevErr := ApplyWireBytes(ctx, FileState{Path: "b.bin", Present: true, Content: oldBin}, abbrevBinWire, DefaultApplyOptions())
	if !errors.As(abbrevErr, &binNA) || binNA.Condition != ConditionBinaryMissingFullIndex {
		t.Fatalf("abbreviated binary index err = %v, want ConditionBinaryMissingFullIndex", abbrevErr)
	}

	// Binary creation wire with abbreviated 7-char `0000000` old index OID -> ConditionBinaryMissingFullIndex!
	createBp, err := BuildBinaryPatch(nil, newBin, DefaultBinaryCompressionLevel)
	if err != nil {
		t.Fatalf("BuildBinaryPatch(create): %v", err)
	}
	createBinTxt, err := FormatBinaryPatch(createBp, DefaultBinaryCompressionLevel, true)
	if err != nil {
		t.Fatalf("FormatBinaryPatch(create): %v", err)
	}
	abbrevZeroWire := []byte(
		"diff --git a/c.bin b/c.bin\n" +
			"new file mode 100644\n" +
			"index 0000000.." + newID.String() + "\n" +
			createBinTxt,
	)
	_, abbrevZeroErr := ApplyWireBytes(ctx, FileState{}, abbrevZeroWire, DefaultApplyOptions())
	if !errors.As(abbrevZeroErr, &binNA) || binNA.Condition != ConditionBinaryMissingFullIndex {
		t.Fatalf("abbreviated 0000000 binary creation err = %v, want ConditionBinaryMissingFullIndex", abbrevZeroErr)
	}

	// Reverse-applying a constructed binary creation lacking Binary.Reverse -> ConditionBinaryMissingPayload!
	missingRevCreate := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusAdded,
			Old:    diff.Side{Present: false, Path: "c.bin"},
			New:    diff.Side{Present: true, Path: "c.bin", Mode: object.ModeRegular, ID: newID},
		},
		IsBinary:         true,
		HasBinaryPayload: true,
		Binary:           BinaryPatch{Forward: createBp.Forward},
	}
	revMissingOpts := DefaultApplyOptions()
	revMissingOpts.Reverse = true
	_, revMissingErr := ApplyBytes(ctx, FileState{Path: "c.bin", Present: true, Content: newBin}, missingRevCreate, revMissingOpts)
	if !errors.As(revMissingErr, &binNA) || binNA.Condition != ConditionBinaryMissingPayload {
		t.Fatalf("missing reverse binary body err = %v, want ConditionBinaryMissingPayload", revMissingErr)
	}
}
