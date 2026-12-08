package archive_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTarEncoderUstarPAXModesAndPadding(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-sequence-encoder",
		"REQ-archive-properties",
		"REQ-archive-tar-mode",
		"REQ-archive-tar-header",
		"REQ-archive-tar-path",
		"REQ-archive-tar-pax",
		"REQ-archive-tar-global",
		"REQ-archive-tar-padding",
	)

	ctx := context.Background()
	if _, err := archive.NewTarEncoder(nil, archive.DefaultTarEncoderOptions()); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for nil writer, got %v", err)
	}
	if _, err := archive.NewTarEncoder(&bytes.Buffer{}, archive.TarEncoderOptions{Umask: 0o1000}); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for out-of-range umask, got %v", err)
	}

	commitID := hashBlobID(object.SHA1, []byte("fake-commit"))
	blobID := hashBlobID(object.SHA1, []byte("hello"))
	fakeAdded0, err := archive.SyntheticAddedEntryID(object.SHA1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fakeAdded0.String() != "0000000000000001000000000000000000000000" {
		t.Fatalf("unexpected SyntheticAddedEntryID(0): %s", fakeAdded0)
	}
	if _, err := archive.SyntheticAddedEntryID(object.SHA1, -1); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("SyntheticAddedEntryID(-1) = %v, want ErrInvalidOptions", err)
	}

	// Extended mtime (> 077777777777) triggers PAX global mtime + clamped ustar mtime.
	const extTime = int64(0o77777777777) + 42

	var buf bytes.Buffer
	enc, err := archive.NewTarEncoder(&buf, archive.DefaultTarEncoderOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := enc.WriteHeader(ctx, commitID, extTime); err != nil {
		t.Fatalf("WriteHeader: %v", err)
	}

	// 1. Splittable path > 100 bytes (prefix <= 155 + '/' + name <= 100 -> ustar split without PAX path).
	splittablePrefix := strings.Repeat("a", 80) + "/" + strings.Repeat("b", 50)
	splittablePath := splittablePrefix + "/" + strings.Repeat("c", 60) + ".txt"
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: splittablePath,
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: []byte("regular-content"),
	}); err != nil {
		t.Fatalf("WriteEntry(splittable): %v", err)
	}

	// 2. Unsplittable single segment > 100 bytes -> `<oid>.paxheader` + `<oid>.data`.
	longSingle := strings.Repeat("x", 130) + ".bin"
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path:   longSingle,
		Mode:   object.ModeExecutable,
		ID:     fakeAdded0,
		Stream: bytes.NewReader([]byte("#!/bin/sh\necho hi\n")),
		Size:   18,
	}); err != nil {
		t.Fatalf("WriteEntry(longSingle): %v", err)
	}

	// 3. Symlink with target > 100 bytes -> PAX `linkpath`, mode 0777 unmasked by umask!
	longTarget := strings.Repeat("../target/", 12) + "leaf"
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "sym-link",
		Mode: object.ModeSymlink,
		ID:   blobID,
		Data: []byte(longTarget),
	}); err != nil {
		t.Fatalf("WriteEntry(symlink): %v", err)
	}

	// 4. Directory / gitlink -> type '5', mode 0775 under default 0002 mask.
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "submod/",
		Mode: object.ModeGitlink,
		ID:   commitID,
	}); err != nil {
		t.Fatalf("WriteEntry(gitlink): %v", err)
	}

	// 5. Duplicate entry name allowed at the SequenceEncoder layer (`REQ-archive-sequence-encoder`).
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "dup.txt",
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: []byte("first"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "dup.txt",
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: []byte("second"),
	}); err != nil {
		t.Fatal(err)
	}

	if err := enc.Finish(ctx); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	rawTar := buf.Bytes()
	if int64(len(rawTar)) != enc.BytesWritten() {
		t.Fatalf("BytesWritten=%d != len=%d", enc.BytesWritten(), len(rawTar))
	}
	if len(rawTar)%10240 != 0 {
		t.Fatalf("tar output (%d bytes) is not padded to 10240-byte record", len(rawTar))
	}
	// Last 1024 bytes must be all NULs (at least two 512-byte end blocks).
	for i := len(rawTar) - 1024; i < len(rawTar); i++ {
		if rawTar[i] != 0 {
			t.Fatalf("non-zero byte at trailer offset %d", i)
		}
	}

	// Read back via standard library `archive/tar` to verify ustar/PAX interoperability!
	tr := tar.NewReader(bytes.NewReader(rawTar))
	var names []string
	var modes []int64
	var linkTargets []string
	for {
		hdr, rErr := tr.Next()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			t.Fatalf("tar.Reader.Next: %v", rErr)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			if hdr.PAXRecords["comment"] != commitID.String() || hdr.PAXRecords["mtime"] == "" {
				t.Fatalf("unexpected global PAX records: %+v", hdr.PAXRecords)
			}
			continue
		}
		names = append(names, hdr.Name)
		modes = append(modes, hdr.Mode&0o777)
		linkTargets = append(linkTargets, hdr.Linkname)
	}

	wantNames := []string{splittablePath, longSingle, "sym-link", "submod/", "dup.txt", "dup.txt"}
	if len(names) != len(wantNames) {
		t.Fatalf("got names %v, want %v", names, wantNames)
	}
	for i := range wantNames {
		if names[i] != wantNames[i] {
			t.Fatalf("entry[%d] name=%q, want %q", i, names[i], wantNames[i])
		}
	}
	// Verify permissions: 0664 regular, 0775 executable, 0777 symlink (unmasked!), 0775 gitlink.
	wantModes := []int64{0o664, 0o775, 0o777, 0o775, 0o664, 0o664}
	for i := range wantModes {
		if modes[i] != wantModes[i] {
			t.Fatalf("entry[%d] mode=0%o, want 0%o", i, modes[i], wantModes[i])
		}
	}
	if linkTargets[2] != longTarget {
		t.Fatalf("symlink target=%q, want %q", linkTargets[2], longTarget)
	}
}

