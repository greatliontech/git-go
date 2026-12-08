package translate

import (
	"cmp"
	"context"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

type (
	// TranslatedCommitSignature holds dual-signed native and compatibility commit representations.
	TranslatedCommitSignature struct {
		NativeCommit, CompatCommit object.Commit
		NativeBytes, CompatBytes   []byte
		NativeID, CompatID         object.ID
	}
	// TranslatedTagSignature holds dual-signed native and compatibility annotated tag representations.
	TranslatedTagSignature struct {
		NativeTag, CompatTag     object.Tag
		NativeBytes, CompatBytes []byte
		NativeID, CompatID       object.ID
	}
)

func signDual[T object.Object](ctx context.Context, base T, kind object.Kind, lookup LookupFunc, signer signature.Signer, prep func(context.Context, T) ([]byte, int, error), wrap func(context.Context, object.Format, T, string) (T, error), build func(nFmt, cFmt object.Format, nPre, nSuf, cPre, cSuf, nSig, cSig string) (string, string), opts ConvertOptions) (nObj, cObj T, nBytes, cBytes []byte, err error) {
	var zero T
	must(ctx != nil && signer != nil && any(base) != nil)
	if err = signature.ValidateFormats(opts.Formats...); err != nil {
		return
	}
	nUnsigned, nSep, err := prep(ctx, base)
	nFmt := base.Format()
	cFmt, fErr := OppositeFormat(nFmt)
	if err = cmp.Or(err, fErr); err != nil {
		return
	}
	cRes, err := convertObject(ctx, kind, nUnsigned, nFmt, cFmt, lookup, opts)
	if err != nil {
		return
	}
	cSep, hasSep, sErr := signature.HeaderSeparatorOffset(cRes.Content)
	if err = cmp.Or(sErr, errIf(!hasSep, &UntranslatableObjectError{Kind: kind, Reason: "converted unsigned object missing header separator"})); err != nil {
		return
	}
	var nSig, cSig string
	if nSig, err = signature.InvokeSigner(ctx, signer, nUnsigned, opts.Formats...); err == nil {
		cSig, err = signature.InvokeSigner(ctx, signer, cRes.Content, opts.Formats...)
	}
	if err != nil {
		return
	}
	nStr, cStr := build(nFmt, cFmt, string(nUnsigned[:nSep]), string(nUnsigned[nSep:]), string(cRes.Content[:cSep]), string(cRes.Content[cSep:]), nSig, cSig)
	if nObj, err = wrap(ctx, nFmt, base, nStr); err == nil {
		cObj, err = wrap(ctx, cFmt, zero, cStr)
	}
	return nObj, cObj, []byte(nStr), []byte(cStr), err
}

// SignCommitTranslated signs base in both its native and opposite compatibility hash formats.
func SignCommitTranslated(ctx context.Context, base object.Commit, lookup LookupFunc, signer signature.Signer, formats ...signature.Format) (TranslatedCommitSignature, error) {
	return SignCommitTranslatedWithOptions(ctx, base, lookup, signer, ConvertOptions{Formats: formats})
}

// SignCommitTranslatedWithOptions signs base in both its native and opposite compatibility hash formats under opts.
func SignCommitTranslatedWithOptions(ctx context.Context, base object.Commit, lookup LookupFunc, signer signature.Signer, opts ConvertOptions) (TranslatedCommitSignature, error) {
	nObj, cObj, nB, cB, err := signDual(ctx, base, object.KindCommit, lookup, signer, signature.PrepareUnsignedCommitForSigning, signature.WrapSignedCommit, func(nFmt, _ object.Format, nPre, nSuf, cPre, cSuf, nSig, cSig string) (string, string) {
		s1, s256 := pick(nFmt == object.SHA1, nSig, cSig), pick(nFmt == object.SHA1, cSig, nSig)
		both := signature.FoldHeader(signature.HeaderName(object.SHA1), s1) + signature.FoldHeader(signature.HeaderName(object.SHA256), s256)
		return nPre + both + nSuf, cPre + both + cSuf
	}, opts)
	if err != nil {
		return TranslatedCommitSignature{}, err
	}
	return TranslatedCommitSignature{NativeCommit: nObj, CompatCommit: cObj, NativeBytes: nB, CompatBytes: cB, NativeID: nObj.ID(), CompatID: cObj.ID()}, nil
}

// SignTagTranslated signs base in both its native and opposite compatibility hash formats.
func SignTagTranslated(ctx context.Context, base object.Tag, lookup LookupFunc, signer signature.Signer, formats ...signature.Format) (TranslatedTagSignature, error) {
	prepTag := func(ctx context.Context, t object.Tag) ([]byte, int, error) {
		return signature.PrepareUnsignedTagForSigning(ctx, t, formats...)
	}
	nObj, cObj, nB, cB, err := signDual(ctx, base, object.KindTag, lookup, signer, prepTag, signature.WrapSignedTag, func(nFmt, cFmt object.Format, nPre, nSuf, cPre, cSuf, nSig, cSig string) (string, string) {
		return nPre + signature.FoldHeader(signature.HeaderName(cFmt), cSig) + nSuf + nSig, cPre + signature.FoldHeader(signature.HeaderName(nFmt), nSig) + cSuf + cSig
	}, ConvertOptions{Formats: formats})
	if err != nil {
		return TranslatedTagSignature{}, err
	}
	return TranslatedTagSignature{NativeTag: nObj, CompatTag: cObj, NativeBytes: nB, CompatBytes: cB, NativeID: nObj.ID(), CompatID: cObj.ID()}, nil
}
