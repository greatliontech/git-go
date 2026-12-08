package transport_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/signature/sshsig"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestIssueAndCheckPushCertNonce(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-nonce-input",
		"REQ-receive-pack-nonce-issue",
		"REQ-receive-pack-nonce-check",
		"REQ-receive-pack-nonce-compare",
		"REQ-receive-pack-nonce-data",
		"REQ-receive-pack-nonce-policy",
		"REQ-receive-pack-hook-nonce",
	)

	secret := []byte("super-secret-nonce-seed")
	identity := "/srv/git/team/repo.git"
	now := time.Unix(1700001000, 0)

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		issued, err := transport.IssuePushCertNonce(format, identity, secret, now.Unix())
		if err != nil {
			t.Fatalf("[%s] IssuePushCertNonce: %v", format, err)
		}
		if !strings.HasPrefix(issued, "1700001000-") {
			t.Fatalf("[%s] issued nonce = %q", format, issued)
		}

		// 1. Continuous conversation: exact match -> OK; different valid HMAC -> BAD!
		evOK, err := transport.CheckPushCertNonce(format, issued, true, true, false, transport.PushCertNonceOptions{
			Secret:      secret,
			Identity:    identity,
			Clock:       object.FixedClock(now.Add(5 * time.Second)),
			SlopSeconds: 60,
			IssuedNonce: issued,
		})
		if err != nil || evOK.Status != transport.NonceOK || evOK.HookChallengeNonce != issued || evOK.SignedAgeSeconds != 5 {
			t.Fatalf("[%s] continuous exact match = (%+v, %v)", format, evOK, err)
		}

		olderIssued, err := transport.IssuePushCertNonce(format, identity, secret, now.Unix()-10)
		if err != nil {
			t.Fatalf("[%s] IssuePushCertNonce older: %v", format, err)
		}
		evContDiff, err := transport.CheckPushCertNonce(format, olderIssued, true, true, false, transport.PushCertNonceOptions{
			Secret:      secret,
			Identity:    identity,
			Clock:       object.FixedClock(now),
			SlopSeconds: 60,
			IssuedNonce: issued,
		})
		if err != nil || evContDiff.Status != transport.NonceBad {
			t.Fatalf("[%s] continuous different challenge must be BAD, got (%+v, %v)", format, evContDiff, err)
		}

		// 2. Stateless mode: authentic HMAC within slop (forward & backward skew) -> OK, HookChallengeNonce = receivedNonce!
		evStatelessOK, err := transport.CheckPushCertNonce(format, olderIssued, true, true, true, transport.PushCertNonceOptions{
			Secret:      secret,
			Identity:    identity,
			Clock:       object.FixedClock(now),
			SlopSeconds: 10,
			IssuedNonce: issued,
		})
		if err != nil || evStatelessOK.Status != transport.NonceOK || evStatelessOK.SignedAgeSeconds != 10 || evStatelessOK.HookChallengeNonce != olderIssued || evStatelessOK.IssuedNonce != issued {
			t.Fatalf("[%s] stateless within-slop = (%+v, %v)", format, evStatelessOK, err)
		}

		futureIssued, _ := transport.IssuePushCertNonce(format, identity, secret, now.Unix()+8)
		evFutureOK, err := transport.CheckPushCertNonce(format, futureIssued, true, true, true, transport.PushCertNonceOptions{
			Secret:      secret,
			Identity:    identity,
			Clock:       object.FixedClock(now),
			SlopSeconds: 10,
			IssuedNonce: issued,
		})
		if err != nil || evFutureOK.Status != transport.NonceOK || evFutureOK.SignedAgeSeconds != -8 {
			t.Fatalf("[%s] stateless backward-skew within-slop = (%+v, %v)", format, evFutureOK, err)
		}

		// 3. Stateless mode outside slop -> SLOP, HookChallengeNonce = issuedNonce!
		evSlop, err := transport.CheckPushCertNonce(format, olderIssued, true, true, true, transport.PushCertNonceOptions{
			Secret:      secret,
			Identity:    identity,
			Clock:       object.FixedClock(now),
			SlopSeconds: 9,
			IssuedNonce: issued,
		})
		if err != nil || evSlop.Status != transport.NonceSlop || evSlop.HookChallengeNonce != issued {
			t.Fatalf("[%s] stateless outside-slop = (%+v, %v)", format, evSlop, err)
		}

		// 4. MISSING, UNSOLICITED, leading-zero timestamp, tampered HMAC, and StrictNoncePolicy!
		evMissing, _ := transport.CheckPushCertNonce(format, "", false, true, true, transport.PushCertNonceOptions{
			Secret: secret, Identity: identity, Clock: object.FixedClock(now), IssuedNonce: issued,
		})
		if evMissing.Status != transport.NonceMissing {
			t.Fatalf("expected NonceMissing, got %+v", evMissing)
		}
		evUnsol, _ := transport.CheckPushCertNonce(format, issued, true, false, true, transport.PushCertNonceOptions{
			Secret: secret, Identity: identity, Clock: object.FixedClock(now),
		})
		if evUnsol.Status != transport.NonceUnsolicited {
			t.Fatalf("expected NonceUnsolicited, got %+v", evUnsol)
		}
		evLeadingZero, _ := transport.CheckPushCertNonce(format, "0"+olderIssued, true, true, true, transport.PushCertNonceOptions{
			Secret: secret, Identity: identity, Clock: object.FixedClock(now), SlopSeconds: 60, IssuedNonce: issued,
		})
		if evLeadingZero.Status != transport.NonceBad {
			t.Fatalf("leading zero timestamp must be NonceBad, got %+v", evLeadingZero)
		}

		strict := transport.StrictNoncePolicy()
		if err := strict.AcceptNonce(evStatelessOK); err != nil {
			t.Fatalf("StrictNoncePolicy rejected OK: %v", err)
		}
		if err := strict.AcceptNonce(evSlop); !errors.Is(err, transport.ErrNonceBad) {
			t.Fatalf("StrictNoncePolicy must reject SLOP with ErrNonceBad, got %v", err)
		}
		var nilPol transport.NoncePolicyFunc
		if err := nilPol.AcceptNonce(evSlop); err != nil {
			t.Fatalf("nil NoncePolicyFunc must accept: %v", err)
		}
	}

	// Negative slop & invalid timestamp/identity errors.
	if _, err := transport.IssuePushCertNonce(object.SHA1, identity, secret, 0); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("expected ErrInvalidServingPolicy on 0 timestamp, got %v", err)
	}
	if _, err := transport.IssuePushCertNonce(object.SHA1, "bad\nid", secret, 100); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("expected ErrInvalidServingPolicy on LF identity, got %v", err)
	}
	if _, err := transport.CheckPushCertNonce(object.SHA1, "100-abc", true, true, true, transport.PushCertNonceOptions{SlopSeconds: -1}); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("expected ErrInvalidServingPolicy on negative SlopSeconds, got %v", err)
	}
	if _, err := transport.CheckPushCertNonce(object.SHA1, "100-abc", true, true, true, transport.PushCertNonceOptions{Clock: object.ClockFunc(nil)}); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("expected ErrInvalidServingPolicy on typed-nil ClockFunc, got %v", err)
	}

	// Default nil Clock reads wall-clock time.Now() rather than freezing CurrentTime to 0001-01-01 or IssuedTime.
	beforeNow := time.Now().Unix()
	evNilClockUnsol, err := transport.CheckPushCertNonce(object.SHA1, "100-abc", true, false, true, transport.PushCertNonceOptions{
		Secret:   secret,
		Identity: identity,
	})
	if err != nil || evNilClockUnsol.Status != transport.NonceUnsolicited || evNilClockUnsol.CurrentTime < beforeNow {
		t.Fatalf("CheckPushCertNonce(nil Clock, empty IssuedNonce) = (%+v, %v), want CurrentTime >= %d", evNilClockUnsol, err, beforeNow)
	}
	staleIssued, err := transport.IssuePushCertNonce(object.SHA1, identity, secret, 1_000_000)
	if err != nil {
		t.Fatalf("IssuePushCertNonce(stale): %v", err)
	}
	evNilClockStale, err := transport.CheckPushCertNonce(object.SHA1, staleIssued, true, true, true, transport.PushCertNonceOptions{
		Secret:      secret,
		Identity:    identity,
		SlopSeconds: 60,
		IssuedNonce: "1000005-0000000000000000000000000000000000000000",
	})
	if err != nil || evNilClockStale.Status != transport.NonceSlop || evNilClockStale.CurrentTime < beforeNow {
		t.Fatalf("CheckPushCertNonce(nil Clock, stale stateless cert) = (%+v, %v), want NonceSlop at wall-clock time", evNilClockStale, err)
	}

	// Verify DefaultNonceCodec matches standard RFC 2104 HMAC(secret, "<id>:<ts>"),
	// GitCompatNonceCodec matches HMAC("<id>:<ts>", secret), and custom/typed-nil codecs are enforced.
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		msg := fmt.Appendf(nil, "%s:%d", identity, now.Unix())
		stdMac, err := object.NewHMAC(format, secret)
		if err != nil {
			t.Fatalf("[%s] NewHMAC(std): %v", format, err)
		}
		_, _ = stdMac.Write(msg)
		wantStd := fmt.Sprintf("%d-%s", now.Unix(), hex.EncodeToString(stdMac.Sum(nil)))
		gotStd, err := transport.DefaultNonceCodec().IssueNonce(format, identity, secret, now.Unix())
		if err != nil || gotStd != wantStd {
			t.Fatalf("[%s] DefaultNonceCodec = (%q, %v), want %q", format, gotStd, err, wantStd)
		}
		gotDirect, err := transport.IssuePushCertNonce(format, identity, secret, now.Unix())
		if err != nil || gotDirect != wantStd {
			t.Fatalf("[%s] IssuePushCertNonce = (%q, %v), want %q", format, gotDirect, err, wantStd)
		}

		compatMac, err := object.NewHMAC(format, msg)
		if err != nil {
			t.Fatalf("[%s] NewHMAC(compat): %v", format, err)
		}
		_, _ = compatMac.Write(secret)
		wantCompat := fmt.Sprintf("%d-%s", now.Unix(), hex.EncodeToString(compatMac.Sum(nil)))
		gotCompat, err := transport.GitCompatNonceCodec().IssueNonce(format, identity, secret, now.Unix())
		if err != nil || gotCompat != wantCompat {
			t.Fatalf("[%s] GitCompatNonceCodec = (%q, %v), want %q", format, gotCompat, err, wantCompat)
		}
		if gotCompat == gotStd {
			t.Fatalf("[%s] GitCompatNonceCodec must differ from standard RFC 2104 key order", format)
		}

		// Stateless verification honors GitCompatNonceCodec and rejects cross-codec nonces.
		olderCompat, err := transport.GitCompatNonceCodec().IssueNonce(format, identity, secret, now.Unix()-5)
		if err != nil {
			t.Fatalf("[%s] older compat nonce: %v", format, err)
		}
		evCompatOK, err := transport.CheckPushCertNonce(format, olderCompat, true, true, true, transport.PushCertNonceOptions{
			Secret:      secret,
			Identity:    identity,
			Clock:       object.FixedClock(now),
			SlopSeconds: 10,
			IssuedNonce: gotCompat,
			Codec:       transport.GitCompatNonceCodec(),
		})
		if err != nil || evCompatOK.Status != transport.NonceOK {
			t.Fatalf("[%s] CheckPushCertNonce(GitCompatNonceCodec) = (%+v, %v), want NonceOK", format, evCompatOK, err)
		}
		evMismatch, err := transport.CheckPushCertNonce(format, olderCompat, true, true, true, transport.PushCertNonceOptions{
			Secret:      secret,
			Identity:    identity,
			Clock:       object.FixedClock(now),
			SlopSeconds: 10,
			IssuedNonce: gotStd,
		})
		if err != nil || evMismatch.Status != transport.NonceBad {
			t.Fatalf("[%s] cross-codec stateless nonce must be NonceBad, got (%+v, %v)", format, evMismatch, err)
		}
	}

	// Empty secret must be rejected by built-in HMAC codecs and must never accept forged empty-key nonces
	// in stateless CheckPushCertNonce when IssuedNonce is configured with an empty Secret.
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		for _, emptySecret := range [][]byte{nil, {}} {
			if _, err := transport.IssuePushCertNonce(format, identity, emptySecret, now.Unix()); !errors.Is(err, transport.ErrInvalidServingPolicy) {
				t.Fatalf("[%s] IssuePushCertNonce(empty secret) = %v, want ErrInvalidServingPolicy", format, err)
			}
			if _, err := transport.GitCompatNonceCodec().IssueNonce(format, identity, emptySecret, now.Unix()); !errors.Is(err, transport.ErrInvalidServingPolicy) {
				t.Fatalf("[%s] GitCompatNonceCodec(empty secret) = %v, want ErrInvalidServingPolicy", format, err)
			}
		}
		// Forge an empty-key HMAC nonce for both standard and compat key orders.
		msg := fmt.Appendf(nil, "%s:%d", identity, now.Unix()-2)
		hStd, _ := object.NewHMAC(format, nil)
		_, _ = hStd.Write(msg)
		forgedStd := fmt.Sprintf("%d-%s", now.Unix()-2, hex.EncodeToString(hStd.Sum(nil)))
		evForgedStd, err := transport.CheckPushCertNonce(format, forgedStd, true, true, true, transport.PushCertNonceOptions{
			Identity:    identity,
			Clock:       object.FixedClock(now),
			SlopSeconds: 60,
			IssuedNonce: "1700001000-0000000000000000000000000000000000000000",
		})
		if err != nil || evForgedStd.Status != transport.NonceBad {
			t.Fatalf("[%s] forged empty-secret standard nonce must be NonceBad, got (%+v, %v)", format, evForgedStd, err)
		}

		hCompat, _ := object.NewHMAC(format, msg)
		_, _ = hCompat.Write(nil)
		forgedCompat := fmt.Sprintf("%d-%s", now.Unix()-2, hex.EncodeToString(hCompat.Sum(nil)))
		evForgedCompat, err := transport.CheckPushCertNonce(format, forgedCompat, true, true, true, transport.PushCertNonceOptions{
			Identity:    identity,
			Clock:       object.FixedClock(now),
			SlopSeconds: 60,
			IssuedNonce: "1700001000-0000000000000000000000000000000000000000",
			Codec:       transport.GitCompatNonceCodec(),
		})
		if err != nil || evForgedCompat.Status != transport.NonceBad {
			t.Fatalf("[%s] forged empty-secret compat nonce must be NonceBad, got (%+v, %v)", format, evForgedCompat, err)
		}
	}

	// Custom NonceCodecFunc round-trips (even with empty Secret, e.g. KMS-backed codec)
	// and typed-nil NonceCodecFunc fails preflight.
	customCodec := transport.NonceCodecFunc(func(_ object.Format, id string, _ []byte, ts int64) (string, error) {
		return fmt.Sprintf("%d-custommac", ts), nil
	})
	customIssued, err := customCodec.IssueNonce(object.SHA1, identity, nil, now.Unix())
	if err != nil || customIssued != "1700001000-custommac" {
		t.Fatalf("customCodec = (%q, %v)", customIssued, err)
	}
	evCustom, err := transport.CheckPushCertNonce(object.SHA1, "1700000995-custommac", true, true, true, transport.PushCertNonceOptions{
		Identity:    identity,
		Clock:       object.FixedClock(now),
		SlopSeconds: 10,
		IssuedNonce: customIssued,
		Codec:       customCodec,
	})
	if err != nil || evCustom.Status != transport.NonceOK {
		t.Fatalf("CheckPushCertNonce(customCodec) = (%+v, %v), want NonceOK", evCustom, err)
	}
	if _, err := transport.CheckPushCertNonce(object.SHA1, "100-abc", true, true, true, transport.PushCertNonceOptions{
		Codec: transport.NonceCodecFunc(nil),
	}); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("expected ErrInvalidServingPolicy on typed-nil NonceCodecFunc, got %v", err)
	}
	if _, err := transport.NonceCodecFunc(nil).IssueNonce(object.SHA1, identity, secret, now.Unix()); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("expected ErrInvalidServingPolicy on direct nil NonceCodecFunc.IssueNonce, got %v", err)
	}
	// Wire-invalid custom codec output produces NonceBad during stateless verification.
	badWireCodec := transport.NonceCodecFunc(func(_ object.Format, _ string, _ []byte, ts int64) (string, error) {
		return fmt.Sprintf("%d-bad\nnonce", ts), nil
	})
	evBadWire, err := transport.CheckPushCertNonce(object.SHA1, "1700000995-bad", true, true, true, transport.PushCertNonceOptions{
		Secret:      secret,
		Identity:    identity,
		Clock:       object.FixedClock(now),
		SlopSeconds: 10,
		IssuedNonce: "1700001000-ok",
		Codec:       badWireCodec,
	})
	if err != nil || evBadWire.Status != transport.NonceBad {
		t.Fatalf("wire-invalid custom codec must yield NonceBad, got (%+v, %v)", evBadWire, err)
	}
}

func TestPushCertNonceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-nonce-issue",
		"REQ-receive-pack-nonce-check",
		"REQ-receive-pack-nonce-compare",
	)

	rapid.Check(t, func(rt *rapid.T) {
		isSHA256 := rapid.Bool().Draw(rt, "sha256")
		format := object.SHA1
		if isSHA256 {
			format = object.SHA256
		}
		secret := rapid.SliceOfN(rapid.Byte(), 1, 96).Draw(rt, "secret")
		id := rapid.StringMatching(`/[a-z0-9/_.-]{1,80}`).Draw(rt, "identity")
		issuedTS := rapid.Int64Range(1, 2_000_000_000).Draw(rt, "issuedTS")
		certDelta := rapid.Int64Range(-300, 300).Draw(rt, "certDelta")
		slop := rapid.Int64Range(0, 120).Draw(rt, "slop")

		certTS := max(int64(1), issuedTS+certDelta)
		issuedNonce, err := transport.IssuePushCertNonce(format, id, secret, issuedTS)
		if err != nil {
			rt.Fatalf("IssuePushCertNonce(issued): %v", err)
		}
		certNonce, err := transport.IssuePushCertNonce(format, id, secret, certTS)
		if err != nil {
			rt.Fatalf("IssuePushCertNonce(cert): %v", err)
		}

		ev, err := transport.CheckPushCertNonce(format, certNonce, true, true, true, transport.PushCertNonceOptions{
			Secret:      secret,
			Identity:    id,
			Clock:       object.FixedClock(time.Unix(issuedTS, 0)),
			SlopSeconds: slop,
			IssuedNonce: issuedNonce,
		})
		if err != nil {
			rt.Fatalf("CheckPushCertNonce: %v", err)
		}
		age := issuedTS - certTS
		absAge := age
		if absAge < 0 {
			absAge = -absAge
		}
		wantStatus := transport.NonceSlop
		if absAge <= slop {
			wantStatus = transport.NonceOK
		}
		if ev.Status != wantStatus || ev.SignedAgeSeconds != age {
			rt.Fatalf("status=%s age=%d, want status=%s age=%d", ev.Status, ev.SignedAgeSeconds, wantStatus, age)
		}

		// Flipping a byte in secret must reject a non-equal challenge as BAD.
		if certNonce != issuedNonce {
			otherSecret := slices.Clone(secret)
			otherSecret[0] ^= 0xff
			evTampered, err := transport.CheckPushCertNonce(format, certNonce, true, true, true, transport.PushCertNonceOptions{
				Secret:      otherSecret,
				Identity:    id,
				Clock:       object.FixedClock(time.Unix(issuedTS, 0)),
				SlopSeconds: slop,
				IssuedNonce: issuedNonce,
			})
			if err != nil || evTampered.Status != transport.NonceBad {
				rt.Fatalf("tampered secret must report NonceBad, got (%+v, %v)", evTampered, err)
			}
		}
	})
}

