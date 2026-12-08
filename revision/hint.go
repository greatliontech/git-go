package revision

import (
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/reference"
)

// DisambiguationHint selects candidate object kinds when resolving an
// abbreviated hexadecimal object identifier.
type DisambiguationHint uint8

const (
	// HintNone admits any object kind without disambiguation preference.
	HintNone DisambiguationHint = iota
	// HintCommit restricts disambiguation candidates to commit objects.
	HintCommit
	// HintCommittish restricts disambiguation candidates to commits and tags peeling to commits.
	HintCommittish
	// HintTree restricts disambiguation candidates to tree objects.
	HintTree
	// HintTreeish restricts disambiguation candidates to trees, commits, and tags peeling to trees.
	HintTreeish
	// HintBlob restricts disambiguation candidates to blob objects.
	HintBlob
)

// Valid reports whether h is a defined [DisambiguationHint] value.
func (h DisambiguationHint) Valid() bool {
	return h <= HintBlob
}

// String returns the canonical lowercase name of h, or
// `"DisambiguationHint(N)"` for an unrecognized numeric value.
func (h DisambiguationHint) String() string {
	switch h {
	case HintNone:
		return "none"
	case HintCommit:
		return "commit"
	case HintCommittish:
		return "committish"
	case HintTree:
		return "tree"
	case HintTreeish:
		return "treeish"
	case HintBlob:
		return "blob"
	default:
		return "DisambiguationHint(" + strconv.FormatUint(uint64(h), 10) + ")"
	}
}

// ParseDisambiguationHint parses s using case-insensitive ASCII matching
// against `"none"`, `"commit"`, `"committish"`, `"tree"`, `"treeish"`, and
// `"blob"`.
func ParseDisambiguationHint(s string) (DisambiguationHint, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return HintNone, false
		}
	}
	switch strings.ToLower(s) {
	case "none":
		return HintNone, true
	case "commit":
		return HintCommit, true
	case "committish":
		return HintCommittish, true
	case "tree":
		return HintTree, true
	case "treeish":
		return HintTreeish, true
	case "blob":
		return HintBlob, true
	default:
		return HintNone, false
	}
}

// BranchTracking holds the resolved upstream and push tracking reference names
// for a short branch name.
//
// Either field holds the zero [reference.Name] when that tracking mapping is
// absent for the branch.
type BranchTracking struct {
	Upstream reference.Name
	Push     reference.Name
}

// TrackingSource looks up the upstream and push tracking references associated
// with a literal short branch name.
type TrackingSource interface {
	LookupBranchTracking(branch string) (BranchTracking, bool)
}

// TrackingSourceFunc adapts an ordinary function to [TrackingSource].
// A nil function yields `(BranchTracking{}, false)`.
type TrackingSourceFunc func(branch string) (BranchTracking, bool)

// LookupBranchTracking implements [TrackingSource].
func (f TrackingSourceFunc) LookupBranchTracking(branch string) (BranchTracking, bool) {
	if f == nil {
		return BranchTracking{}, false
	}
	return f(branch)
}

// TrackingMap implements [TrackingSource] over an in-memory map keyed by
// literal short branch name. Even a nil [TrackingMap] implements
// [TrackingSource] as an empty tracking set.
type TrackingMap map[string]BranchTracking

// LookupBranchTracking implements [TrackingSource].
func (m TrackingMap) LookupBranchTracking(branch string) (BranchTracking, bool) {
	if m == nil {
		return BranchTracking{}, false
	}
	t, ok := m[branch]
	return t, ok
}
