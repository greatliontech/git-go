package rerere

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// TrackedConflict represents one conflict path tracked in a worktree's
// `MERGE_RR` state.
type TrackedConflict struct {
	Path     string
	Identity ConflictIdentity
	Variant  int
}

// DecodeTracking decodes native `MERGE_RR` bytes (`<hex>[.<N>]\t<path>\0` with
// no LF framing), rejecting invalid hash widths or non-lowercase hex digits,
// negative or non-decimal or redundant `.0` / leading-zero variants, missing
// tab or NUL delimiters, duplicate paths, and unsafe tree paths as
// [*MalformedDataError], and returning sorted records by bytewise path order.
func DecodeTracking(
	format object.Format,
	data []byte,
	validator index.EntryValidator,
) ([]TrackedConflict, error) {
	if !format.Valid() {
		return nil, &InvalidOptionsError{
			Operation: "DecodeTracking",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	if len(data) == 0 {
		return nil, nil
	}
	hexLen := format.HexSize()
	var out []TrackedConflict
	seen := make(map[string]struct{})

	offset := 0
	for offset < len(data) {
		recStart := offset
		nulIdx := bytes.IndexByte(data[offset:], 0)
		if nulIdx < 0 {
			return nil, &MalformedDataError{
				Operation: "DecodeTracking",
				Field:     "MERGE_RR",
				Offset:    recStart,
				HasOffset: true,
				Reason:    "missing terminating NUL in MERGE_RR record",
			}
		}
		rec := data[offset : offset+nulIdx]
		offset += nulIdx + 1

		tabIdx := bytes.IndexByte(rec, '\t')
		if tabIdx < 0 {
			return nil, &MalformedDataError{
				Operation: "DecodeTracking",
				Field:     "MERGE_RR",
				Offset:    recStart,
				HasOffset: true,
				Reason:    "missing tab separator in MERGE_RR record",
			}
		}

		idSpec := string(rec[:tabIdx])
		path := string(rec[tabIdx+1:])
		if len(idSpec) < hexLen {
			return nil, &MalformedDataError{
				Operation: "DecodeTracking",
				Path:      path,
				Field:     "identity",
				Offset:    recStart,
				HasOffset: true,
				Reason:    fmt.Sprintf("conflict identity shorter than %d hex digits", hexLen),
			}
		}
		id, err := NewConflictIdentity(format, idSpec[:hexLen])
		if err != nil {
			var me *MalformedDataError
			if errors.As(err, &me) {
				me.Operation = "DecodeTracking"
				me.Path = path
				me.Offset = recStart + me.Offset
				me.HasOffset = true
				return nil, me
			}
			return nil, err
		}

		variant := 0
		if len(idSpec) > hexLen {
			if idSpec[hexLen] != '.' {
				return nil, &MalformedDataError{
					Operation: "DecodeTracking",
					Path:      path,
					Identity:  id,
					Field:     "variant",
					Offset:    recStart + hexLen,
					HasOffset: true,
					Reason:    "unexpected character after conflict identity (expected '.' or tab)",
				}
			}
			vStr := idSpec[hexLen+1:]
			v, vErr := parsePositiveDecimalVariant(vStr)
			if vErr != nil {
				return nil, &MalformedDataError{
					Operation: "DecodeTracking",
					Path:      path,
					Identity:  id,
					Field:     "variant",
					Offset:    recStart + hexLen + 1,
					HasOffset: true,
					Reason:    vErr.Error(),
				}
			}
			variant = v
		}

		if pErr := worktree.CheckWorktreePath(path, object.ModeRegular, validator); pErr != nil {
			return nil, &MalformedDataError{
				Operation:  "DecodeTracking",
				Path:       path,
				Identity:   id,
				Variant:    variant,
				HasVariant: true,
				Field:      "path",
				Offset:     recStart + tabIdx + 1,
				HasOffset:  true,
				Reason:     "unsafe tree path in MERGE_RR",
				Cause:      pErr,
			}
		}
		if _, dup := seen[path]; dup {
			return nil, &MalformedDataError{
				Operation:  "DecodeTracking",
				Path:       path,
				Identity:   id,
				Variant:    variant,
				HasVariant: true,
				Field:      "path",
				Offset:     recStart + tabIdx + 1,
				HasOffset:  true,
				Reason:     "duplicate path in MERGE_RR",
			}
		}
		seen[path] = struct{}{}
		out = append(out, TrackedConflict{
			Path:     path,
			Identity: id,
			Variant:  variant,
		})
	}

	slices.SortFunc(out, func(a, b TrackedConflict) int {
		return strings.Compare(a.Path, b.Path)
	})
	return out, nil
}

func parsePositiveDecimalVariant(s string) (int, error) {
	if len(s) == 0 {
		return 0, errors.New("empty variant suffix after '.'")
	}
	if s[0] == '0' {
		return 0, errors.New("positive variant suffix must not start with '0'")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("non-decimal character in variant suffix")
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 {
		return 0, errors.New("variant suffix overflows positive int")
	}
	return v, nil
}

// EncodeTracking encodes records in bytewise path order as native `MERGE_RR`
// bytes (`<hex>[.<N>]\t<path>\0`, omitting `.0` for variant zero and containing
// no LF framing), validating format agreement, non-negative variants, path
// safety, and path uniqueness.
func EncodeTracking(records []TrackedConflict, validator index.EntryValidator) ([]byte, error) {
	if len(records) == 0 {
		return nil, nil
	}
	val := validator
	sorted := slices.Clone(records)
	slices.SortFunc(sorted, func(a, b TrackedConflict) int {
		return strings.Compare(a.Path, b.Path)
	})

	var format object.Format
	var buf bytes.Buffer
	for i, r := range sorted {
		if r.Identity.IsZero() {
			return nil, &MalformedDataError{
				Operation: "EncodeTracking",
				Path:      r.Path,
				Field:     "identity",
				Reason:    "zero ConflictIdentity",
			}
		}
		if format == object.FormatUnset {
			format = r.Identity.Format()
		} else if r.Identity.Format() != format {
			return nil, &InvalidOptionsError{
				Operation: "EncodeTracking",
				Option:    "Identity",
				Reason:    fmt.Sprintf("mixed formats %s and %s in tracking set", format, r.Identity.Format()),
			}
		}
		if r.Variant < 0 {
			return nil, &MalformedDataError{
				Operation:  "EncodeTracking",
				Path:       r.Path,
				Identity:   r.Identity,
				Variant:    r.Variant,
				HasVariant: true,
				Field:      "variant",
				Reason:     "negative variant in tracking record",
			}
		}
		if pErr := worktree.CheckWorktreePath(r.Path, object.ModeRegular, val); pErr != nil {
			return nil, &MalformedDataError{
				Operation:  "EncodeTracking",
				Path:       r.Path,
				Identity:   r.Identity,
				Variant:    r.Variant,
				HasVariant: true,
				Field:      "path",
				Reason:     "unsafe tree path in tracking record",
				Cause:      pErr,
			}
		}
		if i > 0 && sorted[i-1].Path == r.Path {
			return nil, &MalformedDataError{
				Operation:  "EncodeTracking",
				Path:       r.Path,
				Identity:   r.Identity,
				Variant:    r.Variant,
				HasVariant: true,
				Field:      "path",
				Reason:     "duplicate path in tracking records",
			}
		}
		buf.WriteString(r.Identity.Hex())
		if r.Variant > 0 {
			buf.WriteByte('.')
			buf.WriteString(strconv.Itoa(r.Variant))
		}
		buf.WriteByte('\t')
		buf.WriteString(r.Path)
		buf.WriteByte(0)
	}
	return buf.Bytes(), nil
}

// ReadStateTracking reads and decodes `MERGE_RR` from a read-only
// [statefiles.StateTree], treating an absent `MERGE_RR` as empty tracking
// (`present == false`) without creating files or locks.
func ReadStateTracking(
	ctx context.Context,
	state statefiles.StateTree,
	format object.Format,
	validator index.EntryValidator,
) ([]TrackedConflict, bool, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in ReadStateTracking is misuse")
	}
	if !format.Valid() {
		return nil, false, &InvalidOptionsError{
			Operation: "ReadStateTracking",
			Option:    "Format",
			Reason:    "unrecognized object.Format",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if state == nil {
		return nil, false, nil
	}
	raw, err := state.ReadFile(ctx, "MERGE_RR")
	if err != nil {
		if errors.Is(err, statefiles.ErrNoEntry) {
			return nil, false, nil
		}
		return nil, false, err
	}
	recs, dErr := DecodeTracking(format, raw, validator)
	if dErr != nil {
		return nil, true, dErr
	}
	return recs, true, nil
}

// WriteStateTracking projects records to `MERGE_RR` inside state under
// `MERGE_RR.lock` (replacing by rename when non-empty, or durably removing
// `MERGE_RR` when empty) and reports the completed tracking step.
func WriteStateTracking(
	ctx context.Context,
	state statefiles.WritableStateTree,
	records []TrackedConflict,
	waitBound time.Duration,
	validator index.EntryValidator,
) ([]CacheStep, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in WriteStateTracking is misuse")
	}
	if state == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "statefiles.WritableStateTree",
			Subject:    "rerere.WriteStateTracking",
		}
	}
	if waitBound < 0 {
		return nil, &InvalidOptionsError{
			Operation: "WriteStateTracking",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	encoded, err := EncodeTracking(records, validator)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lock, err := state.AcquireLock(ctx, "MERGE_RR", waitBound)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = lock.Rollback()
		}
	}()
	if len(encoded) == 0 {
		rErr := state.RemoveFile(ctx, "MERGE_RR")
		if rErr != nil && !errors.Is(rErr, statefiles.ErrNoEntry) {
			return nil, rErr
		}
		if sErr := state.SyncDir(ctx, "."); sErr != nil && !errors.Is(sErr, statefiles.ErrNoEntry) {
			return nil, &OperationFailureError{
				Operation: "WriteStateTracking",
				Cause:     sErr,
				Unknown:   []CacheStep{{Kind: StepRemoveTracking, Path: "MERGE_RR"}},
			}
		}
		committed = true
		if rbErr := lock.Rollback(); rbErr != nil {
			return []CacheStep{{Kind: StepRemoveTracking, Path: "MERGE_RR"}}, rbErr
		}
		return []CacheStep{{Kind: StepRemoveTracking, Path: "MERGE_RR"}}, nil
	}
	if _, wErr := lock.Write(encoded); wErr != nil {
		return nil, wErr
	}
	if cErr := lock.Commit(ctx); cErr != nil {
		return nil, cErr
	}
	committed = true
	if sErr := state.SyncDir(ctx, "."); sErr != nil && !errors.Is(sErr, statefiles.ErrNoEntry) {
		return nil, &OperationFailureError{
			Operation: "WriteStateTracking",
			Cause:     sErr,
			Unknown:   []CacheStep{{Kind: StepPublishTracking, Path: "MERGE_RR"}},
		}
	}
	return []CacheStep{{Kind: StepPublishTracking, Path: "MERGE_RR"}}, nil
}
