package fastimport_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseIdentityAndDateModes(t *testing.T) {
	stipulate.Covers(t,
		"REQ-fast-import-identity",
		"REQ-fast-import-precedence",
	)
	id, err := fastimport.ParseIdentity("Alice Dev <alice@example.com> 1700000000 +0200", fastimport.DateRaw, nil, nil)
	if err != nil {
		t.Fatalf("ParseIdentity raw failed: %v", err)
	}
	if id.Name != "Alice Dev" || id.Email != "alice@example.com" || id.When.Seconds != 1700000000 || id.When.OffsetMinutes != 120 {
		t.Fatalf("unexpected parsed identity: %+v", id)
	}

	// Omitted name (`<email> <sec> <tz>`) is valid in fast-import.
	noName, err := fastimport.ParseIdentity("<anon@example.com> 12345 -0530", fastimport.DateRaw, nil, nil)
	if err != nil || noName.Name != "" || noName.Email != "anon@example.com" || noName.When.OffsetMinutes != -330 {
		t.Fatalf("omitted-name identity failed: %+v, %v", noName, err)
	}

	// Strict raw rejects > +1400, whereas raw-permissive admits +1500.
	if _, err := fastimport.ParseIdentity("A <a@b> 100 +1500", fastimport.DateRaw, nil, nil); !errors.Is(err, fastimport.ErrInvalidImportStream) {
		t.Fatalf("expected strict raw date +1500 failure, got %v", err)
	}
	permID, err := fastimport.ParseIdentity("A <a@b> 100 +1500", fastimport.DateRawPermissive, nil, nil)
	if err != nil || permID.When.OffsetMinutes != 900 {
		t.Fatalf("expected raw-permissive +1500 success, got %+v, %v", permID, err)
	}

	// RFC2822 mode.
	rfcID, err := fastimport.ParseIdentity("Bob <bob@example.com> Mon, 02 Jan 2006 15:04:05 -0700", fastimport.DateRFC2822, nil, nil)
	if err != nil || rfcID.When.OffsetMinutes != -420 {
		t.Fatalf("RFC2822 parse failed: %+v, %v", rfcID, err)
	}

	// Now mode uses supplied clock and rejects nil clock.
	if _, err := fastimport.ParseIdentity("Bob <bob@example.com> now", fastimport.DateNow, nil, nil); !errors.Is(err, fastimport.ErrInvalidImportStream) {
		t.Fatalf("expected nil-clock failure for DateNow, got %v", err)
	}
	fixed := time.Unix(1712345678, 0).In(time.FixedZone("EEST", 3*3600))
	nowID, err := fastimport.ParseIdentity("Bob <bob@example.com> now", fastimport.DateNow, object.ClockFunc(func() time.Time { return fixed }), nil)
	if err != nil || nowID.When.Seconds != 1712345678 || nowID.When.OffsetMinutes != 180 {
		t.Fatalf("DateNow parse failed: %+v, %v", nowID, err)
	}

	// Nil DateParserFunc guard.
	var nilDP fastimport.DateParserFunc
	if _, _, err := nilDP.ParseDate("100 +0000", fastimport.DateRawPermissive); !errors.Is(err, fastimport.ErrInvalidImportStream) {
		t.Fatalf("expected nil DateParserFunc error, got %v", err)
	}
}

