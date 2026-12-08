package refreftable_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"pgregory.net/rapid"
)

func FuzzReftableStoreOperationsAndInvariants(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11})
	f.Add([]byte{15, 2, 1, 4, 3, 2, 5, 0, 7, 1, 9, 2, 6, 0})
	f.Add([]byte{1, 1, 1, 2, 2, 2, 6, 1, 3, 0, 8, 0})

	refPool := []string{
		"HEAD",
		"refs/heads/a",
		"refs/heads/b",
		"refs/heads/sub/x",
		"refs/tags/t1",
		"refs/remotes/origin/main",
	}

	f.Fuzz(func(t *testing.T, script []byte) {
		ctx := context.Background()
		stackDir := filepath.Join(t.TempDir(), "reftable")
		if err := os.MkdirAll(stackDir, 0o755); err != nil {
			t.Fatal(err)
		}

		rtStore, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{
			Writer: reftable.WriterOptions{BlockSize: 512, RestartInterval: 2, WriteObjectIndex: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		memStore, storeErr := refmem.New(object.SHA1, refmem.Options{
			HistoryRetention: reflog.RetentionSurvivesSymbolicDelete,
		})
		if storeErr != nil {
			t.Fatalf("refmem.New: %v", storeErr)
		}

		seenImmutableDigests := make(map[string][]byte)
		checkImmutableAndLocks := func() {
			t.Helper()
			entries, rErr := os.ReadDir(stackDir)
			if rErr != nil {
				t.Fatal(rErr)
			}
			listData, lErr := os.ReadFile(filepath.Join(stackDir, "tables.list"))
			if lErr == nil {
				listed, pErr := reftable.ParseTablesList(listData)
				if pErr != nil {
					t.Fatalf("corrupt tables.list: %v", pErr)
				}
				for _, base := range listed {
					raw, fErr := os.ReadFile(filepath.Join(stackDir, base))
					if fErr != nil {
						t.Fatalf("listed table %s unreadable: %v", base, fErr)
					}
					if prev, ok := seenImmutableDigests[base]; ok && !bytes.Equal(prev, raw) {
						t.Fatalf("REQ-reftable-table-immutable violated: listed table %s mutated!", base)
					}
					seenImmutableDigests[base] = bytes.Clone(raw)
				}
			}
			for _, de := range entries {
				if strings.HasSuffix(de.Name(), ".lock") {
					t.Fatalf("REQ-reftable-release violated: lockfile %s left behind", de.Name())
				}
				if prev, ok := seenImmutableDigests[de.Name()]; ok {
					raw, fErr := os.ReadFile(filepath.Join(stackDir, de.Name()))
					if fErr == nil && !bytes.Equal(raw, prev) {
						t.Fatalf("REQ-reftable-table-immutable violated on retained table %s", de.Name())
					}
				}
			}
		}

		var ts int64 = 1700000000
		for i := 0; i+1 < len(script); i += 2 {
			op := script[i] % 7
			arg := script[i+1]
			ts++

			name := reference.RawName(refPool[int(arg)%len(refPool)])
			id := testID(object.SHA1, (arg%5)+1)
			peeled := testID(object.SHA1, (arg%5)+10)

			switch op {
			case 0: // Set Direct or Peeled with non-dangling log
				var val reference.Value
				if arg&0x20 != 0 && strings.HasPrefix(name.String(), "refs/tags/") {
					val = mustDirectPeeled(id, peeled)
				} else {
					val = reference.MustDirect(id)
				}
				var lw opt.Val[reflog.Input]
				if arg&0x10 != 0 {
					var symMsg opt.Val[string]
					if arg&0x08 != 0 {
						symMsg = opt.Of(fmt.Sprintf("sym-%d", ts))
					}
					lw = opt.Of(reflog.Input{
						Committer:     testIdent(ts),
						Message:       fmt.Sprintf("set-%d", ts),
						SymrefMessage: symMsg,
					})
				}
				var tracked opt.Val[reference.Name]
				if arg&0x80 != 0 {
					tracked = opt.Of(reference.MustNewName("HEAD"))
				}
				u := reflog.BatchUpdate{
					Name:    name,
					Old:     reference.ExpectAny(),
					New:     reference.SetValue(val),
					NoDeref: name.String() == "HEAD",
					Log:     lw,
				}
				_, errRT := rtStore.UpdateWithLog(ctx, reflog.Batch{TrackedSymref: tracked, Updates: []reflog.BatchUpdate{u}, Partial: arg&0x40 != 0})
				_, errMem := memStore.UpdateWithLog(ctx, reflog.Batch{TrackedSymref: tracked, Updates: []reflog.BatchUpdate{u}, Partial: arg&0x40 != 0})
				if (errRT == nil) != (errMem == nil) {
					t.Fatalf("Set(%s) err mismatch: rt=%v mem=%v", name, errRT, errMem)
				}

			case 1: // Set Symbolic (without log so dangling 0->0 marker difference doesn't skew entry count)
				target := reference.MustNewName(refPool[(int(arg>>2)%5)+1])
				u := reference.Update{
					Name:    name,
					Old:     reference.ExpectAny(),
					New:     reference.SetSymbolic(target),
					NoDeref: true,
				}
				_, errRT := rtStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				_, errMem := memStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				if (errRT == nil) != (errMem == nil) {
					t.Fatalf("SetSymbolic(%s->%s) err mismatch: rt=%v mem=%v", name, target, errRT, errMem)
				}

			case 2: // Delete (NoDeref)
				u := reference.Update{
					Name:    name,
					Old:     reference.ExpectAny(),
					New:     reference.Delete(),
					NoDeref: true,
				}
				_, errRT := rtStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				_, errMem := memStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				if (errRT == nil) != (errMem == nil) {
					t.Fatalf("Delete(%s) err mismatch: rt=%v mem=%v", name, errRT, errMem)
				}

			case 3: // Multi-update CAS batch (potentially conflict-free swap)
				n2 := reference.RawName(refPool[(int(arg)+2)%len(refPool)])
				if n2 != name {
					updates := []reference.Update{
						{Name: name, Old: reference.ExpectAny(), New: reference.Delete(), NoDeref: true},
						{Name: n2, Old: reference.ExpectAny(), New: reference.SetDirect(id), NoDeref: true},
					}
					_, errRT := rtStore.Update(ctx, reference.Batch{Updates: updates, Partial: arg&1 != 0})
					_, errMem := memStore.Update(ctx, reference.Batch{Updates: updates, Partial: arg&1 != 0})
					if (errRT == nil) != (errMem == nil) {
						t.Fatalf("MultiUpdate err mismatch: rt=%v mem=%v", errRT, errMem)
					}
				}

			case 4: // AppendHistory (with non-zero NewID)
				req := reflog.AppendRequest{
					Name:      name,
					OldID:     reference.NullID(object.SHA1),
					NewID:     id,
					Committer: testIdent(ts),
					Message:   fmt.Sprintf("append %d", ts),
				}
				errRT := rtStore.AppendHistory(ctx, req)
				errMem := memStore.AppendHistory(ctx, req)
				if (errRT == nil) != (errMem == nil) {
					t.Fatalf("AppendHistory err mismatch: rt=%v mem=%v", errRT, errMem)
				}

			case 5: // Compact (auto or full)
				_, cErr := rtStore.Compact(ctx, reftable.CompactOptions{Auto: arg&1 != 0})
				if cErr != nil {
					t.Fatalf("Compact failed: %v", cErr)
				}

			case 6: // DeleteHistory (RemoveAll)
				req := reflog.DeleteRequest{Name: name, RemoveAll: true}
				_, errRT := rtStore.DeleteHistory(ctx, req)
				_, errMem := memStore.DeleteHistory(ctx, req)
				if (errRT == nil) != (errMem == nil) {
					t.Fatalf("DeleteHistory(RemoveAll) err mismatch: rt=%v mem=%v", errRT, errMem)
				}
			}

			checkImmutableAndLocks()
		}

		// Final differential equivalence check across Each, Lookup, RefsForObject, History, HasHistory, HistoryNames.
		var rtRefs, memRefs []reference.Ref
		if err := rtStore.Each(ctx, "", func(r reference.Ref) error {
			rtRefs = append(rtRefs, r)
			return nil
		}); err != nil {
			t.Fatalf("rtStore.Each: %v", err)
		}
		if err := memStore.Each(ctx, "", func(r reference.Ref) error {
			memRefs = append(memRefs, r)
			return nil
		}); err != nil {
			t.Fatalf("memStore.Each: %v", err)
		}
		if len(rtRefs) != len(memRefs) {
			t.Fatalf("Each count mismatch: rt=%+v vs mem=%+v", rtRefs, memRefs)
		}
		for idx := range rtRefs {
			if rtRefs[idx].Name != memRefs[idx].Name || rtRefs[idx].Value != memRefs[idx].Value {
				t.Fatalf("Each[%d] mismatch: rt=%+v vs mem=%+v", idx, rtRefs[idx], memRefs[idx])
			}
		}

		for _, raw := range refPool {
			n := reference.RawName(raw)
			vRT, eRT := rtStore.Lookup(ctx, n)
			vMem, eMem := memStore.Lookup(ctx, n)
			if (eRT == nil) != (eMem == nil) || vRT != vMem {
				t.Fatalf("Lookup(%s) mismatch: rt=(%v,%v) mem=(%v,%v)", raw, vRT, eRT, vMem, eMem)
			}

			hRT, heRT := rtStore.History(ctx, n)
			hMem, heMem := memStore.History(ctx, n)
			if heRT != nil || heMem != nil || !slices.Equal(hRT, hMem) {
				t.Fatalf("History(%s) mismatch: rt=(%+v,%v) mem=(%+v,%v)", raw, hRT, heRT, hMem, heMem)
			}

			hasRT, _ := rtStore.HasHistory(ctx, n)
			hasMem, _ := memStore.HasHistory(ctx, n)
			if hasRT != hasMem {
				t.Fatalf("HasHistory(%s) mismatch: rt=%v mem=%v", raw, hasRT, hasMem)
			}
		}

		for k := byte(1); k <= 5; k++ {
			oid := testID(object.SHA1, k)
			rRT, err1 := rtStore.RefsForObject(ctx, oid)
			rMem, err2 := memStore.RefsForObject(ctx, oid)
			if err1 != nil || err2 != nil || !slices.Equal(rRT, rMem) {
				t.Fatalf("RefsForObject(%s) mismatch: rt=%v (%v) vs mem=%v (%v)", oid, rRT, err1, rMem, err2)
			}
		}
		_ = bytes.Equal
		_ = sync.Mutex{}
	})
}

func TestReftableStoreRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	head := reference.MustNewName("HEAD")

	rapid.Check(t, func(rt *rapid.T) {
		stackDir := filepath.Join(t.TempDir(), "reftable")
		if err := os.MkdirAll(stackDir, 0o755); err != nil {
			rt.Fatal(err)
		}
		rtStore, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{
			TrackedSymref:  head,
			RetargetSymref: head,
		})
		if err != nil {
			rt.Fatal(err)
		}
		memStore, storeErr2 := refmem.New(object.SHA1, refmem.Options{
			HistoryRetention: reflog.RetentionSurvivesSymbolicDelete,
			TrackedSymref:    head,
			RetargetSymref:   head,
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
			testID(object.SHA1, 1),
			testID(object.SHA1, 2),
			testID(object.SHA1, 3),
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
				_, errRT := rtStore.UpdateWithLog(ctx, reflog.Batch{Updates: []reflog.BatchUpdate{bu}})
				_, errMem := memStore.UpdateWithLog(ctx, reflog.Batch{Updates: []reflog.BatchUpdate{bu}})
				if (errRT == nil) != (errMem == nil) {
					rt.Fatalf("step %d UpdateWithLog(%s) errRT=%v errMem=%v", step, name, errRT, errMem)
				}
			case 1: // Delete
				name := rapid.SampledFrom(candidates[1:]).Draw(rt, "delName")
				u := reference.Update{Name: name, New: reference.Delete()}
				_, errRT := rtStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				_, errMem := memStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				if (errRT == nil) != (errMem == nil) {
					rt.Fatalf("step %d Delete(%s) errRT=%v errMem=%v", step, name, errRT, errMem)
				}
			case 2: // Compact (auto or full)
				auto := rapid.Bool().Draw(rt, "auto")
				if _, err := rtStore.Compact(ctx, reftable.CompactOptions{Auto: auto}); err != nil {
					rt.Fatalf("step %d Compact(auto=%v): %v", step, auto, err)
				}
			case 3: // Set HEAD symbolic
				target := rapid.SampledFrom(candidates[1:]).Draw(rt, "symTarget")
				u := reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(target)}
				_, errRT := rtStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				_, errMem := memStore.Update(ctx, reference.Batch{Updates: []reference.Update{u}})
				if (errRT == nil) != (errMem == nil) {
					rt.Fatalf("step %d SetSymbolic(%s) errRT=%v errMem=%v", step, target, errRT, errMem)
				}
			}

			var rtRefs, memRefs []reference.Ref
			if err := rtStore.Each(ctx, "", func(r reference.Ref) error {
				rtRefs = append(rtRefs, r)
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
			if !slices.EqualFunc(rtRefs, memRefs, func(a, b reference.Ref) bool {
				return a.Name == b.Name && a.Value == b.Value
			}) {
				rt.Fatalf("step %d Each mismatch:\nrt=%v\nmem=%v", step, rtRefs, memRefs)
			}
		}
	})
}

