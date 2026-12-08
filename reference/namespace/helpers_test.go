package namespace_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"maps"
	"slices"
	"strings"
	"sync"
)

func testSHA1ID(b byte) object.ID {
	id, err := object.ParseID(object.SHA1, strings.Repeat(fmt.Sprintf("%02x", b), 20))
	if err != nil {
		panic(err)
	}
	return id
}

func testCommitter(sec int64) object.Identity {
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
	}
	ident.When.Seconds = sec
	return ident
}

// testFakeCore holds shared multi-tenant in-memory state used to exercise both
// a ValidatorBindable store view and a minimal non-ValidatorBindable custom
// reference.Store provider without importing stores/* or policy/*.
type testFakeCore struct {
	mu       sync.Mutex
	format   object.Format
	props    reference.StoreProperties
	logProps reflog.Properties
	refs     map[string]reference.SnapshotEntry
	logs     map[string][]reflog.Entry // newest-first
	extras   []object.ID
	onLock   func(attempt int)
	lockTry  int
}

func newTestFakeCore(format object.Format, props reference.StoreProperties, logProps ...reflog.Properties) *testFakeCore {
	var lp reflog.Properties
	if len(logProps) > 0 {
		lp = logProps[0]
	}
	return &testFakeCore{
		format:   format,
		props:    props,
		logProps: lp,
		refs:     make(map[string]reference.SnapshotEntry),
		logs:     make(map[string][]reflog.Entry),
	}
}

func (c *testFakeCore) setRaw(name string, entry reference.SnapshotEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refs[name] = entry
}

func (c *testFakeCore) lookup(ctx context.Context, name reference.Name, v reference.Validator) (reference.Value, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, v); err != nil {
		return reference.Value{}, err
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	c.mu.Lock()
	e, ok := c.refs[name.String()]
	c.mu.Unlock()
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	if e.Broken {
		return reference.Value{}, &reference.CorruptError{Location: name.String(), Detail: e.BrokenDetail}
	}
	if e.Value.IsSymbolic() {
		if err := reference.ValidateStoredSymbolicTarget(ctx, name, e.Value.Target().String(), v); err != nil {
			return reference.Value{}, err
		}
	}
	return e.Value, nil
}

func (c *testFakeCore) each(ctx context.Context, prefix string, fn func(reference.Ref) error, v reference.Validator) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	snap := maps.Clone(c.refs)
	c.mu.Unlock()

	var keys []string
	for k, e := range snap {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if !e.Broken && !reference.IncludeInScan(v, k) {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		e := snap[k]
		nObj, nErr := reference.NewName(k)
		if nErr != nil {
			if err := fn(reference.Ref{Name: k, Broken: true, BrokenDetail: nErr.Error(), RawBytes: slices.Clone(e.RawBytes)}); err != nil {
				return err
			}
			continue
		}
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nObj, v); vErr != nil {
			if !errors.Is(vErr, reference.ErrInvalidName) {
				return vErr
			}
			if err := fn(reference.Ref{Name: k, Broken: true, BrokenDetail: vErr.Error(), RawBytes: slices.Clone(e.RawBytes)}); err != nil {
				return err
			}
			continue
		}
		if e.Broken {
			if err := fn(reference.Ref{Name: k, ValidName: nObj, Broken: true, BrokenDetail: e.BrokenDetail, RawBytes: slices.Clone(e.RawBytes)}); err != nil {
				return err
			}
			continue
		}
		if e.Value.IsSymbolic() {
			if sErr := reference.ValidateStoredSymbolicTarget(ctx, nObj, e.Value.Target().String(), v); sErr != nil {
				if !errors.Is(sErr, reference.ErrCorrupt) {
					return sErr
				}
				if err := fn(reference.Ref{Name: k, ValidName: nObj, Broken: true, BrokenDetail: sErr.Error(), RawBytes: []byte(e.Value.Target().String())}); err != nil {
					return err
				}
				continue
			}
		}
		if err := fn(reference.Ref{Name: k, ValidName: nObj, Value: e.Value}); err != nil {
			return err
		}
	}
	return nil
}

