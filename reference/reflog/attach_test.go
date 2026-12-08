package reflog_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
)

func TestAttachAndReflogRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	next := reference.MustNewName("refs/heads/next")
	ident := object.Identity{Name: "Test", Email: "t@e"}
	ident.When.Seconds = 100

	base := newSimplePureStore(object.SHA1)
	backend := newStubBackend(reflog.Properties{
		Retention:      reflog.RetentionDeletedOnRefDelete,
		TrackedSymref:  head,
		RetargetSymref: head,
	})
	attached := reflog.Attach(base, backend)

	if err := reference.Apply(ctx, attached,
		reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
	); err != nil {
		t.Fatalf("reference.Apply HEAD: %v", err)
	}
	if err := reflog.Apply(ctx, attached,
		reflog.BatchUpdate{Name: main, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "init"})},
	); err != nil {
		t.Fatalf("reflog.Apply: %v", err)
	}
	ls := attached.(reflog.Store)
	if entries, err := ls.History(ctx, head); err != nil || len(entries) != 1 || entries[0].NewID != c1 {
		t.Fatalf("HEAD dual-logged History = (%+v, %v)", entries, err)
	}
	if _, err := ls.TransferHistory(ctx, reflog.TransferRequest{
		Source:      main,
		Destination: next,
		Committer:   ident,
		Message:     "renamed",
		RecordLog:   true,
	}); err != nil {
		t.Fatalf("TransferHistory: %v", err)
	}
	if entries, err := ls.History(ctx, next); err != nil || len(entries) != 2 {
		t.Fatalf("next History after TransferHistory = (%+v, %v)", entries, err)
	}
	if err := ls.AppendHistory(ctx, reflog.AppendRequest{
		Name:      next,
		OldID:     c1,
		NewID:     c2,
		Committer: ident,
		Message:   "append",
	}); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}
	entriesBefore, err := ls.History(ctx, next)
	if err != nil {
		t.Fatalf("History before DeleteHistory: %v", err)
	}
	if _, err := ls.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            next,
		Ordinals:        []int{1},
		ExpectedHistory: reflog.ExpectEntries(entriesBefore),
		Rewrite:         true,
	}); err != nil {
		t.Fatalf("DeleteHistory: %v", err)
	}
	rs := reflog.NewRootSource(attached)
	roots, err := rs.Roots(ctx)
	if err != nil || !slices.Contains(roots, c2) {
		t.Fatalf("reflog.NewRootSource.Roots = (%v, %v)", roots, err)
	}

	dstBase := newSimplePureStore(object.SHA1)
	dstAttached := reflog.Attach(dstBase, newStubBackend(reflog.Properties{
		Retention: reflog.RetentionDeletedOnRefDelete,
	}))
	if err := reflog.Migrate(ctx, attached, dstAttached, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("reflog.Migrate: %v", err)
	}
	if has, err := dstAttached.(reflog.Store).HasHistory(ctx, next); err != nil || !has {
		t.Fatalf("dstAttached HasHistory(next) = (%v, %v)", has, err)
	}

	// TransferHistory with zero Committer and RecordLog=false succeeds when no log exists.
	noLogBase := newSimplePureStore(object.SHA1)
	noLogAttached := reflog.Attach(noLogBase, newStubBackend(reflog.Properties{
		Retention: reflog.RetentionDeletedOnRefDelete,
	}))
	if err := reference.Apply(ctx, noLogAttached, reference.Update{Name: main, New: reference.SetDirect(c1)}); err != nil {
		t.Fatalf("Apply main: %v", err)
	}
	if _, err := noLogAttached.(reflog.Store).TransferHistory(ctx, reflog.TransferRequest{
		Source:      main,
		Destination: next,
		RecordLog:   false,
	}); err != nil {
		t.Fatalf("Transfer without log or Committer failed: %v", err)
	}

	// Cancelled context with invalid operand name returns ErrInvalidName before ctx.Err().
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ls.UpdateWithLog(cancelledCtx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{Name: reference.RawName("bad\nname"), New: reference.SetDirect(c1)}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("UpdateWithLog(cancelled, bad\\nname) = %v, want ErrInvalidName", err)
	}

	// Validator-broken reference in attached store can be deleted unconstrained.
	badRef := reference.MustNewName("CUSTOM_BAD")
	if err := reference.Apply(ctx, noLogBase, reference.Update{Name: badRef, New: reference.SetDirect(c1)}); err != nil {
		t.Fatalf("seed CUSTOM_BAD: %v", err)
	}
	vAttached := noLogAttached.(reference.ValidatorBindable).WithValidator(scanMetaValidator{
		scan: func(raw string) bool { return true },
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			if req.OriginalName == badRef || req.TargetName == badRef {
				return &reference.InvalidNameError{Name: badRef.String(), Reason: "policy"}
			}
			return nil
		},
	})
	if err := reference.Apply(ctx, vAttached, reference.Update{
		Name:    badRef,
		NoDeref: true,
		New:     reference.Delete(),
	}); err != nil {
		t.Fatalf("unconstrained delete of validator-broken ref on attachedStore: %v", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.StringMatching(`[a-zA-Z0-9 \t\r\n]{0,32}`).Draw(rt, "msg")
		norm, err := reflog.NormalizeAppendMessage(main, raw)
		if err != nil {
			rt.Fatalf("NormalizeAppendMessage(%q): %v", raw, err)
		}
		if strings.ContainsAny(norm, "\r\n\t") || strings.HasPrefix(norm, " ") || strings.HasSuffix(norm, " ") || strings.Contains(norm, "  ") {
			rt.Fatalf("NormalizeAppendMessage(%q) = %q not whitespace-normalized", raw, norm)
		}
	})
}

