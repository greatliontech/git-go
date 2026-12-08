package replace

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

const (
	// RefPrefix is the canonical reference namespace prefix for replacement references.
	RefPrefix = "refs/replace/"

	// MaxDepth is the maximum number of replacement edges a single lookup may traverse.
	MaxDepth = 4
)

// Entry represents a single direct replacement mapping from OriginalID to TargetID.
type Entry struct {
	OriginalID object.ID
	TargetID   object.ID
	RefName    string
}

// Map is an immutable snapshot of replacement mappings for one hash format.
type Map struct {
	format object.Format
	byOrig map[object.ID]Entry
	sorted []Entry
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// RefName formats the canonical replacement reference name
// ("refs/replace/<lowercase-full-hex>") for a non-null [object.ID].
func RefName(id object.ID) (reference.Name, error) {
	if !id.IsSet() || id.IsNull() {
		return reference.Name{}, &object.InvalidLookupArgumentError{ID: id}
	}
	return reference.NewName(RefPrefix + id.String())
}

// ParseRefName validates rawRefName as a canonical replacement
// reference name under format ("refs/replace/" followed by format.HexSize()
// lowercase hexadecimal digits naming a non-null object ID) and returns the
// encoded original [object.ID].
func ParseRefName(format object.Format, rawRefName string) (object.ID, error) {
	if !format.Valid() {
		return object.ID{}, &object.InvalidIDError{Format: format}
	}
	suffix, ok := strings.CutPrefix(rawRefName, RefPrefix)
	if !ok {
		return object.ID{}, &InvalidReplacementError{
			RefName: rawRefName,
			Reason:  "reference name does not start with refs/replace/",
		}
	}
	if len(suffix) != format.HexSize() || !isLowerHex(suffix) {
		return object.ID{}, &InvalidReplacementError{
			RefName: rawRefName,
			Reason:  "replacement suffix is not canonical full-length lowercase hex",
		}
	}
	id, err := object.ParseID(format, suffix)
	if err != nil {
		return object.ID{}, &InvalidReplacementError{
			RefName: rawRefName,
			Reason:  "invalid hexadecimal object id suffix",
		}
	}
	if id.IsNull() {
		return object.ID{}, &InvalidReplacementError{
			RefName:    rawRefName,
			OriginalID: id,
			Reason:     "null object id is not a valid replacement original",
		}
	}
	return id, nil
}

// ValidateCreatePair validates originalID and targetID as operands for creating
// a replacement in format, rejecting self-replacement (originalID == targetID)
// with [*ChainRefusedError].
func ValidateCreatePair(format object.Format, originalID, targetID object.ID) error {
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if err := object.ValidateLookupID(format, originalID); err != nil {
		return err
	}
	if err := object.ValidateLookupID(format, targetID); err != nil {
		return err
	}
	if originalID == targetID {
		return &ChainRefusedError{
			RequestedID: originalID,
			Chain:       []object.ID{originalID, targetID},
			Reason:      "self replacement",
		}
	}
	return nil
}

// NewMap validates entries under format and returns an immutable [*Map].
// Self-replacement entries with valid non-null IDs are admitted into the stored
// mapping so lookups fail with [*ChainRefusedError].
func NewMap(format object.Format, entries ...Entry) (*Map, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	byOrig := make(map[object.ID]Entry, len(entries))
	for _, entry := range entries {
		if entry.OriginalID.IsSet() && entry.OriginalID.Format() != format {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   entry.OriginalID.Format(),
				ID:       entry.OriginalID,
			}
		}
		if entry.TargetID.IsSet() && entry.TargetID.Format() != format {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   entry.TargetID.Format(),
				ID:       entry.TargetID,
			}
		}
		var parsedOrig object.ID
		if entry.RefName != "" {
			var err error
			parsedOrig, err = ParseRefName(format, entry.RefName)
			if err != nil {
				return nil, err
			}
		}
		if !entry.OriginalID.IsSet() || entry.OriginalID.IsNull() {
			return nil, &InvalidReplacementError{
				RefName:    entry.RefName,
				OriginalID: entry.OriginalID,
				TargetID:   entry.TargetID,
				Reason:     "unset or null original object id",
			}
		}
		if entry.RefName != "" && parsedOrig != entry.OriginalID {
			return nil, &InvalidReplacementError{
				RefName:    entry.RefName,
				OriginalID: entry.OriginalID,
				TargetID:   entry.TargetID,
				Reason:     "replacement reference name does not match original object id",
			}
		}
		if !entry.TargetID.IsSet() || entry.TargetID.IsNull() {
			return nil, &InvalidReplacementError{
				RefName:    entry.RefName,
				OriginalID: entry.OriginalID,
				TargetID:   entry.TargetID,
				Reason:     "unset or null target object id",
			}
		}
		if _, dup := byOrig[entry.OriginalID]; dup {
			return nil, &InvalidReplacementError{
				RefName:    entry.RefName,
				OriginalID: entry.OriginalID,
				TargetID:   entry.TargetID,
				Reason:     "duplicate replacement original object id",
			}
		}
		byOrig[entry.OriginalID] = entry
	}
	return buildSortedMap(format, byOrig), nil
}

