package index

import (
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// ResolveUndoStage holds the saved mode and object ID for one conflict stage
// (1, 2, or 3) in a `REUC` resolution record. A zero Mode indicates that the
// stage was absent.
type ResolveUndoStage struct {
	Mode object.Mode
	ID   object.ID
}

// ResolveUndoEntry holds the saved conflict stages (1..3) for a path whose
// conflict was resolved or removed.
type ResolveUndoEntry struct {
	Path   string
	Stages [3]ResolveUndoStage
}

// ValidateResolveUndoEntry checks that r has a valid non-empty entry path and
// at least one valid conflict stage matching format.
func ValidateResolveUndoEntry(r ResolveUndoEntry, format object.Format, validator EntryValidator) error {
	if err := ValidateEntryPath(r.Path, false); err != nil {
		return err
	}
	hasAny := false
	for i, st := range r.Stages {
		stageNum := Stage(i + 1)
		if st.Mode == 0 {
			if st.ID.IsSet() && !st.ID.IsAbsent() {
				return &InvalidEntryError{
					Path:   r.Path,
					Stage:  stageNum,
					Reason: "REUC stage has zero mode with non-zero object ID",
				}
			}
			continue
		}
		hasAny = true
		if err := ValidateEntryMode(st.Mode, false); err != nil {
			if ie, ok := err.(*InvalidEntryError); ok {
				ie.Path = r.Path
				ie.Stage = stageNum
			}
			return err
		}
		if !st.ID.IsSet() || st.ID.IsAbsent() {
			return &InvalidEntryError{
				Path:   r.Path,
				Stage:  stageNum,
				Reason: "REUC stage has non-zero mode with zero object ID",
			}
		}
		if format.Valid() && st.ID.Format() != format {
			return &InvalidEntryError{
				Path:   r.Path,
				Stage:  stageNum,
				Reason: fmt.Sprintf("REUC stage object ID format %v does not match index format %v", st.ID.Format(), format),
			}
		}
		if validator != nil {
			if err := validator.ValidateEntry(r.Path, st.Mode, stageNum); err != nil {
				if _, ok := err.(*InvalidEntryError); ok {
					return err
				}
				return &InvalidEntryError{Path: r.Path, Stage: stageNum, Reason: err.Error(), Err: err}
			}
		}
	}
	if !hasAny {
		return &InvalidEntryError{
			Path:   r.Path,
			Reason: "REUC entry must have at least one non-zero conflict stage",
		}
	}
	return nil
}

// ResolveUndoEqual reports whether a and b contain the exact same resolution
// records.
func ResolveUndoEqual(a, b []ResolveUndoEntry) bool {
	return slices.Equal(a, b)
}
