package namespace

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"slices"
	"strings"
)

func (ns *namespacedStore) prefixExpectationPreservingWireInvalid(exp reference.Expectation) reference.Expectation {
	if exp.Kind() == reference.ExpectSymbolic {
		target := exp.Target()
		if _, err := reference.NewName(target.String()); err != nil {
			return exp
		}
		return reference.ExpectTarget(ns.prefixRaw(target.String()))
	}
	return exp
}

func (ns *namespacedStore) prefixNewStatePreservingWireInvalid(s reference.NewState) reference.NewState {
	if s.Kind() == reference.UpdateSet && s.Value().IsSymbolic() {
		target := s.Value().Target()
		if _, err := reference.NewName(target.String()); err != nil {
			return s
		}
		return reference.SetSymbolic(ns.prefixRaw(target.String()))
	}
	return s
}

func (ns *namespacedStore) unprefixExpectation(exp reference.Expectation) reference.Expectation {
	if exp.Kind() == reference.ExpectSymbolic {
		if rel, ok := ns.stripPrefixRaw(exp.Target().String()); ok {
			return reference.ExpectTarget(reference.RawName(rel))
		}
	}
	return exp
}

func (ns *namespacedStore) unprefixNewState(s reference.NewState) reference.NewState {
	if s.Kind() == reference.UpdateSet && s.Value().IsSymbolic() {
		if rel, ok := ns.stripPrefixRaw(s.Value().Target().String()); ok {
			return reference.SetSymbolic(reference.RawName(rel))
		}
	}
	return s
}

func (ns *namespacedStore) unprefixNameOrZero(n reference.Name) reference.Name {
	if n.IsZero() {
		return reference.Name{}
	}
	if rel, ok := ns.stripPrefixRaw(n.String()); ok {
		return reference.RawName(rel)
	}
	return reference.Name{}
}

func (ns *namespacedStore) unprefixValueForTenant(ctx context.Context, srcName reference.Name, v reference.Value) (reference.Value, string, error) {
	if v.IsZero() {
		return reference.Value{}, "empty reference value", nil
	}
	if !v.IsSymbolic() {
		return v, "", nil
	}
	relTarget, ok := ns.stripValidName(v.Target().String())
	if !ok {
		return reference.Value{}, "symbolic target outside namespace", nil
	}
	if err := reference.ValidateStoredSymbolicTarget(ctx, srcName, relTarget.String(), ns.v); err != nil {
		if !errors.Is(err, reference.ErrCorrupt) {
			return reference.Value{}, "", err
		}
		return reference.Value{}, ns.scrubString(err.Error()), nil
	}
	return reference.MustSymbolic(relTarget), "", nil
}

func (ns *namespacedStore) unprefixUpdate(u reference.Update) reference.Update {
	cp := reference.CloneUpdate(u)
	if rel, ok := ns.stripPrefixRaw(cp.Name.String()); ok {
		cp.Name = reference.RawName(rel)
	} else {
		cp.Name = reference.Name{}
	}
	cp.Old = ns.unprefixExpectation(cp.Old)
	cp.New = ns.unprefixNewState(cp.New)
	return cp
}

func rawAppliedFromError(err error) []reference.Update {
	switch e := err.(type) {
	case *reference.AlreadyExistsError:
		return e.Applied
	case *reference.NameConflictError:
		return e.Applied
	case *reference.CaseConflictError:
		return e.Applied
	case *reference.LockHeldError:
		return e.Applied
	case *reference.BatchOutcomeUnknownError:
		return e.Applied
	case *reference.BatchStorageFailureError:
		return e.Applied
	default:
		return nil
	}
}

func (ns *namespacedStore) unprefixApplied(
	applied []reference.Update,
	origUpdates []reference.Update,
	sentUpdates []reference.Update,
	origIdx []int,
) []reference.Update {
	if applied == nil {
		return nil
	}
	used := make([]bool, len(sentUpdates))
	out := make([]reference.Update, len(applied))
	for i, u := range applied {
		matched := false
		for k := range sentUpdates {
			if used[k] || sentUpdates[k].Name != u.Name {
				continue
			}
			mapped := k
			if origIdx != nil && k < len(origIdx) {
				mapped = origIdx[k]
			}
			if origUpdates != nil && mapped >= 0 && mapped < len(origUpdates) {
				out[i] = reference.CloneUpdate(origUpdates[mapped])
				used[k] = true
				matched = true
				break
			}
		}
		if !matched {
			out[i] = ns.unprefixUpdate(u)
		}
	}
	return out
}

func (ns *namespacedStore) scrubString(s string) string {
	if s == "" {
		return ""
	}
	return strings.ReplaceAll(s, ns.prefix.slash, "")
}

