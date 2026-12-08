package translate

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
)

// Pair associates a native storage object ID with its compatibility-format ID.
type Pair struct {
	StorageID, CompatID object.ID
}

// MappingTable is the narrow bidirectional cross-hash ID mapping contract.
type MappingTable interface {
	Location() string
	StorageFormat() object.Format
	CompatFormat() object.Format
	LookupStorage(ctx context.Context, storageID object.ID) (object.ID, error)
	LookupCompat(ctx context.Context, compatID object.ID) (object.ID, error)
	MatchCompatPrefix(ctx context.Context, hexPrefix string) ([]Pair, error)
	PutPairs(ctx context.Context, pairs ...Pair) error
}

// PairScanner is an optional capability for enumerating explicit pairs in a MappingTable.
type PairScanner interface {
	EachPair(ctx context.Context, fn func(Pair) error) error
}

// TableReplacer is an optional capability for atomically replacing all explicit pairs in a MappingTable.
type TableReplacer interface {
	ReplaceAll(ctx context.Context, pairs ...Pair) error
}

type boundedPairPutter interface {
	PutPairsWithWait(ctx context.Context, waitBound time.Duration, pairs ...Pair) error
}

type tableSnapshot struct {
	pairs               []Pair
	byStorage, byCompat map[object.ID]object.ID
}

// MemoryTable is an in-memory concurrency-safe MappingTable.
type MemoryTable struct {
	location                    string
	storageFormat, compatFormat object.Format
	writeSem                    chan struct{}
	stateMu                     sync.RWMutex
	snap                        tableSnapshot
}

var (
	_ MappingTable  = (*MemoryTable)(nil)
	_ PairScanner   = (*MemoryTable)(nil)
	_ TableReplacer = (*MemoryTable)(nil)
)

func validateTableFormats(s, c object.Format) error {
	if err := cmp.Or(checkFormat(s), checkFormat(c)); err != nil {
		return err
	}
	if s == c {
		return &object.FormatMismatchError{Expected: s, Actual: c}
	}
	return nil
}

func admitTableID(id object.ID, want object.Format) error {
	if err := checkIDFormat(id, want); err != nil {
		return err
	}
	if !id.IsSet() || id.IsNull() {
		return &object.InvalidLookupArgumentError{ID: id}
	}
	return nil
}

func admitHexPrefix(format object.Format, hexPrefix string) (string, error) {
	if !format.Valid() || len(hexPrefix) > format.HexSize() ||
		slices.ContainsFunc([]byte(hexPrefix), func(c byte) bool { return (c < '0' || c > '9') && (c|0x20 < 'a' || c|0x20 > 'f') }) {
		return "", &object.InvalidPrefixError{Format: format, Prefix: hexPrefix}
	}
	return strings.ToLower(hexPrefix), nil
}

// OppositeFormat returns the opposite Git object format (SHA1 <-> SHA256).
func OppositeFormat(f object.Format) (object.Format, error) {
	if err := checkFormat(f); err != nil {
		return 0, err
	}
	return f ^ (object.SHA1 ^ object.SHA256), nil
}

// ConstantPairs returns the implicit constant pairs (empty blob and empty tree)
// for storageFormat and its opposite compatibility format.
func ConstantPairs(storageFormat object.Format) ([2]Pair, error) {
	compatFormat, err := OppositeFormat(storageFormat)
	if err != nil {
		return [2]Pair{}, err
	}
	return [2]Pair{
		{StorageID: storageFormat.EmptyBlobID(), CompatID: compatFormat.EmptyBlobID()},
		{StorageID: storageFormat.EmptyTreeID(), CompatID: compatFormat.EmptyTreeID()},
	}, nil
}

