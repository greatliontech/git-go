package refreftable_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/stores/reference/reftable"
)

type nonComparableTree struct {
	filetree.Tree
	tag []byte
}

type comparableValueTree struct {
	filetree.Tree
	label string
}

type failAddFileOutcomeUnknownTree struct {
	filetree.Tree
}

func (f *failAddFileOutcomeUnknownTree) AddFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	// Simulate partial/ambiguous file write on disk followed by ErrOutcomeUnknown.
	_ = f.Tree.AddFile(ctx, path, data, opts)
	return &filetree.OutcomeUnknownError{Path: path, RenameCompleted: true, Err: errors.New("injected fsync error")}
}

func TestOpenTreeValidationAndNilContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected OpenTree(nil, ...) to panic")
			}
			if msg, ok := r.(string); !ok || !strings.HasPrefix(msg, "refreftable: ") {
				t.Fatalf("unexpected panic value %#v, want refreftable: prefix", r)
			}
		}()
		_, _ = refreftable.OpenTree(nil, filetree.NewMem(filetree.MemOptions{}), object.SHA1, refreftable.DefaultOptions()) //nolint:staticcheck // intentional nil-context check
	}()

	if _, err := refreftable.OpenTree(ctx, nil, object.SHA1, refreftable.DefaultOptions()); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("OpenTree(nil tree) = %v, want ErrStorageFailure", err)
	}
	if _, err := refreftable.OpenTree(ctx, filetree.NewMem(filetree.MemOptions{}), object.Format(99), refreftable.DefaultOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("OpenTree(invalid format) = %v, want ErrInvalidID", err)
	}
	badOpts := refreftable.DefaultOptions()
	badOpts.LockTimeout = -2 * time.Second
	if _, err := refreftable.OpenTree(ctx, filetree.NewMem(filetree.MemOptions{}), object.SHA1, badOpts); err == nil {
		t.Fatal("OpenTree(invalid LockTimeout) = nil, want error")
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := refreftable.OpenTree(canceledCtx, filetree.NewMem(filetree.MemOptions{}), object.SHA1, refreftable.DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenTree(canceled) = %v, want context.Canceled", err)
	}
}

func TestOpenTreeMemAndOSLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	c3, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	nextRef := reference.MustNewName("refs/heads/next")
	featRef := reference.MustNewName("refs/heads/feat")
	ident := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000100},
	}

	memTree := filetree.NewMem(filetree.MemOptions{})
	osDir := t.TempDir()
	osTree, err := filetree.OpenOS(osDir, filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osTree.Close() }()

	cases := []struct {
		name      string
		tree      filetree.Tree
		wantOSDir string
	}{
		{"mem", memTree, ""},
		{"os", osTree, osDir},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := refreftable.DefaultOptions()
			opts.LockTimeout = 0
			opts.CompactionFactor = 0
			opts.TrackedSymref = headRef
			opts.RetargetSymref = headRef

			s, err := refreftable.OpenTree(ctx, tc.tree, object.SHA1, opts)
			if err != nil {
				t.Fatalf("OpenTree(%s): %v", tc.name, err)
			}
			if s.StackDir() != tc.wantOSDir {
				t.Fatalf("StackDir() = %q, want %q", s.StackDir(), tc.wantOSDir)
			}

			// Second handle over the same tree shares StoreIdentity and StackOrderKey.
			s2, err := refreftable.OpenTree(ctx, tc.tree, object.SHA1, opts)
			if err != nil {
				t.Fatalf("second OpenTree(%s): %v", tc.name, err)
			}
			if s.StoreIdentity() != s2.StoreIdentity() {
				t.Fatalf("two handles over same tree have different StoreIdentity: %v vs %v", s.StoreIdentity(), s2.StoreIdentity())
			}
			if s.StackOrderKey() != s2.StackOrderKey() {
				t.Fatalf("two handles over same tree have different StackOrderKey: %q vs %q", s.StackOrderKey(), s2.StackOrderKey())
			}

			// 1. Seed HEAD and refs/heads/main with reflog dual-logging.
			if _, err := s.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: headRef, NoDeref: true, New: reference.SetSymbolic(mainRef)}},
			}); err != nil {
				t.Fatalf("seed HEAD: %v", err)
			}
			if _, err := s.UpdateWithLog(ctx, reflog.Batch{
				Updates: []reflog.BatchUpdate{{
					Name: mainRef,
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: ident, Message: "initial commit"}),
				}},
			}); err != nil {
				t.Fatalf("UpdateWithLog(main c1): %v", err)
			}
			if _, err := s.UpdateWithLog(ctx, reflog.Batch{
				Updates: []reflog.BatchUpdate{{
					Name: mainRef,
					Old:  reference.ExpectID(c1),
					New:  reference.SetDirect(c2),
					Log:  opt.Of(reflog.Input{Committer: ident, Message: "advance main"}),
				}},
			}); err != nil {
				t.Fatalf("UpdateWithLog(main c2): %v", err)
			}
			if _, err := s.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: featRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c3)}},
			}); err != nil {
				t.Fatalf("Update(feat): %v", err)
			}

			// 2. Lookup, Each, and History reflect committed state across both handles.
			gotMain, err := s2.Lookup(ctx, mainRef)
			if err != nil || gotMain.TargetID() != c2 {
				t.Fatalf("s2.Lookup(main) = (%v, %v), want %s", gotMain, err, c2)
			}
			headHist, err := s2.History(ctx, headRef)
			if err != nil || len(headHist) != 2 || headHist[0].NewID != c2 || headHist[1].NewID != c1 {
				t.Fatalf("s2.History(HEAD) = (%+v, %v), want newest-first [%s, %s]", headHist, err, c2, c1)
			}

			// 3. OpenPhysicalStack & Compact collapse multiple tables cleanly.
			snapBefore, err := s.OpenPhysicalStack(ctx)
			if err != nil {
				t.Fatalf("OpenPhysicalStack before Compact: %v", err)
			}
			beforeCount := len(snapBefore.Tables)
			_ = snapBefore.Close()
			if beforeCount < 3 {
				t.Fatalf("expected >= 3 tables before Compact, got %d", beforeCount)
			}
			compRes, err := s.Compact(ctx, reftable.CompactOptions{})
			if err != nil || !compRes.Published {
				t.Fatalf("Compact(full) = (%+v, %v), want Published=true", compRes, err)
			}
			snapAfter, err := s.OpenPhysicalStack(ctx)
			if err != nil {
				t.Fatalf("OpenPhysicalStack after Compact: %v", err)
			}
			afterCount := len(snapAfter.Tables)
			_ = snapAfter.Close()
			if afterCount != 1 {
				t.Fatalf("expected 1 table after Compact(All), got %d", afterCount)
			}

			// 4. CleanUnlisted removes valid stale unlisted .ref files while preserving listed tables.
			staleBytes, err := reftable.WriteTable(object.SHA1, 1, 1, []reftable.RefRecord{{
				Name:        "refs/heads/stale",
				UpdateIndex: 1,
				Type:        reftable.RefTypeDirect,
				ID:          c1,
			}}, nil, reftable.WriterOptions{})
			if err != nil {
				t.Fatal(err)
			}
			staleName := reftable.FormatTableName(1, 1, 0xdeadbeef)
			if err := tc.tree.AddFile(ctx, staleName, staleBytes, filetree.WriteOptions{}); err != nil {
				t.Fatal(err)
			}
			cleanRes, err := s.CleanUnlisted(ctx, reftable.CleanupOptions{})
			if err != nil || len(cleanRes.Removed) != 1 {
				t.Fatalf("CleanUnlisted = (%+v, %v), want 1 removed", cleanRes, err)
			}

			// 5. Transfer renames main -> next and retargets HEAD.
			if _, err := s.Transfer(ctx, reflog.TransferRequest{
				Source:          mainRef,
				Destination:     nextRef,
				Committer:       ident,
				Message:         "rename main -> next",
				RecordSymrefLog: true,
			}, refreftable.DefaultTransferOptions()); err != nil {
				t.Fatalf("Transfer: %v", err)
			}
			gotHead, err := s.Lookup(ctx, headRef)
			if err != nil || !gotHead.IsSymbolic() || gotHead.Target() != nextRef {
				t.Fatalf("HEAD after Transfer = (%v, %v), want Symbolic(%s)", gotHead, err, nextRef)
			}

			// 6. Lock contention on tables.list.lock maps to reference.ErrLockHeld (without leaking filetree.ErrLockHeld).
			held, err := tc.tree.LockFile(ctx, "tables.list", filetree.LockOptions{})
			if err != nil {
				t.Fatal(err)
			}
			_, lockErr := s.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: featRef, Old: reference.ExpectID(c3), New: reference.SetDirect(c1)}},
			})
			_ = held.Rollback()
			if !errors.Is(lockErr, reference.ErrLockHeld) || errors.Is(lockErr, filetree.ErrLockHeld) {
				t.Fatalf("Update under held tables.list.lock = %v, want reference.ErrLockHeld without filetree.ErrLockHeld", lockErr)
			}

			// 7. Validator/Exclude/PartitionFilter views work and expose RawStore.
			valErr := errors.New("denied by test validator")
			vStore := s.BindValidator(reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return valErr }))
			if _, err := vStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/blocked"), New: reference.SetDirect(c1)}},
			}); !errors.Is(err, valErr) {
				t.Fatalf("BindValidator Update = %v, want valErr", err)
			}
			if vStore.RawStore() == nil {
				t.Fatal("RawStore() returned nil")
			}

			exclStore := s.WithExcludeNames(func(n reference.Name) bool { return n == featRef })
			var names []string
			if err := exclStore.Each(ctx, "", func(r reference.Ref) error {
				names = append(names, r.Name)
				return nil
			}); err != nil || !slices.Equal(names, []string{"HEAD", "refs/heads/next"}) {
				t.Fatalf("WithExcludeNames Each = (%v, %v), want [HEAD refs/heads/next]", names, err)
			}
		})
	}
}

