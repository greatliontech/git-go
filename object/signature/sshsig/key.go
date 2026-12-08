package sshsig

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/asn1"
	"encoding/base64"
	"math/big"
)

// KeyAlgorithm identifies a supported SSH raw public-key wire algorithm.
type KeyAlgorithm string

const (
	// KeyEd25519 is RFC 8709 "ssh-ed25519".
	KeyEd25519 KeyAlgorithm = "ssh-ed25519"
	// KeyECDSAP256 is RFC 5656 "ecdsa-sha2-nistp256".
	KeyECDSAP256 KeyAlgorithm = "ecdsa-sha2-nistp256"
	// KeyECDSAP384 is RFC 5656 "ecdsa-sha2-nistp384".
	KeyECDSAP384 KeyAlgorithm = "ecdsa-sha2-nistp384"
	// KeyECDSAP521 is RFC 5656 "ecdsa-sha2-nistp521".
	KeyECDSAP521 KeyAlgorithm = "ecdsa-sha2-nistp521"
	// KeyRSA is RFC 4253 "ssh-rsa" public-key wire encoding (paired exclusively
	// with RFC 8332 rsa-sha2-256 or rsa-sha2-512 signatures).
	KeyRSA KeyAlgorithm = "ssh-rsa"
)

// Valid reports whether a is a supported SSH raw public-key algorithm.
func (a KeyAlgorithm) Valid() bool {
	switch a {
	case KeyEd25519, KeyECDSAP256, KeyECDSAP384, KeyECDSAP521, KeyRSA:
		return true
	default:
		return false
	}
}

// String returns the SSH wire identifier for a.
func (a KeyAlgorithm) String() string { return string(a) }

// SignatureAlgorithm identifies a supported SSH signature wire algorithm.
type SignatureAlgorithm string

const (
	// SigEd25519 is RFC 8709 "ssh-ed25519".
	SigEd25519 SignatureAlgorithm = "ssh-ed25519"
	// SigECDSAP256 is RFC 5656 "ecdsa-sha2-nistp256".
	SigECDSAP256 SignatureAlgorithm = "ecdsa-sha2-nistp256"
	// SigECDSAP384 is RFC 5656 "ecdsa-sha2-nistp384".
	SigECDSAP384 SignatureAlgorithm = "ecdsa-sha2-nistp384"
	// SigECDSAP521 is RFC 5656 "ecdsa-sha2-nistp521".
	SigECDSAP521 SignatureAlgorithm = "ecdsa-sha2-nistp521"
	// SigRSASHA256 is RFC 8332 "rsa-sha2-256".
	SigRSASHA256 SignatureAlgorithm = "rsa-sha2-256"
	// SigRSASHA512 is RFC 8332 "rsa-sha2-512".
	SigRSASHA512 SignatureAlgorithm = "rsa-sha2-512"
)

// Valid reports whether a is a supported SSH signature algorithm.
func (a SignatureAlgorithm) Valid() bool {
	switch a {
	case SigEd25519, SigECDSAP256, SigECDSAP384, SigECDSAP521, SigRSASHA256, SigRSASHA512:
		return true
	default:
		return false
	}
}

// String returns the SSH wire identifier for a.
func (a SignatureAlgorithm) String() string { return string(a) }

// HashAlgorithm identifies a supported SSHSIG payload digest algorithm.
type HashAlgorithm string

const (
	// HashSHA256 is "sha256".
	HashSHA256 HashAlgorithm = "sha256"
	// HashSHA512 is "sha512" (the OpenSSH SSHSIG default).
	HashSHA512 HashAlgorithm = "sha512"
)

// Valid reports whether h is "sha256" or "sha512".
func (h HashAlgorithm) Valid() bool {
	return h == HashSHA256 || h == HashSHA512
}

// String returns the wire name of h.
func (h HashAlgorithm) String() string { return string(h) }

// PublicKey is an immutable, comparable, validated SSH raw public key
// supporting Ed25519, NIST P-256/P-384/P-521 ECDSA, and RSA.
//
// PublicKey values hold only canonical SSH wire bytes and their key algorithm,
// so == and map[PublicKey]V keys compare canonical public-key identity safely
// across all supported key families.
type PublicKey struct {
	alg  KeyAlgorithm
	wire string
}

// IsZero reports whether k is the zero PublicKey value.
func (k PublicKey) IsZero() bool { return k.wire == "" }

