package objshallow_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/object/shallow"
	"pgregory.net/rapid"
)

func testShallowIdent() object.Identity {
	return object.Identity{
		Name:  "Shallow Tester",
		Email: "shallow@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
}

type promisedMemDecorator struct {
	*objmem.Store
	promised map[object.ID]object.ID
}

func (p *promisedMemDecorator) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, false, err
	}
	src, ok := p.promised[id]
	return src, ok, nil
}

var _ promisor.Checker = (*promisedMemDecorator)(nil)

func TestShallowStoreBrickOverMemStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	shallowPath := filepath.Join(t.TempDir(), "shallow")
	mem, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	base := &promisedMemDecorator{
		Store:    mem,
		promised: make(map[object.ID]object.ID),
	}

	shStore, err := objshallow.Open(ctx, shallowPath, object.SHA1, base, objshallow.Options{})
	if err != nil {
		t.Fatalf("objshallow.Open: %v", err)
	}

	// Build commit chain c0 <- c1 <- c2 where c2 is initially shallow (parent c1 not in store).
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("payload\n"))
	entry, _ := object.NewEntry("f.txt", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	c0, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    testShallowIdent(),
		Committer: testShallowIdent(),
		Message:   object.NewStringContent("c0\n"),
	})
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{c0},
		Author:    testShallowIdent(),
		Committer: testShallowIdent(),
		Message:   object.NewStringContent("c1\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{c1},
		Author:    testShallowIdent(),
		Committer: testShallowIdent(),
		Message:   object.NewStringContent("c2\n"),
	})

	// Persist blob, tree, and c2 via ChangeShallow.Persist callback while setting boundary to [c2].
	c2Raw, _ := object.ReadAll(ctx, c2)
	c2Standalone, _ := object.NewLazyObject(c2.ID(), object.KindCommit, object.NewBytesContent(c2Raw), nil)
	res, err := shStore.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    nil,
		Replacement: []object.ID{c2.ID()},
		Persist: func(ctx context.Context, dst object.Persister) error {
			return dst.Persist(ctx, blob, tree, c2Standalone)
		},
	})
	if err != nil {
		t.Fatalf("ChangeShallow initial [c2]: %v", err)
	}
	if !slices.Equal(res.Boundary, []object.ID{c2.ID()}) {
		t.Fatalf("Boundary = %v, want [%s]", res.Boundary, c2.ID())
	}

	// Narrowing [c2] -> [] without c1 held or promised must fail with ErrInvalidShallowChange.
	if _, err := shStore.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    []object.ID{c2.ID()},
		Replacement: nil,
	}); !errors.Is(err, shallow.ErrInvalidChange) {
		t.Fatalf("expected ErrInvalidShallowChange when parent c1 is missing, got %v", err)
	}

	// Marking c1 as promised via PromisorChecker allows narrowing [c2] -> [] and removes the shallow file.
	base.promised[c1.ID()] = c2.ID()
	res, err = shStore.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    []object.ID{c2.ID()},
		Replacement: nil,
	})
	if err != nil {
		t.Fatalf("ChangeShallow unshallow with promised parent: %v", err)
	}
	if len(res.Boundary) != 0 {
		t.Fatalf("expected empty boundary, got %v", res.Boundary)
	}
	if _, statErr := os.Stat(shallowPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected shallow file removed on empty boundary, got %v", statErr)
	}

	// REQ-shallow-inputs: wrong-format Objects beat unset/null Expected and cancelled context.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	wrongBlob, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("wrong-format\n"))
	if _, err := shStore.ChangeShallow(canceledCtx, shallow.ChangeOptions{
		Expected: []object.ID{{}},
		Objects:  []object.Object{wrongBlob},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch ahead of absent Expected and cancellation, got %v", err)
	}
}

