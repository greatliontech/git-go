package blame_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDefaultsBoundaryKindsAndValidateOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-inputs",
		"REQ-blame-options",
		"REQ-blame-defaults",
		"REQ-blame-boundaries",
		"REQ-blame-precedence",
	)

	def := blame.DefaultOptions()
	if def.Algorithm == nil || lines.AlgorithmName(def.Algorithm) != "myers" {
		t.Fatalf("DefaultOptions().Algorithm = %v, want myers", def.Algorithm)
	}
	if !def.IndentHeuristic || def.IgnoreWhitespace || !def.FollowRenames || def.DetectMoves {
		t.Fatalf("unexpected DefaultOptions booleans: %+v", def)
	}
	if def.MoveScore != blame.DefaultMoveScore || def.CopyScope != blame.CopyNone || def.CopyScore != blame.DefaultCopyScore {
		t.Fatalf("unexpected DefaultOptions scores/scope: %+v", def)
	}
	if def.FirstParent || def.Since.IsSet() || len(def.IgnoreRevs) != 0 {
		t.Fatalf("unexpected DefaultOptions history bounds: %+v", def)
	}
	if def.RegexLocale != regex.LocaleC || def.AllowProgramExec || def.Binary != nil || def.AllowPromisorFetch {
		t.Fatalf("unexpected DefaultOptions locale/program/binary/promisor: %+v", def)
	}
	if err := blame.ValidateOptions(def); err != nil {
		t.Fatalf("ValidateOptions(DefaultOptions()) failed: %v", err)
	}

	boundaryCases := []struct {
		kind       blame.BoundaryKind
		valid      bool
		isBoundary bool
		str        string
	}{
		{blame.BoundaryNone, true, false, "none"},
		{blame.BoundaryExcluded, true, true, "excluded"},
		{blame.BoundaryShallow, true, true, "shallow"},
		{blame.BoundarySince, true, true, "since"},
		{blame.BoundaryKind(99), false, true, "BoundaryKind(99)"},
	}
	for _, tc := range boundaryCases {
		if tc.kind.Valid() != tc.valid {
			t.Fatalf("BoundaryKind(%d).Valid() = %v, want %v", tc.kind, tc.kind.Valid(), tc.valid)
		}
		if tc.kind.String() != tc.str {
			t.Fatalf("BoundaryKind(%d).String() = %q, want %q", tc.kind, tc.kind.String(), tc.str)
		}
		if got := (blame.Range{Boundary: tc.kind}).IsBoundary(); got != tc.isBoundary {
			t.Fatalf("Range{Boundary: %v}.IsBoundary() = %v, want %v", tc.kind, got, tc.isBoundary)
		}
	}

	sha1ID := mustHexID(t, object.SHA1, 0x11)
	if (blame.PreviousOrigin{}).IsSet() {
		t.Fatal("zero PreviousOrigin.IsSet() = true, want false")
	}
	if !(blame.PreviousOrigin{CommitID: sha1ID, Path: "a.txt"}).IsSet() {
		t.Fatal("populated PreviousOrigin.IsSet() = false, want true")
	}

	sha256ID := mustHexID(t, object.SHA256, 0x22)
	nullID, err := object.ParseID(object.SHA1, strings.Repeat("0", object.SHA1HexSize))
	if err != nil {
		t.Fatalf("ParseID(null): %v", err)
	}

	invalidOptionCases := []struct {
		name string
		mut  func(*blame.Options)
	}{
		{"bad CopyScope", func(o *blame.Options) { o.CopyScope = blame.CopyScope(42) }},
		{"negative MoveScore", func(o *blame.Options) { o.MoveScore = -1 }},
		{"negative CopyScore", func(o *blame.Options) { o.CopyScore = -1 }},
		{"typed-nil BinaryResolverFunc", func(o *blame.Options) { o.Binary = diff.BinaryResolverFunc(nil) }},
		{"regex start without compiler", func(o *blame.Options) {
			o.Ranges = []blame.RangeSpec{{StartKind: blame.AnchorRegex, StartPattern: "x"}}
		}},
		{"funcname without compiler", func(o *blame.Options) {
			o.Ranges = []blame.RangeSpec{{StartKind: blame.AnchorFuncname, StartPattern: "fn"}}
		}},
		{"regex end without compiler", func(o *blame.Options) {
			o.Ranges = []blame.RangeSpec{{StartKind: blame.AnchorLine, StartLine: 1, EndKind: blame.EndRegex, EndPattern: "x"}}
		}},
		{"unset ID in IgnoreRevs", func(o *blame.Options) { o.IgnoreRevs = []object.ID{{}} }},
		{"null ID in IgnoreRevs", func(o *blame.Options) { o.IgnoreRevs = []object.ID{nullID} }},
		{"mixed hash formats in IgnoreRevs", func(o *blame.Options) { o.IgnoreRevs = []object.ID{sha1ID, sha256ID} }},
	}
	for _, tc := range invalidOptionCases {
		opts := blame.DefaultOptions()
		tc.mut(&opts)
		if err := blame.ValidateOptions(opts); !errors.Is(err, blame.ErrInvalidOptions) {
			t.Fatalf("%s: ValidateOptions got %v, want ErrInvalidOptions", tc.name, err)
		}
	}
}

func TestStartContentEmptyIncompleteTextconvAndUnexpectedObject(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-start-content",
		"REQ-blame-path-error",
		"REQ-blame-live",
		"REQ-blame-precedence",
		"REQ-blame-defaults",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	tr := mustBuildTree(t, store, map[string]fileSpec{
		"empty.txt":      regularFile(""),
		"incomplete.txt": regularFile("first\nsecond_without_newline"),
		"binary.dat":     regularFile("RAW_ONE\n"),
		"link.sym":       symlinkFile("RAW_LINK"),
	}, nil)
	c1 := mustCommit(t, store, tr, nil, 1000, "c1\n")

	tr2 := mustBuildTree(t, store, map[string]fileSpec{
		"empty.txt":      regularFile(""),
		"incomplete.txt": regularFile("first\nsecond_without_newline"),
		"binary.dat":     regularFile("RAW_ONE\nRAW_TWO\n"),
		"link.sym":       symlinkFile("RAW_LINK"),
	}, nil)
	c2 := mustCommit(t, store, tr2, []object.Commit{c1}, 2000, "c2\n")

	// Empty file succeeds with 0 ranges and TotalLines == 0.
	resEmpty, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "empty.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(empty.txt) failed: %v", err)
	}
	if len(resEmpty.Ranges) != 0 || resEmpty.Report.TotalLines != 0 || resEmpty.Report.IncompleteFinalLine {
		t.Fatalf("unexpected empty result: %+v", resEmpty)
	}

	// Incomplete final line sets IncompleteFinalLine = true, TotalLines = 2, and retains Content.
	resIncomplete, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "incomplete.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(incomplete.txt) failed: %v", err)
	}
	if len(resIncomplete.Ranges) != 1 || resIncomplete.Ranges[0].LineCount != 2 ||
		resIncomplete.Ranges[0].CommitID != c1.ID() || !resIncomplete.Ranges[0].Root ||
		!resIncomplete.Report.IncompleteFinalLine || resIncomplete.Report.TotalLines != 2 ||
		string(resIncomplete.Report.Content) != "first\nsecond_without_newline" {
		t.Fatalf("unexpected incomplete-line result: %+v", resIncomplete)
	}

	// Textconv transforms regular files during starting-content and parent comparison,
	// propagates Options.AllowProgramExec (false by default), and skips ModeSymlink.
	permDenied := errors.New("textconv program execution not permitted")
	textconvCalls := 0
	tcOpts := blame.DefaultOptions()
	tcOpts.Textconv = func(_ context.Context, in content.TextconvInput) ([]byte, error) {
		textconvCalls++
		if !in.AllowProgramExec {
			return nil, permDenied
		}
		return []byte(strings.ReplaceAll(string(in.Content), "RAW_", "CONV_")), nil
	}
	if _, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "binary.dat",
		Options: tcOpts,
	}); !errors.Is(err, permDenied) {
		t.Fatalf("expected permDenied when AllowProgramExec=false on committed origin, got %v", err)
	}
	if _, err := blame.Open(ctx, store, blame.Request{
		Start:       c2,
		Path:        "new_uncommitted.dat",
		Uncommitted: &blame.UncommittedContent{Bytes: []byte("RAW_THREE\n"), AllowNewPath: true},
		Options:     tcOpts,
	}); !errors.Is(err, permDenied) {
		t.Fatalf("expected permDenied from Open when AllowProgramExec=false on uncommitted origin, got %v", err)
	}

	tcOpts.AllowProgramExec = true
	textconvCalls = 0
	resTC, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "binary.dat",
		Options: tcOpts,
	})
	if err != nil {
		t.Fatalf("Blame(Textconv regular, AllowProgramExec=true) failed: %v", err)
	}
	if textconvCalls < 2 || len(resTC.Ranges) != 2 || resTC.Ranges[0].CommitID != c1.ID() || resTC.Ranges[1].CommitID != c2.ID() ||
		string(resTC.Report.Content) != "CONV_ONE\nCONV_TWO\n" {
		t.Fatalf("unexpected Textconv result (calls=%d): %+v", textconvCalls, resTC)
	}

	textconvCalls = 0
	resSym, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "link.sym",
		Options: tcOpts,
	})
	if err != nil {
		t.Fatalf("Blame(symlink) failed: %v", err)
	}
	if textconvCalls != 0 || len(resSym.Ranges) != 1 || resSym.Ranges[0].CommitID != c1.ID() ||
		!resSym.Report.IncompleteFinalLine || string(resSym.Report.Content) != "RAW_LINK" {
		t.Fatalf("Textconv must not run on symlink (calls=%d): %+v", textconvCalls, resSym)
	}

	// ObservedUnexpectedObject when a regular-file tree entry resolves to a non-blob object.
	oddBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("placeholder\n"))
	if err != nil {
		t.Fatal(err)
	}
	oddEntry, err := object.NewEntry("notblob.txt", object.ModeRegular, oddBlob)
	if err != nil {
		t.Fatal(err)
	}
	oddTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{oddEntry})
	if err != nil {
		t.Fatal(err)
	}
	store.put(oddTree)
	// Replace oddBlob's ID entry in store with a lazy tag object carrying the same ID.
	fakeTagAtBlobID, err := object.NewLazyObject(oddBlob.ID(), object.KindTag, object.NewStringContent(""), store)
	if err != nil {
		t.Fatal(err)
	}
	store.put(fakeTagAtBlobID)
	cOdd := mustCommit(t, store, oddTree, nil, 3000, "odd\n")

	_, err = blame.Blame(ctx, store, blame.Request{
		Start:   cOdd,
		Path:    "notblob.txt",
		Options: blame.DefaultOptions(),
	})
	var pathErr *blame.PathUnavailableError
	if !errors.As(err, &pathErr) || pathErr.Observed != blame.ObservedUnexpectedObject || pathErr.Mode != object.ModeRegular {
		t.Fatalf("expected PathUnavailableError(ObservedUnexpectedObject), got %v (%+v)", err, pathErr)
	}

	// Content-dependent unmatched regex anchor fails with ErrInvalidOptions AFTER reading content.
	unmatchedOpts := blame.DefaultOptions()
	unmatchedOpts.RegexCompiler = posixRegexCompiler()
	spec, _ := blame.ParseRangeSpec("/no_such_pattern_anywhere/")
	unmatchedOpts.Ranges = []blame.RangeSpec{spec}
	if _, err := blame.Blame(ctx, store, blame.Request{
		Start:   c2,
		Path:    "incomplete.txt",
		Options: unmatchedOpts,
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions on unmatched regex anchor, got %v", err)
	}
}