func (c *testFakeCore) projectSnapshot(ctx context.Context, v reference.Validator) (map[string]reference.SnapshotEntry, error) {
	out := make(map[string]reference.SnapshotEntry, len(c.refs))
	for k, e := range c.refs {
		if e.Broken {
			out[k] = e
			continue
		}
		excluded := !reference.IncludeInScan(v, k)
		nObj, nErr := reference.NewName(k)
		if nErr != nil {
			out[k] = reference.SnapshotEntry{Broken: true, ExcludedFromEach: excluded, BrokenDetail: nErr.Error(), RawBytes: slices.Clone(e.RawBytes)}
			continue
		}
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nObj, v); vErr != nil {
			if !errors.Is(vErr, reference.ErrInvalidName) {
				return nil, vErr
			}
			out[k] = reference.SnapshotEntry{Broken: true, ExcludedFromEach: excluded, BrokenDetail: vErr.Error(), RawBytes: slices.Clone(e.RawBytes)}
			continue
		}
		e.ExcludedFromEach = excluded
		out[k] = e
	}
	return out, nil
}

func (c *testFakeCore) update(ctx context.Context, batch reference.Batch, v reference.Validator) (reference.BatchResult, error) {
	res, err := c.updateWithLog(ctx, reflog.FromRefBatch(batch), v)
	return reflog.ToRefBatchResult(res), err
}

func (c *testFakeCore) updateWithLog(ctx context.Context, batch reflog.Batch, v reference.Validator) (reflog.BatchResult, error) {
	refBatch := reflog.ToRefBatch(batch)
	c.mu.Lock()
	preProj, pErr := c.projectSnapshot(context.WithoutCancel(ctx), v)
	c.mu.Unlock()
	if pErr != nil {
		return reflog.BatchResult{}, pErr
	}
	if err := reference.ValidateBatchOperandNames(ctx, refBatch.Updates, v, func(raw string) (bool, error) {
		e, ok := preProj[raw]
		return ok && e.Broken && !e.ExcludedFromEach, nil
	}); err != nil {
		return reflog.BatchResult{}, err
	}
	if _, _, err := reflog.AdmitTrackedSymref(ctx, batch, c.logProps, v); err != nil {
		return reflog.BatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return reflog.BatchResult{}, err
	}

	var sess *reference.TransactionSession
	sess, ctx = reference.EnsureTransactionSession(ctx, refBatch)
	if res, err := sess.Preparing(ctx, "fake-preparing"); err != nil {
		return reflog.FromRefBatchResult(res), err
	}

	c.mu.Lock()
	hook := c.onLock
	c.lockTry++
	try := c.lockTry
	c.mu.Unlock()
	if hook != nil {
		hook(try)
	}

	c.mu.Lock()
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			c.mu.Unlock()
		}
	}
	defer unlock()

	proj, err := c.projectSnapshot(ctx, v)
	if err != nil {
		unlock()
		noteErr := sess.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	planned, planErr := reflog.PlanBatchLogs(ctx, c.format, c.props, c.logProps, proj, batch, v, nil)
	if planErr != nil {
		unlock()
		noteErr := sess.AbortInitial(ctx)
		return reflog.BatchResult{NotificationErr: noteErr}, planErr
	}
	var held []string
	for _, tu := range planned.TxUpdates {
		if !tu.Rejected && !tu.TargetName.IsZero() {
			held = append(held, tu.TargetName.String())
		}
	}
	if res, err := sess.Prepared(ctx, planned.TxUpdates, held, nil, "fake-prepared", unlock); err != nil {
		return reflog.FromRefBatchResult(res), err
	}

	for i, u := range batch.Updates {
		if planned.Outcomes[i].Rejected {
			continue
		}
		tStr := planned.Outcomes[i].Target.String()
		switch u.New.Kind() {
		case reference.UpdateSet:
			c.refs[tStr] = reference.SnapshotEntry{Value: u.New.Value()}
		case reference.UpdateDelete:
			delete(c.refs, tStr)
			if c.logProps.Retention == reflog.RetentionDeletedOnRefDelete {
				delete(c.logs, tStr)
			}
		}
	}
	for _, lw := range planned.LogWrites {
		cur := slices.Clone(c.logs[lw.Name.String()])
		c.logs[lw.Name.String()] = append([]reflog.Entry{lw.Entry}, cur...)
	}
	unlock()

	noteErr := sess.Commit(ctx, planned.TxUpdates)
	return reflog.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}

func (c *testFakeCore) history(ctx context.Context, name reference.Name, v reference.Validator) ([]reflog.Entry, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, v); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.logs[name.String()]), nil
}

func (c *testFakeCore) hasHistory(ctx context.Context, name reference.Name, v reference.Validator) (bool, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, v); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.logs[name.String()]
	return ok, nil
}