func TestOpenTreeNonComparableIdentityAndAbortCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Non-comparable filetree.Tree wrapper must not panic in StoreIdentity (AGENTS.md comparability guard).
	baseTree := filetree.NewMem(filetree.MemOptions{})
	wrapped := nonComparableTree{Tree: baseTree, tag: []byte("non-comparable")}
	s, err := refreftable.OpenTree(ctx, wrapped, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(nonComparableTree): %v", err)
	}
	if !s.StoreIdentity().IsSet() {
		t.Fatal("expected non-zero StoreIdentity on non-comparable tree")
	}

	// Transaction hook abort in PhasePrepared cleans up the staged table and leaves tables.list empty.
	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	hookErr := errors.New("abort prepared tx")
	_, err = s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/aborted"), New: reference.SetDirect(c1)}},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				return hookErr
			}
			return nil
		}),
	})
	if !errors.Is(err, hookErr) {
		t.Fatalf("Update with aborting hook = %v, want hookErr", err)
	}
	entries, err := baseTree.ReadDir(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name, ".ref") || e.Name == "tables.list.lock" {
			t.Fatalf("aborted OpenTree transaction left stray entry %q", e.Name)
		}
	}

	// Comparable non-pointer value-struct Tree shares both StoreIdentity and StackOrderKey across handles
	// and is fully reclaimable by GC once all handles become unreachable (no global pinning leak).
	wp := func() weak.Pointer[filetree.MemTree] {
		inner := filetree.NewMem(filetree.MemOptions{})
		valTree := comparableValueTree{Tree: inner, label: "val-tree"}
		sv1, err := refreftable.OpenTree(ctx, valTree, object.SHA1, refreftable.DefaultOptions())
		if err != nil {
			t.Fatalf("OpenTree(valTree #1): %v", err)
		}
		sv2, err := refreftable.OpenTree(ctx, valTree, object.SHA1, refreftable.DefaultOptions())
		if err != nil {
			t.Fatalf("OpenTree(valTree #2): %v", err)
		}
		if sv1.StoreIdentity() != sv2.StoreIdentity() || sv1.StackOrderKey() != sv2.StackOrderKey() {
			t.Fatalf("comparable value tree handles diverged: id=(%v vs %v) key=(%q vs %q)",
				sv1.StoreIdentity(), sv2.StoreIdentity(), sv1.StackOrderKey(), sv2.StackOrderKey())
		}
		return weak.Make(inner)
	}()
	reclaimed := false
	for range 30 {
		runtime.GC()
		runtime.Gosched()
		if wp.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !reclaimed {
		t.Fatal("comparable value-struct Tree was pinned after OpenTree handles became unreachable")
	}

	// Pre-commit AddFile ErrOutcomeUnknown cleans up orphan .ref file and returns StorageFailureError (never ErrOutcomeUnknown).
	failBacking := filetree.NewMem(filetree.MemOptions{})
	failTree := &failAddFileOutcomeUnknownTree{Tree: failBacking}
	fs, err := refreftable.OpenTree(ctx, failTree, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(failTree): %v", err)
	}
	_, addErr := fs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(c1)}},
	})
	if !errors.Is(addErr, reference.ErrStorageFailure) || errors.Is(addErr, reference.ErrOutcomeUnknown) {
		t.Fatalf("Update on pre-commit AddFile ErrOutcomeUnknown = %v, want ErrStorageFailure (never ErrOutcomeUnknown)", addErr)
	}
	leftovers, err := failBacking.ReadDir(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range leftovers {
		if strings.HasSuffix(e.Name, ".ref") {
			t.Fatalf("pre-commit AddFile failure left orphan table %q", e.Name)
		}
	}
	_ = fs.Close()

	// Verify OpenTree StatTablesList, ReadTablesListStamped, external reload, and Close.
	mt := filetree.NewMem(filetree.MemOptions{})
	t1, err := refreftable.OpenTree(ctx, mt, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree t1: %v", err)
	}
	defer func() { _ = t1.Close() }()
	t2, err := refreftable.OpenTree(ctx, mt, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree t2: %v", err)
	}
	defer func() { _ = t2.Close() }()

	if _, exists, err := t1.StatTablesList(ctx); err != nil || exists {
		t.Fatalf("tree StatTablesList(empty) = (%v, %v), want (false, nil)", exists, err)
	}
	refMain := reference.MustNewName("refs/heads/main")
	if _, err := t2.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: refMain, New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("t2.Update: %v", err)
	}
	if val, err := t1.Lookup(ctx, refMain); err != nil || val.TargetID() != c1 {
		t.Fatalf("t1.Lookup after t2.Update = (%v, %v), want %s", val, err, c1)
	}
	st, exists, err := t1.StatTablesList(ctx)
	if err != nil || !exists || !st.Valid {
		t.Fatalf("tree StatTablesList = (%+v, %v, %v), want valid stamp", st, exists, err)
	}
	raw, rst, rexists, err := t1.ReadTablesListStamped(ctx)
	if err != nil || !rexists || len(raw) == 0 || rst != st {
		t.Fatalf("tree ReadTablesListStamped = (len=%d, %+v, %v, %v), want stamp=%+v", len(raw), rst, rexists, err, st)
	}
	if err := t1.Close(); err != nil {
		t.Fatalf("t1.Close: %v", err)
	}
	if _, err := t1.Lookup(ctx, refMain); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("t1.Lookup after Close = %v, want ErrStorageFailure", err)
	}
}

