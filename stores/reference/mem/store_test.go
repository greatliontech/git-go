package refmem_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/mem"
)

func TestMemStoreBatchesSwapsAndErrorOrder(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	c3 := oid(t, object.SHA1, '3')

	props, ok := reference.PropertiesOf(s)
	if !ok || props.AtomicScope != reference.AtomicWholeStore || !props.ScanSnapshot {
		t.Fatalf("unexpected Properties: (%+v, %v)", props, ok)
	}

	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")

	// Install unborn HEAD -> refs/heads/main, then update through HEAD with dual reflog.
	if err := reference.Apply(ctx, s, reference.Update{
		Name:    head,
		Old:     reference.ExpectNoRef(),
		New:     reference.SetSymbolic(main),
		NoDeref: true,
	}); err != nil {
		t.Fatalf("install HEAD: %v", err)
	}

	headMsg := "commit (initial): head custom"
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(head),
		Updates: []reflog.BatchUpdate{{
			Name: head,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
			Log: opt.Of(reflog.Input{
				Committer:     testIdent(100),
				Message:       "commit (initial): branch msg",
				SymrefMessage: opt.Of(headMsg),
			}),
		}},
	}); err != nil {
		t.Fatalf("update through unborn HEAD: %v", err)
	}

	// Verify main holds c1, HEAD remains Symbolic -> refs/heads/main, and both got reflogs.
	headVal, err := s.Lookup(ctx, head)
	if err != nil || !headVal.IsSymbolic() || headVal.Target() != main {
		t.Fatalf("HEAD after deref update = (%v, %v)", headVal, err)
	}
	mainLogs, err := s.History(ctx, main)
	if err != nil || len(mainLogs) != 1 || mainLogs[0].NewID != c1 || mainLogs[0].Message != "commit (initial): branch msg" {
		t.Fatalf("main logs = (%+v, %v)", mainLogs, err)
	}
	headLogs, err := s.History(ctx, head)
	if err != nil || len(headLogs) != 1 || headLogs[0].NewID != c1 || headLogs[0].Message != headMsg {
		t.Fatalf("HEAD logs = (%+v, %v)", headLogs, err)
	}

	// Single-batch D/F swap: delete refs/heads/main and create refs/heads/main/sub!
	sub := reference.MustNewName("refs/heads/main/sub")
	if err := reference.Apply(ctx, s,
		reference.Update{Name: sub, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
		reference.Update{Name: main, Old: reference.ExpectID(c1), New: reference.Delete()},
	); err != nil {
		t.Fatalf("one-batch D/F swap failed: %v", err)
	}

	// ExpectSymbolic against Direct fails with ErrExpectedSymbolic (distinct from ErrWrongOldValue).
	err = reference.Apply(ctx, s, reference.Update{
		Name:    sub,
		Old:     reference.ExpectTarget(main),
		New:     reference.SetDirect(c3),
		NoDeref: true,
	})
	if !errors.Is(err, reference.ErrExpectedSymbolic) {
		t.Fatalf("ExpectTarget on Direct = %v, want ErrExpectedSymbolic", err)
	}

	// REQ-reference-batch-order: invalid new value beats duplicate update and wrong old value!
	sha256ID := oid(t, object.SHA256, '9')
	err = reference.Apply(ctx, s,
		reference.Update{Name: sub, Old: reference.ExpectID(c1), New: reference.SetDirect(c3)},      // wrong old value
		reference.Update{Name: sub, Old: reference.ExpectAny(), New: reference.SetDirect(sha256ID)}, // invalid new value (wrong format)
	)
	if !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("batch precedence = %v, want ErrInvalidNewValue ahead of duplicate/wrong-old", err)
	}
}

func TestPartialBatchAndCaseConflict(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, storeErr2 := refmem.New(object.SHA1, refmem.Options{CaseConflictsPossible: true})
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')

	a := reference.MustNewName("refs/heads/alpha")
	aSub := reference.MustNewName("refs/heads/alpha/child")
	upperA := reference.MustNewName("refs/heads/ALPHA")

	// Rejected update's name must NOT cause a name conflict for surviving updates (REQ-reference-batch-partial-conflict).
	res, err := s.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: a, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}, // fails: does not exist -> rejected!
			{Name: aSub, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		},
	})
	if err != nil {
		t.Fatalf("partial batch: %v", err)
	}
	if !res.Outcomes[0].Rejected || res.Outcomes[0].Kind != reference.ErrNotExist || !res.Outcomes[1].Applied {
		t.Fatalf("unexpected partial outcomes: %+v", res.Outcomes)
	}

	// Case conflict rejections: exact fold, directory-vs-file component collision (upperA vs alpha/child),
	// and directory-component collision (ALPHA/other vs alpha/child).
	if err := reference.Apply(ctx, s, reference.Update{
		Name: reference.MustNewName("refs/heads/ALPHA/child"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c2),
	}); !errors.Is(err, reference.ErrCaseConflict) {
		t.Fatalf("exact case conflict = %v, want ErrCaseConflict", err)
	}
	if err := reference.Apply(ctx, s, reference.Update{
		Name: upperA,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c2),
	}); !errors.Is(err, reference.ErrCaseConflict) {
		t.Fatalf("file-vs-dir component case conflict (ALPHA vs alpha/child) = %v, want ErrCaseConflict", err)
	}
	if err := reference.Apply(ctx, s, reference.Update{
		Name: reference.MustNewName("refs/heads/ALPHA/other"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c2),
	}); !errors.Is(err, reference.ErrCaseConflict) {
		t.Fatalf("dir-component case conflict (ALPHA/other vs alpha/child) = %v, want ErrCaseConflict", err)
	}

	// Single-pass partial conflict check: an update rejected for ErrCaseConflict must NOT
	// enter working state to misattribute ErrNameConflict to a subsequent update.
	s2, storeErr3 := refmem.New(object.SHA1, refmem.Options{CaseConflictsPossible: true})
	if storeErr3 != nil {
		t.Fatalf("refmem.New: %v", storeErr3)
	}
	if err := reference.Apply(ctx, s2, reference.Update{
		Name: reference.MustNewName("refs/heads/X"),
		New:  reference.SetDirect(c1),
	}); err != nil {
		t.Fatalf("seed X: %v", err)
	}
	pRes, err := s2.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/x"), New: reference.SetDirect(c2)},
			{Name: reference.MustNewName("refs/heads/x/sub"), New: reference.SetDirect(c2)},
		},
	})
	if err != nil {
		t.Fatalf("partial case batch: %v", err)
	}
	if pRes.Outcomes[0].Kind != reference.ErrCaseConflict || pRes.Outcomes[1].Kind != reference.ErrCaseConflict {
		t.Fatalf("partial case outcomes = %+v, want both ErrCaseConflict against refs/heads/X", pRes.Outcomes)
	}
}

func TestTransactionCallbacksAndWaitFreeReadsInPrepared(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, storeErr4 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("refmem.New: %v", storeErr4)
	}
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	main := reference.MustNewName("refs/heads/main")

	if err := reference.Apply(ctx, s, reference.Update{
		Name: main,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c1),
	}); err != nil {
		t.Fatalf("seed main: %v", err)
	}

	var phases []reference.TransactionPhase
	_, err := s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: main, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}},
		Callback: reference.TransactionHookFunc(func(cbCtx context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			if ev.Phase == reference.PhasePrepared {
				// Lookup inside prepared MUST NOT deadlock and still observes c1 before publication.
				val, lErr := s.Lookup(cbCtx, main)
				if lErr != nil || val.TargetID() != c1 {
					return fmt.Errorf("lookup in prepared = (%v, %v), want %s", val, lErr, c1)
				}
				// Re-entrant synchronous write while writer lock is held fails immediately with ErrLockHeld.
				if wErr := reference.Apply(cbCtx, s, reference.Update{
					Name: reference.MustNewName("refs/heads/other"),
					New:  reference.SetDirect(c2),
				}); !errors.Is(wErr, reference.ErrLockHeld) {
					return fmt.Errorf("re-entrant write = %v, want ErrLockHeld", wErr)
				}
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Update with callback: %v", err)
	}
	wantPhases := []reference.TransactionPhase{reference.PhasePreparing, reference.PhasePrepared, reference.PhaseCommitted}
	if len(phases) != 3 || phases[0] != wantPhases[0] || phases[1] != wantPhases[1] || phases[2] != wantPhases[2] {
		t.Fatalf("phases = %v, want %v", phases, wantPhases)
	}

	// Refusal at prepared triggers aborted once and leaves store unchanged.
	phases = nil
	refuseErr := errors.New("policy denied")
	_, err = s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: main, Old: reference.ExpectID(c2), New: reference.SetDirect(c1)}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			if ev.Phase == reference.PhasePrepared {
				return refuseErr
			}
			return nil
		}),
	})
	if !errors.Is(err, reference.ErrHookRefused) || !errors.Is(err, refuseErr) {
		t.Fatalf("refused callback err = %v, want ErrHookRefused wrapping refuseErr", err)
	}
	if len(phases) != 3 || phases[2] != reference.PhaseAborted {
		t.Fatalf("refused phases = %v, want [preparing prepared aborted]", phases)
	}
	if val, _ := s.Lookup(ctx, main); val.TargetID() != c2 {
		t.Fatalf("store mutated despite prepared refusal: %v", val)
	}
}

