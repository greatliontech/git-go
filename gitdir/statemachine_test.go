package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"pgregory.net/rapid"
)

func TestStoreStateMachineDifferential(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objectsDir := filepath.Join(t.TempDir(), "objects")
		store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = store.Close() }()

		model := make(map[object.ID][]byte)
		var orderedIDs []object.ID
		rebuildOrdered := func() {
			orderedIDs = orderedIDs[:0]
			for id := range model {
				orderedIDs = append(orderedIDs, id)
			}
			object.SortIDs(orderedIDs)
		}

		steps := rapid.IntRange(4, 16).Draw(rt, "steps")
		for step := range steps {
			switch rapid.IntRange(0, 4).Draw(rt, "op") {
			case 0:
				data := rapid.SliceOfN(rapid.Byte(), 1, 64).Draw(rt, "blob")
				blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(data))
				if err != nil {
					rt.Fatal(err)
				}
				if step%2 == 0 {
					if err := store.LooseStore().Persist(ctx, blob); err != nil {
						rt.Fatal(err)
					}
				} else {
					if err := store.Persist(ctx, blob); err != nil {
						rt.Fatal(err)
					}
				}
				model[blob.ID()] = bytes.Clone(data)
				rebuildOrdered()
			case 1:
				if len(orderedIDs) == 0 {
					continue
				}
				target := orderedIDs[rapid.IntRange(0, len(orderedIDs)-1).Draw(rt, "readIdx")]
				obj, err := store.Object(ctx, target)
				if err != nil {
					rt.Fatalf("Object(%s): %v", target, err)
				}
				if !store.DecodedSizeIndependentMemory() {
					rt.Fatal("DecodedSizeIndependentMemory() must be true")
				}
				got, err := object.ReadAll(ctx, obj)
				if err != nil {
					rt.Fatalf("ReadAll(%s): %v", target, err)
				}
				if !bytes.Equal(got, model[target]) {
					rt.Fatalf("ReadAll(%s) mismatch", target)
				}
				resolved, err := store.ResolvePrefix(ctx, target.String()[:8])
				if err != nil && !errors.Is(err, object.ErrAmbiguousPrefix) {
					rt.Fatalf("ResolvePrefix(%s): %v", target.String()[:8], err)
				}
				if err == nil && resolved != target {
					rt.Fatalf("ResolvePrefix(%s) = %s, want %s", target.String()[:8], resolved, target)
				}
			case 2:
				if _, err := store.Repack(ctx, repack.Options{
					IncludeLoose: true,
					WriteMIDX:    step%2 == 0,
				}); err != nil {
					rt.Fatalf("Repack: %v", err)
				}
			case 3:
				if len(orderedIDs) == 0 {
					continue
				}
				victim := orderedIDs[rapid.IntRange(0, len(orderedIDs)-1).Draw(rt, "delIdx")]
				if err := store.Delete(ctx, victim); err != nil {
					rt.Fatalf("Delete(%s): %v", victim, err)
				}
				delete(model, victim)
				rebuildOrdered()
			case 4:
				var scanned []object.ID
				if err := store.Each(ctx, func(id object.ID) error {
					scanned = append(scanned, id)
					return nil
				}); err != nil {
					rt.Fatalf("Each: %v", err)
				}
				if !slices.Equal(scanned, orderedIDs) {
					rt.Fatalf("Each = %v, want %v", scanned, orderedIDs)
				}
			}
		}
	})
}

