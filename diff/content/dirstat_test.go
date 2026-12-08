package content_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValidateDirstatOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-dirstat-params")

	if got := content.DirstatChanges.String(); got != "changes" {
		t.Fatalf("DirstatChanges.String() = %q", got)
	}
	if got := content.DirstatLines.String(); got != "lines" {
		t.Fatalf("DirstatLines.String() = %q", got)
	}
	if got := content.DirstatFiles.String(); got != "files" {
		t.Fatalf("DirstatFiles.String() = %q", got)
	}
	if got := content.DirstatMode(99).String(); got != "DirstatMode(99)" {
		t.Fatalf("DirstatMode(99).String() = %q", got)
	}
	if content.DefaultDirstatPermille != 30 {
		t.Fatalf("DefaultDirstatPermille = %d, want 30", content.DefaultDirstatPermille)
	}
	defOpts := content.DefaultDirstatOptions()
	if defOpts.Mode != content.DirstatChanges || defOpts.Permille != content.DefaultDirstatPermille || defOpts.Cumulative {
		t.Fatalf("DefaultDirstatOptions() = %+v", defOpts)
	}

	for _, valid := range []content.DirstatOptions{
		{},
		defOpts,
		{Mode: content.DirstatChanges, Permille: 0},
		{Mode: content.DirstatLines, Cumulative: true, Permille: 30},
		{Mode: content.DirstatFiles, Cumulative: false, Permille: 1000},
	} {
		if err := content.ValidateDirstatOptions(valid); err != nil {
			t.Fatalf("ValidateDirstatOptions(%+v): %v", valid, err)
		}
	}

	if err := content.ValidateDirstatOptions(content.DirstatOptions{Mode: content.DirstatMode(77)}); !errors.Is(err, content.ErrInvalidStatOptions) {
		t.Fatalf("expected invalid mode error, got %v", err)
	}
	if err := content.ValidateDirstatOptions(content.DirstatOptions{Permille: -1}); !errors.Is(err, content.ErrInvalidStatOptions) {
		t.Fatalf("expected negative permille error, got %v", err)
	}
	if err := content.ValidateDirstatOptions(content.DirstatOptions{Permille: 1001}); !errors.Is(err, content.ErrInvalidStatOptions) {
		t.Fatalf("expected >1000 permille error, got %v", err)
	}
}

