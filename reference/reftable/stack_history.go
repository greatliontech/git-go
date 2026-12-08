package reftable

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// ExpireOptions configures explicit reftable history expiry on [*StackStore].
type ExpireOptions struct {
	Name             reference.Name
	CutoffSeconds    int64
	Predicate        reflog.Predicate
	ExpectedRef      reference.Expectation
	Rewrite          bool
	UpdateTip        bool
	DeleteRefIfEmpty bool
	LockTimeout      opt.Val[time.Duration]
}

// DefaultExpireOptions returns standard [ExpireOptions].
func DefaultExpireOptions() ExpireOptions {
	return ExpireOptions{}
}

// History returns surviving history entries for name in descending update-index
// order, omitting existence markers.
func (s *StackStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in History is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.validator); err != nil {
		return nil, err
	}
	if err := checkStackContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed("history"); err != nil {
		return nil, err
	}
	if s.excludeNames != nil && s.excludeNames(name) {
		return nil, nil
	}
	lease, err := s.acquireStack(ctx)
	if err != nil {
		return nil, err
	}
	defer lease.release()
	return lease.sr.History(ctx, name)
}

// HasHistory reports whether any non-deleted log record exists for name,
// including existence markers.
func (s *StackStore) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in HasHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.validator); err != nil {
		return false, err
	}
	if err := checkStackContext(ctx); err != nil {
		return false, err
	}
	if err := s.checkClosed("has-history"); err != nil {
		return false, err
	}
	if s.excludeNames != nil && s.excludeNames(name) {
		return false, nil
	}
	lease, err := s.acquireStack(ctx)
	if err != nil {
		return false, err
	}
	defer lease.release()
	return lease.sr.HasHistory(ctx, name)
}

// HistoryNames returns every reference name in s that has at least one
// non-deleted log record, including existence markers, in unsigned-byte Name
// order.
func (s *StackStore) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in HistoryNames is misuse")
	}
	if err := checkStackContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed("history-names"); err != nil {
		return nil, err
	}
	lease, err := s.acquireStack(ctx)
	if err != nil {
		return nil, err
	}
	defer lease.release()
	names, err := lease.sr.HistoryNames(ctx)
	if err != nil {
		return nil, err
	}
	if s.excludeNames == nil || len(names) == 0 {
		return names, nil
	}
	out := make([]reference.Name, 0, len(names))
	for _, n := range names {
		if !s.excludeNames(n) {
			out = append(out, n)
		}
	}
	return out, nil
}

// AppendHistory publishes one log-only table at a fresh update index containing
// the normalized history entry and no reference records.
func (s *StackStore) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	if ctx == nil {
		panic("reftable: nil context.Context in AppendHistory is misuse")
	}
	if _, err := ResolveLockTimeoutOverride(req.LockTimeout, s.shared.lockTimeout); err != nil {
		return err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, s.mutationValidator()); err != nil {
		return err
	}
	if err := checkStackContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed("append-history"); err != nil {
		return err
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return err
	}

	normMsg, err := reflog.NormalizeAppendMessage(req.Name, req.Message)
	if err != nil {
		return err
	}
	oldID := req.OldID
	if !oldID.IsSet() {
		oldID = reference.NullID(s.shared.format)
	}
	newID := req.NewID
	if !newID.IsSet() {
		newID = reference.NullID(s.shared.format)
	}
	entry := reflog.Entry{
		OldID:     oldID,
		NewID:     newID,
		Committer: req.Committer,
		Message:   normMsg,
	}
	if err := ValidateHistoryEntry(s.shared.format, req.Name, entry); err != nil {
		return err
	}

	lock, err := s.acquireStackWriteLock(ctx, req.LockTimeout)
	if err != nil {
		if lh, ok := err.(*reference.LockHeldError); ok && lh.Name.IsZero() {
			cp := *lh
			cp.Name = req.Name
			return &cp
		}
		return err
	}
	defer lock.Release()

	idx, _, err := lock.NextUpdateIndex(1)
	if err != nil {
		return err
	}
	logs := []LogRecord{{
		Name:        req.Name.String(),
		UpdateIndex: idx,
		Type:        LogTypeEntry,
		Entry:       entry,
	}}
	_, err = lock.PublishTable(ctx, idx, idx, nil, logs)
	return err
}