func (ns *namespacedStore) scrubPathOrSubject(s string) string {
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, ns.prefix.slash)
	s = strings.ReplaceAll(s, "/"+ns.prefix.slash, "/")
	s = strings.ReplaceAll(s, "\\"+ns.prefix.slash, "\\")
	return s
}

func (ns *namespacedStore) scrubTransactionEvent(
	ctx context.Context,
	ev reference.TransactionEvent,
	origUpdates []reference.Update,
	prefUpdates []reference.Update,
) (reference.TransactionEvent, error) {
	txUpdates := make([]reference.TransactionUpdate, len(ev.Updates))
	for i, tu := range ev.Updates {
		if i < len(origUpdates) && i < len(prefUpdates) && tu.Original.Name == prefUpdates[i].Name {
			tu.Original = reference.CloneUpdate(origUpdates[i])
		} else {
			tu.Original = ns.unprefixUpdate(tu.Original)
		}
		tu.TargetName = ns.unprefixNameOrZero(tu.TargetName)
		if !tu.CurrentValue.IsZero() {
			val, corruptDetail, err := ns.unprefixValueForTenant(ctx, tu.TargetName, tu.CurrentValue)
			if err != nil {
				return reference.TransactionEvent{}, err
			}
			if corruptDetail == "" {
				tu.CurrentValue = val
			} else {
				tu.CurrentValue = reference.Value{}
				tu.CurrentExists = false
			}
		}
		txUpdates[i] = tu
	}
	var held []string
	if ev.HeldLocks != nil {
		held = make([]string, len(ev.HeldLocks))
		for i, h := range ev.HeldLocks {
			held[i] = ns.scrubPathOrSubject(h)
		}
	}
	return reference.TransactionEvent{
		Phase:       ev.Phase,
		Updates:     txUpdates,
		HeldLocks:   held,
		LayoutUnits: ev.LayoutUnits,
	}, nil
}

func (ns *namespacedStore) scrubBatchOutcomes(
	ctx context.Context,
	outcomes []reference.UpdateOutcome,
	origUpdates []reference.Update,
	sentUpdates []reference.Update,
) error {
	for i := range outcomes {
		out := &outcomes[i]
		if out.Index >= 0 && out.Index < len(origUpdates) {
			out.Update = reference.CloneUpdate(origUpdates[out.Index])
		} else {
			out.Update = ns.unprefixUpdate(out.Update)
		}
		out.Target = ns.unprefixNameOrZero(out.Target)
		if out.HasFound {
			val, corruptDetail, err := ns.unprefixValueForTenant(ctx, out.Target, out.Found)
			if err != nil {
				return err
			}
			out.Found = val
			out.HasFound = corruptDetail == ""
		}
		if out.Err != nil {
			out.Err = ns.scrubBatchError(ctx, out.Err, origUpdates, sentUpdates, nil)
		}
	}
	return nil
}

func (ns *namespacedStore) scrubWriteEffect(eff *reference.WriteEffect) {
	eff.Original = ns.unprefixNameOrZero(eff.Original)
	eff.Target = ns.unprefixNameOrZero(eff.Target)
	if eff.Value.IsSymbolic() {
		if rel, ok := ns.stripValidName(eff.Value.Target().String()); ok {
			eff.Value = reference.MustSymbolic(rel)
		} else {
			eff.Value = reference.Value{}
		}
	}
}

func (ns *namespacedStore) scrubBatchResult(
	ctx context.Context,
	res *reference.BatchResult,
	origUpdates []reference.Update,
	sentUpdates []reference.Update,
) error {
	if err := ns.scrubBatchOutcomes(ctx, res.Outcomes, origUpdates, sentUpdates); err != nil {
		return err
	}
	for i := range res.Effects {
		ns.scrubWriteEffect(&res.Effects[i])
	}
	return nil
}

func (ns *namespacedStore) scrubReflogBatchResult(
	ctx context.Context,
	res *reflog.BatchResult,
	origUpdates []reference.Update,
	sentUpdates []reference.Update,
) error {
	if err := ns.scrubBatchOutcomes(ctx, res.Outcomes, origUpdates, sentUpdates); err != nil {
		return err
	}
	for i := range res.Effects {
		eff := &res.Effects[i]
		eff.Original = ns.unprefixNameOrZero(eff.Original)
		eff.Target = ns.unprefixNameOrZero(eff.Target)
		if eff.Value.IsSymbolic() {
			if rel, ok := ns.stripValidName(eff.Value.Target().String()); ok {
				eff.Value = reference.MustSymbolic(rel)
			} else {
				eff.Value = reference.Value{}
			}
		}
		for j := range eff.LogTargets {
			eff.LogTargets[j] = ns.unprefixNameOrZero(eff.LogTargets[j])
		}
	}
	return nil
}

