package index

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// Stage is the merge stage number (0..3) of an index entry.
type Stage uint8

const (
	// StageMerged (0) is the stage of a settled, non-conflicted entry.
	StageMerged Stage = 0
	// StageBase (1) is the common ancestor stage of a conflicted path.
	StageBase Stage = 1
	// StageOurs (2) is the current/target ("ours") stage of a conflicted path.
	StageOurs Stage = 2
	// StageTheirs (3) is the incoming/source ("theirs") stage of a conflicted path.
	StageTheirs Stage = 3
)

// Valid reports whether s is in the valid range 0..3.
func (s Stage) Valid() bool {
	return s <= StageTheirs
}

// IsConflict reports whether s is one of the conflict stages 1..3.
func (s Stage) IsConflict() bool {
	return s >= StageBase && s <= StageTheirs
}

// String returns a human-readable stage label.
func (s Stage) String() string {
	switch s {
	case StageMerged:
		return "0 (merged)"
	case StageBase:
		return "1 (base)"
	case StageOurs:
		return "2 (ours)"
	case StageTheirs:
		return "3 (theirs)"
	default:
		return fmt.Sprintf("%d (invalid)", uint8(s))
	}
}

// Flags holds the per-entry index flags.
type Flags struct {
	AssumeValid  bool
	IntentToAdd  bool
	SkipWorktree bool
}

// Stat holds the 32-bit stat fingerprint fields cached on an index entry.
type Stat struct {
	CTimeSec  uint32
	CTimeNsec uint32
	MTimeSec  uint32
	MTimeNsec uint32
	Dev       uint32
	Ino       uint32
	UID       uint32
	GID       uint32
	Size      uint32
}

// StatIsZero reports whether st is the all-zero absent fingerprint.
func StatIsZero(st Stat) bool {
	return st == Stat{}
}

// Entry is one item of an [*Index].
type Entry struct {
	Path  string
	Mode  object.Mode
	ID    object.ID
	Stage Stage
	Flags Flags
	Stat  Stat
}

// EntryValidator is an optional policy hook for validating index entries beyond
// mandatory structural invariants.
type EntryValidator interface {
	ValidateEntry(path string, mode object.Mode, stage Stage) error
}

// EntryValidatorFunc adapts an ordinary function to [EntryValidator].
type EntryValidatorFunc func(path string, mode object.Mode, stage Stage) error

// ValidateEntry implements [EntryValidator].
func (f EntryValidatorFunc) ValidateEntry(path string, mode object.Mode, stage Stage) error {
	if f == nil {
		return nil
	}
	return f(path, mode, stage)
}

// ValidateEntryPath checks mandatory structural path invariants:
// non-empty, no NUL byte, no leading `/`, no trailing `/` (unless
// allowTrailingSlash is true for a `040000` sparse-directory entry), no empty
// `//` segment, and no `.` or `..` segment.
func ValidateEntryPath(path string, allowTrailingSlash bool) error {
	if path == "" {
		return &InvalidEntryError{Path: path, Reason: "empty entry path"}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return &InvalidEntryError{Path: path, Reason: "entry path contains NUL byte"}
	}
	if path[0] == '/' {
		return &InvalidEntryError{Path: path, Reason: "entry path has leading slash"}
	}
	check := path
	if strings.HasSuffix(check, "/") {
		if !allowTrailingSlash {
			return &InvalidEntryError{Path: path, Reason: "entry path has trailing slash"}
		}
		check = check[:len(check)-1]
		if check == "" {
			return &InvalidEntryError{Path: path, Reason: "entry path is root slash"}
		}
	}
	for rest := check; ; {
		var seg string
		idx := strings.IndexByte(rest, '/')
		if idx == 0 {
			return &InvalidEntryError{Path: path, Reason: "entry path contains empty segment"}
		}
		if idx > 0 {
			seg, rest = rest[:idx], rest[idx+1:]
		} else {
			seg = rest
		}
		if seg == "." || seg == ".." {
			return &InvalidEntryError{Path: path, Reason: fmt.Sprintf("entry path contains %q segment", seg)}
		}
		if idx < 0 {
			break
		}
	}
	return nil
}

// ValidateEntryMode checks that mode is one of the leaf index modes (`100644`,
// `100755`, `120000`, `160000`), or `040000` when allowSparseDir is true.
func ValidateEntryMode(mode object.Mode, allowSparseDir bool) error {
	switch mode {
	case object.ModeRegular, object.ModeExecutable, object.ModeSymlink, object.ModeGitlink:
		return nil
	case object.ModeDir:
		if allowSparseDir {
			return nil
		}
		return &InvalidEntryError{Reason: "directory mode 040000 is only valid for sparse-directory entries"}
	default:
		return &InvalidEntryError{Reason: fmt.Sprintf("unsupported index entry mode %06o", uint32(mode))}
	}
}

