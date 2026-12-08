package dirc

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestExtensionSignaturesAndRawExtension(t *testing.T) {
	t.Parallel()

	for _, sig := range []ExtensionSignature{
		SigTree,
		SigResolveUndo,
		SigUntracked,
		SigFSMonitor,
		SigEndOfIndexEntries,
		SigIndexEntryOffsetTable,
	} {
		if !sig.IsOptional() {
			t.Fatalf("expected %q to be optional", sig.String())
		}
	}
	for _, sig := range []ExtensionSignature{
		SigLink,
		SigSparseDirs,
		ExtensionSignatureFromBytes([4]byte{'z', 'z', 'z', 'z'}),
	} {
		if sig.IsOptional() {
			t.Fatalf("expected %q to be required", sig.String())
		}
	}

	custSig, ok := ParseExtensionSignature("CUST")
	if !ok || custSig != ExtensionSignatureFromBytes([4]byte{'C', 'U', 'S', 'T'}) || custSig.Bytes() != ([4]byte{'C', 'U', 'S', 'T'}) {
		t.Fatalf("ParseExtensionSignature(\"CUST\") = (%v, %v)", custSig, ok)
	}
	if _, badOK := ParseExtensionSignature("BAD"); badOK {
		t.Fatal("ParseExtensionSignature(\"BAD\") = true, want false")
	}

	raw := RawExtension{
		Sig:     custSig,
		Payload: []byte{1, 2, 3, 4},
	}
	if raw.Signature() != custSig {
		t.Fatalf("Signature = %v", raw.Signature())
	}
	enc, err := raw.EncodeExtension(object.SHA1)
	if err != nil {
		t.Fatalf("EncodeExtension: %v", err)
	}
	enc[0] = 99
	if raw.Payload[0] != 1 {
		t.Fatalf("EncodeExtension did not return defensive copy")
	}

	fn := ExtensionDecoderFunc(func(sig ExtensionSignature, data []byte, _ object.Format) (Extension, error) {
		return RawExtension{Sig: sig, Payload: slices.Clone(data)}, nil
	})
	dec, err := fn.DecodeExtension(raw.Sig, raw.Payload, object.SHA1)
	if err != nil || dec.Signature() != raw.Sig {
		t.Fatalf("ExtensionDecoderFunc = %v, %v", dec, err)
	}

	// SparseDirExtension ("sdir") round-trip and non-empty payload rejection.
	var sdir SparseDirExtension
	if sdir.Signature() != SigSparseDirs {
		t.Fatalf("sdir.Signature = %v", sdir.Signature())
	}
	sdirPayload, err := sdir.EncodeExtension(object.SHA1)
	if err != nil || len(sdirPayload) != 0 {
		t.Fatalf("sdir.EncodeExtension = (%v, %v)", sdirPayload, err)
	}
	if _, err := DecodeSparseDirExtension(nil, 40); err != nil {
		t.Fatalf("DecodeSparseDirExtension(empty): %v", err)
	}
	if _, err := DecodeSparseDirExtension([]byte{1}, 40); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for non-empty sdir payload, got %v", err)
	}
}

func TestDecodeIndexVarintRoundTripAndErrors(t *testing.T) {
	t.Parallel()

	for _, v := range []uint64{0, 1, 127, 128, 129, 255, 16383, 16384, 1<<32 - 1, 1<<62 - 1} {
		enc := varint.Append(nil, v)
		off := 0
		got, err := decodeIndexVarint(enc, &off)
		if err != nil {
			t.Fatalf("decodeIndexVarint(%d): %v", v, err)
		}
		if got != v || off != len(enc) {
			t.Fatalf("decodeIndexVarint(%d) -> got %d, off %d/%d", v, got, off, len(enc))
		}
	}

	// Nil, out-of-bounds, truncated, and overflow errors map to ErrCorrupt without leaking varint sentinels.
	if _, err := decodeIndexVarint([]byte{0x01}, nil); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for nil offset, got %v", err)
	}
	off := 0
	if _, err := decodeIndexVarint(nil, &off); !errors.Is(err, index.ErrCorrupt) || errors.Is(err, varint.ErrTruncated) {
		t.Fatalf("expected isolated ErrCorrupt for empty varint, got %v", err)
	}
	off = 0
	if _, err := decodeIndexVarint([]byte{0x80}, &off); !errors.Is(err, index.ErrCorrupt) || errors.Is(err, varint.ErrTruncated) {
		t.Fatalf("expected isolated ErrCorrupt for truncated continuation, got %v", err)
	}
	overflow := bytes.Repeat([]byte{0xff}, 12)
	off = 0
	if _, err := decodeIndexVarint(overflow, &off); !errors.Is(err, index.ErrCorrupt) || errors.Is(err, varint.ErrOverflow) {
		t.Fatalf("expected isolated ErrCorrupt for varint overflow, got %v", err)
	}
}

