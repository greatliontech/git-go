package pack

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
)

// NameHasher computes a 32-bit pathname grouping hash used to order candidate
// objects during sliding-window pack deltification.
type NameHasher interface {
	HashName(pathname string) uint32
}

// NameHasherFunc adapts an ordinary function to [NameHasher].
type NameHasherFunc func(pathname string) uint32

// HashName implements [NameHasher]. A nil function returns 0.
func (f NameHasherFunc) HashName(pathname string) uint32 {
	if f == nil {
		return 0
	}
	return f(pathname)
}

// PathNameHash computes a component-aware 32-bit pathname hash for delta
// candidate grouping. It places the basename hash in the upper 20 bits so
// entries sharing a filename cluster together under ascending unsigned
// comparison, and folds parent directory components into the lower 12 bits so
// distinct parent paths remain differentiated.
func PathNameHash(pathname string) uint32 {
	trimmed := strings.TrimRight(pathname, " \t\n\r/")
	if trimmed == "" {
		return 0
	}
	var parent, base string
	if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
		parent, base = trimmed[:idx], trimmed[idx+1:]
	} else {
		base = trimmed
	}
	baseHash := fnv1aPathComponent(base)
	parentHash := fnv1aPathComponent(parent)
	high := (baseHash ^ (baseHash >> 20)) & 0x000fffff
	low := (parentHash ^ (parentHash >> 12) ^ (parentHash >> 24)) & 0x00000fff
	return (high << 12) | low
}

func fnv1aPathComponent(s string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	seen := false
	for i := range len(s) {
		switch c := s[i]; c {
		case ' ', '\t', '\n', '\r':
			continue
		default:
			seen = true
			h ^= uint32(c)
			h *= prime32
		}
	}
	if !seen {
		return 0
	}
	return h
}

// WriteOptions configures pack writing (OpenWriter, WriteTo, WriteSplitTo, Write, WriteSplit).
//
// NameHasher optionally overrides the pathname grouping hash used to order
// delta-search candidates; nil (or a nil [NameHasherFunc]) defaults to
// [delta.NameHashV1], and [PathNameHash] provides component-aware grouping.
//
// Delta-island partitioning is strictly opt-in: zero values for IslandMarks,
// IslandRefs, IslandClassifier, and CoreIsland leave island partitioning and
// core-island ordering disabled. Setting CoreIsland via [opt.Of] selects that
// island name (including the empty island name "").
type WriteOptions struct {
	Version                               uint32
	ReuseObjects, ReuseDeltas             bool
	AllowThin, AllowOFSDelta, PathWalk    bool
	Depth, Window, Threads                int
	CompressionLevel                      int
	NameHasher                            NameHasher
	SearchSize, WindowMemory, MaxPackSize int64
	ReceiverHasIDs                        []object.ID
	PathHints                             map[object.ID]string
	IslandMarks                           map[object.ID][]string
	IslandRefs                            map[string]object.ID
	IslandClassifier                      IslandClassifier
	CoreIsland                            opt.Val[string]
}

// DefaultWriteOptions returns sensible explicit defaults for WriteOptions.
func DefaultWriteOptions() WriteOptions {
	return WriteOptions{
		Version: Version2, ReuseObjects: true, ReuseDeltas: true,
		Depth: 50, Window: 10, SearchSize: 512 * 1024 * 1024, Threads: 1,
		CompressionLevel: zlibstream.DefaultCompression,
		AllowOFSDelta:    true,
	}
}

// ValidateWriteOptions validates src, requestedIDs, and opts before pack emission.
func ValidateWriteOptions(ctx context.Context, src object.Reader, requestedIDs []object.ID, opts WriteOptions) (object.Format, error) {
	if src == nil {
		panic("pack: nil object.Reader in Write is misuse")
	}
	if ctx == nil {
		panic("pack: nil context.Context in Write is misuse")
	}
	var format object.Format
	if f, ok := object.UnwrapAs[object.Formatter](src); ok {
		format = f.Format()
	}
	if !format.Valid() {
		return object.FormatUnset, &object.InvalidIDError{Format: format}
	}
	for _, list := range [][]object.ID{requestedIDs, opts.ReceiverHasIDs} {
		for _, id := range list {
			if id.IsSet() && id.Format() != format {
				return format, &object.FormatMismatchError{Expected: format, Actual: id.Format(), ID: id}
			}
		}
	}
	explicitIslandIDs, islandRefNames := sortedIslandInputs(opts.IslandMarks, opts.IslandRefs)
	if err := checkIslandFormats(format, explicitIslandIDs, opts.IslandRefs, islandRefNames); err != nil {
		return format, err
	}
	for _, id := range requestedIDs {
		if !id.IsSet() || id.IsNull() {
			return format, &object.MissingObjectError{ID: id}
		}
	}
	checkOpt := func(cond bool, field, val string) error {
		if cond {
			return &InvalidOptionsError{Field: field, Value: val, Reason: "invalid pack write option"}
		}
		return nil
	}
	if err := cmp.Or(
		checkOpt(opts.Version != 0 && opts.Version != Version2 && opts.Version != Version3, "Version", strconv.FormatUint(uint64(opts.Version), 10)),
		checkOpt(opts.Depth < 0, "Depth", strconv.Itoa(opts.Depth)),
		checkOpt(opts.Window < 0, "Window", strconv.Itoa(opts.Window)),
		checkOpt(opts.SearchSize < 0, "SearchSize", strconv.FormatInt(opts.SearchSize, 10)),
		checkOpt(opts.WindowMemory < 0, "WindowMemory", strconv.FormatInt(opts.WindowMemory, 10)),
		checkOpt(opts.MaxPackSize < 0 || (opts.AllowThin && opts.MaxPackSize > 0), "MaxPackSize", strconv.FormatInt(opts.MaxPackSize, 10)),
		checkOpt(opts.Threads < 0, "Threads", strconv.Itoa(opts.Threads)),
		checkOpt(opts.CompressionLevel < -1 || opts.CompressionLevel > 9, "CompressionLevel", strconv.Itoa(opts.CompressionLevel)),
	); err != nil {
		return format, err
	}
	for _, id := range opts.ReceiverHasIDs {
		if !id.IsSet() || id.IsNull() {
			return format, &InvalidOptionsError{Field: "ReceiverHasIDs", Value: id.String(), Reason: "receiver-has set contains absent object ID"}
		}
	}
	if err := checkExplicitIslandIDs(explicitIslandIDs); err != nil {
		return format, err
	}
	opts.IslandClassifier = normIslandClassifier(opts.IslandClassifier)
	if len(opts.IslandRefs) > 0 && opts.IslandClassifier == nil {
		return format, &object.CapabilityUnavailableError{
			Capability:         "IslandClassifier",
			Subject:            "pack.Write",
			RequestedSemantics: "delta-island reference classifier",
		}
	}
	return format, checkContext(ctx)
}

