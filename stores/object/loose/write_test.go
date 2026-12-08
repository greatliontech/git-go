package objloose

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
)

func TestHardLinkPrivateModTimeAndLooseSample(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")
	store, err := Open(context.Background(), dir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}

	// Write a loose file into shard "17" to exercise CountShard.
	id17, err := object.ParseID(object.SHA1, "1700000000000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteObject(ctx, id17, object.KindBlob, []byte("x"), time.Time{}); err != nil {
		t.Fatalf("WriteObject: %v", err)
	}
	if err := store.WriteObject(ctx, id17, object.KindBlob, []byte("x"), time.Time{}); err != nil {
		t.Fatalf("idempotent WriteObject: %v", err)
	}
	if err := store.WriteObject(ctx, id17, object.KindBlob, []byte("y"), time.Time{}); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("colliding WriteObject = %v, want ErrIDCollision", err)
	}
	count17, err := store.CountShard(ctx, "17")
	if err != nil || count17 != 1 {
		t.Fatalf("CountShard(\"17\") = %d, %v", count17, err)
	}

	// Persist idempotent and colliding objects (both held and intra-batch).
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("loose-persist-1\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, b1, b1); err != nil {
		t.Fatalf("Persist(b1, b1): %v", err)
	}
	spoofHeld, _ := object.NewLazyObject(b1.ID(), object.KindBlob, object.NewStringContent("spoofed"), nil)
	if err := store.Persist(ctx, spoofHeld); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist(spoofHeld) = %v, want ErrIDCollision", err)
	}
	unheldID, _ := object.ParseID(object.SHA1, "2700000000000000000000000000000000000002")
	dupA, _ := object.NewLazyObject(unheldID, object.KindBlob, object.NewStringContent("a"), nil)
	dupB, _ := object.NewLazyObject(unheldID, object.KindBlob, object.NewStringContent("b"), nil)
	if err := store.Persist(ctx, dupA, dupB); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist(dupA, dupB) = %v, want ErrIDCollision", err)
	}

	// Hard-link the loose file and verify updateFileModTimePrivate breaks the link.
	p, err := ObjectPath(dir, id17)
	if err != nil {
		t.Fatal(err)
	}
	altPath := filepath.Join(t.TempDir(), "hardlinked")
	if err := os.Link(p, altPath); err == nil {
		oldTime := time.Unix(1700000000, 0)
		_ = os.Chtimes(altPath, oldTime, oldTime)
		newTime := time.Unix(1700009999, 0)
		ok, err := updateFileModTimePrivateCtx(ctx, p, newTime, fsio.SharedPerm{})
		if err != nil || !ok {
			t.Fatalf("updateFileModTimePrivateCtx: ok=%v, err=%v", ok, err)
		}
		altFi, err := os.Stat(altPath)
		if err != nil {
			t.Fatal(err)
		}
		if !altFi.ModTime().Equal(oldTime) {
			t.Fatalf("expected hard-linked alternate mtime %v to be preserved, got %v", oldTime, altFi.ModTime())
		}
	}
}

func TestLooseHostWriteUpdateAgeAndTouchShardCallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	touched := make(map[string]int)
	s, err := Open(ctx, dir, object.SHA1, Options{
		OnTouchShard: func(shard string) { touched[shard]++ },
	})
	if err != nil {
		t.Fatal(err)
	}

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose-host-write\n"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := object.ReadAll(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	if err := s.WriteLooseObject(ctx, b.ID(), b.Kind(), raw, t1); err != nil {
		t.Fatalf("WriteLooseObject: %v", err)
	}
	if touched[b.ID().String()[:2]] != 1 {
		t.Fatalf("expected OnTouchShard invoked once for %s, got %v", b.ID().String()[:2], touched)
	}
	t2 := t1.Add(time.Hour)
	if err := s.UpdateLooseAge(ctx, b.ID(), t2); err != nil {
		t.Fatalf("UpdateLooseAge: %v", err)
	}
	gotAge, err := s.Age(ctx, b.ID())
	if err != nil || !gotAge.Equal(t2) {
		t.Fatalf("Age() = %v (err=%v), want %v", gotAge, err, t2)
	}
}