func TestStreamIncrementalOrderStickyTerminalAndClosePanics(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-stream",
		"REQ-blame-terminal",
		"REQ-blame-release",
		"REQ-blame-endings",
		"REQ-blame-finite",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	t1 := mustBuildTree(t, store, map[string]fileSpec{
		"stream.txt": regularFile("from_c1\nfrom_c1_second\n"),
	}, nil)
	c1 := mustCommit(t, store, t1, nil, 1000, "c1\n")

	t2 := mustBuildTree(t, store, map[string]fileSpec{
		"stream.txt": regularFile("from_c1\nchanged_in_c2\n"),
	}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 2000, "c2\n")

	t3 := mustBuildTree(t, store, map[string]fileSpec{
		"stream.txt": regularFile("from_c1\nchanged_in_c2\nadded_in_c3\n"),
	}, nil)
	c3 := mustCommit(t, store, t3, []object.Commit{c2}, 3000, "c3\n")

	// Find c1's blob ID to verify lazy incremental streaming: the first Next()
	// resolves c3 against c2 and yields c3's guilty line BEFORE reading c1's blob!
	c1Entry, err := t1.Entry(ctx, "stream.txt")
	if err != nil {
		t.Fatal(err)
	}
	c1BlobID := c1Entry.TargetID()
	readsBeforeOpen := store.readCount(c1BlobID)

	stream, err := blame.Open(ctx, store, blame.Request{
		Start:   c3,
		Path:    "stream.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	rFirst, ok, err := stream.Next(ctx)
	if err != nil || !ok {
		t.Fatalf("first Next = (%+v, %v, %v), want c3 range", rFirst, ok, err)
	}
	if rFirst.CommitID != c3.ID() || rFirst.FinalStart != 2 || rFirst.LineCount != 1 || !rFirst.GroupBoundary {
		t.Fatalf("first streamed range = %+v, want c3 FinalStart=2", rFirst)
	}
	if !rFirst.Previous.IsSet() || rFirst.Previous != (blame.PreviousOrigin{CommitID: c2.ID(), Path: "stream.txt"}) {
		t.Fatalf("first streamed range Previous = %+v, want c2/stream.txt", rFirst.Previous)
	}
	if gotReads := store.readCount(c1BlobID); gotReads != readsBeforeOpen {
		t.Fatalf("c1 blob was eagerly read (%d -> %d) before first yield", readsBeforeOpen, gotReads)
	}

	// Live Report() clones Content so caller mutation cannot corrupt active stream.
	liveRep := stream.Report()
	if string(liveRep.Content) != "from_c1\nchanged_in_c2\nadded_in_c3\n" {
		t.Fatalf("unexpected live Report.Content: %q", liveRep.Content)
	}
	liveRep.Content[0] = 'X'

	rSecond, ok, err := stream.Next(ctx)
	if err != nil || !ok || rSecond.CommitID != c2.ID() || rSecond.FinalStart != 1 {
		t.Fatalf("second Next = (%+v, %v, %v), want c2 FinalStart=1", rSecond, ok, err)
	}

	rThird, ok, err := stream.Next(ctx)
	if err != nil || !ok || rThird.CommitID != c1.ID() || rThird.FinalStart != 0 || !rThird.Root {
		t.Fatalf("third Next = (%+v, %v, %v), want c1 root FinalStart=0", rThird, ok, err)
	}

	// Normal completion is sticky across subsequent Next calls.
	for i := range 3 {
		endRange, endOK, endErr := stream.Next(ctx)
		if endOK || endErr != nil || endRange != (blame.Range{}) {
			t.Fatalf("sticky completion check %d: got (%+v, %v, %v)", i, endRange, endOK, endErr)
		}
	}

	rep := stream.Report()
	if rep.TotalLines != 3 || rep.IncompleteFinalLine || rep.Shallow || len(rep.PromisedCuts) != 0 ||
		string(rep.Content) != "from_c1\nchanged_in_c2\nadded_in_c3\n" {
		t.Fatalf("unexpected Report before Close: %+v", rep)
	}
	rep.Content[0] = 'Z'
	if string(stream.Report().Content) != "from_c1\nchanged_in_c2\nadded_in_c3\n" {
		t.Fatal("mutating snapshot Report.Content mutated retained stream snapshot")
	}

	// Close is idempotent, and Next/Report after Close panic as misuse.
	if err := stream.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	assertPanics(t, "Next after Close", func() {
		_, _, _ = stream.Next(ctx)
	})
	assertPanics(t, "Report after Close", func() {
		_ = stream.Report()
	})
	assertPanics(t, "nil Stream.Close", func() {
		var nilStream *blame.Stream
		_ = nilStream.Close()
	})
	assertPanics(t, "nil Stream.Next", func() {
		var nilStream *blame.Stream
		_, _, _ = nilStream.Next(ctx)
	})
	assertPanics(t, "nil Stream.Report", func() {
		var nilStream *blame.Stream
		_ = nilStream.Report()
	})
	assertPanics(t, "Open with nil ctx", func() {
		_, _ = blame.Open(nil, store, blame.Request{Start: c3, Path: "stream.txt", Options: blame.DefaultOptions()}) //nolint:staticcheck
	})

	// Mid-stream storage failure: first Next yields c3, second Next fails when
	// reading c1's blob, subsequent Next calls retain the sticky error, and
	// Blame returns (Result{}, err) without partial ranges!
	injected := &object.StorageFailureError{Location: "pack", Cause: errors.New("simulated I/O failure")}
	store.injectFailure(c1BlobID, injected)

	errStream, err := blame.Open(ctx, store, blame.Request{
		Start:   c3,
		Path:    "stream.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Open(mid-stream failure setup): %v", err)
	}
	defer func() { _ = errStream.Close() }()

	firstOKRange, firstOK, firstErr := errStream.Next(ctx)
	if firstErr != nil || !firstOK || firstOKRange.CommitID != c3.ID() {
		t.Fatalf("expected first yield before c1 failure, got (%+v, %v, %v)", firstOKRange, firstOK, firstErr)
	}
	_, secondOK, secondErr := errStream.Next(ctx)
	if secondOK || !errors.Is(secondErr, object.ErrStorageFailure) {
		t.Fatalf("expected second Next to fail with ErrStorageFailure, got (%v, %v)", secondOK, secondErr)
	}
	_, thirdOK, thirdErr := errStream.Next(ctx)
	if thirdOK || !errors.Is(thirdErr, object.ErrStorageFailure) {
		t.Fatalf("expected sticky terminal error on third Next, got (%v, %v)", thirdOK, thirdErr)
	}

	partialRes, blameErr := blame.Blame(ctx, store, blame.Request{
		Start:   c3,
		Path:    "stream.txt",
		Options: blame.DefaultOptions(),
	})
	if !errors.Is(blameErr, object.ErrStorageFailure) || len(partialRes.Ranges) != 0 {
		t.Fatalf("Blame on mid-stream error returned (%+v, %v), want empty Ranges and ErrStorageFailure", partialRes, blameErr)
	}
}

func TestPassOrderSamePathBeforeRenameEqualBlobAndDedup(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-pass",
		"REQ-blame-renames",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Merge pass order:
	// Parent 1 has renamed_from.txt (no target.txt), Parent 2 has target.txt at same path.
	// Pass 0 discovers Parent 2's same-path origin first; Pass 1 discovers Parent 1's renamed origin.
	shared1 := "line_from_renamed_parent1_with_enough_similarity_bytes_1\n"
	shared2 := "line_from_same_path_parent2_with_enough_similarity_bytes_2\n"
	extra := "shared_context_anchor_line_for_rename_pairing_333333333333\n"

	tP1 := mustBuildTree(t, store, map[string]fileSpec{
		"renamed_from.txt": regularFile(shared1 + "old_middle\n" + extra),
	}, nil)
	cP1 := mustCommit(t, store, tP1, nil, 1000, "p1\n")

	tP2 := mustBuildTree(t, store, map[string]fileSpec{
		"target.txt": regularFile("other_top\n" + shared2 + "other_bottom\n"),
	}, nil)
	cP2 := mustCommit(t, store, tP2, nil, 1100, "p2\n")

	tMerge := mustBuildTree(t, store, map[string]fileSpec{
		"target.txt": regularFile(shared1 + shared2 + extra),
	}, nil)
	cMerge := mustCommit(t, store, tMerge, []object.Commit{cP1, cP2}, 1200, "merge\n")

	resMerge, err := blame.Blame(ctx, store, blame.Request{
		Start:   cMerge,
		Path:    "target.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(merge rename + same-path) failed: %v", err)
	}
	if len(resMerge.Ranges) != 3 {
		t.Fatalf("got %d ranges (%+v), want 3", len(resMerge.Ranges), resMerge.Ranges)
	}
	if resMerge.Ranges[0].CommitID != cP1.ID() || resMerge.Ranges[0].OrigPath != "renamed_from.txt" {
		t.Fatalf("range[0] = %+v, want cP1/renamed_from.txt", resMerge.Ranges[0])
	}
	if resMerge.Ranges[1].CommitID != cP2.ID() || resMerge.Ranges[1].OrigPath != "target.txt" {
		t.Fatalf("range[1] = %+v, want cP2/target.txt", resMerge.Ranges[1])
	}
	if resMerge.Ranges[2].CommitID != cP1.ID() || resMerge.Ranges[2].OrigPath != "renamed_from.txt" {
		t.Fatalf("range[2] = %+v, want cP1/renamed_from.txt", resMerge.Ranges[2])
	}

	// Equal-blob whole-blame transfer and duplicate parent blob deduplication:
	// Both parents P3 and P4 carry identical blob B; M2 modifies line 2 on top of P3+P4 ->
	// P3 receives line 1, P4's duplicate blob is skipped! And M3 has identical blob to M2 ->
	// whole blame transfers directly to M2!
	tDup := mustBuildTree(t, store, map[string]fileSpec{
		"dup.txt": regularFile("keep\norig\n"),
	}, nil)
	cDup1 := mustCommit(t, store, tDup, nil, 2000, "dup1\n")
	cDup2 := mustCommit(t, store, tDup, nil, 2100, "dup2\n")

	tM2 := mustBuildTree(t, store, map[string]fileSpec{
		"dup.txt": regularFile("keep\nchanged\n"),
	}, nil)
	cM2 := mustCommit(t, store, tM2, []object.Commit{cDup1, cDup2}, 2200, "m2\n")
	cM3 := mustCommit(t, store, tM2, []object.Commit{cM2}, 2300, "m3 identical blob\n")

	resDup, err := blame.Blame(ctx, store, blame.Request{
		Start:   cM3,
		Path:    "dup.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(equal blob + duplicate parent blob) failed: %v", err)
	}
	if len(resDup.Ranges) != 2 || resDup.Ranges[0].CommitID != cDup1.ID() || resDup.Ranges[1].CommitID != cM2.ID() {
		t.Fatalf("unexpected ranges: %+v", resDup.Ranges)
	}

	// Options.Binary is consulted during rename scoring and propagates resolver errors:
	// when old_crlf.dat uses LF and new_crlf.dat uses CRLF (plus a NUL byte), binary
	// chunk scoring hashes fixed 64-byte blocks without CRLF normalization (suppressing
	// similarity rename pairing), whereas BinaryText normalizes CRLF during chunk
	// hashing (enabling similarity rename pairing).
	lfLines := "nul\x00shared_line_one_alpha\nnul\x00shared_line_two_beta\nnul\x00shared_line_three_gamma\nnul\x00shared_line_four_delta\n"
	crlfLines := strings.ReplaceAll(lfLines, "\n", "\r\n")
	tBin1 := mustBuildTree(t, store, map[string]fileSpec{
		"old_nul.dat": regularFile(lfLines + "tail_old\n"),
	}, nil)
	cBin1 := mustCommit(t, store, tBin1, nil, 3000, "bin1\n")
	tBin2 := mustBuildTree(t, store, map[string]fileSpec{
		"new_nul.dat": regularFile(crlfLines + "tail_new\r\n"),
	}, nil)
	cBin2 := mustCommit(t, store, tBin2, []object.Commit{cBin1}, 3100, "bin2\n")

	forceBinOpts := blame.DefaultOptions()
	forceBinOpts.IgnoreWhitespace = true
	forceBinOpts.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		return diff.BinaryBinary, nil
	})
	resForceBin, err := blame.Blame(ctx, store, blame.Request{
		Start:   cBin2,
		Path:    "new_nul.dat",
		Options: forceBinOpts,
	})
	if err != nil {
		t.Fatalf("Blame(BinaryBinary) failed: %v", err)
	}
	if len(resForceBin.Ranges) != 1 || resForceBin.Ranges[0].CommitID != cBin2.ID() {
		t.Fatalf("expected BinaryBinary to suppress similarity rename, got %+v", resForceBin.Ranges)
	}

	forceTextOpts := blame.DefaultOptions()
	forceTextOpts.IgnoreWhitespace = true
	forceTextOpts.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		return diff.BinaryText, nil
	})
	resForceText, err := blame.Blame(ctx, store, blame.Request{
		Start:   cBin2,
		Path:    "new_nul.dat",
		Options: forceTextOpts,
	})
	if err != nil {
		t.Fatalf("Blame(BinaryText) failed: %v", err)
	}
	if len(resForceText.Ranges) != 2 || resForceText.Ranges[0].CommitID != cBin1.ID() || resForceText.Ranges[0].OrigPath != "old_nul.dat" {
		t.Fatalf("expected BinaryText to follow similarity rename, got %+v", resForceText.Ranges)
	}

	binErrSentinel := errors.New("binary attribute lookup failed")
	failBinOpts := blame.DefaultOptions()
	failBinOpts.Binary = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		return diff.BinaryAuto, binErrSentinel
	})
	if _, err := blame.Blame(ctx, store, blame.Request{
		Start:   cBin2,
		Path:    "new_nul.dat",
		Options: failBinOpts,
	}); !errors.Is(err, binErrSentinel) {
		t.Fatalf("expected BinaryResolver error %v, got %v", binErrSentinel, err)
	}
}

