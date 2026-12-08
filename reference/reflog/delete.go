package reflog

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Predicate selects reflog entries to delete under locked history (0 = newest).
type Predicate func(ordinal int, entry Entry) bool

// DeleteRequest configures [Deleter.DeleteHistory] (single ordinal, ordinal set,
// predicate/expiry, or whole-log removal).
type DeleteRequest struct {
	Name             reference.Name
	RemoveAll        bool                   // whole-history removal
	Ordinals         []int                  // newest-first ordinals when Predicate == nil && !RemoveAll
	Predicate        Predicate              // predicate selection (takes no Expectation)
	ExpectedRef      reference.Expectation  // optional reference expectation; zero value is ExpectAnything
	ExpectedHistory  Expectation            // required for Ordinals; optional for RemoveAll; forbidden for Predicate
	Rewrite          bool                   // relink retained old IDs
	UpdateTip        bool                   // update direct ref tip to newest retained NewID
	DeleteRefIfEmpty bool                   // delete ref + log when selection empties log
	DeleteRef        bool                   // delete ref with RemoveAll when explicitly selected
	LockTimeout      opt.Val[time.Duration] // optional per-call writer lock wait bound; opt.Of(0) forces immediate non-blocking attempt
}

// RewriteRetainedHistory relinks each retained entry's OldID in oldest-to-newest
// order to the preceding retained entry's NewID, setting the oldest retained
// entry's OldID to oldestInitialOldID.
// Input and output slices are ordered newest-first.
func RewriteRetainedHistory(newestFirst []Entry, oldestInitialOldID object.ID) []Entry {
	if len(newestFirst) == 0 {
		return nil
	}
	out := slices.Clone(newestFirst)
	prevNew := oldestInitialOldID
	for i := len(out) - 1; i >= 0; i-- {
		out[i].OldID = prevNew
		prevNew = out[i].NewID
	}
	return out
}

// ValidateDeleteRequest checks mutually exclusive flags and ordinal bounds on
// req before acquiring write locks or mutating history, populating
// [*InvalidHistoryOpError] with a best-effort [Result] built lazily via
// makeBaseResult and propagating any operational error returned by makeBaseResult.
func ValidateDeleteRequest(req DeleteRequest, makeBaseResult func() (*Result, error)) error {
	invalidOp := func(ord int, reason string) error {
		var res *Result
		if makeBaseResult != nil {
			var err error
			res, err = makeBaseResult()
			if err != nil {
				return err
			}
		}
		return &InvalidHistoryOpError{
			Name:    req.Name,
			Ordinal: ord,
			Reason:  reason,
			Result:  res,
		}
	}
	if req.RemoveAll {
		if len(req.Ordinals) > 0 || req.Predicate != nil || req.Rewrite || req.UpdateTip || req.DeleteRefIfEmpty {
			return invalidOp(0, "RemoveAll cannot be combined with entry-selection, Rewrite, UpdateTip, or DeleteRefIfEmpty")
		}
		return nil
	}
	if req.DeleteRef {
		return invalidOp(0, "DeleteRef applies only to RemoveAll")
	}
	if req.Predicate != nil && (len(req.Ordinals) > 0 || req.ExpectedHistory.IsSet()) {
		return invalidOp(0, "Predicate selection cannot be combined with Ordinals or ExpectedHistory")
	}
	if req.Predicate == nil {
		if !req.ExpectedHistory.IsSet() {
			return invalidOp(0, "ordinal selection requires ExpectedHistory")
		}
		for _, ord := range req.Ordinals {
			if ord < 0 || !req.ExpectedHistory.Exists() || ord >= req.ExpectedHistory.EntryCount() {
				return invalidOp(ord, "history ordinal out of range")
			}
		}
	}
	return nil
}

// PlannedDelete describes the validated outcome of [PlanDelete] under writer exclusion.
type PlannedDelete struct {
	Result    Result
	NoOp      bool
	RemoveLog bool
	Retained  []Entry
	DeleteRef bool
	UpdateTip bool
	NewTip    reference.Value
}

