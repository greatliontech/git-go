package refreftable_test

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/stores/reference/reftable"
)

func TestAtomicBatchCallbacksDeleteRetentionAndIndexExhaustion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}

	owner := reference.NewStoreID()
	opts := refreftable.DefaultOptions()
	opts.LockTimeout = 0
	opts.CoordinationOwner = owner
	store, err := refreftable.Open(ctx, stackDir, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}

	hold := &fakeCoordHold{owner: owner}
	hold.active.Store(true)
	holdCtx := reference.WithCoordinationHold(ctx, hold)

	c1 := testID(object.SHA1, 0x01)
	c2 := testID(object.SHA1, 0x02)
	tagID := testID(object.SHA1, 0x03)

	// Record phases observed by TransactionCallback.
	var phases []reference.TransactionPhase
	var heldAtPrepared []string
	_, err = store.UpdateWithLog(holdCtx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name:    reference.RawName("HEAD"),
				Old:     reference.ExpectNoRef(),
				New:     reference.SetSymbolic(reference.MustNewName("refs/heads/foo")),
				NoDeref: true,
			},
			{
				Name: reference.MustNewName("refs/heads/foo"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(c1),
				Log:  opt.Of(reflog.Input{Committer: testIdent(1700000001), Message: "commit: initial"}),
			},
			{
				Name:    reference.MustNewName("refs/heads/sym"),
				Old:     reference.ExpectNoRef(),
				New:     reference.SetSymbolic(reference.MustNewName("refs/heads/foo")),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: testIdent(1700000002), Message: "symbolic: create"}),
			},
			{
				Name: reference.MustNewName("refs/tags/v1"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetValue(mustDirectPeeled(tagID, c1)),
			},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			if ev.Phase == reference.PhasePrepared {
				heldAtPrepared = slices.Clone(ev.HeldLocks)
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("initial batch: %v", err)
	}
	if !slices.Equal(phases, []reference.TransactionPhase{reference.PhasePreparing, reference.PhasePrepared, reference.PhaseCommitted}) {
		t.Fatalf("callback phases = %v", phases)
	}
	if len(heldAtPrepared) != 1 || !strings.HasSuffix(heldAtPrepared[0], "tables.list.lock") {
		t.Fatalf("HeldLocks at prepared = %v", heldAtPrepared)
	}

	// Verify peeled tag & RefsForObject (REQ-reftable-ref-peeled, REQ-reftable-obj-match).
	refsForC1, err := store.RefsForObject(ctx, c1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refsForC1, []reference.Name{reference.MustNewName("refs/heads/foo"), reference.MustNewName("refs/tags/v1")}) {
		t.Fatalf("RefsForObject(c1) = %v", refsForC1)
	}

	// Conflict-free swap within one stack (delete refs/heads/foo + create refs/heads/foo/bar) AND
	// delete symbolic ref refs/heads/sym (--no-deref): direct ref log is tombstoned, symbolic ref log survives!
	if err := reference.Apply(holdCtx, store,
		reference.Update{
			Name:    reference.MustNewName("refs/heads/foo"),
			Old:     reference.ExpectID(c1),
			New:     reference.Delete(),
			NoDeref: true,
		},
		reference.Update{
			Name: reference.MustNewName("refs/heads/foo/bar"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c2),
		},
		reference.Update{
			Name:    reference.MustNewName("refs/heads/sym"),
			Old:     reference.ExpectTarget(reference.MustNewName("refs/heads/foo")),
			New:     reference.Delete(),
			NoDeref: true,
		},
	); err != nil {
		t.Fatalf("swap + delete batch: %v", err)
	}

	hasFooLog, err := store.HasHistory(ctx, reference.MustNewName("refs/heads/foo"))
	if err != nil || hasFooLog {
		t.Fatalf("direct ref history survived deletion: has=%v err=%v", hasFooLog, err)
	}
	symHist, err := store.History(ctx, reference.MustNewName("refs/heads/sym"))
	if err != nil || len(symHist) != 1 || symHist[0].Message != "symbolic: create" {
		t.Fatalf("symbolic ref history not retained on delete: %v, err=%v", symHist, err)
	}

	// Tier 2 >16,770,000-byte log record rejected with ErrInvalidHistoryEntry ahead of Tier 4 duplicate update!
	hugeMsg := strings.Repeat("x", reftable.MaxHistoryRecordBytes)
	_, err = store.UpdateWithLog(ctx, reflog.Batch{
		Partial: true,
		Updates: []reflog.BatchUpdate{
			{
				Name: reference.MustNewName("refs/heads/foo/bar"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(c1),
				Log:  opt.Of(reflog.Input{Committer: testIdent(1700000010), Message: hugeMsg}),
			},
			{
				Name: reference.MustNewName("refs/heads/foo/bar"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(c2),
			},
		},
	})
	if !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("huge log + duplicate update = %v, want ErrInvalidHistoryEntry (Tier 2 before Tier 4)", err)
	}

	// External tables.list.lock contention yields reference.ErrLockHeld (distinct from object.ErrLockHeld).
	extLockPath := filepath.Join(stackDir, "tables.list.lock")
	if err := os.WriteFile(extLockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = store.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/heads/contended"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
		}},
	})
	if !errors.Is(err, reference.ErrLockHeld) || errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("contended Update = %v, want reference.ErrLockHeld and NOT object.ErrLockHeld", err)
	}
	_ = os.Remove(extLockPath)

	// Expired coordination hold fails with reference.ErrLockHeld.
	hold.active.Store(false)
	if err := reference.Apply(holdCtx, store, reference.Update{
		Name: reference.MustNewName("refs/heads/after-expire"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c1),
	}); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("Update with expired CoordinationHold = %v, want reference.ErrLockHeld", err)
	}

	// Stack at MaxUpdateIndex == math.MaxUint64 refuses new updates with ErrStorageFailure before publication (REQ-reftable-update-index).
	maxDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(maxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	maxTblBytes, err := reftable.WriteTable(object.SHA1, math.MaxUint64, math.MaxUint64, []reftable.RefRecord{{
		Name:        "refs/heads/max",
		UpdateIndex: math.MaxUint64,
		Type:        reftable.RefTypeDirect,
		ID:          c1,
	}}, nil, reftable.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	maxTblName := reftable.FormatTableName(math.MaxUint64, math.MaxUint64, 0x12345678)
	if err := os.WriteFile(filepath.Join(maxDir, maxTblName), maxTblBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	maxListBytes, err := reftable.FormatTablesList([]string{maxTblName})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(maxDir, "tables.list"), maxListBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	maxStore, err := refreftable.Open(ctx, maxDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, maxStore, reference.Update{
		Name: reference.MustNewName("refs/heads/next"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c2),
	}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Update at MaxUint64 = %v, want ErrStorageFailure", err)
	}
}

func TestPublishTableCoordinationHoldCheckedBeforeCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	owner := reference.NewStoreID()

	s, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{
		CoordinationOwner: owner,
	})
	if err != nil {
		t.Fatal(err)
	}

	c1 := testID(object.SHA1, 1)
	c2 := testID(object.SHA1, 2)
	branch := reference.MustNewName("refs/heads/main")

	// 1. Revoke CoordinationHold during PhasePrepared (and also verify pre-commit check in PublishTable):
	// Update must abort cleanly with ErrLockHeld + PhaseAborted and never commit tables.list!
	hold := &fakeCoordHold{owner: owner}
	hold.active.Store(true)
	var phases []reference.TransactionPhase
	_, uErr := s.UpdateWithLog(reference.WithCoordinationHold(ctx, hold), reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: branch,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "init"}),
		}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			phases = append(phases, ev.Phase)
			if ev.Phase == reference.PhasePrepared {
				hold.active.Store(false)
			}
			return nil
		}),
	})
	if !errors.Is(uErr, reference.ErrLockHeld) {
		t.Fatalf("Update with revoked hold err = %v, want ErrLockHeld", uErr)
	}
	if !slices.Equal(phases, []reference.TransactionPhase{
		reference.PhasePreparing,
		reference.PhasePrepared,
		reference.PhaseAborted,
	}) {
		t.Fatalf("phases = %v, want [preparing prepared aborted]", phases)
	}
	if _, lErr := s.Lookup(ctx, branch); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("Lookup after aborted PublishTable = %v, want ErrNotExist", lErr)
	}

	// 2. Also test countdown expiration right at the final pre-Commit check inside PublishTable
	// (after stageNewTableDurable), verifying staged .ref file is unlinked and tables.list is untouched!
	stepHold := &countdownCoordHold{owner: owner}
	// Update checks hold: upfront (1), PublishTable entry (2), PublishTable pre-Commit (3 -> fails!).
	stepHold.allowLeft.Store(2)
	_, uErr2 := s.UpdateWithLog(reference.WithCoordinationHold(ctx, stepHold), reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: branch,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "init"}),
		}},
	})
	if !errors.Is(uErr2, reference.ErrLockHeld) {
		t.Fatalf("Update failing at pre-Commit hold check err = %v, want ErrLockHeld", uErr2)
	}
	if got := stepHold.calls.Load(); got != 3 {
		t.Fatalf("Update CheckCoordinationHold calls = %d, want 3 (pre-Commit)", got)
	}
	if _, lErr := s.Lookup(ctx, branch); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("Lookup after pre-Commit hold refusal = %v, want ErrNotExist", lErr)
	}
	entries, rErr := os.ReadDir(stackDir)
	if rErr != nil {
		t.Fatal(rErr)
	}
	for _, de := range entries {
		if strings.HasSuffix(de.Name(), ".ref") {
			t.Fatalf("staged table %q was not cleaned up on pre-Commit hold refusal", de.Name())
		}
	}

	// 3. Seed valid history, then verify DeleteHistory with pre-Commit hold expiration leaves history untouched.
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: branch,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "one"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: branch,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(20), Message: "two"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}

	delHold := &countdownCoordHold{owner: owner}
	// DeleteHistory checks hold: upfront (1), PublishTable entry (2), PublishTable pre-Commit (3 -> fails!).
	delHold.allowLeft.Store(2)
	if _, dErr := s.DeleteHistory(reference.WithCoordinationHold(ctx, delHold), reflog.DeleteRequest{
		Name:      branch,
		RemoveAll: true,
	}); !errors.Is(dErr, reference.ErrLockHeld) {
		t.Fatalf("DeleteHistory failing at pre-Commit hold check err = %v, want ErrLockHeld", dErr)
	}
	if got := delHold.calls.Load(); got != 3 {
		t.Fatalf("DeleteHistory CheckCoordinationHold calls = %d, want 3 (pre-Commit)", got)
	}
	hist, hErr := s.History(ctx, branch)
	if hErr != nil || len(hist) != 2 {
		t.Fatalf("History after refused DeleteHistory = (%+v, %v), want 2 entries", hist, hErr)
	}
}

func TestCompanionPIDAccompaniesTablesListLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}

	opts := refreftable.DefaultOptions()
	opts.CompanionPID = 6543
	s, err := refreftable.Open(ctx, stackDir, object.SHA1, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	c1 := testID(object.SHA1, 0x11)
	c2 := testID(object.SHA1, 0x22)
	branch := reference.MustNewName("refs/heads/main")
	listPIDPath := filepath.Join(stackDir, "tables.list~pid.lock")

	// 1. Commit batch accompanies tables.list.lock with tables.list~pid.lock and removes it on commit.
	var sawCommitPID string
	_, err = s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: branch,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(c1),
		}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				raw, rErr := os.ReadFile(listPIDPath)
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
	if sawCommitPID != "pid 6543\n" {
		t.Fatalf("tables.list~pid.lock during PhasePrepared = %q, want %q", sawCommitPID, "pid 6543\n")
	}
	if _, stErr := os.Lstat(listPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("tables.list~pid.lock survived commit: %v", stErr)
	}

	// 2. Aborted batch removes tables.list~pid.lock on rollback.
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
				raw, rErr := os.ReadFile(listPIDPath)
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
	if sawRollbackPID != "pid 6543\n" {
		t.Fatalf("tables.list~pid.lock before rollback = %q, want %q", sawRollbackPID, "pid 6543\n")
	}
	if _, stErr := os.Lstat(listPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("tables.list~pid.lock survived rollback: %v", stErr)
	}
}