func TestConcurrentReadersAndWriters(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	opts := refmem.DefaultOptions()
	opts.LockTimeout = 5e9
	s, storeErr5 := refmem.New(object.SHA1, opts)
	if storeErr5 != nil {
		t.Fatalf("refmem.New: %v", storeErr5)
	}
	ids := []object.ID{
		oid(t, object.SHA1, '1'),
		oid(t, object.SHA1, '2'),
		oid(t, object.SHA1, '3'),
		oid(t, object.SHA1, '4'),
	}

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		w := w
		name := reference.MustNewName(fmt.Sprintf("refs/heads/worker-%d", w))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for step := 0; step < 25; step++ {
				id := ids[step%len(ids)]
				if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
					Name: name,
					New:  reference.SetDirect(id),
					Log:  opt.Of(reflog.Input{Committer: testIdent(int64(100 + step)), Message: "step"}),
				}); err != nil {
					t.Errorf("worker %d update: %v", w, err)
					return
				}
			}
		}()
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				var prev string
				if err := s.Each(ctx, "refs/heads/", func(ref reference.Ref) error {
					if ref.Name <= prev {
						return fmt.Errorf("out-of-order scan: %q after %q", ref.Name, prev)
					}
					prev = ref.Name
					return nil
				}); err != nil {
					t.Errorf("concurrent Each: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestOutOfDomainSymbolicTargetTreatedAsCorrupt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	opts := refmem.DefaultOptions()
	opts.Validator = mockPolicyValidator{}
	s, storeErr6 := refmem.New(object.SHA1, opts)
	if storeErr6 != nil {
		t.Fatalf("refmem.New: %v", storeErr6)
	}
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	ident := testIdent(1700000100)

	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	branchA := reference.MustNewName("refs/heads/a")
	branchB := reference.MustNewName("refs/heads/b")
	fooName := reference.RawName("foo")

	natVal := reference.ValidatorFunc(func(_ context.Context, _ reference.ValidationRequest) error {
		return nil
	})
	natStore := s.WithValidator(natVal)

	// Seed HEAD -> Symbolic("foo"), foo -> Direct(c1), refs/heads/a -> Symbolic("foo"), refs/heads/b -> Direct(c1).
	if _, err := reflog.Update(ctx, natStore, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: fooName, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: headRef, NoDeref: true, New: reference.SetSymbolic(fooName), Log: opt.Of(reflog.Input{Committer: ident, Message: "seed"})},
			{Name: branchA, NoDeref: true, New: reference.SetSymbolic(fooName)},
			{Name: branchB, NoDeref: true, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("native seed failed: %v", err)
	}

	// 1. Under default profile on s, NoDeref ExpectID/ExpectSymbolic on HEAD fails whole with ErrCorrupt
	// in both atomic and partial modes (never leaking Symbolic("foo") in WrongOldValueError).
	for _, partialMode := range []bool{false, true} {
		if _, err := s.Update(ctx, reference.Batch{
			Partial: partialMode,
			Updates: []reference.Update{
				{Name: headRef, NoDeref: true, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)},
			},
		}); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("partial=%v NoDeref ExpectID on HEAD->foo = %v, want ErrCorrupt", partialMode, err)
		}
		if _, err := s.Update(ctx, reference.Batch{
			Partial: partialMode,
			Updates: []reference.Update{
				{Name: headRef, NoDeref: true, Old: reference.ExpectTarget(mainRef), New: reference.SetDirect(c2)},
			},
		}); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("partial=%v NoDeref ExpectSymbolic on HEAD->foo = %v, want ErrCorrupt", partialMode, err)
		}
	}

	// 2. NoDeref ExpectNoRef reports AlreadyExistsError with zero Found and HasFound == false.
	pRes, pErr := s.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: headRef, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
		},
	})
	if pErr != nil || len(pRes.Outcomes) != 1 || !pRes.Outcomes[0].Rejected || pRes.Outcomes[0].HasFound || pRes.Outcomes[0].Found != (reference.Value{}) {
		t.Fatalf("partial ExpectNoRef on HEAD->foo = (%+v, %v), want HasFound=false Found=unset", pRes.Outcomes, pErr)
	}

	// 3. DeleteHistory on HEAD->foo fails with ErrCorrupt on ExpectDirect and never leaks Symbolic("foo") in HistoryResult.
	expC1 := reference.ExpectID(c1)
	if _, err := s.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:        headRef,
		RemoveAll:   true,
		ExpectedRef: expC1,
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("DeleteHistory ExpectID on HEAD->foo = %v, want ErrCorrupt", err)
	}
	_, invHistErr := s.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      headRef,
		DeleteRef: true, // invalid without RemoveAll
	})
	var invHist *reflog.InvalidHistoryOpError
	if !errors.As(invHistErr, &invHist) || invHist.Result == nil || invHist.Result.HadSourceRef || invHist.Result.OldSourceRef != (reference.Value{}) {
		t.Fatalf("DeleteHistory InvalidHistoryOpError leaked out-of-domain Value: %v (%+v)", invHistErr, invHist)
	}

	// 4. TransferHistory from refs/heads/a (Symbolic("foo")) fails with ErrCorrupt, and to refs/heads/a with OldDestination=ExpectID(c1) fails with ErrCorrupt.
	if _, err := s.TransferHistory(ctx, reflog.TransferRequest{
		Source:         branchA,
		Destination:    mainRef,
		OldSource:      reference.ExpectAny(),
		OldDestination: reference.ExpectAny(),
		Committer:      ident,
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("TransferHistory source Symbolic(foo) = %v, want ErrCorrupt", err)
	}
	if _, err := s.TransferHistory(ctx, reflog.TransferRequest{
		Source:         branchB,
		Destination:    branchA,
		Copy:           true,
		OldSource:      reference.ExpectAny(),
		OldDestination: reference.ExpectID(c1),
		Committer:      ident,
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("TransferHistory destination Symbolic(foo) with ExpectID = %v, want ErrCorrupt", err)
	}

	// 5. Overwriting HEAD->foo with NoDeref + ExpectAny + Callback + Log reports CurrentExists=false
	// and records OldID=NullID (without traversing unauthorized foo -> c1).
	var preparedCurExists bool
	var preparedCurSet bool
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: headRef, NoDeref: true, Old: reference.ExpectAny(), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: ident, Message: "fix head"})},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				preparedCurExists = ev.Updates[0].CurrentExists
				preparedCurSet = ev.Updates[0].CurrentValue != (reference.Value{})
			}
			return nil
		}),
	}); err != nil {
		t.Fatalf("ExpectAny overwrite of HEAD->foo failed: %v", err)
	}
	if preparedCurExists || preparedCurSet {
		t.Fatalf("TransactionEvent leaked out-of-domain CurrentValue: exists=%v set=%v", preparedCurExists, preparedCurSet)
	}
	logs, err := s.History(ctx, headRef)
	if err != nil || len(logs) == 0 || !logs[0].OldID.IsNull() || logs[0].NewID != c2 {
		t.Fatalf("HEAD reflog after overwriting HEAD->foo = (%+v, %v), want OldID=NullID NewID=%s", logs, err, c2)
	}
}

func TestEachAndRefsForObjectEnforceValidateOpLookup(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	badRef, err := reference.NewName("refs/bad..name")
	if err != nil {
		t.Fatalf("NewName: %v", err)
	}

	permissive := customValidatorFunc(func(_ context.Context, _ reference.ValidationRequest) error {
		return nil
	})
	seeded, storeErr7 := refmem.New(object.SHA1, refmem.Options{Validator: permissive})
	if storeErr7 != nil {
		t.Fatalf("refmem.New: %v", storeErr7)
	}
	if _, err := seeded.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headRef, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: mainRef, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: badRef, NoDeref: true, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	// Policy view (mockPolicyValidator): "refs/bad..name" is Broken in Each and omitted from RefsForObject.
	defaultView := seeded.WithValidator(mockPolicyValidator{})
	gotRefs := make(map[string]reference.Ref)
	if err := defaultView.Each(ctx, "", func(r reference.Ref) error {
		gotRefs[r.Name] = r
		return nil
	}); err != nil {
		t.Fatalf("defaultView.Each: %v", err)
	}
	if bad := gotRefs[badRef.String()]; !bad.Broken || !bad.ValidName.IsZero() || !bad.Value.IsZero() {
		t.Fatalf("defaultView.Each[%q] = %+v, want Broken=true with zero ValidName/Value", badRef, bad)
	}
	oiDefault := defaultView.(reference.ObjectIndexReader)
	namesDefault, err := oiDefault.RefsForObject(ctx, c1)
	if err != nil || !slices.Equal(namesDefault, []reference.Name{headRef, mainRef}) {
		t.Fatalf("defaultView.RefsForObject = (%v, %v), want [%v %v]", namesDefault, err, headRef, mainRef)
	}

	// Custom validator rejecting HEAD on ValidateOpLookup: HEAD is Broken in Each and omitted from RefsForObject.
	denyHeadLookup := customValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if err := (mockPolicyValidator{}).check(req.OriginalName.String()); err != nil {
			return err
		}
		if req.Op == reference.ValidateOpLookup && req.OriginalName == headRef {
			return &reference.InvalidNameError{Name: "HEAD", Reason: "HEAD lookup denied"}
		}
		return nil
	})
	restrictedView := seeded.WithValidator(denyHeadLookup)
	gotRestricted := make(map[string]reference.Ref)
	if err := restrictedView.Each(ctx, "", func(r reference.Ref) error {
		gotRestricted[r.Name] = r
		return nil
	}); err != nil {
		t.Fatalf("restrictedView.Each: %v", err)
	}
	if h := gotRestricted["HEAD"]; !h.Broken || !h.ValidName.IsZero() || !h.Value.IsZero() {
		t.Fatalf("restrictedView.Each[HEAD] = %+v, want Broken=true with zero ValidName/Value", h)
	}
	if m := gotRestricted[mainRef.String()]; m.Broken || m.ValidName != mainRef || m.Value.TargetID() != c1 {
		t.Fatalf("restrictedView.Each[main] = %+v, want valid ref", m)
	}
	oiRestricted := restrictedView.(reference.ObjectIndexReader)
	namesRestricted, err := oiRestricted.RefsForObject(ctx, c1)
	if err != nil || !slices.Equal(namesRestricted, []reference.Name{mainRef}) {
		t.Fatalf("restrictedView.RefsForObject = (%v, %v), want [%v]", namesRestricted, err, mainRef)
	}

	// Non-ErrInvalidName validator errors abort and propagate from both Each and RefsForObject.
	opErr := &reference.StorageFailureError{Path: "validator", Err: errors.New("backend unavailable")}
	failingView := seeded.WithValidator(customValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup {
			return opErr
		}
		return nil
	}))
	if err := failingView.Each(ctx, "", func(reference.Ref) error { return nil }); !errors.Is(err, opErr) {
		t.Fatalf("failingView.Each = %v, want %v", err, opErr)
	}
	oiFailing := failingView.(reference.ObjectIndexReader)
	if _, err := oiFailing.RefsForObject(ctx, c1); !errors.Is(err, opErr) {
		t.Fatalf("failingView.RefsForObject = %v, want %v", err, opErr)
	}

	// Non-member native operands ("FOO", "config") are not treated as broken references under defaultView,
	// whereas reference-membership broken entries ("refs/bad..name") accept unconstrained deletion.
	c2 := oid(t, object.SHA1, '2')
	aliasRef := reference.MustNewName("refs/heads/alias")
	fooName := reference.RawName("FOO")
	cfgName := reference.RawName("config")
	if _, err := seeded.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: fooName, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: cfgName, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: aliasRef, NoDeref: true, New: reference.SetSymbolic(headRef)},
		},
	}); err != nil {
		t.Fatalf("seed non-members and alias: %v", err)
	}
	if _, err := defaultView.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: fooName, Old: reference.ExpectAny(), New: reference.Delete()}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("defaultView delete FOO = %v, want ErrInvalidName", err)
	}
	if _, err := defaultView.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: cfgName, Old: reference.ExpectAny(), New: reference.Delete()}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("defaultView delete config = %v, want ErrInvalidName", err)
	}
	if _, err := defaultView.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: badRef, Old: reference.ExpectAny(), New: reference.Delete()}},
	}); err != nil {
		t.Fatalf("defaultView unconstrained delete of %q failed: %v", badRef, err)
	}

	// Under restrictedView denying HEAD on ValidateOpLookup and ValidateOpUpdateOperand:
	// - dereferencing alias -> HEAD fails with ErrCorrupt instead of resolving through denied HEAD;
	// - updating mainRef preserves untouched HEAD and non-member FOO/config in shared state;
	// - unconstrained delete of HEAD succeeds.
	denyHeadBoth := customValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if err := (mockPolicyValidator{}).check(req.OriginalName.String()); err != nil {
			return err
		}
		if (req.Op == reference.ValidateOpLookup || req.Op == reference.ValidateOpUpdateOperand) && req.OriginalName == headRef {
			return &reference.InvalidNameError{Name: "HEAD", Reason: "HEAD denied"}
		}
		return nil
	})
	restrictedBoth := seeded.WithValidator(denyHeadBoth)
	if _, err := restrictedBoth.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: aliasRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}},
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("deref through denied HEAD = %v, want ErrCorrupt", err)
	}
	if _, err := restrictedBoth.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}},
	}); err != nil {
		t.Fatalf("restrictedBoth.Update(main): %v", err)
	}
	if val, err := defaultView.Lookup(ctx, headRef); err != nil || val.TargetID() != c1 {
		t.Fatalf("untouched HEAD after restricted update = (%v, %v), want %s", val, err, c1)
	}
	if val, err := seeded.Lookup(ctx, fooName); err != nil || val.TargetID() != c1 {
		t.Fatalf("untouched FOO after restricted update = (%v, %v), want %s", val, err, c1)
	}
	if _, err := restrictedBoth.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: headRef, Old: reference.ExpectAny(), New: reference.Delete()}},
	}); err != nil {
		t.Fatalf("restrictedBoth unconstrained delete of HEAD failed: %v", err)
	}
}

