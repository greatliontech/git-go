package urlpolicy_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCheckDefaultDenyAllowAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-policy",
		"REQ-carrier-url-error-data",
	)

	ctx := context.Background()
	req := urlpolicy.URLCheckRequest{
		Target: "https://user:secret999@evil.example/bundle.bndl?sig=priv888#tok777",
		Origin: urlpolicy.Origin{
			Kind:   urlpolicy.OriginBundleURI,
			Source: "bundle-uri",
			Key:    "bundle.1.uri",
			Base:   "https://u:basePass666@origin.example/repo.git",
		},
	}

	// Nil context panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected Check with nil context to panic")
			}
		}()
		_ = urlpolicy.Check(nil, urlpolicy.AllowAll(), req)
	}()

	// Nil policy and typed-nil PolicyFunc deny by default ahead of cancellation.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, p := range []urlpolicy.Policy{nil, urlpolicy.PolicyFunc(nil)} {
		err := urlpolicy.Check(cancelledCtx, p, req)
		if !errors.Is(err, urlpolicy.ErrURLRefused) {
			t.Fatalf("Check(%T) = %v, want ErrURLRefused", p, err)
		}
		var uErr *urlpolicy.URLRefusedError
		if !errors.As(err, &uErr) {
			t.Fatalf("expected *URLRefusedError, got %T", err)
		}
		for _, secret := range []string{"secret999", "priv888", "tok777", "basePass666"} {
			if strings.Contains(uErr.Target, secret) || strings.Contains(uErr.Origin.Base, secret) || strings.Contains(uErr.Error(), secret) {
				t.Fatalf("secret %q leaked in %+v (%q)", secret, uErr, uErr.Error())
			}
		}
	}

	// Non-nil policy checks cancellation before invoking policy callback.
	called := false
	spyPolicy := urlpolicy.PolicyFunc(func(_ context.Context, _ urlpolicy.URLCheckRequest) error {
		called = true
		return nil
	})
	if err := urlpolicy.Check(cancelledCtx, spyPolicy, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("Check(cancelledCtx) = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("policy callback invoked despite already-cancelled context")
	}

	// DenyAll refuses with ErrURLRefused; AllowAll admits.
	if err := urlpolicy.Check(ctx, urlpolicy.DenyAll(), req); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("Check(DenyAll) = %v, want ErrURLRefused", err)
	}
	if err := urlpolicy.Check(ctx, urlpolicy.AllowAll(), req); err != nil {
		t.Fatalf("Check(AllowAll) = %v, want nil", err)
	}

	// Custom error returned by policy is wrapped into sanitized *URLRefusedError while preserving Unwrap.
	customSentinel := errors.New("disallowed host")
	customPolicy := urlpolicy.PolicyFunc(func(_ context.Context, r urlpolicy.URLCheckRequest) error {
		return errors.Join(customSentinel, errors.New("rejected "+r.Target))
	})
	err := urlpolicy.Check(ctx, customPolicy, req)
	if !errors.Is(err, urlpolicy.ErrURLRefused) || !errors.Is(err, customSentinel) {
		t.Fatalf("Check(customPolicy) = %v, want ErrURLRefused and customSentinel", err)
	}
	if strings.Contains(err.Error(), "secret999") || strings.Contains(err.Error(), "priv888") {
		t.Fatalf("Check(customPolicy).Error() leaked secret: %q", err.Error())
	}

	// Partial *URLRefusedError returned by policy has missing Target/Origin fields populated and sanitized,
	// even when Target was pre-redacted, Origin was partially populated, Origin.Source is a URL, and Reason
	// embedded raw secrets from req.Target, req.Origin.Base, and req.Origin.Source!
	richReq := urlpolicy.URLCheckRequest{
		Target: "//u1:targetSec111@evil.example/repo.git?token=qSec222#fSec333",
		Origin: urlpolicy.Origin{
			Kind:   urlpolicy.OriginAlternates,
			Source: "https://u2:srcSec444@origin.example/repo.git/objects/info/http-alternates",
			Key:    "http-alternates",
			Base:   "https://u3:baseSec555@origin.example/repo.git",
		},
	}
	partialPolicy := urlpolicy.PolicyFunc(func(_ context.Context, r urlpolicy.URLCheckRequest) error {
		return &urlpolicy.URLRefusedError{
			Target: urlpolicy.RedactURL(r.Target),
			Origin: urlpolicy.Origin{Kind: urlpolicy.OriginRedirect},
			Reason: "denied " + r.Target + " from " + r.Origin.Base + " listed at " + r.Origin.Source,
		}
	})
	pErr := urlpolicy.Check(ctx, partialPolicy, richReq)
	var uErr *urlpolicy.URLRefusedError
	if !errors.As(pErr, &uErr) {
		t.Fatalf("expected *URLRefusedError, got %T (%v)", pErr, pErr)
	}
	if uErr.Origin.Key != "http-alternates" || uErr.Origin.Base == "" || uErr.Origin.Source == "" {
		t.Fatalf("partial *URLRefusedError dropped Origin provenance fields: %+v", uErr.Origin)
	}
	for _, secret := range []string{"targetSec111", "qSec222", "fSec333", "srcSec444", "baseSec555"} {
		if strings.Contains(uErr.Target, secret) ||
			strings.Contains(uErr.Origin.Source, secret) ||
			strings.Contains(uErr.Origin.Base, secret) ||
			strings.Contains(uErr.Reason, secret) ||
			strings.Contains(uErr.Error(), secret) {
			t.Fatalf("secret %q leaked in %+v (%q)", secret, uErr, uErr.Error())
		}
	}

	// PolicyFunc.CheckURL panics on nil context and honors already-cancelled context even when nil.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected PolicyFunc(nil).CheckURL(nil, req) to panic")
			}
		}()
		_ = urlpolicy.PolicyFunc(nil).CheckURL(nil, req) //nolint:staticcheck // intentional nil-context misuse check
	}()
	if err := urlpolicy.PolicyFunc(nil).CheckURL(cancelledCtx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("PolicyFunc(nil).CheckURL(cancelledCtx) = %v, want context.Canceled", err)
	}
}

