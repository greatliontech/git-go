package transport_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCarrierSetBoundsConsentSchemePolicyAndNoHelperFallback(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-seam",
		"REQ-carrier-set",
		"REQ-carrier-dependencies",
		"REQ-carrier-bound-inputs",
		"REQ-carrier-bounds",
		"REQ-carrier-ownership",
		"REQ-carrier-close",
		"REQ-carrier-policy",
		"REQ-carrier-policy-origin",
		"REQ-carrier-policy-before",
		"REQ-carrier-scheme-policy",
		"REQ-carrier-extension",
		"REQ-carrier-like-git-set",
		"REQ-carrier-no-helper-spawn",
		"REQ-carrier-invalid-first",
		"REQ-carrier-cancel",
		"REQ-carrier-success",
		"REQ-carrier-live",
	)

	ctx := context.Background()

	// 1. AddressFamily & CarrierBounds validation.
	for _, fam := range []transport.AddressFamily{
		transport.AddressFamilyAll,
		transport.AddressFamilyIPv4,
		transport.AddressFamilyIPv6,
	} {
		if !fam.Valid() || fam.String() == "" || fam.TCPNetwork() == "" {
			t.Fatalf("AddressFamily(%v) mismatch", fam)
		}
	}
	if transport.AddressFamily(99).Valid() {
		t.Fatalf("expected AddressFamily(99) invalid")
	}

	bounds := transport.DefaultCarrierBounds()
	if err := transport.ValidateCarrierBounds(bounds, "https", "open", "https://example.com/repo.git"); err != nil {
		t.Fatalf("DefaultCarrierBounds invalid: %v", err)
	}
	// Explicit zero CarrierBounds is structurally valid (zero counts/bytes admit none, zero idle permits no waiting).
	if err := transport.ValidateCarrierBounds(transport.CarrierBounds{}, "https", "open", ""); err != nil {
		t.Fatalf("zero CarrierBounds should pass structural validation: %v", err)
	}
	if err := transport.ValidateCarrierBounds(transport.CarrierBounds{MaxRedirects: -1}, "https", "open", ""); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure for negative MaxRedirects, got %v", err)
	}

	// 2. DefaultGitSchemePolicy: http/https/git/ssh always allowed, ext never, file/fd/custom only when UserInitiated!
	defPol := transport.DefaultGitSchemePolicy()
	for _, s := range []string{"http", "https", "git", "ssh"} {
		if !defPol.AllowScheme(transport.SchemeCheckRequest{Scheme: s, UserInitiated: false}) {
			t.Fatalf("expected %q allowed when UserInitiated=false", s)
		}
	}
	if defPol.AllowScheme(transport.SchemeCheckRequest{Scheme: "ext", UserInitiated: true}) {
		t.Fatalf("expected ext denied by DefaultGitSchemePolicy even when UserInitiated=true")
	}
	if defPol.AllowScheme(transport.SchemeCheckRequest{Scheme: "file", UserInitiated: false}) {
		t.Fatalf("expected file denied when UserInitiated=false")
	}
	if !defPol.AllowScheme(transport.SchemeCheckRequest{Scheme: "file", UserInitiated: true}) {
		t.Fatalf("expected file allowed when UserInitiated=true")
	}

	var nilSchemeFunc transport.SchemePolicyFunc
	if nilSchemeFunc.AllowScheme(transport.SchemeCheckRequest{Scheme: "https", UserInitiated: true}) {
		t.Fatalf("nil SchemePolicyFunc must deny")
	}

	// 3. Precedence: unset/zero Address & invalid bounds fail BEFORE context cancellation (`REQ-carrier-invalid-first`).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	contacted := false
	customCarrier := transport.CarrierFunc(func(_ context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		contacted = true
		return transport.NewStreamConversation(
			transport.CarrierMetadata{Carrier: "custom", Destination: req.Address.Raw(), Service: req.Service},
			bytes.NewReader(nil),
			&bytes.Buffer{},
			nil,
		)
	})
	set := transport.NewCarrierSet(
		transport.CarrierEntry{Name: "https", Carrier: customCarrier},
		transport.CarrierEntry{Name: "myhelper", Carrier: customCarrier},
	)

	if _, err := set.Open(cancelledCtx, transport.ServiceRequest{
		Address:      transport.Address{},
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		SchemePolicy: transport.AllowAllSchemes(),
	}); !errors.Is(err, transport.ErrCarrierFailure) || contacted {
		t.Fatalf("unset Address must fail with ErrCarrierFailure before cancellation/contact, got %v (contacted=%v)", err, contacted)
	}

	// Valid address + pre-cancelled context fails with context.Canceled BEFORE policy callbacks or contact (`REQ-carrier-cancel`).
	policyCalled := false
	if _, err := set.Open(cancelledCtx, transport.ServiceRequest{
		Address:      transport.MustParseAddress("https://example.com/repo.git"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		Origin:       urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule},
		URLPolicy:    urlpolicy.PolicyFunc(func(_ context.Context, _ urlpolicy.URLCheckRequest) error { policyCalled = true; return nil }),
		SchemePolicy: transport.AllowAllSchemes(),
	}); !errors.Is(err, context.Canceled) || policyCalled || contacted {
		t.Fatalf("expected context.Canceled before policy/contact, got %v (policyCalled=%v contacted=%v)", err, policyCalled, contacted)
	}

	// 4. Indirect URL denied by URLPolicy fails with urlpolicy.ErrURLRefused BEFORE contact (`REQ-carrier-policy-before`).
	if _, err := set.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress("https://evil.example.com/repo.git"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		Origin:       urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule},
		URLPolicy:    urlpolicy.DenyAll(),
		SchemePolicy: transport.AllowAllSchemes(),
	}); !errors.Is(err, urlpolicy.ErrURLRefused) || contacted {
		t.Fatalf("expected ErrURLRefused with zero contact, got %v (contacted=%v)", err, contacted)
	}

	// 5. Scheme disabled fails with ErrCarrierFailure BEFORE contact (`REQ-carrier-scheme-policy`).
	if _, err := set.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress("https://example.com/repo.git"),
		Service:      transport.ServiceUploadPack,
		Bounds:       bounds,
		SchemePolicy: transport.DenyAllSchemes(),
	}); !errors.Is(err, transport.ErrCarrierFailure) || contacted {
		t.Fatalf("expected ErrCarrierFailure on denied scheme, got %v (contacted=%v)", err, contacted)
	}

	// 6. Explicit `<name>::<address>` passes intact Opaque, and if explicit carrier fails, fallback helper is NEVER spawned (`REQ-carrier-extension`, `REQ-carrier-no-helper-spawn`).
	helperFallbackCalled := false
	decliningErr := transport.NewCarrierFailureError("custom", transport.ConversationStream, "open", "myhelper::opaque/target", "custom declined", nil)
	setWithFallback := transport.NewCarrierSet(
		transport.CarrierEntry{
			Name: "myhelper",
			Carrier: transport.CarrierFunc(func(_ context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
				if req.Address.Opaque() != "opaque/target" {
					t.Errorf("Opaque = %q, want opaque/target", req.Address.Opaque())
				}
				return nil, decliningErr
			}),
		},
	).WithFallbackHelper(transport.CarrierFunc(func(_ context.Context, _ transport.ServiceRequest) (transport.Conversation, error) {
		helperFallbackCalled = true
		return nil, nil
	}))

	if _, err := setWithFallback.Open(ctx, transport.ServiceRequest{
		Address:       transport.MustParseAddress("myhelper::opaque/target"),
		UserInitiated: true,
		Service:       transport.ServiceUploadPack,
		Bounds:        bounds,
		SchemePolicy:  transport.AllowSchemes("myhelper", "unlisted"),
	}); !errors.Is(err, transport.ErrCarrierFailure) || helperFallbackCalled {
		t.Fatalf("explicit carrier failure must NOT fall back to helper, got err=%v fallbackCalled=%v", err, helperFallbackCalled)
	}

	// Unlisted helper DOES route to explicit WithFallbackHelper when permitted.
	_, _ = setWithFallback.Open(ctx, transport.ServiceRequest{
		Address:       transport.MustParseAddress("unlisted::dest"),
		UserInitiated: true,
		Service:       transport.ServiceUploadPack,
		Bounds:        bounds,
		SchemePolicy:  transport.AllowSchemes("myhelper", "unlisted"),
	})
	if !helperFallbackCalled {
		t.Fatalf("expected unlisted::dest to dispatch to explicit fallback helper")
	}

	// MaxAddressBytes enforcement (`REQ-carrier-bounds`).
	tinyBounds := bounds
	tinyBounds.MaxAddressBytes = 5
	if _, err := set.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress("https://example.com/repo.git"),
		Service:      transport.ServiceUploadPack,
		Bounds:       tinyBounds,
		SchemePolicy: transport.AllowAllSchemes(),
	}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure when address exceeds MaxAddressBytes, got %v", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		scheme := rapid.StringMatching(`[a-z][a-z0-9]{2,8}`).Draw(rt, "scheme")
		pol := transport.AllowSchemes(scheme)
		if !pol.AllowScheme(transport.SchemeCheckRequest{Scheme: scheme}) {
			rt.Fatalf("AllowSchemes(%q) denied %q", scheme, scheme)
		}
		if pol.AllowScheme(transport.SchemeCheckRequest{Scheme: scheme + "x"}) {
			rt.Fatalf("AllowSchemes(%q) admitted %qx", scheme, scheme)
		}
	})
}