func TestTarEncoderExtraBlockWhenTailUnderTwoRecords(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-archive-tar-padding", "REQ-archive-output-error")

	ctx := context.Background()
	blobID := hashBlobID(object.SHA1, []byte("x"))

	// 19 records * 512 bytes = 9728 bytes (512 bytes left in 10240-byte block, < 1024!).
	// Entry = 1 header record (512) + 18 payload records (9216) = 19 records!
	var buf bytes.Buffer
	enc, err := archive.NewTarEncoder(&buf, archive.TarEncoderOptions{Umask: 0})
	if err != nil {
		t.Fatal(err)
	}
	if err := enc.WriteHeader(ctx, object.ID{}, 1700000000); err != nil {
		t.Fatal(err)
	}
	if err := enc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "exact18blocks.bin",
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: make([]byte, 18*512),
	}); err != nil {
		t.Fatal(err)
	}
	if err := enc.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	// Because only 512 bytes remained in the first 10,240-byte block (< 2*512),
	// Git flushes a second 10,240-byte zero block -> total 20,480 bytes!
	if buf.Len() != 2*10240 {
		t.Fatalf("expected 20480 bytes when tail < 1024, got %d", buf.Len())
	}

	// Verify destination write failure maps to archive.ErrStorageFailure.
	failEnc, err := archive.NewTarEncoder(failingWriter{err: io.ErrClosedPipe}, archive.DefaultTarEncoderOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := failEnc.Finish(ctx); !errors.Is(err, archive.ErrStorageFailure) {
		t.Fatalf("expected archive.ErrStorageFailure on write failure, got %v", err)
	}

	// Buffered length mismatch fails before emitting any header bytes.
	var mmBuf bytes.Buffer
	mmEnc, _ := archive.NewTarEncoder(&mmBuf, archive.DefaultTarEncoderOptions())
	if err := mmEnc.WriteEntry(ctx, archive.SequenceEntry{
		Path: "short.bin",
		Mode: object.ModeRegular,
		ID:   blobID,
		Data: []byte("ab"),
		Size: 10,
	}); !errors.Is(err, object.ErrLengthMismatch) || mmBuf.Len() != 0 || mmEnc.BytesWritten() != 0 {
		t.Fatalf("buffered tar mismatch = (%v, buf=%d, written=%d), want ErrLengthMismatch with 0 bytes", err, mmBuf.Len(), mmEnc.BytesWritten())
	}

	// Zero-size streaming entries still read entry.Stream to catch extra bytes and read errors.
	var zsBuf bytes.Buffer
	zsEnc1, _ := archive.NewTarEncoder(&zsBuf, archive.DefaultTarEncoderOptions())
	if err := zsEnc1.WriteEntry(ctx, archive.SequenceEntry{
		Path:   "claimed-empty.bin",
		Mode:   object.ModeRegular,
		ID:     blobID,
		Stream: bytes.NewReader([]byte("x")),
		Size:   0,
	}); !errors.Is(err, object.ErrLengthMismatch) {
		t.Fatalf("tar zero-size stream with extra byte err = %v, want ErrLengthMismatch", err)
	}
	boom := errors.New("tar stream read boom")
	zsEnc2, _ := archive.NewTarEncoder(&zsBuf, archive.DefaultTarEncoderOptions())
	if err := zsEnc2.WriteEntry(ctx, archive.SequenceEntry{
		Path:   "failing-empty.bin",
		Mode:   object.ModeRegular,
		ID:     blobID,
		Stream: errReader{err: boom},
		Size:   0,
	}); !errors.Is(err, boom) {
		t.Fatalf("tar zero-size stream read err = %v, want %v", err, boom)
	}

	// WriteHeader(..., 0) preserves epoch 0 even when entry.MTime != 0.
	var epoch0Buf bytes.Buffer
	epoch0Enc, _ := archive.NewTarEncoder(&epoch0Buf, archive.DefaultTarEncoderOptions())
	if err := epoch0Enc.WriteHeader(ctx, object.ID{}, 0); err != nil {
		t.Fatal(err)
	}
	if err := epoch0Enc.WriteEntry(ctx, archive.SequenceEntry{
		Path:  "epoch0.txt",
		Mode:  object.ModeRegular,
		ID:    blobID,
		MTime: 1700000000,
		Data:  []byte("z"),
		Size:  1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := epoch0Enc.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	tr0 := tar.NewReader(bytes.NewReader(epoch0Buf.Bytes()))
	hdr0, err := tr0.Next()
	if err != nil || hdr0.ModTime.Unix() != 0 {
		t.Fatalf("WriteHeader(..., 0) entry ModTime = (%v, %v), want unix 0", hdr0, err)
	}

	// Omitted WriteHeader with entry.MTime > ustarMaxMtime emits a per-entry PAX mtime record.
	const extEntryTime = int64(0o77777777777) + 99
	var extEntryBuf bytes.Buffer
	extEntryEnc, _ := archive.NewTarEncoder(&extEntryBuf, archive.DefaultTarEncoderOptions())
	if err := extEntryEnc.WriteEntry(ctx, archive.SequenceEntry{
		Path:  "future.txt",
		Mode:  object.ModeRegular,
		ID:    blobID,
		MTime: extEntryTime,
		Data:  []byte("f"),
		Size:  1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := extEntryEnc.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	trExt := tar.NewReader(bytes.NewReader(extEntryBuf.Bytes()))
	hdrExt, err := trExt.Next()
	if err != nil || hdrExt.ModTime.Unix() != extEntryTime {
		t.Fatalf("omitted-header extended entry.MTime = (%v, %v), want unix %d", hdrExt, err, extEntryTime)
	}
}

func TestTarEncoderPAXRoundTripProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-archive-tar-path", "REQ-archive-tar-pax", "REQ-archive-tar-padding")

	rapid.Check(t, func(rt *rapid.T) {
		segCount := rapid.IntRange(1, 5).Draw(rt, "segCount")
		segs := make([]string, segCount)
		for i := range segCount {
			n := rapid.IntRange(1, 90).Draw(rt, "segLen")
			segs[i] = strings.Repeat(string(rune('a'+(i%26))), n)
		}
		path := strings.Join(segs, "/")
		payloadLen := rapid.IntRange(0, 6000).Draw(rt, "payloadLen")
		payload := bytes.Repeat([]byte{0x5a}, payloadLen)
		umask := rapid.IntRange(0, 0o077).Draw(rt, "umask")

		blobID := hashBlobID(object.SHA1, payload)
		var out bytes.Buffer
		enc, err := archive.NewTarEncoder(&out, archive.TarEncoderOptions{Umask: umask})
		if err != nil {
			rt.Fatal(err)
		}
		ctx := context.Background()
		if err := enc.WriteHeader(ctx, object.ID{}, 1700000123); err != nil {
			rt.Fatal(err)
		}
		if err := enc.WriteEntry(ctx, archive.SequenceEntry{
			Path: path,
			Mode: object.ModeRegular,
			ID:   blobID,
			Data: payload,
		}); err != nil {
			rt.Fatal(err)
		}
		if err := enc.Finish(ctx); err != nil {
			rt.Fatal(err)
		}
		if out.Len()%10240 != 0 {
			rt.Fatalf("unaligned tar size %d", out.Len())
		}
		rd := tar.NewReader(bytes.NewReader(out.Bytes()))
		hdr, err := rd.Next()
		if err != nil {
			rt.Fatalf("tar.Next: %v", err)
		}
		if hdr.Name != path {
			rt.Fatalf("path=%q, want %q", hdr.Name, path)
		}
		gotBody, err := io.ReadAll(rd)
		if err != nil {
			rt.Fatal(err)
		}
		if !bytes.Equal(gotBody, payload) {
			rt.Fatalf("payload mismatch (%d != %d)", len(gotBody), len(payload))
		}
	})
}

func TestTarEncoderNilAndZeroValueGuards(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-archive-sequence-encoder", "REQ-archive-native-inputs")

	ctx := context.Background()
	var nilEnc *archive.TarEncoder
	if nilEnc.BytesWritten() != 0 {
		t.Fatalf("nil TarEncoder BytesWritten = %d, want 0", nilEnc.BytesWritten())
	}
	if err := nilEnc.WriteHeader(ctx, object.ID{}, 0); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("nil TarEncoder WriteHeader err = %v, want ErrInvalidOptions", err)
	}
	if err := nilEnc.WriteEntry(ctx, archive.SequenceEntry{Path: "a", Mode: object.ModeRegular}); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("nil TarEncoder WriteEntry err = %v, want ErrInvalidOptions", err)
	}
	if err := nilEnc.Finish(ctx); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("nil TarEncoder Finish err = %v, want ErrInvalidOptions", err)
	}

	var zeroEnc archive.TarEncoder
	if zeroEnc.BytesWritten() != 0 {
		t.Fatalf("zero TarEncoder BytesWritten = %d, want 0", zeroEnc.BytesWritten())
	}
	if err := zeroEnc.WriteHeader(ctx, object.ID{}, 0); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("zero TarEncoder WriteHeader err = %v, want ErrInvalidOptions", err)
	}
	if err := zeroEnc.WriteEntry(ctx, archive.SequenceEntry{Path: "a", Mode: object.ModeRegular}); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("zero TarEncoder WriteEntry err = %v, want ErrInvalidOptions", err)
	}
	if err := zeroEnc.Finish(ctx); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("zero TarEncoder Finish err = %v, want ErrInvalidOptions", err)
	}

	objs := newMemObjectStore(object.SHA1)
	tr := mustBuildTree(t, objs, []treeFileSpec{{path: "a.txt", mode: object.ModeRegular, data: []byte("hi\n")}})
	seqOpts := archive.DefaultGenerateSequenceOptions()
	seqOpts.Objects = objs
	seqOpts.Tree = tr
	seqOpts.Timestamp = opt.Of(int64(1700000000))
	if _, err := archive.GenerateSequence(ctx, nilEnc, seqOpts); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("GenerateSequence(nil TarEncoder) err = %v, want ErrInvalidOptions", err)
	}
}

type failingWriter struct {
	limit int
	wrote int
	err   error
}

func (w failingWriter) Write(p []byte) (int, error) {
	return 0, w.err
}
