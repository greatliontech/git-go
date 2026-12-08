package reffiles_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestFilesOptInSymrefAndCustomSymrefTransfer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')

	// 1. Layout-reserved TrackedSymref / RetargetSymref rejected ahead of cancellation on Open.
	reservedLogs := reference.MustNewName("logs/bad")
	if _, err := reffiles.Open(cancelledCtx, t.TempDir(), object.SHA1, reffiles.Options{TrackedSymref: reservedLogs}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Open(reserved TrackedSymref) = %v, want ErrInvalidName", err)
	}
	if _, err := reffiles.Open(cancelledCtx, t.TempDir(), object.SHA1, reffiles.Options{RetargetSymref: reservedLogs}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Open(reserved RetargetSymref) = %v, want ErrInvalidName", err)
	}

	// 2. Zero-option reffiles.Open never creates logs/HEAD or retargets HEAD, and records verbatim empty Message.
	zeroDir := t.TempDir()
	zeroStore, err := reffiles.Open(ctx, zeroDir, object.SHA1, reffiles.Options{})
	if err != nil {
		t.Fatal(err)
	}
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	trunk := reference.MustNewName("refs/heads/trunk")
	if err := reflog.Apply(ctx, zeroStore,
		reflog.BatchUpdate{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
		reflog.BatchUpdate{Name: main, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "init"})},
	); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Apply(ctx, zeroStore, reflog.BatchUpdate{
		Name: main,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
		Log:  opt.Of(reflog.Input{Committer: testIdent(20), Message: "advance"}),
	}); err != nil {
		t.Fatal(err)
	}
	if has, err := zeroStore.HasHistory(ctx, head); err != nil || has {
		t.Fatalf("zero-option Update created logs/HEAD: has=%v err=%v", has, err)
	}
	if _, err := zeroStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      main,
		Destination: trunk,
		Committer:   testIdent(30),
		Message:     "",
	}); err != nil {
		t.Fatal(err)
	}
	if hVal, err := zeroStore.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != main {
		t.Fatalf("zero-option TransferHistory retargeted HEAD: (%v, %v)", hVal, err)
	}
	if tLogs, err := zeroStore.History(ctx, trunk); err != nil || len(tLogs) == 0 || tLogs[0].Message != "" {
		t.Fatalf("zero-option TransferHistory Message = (%+v, %v), want verbatim empty string", tLogs, err)
	}

	// 3. Opt-in nested custom symref (pointers/current) + Destination == RetargetSymref safety.
	customDir := t.TempDir()
	curSym := reference.MustNewName("pointers/current")
	alpha := reference.MustNewName("channels/alpha")
	beta := reference.MustNewName("channels/beta")
	customStore, err := reffiles.Open(ctx, customDir, object.SHA1, reffiles.Options{
		TrackedSymref:  curSym,
		RetargetSymref: curSym,
	})
	if err != nil {
		t.Fatal(err)
	}
	symMsg := "pointer advance"
	if err := reference.Apply(ctx, customStore,
		reference.Update{Name: curSym, NoDeref: true, New: reference.SetSymbolic(alpha)},
		reference.Update{Name: alpha, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Apply(ctx, customStore, reflog.BatchUpdate{
		Name: alpha,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
		Log:  opt.Of(reflog.Input{Committer: testIdent(40), Message: "alpha advance", SymrefMessage: opt.Of(symMsg)}),
	}); err != nil {
		t.Fatal(err)
	}
	if cHist, err := customStore.History(ctx, curSym); err != nil || len(cHist) != 1 || cHist[0].Message != symMsg {
		t.Fatalf("custom nested TrackedSymref history = (%+v, %v)", cHist, err)
	}
	if _, err := customStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:          alpha,
		Destination:     beta,
		Committer:       testIdent(50),
		Message:         "rename alpha->beta",
		RecordSymrefLog: true,
	}); err != nil {
		t.Fatal(err)
	}
	if cVal, err := customStore.Lookup(ctx, curSym); err != nil || !cVal.IsSymbolic() || cVal.Target() != beta {
		t.Fatalf("custom nested RetargetSymref after rename = (%v, %v), want Symbolic(%s)", cVal, err, beta)
	}
	// Destination == RetargetSymref: renaming channels/beta -> pointers/current must leave Direct(c2), never a Symbolic self-cycle!
	if _, err := customStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      beta,
		Destination: curSym,
		Committer:   testIdent(60),
		Message:     "overwrite pointer",
	}); err != nil {
		t.Fatalf("TransferHistory(Destination == RetargetSymref): %v", err)
	}
	if cVal, err := customStore.Lookup(ctx, curSym); err != nil || !cVal.IsDirect() || cVal.TargetID() != c2 {
		t.Fatalf("pointers/current after Destination==RetargetSymref = (%v, %v), want Direct(%s)", cVal, err, c2)
	}

	// 4. Absent custom RetargetSymref sharing a D/F path prefix with Destination, Source, or an existing loose ref
	// must neither self-deadlock (ErrLockHeld) nor report phantom ErrNameConflict.
	dfDir := t.TempDir()
	dfSym := reference.MustNewName("pointers/current")
	dfStore, err := reffiles.Open(ctx, dfDir, object.SHA1, reffiles.Options{
		TrackedSymref:  dfSym,
		RetargetSymref: dfSym,
	})
	if err != nil {
		t.Fatal(err)
	}
	ptrOld := reference.MustNewName("pointers/old")
	ptrRoot := reference.MustNewName("pointers")
	if err := reflog.Apply(ctx, dfStore,
		reflog.BatchUpdate{Name: ptrOld, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(61), Message: "seed"})},
		reflog.BatchUpdate{Name: alpha, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(61), Message: "seed alpha"})},
	); err != nil {
		t.Fatal(err)
	}
	// Path 1a: Destination ("pointers") is an ancestor of absent RetargetSymref ("pointers/current").
	if _, err := dfStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      ptrOld,
		Destination: ptrRoot,
		Committer:   testIdent(62),
		Message:     "collapse pointers/old -> pointers",
	}); err != nil {
		t.Fatalf("TransferHistory(pointers/old -> pointers with absent RetargetSymref=pointers/current): %v", err)
	}
	// Path 1b: Existing loose ref ("pointers") is a non-directory ancestor of absent RetargetSymref ("pointers/current"):
	// both unrelated rename (channels/alpha -> channels/beta) and ancestor rename (pointers -> channels/gamma) must succeed!
	gamma := reference.MustNewName("channels/gamma")
	if _, err := dfStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      alpha,
		Destination: beta,
		Committer:   testIdent(63),
		Message:     "unrelated rename while pointers is file",
	}); err != nil {
		t.Fatalf("unrelated TransferHistory while RetargetSymref ancestor is loose file: %v", err)
	}
	if _, err := dfStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      ptrRoot,
		Destination: gamma,
		Committer:   testIdent(64),
		Message:     "rename ancestor of absent RetargetSymref",
	}); err != nil {
		t.Fatalf("TransferHistory(pointers -> channels/gamma) with absent RetargetSymref=pointers/current: %v", err)
	}
	// Also test Destination == "refs/pointers" when absent RetargetSymref == "refs/pointers/current".
	refsSymDir := t.TempDir()
	refsPtrSym := reference.MustNewName("refs/pointers/current")
	refsPtrStore, err := reffiles.Open(ctx, refsSymDir, object.SHA1, reffiles.Options{RetargetSymref: refsPtrSym})
	if err != nil {
		t.Fatal(err)
	}
	refsPtrRoot := reference.MustNewName("refs/pointers")
	if err := reference.Apply(ctx, refsPtrStore, reference.Update{Name: alpha, New: reference.SetDirect(c1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := refsPtrStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      alpha,
		Destination: refsPtrRoot,
		Committer:   testIdent(65),
		Message:     "into refs/pointers",
	}); err != nil {
		t.Fatalf("TransferHistory(channels/alpha -> refs/pointers with absent RetargetSymref=refs/pointers/current): %v", err)
	}

	// 5. Prefix-replacing batch deleting TrackedSymref while updating its pre-batch target with Log != nil
	// succeeds in both directions without self-deadlock, EISDIR, or leftover history on deleted TrackedSymref.
	if err := reflog.Apply(ctx, dfStore,
		reflog.BatchUpdate{Name: dfSym, NoDeref: true, New: reference.SetSymbolic(beta), Log: opt.Of(reflog.Input{Committer: testIdent(66), Message: "set sym"})},
	); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Apply(ctx, dfStore,
		reflog.BatchUpdate{Name: dfSym, NoDeref: true, New: reference.Delete()},
		reflog.BatchUpdate{Name: ptrRoot, New: reference.SetDirect(c2)},
		reflog.BatchUpdate{Name: beta, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(67), Message: "update beta"})},
	); err != nil {
		t.Fatalf("batch deleting pointers/current + creating pointers + logging beta: %v", err)
	}
	if has, err := dfStore.HasHistory(ctx, dfSym); err != nil || has {
		t.Fatalf("deleted TrackedSymref pointers/current still has history: has=%v err=%v", has, err)
	}

	// 6. WithExcludeNames filters excluded symrefs from ReflogProperties(), and ApplyOverlayBatchWithLog inherits overlay TrackedSymref.
	exclView := dfStore.WithExcludeNames(func(n reference.Name) bool { return n == dfSym })
	if p := exclView.ReflogProperties(); !p.TrackedSymref.IsZero() || !p.RetargetSymref.IsZero() {
		t.Fatalf("excluded-symref view ReflogProperties() = %+v, want zero TrackedSymref/RetargetSymref", p)
	}
	ovBase, err := reffiles.Open(ctx, t.TempDir(), object.SHA1, reffiles.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ovTop, err := reffiles.Open(ctx, t.TempDir(), object.SHA1, reffiles.Options{TrackedSymref: head})
	if err != nil {
		t.Fatal(err)
	}
	isOv := func(raw string) bool { return raw == "HEAD" }
	if _, err := reffiles.ApplyOverlayBatch(ctx, ovTop, ovBase, isOv, nil, reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
			{Name: main, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reffiles.ApplyOverlayBatchWithLog(ctx, ovTop, ovBase, isOv, nil, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: main, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(70), Message: "ov dual"})},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if has, err := ovTop.HasHistory(ctx, head); err != nil || !has {
		t.Fatalf("ApplyOverlayBatchWithLog did not inherit overlay TrackedSymref: has=%v err=%v", has, err)
	}

	// Direct ApplyOverlayBatchWithLog and Transfer must not leak base TrackedSymref/RetargetSymref into an overlay/SymrefStore
	// that routes HEAD to overlay with zero-option symrefs, and overlay WT_HEAD takes precedence over base HEAD.
	wtHead := reference.MustNewName("WT_HEAD")
	isPrivOv := func(raw string) bool { return raw == "HEAD" || raw == "WT_HEAD" }
	sharedWithHead, err := reffiles.Open(ctx, t.TempDir(), object.SHA1, reffiles.Options{
		TrackedSymref:  head,
		RetargetSymref: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	privZero, err := reffiles.Open(ctx, t.TempDir(), object.SHA1, reffiles.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reffiles.ApplyOverlayBatch(ctx, privZero, sharedWithHead, isPrivOv, nil, reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
			{Name: main, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reffiles.ApplyOverlayBatchWithLog(ctx, privZero, sharedWithHead, isPrivOv, nil, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: main, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(71), Message: "no leak"})},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if has, err := privZero.HasHistory(ctx, head); err != nil || has {
		t.Fatalf("ApplyOverlayBatchWithLog leaked base TrackedSymref into zero-option overlay: has=%v err=%v", has, err)
	}
	if _, err := sharedWithHead.Transfer(ctx, reffiles.TransferOptions{
		TransferRequest: reflog.TransferRequest{
			Source:      main,
			Destination: trunk,
			Committer:   testIdent(72),
			Message:     "no leak transfer",
		},
		SymrefStore: privZero,
	}); err != nil {
		t.Fatal(err)
	}
	if hVal, err := privZero.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != main {
		t.Fatalf("Transfer leaked base RetargetSymref into zero-option SymrefStore: (%v, %v)", hVal, err)
	}
	privWT, err := reffiles.Open(ctx, t.TempDir(), object.SHA1, reffiles.Options{
		TrackedSymref:  wtHead,
		RetargetSymref: wtHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reffiles.ApplyOverlayBatch(ctx, privWT, sharedWithHead, isPrivOv, nil, reference.Batch{
		Updates: []reference.Update{
			{Name: wtHead, NoDeref: true, New: reference.SetSymbolic(trunk)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reffiles.ApplyOverlayBatchWithLog(ctx, privWT, sharedWithHead, isPrivOv, nil, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: trunk, Old: reference.ExpectID(c2), New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(73), Message: "wt dual"})},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if has, err := privWT.HasHistory(ctx, wtHead); err != nil || !has {
		t.Fatalf("ApplyOverlayBatchWithLog did not prioritize overlay WT_HEAD TrackedSymref: has=%v err=%v", has, err)
	}
	if _, err := sharedWithHead.Transfer(ctx, reffiles.TransferOptions{
		TransferRequest: reflog.TransferRequest{
			Source:      trunk,
			Destination: main,
			Committer:   testIdent(74),
			Message:     "wt transfer",
		},
		SymrefStore: privWT,
	}); err != nil {
		t.Fatal(err)
	}
	if wtVal, err := privWT.Lookup(ctx, wtHead); err != nil || !wtVal.IsSymbolic() || wtVal.Target() != main {
		t.Fatalf("Transfer did not retarget privWT WT_HEAD: (%v, %v)", wtVal, err)
	}
}

func TestApplyOverlayBatchCaseInsensitiveLockDeferral(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '3')
	c2 := oid(t, object.SHA1, '4')

	// 1. Distinct physical stores (overlay vs base) do NOT defer locks across
	// separate roots even when both are CaseInsensitive and names differ only by case.
	ovDir := t.TempDir()
	baseDir := t.TempDir()
	ovStore, err := reffiles.Open(ctx, ovDir, object.SHA1, reffiles.Options{
		CaseSensitivity: reffiles.CaseInsensitive,
	})
	if err != nil {
		t.Fatal(err)
	}
	baseStore, err := reffiles.Open(ctx, baseDir, object.SHA1, reffiles.Options{
		CaseSensitivity: reffiles.CaseInsensitive,
	})
	if err != nil {
		t.Fatal(err)
	}
	isOv := func(raw string) bool { return raw == "refs/heads/SplitCase" }
	var ovDef, baseDef bool
	res, err := reffiles.ApplyOverlayBatch(ctx, ovStore, baseStore, isOv, nil, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/SplitCase"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
			{Name: reference.MustNewName("refs/heads/splitcase"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				ovDef = ev.Updates[0].DeferredLock
				baseDef = ev.Updates[1].DeferredLock
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("ApplyOverlayBatch distinct-store Partial: %v", err)
	}
	if ovDef || baseDef {
		t.Fatalf("distinct physical stores unexpectedly deferred locks: ov=%v base=%v", ovDef, baseDef)
	}
	if !res.Outcomes[0].Applied || !res.Outcomes[1].Rejected || !errors.Is(res.Outcomes[1].Err, reference.ErrCaseConflict) {
		t.Fatalf("distinct physical stores outcomes = %+v", res.Outcomes)
	}

	// 2. Non-delete TrackedSymref case-conflicting with a deletion target on the
	// same physical store defers both locks so deleteSteps never self-deadlocks
	// when acquiring the secondary TrackedSymref lock during an earlier delete.
	// Use distinct leaf names under case-colliding parent dirs so APFS/NTFS
	// lstat on symLower does not alias symName's loose file.
	symDir := t.TempDir()
	symName := reference.MustNewName("refs/heads/SymDir/ptr")
	symLower := reference.MustNewName("refs/heads/symdir/other")
	refA := reference.MustNewName("refs/heads/a")
	symStore, err := reffiles.Open(ctx, symDir, object.SHA1, reffiles.Options{
		CaseSensitivity: reffiles.CaseInsensitive,
		TrackedSymref:   symName,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed refs/heads/a, refs/heads/Sym -> refs/heads/a, and refs/heads/sym in
	// packed-refs (avoiding loose APFS/NTFS file collision during setup).
	if _, err := symStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: refA, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
			{Name: symName, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(refA)},
		},
	}); err != nil {
		t.Fatalf("seed symStore: %v", err)
	}
	packedBody := c2.String() + " " + symLower.String() + "\n"
	if err := os.WriteFile(filepath.Join(symDir, "packed-refs"), []byte(packedBody), 0o644); err != nil {
		t.Fatal(err)
	}
	// Re-open with packed-refs enabled so symLower is visible in snapshot.
	symStorePacked, err := reffiles.Open(ctx, symDir, object.SHA1, reffiles.Options{
		CaseSensitivity:  reffiles.CaseInsensitive,
		TrackedSymref:    symName,
		EnablePackedRefs: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var delADeferred, delSymLowerDeferred bool
	if _, err := symStorePacked.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: refA, Old: reference.ExpectID(c1), New: reference.Delete(), Log: opt.Of(reflog.Input{Committer: testIdent(75), Message: "del a"})},
			{Name: symLower, Old: reference.ExpectID(c2), New: reference.Delete()},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				delADeferred = ev.Updates[0].DeferredLock
				delSymLowerDeferred = ev.Updates[1].DeferredLock
			}
			return nil
		}),
	}); err != nil {
		t.Fatalf("UpdateWithLog(delete a + delete sym with TrackedSymref=Sym) failed: %v", err)
	}
	if delADeferred || !delSymLowerDeferred {
		t.Fatalf("TrackedSymref conflict deferred = (delA=%v, delSymLower=%v), want (false, true)", delADeferred, delSymLowerDeferred)
	}
}
