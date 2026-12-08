// Package patchmail implements RFC 2822 and RFC 2047 patch-mail generation
// (format-patch), mailbox splitting and foreign-patch conversion (mbox,
// mboxrd, maildir, StGit, Mercurial), mailinfo extraction, and am patch-series
// application across worktrees and bare stores. Patch-series application runs
// against an explicit [Target], while formatting and mailbox helpers accept
// narrow readers and typed options without reading ambient configuration or OS
// globals.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], [ForStores], and [ForComputational]:
//     build a [Target] for applying patch series to a worktree, repository,
//     bare stores, or in-memory computation.
//   - [FormatPatch], [DefaultFormatPatchOptions], and [WriteFiles]: generate
//     formatted patch emails from commit ranges and write numbered patch files.
//   - [ReadMails], [SplitMbox], [SplitMaildir], and [ParseMailInfo]: split
//     mailboxes, convert foreign formats ([ConvertHg], [ConvertStGit],
//     [ConvertStGitSeries]), and extract commit metadata and diffs.
//   - [Run], [Continue], [Skip], [Abort], [Quit], and [ShowPending]: apply a
//     patch-mail series and drive conflict recovery.
package patchmail

import "fmt"

// ErrorKind classifies `porcelain/patchmail` errors.
type ErrorKind string

// String returns the string representation of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidMailOptions indicates invalid or mutually incompatible patch-mail
	// generation, reading, or `am` options.
	ErrInvalidMailOptions ErrorKind = "patchmail: invalid mail options"
	// ErrMalformedPatchMail indicates unrecognized mailbox syntax, corrupt `mbox`
	// framing without bare permission, missing mail authorship, malformed foreign
	// headers/dates, or NUL bytes in extracted mail headers.
	ErrMalformedPatchMail ErrorKind = "patchmail: malformed patch mail"
	// ErrEncodingFailure indicates an unsupported character set or invalid byte
	// sequence during requested metadata/message recoding.
	ErrEncodingFailure ErrorKind = "patchmail: encoding failure"
)

// InvalidMailOptionsError reports invalid options passed to a `patchmail`
// operation.
type InvalidMailOptionsError struct {
	Operation string
	Option    string
	Value     string
	Reason    string
	Cause     error
}

// Kind returns [ErrInvalidMailOptions].
func (e *InvalidMailOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidMailOptions
}

// Error returns a formatted description of the invalid mail options error.
func (e *InvalidMailOptionsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Option != "" && e.Value != "" {
		return fmt.Sprintf("%s: %s=%q: %s", ErrInvalidMailOptions, e.Option, e.Value, e.Reason)
	}
	if e.Option != "" {
		return fmt.Sprintf("%s: %s: %s", ErrInvalidMailOptions, e.Option, e.Reason)
	}
	return fmt.Sprintf("%s: %s", ErrInvalidMailOptions, e.Reason)
}

// Is reports whether target matches [ErrInvalidMailOptions].
func (e *InvalidMailOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidMailOptions
}

// Unwrap returns the underlying cause, if any.
func (e *InvalidMailOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// MalformedPatchMailError reports malformed mailbox, foreign-patch, authorship,
// or MIME header syntax.
type MalformedPatchMailError struct {
	Source         string
	Line           int
	MessageOrdinal int
	Offending      []byte
	Reason         string
	Cause          error
}

// Kind returns [ErrMalformedPatchMail].
func (e *MalformedPatchMailError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrMalformedPatchMail
}

// Error returns a formatted description of the malformed patch-mail error.
func (e *MalformedPatchMailError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Source != "" && e.Line > 0 {
		return fmt.Sprintf("%s (%s:%d): %s", ErrMalformedPatchMail, e.Source, e.Line, e.Reason)
	}
	if e.MessageOrdinal > 0 {
		return fmt.Sprintf("%s (mail #%d): %s", ErrMalformedPatchMail, e.MessageOrdinal, e.Reason)
	}
	return fmt.Sprintf("%s: %s", ErrMalformedPatchMail, e.Reason)
}

// Is reports whether target matches [ErrMalformedPatchMail].
func (e *MalformedPatchMailError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrMalformedPatchMail
}

// Unwrap returns the underlying cause, if any.
func (e *MalformedPatchMailError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// EncodingFailureError reports a failed character-encoding conversion with
// message ordinal, source charset, and target encoding.
type EncodingFailureError struct {
	MessageOrdinal int
	Charset        string
	TargetEncoding string
	Reason         string
	Cause          error
}

// Kind returns [ErrEncodingFailure].
func (e *EncodingFailureError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrEncodingFailure
}

// Error returns a formatted description of the encoding failure.
func (e *EncodingFailureError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s (mail #%d, %s -> %s): %s", ErrEncodingFailure, e.MessageOrdinal, e.Charset, e.TargetEncoding, e.Reason)
}

// Is reports whether target matches [ErrEncodingFailure].
func (e *EncodingFailureError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrEncodingFailure
}

// Unwrap returns the underlying cause, if any.
func (e *EncodingFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// AMOperationError wraps an operational `am` failure with execution phase and
// 1-based message ordinal metadata while delegating `errors.Is` and `errors.As`
// classification directly to its underlying `Cause`.
type AMOperationError struct {
	Operation      string
	Phase          string
	MessageOrdinal int
	Cause          error
}

// Error returns a formatted description of the `am` failure including phase and
// message ordinal when known.
func (e *AMOperationError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.MessageOrdinal > 0 {
		return fmt.Sprintf("patchmail: %s (%s, mail #%d): %v", e.Operation, e.Phase, e.MessageOrdinal, e.Cause)
	}
	return fmt.Sprintf("patchmail: %s (%s): %v", e.Operation, e.Phase, e.Cause)
}

// Unwrap returns the underlying cause so callers match domain sentinels and
// structured errors directly via `errors.Is` and `errors.As`.
func (e *AMOperationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