func (c *testFakeCore) historyNames(ctx context.Context, v reference.Validator) ([]reference.Name, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	var keys []string
	for k := range c.logs {
		if reference.IncludeInScan(v, k) {
			keys = append(keys, k)
		}
	}
	c.mu.Unlock()
	slices.Sort(keys)
	var out []reference.Name
	for _, k := range keys {
		n, err := reference.NewName(k)
		if err != nil {
			continue
		}
		inc, iErr := reflog.IncludeInHistoryNames(ctx, n, v)
		if iErr != nil {
			return nil, iErr
		}
		if inc {
			out = append(out, n)
		}
	}
	return out, nil
}

func (c *testFakeCore) appendHistory(ctx context.Context, req reflog.AppendRequest, v reference.Validator) error {
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, v); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	msg, err := reflog.NormalizeAppendMessage(req.Name, req.Message)
	if err != nil {
		return err
	}
	entry := reflog.Entry{
		OldID:     req.OldID,
		NewID:     req.NewID,
		Committer: req.Committer,
		Message:   msg,
	}
	if err := reflog.ValidateEntry(c.format, req.Name, entry, c.logProps.MaxEntryBytes); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs[req.Name.String()] = append([]reflog.Entry{entry}, c.logs[req.Name.String()]...)
	return nil
}

func (c *testFakeCore) importHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry, v reference.Validator) error {
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, v); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, e := range oldestFirst {
		if err := reflog.ValidateEntry(c.format, name, e, c.logProps.MaxEntryBytes); err != nil {
			return err
		}
	}
	newestFirst := slices.Clone(oldestFirst)
	slices.Reverse(newestFirst)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs[name.String()] = newestFirst
	return nil
}

func (c *testFakeCore) deleteHistory(ctx context.Context, req reflog.DeleteRequest, v reference.Validator) (reflog.Result, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Name, req.ExpectedRef, v); err != nil {
		return reflog.Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(c.format, req.Name, req.ExpectedRef); err != nil {
		return reflog.Result{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	proj, err := c.projectSnapshot(ctx, v)
	if err != nil {
		return reflog.Result{}, err
	}
	cur, curExists := proj[req.Name.String()]
	if curExists {
		var effErr error
		cur, effErr = reference.EffectiveSnapshotEntry(ctx, req.Name.String(), cur, v)
		if effErr != nil {
			return reflog.Result{}, effErr
		}
	}
	entries, logExists := c.logs[req.Name.String()]
	makeBase := func() (*reflog.Result, error) {
		return &reflog.Result{
			Source:       req.Name,
			OldSourceRef: cur.Value,
			HadSourceRef: curExists && !cur.Broken,
			NewSourceRef: cur.Value,
			HasSourceRef: curExists && !cur.Broken,
			LogExists:    logExists,
		}, nil
	}
	if err := reflog.ValidateDeleteRequest(req, makeBase); err != nil {
		return reflog.Result{}, err
	}
	refExpErr := reference.CheckExpectation(req.Name, req.ExpectedRef, cur, curExists, c.format, nil, 0)
	if errors.Is(refExpErr, reference.ErrInvalidNewValue) || errors.Is(refExpErr, reference.ErrCorrupt) {
		return reflog.Result{}, refExpErr
	}
	base := reflog.Result{
		Source:       req.Name,
		OldSourceRef: cur.Value,
		HadSourceRef: curExists && !cur.Broken,
		NewSourceRef: cur.Value,
		HasSourceRef: curExists && !cur.Broken,
		LogExists:    logExists,
	}
	if err := reflog.CheckHistoryExpectation(req.Name, req.ExpectedHistory, logExists, entries, base); err != nil {
		return reflog.Result{}, err
	}
	if refExpErr != nil {
		return reflog.Result{}, refExpErr
	}

	res := reflog.Result{
		Source:       req.Name,
		OldSourceRef: cur.Value,
		HadSourceRef: curExists && !cur.Broken,
		NewSourceRef: cur.Value,
		HasSourceRef: curExists && !cur.Broken,
		LogExists:    logExists,
	}
	if req.RemoveAll {
		res.RemovedEntries = slices.Clone(entries)
		delete(c.logs, req.Name.String())
		res.LogExists = false
		res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "delete-log", Name: req.Name, Applied: true})
		if req.DeleteRef && curExists {
			if v != nil {
				if vErr := v.Validate(ctx, reference.ValidationRequest{
					Op:              reference.ValidateOpUpdateTarget,
					OriginalName:    req.Name,
					TargetName:      req.Name,
					New:             reference.Delete(),
					NoDeref:         true,
					SkipObjectCheck: true,
				}); vErr != nil {
					return reflog.Result{}, vErr
				}
			}
			delete(c.refs, req.Name.String())
			res.NewSourceRef = reference.Value{}
			res.HasSourceRef = false
			res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "delete-ref", Name: req.Name, Applied: true})
		}
		return res, nil
	}

	delSet := make(map[int]bool)
	if req.Predicate != nil {
		for i, e := range entries {
			if req.Predicate(i, e) {
				delSet[i] = true
			}
		}
	} else {
		for _, ord := range req.Ordinals {
			delSet[ord] = true
		}
	}
	if len(delSet) == 0 {
		return res, nil
	}
	var retained []reflog.Entry
	for i, e := range entries {
		if delSet[i] {
			res.SelectedOrdinals = append(res.SelectedOrdinals, i)
			res.SelectedEntries = append(res.SelectedEntries, e)
			res.RemovedEntries = append(res.RemovedEntries, e)
		} else {
			retained = append(retained, e)
		}
	}
	if req.Rewrite && len(retained) > 0 {
		oldestOld := entries[len(entries)-1].OldID
		retained = reflog.RewriteRetainedHistory(retained, oldestOld)
	}
	res.Rewritten = slices.Clone(retained)
	c.logs[req.Name.String()] = retained
	res.CompletedSteps = append(res.CompletedSteps, reflog.Step{Kind: "rewrite-log", Name: req.Name, Applied: true})
	if len(retained) == 0 && req.DeleteRefIfEmpty {
		delete(c.logs, req.Name.String())
		delete(c.refs, req.Name.String())
		res.LogExists = false
		res.NewSourceRef = reference.Value{}
		res.HasSourceRef = false
	} else if req.UpdateTip && len(retained) > 0 && curExists && !cur.Broken && cur.Value.IsDirect() && !retained[0].NewID.IsNull() {
		nv := reference.MustDirect(retained[0].NewID)
		c.refs[req.Name.String()] = reference.SnapshotEntry{Value: nv}
		res.NewSourceRef = nv
	}
	return res, nil
}

