package dirc

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func mustID(t testing.TB, format object.Format, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%v, %q): %v", format, hexStr, err)
	}
	return id
}

func TestWireEncodeDecodeVersionsSaturatedNamesAndSkipHash(t *testing.T) {
	t.Parallel()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		id1Hex := "1111111111111111111111111111111111111111"
		id2Hex := "2222222222222222222222222222222222222222"
		if format == object.SHA256 {
			id1Hex = strings.Repeat("11", 32)
			id2Hex = strings.Repeat("22", 32)
		}
		id1 := mustID(t, format, id1Hex)
		id2 := mustID(t, format, id2Hex)

		idx := index.New(format)
		longPath := "dir/" + strings.Repeat("a", 4100) + "/tail.txt"
		for _, e := range []index.Entry{
			{
				Path:  "dir/alpha.txt",
				Mode:  object.ModeRegular,
				ID:    id1,
				Stage: index.StageMerged,
				Flags: index.Flags{AssumeValid: true},
				Stat:  index.Stat{CTimeSec: 1, MTimeSec: 2, Dev: 3, Ino: 4, UID: 5, GID: 6, Size: 7},
			},
			{
				Path:  "dir/beta.sh",
				Mode:  object.ModeExecutable,
				ID:    id2,
				Stage: index.StageMerged,
				Stat:  index.Stat{MTimeSec: 100, Size: 256},
			},
			{
				Path:  longPath,
				Mode:  object.ModeSymlink,
				ID:    id1,
				Stage: index.StageMerged,
			},
		} {
			if _, err := idx.SetWithOptions(e, index.SetOptions{KeepStat: true}); err != nil {
				t.Fatalf("SetWithOptions(%s): %v", e.Path, err)
			}
		}

		// Requested version 3 without extended flags must demote to version 2 (REQ-index-file-version-write).
		v2Data, err := Encode(idx, EncodeOptions{Version: 3})
		if err != nil {
			t.Fatalf("Encode(v3->v2): %v", err)
		}
		if gotVer := binary.BigEndian.Uint32(v2Data[4:8]); gotVer != 2 {
			t.Fatalf("expected version 2 when no extended flags are set, got %d", gotVer)
		}
		decV2, err := Decode(v2Data, DecodeOptions{Format: format})
		if err != nil {
			t.Fatalf("Decode v2: %v", err)
		}
		if !decV2.EqualValue(idx) || isZeroID(decV2.Checksum()) {
			t.Fatalf("decV2 != idx")
		}

		// Version 4 with prefix compression and SkipHash (REQ-index-file-path-v4, REQ-index-file-checksum-read).
		v4Data, err := Encode(idx, EncodeOptions{Version: 4, SkipHash: true})
		if err != nil {
			t.Fatalf("Encode v4: %v", err)
		}
		if gotVer := binary.BigEndian.Uint32(v4Data[4:8]); gotVer != 4 {
			t.Fatalf("expected version 4, got %d", gotVer)
		}
		decV4, err := Decode(v4Data, DecodeOptions{Format: format})
		if err != nil {
			t.Fatalf("Decode v4: %v", err)
		}
		if !decV4.SkipHash() || !isZeroID(decV4.Checksum()) || !decV4.EqualValue(idx) {
			t.Fatalf("decV4 mismatch (skipHash=%v)", decV4.SkipHash())
		}
		if decV4.StoredVersion() != 4 {
			t.Fatalf("expected StoredVersion() == 4, got %d", decV4.StoredVersion())
		}

		// Re-encoding decV4 with opts.Version == 0 preserves StoredVersion 4.
		reV4Data, err := Encode(decV4, EncodeOptions{})
		if err != nil {
			t.Fatalf("Encode(v0->v4): %v", err)
		}
		if gotVer := binary.BigEndian.Uint32(reV4Data[4:8]); gotVer != 4 {
			t.Fatalf("expected StoredVersion 4 preserved on Version=0, got %d", gotVer)
		}

		// Adding extended flags promotes version 2 to 3 (REQ-index-file-extended-version).
		if _, err := idx.SetFlags("dir/alpha.txt", index.StageMerged, index.Flags{AssumeValid: true, IntentToAdd: true}); err != nil {
			t.Fatalf("SetFlags: %v", err)
		}
		v3Data, err := Encode(idx, EncodeOptions{Version: 2})
		if err != nil {
			t.Fatalf("Encode(v2->v3): %v", err)
		}
		if gotVer := binary.BigEndian.Uint32(v3Data[4:8]); gotVer != 3 {
			t.Fatalf("expected promotion to version 3 when extended flags are present, got %d", gotVer)
		}
		decV3, err := Decode(v3Data, DecodeOptions{Format: format})
		if err != nil {
			t.Fatalf("Decode v3: %v", err)
		}
		if !decV3.EqualValue(idx) {
			t.Fatalf("decV3 != idx")
		}
	}
}