func TestRawStoreCapabilitiesAndWireView(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')

	denyAll := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "denied"}
	})
	s, storeErr8 := refmem.New(object.SHA1, refmem.Options{Validator: denyAll})
	if storeErr8 != nil {
		t.Fatalf("refmem.New: %v", storeErr8)
	}
	raw := s.RawStore()

	if raw.Format() != object.SHA1 {
		t.Fatalf("raw.Format() = %v, want SHA1", raw.Format())
	}
	if gotVal := reference.ValidatorOf(raw); gotVal != nil {
		t.Fatalf("ValidatorOf(raw) = %v, want nil", gotVal)
	}
	propsS, okS := reference.PropertiesOf(s)
	propsRaw, okRaw := reference.PropertiesOf(raw)
	if !okS || !okRaw || propsRaw.AtomicScope != propsS.AtomicScope {
		t.Fatalf("PropertiesOf(raw) = (%+v, %v), want (%+v, %v)", propsRaw, okRaw, propsS, okS)
	}
	idS, okIDS := reference.UnwrapAs[reference.StoreIdentityReporter](s)
	idRaw, okIDRaw := reference.UnwrapAs[reference.StoreIdentityReporter](raw)
	if !okIDS || !okIDRaw || idRaw.StoreIdentity() != idS.StoreIdentity() {
		t.Fatalf("StoreIdentity(raw) = (%v, %v), want (%v, %v)", idRaw, okIDRaw, idS, okIDS)
	}

	// Wire-only Update through rawStore rejects wire-invalid operand names, symbolic expectations,
	// and symbolic targets (even in Partial mode), and preserves Tier 3 ErrUnresolvable on cyclic symrefs.
	for _, badRaw := range []string{"", "refs/heads/bad\x00name", "refs/heads/bad\nname", "refs/heads/bad\rname"} {
		badOp := reference.RawName(badRaw)
		if _, err := raw.Update(ctx, reference.Batch{
			Partial: true,
			Updates: []reference.Update{
				{Name: badOp, NoDeref: true, New: reference.SetDirect(c1)},
			},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("raw.Update(wire-invalid operand %q) = %v, want ErrInvalidName", badRaw, err)
		}
		if _, err := raw.Update(ctx, reference.Batch{
			Partial: true,
			Updates: []reference.Update{
				{
					Name:    reference.MustNewName("HEAD"),
					NoDeref: true,
					Old:     reference.ExpectTarget(badOp),
					New:     reference.SetDirect(c1),
				},
			},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("raw.Update(wire-invalid ExpectTarget %q) = %v, want ErrInvalidName", badRaw, err)
		}
		if _, err := raw.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{
					Name:    reference.MustNewName("HEAD"),
					NoDeref: true,
					New:     reference.SetSymbolic(badOp),
				},
			},
		}); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("raw.Update(wire-invalid SetSymbolic %q) = %v, want ErrInvalidNewValue", badRaw, err)
		}
	}

	// Wire-only Update through rawStore admits check-ref-format-invalid names and out-of-domain symbolic targets,
	// bypassing parent-store Validator / ExcludeValidator restrictions.
	exclParent, storeErr9 := refmem.New(object.SHA1, refmem.Options{
		Validator: reference.NewExcludeValidator(nil, func(n reference.Name) bool {
			return n.String() == "HEAD"
		}),
	})
	if storeErr9 != nil {
		t.Fatalf("refmem.New: %v", storeErr9)
	}
	headRef := reference.MustNewName("HEAD")
	if _, err := exclParent.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: headRef, NoDeref: true, New: reference.SetDirect(c1)}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("exclParent.Update(HEAD) = %v, want ErrInvalidName", err)
	}
	if _, err := exclParent.RawStore().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: headRef, NoDeref: true, New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("exclParent.RawStore().Update(HEAD) = %v, want nil", err)
	}

	symCycle, err := reference.NewName("refs/heads/cycle")
	if err != nil {
		t.Fatalf("NewName(cycle): %v", err)
	}
	if _, err := raw.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: symCycle, NoDeref: true, New: reference.SetSymbolic(symCycle)},
		},
	}); err != nil {
		t.Fatalf("raw.Update(seed cycle): %v", err)
	}
	if _, err := raw.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: symCycle, New: reference.SetDirect(c1)},
		},
	}); !errors.Is(err, reference.ErrUnresolvable) {
		t.Fatalf("raw.Update(deref cycle) = %v, want ErrUnresolvable", err)
	}
	if _, err := raw.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: symCycle, NoDeref: true, New: reference.Delete()},
		},
	}); err != nil {
		t.Fatalf("raw.Update(cleanup cycle): %v", err)
	}

	badBranch, err := reference.NewName("refs/heads/bad..branch")
	if err != nil {
		t.Fatalf("NewName: %v", err)
	}
	fooName, err := reference.NewName("FOO")
	if err != nil {
		t.Fatalf("NewName(FOO): %v", err)
	}
	if _, err := raw.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headRef, NoDeref: true, New: reference.SetSymbolic(fooName)},
			{Name: badBranch, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: fooName, NoDeref: true, New: reference.SetDirect(c2)},
		},
	}); err != nil {
		t.Fatalf("raw.Update failed: %v", err)
	}
	refmem.InjectBrokenForTest(s, "BAR_BROKEN", "broken non-member", []byte("corrupt-bar"))

	// RawStore().Lookup returns raw values without validator coercion, ErrNotExist when absent, and context.Canceled on cancelled ctx.
	if v, err := raw.Lookup(ctx, headRef); err != nil || !v.IsSymbolic() || v.Target() != fooName {
		t.Fatalf("raw.Lookup(HEAD) = (%v, %v), want Symbolic(FOO)", v, err)
	}
	if v, err := raw.Lookup(ctx, badBranch); err != nil || !v.IsDirect() || v.TargetID() != c1 {
		t.Fatalf("raw.Lookup(badBranch) = (%v, %v), want Direct(%s)", v, err, c1)
	}
	if _, err := raw.Lookup(ctx, reference.MustNewName("refs/heads/missing")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("raw.Lookup(missing) = %v, want ErrNotExist", err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := raw.Lookup(cancelCtx, headRef); !errors.Is(err, context.Canceled) {
		t.Fatalf("raw.Lookup(cancelled) = %v, want context.Canceled", err)
	}

	// RawStore().Each returns ALL raw uncoerced values unfiltered (including "FOO" and broken entries),
	// whereas an EnumerationFilter view omits non-broken "FOO".
	got := make(map[string]reference.Ref)
	if err := raw.Each(ctx, "", func(r reference.Ref) error {
		got[r.Name] = r
		return nil
	}); err != nil {
		t.Fatalf("raw.Each: %v", err)
	}
	if f := got["FOO"]; f.Broken || f.ValidName != fooName || !f.Value.IsDirect() || f.Value.TargetID() != c2 {
		t.Fatalf("raw.Each[FOO] = %+v, want unfiltered Direct(%s)", f, c2)
	}
	if err := s.WithValidator(mockPolicyValidator{allowOneLevel: true}).Each(ctx, "", func(r reference.Ref) error {
		if r.Name == "FOO" {
			t.Fatalf("EnumerationFilter view leaked non-member FOO: %+v", r)
		}
		return nil
	}); err != nil {
		t.Fatalf("EnumerationFilter Each: %v", err)
	}
	if h := got["HEAD"]; h.Broken || h.ValidName != headRef || !h.Value.IsSymbolic() || h.Value.Target() != fooName {
		t.Fatalf("raw.Each[HEAD] = %+v, want uncoerced Symbolic(FOO)", h)
	}
	if b := got[badBranch.String()]; b.Broken || b.ValidName != badBranch || !b.Value.IsDirect() || b.Value.TargetID() != c1 {
		t.Fatalf("raw.Each[%q] = %+v, want uncoerced Direct(%s) with ValidName=%q", badBranch, b, c1, badBranch)
	}
	if brk := got["BAR_BROKEN"]; !brk.Broken || string(brk.RawBytes) != "corrupt-bar" {
		t.Fatalf("raw.Each[BAR_BROKEN] = %+v, want Broken with RawBytes", brk)
	}

	var prefNames []string
	if err := raw.Each(ctx, "refs/heads/", func(r reference.Ref) error {
		prefNames = append(prefNames, r.Name)
		return nil
	}); err != nil || !slices.Equal(prefNames, []string{badBranch.String()}) {
		t.Fatalf("raw.Each(prefix) = (%v, %v), want [%s]", prefNames, err, badBranch)
	}

	midCtx, midCancel := context.WithCancel(ctx)
	defer midCancel()
	if err := raw.Each(midCtx, "", func(_ reference.Ref) error {
		midCancel()
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("raw.Each mid-scan cancel = %v, want context.Canceled", err)
	}

	// WithValidator on rawStore rebinds onto the underlying Store.
	rebound := raw.(reference.ValidatorBindable).WithValidator(denyAll)
	if _, err := rebound.Lookup(ctx, headRef); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("rebound.Lookup(HEAD) = %v, want ErrInvalidName", err)
	}
}

func TestZeroOptionCustomNamespaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, 'a')
	c2 := oid(t, object.SHA1, 'b')

	noHist, storeErr10 := refmem.New(object.SHA1, refmem.Options{})
	if storeErr10 != nil {
		t.Fatalf("refmem.New: %v", storeErr10)
	}
	if got := noHist.ReflogProperties().Retention; got != reflog.RetentionNone {
		t.Fatalf("zero Options Retention = %v, want RetentionNone", got)
	}
	if _, err := noHist.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: reference.MustNewName("MAIN"),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "skipped"}),
		}},
	}); err != nil {
		t.Fatalf("UpdateWithLog(RetentionNone): %v", err)
	}
	if hNames, err := noHist.HistoryNames(ctx); err != nil || len(hNames) != 0 {
		t.Fatalf("RetentionNone HistoryNames = (%v, %v), want empty", hNames, err)
	}

	s, storeErr11 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr11 != nil {
		t.Fatalf("refmem.New: %v", storeErr11)
	}
	mainRoot := reference.MustNewName("MAIN")
	chanStable := reference.MustNewName("channels/stable")
	chanBeta := reference.MustNewName("channels/beta")
	tenantMain := reference.MustNewName("tenants/acme/main")

	res, err := s.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: mainRoot, NoDeref: true, New: reference.SetSymbolic(chanStable), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "point MAIN"})},
			{Name: chanStable, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "init stable"})},
			{Name: tenantMain, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "init tenant"})},
		},
	})
	if err != nil || res.Profile != "" {
		t.Fatalf("zero-option Update custom namespaces = (%+v, %v), want nil error and empty Profile", res, err)
	}
	resolved, err := reference.Resolve(ctx, s, mainRoot)
	if err != nil || resolved.Name != chanStable || resolved.ID != c1 {
		t.Fatalf("Resolve(MAIN) = (%+v, %v)", resolved, err)
	}
	var scanned []string
	if err := s.Each(ctx, "", func(r reference.Ref) error {
		scanned = append(scanned, r.Name)
		return nil
	}); err != nil || !slices.Equal(scanned, []string{"MAIN", "channels/stable", "tenants/acme/main"}) {
		t.Fatalf("Each = (%v, %v)", scanned, err)
	}
	if hNames, err := s.HistoryNames(ctx); err != nil || !slices.Equal(hNames, []reference.Name{mainRoot, chanStable, tenantMain}) {
		t.Fatalf("HistoryNames = (%v, %v)", hNames, err)
	}
	if refsC1, err := s.RefsForObject(ctx, c1); err != nil || !slices.Equal(refsC1, []reference.Name{chanStable}) {
		t.Fatalf("RefsForObject(c1) = (%v, %v)", refsC1, err)
	}
	if _, err := s.TransferHistory(ctx, reflog.TransferRequest{
		Source:      chanStable,
		Destination: chanBeta,
		Committer:   testIdent(20),
	}); err != nil {
		t.Fatalf("TransferHistory(channels/stable -> channels/beta): %v", err)
	}
	dst, storeErr12 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr12 != nil {
		t.Fatalf("refmem.New: %v", storeErr12)
	}
	if err := reflog.Migrate(ctx, s, dst, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate custom namespaces: %v", err)
	}
	if gotBeta, err := dst.Lookup(ctx, chanBeta); err != nil || gotBeta.TargetID() != c1 {
		t.Fatalf("dst.Lookup(channels/beta) = (%v, %v)", gotBeta, err)
	}
}

