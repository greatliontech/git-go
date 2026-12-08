package content_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestComputeStatNativeClassificationAndOmission(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-numstat",
		"REQ-patch-stat-data",
		"REQ-patch-stat-native",
		"REQ-patch-stat-entries",
		"REQ-patch-nondirectory",
		"REQ-patch-submodule",
	)

	ctx := context.Background()

	// 1. NUL-containing binary file is classified as binary in ComputeStat even when ForceText=true and AllowTextconv=true are passed on Content, without invoking Textconv (REQ-patch-stat-native).
	sBinOld, _ := makeSide("sub/doc.bin", object.ModeRegular, []byte("old\x0012"))
	sBinNew, _ := makeSide("sub/doc.bin", object.ModeRegular, []byte("new\x001234"))
	tcCalled := 0
	binconvResolver := content.ProfileResolverFunc(func(_ context.Context, path string) (content.PathProfile, error) {
		if path == "sub/doc.bin" {
			return content.PathProfile{
				Name:             "binconv",
				TextconvIdentity: "bin2txt",
				Textconv: content.TextconvFunc(func(_ context.Context, _ content.TextconvInput) ([]byte, error) {
					tcCalled++
					return []byte("converted\n"), nil
				}),
			}, nil
		}
		return content.DefaultProfile(), nil
	})

	// Same-path modification whose whitespace-ignored edits add/delete nothing and whose modes are equal is omitted (REQ-patch-stat-entries).
	sWsOld, _ := makeSide("sub/ws.txt", object.ModeRegular, []byte("hello  world\n"))
	sWsNew, _ := makeSide("sub/ws.txt", object.ModeRegular, []byte("hello world\n"))

	// Mode-only change is retained with 0 additions and 0 deletions (REQ-patch-numstat, REQ-patch-stat-entries).
	sModeOld, _ := makeSide("sub/exec.sh", object.ModeRegular, []byte("echo hi\n"))
	sModeNew := sModeOld
	sModeNew.Mode = object.ModeExecutable

	// Complete rewrite counts all old lines deleted and all new lines added (REQ-patch-stat-entries).
	sRewOld, _ := makeSide("sub/rew.txt", object.ModeRegular, []byte("a1\na2\na3\n"))
	sRewNew, _ := makeSide("sub/rew.txt", object.ModeRegular, []byte("b1\nb2\n"))

	// Gitlink (submodule) uses synthetic "Subproject commit <id>\n" without hitting ObjectReader (REQ-patch-submodule).
	subID1 := computeObjectID(object.SHA1, object.KindCommit, []byte("sub1"))
	subID2 := computeObjectID(object.SHA1, object.KindCommit, []byte("sub2"))
	gitlinkPair := diff.TreeDifference{
		Status: diff.StatusModified,
		Old:    diff.Side{Present: true, Path: "sub/mod", Mode: object.ModeGitlink, ID: subID1},
		New:    diff.Side{Present: true, Path: "sub/mod", Mode: object.ModeGitlink, ID: subID2},
	}

	// Unmerged entry is marked IsUnmerged and excluded from FilesChanged count (REQ-patch-stat-entries).
	unmergedPair := diff.TreeDifference{
		Status: diff.StatusUnmerged,
		Old:    diff.Side{Present: false, Path: "sub/unmerged.txt"},
		New:    diff.Side{Present: false, Path: "sub/unmerged.txt"},
	}

	opts1 := content.DefaultStatOptions()
	opts1.RelativePrefix = "sub/"
	opts1.Content.ForceText = true
	opts1.Content.AllowTextconv = true
	opts1.Content.Profiles = binconvResolver
	opts1.Content.ConfiguredAlgorithm = lines.Patience()
	opts1.Content.Lines.Whitespace = lines.IgnoreSpaceChange

	summary, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sBinOld, New: sBinNew},
		{Status: diff.StatusModified, Old: sWsOld, New: sWsNew},
		{Status: diff.StatusModified, Old: sModeOld, New: sModeNew},
		{Status: diff.StatusModified, Score: diff.RawAdapterGitScore(90), Old: sRewOld, New: sRewNew},
		gitlinkPair,
		unmergedPair,
	}, opts1)
	if err != nil {
		t.Fatalf("ComputeStat failed: %v", err)
	}
	if tcCalled != 0 {
		t.Fatalf("ComputeStat must not invoke textconv program, got %d calls", tcCalled)
	}
	// Expected entries: doc.bin (binary), mode-only script entry (0/0 mode change), rew.txt (2/3 rewrite), mod (1/1 gitlink), unmerged.txt (unmerged). ws.txt omitted!
	if len(summary.Entries) != 5 {
		t.Fatalf("expected 5 stat entries (ws.txt omitted), got %d: %+v", len(summary.Entries), summary.Entries)
	}
	// FilesChanged excludes unmerged.txt -> 4 files changed; insertions = 2+1=3, deletions = 3+1=4.
	if summary.FilesChanged != 4 || summary.Insertions != 3 || summary.Deletions != 4 {
		t.Fatalf("unexpected StatSummary totals: files=%d ins=%d del=%d", summary.FilesChanged, summary.Insertions, summary.Deletions)
	}
	if !summary.Entries[0].IsBinary || summary.Entries[0].OldPath != "doc.bin" || summary.Entries[0].Deleted != 6 || summary.Entries[0].Added != 8 {
		t.Fatalf("unexpected binary stat entry: %+v", summary.Entries[0])
	}
	if summary.Entries[3].OldPath != "mod" || summary.Entries[3].Added != 1 || summary.Entries[3].Deleted != 1 {
		t.Fatalf("unexpected gitlink stat entry: %+v", summary.Entries[3])
	}

	// ContentSource two-phase Size -> Read in ComputeStat:
	// -diff (BinaryBinary) and > BinarySizeThreshold sides call SizeFunc without ReadFunc,
	// and ModeGitlink sides call neither SizeFunc nor ReadFunc.
	var statSizeCalls, statReadCalls int
	statOpts2 := content.DefaultStatOptions()
	statOpts2.Content.BinarySizeThreshold = 10
	statOpts2.Content.Profiles = content.ProfileResolverFunc(func(_ context.Context, path string) (content.PathProfile, error) {
		if path == "nodiff.bin" {
			return content.PathProfile{Binary: diff.BinaryBinary}, nil
		}
		return content.DefaultProfile(), nil
	})
	statOpts2.Source = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, side diff.Side) (uint64, error) {
			statSizeCalls++
			if side.Path == "nodiff.bin" {
				return 7, nil
			}
			return 25, nil
		},
		ReadFunc: func(_ context.Context, side diff.Side) ([]byte, error) {
			statReadCalls++
			return nil, fmt.Errorf("unexpected ReadFunc on %s", side.Path)
		},
	}
	noDiffID := computeObjectID(object.SHA1, object.KindBlob, []byte("nodiff!"))
	bigBlobID := computeObjectID(object.SHA1, object.KindBlob, []byte("over-threshold-payload!!!"))
	sum2, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{
			Status: diff.StatusAdded,
			New:    diff.Side{Present: true, Path: "nodiff.bin", Mode: object.ModeRegular, ID: noDiffID},
		},
		{
			Status: diff.StatusAdded,
			New:    diff.Side{Present: true, Path: "big.bin", Mode: object.ModeRegular, ID: bigBlobID},
		},
		gitlinkPair,
	}, statOpts2)
	if err != nil {
		t.Fatalf("ComputeStat with FuncContentSource: %v", err)
	}
	if statSizeCalls != 2 || statReadCalls != 0 {
		t.Fatalf("FuncContentSource calls: size=%d read=%d, want size=2 read=0", statSizeCalls, statReadCalls)
	}
	if len(sum2.Entries) != 3 || !sum2.Entries[0].IsBinary || sum2.Entries[0].Added != 7 || !sum2.Entries[1].IsBinary || sum2.Entries[1].Added != 25 || sum2.Entries[2].Added != 1 {
		t.Fatalf("unexpected ComputeStat entries with FuncContentSource: %+v", sum2.Entries)
	}

	// Directory rows are rejected as ErrInvalidOptions in ComputeStat (REQ-patch-nondirectory).
	dirPair := []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Present: true, Path: "dir/sub", Mode: object.ModeDir},
	}}
	if _, err := content.ComputeStat(ctx, dirPair, content.DefaultStatOptions()); !errors.Is(err, content.ErrInvalidStatOptions) {
		t.Fatalf("expected ErrInvalidOptions on directory row in ComputeStat, got %v", err)
	}

	// 2. 4-level algorithm precedence (Lines.Algorithm > attrProf.Algorithm > ConfiguredAlgorithm > Myers)
	// and per-side driver binary classification on renames/additions (REQ-patch-stat-native, REQ-patch-driver-select).
	algOldBytes := []byte("U\na\na\na\n")
	algNewBytes := []byte("a\na\na\nU\n")
	sPatOld, objA := makeSide("f.pat", object.ModeRegular, algOldBytes)
	sPatNew, objB := makeSide("f.pat", object.ModeRegular, algNewBytes)
	sTxtOld, objC := makeSide("old.txt", object.ModeRegular, algOldBytes)
	sTxtNewPat, objD := makeSide("new.pat", object.ModeRegular, algNewBytes)
	sTxtPlainOld, objE := makeSide("doc.txt", object.ModeRegular, []byte("plain old\n"))
	sBinAttrNew, objF := makeSide("doc.bin", object.ModeRegular, []byte("plain new text\n"))
	sAddedTxt, objG := makeSide("added.txt", object.ModeRegular, []byte("line1\nline2\n"))
	reader := newTestObjectReader(object.SHA1, objA, objB, objC, objD, objE, objF, objG)

	statResolver := content.ProfileResolverFunc(func(_ context.Context, path string) (content.PathProfile, error) {
		switch path {
		case "f.pat", "new.pat":
			return content.PathProfile{Name: "pat", Algorithm: lines.Patience()}, nil
		case "doc.bin", "stale.bin":
			return content.PathProfile{Binary: diff.BinaryBinary}, nil
		default:
			return content.DefaultProfile(), nil
		}
	})

	// Default (Myers): +1/-1 on old.txt.
	defOpts := content.DefaultStatOptions()
	defOpts.Source = diff.ReaderContentSource(reader)
	sumDef, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sTxtOld, New: diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: sTxtNewPat.ID}},
	}, defOpts)
	if err != nil || len(sumDef.Entries) != 1 || sumDef.Entries[0].Added != 1 || sumDef.Entries[0].Deleted != 1 {
		t.Fatalf("default Myers stat expected +1/-1, got (%+v, %v)", sumDef, err)
	}

	// ConfiguredAlgorithm (Patience): +3/-3 when driver has no Algorithm.
	cfgOpts := content.DefaultStatOptions()
	cfgOpts.Source = diff.ReaderContentSource(reader)
	cfgOpts.Content.ConfiguredAlgorithm = lines.Patience()
	sumCfg, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sTxtOld, New: diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: sTxtNewPat.ID}},
	}, cfgOpts)
	if err != nil || len(sumCfg.Entries) != 1 || sumCfg.Entries[0].Added != 3 || sumCfg.Entries[0].Deleted != 3 {
		t.Fatalf("ConfiguredAlgorithm Patience stat expected +3/-3, got (%+v, %v)", sumCfg, err)
	}

	// Driver Algorithm (Patience) overrides ConfiguredAlgorithm (Myers), without leaking to old.txt.
	drvOpts := content.DefaultStatOptions()
	drvOpts.Source = diff.ReaderContentSource(reader)
	drvOpts.Content.Profiles = statResolver
	drvOpts.Content.ConfiguredAlgorithm = lines.Myers()
	sumDrv, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sPatOld, New: sPatNew},
		{Status: diff.StatusModified, Old: sTxtOld, New: diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: sTxtNewPat.ID}},
	}, drvOpts)
	if err != nil || len(sumDrv.Entries) != 2 ||
		sumDrv.Entries[0].Added != 3 || sumDrv.Entries[0].Deleted != 3 ||
		sumDrv.Entries[1].Added != 1 || sumDrv.Entries[1].Deleted != 1 {
		t.Fatalf("driver Patience over ConfiguredAlgorithm Myers stat expected [+3/-3, +1/-1], got (%+v, %v)", sumDrv, err)
	}

	// Explicit Lines.Algorithm (Myers) overrides driver (Patience) and ConfiguredAlgorithm (Patience).
	expOpts := content.DefaultStatOptions()
	expOpts.Source = diff.ReaderContentSource(reader)
	expOpts.Content.Lines.Algorithm = lines.Myers()
	expOpts.Content.Profiles = statResolver
	expOpts.Content.ConfiguredAlgorithm = lines.Patience()
	sumExp, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sPatOld, New: sPatNew},
	}, expOpts)
	if err != nil || len(sumExp.Entries) != 1 || sumExp.Entries[0].Added != 1 || sumExp.Entries[0].Deleted != 1 {
		t.Fatalf("explicit Lines.Algorithm Myers stat expected +1/-1, got (%+v, %v)", sumExp, err)
	}

	// Rename old.txt -> new.pat selects algorithm from old.txt (Myers +1/-1);
	// rename doc.txt -> doc.bin (-diff) classifies new side via doc.bin's driver as binary;
	// addition with stale absent Old.Path ("stale.bin" -diff) uses New.Path ("added.txt", text +2/-0).
	renAddOpts := content.DefaultStatOptions()
	renAddOpts.Source = diff.ReaderContentSource(reader)
	renAddOpts.Content.Profiles = statResolver
	sumRenAdd, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{Status: diff.StatusRenamed, Score: diff.RawAdapterGitScore(60), Old: sTxtOld, New: sTxtNewPat},
		{Status: diff.StatusRenamed, Score: diff.RawAdapterGitScore(60), Old: sTxtPlainOld, New: sBinAttrNew},
		{Status: diff.StatusAdded, Old: diff.Side{Present: false, Path: "stale.bin"}, New: sAddedTxt},
	}, renAddOpts)
	if err != nil || len(sumRenAdd.Entries) != 3 {
		t.Fatalf("rename/add stat failed: (%+v, %v)", sumRenAdd, err)
	}
	if sumRenAdd.Entries[0].IsBinary || sumRenAdd.Entries[0].Added != 1 || sumRenAdd.Entries[0].Deleted != 1 {
		t.Fatalf("rename old.txt -> new.pat stat expected Myers +1/-1, got %+v", sumRenAdd.Entries[0])
	}
	if !sumRenAdd.Entries[1].IsBinary || sumRenAdd.Entries[1].Deleted != 10 || sumRenAdd.Entries[1].Added != 15 {
		t.Fatalf("rename doc.txt -> doc.bin (-diff) stat expected binary 10->15 bytes, got %+v", sumRenAdd.Entries[1])
	}
	if sumRenAdd.Entries[2].IsBinary || sumRenAdd.Entries[2].OldPath != "added.txt" || sumRenAdd.Entries[2].Added != 2 || sumRenAdd.Entries[2].Deleted != 0 {
		t.Fatalf("addition with absent stale.bin Old.Path expected text +2/-0 on added.txt, got %+v", sumRenAdd.Entries[2])
	}

	// 3. WorktreeNewSide with InboundConverter normalizes CRLF -> LF (omitting identical modified file),
	// and preflight-compiled IgnoreLinePatterns filters ignored changes.
	sLfOld, _ := makeSide("wt.txt", object.ModeRegular, []byte("keep\n#comment1\n"))
	sCrlfNew, _ := makeSide("wt.txt", object.ModeRegular, []byte("keep\r\n#comment2\r\n"))
	wtOpts := content.DefaultStatOptions()
	wtOpts.WorktreeNewSide = true
	wtOpts.InboundConverter = diff.InboundConverterFunc(func(_ context.Context, _ string, data []byte) ([]byte, bool, error) {
		out := strings.ReplaceAll(string(data), "\r\n", "\n")
		return []byte(out), out != string(data), nil
	})
	wtOpts.Content.IgnoreLinePatterns = []string{"^#comment"}
	wtOpts.Content.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	sumWt, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sLfOld, New: sCrlfNew},
	}, wtOpts)
	if err != nil || len(sumWt.Entries) != 0 || sumWt.FilesChanged != 0 {
		t.Fatalf("WorktreeNewSide CRLF + IgnoreLinePatterns expected 0 changed entries, got (%+v, %v)", sumWt, err)
	}

	// 4. Plain zero-value StatOptions{} has BinarySizeThreshold == 0, classifying non-empty automatic blobs as binary.
	sumZero, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{Status: diff.StatusAdded, New: sAddedTxt},
	}, content.StatOptions{Content: content.Options{}})
	if err != nil || len(sumZero.Entries) != 1 || !sumZero.Entries[0].IsBinary || sumZero.Entries[0].Added != 12 {
		t.Fatalf("plain zero-value StatOptions expected binary entry of 12 bytes, got (%+v, %v)", sumZero, err)
	}
}

