package object

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestHashFormats(t *testing.T) {
	f1, err := ParseFormat("sha1")
	if err != nil || f1 != SHA1 {
		t.Fatalf("ParseFormat(sha1) = (%v, %v)", f1, err)
	}
	f2, err := ParseFormat("sha256")
	if err != nil || f2 != SHA256 {
		t.Fatalf("ParseFormat(sha256) = (%v, %v)", f2, err)
	}

	for _, bad := range []string{"", "SHA1", "SHA256", "sha-1", "sha-256", "md5", " sha1", "sha1 "} {
		f, err := ParseFormat(bad)
		if f != FormatUnset || !errors.Is(err, ErrInvalidID) || errors.Is(err, ErrInvalidKind) {
			t.Fatalf("ParseFormat(%q) = (%v, %v), want (FormatUnset, ErrInvalidID)", bad, f, err)
		}
	}

	if FormatUnset.Valid() || FormatUnset.String() != "" || FormatUnset.RawSize() != 0 || FormatUnset.HexSize() != 0 {
		t.Fatalf("FormatUnset metadata unexpected: valid=%v str=%q raw=%d hex=%d",
			FormatUnset.Valid(), FormatUnset.String(), FormatUnset.RawSize(), FormatUnset.HexSize())
	}
	if !SHA1.Valid() || SHA1.String() != "sha1" || SHA1.RawSize() != 20 || SHA1.HexSize() != 40 {
		t.Fatalf("SHA1 metadata unexpected")
	}
	if !SHA256.Valid() || SHA256.String() != "sha256" || SHA256.RawSize() != 32 || SHA256.HexSize() != 64 {
		t.Fatalf("SHA256 metadata unexpected")
	}

	for v := 3; v <= 255; v++ {
		f := Format(v)
		if f.Valid() || f.String() != "unknown" || f.RawSize() != 0 || f.HexSize() != 0 {
			t.Fatalf("Format(%d) metadata unexpected", v)
		}
		if _, err := f.NullID(); !errors.Is(err, ErrInvalidID) {
			t.Fatalf("Format(%d).NullID() = %v, want ErrInvalidID", v, err)
		}
	}
	if _, err := FormatUnset.NullID(); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("FormatUnset.NullID() = %v, want ErrInvalidID", err)
	}

	ctx := context.Background()
	wantSHA1Empty, err := HashObject(ctx, SHA1, KindBlob, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantSHA256Empty, err := HashObject(ctx, SHA256, KindBlob, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if SHA1.EmptyBlobID() != wantSHA1Empty || !IsEmptyBlob(wantSHA1Empty) {
		t.Fatalf("SHA1.EmptyBlobID() = %v, want %v", SHA1.EmptyBlobID(), wantSHA1Empty)
	}
	if SHA256.EmptyBlobID() != wantSHA256Empty || !IsEmptyBlob(wantSHA256Empty) {
		t.Fatalf("SHA256.EmptyBlobID() = %v, want %v", SHA256.EmptyBlobID(), wantSHA256Empty)
	}
	if FormatUnset.EmptyBlobID() != (ID{}) || Format(99).EmptyBlobID() != (ID{}) {
		t.Fatalf("invalid Format.EmptyBlobID() must return zero ID")
	}
	sha1Null, _ := SHA1.NullID()
	if IsEmptyBlob(ID{}) || IsEmptyBlob(sha1Null) {
		t.Fatalf("IsEmptyBlob must reject unset and null IDs")
	}

	wantSHA1EmptyTree, err := HashObject(ctx, SHA1, KindTree, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantSHA256EmptyTree, err := HashObject(ctx, SHA256, KindTree, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if SHA1.EmptyTreeID() != wantSHA1EmptyTree || !IsEmptyTree(wantSHA1EmptyTree) {
		t.Fatalf("SHA1.EmptyTreeID() = %v, want %v", SHA1.EmptyTreeID(), wantSHA1EmptyTree)
	}
	if SHA256.EmptyTreeID() != wantSHA256EmptyTree || !IsEmptyTree(wantSHA256EmptyTree) {
		t.Fatalf("SHA256.EmptyTreeID() = %v, want %v", SHA256.EmptyTreeID(), wantSHA256EmptyTree)
	}
	if FormatUnset.EmptyTreeID() != (ID{}) || Format(99).EmptyTreeID() != (ID{}) {
		t.Fatalf("invalid Format.EmptyTreeID() must return zero ID")
	}
	if IsEmptyTree(ID{}) || IsEmptyTree(sha1Null) || IsEmptyTree(wantSHA1Empty) {
		t.Fatalf("IsEmptyTree must reject unset, null, and non-tree IDs")
	}

	if SHA1.HashAlgorithmID() != 1 || SHA256.HashAlgorithmID() != 2 || FormatUnset.HashAlgorithmID() != 0 || Format(99).HashAlgorithmID() != 0 {
		t.Fatalf("Format.HashAlgorithmID() mismatch")
	}
	if alg1, err := HashAlgorithmID(SHA1); err != nil || alg1 != 1 {
		t.Fatalf("HashAlgorithmID(SHA1) = (%d, %v), want (1, nil)", alg1, err)
	}
	if alg2, err := HashAlgorithmID(SHA256); err != nil || alg2 != 2 {
		t.Fatalf("HashAlgorithmID(SHA256) = (%d, %v), want (2, nil)", alg2, err)
	}
	for _, badFmt := range []Format{FormatUnset, Format(3), Format(255)} {
		if alg, err := HashAlgorithmID(badFmt); alg != 0 || !errors.Is(err, ErrInvalidID) {
			t.Fatalf("HashAlgorithmID(%d) = (%d, %v), want (0, ErrInvalidID)", badFmt, alg, err)
		}
	}
	if f, ok := FormatFromHashAlgorithmID(1); !ok || f != SHA1 {
		t.Fatalf("FormatFromHashAlgorithmID(1) = (%v, %v), want (SHA1, true)", f, ok)
	}
	if f, ok := FormatFromHashAlgorithmID(2); !ok || f != SHA256 {
		t.Fatalf("FormatFromHashAlgorithmID(2) = (%v, %v), want (SHA256, true)", f, ok)
	}
	for _, badAlg := range []uint32{0, 3, 0xffffffff} {
		if f, ok := FormatFromHashAlgorithmID(badAlg); ok || f != FormatUnset {
			t.Fatalf("FormatFromHashAlgorithmID(%d) = (%v, %v), want (FormatUnset, false)", badAlg, f, ok)
		}
	}
}

func TestIDZeroValueUnsetAndNullSemantics(t *testing.T) {
	var unset ID
	if unset.IsSet() {
		t.Fatal("unset ID must report !IsSet()")
	}
	if unset.IsNull() {
		t.Fatal("unset ID must report !IsNull()")
	}
	if !unset.IsAbsent() {
		t.Fatal("unset ID must report IsAbsent()")
	}
	if unset.Format() != FormatUnset {
		t.Fatalf("unset.Format() = %v, want FormatUnset", unset.Format())
	}
	if unset.String() != "" {
		t.Fatalf("unset.String() = %q, want empty", unset.String())
	}
	if unset.RawBytes() != nil {
		t.Fatalf("unset.RawBytes() = %v, want nil", unset.RawBytes())
	}
	if got := unset.AppendRawBytes(nil); got != nil {
		t.Fatalf("unset.AppendRawBytes(nil) = %v, want nil", got)
	}
	prefix := []byte{0xde, 0xad}
	if got := unset.AppendRawBytes(prefix); !bytes.Equal(got, prefix) {
		t.Fatalf("unset.AppendRawBytes(prefix) = %x, want %x", got, prefix)
	}

	sha1Null, err := SHA1.NullID()
	if err != nil {
		t.Fatalf("SHA1.NullID() failed: %v", err)
	}
	sha256Null, err := SHA256.NullID()
	if err != nil {
		t.Fatalf("SHA256.NullID() failed: %v", err)
	}

	for _, tc := range []struct {
		format Format
		nullID ID
		hexLen int
		rawLen int
	}{
		{SHA1, sha1Null, 40, 20},
		{SHA256, sha256Null, 64, 32},
	} {
		if !tc.nullID.IsSet() || !tc.nullID.IsNull() || !tc.nullID.IsAbsent() {
			t.Fatalf("%s nullID state flags: set=%v null=%v absent=%v",
				tc.format, tc.nullID.IsSet(), tc.nullID.IsNull(), tc.nullID.IsAbsent())
		}
		if tc.nullID.Format() != tc.format {
			t.Fatalf("%s nullID.Format() = %v", tc.format, tc.nullID.Format())
		}
		zerosHex := strings.Repeat("0", tc.hexLen)
		parsedNull, err := ParseID(tc.format, zerosHex)
		if err != nil || parsedNull != tc.nullID || !parsedNull.IsSet() || !parsedNull.IsNull() {
			t.Fatalf("ParseID(%s, zeros) = (%v, %v)", tc.format, parsedNull, err)
		}
		fromRawNull, err := IDFromRawBytes(tc.format, make([]byte, tc.rawLen))
		if err != nil || fromRawNull != tc.nullID || !fromRawNull.IsSet() || !fromRawNull.IsNull() {
			t.Fatalf("IDFromRawBytes(%s, zeros) = (%v, %v)", tc.format, fromRawNull, err)
		}
		if gotHex := tc.nullID.String(); gotHex != zerosHex {
			t.Fatalf("%s nullID.String() = %q, want %q", tc.format, gotHex, zerosHex)
		}
		if !bytes.Equal(tc.nullID.RawBytes(), make([]byte, tc.rawLen)) {
			t.Fatalf("%s nullID.RawBytes() = %x", tc.format, tc.nullID.RawBytes())
		}
	}

	if unset == sha1Null || unset == sha256Null || sha1Null == sha256Null {
		t.Fatal("unset, sha1Null, and sha256Null must be pairwise unequal")
	}
}

func TestIDParseDecodeAndAccessors(t *testing.T) {
	const sha1Upper = "E69DE29BB2D1D6434B8B29AE775AD8C2E48C5391"
	const sha1Lower = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	const sha256Mixed = "473A0F4C3BE8A93681A267E3B1E9A7DCDA1185436fe141f7749120a303721813"
	const sha256Lower = "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813"

	id1, err := ParseID(SHA1, sha1Upper)
	if err != nil {
		t.Fatalf("ParseID(sha1Upper) failed: %v", err)
	}
	id1FromBytes, err := ParseIDBytes(SHA1, []byte(sha1Lower))
	if err != nil || id1 != id1FromBytes {
		t.Fatalf("ParseIDBytes(sha1Lower) = (%v, %v), want equal to id1", id1FromBytes, err)
	}
	if !id1.IsSet() || id1.IsNull() || id1.IsAbsent() || id1.Format() != SHA1 {
		t.Fatalf("id1 state flags unexpected: set=%v null=%v absent=%v format=%v",
			id1.IsSet(), id1.IsNull(), id1.IsAbsent(), id1.Format())
	}
	if id1.String() != sha1Lower {
		t.Fatalf("id1.String() = %q, want %q", id1.String(), sha1Lower)
	}

	id2, err := ParseID(SHA256, sha256Mixed)
	if err != nil {
		t.Fatalf("ParseID(sha256Mixed) failed: %v", err)
	}
	if id2.String() != sha256Lower {
		t.Fatalf("id2.String() = %q, want %q", id2.String(), sha256Lower)
	}

	raw1, err := hex.DecodeString(sha1Lower)
	if err != nil {
		t.Fatal(err)
	}
	rawCopy := slices.Clone(raw1)
	decoded1, err := IDFromRawBytes(SHA1, rawCopy)
	if err != nil || decoded1 != id1 {
		t.Fatalf("IDFromRawBytes(sha1) = (%v, %v), want %v", decoded1, err, id1)
	}
	rawCopy[0] ^= 0xff
	if decoded1 != id1 {
		t.Fatal("mutating input slice after IDFromRawBytes altered ID")
	}

	rawSlice := decoded1.RawBytes()
	if !bytes.Equal(rawSlice, raw1) {
		t.Fatalf("decoded1.RawBytes() = %x, want %x", rawSlice, raw1)
	}
	rawSlice[0] ^= 0xff
	if !bytes.Equal(decoded1.RawBytes(), raw1) {
		t.Fatal("mutating slice returned by RawBytes() altered ID")
	}
	appended1 := decoded1.AppendRawBytes([]byte("pfx:"))
	if !bytes.Equal(appended1, append([]byte("pfx:"), raw1...)) {
		t.Fatalf("decoded1.AppendRawBytes(pfx) = %x, want pfx+%x", appended1, raw1)
	}
	appended1[4] ^= 0xff
	if !bytes.Equal(decoded1.AppendRawBytes(nil), raw1) {
		t.Fatal("mutating slice returned by AppendRawBytes() altered ID")
	}

	badChars := []byte{'/', ':', '@', 'G', '`', 'g', ' ', '\t', '\n', 0x00, 0xff}
	for _, badChar := range badChars {
		for pos := 0; pos < 40; pos++ {
			buf := []byte(sha1Lower)
			buf[pos] = badChar
			_, err := ParseID(SHA1, string(buf))
			if !errors.Is(err, ErrInvalidID) {
				t.Fatalf("ParseID accepted invalid char 0x%02x at pos %d", badChar, pos)
			}
			if got := err.Error(); got != "invalid sha1 object id" {
				t.Fatalf("InvalidIDError.Error() = %q, want \"invalid sha1 object id\"", got)
			}
		}
	}

	if _, err := ParseID(FormatUnset, ""); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ParseID(FormatUnset, empty) = %v, want ErrInvalidID", err)
	}
	if _, err := ParseID(FormatUnset, sha1Lower); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ParseID(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := ParseID(SHA1, sha1Lower[:38]); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ParseID(38 chars) = %v, want ErrInvalidID", err)
	}
	if _, err := ParseID(SHA1, sha1Lower[:39]); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ParseID(39 chars) = %v, want ErrInvalidID", err)
	}
	if _, err := ParseID(SHA1, sha1Lower+"0"); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ParseID(41 chars) = %v, want ErrInvalidID", err)
	}
	if _, err := ParseID(SHA1, " "+sha1Lower[:39]); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ParseID(leading space) = %v, want ErrInvalidID", err)
	}
	if _, err := IDFromRawBytes(FormatUnset, nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("IDFromRawBytes(FormatUnset, nil) = %v, want ErrInvalidID", err)
	}
	if _, err := IDFromRawBytes(FormatUnset, raw1); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("IDFromRawBytes(FormatUnset) = %v, want ErrInvalidID", err)
	}
	if _, err := IDFromRawBytes(SHA1, raw1[:19]); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("IDFromRawBytes(19 bytes) = %v, want ErrInvalidID", err)
	}
	if _, err := IDFromRawBytes(SHA1, append(slices.Clone(raw1), 0)); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("IDFromRawBytes(21 bytes) = %v, want ErrInvalidID", err)
	}
}

