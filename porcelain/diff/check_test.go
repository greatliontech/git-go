package diff_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestResolveAttrRule(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-check-inputs")

	def := whitespace.Rule{Flags: whitespace.DefaultFlags, TabWidth: 0}

	setRule, err := porcdiff.ResolveAttrRule(def, attr.SetState())
	if err != nil {
		t.Fatalf("ResolveAttrRule(set): %v", err)
	}
	wantSet := whitespace.TrailingSpace | whitespace.SpaceBeforeTab | whitespace.IndentWithNonTab |
		whitespace.BlankAtEOL | whitespace.BlankAtEOF | whitespace.IncompleteLine
	if setRule.Flags != wantSet || setRule.TabWidth != whitespace.DefaultTabWidth {
		t.Fatalf("ResolveAttrRule(set) = %+v, want Flags=%#x TabWidth=8", setRule, wantSet)
	}
	setCustomTW, err := porcdiff.ResolveAttrRule(whitespace.Rule{Flags: 0, TabWidth: 4}, attr.SetState())
	if err != nil || setCustomTW.Flags != wantSet || setCustomTW.TabWidth != 4 {
		t.Fatalf("ResolveAttrRule(set, tw=4) = (%+v, %v), want Flags=%#x TabWidth=4", setCustomTW, err, wantSet)
	}

	unsetRule, err := porcdiff.ResolveAttrRule(whitespace.Rule{Flags: whitespace.DefaultFlags, TabWidth: 4}, attr.UnsetState())
	if err != nil || unsetRule.Flags != 0 || unsetRule.TabWidth != 4 {
		t.Fatalf("ResolveAttrRule(unset) = (%+v, %v)", unsetRule, err)
	}

	valRule, err := porcdiff.ResolveAttrRule(def, attr.ValueState("-trail,tab-in-indent,tabwidth=2"))
	if err != nil || (valRule.Flags&whitespace.TrailingSpace) != 0 || (valRule.Flags&whitespace.TabInIndent) == 0 || valRule.TabWidth != 2 {
		t.Fatalf("ResolveAttrRule(value) = (%+v, %v)", valRule, err)
	}

	if _, err := porcdiff.ResolveAttrRule(def, attr.ValueState("tabwidth=99")); !errors.Is(err, whitespace.ErrInvalidRule) {
		t.Fatalf("ResolveAttrRule(badValue) = %v, want ErrInvalidRule", err)
	}

	unspecRule, err := porcdiff.ResolveAttrRule(whitespace.Rule{Flags: whitespace.TabInIndent, TabWidth: 0}, attr.UnspecifiedState())
	if err != nil || unspecRule.Flags != whitespace.TabInIndent || unspecRule.TabWidth != whitespace.DefaultTabWidth {
		t.Fatalf("ResolveAttrRule(unspecified) = (%+v, %v)", unspecRule, err)
	}

	for _, st := range []attr.State{attr.UnspecifiedState(), attr.SetState(), attr.UnsetState(), attr.ValueState("blank-at-eol")} {
		for _, badDef := range []whitespace.Rule{
			{Flags: whitespace.DefaultFlags, TabWidth: -5},
			{Flags: whitespace.DefaultFlags, TabWidth: 64},
			{Flags: whitespace.TabInIndent | whitespace.IndentWithNonTab, TabWidth: 8},
		} {
			if _, err := porcdiff.ResolveAttrRule(badDef, st); !errors.Is(err, whitespace.ErrInvalidRule) {
				t.Fatalf("ResolveAttrRule(%+v, %+v) = %v, want ErrInvalidRule", badDef, st, err)
			}
		}
	}
}

