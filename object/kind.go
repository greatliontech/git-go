package object

import (
	"cmp"
	"math"
	"slices"
)

const (
	// KindInvalid is the zero-value invalid [Kind].
	KindInvalid Kind = 0
	// KindCommit identifies a Git commit object ("commit").
	KindCommit Kind = 1
	// KindTree identifies a Git directory tree object ("tree").
	KindTree Kind = 2
	// KindBlob identifies a Git file blob object ("blob").
	KindBlob Kind = 3
	// KindTag identifies an annotated Git tag object ("tag").
	KindTag Kind = 4
	// ModeRegular is the regular non-executable file mode (0100644).
	ModeRegular Mode = 0o100644
	// ModeDeprecatedGroupWritable is the legacy group-writable file mode (0100664),
	// normalized to [ModeRegular] when decoding historical tree entries.
	ModeDeprecatedGroupWritable Mode = 0o100664
	// ModeExecutable is the regular executable file mode (0100755).
	ModeExecutable Mode = 0o100755
	// ModeSymlink is the symbolic link entry mode (0120000).
	ModeSymlink Mode = 0o120000
	// ModeDir is the subdirectory tree entry mode (0040000).
	ModeDir Mode = 0o040000
	// ModeGitlink is the submodule commit link entry mode (0160000).
	ModeGitlink Mode = 0o160000
)

var kindNames = [...]string{"unknown", "commit", "tree", "blob", "tag", "unknown"}

type (
	// Kind classifies a Git object ([KindCommit], [KindTree], [KindBlob], or [KindTag]).
	Kind uint8
	// Mode is the POSIX-style octal file mode recorded on tree and index entries.
	Mode uint32
)

// Valid reports whether k is one of [KindCommit], [KindTree], [KindBlob], or [KindTag].
func (k Kind) Valid() bool { return k >= KindCommit && k <= KindTag }

// String returns the canonical wire name of k ("commit", "tree", "blob", "tag", or "unknown").
func (k Kind) String() string { return kindNames[min(uint(k), 5)] }

// ValidateKind returns [*InvalidKindError] if !k.Valid().
func ValidateKind(k Kind) error {
	if !k.Valid() {
		return &InvalidKindError{Kind: k}
	}
	return nil
}

// ParseKind parses a canonical Git object kind name ("commit", "tree", "blob", or "tag").
func ParseKind(name string) (Kind, error) {
	if i := slices.Index(kindNames[1:5], name); i >= 0 {
		return Kind(i + 1), nil
	}
	return 0, &InvalidKindError{Kind: KindInvalid}
}

func normalizeMode(m Mode) (Mode, bool) {
	if m == ModeDeprecatedGroupWritable {
		return ModeRegular, true
	}
	if m.Valid() {
		return m, true
	}
	return 0, false
}

// TargetKind returns the Git object [Kind] ([KindTree] or [KindBlob]) referenced
// by a non-gitlink entry of mode m, or ([KindInvalid], false) for [ModeGitlink]
// or invalid modes.
func (m Mode) TargetKind() (Kind, bool) {
	if norm, ok := normalizeMode(m); ok && norm != ModeGitlink {
		if norm == ModeDir {
			return KindTree, true
		}
		return KindBlob, true
	}
	return KindInvalid, false
}
func parseModeAt(octal []byte, offset uint64) (Mode, bool, error) {
	if len(octal) == 0 {
		return 0, false, &MalformedObjectError{Field: "mode", Offset: offset}
	}
	var raw uint64
	for _, b := range octal {
		if b < '0' || b > '7' {
			return 0, false, &MalformedObjectError{Field: "mode", Offset: offset}
		}
		raw = (raw << 3) | uint64(b-'0')
		if raw > math.MaxUint32 {
			return 0, false, &MalformedObjectError{Field: "mode", Offset: offset}
		}
	}
	if norm, ok := normalizeMode(Mode(raw)); ok {
		return norm, octal[0] == '0' || Mode(raw) == ModeDeprecatedGroupWritable, nil
	}
	return 0, false, &MalformedObjectError{Field: "mode", Offset: offset}
}

func parseMode(octal []byte) (Mode, bool, error) {
	return parseModeAt(octal, 0)
}

// Valid reports whether m is one of the canonical Git entry modes ([ModeDir],
// [ModeRegular], [ModeExecutable], [ModeSymlink], or [ModeGitlink]).
func (m Mode) Valid() bool {
	return m == ModeDir || m == ModeRegular || m == ModeExecutable || m == ModeSymlink || m == ModeGitlink
}

// OctalText formats m as its canonical unpadded octal wire string (such as
// "40000" or "100644"), or returns "" when !m.Valid().
func (m Mode) OctalText() string {
	switch m {
	case ModeDir:
		return "40000"
	case ModeRegular:
		return "100644"
	case ModeExecutable:
		return "100755"
	case ModeSymlink:
		return "120000"
	case ModeGitlink:
		return "160000"
	default:
		return ""
	}
}

// String returns m.OctalText(), or "unknown" when !m.Valid().
func (m Mode) String() string { return cmp.Or(m.OctalText(), "unknown") }