func TestFirstParentWhitespaceAlgorithmsAndCustomSeam(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-first-parent",
		"REQ-blame-line-seam",
		"REQ-blame-options",
		"REQ-blame-endings",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// FirstParent restricts same-path, rename, move, and copy passes to parent 0.
	copiedLine := "SideBranchCopiedLineWithMoreThanFortyAlphanumericChars12345\n"
	tBase := mustBuildTree(t, store, map[string]fileSpec{
		"main.txt": regularFile("base_line\n"),
	}, nil)
	cBase := mustCommit(t, store, tBase, nil, 1000, "base\n")

	tSide := mustBuildTree(t, store, map[string]fileSpec{
		"main.txt": regularFile("base_line\n" + copiedLine),
		"side.txt": regularFile(copiedLine),
	}, nil)
	cSide := mustCommit(t, store, tSide, []object.Commit{cBase}, 1100, "side\n")

	tMerge := mustBuildTree(t, store, map[string]fileSpec{
		"main.txt": regularFile("base_line\n" + copiedLine),
		"side.txt": regularFile(copiedLine),
	}, nil)
	cMerge := mustCommit(t, store, tMerge, []object.Commit{cBase, cSide}, 1200, "merge\n")

	allOpts := blame.DefaultOptions()
	allOpts.CopyScope = blame.CopyAllFiles
	resAll, err := blame.Blame(ctx, store, blame.Request{Start: cMerge, Path: "main.txt", Options: allOpts})
	if err != nil {
		t.Fatalf("Blame(all parents) failed: %v", err)
	}
	if len(resAll.Ranges) != 2 || resAll.Ranges[1].CommitID != cSide.ID() {
		t.Fatalf("expected side parent attribution when FirstParent=false, got %+v", resAll.Ranges)
	}

	fpOpts := allOpts
	fpOpts.FirstParent = true
	resFP, err := blame.Blame(ctx, store, blame.Request{Start: cMerge, Path: "main.txt", Options: fpOpts})
	if err != nil {
		t.Fatalf("Blame(FirstParent=true) failed: %v", err)
	}
	if len(resFP.Ranges) != 2 || resFP.Ranges[0].CommitID != cBase.ID() || resFP.Ranges[1].CommitID != cMerge.ID() {
		t.Fatalf("FirstParent leaked into side parent: %+v", resFP.Ranges)
	}

	// IgnoreWhitespace (-w) and all built-in diff algorithms.
	tWS1 := mustBuildTree(t, store, map[string]fileSpec{
		"ws.txt": regularFile("alpha = 1\nbeta = 2\n"),
	}, nil)
	cWS1 := mustCommit(t, store, tWS1, nil, 2000, "ws1\n")

	tWS2 := mustBuildTree(t, store, map[string]fileSpec{
		"ws.txt": regularFile("  alpha   =   1\t\nbeta = 2\n"),
	}, nil)
	cWS2 := mustCommit(t, store, tWS2, []object.Commit{cWS1}, 2100, "ws2 reindent\n")

	resExactWS, err := blame.Blame(ctx, store, blame.Request{Start: cWS2, Path: "ws.txt", Options: blame.DefaultOptions()})
	if err != nil {
		t.Fatal(err)
	}
	if len(resExactWS.Ranges) != 2 || resExactWS.Ranges[0].CommitID != cWS2.ID() {
		t.Fatalf("expected whitespace edit attributed to cWS2 when IgnoreWhitespace=false: %+v", resExactWS.Ranges)
	}

	for _, alg := range []lines.Algorithm{lines.Myers(), lines.Minimal(), lines.Patience(), lines.Histogram()} {
		wsOpts := blame.DefaultOptions()
		wsOpts.IgnoreWhitespace = true
		wsOpts.Algorithm = alg
		resIgnoreWS, err := blame.Blame(ctx, store, blame.Request{Start: cWS2, Path: "ws.txt", Options: wsOpts})
		if err != nil {
			t.Fatalf("Blame(IgnoreWhitespace, %s) failed: %v", lines.AlgorithmName(alg), err)
		}
		if len(resIgnoreWS.Ranges) != 1 || resIgnoreWS.Ranges[0].CommitID != cWS1.ID() || resIgnoreWS.Ranges[0].LineCount != 2 {
			t.Fatalf("Blame(IgnoreWhitespace, %s) = %+v, want all lines on cWS1", lines.AlgorithmName(alg), resIgnoreWS.Ranges)
		}
	}

	// Custom AlgorithmFunc: broken partition fails ValidatePartition; algorithm error wraps in LineAlgorithmFailedError.
	badPartitionOpts := blame.DefaultOptions()
	badPartitionOpts.Algorithm = lines.AlgorithmFunc(func(_ context.Context, _, _ []lines.Line) ([]lines.RangePair, error) {
		// Return out-of-bounds/incomplete partition on non-empty diff.
		return []lines.RangePair{{
			Matched: true,
			Old:     lines.Range{Start: 0, Count: 999},
			New:     lines.Range{Start: 0, Count: 999},
		}}, nil
	})
	if _, err := blame.Blame(ctx, store, blame.Request{Start: cWS2, Path: "ws.txt", Options: badPartitionOpts}); !errors.Is(err, lines.ErrInvalidAlgorithmAnswer) {
		t.Fatalf("expected lines.ErrInvalidAlgorithmAnswer from ValidatePartition, got %v", err)
	}

	boomOpts := blame.DefaultOptions()
	boomOpts.Algorithm = lines.AlgorithmFunc(func(_ context.Context, _, _ []lines.Line) ([]lines.RangePair, error) {
		return nil, errors.New("custom solver boom")
	})
	if _, err := blame.Blame(ctx, store, blame.Request{Start: cWS2, Path: "ws.txt", Options: boomOpts}); !errors.Is(err, lines.ErrLineAlgorithmFailed) {
		t.Fatalf("expected lines.ErrLineAlgorithmFailed, got %v", err)
	}
}