func TestShallowStoreRapidTransitions(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		shallowPath := filepath.Join(t.TempDir(), "shallow")
		mem, storeErr2 := objmem.New(object.SHA1, objmem.DefaultOptions())
		if storeErr2 != nil {
			rt.Fatalf("objmem.New: %v", storeErr2)
		}
		shStore, err := objshallow.Open(ctx, shallowPath, object.SHA1, mem, objshallow.Options{})
		if err != nil {
			rt.Fatalf("objshallow.Open: %v", err)
		}

		blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("r\n"))
		entry, _ := object.NewEntry("r.txt", object.ModeRegular, blob)
		tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
		c0, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tree,
			Author:    testShallowIdent(),
			Committer: testShallowIdent(),
			Message:   object.NewStringContent("c0\n"),
		})
		c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tree,
			Parents:   []object.Commit{c0},
			Author:    testShallowIdent(),
			Committer: testShallowIdent(),
			Message:   object.NewStringContent("c1\n"),
		})
		if err := mem.Persist(ctx, blob, tree, c0, c1); err != nil {
			rt.Fatalf("Persist: %v", err)
		}

		var expected []object.ID
		steps := rapid.IntRange(1, 6).Draw(rt, "steps")
		for range steps {
			var next []object.ID
			switch rapid.IntRange(0, 2).Draw(rt, "choice") {
			case 0:
				next = nil
			case 1:
				next = []object.ID{c1.ID()}
			case 2:
				next = object.NormalizeIDSet([]object.ID{c0.ID(), c1.ID()})
			}
			res, err := shStore.ChangeShallow(ctx, shallow.ChangeOptions{
				Expected:    expected,
				Replacement: next,
			})
			if err != nil {
				rt.Fatalf("ChangeShallow(%v -> %v): %v", expected, next, err)
			}
			expected = res.Boundary
			got, err := shStore.ShallowBoundary(ctx)
			if err != nil || !slices.Equal(got, expected) {
				rt.Fatalf("ShallowBoundary = (%v, %v), want %v", got, err, expected)
			}
		}
	})
}

type hookObjectStore struct {
	*objmem.Store
	onObject func()
}

func (h *hookObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if h.onObject != nil {
		h.onObject()
	}
	return h.Store.Object(ctx, id)
}

func TestShallowStoreCompanionPIDWhileHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	shallowPath := filepath.Join(t.TempDir(), "shallow")
	pidPath := shallowPath + "~pid.lock"

	mem, storeErr3 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("objmem.New: %v", storeErr3)
	}
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("s\n"))
	entry, _ := object.NewEntry("s.txt", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	c0, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    testShallowIdent(),
		Committer: testShallowIdent(),
		Message:   object.NewStringContent("c0\n"),
	})
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{c0},
		Author:    testShallowIdent(),
		Committer: testShallowIdent(),
		Message:   object.NewStringContent("c1\n"),
	})
	if err := mem.Persist(ctx, blob, tree, c0, c1); err != nil {
		t.Fatal(err)
	}

	var sawPID string
	hookStore := &hookObjectStore{
		Store: mem,
		onObject: func() {
			raw, rErr := os.ReadFile(pidPath)
			if rErr == nil {
				sawPID = string(raw)
			}
		},
	}
	shStore, err := objshallow.Open(ctx, shallowPath, object.SHA1, hookStore, objshallow.Options{
		CompanionPID: 9393,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := shStore.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    nil,
		Replacement: []object.ID{c1.ID()},
	}); err != nil {
		t.Fatalf("ChangeShallow: %v", err)
	}
	if sawPID != "pid 9393\n" {
		t.Fatalf("shallow~pid.lock while held = %q, want %q", sawPID, "pid 9393\n")
	}
	if _, stErr := os.Lstat(pidPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("shallow~pid.lock survived commit: %v", stErr)
	}
}

type customFormatObjectStore struct {
	*objmem.Store
	format object.Format
}

func (s *customFormatObjectStore) Format() object.Format { return s.format }