func TestHistoryOperationsTransferMigrateAndBrokenDeletion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	src, storeErr13 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr13 != nil {
		t.Fatalf("refmem.New: %v", storeErr13)
	}
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	c3 := oid(t, object.SHA1, '3')
	tagPeeled := oid(t, object.SHA1, '4')

	head := reference.MustNewName("HEAD")
	branchA := reference.MustNewName("refs/heads/a")
	branchB := reference.MustNewName("refs/heads/b")
	tagV1 := reference.MustNewName("refs/tags/v1")

	peeledVal, _ := reference.NewDirectPeeled(c3, tagPeeled)
	if err := reflog.Apply(ctx, src,
		reflog.BatchUpdate{Name: head, New: reference.SetSymbolic(branchA), NoDeref: true, Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "init head"})},
		reflog.BatchUpdate{Name: branchA, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "c1"})},
		reflog.BatchUpdate{Name: tagV1, New: reference.SetValue(peeledVal)},
	); err != nil {
		t.Fatalf("seed src: %v", err)
	}
	if err := src.AppendHistory(ctx, reflog.AppendRequest{
		Name:      branchA,
		OldID:     c1,
		NewID:     c2,
		Committer: testIdent(20),
		Message:   "  appended\n  entry  ",
	}); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}
	if err := reflog.Apply(ctx, src, reflog.BatchUpdate{
		Name: branchA,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
		Log:  opt.Of(reflog.Input{Committer: testIdent(30), Message: "preserve  double  spaces"}),
	}); err != nil {
		t.Fatalf("update branchA c2: %v", err)
	}

	// Delete middle ordinal (ordinal 1) with Rewrite=true.
	obs, _ := src.History(ctx, branchA)
	delRes, err := src.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            branchA,
		Ordinals:        []int{1},
		ExpectedHistory: reflog.ExpectEntries(obs),
		Rewrite:         true,
	})
	if err != nil || len(delRes.Rewritten) != 2 || delRes.Rewritten[0].OldID != c1 {
		t.Fatalf("DeleteHistory ordinal 1 rewrite = (%+v, %v)", delRes, err)
	}

	// Rename refs/heads/a -> refs/heads/b with opt-in RetargetSymref retargets HEAD and appends transfer + HEAD entries.
	if _, err := src.TransferHistory(ctx, reflog.TransferRequest{
		Source:         branchA,
		Destination:    branchB,
		OldSource:      reference.ExpectID(c2),
		OldDestination: reference.ExpectNoRef(),
		Committer:      testIdent(40),
		Message:        "Branch: renamed refs/heads/a to refs/heads/b",
		RetargetSymref: opt.Of(head),
	}); err != nil {
		t.Fatalf("TransferHistory rename: %v", err)
	}
	if headVal, _ := src.Lookup(ctx, head); !headVal.IsSymbolic() || headVal.Target() != branchB {
		t.Fatalf("HEAD not retargeted to branchB: %v", headVal)
	}
	bLogs, _ := src.History(ctx, branchB)
	if len(bLogs) != 3 || bLogs[0].Message != "Branch: renamed refs/heads/a to refs/heads/b" {
		t.Fatalf("branchB logs after rename = %+v", bLogs)
	}

	// Migrate src -> dst preserves symbolic HEAD, peeled tag, and exact double-space log message!
	dst, storeErr14 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr14 != nil {
		t.Fatalf("refmem.New: %v", storeErr14)
	}
	if err := reflog.Migrate(ctx, src, src, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("self-migrate = %v, want ErrMigrationRefused", err)
	}
	if err := reflog.Migrate(ctx, src, dst, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	dstTag, err := dst.Lookup(ctx, tagV1)
	if err != nil {
		t.Fatalf("dst.Lookup tagV1: %v", err)
	}
	if peeled, ok := dstTag.PeeledID(); !ok || peeled != tagPeeled {
		t.Fatalf("migrated peeled ID = (%v, %v), want %v", peeled, ok, tagPeeled)
	}
	dstLogs, _ := dst.History(ctx, branchB)
	if len(dstLogs) != 3 || dstLogs[1].Message != "preserve  double  spaces" {
		t.Fatalf("migrated logs = %+v", dstLogs)
	}

	// Broken reference enumeration, raw view inspection (with RawBytes evidence), and unconstrained deletion (REQ-reference-name-broken).
	refmem.InjectBrokenForTest(dst, "refs/heads/bad..name", "corrupt loose bytes", []byte("garbage"))
	for _, scanStore := range []reference.Store{dst, dst.RawStore()} {
		var sawBroken bool
		if err := scanStore.Each(ctx, "refs/heads/", func(r reference.Ref) error {
			if r.Name == "refs/heads/bad..name" {
				sawBroken = true
				if !r.Broken || r.BrokenDetail != "corrupt loose bytes" || string(r.RawBytes) != "garbage" {
					t.Fatalf("broken entry = %+v", r)
				}
			}
			return nil
		}); err != nil || !sawBroken {
			t.Fatalf("Each broken entry = (saw=%v, err=%v)", sawBroken, err)
		}
	}
	if _, err := dst.RawStore().Lookup(ctx, reference.RawName("refs/heads/bad..name")); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("RawStore().Lookup broken = %v, want ErrCorrupt", err)
	}
	if err := reference.Apply(ctx, dst, reference.Update{
		Name: reference.RawName("refs/heads/bad..name"),
		Old:  reference.ExpectAny(),
		New:  reference.Delete(),
	}); err != nil {
		t.Fatalf("delete broken reference failed: %v", err)
	}

	// Migrate skips object checks on destination validator (REQ-reference-migrate-copy),
	// detects identical underlying stores through WithValidator views (REQ-reference-migrate-refused),
	// and fails upfront with ErrCapabilityUnavailable when HistoryReader/LogImporter is absent
	// unless DropHistory is set (REQ-architecture-provider-missing, REQ-architecture-provider-preflight).
	permissiveVal := reference.ValidatorFunc(func(_ context.Context, _ reference.ValidationRequest) error {
		return nil
	})
	dstRawObjCheck, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dstWithObjCheck := dstRawObjCheck.WithValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if (req.Op == reference.ValidateOpUpdateOperand || req.Op == reference.ValidateOpUpdateTarget) &&
			!req.SkipObjectCheck && req.New.Kind() == reference.UpdateSet && req.New.Value().IsDirect() {
			return &reference.InvalidNewValueError{
				Name:   req.TargetName,
				Value:  req.New.Value(),
				Reason: "missing object",
			}
		}
		return nil
	}))
	if err := reflog.Migrate(ctx, src, dstWithObjCheck, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate with SkipObjectCheck on object-checking destination failed: %v", err)
	}
	if err := reflog.Migrate(ctx, dst, dst.WithValidator(permissiveVal), reflog.MigrateOptions{}); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate onto WithValidator view of same store = %v, want ErrMigrationRefused", err)
	}
	rawNoHistDst, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	noHistDst := &noHistoryStore{Store: rawNoHistDst}
	if err := reflog.Migrate(ctx, src, noHistDst, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("Migrate into store without LogImporter = %v, want ErrCapabilityUnavailable", err)
	}
	if _, lErr := noHistDst.Lookup(ctx, branchB); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("failed Migrate mutated destination store before capability preflight: %v", lErr)
	}
	noHistSrc := &noHistoryStore{Store: src}
	plainDst, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := reflog.Migrate(ctx, noHistSrc, plainDst, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("Migrate from store without HistoryReader = %v, want ErrCapabilityUnavailable", err)
	}
	if err := reflog.Migrate(ctx, noHistSrc, noHistDst, reflog.MigrateOptions{DropHistory: true}); err != nil {
		t.Fatalf("Migrate with DropHistory on minimal stores failed: %v", err)
	}

	// Native scratch operand "FOO" with a log must NOT leak into HistoryNames, RefsForObject,
	// or break NewRootSource under an EnumerationFilter policy view, while RawStore().Each
	// returns all raw entries unfiltered and Lookup/Resolve on natView inherit its bound validator.
	natView := dst.WithValidator(mockPolicyValidator{allowOneLevel: true})
	policyDst := dst.WithValidator(mockPolicyValidator{allowOneLevel: false})
	fooRef, _ := reference.NewName("FOO")
	if err := reflog.Apply(ctx, natView, reflog.BatchUpdate{
		Name: fooRef,
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: testIdent(50), Message: "scratch"}),
	}); err != nil {
		t.Fatalf("write native FOO: %v", err)
	}
	if val, err := natView.Lookup(ctx, fooRef); err != nil || val.TargetID() != c1 {
		t.Fatalf("natView.Lookup(FOO) = (%v, %v), want %s", val, err, c1)
	}
	if _, err := policyDst.Lookup(ctx, fooRef); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("policyDst.Lookup(FOO) = %v, want ErrInvalidName", err)
	}
	if res, err := reference.Resolve(ctx, natView, fooRef); err != nil || res.ID != c1 {
		t.Fatalf("Resolve(natView, FOO) = (%+v, %v), want %s", res, err, c1)
	}
	sawRawFOO := false
	if err := policyDst.(reference.RawViewProvider).RawStore().Each(ctx, "", func(r reference.Ref) error {
		if r.Name == "FOO" {
			sawRawFOO = true
		}
		return nil
	}); err != nil || !sawRawFOO {
		t.Fatalf("RawStore().Each after native FOO write = (saw=%v, err=%v), want unfiltered FOO", sawRawFOO, err)
	}
	cancelledVerifyCtx, cancelVerify := context.WithCancel(ctx)
	cancelVerify()
	if err := dst.RawStore().Each(cancelledVerifyCtx, "", func(reference.Ref) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("RawStore().Each on cancelled ctx = %v, want context.Canceled", err)
	}
	if _, err := reflog.NewRootSource(policyDst).Roots(ctx); err != nil {
		t.Fatalf("NewRootSource failed after native FOO write: %v", err)
	}
	if refsForC1, err := policyDst.(reference.ObjectIndexReader).RefsForObject(ctx, c1); err != nil {
		t.Fatalf("RefsForObject: %v", err)
	} else {
		for _, r := range refsForC1 {
			if r.String() == "FOO" {
				t.Fatalf("RefsForObject leaked non-reference FOO: %v", refsForC1)
			}
		}
	}
	if _, err := dst.RefsForObject(cancelledVerifyCtx, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("RefsForObject(unset) = %v, want ErrInvalidLookupArgument", err)
	}
	nullSHA1, _ := object.SHA1.NullID()
	if _, err := dst.RefsForObject(cancelledVerifyCtx, nullSHA1); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("RefsForObject(null) = %v, want ErrInvalidLookupArgument", err)
	}
	sha256ID := oid(t, object.SHA256, 'a')
	if _, err := dst.RefsForObject(cancelledVerifyCtx, sha256ID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("RefsForObject(sha256 on sha1) = %v, want ErrFormatMismatch", err)
	}

	// Partial batch callback Rejected flag, FormatHookLines filtering, and PhaseAborted NotificationErr retention.
	var prepLines, preparedLines, committedLines string
	partRes, partErr := dst.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: branchB, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
			{Name: reference.MustNewName("refs/tags/part-ok"), New: reference.SetDirect(c2)},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			lines := string(reference.FormatHookLines(object.SHA1, ev.Phase, ev.Updates))
			switch ev.Phase {
			case reference.PhasePreparing:
				prepLines = lines
			case reference.PhasePrepared:
				if !ev.Updates[0].Rejected || ev.Updates[1].Rejected {
					t.Errorf("PhasePrepared Rejected flags = (%v, %v), want (true, false)", ev.Updates[0].Rejected, ev.Updates[1].Rejected)
				}
				preparedLines = lines
			case reference.PhaseCommitted:
				committedLines = lines
			}
			return nil
		}),
	})
	if partErr != nil || !partRes.Outcomes[0].Rejected || !partRes.Outcomes[1].Applied {
		t.Fatalf("partial batch with callback = (%+v, %v)", partRes, partErr)
	}
	if !strings.Contains(prepLines, branchB.String()) || strings.Contains(preparedLines, branchB.String()) || strings.Contains(committedLines, branchB.String()) {
		t.Fatalf("FormatHookLines failed to omit rejected update after preparing: prep=%q prepared=%q committed=%q", prepLines, preparedLines, committedLines)
	}

	abortNotifySentinel := errors.New("abort notify failed")
	abortRes, abortErr := dst.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: branchB, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhaseAborted {
				return abortNotifySentinel
			}
			return nil
		}),
	})
	if !errors.Is(abortErr, reference.ErrAlreadyExists) || !errors.Is(abortRes.NotificationErr, abortNotifySentinel) {
		t.Fatalf("non-hook abort NotificationErr = (%+v, %v), want ErrAlreadyExists + abortNotifySentinel", abortRes, abortErr)
	}

	// DeleteHistory & TransferHistory precedence: invalid symbolic expectation before cancellation,
	// out-of-range ordinal before HistorySelectionChanged, and non-nil Result on history errors.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badWireExp := reference.ExpectTarget(reference.RawName("refs/heads/bad\nname"))
	if _, err := dst.DeleteHistory(cancelledCtx, reflog.DeleteRequest{
		Name:        branchB,
		RemoveAll:   true,
		ExpectedRef: badWireExp,
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("DeleteHistory wire-invalid ExpectSymbolic on cancelled ctx = %v, want ErrInvalidName", err)
	}
	badPolicyExp := reference.ExpectTarget(reference.RawName("refs/heads/bad..name"))
	if _, err := policyDst.(reflog.Store).DeleteHistory(cancelledCtx, reflog.DeleteRequest{
		Name:        branchB,
		RemoveAll:   true,
		ExpectedRef: badPolicyExp,
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("DeleteHistory policy-invalid ExpectSymbolic on cancelled ctx = %v, want ErrInvalidName", err)
	}
	var invHistErr *reflog.InvalidHistoryOpError
	if _, err := dst.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            branchB,
		Ordinals:        []int{99},
		ExpectedHistory: reflog.ExpectEntries(dstLogs[:1]),
	}); !errors.As(err, &invHistErr) || invHistErr.Result == nil {
		t.Fatalf("DeleteHistory out-of-range ordinal = %v, want InvalidHistoryOpError with non-nil Result", err)
	}
	var selChangedErr *reflog.HistorySelectionChangedError
	if _, err := dst.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            branchB,
		Ordinals:        []int{0},
		ExpectedHistory: reflog.ExpectEntries(dstLogs[:1]),
	}); !errors.As(err, &selChangedErr) || selChangedErr.Result == nil {
		t.Fatalf("DeleteHistory mismatched history = %v, want HistorySelectionChangedError with non-nil Result", err)
	}
	if _, err := dst.TransferHistory(ctx, reflog.TransferRequest{
		Source:      branchB,
		Destination: branchB,
		Committer:   testIdent(99),
	}); !errors.As(err, &invHistErr) || invHistErr.Result == nil || invHistErr.Result.Source != branchB {
		t.Fatalf("TransferHistory equal names = %v, want InvalidHistoryOpError with non-nil Result", err)
	}

	// Verify-only UpdateUnchanged validates LogInput (Tier 2) without writing reflogs (REQ-reference-batch-check-only).
	beforeVerifyLogs, err := dst.History(ctx, branchB)
	if err != nil {
		t.Fatalf("History(branchB): %v", err)
	}
	if err := reflog.Apply(ctx, dst, reflog.BatchUpdate{
		Name: branchB,
		Old:  reference.ExpectID(c2),
		New:  reference.Unchanged(),
		Log:  opt.Of(reflog.Input{Committer: testIdent(101), Message: "bad\nline"}),
	}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("UpdateUnchanged invalid log = %v, want ErrInvalidHistoryEntry", err)
	}
	if err := reflog.Apply(ctx, dst, reflog.BatchUpdate{
		Name: branchB,
		Old:  reference.ExpectID(c2),
		New:  reference.Unchanged(),
		Log:  opt.Of(reflog.Input{Committer: testIdent(102), Message: "verify-only"}),
	}); err != nil {
		t.Fatalf("UpdateUnchanged valid log failed: %v", err)
	}
	afterVerifyLogs, err := dst.History(ctx, branchB)
	if err != nil || len(afterVerifyLogs) != len(beforeVerifyLogs) {
		t.Fatalf("UpdateUnchanged mutated reflog: before=%d after=%d err=%v", len(beforeVerifyLogs), len(afterVerifyLogs), err)
	}

	// WithValidator binds a permissive validator directly, RawStore() preserves the raw out-of-domain
	// symbolic target without coercion, and PlanBatch allows unconstrained delete under default view.
	natUpd := dst.WithValidator(permissiveVal)
	symBroken := reference.MustNewName("refs/heads/sym-broken")
	if err := reference.Apply(ctx, natUpd, reference.Update{
		Name:    symBroken,
		NoDeref: true,
		New:     reference.SetSymbolic(fooRef),
	}); err != nil {
		t.Fatalf("WithValidator symbolic write failed: %v", err)
	}
	if rawVal, err := dst.RawStore().Lookup(ctx, symBroken); err != nil || !rawVal.IsSymbolic() || rawVal.Target() != fooRef {
		t.Fatalf("RawStore().Lookup(sym-broken) = (%v, %v), want Symbolic(FOO)", rawVal, err)
	}
	if err := reference.Apply(ctx, policyDst, reference.Update{
		Name: symBroken,
		Old:  reference.ExpectAny(),
		New:  reference.Delete(),
	}); err != nil {
		t.Fatalf("unconstrained delete of out-of-domain symbolic target failed: %v", err)
	}
}

