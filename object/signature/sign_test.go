package signature_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"pgregory.net/rapid"
)

func TestCommitSignatureSplitSignVerifyAndHeaders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	unsignedSHA1 := buildTestCommit(t, object.SHA1, "Signed commit body\n")
	unsignedBytes := readAllObjectBytes(t, ctx, unsignedSHA1)

	signerFn := signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		if !bytes.Equal(payload, unsignedBytes) {
			t.Fatalf("SignCommit payload mismatch:\ngot:  %q\nwant: %q", payload, unsignedBytes)
		}
		return []byte(testPGPArmor), nil
	})
	signedSHA1, err := signature.SignCommit(ctx, unsignedSHA1, signerFn)
	if err != nil {
		t.Fatalf("SignCommit SHA1: %v", err)
	}
	afterUnsignedBytes := readAllObjectBytes(t, ctx, unsignedSHA1)
	if !bytes.Equal(afterUnsignedBytes, unsignedBytes) {
		t.Fatalf("SignCommit mutated input object")
	}
	if _, err := signedSHA1.Tree(ctx); err != nil {
		t.Fatalf("signedSHA1.Tree capability lost: %v", err)
	}

	splitSHA1, err := signature.SplitObject(ctx, signedSHA1)
	if err != nil {
		t.Fatalf("SplitObject signedSHA1: %v", err)
	}
	if !splitSHA1.Signed || splitSHA1.Kind != object.KindCommit || splitSHA1.Format != object.SHA1 || splitSHA1.SigFormat.Name() != signature.OpenPGP.Name() {
		t.Fatalf("unexpected splitSHA1: %+v", splitSHA1)
	}
	if !bytes.Equal(splitSHA1.Payload, unsignedBytes) {
		t.Fatalf("SplitObject payload did not reconstruct exact unsigned bytes")
	}
	if string(splitSHA1.Signature) != testPGPArmor {
		t.Fatalf("SplitObject signature = %q, want %q", splitSHA1.Signature, testPGPArmor)
	}
	assertHeaderSignaturesEqual(t, splitSHA1.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig", Signature: []byte(testPGPArmor)},
	})

	verifierFn := signature.VerifierFunc(func(_ context.Context, _, _ []byte, format signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{
			Valid:  format.Name() == signature.OpenPGP.Name(),
			Signer: "Alice",
		}, nil
	})
	verdict, err := signature.Verify(ctx, signedSHA1, verifierFn)
	if err != nil || !verdict.Signed || !verdict.Valid || verdict.Signer != "Alice" {
		t.Fatalf("Verify = (%+v, %v)", verdict, err)
	}

	// Signing an already-signed commit fails with existingSignature.
	_, err = signature.SignCommit(ctx, signedSHA1, signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte(testPGPArmor), nil
	}))
	if !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("SignCommit on already-signed commit err = %v, want ErrInvalidObject", err)
	}

	// SHA-256 commit with only gpgsig header splits as unsigned.
	unsignedSHA256 := buildTestCommit(t, object.SHA256, "SHA-256 body\n")
	rawUnsignedSHA256 := readAllObjectBytes(t, ctx, unsignedSHA256)
	sepIdx := bytes.Index(rawUnsignedSHA256, []byte("\n\n"))
	withInactiveRaw := append([]byte{}, rawUnsignedSHA256[:sepIdx+1]...)
	withInactiveRaw = append(withInactiveRaw, []byte("gpgsig -----BEGIN PGP SIGNATURE-----\n inactive\n -----END PGP SIGNATURE-----\n\n")...)
	withInactiveRaw = append(withInactiveRaw, rawUnsignedSHA256[sepIdx+2:]...)

	inactiveSplit, err := signature.SplitBytes(ctx, object.SHA256, object.KindCommit, withInactiveRaw)
	if err != nil {
		t.Fatalf("SplitBytes commitWithInactive: %v", err)
	}
	if inactiveSplit.Signed {
		t.Fatalf("expected SHA-256 commit with only gpgsig to be unsigned")
	}
	assertHeaderSignaturesEqual(t, inactiveSplit.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig", Signature: []byte("-----BEGIN PGP SIGNATURE-----\ninactive\n-----END PGP SIGNATURE-----\n")},
	})
	unsignedVerdict, err := signature.VerifySplit(ctx, inactiveSplit, signature.VerifierFunc(func(_ context.Context, _, _ []byte, _ signature.Format) (signature.VerifierOutput, error) {
		t.Fatalf("verifier should not be called on unsigned split")
		return signature.VerifierOutput{}, nil
	}))
	if err != nil || unsignedVerdict.Signed {
		t.Fatalf("VerifySplit unsigned = (%+v, %v)", unsignedVerdict, err)
	}

	repeatSameRaw := append([]byte{}, rawUnsignedSHA256[:sepIdx+1]...)
	repeatSameRaw = append(repeatSameRaw, []byte("gpgsig-sha256 "+strings.ReplaceAll(strings.TrimSuffix(testPGPArmor, "\n"), "\n", "\n ")+"\n")...)
	repeatSameRaw = append(repeatSameRaw, []byte("gpgsig-sha256 "+strings.ReplaceAll(strings.TrimSuffix(testPGPMsg, "\n"), "\n", "\n ")+"\n\n")...)
	repeatSameRaw = append(repeatSameRaw, rawUnsignedSHA256[sepIdx+2:]...)

	repeatSplit, err := signature.SplitBytes(ctx, object.SHA256, object.KindCommit, repeatSameRaw)
	if err != nil || !repeatSplit.Signed || repeatSplit.SigFormat.Name() != signature.OpenPGP.Name() {
		t.Fatalf("SplitBytes repeated OpenPGP: split=%+v err=%v", repeatSplit, err)
	}
	assertHeaderSignaturesEqual(t, repeatSplit.HeaderSignatures, []signature.HeaderSignature{
		{Header: "gpgsig-sha256", Signature: []byte(testPGPArmor)},
		{Header: "gpgsig-sha256", Signature: []byte(testPGPMsg)},
	})

	// Signing a tag that already carries a gpgsig* header fails with existingSignature before invoking Signer.
	ident := sampleIdentity()
	hdrSignedTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: unsignedSHA1,
		Name:   "v1.0-hdr",
		Tagger: opt.Of(ident),
		ExtraHeaders: []object.Header{
			{Name: "gpgsig", Value: strings.TrimSuffix(testPGPArmor, "\n")},
		},
		Message: object.NewStringContent("already header-signed\n"),
	})
	if err != nil {
		t.Fatalf("NewTag(hdrSignedTag): %v", err)
	}
	var existingErr *object.InvalidObjectError
	if _, err := signature.SignTag(ctx, hdrSignedTag, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		t.Fatalf("signer must not be called when tag already has gpgsig header")
		return nil, nil
	})); !errors.As(err, &existingErr) || existingErr.Check != "existingSignature" || existingErr.Field != "gpgsig" {
		t.Fatalf("SignTag(hdrSignedTag) = (%+v, %v), want InvalidObjectError(existingSignature)", existingErr, err)
	}

	mixedRaw := append([]byte{}, rawUnsignedSHA256[:sepIdx+1]...)
	mixedRaw = append(mixedRaw, []byte("gpgsig-sha256 "+strings.ReplaceAll(strings.TrimSuffix(testSSHSig, "\n"), "\n", "\n ")+"\n")...)
	mixedRaw = append(mixedRaw, []byte("gpgsig-sha256 "+strings.ReplaceAll(strings.TrimSuffix(testPGPArmor, "\n"), "\n", "\n ")+"\n\n")...)
	mixedRaw = append(mixedRaw, rawUnsignedSHA256[sepIdx+2:]...)

	if _, err := signature.SplitBytes(ctx, object.SHA256, object.KindCommit, mixedRaw); !errors.Is(err, signature.ErrAmbiguous) {
		t.Fatalf("SplitBytes mixed formats err = %v, want ErrAmbiguous", err)
	}
}

