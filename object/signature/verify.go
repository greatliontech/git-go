package signature

import (
	"bytes"
	"context"
	"maps"

	"github.com/greatliontech/git-go/object"
)

// VerifierOutput holds the validity verdict, signer metadata, and raw status
// output returned by a [Verifier].
type VerifierOutput struct {
	Valid       bool
	Signer      string
	KeyID       string
	Fingerprint string
	TrustLevel  string
	RawStatus   []byte
}

// Verdict represents the complete result of [VerifySplit] or [Verify].
type Verdict struct {
	Signed      bool
	Valid       bool
	SigFormat   Format
	Signer      string
	KeyID       string
	Fingerprint string
	TrustLevel  string
	RawStatus   []byte
}

// Verifier verifies signed payload and signature bytes of format.
type Verifier interface {
	Verify(ctx context.Context, payload, signature []byte, format Format) (VerifierOutput, error)
}

// VerifierFunc adapts an ordinary function to [Verifier].
type VerifierFunc func(ctx context.Context, payload, signature []byte, format Format) (VerifierOutput, error)

// Verify invokes f(ctx, payload, signature, format).
func (f VerifierFunc) Verify(ctx context.Context, payload, signature []byte, format Format) (VerifierOutput, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return VerifierOutput{}, err
		}
		var subj string
		if format != nil {
			subj = format.Name()
		}
		return VerifierOutput{}, &object.CapabilityUnavailableError{
			Capability: "Verifier",
			Subject:    subj,
		}
	}
	return f(ctx, payload, signature, format)
}

type muxVerifier struct {
	byName map[string]Verifier
}

func (m *muxVerifier) Verify(ctx context.Context, payload, signature []byte, format Format) (VerifierOutput, error) {
	if err := checkContext(ctx); err != nil {
		return VerifierOutput{}, err
	}
	if format == nil {
		return VerifierOutput{}, &UnsupportedFormatError{Format: ""}
	}
	v, ok := m.byName[format.Name()]
	if !ok {
		return VerifierOutput{}, &UnsupportedFormatError{Format: format.Name()}
	}
	return v.Verify(ctx, payload, signature, format)
}

// MuxVerifier returns a [Verifier] that dispatches verification by
// Format.Name() across verifiers. Unregistered format names fail with
// [*UnsupportedFormatError], surfaced directly by [VerifySplit] and [Verify]
// while failures returned by a registered verifier wrap as [*FunctionFailureError].
func MuxVerifier(verifiers map[string]Verifier) Verifier {
	for _, v := range verifiers {
		if v == nil {
			panic(panicNilVerifier)
		}
	}
	return &muxVerifier{byName: maps.Clone(verifiers)}
}

// VerifySplit verifies a pre-computed [Split] using verifier.
func VerifySplit(ctx context.Context, split Split, verifier Verifier) (Verdict, error) {
	if verifier == nil {
		panic(panicNilVerifier)
	}
	if !split.Format.Valid() {
		return Verdict{}, &object.InvalidIDError{Format: split.Format}
	}
	if err := checkContext(ctx); err != nil {
		return Verdict{}, err
	}
	if !split.Signed {
		return Verdict{Signed: false}, nil
	}
	if split.SigFormat == nil {
		return Verdict{}, &AmbiguousError{Reason: "signed split missing signature format"}
	}
	activeVerifier := verifier
	for depth := 0; ; depth++ {
		mux, ok := activeVerifier.(*muxVerifier)
		if !ok {
			break
		}
		if depth >= 64 {
			return Verdict{}, &UnsupportedFormatError{Format: split.SigFormat.Name()}
		}
		selected, found := mux.byName[split.SigFormat.Name()]
		if !found {
			return Verdict{}, &UnsupportedFormatError{Format: split.SigFormat.Name()}
		}
		activeVerifier = selected
	}
	out, err := activeVerifier.Verify(ctx, bytes.Clone(split.Payload), bytes.Clone(split.Signature), split.SigFormat)
	if cancelErr := checkContext(ctx); cancelErr != nil {
		return Verdict{}, cancelErr
	}
	if err != nil {
		return Verdict{}, &FunctionFailureError{Role: "verifier", Cause: err}
	}
	return Verdict{
		Signed: true, Valid: out.Valid, SigFormat: split.SigFormat,
		Signer: out.Signer, KeyID: out.KeyID, Fingerprint: out.Fingerprint, TrustLevel: out.TrustLevel,
		RawStatus: bytes.Clone(out.RawStatus),
	}, nil
}

// Verify splits obj against formats (defaulting to [DefaultFormats] when empty)
// and verifies any signature using verifier.
func Verify(ctx context.Context, obj object.Object, verifier Verifier, formats ...Format) (Verdict, error) {
	if verifier == nil {
		panic(panicNilVerifier)
	}
	split, err := SplitObject(ctx, obj, formats...)
	if err != nil {
		return Verdict{}, err
	}
	return VerifySplit(ctx, split, verifier)
}
