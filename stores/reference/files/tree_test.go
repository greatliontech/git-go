package reffiles_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestOpenTreeMemAndOS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	nextRef := reference.MustNewName("refs/heads/next")
	tagRef := reference.MustNewName("refs/tags/v1")

	memTree := filetree.NewMem(filetree.MemOptions{})
	packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{
		Name: tagRef,
		ID:   c1,
	}}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := memTree.PublishFile(ctx, "packed-refs", packedBytes, filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	osTree, err := filetree.OpenOS(t.TempDir(), filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer osTree.Close()
	if err := osTree.PublishFile(ctx, "packed-refs", packedBytes, filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	for _, tr := range []filetree.Tree{memTree, osTree} {
		opts := reffiles.DefaultOptions()
		opts.LooseLockTimeout = 0
		opts.PackedLockTimeout = 0
		opts.TrackedSymref = headRef
		opts.RetargetSymref = headRef

		store, err := reffiles.OpenTree(ctx, tr, object.SHA1, opts)
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		logStore, ok := reference.UnwrapAs[reflog.Store](store)
		if !ok {
			t.Fatal("expected reflog.Store capability on OpenTree result")
		}

		// Packed-refs lookup works out of the box.
		gotTag, err := store.Lookup(ctx, tagRef)
		if err != nil || gotTag.TargetID() != c1 {
			t.Fatalf("Lookup(tagRef) = (%v, %v), want %s", gotTag, err, c1)
		}

		// Create symbolic HEAD + direct main with reflog dual-logging.
		ident := object.Identity{
			Name:  "Tester",
			Email: "tester@example.com",
			When:  object.RecordedTime{Seconds: 1700000100},
		}
		if _, err := store.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: headRef, NoDeref: true, New: reference.SetSymbolic(mainRef)},
			},
		}); err != nil {
			t.Fatalf("seed HEAD: %v", err)
		}
		if _, err := logStore.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: mainRef,
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(c1),
				Log:  opt.Of(reflog.Input{Committer: ident, Message: "commit (initial): init"}),
			}},
		}); err != nil {
			t.Fatalf("UpdateWithLog(main): %v", err)
		}

		// Wire-exact loose file and reflog file exist inside tree!
		looseRaw, err := tr.ReadFile(ctx, "refs/heads/main")
		if err != nil || string(looseRaw) != c1.String()+"\n" {
			t.Fatalf("loose refs/heads/main = (%q, %v)", looseRaw, err)
		}
		headHist, err := logStore.History(ctx, headRef)
		if err != nil || len(headHist) != 1 || headHist[0].NewID != c1 {
			t.Fatalf("HEAD dual history = (%+v, %v)", headHist, err)
		}

		// Lock contention maps to reference.ErrLockHeld without leaking filetree.ErrLockHeld.
		held, err := tr.LockFile(ctx, "refs/heads/main", filetree.LockOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, lockErr := store.Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name: mainRef,
				Old:  reference.ExpectID(c1),
				New:  reference.SetDirect(c2),
			}},
		})
		if !errors.Is(lockErr, reference.ErrLockHeld) || errors.Is(lockErr, filetree.ErrLockHeld) {
			t.Fatalf("Update under held lock = %v, want reference.ErrLockHeld without filetree.ErrLockHeld", lockErr)
		}
		_ = held.Rollback()

		// TransferHistory renames main -> next and retargets HEAD.
		if _, err := logStore.TransferHistory(ctx, reflog.TransferRequest{
			Source:          mainRef,
			Destination:     nextRef,
			Committer:       ident,
			Message:         "rename main -> next",
			RecordSymrefLog: true,
		}); err != nil {
			t.Fatalf("TransferHistory: %v", err)
		}
		headVal, err := store.Lookup(ctx, headRef)
		if err != nil || !headVal.IsSymbolic() || headVal.Target() != nextRef {
			t.Fatalf("HEAD after TransferHistory = (%v, %v), want Symbolic(%s)", headVal, err, nextRef)
		}

		// Deleting packed tagRef rewrites packed-refs inside tree.
		if _, err := store.Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name: tagRef,
				Old:  reference.ExpectID(c1),
				New:  reference.Delete(),
			}},
		}); err != nil {
			t.Fatalf("Delete(tagRef): %v", err)
		}
		var scanned []string
		if err := store.Each(ctx, "", func(r reference.Ref) error {
			scanned = append(scanned, r.Name)
			return nil
		}); err != nil || !slices.Equal(scanned, []string{"HEAD", "refs/heads/next"}) {
			t.Fatalf("Each = (%v, %v), want [HEAD refs/heads/next]", scanned, err)
		}
	}
}

func TestOpenTreeCrossHandleCASFiltersDFAndOrphanReflog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	c3, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	mainRef := reference.MustNewName("refs/heads/main")
	exclRef := reference.MustNewName("refs/heads/excluded")
	rootCustom := reference.MustNewName("CUSTOM_ROOT")
	ident := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000100},
	}

	memTree := filetree.NewMem(filetree.MemOptions{})
	opts := reffiles.DefaultOptions()
	opts.LooseLockTimeout = 200 * time.Millisecond
	opts.IgnorePath = func(rel string, isDir bool) bool {
		return isDir && rel == "worktrees"
	}
	opts.MemberFilter = func(rel string, isDir bool) bool {
		return rel == "refs" || strings.HasPrefix(rel, "refs/")
	}
	opts.ExcludeNames = func(n reference.Name) bool {
		return n == exclRef
	}

	s1, err := reffiles.OpenTree(ctx, memTree, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := reffiles.OpenTree(ctx, memTree, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	ls1, _ := reference.UnwrapAs[reflog.Store](s1)

	// 1. Cross-handle CAS contention over shared MemTree: one wins, the other fails with ErrWrongOldValue!
	if _, err := s1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, targetID := range []object.ID{c2, c3} {
		wg.Add(1)
		st := s1
		if i == 1 {
			st = s2
		}
		go func(idx int, st reference.Store, id object.ID) {
			defer wg.Done()
			_, errs[idx] = st.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: mainRef,
					Old:  reference.ExpectID(c1),
					New:  reference.SetDirect(id),
				}},
			})
		}(i, st, targetID)
	}
	wg.Wait()
	wins := 0
	wrongOlds := 0
	for _, e := range errs {
		if e == nil {
			wins++
		} else if errors.Is(e, reference.ErrWrongOldValue) {
			wrongOlds++
		} else {
			t.Fatalf("unexpected concurrent CAS error: %v", e)
		}
	}
	if wins != 1 || wrongOlds != 1 {
		t.Fatalf("concurrent CAS outcomes: wins=%d wrongOlds=%d errs=%v, want 1 win + 1 ErrWrongOldValue", wins, wrongOlds, errs)
	}

	// 2. Loose D/F conflict during LockFile maps to reference.ErrNameConflict (not ErrStorageFailure)!
	if _, err := s1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/heads/main/sub"),
			New:  reference.SetDirect(c1),
		}},
	}); !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("D/F file-ancestor conflict = %v, want reference.ErrNameConflict", err)
	}
	if _, err := s1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/heads"),
			New:  reference.SetDirect(c1),
		}},
	}); !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("D/F dir-target conflict = %v, want reference.ErrNameConflict", err)
	}

	// 3. IgnorePath("worktrees", true), ExcludeNames, MemberFilter, RawStore(), safe-path reflog, and orphan-log suppression!
	wtHead := reference.MustNewName("worktrees/wt1/HEAD")
	if _, err := s1.Lookup(ctx, wtHead); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Lookup(IgnorePath dir child) = %v, want ErrInvalidName", err)
	}
	if _, err := ls1.History(ctx, wtHead); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("History(IgnorePath dir child) = %v, want ErrInvalidName", err)
	}
	if err := ls1.AppendHistory(ctx, reflog.AppendRequest{
		Name:      reference.RawName("packed-refs"),
		NewID:     c1,
		Committer: ident,
		Message:   "bad",
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("AppendHistory(packed-refs) = %v, want ErrInvalidName", err)
	}
	if _, err := s1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: exclRef, New: reference.SetDirect(c1)}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Update(ExcludeNames) = %v, want ErrInvalidName", err)
	}
	// RawStore clears MemberFilter and ExcludeNames while preserving IgnorePath!
	rawStore := reference.RawView(s1)
	if _, err := rawStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: rootCustom, New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("RawStore.Update(non-member rootCustom): %v", err)
	}
	if _, err := rawStore.Lookup(ctx, wtHead); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("RawStore.Lookup(IgnorePath wtHead) = %v, want ErrInvalidName", err)
	}

	// Orphan logs/<name> for absent ref returns (nil, nil) from History!
	orphanRef := reference.MustNewName("refs/heads/orphan")
	if err := ls1.AppendHistory(ctx, reflog.AppendRequest{
		Name:      orphanRef,
		NewID:     c1,
		Committer: ident,
		Message:   "orphan log",
	}); err != nil {
		t.Fatalf("AppendHistory(orphanRef): %v", err)
	}
	if has, err := ls1.HasHistory(ctx, orphanRef); err != nil || !has {
		t.Fatalf("HasHistory(orphanRef) = (%v, %v), want (true, nil)", has, err)
	}
	if hist, err := ls1.History(ctx, orphanRef); err != nil || len(hist) != 0 {
		t.Fatalf("History(orphanRef) = (%+v, %v), want empty when ref does not exist", hist, err)
	}
}

