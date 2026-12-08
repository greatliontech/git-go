package signature

import (
	"bytes"
	"context"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// Signer signs canonical unsigned commit or tag payload bytes and returns an
// ASCII-armored signature block ending with LF.
type Signer interface {
	Sign(ctx context.Context, payload []byte) ([]byte, error)
}

// SignerFunc adapts an ordinary function to [Signer].
type SignerFunc func(ctx context.Context, payload []byte) ([]byte, error)

// Sign invokes f(ctx, payload).
func (f SignerFunc) Sign(ctx context.Context, payload []byte) ([]byte, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, &object.CapabilityUnavailableError{
			Capability: "Signer",
			Subject:    "sign",
		}
	}
	return f(ctx, payload)
}

func validateSignerOutputForPlacement(sigBytes []byte, specs []armorMarkerSpec) (string, error) {
	sigStr := string(sigBytes)
	if nulIdx := strings.IndexByte(sigStr, 0); nulIdx >= 0 {
		return "", &AmbiguousError{Reason: "signer result contains NUL byte", Offsets: []uint64{uint64(nulIdx)}}
	}
	if crIdx := strings.IndexByte(sigStr, '\r'); crIdx >= 0 {
		return "", &AmbiguousError{Reason: "signer result contains CR byte", Offsets: []uint64{uint64(crIdx)}}
	}
	if !strings.HasSuffix(sigStr, "\n") {
		return "", &AmbiguousError{Reason: "signer result lacks final LF", Offsets: []uint64{uint64(len(sigStr))}}
	}
	if _, err := validateSignatureArmor(sigStr, []uint64{0}, false, specs); err != nil {
		return "", err
	}
	return sigStr, nil
}

// InvokeSigner checks cancellation before and after invoking signer on a
// defensive copy of payload and validates the returned armor block against
// formats (defaulting to [DefaultFormats] when empty).
func InvokeSigner(ctx context.Context, signer Signer, payload []byte, formats ...Format) (string, error) {
	if signer == nil {
		panic(panicNilSigner)
	}
	specs, err := resolveArmorSpecs(formats)
	if err != nil {
		return "", err
	}
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	sigBytes, err := signer.Sign(ctx, bytes.Clone(payload))
	if cancelErr := checkContext(ctx); cancelErr != nil {
		return "", cancelErr
	}
	if err != nil {
		return "", &FunctionFailureError{Role: "signer", Cause: err}
	}
	return validateSignerOutputForPlacement(sigBytes, specs)
}

func prepareUnsignedForSigning(ctx context.Context, base object.Object, expectedKind object.Kind) ([]byte, []object.RawHeader, []byte, error) {
	if base.Kind() != expectedKind {
		return nil, nil, nil, &object.UnexpectedObjectTypeError{ID: base.ID(), Expected: expectedKind, Actual: base.Kind()}
	}
	if err := checkContext(ctx); err != nil {
		return nil, nil, nil, err
	}
	data, err := object.ReadAll(ctx, base)
	if err != nil {
		return nil, nil, nil, err
	}
	headers, body, err := validateCommonSplitInput(base.Format(), expectedKind, data)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, h := range headers {
		if strings.HasPrefix(h.Name, headerNameGPGSig) {
			return nil, nil, nil, &object.InvalidObjectError{Check: "existingSignature", Field: h.Name, Offset: h.Offset}
		}
	}
	return data, headers, body, nil
}

// PrepareUnsignedCommitForSigning reads and validates an unsigned [object.Commit]
// prior to invoking a [Signer].
func PrepareUnsignedCommitForSigning(ctx context.Context, base object.Commit) ([]byte, int, error) {
	if base == nil {
		panic(panicNilCommit)
	}
	data, _, body, err := prepareUnsignedForSigning(ctx, base, object.KindCommit)
	if err != nil {
		return nil, 0, err
	}
	return data, len(data) - len(body) - 1, nil
}

