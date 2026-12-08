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

	"github.com/greatliontech/git-go/lib/filetree"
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

func TestCaseConflictingRenameCrashRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	c3 := oid(t, object.SHA1, '3')
	anchor := reference.MustNewName("refs/heads/anchor")

	type recHarness struct {
		name string
		open func(t *testing.T, clk *fixedClock) (*reffiles.Store, func(rel string, data []byte), func(rel string), func(rel string) bool)
	}
	harnesses := []recHarness{
		{
			name: "case_fold_tree",
			open: func(t *testing.T, clk *fixedClock) (*reffiles.Store, func(string, []byte), func(string), func(string) bool) {
				t.Helper()
				tr := newCaseFoldTree()
				if err := tr.PublishFile(ctx, "HEAD", []byte("ref: refs/heads/anchor\n"), filetree.WriteOptions{}); err != nil {
					t.Fatal(err)
				}
				s, err := reffiles.OpenTree(ctx, tr, object.SHA1, reffiles.Options{
					Now:                 clk.Now,
					TransferGracePeriod: 10 * time.Minute,
				})
				if err != nil {
					t.Fatalf("OpenTree: %v", err)
				}
				writeRaw := func(rel string, data []byte) {
					t.Helper()
					if err := tr.PublishFile(ctx, rel, data, filetree.WriteOptions{CreateParents: true}); err != nil {
						t.Fatal(err)
					}
				}
				mkdirRaw := func(rel string) {
					t.Helper()
					if err := tr.MkdirAll(ctx, rel); err != nil {
						t.Fatal(err)
					}
				}
				existsRaw := func(rel string) bool {
					_, err := tr.Lstat(ctx, rel)
					return err == nil
				}
				return s, writeRaw, mkdirRaw, existsRaw
			},
		},
		{
			name: "os_case_insensitive",
			open: func(t *testing.T, clk *fixedClock) (*reffiles.Store, func(string, []byte), func(string), func(string) bool) {
				t.Helper()
				root := t.TempDir()
				s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
					CaseSensitivity:     reffiles.CaseInsensitive,
					Now:                 clk.Now,
					TransferGracePeriod: 10 * time.Minute,
				})
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				writeRaw := func(rel string, data []byte) {
					t.Helper()
					full := filepath.Join(root, filepath.FromSlash(rel))
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, data, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				mkdirRaw := func(rel string) {
					t.Helper()
					if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				existsRaw := func(rel string) bool {
					_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
					return err == nil
				}
				return s, writeRaw, mkdirRaw, existsRaw
			},
		},
	}

	makeTemp := func(t *testing.T, src, dst reference.Name, tip object.ID, capturedBytes []byte) []byte {
		t.Helper()
		return []byte(fmt.Sprintf(
			"# git-go-transfer v1\nformat sha1\nmode rename\nprefix_conflict false\nsource %s\ndestination %s\ntip %s\nhad_source_log true\n---\n%s",
			src, dst, tip, string(capturedBytes),
		))
	}

	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()

			t.Run("crash_before_source_delete_preserves_source_log", func(t *testing.T) {
				t.Parallel()
				clk := &fixedClock{now: time.Unix(1_700_000_000, 0)}
				s, writeRaw, _, existsRaw := h.open(t, clk)
				src := reference.MustNewName("refs/heads/foo")
				dst := reference.MustNewName("refs/heads/Foo")

				if err := reflog.Apply(ctx, s,
					reflog.BatchUpdate{Name: anchor, New: reference.SetDirect(c1)},
					reflog.BatchUpdate{Name: src, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "keep me"})},
				); err != nil {
					t.Fatal(err)
				}
				capLine, err := reflog.FormatLogEntry(object.SHA1, dst, reflog.Entry{
					OldID:     reference.NullID(object.SHA1),
					NewID:     c2,
					Committer: testIdent(10),
					Message:   "keep me",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRaw("logs/refs/.tmp-renamed-log-1111aaaa", makeTemp(t, src, dst, c2, capLine))
				writeRaw("logs/refs/.tmp-renamed-log", capLine)

				exp, err := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				if err != nil {
					t.Fatalf("Expire(crash before delete): %v", err)
				}
				if len(exp.Cleanup.RemovedTemporaries) != 1 || len(exp.Cleanup.InstalledValues) != 0 {
					t.Fatalf("unexpected cleanup = %+v", exp.Cleanup)
				}
				if existsRaw("logs/refs/.tmp-renamed-log") || existsRaw("logs/refs/.tmp-renamed-log-1111aaaa") {
					t.Fatalf("expected transfer temporaries removed")
				}
				// Source ref and its reflog MUST remain intact (not deleted as an aliased orphan dest log!).
				hist, err := s.History(ctx, src)
				if err != nil || len(hist) != 1 || hist[0].Message != "keep me" {
					t.Fatalf("source history after Crash Point A = (%+v, %v), want [keep me]", hist, err)
				}
			})

			t.Run("crash_after_source_delete_rolls_forward_exact_case_and_prunes_preexisting_dirs", func(t *testing.T) {
				t.Parallel()
				clk := &fixedClock{now: time.Unix(1_700_000_000, 0)}
				s, writeRaw, mkdirRaw, existsRaw := h.open(t, clk)
				src := reference.MustNewName("refs/heads/dir/foo")
				dst := reference.MustNewName("refs/heads/DIR/Foo")

				if err := reference.Apply(ctx, s, reference.Update{Name: anchor, New: reference.SetDirect(c1)}); err != nil {
					t.Fatal(err)
				}
				// Pre-create old-cased empty source dirs (simulating crash right after
				// deleting src/srcLog before pruning) so roll-forward MUST prune them!
				mkdirRaw("refs/heads/dir")
				mkdirRaw("logs/refs/heads/dir")
				capLine, err := reflog.FormatLogEntry(object.SHA1, dst, reflog.Entry{
					OldID:     c1,
					NewID:     c2,
					Committer: testIdent(20),
					Message:   "roll forward entry",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRaw("logs/refs/.tmp-renamed-log-2222bbbb", makeTemp(t, src, dst, c2, capLine))
				writeRaw("logs/refs/.tmp-renamed-log", capLine)

				exp, err := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				if err != nil {
					t.Fatalf("Expire(roll forward): %v", err)
				}
				if !slices.Contains(exp.Cleanup.InstalledValues, dst) || !slices.Contains(exp.Cleanup.RestoredHistories, dst) || len(exp.Cleanup.RemovedTemporaries) != 1 {
					t.Fatalf("roll-forward cleanup = %+v, want dst installed & restored and temp removed", exp.Cleanup)
				}
				if existsRaw("logs/refs/.tmp-renamed-log") || existsRaw("logs/refs/.tmp-renamed-log-2222bbbb") {
					t.Fatalf("expected transfer temporaries removed after roll-forward")
				}
				var gotNames []string
				if err := s.Each(ctx, "refs/heads/", func(r reference.Ref) error {
					gotNames = append(gotNames, r.Name)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(gotNames, dst.String()) || slices.Contains(gotNames, src.String()) {
					t.Fatalf("Each after roll-forward = %v, want %s without %s", gotNames, dst, src)
				}
				if hNames, err := s.HistoryNames(ctx); err != nil || !slices.Contains(hNames, dst) || slices.Contains(hNames, src) {
					t.Fatalf("HistoryNames after roll-forward = (%v, %v), want %s without %s", hNames, err, dst, src)
				}
				hist, err := s.History(ctx, dst)
				if err != nil || len(hist) != 1 || hist[0].Message != "roll forward entry" {
					t.Fatalf("History(%s) = (%+v, %v), want [roll forward entry]", dst, hist, err)
				}

				// Case-folded prefix roll-forward: refs/heads/foldpre/child -> refs/heads/FoldPre
				// with preexisting empty refs/heads/foldpre/ and logs/refs/heads/foldpre/.
				preSrc := reference.MustNewName("refs/heads/foldpre/child")
				preDst := reference.MustNewName("refs/heads/FoldPre")
				mkdirRaw("refs/heads/foldpre")
				mkdirRaw("logs/refs/heads/foldpre")
				preCapLine, err := reflog.FormatLogEntry(object.SHA1, preDst, reflog.Entry{
					OldID:     c1,
					NewID:     c3,
					Committer: testIdent(22),
					Message:   "fold prefix roll forward",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRaw("logs/refs/.tmp-renamed-log-2222cccc", makeTemp(t, preSrc, preDst, c3, preCapLine))
				expPre, err := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				if err != nil {
					t.Fatalf("Expire(fold prefix roll forward): %v", err)
				}
				if !slices.Contains(expPre.Cleanup.InstalledValues, preDst) || !slices.Contains(expPre.Cleanup.RestoredHistories, preDst) {
					t.Fatalf("fold prefix cleanup = %+v, want %s installed & restored", expPre.Cleanup, preDst)
				}
				if hNames, err := s.HistoryNames(ctx); err != nil || !slices.Contains(hNames, preDst) {
					t.Fatalf("HistoryNames after fold prefix roll-forward = (%v, %v), want %s", hNames, err, preDst)
				}

				// Roll-forward when dst log copy was already installed (preserveExistingCopy == true).
				copySrc := reference.MustNewName("refs/heads/preservecopy")
				copyDst := reference.MustNewName("refs/heads/PreserveCopy")
				copyCapLine, err := reflog.FormatLogEntry(object.SHA1, copyDst, reflog.Entry{
					OldID:     c1,
					NewID:     c2,
					Committer: testIdent(24),
					Message:   "already copied log",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRaw("logs/refs/heads/PreserveCopy", copyCapLine)
				writeRaw("logs/refs/.tmp-renamed-log-2222dddd", makeTemp(t, copySrc, copyDst, c2, copyCapLine))
				expCopy, err := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				if err != nil {
					t.Fatalf("Expire(preserveExistingCopy roll-forward): %v", err)
				}
				if !slices.Contains(expCopy.Cleanup.InstalledValues, copyDst) || len(expCopy.Cleanup.RemovedTemporaries) != 1 {
					t.Fatalf("preserveExistingCopy cleanup = %+v", expCopy.Cleanup)
				}
				if hist, err := s.History(ctx, copyDst); err != nil || len(hist) != 1 || hist[0].Message != "already copied log" {
					t.Fatalf("History(%s) = (%+v, %v), want [already copied log]", copyDst, hist, err)
				}
			})

			t.Run("crash_with_recreated_dst_restores_missing_history_under_lock", func(t *testing.T) {
				t.Parallel()
				clk := &fixedClock{now: time.Unix(1_700_000_000, 0)}
				s, writeRaw, _, _ := h.open(t, clk)
				src := reference.MustNewName("refs/heads/recreate")
				dst := reference.MustNewName("refs/heads/Recreate")

				if err := reflog.Apply(ctx, s,
					reflog.BatchUpdate{Name: anchor, New: reference.SetDirect(c1)},
					reflog.BatchUpdate{Name: dst, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(30), Message: "manual recreate"})},
				); err != nil {
					t.Fatal(err)
				}
				capLine, err := reflog.FormatLogEntry(object.SHA1, dst, reflog.Entry{
					OldID:     c3,
					NewID:     c2,
					Committer: testIdent(15),
					Message:   "captured prior",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRaw("logs/refs/.tmp-renamed-log-3333cccc", makeTemp(t, src, dst, c2, capLine))

				exp, err := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				if err != nil {
					t.Fatalf("Expire(history restore): %v", err)
				}
				if !slices.Contains(exp.Cleanup.RestoredHistories, dst) || len(exp.Cleanup.RemovedTemporaries) != 1 {
					t.Fatalf("restore cleanup = %+v, want dst restored and temp removed", exp.Cleanup)
				}
				hist, err := s.History(ctx, dst)
				if err != nil || len(hist) != 2 || hist[0].Message != "manual recreate" || hist[1].Message != "captured prior" {
					t.Fatalf("History(%s) = (%+v, %v), want [manual recreate, captured prior]", dst, hist, err)
				}
			})

			t.Run("crash_after_dst_complete_reclaims_temp_without_aliasing_src", func(t *testing.T) {
				t.Parallel()
				clk := &fixedClock{now: time.Unix(1_700_000_000, 0)}
				s, writeRaw, _, existsRaw := h.open(t, clk)
				src := reference.MustNewName("refs/heads/done")
				dst := reference.MustNewName("refs/heads/Done")

				if err := reflog.Apply(ctx, s,
					reflog.BatchUpdate{Name: anchor, New: reference.SetDirect(c1)},
					reflog.BatchUpdate{Name: dst, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "already installed"})},
				); err != nil {
					t.Fatal(err)
				}
				capLine, err := reflog.FormatLogEntry(object.SHA1, dst, reflog.Entry{
					OldID:     reference.NullID(object.SHA1),
					NewID:     c2,
					Committer: testIdent(10),
					Message:   "already installed",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRaw("logs/refs/.tmp-renamed-log-4444dddd", makeTemp(t, src, dst, c2, capLine))

				exp, err := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				if err != nil {
					t.Fatalf("Expire(post-install reclaim): %v", err)
				}
				if len(exp.Cleanup.RemovedTemporaries) != 1 || len(exp.Cleanup.RestoredHistories) != 0 || len(exp.Cleanup.InstalledValues) != 0 {
					t.Fatalf("post-install cleanup = %+v, want only temp removed", exp.Cleanup)
				}
				if existsRaw("logs/refs/.tmp-renamed-log-4444dddd") {
					t.Fatalf("expected temp removed")
				}
				hist, err := s.History(ctx, dst)
				if err != nil || len(hist) != 1 || hist[0].Message != "already installed" {
					t.Fatalf("History(%s) = (%+v, %v), want [already installed]", dst, hist, err)
				}
			})

			t.Run("roll_forward_and_ensure_dst_lock_respect_live_dst_lock", func(t *testing.T) {
				t.Parallel()
				// Roll-forward must acquire dstLock before unlinking any leftover log at dstLogRel.
				clk := &fixedClock{now: time.Unix(1_700_000_000, 0)}
				s, writeRaw, _, existsRaw := h.open(t, clk)
				src := reference.MustNewName("refs/heads/lockrf/a")
				dst := reference.MustNewName("refs/heads/LOCKRF/b")
				if err := reference.Apply(ctx, s, reference.Update{Name: anchor, New: reference.SetDirect(c1)}); err != nil {
					t.Fatal(err)
				}
				capLine, err := reflog.FormatLogEntry(object.SHA1, dst, reflog.Entry{
					OldID:     c1,
					NewID:     c2,
					Committer: testIdent(20),
					Message:   "rf locked",
				})
				if err != nil {
					t.Fatal(err)
				}
				unrelatedLine, err := reflog.FormatLogEntry(object.SHA1, dst, reflog.Entry{
					OldID:     c3,
					NewID:     c1,
					Committer: testIdent(12),
					Message:   "unrelated leftover",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRaw("logs/refs/heads/LOCKRF/b", unrelatedLine)
				writeRaw("refs/heads/LOCKRF/b.lock", []byte("live writer lock"))
				writeRaw("logs/refs/.tmp-renamed-log-5555eeee", makeTemp(t, src, dst, c2, capLine))

				if _, err := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0}); !errors.Is(err, reference.ErrLockHeld) {
					t.Fatalf("Expire(roll-forward with held dst lock) = %v, want ErrLockHeld", err)
				}
				if !existsRaw("logs/refs/heads/LOCKRF/b") {
					t.Fatalf("roll-forward unlinked logs/refs/heads/LOCKRF/b before acquiring dstLock")
				}

				// Subcase B (on real case-folding FS): live dst.lock inside pre-existing
				// old-cased dir must report ErrLockHeld rather than ErrStorageFailure.
				if h.name == "case_fold_tree" {
					clk2 := &fixedClock{now: time.Unix(1_700_000_000, 0)}
					s2, writeRaw2, _, _ := h.open(t, clk2)
					if err := reference.Apply(ctx, s2, reference.Update{Name: anchor, New: reference.SetDirect(c1)}); err != nil {
						t.Fatal(err)
					}
					writeRaw2("refs/heads/lockrf/b.lock", []byte("live lock in old-cased dir"))
					writeRaw2("logs/refs/.tmp-renamed-log-5555ffff", makeTemp(t, src, dst, c2, capLine))
					if _, err := s2.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0}); !errors.Is(err, reference.ErrLockHeld) {
						t.Fatalf("Expire(roll-forward with live lock in old-cased dir) = %v, want ErrLockHeld", err)
					}
				}
			})

			t.Run("roll_forward_case_aliased_ancestor_and_obstructed_case_dir", func(t *testing.T) {
				t.Parallel()
				// Subcase A: roll-forward of Foo -> foo/bar when loose FOO was created in the
				// meantime must report CaseConflictError{Conflicting: FOO}, not NameConflictError.
				clkA := &fixedClock{now: time.Unix(1_700_000_000, 0)}
				sA, writeRawA, _, existsRawA := h.open(t, clkA)
				srcA := reference.MustNewName("refs/heads/Foo")
				dstA := reference.MustNewName("refs/heads/foo/bar")
				otherA := reference.MustNewName("refs/heads/FOO")
				if err := reference.Apply(ctx, sA,
					reference.Update{Name: anchor, New: reference.SetDirect(c1)},
					reference.Update{Name: otherA, New: reference.SetDirect(c3)},
				); err != nil {
					t.Fatal(err)
				}
				capA, err := reflog.FormatLogEntry(object.SHA1, dstA, reflog.Entry{
					OldID:     c1,
					NewID:     c2,
					Committer: testIdent(20),
					Message:   "foo/bar",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRawA("logs/refs/.tmp-renamed-log-7777aaaa", makeTemp(t, srcA, dstA, c2, capA))
				_, err = sA.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				var cc *reference.CaseConflictError
				if !errors.As(err, &cc) || cc.Conflicting != otherA {
					t.Fatalf("roll-forward with case-aliased ancestor FOO = %v, want CaseConflictError{Conflicting:%s}", err, otherA)
				}
				if !existsRawA("logs/refs/.tmp-renamed-log-7777aaaa") {
					t.Fatalf("expected temp retained after roll-forward case conflict")
				}

				// Subcase A2: roll-forward of dir/foo -> DIR/Foo when sibling ref dir/other
				// exists must report CaseConflictError{Conflicting: dir/other}, not ErrStorageFailure.
				clkA2 := &fixedClock{now: time.Unix(1_700_000_000, 0)}
				sA2, writeRawA2, _, existsRawA2 := h.open(t, clkA2)
				srcA2 := reference.MustNewName("refs/heads/dir/foo")
				dstA2 := reference.MustNewName("refs/heads/DIR/Foo")
				sibA2 := reference.MustNewName("refs/heads/dir/other")
				if err := reference.Apply(ctx, sA2,
					reference.Update{Name: anchor, New: reference.SetDirect(c1)},
					reference.Update{Name: sibA2, New: reference.SetDirect(c3)},
				); err != nil {
					t.Fatal(err)
				}
				capA2, err := reflog.FormatLogEntry(object.SHA1, dstA2, reflog.Entry{
					OldID:     c1,
					NewID:     c2,
					Committer: testIdent(20),
					Message:   "dir sibling conflict",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRawA2("logs/refs/.tmp-renamed-log-7777bbbb", makeTemp(t, srcA2, dstA2, c2, capA2))
				_, err = sA2.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				var cc2 *reference.CaseConflictError
				if !errors.As(err, &cc2) || cc2.Conflicting != sibA2 {
					t.Fatalf("roll-forward with sibling ref dir/other = %v, want CaseConflictError{Conflicting:%s}", err, sibA2)
				}
				if !existsRawA2("logs/refs/.tmp-renamed-log-7777bbbb") {
					t.Fatalf("expected temp retained after roll-forward sibling case conflict")
				}

				// Subcase B: roll-forward of dir/foo -> DIR/Foo obstructed by non-member
				// refs/heads/dir/.DS_Store or leftover log logs/refs/heads/dir/oldbranch
				// must fail ErrStorageFailure and retain temp rather than mis-casing.
				for _, tc := range []struct {
					name        string
					obstructRel string
					obstructRaw []byte
				}{
					{name: "loose_nonmember", obstructRel: "refs/heads/dir/.DS_Store", obstructRaw: []byte("junk")},
					{name: "leftover_log", obstructRel: "logs/refs/heads/dir/oldbranch", obstructRaw: []byte{}},
				} {
					t.Run(tc.name, func(t *testing.T) {
						clkB := &fixedClock{now: time.Unix(1_700_000_000, 0)}
						sB, writeRawB, _, existsRawB := h.open(t, clkB)
						srcB := reference.MustNewName("refs/heads/dir/foo")
						dstB := reference.MustNewName("refs/heads/DIR/Foo")
						if err := reference.Apply(ctx, sB, reference.Update{Name: anchor, New: reference.SetDirect(c1)}); err != nil {
							t.Fatal(err)
						}
						writeRawB(tc.obstructRel, tc.obstructRaw)
						capB, err := reflog.FormatLogEntry(object.SHA1, dstB, reflog.Entry{
							OldID:     c1,
							NewID:     c2,
							Committer: testIdent(20),
							Message:   "obstructed rf",
						})
						if err != nil {
							t.Fatal(err)
						}
						writeRawB("logs/refs/.tmp-renamed-log-8888bbbb", makeTemp(t, srcB, dstB, c2, capB))
						if _, err := sB.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0}); !errors.Is(err, reference.ErrStorageFailure) {
							t.Fatalf("roll-forward obstructed by %s = %v, want ErrStorageFailure", tc.obstructRel, err)
						}
						if !existsRawB("logs/refs/.tmp-renamed-log-8888bbbb") {
							t.Fatalf("expected temp retained when roll-forward dir-case obstructed by %s", tc.obstructRel)
						}
						if _, lErr := sB.Lookup(ctx, dstB); !errors.Is(lErr, reference.ErrNotExist) {
							t.Fatalf("expected %s not installed on obstructed roll-forward, Lookup err = %v", dstB, lErr)
						}
					})
				}

				// Subcase C: descendant-to-parent case-folded roll-forward (foldleaf/bar -> FoldLeaf)
				// clears a leftover descendant reflog and returns ErrLockHeld (not ErrStorageFailure)
				// when a descendant native lock obstructs leaf installation on a case-folding FS.
				clkC1 := &fixedClock{now: time.Unix(1_700_000_000, 0)}
				sC1, writeRawC1, _, _ := h.open(t, clkC1)
				srcC := reference.MustNewName("refs/heads/foldleaf/bar")
				dstC := reference.MustNewName("refs/heads/FoldLeaf")
				if err := reference.Apply(ctx, sC1, reference.Update{Name: anchor, New: reference.SetDirect(c1)}); err != nil {
					t.Fatal(err)
				}
				writeRawC1("logs/refs/heads/foldleaf/oldbranch", []byte{})
				capC, err := reflog.FormatLogEntry(object.SHA1, dstC, reflog.Entry{
					OldID:     c1,
					NewID:     c2,
					Committer: testIdent(20),
					Message:   "fold leaf rf",
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRawC1("logs/refs/.tmp-renamed-log-8888cccc", makeTemp(t, srcC, dstC, c2, capC))
				expC1, err := sC1.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
				if err != nil {
					t.Fatalf("roll-forward foldleaf/bar->FoldLeaf with leftover descendant log: %v", err)
				}
				if !slices.Contains(expC1.Cleanup.InstalledValues, dstC) {
					t.Fatalf("expected %s installed, cleanup = %+v", dstC, expC1.Cleanup)
				}

				if h.name == "case_fold_tree" {
					clkC2 := &fixedClock{now: time.Unix(1_700_000_000, 0)}
					sC2, writeRawC2, _, _ := h.open(t, clkC2)
					if err := reference.Apply(ctx, sC2, reference.Update{Name: anchor, New: reference.SetDirect(c1)}); err != nil {
						t.Fatal(err)
					}
					writeRawC2("refs/heads/foldleaf/other.lock", []byte("held descendant lock"))
					writeRawC2("logs/refs/.tmp-renamed-log-8888dddd", makeTemp(t, srcC, dstC, c2, capC))
					if _, err := sC2.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0}); !errors.Is(err, reference.ErrLockHeld) {
						t.Fatalf("roll-forward foldleaf/bar->FoldLeaf with descendant .lock = %v, want ErrLockHeld", err)
					}
				}
			})
		})
	}

	// On a case-sensitive OS with CaseInsensitive: true (or any FS where foo.lock
	// and Foo.lock are distinct files), ensureDstLock must NEVER treat another
	// writer's live Foo.lock as aliased to our held foo.lock!
	t.Run("os_case_insensitive_live_exact_dst_lock_not_bypassed", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		clk := &fixedClock{now: time.Unix(1_700_000_000, 0)}
		// Probe whether this host FS is case-sensitive before running this check.
		probeA := filepath.Join(root, ".probeA")
		if err := os.WriteFile(probeA, []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, probeErr := os.Stat(filepath.Join(root, ".probea"))
		_ = os.Remove(probeA)
		if probeErr == nil {
			t.Skip("host filesystem is genuinely case-insensitive; distinct foo.lock and Foo.lock cannot coexist")
		}

		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			CaseSensitivity:     reffiles.CaseInsensitive,
			Now:                 clk.Now,
			TransferGracePeriod: 10 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		src := reference.MustNewName("refs/heads/held")
		dst := reference.MustNewName("refs/heads/Held")
		if err := reflog.Apply(ctx, s,
			reflog.BatchUpdate{Name: anchor, New: reference.SetDirect(c1)},
			reflog.BatchUpdate{Name: src, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "src log"})},
		); err != nil {
			t.Fatal(err)
		}
		capLine, err := reflog.FormatLogEntry(object.SHA1, dst, reflog.Entry{
			OldID:     reference.NullID(object.SHA1),
			NewID:     c2,
			Committer: testIdent(10),
			Message:   "src log",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Place an exact-case orphan dst log AND a live exact-case Held.lock held by another writer.
		orphanLog := filepath.Join(root, "logs", "refs", "heads", "Held")
		if err := os.WriteFile(orphanLog, capLine, 0o644); err != nil {
			t.Fatal(err)
		}
		dstLockFile := filepath.Join(root, "refs", "heads", "Held.lock")
		if err := os.WriteFile(dstLockFile, []byte("other writer"), 0o644); err != nil {
			t.Fatal(err)
		}
		tempFile := filepath.Join(root, "logs", "refs", ".tmp-renamed-log-6666ffff")
		if err := os.WriteFile(tempFile, makeTemp(t, src, dst, c2, capLine), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0}); !errors.Is(err, reference.ErrLockHeld) {
			t.Fatalf("Expire with live exact-case Held.lock = %v, want ErrLockHeld", err)
		}
		if _, stErr := os.Stat(orphanLog); stErr != nil {
			t.Fatalf("recovery unlinked logs/refs/heads/Held while Held.lock was held: %v", stErr)
		}
	})
}