func TestOpenTreeHistoryCASPruningAndLooseAncestorNoOpDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	ident := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000200},
	}

	memTree := filetree.NewMem(filetree.MemOptions{})
	opts := reffiles.DefaultOptions()
	opts.LooseLockTimeout = 200 * time.Millisecond

	s1, err := reffiles.OpenTree(ctx, memTree, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := reffiles.OpenTree(ctx, memTree, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	ls1, _ := reference.UnwrapAs[reflog.Store](s1)
	tr1, _ := reference.UnwrapAs[reflog.Transferrer](s1)
	del1, _ := reference.UnwrapAs[reflog.Deleter](s1)

	// 1. Aborted nested creation (aborted at PhasePrepared while refs/heads/a/b.lock is held)
	// prunes empty parent directory so parent-prefix ref creation succeeds!
	nested := reference.MustNewName("refs/heads/a/b")
	parent := reference.MustNewName("refs/heads/a")
	abortBoom := errors.New("abort prepared")
	sawLockAtPrepared := false
	_, prepErr := s1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: nested, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)}},
		Callback: reference.TransactionHookFunc(func(ctx context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				if _, lErr := memTree.Lstat(ctx, "refs/heads/a/b.lock"); lErr == nil {
					sawLockAtPrepared = true
				}
				return abortBoom
			}
			return nil
		}),
	})
	if !errors.Is(prepErr, abortBoom) || !sawLockAtPrepared {
		t.Fatalf("prepared-aborted nested Update = (%v, sawLock=%v), want abortBoom with lock held", prepErr, sawLockAtPrepared)
	}
	if _, lErr := memTree.Lstat(ctx, "refs/heads/a"); !errors.Is(lErr, filetree.ErrNoEntry) {
		t.Fatalf("empty parent directory refs/heads/a was not pruned on rollback: %v", lErr)
	}
	if _, err := s1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: parent, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("parent creation after aborted nested Update failed: %v", err)
	}

	// 2. Unconstrained delete (ExpectAny, Delete) of non-existent child under loose ancestor succeeds without touching ancestor!
	resNoOp, err := s1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: nested, Old: reference.ExpectAny(), New: reference.Delete()}},
	})
	if err != nil || len(resNoOp.Outcomes) != 1 || !resNoOp.Outcomes[0].Applied {
		t.Fatalf("no-op delete under loose ancestor = (%+v, %v), want Applied=true, nil", resNoOp, err)
	}
	if gotParent, lErr := s1.Lookup(ctx, parent); lErr != nil || gotParent.TargetID() != c1 {
		t.Fatalf("Lookup(parent) after child no-op delete = (%v, %v), want %s", gotParent, lErr, c1)
	}

	// 3. Cross-handle TransferHistory CAS race against concurrent Update: exactly one wins, the other gets ErrWrongOldValue!
	dst := reference.MustNewName("refs/heads/next")
	var wg sync.WaitGroup
	var trErr, updErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, trErr = tr1.TransferHistory(ctx, reflog.TransferRequest{
			Source:         parent,
			Destination:    dst,
			OldSource:      reference.ExpectID(c1),
			OldDestination: reference.ExpectNoRef(),
			Committer:      ident,
			Message:        "rename",
		})
	}()
	go func() {
		defer wg.Done()
		_, updErr = s2.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: parent, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}},
		})
	}()
	wg.Wait()
	if (trErr == nil) == (updErr == nil) {
		t.Fatalf("concurrent TransferHistory vs Update: trErr=%v updErr=%v, want exactly one winner", trErr, updErr)
	}
	if trErr != nil && !errors.Is(trErr, reference.ErrWrongOldValue) && !errors.Is(trErr, reference.ErrLockHeld) {
		t.Fatalf("losing TransferHistory err = %v, want ErrWrongOldValue or ErrLockHeld", trErr)
	}
	if updErr != nil && !errors.Is(updErr, reference.ErrWrongOldValue) && !errors.Is(updErr, reference.ErrNotExist) && !errors.Is(updErr, reference.ErrLockHeld) {
		t.Fatalf("losing Update err = %v, want ErrWrongOldValue/ErrNotExist/ErrLockHeld", updErr)
	}
	if trErr == nil {
		if _, lErr := s1.Lookup(ctx, parent); !errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("after winning TransferHistory, source %s still exists: %v", parent, lErr)
		}
		if gotDst, lErr := s1.Lookup(ctx, dst); lErr != nil || gotDst.TargetID() != c1 {
			t.Fatalf("after winning TransferHistory, dst = (%v, %v), want %s", gotDst, lErr, c1)
		}
	} else {
		if gotSrc, lErr := s1.Lookup(ctx, parent); lErr != nil || gotSrc.TargetID() != c2 {
			t.Fatalf("after winning Update, source = (%v, %v), want %s", gotSrc, lErr, c2)
		}
		if _, lErr := s1.Lookup(ctx, dst); !errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("after losing TransferHistory, dst %s exists: %v", dst, lErr)
		}
	}

	// 4. TransferHistory with empty Destination fails upfront with ErrInvalidName even if source lock is held!
	heldLk, err := memTree.LockFile(ctx, "refs/heads/locked", filetree.LockOptions{WriteOptions: filetree.WriteOptions{CreateParents: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = heldLk.Rollback() }()
	if _, err := tr1.TransferHistory(ctx, reflog.TransferRequest{
		Source:      reference.MustNewName("refs/heads/locked"),
		Destination: reference.Name{},
		LockTimeout: opt.Of(time.Duration(0)),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("TransferHistory(empty Destination) = %v, want ErrInvalidName", err)
	}

	// 5. D/F self-prefix TransferHistory (refs/heads/df -> refs/heads/df/sub and back) + DeleteHistory under real .lock!
	dfSrc := reference.MustNewName("refs/heads/df")
	dfSub := reference.MustNewName("refs/heads/df/sub")
	if _, err := ls1.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: dfSrc,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "init df"}),
		}},
	}); err != nil {
		t.Fatalf("create df: %v", err)
	}
	if _, err := tr1.TransferHistory(ctx, reflog.TransferRequest{
		Source:         dfSrc,
		Destination:    dfSub,
		OldSource:      reference.ExpectID(c1),
		OldDestination: reference.ExpectNoRef(),
		Committer:      ident,
		Message:        "df -> df/sub",
	}); err != nil {
		t.Fatalf("TransferHistory(df -> df/sub): %v", err)
	}
	if _, err := tr1.TransferHistory(ctx, reflog.TransferRequest{
		Source:         dfSub,
		Destination:    dfSrc,
		OldSource:      reference.ExpectID(c1),
		OldDestination: reference.ExpectNoRef(),
		Committer:      ident,
		Message:        "df/sub -> df",
	}); err != nil {
		t.Fatalf("TransferHistory(df/sub -> df): %v", err)
	}
	expWrong := reference.ExpectID(c2)
	if _, err := del1.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:        dfSrc,
		RemoveAll:   true,
		DeleteRef:   true,
		ExpectedRef: expWrong,
	}); !errors.Is(err, reference.ErrWrongOldValue) {
		t.Fatalf("DeleteHistory(wrong ExpectedRef) = %v, want ErrWrongOldValue", err)
	}

	// 6. Leftover orphan logs/<name> is cleared on new ref creation (Log == nil and Log != nil)!
	orphanPlain := reference.MustNewName("refs/heads/orphan-plain")
	if err := ls1.AppendHistory(ctx, reflog.AppendRequest{
		Name:      orphanPlain,
		NewID:     c1,
		Committer: ident,
		Message:   "stale orphan",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: orphanPlain, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)}},
	}); err != nil {
		t.Fatal(err)
	}
	if hist, err := ls1.History(ctx, orphanPlain); err != nil || len(hist) != 0 {
		t.Fatalf("History after Update(Log==nil) over orphan log = (%+v, %v), want empty", hist, err)
	}

	orphanLogged := reference.MustNewName("refs/heads/orphan-logged")
	if err := ls1.AppendHistory(ctx, reflog.AppendRequest{
		Name:      orphanLogged,
		NewID:     c1,
		Committer: ident,
		Message:   "stale orphan 2",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ls1.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: orphanLogged,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "fresh creation"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if hist, err := ls1.History(ctx, orphanLogged); err != nil || len(hist) != 1 || hist[0].Message != "fresh creation" {
		t.Fatalf("History after UpdateWithLog over orphan log = (%+v, %v), want single fresh entry", hist, err)
	}

	// 7. Leftover descendant orphan log logs/refs/heads/p/child is cleared cleanly when creating refs/heads/p!
	if err := ls1.AppendHistory(ctx, reflog.AppendRequest{
		Name:      reference.MustNewName("refs/heads/p/child"),
		NewID:     c1,
		Committer: ident,
		Message:   "orphan child",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ls1.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: reference.MustNewName("refs/heads/p"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "parent with log"}),
		}},
	}); err != nil {
		t.Fatalf("UpdateWithLog(refs/heads/p) over orphan child log failed: %v", err)
	}

	// 8. Active descendant .lock under refs/heads/dl/child.lock returns reference.ErrLockHeld (not ErrStorageFailure)!
	descLk, err := memTree.LockFile(ctx, "refs/heads/dl/child", filetree.LockOptions{WriteOptions: filetree.WriteOptions{CreateParents: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = descLk.Rollback() }()
	if _, err := s1.Update(ctx, reference.Batch{
		Updates:     []reference.Update{{Name: reference.MustNewName("refs/heads/dl"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
		LockTimeout: opt.Of(10 * time.Millisecond),
	}); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("Update over active descendant .lock = %v, want reference.ErrLockHeld", err)
	}
}

func TestOpenTreeConcreteStoreMaintenanceAndPhysicalWalk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	renamedRef := reference.MustNewName("refs/heads/renamed")
	tagRef := reference.MustNewName("refs/tags/v1")
	identOld := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 1000}}
	identNew := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 2000}}

	memTree := filetree.NewMem(filetree.MemOptions{})
	opts := reffiles.DefaultOptions()
	opts.LooseLockTimeout = 0
	opts.PackedLockTimeout = 0
	opts.TrackedSymref = headRef
	opts.RetargetSymref = headRef

	// OpenTree returns concrete *reffiles.Store (not an opaque interface wrapper).
	var store *reffiles.Store
	store, err := reffiles.OpenTree(ctx, memTree, object.SHA1, opts)
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	if store.RootDir() != "" {
		t.Fatalf("MemTree store.RootDir() = %q, want empty", store.RootDir())
	}

	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: headRef, NoDeref: true, New: reference.SetSymbolic(mainRef)},
			{Name: tagRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("seed refs: %v", err)
	}
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: identOld, Message: "old entry"}),
		}},
	}); err != nil {
		t.Fatalf("UpdateWithLog(c1): %v", err)
	}
	if _, err := store.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: identNew, Message: "new entry"}),
		}},
	}); err != nil {
		t.Fatalf("UpdateWithLog(c2): %v", err)
	}

	// 1. MeasurePackRefs & PackRefs pack loose refs into packed-refs and prune loose files.
	measOpts := reffiles.DefaultMeasurePackOptions()
	measOpts.Objects = stubObjectChecker{format: object.SHA1}
	meas, err := store.MeasurePackRefs(ctx, measOpts)
	if err != nil || meas.EligibleLoose < 2 {
		t.Fatalf("MeasurePackRefs = (%+v, %v), want EligibleLoose >= 2", meas, err)
	}
	packOpts := reffiles.DefaultPackOptions()
	packOpts.Prune = true
	packRes, err := store.PackRefs(ctx, packOpts)
	if err != nil || !packRes.PackedReplaced || len(packRes.RemovedLoose) < 2 {
		t.Fatalf("PackRefs = (%+v, %v), want PackedReplaced=true and len(RemovedLoose)>=2", packRes, err)
	}
	if _, err := memTree.Lstat(ctx, "refs/tags/v1"); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("expected pruned loose refs/tags/v1, got err=%v", err)
	}
	if gotTag, err := store.Lookup(ctx, tagRef); err != nil || gotTag.TargetID() != c1 {
		t.Fatalf("Lookup(tagRef) after PackRefs = (%v, %v), want %s", gotTag, err, c1)
	}

	// 2. WalkPhysical visits packed-refs, root HEAD, and loose refs inside memTree.
	looseRef := reference.MustNewName("refs/heads/loose-only")
	if _, err := store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: looseRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("seed looseRef: %v", err)
	}
	var sawPacked, sawRoot, sawLoose int
	if err := store.WalkPhysical(ctx, &files.PhysicalVisitor{
		OnPackedRefs: func(files.PackedPhysicalFile) {
			sawPacked++
		},
		OnRootRegular: func(relPath string, _ []byte) {
			if relPath == "HEAD" {
				sawRoot++
			}
		},
		OnLooseEntry: func(files.LoosePhysicalEntry) {
			sawLoose++
		},
	}); err != nil {
		t.Fatalf("WalkPhysical: %v", err)
	}
	if sawPacked != 1 || sawRoot != 1 || sawLoose != 1 {
		t.Fatalf("WalkPhysical sawPacked=%d sawRoot=%d sawLoose=%d, want (1, 1, 1)", sawPacked, sawRoot, sawLoose)
	}

	// 3. ExtraRoots includes ONLY unreferenced reflog object IDs (not live refs' reflog IDs).
	cOrphan, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	orphanRef := reference.MustNewName("refs/heads/unborn-orphan")
	if err := store.AppendHistory(ctx, reflog.AppendRequest{
		Name:      orphanRef,
		NewID:     cOrphan,
		Committer: identNew,
		Message:   "unreferenced reflog entry",
	}); err != nil {
		t.Fatalf("AppendHistory(orphanRef): %v", err)
	}
	roots, err := store.ExtraRoots(ctx)
	if err != nil || !slices.Equal(roots, []object.ID{cOrphan}) {
		t.Fatalf("ExtraRoots = (%v, %v), want [%s] (excluding live reflogs %s, %s)", roots, err, cOrphan, c1, c2)
	}

	// 4. Expire prunes entries older than CutoffSeconds.
	expOpts := reffiles.DefaultExpireOptions()
	expOpts.Name = mainRef
	expOpts.CutoffSeconds = 1500
	expRes, err := store.Expire(ctx, expOpts)
	if err != nil || len(expRes.History.RemovedEntries) != 1 {
		t.Fatalf("Expire = (%+v, %v), want 1 removed entry", expRes, err)
	}
	if remHist, err := store.History(ctx, mainRef); err != nil || len(remHist) != 1 {
		t.Fatalf("History after Expire = (%+v, %v), want 1 remaining entry", remHist, err)
	}

	// 5. Concrete Transfer renames packed mainRef -> renamedRef and retargets HEAD.
	trOpts := reffiles.DefaultTransferOptions()
	trOpts.Source = mainRef
	trOpts.Destination = renamedRef
	trOpts.Committer = identNew
	trOpts.Message = "rename main -> renamed"
	trOpts.RecordSymrefLog = true
	if _, err := store.Transfer(ctx, trOpts); err != nil {
		t.Fatalf("Transfer: %v", err)
	}
	if gotHead, err := store.Lookup(ctx, headRef); err != nil || !gotHead.IsSymbolic() || gotHead.Target() != renamedRef {
		t.Fatalf("HEAD after Transfer = (%v, %v), want Symbolic(%s)", gotHead, err, renamedRef)
	}

	// 6. BindValidator, WithExcludeNames, WithPartitionFilter preserve tree backing.
	valErr := errors.New("blocked ref")
	vStore := store.BindValidator(reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return valErr }))
	if _, err := vStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/blocked"), New: reference.SetDirect(c1)}},
	}); !errors.Is(err, valErr) {
		t.Fatalf("BindValidator Update = %v, want valErr", err)
	}
	excl := store.WithExcludeNames(func(n reference.Name) bool { return n == tagRef })
	var visible []string
	if err := excl.Each(ctx, "", func(r reference.Ref) error {
		visible = append(visible, r.Name)
		return nil
	}); err != nil || slices.Contains(visible, tagRef.String()) || !slices.Contains(visible, renamedRef.String()) {
		t.Fatalf("WithExcludeNames Each = (%v, %v)", visible, err)
	}
	partExclTags := store.WithPartitionFilter(func(n reference.Name) bool { return n == tagRef })
	var filtered []string
	if err := partExclTags.RawStore().Each(ctx, "", func(r reference.Ref) error {
		filtered = append(filtered, r.Name)
		return nil
	}); err != nil || slices.Contains(filtered, tagRef.String()) || !slices.Contains(filtered, renamedRef.String()) {
		t.Fatalf("WithPartitionFilter RawStore().Each = (%v, %v), want %s excluded and %s present", filtered, err, tagRef, renamedRef)
	}
}