func TestVerifyPushCertificateAndHookEnvFormatting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-cert-split",
		"REQ-receive-pack-cert-replay",
		"REQ-receive-pack-hook-certificate",
		"REQ-receive-pack-hook-nonce",
		"REQ-receive-pack-hook-options",
	)

	ctx := context.Background()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	expectedPub, err := sshsig.PublicKeyFromCrypto(pub)
	if err != nil {
		t.Fatalf("PublicKeyFromCrypto: %v", err)
	}
	secret := []byte("cert-seed")
	identity := "/srv/repo.git"
	now := time.Unix(1700002000, 0)
	nonce, err := transport.IssuePushCertNonce(object.SHA1, identity, secret, now.Unix()-5)
	if err != nil {
		t.Fatalf("IssuePushCertNonce: %v", err)
	}
	issued, err := transport.IssuePushCertNonce(object.SHA1, identity, secret, now.Unix())
	if err != nil {
		t.Fatalf("IssuePushCertNonce issued: %v", err)
	}

	nullID, _ := object.SHA1.NullID()
	newID := testSHA1ID(0x21)
	cmds := []transport.PushCommand{
		{Old: nullID, New: newID, Ref: reference.MustNewName("refs/heads/main")},
	}
	payload, err := transport.FormatPushCertificatePayload(
		object.SHA1, "Alice <alice@example.com> 1700001995 +0000", "https://example.com/repo.git", true,
		nonce, []string{"ci.skip=1", ""}, cmds, transport.ProtocolV0,
	)
	if err != nil {
		t.Fatalf("FormatPushCertificatePayload: %v", err)
	}
	sigArmor, err := sshsig.SignArmored(ctx, priv, payload, sshsig.DefaultSignOptions())
	if err != nil {
		t.Fatalf("SignArmored: %v", err)
	}
	cert, err := transport.ParsePushCertificate(
		slices.Concat(payload, sigArmor), object.SHA1, signature.DefaultFormats(), pktline.DirectionRead, transport.ProtocolV0,
	)
	if err != nil {
		t.Fatalf("ParsePushCertificate: %v", err)
	}

	verifier, err := sshsig.NewVerifier(sshsig.TrustEvaluatorFunc(func(_ context.Context, cand sshsig.TrustCandidate) (sshsig.TrustVerdict, error) {
		if cand.PublicKey == expectedPub {
			return sshsig.TrustVerdict{
				Trusted:    true,
				Principal:  "alice@example.com",
				TrustLevel: "fully",
			}, nil
		}
		return sshsig.TrustVerdict{Trusted: false}, nil
	}), sshsig.DefaultVerifyOptions())
	if err != nil {
		t.Fatalf("sshsig.NewVerifier: %v", err)
	}
	ev, err := transport.VerifyPushCertificate(ctx, object.SHA1, cert, verifier, true, true, transport.PushCertNonceOptions{
		Secret:      secret,
		Identity:    identity,
		Clock:       object.FixedClock(now),
		SlopSeconds: 30,
		IssuedNonce: issued,
	})
	if err != nil {
		t.Fatalf("VerifyPushCertificate: %v", err)
	}
	if !ev.Present || !ev.SignatureChecked || !ev.SignatureVerdict.Valid || ev.StatusCode != 'G' || ev.BlobID.IsNull() {
		t.Fatalf("unexpected CertificateEvidence: %+v", ev)
	}
	if !bytes.Equal(ev.Certificate.WireBytes(), slices.Concat(payload, sigArmor)) {
		t.Fatalf("Certificate.WireBytes() must preserve exact wire certificate bytes")
	}

	env := transport.FormatPushCertHookEnv(ev)
	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if envMap["GIT_PUSH_CERT"] != ev.BlobID.String() ||
		envMap["GIT_PUSH_CERT_STATUS"] != "G" ||
		envMap["GIT_PUSH_CERT_NONCE"] != nonce ||
		envMap["GIT_PUSH_CERT_NONCE_STATUS"] != "OK" {
		t.Fatalf("unexpected FormatPushCertHookEnv: %v", envMap)
	}
	if _, hasSlop := envMap["GIT_PUSH_CERT_NONCE_SLOP"]; hasSlop {
		t.Fatalf("GIT_PUSH_CERT_NONCE_SLOP must be omitted when status is OK: %v", envMap)
	}

	// SLOP status sets GIT_PUSH_CERT_NONCE_SLOP and uses issued challenge as GIT_PUSH_CERT_NONCE!
	evSlop, err := transport.VerifyPushCertificate(ctx, object.SHA1, cert, nil, true, true, transport.PushCertNonceOptions{
		Secret:      secret,
		Identity:    identity,
		Clock:       object.FixedClock(now),
		SlopSeconds: 1,
		IssuedNonce: issued,
	})
	if err != nil {
		t.Fatalf("VerifyPushCertificate(slop): %v", err)
	}
	if evSlop.StatusCode != 'N' || evSlop.Nonce.Status != transport.NonceSlop {
		t.Fatalf("expected unchecked status 'N' and NonceSlop: %+v", evSlop)
	}
	slopEnv := transport.FormatPushCertHookEnv(evSlop)
	if !slices.Contains(slopEnv, "GIT_PUSH_CERT_NONCE="+issued) || !slices.Contains(slopEnv, "GIT_PUSH_CERT_NONCE_SLOP=5") {
		t.Fatalf("expected issued nonce and slop=5 in env, got %v", slopEnv)
	}

	// Push options env formatting (negotiated 0 options vs non-negotiated).
	if got := transport.FormatPushOptionsHookEnv(false, []string{"ignored"}); len(got) != 0 {
		t.Fatalf("unnegotiated push-options must emit zero env vars, got %v", got)
	}
	if got := transport.FormatPushOptionsHookEnv(true, nil); !slices.Equal(got, []string{"GIT_PUSH_OPTION_COUNT=0"}) {
		t.Fatalf("negotiated empty push-options must emit count=0, got %v", got)
	}
	if got := transport.FormatPushOptionsHookEnv(true, []string{"a=1", "b=2"}); !slices.Equal(got, []string{
		"GIT_PUSH_OPTION_COUNT=2",
		"GIT_PUSH_OPTION_0=a=1",
		"GIT_PUSH_OPTION_1=b=2",
	}) {
		t.Fatalf("unexpected push-options env: %v", got)
	}
	qEnv := transport.FormatGitQuarantineEnv("/tmp/q", "/srv/objects", nil, ':')
	if !slices.Contains(qEnv, "GIT_OBJECT_DIRECTORY=/tmp/q") || !slices.Contains(qEnv, "GIT_QUARANTINE_PATH=/tmp/q") {
		t.Fatalf("unexpected quarantine env: %v", qEnv)
	}
}

