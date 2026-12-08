package reftable

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"math"
	"reflect"
	"slices"
	"strings"
)

// StackTable pairs a listed table basename with its open [TableReader].
type StackTable struct {
	Name   string
	Reader *TableReader
}

// StackReader provides an N-way merged read view over an ordered slice of
// immutable [StackTable]s (oldest to newest), implementing [reference.Formatter],
// [reference.Reader], [reference.Scanner], [reference.PeeledScanner],
// [reflog.HistoryReader], and [reference.ObjectIndexReader] without filesystem
// or lockfile dependencies.
type StackReader struct {
	format         object.Format
	tables         []StackTable
	maxUpdateIndex uint64
	validator      reference.Validator
}

var _ reference.PeeledScanner = (*StackReader)(nil)

// NewStackReader constructs an N-way merged [StackReader] over tables (ordered
// oldest to newest), enforcing hash-format agreement and increasing non-overlapping
// update-index ranges across successive non-empty tables.
func NewStackReader(format object.Format, tables []StackTable) (*StackReader, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	cloned := slices.Clone(tables)
	var maxIdx uint64
	var prevNonEmptyMax uint64
	hasPrevNonEmpty := false

	for _, t := range cloned {
		if t.Reader == nil {
			return nil, &reference.StorageFailureError{Path: t.Name, Op: "new-stack-reader", Err: errors.New("nil TableReader in stack")}
		}
		meta := t.Reader.Meta()
		if meta.Format != format {
			return nil, &reference.CorruptError{Location: t.Name, Detail: "reftable format disagrees with stack format"}
		}
		if meta.MaxUpdateIndex > maxIdx {
			maxIdx = meta.MaxUpdateIndex
		}
		if !meta.IsEmpty() {
			if hasPrevNonEmpty && meta.MinUpdateIndex <= prevNonEmptyMax {
				return nil, &reference.CorruptError{
					Location: t.Name,
					Detail:   "non-increasing or overlapping update-index range in reftable stack",
				}
			}
			prevNonEmptyMax = meta.MaxUpdateIndex
			hasPrevNonEmpty = true
		}
	}
	return &StackReader{
		format:         format,
		tables:         cloned,
		maxUpdateIndex: maxIdx,
	}, nil
}

func sameRefValidator(a, b reference.Validator) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return a == b
	}
	return va.Comparable() && vb.Comparable() && a == b
}

// WithValidator returns a shallow copy of sr bound to v for name and stored-target admission.
func (sr *StackReader) WithValidator(v reference.Validator) *StackReader {
	norm := reference.NormalizeValidator(v)
	if sameRefValidator(sr.validator, norm) {
		return sr
	}
	cp := *sr
	cp.validator = norm
	return &cp
}

// Validator returns the active [reference.Validator] bound to sr, if any.
func (sr *StackReader) Validator() reference.Validator { return sr.validator }

// Format returns the repository hash format of sr.
func (sr *StackReader) Format() object.Format { return sr.format }

// MaxUpdateIndex returns the maximum header update index across all tables in sr,
// or 0 when sr is empty.
func (sr *StackReader) MaxUpdateIndex() uint64 { return sr.maxUpdateIndex }

// Tables returns a copy of the ordered [StackTable] slice backing sr.
func (sr *StackReader) Tables() []StackTable { return slices.Clone(sr.tables) }

func (sr *StackReader) lookupRawRefRecord(ctx context.Context, name string) (RefRecord, bool, error) {
	for i := len(sr.tables) - 1; i >= 0; i-- {
		rec, ok, err := sr.tables[i].Reader.LookupRefRecord(ctx, name)
		if err != nil {
			return RefRecord{}, false, err
		}
		if ok {
			return rec, true, nil
		}
	}
	return RefRecord{}, false, nil
}