func TestComputeDirstatModesAndRollup(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-dirstat-params",
		"REQ-patch-dirstat-damage",
		"REQ-patch-nondirectory",
	)

	ctx := context.Background()
	store := newMemObjectReader()
	idA1 := store.putBlob([]byte("line1\nline2\nline3\nline4\n"))
	idA2 := store.putBlob([]byte("line1\nchanged2\nchanged3\nline4\nextra5\nextra6\n"))
	idB1 := store.putBlob([]byte("alpha\nbeta\n"))
	idB2 := store.putBlob([]byte("alpha\ngamma\ndelta\n"))
	idRoot := store.putBlob([]byte("root\n"))
	idBinOld := store.putBlob([]byte{0x00, 0x01, 0x02})
	idBinNew := store.putBlob(bytesRepeat([]byte{0x00, 0x01, 0x02, 0x03}, 50)) // 200 bytes

	pairs := []diff.TreeDifference{
		// Single-child directory a/sub/only.txt -> a/sub/ has 100% of a/'s damage,
		// so a/ should not roll up separately when a/sub/ is reported (single-child suppression).
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Path: "a/sub/only.txt", Mode: object.ModeRegular, ID: idA1, Present: true},
			New:    diff.Side{Path: "a/sub/only.txt", Mode: object.ModeRegular, ID: idA2, Present: true},
		},
		// Directory b/ has two files: b/x.txt and b/sub/y.txt.
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Path: "b/x.txt", Mode: object.ModeRegular, ID: idB1, Present: true},
			New:    diff.Side{Path: "b/x.txt", Mode: object.ModeRegular, ID: idB2, Present: true},
		},
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Path: "b/sub/y.txt", Mode: object.ModeRegular, ID: idBinOld, Present: true},
			New:    diff.Side{Path: "b/sub/y.txt", Mode: object.ModeRegular, ID: idBinNew, Present: true},
		},
		// Root-level file contributes to totalChanged but never emits a directory row.
		{
			Status: diff.StatusAdded,
			New:    diff.Side{Path: "root.txt", Mode: object.ModeRegular, ID: idRoot, Present: true},
		},
		// Identical IDs (mode-only change) -> 0 damage in all modes.
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Path: "c/mode.sh", Mode: object.ModeRegular, ID: idRoot, Present: true},
			New:    diff.Side{Path: "c/mode.sh", Mode: object.ModeExecutable, ID: idRoot, Present: true},
		},
	}

	// 1. Files mode, noncumulative, literal 0‰ cut-off:
	// Changed files: a/sub/only.txt (1), b/x.txt (1), b/sub/y.txt (1), root.txt (1); mode-only entry under c/ (0). Total = 4.
	filesNonCum, err := content.ComputeDirstat(ctx, pairs, content.DirstatOptions{
		Mode:       content.DirstatFiles,
		Cumulative: false,
		Permille:   0,
		Source:     diff.ReaderContentSource(store),
		Content:    content.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("ComputeDirstat files noncumulative: %v", err)
	}
	wantNonCum := []content.DirstatEntry{
		{Directory: "a/sub/", Permille: 250, Damage: 1},
		{Directory: "b/sub/", Permille: 250, Damage: 1},
		{Directory: "b/", Permille: 250, Damage: 1},
	}
	if len(filesNonCum) != len(wantNonCum) {
		t.Fatalf("files noncumulative = %+v, want %+v", filesNonCum, wantNonCum)
	}
	for i, want := range wantNonCum {
		if filesNonCum[i] != want {
			t.Fatalf("filesNonCum[%d] = %+v, want %+v", i, filesNonCum[i], want)
		}
	}

	// 2. Files mode, cumulative, 0‰ cut-off:
	filesCum, err := content.ComputeDirstat(ctx, pairs, content.DirstatOptions{
		Mode:       content.DirstatFiles,
		Cumulative: true,
		Permille:   0,
		Source:     diff.ReaderContentSource(store),
		Content:    content.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("ComputeDirstat files cumulative: %v", err)
	}
	wantCum := []content.DirstatEntry{
		{Directory: "a/sub/", Permille: 250, Damage: 1},
		{Directory: "b/sub/", Permille: 250, Damage: 1},
		{Directory: "b/", Permille: 500, Damage: 2},
	}
	if len(filesCum) != len(wantCum) {
		t.Fatalf("files cumulative = %+v, want %+v", filesCum, wantCum)
	}
	for i, want := range wantCum {
		if filesCum[i] != want {
			t.Fatalf("filesCum[%d] = %+v, want %+v", i, filesCum[i], want)
		}
	}

	// 3. Lines mode (including binary ceil((3 + 200)/64) = 4 units):
	linesEntries, err := content.ComputeDirstat(ctx, pairs, content.DirstatOptions{
		Mode:       content.DirstatLines,
		Cumulative: true,
		Permille:   0,
		Source:     diff.ReaderContentSource(store),
		Content:    content.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("ComputeDirstat lines: %v", err)
	}
	if len(linesEntries) != 3 {
		t.Fatalf("lines entries len = %d, want 3: %+v", len(linesEntries), linesEntries)
	}
	// b/sub/y.txt binary damage = ceil(203/64) = 4.
	if linesEntries[1].Directory != "b/sub/" || linesEntries[1].Damage != 4 {
		t.Fatalf("b/sub/ line damage = %+v, want Damage=4", linesEntries[1])
	}

	// 4. Changes mode with BinarySizeThreshold == 0 proves full bytes are still loaded for spectrum comparison:
	changesOpts := content.DefaultOptions()
	changesOpts.BinarySizeThreshold = 0
	changesEntries, err := content.ComputeDirstat(ctx, pairs, content.DirstatOptions{
		Mode:       content.DirstatChanges,
		Cumulative: false,
		Permille:   0,
		Source:     diff.ReaderContentSource(store),
		Content:    changesOpts,
	})
	if err != nil {
		t.Fatalf("ComputeDirstat changes: %v", err)
	}
	if len(changesEntries) != 3 {
		t.Fatalf("changes entries = %+v", changesEntries)
	}

	// 5. Non-directory and pre-cancellation error precedence (REQ-patch-nondirectory, REQ-patch-precedence).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	dirPair := []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Present: true, Path: "sub", Mode: object.ModeDir},
	}}
	if _, err := content.ComputeDirstat(canceledCtx, dirPair, content.DefaultDirstatOptions()); !errors.Is(err, content.ErrInvalidStatOptions) {
		t.Fatalf("expected ErrInvalidOptions on directory row before ctx.Err(), got %v", err)
	}

	// 6. StatusUnmerged rows with Present side are skipped across DirstatFiles and DirstatChanges,
	// and WorktreeNewSide invokes InboundConverter in ComputeDirstat.
	unmergedAndWt := []diff.TreeDifference{
		{
			Status: diff.StatusUnmerged,
			New:    diff.Side{Present: true, Path: "u/conflict.txt", Mode: object.ModeRegular},
		},
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "wt/a.txt", Mode: object.ModeRegular, ID: idB1},
			New:    diff.Side{Present: true, Path: "wt/a.txt", Mode: object.ModeRegular, ID: store.putBlob([]byte("alpha\r\nbeta\r\n"))},
		},
	}
	crlfConv := diff.InboundConverterFunc(func(_ context.Context, _ string, data []byte) ([]byte, bool, error) {
		out := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		return out, !bytes.Equal(out, data), nil
	})
	dsFilesUnmerged, err := content.ComputeDirstat(ctx, unmergedAndWt[:1], content.DirstatOptions{
		Mode:     content.DirstatFiles,
		Permille: 0,
		Content:  content.DefaultOptions(),
	})
	if err != nil || len(dsFilesUnmerged) != 0 {
		t.Fatalf("StatusUnmerged in DirstatFiles = (%+v, %v), want empty", dsFilesUnmerged, err)
	}
	dsChangesWt, err := content.ComputeDirstat(ctx, unmergedAndWt, content.DirstatOptions{
		Mode:             content.DirstatChanges,
		Permille:         0,
		Source:           diff.ReaderContentSource(store),
		Content:          content.DefaultOptions(),
		WorktreeNewSide:  true,
		InboundConverter: crlfConv,
	})
	// After CRLF->LF conversion, old and new spectrums match, so damage is clamped to minimum 1 on wt/ (and u/ is skipped).
	if err != nil || len(dsChangesWt) != 1 || dsChangesWt[0].Directory != "wt/" || dsChangesWt[0].Damage != 1 {
		t.Fatalf("DirstatChanges with unmerged + WorktreeNewSide = (%+v, %v), want [wt/ Damage=1]", dsChangesWt, err)
	}

	// 7. Unsigned-byte directory ordering when one directory name prefixes another:
	// '-' (0x2d) < '/' (0x2f), so "a-b/" MUST precede "a/". Also verify multiple
	// files in a single child directory still suppress the empty intermediate parent.
	orderSummary := content.StatSummary{
		Entries: []content.StatEntry{
			{NewPath: "a/file.txt", Added: 10},
			{NewPath: "a-b/file.txt", Added: 10},
			{NewPath: "onlyparent/sub/f1.txt", Added: 5},
			{NewPath: "onlyparent/sub/f2.txt", Added: 5},
		},
	}
	gotOrder, err := content.ComputeDirstatFromStat(orderSummary, content.DirstatOptions{
		Mode:     content.DirstatLines,
		Permille: 0,
	})
	if err != nil {
		t.Fatalf("ComputeDirstatFromStat ordering: %v", err)
	}
	wantOrder := []content.DirstatEntry{
		{Directory: "a-b/", Permille: 333, Damage: 10},
		{Directory: "a/", Permille: 333, Damage: 10},
		{Directory: "onlyparent/sub/", Permille: 333, Damage: 10},
	}
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("ordering entries = %+v, want %+v", gotOrder, wantOrder)
	}
	for i, want := range wantOrder {
		if gotOrder[i] != want {
			t.Fatalf("gotOrder[%d] = %+v, want %+v", i, gotOrder[i], want)
		}
	}

	// 8. Binary damage rounding in ComputeDirstatFromStat must not wrap uint64 near math.MaxUint64.
	hugeBin, err := content.ComputeDirstatFromStat(content.StatSummary{
		Entries: []content.StatEntry{
			{NewPath: "big/blob.bin", Added: math.MaxUint64, Deleted: 0, IsBinary: true},
		},
	}, content.DirstatOptions{
		Mode:     content.DirstatLines,
		Permille: 0,
	})
	if err != nil {
		t.Fatalf("ComputeDirstatFromStat huge binary: %v", err)
	}
	if len(hugeBin) != 1 || hugeBin[0].Directory != "big/" || hugeBin[0].Permille != 1000 || hugeBin[0].Damage == 0 {
		t.Fatalf("huge binary dirstat = %+v, want [{big/ 1000 >0}]", hugeBin)
	}
}

