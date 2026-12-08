package reference_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

func TestCrossStackOrderSelectionAndSwapConflicts(t *testing.T) {
	t.Parallel()
	id1, err := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	val1 := reference.MustDirect(id1)
	isPriv := func(raw string) bool {
		return strings.HasPrefix(raw, "refs/worktree/")
	}

	// 1. Disjoint updates default to shared-first.
	privLeaf := reference.MustNewName("refs/worktree/leaf")
	sharedMain := reference.MustNewName("refs/heads/main")
	sharedFirst, err := reference.ChooseCrossStackOrder(
		nil,
		[]reference.UpdateOutcome{
			{Index: 0, Update: reference.Update{Name: privLeaf, New: reference.SetValue(val1)}, Target: privLeaf, Applied: true},
			{Index: 1, Update: reference.Update{Name: sharedMain, New: reference.SetValue(val1)}, Target: sharedMain, Applied: true},
		},
		isPriv,
	)
	if err != nil || !sharedFirst {
		t.Fatalf("disjoint ChooseCrossStackOrder = (sharedFirst=%v, err=%v), want (true, nil)", sharedFirst, err)
	}

	// 2. Deleting shared "refs/worktree" while creating private "refs/worktree/topic":
	// shared-first removes "refs/worktree" before private creates "refs/worktree/topic",
	// whereas private-first has an intermediate conflict against "refs/worktree".
	sharedRoot := reference.MustNewName("refs/worktree")
	privTopic := reference.MustNewName("refs/worktree/topic")
	snapSharedRoot := map[string]reference.SnapshotEntry{
		sharedRoot.String(): {Value: val1},
	}
	outcomesSharedDel := []reference.UpdateOutcome{
		{Index: 0, Update: reference.Update{Name: sharedRoot, New: reference.Delete()}, Target: sharedRoot, Applied: true},
		{Index: 1, Update: reference.Update{Name: privTopic, New: reference.SetValue(val1)}, Target: privTopic, Applied: true},
	}
	if c := reference.FirstIntermediateConflict(snapSharedRoot, outcomesSharedDel, isPriv, true); c == nil || c.Name != privTopic || c.Conflicting != sharedRoot {
		t.Fatalf("FirstIntermediateConflict(privateFirst=true) = %+v, want conflict on %q vs %q", c, privTopic, sharedRoot)
	}
	if c := reference.FirstIntermediateConflict(snapSharedRoot, outcomesSharedDel, isPriv, false); c != nil {
		t.Fatalf("FirstIntermediateConflict(privateFirst=false) = %+v, want nil", c)
	}
	sharedFirst, err = reference.ChooseCrossStackOrder(snapSharedRoot, outcomesSharedDel, isPriv)
	if err != nil || !sharedFirst {
		t.Fatalf("ChooseCrossStackOrder(shared delete -> private create) = (%v, %v), want (true, nil)", sharedFirst, err)
	}

	// 3. Deleting private "refs/worktree/topic" while creating shared "refs/worktree":
	// shared-first conflicts on "refs/worktree" vs existing "refs/worktree/topic", so
	// ChooseCrossStackOrder and FindPartialSwapRejection select private-first (sharedFirst=false).
	snapPrivTopic := map[string]reference.SnapshotEntry{
		privTopic.String(): {Value: val1},
	}
	outcomesPrivDel := []reference.UpdateOutcome{
		{Index: 0, Update: reference.Update{Name: privTopic, New: reference.Delete()}, Target: privTopic, Applied: true},
		{Index: 1, Update: reference.Update{Name: sharedRoot, New: reference.SetValue(val1)}, Target: sharedRoot, Applied: true},
	}
	sharedFirst, err = reference.ChooseCrossStackOrder(snapPrivTopic, outcomesPrivDel, isPriv)
	if err != nil || sharedFirst {
		t.Fatalf("ChooseCrossStackOrder(private delete -> shared create) = (%v, %v), want (false, nil)", sharedFirst, err)
	}
	sharedFirst, rej := reference.FindPartialSwapRejection(snapPrivTopic, outcomesPrivDel, isPriv)
	if rej != nil || sharedFirst {
		t.Fatalf("FindPartialSwapRejection(private delete -> shared create) = (%v, %+v), want (false, nil)", sharedFirst, rej)
	}

	// 4. Bidirectional cross-stack swap:
	// - private deletes "refs/worktree/a" and creates "refs/worktree/b/leaf"
	// - shared deletes "refs/worktree/b" and creates "refs/worktree"
	// Neither order is conflict-free:
	// - ChooseCrossStackOrder fails with the EARLIER creation conflict (index 1: sharedRoot).
	// - FindPartialSwapRejection rejects the LATER creation conflict (index 3: privBLeaf).
	privA := reference.MustNewName("refs/worktree/a")
	privBLeaf := reference.MustNewName("refs/worktree/b/leaf")
	sharedB := reference.MustNewName("refs/worktree/b")
	isPrivCustom := func(raw string) bool {
		return raw == privA.String() || raw == privBLeaf.String()
	}
	snapBiSwap := map[string]reference.SnapshotEntry{
		privA.String():   {Value: val1},
		sharedB.String(): {Value: val1},
	}
	outcomesBiSwap := []reference.UpdateOutcome{
		{Index: 0, Update: reference.Update{Name: privA, New: reference.Delete()}, Target: privA, Applied: true},
		{Index: 1, Update: reference.Update{Name: sharedRoot, New: reference.SetValue(val1)}, Target: sharedRoot, Applied: true},
		{Index: 2, Update: reference.Update{Name: sharedB, New: reference.Delete()}, Target: sharedB, Applied: true},
		{Index: 3, Update: reference.Update{Name: privBLeaf, New: reference.SetValue(val1)}, Target: privBLeaf, Applied: true},
	}
	_, swapErr := reference.ChooseCrossStackOrder(snapBiSwap, outcomesBiSwap, isPrivCustom)
	var nc *reference.NameConflictError
	if !errors.As(swapErr, &nc) || nc.Index != 1 || nc.Name != sharedRoot {
		t.Fatalf("ChooseCrossStackOrder(bi-swap) err = %v (%+v), want NameConflictError at index 1 (%q)", swapErr, nc, sharedRoot)
	}
	_, swapRej := reference.FindPartialSwapRejection(snapBiSwap, outcomesBiSwap, isPrivCustom)
	if swapRej == nil || !swapRej.Rejected || swapRej.Applied || swapRej.Index != 3 || swapRej.Target != privBLeaf || swapRej.Kind != reference.ErrNameConflict || !errors.Is(swapRej.Err, reference.ErrNameConflict) {
		t.Fatalf("FindPartialSwapRejection(bi-swap) = %+v, want rejected NameConflict at index 3 (%q)", swapRej, privBLeaf)
	}

	// 5. Rejected and UpdateUnchanged outcomes, nil isPrivate, and pre-existing names do not trigger spurious conflicts.
	unchangedAndRej := []reference.UpdateOutcome{
		{Index: 0, Update: reference.Update{Name: sharedRoot, New: reference.Unchanged()}, Target: sharedRoot, Applied: true},
		{Index: 1, Update: reference.Update{Name: privTopic, New: reference.SetValue(val1)}, Target: privTopic, Rejected: true},
	}
	if sf, uErr := reference.ChooseCrossStackOrder(snapSharedRoot, unchangedAndRej, nil); uErr != nil || !sf {
		t.Fatalf("ChooseCrossStackOrder(unchanged+rejected, nil isPrivate) = (%v, %v), want (true, nil)", sf, uErr)
	}
}

