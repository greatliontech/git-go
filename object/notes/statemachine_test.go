package notes

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestNotesTreeDifferentialStateMachine(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-decode",
		"REQ-notes-layout",
		"REQ-notes-fanout",
		"REQ-notes-subtree-reuse",
		"REQ-notes-nonnotes",
		"REQ-notes-append",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		store := newMemObjectStore(format)

		// Include keys spanning diverse leading bytes so fanout directories
		// exercise multi-bucket splits and merges under varied FanoutPolicies.
		pool := make([]object.ID, 36)
		for i := range 32 {
			hi := byte(i % 16)
			lo := byte((i / 16) * 7)
			raw := make([]byte, format.RawSize())
			raw[0] = (hi << 4) | (lo & 0x0f)
			raw[1] = byte(i + 1)
			raw[format.RawSize()-1] = byte(i + 1)
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil {
				rt.Fatal(err)
			}
			pool[i] = id
		}
		for i := 32; i < len(pool); i++ {
			pool[i] = rapidNonNullID(format).Draw(rt, "extra_id")
		}

		nt, err := New(format)
		if err != nil {
			rt.Fatal(err)
		}
		refNotes := make(map[object.ID][]byte)
		refNonNotes := make(map[string][]byte)

		steps := rapid.IntRange(12, 48).Draw(rt, "steps")
		for range steps {
			op := rapid.IntRange(0, 6).Draw(rt, "op")
			target := pool[rapid.IntRange(0, len(pool)-1).Draw(rt, "target")]

			switch op {
			case 0: // Add
				force := rapid.Bool().Draw(rt, "force")
				allowEmpty := rapid.Bool().Draw(rt, "allowEmpty")
				msg := rapid.SampledFrom([][]byte{
					nil,
					[]byte("alpha\n"),
					[]byte("beta\ngamma\n"),
				}).Draw(rt, "msg")

				_, existed := refNotes[target]
				_, _, err := nt.Add(ctx, target, msg, AddOptions{
					Force:      force,
					AllowEmpty: allowEmpty,
				})
				if existed && !force {
					if !errors.Is(err, ErrNoteExists) {
						rt.Fatalf("Add expected ErrNoteExists, got %v", err)
					}
				} else {
					if err != nil {
						rt.Fatalf("Add unexpected err: %v", err)
					}
					if len(msg) == 0 && !allowEmpty {
						delete(refNotes, target)
					} else {
						refNotes[target] = bytes.Clone(msg)
					}
				}

			case 1: // Append
				allowEmpty := rapid.Bool().Draw(rt, "appendAllowEmpty")
				msg := rapid.SampledFrom([][]byte{
					nil,
					[]byte("tail\n"),
				}).Draw(rt, "appendMsg")
				_, _, err := nt.Append(ctx, target, msg, AppendOptions{
					AllowEmpty: allowEmpty,
					Separator:  "\n",
				})
				if err != nil {
					rt.Fatalf("Append unexpected err: %v", err)
				}
				prev := refNotes[target]
				var combined []byte
				combined = append(combined, prev...)
				if len(prev) > 0 && len(msg) > 0 {
					combined = append(combined, '\n')
				}
				combined = append(combined, msg...)
				if len(combined) == 0 && !allowEmpty {
					delete(refNotes, target)
				} else {
					refNotes[target] = combined
				}

			case 2: // Bulk-fill to populate many leading-byte buckets
				for _, id := range pool[:32] {
					if _, ok := refNotes[id]; !ok {
						if _, err := nt.SetBytes(ctx, id, []byte("bulk\n")); err != nil {
							rt.Fatal(err)
						}
						refNotes[id] = []byte("bulk\n")
					}
				}

			case 3: // Remove
				ignoreMissing := rapid.Bool().Draw(rt, "ignoreMissing")
				_, existed := refNotes[target]
				rem, err := nt.Remove(ctx, target, ignoreMissing)
				if !existed && !ignoreMissing {
					if !errors.Is(err, ErrNoteNotFound) {
						rt.Fatalf("Remove expected ErrNoteNotFound, got %v", err)
					}
				} else {
					if err != nil || rem != existed {
						rt.Fatalf("Remove = (%v, %v), want (%v, nil)", rem, err, existed)
					}
					delete(refNotes, target)
				}

			case 4: // Copy
				dst := pool[rapid.IntRange(0, len(pool)-1).Draw(rt, "dst")]
				force := rapid.Bool().Draw(rt, "copyForce")
				srcBytes, hasSrc := refNotes[target]
				_, hasDst := refNotes[dst]
				err := nt.Copy(ctx, target, dst, force)
				switch {
				case hasDst && !force:
					if !errors.Is(err, ErrNoteExists) {
						rt.Fatalf("Copy expected ErrNoteExists, got %v", err)
					}
				case !hasSrc:
					if !errors.Is(err, ErrNoteNotFound) {
						rt.Fatalf("Copy expected ErrNoteNotFound, got %v", err)
					}
				default:
					if err != nil {
						rt.Fatalf("Copy unexpected err: %v", err)
					}
					refNotes[dst] = bytes.Clone(srcBytes)
				}

			case 5: // Non-note insert/update/remove (including nested non-note dirs!)
				nnPath := rapid.SampledFrom([]string{
					"README.md",
					"docs/info.txt",
					"docs/sibling.txt",
					"00/non_note_meta",
				}).Draw(rt, "nnPath")
				if rapid.IntRange(0, 3).Draw(rt, "nnRemove") == 0 {
					_, existed := refNonNotes[nnPath]
					rem, err := nt.RemoveNonNote(ctx, nnPath)
					if err != nil || rem != existed {
						rt.Fatalf("RemoveNonNote(%q) = (%v, %v), want (%v, nil)", nnPath, rem, err, existed)
					}
					delete(refNonNotes, nnPath)
				} else {
					nnData := rapid.SliceOfN(rapid.SampledFrom([]byte{'x', 'y', '\n'}), 1, 8).Draw(rt, "nnData")
					blob, err := object.NewBlob(ctx, format, object.NewBytesContent(nnData))
					if err != nil {
						rt.Fatal(err)
					}
					parts := bytes.Split([]byte(nnPath), []byte{'/'})
					entry, err := object.NewEntry(string(parts[len(parts)-1]), object.ModeRegular, blob)
					if err != nil {
						rt.Fatal(err)
					}
					if err := nt.PutNonNote(ctx, nnPath, entry); err != nil {
						rt.Fatal(err)
					}
					refNonNotes[nnPath] = bytes.Clone(nnData)
				}

			case 6: // Persist + Reopen from lazy store (optionally switching FanoutPolicy)!
				snapshotBefore := maps.Clone(refNotes)
				cloned := nt.Clone()
				policyKind := rapid.IntRange(-1, 3).Draw(rt, "policyKind")
				switch policyKind {
				case -1:
					nt.SetFanoutPolicy(nil)
				case 3:
					// Dynamic low-threshold policy so Add/Remove steps cross 0 <-> 1 <-> 2.
					nt.SetFanoutPolicy(FanoutPolicyFunc(func(stats FanoutStats) int {
						total := stats.LoadedNotes + stats.UnloadedSubtrees
						if total >= 24 {
							return 2
						}
						if total >= 8 {
							return 1
						}
						return 0
					}))
				default:
					d := policyKind
					nt.SetFanoutPolicy(FanoutPolicyFunc(func(FanoutStats) int { return d }))
				}
				rootTree, err := nt.Persist(ctx, store)
				if err != nil {
					rt.Fatalf("Persist: %v", err)
				}
				storedObj, err := store.Object(ctx, rootTree.ID())
				if err != nil {
					rt.Fatalf("store.Object(rootTree): %v", err)
				}
				nt, err = Open(ctx, format, storedObj.(object.Tree))
				if err != nil {
					rt.Fatalf("Open(stored): %v", err)
				}
				// Mutating cloned must not affect nt!
				_, _ = cloned.Remove(ctx, pool[0], true)
				if b, ok := snapshotBefore[pool[0]]; ok {
					got, gotOK, gErr := nt.GetBytes(ctx, pool[0])
					if gErr != nil || !gotOK || !bytes.Equal(got, b) {
						rt.Fatalf("Clone mutation leaked into nt")
					}
				}
			}
		}

		// Final verification against refNotes and refNonNotes after Persist + Open.
		finalRoot, err := nt.Persist(ctx, store)
		if err != nil {
			rt.Fatalf("final Persist: %v", err)
		}
		finalObj, err := store.Object(ctx, finalRoot.ID())
		if err != nil {
			rt.Fatal(err)
		}
		reopened, err := Open(ctx, format, finalObj.(object.Tree))
		if err != nil {
			rt.Fatal(err)
		}
		listed, err := reopened.List(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		if len(listed) != len(refNotes) {
			rt.Fatalf("final List len = %d, want %d", len(listed), len(refNotes))
		}
		for _, item := range listed {
			gotBytes, ok, err := reopened.GetBytes(ctx, item.AnnotatedID)
			if err != nil || !ok || !bytes.Equal(gotBytes, refNotes[item.AnnotatedID]) {
				rt.Fatalf("mismatch for %s: got %q, want %q", item.AnnotatedID, gotBytes, refNotes[item.AnnotatedID])
			}
		}
		flatTree := make(map[string]object.Entry)
		collectTreePathsRecursive(rt, finalObj.(object.Tree), "", flatTree)
		for path, wantData := range refNonNotes {
			e, ok := flatTree[path]
			if !ok {
				rt.Fatalf("missing non-note %q in final built tree", path)
			}
			obj, _ := e.Object()
			raw, err := object.ReadAll(ctx, obj)
			if err != nil || !bytes.Equal(raw, wantData) {
				rt.Fatalf("non-note %q bytes = %q, want %q (err=%v)", path, raw, wantData, err)
			}
		}
	})
}