func TestSignStoreLoadedAndHybridObjectsPreserveCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ident := sampleIdentity()

	blob := mustTestBlob(t, object.SHA1, "stored blob payload\n")
	entry, err := object.NewEntry("stored.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	parent, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("parent commit\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit parent: %v", err)
	}
	child, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{parent},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("child commit\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit child: %v", err)
	}
	tag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  child,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("annotated tag\n"),
	})
	if err != nil {
		t.Fatalf("NewTag: %v", err)
	}

	store := &testObjectStore{objs: make(map[object.ID]object.Object)}
	for _, obj := range []object.Object{blob, tree, parent, child, tag} {
		raw := readAllObjectBytes(t, ctx, obj)
		lazy, lErr := object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(raw), store)
		if lErr != nil {
			t.Fatalf("NewLazyObject(%v): %v", obj.Kind(), lErr)
		}
		store.objs[obj.ID()] = lazy
	}

	pgpSigner := signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return []byte(testPGPArmor), nil
	})

	// 1. Sign a store-loaded lazy Commit and open/navigate its Tree and Parents.
	storeCommit := store.objs[child.ID()].(object.Commit)
	signedStoreCommit, err := signature.SignCommit(ctx, storeCommit, pgpSigner)
	if err != nil {
		t.Fatalf("SignCommit(storeCommit): %v", err)
	}
	signedTree, err := signedStoreCommit.Tree(ctx)
	if err != nil {
		t.Fatalf("signedStoreCommit.Tree: %v", err)
	}
	entries, err := signedTree.Entries(ctx)
	if err != nil || len(entries) != 1 || entries[0].Name() != "stored.txt" {
		t.Fatalf("signedTree.Entries = (%+v, %v)", entries, err)
	}
	leafObj, ok := entries[0].Object()
	if !ok {
		t.Fatal("expected leafObj on signedTree entry")
	}
	if got := string(readAllObjectBytes(t, ctx, leafObj)); got != "stored blob payload\n" {
		t.Fatalf("leafObj payload = %q", got)
	}
	signedParents, err := signedStoreCommit.Parents(ctx)
	if err != nil || len(signedParents) != 1 {
		t.Fatalf("signedStoreCommit.Parents = (%+v, %v)", signedParents, err)
	}
	if pAuthor, err := signedParents[0].Author(ctx); err != nil || pAuthor != ident {
		t.Fatalf("signedParents[0].Author = (%+v, %v)", pAuthor, err)
	}

	// 2. Sign a store-loaded lazy Tag and open/navigate its Target.
	storeTag := store.objs[tag.ID()].(object.Tag)
	signedStoreTag, err := signature.SignTag(ctx, storeTag, pgpSigner)
	if err != nil {
		t.Fatalf("SignTag(storeTag): %v", err)
	}
	tagTarget, err := signedStoreTag.Target(ctx)
	if err != nil {
		t.Fatalf("signedStoreTag.Target: %v", err)
	}
	if got := readAllObjectBytes(t, ctx, tagTarget); len(got) == 0 {
		t.Fatal("expected non-empty target payload from signedStoreTag.Target")
	}

	// 3. Sign an in-memory Commit whose Tree is store-bound.
	storeTree := store.objs[tree.ID()].(object.Tree)
	hybridCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      storeTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("hybrid commit\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit hybrid: %v", err)
	}
	signedHybrid, err := signature.SignCommit(ctx, hybridCommit, pgpSigner)
	if err != nil {
		t.Fatalf("SignCommit(hybridCommit): %v", err)
	}
	hybridTree, err := signedHybrid.Tree(ctx)
	if err != nil {
		t.Fatalf("signedHybrid.Tree: %v", err)
	}
	hybridEntries, err := hybridTree.Entries(ctx)
	if err != nil || len(hybridEntries) != 1 {
		t.Fatalf("hybridTree.Entries = (%+v, %v)", hybridEntries, err)
	}
	hybridLeaf, ok := hybridEntries[0].Object()
	if !ok {
		t.Fatal("expected hybridLeaf")
	}
	if got := string(readAllObjectBytes(t, ctx, hybridLeaf)); got != "stored blob payload\n" {
		t.Fatalf("hybridLeaf payload = %q", got)
	}

	// 4. Sign an in-memory Commit over a readerless lazy Tree and verify HasBoundLinks() remains false.
	rawTreeBytes := readAllObjectBytes(t, ctx, tree)
	readerlessTreeObj, err := object.NewLazyObject(tree.ID(), object.KindTree, object.NewBytesContent(rawTreeBytes), nil)
	if err != nil {
		t.Fatalf("NewLazyObject readerless tree: %v", err)
	}
	commitOverReaderless, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      readerlessTreeObj.(object.Tree),
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("readerless tree commit\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit readerless: %v", err)
	}
	signedOverReaderless, err := signature.SignCommit(ctx, commitOverReaderless, pgpSigner)
	if err != nil {
		t.Fatalf("SignCommit(commitOverReaderless): %v", err)
	}
	gotReaderlessTree, err := signedOverReaderless.Tree(ctx)
	if err != nil {
		t.Fatalf("signedOverReaderless.Tree: %v", err)
	}
	if object.HasBoundLinks(gotReaderlessTree) {
		t.Fatalf("expected readerless tree on signed commit to keep HasBoundLinks() == false")
	}
}

