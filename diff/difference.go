// Package diff implements structural tree comparison, path selection,
// content-similarity rename and copy detection, and rewrite breaking over Git
// tree and object values. Use diff directly for streaming or materialized tree
// comparisons and rename detection; for line-level text diffs, unified or stat
// patch formatting, or patch application, compose with diff/lines,
// diff/content, and diff/patch, or use porcelain/diff for repository-level
// diffs.
//
// # Start Here
//
//   - [WalkTrees] and [Trees]: stream or collect structural differences
//     between two Git trees as [TreeDifference] records configured via
//     [TreeWalkOptions] and [Shape].
//   - [TreeDifference], [Side], and [Status]: inspect added, deleted,
//     modified, type-changed, renamed, copied, or unmerged path pairs and their
//     object IDs and modes.
//   - [Selector], [MatcherSelector], and [MatchersSelector]: filter tree
//     traversal by path patterns while pruning irrelevant subtrees.
//   - [Detect], [BreakRewrites], and [MergeBroken]: pair renames and copies or
//     break full rewrites using [DetectionOptions], [BreakOptions], and
//     [DetectionReport].
//   - [ContentSource], [Scorer], and [DetectionPolicy]: supply blob content
//     ([EntryContentSource], [ReaderContentSource]), similarity scoring
//     ([NewGitScorer]), or custom detection policies ([GitDetectionPolicy]).
package diff

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
)

// Shape specifies how tree comparison traverses and emits directory entries.
type Shape uint8

const (
	// ShapeFilesOnly (default, git diff-tree -r) recursively expands changed
	// directories and yields only non-directory entries.
	ShapeFilesOnly Shape = iota
	// ShapeTopLevel (git diff-tree without -r) compares only root entries,
	// including directories, without reading descendants.
	ShapeTopLevel
	// ShapeDirectories (git diff-tree -r -t) recursively expands changed
	// directories and yields changed directory entries before their changed
	// descendants.
	ShapeDirectories
)

// Valid reports whether s is a defined comparison Shape.
func (s Shape) Valid() bool {
	switch s {
	case ShapeFilesOnly, ShapeTopLevel, ShapeDirectories:
		return true
	default:
		return false
	}
}

// String returns a human-readable name for s.
func (s Shape) String() string {
	switch s {
	case ShapeFilesOnly:
		return "files-only"
	case ShapeTopLevel:
		return "top-level"
	case ShapeDirectories:
		return "directories"
	default:
		return fmt.Sprintf("Shape(%d)", uint8(s))
	}
}

// Status is the single-character classification letter of a TreeDifference.
type Status byte

const (
	// StatusAdded ('A') indicates a path present only on the new side.
	StatusAdded Status = 'A'
	// StatusDeleted ('D') indicates a path present only on the old side.
	StatusDeleted Status = 'D'
	// StatusModified ('M') indicates a same-path pair with the same interpreted
	// file type and different IDs or interpreted modes.
	StatusModified Status = 'M'
	// StatusTypeChanged ('T') indicates a same-path pair with different
	// interpreted non-directory file types.
	StatusTypeChanged Status = 'T'
	// StatusRenamed ('R') indicates a paired movement consuming its old source.
	StatusRenamed Status = 'R'
	// StatusCopied ('C') indicates a paired copy retaining or reusing its old source.
	StatusCopied Status = 'C'
	// StatusBroken ('B') is the filter-level status for a same-path modification
	// carrying a retained rewrite score (matched by StatusBroken in StatusFilter).
	StatusBroken Status = 'B'
	// StatusUnmerged ('U') indicates an unmerged index pair.
	StatusUnmerged Status = 'U'
	// StatusUnknown ('X') indicates a pair without a change (omitted from resolved
	// output).
	StatusUnknown Status = 'X'
)

// String returns the single-letter ASCII string for s.
func (s Status) String() string {
	if s == 0 {
		return ""
	}
	return string(byte(s))
}

// ValidStatusLetter reports whether b is a valid Git diff status letter
// ('A', 'D', 'M', 'T', 'R', 'C', 'B', 'U', 'X').
func ValidStatusLetter(b Status) bool {
	switch b {
	case StatusAdded, StatusDeleted, StatusModified, StatusTypeChanged,
		StatusRenamed, StatusCopied, StatusBroken, StatusUnmerged, StatusUnknown:
		return true
	default:
		return false
	}
}

