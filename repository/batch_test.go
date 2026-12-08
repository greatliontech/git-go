package repository_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBatchInvalidFirstAheadOfCancelAndOwnFirstPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-batch-invalid-first",
		"REQ-repository-cancel",
		"REQ-repository-batch-own-first",
		"REQ-repository-batch-ages",
		"REQ-repository-batch-outcomes",
		"REQ-repository-truthful",
	)

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	c2 := mustPersistCommit(ctx, objs, object.SHA1, "c2", c1)

	refs, brick, _ := newMemRefStoreWithLog(object.SHA1)
	// Inject lookup error to prove pre-cancel & initial-cancel checks do NOT read storage!
	brick.shared.lookupErr = errors.New("unexpected storage read")

	validatorCalled := false
	repo, err := repository.New(objs, refs, repository.Options{
		ReferenceValidator: reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
			validatorCalled = true
			return nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	validBranch := reference.MustNewName("refs/heads/main")
	sha256ID := sampleID(object.SHA256, 0x77)
	nullSHA1 := reference.NullID(object.SHA1)

	// 1. Invalid operand names and symbolic expectations fail with ErrInvalidName EVEN WHEN ctx is cancelled!
	for _, badUpdates := range [][]reference.Update{
		{{Name: reference.RawName(""), New: reference.SetDirect(c1.ID())}},
		{{Name: reference.RawName("refs/heads/bad\x00name"), New: reference.SetDirect(c1.ID())}},
		{
			// Update[0] has invalid new value, Update[1] has invalid operand name: operand Pass 1 wins!
			{Name: validBranch, New: reference.SetDirect(nullSHA1)},
			{Name: reference.RawName("refs/heads/bad\nname"), New: reference.SetDirect(c1.ID())},
		},
		{{Name: validBranch, Old: reference.ExpectTarget(reference.RawName("bad\rsym")), New: reference.Delete()}},
	} {
		_, err := repo.References().Update(cancelledCtx, reference.Batch{Updates: badUpdates})
		if !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("cancelled batch with invalid name %+v = %v, want reference.ErrInvalidName", badUpdates, err)
		}
	}

	// 2. Zero/unset/null ID, wrong-format ID, unset New, or invalid symbolic target fail with ErrInvalidNewValue EVEN WHEN ctx is cancelled!
	for _, badUpdates := range [][]reference.Update{
		{{Name: validBranch}},
		{{Name: validBranch, New: reference.SetDirect(object.ID{})}},
		{{Name: validBranch, New: reference.SetDirect(nullSHA1)}},
		{{Name: validBranch, New: reference.SetDirect(sha256ID)}},
		{{Name: validBranch, New: reference.SetSymbolic(reference.RawName(""))}},
		{{Name: validBranch, New: reference.SetSymbolic(reference.RawName("refs/heads/bad\n"))}},
		{{Name: validBranch, Old: reference.ExpectID(sha256ID), New: reference.Delete()}},
		{{Name: validBranch, Old: reference.ExpectID(nullSHA1), New: reference.Unchanged()}},
	} {
		_, err := repo.References().Update(cancelledCtx, reference.Batch{Updates: badUpdates})
		if !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("cancelled batch with invalid new value %+v = %v, want reference.ErrInvalidNewValue", badUpdates, err)
		}
	}

	// 3. Valid batch on cancelled ctx fails with context.Canceled BEFORE reading storage or invoking validator!
	_, err = repo.References().Update(cancelledCtx, reference.Batch{
		Updates: []reference.Update{{Name: validBranch, New: reference.SetDirect(c1.ID())}},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled valid batch = %v, want context.Canceled", err)
	}
	if validatorCalled {
		t.Fatalf("ReferenceValidator was invoked despite pre-cancelled context")
	}

	// Clear lookupErr and attach a worktree with validBranch checked out to test REQ-repository-batch-own-first.
	brick.shared.lookupErr = nil
	brick.setDirect(validBranch, c1.ID())
	brick.setSymbolic(reference.MustNewName("HEAD"), validBranch)
	wt := mustOpenWorktree(objs, refs, "main", "/repo", nil, nil)
	repoWithWT, err := repository.New(objs, refs, repository.Options{
		Registry: &memWorktreeRegistry{main: wt},
	})
	if err != nil {
		t.Fatal(err)
	}

	unheldID := sampleID(object.SHA1, 0xee)
	// Update[0] hits CheckedOutBranch; Update[1] hits UnheldTarget -> UnheldTarget MUST win!
	var uhErr *repository.UnheldTargetError
	_, err = repoWithWT.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: validBranch, New: reference.SetDirect(c2.ID())},
			{Name: reference.MustNewName("refs/heads/other"), New: reference.SetDirect(unheldID)},
		},
	})
	if !errors.Is(err, repository.ErrUnheldTarget) || !errors.As(err, &uhErr) || uhErr.Target != unheldID {
		t.Fatalf("expected UnheldTarget ahead of CheckedOutBranch, got %v (%+v)", err, uhErr)
	}
	// Reference store remained completely unchanged!
	gotVal, err := refs.Lookup(ctx, validBranch)
	if err != nil || gotVal.TargetID() != c1.ID() {
		t.Fatalf("failed batch mutated checked-out branch: (%v, %v)", gotVal, err)
	}
}