func TestPropertyComputeStatTotalsAndOmission(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-numstat",
		"REQ-patch-stat-data",
		"REQ-patch-stat-entries",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		numPairs := rapid.IntRange(0, 6).Draw(rt, "numPairs")
		var pairs []diff.TreeDifference
		expectedOmitted := 0

		for i := 0; i < numPairs; i++ {
			kind := rapid.IntRange(0, 4).Draw(rt, fmt.Sprintf("kind_%d", i))
			path := fmt.Sprintf("dir/f%d.txt", i)
			switch kind {
			case 0: // modified text with actual line changes
				nOld := rapid.IntRange(1, 5).Draw(rt, fmt.Sprintf("nOld_%d", i))
				nNew := rapid.IntRange(1, 5).Draw(rt, fmt.Sprintf("nNew_%d", i))
				sOld, _ := makeSide(path, object.ModeRegular, []byte(strings.Repeat("old\n", nOld)))
				sNew, _ := makeSide(path, object.ModeRegular, []byte(strings.Repeat("new\n", nNew)))
				pairs = append(pairs, diff.TreeDifference{Status: diff.StatusModified, Old: sOld, New: sNew})
			case 1: // modified text where whitespace-ignored comparison yields 0+/0- and equal modes -> omitted
				sOld, _ := makeSide(path, object.ModeRegular, []byte("same  words\n"))
				sNew, _ := makeSide(path, object.ModeRegular, []byte("same words\n"))
				pairs = append(pairs, diff.TreeDifference{Status: diff.StatusModified, Old: sOld, New: sNew})
				expectedOmitted++
			case 2: // binary pair
				szOld := rapid.IntRange(1, 20).Draw(rt, fmt.Sprintf("szOld_%d", i))
				szNew := rapid.IntRange(1, 20).Draw(rt, fmt.Sprintf("szNew_%d", i))
				bOld := append([]byte{0x00, 'a'}, make([]byte, szOld)...)
				bNew := append([]byte{0x00, 'b'}, make([]byte, szNew)...)
				sOld, _ := makeSide(path, object.ModeRegular, bOld)
				sNew, _ := makeSide(path, object.ModeRegular, bNew)
				pairs = append(pairs, diff.TreeDifference{Status: diff.StatusModified, Old: sOld, New: sNew})
			case 3: // mode-only change -> retained with 0+/0-
				sOld, _ := makeSide(path, object.ModeRegular, []byte("script\n"))
				sNew := sOld
				sNew.Mode = object.ModeExecutable
				pairs = append(pairs, diff.TreeDifference{Status: diff.StatusModified, Old: sOld, New: sNew})
			case 4: // unmerged -> retained in Entries, excluded from FilesChanged
				pairs = append(pairs, diff.TreeDifference{
					Status: diff.StatusUnmerged,
					Old:    diff.Side{Present: false, Path: path},
					New:    diff.Side{Present: false, Path: path},
				})
			}
		}

		opts := content.DefaultStatOptions()
		opts.Content.Lines.Whitespace = lines.IgnoreSpaceChange
		summary, err := content.ComputeStat(ctx, pairs, opts)
		if err != nil {
			rt.Fatalf("ComputeStat failed: %v", err)
		}
		if len(summary.Entries) != numPairs-expectedOmitted {
			rt.Fatalf("len(Entries) = %d, want %d", len(summary.Entries), numPairs-expectedOmitted)
		}

		wantFiles := 0
		var wantIns, wantDel uint64
		for _, e := range summary.Entries {
			if e.IsUnmerged || (!e.IsInteresting && e.Added+e.Deleted == 0) {
				continue
			}
			wantFiles++
			if !e.IsBinary {
				wantIns += e.Added
				wantDel += e.Deleted
			}
		}
		if summary.FilesChanged != wantFiles || summary.Insertions != wantIns || summary.Deletions != wantDel {
			rt.Fatalf("summary totals (%d, %d, %d) != want (%d, %d, %d)",
				summary.FilesChanged, summary.Insertions, summary.Deletions,
				wantFiles, wantIns, wantDel)
		}
	})
}