func TestWireExtensionsOmissionAndRequiredRejection(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{Path: "a/file.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	_ = idx.SetResolveUndo([]index.ResolveUndoEntry{
		{
			Path: "a/file.txt",
			Stages: [3]index.ResolveUndoStage{
				{Mode: object.ModeRegular, ID: id1},
				{Mode: object.ModeRegular, ID: id2},
			},
		},
	})
	idx.SetCacheTree(&index.CacheTree{
		EntryCount: 1,
		ID:         id2,
		Subtrees: []index.CacheTreeSubtree{
			{Name: "a", Tree: &index.CacheTree{EntryCount: 1, ID: id1}},
		},
	})

	// Encode with unknown optional extension "CUST" and derived extensions "EOIE" / "IEOT".
	withExts, err := Encode(idx, EncodeOptions{
		WriteCacheTree: true,
		ExtraExtensions: []Extension{
			RawExtension{Sig: ExtensionSignatureFromBytes([4]byte{'C', 'U', 'S', 'T'}), Payload: []byte("custom")},
			IndexEntryOffsetTableExtension{Version: 1, Entries: []IndexEntryOffset{{Offset: 12, Count: 1}}},
			EndOfIndexEntryExtension{Offset: 80, Digest: id1},
		},
	})
	if err != nil {
		t.Fatalf("Encode with extra extensions: %v", err)
	}

	detailed, err := DecodeDetailed(withExts, DecodeOptions{Format: object.SHA1, RetainUnknownOptional: true})
	if err != nil {
		t.Fatalf("DecodeDetailed withExts: %v", err)
	}
	if detailed.Index == nil || detailed.Split != nil {
		t.Fatalf("expected standalone Index from DecodeDetailed, got %+v", detailed)
	}
	if len(detailed.Extensions) != 3 {
		t.Fatalf("expected 3 retained/derived extensions on decoded, got %d", len(detailed.Extensions))
	}

	// Rewriting must omit unknown optional and derived extensions (REQ-index-file-unknown-write, REQ-index-file-derived),
	// and omit invalidated TREE after entry mutation!
	_ = detailed.Index.Set(index.Entry{Path: "a/other.txt", Mode: object.ModeRegular, ID: id2, Stage: index.StageMerged})
	rewritten, err := Encode(detailed.Index, EncodeOptions{WriteCacheTree: true})
	if err != nil {
		t.Fatalf("Encode rewritten: %v", err)
	}
	redecoded, err := DecodeDetailed(rewritten, DecodeOptions{Format: object.SHA1, RetainUnknownOptional: true})
	if err != nil {
		t.Fatalf("DecodeDetailed rewritten: %v", err)
	}
	if len(redecoded.Extensions) != 0 {
		t.Fatalf("expected 0 derived/unknown extensions after rewrite, got %d", len(redecoded.Extensions))
	}
	if redecoded.Index.CacheTree() != nil {
		t.Fatalf("expected invalidated TREE to be omitted on rewrite, got %+v", redecoded.Index.CacheTree())
	}
	if len(redecoded.Index.ResolveUndo()) != 1 {
		t.Fatalf("expected REUC to be retained on rewrite (REQ-index-file-reuc-retain)")
	}

	// Unknown required extension must fail with ErrUnknownExtension carrying its signature (REQ-index-file-required).
	reqWire, err := Encode(idx, EncodeOptions{
		ExtraExtensions: []Extension{
			RawExtension{Sig: ExtensionSignatureFromBytes([4]byte{'z', 'r', 'e', 'q'}), Payload: []byte{1, 2}},
		},
	})
	if err != nil {
		t.Fatalf("Encode unknown required ext: %v", err)
	}
	var unkErr *index.UnknownExtensionError
	if _, err := Decode(reqWire, DecodeOptions{Format: object.SHA1}); !errors.Is(err, index.ErrUnknownExtension) || !errors.As(err, &unkErr) {
		t.Fatalf("expected ErrUnknownExtension, got %v", err)
	}
	if unkErr.Signature != [4]byte{'z', 'r', 'e', 'q'} {
		t.Fatalf("unkErr.Signature = %v", unkErr.Signature)
	}
}

