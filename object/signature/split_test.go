package signature_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"pgregory.net/rapid"
)

func TestTagAndMergeTagSignatureSplitSignVerify(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	commit := buildTestCommit(t, object.SHA1, "Tagged commit\n")
	ident := sampleIdentity()
	unsignedTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("Release v1.0.0\n"),
	})
	if err != nil {
		t.Fatalf("NewTag: %v", err)
	}
	unsignedTagBytes := readAllObjectBytes(t, ctx, unsignedTag)

	signedTag, err := signature.SignTag(ctx, unsignedTag, signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		if !bytes.Equal(payload, unsignedTagBytes) {
			t.Fatalf("SignTag payload mismatch")
		}
		return []byte(testPGPArmor), nil
	}))
	if err != nil {
		t.Fatalf("SignTag: %v", err)
	}
	if _, err := signedTag.Target(ctx); err != nil {
		t.Fatalf("signedTag.Target capability lost: %v", err)
	}

	tagSplit, err := signature.SplitObject(ctx, signedTag)
	if err != nil {
		t.Fatalf("SplitObject signedTag: %v", err)
	}
	if !tagSplit.Signed || tagSplit.SigFormat.Name() != signature.OpenPGP.Name() || !bytes.Equal(tagSplit.Payload, unsignedTagBytes) {
		t.Fatalf("unexpected tagSplit: %+v", tagSplit)
	}

	tagVerdict, err := signature.Verify(ctx, signedTag, signature.VerifierFunc(func(_ context.Context, _, _ []byte, format signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{Valid: format.Name() == signature.OpenPGP.Name()}, nil
	}))
	if err != nil || !tagVerdict.Valid {
		t.Fatalf("Verify(signedTag) = (%+v, %v)", tagVerdict, err)
	}

	signedTagRaw := readAllObjectBytes(t, ctx, signedTag)
	mtHeader := object.Header{Name: "mergetag", Value: strings.TrimSuffix(string(signedTagRaw), "\n")}
	mtSplit, err := signature.SplitMergeTag(ctx, object.SHA1, mtHeader)
	if err != nil {
		t.Fatalf("SplitMergeTag: %v", err)
	}
	if !mtSplit.Signed || mtSplit.Kind != object.KindTag || mtSplit.SigFormat.Name() != signature.OpenPGP.Name() || !bytes.Equal(mtSplit.Payload, unsignedTagBytes) {
		t.Fatalf("unexpected SplitMergeTag result: %+v", mtSplit)
	}

	multiCompleteTagRaw := append(append([]byte{}, unsignedTagBytes...), []byte(testPGPArmor+testSSHSig)...)
	multiSplit, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, multiCompleteTagRaw)
	if err != nil || !multiSplit.Signed || multiSplit.SigFormat.Name() != signature.SSH.Name() {
		t.Fatalf("multiCompleteTagRaw split = %+v, err = %v", multiSplit, err)
	}

	incompletePrefixRaw := append(append([]byte{}, unsignedTagBytes...), []byte("-----BEGIN PGP SIGNATURE-----\nincomplete\n"+testSSHSig)...)
	if _, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, incompletePrefixRaw); !errors.Is(err, signature.ErrAmbiguous) {
		t.Fatalf("incompletePrefixRaw err = %v, want ErrAmbiguous", err)
	}

	noLFTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0-nolf",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("No trailing newline"),
	})
	if err != nil {
		t.Fatalf("NewTag noLF: %v", err)
	}
	if _, err := signature.SignTag(ctx, noLFTag, signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte(testPGPArmor), nil
	})); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("SignTag without trailing LF err = %v, want ErrInvalidObject", err)
	}

	blob := mustTestBlob(t, object.SHA1, "blob")
	if _, err := signature.SplitObject(ctx, blob); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("SplitObject blob err = %v, want ErrUnexpectedObjectType", err)
	}

	_, err = signature.SignCommit(ctx, commit, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return nil, errors.New("hardware token disconnected")
	}))
	if !errors.Is(err, signature.ErrFunctionFailed) {
		t.Fatalf("SignCommit signer error = %v, want ErrFunctionFailed", err)
	}
	_, err = signature.Verify(ctx, signedTag, signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{}, errors.New("verifier crashed")
	}))
	if !errors.Is(err, signature.ErrFunctionFailed) {
		t.Fatalf("Verify verifier error = %v, want ErrFunctionFailed", err)
	}
	for _, badSig := range []string{
		"-----BEGIN PGP SIGNATURE-----\n\x00\n-----END PGP SIGNATURE-----\n",
		"-----BEGIN PGP SIGNATURE-----\r\niQEzBAABCAAdFiEE\r\n-----END PGP SIGNATURE-----\r\n",
		"-----BEGIN PGP SIGNATURE-----\nno-trailing-lf\n-----END PGP SIGNATURE-----",
		testPGPArmor + testPGPMsg,
	} {
		_, err := signature.SignCommit(ctx, commit, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
			return []byte(badSig), nil
		}))
		if !errors.Is(err, signature.ErrAmbiguous) {
			t.Fatalf("SignCommit bad signer output %q err = %v, want ErrAmbiguous", badSig, err)
		}
	}
	crlfSig := "-----BEGIN PGP SIGNATURE-----\r\niQEzBAABCAAdFiEE\r\n-----END PGP SIGNATURE-----\r\n"
	_, crErr := signature.SignTag(ctx, unsignedTag, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return []byte(crlfSig), nil
	}))
	var crAmbig *signature.AmbiguousError
	if !errors.As(crErr, &crAmbig) || len(crAmbig.Offsets) != 1 || crAmbig.Offsets[0] != 29 {
		t.Fatalf("SignTag(CRLF signer output) = (%+v, %v), want AmbiguousError at offset 29", crAmbig, crErr)
	}
	// Splitting an existing stored tag with CRLF armor lines remains tolerated.
	storedCRLFTag := append(bytes.Clone(unsignedTagBytes), []byte(crlfSig)...)
	crlfSplit, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, storedCRLFTag)
	if err != nil || !crlfSplit.Signed || crlfSplit.SigFormat != signature.OpenPGP {
		t.Fatalf("SplitBytes(storedCRLFTag) = (%+v, %v), want Signed=true OpenPGP", crlfSplit, err)
	}

	// Short commit with malformed parent header must be rejected regardless of remaining body length.
	shortBadCommit := []byte("tree " + strings.Repeat("1", 40) + "\nparent bad\n\nmsg\n")
	var malParent *object.MalformedObjectError
	if _, err := signature.SplitBytes(ctx, object.SHA1, object.KindCommit, shortBadCommit); !errors.Is(err, object.ErrMalformedObject) || !errors.As(err, &malParent) || malParent.Field != "parent" || malParent.Offset != 46 {
		t.Fatalf("SplitBytes(shortBadCommit) = %v, want *MalformedObjectError{Field: parent, Offset: 46}", err)
	}
}

