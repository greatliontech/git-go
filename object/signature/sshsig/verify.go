package sshsig

import (
	"bytes"
	"context"
	"errors"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

// VerifyOptions configures SSHSIG signature verification without ambient policy
// or wall-clock reads.
// Zero values represent literal empty states; use [DefaultVerifyOptions] for
// standard Git object verification defaults.
type VerifyOptions struct {
	Namespace string
}

// DefaultVerifyOptions returns [VerifyOptions] configured with
// Namespace: [DefaultNamespace] ("git").
func DefaultVerifyOptions() VerifyOptions {
	return VerifyOptions{
		Namespace: DefaultNamespace,
	}
}

func validateVerifyOptions(opts VerifyOptions) error {
	if opts.Namespace == "" {
		return &InvalidOptionsError{
			Option: "Namespace",
			Reason: "expected namespace must not be empty",
		}
	}
	return nil
}

// TrustCandidate describes a cryptographically verified SSHSIG signer public
// key (and optional CA-verified OpenSSH v01 user certificate) together with a
// defensive copy of the signed payload presented to a [TrustEvaluator] after
// armor, envelope, CA signature, namespace, and subject preimage signature
// verification succeed.
type TrustCandidate struct {
	Payload            []byte
	PublicKey          PublicKey
	Certificate        *Certificate
	Namespace          string
	Reserved           []byte
	HashAlgorithm      HashAlgorithm
	SignatureAlgorithm SignatureAlgorithm
}

// TrustVerdict records the caller trust decision and optional signer identity
// and status metadata returned by a [TrustEvaluator].
type TrustVerdict struct {
	Trusted    bool
	Principal  string
	KeyID      string
	TrustLevel string
	RawStatus  []byte
}

// TrustEvaluator evaluates whether a cryptographically verified
// [TrustCandidate] is trusted under caller-supplied policy (such as
// allowed_signers, CA pinning, principal matching, revocation lists, or
// payload-timestamp validity windows).
type TrustEvaluator interface {
	EvaluateTrust(ctx context.Context, candidate TrustCandidate) (TrustVerdict, error)
}

// TrustEvaluatorFunc adapts an ordinary function to [TrustEvaluator].
type TrustEvaluatorFunc func(ctx context.Context, candidate TrustCandidate) (TrustVerdict, error)

// EvaluateTrust invokes f(ctx, candidate), or returns
// [*object.CapabilityUnavailableError] when f is nil.
func (f TrustEvaluatorFunc) EvaluateTrust(ctx context.Context, candidate TrustCandidate) (TrustVerdict, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return TrustVerdict{}, err
		}
		return TrustVerdict{}, &object.CapabilityUnavailableError{
			Capability: "TrustEvaluator",
			Subject:    "sshsig",
		}
	}
	return f(ctx, candidate)
}

type trustAnyEvaluator struct{}

func (trustAnyEvaluator) EvaluateTrust(ctx context.Context, candidate TrustCandidate) (TrustVerdict, error) {
	if err := checkContext(ctx); err != nil {
		return TrustVerdict{}, err
	}
	var principal, keyID string
	if candidate.Certificate != nil {
		if len(candidate.Certificate.Principals) > 0 {
			principal = candidate.Certificate.Principals[0]
		}
		keyID = candidate.Certificate.KeyID
	}
	if keyID == "" {
		keyID = candidate.PublicKey.Fingerprint()
	}
	return TrustVerdict{
		Trusted:    true,
		Principal:  principal,
		KeyID:      keyID,
		TrustLevel: "undefined",
	}, nil
}

// TrustAny returns a [TrustEvaluator] that accepts every cryptographically
// valid raw-key or CA-verified user-certificate signature without principal or
// key-pinning restrictions (analogous to `ssh-keygen -Y check-novalidate`).
func TrustAny() TrustEvaluator {
	return trustAnyEvaluator{}
}

// VerifyBinary decodes a binary SSHSIG v1 envelope, validates its public key or
// OpenSSH v01 user certificate (including CA signature verification), checks
// namespace agreement against opts.Namespace, and verifies the subject key's
// signature over the SSHSIG preimage of payload.
func VerifyBinary(ctx context.Context, payload, rawSig []byte, opts VerifyOptions) (TrustCandidate, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	if err := validateVerifyOptions(opts); err != nil {
		return TrustCandidate{}, err
	}
	if err := ctx.Err(); err != nil {
		return TrustCandidate{}, err
	}

	env, err := DecodeBinary(rawSig)
	if err != nil {
		return TrustCandidate{}, err
	}

	peek := sshReader{rem: env.PublicKeyBlob}
	keyAlgName, err := peek.readString("publickey.algorithm")
	if err != nil {
		return TrustCandidate{}, err
	}

	var (
		subjectKey PublicKey
		cert       *Certificate
	)
	if isCertAlgorithmName(keyAlgName) {
		cert, err = ParseCertificate(env.PublicKeyBlob)
		if err != nil {
			return TrustCandidate{}, err
		}
		if err := cert.VerifyCA(); err != nil {
			return TrustCandidate{}, err
		}
		subjectKey = cert.SubjectKey
	} else {
		subjectKey, err = ParsePublicKey(env.PublicKeyBlob)
		if err != nil {
			return TrustCandidate{}, err
		}
	}

	if env.Namespace != opts.Namespace {
		return TrustCandidate{}, &NamespaceMismatchError{
			Expected: opts.Namespace,
			Actual:   env.Namespace,
		}
	}

	preimage, err := Preimage(env.Namespace, env.Reserved, env.HashAlgorithm, payload)
	if err != nil {
		return TrustCandidate{}, err
	}

	sigAlg, err := verifySignatureBlob(subjectKey, preimage, env.SignatureBlob)
	if err != nil {
		return TrustCandidate{}, err
	}

	return TrustCandidate{
		Payload:            bytes.Clone(payload),
		PublicKey:          subjectKey,
		Certificate:        cert,
		Namespace:          env.Namespace,
		Reserved:           env.Reserved,
		HashAlgorithm:      env.HashAlgorithm,
		SignatureAlgorithm: sigAlg,
	}, nil
}