type stubObjectChecker struct{ format object.Format }

func (c stubObjectChecker) Format() object.Format                        { return c.format }
func (c stubObjectChecker) Has(context.Context, object.ID) (bool, error) { return true, nil }

func TestOpenTreeMixedTransferPartitionFilterAndWalkParity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	destRef := reference.MustNewName("refs/heads/dest")
	ident := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 1700000100}}

	memTree := filetree.NewMem(filetree.MemOptions{})
	treeOpts := reffiles.DefaultOptions()
	treeOpts.LooseLockTimeout = 5 * time.Second
	treeOpts.TrackedSymref = headRef
	treeOpts.RetargetSymref = headRef
	treeStore, err := reffiles.OpenTree(ctx, memTree, object.SHA1, treeOpts)
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	osStore, err := reffiles.Open(ctx, t.TempDir(), object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatalf("Open(os): %v", err)
	}

	// 1. OS Transfer / OpenPeer reject tree-backed peer stores without nil-pointer dereference.
	for _, tc := range []struct {
		name string
		opts reffiles.TransferOptions
	}{
		{"DestStore", reffiles.TransferOptions{TransferRequest: reflog.TransferRequest{Source: mainRef, Destination: destRef, Committer: ident}, DestStore: treeStore}},
		{"SymrefStore", reffiles.TransferOptions{TransferRequest: reflog.TransferRequest{Source: mainRef, Destination: destRef, Committer: ident}, SymrefStore: treeStore}},
		{"OtherViewStore", reffiles.TransferOptions{TransferRequest: reflog.TransferRequest{Source: mainRef, Destination: destRef, Committer: ident}, OtherViewStore: treeStore}},
	} {
		if _, err := osStore.Transfer(ctx, tc.opts); !errors.Is(err, reference.ErrCapabilityUnavailable) {
			t.Fatalf("osStore.Transfer(%s=treeStore) = %v, want ErrCapabilityUnavailable", tc.name, err)
		}
	}
	partOverTree := partition.New(treeStore, partition.Options{
		PrivateNames: pattern.Func(func(raw string) bool { return raw == "HEAD" }),
	})
	if _, err := reffiles.OpenPeer(ctx, partOverTree, reffiles.PeerOptions{PrivateDir: t.TempDir()}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("OpenPeer(tree-backed base) = %v, want ErrStorageFailure", err)
	}

	// 2. WithPartitionFilter blocks mutations (including via RawStore) and filters ReflogProperties.
	partFiltered := treeStore.WithPartitionFilter(func(n reference.Name) bool {
		return n == headRef || n == mainRef
	})
	props := partFiltered.ReflogProperties()
	if !props.TrackedSymref.IsZero() || !props.RetargetSymref.IsZero() {
		t.Fatalf("WithPartitionFilter(HEAD) ReflogProperties = %+v, want zero TrackedSymref/RetargetSymref", props)
	}
	if _, err := partFiltered.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c1)}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("partFiltered.Update(excluded) = %v, want ErrInvalidName", err)
	}
	if _, err := partFiltered.RawStore().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c1)}},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("partFiltered.RawStore().Update(excluded) = %v, want ErrInvalidName", err)
	}

	// 3. Seed ref + reflog, verify Expire honors LooseLockTimeout override and Transfer validates GracePeriod + same-store DestStore validator.
	if _, err := treeStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "init"}),
		}},
	}); err != nil {
		t.Fatalf("seed main: %v", err)
	}
	logLk, err := memTree.LockFile(ctx, "logs/refs/heads/main", filetree.LockOptions{WriteOptions: filetree.WriteOptions{CreateParents: true}})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	expOpts := reffiles.DefaultExpireOptions()
	expOpts.Name = mainRef
	expOpts.CutoffSeconds = 1800000000
	expOpts.LooseLockTimeout = opt.Of(time.Duration(0))
	_, expErr := treeStore.Expire(ctx, expOpts)
	_ = logLk.Rollback()
	if !errors.Is(expErr, reference.ErrLockHeld) || time.Since(t0) > time.Second {
		t.Fatalf("Expire(LooseLockTimeout=0 override) = %v in %s, want immediate ErrLockHeld", expErr, time.Since(t0))
	}

	negGrace := reffiles.DefaultTransferOptions()
	negGrace.Source = mainRef
	negGrace.Destination = destRef
	negGrace.Committer = ident
	negGrace.GracePeriod = opt.Of(-time.Second)
	if _, err := treeStore.Transfer(ctx, negGrace); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Transfer(negative GracePeriod) = %v, want ErrStorageFailure", err)
	}
	dstDenyErr := errors.New("denied destination view")
	deniedDst := treeStore.BindValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.OriginalName == destRef || req.TargetName == destRef {
			return dstDenyErr
		}
		return nil
	}))
	trDenied := reffiles.DefaultTransferOptions()
	trDenied.Source = mainRef
	trDenied.Destination = destRef
	trDenied.Committer = ident
	trDenied.DestStore = deniedDst
	if _, err := treeStore.Transfer(ctx, trDenied); !errors.Is(err, dstDenyErr) {
		t.Fatalf("Transfer(same-store DestStore validator) = %v, want dstDenyErr", err)
	}

	// 4. WalkPhysical populates LinkText + ModeString on symlinks and reports remaining unexamined paths on mid-walk cancel.
	if err := memTree.PutSymlink(ctx, "refs/heads/sym", "main", true); err != nil {
		t.Fatalf("PutSymlink: %v", err)
	}
	if err := memTree.PublishFile(ctx, "HEAD", []byte("ref: refs/heads/main\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := memTree.PublishFile(ctx, "packed-refs", []byte("# pack-refs with: peeled fully-peeled sorted \n"+c2.String()+" refs/tags/v2\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	var gotSym files.LoosePhysicalEntry
	if err := treeStore.WalkPhysical(ctx, &files.PhysicalVisitor{
		OnLooseEntry: func(e files.LoosePhysicalEntry) {
			if e.RelPath == "refs/heads/sym" {
				gotSym = e
			}
		},
	}); err != nil {
		t.Fatalf("WalkPhysical(symlink): %v", err)
	}
	if gotSym.Kind != files.PhysicalEntrySymlink || gotSym.LinkText != "main" || gotSym.SymlinkTarget != "refs/heads/main" || gotSym.ModeString == "" {
		t.Fatalf("WalkPhysical symlink entry = %+v, want LinkText=main, SymlinkTarget=refs/heads/main, non-empty ModeString", gotSym)
	}

	// Unresolvable symlink in confined tree populates UnresolvableDetail + :target unexamined.
	if err := memTree.PutSymlink(ctx, "refs/heads/sym-dangling", "missing-target", true); err != nil {
		t.Fatalf("PutSymlink(dangling): %v", err)
	}
	var gotDangling files.LoosePhysicalEntry
	var danglingUnexamined []string
	if err := treeStore.WalkPhysical(ctx, &files.PhysicalVisitor{
		OnLooseEntry: func(e files.LoosePhysicalEntry) {
			if e.RelPath == "refs/heads/sym-dangling" {
				gotDangling = e
			}
		},
		OnUnexamined: func(relPath string) {
			danglingUnexamined = append(danglingUnexamined, relPath)
		},
	}); err != nil {
		t.Fatalf("WalkPhysical(dangling): %v", err)
	}
	if gotDangling.UnresolvableDetail == "" || len(gotDangling.UnresolvableEvidence) == 0 || !slices.Contains(danglingUnexamined, "refs/heads/sym-dangling:target") {
		t.Fatalf("WalkPhysical(dangling) = (%+v, unexamined=%v), want UnresolvableDetail + :target unexamined", gotDangling, danglingUnexamined)
	}

	walkCtx, cancel := context.WithCancel(ctx)
	var unexamined []string
	walkErr := treeStore.WalkPhysical(walkCtx, &files.PhysicalVisitor{
		OnRootRegular: func(string, []byte) {
			cancel()
		},
		OnUnexamined: func(relPath string) {
			unexamined = append(unexamined, relPath)
		},
	})
	if !errors.Is(walkErr, context.Canceled) {
		t.Fatalf("WalkPhysical(canceled mid-walk) = %v, want context.Canceled", walkErr)
	}
	if !slices.Contains(unexamined, "packed-refs") {
		t.Fatalf("WalkPhysical(canceled mid-walk) unexamined = %v, want packed-refs included", unexamined)
	}

	// Boundary-escaping symlink in confined tree fails WalkPhysical with ErrStorageFailure and marks :target unexamined.
	if err := memTree.PutSymlink(ctx, "refs/heads/sym-escape", "../../../outside", true); err != nil {
		t.Fatalf("PutSymlink(escape): %v", err)
	}
	var escUnexamined []string
	if err := treeStore.WalkPhysical(ctx, &files.PhysicalVisitor{
		OnUnexamined: func(relPath string) {
			escUnexamined = append(escUnexamined, relPath)
		},
	}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("WalkPhysical(escaping symlink) = %v, want ErrStorageFailure", err)
	}
	if !slices.Contains(escUnexamined, "refs/heads/sym-escape:target") {
		t.Fatalf("WalkPhysical(escaping symlink) unexamined = %v, want refs/heads/sym-escape:target", escUnexamined)
	}
}

func TestOpenTreeSameMemTreeStoreIdentitySelfMigrateTransferAndSlotIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	mainRef := reference.MustNewName("refs/heads/main")
	nextRef := reference.MustNewName("refs/heads/next")
	ident := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 1700000300}}

	memTree := filetree.NewMem(filetree.MemOptions{})
	s1, err := reffiles.OpenTree(ctx, memTree, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	s2, err := reffiles.OpenTree(ctx, memTree, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Separate handles over the same comparable MemTree share StoreIdentity and SlotIdentity.
	if s1.StoreIdentity() != s2.StoreIdentity() {
		t.Fatalf("StoreIdentity mismatch across handles on same MemTree: %v != %v", s1.StoreIdentity(), s2.StoreIdentity())
	}
	if reference.ResolveSlotIdentity(s1, "refs/heads/main") != reference.ResolveSlotIdentity(s2, "refs/heads/main") {
		t.Fatalf("SlotIdentity mismatch across handles on same MemTree")
	}

	// 2. reference.Migrate detects self-migration across s1 and s2.
	if err := reference.Migrate(ctx, s1, s2); err == nil {
		t.Fatal("expected reference.Migrate(s1, s2) on same MemTree to refuse self-migration")
	}

	// 3. Intra-tree Transfer across s1 and s2 succeeds (including prefix-conflicting rename).
	if _, err := s1.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "init"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	trOpts := reffiles.DefaultTransferOptions()
	trOpts.Source = mainRef
	trOpts.Destination = nextRef
	trOpts.Committer = ident
	trOpts.Message = "rename across handles"
	trOpts.DestStore = s2
	if _, err := s1.Transfer(ctx, trOpts); err != nil {
		t.Fatalf("s1.Transfer(DestStore=s2): %v", err)
	}
	if got, err := s2.Lookup(ctx, nextRef); err != nil || got.TargetID() != c1 {
		t.Fatalf("s2.Lookup(nextRef) = (%v, %v), want %s", got, err, c1)
	}
}

func TestOpenTreeOSTreePreservesSharedPermCloseAndRootFDConfinement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("OSTree requires unix openat support")
	}
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	mainRef := reference.MustNewName("refs/heads/main")
	ident := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 1700000400}}

	rootDir := t.TempDir()
	osTree, err := filetree.OpenOS(rootDir, filetree.OSOptions{Perm: fsio.SharedPerm{Kind: fsio.SharedPermExact, Mode: 0o660}})
	if err != nil {
		t.Fatalf("OpenOS: %v", err)
	}
	defer osTree.Close()

	// OpenTree with DefaultOptions() (Perm == umask) must preserve osTree's 0660 SharedPerm
	// and match Open(rootDir)'s StoreIdentity.
	treeStore, err := reffiles.OpenTree(ctx, osTree, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(osTree): %v", err)
	}
	dirStore, err := reffiles.Open(ctx, rootDir, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatalf("Open(rootDir): %v", err)
	}
	if treeStore.StoreIdentity() != dirStore.StoreIdentity() {
		t.Fatalf("StoreIdentity mismatch between OpenTree(osTree) and Open(rootDir): %v != %v", treeStore.StoreIdentity(), dirStore.StoreIdentity())
	}

	if _, err := treeStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: "init"}),
		}},
	}); err != nil {
		t.Fatalf("UpdateWithLog: %v", err)
	}
	looseFi, err := os.Stat(filepath.Join(rootDir, "refs", "heads", "main"))
	if err != nil {
		t.Fatal(err)
	}
	if gotPerm := looseFi.Mode().Perm(); gotPerm != 0o660 {
		t.Fatalf("loose ref mode = %#o, want 0o660 from OSTree SharedPerm0660", gotPerm)
	}
	logFi, err := os.Stat(filepath.Join(rootDir, "logs", "refs", "heads", "main"))
	if err != nil {
		t.Fatal(err)
	}
	if gotPerm := logFi.Mode().Perm(); gotPerm != 0o660 {
		t.Fatalf("reflog mode = %#o, want 0o660 from OSTree SharedPerm0660", gotPerm)
	}

	// Replacing a subdirectory with an external symlink is blocked by OSTree O_NOFOLLOW confinement.
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(rootDir, "refs", "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := treeStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/escape/pwn"),
			New:  reference.SetDirect(c1),
		}},
	}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Update through symlinked subdir = %v, want ErrStorageFailure", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "pwn")); !os.IsNotExist(err) {
		t.Fatalf("escaped write materialized outside OSTree: %v", err)
	}

	// Closing osTree immediately invalidates subsequent store I/O rather than escaping via raw OS paths.
	if err := osTree.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := treeStore.Lookup(ctx, mainRef); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Lookup after osTree.Close() = %v, want ErrStorageFailure", err)
	}
	if _, err := treeStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c1)}},
	}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Update after osTree.Close() = %v, want ErrStorageFailure", err)
	}
}