func TestRapidDirstatProperties(t *testing.T) {
	stipulate.Covers(t, "REQ-patch-dirstat-damage")
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		numFiles := rapid.IntRange(1, 6).Draw(t, "numFiles")
		var entries []content.StatEntry
		for i := 0; i < numFiles; i++ {
			dir := rapid.SampledFrom([]string{"", "a/", "a/b/", "a/c/", "d/"}).Draw(t, fmt.Sprintf("dir_%d", i))
			added := rapid.Uint64Range(0, 100).Draw(t, fmt.Sprintf("add_%d", i))
			deleted := rapid.Uint64Range(0, 100).Draw(t, fmt.Sprintf("del_%d", i))
			isBin := rapid.Bool().Draw(t, fmt.Sprintf("bin_%d", i))
			entries = append(entries, content.StatEntry{
				NewPath:  fmt.Sprintf("%sf%d.txt", dir, i),
				Added:    added,
				Deleted:  deleted,
				IsBinary: isBin,
			})
		}
		cutoff := rapid.IntRange(0, 500).Draw(t, "cutoff")
		nonCum, err := content.ComputeDirstatFromStat(content.StatSummary{Entries: entries}, content.DirstatOptions{
			Mode:       content.DirstatLines,
			Cumulative: false,
			Permille:   cutoff,
		})
		if err != nil {
			t.Fatalf("ComputeDirstatFromStat nonCum: %v", err)
		}
		cum, err := content.ComputeDirstatFromStat(content.StatSummary{Entries: entries}, content.DirstatOptions{
			Mode:       content.DirstatLines,
			Cumulative: true,
			Permille:   cutoff,
		})
		if err != nil {
			t.Fatalf("ComputeDirstatFromStat cum: %v", err)
		}
		for _, e := range nonCum {
			if e.Permille < cutoff || e.Permille > 1000 {
				t.Fatalf("nonCum permille %d out of [%d, 1000]", e.Permille, cutoff)
			}
			if !strings.HasSuffix(e.Directory, "/") {
				t.Fatalf("directory %q missing trailing slash", e.Directory)
			}
		}
		for _, e := range cum {
			if e.Permille < cutoff || e.Permille > 1000 {
				t.Fatalf("cum permille %d out of [%d, 1000]", e.Permille, cutoff)
			}
			if !strings.HasSuffix(e.Directory, "/") {
				t.Fatalf("directory %q missing trailing slash", e.Directory)
			}
		}
	})
}

