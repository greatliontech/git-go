package sshsig

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"math"
	"math/big"
	"strings"
)

const (
	// Magic is the 6-byte raw preamble at byte offset 0 of binary SSHSIG
	// envelopes and preimages.
	Magic = "SSHSIG"
	// Version is the OpenSSH SSHSIG binary wire version (1).
	Version uint32 = 1
	// DefaultNamespace is the standard SSHSIG namespace ("git") for Git commit
	// and tag signatures.
	DefaultNamespace = "git"
	// ArmorBegin is the opening PEM marker line for armored SSH signatures.
	ArmorBegin = "-----BEGIN SSH SIGNATURE-----"
	// ArmorEnd is the closing PEM marker line for armored SSH signatures.
	ArmorEnd = "-----END SSH SIGNATURE-----"
	// ArmorLineWidth is OpenSSH's canonical 70-column Base64 line wrap width.
	ArmorLineWidth = 70
)

// Envelope represents a decoded or constructible OpenSSH PROTOCOL.sshsig
// version 1 binary envelope.
type Envelope struct {
	Version       uint32
	PublicKeyBlob []byte
	Namespace     string
	Reserved      []byte
	HashAlgorithm HashAlgorithm
	SignatureBlob []byte
}

type sshReader struct {
	rem []byte
}

func (r *sshReader) empty() bool {
	return len(r.rem) == 0
}

func (r *sshReader) readRaw(n int, field string) ([]byte, error) {
	if n < 0 || len(r.rem) < n {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "truncated SSH wire data",
		}
	}
	out := r.rem[:n]
	r.rem = r.rem[n:]
	return out, nil
}

func (r *sshReader) readUint32(field string) (uint32, error) {
	b, err := r.readRaw(4, field)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

func (r *sshReader) readUint64(field string) (uint64, error) {
	b, err := r.readRaw(8, field)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b), nil
}

func (r *sshReader) readBytes(field string) ([]byte, error) {
	n, err := r.readUint32(field)
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(len(r.rem)) {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "length-prefixed string exceeds remaining buffer",
		}
	}
	out := r.rem[:int(n)]
	r.rem = r.rem[int(n):]
	return out, nil
}

func (r *sshReader) readString(field string) (string, error) {
	b, err := r.readBytes(field)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// readPositiveMPInt reads a strictly positive (> 0) RFC 4251 §5 mpint in
// minimal two's-complement big-endian form, rejecting zero, negative values,
// and redundant leading zero bytes.
func (r *sshReader) readPositiveMPInt(field string) (*big.Int, error) {
	b, err := r.readBytes(field)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "mpint must be positive (got zero)",
		}
	}
	if b[0]&0x80 != 0 {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "mpint must not be negative",
		}
	}
	if b[0] == 0x00 && (len(b) < 2 || b[1]&0x80 == 0) {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "mpint has non-minimal leading zero padding",
		}
	}
	return new(big.Int).SetBytes(b), nil
}

func appendUint32(dst []byte, v uint32) []byte {
	return binary.BigEndian.AppendUint32(dst, v)
}

func appendUint64(dst []byte, v uint64) []byte {
	return binary.BigEndian.AppendUint64(dst, v)
}

func appendSSHBytes(dst, b []byte, field string) ([]byte, error) {
	if uint64(len(b)) > math.MaxUint32 {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "SSH string length overflows uint32",
		}
	}
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(b)))
	return append(dst, b...), nil
}

func appendSSHString(dst []byte, s, field string) ([]byte, error) {
	if uint64(len(s)) > math.MaxUint32 {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "SSH string length overflows uint32",
		}
	}
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...), nil
}

func appendPositiveMPInt(dst []byte, v *big.Int, field string) ([]byte, error) {
	if v == nil || v.Sign() <= 0 {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "mpint must be strictly positive",
		}
	}
	raw := v.Bytes()
	needPad := raw[0]&0x80 != 0
	totalLen := uint64(len(raw))
	if needPad {
		totalLen++
	}
	if totalLen > math.MaxUint32 {
		return nil, &MalformedEnvelopeError{
			Field:  field,
			Reason: "mpint length overflows uint32",
		}
	}
	dst = binary.BigEndian.AppendUint32(dst, uint32(totalLen))
	if needPad {
		dst = append(dst, 0x00)
	}
	return append(dst, raw...), nil
}