func TestBatchValidatorTargetKindAlternatesFetchOnMissHistoryAndHooks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-publication-admission",
		"REQ-repository-admission-absent",
		"REQ-repository-admission-binding",
		"REQ-repository-admission-lifecycle",
		"REQ-repository-admission-scope",
		"REQ-repository-admission-effects",
		"REQ-repository-admission-evidence",
		"REQ-repository-batch-store",
		"REQ-repository-batch-hold",
		"REQ-repository-batch-refresh",
		"REQ-repository-batch-target",
		"REQ-repository-batch-durable",
		"REQ-repository-batch-type",
		"REQ-repository-batch-history",
		"REQ-repository-batch-guarantee",
		"REQ-repository-live-batch",
		"REQ-repository-alternate-targets",
		"REQ-repository-batch-fetch-on-miss",
	)

	ctx := context.Background()
	localMem := newMemObjStore(object.SHA1)
	altMem := newMemObjStore(object.SHA1)
	altCommit := mustPersistCommit(ctx, altMem, object.SHA1, "from-alternate")
	localBlob := mustPersistBlob(ctx, localMem, object.SHA1, "plain-blob")
	localCommit := mustPersistCommit(ctx, localMem, object.SHA1, "local-commit")

	// Compose local + alternate union store via object/multi (REQ-repository-alternate-targets).
	promLocal := promisor.WrapStore(localMem)
	unionStore, err := multi.NewStore(promLocal, altMem)
	if err != nil {
		t.Fatalf("multi.NewStore: %v", err)
	}

	// Set up a promised commit absent locally and absent in altMem.
	promisedCommit := mustPersistCommit(ctx, nil, object.SHA1, "promised-commit")
	tagger := sampleIdent(100)
	tagToPromised, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  promisedCommit,
		Name:    "v-prom",
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent("promisor anchor\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := promLocal.PersistPromisor(ctx, tagToPromised); err != nil {
		t.Fatal(err)
	}
	if err := localMem.Delete(ctx, promisedCommit.ID()); err != nil {
		t.Fatal(err)
	}

	var fetchErr error
	supplyOnFetch := true
	var fetchedBatch []object.ID
	fetcher := promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		fetchedBatch = append(fetchedBatch, ids...)
		if fetchErr != nil {
			return fetchErr
		}
		if supplyOnFetch {
			for _, id := range ids {
				if id == promisedCommit.ID() {
					if err := promLocal.PersistPromisor(fCtx, promisedCommit); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})

	refs, brick, logBack := newMemRefStoreWithLog(object.SHA1)
	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	brick.setSymbolic(head, mainBranch)

	denySentinel := errors.New("branch-locked-by-policy")
	var denyPrefix string
	var seenResolvedTarget reference.Name
	refVal := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpUpdateTarget {
			seenResolvedTarget = req.TargetName
		}
		if denyPrefix != "" && (strings.HasPrefix(req.OriginalName.String(), denyPrefix) || strings.HasPrefix(req.TargetName.String(), denyPrefix)) {
			return denySentinel
		}
		return nil
	})

	var hookPhases []reference.TransactionPhase
	var authErr error
	repoHook := &testAuthTxHook{
		authorize: func(context.Context) error { return authErr },
		onEvent: func(_ context.Context, ev reference.TransactionEvent) error {
			hookPhases = append(hookPhases, ev.Phase)
			return nil
		},
	}

	repo, err := repository.New(unionStore, refs, repository.Options{
		Object: repository.ObjectOptions{
			PromisorFetcher: fetcher,
		},
		ReferenceValidator: refVal,
		TargetKindRule:     branchCommitKindRule,
		HistoryPolicy: reflog.HistoryPolicyFunc(func(_ context.Context, name reference.Name, _ bool) (bool, error) {
			return strings.HasPrefix(name.String(), "refs/heads/"), nil
		}),
		TransactionHook: repoHook,
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}

	// 1. Publication denied wraps underlying Cause and mutates nothing, while keeping localCommit intact.
	denyPrefix = "refs/heads/main"
	var pubErr *repository.PublicationDeniedError
	_, err = repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, New: reference.SetDirect(localCommit.ID())}},
	})
	if !errors.Is(err, repository.ErrPublicationDenied) || !errors.Is(err, denySentinel) || !errors.As(err, &pubErr) {
		t.Fatalf("expected PublicationDeniedError wrapping denySentinel, got %v", err)
	}
	if seenResolvedTarget != mainBranch {
		t.Fatalf("validator saw TargetName %q, want resolved %q", seenResolvedTarget, mainBranch)
	}
	if _, lErr := refs.Lookup(ctx, mainBranch); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("denied publication created mainBranch: %v", lErr)
	}
	if held, _ := localMem.Has(ctx, localCommit.ID()); !held {
		t.Fatalf("denied publication disturbed already-persisted localCommit")
	}
	denyPrefix = ""

	// 2. TargetKindRule rejects pointing refs/heads/main (via dereferenced HEAD) at a blob, while allowing tags!
	_, err = repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: head, New: reference.SetDirect(localBlob.ID())}},
	})
	if !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("pointing branch at blob = %v, want reference.ErrInvalidNewValue", err)
	}
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/tags/blob-tag"), New: reference.SetDirect(localBlob.ID())}},
	}); err != nil {
		t.Fatalf("pointing tag at blob failed: %v", err)
	}
	if hasTagLog, _ := logBack.HasHistory(ctx, reference.MustNewName("refs/tags/blob-tag")); hasTagLog {
		t.Fatalf("HistoryPolicy logged refs/tags/blob-tag unexpectedly")
	}

	// 3. Alternate commit satisfies UnheldTarget and TargetKindRule without copying into localMem,
	//    and HistoryPolicy records reflog entry from WithLogMetadata!
	hookPhases = nil
	logCtx := repository.WithLogMetadata(ctx, sampleIdent(1700000100), "commit: initial")
	if _, err := repo.References().Update(logCtx, reference.Batch{
		Updates: []reference.Update{{Name: mainBranch, New: reference.SetDirect(altCommit.ID())}},
	}); err != nil {
		t.Fatalf("updating mainBranch to alternate commit failed: %v", err)
	}
	if heldLocally, _ := localMem.Has(ctx, altCommit.ID()); heldLocally {
		t.Fatalf("alternate object was copied into local store")
	}
	hist, err := logBack.History(ctx, mainBranch)
	if err != nil || len(hist) != 1 || hist[0].NewID != altCommit.ID() || hist[0].Message != "commit: initial" {
		t.Fatalf("unexpected mainBranch reflog: %+v, err=%v", hist, err)
	}
	wantPhases := []reference.TransactionPhase{reference.PhasePreparing, reference.PhasePrepared, reference.PhaseCommitted}
	if !slices.Equal(hookPhases, wantPhases) {
		t.Fatalf("hookPhases = %v, want %v", hookPhases, wantPhases)
	}

	// 4. Updating mainBranch to the SAME state writes NO additional reflog entry (REQ-repository-batch-history)!
	noOpCtx := repository.WithLogMetadata(ctx, sampleIdent(1700000200), "should-not-log")
	if _, err := repo.References().Update(noOpCtx, reference.Batch{
		Updates: []reference.Update{{Name: mainBranch, New: reference.SetDirect(altCommit.ID())}},
	}); err != nil {
		t.Fatalf("no-op update failed: %v", err)
	}
	histAfterNoOp, _ := logBack.History(ctx, mainBranch)
	if len(histAfterNoOp) != 1 {
		t.Fatalf("unchanged-state update appended reflog entry: %+v", histAfterNoOp)
	}

	// 5. WithRecordHistory forces reflog recording even outside HistoryPolicy (e.g. refs/tags/logged).
	forcedLogCtx := repository.WithRecordHistory(repository.WithLogMetadata(ctx, sampleIdent(1700000300), "tag: forced"))
	loggedTag := reference.MustNewName("refs/tags/logged")
	if _, err := repo.References().Update(forcedLogCtx, reference.Batch{
		Updates: []reference.Update{{Name: loggedTag, New: reference.SetDirect(localCommit.ID())}},
	}); err != nil {
		t.Fatalf("WithRecordHistory tag update failed: %v", err)
	}
	if tagHist, _ := logBack.History(ctx, loggedTag); len(tagHist) != 1 || tagHist[0].Message != "tag: forced" {
		t.Fatalf("expected forced tag reflog entry, got %+v", tagHist)
	}

	// 6. TransactionAuthorizer refusal aborts BEFORE PhasePreparing without running PhaseAborted or wrapping in HookRefusedError!
	hookPhases = nil
	progRefused := errors.New("program-execution-refused")
	authErr = progRefused
	_, err = repo.References().Update(logCtx, reference.Batch{
		Updates: []reference.Update{{Name: mainBranch, New: reference.SetDirect(localCommit.ID())}},
	})
	if !errors.Is(err, progRefused) || errors.Is(err, reference.ErrHookRefused) {
		t.Fatalf("TransactionAuthorizer refusal err = %v, want unwrapped progRefused", err)
	}
	if len(hookPhases) != 0 {
		t.Fatalf("TransactionHook phases ran despite authorization refusal: %v", hookPhases)
	}
	authErr = nil

	// 7. Batch FetchOnMiss:
	//    (a) without WithFetchOnMiss -> fails ErrUnheldTarget without fetching;
	//    (b) with WithFetchOnMiss & fetch failure -> returns fetch's own error;
	//    (c) with WithFetchOnMiss & fetch omits target -> fails ErrUnheldTarget;
	//    (d) with WithFetchOnMiss & fetch supplies target -> succeeds!
	promBranch := reference.MustNewName("refs/heads/prom")
	if _, err := repo.References().Update(logCtx, reference.Batch{
		Updates: []reference.Update{{Name: promBranch, New: reference.SetDirect(promisedCommit.ID())}},
	}); !errors.Is(err, repository.ErrUnheldTarget) || len(fetchedBatch) != 0 {
		t.Fatalf("without FetchOnMiss = %v (fetched=%v), want ErrUnheldTarget without fetch", err, fetchedBatch)
	}

	netFailure := errors.New("promisor-network-down")
	fetchErr = netFailure
	if _, err := repo.References().Update(repository.WithFetchOnMiss(logCtx), reference.Batch{
		Updates: []reference.Update{{Name: promBranch, New: reference.SetDirect(promisedCommit.ID())}},
	}); !errors.Is(err, netFailure) {
		t.Fatalf("FetchOnMiss failure = %v, want netFailure", err)
	}
	fetchErr = nil

	supplyOnFetch = false
	if _, err := repo.References().Update(repository.WithFetchOnMiss(logCtx), reference.Batch{
		Updates: []reference.Update{{Name: promBranch, New: reference.SetDirect(promisedCommit.ID())}},
	}); !errors.Is(err, repository.ErrUnheldTarget) {
		t.Fatalf("FetchOnMiss incomplete supply = %v, want ErrUnheldTarget", err)
	}

	supplyOnFetch = true
	if _, err := repo.References().Update(repository.WithFetchOnMiss(logCtx), reference.Batch{
		Updates: []reference.Update{{Name: promBranch, New: reference.SetDirect(promisedCommit.ID())}},
	}); err != nil {
		t.Fatalf("FetchOnMiss hydrated batch failed: %v", err)
	}
}

