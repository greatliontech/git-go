package reftable

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// MergeTablesForCompaction merges a contiguous oldest-to-newest slice of tables
// into a single .ref binary image preserving original update indexes and
// carrying the input range's min/max header bounds.
//
// When dropTombstones is true (i.e. no older tables exist below the compacted
// range), reference and log deletion records are dropped; otherwise they are
// retained so older values below the range remain shadowed. When no records
// survive, hasRecords is false and data is nil.
func MergeTablesForCompaction(
	ctx context.Context,
	format object.Format,
	tables []*TableReader,
	dropTombstones bool,
	opts WriterOptions,
) (data []byte, minUpdateIndex, maxUpdateIndex uint64, hasRecords bool, err error) {
	if ctx == nil {
		panic("reftable: nil context.Context in MergeTablesForCompaction is misuse")
	}
	if !format.Valid() {
		return nil, 0, 0, false, &object.InvalidIDError{Format: format}
	}
	if _, optErr := ResolveWriterOptions(opts); optErr != nil {
		return nil, 0, 0, false, optErr
	}
	if err := checkContext(ctx); err != nil {
		return nil, 0, 0, false, err
	}
	if len(tables) == 0 {
		return nil, 0, 0, false, nil
	}

	stackTables := make([]StackTable, len(tables))
	minIdx := uint64(math.MaxUint64)
	maxIdx := uint64(0)
	var totalRefBytes uint64
	for i, tr := range tables {
		if tr == nil {
			return nil, 0, 0, false, &reference.StorageFailureError{Path: "reftable", Op: "merge-tables", Err: errors.New("nil TableReader")}
		}
		meta := tr.Meta()
		if meta.MinUpdateIndex < minIdx {
			minIdx = meta.MinUpdateIndex
		}
		if meta.MaxUpdateIndex > maxIdx {
			maxIdx = meta.MaxUpdateIndex
		}
		if meta.HasRefs {
			refEnd := meta.RefSectionEnd
			if meta.RefIndexOffset > 0 {
				refEnd = meta.RefIndexOffset
			}
			totalRefBytes += refEnd
		}
		stackTables[i] = StackTable{Reader: tr}
	}

	sr, err := NewStackReader(format, stackTables)
	if err != nil {
		return nil, 0, 0, false, err
	}

	var refs []RefRecord
	if est := int(min(totalRefBytes/24, 65536)); est > 0 {
		refs = make([]RefRecord, 0, est)
	}
	if err := sr.EachMergedRefRecord(ctx, "", !dropTombstones, func(rec RefRecord) error {
		refs = append(refs, rec)
		return nil
	}); err != nil {
		return nil, 0, 0, false, err
	}

	var logs []LogRecord
	if err := sr.EachMergedLogRecord(ctx, "", false, !dropTombstones, func(rec LogRecord) error {
		logs = append(logs, rec)
		return nil
	}); err != nil {
		return nil, 0, 0, false, err
	}

	if len(refs) == 0 && len(logs) == 0 {
		return nil, minIdx, maxIdx, false, nil
	}
	encoded, err := WriteTable(format, minIdx, maxIdx, refs, logs, opts)
	if err != nil {
		return nil, 0, 0, false, err
	}
	return encoded, minIdx, maxIdx, true, nil
}

// CompactionTableInfo describes one active stack table input to [SelectCompaction]
// and [SelectGeometricCompaction].
type CompactionTableInfo struct {
	Name     string
	Version  uint8
	ByteSize int64
}

// CompactionObservation records one active stack table's name and byte size.
type CompactionObservation struct {
	Name     string
	ByteSize int64
}

// CompactionRange identifies a contiguous [Start, End) slice of tables selected
// by a [CompactionPolicy] for compaction.
type CompactionRange struct {
	Selected bool
	Start    int
	End      int
}

// CompactionPolicy chooses which contiguous oldest-to-newest slice of active
// stack tables (at least two tables when Selected is true) should be compacted
// next for the resolved geometric factor in [1, 255].
type CompactionPolicy interface {
	SelectCompaction(tables []CompactionObservation, factor int) CompactionRange
}

// CompactionPolicyFunc adapts a plain function to [CompactionPolicy].
type CompactionPolicyFunc func(tables []CompactionObservation, factor int) CompactionRange

// SelectCompaction invokes f(tables, factor), or delegates to
// [DefaultCompactionPolicy] when f is nil.
func (f CompactionPolicyFunc) SelectCompaction(tables []CompactionObservation, factor int) CompactionRange {
	if f == nil {
		return defaultGeometricCompaction(tables, factor)
	}
	return f(tables, factor)
}

// DefaultCompactionPolicy returns a clean geometric byte-size compaction policy:
// stacks whose oldest-to-newest byte sizes already satisfy
// `size[i-1] >= factor * size[i]` for every adjacent pair select none; otherwise
// it selects a contiguous range covering the newest violating pair and extending
// left across older tables smaller than `factor` times the cumulative byte size
// of the selected slice.
func DefaultCompactionPolicy() CompactionPolicy {
	return CompactionPolicyFunc(defaultGeometricCompaction)
}

