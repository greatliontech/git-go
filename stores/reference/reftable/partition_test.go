package refreftable_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func initReftablePartitionStacks(t testing.TB) (sharedStack, peer1Stack, peer2Stack string) {
	t.Helper()
	base := t.TempDir()
	sharedStack = filepath.Join(base, "shared", "reftable")
	peer1Stack = filepath.Join(base, "peers", "p1", "reftable")
	peer2Stack = filepath.Join(base, "peers", "p2", "reftable")
	for _, d := range []string{sharedStack, peer1Stack, peer2Stack} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	return sharedStack, peer1Stack, peer2Stack
}

func assertReftablePanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic", label)
		}
	}()
	fn()
}

func reftablePartitionBricks(p *partition.Store) (priv, shared *refreftable.Store) {
	pSt, sSt := p.Partitions()
	priv, _ = reference.UnwrapAs[*refreftable.Store](pSt)
	shared, _ = reference.UnwrapAs[*refreftable.Store](sSt)
	return priv, shared
}

func TestOpenPartitionValidationAndZeroDefaults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sharedStack, peer1Stack, _ := initReftablePartitionStacks(t)

	assertReftablePanics(t, "OpenPartition nil ctx", func() {
		_, _ = refreftable.OpenPartition(nil, refreftable.PartitionOptions{SharedStackDir: sharedStack, Format: object.SHA1}) //nolint:staticcheck // intentional misuse test
	})

	validMain, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		SharedStackDir: sharedStack,
		Format:         object.SHA1,
		PrivateNames:   isWorktreePrivateName,
	})
	if err != nil {
		t.Fatalf("OpenPartition valid: %v", err)
	}
	assertReftablePanics(t, "OpenPeer nil ctx", func() {
		_, _ = refreftable.OpenPeer(nil, validMain, refreftable.PeerOptions{PrivateStackDir: peer1Stack}) //nolint:staticcheck // intentional misuse test
	})
	assertReftablePanics(t, "OpenPeer nil base", func() {
		_, _ = refreftable.OpenPeer(ctx, nil, refreftable.PeerOptions{PrivateStackDir: peer1Stack})
	})
	assertReftablePanics(t, "Lookup nil ctx", func() {
		_, _ = validMain.Lookup(nil, reference.MustNewName("HEAD")) //nolint:staticcheck // intentional misuse test
	})
	assertReftablePanics(t, "Each nil ctx", func() {
		_ = validMain.Each(nil, "", func(reference.Ref) error { return nil }) //nolint:staticcheck // intentional misuse test
	})
	assertReftablePanics(t, "Each nil fn", func() {
		_ = validMain.Each(ctx, "", nil)
	})
	assertReftablePanics(t, "Update nil ctx", func() {
		_, _ = validMain.Update(nil, reference.Batch{}) //nolint:staticcheck // intentional misuse test
	})

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Invalid Format -> ErrInvalidID ahead of cancellation.
	if _, err := refreftable.OpenPartition(canceledCtx, refreftable.PartitionOptions{
		SharedStackDir: sharedStack,
		Format:         object.Format(0),
	}); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("OpenPartition(invalid format) = %v, want ErrInvalidID", err)
	}

	// Invalid Reftable options -> ErrInvalidOptions ahead of cancellation and storage access.
	for _, badRt := range []refreftable.Options{
		{LockTimeout: -time.Millisecond},
		{CoordinationLockTimeout: -time.Millisecond},
		{CompactionFactor: 256},
		{Writer: reftable.WriterOptions{BlockSize: -1}},
		{Writer: reftable.WriterOptions{RestartInterval: 70000}},
	} {
		if _, err := refreftable.OpenPartition(canceledCtx, refreftable.PartitionOptions{
			SharedStackDir: filepath.Join(t.TempDir(), "missing"),
			Format:         object.SHA1,
			Reftable:       badRt,
		}); !errors.Is(err, reftable.ErrInvalidOptions) {
			t.Fatalf("OpenPartition(bad Reftable=%+v) = %v, want ErrInvalidOptions", badRt, err)
		}
	}

	// Invalid TrackedSymref / RetargetSymref -> ErrInvalidName ahead of cancellation and storage access.
	badSym := reference.RawName("HEAD\nbad")
	if _, err := refreftable.OpenPartition(canceledCtx, refreftable.PartitionOptions{
		SharedStackDir: filepath.Join(t.TempDir(), "missing"),
		Format:         object.SHA1,
		Reftable:       refreftable.Options{TrackedSymref: badSym},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("OpenPartition(bad TrackedSymref) = %v, want ErrInvalidName", err)
	}
	if _, err := refreftable.OpenPartition(canceledCtx, refreftable.PartitionOptions{
		SharedStackDir: filepath.Join(t.TempDir(), "missing"),
		Format:         object.SHA1,
		Reftable:       refreftable.Options{RetargetSymref: badSym},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("OpenPartition(bad RetargetSymref) = %v, want ErrInvalidName", err)
	}

	// Missing SharedStackDir, NUL bytes, or PrivateStackDir without PrivateNames -> ErrStorageFailure ahead of cancellation.
	for _, bad := range []refreftable.PartitionOptions{
		{SharedStackDir: "", Format: object.SHA1},
		{SharedStackDir: "bad\x00stack", Format: object.SHA1},
		{SharedStackDir: sharedStack, PrivateStackDir: "bad\x00priv", Format: object.SHA1, PrivateNames: isWorktreePrivateName},
		{SharedStackDir: sharedStack, PrivateStackDir: peer1Stack, Format: object.SHA1, PrivateNames: nil},
	} {
		if _, err := refreftable.OpenPartition(canceledCtx, bad); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("OpenPartition(%+v) = %v, want ErrStorageFailure", bad, err)
		}
	}

	// Valid options + cancelled context fail with context.Canceled BEFORE touching storage.
	if _, err := refreftable.OpenPartition(canceledCtx, refreftable.PartitionOptions{
		SharedStackDir: filepath.Join(t.TempDir(), "does-not-exist"),
		Format:         object.SHA1,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenPartition(cancelled) = %v, want context.Canceled", err)
	}

	// OpenPeer validation & cancellation.
	if _, err := refreftable.OpenPeer(canceledCtx, validMain, refreftable.PeerOptions{PrivateStackDir: filepath.Join(t.TempDir(), "missing")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenPeer(cancelled) = %v, want context.Canceled", err)
	}
	for _, badPeer := range []string{"", "bad\x00peer"} {
		if _, err := refreftable.OpenPeer(ctx, validMain, refreftable.PeerOptions{PrivateStackDir: badPeer}); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("OpenPeer(%q) = %v, want ErrStorageFailure", badPeer, err)
		}
	}

	// Reject PrivateStackDir resolving to the same physical stack as SharedStackDir
	// (including via symlinks), and verify StoreIdentity() stays pinned to open-time
	// canonical paths even if a symlink is later retargeted.
	symDir := t.TempDir()
	symSharedAlias := filepath.Join(symDir, "alias-shared")
	if err := os.Symlink(sharedStack, symSharedAlias); err != nil {
		t.Fatal(err)
	}
	for _, samePriv := range []string{sharedStack, symSharedAlias} {
		_, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
			PrivateStackDir: samePriv,
			SharedStackDir:  sharedStack,
			Format:          object.SHA1,
			PrivateNames:    isWorktreePrivateName,
		})
		var sf *reference.StorageFailureError
		if !errors.Is(err, reference.ErrStorageFailure) || !errors.As(err, &sf) || sf.Op != "open" || sf.Path != samePriv {
			t.Fatalf("OpenPartition(same stack %q) = %v, want StorageFailureError(op=open, path=%q)", samePriv, err, samePriv)
		}

		_, err = refreftable.OpenPeer(ctx, validMain, refreftable.PeerOptions{PrivateStackDir: samePriv})
		sf = nil
		if !errors.Is(err, reference.ErrStorageFailure) || !errors.As(err, &sf) || sf.Op != "open-peer" || sf.Path != samePriv {
			t.Fatalf("OpenPeer(same stack %q) = %v, want StorageFailureError(op=open-peer, path=%q)", samePriv, err, samePriv)
		}
	}

	symPeer := filepath.Join(symDir, "retarget-peer")
	if err := os.Symlink(peer1Stack, symPeer); err != nil {
		t.Fatal(err)
	}
	pinnedStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		PrivateStackDir: symPeer,
		SharedStackDir:  symSharedAlias,
		Format:          object.SHA1,
		PrivateNames:    isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	idBefore := pinnedStore.StoreIdentity()
	otherDir := filepath.Join(symDir, "other-stack")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(symPeer)
	if err := os.Symlink(otherDir, symPeer); err != nil {
		t.Fatal(err)
	}
	if got := pinnedStore.BindValidator(nil).StoreIdentity(); got != idBefore {
		t.Fatalf("StoreIdentity drifted after symlink retarget: got %#v, want %#v", got, idBefore)
	}

	// Zero defaults: no implicit PrivateNames or Validator.
	zeroStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		SharedStackDir: sharedStack,
		Format:         object.SHA1,
	})
	if err != nil {
		t.Fatalf("OpenPartition zero: %v", err)
	}
	privS, sharedS := reftablePartitionBricks(zeroStore)
	if privS != nil || sharedS == nil || sharedS.StackDir() != filepath.Clean(sharedStack) {
		t.Fatalf("unpartitioned bricks = (%v, %v)", privS, sharedS)
	}
	if _, err := refreftable.OpenPeer(ctx, zeroStore, refreftable.PeerOptions{PrivateStackDir: peer1Stack}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("OpenPeer without PrivateNames = %v, want ErrStorageFailure", err)
	}
}

func TestPartitionViewsIsolationSharingAndProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			sharedStack, peer1Stack, peer2Stack := initReftablePartitionStacks(t)
			headSym := reference.MustNewName("HEAD")

			rOpts := refreftable.DefaultOptions()
			rOpts.TrackedSymref = headSym
			rOpts.RetargetSymref = headSym

			mainStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
				SharedStackDir: sharedStack,
				Format:         format,
				Reftable:       rOpts,
				PrivateNames:   isWorktreePrivateName,
			})
			if err != nil {
				t.Fatalf("OpenPartition main: %v", err)
			}
			peer1, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{
				PrivateStackDir:   peer1Stack,
				QualifyPrivate:    func(raw string) string { return "worktrees/wt1/" + raw },
				PrivateStackLabel: "worktrees/wt1/reftable",
				SharedUnexamined:  "reftable/<merged-refs>",
			})
			if err != nil {
				t.Fatalf("OpenPeer peer1: %v", err)
			}
			peer2, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
				PrivateStackDir: peer2Stack,
				SharedStackDir:  sharedStack,
				Format:          format,
				Reftable:        rOpts,
				PrivateNames:    isWorktreePrivateName,
			})
			if err != nil {
				t.Fatalf("OpenPartition peer2: %v", err)
			}

			// 1-stack vs 2-stack stated properties (REQ-reftable-groups, REQ-reftable-list-property,
			// REQ-reftable-case-property, REQ-reftable-history-property, REQ-reftable-transition-refused).
			mainProps, ok := reference.PropertiesOf(mainStore)
			if !ok || mainProps.AtomicScope != reference.AtomicWholeStore || !mainProps.ScanSnapshot ||
				mainProps.CaseConflictsPossible || len(mainProps.RefusedTransitions) != 0 {
				t.Fatalf("mainStore PropertiesOf = (%+v, %v)", mainProps, ok)
			}
			for _, peer := range []*partition.Store{peer1, peer2} {
				pProps, ok := reference.PropertiesOf(peer)
				if !ok || pProps.AtomicScope != reference.AtomicPerStack || pProps.ScanSnapshot ||
					pProps.CaseConflictsPossible ||
					!slices.Equal(pProps.RefusedTransitions, []reference.RefusedTransition{reference.TransitionCrossStackSwap}) {
					t.Fatalf("peer PropertiesOf = (%+v, %v)", pProps, ok)
				}
				lProps := mustLogProps(t, peer).ReflogProperties()
				if lProps.Retention != reflog.RetentionSurvivesSymbolicDelete ||
					lProps.MaxRecordBytes != reftable.MaxHistoryRecordBytes ||
					lProps.TrackedSymref != headSym ||
					lProps.RetargetSymref != headSym {
					t.Fatalf("peer ReflogProperties = %+v", lProps)
				}
			}

			p1Priv, p1Shared := reftablePartitionBricks(peer1)
			_, mainShared := reftablePartitionBricks(mainStore)
			if p1Priv == nil || p1Shared == nil || mainShared == nil {
				t.Fatalf("Stores() returned nil brick: p1=(%v,%v) main=%v", p1Priv, p1Shared, mainShared)
			}
			if p1Shared.StoreIdentity() != mainShared.StoreIdentity() {
				t.Fatalf("OpenPeer shared StoreIdentity mismatch: %v vs %v", p1Shared.StoreIdentity(), mainShared.StoreIdentity())
			}

			// Newly opened store requires no HEAD.
			if _, err := mainStore.Lookup(ctx, headSym); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("empty Lookup(HEAD) = %v, want ErrNotExist", err)
			}

			idA := testID(format, 1)
			idB := testID(format, 2)
			idC := testID(format, 3)
			idShared := testID(format, 4)
			idBisectShared := testID(format, 5)
			idTag := testID(format, 6)

			if _, err := mustLogStore(t, mainStore).UpdateWithLog(ctx, reflog.Batch{
				Updates: []reflog.BatchUpdate{
					{
						Name:    headSym,
						Old:     reference.ExpectNoRef(),
						New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
						NoDeref: true,
						Log:     opt.Of(reflog.Input{Committer: testIdent(100), Message: "init main HEAD"}),
					},
					{
						Name: reference.MustNewName("refs/heads/main"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(idShared),
						Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "init branch"}),
					},
					{
						Name: reference.MustNewName("refs/bisect"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(idBisectShared),
					},
					{
						Name: reference.MustNewName("refs/tags/v1.0"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetValue(mustDirectPeeled(idTag, idShared)),
					},
					{
						Name: reference.MustNewName("refs/worktree/state"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(idA),
						Log:  opt.Of(reflog.Input{Committer: testIdent(101), Message: "main private"}),
					},
					{
						Name:    reference.MustNewName("refs/heads/follow-private"),
						Old:     reference.ExpectNoRef(),
						New:     reference.SetSymbolic(reference.MustNewName("refs/worktree/state")),
						NoDeref: true,
					},
				},
			}); err != nil {
				t.Fatalf("mainStore.UpdateWithLog: %v", err)
			}

			for _, view := range []*partition.Store{peer1, peer2} {
				if _, err := view.Lookup(ctx, headSym); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("peer view saw main HEAD: %v", err)
				}
				if _, err := view.Lookup(ctx, reference.MustNewName("refs/worktree/state")); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("peer view saw main refs/worktree/state: %v", err)
				}
				gotShared, err := view.Lookup(ctx, reference.MustNewName("refs/bisect"))
				if err != nil || gotShared.TargetID() != idBisectShared {
					t.Fatalf("peer Lookup(refs/bisect) = (%v, %v)", gotShared, err)
				}
			}

			if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
				Updates: []reflog.BatchUpdate{
					{
						Name:    headSym,
						Old:     reference.ExpectNoRef(),
						New:     reference.SetDirect(idB),
						NoDeref: true,
						Log:     opt.Of(reflog.Input{Committer: testIdent(200), Message: "peer1 detach"}),
					},
					{
						Name: reference.MustNewName("refs/worktree/state"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(idB),
						Log:  opt.Of(reflog.Input{Committer: testIdent(201), Message: "peer1 private"}),
					},
				},
			}); err != nil {
				t.Fatalf("peer1.UpdateWithLog: %v", err)
			}
			if _, err := peer2.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: reference.MustNewName("refs/worktree/state"), Old: reference.ExpectNoRef(), New: reference.SetDirect(idC)},
					{Name: reference.MustNewName("refs/rewritten/onto"), Old: reference.ExpectNoRef(), New: reference.SetDirect(idC)},
				},
			}); err != nil {
				t.Fatalf("peer2.Update: %v", err)
			}

			for _, tc := range []struct {
				name string
				view *partition.Store
				want object.ID
			}{
				{"main", mainStore, idA},
				{"peer1", peer1, idB},
				{"peer2", peer2, idC},
			} {
				res, err := reference.Resolve(ctx, tc.view, reference.MustNewName("refs/heads/follow-private"))
				if err != nil || res.ID != tc.want {
					t.Fatalf("%s Resolve(follow-private) = (%+v, %v), want %s", tc.name, res, err, tc.want)
				}
			}

			// EachPeeled merges private refs and peeled shared tags, excluding main's private refs (REQ-reftable-view-filter).
			ps, hasPeeled := reference.UnwrapAs[reference.PeeledScanner](peer1)
			if !hasPeeled {
				t.Fatalf("expected PeeledScanner on peer1")
			}
			var gotNames []string
			var gotPeeled object.ID
			var sawPeeled bool
			if err := ps.EachPeeled(ctx, "", func(r reference.Ref) error {
				gotNames = append(gotNames, r.Name)
				if r.Name == "refs/tags/v1.0" {
					gotPeeled, sawPeeled = r.Value.PeeledID()
				}
				return nil
			}); err != nil {
				t.Fatalf("EachPeeled: %v", err)
			}
			wantNames := []string{
				"HEAD",
				"refs/bisect",
				"refs/heads/follow-private",
				"refs/heads/main",
				"refs/tags/v1.0",
				"refs/worktree/state",
			}
			if !slices.Equal(gotNames, wantNames) {
				t.Fatalf("EachPeeled names = %v, want %v", gotNames, wantNames)
			}
			if !sawPeeled || gotPeeled != idShared {
				t.Fatalf("EachPeeled v1.0 peeled = (%s, %v), want (%s, true)", gotPeeled, sawPeeled, idShared)
			}

			p1Objs, err := mustObjectIndex(t, peer1).RefsForObject(ctx, idB)
			if err != nil || len(p1Objs) != 2 || p1Objs[0].String() != "HEAD" || p1Objs[1].String() != "refs/worktree/state" {
				t.Fatalf("peer1.RefsForObject(idB) = (%v, %v)", p1Objs, err)
			}
			p2Objs, err := mustObjectIndex(t, peer2).RefsForObject(ctx, idB)
			if err != nil || len(p2Objs) != 0 {
				t.Fatalf("peer2.RefsForObject(idB) = (%v, %v), want empty", p2Objs, err)
			}

			// PhysicalViewSpec exposes rawShared on partitioned views so OpenPhysicalStack inspects the full shared tables.list.
			if unpartSpec := mainStore.PhysicalViewSpec(); unpartSpec.Private != nil || unpartSpec.Shared == nil {
				t.Fatalf("mainStore PhysicalViewSpec = %+v", unpartSpec)
			}
			if defSpec := peer2.PhysicalViewSpec(); defSpec.SharedUnexamined != "<shared>" {
				t.Fatalf("peer2 default SharedUnexamined = %q, want <shared>", defSpec.SharedUnexamined)
			}
			spec := mustPhysicalViewProvider(t, peer1).PhysicalViewSpec()
			if spec.Private == nil || spec.Shared == nil ||
				spec.PrivateStackLabel != "worktrees/wt1/reftable" ||
				spec.SharedUnexamined != "reftable/<merged-refs>" ||
				spec.QualifyPrivate("HEAD") != "worktrees/wt1/HEAD" {
				t.Fatalf("peer1 PhysicalViewSpec = %+v", spec)
			}
			ri, ok := reference.UnwrapAs[reftable.PhysicalStackInspector](spec.Shared)
			if !ok {
				t.Fatalf("expected reftable.PhysicalStackInspector on spec.Shared (%T)", spec.Shared)
			}
			physSnap, err := ri.OpenPhysicalStack(ctx)
			if err != nil {
				t.Fatalf("OpenPhysicalStack(spec.Shared): %v", err)
			}
			_ = physSnap.Close()
			if len(physSnap.Tables) == 0 {
				t.Fatalf("expected non-empty physical tables on spec.Shared")
			}
		})
	}
}