func TestWhitespaceRulesAndConflictMarkerSize(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-check-inputs")

	if got := porcdiff.ResolveConflictMarkerSize(""); got != porcdiff.DefaultConflictMarkerSize {
		t.Fatalf("ResolveConflictMarkerSize(\"\") = %d", got)
	}
	if got := porcdiff.ResolveConflictMarkerSize("0"); got != porcdiff.DefaultConflictMarkerSize {
		t.Fatalf("ResolveConflictMarkerSize(\"0\") = %d", got)
	}
	if got := porcdiff.ResolveConflictMarkerSize("invalid"); got != porcdiff.DefaultConflictMarkerSize {
		t.Fatalf("ResolveConflictMarkerSize(\"invalid\") = %d", got)
	}
	if got := porcdiff.ResolveConflictMarkerSize("11"); got != 11 {
		t.Fatalf("ResolveConflictMarkerSize(\"11\") = %d, want 11", got)
	}
	if got := porcdiff.ResolveConflictMarkerSize(" \t9"); got != 9 {
		t.Fatalf("ResolveConflictMarkerSize(\" \\t9\") = %d, want 9", got)
	}
	if got := porcdiff.ResolveConflictMarkerSize("2147483648"); got != porcdiff.DefaultConflictMarkerSize {
		t.Fatalf("ResolveConflictMarkerSize(\"2147483648\") = %d, want 7", got)
	}

	ctx := context.Background()

	// Set, Unset, and empty-Value conflict-marker-size attributes substitute DefaultConflictMarkerSize (7)
	// rather than keeping a custom defaultMarkerSize (12).
	for _, st := range []attr.State{attr.SetState(), attr.UnsetState(), attr.ValueState("")} {
		stCopy := st
		resolver := porcdiff.AttrRuleResolver(attr.ReaderFunc(func(_ context.Context, _ string, names []string) ([]attr.State, error) {
			out := make([]attr.State, len(names))
			for i, name := range names {
				if name == "conflict-marker-size" {
					out[i] = stCopy
				} else {
					out[i] = attr.UnspecifiedState()
				}
			}
			return out, nil
		}))
		_, gotMarker, rErr := resolver(ctx, "f.txt", whitespace.DefaultRule(), 12)
		if rErr != nil || gotMarker != porcdiff.DefaultConflictMarkerSize {
			t.Fatalf("AttrRuleResolver(%v) markerSize = (%d, %v), want (7, nil)", stCopy, gotMarker, rErr)
		}
	}
	if _, err := porcdiff.CheckWhitespace(ctx, nil, porcdiff.CheckOptions{
		DefaultRule: whitespace.Rule{Flags: whitespace.TabInIndent | whitespace.IndentWithNonTab, TabWidth: 8},
	}); !errors.Is(err, porcdiff.ErrInvalidOptions) || !errors.Is(err, whitespace.ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidOptions wrapping whitespace.ErrInvalidRule for mutually exclusive DefaultRule, got %v", err)
	}
	for _, badTW := range []int{-1, 64} {
		if _, err := porcdiff.CheckWhitespace(ctx, nil, porcdiff.CheckOptions{
			DefaultRule: whitespace.Rule{Flags: whitespace.DefaultFlags, TabWidth: badTW},
		}); !errors.Is(err, porcdiff.ErrInvalidOptions) || !errors.Is(err, whitespace.ErrInvalidRule) {
			t.Fatalf("expected ErrInvalidOptions wrapping whitespace.ErrInvalidRule for TabWidth=%d, got %v", badTW, err)
		}
	}
	if _, err := porcdiff.CheckWhitespace(ctx, nil, porcdiff.CheckOptions{
		ConflictMarkerSize: -1,
	}); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for negative ConflictMarkerSize, got %v", err)
	}
	if _, err := porcdiff.CheckWhitespace(ctx, nil, porcdiff.CheckOptions{
		Content: content.Options{
			Lines: lines.Options{ContextLines: -1},
		},
	}); !errors.Is(err, porcdiff.ErrInvalidOptions) || !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected ErrInvalidOptions wrapping lines.ErrInvalidLineOptions, got %v", err)
	}
	if _, err := porcdiff.CheckWhitespace(ctx, nil, porcdiff.CheckOptions{
		Content: content.Options{
			BinarySizeThreshold: -1,
		},
	}); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for negative BinarySizeThreshold, got %v", err)
	}

	store := newMemObjectReader()
	blobID := store.putBlob([]byte("<<<<<<< HEAD\ntrailing   \n"))
	singlePair := []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Path: "a.txt", Mode: object.ModeRegular, ID: blobID, Present: true},
	}}

	// Plain zero-value DefaultRule and ConflictMarkerSize == 0 checks neither whitespace flags nor conflict markers.
	zeroRes, err := porcdiff.CheckWhitespace(ctx, singlePair, porcdiff.CheckOptions{
		Source:  diff.ReaderContentSource(store),
		Content: content.DefaultOptions(),
	})
	if err != nil || zeroRes.HasErrors {
		t.Fatalf("expected zero findings for literal zero DefaultRule & ConflictMarkerSize, got (%+v, %v)", zeroRes, err)
	}

	// Missing Source translates *diff.InvalidComparisonOptionsError to *InvalidOptionsError.
	if _, err := porcdiff.CheckWhitespace(ctx, singlePair, porcdiff.DefaultCheckOptions()); !errors.Is(err, porcdiff.ErrInvalidOptions) || errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidOptions (distinct from diff.ErrInvalidComparisonOptions) when Source is missing, got %v", err)
	}

	for _, badTW := range []int{-1, 64} {
		opts := porcdiff.DefaultCheckOptions()
		opts.Source = diff.ReaderContentSource(store)
		opts.RuleResolver = func(_ context.Context, _ string, _ whitespace.Rule, _ int) (whitespace.Rule, int, error) {
			return whitespace.Rule{Flags: whitespace.DefaultFlags, TabWidth: badTW}, 0, nil
		}
		if _, err := porcdiff.CheckWhitespace(ctx, singlePair, opts); !errors.Is(err, porcdiff.ErrInvalidOptions) || !errors.Is(err, whitespace.ErrInvalidRule) {
			t.Fatalf("expected ErrInvalidOptions wrapping whitespace.ErrInvalidRule for RuleResolver TabWidth=%d, got %v", badTW, err)
		}
	}
	optsZeroTW := porcdiff.DefaultCheckOptions()
	optsZeroTW.Source = diff.ReaderContentSource(store)
	optsZeroTW.RuleResolver = func(_ context.Context, _ string, _ whitespace.Rule, _ int) (whitespace.Rule, int, error) {
		return whitespace.Rule{Flags: 0, TabWidth: 0}, 0, nil
	}
	zeroMarkerRes, err := porcdiff.CheckWhitespace(ctx, singlePair, optsZeroTW)
	if err != nil {
		t.Fatalf("expected RuleResolver TabWidth=0 and markerSize=0 to succeed cleanly, got %v", err)
	}
	if zeroMarkerRes.HasErrors {
		t.Fatalf("expected RuleResolver markerSize=0 to disable conflict-marker checking even when ConflictMarkerSize=7, got %+v", zeroMarkerRes.Findings)
	}
}