func TestBoundariesExclusionsShallowPromisedSinceAndUncommitted(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-exclusions",
		"REQ-blame-since",
		"REQ-blame-boundaries",
		"REQ-blame-inputs",
		"REQ-blame-read-only",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	t1 := mustBuildTree(t, store, map[string]fileSpec{
		"b.txt": regularFile("line1\nline2\nline3\n"),
	}, nil)
	c1 := mustCommit(t, store, t1, nil, 1000, "c1\n")

	t2 := mustBuildTree(t, store, map[string]fileSpec{
		"b.txt": regularFile("line1\nchanged_c2\nline3\n"),
	}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 2000, "c2\n")

	t3 := mustBuildTree(t, store, map[string]fileSpec{
		"b.txt": regularFile("line1\nchanged_c2\nchanged_c3\n"),
	}, nil)
	c3 := mustCommit(t, store, t3, []object.Commit{c2}, 3000, "c3\n")

	// 1. Excludes: ^c2 stops passing at c2 and marks c2 as BoundaryExcluded (retaining c2 as owner!).
	resEx, err := blame.Blame(ctx, store, blame.Request{
		Start:    c3,
		Excludes: []object.Commit{c2},
		Path:     "b.txt",
		Options:  blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(Excludes) failed: %v", err)
	}
	if len(resEx.Ranges) != 2 {
		t.Fatalf("got %d ranges (%+v), want 2", len(resEx.Ranges), resEx.Ranges)
	}
	if r0 := resEx.Ranges[0]; r0.CommitID != c2.ID() || !r0.IsBoundary() || r0.Boundary != blame.BoundaryExcluded || r0.Root || r0.LineCount != 2 {
		t.Fatalf("Excludes range[0] = %+v", r0)
	}
	if r1 := resEx.Ranges[1]; r1.CommitID != c3.ID() || r1.IsBoundary() || r1.Root || r1.LineCount != 1 {
		t.Fatalf("Excludes range[1] = %+v", r1)
	}

	// 2. Since cutoff: Since=2500 stops passing at c2 (time 2000 < 2500), retaining c2 with BoundarySince!
	sinceOpts := blame.DefaultOptions()
	sinceOpts.Since = opt.Of(int64(2500))
	resSince, err := blame.Blame(ctx, store, blame.Request{
		Start:   c3,
		Path:    "b.txt",
		Options: sinceOpts,
	})
	if err != nil {
		t.Fatalf("Blame(Since) failed: %v", err)
	}
	if len(resSince.Ranges) != 2 ||
		resSince.Ranges[0].CommitID != c2.ID() || !resSince.Ranges[0].IsBoundary() || resSince.Ranges[0].Boundary != blame.BoundarySince || resSince.Ranges[0].Root {
		t.Fatalf("Since ranges = %+v", resSince.Ranges)
	}

	// 3. Shallow boundary: marking c2 shallow stops passing at c2 with BoundaryShallow, Root=false, Report.Shallow=true.
	shallowReader := shallow.WithBoundaries(store, []object.ID{c2.ID()})
	resShallow, err := blame.Blame(ctx, shallowReader, blame.Request{
		Start:   c3,
		Path:    "b.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(Shallow) failed: %v", err)
	}
	if !resShallow.Report.Shallow || len(resShallow.Ranges) != 2 ||
		resShallow.Ranges[0].CommitID != c2.ID() || !resShallow.Ranges[0].IsBoundary() ||
		resShallow.Ranges[0].Boundary != blame.BoundaryShallow || resShallow.Ranges[0].Root {
		t.Fatalf("Shallow result = %+v", resShallow)
	}

	// 4. Absent promised parent: marking cp1 promised stops at wire-backed cp2 without implicit fetch and records PromisedCuts.
	promStore := newMemObjectStore(object.SHA1)
	tp1 := mustBuildTree(t, promStore, map[string]fileSpec{"p.txt": regularFile("a\n")}, nil)
	cp1 := mustCommit(t, promStore, tp1, nil, 1000, "cp1\n")
	tp2 := mustBuildTree(t, promStore, map[string]fileSpec{"p.txt": regularFile("a\nb\n")}, nil)
	cp2Mem := mustCommit(t, promStore, tp2, []object.Commit{cp1}, 2000, "cp2\n")
	rawCP2, err := object.ReadAll(ctx, cp2Mem)
	if err != nil {
		t.Fatal(err)
	}
	lazyCP2Obj, err := object.NewLazyObject(cp2Mem.ID(), object.KindCommit, object.NewBytesContent(rawCP2), promStore)
	if err != nil {
		t.Fatal(err)
	}
	promStore.put(lazyCP2Obj)
	cp2 := lazyCP2Obj.(object.Commit)
	promStore.markPromised(cp1.ID(), "origin")

	resProm, err := blame.Blame(ctx, promStore, blame.Request{
		Start:   cp2,
		Path:    "p.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(promised parent) failed: %v", err)
	}
	if len(resProm.Report.PromisedCuts) != 1 || resProm.Report.PromisedCuts[0].ID != cp1.ID() || !resProm.Report.PromisedCuts[0].Started {
		t.Fatalf("expected PromisedCut on %s, got %+v", cp1.ID(), resProm.Report.PromisedCuts)
	}
	if len(resProm.Ranges) != 1 || resProm.Ranges[0].CommitID != cp2.ID() || resProm.Ranges[0].LineCount != 2 {
		t.Fatalf("expected lines retained at cp2 on promised parent cut, got %+v", resProm.Ranges)
	}

	// 5. Synthetic UncommittedContent (existing path, AllowNewPath, and ExtraParents).
	tSide := mustBuildTree(t, store, map[string]fileSpec{
		"b.txt": regularFile("side_merge_line\n"),
	}, nil)
	cSide := mustCommit(t, store, tSide, []object.Commit{c1}, 2500, "side\n")

	resUncomm, err := blame.Blame(ctx, store, blame.Request{
		Start: c3,
		Path:  "b.txt",
		Uncommitted: &blame.UncommittedContent{
			Bytes:        []byte("line1\nworking_tree_edit\nside_merge_line\n"),
			ExtraParents: []object.Commit{cSide},
		},
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(Uncommitted) failed: %v", err)
	}
	if len(resUncomm.Ranges) != 3 {
		t.Fatalf("got %d uncommitted ranges (%+v), want 3", len(resUncomm.Ranges), resUncomm.Ranges)
	}
	if r0 := resUncomm.Ranges[0]; r0.CommitID != c1.ID() || r0.Uncommitted || !r0.Root {
		t.Fatalf("uncommitted range[0] = %+v", r0)
	}
	if r1 := resUncomm.Ranges[1]; !r1.Uncommitted || r1.CommitID.IsSet() || r1.OrigPath != "b.txt" || r1.FinalStart != 1 || r1.LineCount != 1 {
		t.Fatalf("uncommitted range[1] = %+v", r1)
	}
	if r2 := resUncomm.Ranges[2]; r2.CommitID != cSide.ID() || r2.Uncommitted || r2.FinalStart != 2 {
		t.Fatalf("uncommitted range[2] = %+v", r2)
	}

	// New path in UncommittedContent requires AllowNewPath = true.
	if _, err := blame.Blame(ctx, store, blame.Request{
		Start:       c3,
		Path:        "brand_new.txt",
		Uncommitted: &blame.UncommittedContent{Bytes: []byte("fresh\n"), AllowNewPath: false},
		Options:     blame.DefaultOptions(),
	}); !errors.Is(err, blame.ErrPathUnavailable) {
		t.Fatalf("expected ErrPathUnavailable when AllowNewPath=false, got %v", err)
	}

	resNewUncomm, err := blame.Blame(ctx, store, blame.Request{
		Start:       c3,
		Path:        "brand_new.txt",
		Uncommitted: &blame.UncommittedContent{Bytes: []byte("fresh\n"), AllowNewPath: true},
		Options:     blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(AllowNewPath=true) failed: %v", err)
	}
	if len(resNewUncomm.Ranges) != 1 || !resNewUncomm.Ranges[0].Uncommitted || resNewUncomm.Ranges[0].CommitID.IsSet() {
		t.Fatalf("AllowNewPath=true ranges = %+v", resNewUncomm.Ranges)
	}

	// 6. UncommittedContent.{Mode, BaseTree} validation, typechanges, and staged renames:
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, badMode := range []object.Mode{object.ModeDir, object.ModeGitlink, object.Mode(0o140000)} {
		var invOpt *blame.InvalidOptionsError
		if _, err := blame.Open(canceledCtx, store, blame.Request{
			Start:       c3,
			Path:        "b.txt",
			Uncommitted: &blame.UncommittedContent{Bytes: []byte("x\n"), Mode: badMode},
			Options:     blame.DefaultOptions(),
		}); !errors.As(err, &invOpt) || invOpt.Option != "Uncommitted.Mode" {
			t.Fatalf("Mode=%o: expected InvalidOptionsError(Uncommitted.Mode) ahead of canceled ctx, got %v", badMode, err)
		}
	}

	emptyTree256, err := object.NewTree(ctx, object.SHA256, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, badTree := range []object.Tree{
		emptyTree256,
		stubBadTree{fmt: object.Format(99), id: t1.ID(), kind: object.KindTree},
		stubBadTree{fmt: object.SHA1, id: object.ID{}, kind: object.KindTree},
		stubBadTree{fmt: object.SHA1, id: t1.ID(), kind: object.KindBlob},
	} {
		var invOpt *blame.InvalidOptionsError
		if _, err := blame.Open(canceledCtx, store, blame.Request{
			Start:       c3,
			Path:        "b.txt",
			Uncommitted: &blame.UncommittedContent{Bytes: []byte("x\n"), BaseTree: badTree},
			Options:     blame.DefaultOptions(),
		}); !errors.As(err, &invOpt) || invOpt.Option != "Uncommitted.BaseTree" {
			t.Fatalf("BaseTree=%+v: expected InvalidOptionsError(Uncommitted.BaseTree), got %v", badTree, err)
		}
	}

	// Regular <-> symlink uncommitted typechange controls Textconv and stops same-path passing!
	tType := mustBuildTree(t, store, map[string]fileSpec{
		"reg_to_sym": regularFile("line1\n"),
		"sym_to_reg": symlinkFile("line1\n"),
	}, nil)
	cType := mustCommit(t, store, tType, nil, 4000, "type base\n")

	tcCalls := 0
	typeOpts := blame.DefaultOptions()
	typeOpts.FollowRenames = false
	typeOpts.AllowProgramExec = true
	typeOpts.Textconv = func(_ context.Context, in content.TextconvInput) ([]byte, error) {
		tcCalls++
		return append([]byte("TC:"), in.Content...), nil
	}

	// Regular -> uncommitted symlink: Textconv does NOT run on uncommitted symlink, and same-path passing stops!
	resRegToSym, err := blame.Blame(ctx, store, blame.Request{
		Start: cType,
		Path:  "reg_to_sym",
		Uncommitted: &blame.UncommittedContent{
			Bytes: []byte("line1\n"),
			Mode:  object.ModeSymlink,
		},
		Options: typeOpts,
	})
	if err != nil {
		t.Fatalf("Blame(regular -> uncommitted symlink) failed: %v", err)
	}
	if tcCalls != 0 || len(resRegToSym.Ranges) != 1 || !resRegToSym.Ranges[0].Uncommitted || string(resRegToSym.Report.Content) != "line1\n" {
		t.Fatalf("unexpected regular->symlink uncommitted result (tcCalls=%d): %+v", tcCalls, resRegToSym)
	}

	// Symlink -> uncommitted regular: Textconv DOES run on uncommitted regular, and same-path passing stops!
	tcCalls = 0
	resSymToReg, err := blame.Blame(ctx, store, blame.Request{
		Start: cType,
		Path:  "sym_to_reg",
		Uncommitted: &blame.UncommittedContent{
			Bytes: []byte("line1\n"),
			Mode:  object.ModeRegular,
		},
		Options: typeOpts,
	})
	if err != nil {
		t.Fatalf("Blame(symlink -> uncommitted regular) failed: %v", err)
	}
	if tcCalls != 1 || len(resSymToReg.Ranges) != 1 || !resSymToReg.Ranges[0].Uncommitted || string(resSymToReg.Report.Content) != "TC:line1\n" {
		t.Fatalf("unexpected symlink->regular uncommitted result (tcCalls=%d): %+v", tcCalls, resSymToReg)
	}

	// Staged rename via UncommittedContent.BaseTree:
	// Start has old_staged.txt; BaseTree deletes old_staged.txt and adds new_staged.txt!
	renLines := "staged_rename_anchor_line_one_1111111111\nstaged_rename_anchor_line_two_2222222222\n"
	tStagedBase := mustBuildTree(t, store, map[string]fileSpec{
		"old_staged.txt": regularFile(renLines),
	}, nil)
	cStagedBase := mustCommit(t, store, tStagedBase, nil, 5000, "before git mv\n")
	tIndexAfterMv := mustBuildTree(t, store, map[string]fileSpec{
		"new_staged.txt": regularFile(renLines),
	}, nil)

	resStagedMv, err := blame.Blame(ctx, store, blame.Request{
		Start: cStagedBase,
		Path:  "new_staged.txt",
		Uncommitted: &blame.UncommittedContent{
			Bytes:    []byte(renLines + "dirty_worktree_line\n"),
			BaseTree: tIndexAfterMv,
		},
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(staged rename via BaseTree) failed: %v", err)
	}
	if len(resStagedMv.Ranges) != 2 ||
		resStagedMv.Ranges[0].CommitID != cStagedBase.ID() || resStagedMv.Ranges[0].OrigPath != "old_staged.txt" || resStagedMv.Ranges[0].LineCount != 2 ||
		!resStagedMv.Ranges[1].Uncommitted || resStagedMv.Ranges[1].OrigPath != "new_staged.txt" || resStagedMv.Ranges[1].LineCount != 1 {
		t.Fatalf("unexpected staged rename ranges: %+v", resStagedMv.Ranges)
	}

	// 7. Minimal unbound object.Reader (returning raw unbound Commit, Tree, and Blob values)
	// succeeds across Blame, CopyAllFiles (-C -C -C), Excludes, ParentOverrides, and reverse blame!
	unboundReader := newPlainUnboundReader(store)
	unboundC1 := mustUnboundCommit(t, unboundReader, c1.ID())
	unboundC2 := mustUnboundCommit(t, unboundReader, c2.ID())
	unboundC3 := mustUnboundCommit(t, unboundReader, c3.ID())

	copyAllOpts := blame.DefaultOptions()
	copyAllOpts.CopyScope = blame.CopyAllFiles
	resUnboundFwd, err := blame.Blame(ctx, unboundReader, blame.Request{
		Start:    unboundC3,
		Excludes: []object.Commit{unboundC1},
		Path:     "b.txt",
		Options:  copyAllOpts,
	})
	if err != nil {
		t.Fatalf("Blame(unbound reader, forward + Excludes + CopyAllFiles) failed: %v", err)
	}
	if len(resUnboundFwd.Ranges) != 3 ||
		resUnboundFwd.Ranges[0].CommitID != c1.ID() || resUnboundFwd.Ranges[0].Boundary != blame.BoundaryExcluded ||
		resUnboundFwd.Ranges[1].CommitID != c2.ID() ||
		resUnboundFwd.Ranges[2].CommitID != c3.ID() {
		t.Fatalf("unexpected unbound forward ranges: %+v", resUnboundFwd.Ranges)
	}

	resUnboundRev, err := blame.Blame(ctx, unboundReader, blame.Request{
		Start:      unboundC1,
		ReverseEnd: unboundC3,
		Path:       "b.txt",
		Options:    copyAllOpts,
	})
	if err != nil {
		t.Fatalf("Blame(unbound reader, reverse) failed: %v", err)
	}
	if len(resUnboundRev.Ranges) != 3 ||
		resUnboundRev.Ranges[0].CommitID != c3.ID() || resUnboundRev.Ranges[0].IsBoundary() ||
		resUnboundRev.Ranges[1].CommitID != c1.ID() || resUnboundRev.Ranges[1].Boundary != blame.BoundaryExcluded ||
		resUnboundRev.Ranges[2].CommitID != c2.ID() {
		t.Fatalf("unexpected unbound reverse ranges: %+v", resUnboundRev.Ranges)
	}

	ovUnboundReader := shallow.WithParentOverrides(unboundReader, map[object.ID][]object.ID{
		unboundC2.ID(): nil,
	})
	resUnboundOv, err := blame.Blame(ctx, ovUnboundReader, blame.Request{
		Start:   unboundC3,
		Path:    "b.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(unbound reader + ParentOverrides) failed: %v", err)
	}
	if len(resUnboundOv.Ranges) != 2 ||
		resUnboundOv.Ranges[0].CommitID != c2.ID() || !resUnboundOv.Ranges[0].Root || resUnboundOv.Ranges[0].LineCount != 2 ||
		resUnboundOv.Ranges[1].CommitID != c3.ID() {
		t.Fatalf("unexpected unbound ParentOverrides ranges: %+v", resUnboundOv.Ranges)
	}
}

func TestBlameUniversalPropertiesRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-selection-union",
		"REQ-blame-coordinates",
		"REQ-blame-stream",
		"REQ-blame-read-only",
		"REQ-blame-live",
		"REQ-blame-finite",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		store := newMemObjectStore(object.SHA1)
		numCommits := rapid.IntRange(1, 5).Draw(rt, "numCommits")
		commits := make([]object.Commit, 0, numCommits)

		vocab := []string{
			"alpha_statement_with_more_than_twenty_alnum_chars_1",
			"  alpha_statement_with_more_than_twenty_alnum_chars_1  ",
			"beta_computation_block_for_testing_copy_and_move_222",
			"short_1",
			"short_2",
			"gamma_line_three",
		}

		for i := range numCommits {
			nLines := rapid.IntRange(0, 8).Draw(rt, fmt.Sprintf("nLines_%d", i))
			var sb strings.Builder
			for j := range nLines {
				sb.WriteString(rapid.SampledFrom(vocab).Draw(rt, fmt.Sprintf("line_%d_%d", i, j)))
				if j+1 < nLines || rapid.Bool().Draw(rt, fmt.Sprintf("trailingLF_%d", i)) {
					sb.WriteByte('\n')
				}
			}
			tr := mustBuildTree(t, store, map[string]fileSpec{
				"main.txt":  regularFile(sb.String()),
				"other.txt": regularFile(vocab[2] + "\n"),
			}, nil)
			var parents []object.Commit
			if i > 0 {
				pIdx := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p0_%d", i))
				parents = append(parents, commits[pIdx])
				if i > 1 && rapid.Bool().Draw(rt, fmt.Sprintf("isMerge_%d", i)) {
					p2Idx := rapid.IntRange(0, i-1).Draw(rt, fmt.Sprintf("p1_%d", i))
					if p2Idx != pIdx {
						parents = append(parents, commits[p2Idx])
					}
				}
			}
			c := mustCommit(t, store, tr, parents, int64(1000+i*100), fmt.Sprintf("c%d\n", i))
			commits = append(commits, c)
		}

		tip := commits[len(commits)-1]
		opts := blame.DefaultOptions()
		opts.IgnoreWhitespace = rapid.Bool().Draw(rt, "ignoreWS")
		opts.FirstParent = rapid.Bool().Draw(rt, "firstParent")
		opts.DetectMoves = rapid.Bool().Draw(rt, "detectMoves")
		opts.CopyScope = rapid.SampledFrom([]blame.CopyScope{
			blame.CopyNone,
			blame.CopyModified,
			blame.CopyCreatedOrModified,
			blame.CopyAllFiles,
		}).Draw(rt, "copyScope")
		for idx, c := range commits {
			if rapid.Bool().Draw(rt, fmt.Sprintf("ignoreCommit_%d", idx)) {
				opts.IgnoreRevs = append(opts.IgnoreRevs, c.ID())
			}
		}

		// Read tip content to draw valid line selectors when non-empty.
		tipTree, err := tip.Tree(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		tipEntry, err := tipTree.Entry(ctx, "main.txt")
		if err != nil {
			rt.Fatal(err)
		}
		tipBlob, err := store.Object(ctx, tipEntry.TargetID())
		if err != nil {
			rt.Fatal(err)
		}
		tipBytes, err := object.ReadAll(ctx, tipBlob)
		if err != nil {
			rt.Fatal(err)
		}
		totalLines := len(lines.SplitLines(tipBytes))
		if totalLines > 0 && rapid.Bool().Draw(rt, "useRanges") {
			k := rapid.IntRange(1, 3).Draw(rt, "numRangeSpecs")
			for sIdx := range k {
				a := rapid.IntRange(1, totalLines).Draw(rt, fmt.Sprintf("rStart_%d", sIdx))
				b := rapid.IntRange(1, totalLines+2).Draw(rt, fmt.Sprintf("rEnd_%d", sIdx))
				opts.Ranges = append(opts.Ranges, blame.RangeSpec{
					StartKind: blame.AnchorLine,
					StartLine: a,
					EndKind:   blame.EndLine,
					EndLine:   b,
				})
			}
		}

		beforeIDs := store.snapshotIDs()

		wantIntervals, err := blame.ResolveRanges(ctx, tipBytes, opts.Ranges, blame.RangeResolveOptions{})
		if err != nil {
			rt.Fatalf("ResolveRanges failed: %v", err)
		}
		wantSelected := make([]bool, totalLines)
		for _, iv := range wantIntervals {
			for ln := iv.Start; ln < iv.End; ln++ {
				wantSelected[ln] = true
			}
		}

		req := blame.Request{Start: tip, Path: "main.txt", Options: opts}
		res, err := blame.Blame(ctx, store, req)
		if err != nil {
			rt.Fatalf("Blame failed: %v", err)
		}

		// Also consume via Open + Stream.Next and verify coalesced equivalence.
		stream, err := blame.Open(ctx, store, req)
		if err != nil {
			rt.Fatalf("Open failed: %v", err)
		}
		var streamed []blame.Range
		for {
			r, ok, nErr := stream.Next(ctx)
			if nErr != nil {
				_ = stream.Close()
				rt.Fatalf("Stream.Next failed: %v", nErr)
			}
			if !ok {
				break
			}
			if !r.GroupBoundary || r.LineCount <= 0 || r.OrigStart < 0 || r.FinalStart < 0 {
				_ = stream.Close()
				rt.Fatalf("invalid streamed range: %+v", r)
			}
			streamed = append(streamed, r)
		}
		streamRep := stream.Report()
		if err := stream.Close(); err != nil {
			rt.Fatalf("Stream.Close: %v", err)
		}

		afterIDs := store.snapshotIDs()
		if !slices.Equal(beforeIDs, afterIDs) {
			rt.Fatalf("store mutated during blame: before=%d after=%d", len(beforeIDs), len(afterIDs))
		}

		if streamRep.TotalLines != totalLines || res.Report.TotalLines != totalLines {
			rt.Fatalf("TotalLines mismatch: stream=%d res=%d want=%d", streamRep.TotalLines, res.Report.TotalLines, totalLines)
		}
		if !slices.Equal(streamRep.Content, tipBytes) || !slices.Equal(res.Report.Content, tipBytes) {
			rt.Fatalf("Report.Content mismatch: stream=%q res=%q want=%q", streamRep.Content, res.Report.Content, tipBytes)
		}

		// Verify exact selected-line partition in both streamed and Blame outputs.
		checkSelectedPartition := func(label string, ranges []blame.Range, requireSorted bool) {
			seen := make([]bool, totalLines)
			for idx, r := range ranges {
				if requireSorted && idx > 0 && ranges[idx-1].FinalStart+ranges[idx-1].LineCount > r.FinalStart {
					rt.Fatalf("%s ranges out of order at %d: %+v then %+v", label, idx, ranges[idx-1], r)
				}
				if r.FinalStart < 0 || r.FinalStart+r.LineCount > totalLines {
					rt.Fatalf("%s range out of bounds: %+v (totalLines=%d)", label, r, totalLines)
				}
				for ln := r.FinalStart; ln < r.FinalStart+r.LineCount; ln++ {
					if !wantSelected[ln] {
						rt.Fatalf("%s attributed unselected line %d in %+v", label, ln, r)
					}
					if seen[ln] {
						rt.Fatalf("%s attributed line %d more than once", label, ln)
					}
					seen[ln] = true
				}
			}
			if !slices.Equal(seen, wantSelected) {
				rt.Fatalf("%s selected line coverage %v != want %v", label, seen, wantSelected)
			}
		}
		checkSelectedPartition("stream", streamed, false)
		checkSelectedPartition("Blame", res.Ranges, true)

		// Verify sorting + coalescing streamed matches res.Ranges 1:1.
		slices.SortFunc(streamed, func(a, b blame.Range) int {
			return cmp.Compare(a.FinalStart, b.FinalStart)
		})
		perLineBlame := make([]blame.Range, totalLines)
		for _, r := range res.Ranges {
			for i := range r.LineCount {
				single := r
				single.OrigStart = r.OrigStart + i
				single.FinalStart = r.FinalStart + i
				single.LineCount = 1
				perLineBlame[r.FinalStart+i] = single
			}
		}
		for _, r := range streamed {
			for i := range r.LineCount {
				gotLine := perLineBlame[r.FinalStart+i]
				wantLine := r
				wantLine.OrigStart = r.OrigStart + i
				wantLine.FinalStart = r.FinalStart + i
				wantLine.LineCount = 1
				wantLine.GroupBoundary = true
				if gotLine != wantLine {
					rt.Fatalf("line %d mismatch between Stream (%+v) and Blame (%+v)", r.FinalStart+i, wantLine, gotLine)
				}
			}
		}
	})
}

func TestUnpersistedInMemoryBaseTreeAndCommits(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-inputs",
		"REQ-blame-read-only",
		"REQ-blame-renames",
		"REQ-blame-copy-strength",
		"REQ-blame-copy-score",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Persist a base commit c1 with origin.txt in store.
	sharedLine := "alphaBravoCharlieDeltaEchoFoxtrot0123456789SharedOriginLine\n"
	c1Blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(sharedLine))
	if err != nil {
		t.Fatal(err)
	}
	c1Entry, err := object.NewEntry("origin.txt", object.ModeRegular, c1Blob)
	if err != nil {
		t.Fatal(err)
	}
	c1Tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{c1Entry})
	if err != nil {
		t.Fatal(err)
	}
	ident1 := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1000}}
	c1, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: c1Tree, Author: ident1, Committer: ident1, Message: object.NewStringContent("c1\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(c1Blob, c1Tree, c1)
	persistedBefore := store.snapshotIDs()

	// Case A: UncommittedContent.BaseTree built with unpersisted in-memory NewBlob
	// (e.g. intent-to-add / read-only index tree synthesis) with AllowNewPath=false.
	intentEmptyBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(""))
	if err != nil {
		t.Fatal(err)
	}
	baseTreeInMem, err := object.ModifyTree(ctx, object.SHA1, c1Tree, object.MustNewTreeEdit("newstaged.txt", object.ModeExecutable, intentEmptyBlob))
	if err != nil {
		t.Fatal(err)
	}

	copyOpts := blame.DefaultOptions()
	copyOpts.CopyScope = blame.CopyCreatedOrModified

	resBase, err := blame.Blame(ctx, store, blame.Request{
		Start: c1,
		Path:  "newstaged.txt",
		Uncommitted: &blame.UncommittedContent{
			Bytes:        []byte(sharedLine + "brand-new-working-line\n"),
			BaseTree:     baseTreeInMem,
			AllowNewPath: false,
		},
		Options: copyOpts,
	})
	if err != nil {
		t.Fatalf("Blame with unpersisted in-memory BaseTree failed: %v", err)
	}
	if len(resBase.Ranges) != 2 {
		t.Fatalf("expected 2 ranges, got %+v", resBase.Ranges)
	}
	if resBase.Ranges[0].Uncommitted || resBase.Ranges[0].CommitID != c1.ID() || resBase.Ranges[0].OrigPath != "origin.txt" {
		t.Fatalf("expected copied line 0 attributed to c1:origin.txt, got %+v", resBase.Ranges[0])
	}
	if !resBase.Ranges[1].Uncommitted || resBase.Ranges[1].OrigPath != "newstaged.txt" {
		t.Fatalf("expected working line 1 attributed to uncommitted newstaged.txt, got %+v", resBase.Ranges[1])
	}

	// Case B: Wire-decoded BaseTree whose leaf entry at path references an unpersisted blob ID.
	baseRaw, err := object.ReadAll(ctx, baseTreeInMem)
	if err != nil {
		t.Fatal(err)
	}
	wireBaseTree, err := object.NewLazyObject(baseTreeInMem.ID(), object.KindTree, object.NewBytesContent(baseRaw), store)
	if err != nil {
		t.Fatal(err)
	}
	resWireBase, err := blame.Blame(ctx, store, blame.Request{
		Start: c1,
		Path:  "newstaged.txt",
		Uncommitted: &blame.UncommittedContent{
			Bytes:        []byte("working-only\n"),
			BaseTree:     wireBaseTree.(object.Tree),
			AllowNewPath: false,
		},
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame with wire BaseTree referencing unpersisted leaf blob failed: %v", err)
	}
	if len(resWireBase.Ranges) != 1 || !resWireBase.Ranges[0].Uncommitted {
		t.Fatalf("unexpected wire BaseTree ranges: %+v", resWireBase.Ranges)
	}

	// Case C: Unpersisted in-memory chain c1 (stored) <- c2 (unpersisted rename + extra file) <- c3 (unpersisted copy + edit)
	// exercising prepareCommitOrigin, findSamePathOrigin, findRenamedOrigin, and detectCrossFileCopies without store persistence.
	c2ExtraLine := "kiloLimaMikeNovemberOscarPapaQuebecRomeoSierra9876543210Extra\n"
	c2RenamedBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(sharedLine+"c2-added-line\n"))
	if err != nil {
		t.Fatal(err)
	}
	c2ExtraBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(c2ExtraLine))
	if err != nil {
		t.Fatal(err)
	}
	eRenamed, err := object.NewEntry("renamed.txt", object.ModeRegular, c2RenamedBlob)
	if err != nil {
		t.Fatal(err)
	}
	eExtra, err := object.NewEntry("donor.txt", object.ModeRegular, c2ExtraBlob)
	if err != nil {
		t.Fatal(err)
	}
	c2Tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{eRenamed, eExtra})
	if err != nil {
		t.Fatal(err)
	}
	ident2 := object.Identity{Name: "B", Email: "b@c", When: object.RecordedTime{Seconds: 2000}}
	c2, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: c2Tree, Parents: []object.Commit{c1}, Author: ident2, Committer: ident2, Message: object.NewStringContent("c2\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	c3Blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(sharedLine+"c2-added-line\n"+c2ExtraLine+"c3-tail\n"))
	if err != nil {
		t.Fatal(err)
	}
	eC3, err := object.NewEntry("renamed.txt", object.ModeRegular, c3Blob)
	if err != nil {
		t.Fatal(err)
	}
	c3Tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{eC3})
	if err != nil {
		t.Fatal(err)
	}
	ident3 := object.Identity{Name: "C", Email: "c@d", When: object.RecordedTime{Seconds: 3000}}
	c3, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: c3Tree, Parents: []object.Commit{c2}, Author: ident3, Committer: ident3, Message: object.NewStringContent("c3\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	inMemOpts := blame.DefaultOptions()
	inMemOpts.DetectMoves = true
	inMemOpts.CopyScope = blame.CopyAllFiles

	resInMem, err := blame.Blame(ctx, store, blame.Request{
		Start:   c3,
		Path:    "renamed.txt",
		Options: inMemOpts,
	})
	if err != nil {
		t.Fatalf("Blame over unpersisted in-memory commits/trees/blobs failed: %v", err)
	}
	if len(resInMem.Ranges) != 4 {
		t.Fatalf("expected 4 ranges across c1/c2/donor/c3, got %+v", resInMem.Ranges)
	}
	if resInMem.Ranges[0].CommitID != c1.ID() || resInMem.Ranges[0].OrigPath != "origin.txt" {
		t.Fatalf("line 0 = %+v, want c1:origin.txt", resInMem.Ranges[0])
	}
	if resInMem.Ranges[1].CommitID != c2.ID() || resInMem.Ranges[1].OrigPath != "renamed.txt" {
		t.Fatalf("line 1 = %+v, want c2:renamed.txt", resInMem.Ranges[1])
	}
	if resInMem.Ranges[2].CommitID != c2.ID() || resInMem.Ranges[2].OrigPath != "donor.txt" {
		t.Fatalf("line 2 = %+v, want c2:donor.txt", resInMem.Ranges[2])
	}
	if resInMem.Ranges[3].CommitID != c3.ID() || resInMem.Ranges[3].OrigPath != "renamed.txt" {
		t.Fatalf("line 3 = %+v, want c3:renamed.txt", resInMem.Ranges[3])
	}

	if after := store.snapshotIDs(); !slices.Equal(persistedBefore, after) {
		t.Fatalf("store mutated during in-memory blame: before=%v after=%v", persistedBefore, after)
	}
}

