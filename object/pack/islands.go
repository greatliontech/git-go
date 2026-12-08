package pack

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math/bits"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// IslandClassifier classifies a reference name into zero or more delta-island
// names during opt-in delta-island partitioning.
//
// Contract:
//   - refName is borrowed for the duration of the call; the returned slice is
//     consumed synchronously and never mutated by the caller.
//   - Returning an empty or nil slice with a nil error assigns no island marks
//     to refName; the empty string "" is a valid island name (for example from
//     capture-free pack.island patterns).
//   - ComputeIslandMarks skips refs entries whose target object.ID is unset or
//     null without calling ClassifyRef, and invokes ClassifyRef synchronously
//     and serially in lexicographical refName order for remaining entries
//     within a single operation while holding no locks; independent operations
//     sharing a classifier may invoke it concurrently.
//   - Non-nil errors and context cancellation abort island computation without
//     being converted into a negative answer.
type IslandClassifier interface {
	ClassifyRef(ctx context.Context, refName string) ([]string, error)
}

// IslandClassifierFunc adapts a function to [IslandClassifier].
type IslandClassifierFunc func(ctx context.Context, refName string) ([]string, error)

// ClassifyRef calls f(ctx, refName).
func (f IslandClassifierFunc) ClassifyRef(ctx context.Context, refName string) ([]string, error) {
	if ctx == nil {
		panic("pack: nil context.Context in ClassifyRef is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, &object.CapabilityUnavailableError{
			Capability: "IslandClassifier",
			Subject:    refName,
		}
	}
	return f(ctx, refName)
}

type islandBits struct {
	w0  uint64
	ext []uint64
}

func (b *islandBits) setBit(idx int, totalIslands int) bool {
	if idx < 64 {
		mask := uint64(1) << idx
		if (b.w0 & mask) != 0 {
			return false
		}
		b.w0 |= mask
		return true
	}
	extWords := (totalIslands - 64 + 63) / 64
	if len(b.ext) < extWords {
		grown := make([]uint64, extWords)
		copy(grown, b.ext)
		b.ext = grown
	}
	wi := (idx - 64) / 64
	mask := uint64(1) << ((idx - 64) % 64)
	if (b.ext[wi] & mask) != 0 {
		return false
	}
	b.ext[wi] |= mask
	return true
}

func (b *islandBits) unionFrom(other islandBits) bool {
	changed := (other.w0 &^ b.w0) != 0
	b.w0 |= other.w0
	if len(other.ext) > 0 {
		if len(b.ext) < len(other.ext) {
			grown := make([]uint64, len(other.ext))
			copy(grown, b.ext)
			b.ext = grown
		}
		for i, ow := range other.ext {
			if (ow &^ b.ext[i]) != 0 {
				changed = true
			}
			b.ext[i] |= ow
		}
	}
	return changed
}

// IslandSet is an immutable compact bitset of delta-island memberships within
// an [IslandMarks] table.
type IslandSet struct {
	w0    uint64
	ext   []uint64
	names *[]string
}

// IsEmpty reports whether s contains zero delta-island marks.
func (s IslandSet) IsEmpty() bool {
	if s.w0 != 0 {
		return false
	}
	for _, w := range s.ext {
		if w != 0 {
			return false
		}
	}
	return true
}

// Len returns the number of delta-island marks in s.
func (s IslandSet) Len() int {
	n := bits.OnesCount64(s.w0)
	for _, w := range s.ext {
		n += bits.OnesCount64(w)
	}
	return n
}

// Has reports whether island is present in s.
func (s IslandSet) Has(island string) bool {
	if s.names == nil {
		return false
	}
	idx, ok := slices.BinarySearch(*s.names, island)
	if !ok {
		return false
	}
	if idx < 64 {
		return (s.w0 & (uint64(1) << idx)) != 0
	}
	wi := (idx - 64) / 64
	if wi >= len(s.ext) {
		return false
	}
	return (s.ext[wi] & (uint64(1) << ((idx - 64) % 64))) != 0
}

// Islands returns the sorted list of delta-island names in s.
func (s IslandSet) Islands() []string {
	total := s.Len()
	if total == 0 || s.names == nil {
		return nil
	}
	names := *s.names
	out := make([]string, 0, total)
	for w := s.w0; w != 0; w &= w - 1 {
		bit := bits.TrailingZeros64(w)
		if bit < len(names) {
			out = append(out, names[bit])
		}
	}
	for wi, word := range s.ext {
		base := 64 + wi*64
		for w := word; w != 0; w &= w - 1 {
			bit := base + bits.TrailingZeros64(w)
			if bit < len(names) {
				out = append(out, names[bit])
			}
		}
	}
	return out
}

