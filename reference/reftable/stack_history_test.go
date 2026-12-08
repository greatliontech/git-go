package reftable

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
)

func TestStackStoreHistoryAppendImportExpireAndDelete(t *testing.T) {
	ctx := context.Background()
	host := newMemStackHost("/mem/history")
	store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
	if err != nil {
		t.Fatalf("OpenStackStore: %v", err)
	}

	mainName := reference.MustNewName("refs/heads/main")
	stashName := reference.MustNewName("refs/stash")
	nullID := mustNullID(t, object.SHA1)
	id1 := byteOID(object.SHA1, 0x11)
	id2 := byteOID(object.SHA1, 0x22)
	id3 := byteOID(object.SHA1, 0x33)

	// Empty ImportHistory writes an existence marker without visible entries.
	if err := store.ImportHistory(ctx, stashName, nil); err != nil {
		t.Fatalf("ImportHistory(empty): %v", err)
	}
	if has, err := store.HasHistory(ctx, stashName); err != nil || !has {
		t.Fatalf("HasHistory(stash) = (%v, %v), want (true, nil)", has, err)
	}
	if entries, err := store.History(ctx, stashName); err != nil || len(entries) != 0 {
		t.Fatalf("History(stash) = (%v, %v), want empty", entries, err)
	}

	// Import chronological oldest-to-newest entries, then AppendHistory on top.
	if err := store.ImportHistory(ctx, mainName, []reflog.Entry{
		{OldID: nullID, NewID: id1, Committer: testIdent(100, 0), Message: "e0"},
		{OldID: id1, NewID: id2, Committer: testIdent(200, 0), Message: "e1"},
	}); err != nil {
		t.Fatalf("ImportHistory(main): %v", err)
	}
	if err := store.AppendHistory(ctx, reflog.AppendRequest{
		Name:      mainName,
		OldID:     id2,
		NewID:     id3,
		Committer: testIdent(300, 0),
		Message:   "e2\n",
	}); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainName, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("Update(main): %v", err)
	}

	names, err := store.HistoryNames(ctx)
	if err != nil || !slices.Equal(names, []reference.Name{mainName, stashName}) {
		t.Fatalf("HistoryNames = (%v, %v), want [main, stash]", names, err)
	}

	// Expire middle entry (200s) via Predicate with Rewrite + UpdateTip so e2 bridges e0 -> e2.
	expRes, err := store.Expire(ctx, ExpireOptions{
		Name: mainName,
		Predicate: func(_ int, entry reflog.Entry) bool {
			return entry.Committer.When.Seconds == 200
		},
		Rewrite:   true,
		UpdateTip: true,
	})
	if err != nil {
		t.Fatalf("Expire: %v", err)
	}
	if len(expRes.RemovedEntries) != 1 || len(expRes.Rewritten) != 2 || expRes.NewSourceRef.TargetID() != id3 {
		t.Fatalf("unexpected Expire result: %+v", expRes)
	}
	hist, err := store.History(ctx, mainName)
	if err != nil || len(hist) != 2 || hist[1].OldID != nullID || hist[0].OldID != id1 || hist[0].NewID != id3 {
		t.Fatalf("History after Expire+Rewrite = (%v, %v)", hist, err)
	}
	if tip, err := store.Lookup(ctx, mainName); err != nil || tip.TargetID() != id3 {
		t.Fatalf("Lookup(main after UpdateTip) = (%v, %v), want %v", tip, err, id3)
	}

	// DeleteHistory with RemoveAll + DeleteRef removes both history and ref.
	delRes, err := store.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      mainName,
		RemoveAll: true,
		DeleteRef: true,
	})
	if err != nil {
		t.Fatalf("DeleteHistory(RemoveAll): %v", err)
	}
	if delRes.HasSourceRef || delRes.LogExists {
		t.Fatalf("unexpected DeleteHistory result: %+v", delRes)
	}
	if _, err := store.Lookup(ctx, mainName); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Lookup(main after DeleteRefIfEmpty) = %v, want ErrNotExist", err)
	}
}

func TestStackStoreHistoryDeleteOrdinalsRapid(t *testing.T) {
	nullID := mustNullID(t, object.SHA1)
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		host := newMemStackHost("/mem/rapid-history")
		store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
		if err != nil {
			rt.Fatalf("OpenStackStore: %v", err)
		}
		name := reference.MustNewName("refs/heads/main")
		n := rapid.IntRange(2, 6).Draw(rt, "n")
		entries := make([]reflog.Entry, n)
		prev := nullID
		for i := range n {
			next := byteOID(object.SHA1, byte(i+1))
			entries[i] = reflog.Entry{
				OldID:     prev,
				NewID:     next,
				Committer: testIdent(int64(100+i*10), 0),
				Message:   "m" + string(rune('0'+i)),
			}
			prev = next
		}
		if err := store.ImportHistory(ctx, name, entries); err != nil {
			rt.Fatalf("ImportHistory: %v", err)
		}
		before, err := store.History(ctx, name)
		if err != nil {
			rt.Fatalf("History before: %v", err)
		}
		dropOrd := rapid.IntRange(0, n-1).Draw(rt, "dropOrd")
		rewrite := rapid.Bool().Draw(rt, "rewrite")
		res, err := store.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:            name,
			Ordinals:        []int{dropOrd},
			ExpectedHistory: reflog.ExpectEntries(before),
			Rewrite:         rewrite,
		})
		if err != nil {
			rt.Fatalf("DeleteHistory(ord=%d): %v", dropOrd, err)
		}
		if len(res.RemovedEntries) != 1 || len(res.Rewritten) != n-1 {
			rt.Fatalf("Removed=%d Rewritten=%d, want 1 and %d", len(res.RemovedEntries), len(res.Rewritten), n-1)
		}
		got, err := store.History(ctx, name)
		if err != nil || len(got) != n-1 {
			rt.Fatalf("History len = %d (err=%v), want %d", len(got), err, n-1)
		}
		if rewrite {
			for i := len(got) - 1; i > 0; i-- {
				if got[i-1].OldID != got[i].NewID {
					rt.Fatalf("broken rewrite chain at %d: %v != %v", i, got[i-1].OldID, got[i].NewID)
				}
			}
		}
	})
}
