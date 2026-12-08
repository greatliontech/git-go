package gitignore

import "fmt"

// SourceKind classifies the rule source tier that supplied an ignore pattern or
// diagnostic.
type SourceKind uint8

const (
	// SourceInline identifies caller-supplied inline ignore patterns.
	SourceInline SourceKind = iota + 1
	// SourceTree identifies an in-tree .gitignore rule source.
	SourceTree
	// SourceLocal identifies repository-local ignore rules (such as info/exclude).
	SourceLocal
	// SourceUser identifies user-scoped ignore rules.
	SourceUser
	// SourceExternal identifies an explicitly supplied external ignore file or source.
	SourceExternal
)

// Valid reports whether k is a recognized non-zero [SourceKind].
func (k SourceKind) Valid() bool {
	return k >= SourceInline && k <= SourceExternal
}

// String returns the canonical name of k.
func (k SourceKind) String() string {
	switch k {
	case 0:
		return "unset"
	case SourceInline:
		return "inline"
	case SourceTree:
		return "tree"
	case SourceLocal:
		return "local"
	case SourceUser:
		return "user"
	case SourceExternal:
		return "external"
	default:
		return fmt.Sprintf("SourceKind(%d)", uint8(k))
	}
}

// Origin identifies the deciding ignore rule for a path query, including a
// winning '!' inclusion rule.
type Origin struct {
	// Kind classifies the source tier of the deciding rule.
	Kind SourceKind
	// Source is the rule file path (such as ".gitignore", "a/.gitignore",
	// "info/exclude", or an external file path) or inline source label.
	Source string
	// Line is the one-based physical line number for file or blob sources, or
	// the one-based slice entry position for inline pattern sources.
	Line int
	// Pattern is the trimmed deciding pattern text, retaining any leading '!'
	// negation prefix and trailing '/' directory-only suffix.
	Pattern string
	// Negative reports whether the deciding pattern was an '!' inclusion rule.
	Negative bool
}

// IsZero reports whether o is the zero [Origin].
func (o Origin) IsZero() bool {
	return o == Origin{}
}

// DiagnosticKind classifies non-fatal rule diagnostics collected while
// evaluating ignore sources.
type DiagnosticKind uint8

const (
	// DiagOversizedSource reports that an in-tree ignore source exceeded
	// [MaxIgnoreSourceSize] and was skipped without contributing patterns.
	DiagOversizedSource DiagnosticKind = 1
)

// Valid reports whether k is a recognized non-zero [DiagnosticKind].
func (k DiagnosticKind) Valid() bool {
	return k == DiagOversizedSource
}

// String returns the canonical name of k.
func (k DiagnosticKind) String() string {
	switch k {
	case 0:
		return "unset"
	case DiagOversizedSource:
		return "oversized-source"
	default:
		return fmt.Sprintf("DiagnosticKind(%d)", uint8(k))
	}
}

// Diagnostic describes a structured non-fatal condition observed while loading
// ignore rule sources.
type Diagnostic struct {
	Kind       DiagnosticKind
	SourceKind SourceKind
	Source     string
	Size       int64
	Limit      int64
}