func TestPartitionCrossStackOrderingTrailingSymrefLogAndRefusedSwap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sharedStack, peer1Stack, peer2Stack := initReftablePartitionStacks(t)

	owner := reference.NewStoreID()
	rOpts := refreftable.DefaultOptions()
	rOpts.CoordinationOwner = owner

	mainStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		SharedStackDir: sharedStack,
		Format:         object.SHA1,
		Reftable:       rOpts,
		PrivateNames:   isWorktreePrivateName,
	})
	if err != nil {
		t.Fatalf("OpenPartition main: %v", err)
	}
	peer1, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{PrivateStackDir: peer1Stack})
	if err != nil {
		t.Fatalf("OpenPeer peer1: %v", err)
	}

	id1 := testID(object.SHA1, 1)
	id2 := testID(object.SHA1, 2)
	id3 := testID(object.SHA1, 3)

	if _, err := peer1.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/main"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
			{Name: reference.MustNewName("HEAD"), Old: reference.ExpectNoRef(), New: reference.SetSymbolic(reference.MustNewName("refs/heads/main")), NoDeref: true},
			{Name: reference.MustNewName("refs/worktree/x"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
		},
	}); err != nil {
		t.Fatalf("initial peer1 setup: %v", err)
	}

	countTables := func(stackDir string) int {
		b, rErr := os.ReadFile(filepath.Join(stackDir, "tables.list"))
		if rErr != nil {
			t.Fatalf("read tables.list: %v", rErr)
		}
		names, pErr := reftable.ParseTablesList(b)
		if pErr != nil {
			t.Fatalf("parse tables.list: %v", pErr)
		}
		return len(names)
	}

	// 1. Private-first + trailing HEAD log publication (REQ-reftable-cross-stack, REQ-reftable-other-log-step):
	// Deleting private refs/worktree/x and creating shared refs/worktree forces private-first reference publication,
	// while updating HEAD -> shared refs/heads/main with a log publishes a trailing log-only table on private!
	privBefore := countTables(peer1Stack)
	headSym := reference.MustNewName("HEAD")
	if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headSym),
		Updates: []reflog.BatchUpdate{
			{Name: reference.MustNewName("refs/worktree"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: reference.MustNewName("refs/worktree/x"), Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: headSym, Old: reference.ExpectID(id1), New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: testIdent(500), Message: "cross-stack trailing log"})},
		},
	}); err != nil {
		t.Fatalf("private-first + trailing HEAD log batch: %v", err)
	}
	if gotDelta := countTables(peer1Stack) - privBefore; gotDelta != 2 {
		t.Fatalf("private stack table delta = %d, want 2", gotDelta)
	}
	headLogs, err := mustLogStore(t, peer1).History(ctx, headSym)
	if err != nil || len(headLogs) != 1 || headLogs[0].NewID != id2 {
		t.Fatalf("HEAD history after trailing step = (%+v, %v)", headLogs, err)
	}

	// 2. Bidirectional cross-stack swap refused before PhasePrepared with ErrNameConflict (REQ-reftable-transition-refused).
	if _, err := peer1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/bisect/x"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)}},
	}); err != nil {
		t.Fatal(err)
	}
	preparedCalled := false
	abortedCalled := false
	swapUpdates := []reference.Update{
		{Name: reference.MustNewName("refs/worktree"), Old: reference.ExpectID(id2), New: reference.Delete()},
		{Name: reference.MustNewName("refs/bisect"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id3)},
		{Name: reference.MustNewName("refs/bisect/x"), Old: reference.ExpectID(id2), New: reference.Delete()},
		{Name: reference.MustNewName("refs/worktree/x"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id3)},
	}
	_, err = peer1.Update(ctx, reference.Batch{
		Updates: swapUpdates,
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				preparedCalled = true
			}
			if ev.Phase == reference.PhaseAborted {
				abortedCalled = true
			}
			return nil
		}),
	})
	if !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("bidirectional cross-stack swap err = %v, want ErrNameConflict", err)
	}
	if preparedCalled || !abortedCalled {
		t.Fatalf("callback phases: prepared=%v aborted=%v, want false, true", preparedCalled, abortedCalled)
	}

	// Partial batch rejects conflicting creation and applies the conflict-free subset.
	pRes, err := peer1.Update(ctx, reference.Batch{Updates: swapUpdates, Partial: true})
	if err != nil {
		t.Fatalf("partial swap: %v", err)
	}
	if len(pRes.Outcomes) != 4 || pRes.Outcomes[3].Applied || !errors.Is(pRes.Outcomes[3].Kind, reference.ErrNameConflict) {
		t.Fatalf("partial swap outcomes = %+v", pRes.Outcomes)
	}

	// 3. Shared-first + trailing shared TrackedSymref log step (shared table delta = 2).
	sharedSym := reference.MustNewName("refs/Symbolic/current")
	privActive := reference.MustNewName("refs/worktree/active")
	sharedBlocking := reference.MustNewName("refs/worktree")
	privCreated := reference.MustNewName("refs/worktree/z")

	sharedSymOpts := rOpts
	sharedSymOpts.TrackedSymref = sharedSym
	peer2, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		PrivateStackDir: peer2Stack,
		SharedStackDir:  sharedStack,
		Format:          object.SHA1,
		Reftable:        sharedSymOpts,
		PrivateNames:    isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, peer2,
		reference.Update{Name: sharedSym, NoDeref: true, New: reference.SetSymbolic(privActive)},
		reference.Update{Name: sharedBlocking, New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatal(err)
	}
	sharedBefore := countTables(sharedStack)
	if _, err := mustLogStore(t, peer2).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: sharedBlocking, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: privCreated, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: privActive, Old: reference.ExpectNoRef(), New: reference.SetDirect(id3), Log: opt.Of(reflog.Input{Committer: testIdent(600), Message: "activate private"})},
		},
	}); err != nil {
		t.Fatalf("shared-first + trailing shared TrackedSymref log batch: %v", err)
	}
	if gotDelta := countTables(sharedStack) - sharedBefore; gotDelta != 2 {
		t.Fatalf("shared stack table delta = %d, want 2", gotDelta)
	}

	// 4. LockHeld on pre-existing tables.list.lock with zero wait bound & expired coordination hold.
	lockPath := filepath.Join(peer1Stack, "tables.list.lock")
	if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := peer1.Update(ctx, reference.Batch{
		LockTimeout: opt.Of(time.Duration(0)),
		Updates:     []reference.Update{{Name: reference.MustNewName("refs/worktree/locked"), New: reference.SetDirect(id1)}},
	}); !errors.Is(err, reference.ErrLockHeld) {
		_ = os.Remove(lockPath)
		t.Fatalf("Update with held tables.list.lock = %v, want ErrLockHeld", err)
	}
	_ = os.Remove(lockPath)

	expiredHold := &fakeCoordHold{owner: owner}
	if _, err := peer1.Update(reference.WithCoordinationHold(ctx, expiredHold), reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/worktree/locked"), New: reference.SetDirect(id1)}},
	}); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("Update with expired coordination hold = %v, want ErrLockHeld", err)
	}
}

