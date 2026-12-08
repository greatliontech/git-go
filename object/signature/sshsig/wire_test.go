package sshsig

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"

	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMPIntPositiveCanonicalCodec(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-sshsig-wire-envelope",
		"REQ-sshsig-key-algorithms",
	)

	// Reject zero, negative, and non-minimal positive mpints.
	badInputs := []struct {
		name string
		raw  []byte
	}{
		{name: "zero_empty", raw: []byte{0, 0, 0, 0}},
		{name: "zero_padded_1", raw: []byte{0, 0, 0, 1, 0x00}},
		{name: "negative_ff", raw: []byte{0, 0, 0, 1, 0xff}},
		{name: "negative_80", raw: []byte{0, 0, 0, 1, 0x80}},
		{name: "overpadded_00_01", raw: []byte{0, 0, 0, 2, 0x00, 0x01}},
		{name: "overpadded_00_7f", raw: []byte{0, 0, 0, 2, 0x00, 0x7f}},
		{name: "overpadded_00_00_80", raw: []byte{0, 0, 0, 3, 0x00, 0x00, 0x80}},
		{name: "truncated", raw: []byte{0, 0, 0, 4, 0x01, 0x02}},
	}
	for _, tc := range badInputs {
		r := sshReader{rem: tc.raw}
		if _, err := r.readPositiveMPInt("test"); !errors.Is(err, ErrMalformedEnvelope) {
			t.Fatalf("%s: err = %v, want ErrMalformedEnvelope", tc.name, err)
		}
	}

	// Reject nil, zero, or negative inputs on encode.
	for _, badBig := range []*big.Int{nil, big.NewInt(0), big.NewInt(-1), big.NewInt(-128)} {
		if _, err := appendPositiveMPInt(nil, badBig, "test"); !errors.Is(err, ErrMalformedEnvelope) {
			t.Fatalf("appendPositiveMPInt(%v) = %v, want ErrMalformedEnvelope", badBig, err)
		}
	}

	// Boundary MSB 0x7f (no pad) vs 0x80 (1-byte 0x00 pad).
	b7f, err := appendPositiveMPInt(nil, big.NewInt(0x7f), "v")
	if err != nil || !bytes.Equal(b7f, []byte{0, 0, 0, 1, 0x7f}) {
		t.Fatalf("0x7f wire = %x, err = %v", b7f, err)
	}
	b80, err := appendPositiveMPInt(nil, big.NewInt(0x80), "v")
	if err != nil || !bytes.Equal(b80, []byte{0, 0, 0, 2, 0x00, 0x80}) {
		t.Fatalf("0x80 wire = %x, err = %v", b80, err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		mag := rapid.SliceOfN(rapid.Byte(), 1, 64).Draw(rt, "mag")
		v := new(big.Int).SetBytes(mag)
		if v.Sign() == 0 {
			v.SetInt64(1)
		}
		enc, err := appendPositiveMPInt(nil, v, "mp")
		if err != nil {
			rt.Fatalf("appendPositiveMPInt: %v", err)
		}
		r := sshReader{rem: enc}
		dec, err := r.readPositiveMPInt("mp")
		if err != nil {
			rt.Fatalf("readPositiveMPInt: %v", err)
		}
		if !r.empty() || dec.Cmp(v) != 0 {
			rt.Fatalf("round-trip mismatch: got %v, want %v", dec, v)
		}
	})
}