// Algorithm returns the SSH wire key algorithm of k.
func (k PublicKey) Algorithm() KeyAlgorithm { return k.alg }

// WireBytes returns a defensive copy of k's canonical SSH public-key wire
// encoding, or nil if k is zero.
func (k PublicKey) WireBytes() []byte {
	if k.wire == "" {
		return nil
	}
	return []byte(k.wire)
}

func (k PublicKey) wireBodyBytes() ([]byte, error) {
	if k.wire == "" {
		return nil, &MalformedEnvelopeError{
			Field:  "publickey",
			Reason: "public key is zero",
		}
	}
	r := sshReader{rem: []byte(k.wire)}
	if _, err := r.readString("key_algorithm"); err != nil {
		return nil, err
	}
	return r.rem, nil
}

func (k PublicKey) decodeCrypto() (crypto.PublicKey, error) {
	if k.wire == "" {
		return nil, &MalformedEnvelopeError{
			Field:  "publickey",
			Reason: "public key is zero",
		}
	}
	r := sshReader{rem: []byte(k.wire)}
	algStr, err := r.readString("key_algorithm")
	if err != nil {
		return nil, err
	}
	pub, err := decodeKeyBodyCrypto(KeyAlgorithm(algStr), &r)
	if err != nil {
		return nil, err
	}
	if !r.empty() {
		return nil, &MalformedEnvelopeError{
			Field:  "publickey",
			Reason: "trailing bytes in SSH public key",
		}
	}
	return pub, nil
}

// CryptoPublicKey decodes and returns a fresh standard-library
// [crypto.PublicKey] (ed25519.PublicKey, *ecdsa.PublicKey, or *rsa.PublicKey),
// or nil if k is zero.
func (k PublicKey) CryptoPublicKey() crypto.PublicKey {
	if k.wire == "" {
		return nil
	}
	pub, err := k.decodeCrypto()
	if err != nil {
		return nil
	}
	return pub
}

// Fingerprint returns OpenSSH's "SHA256:<raw-std-base64>" fingerprint of k's
// canonical raw SSH wire representation, or "" if k is zero.
func (k PublicKey) Fingerprint() string {
	if k.wire == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(k.wire))
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// Equal reports whether k and other are non-zero and have identical canonical
// SSH wire encodings.
func (k PublicKey) Equal(other PublicKey) bool {
	return k.wire != "" && k == other
}

func ecdsaCurveParams(alg KeyAlgorithm) (elliptic.Curve, string, int, bool) {
	switch alg {
	case KeyECDSAP256:
		return elliptic.P256(), "nistp256", 1 + 2*32, true
	case KeyECDSAP384:
		return elliptic.P384(), "nistp384", 1 + 2*48, true
	case KeyECDSAP521:
		return elliptic.P521(), "nistp521", 1 + 2*66, true
	default:
		return nil, "", 0, false
	}
}

func validateRSAParams(n, e *big.Int) error {
	if n == nil || n.Sign() <= 0 || n.Bit(0) == 0 {
		return &MalformedEnvelopeError{
			Field:  "rsa.n",
			Reason: "RSA modulus must be positive and odd",
		}
	}
	if bits := n.BitLen(); bits < minRSAModulusBits || bits > maxRSAModulusBits {
		return &MalformedEnvelopeError{
			Field:  "rsa.n",
			Reason: "RSA modulus bit length out of supported range [1024, 16384]",
		}
	}
	if e == nil || e.Sign() <= 0 || e.Bit(0) == 0 || e.BitLen() < 2 || e.BitLen() > 31 || e.Cmp(n) >= 0 {
		return &MalformedEnvelopeError{
			Field:  "rsa.e",
			Reason: "RSA public exponent must be an odd integer in [3, 2^31-1] smaller than modulus",
		}
	}
	return nil
}