type mockBlameGraphAccel struct {
	object.ReaderDecorator
	corr  map[object.ID]uint64
	bloom map[object.ID]map[string]bool
}

var _ revision.GraphAccelerator = (*mockBlameGraphAccel)(nil)

func (m *mockBlameGraphAccel) CommitterTime(_ context.Context, _ object.ID) (int64, bool, error) {
	return 0, false, nil
}

func (m *mockBlameGraphAccel) CommitGeneration(_ context.Context, id object.ID) (uint32, uint64, bool, error) {
	c, ok := m.corr[id]
	return uint32(c), c, ok, nil
}

func (m *mockBlameGraphAccel) MayContainChangedPath(_ context.Context, id object.ID, path string) (bool, error) {
	if pm, ok := m.bloom[id]; ok {
		return pm[path], nil
	}
	return true, nil
}

func (m *mockBlameGraphAccel) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := m.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, m), nil
}

func TestBlameBloomAndGenerationAcceleration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Deep poisoned root c0 -> c1 (changes target.txt) -> c2 (touches only other.txt) -> c3 (changes line 2 of target.txt).
	t0 := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("old0\n")}, nil)
	c0 := mustCommit(t, store, t0, nil, 100, "c0\n")
	t1 := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("line1\nline2-v1\n")}, nil)
	c1 := mustCommit(t, store, t1, []object.Commit{c0}, 200, "c1\n")
	t2 := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("line1\nline2-v1\n"), "other.txt": regularFile("x\n")}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 300, "c2\n")
	t3 := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("line1\nline2-v3\n"), "other.txt": regularFile("x\n")}, nil)
	c3 := mustCommit(t, store, t3, []object.Commit{c2}, 400, "c3\n")

	// Poison c0 AND t2:
	// - Generation-bounded Excludes=[c1] must stop at c1 without reading c0!
	// - Changed-path Bloom on c2 ("target.txt": false) must bypass opening t2!
	store.injectFailure(c0.ID(), &object.CorruptError{ID: c0.ID(), Detail: "c0 must not be read under generation-bounded Excludes"})
	store.injectFailure(t2.ID(), &object.CorruptError{ID: t2.ID(), Detail: "t2 must not be opened when Bloom says target.txt unchanged"})

	accel := &mockBlameGraphAccel{
		ReaderDecorator: object.ReaderDecorator{Base: store},
		corr: map[object.ID]uint64{
			c0.ID(): 100,
			c1.ID(): 200,
			c2.ID(): 300,
			c3.ID(): 400,
		},
		bloom: map[object.ID]map[string]bool{
			c2.ID(): {"target.txt": false, "other.txt": true},
			c3.ID(): {"target.txt": true},
		},
	}
	c1Bound := object.BindReader(c1, accel).(object.Commit)
	c3Bound := object.BindReader(c3, accel).(object.Commit)

	res, err := blame.Blame(ctx, accel, blame.Request{
		Start:    c3Bound,
		Excludes: []object.Commit{c1Bound},
		Path:     "target.txt",
		Options:  blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Bloom+generation accelerated Blame failed: %v", err)
	}
	if len(res.Ranges) != 2 ||
		res.Ranges[0].CommitID != c1.ID() || res.Ranges[0].Boundary != blame.BoundaryExcluded ||
		res.Ranges[1].CommitID != c3.ID() || res.Ranges[1].Boundary != blame.BoundaryNone {
		t.Fatalf("accelerated Blame ranges = %+v", res.Ranges)
	}
}

