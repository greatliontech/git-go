package signature_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"pgregory.net/rapid"
)

func TestDetectFormat(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		raw      string
		wantName string
		wantOK   bool
	}{
		{name: "openpgp_sig", raw: testPGPArmor, wantName: "openpgp", wantOK: true},
		{name: "openpgp_msg", raw: testPGPMsg, wantName: "openpgp", wantOK: true},
		{name: "x509", raw: testX509Sig, wantName: "x509", wantOK: true},
		{name: "ssh", raw: testSSHSig, wantName: "ssh", wantOK: true},
		{name: "not_at_start", raw: "  " + testPGPArmor, wantName: "", wantOK: false},
		{name: "unknown", raw: "-----BEGIN UNKNOWN-----\n-----END UNKNOWN-----\n", wantName: "", wantOK: false},
		{name: "empty", raw: "", wantName: "", wantOK: false},
	}

	for _, tc := range cases {
		got, ok := signature.DetectFormat([]byte(tc.raw))
		if ok != tc.wantOK {
			t.Fatalf("%s: DetectFormat ok = %v, want %v", tc.name, ok, tc.wantOK)
		}
		if tc.wantOK {
			if got == nil || got.Name() != tc.wantName {
				t.Fatalf("%s: DetectFormat = %v, want %q", tc.name, got, tc.wantName)
			}
		} else if got != nil {
			t.Fatalf("%s: DetectFormat = %v, want nil", tc.name, got)
		}
	}
}

