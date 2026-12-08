package partition_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
)

func TestPartitionPureStoreCapabilityInterceptionAndInvalidFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	isPriv := pattern.Func(func(s string) bool {
		return s == "HEAD" || strings.HasPrefix(s, "refs/worktree/")
	})

	purePart := partition.New(newMemLeaf(object.SHA1), partition.Options{
		Private:      newMemLeaf(object.SHA1),
		PrivateNames: isPriv,
	})
	if _, ok := reference.UnwrapAs[reflog.BatchUpdater](purePart); ok {
		t.Fatal("pure partition.Store should not expose reflog.BatchUpdater")
	}
	if _, ok := reference.UnwrapAs[reflog.HistoryReader](purePart); ok {
		t.Fatal("pure partition.Store should not expose reflog.HistoryReader")
	}
	if _, ok := reference.UnwrapAs[reference.ObjectIndexReader](purePart); ok {
		t.Fatal("pure partition.Store should not expose reference.ObjectIndexReader")
	}
	if _, ok := reference.UnwrapAs[reference.ExtraRootSource](purePart); ok {
		t.Fatal("pure partition.Store should not expose reference.ExtraRootSource")
	}
	if _, ok := reference.UnwrapAs[reference.PeeledScanner](purePart); ok {
		t.Fatal("pure partition.Store without PeeledScanner children should not expose reference.PeeledScanner")
	}

	// reflog.Update without Log payloads falls back cleanly to pure Update.
	if _, err := reflog.Update(ctx, purePart, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
			{Name: main, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("reflog.Update without logs on pure partition: %v", err)
	}

	// reflog.NewRootSource and reference.Migrate / reflog.Migrate(DropHistory: true) succeed on pure partition.Store,
	// while reflog.Migrate(DropHistory: false) fails up-front at UnwrapAs[HistoryReader] before mutating dst.
	roots, err := reflog.NewRootSource(purePart).Roots(ctx)
	if err != nil || !slices.Equal(roots, []object.ID{c1}) {
		t.Fatalf("NewRootSource(purePart).Roots = (%v, %v), want [%s]", roots, err, c1)
	}
	dstLeaf := newMemLeaf(object.SHA1)
	if err := reflog.Migrate(ctx, purePart, dstLeaf, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("reflog.Migrate(DropHistory: false) from purePart = %v, want ErrCapabilityUnavailable", err)
	}
	if err := reflog.Migrate(ctx, purePart, dstLeaf, reflog.MigrateOptions{DropHistory: true}); err != nil {
		t.Fatalf("reflog.Migrate(DropHistory: true) from purePart: %v", err)
	}

	// Invalid operand name on cancelled context returns ErrInvalidName before ctx.Err() or Callback.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	called := false
	_, err = purePart.Update(cancelledCtx, reference.Batch{
		Updates: []reference.Update{{Name: reference.RawName("bad\nname"), New: reference.SetDirect(c1)}},
		Callback: reference.TransactionHookFunc(func(context.Context, reference.TransactionEvent) error {
			called = true
			return nil
		}),
	})
	if !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("purePart.Update(cancelled, bad\\nname) = %v, want ErrInvalidName", err)
	}
	if called {
		t.Fatal("Callback invoked before invalid operand name rejection")
	}
}