func TestComputeDirstatNullIDModifiedPair(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	nullID, _ := object.SHA1.NullID()
	src := diff.FuncContentSource{
		SizeFunc: func(sCtx context.Context, _ diff.Side) (uint64, error) {
			if isNew, _ := diff.SideDirection(sCtx); isNew {
				return 22, nil
			}
			return 12, nil
		},
		ReadFunc: func(sCtx context.Context, _ diff.Side) ([]byte, error) {
			if isNew, _ := diff.SideDirection(sCtx); isNew {
				return []byte("line1\nchanged2\nextra3\n"), nil
			}
			return []byte("line1\nline2\n"), nil
		},
	}
	pairs := []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    diff.Side{Present: true, Path: "dir/wt.txt", Mode: object.ModeRegular, ID: nullID},
		New:    diff.Side{Present: true, Path: "dir/wt.txt", Mode: object.ModeRegular, ID: nullID},
	}}

	for _, mode := range []content.DirstatMode{content.DirstatFiles, content.DirstatChanges} {
		opts := content.DefaultDirstatOptions()
		opts.Mode = mode
		opts.Source = src
		got, err := content.ComputeDirstat(ctx, pairs, opts)
		if err != nil {
			t.Fatalf("ComputeDirstat(%s) on NullID pair failed: %v", mode, err)
		}
		if len(got) != 1 || got[0].Directory != "dir/" || got[0].Permille != 1000 {
			t.Fatalf("ComputeDirstat(%s) on NullID pair = %+v, want [{dir/ 1000}]", mode, got)
		}
	}
}

