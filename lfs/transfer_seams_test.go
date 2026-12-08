package lfs_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTransferSeamsHeadersExpiryBatchPairsAndHybridToken(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-headers",
		"REQ-lfs-transfer-action-wire",
		"REQ-lfs-transfer-action-expiry",
		"REQ-lfs-transfer-batch-pairs",
		"REQ-lfs-transfer-redaction",
		"REQ-lfs-transfer-authorization",
		"REQ-lfs-transfer-agent-offer",
	)

	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	if !lfs.TransferDownload.ValidDirection() || !lfs.TransferUpload.ValidDirection() || lfs.TransferVerify.ValidDirection() || !lfs.TransferVerify.Valid() {
		t.Fatalf("unexpected TransferOperation classification")
	}

	var nilAuth lfs.ServerAuthorizerFunc
	if ok, err := nilAuth.Authorize(ctx, lfs.ServerAuthRequest{Operation: lfs.TransferDownload}); err != nil || ok {
		t.Fatalf("nil ServerAuthorizerFunc = (%v, %v), want (false, nil)", ok, err)
	}

	var nilAcquire lfs.HybridTokenAcquireFunc
	if _, err := nilAcquire.Acquire(ctx, "https://lfs.example/repo.git/info/lfs", lfs.TransferDownload, now); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil HybridTokenAcquireFunc = %v, want ErrInvalidOptions", err)
	}
	nilAcquire.Invalidate("https://lfs.example/repo.git/info/lfs", lfs.TransferDownload)

	// ValidateActionHeaders redacts URL secrets in returned EndpointUnavailableError.
	hdrErr := lfs.ValidateActionHeaders("batch", "https://user:supersecret@lfs.example/obj?sig=priv", map[string]string{
		"Host": "attacker.example",
	})
	var unavail *lfs.EndpointUnavailableError
	if !errors.As(hdrErr, &unavail) || strings.Contains(unavail.Endpoint, "supersecret") || strings.Contains(unavail.Endpoint, "priv") {
		t.Fatalf("ValidateActionHeaders error leaked secret: %+v", unavail)
	}

	// ResolveActionExpiry enforces [-2^31+1, 2^31-1], prefers expires_in over expires_at, and treats 0001-01-01T00:00:00Z as unset.
	if _, _, err := lfs.ResolveActionExpiry("batch", "https://lfs.example", now, opt.Of(int64(lfs.MaxActionExpiresInSeconds+1)), ""); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("overflow expires_in = %v, want ErrEndpointUnavailable", err)
	}
	exp, hasExp, err := lfs.ResolveActionExpiry("batch", "https://lfs.example", now, opt.Of(int64(60)), "2099-01-01T00:00:00Z")
	if err != nil || !hasExp || !exp.Equal(now.Add(60*time.Second)) {
		t.Fatalf("ResolveActionExpiry(expires_in precedence) = (%v, %v, %v)", exp, hasExp, err)
	}
	if _, zeroExp, zErr := lfs.ResolveActionExpiry("batch", "https://lfs.example", now, opt.Val[int64]{}, "0001-01-01T00:00:00Z"); zErr != nil || zeroExp {
		t.Fatalf("ResolveActionExpiry(zero sentinel) = (%v, %v), want (false, nil)", zeroExp, zErr)
	}

	// ValidateBatchPairs deduplicates identical pairs and rejects conflicting sizes for one digest.
	pairA, _ := lfs.HashBytes([]byte("alpha"))
	dedup, err := lfs.ValidateBatchPairs("batch", []lfs.PayloadPair{pairA, pairA})
	if err != nil || len(dedup) != 1 || dedup[0] != pairA {
		t.Fatalf("ValidateBatchPairs(dup) = (%v, %v)", dedup, err)
	}
	if _, err := lfs.ValidateBatchPairs("batch", []lfs.PayloadPair{pairA, {OID: pairA.OID, Size: pairA.Size + 1}}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("ValidateBatchPairs(conflict) = %v, want ErrInvalidOptions", err)
	}

	// HybridToken enforces origin, operation, cleartext, expiry, and secret redaction.
	dest, err := credential.NewDestination("https", "lfs.example", "")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := lfs.NewHybridToken(lfs.HybridTokenOptions{
		Endpoint:           "https://user:urlpass@lfs.example/repo.git/info/lfs?tok=qsec",
		Destination:        dest,
		Operation:          lfs.TransferUpload,
		Headers:            map[string]string{"Authorization": "Bearer topsecret-hybrid"},
		RawExpiresAt:       now.Add(10 * time.Minute),
		EffectiveExpiresAt: now.Add(9 * time.Minute),
	})
	if err != nil {
		t.Fatalf("NewHybridToken: %v", err)
	}
	if !tok.HasExpiry() {
		t.Fatalf("expected NewHybridToken with EffectiveExpiresAt to enable expiry automatically")
	}
	rawOnlyTok, err := lfs.NewHybridToken(lfs.HybridTokenOptions{
		Endpoint:     "https://lfs.example/repo.git/info/lfs",
		Destination:  dest,
		Operation:    lfs.TransferDownload,
		Headers:      map[string]string{"Authorization": "Bearer rawonly"},
		RawExpiresAt: now.Add(5 * time.Minute),
	})
	if err != nil || !rawOnlyTok.HasExpiry() || !rawOnlyTok.EffectiveExpiresAt().Equal(now.Add(5*time.Minute)) {
		t.Fatalf("rawOnlyTok = (%+v, %v), want automatic EffectiveExpiresAt fallback", rawOnlyTok, err)
	}
	formatted := fmt.Sprintf("%v %+v %#v", tok, tok, tok)
	for _, secret := range []string{"topsecret-hybrid", "urlpass", "qsec"} {
		if strings.Contains(formatted, secret) {
			t.Fatalf("HybridToken formatting leaked %q: %s", secret, formatted)
		}
	}
	hdrs, err := tok.HeadersFor(dest, lfs.TransferUpload, false, now)
	if err != nil || hdrs["Authorization"] != "Bearer topsecret-hybrid" {
		t.Fatalf("HeadersFor(valid) = (%v, %v)", hdrs, err)
	}
	if _, err := tok.HeadersFor(dest, lfs.TransferDownload, false, now); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("HeadersFor(wrong op) = %v, want ErrInvalidOptions", err)
	}
	otherDest, _ := credential.NewDestination("https", "other.example", "")
	if _, err := tok.HeadersFor(otherDest, lfs.TransferUpload, false, now); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("HeadersFor(other origin) = %v, want ErrInvalidCredential", err)
	}
	if _, err := tok.HeadersFor(dest, lfs.TransferUpload, false, now.Add(10*time.Minute)); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("HeadersFor(expired) = %v, want ErrEndpointUnavailable", err)
	}

	// SSHTransferMode, LocksVerifyMode, AgentDirection, OfferedAdapters, and Endpoint redaction.
	if !lfs.SSHTransferNegotiate.Valid() || !lfs.SSHTransferAlways.Valid() || !lfs.SSHTransferNever.Valid() || lfs.SSHTransferMode(99).Valid() {
		t.Fatalf("unexpected SSHTransferMode.Valid")
	}
	if !lfs.LocksVerifyDiscover.Valid() || !lfs.LocksVerifyOff.Valid() || !lfs.LocksVerifyRequired.Valid() || lfs.LocksVerifyMode(99).Valid() {
		t.Fatalf("unexpected LocksVerifyMode.Valid")
	}
	if !lfs.AgentDirectionBoth.Supports(lfs.TransferUpload) || !lfs.AgentDirectionBoth.Supports(lfs.TransferDownload) ||
		!lfs.AgentDirectionUpload.Supports(lfs.TransferUpload) || lfs.AgentDirectionUpload.Supports(lfs.TransferDownload) ||
		lfs.AgentDirectionNone.Supports(lfs.TransferDownload) {
		t.Fatalf("unexpected AgentDirection.Supports")
	}
	offers := lfs.OfferedAdapters(lfs.TransferUpload, false, true, []lfs.CustomAgent{
		{Name: "S3Agent", Program: "/bin/s3", Direction: lfs.AgentDirectionUpload},
		{Name: "basic", Program: "/bin/shadow", Direction: lfs.AgentDirectionBoth},
		{Name: "tus", Program: "/bin/shadow-tus", Direction: lfs.AgentDirectionUpload},
		{Name: "DLOnly", Program: "/bin/dl", Direction: lfs.AgentDirectionDownload},
	})
	if len(offers) != 3 || offers[0] != "tus" || offers[1] != "basic" || offers[2] != "S3Agent" {
		t.Fatalf("OfferedAdapters(upload) = %v, want [tus basic S3Agent]", offers)
	}
	if basicOnly := lfs.OfferedAdapters(lfs.TransferUpload, true, true, nil); len(basicOnly) != 1 || basicOnly[0] != "basic" {
		t.Fatalf("OfferedAdapters(basicOnly) = %v, want [basic]", basicOnly)
	}
	ep := lfs.Endpoint{
		Remote:   "origin",
		Endpoint: "https://alice:epsecret@lfs.example/repo.git/info/lfs?token=eptok",
	}
	if ep.HasSSH() {
		t.Fatalf("expected HasSSH()==false without SSHAddress")
	}
	if !(lfs.Endpoint{SSHAddress: "ssh://git@lfs.example/repo.git"}).HasSSH() {
		t.Fatalf("expected HasSSH()==true when SSHAddress is set")
	}
	epFmt := fmt.Sprintf("%v %+v %#v %q", ep, ep, ep, ep)
	for _, secret := range []string{"epsecret", "eptok"} {
		if strings.Contains(epFmt, secret) {
			t.Fatalf("Endpoint formatting leaked %q: %s", secret, epFmt)
		}
	}

	var nilFactory lfs.StandaloneFactoryFunc
	if _, _, err := nilFactory.OpenStandaloneStore(ctx, lfs.StandaloneOpenRequest{}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil StandaloneFactoryFunc = %v, want ErrInvalidOptions", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := nilFactory.OpenStandaloneStore(canceledCtx, lfs.StandaloneOpenRequest{}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil StandaloneFactoryFunc(canceledCtx) = %v, want ErrInvalidOptions before ctx.Err", err)
	}
	nonNilFactory := lfs.StandaloneFactoryFunc(func(context.Context, lfs.StandaloneOpenRequest) (lfs.PayloadReadWriter, io.Closer, error) {
		t.Fatal("must not invoke factory on canceled context")
		return nil, nil, nil
	})
	if _, _, err := nonNilFactory.OpenStandaloneStore(canceledCtx, lfs.StandaloneOpenRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("nonNilFactory(canceledCtx) = %v, want context.Canceled", err)
	}
	sfReq := lfs.StandaloneOpenRequest{
		Target:    "file://alice:sfsecret@localhost/srv/repo.git?token=sftok",
		LocalPath: "/srv/repo.git",
		IsFileURL: true,
		Operation: lfs.TransferUpload,
	}
	sfFmt := fmt.Sprintf("%v %+v %#v %q", sfReq, sfReq, sfReq, sfReq)
	for _, secret := range []string{"sfsecret", "sftok"} {
		if strings.Contains(sfFmt, secret) {
			t.Fatalf("StandaloneOpenRequest formatting leaked %q: %s", secret, sfFmt)
		}
	}

	// AuthorizeServerCall & WrapServerCallbackError canonicalize nil, policy denials, and callback failures.
	authReq := lfs.ServerAuthRequest{Repo: "org/repo", Operation: lfs.TransferUpload, Path: "a.bin"}
	if err := lfs.AuthorizeServerCall(ctx, nil, authReq, "test-auth"); !errors.Is(err, lfs.ErrRequestDenied) {
		t.Fatalf("AuthorizeServerCall(nil) = %v, want ErrRequestDenied", err)
	}
	if err := lfs.AuthorizeServerCall(ctx, lfs.ServerAuthorizerFunc(nil), authReq, "test-auth"); !errors.Is(err, lfs.ErrRequestDenied) {
		t.Fatalf("AuthorizeServerCall(typed-nil) = %v, want ErrRequestDenied", err)
	}
	boom := errors.New("https://bob:topsecret@example.com/db-down")
	cbErr := lfs.AuthorizeServerCall(ctx, lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
		return false, boom
	}), authReq, "test-auth")
	var sfErr *lfs.ServingFunctionFailedError
	if !errors.Is(cbErr, lfs.ErrServingFunctionFailed) || !errors.Is(cbErr, boom) || !errors.As(cbErr, &sfErr) {
		t.Fatalf("AuthorizeServerCall(boom) = %v, want ErrServingFunctionFailed preserving host-private boom cause", cbErr)
	}
	if strings.Contains(cbErr.Error(), "topsecret") || strings.Contains(sfErr.Reason, "topsecret") {
		t.Fatalf("AuthorizeServerCall(boom) leaked secret in Error()=%q or Reason=%q", cbErr.Error(), sfErr.Reason)
	}

	lockErr := lfs.AuthorizeLockCall(ctx, lfs.LockAuthorizerFunc(func(context.Context, lfs.LockAuthRequest) (bool, error) {
		return false, boom
	}), lfs.LockAuthRequest{Repo: "org/repo", Operation: lfs.LockOpCreate, Path: "a.bin"})
	if !errors.Is(lockErr, lfs.ErrServingFunctionFailed) || !errors.Is(lockErr, boom) || strings.Contains(lockErr.Error(), "topsecret") {
		t.Fatalf("AuthorizeLockCall(boom) = %v, want redacted ErrServingFunctionFailed preserving boom cause", lockErr)
	}
}