func holdAttachedWriterLock(t *testing.T, s reference.Store) (release func()) {
	t.Helper()
	prepared := make(chan struct{})
	unblock := make(chan struct{})
	done := make(chan error, 1)
	id := mustID(t, s.Format(), 'f')
	holdRef := reference.MustNewName("refs/heads/lock-holder")
	go func() {
		_, err := s.Update(context.Background(), reference.Batch{
			Updates: []reference.Update{{Name: holdRef, New: reference.SetDirect(id)}},
			Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
				if ev.Phase == reference.PhasePrepared {
					close(prepared)
					<-unblock
				}
				return nil
			}),
		})
		done <- err
	}()
	<-prepared
	return func() {
		close(unblock)
		if err := <-done; err != nil {
			t.Fatalf("lock holder Update failed: %v", err)
		}
	}
}

func TestAttachLockTimeoutModes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	main := reference.MustNewName("refs/heads/main")

	// 1. Default Attach (LockTimeout == 0) fails immediately with *LockHeldError on contention.
	zeroStore := reflog.Attach(newSimplePureStore(object.SHA1), newStubBackend(reflog.Properties{
		Retention: reflog.RetentionDeletedOnRefDelete,
	}))
	releaseZero := holdAttachedWriterLock(t, zeroStore)
	_, err := zeroStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: main, New: reference.SetDirect(c1)}},
	})
	var lockErr *reference.LockHeldError
	if !errors.Is(err, reference.ErrLockHeld) || !errors.As(err, &lockErr) {
		releaseZero()
		t.Fatalf("Attach(LockTimeout=0) contended Update = %v, want *LockHeldError", err)
	}
	negOverride := opt.Of(-time.Millisecond)
	cancelledNegCtx, cancelNeg := context.WithCancel(ctx)
	cancelNeg()
	hookCalled := false
	if _, negErr := zeroStore.Update(cancelledNegCtx, reference.Batch{
		Updates:     []reference.Update{{Name: main, New: reference.SetDirect(c1)}},
		LockTimeout: negOverride,
		Callback: reference.TransactionHookFunc(func(context.Context, reference.TransactionEvent) error {
			hookCalled = true
			return nil
		}),
	}); !errors.Is(negErr, reference.ErrStorageFailure) || hookCalled {
		releaseZero()
		t.Fatalf("negative per-call LockTimeout on cancelled ctx = %v (hookCalled=%v), want ErrStorageFailure before ctx/hook", negErr, hookCalled)
	}
	releaseZero()

	// 2. LockTimeout < 0 waits bounded only by ctx.Done(), and succeeds when lock releases.
	unboundedStore := reflog.AttachWithOptions(
		newSimplePureStore(object.SHA1),
		newStubBackend(reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete}),
		reflog.AttachOptions{LockTimeout: -1},
	)
	releaseUnbounded := holdAttachedWriterLock(t, unboundedStore)
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelErrCh := make(chan error, 1)
	go func() {
		_, uErr := unboundedStore.Update(cancelCtx, reference.Batch{
			Updates: []reference.Update{{Name: main, New: reference.SetDirect(c1)}},
		})
		cancelErrCh <- uErr
	}()
	cancel()
	if cErr := <-cancelErrCh; !errors.Is(cErr, context.Canceled) {
		releaseUnbounded()
		t.Fatalf("AttachWithOptions(LockTimeout=-1) cancelled Update = %v, want context.Canceled", cErr)
	}

	waitSuccessCh := make(chan error, 1)
	go func() {
		_, uErr := unboundedStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: main, New: reference.SetDirect(c1)}},
		})
		waitSuccessCh <- uErr
	}()
	releaseUnbounded()
	if wErr := <-waitSuccessCh; wErr != nil {
		t.Fatalf("AttachWithOptions(LockTimeout=-1) Update after release = %v", wErr)
	}

	// 3. LockTimeout > 0 times out with ErrLockHeld when contended past bound, and succeeds when released in time.
	boundedStore := reflog.AttachWithOptions(
		newSimplePureStore(object.SHA1),
		newStubBackend(reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete}),
		reflog.AttachOptions{LockTimeout: 10 * time.Millisecond},
	)
	releaseBounded := holdAttachedWriterLock(t, boundedStore)
	if _, bErr := boundedStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: main, New: reference.SetDirect(c1)}},
	}); !errors.Is(bErr, reference.ErrLockHeld) {
		releaseBounded()
		t.Fatalf("AttachWithOptions(LockTimeout=10ms) contended Update = %v, want ErrLockHeld", bErr)
	}
	releaseBounded()
}