// InterpretedMode normalizes a stored tree entry mode to Git's interpreted
// comparison mode: 100644 (regular, including 100664), 100755 (executable),
// 120000 (symlink), 040000 (directory), or 160000 (gitlink/submodule).
func InterpretedMode(mode object.Mode) (object.Mode, bool) {
	switch mode {
	case object.ModeRegular, object.ModeDeprecatedGroupWritable:
		return object.ModeRegular, true
	case object.ModeExecutable:
		return object.ModeExecutable, true
	case object.ModeSymlink:
		return object.ModeSymlink, true
	case object.ModeDir:
		return object.ModeDir, true
	case object.ModeGitlink:
		return object.ModeGitlink, true
	default:
		return 0, false
	}
}

// IsRegularOrExecutableMode reports whether mode is a regular or executable
// file mode (100644, 100664, or 100755).
func IsRegularOrExecutableMode(mode object.Mode) bool {
	switch mode {
	case object.ModeRegular, object.ModeDeprecatedGroupWritable, object.ModeExecutable:
		return true
	default:
		return false
	}
}

// IsBlobEntryMode reports whether mode represents a blob entry (regular,
// group-writable regular, executable, or symbolic link).
func IsBlobEntryMode(mode object.Mode) bool {
	switch mode {
	case object.ModeRegular, object.ModeDeprecatedGroupWritable, object.ModeExecutable, object.ModeSymlink:
		return true
	default:
		return false
	}
}

// SameInterpretedFileType reports whether oldMode and newMode have the same
// interpreted file type for modification ('M') vs type-change ('T')
// classification, where regular and executable files count as a single type.
func SameInterpretedFileType(oldMode, newMode object.Mode) bool {
	if IsRegularOrExecutableMode(oldMode) && IsRegularOrExecutableMode(newMode) {
		return true
	}
	oldInterp, ok1 := InterpretedMode(oldMode)
	newInterp, ok2 := InterpretedMode(newMode)
	return ok1 && ok2 && oldInterp == newInterp
}

// EntryProvenance records the original stored entry name, raw mode, and
// file/directory replacement origin behind an interpreted Side.
type EntryProvenance struct {
	// Available is true when original entry provenance is known (e.g., from
	// structural tree walk) and false when reconstructed from wire input that
	// omitted it.
	Available bool
	// EntryName is the single tree-entry component name on its parent tree.
	EntryName string
	// StoredMode is the unnormalized mode stored in the tree entry (e.g.,
	// 0100664 vs 0100644).
	StoredMode object.Mode
	// FromReplacement is true when this difference was emitted by expanding a
	// directory/non-directory replacement at ReplacementRootPath.
	FromReplacement bool
	// ReplacementRootPath is the tree path where the directory/non-directory
	// replacement occurred when FromReplacement is true.
	ReplacementRootPath string
}

// Side represents one side (Old or New) of a TreeDifference.
type Side struct {
	// Present is true when the side exists and false when absent.
	Present bool
	// Path is the root-relative tree path of this side.
	Path string
	// Mode is the interpreted mode (100644, 100755, 120000, 040000, or 160000)
	// when Present is true, or 0 when absent.
	Mode object.Mode
	// ID is the entry's object ID when Present is true, or unset/zero when absent.
	ID object.ID
	// Entry is the underlying domain object.Entry when available.
	Entry object.Entry
	// Provenance holds the original entry metadata when known.
	Provenance EntryProvenance
}

// DetectionPass identifies a pairing pass within a detection policy.
type DetectionPass string

const (
	// PassExact is the ID-equality exact pass.
	PassExact DetectionPass = "exact"
	// PassBasename is the same-basename similarity pass.
	PassBasename DetectionPass = "basename"
	// PassSimilarity is the exhaustive inexact similarity matrix pass.
	PassSimilarity DetectionPass = "similarity"
	// PassCustom is a caller-supplied custom pairing pass.
	PassCustom DetectionPass = "custom"
)

// PairEvidence records the occurrence identities, side facts, score, pass, and
// consumption semantics supporting a single reported rename or copy pairing.
type PairEvidence struct {
	PolicyName        string
	Pass              DetectionPass
	SourceIndex       int
	FromCopyInventory bool
	DestinationIndex  int
	Source            Side
	Destination       Side
	Score             Score
	SourceConsumed    bool
}

// TreeDifference represents one structural or post-detection tree difference.
type TreeDifference struct {
	// Path is the destination/new path for additions, modifications, renames,
	// and copies, or the old path for deletions.
	Path string
	// Old and New hold the two sides of the difference.
	Old Side
	New Side
	// Status is the assigned difference status letter ('A', 'D', 'M', 'T',
	// 'R', 'C', 'B', 'U', 'X').
	Status Status
	// Score holds the similarity score (for 'R'/'C') or retained rewrite
	// deletion score (for rejoined modifications when >= mergeMinimum).
	Score Score
	// BrokenPair is true when this difference is a broken deletion or addition half
	// produced by BreakRewrites.
	BrokenPair bool
	// Evidence holds optional detection pairing provenance when this difference was
	// produced by Detect.
	Evidence *PairEvidence
}

