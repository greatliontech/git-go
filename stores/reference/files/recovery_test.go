package reffiles_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestHistoryLifecycleTransferAndCrashRecoveryTemporaries(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repoRoot := t.TempDir()
	clk := &fixedClock{now: time.Unix(1_700_000_000, 0)}
	s, err := reffiles.Open(ctx, repoRoot, object.SHA1, reffiles.Options{
		Now:                 clk.Now,
		TransferGracePeriod: 10 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	c3 := oid(t, object.SHA1, '3')

	head := reference.MustNewName("HEAD")
	branchA := reference.MustNewName("refs/heads/a")
	branchAB := reference.MustNewName("refs/heads/a/b")
	unborn := reference.MustNewName("refs/heads/unborn")

	// AppendHistory on an absent reference creates logs/refs/heads/unborn:
	// HasHistory == true, HistoryNames includes unborn, History returns nil (REQ-reference-files-log-leftover),
	// and NewRootSource(s).Roots includes c3 via ExtraRoots (REQ-reference-history-roots)!
	if err := s.AppendHistory(ctx, reflog.AppendRequest{
		Name:      unborn,
		OldID:     reference.NullID(object.SHA1),
		NewID:     c3,
		Committer: testIdent(10),
		Message:   "  unborn\n\tlog  ",
	}); err != nil {
		t.Fatalf("AppendHistory(unborn): %v", err)
	}
	if has, err := s.HasHistory(ctx, unborn); err != nil || !has {
		t.Fatalf("HasHistory(unborn) = (%v, %v), want true", has, err)
	}
	if hist, err := s.History(ctx, unborn); err != nil || len(hist) != 0 {
		t.Fatalf("History(absent ref unborn) = (%v, %v), want empty per REQ-reference-files-log-leftover", hist, err)
	}
	hNames, err := s.HistoryNames(ctx)
	if err != nil || !slices.Contains(hNames, unborn) {
		t.Fatalf("HistoryNames = (%v, %v), want unborn included", hNames, err)
	}
	roots, err := reflog.NewRootSource(s).Roots(ctx)
	if err != nil || !slices.Contains(roots, c3) {
		t.Fatalf("NewRootSource missing absent-ref log root %s: roots=%v err=%v", c3, roots, err)
	}

	// Seed HEAD -> refs/heads/a and 2 log entries on refs/heads/a.
	if err := reflog.Apply(ctx, s,
		reflog.BatchUpdate{Name: head, New: reference.SetSymbolic(branchA), NoDeref: true, Log: opt.Of(reflog.Input{Committer: testIdent(20), Message: "checkout a"})},
		reflog.BatchUpdate{Name: branchA, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(20), Message: "a1"})},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(head),
		Updates: []reflog.BatchUpdate{{
			Name: branchA,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(30), Message: "a2"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Prefix-conflicting rename: refs/heads/a -> refs/heads/a/b!
	// Verifies source-first deletion, .tmp-renamed-log usage, tip->tip branch log, and HEAD retarget + tip->0 / 0->tip logs.
	trRes, err := s.Transfer(ctx, reffiles.TransferOptions{
		TransferRequest: reflog.TransferRequest{
			Source:          branchA,
			Destination:     branchAB,
			OldSource:       reference.ExpectID(c2),
			OldDestination:  reference.ExpectNoRef(),
			Committer:       testIdent(40),
			Message:         "Branch: renamed refs/heads/a to refs/heads/a/b",
			RetargetSymref:  opt.Of(head),
			RecordLog:       true,
			RecordSymrefLog: true,
		},
	})
	if err != nil {
		t.Fatalf("Transfer a -> a/b: %v", err)
	}
	if !trRes.History.HasDestRef || trRes.History.HasSourceRef {
		t.Fatalf("unexpected Transfer result: %+v", trRes.History)
	}
	if hVal, err := s.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != branchAB {
		t.Fatalf("HEAD after rename = (%v, %v), want Symbolic(%s)", hVal, err, branchAB)
	}
	abLogs, err := s.History(ctx, branchAB)
	if err != nil || len(abLogs) != 3 || abLogs[0].OldID != c2 || abLogs[0].NewID != c2 {
		t.Fatalf("a/b logs = (%+v, %v), want 3 entries with newest c2->c2", abLogs, err)
	}
	headLogs, err := s.History(ctx, head)
	if err != nil || len(headLogs) != 4 || !headLogs[1].NewID.IsNull() || headLogs[0].NewID != c2 {
		t.Fatalf("HEAD logs after rename = (%+v, %v), want 4 entries with newest tip->0 then 0->tip", headLogs, err)
	}

	// Reverse prefix-conflicting rename: refs/heads/a/b -> refs/heads/a!
	if _, err := s.Transfer(ctx, reffiles.TransferOptions{
		TransferRequest: reflog.TransferRequest{
			Source:         branchAB,
			Destination:    branchA,
			OldSource:      reference.ExpectID(c2),
			OldDestination: reference.ExpectNoRef(),
			Committer:      testIdent(50),
		},
	}); err != nil {
		t.Fatalf("reverse Transfer a/b -> a: %v", err)
	}

	// DeleteHistory: deleting oldest entry with Rewrite=true zeroes the new oldest entry's OldID (REQ-reference-files-history-rewrite)!
	curALogs, err := s.History(ctx, branchA)
	if err != nil {
		t.Fatal(err)
	}
	delRes, err := s.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            branchA,
		Ordinals:        []int{len(curALogs) - 1},
		ExpectedHistory: reflog.ExpectEntries(curALogs),
		Rewrite:         true,
	})
	if err != nil {
		t.Fatalf("DeleteHistory oldest: %v", err)
	}
	oldestRetained := delRes.Rewritten[len(delRes.Rewritten)-1]
	if !oldestRetained.OldID.IsNull() {
		t.Fatalf("files Rewrite oldest OldID = %s, want NullID (REQ-reference-files-history-rewrite)", oldestRetained.OldID)
	}

	// Emptying all entries without DeleteRefIfEmpty retains a 0-byte log file (HasHistory == true, REQ-reference-files-history-empty).
	expRes, err := s.Expire(ctx, reffiles.ExpireOptions{
		Name:          branchA,
		CutoffSeconds: 9999,
	})
	if err != nil || !expRes.History.LogExists {
		t.Fatalf("Expire all entries = (%+v, %v), want LogExists=true (0-byte file)", expRes, err)
	}
	if has, _ := s.HasHistory(ctx, branchA); !has {
		t.Fatalf("HasHistory after emptying log = false, want true")
	}

	// Simulate crash-recovery transfer temporaries in logs/refs/.tmp-renamed-log-<id>:
	// Case A (REQ-reference-files-history-transfer-roll-forward & REQ-reference-files-history-transfer-roots):
	// Prefix-conflicting rename crashed when both source and destination are absent -> ExtraRoots exposes tip & log IDs,
	// and next Expire rolls forward destination log + destination value and removes the temporary!
	orphanTip := oid(t, object.SHA1, '8')
	logID := oid(t, object.SHA1, '7')
	srcCrash := reference.MustNewName("refs/heads/crash")
	dstCrash := reference.MustNewName("refs/heads/crash/sub")
	logLine, err := reflog.FormatLogEntry(object.SHA1, dstCrash, reflog.Entry{
		OldID:     logID,
		NewID:     orphanTip,
		Committer: testIdent(60),
		Message:   "captured before crash",
	})
	if err != nil {
		t.Fatal(err)
	}
	tempA := fmt.Sprintf(
		"# git-go-transfer v1\nformat sha1\nmode rename\nprefix_conflict true\nsource %s\ndestination %s\ntip %s\nhad_source_log true\n---\n%s",
		srcCrash, dstCrash, orphanTip, string(logLine),
	)
	tempAPath := filepath.Join(repoRoot, "logs", "refs", ".tmp-renamed-log-aaaa1111")
	if err := os.WriteFile(tempAPath, []byte(tempA), 0o644); err != nil {
		t.Fatal(err)
	}

	extraRoots, err := reflog.NewRootSource(s).Roots(ctx)
	if err != nil || !slices.Contains(extraRoots, orphanTip) || !slices.Contains(extraRoots, logID) {
		t.Fatalf("NewRootSource missing crash-temp roots: %v (err=%v)", extraRoots, err)
	}

	rfExp, err := s.Expire(ctx, reffiles.ExpireOptions{Name: branchA, CutoffSeconds: 0})
	if err != nil {
		t.Fatalf("Expire with roll-forward cleanup: %v", err)
	}
	if !slices.Contains(rfExp.Cleanup.InstalledValues, dstCrash) || !slices.Contains(rfExp.Cleanup.RestoredHistories, dstCrash) {
		t.Fatalf("roll-forward cleanup result = %+v, want dstCrash installed & restored", rfExp.Cleanup)
	}
	if v, err := s.Lookup(ctx, dstCrash); err != nil || v.TargetID() != orphanTip {
		t.Fatalf("rolled-forward dstCrash = (%v, %v), want %s", v, err, orphanTip)
	}
	if _, stErr := os.Stat(tempAPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("tempAPath still present after roll-forward: %v", stErr)
	}

	// Case B (REQ-reference-files-history-transfer-grace): non-prefix rename temporary whose captured history is empty
	// (removeSafe == true) and neither recorded ref nor log protects staleTip -> first Expire adopts it
	// without removing; retry before grace keeps original adopted_at; Expire after grace unlinks it!
	staleTip := oid(t, object.SHA1, '9')
	tempB := fmt.Sprintf(
		"# git-go-transfer v1\nformat sha1\nmode rename\nprefix_conflict false\nsource refs/heads/old-gone\ndestination refs/heads/new-gone\ntip %s\nhad_source_log false\n---\n",
		staleTip,
	)
	tempBPath := filepath.Join(repoRoot, "logs", "refs", ".tmp-renamed-log-bbbb2222")
	if err := os.WriteFile(tempBPath, []byte(tempB), 0o644); err != nil {
		t.Fatal(err)
	}

	adopt1, err := s.Expire(ctx, reffiles.ExpireOptions{Name: branchA, CutoffSeconds: 0})
	if err != nil || len(adopt1.Cleanup.AdoptedTemporaries) != 1 || len(adopt1.Cleanup.RetainedTemporaries) != 1 {
		t.Fatalf("first Expire adoption = (%+v, %v)", adopt1.Cleanup, err)
	}
	clk.Advance(5 * time.Minute) // still < 10m grace
	adopt2, err := s.Expire(ctx, reffiles.ExpireOptions{Name: branchA, CutoffSeconds: 0})
	if err != nil || len(adopt2.Cleanup.AdoptedTemporaries) != 0 || len(adopt2.Cleanup.RetainedTemporaries) != 1 {
		t.Fatalf("second Expire before grace must not re-adopt: (%+v, %v)", adopt2.Cleanup, err)
	}
	clk.Advance(6 * time.Minute) // total 11m >= 10m grace -> reclaimed!
	reclaim, err := s.Expire(ctx, reffiles.ExpireOptions{Name: branchA, CutoffSeconds: 0})
	if err != nil || len(reclaim.Cleanup.RemovedTemporaries) != 1 {
		t.Fatalf("Expire after grace = (%+v, %v), want RemovedTemporaries=1", reclaim.Cleanup, err)
	}
}
