package diff

import (
	"fmt"

	"github.com/greatliontech/git-go/lib/opt"
)

// TreeWalkOptions configures structural tree comparison and old-side
// copy-source collection without consulting ambient configuration.
type TreeWalkOptions struct {
	// Shape selects files-only recursive (ShapeFilesOnly, the zero value),
	// top-level (ShapeTopLevel), or directory-listing recursive
	// (ShapeDirectories) traversal.
	Shape Shape
	// Selector restricts stored entries over root-relative paths and entry kinds
	// before rewrite, rename, and copy detection, and may also implement
	// StructuralSelector (see StructuralOnlySelector).
	Selector Selector
	// RelativePrefix (--relative[=<path>]) drops every difference whose full tree
	// path does not begin with RelativePrefix before detection can pair it.
	RelativePrefix string
	// MaxDepth (--max-depth=<n>) optionally bounds directory recursion to at most n
	// levels below each matched selector anchor (or below the root when no anchor
	// is supplied). Unset (the zero value) means unbounded; opt.Of(0) bounds
	// traversal to 0 levels (--max-depth=0). Negative values or combining a set
	// MaxDepth with a wildcard selector fail with [ErrInvalidComparisonOptions].
	MaxDepth opt.Val[int]
}

// DefaultTreeWalkOptions returns [TreeWalkOptions] configured for unbounded
// recursive files-only tree comparison ([ShapeFilesOnly]).
func DefaultTreeWalkOptions() TreeWalkOptions {
	return TreeWalkOptions{
		Shape: ShapeFilesOnly,
	}
}

// ValidateTreeWalkOptions validates opts ahead of root format/ID and
// cancellation checks.
func ValidateTreeWalkOptions(opts TreeWalkOptions) error {
	if !opts.Shape.Valid() {
		return &InvalidComparisonOptionsError{
			Option: "Shape",
			Value:  opts.Shape.String(),
			Reason: "unknown tree comparison shape",
		}
	}
	if maxDepth, ok := opts.MaxDepth.Get(); ok {
		if maxDepth < 0 {
			return &InvalidComparisonOptionsError{
				Option: "MaxDepth",
				Value:  fmt.Sprintf("%d", maxDepth),
				Reason: "max-depth must be non-negative when set",
			}
		}
		if p, ok := resolveDepthAnchorProvider(opts); ok {
			hasWildcard, _ := p.MaxDepthAnchors()
			if hasWildcard {
				return &InvalidComparisonOptionsError{
					Option: "MaxDepth",
					Value:  fmt.Sprintf("%d", maxDepth),
					Reason: "max-depth cannot be used with wildcard pathspecs",
				}
			}
		}
	}
	return nil
}

func resolveDepthAnchorProvider(opts TreeWalkOptions) (DepthAnchorProvider, bool) {
	return UnwrapSelectorAs[DepthAnchorProvider](opts.Selector)
}
