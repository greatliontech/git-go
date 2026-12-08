package reference_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"slices"
	"testing"
)

func TestHookLinesAndLogNormalization(t *testing.T) {
	t.Parallel()

	c1 := mustID(t, object.SHA1, 'a')
	c2 := mustID(t, object.SHA1, 'b')
	nullHex := reference.NullID(object.SHA1).String()

	tx := []reference.TransactionUpdate{
		{
			Original: reference.Update{
				Name: reference.MustNewName("HEAD"),
				Old:  reference.ExpectID(c1),
				New:  reference.SetDirect(c2),
			},
			TargetName: reference.MustNewName("refs/heads/main"),
		},
		{
			Original: reference.Update{
				Name: reference.MustNewName("refs/heads/sym"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			},
			TargetName: reference.MustNewName("refs/heads/sym"),
		},
	}

	prepLines := string(reference.FormatHookLines(object.SHA1, reference.PhasePreparing, tx))
	wantPrep := c1.String() + " " + c2.String() + " HEAD\n" +
		nullHex + " ref:refs/heads/main refs/heads/sym\n"
	if prepLines != wantPrep {
		t.Fatalf("preparing lines:\ngot:  %q\nwant: %q", prepLines, wantPrep)
	}

	commitLines := string(reference.FormatHookLines(object.SHA1, reference.PhaseCommitted, tx))
	wantCommit := c1.String() + " " + c2.String() + " refs/heads/main\n" +
		nullHex + " ref:refs/heads/main refs/heads/sym\n"
	if commitLines != wantCommit {
		t.Fatalf("committed lines:\ngot:  %q\nwant: %q", commitLines, wantCommit)
	}
}

func TestTransactionSessionLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	mainRef := reference.MustNewName("refs/heads/main")
	u := reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)}

	// Nil callback is a safe no-op across all methods.
	nilSess := reference.NewTransactionSession(reference.Batch{Updates: []reference.Update{u}})
	if _, err := nilSess.Preparing(ctx, "prep"); err != nil {
		t.Fatalf("nil Preparing: %v", err)
	}
	if _, err := nilSess.Prepared(ctx, nil, nil, nil, "prepared", nil); err != nil {
		t.Fatalf("nil Prepared: %v", err)
	}
	if err := nilSess.Commit(ctx, nil); err != nil {
		t.Fatalf("nil Commit: %v", err)
	}
	if err := nilSess.AbortInitial(ctx); err != nil {
		t.Fatalf("nil AbortInitial: %v", err)
	}

	// Preparing refusal delivers PhaseAborted once; subsequent AbortInitial/Abort are suppressed.
	var phases []reference.TransactionPhase
	refusePrepSess := reference.NewTransactionSession(reference.Batch{
		Updates: []reference.Update{u},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			if ev.Phase == reference.PhasePreparing {
				return errors.New("stop at preparing")
			}
			return nil
		}),
	})
	if _, err := refusePrepSess.Preparing(ctx, "prep"); !errors.Is(err, reference.ErrHookRefused) {
		t.Fatalf("Preparing refusal = %v, want ErrHookRefused", err)
	}
	_ = refusePrepSess.AbortInitial(ctx)
	_ = refusePrepSess.Abort(ctx, nil)
	if !slices.Equal(phases, []reference.TransactionPhase{reference.PhasePreparing, reference.PhaseAborted}) {
		t.Fatalf("Preparing refusal phases = %v, want [preparing aborted]", phases)
	}

	// Post-Preparing cancellation delivers PhaseAborted and returns context.Canceled.
	phases = nil
	prepCancelCtx, prepCancel := context.WithCancel(ctx)
	cancelPrepSess := reference.NewTransactionSession(reference.Batch{
		Updates: []reference.Update{u},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			if ev.Phase == reference.PhasePreparing {
				prepCancel()
			}
			return nil
		}),
	})
	if _, err := cancelPrepSess.Preparing(prepCancelCtx, "prep-cancel"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Preparing post-callback cancel = %v, want context.Canceled", err)
	}
	if !slices.Equal(phases, []reference.TransactionPhase{reference.PhasePreparing, reference.PhaseAborted}) {
		t.Fatalf("Preparing cancel phases = %v, want [preparing aborted]", phases)
	}

	// Prepared refusal invokes release BEFORE delivering PhaseAborted, and clones HeldLocks/LayoutUnits.
	var trace []string
	tx := []reference.TransactionUpdate{{Original: u, TargetName: mainRef}}
	locks := []string{"refs/heads/main.lock"}
	units := []reference.TransactionUnit{{Kind: "loose", UpdateIndices: []int{0}}}
	refusePreparedSess := reference.NewTransactionSession(reference.Batch{
		Updates: []reference.Update{u},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			trace = append(trace, string(ev.Phase))
			if ev.Phase == reference.PhasePrepared {
				if len(ev.HeldLocks) != 1 || len(ev.LayoutUnits) != 1 {
					t.Fatalf("unexpected Prepared metadata: %+v", ev)
				}
				ev.HeldLocks[0] = "mutated"
				ev.LayoutUnits[0].UpdateIndices[0] = 99
				return errors.New("stop at prepared")
			}
			return nil
		}),
	})
	if _, err := refusePreparedSess.Preparing(ctx, ""); err != nil {
		t.Fatalf("Preparing: %v", err)
	}
	_, pErr := refusePreparedSess.Prepared(ctx, tx, locks, units, "prepared", func() {
		trace = append(trace, "released")
	})
	if !errors.Is(pErr, reference.ErrHookRefused) {
		t.Fatalf("Prepared refusal = %v, want ErrHookRefused", pErr)
	}
	_ = refusePreparedSess.Abort(ctx, tx) // suppressed second abort
	if !slices.Equal(trace, []string{"preparing", "prepared", "released", "aborted"}) {
		t.Fatalf("Prepared refusal trace = %v, want [preparing prepared released aborted]", trace)
	}
	if locks[0] != "refs/heads/main.lock" || units[0].UpdateIndices[0] != 0 {
		t.Fatalf("Prepared did not clone locks/units: locks=%v units=%+v", locks, units)
	}

	// Post-Prepared cancellation also releases BEFORE delivering PhaseAborted.
	trace = nil
	preparedCancelCtx, preparedCancel := context.WithCancel(ctx)
	cancelPreparedSess := reference.NewTransactionSession(reference.Batch{
		Updates: []reference.Update{u},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			trace = append(trace, string(ev.Phase))
			if ev.Phase == reference.PhasePrepared {
				preparedCancel()
			}
			return nil
		}),
	})
	_, pcErr := cancelPreparedSess.Prepared(preparedCancelCtx, tx, locks, units, "prepared-cancel", func() {
		trace = append(trace, "released")
	})
	if !errors.Is(pcErr, context.Canceled) {
		t.Fatalf("Prepared post-callback cancel = %v, want context.Canceled", pcErr)
	}
	if !slices.Equal(trace, []string{"prepared", "released", "aborted"}) {
		t.Fatalf("Prepared cancel trace = %v, want [prepared released aborted]", trace)
	}

	// Commit vs SuppressCommitNote.
	phases = nil
	commitSess := reference.NewTransactionSession(reference.Batch{
		Updates: []reference.Update{u},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			return nil
		}),
	})
	if err := commitSess.Commit(ctx, tx); err != nil || !slices.Equal(phases, []reference.TransactionPhase{reference.PhaseCommitted}) {
		t.Fatalf("Commit phases = %v, err=%v", phases, err)
	}
	phases = nil
	suppressedSess := reference.NewTransactionSession(reference.Batch{
		Updates:            []reference.Update{u},
		SuppressCommitNote: true,
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			return nil
		}),
	})
	if err := suppressedSess.Commit(ctx, tx); err != nil || len(phases) != 0 {
		t.Fatalf("SuppressCommitNote Commit phases = %v, err=%v", phases, err)
	}
}