func (c *testFakeCore) transferHistory(ctx context.Context, req reflog.TransferRequest, v reference.Validator) (reflog.Result, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Source, v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Destination, v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Source, req.OldSource, v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Destination, req.OldDestination, v); err != nil {
		return reflog.Result{}, err
	}
	retargetSymref, hasRetarget, err := reflog.AdmitRetargetSymref(ctx, req, c.logProps, v)
	if err != nil {
		return reflog.Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return reflog.Result{}, err
	}
	if req.Source == req.Destination {
		c.mu.Lock()
		rawCur, rawExists := c.refs[req.Source.String()]
		_, hasLog := c.logs[req.Source.String()]
		c.mu.Unlock()
		return reflog.Result{}, &reflog.InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "source and destination names are equal",
			Result: &reflog.Result{
				Source:       req.Source,
				Destination:  req.Destination,
				OldSourceRef: rawCur.Value,
				HadSourceRef: rawExists && !rawCur.Broken,
				NewSourceRef: rawCur.Value,
				HasSourceRef: rawExists && !rawCur.Broken,
				OldDestRef:   rawCur.Value,
				HadDestRef:   rawExists && !rawCur.Broken,
				NewDestRef:   rawCur.Value,
				HasDestRef:   rawExists && !rawCur.Broken,
				LogExists:    hasLog,
			},
		}
	}
	if err := reference.ValidateExpectationDirectID(c.format, req.Source, req.OldSource); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(c.format, req.Destination, req.OldDestination); err != nil {
		return reflog.Result{}, err
	}
	sample := reflog.Entry{
		OldID:     reference.NullID(c.format),
		NewID:     reference.NullID(c.format),
		Committer: req.Committer,
		Message:   req.Message,
	}
	if err := reflog.ValidateEntry(c.format, req.Destination, sample, c.logProps.MaxEntryBytes); err != nil {
		return reflog.Result{}, err
	}
	if !req.Copy && hasRetarget && retargetSymref != req.Destination {
		if err := reflog.ValidateEntry(c.format, retargetSymref, sample, c.logProps.MaxEntryBytes); err != nil {
			return reflog.Result{}, err
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	proj, err := c.projectSnapshot(ctx, v)
	if err != nil {
		return reflog.Result{}, err
	}
	srcCur, srcExists := proj[req.Source.String()]
	if srcExists {
		srcCur, err = reference.EffectiveSnapshotEntry(ctx, req.Source.String(), srcCur, v)
		if err != nil {
			return reflog.Result{}, err
		}
	}
	dstCur, dstExists := proj[req.Destination.String()]
	if dstExists {
		dstCur, err = reference.EffectiveSnapshotEntry(ctx, req.Destination.String(), dstCur, v)
		if err != nil {
			return reflog.Result{}, err
		}
	}
	if !srcExists {
		return reflog.Result{}, &reference.NotExistError{Name: req.Source}
	}
	if srcCur.Broken {
		return reflog.Result{}, &reference.CorruptError{Location: req.Source.String(), Detail: srcCur.BrokenDetail}
	}
	if srcCur.Value.IsSymbolic() {
		_, dstHadLog := c.logs[req.Destination.String()]
		base := reflog.Result{
			Source:       req.Source,
			Destination:  req.Destination,
			OldSourceRef: srcCur.Value,
			HadSourceRef: true,
			NewSourceRef: srcCur.Value,
			HasSourceRef: true,
			OldDestRef:   dstCur.Value,
			HadDestRef:   dstExists && !dstCur.Broken,
			NewDestRef:   dstCur.Value,
			HasDestRef:   dstExists && !dstCur.Broken,
			LogExists:    dstHadLog,
		}
		return reflog.Result{}, &reflog.InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "cannot transfer symbolic reference",
			Result: &base,
		}
	}
	if err := reference.CheckExpectation(req.Source, req.OldSource, srcCur, true, c.format, nil, 0); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.CheckExpectation(req.Destination, req.OldDestination, dstCur, dstExists, c.format, nil, 0); err != nil {
		return reflog.Result{}, err
	}
	if v != nil {
		if vErr := v.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateTarget,
			OriginalName: req.Destination,
			TargetName:   req.Destination,
			Old:          req.OldDestination,
			New:          reference.SetValue(srcCur.Value),
			NoDeref:      true,
		}); vErr != nil {
			return reflog.Result{}, vErr
		}
	}

	tipID := srcCur.Value.TargetID()
	srcLog, srcHadLog := c.logs[req.Source.String()]
	c.refs[req.Destination.String()] = reference.SnapshotEntry{Value: srcCur.Value}
	var steps []reflog.Step
	steps = append(steps, reflog.Step{Kind: "write-dest", Name: req.Destination, Applied: true})

	dstHasLog := false
	if srcHadLog || req.RecordLog {
		inherited := slices.Clone(srcLog)
		xfer := reflog.Entry{OldID: tipID, NewID: tipID, Committer: req.Committer, Message: req.Message}
		c.logs[req.Destination.String()] = append([]reflog.Entry{xfer}, inherited...)
		dstHasLog = true
	}
	if !req.Copy {
		delete(c.refs, req.Source.String())
		delete(c.logs, req.Source.String())
		steps = append(steps, reflog.Step{Kind: "delete-source", Name: req.Source, Applied: true})
		if hasRetarget && retargetSymref != req.Destination {
			if symCur, ok := proj[retargetSymref.String()]; ok && !symCur.Broken && symCur.Value.IsSymbolic() && symCur.Value.Target() == req.Source {
				c.refs[retargetSymref.String()] = reference.SnapshotEntry{Value: reference.MustSymbolic(req.Destination)}
				steps = append(steps, reflog.Step{Kind: "retarget-symref", Name: retargetSymref, Applied: true})
				if _, symHad := c.logs[retargetSymref.String()]; symHad || req.RecordSymrefLog {
					nullID := reference.NullID(c.format)
					e1 := reflog.Entry{OldID: tipID, NewID: nullID, Committer: req.Committer, Message: req.Message}
					e2 := reflog.Entry{OldID: nullID, NewID: tipID, Committer: req.Committer, Message: req.Message}
					c.logs[retargetSymref.String()] = append([]reflog.Entry{e2, e1}, c.logs[retargetSymref.String()]...)
				}
			}
		}
	}

	res := reflog.Result{
		Source:         req.Source,
		Destination:    req.Destination,
		OldSourceRef:   srcCur.Value,
		HadSourceRef:   true,
		NewSourceRef:   srcCur.Value,
		HasSourceRef:   req.Copy,
		OldDestRef:     dstCur.Value,
		HadDestRef:     dstExists && !dstCur.Broken,
		NewDestRef:     srcCur.Value,
		HasDestRef:     true,
		LogExists:      dstHasLog,
		CompletedSteps: steps,
	}
	if !req.Copy {
		res.NewSourceRef = reference.Value{}
	}
	return res, nil
}