type midReadReplacingTree struct {
	filetree.Tree
	replaceOnce atomic.Bool
	v2Bytes     []byte
}

func (m *midReadReplacingTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	data, err := m.Tree.ReadFile(ctx, path)
	if err == nil && path == "packed-refs" && m.replaceOnce.CompareAndSwap(false, true) {
		// Simulate an atomic writer replacing packed-refs with v2 after ReadFile read v1
		// and before post-read Lstat inspects packed-refs.
		if pErr := m.Tree.PublishFile(ctx, "packed-refs", m.v2Bytes, filetree.WriteOptions{}); pErr != nil {
			return nil, pErr
		}
	}
	return data, err
}

func TestTreePackedSnapshotConcurrentReplaceDuringReadDoesNotPoisonCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	tagRef := reference.MustNewName("refs/tags/v1")

	v1Bytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{Name: tagRef, ID: c1}}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	v2Bytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{Name: tagRef, ID: c2}}, true, true)
	if err != nil {
		t.Fatal(err)
	}

	memTree := filetree.NewMem(filetree.MemOptions{})
	if err := memTree.PublishFile(ctx, "packed-refs", v1Bytes, filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	rt := &midReadReplacingTree{Tree: memTree, v2Bytes: v2Bytes}
	// Replace occurs during OpenTree's initial loadPackedSnapshot (or first Lookup after InvalidateCache).
	rt.replaceOnce.Store(true)
	st, err := reffiles.OpenTree(ctx, rt, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	st.InvalidateCache()
	rt.replaceOnce.Store(false)

	// First Lookup sees v1 (which was current when ReadFile executed), while v2 replaces packed-refs mid-read.
	got1, err := st.Lookup(ctx, tagRef)
	if err != nil || got1.TargetID() != c1 {
		t.Fatalf("in-flight Lookup = (%v, %v), want %s", got1, err, c1)
	}

	// Subsequent Lookup must NOT be poisoned with v1 paired against v2's inode/mtime; it must observe v2.
	got2, err := st.Lookup(ctx, tagRef)
	if err != nil || got2.TargetID() != c2 {
		t.Fatalf("subsequent Lookup after mid-read replacement = (%v, %v), want %s (cache poisoned!)", got2, err, c2)
	}
}

func TestTreeSiblingLockBesideExistingDirectory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	zeroID := reference.NullID(object.SHA1)
	ident := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 1700000500}}
	refA := reference.MustNewName("refs/heads/a")
	refAB := reference.MustNewName("refs/heads/a/b")
	refZ := reference.MustNewName("refs/heads/z")

	// 1. AppendHistory & ImportHistory succeed on "refs/heads/a" when "refs/heads/a/" is a non-empty loose directory.
	memTree := filetree.NewMem(filetree.MemOptions{})
	st, err := reffiles.OpenTree(ctx, memTree, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: refAB, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendHistory(ctx, reflog.AppendRequest{
		Name:      refA,
		OldID:     zeroID,
		NewID:     c1,
		Committer: ident,
		Message:   "append beside dir",
	}); err != nil {
		t.Fatalf("AppendHistory(refs/heads/a beside refs/heads/a/b): %v", err)
	}
	if err := st.ImportHistory(ctx, refA, []reflog.Entry{{
		OldID:     zeroID,
		NewID:     c2,
		Committer: ident,
		Message:   "import beside dir",
	}}); err != nil {
		t.Fatalf("ImportHistory(refs/heads/a beside refs/heads/a/b): %v", err)
	}

	// 2. DeleteHistory & Update(Delete) on "refs/heads/a" (packed + log) while "refs/heads/a/"
	// is a non-empty directory must honor an active "refs/heads/a.lock" rather than bypassing it.
	memTree2 := filetree.NewMem(filetree.MemOptions{})
	packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{Name: refA, ID: c1}}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := memTree2.PublishFile(ctx, "packed-refs", packedBytes, filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	// Create an excluded loose descendant so refs/heads/a/ is a non-empty directory without conflicting logically.
	if err := memTree2.PublishFile(ctx, "refs/heads/a/excluded", []byte(c1.String()+"\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	// Hold refs/heads/a.lock externally inside the tree.
	if err := memTree2.AddFile(ctx, "refs/heads/a.lock", nil, filetree.WriteOptions{OwnerOnly: true}); err != nil {
		t.Fatal(err)
	}
	st2, err := reffiles.OpenTree(ctx, memTree2, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	st2Excl := st2.WithExcludeNames(func(n reference.Name) bool { return n.String() == "refs/heads/a/excluded" })
	if _, err := st2Excl.DeleteHistory(ctx, reflog.DeleteRequest{Name: refA, RemoveAll: true, DeleteRef: true}); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("DeleteHistory while refs/heads/a.lock held = %v, want ErrLockHeld", err)
	}
	if _, err := st2Excl.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: refA, New: reference.Delete()}},
	}); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("Update(Delete) while refs/heads/a.lock held = %v, want ErrLockHeld", err)
	}
	if err := memTree2.Remove(ctx, "refs/heads/a.lock"); err != nil {
		t.Fatal(err)
	}

	// 3. On OSTree, PhasePrepared acquires refs/heads/a.lock upfront (DeferredLock == false)
	// in canonical lexicographical order alongside Open(rootDir) with zero AB-BA lock inversion.
	if runtime.GOOS != "windows" {
		rootDir := t.TempDir()
		osTree, err := filetree.OpenOS(rootDir, filetree.OSOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer osTree.Close()

		opts := reffiles.DefaultOptions()
		opts.LooseLockTimeout = 3 * time.Second
		opts.PackedLockTimeout = 3 * time.Second
		treeStore, err := reffiles.OpenTree(ctx, osTree, object.SHA1, opts)
		if err != nil {
			t.Fatal(err)
		}
		dirStore, err := reffiles.Open(ctx, rootDir, object.SHA1, opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := treeStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: refAB, New: reference.SetDirect(c1)}},
		}); err != nil {
			t.Fatal(err)
		}

		var sawDeferred bool
		if _, err := treeStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: refAB, New: reference.Delete()},
				{Name: refA, New: reference.SetDirect(c1)},
				{Name: refZ, New: reference.SetDirect(c1)},
			},
			Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
				if ev.Phase == reference.PhasePrepared {
					for _, u := range ev.Updates {
						if u.DeferredLock {
							sawDeferred = true
						}
					}
				}
				return nil
			}),
		}); err != nil {
			t.Fatalf("treeStore Update({Delete a/b, Set a, Set z}): %v", err)
		}
		if sawDeferred {
			t.Fatal("expected zero DeferredLock updates when refs/heads/a.lock can be acquired beside refs/heads/a/")
		}

		// Reset to a/b and run concurrent multi-ref updates across treeStore and dirStore.
		if _, err := dirStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: refA, New: reference.Delete()},
				{Name: refAB, New: reference.SetDirect(c1)},
			},
		}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		errCh := make(chan error, 2)
		go func() {
			defer wg.Done()
			_, uErr := treeStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: refAB, New: reference.Delete()},
					{Name: refA, New: reference.SetDirect(c1)},
					{Name: refZ, New: reference.SetDirect(c1)},
				},
			})
			errCh <- uErr
		}()
		go func() {
			defer wg.Done()
			_, uErr := dirStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: refA, New: reference.SetDirect(c2)},
					{Name: refZ, New: reference.SetDirect(c2)},
				},
			})
			errCh <- uErr
		}()
		wg.Wait()
		close(errCh)
		for uErr := range errCh {
			if errors.Is(uErr, reference.ErrLockHeld) {
				t.Fatalf("unexpected AB-BA lock timeout between OpenTree(osTree) and Open(rootDir): %v", uErr)
			}
		}
	}
}

func TestPartitionOverMemTreesTransferHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	nextRef := reference.MustNewName("refs/heads/next")
	wtRef := reference.MustNewName("refs/worktree/local")
	promotedRef := reference.MustNewName("refs/heads/promoted")
	ident := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 1700000600}}

	sharedMem := filetree.NewMem(filetree.MemOptions{})
	privMem := filetree.NewMem(filetree.MemOptions{})
	opts := reffiles.DefaultOptions()
	opts.TrackedSymref = headRef
	opts.RetargetSymref = headRef

	sharedBrick, err := reffiles.OpenTree(ctx, sharedMem, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	privBrick, err := reffiles.OpenTree(ctx, privMem, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}

	partStore := partition.New(sharedBrick, partition.Options{
		Private: privBrick,
		PrivateNames: pattern.Func(func(raw string) bool {
			return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/")
		}),
	})
	logStore, ok := reference.UnwrapAs[reflog.Store](partStore)
	if !ok {
		t.Fatal("partition.Store does not expose reflog.Store")
	}

	if _, err := logStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "init main"})},
			{Name: headRef, New: reference.SetSymbolic(mainRef), NoDeref: true, Log: opt.Of(reflog.Input{Committer: ident, Message: "checkout main"})},
			{Name: wtRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "init wt"})},
		},
	}); err != nil {
		t.Fatalf("UpdateWithLog: %v", err)
	}

	// 1. Intra-shared TransferHistory with private HEAD retargeting succeeds.
	if _, err := logStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      mainRef,
		Destination: nextRef,
		Committer:   ident,
		Message:     "rename main -> next",
	}); err != nil {
		t.Fatalf("TransferHistory(shared -> shared with private HEAD): %v", err)
	}
	headVal, err := partStore.Lookup(ctx, headRef)
	if err != nil || !headVal.IsSymbolic() || headVal.Target() != nextRef {
		t.Fatalf("HEAD after rename = (%v, %v), want symbolic -> %s", headVal, err, nextRef)
	}

	// 2. Cross-partition TransferHistory (private -> shared) succeeds across peered MemTree bricks.
	if _, err := logStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      wtRef,
		Destination: promotedRef,
		Committer:   ident,
		Message:     "promote worktree ref",
	}); err != nil {
		t.Fatalf("TransferHistory(private -> shared): %v", err)
	}
	if got, err := partStore.Lookup(ctx, promotedRef); err != nil || got.TargetID() != c1 {
		t.Fatalf("Lookup(promoted) = (%v, %v), want %s", got, err, c1)
	}
}

