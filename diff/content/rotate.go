package content

import (
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
)

// RotateOptions configures the difference rotation / skip stage.
type RotateOptions struct {
	// Path is the target path compared against EffectivePath(d).
	Path string
	// Strict requires an exact path match and fails with
	// diff.ErrInvalidComparisonOptions when no difference matches (--rotate-to
	// default in Git).
	Strict bool
	// Skip drops differences before the rotation point instead of moving them
	// to the end (--skip-to).
	Skip bool
}

// DefaultRotateOptions returns [RotateOptions] with rotation disabled.
func DefaultRotateOptions() RotateOptions {
	return RotateOptions{}
}

// Rotate rotates or skips diffs starting at opts.Path, either wrapping earlier
// differences to the end or dropping them when opts.Skip is true.
func Rotate(diffs []diff.TreeDifference, opts RotateOptions) ([]diff.TreeDifference, error) {
	if opts.Path == "" {
		return slices.Clone(diffs), nil
	}

	rotateTo := len(diffs)
	for i, d := range diffs {
		p := diff.EffectivePath(d)
		cmp := strings.Compare(opts.Path, p)
		if cmp == 0 {
			rotateTo = i
			break
		}
		if !opts.Strict && cmp < 0 {
			rotateTo = i
			break
		}
	}

	if rotateTo >= len(diffs) {
		if opts.Strict {
			return nil, &diff.InvalidComparisonOptionsError{
				Option: "Rotate.Path",
				Value:  opts.Path,
				Reason: fmt.Sprintf("no such path %q in the diff", opts.Path),
			}
		}
		return slices.Clone(diffs), nil
	}

	if opts.Skip {
		return slices.Clone(diffs[rotateTo:]), nil
	}
	out := make([]diff.TreeDifference, 0, len(diffs))
	out = append(out, diffs[rotateTo:]...)
	out = append(out, diffs[:rotateTo]...)
	return out, nil
}