func TestAllowRegisteredCarriersAdmitsCustomSchemesWithoutLooseningBuiltins(t *testing.T) {
	t.Parallel()

	nopCarrier := transport.CarrierFunc(func(_ context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		return transport.NewStreamConversation(
			transport.CarrierMetadata{Carrier: req.Address.Scheme(), Service: req.Service, Destination: req.Address.Raw()},
			bytes.NewReader(nil),
			&bytes.Buffer{},
			nil,
		)
	})
	set := transport.NewCarrierSet(
		transport.CarrierEntry{Name: "wss", Carrier: nopCarrier},
		transport.CarrierEntry{Name: "ext", Carrier: nopCarrier},
		transport.CarrierEntry{Name: "file", Carrier: nopCarrier},
	)
	pol := transport.AllowRegisteredCarriers(set, transport.DefaultGitSchemePolicy())

	// Explicitly registered custom scheme "wss" is allowed even when UserInitiated == false.
	if !pol.AllowScheme(transport.SchemeCheckRequest{Scheme: "wss", UserInitiated: false}) {
		t.Fatalf("AllowRegisteredCarriers denied registered custom scheme 'wss'")
	}
	// Built-in restricted schemes ("ext", "fd", "file") still defer to base policy!
	if pol.AllowScheme(transport.SchemeCheckRequest{Scheme: "ext", UserInitiated: true}) {
		t.Fatalf("AllowRegisteredCarriers must NOT loosen base policy on 'ext'")
	}
	if pol.AllowScheme(transport.SchemeCheckRequest{Scheme: "file", UserInitiated: false}) {
		t.Fatalf("AllowRegisteredCarriers must NOT loosen non-user-initiated 'file'")
	}
	if !pol.AllowScheme(transport.SchemeCheckRequest{Scheme: "file", UserInitiated: true}) {
		t.Fatalf("AllowRegisteredCarriers should preserve user-initiated 'file' from base policy")
	}
	// Unregistered custom scheme remains denied when UserInitiated == false.
	if pol.AllowScheme(transport.SchemeCheckRequest{Scheme: "grpc", UserInitiated: false}) {
		t.Fatalf("AllowRegisteredCarriers admitted unregistered 'grpc'")
	}
}