func normNameHasher(h NameHasher) NameHasher {
	if fn, ok := h.(NameHasherFunc); ok && fn == nil {
		return nil
	}
	return h
}

type writerItem struct {
	id, deltaBaseID, storedBaseID                    object.ID
	kind                                             object.Kind
	objectSize, deltaBaseSize                        uint64
	path, sourcePackID                               string
	nameHash                                         uint32
	inCoreIsland, storedAvailable, storedIsDelta     bool
	useStoredWhole, useStoredDelta, useComputedDelta bool
	islandSet                                        IslandSet
	computedDelta                                    []byte
	deltaDepth                                       int
}

func kindPathWalkRank(k object.Kind) int {
	switch k {
	case object.KindCommit:
		return 0
	case object.KindTag:
		return 1
	case object.KindBlob:
		return 2
	}
	return 3
}

func compareCoreAndPathWalk(a, b *writerItem, pathWalk bool) (int, bool) {
	if a.inCoreIsland != b.inCoreIsland {
		if a.inCoreIsland {
			return -1, true
		}
		return 1, true
	}
	if !pathWalk {
		return 0, false
	}
	return cmp.Or(kindPathWalkRank(a.kind)-kindPathWalkRank(b.kind), strings.Compare(a.path, b.path)), true
}

func readWriterItemBytes(ctx context.Context, src object.Reader, it *writerItem) ([]byte, error) {
	obj, err := src.Object(ctx, it.id)
	var sz uint64
	var rc io.ReadCloser
	if err == nil {
		rc, sz, err = object.OpenContentSized(ctx, obj)
	}
	if err != nil {
		return nil, object.AttachSourceErrorID(it.id, err)
	}
	checked := object.NewCheckedContentStream(ctx, it.id, sz, rc)
	data, err := io.ReadAll(checked)
	_ = checked.Close()
	if err != nil {
		return nil, object.AttachSourceErrorID(it.id, err)
	}
	return data, nil
}

func isIgnorableWalkErr(err error) bool {
	return errors.Is(err, object.ErrNotFound) || errors.Is(err, object.ErrMalformedObject) ||
		errors.Is(err, object.ErrMissingField) || errors.Is(err, object.ErrDuplicateField)
}

