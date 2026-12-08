package multi

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/greatliontech/git-go/object/gc"
)

// AlternateEditOp identifies an addition or removal operation in [AlternateEdit].
type AlternateEditOp uint8

// Operations supported by [AlternateEdit].
const (
	AlternateEditAdd    AlternateEditOp = 1
	AlternateEditRemove AlternateEditOp = 2
)

// AlternateEdit describes a single ordered entry addition or removal on an alternates list.
type AlternateEdit struct {
	Op    AlternateEditOp
	Entry string
}

// AlternateEditResult reports the outcome of an atomic alternates update.
type AlternateEditResult struct {
	Path       string
	OldEntries []string
	NewEntries []string
}

// LockedAlternates represents an active exclusive lock held on an alternates
// backing store during a compare-and-swap update.
type LockedAlternates interface {
	Location() string
	Read() ([]byte, error)
	Commit(ctx context.Context, encoded []byte) error
	Close() error
}

// AlternatesBackend abstracts reading and lock-fenced atomic replacement of raw
// alternates bytes without OS or filesystem coupling.
type AlternatesBackend interface {
	ReadAlternates(ctx context.Context) ([]byte, error)
	LockAlternates(ctx context.Context, waitBound time.Duration) (LockedAlternates, error)
}

// AlternateEditOptions configures [ApplyAlternateEdits] and [UpdateAlternates].
type AlternateEditOptions struct {
	Canonicalize   func(string) string
	LockWaitBound  time.Duration
	ConflictReason string
}

// DefaultAlternateEditOptions returns standard [AlternateEditOptions].
func DefaultAlternateEditOptions() AlternateEditOptions {
	return AlternateEditOptions{}
}

func normCanon(canonicalize func(string) string) func(string) string {
	if canonicalize != nil {
		return canonicalize
	}
	return func(s string) string { return s }
}

// DedupeAlternates drops empty entries and suppresses entries whose canonicalized
// key matches an earlier entry, preserving first-seen raw entry strings.
func DedupeAlternates(entries []string, canonicalize func(string) string) []string {
	if len(entries) == 0 {
		return nil
	}
	canon := normCanon(canonicalize)
	seen := make(map[string]bool, len(entries))
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry == "" {
			continue
		}
		key := canon(entry)
		if !seen[key] {
			seen[key] = true
			out = append(out, entry)
		}
	}
	return out
}

// ComputeEditedAlternates applies edits in order to oldEntries using canonicalize
// to detect duplicate additions and canonically equivalent removals.
func ComputeEditedAlternates(oldEntries []string, edits []AlternateEdit, canonicalize func(string) string) []string {
	canon := normCanon(canonicalize)
	working := slices.Clone(oldEntries)
	for _, ed := range edits {
		switch ed.Op {
		case AlternateEditAdd:
			if ed.Entry == "" {
				continue
			}
			candCanon := canon(ed.Entry)
			if !slices.ContainsFunc(working, func(w string) bool { return canon(w) == candCanon }) {
				working = append(working, ed.Entry)
			}
		case AlternateEditRemove:
			remCanon := canon(ed.Entry)
			working = slices.DeleteFunc(working, func(w string) bool {
				return w == ed.Entry || canon(w) == remCanon
			})
		}
	}
	return working
}

// UpdateAlternates acquires an exclusive lock on backend, verifies that the
// current parsed entries equal expected (failing with [*AlternateConflictError]
// otherwise), computes replacement entries via transform, deduplicates and
// formats them, and commits atomically.
func UpdateAlternates(
	ctx context.Context,
	backend AlternatesBackend,
	expected []string,
	opts AlternateEditOptions,
	transform func(ctx context.Context, oldEntries []string) ([]string, error),
) (AlternateEditResult, error) {
	if backend == nil || transform == nil {
		panic("multi: nil AlternatesBackend or transform callback in UpdateAlternates is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return AlternateEditResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return AlternateEditResult{}, &gc.InvalidOptionsError{
			Option: "AlternateEditOptions.LockWaitBound",
			Reason: fmt.Sprintf("lock wait bound must be nonnegative (got %v)", opts.LockWaitBound),
		}
	}
	locked, err := backend.LockAlternates(ctx, opts.LockWaitBound)
	if err != nil {
		return AlternateEditResult{}, err
	}
	defer func() { _ = locked.Close() }()

	currentData, err := locked.Read()
	if err != nil {
		return AlternateEditResult{}, err
	}
	oldEntries := ParseAlternates(currentData)
	if !slices.Equal(oldEntries, expected) {
		var offending string
		if len(oldEntries) > 0 {
			offending = oldEntries[0]
		}
		return AlternateEditResult{}, &AlternateConflictError{
			Path:      locked.Location(),
			Expected:  slices.Clone(expected),
			Actual:    slices.Clone(oldEntries),
			Offending: offending,
			Reason:    cmp.Or(opts.ConflictReason, "current alternates list differs from expected list"),
		}
	}
	working, err := transform(ctx, oldEntries)
	if err != nil {
		return AlternateEditResult{}, err
	}
	encoded := FormatAlternates(DedupeAlternates(working, opts.Canonicalize))
	if err := locked.Commit(ctx, encoded); err != nil {
		return AlternateEditResult{}, err
	}
	return AlternateEditResult{
		Path:       locked.Location(),
		OldEntries: oldEntries,
		NewEntries: ParseAlternates(encoded),
	}, nil
}

// ApplyAlternateEdits atomically applies edits to backend when its current parsed entry
// list equals expected.
func ApplyAlternateEdits(
	ctx context.Context,
	backend AlternatesBackend,
	expected []string,
	edits []AlternateEdit,
	opts AlternateEditOptions,
) (AlternateEditResult, error) {
	return UpdateAlternates(ctx, backend, expected, opts, func(_ context.Context, oldEntries []string) ([]string, error) {
		return ComputeEditedAlternates(oldEntries, edits, opts.Canonicalize), nil
	})
}