// ValidateEntry validates all mandatory structural invariants of e against
// format, plus validator if non-nil.
func ValidateEntry(e Entry, format object.Format, allowSparseDir bool, validator EntryValidator) error {
	if !e.Stage.Valid() {
		return &InvalidEntryError{Path: e.Path, Stage: e.Stage, Reason: fmt.Sprintf("invalid stage %d", e.Stage)}
	}
	isSparseDir := allowSparseDir && e.Mode == object.ModeDir
	if err := ValidateEntryMode(e.Mode, allowSparseDir); err != nil {
		if ie, ok := err.(*InvalidEntryError); ok {
			ie.Path = e.Path
			ie.Stage = e.Stage
		}
		return err
	}
	if isSparseDir {
		if !e.Flags.SkipWorktree {
			return &InvalidEntryError{
				Path:   e.Path,
				Stage:  e.Stage,
				Reason: "sparse-directory entry (mode 040000) requires SkipWorktree flag",
			}
		}
		if e.Stage != StageMerged {
			return &InvalidEntryError{
				Path:   e.Path,
				Stage:  e.Stage,
				Reason: "sparse-directory entry (mode 040000) requires stage 0",
			}
		}
		if !strings.HasSuffix(e.Path, "/") {
			return &InvalidEntryError{
				Path:   e.Path,
				Stage:  e.Stage,
				Reason: "sparse-directory entry (mode 040000) path must end with '/'",
			}
		}
	}
	if err := ValidateEntryPath(e.Path, isSparseDir); err != nil {
		if ie, ok := err.(*InvalidEntryError); ok {
			ie.Stage = e.Stage
		}
		return err
	}
	if e.Flags.IntentToAdd && e.Stage != StageMerged {
		return &InvalidEntryError{
			Path:   e.Path,
			Stage:  e.Stage,
			Reason: "IntentToAdd flag is only valid at stage 0",
		}
	}
	if !e.ID.IsSet() || e.ID.IsAbsent() {
		return &InvalidEntryError{
			Path:   e.Path,
			Stage:  e.Stage,
			Reason: "entry object ID is zero",
		}
	}
	if format.Valid() && e.ID.Format() != format {
		return &InvalidEntryError{
			Path:   e.Path,
			Stage:  e.Stage,
			Reason: fmt.Sprintf("entry object ID format %v does not match index format %v", e.ID.Format(), format),
		}
	}
	if validator != nil {
		if err := validator.ValidateEntry(e.Path, e.Mode, e.Stage); err != nil {
			if _, ok := err.(*InvalidEntryError); ok {
				return err
			}
			return &InvalidEntryError{
				Path:   e.Path,
				Stage:  e.Stage,
				Reason: err.Error(),
				Err:    err,
			}
		}
	}
	return nil
}

// CompareEntryKey compares two `(path, stage)` keys in Git's canonical index
// entry order: unsigned byte-lexicographical path order first, then ascending
// stage number.
func CompareEntryKey(pathA string, stageA Stage, pathB string, stageB Stage) int {
	if c := strings.Compare(pathA, pathB); c != 0 {
		return c
	}
	return cmp.Compare(stageA, stageB)
}

// PathsConflictAsDirFile reports whether two entry paths cannot coexist in the
// same stage because one is a directory prefix of the other. Trailing slashes
// on sparse-directory paths are normalized before comparison.
func PathsConflictAsDirFile(a, b string) bool {
	na := strings.TrimSuffix(a, "/")
	nb := strings.TrimSuffix(b, "/")
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		// Equal after stripping trailing '/' means one is "dir/" and one is "dir" (or both are "dir/").
		return a != b
	}
	if len(na) > len(nb) {
		na, nb = nb, na
	}
	return strings.HasPrefix(nb, na) && nb[len(na)] == '/'
}

// EntryEqualLogical reports whether a and b have identical logical entry fields
// (`Path`, `Stage`, `Mode`, `ID`, and `Flags`), ignoring `Stat`.
func EntryEqualLogical(a, b Entry) bool {
	return a.Path == b.Path &&
		a.Stage == b.Stage &&
		a.Mode == b.Mode &&
		a.ID == b.ID &&
		a.Flags == b.Flags
}

// EntryEqualValue reports whether a and b have identical logical fields and
// identical cached `Stat` fingerprints.
func EntryEqualValue(a, b Entry) bool {
	return EntryEqualLogical(a, b) && a.Stat == b.Stat
}