// LoadFromRefs scans refs under [RefPrefix] ("refs/replace/") and captures an
// immutable [*Map] for format, failing with [*InvalidReplacementError] if any
// scanned entry has a non-canonical suffix, broken state, symbolic/unset/null
// value, mismatched hash format, or duplicate original ID.
func LoadFromRefs(ctx context.Context, format object.Format, refs reference.Scanner) (*Map, error) {
	if ctx == nil {
		panic("replace: nil context.Context is misuse")
	}
	if refs == nil {
		panic("replace: nil reference.Scanner is misuse")
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	byOrig := make(map[object.ID]Entry)
	err := refs.Each(ctx, RefPrefix, func(ref reference.Ref) error {
		origID, nameErr := ParseRefName(format, ref.Name)
		if nameErr != nil {
			var invErr *InvalidReplacementError
			if errors.As(nameErr, &invErr) {
				invErr.Value = ref.Value
				invErr.Broken = ref.Broken
				invErr.BrokenDetail = ref.BrokenDetail
				invErr.RawBytes = slices.Clone(ref.RawBytes)
				return invErr
			}
			return nameErr
		}
		if ref.Broken {
			return &InvalidReplacementError{
				RefName:      ref.Name,
				OriginalID:   origID,
				Value:        ref.Value,
				Broken:       true,
				BrokenDetail: ref.BrokenDetail,
				RawBytes:     slices.Clone(ref.RawBytes),
				Reason:       cmp.Or(ref.BrokenDetail, "broken replacement reference"),
			}
		}
		if ref.Value.IsSymbolic() {
			return &InvalidReplacementError{
				RefName:    ref.Name,
				OriginalID: origID,
				Value:      ref.Value,
				RawBytes:   slices.Clone(ref.RawBytes),
				Reason:     "symbolic replacement reference is not allowed",
			}
		}
		if !ref.Value.IsDirect() {
			return &InvalidReplacementError{
				RefName:    ref.Name,
				OriginalID: origID,
				Value:      ref.Value,
				RawBytes:   slices.Clone(ref.RawBytes),
				Reason:     "replacement reference value is unset",
			}
		}
		targetID := ref.Value.TargetID()
		if !targetID.IsSet() || targetID.IsNull() {
			return &InvalidReplacementError{
				RefName:    ref.Name,
				OriginalID: origID,
				TargetID:   targetID,
				Value:      ref.Value,
				RawBytes:   slices.Clone(ref.RawBytes),
				Reason:     "replacement reference target is null or unset",
			}
		}
		if targetID.Format() != format {
			return &InvalidReplacementError{
				RefName:    ref.Name,
				OriginalID: origID,
				TargetID:   targetID,
				Value:      ref.Value,
				RawBytes:   slices.Clone(ref.RawBytes),
				Reason:     "replacement reference target hash format mismatch",
			}
		}
		if _, dup := byOrig[origID]; dup {
			return &InvalidReplacementError{
				RefName:    ref.Name,
				OriginalID: origID,
				TargetID:   targetID,
				Value:      ref.Value,
				RawBytes:   slices.Clone(ref.RawBytes),
				Reason:     "duplicate replacement original object id",
			}
		}
		byOrig[origID] = Entry{
			OriginalID: origID,
			TargetID:   targetID,
			RefName:    ref.Name,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return buildSortedMap(format, byOrig), nil
}

func buildSortedMap(format object.Format, byOrig map[object.ID]Entry) *Map {
	if len(byOrig) == 0 {
		return &Map{format: format}
	}
	sorted := make([]Entry, 0, len(byOrig))
	for _, e := range byOrig {
		sorted = append(sorted, e)
	}
	slices.SortFunc(sorted, func(a, b Entry) int {
		return a.OriginalID.Compare(b.OriginalID)
	})
	return &Map{
		format: format,
		byOrig: byOrig,
		sorted: sorted,
	}
}

// Format returns the hash format of m, or [object.FormatUnset] if m is nil.
func (m *Map) Format() object.Format {
	if m == nil {
		return object.FormatUnset
	}
	return m.format
}

// Len returns the number of replacement entries in m.
func (m *Map) Len() int {
	if m == nil {
		return 0
	}
	return len(m.byOrig)
}

// Lookup returns the immediate replacement target for id, if present in m.
func (m *Map) Lookup(id object.ID) (object.ID, bool) {
	if m == nil {
		return object.ID{}, false
	}
	e, ok := m.byOrig[id]
	if !ok {
		return object.ID{}, false
	}
	return e.TargetID, true
}

// LookupEntry returns the full [Entry] for id, if present in m.
func (m *Map) LookupEntry(id object.ID) (Entry, bool) {
	if m == nil {
		return Entry{}, false
	}
	e, ok := m.byOrig[id]
	return e, ok
}

// Entries returns a copy of all replacement entries in m sorted by OriginalID.
func (m *Map) Entries() []Entry {
	if m == nil || len(m.sorted) == 0 {
		return nil
	}
	return slices.Clone(m.sorted)
}

// ResolveChain follows replacement edges starting at id up to [MaxDepth] (4)
// edges. If id has no replacement entry, ResolveChain returns (id, nil, false, nil).
// If id traverses 1..4 edges without repeating an ID, ResolveChain returns the
// final target ID, the ordered slice of traversed IDs [id, ..., target], and
// replaced == true. Visiting any ID twice (including a self-replacement) or
// encountering a fifth replacement edge fails with [*ChainRefusedError].
func (m *Map) ResolveChain(id object.ID) (target object.ID, chain []object.ID, replaced bool, err error) {
	if m != nil && m.format.Valid() {
		if err := object.ValidateLookupID(m.format, id); err != nil {
			return object.ID{}, nil, false, err
		}
	} else if !id.IsSet() || id.IsNull() {
		return object.ID{}, nil, false, &object.InvalidLookupArgumentError{ID: id}
	}
	if m == nil || len(m.byOrig) == 0 {
		return id, nil, false, nil
	}

	cur := id
	for depth := 0; ; depth++ {
		nextEntry, ok := m.byOrig[cur]
		if !ok {
			if depth == 0 {
				return id, nil, false, nil
			}
			return cur, slices.Clone(chain), true, nil
		}
		if depth == 0 {
			chain = make([]object.ID, 1, MaxDepth+2)
			chain[0] = id
		}
		next := nextEntry.TargetID
		if depth >= MaxDepth {
			chain = append(chain, next)
			return object.ID{}, slices.Clone(chain), false, &ChainRefusedError{
				RequestedID: id,
				Chain:       slices.Clone(chain),
				Reason:      "replacement depth exceeded",
			}
		}
		if slices.Contains(chain, next) {
			reason := "replacement cycle"
			if depth == 0 && next == id {
				reason = "self replacement"
			}
			chain = append(chain, next)
			return object.ID{}, slices.Clone(chain), false, &ChainRefusedError{
				RequestedID: id,
				Chain:       slices.Clone(chain),
				Reason:      reason,
			}
		}
		chain = append(chain, next)
		cur = next
	}
}