// VerifyArmored strips strict SSHSIG PEM armor from armoredSig and delegates to
// [VerifyBinary].
func VerifyArmored(ctx context.Context, payload, armoredSig []byte, opts VerifyOptions) (TrustCandidate, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	if err := validateVerifyOptions(opts); err != nil {
		return TrustCandidate{}, err
	}
	if err := ctx.Err(); err != nil {
		return TrustCandidate{}, err
	}
	rawSig, err := Unarmor(armoredSig)
	if err != nil {
		return TrustCandidate{}, err
	}
	return VerifyBinary(ctx, payload, rawSig, opts)
}

type sshVerifier struct {
	trust TrustEvaluator
	opts  VerifyOptions
}

func isUntrustedOrMalformedSigError(err error) bool {
	return errors.Is(err, ErrMalformedArmor) ||
		errors.Is(err, ErrMalformedEnvelope) ||
		errors.Is(err, ErrUnsupportedKeyAlgorithm) ||
		errors.Is(err, ErrInvalidCertificate) ||
		errors.Is(err, ErrNamespaceMismatch) ||
		errors.Is(err, ErrInvalidSignature)
}

func (v *sshVerifier) Verify(ctx context.Context, payload, sig []byte, format signature.Format) (signature.VerifierOutput, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	if err := validateVerifyOptions(v.opts); err != nil {
		return signature.VerifierOutput{}, err
	}
	if err := ctx.Err(); err != nil {
		return signature.VerifierOutput{}, err
	}
	if format != nil && format.Name() != signature.SSH.Name() {
		return signature.VerifierOutput{Valid: false}, nil
	}

	cand, err := VerifyArmored(ctx, payload, sig, v.opts)
	if cancelErr := ctx.Err(); cancelErr != nil {
		return signature.VerifierOutput{}, cancelErr
	}
	if err != nil {
		if isUntrustedOrMalformedSigError(err) {
			return signature.VerifierOutput{Valid: false}, nil
		}
		return signature.VerifierOutput{}, err
	}

	verdict, err := v.trust.EvaluateTrust(ctx, cand)
	if cancelErr := ctx.Err(); cancelErr != nil {
		return signature.VerifierOutput{}, cancelErr
	}
	if err != nil {
		return signature.VerifierOutput{}, err
	}

	fp := cand.PublicKey.Fingerprint()
	keyID := verdict.KeyID
	if keyID == "" && cand.Certificate != nil {
		keyID = cand.Certificate.KeyID
	}
	if keyID == "" {
		keyID = fp
	}
	return signature.VerifierOutput{
		Valid:       verdict.Trusted,
		Signer:      verdict.Principal,
		KeyID:       keyID,
		Fingerprint: fp,
		TrustLevel:  verdict.TrustLevel,
		RawStatus:   bytes.Clone(verdict.RawStatus),
	}, nil
}

// NewVerifier constructs a [signature.Verifier] backed by in-process
// SSHSIG verification and caller-supplied trust evaluation.
//
// NewVerifier validates trust != nil and opts eagerly, returning
// [*InvalidOptionsError] on invalid inputs. Malformed SSHSIG armor/wire bytes,
// unsupported/disallowed algorithms or certificates, namespace mismatches,
// failed subject or CA cryptographic signatures, and trust-evaluator rejections
// return VerifierOutput{Valid: false} (retaining verified key/verdict metadata
// on trust rejection) with a nil error; context cancellation is propagated
// directly, and operational trust-evaluator errors are returned so
// [signature.VerifySplit] wraps them as [*signature.FunctionFailureError].
func NewVerifier(trust TrustEvaluator, opts VerifyOptions) (signature.Verifier, error) {
	if trust == nil {
		return nil, &InvalidOptionsError{
			Option: "Trust",
			Reason: "TrustEvaluator must not be nil",
		}
	}
	if err := validateVerifyOptions(opts); err != nil {
		return nil, err
	}
	return &sshVerifier{
		trust: trust,
		opts:  opts,
	}, nil
}
