package reference_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func TestCheckedOutContextHelpersAndSourceFunc(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mainRef := reference.MustNewName("refs/heads/main")
	otherRef := reference.MustNewName("refs/heads/other")

	if reference.AllowCheckedOut(ctx) || reference.AllowCheckedOutRef(ctx, mainRef) || reference.AllowCheckedOutRef(ctx, reference.Name{}) {
		t.Fatal("fresh context must not allow checked-out overrides")
	}

	// Empty or zero-only WithAllowCheckedOutRefs leaves context unchanged.
	sameCtx := reference.WithAllowCheckedOutRefs(ctx)
	if reference.AllowCheckedOutRef(sameCtx, mainRef) {
		t.Fatal("empty WithAllowCheckedOutRefs must not allow main")
	}
	zeroOnlyCtx := reference.WithAllowCheckedOutRefs(ctx, reference.Name{})
	if reference.AllowCheckedOutRef(zeroOnlyCtx, mainRef) {
		t.Fatal("zero-only WithAllowCheckedOutRefs must not allow main")
	}

	// Scoped override merges cleanly without leaking to unexempted refs.
	scoped := reference.WithAllowCheckedOutRefs(ctx, mainRef)
	scoped2 := reference.WithAllowCheckedOutRefs(scoped, mainRef, otherRef)
	if !reference.AllowCheckedOutRef(scoped, mainRef) || reference.AllowCheckedOutRef(scoped, otherRef) {
		t.Fatal("scoped WithAllowCheckedOutRefs leaked to otherRef")
	}
	if !reference.AllowCheckedOutRef(scoped2, mainRef) || !reference.AllowCheckedOutRef(scoped2, otherRef) {
		t.Fatal("merged WithAllowCheckedOutRefs did not preserve both refs")
	}

	// Global override matches every non-zero and zero name via AllowCheckedOut.
	allCtx := reference.WithAllowCheckedOut(ctx)
	if !reference.AllowCheckedOut(allCtx) || !reference.AllowCheckedOutRef(allCtx, mainRef) || !reference.AllowCheckedOutRef(allCtx, otherRef) {
		t.Fatal("WithAllowCheckedOut must authorize all refs")
	}

	// Nil CheckedOutWorktreeSourceFunc returns (nil, nil), honors cancellation, and panics on nil ctx.
	var nilSrc reference.CheckedOutWorktreeSourceFunc
	if wts, err := nilSrc.CheckedOutWorktrees(ctx); err != nil || len(wts) != 0 {
		t.Fatalf("nil CheckedOutWorktreeSourceFunc = (%v, %v), want (nil, nil)", wts, err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := nilSrc.CheckedOutWorktrees(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled CheckedOutWorktreeSourceFunc err = %v, want context.Canceled", err)
	}

	errBoom := errors.New("boom")
	src := reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
		return []reference.CheckedOutWorktree{{ID: "main", Path: "/repo", HeadRef: reference.MustNewName("HEAD")}}, nil
	})
	wts, err := src.CheckedOutWorktrees(ctx)
	if err != nil || len(wts) != 1 || wts[0].ID != "main" || wts[0].Path != "/repo" || wts[0].HeadRef.String() != "HEAD" {
		t.Fatalf("CheckedOutWorktreeSourceFunc = (%+v, %v)", wts, err)
	}
	errSrc := reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
		return nil, errBoom
	})
	if _, err := errSrc.CheckedOutWorktrees(ctx); !errors.Is(err, errBoom) {
		t.Fatalf("error CheckedOutWorktreeSourceFunc = %v, want %v", err, errBoom)
	}

	// TargetKindRule smoke check.
	var rule reference.TargetKindRule = func(n reference.Name) (object.Kind, bool) {
		return object.KindCommit, n == mainRef
	}
	if k, ok := rule(mainRef); !ok || k != object.KindCommit {
		t.Fatalf("TargetKindRule(main) = (%v, %v)", k, ok)
	}

	// CollectCheckedOutTargets walks read-only reference.Source (no Updater required),
	// resolves multi-hop symbolic HEAD chains, and stops cleanly on cycles.
	ro := &readOnlyRefSource{
		format: object.SHA1,
		id:     reference.NewStoreID(),
		refs: []reference.Ref{
			{Name: "HEAD", Value: reference.MustSymbolic(reference.MustNewName("refs/heads/alias"))},
			{Name: "refs/heads/alias", Value: reference.MustSymbolic(mainRef)},
			{Name: "worktrees/cyc/HEAD", Value: reference.MustSymbolic(reference.MustNewName("refs/heads/cyc-a"))},
			{Name: "refs/heads/cyc-a", Value: reference.MustSymbolic(reference.MustNewName("worktrees/cyc/HEAD"))},
		},
	}
	targets, err := reference.CollectCheckedOutTargets(ctx, reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
		return []reference.CheckedOutWorktree{
			{ID: "main", Path: "/repo", HeadRef: reference.MustNewName("HEAD"), References: ro},
			{ID: "cyc", Path: "/wt/cyc", HeadRef: reference.MustNewName("worktrees/cyc/HEAD"), References: ro},
			{ID: "empty", Path: "/wt/empty"},
		}, nil
	}))
	if err != nil {
		t.Fatalf("CollectCheckedOutTargets: %v", err)
	}
	var gotNames []string
	for _, tgt := range targets {
		gotNames = append(gotNames, tgt.WorktreeID+":"+tgt.Name.String())
	}
	wantNames := []string{
		"main:HEAD",
		"main:refs/heads/alias",
		"main:refs/heads/main",
		"cyc:worktrees/cyc/HEAD",
		"cyc:refs/heads/cyc-a",
	}
	if len(gotNames) != len(wantNames) {
		t.Fatalf("CollectCheckedOutTargets = %v, want %v", gotNames, wantNames)
	}
	for i := range wantNames {
		if gotNames[i] != wantNames[i] {
			t.Fatalf("CollectCheckedOutTargets[%d] = %q, want %q (all=%v)", i, gotNames[i], wantNames[i], gotNames)
		}
	}

	// Cancellation during HEAD symbolic-chain lookup must propagate rather than returning partial targets.
	cancelDuringLookup := &cancelingRefSource{
		readOnlyRefSource: ro,
		cancelErr:         context.Canceled,
	}
	if _, err := reference.CollectCheckedOutTargets(ctx, reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
		return []reference.CheckedOutWorktree{
			{ID: "main", Path: "/repo", HeadRef: reference.MustNewName("HEAD"), References: cancelDuringLookup},
		}, nil
	})); !errors.Is(err, context.Canceled) {
		t.Fatalf("CollectCheckedOutTargets(lookup canceled) = %v, want context.Canceled", err)
	}

	// Storage/I/O errors during HEAD lookup propagate rather than failing open;
	// ErrNotExist (unborn) and ErrCorrupt (broken symref) terminate the chain cleanly.
	ioFailure := &cancelingRefSource{
		readOnlyRefSource: ro,
		cancelErr:         &reference.StorageFailureError{Path: "HEAD", Op: "read", Err: errors.New("disk I/O failure")},
	}
	if _, err := reference.CollectCheckedOutTargets(ctx, reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
		return []reference.CheckedOutWorktree{
			{ID: "main", Path: "/repo", HeadRef: reference.MustNewName("HEAD"), References: ioFailure},
		}, nil
	})); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("CollectCheckedOutTargets(storage failure) = %v, want ErrStorageFailure", err)
	}
	unbornSrc := &cancelingRefSource{
		readOnlyRefSource: ro,
		cancelErr:         &reference.NotExistError{Name: reference.MustNewName("HEAD")},
	}
	if gotUnborn, err := reference.CollectCheckedOutTargets(ctx, reference.CheckedOutWorktreeSourceFunc(func(context.Context) ([]reference.CheckedOutWorktree, error) {
		return []reference.CheckedOutWorktree{
			{ID: "main", Path: "/repo", HeadRef: reference.MustNewName("HEAD"), References: unbornSrc},
		}, nil
	})); err != nil || len(gotUnborn) != 1 {
		t.Fatalf("CollectCheckedOutTargets(ErrNotExist) = (%v, %v), want 1 HEAD slot", gotUnborn, err)
	}

	// Nil context panics across all helpers.
	for _, fn := range []func(){
		func() { _ = reference.WithAllowCheckedOut(nil) },
		func() { _ = reference.AllowCheckedOut(nil) },
		func() { _ = reference.WithAllowCheckedOutRefs(nil, mainRef) },
		func() { _ = reference.AllowCheckedOutRef(nil, mainRef) },
		func() { _, _ = nilSrc.CheckedOutWorktrees(nil) },
		func() { _, _ = reference.CollectCheckedOutTargets(nil, nilSrc) },
	} {
		didPanic := false
		func() {
			defer func() {
				if recover() != nil {
					didPanic = true
				}
			}()
			fn()
		}()
		if !didPanic {
			t.Fatal("expected nil context panic")
		}
	}
}

type cancelingRefSource struct {
	*readOnlyRefSource
	cancelErr error
}

func (s *cancelingRefSource) Lookup(_ context.Context, _ reference.Name) (reference.Value, error) {
	return reference.Value{}, s.cancelErr
}