// PlanDelete evaluates [DeleteRequest] against locked reference and history state.
// oldestInitialOldID supplies the initial OldID for [RewriteRetainedHistory] when
// req.Rewrite is true (e.g. NullID(format) for mem/files, or retained[len-1].OldID
// for reftable).
func PlanDelete(
	format object.Format,
	req DeleteRequest,
	curRef reference.SnapshotEntry,
	refExists bool,
	curEntries []Entry,
	logExists bool,
	oldestInitialOldID func(oldest Entry) object.ID,
	stepPrefix []Step,
) (PlannedDelete, error) {
	res := Result{
		Source:         req.Name,
		OldSourceRef:   curRef.Value,
		HadSourceRef:   refExists && !curRef.Broken,
		NewSourceRef:   curRef.Value,
		HasSourceRef:   refExists && !curRef.Broken,
		LogExists:      logExists,
		CompletedSteps: slices.Clone(stepPrefix),
	}

	if err := ValidateDeleteRequest(req, func() (*Result, error) {
		cp := res
		return &cp, nil
	}); err != nil {
		return PlannedDelete{}, err
	}

	refExpErr := reference.CheckExpectation(req.Name, req.ExpectedRef, curRef, refExists, format, nil, 0)
	if errors.Is(refExpErr, reference.ErrInvalidNewValue) || errors.Is(refExpErr, reference.ErrCorrupt) {
		return PlannedDelete{}, refExpErr
	}

	if err := CheckHistoryExpectation(req.Name, req.ExpectedHistory, logExists, curEntries, res); err != nil {
		return PlannedDelete{}, err
	}

	if refExpErr != nil {
		return PlannedDelete{}, refExpErr
	}

	if req.RemoveAll {
		needRefDel := req.DeleteRef && refExists
		res.LogExists = false
		if !logExists && !needRefDel {
			return PlannedDelete{Result: res, NoOp: true}, nil
		}
		if logExists {
			res.RemovedEntries = slices.Clone(curEntries)
			res.CompletedSteps = append(res.CompletedSteps, Step{Kind: "remove-log", Name: req.Name, Applied: true})
		}
		if needRefDel {
			res.NewSourceRef = reference.Value{}
			res.HasSourceRef = false
			res.CompletedSteps = append(res.CompletedSteps, Step{Kind: "delete-ref", Name: req.Name, Applied: true})
		}
		return PlannedDelete{
			Result:    res,
			RemoveLog: logExists,
			DeleteRef: needRefDel,
		}, nil
	}

	selectedSet := make(map[int]struct{})
	if req.Predicate != nil {
		for ord, entry := range curEntries {
			if req.Predicate(ord, entry) {
				selectedSet[ord] = struct{}{}
			}
		}
	} else {
		for _, ord := range req.Ordinals {
			selectedSet[ord] = struct{}{}
		}
	}

	if len(selectedSet) == 0 {
		res.Rewritten = slices.Clone(curEntries)
		return PlannedDelete{Result: res, NoOp: true, Retained: res.Rewritten}, nil
	}

	ordinals := make([]int, 0, len(selectedSet))
	for ord := range selectedSet {
		ordinals = append(ordinals, ord)
	}
	slices.Sort(ordinals)
	res.SelectedOrdinals = ordinals

	var retained, removed []Entry
	for ord, entry := range curEntries {
		if _, sel := selectedSet[ord]; sel {
			removed = append(removed, entry)
		} else {
			retained = append(retained, entry)
		}
	}
	res.SelectedEntries = slices.Clone(removed)
	res.RemovedEntries = removed

	if req.Rewrite && len(retained) > 0 {
		initOld := reference.NullID(format)
		if oldestInitialOldID != nil {
			initOld = oldestInitialOldID(retained[len(retained)-1])
		}
		retained = RewriteRetainedHistory(retained, initOld)
	}
	res.Rewritten = slices.Clone(retained)

	if len(retained) == 0 && req.DeleteRefIfEmpty {
		res.LogExists = false
		res.CompletedSteps = append(res.CompletedSteps, Step{Kind: "delete-log", Name: req.Name, Applied: true})
		needRefDel := refExists
		if needRefDel {
			res.NewSourceRef = reference.Value{}
			res.HasSourceRef = false
			res.CompletedSteps = append(res.CompletedSteps, Step{Kind: "delete-ref", Name: req.Name, Applied: true})
		}
		return PlannedDelete{
			Result:    res,
			RemoveLog: true,
			DeleteRef: needRefDel,
		}, nil
	}

	res.LogExists = true
	res.CompletedSteps = append(res.CompletedSteps, Step{Kind: "rewrite-log", Name: req.Name, Applied: true})
	var updateTip bool
	var newTip reference.Value
	if req.UpdateTip && len(retained) > 0 && refExists && !curRef.Broken && curRef.Value.IsDirect() && !retained[0].NewID.IsNull() {
		newTip = reference.MustDirect(retained[0].NewID)
		res.NewSourceRef = newTip
		res.HasSourceRef = true
		res.CompletedSteps = append(res.CompletedSteps, Step{Kind: "update-tip", Name: req.Name, Applied: true})
		updateTip = true
	}
	return PlannedDelete{
		Result:    res,
		Retained:  retained,
		UpdateTip: updateTip,
		NewTip:    newTip,
	}, nil
}

func scrubHistoryValue(ctx context.Context, v reference.Validator, name reference.Name, val *reference.Value, present *bool) {
	if val == nil || val.IsZero() {
		return
	}
	if reference.CheckEffectiveStoredRefDomain(ctx, v, name, *val) != nil {
		*val = reference.Value{}
		if present != nil {
			*present = false
		}
	}
}