func TestAttachRetentionAndDeleteLogNonRecreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	sym := reference.MustNewName("refs/heads/alias")
	ident := object.Identity{Name: "Test", Email: "t@e", When: object.RecordedTime{Seconds: 100}}

	// 1. RetentionNone skips log writes even when BatchUpdate.Log is non-nil.
	noneStore := reflog.Attach(newSimplePureStore(object.SHA1), newStubBackend(reflog.Properties{
		Retention: reflog.RetentionNone,
	})).(reflog.Store)
	if _, err := noneStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: main,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "create"}),
		}},
	}); err != nil {
		t.Fatalf("RetentionNone UpdateWithLog: %v", err)
	}
	if has, err := noneStore.HasHistory(ctx, main); err != nil || has {
		t.Fatalf("RetentionNone HasHistory(main) = (%v, %v), want (false, nil)", has, err)
	}

	// 2. RetentionDeletedOnRefDelete deletes target ref log and does NOT recreate it when Log != nil,
	// while still appending to surviving TrackedSymref.
	delStore := reflog.Attach(newSimplePureStore(object.SHA1), newStubBackend(reflog.Properties{
		Retention:     reflog.RetentionDeletedOnRefDelete,
		TrackedSymref: head,
	}))
	delLog := delStore.(reflog.Store)
	if err := reference.Apply(ctx, delStore, reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)}); err != nil {
		t.Fatalf("seed HEAD: %v", err)
	}
	if err := reflog.Apply(ctx, delStore, reflog.BatchUpdate{
		Name: main,
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "seed"}),
	}); err != nil {
		t.Fatalf("seed main: %v", err)
	}
	if err := reflog.Apply(ctx, delStore, reflog.BatchUpdate{
		Name: main,
		Old:  reference.ExpectID(c1),
		New:  reference.Delete(),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "delete main"}),
	}); err != nil {
		t.Fatalf("delete main with Log: %v", err)
	}
	if has, err := delLog.HasHistory(ctx, main); err != nil || has {
		t.Fatalf("RetentionDeletedOnRefDelete HasHistory(main) after delete+Log = (%v, %v), want (false, nil)", has, err)
	}
	if headHist, err := delLog.History(ctx, head); err != nil || len(headHist) != 2 || !headHist[0].NewID.IsNull() {
		t.Fatalf("HEAD History after deleting tracked branch = (%+v, %v), want 2 entries with null NewID", headHist, err)
	}

	// 3. RetentionSurvivesSymbolicDelete deletes direct ref log (without recreation) and keeps+appends symbolic ref log.
	symSurviveStore := reflog.Attach(newSimplePureStore(object.SHA1), newStubBackend(reflog.Properties{
		Retention: reflog.RetentionSurvivesSymbolicDelete,
	}))
	symSurviveLog := symSurviveStore.(reflog.Store)
	if err := reflog.Apply(ctx, symSurviveStore,
		reflog.BatchUpdate{Name: main, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "seed direct"})},
		reflog.BatchUpdate{Name: sym, NoDeref: true, New: reference.SetSymbolic(main), Log: opt.Of(reflog.Input{Committer: ident, Message: "seed sym"})},
	); err != nil {
		t.Fatalf("seed direct+sym: %v", err)
	}
	if err := reflog.Apply(ctx, symSurviveStore, reflog.BatchUpdate{
		Name:    sym,
		NoDeref: true,
		New:     reference.Delete(),
		Log:     opt.Of(reflog.Input{Committer: ident, Message: "delete sym"}),
	}); err != nil {
		t.Fatalf("delete sym: %v", err)
	}
	if symHist, err := symSurviveLog.History(ctx, sym); err != nil || len(symHist) != 2 {
		t.Fatalf("RetentionSurvivesSymbolicDelete History(sym) = (%+v, %v), want 2 entries", symHist, err)
	}
	if err := reflog.Apply(ctx, symSurviveStore, reflog.BatchUpdate{
		Name: main,
		New:  reference.Delete(),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "delete direct"}),
	}); err != nil {
		t.Fatalf("delete direct: %v", err)
	}
	if has, err := symSurviveLog.HasHistory(ctx, main); err != nil || has {
		t.Fatalf("RetentionSurvivesSymbolicDelete HasHistory(main) after direct delete+Log = (%v, %v), want (false, nil)", has, err)
	}

	// 4. RetentionSurvivesAllDeletes keeps and appends delete entry on direct ref delete.
	allSurviveStore := reflog.Attach(newSimplePureStore(object.SHA1), newStubBackend(reflog.Properties{
		Retention: reflog.RetentionSurvivesAllDeletes,
	}))
	allSurviveLog := allSurviveStore.(reflog.Store)
	if err := reflog.Apply(ctx, allSurviveStore, reflog.BatchUpdate{
		Name: main,
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "seed"}),
	}); err != nil {
		t.Fatalf("seed allSurvive: %v", err)
	}
	if err := reflog.Apply(ctx, allSurviveStore, reflog.BatchUpdate{
		Name: main,
		New:  reference.Delete(),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "delete"}),
	}); err != nil {
		t.Fatalf("delete allSurvive: %v", err)
	}
	if allHist, err := allSurviveLog.History(ctx, main); err != nil || len(allHist) != 2 || !allHist[0].NewID.IsNull() {
		t.Fatalf("RetentionSurvivesAllDeletes History(main) = (%+v, %v), want 2 entries", allHist, err)
	}
}

