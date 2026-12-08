// Package signature implements cryptographic signature envelope detection,
// payload/signature splitting, mergetag splitting, and pluggable signing and
// verification seams for Git commits and tags over open [Format], [Signer],
// and [Verifier] interfaces.
package signature

import (
	"context"
	"fmt"
)

const (
	panicNilContext    = "object/signature: nil context.Context is misuse"
	panicNilObject     = "object/signature: nil Object is misuse"
	panicNilCommit     = "object/signature: nil Commit is misuse"
	panicNilTag        = "object/signature: nil Tag is misuse"
	panicNilFormat     = "object/signature: nil Format is misuse"
	panicNilVerifier   = "object/signature: nil Verifier is misuse"
	panicNilSigner     = "object/signature: nil Signer is misuse"
	headerNameGPGSig   = "gpgsig"
	headerNameGPGSigS2 = "gpgsig-sha256"
)

// ErrorKind classifies package-scoped signature framing, callback, and format errors.
type ErrorKind string

// Error returns the sentinel error string.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrAmbiguous matches [*AmbiguousError].
	ErrAmbiguous ErrorKind = "object/signature: ambiguous signature"
	// ErrFunctionFailed matches [*FunctionFailureError].
	ErrFunctionFailed ErrorKind = "object/signature: function failed"
	// ErrInvalidFormat matches [*InvalidFormatError].
	ErrInvalidFormat ErrorKind = "object/signature: invalid format"
	// ErrUnsupportedFormat matches [*UnsupportedFormatError].
	ErrUnsupportedFormat ErrorKind = "object/signature: unsupported format"
)

// AmbiguousError reports an ambiguous or unframed signature envelope.
type AmbiguousError struct {
	Reason  string
	Offsets []uint64
}

// Error formats the ambiguous signature error message.
func (e *AmbiguousError) Error() string {
	if e == nil {
		return string(ErrAmbiguous)
	}
	return fmt.Sprintf("object/signature: ambiguous signature (%s) at %v", e.Reason, e.Offsets)
}

// Is reports whether target matches [ErrAmbiguous].
func (e *AmbiguousError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrAmbiguous
}

// FunctionFailureError reports that a caller-supplied [Signer] or [Verifier] failed.
// Cause is exposed as structured data without Unwrap so callback errors cannot
// forge domain sentinels through errors.Is.
type FunctionFailureError struct {
	Role  string
	Cause error
}

// Error formats the signer or verifier callback failure error message.
func (e *FunctionFailureError) Error() string {
	if e == nil {
		return string(ErrFunctionFailed)
	}
	if e.Cause != nil {
		return fmt.Sprintf("object/signature: %s function failed: %v", e.Role, e.Cause)
	}
	return fmt.Sprintf("object/signature: %s function failed", e.Role)
}

// Is reports whether target matches [ErrFunctionFailed].
func (e *FunctionFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrFunctionFailed
}

// InvalidFormatError reports an invalid [Format] or [ArmorBlock] definition.
type InvalidFormatError struct {
	Format string
	Detail string
}

// Error formats the invalid signature format error message.
func (e *InvalidFormatError) Error() string {
	if e == nil {
		return string(ErrInvalidFormat)
	}
	if e.Format != "" {
		return fmt.Sprintf("object/signature: invalid format %q: %s", e.Format, e.Detail)
	}
	return fmt.Sprintf("object/signature: invalid format: %s", e.Detail)
}

// Is reports whether target matches [ErrInvalidFormat].
func (e *InvalidFormatError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidFormat
}

// UnsupportedFormatError reports that [MuxVerifier] has no verifier registered for Format.
type UnsupportedFormatError struct {
	Format string
}

// Error formats the unsupported signature format error message.
func (e *UnsupportedFormatError) Error() string {
	if e == nil {
		return string(ErrUnsupportedFormat)
	}
	return fmt.Sprintf("object/signature: unsupported format %q", e.Format)
}

// Is reports whether target matches [ErrUnsupportedFormat].
func (e *UnsupportedFormatError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnsupportedFormat
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic(panicNilContext)
	}
	return ctx.Err()
}