type removeOutcomeUnknownTree struct {
	filetree.Tree
	targetRel string
}

func (r *removeOutcomeUnknownTree) Remove(ctx context.Context, path string) error {
	err := r.Tree.Remove(ctx, path)
	if err == nil && path == r.targetRel {
		return &filetree.OutcomeUnknownError{
			Path:            path,
			RenameCompleted: true,
			Err:             errors.New("injected parent sync failure after unlink"),
		}
	}
	return err
}

func TestTreeRemoveOutcomeUnknownInDeleteDoesNotResurrectPackedRefs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	mainRef := reference.MustNewName("refs/heads/main")

	memTree := filetree.NewMem(filetree.MemOptions{})
	packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{Name: mainRef, ID: c1}}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := memTree.PublishFile(ctx, "packed-refs", packedBytes, filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := memTree.PublishFile(ctx, "refs/heads/main", []byte(c2.String()+"\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}

	faultTree := &removeOutcomeUnknownTree{Tree: memTree, targetRel: "refs/heads/main"}
	st, err := reffiles.OpenTree(ctx, faultTree, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	_, uErr := st.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.Delete()}},
	})
	var boue *reference.BatchOutcomeUnknownError
	if !errors.As(uErr, &boue) || !errors.Is(uErr, reference.ErrOutcomeUnknown) {
		t.Fatalf("Update(Delete) = %T (%v), want *reference.BatchOutcomeUnknownError", uErr, uErr)
	}
	if errors.Is(uErr, filetree.ErrOutcomeUnknown) {
		t.Fatalf("Update(Delete) leaked raw filetree.ErrOutcomeUnknown: %v", uErr)
	}
	// Since both packed-refs removal and loose unlink already completed, refs/heads/main
	// must NOT be resurrected in packed-refs!
	if _, lErr := st.Lookup(ctx, mainRef); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("Lookup(main) after post-unlink OutcomeUnknown = %v, want ErrNotExist (packed-refs was resurrected!)", lErr)
	}
}