func (c *testFakeCore) refsForObject(ctx context.Context, id object.ID, v reference.Validator) ([]reference.Name, error) {
	if err := object.AdmitLookup(ctx, c.format, id); err != nil {
		return nil, err
	}
	c.mu.Lock()
	var keys []string
	for k, e := range c.refs {
		if e.Broken || !e.Value.IsDirect() || !reference.IncludeInScan(v, k) {
			continue
		}
		peeled, hasPeeled := e.Value.PeeledID()
		if e.Value.TargetID() == id || (hasPeeled && peeled == id) {
			keys = append(keys, k)
		}
	}
	c.mu.Unlock()
	slices.Sort(keys)
	var out []reference.Name
	for _, k := range keys {
		n, err := reference.NewName(k)
		if err != nil {
			continue
		}
		if err := reference.ValidateName(ctx, reference.ValidateOpLookup, n, v); err != nil {
			if errors.Is(err, reference.ErrInvalidName) {
				continue
			}
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// bindableStore implements ValidatorBindable, RawViewProvider, PropertyReporter,
// ReflogPropertyReporter, reflog.Store, ObjectIndexReader, ExtraRootSource, and StoreIdentityReporter.
type bindableStore struct {
	core *testFakeCore
	v    reference.Validator
}

func (s *bindableStore) Format() object.Format          { return s.core.format }
func (s *bindableStore) Validator() reference.Validator { return s.v }
func (s *bindableStore) WithValidator(v reference.Validator) reference.Store {
	return &bindableStore{core: s.core, v: v}
}
func (s *bindableStore) RawStore() reference.Store             { return &bindableStore{core: s.core} }
func (s *bindableStore) StoreIdentity() reference.StoreID      { return reference.StoreIDFrom(s.core) }
func (s *bindableStore) Properties() reference.StoreProperties { return s.core.props }
func (s *bindableStore) ReflogProperties() reflog.Properties   { return s.core.logProps }
func (s *bindableStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.core.lookup(ctx, name, s.v)
}
func (s *bindableStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.core.each(ctx, prefix, fn, s.v)
}
func (s *bindableStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return s.core.update(ctx, batch, s.v)
}
func (s *bindableStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return s.core.updateWithLog(ctx, batch, s.v)
}
func (s *bindableStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return s.core.history(ctx, name, s.v)
}
func (s *bindableStore) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return s.core.hasHistory(ctx, name, s.v)
}
func (s *bindableStore) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return s.core.historyNames(ctx, s.v)
}
func (s *bindableStore) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return s.core.appendHistory(ctx, req, s.v)
}
func (s *bindableStore) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return s.core.importHistory(ctx, name, oldestFirst, s.v)
}
func (s *bindableStore) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return s.core.deleteHistory(ctx, req, s.v)
}
func (s *bindableStore) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return s.core.transferHistory(ctx, req, s.v)
}
func (s *bindableStore) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	return s.core.refsForObject(ctx, id, s.v)
}
func (s *bindableStore) ExtraRoots(_ context.Context) ([]object.ID, error) {
	return slices.Clone(s.core.extras), nil
}