// PrepareUnsignedTagForSigning reads and validates an unsigned [object.Tag]
// against formats (defaulting to [DefaultFormats] when empty) prior to invoking
// a [Signer].
func PrepareUnsignedTagForSigning(ctx context.Context, base object.Tag, formats ...Format) ([]byte, int, error) {
	if base == nil {
		panic(panicNilTag)
	}
	specs, err := resolveArmorSpecs(formats)
	if err != nil {
		return nil, 0, err
	}
	data, _, body, err := prepareUnsignedForSigning(ctx, base, object.KindTag)
	if err != nil {
		return nil, 0, err
	}
	msgOffset := uint64(len(data) - len(body))
	if offsets := findAllMarkerLineOffsets(string(body), 0, specs); len(offsets) > 0 {
		return nil, 0, &object.InvalidObjectError{Check: "existingSignature", Field: "message", Offset: msgOffset + uint64(offsets[len(offsets)-1])}
	}
	if data[len(data)-1] != '\n' {
		return nil, 0, &object.InvalidObjectError{Check: "signatureBoundary", Field: "message", Offset: uint64(len(data))}
	}
	return data, len(data) - len(body) - 1, nil
}

func wrapSignedObject(ctx context.Context, format object.Format, kind object.Kind, base object.Object, signedData string) (object.Object, error) {
	content := object.NewStringContent(signedData)
	id, err := object.ComputeID(ctx, format, kind, content)
	if err != nil {
		return nil, err
	}
	if base != nil && base.Format() == format && base.Kind() == kind {
		return object.WithSignedContent(base, id, content)
	}
	return object.NewLazyObject(id, kind, content, nil)
}

// WrapSignedCommit constructs a signed [object.Commit] from signedData under
// format while preserving base's bound links.
func WrapSignedCommit(ctx context.Context, format object.Format, base object.Commit, signedData string) (object.Commit, error) {
	obj, err := wrapSignedObject(ctx, format, object.KindCommit, base, signedData)
	if err != nil {
		return nil, err
	}
	return obj.(object.Commit), nil
}

// WrapSignedTag constructs a signed [object.Tag] from signedData under format
// while preserving base's bound Target.
func WrapSignedTag(ctx context.Context, format object.Format, base object.Tag, signedData string) (object.Tag, error) {
	obj, err := wrapSignedObject(ctx, format, object.KindTag, base, signedData)
	if err != nil {
		return nil, err
	}
	return obj.(object.Tag), nil
}

// SignCommit signs an unsigned [object.Commit] using signer and validates the
// resulting signature block against formats (defaulting to [DefaultFormats] when empty).
func SignCommit(ctx context.Context, base object.Commit, signer Signer, formats ...Format) (object.Commit, error) {
	if signer == nil {
		panic(panicNilSigner)
	}
	if _, err := resolveArmorSpecs(formats); err != nil {
		if base == nil {
			panic(panicNilCommit)
		}
		return nil, err
	}
	data, sepStart, err := PrepareUnsignedCommitForSigning(ctx, base)
	if err != nil {
		return nil, err
	}
	sigStr, err := InvokeSigner(ctx, signer, data, formats...)
	if err != nil {
		return nil, err
	}
	format := base.Format()
	folded := FoldHeader(HeaderName(format), sigStr)
	return WrapSignedCommit(ctx, format, base, string(data[:sepStart])+folded+string(data[sepStart:]))
}

// SignTag signs an unsigned [object.Tag] using signer and validates the
// resulting signature block against formats (defaulting to [DefaultFormats] when empty).
func SignTag(ctx context.Context, base object.Tag, signer Signer, formats ...Format) (object.Tag, error) {
	if signer == nil {
		panic(panicNilSigner)
	}
	data, _, err := PrepareUnsignedTagForSigning(ctx, base, formats...)
	if err != nil {
		return nil, err
	}
	sigStr, err := InvokeSigner(ctx, signer, data, formats...)
	if err != nil {
		return nil, err
	}
	return WrapSignedTag(ctx, base.Format(), base, string(data)+sigStr)
}
