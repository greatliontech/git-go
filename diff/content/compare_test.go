package content_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBytesAndBlobsClassificationOrder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-inputs",
		"REQ-line-diff-classify",
		"REQ-line-diff-threshold",
		"REQ-line-diff-binary-pair",
		"REQ-line-diff-comparison-limit",
		"REQ-line-diff-comparison-size",
		"REQ-line-diff-success",
		"REQ-line-diff-outcomes",
		"REQ-line-diff-live",
		"REQ-line-diff-finite",
	)
	ctx := context.Background()

	nulData := []byte("alpha\x00beta\n")
	plainData := []byte("alpha\nbeta\n")

	// 1. Automatic classification marks nulData as binary (REQ-line-diff-classify, REQ-line-diff-binary-pair).
	opts := content.DefaultOptions()
	opts.OldPath = "a.bin"
	opts.NewPath = "a.bin"
	cd, err := content.Bytes(ctx, nulData, plainData, opts)
	if err != nil {
		t.Fatalf("Bytes failed: %v", err)
	}
	if !cd.Binary || cd.HasLineCounts || len(cd.LineDiff.Hunks) != 0 {
		t.Fatalf("expected binary ContentDifference without hunks/line counts, got %+v", cd)
	}
	if !cd.BinaryDiff.Old.Present || cd.BinaryDiff.Old.Size != uint64(len(nulData)) {
		t.Fatalf("unexpected Old SideSummary: %+v", cd.BinaryDiff.Old)
	}

	// Zero BinarySizeThreshold (plain scalar zero value) classifies nonempty automatic input as binary
	// and empty input as text (REQ-line-diff-threshold).
	zeroThreshOpts := content.DefaultOptions()
	zeroThreshOpts.BinarySizeThreshold = 0
	cdZeroNonEmpty, err := content.Bytes(ctx, plainData, plainData, zeroThreshOpts)
	if err != nil || !cdZeroNonEmpty.Binary {
		t.Fatalf("BinarySizeThreshold=0 on nonempty expected binary, got (%+v, %v)", cdZeroNonEmpty, err)
	}
	cdZeroEmpty, err := content.Bytes(ctx, nil, nil, zeroThreshOpts)
	if err != nil || cdZeroEmpty.Binary || !cdZeroEmpty.HasLineCounts {
		t.Fatalf("BinarySizeThreshold=0 on empty expected text, got (%+v, %v)", cdZeroEmpty, err)
	}

	// 2. ForceText (-a) overrides NUL, binary profile setting, and size threshold,
	// while still enforcing MaxComparisonSize (REQ-line-diff-classify, REQ-line-diff-comparison-size).
	forceOpts := content.DefaultOptions()
	forceOpts.OldPath = "a.bin"
	forceOpts.NewPath = "a.bin"
	forceOpts.ForceText = true
	forceOpts.BinarySizeThreshold = 0
	forceOpts.Profiles = content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{Name: "!diff", Binary: diff.BinaryBinary}, nil
	})
	cdForce, err := content.Bytes(ctx, nulData, plainData, forceOpts)
	if err != nil {
		t.Fatalf("Bytes with ForceText failed: %v", err)
	}
	if cdForce.Binary || !cdForce.HasLineCounts || len(cdForce.LineDiff.Hunks) != 1 {
		t.Fatalf("expected text line diff under ForceText, got %+v", cdForce)
	}

	tooSmallOpts := content.DefaultOptions()
	tooSmallOpts.ForceText = true
	tooSmallOpts.Lines.MaxComparisonSize = 4
	_, err = content.Bytes(ctx, nulData, plainData, tooSmallOpts)
	if !errors.Is(err, lines.ErrComparisonTooLarge) {
		t.Fatalf("expected ErrComparisonTooLarge under ForceText, got %v", err)
	}

	// 3. Profile BinaryText forces text even with NUL; BinaryBinary forces binary without opening stream.
	blobNul := newTestBlob(object.SHA1, nulData)
	blobPlain := newTestBlob(object.SHA1, plainData)

	textProfOpts := content.DefaultOptions()
	textProfOpts.Profiles = content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{Name: "diff=true", Binary: diff.BinaryText}, nil
	})
	cdSet, err := content.Blobs(
		ctx,
		content.PresentBlobSide("f.dat", object.ModeRegular, blobNul),
		content.PresentBlobSide("f.dat", object.ModeRegular, blobPlain),
		textProfOpts,
	)
	if err != nil || cdSet.Binary || !cdSet.HasLineCounts {
		t.Fatalf("expected BinaryText profile to force text, got (%+v, %v)", cdSet, err)
	}

	blobUnset := newTestBlob(object.SHA1, plainData)
	binProfOpts := content.DefaultOptions()
	binProfOpts.Profiles = content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{Name: "!diff", Binary: diff.BinaryBinary}, nil
	})
	cdUnset, err := content.Blobs(
		ctx,
		content.PresentBlobSide("f.bin", object.ModeRegular, blobUnset),
		content.AbsentBlobSide("f.bin"),
		binProfOpts,
	)
	if err != nil || !cdUnset.Binary || cdUnset.BinaryDiff.New.Present {
		t.Fatalf("expected BinaryBinary profile to force binary with absent new side, got (%+v, %v)", cdUnset, err)
	}
	if blobUnset.openCalls.Load() != 0 {
		t.Fatalf("expected BinaryBinary blob stream not to be opened, got %d open calls", blobUnset.openCalls.Load())
	}
}

