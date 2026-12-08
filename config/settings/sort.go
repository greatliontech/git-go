package settings

import (
	"fmt"
	"strings"
)

// SortField identifies a typed reference sort key.
type SortField uint8

const (
	sortFieldInvalid SortField = iota
	// SortFieldRefName sorts references lexicographically by full reference name.
	SortFieldRefName
	// SortFieldVersionRefName sorts references by version-aware reference name order.
	SortFieldVersionRefName
	// SortFieldObjectSize sorts references by target object payload size in bytes.
	SortFieldObjectSize
	// SortFieldAuthorDate sorts references by commit author timestamp.
	SortFieldAuthorDate
	// SortFieldCommitterDate sorts references by commit committer timestamp.
	SortFieldCommitterDate
	// SortFieldTaggerDate sorts references by annotated tag tagger timestamp.
	SortFieldTaggerDate
	// SortFieldCreatorDate sorts references by tagger timestamp for annotated tags or committer timestamp for commits.
	SortFieldCreatorDate
)

// Valid reports whether f is a defined [SortField].
func (f SortField) Valid() bool {
	return f >= SortFieldRefName && f <= SortFieldCreatorDate
}

// String returns the canonical sort key token for f.
func (f SortField) String() string {
	switch f {
	case SortFieldRefName:
		return "refname"
	case SortFieldVersionRefName:
		return "version:refname"
	case SortFieldObjectSize:
		return "objectsize"
	case SortFieldAuthorDate:
		return "authordate"
	case SortFieldCommitterDate:
		return "committerdate"
	case SortFieldTaggerDate:
		return "taggerdate"
	case SortFieldCreatorDate:
		return "creatordate"
	default:
		return fmt.Sprintf("SortField(%d)", uint8(f))
	}
}

// SortKey specifies one ascending or descending sort criterion.
type SortKey struct {
	Field      SortField
	Descending bool
}

// String formats k back to its canonical sort specification token.
func (k SortKey) String() string {
	if k.Descending {
		return "-" + k.Field.String()
	}
	return k.Field.String()
}

// ParseSortSpec parses a reference sort specification token (such as
// `"refname"`, `"-committerdate"`, `"v:refname"`, or `"-version:refname"`) into
// a [SortKey].
func ParseSortSpec(raw string) (SortKey, bool) {
	s := strings.TrimSpace(raw)
	desc := false
	if after, ok := strings.CutPrefix(s, "-"); ok {
		desc = true
		s = after
	} else if after, ok := strings.CutPrefix(s, "+"); ok {
		s = after
	}
	switch s {
	case "refname":
		return SortKey{Field: SortFieldRefName, Descending: desc}, true
	case "version:refname", "v:refname":
		return SortKey{Field: SortFieldVersionRefName, Descending: desc}, true
	case "objectsize":
		return SortKey{Field: SortFieldObjectSize, Descending: desc}, true
	case "authordate":
		return SortKey{Field: SortFieldAuthorDate, Descending: desc}, true
	case "committerdate":
		return SortKey{Field: SortFieldCommitterDate, Descending: desc}, true
	case "taggerdate":
		return SortKey{Field: SortFieldTaggerDate, Descending: desc}, true
	case "creatordate":
		return SortKey{Field: SortFieldCreatorDate, Descending: desc}, true
	default:
		return SortKey{}, false
	}
}
