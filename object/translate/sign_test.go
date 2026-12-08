package translate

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

func TestSignCommitTranslatedBothDirections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, nativeFmt := range []object.Format{object.SHA1, object.SHA256} {
		compatFmt, _ := OppositeFormat(nativeFmt)

		blob, err := object.NewBlob(ctx, nativeFmt, object.NewStringContent("hello signed\n"))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}
		compatBlobRes, err := ConvertObject(ctx, object.KindBlob, []byte("hello signed\n"), nativeFmt, compatFmt, nil)
		if err != nil {
			t.Fatalf("ConvertObject blob: %v", err)
		}

		entry, err := object.NewEntry("hello.txt", object.ModeRegular, blob)
		if err != nil {
			t.Fatalf("NewEntry: %v", err)
		}
		tree, err := object.NewTree(ctx, nativeFmt, []object.Entry{entry})
		if err != nil {
			t.Fatalf("NewTree: %v", err)
		}
		treeRaw, _ := object.ReadAll(ctx, tree)
		compatTreeRes, err := ConvertObject(ctx, object.KindTree, treeRaw, nativeFmt, compatFmt, func(_ context.Context, id object.ID, _ object.Format) (object.ID, error) {
			if id == blob.ID() {
				return compatBlobRes.ID, nil
			}
			return object.ID{}, ErrUnmappedID
		})
		if err != nil {
			t.Fatalf("ConvertObject tree: %v", err)
		}

		lookup := func(_ context.Context, id object.ID, dst object.Format) (object.ID, error) {
			switch id {
			case tree.ID():
				return compatTreeRes.ID, nil
			case compatTreeRes.ID:
				return tree.ID(), nil
			default:
				return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: dst}
			}
		}

		unsignedCommit, err := object.NewCommit(ctx, nativeFmt, object.CommitSpec{
			Tree:      tree,
			Author:    testIdent(),
			Committer: testIdent(),
			Message:   object.NewStringContent("Signed commit subject\n"),
		})
		if err != nil {
			t.Fatalf("NewCommit: %v", err)
		}

		var calls [][]byte
		signer := signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
			calls = append(calls, bytes.Clone(payload))
			tag := "first-native"
			if len(calls) == 2 {
				tag = "second-compat"
			}
			return []byte("-----BEGIN SSH SIGNATURE-----\n" + tag + "\n-----END SSH SIGNATURE-----\n"), nil
		})

		res, err := SignCommitTranslated(ctx, unsignedCommit, lookup, signer)
		if err != nil {
			t.Fatalf("SignCommitTranslated(%s): %v", nativeFmt, err)
		}
		// Signer MUST be invoked twice: native unsigned first, compat unsigned second (REQ-object-translate-sign-twice).
		if len(calls) != 2 {
			t.Fatalf("signer call count = %d, want 2", len(calls))
		}
		if !strings.HasPrefix(string(calls[0]), "tree "+tree.ID().String()+"\n") {
			t.Fatalf("first signer call was not native unsigned payload: %q", string(calls[0]))
		}
		if !strings.HasPrefix(string(calls[1]), "tree "+compatTreeRes.ID.String()+"\n") {
			t.Fatalf("second signer call was not compat unsigned payload: %q", string(calls[1]))
		}

		// Both representations must contain gpgsig followed by gpgsig-sha256 before blank separator (REQ-object-translate-sign-commit).
		for _, repr := range []string{string(res.NativeBytes), string(res.CompatBytes)} {
			idx1 := strings.Index(repr, "\ngpgsig ")
			idx2 := strings.Index(repr, "\ngpgsig-sha256 ")
			idxSep := strings.Index(repr, "\n\nSigned commit subject\n")
			if idx1 < 0 || idx2 < 0 || idxSep < 0 || !(idx1 < idx2 && idx2 < idxSep) {
				t.Fatalf("invalid signature header ordering in signed commit (%s):\n%s", nativeFmt, repr)
			}
		}

		// Converting NativeBytes -> compatFormat must equal CompatBytes byte-for-byte!
		conv, err := ConvertObject(ctx, object.KindCommit, res.NativeBytes, nativeFmt, compatFmt, lookup)
		if err != nil {
			t.Fatalf("ConvertObject on signed commit: %v", err)
		}
		if !bytes.Equal(conv.Content, res.CompatBytes) || conv.ID != res.CompatID {
			t.Fatalf("converted signed commit disagrees with CompatBytes/CompatID")
		}

		// Re-signing an already signed commit must fail before invoking signer (REQ-object-translate-sign-input, REQ-object-translate-sign-failure).
		invoked := false
		_, err = SignCommitTranslated(ctx, res.NativeCommit, lookup, signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
			invoked = true
			return nil, nil
		}))
		if err == nil || invoked {
			t.Fatalf("re-signing already signed commit: err=%v, invoked=%v", err, invoked)
		}
	}
}

func TestSignTagTranslatedAndSignerFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, nativeFmt := range []object.Format{object.SHA1, object.SHA256} {
		compatFmt, _ := OppositeFormat(nativeFmt)

		blob, err := object.NewBlob(ctx, nativeFmt, object.NewStringContent("tag target\n"))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}
		compatBlob, err := ConvertObject(ctx, object.KindBlob, []byte("tag target\n"), nativeFmt, compatFmt, nil)
		if err != nil {
			t.Fatalf("ConvertObject: %v", err)
		}
		lookup := func(_ context.Context, id object.ID, dst object.Format) (object.ID, error) {
			switch id {
			case blob.ID():
				return compatBlob.ID, nil
			case compatBlob.ID:
				return blob.ID(), nil
			default:
				return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: dst}
			}
		}

		tagger := testIdent()
		unsignedTag, err := object.NewTag(ctx, nativeFmt, object.TagSpec{
			Target:  blob,
			Name:    "v1.2.3",
			Tagger:  opt.Of(tagger),
			Message: object.NewStringContent("Release v1.2.3\n"),
		})
		if err != nil {
			t.Fatalf("NewTag: %v", err)
		}

		callNum := 0
		signer := signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
			callNum++
			if callNum == 1 {
				return []byte("-----BEGIN SSH SIGNATURE-----\nnative-tag-sig\n-----END SSH SIGNATURE-----\n"), nil
			}
			return []byte("-----BEGIN SSH SIGNATURE-----\ncompat-tag-sig\n-----END SSH SIGNATURE-----\n"), nil
		})

		res, err := SignTagTranslated(ctx, unsignedTag, lookup, signer)
		if err != nil {
			t.Fatalf("SignTagTranslated(%s): %v", nativeFmt, err)
		}

		// Native representation has partner's header before blank line and own signature appended (REQ-object-translate-sign-tag).
		wantPartnerHdr := signature.HeaderName(compatFmt) + " -----BEGIN SSH SIGNATURE-----\n compat-tag-sig\n -----END SSH SIGNATURE-----\n"
		if !strings.Contains(string(res.NativeBytes), wantPartnerHdr+"\nRelease v1.2.3\n-----BEGIN SSH SIGNATURE-----\nnative-tag-sig\n") {
			t.Fatalf("unexpected NativeBytes tag layout (%s):\n%s", nativeFmt, string(res.NativeBytes))
		}

		// Converting NativeBytes -> compatFormat must equal CompatBytes and CompatID!
		conv, err := ConvertObject(ctx, object.KindTag, res.NativeBytes, nativeFmt, compatFmt, lookup)
		if err != nil {
			t.Fatalf("ConvertObject signed tag: %v", err)
		}
		if !bytes.Equal(conv.Content, res.CompatBytes) || conv.ID != res.CompatID {
			t.Fatalf("converted signed tag mismatch:\ngot:\n%s\nwant:\n%s", string(conv.Content), string(res.CompatBytes))
		}

		// Failure on second signer call yields no signed content or IDs (REQ-object-translate-sign-failure).
		boom := errors.New("hardware token unplugged")
		step := 0
		_, err = SignTagTranslated(ctx, unsignedTag, lookup, signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
			step++
			if step == 1 {
				return []byte("-----BEGIN SSH SIGNATURE-----\nok\n-----END SSH SIGNATURE-----\n"), nil
			}
			return nil, boom
		}))
		var sff *signature.FunctionFailureError
		if !errors.Is(err, signature.ErrFunctionFailed) || !errors.As(err, &sff) || sff.Cause != boom {
			t.Fatalf("second signer error = %v, want FunctionFailureError with Cause=boom", err)
		}
	}
}

type invalidCustomFormat struct{}

func (invalidCustomFormat) Name() string                        { return "" }
func (invalidCustomFormat) ArmorBlocks() []signature.ArmorBlock { return nil }