func TestCheckWhitespaceFindings(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-check-inputs",
		"REQ-patch-check-scan",
		"REQ-patch-check-result",
		"REQ-patch-nondirectory",
	)

	ctx := context.Background()
	store := newMemObjectReader()

	idOld := store.putBlob([]byte("normal\n"))
	idNew := store.putBlob([]byte(
		"normal\n" +
			"trailing   \n" +
			" \tspace-before-tab\n" +
			"    four-spaces\n" +
			"<<<<<<< HEAD\n" +
			"=======\n" +
			">>>>>>> branch\n" +
			"\n" +
			"\n",
	))
	idIncomplete := store.putBlob([]byte("no-nl"))
	idSymlink := store.putBlob([]byte("target-without-nl"))
	idBinary := store.putBlob([]byte{0x00, 0x01, 0x02, ' ', ' ', '\n'})
	subID := computeObjectID(object.SHA1, object.KindCommit, []byte("subcommit"))

	rule, err := whitespace.ParseRule("trailing-space,space-before-tab,indent-with-non-tab,incomplete-line,tabwidth=4")
	if err != nil {
		t.Fatalf("whitespace.ParseRule: %v", err)
	}

	pairs := []diff.TreeDifference{
		// Modified text file with trailing whitespace, space-before-tab, indent-with-non-tab, conflict markers, and blank-at-eof.
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Path: "sub/bad.txt", Mode: object.ModeRegular, ID: idOld, Present: true},
			New:    diff.Side{Path: "sub/bad.txt", Mode: object.ModeRegular, ID: idNew, Present: true},
		},
		// Added text file with incomplete final line.
		{
			Status: diff.StatusAdded,
			New:    diff.Side{Path: "sub/incomplete.txt", Mode: object.ModeRegular, ID: idIncomplete, Present: true},
		},
		// Symlink without final newline -> whitespace.IncompleteLine must be cleared for symlinks.
		{
			Status: diff.StatusAdded,
			New:    diff.Side{Path: "sub/link", Mode: object.ModeSymlink, ID: idSymlink, Present: true},
		},
		// Gitlink (submodule) -> synthetic "Subproject commit <id>\n" without hitting ObjectReader.
		{
			Status: diff.StatusAdded,
			New:    diff.Side{Path: "sub/mod", Mode: object.ModeGitlink, ID: subID, Present: true},
		},
		// Binary new side -> skipped by --check.
		{
			Status: diff.StatusAdded,
			New:    diff.Side{Path: "sub/bin.dat", Mode: object.ModeRegular, ID: idBinary, Present: true},
		},
		// Deleted file (new side absent) -> skipped by --check.
		{
			Status: diff.StatusDeleted,
			Old:    diff.Side{Path: "sub/deleted.txt", Mode: object.ModeRegular, ID: idNew, Present: true},
		},
	}

	opts := porcdiff.DefaultCheckOptions()
	opts.DefaultRule = rule
	opts.RelativePrefix = "sub/"
	opts.Source = diff.ReaderContentSource(store)

	res, err := porcdiff.CheckWhitespace(ctx, pairs, opts)
	if err != nil {
		t.Fatalf("CheckWhitespace: %v", err)
	}
	if !res.HasErrors {
		t.Fatalf("expected HasErrors = true")
	}

	wantFindings := []porcdiff.WhitespaceFinding{
		{Kind: porcdiff.FindingWhitespace, Path: "bad.txt", Line: 2, Flags: whitespace.BlankAtEOL, AddedLine: "trailing   "},
		{Kind: porcdiff.FindingWhitespace, Path: "bad.txt", Line: 3, Flags: whitespace.SpaceBeforeTab, AddedLine: " \tspace-before-tab"},
		{Kind: porcdiff.FindingWhitespace, Path: "bad.txt", Line: 4, Flags: whitespace.IndentWithNonTab, AddedLine: "    four-spaces"},
		{Kind: porcdiff.FindingConflictMarker, Path: "bad.txt", Line: 5},
		{Kind: porcdiff.FindingConflictMarker, Path: "bad.txt", Line: 6},
		{Kind: porcdiff.FindingConflictMarker, Path: "bad.txt", Line: 7},
		{Kind: porcdiff.FindingBlankAtEOF, Path: "bad.txt", Line: 8, Flags: whitespace.BlankAtEOF},
		{Kind: porcdiff.FindingIncompleteLine, Path: "incomplete.txt", Line: 1, Flags: whitespace.IncompleteLine},
	}
	if len(res.Findings) != len(wantFindings) {
		t.Fatalf("Findings = %+v, want %+v", res.Findings, wantFindings)
	}
	for i, want := range wantFindings {
		if res.Findings[i] != want {
			t.Fatalf("Findings[%d] = %+v, want %+v", i, res.Findings[i], want)
		}
	}

	// Worktree new side with InboundConverter normalizes CRLF -> LF before checking.
	wtOpts := porcdiff.DefaultCheckOptions()
	wtOpts.WorktreeNewSide = true
	wtOpts.Source = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) { return 7, nil },
		ReadFunc: func(c context.Context, _ diff.Side) ([]byte, error) {
			if isNew, _ := diff.SideDirection(c); isNew {
				return []byte("clean\r\n"), nil
			}
			return nil, errors.New("unexpected old side read")
		},
	}
	wtOpts.InboundConverter = diff.InboundConverterFunc(func(_ context.Context, _ string, data []byte) ([]byte, bool, error) {
		norm := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		return norm, !bytes.Equal(norm, data), nil
	})
	wtRes, err := porcdiff.CheckWhitespace(ctx, []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Path: "wt.txt", Mode: object.ModeRegular, Present: true},
	}}, wtOpts)
	if err != nil || wtRes.HasErrors {
		t.Fatalf("expected clean worktree CRLF check after InboundConverter, got (%+v, %v)", wtRes, err)
	}

	// Worktree old side via Source whose size exceeds BinarySizeThreshold (so old is pre-classified binary)
	// while LF new side is within threshold must still run InboundConverter on p.Old so unchanged trailing-space lines
	// are not misclassified as newly added whitespace errors.
	wtOldPreBinNewID := store.putBlob([]byte("keep\ntrailing   \n")) // 17 bytes <= 20
	baseStoreSrc := diff.ReaderContentSource(store)
	rawOldWT := []byte("keep\r\ntrailing   \r\nextra\r\n") // 26 bytes > 20
	wtOldPreOpts := porcdiff.DefaultCheckOptions()
	wtOldPreOpts.WorktreeOldSide = true
	wtOldPreOpts.Source = diff.FuncContentSource{
		SizeFunc: func(c context.Context, side diff.Side) (uint64, error) {
			if isNew, _ := diff.SideDirection(c); !isNew {
				return uint64(len(rawOldWT)), nil
			}
			return baseStoreSrc.Size(c, side)
		},
		ReadFunc: func(c context.Context, side diff.Side) ([]byte, error) {
			if isNew, _ := diff.SideDirection(c); !isNew {
				return bytes.Clone(rawOldWT), nil
			}
			return baseStoreSrc.Read(c, side)
		},
	}
	wtOldPreOpts.InboundConverter = diff.InboundConverterFunc(func(_ context.Context, _ string, data []byte) ([]byte, bool, error) {
		norm := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		return norm, !bytes.Equal(norm, data), nil
	})
	wtOldPreOpts.Content.BinarySizeThreshold = 20
	wtOldPreBinRes, err := porcdiff.CheckWhitespace(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    diff.Side{Path: "wt-old.txt", Mode: object.ModeRegular, Present: true},
		New:    diff.Side{Path: "wt-old.txt", Mode: object.ModeRegular, ID: wtOldPreBinNewID, Present: true},
	}}, wtOldPreOpts)
	if err != nil || wtOldPreBinRes.HasErrors {
		t.Fatalf("expected clean CheckWhitespace when worktree p.Old via SideContent exceeds BinarySizeThreshold, got (%+v, %v)", wtOldPreBinRes, err)
	}

	// Binary new side skips loading old side (no Blob.Open on old side and no ComparisonTooLargeError on old worktree side).
	oldEntry, oldTextBlob := makeBlobEntry("skip.bin", object.ModeRegular, []byte("old text line 1\nold text line 2\n"))
	newEntry, _ := makeBlobEntry("skip.bin", object.ModeRegular, []byte("new\x00binary"))
	binSkipOpts := porcdiff.DefaultCheckOptions()
	binSkipOpts.WorktreeOldSide = true
	binSkipOpts.InboundConverter = diff.InboundConverterFunc(func(_ context.Context, _ string, data []byte) ([]byte, bool, error) {
		return data, false, nil
	})
	binSkipOpts.Content.Lines.MaxComparisonSize = 4
	binSkipRes, err := porcdiff.CheckWhitespace(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    diff.Side{Path: "skip.bin", Mode: object.ModeRegular, ID: oldTextBlob.ID(), Present: true, Entry: oldEntry},
		New:    diff.Side{Path: "skip.bin", Mode: object.ModeRegular, ID: newEntry.TargetID(), Present: true, Entry: newEntry},
	}}, binSkipOpts)
	if err != nil || binSkipRes.HasErrors || oldTextBlob.openCalls.Load() != 0 {
		t.Fatalf("binary new side must skip loading old side: res=%+v err=%v oldOpens=%d", binSkipRes, err, oldTextBlob.openCalls.Load())
	}

	// AttrRuleResolver wires attr.Reader into RuleResolver cleanly (including nil and nil attr.ReaderFunc)
	// (REQ-patch-check-inputs) and directory row rejection (REQ-patch-nondirectory).
	var nilAttrReaderFunc attr.ReaderFunc
	nilAttrOpts := porcdiff.DefaultCheckOptions()
	nilAttrOpts.DefaultRule = rule
	nilAttrOpts.RelativePrefix = "sub/"
	nilAttrOpts.Source = diff.ReaderContentSource(store)
	nilAttrOpts.RuleResolver = porcdiff.AttrRuleResolver(nilAttrReaderFunc)
	if nilAttrRes, err := porcdiff.CheckWhitespace(ctx, pairs[:1], nilAttrOpts); err != nil || !nilAttrRes.HasErrors {
		t.Fatalf("CheckWhitespace with nil AttrRuleResolver = (%+v, %v), want default rule findings", nilAttrRes, err)
	}

	attrOpts := porcdiff.DefaultCheckOptions()
	attrOpts.Source = diff.ReaderContentSource(store)
	attrOpts.RuleResolver = porcdiff.AttrRuleResolver(
		attr.ReaderFunc(func(_ context.Context, _ string, names []string) ([]attr.State, error) {
			out := make([]attr.State, len(names))
			for i, n := range names {
				switch n {
				case "whitespace":
					out[i] = attr.UnsetState()
				case "conflict-marker-size":
					out[i] = attr.ValueState("10")
				default:
					out[i] = attr.UnspecifiedState()
				}
			}
			return out, nil
		}),
	)
	attrRes, err := porcdiff.CheckWhitespace(ctx, pairs[:1], attrOpts)
	if err != nil {
		t.Fatalf("CheckWhitespace with AttrRuleResolver: %v", err)
	}
	if attrRes.HasErrors {
		t.Fatalf("expected no whitespace or 7-char marker findings when -whitespace and conflict-marker-size=10, got %+v", attrRes.Findings)
	}

	failAttrOpts := porcdiff.DefaultCheckOptions()
	failAttrOpts.Source = diff.ReaderContentSource(store)
	failAttrOpts.RuleResolver = porcdiff.AttrRuleResolver(
		attr.ReaderFunc(func(_ context.Context, _ string, _ []string) ([]attr.State, error) {
			return nil, errors.New("attr store failed")
		}),
	)
	if _, err := porcdiff.CheckWhitespace(ctx, pairs[:1], failAttrOpts); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("expected attr.ErrUnavailable from failing AttrRuleResolver in CheckWhitespace, got %v", err)
	}

	badAttrOpts := porcdiff.DefaultCheckOptions()
	badAttrOpts.Source = diff.ReaderContentSource(store)
	badAttrOpts.RuleResolver = porcdiff.AttrRuleResolver(
		attr.MapReader(map[string]map[string]attr.State{
			"sub/bad.txt": {"whitespace": attr.ValueState("tab-in-indent,indent-with-non-tab")},
		}),
	)
	if _, err := porcdiff.CheckWhitespace(ctx, pairs[:1], badAttrOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) || !errors.Is(err, whitespace.ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidOptions wrapping whitespace.ErrInvalidRule from invalid whitespace attribute, got %v", err)
	}

	// FuncContentSource skips ReadFunc on -diff (BinaryBinary), > BinarySizeThreshold, and ModeGitlink sides.
	var checkSizeCalls, checkReadCalls int
	sideSrcOpts := porcdiff.DefaultCheckOptions()
	sideSrcOpts.Content.BinarySizeThreshold = 10
	sideSrcOpts.Content.Profiles = content.ProfileResolverFunc(func(_ context.Context, path string) (content.PathProfile, error) {
		if path == "nodiff.txt" {
			return content.PathProfile{Binary: diff.BinaryBinary}, nil
		}
		return content.DefaultProfile(), nil
	})
	sideSrcOpts.Source = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, side diff.Side) (uint64, error) {
			checkSizeCalls++
			if side.Path == "nodiff.txt" {
				return 5, nil
			}
			return 25, nil
		},
		ReadFunc: func(_ context.Context, side diff.Side) ([]byte, error) {
			checkReadCalls++
			return nil, errors.New("unexpected ReadFunc call for " + side.Path)
		},
	}
	sideSrcRes, err := porcdiff.CheckWhitespace(ctx, []diff.TreeDifference{
		{Status: diff.StatusAdded, New: diff.Side{Present: true, Path: "nodiff.txt", Mode: object.ModeRegular, ID: idNew}},
		{Status: diff.StatusAdded, New: diff.Side{Present: true, Path: "over.bin", Mode: object.ModeRegular, ID: idNew}},
		{Status: diff.StatusAdded, New: diff.Side{Present: true, Path: "sub/mod", Mode: object.ModeGitlink, ID: subID}},
	}, sideSrcOpts)
	if err != nil || sideSrcRes.HasErrors || checkSizeCalls != 2 || checkReadCalls != 0 {
		t.Fatalf("CheckWhitespace(FuncContentSource) = (res=%+v, err=%v, size=%d, read=%d), want clean with size=2 read=0", sideSrcRes, err, checkSizeCalls, checkReadCalls)
	}

	// ModeGitlink side skips Source.Size/Read and synthesizes "Subproject commit <id>\n" for line comparison.
	var gitlinkSizeCalls, gitlinkReadCalls int
	gitlinkBodyWithBlankEOF := []byte("Subproject commit " + subID.String() + "\n\n")
	gitlinkCheckOpts := porcdiff.DefaultCheckOptions()
	gitlinkCheckOpts.Source = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, side diff.Side) (uint64, error) {
			gitlinkSizeCalls++
			if side.Mode == object.ModeGitlink {
				return 0, errors.New("unexpected SizeFunc call on ModeGitlink")
			}
			return uint64(len(gitlinkBodyWithBlankEOF)), nil
		},
		ReadFunc: func(_ context.Context, side diff.Side) ([]byte, error) {
			gitlinkReadCalls++
			if side.Mode == object.ModeGitlink {
				return nil, errors.New("unexpected ReadFunc call on ModeGitlink")
			}
			return bytes.Clone(gitlinkBodyWithBlankEOF), nil
		},
	}
	gitlinkRes, err := porcdiff.CheckWhitespace(ctx, []diff.TreeDifference{{
		Status: diff.StatusTypeChanged,
		Old:    diff.Side{Present: true, Path: "mod-to-file", Mode: object.ModeGitlink, ID: subID},
		New:    diff.Side{Present: true, Path: "mod-to-file", Mode: object.ModeRegular, ID: idNew},
	}}, gitlinkCheckOpts)
	if err != nil || !gitlinkRes.HasErrors || len(gitlinkRes.Findings) != 1 ||
		gitlinkRes.Findings[0] != (porcdiff.WhitespaceFinding{Kind: porcdiff.FindingBlankAtEOF, Path: "mod-to-file", Line: 2, Flags: whitespace.BlankAtEOF}) ||
		gitlinkSizeCalls != 1 || gitlinkReadCalls != 1 {
		t.Fatalf("CheckWhitespace(ModeGitlink -> ModeRegular with ContentSourceSideFunc) = (res=%+v, err=%v, size=%d, read=%d)", gitlinkRes, err, gitlinkSizeCalls, gitlinkReadCalls)
	}

	dirPair := []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Present: true, Path: "dir", Mode: object.ModeDir},
	}}
	if _, err := porcdiff.CheckWhitespace(ctx, dirPair, porcdiff.DefaultCheckOptions()); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions on directory row in CheckWhitespace, got %v", err)
	}
}