// SubsetOf reports whether every delta-island mark in s is also present in other.
func (s IslandSet) SubsetOf(other IslandSet) bool {
	if s.IsEmpty() {
		return true
	}
	if s.names == other.names {
		if (s.w0 &^ other.w0) != 0 {
			return false
		}
		for i, w := range s.ext {
			var ow uint64
			if i < len(other.ext) {
				ow = other.ext[i]
			}
			if (w &^ ow) != 0 {
				return false
			}
		}
		return true
	}
	if other.names == nil {
		return false
	}
	for _, isl := range s.Islands() {
		if !other.Has(isl) {
			return false
		}
	}
	return true
}

// IslandMarks maps reachable object IDs to compact bitset delta-island sets.
type IslandMarks struct {
	names *[]string
	sets  map[object.ID]islandBits
}

// NewIslandMarks constructs an [IslandMarks] table from explicit per-object island slices.
func NewIslandMarks(entries map[object.ID][]string) IslandMarks {
	if len(entries) == 0 {
		return IslandMarks{}
	}
	var allNames []string
	for id, list := range entries {
		if !id.IsSet() || id.IsNull() || len(list) == 0 {
			continue
		}
		allNames = append(allNames, list...)
	}
	if len(allNames) == 0 {
		return IslandMarks{}
	}
	slices.Sort(allNames)
	allNames = slices.Compact(allNames)
	sets := make(map[object.ID]islandBits, len(entries))
	for id, list := range entries {
		if !id.IsSet() || id.IsNull() || len(list) == 0 {
			continue
		}
		var b islandBits
		for _, isl := range list {
			idx, _ := slices.BinarySearch(allNames, isl)
			b.setBit(idx, len(allNames))
		}
		if b.w0 != 0 || len(b.ext) > 0 {
			sets[id] = b
		}
	}
	if len(sets) == 0 {
		return IslandMarks{}
	}
	return IslandMarks{names: &allNames, sets: sets}
}

// IsEmpty reports whether m records zero marked objects.
func (m IslandMarks) IsEmpty() bool { return len(m.sets) == 0 }

// Len returns the number of marked objects in m.
func (m IslandMarks) Len() int { return len(m.sets) }

// IslandNames returns the sorted list of distinct island names interned in m.
func (m IslandMarks) IslandNames() []string {
	if m.names == nil {
		return nil
	}
	return slices.Clone(*m.names)
}

// SetFor returns the compact [IslandSet] recorded for id (or an empty set if unmarked).
func (m IslandMarks) SetFor(id object.ID) IslandSet {
	if m.sets == nil || m.names == nil {
		return IslandSet{}
	}
	b, ok := m.sets[id]
	if !ok {
		return IslandSet{names: m.names}
	}
	return IslandSet{w0: b.w0, ext: b.ext, names: m.names}
}

// Has reports whether id carries the specified delta-island mark in m.
func (m IslandMarks) Has(id object.ID, island string) bool {
	return m.SetFor(id).Has(island)
}

// Islands returns the sorted list of delta-island names carried by id in m.
func (m IslandMarks) Islands(id object.ID) []string {
	return m.SetFor(id).Islands()
}

func classifyIslandClassifierError(refName string, err error) error {
	if isContextErr(err) {
		return err
	}
	if errors.Is(err, object.ErrCapabilityUnavailable) ||
		errors.Is(err, object.ErrStorageFailure) ||
		errors.Is(err, object.ErrCallbackFailed) ||
		errors.Is(err, object.ErrOutcomeUnknown) ||
		errors.Is(err, ErrInvalidOptions) {
		return err
	}
	return &object.CallbackFailedError{Callback: "IslandClassifier", Subject: refName, Cause: err}
}

func sortedIslandInputs(explicit map[object.ID][]string, refs map[string]object.ID) ([]object.ID, []string) {
	var explicitIDs []object.ID
	if len(explicit) > 0 {
		explicitIDs = slices.Collect(maps.Keys(explicit))
		object.SortIDs(explicitIDs)
	}
	var refNames []string
	if len(refs) > 0 {
		refNames = slices.Sorted(maps.Keys(refs))
	}
	return explicitIDs, refNames
}

func checkIslandFormats(format object.Format, explicitIDs []object.ID, refs map[string]object.ID, refNames []string) error {
	for _, id := range explicitIDs {
		if id.IsSet() && id.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: id.Format(), ID: id}
		}
	}
	for _, refName := range refNames {
		if id := refs[refName]; id.IsSet() && id.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: id.Format(), ID: id}
		}
	}
	return nil
}

func checkExplicitIslandIDs(explicitIDs []object.ID) error {
	for _, id := range explicitIDs {
		if !id.IsSet() || id.IsNull() {
			return &InvalidOptionsError{Field: "IslandMarks", Value: id.String(), Reason: "island marks map contains absent object ID"}
		}
	}
	return nil
}

func normIslandClassifier(c IslandClassifier) IslandClassifier {
	if fn, ok := c.(IslandClassifierFunc); ok && fn == nil {
		return nil
	}
	return c
}

