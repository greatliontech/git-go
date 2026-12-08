package reflog

import (
	"context"
	"errors"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("reflog: nil context.Context is misuse")
	}
	return ctx.Err()
}

// Update executes a [Batch] with optional co-committed reflog entries against u.
// When u (or an unwrapped store via [reference.UnwrapAs]) implements
// [BatchUpdater], Update delegates to [BatchUpdater.UpdateWithLog]. When u does
// not implement [BatchUpdater] and no update in batch carries a set Log
// input, Update delegates to [reference.Updater.Update]; otherwise it fails
// before any mutation with [*reference.CapabilityUnavailableError].
func Update(ctx context.Context, u reference.Updater, batch Batch) (BatchResult, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in Update is misuse")
	}
	if u == nil {
		panic("reflog: nil Updater in Update is misuse")
	}
	if bu, ok := reference.UnwrapAs[BatchUpdater](u); ok {
		return bu.UpdateWithLog(ctx, batch)
	}
	if !HasLogs(batch) {
		refBatch := ToRefBatch(batch)
		if symOverride, hasSymOverride := batch.TrackedSymref.Get(); hasSymOverride && !symOverride.IsZero() {
			v := reference.ValidatorOf(u)
			var isBrokenProbe func(string) (bool, error)
			if sc, ok := reference.UnwrapAs[reference.Scanner](u); ok {
				isBrokenProbe = func(raw string) (bool, error) {
					var foundBroken bool
					errStop := errors.New("stop")
					sErr := sc.Each(context.WithoutCancel(ctx), raw, func(ref reference.Ref) error {
						if ref.Name == raw {
							foundBroken = ref.Broken
							return errStop
						}
						if ref.Name > raw {
							return errStop
						}
						return nil
					})
					if sErr != nil && !errors.Is(sErr, errStop) {
						return false, sErr
					}
					return foundBroken, nil
				}
			}
			if err := reference.ValidateBatchOperandNames(ctx, refBatch.Updates, v, isBrokenProbe); err != nil {
				return BatchResult{}, err
			}
			if _, _, err := AdmitTrackedSymref(ctx, batch, Properties{}, v); err != nil {
				return BatchResult{}, err
			}
		}
		res, err := u.Update(ctx, refBatch)
		return FromRefBatchResult(res), err
	}
	return BatchResult{}, &reference.CapabilityUnavailableError{
		Capability: "BatchUpdater",
		Subject:    "Update",
	}
}

// Apply is a convenience helper executing a non-partial batch of updates with
// optional reflog inputs.
func Apply(ctx context.Context, u reference.Updater, updates ...BatchUpdate) error {
	_, err := Update(ctx, u, Batch{Updates: updates})
	return err
}

// Expire deletes reflog entries strictly older than cutoffSeconds using
// selected-set predicate deletion.
func Expire(ctx context.Context, d Deleter, name reference.Name, cutoffSeconds int64, rewrite, updateTip, deleteIfEmpty bool) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in Expire is misuse")
	}
	if d == nil {
		panic("reflog: nil Deleter in Expire is misuse")
	}
	return d.DeleteHistory(ctx, DeleteRequest{
		Name:             name,
		Rewrite:          rewrite,
		UpdateTip:        updateTip,
		DeleteRefIfEmpty: deleteIfEmpty,
		Predicate: func(_ int, entry Entry) bool {
			return entry.Committer.When.Seconds < cutoffSeconds
		},
	})
}

