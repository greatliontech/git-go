package content_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestLoadSideContentAndBinaryPeek(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-size-first",
		"REQ-line-diff-size-no-load",
		"REQ-line-diff-classify",
		"REQ-line-diff-textconv-classify",
		"REQ-patch-worktree",
		"REQ-patch-links",
		"REQ-line-diff-release",
	)
	ctx := context.Background()

	sha1Blob := newTestBlob(object.SHA1, []byte("line1\r\nline2\r\n"))
	sha1Reader := newTestObjectReader(object.SHA1, sha1Blob)
	defOpts := content.DefaultOptions()

	// 1. Absent side returns RawLoaded=true without touching reader; DefaultSideLoadOptions uses DefaultOptions().
	defSideOpts := content.DefaultSideLoadOptions()
	absentLoaded, err := content.LoadSideContent(ctx, false, diff.Side{}, content.DefaultProfile(), defSideOpts)
	if err != nil || !absentLoaded.RawLoaded || absentLoaded.Size != 0 {
		t.Fatalf("LoadSideContent(absent) = (%+v, %v)", absentLoaded, err)
	}

	// 2. Nil Source without inline Entry returns InvalidComparisonOptionsError.
	_, err = content.LoadSideContent(
		ctx,
		false,
		diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: sha1Blob.ID()},
		content.DefaultProfile(),
		content.SideLoadOptions{Content: defOpts},
	)
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("LoadSideContent without reader = %v, want ErrInvalidComparisonOptions", err)
	}

	// 3. Size-first no-load above BinarySizeThreshold unless ForceReadBinary is true.
	bigBlob := newTestBlob(object.SHA1, []byte("0123456789abcdef"))
	bigReader := newTestObjectReader(object.SHA1, bigBlob)
	smallOpts := defOpts
	smallOpts.BinarySizeThreshold = 8
	bigSide := diff.Side{Present: true, Path: "big.bin", Mode: object.ModeRegular, ID: bigBlob.ID()}
	bigNoLoad, err := content.LoadSideContent(ctx, false, bigSide, content.DefaultProfile(), content.SideLoadOptions{
		Source:  diff.ReaderContentSource(bigReader),
		Content: smallOpts,
	})
	if err != nil || !bigNoLoad.IsBinary || bigNoLoad.RawLoaded || bigNoLoad.Size != 16 || bigBlob.openCalls.Load() != 0 {
		t.Fatalf("LoadSideContent(size-no-load) = (%+v, %v), openCalls=%d", bigNoLoad, err, bigBlob.openCalls.Load())
	}
	bigForced, err := content.LoadSideContent(ctx, false, bigSide, content.DefaultProfile(), content.SideLoadOptions{
		Source:          diff.ReaderContentSource(bigReader),
		Content:         smallOpts,
		ForceReadBinary: true,
	})
	if err != nil || !bigForced.IsBinary || !bigForced.RawLoaded || string(bigForced.RawBytes) != "0123456789abcdef" {
		t.Fatalf("LoadSideContent(ForceReadBinary) = (%+v, %v)", bigForced, err)
	}

	// 4. 8,000-byte binary peek before full blob read: on a >8000-byte blob
	// containing a NUL byte in the first 8,000 bytes, LoadSideContent and Blobs
	// read ONLY 8,000 bytes and close the stream without reading the tail.
	largeNulPayload := bytes.Repeat([]byte("x"), 24000)
	largeNulPayload[512] = 0
	peekBinBlob := newTestBlob(object.SHA1, largeNulPayload)
	peekBinBlob.maxChunkRead = 1024
	peekBinReader := newTestObjectReader(object.SHA1, peekBinBlob)
	peekLoaded, err := content.LoadSideContent(
		ctx,
		false,
		diff.Side{Present: true, Path: "large.bin", Mode: object.ModeRegular, ID: peekBinBlob.ID()},
		content.DefaultProfile(),
		content.SideLoadOptions{
			Source:  diff.ReaderContentSource(peekBinReader),
			Content: defOpts,
		},
	)
	if err != nil {
		t.Fatalf("LoadSideContent(8000-byte binary peek) failed: %v", err)
	}
	if !peekLoaded.IsBinary || peekLoaded.RawLoaded || peekLoaded.Size != uint64(len(largeNulPayload)) {
		t.Fatalf("LoadSideContent(8000-byte binary peek) = %+v", peekLoaded)
	}
	if peekBinBlob.bytesRead.Load() != diff.BinaryPrefixScanLen || peekBinBlob.closeCalls.Load() != 1 {
		t.Fatalf("LoadSideContent read %d bytes (closeCalls=%d), want exactly %d bytes and 1 close",
			peekBinBlob.bytesRead.Load(), peekBinBlob.closeCalls.Load(), diff.BinaryPrefixScanLen)
	}

	// Same 8,000-byte binary peek in Blobs.
	peekBinBlob2 := newTestBlob(object.SHA1, largeNulPayload)
	peekBinBlob2.maxChunkRead = 777
	cdPeek, err := content.Blobs(
		ctx,
		content.PresentBlobSide("large.bin", object.ModeRegular, peekBinBlob2),
		content.AbsentBlobSide("large.bin"),
		defOpts,
	)
	if err != nil || !cdPeek.Binary || cdPeek.BinaryDiff.Old.Size != uint64(len(largeNulPayload)) {
		t.Fatalf("Blobs(8000-byte binary peek) = (%+v, %v)", cdPeek, err)
	}
	if peekBinBlob2.bytesRead.Load() != diff.BinaryPrefixScanLen || peekBinBlob2.closeCalls.Load() != 1 {
		t.Fatalf("Blobs read %d bytes (closeCalls=%d), want exactly %d bytes and 1 close",
			peekBinBlob2.bytesRead.Load(), peekBinBlob2.closeCalls.Load(), diff.BinaryPrefixScanLen)
	}

	// Non-binary >8000-byte blob reads prefix + remaining tail from the single open stream.
	largeTextPayload := bytes.Repeat([]byte("0123456789abcdef\n"), 600) // 10,200 bytes > 8,000
	peekTextBlob := newTestBlob(object.SHA1, largeTextPayload)
	peekTextBlob.maxChunkRead = 900
	peekTextReader := newTestObjectReader(object.SHA1, peekTextBlob)
	textLoaded, err := content.LoadSideContent(
		ctx,
		false,
		diff.Side{Present: true, Path: "large.txt", Mode: object.ModeRegular, ID: peekTextBlob.ID()},
		content.DefaultProfile(),
		content.SideLoadOptions{
			Source:  diff.ReaderContentSource(peekTextReader),
			Content: defOpts,
		},
	)
	if err != nil || textLoaded.IsBinary || !textLoaded.RawLoaded || !bytes.Equal(textLoaded.TextBytes, largeTextPayload) {
		t.Fatalf("LoadSideContent(>8000 text) failed: isBin=%v loaded=%v err=%v", textLoaded.IsBinary, textLoaded.RawLoaded, err)
	}
	if peekTextBlob.openCalls.Load() != 1 || peekTextBlob.closeCalls.Load() != 1 {
		t.Fatalf("expected single Open/Close on >8000 text blob, got open=%d close=%d",
			peekTextBlob.openCalls.Load(), peekTextBlob.closeCalls.Load())
	}

	// Truncated >8000-byte stream during prefix peek or tail read fails with object.ErrCorrupt and closes stream.
	truncPrefixBlob := newTestBlob(object.SHA1, []byte("short"))
	decl10000 := uint64(10000)
	truncPrefixBlob.declaredSize = &decl10000
	_, err = content.LoadSideContent(
		ctx,
		false,
		diff.Side{Present: true, Path: "trunc1.txt", Mode: object.ModeRegular, Entry: &testEntry{format: object.SHA1, name: "trunc1.txt", mode: object.ModeRegular, targetID: truncPrefixBlob.ID(), targetObj: truncPrefixBlob}},
		content.DefaultProfile(),
		content.SideLoadOptions{Content: defOpts},
	)
	if !errors.Is(err, object.ErrCorrupt) || truncPrefixBlob.closeCalls.Load() != 1 {
		t.Fatalf("expected ErrCorrupt and 1 close on truncated prefix, got err=%v close=%d", err, truncPrefixBlob.closeCalls.Load())
	}

	truncTailBlob := newTestBlob(object.SHA1, bytes.Repeat([]byte("a"), 9000))
	decl12000 := uint64(12000)
	truncTailBlob.declaredSize = &decl12000
	_, err = content.LoadSideContent(
		ctx,
		false,
		diff.Side{Present: true, Path: "trunc2.txt", Mode: object.ModeRegular, Entry: &testEntry{format: object.SHA1, name: "trunc2.txt", mode: object.ModeRegular, targetID: truncTailBlob.ID(), targetObj: truncTailBlob}},
		content.DefaultProfile(),
		content.SideLoadOptions{Content: defOpts},
	)
	if !errors.Is(err, object.ErrCorrupt) || truncTailBlob.closeCalls.Load() != 1 {
		t.Fatalf("expected ErrCorrupt and 1 close on truncated tail, got err=%v close=%d", err, truncTailBlob.closeCalls.Load())
	}

	// 5. Negative BinarySizeThreshold and negative MaxComparisonSize fail with ErrInvalidLineOptions.
	negThreshOpts := defOpts
	negThreshOpts.BinarySizeThreshold = -1
	_, err = content.LoadSideContent(ctx, true, diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: sha1Blob.ID()}, content.DefaultProfile(), content.SideLoadOptions{
		Source:  diff.ReaderContentSource(sha1Reader),
		Content: negThreshOpts,
	})
	if !errors.Is(err, lines.ErrInvalidLineOptions) || errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("LoadSideContent(negative BinarySizeThreshold) = %v, want ErrInvalidLineOptions", err)
	}

	negMaxOpts := defOpts
	negMaxOpts.Lines.MaxComparisonSize = -1
	_, err = content.LoadSideContent(ctx, true, diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: sha1Blob.ID()}, content.DefaultProfile(), content.SideLoadOptions{
		Source:  diff.ReaderContentSource(sha1Reader),
		Content: negMaxOpts,
	})
	if !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("LoadSideContent(negative MaxComparisonSize) = %v, want ErrInvalidLineOptions", err)
	}

	// 6. Worktree InboundConverter normalizes CRLF -> LF on regular files, preserves pre-conversion
	// metadata size for BinarySizeThreshold admission, and is skipped on ModeSymlink alongside textconv.
	crlfConv := diff.InboundConverterFunc(func(_ context.Context, _ string, data []byte) ([]byte, bool, error) {
		out := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		return out, !bytes.Equal(out, data), nil
	})
	wtSide := diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: sha1Blob.ID()}
	wtLoaded, err := content.LoadSideContent(ctx, true, wtSide, content.DefaultProfile(), content.SideLoadOptions{
		Source:           diff.ReaderContentSource(sha1Reader),
		Content:          defOpts,
		InboundConverter: crlfConv,
		WorktreeSide:     true,
	})
	if err != nil || !wtLoaded.InboundConverted || string(wtLoaded.TextBytes) != "line1\nline2\n" || wtLoaded.Size != 12 {
		t.Fatalf("LoadSideContent(worktree CRLF) = (%+v, %v)", wtLoaded, err)
	}

	thresh13Opts := defOpts
	thresh13Opts.BinarySizeThreshold = 13
	thresh13Opts.Lines.MaxComparisonSize = 4
	shrinkBlob := newTestBlob(object.SHA1, []byte("line1\r\nline2\r\n")) // 14 bytes -> shrinks to 12
	shrinkReader := newTestObjectReader(object.SHA1, shrinkBlob)
	shrinkSide := diff.Side{Present: true, Path: "shrink.txt", Mode: object.ModeRegular, ID: shrinkBlob.ID()}
	convCalls := 0
	countingConv := diff.InboundConverterFunc(func(ctx context.Context, path string, data []byte) ([]byte, bool, error) {
		convCalls++
		return crlfConv.ConvertToGit(ctx, path, data)
	})
	shrinkNoLoad, err := content.LoadSideContent(ctx, true, shrinkSide, content.DefaultProfile(), content.SideLoadOptions{
		Source:           diff.ReaderContentSource(shrinkReader),
		InboundConverter: countingConv,
		WorktreeSide:     true,
		Content:          thresh13Opts,
	})
	if err != nil || !shrinkNoLoad.IsBinary || shrinkNoLoad.RawLoaded || shrinkNoLoad.Size != 14 || shrinkBlob.openCalls.Load() != 0 || convCalls != 0 {
		t.Fatalf("LoadSideContent(shrinking > threshold) = (%+v, %v), openCalls=%d, convCalls=%d", shrinkNoLoad, err, shrinkBlob.openCalls.Load(), convCalls)
	}

	readCalledOnPreBin := false
	sideContentPreBin, err := content.LoadSideContent(ctx, false, diff.Side{Present: true, Path: "shrink.txt", Mode: object.ModeRegular}, content.DefaultProfile(), content.SideLoadOptions{
		Source: diff.FuncContentSource{
			SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) { return 14, nil },
			ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) {
				readCalledOnPreBin = true
				return []byte("line1\r\nline2\r\n"), nil
			},
		},
		InboundConverter: countingConv,
		WorktreeSide:     true,
		Content:          thresh13Opts,
	})
	if err != nil || !sideContentPreBin.IsBinary || sideContentPreBin.RawLoaded || sideContentPreBin.RawBytes != nil || sideContentPreBin.Size != 14 || convCalls != 0 || readCalledOnPreBin {
		t.Fatalf("LoadSideContent(FuncContentSource size-first binary) = (%+v, %v), convCalls=%d readCalled=%v", sideContentPreBin, err, convCalls, readCalledOnPreBin)
	}

	expandOpts := defOpts
	expandOpts.BinarySizeThreshold = 13
	expandBlob := newTestBlob(object.SHA1, []byte("line1\nline2\n")) // 12 bytes
	expandReader := newTestObjectReader(object.SHA1, expandBlob)
	expandSide := diff.Side{Present: true, Path: "expand.txt", Mode: object.ModeRegular, ID: expandBlob.ID()}
	expandLoaded, err := content.LoadSideContent(ctx, true, expandSide, content.DefaultProfile(), content.SideLoadOptions{
		Source: diff.ReaderContentSource(expandReader),
		InboundConverter: diff.InboundConverterFunc(func(_ context.Context, _ string, data []byte) ([]byte, bool, error) {
			return bytes.Repeat(data, 2), true, nil // 24 bytes > 13
		}),
		WorktreeSide: true,
		Content:      expandOpts,
	})
	if err != nil || expandLoaded.IsBinary || expandLoaded.Size != 24 || string(expandLoaded.TextBytes) != "line1\nline2\nline1\nline2\n" {
		t.Fatalf("LoadSideContent(expanding <= threshold) = (%+v, %v)", expandLoaded, err)
	}

	// Symlink skips InboundConverter and Textconv (REQ-patch-links).
	symlinkSide := diff.Side{Present: true, Path: "link", Mode: object.ModeSymlink, ID: sha1Blob.ID()}
	tcProfile := content.PathProfile{
		Name: "tc",
		Textconv: func(_ context.Context, _ content.TextconvInput) ([]byte, error) {
			t.Fatal("symlink must not invoke textconv")
			return nil, nil
		},
	}
	symOpts := defOpts
	symOpts.AllowTextconv = true
	symLoaded, err := content.LoadSideContent(ctx, true, symlinkSide, tcProfile, content.SideLoadOptions{
		Source:           diff.ReaderContentSource(sha1Reader),
		Content:          symOpts,
		InboundConverter: crlfConv,
		WorktreeSide:     true,
	})
	if err != nil || symLoaded.InboundConverted || symLoaded.TextConverted || string(symLoaded.TextBytes) != "line1\r\nline2\r\n" {
		t.Fatalf("LoadSideContent(symlink) = (%+v, %v)", symLoaded, err)
	}

	// Regular file with active Textconv converts bytes and forwards AllowProgramExec.
	var seenAllowProg bool
	regTCProfile := content.PathProfile{
		Name:   "tc",
		Binary: diff.BinaryBinary,
		Textconv: func(_ context.Context, in content.TextconvInput) ([]byte, error) {
			seenAllowProg = in.AllowProgramExec
			return []byte("converted\n"), nil
		},
	}
	tcContentOpts := defOpts
	tcContentOpts.AllowTextconv = true
	tcContentOpts.AllowProgramExec = true
	tcLoaded, err := content.LoadSideContent(ctx, false, wtSide, regTCProfile, content.SideLoadOptions{
		Source:  diff.ReaderContentSource(sha1Reader),
		Content: tcContentOpts,
	})
	if err != nil || !tcLoaded.TextConverted || tcLoaded.IsBinary || !seenAllowProg || string(tcLoaded.TextBytes) != "converted\n" {
		t.Fatalf("LoadSideContent(textconv) = (%+v, %v), seenAllowProg=%v", tcLoaded, err, seenAllowProg)
	}
}