// ImportHistory installs oldestFirst entries under increasing update indexes in
// one atomic table publication, or an existence marker when oldestFirst is empty.
func (s *StackStore) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	if ctx == nil {
		panic("reftable: nil context.Context in ImportHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.mutationValidator()); err != nil {
		return err
	}
	if err := checkStackContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed("import-history"); err != nil {
		return err
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return err
	}

	normalized := make([]reflog.Entry, len(oldestFirst))
	for i, e := range oldestFirst {
		if !e.OldID.IsSet() {
			e.OldID = reference.NullID(s.shared.format)
		}
		if !e.NewID.IsSet() {
			e.NewID = reference.NullID(s.shared.format)
		}
		if err := ValidateHistoryEntry(s.shared.format, name, e); err != nil {
			return err
		}
		normalized[i] = e
	}

	lock, err := s.acquireStackWriteLock(ctx, opt.Val[time.Duration]{})
	if err != nil {
		return err
	}
	defer lock.Release()

	nameStr := name.String()
	priorRecs, err := lock.SurvivingLogRecords(ctx, nameStr)
	if err != nil {
		return err
	}

	var logs []LogRecord
	for _, pr := range priorRecs {
		logs = append(logs, LogRecord{
			Name:        nameStr,
			UpdateIndex: pr.UpdateIndex,
			Type:        LogTypeDelete,
		})
	}

	if len(normalized) == 0 {
		idx, _, idxErr := lock.NextUpdateIndex(1)
		if idxErr != nil {
			return idxErr
		}
		logs = append(logs, LogRecord{
			Name:              nameStr,
			UpdateIndex:       idx,
			Type:              LogTypeEntry,
			IsExistenceMarker: true,
		})
		_, err = lock.PublishTable(ctx, idx, idx, nil, logs)
		return err
	}

	count := uint64(len(normalized))
	minIdx, maxIdx, err := lock.NextUpdateIndex(count)
	if err != nil {
		return err
	}
	for i, e := range normalized {
		logs = append(logs, LogRecord{
			Name:        nameStr,
			UpdateIndex: minIdx + uint64(i),
			Type:        LogTypeEntry,
			Entry:       e,
		})
	}
	_, err = lock.PublishTable(ctx, minIdx, maxIdx, nil, logs)
	return err
}

// Expire performs explicit predicate-based history expiry under tables.list.lock
// while retaining any caller-supplied coordination lock hold through durable
// completion.
func (s *StackStore) Expire(ctx context.Context, opts ExpireOptions) (reflog.Result, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in Expire is misuse")
	}
	pred := opts.Predicate
	if pred == nil {
		cutoff := opts.CutoffSeconds
		pred = func(_ int, entry reflog.Entry) bool {
			return entry.Committer.When.Seconds < cutoff
		}
	}
	return s.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:             opts.Name,
		Predicate:        pred,
		ExpectedRef:      opts.ExpectedRef,
		Rewrite:          opts.Rewrite,
		UpdateTip:        opts.UpdateTip,
		DeleteRefIfEmpty: opts.DeleteRefIfEmpty,
		LockTimeout:      opts.LockTimeout,
	})
}

