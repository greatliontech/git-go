package stash_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestStashListSelectionAndShowModes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-stash-select",
		"REQ-stash-list",
		"REQ-stash-show",
		"REQ-porcelain-readonly",
	)

	rig := newStashRig(t)
	rig.seedMainAt(t, map[string]string{"tracked.txt": "v1\n"}, "initial\n", 1700000100)
	tgt := rig.target(t)

	// 1. Empty stack List returns empty slice (`REQ-stash-list`), Show on absent stack fails as ErrPreconditionFailed.
	emptyList, err := porcstash.List(rig.ctx, tgt)
	if err != nil || len(emptyList) != 0 {
		t.Fatalf("List(empty) = (%+v, %v)", emptyList, err)
	}
	if _, err := porcstash.Show(rig.ctx, tgt, porcstash.DefaultShowOptions()); !errors.Is(err, porcstash.ErrPreconditionFailed) {
		t.Fatalf("Show(empty stack) = %v, want ErrPreconditionFailed", err)
	}

	// 2. Incompatible ShowOptions and invalid Selector values fail as ErrInvalidOptions.
	if _, err := porcstash.Show(rig.ctx, tgt, porcstash.ShowOptions{
		IncludeUntracked: true,
		OnlyUntracked:    true,
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Show(IncludeUntracked+OnlyUntracked) = %v, want ErrInvalidOptions", err)
	}
	nullID, _ := object.SHA1.NullID()
	for _, badSel := range []porcstash.Selector{
		porcstash.AtOrdinal(-1),
		porcstash.AtRevision(""),
		porcstash.AtID(object.ID{}),
		porcstash.AtID(nullID),
	} {
		if _, err := porcstash.Show(rig.ctx, tgt, porcstash.ShowOptions{Selector: badSel}); !errors.Is(err, porcstash.ErrInvalidOptions) {
			t.Fatalf("Show(bad Selector %+v) = %v, want ErrInvalidOptions", badSel, err)
		}
	}

	// Verify Selector constructors, accessors, and SelectorKind enum helpers.
	if porcstash.DefaultSelector() != (porcstash.Selector{}) ||
		porcstash.DefaultSelector().Kind() != porcstash.SelectorDefault ||
		porcstash.SelectorDefault.String() != "default" ||
		!porcstash.SelectorDefault.Valid() || porcstash.SelectorKind(9).Valid() {
		t.Fatal("unexpected DefaultSelector / SelectorKind behavior")
	}
	ordSel := porcstash.AtOrdinal(2)
	if ordSel.Kind() != porcstash.SelectorOrdinal || ordSel.Ordinal() != 2 || porcstash.SelectorOrdinal.String() != "ordinal" {
		t.Fatalf("unexpected AtOrdinal(2) = %+v", ordSel)
	}
	revSel := porcstash.AtRevision("stash@{1}")
	if revSel.Kind() != porcstash.SelectorRevision || revSel.Revision() != "stash@{1}" || porcstash.SelectorRevision.String() != "revision" {
		t.Fatalf("unexpected AtRevision = %+v", revSel)
	}

	// 3. Push two stashes (second including untracked file) and verify newest-first List (`REQ-stash-list`)!
	rig.writeFile(t, "tracked.txt", "first-edit\n")
	p1, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		Message:   "first-stash",
		Author:    rig.actor(1700000200),
		Committer: rig.actor(1700000200),
	})
	if err != nil || p1.NoChanges {
		t.Fatalf("Push #1 = (%+v, %v)", p1, err)
	}

	rig.writeFile(t, "tracked.txt", "second-edit\n")
	rig.writeFile(t, "untracked.txt", "extra\n")
	p2, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		Message:       "second-stash",
		UntrackedMode: worktree.StashUntrackedOnly,
		Author:        rig.actor(1700000300),
		Committer:     rig.actor(1700000300),
	})
	if err != nil || p2.NoChanges {
		t.Fatalf("Push #2 = (%+v, %v)", p2, err)
	}

	stack, err := porcstash.List(rig.ctx, tgt)
	if err != nil || len(stack) != 2 {
		t.Fatalf("List = (%+v, %v), want 2 entries", stack, err)
	}
	if stack[0].Ordinal != 0 || stack[0].CommitID != p2.StashCommitID || !strings.Contains(stack[0].Message, "second-stash") {
		t.Fatalf("stack[0] = %+v", stack[0])
	}
	if stack[1].Ordinal != 1 || stack[1].CommitID != p1.StashCommitID || !strings.Contains(stack[1].Message, "first-stash") {
		t.Fatalf("stack[1] = %+v", stack[1])
	}

	// 4. Show default (`H` vs `W` without untracked), `IncludeUntracked` (`H` vs `W+U`), and `OnlyUntracked` (empty vs `U`) (`REQ-stash-show`)!
	defShow := porcstash.DefaultShowOptions()
	defShow.IncludePatch = true
	shTracked, err := porcstash.Show(rig.ctx, tgt, defShow)
	if err != nil || len(shTracked.Diffs) != 1 || shTracked.Stat == nil ||
		!strings.Contains(string(shTracked.PatchBytes), "a/tracked.txt") ||
		!strings.Contains(string(shTracked.PatchBytes), "second-edit") {
		t.Fatalf("Show(default) = (%+v, %v)", shTracked, err)
	}

	// Zero-value PatchRender (`SrcPrefix: "", DstPrefix: ""`) must be honored verbatim (`--no-prefix`)!
	noPfxOpts := porcstash.DefaultShowOptions()
	noPfxOpts.IncludePatch = true
	noPfxOpts.PatchRender.SrcPrefix = ""
	noPfxOpts.PatchRender.DstPrefix = ""
	shNoPfx, err := porcstash.Show(rig.ctx, tgt, noPfxOpts)
	if err != nil || !strings.Contains(string(shNoPfx.PatchBytes), "--- tracked.txt\n+++ tracked.txt\n") {
		t.Fatalf("Show(--no-prefix) did not honor empty prefixes: %q (err=%v)", string(shNoPfx.PatchBytes), err)
	}

	uOpts := porcstash.DefaultShowOptions()
	uOpts.IncludeUntracked = true
	uOpts.IncludePatch = true
	shWithU, err := porcstash.Show(rig.ctx, tgt, uOpts)
	if err != nil || len(shWithU.Diffs) != 2 || !strings.Contains(string(shWithU.PatchBytes), "untracked.txt") {
		t.Fatalf("Show(IncludeUntracked) = (%+v, %v)", shWithU, err)
	}

	onlyUOpts := porcstash.DefaultShowOptions()
	onlyUOpts.IncludeStat = false
	onlyUOpts.OnlyUntracked = true
	onlyUOpts.IncludePatch = true
	shOnlyU, err := porcstash.Show(rig.ctx, tgt, onlyUOpts)
	if err != nil || len(shOnlyU.Diffs) != 1 || shOnlyU.Diffs[0].New.Path != "untracked.txt" {
		t.Fatalf("Show(OnlyUntracked) = (%+v, %v)", shOnlyU, err)
	}

	// Also select by explicit ID (`OnStack == false`) and by `"stash@{1}"` (`OnStack == true, StackOrdinal == 1`)!
	idSel := porcstash.AtID(p1.StashCommitID)
	if idSel.Kind() != porcstash.SelectorID || idSel.ID() != p1.StashCommitID || porcstash.SelectorID.String() != "id" {
		t.Fatalf("unexpected AtID = %+v", idSel)
	}
	shByID, err := porcstash.Show(rig.ctx, tgt, porcstash.ShowOptions{
		Selector: idSel,
	})
	if err != nil || shByID.Selection.OnStack || shByID.Selection.CommitID != p1.StashCommitID {
		t.Fatalf("Show(by ID) = (%+v, %v)", shByID, err)
	}
	shByRev, err := porcstash.Show(rig.ctx, tgt, porcstash.ShowOptions{
		Selector: porcstash.AtRevision("stash@{1}"),
	})
	if err != nil || !shByRev.Selection.OnStack || shByRev.Selection.StackOrdinal != 1 || shByRev.Selection.CommitID != p1.StashCommitID {
		t.Fatalf("Show(stash@{1}) = (%+v, %v)", shByRev, err)
	}

	// Static Selector validation in Show runs BEFORE canceled ctx.
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	sha256ID, _ := object.ParseID(object.SHA256, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	for _, badSel := range []porcstash.Selector{
		porcstash.AtOrdinal(-1),
		porcstash.AtRevision(""),
		porcstash.AtID(object.ID{}),
		porcstash.AtID(reference.NullID(object.SHA1)),
	} {
		if _, err := porcstash.Show(canceledCtx, tgt, porcstash.ShowOptions{Selector: badSel}); !errors.Is(err, porcstash.ErrInvalidOptions) {
			t.Fatalf("Show(canceled, %+v) = %v, want ErrInvalidOptions", badSel, err)
		}
	}
	if _, err := porcstash.Show(canceledCtx, tgt, porcstash.ShowOptions{Selector: porcstash.AtID(sha256ID)}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Show(canceled, SHA256 ID) = %v, want ErrFormatMismatch", err)
	}
}
