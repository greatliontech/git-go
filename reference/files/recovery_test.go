package files_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"pgregory.net/rapid"
)

func TestTransferTempCodecAndNames(t *testing.T) {
	t.Parallel()

	for _, name := range []string{files.NativeTransferTempName, ".tmp-renamed-log-aaaa1111"} {
		if !files.IsTransferTempName(name) {
			t.Fatalf("IsTransferTempName(%q) = false, want true", name)
		}
	}
	if files.IsManagedTransferTempName(files.NativeTransferTempName) {
		t.Fatal("NativeTransferTempName must not be classified as managed transfer temp")
	}
	if !files.IsManagedTransferTempName(".tmp-renamed-log-aaaa1111") {
		t.Fatal(".tmp-renamed-log-aaaa1111 must be classified as managed transfer temp")
	}
	for _, bad := range []string{"", "HEAD", ".tmp-renamed-log.lock", ".tmp-renamed-log-123.lock", "sub/.tmp-renamed-log-123", ".tmp-renamed-log-a\\b", ".tmp-renamed-log-\x00"} {
		if files.IsTransferTempName(bad) || files.IsManagedTransferTempName(bad) {
			t.Fatalf("unexpectedly accepted transfer temp name %q", bad)
		}
	}

	for _, unsafeRef := range []string{"", "/refs/heads/a", "refs/heads/a/", "refs//heads/a", "refs/../heads/a", "refs/.hidden/a", "refs/heads/a.lock", "packed-refs", "packed-refs.new", "logs", "logs/HEAD", "refs\\heads\\a", "refs/heads/a\x00"} {
		if files.IsSafeRelativeRefPath(unsafeRef) {
			t.Fatalf("IsSafeRelativeRefPath(%q) = true, want false", unsafeRef)
		}
	}
	for _, safeRef := range []string{"HEAD", "refs/heads/main", "channels/stable"} {
		if !files.IsSafeRelativeRefPath(safeRef) {
			t.Fatalf("IsSafeRelativeRefPath(%q) = false, want true", safeRef)
		}
	}

	tip := hexID(t, object.SHA1, '8')
	rec := files.TransferTempRecord{
		Format:          object.SHA1,
		Copy:            true,
		PrefixConflict:  true,
		Source:          reference.MustNewName("refs/heads/src"),
		Destination:     reference.MustNewName("refs/heads/src/sub"),
		SourceRoot:      "/repo/worktrees/wt1",
		DestinationRoot: "/repo",
		Tip:             tip,
		HadSourceLog:    true,
		AdoptedAtNanos:  opt.Of(int64(1700000000123456789)),
		LogPayload:      []byte("raw-log-payload\n"),
	}
	raw, err := files.EncodeTransferTemp(rec)
	if err != nil {
		t.Fatalf("EncodeTransferTemp: %v", err)
	}
	got, err := files.DecodeTransferTemp(object.SHA1, ".tmp-renamed-log-1", raw)
	if err != nil {
		t.Fatalf("DecodeTransferTemp: %v", err)
	}
	if got.Format != rec.Format || got.Copy != rec.Copy || got.PrefixConflict != rec.PrefixConflict ||
		got.Source != rec.Source || got.Destination != rec.Destination ||
		got.SourceRoot != rec.SourceRoot || got.DestinationRoot != rec.DestinationRoot ||
		got.Tip != rec.Tip || got.HadSourceLog != rec.HadSourceLog ||
		got.AdoptedAtNanos != rec.AdoptedAtNanos ||
		!bytes.Equal(got.LogPayload, rec.LogPayload) {
		t.Fatalf("DecodeTransferTemp round-trip = %+v, want %+v", got, rec)
	}

	// Branch names ending with "---" (matching TransferTempSeparator at end of line)
	// must round-trip without premature separator truncation.
	dashRec := rec
	dashRec.Source = reference.MustNewName("refs/heads/foo---")
	dashRec.Destination = reference.MustNewName("refs/heads/---")
	dashRaw, err := files.EncodeTransferTemp(dashRec)
	if err != nil {
		t.Fatalf("EncodeTransferTemp(dashRec): %v", err)
	}
	dashGot, err := files.DecodeTransferTemp(object.SHA1, ".tmp-renamed-log-dash", dashRaw)
	if err != nil || dashGot.Source != dashRec.Source || dashGot.Destination != dashRec.Destination || !bytes.Equal(dashGot.LogPayload, dashRec.LogPayload) {
		t.Fatalf("DecodeTransferTemp(dashRec) = (%+v, %v), want %+v", dashGot, err, dashRec)
	}

	// Format mismatch fails as corrupt; invalid expectedFormat fails with ErrInvalidID.
	if _, err := files.DecodeTransferTemp(object.SHA256, ".tmp-renamed-log-1", raw); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("DecodeTransferTemp format mismatch = %v, want ErrCorrupt", err)
	}
	if _, err := files.DecodeTransferTemp(object.Format(0), ".tmp-renamed-log-1", raw); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("DecodeTransferTemp invalid format = %v, want ErrInvalidID", err)
	}

	// Corrupt headers, truncated separator, unsafe paths, unpaired roots, and null tip fail as corrupt.
	corruptPayloads := [][]byte{
		[]byte("wrong-magic\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\n"),
		[]byte("# git-go-transfer v1\nmalformedline\n---\n"),
		[]byte("# git-go-transfer v1\nformat md5\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode move\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nprefix_conflict maybe\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nsource ../escape\ndestination refs/heads/a\ntip " + tip.String() + "\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nsource refs/heads/a\ndestination logs/HEAD\ntip " + tip.String() + "\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nsource refs/heads/a\ndestination refs/heads/b\nsource_root 2f7265706f\ntip " + tip.String() + "\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nsource refs/heads/a\ndestination refs/heads/b\nsource_root zz\ndestination_root 2f\ntip " + tip.String() + "\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nsource refs/heads/a\ndestination refs/heads/b\ntip " + strings.Repeat("0", 40) + "\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nsource refs/heads/a\ndestination refs/heads/b\ntip " + tip.String() + "\nhad_source_log nope\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nsource refs/heads/a\ndestination refs/heads/b\ntip " + tip.String() + "\nadopted_at nope\n---\n"),
		[]byte("# git-go-transfer v1\nformat sha1\nmode rename\nsource refs/heads/a\ntip " + tip.String() + "\n---\n"),
	}
	for _, cp := range corruptPayloads {
		if _, err := files.DecodeTransferTemp(object.SHA1, ".tmp-renamed-log-bad", cp); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("DecodeTransferTemp(%q) = %v, want ErrCorrupt", cp, err)
		}
	}

	// EncodeTransferTemp input validation.
	if _, err := files.EncodeTransferTemp(files.TransferTempRecord{}); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("EncodeTransferTemp zero format = %v, want ErrInvalidID", err)
	}
	badSrc := rec
	badSrc.Source = reference.MustNewName("logs/HEAD")
	if _, err := files.EncodeTransferTemp(badSrc); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("EncodeTransferTemp unsafe source = %v, want ErrInvalidName", err)
	}
	badTip := rec
	badTip.Tip = reference.NullID(object.SHA1)
	if _, err := files.EncodeTransferTemp(badTip); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("EncodeTransferTemp null tip = %v, want ErrInvalidNewValue", err)
	}
	badRoots := rec
	badRoots.DestinationRoot = ""
	if _, err := files.EncodeTransferTemp(badRoots); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("EncodeTransferTemp unpaired roots = %v, want ErrCorrupt", err)
	}
}