// NewRootSource returns a [reference.RootSource] yielding every direct reference
// target ID, peeled ID, non-null reflog entry ID, and [reference.ExtraRootSource]
// ID held by s.
func NewRootSource(s reference.Scanner) reference.RootSource {
	if s == nil {
		panic("reflog: nil Scanner in NewRootSource is misuse")
	}
	return reference.RootSourceFunc(func(ctx context.Context) ([]object.ID, error) {
		if ctx == nil {
			panic("reflog: nil context.Context in Roots is misuse")
		}
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		seen := make(map[object.ID]struct{})
		roots, err := reference.AppendEachRoots(ctx, s, seen, nil)
		if err != nil {
			return nil, err
		}
		add := func(id object.ID) {
			if id.IsSet() && !id.IsNull() {
				if _, ok := seen[id]; !ok {
					seen[id] = struct{}{}
					roots = append(roots, id)
				}
			}
		}
		if hr, ok := reference.UnwrapAs[HistoryReader](s); ok {
			names, err := hr.HistoryNames(ctx)
			if err != nil {
				return nil, err
			}
			for _, name := range names {
				entries, err := hr.History(ctx, name)
				if err != nil {
					return nil, err
				}
				for _, e := range entries {
					add(e.OldID)
					add(e.NewID)
				}
			}
		} else if rd, ok := reference.UnwrapAs[Reader](s); ok && rd != nil {
			var names []reference.Name
			seenNames := make(map[reference.Name]struct{})
			addProbe := func(n reference.Name) {
				if n.IsZero() {
					return
				}
				if _, dup := seenNames[n]; !dup {
					seenNames[n] = struct{}{}
					names = append(names, n)
				}
			}
			if props, hasProps := PropertiesOf(s); hasProps {
				addProbe(props.TrackedSymref)
				addProbe(props.RetargetSymref)
			}
			if err := s.Each(ctx, "", func(r reference.Ref) error {
				if n, nErr := reference.NewName(r.Name); nErr == nil {
					addProbe(n)
				}
				return nil
			}); err != nil {
				return nil, err
			}
			for _, name := range names {
				entries, err := rd.History(ctx, name)
				if err != nil {
					if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrInvalidName) {
						continue
					}
					return nil, err
				}
				for _, e := range entries {
					add(e.OldID)
					add(e.NewID)
				}
			}
		}
		return reference.AppendExtraRoots(ctx, s, seen, roots)
	})
}