func TestShallowStoreOpenFormatValidationAndReadOnlyNilStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Write a corrupt shallow file and use a cancelled context to prove that
	// objs format checks run BEFORE context cancellation and disk reads.
	corruptPath := filepath.Join(t.TempDir(), "shallow")
	if err := os.WriteFile(corruptPath, []byte("not-a-valid-hex-oid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 0. Nil context panics BEFORE format validation (misuse precedes InvalidIDError).
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from objshallow.Open(nil, ...)")
			}
		}()
		_, _ = objshallow.Open(nil, corruptPath, object.Format(99), nil, objshallow.Options{}) //nolint:staticcheck // intentional nil-context check
	}()

	// 1. Invalid objs.Format() -> *object.InvalidIDError ahead of cancellation and disk read.
	innerBadFmt, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	badFmtStore := &customFormatObjectStore{
		Store:  innerBadFmt,
		format: object.Format(99),
	}
	var invErr *object.InvalidIDError
	if _, err := objshallow.Open(canceledCtx, corruptPath, object.SHA1, badFmtStore, objshallow.Options{}); !errors.Is(err, object.ErrInvalidID) || !errors.As(err, &invErr) || invErr.Format != object.Format(99) {
		t.Fatalf("Open(invalid objs.Format) = %v, want *object.InvalidIDError{Format: 99}", err)
	}

	// 2. Mismatched objs.Format() -> *object.FormatMismatchError ahead of cancellation and disk read.
	sha256Store, storeErr4 := objmem.New(object.SHA256, objmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("objmem.New: %v", storeErr4)
	}
	var fmErr *object.FormatMismatchError
	if _, err := objshallow.Open(canceledCtx, corruptPath, object.SHA1, sha256Store, objshallow.Options{}); !errors.Is(err, object.ErrFormatMismatch) || !errors.As(err, &fmErr) || fmErr.Expected != object.SHA1 || fmErr.Actual != object.SHA256 {
		t.Fatalf("Open(SHA1, sha256Store) = %v, want *object.FormatMismatchError{Expected: SHA1, Actual: SHA256}", err)
	}

	// 3. objs == nil opens a read-only ShallowSource and refuses ChangeShallow with CapabilityUnavailableError.
	roPath := filepath.Join(t.TempDir(), "shallow")
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err := os.WriteFile(roPath, []byte(id1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	roStore, err := objshallow.Open(ctx, roPath, object.SHA1, nil, objshallow.Options{})
	if err != nil {
		t.Fatalf("Open(nil objs): %v", err)
	}
	got, err := roStore.ShallowBoundary(ctx)
	if err != nil || !slices.Equal(got, []object.ID{id1}) {
		t.Fatalf("roStore.ShallowBoundary = (%v, %v), want [%s]", got, err, id1)
	}
	if _, err := roStore.ChangeShallow(ctx, shallow.ChangeOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("roStore.ChangeShallow(nil) = %v, want ErrCapabilityUnavailable", err)
	}
}

func TestShallowOpenTreeAndLockContention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	memTree := filetree.NewMem(filetree.MemOptions{})
	osTree, err := filetree.OpenOS(t.TempDir(), filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer osTree.Close()

	for _, tr := range []filetree.Tree{memTree, osTree} {
		innerObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		objs := &promisedMemDecorator{
			Store:    innerObjs,
			promised: make(map[object.ID]object.ID),
		}
		shStore, err := objshallow.OpenTree(ctx, tr, "shallow", object.SHA1, objs, objshallow.DefaultOptions())
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("x\n"))
		entry, _ := object.NewEntry("x", object.ModeRegular, blob)
		treeObj, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
		c0, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: treeObj, Author: testShallowIdent(), Committer: testShallowIdent(), Message: object.NewStringContent("c0\n"),
		})
		c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: treeObj, Parents: []object.Commit{c0}, Author: testShallowIdent(), Committer: testShallowIdent(), Message: object.NewStringContent("c1\n"),
		})
		c1Raw, _ := object.ReadAll(ctx, c1)
		c1Standalone, _ := object.NewLazyObject(c1.ID(), object.KindCommit, object.NewBytesContent(c1Raw), nil)

		if _, err := shStore.ChangeShallow(ctx, shallow.ChangeOptions{
			Replacement: []object.ID{c1.ID()},
			Persist: func(ctx context.Context, dst object.Persister) error {
				return dst.Persist(ctx, blob, treeObj, c1Standalone)
			},
		}); err != nil {
			t.Fatalf("ChangeShallow(OpenTree): %v", err)
		}
		got, err := objshallow.ReadTreeFile(ctx, tr, "shallow", object.SHA1)
		if err != nil || !slices.Equal(got, []object.ID{c1.ID()}) {
			t.Fatalf("ReadTreeFile = (%v, %v), want [%s]", got, err, c1.ID())
		}

		// Active lock contention maps to ShallowLockedError without leaking filetree.ErrLockHeld.
		heldLock, err := tr.LockFile(ctx, "shallow", filetree.LockOptions{})
		if err != nil {
			t.Fatal(err)
		}
		objs.promised[c0.ID()] = c1.ID()
		_, lockErr := shStore.ChangeShallow(ctx, shallow.ChangeOptions{
			Expected:    []object.ID{c1.ID()},
			Replacement: nil,
		})
		if !errors.Is(lockErr, shallow.ErrLocked) || errors.Is(lockErr, filetree.ErrLockHeld) {
			t.Fatalf("ChangeShallow under held lock = %v, want ErrShallowLocked without filetree.ErrLockHeld", lockErr)
		}
		_ = heldLock.Rollback()

		if _, err := shStore.ChangeShallow(ctx, shallow.ChangeOptions{
			Expected:    []object.ID{c1.ID()},
			Replacement: nil,
		}); err != nil {
			t.Fatalf("ChangeShallow unshallow(OpenTree): %v", err)
		}
		if _, err := tr.Lstat(ctx, "shallow"); !errors.Is(err, filetree.ErrNoEntry) {
			t.Fatalf("expected shallow file removed on empty boundary, Lstat = %v", err)
		}
	}
}

