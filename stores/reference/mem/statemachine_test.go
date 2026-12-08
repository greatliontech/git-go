package refmem_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"pgregory.net/rapid"
)

func FuzzMemStoreStateMachineAndInvariants(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{3, 3, 1, 4, 2, 6, 5, 0})
	f.Add([]byte{1, 2, 7, 8, 9, 10, 11})

	f.Fuzz(func(t *testing.T, ops []byte) {
		ctx := context.Background()
		opts := refmem.DefaultOptions()
		opts.CaseConflictsPossible = len(ops)%2 == 1
		s, storeErr := refmem.New(object.SHA1, opts)
		if storeErr != nil {
			t.Fatalf("refmem.New: %v", storeErr)
		}
		ids := []object.ID{
			oid(t, object.SHA1, '1'),
			oid(t, object.SHA1, '2'),
			oid(t, object.SHA1, '3'),
		}
		names := []reference.Name{
			reference.MustNewName("HEAD"),
			reference.MustNewName("refs/heads/a"),
			reference.MustNewName("refs/heads/a/b"),
			reference.MustNewName("refs/heads/A"),
			reference.MustNewName("refs/tags/v1"),
		}

		snapshotRefs := func() map[string]reference.Value {
			out := make(map[string]reference.Value)
			keys := make(map[string]struct{})
			var prev string
			if err := s.Each(ctx, "", func(r reference.Ref) error {
				if r.Name <= prev {
					t.Fatalf("Each out of unsigned-byte order: %q after %q", r.Name, prev)
				}
				prev = r.Name
				out[r.Name] = r.Value
				keys[r.Name] = struct{}{}
				return nil
			}); err != nil {
				t.Fatalf("Each failed: %v", err)
			}
			// Final state must never contain a '/' prefix conflict.
			if p, d, bad := reference.FindPrefixConflict(keys); bad {
				t.Fatalf("store holds prefix conflict %q vs %q", p, d)
			}
			return out
		}

		for idx, op := range ops {
			if idx >= 24 {
				break
			}
			before := snapshotRefs()
			n1 := names[int(op)%len(names)]
			n2 := names[(int(op)+1)%len(names)]
			id := ids[int(op)%len(ids)]
			ident := testIdent(int64(1000 + idx))

			switch op % 7 {
			case 0: // Direct write with expectation check, optional TrackedSymref, and callback snapshot read.
				var exp reference.Expectation
				switch (op / 7) % 4 {
				case 0:
					exp = reference.ExpectAny()
				case 1:
					exp = reference.ExpectNoRef()
				case 2:
					exp = reference.ExpectID(id)
				case 3:
					exp = reference.ExpectTarget(n2)
				}
				var tracked opt.Val[reference.Name]
				if op&0x40 != 0 {
					tracked = opt.Of(names[0])
				}
				_, err := s.UpdateWithLog(ctx, reflog.Batch{
					TrackedSymref: tracked,
					Updates: []reflog.BatchUpdate{{
						Name:    n1,
						NoDeref: op&0x80 != 0,
						Old:     exp,
						New:     reference.SetDirect(id),
						Log:     opt.Of(reflog.Input{Committer: ident, Message: "set"}),
					}},
					Callback: reference.TransactionHookFunc(func(c context.Context, ev reference.TransactionEvent) error {
						if ev.Phase == reference.PhasePrepared {
							// Non-blocking read inside PhasePrepared must observe pre-commit snapshot.
							_, _ = s.Lookup(c, n1)
						}
						return nil
					}),
				})
				if err != nil {
					after := snapshotRefs()
					if !mapsEqual(before, after) {
						t.Fatalf("failed non-partial batch mutated state: err=%v before=%v after=%v", err, before, after)
					}
				}
			case 1: // Symbolic write (including dangling target).
				_, err := s.UpdateWithLog(ctx, reflog.Batch{
					Updates: []reflog.BatchUpdate{{
						Name:    n1,
						NoDeref: true,
						New:     reference.SetSymbolic(n2),
						Log:     opt.Of(reflog.Input{Committer: ident, Message: "sym"}),
					}},
				})
				if err != nil {
					if after := snapshotRefs(); !mapsEqual(before, after) {
						t.Fatalf("failed symbolic batch mutated state: %v", err)
					}
				}
			case 2: // Partial batch combining two updates.
				res, err := s.Update(ctx, reference.Batch{
					Partial: true,
					Updates: []reference.Update{
						{Name: n1, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(id)},
						{Name: n2, NoDeref: true, New: reference.SetDirect(ids[(idx+1)%len(ids)])},
					},
				})
				if err == nil && len(res.Outcomes) != 2 {
					t.Fatalf("partial batch outcomes len = %d, want 2", len(res.Outcomes))
				}
			case 3: // Delete reference.
				_, err := s.Update(ctx, reference.Batch{
					Updates: []reference.Update{{
						Name:    n1,
						NoDeref: true,
						New:     reference.Delete(),
					}},
				})
				if err == nil {
					if _, lerr := s.Lookup(ctx, n1); !errors.Is(lerr, reference.ErrNotExist) {
						t.Fatalf("deleted ref %s still present: %v", n1, lerr)
					}
				}
			case 4: // AppendHistory + RootSource check.
				if err := s.AppendHistory(ctx, reflog.AppendRequest{
					Name:      n1,
					OldID:     reference.NullID(object.SHA1),
					NewID:     id,
					Committer: ident,
					Message:   "  appended\nline ",
				}); err != nil {
					t.Fatalf("AppendHistory: %v", err)
				}
				roots := reflog.NewRootSource(s)
				rids, rerr := roots.Roots(ctx)
				foundID := false
				for _, rid := range rids {
					if rid == id {
						foundID = true
						break
					}
				}
				if rerr != nil || !foundID {
					t.Fatalf("NewRootSource missing appended log ID %s (err=%v)", id, rerr)
				}
			case 5: // Predicate DeleteHistory with Rewrite + UpdateTip.
				_, _ = s.DeleteHistory(ctx, reflog.DeleteRequest{
					Name:      n1,
					Predicate: func(_ int, e reflog.Entry) bool { return e.Committer.When.Seconds%2 == 0 },
					Rewrite:   true,
					UpdateTip: true,
				})
			case 6: // TransferHistory with and without opt-in RetargetSymref.
				var retarget opt.Val[reference.Name]
				if op&0x40 != 0 {
					retarget = opt.Of(names[0])
				}
				_, err := s.TransferHistory(ctx, reflog.TransferRequest{
					Source:          n1,
					Destination:     n2,
					Copy:            op&0x80 != 0,
					Committer:       ident,
					Message:         "transfer",
					RecordLog:       op&0x20 != 0,
					RetargetSymref:  retarget,
					RecordSymrefLog: op&0x10 != 0,
				})
				if err != nil {
					if after := snapshotRefs(); !mapsEqual(before, after) {
						t.Fatalf("failed TransferHistory mutated state: err=%v before=%v after=%v", err, before, after)
					}
				}
			}
		}
	})
}

func TestMemStoreRapidStateMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	head := reference.MustNewName("HEAD")
	branches := []reference.Name{
		reference.MustNewName("refs/heads/a"),
		reference.MustNewName("refs/heads/b"),
		reference.MustNewName("refs/heads/c"),
	}
	oids := []object.ID{
		oid(t, object.SHA1, '1'),
		oid(t, object.SHA1, '2'),
		oid(t, object.SHA1, '3'),
	}

	rapid.Check(t, func(rt *rapid.T) {
		coOpts := refmem.DefaultOptions()
		coOpts.TrackedSymref = head
		coOpts.RetargetSymref = head
		coCommit, storeErr2 := refmem.New(object.SHA1, coOpts)
		if storeErr2 != nil {
			rt.Fatalf("refmem.New: %v", storeErr2)
		}
		pureBase, storeErr3 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
		if storeErr3 != nil {
			rt.Fatalf("refmem.NewPure: %v", storeErr3)
		}
		sidecar, storeErr4 := refmem.NewMemBackend(object.SHA1, reflog.Properties{
			Retention:      reflog.RetentionSurvivesAllDeletes,
			TrackedSymref:  head,
			RetargetSymref: head,
		})
		if storeErr4 != nil {
			rt.Fatalf("refmem.NewMemBackend: %v", storeErr4)
		}
		attached := reflog.Attach(pureBase, sidecar)
		attachedLog := attached.(reflog.Store)

		steps := rapid.IntRange(1, 20).Draw(rt, "steps")
		for step := range steps {
			op := rapid.IntRange(0, 3).Draw(rt, "op")
			b := branches[rapid.IntRange(0, len(branches)-1).Draw(rt, "branch")]
			id := oids[rapid.IntRange(0, len(oids)-1).Draw(rt, "oid")]
			ident := testIdent(int64(100 + step))

			switch op {
			case 0: // Set branch direct with log
				upd := reflog.BatchUpdate{
					Name: b,
					New:  reference.SetDirect(id),
					Log:  opt.Of(reflog.Input{Committer: ident, Message: "set"}),
				}
				err1 := reflog.Apply(ctx, coCommit, upd)
				err2 := reflog.Apply(ctx, attached, upd)
				if (err1 == nil) != (err2 == nil) {
					rt.Fatalf("set %s error mismatch: coCommit=%v attached=%v", b, err1, err2)
				}
			case 1: // Point HEAD to branch
				upd := reference.Update{
					Name:    head,
					NoDeref: true,
					New:     reference.SetSymbolic(b),
				}
				err1 := reference.Apply(ctx, coCommit, upd)
				err2 := reference.Apply(ctx, attached, upd)
				if (err1 == nil) != (err2 == nil) {
					rt.Fatalf("set HEAD error mismatch: coCommit=%v attached=%v", err1, err2)
				}
			case 2: // Delete branch
				upd := reflog.BatchUpdate{
					Name:    b,
					NoDeref: true,
					New:     reference.Delete(),
				}
				err1 := reflog.Apply(ctx, coCommit, upd)
				err2 := reflog.Apply(ctx, attached, upd)
				if (err1 == nil) != (err2 == nil) {
					rt.Fatalf("delete %s error mismatch: coCommit=%v attached=%v", b, err1, err2)
				}
			case 3: // TransferHistory
				dst := branches[rapid.IntRange(0, len(branches)-1).Draw(rt, "dst")]
				req := reflog.TransferRequest{
					Source:          b,
					Destination:     dst,
					Committer:       ident,
					Message:         "rename",
					RecordSymrefLog: true,
				}
				_, err1 := coCommit.TransferHistory(ctx, req)
				_, err2 := attachedLog.TransferHistory(ctx, req)
				if (err1 == nil) != (err2 == nil) {
					rt.Fatalf("transfer %s->%s error mismatch: coCommit=%v attached=%v", b, dst, err1, err2)
				}
			}

			// Verify identical reference state and history state across all names.
			for _, checkName := range append([]reference.Name{head}, branches...) {
				v1, e1 := coCommit.Lookup(ctx, checkName)
				v2, e2 := attached.Lookup(ctx, checkName)
				if (e1 == nil) != (e2 == nil) || (e1 == nil && v1 != v2) {
					rt.Fatalf("Lookup(%s) mismatch: (%v, %v) vs (%v, %v)", checkName, v1, e1, v2, e2)
				}
				h1, he1 := coCommit.History(ctx, checkName)
				h2, he2 := attachedLog.History(ctx, checkName)
				if he1 != nil || he2 != nil || !slices.Equal(h1, h2) {
					rt.Fatalf("History(%s) mismatch: (%+v, %v) vs (%+v, %v)", checkName, h1, he1, h2, he2)
				}
			}
		}
	})
}