func FuzzGitdirWorktreeRoutingAndInvariants(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{1, 5, 3, 2, 7, 4, 0, 6, 9, 8})
	f.Add([]byte{255, 0, 128, 64, 32, 16, 8, 4, 2, 1})

	f.Fuzz(func(t *testing.T, script []byte) {
		ctx := context.Background()
		backend := gitdir.RefBackendFiles
		if len(script) > 0 && script[0]&1 == 1 {
			backend = gitdir.RefBackendReftable
		}
		commonDir, wt1Dir, wt2Dir := initGitdirLayout(t, backend)

		mainStore, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
			Backend:  backend,
			Files:    nativeFilesOptions(),
			Reftable: refreftable.DefaultOptions(),
		})
		if err != nil {
			t.Fatalf("OpenReferences main: %v", err)
		}
		wt1, err := mainStore.OpenWorktree(ctx, wt1Dir, "wt1")
		if err != nil {
			t.Fatalf("OpenWorktree wt1: %v", err)
		}
		wt2, err := mainStore.OpenWorktree(ctx, wt2Dir, "wt2")
		if err != nil {
			t.Fatalf("OpenWorktree wt2: %v", err)
		}

		views := []*gitdir.ReferenceStore{mainStore, wt1, wt2}
		privShadows := []map[string]reference.Value{
			{},
			{},
			{},
		}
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

		for i := 1; i+2 < len(script) && i < 40; i += 3 {
			vIdx := int(script[i]) % len(views)
			nIdx := int(script[i+1]) % len(candidateNames)
			op := script[i+2]

			view := views[vIdx]
			nameStr := candidateNames[nIdx]
			name := reference.MustNewName(nameStr)
			id := sampleID(object.SHA1, (op%15)+1)

			var upd reflog.BatchUpdate
			switch op % 4 {
			case 0, 1:
				upd = reflog.BatchUpdate{
					Name:    name,
					Old:     reference.ExpectAny(),
					New:     reference.SetDirect(id),
					NoDeref: true,
					Log:     opt.Of(reflog.Input{Committer: sampleIdent(int64(100 + i)), Message: "fuzz set"}),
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

			_, err := mustLogStore(t, view).UpdateWithLog(ctx, reflog.Batch{Updates: []reflog.BatchUpdate{upd}})
			if err == nil {
				isPriv := gitdir.IsWorktreePrivateName(name)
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

		// Assert view isolation & sharing invariants across all 3 views!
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
				nameStr := r.Name
				if prevName != "" && !(prevName < nameStr) {
					t.Fatalf("view %d Each out of unsigned-byte order: %q >= %q", vIdx, prevName, nameStr)
				}
				prevName = nameStr
				gotCount++
				wantVal, ok := expected[nameStr]
				if !ok {
					t.Fatalf("view %d Each yielded unexpected ref %q = %v", vIdx, nameStr, r.Value)
				}
				if r.Value != wantVal {
					t.Fatalf("view %d Each(%q) = %v, want %v", vIdx, nameStr, r.Value, wantVal)
				}
				return nil
			}); err != nil {
				t.Fatalf("view %d Each failed: %v", vIdx, err)
			}
			if gotCount != len(expected) {
				t.Fatalf("view %d Each count = %d, want %d (expected=%v)", vIdx, gotCount, len(expected), expected)
			}
		}
	})
}