func TestIDOrder(t *testing.T) {
	var unset ID
	sha1Null, _ := SHA1.NullID()
	sha1Low, _ := IDFromRawBytes(SHA1, append([]byte{0x00, 0x01}, make([]byte, 18)...))
	sha1HighByte, _ := IDFromRawBytes(SHA1, append([]byte{0x80, 0x00}, make([]byte, 18)...))
	sha1Max, _ := IDFromRawBytes(SHA1, bytes.Repeat([]byte{0xff}, 20))
	sha256Null, _ := SHA256.NullID()
	sha256Low, _ := IDFromRawBytes(SHA256, append([]byte{0x00, 0x01}, make([]byte, 30)...))
	sha256HighByte, _ := IDFromRawBytes(SHA256, append([]byte{0x80, 0x00}, make([]byte, 30)...))
	sha256Max, _ := IDFromRawBytes(SHA256, bytes.Repeat([]byte{0xff}, 32))

	ordered := []ID{
		unset,
		sha1Null,
		sha1Low,
		sha1HighByte,
		sha1Max,
		sha256Null,
		sha256Low,
		sha256HighByte,
		sha256Max,
	}

	for i := range ordered {
		for j := range ordered {
			got := CompareID(ordered[i], ordered[j])
			var want int
			switch {
			case i < j:
				want = -1
			case i > j:
				want = 1
			default:
				want = 0
			}
			if got != want {
				t.Fatalf("CompareID(ordered[%d], ordered[%d]) = %d, want %d", i, j, got, want)
			}
		}
	}
}