func TestBlobsSizeFirstAndSizeNoLoad(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-size-first",
		"REQ-line-diff-size-no-load",
		"REQ-line-diff-binary-pair",
		"REQ-line-diff-release",
	)
	ctx := context.Background()

	var order []string
	var mu sync.Mutex

	bOld := newTestBlob(object.SHA1, []byte("hello\n"))
	bOld.label = "old"
	bOld.sizeOrder = &order
	bOld.orderMu = &mu

	bNew := newTestBlob(object.SHA1, []byte("world\n"))
	bNew.label = "new"
	bNew.sizeOrder = &order
	bNew.orderMu = &mu

	cd, err := content.Blobs(
		ctx,
		content.PresentBlobSide("file.txt", object.ModeRegular, bOld),
		content.PresentBlobSide("file.txt", object.ModeRegular, bNew),
		content.DefaultOptions(),
	)
	if err != nil {
		t.Fatalf("Blobs failed: %v", err)
	}
	if cd.Binary || !cd.HasLineCounts {
		t.Fatalf("expected text diff, got %+v", cd)
	}
	if bOld.closeCalls.Load() != 1 || bNew.closeCalls.Load() != 1 {
		t.Fatalf("expected both blob streams to be closed once, got old=%d new=%d", bOld.closeCalls.Load(), bNew.closeCalls.Load())
	}
	wantOrder := []string{"size:old", "open:old", "size:new", "open:new"}
	if len(order) != len(wantOrder) {
		t.Fatalf("call order = %v, want %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("call order[%d] = %q, want %q", i, order[i], wantOrder[i])
		}
	}

	// When size > BinarySizeThreshold, Blob.Size is called and Blob.Open is NOT called
	// (REQ-line-diff-size-first, REQ-line-diff-size-no-load).
	bigBlob := newTestBlob(object.SHA1, []byte("0123456789abcdef"))
	smallOpts := content.DefaultOptions()
	smallOpts.BinarySizeThreshold = 8
	cdBig, err := content.Blobs(
		ctx,
		content.PresentBlobSide("big.txt", object.ModeRegular, bigBlob),
		content.AbsentBlobSide("big.txt"),
		smallOpts,
	)
	if err != nil {
		t.Fatalf("Blobs above threshold failed: %v", err)
	}
	if !cdBig.Binary || cdBig.BinaryDiff.Old.Size != 16 {
		t.Fatalf("expected binary diff with size 16, got %+v", cdBig)
	}
	if bigBlob.sizeCalls.Load() != 1 || bigBlob.openCalls.Load() != 0 {
		t.Fatalf("expected 1 size call and 0 open calls, got size=%d open=%d", bigBlob.sizeCalls.Load(), bigBlob.openCalls.Load())
	}
}

