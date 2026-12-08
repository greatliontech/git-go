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
)

func TestSignatureCancellationAndEdgeCases(t *testing.T) {
	t.Parallel()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	commit := buildTestCommit(t, object.SHA1, "cancel test\n")
	if _, err := signature.SplitObject(canceledCtx, commit); !errors.Is(err, context.Canceled) {
		t.Fatalf("SplitObject canceled err = %v, want context.Canceled", err)
	}
	if _, err := signature.SignCommit(canceledCtx, commit, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return []byte(testPGPArmor), nil
	})); !errors.Is(err, context.Canceled) {
		t.Fatalf("SignCommit canceled err = %v, want context.Canceled", err)
	}
	if _, err := signature.Verify(canceledCtx, commit, signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{}, nil
	})); !errors.Is(err, context.Canceled) {
		t.Fatalf("Verify canceled err = %v, want context.Canceled", err)
	}

	ctx := context.Background()
	for sf, want := range map[signature.BuiltInFormat]string{
		signature.OpenPGP:          "openpgp",
		signature.X509:             "x509",
		signature.SSH:              "ssh",
		signature.BuiltInFormat(0): "",
	} {
		if got := sf.Name(); got != want || sf.String() != want {
			t.Fatalf("BuiltInFormat(%d).Name()/String() = %q/%q, want %q", sf, got, sf.String(), want)
		}
	}
	if signature.BuiltInFormat(0).ArmorBlocks() != nil {
		t.Fatalf("BuiltInFormat(0).ArmorBlocks() = %v, want nil", signature.BuiltInFormat(0).ArmorBlocks())
	}

	tagHeaderPrefix := "object 1111111111111111111111111111111111111111\ntype commit\ntag v1\n"
	for _, rawTag := range []string{
		tagHeaderPrefix + "gpgsig a\ngpgsig-sha256 b\n\nmsg\n" + testPGPArmor,
		tagHeaderPrefix + "gpgsig a\nextra 1\ngpgsig b\nextra 2\ngpgsig c\n\nmsg\n" + testPGPArmor,
		tagHeaderPrefix + "gpgsig a\ngpgsig-custom b\n\nmsg\n" + testPGPArmor,
		tagHeaderPrefix + "\n" + "-----BEGIN PGP SIGNATURE-----\nunclosed\n" + testPGPArmor,
	} {
		if _, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, []byte(rawTag)); !errors.Is(err, signature.ErrAmbiguous) {
			t.Fatalf("SplitBytes tag ambiguity (%q) = %v, want ErrAmbiguous", rawTag, err)
		}
	}

	ident := sampleIdentity()
	tag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("release\n"),
	})
	if err != nil {
		t.Fatalf("NewTag: %v", err)
	}
	if v, err := signature.Verify(ctx, tag, signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{Valid: true}, nil
	})); err != nil || v.Signed {
		t.Fatalf("Verify(unsigned tag) = (%+v, %v)", v, err)
	}
	if _, err := signature.VerifySplit(ctx, signature.Split{Format: object.Format(99)}, signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{}, nil
	})); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("VerifySplit(invalid format) = %v, want ErrInvalidID", err)
	}
	if _, err := signature.SplitBytes(ctx, object.Format(99), object.KindCommit, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("SplitBytes invalid format = %v, want ErrInvalidID", err)
	}
	validSignedTagValue := tagHeaderPrefix + "\nrelease\n" + testPGPArmor
	if _, err := signature.SplitMergeTag(ctx, object.SHA1, object.Header{Name: "other", Value: validSignedTagValue}); !errors.Is(err, object.ErrMalformedObject) {
		t.Fatalf("SplitMergeTag non-mergetag = %v, want ErrMalformedObject", err)
	}
	noLFTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commit,
		Name:    "v-nolf",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("no trailing newline"),
	})
	if err != nil {
		t.Fatalf("NewTag noLFTag: %v", err)
	}
	var invObjErr *object.InvalidObjectError
	if _, err := signature.SignTag(ctx, noLFTag, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return []byte(testPGPArmor), nil
	})); !errors.As(err, &invObjErr) || invObjErr.Check != "signatureBoundary" || invObjErr.Field != "message" || invObjErr.Offset == 0 {
		t.Fatalf("SignTag(noLFTag) = (%+v, %v), want signatureBoundary with non-zero offset", invObjErr, err)
	}
	twoStdHdrsTag := "object 1111111111111111111111111111111111111111\ntype commit\ntag v1\ntagger Alice <alice@example.com> 1700000000 +0000\ngpgsig a\nx-other 1\ngpgsig-sha256 b\n\nmsg\n" + testPGPArmor
	if split, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, []byte(twoStdHdrsTag)); err != nil || !split.Signed {
		t.Fatalf("SplitBytes(twoStdHdrsTag) = (%+v, %v), want Signed=true", split, err)
	} else {
		assertHeaderSignaturesEqual(t, split.HeaderSignatures, []signature.HeaderSignature{
			{Header: "gpgsig", Signature: []byte("a\n")},
			{Header: "gpgsig-sha256", Signature: []byte("b\n")},
		})
	}
	threeStdHdrsTag := "object 1111111111111111111111111111111111111111\ntype commit\ntag v1\ntagger Alice <alice@example.com> 1700000000 +0000\ngpgsig a\nx-other 1\ngpgsig-sha256 b\nx-other 2\ngpgsig c\n\nmsg\n" + testPGPArmor
	var ambigErr *signature.AmbiguousError
	if _, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, []byte(threeStdHdrsTag)); !errors.As(err, &ambigErr) || len(ambigErr.Offsets) != 2 {
		t.Fatalf("SplitBytes(threeStdHdrsTag) = (%+v, %v), want AmbiguousError with 2 offsets", ambigErr, err)
	}
	consecutiveStdHdrsTag := "object 1111111111111111111111111111111111111111\ntype commit\ntag v1\ntagger Alice <alice@example.com> 1700000000 +0000\ngpgsig a\ngpgsig-sha256 b\n\nmsg\n" + testPGPArmor
	if _, err := signature.SplitBytes(ctx, object.SHA1, object.KindTag, []byte(consecutiveStdHdrsTag)); !errors.Is(err, signature.ErrAmbiguous) {
		t.Fatalf("SplitBytes(consecutiveStdHdrsTag) = %v, want ErrAmbiguous", err)
	}
	for _, fn := range []func(){
		func() { _, _ = signature.SplitObject(ctx, nil) },
		func() { _, _ = signature.VerifySplit(ctx, signature.Split{}, nil) },
		func() {
			_, _ = signature.Verify(ctx, nil, signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
				return signature.VerifierOutput{}, nil
			}))
		},
		func() {
			_, _ = signature.SignCommit(ctx, nil, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) { return nil, nil }))
		},
		func() { _, _ = signature.SignCommit(ctx, commit, nil) },
		func() {
			_, _ = signature.SignTag(ctx, nil, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) { return nil, nil }))
		},
		func() { _, _ = signature.SignTag(ctx, tag, nil) },
		func() { _, _ = signature.DetectFormat([]byte("x"), nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic on nil argument")
				}
			}()
			fn()
		}()
	}
}