func resolveCompactionPolicy(policy CompactionPolicy) CompactionPolicy {
	if policy == nil {
		return DefaultCompactionPolicy()
	}
	if fn, ok := policy.(CompactionPolicyFunc); ok && fn == nil {
		return DefaultCompactionPolicy()
	}
	return policy
}

// CompactionSelection reports the result of [SelectCompaction] and
// [SelectGeometricCompaction].
type CompactionSelection struct {
	Selected     bool
	Start        int // inclusive index into Observations when Selected is true
	End          int // exclusive index into Observations when Selected is true
	Factor       int
	Observations []CompactionObservation
}

// SelectGeometricCompaction computes an auto-compaction range over tables
// (ordered oldest to newest) using [DefaultCompactionPolicy], validating factor
// ahead of cancellation.
func SelectGeometricCompaction(
	ctx context.Context,
	format object.Format,
	tables []CompactionTableInfo,
	factor int,
) (CompactionSelection, error) {
	return SelectCompaction(ctx, format, tables, factor, nil)
}

// SelectCompaction validates tables and factor (ahead of cancellation) and
// delegates range selection to policy (defaulting to [DefaultCompactionPolicy]
// when policy is nil).
func SelectCompaction(
	ctx context.Context,
	format object.Format,
	tables []CompactionTableInfo,
	factor int,
	policy CompactionPolicy,
) (CompactionSelection, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in SelectCompaction is misuse")
	}
	resolvedFactor, err := ValidateCompactionFactor(factor)
	if err != nil {
		return CompactionSelection{}, err
	}
	if !format.Valid() {
		return CompactionSelection{Factor: resolvedFactor}, &object.InvalidIDError{Format: format}
	}
	if err := checkContext(ctx); err != nil {
		return CompactionSelection{Factor: resolvedFactor}, err
	}

	out := CompactionSelection{
		Factor:       resolvedFactor,
		Observations: make([]CompactionObservation, 0, len(tables)),
	}

	for _, t := range tables {
		if err := checkContext(ctx); err != nil {
			return out, err
		}
		footerLen, ok := FooterSizeForVersion(t.Version)
		if !ok || (t.Version == FormatVersionSHA1 && format != object.SHA1) {
			return out, &reference.CorruptError{Location: t.Name, Detail: "invalid table version for repository format"}
		}
		minHeader := HeaderSizeV1
		if t.Version == FormatVersionSHA256 {
			minHeader = HeaderSizeV2
		}
		if t.ByteSize < int64(minHeader+footerLen) {
			return out, &reference.CorruptError{Location: t.Name, Detail: "table byte size smaller than header and footer"}
		}
		out.Observations = append(out.Observations, CompactionObservation{
			Name:     t.Name,
			ByteSize: t.ByteSize,
		})
	}

	rng := resolveCompactionPolicy(policy).SelectCompaction(slices.Clone(out.Observations), resolvedFactor)
	if !rng.Selected {
		return out, nil
	}
	if rng.Start < 0 || rng.End > len(out.Observations) || rng.End-rng.Start < 2 {
		return out, &InvalidOptionsError{
			Option: "CompactionPolicy",
			Value:  fmt.Sprintf("[%d,%d) of %d", rng.Start, rng.End, len(out.Observations)),
			Reason: "compaction policy returned an out-of-bounds or fewer-than-two-table range",
		}
	}
	out.Selected = true
	out.Start = rng.Start
	out.End = rng.End
	return out, nil
}

func defaultGeometricCompaction(tables []CompactionObservation, factor int) CompactionRange {
	if len(tables) < 2 || factor < 1 {
		return CompactionRange{}
	}
	r := uint64(factor)

	// Find the newest adjacent pair violating size[i-1] >= factor * size[i].
	violIdx := -1
	for i := len(tables) - 1; i >= 1; i-- {
		if lessThanScaled(tableByteWeight(tables[i-1].ByteSize), r, tableByteWeight(tables[i].ByteSize)) {
			violIdx = i
			break
		}
	}
	if violIdx < 0 {
		return CompactionRange{}
	}

	end := violIdx + 1
	start := violIdx - 1
	merged := satAddUint64(tableByteWeight(tables[start].ByteSize), tableByteWeight(tables[violIdx].ByteSize))

	// Extend left while the next older table would still violate the geometric
	// ratio against the combined replacement size.
	for start > 0 && lessThanScaled(tableByteWeight(tables[start-1].ByteSize), r, merged) {
		start--
		merged = satAddUint64(merged, tableByteWeight(tables[start].ByteSize))
	}
	return CompactionRange{
		Selected: true,
		Start:    start,
		End:      end,
	}
}

func tableByteWeight(sz int64) uint64 {
	if sz < 1 {
		return 1
	}
	return uint64(sz)
}

func satAddUint64(a, b uint64) uint64 {
	sum, carry := bits.Add64(a, b, 0)
	if carry > 0 {
		return math.MaxUint64
	}
	return sum
}

func lessThanScaled(lhs, factor, rhs uint64) bool {
	hi, lo := bits.Mul64(factor, rhs)
	if hi > 0 {
		return true
	}
	return lhs < lo
}
