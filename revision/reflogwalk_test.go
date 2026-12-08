package revision_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestReflogWalkSelectorsSequenceAndTimeBounds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-walk-reflog-start",
		"REQ-revision-walk-reflog-sequence",
		"REQ-revision-walk-reflog-result",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Commits have OLD committer timestamps (10, 20), whereas reflog entries have
	// timestamps 500..900 so we can prove time bounds compare against reflog entry moment!
	c1 := makeCommit(t, store, 10, nil, commitOpts{message: "c1\n"})
	c2 := makeCommit(t, store, 20, []object.Commit{c1}, commitOpts{message: "c2\n"})
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("not-a-commit"))
	if err != nil {
		t.Fatal(err)
	}
	store.put(blob)
	missingID := mustHexID(t, object.SHA1, 0xaa)

	refA, _ := reference.NewName("refs/heads/a")
	refB, _ := reference.NewName("refs/heads/b")
	refEmpty, _ := reference.NewName("refs/heads/empty")

	logs := &memReflogReader{
		histories: map[reference.Name][]reflog.Entry{
			// Newest-first! Notice c1 appears TWICE in refA, plus a blob entry and a missing entry that must be skipped!
			refA: {
				{OldID: c2.ID(), NewID: c1.ID(), Committer: testIdent("U1", 900), Message: "reset: back to c1"},
				{OldID: c1.ID(), NewID: blob.ID(), Committer: testIdent("U1", 850), Message: "non-commit entry"},
				{OldID: c1.ID(), NewID: missingID, Committer: testIdent("U1", 820), Message: "missing entry"},
				{OldID: c1.ID(), NewID: c2.ID(), Committer: testIdent("U1", 700), Message: "commit: c2"},
				{NewID: c1.ID(), Committer: testIdent("U1", 500), Message: "commit (initial): c1"},
			},
			refB: {
				{NewID: c2.ID(), Committer: testIdent("U2", 700), Message: "branch: b at 700 (tie with refA@3)"},
				{NewID: c1.ID(), Committer: testIdent("U2", 600), Message: "branch: b at 600"},
			},
		},
	}

	// 1. Absent history selector naming empty history fails with ErrInvalidWalkOptions!
	_, _, err = revision.Collect(ctx, revision.WalkDefinition{
		Reflog: &revision.ReflogWalk{
			Starts:  []revision.ReflogStart{{Name: refEmpty, Selector: revision.ReflogSelectNone}},
			Reflogs: logs,
			Objects: store,
		},
	})
	if !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("empty ReflogSelectNone = %v, want ErrInvalidWalkOptions", err)
	}

	// 1b. Zero-start ReflogWalk is still reference-history mode (admitting ReflogPatterns
	// while rejecting Reverse: true and rejecting Starts + Reflog together).
	zeroEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Reflog: &revision.ReflogWalk{Reflogs: logs, Objects: store},
		Options: revision.WalkOptions{
			MessageFilter: &revision.MessageFilter{
				ReflogPatterns: []string{"anything"},
				Engine:         revision.PatternFixed,
			},
		},
	})
	if err != nil || len(zeroEntries) != 0 {
		t.Fatalf("0-start ReflogWalk with ReflogPatterns = (%v, %v), want empty nil", zeroEntries, err)
	}
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Reflog:  &revision.ReflogWalk{Reflogs: logs, Objects: store},
		Options: revision.WalkOptions{Reverse: true},
	}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("0-start ReflogWalk + Reverse = %v, want ErrInvalidWalkOptions", err)
	}
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c1},
		Reflog: &revision.ReflogWalk{Reflogs: logs, Objects: store},
	}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("ReflogWalk + Starts = %v, want ErrInvalidWalkOptions", err)
	}
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Reflog: &revision.ReflogWalk{
			Starts:  []revision.ReflogStart{{Name: refA, Selector: revision.ReflogSelectNone, Index: 2}},
			Reflogs: logs,
			Objects: store,
		},
	}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("non-zero Index without ReflogSelectIndex = %v, want ErrInvalidWalkOptions", err)
	}
	if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Reflog: &revision.ReflogWalk{
			Starts:  []revision.ReflogStart{{Name: refA, Selector: revision.ReflogSelectNone, Time: object.RecordedTime{Seconds: 100}}},
			Reflogs: logs,
			Objects: store,
		},
	}); !errors.Is(err, revision.ErrInvalidWalkOptions) {
		t.Fatalf("non-zero Time without ReflogSelectDate = %v, want ErrInvalidWalkOptions", err)
	}
	if !revision.ReflogSelectNone.Valid() || revision.ReflogSelectNone.String() != "none" ||
		revision.ReflogSelectIndex.String() != "index" || revision.ReflogSelectDate.String() != "date" ||
		revision.ReflogSelectorKind(99).Valid() {
		t.Fatal("unexpected ReflogSelectorKind Valid/String behavior")
	}

	// 2. Multi-start merge: greatest moment first, earliest start wins ties (700 on refA beats 700 on refB),
	// non-commit & missing entries skipped, repeated commit c1 yielded for each entry naming it!
	entries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Reflog: &revision.ReflogWalk{
			Starts: []revision.ReflogStart{
				{Name: refA, Selector: revision.ReflogSelectNone},
				{Name: refB, Selector: revision.ReflogSelectNone},
			},
			Reflogs: logs,
			Objects: store,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	type obs struct {
		name      string
		pos       int
		id        object.ID
		sec       int64
		numParent int
	}
	var got []obs
	for _, e := range entries {
		if e.Reflog == nil {
			t.Fatal("missing ReflogWalkInfo on emitted entry")
		}
		if len(e.Parents) != len(e.OriginalParents) {
			t.Fatalf("Parents (%d) != OriginalParents (%d) on reflog entry", len(e.Parents), len(e.OriginalParents))
		}
		got = append(got, obs{
			name:      e.Reflog.Name.String(),
			pos:       e.Reflog.Position,
			id:        e.Commit.ID(),
			sec:       e.Reflog.Entry.Committer.When.Seconds,
			numParent: len(e.Parents),
		})
	}
	want := []obs{
		{name: "refs/heads/a", pos: 0, id: c1.ID(), sec: 900, numParent: 0},
		{name: "refs/heads/a", pos: 3, id: c2.ID(), sec: 700, numParent: 1},
		{name: "refs/heads/b", pos: 0, id: c2.ID(), sec: 700, numParent: 1},
		{name: "refs/heads/b", pos: 1, id: c1.ID(), sec: 600, numParent: 0},
		{name: "refs/heads/a", pos: 4, id: c1.ID(), sec: 500, numParent: 0},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("multi-start reflog sequence =\n%v\nwant:\n%v", got, want)
	}

	// 3. Index selector, date selector, past-end selectors dropped, and MinTime/MaxTime on entry moment!
	dateEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Reflog: &revision.ReflogWalk{
			Starts: []revision.ReflogStart{
				{Name: refA, Selector: revision.ReflogSelectDate, Time: object.RecordedTime{Seconds: 750}},
				{Name: refB, Selector: revision.ReflogSelectIndex, Index: 99},                              // past end -> dropped!
				{Name: refB, Selector: revision.ReflogSelectDate, Time: object.RecordedTime{Seconds: 100}}, // before oldest -> dropped!
			},
			Reflogs: logs,
			Objects: store,
		},
		Options: revision.WalkOptions{
			MinTime: opt.Of(int64(600)), // filters out sec=500 entry while keeping sec=700 (even though commit c2's committer time is 20!)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dateEntries) != 1 ||
		dateEntries[0].Commit.ID() != c2.ID() ||
		dateEntries[0].Reflog.Position != 3 ||
		!dateEntries[0].Reflog.DateSelected {
		t.Fatalf("date selector + MinTime reflog walk = %+v", dateEntries)
	}
}