func TestAttachAbortNotificationErrAndPreLockValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	main := reference.MustNewName("refs/heads/main")
	ident := object.Identity{Name: "Test", Email: "t@e", When: object.RecordedTime{Seconds: 100}}

	abortNoteErr := errors.New("abort notification failed")
	abortFailHook := reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
		if ev.Phase == reference.PhaseAborted {
			return abortNoteErr
		}
		return nil
	})

	// 1. Pre-commit abort preserves BatchResult.NotificationErr on acquireLock failure, PlanBatchLogs failure, and rawBase.Update failure.
	base := newSimplePureStore(object.SHA1)
	s := reflog.Attach(base, newStubBackend(reflog.Properties{
		Retention: reflog.RetentionDeletedOnRefDelete,
	}))
	sLog := s.(reflog.Store)
	if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
		Name: main,
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "seed"}),
	}); err != nil {
		t.Fatalf("seed main: %v", err)
	}

	releaseLock := holdAttachedWriterLock(t, s)
	lockRes, lockErr := s.Update(ctx, reference.Batch{
		Updates:  []reference.Update{{Name: main, New: reference.SetDirect(c2)}},
		Callback: abortFailHook,
	})
	if !errors.Is(lockErr, reference.ErrLockHeld) || !errors.Is(lockRes.NotificationErr, abortNoteErr) {
		releaseLock()
		t.Fatalf("acquireLock abort = (%+v, %v), want ErrLockHeld + abortNoteErr", lockRes, lockErr)
	}

	// 2. While lock is still held, DeleteHistory and TransferHistory reject structurally invalid requests BEFORE acquireLock!
	delRes, delErr := sLog.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      main,
		DeleteRef: true, // invalid without RemoveAll
	})
	var invDel *reflog.InvalidHistoryOpError
	if !errors.Is(delErr, reflog.ErrInvalidHistoryOp) || !errors.As(delErr, &invDel) || invDel.Result == nil || !invDel.Result.HadSourceRef || !invDel.Result.LogExists {
		releaseLock()
		t.Fatalf("contended DeleteHistory structural check = (%+v, %v), want *InvalidHistoryOpError with Result", delRes, delErr)
	}

	trRes, trErr := sLog.TransferHistory(ctx, reflog.TransferRequest{
		Source:      main,
		Destination: main,
	})
	var invTr *reflog.InvalidHistoryOpError
	if !errors.Is(trErr, reflog.ErrInvalidHistoryOp) || !errors.As(trErr, &invTr) || invTr.Result == nil || !invTr.Result.HadSourceRef || !invTr.Result.LogExists {
		releaseLock()
		t.Fatalf("contended TransferHistory(src==dst) = (%+v, %v), want *InvalidHistoryOpError with Result", trRes, trErr)
	}
	releaseLock()

	// PlanBatchLogs failure (WrongOldValueError) preserves NotificationErr.
	planRes, planErr := sLog.UpdateWithLog(ctx, reflog.Batch{
		Updates:  []reflog.BatchUpdate{{Name: main, Old: reference.ExpectID(c2), New: reference.SetDirect(c2)}},
		Callback: abortFailHook,
	})
	if !errors.Is(planErr, reference.ErrWrongOldValue) || !errors.Is(planRes.NotificationErr, abortNoteErr) {
		t.Fatalf("PlanBatchLogs abort = (%+v, %v), want ErrWrongOldValue + abortNoteErr", planRes, planErr)
	}

	// rawBase.Update failure preserves NotificationErr.
	rawFailErr := errors.New("simulated underlying update failure")
	base.updateErr = rawFailErr
	uRes, uErr := sLog.UpdateWithLog(ctx, reflog.Batch{
		Updates:  []reflog.BatchUpdate{{Name: main, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}},
		Callback: abortFailHook,
	})
	base.updateErr = nil
	if !errors.Is(uErr, rawFailErr) || !errors.Is(uRes.NotificationErr, abortNoteErr) {
		t.Fatalf("rawBase.Update abort = (%+v, %v), want rawFailErr + abortNoteErr", uRes, uErr)
	}
}

