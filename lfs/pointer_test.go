package lfs_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPointerParseEncodeRecognitionAndBoundaries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-recognition",
		"REQ-lfs-empty",
		"REQ-lfs-text",
		"REQ-lfs-order",
		"REQ-lfs-version",
		"REQ-lfs-oid",
		"REQ-lfs-size",
		"REQ-lfs-extension-parse",
		"REQ-lfs-extension-data",
		"REQ-lfs-write",
		"REQ-lfs-write-empty",
		"REQ-lfs-codec-failure",
		"REQ-lfs-hash-domain",
	)

	// 1. Empty 0-byte pointer (`REQ-lfs-empty`, `REQ-lfs-write-empty`).
	emptyPtr, err := lfs.ParsePointer(nil)
	if err != nil {
		t.Fatalf("ParsePointer(nil): %v", err)
	}
	if !emptyPtr.IsZeroSize() || !emptyPtr.OID().IsEmptyPayload() || !emptyPtr.Canonical() || len(emptyPtr.Extensions()) != 0 {
		t.Fatalf("unexpected empty pointer: %+v", emptyPtr)
	}
	encEmpty, err := lfs.EncodePointer(lfs.EmptyPayloadOID(), 0, nil)
	if err != nil || len(encEmpty) != 0 {
		t.Fatalf("EncodePointer(0) = (%q, %v), want empty bytes", encEmpty, err)
	}
	if _, ok := lfs.RecognizePointer(nil); !ok {
		t.Fatalf("RecognizePointer(nil) = false, want true")
	}

	// 2. Canonical positive-size pointer with extensions.
	payloadPair, err := lfs.HashBytes([]byte("hello lfs world\n"))
	if err != nil {
		t.Fatal(err)
	}
	ext0OID := lfs.MustParseOID(strings.Repeat("01", 32))
	ext2OID := lfs.MustParseOID(strings.Repeat("ab", 32))
	canonBytes, err := lfs.EncodePointer(payloadPair.OID, payloadPair.Size, []lfs.ExtensionRecord{
		{Priority: 2, Name: "second-ext.v1", InputOID: ext2OID},
		{Priority: 0, Name: "first_ext", InputOID: ext0OID},
	})
	if err != nil {
		t.Fatalf("EncodePointer: %v", err)
	}
	parsedCanon, err := lfs.ParsePointer(canonBytes)
	if err != nil {
		t.Fatalf("ParsePointer(canon): %v", err)
	}
	if !parsedCanon.Canonical() || parsedCanon.Pair() != payloadPair {
		t.Fatalf("expected canonical pointer matching %+v, got canon=%v pair=%+v", payloadPair, parsedCanon.Canonical(), parsedCanon.Pair())
	}
	exts := parsedCanon.Extensions()
	if len(exts) != 2 || exts[0].Priority != 0 || exts[0].Name != "first_ext" || exts[1].Priority != 2 || exts[1].Name != "second-ext.v1" {
		t.Fatalf("unexpected parsed extensions: %+v", exts)
	}

	// 3. Noncanonical legacy versions, CRLF, outer Unicode whitespace, blank lines, `+0042`, `-0`, and repeated identical ext key taking last value!
	for _, ver := range []string{lfs.VersionHawserV1, lfs.VersionGitMediaV2} {
		rawNonCanon := "\u00a0\r\n" +
			"ext-1-foo.bar sha256:" + strings.Repeat("11", 32) + "\r\n" +
			"version " + ver + "\r\n\r\n" +
			"ext-1-foo.bar sha256:" + strings.Repeat("22", 32) + "\r\n" +
			"oid sha256:" + payloadPair.OID.Hex() + "\r\n" +
			"size +00016\t\n"
		p, pErr := lfs.ParsePointer([]byte(rawNonCanon))
		if pErr != nil {
			t.Fatalf("ParsePointer(noncanon %s): %v", ver, pErr)
		}
		if p.Canonical() || p.Version() != ver || p.Size() != 16 || !bytes.Equal(p.RawBytes(), []byte(rawNonCanon)) {
			t.Fatalf("unexpected noncanonical pointer metadata: canon=%v ver=%q size=%d", p.Canonical(), p.Version(), p.Size())
		}
		gotExts := p.Extensions()
		if len(gotExts) != 1 || gotExts[0].InputOID.Hex() != strings.Repeat("22", 32) {
			t.Fatalf("repeated identical ext key should keep last value, got %+v", gotExts)
		}
	}

	// Textual `-0` size pointer is accepted (`REQ-lfs-size`) and noncanonical (`REQ-lfs-write-empty`).
	negZeroRaw := fmt.Sprintf("version %s\noid %s\nsize -00\n", lfs.VersionSpecV1, lfs.EmptyPayloadOID().Prefixed())
	negZeroPtr, err := lfs.ParsePointer([]byte(negZeroRaw))
	if err != nil || !negZeroPtr.IsZeroSize() || negZeroPtr.Canonical() {
		t.Fatalf("ParsePointer(-00) = (%+v, %v)", negZeroPtr, err)
	}

	// Max int64 size (`9223372036854775807`) parses cleanly in the pointer grammar (`REQ-lfs-size`),
	// while storage validation rejects `>= 2^61` as `ErrInvalidOptions` (`REQ-lfs-hash-domain`)!
	maxSizeRaw := fmt.Sprintf("version %s\noid sha256:%s\nsize %d\n", lfs.VersionSpecV1, payloadPair.OID.Hex(), int64(math.MaxInt64))
	maxSizePtr, err := lfs.ParsePointer([]byte(maxSizeRaw))
	if err != nil || maxSizePtr.Size() != math.MaxInt64 {
		t.Fatalf("ParsePointer(MaxInt64) = (%+v, %v)", maxSizePtr, err)
	}
	if sErr := maxSizePtr.Pair().ValidateForStorage("put"); !errors.Is(sErr, lfs.ErrInvalidOptions) {
		t.Fatalf("ValidateForStorage(MaxInt64) = %v, want ErrInvalidOptions", sErr)
	}
	okBoundaryPair := lfs.PayloadPair{OID: payloadPair.OID, Size: lfs.MaxPayloadHashDomainBytes}
	if sErr := okBoundaryPair.ValidateForStorage("put"); sErr != nil {
		t.Fatalf("ValidateForStorage(2^61 - 1) = %v, want nil", sErr)
	}
	overBoundaryPair := lfs.PayloadPair{OID: payloadPair.OID, Size: lfs.MaxPayloadHashDomainBytes + 1}
	if sErr := overBoundaryPair.ValidateForStorage("put"); !errors.Is(sErr, lfs.ErrInvalidOptions) {
		t.Fatalf("ValidateForStorage(2^61) = %v, want ErrInvalidOptions", sErr)
	}

	// 4. Invalid pointer cases must fail with `*InvalidPointerError` (`ErrInvalidPointer`) on ParsePointer
	//    and return `false` on RecognizePointer (including valid prefix >= 1024 bytes!).
	oversizedWithValidPrefix := append(bytes.Clone(canonBytes), bytes.Repeat([]byte(" "), lfs.MaxPointerBytes)...)
	badInputs := [][]byte{
		oversizedWithValidPrefix,
		bytes.Repeat([]byte("a"), lfs.MaxPointerBytes),
		{0xff, 0xfe}, // invalid UTF-8
		[]byte("   \n\t  "),
		[]byte(fmt.Sprintf("oid sha256:%s\nversion %s\nsize 10\n", payloadPair.OID.Hex(), lfs.VersionSpecV1)), // wrong key order
		[]byte(fmt.Sprintf("version https://example.com/spec/v1\noid sha256:%s\nsize 10\n", payloadPair.OID.Hex())),
		[]byte(fmt.Sprintf("version %s\noid sha256:%s\nsize 10\nextra val\n", lfs.VersionSpecV1, payloadPair.OID.Hex())),
		[]byte(fmt.Sprintf("version %s\noid sha256:%s\nsize 10\next-0-late sha256:%s\n", lfs.VersionSpecV1, payloadPair.OID.Hex(), ext0OID.Hex())),                                // ext after size
		[]byte(fmt.Sprintf("version %s\next-0-a sha256:%s\next-0-b sha256:%s\noid sha256:%s\nsize 10\n", lfs.VersionSpecV1, ext0OID.Hex(), ext2OID.Hex(), payloadPair.OID.Hex())), // conflicting priority 0
		[]byte(fmt.Sprintf("version %s\next-0--bad sha256:%s\noid sha256:%s\nsize 10\n", lfs.VersionSpecV1, ext0OID.Hex(), payloadPair.OID.Hex())),
		[]byte(fmt.Sprintf("version %s\noid sha256:%s\nsize -1\n", lfs.VersionSpecV1, payloadPair.OID.Hex())),
		[]byte(fmt.Sprintf("version %s\noid sha256:%s\nsize 9223372036854775808\n", lfs.VersionSpecV1, payloadPair.OID.Hex())),
		[]byte(fmt.Sprintf("version %s\noid sha256:%s\nsize  10\n", lfs.VersionSpecV1, payloadPair.OID.Hex())), // leading value space
		[]byte(fmt.Sprintf("version %s\noid sha256:%s\n", lfs.VersionSpecV1, strings.ToUpper(payloadPair.OID.Hex()))),
		[]byte(fmt.Sprintf("version %s\nunknown 1\noid sha256:%s\nsize 10\n", lfs.VersionSpecV1, payloadPair.OID.Hex())),
	}
	for i, bad := range badInputs {
		if _, ok := lfs.RecognizePointer(bad); ok {
			t.Fatalf("case %d: RecognizePointer unexpectedly accepted %q", i, bad)
		}
		_, err := lfs.ParsePointer(bad)
		var invErr *lfs.InvalidPointerError
		if !errors.Is(err, lfs.ErrInvalidPointer) || !errors.As(err, &invErr) {
			t.Fatalf("case %d: ParsePointer(%q) = %v, want *InvalidPointerError", i, bad, err)
		}
	}

	// Oversized EncodePointer (>= 1024 bytes) fails with ErrInvalidPointer (`REQ-lfs-write`).
	var hugeExts []lfs.ExtensionRecord
	for p := 0; p < 10; p++ {
		hugeExts = append(hugeExts, lfs.ExtensionRecord{
			Priority: p,
			Name:     fmt.Sprintf("ext_%d_%s", p, strings.Repeat("x", 45)),
			InputOID: ext0OID,
		})
	}
	if _, err := lfs.EncodePointer(payloadPair.OID, 10, hugeExts); !errors.Is(err, lfs.ErrInvalidPointer) {
		t.Fatalf("EncodePointer(>=1024) = %v, want ErrInvalidPointer", err)
	}

	// Zero-size pointer encoding emits 0 bytes even when carrying valid extension records (`REQ-lfs-write-empty`).
	emptyWithExt, err := lfs.EncodePointer(lfs.EmptyPayloadOID(), 0, []lfs.ExtensionRecord{{
		Priority: 0,
		Name:     "drop.all",
		InputOID: ext0OID,
	}})
	if err != nil || len(emptyWithExt) != 0 {
		t.Fatalf("EncodePointer(size=0, exts) = (%q, %v), want empty slice", emptyWithExt, err)
	}
}

func TestPointerCanonicalRoundTripProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-lfs-write", "REQ-lfs-extension-data", "REQ-lfs-recognition")

	rapid.Check(t, func(rt *rapid.T) {
		var rawDigest [32]byte
		for i := range rawDigest {
			rawDigest[i] = rapid.Byte().Draw(rt, fmt.Sprintf("b%d", i))
		}
		oid := lfs.OIDFromBytes(rawDigest)
		size := rapid.Int64Range(1, 1<<50).Draw(rt, "size")
		numExts := rapid.IntRange(0, 4).Draw(rt, "numExts")
		usedPrio := make(map[int]bool)
		var exts []lfs.ExtensionRecord
		for i := 0; i < numExts; i++ {
			prio := rapid.IntRange(0, 9).Draw(rt, fmt.Sprintf("prio_%d", i))
			if usedPrio[prio] {
				continue
			}
			usedPrio[prio] = true
			name := rapid.StringMatching(`[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,12}`).Draw(rt, fmt.Sprintf("name_%d", i))
			var inBytes [32]byte
			inBytes[0] = byte(i + 1)
			exts = append(exts, lfs.ExtensionRecord{
				Priority: prio,
				Name:     name,
				InputOID: lfs.OIDFromBytes(inBytes),
			})
		}

		encoded, err := lfs.EncodePointer(oid, size, exts)
		if err != nil {
			rt.Fatalf("EncodePointer: %v", err)
		}
		if len(encoded) >= lfs.MaxPointerBytes {
			rt.Fatalf("encoded length %d >= %d", len(encoded), lfs.MaxPointerBytes)
		}
		rec, ok := lfs.RecognizePointer(encoded)
		if !ok {
			rt.Fatalf("RecognizePointer failed on canonical output %q", encoded)
		}
		if !rec.Canonical() || rec.OID() != oid || rec.Size() != size || len(rec.Extensions()) != len(exts) {
			rt.Fatalf("round-trip mismatch: got oid=%s size=%d canon=%v exts=%d", rec.OID(), rec.Size(), rec.Canonical(), len(rec.Extensions()))
		}
	})
}