func TestRunnableSignatureExamples(t *testing.T) {
	ExampleSignCommit_openPGP()
	ExampleSignCommit_ssh()
	ExampleSignTag_x509()
}

func TestRapidSignatureBijectiveRoundTrip(t *testing.T) {
	t.Parallel()

	customSingle := signature.MustNewArmorFormat("slhdsa",
		signature.ArmorBlock{OpenMarker: "-----BEGIN SLH-DSA SIGNATURE-----", CloseMarker: "-----END SLH-DSA SIGNATURE-----"},
	)
	customMulti := signature.MustNewArmorFormat("hybrid-pq",
		signature.ArmorBlock{OpenMarker: "-----BEGIN HYBRID SIG A-----", CloseMarker: "-----END HYBRID SIG A-----"},
		signature.ArmorBlock{OpenMarker: "-----BEGIN HYBRID SIG B-----", CloseMarker: "-----END HYBRID SIG B-----"},
	)
	allFormats := append(signature.DefaultFormats(), customSingle, customMulti)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objFmt := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "objectFormat")
		sigFmt := rapid.SampledFrom(allFormats).Draw(rt, "sigFormat")
		blocks := sigFmt.ArmorBlocks()
		block := blocks[rapid.IntRange(0, len(blocks)-1).Draw(rt, "blockIdx")]

		bodyLines := rapid.SliceOfN(rapid.StringMatching(`[A-Za-z0-9+/= :.-]{0,40}`), 1, 5).Draw(rt, "sigBodyLines")
		armor := block.OpenMarker + "\n" + strings.Join(bodyLines, "\n") + "\n" + block.CloseMarker + "\n"

		msgLines := rapid.SliceOfN(rapid.StringMatching(`[A-Za-z0-9 _,.:;-]{1,32}`), 1, 4).Draw(rt, "msgLines")
		msg := strings.Join(msgLines, "\n") + "\n"

		extraCount := rapid.IntRange(0, 2).Draw(rt, "extraCount")
		var extra []object.Header
		for range extraCount {
			hName := rapid.StringMatching(`x-[a-z]{2,8}`).Draw(rt, "extraName")
			hVal := rapid.StringMatching(`[A-Za-z0-9_-]{1,20}(\n[A-Za-z0-9_-]{1,20})?`).Draw(rt, "extraVal")
			extra = append(extra, object.Header{Name: hName, Value: hVal})
		}

		blob := mustTestBlob(t, objFmt, "blob:"+msg)
		entry, err := object.NewEntry("data.txt", object.ModeRegular, blob)
		if err != nil {
			rt.Fatalf("NewEntry: %v", err)
		}
		tree, err := object.NewTree(ctx, objFmt, []object.Entry{entry})
		if err != nil {
			rt.Fatalf("NewTree: %v", err)
		}
		ident := sampleIdentity()
		unsignedCommit, err := object.NewCommit(ctx, objFmt, object.CommitSpec{
			Tree:         tree,
			Author:       ident,
			Committer:    ident,
			ExtraHeaders: extra,
			Message:      object.NewStringContent(msg),
		})
		if err != nil {
			rt.Fatalf("NewCommit: %v", err)
		}
		unsignedCommitBytes := readAllObjectBytes(t, ctx, unsignedCommit)

		signer := signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
			return []byte(armor), nil
		})
		signedCommit, err := signature.SignCommit(ctx, unsignedCommit, signer, allFormats...)
		if err != nil {
			rt.Fatalf("SignCommit: %v", err)
		}

		commitSplit, err := signature.SplitObject(ctx, signedCommit, allFormats...)
		if err != nil {
			rt.Fatalf("SplitObject(commit): %v", err)
		}
		if !commitSplit.Signed || commitSplit.SigFormat.Name() != sigFmt.Name() {
			rt.Fatalf("commitSplit format = %+v, want %s", commitSplit, sigFmt.Name())
		}
		if !bytes.Equal(commitSplit.Payload, unsignedCommitBytes) {
			rt.Fatalf("commitSplit.Payload mismatch:\ngot:  %q\nwant: %q", commitSplit.Payload, unsignedCommitBytes)
		}
		if string(commitSplit.Signature) != armor {
			rt.Fatalf("commitSplit.Signature = %q, want %q", commitSplit.Signature, armor)
		}
		assertHeaderSignaturesEqual(t, commitSplit.HeaderSignatures, []signature.HeaderSignature{
			{Header: signature.HeaderName(objFmt), Signature: []byte(armor)},
		})

		mux := signature.MuxVerifier(map[string]signature.Verifier{
			sigFmt.Name(): signature.VerifierFunc(func(_ context.Context, p, s []byte, f signature.Format) (signature.VerifierOutput, error) {
				return signature.VerifierOutput{
					Valid:  bytes.Equal(p, unsignedCommitBytes) && string(s) == armor && f.Name() == sigFmt.Name(),
					Signer: "rapid-signer",
				}, nil
			}),
		})
		verdict, err := signature.Verify(ctx, signedCommit, mux, allFormats...)
		if err != nil || !verdict.Signed || !verdict.Valid || verdict.SigFormat.Name() != sigFmt.Name() {
			rt.Fatalf("Verify(signedCommit) = (%+v, %v)", verdict, err)
		}

		// Also round-trip annotated tag + mergetag header!
		tagName := rapid.StringMatching(`v[0-9]+\.[0-9]+\.[0-9]+`).Draw(rt, "tagName")
		unsignedTag, err := object.NewTag(ctx, objFmt, object.TagSpec{
			Target:       signedCommit,
			Name:         tagName,
			Tagger:       opt.Of(ident),
			ExtraHeaders: slices.Clone(extra),
			Message:      object.NewStringContent(msg),
		})
		if err != nil {
			rt.Fatalf("NewTag: %v", err)
		}
		unsignedTagBytes := readAllObjectBytes(t, ctx, unsignedTag)

		signedTag, err := signature.SignTag(ctx, unsignedTag, signer, allFormats...)
		if err != nil {
			rt.Fatalf("SignTag: %v", err)
		}
		tagSplit, err := signature.SplitObject(ctx, signedTag, allFormats...)
		if err != nil {
			rt.Fatalf("SplitObject(tag): %v", err)
		}
		if !tagSplit.Signed || tagSplit.SigFormat.Name() != sigFmt.Name() || !bytes.Equal(tagSplit.Payload, unsignedTagBytes) || string(tagSplit.Signature) != armor {
			rt.Fatalf("tagSplit mismatch: %+v", tagSplit)
		}

		signedTagRaw := readAllObjectBytes(t, ctx, signedTag)
		mtSplit, err := signature.SplitMergeTag(ctx, objFmt, object.Header{
			Name:  "mergetag",
			Value: strings.TrimSuffix(string(signedTagRaw), "\n"),
		}, allFormats...)
		if err != nil {
			rt.Fatalf("SplitMergeTag: %v", err)
		}
		if !mtSplit.Signed || mtSplit.SigFormat.Name() != sigFmt.Name() || !bytes.Equal(mtSplit.Payload, unsignedTagBytes) || string(mtSplit.Signature) != armor {
			rt.Fatalf("SplitMergeTag mismatch: %+v", mtSplit)
		}
	})
}