func TestComputeStatNullIDModifiedPair(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	nullID, _ := object.SHA1.NullID()
	sidePayload := func(sCtx context.Context, side diff.Side) []byte {
		isNew, _ := diff.SideDirection(sCtx)
		if side.Path == "wt.bin" {
			if isNew {
				return []byte("new\x001234")
			}
			return []byte("old\x0012")
		}
		if isNew {
			return []byte("a\nb\nc\n")
		}
		return []byte("a\n")
	}
	opts := content.DefaultStatOptions()
	opts.Source = diff.FuncContentSource{
		SizeFunc: func(sCtx context.Context, side diff.Side) (uint64, error) {
			return uint64(len(sidePayload(sCtx, side))), nil
		},
		ReadFunc: func(sCtx context.Context, side diff.Side) ([]byte, error) {
			return sidePayload(sCtx, side), nil
		},
	}

	summary, err := content.ComputeStat(ctx, []diff.TreeDifference{
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: nullID},
			New:    diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: nullID},
		},
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "wt.bin", Mode: object.ModeRegular, ID: nullID},
			New:    diff.Side{Present: true, Path: "wt.bin", Mode: object.ModeRegular, ID: nullID},
		},
	}, opts)
	if err != nil {
		t.Fatalf("ComputeStat on NullID modified pairs failed: %v", err)
	}
	if len(summary.Entries) != 2 || summary.Insertions != 2 || summary.Deletions != 0 {
		t.Fatalf("unexpected text summary on NullID pairs: %+v", summary)
	}
	if !summary.Entries[1].IsBinary || summary.Entries[1].Deleted != 6 || summary.Entries[1].Added != 8 {
		t.Fatalf("expected non-zero binary byte counts on NullID pair, got %+v", summary.Entries[1])
	}

	// Identical non-absent OIDs on a mode-only change classify binary via 8,000-byte prefix peek
	// without reading the full blob payload.
	largeText := []byte(strings.Repeat("0123456789abcdef\n", 1000)) // 17,000 bytes > 8,000
	modeBlob := newTestBlob(object.SHA1, largeText)
	modeBlob.maxChunkRead = 1000
	modeOpts := content.DefaultStatOptions()
	modeOpts.Source = diff.ReaderContentSource(newTestObjectReader(object.SHA1, modeBlob))
	modeSum, err := content.ComputeStat(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    diff.Side{Present: true, Path: "script.sh", Mode: object.ModeRegular, ID: modeBlob.ID()},
		New:    diff.Side{Present: true, Path: "script.sh", Mode: object.ModeExecutable, ID: modeBlob.ID()},
	}}, modeOpts)
	if err != nil {
		t.Fatalf("ComputeStat identical-OID mode change: %v", err)
	}
	if len(modeSum.Entries) != 1 || modeSum.Entries[0].IsBinary || modeSum.Entries[0].Added != 0 || modeSum.Entries[0].Deleted != 0 {
		t.Fatalf("unexpected identical-OID mode change stat: %+v", modeSum.Entries)
	}
	if modeBlob.bytesRead.Load() != diff.BinaryPrefixScanLen {
		t.Fatalf("expected identical-OID stat to peek %d bytes once, read %d bytes", diff.BinaryPrefixScanLen, modeBlob.bytesRead.Load())
	}

	// EntryContentSource() on an ID-only Side maps to ErrInvalidStatOptions (not diff.ErrCapabilityUnavailable),
	// and a custom FuncContentSource on an identical-OID pair still reads both sides.
	entryOnlyOpts := content.DefaultStatOptions()
	entryOnlyOpts.Source = diff.EntryContentSource()
	if _, err := content.ComputeStat(ctx, []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Present: true, Path: "missing-entry.txt", Mode: object.ModeRegular, ID: modeBlob.ID()},
	}}, entryOnlyOpts); !errors.Is(err, content.ErrInvalidStatOptions) {
		t.Fatalf("ComputeStat(EntryContentSource on ID-only side) = %v, want ErrInvalidStatOptions", err)
	}

	customSameOIDOpts := content.DefaultStatOptions()
	customSameOIDOpts.Source = diff.FuncContentSource{
		SizeFunc: func(context.Context, diff.Side) (uint64, error) { return 0, nil },
		ReadFunc: func(sCtx context.Context, _ diff.Side) ([]byte, error) {
			if isNew, _ := diff.SideDirection(sCtx); isNew {
				return []byte("bin\x00new"), nil
			}
			return []byte("txt\n"), nil
		},
	}
	customSameOIDSum, err := content.ComputeStat(ctx, []diff.TreeDifference{{
		Status: diff.StatusRenamed,
		Score:  diff.GitScore(diff.MaxGitScore),
		Old:    diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: modeBlob.ID()},
		New:    diff.Side{Present: true, Path: "new.bin", Mode: object.ModeRegular, ID: modeBlob.ID()},
	}}, customSameOIDOpts)
	if err != nil || len(customSameOIDSum.Entries) != 1 || !customSameOIDSum.Entries[0].IsBinary {
		t.Fatalf("ComputeStat(custom FuncContentSource on identical OID) = (%+v, %v), want binary entry", customSameOIDSum.Entries, err)
	}
}
