package diff

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// CompareTreeEntryNames compares two tree entry component names in unsigned
// byte tree-traversal order, where directory names (object.ModeDir) compare as
// if suffixed by '/'.
func CompareTreeEntryNames(name1 string, mode1 object.Mode, name2 string, mode2 object.Mode) int {
	len1, len2 := len(name1), len(name2)
	minLen := min(len1, len2)
	if cmp := strings.Compare(name1[:minLen], name2[:minLen]); cmp != 0 {
		return cmp
	}
	var c1, c2 byte
	if len1 > minLen {
		c1 = name1[minLen]
	} else if mode1 == object.ModeDir {
		c1 = '/'
	}
	if len2 > minLen {
		c2 = name2[minLen]
	} else if mode2 == object.ModeDir {
		c2 = '/'
	}
	if c1 < c2 {
		return -1
	}
	if c1 > c2 {
		return 1
	}
	return 0
}

// CompareTreePaths compares two slash-separated tree paths in Git's tree
// traversal order, where directory components compare as if suffixed by '/' and
// a directory entry compares before its descendants.
func CompareTreePaths(pathA string, isDirA bool, pathB string, isDirB bool) int {
	for {
		compA, restA, hasMoreA := strings.Cut(pathA, "/")
		compB, restB, hasMoreB := strings.Cut(pathB, "/")
		modeA := object.ModeRegular
		if hasMoreA || isDirA {
			modeA = object.ModeDir
		}
		modeB := object.ModeRegular
		if hasMoreB || isDirB {
			modeB = object.ModeDir
		}
		if cmp := CompareTreeEntryNames(compA, modeA, compB, modeB); cmp != 0 {
			return cmp
		}
		if !hasMoreA && !hasMoreB {
			return 0
		}
		if !hasMoreA {
			return -1
		}
		if !hasMoreB {
			return 1
		}
		pathA = restA
		pathB = restB
	}
}

// StripRelativePrefix strips relativePrefix (trimmed of trailing '/') and a
// following '/' from path at a path-component boundary when relativePrefix is
// non-empty and path is neither "", "/dev/null", nor an absolute path starting
// with '/'.
func StripRelativePrefix(path, relativePrefix string) string {
	if relativePrefix == "" || path == "" || strings.HasPrefix(path, "/") {
		return path
	}
	rel := strings.TrimRight(relativePrefix, "/")
	if rel == "" {
		return path
	}
	if path == rel {
		return ""
	}
	if strings.HasPrefix(path, rel+"/") {
		return path[len(rel)+1:]
	}
	return path
}

// ValidateTreePath checks that path is a valid slash-separated relative tree
// path within a confined tree (or "" when allowRoot is true), failing with
// [*OutsideRootError] when invalid.
func ValidateTreePath(path string, allowRoot bool) error {
	if path == "" {
		if allowRoot {
			return nil
		}
		return &OutsideRootError{Path: path, Detail: "empty tree path"}
	}
	if strings.IndexByte(path, 0) >= 0 {
		return &OutsideRootError{Path: path, Detail: "path contains NUL byte"}
	}
	if path[0] == '/' || path[len(path)-1] == '/' {
		return &OutsideRootError{Path: path, Detail: "path starts or ends with '/'"}
	}
	start := 0
	for i := 0; i <= len(path); i++ {
		if i == len(path) || path[i] == '/' {
			comp := path[start:i]
			if comp == "" {
				return &OutsideRootError{Path: path, Detail: "path contains empty component"}
			}
			if comp == "." || comp == ".." {
				return &OutsideRootError{Path: path, Detail: "path contains '.' or '..' component"}
			}
			start = i + 1
		}
	}
	return nil
}

// ValidateComponentName checks that name is a single valid tree-entry component
// without NUL, '/', '.', '..', or empty bytes, returning [*OutsideRootError]
// carrying fullPath when unusable.
func ValidateComponentName(name, fullPath string) error {
	if name == "" || name == "." || name == ".." ||
		strings.IndexByte(name, '/') >= 0 ||
		strings.IndexByte(name, 0) >= 0 {
		return &OutsideRootError{
			Path:   fullPath,
			Detail: fmt.Sprintf("unusable tree entry component %q", name),
		}
	}
	return nil
}

// ValidateSidePath checks that s carries a non-empty, confined, slash-separated
// relative tree path and valid entry-name provenance when present.
func ValidateSidePath(s Side) error {
	if s.Provenance.Available && s.Provenance.EntryName != "" {
		if err := ValidateComponentName(s.Provenance.EntryName, s.Path); err != nil {
			return err
		}
	}
	return ValidateTreePath(s.Path, false)
}

// ValidateCandidatePaths checks that every present side in diffs and
// copySources carries a confined, valid repository-relative tree path.
func ValidateCandidatePaths(diffs []TreeDifference, copySources []Side) error {
	for _, d := range diffs {
		if d.Old.Present {
			if err := ValidateSidePath(d.Old); err != nil {
				return err
			}
		}
		if d.New.Present {
			if err := ValidateSidePath(d.New); err != nil {
				return err
			}
		}
	}
	for _, cs := range copySources {
		if cs.Present {
			if err := ValidateSidePath(cs); err != nil {
				return err
			}
		}
	}
	return nil
}