func TestComputeDirstatChangesBinaryClassifierSingleCallAndInbound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	idOld, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	idNew, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	// Text pair uses CRLF on New (worktree side); binary-override pair has NUL bytes
	// that a custom BinaryClassifier classifies as text (treating CR-LF as line chunks
	// rather than fixed 64-byte binary chunks).
	pairs := []diff.TreeDifference{
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "txt/f.txt", Mode: object.ModeRegular, ID: idOld},
			New:    diff.Side{Present: true, Path: "txt/f.txt", Mode: object.ModeRegular, ID: idNew},
		},
		{
			Status: diff.StatusModified,
			Old:    diff.Side{Present: true, Path: "bin/b.dat", Mode: object.ModeRegular, ID: idOld},
			New:    diff.Side{Present: true, Path: "bin/b.dat", Mode: object.ModeRegular, ID: idNew},
		},
	}

	sideData := func(sCtx context.Context, side diff.Side) []byte {
		isNew, _ := diff.SideDirection(sCtx)
		if side.Path == "txt/f.txt" {
			if isNew {
				return []byte("alpha\r\nbeta!\r\n")
			}
			return []byte("alpha\nbeta.\n")
		}
		if isNew {
			return []byte("same\x00line\r\nchanged-new\n")
		}
		return []byte("same\x00line\nchanged-old\n")
	}
	src := diff.FuncContentSource{
		SizeFunc: func(sCtx context.Context, side diff.Side) (uint64, error) {
			return uint64(len(sideData(sCtx, side))), nil
		},
		ReadFunc: func(sCtx context.Context, side diff.Side) ([]byte, error) {
			return sideData(sCtx, side), nil
		},
	}

	var calls int
	var seenSizes []uint64
	opts := content.DefaultDirstatOptions()
	opts.Mode = content.DirstatChanges
	opts.Permille = 0
	opts.Source = src
	opts.WorktreeNewSide = true
	opts.InboundConverter = diff.InboundConverterFunc(func(_ context.Context, path string, data []byte) ([]byte, bool, error) {
		if path != "txt/f.txt" {
			return data, false, nil
		}
		out := strings.ReplaceAll(string(data), "\r\n", "\n")
		return []byte(out), out != string(data), nil
	})
	opts.Content.BinaryClassifier = diff.BinaryClassifierFunc(func(_ context.Context, size uint64, _ []byte) (bool, error) {
		calls++
		seenSizes = append(seenSizes, size)
		// Classify NUL-containing data as text so CRLF/LF "same\x00line" hashes identically!
		return false, nil
	})

	got, err := content.ComputeDirstat(ctx, pairs, opts)
	if err != nil {
		t.Fatalf("ComputeDirstat failed: %v", err)
	}
	// Exactly 1 call per side across 2 two-sided pairs = 4 calls total (never 8),
	// and txt/f.txt New side sees post-InboundConverter size 12 (not pre-conversion 14).
	if calls != 4 {
		t.Fatalf("BinaryClassifier calls = %d, want 4 (seenSizes=%v)", calls, seenSizes)
	}
	wantSizes := []uint64{12, 12, 22, 23}
	for i, w := range wantSizes {
		if seenSizes[i] != w {
			t.Fatalf("seenSizes = %v, want %v", seenSizes, wantSizes)
		}
	}

	// Compare against default NUL classifier (where "bin/b.dat" is classified binary,
	// so its single <64-byte chunk differs completely: 14 old + 14 added = 28 damage vs
	// text spectrum where "same\x00line\n" (10 bytes) is shared -> 4 + 4 = 8 damage!).
	optsDefaultBin := opts
	optsDefaultBin.Content.BinaryClassifier = nil
	gotDefault, err := content.ComputeDirstat(ctx, pairs, optsDefaultBin)
	if err != nil {
		t.Fatalf("ComputeDirstat(default) failed: %v", err)
	}
	if len(got) != 2 || len(gotDefault) != 2 || got[0].Permille == gotDefault[0].Permille {
		t.Fatalf("BinaryClassifier override had no effect: custom=%+v vs default=%+v", got, gotDefault)
	}
}
