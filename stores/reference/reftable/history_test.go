package refreftable_test

import (
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference/reftable"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/reftable"
)

func TestHistoryLifecycleMarkersRewriteExpireTransferAndMigrate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}

	c1 := testID(object.SHA1, 0x11)
	c2 := testID(object.SHA1, 0x22)
	c3 := testID(object.SHA1, 0x33)
	c4 := testID(object.SHA1, 0x44)
	mainRef := reference.MustNewName("refs/heads/main")
	renamedRef := reference.MustNewName("refs/heads/renamed")

	if err := reflog.Apply(ctx, store,
		reflog.BatchUpdate{
			Name:    reference.RawName("HEAD"),
			Old:     reference.ExpectNoRef(),
			New:     reference.SetSymbolic(mainRef),
			NoDeref: true,
		},
		reflog.BatchUpdate{
			Name: mainRef,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "c1"}),
		},
	); err != nil {
		t.Fatal(err)
	}
	headInit := reference.MustNewName("HEAD")
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headInit),
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(200), Message: "c2"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// AppendHistory normalizes whitespace and writes a log-only table (REQ-reftable-history-append-layout).
	if err := store.AppendHistory(ctx, reflog.AppendRequest{
		Name:      mainRef,
		OldID:     c2,
		NewID:     c3,
		Committer: testIdent(300),
		Message:   "  line one\n\tline   two  ",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headInit),
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			Old:  reference.ExpectID(c2),
			New:  reference.SetDirect(c4),
			Log:  opt.Of(reflog.Input{Committer: testIdent(400), Message: "c4"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}

	hist, err := store.History(ctx, mainRef)
	if err != nil || len(hist) != 4 || hist[1].Message != "line one line two" {
		t.Fatalf("History(main) = %+v, err=%v", hist, err)
	}

	// DeleteHistory with Rewrite: delete oldest (ordinal 3: 0->c1) and middle (ordinal 1: c2->c3).
	// Remaining entries are ordinal 2 (c1->c2, oldest survivor: MUST retain original OldID == c1 per REQ-reftable-history-rewrite!)
	// and ordinal 0 (c2->c4, relinked OldID = c2).
	delRes, err := store.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            mainRef,
		Ordinals:        []int{3, 1},
		ExpectedHistory: reflog.ExpectEntries(hist),
		Rewrite:         true,
	})
	if err != nil {
		t.Fatalf("DeleteHistory rewrite: %v", err)
	}
	if len(delRes.Rewritten) != 2 || delRes.Rewritten[1].OldID != c1 || delRes.Rewritten[0].OldID != c2 {
		t.Fatalf("REQ-reftable-history-rewrite violated: got %+v", delRes.Rewritten)
	}

	// Expire all remaining entries without DeleteRefIfEmpty -> installs existence marker!
	expRes, err := store.Expire(ctx, reftable.ExpireOptions{
		Name:          mainRef,
		CutoffSeconds: 1000,
	})
	if err != nil {
		t.Fatalf("Expire all: %v", err)
	}
	if !expRes.LogExists {
		t.Fatalf("expected LogExists=true after emptying log without RemoveAll")
	}
	hasAfterEmpty, err := store.HasHistory(ctx, mainRef)
	if err != nil || !hasAfterEmpty {
		t.Fatalf("HasHistory on existence marker = %v, %v, want true", hasAfterEmpty, err)
	}
	emptyEntries, err := store.History(ctx, mainRef)
	if err != nil || len(emptyEntries) != 0 {
		t.Fatalf("History on existence marker = %v, %v, want empty", emptyEntries, err)
	}
	hNames, err := store.HistoryNames(ctx)
	if err != nil || !slices.Contains(hNames, mainRef) {
		t.Fatalf("HistoryNames missing marker-backed ref: %v, err=%v", hNames, err)
	}

	// Add a fresh entry on main, create an older entry on renamedRef to verify destination log key retention,
	// then rename main -> renamed (retargeting own HEAD!).
	otherID := testID(object.SHA1, 0x77)
	if err := store.AppendHistory(ctx, reflog.AppendRequest{
		Name:      renamedRef,
		OldID:     reference.NullID(object.SHA1),
		NewID:     otherID,
		Committer: testIdent(450),
		Message:   "prior-dest-entry",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendHistory(ctx, reflog.AppendRequest{
		Name:      mainRef,
		OldID:     c2,
		NewID:     c4,
		Committer: testIdent(500),
		Message:   "fresh-main-entry",
	}); err != nil {
		t.Fatal(err)
	}

	headName := reference.MustNewName("HEAD")
	trRes, err := store.TransferHistory(ctx, reflog.TransferRequest{
		Source:          mainRef,
		Destination:     renamedRef,
		OldSource:       reference.ExpectID(c4),
		OldDestination:  reference.ExpectNoRef(),
		Committer:       testIdent(600),
		Message:         "Branch: renamed refs/heads/main to refs/heads/renamed",
		RetargetSymref:  opt.Of(headName),
		RecordSymrefLog: true,
	})
	if err != nil {
		t.Fatalf("TransferHistory rename: %v", err)
	}
	if trRes.HasSourceRef || !trRes.HasDestRef || trRes.NewDestRef.TargetID() != c4 {
		t.Fatalf("unexpected TransferHistory result: %+v", trRes)
	}

	headVal, err := store.Lookup(ctx, reference.RawName("HEAD"))
	if err != nil || !headVal.IsSymbolic() || headVal.Target() != renamedRef {
		t.Fatalf("HEAD after rename = %v, %v, want symbolic %s", headVal, err, renamedRef)
	}
	headHist, err := store.History(ctx, reference.RawName("HEAD"))
	if err != nil || len(headHist) < 3 {
		t.Fatalf("HEAD history after rename = %+v, err=%v", headHist, err)
	}
	if !headHist[0].OldID.IsNull() || headHist[0].NewID != c4 || headHist[1].OldID != c4 || !headHist[1].NewID.IsNull() {
		t.Fatalf("HEAD transfer entries = %+v, want [0->c4, c4->0, ...]", headHist[:2])
	}

	// Destination history retains non-colliding prior destination entry AND has native [0->c4, c4->0] entries!
	dstHist, err := store.History(ctx, renamedRef)
	if err != nil || len(dstHist) != 4 {
		t.Fatalf("renamed history = %+v (len=%d), err=%v", dstHist, len(dstHist), err)
	}
	if !dstHist[0].OldID.IsNull() || dstHist[0].NewID != c4 ||
		dstHist[1].OldID != c4 || !dstHist[1].NewID.IsNull() ||
		dstHist[2].Message != "fresh-main-entry" ||
		dstHist[3].Message != "prior-dest-entry" {
		t.Fatalf("unexpected merged destination history: %+v", dstHist)
	}

	// Migrate store -> fresh reftable store and verify exact ref + history preservation.
	dstDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dstStore, err := refreftable.Open(ctx, dstDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reflog.Migrate(ctx, store, dstStore, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	migHist, err := dstStore.History(ctx, renamedRef)
	if err != nil || !slices.Equal(migHist, dstHist) {
		t.Fatalf("migrated history = %+v, want %+v (err=%v)", migHist, dstHist, err)
	}
}