func FuzzReftablePartitionWorktreeRoutingAndInvariants(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{1, 5, 3, 2, 7, 4, 0, 6, 9, 8})
	f.Add([]byte{255, 0, 128, 64, 32, 16, 8, 4, 2, 1})

	f.Fuzz(func(t *testing.T, script []byte) {
		ctx := context.Background()
		sharedStack, peer1Stack, peer2Stack := initReftablePartitionStacks(t)

		mainStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
			SharedStackDir: sharedStack,
			Format:         object.SHA1,
			Reftable:       refreftable.DefaultOptions(),
			PrivateNames:   isWorktreePrivateName,
		})
		if err != nil {
			t.Fatalf("OpenPartition main: %v", err)
		}
		peer1, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{PrivateStackDir: peer1Stack})
		if err != nil {
			t.Fatalf("OpenPeer peer1: %v", err)
		}
		peer2, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{PrivateStackDir: peer2Stack})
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
			id := testID(object.SHA1, (op%15)+1)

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
					New:     reference.Delete(),
					NoDeref: true,
				}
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

		for _, stackDir := range []string{sharedStack, peer1Stack, peer2Stack} {
			entries, rErr := os.ReadDir(stackDir)
			if rErr != nil {
				t.Fatal(rErr)
			}
			for _, de := range entries {
				if strings.HasSuffix(de.Name(), ".lock") {
					t.Fatalf("lockfile %s left behind in %s", de.Name(), stackDir)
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