// Lookup selects the newest table's record for name, treating a deletion record
// as absence rather than continuing to older tables.
func (sr *StackReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in Lookup is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, sr.validator); err != nil {
		return reference.Value{}, err
	}
	if err := checkContext(ctx); err != nil {
		return reference.Value{}, err
	}
	rec, ok, err := sr.lookupRawRefRecord(ctx, name.String())
	if err != nil {
		return reference.Value{}, err
	}
	if !ok || rec.Type == RefTypeDelete {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	se, err := rec.ToSnapshotEntry(ctx, sr.validator)
	if err != nil {
		return reference.Value{}, err
	}
	if se.Broken {
		return reference.Value{}, &reference.CorruptError{Location: name.String(), Detail: se.BrokenDetail}
	}
	return se.Value, nil
}

// Each enumerates merged non-deleted references matching prefix in unsigned-byte
// Name order, supplying type-2 peeled IDs on Direct values.
func (sr *StackReader) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("reftable: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("reftable: nil callback in Each is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	return sr.EachMergedRefRecord(ctx, prefix, false, func(rec RefRecord) error {
		se, err := rec.ToSnapshotEntry(ctx, sr.validator)
		if err != nil {
			return err
		}
		if se.ExcludedFromEach {
			return nil
		}
		var vName reference.Name
		if !se.Broken {
			vName, _ = reference.NewName(rec.Name)
		} else if nameObj, nErr := reference.NewName(rec.Name); nErr == nil {
			if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nameObj, sr.validator); vErr == nil {
				vName = nameObj
			} else if !errors.Is(vErr, reference.ErrInvalidName) {
				return vErr
			}
		}
		return fn(reference.Ref{
			Name:         rec.Name,
			ValidName:    vName,
			Value:        se.Value,
			Broken:       se.Broken,
			BrokenDetail: se.BrokenDetail,
			RawBytes:     slices.Clone(se.RawBytes),
		})
	})
}

// EachPeeled enumerates merged non-deleted references matching prefix in
// unsigned-byte Name order with type-2 peeled object IDs materialized on
// [reference.Ref.Value], implementing [reference.PeeledScanner].
func (sr *StackReader) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("reftable: nil context.Context in EachPeeled is misuse")
	}
	if fn == nil {
		panic("reftable: nil callback in EachPeeled is misuse")
	}
	return sr.Each(ctx, prefix, fn)
}