func TestMarksAndPathsProperty(t *testing.T) {
	stipulate.Covers(t,
		"REQ-fast-import-marks",
		"REQ-fast-import-marks-files",
		"REQ-fast-import-paths",
	)
	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(0, 20).Draw(rt, "count")
		expected := make(map[uint64]object.ID, count)
		for range count {
			mark := rapid.Uint64Range(1, 100000).Draw(rt, "mark")
			var raw [object.SHA1RawSize]byte
			nonZero := false
			for i := range raw {
				raw[i] = rapid.Byte().Draw(rt, "b")
				if raw[i] != 0 {
					nonZero = true
				}
			}
			if !nonZero {
				raw[0] = 1
			}
			id, err := object.IDFromRawBytes(object.SHA1, raw[:])
			if err != nil {
				rt.Fatal(err)
			}
			expected[mark] = id
		}
		encoded := fastimport.FormatMarks(expected)
		decoded, err := fastimport.ParseMarks(object.SHA1, encoded)
		if err != nil {
			rt.Fatalf("ParseMarks failed: %v", err)
		}
		if len(decoded) != len(expected) {
			rt.Fatalf("decoded marks count %d != %d", len(decoded), len(expected))
		}
		for k, want := range expected {
			if decoded[k] != want {
				rt.Fatalf("mark :%d = %s, want %s", k, decoded[k], want)
			}
		}
	})

	// Canonical path round-trip property for export & EOL parser.
	rapid.Check(t, func(rt *rapid.T) {
		segs := rapid.SliceOfN(rapid.StringMatching(`[a-zA-Z0-9_ \t"\\-]{1,12}`), 1, 4).Draw(rt, "segs")
		for i, s := range segs {
			if s == "." || s == ".." {
				segs[i] = "file"
			}
		}
		p := strings.Join(segs, "/")
		formatted := fastimport.FormatExportPath(p)
		parsed, err := fastimport.ParseEOLPath(formatted, false)
		if err != nil {
			rt.Fatalf("ParseEOLPath(%q) from %q failed: %v", formatted, p, err)
		}
		if parsed != p {
			rt.Fatalf("parsed path %q != original %q", parsed, p)
		}
		srcLine := formatted + " dst/file.txt"
		srcDecoded, rem, err := fastimport.ParseSpacePath(srcLine)
		if err != nil || srcDecoded != p || rem != "dst/file.txt" {
			rt.Fatalf("ParseSpacePath(%q) = (%q, %q, %v)", srcLine, srcDecoded, rem, err)
		}
	})
}