func TestValidateContentWalkInput(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-nondirectory",
		"REQ-patch-precedence",
		"REQ-line-diff-precedence",
	)

	cancCtx, cancel := context.WithCancel(context.Background())
	cancel()

	b1 := newTestBlob(object.SHA1, []byte("a\n"))
	sha256Blob := newTestBlob(object.SHA256, []byte("b\n"))
	readerSrc := diff.ReaderContentSource(newTestObjectReader(object.SHA1, b1))

	// 1. Invalid line options return *WalkValidationError wrapping *lines.InvalidLineOptionsError.
	badLineOpts := content.DefaultOptions()
	badLineOpts.Lines.ContextLines = -2
	_, err := content.ValidateContentWalkInput(cancCtx, nil, badLineOpts, readerSrc, object.SHA1, true)
	var walkErr *content.WalkValidationError
	if !errors.As(err, &walkErr) || walkErr.Role != "lines_options" || walkErr.Option != "ContextLines" || !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected WalkValidationError(lines_options), got %v", err)
	}
	if !strings.Contains(walkErr.Error(), "ContextLines") {
		t.Fatalf("unexpected Error(): %q", walkErr.Error())
	}

	// 2. Negative BinarySizeThreshold returns *WalkValidationError(content_options).
	badThreshOpts := content.DefaultOptions()
	badThreshOpts.BinarySizeThreshold = -5
	_, err = content.ValidateContentWalkInput(cancCtx, nil, badThreshOpts, readerSrc, object.SHA1, true)
	if !errors.As(err, &walkErr) || walkErr.Role != "content_options" || walkErr.Option != "BinarySizeThreshold" || !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("expected WalkValidationError(BinarySizeThreshold), got %v", err)
	}

	// 3. Directory row rejected ahead of regex compilation, format mismatch, and cancellation.
	dirDiffs := []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Present: true, Path: "sub/dir", Mode: object.ModeDir, ID: sha256Blob.ID()},
	}}
	_, err = content.ValidateContentWalkInput(cancCtx, dirDiffs, content.DefaultOptions(), readerSrc, object.SHA1, true)
	if !errors.As(err, &walkErr) || walkErr.Role != "nondirectory" || walkErr.DiffIndex != 0 || walkErr.Value != "sub/dir" {
		t.Fatalf("expected WalkValidationError(nondirectory) at index 0, got %v (%+v)", err, walkErr)
	}
	if errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatal("directory row WalkValidationError must not match diff.ErrInvalidComparisonOptions")
	}

	// Nil receiver safety on WalkValidationError.
	var nilWalk *content.WalkValidationError
	if nilWalk.Error() != "<nil>" || nilWalk.Unwrap() != nil {
		t.Fatalf("typed-nil WalkValidationError guard failed")
	}

	// 4. IgnoreLinePatterns and ExplicitFuncname validation + checkExplicitFuncname toggle.
	comp := &testRegexCompiler{}
	validWalkOpts := content.DefaultOptions()
	validWalkOpts.RegexCompiler = comp
	validWalkOpts.IgnoreLinePatterns = []string{"^#"}
	badFunc := content.FuncnamePattern{Pattern: "[unclosed"}
	validWalkOpts.ExplicitFuncname = &badFunc

	// When checkExplicitFuncname is false (e.g., diffstat), ExplicitFuncname is not compiled.
	matchers, err := content.ValidateContentWalkInput(context.Background(), nil, validWalkOpts, readerSrc, object.SHA1, false)
	if err != nil || len(matchers) != 1 {
		t.Fatalf("ValidateContentWalkInput(checkExplicitFuncname=false) = (%d, %v)", len(matchers), err)
	}
	// When checkExplicitFuncname is true (e.g., patch.Build), invalid ExplicitFuncname fails with ErrInvalidPattern.
	if _, err := content.ValidateContentWalkInput(cancCtx, nil, validWalkOpts, readerSrc, object.SHA1, true); !errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("ValidateContentWalkInput(checkExplicitFuncname=true) = %v, want ErrInvalidPattern", err)
	}

	// 5. Format mismatch delegated to diff.ValidateDiffFormatsAndIDs.
	mismatchDiffs := []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: sha256Blob.ID()},
	}}
	if _, err := content.ValidateContentWalkInput(cancCtx, mismatchDiffs, content.DefaultOptions(), readerSrc, object.SHA1, false); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch, got %v", err)
	}
}

