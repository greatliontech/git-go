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
	"encoding/asn1"
	"encoding/base64"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPublicKeyParseFormatFingerprintAndSignatureAlgorithms(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-sshsig-key-algorithms")

	var zeroKey PublicKey
	if !zeroKey.IsZero() || zeroKey.WireBytes() != nil || zeroKey.CryptoPublicKey() != nil || zeroKey.Fingerprint() != "" || zeroKey.Equal(zeroKey) {
		t.Fatalf("zero PublicKey invariants violated")
	}
	if zeroKey != (PublicKey{}) {
		t.Fatalf("zero PublicKey == comparison failed")
	}

	// Verify PublicKey value comparability (pk1 == pk2 and map[PublicKey]string) across all 5 key algorithms.
	keyMap := make(map[PublicKey]string)
	for _, nf := range allSignerFixtures() {
		fromWire, err := ParsePublicKey(nf.pub.WireBytes())
		if err != nil {
			t.Fatalf("%s ParsePublicKey: %v", nf.name, err)
		}
		fromCrypto, err := PublicKeyFromCrypto(nf.signer.Public())
		if err != nil {
			t.Fatalf("%s PublicKeyFromCrypto: %v", nf.name, err)
		}
		if fromWire != nf.pub || fromCrypto != nf.pub || fromWire != fromCrypto {
			t.Fatalf("%s PublicKey == failed across independently constructed instances", nf.name)
		}
		keyMap[fromWire] = nf.name
		if got, ok := keyMap[fromCrypto]; !ok || got != nf.name {
			t.Fatalf("%s map[PublicKey]string lookup = (%q, %v), want (%q, true)", nf.name, got, ok, nf.name)
		}
	}
	fxCmp := getKeyFixtures()
	if fxCmp.edPub == fxCmp.altEdPub || fxCmp.rsaPub == fxCmp.altRSAPub || fxCmp.edPub == fxCmp.p256Pub {
		t.Fatalf("distinct PublicKeys compared equal with ==")
	}

	for _, nf := range allSignerFixtures() {
		t.Run(nf.name, func(t *testing.T) {
			t.Parallel()
			wire := nf.pub.WireBytes()
			parsed, err := ParsePublicKey(wire)
			if err != nil {
				t.Fatalf("ParsePublicKey: %v", err)
			}
			if !parsed.Equal(nf.pub) || parsed.Algorithm() != nf.pub.Algorithm() {
				t.Fatalf("parsed PublicKey mismatch")
			}

			sum := sha256.Sum256(wire)
			wantFP := "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
			if gotFP := parsed.Fingerprint(); gotFP != wantFP || !strings.HasPrefix(gotFP, "SHA256:") || strings.Contains(gotFP, "=") {
				t.Fatalf("Fingerprint = %q, want %q", gotFP, wantFP)
			}

			// Mutating returned WireBytes or CryptoPublicKey must not mutate PublicKey.
			mutWire := parsed.WireBytes()
			mutWire[0] ^= 0xff
			if !bytes.Equal(parsed.WireBytes(), wire) {
				t.Fatalf("WireBytes leaked internal slice")
			}
			switch cp := parsed.CryptoPublicKey().(type) {
			case ed25519.PublicKey:
				cp[0] ^= 0xff
			case *ecdsa.PublicKey:
				cp.X.SetInt64(1)
			case *rsa.PublicKey:
				cp.N.SetInt64(3)
			}
			reparsed, err := PublicKeyFromCrypto(parsed.CryptoPublicKey())
			if err != nil || !reparsed.Equal(parsed) {
				t.Fatalf("CryptoPublicKey leaked mutable internal state: %v", err)
			}

			// Sign and verify preimage blob round-trip.
			msg := []byte("sample sshsig preimage bytes for " + nf.name)
			sigBlob, err := signDataBlob(nf.signer, nf.pub, nf.rsaSigAlg, msg)
			if err != nil {
				t.Fatalf("signDataBlob: %v", err)
			}
			gotSigAlg, err := verifySignatureBlob(parsed, msg, sigBlob)
			if err != nil {
				t.Fatalf("verifySignatureBlob: %v", err)
			}
			if nf.pub.Algorithm() == KeyRSA && gotSigAlg != nf.rsaSigAlg {
				t.Fatalf("RSA sigAlg = %s, want %s", gotSigAlg, nf.rsaSigAlg)
			}

			// Tampered message fails with ErrInvalidSignature.
			if _, err := verifySignatureBlob(parsed, append(bytes.Clone(msg), '!'), sigBlob); !errors.Is(err, ErrInvalidSignature) {
				t.Fatalf("tampered message err = %v, want ErrInvalidSignature", err)
			}

			// Trailing byte on public key or signature blob fails with ErrMalformedEnvelope.
			if _, err := ParsePublicKey(append(bytes.Clone(wire), 0x00)); !errors.Is(err, ErrMalformedEnvelope) {
				t.Fatalf("trailing pubkey byte err = %v, want ErrMalformedEnvelope", err)
			}
			if _, err := verifySignatureBlob(parsed, msg, append(bytes.Clone(sigBlob), 0x00)); !errors.Is(err, ErrMalformedEnvelope) {
				t.Fatalf("trailing sig byte err = %v, want ErrMalformedEnvelope", err)
			}
		})
	}
}

func TestKeyAndSignatureRejectionInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-sshsig-key-algorithms")

	fx := getKeyFixtures()

	// 1. Nil and unsupported crypto.PublicKey types.
	if _, err := PublicKeyFromCrypto(nil); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("nil pubkey err = %v, want ErrInvalidOptions", err)
	}
	p224Priv, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PublicKeyFromCrypto(&p224Priv.PublicKey); !errors.Is(err, ErrUnsupportedKeyAlgorithm) {
		t.Fatalf("P-224 err = %v, want ErrUnsupportedKeyAlgorithm", err)
	}
	if _, err := PublicKeyFromCrypto("not-a-key"); !errors.Is(err, ErrUnsupportedKeyAlgorithm) {
		t.Fatalf("string pubkey err = %v, want ErrUnsupportedKeyAlgorithm", err)
	}

	// 2. Small (<1024-bit) or even RSA modulus / even exponent rejected.
	smallRSA := &rsa.PublicKey{N: new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 512), big.NewInt(1)), E: 65537}
	if _, err := PublicKeyFromCrypto(smallRSA); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("512-bit RSA err = %v, want ErrMalformedEnvelope", err)
	}
	evenRSA := &rsa.PublicKey{N: new(big.Int).Lsh(big.NewInt(1), 2047), E: 65537}
	if _, err := PublicKeyFromCrypto(evenRSA); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("even-N RSA err = %v, want ErrMalformedEnvelope", err)
	}
	evenExpRSA := &rsa.PublicKey{N: fx.rsaPriv.N, E: 65536}
	if _, err := PublicKeyFromCrypto(evenExpRSA); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("even-E RSA err = %v, want ErrMalformedEnvelope", err)
	}

	// 3. Unsupported wire key algorithms (including cert passed to ParsePublicKey).
	badAlgBlob, _ := appendSSHString(nil, "ssh-dss", "alg")
	if _, err := ParsePublicKey(badAlgBlob); !errors.Is(err, ErrUnsupportedKeyAlgorithm) {
		t.Fatalf("ssh-dss err = %v, want ErrUnsupportedKeyAlgorithm", err)
	}
	certAlgBlob, _ := appendSSHString(nil, CertEd25519, "alg")
	if _, err := ParsePublicKey(certAlgBlob); !errors.Is(err, ErrUnsupportedKeyAlgorithm) {
		t.Fatalf("cert alg in ParsePublicKey err = %v, want ErrUnsupportedKeyAlgorithm", err)
	}

	// 4. ECDSA curve mismatch and off-curve point rejected.
	var mismatchEC []byte
	mismatchEC, _ = appendSSHString(mismatchEC, string(KeyECDSAP256), "alg")
	mismatchEC, _ = appendSSHString(mismatchEC, "nistp384", "curve")
	qBytes, _ := fx.p256Priv.PublicKey.Bytes()
	mismatchEC, _ = appendSSHBytes(mismatchEC, qBytes, "q")
	if _, err := ParsePublicKey(mismatchEC); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("ECDSA curve mismatch err = %v, want ErrMalformedEnvelope", err)
	}

	offCurveQ := bytes.Clone(qBytes)
	offCurveQ[len(offCurveQ)-1] ^= 0x01
	var offCurveWire []byte
	offCurveWire, _ = appendSSHString(offCurveWire, string(KeyECDSAP256), "alg")
	offCurveWire, _ = appendSSHString(offCurveWire, "nistp256", "curve")
	offCurveWire, _ = appendSSHBytes(offCurveWire, offCurveQ, "q")
	if _, err := ParsePublicKey(offCurveWire); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("off-curve ECDSA err = %v, want ErrMalformedEnvelope", err)
	}

	// 5. Legacy SHA-1 "ssh-rsa" signature explicitly rejected with ErrUnsupportedKeyAlgorithm!
	sha1Digest := make([]byte, 20)
	legacyRSASig, err := rsa.SignPKCS1v15(rand.Reader, fx.rsaPriv, crypto.SHA1, sha1Digest)
	if err != nil {
		t.Fatalf("SignPKCS1v15(SHA1): %v", err)
	}
	var legacySigBlob []byte
	legacySigBlob, _ = appendSSHString(legacySigBlob, "ssh-rsa", "sig_alg")
	legacySigBlob, _ = appendSSHBytes(legacySigBlob, legacyRSASig, "sig_bytes")
	if _, err := verifySignatureBlob(fx.rsaPub, []byte("data"), legacySigBlob); !errors.Is(err, ErrUnsupportedKeyAlgorithm) {
		t.Fatalf("legacy SHA-1 ssh-rsa sig err = %v, want ErrUnsupportedKeyAlgorithm", err)
	}

	// 6. Mismatched key algorithm vs signature algorithm rejected with ErrInvalidSignature!
	edSigBlob, err := signDataBlob(fx.edPriv, fx.edPub, SigRSASHA512, []byte("data"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifySignatureBlob(fx.rsaPub, []byte("data"), edSigBlob); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("ed25519 sig against RSA key err = %v, want ErrInvalidSignature", err)
	}
	if _, err := verifySignatureBlob(fx.p256Pub, []byte("data"), edSigBlob); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("ed25519 sig against P-256 key err = %v, want ErrInvalidSignature", err)
	}

	// 7. Malformed crypto.Signer outputs in signDataBlob rejected across Ed25519, ECDSA, and RSA.
	for _, badEdLen := range []int{63, 65} {
		badEdSigner := &failingCryptoSigner{pub: fx.edPub.CryptoPublicKey(), badSigLen: make([]byte, badEdLen)}
		if _, err := signDataBlob(badEdSigner, fx.edPub, SigRSASHA512, []byte("data")); !errors.Is(err, ErrInvalidSignature) {
			t.Fatalf("Ed25519 len=%d signDataBlob err = %v, want ErrInvalidSignature", badEdLen, err)
		}
	}

	validDER, err := asn1.Marshal(asn1ECDSASig{R: big.NewInt(1), S: big.NewInt(1)})
	if err != nil {
		t.Fatal(err)
	}
	innerTrailingDER, err := asn1.Marshal(struct {
		R, S  *big.Int
		Extra int
	}{R: big.NewInt(1), S: big.NewInt(1), Extra: 7})
	if err != nil {
		t.Fatal(err)
	}
	zeroRDER, err := asn1.Marshal(asn1ECDSASig{R: big.NewInt(0), S: big.NewInt(1)})
	if err != nil {
		t.Fatal(err)
	}
	negSDER, err := asn1.Marshal(asn1ECDSASig{R: big.NewInt(1), S: big.NewInt(-1)})
	if err != nil {
		t.Fatal(err)
	}
	p256N := elliptic.P256().Params().N
	overflowRDER, err := asn1.Marshal(asn1ECDSASig{R: new(big.Int).Set(p256N), S: big.NewInt(1)})
	if err != nil {
		t.Fatal(err)
	}
	overflowSDER, err := asn1.Marshal(asn1ECDSASig{R: big.NewInt(1), S: new(big.Int).Set(p256N)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		der  []byte
	}{
		{name: "outer_trailing_bytes", der: append(bytes.Clone(validDER), 0x00)},
		{name: "inner_sequence_trailing_field", der: innerTrailingDER},
		{name: "non_minimal_ber_seq_len", der: []byte{0x30, 0x81, 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x01}},
		{name: "zero_r", der: zeroRDER},
		{name: "negative_s", der: negSDER},
		{name: "r_ge_curve_n", der: overflowRDER},
		{name: "s_ge_curve_n", der: overflowSDER},
	} {
		badECSigner := &failingCryptoSigner{pub: fx.p256Pub.CryptoPublicKey(), badSigLen: tc.der}
		if _, err := signDataBlob(badECSigner, fx.p256Pub, SigRSASHA512, []byte("data")); !errors.Is(err, ErrInvalidSignature) {
			t.Fatalf("ECDSA %s signDataBlob err = %v, want ErrInvalidSignature", tc.name, err)
		}
	}

	for _, badRSALen := range []int{255, 257} {
		badRSASigner := &failingCryptoSigner{pub: fx.rsaPub.CryptoPublicKey(), badSigLen: make([]byte, badRSALen)}
		if _, err := signDataBlob(badRSASigner, fx.rsaPub, SigRSASHA512, []byte("data")); !errors.Is(err, ErrInvalidSignature) {
			t.Fatalf("RSA len=%d signDataBlob err = %v, want ErrInvalidSignature", badRSALen, err)
		}
	}
}

func TestRapidEd25519AndECDSASignVerifyRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-sshsig-key-algorithms")

	fx := getKeyFixtures()
	rapid.Check(t, func(rt *rapid.T) {
		msg := rapid.SliceOfN(rapid.Byte(), 0, 256).Draw(rt, "msg")
		useECDSA := rapid.Bool().Draw(rt, "useECDSA")
		var (
			signer crypto.Signer = fx.edPriv
			pub                  = fx.edPub
		)
		if useECDSA {
			signer = fx.p256Priv
			pub = fx.p256Pub
		}
		sigBlob, err := signDataBlob(signer, pub, SigRSASHA512, msg)
		if err != nil {
			rt.Fatalf("signDataBlob: %v", err)
		}
		if _, err := verifySignatureBlob(pub, msg, sigBlob); err != nil {
			rt.Fatalf("verifySignatureBlob: %v", err)
		}
	})
}