func decodeKeyBodyCrypto(alg KeyAlgorithm, r *sshReader) (crypto.PublicKey, error) {
	switch alg {
	case KeyEd25519:
		rawPub, err := r.readBytes("ed25519.key")
		if err != nil {
			return nil, err
		}
		if len(rawPub) != ed25519.PublicKeySize {
			return nil, &MalformedEnvelopeError{
				Field:  "ed25519.key",
				Reason: "Ed25519 public key must be 32 bytes",
			}
		}
		return ed25519.PublicKey(bytes.Clone(rawPub)), nil

	case KeyECDSAP256, KeyECDSAP384, KeyECDSAP521:
		curve, wantCurveID, wantPointLen, _ := ecdsaCurveParams(alg)
		gotCurveID, err := r.readString("ecdsa.curve")
		if err != nil {
			return nil, err
		}
		if gotCurveID != wantCurveID {
			return nil, &MalformedEnvelopeError{
				Field:  "ecdsa.curve",
				Reason: "inner ECDSA curve identifier does not match key algorithm",
			}
		}
		qBytes, err := r.readBytes("ecdsa.q")
		if err != nil {
			return nil, err
		}
		if len(qBytes) != wantPointLen || qBytes[0] != 0x04 {
			return nil, &MalformedEnvelopeError{
				Field:  "ecdsa.q",
				Reason: "ECDSA public key must be an uncompressed SEC1 point",
			}
		}
		ecPub, err := ecdsa.ParseUncompressedPublicKey(curve, qBytes)
		if err != nil {
			return nil, &MalformedEnvelopeError{
				Field:  "ecdsa.q",
				Reason: "invalid ECDSA point: " + err.Error(),
			}
		}
		return ecPub, nil

	case KeyRSA:
		e, err := r.readPositiveMPInt("rsa.e")
		if err != nil {
			return nil, err
		}
		n, err := r.readPositiveMPInt("rsa.n")
		if err != nil {
			return nil, err
		}
		if err := validateRSAParams(n, e); err != nil {
			return nil, err
		}
		return &rsa.PublicKey{
			N: n,
			E: int(e.Int64()),
		}, nil

	default:
		return nil, &UnsupportedKeyAlgorithmError{
			Algorithm: string(alg),
			Reason:    "unsupported SSH public-key algorithm",
		}
	}
}

// parseKeyBody parses the algorithm-specific key fields from r (after the
// leading algorithm string) and constructs a canonical PublicKey.
func parseKeyBody(alg KeyAlgorithm, r *sshReader) (PublicKey, error) {
	pub, err := decodeKeyBodyCrypto(alg, r)
	if err != nil {
		return PublicKey{}, err
	}
	wire, err := encodePublicKeyWire(alg, pub)
	if err != nil {
		return PublicKey{}, err
	}
	return PublicKey{alg: alg, wire: string(wire)}, nil
}

func appendKeyBody(dst []byte, alg KeyAlgorithm, pub crypto.PublicKey) ([]byte, error) {
	switch alg {
	case KeyEd25519:
		edPub := pub.(ed25519.PublicKey)
		return appendSSHBytes(dst, edPub, "ed25519.key")
	case KeyECDSAP256, KeyECDSAP384, KeyECDSAP521:
		_, curveID, _, _ := ecdsaCurveParams(alg)
		ecPub := pub.(*ecdsa.PublicKey)
		qBytes, err := ecPub.Bytes()
		if err != nil {
			return nil, &MalformedEnvelopeError{
				Field:  "ecdsa.q",
				Reason: "invalid ECDSA public key: " + err.Error(),
			}
		}
		if dst, err = appendSSHString(dst, curveID, "ecdsa.curve"); err != nil {
			return nil, err
		}
		return appendSSHBytes(dst, qBytes, "ecdsa.q")
	case KeyRSA:
		rsaPub := pub.(*rsa.PublicKey)
		var err error
		if dst, err = appendPositiveMPInt(dst, big.NewInt(int64(rsaPub.E)), "rsa.e"); err != nil {
			return nil, err
		}
		return appendPositiveMPInt(dst, rsaPub.N, "rsa.n")
	default:
		return nil, &UnsupportedKeyAlgorithmError{
			Algorithm: string(alg),
			Reason:    "unsupported SSH public-key algorithm",
		}
	}
}

func encodePublicKeyWire(alg KeyAlgorithm, pub crypto.PublicKey) ([]byte, error) {
	out, err := appendSSHString(nil, string(alg), "key_algorithm")
	if err != nil {
		return nil, err
	}
	return appendKeyBody(out, alg, pub)
}

