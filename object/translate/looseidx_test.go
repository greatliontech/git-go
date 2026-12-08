package translate

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func mustTestID(tb testing.TB, format object.Format, seed byte) object.ID {
	tb.Helper()
	raw := bytes.Repeat([]byte{seed}, format.RawSize())
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		tb.Fatalf("IDFromRawBytes(%v, %x): %v", format, seed, err)
	}
	return id
}

func TestLooseObjectIdxCodec(t *testing.T) {
	t.Parallel()

	p1 := Pair{StorageID: mustTestID(t, object.SHA1, 0x31), CompatID: mustTestID(t, object.SHA256, 0xc1)}
	p2 := Pair{StorageID: mustTestID(t, object.SHA1, 0x21), CompatID: mustTestID(t, object.SHA256, 0xc2)}
	sNull, _ := object.SHA1.NullID()
	kNull, _ := object.SHA256.NullID()

	// Unsorted, duplicate, uppercase hex, null-to-null sentinel, and final line without LF (REQ-object-translate-loose-wire, REQ-object-translate-loose-records).
	raw := "# loose-object-idx\n" +
		strings.ToUpper(p1.StorageID.String()) + " " + strings.ToUpper(p1.CompatID.String()) + "\n" +
		sNull.String() + " " + kNull.String() + "\n" +
		p1.StorageID.String() + " " + p1.CompatID.String() + "\n" +
		p2.StorageID.String() + " " + p2.CompatID.String()

	parsed, err := ParseLooseObjectIdx([]byte(raw), object.SHA1, object.SHA256, "objects/loose-object-idx")
	if err != nil {
		t.Fatalf("ParseLooseObjectIdx: %v", err)
	}
	if len(parsed) != 2 || parsed[0] != p2 || parsed[1] != p1 {
		t.Fatalf("unexpected parsed pairs: %+v", parsed)
	}

	formatted, err := FormatLooseObjectIdx(object.SHA1, object.SHA256, parsed)
	if err != nil {
		t.Fatalf("FormatLooseObjectIdx: %v", err)
	}
	reparsed, err := ParseLooseObjectIdx(formatted, object.SHA1, object.SHA256, "objects/loose-object-idx")
	if err != nil || !slices.Equal(parsed, reparsed) {
		t.Fatalf("round-trip mismatch: (%+v, %v)", reparsed, err)
	}

	// FormatLooseObjectIdxAppendLine valid and error checks.
	line, err := FormatLooseObjectIdxAppendLine(object.SHA1, object.SHA256, p1)
	if err != nil || string(line) != p1.StorageID.String()+" "+p1.CompatID.String()+"\n" {
		t.Fatalf("FormatLooseObjectIdxAppendLine = (%q, %v)", string(line), err)
	}
	if _, err := FormatLooseObjectIdxAppendLine(object.FormatUnset, object.SHA256, p1); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("FormatLooseObjectIdxAppendLine(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := FormatLooseObjectIdxAppendLine(object.SHA1, object.SHA1, p1); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("FormatLooseObjectIdxAppendLine(same format) = %v, want ErrFormatMismatch", err)
	}
	if _, err := FormatLooseObjectIdxAppendLine(object.SHA1, object.SHA256, Pair{StorageID: sNull, CompatID: p1.CompatID}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("FormatLooseObjectIdxAppendLine(null ID) = %v, want ErrInvalidLookupArgument", err)
	}
	consts, _ := ConstantPairs(object.SHA1)
	if _, err := FormatLooseObjectIdxAppendLine(object.SHA1, object.SHA256, Pair{StorageID: consts[0].StorageID, CompatID: p1.CompatID}); !errors.Is(err, ErrTranslationConflict) {
		t.Fatalf("FormatLooseObjectIdxAppendLine(constant conflict) = %v, want ErrTranslationConflict", err)
	}

	// Single-null record -> ErrCorrupt.
	singleNull := "# loose-object-idx\n" + sNull.String() + " " + p1.CompatID.String() + "\n"
	if _, err := ParseLooseObjectIdx([]byte(singleNull), object.SHA1, object.SHA256, "idx"); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("single-null err = %v, want ErrCorrupt", err)
	}

	// Missing header -> ErrCorrupt.
	if _, err := ParseLooseObjectIdx([]byte("wrong\n"), object.SHA1, object.SHA256, "idx"); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("missing header err = %v, want ErrCorrupt", err)
	}

	// Conflicting duplicate StorageID -> ErrTranslationConflict.
	conflictText := "# loose-object-idx\n" +
		p1.StorageID.String() + " " + p1.CompatID.String() + "\n" +
		p1.StorageID.String() + " " + p2.CompatID.String() + "\n"
	if _, err := ParseLooseObjectIdx([]byte(conflictText), object.SHA1, object.SHA256, "idx"); !errors.Is(err, ErrTranslationConflict) {
		t.Fatalf("conflicting StorageID record err = %v, want ErrTranslationConflict", err)
	}

	// Isolated duplicate CompatID across distinct StorageIDs -> ErrTranslationConflict.
	pureCompatConflict := "# loose-object-idx\n" +
		p1.StorageID.String() + " " + p1.CompatID.String() + "\n" +
		p2.StorageID.String() + " " + p1.CompatID.String() + "\n"
	if _, err := ParseLooseObjectIdx([]byte(pureCompatConflict), object.SHA1, object.SHA256, "idx"); !errors.Is(err, ErrTranslationConflict) {
		t.Fatalf("pure conflicting CompatID record err = %v, want ErrTranslationConflict", err)
	}

	// Conflicting duplicate CompatID followed by duplicate StorageID preserves input-order precedence.
	compatConflictText := "# loose-object-idx\n" +
		p1.StorageID.String() + " " + p1.CompatID.String() + "\n" +
		p2.StorageID.String() + " " + p1.CompatID.String() + "\n" +
		p1.StorageID.String() + " " + p2.CompatID.String() + "\n"
	_, compatErr := ParseLooseObjectIdx([]byte(compatConflictText), object.SHA1, object.SHA256, "idx")
	var tcErr *TranslationConflictError
	if !errors.As(compatErr, &tcErr) || tcErr.ID != p1.CompatID || tcErr.ExistingStorageID != p1.StorageID || tcErr.ConflictingStorageID != p2.StorageID {
		t.Fatalf("conflicting CompatID record err = %#v (%v), want TranslationConflictError on %s (%s vs %s)", compatErr, compatErr, p1.CompatID, p1.StorageID, p2.StorageID)
	}
}