type comparableValueTree struct {
	*filetree.MemTree
	tag string
}

type uncomparableSliceTree struct {
	*filetree.MemTree
	extra []string
}

type dynamicUncomparableAnyTree struct {
	*filetree.MemTree
	meta any
}

func TestOpenTreeComparableValueAndUncomparableTrees(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	mainRef := reference.MustNewName("refs/heads/main")

	// (a) Comparable value struct: distinct OpenTree handles share StoreIdentity and refuse self-Migrate.
	memA := filetree.NewMem(filetree.MemOptions{})
	valTree1 := comparableValueTree{MemTree: memA, tag: "v1"}
	valTree2 := comparableValueTree{MemTree: memA, tag: "v1"}
	sv1, err := reffiles.OpenTree(ctx, valTree1, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	sv2, err := reffiles.OpenTree(ctx, valTree2, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if sv1.StoreIdentity() != sv2.StoreIdentity() {
		t.Fatalf("comparable value tree StoreIdentity mismatch: %v != %v", sv1.StoreIdentity(), sv2.StoreIdentity())
	}
	if err := reference.Migrate(ctx, sv1, sv2); err == nil {
		t.Fatal("expected reference.Migrate(sv1, sv2) on identical comparable value tree to refuse self-migration")
	}

	// (b) Statically uncomparable struct & (c) dynamically uncomparable struct (any holding []int):
	// neither panics in unique.Make; each handle gets a distinct fallback StoreIdentity and supports updates.
	memB := filetree.NewMem(filetree.MemOptions{})
	su1, err := reffiles.OpenTree(ctx, uncomparableSliceTree{MemTree: memB, extra: []string{"x"}}, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	su2, err := reffiles.OpenTree(ctx, uncomparableSliceTree{MemTree: memB, extra: []string{"x"}}, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if su1.StoreIdentity() == (reference.StoreID{}) || su1.StoreIdentity() == su2.StoreIdentity() {
		t.Fatalf("uncomparable slice tree StoreIdentity = (%v, %v), want distinct non-zero fallback IDs", su1.StoreIdentity(), su2.StoreIdentity())
	}

	memC := filetree.NewMem(filetree.MemOptions{})
	sd1, err := reffiles.OpenTree(ctx, dynamicUncomparableAnyTree{MemTree: memC, meta: []int{1, 2}}, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if sd1.StoreIdentity() == (reference.StoreID{}) {
		t.Fatal("dynamically uncomparable any tree returned zero StoreIdentity")
	}
	if _, err := sd1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("Update on dynamically uncomparable tree: %v", err)
	}
}

type dirPrunedAfterReadDirTree struct {
	filetree.Tree
	inAcquireLock atomic.Bool
	prunedNow     atomic.Bool
}

func (d *dirPrunedAfterReadDirTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	lk, err := d.Tree.LockFile(ctx, path, opts)
	if err != nil && path == "refs/heads/a" {
		d.inAcquireLock.Store(true)
	}
	return lk, err
}

func (d *dirPrunedAfterReadDirTree) ReadDir(ctx context.Context, path string) ([]filetree.EntryInfo, error) {
	entries, err := d.Tree.ReadDir(ctx, path)
	if err == nil && path == "refs/heads/a" && d.inAcquireLock.Load() && d.prunedNow.CompareAndSwap(false, true) {
		_ = d.Tree.Remove(ctx, "refs/heads/a/b")
		_ = d.Tree.Remove(ctx, "refs/heads/a")
	}
	return entries, err
}

func TestTreeAcquireLockConcurrentDirPruneRetriesLockFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	refA := reference.MustNewName("refs/heads/a")

	memTree := filetree.NewMem(filetree.MemOptions{})
	if err := memTree.PublishFile(ctx, "refs/heads/a/b", []byte(c1.String()+"\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	wrapper := &dirPrunedAfterReadDirTree{Tree: memTree}
	st, err := reffiles.OpenTree(ctx, wrapper, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	stExcl := st.WithExcludeNames(func(n reference.Name) bool { return n.String() == "refs/heads/a/b" })

	if _, err := stExcl.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: refA, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("Update(refs/heads/a) after concurrent dir prune during acquireLock: %v", err)
	}
	if !wrapper.prunedNow.Load() {
		t.Fatal("expected mid-acquireLock directory prune hook to fire")
	}
	if got, err := stExcl.Lookup(ctx, refA); err != nil || got.TargetID() != c1 {
		t.Fatalf("Lookup(refs/heads/a) = (%v, %v), want %s", got, err, c1)
	}
}

type failRemoveTargetTree struct {
	filetree.Tree
	blockTarget atomic.Bool
	targetRel   string
}

func (f *failRemoveTargetTree) Remove(ctx context.Context, path string) error {
	if path == f.targetRel && f.blockTarget.Load() {
		return &filetree.StorageFailureError{Path: path, Op: "unlink", Err: errors.New("injected source unlink failure")}
	}
	return f.Tree.Remove(ctx, path)
}

func TestCrossMemTreeTransferTempRetainedByUnpeeredSingleBrickRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	privRef := reference.MustNewName("refs/heads/priv")
	subRef := reference.MustNewName("refs/heads/priv/sub")
	otherSrc := reference.MustNewName("refs/heads/other1")
	otherDst := reference.MustNewName("refs/heads/other2")
	ident := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 1700000700}}

	privMem := filetree.NewMem(filetree.MemOptions{})
	sharedMem := filetree.NewMem(filetree.MemOptions{})
	privFault := &failRemoveTargetTree{Tree: privMem, targetRel: "refs/heads/priv"}

	privBrick, err := reffiles.OpenTree(ctx, privFault, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	sharedBrick, err := reffiles.OpenTree(ctx, sharedMem, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	partStore := partition.New(sharedBrick, partition.Options{
		Private:      privBrick,
		PrivateNames: pattern.Func(func(raw string) bool { return raw == "refs/heads/priv" }),
	})
	logStore, ok := reference.UnwrapAs[reflog.Store](partStore)
	if !ok {
		t.Fatal("partition.Store does not expose reflog.Store")
	}

	if _, err := logStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: privRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "init priv"})},
			{Name: otherSrc, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: ident, Message: "init other"})},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Interrupt cross-partition rename ("refs/heads/priv" in privMem -> "refs/heads/priv/sub" in sharedMem)
	// after .tmp-renamed-log-<hex> is written in sharedMem, before "refs/heads/priv" is deleted in privMem.
	privFault.blockTarget.Store(true)
	if _, err := logStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      privRef,
		Destination: subRef,
		Committer:   ident,
		Message:     "interrupted cross-tree rename",
	}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("interrupted TransferHistory = %v, want ErrStorageFailure", err)
	}

	// Running recovery via the unpeered sharedBrick alone must retain the cross-tree temporary
	// rather than misattributing it as an intra-sharedMem transfer and rolling forward "refs/heads/priv/sub".
	trOpts := reffiles.DefaultTransferOptions()
	trOpts.Source = otherSrc
	trOpts.Destination = otherDst
	trOpts.Committer = ident
	trOpts.Message = "unrelated shared rename"
	trRes, err := sharedBrick.Transfer(ctx, trOpts)
	if err != nil {
		t.Fatalf("unpeered sharedBrick.Transfer: %v", err)
	}
	if len(trRes.Cleanup.RetainedTemporaries) != 1 {
		t.Fatalf("unpeered sharedBrick RetainedTemporaries = %v, want 1 retained cross-tree temp", trRes.Cleanup.RetainedTemporaries)
	}
	if _, err := sharedBrick.Lookup(ctx, subRef); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("unpeered sharedBrick rolled forward %s (%v) while %s is still live in privMem!", subRef, err, privRef)
	}

	// Re-enabling privMem and running TransferHistory on peered partStore recovers the cross-tree temporary cleanly.
	privFault.blockTarget.Store(false)
	if _, err := logStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      otherDst,
		Destination: otherSrc,
		Committer:   ident,
		Message:     "trigger peered recovery",
	}); err != nil {
		t.Fatalf("peered TransferHistory recovery: %v", err)
	}
	logRefsEntries, err := sharedMem.ReadDir(ctx, "logs/refs")
	if err != nil {
		t.Fatalf("ReadDir(logs/refs): %v", err)
	}
	for _, e := range logRefsEntries {
		if files.IsTransferTempName(e.Name) {
			t.Fatalf("peered recovery left orphaned transfer temporary %q in sharedMem/logs/refs", e.Name)
		}
	}
	if gotPriv, err := partStore.Lookup(ctx, privRef); err != nil || gotPriv.TargetID() != c1 {
		t.Fatalf("Lookup(privRef) after peered rollback recovery = (%v, %v), want %s", gotPriv, err, c1)
	}
}