// DeleteHistory deletes selected history entries (by ordinal set or predicate)
// or removes the whole log in one atomic reftable publication, retaining the
// oldest surviving entry's original OldID on rewrite and installing an existence
// marker when all entries are deleted without removing the log.
func (s *StackStore) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in DeleteHistory is misuse")
	}
	if _, err := ResolveLockTimeoutOverride(req.LockTimeout, s.shared.lockTimeout); err != nil {
		return reflog.Result{}, err
	}
	mVal := s.mutationValidator()
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, mVal); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Name, req.ExpectedRef, mVal); err != nil {
		return reflog.Result{}, err
	}
	if err := checkStackContext(ctx); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(s.shared.format, req.Name, req.ExpectedRef); err != nil {
		return reflog.Result{}, err
	}
	if err := s.checkClosed("delete-history"); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return reflog.Result{}, err
	}

	lock, err := s.acquireStackWriteLock(ctx, req.LockTimeout)
	if err != nil {
		if lh, ok := err.(*reference.LockHeldError); ok && lh.Name.IsZero() {
			cp := *lh
			cp.Name = req.Name
			return reflog.Result{}, &cp
		}
		return reflog.Result{}, err
	}
	defer lock.Release()

	nameStr := req.Name.String()
	curRef, refExists, err := lock.LookupSnapshotEntry(ctx, nameStr)
	if err != nil {
		return reflog.Result{}, err
	}
	if refExists {
		var effErr error
		curRef, effErr = reference.EffectiveSnapshotEntry(ctx, nameStr, curRef, s.validator)
		if effErr != nil {
			return reflog.Result{}, effErr
		}
	}

	survivingRecs, err := lock.SurvivingLogRecords(ctx, nameStr)
	if err != nil {
		return reflog.Result{}, err
	}
	logExists := len(survivingRecs) > 0
	var entryRecs []LogRecord
	var curEntries []reflog.Entry
	var markerRecs []LogRecord
	for _, r := range survivingRecs {
		if r.IsExistenceMarker {
			markerRecs = append(markerRecs, r)
		} else {
			entryRecs = append(entryRecs, r)
			curEntries = append(curEntries, r.Entry)
		}
	}

	res := reflog.Result{
		Source:       req.Name,
		OldSourceRef: curRef.Value,
		HadSourceRef: refExists && !curRef.Broken,
		NewSourceRef: curRef.Value,
		HasSourceRef: refExists && !curRef.Broken,
		LogExists:    logExists,
	}

	if err := validateDeleteHistoryOptions(req, res); err != nil {
		return reflog.Result{}, err
	}

	refExpErr := reference.CheckExpectation(req.Name, req.ExpectedRef, curRef, refExists, s.shared.format, nil, 0)
	if errors.Is(refExpErr, reference.ErrInvalidNewValue) || errors.Is(refExpErr, reference.ErrCorrupt) {
		return reflog.Result{}, refExpErr
	}

	if err := reflog.CheckHistoryExpectation(req.Name, req.ExpectedHistory, logExists, curEntries, res); err != nil {
		return reflog.Result{}, err
	}

	if refExpErr != nil {
		return reflog.Result{}, refExpErr
	}

	if req.RemoveAll {
		needRefDel := req.DeleteRef && refExists
		if !logExists && !needRefDel {
			res.LogExists = false
			return res, nil
		}
		idx, _, idxErr := lock.NextUpdateIndex(1)
		if idxErr != nil {
			return reflog.Result{}, idxErr
		}
		var refs []RefRecord
		var logs []LogRecord
		if logExists {
			for _, sr := range survivingRecs {
				logs = append(logs, LogRecord{
					Name:        nameStr,
					UpdateIndex: sr.UpdateIndex,
					Type:        LogTypeDelete,
				})
			}
		}
		if needRefDel {
			refs = append(refs, RefRecord{
				Name:        nameStr,
				UpdateIndex: idx,
				Type:        RefTypeDelete,
			})
		}
		if _, pubErr := lock.PublishTable(ctx, idx, idx, refs, logs); pubErr != nil {
			return reflog.Result{}, pubErr
		}
		if logExists {
			res.RemovedEntries = slices.Clone(curEntries)
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "remove-log", Name: req.Name, Applied: true})
		}
		if needRefDel {
			res.NewSourceRef = reference.Value{}
			res.HasSourceRef = false
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "delete-ref", Name: req.Name, Applied: true})
		}
		res.LogExists = false
		return res, nil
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
		return res, nil
	}

	idx, _, err := lock.NextUpdateIndex(1)
	if err != nil {
		return reflog.Result{}, err
	}

	ordinals := make([]int, 0, len(selectedSet))
	for ord := range selectedSet {
		ordinals = append(ordinals, ord)
	}
	slices.Sort(ordinals)
	res.SelectedOrdinals = ordinals

	var retainedRecs []LogRecord
	var retainedEntries []reflog.Entry
	var removedEntries []reflog.Entry
	var logs []LogRecord
	var refs []RefRecord

	for ord, rec := range entryRecs {
		if _, sel := selectedSet[ord]; sel {
			removedEntries = append(removedEntries, rec.Entry)
			logs = append(logs, LogRecord{
				Name:        nameStr,
				UpdateIndex: rec.UpdateIndex,
				Type:        LogTypeDelete,
			})
		} else {
			retainedRecs = append(retainedRecs, rec)
			retainedEntries = append(retainedEntries, rec.Entry)
		}
	}
	res.SelectedEntries = slices.Clone(removedEntries)
	res.RemovedEntries = removedEntries

	rewritten := slices.Clone(retainedEntries)
	if req.Rewrite && len(retainedEntries) > 0 {
		oldestOrigOldID := retainedEntries[len(retainedEntries)-1].OldID
		rewritten = reflog.RewriteRetainedHistory(retainedEntries, oldestOrigOldID)
		for k, rRec := range retainedRecs {
			logs = append(logs, LogRecord{
				Name:        nameStr,
				UpdateIndex: rRec.UpdateIndex,
				Type:        LogTypeEntry,
				Entry:       rewritten[k],
			})
		}
	}
	res.Rewritten = slices.Clone(rewritten)

	if len(retainedRecs) == 0 && req.DeleteRefIfEmpty {
		for _, mr := range markerRecs {
			logs = append(logs, LogRecord{
				Name:        nameStr,
				UpdateIndex: mr.UpdateIndex,
				Type:        LogTypeDelete,
			})
		}
		if refExists {
			refs = append(refs, RefRecord{
				Name:        nameStr,
				UpdateIndex: idx,
				Type:        RefTypeDelete,
			})
		}
		if _, pubErr := lock.PublishTable(ctx, idx, idx, refs, logs); pubErr != nil {
			return reflog.Result{}, pubErr
		}
		res.LogExists = false
		res.CompletedSteps = append(res.CompletedSteps,
			reflog.Step{Kind: "delete-log", Name: req.Name, Applied: true},
		)
		if refExists {
			res.NewSourceRef = reference.Value{}
			res.HasSourceRef = false
			res.CompletedSteps = append(res.CompletedSteps,
				reflog.Step{Kind: "delete-ref", Name: req.Name, Applied: true},
			)
		}
		return res, nil
	}

	if len(retainedRecs) == 0 {
		for _, mr := range markerRecs {
			logs = append(logs, LogRecord{
				Name:        nameStr,
				UpdateIndex: mr.UpdateIndex,
				Type:        LogTypeDelete,
			})
		}
		logs = append(logs, LogRecord{
			Name:              nameStr,
			UpdateIndex:       idx,
			Type:              LogTypeEntry,
			IsExistenceMarker: true,
		})
	}

	updatedTip := false
	var newVal reference.Value
	if req.UpdateTip && len(rewritten) > 0 && refExists && !curRef.Broken && curRef.Value.IsDirect() && !rewritten[0].NewID.IsNull() {
		newVal = reference.MustDirect(rewritten[0].NewID)
		refs = append(refs, RefRecord{
			Name:        nameStr,
			UpdateIndex: idx,
			Type:        RefTypeDirect,
			ID:          rewritten[0].NewID,
		})
		updatedTip = true
	}

	if _, pubErr := lock.PublishTable(ctx, idx, idx, refs, logs); pubErr != nil {
		return reflog.Result{}, pubErr
	}

	res.LogExists = true
	res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "rewrite-log", Name: req.Name, Applied: true})
	if updatedTip {
		res.NewSourceRef = newVal
		res.HasSourceRef = true
		res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "update-tip", Name: req.Name, Applied: true})
	}
	return res, nil
}

func validateDeleteHistoryOptions(req reflog.DeleteRequest, baseRes reflog.Result) error {
	return reflog.ValidateDeleteRequest(req, func() (*reflog.Result, error) {
		cp := baseRes
		return &cp, nil
	})
}