func TestPartitionCrossStackTransferDeleteRewriteAndMigrate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sharedStack, peer1Stack, peer2Stack := initReftablePartitionStacks(t)

	mainStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		SharedStackDir: sharedStack,
		Format:         object.SHA1,
		Reftable:       refreftable.DefaultOptions(),
		PrivateNames:   isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	peer1, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{PrivateStackDir: peer1Stack})
	if err != nil {
		t.Fatal(err)
	}
	peer2, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{PrivateStackDir: peer2Stack})
	if err != nil {
		t.Fatal(err)
	}

	earlyID := testID(object.SHA1, 1)
	id1 := testID(object.SHA1, 2)
	id2 := testID(object.SHA1, 3)

	headName := reference.MustNewName("HEAD")
	srcShared := reference.MustNewName("refs/heads/topic")
	renamedShared := reference.MustNewName("refs/heads/topic-renamed")
	dstPriv := reference.MustNewName("refs/worktree/topic")
	dstShared := reference.MustNewName("refs/heads/restored")

	// Seed an early log entry on absent refs/worktree/topic at updateIndex 1 in peer1Stack
	// so we verify non-colliding destination history survival across cross-stack transfer!
	if err := mustLogStore(t, peer1).AppendHistory(ctx, reflog.AppendRequest{
		Name:      dstPriv,
		OldID:     reference.NullID(object.SHA1),
		NewID:     earlyID,
		Committer: testIdent(5),
		Message:   "early-private-log",
	}); err != nil {
		t.Fatal(err)
	}

	// Seed main HEAD -> refs/heads/main, peer1 HEAD -> refs/heads/topic, peer2 HEAD -> refs/heads/other.
	if _, err := mustLogStore(t, mainStore).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: headName, NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/heads/main")), Log: opt.Of(reflog.Input{Committer: testIdent(8), Message: "init main"})},
			{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(id1)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mustLogStore(t, mainStore).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{Name: srcShared, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "t1"})}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mustLogStore(t, mainStore).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{Name: srcShared, Old: reference.ExpectID(id1), New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: testIdent(20), Message: "t2"})}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{Name: headName, NoDeref: true, New: reference.SetSymbolic(srcShared), Log: opt.Of(reflog.Input{Committer: testIdent(25), Message: "checkout topic"})}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := peer2.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: headName, NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/heads/other"))}},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Shared-to-shared rename from peer1 updates only peer1's HEAD (REQ-reftable-history-transfer-head).
	if _, err := mustLogStore(t, peer1).TransferHistory(ctx, reflog.TransferRequest{
		Source:         srcShared,
		Destination:    renamedShared,
		OldSource:      reference.ExpectID(id2),
		OldDestination: reference.ExpectNoRef(),
		Committer:      testIdent(28),
		Message:        "Branch: renamed refs/heads/topic to refs/heads/topic-renamed",
		RetargetSymref: opt.Of(headName),
	}); err != nil {
		t.Fatalf("peer1 shared rename: %v", err)
	}
	if hv, err := peer1.Lookup(ctx, headName); err != nil || hv.Target() != renamedShared {
		t.Fatalf("peer1 HEAD = (%v, %v), want %s", hv, err, renamedShared)
	}
	if hv, err := mainStore.Lookup(ctx, headName); err != nil || hv.Target().String() != "refs/heads/main" {
		t.Fatalf("mainStore HEAD mutated: (%v, %v)", hv, err)
	}
	if hv, err := peer2.Lookup(ctx, headName); err != nil || hv.Target().String() != "refs/heads/other" {
		t.Fatalf("peer2 HEAD mutated: (%v, %v)", hv, err)
	}

	// 2. Cross-stack rename shared -> private (REQ-reftable-history-transfer, REQ-reftable-history-transfer-entries, REQ-reftable-history-transfer-range).
	customMsg := "  keep   exact  spaces  "
	trRes, err := mustLogStore(t, peer1).TransferHistory(ctx, reflog.TransferRequest{
		Source:          renamedShared,
		Destination:     dstPriv,
		OldSource:       reference.ExpectID(id2),
		OldDestination:  reference.ExpectNoRef(),
		Committer:       testIdent(30),
		Message:         customMsg,
		RetargetSymref:  opt.Of(headName),
		RecordLog:       true,
		RecordSymrefLog: true,
	})
	if err != nil {
		t.Fatalf("shared -> private TransferHistory: %v", err)
	}
	dstHist, err := mustLogStore(t, peer1).History(ctx, dstPriv)
	if err != nil || !slices.Equal(dstHist, trRes.Rewritten) {
		t.Fatalf("dstPriv History (%+v, %v) != trRes.Rewritten (%+v)", dstHist, err, trRes.Rewritten)
	}
	if !dstHist[0].OldID.IsNull() || dstHist[0].NewID != id2 || dstHist[0].Message != customMsg {
		t.Fatalf("dstHist[0] = %+v", dstHist[0])
	}
	if dstHist[1].OldID != id2 || !dstHist[1].NewID.IsNull() || dstHist[1].Message != customMsg {
		t.Fatalf("dstHist[1] = %+v", dstHist[1])
	}
	if dstHist[len(dstHist)-1].NewID != earlyID {
		t.Fatalf("non-colliding destination history lost: %+v", dstHist)
	}

	// 3. Reverse cross-stack rename private -> shared.
	if _, err := mustLogStore(t, peer1).TransferHistory(ctx, reflog.TransferRequest{
		Source:          dstPriv,
		Destination:     dstShared,
		OldSource:       reference.ExpectID(id2),
		OldDestination:  reference.ExpectNoRef(),
		Committer:       testIdent(40),
		Message:         "Branch: renamed refs/worktree/topic to refs/heads/restored",
		RetargetSymref:  opt.Of(headName),
		RecordLog:       true,
		RecordSymrefLog: true,
	}); err != nil {
		t.Fatalf("private -> shared TransferHistory: %v", err)
	}
	if v, err := mainStore.Lookup(ctx, dstShared); err != nil || v.TargetID() != id2 {
		t.Fatalf("mainStore Lookup(dstShared) = (%v, %v), want %s", v, err, id2)
	}

	// 4. DeleteHistory set deletion, rewrite, empty existence marker, and whole-log removal through partitioned view.
	privLogRef := reference.MustNewName("refs/worktree/hist")
	if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{Name: privLogRef, New: reference.SetDirect(earlyID), Log: opt.Of(reflog.Input{Committer: testIdent(50), Message: "h1"})}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{Name: privLogRef, Old: reference.ExpectID(earlyID), New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(51), Message: "h2"})}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{Name: privLogRef, Old: reference.ExpectID(id1), New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: testIdent(52), Message: "h3"})}},
	}); err != nil {
		t.Fatal(err)
	}
	// Delete middle entry (ordinal 1) with Rewrite: newest entry's OldID rewrites to earlyID, oldest retains its original OldID.
	curHist, err := mustLogStore(t, peer1).History(ctx, privLogRef)
	if err != nil || len(curHist) != 3 {
		t.Fatalf("History before rewrite = (%+v, %v)", curHist, err)
	}
	if _, err := mustLogStore(t, peer1).DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            privLogRef,
		Ordinals:        []int{1},
		ExpectedHistory: reflog.ExpectEntries(curHist),
		Rewrite:         true,
	}); err != nil {
		t.Fatalf("DeleteHistory(Rewrite): %v", err)
	}
	rewritten, err := mustLogStore(t, peer1).History(ctx, privLogRef)
	if err != nil || len(rewritten) != 2 || rewritten[0].OldID != earlyID || !rewritten[1].OldID.IsNull() {
		t.Fatalf("rewritten history = (%+v, %v)", rewritten, err)
	}
	// Delete remaining entries via Ordinals without RemoveAll -> retains existence marker (HasHistory == true, History == empty).
	if _, err := mustLogStore(t, peer1).DeleteHistory(ctx, reflog.DeleteRequest{
		Name:            privLogRef,
		Ordinals:        []int{0, 1},
		ExpectedHistory: reflog.ExpectEntries(rewritten),
	}); err != nil {
		t.Fatalf("DeleteHistory(empty retained): %v", err)
	}
	if has, err := mustLogStore(t, peer1).HasHistory(ctx, privLogRef); err != nil || !has {
		t.Fatalf("HasHistory after emptying without RemoveAll = (%v, %v), want (true, nil)", has, err)
	}
	if entries, err := mustLogStore(t, peer1).History(ctx, privLogRef); err != nil || len(entries) != 0 {
		t.Fatalf("History on existence marker = (%+v, %v), want empty", entries, err)
	}
	// RemoveAll tombstones the existence marker -> HasHistory == false.
	if _, err := mustLogStore(t, peer1).DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      privLogRef,
		RemoveAll: true,
	}); err != nil {
		t.Fatalf("DeleteHistory(RemoveAll): %v", err)
	}
	if has, err := mustLogStore(t, peer1).HasHistory(ctx, privLogRef); err != nil || has {
		t.Fatalf("HasHistory after RemoveAll = (%v, %v), want (false, nil)", has, err)
	}

	// 5. Self-migration refusal across duplicate, symlinked, unwrapped, and peer handles.
	symDir := t.TempDir()
	symShared := filepath.Join(symDir, "sym-shared")
	symPeer1 := filepath.Join(symDir, "sym-peer1")
	if err := os.Symlink(sharedStack, symShared); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(peer1Stack, symPeer1); err != nil {
		t.Fatal(err)
	}
	symPeerStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		PrivateStackDir: symPeer1,
		SharedStackDir:  symShared,
		Format:          object.SHA1,
		Reftable:        refreftable.DefaultOptions(),
		PrivateNames:    isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	beforeList, err := os.ReadFile(filepath.Join(sharedStack, "tables.list"))
	if err != nil {
		t.Fatal(err)
	}
	_, unwrappedShared := reftablePartitionBricks(mainStore)
	for _, tc := range []struct {
		name string
		src  reference.Store
		dst  reference.Store
	}{
		{"peer-to-symlink-peer", peer1, symPeerStore},
		{"main-to-peer", mainStore, peer1},
		{"main-to-unwrapped-shared", mainStore, unwrappedShared},
	} {
		if err := reflog.Migrate(ctx, tc.src, tc.dst, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrMigrationRefused) {
			t.Fatalf("Migrate(%s) = %v, want ErrMigrationRefused", tc.name, err)
		}
		afterList, rErr := os.ReadFile(filepath.Join(sharedStack, "tables.list"))
		if rErr != nil || !bytes.Equal(beforeList, afterList) {
			t.Fatalf("tables.list mutated after refused Migrate(%s)", tc.name)
		}
	}
	memDest, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	if err := reflog.Migrate(ctx, peer1, memDest, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate(peer1 -> memDest): %v", err)
	}

	// 6. Concurrent Update and TransferHistory with privateStackDir < sharedStackDir.
	cBase := t.TempDir()
	privStack := filepath.Join(cBase, "aaa-priv", "reftable")
	shStack := filepath.Join(cBase, "zzz-shared", "reftable")
	for _, d := range []string{privStack, shStack} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	waitBound := 2 * time.Second
	cOpts := refreftable.DefaultOptions()
	cOpts.LockTimeout = waitBound
	cOpts.CoordinationLockTimeout = waitBound
	pOpts := refreftable.PartitionOptions{
		PrivateStackDir: privStack,
		SharedStackDir:  shStack,
		Format:          object.SHA1,
		Reftable:        cOpts,
		PrivateNames:    isWorktreePrivateName,
	}
	wtA, err := refreftable.OpenPartition(ctx, pOpts)
	if err != nil {
		t.Fatal(err)
	}
	wtB, err := refreftable.OpenPartition(ctx, pOpts)
	if err != nil {
		t.Fatal(err)
	}
	b1 := reference.MustNewName("refs/heads/b1")
	b2 := reference.MustNewName("refs/heads/b2")
	if _, err := mustLogStore(t, wtA).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: b1, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(1), Message: "init"})},
			{Name: headName, NoDeref: true, New: reference.SetSymbolic(b1), Log: opt.Of(reflog.Input{Committer: testIdent(1), Message: "head"})},
		},
	}); err != nil {
		t.Fatal(err)
	}
	wtBLog := mustLogStore(t, wtB)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 10 {
			cid := id1
			if i%2 == 1 {
				cid = id2
			}
			_, _ = wtA.Update(ctx, reference.Batch{
				LockTimeout: opt.Of(waitBound),
				Updates: []reference.Update{
					{Name: headName, NoDeref: true, New: reference.SetSymbolic(b1)},
					{Name: reference.MustNewName("refs/heads/extra"), New: reference.SetDirect(cid)},
				},
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 10 {
			src, dst := b1, b2
			if i%2 == 1 {
				src, dst = b2, b1
			}
			_, _ = wtBLog.TransferHistory(ctx, reflog.TransferRequest{
				Source:      src,
				Destination: dst,
				Committer:   testIdent(int64(10 + i)),
				LockTimeout: opt.Of(waitBound),
			})
		}
	}()
	wg.Wait()
}

func TestPartitionValidatorRawStoreAndMultiTenantNamespace(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-architecture-compose",
		"REQ-reference-namespace-prefix",
		"REQ-reference-namespace-isolation",
	)
	ctx := context.Background()
	sharedStack, peer1Stack, peer2Stack := initReftablePartitionStacks(t)

	excludeHidden := func(n reference.Name) bool {
		return strings.HasPrefix(n.String(), "refs/hidden/")
	}
	strictV := testPolicyValidator{}
	rOpts := refreftable.DefaultOptions()
	rOpts.ExcludeNames = excludeHidden
	rOpts.Validator = strictV

	mainStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		SharedStackDir: sharedStack,
		Format:         object.SHA1,
		Reftable:       rOpts,
		PrivateNames:   isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	peer1, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{PrivateStackDir: peer1Stack})
	if err != nil {
		t.Fatal(err)
	}

	id1 := testID(object.SHA1, 1)
	id2 := testID(object.SHA1, 2)
	id3 := testID(object.SHA1, 3)
	badSyntax := reference.MustNewName("refs/custom/bad..name")
	hiddenRef := reference.MustNewName("refs/hidden/secret")
	nonMember := reference.MustNewName("meta/x")
	privRef := reference.MustNewName("refs/worktree/raw-priv")

	for _, rejected := range []reference.Name{badSyntax, hiddenRef, nonMember} {
		if _, err := peer1.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: rejected, New: reference.SetDirect(id1)}},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("peer1 Update(%s) = %v, want ErrInvalidName", rejected, err)
		}
	}

	rawMain := mainStore.RawStore().(*partition.Store)
	rawPeer1 := peer1.RawStore().(*partition.Store)
	if rawMain.Validator() != nil || rawPeer1.Validator() != nil {
		t.Fatalf("RawStore Validator() not cleared")
	}
	if err := reference.Apply(ctx, rawPeer1,
		reference.Update{Name: badSyntax, New: reference.SetDirect(id1)},
		reference.Update{Name: hiddenRef, New: reference.SetDirect(id2)},
		reference.Update{Name: nonMember, New: reference.SetDirect(id3)},
		reference.Update{Name: privRef, New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatalf("rawPeer1 Apply: %v", err)
	}
	if _, err := peer1.Lookup(ctx, hiddenRef); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("peer1 Lookup(hiddenRef) = %v, want ErrNotExist", err)
	}
	for _, sharedName := range []reference.Name{badSyntax, hiddenRef, nonMember} {
		if _, err := rawMain.Lookup(ctx, sharedName); err != nil {
			t.Fatalf("rawMain.Lookup(%s) = %v, want visible", sharedName, err)
		}
	}
	if _, err := rawMain.Lookup(ctx, privRef); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("rawMain leaked peer1 private ref: %v", err)
	}
	// Verify structural WithPartitionFilter remains enforced directly on rawPeer1's shared brick across RawStore().
	mainPrivRef := reference.MustNewName("ORIG_HEAD")
	if _, err := mustLogStore(t, rawMain).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainPrivRef,
			New:  reference.SetDirect(id2),
			Log:  opt.Of(reflog.Input{Committer: testIdent(300), Message: "main-only private"}),
		}},
	}); err != nil {
		t.Fatalf("rawMain UpdateWithLog(ORIG_HEAD): %v", err)
	}
	_, rawPeerSharedBrick := reftablePartitionBricks(rawPeer1)
	if _, err := rawPeerSharedBrick.Lookup(ctx, mainPrivRef); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("rawPeerSharedBrick.Lookup(ORIG_HEAD) = %v, want ErrNotExist", err)
	}
	if has, err := rawPeerSharedBrick.HasHistory(ctx, mainPrivRef); err != nil || has {
		t.Fatalf("rawPeerSharedBrick.HasHistory(ORIG_HEAD) = (%v, %v), want (false, nil)", has, err)
	}
	if hNames, err := rawPeerSharedBrick.HistoryNames(ctx); err != nil || slices.Contains(hNames, mainPrivRef) {
		t.Fatalf("rawPeerSharedBrick.HistoryNames leaked ORIG_HEAD: (%v, %v)", hNames, err)
	}

	if unbound := peer1.WithValidator(nil).(*partition.Store); unbound.Validator() != nil {
		t.Fatalf("WithValidator(nil) Validator() = %v", unbound.Validator())
	}

	// Multi-tenant namespace.Wrap across partitioned reftable views and peer views.
	nsShared, nsPeer1, nsPeer2 := initReftablePartitionStacks(t)
	nsMain, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		SharedStackDir: nsShared,
		Format:         object.SHA1,
		Reftable:       refreftable.DefaultOptions(),
		PrivateNames:   isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	pView1, err := refreftable.OpenPeer(ctx, nsMain, refreftable.PeerOptions{PrivateStackDir: nsPeer1})
	if err != nil {
		t.Fatal(err)
	}
	pView2, err := refreftable.OpenPeer(ctx, nsMain, refreftable.PeerOptions{PrivateStackDir: nsPeer2})
	if err != nil {
		t.Fatal(err)
	}
	_ = peer2Stack

	tenantA := reference.WrapValidator(namespace.Wrap(nsMain, namespace.MustNewPrefix("refs/namespaces/acme")), strictV)
	tenantB := reference.WrapValidator(namespace.Wrap(nsMain, namespace.MustNewPrefix("refs/namespaces/beta")), strictV)
	tenantC := reference.WrapValidator(namespace.Wrap(nsMain, namespace.MustNewPrefix("refs/namespaces/gamma")), strictV)

	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	devRef := reference.MustNewName("refs/heads/dev")

	if err := reflog.Apply(ctx, tenantA,
		reflog.BatchUpdate{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
		reflog.BatchUpdate{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(100), Message: "init a"})},
	); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Apply(ctx, tenantB,
		reflog.BatchUpdate{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
		reflog.BatchUpdate{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: testIdent(101), Message: "init b"})},
	); err != nil {
		t.Fatal(err)
	}

	hsA := mustLogStore(t, tenantA)
	if _, err := hsA.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headRef),
		Updates: []reflog.BatchUpdate{{
			Name: headRef,
			Old:  reference.ExpectID(id1),
			New:  reference.SetDirect(id3),
			Log:  opt.Of(reflog.Input{Committer: testIdent(102), Message: "commit a2"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if resB, err := reference.Resolve(ctx, tenantB, headRef); err != nil || resB.ID != id2 {
		t.Fatalf("Resolve(tenantB, HEAD) = (%+v, %v), want %s", resB, err, id2)
	}
	if _, err := hsA.TransferHistory(ctx, reflog.TransferRequest{
		Source:         mainRef,
		Destination:    devRef,
		OldSource:      reference.ExpectID(id3),
		OldDestination: reference.ExpectNoRef(),
		Committer:      testIdent(103),
		Message:        "Branch: renamed refs/heads/main to refs/heads/dev",
		RetargetSymref: opt.Of(headRef),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Migrate(ctx, tenantA, tenantC, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate(tenantA -> tenantC): %v", err)
	}
	if resC, err := reference.Resolve(ctx, tenantC, headRef); err != nil || resC.Name != devRef || resC.ID != id3 {
		t.Fatalf("Resolve(tenantC, HEAD) = (%+v, %v)", resC, err)
	}

	nsP1Same := namespace.Wrap(pView1, namespace.MustNewPrefix("refs/namespaces/shared-ns"))
	nsP2Same := namespace.Wrap(pView2, namespace.MustNewPrefix("refs/namespaces/shared-ns"))
	nsP2Other := namespace.Wrap(pView2, namespace.MustNewPrefix("refs/namespaces/other-ns"))
	if err := reflog.Migrate(ctx, nsP1Same, nsP2Same, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate across peers on same shared namespace = %v, want ErrMigrationRefused", err)
	}
	if err := reference.Apply(ctx, nsP1Same, reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)}); err != nil {
		t.Fatal(err)
	}
	if err := reflog.Migrate(ctx, nsP1Same, nsP2Other, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate across peers on disjoint shared namespaces = %v, want nil", err)
	}
}

func TestPartitionRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		sharedStack, peer1Stack, peer2Stack := initReftablePartitionStacks(t)
		mainStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
			SharedStackDir: sharedStack,
			Format:         object.SHA1,
			Reftable:       refreftable.DefaultOptions(),
			PrivateNames:   isWorktreePrivateName,
		})
		if err != nil {
			rt.Fatal(err)
		}
		peer1, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{PrivateStackDir: peer1Stack})
		if err != nil {
			rt.Fatal(err)
		}
		peer2, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{PrivateStackDir: peer2Stack})
		if err != nil {
			rt.Fatal(err)
		}

		views := []*partition.Store{mainStore, peer1, peer2}
		privShadows := []map[string]reference.Value{{}, {}, {}}
		sharedShadow := make(map[string]reference.Value)

		names := []string{
			"HEAD",
			"ORIG_HEAD",
			"refs/worktree/a",
			"refs/bisect/bad",
			"refs/heads/main",
			"refs/heads/topic",
			"refs/tags/v1",
		}
		steps := rapid.IntRange(1, 14).Draw(rt, "steps")
		for range steps {
			vIdx := rapid.IntRange(0, len(views)-1).Draw(rt, "view")
			nameStr := rapid.SampledFrom(names).Draw(rt, "name")
			name := reference.MustNewName(nameStr)
			del := rapid.Bool().Draw(rt, "del")
			seed := rapid.ByteRange(1, 9).Draw(rt, "seed")
			val := reference.SetDirect(testID(object.SHA1, seed)).Value()

			var upd reference.Update
			if del {
				upd = reference.Update{Name: name, Old: reference.ExpectAny(), New: reference.Delete(), NoDeref: true}
			} else {
				upd = reference.Update{Name: name, Old: reference.ExpectAny(), New: reference.SetValue(val), NoDeref: true}
			}
			if _, err := views[vIdx].Update(ctx, reference.Batch{Updates: []reference.Update{upd}}); err != nil {
				rt.Fatalf("Update(%s) failed: %v", nameStr, err)
			}
			if isWorktreePrivateName(name) {
				if del {
					delete(privShadows[vIdx], nameStr)
				} else {
					privShadows[vIdx][nameStr] = val
				}
			} else {
				if del {
					delete(sharedShadow, nameStr)
				} else {
					sharedShadow[nameStr] = val
				}
			}
		}

		for vIdx, view := range views {
			expected := make(map[string]reference.Value)
			for k, v := range sharedShadow {
				expected[k] = v
			}
			for k, v := range privShadows[vIdx] {
				expected[k] = v
			}
			keys := make(map[string]struct{})
			var prev string
			if err := view.Each(ctx, "", func(r reference.Ref) error {
				if prev != "" && !(prev < r.Name) {
					rt.Fatalf("view %d Each out of order: %q >= %q", vIdx, prev, r.Name)
				}
				prev = r.Name
				keys[r.Name] = struct{}{}
				want, ok := expected[r.Name]
				if !ok || r.Value != want {
					rt.Fatalf("view %d Each(%s) = %v, want (%v, %v)", vIdx, r.Name, r.Value, want, ok)
				}
				return nil
			}); err != nil {
				rt.Fatal(err)
			}
			if len(keys) != len(expected) {
				rt.Fatalf("view %d Each count = %d, want %d", vIdx, len(keys), len(expected))
			}
			if p, d, bad := reference.FindPrefixConflict(keys); bad {
				rt.Fatalf("view %d holds prefix conflict %q vs %q", vIdx, p, d)
			}
		}
	})
}