func buildTableSnapshot(storageFormat, compatFormat object.Format, pairs []Pair, tablePath string) (tableSnapshot, error) {
	if err := validateTableFormats(storageFormat, compatFormat); err != nil {
		return tableSnapshot{}, err
	}
	for _, p := range pairs {
		if err := cmp.Or(admitTableID(p.StorageID, storageFormat), admitTableID(p.CompatID, compatFormat)); err != nil {
			return tableSnapshot{}, err
		}
	}
	constants, _ := ConstantPairs(storageFormat)
	byStorage, byCompat := make(map[object.ID]object.ID, len(pairs)+2), make(map[object.ID]object.ID, len(pairs)+2)
	for _, c := range constants {
		byStorage[c.StorageID], byCompat[c.CompatID] = c.CompatID, c.StorageID
	}
	unique := make([]Pair, 0, len(pairs))
	var seenConst [2]bool
	for _, p := range pairs {
		ec, hadStorage := byStorage[p.StorageID]
		if hadStorage && ec != p.CompatID {
			return tableSnapshot{}, &TranslationConflictError{
				ID:                   p.StorageID,
				ExistingStorageID:    p.StorageID,
				ExistingCompatID:     ec,
				ConflictingStorageID: p.StorageID,
				ConflictingCompatID:  p.CompatID,
				Location:             tablePath,
				Reason:               "storage id mapped to multiple compatibility ids",
			}
		}
		if es, ok := byCompat[p.CompatID]; ok && es != p.StorageID {
			return tableSnapshot{}, &TranslationConflictError{
				ID:                   p.CompatID,
				ExistingStorageID:    es,
				ExistingCompatID:     p.CompatID,
				ConflictingStorageID: p.StorageID,
				ConflictingCompatID:  p.CompatID,
				Location:             tablePath,
				Reason:               "compatibility id mapped to multiple storage ids",
			}
		}
		switch {
		case p == constants[0]:
			if !seenConst[0] {
				seenConst[0], unique = true, append(unique, p)
			}
		case p == constants[1]:
			if !seenConst[1] {
				seenConst[1], unique = true, append(unique, p)
			}
		case !hadStorage:
			byStorage[p.StorageID], byCompat[p.CompatID] = p.CompatID, p.StorageID
			unique = append(unique, p)
		}
	}
	slices.SortFunc(unique, func(a, b Pair) int { return a.StorageID.Compare(b.StorageID) })
	return tableSnapshot{pairs: unique, byStorage: byStorage, byCompat: byCompat}, nil
}

// ValidatePairs validates bijection, format agreement, and constant-pair consistency,
// returning deduplicated pairs sorted by StorageID.
func ValidatePairs(storageFormat, compatFormat object.Format, pairs []Pair, tablePath string) ([]Pair, error) {
	if err := validateTableFormats(storageFormat, compatFormat); err != nil {
		return nil, err
	}
	if len(pairs) == 0 {
		return []Pair{}, nil
	}
	constants, _ := ConstantPairs(storageFormat)
	sorted := make([]Pair, len(pairs))
	strictlyIncreasing := true
	hasConstConflict := false
	for i, p := range pairs {
		if err := cmp.Or(admitTableID(p.StorageID, storageFormat), admitTableID(p.CompatID, compatFormat)); err != nil {
			return nil, err
		}
		for _, c := range constants {
			if (p.StorageID == c.StorageID) != (p.CompatID == c.CompatID) {
				hasConstConflict = true
			}
		}
		if i > 0 && sorted[i-1].StorageID.Compare(p.StorageID) >= 0 {
			strictlyIncreasing = false
		}
		sorted[i] = p
	}
	if hasConstConflict {
		snap, err := buildTableSnapshot(storageFormat, compatFormat, pairs, tablePath)
		return snap.pairs, err
	}
	unique := sorted
	if !strictlyIncreasing {
		slices.SortFunc(sorted, func(a, b Pair) int {
			if c := a.StorageID.Compare(b.StorageID); c != 0 {
				return c
			}
			return a.CompatID.Compare(b.CompatID)
		})
		unique = sorted[:1]
		for i := 1; i < len(sorted); i++ {
			if sorted[i].StorageID == sorted[i-1].StorageID {
				if sorted[i].CompatID != sorted[i-1].CompatID {
					snap, err := buildTableSnapshot(storageFormat, compatFormat, pairs, tablePath)
					return snap.pairs, err
				}
				continue
			}
			unique = append(unique, sorted[i])
		}
	}
	if len(unique) > 1 {
		seenCompat := make(map[object.ID]struct{}, len(unique))
		for _, p := range unique {
			if _, dup := seenCompat[p.CompatID]; dup {
				snap, err := buildTableSnapshot(storageFormat, compatFormat, pairs, tablePath)
				return snap.pairs, err
			}
			seenCompat[p.CompatID] = struct{}{}
		}
	}
	return unique, nil
}

