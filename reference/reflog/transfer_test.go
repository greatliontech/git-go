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

func TestPlanTransferAndValidateTransferSampleEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	idA := mustID(t, object.SHA1, 'a')
	src := reference.MustNewName("refs/heads/old")
	dst := reference.MustNewName("refs/heads/new")
	ident := object.Identity{
		Name:  "Tester",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	req := reflog.TransferRequest{
		Source:      src,
		Destination: dst,
		Committer:   ident,
		Message:     "renamed",
		RecordLog:   true,
	}
	if err := reflog.ValidateTransferSampleEntry(object.SHA1, 4096, object.SHA1, 4096, req, reference.Name{}, false, true, nil); err != nil {
		t.Fatalf("ValidateTransferSampleEntry: %v", err)
	}
	snap := map[string]reference.SnapshotEntry{
		src.String(): {Value: reference.MustDirect(idA)},
	}
	plan, err := reflog.PlanTransfer(ctx, reflog.TransferPlanInput{
		Request:          req,
		SrcFormat:        object.SHA1,
		DstFormat:        object.SHA1,
		MaxDstEntryBytes: 4096,
		SrcRef:           reference.SnapshotEntry{Value: reference.MustDirect(idA)},
		SrcExists:        true,
		SrcEntries:       []reflog.Entry{{OldID: reference.NullID(object.SHA1), NewID: idA, Committer: ident, Message: "init"}},
		SrcHasLog:        true,
		CombinedSnapshot: snap,
	})
	if err != nil || !plan.WriteDstLog || len(plan.DstEntries) != 2 {
		t.Fatalf("PlanTransfer = (%+v, %v)", plan, err)
	}

	mismatchReq := req
	mismatchReq.ExpectedSourceHistory = reflog.ExpectAbsent()
	if _, err := reflog.PlanTransfer(ctx, reflog.TransferPlanInput{
		Request:          mismatchReq,
		SrcFormat:        object.SHA1,
		DstFormat:        object.SHA1,
		MaxDstEntryBytes: 4096,
		SrcRef:           reference.SnapshotEntry{Value: reference.MustDirect(idA)},
		SrcExists:        true,
		SrcEntries:       []reflog.Entry{{OldID: reference.NullID(object.SHA1), NewID: idA, Committer: ident, Message: "init"}},
		SrcHasLog:        true,
		CombinedSnapshot: snap,
	}); !errors.Is(err, reflog.ErrHistorySelectionChanged) {
		t.Fatalf("PlanTransfer(ExpectedSourceHistory mismatch) = %v, want ErrHistorySelectionChanged", err)
	}

	// TransferHistoryValidated rejects forbidden stored symbolic targets on Source and Destination with ErrCorrupt.
	base := newSimplePureStore(object.SHA1)
	foo := reference.MustNewName("FOO")
	badSrc := reference.MustNewName("refs/heads/badsrc")
	badDst := reference.MustNewName("refs/heads/baddst")
	_ = reference.Apply(ctx, base,
		reference.Update{Name: src, New: reference.SetDirect(idA)},
		reference.Update{Name: badSrc, NoDeref: true, New: reference.SetSymbolic(foo)},
		reference.Update{Name: badDst, NoDeref: true, New: reference.SetSymbolic(foo)},
	)
	backend := newStubBackend(reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})
	attached := reflog.Attach(base, backend)
	ls, _ := reference.UnwrapAs[reflog.Store](attached)

	denyFoo := reference.ValidatorFunc(func(_ context.Context, vReq reference.ValidationRequest) error {
		if vReq.Op == reference.ValidateOpStoredTarget && !strings.HasPrefix(vReq.StoredTarget, "refs/") {
			return &reference.InvalidNameError{Name: vReq.StoredTarget, Reason: "must start with refs/"}
		}
		return nil
	})
	if _, err := reflog.TransferHistoryValidated(ctx, object.SHA1, base, backend.ReflogProperties(), ls.TransferHistory, denyFoo, reflog.TransferRequest{
		Source:      badSrc,
		Destination: dst,
		Committer:   ident,
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("TransferHistoryValidated(badSrc -> FOO) = %v, want ErrCorrupt", err)
	}
	if _, err := reflog.TransferHistoryValidated(ctx, object.SHA1, base, backend.ReflogProperties(), ls.TransferHistory, denyFoo, reflog.TransferRequest{
		Source:         src,
		Destination:    badDst,
		OldDestination: reference.ExpectID(idA),
		Committer:      ident,
	}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("TransferHistoryValidated(src -> badDst[FOO], OldDestination=idA) = %v, want ErrCorrupt", err)
	}
}