func TestIDProperties(t *testing.T) {
	state := uint64(0x6769745f676f5f31)
	nextByte := func() byte {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		return byte(z ^ (z >> 31))
	}

	var population []ID
	population = append(population, ID{})
	s1Null, _ := SHA1.NullID()
	s256Null, _ := SHA256.NullID()
	population = append(population, s1Null, s256Null)

	for i := 0; i < 200; i++ {
		format := SHA1
		if i%2 == 1 {
			format = SHA256
		}
		raw := make([]byte, format.RawSize())
		for b := range raw {
			raw[b] = nextByte()
		}
		idFromBytes, err := IDFromRawBytes(format, raw)
		if err != nil {
			t.Fatalf("IDFromRawBytes failed: %v", err)
		}
		hexText := idFromBytes.String()
		if len(hexText) != format.HexSize() || hexText != strings.ToLower(hexText) {
			t.Fatalf("invalid String() output %q", hexText)
		}
		idFromLower, err := ParseID(format, hexText)
		if err != nil || idFromLower != idFromBytes {
			t.Fatalf("ParseID(lower) round-trip mismatch: %v vs %v", idFromLower, idFromBytes)
		}
		idFromUpper, err := ParseID(format, strings.ToUpper(hexText))
		if err != nil || idFromUpper != idFromBytes {
			t.Fatalf("ParseID(upper) round-trip mismatch: %v vs %v", idFromUpper, idFromBytes)
		}
		gotBytes := idFromBytes.RawBytes()
		if !bytes.Equal(gotBytes, raw) {
			t.Fatalf("RawBytes() round-trip mismatch: %x vs %x", gotBytes, raw)
		}
		population = append(population, idFromBytes)
	}

	slices.SortFunc(population, CompareID)
	for i := range population {
		if population[i].Compare(population[i]) != 0 {
			t.Fatalf("irreflexive Compare at %d", i)
		}
		for j := range population {
			c1 := population[i].Compare(population[j])
			c2 := population[j].Compare(population[i])
			if c1 != -c2 {
				t.Fatalf("antisymmetry violated for (%d, %d): %d vs %d", i, j, c1, c2)
			}
			if (c1 == 0) != (population[i] == population[j]) {
				t.Fatalf("Compare == 0 disagreed with == for (%d, %d)", i, j)
			}
			if i < j && c1 > 0 {
				t.Fatalf("sorted order violated at (%d, %d)", i, j)
			}
		}
	}
}

