package reffiles_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"pgregory.net/rapid"
)

func FuzzFilesStoreOperationsAndInvariants(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{2, 5, 1, 6, 3, 4, 0, 7})
	f.Add([]byte{1, 1, 4, 2, 3, 6, 5})

	f.Fuzz(func(t *testing.T, ops []byte) {
		ctx := context.Background()
		root := t.TempDir()
		fsStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			EnablePackedRefs:  true,
			LooseLockTimeout:  0,
			PackedLockTimeout: 0,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		memOracle, storeErr := refmem.New(object.SHA1, refmem.Options{
			HistoryRetention: reflog.RetentionDeletedOnRefDelete,
		})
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
			reference.MustNewName("refs/heads/b"),
			reference.MustNewName("refs/tags/v1"),
		}

		checkInvariants := func() {
			var fsNames, memNames []string
			fsVals := make(map[string]reference.Value)
			memVals := make(map[string]reference.Value)
			keys := make(map[string]struct{})
			var prev string
			if err := fsStore.Each(ctx, "", func(r reference.Ref) error {
				if r.Name <= prev {
					t.Fatalf("fsStore.Each out of order: %q after %q", r.Name, prev)
				}
				prev = r.Name
				fsNames = append(fsNames, r.Name)
				fsVals[r.Name] = r.Value
				keys[r.Name] = struct{}{}
				return nil
			}); err != nil {
				t.Fatalf("fsStore.Each: %v", err)
			}
			if p, d, bad := reference.FindPrefixConflict(keys); bad {
				t.Fatalf("fsStore holds prefix conflict %q vs %q", p, d)
			}
			if err := memOracle.Each(ctx, "", func(r reference.Ref) error {
				memNames = append(memNames, r.Name)
				memVals[r.Name] = r.Value
				return nil
			}); err != nil {
				t.Fatalf("memOracle.Each: %v", err)
			}
			if !slices.Equal(fsNames, memNames) {
				t.Fatalf("ref name mismatch: files=%v vs mem=%v", fsNames, memNames)
			}
			for _, k := range fsNames {
				fv, mv := fsVals[k], memVals[k]
				if fv.Kind() != mv.Kind() || fv.TargetID() != mv.TargetID() || fv.Target() != mv.Target() {
					t.Fatalf("value mismatch for %s: files=%v vs mem=%v", k, fv, mv)
				}
			}
		}

		for idx, op := range ops {
			if idx >= 18 {
				break
			}
			n1 := names[int(op)%len(names)]
			n2 := names[(int(op)+1)%len(names)]
			id := ids[int(op)%len(ids)]
			ident := testIdent(int64(1000 + idx))

			switch op % 7 {
			case 0: // Direct update (with and without opt-in TrackedSymref)
				var tracked opt.Val[reference.Name]
				if op&0x40 != 0 {
					tracked = opt.Of(names[0])
				}
				u := reflog.BatchUpdate{
					Name:    n1,
					NoDeref: op&0x80 != 0,
					New:     reference.SetDirect(id),
					Log:     opt.Of(reflog.Input{Committer: ident, Message: "set"}),
				}
				_, err1 := fsStore.UpdateWithLog(ctx, reflog.Batch{TrackedSymref: tracked, Updates: []reflog.BatchUpdate{u}})
				_, err2 := memOracle.UpdateWithLog(ctx, reflog.Batch{TrackedSymref: tracked, Updates: []reflog.BatchUpdate{u}})
				if (err1 == nil) != (err2 == nil) {
					t.Fatalf("step %d direct update parity mismatch: files=%v vs mem=%v", idx, err1, err2)
				}
			case 1: // Symbolic update
				u := reflog.BatchUpdate{
					Name:    n1,
					NoDeref: true,
					New:     reference.SetSymbolic(n2),
					Log:     opt.Of(reflog.Input{Committer: ident, Message: "sym"}),
				}
				_, err1 := fsStore.UpdateWithLog(ctx, reflog.Batch{Updates: []reflog.BatchUpdate{u}})
				_, err2 := memOracle.UpdateWithLog(ctx, reflog.Batch{Updates: []reflog.BatchUpdate{u}})
				if (err1 == nil) != (err2 == nil) {
					t.Fatalf("step %d symbolic update parity mismatch: files=%v vs mem=%v", idx, err1, err2)
				}
			case 2: // One-batch D/F swap or pair update
				if n1 != n2 {
					b := reference.Batch{
						Updates: []reference.Update{
							{Name: n1, NoDeref: true, New: reference.Delete()},
							{Name: n2, NoDeref: true, New: reference.SetDirect(id)},
						},
					}
					_, err1 := fsStore.Update(ctx, b)
					_, err2 := memOracle.Update(ctx, b)
					if (err1 == nil) != (err2 == nil) {
						t.Fatalf("step %d swap parity mismatch: files=%v vs mem=%v", idx, err1, err2)
					}
				}
			case 3: // Delete
				u := reference.Update{Name: n1, NoDeref: true, New: reference.Delete()}
				_, err1 := fsStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				_, err2 := memOracle.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				if (err1 == nil) != (err2 == nil) {
					t.Fatalf("step %d delete parity mismatch: files=%v vs mem=%v", idx, err1, err2)
				}
			case 4: // PackRefs maintenance (leaves visible refs and retained history identical!)
				if _, pErr := fsStore.PackRefs(ctx, reffiles.PackOptions{Prune: op&0x40 != 0}); pErr != nil {
					t.Fatalf("PackRefs: %v", pErr)
				}
			case 5: // AppendHistory on existing ref + RootSource check
				if _, lErr := fsStore.Lookup(ctx, n1); lErr == nil {
					req := reflog.AppendRequest{
						Name:      n1,
						OldID:     reference.NullID(object.SHA1),
						NewID:     id,
						Committer: ident,
						Message:   "append",
					}
					if err := fsStore.AppendHistory(ctx, req); err != nil {
						t.Fatalf("fsStore.AppendHistory: %v", err)
					}
					if err := memOracle.AppendHistory(ctx, req); err != nil {
						t.Fatalf("memOracle.AppendHistory: %v", err)
					}
				}
			case 6: // TransferHistory (with and without opt-in RetargetSymref)
				var retarget opt.Val[reference.Name]
				if op&0x40 != 0 {
					retarget = opt.Of(names[0])
				}
				req := reflog.TransferRequest{
					Source:          n1,
					Destination:     n2,
					Copy:            op&0x80 != 0,
					Committer:       ident,
					Message:         "transfer",
					RecordLog:       op&0x20 != 0,
					RetargetSymref:  retarget,
					RecordSymrefLog: op&0x10 != 0,
				}
				_, err1 := fsStore.TransferHistory(ctx, req)
				_, err2 := memOracle.TransferHistory(ctx, req)
				if (err1 == nil) != (err2 == nil) {
					t.Fatalf("step %d transfer parity mismatch: files=%v vs mem=%v", idx, err1, err2)
				}
			}
			checkInvariants()
		}
	})
}

func TestFilesStoreRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	head := reference.MustNewName("HEAD")

	rapid.Check(t, func(rt *rapid.T) {
		root := t.TempDir()
		opts := reffiles.DefaultOptions()
		opts.TrackedSymref = head
		opts.RetargetSymref = head
		fsStore, err := reffiles.Open(ctx, root, object.SHA1, opts)
		if err != nil {
			rt.Fatal(err)
		}
		memStore, storeErr2 := refmem.New(object.SHA1, refmem.Options{
			TrackedSymref:  head,
			RetargetSymref: head,
		})
		if storeErr2 != nil {
			rt.Fatalf("refmem.New: %v", storeErr2)
		}

		candidates := []reference.Name{
			reference.MustNewName("HEAD"),
			reference.MustNewName("refs/heads/main"),
			reference.MustNewName("refs/heads/feature/a"),
			reference.MustNewName("refs/heads/feature"),
			reference.MustNewName("refs/tags/v1"),
		}
		oids := []object.ID{
			oid(t, object.SHA1, '1'),
			oid(t, object.SHA1, '2'),
			oid(t, object.SHA1, '3'),
		}

		steps := rapid.IntRange(1, 12).Draw(rt, "steps")
		for step := 0; step < steps; step++ {
			op := rapid.IntRange(0, 3).Draw(rt, "op")
			switch op {
			case 0: // Direct update with log
				name := rapid.SampledFrom(candidates[1:]).Draw(rt, "name")
				id := rapid.SampledFrom(oids).Draw(rt, "id")
				bu := reflog.BatchUpdate{
					Name: name,
					New:  reference.SetDirect(id),
					Log:  opt.Of(reflog.Input{Committer: testIdent(int64(step + 1)), Message: fmt.Sprintf("step-%d", step)}),
				}
				_, errFS := fsStore.UpdateWithLog(ctx, reflog.Batch{Updates: []reflog.BatchUpdate{bu}})
				_, errMem := memStore.UpdateWithLog(ctx, reflog.Batch{Updates: []reflog.BatchUpdate{bu}})
				if (errFS == nil) != (errMem == nil) {
					rt.Fatalf("step %d UpdateWithLog(%s) errFS=%v errMem=%v", step, name, errFS, errMem)
				}
			case 1: // Delete
				name := rapid.SampledFrom(candidates[1:]).Draw(rt, "delName")
				u := reference.Update{Name: name, New: reference.Delete()}
				_, errFS := fsStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				_, errMem := memStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				if (errFS == nil) != (errMem == nil) {
					rt.Fatalf("step %d Delete(%s) errFS=%v errMem=%v", step, name, errFS, errMem)
				}
			case 2: // PackRefs on files store (must preserve logical equivalence with memStore)
				prune := rapid.Bool().Draw(rt, "prune")
				if _, err := fsStore.PackRefs(ctx, reffiles.PackOptions{Prune: prune}); err != nil {
					rt.Fatalf("step %d PackRefs(prune=%v): %v", step, prune, err)
				}
			case 3: // Set HEAD symbolic
				target := rapid.SampledFrom(candidates[1:]).Draw(rt, "symTarget")
				u := reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(target)}
				_, errFS := fsStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				_, errMem := memStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				if (errFS == nil) != (errMem == nil) {
					rt.Fatalf("step %d SetSymbolic(%s) errFS=%v errMem=%v", step, target, errFS, errMem)
				}
			}

			var fsRefs, memRefs []reference.Ref
			if err := fsStore.Each(ctx, "", func(r reference.Ref) error {
				fsRefs = append(fsRefs, r)
				return nil
			}); err != nil {
				rt.Fatal(err)
			}
			if err := memStore.Each(ctx, "", func(r reference.Ref) error {
				memRefs = append(memRefs, r)
				return nil
			}); err != nil {
				rt.Fatal(err)
			}
			if !slices.EqualFunc(fsRefs, memRefs, func(a, b reference.Ref) bool {
				return a.Name == b.Name && a.Value == b.Value
			}) {
				rt.Fatalf("step %d Each mismatch:\nfs=%v\nmem=%v", step, fsRefs, memRefs)
			}
		}
	})
}