func TestBlobsSourceReaderAndAbsentSides(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-inputs",
		"REQ-line-diff-source",
		"REQ-line-diff-absent",
		"REQ-line-diff-type",
		"REQ-line-diff-read-failure",
	)
	ctx := context.Background()
	defOpts := content.DefaultOptions()

	b1 := newTestBlob(object.SHA1, []byte("one\ntwo\n"))
	b2 := newTestBlob(object.SHA1, []byte("one\nthree\n"))
	reader := newTestObjectReader(object.SHA1, b1, b2)

	rs1, err := content.PresentReaderSide("f.txt", object.ModeRegular, b1.ID(), reader)
	if err != nil {
		t.Fatalf("PresentReaderSide(b1): %v", err)
	}
	rs2, err := content.PresentReaderSide("f.txt", object.ModeRegular, b2.ID(), reader)
	if err != nil {
		t.Fatalf("PresentReaderSide(b2): %v", err)
	}
	cd, err := content.Blobs(ctx, rs1, rs2, defOpts)
	if err != nil {
		t.Fatalf("Blobs via Source reader failed: %v", err)
	}
	if cd.Binary || cd.LineDiff.AddedLines != 1 || cd.LineDiff.RemovedLines != 1 {
		t.Fatalf("unexpected LineDiff: %+v", cd.LineDiff)
	}

	if _, err := content.PresentReaderSide("f.txt", object.ModeRegular, b1.ID(), nil); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("PresentReaderSide(nil source) = %v, want ErrInvalidLookupArgument", err)
	}

	// Both sides absent acts as empty content without any object lookup (REQ-line-diff-absent).
	cdEmpty, err := content.Blobs(
		ctx,
		content.AbsentBlobSide("f.txt"),
		content.AbsentBlobSide("f.txt"),
		defOpts,
	)
	if err != nil || cdEmpty.Binary || len(cdEmpty.LineDiff.Hunks) != 0 {
		t.Fatalf("expected empty text diff for two absent sides, got (%+v, %v)", cdEmpty, err)
	}

	// Non-blob object resolved from Source fails with object.ErrUnexpectedObjectType.
	treeObj := newTestTree(object.SHA1)
	readerWithTree := newTestObjectReader(object.SHA1, treeObj)
	rsTree, err := content.PresentReaderSide("dir", object.ModeRegular, treeObj.ID(), readerWithTree)
	if err != nil {
		t.Fatalf("PresentReaderSide(tree): %v", err)
	}
	_, err = content.Blobs(
		ctx,
		rsTree,
		content.AbsentBlobSide("dir"),
		defOpts,
	)
	if !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("expected ErrUnexpectedObjectType, got %v", err)
	}
}