// Snapshot materializes all merged non-deleted reference records in sr into a
// snapshot map suitable for [github.com/greatliontech/git-go/reference.PlanBatch].
func (sr *StackReader) Snapshot(ctx context.Context) (map[string]reference.SnapshotEntry, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in Snapshot is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	snap := make(map[string]reference.SnapshotEntry)
	err := sr.EachMergedRefRecord(ctx, "", false, func(rec RefRecord) error {
		se, sErr := rec.ToSnapshotEntry(ctx, sr.validator)
		if sErr != nil {
			return sErr
		}
		snap[rec.Name] = se
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// IsBrokenStoredForDelete reports whether rawName currently resolves in sr to a
// broken reference eligible for unconstrained deletion, excluding non-broken
// native operands outside reference membership.
func (sr *StackReader) IsBrokenStoredForDelete(ctx context.Context, rawName string) (bool, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in IsBrokenStoredForDelete is misuse")
	}
	rec, ok, err := sr.lookupRawRefRecord(ctx, rawName)
	if err != nil {
		return false, err
	}
	if !ok || rec.Type == RefTypeDelete {
		return false, nil
	}
	se, err := rec.ToSnapshotEntry(ctx, sr.validator)
	if err != nil {
		return false, err
	}
	return se.Broken && !se.ExcludedFromEach, nil
}

// History returns surviving history entries for name in descending update-index
// order, omitting existence markers and deleted keys.
func (sr *StackReader) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in History is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, sr.validator); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	var entries []reflog.Entry
	err := sr.EachMergedLogRecord(ctx, name.String(), true, false, func(rec LogRecord) error {
		if !rec.IsExistenceMarker {
			entries = append(entries, rec.Entry)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// HasHistory reports whether any non-deleted log record exists for name,
// including existence markers.
func (sr *StackReader) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in HasHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, sr.validator); err != nil {
		return false, err
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	found := false
	errStop := errors.New("found-history")
	err := sr.EachMergedLogRecord(ctx, name.String(), true, false, func(LogRecord) error {
		found = true
		return errStop
	})
	if errors.Is(err, errStop) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return found, nil
}

// HistoryNames returns every reference name in sr that has at least one
// non-deleted log record, including existence markers, in unsigned-byte Name
// order.
func (sr *StackReader) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in HistoryNames is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	var names []reference.Name
	prev := ""
	hasPrev := false
	err := sr.EachMergedLogRecord(ctx, "", false, false, func(rec LogRecord) error {
		if hasPrev && rec.Name == prev {
			return nil
		}
		prev = rec.Name
		hasPrev = true
		n, nErr := reference.NewName(rec.Name)
		if nErr != nil {
			return &reference.CorruptError{Location: "reftable-log", Detail: nErr.Error()}
		}
		included, vErr := reflog.IncludeInHistoryNames(ctx, n, sr.validator)
		if vErr != nil {
			return vErr
		}
		if !included {
			return nil
		}
		names = append(names, n)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

// RefsForObject returns all current non-deleted references in sr whose direct
// or peeled ID equals id, verifying full ID equality against the stack's merged
// current state so shadowed or deleted older records are excluded.
func (sr *StackReader) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in RefsForObject is misuse")
	}
	if err := object.AdmitLookup(ctx, sr.format, id); err != nil {
		return nil, err
	}
	if len(sr.tables) == 0 {
		return nil, nil
	}

	seen := make(map[string]struct{})
	var candidates []string
	for _, t := range sr.tables {
		recs, err := t.Reader.RefsForObject(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if _, ok := seen[r.Name]; !ok {
				seen[r.Name] = struct{}{}
				candidates = append(candidates, r.Name)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	slices.Sort(candidates)

	var out []reference.Name
	for _, cand := range candidates {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if !reference.IncludeInScan(sr.validator, cand) {
			continue
		}
		cur, ok, err := sr.lookupRawRefRecord(ctx, cand)
		if err != nil {
			return nil, err
		}
		if !ok || cur.Type == RefTypeDelete {
			continue
		}
		matched := false
		if (cur.Type == RefTypeDirect || cur.Type == RefTypePeeled) && cur.ID == id {
			matched = true
		} else if cur.Type == RefTypePeeled && cur.PeeledID == id {
			matched = true
		}
		if !matched {
			continue
		}
		ref, rErr := cur.ToRef(ctx, sr.validator)
		if rErr != nil {
			return nil, rErr
		}
		if ref.Broken {
			continue
		}
		out = append(out, ref.ValidName)
	}
	return out, nil
}

// EachMergedRefRecord streams merged 'r' records across sr's tables in strictly
// increasing Name order, picking the newest table's record for each Name and
// omitting RefTypeDelete records unless includeDeletes is true.
func (sr *StackReader) EachMergedRefRecord(
	ctx context.Context,
	prefix string,
	includeDeletes bool,
	fn func(RefRecord) error,
) error {
	if ctx == nil {
		panic("reftable: nil context.Context in EachMergedRefRecord is misuse")
	}
	if fn == nil {
		panic("reftable: nil callback in EachMergedRefRecord is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if strings.IndexByte(prefix, 0) >= 0 || len(sr.tables) == 0 {
		return nil
	}
	var h refCursorHeap
	for idx, t := range sr.tables {
		c, ok, err := newTableRefCursor(ctx, t.Reader, idx, prefix)
		if err != nil {
			return err
		}
		if ok {
			h = append(h, c)
		}
	}
	if len(h) == 0 {
		return nil
	}
	heap.Init(&h)

	for len(h) > 0 {
		if err := checkContext(ctx); err != nil {
			return err
		}
		top := heap.Pop(&h).(*tableRefCursor)
		winner := top.cur
		hasMore, err := top.advance(ctx)
		if err != nil {
			return err
		}
		if hasMore {
			heap.Push(&h, top)
		}

		// Advance and discard older tables holding the same Name.
		for len(h) > 0 && h[0].cur.Name == winner.Name {
			older := heap.Pop(&h).(*tableRefCursor)
			moreOlder, oErr := older.advance(ctx)
			if oErr != nil {
				return oErr
			}
			if moreOlder {
				heap.Push(&h, older)
			}
		}

		if !includeDeletes && winner.Type == RefTypeDelete {
			continue
		}
		if err := fn(winner); err != nil {
			return err
		}
	}
	return nil
}

// EachMergedLogRecord streams merged 'g' records across sr's tables in stored
// log-key order ((Name, ^UpdateIndex), descending UpdateIndex per Name), picking
// the newest table's record per exact (Name, UpdateIndex) key and omitting
// LogTypeDelete tombstones unless includeDeletes is true.
func (sr *StackReader) EachMergedLogRecord(
	ctx context.Context,
	namePrefix string,
	exactName bool,
	includeDeletes bool,
	fn func(LogRecord) error,
) error {
	if ctx == nil {
		panic("reftable: nil context.Context in EachMergedLogRecord is misuse")
	}
	if fn == nil {
		panic("reftable: nil callback in EachMergedLogRecord is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if strings.IndexByte(namePrefix, 0) >= 0 || (exactName && namePrefix == "") || len(sr.tables) == 0 {
		return nil
	}
	var h logCursorHeap
	for idx, t := range sr.tables {
		c, ok, err := newTableLogCursor(ctx, t.Reader, idx, namePrefix, exactName)
		if err != nil {
			return err
		}
		if ok {
			h = append(h, c)
		}
	}
	if len(h) == 0 {
		return nil
	}
	heap.Init(&h)

	for len(h) > 0 {
		if err := checkContext(ctx); err != nil {
			return err
		}
		top := heap.Pop(&h).(*tableLogCursor)
		winner := top.cur
		hasMore, err := top.advance(ctx)
		if err != nil {
			return err
		}
		if hasMore {
			heap.Push(&h, top)
		}

		// Advance and discard older tables holding the exact same (Name, UpdateIndex).
		for len(h) > 0 && h[0].cur.Name == winner.Name && h[0].cur.UpdateIndex == winner.UpdateIndex {
			older := heap.Pop(&h).(*tableLogCursor)
			moreOlder, oErr := older.advance(ctx)
			if oErr != nil {
				return oErr
			}
			if moreOlder {
				heap.Push(&h, older)
			}
		}

		if !includeDeletes && winner.Type == LogTypeDelete {
			continue
		}
		if err := fn(winner); err != nil {
			return err
		}
	}
	return nil
}

type tableRefCursor struct {
	tr               *TableReader
	tableOrder       int
	prefix           string
	targetKey        []byte
	nextBlockOff     uint64
	curNextOff       uint64
	prevBlockLastKey []byte
	firstBlock       bool
	hasIter          bool
	it               blockRecordIter
	done             bool
	cur              RefRecord
}

func newTableRefCursor(ctx context.Context, tr *TableReader, tableOrder int, prefix string) (*tableRefCursor, bool, error) {
	if !tr.meta.HasRefs {
		return nil, false, nil
	}
	startOff := uint64(0)
	targetKey := []byte(prefix)
	if len(targetKey) > 0 && tr.meta.RefIndexOffset > 0 {
		leafOff, ok, err := tr.seekViaIndex(
			ctx,
			tr.meta.RefIndexOffset,
			tr.meta.RefIndexEnd,
			0,
			'r',
			targetKey,
		)
		if err != nil || !ok {
			return nil, false, err
		}
		startOff = leafOff
	}
	c := &tableRefCursor{
		tr:           tr,
		tableOrder:   tableOrder,
		prefix:       prefix,
		targetKey:    targetKey,
		nextBlockOff: startOff,
		firstBlock:   true,
	}
	ok, err := c.advance(ctx)
	if err != nil || !ok {
		return nil, false, err
	}
	return c, true, nil
}

func (c *tableRefCursor) advance(ctx context.Context) (bool, error) {
	for {
		if c.done {
			return false, nil
		}
		if !c.hasIter {
			if c.nextBlockOff >= c.tr.meta.RefSectionEnd {
				c.done = true
				return false, nil
			}
			if err := checkContext(ctx); err != nil {
				return false, err
			}
			if c.tr.meta.RefIndexOffset > 0 && c.nextBlockOff > 0 {
				bType, err := c.tr.peekBlockType(ctx, c.nextBlockOff)
				if err != nil {
					return false, err
				}
				if bType == 'i' {
					c.done = true
					return false, nil
				}
			}
			pb, nextOff, err := c.tr.readUncompressedBlock(ctx, c.nextBlockOff, c.tr.meta.RefSectionEnd, 'r')
			if err != nil {
				return false, err
			}
			recStart := pb.headerOff + 4
			var initialPrev []byte
			if c.firstBlock && len(c.targetKey) > 0 {
				recStart, err = pb.seekOffset(c.targetKey)
				if err != nil {
					return false, err
				}
			} else {
				initialPrev = c.prevBlockLastKey
			}
			c.firstBlock = false
			c.it.reset(pb, recStart, initialPrev)
			c.curNextOff = nextOff
			c.hasIter = true
		}

		key, recType, valBuf, ok, err := c.it.nextHeader()
		if err != nil {
			return false, err
		}
		if !ok {
			c.prevBlockLastKey = append(c.prevBlockLastKey[:0], c.it.prevKey...)
			c.nextBlockOff = c.curNextOff
			c.hasIter = false
			continue
		}
		rec, consumed, err := c.tr.decodeRefValue(key, recType, valBuf)
		if err != nil {
			return false, err
		}
		if err := c.it.consumeValue(consumed); err != nil {
			return false, err
		}
		if len(c.targetKey) > 0 {
			if bytes.Compare(key, c.targetKey) < 0 {
				continue
			}
			if !strings.HasPrefix(rec.Name, c.prefix) {
				c.done = true
				return false, nil
			}
		}
		c.cur = rec
		return true, nil
	}
}

type refCursorHeap []*tableRefCursor

func (h refCursorHeap) Len() int { return len(h) }
func (h refCursorHeap) Less(i, j int) bool {
	if h[i].cur.Name != h[j].cur.Name {
		return h[i].cur.Name < h[j].cur.Name
	}
	return h[i].tableOrder > h[j].tableOrder
}
func (h refCursorHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *refCursorHeap) Push(x any)   { *h = append(*h, x.(*tableRefCursor)) }
func (h *refCursorHeap) Pop() any     { old := *h; n := len(old); x := old[n-1]; *h = old[:n-1]; return x }

type tableLogCursor struct {
	tr               *TableReader
	tableOrder       int
	namePrefix       string
	exactName        bool
	seekKey          []byte
	nextBlockOff     uint64
	curNextOff       uint64
	prevBlockLastKey []byte
	firstBlock       bool
	hasIter          bool
	it               blockRecordIter
	done             bool
	cur              LogRecord
}

func newTableLogCursor(ctx context.Context, tr *TableReader, tableOrder int, namePrefix string, exactName bool) (*tableLogCursor, bool, error) {
	if !tr.meta.HasLogs {
		return nil, false, nil
	}
	var seekKey []byte
	if exactName {
		seekKey = encodeLogKey(namePrefix, math.MaxUint64)
	} else if namePrefix != "" {
		seekKey = []byte(namePrefix)
	}
	startOff := tr.meta.LogOffset
	if len(seekKey) > 0 && tr.meta.LogIndexOffset > 0 {
		leafOff, ok, err := tr.seekViaIndex(
			ctx,
			tr.meta.LogIndexOffset,
			tr.meta.LogIndexEnd,
			tr.meta.LogOffset,
			'g',
			seekKey,
		)
		if err != nil || !ok {
			return nil, false, err
		}
		startOff = leafOff
	}
	c := &tableLogCursor{
		tr:           tr,
		tableOrder:   tableOrder,
		namePrefix:   namePrefix,
		exactName:    exactName,
		seekKey:      seekKey,
		nextBlockOff: startOff,
		firstBlock:   true,
	}
	ok, err := c.advance(ctx)
	if err != nil || !ok {
		return nil, false, err
	}
	return c, true, nil
}

func (c *tableLogCursor) advance(ctx context.Context) (bool, error) {
	for {
		if c.done {
			return false, nil
		}
		if !c.hasIter {
			if c.nextBlockOff >= c.tr.meta.LogSectionEnd {
				c.done = true
				return false, nil
			}
			if err := checkContext(ctx); err != nil {
				return false, err
			}
			if c.tr.meta.LogIndexOffset > 0 && c.nextBlockOff > c.tr.meta.LogOffset {
				bType, err := c.tr.peekBlockType(ctx, c.nextBlockOff)
				if err != nil {
					return false, err
				}
				if bType == 'i' {
					c.done = true
					return false, nil
				}
			}
			pb, nextOff, err := c.tr.readLogBlock(ctx, c.nextBlockOff, c.tr.meta.LogSectionEnd)
			if err != nil {
				return false, err
			}
			recStart := pb.headerOff + 4
			var initialPrev []byte
			if c.firstBlock && len(c.seekKey) > 0 {
				recStart, err = pb.seekOffset(c.seekKey)
				if err != nil {
					return false, err
				}
			} else {
				initialPrev = c.prevBlockLastKey
			}
			c.firstBlock = false
			c.it.reset(pb, recStart, initialPrev)
			c.curNextOff = nextOff
			c.hasIter = true
		}

		key, recType, valBuf, ok, err := c.it.nextHeader()
		if err != nil {
			return false, err
		}
		if !ok {
			c.prevBlockLastKey = append(c.prevBlockLastKey[:0], c.it.prevKey...)
			c.nextBlockOff = c.curNextOff
			c.hasIter = false
			continue
		}
		rec, consumed, err := c.tr.decodeLogValue(key, recType, valBuf)
		if err != nil {
			return false, err
		}
		if err := c.it.consumeValue(consumed); err != nil {
			return false, err
		}
		if c.exactName {
			if rec.Name < c.namePrefix {
				continue
			}
			if rec.Name > c.namePrefix {
				c.done = true
				return false, nil
			}
		} else if c.namePrefix != "" {
			if bytes.Compare(key, c.seekKey) < 0 {
				continue
			}
			if !strings.HasPrefix(rec.Name, c.namePrefix) {
				c.done = true
				return false, nil
			}
		}
		c.cur = rec
		return true, nil
	}
}

type logCursorHeap []*tableLogCursor

func (h logCursorHeap) Len() int { return len(h) }
func (h logCursorHeap) Less(i, j int) bool {
	if h[i].cur.Name != h[j].cur.Name {
		return h[i].cur.Name < h[j].cur.Name
	}
	if h[i].cur.UpdateIndex != h[j].cur.UpdateIndex {
		return h[i].cur.UpdateIndex > h[j].cur.UpdateIndex
	}
	return h[i].tableOrder > h[j].tableOrder
}
func (h logCursorHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *logCursorHeap) Push(x any)   { *h = append(*h, x.(*tableLogCursor)) }
func (h *logCursorHeap) Pop() any     { old := *h; n := len(old); x := old[n-1]; *h = old[:n-1]; return x }
