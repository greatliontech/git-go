package archive_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestZipEncoderHeadersModesStreamingAndComments(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-sequence-encoder",
		"REQ-archive-properties",
		"REQ-archive-zip-headers",
		"REQ-archive-zip-metadata",
		"REQ-archive-zip-modes",
		"REQ-archive-zip-streaming",
		"REQ-archive-zip64",
		"REQ-archive-zip-comment",
		"REQ-archive-compression",
	)

	ctx := context.Background()
	if _, err := archive.NewZipEncoder(nil, archive.DefaultZipEncoderOptions()); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for nil writer, got %v", err)
	}
	if _, err := archive.NewZipEncoder(&bytes.Buffer{}, archive.ZipEncoderOptions{CompressionLevel: 10}); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for level 10, got %v", err)
	}

	commitID := hashBlobID(object.SHA1, []byte("zip-commit"))
	blobID := hashBlobID(object.SHA1, []byte("zip-blob"))

	var buf bytes.Buffer
	enc, err := archive.NewZipEncoder(&buf, archive.ZipEncoderOptions{
		CompressionLevel:      6,
		TimezoneOffsetMinutes: 120, // +02:00 explicit timezone, zero host TZ dependency
	})
	if err != nil {
		t.Fatal(err)
	}
	const ts = int64(1700000003) // odd second -> truncated to 2s DOS resolution, exact low-32 in 0x5455
	if err := enc.WriteHeader(ctx, commitID, ts); err != nil {
		t.Fatal(err)
	}

	// 1. Directory entry -> stored with POSIX ModeDir and MS-DOS directory attribute 0x10.
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "dir/",
		Mode: object.ModeDir,
		ID:   blobID,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Non-ASCII UTF-8 regular file -> UTF-8 flag (1<<11), compressible -> DEFLATE, POSIX 0644.
	compressible := bytes.Repeat([]byte("compressible line of text\n"), 20)
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "dir/café.txt",
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: compressible,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Executable file via streaming reader -> flag (1<<3) + data descriptor, POSIX 0755.
	execData := []byte("#!/bin/sh\n" + strings.Repeat("echo ok\n", 15))
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path:   "dir/run.sh",
		Mode:   object.ModeExecutable,
		ID:     blobID,
		Stream: bytes.NewReader(execData),
		Size:   uint64(len(execData)),
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Symlink -> stored uncompressed, POSIX ModeSymlink | 0777.
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "dir/link",
		Mode: object.ModeSymlink,
		ID:   blobID,
		Data: []byte("café.txt"),
	}); err != nil {
		t.Fatal(err)
	}

	// 5. Path > 65535 bytes -> archive.ErrNotRepresentable on a separate encoder.
	var badBuf bytes.Buffer
	badEnc, _ := archive.NewZipEncoder(&badBuf, archive.DefaultZipEncoderOptions())
	_ = badEnc.WriteHeader(ctx, object.ID{}, ts)
	if err := badEnc.WriteEntry(ctx, archive.SequenceEntry{
		Path: strings.Repeat("z", 65536),
		Mode: object.ModeRegular,
		ID:   blobID,
	}); !errors.Is(err, archive.ErrNotRepresentable) {
		t.Fatalf("expected ErrNotRepresentable for >65535-byte zip path, got %v", err)
	}

	if err := enc.Finish(ctx); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	if zr.Comment != commitID.String() {
		t.Fatalf("zip comment=%q, want %q", zr.Comment, commitID)
	}
	if len(zr.File) != 4 {
		t.Fatalf("got %d zip entries, want 4", len(zr.File))
	}

	// Check entry 0: directory (stored, Unix ModeDir + MS-DOS 0x10 bit).
	if zr.File[0].Method != zip.Store || !zr.File[0].Mode().IsDir() || zr.File[0].ExternalAttrs&0x10 == 0 {
		t.Fatalf("dir method=%d mode=%v attrs=0x%x creator=0x%x", zr.File[0].Method, zr.File[0].Mode(), zr.File[0].ExternalAttrs, zr.File[0].CreatorVersion)
	}
	// Check entry 1: UTF-8 regular file, DEFLATE, mode 0644, explicit +02:00 DOS time, 0x5455 extra field.
	if zr.File[1].Flags&(1<<11) == 0 {
		t.Fatalf("expected UTF-8 flag on non-ASCII name, flags=0x%x", zr.File[1].Flags)
	}
	if zr.File[1].Method != zip.Deflate {
		t.Fatalf("expected DEFLATE for compressible file, got %d", zr.File[1].Method)
	}
	if zr.File[1].Mode() != 0o644 {
		t.Fatalf("regular file mode=%v, want 0644", zr.File[1].Mode())
	}
	wantLoc := time.FixedZone("", 120*60)
	wantT := time.Unix(ts, 0).In(wantLoc)
	wantDOSDate := uint16(wantT.Day() + int(wantT.Month())<<5 + (wantT.Year()-1980)<<9)
	wantDOSTime := uint16(wantT.Second()/2 + wantT.Minute()<<5 + wantT.Hour()<<11)
	if zr.File[1].ModifiedDate != wantDOSDate || zr.File[1].ModifiedTime != wantDOSTime {
		t.Fatalf("DOS timestamp = (date=0x%x time=0x%x), want (0x%x, 0x%x)", zr.File[1].ModifiedDate, zr.File[1].ModifiedTime, wantDOSDate, wantDOSTime)
	}
	checkExtendedMTime0x5455(t, zr.File[1].Extra, uint32(ts))

	// Check entry 2: streaming executable (data-descriptor flag, mode 0755).
	if zr.File[2].Flags&(1<<3) == 0 {
		t.Fatalf("expected streaming data-descriptor flag on streamed entry")
	}
	if zr.File[2].Mode() != 0o755 {
		t.Fatalf("executable mode=%v, want 0755", zr.File[2].Mode())
	}
	rc2, err := zr.File[2].Open()
	if err != nil {
		t.Fatal(err)
	}
	gotExec, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if !bytes.Equal(gotExec, execData) {
		t.Fatalf("streamed executable payload mismatch")
	}

	// Check entry 3: symlink (stored uncompressed, ModeSymlink | 0777).
	if zr.File[3].Method != zip.Store || zr.File[3].Mode() != (fs.ModeSymlink|0o777) {
		t.Fatalf("symlink method=%d mode=%v", zr.File[3].Method, zr.File[3].Mode())
	}

	// Check invalid UTF-8 name clears UTF-8 flag and out-of-range DOS years (>2107) clamp cleanly.
	var edgeBuf bytes.Buffer
	edgeEnc, err := archive.NewZipEncoder(&edgeBuf, archive.DefaultZipEncoderOptions())
	if err != nil {
		t.Fatal(err)
	}
	farFuture := int64(5_000_000_000) // year 2128 > 2107
	if err := edgeEnc.WriteHeader(ctx, object.ID{}, farFuture); err != nil {
		t.Fatal(err)
	}
	if err := edgeEnc.WriteEntry(ctx, archive.SequenceEntry{
		Path: string([]byte{'b', 'a', 'd', 0xff, '.', 't', 'x', 't'}),
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: []byte("raw"),
		Size: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if err := edgeEnc.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	zrEdge, err := zip.NewReader(bytes.NewReader(edgeBuf.Bytes()), int64(edgeBuf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader(edge): %v", err)
	}
	if zrEdge.File[0].Flags&(1<<11) != 0 {
		t.Fatalf("expected invalid UTF-8 name to clear UTF-8 flag, flags=0x%x", zrEdge.File[0].Flags)
	}
	checkExtendedMTime0x5455(t, zrEdge.File[0].Extra, uint32(farFuture))
	if zrEdge.File[0].ModifiedDate != (((2107 - 1980) << 9) | (12 << 5) | 31) {
		t.Fatalf("expected 2107-12-31 clamped DOS date, got 0x%x", zrEdge.File[0].ModifiedDate)
	}

	// Check LengthMismatchError on buffered and streaming size mismatch, and ErrStorageFailure on write failure.
	var mismatchBuf bytes.Buffer
	mmEnc, _ := archive.NewZipEncoder(&mismatchBuf, archive.DefaultZipEncoderOptions())
	if err := mmEnc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "short.bin",
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: []byte("ab"),
		Size: 5,
	}); !errors.Is(err, object.ErrLengthMismatch) {
		t.Fatalf("buffered mismatch err = %v, want ErrLengthMismatch", err)
	}
	mmStreamEnc, _ := archive.NewZipEncoder(&mismatchBuf, archive.DefaultZipEncoderOptions())
	if err := mmStreamEnc.WriteEntry(ctx, archive.SequenceEntry{
		Path:   "short-stream.bin",
		Mode:   object.ModeRegular,
		ID:     blobID,
		Stream: bytes.NewReader([]byte("ab")),
		Size:   5,
	}); !errors.Is(err, object.ErrLengthMismatch) {
		t.Fatalf("streaming mismatch err = %v, want ErrLengthMismatch", err)
	}
	failEnc, _ := archive.NewZipEncoder(failingWriter{err: io.ErrClosedPipe}, archive.DefaultZipEncoderOptions())
	if err := failEnc.Finish(ctx); !errors.Is(err, archive.ErrStorageFailure) {
		t.Fatalf("failing writer Finish err = %v, want ErrStorageFailure", err)
	}

	// Pure ASCII names with '~' or '\' must NOT set the UTF-8 flag; directories without trailing '/'
	// get '/' normalized cleanly; WriteHeader(..., 0) preserves epoch 0 over non-zero entry.MTime.
	var asciiBuf bytes.Buffer
	asciiEnc, err := archive.NewZipEncoder(&asciiBuf, archive.DefaultZipEncoderOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := asciiEnc.WriteHeader(ctx, object.ID{}, 0); err != nil {
		t.Fatal(err)
	}
	for _, ent := range []archive.SequenceEntry{
		{Path: "noslashdir", Mode: object.ModeDir, ID: blobID, MTime: 1700000000},
		{Path: "backup~1.txt", Mode: object.ModeRegular, ID: blobID, MTime: 1700000000, Data: []byte("tilde"), Size: 5},
		{Path: `sub\name.txt`, Mode: object.ModeRegular, ID: blobID, MTime: 1700000000, Data: []byte("bs"), Size: 2},
	} {
		if err := asciiEnc.WriteEntry(ctx, ent); err != nil {
			t.Fatalf("WriteEntry(%q): %v", ent.Path, err)
		}
	}
	if err := asciiEnc.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	zrASCII, err := zip.NewReader(bytes.NewReader(asciiBuf.Bytes()), int64(asciiBuf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader(ascii): %v", err)
	}
	if zrASCII.File[0].Name != "noslashdir/" || !zrASCII.File[0].Mode().IsDir() || zrASCII.File[0].Flags&(1<<3) != 0 {
		t.Fatalf("dir without trailing slash not normalized cleanly: %+v", zrASCII.File[0].FileHeader)
	}
	for _, idx := range []int{1, 2} {
		if zrASCII.File[idx].Flags&(1<<11) != 0 {
			t.Fatalf("pure ASCII path %q unexpectedly set UTF-8 flag (0x%x)", zrASCII.File[idx].Name, zrASCII.File[idx].Flags)
		}
		checkExtendedMTime0x5455(t, zrASCII.File[idx].Extra, 0)
	}

	// Non-directory entry ending with '/' fails cleanly with ErrNotRepresentable before writing bytes.
	var slashBuf bytes.Buffer
	slashEnc, _ := archive.NewZipEncoder(&slashBuf, archive.DefaultZipEncoderOptions())
	if err := slashEnc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "file-with-slash/",
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: []byte("abc"),
		Size: 3,
	}); !errors.Is(err, archive.ErrNotRepresentable) || slashBuf.Len() != 0 {
		t.Fatalf("regular trailing-slash zip entry = (%v, len=%d), want ErrNotRepresentable with 0 bytes", err, slashBuf.Len())
	}

	// Zero-size streaming entries still read entry.Stream to catch extra bytes and read errors.
	var zeroStreamBuf bytes.Buffer
	zsEnc1, _ := archive.NewZipEncoder(&zeroStreamBuf, archive.DefaultZipEncoderOptions())
	if err := zsEnc1.WriteEntry(ctx, archive.SequenceEntry{
		Path:   "claimed-empty.bin",
		Mode:   object.ModeRegular,
		ID:     blobID,
		Stream: bytes.NewReader([]byte("x")),
		Size:   0,
	}); !errors.Is(err, object.ErrLengthMismatch) {
		t.Fatalf("zero-size stream with extra byte err = %v, want ErrLengthMismatch", err)
	}
	boom := errors.New("stream read boom")
	zsEnc2, _ := archive.NewZipEncoder(&zeroStreamBuf, archive.DefaultZipEncoderOptions())
	if err := zsEnc2.WriteEntry(ctx, archive.SequenceEntry{
		Path:   "failing-empty.bin",
		Mode:   object.ModeRegular,
		ID:     blobID,
		Stream: errReader{err: boom},
		Size:   0,
	}); !errors.Is(err, boom) {
		t.Fatalf("zero-size stream with read error err = %v, want %v", err, boom)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func checkExtendedMTime0x5455(t *testing.T, extra []byte, wantLow32 uint32) {
	t.Helper()
	if len(extra) < 9 {
		t.Fatalf("short extra field (%d bytes)", len(extra))
	}
	magic := binary.LittleEndian.Uint16(extra[0:2])
	sz := binary.LittleEndian.Uint16(extra[2:4])
	flags := extra[4]
	gotTS := binary.LittleEndian.Uint32(extra[5:9])
	if magic != 0x5455 || sz != 5 || flags != 1 || gotTS != wantLow32 {
		t.Fatalf("0x5455 extra mismatch: magic=0x%x sz=%d flags=%d ts=%d (want %d)", magic, sz, flags, gotTS, wantLow32)
	}
}

func TestZipEncoderRoundTripProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-archive-zip-headers", "REQ-archive-zip-streaming", "REQ-archive-compression")

	rapid.Check(t, func(rt *rapid.T) {
		level := rapid.SampledFrom([]int{-1, 0, 1, 9}).Draw(rt, "level")
		streamMode := rapid.Bool().Draw(rt, "stream")
		data := rapid.SliceOfN(rapid.Byte(), 0, 4096).Draw(rt, "data")
		blobID := hashBlobID(object.SHA1, data)

		var out bytes.Buffer
		enc, err := archive.NewZipEncoder(&out, archive.ZipEncoderOptions{CompressionLevel: level})
		if err != nil {
			rt.Fatal(err)
		}
		ctx := context.Background()
		if err := enc.WriteHeader(ctx, object.ID{}, 1700000000); err != nil {
			rt.Fatal(err)
		}
		ent := archive.SequenceEntry{
			Path: "payload.dat",
			Mode: object.ModeRegular,
			ID:   blobID,
			Size: uint64(len(data)),
		}
		if streamMode {
			ent.Stream = bytes.NewReader(data)
		} else {
			ent.Data = data
		}
		if err := enc.WriteEntry(ctx, ent); err != nil {
			rt.Fatal(err)
		}
		if err := enc.Finish(ctx); err != nil {
			rt.Fatal(err)
		}

		zr, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
		if err != nil {
			rt.Fatalf("zip.NewReader: %v", err)
		}
		if zr.Comment != "" {
			rt.Fatalf("tree-only zip should have empty comment, got %q", zr.Comment)
		}
		rc, err := zr.File[0].Open()
		if err != nil {
			rt.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			rt.Fatal(err)
		}
		if !bytes.Equal(got, data) {
			rt.Fatalf("round-trip payload mismatch")
		}
	})

	// Direct WriteEntry without prior WriteHeader initializes a valid DOS date (1980-01-01 rather than 0).
	var directBuf bytes.Buffer
	directEnc, err := archive.NewZipEncoder(&directBuf, archive.ZipEncoderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := directEnc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "direct.txt",
		Mode: object.ModeRegular,
		ID:   hashBlobID(object.SHA1, []byte("hi")),
		Data: []byte("hi"),
		Size: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := directEnc.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	zrDirect, err := zip.NewReader(bytes.NewReader(directBuf.Bytes()), int64(directBuf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if zrDirect.File[0].ModifiedDate == 0 {
		t.Fatalf("expected non-zero valid DOS ModifiedDate when WriteHeader is omitted")
	}
}

func TestZipEncoderNilAndZeroValueGuards(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-archive-sequence-encoder", "REQ-archive-native-inputs")

	ctx := context.Background()
	var nilEnc *archive.ZipEncoder
	if nilEnc.BytesWritten() != 0 {
		t.Fatalf("nil ZipEncoder BytesWritten = %d, want 0", nilEnc.BytesWritten())
	}
	if err := nilEnc.WriteHeader(ctx, object.ID{}, 0); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("nil ZipEncoder WriteHeader err = %v, want ErrInvalidOptions", err)
	}
	if err := nilEnc.WriteEntry(ctx, archive.SequenceEntry{Path: "a", Mode: object.ModeRegular}); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("nil ZipEncoder WriteEntry err = %v, want ErrInvalidOptions", err)
	}
	if err := nilEnc.Finish(ctx); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("nil ZipEncoder Finish err = %v, want ErrInvalidOptions", err)
	}

	var zeroEnc archive.ZipEncoder
	if zeroEnc.BytesWritten() != 0 {
		t.Fatalf("zero ZipEncoder BytesWritten = %d, want 0", zeroEnc.BytesWritten())
	}
	if err := zeroEnc.WriteHeader(ctx, object.ID{}, 0); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("zero ZipEncoder WriteHeader err = %v, want ErrInvalidOptions", err)
	}
	if err := zeroEnc.WriteEntry(ctx, archive.SequenceEntry{Path: "a", Mode: object.ModeRegular}); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("zero ZipEncoder WriteEntry err = %v, want ErrInvalidOptions", err)
	}
	if err := zeroEnc.Finish(ctx); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("zero ZipEncoder Finish err = %v, want ErrInvalidOptions", err)
	}

	objs := newMemObjectStore(object.SHA1)
	tr := mustBuildTree(t, objs, []treeFileSpec{{path: "a.txt", mode: object.ModeRegular, data: []byte("hi\n")}})
	seqOpts := archive.DefaultGenerateSequenceOptions()
	seqOpts.SequenceFormat = archive.SequenceFormatZip
	seqOpts.Objects = objs
	seqOpts.Tree = tr
	seqOpts.Timestamp = opt.Of(int64(1700000000))
	if _, err := archive.GenerateSequence(ctx, nilEnc, seqOpts); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("GenerateSequence(nil ZipEncoder) err = %v, want ErrInvalidOptions", err)
	}
}