// ParsePublicKey parses an SSH wire raw public-key blob, rejecting trailing
// bytes, non-minimal mpints, off-curve ECDSA points, invalid RSA parameters,
// certificate blobs, and unsupported key types.
func ParsePublicKey(wire []byte) (PublicKey, error) {
	r := sshReader{rem: wire}
	algStr, err := r.readString("key_algorithm")
	if err != nil {
		return PublicKey{}, err
	}
	alg := KeyAlgorithm(algStr)
	if !alg.Valid() {
		return PublicKey{}, &UnsupportedKeyAlgorithmError{
			Algorithm: algStr,
			Reason:    "unsupported SSH raw public-key algorithm",
		}
	}
	pk, err := parseKeyBody(alg, &r)
	if err != nil {
		return PublicKey{}, err
	}
	if !r.empty() {
		return PublicKey{}, &MalformedEnvelopeError{
			Field:  "publickey",
			Reason: "trailing bytes in SSH public key",
		}
	}
	return pk, nil
}

// PublicKeyFromCrypto converts a standard Go [crypto.PublicKey]
// (ed25519.PublicKey, *ecdsa.PublicKey on P-256/P-384/P-521, or *rsa.PublicKey)
// into an immutable [PublicKey].
func PublicKeyFromCrypto(pub crypto.PublicKey) (PublicKey, error) {
	if pub == nil {
		return PublicKey{}, &InvalidOptionsError{
			Option: "PublicKey",
			Reason: "crypto.PublicKey must not be nil",
		}
	}

	switch k := pub.(type) {
	case ed25519.PublicKey:
		if len(k) != ed25519.PublicKeySize {
			return PublicKey{}, &MalformedEnvelopeError{
				Field:  "ed25519.key",
				Reason: "Ed25519 public key must be 32 bytes",
			}
		}
		wire, err := encodePublicKeyWire(KeyEd25519, k)
		if err != nil {
			return PublicKey{}, err
		}
		return PublicKey{alg: KeyEd25519, wire: string(wire)}, nil

	case *ecdsa.PublicKey:
		if k == nil || k.Curve == nil || k.X == nil || k.Y == nil {
			return PublicKey{}, &MalformedEnvelopeError{
				Field:  "ecdsa.q",
				Reason: "ECDSA public key has nil curve or coordinates",
			}
		}
		var alg KeyAlgorithm
		switch k.Curve {
		case elliptic.P256():
			alg = KeyECDSAP256
		case elliptic.P384():
			alg = KeyECDSAP384
		case elliptic.P521():
			alg = KeyECDSAP521
		default:
			return PublicKey{}, &UnsupportedKeyAlgorithmError{
				Algorithm: k.Curve.Params().Name,
				Reason:    "unsupported ECDSA curve (only P-256, P-384, and P-521 are supported)",
			}
		}
		qBytes, err := k.Bytes()
		if err != nil {
			return PublicKey{}, &MalformedEnvelopeError{
				Field:  "ecdsa.q",
				Reason: "invalid ECDSA public key: " + err.Error(),
			}
		}
		validated, err := ecdsa.ParseUncompressedPublicKey(k.Curve, qBytes)
		if err != nil {
			return PublicKey{}, &MalformedEnvelopeError{
				Field:  "ecdsa.q",
				Reason: "invalid ECDSA point: " + err.Error(),
			}
		}
		wire, err := encodePublicKeyWire(alg, validated)
		if err != nil {
			return PublicKey{}, err
		}
		return PublicKey{alg: alg, wire: string(wire)}, nil

	case *rsa.PublicKey:
		if k == nil {
			return PublicKey{}, &MalformedEnvelopeError{
				Field:  "rsa",
				Reason: "RSA public key is nil",
			}
		}
		eBig := big.NewInt(int64(k.E))
		if err := validateRSAParams(k.N, eBig); err != nil {
			return PublicKey{}, err
		}
		wire, err := encodePublicKeyWire(KeyRSA, k)
		if err != nil {
			return PublicKey{}, err
		}
		return PublicKey{alg: KeyRSA, wire: string(wire)}, nil

	default:
		return PublicKey{}, &UnsupportedKeyAlgorithmError{
			Reason: "unsupported crypto.PublicKey type",
		}
	}
}

func sigAlgorithmCompatibleWithKey(keyAlg KeyAlgorithm, sigAlg SignatureAlgorithm) bool {
	switch keyAlg {
	case KeyEd25519:
		return sigAlg == SigEd25519
	case KeyECDSAP256:
		return sigAlg == SigECDSAP256
	case KeyECDSAP384:
		return sigAlg == SigECDSAP384
	case KeyECDSAP521:
		return sigAlg == SigECDSAP521
	case KeyRSA:
		return sigAlg == SigRSASHA256 || sigAlg == SigRSASHA512
	default:
		return false
	}
}