func TestDerivedExtensionsRoundTripAndCorruption(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	// 1. IEOT
	ieot := IndexEntryOffsetTableExtension{
		Version: 1,
		Entries: []IndexEntryOffset{
			{Offset: 12, Count: 50},
			{Offset: 4012, Count: 25},
		},
	}
	if ieot.Signature() != SigIndexEntryOffsetTable {
		t.Fatalf("ieot.Signature = %v", ieot.Signature())
	}
	ieotBytes, err := ieot.EncodeExtension(object.SHA1)
	if err != nil {
		t.Fatalf("ieot.EncodeExtension: %v", err)
	}
	decIEOT, err := DecodeIndexEntryOffsetTable(ieotBytes, 100)
	if err != nil {
		t.Fatalf("DecodeIndexEntryOffsetTable: %v", err)
	}
	if decIEOT.Version != 1 || !slices.Equal(decIEOT.Entries, ieot.Entries) {
		t.Fatalf("decIEOT = %+v, want %+v", decIEOT, ieot)
	}
	if _, err := DecodeIndexEntryOffsetTable([]byte{0, 0, 0, 1}, 100); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for empty IEOT, got %v", err)
	}
	if _, err := DecodeIndexEntryOffsetTable([]byte{0, 0, 0, 2, 0, 0, 0, 12, 0, 0, 0, 1}, 100); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for bad IEOT version, got %v", err)
	}

	// 2. EOIE
	eoie := EndOfIndexEntryExtension{
		Offset: 512,
		Digest: id1,
	}
	if eoie.Signature() != SigEndOfIndexEntries {
		t.Fatalf("eoie.Signature = %v", eoie.Signature())
	}
	eoieBytes, err := eoie.EncodeExtension(object.SHA1)
	if err != nil {
		t.Fatalf("eoie.EncodeExtension: %v", err)
	}
	decEOIE, err := DecodeEndOfIndexEntries(eoieBytes, object.SHA1, 200)
	if err != nil {
		t.Fatalf("DecodeEndOfIndexEntries: %v", err)
	}
	if decEOIE != eoie {
		t.Fatalf("decEOIE = %+v, want %+v", decEOIE, eoie)
	}
	if _, err := DecodeEndOfIndexEntries(eoieBytes[:10], object.SHA1, 200); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for truncated EOIE, got %v", err)
	}

	// 3. FSMN v1 and v2
	bm, err := ewah.FromPositions(1, 5, 9)
	if err != nil {
		t.Fatalf("FromPositions: %v", err)
	}
	fsmnV1 := FSMonitorExtension{
		Version:         1,
		TimestampNanos:  1234567890,
		DirtyEntriesMap: bm,
	}
	fsmnV1Bytes, err := fsmnV1.EncodeExtension(object.SHA1)
	if err != nil {
		t.Fatalf("fsmnV1.EncodeExtension: %v", err)
	}
	decFSMNV1, err := DecodeFSMonitor(fsmnV1Bytes, 300)
	if err != nil {
		t.Fatalf("DecodeFSMonitor v1: %v", err)
	}
	if decFSMNV1.Version != 1 || decFSMNV1.TimestampNanos != 1234567890 || !decFSMNV1.DirtyEntriesMap.Equal(bm) {
		t.Fatalf("decFSMNV1 = %+v", decFSMNV1)
	}

	fsmnV2 := FSMonitorExtension{
		Version:         2,
		Token:           "opaque-token-42",
		DirtyEntriesMap: bm,
	}
	fsmnV2Bytes, err := fsmnV2.EncodeExtension(object.SHA1)
	if err != nil {
		t.Fatalf("fsmnV2.EncodeExtension: %v", err)
	}
	decFSMNV2, err := DecodeFSMonitor(fsmnV2Bytes, 400)
	if err != nil {
		t.Fatalf("DecodeFSMonitor v2: %v", err)
	}
	if decFSMNV2.Version != 2 || decFSMNV2.Token != "opaque-token-42" || !decFSMNV2.DirtyEntriesMap.Equal(bm) {
		t.Fatalf("decFSMNV2 = %+v", decFSMNV2)
	}
	if _, err := DecodeFSMonitor([]byte{0, 0, 0, 99, 0, 0, 0, 0, 0}, 400); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for bad FSMN version, got %v", err)
	}

	// 4. UNTR (both nil Root and populated Root)
	untrEmpty := UntrackedCacheExtension{
		Ident:           []byte("location /tmp/repo\x00"),
		InfoExcludeStat: index.Stat{MTimeSec: 10, Size: 20},
		ExcludePerDir:   ".gitignore",
	}
	untrEmptyBytes, err := untrEmpty.EncodeExtension(object.SHA1)
	if err != nil {
		t.Fatalf("untrEmpty.EncodeExtension: %v", err)
	}
	decUntrEmpty, err := DecodeUntrackedCache(untrEmptyBytes, object.SHA1, 500)
	if err != nil {
		t.Fatalf("DecodeUntrackedCache empty: %v", err)
	}
	if decUntrEmpty.Root != nil || decUntrEmpty.ExcludePerDir != ".gitignore" {
		t.Fatalf("decUntrEmpty = %+v", decUntrEmpty)
	}

	untrFull := UntrackedCacheExtension{
		Ident:            []byte("location /tmp/repo\x00"),
		InfoExcludeStat:  index.Stat{MTimeSec: 10, Size: 20},
		ExcludesFileStat: index.Stat{MTimeSec: 30, Size: 40},
		DirFlags:         4,
		InfoExcludeOID:   id1,
		ExcludePerDir:    ".gitignore",
		Root: &UntrackedCacheDir{
			Name:      "",
			Untracked: []string{"untracked.txt"},
			Valid:     true,
			Stat:      index.Stat{MTimeSec: 100, Size: 4096},
			Dirs: []UntrackedCacheDir{
				{
					Name:       "sub",
					Untracked:  []string{"child.tmp"},
					Valid:      true,
					CheckOnly:  true,
					Stat:       index.Stat{MTimeSec: 200, Size: 4096},
					ExcludeOID: id2,
				},
			},
		},
	}
	untrFullBytes, err := untrFull.EncodeExtension(object.SHA1)
	if err != nil {
		t.Fatalf("untrFull.EncodeExtension: %v", err)
	}
	decUntrFull, err := DecodeUntrackedCache(untrFullBytes, object.SHA1, 600)
	if err != nil {
		t.Fatalf("DecodeUntrackedCache full: %v", err)
	}
	if decUntrFull.Root == nil || len(decUntrFull.Root.Dirs) != 1 ||
		decUntrFull.Root.Dirs[0].Name != "sub" ||
		decUntrFull.Root.Dirs[0].ExcludeOID != id2 ||
		!decUntrFull.Root.Dirs[0].CheckOnly {
		t.Fatalf("decUntrFull = %+v (root=%+v)", decUntrFull, decUntrFull.Root)
	}
}