// CollectViewRoots collects all deduplicated, sorted local [object.ID] roots
// reachable from refs (unwrapping [reference.RawView] when refs implements
// [reference.Store]): direct and peeled reference targets, reflog entry IDs,
// [reference.ExtraRootSource] recovery roots, and resolved targets of
// extraSymStarts and every symbolic reference in the view. Unset and null IDs
// are omitted; format mismatches fail with [*object.FormatMismatchError] and
// broken references fail with [*reference.CorruptError].
func CollectViewRoots(
	ctx context.Context,
	format object.Format,
	refs reference.Source,
	extraSymStarts ...reference.Name,
) ([]object.ID, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in CollectViewRoots is misuse")
	}
	if refs == nil {
		panic("reflog: nil reference.Source in CollectViewRoots is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	var ids []object.ID
	appendValid := func(id object.ID) error {
		if !id.IsSet() {
			return nil
		}
		if id.Format() != format {
			return &object.FormatMismatchError{
				Expected: format,
				Actual:   id.Format(),
				ID:       id,
			}
		}
		if !id.IsNull() {
			ids = append(ids, id)
		}
		return nil
	}

	rawRefs := refs
	if st, ok := refs.(reference.Store); ok {
		rawRefs = reference.RawView(st)
	} else if st, ok := reference.UnwrapAs[reference.Store](refs); ok && st != nil && reference.ValidatorOf(st) != nil {
		rawRefs = reference.RawView(st)
	}
	if rawRefs.Format().Valid() && rawRefs.Format() != format {
		return nil, &object.FormatMismatchError{
			Expected: format,
			Actual:   rawRefs.Format(),
		}
	}
	refRoots, err := NewRootSource(rawRefs).Roots(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range refRoots {
		if err := appendValid(id); err != nil {
			return nil, err
		}
	}
	if _, hasHR := reference.UnwrapAs[HistoryReader](rawRefs); !hasHR {
		if rd, ok := reference.UnwrapAs[Reader](rawRefs); ok && rd != nil {
			probed := make(map[reference.Name]struct{}, len(extraSymStarts))
			for _, start := range extraSymStarts {
				if start.IsZero() {
					continue
				}
				if _, dup := probed[start]; dup {
					continue
				}
				probed[start] = struct{}{}
				entries, hErr := rd.History(ctx, start)
				if hErr != nil {
					if errors.Is(hErr, reference.ErrNotExist) || errors.Is(hErr, reference.ErrInvalidName) {
						continue
					}
					return nil, hErr
				}
				for _, e := range entries {
					if err := appendValid(e.OldID); err != nil {
						return nil, err
					}
					if err := appendValid(e.NewID); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	resolvedStarts := make(map[reference.Name]struct{})
	resolveSym := func(name reference.Name) error {
		if name.IsZero() {
			return nil
		}
		if _, done := resolvedStarts[name]; done {
			return nil
		}
		resolvedStarts[name] = struct{}{}
		res, rErr := reference.ResolveWithOptions(ctx, rawRefs, name, reference.ResolveOptions{Validator: reference.AllowAllValidator()})
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) {
				return nil
			}
			return rErr
		}
		if !res.Unborn {
			if err := appendValid(res.ID); err != nil {
				return err
			}
		}
		return nil
	}

	for _, start := range extraSymStarts {
		if err := resolveSym(start); err != nil {
			return nil, err
		}
	}

	var symNames []reference.Name
	if err := rawRefs.Each(ctx, "", func(ref reference.Ref) error {
		if ref.Broken {
			return &reference.CorruptError{Location: ref.Name, Detail: ref.BrokenDetail}
		}
		if ref.Value.IsSymbolic() {
			n, nErr := reference.NewName(ref.Name)
			if nErr != nil {
				return nErr
			}
			symNames = append(symNames, n)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, symName := range symNames {
		if err := resolveSym(symName); err != nil {
			return nil, err
		}
	}

	return object.NormalizeIDSet(ids), nil
}

// MigrateOptions configures [Migrate].
type MigrateOptions struct {
	DropHistory bool
}

// DefaultMigrateOptions returns standard [MigrateOptions] preserving history.
func DefaultMigrateOptions() MigrateOptions {
	return MigrateOptions{}
}

// Migrate copies all references (preserving symbolic targets and peeled IDs) in
// one initial batch and, unless DropHistory is set, all reflog histories in
// oldest-to-newest order from src to dst.
func Migrate(ctx context.Context, src, dst reference.Store, opts MigrateOptions) error {
	if ctx == nil {
		panic("reflog: nil context.Context in Migrate is misuse")
	}
	if err := reference.ValidateMigrateEndpoints(src, dst); err != nil {
		return err
	}

	var hr HistoryReader
	var imp Importer
	if !opts.DropHistory {
		var hasHR bool
		hr, hasHR = reference.UnwrapAs[HistoryReader](src)
		if !hasHR {
			return &reference.CapabilityUnavailableError{
				Capability: "HistoryReader",
				Subject:    "Migrate",
			}
		}
		var hasImp bool
		imp, hasImp = reference.UnwrapAs[Importer](dst)
		if !hasImp {
			return &reference.CapabilityUnavailableError{
				Capability: "Importer",
				Subject:    "Migrate",
			}
		}
	}

	if err := checkContext(ctx); err != nil {
		return err
	}

	var historyNames []reference.Name
	if !opts.DropHistory {
		var err error
		historyNames, err = hr.HistoryNames(ctx)
		if err != nil {
			return err
		}
	}

	if err := reference.Migrate(ctx, src, dst); err != nil {
		return err
	}
	if opts.DropHistory || len(historyNames) == 0 {
		return nil
	}
	for _, name := range historyNames {
		if err := checkContext(ctx); err != nil {
			return err
		}
		entries, err := hr.History(ctx, name)
		if err != nil {
			return err
		}
		oldestFirst := slices.Clone(entries)
		slices.Reverse(oldestFirst)
		if err := imp.ImportHistory(ctx, name, oldestFirst); err != nil {
			return err
		}
	}
	return nil
}