type asn1ECDSASig struct {
	R, S *big.Int
}

func verifySignatureBlob(pubKey PublicKey, data, sigBlob []byte) (SignatureAlgorithm, error) {
	cryptoPub, err := pubKey.decodeCrypto()
	if err != nil {
		return "", err
	}
	r := sshReader{rem: sigBlob}
	sigAlgStr, err := r.readString("sig_algorithm")
	if err != nil {
		return "", err
	}
	if sigAlgStr == "ssh-rsa" {
		return "", &UnsupportedKeyAlgorithmError{
			Algorithm: sigAlgStr,
			Reason:    "legacy SHA-1 ssh-rsa signatures are rejected",
		}
	}
	sigAlg := SignatureAlgorithm(sigAlgStr)
	if !sigAlg.Valid() {
		return "", &UnsupportedKeyAlgorithmError{
			Algorithm: sigAlgStr,
			Reason:    "unsupported SSH signature algorithm",
		}
	}
	inner, err := r.readBytes("sig_bytes")
	if err != nil {
		return "", err
	}
	if !r.empty() {
		return "", &MalformedEnvelopeError{
			Field:  "signature",
			Reason: "trailing bytes in SSH signature blob",
		}
	}
	if !sigAlgorithmCompatibleWithKey(pubKey.alg, sigAlg) {
		return "", &InvalidSignatureError{
			Reason: "signature algorithm is incompatible with public key",
		}
	}

	switch sigAlg {
	case SigEd25519:
		if len(inner) != ed25519.SignatureSize {
			return "", &MalformedEnvelopeError{
				Field:  "ed25519.sig",
				Reason: "Ed25519 signature must be 64 bytes",
			}
		}
		if !ed25519.Verify(cryptoPub.(ed25519.PublicKey), data, inner) {
			return "", &InvalidSignatureError{Reason: "Ed25519 signature verification failed"}
		}
		return sigAlg, nil

	case SigECDSAP256, SigECDSAP384, SigECDSAP521:
		ir := sshReader{rem: inner}
		rVal, err := ir.readPositiveMPInt("ecdsa.r")
		if err != nil {
			return "", err
		}
		sVal, err := ir.readPositiveMPInt("ecdsa.s")
		if err != nil {
			return "", err
		}
		if !ir.empty() {
			return "", &MalformedEnvelopeError{
				Field:  "ecdsa.sig",
				Reason: "trailing bytes in ECDSA signature inner blob",
			}
		}
		var digest []byte
		switch sigAlg {
		case SigECDSAP256:
			sum := sha256.Sum256(data)
			digest = sum[:]
		case SigECDSAP384:
			sum := sha512.Sum384(data)
			digest = sum[:]
		case SigECDSAP521:
			sum := sha512.Sum512(data)
			digest = sum[:]
		}
		if !ecdsa.Verify(cryptoPub.(*ecdsa.PublicKey), digest, rVal, sVal) {
			return "", &InvalidSignatureError{Reason: "ECDSA signature verification failed"}
		}
		return sigAlg, nil

	case SigRSASHA256, SigRSASHA512:
		rsaPub := cryptoPub.(*rsa.PublicKey)
		var (
			hashFunc crypto.Hash
			digest   []byte
		)
		if sigAlg == SigRSASHA256 {
			hashFunc = crypto.SHA256
			sum := sha256.Sum256(data)
			digest = sum[:]
		} else {
			hashFunc = crypto.SHA512
			sum := sha512.Sum512(data)
			digest = sum[:]
		}
		if err := rsa.VerifyPKCS1v15(rsaPub, hashFunc, digest, inner); err != nil {
			return "", &InvalidSignatureError{Reason: "RSA signature verification failed"}
		}
		return sigAlg, nil

	default:
		return "", &UnsupportedKeyAlgorithmError{
			Algorithm: sigAlgStr,
			Reason:    "unsupported SSH signature algorithm",
		}
	}
}