func TestOriginProvenancePreservationAcrossRewriteAndRedirect(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-policy",
		"REQ-carrier-policy-origin",
		"REQ-carrier-url-error-data",
	)

	// 1. Indirect submodule URL resolved against parent base and then redirected
	// preserves OriginSubmodule provenance throughout rather than becoming caller-chosen.
	subReq := urlpolicy.URLCheckRequest{
		Target: "../sub.git",
		Origin: urlpolicy.Origin{
			Kind:   urlpolicy.OriginSubmodule,
			Source: ".gitmodules",
			Key:    "submodule.sub.url",
			Base:   "https://alice:pw@host.example/org/super.git",
		},
	}
	resolved := urlpolicy.ResolvePreservingOrigin(subReq, "https://alice:pw@host.example/org/sub.git")
	if resolved.Origin.Kind != urlpolicy.OriginSubmodule ||
		resolved.Origin.Source != ".gitmodules" ||
		resolved.Origin.Key != "submodule.sub.url" {
		t.Fatalf("ResolvePreservingOrigin lost submodule provenance: %+v", resolved)
	}

	redirected := resolved.WithRedirect("https://mirror.example/org/sub.git")
	if redirected.Origin.Kind != urlpolicy.OriginSubmodule ||
		redirected.Origin.Source != ".gitmodules" ||
		redirected.Origin.Key != "submodule.sub.url" ||
		redirected.Target != "https://mirror.example/org/sub.git" {
		t.Fatalf("WithRedirect lost indirect provenance: %+v", redirected)
	}

	// Sanitize redacts Base and Target without losing provenance metadata.
	sanitized := redirected.Sanitize()
	if strings.Contains(sanitized.Origin.Base, "alice") || strings.Contains(sanitized.Origin.Base, "pw") {
		t.Fatalf("Sanitize leaked base credentials: %+v", sanitized)
	}
	if sanitized.Origin.Kind != urlpolicy.OriginSubmodule {
		t.Fatalf("Sanitize altered Origin.Kind: %+v", sanitized)
	}

	// 2. Caller-chosen initial request (empty OriginKind) redirected by server
	// acquires OriginRedirect with Base set to the initial URL.
	directReq := urlpolicy.URLCheckRequest{Target: "https://host.example/repo.git"}
	hop1 := directReq.WithRedirect("https://cdn.example/repo.git")
	if hop1.Origin.Kind != urlpolicy.OriginRedirect || hop1.Origin.Base != "https://host.example/repo.git" {
		t.Fatalf("direct WithRedirect = %+v, want OriginRedirect with Base", hop1)
	}

	// 3. ResolvePreservingOrigin populates Base when empty and target changes.
	helperReq := urlpolicy.URLCheckRequest{
		Target: "custom::https://origin.example/repo.git",
		Origin: urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "remote-custom"},
	}
	rewritten := urlpolicy.ResolvePreservingOrigin(helperReq, "https://origin.example/repo.git")
	if rewritten.Origin.Kind != urlpolicy.OriginHelper || rewritten.Origin.Base != "custom::https://origin.example/repo.git" {
		t.Fatalf("ResolvePreservingOrigin = %+v", rewritten)
	}
}
