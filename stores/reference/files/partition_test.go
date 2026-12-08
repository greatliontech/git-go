package reffiles_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func filesPartitionBricks(p *partition.Store) (priv, shared *reffiles.Store) {
	pSt, sSt := p.Partitions()
	priv, _ = reference.UnwrapAs[*reffiles.Store](pSt)
	shared, _ = reference.UnwrapAs[*reffiles.Store](sSt)
	return priv, shared
}

func initFilesPartitionDirs(t testing.TB) (sharedDir, peer1Dir, peer2Dir string) {
	t.Helper()
	base := t.TempDir()
	sharedDir = filepath.Join(base, "shared")
	peer1Dir = filepath.Join(base, "peers", "p1")
	peer2Dir = filepath.Join(base, "peers", "p2")
	for _, d := range []string{sharedDir, peer1Dir, peer2Dir} {
		if err := os.MkdirAll(filepath.Join(d, "refs"), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	return sharedDir, peer1Dir, peer2Dir
}

func assertFilesPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic", label)
		}
	}()
	fn()
}

func TestOpenPartitionValidationAndZeroDefaults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sharedDir, peer1Dir, _ := initFilesPartitionDirs(t)

	assertFilesPanics(t, "OpenPartition nil ctx", func() {
		_, _ = reffiles.OpenPartition(nil, reffiles.PartitionOptions{SharedDir: sharedDir, Format: object.SHA1}) //nolint:staticcheck // intentional misuse test
	})

	validMain, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		SharedDir:    sharedDir,
		Format:       object.SHA1,
		PrivateNames: isWorktreePrivateName,
	})
	if err != nil {
		t.Fatalf("OpenPartition valid: %v", err)
	}
	assertFilesPanics(t, "OpenPeer nil ctx", func() {
		_, _ = reffiles.OpenPeer(nil, validMain, reffiles.PeerOptions{PrivateDir: peer1Dir}) //nolint:staticcheck // intentional misuse test
	})
	assertFilesPanics(t, "OpenPeer nil base", func() {
		_, _ = reffiles.OpenPeer(ctx, nil, reffiles.PeerOptions{PrivateDir: peer1Dir})
	})
	assertFilesPanics(t, "Lookup nil ctx", func() {
		_, _ = validMain.Lookup(nil, reference.MustNewName("HEAD")) //nolint:staticcheck // intentional misuse test
	})
	assertFilesPanics(t, "Each nil ctx", func() {
		_ = validMain.Each(nil, "", func(reference.Ref) error { return nil }) //nolint:staticcheck // intentional misuse test
	})
	assertFilesPanics(t, "Each nil fn", func() {
		_ = validMain.Each(ctx, "", nil)
	})
	assertFilesPanics(t, "Update nil ctx", func() {
		_, _ = validMain.Update(nil, reference.Batch{}) //nolint:staticcheck // intentional misuse test
	})

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Invalid Format -> ErrInvalidID ahead of cancellation.
	if _, err := reffiles.OpenPartition(canceledCtx, reffiles.PartitionOptions{
		SharedDir: sharedDir,
		Format:    object.Format(0),
	}); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("OpenPartition(invalid format) = %v, want ErrInvalidID", err)
	}

	// Invalid TrackedSymref / RetargetSymref -> ErrInvalidName ahead of cancellation and storage checks.
	badLF := reference.RawName("HEAD\nbad")
	unsafeSym := reference.RawName("../escape")
	for _, sym := range []reference.Name{badLF, unsafeSym} {
		if _, err := reffiles.OpenPartition(canceledCtx, reffiles.PartitionOptions{
			SharedDir: filepath.Join(t.TempDir(), "missing"),
			Format:    object.SHA1,
			Files:     reffiles.Options{TrackedSymref: sym},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("OpenPartition(TrackedSymref=%q) = %v, want ErrInvalidName", sym, err)
		}
		if _, err := reffiles.OpenPartition(canceledCtx, reffiles.PartitionOptions{
			SharedDir: filepath.Join(t.TempDir(), "missing"),
			Format:    object.SHA1,
			Files:     reffiles.Options{RetargetSymref: sym},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("OpenPartition(RetargetSymref=%q) = %v, want ErrInvalidName", sym, err)
		}
	}

	// Invalid timeouts, CaseSensitivity, SharedDir, NUL bytes, and PrivateDir without PrivateNames -> ErrStorageFailure ahead of cancellation.
	for _, bad := range []reffiles.PartitionOptions{
		{SharedDir: "", Format: object.SHA1},
		{SharedDir: "bad\x00dir", Format: object.SHA1},
		{SharedDir: sharedDir, PrivateDir: "bad\x00priv", Format: object.SHA1, PrivateNames: isWorktreePrivateName},
		{SharedDir: sharedDir, PrivateDir: peer1Dir, Format: object.SHA1, PrivateNames: nil},
		{SharedDir: sharedDir, Format: object.SHA1, Files: reffiles.Options{LooseLockTimeout: -time.Millisecond}},
		{SharedDir: sharedDir, Format: object.SHA1, Files: reffiles.Options{PackedLockTimeout: -time.Millisecond}},
		{SharedDir: sharedDir, Format: object.SHA1, Files: reffiles.Options{CoordinationLockTimeout: -time.Millisecond}},
		{SharedDir: sharedDir, Format: object.SHA1, Files: reffiles.Options{CaseSensitivity: reffiles.CaseSensitivity(99)}},
	} {
		if _, err := reffiles.OpenPartition(canceledCtx, bad); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("OpenPartition(%+v) = %v, want ErrStorageFailure", bad, err)
		}
	}

	// Valid options with already-cancelled context fail with context.Canceled BEFORE touching storage.
	missingShared := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := reffiles.OpenPartition(canceledCtx, reffiles.PartitionOptions{
		SharedDir: missingShared,
		Format:    object.SHA1,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenPartition(cancelled) = %v, want context.Canceled", err)
	}

	// OpenPeer validation & cancellation.
	if _, err := reffiles.OpenPeer(canceledCtx, validMain, reffiles.PeerOptions{PrivateDir: filepath.Join(t.TempDir(), "missing")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenPeer(cancelled) = %v, want context.Canceled", err)
	}
	for _, badPeerDir := range []string{"", "bad\x00peer"} {
		if _, err := reffiles.OpenPeer(ctx, validMain, reffiles.PeerOptions{PrivateDir: badPeerDir}); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("OpenPeer(%q) = %v, want ErrStorageFailure", badPeerDir, err)
		}
	}

	// Reject PrivateDir resolving to the same physical directory as SharedDir
	// (including via symlinks), and verify StoreIdentity() stays pinned to open-time
	// canonical paths even if a symlink is later retargeted.
	symDir := t.TempDir()
	symSharedAlias := filepath.Join(symDir, "alias-shared")
	if err := os.Symlink(sharedDir, symSharedAlias); err != nil {
		t.Fatal(err)
	}
	for _, samePriv := range []string{sharedDir, symSharedAlias} {
		_, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			PrivateDir:   samePriv,
			SharedDir:    sharedDir,
			Format:       object.SHA1,
			PrivateNames: isWorktreePrivateName,
		})
		var sf *reference.StorageFailureError
		if !errors.Is(err, reference.ErrStorageFailure) || !errors.As(err, &sf) || sf.Op != "open" || sf.Path != samePriv {
			t.Fatalf("OpenPartition(same dir %q) = %v, want StorageFailureError(op=open, path=%q)", samePriv, err, samePriv)
		}

		_, err = reffiles.OpenPeer(ctx, validMain, reffiles.PeerOptions{PrivateDir: samePriv})
		sf = nil
		if !errors.Is(err, reference.ErrStorageFailure) || !errors.As(err, &sf) || sf.Op != "open-peer" || sf.Path != samePriv {
			t.Fatalf("OpenPeer(same dir %q) = %v, want StorageFailureError(op=open-peer, path=%q)", samePriv, err, samePriv)
		}
	}

	symPeer := filepath.Join(symDir, "retarget-peer")
	if err := os.Symlink(peer1Dir, symPeer); err != nil {
		t.Fatal(err)
	}
	pinnedStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		PrivateDir:   symPeer,
		SharedDir:    symSharedAlias,
		Format:       object.SHA1,
		PrivateNames: isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	idBefore := pinnedStore.StoreIdentity()
	otherDir := filepath.Join(symDir, "other-dir")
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

	// Zero defaults: no implicit .git IgnorePath or PrivateNames (Design Law 7).
	zeroStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		SharedDir: sharedDir,
		Format:    object.SHA1,
	})
	if err != nil {
		t.Fatalf("OpenPartition zero: %v", err)
	}
	privS, sharedS := filesPartitionBricks(zeroStore)
	if privS != nil || sharedS == nil || sharedS.RootDir() != filepath.Clean(sharedDir) {
		t.Fatalf("unpartitioned bricks = (%v, %v), want (nil, non-nil)", privS, sharedS)
	}
	if _, err := reffiles.OpenPeer(ctx, zeroStore, reffiles.PeerOptions{PrivateDir: peer1Dir}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("OpenPeer without PrivateNames = %v, want ErrStorageFailure", err)
	}
	id1 := oid(t, object.SHA1, '1')
	cfgRef := reference.MustNewName("config")
	if err := reference.Apply(ctx, zeroStore, reference.Update{Name: cfgRef, New: reference.SetDirect(id1)}); err != nil {
		t.Fatalf("zero-default OpenPartition unexpectedly blocked 'config': %v", err)
	}
	if v, err := zeroStore.Lookup(ctx, cfgRef); err != nil || v.TargetID() != id1 {
		t.Fatalf("Lookup(config) on zero-default store = (%v, %v), want %s", v, err, id1)
	}
}

func TestPartitionViewsIsolationSharingAndProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			sharedDir, peer1Dir, peer2Dir := initFilesPartitionDirs(t)
			headSym := reference.MustNewName("HEAD")

			fOpts := reffiles.DefaultOptions()
			fOpts.TrackedSymref = headSym
			fOpts.RetargetSymref = headSym

			mainStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
				SharedDir:    sharedDir,
				Format:       format,
				Files:        fOpts,
				PrivateNames: isWorktreePrivateName,
			})
			if err != nil {
				t.Fatalf("OpenPartition main: %v", err)
			}
			peer1, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{
				PrivateDir:       peer1Dir,
				QualifyPrivate:   func(raw string) string { return "peers/p1/" + raw },
				SharedUnexamined: "<common>",
			})
			if err != nil {
				t.Fatalf("OpenPeer peer1: %v", err)
			}
			peer2, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
				PrivateDir:   peer2Dir,
				SharedDir:    sharedDir,
				Format:       format,
				Files:        fOpts,
				PrivateNames: isWorktreePrivateName,
			})
			if err != nil {
				t.Fatalf("OpenPartition peer2: %v", err)
			}

			// Verify stated StoreProperties and ReflogProperties across unpartitioned and peer views.
			for _, view := range []*partition.Store{mainStore, peer1, peer2} {
				props, ok := reference.PropertiesOf(view)
				if !ok || props.AtomicScope != reference.AtomicPerRef || props.ScanSnapshot || len(props.RefusedTransitions) != 0 {
					t.Fatalf("PropertiesOf = (%+v, %v)", props, ok)
				}
				lProps := mustLogProps(t, view).ReflogProperties()
				if lProps.Retention != reflog.RetentionDeletedOnRefDelete ||
					lProps.MaxEntryBytes != reflog.MaxHistoryEntryBytes ||
					lProps.TrackedSymref != headSym ||
					lProps.RetargetSymref != headSym {
					t.Fatalf("ReflogProperties = %+v", lProps)
				}
			}

			// OpenPeer and direct OpenPartition share the underlying shared brick's
			// coordination and packed-refs cache, while every private brick disables
			// packed-refs (REQ-reference-files-private-loose).
			p1Priv, p1Shared := filesPartitionBricks(peer1)
			p2Priv, p2Shared := filesPartitionBricks(peer2)
			_, mainShared := filesPartitionBricks(mainStore)
			if p1Priv == nil || p1Shared == nil || p2Priv == nil || p2Shared == nil || mainShared == nil {
				t.Fatalf("Stores() returned nil brick: p1=(%v,%v) p2=(%v,%v) main=%v", p1Priv, p1Shared, p2Priv, p2Shared, mainShared)
			}
			if p1Shared.StoreIdentity() != mainShared.StoreIdentity() {
				t.Fatalf("OpenPeer shared StoreIdentity mismatch: %v vs %v", p1Shared.StoreIdentity(), mainShared.StoreIdentity())
			}
			if p1Priv.ReflogProperties().TrackedSymref.IsZero() || !p1Shared.ReflogProperties().TrackedSymref.IsZero() {
				t.Fatalf("peer1 brick ReflogProperties mismatch: priv=%+v shared=%+v", p1Priv.ReflogProperties(), p1Shared.ReflogProperties())
			}
			if p2Priv.ReflogProperties().TrackedSymref.IsZero() || !p2Shared.ReflogProperties().TrackedSymref.IsZero() {
				t.Fatalf("peer2 brick ReflogProperties mismatch: priv=%+v shared=%+v", p2Priv.ReflogProperties(), p2Shared.ReflogProperties())
			}
			for _, tc := range []struct {
				label string
				brick *reffiles.Store
			}{
				{label: "peer1", brick: p1Priv},
				{label: "peer2", brick: p2Priv},
			} {
				if _, err := tc.brick.PackRefs(ctx, reffiles.PackOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
					t.Fatalf("%s private brick PackRefs = %v, want ErrCapabilityUnavailable", tc.label, err)
				}
				if _, err := tc.brick.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
					t.Fatalf("%s private brick MeasurePackRefs = %v, want ErrCapabilityUnavailable", tc.label, err)
				}
			}

			// Newly opened store requires no HEAD.
			if _, err := mainStore.Lookup(ctx, headSym); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("empty Lookup(HEAD) = %v, want ErrNotExist", err)
			}

			idA := oid(t, format, '1')
			idB := oid(t, format, '2')
			idC := oid(t, format, '3')
			idShared := oid(t, format, '4')
			idBisectShared := oid(t, format, '5')
			idTag := oid(t, format, '6')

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

			// Inject peeled tag + packed private line into SharedDir/packed-refs and stray packed-refs in peer1Dir
			// to prove REQ-reference-files-packed-private-read and REQ-reference-files-private-loose.
			packedContent := "# pack-refs with: peeled fully-peeled sorted \n" +
				idShared.String() + " refs/heads/main\n" +
				idTag.String() + " refs/tags/v1.0\n" +
				"^" + idShared.String() + "\n" +
				idA.String() + " refs/worktree/from-packed\n"
			if err := os.WriteFile(filepath.Join(sharedDir, "packed-refs"), []byte(packedContent), 0o644); err != nil {
				t.Fatalf("write packed-refs: %v", err)
			}
			strayLocalPacked := "# pack-refs with: peeled fully-peeled sorted \n" +
				idA.String() + " refs/worktree/stray-local-packed\n"
			if err := os.WriteFile(filepath.Join(peer1Dir, "packed-refs"), []byte(strayLocalPacked), 0o644); err != nil {
				t.Fatalf("write stray peer1 packed-refs: %v", err)
			}

			for _, view := range []*partition.Store{peer1, peer2} {
				if _, err := view.Lookup(ctx, headSym); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("peer view saw main HEAD: %v", err)
				}
				if _, err := view.Lookup(ctx, reference.MustNewName("refs/worktree/state")); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("peer view saw main refs/worktree/state: %v", err)
				}
				if _, err := view.Lookup(ctx, reference.MustNewName("refs/worktree/from-packed")); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("peer view leaked shared packed private ref: %v", err)
				}
				gotShared, err := view.Lookup(ctx, reference.MustNewName("refs/bisect"))
				if err != nil || gotShared.TargetID() != idBisectShared {
					t.Fatalf("peer Lookup(refs/bisect) = (%v, %v)", gotShared, err)
				}
			}
			if _, err := peer1.Lookup(ctx, reference.MustNewName("refs/worktree/stray-local-packed")); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("peer1 read stray local packed-refs: %v", err)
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
					{
						Name: reference.MustNewName("refs/worktree/state"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(idC),
					},
					{
						Name: reference.MustNewName("refs/rewritten/onto"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(idC),
					},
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

			// EachPeeled merges private refs and peeled shared tags in unsigned-byte order.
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

			histNames, err := mustLogStore(t, peer1).HistoryNames(ctx)
			if err != nil {
				t.Fatalf("peer1.HistoryNames: %v", err)
			}
			var gotHist []string
			for _, n := range histNames {
				gotHist = append(gotHist, n.String())
			}
			if !slices.Equal(gotHist, []string{"HEAD", "refs/heads/main", "refs/worktree/state"}) {
				t.Fatalf("peer1.HistoryNames = %v", gotHist)
			}
		})
	}
}

