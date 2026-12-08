package notes_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	pnotes "github.com/greatliontech/git-go/porcelain/notes"
	"github.com/greatliontech/git-go/reference"
	"pgregory.net/rapid"
)

func TestInspectGetRefShowAndList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newNotesEnv(t, ctx, object.SHA1, 2)

	// GetRef without storage reads:
	gotRef, err := pnotes.GetRef(ctx, pnotes.GetRefOptions{
		Selection: pnotes.RefSelection{Explicit: "reviews"},
	})
	if err != nil || gotRef.String() != "refs/notes/reviews" {
		t.Fatalf("GetRef = (%q, %v)", gotRef, err)
	}

	// Absent notes ref -> absent_note / empty list without error:
	sh0, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{})
	if err != nil || sh0.Outcome != pnotes.OutcomeAbsentNote || sh0.Found {
		t.Fatalf("Show absent = (%+v, %v)", sh0, err)
	}
	ls0, err := pnotes.List(ctx, env.roTarget, pnotes.ListRequest{})
	if err != nil || ls0.Outcome != pnotes.OutcomeComplete || len(ls0.Entries) != 0 {
		t.Fatalf("List absent = (%+v, %v)", ls0, err)
	}

	// Annotate both a commit (HEAD) and a non-commit blob object (REQ-notes-operands):
	blobTarget := mustPersistBlob(t, ctx, env.objs, "raw blob target\n")
	addHead := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("head note")))
	addHead.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, env.rpTarget, addHead); err != nil {
		t.Fatal(err)
	}
	addBlob := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("blob note")))
	addBlob.Object = pnotes.ObjectSpec{ID: blobTarget.ID()}
	addBlob.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, env.rpTarget, addBlob); err != nil {
		t.Fatal(err)
	}

	// Show default HEAD:
	shHead, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{})
	if err != nil || !shHead.Found || string(shHead.Content) != "head note\n" {
		t.Fatalf("Show HEAD = (%+v, %v)", shHead, err)
	}

	// Show blob target:
	shBlob, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{
		Object: pnotes.ObjectSpec{ID: blobTarget.ID()},
	})
	if err != nil || !shBlob.Found || string(shBlob.Content) != "blob note\n" {
		t.Fatalf("Show blob = (%+v, %v)", shBlob, err)
	}

	// List single object present vs absent:
	lsBlob, err := pnotes.List(ctx, env.roTarget, pnotes.ListRequest{
		Object: pnotes.ObjectSpec{ID: blobTarget.ID()},
	})
	if err != nil || lsBlob.Outcome != pnotes.OutcomeComplete || len(lsBlob.Entries) != 1 || lsBlob.Entries[0].AnnotatedID != blobTarget.ID() {
		t.Fatalf("List single present = (%+v, %v)", lsBlob, err)
	}
	lsAbsent, err := pnotes.List(ctx, env.roTarget, pnotes.ListRequest{
		Object: pnotes.ObjectSpec{ID: env.commits[0].ID()},
	})
	if err != nil || lsAbsent.Outcome != pnotes.OutcomeAbsentNote || len(lsAbsent.Entries) != 0 {
		t.Fatalf("List single absent = (%+v, %v)", lsAbsent, err)
	}

	// Annotated tag pointing at notes commit peels cleanly on read (REQ-notes-read-root):
	notesTip, err := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
	if err != nil {
		t.Fatal(err)
	}
	notesTipObj, err := env.objs.Object(ctx, notesTip.ID)
	if err != nil {
		t.Fatal(err)
	}
	tagger := object.Identity{Name: "Probe", Email: "probe@example.test", When: object.RecordedTime{Seconds: 1_700_000_000}}
	tagObj, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  object.BindReader(notesTipObj, env.objs),
		Name:    "notes-tag",
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent("tagged notes\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.objs.Persist(ctx, tagObj); err != nil {
		t.Fatal(err)
	}
	taggedRef := reference.MustNewName("refs/notes/tagged")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: taggedRef, New: reference.SetDirect(tagObj.ID())}},
	}); err != nil {
		t.Fatal(err)
	}
	lsAll, err := pnotes.List(ctx, env.roTarget, pnotes.ListRequest{
		Selection: pnotes.RefSelection{Ref: taggedRef},
	})
	if err != nil || len(lsAll.Entries) != 2 {
		t.Fatalf("List via tag notes ref = (%+v, %v)", lsAll, err)
	}
	if object.CompareID(lsAll.Entries[0].AnnotatedID, lsAll.Entries[1].AnnotatedID) >= 0 {
		t.Fatalf("entries not sorted by AnnotatedID: %+v", lsAll.Entries)
	}

	// Both ID and Revision on ObjectSpec is rejected:
	if _, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{
		Object: pnotes.ObjectSpec{ID: blobTarget.ID(), Revision: "HEAD"},
	}); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("both ID and Revision err = %v", err)
	}
}

func TestInspectRapidSortedAndReadOnly(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		n := rapid.IntRange(1, 16).Draw(rt, "n")
		env := newNotesEnv(t, ctx, object.SHA1, 1)

		var targetIDs []object.ID
		for i := range n {
			b := mustPersistBlob(t, ctx, env.objs, fmt.Sprintf("obj-%d-%s", i, rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "s")))
			targetIDs = append(targetIDs, b.ID())
			req := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte(fmt.Sprintf("note-%d", i))))
			req.Object = pnotes.ObjectSpec{ID: b.ID()}
			req.Force = true
			req.Identity = probeIdentityOptions()
			if _, err := pnotes.Add(ctx, env.stTarget, req); err != nil {
				rt.Fatal(err)
			}
		}

		beforeTip, err := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
		if err != nil {
			rt.Fatal(err)
		}
		ls, err := pnotes.List(ctx, env.roTarget, pnotes.ListRequest{})
		if err != nil {
			rt.Fatal(err)
		}
		afterTip, err := reference.Resolve(ctx, env.refs, reference.MustNewName(pnotes.DefaultNotesRef))
		if err != nil {
			rt.Fatal(err)
		}
		if beforeTip.ID != afterTip.ID {
			rt.Fatalf("read-only List mutated notes tip: %s -> %s", beforeTip.ID, afterTip.ID)
		}
		if !slices.IsSortedFunc(ls.Entries, func(a, b objnotes.Entry) int {
			return strings.Compare(a.AnnotatedID.String(), b.AnnotatedID.String())
		}) {
			rt.Fatalf("List entries not sorted: %v", ls.Entries)
		}
		for i := 1; i < len(ls.Entries); i++ {
			if strings.Compare(ls.Entries[i-1].AnnotatedID.String(), ls.Entries[i].AnnotatedID.String()) >= 0 {
				rt.Fatalf("List entries not strictly ascending: %v", ls.Entries)
			}
		}
	})
}