func scrubHistoryResult(ctx context.Context, v reference.Validator, res *Result) {
	if res == nil {
		return
	}
	scrubHistoryValue(ctx, v, res.Source, &res.OldSourceRef, &res.HadSourceRef)
	scrubHistoryValue(ctx, v, res.Source, &res.NewSourceRef, &res.HasSourceRef)
	dst := res.Destination
	if dst.IsZero() {
		dst = res.Source
	}
	scrubHistoryValue(ctx, v, dst, &res.OldDestRef, &res.HadDestRef)
	scrubHistoryValue(ctx, v, dst, &res.NewDestRef, &res.HasDestRef)
}

func scrubHistoryError(ctx context.Context, v reference.Validator, err error, checkSymSource reference.Name) error {
	if err == nil {
		return nil
	}
	var wov *reference.WrongOldValueError
	if errors.As(err, &wov) && !wov.Found.IsZero() {
		if domErr := reference.CheckEffectiveStoredRefDomain(ctx, v, wov.Name, wov.Found); domErr != nil {
			return domErr
		}
	}
	var ae *reference.AlreadyExistsError
	if errors.As(err, &ae) && !ae.Found.IsZero() {
		if domErr := reference.CheckEffectiveStoredRefDomain(ctx, v, ae.Name, ae.Found); domErr != nil {
			if !errors.Is(domErr, reference.ErrCorrupt) {
				return domErr
			}
			aeCopy := *ae
			aeCopy.Found = reference.Value{}
			return &aeCopy
		}
	}
	var iho *InvalidHistoryOpError
	if errors.As(err, &iho) && iho.Result != nil {
		if !checkSymSource.IsZero() && iho.Name == checkSymSource && !iho.Result.OldSourceRef.IsZero() {
			if domErr := reference.CheckEffectiveStoredRefDomain(ctx, v, checkSymSource, iho.Result.OldSourceRef); domErr != nil {
				return domErr
			}
		}
		resCopy := *iho.Result
		scrubHistoryResult(ctx, v, &resCopy)
		ihoCopy := *iho
		ihoCopy.Result = &resCopy
		return &ihoCopy
	}
	var hsc *HistorySelectionChangedError
	if errors.As(err, &hsc) && hsc.Result != nil {
		resCopy := *hsc.Result
		scrubHistoryResult(ctx, v, &resCopy)
		hscCopy := *hsc
		hscCopy.Result = &resCopy
		return &hscCopy
	}
	return err
}

// DeleteHistoryValidated executes [Deleter.DeleteHistory] against rawBase and
// del under validator v, enforcing pre-lock request/expectation validation,
// effective stored-reference domain inspection, and result/error scrubbing for
// stores that do not natively bind v via [reference.ValidatorBindable].
func DeleteHistoryValidated(
	ctx context.Context,
	format object.Format,
	rawBase reference.Reader,
	del Deleter,
	v reference.Validator,
	req DeleteRequest,
) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in DeleteHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Name, req.ExpectedRef, v); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(format, req.Name, req.ExpectedRef); err != nil {
		return Result{}, err
	}
	cur, exists, lErr := reference.InspectEffectiveStoreRef(ctx, rawBase, v, req.Name)
	if lErr != nil {
		return Result{}, lErr
	}
	makeBaseResult := func() (*Result, error) {
		var logExists bool
		if lc, ok := reference.UnwrapAs[Checker](rawBase); ok {
			has, hErr := lc.HasHistory(ctx, req.Name)
			if hErr != nil && !errors.Is(hErr, reference.ErrInvalidName) {
				return nil, hErr
			}
			logExists = has
		}
		return &Result{
			Source:       req.Name,
			OldSourceRef: cur.Value,
			HadSourceRef: exists && !cur.Broken,
			NewSourceRef: cur.Value,
			HasSourceRef: exists && !cur.Broken,
			LogExists:    logExists,
		}, nil
	}
	if err := ValidateDeleteRequest(req, makeBaseResult); err != nil {
		return Result{}, err
	}
	if err := reference.CheckExpectation(req.Name, req.ExpectedRef, cur, exists, format, nil, 0); err != nil {
		if !req.ExpectedHistory.IsSet() || errors.Is(err, reference.ErrInvalidNewValue) || errors.Is(err, reference.ErrCorrupt) {
			return Result{}, err
		}
	}
	delegatedReq := req
	if delegatedReq.UpdateTip && exists && cur.Broken {
		delegatedReq.UpdateTip = false
	}
	res, err := del.DeleteHistory(ctx, delegatedReq)
	scrubHistoryResult(ctx, v, &res)
	if err != nil {
		return res, scrubHistoryError(ctx, v, err, reference.Name{})
	}
	return res, nil
}