func TestSignTranslatedCustomFormatPrecedenceAndUnsignedBodyPreservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	pqFmt, err := signature.NewArmorFormat("pqsig", signature.ArmorBlock{
		OpenMarker:  "-----BEGIN PQ SIGNATURE-----",
		CloseMarker: "-----END PQ SIGNATURE-----",
	})
	if err != nil {
		t.Fatalf("NewArmorFormat: %v", err)
	}

	blob1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("pq-payload\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	blob256, err := ConvertObject(ctx, object.KindBlob, []byte("pq-payload\n"), object.SHA1, object.SHA256, nil)
	if err != nil {
		t.Fatalf("ConvertObject: %v", err)
	}
	entry, _ := object.NewEntry("pq.txt", object.ModeRegular, blob1)
	tree1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	treeRaw, _ := object.ReadAll(ctx, tree1)
	tree256, _ := ConvertObject(ctx, object.KindTree, treeRaw, object.SHA1, object.SHA256, func(_ context.Context, id object.ID, _ object.Format) (object.ID, error) {
		if id == blob1.ID() {
			return blob256.ID, nil
		}
		return object.ID{}, ErrUnmappedID
	})

	unsignedCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree1,
		Author:    testIdent(),
		Committer: testIdent(),
		Message:   object.NewStringContent("PQ signed commit\n"),
	})
	tagger := testIdent()
	// Unsigned tag message contains literal PGP armor text that is NOT a signature under pqFmt.
	pgpInBodyMsg := "Release notes quoting PGP example:\n-----BEGIN PGP SIGNATURE-----\nliteral-body-line\n-----END PGP SIGNATURE-----\n"
	unsignedTag, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  blob1,
		Name:    "v-pq",
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent(pgpInBodyMsg),
	})

	signer := signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		return []byte("-----BEGIN PQ SIGNATURE-----\n" + string(payload[:4]) + "\n-----END PQ SIGNATURE-----\n"), nil
	})

	// Format-definition validation (ErrInvalidFormat) must precede context cancellation, base reading, and lookup callback invocation.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	lookupCalled := false
	failLookup := func(_ context.Context, id object.ID, dst object.Format) (object.ID, error) {
		lookupCalled = true
		return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: dst}
	}
	if _, err := SignCommitTranslated(canceledCtx, unsignedCommit, failLookup, signer, invalidCustomFormat{}); !errors.Is(err, signature.ErrInvalidFormat) {
		t.Fatalf("SignCommitTranslated(canceledCtx, invalidCustomFormat) = %v, want ErrInvalidFormat ahead of context.Canceled", err)
	}
	if lookupCalled {
		t.Fatalf("SignCommitTranslated invoked lookup before validating formats")
	}
	if _, err := SignTagTranslated(canceledCtx, unsignedTag, failLookup, signer, invalidCustomFormat{}); !errors.Is(err, signature.ErrInvalidFormat) {
		t.Fatalf("SignTagTranslated(canceledCtx, invalidCustomFormat) = %v, want ErrInvalidFormat ahead of context.Canceled", err)
	}
	if lookupCalled {
		t.Fatalf("SignTagTranslated invoked lookup before validating formats")
	}

	lookup := func(_ context.Context, id object.ID, dst object.Format) (object.ID, error) {
		switch id {
		case blob1.ID():
			return blob256.ID, nil
		case blob256.ID:
			return blob1.ID(), nil
		case tree1.ID():
			return tree256.ID, nil
		case tree256.ID:
			return tree1.ID(), nil
		default:
			return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: dst}
		}
	}

	cRes, err := SignCommitTranslated(ctx, unsignedCommit, lookup, signer, pqFmt)
	if err != nil {
		t.Fatalf("SignCommitTranslated(custom format): %v", err)
	}
	splitCommit, err := signature.SplitObject(ctx, cRes.NativeCommit, pqFmt)
	if err != nil || !splitCommit.Signed || splitCommit.SigFormat != pqFmt {
		t.Fatalf("SplitObject(cRes.NativeCommit, pqFmt) = (%+v, %v)", splitCommit, err)
	}

	var signedPayloads [][]byte
	tagSigner := signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		signedPayloads = append(signedPayloads, bytes.Clone(payload))
		return []byte("-----BEGIN PQ SIGNATURE-----\n" + string(payload[:4]) + "\n-----END PQ SIGNATURE-----\n"), nil
	})
	tRes, err := SignTagTranslated(ctx, unsignedTag, lookup, tagSigner, pqFmt)
	if err != nil {
		t.Fatalf("SignTagTranslated(custom format): %v", err)
	}
	if len(signedPayloads) != 2 {
		t.Fatalf("tagSigner call count = %d, want 2", len(signedPayloads))
	}
	// Compatibility unsigned payload passed to signer must retain the literal PGP text in its body
	// rather than rewriting it into a gpgsig header.
	if !bytes.HasSuffix(signedPayloads[1], []byte("\n\n"+pgpInBodyMsg)) {
		t.Fatalf("compat unsigned tag payload corrupted literal PGP message body:\n%s", signedPayloads[1])
	}
	splitNativeTag, err := signature.SplitObject(ctx, tRes.NativeTag, pqFmt)
	if err != nil || !splitNativeTag.Signed || splitNativeTag.SigFormat != pqFmt || !bytes.Equal(splitNativeTag.Payload, signedPayloads[0]) {
		t.Fatalf("SplitObject(tRes.NativeTag, pqFmt) = (%+v, %v)", splitNativeTag, err)
	}
	splitCompatTag, err := signature.SplitObject(ctx, tRes.CompatTag, pqFmt)
	if err != nil || !splitCompatTag.Signed || splitCompatTag.SigFormat != pqFmt || !bytes.Equal(splitCompatTag.Payload, signedPayloads[1]) {
		t.Fatalf("SplitObject(tRes.CompatTag, pqFmt) = (%+v, %v)", splitCompatTag, err)
	}
}