// customNonBindableStore is a caller-supplied reference.Store value (deliberately
// containing an uncomparable map field and omitting ValidatorBindable and
// StoreIdentityReporter) used to prove REQ-architecture-substitution.
type customNonBindableStore struct {
	core        *testFakeCore
	uncompField map[string]int
}

func (s customNonBindableStore) Format() object.Format                 { return s.core.format }
func (s customNonBindableStore) Properties() reference.StoreProperties { return s.core.props }
func (s customNonBindableStore) ReflogProperties() reflog.Properties   { return s.core.logProps }
func (s customNonBindableStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.core.lookup(ctx, name, nil)
}
func (s customNonBindableStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.core.each(ctx, prefix, fn, nil)
}
func (s customNonBindableStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return s.core.update(ctx, batch, nil)
}
func (s customNonBindableStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return s.core.updateWithLog(ctx, batch, nil)
}
func (s customNonBindableStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return s.core.history(ctx, name, nil)
}
func (s customNonBindableStore) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return s.core.hasHistory(ctx, name, nil)
}
func (s customNonBindableStore) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return s.core.historyNames(ctx, nil)
}
func (s customNonBindableStore) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return s.core.appendHistory(ctx, req, nil)
}
func (s customNonBindableStore) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return s.core.importHistory(ctx, name, oldestFirst, nil)
}
func (s customNonBindableStore) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return s.core.deleteHistory(ctx, req, nil)
}
func (s customNonBindableStore) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return s.core.transferHistory(ctx, req, nil)
}
func (s customNonBindableStore) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	return s.core.refsForObject(ctx, id, nil)
}