func TestAttachNonBindableValidatorAndBackendAtomicity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	next := reference.MustNewName("refs/heads/next")
	foo := reference.MustNewName("FOO")
	ident := object.Identity{Name: "Test", Email: "t@e", When: object.RecordedTime{Seconds: 100}}

	// 1. Non-ValidatorBindable base store: WithValidator enforces v across Lookup, Each, and RefsForObject.
	raw := newSimplePureStore(object.SHA1)
	nb := &nonBindableStore{base: raw}
	if err := reference.Apply(ctx, nb,
		reference.Update{Name: main, New: reference.SetDirect(c1)},
		reference.Update{Name: foo, New: reference.SetDirect(c1)},
		reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(foo)},
	); err != nil {
		t.Fatalf("seed nonBindableStore: %v", err)
	}
	backend := newStubBackend(reflog.Properties{
		Retention:      reflog.RetentionDeletedOnRefDelete,
		TrackedSymref:  head,
		RetargetSymref: head,
	})
	v := scanMetaValidator{
		scan: func(rawName string) bool { return rawName == "HEAD" || strings.HasPrefix(rawName, "refs/") },
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			switch req.Op {
			case reference.ValidateOpLookup, reference.ValidateOpHistory, reference.ValidateOpUpdateOperand:
				n := req.OriginalName.String()
				if n != "HEAD" && !strings.HasPrefix(n, "refs/") {
					return &reference.InvalidNameError{Name: n, Reason: "denied"}
				}
			case reference.ValidateOpStoredTarget:
				if !strings.HasPrefix(req.StoredTarget, "refs/") {
					return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "bad symref"}
				}
			}
			return nil
		},
	}
	attached := reflog.Attach(nb, backend).(reference.ValidatorBindable).WithValidator(v)
	if _, err := attached.Lookup(ctx, foo); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("attached.Lookup(FOO) = %v, want ErrInvalidName", err)
	}
	if _, err := attached.Lookup(ctx, head); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("attached.Lookup(HEAD -> FOO) = %v, want ErrCorrupt", err)
	}
	var scanned []reference.Ref
	if err := attached.Each(ctx, "", func(r reference.Ref) error {
		scanned = append(scanned, r)
		return nil
	}); err != nil {
		t.Fatalf("attached.Each: %v", err)
	}
	if len(scanned) != 2 || !scanned[0].Broken || scanned[0].Name != "HEAD" || scanned[1].Name != "refs/heads/main" || scanned[1].Broken {
		t.Fatalf("attached.Each = %+v, want [Broken HEAD, valid refs/heads/main]", scanned)
	}
	oi, ok := reference.UnwrapAs[reference.ObjectIndexReader](attached)
	if !ok {
		t.Fatal("UnwrapAs[ObjectIndexReader](attached) = false")
	}
	if names, err := oi.RefsForObject(ctx, c1); err != nil || !slices.Equal(names, []reference.Name{main}) {
		t.Fatalf("RefsForObject(c1) = (%v, %v), want [refs/heads/main]", names, err)
	}

	// 2. Post-rawBase.Update context cancellation still commits SetHistory (including log deletion on ref delete).
	if err := reference.Apply(ctx, nb, reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)}); err != nil {
		t.Fatalf("reset HEAD -> main: %v", err)
	}
	postCancelCtx, postCancel := context.WithCancel(ctx)
	nb.onAfterUpdate = postCancel
	if err := reflog.Apply(postCancelCtx, attached, reflog.BatchUpdate{
		Name: main,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "advance"}),
	}); err != nil {
		t.Fatalf("UpdateWithLog with post-Update ctx cancel failed: %v", err)
	}
	ls := attached.(reflog.Store)
	if has, err := ls.HasHistory(ctx, main); err != nil || !has {
		t.Fatalf("HasHistory(main) after post-Update cancel = (%v, %v), want (true, nil)", has, err)
	}
	delCancelCtx, delCancel := context.WithCancel(ctx)
	nb.onAfterUpdate = delCancel
	if err := reflog.Apply(delCancelCtx, attached, reflog.BatchUpdate{
		Name: main,
		Old:  reference.ExpectID(c2),
		New:  reference.Delete(),
	}); err != nil {
		t.Fatalf("delete UpdateWithLog with post-Update ctx cancel failed: %v", err)
	}
	nb.onAfterUpdate = nil
	if has, err := ls.HasHistory(ctx, main); err != nil || has {
		t.Fatalf("RetentionDeletedOnRefDelete HasHistory(main) after post-Update cancel = (%v, %v), want (false, nil)", has, err)
	}

	// 3. Custom Backend.SetHistory failure in UpdateWithLog, DeleteHistory, and TransferHistory propagates error,
	// rolls back prior SetHistory + rawBase state, and emits PhaseAborted in UpdateWithLog.
	if err := reflog.Apply(ctx, attached, reflog.BatchUpdate{
		Name: main,
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "reseed"}),
	}); err != nil {
		t.Fatalf("reseed main: %v", err)
	}
	setErrSentinel := errors.New("backend SetHistory disk full")
	var sawAborted bool
	abortNoteErr := errors.New("abort hook err")
	backend.setHistoryErr = func(name reference.Name, _ bool) error {
		if name == head {
			return setErrSentinel
		}
		return nil
	}
	bRes, bErr := ls.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: main,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "will fail on HEAD log"}),
		}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhaseAborted {
				sawAborted = true
				return abortNoteErr
			}
			return nil
		}),
	})
	backend.setHistoryErr = nil
	if !errors.Is(bErr, setErrSentinel) || !sawAborted || !errors.Is(bRes.NotificationErr, abortNoteErr) {
		t.Fatalf("SetHistory failure in UpdateWithLog = (%+v, %v, aborted=%v), want setErrSentinel + PhaseAborted", bRes, bErr, sawAborted)
	}
	if val, err := attached.Lookup(ctx, main); err != nil || val.TargetID() != c1 {
		t.Fatalf("main after UpdateWithLog SetHistory rollback = (%v, %v), want %s", val, err, c1)
	}
	if hist, err := ls.History(ctx, main); err != nil || len(hist) != 1 || hist[0].NewID != c1 {
		t.Fatalf("main log after UpdateWithLog SetHistory rollback = (%+v, %v), want 1 entry (%s)", hist, err, c1)
	}

	// DeleteHistory: rawBase.Update failure leaves log intact; SetHistory failure rolls back ref deletion.
	raw.updateErr = errors.New("raw delete failed")
	if _, err := ls.DeleteHistory(ctx, reflog.DeleteRequest{Name: main, RemoveAll: true, DeleteRef: true}); err == nil {
		t.Fatal("expected DeleteHistory error when rawBase.Update fails")
	}
	raw.updateErr = nil
	if has, err := ls.HasHistory(ctx, main); err != nil || !has {
		t.Fatalf("DeleteHistory mutated log before rawBase.Update succeeded: (%v, %v)", has, err)
	}
	backend.setHistoryErr = func(reference.Name, bool) error { return setErrSentinel }
	if _, err := ls.DeleteHistory(ctx, reflog.DeleteRequest{Name: main, RemoveAll: true, DeleteRef: true}); !errors.Is(err, setErrSentinel) {
		t.Fatalf("DeleteHistory SetHistory error = %v, want setErrSentinel", err)
	}
	backend.setHistoryErr = nil
	if val, err := attached.Lookup(ctx, main); err != nil || val.TargetID() != c1 {
		t.Fatalf("main after DeleteHistory SetHistory rollback = (%v, %v), want %s", val, err, c1)
	}

	// TransferHistory: SetHistory failure on destination rolls back source log deletion and ref rename.
	backend.setHistoryErr = func(name reference.Name, _ bool) error {
		if name == next {
			return setErrSentinel
		}
		return nil
	}
	if _, err := ls.TransferHistory(ctx, reflog.TransferRequest{
		Source:      main,
		Destination: next,
		Committer:   ident,
		Message:     "rename fail",
		RecordLog:   true,
	}); !errors.Is(err, setErrSentinel) {
		t.Fatalf("TransferHistory SetHistory error = %v, want setErrSentinel", err)
	}
	backend.setHistoryErr = nil
	if val, err := attached.Lookup(ctx, main); err != nil || val.TargetID() != c1 {
		t.Fatalf("main after TransferHistory rollback = (%v, %v), want %s", val, err, c1)
	}
	if _, err := attached.Lookup(ctx, next); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("next after TransferHistory rollback = %v, want ErrNotExist", err)
	}
	if has, err := ls.HasHistory(ctx, main); err != nil || !has {
		t.Fatalf("main log after TransferHistory rollback = (%v, %v), want (true, nil)", has, err)
	}
}