type shallowFaultTree struct {
	filetree.Tree
	cancelOnRead  func()
	postRenameErr bool
	failReads     bool
}

type shallowFaultLock struct {
	filetree.FileLock
	postRenameErr bool
}

func (l *shallowFaultLock) Commit() error {
	if err := l.FileLock.Commit(); err != nil {
		return err
	}
	if l.postRenameErr {
		return &filetree.OutcomeUnknownError{
			Path:            "shallow",
			RenameCompleted: true,
			Err:             errors.New("simulated post-rename sync failure"),
		}
	}
	return nil
}

func (t *shallowFaultTree) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	if t.failReads {
		return nil, &filetree.StorageFailureError{Path: rel, Op: "read", Err: errors.New("simulated read error")}
	}
	if t.cancelOnRead != nil {
		t.cancelOnRead()
	}
	return t.Tree.ReadFile(ctx, rel)
}

func (t *shallowFaultTree) LockFile(ctx context.Context, rel string, opts filetree.LockOptions) (filetree.FileLock, error) {
	lk, err := t.Tree.LockFile(ctx, rel, opts)
	if err != nil {
		return nil, err
	}
	return &shallowFaultLock{FileLock: lk, postRenameErr: t.postRenameErr}, nil
}

func TestShallowTreeMidFlightCancelAndOutcomeUnknownBoundaryUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs, err := objmem.New(object.SHA1, objmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	emptyTree, _ := object.NewTree(ctx, object.SHA1, nil)
	ident := object.Identity{Name: "S", Email: "s@e.com", When: object.RecordedTime{Seconds: 1700000000}}
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: emptyTree, Author: ident, Committer: ident, Message: object.NewStringContent("c1\n"),
	})
	if err := objs.Persist(ctx, emptyTree, c1); err != nil {
		t.Fatal(err)
	}

	// 1. Mid-flight ctx cancellation in ReadTreeFile / OpenTree omits ErrStorageFailure.
	mem := filetree.NewMem(filetree.MemOptions{})
	_ = mem.PublishFile(ctx, "shallow", []byte(c1.ID().String()+"\n"), filetree.WriteOptions{})
	cctx, cancel := context.WithCancel(ctx)
	ft := &shallowFaultTree{Tree: mem, cancelOnRead: cancel}
	_, err = objshallow.OpenTree(cctx, ft, "shallow", object.SHA1, objs, objshallow.DefaultOptions())
	if !errors.Is(err, context.Canceled) || errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("OpenTree mid-flight cancel = %v, want context.Canceled without ErrStorageFailure", err)
	}

	// 2. Post-rename OutcomeUnknownError{RenameCompleted: true} on Tree ChangeShallow preserves RenameCompleted and updates ShallowSet()!
	mem2 := filetree.NewMem(filetree.MemOptions{})
	ft2 := &shallowFaultTree{Tree: mem2, postRenameErr: true}
	st, err := objshallow.OpenTree(ctx, ft2, "shallow", object.SHA1, objs, objshallow.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	_, chErr := st.ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    nil,
		Replacement: []object.ID{c1.ID()},
	})
	var oue *object.OutcomeUnknownError
	if !errors.As(chErr, &oue) || !oue.RenameCompleted || errors.Is(chErr, filetree.ErrOutcomeUnknown) {
		t.Fatalf("ChangeShallow with post-rename OutcomeUnknown = %+v (%v), want OutcomeUnknownError{RenameCompleted: true} without filetree.ErrOutcomeUnknown", oue, chErr)
	}
	ft2.failReads = true
	if got := st.ShallowSet(); !slices.Equal(got, []object.ID{c1.ID()}) {
		t.Fatalf("ShallowSet() cached fallback after RenameCompleted=true = %v, want [%s]", got, c1.ID())
	}
}