func FuzzLooseObjectIdxCodec(f *testing.F) {
	p1 := Pair{StorageID: mustTestID(f, object.SHA1, 0x01), CompatID: mustTestID(f, object.SHA256, 0x91)}
	valid, _ := FormatLooseObjectIdx(object.SHA1, object.SHA256, []Pair{p1})
	f.Add(valid)
	f.Add([]byte("# loose-object-idx\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		pairs, err := ParseLooseObjectIdx(data, object.SHA1, object.SHA256, "fuzz-idx")
		if err != nil {
			if !errors.Is(err, object.ErrCorrupt) && !errors.Is(err, ErrTranslationConflict) {
				t.Fatalf("unexpected ParseLooseObjectIdx error: %T (%v)", err, err)
			}
			return
		}
		formatted, fErr := FormatLooseObjectIdx(object.SHA1, object.SHA256, pairs)
		if fErr != nil {
			t.Fatalf("FormatLooseObjectIdx failed: %v", fErr)
		}
		pairs2, pErr := ParseLooseObjectIdx(formatted, object.SHA1, object.SHA256, "fuzz-idx")
		if pErr != nil || !slices.Equal(pairs, pairs2) {
			t.Fatalf("round-trip mismatch: %v", pErr)
		}
	})
}

func isAllZeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func TestLooseObjectIdxRapidProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		storageFmt := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "storageFmt")
		compatFmt, _ := OppositeFormat(storageFmt)
		consts, _ := ConstantPairs(storageFmt)

		usedStorage := map[object.ID]bool{
			consts[0].StorageID: true,
			consts[1].StorageID: true,
		}
		usedCompat := map[object.ID]bool{
			consts[0].CompatID: true,
			consts[1].CompatID: true,
		}

		sRawSize := storageFmt.RawSize()
		cRawSize := compatFmt.RawSize()
		n := rapid.IntRange(0, 16).Draw(rt, "n")
		var basePairs []Pair
		for range n {
			sRaw := rapid.SliceOfN(rapid.Byte(), sRawSize, sRawSize).
				Filter(func(b []byte) bool {
					if isAllZeroBytes(b) {
						return false
					}
					id, err := object.IDFromRawBytes(storageFmt, b)
					return err == nil && !usedStorage[id]
				}).Draw(rt, "storageRaw")
			cRaw := rapid.SliceOfN(rapid.Byte(), cRawSize, cRawSize).
				Filter(func(b []byte) bool {
					if isAllZeroBytes(b) {
						return false
					}
					id, err := object.IDFromRawBytes(compatFmt, b)
					return err == nil && !usedCompat[id]
				}).Draw(rt, "compatRaw")

			sID, _ := object.IDFromRawBytes(storageFmt, sRaw)
			cID, _ := object.IDFromRawBytes(compatFmt, cRaw)
			usedStorage[sID] = true
			usedCompat[cID] = true
			basePairs = append(basePairs, Pair{StorageID: sID, CompatID: cID})
		}

		// Optionally duplicate arbitrary records and permute into unsorted order.
		var unpermuted []Pair
		for _, p := range basePairs {
			unpermuted = append(unpermuted, p)
			if rapid.Bool().Draw(rt, "dup") {
				unpermuted = append(unpermuted, p)
			}
		}
		inputPairs := rapid.Permutation(unpermuted).Draw(rt, "perm")

		want, err := ValidatePairs(storageFmt, compatFmt, inputPairs, "rapid-idx")
		if err != nil {
			rt.Fatalf("ValidatePairs: %v", err)
		}

		encoded, err := FormatLooseObjectIdx(storageFmt, compatFmt, inputPairs)
		if err != nil {
			rt.Fatalf("FormatLooseObjectIdx: %v", err)
		}
		decoded, err := ParseLooseObjectIdx(encoded, storageFmt, compatFmt, "rapid-idx")
		if err != nil {
			rt.Fatalf("ParseLooseObjectIdx: %v", err)
		}
		if !slices.Equal(decoded, want) {
			rt.Fatalf("decoded pairs %v != want %v", decoded, want)
		}

		// Verify FormatLooseObjectIdxAppendLine round-trips on unsorted/duplicated inputs
		// and matches FormatLooseObjectIdx byte-for-byte on canonical sorted pairs.
		var appendStream bytes.Buffer
		appendStream.WriteString(LooseObjectIdxHeader)
		for _, p := range inputPairs {
			line, err := FormatLooseObjectIdxAppendLine(storageFmt, compatFmt, p)
			if err != nil {
				rt.Fatalf("FormatLooseObjectIdxAppendLine(%v): %v", p, err)
			}
			appendStream.Write(line)
		}
		appendDecoded, err := ParseLooseObjectIdx(appendStream.Bytes(), storageFmt, compatFmt, "rapid-append-idx")
		if err != nil {
			rt.Fatalf("ParseLooseObjectIdx(appendStream): %v", err)
		}
		if !slices.Equal(appendDecoded, want) {
			rt.Fatalf("appendDecoded %v != want %v", appendDecoded, want)
		}

		var canonicalStream bytes.Buffer
		canonicalStream.WriteString(LooseObjectIdxHeader)
		for _, p := range want {
			line, err := FormatLooseObjectIdxAppendLine(storageFmt, compatFmt, p)
			if err != nil {
				rt.Fatalf("FormatLooseObjectIdxAppendLine(canonical %v): %v", p, err)
			}
			canonicalStream.Write(line)
		}
		if !bytes.Equal(canonicalStream.Bytes(), encoded) {
			rt.Fatalf("canonical append stream mismatch:\ngot:\n%s\nwant:\n%s", canonicalStream.String(), string(encoded))
		}
	})
}