func isBase64Byte(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '+' || c == '/' || c == '='
}

// Armor encodes raw binary SSHSIG bytes into canonical 70-column Base64 lines
// framed by [ArmorBegin] and [ArmorEnd] with LF line endings.
func Armor(raw []byte) []byte {
	b64 := base64.StdEncoding.EncodeToString(raw)
	var out bytes.Buffer
	numLines := (len(b64) + ArmorLineWidth - 1) / ArmorLineWidth
	out.Grow(len(ArmorBegin) + 1 + len(b64) + numLines + len(ArmorEnd) + 1)
	out.WriteString(ArmorBegin)
	out.WriteByte('\n')
	for pos := 0; pos < len(b64); pos += ArmorLineWidth {
		end := min(pos+ArmorLineWidth, len(b64))
		out.WriteString(b64[pos:end])
		out.WriteByte('\n')
	}
	out.WriteString(ArmorEnd)
	out.WriteByte('\n')
	return out.Bytes()
}

// Unarmor strips strict SSHSIG PEM armor and Base64-decodes the enclosed binary
// envelope, accepting LF-separated non-empty Base64 lines of arbitrary column
// widths while rejecting NUL or CR bytes, empty bodies, non-Base64 characters
// outside LF breaks, or extra content/armor blocks.
func Unarmor(armored []byte) ([]byte, error) {
	for i, c := range armored {
		if c == 0 {
			return nil, &MalformedArmorError{
				Offset: i,
				Reason: "armored signature contains NUL byte",
			}
		}
		if c == '\r' {
			return nil, &MalformedArmorError{
				Offset: i,
				Reason: "armored signature contains CR byte",
			}
		}
	}

	const beginLine = ArmorBegin + "\n"
	if !bytes.HasPrefix(armored, []byte(beginLine)) {
		return nil, &MalformedArmorError{
			Offset: 0,
			Reason: "missing or invalid BEGIN SSH SIGNATURE header line",
		}
	}

	var b64 strings.Builder
	pos := len(beginLine)
	foundEnd := false

	for pos < len(armored) {
		relNL := bytes.IndexByte(armored[pos:], '\n')
		var line []byte
		if relNL >= 0 {
			line = armored[pos : pos+relNL]
		} else {
			line = armored[pos:]
		}

		if string(line) == ArmorEnd {
			foundEnd = true
			if relNL >= 0 {
				pos += relNL + 1
			} else {
				pos = len(armored)
			}
			break
		}

		if relNL < 0 {
			return nil, &MalformedArmorError{
				Offset: pos,
				Reason: "missing END SSH SIGNATURE footer line",
			}
		}
		if len(line) == 0 {
			return nil, &MalformedArmorError{
				Offset: pos,
				Reason: "empty line inside Base64 body",
			}
		}
		if bytes.HasPrefix(line, []byte("-----BEGIN ")) {
			return nil, &MalformedArmorError{
				Offset: pos,
				Reason: "nested or extra armor block before closing marker",
			}
		}
		for j, c := range line {
			if !isBase64Byte(c) {
				return nil, &MalformedArmorError{
					Offset: pos + j,
					Reason: "invalid non-Base64 byte in armor body",
				}
			}
		}
		b64.Write(line)
		pos += relNL + 1
	}

	if !foundEnd {
		return nil, &MalformedArmorError{
			Offset: len(armored),
			Reason: "missing END SSH SIGNATURE footer line",
		}
	}
	if b64.Len() == 0 {
		return nil, &MalformedArmorError{
			Offset: len(beginLine),
			Reason: "empty Base64 body",
		}
	}

	for i := pos; i < len(armored); i++ {
		if armored[i] != '\n' {
			return nil, &MalformedArmorError{
				Offset: i,
				Reason: "unexpected trailing content or extra armor block after END SSH SIGNATURE",
			}
		}
	}

	decoded, err := base64.StdEncoding.Strict().DecodeString(b64.String())
	if err != nil {
		return nil, &MalformedArmorError{
			Offset: len(beginLine),
			Reason: "invalid Base64 encoding: " + err.Error(),
		}
	}
	return decoded, nil
}