type authTestHook struct {
	authErr error
	onEvent func(ctx context.Context, ev reference.TransactionEvent) error
}

func (h *authTestHook) AuthorizeTransaction(_ context.Context) error {
	return h.authErr
}

func (h *authTestHook) OnTransaction(ctx context.Context, ev reference.TransactionEvent) error {
	if h.onEvent == nil {
		return nil
	}
	return h.onEvent(ctx, ev)
}

func TestTransactionAuthorizerAndChainHooks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := mustID(t, object.SHA1, '1')
	mainRef := reference.MustNewName("refs/heads/main")
	u := reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)}

	// 1. Nil TransactionHookFunc and empty ChainTransactionHooks collapse to nil no-ops.
	var nilFunc reference.TransactionHookFunc
	if got := reference.ChainTransactionHooks(nil, nilFunc); got != nil {
		t.Fatalf("ChainTransactionHooks(all nil) = %#v, want nil", got)
	}
	single := &authTestHook{}
	if got := reference.ChainTransactionHooks(nil, single, nilFunc); got != single {
		t.Fatalf("ChainTransactionHooks(single) = %#v, want exact single hook", got)
	}

	// 2. Authorization refusal returns unwrapped error BEFORE PhasePreparing and WITHOUT PhaseAborted.
	deniedSentinel := errors.New("program execution denied")
	var calledPhases []reference.TransactionPhase
	deniedHook := &authTestHook{
		authErr: deniedSentinel,
		onEvent: func(_ context.Context, ev reference.TransactionEvent) error {
			calledPhases = append(calledPhases, ev.Phase)
			return nil
		},
	}
	obsHook := reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
		calledPhases = append(calledPhases, ev.Phase)
		return nil
	})
	chainedDenied := reference.ChainTransactionHooks(obsHook, deniedHook)
	sessDenied := reference.NewTransactionSession(reference.Batch{
		Updates:  []reference.Update{u},
		Callback: chainedDenied,
	})
	_, err := sessDenied.Preparing(ctx, "prep")
	if !errors.Is(err, deniedSentinel) || errors.Is(err, reference.ErrHookRefused) {
		t.Fatalf("Preparing(auth denied) = %v, want exact deniedSentinel without ErrHookRefused", err)
	}
	if len(calledPhases) != 0 {
		t.Fatalf("expected zero phase deliveries on auth denial, got %v", calledPhases)
	}

	// 3. Chained hooks isolate event slices, stop at first PhasePreparing/PhasePrepared error, and deliver Commit/Aborted to all hooks joining errors.
	var logOrder []string
	commitNoteErr1 := errors.New("note-err-1")
	commitNoteErr2 := errors.New("note-err-2")
	h1 := &authTestHook{
		onEvent: func(_ context.Context, ev reference.TransactionEvent) error {
			logOrder = append(logOrder, "h1:"+string(ev.Phase))
			if len(ev.Updates) > 0 {
				ev.Updates[0].Rejected = true
			}
			if ev.Phase == reference.PhaseCommitted {
				return commitNoteErr1
			}
			return nil
		},
	}
	h2 := reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
		logOrder = append(logOrder, "h2:"+string(ev.Phase))
		if len(ev.Updates) > 0 && ev.Updates[0].Rejected {
			t.Fatalf("h1 mutation leaked into h2 updates: %+v", ev.Updates)
		}
		if ev.Phase == reference.PhaseCommitted {
			return commitNoteErr2
		}
		return nil
	})
	nested := reference.ChainTransactionHooks(reference.ChainTransactionHooks(h1), h2)
	tx := []reference.TransactionUpdate{{Original: u, TargetName: mainRef}}
	sessOK := reference.NewTransactionSession(reference.Batch{
		Updates:  []reference.Update{u},
		Callback: nested,
	})
	if _, err := sessOK.Preparing(ctx, ""); err != nil {
		t.Fatalf("Preparing: %v", err)
	}
	if _, err := sessOK.Prepared(ctx, tx, []string{"main.lock"}, nil, "", nil); err != nil {
		t.Fatalf("Prepared: %v", err)
	}
	cErr := sessOK.Commit(ctx, tx)
	if !errors.Is(cErr, commitNoteErr1) || !errors.Is(cErr, commitNoteErr2) {
		t.Fatalf("Commit joined error = %v, want both commitNoteErr1 and commitNoteErr2", cErr)
	}
	wantOrder := []string{"h1:preparing", "h2:preparing", "h1:prepared", "h2:prepared", "h1:committed", "h2:committed"}
	if !slices.Equal(logOrder, wantOrder) {
		t.Fatalf("chained hook order = %v, want %v", logOrder, wantOrder)
	}

	// 4. Chained PhasePreparing refusal only delivers PhaseAborted to hooks that actually received PhasePreparing.
	var abortScopeTrace []string
	prepErr := errors.New("h2 refused preparing")
	cH1 := reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
		abortScopeTrace = append(abortScopeTrace, "h1:"+string(ev.Phase))
		return nil
	})
	cH2 := reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
		abortScopeTrace = append(abortScopeTrace, "h2:"+string(ev.Phase))
		if ev.Phase == reference.PhasePreparing {
			return prepErr
		}
		return nil
	})
	cH3 := reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
		abortScopeTrace = append(abortScopeTrace, "h3:"+string(ev.Phase))
		return nil
	})
	sessMidRefuse := reference.NewTransactionSession(reference.Batch{
		Updates:  []reference.Update{u},
		Callback: reference.ChainTransactionHooks(cH1, cH2, cH3),
	})
	if _, err := sessMidRefuse.Preparing(ctx, ""); !errors.Is(err, reference.ErrHookRefused) || !errors.Is(err, prepErr) {
		t.Fatalf("chained Preparing refusal = %v, want ErrHookRefused wrapping prepErr", err)
	}
	wantAbortScope := []string{"h1:preparing", "h2:preparing", "h1:aborted", "h2:aborted"}
	if !slices.Equal(abortScopeTrace, wantAbortScope) {
		t.Fatalf("chained Preparing refusal trace = %v, want %v (h3 must not receive aborted)", abortScopeTrace, wantAbortScope)
	}

	// 5. WrapTransactionHook preserves TransactionAuthorizer and forwards it through DelegateValidatedBatch.
	var wrappedPhases []reference.TransactionPhase
	wrappedDenied := reference.WrapTransactionHook(&authTestHook{
		authErr: deniedSentinel,
		onEvent: func(_ context.Context, ev reference.TransactionEvent) error {
			wrappedPhases = append(wrappedPhases, ev.Phase)
			return nil
		},
	}, func(cbCtx context.Context, ev reference.TransactionEvent) error {
		wrappedPhases = append(wrappedPhases, ev.Phase)
		return nil
	})
	sessWrappedDenied := reference.NewTransactionSession(reference.Batch{
		Updates:  []reference.Update{u},
		Callback: wrappedDenied,
	})
	if _, err := sessWrappedDenied.Preparing(ctx, ""); !errors.Is(err, deniedSentinel) || errors.Is(err, reference.ErrHookRefused) {
		t.Fatalf("WrapTransactionHook auth denial = %v, want exact deniedSentinel", err)
	}
	if len(wrappedPhases) != 0 {
		t.Fatalf("WrapTransactionHook delivered phases despite auth denial: %v", wrappedPhases)
	}

	plainWrapped := reference.WrapTransactionHook(nil, func(_ context.Context, ev reference.TransactionEvent) error {
		wrappedPhases = append(wrappedPhases, ev.Phase)
		return nil
	})
	if _, hasAuth := plainWrapped.(reference.TransactionAuthorizer); hasAuth {
		t.Fatal("WrapTransactionHook(nil, ...) should not advertise TransactionAuthorizer")
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = reference.WrapTransactionHook(nil, nil)
	}()
	if !panicked {
		t.Fatal("WrapTransactionHook(nil, nil) did not panic")
	}

	// 6. ChainTransactionHooks wrapped inside WrapTransactionHook still scopes PhaseAborted
	//    strictly to hooks that received PhasePreparing via context-carried TransactionSession!
	abortScopeTrace = nil
	chainedInner := reference.ChainTransactionHooks(cH1, cH2, cH3)
	outerWrapped := reference.WrapTransactionHook(chainedInner, func(cbCtx context.Context, ev reference.TransactionEvent) error {
		return chainedInner.OnTransaction(cbCtx, ev)
	})
	sessWrappedChain := reference.NewTransactionSession(reference.Batch{
		Updates:  []reference.Update{u},
		Callback: outerWrapped,
	})
	if _, err := sessWrappedChain.Preparing(ctx, ""); !errors.Is(err, reference.ErrHookRefused) || !errors.Is(err, prepErr) {
		t.Fatalf("wrapped ChainTransactionHooks Preparing refusal = %v, want ErrHookRefused wrapping prepErr", err)
	}
	if !slices.Equal(abortScopeTrace, wantAbortScope) {
		t.Fatalf("wrapped ChainTransactionHooks trace = %v, want %v (h3 must not receive aborted)", abortScopeTrace, wantAbortScope)
	}
}
