package sshsig

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestVerifyBinaryVerifyArmoredAndVerifierAdapter(t *testing.T) {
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

	// Panic check on nil context in TrustEvaluatorFunc.EvaluateTrust.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("expected TrustEvaluatorFunc.EvaluateTrust(nil, ...) to panic")
			}
		}()
		var fn TrustEvaluatorFunc
		_, _ = fn.EvaluateTrust(nil, TrustCandidate{})
	}()

	// Eager option and nil-trust validation in NewVerifier (symmetrical with NewSigner).
	if _, err := NewVerifier(nil, DefaultVerifyOptions()); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("NewVerifier(nil, ...) err = %v, want ErrInvalidOptions", err)
	}
	if _, err := NewVerifier(TrustAny(), VerifyOptions{}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("NewVerifier(TrustAny(), VerifyOptions{}) err = %v, want ErrInvalidOptions", err)
	}

	ctx := context.Background()
	fx := getKeyFixtures()
	payload := []byte("unsigned commit payload bytes\n")

	// Nil TrustEvaluatorFunc returns object.ErrCapabilityUnavailable, wrapped as signature.ErrFunctionFailed by VerifySplit.
	var nilTrustFn TrustEvaluatorFunc
	if _, err := nilTrustFn.EvaluateTrust(ctx, TrustCandidate{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil TrustEvaluatorFunc err = %v, want object.ErrCapabilityUnavailable", err)
	}

	armoredSig, err := SignArmored(ctx, fx.edPriv, payload, DefaultSignOptions())
	if err != nil {
		t.Fatalf("SignArmored: %v", err)
	}

	// VerifyBinary and VerifyArmored populate a defensive copy of Payload on TrustCandidate.
	callerPayload := bytes.Clone(payload)
	candDirect, err := VerifyArmored(ctx, callerPayload, armoredSig, DefaultVerifyOptions())
	if err != nil {
		t.Fatalf("VerifyArmored: %v", err)
	}
	if !bytes.Equal(candDirect.Payload, payload) {
		t.Fatalf("candDirect.Payload = %q, want %q", candDirect.Payload, payload)
	}
	candDirect.Payload[0] ^= 0xff
	if !bytes.Equal(callerPayload, payload) {
		t.Fatalf("mutating TrustCandidate.Payload mutated caller slice")
	}

	commit, _, err := buildUnsignedTestCommitAndTag(ctx, object.SHA1)
	if err != nil {
		t.Fatalf("buildUnsignedTestCommitAndTag: %v", err)
	}
	sshSigSigner, err := NewSigner(fx.edPriv, DefaultSignOptions())
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	signedCommit, err := signature.SignCommit(ctx, commit, sshSigSigner)
	if err != nil {
		t.Fatalf("SignCommit: %v", err)
	}
	splitSignedCommit, err := signature.SplitObject(ctx, signedCommit)
	if err != nil {
		t.Fatalf("SplitObject: %v", err)
	}

	// 1. Nil TrustEvaluatorFunc passed to NewVerifier -> FunctionFailureError with Cause == CapabilityUnavailableError.
	verifierWithNilFunc, err := NewVerifier(nilTrustFn, DefaultVerifyOptions())
	if err != nil {
		t.Fatalf("NewVerifier(nilTrustFn): %v", err)
	}
	_, err = signature.Verify(ctx, signedCommit, verifierWithNilFunc)
	if !errors.Is(err, signature.ErrFunctionFailed) {
		t.Fatalf("Verify with nil TrustEvaluatorFunc err = %v, want signature.ErrFunctionFailed", err)
	}
	var fnFail *signature.FunctionFailureError
	if !errors.As(err, &fnFail) || !errors.Is(fnFail.Cause, object.ErrCapabilityUnavailable) {
		t.Fatalf("FunctionFailureError.Cause = %v, want object.ErrCapabilityUnavailable", err)
	}

	// 2. Empty VerifyOptions.Namespace fails ahead of ctx.Err().
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := VerifyArmored(canceledCtx, payload, armoredSig, VerifyOptions{}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("empty Namespace err = %v, want ErrInvalidOptions ahead of ctx.Err()", err)
	}
	if _, err := VerifyArmored(canceledCtx, payload, armoredSig, DefaultVerifyOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
	}

	// 3. Namespace mismatch rejected in both VerifyArmored and NewVerifier (returning Valid: false, nil).
	if _, err := VerifyArmored(ctx, payload, armoredSig, VerifyOptions{Namespace: "file"}); !errors.Is(err, ErrNamespaceMismatch) {
		t.Fatalf("namespace mismatch err = %v, want ErrNamespaceMismatch", err)
	}
	wrongNSVerifier, err := NewVerifier(TrustAny(), VerifyOptions{Namespace: "file"})
	if err != nil {
		t.Fatalf("NewVerifier(wrongNS): %v", err)
	}
	verdictWrongNS, err := signature.Verify(ctx, signedCommit, wrongNSVerifier)
	if err != nil || !verdictWrongNS.Signed || verdictWrongNS.Valid {
		t.Fatalf("wrong namespace verdict = (%+v, %v), want Signed=true, Valid=false, err=nil", verdictWrongNS, err)
	}

	// 4. Malformed armor, malformed wire, and wrong payload return Valid: false, nil;
	// untrusted callback returns Valid: false, nil while retaining verified key/verdict metadata & RawStatus!
	anyVerifier, err := NewVerifier(TrustAny(), DefaultVerifyOptions())
	if err != nil {
		t.Fatalf("NewVerifier(TrustAny): %v", err)
	}
	for _, badSig := range [][]byte{
		[]byte("-----BEGIN SSH SIGNATURE-----\nnot*base64\n-----END SSH SIGNATURE-----\n"),
		Armor([]byte("SSHSIG\x00\x00\x00\x02")),
		Armor([]byte("NOTSSH")),
	} {
		out, vErr := anyVerifier.Verify(ctx, payload, badSig, signature.SSH)
		if vErr != nil || out.Valid {
			t.Fatalf("badSig output = (%+v, %v), want Valid=false, err=nil", out, vErr)
		}
	}
	if out, vErr := anyVerifier.Verify(ctx, append(bytes.Clone(payload), 'x'), armoredSig, signature.SSH); vErr != nil || out.Valid {
		t.Fatalf("tampered payload output = (%+v, %v), want Valid=false, err=nil", out, vErr)
	}
	if out, vErr := anyVerifier.Verify(ctx, payload, armoredSig, signature.OpenPGP); vErr != nil || out.Valid {
		t.Fatalf("non-SSH format output = (%+v, %v), want Valid=false, err=nil", out, vErr)
	}

	rawStatusBuf := []byte("Good \"git\" signature with ED25519 key (untrusted)\n")
	rejectVerifier, err := NewVerifier(TrustEvaluatorFunc(func(_ context.Context, cand TrustCandidate) (TrustVerdict, error) {
		if !bytes.Equal(cand.Payload, splitSignedCommit.Payload) {
			t.Errorf("cand.Payload mismatch inside TrustEvaluator")
		}
		return TrustVerdict{
			Trusted:    false,
			Principal:  "untrusted@example.com",
			KeyID:      "custom-untrusted-key",
			TrustLevel: "never",
			RawStatus:  rawStatusBuf,
		}, nil
	}), DefaultVerifyOptions())
	if err != nil {
		t.Fatalf("NewVerifier(reject): %v", err)
	}
	verdictReject, err := signature.Verify(ctx, signedCommit, rejectVerifier)
	if err != nil || !verdictReject.Signed || verdictReject.Valid {
		t.Fatalf("rejected trust verdict = (%+v, %v), want Signed=true, Valid=false, err=nil", verdictReject, err)
	}
	if verdictReject.Signer != "untrusted@example.com" ||
		verdictReject.KeyID != "custom-untrusted-key" ||
		verdictReject.Fingerprint != fx.edPub.Fingerprint() ||
		verdictReject.TrustLevel != "never" ||
		!bytes.Equal(verdictReject.RawStatus, rawStatusBuf) {
		t.Fatalf("rejected trust verdict lost metadata: %+v", verdictReject)
	}
	rawStatusBuf[0] ^= 0xff
	if bytes.Equal(verdictReject.RawStatus, rawStatusBuf) {
		t.Fatalf("RawStatus was not defensively cloned")
	}

	// 5. Operational TrustEvaluator error wrapped as FunctionFailureError; cancellation during TrustEvaluator returns context.Canceled!
	boomErr := errors.New("allowed_signers disk read error")
	errVerifier, err := NewVerifier(TrustEvaluatorFunc(func(_ context.Context, _ TrustCandidate) (TrustVerdict, error) {
		return TrustVerdict{}, boomErr
	}), DefaultVerifyOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signature.Verify(ctx, signedCommit, errVerifier); !errors.Is(err, signature.ErrFunctionFailed) {
		t.Fatalf("operational trust error = %v, want signature.ErrFunctionFailed", err)
	}

	cbCtx, cbCancel := context.WithCancel(ctx)
	cancelInTrustVerifier, err := NewVerifier(TrustEvaluatorFunc(func(_ context.Context, _ TrustCandidate) (TrustVerdict, error) {
		cbCancel()
		return TrustVerdict{Trusted: true}, nil
	}), DefaultVerifyOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signature.Verify(cbCtx, signedCommit, cancelInTrustVerifier); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation inside TrustEvaluator err = %v, want context.Canceled", err)
	}

	// 6. User certificate metadata & Payload exposed accurately to TrustEvaluator & MuxVerifier integration.
	certSpec := DefaultUserCertificateSpec(fx.p256Pub, "cert-key-99", "alice@example.com", "maintainers")
	certSpec.Serial = 99
	certSpec.ValidAfter = 100
	certSpec.ValidBefore = 200
	userCert, err := BuildUserCertificate(ctx, certSpec, fx.altEdPriv)
	if err != nil {
		t.Fatalf("BuildUserCertificate: %v", err)
	}
	certSignOpts := DefaultSignOptions()
	certSignOpts.Certificate = userCert
	certSigner, err := NewSigner(fx.p256Priv, certSignOpts)
	if err != nil {
		t.Fatalf("NewSigner(cert): %v", err)
	}
	certSignedCommit, err := signature.SignCommit(ctx, commit, certSigner)
	if err != nil {
		t.Fatalf("SignCommit(cert): %v", err)
	}
	certCommitSplit, err := signature.SplitObject(ctx, certSignedCommit)
	if err != nil {
		t.Fatalf("SplitObject(certSignedCommit): %v", err)
	}

	var observedCand TrustCandidate
	caPinningVerifier, err := NewVerifier(TrustEvaluatorFunc(func(_ context.Context, cand TrustCandidate) (TrustVerdict, error) {
		observedCand = cand
		if cand.Certificate == nil || cand.Certificate.SignatureKey != fx.altEdPub {
			return TrustVerdict{Trusted: false}, nil
		}
		return TrustVerdict{
			Trusted:    true,
			Principal:  cand.Certificate.Principals[0],
			TrustLevel: "fully",
			RawStatus:  []byte("Good \"git\" signature\n"),
		}, nil
	}), DefaultVerifyOptions())
	if err != nil {
		t.Fatal(err)
	}

	mux := signature.MuxVerifier(map[string]signature.Verifier{
		signature.SSH.Name(): caPinningVerifier,
	})
	verdictCert, err := signature.Verify(ctx, certSignedCommit, mux)
	if err != nil {
		t.Fatalf("Verify(certSignedCommit): %v", err)
	}
	if !verdictCert.Signed || !verdictCert.Valid ||
		verdictCert.Signer != "alice@example.com" ||
		verdictCert.KeyID != "cert-key-99" ||
		verdictCert.Fingerprint != fx.p256Pub.Fingerprint() ||
		verdictCert.TrustLevel != "fully" ||
		string(verdictCert.RawStatus) != "Good \"git\" signature\n" {
		t.Fatalf("unexpected cert Verdict: %+v", verdictCert)
	}
	if !bytes.Equal(observedCand.Payload, certCommitSplit.Payload) ||
		observedCand.Certificate == nil ||
		observedCand.Certificate.Serial != 99 ||
		observedCand.Certificate.ValidAfter != 100 ||
		observedCand.Certificate.ValidBefore != 200 ||
		!slices.Equal(observedCand.Certificate.Principals, []string{"alice@example.com", "maintainers"}) {
		t.Fatalf("TrustCandidate did not expose expected Payload / certificate metadata: %+v", observedCand)
	}

	// 7. Forged certificate inside SSHSIG envelope (valid subject preimage signature, tampered CA signature)
	// MUST fail VerifyBinary/VerifyArmored with ErrInvalidCertificate and return Valid: false in NewVerifier!
	forgedCert := cloneCertificate(userCert)
	forgedCert.Principals = []string{"forged-root@example.com"}
	forgedCertWire, err := forgedCert.WireBytes()
	if err != nil {
		t.Fatalf("forgedCert.WireBytes: %v", err)
	}
	preimg, err := Preimage(DefaultNamespace, nil, HashSHA512, payload)
	if err != nil {
		t.Fatal(err)
	}
	validSubjSig, err := signDataBlob(fx.p256Priv, fx.p256Pub, SigRSASHA512, preimg)
	if err != nil {
		t.Fatal(err)
	}
	forgedEnvRaw, err := EncodeBinary(Envelope{
		Version:       Version,
		PublicKeyBlob: forgedCertWire,
		Namespace:     DefaultNamespace,
		HashAlgorithm: HashSHA512,
		SignatureBlob: validSubjSig,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBinary(ctx, payload, forgedEnvRaw, DefaultVerifyOptions()); !errors.Is(err, ErrInvalidCertificate) {
		t.Fatalf("forged CA cert VerifyBinary err = %v, want ErrInvalidCertificate", err)
	}
	forgedOut, err := anyVerifier.Verify(ctx, payload, Armor(forgedEnvRaw), signature.SSH)
	if err != nil || forgedOut.Valid {
		t.Fatalf("forged CA cert NewVerifier output = (%+v, %v), want Valid=false, err=nil", forgedOut, err)
	}
}