func TestWireCorruptionDetection(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	validWire, err := Encode(idx, EncodeOptions{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	rehash := func(buf []byte) []byte {
		cp := bytes.Clone(buf)
		body := cp[:len(cp)-20]
		h, hErr := object.NewRawHasher(object.SHA1)
		if hErr != nil {
			t.Fatalf("NewRawHasher: %v", hErr)
		}
		_, _ = h.Write(body)
		sumID, sErr := h.SumID()
		if sErr != nil {
			t.Fatalf("SumID: %v", sErr)
		}
		copy(cp[len(cp)-20:], sumID.RawBytes())
		return cp
	}

	// 1. Bad nonzero checksum (REQ-index-file-checksum-read, REQ-index-file-damage).
	badChecksum := bytes.Clone(validWire)
	badChecksum[len(badChecksum)-1] ^= 0xff
	var ce *index.CorruptError
	if _, err := Decode(badChecksum, DecodeOptions{Format: object.SHA1, File: "index"}); !errors.Is(err, index.ErrCorrupt) || !errors.As(err, &ce) || ce.File != "index" {
		t.Fatalf("expected CorruptError with File=\"index\", got %v", err)
	}

	// 2. Bad magic.
	badMagic := bytes.Clone(validWire)
	badMagic[0] = 'X'
	if _, err := Decode(rehash(badMagic), DecodeOptions{Format: object.SHA1}); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for bad magic, got %v", err)
	}

	// 3. Unsupported version.
	badVer := bytes.Clone(validWire)
	binary.BigEndian.PutUint32(badVer[4:8], 5)
	if _, err := Decode(rehash(badVer), DecodeOptions{Format: object.SHA1}); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for version 5, got %v", err)
	}

	// 4. Non-zero padding byte in v2 entry (REQ-index-file-path-padding).
	badPad := bytes.Clone(validWire)
	badPad[len(badPad)-21] = 0x7f
	if _, err := Decode(rehash(badPad), DecodeOptions{Format: object.SHA1}); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for non-zero padding, got %v", err)
	}

	// 5. Stage 0 and stage 2 together on the same path (REQ-index-file-damage, REQ-index-one-or-stages).
	twoEntryIdx := index.New(object.SHA1)
	_ = twoEntryIdx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	_ = twoEntryIdx.Set(index.Entry{Path: "b.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	twoWire, err := Encode(twoEntryIdx, EncodeOptions{})
	if err != nil {
		t.Fatalf("Encode twoEntryIdx: %v", err)
	}
	firstEntryLen := ((62 + len("a.txt") + 8) &^ 7)
	secondEntryStart := 12 + firstEntryLen
	flagsOff := secondEntryStart + 60
	flags := binary.BigEndian.Uint16(twoWire[flagsOff : flagsOff+2])
	flags |= uint16(index.StageOurs) << flagStageShift
	binary.BigEndian.PutUint16(twoWire[flagsOff:flagsOff+2], flags)
	twoWire[flagsOff+2] = 'a'
	if _, err := Decode(rehash(twoWire), DecodeOptions{Format: object.SHA1}); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for stage 0 + stage 2 on same path, got %v", err)
	}

	// 6. Calling Decode on a split-index payload referencing a non-zero shared base fails with ErrCorrupt.
	_, _, localBytes, err := Split(idx, EncodeOptions{})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	if _, err := Decode(localBytes, DecodeOptions{Format: object.SHA1, File: "index"}); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt from Decode on split-index wire bytes, got %v", err)
	}

	// 7. Zero-SharedID link extension succeeds via Decode when bitmaps are empty (REQ-index-file-split-zero),
	// and fails with ErrCorrupt when bitmaps are non-empty.
	zeroLinkWire, err := Encode(idx, EncodeOptions{
		ExtraExtensions: []Extension{
			LinkExtension{SharedID: object.ID{}, DeleteBitmap: ewah.New(), ReplaceBitmap: ewah.New()},
		},
	})
	if err != nil {
		t.Fatalf("Encode zero-link: %v", err)
	}
	decZeroLink, err := Decode(zeroLinkWire, DecodeOptions{Format: object.SHA1, File: "index"})
	if err != nil {
		t.Fatalf("Decode zero-link: %v", err)
	}
	if !decZeroLink.EqualValue(idx) {
		t.Fatalf("decZeroLink != idx")
	}

	nonEmptyBM, _ := ewah.FromPositions(0)
	badZeroLinkWire, err := Encode(idx, EncodeOptions{
		ExtraExtensions: []Extension{
			LinkExtension{SharedID: object.ID{}, DeleteBitmap: nonEmptyBM, ReplaceBitmap: ewah.New()},
		},
	})
	if err != nil {
		t.Fatalf("Encode badZeroLink: %v", err)
	}
	if _, err := Decode(badZeroLinkWire, DecodeOptions{Format: object.SHA1, File: "index"}); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for non-empty delete bitmap on zero-SharedID link, got %v", err)
	}
}

