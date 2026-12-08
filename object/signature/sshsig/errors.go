// Package sshsig implements OpenSSH SSHSIG version 1 binary and PEM-armored
// wire encoding, SSH raw public-key and OpenSSH v01 user-certificate codecs,
// and in-process Signer and Verifier adapters for object/signature.
//
// Cryptographic operations run directly over Go standard-library primitives
// (ed25519, NIST P-256/P-384/P-521 ECDSA with RFC 4251 two-mpint inner
// signatures, and RSA SHA-256/SHA-512 PKCS#1 v1.5 rejecting legacy SHA-1
// ssh-rsa). Certificate verification validates both the subject signature over
// the SSHSIG preimage and the CA signature over the signed certificate prefix,
// delegating principal, CA-pinning, and validity-window policy to a
// caller-supplied [TrustEvaluator] without ambient environment, clock, or
// subprocess dependencies.
package sshsig

import (
	"context"
	"fmt"
)

const (
	panicNilContext       = "object/signature/sshsig: nil context.Context is misuse"
	defaultHashAlgorithm  = HashSHA512
	defaultRSASigAlg      = SigRSASHA512
	minRSAModulusBits     = 1024
	maxRSAModulusBits     = 16384
	defaultCertNonceBytes = 32
)

// ErrorKind classifies errors originating in the sshsig package.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrMalformedArmor matches [*MalformedArmorError].
	ErrMalformedArmor ErrorKind = "object/signature/sshsig: malformed armor"
	// ErrMalformedEnvelope matches [*MalformedEnvelopeError].
	ErrMalformedEnvelope ErrorKind = "object/signature/sshsig: malformed envelope"
	// ErrUnsupportedKeyAlgorithm matches [*UnsupportedKeyAlgorithmError].
	ErrUnsupportedKeyAlgorithm ErrorKind = "object/signature/sshsig: unsupported key algorithm"
	// ErrInvalidCertificate matches [*InvalidCertificateError].
	ErrInvalidCertificate ErrorKind = "object/signature/sshsig: invalid certificate"
	// ErrNamespaceMismatch matches [*NamespaceMismatchError].
	ErrNamespaceMismatch ErrorKind = "object/signature/sshsig: namespace mismatch"
	// ErrInvalidSignature matches [*InvalidSignatureError].
	ErrInvalidSignature ErrorKind = "object/signature/sshsig: invalid signature"
	// ErrInvalidOptions matches [*InvalidOptionsError].
	ErrInvalidOptions ErrorKind = "object/signature/sshsig: invalid options"
)

// MalformedArmorError reports invalid SSHSIG PEM armor framing or Base64 body
// syntax.
type MalformedArmorError struct {
	Offset int
	Reason string
}

// Error formats the malformed SSHSIG PEM armor error message.
func (e *MalformedArmorError) Error() string {
	if e == nil {
		return string(ErrMalformedArmor)
	}
	return fmt.Sprintf("object/signature/sshsig: malformed armor at byte %d: %s", e.Offset, e.Reason)
}

// Is reports whether target matches [ErrMalformedArmor].
func (e *MalformedArmorError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMalformedArmor
}

// MalformedEnvelopeError reports malformed SSH wire framing, non-minimal or
// negative RFC 4251 mpints, unsupported SSHSIG envelope versions, empty
// namespaces, unknown hash algorithms, or trailing wire bytes.
type MalformedEnvelopeError struct {
	Field  string
	Reason string
}

// Error formats the malformed SSHSIG wire envelope error message.
func (e *MalformedEnvelopeError) Error() string {
	if e == nil {
		return string(ErrMalformedEnvelope)
	}
	if e.Field != "" {
		return fmt.Sprintf("object/signature/sshsig: malformed envelope (%s): %s", e.Field, e.Reason)
	}
	return fmt.Sprintf("object/signature/sshsig: malformed envelope: %s", e.Reason)
}

// Is reports whether target matches [ErrMalformedEnvelope].
func (e *MalformedEnvelopeError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMalformedEnvelope
}

// UnsupportedKeyAlgorithmError reports an unsupported or disallowed SSH key,
// certificate, or signature algorithm (such as legacy SHA-1 ssh-rsa).
type UnsupportedKeyAlgorithmError struct {
	Algorithm string
	Reason    string
}

// Error formats the unsupported SSH key or signature algorithm error message.
func (e *UnsupportedKeyAlgorithmError) Error() string {
	if e == nil {
		return string(ErrUnsupportedKeyAlgorithm)
	}
	if e.Algorithm != "" {
		return fmt.Sprintf("object/signature/sshsig: unsupported algorithm %q: %s", e.Algorithm, e.Reason)
	}
	return fmt.Sprintf("object/signature/sshsig: unsupported algorithm: %s", e.Reason)
}

// Is reports whether target matches [ErrUnsupportedKeyAlgorithm].
func (e *UnsupportedKeyAlgorithmError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnsupportedKeyAlgorithm
}

// InvalidCertificateError reports an invalid OpenSSH certificate structure,
// disallowed host certificate type, nested certificate CA key, or failed CA
// signature check.
type InvalidCertificateError struct {
	Field  string
	Reason string
}

// Error formats the invalid OpenSSH certificate error message.
func (e *InvalidCertificateError) Error() string {
	if e == nil {
		return string(ErrInvalidCertificate)
	}
	if e.Field != "" {
		return fmt.Sprintf("object/signature/sshsig: invalid certificate (%s): %s", e.Field, e.Reason)
	}
	return fmt.Sprintf("object/signature/sshsig: invalid certificate: %s", e.Reason)
}

// Is reports whether target matches [ErrInvalidCertificate].
func (e *InvalidCertificateError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidCertificate
}

// NamespaceMismatchError reports that an SSHSIG envelope's namespace differs
// from the caller's required namespace.
type NamespaceMismatchError struct {
	Expected string
	Actual   string
}

// Error formats the SSHSIG namespace mismatch error message.
func (e *NamespaceMismatchError) Error() string {
	if e == nil {
		return string(ErrNamespaceMismatch)
	}
	return fmt.Sprintf("object/signature/sshsig: namespace mismatch: got %q, want %q", e.Actual, e.Expected)
}

// Is reports whether target matches [ErrNamespaceMismatch].
func (e *NamespaceMismatchError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNamespaceMismatch
}

// InvalidSignatureError reports an incompatible key/signature algorithm pair or
// failed cryptographic signature verification.
type InvalidSignatureError struct {
	Reason string
}

// Error formats the invalid SSHSIG cryptographic signature error message.
func (e *InvalidSignatureError) Error() string {
	if e == nil {
		return string(ErrInvalidSignature)
	}
	return fmt.Sprintf("object/signature/sshsig: invalid signature: %s", e.Reason)
}

// Is reports whether target matches [ErrInvalidSignature].
func (e *InvalidSignatureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidSignature
}

// InvalidOptionsError reports invalid signing, verification, or certificate
// construction options.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
}

// Error formats the invalid SSHSIG options error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	if e.Value != "" {
		return fmt.Sprintf("object/signature/sshsig: invalid option %s (%q): %s", e.Option, e.Value, e.Reason)
	}
	return fmt.Sprintf("object/signature/sshsig: invalid option %s: %s", e.Option, e.Reason)
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic(panicNilContext)
	}
	return ctx.Err()
}