func TestTransferTempRapidRoundTrip(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		format := object.SHA1
		if rapid.Bool().Draw(rt, "sha256") {
			format = object.SHA256
		}
		ch := byte('1' + rapid.IntRange(0, 8).Draw(rt, "tipDigit"))
		tip, err := object.ParseID(format, strings.Repeat(string(ch), format.HexSize()))
		if err != nil {
			rt.Fatal(err)
		}
		src := reference.MustNewName("refs/heads/" + rapid.StringMatching(`[a-z0-9_-]{1,12}`).Draw(rt, "src"))
		dst := reference.MustNewName("refs/heads/" + rapid.StringMatching(`[a-z0-9_-]{1,12}`).Draw(rt, "dst"))
		var srcRoot, dstRoot string
		if rapid.Bool().Draw(rt, "crossBrick") {
			srcRoot = "/tmp/" + rapid.StringMatching(`[a-z0-9_-]{1,10}`).Draw(rt, "srcRoot")
			dstRoot = "/tmp/" + rapid.StringMatching(`[a-z0-9_-]{1,10}`).Draw(rt, "dstRoot")
		}
		var adoptedAt opt.Val[int64]
		if rapid.Bool().Draw(rt, "hasAdopted") {
			adoptedAt = opt.Of(rapid.Int64().Draw(rt, "adoptedAt"))
		}
		payload := rapid.SliceOfBytesMatching(`.*`).Draw(rt, "payload")

		in := files.TransferTempRecord{
			Format:          format,
			Copy:            rapid.Bool().Draw(rt, "copy"),
			PrefixConflict:  rapid.Bool().Draw(rt, "prefixConflict"),
			Source:          src,
			Destination:     dst,
			SourceRoot:      srcRoot,
			DestinationRoot: dstRoot,
			Tip:             tip,
			HadSourceLog:    rapid.Bool().Draw(rt, "hadSourceLog"),
			AdoptedAtNanos:  adoptedAt,
			LogPayload:      payload,
		}
		encoded, err := files.EncodeTransferTemp(in)
		if err != nil {
			rt.Fatalf("EncodeTransferTemp: %v", err)
		}
		decoded, err := files.DecodeTransferTemp(format, ".tmp-renamed-log-prop", encoded)
		if err != nil {
			rt.Fatalf("DecodeTransferTemp: %v", err)
		}
		if decoded.Format != in.Format || decoded.Copy != in.Copy || decoded.PrefixConflict != in.PrefixConflict ||
			decoded.Source != in.Source || decoded.Destination != in.Destination ||
			decoded.SourceRoot != in.SourceRoot || decoded.DestinationRoot != in.DestinationRoot ||
			decoded.Tip != in.Tip || decoded.HadSourceLog != in.HadSourceLog ||
			decoded.AdoptedAtNanos != in.AdoptedAtNanos ||
			!bytes.Equal(decoded.LogPayload, in.LogPayload) {
			rt.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, in)
		}
	})
}
