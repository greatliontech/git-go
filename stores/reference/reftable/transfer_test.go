package refreftable_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/stores/reference/reftable"
)

func TestSelfMigrationDuplicateHandlesAndSymlink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	stackDir := filepath.Join(base, "real", "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symStackDir := filepath.Join(base, "sym-reftable")
	if err := os.Symlink(stackDir, symStackDir); err != nil {
		t.Fatal(err)
	}

	s1, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}
	sSym, err := refreftable.Open(ctx, symStackDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}

	head := reference.MustNewName("HEAD")
	c1 := testID(object.SHA1, 1)
	if err := s1.AppendHistory(ctx, reflog.AppendRequest{
		Name:      head,
		OldID:     reference.NullID(object.SHA1),
		NewID:     c1,
		Committer: testIdent(100),
		Message:   "orphan head log",
	}); err != nil {
		t.Fatal(err)
	}

	listPath := filepath.Join(stackDir, "tables.list")
	beforeList, err := os.ReadFile(listPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		dst  reference.Store
	}{
		{name: "duplicate-open", dst: s2},
		{name: "symlink-open", dst: sSym},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mErr := reflog.Migrate(ctx, s1, tc.dst, reflog.MigrateOptions{})
			if !errors.Is(mErr, reference.ErrMigrationRefused) {
				t.Fatalf("Migrate(s1, %s) err = %v, want ErrMigrationRefused", tc.name, mErr)
			}
			afterList, rErr := os.ReadFile(listPath)
			if rErr != nil {
				t.Fatal(rErr)
			}
			if !bytes.Equal(beforeList, afterList) {
				t.Fatalf("tables.list mutated on refused self-migration:\nbefore: %q\nafter:  %q", beforeList, afterList)
			}
			hist, hErr := s1.History(ctx, head)
			if hErr != nil || len(hist) != 1 {
				t.Fatalf("History(HEAD) = (%+v, %v), want 1 entry", hist, hErr)
			}
		})
	}
}