func TestVerifyTagHeaderSignatures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name     string
		format   object.Format
		oppFmt   object.Format
		armor    string
		wantName string
	}{
		{name: "sha1_gpgsig", format: object.SHA1, oppFmt: object.SHA256, armor: testSSHSig, wantName: "ssh"},
		{name: "sha256_gpgsig_sha256", format: object.SHA256, oppFmt: object.SHA1, armor: testX509Sig, wantName: "x509"},
	} {
		targetHex := strings.Repeat("3", tc.format.HexSize())
		base := "object " + targetHex + "\ntype commit\ntag v1.0\ntagger Alice <alice@example.com> 1700000000 +0000\n"
		wantPayload := []byte(base + "\nHeader-signed tag body\n")
		raw := []byte(base + signature.FoldHeader(signature.HeaderName(tc.format), tc.armor) + "\nHeader-signed tag body\n")

		tagID, err := object.ComputeID(ctx, tc.format, object.KindTag, object.NewBytesContent(raw))
		if err != nil {
			t.Fatalf("%s: ComputeID: %v", tc.name, err)
		}
		tagObj, err := object.NewLazyObject(tagID, object.KindTag, object.NewBytesContent(raw), nil)
		if err != nil {
			t.Fatalf("%s: NewLazyObject: %v", tc.name, err)
		}

		mux := signature.MuxVerifier(map[string]signature.Verifier{
			tc.wantName: signature.VerifierFunc(func(_ context.Context, p, s []byte, f signature.Format) (signature.VerifierOutput, error) {
				return signature.VerifierOutput{
					Valid:       bytes.Equal(p, wantPayload) && string(s) == tc.armor && f.Name() == tc.wantName,
					Signer:      "Alice",
					Fingerprint: "FP-1",
				}, nil
			}),
		})

		verdict, err := signature.Verify(ctx, tagObj, mux)
		if err != nil || !verdict.Signed || !verdict.Valid || verdict.SigFormat.Name() != tc.wantName || verdict.Signer != "Alice" {
			t.Fatalf("%s: Verify = (%+v, %v)", tc.name, verdict, err)
		}

		// Opposite-format header-only tag reports Signed=false without invoking Verifier.
		oppRaw := []byte(base + signature.FoldHeader(signature.HeaderName(tc.oppFmt), tc.armor) + "\nHeader-signed tag body\n")
		oppID, err := object.ComputeID(ctx, tc.format, object.KindTag, object.NewBytesContent(oppRaw))
		if err != nil {
			t.Fatalf("%s: ComputeID(opp): %v", tc.name, err)
		}
		oppObj, err := object.NewLazyObject(oppID, object.KindTag, object.NewBytesContent(oppRaw), nil)
		if err != nil {
			t.Fatalf("%s: NewLazyObject(opp): %v", tc.name, err)
		}
		oppVerdict, err := signature.Verify(ctx, oppObj, signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
			t.Fatalf("%s: verifier should not be invoked for opposite-format-only tag", tc.name)
			return signature.VerifierOutput{}, nil
		}))
		if err != nil || oppVerdict.Signed {
			t.Fatalf("%s: Verify(oppObj) = (%+v, %v), want Signed=false", tc.name, oppVerdict, err)
		}

		// MuxVerifier with an unregistered format surfaces ErrUnsupportedFormat directly via errors.Is without FunctionFailureError wrapping, while registered verifier errors still wrap in FunctionFailureError.
		emptyMux := signature.MuxVerifier(nil)
		_, muxErr := signature.Verify(ctx, tagObj, emptyMux)
		var ffErr *signature.FunctionFailureError
		if !errors.Is(muxErr, signature.ErrUnsupportedFormat) || errors.As(muxErr, &ffErr) {
			t.Fatalf("%s: Verify(emptyMux) = %v, want direct ErrUnsupportedFormat", tc.name, muxErr)
		}
		nestedMux := signature.MuxVerifier(map[string]signature.Verifier{
			tc.wantName: emptyMux,
		})
		_, nestedMuxErr := signature.Verify(ctx, tagObj, nestedMux)
		if !errors.Is(nestedMuxErr, signature.ErrUnsupportedFormat) || errors.As(nestedMuxErr, &ffErr) {
			t.Fatalf("%s: Verify(nestedMux) = %v, want direct ErrUnsupportedFormat", tc.name, nestedMuxErr)
		}
		boomMux := signature.MuxVerifier(map[string]signature.Verifier{
			tc.wantName: signature.VerifierFunc(func(context.Context, []byte, []byte, signature.Format) (signature.VerifierOutput, error) {
				return signature.VerifierOutput{}, errors.New("backend failure")
			}),
		})
		if _, bErr := signature.Verify(ctx, tagObj, boomMux); !errors.Is(bErr, signature.ErrFunctionFailed) {
			t.Fatalf("%s: Verify(boomMux) = %v, want ErrFunctionFailed", tc.name, bErr)
		}
	}
}