func TestProfileFuncnameCustomOverrideAndAlgorithmPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-textconv-classify",
		"REQ-line-diff-config",
		"REQ-patch-driver-select",
		"REQ-line-diff-function-pattern",
		"REQ-line-diff-ignore-patterns",
	)
	ctx := context.Background()

	// 1. Textconv on PathProfile converts NUL-containing binary data into text.
	bOld := newTestBlob(object.SHA1, []byte("BIN\x00v1"))
	bNew := newTestBlob(object.SHA1, []byte("BIN\x00v2"))
	tcOpts := content.DefaultOptions()
	tcOpts.AllowTextconv = true
	tcOpts.Profiles = content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{
			Name:   "customdrv",
			Binary: diff.BinaryBinary,
			Textconv: func(_ context.Context, in content.TextconvInput) ([]byte, error) {
				replaced := bytes.ReplaceAll(in.Content, []byte{0}, []byte(":"))
				return append(replaced, '\n'), nil
			},
		}, nil
	})
	cdTC, err := content.Blobs(
		ctx,
		content.PresentBlobSide("data.custom", object.ModeRegular, bOld),
		content.PresentBlobSide("data.custom", object.ModeRegular, bNew),
		tcOpts,
	)
	if err != nil || cdTC.Binary || cdTC.LineDiff.AddedLines != 1 || cdTC.LineDiff.RemovedLines != 1 {
		t.Fatalf("Blobs with profile textconv = (%+v, %v)", cdTC, err)
	}

	// 2. Profile Funcname overrides DefaultFuncnameFinder() from DefaultOptions(),
	// while a custom caller Lines.Funcname (!IsDefaultFuncnameFinder) wins over profile Funcname!
	oldGo := []byte("package main\n\nfunc Hello() {\n\tprintln(1)\n\tprintln(2)\n\tprintln(3)\n\tprintln(4)\n\tprintln(5)\n}\n")
	newGo := []byte("package main\n\nfunc Hello() {\n\tprintln(1)\n\tprintln(2)\n\tprintln(3)\n\tprintln(4)\n\tprintln(99)\n}\n")

	goProfResolver := content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{
			Name: "golang",
			Funcname: content.FuncnamePattern{
				Pattern: "^func ([A-Za-z0-9_]+)",
				Dialect: regex.DialectERE,
			},
		}, nil
	})

	profFuncOpts := content.DefaultOptions()
	profFuncOpts.OldPath = "main.go"
	profFuncOpts.NewPath = "main.go"
	profFuncOpts.Profiles = goProfResolver
	profFuncOpts.RegexCompiler = &testRegexCompiler{}
	cdProfFunc, err := content.Bytes(ctx, oldGo, newGo, profFuncOpts)
	if err != nil || len(cdProfFunc.LineDiff.Hunks) != 1 || cdProfFunc.LineDiff.Hunks[0].FunctionHeading != "Hello" {
		t.Fatalf("expected profile funcname capture 'Hello', got (%+v, %v)", cdProfFunc.LineDiff.Hunks, err)
	}

	customFuncOpts := profFuncOpts
	customFuncOpts.Lines.Funcname = lines.FuncnameFinderFunc(func(_ context.Context, line string) (string, bool, error) {
		if len(line) >= 4 && line[:4] == "func" {
			return "CUSTOM_HEADING", true, nil
		}
		return "", false, nil
	})
	cdCustomFunc, err := content.Bytes(ctx, oldGo, newGo, customFuncOpts)
	if err != nil || len(cdCustomFunc.LineDiff.Hunks) != 1 || cdCustomFunc.LineDiff.Hunks[0].FunctionHeading != "CUSTOM_HEADING" {
		t.Fatalf("expected custom Lines.Funcname to win, got (%+v, %v)", cdCustomFunc.LineDiff.Hunks, err)
	}

	// 3. Stateless algorithm precedence starting from DefaultOptions():
	// Lines.Algorithm > primary profile Algorithm > ConfiguredAlgorithm > Myers.
	algOld := []byte("U\na\na\na\n")
	algNew := []byte("a\na\na\nU\n")

	cdDef, err := content.Bytes(ctx, algOld, algNew, content.DefaultOptions())
	if err != nil || cdDef.LineDiff.AddedLines != 1 || cdDef.LineDiff.RemovedLines != 1 {
		t.Fatalf("default Myers expected +1/-1, got (%+v, %v)", cdDef.LineDiff, err)
	}

	cfgPatOpts := content.DefaultOptions()
	cfgPatOpts.ConfiguredAlgorithm = lines.Patience()
	cdCfg, err := content.Bytes(ctx, algOld, algNew, cfgPatOpts)
	if err != nil || cdCfg.LineDiff.AddedLines != 3 || cdCfg.LineDiff.RemovedLines != 3 {
		t.Fatalf("ConfiguredAlgorithm Patience expected +3/-3, got (%+v, %v)", cdCfg.LineDiff, err)
	}

	profPatOpts := content.DefaultOptions()
	profPatOpts.OldPath = "f.pat"
	profPatOpts.NewPath = "f.pat"
	profPatOpts.ConfiguredAlgorithm = lines.Myers()
	profPatOpts.Profiles = content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{Name: "pat", Algorithm: lines.Patience()}, nil
	})
	cdProfPat, err := content.Bytes(ctx, algOld, algNew, profPatOpts)
	if err != nil || cdProfPat.LineDiff.AddedLines != 3 || cdProfPat.LineDiff.RemovedLines != 3 {
		t.Fatalf("profile Patience over ConfiguredAlgorithm Myers expected +3/-3, got (%+v, %v)", cdProfPat.LineDiff, err)
	}

	expMyersOpts := profPatOpts
	expMyersOpts.Lines.Algorithm = lines.Myers()
	cdExpMyers, err := content.Bytes(ctx, algOld, algNew, expMyersOpts)
	if err != nil || cdExpMyers.LineDiff.AddedLines != 1 || cdExpMyers.LineDiff.RemovedLines != 1 {
		t.Fatalf("explicit Lines.Algorithm Myers over profile Patience expected +1/-1, got (%+v, %v)", cdExpMyers.LineDiff, err)
	}
}

