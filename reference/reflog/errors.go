// Package reflog defines the optional Git reflog history capabilities
// ([Reader], [Checker], [Lister], [BatchUpdater], [Appender], [Deleter],
// [Transferrer], [Importer], and [Store]), pure reflog entry/operation
// planners ([PlanBatchLogs], [PlanDelete], [PlanTransfer]), the line-oriented
// reflog wire codec ([ParseLog], [FormatLog], [FormatLogEntry]), history-aware
// root collection ([NewRootSource]) and store migration ([Migrate]), and
// orthogonal attachment ([Attach]) of a reflog backend onto any pure
// [reference.Store].
package reflog

import (
	"fmt"
	"github.com/greatliontech/git-go/reference"
)

// Reflog-domain [reference.ErrorKind] sentinels for classification via [errors.Is].
const (
	// ErrInvalidHistoryEntry indicates an invalid reflog identity, timestamp, timezone, message, or size.
	ErrInvalidHistoryEntry reference.ErrorKind = "reference: invalid history entry"
	// ErrHistorySelectionChanged indicates that locked reflog state differed from an [Expectation].
	ErrHistorySelectionChanged reference.ErrorKind = "reference: history selection changed"
	// ErrInvalidHistoryOp indicates invalid ordinals, symbolic transfers, equal transfer names, or incompatible options.
	ErrInvalidHistoryOp reference.ErrorKind = "reference: invalid history operation"
)

// InvalidHistoryEntryError reports an inadmissible reflog identity, timestamp,
// timezone, message, or size.
type InvalidHistoryEntryError struct {
	Name   reference.Name
	Entry  Entry
	Reason string
	Update *reference.Update
	Index  int
}

// Error formats the invalid-history-entry diagnostic.
func (e *InvalidHistoryEntryError) Error() string {
	return fmt.Sprintf("reference: invalid history entry for %q: %s", e.Name, e.Reason)
}

// Is reports whether target is [ErrInvalidHistoryEntry].
func (e *InvalidHistoryEntryError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidHistoryEntry
}

// RemapBatchIndex implements [reference.BatchIndexedError].
func (e *InvalidHistoryEntryError) RemapBatchIndex(
	mapIdx func(int) int,
	mapUpdate func(mapped int, cur *reference.Update) *reference.Update,
) error {
	cp := *e
	cp.Index = mapIdx(cp.Index)
	cp.Update = mapUpdate(cp.Index, cp.Update)
	return &cp
}

// HistorySelectionChangedError reports that locked reflog state differed from ExpectedHistory.
type HistorySelectionChangedError struct {
	Name           reference.Name
	ExpectedExists bool
	Expected       []Entry
	ObservedExists bool
	Observed       []Entry
	Result         *Result
}

// Error formats the history-selection-changed diagnostic.
func (e *HistorySelectionChangedError) Error() string {
	return fmt.Sprintf("reference: history selection changed for %q", e.Name)
}

// Is reports whether target is [ErrHistorySelectionChanged].
func (e *HistorySelectionChangedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrHistorySelectionChanged
}

// InvalidHistoryOpError reports invalid ordinals, symbolic transfers, equal
// transfer names, or incompatible options.
type InvalidHistoryOpError struct {
	Name    reference.Name
	Ordinal int
	Reason  string
	Result  *Result
}

// Error formats the invalid-history-operation diagnostic.
func (e *InvalidHistoryOpError) Error() string {
	return fmt.Sprintf("reference: invalid history operation on %q: %s", e.Name, e.Reason)
}

// Is reports whether target is [ErrInvalidHistoryOp].
func (e *InvalidHistoryOpError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidHistoryOp
}