func (ns *namespacedStore) scrubHistoryResult(ctx context.Context, res *reflog.Result) {
	if res == nil {
		return
	}
	res.Source = ns.unprefixNameOrZero(res.Source)
	res.Destination = ns.unprefixNameOrZero(res.Destination)

	scrubVal := func(name reference.Name, v *reference.Value, flag *bool) {
		if v.IsZero() {
			return
		}
		if val, corruptDetail, _ := ns.unprefixValueForTenant(ctx, name, *v); corruptDetail == "" {
			*v = val
		} else {
			*v = reference.Value{}
			*flag = false
		}
	}
	scrubVal(res.Source, &res.OldSourceRef, &res.HadSourceRef)
	scrubVal(res.Source, &res.NewSourceRef, &res.HasSourceRef)
	scrubVal(res.Destination, &res.OldDestRef, &res.HadDestRef)
	scrubVal(res.Destination, &res.NewDestRef, &res.HasDestRef)

	for i := range res.CompletedSteps {
		res.CompletedSteps[i].Name = ns.unprefixNameOrZero(res.CompletedSteps[i].Name)
	}
}

func (ns *namespacedStore) scrubError(err error) error {
	return ns.scrubBatchError(context.Background(), err, nil, nil, nil)
}

func (ns *namespacedStore) scrubTransferError(
	ctx context.Context,
	err error,
	origReq reflog.TransferRequest,
) error {
	if err == nil {
		return nil
	}
	if origReq.Source != origReq.Destination {
		var iho *reflog.InvalidHistoryOpError
		if errors.As(err, &iho) && iho.Result != nil && iho.Result.OldSourceRef.IsSymbolic() {
			if _, corruptDetail, vErr := ns.unprefixValueForTenant(ctx, origReq.Source, iho.Result.OldSourceRef); vErr != nil {
				return vErr
			} else if corruptDetail != "" {
				return &reference.CorruptError{
					Location: origReq.Source.String(),
					Detail:   corruptDetail,
				}
			}
		}
	}
	return ns.scrubBatchError(ctx, err, nil, nil, nil)
}

