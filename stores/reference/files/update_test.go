package reffiles_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestFilesStoreRestoreCoordinationAndLockDiscovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("lock discovery packed transition contention aborts cleanly", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		c1 := oid(t, object.SHA1, '1')
		delRef := reference.MustNewName("refs/heads/del")
		if err := reference.Apply(ctx, s, reference.Update{
			Name: delRef,
			New:  reference.SetDirect(c1),
		}); err != nil {
			t.Fatal(err)
		}

		// Hold both refs/heads/del.lock and packed-refs.lock externally: while Update
		// waits for refs/heads/del.lock after its unlocked snapshot saw no packed-refs,
		// write packed-refs containing refs/heads/del and release refs/heads/del.lock
		// while keeping packed-refs.lock held so re-discovery must acquire packed-refs.lock
		// and fail with ErrLockHeld + PhaseAborted without unlinking the loose ref!
		delLockPath := filepath.Join(root, "refs", "heads", "del.lock")
		packedLockPath := filepath.Join(root, "packed-refs.lock")
		if err := os.WriteFile(delLockPath, []byte("ext"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(packedLockPath, []byte("ext"), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(packedLockPath)

		done := make(chan struct{})
		defer func() { <-done }()
		go func() {
			defer close(done)
			time.Sleep(10 * time.Millisecond)
			packedBytes, fErr := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{
				Name: delRef,
				ID:   c1,
			}}, true, true)
			if fErr == nil {
				_ = os.WriteFile(filepath.Join(root, "packed-refs"), packedBytes, 0o644)
			}
			_ = os.Remove(delLockPath)
		}()

		var phases []reference.TransactionPhase
		waitBound := 200 * time.Millisecond
		_, uErr := s.Update(ctx, reference.Batch{
			LockTimeout: opt.Of(waitBound),
			Updates:     []reference.Update{{Name: delRef, Old: reference.ExpectID(c1), New: reference.Delete()}},
			Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
				phases = append(phases, ev.Phase)
				return nil
			}),
		})
		if !errors.Is(uErr, reference.ErrLockHeld) {
			t.Fatalf("Update under packed-refs contention err = %v, want ErrLockHeld", uErr)
		}
		if !slices.Equal(phases, []reference.TransactionPhase{reference.PhasePreparing, reference.PhaseAborted}) {
			t.Fatalf("phases = %v, want [preparing aborted]", phases)
		}
		if v, lErr := s.Lookup(ctx, delRef); lErr != nil || v.TargetID() != c1 {
			t.Fatalf("delRef after aborted delete = (%v, %v), want %s intact", v, lErr, c1)
		}
	})

	t.Run("symlink symref and active branch delete restore on reflog obstruction", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		opts := reffiles.DefaultOptions()
		opts.SymlinkTargetMatcher = testIsSymlinkRefTarget
		s, err := reffiles.Open(ctx, root, object.SHA1, opts)
		if err != nil {
			t.Fatal(err)
		}
		c1 := oid(t, object.SHA1, 'a')
		c2 := oid(t, object.SHA1, 'b')
		head := reference.MustNewName("HEAD")
		mainRef := reference.MustNewName("refs/heads/main")
		nextRef := reference.MustNewName("refs/heads/next")

		// Seed refs/heads/main in packed-refs (c1) AND loose (c2) with reflog, and HEAD as a symlink!
		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: mainRef,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "init"}),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PackRefs(ctx, reffiles.PackOptions{Prune: true}); err != nil {
			t.Fatal(err)
		}
		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: mainRef,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(20), Message: "advance"}),
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("refs/heads/main", filepath.Join(root, "HEAD")); err != nil {
			t.Fatal(err)
		}

		// Obstruct logs/HEAD with a non-member file inside a directory so installing HEAD's log fails.
		obstructDir := filepath.Join(root, "logs", "HEAD")
		if err := os.MkdirAll(obstructDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(obstructDir, ".keep"), []byte("block"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Updating symlink HEAD with a required reflog fails and restores a valid symbolic ref.
		_, symErr := s.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name:    head,
				NoDeref: true,
				Old:     reference.ExpectTarget(mainRef),
				New:     reference.SetSymbolic(nextRef),
				Log:     opt.Of(reflog.Input{Committer: testIdent(30), Message: "switch"}),
			}},
		})
		if !errors.Is(symErr, reference.ErrStorageFailure) {
			t.Fatalf("Update(HEAD) with obstructed log err = %v, want ErrStorageFailure", symErr)
		}
		hVal, hErr := s.Lookup(ctx, head)
		if hErr != nil || !hVal.IsSymbolic() || hVal.Target() != mainRef {
			t.Fatalf("restored HEAD after reflog failure = (%v, %v), want Symbolic(%s)", hVal, hErr, mainRef)
		}

		// 2. Deleting active branch refs/heads/main with TrackedSymref=HEAD and a required reflog fails when secondary
		// logs/HEAD is obstructed, restoring packed-refs (c1), loose refs/heads/main (c2), and logs/refs/heads/main!
		_, delErr := s.UpdateWithLog(ctx, reflog.Batch{
			TrackedSymref: opt.Of(head),
			Updates: []reflog.BatchUpdate{{
				Name: mainRef,
				Old:  reference.ExpectID(c2),
				New:  reference.Delete(),
				Log:  opt.Of(reflog.Input{Committer: testIdent(40), Message: "delete active"}),
			}},
		})
		if !errors.Is(delErr, reference.ErrStorageFailure) {
			t.Fatalf("Delete(active branch) with obstructed HEAD log err = %v, want ErrStorageFailure", delErr)
		}
		mVal, mErr := s.Lookup(ctx, mainRef)
		if mErr != nil || mVal.TargetID() != c2 {
			t.Fatalf("restored mainRef = (%v, %v), want %s", mVal, mErr, c2)
		}
		mHist, mhErr := s.History(ctx, mainRef)
		if mhErr != nil || len(mHist) != 2 || mHist[0].NewID != c2 {
			t.Fatalf("restored mainRef history = (%+v, %v), want 2 entries", mHist, mhErr)
		}
		rawPacked, rpErr := os.ReadFile(filepath.Join(root, "packed-refs"))
		if rpErr != nil || !strings.Contains(string(rawPacked), c1.String()) {
			t.Fatalf("restored packed-refs = (%q, %v), want %s retained", string(rawPacked), rpErr, c1)
		}
	})

	t.Run("aborted and recovered prefix transfer cleans native .tmp-renamed-log", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatal(err)
		}
		c1 := oid(t, object.SHA1, '3')
		logOnlyID := oid(t, object.SHA1, '4')
		src := reference.MustNewName("refs/heads/pref")
		dst := reference.MustNewName("refs/heads/pref/sub")

		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: src,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "seed"}),
		}); err != nil {
			t.Fatal(err)
		}

		// Obstruct destination log path with a non-member file so Phase 5 aborts after writing temporaries.
		obstructPath := filepath.Join(root, "logs", "refs", "heads", "pref", "sub")
		// Wait until src's log file exists first; src's log is a regular file at logs/refs/heads/pref!
		// Instead of obstructing under pref/, obstruct via a released CoordinationHold right before Phase 4/5!
		owner := reference.NewStoreID()
		sCoord, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{CoordinationOwner: owner})
		if err != nil {
			t.Fatal(err)
		}
		hold := &stepCoordHold{owner: owner}
		hold.allowLeft.Store(2) // passes upfront + post-cleanup, fails at deleteSourcePhase!
		holdCtx := reference.WithCoordinationHold(ctx, hold)

		_, trErr := sCoord.Transfer(holdCtx, reffiles.TransferOptions{
			TransferRequest: reflog.TransferRequest{
				Source:         src,
				Destination:    dst,
				OldSource:      reference.ExpectID(c1),
				OldDestination: reference.ExpectNoRef(),
				Committer:      testIdent(20),
			},
		})
		if !errors.Is(trErr, reference.ErrLockHeld) {
			t.Fatalf("aborted Transfer err = %v, want ErrLockHeld", trErr)
		}
		if _, stErr := os.Lstat(filepath.Join(root, "logs", "refs", ".tmp-renamed-log")); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf(".tmp-renamed-log leaked after aborted Transfer: %v", stErr)
		}
		_ = obstructPath

		// Also verify cleanup unlinks matching .tmp-renamed-log left by a simulated hard crash.
		crashTip := oid(t, object.SHA1, '5')
		crashSrc := reference.MustNewName("refs/heads/crashed")
		crashDst := reference.MustNewName("refs/heads/crashed/sub")
		line, err := reflog.FormatLogEntry(object.SHA1, crashDst, reflog.Entry{
			OldID:     logOnlyID,
			NewID:     crashTip,
			Committer: testIdent(25),
			Message:   "crash log",
		})
		if err != nil {
			t.Fatal(err)
		}
		envBody := fmt.Sprintf(
			"# git-go-transfer v1\nformat sha1\nmode rename\nprefix_conflict true\nsource %s\ndestination %s\ntip %s\nhad_source_log true\n---\n%s",
			crashSrc, crashDst, crashTip, string(line),
		)
		if err := os.WriteFile(filepath.Join(root, "logs", "refs", ".tmp-renamed-log-deadbeef"), []byte(envBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "logs", "refs", ".tmp-renamed-log"), line, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, expErr := s.Expire(ctx, reffiles.ExpireOptions{Name: src, CutoffSeconds: 0}); expErr != nil {
			t.Fatalf("Expire cleanup: %v", expErr)
		}
		if _, stErr := os.Lstat(filepath.Join(root, "logs", "refs", ".tmp-renamed-log")); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf(".tmp-renamed-log still present after recovery cleanup: %v", stErr)
		}
	})

	t.Run("DeleteHistory checks CoordinationHold before mutating storage", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		owner := reference.NewStoreID()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{CoordinationOwner: owner})
		if err != nil {
			t.Fatal(err)
		}
		c1 := oid(t, object.SHA1, '6')
		c2 := oid(t, object.SHA1, '7')
		branch := reference.MustNewName("refs/heads/coord")
		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: branch,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "first"}),
		}); err != nil {
			t.Fatal(err)
		}
		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: branch,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(20), Message: "second"}),
		}); err != nil {
			t.Fatal(err)
		}
		origHist, err := s.History(ctx, branch)
		if err != nil || len(origHist) != 2 {
			t.Fatalf("History = (%+v, %v)", origHist, err)
		}

		// 1. RemoveAll: passes upfront (1) + post-lock (2), fails pre-unlink check (3).
		h1 := &stepCoordHold{owner: owner}
		h1.allowLeft.Store(2)
		if _, dErr := s.DeleteHistory(reference.WithCoordinationHold(ctx, h1), reflog.DeleteRequest{
			Name:      branch,
			RemoveAll: true,
		}); !errors.Is(dErr, reference.ErrLockHeld) {
			t.Fatalf("RemoveAll with expiring hold err = %v, want ErrLockHeld", dErr)
		}
		if got := h1.calls.Load(); got != 3 {
			t.Fatalf("RemoveAll CheckCoordinationHold calls = %d, want 3", got)
		}
		if has, _ := s.HasHistory(ctx, branch); !has {
			t.Fatalf("RemoveAll unlinked log despite expired CoordinationHold")
		}

		// 2. UpdateTip: passes upfront (1) + post-lock (2), fails pre-mutation check (3).
		h2 := &stepCoordHold{owner: owner}
		h2.allowLeft.Store(2)
		if _, dErr := s.DeleteHistory(reference.WithCoordinationHold(ctx, h2), reflog.DeleteRequest{
			Name:            branch,
			Ordinals:        []int{0},
			ExpectedHistory: reflog.ExpectEntries(origHist),
			Rewrite:         true,
			UpdateTip:       true,
		}); !errors.Is(dErr, reference.ErrLockHeld) {
			t.Fatalf("UpdateTip with expiring hold err = %v, want ErrLockHeld", dErr)
		}
		if got := h2.calls.Load(); got != 3 {
			t.Fatalf("UpdateTip CheckCoordinationHold calls = %d, want 3", got)
		}
		if v, lErr := s.Lookup(ctx, branch); lErr != nil || v.TargetID() != c2 {
			t.Fatalf("branch mutated despite expired CoordinationHold: (%v, %v)", v, lErr)
		}
		if curHist, _ := s.History(ctx, branch); len(curHist) != 2 {
			t.Fatalf("history mutated despite expired CoordinationHold: %+v", curHist)
		}
	})

	t.Run("packed and loose delete preserves reflog and packed-refs when loose unlink fails", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("POSIX directory write permissions are not enforced on Windows or when running as root")
		}
		t.Parallel()
		root := t.TempDir()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		c1 := oid(t, object.SHA1, '8')
		c2 := oid(t, object.SHA1, '9')
		branch := reference.MustNewName("refs/heads/both")
		packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
			{Name: branch, ID: c1},
		}, true, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), packedBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: branch,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "loose1"}),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendHistory(ctx, reflog.AppendRequest{
			Name:      branch,
			OldID:     c2,
			NewID:     c2,
			Committer: testIdent(200),
			Message:   "loose2",
		}); err != nil {
			t.Fatal(err)
		}

		headsDir := filepath.Join(root, "refs", "heads")
		t.Cleanup(func() { _ = os.Chmod(headsDir, 0o755) })
		_, delErr := s.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: branch, Old: reference.ExpectID(c2), New: reference.Delete()},
			},
			Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
				if ev.Phase == reference.PhasePrepared {
					return os.Chmod(headsDir, 0o555)
				}
				return nil
			}),
		})
		_ = os.Chmod(headsDir, 0o755)
		if !errors.Is(delErr, reference.ErrStorageFailure) || errors.Is(delErr, reference.ErrOutcomeUnknown) {
			t.Fatalf("delete with read-only refs/heads err = %v, want ErrStorageFailure (not ErrOutcomeUnknown)", delErr)
		}
		if got, lErr := s.Lookup(ctx, branch); lErr != nil || got.TargetID() != c2 {
			t.Fatalf("Lookup(%s) = (%v, %v), want %s", branch, got, lErr, c2)
		}
		afterPack, err := os.ReadFile(filepath.Join(root, "packed-refs"))
		if err != nil || !bytes.Equal(afterPack, packedBytes) {
			t.Fatalf("packed-refs not restored after loose unlink failure: err=%v got=%q want=%q", err, afterPack, packedBytes)
		}
		hist, hErr := s.History(ctx, branch)
		if hErr != nil || len(hist) != 2 || hist[0].Message != "loose2" || hist[1].Message != "loose1" {
			t.Fatalf("reflog corrupted or truncated on loose unlink failure: (%+v, %v)", hist, hErr)
		}
	})

	t.Run("BindPeerPair BindValidator and WithExcludeNames preserve symmetric peer link", func(t *testing.T) {
		t.Parallel()
		commonDir := t.TempDir()
		wtDir := t.TempDir()
		sharedRaw, err := reffiles.Open(ctx, commonDir, object.SHA1, reffiles.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		privRaw, err := reffiles.Open(ctx, wtDir, object.SHA1, reffiles.Options{
			EnablePackedRefs: false,
			ExcludeNames:     func(n reference.Name) bool { return !isWorktreePrivateName(n) },
		})
		if err != nil {
			t.Fatal(err)
		}
		privPaired, sharedPaired := reffiles.BindPeerPair(privRaw, sharedRaw)
		sharedFiltered := sharedPaired.WithExcludeNames(isWorktreePrivateName)
		sharedValidated := sharedFiltered.BindValidator(testDefaultValidator{})

		c1 := oid(t, object.SHA1, 'a')
		c2 := oid(t, object.SHA1, 'b')
		privOther := reference.MustNewName("refs/worktree/other")
		mainBranch := reference.MustNewName("refs/heads/main")
		crashSrc := reference.MustNewName("refs/worktree/sub")
		crashDst := reference.MustNewName("refs/worktree")

		if err := reference.Apply(ctx, privPaired, reference.Update{
			Name: privOther,
			New:  reference.SetDirect(c2),
		}); err != nil {
			t.Fatal(err)
		}
		if err := reference.Apply(ctx, sharedValidated, reference.Update{
			Name: mainBranch,
			New:  reference.SetDirect(c1),
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wtDir, "logs", "refs"), 0o755); err != nil {
			t.Fatal(err)
		}
		line, err := reflog.FormatLogEntry(object.SHA1, crashDst, reflog.Entry{
			OldID:     reference.NullID(object.SHA1),
			NewID:     c1,
			Committer: testIdent(300),
			Message:   "roll",
		})
		if err != nil {
			t.Fatal(err)
		}
		envBody := fmt.Sprintf(
			"# git-go-transfer v1\nformat sha1\nmode rename\nprefix_conflict true\nsource %s\ndestination %s\ntip %s\nhad_source_log true\n---\n%s",
			crashSrc, crashDst, c1, string(line),
		)
		tempPath := filepath.Join(wtDir, "logs", "refs", ".tmp-renamed-log-direct")
		if err := os.WriteFile(tempPath, []byte(envBody), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Peer descendant conflict blocks roll-forward.
		if _, expErr := sharedValidated.Expire(ctx, reffiles.ExpireOptions{
			Name:          mainBranch,
			CutoffSeconds: 0,
		}); !errors.Is(expErr, reference.ErrNameConflict) {
			t.Fatalf("sharedValidated.Expire err = %v, want ErrNameConflict from peer descendant", expErr)
		}

		// 2. Remove peer descendant; exercise WithExcludeNames directly (sharedFiltered)
		// to verify its peer.peer routes destination roll-forward into commonDir.
		if err := reference.Apply(ctx, privPaired, reference.Update{
			Name: privOther,
			Old:  reference.ExpectID(c2),
			New:  reference.Delete(),
		}); err != nil {
			t.Fatal(err)
		}
		if _, expErr := sharedFiltered.Expire(ctx, reffiles.ExpireOptions{
			Name:          mainBranch,
			CutoffSeconds: 0,
		}); expErr != nil {
			t.Fatalf("sharedFiltered.Expire roll-forward: %v", expErr)
		}
		if got, lErr := sharedFiltered.Lookup(ctx, crashDst); lErr != nil || got.TargetID() != c1 {
			t.Fatalf("sharedFiltered.Lookup(%s) = (%v, %v), want %s in commonDir", crashDst, got, lErr, c1)
		}

		// 3. Exercise BindValidator directly (sharedValidated) on a second private->shared roll-forward.
		if err := reference.Apply(ctx, sharedValidated, reference.Update{
			Name: crashDst,
			Old:  reference.ExpectID(c1),
			New:  reference.Delete(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tempPath, []byte(envBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, expErr := sharedValidated.Expire(ctx, reffiles.ExpireOptions{
			Name:          mainBranch,
			CutoffSeconds: 0,
		}); expErr != nil {
			t.Fatalf("sharedValidated.Expire roll-forward: %v", expErr)
		}
		if got, lErr := sharedValidated.Lookup(ctx, crashDst); lErr != nil || got.TargetID() != c1 {
			t.Fatalf("sharedValidated.Lookup(%s) = (%v, %v), want %s in commonDir", crashDst, got, lErr, c1)
		}
	})

	t.Run("raw unpaired cross-brick Transfer records roots and checks conflicts during cleanup", func(t *testing.T) {
		t.Parallel()
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		owner := reference.NewStoreID()
		srcBrick, err := reffiles.Open(ctx, srcDir, object.SHA1, reffiles.Options{CoordinationOwner: owner})
		if err != nil {
			t.Fatal(err)
		}
		dstBrick, err := reffiles.Open(ctx, dstDir, object.SHA1, reffiles.Options{CoordinationOwner: owner})
		if err != nil {
			t.Fatal(err)
		}
		c1 := oid(t, object.SHA1, 'c')
		c2 := oid(t, object.SHA1, 'd')
		srcName := reference.MustNewName("refs/heads/a/sub")
		dstName := reference.MustNewName("refs/heads/a")
		otherName := reference.MustNewName("refs/heads/a/other")
		anchor := reference.MustNewName("refs/heads/anchor")

		if err := reflog.Apply(ctx, srcBrick, reflog.BatchUpdate{
			Name: srcName,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "raw-src"}),
		}); err != nil {
			t.Fatal(err)
		}
		if err := reflog.Apply(ctx, dstBrick, reflog.BatchUpdate{
			Name: anchor,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(11), Message: "anchor"}),
		}); err != nil {
			t.Fatal(err)
		}

		// Abort cross-brick prefix rename after deleteSourcePhase (call 4 fails at installDestinationHistoryPhase).
		hold := &stepCoordHold{owner: owner}
		hold.allowLeft.Store(3)
		if _, trErr := srcBrick.Transfer(reference.WithCoordinationHold(ctx, hold), reffiles.TransferOptions{
			TransferRequest: reflog.TransferRequest{
				Source:         srcName,
				Destination:    dstName,
				OldSource:      reference.ExpectID(c1),
				OldDestination: reference.ExpectNoRef(),
				Committer:      testIdent(12),
			},
			DestStore: dstBrick,
		}); !errors.Is(trErr, reference.ErrLockHeld) {
			t.Fatalf("aborted cross-brick Transfer err = %v, want ErrLockHeld", trErr)
		}

		// dstBrick alone does not hold srcBrick: Expire must retain the temporary without rolling forward!
		expAlone, expErr := dstBrick.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
		if expErr != nil || len(expAlone.Cleanup.RetainedTemporaries) != 1 {
			t.Fatalf("dstBrick.Expire alone = (%+v, %v), want 1 retained temp", expAlone.Cleanup, expErr)
		}

		// Create a conflicting descendant in srcBrick; subsequent cross-brick Transfer cleanup must detect
		// the conflict across unpaired bricks via recorded source_root/destination_root!
		if err := reference.Apply(ctx, srcBrick, reference.Update{
			Name: otherName,
			New:  reference.SetDirect(c2),
		}); err != nil {
			t.Fatal(err)
		}
		if _, trErr := srcBrick.Transfer(ctx, reffiles.TransferOptions{
			TransferRequest: reflog.TransferRequest{
				Source:      otherName,
				Destination: reference.MustNewName("refs/heads/moved"),
				Committer:   testIdent(13),
			},
			DestStore: dstBrick,
		}); !errors.Is(trErr, reference.ErrNameConflict) {
			t.Fatalf("cross-brick cleanup with descendant in srcBrick err = %v, want ErrNameConflict", trErr)
		}
	})

	t.Run("same-brick reverse prefix transfer crash rolls forward cleanly without self-lock obstruction", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		owner := reference.NewStoreID()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{CoordinationOwner: owner})
		if err != nil {
			t.Fatal(err)
		}
		c1 := oid(t, object.SHA1, 'e')
		src := reference.MustNewName("refs/heads/rev/sub")
		dst := reference.MustNewName("refs/heads/rev")
		anchor := reference.MustNewName("refs/heads/anchor")

		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: src,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "rev-seed"}),
		}); err != nil {
			t.Fatal(err)
		}
		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: anchor,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(11), Message: "anchor"}),
		}); err != nil {
			t.Fatal(err)
		}

		// Abort reverse rename (refs/heads/rev/sub -> refs/heads/rev) right after deleteSourcePhase!
		hold := &stepCoordHold{owner: owner}
		hold.allowLeft.Store(3) // upfront (1), post-cleanup (2), deleteSourcePhase (3), installDestinationHistoryPhase (4 -> fails!)
		if _, trErr := s.Transfer(reference.WithCoordinationHold(ctx, hold), reffiles.TransferOptions{
			TransferRequest: reflog.TransferRequest{
				Source:         src,
				Destination:    dst,
				OldSource:      reference.ExpectID(c1),
				OldDestination: reference.ExpectNoRef(),
				Committer:      testIdent(12),
			},
		}); !errors.Is(trErr, reference.ErrLockHeld) {
			t.Fatalf("aborted reverse prefix transfer err = %v, want ErrLockHeld", trErr)
		}

		// Expire rolls forward refs/heads/rev + captured history without deadlocking on refs/heads/rev/sub.lock!
		expRes, expErr := s.Expire(ctx, reffiles.ExpireOptions{Name: anchor, CutoffSeconds: 0})
		if expErr != nil {
			t.Fatalf("Expire reverse roll-forward err = %v", expErr)
		}
		if !slices.Contains(expRes.Cleanup.InstalledValues, dst) || !slices.Contains(expRes.Cleanup.RestoredHistories, dst) {
			t.Fatalf("Cleanup = %+v, want %s installed and restored", expRes.Cleanup, dst)
		}
		if got, lErr := s.Lookup(ctx, dst); lErr != nil || got.TargetID() != c1 {
			t.Fatalf("Lookup(%s) = (%v, %v), want %s", dst, got, lErr, c1)
		}
		if hist, hErr := s.History(ctx, dst); hErr != nil || len(hist) != 1 || hist[0].Message != "rev-seed" {
			t.Fatalf("History(%s) = (%+v, %v), want [rev-seed]", dst, hist, hErr)
		}
	})

	t.Run("packed-refs IgnorePath entries do not cause false creation conflicts on uncached or cached reads", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		c1 := oid(t, object.SHA1, 'a')
		c2 := oid(t, object.SHA1, 'b')
		packedBody := fmt.Sprintf("# pack-refs with: peeled fully-peeled sorted \n%s meta/sub\n%s refs/heads/keep\n", c1, c1)
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), []byte(packedBody), 0o644); err != nil {
			t.Fatal(err)
		}

		opts := reffiles.DefaultOptions()
		opts.IgnorePath = func(relPath string, _ bool) bool {
			return relPath == "meta/sub"
		}
		s, err := reffiles.Open(ctx, root, object.SHA1, opts)
		if err != nil {
			t.Fatal(err)
		}

		// Cached read (populated by Open) +WithExcludeNames view: creating parent "meta"
		// alongside another ref update must not conflict with ignored packed "meta/sub".
		filtered := s.WithExcludeNames(func(n reference.Name) bool {
			return n.String() == "refs/heads/excluded"
		})
		if err := reference.Apply(ctx, filtered,
			reference.Update{
				Name: reference.MustNewName("meta"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(c2),
			},
			reference.Update{
				Name: reference.MustNewName("refs/heads/other"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(c2),
			},
		); err != nil {
			t.Fatalf("Apply(meta) on cached + ExcludeNames view err = %v", err)
		}

		// Delete "meta" and touch packed-refs to exercise the uncached loadPackedRefsUncached path.
		if err := reference.Apply(ctx, s, reference.Update{
			Name: reference.MustNewName("meta"),
			Old:  reference.ExpectID(c2),
			New:  reference.Delete(),
		}); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(filepath.Join(root, "packed-refs"), future, future); err != nil {
			t.Fatal(err)
		}
		if err := reference.Apply(ctx, s,
			reference.Update{
				Name: reference.MustNewName("meta"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(c2),
			},
		); err != nil {
			t.Fatalf("Apply(meta) on uncached packed-refs read err = %v", err)
		}
		if got, lErr := s.Lookup(ctx, reference.MustNewName("meta")); lErr != nil || got.TargetID() != c2 {
			t.Fatalf("Lookup(meta) = (%v, %v), want %s", got, lErr, c2)
		}
	})
}