func TestHasHistoryExpireHistoryAndHeadBranchDualLog(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, storeErr15 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr15 != nil {
		t.Fatalf("refmem.New: %v", storeErr15)
	}
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	c3 := oid(t, object.SHA1, '3')
	headRef := reference.MustNewName("HEAD")
	aliasRef := reference.MustNewName("refs/heads/alias")
	mainRef := reference.MustNewName("refs/heads/main")
	unbornRef := reference.MustNewName("refs/heads/unborn")

	// HasHistory: invalid name ahead of cancelled ctx, cancelled ctx, absent, empty imported log, present, deleted.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.HasHistory(cancelledCtx, reference.RawName("bad\nname")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("HasHistory invalid name with cancelled ctx = %v, want ErrInvalidName", err)
	}
	if _, err := s.HasHistory(cancelledCtx, mainRef); !errors.Is(err, context.Canceled) {
		t.Fatalf("HasHistory cancelled ctx = %v, want context.Canceled", err)
	}
	if has, err := s.HasHistory(ctx, mainRef); err != nil || has {
		t.Fatalf("HasHistory absent = (%v, %v), want (false, nil)", has, err)
	}
	if err := s.ImportHistory(ctx, unbornRef, nil); err != nil {
		t.Fatalf("ImportHistory empty: %v", err)
	}
	if has, err := s.HasHistory(ctx, unbornRef); err != nil || !has {
		t.Fatalf("HasHistory empty imported = (%v, %v), want (true, nil)", has, err)
	}

	// HEAD -> alias -> unbornRef: updating unbornRef directly with opt-in TrackedSymref writes dual reflog to HEAD with custom SymrefMessage!
	headCustom := "head custom dual message"
	if _, err := s.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headRef, NoDeref: true, New: reference.SetSymbolic(aliasRef)},
			{Name: aliasRef, NoDeref: true, New: reference.SetSymbolic(unbornRef)},
		},
	}); err != nil {
		t.Fatalf("setup symbolic chain: %v", err)
	}
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headRef),
		Updates: []reflog.BatchUpdate{
			{
				Name: unbornRef,
				New:  reference.SetDirect(c1),
				Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "branch msg", SymrefMessage: opt.Of(headCustom)}),
			},
		},
	}); err != nil {
		t.Fatalf("direct branch update with HEAD chain failed: %v", err)
	}
	bLogs, err := s.History(ctx, unbornRef)
	if err != nil || len(bLogs) != 1 || bLogs[0].Message != "branch msg" || !bLogs[0].OldID.IsNull() || bLogs[0].NewID != c1 {
		t.Fatalf("branch reflog = (%+v, %v)", bLogs, err)
	}
	hLogs, err := s.History(ctx, headRef)
	if err != nil || len(hLogs) != 1 || hLogs[0].Message != headCustom || !hLogs[0].OldID.IsNull() || hLogs[0].NewID != c1 {
		t.Fatalf("HEAD dual reflog = (%+v, %v)", hLogs, err)
	}

	// Hop-limited HEAD chain (MaxSymrefDepth=1 on 2-hop HEAD->alias->unbornRef) skips HEAD dual log cleanly.
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref:  opt.Of(headRef),
		MaxSymrefDepth: 1,
		Updates: []reflog.BatchUpdate{
			{
				Name: unbornRef,
				Old:  reference.ExpectID(c1),
				New:  reference.SetDirect(c2),
				Log:  opt.Of(reflog.Input{Committer: testIdent(200), Message: "second"}),
			},
		},
	}); err != nil {
		t.Fatalf("hop-limited update failed: %v", err)
	}
	if hLogs2, err := s.History(ctx, headRef); err != nil || len(hLogs2) != 1 {
		t.Fatalf("hop-limited HEAD log count = %d (err=%v), want 1", len(hLogs2), err)
	}

	// ExpireHistory: strictly < cutoff is expired; == cutoff and > cutoff are retained, with Rewrite + UpdateTip.
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: unbornRef,
				Old:  reference.ExpectID(c2),
				New:  reference.SetDirect(c3),
				Log:  opt.Of(reflog.Input{Committer: testIdent(300), Message: "third"}),
			},
		},
	}); err != nil {
		t.Fatalf("third update failed: %v", err)
	}
	expRes, err := reflog.Expire(ctx, s, unbornRef, 200, true, false, false)
	if err != nil || len(expRes.RemovedEntries) != 1 || len(expRes.Rewritten) != 2 {
		t.Fatalf("ExpireHistory(cutoff=200) = (%+v, %v), want 1 removed and 2 retained", expRes, err)
	}
	// Relinked oldest retained entry now starts at NullID.
	afterLogs, err := s.History(ctx, unbornRef)
	if err != nil || len(afterLogs) != 2 || !afterLogs[1].OldID.IsNull() || afterLogs[0].OldID != c2 {
		t.Fatalf("ExpireHistory relinked logs = (%+v, %v)", afterLogs, err)
	}
}