type testAuthTxHook struct {
	authorize func(context.Context) error
	onEvent   func(context.Context, reference.TransactionEvent) error
}

func (h *testAuthTxHook) AuthorizeTransaction(ctx context.Context) error {
	if h.authorize != nil {
		return h.authorize(ctx)
	}
	return nil
}

func (h *testAuthTxHook) OnTransaction(ctx context.Context, ev reference.TransactionEvent) error {
	if h.onEvent != nil {
		return h.onEvent(ctx, ev)
	}
	return nil
}

func TestBatchContextHelpersAndNilPanicsRapid(t *testing.T) {
	t.Parallel()

	expectPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic on nil context", name)
			}
		}()
		fn()
	}
	var nilCtx context.Context
	expectPanic("WithAllowCheckedOut", func() { _ = reference.WithAllowCheckedOut(nilCtx) })
	expectPanic("AllowCheckedOut", func() { _ = reference.AllowCheckedOut(nilCtx) })
	expectPanic("WithFetchOnMiss", func() { _ = repository.WithFetchOnMiss(nilCtx) })
	expectPanic("FetchOnMiss", func() { _ = repository.FetchOnMiss(nilCtx) })
	expectPanic("WithLogMetadata", func() { _ = repository.WithLogMetadata(nilCtx, sampleIdent(1), "m") })
	expectPanic("LogMetadataFromContext", func() { _, _, _ = repository.LogMetadataFromContext(nilCtx) })
	expectPanic("WithRecordHistory", func() { _ = repository.WithRecordHistory(nilCtx) })
	expectPanic("RecordHistoryFromContext", func() { _ = repository.RecordHistoryFromContext(nilCtx) })

	var nilPolicy reflog.HistoryPolicyFunc
	if ok, err := nilPolicy.ShouldLog(context.Background(), reference.MustNewName("HEAD"), true); err != nil || ok {
		t.Fatalf("nil HistoryPolicyFunc = (%v, %v), want (false, nil)", ok, err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		allow := rapid.Bool().Draw(rt, "allow")
		fetch := rapid.Bool().Draw(rt, "fetch")
		rec := rapid.Bool().Draw(rt, "rec")
		hasMeta := rapid.Bool().Draw(rt, "hasMeta")
		msg := rapid.StringMatching(`[a-z0-9 _-]{0,20}`).Draw(rt, "msg")
		sec := rapid.Int64Range(1, 2_000_000_000).Draw(rt, "sec")

		ctx := context.Background()
		if allow {
			ctx = reference.WithAllowCheckedOut(ctx)
		}
		if fetch {
			ctx = repository.WithFetchOnMiss(ctx)
		}
		if rec {
			ctx = repository.WithRecordHistory(ctx)
		}
		ident := sampleIdent(sec)
		if hasMeta {
			ctx = repository.WithLogMetadata(ctx, ident, msg)
		}

		if reference.AllowCheckedOut(ctx) != allow {
			rt.Fatalf("AllowCheckedOut mismatch")
		}
		if repository.FetchOnMiss(ctx) != fetch {
			rt.Fatalf("FetchOnMiss mismatch")
		}
		if repository.RecordHistoryFromContext(ctx) != rec {
			rt.Fatalf("RecordHistoryFromContext mismatch")
		}
		gotIdent, gotMsg, ok := repository.LogMetadataFromContext(ctx)
		if ok != hasMeta || (hasMeta && (gotIdent != ident || gotMsg != msg)) {
			rt.Fatalf("LogMetadataFromContext = (%+v, %q, %v)", gotIdent, gotMsg, ok)
		}
	})
}