func TestArmorAndUnarmorStrictFraming(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-sshsig-armor")

	payload := bytes.Repeat([]byte("0123456789abcdef"), 10)
	armored := Armor(payload)

	lines := strings.Split(string(armored), "\n")
	if len(lines) < 4 || lines[0] != ArmorBegin || lines[len(lines)-2] != ArmorEnd || lines[len(lines)-1] != "" {
		t.Fatalf("unexpected Armor lines: %q", lines)
	}
	for i := 1; i < len(lines)-2; i++ {
		if i < len(lines)-3 && len(lines[i]) != ArmorLineWidth {
			t.Fatalf("line %d width = %d, want %d", i, len(lines[i]), ArmorLineWidth)
		}
		if len(lines[i]) == 0 || len(lines[i]) > ArmorLineWidth {
			t.Fatalf("invalid line %d width = %d", i, len(lines[i]))
		}
	}

	dec, err := Unarmor(armored)
	if err != nil || !bytes.Equal(dec, payload) {
		t.Fatalf("Unarmor round-trip failed: err=%v", err)
	}

	// Accept arbitrary valid Base64 line widths (e.g. 64-col, single-line, without final LF, or with trailing blank LF).
	b64 := base64.StdEncoding.EncodeToString(payload)
	singleLine := []byte(ArmorBegin + "\n" + b64 + "\n" + ArmorEnd)
	if got, err := Unarmor(singleLine); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Unarmor(singleLine no trailing LF): err=%v", err)
	}
	extraLF := []byte(ArmorBegin + "\n" + b64[:13] + "\n" + b64[13:] + "\n" + ArmorEnd + "\n\n")
	if got, err := Unarmor(extraLF); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Unarmor(arbitrary widths + extra LF): err=%v", err)
	}

	// Reject malformed armor cases.
	badArmorCases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "wrong_header", data: []byte("-----BEGIN PGP SIGNATURE-----\nAAAA\n-----END PGP SIGNATURE-----\n")},
		{name: "embedded_nul", data: []byte(ArmorBegin + "\nAA\x00AA\n" + ArmorEnd + "\n")},
		{name: "embedded_cr", data: []byte(ArmorBegin + "\r\nAAAA\r\n" + ArmorEnd + "\r\n")},
		{name: "empty_body", data: []byte(ArmorBegin + "\n" + ArmorEnd + "\n")},
		{name: "blank_line_in_body", data: []byte(ArmorBegin + "\nAAAA\n\nBBBB\n" + ArmorEnd + "\n")},
		{name: "space_in_body", data: []byte(ArmorBegin + "\nAA AA\n" + ArmorEnd + "\n")},
		{name: "non_base64_char", data: []byte(ArmorBegin + "\nAA-A\n" + ArmorEnd + "\n")},
		{name: "missing_footer", data: []byte(ArmorBegin + "\nAAAA\n")},
		{name: "unterminated_body_line", data: []byte(ArmorBegin + "\nAAAA")},
		{name: "nested_begin", data: []byte(ArmorBegin + "\n" + ArmorBegin + "\nAAAA\n" + ArmorEnd + "\n")},
		{name: "extra_armor_block", data: append(bytes.Clone(armored), armored...)},
		{name: "trailing_text", data: append(bytes.Clone(armored), []byte("trailing\n")...)},
		{name: "trailing_space", data: []byte(ArmorBegin + "\nAAAA\n" + ArmorEnd + " \n")},
		{name: "bad_base64_len", data: []byte(ArmorBegin + "\nAAA\n" + ArmorEnd + "\n")},
		{name: "non_strict_base64_pad_bits", data: []byte(ArmorBegin + "\nAB==\n" + ArmorEnd + "\n")},
	}
	for _, tc := range badArmorCases {
		if _, err := Unarmor(tc.data); !errors.Is(err, ErrMalformedArmor) {
			t.Fatalf("%s: err = %v, want ErrMalformedArmor", tc.name, err)
		}
	}

	// Verify exact offending byte Offset reporting for embedded NUL and CR bytes.
	var armorErr *MalformedArmorError
	_, nulErr := Unarmor([]byte(ArmorBegin + "\x00\nAAAA\n" + ArmorEnd + "\n"))
	if !errors.As(nulErr, &armorErr) || armorErr.Offset != len(ArmorBegin) || !strings.Contains(armorErr.Reason, "NUL") {
		t.Fatalf("NUL MalformedArmorError = %+v, want Offset=%d NUL", armorErr, len(ArmorBegin))
	}
	_, crErr := Unarmor([]byte(ArmorBegin + "\r\nAAAA\r\n" + ArmorEnd + "\r\n"))
	if !errors.As(crErr, &armorErr) || armorErr.Offset != len(ArmorBegin) || !strings.Contains(armorErr.Reason, "CR") {
		t.Fatalf("CR MalformedArmorError = %+v, want Offset=%d CR", armorErr, len(ArmorBegin))
	}

	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.SliceOfN(rapid.Byte(), 1, 512).Draw(rt, "raw")
		enc := Armor(raw)
		got, err := Unarmor(enc)
		if err != nil {
			rt.Fatalf("Unarmor(Armor(raw)): %v", err)
		}
		if !bytes.Equal(got, raw) {
			rt.Fatalf("round-trip mismatch")
		}
	})
}