// NewMemoryTable constructs an in-memory MappingTable for storageFormat.
func NewMemoryTable(storageFormat object.Format, location string, initialPairs ...Pair) (*MemoryTable, error) {
	compatFormat, err := OppositeFormat(storageFormat)
	if err != nil {
		return nil, err
	}
	location = cmp.Or(location, "memory:mapping-table")
	snap, err := buildTableSnapshot(storageFormat, compatFormat, initialPairs, location)
	if err != nil {
		return nil, err
	}
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	return &MemoryTable{
		location:      location,
		storageFormat: storageFormat,
		compatFormat:  compatFormat,
		writeSem:      sem,
		snap:          snap,
	}, nil
}

// Location returns the diagnostic location string of t.
func (t *MemoryTable) Location() string { return t.location }

// StorageFormat returns the native storage hash format of t.
func (t *MemoryTable) StorageFormat() object.Format { return t.storageFormat }

// CompatFormat returns the opposite compatibility hash format of t.
func (t *MemoryTable) CompatFormat() object.Format { return t.compatFormat }

func (t *MemoryTable) currentSnapshot() tableSnapshot {
	t.stateMu.RLock()
	defer t.stateMu.RUnlock()
	return t.snap
}

func (t *MemoryTable) lookup(ctx context.Context, id object.ID, srcFmt, dstFmt object.Format, byStorage bool) (object.ID, error) {
	must(ctx != nil)
	if err := cmp.Or(admitTableID(id, srcFmt), ctx.Err()); err != nil {
		return object.ID{}, err
	}
	snap := t.currentSnapshot()
	m := snap.byCompat
	if byStorage {
		m = snap.byStorage
	}
	if out, ok := m[id]; ok {
		return out, nil
	}
	return object.ID{}, &UnmappedIDError{ID: id, RequestedID: id, TargetFormat: dstFmt, Location: t.location}
}

// LookupStorage returns the compatibility-format ID mapped to native storage id.
func (t *MemoryTable) LookupStorage(ctx context.Context, id object.ID) (object.ID, error) {
	return t.lookup(ctx, id, t.storageFormat, t.compatFormat, true)
}

// LookupCompat returns the native storage ID mapped to compatibility-format id.
func (t *MemoryTable) LookupCompat(ctx context.Context, id object.ID) (object.ID, error) {
	return t.lookup(ctx, id, t.compatFormat, t.storageFormat, false)
}

// Pairs returns a sorted defensive copy of all explicit pairs stored in t.
func (t *MemoryTable) Pairs(ctx context.Context) ([]Pair, error) {
	must(ctx != nil)
	return slices.Clone(t.currentSnapshot().pairs), ctx.Err()
}

// EachPair invokes fn for each explicit [Pair] in t sorted by StorageID.
func (t *MemoryTable) EachPair(ctx context.Context, fn func(Pair) error) error {
	must(ctx != nil && fn != nil)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, p := range t.currentSnapshot().pairs {
		if err := cmp.Or(ctx.Err(), fn(p)); err != nil {
			return err
		}
	}
	return nil
}

// MatchCompatPrefix returns all mapped pairs (including implicit constant pairs) whose CompatID matches hexPrefix.
func (t *MemoryTable) MatchCompatPrefix(ctx context.Context, hexPrefix string) ([]Pair, error) {
	must(ctx != nil)
	normPrefix, err := admitHexPrefix(t.compatFormat, hexPrefix)
	if err := cmp.Or(err, ctx.Err()); err != nil {
		return nil, err
	}
	var matched []Pair
	for compatID, storageID := range t.currentSnapshot().byCompat {
		if object.MatchesPrefix(compatID, normPrefix) {
			matched = append(matched, Pair{StorageID: storageID, CompatID: compatID})
		}
	}
	slices.SortFunc(matched, func(a, b Pair) int { return a.CompatID.Compare(b.CompatID) })
	return matched, nil
}

func (t *MemoryTable) acquireWriteLock(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-t.writeSem:
		return func() { t.writeSem <- struct{}{} }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *MemoryTable) applyLocked(ctx context.Context, replaceAll bool, fn func(ctx context.Context, current []Pair) ([]Pair, error)) error {
	must(ctx != nil && fn != nil)
	release, err := t.acquireWriteLock(ctx)
	if err != nil {
		return err
	}
	defer release()
	current := slices.Clone(t.currentSnapshot().pairs)
	nextPairs, fErr := fn(ctx, current)
	if fErr != nil {
		return fErr
	}
	if !replaceAll {
		nextPairs = append(current, nextPairs...)
	}
	nextSnap, err := buildTableSnapshot(t.storageFormat, t.compatFormat, nextPairs, t.location)
	if err = cmp.Or(err, ctx.Err()); err != nil {
		return err
	}
	t.stateMu.Lock()
	t.snap = nextSnap
	t.stateMu.Unlock()
	return nil
}