func TestPartialBatchesBrokenUnconstrainedDeletesBaseValidatorAndPrecedence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	objs := newMemObjStore(object.SHA1)
	c1 := mustPersistCommit(ctx, objs, object.SHA1, "c1")
	c2 := mustPersistCommit(ctx, objs, object.SHA1, "c2", c1)
	blob := mustPersistBlob(ctx, objs, object.SHA1, "blob-payload")

	baseRefs, brick, _ := newMemRefStoreWithLog(object.SHA1)
	// Attach a base reference.Validator forbidding "..", plus seed BOTH a validator-broken ref and a wire-broken ref!
	baseVal := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if strings.Contains(req.OriginalName.String(), "..") || strings.Contains(req.TargetName.String(), "..") {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "double dot"}
		}
		if req.Op == reference.ValidateOpUpdateTarget && req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() && req.New.Value().Target().String() == "refs/heads/forbidden-sym" {
			return &reference.InvalidNewValueError{Name: req.OriginalName, Value: req.New.Value(), Reason: "forbidden sym target"}
		}
		return nil
	})
	validatedBase := baseRefs.(reference.ValidatorBindable).WithValidator(baseVal)

	head := reference.MustNewName("HEAD")
	checkedOut := reference.MustNewName("refs/heads/checked-out")
	goodBranch := reference.MustNewName("refs/heads/good")
	cycleA := reference.MustNewName("refs/heads/cycle-a")
	cycleB := reference.MustNewName("refs/heads/cycle-b")

	brick.setDirect(checkedOut, c1.ID())
	brick.setSymbolic(head, checkedOut)
	brick.setSymbolic(cycleA, cycleB)
	brick.setSymbolic(cycleB, cycleA)
	brick.setDirect(reference.RawName("refs/heads/bad..stored"), c1.ID())
	brick.setBroken("refs/heads/wire\nadc", "corrupt wire ref")

	var validatorRetErr error
	reg := &memWorktreeRegistry{}
	repo, err := repository.New(objs, validatedBase, repository.Options{
		Registry:       reg,
		TargetKindRule: branchCommitKindRule,
		ReferenceValidator: reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
			return validatorRetErr
		}),
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	reg.main = mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)

	// 1. Base Validator runs pre-cancel: non-existent "refs/heads/bad..absent" fails with ErrInvalidName even on cancelledCtx!
	if _, err := repo.References().Update(cancelledCtx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.RawName("refs/heads/bad..absent"),
			Old:  reference.ExpectAny(),
			New:  reference.Delete(),
		}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("cancelled delete of non-broken bad..absent = %v, want ErrInvalidName", err)
	}

	// 2. Unconstrained deletes of BOTH validator-broken ("refs/heads/bad..stored") and wire-broken ("refs/heads/wire\nadc") succeed!
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.RawName("refs/heads/bad..stored"), Old: reference.ExpectAny(), New: reference.Delete()},
			{Name: reference.RawName("refs/heads/wire\nadc"), Old: reference.ExpectAny(), New: reference.Delete()},
		},
	}); err != nil {
		t.Fatalf("unconstrained delete of stored broken refs failed: %v", err)
	}

	// 3. Partial: true batches:
	//    - On cancelledCtx, invalid new value still fails whole with ErrInvalidNewValue.
	//    - On uncancelled ctx, null/wrong-format direct IDs, invalid symrefs, baseVal ErrInvalidNewValue,
	//      and TargetKindRule pointing checkedOut at blob all reject per-item (Outcomes[i].Rejected=true,
	//      Kind=ErrInvalidNewValue) WITHOUT aborting the batch or triggering CheckedOutBranch, while
	//      goodBranch -> c2 commits!
	if _, err := repo.References().Update(cancelledCtx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{{Name: goodBranch, New: reference.SetSymbolic(reference.RawName(""))}},
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("cancelled Partial batch with invalid symref = %v, want ErrInvalidNewValue", err)
	}
	if _, err := repo.References().Update(cancelledCtx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{{Name: goodBranch, New: reference.SetDirect(reference.NullID(object.SHA1))}},
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("cancelled Partial batch with null direct ID = %v, want ErrInvalidNewValue", err)
	}

	partRes, err := repo.References().Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/bad-null"), New: reference.SetDirect(reference.NullID(object.SHA1))},
			{Name: reference.MustNewName("refs/heads/bad-fmt"), New: reference.SetDirect(sampleID(object.SHA256, 0x77))},
			{Name: reference.MustNewName("refs/heads/bad-sym"), New: reference.SetSymbolic(reference.RawName(""))},
			{Name: reference.MustNewName("refs/heads/bad-val"), New: reference.SetSymbolic(reference.MustNewName("refs/heads/forbidden-sym")), NoDeref: true},
			{Name: checkedOut, New: reference.SetDirect(blob.ID())},
			{Name: goodBranch, New: reference.SetDirect(c2.ID())},
		},
	})
	if err != nil {
		t.Fatalf("Partial batch failed whole unexpectedly: %v", err)
	}
	if len(partRes.Outcomes) != 6 {
		t.Fatalf("Outcomes len = %d, want 6", len(partRes.Outcomes))
	}
	for _, idx := range []int{0, 1, 2, 3, 4} {
		if !partRes.Outcomes[idx].Rejected || partRes.Outcomes[idx].Kind != reference.ErrInvalidNewValue {
			t.Fatalf("Outcome[%d] = %+v, want Rejected with ErrInvalidNewValue", idx, partRes.Outcomes[idx])
		}
	}
	if !partRes.Outcomes[5].Applied {
		t.Fatalf("Outcome[5] = %+v, want Applied=true", partRes.Outcomes[5])
	}
	if gotGood, lErr := repo.References().Lookup(ctx, goodBranch); lErr != nil || gotGood.TargetID() != c2.ID() {
		t.Fatalf("goodBranch after Partial batch = (%v, %v), want %s", gotGood, lErr, c2.ID())
	}

	// Also verify Partial: true with TargetKindRule via UpdateWithLog!
	histStore, _ := reference.UnwrapAs[reflog.Store](repo.References())
	goodBranch2 := reference.MustNewName("refs/heads/good-log")
	logPartRes, err := histStore.UpdateWithLog(ctx, reflog.Batch{
		Partial: true,
		Updates: []reflog.BatchUpdate{
			{Name: checkedOut, New: reference.SetDirect(blob.ID())},
			{Name: goodBranch2, New: reference.SetDirect(c1.ID()), Log: opt.Of(reflog.Input{Committer: sampleIdent(400), Message: "partial-ok"})},
		},
	})
	if err != nil || !logPartRes.Outcomes[0].Rejected || logPartRes.Outcomes[0].Kind != reference.ErrInvalidNewValue || !logPartRes.Outcomes[1].Applied {
		t.Fatalf("UpdateWithLog(Partial=true) = (%+v, %v)", logPartRes, err)
	}

	// 4. Atomic batch error precedence:
	//    (a) CheckedOutBranch beats TargetKindRule (ErrInvalidNewValue) across batch order!
	_, err = repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/blob-branch"), New: reference.SetDirect(blob.ID())},
			{Name: checkedOut, New: reference.SetDirect(c2.ID())},
		},
	})
	if !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("CheckedOutBranch vs TargetKindRule = %v, want ErrCheckedOutBranch", err)
	}

	//    (b) TargetKindRule (Tier 1 ErrInvalidNewValue) beats symref cycle (Tier 3 ErrUnresolvable)!
	_, err = repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: cycleA, New: reference.SetDirect(c1.ID())},
			{Name: reference.MustNewName("refs/heads/blob-branch"), New: reference.SetDirect(blob.ID())},
		},
	})
	if !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("cycleA + TargetKindRule = %v, want Tier 1 ErrInvalidNewValue", err)
	}

	//    (c) When all updates pass TargetKindRule, symref cycle fails with Tier 3 ErrUnresolvable!
	_, err = repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: cycleA, New: reference.SetDirect(c1.ID())},
			{Name: reference.MustNewName("refs/heads/ok-branch"), New: reference.SetDirect(c1.ID())},
		},
	})
	if !errors.Is(err, reference.ErrUnresolvable) {
		t.Fatalf("cycleA + valid commit = %v, want Tier 3 ErrUnresolvable", err)
	}

	// 5. wrapValidatorError passes StorageFailure and Corrupt errors through unwrapped!
	for _, passthrough := range []struct {
		err      error
		sentinel error
	}{
		{err: &reference.StorageFailureError{Path: "refs", Op: "read", Err: errors.New("io")}, sentinel: reference.ErrStorageFailure},
		{err: &object.StorageFailureError{Cause: errors.New("io")}, sentinel: object.ErrStorageFailure},
		{err: &reference.CorruptError{Location: "HEAD", Detail: "corrupt"}, sentinel: reference.ErrCorrupt},
		{err: &object.CorruptError{Detail: "corrupt"}, sentinel: object.ErrCorrupt},
	} {
		validatorRetErr = passthrough.err
		_, vErr := repo.References().Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: reference.MustNewName("refs/tags/v-pass"), New: reference.SetDirect(c1.ID())}},
		})
		if !errors.Is(vErr, passthrough.sentinel) || errors.Is(vErr, repository.ErrPublicationDenied) {
			t.Fatalf("validator error %T = %v, want unwrapped %v without ErrPublicationDenied", passthrough.err, vErr, passthrough.sentinel)
		}
	}
	validatorRetErr = nil
}