func slicesCloneBytes(b []byte) []byte { return bytes.Clone(b) }

func TestEnvelopeEncodeDecodeAndPreimage(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-sshsig-wire-envelope",
		"REQ-sshsig-preimage",
	)

	validEnv := Envelope{
		Version:       Version,
		PublicKeyBlob: []byte("dummy-pub"),
		Namespace:     DefaultNamespace,
		Reserved:      []byte("res-bytes"),
		HashAlgorithm: HashSHA512,
		SignatureBlob: []byte("dummy-sig"),
	}
	raw, err := EncodeBinary(validEnv)
	if err != nil {
		t.Fatalf("EncodeBinary: %v", err)
	}
	dec, err := DecodeBinary(raw)
	if err != nil {
		t.Fatalf("DecodeBinary: %v", err)
	}
	if dec.Version != Version ||
		!bytes.Equal(dec.PublicKeyBlob, validEnv.PublicKeyBlob) ||
		dec.Namespace != validEnv.Namespace ||
		!bytes.Equal(dec.Reserved, validEnv.Reserved) ||
		dec.HashAlgorithm != validEnv.HashAlgorithm ||
		!bytes.Equal(dec.SignatureBlob, validEnv.SignatureBlob) {
		t.Fatalf("decoded envelope mismatch: %+v vs %+v", dec, validEnv)
	}

	// Reject invalid Envelope fields on EncodeBinary.
	badEnvs := []Envelope{
		{Version: 0, PublicKeyBlob: []byte("k"), Namespace: "git", HashAlgorithm: HashSHA512, SignatureBlob: []byte("s")},
		{Version: 2, PublicKeyBlob: []byte("k"), Namespace: "git", HashAlgorithm: HashSHA512, SignatureBlob: []byte("s")},
		{Version: Version, PublicKeyBlob: nil, Namespace: "git", HashAlgorithm: HashSHA512, SignatureBlob: []byte("s")},
		{Version: Version, PublicKeyBlob: []byte("k"), Namespace: "", HashAlgorithm: HashSHA512, SignatureBlob: []byte("s")},
		{Version: Version, PublicKeyBlob: []byte("k"), Namespace: "git", HashAlgorithm: "sha1", SignatureBlob: []byte("s")},
		{Version: Version, PublicKeyBlob: []byte("k"), Namespace: "git", HashAlgorithm: HashSHA512, SignatureBlob: nil},
	}
	for i, bad := range badEnvs {
		if _, err := EncodeBinary(bad); !errors.Is(err, ErrMalformedEnvelope) {
			t.Fatalf("badEnvs[%d]: err = %v, want ErrMalformedEnvelope", i, err)
		}
	}

	// Reject trailing bytes, bad magic, bad version, empty namespace, bad hash alg, and truncations on DecodeBinary.
	if _, err := DecodeBinary(append(slicesCloneBytes(raw), 0x00)); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("trailing byte err = %v, want ErrMalformedEnvelope", err)
	}
	badMagic := slicesCloneBytes(raw)
	badMagic[0] = 'X'
	if _, err := DecodeBinary(badMagic); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("bad magic err = %v, want ErrMalformedEnvelope", err)
	}
	badVer := slicesCloneBytes(raw)
	badVer[9] = 2
	if _, err := DecodeBinary(badVer); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("bad version err = %v, want ErrMalformedEnvelope", err)
	}
	for trunc := range len(raw) {
		if _, err := DecodeBinary(raw[:trunc]); !errors.Is(err, ErrMalformedEnvelope) {
			t.Fatalf("truncated[:%d] err = %v, want ErrMalformedEnvelope", trunc, err)
		}
	}

	// Preimage exactness for SHA-256 and SHA-512.
	msg := []byte("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n\nmsg\n")
	p256, err := Preimage("git", []byte("r"), HashSHA256, msg)
	if err != nil {
		t.Fatalf("Preimage(sha256): %v", err)
	}
	sum256 := sha256.Sum256(msg)
	wantP256 := append([]byte("SSHSIG"), 0, 0, 0, 3, 'g', 'i', 't', 0, 0, 0, 1, 'r', 0, 0, 0, 6, 's', 'h', 'a', '2', '5', '6', 0, 0, 0, 32)
	wantP256 = append(wantP256, sum256[:]...)
	if !bytes.Equal(p256, wantP256) {
		t.Fatalf("Preimage(sha256) mismatch:\ngot:  %x\nwant: %x", p256, wantP256)
	}

	p512, err := Preimage("git", nil, HashSHA512, msg)
	if err != nil {
		t.Fatalf("Preimage(sha512): %v", err)
	}
	sum512 := sha512.Sum512(msg)
	wantP512 := append([]byte("SSHSIG"), 0, 0, 0, 3, 'g', 'i', 't', 0, 0, 0, 0, 0, 0, 0, 6, 's', 'h', 'a', '5', '1', '2', 0, 0, 0, 64)
	wantP512 = append(wantP512, sum512[:]...)
	if !bytes.Equal(p512, wantP512) {
		t.Fatalf("Preimage(sha512) mismatch")
	}

	if _, err := Preimage("", nil, HashSHA512, msg); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("Preimage empty ns err = %v", err)
	}
	if _, err := Preimage("git", nil, "sha1", msg); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("Preimage bad hash err = %v", err)
	}

	// Overflow guards in checkedWireCapacity (> MaxUint32 field and > MaxInt total).
	if _, err := checkedWireCapacity(10, struct {
		size  uint64
		field string
	}{uint64(math.MaxUint32) + 1, "publickey"}); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("checkedWireCapacity(>MaxUint32) err = %v, want ErrMalformedEnvelope", err)
	}
	if _, err := checkedWireCapacity(uint64(math.MaxInt)-2, struct {
		size  uint64
		field string
	}{16, "signature"}); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("checkedWireCapacity(>MaxInt) err = %v, want ErrMalformedEnvelope", err)
	}
}

func FuzzSSHSignatureEnvelopeKeyAndCertParse(f *testing.F) {
	validEnv := Envelope{
		Version:       Version,
		PublicKeyBlob: []byte("dummy-pub"),
		Namespace:     DefaultNamespace,
		Reserved:      []byte("res"),
		HashAlgorithm: HashSHA512,
		SignatureBlob: []byte("dummy-sig"),
	}
	if bin, err := EncodeBinary(validEnv); err == nil {
		f.Add(bin)
		f.Add(Armor(bin))
	}

	f.Fuzz(func(_ *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		if unarmored, err := Unarmor(data); err == nil {
			_, _ = DecodeBinary(unarmored)
		}
		_, _ = DecodeBinary(data)
		_, _ = ParsePublicKey(data)
		_, _ = ParseCertificate(data)
	})
}
