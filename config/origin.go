package config

// Scope identifies the configuration precedence tier.
type Scope uint8

const (
	// ScopeUnknown indicates an unspecified configuration scope.
	ScopeUnknown Scope = iota
	// ScopeSystem identifies system-wide configuration.
	ScopeSystem
	// ScopeGlobal identifies user-level global configuration.
	ScopeGlobal
	// ScopeLocal identifies repository-local configuration.
	ScopeLocal
	// ScopeWorktree identifies per-worktree configuration.
	ScopeWorktree
)

// String returns the canonical scope name ("system", "global", "local",
// "worktree", or "unknown").
func (s Scope) String() string {
	switch s {
	case ScopeSystem:
		return "system"
	case ScopeGlobal:
		return "global"
	case ScopeLocal:
		return "local"
	case ScopeWorktree:
		return "worktree"
	default:
		return "unknown"
	}
}

// IsProtectedScope reports whether s is one of the scopes trusted for protected
// settings (system or global).
func (s Scope) IsProtectedScope() bool {
	return s == ScopeSystem || s == ScopeGlobal
}

// OriginKind identifies the backing kind of a configuration source.
type OriginKind uint8

const (
	// OriginKindUnknown indicates an unspecified configuration source kind.
	OriginKindUnknown OriginKind = iota
	// OriginKindFile identifies a filesystem-backed configuration file.
	OriginKindFile
	// OriginKindBlob identifies an object-store blob configuration source.
	OriginKindBlob
	// OriginKindValue identifies an in-memory value configuration source.
	OriginKindValue
)

// String returns the human-readable origin kind name ("file", "blob", "value",
// or "unknown").
func (k OriginKind) String() string {
	switch k {
	case OriginKindFile:
		return "file"
	case OriginKindBlob:
		return "blob"
	case OriginKindValue:
		return "value"
	default:
		return "unknown"
	}
}

// Origin records a configuration setting's scope, source kind, source identity,
// and 1-based physical line number when available.
type Origin struct {
	Scope Scope
	Kind  OriginKind
	Name  string
	Line  int
}

// HasLine reports whether o carries a physical line number (Line > 0).
func (o Origin) HasLine() bool {
	return o.Line > 0
}

// WithLine returns a copy of o with Line set to line.
func (o Origin) WithLine(line int) Origin {
	o.Line = line
	return o
}

// WithoutLine returns a copy of o with line information cleared (Line = 0).
func (o Origin) WithoutLine() Origin {
	o.Line = 0
	return o
}

// Entry represents a single decoded configuration setting and its origin.
//
// When Valueless is true, the setting was written without an '=' sign (an
// implicit boolean true for boolean conversions, and treated as "" by
// value-pattern matching). When Valueless is false and Value is "", the setting
// had an explicit '=' with an empty string value.
type Entry struct {
	Key       Key
	Value     string
	Valueless bool
	Origin    Origin
}

// Source represents an ordered sequence of configuration settings from one
// source.
type Source struct {
	Origin  Origin
	Entries []Entry
}

// NewValueSource constructs an in-memory value Source with the given scope,
// source identity name, and entries without requiring a filesystem or wire
// bytes.
func NewValueSource(scope Scope, name string, entries ...Entry) (Source, error) {
	baseOrigin := Origin{
		Scope: scope,
		Kind:  OriginKindValue,
		Name:  name,
		Line:  0,
	}
	cloned := make([]Entry, len(entries))
	for i, e := range entries {
		k, err := e.Key.Validate()
		if err != nil {
			return Source{}, err
		}
		if !e.Valueless && stringsIndexByteZero(e.Value) {
			return Source{}, &InvalidEditError{Reason: "entry value contains NUL byte"}
		}
		e.Key = k
		if e.Valueless {
			e.Value = ""
		}
		e.Origin = baseOrigin
		cloned[i] = e
	}
	return Source{
		Origin:  baseOrigin,
		Entries: cloned,
	}, nil
}

// Clone returns a deep copy of s.
func (s Source) Clone() Source {
	out := Source{
		Origin: s.Origin,
	}
	if s.Entries != nil {
		out.Entries = make([]Entry, len(s.Entries))
		copy(out.Entries, s.Entries)
	}
	return out
}

func stringsIndexByteZero(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return true
		}
	}
	return false
}