func TestStreamReaderAndWriterCodecSeam(t *testing.T) {
	stipulate.Covers(t,
		"REQ-fast-import-codec-seam",
		"REQ-fast-import-framing",
		"REQ-fast-import-data",
	)
	ctx := context.Background()
	var buf bytes.Buffer
	sw, err := fastimport.NewStreamWriter(&buf, fastimport.DefaultStreamBounds())
	if err != nil {
		t.Fatal(err)
	}
	if err := sw.WriteFeature("done"); err != nil {
		t.Fatal(err)
	}
	if err := sw.WriteBlob(1, "", []byte("hello\nworld")); err != nil {
		t.Fatal(err)
	}
	if err := sw.WriteDone(); err != nil {
		t.Fatal(err)
	}

	// Verify standalone StreamReader parses both counted and delimited `<<EOF` data records and comments.
	raw := "# leading comment\n" +
		"feature done\n" +
		"blob\n" +
		"mark :1\n" +
		"data <<DELIM\n" +
		"line1\n" +
		"line2\n" +
		"DELIM\n" +
		"\n" +
		"done\n"
	sr, err := fastimport.NewStreamReader(strings.NewReader(raw), fastimport.DefaultStreamBounds())
	if err != nil {
		t.Fatal(err)
	}
	l1, eof, err := sr.ReadLine(ctx, "")
	if err != nil || eof || l1.Text != "feature done" {
		t.Fatalf("unexpected first line: %+v, eof=%v, err=%v", l1, eof, err)
	}
	l2, _, err := sr.ReadLine(ctx, "")
	if err != nil || l2.Text != "blob" {
		t.Fatalf("unexpected second line: %+v, err=%v", l2, err)
	}
	l3, _, err := sr.ReadLine(ctx, "blob")
	if err != nil || l3.Text != "mark :1" {
		t.Fatalf("unexpected mark line: %+v, err=%v", l3, err)
	}
	l4, _, err := sr.ReadLine(ctx, "blob")
	if err != nil {
		t.Fatal(err)
	}
	data, err := sr.ReadDataFromHeader(ctx, l4)
	if err != nil || string(data) != "line1\nline2\n" {
		t.Fatalf("delimited data = %q, err=%v", string(data), err)
	}
	// Blank separator after data is permitted!
	l5, eof, err := sr.ReadLine(ctx, "")
	if err != nil || eof || l5.Text != "done" {
		t.Fatalf("expected done after blank separator, got %+v, eof=%v, err=%v", l5, eof, err)
	}

	// Multiple blank lines after data must fail on the second blank line.
	srExtraBlank, err := fastimport.NewStreamReader(
		strings.NewReader("blob\nmark :1\ndata <<DELIM\nhi\nDELIM\n\n\ndone\n"),
		fastimport.DefaultStreamBounds(),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = srExtraBlank.ReadLine(ctx, "")
	_, _, _ = srExtraBlank.ReadLine(ctx, "blob")
	hdrLine, _, _ := srExtraBlank.ReadLine(ctx, "blob")
	if _, err := srExtraBlank.ReadDataFromHeader(ctx, hdrLine); err != nil {
		t.Fatalf("ReadDataFromHeader failed: %v", err)
	}
	if _, _, err := srExtraBlank.ReadLine(ctx, ""); !errors.Is(err, fastimport.ErrInvalidImportStream) {
		t.Fatalf("expected extra blank line after data to fail, got %v", err)
	}

	// ReadLineOrBlank surfaces a single blank line without looping across subsequent lines.
	srBlank, err := fastimport.NewStreamReader(
		strings.NewReader("# comment\n\ndone\n"),
		fastimport.DefaultStreamBounds(),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, isBlank, bEOF, err := srBlank.ReadLineOrBlank(ctx, "commit")
	if err != nil || bEOF || !isBlank {
		t.Fatalf("expected ReadLineOrBlank isBlank=true, got isBlank=%v eof=%v err=%v", isBlank, bEOF, err)
	}
	nextLine, nEOF, err := srBlank.ReadLine(ctx, "")
	if err != nil || nEOF || nextLine.Text != "done" {
		t.Fatalf("expected 'done' after ReadLineOrBlank, got %+v eof=%v err=%v", nextLine, nEOF, err)
	}
}

func TestStreamReaderAndStreamWriterNilAndZeroValueGuards(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-fast-import-codec-seam")

	ctx := context.Background()
	for _, sr := range []*fastimport.StreamReader{nil, {}} {
		if sr.Offset() != 0 || sr.TotalBytes() != 0 || sr.CommandCount() != 0 {
			t.Fatalf("expected zero accessors on nil/zero StreamReader, got off=%d bytes=%d cmds=%d",
				sr.Offset(), sr.TotalBytes(), sr.CommandCount())
		}
		sr.AllowBlankLines(true)
		sr.UnreadLine(fastimport.StreamLine{Text: "noop"})
		if err := sr.CountCommand("blob", 0); !errors.Is(err, fastimport.ErrInvalidImportStream) {
			t.Fatalf("CountCommand err = %v, want ErrInvalidImportStream", err)
		}
		if _, _, err := sr.ReadLine(ctx, "cmd"); !errors.Is(err, fastimport.ErrInvalidImportStream) {
			t.Fatalf("ReadLine err = %v, want ErrInvalidImportStream", err)
		}
		if _, _, _, err := sr.ReadLineOrBlank(ctx, "cmd"); !errors.Is(err, fastimport.ErrInvalidImportStream) {
			t.Fatalf("ReadLineOrBlank err = %v, want ErrInvalidImportStream", err)
		}
		if err := sr.SkipOptionalLF("cmd"); !errors.Is(err, fastimport.ErrInvalidImportStream) {
			t.Fatalf("SkipOptionalLF err = %v, want ErrInvalidImportStream", err)
		}
		if _, err := sr.ReadDataFromHeader(ctx, fastimport.StreamLine{Text: "data 0"}); !errors.Is(err, fastimport.ErrInvalidImportStream) {
			t.Fatalf("ReadDataFromHeader err = %v, want ErrInvalidImportStream", err)
		}
	}

	for _, sw := range []*fastimport.StreamWriter{nil, {}} {
		if sw.BytesWritten() != 0 || sw.CommandsWritten() != 0 {
			t.Fatalf("expected zero accessors on nil/zero StreamWriter, got bytes=%d cmds=%d",
				sw.BytesWritten(), sw.CommandsWritten())
		}
		if err := sw.WriteFeature("done"); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("WriteFeature err = %v, want ErrInvalidExportRequest", err)
		}
		if err := sw.WriteProgress("msg"); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("WriteProgress err = %v, want ErrInvalidExportRequest", err)
		}
		if err := sw.WriteDone(); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("WriteDone err = %v, want ErrInvalidExportRequest", err)
		}
		if err := sw.WriteBlob(1, "", []byte("x")); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("WriteBlob err = %v, want ErrInvalidExportRequest", err)
		}
		if err := sw.WriteBlobStream(1, "", 1, strings.NewReader("x")); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("WriteBlobStream err = %v, want ErrInvalidExportRequest", err)
		}
		if err := sw.WriteReset("refs/heads/main", "", false); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("WriteReset err = %v, want ErrInvalidExportRequest", err)
		}
		if err := sw.WriteCommit(fastimport.ExportCommitRecord{Ref: "refs/heads/main"}); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("WriteCommit err = %v, want ErrInvalidExportRequest", err)
		}
		if err := sw.WriteTag(fastimport.ExportTagRecord{Name: "v1"}); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("WriteTag err = %v, want ErrInvalidExportRequest", err)
		}
	}
}
