package reflog_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

func TestOptInTrackedAndRetargetSymrefAdmissionAndPlanning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	head := reference.MustNewName("HEAD")
	current := reference.MustNewName("CURRENT")
	other := reference.MustNewName("ACTIVE")
	mainRef := reference.MustNewName("refs/heads/main")
	chanStable := reference.MustNewName("channels/stable")
	badWire := reference.RawName("bad\nname")
	c1 := mustID(t, object.SHA1, '1')
	ident := object.Identity{Name: "Test", Email: "t@e"}
	ident.When.Seconds = 100

	// 1. EffectiveTrackedSymref / EffectiveRetargetSymref precedence and plain-value copying.
	if n, ok := reflog.EffectiveTrackedSymref(reflog.Batch{}, reflog.Properties{}); ok || !n.IsZero() {
		t.Fatalf("EffectiveTrackedSymref default = (%q, %v), want zero/false", n, ok)
	}
	if n, ok := reflog.EffectiveTrackedSymref(reflog.Batch{}, reflog.Properties{TrackedSymref: current}); !ok || n != current {
		t.Fatalf("EffectiveTrackedSymref store-inherited = (%q, %v), want (%q, true)", n, ok, current)
	}
	if n, ok := reflog.EffectiveTrackedSymref(reflog.Batch{TrackedSymref: opt.Of(other)}, reflog.Properties{TrackedSymref: current}); !ok || n != other {
		t.Fatalf("EffectiveTrackedSymref per-batch override = (%q, %v), want (%q, true)", n, ok, other)
	}
	if n, ok := reflog.EffectiveTrackedSymref(reflog.Batch{TrackedSymref: opt.Of(reference.Name{})}, reflog.Properties{TrackedSymref: current}); ok || !n.IsZero() {
		t.Fatalf("EffectiveTrackedSymref per-batch disable = (%q, %v), want zero/false", n, ok)
	}

	if n, ok := reflog.EffectiveRetargetSymref(reflog.TransferRequest{}, reflog.Properties{}); ok || !n.IsZero() {
		t.Fatalf("EffectiveRetargetSymref default = (%q, %v), want zero/false", n, ok)
	}
	if n, ok := reflog.EffectiveRetargetSymref(reflog.TransferRequest{}, reflog.Properties{RetargetSymref: current}); !ok || n != current {
		t.Fatalf("EffectiveRetargetSymref store-inherited = (%q, %v), want (%q, true)", n, ok, current)
	}
	if n, ok := reflog.EffectiveRetargetSymref(reflog.TransferRequest{RetargetSymref: opt.Of(other)}, reflog.Properties{RetargetSymref: current}); !ok || n != other {
		t.Fatalf("EffectiveRetargetSymref per-call override = (%q, %v), want (%q, true)", n, ok, other)
	}
	if n, ok := reflog.EffectiveRetargetSymref(reflog.TransferRequest{RetargetSymref: opt.Of(reference.Name{})}, reflog.Properties{RetargetSymref: current}); ok || !n.IsZero() {
		t.Fatalf("EffectiveRetargetSymref per-call disable = (%q, %v), want zero/false", n, ok)
	}

	ps := &staticLogPropsStore{props: reflog.Properties{TrackedSymref: current, RetargetSymref: other}}
	gotProps, hasProps := reflog.PropertiesOf(ps)
	if !hasProps || gotProps.TrackedSymref != current || gotProps.RetargetSymref != other {
		t.Fatalf("PropertiesOf = (%+v, %v), want (%s, %s)", gotProps, hasProps, current, other)
	}
	uOrig := reflog.BatchUpdate{
		Name: chanStable,
		New:  reference.SetDirect(c1),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "m", SymrefMessage: opt.Of("custom symref msg")}),
	}
	uClone := reflog.CloneBatchUpdate(uOrig)
	uOrig.Log = opt.Of(reflog.Input{Committer: ident, Message: "m", SymrefMessage: opt.Of("mutated")})
	if gotIn, ok := uClone.Log.Get(); !ok || gotIn.SymrefMessage != opt.Of("custom symref msg") {
		t.Fatalf("CloneBatchUpdate did not preserve Log: %+v", uClone.Log)
	}
	emptyOverride := reflog.Input{Committer: ident, Message: "m", SymrefMessage: opt.Of("")}
	if effMsg, hasSym := reflog.EffectiveSymrefMessage(emptyOverride); !hasSym || effMsg != "" {
		t.Fatalf("EffectiveSymrefMessage(SymrefMessage=opt.Of(\"\")) = (%q, %v), want (\"\", true)", effMsg, hasSym)
	}

	// 2. AdmitTrackedSymref / AdmitRetargetSymref error precedence & store-inherited validator deactivation.
	if _, _, err := reflog.AdmitTrackedSymref(cancelledCtx, reflog.Batch{TrackedSymref: opt.Of(badWire)}, reflog.Properties{}, nil); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("AdmitTrackedSymref explicit bad wire ahead of cancel = %v, want ErrInvalidName", err)
	}
	if _, _, err := reflog.AdmitRetargetSymref(cancelledCtx, reflog.TransferRequest{RetargetSymref: opt.Of(badWire)}, reflog.Properties{}, nil); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("AdmitRetargetSymref explicit bad wire ahead of cancel = %v, want ErrInvalidName", err)
	}
	if _, _, err := reflog.AdmitTrackedSymref(cancelledCtx, reflog.Batch{}, reflog.Properties{TrackedSymref: badWire}, nil); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("AdmitTrackedSymref inherited bad wire ahead of cancel = %v, want ErrInvalidName", err)
	}

	denyHeadHistory := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpHistory && req.OriginalName == head {
			return &reference.InvalidNameError{Name: head.String(), Reason: "excluded"}
		}
		return nil
	})
	if _, _, err := reflog.AdmitTrackedSymref(cancelledCtx, reflog.Batch{TrackedSymref: opt.Of(head)}, reflog.Properties{}, denyHeadHistory); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("AdmitTrackedSymref explicit denied by validator = %v, want ErrInvalidName", err)
	}
	if n, ok, err := reflog.AdmitTrackedSymref(ctx, reflog.Batch{}, reflog.Properties{TrackedSymref: head}, denyHeadHistory); err != nil || ok || !n.IsZero() {
		t.Fatalf("AdmitTrackedSymref store-inherited denied by validator = (%q, %v, %v), want inactive without error", n, ok, err)
	}
	if n, ok, err := reflog.AdmitRetargetSymref(ctx, reflog.TransferRequest{}, reflog.Properties{RetargetSymref: head}, denyHeadHistory); err != nil || ok || !n.IsZero() {
		t.Fatalf("AdmitRetargetSymref store-inherited denied by validator = (%q, %v, %v), want inactive without error", n, ok, err)
	}

	// 3. PlanBatchLogs zero-option vs opt-in custom TrackedSymref, plus UpdateUnchanged never logging.
	snap := map[string]reference.SnapshotEntry{
		"HEAD":            {Value: reference.MustSymbolic(mainRef)},
		"refs/heads/main": {Value: reference.MustDirect(c1)},
		"CURRENT":         {Value: reference.MustSymbolic(chanStable)},
		"channels/stable": {Value: reference.MustDirect(c1)},
	}
	plannedUnchanged, err := reflog.PlanBatchLogs(ctx, object.SHA1, reference.StoreProperties{}, reflog.Properties{TrackedSymref: current}, snap, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: chanStable, Old: reference.ExpectID(c1), New: reference.Unchanged(), Log: opt.Of(reflog.Input{Committer: ident, Message: "verify-only"})},
		},
	}, nil, nil)
	if err != nil || len(plannedUnchanged.LogWrites) != 0 || len(plannedUnchanged.Effects[0].LogTargets) != 0 {
		t.Fatalf("PlanBatchLogs UpdateUnchanged = (%+v, %v), want 0 LogWrites", plannedUnchanged, err)
	}

	plannedZero, err := reflog.PlanBatchLogs(ctx, object.SHA1, reference.StoreProperties{}, reflog.Properties{}, snap, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(chanStable), Log: opt.Of(reflog.Input{Committer: ident, Message: "repoint head"})},
			{Name: mainRef, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "touch main"})},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("PlanBatchLogs zero-option with HEAD + main logs failed: %v", err)
	}
	if len(plannedZero.LogWrites) != 2 {
		t.Fatalf("PlanBatchLogs zero-option LogWrites = %+v, want 2 single-ref writes", plannedZero.LogWrites)
	}

	symOverride := "current custom log"
	plannedOptIn, err := reflog.PlanBatchLogs(ctx, object.SHA1, reference.StoreProperties{}, reflog.Properties{TrackedSymref: current}, snap, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: chanStable, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "stable msg", SymrefMessage: opt.Of(symOverride)})},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("PlanBatchLogs opt-in CURRENT failed: %v", err)
	}
	if len(plannedOptIn.LogWrites) != 2 || plannedOptIn.LogWrites[0].Name != chanStable || plannedOptIn.LogWrites[1].Name != current || plannedOptIn.LogWrites[1].Entry.Message != symOverride {
		t.Fatalf("PlanBatchLogs opt-in CURRENT LogWrites = %+v", plannedOptIn.LogWrites)
	}

	var dupErr *reference.DuplicateUpdateError
	if _, err := reflog.PlanBatchLogs(ctx, object.SHA1, reference.StoreProperties{}, reflog.Properties{TrackedSymref: current}, snap, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: current, NoDeref: true, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "c"})},
			{Name: chanStable, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "s"})},
		},
	}, nil, nil); !errors.As(err, &dupErr) || dupErr.Target != current {
		t.Fatalf("PlanBatchLogs opt-in CURRENT duplicate = (%v, %+v), want DuplicateUpdateError on CURRENT", err, dupErr)
	}
}