func TestStreamOctopusMergePriorityQueueSiftDownOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	tBase := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("b1\nb2\nb3\n")}, nil)
	cBase := mustCommit(t, store, tBase, nil, 50, "base\n")

	// Three parallel branch tips with committer times 300, 200, 100 pushed in that order:
	// popping 300 moves 100 to heap root, requiring siftDown below 200 so Stream yields 300 -> 200 -> 100.
	tP2 := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("p2\nb2\nb3\n")}, nil)
	cP2 := mustCommit(t, store, tP2, []object.Commit{cBase}, 300, "p2\n")

	tP3 := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("b1\np3\nb3\n")}, nil)
	cP3 := mustCommit(t, store, tP3, []object.Commit{cBase}, 200, "p3\n")

	tP1 := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("b1\nb2\np1\n")}, nil)
	cP1 := mustCommit(t, store, tP1, []object.Commit{cBase}, 100, "p1\n")

	tMerge := mustBuildTree(t, store, map[string]fileSpec{"target.txt": regularFile("p2\np3\np1\n")}, nil)
	cMerge := mustCommit(t, store, tMerge, []object.Commit{cP2, cP3, cP1}, 400, "octopus\n")

	stream, err := blame.Open(ctx, store, blame.Request{
		Start:   cMerge,
		Path:    "target.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Open(octopus): %v", err)
	}
	var gotOrder []object.ID
	for {
		rng, ok, err := stream.Next(ctx)
		if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
		if !ok {
			break
		}
		gotOrder = append(gotOrder, rng.CommitID)
	}
	wantOrder := []object.ID{cP2.ID(), cP3.ID(), cP1.ID()}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("Stream.Next resolution order = %v, want %v (300 -> 200 -> 100)", gotOrder, wantOrder)
	}
}