func TestTakeoverSelectorsAndProcReceiveExchange(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-takeover-select",
		"REQ-receive-pack-takeover-modifiers",
		"REQ-receive-pack-proc-permission",
		"REQ-receive-pack-proc-version",
		"REQ-receive-pack-proc-commands",
		"REQ-receive-pack-proc-replies",
	)

	sels := transport.ParseTakeoverSelectors(
		"refs/for/",
		"ad:refs/drafts/",
		"!a:refs/heads/private",
		"!:refs/heads/none",
	)
	nullID, _ := object.SHA1.NullID()
	idA := testSHA1ID(1)
	idB := testSHA1ID(2)

	// Prefix component boundary: refs/for matches refs/for/main, NOT refs/format!
	if !transport.MatchTakeoverSelectors(sels, transport.PushCommand{Old: idA, New: idB, Ref: reference.MustNewName("refs/for/main")}) {
		t.Fatalf("expected refs/for/main to match refs/for/")
	}
	if transport.MatchTakeoverSelectors(sels, transport.PushCommand{Old: idA, New: idB, Ref: reference.MustNewName("refs/format")}) {
		t.Fatalf("refs/format must NOT match prefix refs/for/ or !a:refs/heads/private on modification")
	}
	// !a:refs/heads/private matches creations outside refs/heads/private, NOT creations inside refs/heads/private, and NOT modifications!
	if !transport.MatchTakeoverSelectors(sels, transport.PushCommand{Old: nullID, New: idA, Ref: reference.MustNewName("refs/heads/public")}) {
		t.Fatalf("!a:refs/heads/private must match creation of refs/heads/public")
	}
	if transport.MatchTakeoverSelectors(sels, transport.PushCommand{Old: nullID, New: idA, Ref: reference.MustNewName("refs/heads/private/sub")}) {
		t.Fatalf("!a:refs/heads/private must NOT match creation of refs/heads/private/sub")
	}
	// `!:refs/heads/none` has no action letters and selects nothing.
	emptySels := transport.ParseTakeoverSelectors("!:refs/heads/none")
	if transport.MatchTakeoverSelectors(emptySels, transport.PushCommand{Old: nullID, New: idA, Ref: reference.MustNewName("refs/heads/other")}) {
		t.Fatalf("!:refs/heads/none must select zero actions")
	}

	// Full RunProcReceiveExchange round-trip: version=1\0atomic push-options -> commands -> options -> replies (ok multi-dest, fall-through with metadata, ng default failed, unknown option ignored)!
	ctx := context.Background()
	cmds := []transport.PushCommand{
		{Old: nullID, New: idA, Ref: reference.MustNewName("refs/for/main")},
		{Old: idA, New: idB, Ref: reference.MustNewName("refs/for/next")},
		{Old: nullID, New: idB, Ref: reference.MustNewName("refs/for/reject")},
	}
	proc := newFakeRunningProcess(0, []byte("hook diag line\n"))

	hookDone := make(chan error, 1)
	go func() {
		defer close(hookDone)
		lim := transport.DefaultWireLimits()
		rd, _ := transport.NewProtocolReader(proc.peerStdin, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "h", lim)
		wr, _ := transport.NewProtocolWriter(proc.peerStdout, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "h", lim)

		// Read version=1\0atomic push-options\n + flush
		p1, err := rd.ReadPacket(ctx)
		if err != nil {
			hookDone <- err
			return
		}
		if string(p1.Payload) != "version=1\x00atomic push-options\n" {
			hookDone <- errors.New("unexpected handshake: " + string(p1.Payload))
			return
		}
		if pFlush, err := rd.ReadPacket(ctx); err != nil || pFlush.Kind != pktline.KindFlush {
			hookDone <- errors.New("missing handshake flush")
			return
		}
		_, _ = wr.WriteData(ctx, []byte("version=1\x00push-options atomic\n"))
		_ = wr.WriteFlush(ctx)

		// Read 3 commands (without LF!) + flush
		for range 3 {
			cpkt, err := rd.ReadPacket(ctx)
			if err != nil || bytes.HasSuffix(cpkt.Payload, []byte("\n")) {
				hookDone <- errors.New("proc-receive command packet must not have trailing LF")
				return
			}
		}
		if pFlush, err := rd.ReadPacket(ctx); err != nil || pFlush.Kind != pktline.KindFlush {
			hookDone <- errors.New("missing commands flush")
			return
		}
		// Read 1 push-option + flush
		opkt, err := rd.ReadPacket(ctx)
		if err != nil || string(opkt.Payload) != "topic=auth" {
			hookDone <- errors.New("unexpected push-option packet")
			return
		}
		if pFlush, err := rd.ReadPacket(ctx); err != nil || pFlush.Kind != pktline.KindFlush {
			hookDone <- errors.New("missing options flush")
			return
		}

		// Reply:
		// 1) refs/for/main -> two actual destinations + unknown option ignored
		_, _ = wr.WriteText(ctx, "ok refs/for/main")
		_, _ = wr.WriteText(ctx, "option refname refs/changes/01/1")
		_, _ = wr.WriteText(ctx, "option new-oid "+idA.String())
		_, _ = wr.WriteText(ctx, "option unknown-future-key foo")
		_, _ = wr.WriteText(ctx, "ok refs/for/main")
		_, _ = wr.WriteText(ctx, "option refname refs/changes/01/meta")
		_, _ = wr.WriteText(ctx, "option forced-update")
		// 2) refs/for/next -> option refname + fall-through!
		_, _ = wr.WriteText(ctx, "ok refs/for/next")
		_, _ = wr.WriteText(ctx, "option refname refs/heads/next")
		_, _ = wr.WriteText(ctx, "option fall-through")
		// 3) refs/for/reject -> ng without reason (defaults to "failed")!
		_, _ = wr.WriteText(ctx, "ng refs/for/reject")
		_ = wr.WriteFlush(ctx)
		_ = proc.peerStdout.Close()
	}()

	results, err := transport.RunProcReceiveExchange(
		ctx, proc.Stdout(), proc.Stdin(), func() error { return proc.Stdin().Close() },
		object.SHA1, true, true, []string{"topic=auth"}, cmds, transport.DefaultWireLimits(),
	)
	if err != nil {
		t.Fatalf("RunProcReceiveExchange: %v", err)
	}
	if hErr := <-hookDone; hErr != nil {
		t.Fatalf("hook goroutine error: %v", hErr)
	}
	if len(results) != 3 {
		t.Fatalf("len(results) = %d, want 3", len(results))
	}
	if results[0].Outcome != transport.TakeoverOutcomeAccepted || len(results[0].Destinations) != 2 || !results[0].Destinations[1].ForcedUpdate {
		t.Fatalf("results[0] mismatch: %+v", results[0])
	}
	if results[1].Outcome != transport.TakeoverOutcomeFallThrough || len(results[1].Destinations) != 1 || results[1].Destinations[0].Ref.String() != "refs/heads/next" {
		t.Fatalf("results[1] fall-through metadata mismatch: %+v", results[1])
	}
	if results[2].Outcome != transport.TakeoverOutcomeRejected || results[2].Reason != "failed" {
		t.Fatalf("results[2] ng default reason mismatch: %+v", results[2])
	}

	// Missing hook program sets NotStarted=true on PushHookRefusedError!
	missingTakeover := transport.NewProcReceiveTakeover(transport.DefaultProcReceiveOptions())
	_, mErr := missingTakeover.ExecuteTakeover(ctx, transport.PushTakeoverRequest{
		Format: object.SHA1,
		Groups: []transport.CoalescedCommandGroup{{ResolvedName: reference.MustNewName("refs/for/main"), Old: nullID, New: idA}},
	})
	var phr *transport.PushHookRefusedError
	if !errors.As(mErr, &phr) || !phr.NotStarted {
		t.Fatalf("expected NotStarted PushHookRefusedError, got %v", mErr)
	}

	// Trailing bare `ok <ref>` in a multi-outcome reply MUST be preserved in Destinations!
	procBare := newFakeRunningProcess(0, nil)
	bareDone := make(chan error, 1)
	go func() {
		defer func() { bareDone <- nil }()
		rd, _ := transport.NewProtocolReader(procBare.peerStdin, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "hook", transport.DefaultWireLimits())
		wr, _ := transport.NewProtocolWriter(procBare.peerStdout, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "hook", transport.DefaultWireLimits())
		_, _ = rd.ReadPacket(ctx)
		_, _ = rd.ReadPacket(ctx)
		_, _ = wr.WriteText(ctx, "version=1")
		_ = wr.WriteFlush(ctx)
		_, _ = rd.ReadPacket(ctx)
		_, _ = rd.ReadPacket(ctx)
		_, _ = wr.WriteText(ctx, "ok refs/for/main")
		_, _ = wr.WriteText(ctx, "option refname refs/changes/01/1")
		_, _ = wr.WriteText(ctx, "ok refs/for/main")
		_ = wr.WriteFlush(ctx)
		_ = procBare.peerStdout.Close()
	}()
	bareRes, bareErr := transport.RunProcReceiveExchange(
		ctx, procBare.Stdout(), procBare.Stdin(), func() error { return procBare.Stdin().Close() },
		object.SHA1, false, false, nil, cmds[:1], transport.DefaultWireLimits(),
	)
	if hErr := <-bareDone; hErr != nil {
		t.Fatalf("bareDone: %v", hErr)
	}
	if bareErr != nil || len(bareRes) != 1 || len(bareRes[0].Destinations) != 2 || bareRes[0].Destinations[0].Ref.String() != "refs/changes/01/1" || bareRes[0].Destinations[1].HasRef {
		t.Fatalf("expected 2 destinations (second bare) for trailing bare ok, got (%+v, %v)", bareRes, bareErr)
	}

	// Conflicting `ok <ref>` after `option fall-through` MUST be rejected with ErrPushHookRefused!
	procConflict := newFakeRunningProcess(0, nil)
	conflictDone := make(chan error, 1)
	go func() {
		defer func() { conflictDone <- nil }()
		rd, _ := transport.NewProtocolReader(procConflict.peerStdin, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "hook", transport.DefaultWireLimits())
		wr, _ := transport.NewProtocolWriter(procConflict.peerStdout, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "hook", transport.DefaultWireLimits())
		_, _ = rd.ReadPacket(ctx)
		_, _ = rd.ReadPacket(ctx)
		_, _ = wr.WriteText(ctx, "version=1")
		_ = wr.WriteFlush(ctx)
		_, _ = rd.ReadPacket(ctx)
		_, _ = rd.ReadPacket(ctx)
		_, _ = wr.WriteText(ctx, "ok refs/for/main")
		_, _ = wr.WriteText(ctx, "option fall-through")
		_, _ = wr.WriteText(ctx, "ok refs/for/main")
		_ = wr.WriteFlush(ctx)
		_ = procConflict.peerStdout.Close()
	}()
	_, conflictErr := transport.RunProcReceiveExchange(
		ctx, procConflict.Stdout(), procConflict.Stdin(), func() error { return procConflict.Stdin().Close() },
		object.SHA1, false, false, nil, cmds[:1], transport.DefaultWireLimits(),
	)
	if hErr := <-conflictDone; hErr != nil {
		t.Fatalf("conflictDone: %v", hErr)
	}
	if !errors.Is(conflictErr, transport.ErrPushHookRefused) {
		t.Fatalf("expected ErrPushHookRefused on ok after fall-through, got %v", conflictErr)
	}

	// QuarantineDirectoryMaterializerFunc checks ctx.Err() before invoking callback!
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	matCalled := false
	mat := transport.QuarantineDirectoryMaterializerFunc(func(context.Context, bool, object.Reader, []byte) (transport.HookObjectView, error) {
		matCalled = true
		return transport.HookObjectView{}, nil
	})
	if _, err := mat.MaterializeHookView(cCtx, true, nil, nil); !errors.Is(err, context.Canceled) || matCalled {
		t.Fatalf("expected context.Canceled from QuarantineDirectoryMaterializerFunc, got err=%v called=%v", err, matCalled)
	}
	var nilBand2 transport.Band2WriterFunc
	nilBand2.WriteBand2([]byte("ignored"))
}