func TestHistoryNamesValidatorConsistency(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c1 := oid(t, object.SHA1, 'a')
	c2 := oid(t, object.SHA1, 'b')
	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")

	t.Run("InvalidNameAppendedUnderPermissiveValidatorSkippedUnderDefaultView", func(t *testing.T) {
		t.Parallel()

		permissive := customValidatorFunc(func(_ context.Context, _ reference.ValidationRequest) error {
			return nil
		})
		permOpts := refmem.DefaultOptions()
		permOpts.Validator = permissive
		srcPerm, storeErr16 := refmem.New(object.SHA1, permOpts)
		if storeErr16 != nil {
			t.Fatalf("refmem.New: %v", storeErr16)
		}
		badRef, err := reference.NewName("refs/bad..name")
		if err != nil {
			t.Fatalf("NewName: %v", err)
		}
		if err := srcPerm.AppendHistory(ctx, reflog.AppendRequest{
			Name:      badRef,
			NewID:     c1,
			Committer: testIdent(10),
			Message:   "permissive bad name",
		}); err != nil {
			t.Fatalf("AppendHistory(badRef): %v", err)
		}
		if err := srcPerm.AppendHistory(ctx, reflog.AppendRequest{
			Name:      mainRef,
			NewID:     c2,
			Committer: testIdent(20),
			Message:   "valid branch",
		}); err != nil {
			t.Fatalf("AppendHistory(mainRef): %v", err)
		}

		defaultView := srcPerm.WithValidator(mockPolicyValidator{})
		hs := defaultView.(reflog.Store)
		names, err := hs.HistoryNames(ctx)
		if err != nil {
			t.Fatalf("HistoryNames: %v", err)
		}
		if !slices.Equal(names, []reference.Name{mainRef}) {
			t.Fatalf("HistoryNames = %v, want [%v]", names, mainRef)
		}

		roots, err := reflog.NewRootSource(defaultView).Roots(ctx)
		if err != nil {
			t.Fatalf("Roots failed: %v", err)
		}
		if !slices.Equal(roots, []object.ID{c2}) {
			t.Fatalf("Roots = %v, want [%v]", roots, c2)
		}

		dst, storeErr17 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr17 != nil {
			t.Fatalf("refmem.New: %v", storeErr17)
		}
		if err := reflog.Migrate(ctx, defaultView, dst, reflog.MigrateOptions{}); err != nil {
			t.Fatalf("Migrate failed: %v", err)
		}
		dstNames, err := dst.HistoryNames(ctx)
		if err != nil || !slices.Equal(dstNames, []reference.Name{mainRef}) {
			t.Fatalf("dst.HistoryNames = (%v, %v), want ([%v], nil)", dstNames, err, mainRef)
		}
	})

	t.Run("ValidatorRejectingHEADOnHistorySkippedConsistently", func(t *testing.T) {
		t.Parallel()

		base, storeErr18 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr18 != nil {
			t.Fatalf("refmem.New: %v", storeErr18)
		}
		if err := base.AppendHistory(ctx, reflog.AppendRequest{
			Name:      headRef,
			NewID:     c1,
			Committer: testIdent(10),
			Message:   "head log",
		}); err != nil {
			t.Fatalf("AppendHistory(HEAD): %v", err)
		}
		if err := base.AppendHistory(ctx, reflog.AppendRequest{
			Name:      mainRef,
			NewID:     c2,
			Committer: testIdent(20),
			Message:   "main log",
		}); err != nil {
			t.Fatalf("AppendHistory(main): %v", err)
		}

		noHeadHistory := customValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpHistory && req.OriginalName == headRef {
				return &reference.InvalidNameError{Name: "HEAD", Reason: "HEAD history rejected"}
			}
			if err := (mockPolicyValidator{}).check(req.OriginalName.String()); err != nil {
				return err
			}
			return nil
		})
		restricted := base.WithValidator(noHeadHistory)
		hs := restricted.(reflog.Store)

		names, err := hs.HistoryNames(ctx)
		if err != nil {
			t.Fatalf("HistoryNames: %v", err)
		}
		if !slices.Equal(names, []reference.Name{mainRef}) {
			t.Fatalf("HistoryNames = %v, want [%v]", names, mainRef)
		}
		if _, err := hs.History(ctx, headRef); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("History(HEAD) = %v, want ErrInvalidName", err)
		}

		roots, err := reflog.NewRootSource(restricted).Roots(ctx)
		if err != nil {
			t.Fatalf("Roots failed: %v", err)
		}
		if !slices.Equal(roots, []object.ID{c2}) {
			t.Fatalf("Roots = %v, want [%v]", roots, c2)
		}

		dst, storeErr19 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr19 != nil {
			t.Fatalf("refmem.New: %v", storeErr19)
		}
		if err := reflog.Migrate(ctx, restricted, dst, reflog.MigrateOptions{}); err != nil {
			t.Fatalf("Migrate failed: %v", err)
		}
		dstNames, err := dst.HistoryNames(ctx)
		if err != nil || !slices.Equal(dstNames, []reference.Name{mainRef}) {
			t.Fatalf("dst.HistoryNames = (%v, %v), want ([%v], nil)", dstNames, err, mainRef)
		}
	})
}

func TestTransferHistoryDestinationUpdateTargetValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	srcRef := reference.MustNewName("refs/heads/src")
	dstRef := reference.MustNewName("refs/heads/protected")

	var gotTargetReq *reference.ValidationRequest
	v := customValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if err := (mockPolicyValidator{}).check(req.OriginalName.String()); err != nil {
			return err
		}
		if req.Op == reference.ValidateOpUpdateTarget && req.TargetName == dstRef {
			cp := req
			gotTargetReq = &cp
			return &reference.InvalidNewValueError{
				Name:   req.TargetName,
				Value:  req.New.Value(),
				Reason: "protected destination branch",
			}
		}
		return nil
	})

	sOpts := refmem.DefaultOptions()
	sOpts.Validator = v
	s, storeErr20 := refmem.New(object.SHA1, sOpts)
	if storeErr20 != nil {
		t.Fatalf("refmem.New: %v", storeErr20)
	}
	if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
		Name: srcRef,
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "init src"}),
	}); err != nil {
		t.Fatalf("seed srcRef: %v", err)
	}

	_, err := s.TransferHistory(ctx, reflog.TransferRequest{
		Source:         srcRef,
		Destination:    dstRef,
		OldSource:      reference.ExpectID(c1),
		OldDestination: reference.ExpectNoRef(),
		Committer:      testIdent(200),
	})
	if !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("TransferHistory error = %v, want ErrInvalidNewValue", err)
	}
	if gotTargetReq == nil {
		t.Fatalf("expected ValidateOpUpdateTarget request for destination")
	}
	if gotTargetReq.OriginalName != dstRef || gotTargetReq.TargetName != dstRef || !gotTargetReq.NoDeref ||
		gotTargetReq.Old != reference.ExpectNoRef() || gotTargetReq.New != reference.SetDirect(c1) {
		t.Fatalf("unexpected ValidateOpUpdateTarget request: %+v", *gotTargetReq)
	}
	if val, err := s.Lookup(ctx, srcRef); err != nil || val.TargetID() != c1 {
		t.Fatalf("source ref after rejected transfer = (%v, %v), want %v", val, err, c1)
	}
	if _, err := s.Lookup(ctx, dstRef); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("destination ref after rejected transfer = %v, want ErrNotExist", err)
	}
	if has, err := s.HasHistory(ctx, dstRef); err != nil || has {
		t.Fatalf("destination history after rejected transfer = (%v, %v), want (false, nil)", has, err)
	}
}

func TestHistoryOpsEnforceValidateOpLookupAndPreserveMemberVisibility(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	secretRef := reference.MustNewName("refs/heads/secret")
	dstRef := reference.MustNewName("refs/heads/dst")
	headRef := reference.MustNewName("HEAD")

	s, storeErr21 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr21 != nil {
		t.Fatalf("refmem.New: %v", storeErr21)
	}
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: secretRef,
				New:  reference.SetDirect(c1),
				Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "first"}),
			},
			{
				Name:    headRef,
				NoDeref: true,
				New:     reference.SetSymbolic(secretRef),
			},
		},
	}); err != nil {
		t.Fatalf("seed s: %v", err)
	}
	if err := s.AppendHistory(ctx, reflog.AppendRequest{
		Name:      secretRef,
		OldID:     c1,
		NewID:     c2,
		Committer: testIdent(200),
		Message:   "second",
	}); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}

	denySecretLookup := customValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if err := (mockPolicyValidator{}).check(req.OriginalName.String()); err != nil {
			return err
		}
		if req.Op == reference.ValidateOpLookup && req.OriginalName == secretRef {
			return &reference.InvalidNameError{Name: secretRef.String(), Reason: "denied"}
		}
		return nil
	})
	restricted := s.WithValidator(denySecretLookup).(reflog.Store)

	// TransferHistory from a lookup-denied source fails with ErrCorrupt without copying the value.
	if _, err := restricted.TransferHistory(ctx, reflog.TransferRequest{
		Source:      secretRef,
		Destination: dstRef,
		Committer:   testIdent(300),
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("TransferHistory(denied secretRef) = %v, want ErrCorrupt", err)
	}
	// Self-transfer scrubs InvalidHistoryOpError.Result.
	_, selfErr := restricted.TransferHistory(ctx, reflog.TransferRequest{
		Source:      secretRef,
		Destination: secretRef,
		Committer:   testIdent(300),
	})
	var iho *reflog.InvalidHistoryOpError
	if !errors.As(selfErr, &iho) || iho.Result == nil || iho.Result.HadSourceRef || !iho.Result.OldSourceRef.IsZero() {
		t.Fatalf("self-transfer on denied secretRef = (%v, %+v), want InvalidHistoryOpError with scrubbed Result", selfErr, iho)
	}

	// DeleteHistory with ExpectNoRef scrubs AlreadyExistsError.Found, and UpdateTip does not overwrite denied ref.
	expAbsent := reference.ExpectNoRef()
	_, aeErr := restricted.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:        secretRef,
		ExpectedRef: expAbsent,
		RemoveAll:   true,
	})
	var ae *reference.AlreadyExistsError
	if !errors.As(aeErr, &ae) || !ae.Found.IsZero() {
		t.Fatalf("DeleteHistory(ExpectNoRef) = (%v, %+v), want AlreadyExistsError with zero Found", aeErr, ae)
	}
	dhRes, err := restricted.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      secretRef,
		Predicate: func(ord int, _ reflog.Entry) bool { return ord == 0 },
		UpdateTip: true,
	})
	if err != nil {
		t.Fatalf("DeleteHistory(ordinal 0): %v", err)
	}
	if dhRes.HadSourceRef || dhRes.HasSourceRef || !dhRes.OldSourceRef.IsZero() || !dhRes.NewSourceRef.IsZero() {
		t.Fatalf("DeleteHistory result leaked denied value: %+v", dhRes)
	}
	if val, err := s.Lookup(ctx, secretRef); err != nil || val.TargetID() != c1 {
		t.Fatalf("underlying secretRef tip = (%v, %v), want unchanged %s", val, err, c1)
	}

	// Operational error on ValidateOpLookup propagates from DeleteHistory and TransferHistory.
	opErr := errors.New("lookup validator backend failure")
	failing := s.WithValidator(customValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup {
			return opErr
		}
		return nil
	})).(reflog.Store)
	if _, err := failing.DeleteHistory(ctx, reflog.DeleteRequest{Name: secretRef, RemoveAll: true}); !errors.Is(err, opErr) {
		t.Fatalf("failing.DeleteHistory = %v, want %v", err, opErr)
	}
	if _, err := failing.TransferHistory(ctx, reflog.TransferRequest{Source: secretRef, Destination: dstRef, Committer: testIdent(400)}); !errors.Is(err, opErr) {
		t.Fatalf("failing.TransferHistory = %v, want %v", err, opErr)
	}

	// Transferring non-member native operand "FOO" to "refs/heads/promoted" must not leak
	// ExcludedFromEach onto "refs/heads/promoted" in Each.
	natValidator := mockPolicyValidator{allowOneLevel: true}
	natOpts := refmem.DefaultOptions()
	natOpts.Validator = natValidator
	natStore, storeErr22 := refmem.New(object.SHA1, natOpts)
	if storeErr22 != nil {
		t.Fatalf("refmem.New: %v", storeErr22)
	}
	fooName := reference.RawName("FOO")
	promotedRef := reference.MustNewName("refs/heads/promoted")
	if _, err := natStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: fooName, NoDeref: true, New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("seed FOO: %v", err)
	}
	if _, err := natStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      fooName,
		Destination: promotedRef,
		Committer:   testIdent(500),
	}); err != nil {
		t.Fatalf("TransferHistory(FOO -> refs/heads/promoted): %v", err)
	}
	var promotedSeen bool
	if err := natStore.Each(ctx, "", func(r reference.Ref) error {
		if r.Name == promotedRef.String() && !r.Broken && r.ValidName == promotedRef && r.Value.TargetID() == c1 {
			promotedSeen = true
		}
		return nil
	}); err != nil {
		t.Fatalf("natStore.Each: %v", err)
	}
	if !promotedSeen {
		t.Fatalf("refs/heads/promoted missing from Each after TransferHistory from FOO")
	}
}