func TestBlobsErrorPrecedenceAndRelease(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-outcomes",
		"REQ-line-diff-type",
		"REQ-line-diff-read-failure",
		"REQ-line-diff-release",
		"REQ-line-diff-precedence",
		"REQ-line-diff-cancel",
	)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	sha1Blob := newTestBlob(object.SHA1, []byte("a\n"))
	sha256Blob := newTestBlob(object.SHA256, []byte("b\n"))
	zeroIDBlob := &testBlob{
		format: object.SHA1,
		id:     object.ID{},
		data:   []byte("a\n"),
	}

	// 1. Invalid options beat format mismatch, zero ID, and canceled context (REQ-line-diff-precedence).
	badOpts := content.DefaultOptions()
	badOpts.Lines.ContextLines = -1
	_, err := content.Blobs(
		canceledCtx,
		content.PresentBlobSide("a", object.ModeRegular, sha1Blob),
		content.PresentBlobSide("a", object.ModeRegular, sha256Blob),
		badOpts,
	)
	if !errors.Is(err, lines.ErrInvalidLineOptions) {
		t.Fatalf("precedence 1 (invalid options): got %v, want ErrInvalidLineOptions", err)
	}

	// 2. Hash format mismatch beats zero ID and canceled context (REQ-line-diff-precedence).
	_, err = content.Blobs(
		canceledCtx,
		content.PresentBlobSide("a", object.ModeRegular, sha1Blob),
		content.PresentBlobSide("a", object.ModeRegular, sha256Blob),
		content.DefaultOptions(),
	)
	if !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("precedence 2 (format mismatch): got %v, want ErrFormatMismatch", err)
	}

	// 3. Zero/invalid ID beats canceled context (REQ-line-diff-precedence).
	_, err = content.Blobs(
		canceledCtx,
		content.PresentBlobSide("a", object.ModeRegular, zeroIDBlob),
		content.PresentBlobSide("a", object.ModeRegular, sha1Blob),
		content.DefaultOptions(),
	)
	if !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("precedence 3 (zero ID): got %v, want ErrInvalidLookupArgument", err)
	}

	// 4. Canceled context beats blob size/open/profile reads (REQ-line-diff-precedence, REQ-line-diff-cancel).
	_, err = content.Blobs(
		canceledCtx,
		content.PresentBlobSide("a", object.ModeRegular, sha1Blob),
		content.PresentBlobSide("a", object.ModeRegular, sha1Blob),
		content.DefaultOptions(),
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("precedence 4 (canceled context): got %v, want context.Canceled", err)
	}
	if sha1Blob.sizeCalls.Load() != 0 || sha1Blob.openCalls.Load() != 0 {
		t.Fatalf("expected 0 blob calls on pre-canceled context, got size=%d open=%d", sha1Blob.sizeCalls.Load(), sha1Blob.openCalls.Load())
	}

	// 5. Stream release on read error (REQ-line-diff-release).
	errBlob := newTestBlob(object.SHA1, []byte("hello\n"))
	errBlob.readErr = io.ErrUnexpectedEOF
	_, err = content.Blobs(
		context.Background(),
		content.PresentBlobSide("a", object.ModeRegular, errBlob),
		content.AbsentBlobSide("a"),
		content.DefaultOptions(),
	)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected ErrUnexpectedEOF, got %v", err)
	}
	if errBlob.closeCalls.Load() != 1 {
		t.Fatalf("expected failed stream to be closed once, got %d", errBlob.closeCalls.Load())
	}
}

func TestBytesAndBlobsProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-classify",
		"REQ-line-diff-size-first",
		"REQ-line-diff-size-no-load",
		"REQ-line-diff-binary-pair",
		"REQ-line-diff-success",
		"REQ-line-diff-live",
		"REQ-line-diff-finite",
	)
	rapid.Check(t, func(rt *rapid.T) {
		oldData := rapid.SliceOfN(rapid.Byte(), 0, 128).Draw(rt, "oldData")
		newData := rapid.SliceOfN(rapid.Byte(), 0, 128).Draw(rt, "newData")
		forceText := rapid.Bool().Draw(rt, "forceText")

		ctx := context.Background()
		opts := content.DefaultOptions()
		opts.OldPath = "prop.txt"
		opts.NewPath = "prop.txt"
		opts.ForceText = forceText

		resBytes, err := content.Bytes(ctx, oldData, newData, opts)
		if err != nil {
			rt.Fatalf("Bytes failed: %v", err)
		}

		bOld := newTestBlob(object.SHA1, oldData)
		bNew := newTestBlob(object.SHA1, newData)
		resBlobs, err := content.Blobs(
			ctx,
			content.PresentBlobSide("prop.txt", object.ModeRegular, bOld),
			content.PresentBlobSide("prop.txt", object.ModeRegular, bNew),
			opts,
		)
		if err != nil {
			rt.Fatalf("Blobs failed: %v", err)
		}

		if resBytes.Binary != resBlobs.Binary || resBytes.HasLineCounts != resBlobs.HasLineCounts {
			rt.Fatalf("Bytes vs Blobs classification mismatch: %+v vs %+v", resBytes, resBlobs)
		}
		if resBytes.Binary {
			if len(resBytes.LineDiff.Hunks) != 0 || resBytes.HasLineCounts {
				rt.Fatalf("binary difference must not carry line counts or hunks: %+v", resBytes)
			}
		} else {
			if !resBytes.HasLineCounts {
				rt.Fatalf("text difference must have HasLineCounts=true")
			}
			if resBytes.LineDiff.AddedLines != resBlobs.LineDiff.AddedLines ||
				resBytes.LineDiff.RemovedLines != resBlobs.LineDiff.RemovedLines {
				rt.Fatalf("line count mismatch between Bytes and Blobs: %+v vs %+v", resBytes.LineDiff, resBlobs.LineDiff)
			}
		}
	})
}

func TestNilFuncnameSuppressesProfileHeadings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	oldSrc := []byte("func alpha() {\n\tkeep()\n\told()\n}\n")
	newSrc := []byte("func alpha() {\n\tkeep()\n\tnew()\n}\n")

	profResolver := content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{
			Name: "golang",
			Funcname: content.FuncnamePattern{
				Pattern: "^func",
				Dialect: regex.DialectERE,
			},
		}, nil
	})

	// 1. Lines.Funcname == nil with RegexCompiler == nil must NOT fail with
	// ErrCapabilityUnavailable even when PathProfile carries a Funcname pattern.
	optsNoRegex := content.DefaultOptions()
	optsNoRegex.Lines.Funcname = nil
	optsNoRegex.Lines.ContextLines = 1
	optsNoRegex.OldPath = "main.go"
	optsNoRegex.NewPath = "main.go"
	optsNoRegex.Profiles = profResolver

	resNoRegex, err := content.Bytes(ctx, oldSrc, newSrc, optsNoRegex)
	if err != nil {
		t.Fatalf("Bytes with nil Funcname and nil RegexCompiler failed: %v", err)
	}
	if len(resNoRegex.LineDiff.Hunks) != 1 || resNoRegex.LineDiff.Hunks[0].FunctionHeading != "" {
		t.Fatalf("expected suppressed heading with nil Funcname, got %+v", resNoRegex.LineDiff.Hunks)
	}

	// 2. Even when RegexCompiler is provided, Lines.Funcname == nil suppresses
	// profile headings unless ExplicitFuncname is explicitly set.
	optsWithRegex := optsNoRegex
	optsWithRegex.RegexCompiler = &testRegexCompiler{}
	resWithRegex, err := content.Bytes(ctx, oldSrc, newSrc, optsWithRegex)
	if err != nil {
		t.Fatalf("Bytes with nil Funcname and non-nil RegexCompiler failed: %v", err)
	}
	if len(resWithRegex.LineDiff.Hunks) != 1 || resWithRegex.LineDiff.Hunks[0].FunctionHeading != "" {
		t.Fatalf("expected suppressed heading even with RegexCompiler, got %+v", resWithRegex.LineDiff.Hunks)
	}

	// 3. ExplicitFuncname overrides Lines.Funcname == nil.
	explicitPat := content.FuncnamePattern{Pattern: "^func", Dialect: regex.DialectERE}
	optsExplicit := optsWithRegex
	optsExplicit.ExplicitFuncname = &explicitPat
	resExplicit, err := content.Bytes(ctx, oldSrc, newSrc, optsExplicit)
	if err != nil {
		t.Fatalf("Bytes with ExplicitFuncname failed: %v", err)
	}
	if len(resExplicit.LineDiff.Hunks) != 1 || resExplicit.LineDiff.Hunks[0].FunctionHeading != "func" {
		t.Fatalf("expected ExplicitFuncname heading, got %+v", resExplicit.LineDiff.Hunks)
	}
}