type collisionSeededHasher struct {
	inner     *object.RawHasher
	attackPDF []byte
}

func (h *collisionSeededHasher) Write([]byte) (int, error) {
	return 0, nil
}

func (h *collisionSeededHasher) SumID() (object.ID, error) {
	_, _ = h.inner.Write(h.attackPDF)
	return h.inner.SumID()
}

func TestWireSHA1CollisionDetection(t *testing.T) {
	t.Parallel()

	shattered1, err := base64.StdEncoding.DecodeString(
		"JVBERi0xLjMKJeLjz9MKCgoxIDAgb2JqCjw8L1dpZHRoIDIgMCBSL0hlaWdodCAzIDAgUi9UeXBlIDQgMCBSL1N1YnR5cGUgNSAwIFIvRmlsdGVyIDYgMCBSL0NvbG9yU3BhY2UgNyAwIFIvTGVuZ3RoIDggMCBSL0JpdHNQZXJDb21wb25lbnQgOD4+CnN0cmVhbQr/2P/+ACRTSEEtMSBpcyBkZWFkISEhISGFL+wJIzl1nDmxocY8TJfh//4Bc0bckWa2fhGPApq2IbJWD/nKZ8yox/hbqEx5AwwrPeIY+G2zqQkB1d9FwU8m/t+z3DjpasIv571yjw5FvOBG0jxXD+sUE5i7VS71oKgr4zH+pIA3uLXXHw4zLt+TrDUA603cDezBqGR5DHgsdiFWYN0wl5HQa9CvP5jNpLxGKbE=",
	)
	if err != nil {
		t.Fatalf("DecodeString(shattered1): %v", err)
	}

	makeCollisionHasher := func(format object.Format) (rawHasher, error) {
		rh, hErr := object.NewRawHasher(format)
		if hErr != nil {
			return nil, hErr
		}
		return &collisionSeededHasher{inner: rh, attackPDF: shattered1}, nil
	}

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})

	// Encode propagates *object.CollisionDetectedError directly when SHA-1DC detects a collision.
	_, encErr := Encode(idx, EncodeOptions{
		ExtraExtensions: []Extension{
			RawExtension{Sig: ExtensionSignatureFromBytes([4]byte{'C', 'O', 'L', 'L'}), Payload: shattered1},
		},
		newRawHasher: makeCollisionHasher,
	})
	if !errors.Is(encErr, object.ErrCollisionDetected) {
		t.Fatalf("Encode: expected object.ErrCollisionDetected, got %v", encErr)
	}

	// Normal Encode/Decode with ExtraExtensions containing shattered1 (after DIRC header) round-trips cleanly.
	validWire, err := Encode(idx, EncodeOptions{
		ExtraExtensions: []Extension{
			RawExtension{Sig: ExtensionSignatureFromBytes([4]byte{'C', 'O', 'L', 'L'}), Payload: shattered1},
		},
	})
	if err != nil {
		t.Fatalf("Encode(validWire): %v", err)
	}
	if _, err := Decode(validWire, DecodeOptions{Format: object.SHA1}); err != nil {
		t.Fatalf("Decode(validWire): %v", err)
	}

	// Decode wraps *object.CollisionDetectedError inside *index.CorruptError at trailerOffset.
	_, decErr := Decode(validWire, DecodeOptions{
		Format:       object.SHA1,
		File:         "index",
		newRawHasher: makeCollisionHasher,
	})
	if !errors.Is(decErr, index.ErrCorrupt) || !errors.Is(decErr, object.ErrCollisionDetected) {
		t.Fatalf("Decode: expected both index.ErrCorrupt and object.ErrCollisionDetected, got %v", decErr)
	}
	var ce *index.CorruptError
	if !errors.As(decErr, &ce) || ce.File != "index" || ce.Offset != int64(len(validWire)-20) {
		t.Fatalf("Decode CorruptError = %+v, want File=\"index\" Offset=%d", ce, len(validWire)-20)
	}
}

