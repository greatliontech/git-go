package sshsig

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBuildParseAndVerifyUserCertificatesAllAlgorithms(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-sshsig-certificates",
		"REQ-sshsig-certificate-verification",
	)

	ctx := context.Background()
	signers := allSignerFixtures()
	fx := getKeyFixtures()

	for _, subj := range signers {
		t.Run(subj.name, func(t *testing.T) {
			t.Parallel()
			spec := DefaultUserCertificateSpec(subj.pub, "key-"+subj.name, "alice", "developers")
			spec.Serial = 4242
			spec.ValidAfter = 1700000000
			spec.ValidBefore = 1900000000
			spec.RSASignatureAlgorithm = subj.rsaSigAlg
			// Supply unsorted critical options & extensions to verify BuildUserCertificate sorts lexically.
			nsOptData, _ := appendSSHString(nil, "git,file", "ns")
			spec.CriticalOptions = []CertificateOption{
				{Name: "z-custom", Data: []byte{1}},
				{Name: "namespaces", Data: nsOptData},
			}
			spec.Extensions = []CertificateOption{
				{Name: "permit-user-rc"},
				{Name: "permit-pty"},
			}

			// Test with both Ed25519 CA and RSA CA.
			for _, caCase := range []struct {
				name   string
				signer crypto.Signer
				pub    PublicKey
				rsaAlg SignatureAlgorithm
			}{
				{name: "ed25519_ca", signer: fx.altEdPriv, pub: fx.altEdPub, rsaAlg: SigRSASHA512},
				{name: "rsa_sha256_ca", signer: fx.altRSAPriv, pub: fx.altRSAPub, rsaAlg: SigRSASHA256},
				{name: "rsa_sha512_ca", signer: fx.altRSAPriv, pub: fx.altRSAPub, rsaAlg: SigRSASHA512},
			} {
				s := spec
				s.RSASignatureAlgorithm = caCase.rsaAlg
				cert, err := BuildUserCertificate(ctx, s, caCase.signer)
				if err != nil {
					t.Fatalf("%s BuildUserCertificate: %v", caCase.name, err)
				}
				if err := cert.VerifyCA(); err != nil {
					t.Fatalf("%s VerifyCA: %v", caCase.name, err)
				}
				wire, err := cert.WireBytes()
				if err != nil {
					t.Fatalf("%s WireBytes: %v", caCase.name, err)
				}
				parsed, err := ParseCertificate(wire)
				if err != nil {
					t.Fatalf("%s ParseCertificate: %v", caCase.name, err)
				}
				if err := parsed.VerifyCA(); err != nil {
					t.Fatalf("%s parsed.VerifyCA: %v", caCase.name, err)
				}
				rewired, err := parsed.WireBytes()
				if err != nil || !bytes.Equal(rewired, wire) {
					t.Fatalf("%s ParseCertificate -> WireBytes byte-for-byte mismatch", caCase.name)
				}
				if !parsed.SubjectKey.Equal(subj.pub) ||
					!parsed.SignatureKey.Equal(caCase.pub) ||
					parsed.Serial != 4242 ||
					parsed.Type != CertTypeUser ||
					parsed.KeyID != "key-"+subj.name ||
					!slices.Equal(parsed.Principals, []string{"alice", "developers"}) ||
					parsed.ValidAfter != 1700000000 ||
					parsed.ValidBefore != 1900000000 ||
					len(parsed.CriticalOptions) != 2 ||
					parsed.CriticalOptions[0].Name != "namespaces" ||
					parsed.CriticalOptions[1].Name != "z-custom" ||
					len(parsed.Extensions) != 2 ||
					parsed.Extensions[0].Name != "permit-pty" {
					t.Fatalf("%s parsed metadata mismatch: %+v", caCase.name, parsed)
				}

				// Tampering with Serial invalidates CA signature!
				tampered := cloneCertificate(parsed)
				tampered.Serial++
				if err := tampered.VerifyCA(); !errors.Is(err, ErrInvalidCertificate) {
					t.Fatalf("%s tampered Serial VerifyCA err = %v, want ErrInvalidCertificate", caCase.name, err)
				}
			}
		})
	}
}

func TestCertificateRejectionInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-sshsig-certificates",
		"REQ-sshsig-certificate-verification",
	)

	ctx := context.Background()
	fx := getKeyFixtures()

	baseCert, err := BuildUserCertificate(ctx, DefaultUserCertificateSpec(fx.edPub, "alice-id", "alice"), fx.altEdPriv)
	if err != nil {
		t.Fatalf("BuildUserCertificate: %v", err)
	}
	baseWire, err := baseCert.WireBytes()
	if err != nil {
		t.Fatalf("WireBytes: %v", err)
	}

	// 1. Host certificate (type == 2) rejected on both SignedPrefixBytes and ParseCertificate.
	hostCert := cloneCertificate(baseCert)
	hostCert.Type = CertTypeHost
	if _, err := hostCert.SignedPrefixBytes(); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("host cert SignedPrefixBytes err = %v, want ErrInvalidCertificate", err)
	}
	// Construct raw wire with type = CertTypeHost (2).
	var hostWire []byte
	hostWire, _ = appendSSHString(hostWire, CertEd25519, "alg")
	hostWire, _ = appendSSHBytes(hostWire, baseCert.Nonce, "nonce")
	hostWire, _ = appendKeyBody(hostWire, fx.edPub.Algorithm(), fx.edPub.CryptoPublicKey())
	hostWire = appendUint64(hostWire, 1)
	hostWire = appendUint32(hostWire, CertTypeHost)
	hostWire, _ = appendSSHString(hostWire, "host.example.com", "key_id")
	hostWire, _ = appendSSHBytes(hostWire, nil, "principals")
	hostWire = appendUint64(hostWire, 0)
	hostWire = appendUint64(hostWire, ValidBeforeForever)
	hostWire, _ = appendSSHBytes(hostWire, nil, "crit")
	hostWire, _ = appendSSHBytes(hostWire, nil, "ext")
	hostWire, _ = appendSSHBytes(hostWire, nil, "res")
	hostWire, _ = appendSSHBytes(hostWire, fx.altEdPub.WireBytes(), "sig_key")
	hostWire, _ = appendSSHBytes(hostWire, baseCert.SignatureBlob, "sig")
	if _, err := ParseCertificate(hostWire); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("ParseCertificate(host cert) err = %v, want ErrInvalidCertificate", err)
	}

	// 2. Nested certificate inside signature_key rejected!
	var nestedWire []byte
	nestedWire, _ = appendSSHString(nestedWire, CertEd25519, "alg")
	nestedWire, _ = appendSSHBytes(nestedWire, baseCert.Nonce, "nonce")
	nestedWire, _ = appendKeyBody(nestedWire, fx.edPub.Algorithm(), fx.edPub.CryptoPublicKey())
	nestedWire = appendUint64(nestedWire, 1)
	nestedWire = appendUint32(nestedWire, CertTypeUser)
	nestedWire, _ = appendSSHString(nestedWire, "nested", "key_id")
	nestedWire, _ = appendSSHBytes(nestedWire, nil, "principals")
	nestedWire = appendUint64(nestedWire, 0)
	nestedWire = appendUint64(nestedWire, ValidBeforeForever)
	nestedWire, _ = appendSSHBytes(nestedWire, nil, "crit")
	nestedWire, _ = appendSSHBytes(nestedWire, nil, "ext")
	nestedWire, _ = appendSSHBytes(nestedWire, nil, "res")
	nestedWire, _ = appendSSHBytes(nestedWire, baseWire, "sig_key_is_cert")
	nestedWire, _ = appendSSHBytes(nestedWire, baseCert.SignatureBlob, "sig")
	if _, err := ParseCertificate(nestedWire); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("ParseCertificate(nested cert CA) err = %v, want ErrInvalidCertificate", err)
	}

	// 3. Legacy SHA-1 "ssh-rsa" CA signature rejected with ErrUnsupportedKeyAlgorithm!
	rsaCACert, err := BuildUserCertificate(ctx, DefaultUserCertificateSpec(fx.edPub, "alice-id", "alice"), fx.altRSAPriv)
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := rsaCACert.SignedPrefixBytes()
	if err != nil {
		t.Fatal(err)
	}
	_ = prefix
	legacyCASigBytes, err := rsa.SignPKCS1v15(rand.Reader, fx.altRSAPriv, crypto.SHA1, make([]byte, 20))
	if err != nil {
		t.Fatal(err)
	}
	var legacyCASigBlob []byte
	legacyCASigBlob, _ = appendSSHString(legacyCASigBlob, "ssh-rsa", "sig_alg")
	legacyCASigBlob, _ = appendSSHBytes(legacyCASigBlob, legacyCASigBytes, "sig")
	rsaCACert.SignatureBlob = legacyCASigBlob
	if err := rsaCACert.VerifyCA(); !errors.Is(err, ErrUnsupportedKeyAlgorithm) {
		t.Fatalf("legacy SHA-1 ssh-rsa CA sig err = %v, want ErrUnsupportedKeyAlgorithm", err)
	}

	// 4. Duplicate or unsorted CriticalOptions rejected.
	dupOptCert := cloneCertificate(baseCert)
	dupOptCert.CriticalOptions = []CertificateOption{{Name: "a"}, {Name: "a"}}
	if _, err := dupOptCert.SignedPrefixBytes(); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("duplicate CriticalOptions err = %v, want ErrInvalidCertificate", err)
	}
	unsortedOptCert := cloneCertificate(baseCert)
	unsortedOptCert.CriticalOptions = []CertificateOption{{Name: "b"}, {Name: "a"}}
	if _, err := unsortedOptCert.SignedPrefixBytes(); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("unsorted CriticalOptions err = %v, want ErrInvalidCertificate", err)
	}

	// 5. Raw public key passed to ParseCertificate rejected with ErrInvalidCertificate;
	// unsupported cert algorithm rejected with ErrUnsupportedKeyAlgorithm; trailing bytes rejected.
	if _, err := ParseCertificate(fx.edPub.WireBytes()); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("raw key in ParseCertificate err = %v, want ErrInvalidCertificate", err)
	}
	unsupCertAlg, _ := appendSSHString(nil, "ssh-dss-cert-v01@openssh.com", "alg")
	if _, err := ParseCertificate(unsupCertAlg); !errors.Is(err, ErrUnsupportedKeyAlgorithm) {
		t.Fatalf("unsupported cert alg err = %v, want ErrUnsupportedKeyAlgorithm", err)
	}
	if _, err := ParseCertificate(append(bytes.Clone(baseWire), 0x00)); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("trailing byte cert err = %v, want ErrInvalidCertificate", err)
	}

	// 6. BuildUserCertificate validates RSASignatureAlgorithm on non-RSA CA and validates
	// Principals/CriticalOptions/Extensions ahead of context cancellation.
	badRSASpec := DefaultUserCertificateSpec(fx.edPub, "alice-id", "alice")
	badRSASpec.RSASignatureAlgorithm = "ssh-rsa"
	if _, err := BuildUserCertificate(ctx, badRSASpec, fx.altEdPriv); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("non-RSA CA with ssh-rsa RSASignatureAlgorithm err = %v, want ErrInvalidOptions", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	emptyPrinSpec := DefaultUserCertificateSpec(fx.edPub, "alice-id", "")
	if _, err := BuildUserCertificate(canceledCtx, emptyPrinSpec, fx.altEdPriv); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("empty principal on cancelled ctx err = %v, want ErrInvalidCertificate ahead of ctx.Err()", err)
	}
	dupCritSpec := DefaultUserCertificateSpec(fx.edPub, "alice-id", "alice")
	dupCritSpec.CriticalOptions = []CertificateOption{{Name: "dup"}, {Name: "dup"}}
	if _, err := BuildUserCertificate(canceledCtx, dupCritSpec, fx.altEdPriv); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("duplicate CriticalOptions on cancelled ctx err = %v, want ErrInvalidCertificate ahead of ctx.Err()", err)
	}
	emptyExtSpec := DefaultUserCertificateSpec(fx.edPub, "alice-id", "alice")
	emptyExtSpec.Extensions = []CertificateOption{{Name: ""}}
	if _, err := BuildUserCertificate(canceledCtx, emptyExtSpec, fx.altEdPriv); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("empty Extension name on cancelled ctx err = %v, want ErrInvalidCertificate ahead of ctx.Err()", err)
	}
	if _, err := BuildUserCertificate(canceledCtx, DefaultUserCertificateSpec(fx.edPub, "alice-id", "alice"), fx.altEdPriv); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid spec on cancelled ctx err = %v, want context.Canceled", err)
	}
}

func TestRapidCertificateRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-sshsig-certificates",
		"REQ-sshsig-certificate-verification",
	)

	ctx := context.Background()
	fx := getKeyFixtures()
	rapid.Check(t, func(rt *rapid.T) {
		serial := rapid.Uint64().Draw(rt, "serial")
		keyID := rapid.StringMatching(`[a-z0-9_-]{0,24}`).Draw(rt, "keyID")
		nPrincipals := rapid.IntRange(0, 4).Draw(rt, "nPrincipals")
		principals := make([]string, nPrincipals)
		for i := range nPrincipals {
			principals[i] = rapid.StringMatching(`[a-z0-9@.]{1,16}`).Draw(rt, "principal")
		}
		validAfter := rapid.Uint64().Draw(rt, "validAfter")
		validBefore := rapid.Uint64().Draw(rt, "validBefore")

		spec := DefaultUserCertificateSpec(fx.p256Pub, keyID, principals...)
		spec.Serial = serial
		spec.ValidAfter = validAfter
		spec.ValidBefore = validBefore

		cert, err := BuildUserCertificate(ctx, spec, fx.edPriv)
		if err != nil {
			rt.Fatalf("BuildUserCertificate: %v", err)
		}
		wire, err := cert.WireBytes()
		if err != nil {
			rt.Fatalf("WireBytes: %v", err)
		}
		parsed, err := ParseCertificate(wire)
		if err != nil {
			rt.Fatalf("ParseCertificate: %v", err)
		}
		if err := parsed.VerifyCA(); err != nil {
			rt.Fatalf("VerifyCA: %v", err)
		}
		rewired, err := parsed.WireBytes()
		if err != nil || !bytes.Equal(rewired, wire) {
			rt.Fatalf("WireBytes round-trip mismatch")
		}
	})
}