func TestPropertyUntrackedCacheRoundTrip(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		ident := rapid.SliceOfN(rapid.Byte(), 0, 16).Draw(t, "ident")
		excludePerDir := rapid.StringMatching(`[a-z0-9._-]{0,12}`).Draw(t, "excludePerDir")
		untracked := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9._-]{1,8}`), 0, 4).Draw(t, "untracked")
		childName := rapid.StringMatching(`[a-z0-9_-]{1,8}`).Draw(t, "childName")
		hasChild := rapid.Bool().Draw(t, "hasChild")

		root := &UntrackedCacheDir{
			Name:      "",
			Untracked: untracked,
			Valid:     rapid.Bool().Draw(t, "rootValid"),
			CheckOnly: rapid.Bool().Draw(t, "rootCheckOnly"),
			Stat:      index.Stat{MTimeSec: rapid.Uint32().Draw(t, "mtime"), Size: rapid.Uint32().Draw(t, "size")},
		}
		if hasChild {
			root.Dirs = []UntrackedCacheDir{
				{
					Name:      childName,
					Valid:     rapid.Bool().Draw(t, "childValid"),
					CheckOnly: rapid.Bool().Draw(t, "childCheckOnly"),
				},
			}
		}
		ext := UntrackedCacheExtension{
			Ident:         ident,
			DirFlags:      rapid.Uint32().Draw(t, "dirFlags"),
			ExcludePerDir: excludePerDir,
			Root:          root,
		}
		enc, err := ext.EncodeExtension(object.SHA1)
		if err != nil {
			t.Fatalf("EncodeExtension: %v", err)
		}
		dec, err := DecodeUntrackedCache(enc, object.SHA1, 0)
		if err != nil {
			t.Fatalf("DecodeUntrackedCache: %v", err)
		}
		if !bytes.Equal(dec.Ident, ext.Ident) || dec.DirFlags != ext.DirFlags || dec.ExcludePerDir != ext.ExcludePerDir {
			t.Fatalf("header mismatch: got %+v, want %+v", dec, ext)
		}
		if dec.Root == nil || !slices.Equal(dec.Root.Untracked, root.Untracked) || len(dec.Root.Dirs) != len(root.Dirs) {
			t.Fatalf("root mismatch: got %+v, want %+v", dec.Root, root)
		}
	})
}

func TestCustomExtensionWireRoundTripAndFormatErrorWrapping(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	idx := index.New(object.SHA1)
	if err := idx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged}); err != nil {
		t.Fatal(err)
	}
	optSig := [4]byte{'C', 'U', 'S', 'T'}
	reqSig := [4]byte{'c', 'u', 's', 't'}
	if err := idx.SetExtension(optSig, []byte("opt-payload")); err != nil {
		t.Fatal(err)
	}
	if err := idx.SetExtension(reqSig, []byte("req-payload")); err != nil {
		t.Fatal(err)
	}

	wire, err := Encode(idx, EncodeOptions{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := Decode(wire, DecodeOptions{}); !errors.Is(err, index.ErrInvalidOption) || !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("Decode(FormatUnset) = %v, want both index.ErrInvalidOption and object.ErrInvalidID", err)
	}

	decoders := map[ExtensionSignature]ExtensionDecoder{
		ExtensionSignatureFromBytes(optSig): RawExtensionDecoder(),
		ExtensionSignatureFromBytes(reqSig): RawExtensionDecoder(),
	}
	dec, err := Decode(wire, DecodeOptions{Format: object.SHA1, ExtensionDecoders: decoders})
	if err != nil {
		t.Fatalf("Decode with ExtensionDecoders: %v", err)
	}
	p1, ok1 := dec.Extension(optSig)
	p2, ok2 := dec.Extension(reqSig)
	if !ok1 || !bytes.Equal(p1, []byte("opt-payload")) || !ok2 || !bytes.Equal(p2, []byte("req-payload")) {
		t.Fatalf("decoded custom extensions = (%q/%v, %q/%v)", p1, ok1, p2, ok2)
	}

	// Unregistered optional extension is NOT copied into idx.Extensions() (preserving REQ-index-file-unknown-write).
	idxOptOnly := idx.Clone()
	idxOptOnly.DeleteExtension(reqSig)
	optWire, err := Encode(idxOptOnly, EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	decNoReg, err := Decode(optWire, DecodeOptions{Format: object.SHA1, RetainUnknownOptional: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(decNoReg.Extensions()) != 0 {
		t.Fatalf("unregistered optional extension leaked into Index.Extensions(): %+v", decNoReg.Extensions())
	}
}
