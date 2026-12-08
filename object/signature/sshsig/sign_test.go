package sshsig

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestNewSignerCommitAndTagRoundTripsAndErrorHandling(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-sshsig-wire-envelope",
		"REQ-sshsig-preimage",
		"REQ-sshsig-armor",
		"REQ-sshsig-key-algorithms",
		"REQ-sshsig-certificates",
		"REQ-sshsig-certificate-verification",
		"REQ-sshsig-adapters",
	)

	ctx := context.Background()
	fx := getKeyFixtures()

	// 1. Option validation errors on NewSigner & SignBinary.
	if _, err := NewSigner(nil, DefaultSignOptions()); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("nil signer err = %v, want ErrInvalidOptions", err)
	}
	if _, err := NewSigner(fx.edPriv, SignOptions{Namespace: "", HashAlgorithm: HashSHA512}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("empty Namespace err = %v, want ErrInvalidOptions", err)
	}
	if _, err := NewSigner(fx.edPriv, SignOptions{Namespace: "git", HashAlgorithm: "sha1"}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("sha1 HashAlgorithm err = %v, want ErrInvalidOptions", err)
	}
	if _, err := NewSigner(fx.rsaPriv, SignOptions{Namespace: "git", HashAlgorithm: HashSHA512, RSASignatureAlgorithm: "ssh-rsa"}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("ssh-rsa RSASignatureAlgorithm err = %v, want ErrInvalidOptions", err)
	}
	if _, err := NewSigner(fx.edPriv, SignOptions{Namespace: "git", HashAlgorithm: HashSHA512, RSASignatureAlgorithm: "ssh-rsa"}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("non-RSA ssh-rsa RSASignatureAlgorithm err = %v, want ErrInvalidOptions", err)
	}

	// Certificate subject mismatch & bad CA signature rejected at NewSigner time!
	wrongSubjCert, err := BuildUserCertificate(ctx, DefaultUserCertificateSpec(fx.p256Pub, "wrong", "alice"), fx.altEdPriv)
	if err != nil {
		t.Fatal(err)
	}
	badSubjOpts := DefaultSignOptions()
	badSubjOpts.Certificate = wrongSubjCert
	if _, err := NewSigner(fx.edPriv, badSubjOpts); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("mismatched Certificate.SubjectKey err = %v, want ErrInvalidOptions", err)
	}

	tamperedCert := cloneCertificate(wrongSubjCert)
	tamperedCert.Serial = 999
	tamperedOpts := DefaultSignOptions()
	tamperedOpts.Certificate = tamperedCert
	if _, err := NewSigner(fx.p256Priv, tamperedOpts); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("tampered Certificate CA sig err = %v, want ErrInvalidCertificate", err)
	}

	// Defensive copy of Certificate in NewSigner: mutating caller's struct after NewSigner does not corrupt signatures!
	validCert, err := BuildUserCertificate(ctx, DefaultUserCertificateSpec(fx.edPub, "orig-id", "alice"), fx.altEdPriv)
	if err != nil {
		t.Fatal(err)
	}
	mutOpts := DefaultSignOptions()
	mutOpts.Certificate = validCert
	edCertSigner, err := NewSigner(fx.edPriv, mutOpts)
	if err != nil {
		t.Fatalf("NewSigner(validCert): %v", err)
	}
	validCert.Serial = 1234567
	validCert.SignatureBlob = nil
	sigOut, err := edCertSigner.Sign(ctx, []byte("payload\n"))
	if err != nil {
		t.Fatalf("Sign after caller mutated Certificate: %v", err)
	}
	if _, err := VerifyArmored(ctx, []byte("payload\n"), sigOut, DefaultVerifyOptions()); err != nil {
		t.Fatalf("VerifyArmored after caller mutated Certificate: %v", err)
	}

	// 2. crypto.Signer failure wrapped as signature.FunctionFailureError; cancellation propagated!
	commitSHA1, tagSHA1, err := buildUnsignedTestCommitAndTag(ctx, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	hsmErr := errors.New("hardware token disconnected")
	failSigner, err := NewSigner(&failingCryptoSigner{pub: fx.edPub.CryptoPublicKey(), signErr: hsmErr}, DefaultSignOptions())
	if err != nil {
		t.Fatal(err)
	}
	_, err = signature.SignCommit(ctx, commitSHA1, failSigner)
	if !errors.Is(err, signature.ErrFunctionFailed) {
		t.Fatalf("failing crypto.Signer err = %v, want signature.ErrFunctionFailed", err)
	}
	var fnFail *signature.FunctionFailureError
	if !errors.As(err, &fnFail) || !errors.Is(fnFail.Cause, hsmErr) {
		t.Fatalf("FunctionFailureError.Cause = %v, want %v", err, hsmErr)
	}

	sigCtx, sigCancel := context.WithCancel(ctx)
	cancelSigner, err := NewSigner(&failingCryptoSigner{pub: fx.edPub.CryptoPublicKey(), cancelFn: sigCancel, signErr: hsmErr}, DefaultSignOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signature.SignTag(sigCtx, tagSHA1, cancelSigner); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled SignTag err = %v, want context.Canceled", err)
	}

	// 3. Full matrix: SHA-1 & SHA-256 commits & tags x all 6 key/sig fixtures x (raw key, user certificate) x (sha256, sha512).
	verifier, err := NewVerifier(TrustAny(), DefaultVerifyOptions())
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	for _, objFmt := range []object.Format{object.SHA1, object.SHA256} {
		uCommit, uTag, err := buildUnsignedTestCommitAndTag(ctx, objFmt)
		if err != nil {
			t.Fatal(err)
		}
		for _, nf := range allSignerFixtures() {
			for _, hashAlg := range []HashAlgorithm{HashSHA256, HashSHA512} {
				for _, withCert := range []bool{false, true} {
					opts := SignOptions{
						Namespace:             DefaultNamespace,
						HashAlgorithm:         hashAlg,
						RSASignatureAlgorithm: nf.rsaSigAlg,
					}
					if withCert {
						c, cErr := BuildUserCertificate(ctx, DefaultUserCertificateSpec(nf.pub, "id-"+nf.name, "alice"), fx.altEdPriv)
						if cErr != nil {
							t.Fatal(cErr)
						}
						opts.Certificate = c
					}
					signer, err := NewSigner(nf.signer, opts)
					if err != nil {
						t.Fatalf("%s/%s/%s/cert=%v NewSigner: %v", objFmt, nf.name, hashAlg, withCert, err)
					}

					sc, err := signature.SignCommit(ctx, uCommit, signer)
					if err != nil {
						t.Fatalf("%s/%s/%s/cert=%v SignCommit: %v", objFmt, nf.name, hashAlg, withCert, err)
					}
					vc, err := signature.Verify(ctx, sc, verifier)
					if err != nil || !vc.Signed || !vc.Valid || vc.Fingerprint != nf.pub.Fingerprint() {
						t.Fatalf("%s/%s/%s/cert=%v Verify(commit) = (%+v, %v)", objFmt, nf.name, hashAlg, withCert, vc, err)
					}

					st, err := signature.SignTag(ctx, uTag, signer)
					if err != nil {
						t.Fatalf("%s/%s/%s/cert=%v SignTag: %v", objFmt, nf.name, hashAlg, withCert, err)
					}
					vt, err := signature.Verify(ctx, st, verifier)
					if err != nil || !vt.Signed || !vt.Valid || vt.Fingerprint != nf.pub.Fingerprint() {
						t.Fatalf("%s/%s/%s/cert=%v Verify(tag) = (%+v, %v)", objFmt, nf.name, hashAlg, withCert, vt, err)
					}
				}
			}
		}
	}
}