func TestRapidCheckWhitespaceConflictAndEOLProperties(t *testing.T) {
	stipulate.Covers(t, "REQ-patch-check-scan")
	t.Parallel()

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		body := rapid.StringMatching(`[a-zA-Z0-9_]{1,12}`).Draw(rt, "body")
		trailingSpaces := rapid.IntRange(0, 3).Draw(rt, "trailingSpaces")
		hasCR := rapid.Bool().Draw(rt, "hasCR")
		crAllowed := rapid.Bool().Draw(rt, "crAllowed")

		line := body + strings.Repeat(" ", trailingSpaces)
		if hasCR {
			line += "\r"
		}
		line += "\n"

		flags := whitespace.BlankAtEOL
		if crAllowed {
			flags |= whitespace.CRAtEOL
		}
		store := newMemObjectReader()
		idNew := store.putBlob([]byte(line))
		opts := porcdiff.DefaultCheckOptions()
		opts.DefaultRule = whitespace.Rule{Flags: flags, TabWidth: 8}
		opts.Source = diff.ReaderContentSource(store)
		res, err := porcdiff.CheckWhitespace(ctx, []diff.TreeDifference{{
			Status: diff.StatusAdded,
			New:    diff.Side{Path: "f.txt", Mode: object.ModeRegular, ID: idNew, Present: true},
		}}, opts)
		if err != nil {
			rt.Fatalf("CheckWhitespace: %v", err)
		}
		wantBlank := trailingSpaces > 0 || (hasCR && !crAllowed)
		if wantBlank != res.HasErrors {
			rt.Fatalf("line %q (crAllowed=%v): HasErrors=%v, want %v", line, crAllowed, res.HasErrors, wantBlank)
		}
	})

	// EntryContentSource() on an ID-only Side maps to porcdiff.ErrInvalidOptions (not diff.ErrCapabilityUnavailable).
	store := newMemObjectReader()
	idNew := store.putBlob([]byte("hello \n"))
	entryOnlyCheck := porcdiff.DefaultCheckOptions()
	entryOnlyCheck.Source = diff.EntryContentSource()
	if _, err := porcdiff.CheckWhitespace(ctx, []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Path: "f.txt", Mode: object.ModeRegular, ID: idNew, Present: true},
	}}, entryOnlyCheck); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("CheckWhitespace(EntryContentSource on ID-only side) = %v, want porcdiff.ErrInvalidOptions", err)
	}
}
