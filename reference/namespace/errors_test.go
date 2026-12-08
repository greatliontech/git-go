package namespace_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
	"strings"
	"testing"
)

func TestOutOfNamespaceSymbolicIsolationAndScrubbing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-namespace-isolation")

	for _, mode := range []string{"bindable", "custom-provider"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			core := newTestFakeCore(object.SHA1, reference.StoreProperties{
				CaseConflictsPossible: true,
			})

			idVictim := testSHA1ID(0x77)
			idNew := testSHA1ID(0x88)
			// Victim reference outside tenants/acme/, plus corrupt/escaped symbolic refs inside tenants/acme/.
			core.setRaw("tenants/victim/refs/heads/secret", reference.SnapshotEntry{
				Value: reference.MustDirect(idVictim),
			})
			core.setRaw("tenants/acme/refs/heads/escaped", reference.SnapshotEntry{
				Value: reference.MustSymbolic(reference.MustNewName("tenants/victim/refs/heads/secret")),
			})
			core.setRaw("tenants/acme/refs/heads/empty-rel", reference.SnapshotEntry{
				Value: reference.MustSymbolic(reference.MustNewName("tenants/acme/")),
			})
			// Raw corrupt entry literally equal to the namespace prefix ("tenants/acme/" -> rel == "").
			core.setRaw("tenants/acme/", reference.SnapshotEntry{
				Broken:       true,
				BrokenDetail: "trailing slash entry",
				RawBytes:     []byte("corrupt"),
			})
			// Sibling upper-case tenant causing a physical case conflict at component "acme" vs "ACME".
			core.setRaw("tenants/ACME/refs/heads/other", reference.SnapshotEntry{
				Value: reference.MustDirect(idVictim),
			})

			var backing reference.Store
			if mode == "bindable" {
				backing = &bindableStore{core: core}
			} else {
				backing = customNonBindableStore{core: core}
			}
			ns := namespace.Wrap(backing, namespace.MustNewPrefix("tenants/acme"))

			escapedRef := reference.MustNewName("refs/heads/escaped")
			emptyRelRef := reference.MustNewName("refs/heads/empty-rel")

			// 1. Lookup and Resolve reject escaped & empty-rel symbolic targets with *reference.CorruptError
			// without leaking victim reference names.
			for _, badSym := range []reference.Name{escapedRef, emptyRelRef} {
				if _, err := ns.Lookup(ctx, badSym); !errors.Is(err, reference.ErrCorrupt) || strings.Contains(err.Error(), "victim") {
					t.Fatalf("Lookup(%s) = %v, want ErrCorrupt without victim leak", badSym, err)
				}
				if _, err := reference.Resolve(ctx, ns, badSym); !errors.Is(err, reference.ErrCorrupt) || strings.Contains(err.Error(), "victim") {
					t.Fatalf("Resolve(%s) = %v, want ErrCorrupt without victim leak", badSym, err)
				}
			}

			// 2. Each yields "", empty-rel, and escaped as Broken: true in unsigned-byte order
			// with zero RawBytes leak of out-of-namespace targets!
			var seen []reference.Ref
			if err := ns.Each(ctx, "", func(r reference.Ref) error {
				seen = append(seen, r)
				return nil
			}); err != nil {
				t.Fatalf("Each: %v", err)
			}
			if len(seen) != 3 || !seen[0].Broken || seen[0].Name != "" || !seen[1].Broken || seen[1].Name != "refs/heads/empty-rel" || !seen[2].Broken || seen[2].Name != "refs/heads/escaped" {
				t.Fatalf("unexpected Each entries: %+v", seen)
			}
			if len(seen[1].RawBytes) != 0 || len(seen[2].RawBytes) != 0 || strings.Contains(string(seen[2].RawBytes), "victim") {
				t.Fatalf("Each leaked out-of-namespace symbolic target in RawBytes: %+v", seen)
			}

			// 3. Dereferencing SetDirect on escapedRef MUST fail with ErrCorrupt and NEVER overwrite victim!
			if _, err := ns.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: escapedRef,
					Old:  reference.ExpectAny(),
					New:  reference.SetDirect(idNew),
				}},
			}); !errors.Is(err, reference.ErrCorrupt) {
				t.Fatalf("dereferencing Update(escaped) = %v, want ErrCorrupt", err)
			}
			if core.refs["tenants/victim/refs/heads/secret"].Value.TargetID() != idVictim {
				t.Fatalf("SECURITY VIOLATION: victim ref modified across namespace boundary!")
			}

			// 4. ExpectNoRef on escapedRef returns ErrAlreadyExists with scrubbed zero Found (no victim leak).
			_, existsErr := ns.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name:    escapedRef,
					NoDeref: true,
					Old:     reference.ExpectNoRef(),
					New:     reference.SetDirect(idNew),
				}},
			})
			var ae *reference.AlreadyExistsError
			if !errors.As(existsErr, &ae) || !ae.Found.IsZero() {
				t.Fatalf("AlreadyExistsError on escaped symref leaked Found: %+v (%v)", ae, existsErr)
			}

			// 5. History operations on escapedRef:
			//    - TransferHistory(escaped -> moved) fails with ErrCorrupt (not InvalidOpError leaking target).
			//    - TransferHistory(escaped -> escaped) fails with ErrInvalidHistoryOp (Source == Destination) and scrubbed zero Result!
			//    - DeleteHistory invalid ordinal (-1) fails with ErrInvalidHistoryOp and non-nil scrubbed Result!
			//    - DeleteHistory with UpdateTip: true and empty selection succeeds without ErrCorrupt!
			hs, _ := reference.UnwrapAs[reflog.Store](ns)
			if _, err := hs.TransferHistory(ctx, reflog.TransferRequest{
				Source:      escapedRef,
				Destination: reference.MustNewName("refs/heads/moved"),
				Committer:   testCommitter(1700000100),
			}); !errors.Is(err, reference.ErrCorrupt) {
				t.Fatalf("TransferHistory(escaped) = %v, want ErrCorrupt", err)
			}
			_, eqErr := hs.TransferHistory(ctx, reflog.TransferRequest{
				Source:      escapedRef,
				Destination: escapedRef,
				Committer:   testCommitter(1700000100),
			})
			var eqIHO *reflog.InvalidHistoryOpError
			if !errors.As(eqErr, &eqIHO) || eqIHO.Result == nil || eqIHO.Result.HadSourceRef || !eqIHO.Result.OldSourceRef.IsZero() || strings.Contains(eqErr.Error(), "victim") {
				t.Fatalf("TransferHistory(escaped == escaped) = (%+v, %v), want InvalidOpError with scrubbed Result", eqIHO, eqErr)
			}
			_, badOrdErr := hs.DeleteHistory(ctx, reflog.DeleteRequest{
				Name:     escapedRef,
				Ordinals: []int{-1},
			})
			var ordIHO *reflog.InvalidHistoryOpError
			if !errors.As(badOrdErr, &ordIHO) || ordIHO.Result == nil || ordIHO.Result.HadSourceRef || !ordIHO.Result.OldSourceRef.IsZero() {
				t.Fatalf("DeleteHistory(escaped, ord=-1) = (%+v, %v), want InvalidOpError with scrubbed non-nil Result", ordIHO, badOrdErr)
			}
			if _, err := hs.DeleteHistory(ctx, reflog.DeleteRequest{
				Name:      escapedRef,
				Predicate: func(int, reflog.Entry) bool { return false },
				UpdateTip: true,
			}); err != nil {
				t.Fatalf("DeleteHistory(escaped, UpdateTip=true, empty selection) = %v, want nil", err)
			}
			// Invalid log entry on TransferHistory is rejected with ErrInvalidHistoryEntry ahead of ErrNotExist.
			if _, err := hs.TransferHistory(ctx, reflog.TransferRequest{
				Source:      reference.MustNewName("refs/heads/does-not-exist"),
				Destination: reference.MustNewName("refs/heads/moved"),
				Committer:   testCommitter(1700000100),
				Message:     "bad\nline",
			}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
				t.Fatalf("TransferHistory invalid log entry on missing source = %v, want ErrInvalidHistoryEntry", err)
			}

			// 6. Unconstrained Delete removes both the empty-name entry ("tenants/acme/") and escapedRef
			// without touching victim!
			if err := reference.Apply(ctx, ns,
				reference.Update{Name: reference.RawName(""), Old: reference.ExpectAny(), New: reference.Delete()},
				reference.Update{Name: escapedRef, Old: reference.ExpectAny(), New: reference.Delete()},
				reference.Update{Name: emptyRelRef, Old: reference.ExpectAny(), New: reference.Delete()},
			); err != nil {
				t.Fatalf("unconstrained Delete of broken/escaped entries: %v", err)
			}
			if core.refs["tenants/victim/refs/heads/secret"].Value.TargetID() != idVictim {
				t.Fatalf("unconstrained Delete touched victim ref!")
			}

			// 7. Cross-tenant CaseConflictError and host-level NameConflictError scrub Conflicting
			// across both bindable and custom-provider paths!
			_, ccErr := ns.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("refs/heads/healthy"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(idNew),
				}},
			})
			var cc *reference.CaseConflictError
			if !errors.As(ccErr, &cc) || !cc.Conflicting.IsZero() || strings.Contains(cc.Error(), "ACME") {
				t.Fatalf("CaseConflictError leaked cross-tenant name: %+v (%v)", cc, ccErr)
			}
			delete(core.refs, "tenants/ACME/refs/heads/other")

			core.setRaw("tenants", reference.SnapshotEntry{Value: reference.MustDirect(idVictim)})
			_, ncErr := ns.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("refs/heads/healthy"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(idNew),
				}},
			})
			var nc *reference.NameConflictError
			if !errors.As(ncErr, &nc) || !nc.Conflicting.IsZero() || nc.Reason == "" {
				t.Fatalf("NameConflictError leaked out-of-namespace Conflicting: %+v (%v)", nc, ncErr)
			}
			delete(core.refs, "tenants")

			// Symbolic in-namespace Source on TransferHistory populates Result.LogExists from destination history.
			inSym := reference.MustNewName("refs/heads/in-sym")
			dstWithLog := reference.MustNewName("refs/heads/dst-with-log")
			if err := reflog.Apply(ctx, ns,
				reflog.BatchUpdate{Name: dstWithLog, Old: reference.ExpectNoRef(), New: reference.SetDirect(idNew), Log: opt.Of(reflog.Input{Committer: testCommitter(1700000101), Message: "seed dst log"})},
				reflog.BatchUpdate{Name: inSym, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(dstWithLog), NoDeref: true},
			); err != nil {
				t.Fatalf("seed inSym & dstWithLog: %v", err)
			}
			_, symTrErr := hs.TransferHistory(ctx, reflog.TransferRequest{
				Source:      inSym,
				Destination: dstWithLog,
				Committer:   testCommitter(1700000102),
			})
			var symIHO *reflog.InvalidHistoryOpError
			if !errors.As(symTrErr, &symIHO) || symIHO.Result == nil || !symIHO.Result.LogExists || symIHO.Result.OldSourceRef.Target() != dstWithLog {
				t.Fatalf("TransferHistory(inSym -> dstWithLog) = (%+v, %v), want InvalidOpError with LogExists=true", symIHO, symTrErr)
			}
			if err := reference.Apply(ctx, ns,
				reference.Update{Name: inSym, Old: reference.ExpectAny(), New: reference.Delete(), NoDeref: true},
				reference.Update{Name: dstWithLog, Old: reference.ExpectAny(), New: reference.Delete()},
			); err != nil {
				t.Fatalf("cleanup inSym & dstWithLog: %v", err)
			}

			pRes, err := ns.Update(ctx, reference.Batch{
				Partial: true,
				Updates: []reference.Update{
					{
						Name: reference.MustNewName("refs/heads/bad-sym"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetSymbolic(reference.RawName("")),
					},
					{
						Name: reference.MustNewName("refs/heads/good"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(idNew),
					},
				},
			})
			if err != nil {
				t.Fatalf("Partial Update: %v", err)
			}
			if !pRes.Outcomes[0].Rejected || pRes.Outcomes[0].Kind != reference.ErrInvalidNewValue || !pRes.Outcomes[1].Applied {
				t.Fatalf("unexpected Partial Outcomes: %+v", pRes.Outcomes)
			}
		})
	}
}