func TestFinalizeExistingLooseFileOutcomeUnknownRenameCompleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")
	s, err := Open(context.Background(), dir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("existing-loose-mtime\n"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := object.ReadAll(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	if err := s.WriteObject(ctx, b.ID(), b.Kind(), raw, t0); err != nil {
		t.Fatalf("initial WriteObject: %v", err)
	}

	// 1. Single-link existing file with newer modTime updates mtime in place via Chtimes (zero rename) -> RenameCompleted == false.
	s.syncDir = func(string) error {
		return errors.New("injected loose syncDir failure")
	}
	errSingle := s.WriteObject(ctx, b.ID(), b.Kind(), raw, t0.Add(time.Minute))
	var ouSingle *object.OutcomeUnknownError
	if !errors.Is(errSingle, object.ErrOutcomeUnknown) || !errors.As(errSingle, &ouSingle) || ouSingle.RenameCompleted {
		t.Fatalf("single-link finalizeExistingLooseFile = %+v (%v), want OutcomeUnknownError{RenameCompleted: false}", ouSingle, errSingle)
	}

	// 2. Hard-linked existing file with newer modTime breaks the link via temp+rename -> RenameCompleted == true.
	finalPath, err := ObjectPath(dir, b.ID())
	if err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(t.TempDir(), "linked-copy")
	if err := os.Link(finalPath, linkPath); err != nil {
		t.Skipf("os.Link unsupported on test filesystem: %v", err)
	}
	errLinked := s.WriteObject(ctx, b.ID(), b.Kind(), raw, t0.Add(2*time.Minute))
	var ouLinked *object.OutcomeUnknownError
	if !errors.Is(errLinked, object.ErrOutcomeUnknown) || !errors.As(errLinked, &ouLinked) || !ouLinked.RenameCompleted {
		t.Fatalf("hard-linked finalizeExistingLooseFile = %+v (%v), want OutcomeUnknownError{RenameCompleted: true}", ouLinked, errLinked)
	}
}

type cancelAfterEntryLooseTree struct {
	filetree.Tree
	cancel func()
}

func (t *cancelAfterEntryLooseTree) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	t.cancel()
	return t.Tree.Open(ctx, p)
}
func (t *cancelAfterEntryLooseTree) Lstat(ctx context.Context, p string) (filetree.EntryInfo, error) {
	t.cancel()
	return t.Tree.Lstat(ctx, p)
}
func (t *cancelAfterEntryLooseTree) ReadDir(ctx context.Context, p string) ([]filetree.EntryInfo, error) {
	if p != "" {
		t.cancel()
	}
	return t.Tree.ReadDir(ctx, p)
}
func (t *cancelAfterEntryLooseTree) AddFile(ctx context.Context, p string, d []byte, o filetree.WriteOptions) error {
	t.cancel()
	return t.Tree.AddFile(ctx, p, d, o)
}
func (t *cancelAfterEntryLooseTree) Remove(ctx context.Context, p string) error {
	t.cancel()
	return t.Tree.Remove(ctx, p)
}

func TestLooseFormatAdmissionPublishIfAbsentCollisionAndCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")
	st, err := Open(ctx, dir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	mem := filetree.NewMem(filetree.MemOptions{})
	treeSt, err := OpenTree(ctx, mem, object.SHA1, Options{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Format mismatch rejected across WriteObject, WriteLooseObject, WriteObjectStream, UpdateAge, UpdateLooseAge.
	sha256Blob, err := object.NewBlob(ctx, object.SHA256, object.NewBytesContent([]byte("wrong-format")))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Store{st, treeSt} {
		if err := s.WriteObject(ctx, sha256Blob.ID(), object.KindBlob, []byte("wrong-format"), time.Time{}); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("WriteObject(SHA256 on SHA1 store) = %v, want ErrFormatMismatch", err)
		}
		if err := s.WriteLooseObject(ctx, sha256Blob.ID(), object.KindBlob, []byte("wrong-format"), time.Time{}); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("WriteLooseObject(SHA256 on SHA1 store) = %v, want ErrFormatMismatch", err)
		}
		if err := s.WriteObjectStream(ctx, sha256Blob.ID(), object.KindBlob, 12, bytes.NewReader([]byte("wrong-format")), time.Time{}); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("WriteObjectStream(SHA256 on SHA1 store) = %v, want ErrFormatMismatch", err)
		}
		if err := s.UpdateAge(ctx, sha256Blob.ID(), time.Now()); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("UpdateAge(SHA256 on SHA1 store) = %v, want ErrFormatMismatch", err)
		}
		if err := s.UpdateLooseAge(ctx, sha256Blob.ID(), time.Now()); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("UpdateLooseAge(SHA256 on SHA1 store) = %v, want ErrFormatMismatch", err)
		}
	}

	// 2. Concurrent collision during publishLooseTemp (finalPath appears while encoding payload) is caught without overwriting!
	bOrig, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("payload-A")))
	origPath, err := ObjectPath(dir, bOrig.ID())
	if err != nil {
		t.Fatal(err)
	}
	// Stream reader plants bOrig on disk mid-encode so writeLooseStreamAt enters publishLooseTemp with finalPath newly created!
	plantingDone := false
	collidingPayload := []byte("payload-B") // same length 9, different bytes!
	plantReader := readerFunc(func(p []byte) (int, error) {
		if !plantingDone {
			plantingDone = true
			if wErr := st.WriteObject(ctx, bOrig.ID(), object.KindBlob, []byte("payload-A"), time.Time{}); wErr != nil {
				return 0, wErr
			}
			n := copy(p, collidingPayload)
			return n, io.EOF
		}
		return 0, io.EOF
	})
	colErr := st.WriteObjectStream(ctx, bOrig.ID(), object.KindBlob, uint64(len(collidingPayload)), plantReader, time.Time{})
	if !errors.Is(colErr, object.ErrIDCollision) {
		t.Fatalf("concurrent colliding publishLooseTemp = %v, want ErrIDCollision", colErr)
	}
	gotObj, err := st.Object(ctx, bOrig.ID())
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := object.ReadAll(ctx, gotObj)
	if err != nil || string(gotBytes) != "payload-A" {
		t.Fatalf("existing loose object overwritten on collision: (%q, %v)", gotBytes, err)
	}
	// Verify 0o444 deletion succeeds cleanly via Delete and leaves file absent.
	if err := st.Delete(ctx, bOrig.ID()); err != nil {
		t.Fatalf("Delete(0o444 loose object): %v", err)
	}
	if _, err := os.Lstat(origPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected 0o444 loose file unlinked, Lstat = %v", err)
	}

	// 3. Mid-flight ctx cancellation inside filetree.Tree returns context.Canceled without object.ErrStorageFailure!
	if err := treeSt.WriteObject(ctx, bOrig.ID(), object.KindBlob, []byte("payload-A"), time.Time{}); err != nil {
		t.Fatal(err)
	}
	checkNoStorageFailureOnCancel := func(name string, run func(context.Context, *Store) error) {
		t.Helper()
		cctx, cancel := context.WithCancel(ctx)
		ct := &cancelAfterEntryLooseTree{Tree: mem, cancel: cancel}
		cs, oErr := OpenTree(ctx, ct, object.SHA1, Options{})
		if oErr != nil {
			t.Fatal(oErr)
		}
		err := run(cctx, cs)
		if !errors.Is(err, context.Canceled) || errors.Is(err, object.ErrStorageFailure) {
			t.Fatalf("%s mid-flight cancel = %v, want context.Canceled without ErrStorageFailure", name, err)
		}
	}
	checkNoStorageFailureOnCancel("StoredSize", func(c context.Context, s *Store) error {
		_, err := s.StoredSize(c, bOrig.ID())
		return err
	})
	checkNoStorageFailureOnCancel("Each", func(c context.Context, s *Store) error {
		return s.Each(c, func(object.ID) error { return nil })
	})
	checkNoStorageFailureOnCancel("WriteObject", func(c context.Context, s *Store) error {
		b2, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("payload-new")))
		return s.WriteObject(c, b2.ID(), object.KindBlob, []byte("payload-new"), time.Time{})
	})
	checkNoStorageFailureOnCancel("Delete", func(c context.Context, s *Store) error {
		return s.Delete(c, bOrig.ID())
	})
	checkNoStorageFailureOnCancel("VerifyPhysical", func(c context.Context, s *Store) error {
		_, err := s.VerifyPhysical(c)
		return err
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