func TestCrossStackOrderRapidProperties(t *testing.T) {
	t.Parallel()
	id1, err := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	val1 := reference.MustDirect(id1)

	rapid.Check(t, func(rt *rapid.T) {
		candidates := []string{
			"refs/a",
			"refs/a/1",
			"refs/b",
			"refs/b/1",
			"refs/c",
		}
		privSet := make(map[string]bool, len(candidates))
		snap := make(map[string]reference.SnapshotEntry)
		for _, c := range candidates {
			privSet[c] = rapid.Bool().Draw(rt, "priv:"+c)
			if rapid.Bool().Draw(rt, "init:"+c) {
				if _, conflict := reference.FindPrefixConflictForName(snap, c); !conflict {
					snap[c] = reference.SnapshotEntry{Value: val1}
				}
			}
		}
		isPriv := func(raw string) bool { return privSet[raw] }

		var outcomes []reference.UpdateOutcome
		idx := 0
		for _, c := range candidates {
			op := rapid.IntRange(0, 2).Draw(rt, "op:"+c)
			if op == 0 {
				continue
			}
			n := reference.MustNewName(c)
			var u reference.Update
			if op == 1 {
				u = reference.Update{Name: n, New: reference.SetValue(val1)}
			} else {
				u = reference.Update{Name: n, New: reference.Delete()}
			}
			outcomes = append(outcomes, reference.UpdateOutcome{
				Index:   idx,
				Update:  u,
				Target:  n,
				Applied: true,
			})
			idx++
		}

		privC := reference.FirstIntermediateConflict(snap, outcomes, isPriv, true)
		sharedC := reference.FirstIntermediateConflict(snap, outcomes, isPriv, false)
		sfOrder, orderErr := reference.ChooseCrossStackOrder(snap, outcomes, isPriv)
		sfPart, partRej := reference.FindPartialSwapRejection(snap, outcomes, isPriv)

		if sharedC == nil {
			if orderErr != nil || !sfOrder || partRej != nil || !sfPart {
				rt.Fatalf("shared-first conflict-free mismatch: order=(%v,%v) partial=(%v,%+v)", sfOrder, orderErr, sfPart, partRej)
			}
			return
		}
		if privC == nil {
			if orderErr != nil || sfOrder || partRej != nil || sfPart {
				rt.Fatalf("private-first conflict-free mismatch: order=(%v,%v) partial=(%v,%+v)", sfOrder, orderErr, sfPart, partRej)
			}
			return
		}
		var nc *reference.NameConflictError
		if !errors.As(orderErr, &nc) || partRej == nil {
			rt.Fatalf("both orders conflicted (%+v, %+v) but ChooseCrossStackOrder=%v FindPartialSwapRejection=%+v", privC, sharedC, orderErr, partRej)
		}
		if nc.Index > partRej.Index {
			rt.Fatalf("ChooseCrossStackOrder chose index %d > FindPartialSwapRejection index %d", nc.Index, partRej.Index)
		}
	})
}