func FuzzFilesPartitionWorktreeRoutingAndInvariants(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{1, 5, 3, 2, 7, 4, 0, 6, 9, 8})
	f.Add([]byte{255, 0, 128, 64, 32, 16, 8, 4, 2, 1})

	f.Fuzz(func(t *testing.T, script []byte) {
		ctx := context.Background()
		sharedDir, peer1Dir, peer2Dir := initFilesPartitionDirs(t)

		mainStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			SharedDir:    sharedDir,
			Format:       object.SHA1,
			Files:        reffiles.DefaultOptions(),
			PrivateNames: isWorktreePrivateName,
		})
		if err != nil {
			t.Fatalf("OpenPartition main: %v", err)
		}
		peer1, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{PrivateDir: peer1Dir})
		if err != nil {
			t.Fatalf("OpenPeer peer1: %v", err)
		}
		peer2, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{PrivateDir: peer2Dir})
		if err != nil {
			t.Fatalf("OpenPeer peer2: %v", err)
		}

		views := []*partition.Store{mainStore, peer1, peer2}
		privShadows := []map[string]reference.Value{{}, {}, {}}
		sharedShadow := make(map[string]reference.Value)

		candidateNames := []string{
			"HEAD",
			"ORIG_HEAD",
			"refs/worktree/a",
			"refs/bisect/bad",
			"refs/rewritten/one",
			"refs/heads/main",
			"refs/heads/dev",
			"refs/worktree",
			"refs/bisect",
			"refs/tags/v1",
		}

		for i := 0; i+2 < len(script) && i < 36; i += 3 {
			vIdx := int(script[i]) % len(views)
			nIdx := int(script[i+1]) % len(candidateNames)
			op := script[i+2]

			view := views[vIdx]
			nameStr := candidateNames[nIdx]
			name := reference.MustNewName(nameStr)
			id := oid(t, object.SHA1, '1'+byte(op%9))

			var upd reflog.BatchUpdate
			switch op % 4 {
			case 0, 1:
				upd = reflog.BatchUpdate{
					Name:    name,
					Old:     reference.ExpectAny(),
					New:     reference.SetDirect(id),
					NoDeref: true,
					Log:     opt.Of(reflog.Input{Committer: testIdent(int64(100 + i)), Message: "fuzz set"}),
				}
			case 2:
				target := reference.MustNewName("refs/heads/main")
				if op&8 != 0 {
					target = reference.MustNewName("refs/worktree/a")
				}
				upd = reflog.BatchUpdate{
					Name:    name,
					Old:     reference.ExpectAny(),
					New:     reference.SetSymbolic(target),
					NoDeref: true,
				}
			case 3:
				upd = reflog.BatchUpdate{
					Name:    name,
					Old:     reference.ExpectAny(),
					New:     reference.SetValue(reference.Value{}),
					NoDeref: true,
				}
				upd.New = reference.Delete()
			}

			if _, err := mustLogStore(t, view).UpdateWithLog(ctx, reflog.Batch{Updates: []reflog.BatchUpdate{upd}}); err == nil {
				isPriv := isWorktreePrivateName(name)
				if upd.New.Kind() == reference.UpdateDelete {
					if isPriv {
						delete(privShadows[vIdx], nameStr)
					} else {
						delete(sharedShadow, nameStr)
					}
				} else {
					if isPriv {
						privShadows[vIdx][nameStr] = upd.New.Value()
					} else {
						sharedShadow[nameStr] = upd.New.Value()
					}
				}
			}
		}

		for vIdx, view := range views {
			expected := make(map[string]reference.Value)
			for k, v := range sharedShadow {
				expected[k] = v
			}
			for k, v := range privShadows[vIdx] {
				expected[k] = v
			}
			var prevName string
			gotCount := 0
			if err := view.Each(ctx, "", func(r reference.Ref) error {
				if prevName != "" && !(prevName < r.Name) {
					t.Fatalf("view %d Each out of order: %q >= %q", vIdx, prevName, r.Name)
				}
				prevName = r.Name
				gotCount++
				wantVal, ok := expected[r.Name]
				if !ok || r.Value != wantVal {
					t.Fatalf("view %d Each(%q) = %v, want (%v, %v)", vIdx, r.Name, r.Value, wantVal, ok)
				}
				return nil
			}); err != nil {
				t.Fatalf("view %d Each: %v", vIdx, err)
			}
			if gotCount != len(expected) {
				t.Fatalf("view %d Each count = %d, want %d", vIdx, gotCount, len(expected))
			}
		}
	})
}