func TestCompanionPIDAccompaniesLooseAndPackedLocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()

	opts := reffiles.DefaultOptions()
	opts.CompanionPID = 5432
	s, err := reffiles.Open(ctx, root, object.SHA1, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	branch := reference.MustNewName("refs/heads/main")
	loosePIDPath := filepath.Join(root, "refs", "heads", "main~pid.lock")

	// 1. Commit batch creates refs/heads/main~pid.lock while held and cleans it up on commit.
	var sawCommitPID string
	_, err = s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: branch,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
		}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				raw, rErr := os.ReadFile(loosePIDPath)
				if rErr == nil {
					sawCommitPID = string(raw)
				}
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Update commit: %v", err)
	}
	if sawCommitPID != "pid 5432\n" {
		t.Fatalf("refs/heads/main~pid.lock during PhasePrepared = %q, want %q", sawCommitPID, "pid 5432\n")
	}
	if _, stErr := os.Lstat(loosePIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("refs/heads/main~pid.lock survived commit: %v", stErr)
	}

	// 2. Aborted batch creates refs/heads/main~pid.lock while held and cleans it up on rollback.
	abortBoom := errors.New("abort prepared")
	var sawRollbackPID string
	_, err = s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: branch,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
		}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				raw, rErr := os.ReadFile(loosePIDPath)
				if rErr == nil {
					sawRollbackPID = string(raw)
				}
				return abortBoom
			}
			return nil
		}),
	})
	if !errors.Is(err, abortBoom) {
		t.Fatalf("Update abort err = %v, want abortBoom", err)
	}
	if sawRollbackPID != "pid 5432\n" {
		t.Fatalf("refs/heads/main~pid.lock before rollback = %q, want %q", sawRollbackPID, "pid 5432\n")
	}
	if _, stErr := os.Lstat(loosePIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("refs/heads/main~pid.lock survived rollback: %v", stErr)
	}

	// 3. PackRefs + packed deletion exercises packed-refs~pid.lock and cleans it up.
	if _, err := s.PackRefs(ctx, reffiles.PackOptions{Prune: true}); err != nil {
		t.Fatalf("PackRefs: %v", err)
	}
	packedPIDPath := filepath.Join(root, "packed-refs~pid.lock")
	if _, stErr := os.Lstat(packedPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("packed-refs~pid.lock survived PackRefs: %v", stErr)
	}
	var sawPackedPID string
	_, err = s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: branch,
			Old:  reference.ExpectID(c1),
			New:  reference.Delete(),
		}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				raw, rErr := os.ReadFile(packedPIDPath)
				if rErr == nil {
					sawPackedPID = string(raw)
				}
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Update delete packed: %v", err)
	}
	if sawPackedPID != "pid 5432\n" {
		t.Fatalf("packed-refs~pid.lock during PhasePrepared = %q, want %q", sawPackedPID, "pid 5432\n")
	}
	if _, stErr := os.Lstat(packedPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("packed-refs~pid.lock survived packed delete: %v", stErr)
	}
}