type collisionOnceAddFileTree struct {
	filetree.Tree
	collideOnce atomic.Bool
	collided    string
}

func (c *collisionOnceAddFileTree) AddFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	if strings.HasSuffix(path, ".ref") && c.collideOnce.CompareAndSwap(false, true) {
		// Simulate another writer creating a pre-existing .ref table at path right before AddFile.
		if err := c.Tree.AddFile(ctx, path, []byte("preexisting-active-table"), filetree.WriteOptions{}); err != nil {
			return err
		}
		c.collided = path
		return &filetree.EntryExistsError{Path: path}
	}
	return c.Tree.AddFile(ctx, path, data, opts)
}

func TestOpenTreeAddFileCollisionPreservesExistingTableAndOSTreeConfinement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	mainRef := reference.MustNewName("refs/heads/main")

	// 1. AddFile collision (ErrEntryExists) in PublishTable and Compact must NOT unlink the existing .ref file.
	mem := filetree.NewMem(filetree.MemOptions{})
	ct := &collisionOnceAddFileTree{Tree: mem}
	s, err := refreftable.OpenTree(ctx, ct, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	if _, err := s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatalf("Update across AddFile collision: %v", err)
	}
	firstCollided := ct.collided
	if firstCollided == "" {
		t.Fatal("expected collision hook to fire on PublishTable")
	}
	if raw, rErr := mem.ReadFile(ctx, firstCollided); rErr != nil || string(raw) != "preexisting-active-table" {
		t.Fatalf("pre-existing collided table %q was deleted or modified: (%q, %v)", firstCollided, raw, rErr)
	}

	if _, err := s.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}},
	}); err != nil {
		t.Fatal(err)
	}
	ct.collided = ""
	ct.collideOnce.Store(false)
	if _, err := s.Compact(ctx, reftable.CompactOptions{}); err != nil {
		t.Fatalf("Compact across AddFile collision: %v", err)
	}
	if ct.collided == "" {
		t.Fatal("expected collision hook to fire on Compact")
	}
	if raw, rErr := mem.ReadFile(ctx, ct.collided); rErr != nil || string(raw) != "preexisting-active-table" {
		t.Fatalf("pre-existing collided table %q was deleted during Compact: (%q, %v)", ct.collided, raw, rErr)
	}

	// 2. OpenTree(*filetree.OSTree) preserves SharedPerm, shares StoreIdentity/StackOrderKey with Open(dir),
	// and honors osTree.Close() invalidation.
	if runtime.GOOS != "windows" {
		stackDir := t.TempDir()
		osTree, err := filetree.OpenOS(stackDir, filetree.OSOptions{Perm: fsio.SharedPerm{Kind: fsio.SharedPermExact, Mode: 0o660}})
		if err != nil {
			t.Fatal(err)
		}
		defer osTree.Close()

		treeStore, err := refreftable.OpenTree(ctx, osTree, object.SHA1, refreftable.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = treeStore.Close() }()

		dirStore, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dirStore.Close() }()

		if treeStore.StoreIdentity() != dirStore.StoreIdentity() || treeStore.StackOrderKey() != dirStore.StackOrderKey() {
			t.Fatalf("OSTree vs Open identity/order mismatch: (%v, %q) vs (%v, %q)",
				treeStore.StoreIdentity(), treeStore.StackOrderKey(), dirStore.StoreIdentity(), dirStore.StackOrderKey())
		}
		if _, err := treeStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c1)}},
		}); err != nil {
			t.Fatal(err)
		}
		listFi, err := os.Stat(filepath.Join(stackDir, "tables.list"))
		if err != nil {
			t.Fatal(err)
		}
		if gotPerm := listFi.Mode().Perm(); gotPerm != 0o660 {
			t.Fatalf("tables.list mode = %#o, want 0o660 from OSTree SharedPerm", gotPerm)
		}
		treeStore.InvalidateCache()
		if err := osTree.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := treeStore.Lookup(ctx, mainRef); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("Lookup after osTree.Close() = %v, want ErrStorageFailure", err)
		}
	}
}