// ComputeIslandMarks computes the transitive delta-island membership table by
// merging explicit root marks with classifier matches over non-null refs
// entries (in lexicographical reference order, skipping unset or null target
// IDs), peeling annotated tags, and propagating marks across reachable commits,
// trees, and non-gitlink tree entries in src without reading blob payloads.
func ComputeIslandMarks(
	ctx context.Context,
	src object.Reader,
	explicit map[object.ID][]string,
	refs map[string]object.ID,
	classifier IslandClassifier,
) (IslandMarks, error) {
	classifier = normIslandClassifier(classifier)
	if src == nil {
		panic("pack: nil object.Reader in ComputeIslandMarks is misuse")
	}
	if ctx == nil {
		panic("pack: nil context.Context in ComputeIslandMarks is misuse")
	}
	var format object.Format
	if f, ok := object.UnwrapAs[object.Formatter](src); ok {
		format = f.Format()
	}
	if !format.Valid() {
		return IslandMarks{}, &object.InvalidIDError{Format: format}
	}
	explicitIDs, refNames := sortedIslandInputs(explicit, refs)
	if err := cmp.Or(
		checkIslandFormats(format, explicitIDs, refs, refNames),
		checkExplicitIslandIDs(explicitIDs),
	); err != nil {
		return IslandMarks{}, err
	}
	if len(refs) > 0 && classifier == nil {
		return IslandMarks{}, &object.CapabilityUnavailableError{
			Capability:         "IslandClassifier",
			Subject:            "pack.ComputeIslandMarks",
			RequestedSemantics: "delta-island reference classifier",
		}
	}
	if err := checkContext(ctx); err != nil {
		return IslandMarks{}, err
	}
	if len(explicitIDs) == 0 && len(refNames) == 0 {
		return IslandMarks{}, nil
	}

	type rootSeed struct {
		id      object.ID
		islands []string
	}
	var seeds []rootSeed
	var allNames []string
	for _, id := range explicitIDs {
		if list := explicit[id]; len(list) > 0 {
			seeds = append(seeds, rootSeed{id: id, islands: list})
			allNames = append(allNames, list...)
		}
	}
	for _, refName := range refNames {
		tipID := refs[refName]
		if !tipID.IsSet() || tipID.IsNull() {
			continue
		}
		if err := checkContext(ctx); err != nil {
			return IslandMarks{}, err
		}
		islands, err := classifier.ClassifyRef(ctx, refName)
		if err != nil {
			return IslandMarks{}, classifyIslandClassifierError(refName, err)
		}
		if err := checkContext(ctx); err != nil {
			return IslandMarks{}, err
		}
		if len(islands) > 0 {
			seeds = append(seeds, rootSeed{id: tipID, islands: islands})
			allNames = append(allNames, islands...)
		}
	}
	if len(allNames) == 0 {
		return IslandMarks{}, nil
	}
	slices.Sort(allNames)
	allNames = slices.Compact(allNames)

	sets := make(map[object.ID]islandBits, len(seeds)*4)
	isRoot := make(map[object.ID]bool, len(seeds))
	inQueue := make(map[object.ID]bool, len(seeds)*2)
	var queue []object.ID

	for _, seed := range seeds {
		if !seed.id.IsSet() || seed.id.IsNull() {
			continue
		}
		isRoot[seed.id] = true
		cur := sets[seed.id]
		changed := false
		for _, isl := range seed.islands {
			idx, _ := slices.BinarySearch(allNames, isl)
			if cur.setBit(idx, len(allNames)) {
				changed = true
			}
		}
		sets[seed.id] = cur
		if changed && !inQueue[seed.id] {
			inQueue[seed.id] = true
			queue = append(queue, seed.id)
		}
	}

	loaded := make(map[object.ID]bool)
	adj := make(map[object.ID][]object.Link)

	for len(queue) > 0 {
		if err := checkContext(ctx); err != nil {
			return IslandMarks{}, err
		}
		curID := queue[0]
		queue = queue[1:]
		delete(inQueue, curID)

		if !loaded[curID] {
			loaded[curID] = true
			obj, oErr := src.Object(ctx, curID)
			if errors.Is(oErr, object.ErrNotFound) || (oErr == nil && obj.Kind() == object.KindBlob) {
				continue
			} else if oErr != nil {
				return IslandMarks{}, object.AttachSourceErrorID(curID, oErr)
			}
			links, lErr := object.Links(ctx, obj)
			if lErr != nil && !isIgnorableWalkErr(lErr) {
				return IslandMarks{}, object.AttachSourceErrorID(curID, lErr)
			}
			adj[curID] = links
		}

		curBits := sets[curID]
		for _, l := range adj[curID] {
			if !l.ID.IsSet() || l.ID.IsNull() {
				continue
			}
			childBits := sets[l.ID]
			if childBits.unionFrom(curBits) {
				sets[l.ID] = childBits
				if (isRoot[l.ID] || l.ExpectedKind != object.KindBlob) && !inQueue[l.ID] {
					inQueue[l.ID] = true
					queue = append(queue, l.ID)
				}
			}
		}
	}
	if len(sets) == 0 {
		return IslandMarks{}, nil
	}
	return IslandMarks{names: &allNames, sets: sets}, nil
}