// historyReaderOnlyStore exposes only reflog.Reader (no mutation history methods)
// and omits PropertyReporter and ObjectIndexReader to test capability fidelity.
type historyReaderOnlyStore struct {
	core *testFakeCore
}

func (s *historyReaderOnlyStore) Format() object.Format { return s.core.format }
func (s *historyReaderOnlyStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.core.lookup(ctx, name, nil)
}
func (s *historyReaderOnlyStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.core.each(ctx, prefix, fn, nil)
}
func (s *historyReaderOnlyStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return s.core.update(ctx, batch, nil)
}
func (s *historyReaderOnlyStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return s.core.history(ctx, name, nil)
}
func (s *historyReaderOnlyStore) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return s.core.hasHistory(ctx, name, nil)
}
func (s *historyReaderOnlyStore) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return s.core.historyNames(ctx, nil)
}

// pointerStoreWithoutIdentity allocates a distinct pointer on WithValidator and
// RawStore without implementing StoreIdentityReporter, exercising RawStore()
// StoreRegions/StoreIdentity preservation.
type pointerStoreWithoutIdentity struct {
	core *testFakeCore
	v    reference.Validator
}

func (s *pointerStoreWithoutIdentity) Format() object.Format          { return s.core.format }
func (s *pointerStoreWithoutIdentity) Validator() reference.Validator { return s.v }
func (s *pointerStoreWithoutIdentity) WithValidator(v reference.Validator) reference.Store {
	return &pointerStoreWithoutIdentity{core: s.core, v: v}
}
func (s *pointerStoreWithoutIdentity) RawStore() reference.Store {
	return &pointerStoreWithoutIdentity{core: s.core}
}
func (s *pointerStoreWithoutIdentity) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.core.lookup(ctx, name, s.v)
}
func (s *pointerStoreWithoutIdentity) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.core.each(ctx, prefix, fn, s.v)
}
func (s *pointerStoreWithoutIdentity) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return s.core.update(ctx, batch, s.v)
}
func (s *pointerStoreWithoutIdentity) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return s.core.updateWithLog(ctx, batch, s.v)
}
func (s *pointerStoreWithoutIdentity) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return s.core.history(ctx, name, s.v)
}
func (s *pointerStoreWithoutIdentity) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return s.core.hasHistory(ctx, name, s.v)
}
func (s *pointerStoreWithoutIdentity) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return s.core.historyNames(ctx, s.v)
}
func (s *pointerStoreWithoutIdentity) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return s.core.appendHistory(ctx, req, s.v)
}
func (s *pointerStoreWithoutIdentity) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return s.core.importHistory(ctx, name, oldestFirst, s.v)
}
func (s *pointerStoreWithoutIdentity) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return s.core.deleteHistory(ctx, req, s.v)
}
func (s *pointerStoreWithoutIdentity) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return s.core.transferHistory(ctx, req, s.v)
}

// compositeMultiStore routes suffix "/priv" to priv and all other names to shared,
// implementing MultiStoreUnwrapper over two RawViewProvider child stores.
type compositeMultiStore struct {
	priv   *bindableStore
	shared *bindableStore
}

