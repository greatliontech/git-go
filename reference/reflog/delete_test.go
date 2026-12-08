package reflog_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

func TestRewriteRetainedHistoryAndPlanDelete(t *testing.T) {
	t.Parallel()
	idA := mustID(t, object.SHA1, 'a')
	idB := mustID(t, object.SHA1, 'b')
	idC := mustID(t, object.SHA1, 'c')
	name := reference.MustNewName("refs/heads/main")
	ident := object.Identity{
		Name:  "Tester",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	entries := []reflog.Entry{
		{OldID: idB, NewID: idC, Committer: ident, Message: "second"},
		{OldID: idA, NewID: idB, Committer: ident, Message: "first"},
	}
	rewritten := reflog.RewriteRetainedHistory(entries[:1], idA)
	if len(rewritten) != 1 || rewritten[0].OldID != idA || rewritten[0].NewID != idC {
		t.Fatalf("RewriteRetainedHistory = %+v", rewritten)
	}

	plan, err := reflog.PlanDelete(
		object.SHA1,
		reflog.DeleteRequest{
			Name:      name,
			Predicate: func(ordinal int, _ reflog.Entry) bool { return ordinal == 1 },
			Rewrite:   true,
		},
		reference.SnapshotEntry{Value: reference.MustDirect(idC)},
		true,
		entries,
		true,
		func(_ reflog.Entry) object.ID { return idA },
		nil,
	)
	if err != nil || len(plan.Retained) != 1 || plan.Retained[0].OldID != idA {
		t.Fatalf("PlanDelete = (%+v, %v)", plan, err)
	}
	if err := reflog.ValidateDeleteRequest(reflog.DeleteRequest{Name: name, DeleteRef: true}, nil); !errors.Is(err, reflog.ErrInvalidHistoryOp) {
		t.Fatalf("ValidateDeleteRequest(DeleteRef without RemoveAll) = %v, want ErrInvalidHistoryOp", err)
	}
	if err := reflog.ValidateDeleteRequest(reflog.DeleteRequest{
		Name:            name,
		RemoveAll:       true,
		ExpectedHistory: reflog.ExpectEntries(entries),
	}, nil); err != nil {
		t.Fatalf("ValidateDeleteRequest(RemoveAll + ExpectedHistory) = %v, want nil", err)
	}
	// Concurrent tip + history mutation reports ErrHistorySelectionChanged ahead of ErrWrongOldValue.
	expB := reference.ExpectID(idB)
	if _, err := reflog.PlanDelete(
		object.SHA1,
		reflog.DeleteRequest{
			Name:            name,
			RemoveAll:       true,
			ExpectedRef:     expB,
			ExpectedHistory: reflog.ExpectEntries(entries[1:]),
		},
		reference.SnapshotEntry{Value: reference.MustDirect(idC)},
		true,
		entries,
		true,
		nil,
		nil,
	); !errors.Is(err, reflog.ErrHistorySelectionChanged) {
		t.Fatalf("PlanDelete(concurrent tip+history change) = %v, want ErrHistorySelectionChanged", err)
	}

	// DeleteHistoryValidated inspects effective broken stored symrefs and scrubs forbidden values.
	ctx := context.Background()
	base := newSimplePureStore(object.SHA1)
	head := reference.MustNewName("HEAD")
	foo := reference.MustNewName("FOO")
	_ = reference.Apply(ctx, base, reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(foo)})
	backend := newStubBackend(reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})
	attached := reflog.Attach(base, backend)
	ls, _ := reference.UnwrapAs[reflog.Store](attached)
	_ = ls.AppendHistory(ctx, reflog.AppendRequest{Name: head, NewID: idA, Committer: ident, Message: "init"})

	denyFoo := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpStoredTarget && !strings.HasPrefix(req.StoredTarget, "refs/") {
			return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "must start with refs/"}
		}
		return nil
	})
	expA := reference.ExpectID(idA)
	if _, err := reflog.DeleteHistoryValidated(ctx, object.SHA1, base, ls, denyFoo, reflog.DeleteRequest{
		Name:        head,
		RemoveAll:   true,
		ExpectedRef: expA,
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("DeleteHistoryValidated(HEAD -> FOO, ExpectedRef) = %v, want ErrCorrupt", err)
	}
	res, err := reflog.DeleteHistoryValidated(ctx, object.SHA1, base, ls, denyFoo, reflog.DeleteRequest{
		Name:      head,
		RemoveAll: true,
	})
	if err != nil {
		t.Fatalf("DeleteHistoryValidated(RemoveAll) = %v", err)
	}
	if res.HadSourceRef || res.HasSourceRef || !res.OldSourceRef.IsZero() || !res.NewSourceRef.IsZero() {
		t.Fatalf("DeleteHistoryValidated leaked forbidden stored Value in Result: %+v", res)
	}
}