func TestPartitionCrossViewTransitionsDualSymrefLogAndPhysicalSpec(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sharedDir, peer1Dir, peer2Dir := initFilesPartitionDirs(t)

	mainStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		SharedDir:    sharedDir,
		Format:       object.SHA1,
		Files:        reffiles.DefaultOptions(),
		PrivateNames: isWorktreePrivateName,
	})
	if err != nil {
		t.Fatalf("OpenPartition main: %v", err)
	}
	peer1, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{
		PrivateDir:       peer1Dir,
		QualifyPrivate:   func(raw string) string { return "worktrees/wt1/" + raw },
		SharedUnexamined: "<common>",
	})
	if err != nil {
		t.Fatalf("OpenPeer peer1: %v", err)
	}
	peerDefaultSpec, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{
		PrivateDir: peer2Dir,
	})
	if err != nil {
		t.Fatalf("OpenPeer peerDefaultSpec: %v", err)
	}

	id1 := oid(t, object.SHA1, '1')
	id2 := oid(t, object.SHA1, '2')
	id3 := oid(t, object.SHA1, '3')

	if _, err := peer1.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/main"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
			{Name: reference.MustNewName("refs/worktree"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
			{Name: reference.MustNewName("HEAD"), Old: reference.ExpectNoRef(), New: reference.SetSymbolic(reference.MustNewName("refs/heads/main")), NoDeref: true},
		},
	}); err != nil {
		t.Fatalf("setup peer1: %v", err)
	}

	// Cross-view prefix conflict check.
	if _, err := peer1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/worktree/x"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(id2),
		}},
	}); !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("expected ErrNameConflict across shared/private files bricks, got %v", err)
	}

	// One-batch cross-view D/F swap: delete shared refs/worktree + create private refs/worktree/x.
	if _, err := peer1.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/worktree/x"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: reference.MustNewName("refs/worktree"), Old: reference.ExpectID(id1), New: reference.Delete()},
		},
	}); err != nil {
		t.Fatalf("cross-view D/F swap: %v", err)
	}

	// Dual-log across SharedDir and PrivateDir via TrackedSymref, plus rollback on obstructed PrivateDir/logs/HEAD.
	headName := reference.MustNewName("HEAD")
	headMsg := "commit via peer HEAD"
	if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headName),
		Updates: []reflog.BatchUpdate{{
			Name: headName,
			Old:  reference.ExpectID(id1),
			New:  reference.SetDirect(id2),
			Log: opt.Of(reflog.Input{
				Committer:     testIdent(300),
				Message:       "branch msg",
				SymrefMessage: opt.Of(headMsg),
			}),
		}},
	}); err != nil {
		t.Fatalf("peer1 HEAD deref update: %v", err)
	}
	branchHist, err := mustLogStore(t, peer1).History(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || len(branchHist) != 1 || branchHist[0].Message != "branch msg" {
		t.Fatalf("shared branch history = (%+v, %v)", branchHist, err)
	}
	headHist, err := mustLogStore(t, peer1).History(ctx, headName)
	if err != nil || len(headHist) != 1 || headHist[0].Message != headMsg {
		t.Fatalf("peer1 HEAD history = (%+v, %v)", headHist, err)
	}

	wtHeadLog := filepath.Join(peer1Dir, "logs", "HEAD")
	if err := os.Remove(wtHeadLog); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtHeadLog, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtHeadLog, ".DS_Store"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headName),
		Updates: []reflog.BatchUpdate{{
			Name: headName,
			Old:  reference.ExpectID(id2),
			New:  reference.SetDirect(id3),
			Log:  opt.Of(reflog.Input{Committer: testIdent(400), Message: "must roll back"}),
		}},
	}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("obstructed peer HEAD log err = %v, want ErrStorageFailure", err)
	}
	curMain, err := peer1.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || curMain.TargetID() != id2 {
		t.Fatalf("shared branch not rolled back: (%v, %v)", curMain, err)
	}

	// Main private refs/bisect/bad blocks peer shared refs/bisect with ErrStorageFailure without deleting main's log.
	bisectBad := reference.MustNewName("refs/bisect/bad")
	bisectShared := reference.MustNewName("refs/bisect")
	if _, err := mustLogStore(t, mainStore).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: bisectBad,
			New:  reference.SetDirect(id1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(410), Message: "main bisect"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := peer1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: bisectShared, New: reference.SetDirect(id2)}},
	}); !errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("peer1 create refs/bisect over main bisect/bad = %v, want ErrStorageFailure", err)
	}
	if has, err := mustLogStore(t, mainStore).HasHistory(ctx, bisectBad); err != nil || !has {
		t.Fatalf("mainStore.HasHistory(refs/bisect/bad) = (%v, %v), want (true, nil)", has, err)
	}

	// PhysicalViewSpec on unpartitioned, custom-qualified peer, and default-label peer.
	if unpartSpec := mainStore.PhysicalViewSpec(); unpartSpec.Private != nil || unpartSpec.Shared == nil {
		t.Fatalf("mainStore PhysicalViewSpec = %+v", unpartSpec)
	}
	if defSpec := peerDefaultSpec.PhysicalViewSpec(); defSpec.SharedUnexamined != "<shared>" {
		t.Fatalf("default SharedUnexamined = %q, want <shared>", defSpec.SharedUnexamined)
	}
	spec := mustPhysicalViewProvider(t, peer1).PhysicalViewSpec()
	if spec.Private == nil || spec.Shared == nil || spec.QualifyPrivate == nil || spec.SharedUnexamined != "<common>" {
		t.Fatalf("peer1 PhysicalViewSpec = %+v", spec)
	}
	if gotQ := spec.QualifyPrivate("HEAD"); gotQ != "worktrees/wt1/HEAD" {
		t.Fatalf("QualifyPrivate(HEAD) = %q, want worktrees/wt1/HEAD", gotQ)
	}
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
	sharedDir, peer1Dir, peer2Dir := initFilesPartitionDirs(t)

	if err := os.WriteFile(filepath.Join(sharedDir, "config"), []byte("cfg\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	excludeHidden := func(n reference.Name) bool {
		return strings.HasPrefix(n.String(), "refs/hidden/")
	}
	fOpts := reffiles.DefaultOptions()
	fOpts.IgnorePath = func(rel string, _ bool) bool { return isGitDirMetadataPath(rel) }
	fOpts.MemberFilter = testIsGitDirMember
	fOpts.ExcludeNames = excludeHidden
	fOpts.Validator = testDefaultValidator{}

	mainStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		SharedDir:    sharedDir,
		Format:       object.SHA1,
		Files:        fOpts,
		PrivateNames: isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	peer1, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{PrivateDir: peer1Dir})
	if err != nil {
		t.Fatal(err)
	}

	id1 := oid(t, object.SHA1, '1')
	id2 := oid(t, object.SHA1, '2')
	id3 := oid(t, object.SHA1, '3')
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

	// RawStore clears Validator, ExcludeNames, and MemberFilter while preserving IgnorePath and PrivateNames!
	rawMain := mainStore.RawStore().(*partition.Store)
	rawPeer1 := peer1.RawStore().(*partition.Store)
	if rawMain.Validator() != nil || rawPeer1.Validator() != nil {
		t.Fatalf("RawStore Validator not cleared: main=%v peer1=%v", rawMain.Validator(), rawPeer1.Validator())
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
	if _, err := peer1.Lookup(ctx, nonMember); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("peer1 Lookup(meta/x) = %v, want ErrInvalidName", err)
	}
	if _, err := rawPeer1.Lookup(ctx, reference.MustNewName("config")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("rawPeer1 Lookup(config) = %v, want IgnorePath ErrInvalidName", err)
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
	_, rawPeerSharedBrick := filesPartitionBricks(rawPeer1)
	if _, err := rawPeerSharedBrick.Lookup(ctx, mainPrivRef); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("rawPeerSharedBrick.Lookup(ORIG_HEAD) = %v, want ErrNotExist", err)
	}
	if has, err := rawPeerSharedBrick.HasHistory(ctx, mainPrivRef); err != nil || has {
		t.Fatalf("rawPeerSharedBrick.HasHistory(ORIG_HEAD) = (%v, %v), want (false, nil)", has, err)
	}
	if hNames, err := rawPeerSharedBrick.HistoryNames(ctx); err != nil || slices.Contains(hNames, mainPrivRef) {
		t.Fatalf("rawPeerSharedBrick.HistoryNames leaked ORIG_HEAD: (%v, %v)", hNames, err)
	}
	if err := reference.Apply(ctx, rawMain, reference.Update{Name: mainPrivRef, New: reference.Delete()}); err != nil {
		t.Fatal(err)
	}
	// Clean raw entries so strict validator views stay clean below.
	if err := reference.Apply(ctx, rawPeer1,
		reference.Update{Name: badSyntax, New: reference.Delete()},
		reference.Update{Name: hiddenRef, New: reference.Delete()},
		reference.Update{Name: nonMember, New: reference.Delete()},
		reference.Update{Name: privRef, New: reference.Delete()},
	); err != nil {
		t.Fatal(err)
	}

	// WithValidator / BindValidator re-binds both bricks and rawShared.
	unboundPeer := peer1.WithValidator(nil).(*partition.Store)
	if unboundPeer.Validator() != nil {
		t.Fatalf("WithValidator(nil) Validator() = %v", unboundPeer.Validator())
	}

	// StoreIdentity & StoreRegions refuse self-migration across duplicate, symlinked, unwrapped, and peer handles.
	symRoot := t.TempDir()
	symShared := filepath.Join(symRoot, "sym-shared")
	symPeer1 := filepath.Join(symRoot, "sym-peer1")
	if err := os.Symlink(sharedDir, symShared); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(peer1Dir, symPeer1); err != nil {
		t.Fatal(err)
	}
	symPart, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		PrivateDir:   symPeer1,
		SharedDir:    symShared,
		Format:       object.SHA1,
		Files:        reffiles.DefaultOptions(),
		PrivateNames: isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, unwrappedShared := filesPartitionBricks(mainStore)
	for _, tc := range []struct {
		name string
		src  reference.Store
		dst  reference.Store
	}{
		{"peer-to-symlink-peer", peer1, symPart},
		{"main-to-peer", mainStore, peer1},
		{"main-to-unwrapped-shared", mainStore, unwrappedShared},
	} {
		if err := reflog.Migrate(ctx, tc.src, tc.dst, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrMigrationRefused) {
			t.Fatalf("Migrate(%s) = %v, want ErrMigrationRefused", tc.name, err)
		}
	}
	memDest, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	if err := reflog.Migrate(ctx, mainStore, memDest, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate(mainStore -> memDest): %v", err)
	}

	// Multi-tenant namespace.Wrap across partitioned files views and peer views.
	nsSharedDir, nsPeer1Dir, nsPeer2Dir := initFilesPartitionDirs(t)
	nsMain, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		SharedDir:    nsSharedDir,
		Format:       object.SHA1,
		Files:        reffiles.DefaultOptions(),
		PrivateNames: isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	nsPeer1, err := reffiles.OpenPeer(ctx, nsMain, reffiles.PeerOptions{PrivateDir: nsPeer1Dir})
	if err != nil {
		t.Fatal(err)
	}
	nsPeer2, err := reffiles.OpenPeer(ctx, nsMain, reffiles.PeerOptions{PrivateDir: nsPeer2Dir})
	if err != nil {
		t.Fatal(err)
	}
	_ = peer2Dir

	strictV := testDefaultValidator{}
	rawTenantA := namespace.Wrap(nsMain, namespace.MustNewPrefix("refs/namespaces/acme"))
	tenantA := reference.WrapValidator(rawTenantA, strictV)
	tenantB := reference.WrapValidator(namespace.Wrap(nsMain, namespace.MustNewPrefix("refs/namespaces/beta")), strictV)
	tenantC := reference.WrapValidator(namespace.Wrap(nsMain, namespace.MustNewPrefix("refs/namespaces/gamma")), strictV)

	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	devRef := reference.MustNewName("refs/heads/dev")

	if err := reflog.Apply(ctx, tenantA,
		reflog.BatchUpdate{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
		reflog.BatchUpdate{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(100), Message: "init a"})},
	); err != nil {
		t.Fatalf("tenantA Apply: %v", err)
	}
	if err := reflog.Apply(ctx, tenantB,
		reflog.BatchUpdate{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
		reflog.BatchUpdate{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: testIdent(101), Message: "init b"})},
	); err != nil {
		t.Fatalf("tenantB Apply: %v", err)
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
		t.Fatalf("tenantA UpdateWithLog: %v", err)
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
		t.Fatalf("tenantA TransferHistory: %v", err)
	}
	if err := reflog.Migrate(ctx, tenantA, tenantC, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate(tenantA -> tenantC): %v", err)
	}
	if resC, err := reference.Resolve(ctx, tenantC, headRef); err != nil || resC.Name != devRef || resC.ID != id3 {
		t.Fatalf("Resolve(tenantC, HEAD) = (%+v, %v)", resC, err)
	}

	// Peer views wrapped in the same shared namespace refuse migration; disjoint shared namespaces succeed.
	nsP1Same := namespace.Wrap(nsPeer1, namespace.MustNewPrefix("refs/namespaces/shared-ns"))
	nsP2Same := namespace.Wrap(nsPeer2, namespace.MustNewPrefix("refs/namespaces/shared-ns"))
	nsP2Other := namespace.Wrap(nsPeer2, namespace.MustNewPrefix("refs/namespaces/other-ns"))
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

func TestPartitionCrossViewTransferRecoveryAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("cross-view transfer and peer HEAD retargeting isolation", func(t *testing.T) {
		t.Parallel()
		sharedDir, peer1Dir, peer2Dir := initFilesPartitionDirs(t)
		mainStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			SharedDir:    sharedDir,
			Format:       object.SHA1,
			Files:        reffiles.DefaultOptions(),
			PrivateNames: isWorktreePrivateName,
		})
		if err != nil {
			t.Fatal(err)
		}
		peer1, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{PrivateDir: peer1Dir})
		if err != nil {
			t.Fatal(err)
		}
		peer2, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{PrivateDir: peer2Dir})
		if err != nil {
			t.Fatal(err)
		}

		id1 := oid(t, object.SHA1, '1')
		id2 := oid(t, object.SHA1, '2')
		headSym := reference.MustNewName("HEAD")
		srcShared := reference.MustNewName("refs/heads/topic")
		renamedShared := reference.MustNewName("refs/heads/renamed")
		dstPriv := reference.MustNewName("refs/worktree/topic")
		restoredShared := reference.MustNewName("refs/heads/restored")

		if _, err := mustLogStore(t, mainStore).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: headSym, NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/heads/main")), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "init main"})},
				{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(id1)},
				{Name: srcShared, New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: testIdent(11), Message: "create topic"})},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name:    headSym,
				NoDeref: true,
				New:     reference.SetSymbolic(srcShared),
				Log:     opt.Of(reflog.Input{Committer: testIdent(12), Message: "checkout topic"}),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := peer2.Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name:    headSym,
				NoDeref: true,
				New:     reference.SetSymbolic(reference.MustNewName("refs/heads/other")),
			}},
		}); err != nil {
			t.Fatal(err)
		}

		// Rename shared branch from peer1: only peer1's HEAD retargets (REQ-reference-files-history-transfer-head).
		if _, err := mustLogStore(t, peer1).TransferHistory(ctx, reflog.TransferRequest{
			Source:         srcShared,
			Destination:    renamedShared,
			OldSource:      reference.ExpectID(id2),
			OldDestination: reference.ExpectNoRef(),
			Committer:      testIdent(20),
			Message:        "Branch: renamed refs/heads/topic to refs/heads/renamed",
			RetargetSymref: opt.Of(headSym),
		}); err != nil {
			t.Fatalf("peer1 shared rename: %v", err)
		}
		if hv, err := peer1.Lookup(ctx, headSym); err != nil || hv.Target() != renamedShared {
			t.Fatalf("peer1 HEAD = (%v, %v), want %s", hv, err, renamedShared)
		}
		if hv, err := mainStore.Lookup(ctx, headSym); err != nil || hv.Target().String() != "refs/heads/main" {
			t.Fatalf("mainStore HEAD mutated: (%v, %v)", hv, err)
		}
		if hv, err := peer2.Lookup(ctx, headSym); err != nil || hv.Target().String() != "refs/heads/other" {
			t.Fatalf("peer2 HEAD mutated: (%v, %v)", hv, err)
		}

		// Cross-brick rename shared -> private -> shared!
		customMsg := "  keep   exact  spaces  "
		if _, err := mustLogStore(t, peer1).TransferHistory(ctx, reflog.TransferRequest{
			Source:          renamedShared,
			Destination:     dstPriv,
			OldSource:       reference.ExpectID(id2),
			OldDestination:  reference.ExpectNoRef(),
			Committer:       testIdent(30),
			Message:         customMsg,
			RetargetSymref:  opt.Of(headSym),
			RecordLog:       true,
			RecordSymrefLog: true,
		}); err != nil {
			t.Fatalf("shared -> private TransferHistory: %v", err)
		}
		if _, err := mainStore.Lookup(ctx, dstPriv); !errors.Is(err, reference.ErrNotExist) {
			t.Fatalf("mainStore unexpectedly saw peer1 private dstPriv: %v", err)
		}
		if hv, err := peer1.Lookup(ctx, headSym); err != nil || hv.Target() != dstPriv {
			t.Fatalf("peer1 HEAD after cross-brick rename = (%v, %v)", hv, err)
		}
		if _, err := mustLogStore(t, peer1).TransferHistory(ctx, reflog.TransferRequest{
			Source:          dstPriv,
			Destination:     restoredShared,
			OldSource:       reference.ExpectID(id2),
			OldDestination:  reference.ExpectNoRef(),
			Committer:       testIdent(40),
			Message:         "restore to shared",
			RetargetSymref:  opt.Of(headSym),
			RecordLog:       true,
			RecordSymrefLog: true,
		}); err != nil {
			t.Fatalf("private -> shared TransferHistory: %v", err)
		}
		if v, err := mainStore.Lookup(ctx, restoredShared); err != nil || v.TargetID() != id2 {
			t.Fatalf("mainStore Lookup(restoredShared) = (%v, %v), want %s", v, err, id2)
		}

		// Broken private destination precedence: ExpectNoRef -> ErrAlreadyExists; ExpectAny Copy overwrites.
		brokenPriv := reference.MustNewName("refs/worktree/broken")
		brokenPath := filepath.Join(peer1Dir, "refs", "worktree", "broken")
		if err := os.MkdirAll(filepath.Dir(brokenPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(brokenPath, []byte("corrupt-oid\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := mustLogStore(t, peer1).TransferHistory(ctx, reflog.TransferRequest{
			Source:         restoredShared,
			Destination:    brokenPriv,
			OldSource:      reference.ExpectID(id2),
			OldDestination: reference.ExpectNoRef(),
			Committer:      testIdent(50),
		}); !errors.Is(err, reference.ErrAlreadyExists) {
			t.Fatalf("TransferHistory onto broken ref with ExpectNoRef = %v, want ErrAlreadyExists", err)
		}
		if _, err := mustLogStore(t, peer1).TransferHistory(ctx, reflog.TransferRequest{
			Source:         restoredShared,
			Destination:    brokenPriv,
			OldSource:      reference.ExpectID(id2),
			OldDestination: reference.Expectation{},
			Copy:           true,
			Committer:      testIdent(55),
		}); err != nil {
			t.Fatalf("TransferHistory Copy onto broken ref: %v", err)
		}
	})

	t.Run("peer creating shared refs/bisect over loose or packed-only main private bisect/bad fails with ErrStorageFailure and preserves main reflog", func(t *testing.T) {
		t.Parallel()
		sharedDir, peer1Dir, _ := initFilesPartitionDirs(t)
		mainStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			SharedDir:    sharedDir,
			Format:       object.SHA1,
			Files:        reffiles.DefaultOptions(),
			PrivateNames: isWorktreePrivateName,
		})
		if err != nil {
			t.Fatal(err)
		}
		peer1, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{PrivateDir: peer1Dir})
		if err != nil {
			t.Fatal(err)
		}

		id1 := oid(t, object.SHA1, '1')
		id2 := oid(t, object.SHA1, '2')
		bisectBad := reference.MustNewName("refs/bisect/bad")
		bisectShared := reference.MustNewName("refs/bisect")
		if _, err := mustLogStore(t, mainStore).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: bisectBad,
				New:  reference.SetDirect(id1),
				Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "bisect start"}),
			}},
		}); err != nil {
			t.Fatal(err)
		}

		// Loose main-private ref under sharedDir/refs/bisect/bad must fail with ErrStorageFailure
		// rather than leaking a NameConflictError for a ref invisible in peer1.
		if _, err := peer1.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: bisectShared, New: reference.SetDirect(id2)}},
		}); !errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, reference.ErrNameConflict) {
			t.Fatalf("peer1 create refs/bisect over loose main bisect/bad = %v, want ErrStorageFailure without ErrNameConflict", err)
		}

		// Even when sharedDir/refs/bisect/bad is only in packed-refs + sharedDir/logs/refs/bisect/bad,
		// peer1 creating shared refs/bisect must fail with ErrStorageFailure and NOT delete mainStore's live reflog!
		packedPayload := id1.String() + " refs/bisect/bad\n"
		if err := os.WriteFile(filepath.Join(sharedDir, "packed-refs"), []byte(packedPayload), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(sharedDir, "refs", "bisect", "bad")); err != nil {
			t.Fatal(err)
		}
		if _, err := peer1.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: bisectShared, New: reference.SetDirect(id2)}},
		}); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("peer1 create refs/bisect over packed-only main bisect/bad log = %v, want ErrStorageFailure", err)
		}
		if has, err := mustLogStore(t, mainStore).HasHistory(ctx, bisectBad); err != nil || !has {
			t.Fatalf("mainStore.HasHistory(refs/bisect/bad) = (%v, %v), want (true, nil)", has, err)
		}
	})

	t.Run("BindValidator preserves BindPeerPair across shared Expire temporary discovery peer prefix-conflict refusal and roll-forward", func(t *testing.T) {
		t.Parallel()
		sharedDir, peer1Dir, _ := initFilesPartitionDirs(t)
		for _, d := range []string{sharedDir, peer1Dir} {
			if err := os.MkdirAll(filepath.Join(d, "logs", "refs"), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		mainView, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			SharedDir:    sharedDir,
			Format:       object.SHA1,
			Files:        reffiles.DefaultOptions(),
			PrivateNames: isWorktreePrivateName,
		})
		if err != nil {
			t.Fatal(err)
		}
		wtRaw, err := reffiles.OpenPeer(ctx, mainView, reffiles.PeerOptions{PrivateDir: peer1Dir})
		if err != nil {
			t.Fatal(err)
		}
		wt := wtRaw.BindValidator(testDefaultValidator{})

		id1 := oid(t, object.SHA1, '6')
		id2 := oid(t, object.SHA1, '9')
		mainBranch := reference.MustNewName("refs/heads/main")
		privOther := reference.MustNewName("refs/worktree/other")
		crashSrc := reference.MustNewName("refs/worktree/sub")
		crashDst := reference.MustNewName("refs/worktree")

		if _, err := mustLogStore(t, wt).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: mainBranch, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "main"})},
				{Name: privOther, New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: testIdent(11), Message: "other"})},
			},
		}); err != nil {
			t.Fatal(err)
		}

		line, err := reflog.FormatLogEntry(object.SHA1, crashDst, reflog.Entry{
			OldID:     reference.NullID(object.SHA1),
			NewID:     id1,
			Committer: testIdent(12),
			Message:   "captured",
		})
		if err != nil {
			t.Fatal(err)
		}
		tempPath := filepath.Join(peer1Dir, "logs", "refs", ".tmp-renamed-log-peercheck")
		envBody := fmt.Sprintf(
			"# git-go-transfer v1\nformat sha1\nmode rename\nprefix_conflict true\nsource %s\ndestination %s\ntip %s\nhad_source_log true\n---\n%s",
			crashSrc, crashDst, id1, string(line),
		)
		if err := os.WriteFile(tempPath, []byte(envBody), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Expire on sharedBrick discovers the temporary in privBrick and refuses
		// roll-forward into sharedBrick because refs/worktree/other exists in privBrick.
		_, sharedBrick := filesPartitionBricks(wt)
		expRes, expErr := sharedBrick.Expire(ctx, reffiles.ExpireOptions{
			Name:          mainBranch,
			CutoffSeconds: 0,
		})
		if !errors.Is(expErr, reference.ErrNameConflict) {
			t.Fatalf("Expire with peer prefix conflict err = %v, want ErrNameConflict", expErr)
		}
		if !slices.Contains(expRes.Cleanup.RetainedTemporaries, ".tmp-renamed-log-peercheck") {
			t.Fatalf("RetainedTemporaries = %v, want .tmp-renamed-log-peercheck", expRes.Cleanup.RetainedTemporaries)
		}
		if _, lErr := wt.Lookup(ctx, crashDst); !errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("conflicting destination %s installed despite peer descendant: %v", crashDst, lErr)
		}

		// 2. Once refs/worktree/other is removed, predicate DeleteHistory on a shared
		// branch cleans privBrick's temporary and rolls refs/worktree forward into sharedBrick.
		if _, err := wt.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: privOther, Old: reference.ExpectID(id2), New: reference.Delete()},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, dErr := mustLogStore(t, wt).DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      mainBranch,
			Predicate: func(int, reflog.Entry) bool { return false },
		}); dErr != nil {
			t.Fatalf("predicate DeleteHistory after conflict cleared: %v", dErr)
		}
		if got, lErr := wt.Lookup(ctx, crashDst); lErr != nil || got.TargetID() != id1 {
			t.Fatalf("rolled-forward %s = (%v, %v), want %s", crashDst, got, lErr, id1)
		}
		if hist, hErr := mustLogStore(t, wt).History(ctx, crashDst); hErr != nil || len(hist) != 1 || hist[0].Message != "captured" {
			t.Fatalf("rolled-forward history = (%+v, %v)", hist, hErr)
		}
		if _, stErr := os.Lstat(tempPath); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf("temporary still present after cross-brick roll-forward: %v", stErr)
		}
	})

	t.Run("cross-brick temporary recovery and multi-peer source_root isolation", func(t *testing.T) {
		t.Parallel()
		sharedDir, peer1Dir, peer2Dir := initFilesPartitionDirs(t)
		owner := reference.NewStoreID()
		fOpts := reffiles.DefaultOptions()
		fOpts.CoordinationOwner = owner

		mainView, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			SharedDir:    sharedDir,
			Format:       object.SHA1,
			Files:        fOpts,
			PrivateNames: isWorktreePrivateName,
		})
		if err != nil {
			t.Fatal(err)
		}
		peer1, err := reffiles.OpenPeer(ctx, mainView, reffiles.PeerOptions{PrivateDir: peer1Dir})
		if err != nil {
			t.Fatal(err)
		}
		peer2, err := reffiles.OpenPeer(ctx, mainView, reffiles.PeerOptions{PrivateDir: peer2Dir})
		if err != nil {
			t.Fatal(err)
		}

		id1 := oid(t, object.SHA1, '7')
		id2 := oid(t, object.SHA1, '8')
		mainBranch := reference.MustNewName("refs/heads/main")
		privSub := reference.MustNewName("refs/worktree/sub")
		sharedPrefixDst := reference.MustNewName("refs/worktree")

		if _, err := mustLogStore(t, mainView).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{Name: mainBranch, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(1), Message: "main"})}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mustLogStore(t, peer1).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{Name: privSub, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(2), Message: "peer1-init"})}},
		}); err != nil {
			t.Fatal(err)
		}

		// Stage A: Pre-source-delete abort (allowLeft = 2).
		// Verify mainView/peer2 DeleteHistory does not falsely roll forward into sharedDir,
		// ExtraRoots protects id1, and peer1 DeleteHistory reclaims the temporary without
		// rolling forward while privSub still holds the captured entries.
		holdA := &stepCoordHold{owner: owner}
		holdA.allowLeft.Store(2)
		if _, trErr := mustLogStore(t, peer1).TransferHistory(reference.WithCoordinationHold(ctx, holdA), reflog.TransferRequest{
			Source:         privSub,
			Destination:    sharedPrefixDst,
			OldSource:      reference.ExpectID(id1),
			OldDestination: reference.ExpectNoRef(),
			Committer:      testIdent(3),
		}); !errors.Is(trErr, reference.ErrLockHeld) {
			t.Fatalf("peer1 pre-delete aborted transfer err = %v, want ErrLockHeld", trErr)
		}
		if _, dErr := mustLogStore(t, mainView).DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      mainBranch,
			Predicate: func(int, reflog.Entry) bool { return false },
		}); dErr != nil {
			t.Fatalf("mainView DeleteHistory: %v", dErr)
		}
		if _, dErr := mustLogStore(t, peer2).DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      mainBranch,
			Predicate: func(int, reflog.Entry) bool { return false },
		}); dErr != nil {
			t.Fatalf("peer2 DeleteHistory: %v", dErr)
		}
		if _, lErr := mainView.Lookup(ctx, sharedPrefixDst); !errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("false roll-forward into sharedDir from mainView/peer2: %v", lErr)
		}
		roots, rErr := mustExtraRoots(t, mainView).ExtraRoots(ctx)
		if rErr != nil || !slices.Contains(roots, id1) {
			t.Fatalf("ExtraRoots on retained pre-delete cross-brick temp = (%v, %v), want %s protected", roots, rErr, id1)
		}
		if _, dErr := mustLogStore(t, peer1).DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      mainBranch,
			Predicate: func(int, reflog.Entry) bool { return false },
		}); dErr != nil {
			t.Fatalf("peer1 pre-delete DeleteHistory cleanup: %v", dErr)
		}
		if entries, _ := os.ReadDir(filepath.Join(sharedDir, "logs", "refs")); hasTransferTemp(entries) {
			t.Fatalf("expected peer1 cleanup to reclaim pre-delete cross-brick temp in sharedDir")
		}
		if _, lErr := mainView.Lookup(ctx, sharedPrefixDst); !errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("peer1 falsely rolled forward pre-delete temp while privSub still existed: %v", lErr)
		}

		// Stage B: Post-source-delete abort (allowLeft = 3).
		if err := mustLogStore(t, peer1).AppendHistory(ctx, reflog.AppendRequest{
			Name:      privSub,
			OldID:     id1,
			NewID:     id1,
			Committer: testIdent(4),
			Message:   "peer1-only",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mustLogStore(t, peer2).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{Name: privSub, New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: testIdent(2), Message: "peer1-init"})}},
		}); err != nil {
			t.Fatal(err)
		}

		holdB := &stepCoordHold{owner: owner}
		holdB.allowLeft.Store(3)
		if _, trErr := mustLogStore(t, peer1).TransferHistory(reference.WithCoordinationHold(ctx, holdB), reflog.TransferRequest{
			Source:         privSub,
			Destination:    sharedPrefixDst,
			OldSource:      reference.ExpectID(id1),
			OldDestination: reference.ExpectNoRef(),
			Committer:      testIdent(5),
		}); !errors.Is(trErr, reference.ErrLockHeld) {
			t.Fatalf("peer1 post-delete aborted transfer err = %v, want ErrLockHeld", trErr)
		}
		roots, rErr = mustExtraRoots(t, mainView).ExtraRoots(ctx)
		if rErr != nil || !slices.Contains(roots, id1) {
			t.Fatalf("ExtraRoots = (%v, %v), want %s protected", roots, rErr, id1)
		}
		if _, dErr := mustLogStore(t, peer2).DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      mainBranch,
			Predicate: func(int, reflog.Entry) bool { return false },
		}); dErr != nil {
			t.Fatalf("peer2 DeleteHistory: %v", dErr)
		}
		if entries, _ := os.ReadDir(filepath.Join(sharedDir, "logs", "refs")); !hasTransferTemp(entries) {
			t.Fatalf("peer2 destroyed peer1's cross-brick temporary!")
		}
		if _, lErr := mainView.Lookup(ctx, sharedPrefixDst); !errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("peer2 rolled forward peer1's cross-brick temporary without peer1 coordination: %v", lErr)
		}
		if _, dErr := mustLogStore(t, peer1).DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      mainBranch,
			Predicate: func(int, reflog.Entry) bool { return false },
		}); dErr != nil {
			t.Fatalf("peer1 roll-forward cleanup: %v", dErr)
		}
		if got, lErr := mainView.Lookup(ctx, sharedPrefixDst); lErr != nil || got.TargetID() != id1 {
			t.Fatalf("rolled-forward %s = (%v, %v), want %s", sharedPrefixDst, got, lErr, id1)
		}
		if hist, hErr := mustLogStore(t, mainView).History(ctx, sharedPrefixDst); hErr != nil || len(hist) != 2 || hist[0].Message != "peer1-only" {
			t.Fatalf("peer1 rolled-forward history = (%+v, %v), want 2 entries with peer1-only", hist, hErr)
		}
		if entries, _ := os.ReadDir(filepath.Join(sharedDir, "logs", "refs")); hasTransferTemp(entries) {
			t.Fatalf("temporary still present after peer1 roll-forward")
		}
	})

	t.Run("concurrent Update and TransferHistory with privateDir < sharedDir", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		privDir := filepath.Join(base, "aaa-priv")
		sharedDir := filepath.Join(base, "zzz-shared")
		for _, d := range []string{privDir, sharedDir} {
			if err := os.MkdirAll(filepath.Join(d, "refs"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		waitBound := 2 * time.Second
		fOpts := reffiles.DefaultOptions()
		fOpts.LooseLockTimeout = waitBound
		fOpts.PackedLockTimeout = waitBound
		fOpts.CoordinationLockTimeout = waitBound

		pOpts := reffiles.PartitionOptions{
			PrivateDir:   privDir,
			SharedDir:    sharedDir,
			Format:       object.SHA1,
			Files:        fOpts,
			PrivateNames: isWorktreePrivateName,
		}
		wtA, err := reffiles.OpenPartition(ctx, pOpts)
		if err != nil {
			t.Fatal(err)
		}
		wtB, err := reffiles.OpenPartition(ctx, pOpts)
		if err != nil {
			t.Fatal(err)
		}

		id1 := oid(t, object.SHA1, '5')
		id2 := oid(t, object.SHA1, '6')
		b1 := reference.MustNewName("refs/heads/b1")
		b2 := reference.MustNewName("refs/heads/b2")
		head := reference.MustNewName("HEAD")

		if _, err := mustLogStore(t, wtA).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: b1, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: testIdent(1), Message: "init"})},
				{Name: head, NoDeref: true, New: reference.SetSymbolic(b1), Log: opt.Of(reflog.Input{Committer: testIdent(1), Message: "head"})},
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
						{Name: head, NoDeref: true, New: reference.SetSymbolic(b1)},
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
	})
}

func TestPartitionRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		sharedDir, peer1Dir, peer2Dir := initFilesPartitionDirs(t)
		mainStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			SharedDir:    sharedDir,
			Format:       object.SHA1,
			Files:        reffiles.DefaultOptions(),
			PrivateNames: isWorktreePrivateName,
		})
		if err != nil {
			rt.Fatal(err)
		}
		peer1, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{PrivateDir: peer1Dir})
		if err != nil {
			rt.Fatal(err)
		}
		peer2, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{PrivateDir: peer2Dir})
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
			b := rapid.ByteRange('1', '9').Draw(rt, "hex")
			val := reference.SetDirect(oid(t, object.SHA1, b)).Value()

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
		_ = bytes.Equal
		_ = fmt.Sprint
	})
}

func TestDirectPartitionNewPeerScopingAndSymlinkRepoDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sharedDir, peer1Dir, peer2Dir := initFilesPartitionDirs(t)
	id1 := oid(t, object.SHA1, 'a')
	id2 := oid(t, object.SHA1, 'b')

	// 1. Direct partition.New over unscoped reffiles.Open bricks immediately scopes
	// both bricks via BindPeers (covering AppendHistory layoutOwner and PhysicalViewSpec.Shared!).
	sharedRaw, err := reffiles.Open(ctx, sharedDir, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	privRaw, err := reffiles.Open(ctx, peer1Dir, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	// Seed main HEAD in sharedDir and linked HEAD in peer1Dir.
	headName := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	if err := reference.Apply(ctx, sharedRaw,
		reference.Update{Name: mainBranch, New: reference.SetDirect(id1)},
		reference.Update{Name: headName, NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/tags/not-a-branch"))},
	); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, privRaw,
		reference.Update{Name: headName, NoDeref: true, New: reference.SetSymbolic(mainBranch)},
	); err != nil {
		t.Fatal(err)
	}

	directPart := partition.New(sharedRaw, partition.Options{
		Private:      privRaw,
		PrivateNames: pattern.Func(func(raw string) bool { return isWorktreePrivateName(reference.RawName(raw)) }),
	})

	// PhysicalViewSpec().Shared has partitionFilter excluding private HEAD in sharedDir!
	spec := directPart.PhysicalViewSpec()
	fiShared, ok := reference.UnwrapAs[files.PhysicalInspector](spec.Shared)
	if !ok {
		t.Fatal("expected PhysicalInspector on spec.Shared")
	}
	if err := fiShared.WalkPhysical(ctx, &files.PhysicalVisitor{
		OnRootRegular: func(relPath string, _ []byte) {
			if relPath == "HEAD" {
				t.Fatalf("spec.Shared.WalkPhysical leaked shadowed private HEAD from sharedDir")
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Single-brick AppendHistory on shared branch checks peer private conflict cleanly.
	app, ok := reference.UnwrapAs[reflog.Appender](directPart)
	if !ok {
		t.Fatal("expected reflog.Appender on directPart")
	}
	nullID, _ := object.SHA1.NullID()
	if err := app.AppendHistory(ctx, reflog.AppendRequest{
		Name:      mainBranch,
		OldID:     nullID,
		NewID:     id1,
		Committer: testIdent(500),
		Message:   "direct-append",
	}); err != nil {
		t.Fatalf("AppendHistory on direct partition.New failed: %v", err)
	}

	// 2. OpenPartition and OpenPeer with DefaultOptions() (RepoDir == "") set privOpts.RepoDir
	// to SharedDir so private loose symlinks targeting SharedDir/refs/heads/topic relativize cleanly!
	optsSymlink := reffiles.DefaultOptions()
	optsSymlink.SymlinkTargetMatcher = func(target string) bool { return strings.HasPrefix(target, "refs/") }
	part1, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		PrivateDir:   peer1Dir,
		SharedDir:    sharedDir,
		Format:       object.SHA1,
		Files:        optsSymlink,
		PrivateNames: isWorktreePrivateName,
	})
	if err != nil {
		t.Fatal(err)
	}
	part2, err := reffiles.OpenPeer(ctx, part1, reffiles.PeerOptions{PrivateDir: peer2Dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, sharedRaw,
		reference.Update{Name: reference.MustNewName("refs/heads/topic"), New: reference.SetDirect(id2)},
	); err != nil {
		t.Fatal(err)
	}
	for i, dir := range []string{peer1Dir, peer2Dir} {
		symDir := filepath.Join(dir, "refs", "worktree")
		if err := os.MkdirAll(symDir, 0o755); err != nil {
			t.Fatal(err)
		}
		symPath := filepath.Join(symDir, "sym")
		_ = os.Remove(symPath)
		if err := os.Symlink(filepath.Join(sharedDir, "refs", "heads", "topic"), symPath); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		view := part1
		if i == 1 {
			view = part2
		}
		fiPriv, ok := reference.UnwrapAs[files.PhysicalInspector](view.PhysicalViewSpec().Private)
		if !ok {
			t.Fatal("expected PhysicalInspector on Private")
		}
		foundSym := false
		if err := fiPriv.WalkPhysical(ctx, &files.PhysicalVisitor{
			OnLooseEntry: func(entry files.LoosePhysicalEntry) {
				if entry.RelPath == "refs/worktree/sym" {
					foundSym = true
					if entry.SymlinkTarget != "refs/heads/topic" {
						t.Fatalf("view %d SymlinkTarget = %q, want refs/heads/topic", i, entry.SymlinkTarget)
					}
				}
			},
		}); err != nil {
			t.Fatal(err)
		}
		if !foundSym {
			t.Fatalf("view %d did not walk refs/worktree/sym symlink", i)
		}
	}
}