func TestShallowOSStampCacheDefensiveCloneAndExternalInvalidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	shPath := dir + "/shallow"

	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	if err := os.WriteFile(shPath, []byte(id1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := objshallow.Open(ctx, shPath, object.SHA1, nil, objshallow.DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	got1, err := st.ShallowBoundary(ctx)
	if err != nil || !slices.Equal(got1, []object.ID{id1}) {
		t.Fatalf("ShallowBoundary(initial) = (%v, %v), want [%s]", got1, err, id1)
	}
	// Mutating caller slice must not mutate cached shallowSet on stamp hit.
	got1[0] = id2
	gotHit, err := st.ShallowBoundary(ctx)
	if err != nil || !slices.Equal(gotHit, []object.ID{id1}) {
		t.Fatalf("ShallowBoundary(stamp hit) = (%v, %v), want [%s]", gotHit, err, id1)
	}

	// External replacement via atomic rename changes inode/size and must invalidate cached stamp.
	tmpPath := shPath + ".ext"
	if err := os.WriteFile(tmpPath, []byte(id1.String()+"\n"+id2.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpPath, shPath); err != nil {
		t.Fatal(err)
	}
	gotReplaced, err := st.ShallowBoundary(ctx)
	if err != nil || !slices.Equal(gotReplaced, []object.ID{id1, id2}) {
		t.Fatalf("ShallowBoundary(after external replace) = (%v, %v), want [%s %s]", gotReplaced, err, id1, id2)
	}

	// External removal clears stamp and returns empty boundary.
	if err := os.Remove(shPath); err != nil {
		t.Fatal(err)
	}
	gotRemoved, err := st.ShallowBoundary(ctx)
	if err != nil || len(gotRemoved) != 0 {
		t.Fatalf("ShallowBoundary(after external remove) = (%v, %v), want empty", gotRemoved, err)
	}
}