func checkedWireCapacity(base uint64, fields ...struct {
	size  uint64
	field string
}) (int, error) {
	total := base
	for _, f := range fields {
		if f.size > math.MaxUint32 {
			return 0, &MalformedEnvelopeError{
				Field:  f.field,
				Reason: "SSH string length overflows uint32",
			}
		}
		next := total + 4 + f.size
		if next < total || next > uint64(math.MaxInt) {
			return 0, &MalformedEnvelopeError{
				Field:  f.field,
				Reason: "SSHSIG wire length overflows int capacity",
			}
		}
		total = next
	}
	if total > uint64(math.MaxInt) {
		return 0, &MalformedEnvelopeError{
			Field:  "envelope",
			Reason: "SSHSIG wire length overflows int capacity",
		}
	}
	return int(total), nil
}

// EncodeBinary serializes env into OpenSSH PROTOCOL.sshsig version 1 binary
// wire bytes.
func EncodeBinary(env Envelope) ([]byte, error) {
	if env.Version != Version {
		return nil, &MalformedEnvelopeError{
			Field:  "version",
			Reason: "unsupported SSHSIG version",
		}
	}
	if len(env.PublicKeyBlob) == 0 {
		return nil, &MalformedEnvelopeError{
			Field:  "publickey",
			Reason: "public key blob must not be empty",
		}
	}
	if env.Namespace == "" {
		return nil, &MalformedEnvelopeError{
			Field:  "namespace",
			Reason: "namespace must not be empty",
		}
	}
	if !env.HashAlgorithm.Valid() {
		return nil, &MalformedEnvelopeError{
			Field:  "hash_algorithm",
			Reason: "hash algorithm must be sha256 or sha512",
		}
	}
	if len(env.SignatureBlob) == 0 {
		return nil, &MalformedEnvelopeError{
			Field:  "signature",
			Reason: "signature blob must not be empty",
		}
	}

	capHint, err := checkedWireCapacity(
		uint64(len(Magic))+4,
		struct {
			size  uint64
			field string
		}{uint64(len(env.PublicKeyBlob)), "publickey"},
		struct {
			size  uint64
			field string
		}{uint64(len(env.Namespace)), "namespace"},
		struct {
			size  uint64
			field string
		}{uint64(len(env.Reserved)), "reserved"},
		struct {
			size  uint64
			field string
		}{uint64(len(env.HashAlgorithm)), "hash_algorithm"},
		struct {
			size  uint64
			field string
		}{uint64(len(env.SignatureBlob)), "signature"},
	)
	if err != nil {
		return nil, err
	}

	out := make([]byte, 0, capHint)
	out = append(out, Magic...)
	out = appendUint32(out, Version)
	if out, err = appendSSHBytes(out, env.PublicKeyBlob, "publickey"); err != nil {
		return nil, err
	}
	if out, err = appendSSHString(out, env.Namespace, "namespace"); err != nil {
		return nil, err
	}
	if out, err = appendSSHBytes(out, env.Reserved, "reserved"); err != nil {
		return nil, err
	}
	if out, err = appendSSHString(out, string(env.HashAlgorithm), "hash_algorithm"); err != nil {
		return nil, err
	}
	if out, err = appendSSHBytes(out, env.SignatureBlob, "signature"); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeBinary parses OpenSSH PROTOCOL.sshsig version 1 binary wire bytes into
// an [Envelope], rejecting wrong magic bytes, unsupported versions, empty
// public keys, empty namespaces, unknown hash algorithms, empty signatures, or
// trailing unconsumed bytes.
func DecodeBinary(raw []byte) (Envelope, error) {
	r := sshReader{rem: raw}
	magic, err := r.readRaw(len(Magic), "magic")
	if err != nil {
		return Envelope{}, err
	}
	if string(magic) != Magic {
		return Envelope{}, &MalformedEnvelopeError{
			Field:  "magic",
			Reason: "invalid SSHSIG magic preamble",
		}
	}

	ver, err := r.readUint32("version")
	if err != nil {
		return Envelope{}, err
	}
	if ver != Version {
		return Envelope{}, &MalformedEnvelopeError{
			Field:  "version",
			Reason: "unsupported SSHSIG version",
		}
	}

	pubBlob, err := r.readBytes("publickey")
	if err != nil {
		return Envelope{}, err
	}
	if len(pubBlob) == 0 {
		return Envelope{}, &MalformedEnvelopeError{
			Field:  "publickey",
			Reason: "public key blob must not be empty",
		}
	}

	ns, err := r.readString("namespace")
	if err != nil {
		return Envelope{}, err
	}
	if ns == "" {
		return Envelope{}, &MalformedEnvelopeError{
			Field:  "namespace",
			Reason: "namespace must not be empty",
		}
	}

	reserved, err := r.readBytes("reserved")
	if err != nil {
		return Envelope{}, err
	}

	hashAlgStr, err := r.readString("hash_algorithm")
	if err != nil {
		return Envelope{}, err
	}
	hashAlg := HashAlgorithm(hashAlgStr)
	if !hashAlg.Valid() {
		return Envelope{}, &MalformedEnvelopeError{
			Field:  "hash_algorithm",
			Reason: "unsupported hash algorithm",
		}
	}

	sigBlob, err := r.readBytes("signature")
	if err != nil {
		return Envelope{}, err
	}
	if len(sigBlob) == 0 {
		return Envelope{}, &MalformedEnvelopeError{
			Field:  "signature",
			Reason: "signature blob must not be empty",
		}
	}

	if !r.empty() {
		return Envelope{}, &MalformedEnvelopeError{
			Field:  "envelope",
			Reason: "trailing bytes after signature",
		}
	}

	var clonedReserved []byte
	if len(reserved) > 0 {
		clonedReserved = bytes.Clone(reserved)
	}
	return Envelope{
		Version:       ver,
		PublicKeyBlob: bytes.Clone(pubBlob),
		Namespace:     ns,
		Reserved:      clonedReserved,
		HashAlgorithm: hashAlg,
		SignatureBlob: bytes.Clone(sigBlob),
	}, nil
}

// Preimage constructs the exact OpenSSH SSHSIG signed-data preimage:
// "SSHSIG" || string(namespace) || string(reserved) || string(hashAlg) || string(H(payload)).
func Preimage(namespace string, reserved []byte, hashAlg HashAlgorithm, payload []byte) ([]byte, error) {
	if namespace == "" {
		return nil, &MalformedEnvelopeError{
			Field:  "namespace",
			Reason: "namespace must not be empty",
		}
	}
	var rawDigest []byte
	switch hashAlg {
	case HashSHA256:
		sum := sha256.Sum256(payload)
		rawDigest = sum[:]
	case HashSHA512:
		sum := sha512.Sum512(payload)
		rawDigest = sum[:]
	default:
		return nil, &MalformedEnvelopeError{
			Field:  "hash_algorithm",
			Reason: "unsupported hash algorithm",
		}
	}

	capHint, err := checkedWireCapacity(
		uint64(len(Magic)),
		struct {
			size  uint64
			field string
		}{uint64(len(namespace)), "namespace"},
		struct {
			size  uint64
			field string
		}{uint64(len(reserved)), "reserved"},
		struct {
			size  uint64
			field string
		}{uint64(len(hashAlg)), "hash_algorithm"},
		struct {
			size  uint64
			field string
		}{uint64(len(rawDigest)), "h_message"},
	)
	if err != nil {
		return nil, err
	}

	out := make([]byte, 0, capHint)
	out = append(out, Magic...)
	if out, err = appendSSHString(out, namespace, "namespace"); err != nil {
		return nil, err
	}
	if out, err = appendSSHBytes(out, reserved, "reserved"); err != nil {
		return nil, err
	}
	if out, err = appendSSHString(out, string(hashAlg), "hash_algorithm"); err != nil {
		return nil, err
	}
	if out, err = appendSSHBytes(out, rawDigest, "h_message"); err != nil {
		return nil, err
	}
	return out, nil
}