func TestReftableOptInSymrefSizeChecksAndSelfDestinationSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	c1 := testID(object.SHA1, 0x11)
	c2 := testID(object.SHA1, 0x22)

	badWire := reference.RawName("bad\nsymref")
	if _, err := refreftable.Open(cancelledCtx, filepath.Join(t.TempDir(), "reftable"), object.SHA1, refreftable.Options{
		TrackedSymref: badWire,
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Open(bad TrackedSymref) = %v, want ErrInvalidName", err)
	}

	// 1. Zero-option reftable store never dual-logs or retargets HEAD, and records verbatim empty Message.
	zeroDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(zeroDir, 0o755); err != nil {
		t.Fatal(err)
	}
	zeroStore, err := refreftable.Open(ctx, zeroDir, object.SHA1, refreftable.Options{})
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
		t.Fatalf("zero-option Update created HEAD history: has=%v err=%v", has, err)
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

	// 2. Opt-in custom TrackedSymref / RetargetSymref + Tier-2 SymrefMessage record-size limit + Destination == RetargetSymref safety.
	optDir := filepath.Join(t.TempDir(), "reftable-opt")
	if err := os.MkdirAll(optDir, 0o755); err != nil {
		t.Fatal(err)
	}
	current := reference.MustNewName("CURRENT")
	alpha := reference.MustNewName("channels/alpha")
	beta := reference.MustNewName("channels/beta")
	optStore, err := refreftable.Open(ctx, optDir, object.SHA1, refreftable.Options{
		TrackedSymref:  current,
		RetargetSymref: current,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, optStore,
		reference.Update{Name: current, NoDeref: true, New: reference.SetSymbolic(alpha)},
		reference.Update{Name: alpha, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}
	hugeSymMsg := strings.Repeat("x", 17*1024*1024)
	preparedCalled := false
	if _, err := optStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: alpha,
			Old:  reference.ExpectID(c2), // mismatched Old proves Tier-2 rejection precedes Tier-3+ CAS and PhasePrepared
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(40), Message: "small", SymrefMessage: opt.Of(hugeSymMsg)}),
		}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				preparedCalled = true
			}
			return nil
		}),
	}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) || preparedCalled {
		t.Fatalf("oversized SymrefMessage = (%v, prepared=%v), want (ErrInvalidHistoryEntry, false)", err, preparedCalled)
	}
	okSymMsg := "current dual msg"
	if err := reflog.Apply(ctx, optStore, reflog.BatchUpdate{
		Name: alpha,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
		Log:  opt.Of(reflog.Input{Committer: testIdent(40), Message: "alpha msg", SymrefMessage: opt.Of(okSymMsg)}),
	}); err != nil {
		t.Fatal(err)
	}
	if cHist, err := optStore.History(ctx, current); err != nil || len(cHist) != 1 || cHist[0].Message != okSymMsg {
		t.Fatalf("CURRENT history = (%+v, %v)", cHist, err)
	}
	if _, err := optStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:          alpha,
		Destination:     beta,
		Committer:       testIdent(50),
		Message:         "rename alpha->beta",
		RecordSymrefLog: true,
	}); err != nil {
		t.Fatal(err)
	}
	if cVal, err := optStore.Lookup(ctx, current); err != nil || !cVal.IsSymbolic() || cVal.Target() != beta {
		t.Fatalf("CURRENT after rename = (%v, %v), want Symbolic(%s)", cVal, err, beta)
	}
	// Destination == RetargetSymref: renaming channels/beta -> CURRENT leaves Direct(c2), never Symbolic(CURRENT)!
	if _, err := optStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      beta,
		Destination: current,
		Committer:   testIdent(60),
		Message:     "promote into CURRENT",
	}); err != nil {
		t.Fatalf("TransferHistory(Destination == RetargetSymref): %v", err)
	}
	if cVal, err := optStore.Lookup(ctx, current); err != nil || !cVal.IsDirect() || cVal.TargetID() != c2 {
		t.Fatalf("CURRENT after Destination==RetargetSymref = (%v, %v), want Direct(%s)", cVal, err, c2)
	}

	// 4. WithExcludeNames filters excluded symrefs from ReflogProperties(), and long TrackedSymref/RetargetSymref
	// names do not falsely reject near-limit log messages on shorter unrelated updates or non-retargeted transfers.
	exclView := optStore.WithExcludeNames(func(n reference.Name) bool { return n == current })
	if p := exclView.ReflogProperties(); !p.TrackedSymref.IsZero() || !p.RetargetSymref.IsZero() {
		t.Fatalf("excluded-symref reftable view ReflogProperties() = %+v, want zero TrackedSymref/RetargetSymref", p)
	}

	longSym := reference.MustNewName("pointers/" + strings.Repeat("s", 220))
	shortTag := reference.MustNewName("t/v1")
	shortSrc := reference.MustNewName("b/a")
	shortDst := reference.MustNewName("b/z")
	longStore, err := refreftable.Open(ctx, t.TempDir(), object.SHA1, refreftable.Options{
		TrackedSymref:  longSym,
		RetargetSymref: longSym,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Binary-search exact maximum message length valid for shortDst ("b/z", 3 bytes) so it fits "b/z" and "t/v1"
	// within ~10 bytes of MaxHistoryRecordBytes while exceeding longSym (~229 bytes) by >200 bytes.
	committer := testIdent(70)
	lo, hi := reftable.MaxHistoryRecordBytes-512, reftable.MaxHistoryRecordBytes
	for lo < hi {
		mid := (lo + hi + 1) / 2
		probe := reflog.Entry{OldID: c1, NewID: c2, Committer: committer, Message: strings.Repeat("m", mid)}
		if reftable.ValidateHistoryEntry(object.SHA1, shortTag, probe) == nil {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	nearMaxMsg := strings.Repeat("m", lo-10)
	if err := reftable.ValidateHistoryEntry(object.SHA1, longSym, reflog.Entry{OldID: c1, NewID: c2, Committer: committer, Message: nearMaxMsg}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("expected nearMaxMsg to exceed longSym budget, got %v", err)
	}
	// Unrelated shortTag update succeeds even though longSym is configured as TrackedSymref.
	if err := reflog.Apply(ctx, longStore,
		reflog.BatchUpdate{Name: shortSrc, New: reference.SetDirect(c1)},
		reflog.BatchUpdate{Name: shortTag, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: committer, Message: nearMaxMsg})},
	); err != nil {
		t.Fatalf("unrelated shortTag update with nearMaxMsg rejected under long TrackedSymref: %v", err)
	}
	// Transfer shortSrc -> shortDst when longSym is absent succeeds with nearMaxMsg.
	if _, err := longStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:          shortSrc,
		Destination:     shortDst,
		Committer:       committer,
		Message:         nearMaxMsg,
		RecordLog:       true,
		RecordSymrefLog: true,
	}); err != nil {
		t.Fatalf("non-retargeted TransferHistory with nearMaxMsg rejected under long RetargetSymref: %v", err)
	}
	// Once longSym points to shortDst, updating shortDst or renaming shortDst with RecordSymrefLog=true fails cleanly with ErrInvalidHistoryEntry!
	if err := reference.Apply(ctx, longStore, reference.Update{Name: longSym, NoDeref: true, New: reference.SetSymbolic(shortDst)}); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Apply(ctx, longStore, reflog.BatchUpdate{
		Name: shortDst,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
		Log:  opt.Of(reflog.Input{Committer: committer, Message: nearMaxMsg}),
	}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("dual-logged update exceeding longSym budget = %v, want ErrInvalidHistoryEntry", err)
	}
	if _, err := longStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:          shortDst,
		Destination:     shortSrc,
		Committer:       committer,
		Message:         nearMaxMsg,
		RecordSymrefLog: true,
	}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("retargeted TransferHistory exceeding longSym budget = %v, want ErrInvalidHistoryEntry", err)
	}

	// Partial batch with CAS-rejected Delete on longSym must still reject Update[1]'s oversized dual-log at Tier 2
	// ahead of PhasePrepared (and ahead of Tier 3 unresolvable errors), carrying Update and Index == 1.
	cycRef := reference.MustNewName("b/cyc")
	if err := reference.Apply(ctx, longStore, reference.Update{Name: cycRef, NoDeref: true, New: reference.SetSymbolic(cycRef)}); err != nil {
		t.Fatal(err)
	}
	sawPartialPrepared := false
	_, pSizeErr := longStore.UpdateWithLog(ctx, reflog.Batch{
		Partial: true,
		Updates: []reflog.BatchUpdate{
			{Name: longSym, NoDeref: true, Old: reference.ExpectTarget(shortSrc), New: reference.Delete()},
			{Name: shortDst, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: committer, Message: nearMaxMsg})},
			{Name: cycRef, New: reference.SetDirect(c2)},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				sawPartialPrepared = true
			}
			return nil
		}),
	})
	var pHistErr *reflog.InvalidHistoryEntryError
	if !errors.As(pSizeErr, &pHistErr) || pHistErr.Index != 1 || pHistErr.Update == nil || pHistErr.Update.Name != shortDst || sawPartialPrepared {
		t.Fatalf("partial CAS-rejected delete + oversized dual-log = (%v, %+v), sawPrepared=%v, want Tier-2 InvalidHistoryEntryError at Index 1", pSizeErr, pHistErr, sawPartialPrepared)
	}
	// Dereferenced (NoDeref: false) Delete on longSym chases to shortDst rather than deleting longSym, so Tier 2 size
	// error on Update[1] still beats Tier 4 duplicate-target error.
	_, derefDelSizeErr := longStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: longSym, NoDeref: false, New: reference.Delete()},
			{Name: shortDst, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: committer, Message: nearMaxMsg})},
		},
	})
	var derefHistErr *reflog.InvalidHistoryEntryError
	if !errors.As(derefDelSizeErr, &derefHistErr) || derefHistErr.Index != 1 {
		t.Fatalf("dereferenced Delete(longSym) + oversized dual-log = (%v, %+v), want Tier-2 InvalidHistoryEntryError at Index 1", derefDelSizeErr, derefHistErr)
	}

	// Applied Delete on longSym alongside SymrefMessage: nearMaxMsg on shortDst succeeds because longSym does not survive.
	if err := reflog.Apply(ctx, longStore,
		reflog.BatchUpdate{Name: longSym, NoDeref: true, New: reference.Delete()},
		reflog.BatchUpdate{Name: shortDst, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: committer, Message: "short", SymrefMessage: opt.Of(nearMaxMsg)})},
	); err != nil {
		t.Fatalf("applied Delete(longSym) + SymrefMessage(nearMaxMsg) on shortDst failed: %v", err)
	}

	// Under CompareResolvedOnNoDeref (NativeUpdateRefConfig):
	// (a) Tier-1-rejected ExpectID(object.ID{}) and ExpectID(NullID) NoDeref deletes on an unborn TrackedSymref in Partial mode
	//     do not suppress Tier-2 size failure ahead of Tier-3 unresolvable errors;
	// (b) a broken symbolic chain under ExpectID(c1) NoDeref delete does not let Tier-5 ErrCorrupt mask Tier-2 size failure;
	// (c) a matching ExpectID(c1) NoDeref delete on a born TrackedSymref in Partial mode suppresses SymrefMessage dual-log size
	//     check so Tier-3 unresolvable is reported.
	longNativeSym := reference.MustNewName("refs/heads/" + strings.Repeat("s", 220))
	unbornBranch := reference.MustNewName("refs/heads/z")
	brokenBranch := reference.MustNewName("refs/heads/b")
	bornBranch := reference.MustNewName("refs/heads/a")
	nativeCyc := reference.MustNewName("refs/heads/cyc")
	nativeLongMsg := strings.Repeat("m", lo-32)
	if err := reftable.ValidateHistoryEntry(object.SHA1, unbornBranch, reflog.Entry{OldID: c1, NewID: c2, Committer: committer, Message: nativeLongMsg}); err != nil {
		t.Fatalf("expected nativeLongMsg to fit %s, got %v", unbornBranch, err)
	}
	if err := reftable.ValidateHistoryEntry(object.SHA1, longNativeSym, reflog.Entry{OldID: c1, NewID: c2, Committer: committer, Message: nativeLongMsg}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("expected nativeLongMsg to exceed %s budget, got %v", longNativeSym, err)
	}
	nativeLongStore, err := refreftable.Open(ctx, t.TempDir(), object.SHA1, refreftable.Options{
		TrackedSymref: longNativeSym,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, nativeLongStore,
		reference.Update{Name: longNativeSym, NoDeref: true, New: reference.SetSymbolic(unbornBranch)},
		reference.Update{Name: nativeCyc, NoDeref: true, New: reference.SetSymbolic(nativeCyc)},
		reference.Update{Name: brokenBranch, NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("outside_refs_domain"))},
		reference.Update{Name: bornBranch, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}
	nativeBound := nativeLongStore.BindValidator(testPolicyValidator{allowOneLevel: true, compareResolvedNoDeref: true})
	for _, badOldID := range []object.ID{{}, reference.NullID(object.SHA1)} {
		_, unbornErr := nativeBound.UpdateWithLog(ctx, reflog.Batch{
			Partial:         true,
			SkipObjectCheck: true,
			Updates: []reflog.BatchUpdate{
				{Name: longNativeSym, NoDeref: true, Old: reference.ExpectID(badOldID), New: reference.Delete()},
				{Name: unbornBranch, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: committer, Message: nativeLongMsg})},
				{Name: nativeCyc, New: reference.SetDirect(c1)},
			},
		})
		var unbornHistErr *reflog.InvalidHistoryEntryError
		if !errors.As(unbornErr, &unbornHistErr) || unbornHistErr.Index != 1 || unbornHistErr.Update == nil || unbornHistErr.Update.Name != unbornBranch {
			t.Fatalf("partial ExpectID(%q) delete on unborn TrackedSymref = (%v, %+v), want Tier-2 InvalidHistoryEntryError at Index 1", badOldID, unbornErr, unbornHistErr)
		}
	}
	if err := reference.Apply(ctx, nativeLongStore, reference.Update{Name: longNativeSym, NoDeref: true, New: reference.SetSymbolic(brokenBranch)}); err != nil {
		t.Fatal(err)
	}
	_, brokenChainErr := nativeBound.UpdateWithLog(ctx, reflog.Batch{
		Partial:         true,
		SkipObjectCheck: true,
		Updates: []reflog.BatchUpdate{
			{Name: longNativeSym, NoDeref: true, Old: reference.ExpectID(c1), New: reference.Delete()},
			{Name: longNativeSym, NoDeref: false, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: committer, Message: nativeLongMsg})},
		},
	})
	var brokenHistErr *reflog.InvalidHistoryEntryError
	if !errors.As(brokenChainErr, &brokenHistErr) || brokenHistErr.Index != 1 {
		t.Fatalf("broken-chain ExpectID(c1) delete + deref update = (%v, %+v), want Tier-2 InvalidHistoryEntryError at Index 1", brokenChainErr, brokenHistErr)
	}
	if err := reference.Apply(ctx, nativeLongStore, reference.Update{Name: longNativeSym, NoDeref: true, New: reference.SetSymbolic(bornBranch)}); err != nil {
		t.Fatal(err)
	}
	_, mismatchedDelErr := nativeBound.UpdateWithLog(ctx, reflog.Batch{
		Partial:         true,
		SkipObjectCheck: true,
		Updates: []reflog.BatchUpdate{
			{Name: longNativeSym, NoDeref: true, Old: reference.ExpectID(c2), New: reference.Delete()},
			{Name: bornBranch, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: committer, Message: nativeLongMsg})},
			{Name: nativeCyc, New: reference.SetDirect(c2)},
		},
	})
	var misHistErr *reflog.InvalidHistoryEntryError
	if !errors.As(mismatchedDelErr, &misHistErr) || misHistErr.Index != 1 {
		t.Fatalf("mismatched ExpectID(c2) NoDeref delete + oversized dual-log + cycle = (%v, %+v), want Tier-2 InvalidHistoryEntryError at Index 1", mismatchedDelErr, misHistErr)
	}
	_, matchingDelErr := nativeBound.UpdateWithLog(ctx, reflog.Batch{
		Partial:         true,
		SkipObjectCheck: true,
		Updates: []reflog.BatchUpdate{
			{Name: longNativeSym, NoDeref: true, Old: reference.ExpectID(c1), New: reference.Delete()},
			{Name: bornBranch, New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: committer, Message: "short", SymrefMessage: opt.Of(nativeLongMsg)})},
			{Name: nativeCyc, New: reference.SetDirect(c2)},
		},
	})
	if !errors.Is(matchingDelErr, reference.ErrUnresolvable) {
		t.Fatalf("matching ExpectID(c1) NoDeref delete + SymrefMessage(nativeLongMsg) + cycle = %v, want ErrUnresolvable", matchingDelErr)
	}

	// 5. Direct ApplyOverlayBatchWithLog and Transfer respect partition routing and explicit SymrefStore without leaking shared symrefs.
	wtHead := reference.MustNewName("WT_HEAD")
	isPriv := func(raw string) bool { return raw == "HEAD" || raw == "WT_HEAD" }
	sharedRT, err := refreftable.Open(ctx, t.TempDir(), object.SHA1, refreftable.Options{
		TrackedSymref:  head,
		RetargetSymref: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	privZeroRT, err := refreftable.Open(ctx, t.TempDir(), object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreftable.ApplyOverlayBatch(ctx, privZeroRT, sharedRT, isPriv, nil, reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
			{Name: main, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := refreftable.ApplyOverlayBatchWithLog(ctx, privZeroRT, sharedRT, isPriv, nil, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: main, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(reflog.Input{Committer: testIdent(80), Message: "no leak"})},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if has, err := privZeroRT.HasHistory(ctx, head); err != nil || has {
		t.Fatalf("ApplyOverlayBatchWithLog leaked shared TrackedSymref into zero-option priv stack: has=%v err=%v", has, err)
	}
	if _, err := sharedRT.Transfer(ctx, reflog.TransferRequest{
		Source:      main,
		Destination: trunk,
		Committer:   testIdent(81),
		Message:     "no leak transfer",
	}, refreftable.TransferOptions{SymrefStore: privZeroRT}); err != nil {
		t.Fatal(err)
	}
	if hVal, err := privZeroRT.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != main {
		t.Fatalf("Transfer leaked shared RetargetSymref into zero-option SymrefStore: (%v, %v)", hVal, err)
	}
	privCustomRT, err := refreftable.Open(ctx, t.TempDir(), object.SHA1, refreftable.Options{
		TrackedSymref:  wtHead,
		RetargetSymref: wtHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreftable.ApplyOverlayBatch(ctx, privCustomRT, sharedRT, isPriv, nil, reference.Batch{
		Updates: []reference.Update{
			{Name: wtHead, NoDeref: true, New: reference.SetSymbolic(trunk)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := refreftable.ApplyOverlayBatchWithLog(ctx, privCustomRT, sharedRT, isPriv, nil, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: trunk, Old: reference.ExpectID(c2), New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(82), Message: "wt dual"})},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if has, err := privCustomRT.HasHistory(ctx, wtHead); err != nil || !has {
		t.Fatalf("ApplyOverlayBatchWithLog did not prioritize priv WT_HEAD TrackedSymref: has=%v err=%v", has, err)
	}
	if _, err := sharedRT.Transfer(ctx, reflog.TransferRequest{
		Source:      trunk,
		Destination: main,
		Committer:   testIdent(83),
		Message:     "wt transfer",
	}, refreftable.TransferOptions{SymrefStore: privCustomRT}); err != nil {
		t.Fatal(err)
	}
	if wtVal, err := privCustomRT.Lookup(ctx, wtHead); err != nil || !wtVal.IsSymbolic() || wtVal.Target() != main {
		t.Fatalf("Transfer did not retarget privCustomRT WT_HEAD: (%v, %v)", wtVal, err)
	}
}

func TestSymlinkCanonicalStackOrderKeyAndCrossStackOperations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	real1 := filepath.Join(base, "real", "stack1")
	real2 := filepath.Join(base, "real", "stack2")
	linksDir := filepath.Join(base, "links")
	for _, dir := range []string{real1, real2, linksDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	symA := filepath.Join(linksDir, "a")
	symB := filepath.Join(linksDir, "b")
	// Invert symlink vs. real canonical order: symA < symB lexicographically,
	// while canonicalStack(symA) == real2 > real1 == canonicalStack(symB).
	if err := os.Symlink(real2, symA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real1, symB); err != nil {
		t.Fatal(err)
	}

	head := reference.MustNewName("HEAD")
	symAOpts := refreftable.DefaultOptions()
	symAOpts.RetargetSymref = head
	stSymA, err := refreftable.Open(ctx, symA, object.SHA1, symAOpts)
	if err != nil {
		t.Fatal(err)
	}
	stSymB, err := refreftable.Open(ctx, symB, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	stReal1, err := refreftable.Open(ctx, real1, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	stReal2, err := refreftable.Open(ctx, real2, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	if !(stSymA.StackPath() < stSymB.StackPath()) {
		t.Fatalf("expected raw StackPath(%q) < StackPath(%q)", stSymA.StackPath(), stSymB.StackPath())
	}
	if !(stSymA.StackOrderKey() > stSymB.StackOrderKey()) {
		t.Fatalf("expected canonical StackOrderKey(%q) > StackOrderKey(%q)", stSymA.StackOrderKey(), stSymB.StackOrderKey())
	}
	if stSymA.StackOrderKey() != stReal2.StackOrderKey() || stSymB.StackOrderKey() != stReal1.StackOrderKey() {
		t.Fatalf("canonical StackOrderKey mismatch: symA=%q real2=%q symB=%q real1=%q",
			stSymA.StackOrderKey(), stReal2.StackOrderKey(), stSymB.StackOrderKey(), stReal1.StackOrderKey())
	}

	main := reference.MustNewName("refs/heads/main")
	wtRef := reference.MustNewName("refs/worktree/local")
	promoted := reference.MustNewName("refs/heads/promoted")
	c1 := testID(object.SHA1, 0x31)
	isPriv := func(raw string) bool { return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/") }

	if _, err := refreftable.ApplyOverlayBatch(ctx, stSymA, stSymB, isPriv, nil, reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(wtRef)},
			{Name: wtRef, New: reference.SetDirect(c1)},
			{Name: main, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("ApplyOverlayBatch across inverted symlinks: %v", err)
	}

	if _, err := stSymA.Transfer(ctx, reflog.TransferRequest{
		Source:      wtRef,
		Destination: promoted,
		Committer:   testIdent(90),
		Message:     "promote across symlinked stacks",
	}, refreftable.TransferOptions{
		DestStore:   stSymB,
		SymrefStore: stSymA,
	}); err != nil {
		t.Fatalf("Transfer across inverted symlinks: %v", err)
	}
	if gotPromoted, err := stReal1.Lookup(ctx, promoted); err != nil || gotPromoted.TargetID() != c1 {
		t.Fatalf("stReal1.Lookup(promoted) = (%v, %v), want %v", gotPromoted, err, c1)
	}
	if gotHead, err := stReal2.Lookup(ctx, head); err != nil || !gotHead.IsSymbolic() || gotHead.Target() != promoted {
		t.Fatalf("stReal2.Lookup(HEAD) = (%v, %v), want Symbolic(%s)", gotHead, err, promoted)
	}
}