// UpdateLocked runs fn under t's write lock and unions the returned pairs into t.
func (t *MemoryTable) UpdateLocked(ctx context.Context, fn func(context.Context, []Pair) ([]Pair, error)) error {
	return t.applyLocked(ctx, false, fn)
}

// ReplaceLocked runs fn under t's write lock and atomically replaces t's explicit pairs with the returned slice.
func (t *MemoryTable) ReplaceLocked(ctx context.Context, fn func(context.Context, []Pair) ([]Pair, error)) error {
	return t.applyLocked(ctx, true, fn)
}

// PutPairs validates and unions pairs into t.
func (t *MemoryTable) PutPairs(ctx context.Context, pairs ...Pair) error {
	return t.UpdateLocked(ctx, func(_ context.Context, c []Pair) ([]Pair, error) { return append(c, pairs...), nil })
}

// ReplaceAll validates and atomically replaces all explicit pairs in t with pairs.
func (t *MemoryTable) ReplaceAll(ctx context.Context, pairs ...Pair) error {
	return t.ReplaceLocked(ctx, func(_ context.Context, _ []Pair) ([]Pair, error) { return pairs, nil })
}

// VerifyAndImportPairs verifies candidate pairs against objects readable from r
// and records verified pairs into ts.Table().
func VerifyAndImportPairs(ctx context.Context, r object.Reader, ts *TranslatingStore, candidates []Pair, location string) error {
	if len(candidates) == 0 {
		return nil
	}
	sFmt, cFmt := ts.Table().StorageFormat(), ts.Table().CompatFormat()
	verifying := object.NewVerifyingReader(r)
	checker, hasChecker := object.UnwrapAs[object.Checker](r)
	hasObject := func(ctx context.Context, id object.ID) (bool, error) {
		if hasChecker {
			return checker.Has(ctx, id)
		}
		_, err := r.Object(ctx, id)
		if errors.Is(err, object.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	derived, visiting := make(map[object.ID]object.ID, len(candidates)), make(map[object.ID]bool)
	var verified []Pair
	var resolve LookupFunc
	resolve = func(ctx context.Context, id object.ID, _ object.Format) (object.ID, error) {
		if cID, ok := derived[id]; ok {
			return cID, nil
		}
		if cID, err := ts.Table().LookupStorage(ctx, id); err == nil {
			derived[id] = cID
			return cID, nil
		} else if !errors.Is(err, ErrUnmappedID) {
			return object.ID{}, err
		}
		if visiting[id] {
			return object.ID{}, &UntranslatableObjectError{ID: id, Reason: "object dependency cycle detected"}
		}
		visiting[id] = true
		defer delete(visiting, id)
		obj, err := verifying.Object(ctx, id)
		if err != nil {
			return object.ID{}, pick[error](errors.Is(err, object.ErrNotFound), &UnmappedIDError{ID: id, TargetFormat: cFmt}, err)
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return object.ID{}, err
		}
		conv, err := ConvertObjectWithOptions(ctx, obj.Kind(), raw, sFmt, cFmt, resolve, ts.ConvertOptions())
		if err == nil {
			derived[id], verified = conv.ID, append(verified, Pair{StorageID: id, CompatID: conv.ID})
		}
		return conv.ID, err
	}
	for _, p := range candidates {
		if ok, err := hasObject(ctx, p.StorageID); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		cID, err := resolve(ctx, p.StorageID, cFmt)
		if err := cmp.Or(err, errIf(cID != p.CompatID, &TranslationConflictError{ID: p.StorageID, ExistingStorageID: p.StorageID, ExistingCompatID: p.CompatID, ConflictingStorageID: p.StorageID, ConflictingCompatID: cID, Location: location, Reason: "mapped compatibility id disagrees with derived object content"})); err != nil {
			return err
		}
	}
	return pick(len(verified) == 0, nil, ts.Table().PutPairs(ctx, verified...))
}