func TestOptInSymrefTrackingRetargetingAndVerbatimTransferMessages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')

	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	trunk := reference.MustNewName("refs/heads/trunk")

	// 1. Zero-option default: no implicit HEAD dual-logging, no HEAD retargeting, and verbatim empty Message.
	zeroStore, storeErr23 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr23 != nil {
		t.Fatalf("refmem.New: %v", storeErr23)
	}
	if err := reflog.Apply(ctx, zeroStore,
		reflog.BatchUpdate{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
		reflog.BatchUpdate{Name: main, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "init"})},
	); err != nil {
		t.Fatalf("seed zeroStore: %v", err)
	}
	if err := reflog.Apply(ctx, zeroStore, reflog.BatchUpdate{
		Name: main,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
		Log:  opt.Of(reflog.Input{Committer: testIdent(20), Message: "advance"}),
	}); err != nil {
		t.Fatalf("advance main on zeroStore: %v", err)
	}
	if has, err := zeroStore.HasHistory(ctx, head); err != nil || has {
		t.Fatalf("zero-option Update unexpectedly wrote HEAD history: has=%v err=%v", has, err)
	}
	if _, err := zeroStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      main,
		Destination: trunk,
		Committer:   testIdent(30),
		Message:     "",
	}); err != nil {
		t.Fatalf("zero-option TransferHistory: %v", err)
	}
	if hVal, err := zeroStore.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != main {
		t.Fatalf("zero-option TransferHistory mutated HEAD: (%v, %v)", hVal, err)
	}
	trunkLogs, err := zeroStore.History(ctx, trunk)
	if err != nil || len(trunkLogs) == 0 || trunkLogs[0].Message != "" {
		t.Fatalf("TransferHistory verbatim empty Message = (%+v, %v), want empty Message", trunkLogs, err)
	}

	// 2. Store-level Options.TrackedSymref & RetargetSymref with custom symref CURRENT, per-call disable (&Name{}),
	// and RetargetSymref == Destination self-cycle safety.
	current := reference.MustNewName("CURRENT")
	alpha := reference.MustNewName("channels/alpha")
	beta := reference.MustNewName("channels/beta")
	gamma := reference.MustNewName("channels/gamma")

	optOpts := refmem.DefaultOptions()
	optOpts.TrackedSymref = current
	optOpts.RetargetSymref = current
	optStore, storeErr24 := refmem.New(object.SHA1, optOpts)
	if storeErr24 != nil {
		t.Fatalf("refmem.New: %v", storeErr24)
	}
	props := optStore.ReflogProperties()
	if props.TrackedSymref != current || props.RetargetSymref != current {
		t.Fatalf("optStore.ReflogProperties() = %+v", props)
	}
	symMsg := "current dual log"
	if _, err := optStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: current, NoDeref: true, New: reference.SetSymbolic(alpha)},
			{Name: alpha, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := optStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: alpha,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(40), Message: "alpha msg", SymrefMessage: opt.Of(symMsg)}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	curHist, err := optStore.History(ctx, current)
	if err != nil || len(curHist) != 1 || curHist[0].Message != symMsg {
		t.Fatalf("CURRENT dual history = (%+v, %v)", curHist, err)
	}

	// Per-batch DisableTrackedSymref disables store-inherited TrackedSymref.
	if _, err := optStore.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(reference.Name{}),
		Updates: []reflog.BatchUpdate{{
			Name: alpha,
			Old:  reference.ExpectID(c2),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(50), Message: "alpha only"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if curHist, _ = optStore.History(ctx, current); len(curHist) != 1 {
		t.Fatalf("per-batch DisableTrackedSymref did not disable TrackedSymref: %+v", curHist)
	}

	// Store-inherited RetargetSymref retargets CURRENT on rename; DisableRetargetSymref disables it; Destination == CURRENT overwrites cleanly.
	trRes, err := optStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:          alpha,
		Destination:     beta,
		Committer:       testIdent(60),
		Message:         "rename alpha->beta",
		RecordSymrefLog: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cVal, err := optStore.Lookup(ctx, current); err != nil || !cVal.IsSymbolic() || cVal.Target() != beta {
		t.Fatalf("CURRENT after rename = (%v, %v), want Symbolic(%s)", cVal, err, beta)
	}
	foundRetargetStep := false
	for _, st := range trRes.CompletedSteps {
		if st.Kind == "retarget-symref" && st.Name == current && st.Applied {
			foundRetargetStep = true
		}
	}
	if !foundRetargetStep {
		t.Fatalf("TransferHistory missing retarget-symref step: %+v", trRes.CompletedSteps)
	}
	if _, err := optStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:         beta,
		Destination:    gamma,
		Committer:      testIdent(70),
		Message:        "no-retarget",
		RetargetSymref: opt.Of(reference.Name{}),
	}); err != nil {
		t.Fatal(err)
	}
	if cVal, _ := optStore.Lookup(ctx, current); !cVal.IsSymbolic() || cVal.Target() != beta {
		t.Fatalf("per-call DisableRetargetSymref did not disable RetargetSymref: %v", cVal)
	}
	// Point CURRENT -> gamma, then rename gamma -> CURRENT (Destination == RetargetSymref): must end as Direct(c1), never Symbolic(CURRENT)!
	if err := reference.Apply(ctx, optStore, reference.Update{Name: current, NoDeref: true, New: reference.SetSymbolic(gamma)}); err != nil {
		t.Fatal(err)
	}
	if _, err := optStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      gamma,
		Destination: current,
		Committer:   testIdent(80),
		Message:     "promote into CURRENT",
	}); err != nil {
		t.Fatalf("TransferHistory(Destination == RetargetSymref): %v", err)
	}
	if cVal, err := optStore.Lookup(ctx, current); err != nil || !cVal.IsDirect() || cVal.TargetID() != c1 {
		t.Fatalf("CURRENT after Destination==RetargetSymref = (%v, %v), want Direct(%s)", cVal, err, c1)
	}

	// Deleting TrackedSymref (NoDeref, Log == nil) while updating its target with Log != nil on a
	// RetentionDeletedOnRefDelete store leaves HasHistory(TrackedSymref) == false regardless of alphabetical order,
	// and Migrate explicitly disables store-inherited TrackedSymref on initial reference import.
	for _, symRaw := range []string{"a/ptr", "z/ptr"} {
		symN := reference.MustNewName(symRaw)
		delHistStore, storeErr25 := refmem.New(object.SHA1, refmem.Options{
			HistoryRetention: reflog.RetentionDeletedOnRefDelete,
			TrackedSymref:    symN,
		})
		if storeErr25 != nil {
			t.Fatalf("refmem.New: %v", storeErr25)
		}
		if err := reflog.Apply(ctx, delHistStore,
			reflog.BatchUpdate{Name: symN, NoDeref: true, New: reference.SetSymbolic(alpha), Log: opt.Of(reflog.Input{Committer: testIdent(90), Message: "init sym"})},
			reflog.BatchUpdate{Name: alpha, New: reference.SetDirect(c1)},
		); err != nil {
			t.Fatal(err)
		}
		if err := reflog.Apply(ctx, delHistStore,
			reflog.BatchUpdate{Name: symN, NoDeref: true, New: reference.Delete()},
			reflog.BatchUpdate{Name: alpha, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(95), Message: "advance"})},
		); err != nil {
			t.Fatal(err)
		}
		if has, err := delHistStore.HasHistory(ctx, symN); err != nil || has {
			t.Fatalf("deleted TrackedSymref %s still has history: has=%v err=%v", symN, has, err)
		}
	}

	badRawSym := reference.RawName("bad\nsymref")
	migOpts := refmem.DefaultOptions()
	migOpts.TrackedSymref = badRawSym
	migDst, storeErr26 := refmem.New(object.SHA1, migOpts)
	if storeErr26 != nil {
		t.Fatalf("refmem.New: %v", storeErr26)
	}
	if err := reflog.Migrate(ctx, optStore, migDst, reflog.MigrateOptions{DropHistory: true}); err != nil {
		t.Fatalf("Migrate into store with unvalidated Options.TrackedSymref failed: %v", err)
	}

	// Deleting TrackedSymref with Log != nil alongside updating its target with Log != nil succeeds on a
	// RetentionSurvivesSymbolicDelete store without ErrDuplicateUpdate.
	survSymStore, storeErr27 := refmem.New(object.SHA1, refmem.Options{
		HistoryRetention: reflog.RetentionSurvivesSymbolicDelete,
		TrackedSymref:    current,
	})
	if storeErr27 != nil {
		t.Fatalf("refmem.New: %v", storeErr27)
	}
	if err := reference.Apply(ctx, survSymStore,
		reference.Update{Name: current, NoDeref: true, New: reference.SetSymbolic(alpha)},
		reference.Update{Name: alpha, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Apply(ctx, survSymStore,
		reflog.BatchUpdate{Name: current, NoDeref: true, New: reference.Delete(), Log: opt.Of(reflog.Input{Committer: testIdent(100), Message: "drop ptr"})},
		reflog.BatchUpdate{Name: alpha, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(100), Message: "advance alpha"})},
	); err != nil {
		t.Fatalf("Update deleting TrackedSymref with Log + logging target: %v", err)
	}
	curHist, err = survSymStore.History(ctx, current)
	if err != nil || len(curHist) != 1 || curHist[0].Message != "drop ptr" {
		t.Fatalf("History(CURRENT) after delete+advance = (%+v, %v), want [drop ptr]", curHist, err)
	}
}

func TestStoreEachPeeled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1 := oid(t, object.SHA1, '1')
	tagObj := oid(t, object.SHA1, '2')
	peeledTarget := oid(t, object.SHA1, '3')

	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	tagAnn := reference.MustNewName("refs/tags/v1")
	tagLight := reference.MustNewName("refs/tags/v2")
	badSym := reference.MustNewName("refs/tags/bad-sym")

	peeledVal, err := reference.NewDirectPeeled(tagObj, peeledTarget)
	if err != nil {
		t.Fatal(err)
	}

	s, storeErr28 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr28 != nil {
		t.Fatalf("refmem.New: %v", storeErr28)
	}
	if err := reflog.Apply(ctx, s,
		reflog.BatchUpdate{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
		reflog.BatchUpdate{Name: main, New: reference.SetDirect(c1)},
		reflog.BatchUpdate{Name: tagAnn, New: reference.SetValue(peeledVal)},
		reflog.BatchUpdate{Name: tagLight, New: reference.SetDirect(c1)},
		reflog.BatchUpdate{Name: badSym, NoDeref: true, New: reference.SetSymbolic(main)},
	); err != nil {
		t.Fatalf("seed Store: %v", err)
	}

	ps, ok := reference.UnwrapAs[reference.PeeledScanner](s)
	if !ok {
		t.Fatal("Store must unwrap as reference.PeeledScanner")
	}

	var all []reference.Ref
	if err := ps.EachPeeled(ctx, "", func(r reference.Ref) error {
		all = append(all, r)
		return nil
	}); err != nil {
		t.Fatalf("EachPeeled all: %v", err)
	}
	if len(all) != 5 {
		t.Fatalf("len(all) = %d, want 5", len(all))
	}
	byName := make(map[string]reference.Ref, len(all))
	for _, r := range all {
		byName[r.Name] = r
	}
	if _, ok := byName["HEAD"].Value.PeeledID(); ok {
		t.Fatal("symbolic HEAD should not report PeeledID")
	}
	if _, ok := byName["refs/heads/main"].Value.PeeledID(); ok {
		t.Fatal("direct unpeeled main should not report PeeledID")
	}
	if pid, ok := byName["refs/tags/v1"].Value.PeeledID(); !ok || pid != peeledTarget {
		t.Fatalf("v1 PeeledID = (%v, %v), want (%v, true)", pid, ok, peeledTarget)
	}
	if _, ok := byName["refs/tags/v2"].Value.PeeledID(); ok {
		t.Fatal("v2 unpeeled tag should not report PeeledID")
	}

	// Validator coercion via EachPeeledValidated coerces forbidden stored symbolic targets to Broken while preserving peeled direct refs.
	forbidSymUnderTags := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpStoredTarget && req.OriginalName == badSym {
			return &reference.CorruptError{Location: req.OriginalName.String(), Detail: "symbolic tag forbidden"}
		}
		return nil
	})
	bound := s.WithValidator(forbidSymUnderTags)
	boundPS, ok := reference.UnwrapAs[reference.PeeledScanner](bound)
	if !ok {
		t.Fatal("WithValidator(Store) must unwrap as reference.PeeledScanner")
	}
	var tags []reference.Ref
	if err := boundPS.EachPeeled(ctx, "refs/tags/", func(r reference.Ref) error {
		tags = append(tags, r)
		return nil
	}); err != nil {
		t.Fatalf("bound EachPeeled: %v", err)
	}
	if len(tags) != 3 || !tags[0].Broken {
		t.Fatalf("bound tags[0] = %+v, want Broken=true", tags)
	}
	if pid, ok := tags[1].Value.PeeledID(); !ok || pid != peeledTarget {
		t.Fatalf("bound v1 PeeledID = (%v, %v), want (%v, true)", pid, ok, peeledTarget)
	}
}