func (c *compositeMultiStore) Format() object.Format { return c.shared.Format() }
func (c *compositeMultiStore) UnwrapStores() []reference.Store {
	return []reference.Store{c.priv, c.shared}
}
func (c *compositeMultiStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if strings.HasSuffix(name.String(), "/priv") {
		return c.priv.Lookup(ctx, name)
	}
	return c.shared.Lookup(ctx, name)
}
func (c *compositeMultiStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	var all []reference.Ref
	if err := c.priv.Each(ctx, prefix, func(r reference.Ref) error {
		all = append(all, r)
		return nil
	}); err != nil {
		return err
	}
	if err := c.shared.Each(ctx, prefix, func(r reference.Ref) error {
		all = append(all, r)
		return nil
	}); err != nil {
		return err
	}
	slices.SortFunc(all, func(a, b reference.Ref) int { return strings.Compare(a.Name, b.Name) })
	for _, r := range all {
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}
func (c *compositeMultiStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return c.shared.Update(ctx, batch)
}

// stepwiseAtomicPerRefStore simulates a non-ValidatorBindable AtomicPerRef store
// that emits filesystem-rooted HeldLocks, commits subUpdates[0], and fails on
// subUpdates[1] with AlreadyExistsError{Applied: [subUpdates[0]]} or LockHeldError.
type stepwiseAtomicPerRefStore struct {
	core       *testFakeCore
	rootDir    string
	updateRuns int
	failWith   string
}

func (s *stepwiseAtomicPerRefStore) Format() object.Format { return s.core.format }
func (s *stepwiseAtomicPerRefStore) Properties() reference.StoreProperties {
	return reference.StoreProperties{AtomicScope: reference.AtomicPerRef}
}
func (s *stepwiseAtomicPerRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.core.lookup(ctx, name, nil)
}
func (s *stepwiseAtomicPerRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.core.each(ctx, prefix, fn, nil)
}
func (s *stepwiseAtomicPerRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	s.updateRuns++
	if batch.Callback != nil {
		var held []string
		for _, u := range batch.Updates {
			held = append(held, s.rootDir+"/"+u.Name.String()+".lock")
		}
		if err := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:     reference.PhasePrepared,
			HeldLocks: held,
		}); err != nil {
			return reference.BatchResult{}, &reference.HookRefusedError{Phase: reference.PhasePrepared, Cause: err}
		}
	}
	if s.failWith == "lock" {
		return reference.BatchResult{}, &reference.LockHeldError{
			Name:     batch.Updates[0].Name,
			Resource: s.rootDir + "/" + batch.Updates[0].Name.String(),
			Path:     s.rootDir + "/" + batch.Updates[0].Name.String() + ".lock",
			Update:   reference.CloneUpdatePtr(batch.Updates[0]),
			Index:    0,
		}
	}
	// Commit step 0, then fail step 1 with AlreadyExistsError carrying Applied=[step 0].
	u0 := batch.Updates[0]
	s.core.setRaw(u0.Name.String(), reference.SnapshotEntry{Value: u0.New.Value()})
	outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
	outcomes[0] = reference.UpdateOutcome{Index: 0, Update: u0, Target: u0.Name, Applied: true}
	if len(batch.Updates) > 1 {
		u1 := batch.Updates[1]
		ae := &reference.AlreadyExistsError{
			Name:    u1.Name,
			Found:   u0.New.Value(),
			Update:  reference.CloneUpdatePtr(u1),
			Index:   1,
			Applied: []reference.Update{reference.CloneUpdate(u0)},
		}
		outcomes[1] = reference.UpdateOutcome{Index: 1, Update: u1, Target: u1.Name, Err: ae}
		return reference.BatchResult{Outcomes: outcomes}, ae
	}
	return reference.BatchResult{Outcomes: outcomes}, nil
}

// tenantPolicyValidator enforces a strict tenant-space policy ("HEAD" or "refs/*"
// without ".."), optionally admitting one-level non-enumerated names like "FOO"
// and resolved NoDeref direct expectations.
type tenantPolicyValidator struct {
	allowOneLevel  bool
	compareNoDeref bool
	profile        string
}

func (v tenantPolicyValidator) ProfileName() string            { return v.profile }
func (v tenantPolicyValidator) CompareResolvedOnNoDeref() bool { return v.compareNoDeref }
func (v tenantPolicyValidator) AdmitsNonMemberOperands() bool  { return v.allowOneLevel }
func (v tenantPolicyValidator) IncludeInScan(raw string) bool {
	return raw == "HEAD" || strings.HasPrefix(raw, "refs/")
}
func (v tenantPolicyValidator) IsNonReferenceMetadata(raw string) bool { return raw == "FOO_META" }

func (v tenantPolicyValidator) checkName(raw string) error {
	if _, err := reference.NewName(raw); err != nil {
		return err
	}
	if strings.Contains(raw, "..") {
		return &reference.InvalidNameError{Name: raw, Reason: "contains .."}
	}
	if v.IncludeInScan(raw) {
		return nil
	}
	if v.allowOneLevel && !strings.Contains(raw, "/") {
		return nil
	}
	return &reference.InvalidNameError{Name: raw, Reason: "outside tenant reference domain"}
}

func (v tenantPolicyValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory:
		return v.checkName(req.OriginalName.String())
	case reference.ValidateOpStoredTarget:
		return v.checkName(req.StoredTarget)
	case reference.ValidateOpUpdateOperand:
		if err := v.checkName(req.OriginalName.String()); err != nil {
			return err
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			if err := v.checkName(req.New.Value().Target().String()); err != nil {
				return &reference.InvalidNewValueError{
					Name:   req.OriginalName,
					Value:  req.New.Value(),
					Reason: err.Error(),
				}
			}
		}
		return nil
	case reference.ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() {
			return v.checkName(req.TargetName.String())
		}
		return nil
	default:
		return nil
	}
}