func (ns *namespacedStore) scrubBatchError(
	ctx context.Context,
	err error,
	origUpdates []reference.Update,
	sentUpdates []reference.Update,
	origIdx []int,
) error {
	if err == nil {
		return nil
	}
	mapIdx := func(i int) int {
		if origIdx != nil && i >= 0 && i < len(origIdx) {
			return origIdx[i]
		}
		return i
	}
	mapUpdate := func(mapped int, cur *reference.Update) *reference.Update {
		if origUpdates != nil && mapped >= 0 && mapped < len(origUpdates) {
			return reference.CloneUpdatePtr(origUpdates[mapped])
		}
		if cur != nil {
			u := ns.unprefixUpdate(*cur)
			return &u
		}
		return nil
	}

	remapped := reference.RemapBatchError(err, mapIdx, mapUpdate)

	switch e := remapped.(type) {
	case *reference.InvalidNameError:
		cp := *e
		if rel, ok := ns.stripPrefixRaw(cp.Name); ok {
			cp.Name = rel
		}
		cp.Reason = ns.scrubString(cp.Reason)
		return &cp

	case *reference.UnresolvableError:
		cp := *e
		cp.Start = ns.unprefixNameOrZero(cp.Start)
		var cleanChain []reference.Name
		for _, hop := range cp.Chain {
			relHop, ok := ns.stripValidName(hop.String())
			if !ok {
				break
			}
			cleanChain = append(cleanChain, relHop)
		}
		cp.Chain = cleanChain
		return &cp

	case *reference.NotExistError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		return &cp

	case *reference.AlreadyExistsError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		if !cp.Found.IsZero() {
			val, corruptDetail, vErr := ns.unprefixValueForTenant(ctx, cp.Name, cp.Found)
			if vErr != nil {
				return vErr
			}
			if corruptDetail == "" {
				cp.Found = val
			} else {
				cp.Found = reference.Value{}
			}
		}
		cp.Applied = ns.unprefixApplied(cp.Applied, origUpdates, sentUpdates, origIdx)
		return &cp

	case *reference.WrongOldValueError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		cp.Expected = ns.unprefixExpectation(cp.Expected)
		if cp.Update != nil && origUpdates != nil && cp.Index >= 0 && cp.Index < len(origUpdates) {
			cp.Expected = origUpdates[cp.Index].Old
		}
		if !cp.Found.IsZero() {
			val, corruptDetail, vErr := ns.unprefixValueForTenant(ctx, cp.Name, cp.Found)
			if vErr != nil {
				return vErr
			}
			if corruptDetail != "" {
				return &reference.CorruptError{
					Location: cp.Name.String(),
					Detail:   corruptDetail,
				}
			}
			cp.Found = val
		}
		return &cp

	case *reference.ExpectedSymbolicError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		cp.Expected = ns.unprefixNameOrZero(cp.Expected)
		if !cp.Found.IsZero() {
			val, corruptDetail, vErr := ns.unprefixValueForTenant(ctx, cp.Name, cp.Found)
			if vErr != nil {
				return vErr
			}
			if corruptDetail != "" {
				return &reference.CorruptError{
					Location: cp.Name.String(),
					Detail:   corruptDetail,
				}
			}
			cp.Found = val
		}
		return &cp

	case *reference.InvalidNewValueError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		if cp.Value.IsSymbolic() {
			if rel, ok := ns.stripPrefixRaw(cp.Value.Target().String()); ok {
				cp.Value = reference.SetSymbolic(reference.RawName(rel)).Value()
			}
		}
		cp.Reason = ns.scrubString(cp.Reason)
		return &cp

	case *reflog.InvalidHistoryEntryError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		cp.Reason = ns.scrubString(cp.Reason)
		return &cp

	case *reference.DuplicateUpdateError:
		cp := *e
		cp.Target = ns.unprefixNameOrZero(cp.Target)
		const dupHistPrefix = "duplicate history entry for "
		if strings.HasPrefix(cp.Reason, dupHistPrefix+ns.prefix.slash) {
			cp.Reason = dupHistPrefix + strings.TrimPrefix(cp.Reason, dupHistPrefix+ns.prefix.slash)
		} else {
			cp.Reason = ns.scrubString(cp.Reason)
		}
		return &cp

	case *reference.NameConflictError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		if !cp.Conflicting.IsZero() {
			if rel, ok := ns.stripValidName(cp.Conflicting.String()); ok {
				cp.Conflicting = rel
			} else {
				cp.Conflicting = reference.Name{}
				if cp.Reason == "" {
					cp.Reason = "prefix conflict outside namespace"
				}
			}
		}
		cp.Reason = ns.scrubString(cp.Reason)
		cp.Applied = ns.unprefixApplied(cp.Applied, origUpdates, sentUpdates, origIdx)
		return &cp

	case *reference.CaseConflictError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		if !cp.Conflicting.IsZero() {
			if rel, ok := ns.stripValidName(cp.Conflicting.String()); ok {
				cp.Conflicting = rel
			} else {
				cp.Conflicting = reference.Name{}
			}
		}
		cp.Applied = ns.unprefixApplied(cp.Applied, origUpdates, sentUpdates, origIdx)
		return &cp

	case *reference.LockHeldError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		cp.Resource = ns.scrubPathOrSubject(cp.Resource)
		cp.Path = ns.scrubPathOrSubject(cp.Path)
		cp.Applied = ns.unprefixApplied(cp.Applied, origUpdates, sentUpdates, origIdx)
		return &cp

	case *reference.BatchOutcomeUnknownError:
		cp := *e
		cp.Subject = ns.scrubPathOrSubject(cp.Subject)
		cp.Applied = ns.unprefixApplied(cp.Applied, origUpdates, sentUpdates, origIdx)
		return &cp

	case *reference.BatchStorageFailureError:
		cp := *e
		cp.Path = ns.scrubPathOrSubject(cp.Path)
		cp.Applied = ns.unprefixApplied(cp.Applied, origUpdates, sentUpdates, origIdx)
		return &cp

	case *reflog.HistorySelectionChangedError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		if cp.Result != nil {
			resCopy := *cp.Result
			resCopy.CompletedSteps = slices.Clone(resCopy.CompletedSteps)
			ns.scrubHistoryResult(ctx, &resCopy)
			cp.Result = &resCopy
		}
		return &cp

	case *reflog.InvalidHistoryOpError:
		cp := *e
		cp.Name = ns.unprefixNameOrZero(cp.Name)
		cp.Reason = ns.scrubString(cp.Reason)
		if cp.Result != nil {
			resCopy := *cp.Result
			resCopy.CompletedSteps = slices.Clone(resCopy.CompletedSteps)
			ns.scrubHistoryResult(ctx, &resCopy)
			cp.Result = &resCopy
		}
		return &cp
	}

	var ce *reference.CorruptError
	if errors.As(err, &ce) {
		cp := *ce
		cp.Location = ns.scrubPathOrSubject(cp.Location)
		cp.Detail = ns.scrubString(cp.Detail)
		return &cp
	}

	var sfe *reference.StorageFailureError
	if errors.As(err, &sfe) {
		cp := *sfe
		cp.Path = ns.scrubPathOrSubject(cp.Path)
		return &cp
	}

	return remapped
}