func FuzzSignatureDetectionAndSplitting(f *testing.F) {
	f.Add([]byte("tree 0000000000000000000000000000000000000000\nauthor A <a@b.c> 0 +0000\ncommitter A <a@b.c> 0 +0000\ngpgsig -----BEGIN PGP SIGNATURE-----\n iQEz\n -----END PGP SIGNATURE-----\n\nmsg\n"))
	f.Add([]byte("object 1111111111111111111111111111111111111111\ntype commit\ntag v1\ntagger A <a@b.c> 0 +0000\n\nmsg\n" + testSSHSig))

	f.Fuzz(func(t *testing.T, raw []byte) {
		fmtDetected, ok := signature.DetectFormat(raw)
		if ok && fmtDetected == nil {
			t.Fatalf("DetectFormat returned ok=true with nil Format")
		}

		for _, objFmt := range []object.Format{object.SHA1, object.SHA256} {
			for _, kind := range []object.Kind{object.KindCommit, object.KindTag} {
				split, err := signature.SplitBytes(context.Background(), objFmt, kind, raw)
				if err != nil {
					continue
				}
				if split.Signed {
					if len(split.Signature) == 0 || split.SigFormat == nil {
						t.Fatalf("Signed=true with empty Signature or nil SigFormat: %+v", split)
					}
				} else if split.Payload != nil || split.Signature != nil || split.SigFormat != nil {
					t.Fatalf("Signed=false with populated signed fields: %+v", split)
				}
				for _, hs := range split.HeaderSignatures {
					if hs.Header != "gpgsig" && hs.Header != "gpgsig-sha256" {
						t.Fatalf("unexpected HeaderSignature header %q", hs.Header)
					}
				}
			}
		}
	})
}

func TestTagHeaderSignatureSplitAndPreservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sha1Target := strings.Repeat("1", object.SHA1.HexSize())
	sha256Target := strings.Repeat("2", object.SHA256.HexSize())

	// 1. SHA-1 tag with gpgsig header signature (no trailing armor), extra ordinary headers,
	// non-interleaved gpgsig-custom header, and multi-line/no-LF/empty message bodies.
	for _, body := range []string{
		"Annotated release\nLine two\n",
		"Message without trailing LF",
		"",
	} {
		unsignedPrefix := "object " + sha1Target + "\n" +
			"type commit\n" +
			"tag v1.0.0\n" +
			"tagger Alice <alice@example.com> 1700000000 +0000\n" +
			"gpgsig-custom retained-meta\n" +
			"x-extra kept-value\n"
		wantPayload := []byte(unsignedPrefix + "\n" + body)
		rawTag := []byte(unsignedPrefix + signature.FoldHeader("gpgsig", testPGPArmor) + "\n" + body)
		origCopy := bytes.Clone(rawTag)

		split, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, rawTag)
		if err != nil {
			t.Fatalf("SplitBytes(SHA1 header-signed tag, body=%q): %v", body, err)
		}
		if !split.Signed || split.Format != object.SHA1 || split.Kind != object.KindTag || split.SigFormat != signature.OpenPGP {
			t.Fatalf("unexpected split metadata (body=%q): %+v", body, split)
		}
		if !bytes.Equal(split.Payload, wantPayload) {
			t.Fatalf("Payload mismatch (body=%q):\ngot:  %q\nwant: %q", body, split.Payload, wantPayload)
		}
		if string(split.Signature) != testPGPArmor {
			t.Fatalf("Signature mismatch (body=%q): got %q, want %q", body, split.Signature, testPGPArmor)
		}
		assertHeaderSignaturesEqual(t, split.HeaderSignatures, []signature.HeaderSignature{
			{Header: "gpgsig", Signature: []byte(testPGPArmor)},
		})

		// Verify slice non-aliasing across input buffer, Payload, Signature, and HeaderSignatures.
		split.Payload[0] ^= 0xff
		split.Signature[0] ^= 0xff
		if !bytes.Equal(rawTag, origCopy) {
			t.Fatalf("mutating Split slices mutated caller input")
		}
		if string(split.HeaderSignatures[0].Signature) != testPGPArmor {
			t.Fatalf("mutating Split.Signature mutated Split.HeaderSignatures")
		}

		// Verify SplitObject over lazy tag capability.
		tagID, err := object.ComputeID(ctx, object.SHA1, object.KindTag, object.NewBytesContent(rawTag))
		if err != nil {
			t.Fatalf("ComputeID: %v", err)
		}
		lazyTag, err := object.NewLazyObject(tagID, object.KindTag, object.NewBytesContent(rawTag), nil)
		if err != nil {
			t.Fatalf("NewLazyObject: %v", err)
		}
		objSplit, err := signature.SplitObject(ctx, lazyTag)
		if err != nil {
			t.Fatalf("SplitObject(lazyTag): %v", err)
		}
		if !objSplit.Signed || !bytes.Equal(objSplit.Payload, wantPayload) || string(objSplit.Signature) != testPGPArmor {
			t.Fatalf("SplitObject(lazyTag) mismatch: %+v", objSplit)
		}
	}

	// 2. SHA-256 tag with gpgsig-sha256 header signature (and mergetag round-trip).
	unsigned256Prefix := "object " + sha256Target + "\n" +
		"type commit\n" +
		"tag v2.0.0\n" +
		"tagger Alice <alice@example.com> 1700000000 +0000\n"
	wantPayload256 := []byte(unsigned256Prefix + "\nRelease v2.0.0\n")
	rawTag256 := []byte(unsigned256Prefix + signature.FoldHeader("gpgsig-sha256", testSSHSig) + "\nRelease v2.0.0\n")

	split256, err := signature.SplitBytes(ctx, object.SHA256, object.KindTag, rawTag256)
	if err != nil {
		t.Fatalf("SplitBytes(SHA256 header-signed tag): %v", err)
	}
	if !split256.Signed || split256.Format != object.SHA256 || split256.SigFormat != signature.SSH {
		t.Fatalf("unexpected split256: %+v", split256)
	}
	if !bytes.Equal(split256.Payload, wantPayload256) || string(split256.Signature) != testSSHSig {
		t.Fatalf("split256 payload/signature mismatch: %+v", split256)
	}
	assertHeaderSignaturesEqual(t, split256.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig-sha256", Signature: []byte(testSSHSig)},
	})

	mt256, err := signature.SplitMergeTag(ctx, object.SHA256, object.Header{
		Name:  "mergetag",
		Value: strings.TrimSuffix(string(rawTag256), "\n"),
	})
	if err != nil {
		t.Fatalf("SplitMergeTag(SHA256 header-signed): %v", err)
	}
	if !mt256.Signed || !bytes.Equal(mt256.Payload, wantPayload256) || string(mt256.Signature) != testSSHSig {
		t.Fatalf("mt256 mismatch: %+v", mt256)
	}
	assertHeaderSignaturesEqual(t, mt256.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig-sha256", Signature: []byte(testSSHSig)},
	})

	// Regression: SplitMergeTag on header-signed mergetags with empty body ("") or blank-line-terminated body ("Release\n\n").
	for _, msgBody := range []string{"", "Release v2.0.0\n\n"} {
		wantEdgePayload := []byte(unsigned256Prefix + "\n" + msgBody)
		rawEdgeTag := []byte(unsigned256Prefix + signature.FoldHeader("gpgsig-sha256", testSSHSig) + "\n" + msgBody)
		// Verify round-trip through real commit header folding & InspectHeaders unfolding.
		foldedCommit := []byte("tree " + sha256Target + "\nauthor Alice <alice@example.com> 1700000000 +0000\ncommitter Alice <alice@example.com> 1700000000 +0000\n" +
			object.FormatHeader("mergetag", strings.TrimSuffix(string(rawEdgeTag), "\n")) + "\nmerge msg\n")
		hdrs, _, _, err := object.InspectHeaders(foldedCommit)
		if err != nil {
			t.Fatalf("InspectHeaders(msg=%q): %v", msgBody, err)
		}
		var unfoldedMT object.Header
		for _, h := range hdrs {
			if h.Name == "mergetag" {
				unfoldedMT = object.Header{Name: h.Name, Value: h.Value}
			}
		}
		edgeSplit, err := signature.SplitMergeTag(ctx, object.SHA256, unfoldedMT)
		if err != nil {
			t.Fatalf("SplitMergeTag(msg=%q): %v", msgBody, err)
		}
		if !edgeSplit.Signed || !bytes.Equal(edgeSplit.Payload, wantEdgePayload) || string(edgeSplit.Signature) != testSSHSig {
			t.Fatalf("SplitMergeTag(msg=%q) payload=%q, want %q", msgBody, edgeSplit.Payload, wantEdgePayload)
		}
	}

	// 3. Tag with ONLY opposite-format header signature splits as unsigned while preserving HeaderSignatures.
	sha256WithSHA1Hdr := []byte(unsigned256Prefix + signature.FoldHeader("gpgsig", testPGPArmor) + "\nRelease v2.0.0\n")
	opp256, err := signature.SplitBytes(ctx, object.SHA256, object.KindTag, sha256WithSHA1Hdr)
	if err != nil {
		t.Fatalf("SplitBytes(SHA256 tag with gpgsig): %v", err)
	}
	if opp256.Signed || opp256.SigFormat != nil || opp256.Payload != nil || opp256.Signature != nil {
		t.Fatalf("expected unsigned split for SHA256 tag with only gpgsig, got %+v", opp256)
	}
	assertHeaderSignaturesEqual(t, opp256.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig", Signature: []byte(testPGPArmor)},
	})

	oppMT, err := signature.SplitMergeTag(ctx, object.SHA256, object.Header{
		Name:  "mergetag",
		Value: strings.TrimSuffix(string(sha256WithSHA1Hdr), "\n"),
	})
	if err != nil || oppMT.Signed {
		t.Fatalf("SplitMergeTag(SHA256 with gpgsig) = (%+v, %v), want Signed=false", oppMT, err)
	}
	assertHeaderSignaturesEqual(t, oppMT.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig", Signature: []byte(testPGPArmor)},
	})

	sha1Prefix := "object " + sha1Target + "\ntype commit\ntag v1.0.0\ntagger Alice <alice@example.com> 1700000000 +0000\n"
	sha1WithSHA256Hdr := []byte(sha1Prefix + signature.FoldHeader("gpgsig-sha256", testX509Sig) + "\nRelease v1.0.0\n")
	opp1, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, sha1WithSHA256Hdr)
	if err != nil {
		t.Fatalf("SplitBytes(SHA1 tag with gpgsig-sha256): %v", err)
	}
	if opp1.Signed || opp1.SigFormat != nil || opp1.Payload != nil || opp1.Signature != nil {
		t.Fatalf("expected unsigned split for SHA1 tag with only gpgsig-sha256, got %+v", opp1)
	}
	assertHeaderSignaturesEqual(t, opp1.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig-sha256", Signature: []byte(testX509Sig)},
	})

	// 4. Dual-signed tags: trailing armor takes precedence over header signatures, both header orders preserved.
	wantDualSHA1Payload := []byte(sha1Prefix + "x-sep 1\n\nRelease v1.0.0\n")
	dualHeaderOnly := []byte(sha1Prefix +
		signature.FoldHeader("gpgsig-sha256", testX509Sig) +
		"x-sep 1\n" +
		signature.FoldHeader("gpgsig", testPGPArmor) +
		"\nRelease v1.0.0\n")
	dualHdrSplit, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, dualHeaderOnly)
	if err != nil {
		t.Fatalf("SplitBytes(dualHeaderOnly): %v", err)
	}
	if !dualHdrSplit.Signed || dualHdrSplit.SigFormat != signature.OpenPGP || !bytes.Equal(dualHdrSplit.Payload, wantDualSHA1Payload) || string(dualHdrSplit.Signature) != testPGPArmor {
		t.Fatalf("dualHdrSplit mismatch: %+v", dualHdrSplit)
	}
	assertHeaderSignaturesEqual(t, dualHdrSplit.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig-sha256", Signature: []byte(testX509Sig)},
		{Header: "gpgsig", Signature: []byte(testPGPArmor)},
	})

	dualWithTrailing := append(bytes.Clone(dualHeaderOnly), []byte(testSSHSig)...)
	dualTrailSplit, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, dualWithTrailing)
	if err != nil {
		t.Fatalf("SplitBytes(dualWithTrailing): %v", err)
	}
	if !dualTrailSplit.Signed || dualTrailSplit.SigFormat != signature.SSH || !bytes.Equal(dualTrailSplit.Payload, wantDualSHA1Payload) || string(dualTrailSplit.Signature) != testSSHSig {
		t.Fatalf("dualTrailSplit mismatch: %+v", dualTrailSplit)
	}
	assertHeaderSignaturesEqual(t, dualTrailSplit.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig-sha256", Signature: []byte(testX509Sig)},
		{Header: "gpgsig", Signature: []byte(testPGPArmor)},
	})

	// 5. Ambiguous tag header arrangements and invalid selected header armor WITHOUT trailing body armor.
	ambiguousHeaderTags := []struct {
		name   string
		format object.Format
		raw    string
	}{
		{
			name:   "interleaved_gpgsig_foo_after_gpgsig",
			format: object.SHA1,
			raw:    sha1Prefix + signature.FoldHeader("gpgsig", testPGPArmor) + "gpgsig-foo bar\n\nmsg\n",
		},
		{
			name:   "interleaved_gpgsig_foo_on_otherwise_unsigned_tag",
			format: object.SHA256,
			raw:    unsigned256Prefix + "gpgsig a\ngpgsig-foo bar\n\nmsg\n",
		},
		{
			name:   "consecutive_std_headers_without_trailing_armor",
			format: object.SHA1,
			raw:    sha1Prefix + signature.FoldHeader("gpgsig", testPGPArmor) + signature.FoldHeader("gpgsig-sha256", testSSHSig) + "\nmsg\n",
		},
		{
			name:   "duplicate_gpgsig_separated_by_extra_header",
			format: object.SHA1,
			raw:    sha1Prefix + signature.FoldHeader("gpgsig", testPGPArmor) + "x-other 1\n" + signature.FoldHeader("gpgsig", testPGPArmor) + "\nmsg\n",
		},
		{
			name:   "duplicate_gpgsig_sha256_separated_by_extra_header",
			format: object.SHA256,
			raw:    unsigned256Prefix + signature.FoldHeader("gpgsig-sha256", testSSHSig) + "x-other 1\n" + signature.FoldHeader("gpgsig-sha256", testSSHSig) + "\nmsg\n",
		},
		{
			name:   "selected_header_unknown_marker",
			format: object.SHA1,
			raw:    sha1Prefix + "gpgsig not-an-armor-block\n\nmsg\n",
		},
		{
			name:   "selected_header_unclosed_armor",
			format: object.SHA1,
			raw:    sha1Prefix + "gpgsig -----BEGIN PGP SIGNATURE-----\n unclosed-line\n\nmsg\n",
		},
		{
			name:   "selected_header_nested_open_marker",
			format: object.SHA1,
			raw:    sha1Prefix + "gpgsig -----BEGIN PGP SIGNATURE-----\n -----BEGIN PGP SIGNATURE-----\n -----END PGP SIGNATURE-----\n\nmsg\n",
		},
		{
			name:   "selected_header_content_outside_armor",
			format: object.SHA1,
			raw:    sha1Prefix + signature.FoldHeader("gpgsig", testPGPArmor+"interleaved-junk\n") + "\nmsg\n",
		},
		{
			name:   "selected_header_conflicting_concatenated_formats",
			format: object.SHA256,
			raw:    unsigned256Prefix + signature.FoldHeader("gpgsig-sha256", testPGPArmor+testSSHSig) + "\nmsg\n",
		},
	}
	for _, tc := range ambiguousHeaderTags {
		var ambig *signature.AmbiguousError
		got, err := signature.SplitBytes(ctx, tc.format, object.KindTag, []byte(tc.raw))
		if !errors.Is(err, signature.ErrAmbiguous) || !errors.As(err, &ambig) || len(ambig.Offsets) == 0 {
			t.Fatalf("%s: SplitBytes = (%+v, %v), want *AmbiguousError with offsets", tc.name, got, err)
		}
		if got.Signed || got.HeaderSignatures != nil {
			t.Fatalf("%s: error split leaked fields: %+v", tc.name, got)
		}
	}

	// Malformed tag framing precedes ambiguous header errors (REQ-signature-error-order).
	malformedTag := "object " + sha1Target + "\ntype commit\ntag v1\ngpgsig a\ngpgsig b\n"
	if _, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, []byte(malformedTag)); !errors.Is(err, object.ErrMalformedObject) {
		t.Fatalf("malformed tag without separator err = %v, want ErrMalformedObject", err)
	}

	// Trailing body armor lacking closing marker fails as ErrAmbiguous.
	unclosedTrailingTag := sha1Prefix + "\nmsg\n-----BEGIN PGP SIGNATURE-----\nunclosed\n"
	if _, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, []byte(unclosedTrailingTag)); !errors.Is(err, signature.ErrAmbiguous) {
		t.Fatalf("unclosed trailing tag armor err = %v, want ErrAmbiguous", err)
	}

	// HeaderSeparatorOffset locates the blank separator line or reports absence/malformed framing.
	if sep, ok, err := signature.HeaderSeparatorOffset([]byte("tree abc\n\nbody\n")); err != nil || !ok || sep != 9 {
		t.Fatalf("HeaderSeparatorOffset(valid) = (%d, %v, %v), want (9, true, nil)", sep, ok, err)
	}
	if sep, ok, err := signature.HeaderSeparatorOffset([]byte("tree abc\n")); err != nil || ok || sep != 0 {
		t.Fatalf("HeaderSeparatorOffset(no sep) = (%d, %v, %v), want (0, false, nil)", sep, ok, err)
	}
	if _, ok, err := signature.HeaderSeparatorOffset([]byte("orphan-line-without-space\n\n")); !errors.Is(err, object.ErrMalformedObject) || ok {
		t.Fatalf("HeaderSeparatorOffset(malformed) = (%v, %v), want ErrMalformedObject", ok, err)
	}
}

func TestCommitHeaderSignaturesPreservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	unsignedSHA1 := buildTestCommit(t, object.SHA1, "Commit body\n")
	rawSHA1 := readAllObjectBytes(t, ctx, unsignedSHA1)
	sepIdx := bytes.Index(rawSHA1, []byte("\n\n"))

	dualRaw := append([]byte{}, rawSHA1[:sepIdx+1]...)
	dualRaw = append(dualRaw, []byte(signature.FoldHeader("gpgsig-sha256", testSSHSig))...)
	dualRaw = append(dualRaw, []byte(signature.FoldHeader("gpgsig", testPGPArmor))...)
	dualRaw = append(dualRaw, rawSHA1[sepIdx+1:]...)

	split, err := signature.SplitBytes(ctx, object.SHA1, object.KindCommit, dualRaw)
	if err != nil {
		t.Fatalf("SplitBytes(dual commit): %v", err)
	}
	if !split.Signed || split.SigFormat != signature.OpenPGP || !bytes.Equal(split.Payload, rawSHA1) || string(split.Signature) != testPGPArmor {
		t.Fatalf("dual commit split mismatch: %+v", split)
	}
	assertHeaderSignaturesEqual(t, split.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig-sha256", Signature: []byte(testSSHSig)},
		{Header: "gpgsig", Signature: []byte(testPGPArmor)},
	})

	oppRaw := append([]byte{}, rawSHA1[:sepIdx+1]...)
	oppRaw = append(oppRaw, []byte(signature.FoldHeader("gpgsig-sha256", testX509Sig))...)
	oppRaw = append(oppRaw, rawSHA1[sepIdx+1:]...)

	oppSplit, err := signature.SplitBytes(ctx, object.SHA1, object.KindCommit, oppRaw)
	if err != nil {
		t.Fatalf("SplitBytes(opposite-header commit): %v", err)
	}
	if oppSplit.Signed || oppSplit.Payload != nil || oppSplit.Signature != nil {
		t.Fatalf("expected unsigned commit split, got %+v", oppSplit)
	}
	assertHeaderSignaturesEqual(t, oppSplit.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig-sha256", Signature: []byte(testX509Sig)},
	})
}