func TestBlameNonRootWithKnownAbsentPromisedParentIsNotMarkedRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fullStore := newMemObjectStore(object.SHA1)

	tPromised := mustBuildTree(t, fullStore, map[string]fileSpec{"target.txt": regularFile("base1\nbase2\n")}, nil)
	cPromised := mustCommit(t, fullStore, tPromised, nil, 100, "promised\n")

	tA := mustBuildTree(t, fullStore, map[string]fileSpec{"target.txt": regularFile("a1\nbase2\n")}, nil)
	cAMem := mustCommit(t, fullStore, tA, []object.Commit{cPromised}, 200, "cA\n")

	tB := mustBuildTree(t, fullStore, map[string]fileSpec{"target.txt": regularFile("base1\nb2\n")}, nil)
	cBMem := mustCommit(t, fullStore, tB, []object.Commit{cPromised}, 300, "cB\n")

	tM := mustBuildTree(t, fullStore, map[string]fileSpec{"target.txt": regularFile("a1\nb2\n")}, nil)
	cMMem := mustCommit(t, fullStore, tM, []object.Commit{cBMem, cAMem}, 400, "merge\n")

	// Partial store missing cPromised as a promised object, with wire-backed commits so parent
	// lookups resolve through partialStore rather than in-memory Commit payloads: cB (t=300)
	// visits first and records cPromised in GraphTracker's absentSet, then cA (t=200) visits
	// second with ExpandParents filtering cPromised out and returning an empty slice.
	partialStore := newMemObjectStore(object.SHA1)
	for id, obj := range fullStore.objects {
		if id == cPromised.ID() || id == cAMem.ID() || id == cBMem.ID() || id == cMMem.ID() {
			continue
		}
		partialStore.put(obj)
	}
	putWireCommit := func(cMem object.Commit) object.Commit {
		raw, err := object.ReadAll(ctx, cMem)
		if err != nil {
			t.Fatal(err)
		}
		lazyObj, err := object.NewLazyObject(cMem.ID(), object.KindCommit, object.NewBytesContent(raw), partialStore)
		if err != nil {
			t.Fatal(err)
		}
		partialStore.put(lazyObj)
		return lazyObj.(object.Commit)
	}
	cA := putWireCommit(cAMem)
	cB := putWireCommit(cBMem)
	cM := putWireCommit(cMMem)
	partialStore.markPromised(cPromised.ID(), "origin")

	res, err := blame.Blame(ctx, partialStore, blame.Request{
		Start:   cM,
		Path:    "target.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame(diamond over absent promised parent): %v", err)
	}
	if len(res.Report.PromisedCuts) != 1 || res.Report.PromisedCuts[0].ID != cPromised.ID() {
		t.Fatalf("PromisedCuts = %+v, want [%s]", res.Report.PromisedCuts, cPromised.ID())
	}
	if len(res.Ranges) != 2 {
		t.Fatalf("len(Ranges) = %d, want 2 (%+v)", len(res.Ranges), res.Ranges)
	}
	if res.Ranges[0].CommitID != cA.ID() || res.Ranges[1].CommitID != cB.ID() {
		t.Fatalf("Ranges commits = [%s, %s], want [%s, %s]", res.Ranges[0].CommitID, res.Ranges[1].CommitID, cA.ID(), cB.ID())
	}
	for _, rng := range res.Ranges {
		if rng.Root {
			t.Fatalf("non-root commit %s with absent promised parent marked Root=true: %+v", rng.CommitID, rng)
		}
	}
}