type peeledNonBindableStore struct {
	*nonBindableStore
	peeled map[string]object.ID
}

func (s *peeledNonBindableStore) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.base.Each(ctx, prefix, func(r reference.Ref) error {
		if id, ok := s.peeled[r.Name]; ok && !r.Broken && r.Value.IsDirect() {
			pv, err := reference.NewDirectPeeled(r.Value.TargetID(), id)
			if err != nil {
				return err
			}
			r.Value = pv
		}
		return fn(r)
	})
}

func TestAttachConditionalPropertyReporterAndPeeledScanner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tagObj := mustID(t, object.SHA1, 'a')
	commitObj := mustID(t, object.SHA1, 'b')
	tag := reference.MustNewName("refs/tags/v1")
	foo := reference.MustNewName("FOO")

	raw := newSimplePureStore(object.SHA1)
	nb := &nonBindableStore{base: raw}
	backend := newStubBackend(reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})

	attachedNoProps := reflog.Attach(nb, backend)
	if props, ok := reference.PropertiesOf(attachedNoProps); ok {
		t.Fatalf("PropertiesOf(Attach(non-PropertyReporter)) = (%+v, true), want (_, false)", props)
	}
	if _, ok := reference.UnwrapAs[reference.PeeledScanner](attachedNoProps); ok {
		t.Fatal("UnwrapAs[PeeledScanner](Attach(non-PeeledScanner)) = true, want false")
	}

	attachedWithProps := reflog.Attach(raw, backend)
	if props, ok := reference.PropertiesOf(attachedWithProps); !ok || props.AtomicScope != raw.Properties().AtomicScope || props.ScanSnapshot != raw.Properties().ScanSnapshot {
		t.Fatalf("PropertiesOf(Attach(PropertyReporter)) = (%+v, %v), want (%+v, true)", props, ok, raw.Properties())
	}
	if _, ok := reference.UnwrapAs[*simplePureStore](attachedWithProps); ok {
		t.Fatal("UnwrapAs[*simplePureStore] bypassed reflog.Attach")
	}
	type storeWithProps interface {
		reference.Store
		reference.PropertyReporter
	}
	sp, ok := reference.UnwrapAs[storeWithProps](attachedWithProps)
	if !ok {
		t.Fatal("UnwrapAs[storeWithProps](attachedWithProps) = false, want attached wrapper")
	}
	mainRef := reference.MustNewName("refs/heads/main")
	ident := object.Identity{Name: "Tester", Email: "test@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	if err := reference.Apply(ctx, sp, reference.Update{Name: mainRef, New: reference.SetDirect(commitObj)}); err != nil {
		t.Fatalf("sp.Update(main): %v", err)
	}
	backend.logs[mainRef.String()] = []reflog.Entry{{OldID: reference.NullID(object.SHA1), NewID: commitObj, Committer: ident, Message: "seed"}}
	if err := reference.Apply(ctx, sp, reference.Update{Name: mainRef, New: reference.Delete()}); err != nil {
		t.Fatalf("sp.Delete(main): %v", err)
	}
	if hasLog, err := backend.HasHistory(ctx, mainRef); err != nil || hasLog {
		t.Fatalf("unwrapped storeWithProps bypassed Attach delete retention: hasLog=%v err=%v", hasLog, err)
	}

	pStore := &peeledNonBindableStore{
		nonBindableStore: nb,
		peeled:           map[string]object.ID{tag.String(): commitObj},
	}
	if err := reference.Apply(ctx, pStore,
		reference.Update{Name: tag, New: reference.SetDirect(tagObj)},
		reference.Update{Name: foo, New: reference.SetDirect(tagObj)},
	); err != nil {
		t.Fatalf("seed peeledNonBindableStore: %v", err)
	}

	// Passthrough PeeledScanner when no read-side validator interception is needed.
	attachedPeeled := reflog.Attach(pStore, backend)
	psRaw, ok := reference.UnwrapAs[reference.PeeledScanner](attachedPeeled)
	if !ok {
		t.Fatal("UnwrapAs[PeeledScanner](attachedPeeled) = false")
	}
	var unvalidated []reference.Ref
	if err := psRaw.EachPeeled(ctx, "refs/tags/", func(r reference.Ref) error {
		unvalidated = append(unvalidated, r)
		return nil
	}); err != nil {
		t.Fatalf("psRaw.EachPeeled: %v", err)
	}
	if len(unvalidated) != 1 {
		t.Fatalf("psRaw.EachPeeled = %+v, want 1 ref", unvalidated)
	}
	if pid, hasPeel := unvalidated[0].Value.PeeledID(); !hasPeel || pid != commitObj {
		t.Fatalf("psRaw.EachPeeled PeeledID = (%s, %v), want (%s, true)", pid, hasPeel, commitObj)
	}

	// Intercepted PeeledScanner when a Validator is bound onto non-ValidatorBindable base store.
	v := scanMetaValidator{
		scan: func(rawName string) bool { return strings.HasPrefix(rawName, "refs/") || rawName == "FOO" },
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpLookup && !strings.HasPrefix(req.OriginalName.String(), "refs/") {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "denied"}
			}
			return nil
		},
	}
	validatedAttached := attachedPeeled.(reference.ValidatorBindable).WithValidator(v)
	psVal, ok := reference.UnwrapAs[reference.PeeledScanner](validatedAttached)
	if !ok {
		t.Fatal("UnwrapAs[PeeledScanner](validatedAttached) = false")
	}
	var validated []reference.Ref
	if err := psVal.EachPeeled(ctx, "", func(r reference.Ref) error {
		validated = append(validated, r)
		return nil
	}); err != nil {
		t.Fatalf("psVal.EachPeeled: %v", err)
	}
	if len(validated) != 2 || !validated[0].Broken || validated[0].Name != "FOO" || validated[1].Name != "refs/tags/v1" {
		t.Fatalf("psVal.EachPeeled = %+v, want [Broken FOO, refs/tags/v1]", validated)
	}
	if pid, hasPeel := validated[1].Value.PeeledID(); !hasPeel || pid != commitObj {
		t.Fatalf("psVal.EachPeeled[1] PeeledID = (%s, %v), want (%s, true)", pid, hasPeel, commitObj)
	}

	// Uncomparable base Store wrapped by reflog.Attach preserves Attach's non-zero StoreID in ResolveSlotIdentity,
	// and WithValidator(ValidatorFunc(nil)) normalizes to nil.
	uncompAtt := reflog.Attach(uncomparableAttachBase{base: raw, v: []int{1}}, backend)
	attID := uncompAtt.(reference.StoreIdentityReporter).StoreIdentity()
	if !attID.IsSet() {
		t.Fatal("expected non-zero StoreIdentity on reflog.Attach(uncompBase)")
	}
	if slot := reference.ResolveSlotIdentity(uncompAtt, "refs/heads/main"); slot != (reference.SlotIdentity{Store: attID, FullName: "refs/heads/main"}) {
		t.Fatalf("ResolveSlotIdentity(Attach(uncompBase)) = %+v, want Store=%v", slot, attID)
	}
	if rawSlot := reference.ResolveSlotIdentity(reference.RawView(uncompAtt), "refs/heads/main"); rawSlot.Store != attID {
		t.Fatalf("ResolveSlotIdentity(RawView(Attach(uncompBase))) Store = %v, want %v", rawSlot.Store, attID)
	}
	var nilValFunc reference.ValidatorFunc
	clearedAtt := validatedAttached.(reference.ValidatorBindable).WithValidator(nilValFunc)
	if reference.ValidatorOf(clearedAtt) != nil {
		t.Fatal("WithValidator(ValidatorFunc(nil)) did not clear validator on attachedStore")
	}
	if clearedAtt.(reference.ValidatorBindable).WithValidator(nil) != clearedAtt {
		t.Fatal("WithValidator(nil) on already-unvalidated attachedStore must return receiver without spinning")
	}

	// ResolveWithOptions(..., AllowAllValidator()) over reflog.Attach(RawViewProvider-only validated store)
	// unbinds the underlying validator via RawViewProvider when WithValidator(nil) leaves Base validated.
	rvBacking := newSimplePureStore(object.SHA1)
	customSym := reference.MustNewName("CUSTOM_SYM")
	customLeaf := reference.MustNewName("custom/leaf")
	rvBacking.refs[customSym.String()] = reference.MustSymbolic(customLeaf)
	rvBacking.refs[customLeaf.String()] = reference.MustDirect(commitObj)
	attOverRV := reflog.Attach(rawViewOnlyValidatedStore{
		nonBindableStore: &nonBindableStore{base: rvBacking},
		v:                v,
	}, backend)
	if _, err := reference.Resolve(ctx, attOverRV, customSym); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Resolve(attOverRV, CUSTOM_SYM) = %v, want ErrInvalidName", err)
	}
	resOverride, err := reference.ResolveWithOptions(ctx, attOverRV, customSym, reference.ResolveOptions{
		Validator: reference.AllowAllValidator(),
	})
	if err != nil || resOverride.ID != commitObj || resOverride.Name != customLeaf {
		t.Fatalf("ResolveWithOptions(attOverRV, AllowAllValidator) = (%+v, %v), want (%s, %s)", resOverride, err, customLeaf, commitObj)
	}

	// ResolveWithOptions(..., AllowAllValidator()) over reflog.Attach(ValidatorBindable store with ExcludeNames)
	// preserves ExcludeNames rather than falling back to RawStore() when WithValidator(nil) is receiver-idempotent!
	exBacking := newSimplePureStore(object.SHA1)
	headRef := reference.MustNewName("HEAD")
	hiddenRef := reference.MustNewName("refs/heads/hidden")
	exBacking.refs[headRef.String()] = reference.MustSymbolic(hiddenRef)
	exBacking.refs[hiddenRef.String()] = reference.MustDirect(commitObj)
	exStore := &excludedBindableStore{
		simplePureStore: exBacking,
		excluded:        hiddenRef,
	}
	attExcluded := reflog.Attach(exStore, backend)
	resExcluded, err := reference.ResolveWithOptions(ctx, attExcluded, headRef, reference.ResolveOptions{
		Validator: reference.AllowAllValidator(),
	})
	if err != nil || !resExcluded.Unborn || resExcluded.Name != hiddenRef {
		t.Fatalf("ResolveWithOptions(attExcluded, AllowAllValidator) = (%+v, %v), want Unborn refs/heads/hidden", resExcluded, err)
	}
}

