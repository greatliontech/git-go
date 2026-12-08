package submodule_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type narrowObjReader struct {
	base object.Reader
}

func (r narrowObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.base.Object(ctx, id)
}

type narrowRefReader struct {
	base reference.Reader
}

func (r narrowRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return r.base.Lookup(ctx, name)
}

func TestEnumsTargetConstructorsAndAdapterGuards(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-choice",
		"REQ-submodule-relation",
		"REQ-submodule-command-inputs",
		"REQ-submodule-lifecycle-inputs",
		"REQ-submodule-outcomes",
		"REQ-submodule-truthful",
		"REQ-submodule-kinds",
	)

	ctx := context.Background()

	// 1. CommitRelation, DeclarationSource, EventKind, StepStatus enums.
	if submodule.CommitRelation(0).Valid() || submodule.CommitRelation(0).String() != "unset" {
		t.Fatalf("zero CommitRelation should be invalid/unset")
	}
	for _, rel := range []submodule.CommitRelation{
		submodule.RelationConflicted,
		submodule.RelationUninitialized,
		submodule.RelationRecordedMatch,
		submodule.RelationCheckoutMismatch,
	} {
		if !rel.Valid() || rel.String() == "" {
			t.Fatalf("expected valid CommitRelation %v", rel)
		}
	}
	if submodule.CommitRelation(99).Valid() {
		t.Fatalf("expected invalid out-of-range CommitRelation")
	}

	for _, src := range []submodule.DeclarationSource{
		submodule.SourceAuto,
		submodule.SourceWorkspace,
		submodule.SourceIndex,
		submodule.SourceTree,
	} {
		if !src.Valid() || src.String() == "" {
			t.Fatalf("expected valid DeclarationSource %v", src)
		}
	}
	if submodule.DeclarationSource(99).Valid() {
		t.Fatalf("expected invalid DeclarationSource(99)")
	}

	for _, ek := range []submodule.EventKind{
		submodule.EventStepStart,
		submodule.EventStepDone,
		submodule.EventNotice,
	} {
		if !ek.Valid() || ek.String() == "unknown" {
			t.Fatalf("expected valid EventKind %v", ek)
		}
	}
	if submodule.EventKind(0).Valid() {
		t.Fatalf("expected EventKind(0) invalid")
	}

	for _, ss := range []submodule.StepStatus{
		submodule.StepApplied,
		submodule.StepFailed,
		submodule.StepUnattempted,
	} {
		if !ss.Valid() || ss.String() == "" {
			t.Fatalf("expected valid StepStatus %v", ss)
		}
	}
	if submodule.StepStatus(0).Valid() {
		t.Fatalf("expected StepStatus(0) invalid")
	}

	if !(submodule.Entry{Declared: false}).Undeclared() || (submodule.Entry{Declared: true}).Undeclared() {
		t.Fatalf("Entry.Undeclared() must equal !Declared")
	}

	_ = submodule.DefaultSetURLOptions()
	_ = submodule.DefaultSetBranchOptions()

	// 2. Nil / hash-format mismatch constructor validation.
	if _, err := submodule.ForWorktree(nil); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrLifecycleRefused", err)
	}

	objs1, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs1, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	objs256, storeErr3 := objmem.New(object.SHA256, objmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("objmem.New: %v", storeErr3)
	}
	emptyTree1, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyTree256, err := object.NewTree(ctx, object.SHA256, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := submodule.ForTree(nil, refs1, emptyTree1); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForTree(nil objs) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := submodule.ForTree(objs1, nil, emptyTree1); err == nil {
		t.Fatalf("ForTree(nil refs) expected error")
	}
	if _, err := submodule.ForTree(objs1, refs1, nil); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("ForTree(nil tree) = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.ForTree(objs1, refs1, emptyTree256); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("ForTree(format mismatch) = %v, want ErrInconsistentParts", err)
	}

	idx1 := index.New(object.SHA1)
	idx256 := index.New(object.SHA256)
	if _, err := submodule.ForIndex(nil, refs1, index.NewReader(idx1)); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForIndex(nil objs) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := submodule.ForIndex(objs1, refs1, nil); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("ForIndex(nil idx) = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.ForIndex(objs256, refs1, index.NewReader(idx256)); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("ForIndex(format mismatch) = %v, want ErrInconsistentParts", err)
	}

	if _, err := submodule.ForRepository(nil); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("ForRepository(nil) = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.ForStores(nil, refs1, object.SHA1); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(nil objs) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := submodule.ForStores(objs1, nil, object.SHA1); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("ForStores(nil refs) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := submodule.ForStores(objs1, refs1, object.Format(99)); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("ForStores(invalid format) = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.ForStores(objs1, refs1, object.SHA256); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("ForStores(format mismatch) = %v, want ErrInconsistentParts", err)
	}

	assembledRepo, err := repository.New(objs1, refs1, repository.Options{
		ImplicitHead: reference.MustNewName("refs/heads/custom"),
	})
	if err != nil {
		t.Fatalf("repository.New: %v", err)
	}
	repoTarget, err := submodule.ForRepository(assembledRepo)
	if err != nil {
		t.Fatalf("ForRepository(assembledRepo): %v", err)
	}
	if repoTarget.HeadRef().String() != "refs/heads/custom" {
		t.Fatalf("ForRepository HeadRef() = %q, want refs/heads/custom", repoTarget.HeadRef())
	}
	if entries, err := submodule.List(ctx, repoTarget, submodule.DefaultListOptions()); err != nil || len(entries) != 0 {
		t.Fatalf("List(ForRepository unborn) = (%v, %v), want empty", entries, err)
	}

	storesTarget, err := submodule.ForStores(narrowObjReader{base: objs1}, narrowRefReader{base: refs1}, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(narrow readers): %v", err)
	}
	if _, err := submodule.List(ctx, storesTarget.WithTree(emptyTree256), submodule.DefaultListOptions()); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("List(WithTree format mismatch) = %v, want ErrInconsistentParts", err)
	}
	if _, err := submodule.List(ctx, storesTarget.WithIndex(index.NewReader(idx256)), submodule.DefaultListOptions()); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("List(WithIndex format mismatch) = %v, want ErrInconsistentParts", err)
	}
	if entries, err := submodule.List(ctx, storesTarget.WithTree(emptyTree1), submodule.DefaultListOptions()); err != nil || len(entries) != 0 {
		t.Fatalf("List(WithTree emptyTree1) = (%v, %v), want empty", entries, err)
	}

	validIdxTarget, err := submodule.ForIndex(narrowObjReader{base: objs1}, narrowRefReader{base: refs1}, index.NewReader(idx1.Clone()))
	if err != nil {
		t.Fatalf("ForIndex(narrow readers): %v", err)
	}
	if _, err := submodule.ForTree(narrowObjReader{base: objs1}, narrowRefReader{base: refs1}, emptyTree1); err != nil {
		t.Fatalf("ForTree(narrow readers): %v", err)
	}
	// Typed-nil `*Func` adapters normalize cleanly without reflect, and cloned snapshot stays isolated.
	validIdxTarget = validIdxTarget.
		WithResolver(submodule.ResolverFunc(nil)).
		WithCloner(submodule.ClonerFunc(nil)).
		WithCommandRunner(submodule.CommandRunnerFunc(nil)).
		WithEvents(submodule.EventSinkFunc(nil)).
		WithLockWaitBound(250 * time.Millisecond).
		WithCaseFold(true)

	// Mutating idx1 after cloning into NewReader must NOT mutate validIdxTarget's snapshot.
	subID1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err := idx1.Set(index.Entry{Path: "late", Mode: object.ModeGitlink, ID: subID1, Stage: index.StageMerged}); err != nil {
		t.Fatal(err)
	}

	entries, err := submodule.List(ctx, validIdxTarget, submodule.DefaultListOptions())
	if err != nil || len(entries) != 0 {
		t.Fatalf("List(cloned empty index) = (%v, %v), want empty", entries, err)
	}

	// Negative LockWaitBound is rejected up front.
	negWaitTarget := validIdxTarget.WithLockWaitBound(-time.Millisecond)
	if _, err := submodule.List(ctx, negWaitTarget, submodule.DefaultListOptions()); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("List(negative LockWaitBound) = %v, want ErrLifecycleRefused", err)
	}

	// 3. Nil adapter guards.
	var nilChildOpener submodule.ChildConfigOpenerFunc
	if nilChildOpener.OpenChildConfig("/common", "/git") != nil {
		t.Fatalf("nil ChildConfigOpenerFunc must return nil")
	}
	var nilRunner submodule.CommandRunnerFunc
	if err := nilRunner.RunUpdateCommand(ctx, "sub", "sub", "/tmp", "true", "00"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil CommandRunnerFunc = %v, want ErrCapabilityUnavailable", err)
	}
	var nilSink submodule.EventSinkFunc
	nilSink.OnEvent(ctx, submodule.Event{Kind: submodule.EventNotice})

	var zeroTarget submodule.Target
	if _, err := submodule.List(ctx, zeroTarget, submodule.DefaultListOptions()); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("List(zero Target) = %v, want ErrLifecycleRefused", err)
	}
	if zeroTarget.HeadRef().String() != "HEAD" {
		t.Fatalf("zero Target.HeadRef() = %q, want HEAD", zeroTarget.HeadRef())
	}

	// 4. `WithHeadRef` & `HeadRef` on ForIndex / ForWorktree: normalizes zero to `"HEAD"` and detaches worktree on mismatch!
	wtHead := reference.MustNewName("worktrees/wt1/HEAD")
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs1)
	if err != nil {
		t.Fatal(err)
	}
	wtIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.OpenWithOptions(objs1, refs1, ws, wtIdx, worktree.Options{
		ID:      "wt1",
		HeadRef: wtHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	wtTarget, err := submodule.ForWorktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	if wtTarget.HeadRef() != wtHead {
		t.Fatalf("ForWorktree HeadRef() = %q, want %q", wtTarget.HeadRef(), wtHead)
	}
	// Resetting WithHeadRef(zero) on custom-head worktree normalizes to `"HEAD"` and detaches worktree so worktree-requiring ops refuse!
	resetWT := wtTarget.WithHeadRef(reference.Name{})
	if resetWT.HeadRef().String() != "HEAD" {
		t.Fatalf("WithHeadRef(zero) HeadRef() = %q, want HEAD", resetWT.HeadRef())
	}
	if _, err := submodule.Sync(ctx, resetWT, submodule.DefaultSyncOptions()); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Sync(detached WithHeadRef target) = %v, want ErrLifecycleRefused", err)
	}
	// Read-only List still works on the detached target!
	if _, err := submodule.List(ctx, resetWT, submodule.DefaultListOptions()); err != nil {
		t.Fatalf("List(detached WithHeadRef target): %v", err)
	}
}

func TestTargetIndexPathspecSelectionProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-command-selection",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs, storeErr4 := objmem.New(object.SHA1, objmem.DefaultOptions())
		if storeErr4 != nil {
			rt.Fatalf("objmem.New: %v", storeErr4)
		}
		refs, storeErr5 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr5 != nil {
			rt.Fatalf("refmem.New: %v", storeErr5)
		}
		idx := index.New(object.SHA1)

		subID, err := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
		if err != nil {
			rt.Fatal(err)
		}
		count := rapid.IntRange(1, 5).Draw(rt, "count")
		paths := make([]string, 0, count)
		for i := range count {
			dir := rapid.SampledFrom([]string{"libs", "plugins", "tools"}).Draw(rt, "dir")
			leaf := rapid.StringMatching(`[a-z]{2,5}`).Draw(rt, "leaf")
			p := dir + "/" + leaf + string(rune('a'+i))
			paths = append(paths, p)
			if sErr := idx.Set(index.Entry{
				Path:  p,
				Mode:  object.ModeGitlink,
				ID:    subID,
				Stage: index.StageMerged,
			}); sErr != nil {
				rt.Fatal(sErr)
			}
		}

		tgt, err := submodule.ForIndex(objs, refs, index.NewReader(idx))
		if err != nil {
			rt.Fatal(err)
		}

		// Selecting an exact present path returns exactly that entry.
		pick := paths[rapid.IntRange(0, len(paths)-1).Draw(rt, "pick")]
		stOpts := submodule.DefaultStatusOptions()
		stOpts.Paths = []string{pick}
		recs, err := submodule.Status(ctx, tgt, stOpts)
		if err != nil {
			rt.Fatalf("Status(%q): %v", pick, err)
		}
		if len(recs) != 1 || recs[0].Path != pick {
			rt.Fatalf("Status(%q) returned %+v", pick, recs)
		}

		// Selecting a non-existent pathspec fails as submodule lifecycle refused.
		stOpts.Paths = []string{"nonexistent/submodule"}
		if _, err := submodule.Status(ctx, tgt, stOpts); !errors.Is(err, rulesub.ErrLifecycleRefused) {
			rt.Fatalf("Status(unmatched) = %v, want ErrLifecycleRefused", err)
		}
	})
}