// EffectivePath returns the destination/new path for renames, copies,
// additions, and modifications, or the old path for deletions.
func EffectivePath(d TreeDifference) string {
	if d.New.Present && d.New.Path != "" {
		return d.New.Path
	}
	if d.Path != "" {
		return d.Path
	}
	return d.Old.Path
}

// ComputeStructuralStatus classifies an unpaired TreeDifference from its Old
// and New sides into 'A', 'D', 'M', 'T', 'U', or 'X'.
func ComputeStructuralStatus(d TreeDifference) Status {
	if d.Status == StatusUnmerged || d.Status == StatusRenamed || d.Status == StatusCopied {
		return d.Status
	}
	if !d.Old.Present && d.New.Present {
		return StatusAdded
	}
	if d.Old.Present && !d.New.Present {
		return StatusDeleted
	}
	if !d.Old.Present && !d.New.Present {
		return StatusUnknown
	}
	oldMode, ok1 := InterpretedMode(d.Old.Mode)
	newMode, ok2 := InterpretedMode(d.New.Mode)
	if !ok1 {
		oldMode = d.Old.Mode
	}
	if !ok2 {
		newMode = d.New.Mode
	}
	if d.Old.ID.IsSet() && !d.Old.ID.IsAbsent() && d.Old.ID == d.New.ID && oldMode == newMode {
		return StatusUnknown
	}
	if SameInterpretedFileType(oldMode, newMode) {
		return StatusModified
	}
	return StatusTypeChanged
}

// FilterStatusLetter returns the status classification used when matching d
// against a StatusFilter, returning StatusBroken ('B') instead of
// StatusModified ('M') when a same-path modification carries a retained rewrite
// score.
func FilterStatusLetter(d TreeDifference) Status {
	st := d.Status
	if st == 0 {
		st = ComputeStructuralStatus(d)
	}
	if st == StatusModified && d.Score.Value > 0 {
		return StatusBroken
	}
	return st
}

// ValidateDiffFormatsAndIDs checks hash-format agreement across source (when
// implementing object.Formatter via UnwrapContentSourceAs), expectedFmt (when
// valid), and all present sides in diffs, and verifies that every non-gitlink,
// non-unmerged, non-unknown present side has a non-absent ID, an inline
// Side.Entry object, or a non-object-ID-bound ContentSource.
func ValidateDiffFormatsAndIDs(diffs []TreeDifference, source ContentSource, expectedFmt object.Format) error {
	checkFormat := func(f object.Format) error {
		if !f.Valid() {
			return nil
		}
		if !expectedFmt.Valid() {
			expectedFmt = f
			return nil
		}
		if f != expectedFmt {
			return &object.FormatMismatchError{
				Expected: expectedFmt,
				Actual:   f,
			}
		}
		return nil
	}
	if source != nil {
		if fmter, ok := UnwrapContentSourceAs[object.Formatter](source); ok {
			if err := checkFormat(fmter.Format()); err != nil {
				return err
			}
		}
	}
	for _, d := range diffs {
		if d.Old.Present {
			if err := checkFormat(d.Old.ID.Format()); err != nil {
				return err
			}
			if d.Old.Entry != nil {
				if err := checkFormat(d.Old.Entry.Format()); err != nil {
					return err
				}
			}
		}
		if d.New.Present {
			if err := checkFormat(d.New.ID.Format()); err != nil {
				return err
			}
			if d.New.Entry != nil {
				if err := checkFormat(d.New.Entry.Format()); err != nil {
					return err
				}
			}
		}
	}

	requireID := source == nil
	if !requireID {
		if req, ok := UnwrapContentSourceAs[objectIDRequirer](source); ok && req.requiresObjectID() {
			requireID = true
		}
	}
	if !requireID {
		return nil
	}

	for _, d := range diffs {
		if d.Status == StatusUnknown || d.Status == StatusUnmerged {
			continue
		}
		for _, side := range []Side{d.Old, d.New} {
			if !side.Present || side.Mode == object.ModeGitlink {
				continue
			}
			hasInlineObj := false
			if side.Entry != nil {
				_, hasInlineObj = side.Entry.Object()
			}
			if side.ID.IsAbsent() && !hasInlineObj {
				return &object.InvalidLookupArgumentError{
					ID: side.ID,
				}
			}
		}
	}
	return nil
}
