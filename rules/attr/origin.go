package attr

import "fmt"

// SourceKind classifies the origin tier of an attribute rule source.
type SourceKind uint8

const (
	// SourceBuiltin identifies the built-in lowest-precedence attribute rules
	// (such as `[attr]binary -diff -merge -text`).
	SourceBuiltin SourceKind = iota + 1
	// SourceSystem identifies a system-wide attributes source.
	SourceSystem
	// SourceUser identifies a user-level attributes source.
	SourceUser
	// SourceTree identifies an in-tree `.gitattributes` file or blob.
	SourceTree
	// SourceLocal identifies a repository-local attributes source (`info/attributes`).
	SourceLocal
	// SourceInline identifies caller-supplied inline attribute bytes.
	SourceInline
)

// Valid reports whether k is a recognized non-zero [SourceKind].
func (k SourceKind) Valid() bool {
	return k >= SourceBuiltin && k <= SourceInline
}

// String returns a human-readable name for k.
func (k SourceKind) String() string {
	switch k {
	case 0:
		return "unset"
	case SourceBuiltin:
		return "builtin"
	case SourceSystem:
		return "system"
	case SourceUser:
		return "user"
	case SourceTree:
		return "tree"
	case SourceLocal:
		return "local"
	case SourceInline:
		return "inline"
	default:
		return fmt.Sprintf("SourceKind(%d)", uint8(k))
	}
}

// SimpleOrigin identifies a single rule or macro-definition line within an
// attribute source.
type SimpleOrigin struct {
	Kind    SourceKind
	Source  string
	Line    int
	Pattern string
}

// IsZero reports whether o is the zero [SimpleOrigin].
func (o SimpleOrigin) IsZero() bool {
	return o == (SimpleOrigin{})
}

// MacroStep records one macro expansion hop from an invoking rule or parent
// macro line to the winning `[attr]<name>` definition line.
type MacroStep struct {
	Name       string
	Invocation SimpleOrigin
	Definition SimpleOrigin
}

// Origin identifies the deciding rule for an attribute answer, together with
// any `[attr]` macro invocation-to-definition chain when the answer came from
// macro expansion.
type Origin struct {
	Kind       SourceKind
	Source     string
	Line       int
	Pattern    string
	MacroChain []MacroStep
}

// IsZero reports whether o carries no deciding rule origin.
func (o Origin) IsZero() bool {
	return o.Kind == 0 && o.Source == "" && o.Line == 0 && o.Pattern == "" && len(o.MacroChain) == 0
}

// DiagnosticKind classifies non-fatal source and line diagnostics emitted while
// loading and parsing attribute rules.
type DiagnosticKind uint8

const (
	// DiagOversizedSource indicates an attribute source of at least
	// [MaxAttrSourceSize] bytes that was skipped in full.
	DiagOversizedSource DiagnosticKind = iota + 1
	// DiagOversizedLine indicates a non-blank, non-comment attribute line of at
	// least [MaxAttrLineLength] bytes that was skipped.
	DiagOversizedLine
	// DiagInvalidName indicates a rule or macro line skipped due to an invalid
	// or reserved `builtin_*` attribute or macro name.
	DiagInvalidName
	// DiagMacroDisallowed indicates a `[attr]` macro definition skipped because
	// the source does not permit macro definitions (such as a subdirectory
	// `.gitattributes` file).
	DiagMacroDisallowed
	// DiagNegativePattern indicates a rule line skipped because its pattern
	// starts with an unescaped `!`.
	DiagNegativePattern
)

// Valid reports whether k is a recognized [DiagnosticKind].
func (k DiagnosticKind) Valid() bool {
	return k >= DiagOversizedSource && k <= DiagNegativePattern
}

// String returns a human-readable name for k.
func (k DiagnosticKind) String() string {
	switch k {
	case 0:
		return "unset"
	case DiagOversizedSource:
		return "oversized-source"
	case DiagOversizedLine:
		return "oversized-line"
	case DiagInvalidName:
		return "invalid-name"
	case DiagMacroDisallowed:
		return "macro-disallowed"
	case DiagNegativePattern:
		return "negative-pattern"
	default:
		return fmt.Sprintf("DiagnosticKind(%d)", uint8(k))
	}
}

// Diagnostic reports a structured, non-fatal source or line skip recorded
// during attribute evaluation.
type Diagnostic struct {
	Kind       DiagnosticKind
	SourceKind SourceKind
	Source     string
	Line       int
	Detail     string
}