func TestRapidHeaderAndTrailingSignatureSplitting(t *testing.T) {
	t.Parallel()

	customFmt := signature.MustNewArmorFormat("minisign",
		signature.ArmorBlock{OpenMarker: "-----BEGIN MINISIGN-----", CloseMarker: "-----END MINISIGN-----"},
	)
	allFormats := append(signature.DefaultFormats(), customFmt)

	drawArmor := func(rt *rapid.T, label string) (signature.Format, string) {
		sigFmt := rapid.SampledFrom(allFormats).Draw(rt, label+"Fmt")
		blocks := sigFmt.ArmorBlocks()
		block := blocks[rapid.IntRange(0, len(blocks)-1).Draw(rt, label+"Block")]
		lines := rapid.SliceOfN(rapid.StringMatching(`[A-Za-z0-9+/= :.-]{0,36}`), 1, 4).Draw(rt, label+"Lines")
		return sigFmt, block.OpenMarker + "\n" + strings.Join(lines, "\n") + "\n" + block.CloseMarker + "\n"
	}

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objFmt := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "objFmt")
		oppFmt := object.SHA256
		if objFmt == object.SHA256 {
			oppFmt = object.SHA1
		}

		ownSigFmt, ownArmor := drawArmor(rt, "own")
		_, oppArmor := drawArmor(rt, "opp")

		msgLines := rapid.SliceOfN(rapid.StringMatching(`[A-Za-z0-9 _,.:;-]{1,24}`), 0, 3).Draw(rt, "msgLines")
		trailingLF := rapid.Bool().Draw(rt, "trailingLF")
		msg := strings.Join(msgLines, "\n")
		if trailingLF && msg != "" {
			msg += "\n"
		}

		targetHex := strings.Repeat("a", objFmt.HexSize())
		xHeader := "x-meta " + rapid.StringMatching(`[a-z0-9-]{1,12}`).Draw(rt, "xVal") + "\n"
		baseHeaders := "object " + targetHex + "\ntype commit\ntag v1.2.3\ntagger A <a@b.c> 1700000000 +0000\n" + xHeader
		unsignedTagBytes := []byte(baseHeaders + "\n" + msg)

		// Case 1: Header-signed tag for objFmt (with optional separated opposite-format header).
		includeOpp := rapid.Bool().Draw(rt, "includeOpp")
		oppFirst := rapid.Bool().Draw(rt, "oppFirst")
		var hdrBlock string
		var wantHdrSigs []signature.HeaderSignature
		if includeOpp && oppFirst {
			hdrBlock = signature.FoldHeader(signature.HeaderName(oppFmt), oppArmor) +
				"x-sep 1\n" +
				signature.FoldHeader(signature.HeaderName(objFmt), ownArmor)
			wantHdrSigs = []signature.HeaderSignature{
				{Header: signature.HeaderName(oppFmt), Signature: []byte(oppArmor)},
				{Header: signature.HeaderName(objFmt), Signature: []byte(ownArmor)},
			}
		} else if includeOpp {
			hdrBlock = signature.FoldHeader(signature.HeaderName(objFmt), ownArmor) +
				"x-sep 1\n" +
				signature.FoldHeader(signature.HeaderName(oppFmt), oppArmor)
			wantHdrSigs = []signature.HeaderSignature{
				{Header: signature.HeaderName(objFmt), Signature: []byte(ownArmor)},
				{Header: signature.HeaderName(oppFmt), Signature: []byte(oppArmor)},
			}
		} else {
			hdrBlock = signature.FoldHeader(signature.HeaderName(objFmt), ownArmor)
			wantHdrSigs = []signature.HeaderSignature{
				{Header: signature.HeaderName(objFmt), Signature: []byte(ownArmor)},
			}
		}
		wantUnsignedWithSep := unsignedTagBytes
		if includeOpp {
			wantUnsignedWithSep = []byte(baseHeaders + "x-sep 1\n\n" + msg)
		}

		hdrSignedTag := []byte(baseHeaders + hdrBlock + "\n" + msg)
		split, err := signature.SplitBytes(ctx, objFmt, object.KindTag, hdrSignedTag, allFormats...)
		if err != nil {
			rt.Fatalf("SplitBytes(hdrSignedTag): %v", err)
		}
		if !split.Signed || split.SigFormat.Name() != ownSigFmt.Name() {
			rt.Fatalf("split metadata = %+v, want %s", split, ownSigFmt.Name())
		}
		if !bytes.Equal(split.Payload, wantUnsignedWithSep) {
			rt.Fatalf("split.Payload = %q, want %q", split.Payload, wantUnsignedWithSep)
		}
		if string(split.Signature) != ownArmor {
			rt.Fatalf("split.Signature = %q, want %q", split.Signature, ownArmor)
		}
		assertHeaderSignaturesEqual(t, split.HeaderSignatures, wantHdrSigs)

		verdict, err := signature.VerifySplit(ctx, split, signature.VerifierFunc(func(_ context.Context, p, s []byte, f signature.Format) (signature.VerifierOutput, error) {
			return signature.VerifierOutput{
				Valid: bytes.Equal(p, wantUnsignedWithSep) && string(s) == ownArmor && f.Name() == ownSigFmt.Name(),
			}, nil
		}))
		if err != nil || !verdict.Signed || !verdict.Valid {
			rt.Fatalf("VerifySplit(hdrSignedTag) = (%+v, %v)", verdict, err)
		}

		// Case 2: Opposite-format header-only tag splits as unsigned while preserving HeaderSignatures.
		oppOnlyTag := []byte(baseHeaders + signature.FoldHeader(signature.HeaderName(oppFmt), oppArmor) + "\n" + msg)
		oppSplit, err := signature.SplitBytes(ctx, objFmt, object.KindTag, oppOnlyTag, allFormats...)
		if err != nil {
			rt.Fatalf("SplitBytes(oppOnlyTag): %v", err)
		}
		if oppSplit.Signed || oppSplit.Payload != nil || oppSplit.Signature != nil {
			rt.Fatalf("oppOnlyTag expected unsigned, got %+v", oppSplit)
		}
		assertHeaderSignaturesEqual(t, oppSplit.HeaderSignatures, []signature.HeaderSignature{
			{Header: signature.HeaderName(oppFmt), Signature: []byte(oppArmor)},
		})

		// Case 3: Dual-signed tag (partner header + trailing armor when msg ends with LF or is empty).
		if msg == "" || strings.HasSuffix(msg, "\n") {
			trailFmt, trailArmor := drawArmor(rt, "trail")
			dualTag := []byte(baseHeaders + signature.FoldHeader(signature.HeaderName(oppFmt), oppArmor) + "\n" + msg + trailArmor)
			dualSplit, err := signature.SplitBytes(ctx, objFmt, object.KindTag, dualTag, allFormats...)
			if err != nil {
				rt.Fatalf("SplitBytes(dualTag): %v", err)
			}
			if !dualSplit.Signed || dualSplit.SigFormat.Name() != trailFmt.Name() || !bytes.Equal(dualSplit.Payload, unsignedTagBytes) || string(dualSplit.Signature) != trailArmor {
				rt.Fatalf("dualSplit mismatch: %+v", dualSplit)
			}
			assertHeaderSignaturesEqual(t, dualSplit.HeaderSignatures, []signature.HeaderSignature{
				{Header: signature.HeaderName(oppFmt), Signature: []byte(oppArmor)},
			})
		}
	})
}