func TestObjectReadingBaseValidatorAndCorruptDeferralPrecedence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	baseMem := newMemObjStore(object.SHA1)
	promStore := promisor.WrapStore(baseMem)
	c1 := mustPersistCommit(ctx, baseMem, object.SHA1, "c1")
	c2 := mustPersistCommit(ctx, baseMem, object.SHA1, "c2", c1)
	blob := mustPersistBlob(ctx, baseMem, object.SHA1, "blob")

	// Prepare a promised commit absent locally until FetchOnMiss hydrates it.
	promCommit := mustPersistCommit(ctx, nil, object.SHA1, "promised-commit")
	tagger := sampleIdent(100)
	anchorTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  promCommit,
		Name:    "anchor",
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent("anchor\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := promStore.PersistPromisor(ctx, anchorTag); err != nil {
		t.Fatal(err)
	}
	if err := baseMem.Delete(ctx, promCommit.ID()); err != nil {
		t.Fatal(err)
	}

	fetcher := promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		for _, id := range ids {
			if id == promCommit.ID() {
				if err := promStore.PersistPromisor(fCtx, promCommit); err != nil {
					return err
				}
			}
		}
		return nil
	})

	objReadsInBaseVal := 0
	objCheckingBaseVal := reference.ValidatorFunc(func(vCtx context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpUpdateTarget && !req.SkipObjectCheck && req.New.Kind() == reference.UpdateSet && req.New.Value().IsDirect() {
			objReadsInBaseVal++
			obj, oErr := baseMem.Object(vCtx, req.New.Value().TargetID())
			if oErr != nil {
				return &reference.InvalidNewValueError{Name: req.TargetName, Value: req.New.Value(), Reason: oErr.Error()}
			}
			if strings.HasPrefix(req.TargetName.String(), "refs/heads/") && obj.Kind() != object.KindCommit {
				return &reference.InvalidNewValueError{Name: req.TargetName, Value: req.New.Value(), Reason: "branch requires commit"}
			}
		}
		return nil
	})

	refs, brick, _ := newMemRefStoreWithLog(object.SHA1)
	head := reference.MustNewName("HEAD")
	checkedOut := reference.MustNewName("refs/heads/checked-out")
	corruptRef := reference.MustNewName("refs/heads/corrupt-ref")
	brick.setDirect(checkedOut, c1.ID())
	brick.setSymbolic(head, checkedOut)
	brick.setBroken(corruptRef.String(), "corrupt stored payload")

	validatedRefs := refs.(reference.ValidatorBindable).WithValidator(objCheckingBaseVal)

	var pubDeny bool
	reg := &memWorktreeRegistry{}
	repo, err := repository.New(promStore, validatedRefs, repository.Options{
		Object:         repository.ObjectOptions{PromisorFetcher: fetcher},
		Registry:       reg,
		TargetKindRule: branchCommitKindRule,
		ReferenceValidator: reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
			if pubDeny {
				return errors.New("denied")
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	reg.main = mustOpenWorktree(repo.Objects(), repo.References(), "", "/repo", nil, nil)

	// 1. Object-reading baseVal MUST NOT read object.Store on a cancelled ctx!
	baseMem.readErr = errors.New("object.Store read on cancelled ctx")
	if _, err := repo.References().Update(cancelledCtx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/new"), New: reference.SetDirect(c1.ID())}},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Update with object-reading baseVal = %v, want context.Canceled", err)
	}
	if objReadsInBaseVal != 0 {
		t.Fatalf("baseVal read objects %d times on cancelled ctx, want 0", objReadsInBaseVal)
	}
	baseMem.readErr = nil

	// 2. Object-reading baseVal MUST NOT preempt UnheldTarget, CheckedOutBranch, or FetchOnMiss on !partial batches!
	unheldID := sampleID(object.SHA1, 0xdd)
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/unheld"), New: reference.SetDirect(unheldID)}},
	}); !errors.Is(err, repository.ErrUnheldTarget) {
		t.Fatalf("unheld target with object-reading baseVal = %v, want ErrUnheldTarget", err)
	}
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/blob-target"), New: reference.SetDirect(blob.ID())},
			{Name: checkedOut, New: reference.SetDirect(c2.ID())},
		},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("CheckedOutBranch with object-reading baseVal = %v, want ErrCheckedOutBranch", err)
	}
	if _, err := repo.References().Update(repository.WithFetchOnMiss(ctx), reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/from-prom"), New: reference.SetDirect(promCommit.ID())}},
	}); err != nil {
		t.Fatalf("FetchOnMiss with object-reading baseVal failed: %v", err)
	}

	// 3. Corrupt stored ref in u0 (Tier 5 ErrCorrupt) MUST NOT preempt ReferenceValidator, UnheldTarget,
	//    CheckedOutBranch, or Tier 1 TargetKindRule, and reports ErrCorrupt when all earlier tiers pass!
	pubDeny = true
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: corruptRef, New: reference.SetDirect(c1.ID())},
			{Name: reference.MustNewName("refs/heads/ok"), New: reference.SetDirect(c1.ID())},
		},
	}); !errors.Is(err, repository.ErrPublicationDenied) {
		t.Fatalf("corrupt u0 vs ReferenceValidator = %v, want ErrPublicationDenied", err)
	}
	pubDeny = false

	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: corruptRef, New: reference.SetDirect(c1.ID())},
			{Name: reference.MustNewName("refs/heads/unheld2"), New: reference.SetDirect(unheldID)},
		},
	}); !errors.Is(err, repository.ErrUnheldTarget) {
		t.Fatalf("corrupt u0 vs UnheldTarget = %v, want ErrUnheldTarget", err)
	}

	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: corruptRef, New: reference.SetDirect(c1.ID())},
			{Name: checkedOut, New: reference.SetDirect(c2.ID())},
		},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("corrupt u0 vs CheckedOutBranch = %v, want ErrCheckedOutBranch", err)
	}

	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: corruptRef, New: reference.SetDirect(c1.ID())},
			{Name: reference.MustNewName("refs/heads/blob-b"), New: reference.SetDirect(blob.ID())},
		},
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("corrupt u0 vs TargetKindRule = %v, want Tier 1 ErrInvalidNewValue", err)
	}

	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: corruptRef, Old: reference.ExpectID(c1.ID()), New: reference.SetDirect(c2.ID())},
		},
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("corrupt u0 alone = %v, want Tier 5 ErrCorrupt", err)
	}
}