type cleanupOutcomeTree struct {
	filetree.Tree
	cleanupErr error
}

type cleanupOutcomeLock struct {
	filetree.FileLock
	cleanupErr error
}

func (l *cleanupOutcomeLock) Commit() error {
	if err := l.FileLock.Commit(); err != nil {
		return err
	}
	return &filetree.OutcomeUnknownError{
		Path:            "tables.list",
		RenameCompleted: true,
		Err:             errors.New("dir sync failed"),
		CleanupErr:      l.cleanupErr,
	}
}

func (t *cleanupOutcomeTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	lk, err := t.Tree.LockFile(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	if path == "tables.list" && t.cleanupErr != nil {
		return &cleanupOutcomeLock{FileLock: lk, cleanupErr: t.cleanupErr}, nil
	}
	return lk, nil
}

func TestTreeCommitTablesListContextCancelAndOutcomeUnknownCleanupErr(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mem := filetree.NewMem(filetree.MemOptions{})
	st, err := refreftable.OpenTree(ctx, mem, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	lk, err := st.AcquireStackLock(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := lk.CommitTablesList(canceledCtx, []byte("0x000000000001-0x000000000001-deadbeef.ref\n")); !errors.Is(err, context.Canceled) {
		t.Fatalf("CommitTablesList(canceled) = %v, want context.Canceled", err)
	}
	_ = lk.Rollback()
	if _, err := mem.Lstat(ctx, "tables.list"); !errors.Is(err, filetree.ErrNoEntry) {
		t.Fatalf("tables.list committed despite canceled ctx: %v", err)
	}

	cleanupSentinel := errors.New("lock cleanup io failure")
	ft := &cleanupOutcomeTree{Tree: filetree.NewMem(filetree.MemOptions{}), cleanupErr: cleanupSentinel}
	st2, err := refreftable.OpenTree(ctx, ft, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	uErr := reference.Apply(ctx, st2, reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		New:  reference.SetDirect(c1),
	})
	var oue *reference.OutcomeUnknownError
	if !errors.As(uErr, &oue) || !errors.Is(uErr, cleanupSentinel) {
		t.Fatalf("Update with OutcomeUnknown CleanupErr = %+v (%v), want OutcomeUnknownError wrapping cleanupSentinel", oue, uErr)
	}
}