func discoverPathsFromHistory(ctx context.Context, src object.Reader, items []*writerItem, byID map[object.ID]*writerItem, hints map[object.ID]string) error {
	setPath := func(id object.ID, p string) {
		if it, ok := byID[id]; ok && it.path == "" {
			it.path = p
		}
	}
	for id, p := range hints {
		setPath(id, p)
	}
	visitedTrees := make(map[object.ID]bool)
	var walkTree func(treeID object.ID, prefix string) error
	walkTree = func(treeID object.ID, prefix string) error {
		if setPath(treeID, prefix); visitedTrees[treeID] {
			return nil
		}
		visitedTrees[treeID] = true
		obj, err := src.Object(ctx, treeID)
		var entries []object.Entry
		if treeObj, ok := obj.(object.Tree); err == nil && ok {
			entries, err = treeObj.Entries(ctx)
		}
		if err != nil && !isIgnorableWalkErr(err) {
			return err
		}
		for _, te := range entries {
			if te.Mode() != object.ModeGitlink {
				childPath := strings.TrimPrefix(prefix+"/"+te.Name(), "/")
				if setPath(te.TargetID(), childPath); te.Mode() == object.ModeDir {
					if err := walkTree(te.TargetID(), childPath); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	for _, it := range items {
		if it.kind != object.KindCommit {
			continue
		}
		obj, err := src.Object(ctx, it.id)
		var tr object.Tree
		if c, ok := obj.(object.Commit); err == nil && ok {
			tr, err = c.Tree(ctx)
		}
		if err != nil && !isIgnorableWalkErr(err) {
			return object.AttachSourceErrorID(it.id, err)
		}
		if err == nil && tr != nil && tr.ID().IsSet() {
			if err := walkTree(tr.ID(), ""); err != nil {
				return err
			}
		}
	}
	return nil
}

func sanitizeDeltaChains(items []*writerItem, byID map[object.ID]*writerItem, maxDepth int, reuseObjects bool) {
	visitState := make(map[object.ID]uint8, len(items))
	clearDelta := func(it *writerItem) int {
		it.useStoredDelta, it.useComputedDelta, it.deltaBaseID, it.deltaBaseSize, it.computedDelta, it.deltaDepth = false, false, object.ID{}, 0, nil, 0
		if reuseObjects && it.storedAvailable && !it.storedIsDelta {
			it.useStoredWhole = true
		}
		visitState[it.id] = 2
		return 0
	}
	var checkDepth func(it *writerItem) int
	checkDepth = func(it *writerItem) int {
		if (!it.useStoredDelta && !it.useComputedDelta) || visitState[it.id] == 1 {
			return clearDelta(it)
		}
		if visitState[it.id] == 2 {
			return it.deltaDepth
		}
		visitState[it.id] = 1
		if baseItem, inPack := byID[it.deltaBaseID]; !inPack {
			it.deltaDepth = 1
		} else if visitState[baseItem.id] == 1 || checkDepth(baseItem)+1 > maxDepth {
			return clearDelta(it)
		} else {
			it.deltaDepth = baseItem.deltaDepth + 1
		}
		if it.deltaDepth > maxDepth {
			return clearDelta(it)
		}
		visitState[it.id] = 2
		return it.deltaDepth
	}
	for _, it := range items {
		checkDepth(it)
	}
}

func prepareWriterPlan(ctx context.Context, src object.Reader, requestedIDs []object.ID, opts WriteOptions) (object.Format, []*writerItem, error) {
	opts.IslandClassifier = normIslandClassifier(opts.IslandClassifier)
	format, err := ValidateWriteOptions(ctx, src, requestedIDs, opts)
	if err != nil {
		return format, nil, err
	}
	seenReq := make(map[object.ID]bool, len(requestedIDs))
	uniqueIDs := make([]object.ID, 0, len(requestedIDs))
	for _, id := range requestedIDs {
		if !seenReq[id] {
			seenReq[id], uniqueIDs = true, append(uniqueIDs, id)
		}
	}
	if uint64(len(uniqueIDs)) > math.MaxUint32 {
		return format, nil, &WritingOverflowError{Count: uint64(len(uniqueIDs)), Limit: math.MaxUint32, Reason: "requested object count exceeds 2^32 - 1"}
	}

	var islandMarks IslandMarks
	if len(opts.IslandMarks) > 0 || len(opts.IslandRefs) > 0 {
		if islandMarks, err = ComputeIslandMarks(ctx, src, opts.IslandMarks, opts.IslandRefs, opts.IslandClassifier); err != nil {
			return format, nil, err
		}
	}
	receiverHas := make(map[object.ID]bool, len(opts.ReceiverHasIDs))
	for _, id := range opts.ReceiverHasIDs {
		receiverHas[id] = true
	}

	coreIsland, hasCoreIsland := opts.CoreIsland.Get()
	items := make([]*writerItem, 0, len(uniqueIDs))
	byID := make(map[object.ID]*writerItem, len(uniqueIDs))

	for _, id := range uniqueIDs {
		if err := checkContext(ctx); err != nil {
			return format, nil, object.AttachSourceErrorID(id, err)
		}
		it := &writerItem{id: id, islandSet: islandMarks.SetFor(id)}
		if hasCoreIsland {
			it.inCoreIsland = it.islandSet.Has(coreIsland)
		}
		if opts.ReuseObjects {
			se, avail, seErr := ReadStoredEntry(ctx, src, id)
			if seErr != nil && !errors.Is(seErr, ErrStalePin) && !errors.Is(seErr, object.ErrStale) {
				return format, nil, object.AttachSourceErrorID(id, seErr)
			}
			if seErr == nil && avail {
				pinValid := se.Pin == nil || se.Pin.Valid()
				_ = se.Close()
				if pinValid && se.Kind.Valid() {
					it.storedAvailable = true
					it.storedIsDelta = se.IsDelta
					it.storedBaseID = se.BaseID
					it.kind = se.Kind
					it.objectSize = se.ObjectSize
					it.sourcePackID = se.SourcePackID
				}
			}
		}
		if !it.storedAvailable {
			obj, oErr := src.Object(ctx, id)
			if oErr == nil {
				it.kind = obj.Kind()
				it.objectSize, oErr = obj.Size(ctx)
			}
			if oErr != nil {
				return format, nil, object.AttachSourceErrorID(id, oErr)
			}
		}
		items, byID[id] = append(items, it), it
		if it.objectSize > MaxEntryUncompressedSize {
			return format, nil, &WritingOverflowError{ID: id, Count: it.objectSize, Limit: MaxEntryUncompressedSize, Reason: "object content size exceeds 2^60 - 1"}
		}
	}

	if opts.PathWalk || len(opts.PathHints) > 0 {
		if err := discoverPathsFromHistory(ctx, src, items, byID, opts.PathHints); err != nil {
			return format, nil, err
		}
	}
	var (
		extBaseSizes   map[object.ID]uint64
		extBaseMissing map[object.ID]bool
	)
	nameHasher := normNameHasher(opts.NameHasher)
	for _, it := range items {
		if nameHasher != nil {
			it.nameHash = nameHasher.HashName(it.path)
		} else {
			it.nameHash = delta.NameHashV1(it.path)
		}
		if !opts.ReuseObjects || !it.storedAvailable {
			continue
		}
		if !it.storedIsDelta {
			it.useStoredWhole = true
			continue
		}
		baseID := it.storedBaseID
		baseItem, baseInPack := byID[baseID]
		if !opts.ReuseDeltas || opts.Depth == 0 || baseID == it.id || (!baseInPack && !(opts.AllowThin && receiverHas[baseID])) {
			continue
		}
		if !islandMarks.IsEmpty() {
			baseSet := islandMarks.SetFor(baseID)
			if baseInPack {
				baseSet = baseItem.islandSet
			}
			if !it.islandSet.SubsetOf(baseSet) {
				continue
			}
		}
		var baseSize uint64
		if baseInPack {
			baseSize = baseItem.objectSize
		} else {
			if extBaseMissing[baseID] {
				continue
			}
			if sz, ok := extBaseSizes[baseID]; ok {
				baseSize = sz
			} else {
				obj, oErr := src.Object(ctx, baseID)
				if oErr == nil {
					sz, oErr = obj.Size(ctx)
				}
				if oErr != nil {
					if errors.Is(oErr, object.ErrNotFound) {
						if extBaseMissing == nil {
							extBaseMissing = make(map[object.ID]bool)
						}
						extBaseMissing[baseID] = true
						continue
					}
					return format, nil, object.AttachBaseErrorID(it.id, baseID, oErr)
				}
				if extBaseSizes == nil {
					extBaseSizes = make(map[object.ID]uint64)
				}
				extBaseSizes[baseID] = sz
				baseSize = sz
			}
		}
		it.useStoredDelta, it.deltaBaseID, it.deltaBaseSize = true, baseID, baseSize
	}
	if opts.ReuseObjects {
		sanitizeDeltaChains(items, byID, opts.Depth, opts.ReuseObjects)
	}
	if opts.Window > 0 && opts.SearchSize > 0 && opts.Depth > 0 && len(items) > 0 {
		if err := runDeltaSearch(ctx, src, items, byID, opts, islandMarks); err != nil {
			return format, nil, err
		}
	}
	return format, orderWriterItems(items, byID, opts), nil
}

func hasAdmissibleInPackPair(group []*writerItem, searchSizeLimit uint64, reuseDeltas bool) bool {
	if len(group) < 2 {
		return false
	}
	var (
		candCountByKind  [5]int
		firstPackByKind  [5]string
		hasFirstByKind   [5]bool
		multiPackByKind  [5]bool
		targetCount      int
		unpinnedTargetBy [5]bool
	)
	for _, it := range group {
		if it.objectSize == 0 || it.objectSize > searchSizeLimit {
			continue
		}
		k := int(it.kind)
		if k < 0 || k >= len(candCountByKind) {
			return true
		}
		candCountByKind[k]++
		if !hasFirstByKind[k] {
			hasFirstByKind[k] = true
			firstPackByKind[k] = it.sourcePackID
		} else if it.sourcePackID != firstPackByKind[k] {
			multiPackByKind[k] = true
		}
		if !it.useStoredDelta {
			targetCount++
			if !reuseDeltas || !it.useStoredWhole || it.sourcePackID == "" {
				unpinnedTargetBy[k] = true
			}
		}
	}
	if targetCount == 0 {
		return false
	}
	for k := range candCountByKind {
		if candCountByKind[k] < 2 {
			continue
		}
		if unpinnedTargetBy[k] || multiPackByKind[k] {
			return true
		}
	}
	return false
}

func runDeltaSearch(ctx context.Context, src object.Reader, items []*writerItem, byID map[object.ID]*writerItem, opts WriteOptions, islandMarks IslandMarks) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	searchSizeLimit := uint64(opts.SearchSize)

	var extCandidates []*writerItem
	if opts.AllowThin {
		seenExt := make(map[object.ID]bool)
		for _, extID := range opts.ReceiverHasIDs {
			if _, inPack := byID[extID]; inPack || seenExt[extID] {
				continue
			}
			seenExt[extID] = true
			obj, err := src.Object(ctx, extID)
			var sz uint64
			if err == nil {
				sz, err = obj.Size(ctx)
			}
			if err != nil {
				if errors.Is(err, object.ErrNotFound) {
					continue
				}
				return object.AttachBaseErrorID(items[0].id, extID, err)
			}
			if sz <= searchSizeLimit {
				extCandidates = append(extCandidates, &writerItem{id: extID, kind: obj.Kind(), objectSize: sz, islandSet: islandMarks.SetFor(extID)})
			}
		}
	}

	if len(extCandidates) == 0 && !hasAdmissibleInPackPair(items, searchSizeLimit, opts.ReuseDeltas) {
		return nil
	}

	searchOrder := slices.Clone(items)
	slices.SortStableFunc(searchOrder, func(a, b *writerItem) int {
		if c, done := compareCoreAndPathWalk(a, b, opts.PathWalk); done {
			return cmp.Or(c, cmp.Compare(b.islandSet.Len(), a.islandSet.Len()))
		}
		return cmp.Or(
			cmp.Compare(a.kind, b.kind),
			cmp.Compare(a.nameHash, b.nameHash),
			cmp.Compare(b.islandSet.Len(), a.islandSet.Len()),
			cmp.Compare(a.objectSize, b.objectSize),
		)
	})

	reachesTarget := func(cand *writerItem, targetID object.ID) bool {
		for cur, steps := cand, 0; cur != nil && (cur.useStoredDelta || cur.useComputedDelta) && steps <= len(items); steps++ {
			if cur.deltaBaseID == targetID {
				return true
			}
			cur = byID[cur.deltaBaseID]
		}
		return false
	}

	admissible := func(target, cand *writerItem) bool {
		if opts.ReuseDeltas && target.useStoredWhole && target.sourcePackID != "" && target.sourcePackID == cand.sourcePackID {
			return false
		}
		_, inPack := byID[cand.id]
		return cand.kind == target.kind && cand.objectSize > 0 && cand.objectSize <= searchSizeLimit && !reachesTarget(cand, target.id) &&
			(!opts.PathWalk || cand.path == target.path || !inPack) &&
			(islandMarks.IsEmpty() || target.islandSet.SubsetOf(cand.islandSet))
	}

	if !opts.CoreIsland.IsSet() && opts.PathWalk && len(extCandidates) == 0 {
		type pendingDelta struct {
			target *writerItem
			base   *writerItem
			delta  []byte
		}
		var pending []pendingDelta
		for start := 0; start < len(searchOrder); {
			end := start + 1
			gKind, gPath := searchOrder[start].kind, searchOrder[start].path
			for end < len(searchOrder) && searchOrder[end].kind == gKind && searchOrder[end].path == gPath {
				end++
			}
			group := searchOrder[start:end]
			start = end
			if !hasAdmissibleInPackPair(group, searchSizeLimit, opts.ReuseDeltas) {
				continue
			}
			groupByID := make(map[object.ID]*writerItem, len(group))
			winEntries := make([]delta.WindowEntry, len(group))
			for i, it := range group {
				groupByID[it.id] = it
				winEntries[i] = delta.WindowEntry{
					ID: it.id, Kind: it.kind, Size: it.objectSize,
					Load:         func(ctx context.Context) ([]byte, error) { return readWriterItemBytes(ctx, src, it) },
					SkipAsTarget: it.useStoredDelta,
				}
			}
			results, err := delta.Search(ctx, winEntries, delta.SearchOptions{
				Window: opts.Window, Threads: opts.Threads,
				SearchSize: opts.SearchSize, WindowMemory: opts.WindowMemory,
				Filter: delta.CandidateFilterFunc(func(targetID, baseID object.ID) bool {
					return admissible(groupByID[targetID], groupByID[baseID])
				}),
			})
			if err != nil {
				return err
			}
			for targetID, res := range results {
				pending = append(pending, pendingDelta{
					target: groupByID[targetID],
					base:   groupByID[res.BaseID],
					delta:  res.Delta,
				})
			}
		}
		for _, pd := range pending {
			pd.target.useComputedDelta, pd.target.useStoredWhole, pd.target.deltaBaseID, pd.target.deltaBaseSize, pd.target.computedDelta = true, false, pd.base.id, pd.base.objectSize, pd.delta
		}
		sanitizeDeltaChains(searchOrder, byID, opts.Depth, opts.ReuseObjects)
		return nil
	}

	var allItems []*writerItem
	allByID := make(map[object.ID]*writerItem, len(searchOrder)+len(extCandidates))
	for i := len(extCandidates) - 1; i >= 0; i-- {
		ext := extCandidates[i]
		allItems, allByID[ext.id] = append(allItems, ext), ext
	}
	for _, it := range searchOrder {
		allItems, allByID[it.id] = append(allItems, it), it
	}

	winEntries := make([]delta.WindowEntry, len(allItems))
	for i, it := range allItems {
		_, inPack := byID[it.id]
		winEntries[i] = delta.WindowEntry{
			ID: it.id, Kind: it.kind, Size: it.objectSize,
			Load:         func(ctx context.Context) ([]byte, error) { return readWriterItemBytes(ctx, src, it) },
			SkipAsTarget: !inPack || it.useStoredDelta,
			SkipMissing:  !inPack,
		}
	}
	results, err := delta.Search(ctx, winEntries, delta.SearchOptions{
		Window: opts.Window, Threads: opts.Threads,
		SearchSize: opts.SearchSize, WindowMemory: opts.WindowMemory,
		Filter: delta.CandidateFilterFunc(func(targetID, baseID object.ID) bool {
			return admissible(allByID[targetID], allByID[baseID])
		}),
	})
	if err != nil {
		return err
	}
	for targetID, res := range results {
		it := byID[targetID]
		it.useComputedDelta, it.useStoredWhole, it.deltaBaseID, it.deltaBaseSize, it.computedDelta = true, false, res.BaseID, allByID[res.BaseID].objectSize, res.Delta
	}
	sanitizeDeltaChains(searchOrder, byID, opts.Depth, opts.ReuseObjects)
	return nil
}

func orderWriterItems(items []*writerItem, byID map[object.ID]*writerItem, opts WriteOptions) []*writerItem {
	baseOrder := slices.Clone(items)
	if opts.PathWalk || opts.CoreIsland.IsSet() {
		slices.SortStableFunc(baseOrder, func(a, b *writerItem) int {
			c, _ := compareCoreAndPathWalk(a, b, opts.PathWalk)
			return c
		})
	}
	emitted := make(map[object.ID]bool, len(baseOrder))
	out := make([]*writerItem, 0, len(baseOrder))
	var emit func(it *writerItem)
	emit = func(it *writerItem) {
		if emitted[it.id] {
			return
		}
		if it.useStoredDelta || it.useComputedDelta {
			if baseItem, inPack := byID[it.deltaBaseID]; inPack && !emitted[baseItem.id] {
				emit(baseItem)
			}
		}
		emitted[it.id], out = true, append(out, it)
	}
	for _, it := range baseOrder {
		emit(it)
	}
	return out
}

func isStaleReuseErr(err error) bool {
	return errors.Is(err, ErrStalePin) || errors.Is(err, object.ErrStale)
}

func verifyReusedStoredPayload(id object.ID, se StoredEntry, expectedBaseSize uint64, payload []byte, crcVerified bool) error {
	if uint64(len(payload)) != se.CompressedSize {
		return &object.CorruptError{ID: id, Detail: "stored entry stream length disagrees with declared compressed size"}
	}
	if len(payload) < 6 {
		return &object.CorruptError{ID: id, Detail: "truncated zlib stream in reused stored entry"}
	}
	if zErr := validateZlibHeaderBytes(payload, 0); zErr != nil {
		return &object.CorruptError{ID: id, Detail: zErr.Error()}
	}
	if !se.IsDelta && se.UncompressedSize != se.ObjectSize {
		return &object.CorruptError{ID: id, Detail: "stored whole entry uncompressed size disagrees with object size"}
	}
	if crcVerified {
		return nil
	}
	br := bytes.NewReader(payload)
	inflated, _, zErr := zlibstream.InflateByteReaderExact(br, se.UncompressedSize, false)
	if zErr != nil {
		return &object.CorruptError{ID: id, Detail: zErr.Error()}
	}
	if br.Len() != 0 {
		return &object.CorruptError{ID: id, Detail: "stored entry stream contains trailing bytes after zlib trailer"}
	}
	if se.IsDelta {
		srcSize, resultSize, dErr := delta.ValidateWithoutBase(inflated, 0)
		if dErr != nil {
			return &object.CorruptError{ID: id, Detail: dErr.Error()}
		}
		if srcSize != expectedBaseSize {
			return &object.CorruptError{ID: id, Detail: "stored delta source size disagrees with base object size"}
		}
		if resultSize != se.ObjectSize {
			return &object.CorruptError{ID: id, Detail: "stored delta target size disagrees with declared object size"}
		}
	}
	return nil
}

func encodeItemParts(
	ctx context.Context,
	src object.Reader,
	it *writerItem,
	entryOffset uint64,
	emittedOffsets map[object.ID]uint64,
	allowOFS, allowExternalDelta bool,
	compLevel int,
) (hdrBytes, baseRefBytes, compBytes []byte, we WrittenEntry, err error) {
	_, baseEmitted := emittedOffsets[it.deltaBaseID]
	canUseStoredDelta := it.useStoredDelta && (allowExternalDelta || baseEmitted)
	canUseComputedDelta := it.useComputedDelta && (allowExternalDelta || baseEmitted)

	var (
		uncompSize, baseOffset uint64
		baseID                 object.ID
		isDelta, havePayload   bool
	)

	reuseStoredWhole := it.useStoredWhole || (!canUseComputedDelta && !it.useStoredDelta && it.storedAvailable && !it.storedIsDelta)
	if it.storedAvailable && (reuseStoredWhole || canUseStoredDelta) {
		se, avail, seErr := ReadStoredEntry(ctx, src, it.id)
		if seErr != nil {
			if !isStaleReuseErr(seErr) {
				return nil, nil, nil, WrittenEntry{}, object.AttachSourceErrorID(it.id, seErr)
			}
		} else if avail {
			pinValid := se.Pin == nil || se.Pin.Valid()
			compatible := pinValid && se.Kind == it.kind && ((!se.IsDelta && (reuseStoredWhole || canUseStoredDelta)) ||
				(se.IsDelta && canUseStoredDelta && se.BaseID == it.deltaBaseID))
			if compatible {
				crcVerified := isCRCVerifiedStream(se.Stream)
				payload, rErr := io.ReadAll(se.Stream)
				cErr := se.Close()
				if rErr == nil && cErr == nil {
					if vErr := verifyReusedStoredPayload(it.id, se, it.deltaBaseSize, payload, crcVerified); vErr != nil {
						return nil, nil, nil, WrittenEntry{}, object.AttachSourceErrorID(it.id, vErr)
					}
					compBytes = payload
					uncompSize = se.UncompressedSize
					isDelta = se.IsDelta
					havePayload = true
				} else if err := cmp.Or(rErr, cErr); !isStaleReuseErr(err) {
					return nil, nil, nil, WrittenEntry{}, object.AttachSourceErrorID(it.id, err)
				}
			} else {
				_ = se.Close()
			}
		}
	}

	if !havePayload {
		rawPayload := it.computedDelta
		if canUseComputedDelta && len(rawPayload) > 0 {
			isDelta = true
		} else if rawPayload, err = readWriterItemBytes(ctx, src, it); err != nil {
			return nil, nil, nil, WrittenEntry{}, err
		}
		if compBytes, err = DeflateZlib(rawPayload, compLevel); err != nil {
			return nil, nil, nil, WrittenEntry{}, err
		}
		uncompSize = uint64(len(rawPayload))
	}

	if isDelta {
		baseID = it.deltaBaseID
		if baseOff, ok := emittedOffsets[baseID]; allowOFS && ok {
			baseOffset = baseOff
			if hdrBytes, err = EncodeEntryHeader(EntryOFSDelta, uncompSize); err == nil {
				baseRefBytes, err = EncodeOFSDeltaOffset(entryOffset - baseOff)
			}
		} else if hdrBytes, err = EncodeEntryHeader(EntryRefDelta, uncompSize); err == nil {
			baseRefBytes = slices.Clone(baseID.RawBytes())
		}
	} else if wType, wErr := WireEntryTypeFromKind(it.kind); wErr != nil {
		err = wErr
	} else {
		hdrBytes, err = EncodeEntryHeader(wType, uncompSize)
	}
	if err != nil {
		return nil, nil, nil, WrittenEntry{}, err
	}
	return hdrBytes, baseRefBytes, compBytes, WrittenEntry{
		ID: it.id, Offset: entryOffset, CRC32: ComputeEntryCRC32(hdrBytes, baseRefBytes, compBytes), Kind: it.kind,
		UncompressedSize: uncompSize, CompressedSize: uint64(len(compBytes)),
		IsDelta: isDelta, BaseID: baseID, BaseOffset: baseOffset,
	}, nil
}

func resolveVersionAndLevel(opts WriteOptions) (uint32, int) {
	return cmp.Or(opts.Version, Version2), opts.CompressionLevel
}

// WrittenPackStream is a forward-only streaming pack reader that exposes
// the emitted entry table and trailer checksum once EOF has been reached.
type WrittenPackStream interface {
	io.ReadCloser
	WrittenEntries() []WrittenEntry
	PackChecksum() object.ID
}

// WrittenEntry records the offset, CRC-32 checksum, and representation metadata of an entry emitted by a pack writer.
type WrittenEntry struct {
	ID, BaseID                                           object.ID
	Offset, UncompressedSize, CompressedSize, BaseOffset uint64
	CRC32                                                uint32
	Kind                                                 object.Kind
	IsDelta                                              bool
}

// OpenWriter opens a forward-only [WrittenPackStream] that encodes requestedIDs from src under opts.
func OpenWriter(ctx context.Context, src object.Reader, requestedIDs []object.ID, opts WriteOptions) (WrittenPackStream, error) {
	if opts.MaxPackSize > 0 {
		return nil, &InvalidOptionsError{Field: "MaxPackSize", Value: strconv.FormatInt(opts.MaxPackSize, 10), Reason: "OpenWriter streams a single pack; use WriteSplitTo, WriteSplit, or Write for size-split pack output"}
	}
	format, items, err := prepareWriterPlan(ctx, src, requestedIDs, opts)
	if err != nil {
		return nil, err
	}
	version, compLevel := resolveVersionAndLevel(opts)
	hdr, _ := EncodeHeader(version, uint32(len(items)))
	rawHasher, _ := object.NewRawHasher(format)
	_, _ = rawHasher.Write(hdr[:])
	return &packOutputStream{
		ctx: ctx, src: src, format: format, allowOFS: opts.AllowOFSDelta, compLevel: compLevel,
		items: items, emittedOffsets: make(map[object.ID]uint64, len(items)),
		entries: make([]WrittenEntry, 0, len(items)),
		hasher:  rawHasher, outOffset: HeaderSize, pendingBuf: *bytes.NewBuffer(hdr[:]),
	}, nil
}

type packOutputStream struct {
	ctx                context.Context
	src                object.Reader
	format             object.Format
	allowOFS, closed   bool
	compLevel, nextIdx int
	items              []*writerItem
	emittedOffsets     map[object.ID]uint64
	entries            []WrittenEntry
	hasher             *object.RawHasher
	packChecksum       object.ID
	outOffset          uint64
	pendingBuf         bytes.Buffer
	failedErr          error
}

// WrittenEntries returns the entries emitted by the stream once EOF has been reached.
func (s *packOutputStream) WrittenEntries() []WrittenEntry { return slices.Clone(s.entries) }

// PackChecksum returns the pack trailer checksum once EOF has been reached.
func (s *packOutputStream) PackChecksum() object.ID { return s.packChecksum }

func (s *packOutputStream) Read(p []byte) (int, error) {
	if s.closed {
		return 0, fs.ErrClosed
	}
	if err := cmp.Or(checkContext(s.ctx), s.failedErr); err != nil {
		s.failedErr = err
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if s.pendingBuf.Len() == 0 {
		if s.nextIdx < len(s.items) {
			it := s.items[s.nextIdx]
			s.items[s.nextIdx] = nil
			s.nextIdx++
			hdrB, baseRefB, compB, we, err := encodeItemParts(s.ctx, s.src, it, s.outOffset, s.emittedOffsets, s.allowOFS, true, s.compLevel)
			if err != nil {
				s.failedErr = err
				return 0, err
			}
			entryLen := uint64(len(hdrB)) + uint64(len(baseRefB)) + uint64(len(compB))
			s.emittedOffsets[it.id] = we.Offset
			s.outOffset += entryLen
			s.entries = append(s.entries, we)
			_, _ = s.hasher.Write(hdrB)
			_, _ = s.hasher.Write(baseRefB)
			_, _ = s.hasher.Write(compB)
			s.pendingBuf.Reset()
			s.pendingBuf.Grow(int(entryLen))
			_, _ = s.pendingBuf.Write(hdrB)
			_, _ = s.pendingBuf.Write(baseRefB)
			_, _ = s.pendingBuf.Write(compB)
		} else if s.nextIdx == len(s.items) {
			s.nextIdx++
			s.items = nil
			sum, _ := s.hasher.SumID()
			s.packChecksum = sum
			s.pendingBuf.Reset()
			_, _ = s.pendingBuf.Write(sum.RawBytes())
			s.outOffset += uint64(s.format.RawSize())
		} else {
			return 0, io.EOF
		}
	}
	return s.pendingBuf.Read(p)
}

func (s *packOutputStream) Close() error {
	s.closed = true
	s.items = nil
	s.pendingBuf.Reset()
	return nil
}

// StreamWriteResult reports the metadata and trailer checksum of one pack written
// by [WriteTo] or [WriteSplitTo] without retaining the encoded pack bytes in memory.
type StreamWriteResult struct {
	Ordinal      int
	ObjectIDs    []object.ID
	Entries      []WrittenEntry
	ByteCount    uint64
	PackChecksum object.ID
}

// WriteTo streams a single encoded pack for requestedIDs from src directly into w.
func WriteTo(ctx context.Context, w io.Writer, src object.Reader, requestedIDs []object.ID, opts WriteOptions) (*StreamWriteResult, error) {
	if w == nil {
		panic("pack: nil io.Writer in WriteTo is misuse")
	}
	ws, err := OpenWriter(ctx, src, requestedIDs, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ws.Close() }()
	written, err := io.Copy(sinkErrorWriter{w: w}, ws)
	if err != nil {
		return nil, err
	}
	entries := ws.WrittenEntries()
	ids := make([]object.ID, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	return &StreamWriteResult{
		Ordinal:      0,
		ObjectIDs:    ids,
		Entries:      entries,
		ByteCount:    uint64(written),
		PackChecksum: ws.PackChecksum(),
	}, nil
}

func classifySinkError(err error) error {
	if err == nil || isContextErr(err) || errors.Is(err, object.ErrStorageFailure) {
		return err
	}
	return &object.StorageFailureError{Cause: err}
}

type sinkErrorWriter struct {
	w io.Writer
}

func (s sinkErrorWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		return n, classifySinkError(err)
	}
	if n != len(p) {
		return n, &object.StorageFailureError{Cause: io.ErrShortWrite}
	}
	return n, nil
}

func writeAllParts(w io.Writer, parts ...[]byte) error {
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		n, err := w.Write(p)
		if err != nil {
			return classifySinkError(err)
		}
		if n != len(p) {
			return &object.StorageFailureError{Cause: io.ErrShortWrite}
		}
	}
	return nil
}

func hashRandomAccessPrefix(ctx context.Context, format object.Format, r io.ReaderAt, dataEnd uint64) (object.ID, error) {
	hasher, err := object.NewRawHasher(format)
	if err != nil {
		return object.ID{}, err
	}
	var buf [packInputChunkBytes]byte
	for off := uint64(0); off < dataEnd; {
		if err := checkContext(ctx); err != nil {
			return object.ID{}, err
		}
		toRead := int(min(uint64(len(buf)), dataEnd-off))
		n, rErr := r.ReadAt(buf[:toRead], int64(off))
		if n < 0 || n > toRead {
			return object.ID{}, &object.StorageFailureError{Cause: &object.InvalidContentReadError{Count: n, BufferSize: toRead}}
		}
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
			off += uint64(n)
		}
		if rErr != nil {
			if off == dataEnd && errors.Is(rErr, io.EOF) {
				break
			}
			return object.ID{}, classifySinkError(rErr)
		}
		if n == 0 {
			return object.ID{}, &object.StorageFailureError{Cause: io.ErrUnexpectedEOF}
		}
	}
	return hasher.SumID()
}

// WriteSplitTo streams one or more size-split packs directly to sinks opened by
// openSink(ordinal). When opts.MaxPackSize == 0, bytes stream in a single
// forward pass without seeking; when opts.MaxPackSize > 0 and the sink
// implements both io.WriterAt and io.ReaderAt (such as *os.File), entries
// stream directly to disk and patch the 12-byte header and trailer without
// buffering the pack in memory.
func WriteSplitTo(
	ctx context.Context,
	openSink func(ordinal int) (io.WriteCloser, error),
	src object.Reader,
	requestedIDs []object.ID,
	opts WriteOptions,
) ([]StreamWriteResult, error) {
	if openSink == nil {
		panic("pack: nil openSink callback in WriteSplitTo is misuse")
	}
	if opts.MaxPackSize == 0 {
		ws, err := OpenWriter(ctx, src, requestedIDs, opts)
		if err != nil {
			return nil, err
		}
		defer func() { _ = ws.Close() }()
		sink, err := openSink(0)
		if err != nil {
			return nil, err
		}
		written, copyErr := io.Copy(sinkErrorWriter{w: sink}, ws)
		closeErr := classifySinkError(sink.Close())
		if err := cmp.Or(copyErr, closeErr); err != nil {
			return nil, err
		}
		entries := ws.WrittenEntries()
		ids := make([]object.ID, len(entries))
		for i, e := range entries {
			ids[i] = e.ID
		}
		return []StreamWriteResult{{
			Ordinal:      0,
			ObjectIDs:    ids,
			Entries:      entries,
			ByteCount:    uint64(written),
			PackChecksum: ws.PackChecksum(),
		}}, nil
	}

	format, items, err := prepareWriterPlan(ctx, src, requestedIDs, opts)
	if err != nil {
		return nil, err
	}
	version, compLevel := resolveVersionAndLevel(opts)
	rawSize, maxSize := uint64(format.RawSize()), uint64(opts.MaxPackSize)
	var results []StreamWriteResult

	type randomAccessSink interface {
		io.WriterAt
		io.ReaderAt
	}

	var (
		hasPending bool
		pendItem   *writerItem
	)

	for idx, ordinal := 0, 0; idx < len(items) || hasPending || ordinal == 0; ordinal++ {
		sink, oErr := openSink(ordinal)
		if oErr != nil {
			return results, oErr
		}
		raSink, isRA := sink.(randomAccessSink)

		var memBuf bytes.Buffer
		hdrPlaceholder, _ := EncodeHeader(version, 0)
		if isRA {
			if wErr := writeAllParts(sink, hdrPlaceholder[:]); wErr != nil {
				_ = sink.Close()
				return results, wErr
			}
		} else {
			_, _ = memBuf.Write(hdrPlaceholder[:])
		}

		curOffset := uint64(HeaderSize)
		var packWritten []WrittenEntry
		var packIDs []object.ID
		packOffsets := make(map[object.ID]uint64)

		for idx < len(items) || hasPending {
			var (
				it                    *writerItem
				hdrB, baseRefB, compB []byte
				we                    WrittenEntry
			)
			if hasPending && curOffset == HeaderSize {
				// Re-encode at offset 12 in the new split pack!
				it = pendItem
				hasPending, pendItem = false, nil
				var eErr error
				hdrB, baseRefB, compB, we, eErr = encodeItemParts(ctx, src, it, curOffset, packOffsets, opts.AllowOFSDelta, false, compLevel)
				if eErr != nil {
					_ = sink.Close()
					return results, eErr
				}
			} else {
				it = items[idx]
				if err := checkContext(ctx); err != nil {
					_ = sink.Close()
					return results, object.AttachSourceErrorID(it.id, err)
				}
				var eErr error
				hdrB, baseRefB, compB, we, eErr = encodeItemParts(ctx, src, it, curOffset, packOffsets, opts.AllowOFSDelta, false, compLevel)
				if eErr != nil {
					_ = sink.Close()
					return results, eErr
				}
				idx++
			}
			entryLen := uint64(len(hdrB)) + uint64(len(baseRefB)) + uint64(len(compB))
			if maxSize > 0 && len(packWritten) > 0 && curOffset+entryLen+rawSize >= maxSize {
				hasPending, pendItem = true, it
				break
			}
			packOffsets[it.id] = curOffset
			if isRA {
				if wErr := writeAllParts(sink, hdrB, baseRefB, compB); wErr != nil {
					_ = sink.Close()
					return results, wErr
				}
			} else {
				_, _ = memBuf.Write(hdrB)
				_, _ = memBuf.Write(baseRefB)
				_, _ = memBuf.Write(compB)
			}
			curOffset += entryLen
			packWritten = append(packWritten, we)
			packIDs = append(packIDs, it.id)
			if idx > 0 && idx-1 < len(items) {
				items[idx-1] = nil
			}
		}

		finalHdr, _ := EncodeHeader(version, uint32(len(packWritten)))
		var packSum object.ID
		var totalBytes uint64
		if isRA {
			if curOffset > uint64(math.MaxInt64) {
				_ = sink.Close()
				return results, &object.StorageFailureError{Cause: errors.New("split pack size overflows int64")}
			}
			if n, wErr := raSink.WriteAt(finalHdr[:], 0); wErr != nil {
				_ = sink.Close()
				return results, classifySinkError(wErr)
			} else if n != HeaderSize {
				_ = sink.Close()
				return results, &object.StorageFailureError{Cause: io.ErrShortWrite}
			}
			var hErr error
			packSum, hErr = hashRandomAccessPrefix(ctx, format, raSink, curOffset)
			if hErr != nil {
				_ = sink.Close()
				return results, hErr
			}
			rawSum := packSum.RawBytes()
			if n, wErr := raSink.WriteAt(rawSum, int64(curOffset)); wErr != nil {
				_ = sink.Close()
				return results, classifySinkError(wErr)
			} else if n != len(rawSum) {
				_ = sink.Close()
				return results, &object.StorageFailureError{Cause: io.ErrShortWrite}
			}
			totalBytes = curOffset + rawSize
		} else {
			copy(memBuf.Bytes()[:HeaderSize], finalHdr[:])
			var hErr error
			packSum, hErr = ComputeRawStreamDigest(format, memBuf.Bytes())
			if hErr != nil {
				_ = sink.Close()
				return results, hErr
			}
			_, _ = memBuf.Write(packSum.RawBytes())
			totalBytes = uint64(memBuf.Len())
			if wErr := writeAllParts(sink, memBuf.Bytes()); wErr != nil {
				_ = sink.Close()
				return results, wErr
			}
		}
		if cErr := sink.Close(); cErr != nil {
			return results, classifySinkError(cErr)
		}
		results = append(results, StreamWriteResult{
			Ordinal:      ordinal,
			ObjectIDs:    packIDs,
			Entries:      packWritten,
			ByteCount:    totalBytes,
			PackChecksum: packSum,
		})
	}
	return results, nil
}

// WriteResult reports the completed pack bytes, entry metadata, and trailer checksum produced by Write.
type WriteResult struct {
	PackBytes    []byte
	PackChecksum object.ID
	ObjectIDs    []object.ID
	Entries      []WrittenEntry
	ByteCount    uint64
	Splits       []SplitPackResult
}

// Write encodes requestedIDs from src into a single pack or size-split packs and returns WriteResult.
func Write(ctx context.Context, src object.Reader, requestedIDs []object.ID, opts WriteOptions) (*WriteResult, error) {
	splits, err := WriteSplit(ctx, src, requestedIDs, opts)
	if err != nil || len(splits.Packs) == 0 {
		return &WriteResult{}, err
	}
	first := splits.Packs[0]
	res := &WriteResult{PackBytes: first.PackBytes, PackChecksum: first.PackChecksum, Entries: slices.Clone(first.Entries)}
	if opts.MaxPackSize > 0 {
		res.Splits = splits.Packs
	}
	for _, sp := range splits.Packs {
		res.ObjectIDs, res.ByteCount = append(res.ObjectIDs, sp.ObjectIDs...), res.ByteCount+sp.ByteCount
	}
	return res, nil
}

// SplitPackResult describes one pack stream produced by WriteSplit.
type SplitPackResult struct {
	Ordinal      int
	ObjectIDs    []object.ID
	Entries      []WrittenEntry
	ByteCount    uint64
	PackChecksum object.ID
	PackBytes    []byte
	Completed    bool
	Err          error
}

// WriteSplitResult reports the sequence of split packs produced by WriteSplit.
type WriteSplitResult struct {
	Packs []SplitPackResult
	Err   error
}

// WriteSplit encodes requestedIDs from src into one or more size-split packs bounded by opts.MaxPackSize.
func WriteSplit(ctx context.Context, src object.Reader, requestedIDs []object.ID, opts WriteOptions) (*WriteSplitResult, error) {
	format, items, err := prepareWriterPlan(ctx, src, requestedIDs, opts)
	if err != nil {
		return nil, err
	}

	version, compLevel := resolveVersionAndLevel(opts)
	rawSize, maxSize := uint64(format.RawSize()), uint64(opts.MaxPackSize)
	res := &WriteSplitResult{}

	for idx, ordinal := 0, 0; idx < len(items) || ordinal == 0; ordinal++ {
		var packBuf bytes.Buffer
		hdr, _ := EncodeHeader(version, 0)
		_, _ = packBuf.Write(hdr[:])
		var packWritten []WrittenEntry
		var packIDs []object.ID
		packOffsets := make(map[object.ID]uint64)
		failSplit := func(err error) (*WriteSplitResult, error) {
			res.Packs, res.Err = append(res.Packs, SplitPackResult{Ordinal: ordinal, ObjectIDs: packIDs, Entries: packWritten, Err: err}), err
			return res, err
		}

		for idx < len(items) {
			it := items[idx]
			if err := checkContext(ctx); err != nil {
				return failSplit(object.AttachSourceErrorID(it.id, err))
			}
			curOffset := uint64(packBuf.Len())
			hdrB, baseRefB, compB, we, eErr := encodeItemParts(ctx, src, it, curOffset, packOffsets, opts.AllowOFSDelta, maxSize == 0, compLevel)
			if eErr != nil {
				return failSplit(eErr)
			}
			entryLen := uint64(len(hdrB)) + uint64(len(baseRefB)) + uint64(len(compB))
			if maxSize > 0 && len(packWritten) > 0 && curOffset+entryLen+rawSize >= maxSize {
				break
			}
			packOffsets[it.id] = curOffset
			_, _ = packBuf.Write(hdrB)
			_, _ = packBuf.Write(baseRefB)
			_, _ = packBuf.Write(compB)
			packWritten, packIDs = append(packWritten, we), append(packIDs, it.id)
			items[idx] = nil
			idx++
		}

		hdr, _ = EncodeHeader(version, uint32(len(packWritten)))
		copy(packBuf.Bytes()[:HeaderSize], hdr[:])
		packSum, hErr := ComputeRawStreamDigest(format, packBuf.Bytes())
		if hErr != nil {
			return failSplit(hErr)
		}
		_, _ = packBuf.Write(packSum.RawBytes())
		res.Packs = append(res.Packs, SplitPackResult{
			Ordinal: ordinal, ObjectIDs: packIDs, Entries: packWritten,
			ByteCount: uint64(packBuf.Len()), PackChecksum: packSum, PackBytes: packBuf.Bytes(), Completed: true,
		})
	}
	return res, nil
}