func TestCustomBinaryClassifierOverridesSizeThreshold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Plain content.Options with zero BinarySizeThreshold (0) delegates to
	// caller-supplied BinaryClassifier rather than short-circuiting on size > 0.
	var seenSizes []uint64
	var seenPrefixes []int
	alwaysText := diff.BinaryClassifierFunc(func(_ context.Context, size uint64, prefix []byte) (bool, error) {
		seenSizes = append(seenSizes, size)
		seenPrefixes = append(seenPrefixes, len(prefix))
		return false, nil
	})

	plainOpts := content.Options{
		Lines:            lines.DefaultOptions(),
		BinaryClassifier: alwaysText,
	}
	resBytes, err := content.Bytes(ctx, []byte("old\n"), []byte("new\n"), plainOpts)
	if err != nil {
		t.Fatalf("Bytes with custom BinaryClassifier and zero BinarySizeThreshold failed: %v", err)
	}
	if resBytes.Binary || resBytes.LineDiff.AddedLines != 1 || resBytes.LineDiff.RemovedLines != 1 {
		t.Fatalf("expected text diff via custom BinaryClassifier, got %+v", resBytes)
	}

	// 2. >8,000-byte blob exceeding BinarySizeThreshold still invokes custom
	// BinaryClassifier with an 8,000-byte prefix and loads full text when false.
	largeText := make([]byte, 9000)
	for i := range largeText {
		largeText[i] = 'a'
		if i%60 == 59 {
			largeText[i] = '\n'
		}
	}
	blobLarge := newTestBlob(object.SHA1, largeText)
	reader := newTestObjectReader(object.SHA1, blobLarge)
	seenSizes = nil
	seenPrefixes = nil

	loaded, err := content.LoadSideContent(ctx, false, diff.Side{
		Present: true,
		Path:    "large.txt",
		Mode:    object.ModeRegular,
		ID:      blobLarge.ID(),
	}, content.DefaultProfile(), content.SideLoadOptions{
		Source: diff.ReaderContentSource(reader),
		Content: content.Options{
			BinarySizeThreshold: 10, // smaller than 9000, but custom BinaryClassifier overrides it
			BinaryClassifier:    alwaysText,
		},
	})
	if err != nil {
		t.Fatalf("LoadSideContent with custom BinaryClassifier failed: %v", err)
	}
	if loaded.IsBinary || len(loaded.TextBytes) != len(largeText) {
		t.Fatalf("expected custom BinaryClassifier to admit 9000-byte text, got binary=%v len=%d", loaded.IsBinary, len(loaded.TextBytes))
	}
	if len(seenSizes) != 1 || seenSizes[0] != 9000 || seenPrefixes[0] != diff.BinaryPrefixScanLen {
		t.Fatalf("unexpected custom BinaryClassifier call args: sizes=%v prefixes=%v", seenSizes, seenPrefixes)
	}

	// 3. Custom BinaryClassifier error propagates cleanly.
	boom := errors.New("custom classifier failure")
	_, err = content.Bytes(ctx, []byte("a\n"), []byte("b\n"), content.Options{
		Lines: lines.DefaultOptions(),
		BinaryClassifier: diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
			return false, boom
		}),
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected custom classifier error %v, got %v", boom, err)
	}

	// 4. LoadSideContent attaches SideDirection(ctx) == isNew to Source.Size and Source.Read calls.
	var seenDirs []bool
	dirSrc := diff.FuncContentSource{
		SizeFunc: func(sCtx context.Context, _ diff.Side) (uint64, error) {
			isNew, ok := diff.SideDirection(sCtx)
			if !ok {
				return 0, errors.New("missing SideDirection on Size")
			}
			seenDirs = append(seenDirs, isNew)
			return 6, nil
		},
		ReadFunc: func(sCtx context.Context, _ diff.Side) ([]byte, error) {
			isNew, ok := diff.SideDirection(sCtx)
			if !ok {
				return nil, errors.New("missing SideDirection on Read")
			}
			seenDirs = append(seenDirs, isNew)
			if isNew {
				return []byte("new!!\n"), nil
			}
			return []byte("old!!\n"), nil
		},
	}
	side := diff.Side{Present: true, Path: "f.txt", Mode: object.ModeRegular, ID: blobLarge.ID()}
	oldDirLoaded, err := content.LoadSideContent(ctx, false, side, content.DefaultProfile(), content.SideLoadOptions{
		Source:  dirSrc,
		Content: content.DefaultOptions(),
	})
	if err != nil || string(oldDirLoaded.TextBytes) != "old!!\n" {
		t.Fatalf("LoadSideContent(isNew=false) = (%q, %v)", oldDirLoaded.TextBytes, err)
	}
	newDirLoaded, err := content.LoadSideContent(ctx, true, side, content.DefaultProfile(), content.SideLoadOptions{
		Source:  dirSrc,
		Content: content.DefaultOptions(),
	})
	if err != nil || string(newDirLoaded.TextBytes) != "new!!\n" {
		t.Fatalf("LoadSideContent(isNew=true) = (%q, %v)", newDirLoaded.TextBytes, err)
	}
	if len(seenDirs) != 4 || seenDirs[0] || seenDirs[1] || !seenDirs[2] || !seenDirs[3] {
		t.Fatalf("unexpected SideDirection sequence: %v, want [false false true true]", seenDirs)
	}

	// 5. Live SideOpener reporting Size() > 8000 that shrinks to < 8000 on Open() succeeds without false CorruptError.
	shrinkingSrc := shrinkingOpenerSource{
		initialSize: 10000,
		openedBytes: bytes.Repeat([]byte("s"), 500),
	}
	shrunkLoaded, err := content.LoadSideContent(ctx, false, side, content.DefaultProfile(), content.SideLoadOptions{
		Source:  shrinkingSrc,
		Content: content.DefaultOptions(),
	})
	if err != nil || shrunkLoaded.IsBinary || len(shrunkLoaded.TextBytes) != 500 {
		t.Fatalf("LoadSideContent(shrunk SideOpener) = (isBin=%v, len=%d, err=%v), want (false, 500, nil)", shrunkLoaded.IsBinary, len(shrunkLoaded.TextBytes), err)
	}
}

type shrinkingOpenerSource struct {
	initialSize uint64
	openedBytes []byte
}

func (s shrinkingOpenerSource) Size(context.Context, diff.Side) (uint64, error) {
	return s.initialSize, nil
}

func (s shrinkingOpenerSource) Read(context.Context, diff.Side) ([]byte, error) {
	return bytes.Clone(s.openedBytes), nil
}

func (s shrinkingOpenerSource) Open(context.Context, diff.Side) (io.ReadCloser, uint64, error) {
	return io.NopCloser(bytes.NewReader(s.openedBytes)), uint64(len(s.openedBytes)), nil
}