func TestInjectedCommonAndWorktreeBricksAndRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. History-free *refmem.PureStore bricks composed via partition.New with gitdir.IsWorktreePrivatePath.
	commonPure, storeErr := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr)
	}
	wt1Pure, storeErr2 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr2)
	}
	wt2Pure, storeErr3 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr3)
	}
	privMatcher := pattern.Func(gitdir.IsWorktreePrivatePath)

	mainInj := partition.New(commonPure, partition.Options{
		PrivateNames: privMatcher,
	})
	wt1Inj := partition.New(commonPure, partition.Options{
		Private:      wt1Pure,
		PrivateNames: privMatcher,
	})
	wt2Inj := partition.New(commonPure, partition.Options{
		Private:      wt2Pure,
		PrivateNames: privMatcher,
	})

	id1 := sampleID(object.SHA1, 0x11)
	id2 := sampleID(object.SHA1, 0x22)
	id3 := sampleID(object.SHA1, 0x33)
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	priv := reference.MustNewName("refs/worktree/local")

	if err := reference.Apply(ctx, mainInj,
		reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
		reference.Update{Name: main, New: reference.SetDirect(id1)},
		reference.Update{Name: priv, New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatalf("mainInj Apply: %v", err)
	}
	if _, err := wt1Inj.Lookup(ctx, priv); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("wt1Inj saw mainInj private ref in commonPure: %v", err)
	}
	if err := reference.Apply(ctx, wt1Inj,
		reference.Update{Name: head, NoDeref: true, New: reference.SetDirect(id2)},
		reference.Update{Name: priv, New: reference.SetDirect(id2)},
	); err != nil {
		t.Fatalf("wt1Inj Apply: %v", err)
	}
	if err := reference.Apply(ctx, wt2Inj,
		reference.Update{Name: priv, New: reference.SetDirect(id3)},
	); err != nil {
		t.Fatalf("wt2Inj Apply: %v", err)
	}
	if v, err := mainInj.Lookup(ctx, priv); err != nil || v.TargetID() != id1 {
		t.Fatalf("mainInj.Lookup(priv) = (%v, %v), want %s", v, err, id1)
	}
	if v, err := wt1Inj.Lookup(ctx, priv); err != nil || v.TargetID() != id2 {
		t.Fatalf("wt1Inj.Lookup(priv) = (%v, %v), want %s", v, err, id2)
	}
	if v, err := wt2Inj.Lookup(ctx, priv); err != nil || v.TargetID() != id3 {
		t.Fatalf("wt2Inj.Lookup(priv) = (%v, %v), want %s", v, err, id3)
	}

	// 2. Rapid property check over partition.New + gitdir.IsWorktreePrivatePath per-worktree routing.
	rapid.Check(t, func(rt *rapid.T) {
		cStore, storeErr4 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr4 != nil {
			rt.Fatalf("refmem.New: %v", storeErr4)
		}
		wStore, storeErr5 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr5 != nil {
			rt.Fatalf("refmem.New: %v", storeErr5)
		}
		gdMain := partition.New(cStore, partition.Options{
			PrivateNames: privMatcher,
		})
		gdWT := partition.New(cStore, partition.Options{
			Private:      wStore,
			PrivateNames: privMatcher,
		})

		names := []string{
			"HEAD",
			"ORIG_HEAD",
			"refs/worktree/a",
			"refs/bisect/bad",
			"refs/rewritten/x",
			"refs/heads/main",
			"refs/heads/topic",
			"refs/tags/v1",
		}
		sharedRef := make(map[string]reference.Value)
		mainPriv := make(map[string]reference.Value)
		wtPriv := make(map[string]reference.Value)

		steps := rapid.IntRange(1, 15).Draw(rt, "steps")
		for range steps {
			useWT := rapid.Bool().Draw(rt, "useWT")
			nameStr := rapid.SampledFrom(names).Draw(rt, "name")
			name := reference.MustNewName(nameStr)
			del := rapid.Bool().Draw(rt, "del")
			b := rapid.ByteMin(1).Draw(rt, "byte")
			val := reference.SetDirect(sampleID(object.SHA1, b)).Value()

			view := gdMain
			privMap := mainPriv
			if useWT {
				view = gdWT
				privMap = wtPriv
			}
			var upd reference.Update
			if del {
				upd = reference.Update{Name: name, Old: reference.ExpectAny(), New: reference.Delete(), NoDeref: true}
			} else {
				upd = reference.Update{Name: name, Old: reference.ExpectAny(), New: reference.SetValue(val), NoDeref: true}
			}
			if _, err := view.Update(ctx, reference.Batch{Updates: []reference.Update{upd}}); err != nil {
				rt.Fatalf("Update(%s) failed: %v", nameStr, err)
			}
			if gitdir.IsWorktreePrivateName(name) {
				if del {
					delete(privMap, nameStr)
				} else {
					privMap[nameStr] = val
				}
			} else {
				if del {
					delete(sharedRef, nameStr)
				} else {
					sharedRef[nameStr] = val
				}
			}
		}

		for _, checkView := range []struct {
			view *partition.Store
			priv map[string]reference.Value
		}{
			{gdMain, mainPriv},
			{gdWT, wtPriv},
		} {
			for _, nameStr := range names {
				name := reference.MustNewName(nameStr)
				var want reference.Value
				var wantOK bool
				if gitdir.IsWorktreePrivateName(name) {
					want, wantOK = checkView.priv[nameStr]
				} else {
					want, wantOK = sharedRef[nameStr]
				}
				got, err := checkView.view.Lookup(ctx, name)
				if !wantOK {
					if !errors.Is(err, reference.ErrNotExist) {
						rt.Fatalf("Lookup(%s) = (%v, %v), want ErrNotExist", nameStr, got, err)
					}
				} else if err != nil || got != want {
					rt.Fatalf("Lookup(%s) = (%v, %v), want %v", nameStr, got, err, want)
				}
			}
		}
	})
}