func TestCustomArmorFormatValidationCloningAndMuxVerifier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Invalid format definitions fail with ErrInvalidFormat / *InvalidFormatError.
	badSpecs := []struct {
		label  string
		name   string
		blocks []signature.ArmorBlock
	}{
		{label: "empty_name", name: "", blocks: []signature.ArmorBlock{{OpenMarker: "-----BEGIN X-----", CloseMarker: "-----END X-----"}}},
		{label: "nul_name", name: "pq\x00sig", blocks: []signature.ArmorBlock{{OpenMarker: "-----BEGIN X-----", CloseMarker: "-----END X-----"}}},
		{label: "lf_name", name: "pq\nsig", blocks: []signature.ArmorBlock{{OpenMarker: "-----BEGIN X-----", CloseMarker: "-----END X-----"}}},
		{label: "no_blocks", name: "pqsig", blocks: nil},
		{label: "empty_open", name: "pqsig", blocks: []signature.ArmorBlock{{OpenMarker: "", CloseMarker: "-----END X-----"}}},
		{label: "cr_open", name: "pqsig", blocks: []signature.ArmorBlock{{OpenMarker: "-----BEGIN X-----\r", CloseMarker: "-----END X-----"}}},
		{label: "empty_close", name: "pqsig", blocks: []signature.ArmorBlock{{OpenMarker: "-----BEGIN X-----", CloseMarker: ""}}},
		{label: "lf_close", name: "pqsig", blocks: []signature.ArmorBlock{{OpenMarker: "-----BEGIN X-----", CloseMarker: "-----END X-----\n"}}},
	}
	for _, tc := range badSpecs {
		_, err := signature.NewArmorFormat(tc.name, tc.blocks...)
		var invErr *signature.InvalidFormatError
		if !errors.Is(err, signature.ErrInvalidFormat) || !errors.As(err, &invErr) {
			t.Fatalf("%s: NewArmorFormat err = %v, want *InvalidFormatError", tc.label, err)
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected MustNewArmorFormat to panic", tc.label)
				}
			}()
			_ = signature.MustNewArmorFormat(tc.name, tc.blocks...)
		}()
	}

	// Defensive cloning of NewArmorFormat inputs, ArmorBlocks() return, and DefaultFormats().
	inputBlocks := []signature.ArmorBlock{
		{OpenMarker: "-----BEGIN ML-DSA SIGNATURE-----", CloseMarker: "-----END ML-DSA SIGNATURE-----"},
	}
	pqFmt, err := signature.NewArmorFormat("mldsa87", inputBlocks...)
	if err != nil {
		t.Fatalf("NewArmorFormat: %v", err)
	}
	if got := fmt.Sprint(pqFmt); got != "mldsa87" {
		t.Fatalf("fmt.Sprint(pqFmt) = %q, want mldsa87", got)
	}
	inputBlocks[0].OpenMarker = "MUTATED"
	gotBlocks := pqFmt.ArmorBlocks()
	if gotBlocks[0].OpenMarker != "-----BEGIN ML-DSA SIGNATURE-----" {
		t.Fatalf("NewArmorFormat aliased caller input slice: %+v", gotBlocks)
	}
	gotBlocks[0].CloseMarker = "MUTATED"
	if pqFmt.ArmorBlocks()[0].CloseMarker != "-----END ML-DSA SIGNATURE-----" {
		t.Fatalf("ArmorBlocks() aliased internal slice")
	}
	defs := signature.DefaultFormats()
	if len(defs) != 3 {
		t.Fatalf("DefaultFormats len = %d, want 3", len(defs))
	}
	defs[0] = pqFmt
	if signature.DefaultFormats()[0].Name() != "openpgp" {
		t.Fatalf("DefaultFormats() aliased internal slice")
	}

	// Custom Format implementation with invalid blocks (including a mixed {valid, invalid} block slice):
	// rejected by ValidateFormats/Split/Sign, and skipped atomically as a whole by lenient helpers.
	badCustom := customInvalidFormat{
		name: "badcustom",
		blocks: []signature.ArmorBlock{
			{OpenMarker: "-----BEGIN PARTIAL VALID-----", CloseMarker: "-----END PARTIAL VALID-----"},
			{OpenMarker: "bad\nopen", CloseMarker: "bad"},
		},
	}
	if err := signature.ValidateFormats(pqFmt); err != nil {
		t.Fatalf("ValidateFormats(pqFmt) = %v, want nil", err)
	}
	if err := signature.ValidateFormats(badCustom); !errors.Is(err, signature.ErrInvalidFormat) {
		t.Fatalf("ValidateFormats(badCustom) = %v, want ErrInvalidFormat", err)
	}
	commit := buildTestCommit(t, object.SHA1, "custom format test\n")
	if _, err := signature.SplitObject(ctx, commit, badCustom); !errors.Is(err, signature.ErrInvalidFormat) {
		t.Fatalf("SplitObject(badCustom) = %v, want ErrInvalidFormat", err)
	}
	if _, err := signature.SignCommit(ctx, commit, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return nil, nil
	}), badCustom); !errors.Is(err, signature.ErrInvalidFormat) {
		t.Fatalf("SignCommit(badCustom) = %v, want ErrInvalidFormat", err)
	}
	if f, ok := signature.DetectFormat([]byte("-----BEGIN PARTIAL VALID-----\nabc\n-----END PARTIAL VALID-----\n"), badCustom, pqFmt); ok || f != nil {
		t.Fatalf("DetectFormat matched valid block inside invalid Format = (%v, %v), want (nil, false)", f, ok)
	}
	if signature.HasMarkerPrefix("-----BEGIN PARTIAL VALID-----", badCustom, pqFmt) {
		t.Fatalf("HasMarkerPrefix matched valid block inside invalid Format")
	}
	if off, ok := signature.FindTagBoundary("msg\n-----BEGIN PARTIAL VALID-----\nabc\n-----END PARTIAL VALID-----\n", badCustom, pqFmt); ok {
		t.Fatalf("FindTagBoundary matched valid block inside invalid Format at offset %d", off)
	}
	if f, ok := signature.DetectFormat([]byte("-----BEGIN ML-DSA SIGNATURE-----\nabc\n-----END ML-DSA SIGNATURE-----\n"), badCustom, pqFmt); !ok || f.Name() != "mldsa87" {
		t.Fatalf("DetectFormat with badCustom + pqFmt = (%v, %v), want mldsa87", f, ok)
	}
	if !signature.HasMarkerPrefix("-----BEGIN ML-DSA SIGNATURE-----", badCustom, pqFmt) {
		t.Fatalf("HasMarkerPrefix failed for pqFmt")
	}
	if off, ok := signature.FindTagBoundary("msg\n-----BEGIN ML-DSA SIGNATURE-----\nabc\n-----END ML-DSA SIGNATURE-----\n", badCustom, pqFmt); !ok || off != 4 {
		t.Fatalf("FindTagBoundary = (%d, %v), want (4, true)", off, ok)
	}

	// Custom format SignCommit + ModifyCommit preservation + MuxVerifier dispatch & UnsupportedFormatError.
	pqArmor := "-----BEGIN ML-DSA SIGNATURE-----\nPQPayloadLine1==\n-----END ML-DSA SIGNATURE-----\n"
	signedPQ, err := signature.SignCommit(ctx, commit, signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte(pqArmor), nil
	}), pqFmt)
	if err != nil {
		t.Fatalf("SignCommit(pqFmt): %v", err)
	}
	// Default formats do not recognize mldsa87, so SplitObject with default formats fails as ambiguous.
	if _, err := signature.SplitObject(ctx, signedPQ); !errors.Is(err, signature.ErrAmbiguous) {
		t.Fatalf("SplitObject(signedPQ, defaultFormats) = %v, want ErrAmbiguous", err)
	}

	verifiers := map[string]signature.Verifier{
		"mldsa87": signature.VerifierFunc(func(_ context.Context, _, sig []byte, f signature.Format) (signature.VerifierOutput, error) {
			return signature.VerifierOutput{
				Valid:  string(sig) == pqArmor && f.Name() == "mldsa87",
				Signer: "PQ-Alice",
			}, nil
		}),
	}
	mux := signature.MuxVerifier(verifiers)
	// Mutate caller map after constructing MuxVerifier to verify defensive map cloning.
	delete(verifiers, "mldsa87")

	verdict, err := signature.Verify(ctx, signedPQ, mux, pqFmt)
	if err != nil || !verdict.Signed || !verdict.Valid || verdict.SigFormat.Name() != "mldsa87" || verdict.Signer != "PQ-Alice" {
		t.Fatalf("Verify(signedPQ, mux, pqFmt) = (%+v, %v)", verdict, err)
	}

	// Unregistered format in MuxVerifier yields *UnsupportedFormatError directly from both MuxVerifier and Verify/VerifySplit.
	if _, err := mux.Verify(ctx, []byte("x"), []byte(testPGPArmor), signature.OpenPGP); !errors.Is(err, signature.ErrUnsupportedFormat) {
		t.Fatalf("mux.Verify unregistered = %v, want ErrUnsupportedFormat", err)
	}
	if _, err := mux.Verify(ctx, []byte("x"), nil, nil); !errors.Is(err, signature.ErrUnsupportedFormat) {
		t.Fatalf("mux.Verify nil format = %v, want ErrUnsupportedFormat", err)
	}
	signedPGP, err := signature.SignCommit(ctx, commit, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return []byte(testPGPArmor), nil
	}))
	if err != nil {
		t.Fatalf("SignCommit(PGP): %v", err)
	}
	_, muxVerifyErr := signature.Verify(ctx, signedPGP, mux)
	var fnErr *signature.FunctionFailureError
	if !errors.Is(muxVerifyErr, signature.ErrUnsupportedFormat) || errors.As(muxVerifyErr, &fnErr) {
		t.Fatalf("Verify(signedPGP, mux) = %v, want direct ErrUnsupportedFormat without FunctionFailureError wrapper", muxVerifyErr)
	}

	// ModifyCommit preserves gpgsig ExtraHeaders now that gpgsig* is unreserved in object builders.
	modifiedSigned, err := object.ModifyCommit(ctx, signedPQ, func(spec *object.CommitSpec) {
		// Leave ExtraHeaders intact while inspecting them.
	})
	if err != nil {
		t.Fatalf("ModifyCommit(signedPQ): %v", err)
	}
	if modifiedSigned.ID() != signedPQ.ID() {
		t.Fatalf("ModifyCommit changed ID of signed commit when spec was untouched: got %s, want %s", modifiedSigned.ID(), signedPQ.ID())
	}

	// MuxVerifier panics on nil entry.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected MuxVerifier to panic on nil verifier entry")
			}
		}()
		_ = signature.MuxVerifier(map[string]signature.Verifier{"openpgp": nil})
	}()
}

func TestHeaderNameAndFoldHeader(t *testing.T) {
	t.Parallel()

	if got := signature.HeaderName(object.SHA1); got != "gpgsig" {
		t.Fatalf("HeaderName(SHA1) = %q, want gpgsig", got)
	}
	if got := signature.HeaderName(object.SHA256); got != "gpgsig-sha256" {
		t.Fatalf("HeaderName(SHA256) = %q, want gpgsig-sha256", got)
	}

	rapid.Check(t, func(rt *rapid.T) {
		objFmt := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		lines := rapid.SliceOfN(rapid.StringMatching(`[A-Za-z0-9+/= :.-]{0,32}`), 1, 5).Draw(rt, "lines")
		armor := "-----BEGIN SSH SIGNATURE-----\n" + strings.Join(lines, "\n") + "\n-----END SSH SIGNATURE-----\n"
		hdrName := signature.HeaderName(objFmt)
		folded := signature.FoldHeader(hdrName, armor)
		if !strings.HasPrefix(folded, hdrName+" -----BEGIN SSH SIGNATURE-----\n") || !strings.HasSuffix(folded, " -----END SSH SIGNATURE-----\n") {
			rt.Fatalf("unexpected FoldHeader output: %q", folded)
		}
	})
}
