package objloose

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
)

func TestLooseStoreLifecycleAndOperations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")

	fixedNow := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	// Open is read-only and refuses to create a missing directory.
	if _, err := Open(ctx, dir, object.SHA1, Options{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Open(missing dir) = %v, want ErrStorageFailure", err)
	}
	if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Open(missing dir) created directory unexpectedly: %v", statErr)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := Open(ctx, dir, object.SHA1, Options{
		Clock:      fixedTestClock{now: fixedNow, step: time.Second},
		SharedPerm: fsio.SharedPerm{Kind: fsio.SharedPermGroup},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if store.Format() != object.SHA1 {
		t.Fatalf("Format() = %v", store.Format())
	}

	blob1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("hello loose brick\n")))
	if err != nil {
		t.Fatal(err)
	}
	b1Entry, err := object.NewEntry("greeting.txt", object.ModeRegular, blob1)
	if err != nil {
		t.Fatal(err)
	}
	tree1, err := object.NewTree(ctx, object.SHA1, []object.Entry{b1Entry})
	if err != nil {
		t.Fatal(err)
	}

	// Persist tree1; blob1 must be persisted automatically in bottom-up order.
	if err := store.Persist(ctx, tree1); err != nil {
		t.Fatalf("Persist(tree1): %v", err)
	}

	for _, want := range []object.Object{blob1, tree1} {
		ok, err := store.Has(ctx, want.ID())
		if err != nil || !ok {
			t.Fatalf("Has(%s) = (%v, %v), want (true, nil)", want.ID(), ok, err)
		}
		got, err := store.Object(ctx, want.ID())
		if err != nil {
			t.Fatalf("Object(%s): %v", want.ID(), err)
		}
		gotBytes, err := object.ReadAll(ctx, got)
		if err != nil {
			t.Fatalf("ReadAll(got): %v", err)
		}
		wantBytes, err := object.ReadAll(ctx, want)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("payload mismatch for %s", want.ID())
		}
	}

	// Case-insensitive ResolvePrefix (including short < 4 hex prefix when MinPrefixHexLen == 0).
	upperPrefix := strings.ToUpper(blob1.ID().String()[:8])
	resolved, err := store.ResolvePrefix(ctx, upperPrefix)
	if err != nil || resolved != blob1.ID() {
		t.Fatalf("ResolvePrefix(%q) = (%s, %v), want %s", upperPrefix, resolved, err, blob1.ID())
	}
	if blob1.ID().String()[:1] != tree1.ID().String()[:1] {
		shortResolved, err := store.ResolvePrefix(ctx, blob1.ID().String()[:1])
		if err != nil || shortResolved != blob1.ID() {
			t.Fatalf("ResolvePrefix(1 char) = (%s, %v), want %s", shortResolved, err, blob1.ID())
		}
	}
	min4Store, err := Open(ctx, dir, object.SHA1, Options{MinPrefixHexLen: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := min4Store.ResolvePrefix(ctx, blob1.ID().String()[:3]); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("min4Store.ResolvePrefix(3 chars) = %v, want ErrInvalidPrefix", err)
	}

	// Each.
	var visited []object.ID
	if err := store.Each(ctx, func(id object.ID) error {
		visited = append(visited, id)
		return nil
	}); err != nil || len(visited) != 2 {
		t.Fatalf("Each visited %d objects, err=%v", len(visited), err)
	}

	// Age and Refresh (verify custom Clock was used on Persist).
	age0, err := store.Age(ctx, blob1.ID())
	if err != nil || !age0.Equal(fixedNow) {
		t.Fatalf("Age = (%v, %v), want %v", age0, err, fixedNow)
	}
	futureTime := time.Now().Add(10 * time.Hour).Truncate(time.Second)
	b1Path, err := ObjectPath(dir, blob1.ID())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(b1Path, futureTime, futureTime); err != nil {
		t.Fatal(err)
	}
	if err := store.Refresh(ctx, blob1.ID()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	ageAfterRefresh, err := store.Age(ctx, blob1.ID())
	if err != nil || !ageAfterRefresh.After(futureTime) {
		t.Fatalf("expected Refresh to advance future mtime %v by clock step, got %v (err=%v)", futureTime, ageAfterRefresh, err)
	}

	// VerifyPhysical.
	rep, err := store.VerifyPhysical(ctx)
	if err != nil || len(rep.Findings) != 0 {
		t.Fatalf("VerifyPhysical: findings=%+v, err=%v", rep.Findings, err)
	}

	// Delete & verify absence.
	if err := store.Delete(ctx, blob1.ID()); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if ok, err := store.Has(ctx, blob1.ID()); err != nil || ok {
		t.Fatalf("Has after Delete = (%v, %v)", ok, err)
	}
}

func TestLooseStoreOpenTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	memTree := filetree.NewMem(filetree.MemOptions{})
	osTree, err := filetree.OpenOS(t.TempDir(), filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer osTree.Close()

	fixedNow := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, tr := range []filetree.Tree{memTree, osTree} {
		opts := DefaultOptions()
		opts.Clock = fixedTestClock{now: fixedNow, step: time.Second}
		store, err := OpenTree(ctx, tr, object.SHA256, opts)
		if err != nil {
			t.Fatalf("OpenTree: %v", err)
		}
		b1, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("tree-loose-blob\n"))
		e1, _ := object.NewEntry("f.txt", object.ModeRegular, b1)
		t1, _ := object.NewTree(ctx, object.SHA256, []object.Entry{e1})

		if err := store.Persist(ctx, t1); err != nil {
			t.Fatalf("Persist(t1): %v", err)
		}
		gotObj, err := store.Object(ctx, b1.ID())
		if err != nil {
			t.Fatalf("Object(b1): %v", err)
		}
		gotRaw, err := object.ReadAll(ctx, gotObj)
		if err != nil || string(gotRaw) != "tree-loose-blob\n" {
			t.Fatalf("ReadAll(b1) = (%q, %v)", gotRaw, err)
		}
		if sz, err := store.StoredSize(ctx, b1.ID()); err != nil || sz == 0 {
			t.Fatalf("StoredSize = (%d, %v)", sz, err)
		}
		resolved, err := store.ResolvePrefix(ctx, b1.ID().String()[:6])
		if err != nil || resolved != b1.ID() {
			t.Fatalf("ResolvePrefix = (%s, %v), want %s", resolved, err, b1.ID())
		}
		rep, err := store.VerifyPhysical(ctx)
		if err != nil || len(rep.Findings) != 0 || len(rep.CheckedLoose) != 2 {
			t.Fatalf("VerifyPhysical = (%+v, %v)", rep, err)
		}
		if cnt, stopped, err := store.CountLooseUpTo(ctx, 1); err != nil || cnt != 1 || !stopped {
			t.Fatalf("CountLooseUpTo(1) = (%d, %v, %v)", cnt, stopped, err)
		}
		if err := store.Delete(ctx, b1.ID()); err != nil {
			t.Fatalf("Delete(b1): %v", err)
		}
		if ok, err := store.Has(ctx, b1.ID()); err != nil || ok {
			t.Fatalf("Has(b1) after Delete = (%v, %v)", ok, err)
		}
	}
}

func TestOpenCreateDirOptionAndNilContextPanic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	missingDir := filepath.Join(t.TempDir(), "nested", "objects")
	if _, err := Open(ctx, missingDir, object.SHA1, Options{}); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Open(CreateDir=false) = %v, want ErrStorageFailure", err)
	}
	if _, err := os.Stat(missingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open(CreateDir=false) unexpectedly created %s: %v", missingDir, err)
	}

	store, err := Open(ctx, missingDir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatalf("Open(CreateDir=true): %v", err)
	}
	if fi, err := os.Stat(missingDir); err != nil || !fi.IsDir() {
		t.Fatalf("Open(CreateDir=true) did not create directory: (%v, %v)", fi, err)
	}
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("created dir\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, blob); err != nil {
		t.Fatalf("Persist into CreateDir store: %v", err)
	}

	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected Open(nil, ...) to panic")
			}
			if msg, ok := r.(string); !ok || !strings.HasPrefix(msg, "objloose: ") {
				t.Fatalf("Open(nil) panic = %#v, want objloose: prefix", r)
			}
		}()
		_, _ = Open(nil, missingDir, object.SHA1, Options{}) //nolint:staticcheck // intentional nil-context check
	}()
}