func FuzzIDValueInvariantsAndTotalOrder(f *testing.F) {
	f.Add(uint8(0), make([]byte, 0), uint8(0), make([]byte, 0))
	f.Add(uint8(1), make([]byte, 20), uint8(2), make([]byte, 32))
	f.Add(uint8(1), bytes.Repeat([]byte{0x01}, 20), uint8(1), bytes.Repeat([]byte{0x80}, 20))
	f.Add(uint8(2), bytes.Repeat([]byte{0x01}, 32), uint8(2), bytes.Repeat([]byte{0xff}, 32))

	makeID := func(t *testing.T, tag uint8, raw []byte) (ID, Format, []byte) {
		switch tag % 3 {
		case 0:
			return ID{}, FormatUnset, nil
		case 1:
			buf := make([]byte, SHA1.RawSize())
			copy(buf, raw)
			id, err := IDFromRawBytes(SHA1, buf)
			if err != nil {
				t.Fatalf("IDFromRawBytes(SHA1) failed: %v", err)
			}
			return id, SHA1, buf
		default:
			buf := make([]byte, SHA256.RawSize())
			copy(buf, raw)
			id, err := IDFromRawBytes(SHA256, buf)
			if err != nil {
				t.Fatalf("IDFromRawBytes(SHA256) failed: %v", err)
			}
			return id, SHA256, buf
		}
	}

	f.Fuzz(func(t *testing.T, tagA uint8, rawA []byte, tagB uint8, rawB []byte) {
		var zero ID
		if zero.Format() != FormatUnset || zero.IsSet() || zero.IsNull() || !zero.IsAbsent() {
			t.Fatalf("zero ID violated unset invariant: format=%v set=%v null=%v absent=%v",
				zero.Format(), zero.IsSet(), zero.IsNull(), zero.IsAbsent())
		}

		a, fmtA, bytesA := makeID(t, tagA, rawA)
		b, fmtB, bytesB := makeID(t, tagB, rawB)

		for _, item := range []struct {
			id  ID
			fmt Format
			raw []byte
		}{
			{a, fmtA, bytesA},
			{b, fmtB, bytesB},
		} {
			if item.fmt == FormatUnset {
				if item.id != zero || item.id.IsSet() || item.id.IsNull() || !item.id.IsAbsent() {
					t.Fatalf("unset ID state mismatch: %+v", item.id)
				}
			} else {
				allZero := bytes.Equal(item.raw, make([]byte, item.fmt.RawSize()))
				if !item.id.IsSet() || item.id.IsNull() != allZero || item.id.IsAbsent() != allZero {
					t.Fatalf("set ID state mismatch: set=%v null=%v absent=%v allZero=%v",
						item.id.IsSet(), item.id.IsNull(), item.id.IsAbsent(), allZero)
				}
				hexStr := item.id.String()
				parsed, err := ParseID(item.fmt, strings.ToUpper(hexStr))
				if err != nil || parsed != item.id {
					t.Fatalf("ParseID round-trip failed: (%v, %v)", parsed, err)
				}
			}
		}

		wantEqual := fmtA == fmtB && bytes.Equal(bytesA, bytesB)
		if (a == b) != wantEqual {
			t.Fatalf("(a == b) = %v, want %v", a == b, wantEqual)
		}
		m := map[ID]int{a: 1}
		m[b] = 2
		if wantEqual && len(m) != 1 {
			t.Fatalf("equal IDs produced %d map entries", len(m))
		}
		if !wantEqual && len(m) != 2 {
			t.Fatalf("distinct IDs produced %d map entries", len(m))
		}

		var wantCmp int
		switch {
		case fmtA < fmtB:
			wantCmp = -1
		case fmtA > fmtB:
			wantCmp = 1
		default:
			wantCmp = bytes.Compare(bytesA, bytesB)
		}
		gotAB := CompareID(a, b)
		gotBA := CompareID(b, a)
		if gotAB != wantCmp || gotBA != -wantCmp {
			t.Fatalf("CompareID(a, b) = %d (reverse %d), want %d", gotAB, gotBA, wantCmp)
		}
		if (gotAB == 0) != (a == b) {
			t.Fatalf("CompareID == 0 disagreed with ==")
		}
	})
}