func TestPartitionConditionalPeeledScannerAndPhysicalViewProvider(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tagID := mustID(t, object.SHA1, 'a')
	commitID := mustID(t, object.SHA1, 'b')
	peeledVal, err := reference.NewDirectPeeled(tagID, commitID)
	if err != nil {
		t.Fatalf("NewDirectPeeled: %v", err)
	}
	isPriv := pattern.Func(func(s string) bool {
		return s == "HEAD" || strings.HasPrefix(s, "refs/worktree/")
	})

	privPeeled := &peeledNonBindableLeaf{
		format: object.SHA1,
		unpeel: map[string]reference.Value{
			"refs/worktree/tag": reference.MustDirect(tagID),
			"refs/tags/ignored": reference.MustDirect(tagID),
		},
		peeled: map[string]reference.Value{
			"refs/worktree/tag": peeledVal,
			"refs/tags/ignored": peeledVal,
		},
	}
	sharedPeeled := &peeledNonBindableLeaf{
		format: object.SHA1,
		unpeel: map[string]reference.Value{
			"FOO":               reference.MustDirect(tagID),
			"refs/tags/v1":      reference.MustDirect(tagID),
			"refs/worktree/tag": reference.MustDirect(tagID),
		},
		peeled: map[string]reference.Value{
			"FOO":               peeledVal,
			"refs/tags/v1":      peeledVal,
			"refs/worktree/tag": reference.MustDirect(tagID),
		},
	}

	// Asymmetric: private supports PeeledScanner, shared does not -> not exposed.
	asym := partition.New(newMemLeaf(object.SHA1), partition.Options{
		Private:      privPeeled,
		PrivateNames: isPriv,
	})
	if _, ok := reference.UnwrapAs[reference.PeeledScanner](asym); ok {
		t.Fatal("partition with asymmetric PeeledScanner support must not expose PeeledScanner")
	}

	// Both support PeeledScanner: merges private + shared in unsigned-byte Name order,
	// preserves PeeledID, and enforces Validator on non-ValidatorBindable leaves.
	denyFoo := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup && req.OriginalName.String() == "FOO" {
			return &reference.InvalidNameError{Name: "FOO", Reason: "denied"}
		}
		return nil
	})
	both := partition.New(sharedPeeled, partition.Options{
		Private:      privPeeled,
		PrivateNames: isPriv,
		Validator:    denyFoo,
	})
	ps, ok := reference.UnwrapAs[reference.PeeledScanner](both)
	if !ok {
		t.Fatal("partition with PeeledScanner children must expose reference.PeeledScanner")
	}
	var got []reference.Ref
	if err := ps.EachPeeled(ctx, "", func(r reference.Ref) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("EachPeeled: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("EachPeeled count = %d, want 3: %+v", len(got), got)
	}
	if !got[0].Broken || got[0].Name != "FOO" {
		t.Fatalf("got[0] = %+v, want Broken FOO", got[0])
	}
	if got[1].Name != "refs/tags/v1" || got[2].Name != "refs/worktree/tag" {
		t.Fatalf("merged order = [%s, %s], want [refs/tags/v1, refs/worktree/tag]", got[1].Name, got[2].Name)
	}
	for _, r := range got[1:] {
		if pID, hasP := r.Value.PeeledID(); !hasP || pID != commitID {
			t.Fatalf("%s PeeledID = (%s, %v), want (%s, true)", r.Name, pID, hasP, commitID)
		}
	}

	// PhysicalViewProvider & PhysicalViewSpec unwrapping through StoreDecorator.
	privLeaf := newMinimalNoPropsLeaf(object.SHA1)
	sharedLeaf := newMinimalNoPropsLeaf(object.SHA1)
	pvpStore := &stubPhysicalViewStore{
		minimalNoPropsLeaf: privLeaf,
		spec: partition.PhysicalViewSpec{
			Private:           privLeaf,
			Shared:            sharedLeaf,
			QualifyPrivate:    func(rel string) string { return "worktrees/wt1/" + rel },
			PrivateStackLabel: "worktrees/wt1/reftable",
			SharedUnexamined:  "<common>",
		},
	}
	decorated := &reference.StoreDecorator{Base: pvpStore}
	pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](decorated)
	if !ok {
		t.Fatal("UnwrapAs[partition.PhysicalViewProvider] = false, want true")
	}
	spec := pvp.PhysicalViewSpec()
	if spec.Private != privLeaf || spec.Shared != sharedLeaf || spec.PrivateStackLabel != "worktrees/wt1/reftable" || spec.SharedUnexamined != "<common>" || spec.QualifyPrivate("HEAD") != "worktrees/wt1/HEAD" {
		t.Fatalf("PhysicalViewSpec = %+v", spec)
	}
}

func TestPartitionPartialReflogCapabilityAccuracy(t *testing.T) {
	t.Parallel()
	isPriv := pattern.Func(func(s string) bool {
		return s == "HEAD" || strings.HasPrefix(s, "refs/worktree/")
	})

	// 1. PropertyReporter is NOT advertised when shared lacks it even if private supports it.
	privWithProps := newNonBindablePartitionLeaf(object.SHA1, reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})
	partAsymProps := partition.New(newMemLeaf(object.SHA1), partition.Options{
		Private:      privWithProps,
		PrivateNames: isPriv,
	})
	if _, ok := reference.UnwrapAs[reflog.PropertyReporter](partAsymProps); ok {
		t.Fatal("partition with non-reflog shared store must not advertise reflog.PropertyReporter")
	}

	// 2. RetentionNone on private propagates into combined ReflogProperties().
	privNone := newNonBindablePartitionLeaf(object.SHA1, reflog.Properties{Retention: reflog.RetentionNone})
	sharedRetain := newNonBindablePartitionLeaf(object.SHA1, reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})
	partMixedRetention := partition.New(sharedRetain, partition.Options{
		Private:      privNone,
		PrivateNames: isPriv,
	})
	pr, ok := reference.UnwrapAs[reflog.PropertyReporter](partMixedRetention)
	if !ok || pr.ReflogProperties().Retention != reflog.RetentionNone {
		t.Fatalf("mixed retention ReflogProperties = (%+v, %v), want RetentionNone", pr, ok)
	}

	// 3. Multi-partition BatchUpdater requires Appender, and multi-partition Transferrer requires Reader/Checker/Importer/Deleter.
	partPartial := partition.New(&partialReflogLeaf{memLeafStore: newMemLeaf(object.SHA1)}, partition.Options{
		Private:      &partialReflogLeaf{memLeafStore: newMemLeaf(object.SHA1)},
		PrivateNames: isPriv,
	})
	if _, ok := reference.UnwrapAs[reflog.BatchUpdater](partPartial); ok {
		t.Fatal("multi-partition without Appender must not advertise reflog.BatchUpdater")
	}
	if _, ok := reference.UnwrapAs[reflog.Transferrer](partPartial); ok {
		t.Fatal("multi-partition without Reader/Checker/Importer/Deleter must not advertise reflog.Transferrer")
	}
}