type blameCountingShallowSource struct {
	calls    int
	boundary []object.ID
}

func (s *blameCountingShallowSource) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.calls++
	return slices.Clone(s.boundary), nil
}

func TestBlameAndStreamNextCacheShallowBoundaryQueries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	t1 := mustBuildTree(t, store, map[string]fileSpec{"a.txt": regularFile("l1\nl2\nl3\n")}, nil)
	c1 := mustCommit(t, store, t1, nil, 100, "c1\n")
	t2 := mustBuildTree(t, store, map[string]fileSpec{"a.txt": regularFile("l1\nl2-mod\nl3\n")}, nil)
	c2 := mustCommit(t, store, t2, []object.Commit{c1}, 200, "c2\n")
	t3 := mustBuildTree(t, store, map[string]fileSpec{"a.txt": regularFile("l1\nl2-mod\nl3-mod\n")}, nil)
	c3 := mustCommit(t, store, t3, []object.Commit{c2}, 300, "c3\n")

	src := &blameCountingShallowSource{boundary: []object.ID{c1.ID()}}
	wrapped := shallow.WithSource(store, src)
	startObj, err := wrapped.Object(ctx, c3.ID())
	if err != nil {
		t.Fatal(err)
	}

	res, err := blame.Blame(ctx, wrapped, blame.Request{
		Start:   startObj.(object.Commit),
		Path:    "a.txt",
		Options: blame.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Blame: %v", err)
	}
	if len(res.Ranges) != 3 {
		t.Fatalf("len(Ranges) = %d, want 3", len(res.Ranges))
	}
	if src.calls != 1 {
		t.Fatalf("ShallowBoundary calls across full Blame(Open + multi-step Next) = %d, want 1", src.calls)
	}
}

func assertPanics(tb testing.TB, label string, fn func()) {
	tb.Helper()
	defer func() {
		if recover() == nil {
			tb.Fatalf("%s: expected panic, did not panic", label)
		}
	}()
	fn()
}
