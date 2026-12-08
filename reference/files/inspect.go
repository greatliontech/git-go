package files

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
)

// PhysicalEntryKind classifies a filesystem entry discovered during physical
// loose-reference directory inspection.
type PhysicalEntryKind uint8

const (
	// PhysicalEntryRegular identifies a regular loose-reference file.
	PhysicalEntryRegular PhysicalEntryKind = 1
	// PhysicalEntrySymlink identifies a symbolic link loose-reference entry.
	PhysicalEntrySymlink PhysicalEntryKind = 2
	// PhysicalEntryOther identifies any non-regular, non-symlink entry (such as a FIFO or socket).
	PhysicalEntryOther PhysicalEntryKind = 3
)

// String returns a human-readable name for k.
func (k PhysicalEntryKind) String() string {
	switch k {
	case PhysicalEntryRegular:
		return "regular"
	case PhysicalEntrySymlink:
		return "symlink"
	case PhysicalEntryOther:
		return "other"
	default:
		return fmt.Sprintf("PhysicalEntryKind(%d)", uint8(k))
	}
}

// LoosePhysicalEntry describes one physical loose-reference tree entry visited
// by [PhysicalInspector.WalkPhysical].
type LoosePhysicalEntry struct {
	RelPath              string
	Kind                 PhysicalEntryKind
	ModeString           string
	Data                 []byte
	LinkText             string
	SymlinkTarget        string
	UnresolvableDetail   string
	UnresolvableEvidence []byte
}

// PackedPhysicalFile describes the physical packed-refs file visited by
// [PhysicalInspector.WalkPhysical].
type PackedPhysicalFile struct {
	Regular    bool
	ModeString string
	Data       []byte
}

// PhysicalVisitor receives streaming callbacks during a physical loose/packed
// reference layout walk. Any nil callback field is skipped by the inspector.
type PhysicalVisitor struct {
	OnStart       func(format object.Format, verifyRefName func(name string, packed bool) bool)
	OnExamined    func(relPath string)
	OnUnexamined  func(relPath string)
	OnRootRegular func(relPath string, data []byte)
	OnLooseEntry  func(entry LoosePhysicalEntry)
	OnPackedRefs  func(packed PackedPhysicalFile)
}

// PhysicalInspector is optionally implemented by files-backed reference stores
// that can stream their raw on-disk loose and packed-refs entries for forensic
// verification without coupling the store to a diagnostic engine.
type PhysicalInspector interface {
	WalkPhysical(ctx context.Context, visit *PhysicalVisitor) error
}