type excludedBindableStore struct {
	*simplePureStore
	excluded reference.Name
	v        reference.Validator
}

func (s *excludedBindableStore) Validator() reference.Validator { return s.v }
func (s *excludedBindableStore) RawStore() reference.Store      { return s.simplePureStore }
func (s *excludedBindableStore) WithValidator(v reference.Validator) reference.Store {
	v = reference.NormalizeValidator(v)
	if v == nil && s.v == nil {
		return s
	}
	cp := *s
	cp.v = v
	return &cp
}
func (s *excludedBindableStore) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, n, s.v); err != nil {
		return reference.Value{}, err
	}
	if n == s.excluded {
		return reference.Value{}, &reference.NotExistError{Name: n}
	}
	return s.simplePureStore.Lookup(ctx, n)
}

type rawViewOnlyValidatedStore struct {
	*nonBindableStore
	v reference.Validator
}

func (s rawViewOnlyValidatedStore) Validator() reference.Validator { return s.v }
func (s rawViewOnlyValidatedStore) RawStore() reference.Store      { return s.nonBindableStore }
func (s rawViewOnlyValidatedStore) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, n, s.v); err != nil {
		return reference.Value{}, err
	}
	return s.nonBindableStore.Lookup(ctx, n)
}

type uncomparableAttachBase struct {
	base reference.Store
	v    any
}

func (s uncomparableAttachBase) Format() object.Format { return s.base.Format() }
func (s uncomparableAttachBase) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.base.Lookup(ctx, n)
}
func (s uncomparableAttachBase) Each(ctx context.Context, p string, fn func(reference.Ref) error) error {
	return s.base.Each(ctx, p, fn)
}
func (s uncomparableAttachBase) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.base.Update(ctx, b)
}
