package refmem_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"pgregory.net/rapid"
)

func TestMemBackendLifecycleCloningAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Invalid format returns *object.InvalidIDError.
	if _, err := refmem.NewMemBackend(object.Format(99), reflog.Properties{}); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewMemBackend(invalid format) = %v, want ErrInvalidID", err)
	}

	// Zero Properties preserves literal RetentionNone; DefaultBackendProperties supplies RetentionSurvivesAllDeletes.
	bNone, storeErr := refmem.NewMemBackend(object.SHA1, reflog.Properties{})
	if storeErr != nil {
		t.Fatalf("refmem.NewMemBackend: %v", storeErr)
	}
	if got := bNone.ReflogProperties().Retention; got != reflog.RetentionNone {
		t.Fatalf("zero Properties Retention = %v, want RetentionNone", got)
	}

	tracked := reference.MustNewName("HEAD")
	retarget := reference.MustNewName("CURRENT")
	props := refmem.DefaultBackendProperties()
	props.MaxEntryBytes = 4096
	props.TrackedSymref = tracked
	props.RetargetSymref = retarget
	b, storeErr2 := refmem.NewMemBackend(object.SHA256, props)
	if storeErr2 != nil {
		t.Fatalf("refmem.NewMemBackend: %v", storeErr2)
	}
	if b.Format() != object.SHA256 {
		t.Fatalf("b.Format() = %v, want SHA256", b.Format())
	}
	tracked = reference.MustNewName("MUTATED_TRACKED")
	retarget = reference.MustNewName("MUTATED_RETARGET")

	p1 := b.ReflogProperties()
	if p1.Retention != reflog.RetentionSurvivesAllDeletes || p1.MaxEntryBytes != 4096 {
		t.Fatalf("ReflogProperties() = %+v, want RetentionSurvivesAllDeletes and MaxEntryBytes=4096", p1)
	}
	if p1.TrackedSymref != reference.MustNewName("HEAD") {
		t.Fatalf("TrackedSymref mutated: %v", p1.TrackedSymref)
	}
	if p1.RetargetSymref != reference.MustNewName("CURRENT") {
		t.Fatalf("RetargetSymref mutated: %v", p1.RetargetSymref)
	}
	p1.TrackedSymref = reference.MustNewName("OUT_MUTATED")
	p1.RetargetSymref = reference.MustNewName("OUT_MUTATED")
	p2 := b.ReflogProperties()
	if p2.TrackedSymref != reference.MustNewName("HEAD") || p2.RetargetSymref != reference.MustNewName("CURRENT") {
		t.Fatalf("ReflogProperties() mutated internal state: %+v", p2)
	}

	// Explicit retention is preserved.
	bDel, storeErr3 := refmem.NewMemBackend(object.SHA1, reflog.Properties{
		Retention: reflog.RetentionDeletedOnRefDelete,
	})
	if storeErr3 != nil {
		t.Fatalf("refmem.NewMemBackend: %v", storeErr3)
	}
	if got := bDel.ReflogProperties().Retention; got != reflog.RetentionDeletedOnRefDelete {
		t.Fatalf("Retention = %v, want RetentionDeletedOnRefDelete", got)
	}

	// SetHistory create, empty-log distinction, replace, defensive slice cloning, HistoryNames sort, and delete.
	c1 := oid(t, object.SHA256, '1')
	c2 := oid(t, object.SHA256, '2')
	nHead := reference.MustNewName("HEAD")
	nAlpha := reference.MustNewName("refs/heads/alpha")
	nZeta := reference.MustNewName("refs/heads/zeta")

	if has, err := b.HasHistory(ctx, nAlpha); err != nil || has {
		t.Fatalf("initial HasHistory = (%v, %v), want (false, nil)", has, err)
	}
	if entries, err := b.History(ctx, nAlpha); err != nil || entries != nil {
		t.Fatalf("initial History = (%+v, %v), want (nil, nil)", entries, err)
	}

	// Empty existing log: HasHistory == true, len(History) == 0.
	if err := b.SetHistory(ctx, nHead, nil, true); err != nil {
		t.Fatalf("SetHistory empty: %v", err)
	}
	if has, err := b.HasHistory(ctx, nHead); err != nil || !has {
		t.Fatalf("empty log HasHistory = (%v, %v), want (true, nil)", has, err)
	}

	input := []reflog.Entry{
		{OldID: c1, NewID: c2, Committer: testIdent(20), Message: "second"},
		{OldID: reference.NullID(object.SHA256), NewID: c1, Committer: testIdent(10), Message: "first"},
	}
	if err := b.SetHistory(ctx, nZeta, input, true); err != nil {
		t.Fatalf("SetHistory nZeta: %v", err)
	}
	if err := b.SetHistory(ctx, nAlpha, input[:1], true); err != nil {
		t.Fatalf("SetHistory nAlpha: %v", err)
	}

	// Mutating caller input slice must not mutate stored entries.
	input[0].Message = "caller-mutated"
	gotZeta, err := b.History(ctx, nZeta)
	if err != nil || len(gotZeta) != 2 || gotZeta[0].Message != "second" {
		t.Fatalf("History(nZeta) after caller input mutation = (%+v, %v)", gotZeta, err)
	}
	// Mutating returned slice must not mutate stored entries.
	gotZeta[0].Message = "returned-mutated"
	gotZetaAgain, err := b.History(ctx, nZeta)
	if err != nil || gotZetaAgain[0].Message != "second" {
		t.Fatalf("History(nZeta) after output slice mutation = (%+v, %v)", gotZetaAgain, err)
	}

	// HistoryNames returns unsigned-byte sorted names.
	names, err := b.HistoryNames(ctx)
	wantNames := []reference.Name{nHead, nAlpha, nZeta}
	if err != nil || !slices.Equal(names, wantNames) {
		t.Fatalf("HistoryNames = (%v, %v), want %v", names, err, wantNames)
	}

	// Replace and delete.
	if err := b.SetHistory(ctx, nZeta, []reflog.Entry{{OldID: c2, NewID: c1, Committer: testIdent(30), Message: "replaced"}}, true); err != nil {
		t.Fatalf("SetHistory replace: %v", err)
	}
	if got, err := b.History(ctx, nZeta); err != nil || len(got) != 1 || got[0].Message != "replaced" {
		t.Fatalf("History(nZeta) after replace = (%+v, %v)", got, err)
	}
	if err := b.SetHistory(ctx, nZeta, nil, false); err != nil {
		t.Fatalf("SetHistory delete: %v", err)
	}
	if has, err := b.HasHistory(ctx, nZeta); err != nil || has {
		t.Fatalf("HasHistory(nZeta) after delete = (%v, %v), want (false, nil)", has, err)
	}

	// Invalid wire name beats cancelled context; valid calls honor cancelled context; nil context panics.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	badName := reference.RawName("refs/heads/bad\nname")
	if _, err := b.History(cancelCtx, badName); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("History(badName, cancelCtx) = %v, want ErrInvalidName", err)
	}
	if _, err := b.HasHistory(cancelCtx, badName); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("HasHistory(badName, cancelCtx) = %v, want ErrInvalidName", err)
	}
	if err := b.SetHistory(cancelCtx, badName, nil, true); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("SetHistory(badName, cancelCtx) = %v, want ErrInvalidName", err)
	}
	if _, err := b.History(cancelCtx, nAlpha); !errors.Is(err, context.Canceled) {
		t.Fatalf("History(cancelCtx) = %v, want context.Canceled", err)
	}
	if _, err := b.HasHistory(cancelCtx, nAlpha); !errors.Is(err, context.Canceled) {
		t.Fatalf("HasHistory(cancelCtx) = %v, want context.Canceled", err)
	}
	if _, err := b.HistoryNames(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("HistoryNames(cancelCtx) = %v, want context.Canceled", err)
	}
	if err := b.SetHistory(cancelCtx, nAlpha, nil, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("SetHistory(cancelCtx) = %v, want context.Canceled", err)
	}

	for _, fn := range []func(){
		func() { _, _ = b.History(nil, nAlpha) },             //nolint:staticcheck // testing nil context panic
		func() { _, _ = b.HasHistory(nil, nAlpha) },          //nolint:staticcheck // testing nil context panic
		func() { _, _ = b.HistoryNames(nil) },                //nolint:staticcheck // testing nil context panic
		func() { _ = b.SetHistory(nil, nAlpha, nil, false) }, //nolint:staticcheck // testing nil context panic
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic on nil context")
				}
			}()
			fn()
		}()
	}

	// Concurrent readers and writers.
	var wg sync.WaitGroup
	for w := range 4 {
		name := reference.MustNewName(fmt.Sprintf("refs/heads/w-%d", w))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for step := range 25 {
				e := reflog.Entry{OldID: c1, NewID: c2, Committer: testIdent(int64(step)), Message: "w"}
				if err := b.SetHistory(ctx, name, []reflog.Entry{e}, step%5 != 4); err != nil {
					t.Errorf("concurrent SetHistory: %v", err)
					return
				}
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 30 {
				ns, err := b.HistoryNames(ctx)
				if err != nil {
					t.Errorf("concurrent HistoryNames: %v", err)
					return
				}
				for i := 1; i < len(ns); i++ {
					if ns[i].String() <= ns[i-1].String() {
						t.Errorf("HistoryNames out of order: %v", ns)
						return
					}
				}
				for _, n := range ns {
					_, _ = b.HasHistory(ctx, n)
					_, _ = b.History(ctx, n)
				}
			}
		}()
	}
	wg.Wait()
}

func TestMemBackendProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	candidates := []reference.Name{
		reference.MustNewName("HEAD"),
		reference.MustNewName("refs/heads/A"),
		reference.MustNewName("refs/heads/a"),
		reference.MustNewName("refs/heads/b"),
		reference.MustNewName("refs/tags/v1"),
	}
	ids := []object.ID{
		oid(t, object.SHA1, '0'),
		oid(t, object.SHA1, '1'),
		oid(t, object.SHA1, '2'),
	}

	rapid.Check(t, func(rt *rapid.T) {
		b, storeErr4 := refmem.NewMemBackend(object.SHA1, refmem.DefaultBackendProperties())
		if storeErr4 != nil {
			rt.Fatalf("refmem.NewMemBackend: %v", storeErr4)
		}
		model := make(map[string][]reflog.Entry)

		steps := rapid.IntRange(1, 30).Draw(rt, "steps")
		for step := range steps {
			n := candidates[rapid.IntRange(0, len(candidates)-1).Draw(rt, "name")]
			exists := rapid.Bool().Draw(rt, "exists")
			var entries []reflog.Entry
			if exists {
				cnt := rapid.IntRange(0, 4).Draw(rt, "cnt")
				entries = make([]reflog.Entry, cnt)
				for i := range cnt {
					entries[i] = reflog.Entry{
						OldID:     ids[rapid.IntRange(0, len(ids)-1).Draw(rt, "old")],
						NewID:     ids[rapid.IntRange(0, len(ids)-1).Draw(rt, "new")],
						Committer: testIdent(int64(100 + step*10 + i)),
						Message:   rapid.StringMatching(`[a-z0-9 ]{0,12}`).Draw(rt, "msg"),
					}
				}
			}
			callerCopy := slices.Clone(entries)
			if err := b.SetHistory(ctx, n, callerCopy, exists); err != nil {
				rt.Fatalf("SetHistory(%s, exists=%v): %v", n, exists, err)
			}
			if len(callerCopy) > 0 {
				callerCopy[0].Message = "mutated-after-call"
			}
			if exists {
				model[n.String()] = slices.Clone(entries)
			} else {
				delete(model, n.String())
			}

			var wantNames []reference.Name
			for _, cand := range candidates {
				wantEntries, wantHas := model[cand.String()]
				gotHas, err := b.HasHistory(ctx, cand)
				if err != nil || gotHas != wantHas {
					rt.Fatalf("HasHistory(%s) = (%v, %v), want (%v, nil)", cand, gotHas, err, wantHas)
				}
				gotEntries, err := b.History(ctx, cand)
				if err != nil || !slices.Equal(gotEntries, wantEntries) {
					rt.Fatalf("History(%s) = (%+v, %v), want (%+v, nil)", cand, gotEntries, err, wantEntries)
				}
				if len(gotEntries) > 0 {
					gotEntries[0].Message = "mutated-output"
				}
				if wantHas {
					wantNames = append(wantNames, cand)
				}
			}
			slices.SortFunc(wantNames, func(x, y reference.Name) int {
				switch {
				case x.String() < y.String():
					return -1
				case x.String() > y.String():
					return 1
				default:
					return 0
				}
			})
			gotNames, err := b.HistoryNames(ctx)
			if err != nil || !slices.Equal(gotNames, wantNames) {
				rt.Fatalf("HistoryNames() = (%v, %v), want (%v, nil)", gotNames, err, wantNames)
			}
		}
	})
}