func TestParseIDBytesMixedCaseImmutabilityRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]Format{SHA1, SHA256}).Draw(rt, "format")
		byteLen := format.RawSize()
		rawBytes := rapid.SliceOfN(rapid.Byte(), byteLen, byteLen).Draw(rt, "rawBytes")
		hexStr := hex.EncodeToString(rawBytes)
		upperMask := rapid.SliceOfN(rapid.Bool(), len(hexStr), len(hexStr)).Draw(rt, "upperMask")

		mixed := []byte(hexStr)
		for i, up := range upperMask {
			if up && mixed[i] >= 'a' && mixed[i] <= 'f' {
				mixed[i] -= 'a' - 'A'
			}
		}
		orig := bytes.Clone(mixed)

		got, err := ParseIDBytes(format, mixed)
		if err != nil {
			rt.Fatalf("ParseIDBytes(%v, %q) = %v", format, mixed, err)
		}
		if got.String() != hexStr || got.Format() != format {
			rt.Fatalf("ParseIDBytes(%v, %q) = %s, want %s", format, mixed, got, hexStr)
		}
		if !bytes.Equal(mixed, orig) {
			rt.Fatal("ParseIDBytes mutated caller slice")
		}
		pfx := rapid.SliceOfN(rapid.Byte(), 0, 8).Draw(rt, "pfx")
		wantAppended := append(slices.Clone(pfx), rawBytes...)
		if gotAppended := got.AppendRawBytes(slices.Clone(pfx)); !bytes.Equal(gotAppended, wantAppended) {
			rt.Fatalf("AppendRawBytes = %x, want %x", gotAppended, wantAppended)
		}

		badIdx := rapid.IntRange(0, len(mixed)-1).Draw(rt, "badIdx")
		corrupted := bytes.Clone(mixed)
		corrupted[badIdx] = 'g'
		if _, err := ParseIDBytes(format, corrupted); !errors.Is(err, ErrInvalidID) {
			rt.Fatalf("ParseIDBytes(%v, corrupted=%q) = %v, want ErrInvalidID", format, corrupted, err)
		}
	})
}