func TestRapidWireEncodeDecodeRoundTrip(t *testing.T) {
	t.Parallel()

	id1 := mustID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustID(t, object.SHA1, "2222222222222222222222222222222222222222")

	rapid.Check(t, func(t *rapid.T) {
		idx := index.New(object.SHA1)
		paths := []string{"a/b.txt", "a/c.txt", "d.txt", "e/f/g.sh"}
		for _, p := range paths {
			if !rapid.Bool().Draw(t, "present_"+p) {
				continue
			}
			oid := id1
			if rapid.Bool().Draw(t, "oid_"+p) {
				oid = id2
			}
			flags := index.Flags{
				AssumeValid:  rapid.Bool().Draw(t, "av_"+p),
				IntentToAdd:  rapid.Bool().Draw(t, "ita_"+p),
				SkipWorktree: rapid.Bool().Draw(t, "sw_"+p),
			}
			_, err := idx.SetWithOptions(index.Entry{
				Path:  p,
				Mode:  object.ModeRegular,
				ID:    oid,
				Stage: index.StageMerged,
				Flags: flags,
				Stat: index.Stat{
					MTimeSec: rapid.Uint32().Draw(t, "mtime_"+p),
					Size:     rapid.Uint32().Draw(t, "size_"+p),
				},
			}, index.SetOptions{KeepStat: true})
			if err != nil {
				t.Fatalf("SetWithOptions: %v", err)
			}
		}
		reqVer := rapid.SampledFrom([]uint32{2, 3, 4}).Draw(t, "ver")
		skipHash := rapid.Bool().Draw(t, "skipHash")
		wireBytes, err := Encode(idx, EncodeOptions{Version: reqVer, SkipHash: skipHash})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		dec, err := Decode(wireBytes, DecodeOptions{Format: object.SHA1})
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if !dec.EqualValue(idx) {
			t.Fatalf("decoded != original")
		}
	})
}

func TestDecodeAndExtensionsRequireValidObjectFormat(t *testing.T) {
	t.Parallel()

	wire, err := Encode(index.New(object.SHA256), EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(wire, DecodeOptions{}); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("Decode(FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, _, err := DecodeSplit(wire, DecodeOptions{Format: object.Format(99)}); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("DecodeSplit(Format(99)) = %v, want ErrInvalidOption", err)
	}
	if _, err := (LinkExtension{}).EncodeExtension(object.FormatUnset); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("LinkExtension.EncodeExtension(FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, err := DecodeLinkExtension(nil, object.FormatUnset, 0); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("DecodeLinkExtension(FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, err := (EndOfIndexEntryExtension{}).EncodeExtension(object.FormatUnset); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("EndOfIndexEntryExtension.EncodeExtension(FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, err := DecodeEndOfIndexEntries(nil, object.FormatUnset, 0); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("DecodeEndOfIndexEntries(FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, err := (UntrackedCacheExtension{}).EncodeExtension(object.FormatUnset); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("UntrackedCacheExtension.EncodeExtension(FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, err := DecodeUntrackedCache(nil, object.FormatUnset, 0); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("DecodeUntrackedCache(FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, err := EncodeSplit(&SplitDelta{}, EncodeOptions{}); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("EncodeSplit(empty SplitDelta with FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, err := MergeSplit(nil, &SplitDelta{}, nil); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("MergeSplit(empty SplitDelta with FormatUnset) = %v, want ErrInvalidOption", err)
	}
	if _, err := Encode(&index.Index{}, EncodeOptions{}); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("Encode(&index.Index{}) = %v, want ErrInvalidOption", err)
	}
	if _, _, _, err := Split(&index.Index{}, EncodeOptions{}); !errors.Is(err, index.ErrInvalidOption) {
		t.Fatalf("Split(&index.Index{}) = %v, want ErrInvalidOption", err)
	}
}

func FuzzDecodeWireAndSplit(f *testing.F) {
	seedIdx := index.New(object.SHA1)
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	_ = seedIdx.Set(index.Entry{Path: "a/b.txt", Mode: object.ModeRegular, ID: id1, Stage: index.StageMerged})
	if v2, err := Encode(seedIdx, EncodeOptions{Version: 2}); err == nil {
		f.Add(v2, false)
	}
	if v4, err := Encode(seedIdx, EncodeOptions{Version: 4}); err == nil {
		f.Add(v4, false)
	}
	f.Add([]byte("DIRC\x00\x00\x00\x02\x00\x00\x00\x00"), true)

	f.Fuzz(func(_ *testing.T, data []byte, sha256 bool) {
		if len(data) > 1<<18 {
			return
		}
		format := object.SHA1
		if sha256 {
			format = object.SHA256
		}
		_, _ = Decode(data, DecodeOptions{Format: format, RetainUnknownOptional: true})
		_, _ = Decode(data, DecodeOptions{Format: format, RetainUnknownOptional: false})
		_, _, _ = DecodeSplit(data, DecodeOptions{Format: format, RetainUnknownOptional: true})
	})
}