type addFileCleanupFaultTree struct {
	filetree.Tree
	faultOnce atomic.Bool
	lockRel   string
}

func (f *addFileCleanupFaultTree) AddFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	err := f.Tree.AddFile(ctx, path, data, opts)
	if err == nil && path == f.lockRel && f.faultOnce.CompareAndSwap(false, true) {
		return &filetree.StorageFailureError{
			Path:       path,
			Op:         "unlink-staging",
			CleanupErr: errors.New("injected staging cleanup failure after linkat"),
		}
	}
	return err
}

func TestTreeAcquireDirSiblingLockUnlinksOnCleanupOnlyAddFileError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	zeroID := reference.NullID(object.SHA1)
	refA := reference.MustNewName("refs/heads/a")
	ident := object.Identity{Name: "Tester", Email: "tester@example.com", When: object.RecordedTime{Seconds: 1700000800}}

	memTree := filetree.NewMem(filetree.MemOptions{})
	if err := memTree.PublishFile(ctx, "refs/heads/a/b", []byte(c1.String()+"\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	faultTree := &addFileCleanupFaultTree{Tree: memTree, lockRel: "refs/heads/a.lock"}
	st, err := reffiles.OpenTree(ctx, faultTree, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	if err := st.AppendHistory(ctx, reflog.AppendRequest{
		Name:      refA,
		OldID:     zeroID,
		NewID:     c1,
		Committer: ident,
		Message:   "first attempt",
	}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("first AppendHistory = %v, want ErrStorageFailure", err)
	}
	if _, lErr := memTree.Lstat(ctx, "refs/heads/a.lock"); !errors.Is(lErr, filetree.ErrNoEntry) {
		t.Fatalf("orphaned refs/heads/a.lock remained after cleanup-only AddFile failure: %v", lErr)
	}
	if err := st.AppendHistory(ctx, reflog.AppendRequest{
		Name:      refA,
		OldID:     zeroID,
		NewID:     c1,
		Committer: ident,
		Message:   "second attempt succeeds",
	}); err != nil {
		t.Fatalf("second AppendHistory = %v, want nil", err)
	}
}

type postRenameOutcomeSiblingTree struct {
	*filetree.MemTree
	forceSiblingLock atomic.Bool
	fakeDirLstat     atomic.Bool
	onPostRename     func()
}

func (t *postRenameOutcomeSiblingTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	if path == "logs/refs/heads/a" && t.forceSiblingLock.CompareAndSwap(true, false) {
		t.fakeDirLstat.Store(true)
		return nil, &filetree.EntryExistsError{Path: path}
	}
	return t.MemTree.LockFile(ctx, path, opts)
}

func (t *postRenameOutcomeSiblingTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	if path == "logs/refs/heads/a" && t.fakeDirLstat.CompareAndSwap(true, false) {
		return filetree.EntryInfo{Name: "a", Path: path, Kind: filetree.KindDirectory}, nil
	}
	return t.MemTree.Lstat(ctx, path)
}

func (t *postRenameOutcomeSiblingTree) Rename(ctx context.Context, src, dst string, replace bool) error {
	if err := t.MemTree.Rename(ctx, src, dst, replace); err != nil {
		return err
	}
	if src == "logs/refs/heads/a.lock" && dst == "logs/refs/heads/a" && t.onPostRename != nil {
		t.onPostRename()
		return &filetree.OutcomeUnknownError{
			Path:            dst,
			RenameCompleted: true,
			Err:             errors.New("simulated post-rename dir sync failure"),
		}
	}
	return nil
}

func TestTreeSiblingLockPostRenameOutcomeUnknownPreservesSuccessorLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	refA := reference.MustNewName("refs/heads/a")

	mem := filetree.NewMem(filetree.MemOptions{})
	ft := &postRenameOutcomeSiblingTree{
		MemTree: mem,
		onPostRename: func() {
			// Simulate a concurrent successor writer acquiring logs/refs/heads/a.lock right after rename completed.
			_ = mem.AddFile(ctx, "logs/refs/heads/a.lock", []byte("successor-lock"), filetree.WriteOptions{OwnerOnly: true})
		},
	}
	st, err := reffiles.OpenTree(ctx, ft, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, st, reference.Update{Name: refA, New: reference.SetDirect(c1)}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendHistory(ctx, reflog.AppendRequest{
		Name:      refA,
		OldID:     reference.NullID(object.SHA1),
		NewID:     c1,
		Committer: testIdent(100),
		Message:   "init",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendHistory(ctx, reflog.AppendRequest{
		Name:      refA,
		OldID:     c1,
		NewID:     c2,
		Committer: testIdent(200),
		Message:   "second",
	}); err != nil {
		t.Fatal(err)
	}

	curLogs, err := st.History(ctx, refA)
	if err != nil {
		t.Fatal(err)
	}
	ft.forceSiblingLock.Store(true)
	_, err = st.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            refA,
		Ordinals:        []int{1},
		ExpectedHistory: reflog.ExpectEntries(curLogs),
		Rewrite:         true,
	})
	if !errors.Is(err, reference.ErrOutcomeUnknown) {
		t.Fatalf("DeleteHistory with post-rename OutcomeUnknown = %v, want ErrOutcomeUnknown", err)
	}
	gotLock, lErr := mem.ReadFile(ctx, "logs/refs/heads/a.lock")
	if lErr != nil || string(gotLock) != "successor-lock" {
		t.Fatalf("successor logs/refs/heads/a.lock unlinked after RenameCompleted=true: (%q, %v)", gotLock, lErr)
	}
}