func signDataBlob(signer crypto.Signer, pubKey PublicKey, rsaSigAlg SignatureAlgorithm, data []byte) ([]byte, error) {
	cryptoPub, err := pubKey.decodeCrypto()
	if err != nil {
		return nil, err
	}

	switch pubKey.alg {
	case KeyEd25519:
		rawSig, err := signer.Sign(rand.Reader, data, crypto.Hash(0))
		if err != nil {
			return nil, err
		}
		if len(rawSig) != ed25519.SignatureSize {
			return nil, &InvalidSignatureError{Reason: "crypto.Signer returned invalid Ed25519 signature length"}
		}
		out, err := appendSSHString(nil, string(SigEd25519), "sig_algorithm")
		if err != nil {
			return nil, err
		}
		return appendSSHBytes(out, rawSig, "sig_bytes")

	case KeyECDSAP256, KeyECDSAP384, KeyECDSAP521:
		curve, _, _, _ := ecdsaCurveParams(pubKey.alg)
		curveN := curve.Params().N
		var (
			sigAlg   SignatureAlgorithm
			hashFunc crypto.Hash
			digest   []byte
		)
		switch pubKey.alg {
		case KeyECDSAP256:
			sigAlg = SigECDSAP256
			hashFunc = crypto.SHA256
			sum := sha256.Sum256(data)
			digest = sum[:]
		case KeyECDSAP384:
			sigAlg = SigECDSAP384
			hashFunc = crypto.SHA384
			sum := sha512.Sum384(data)
			digest = sum[:]
		case KeyECDSAP521:
			sigAlg = SigECDSAP521
			hashFunc = crypto.SHA512
			sum := sha512.Sum512(data)
			digest = sum[:]
		}
		derSig, err := signer.Sign(rand.Reader, digest, hashFunc)
		if err != nil {
			return nil, err
		}
		var parsed asn1ECDSASig
		rest, err := asn1.Unmarshal(derSig, &parsed)
		if err != nil || len(rest) != 0 ||
			parsed.R == nil || parsed.S == nil ||
			parsed.R.Sign() <= 0 || parsed.S.Sign() <= 0 ||
			parsed.R.Cmp(curveN) >= 0 || parsed.S.Cmp(curveN) >= 0 {
			return nil, &InvalidSignatureError{Reason: "crypto.Signer returned malformed or out-of-range ASN.1 ECDSA signature"}
		}
		canonicalDER, err := asn1.Marshal(parsed)
		if err != nil || !bytes.Equal(canonicalDER, derSig) {
			return nil, &InvalidSignatureError{Reason: "crypto.Signer returned non-canonical ASN.1 ECDSA signature"}
		}
		inner, err := appendPositiveMPInt(nil, parsed.R, "ecdsa.r")
		if err != nil {
			return nil, err
		}
		if inner, err = appendPositiveMPInt(inner, parsed.S, "ecdsa.s"); err != nil {
			return nil, err
		}
		out, err := appendSSHString(nil, string(sigAlg), "sig_algorithm")
		if err != nil {
			return nil, err
		}
		return appendSSHBytes(out, inner, "sig_bytes")

	case KeyRSA:
		var (
			hashFunc crypto.Hash
			digest   []byte
		)
		switch rsaSigAlg {
		case SigRSASHA256:
			hashFunc = crypto.SHA256
			sum := sha256.Sum256(data)
			digest = sum[:]
		case SigRSASHA512:
			hashFunc = crypto.SHA512
			sum := sha512.Sum512(data)
			digest = sum[:]
		default:
			return nil, &InvalidOptionsError{
				Option: "RSASignatureAlgorithm",
				Value:  string(rsaSigAlg),
				Reason: "RSA signature algorithm must be rsa-sha2-256 or rsa-sha2-512",
			}
		}
		rawSig, err := signer.Sign(rand.Reader, digest, hashFunc)
		if err != nil {
			return nil, err
		}
		if len(rawSig) != cryptoPub.(*rsa.PublicKey).Size() {
			return nil, &InvalidSignatureError{Reason: "crypto.Signer returned invalid RSA signature length"}
		}
		out, err := appendSSHString(nil, string(rsaSigAlg), "sig_algorithm")
		if err != nil {
			return nil, err
		}
		return appendSSHBytes(out, rawSig, "sig_bytes")

	default:
		return nil, &UnsupportedKeyAlgorithmError{
			Algorithm: string(pubKey.alg),
			Reason:    "unsupported SSH signing key algorithm",
		}
	}
}
