package objmem

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

type rawSHA1VerifyingContent []byte

func (c rawSHA1VerifyingContent) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(c)), nil
}

func (c rawSHA1VerifyingContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h, err := object.NewRawHasher(object.SHA1)
	if err != nil {
		return nil, err
	}
	return &rawSHA1VerifyingReader{rest: c, hasher: h}, nil
}

type rawSHA1VerifyingReader struct {
	rest   []byte
	hasher *object.RawHasher
	done   bool
}

func (r *rawSHA1VerifyingReader) Read(p []byte) (int, error) {
	if len(r.rest) == 0 {
		if !r.done {
			r.done = true
			if _, err := r.hasher.SumID(); err != nil {
				return 0, err
			}
		}
		return 0, io.EOF
	}
	n := copy(p, r.rest)
	_, _ = r.hasher.Write(r.rest[:n])
	r.rest = r.rest[n:]
	if len(r.rest) == 0 && !r.done {
		r.done = true
		if _, err := r.hasher.SumID(); err != nil {
			return n, err
		}
	}
	return n, nil
}

func (r *rawSHA1VerifyingReader) Close() error { return nil }

func TestMemStoreSourceAndPersistence(t *testing.T) {
	ctx := context.Background()
	if _, err := New(object.FormatUnset, Options{}); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewStoreWithOptions(FormatUnset) got %v, want ErrInvalidID", err)
	}

	if !DefaultOptions().VerifyDuplicates {
		t.Fatal("DefaultOptions().VerifyDuplicates = false, want true")
	}
	s, storeErr := New(object.SHA1, DefaultOptions())
	if storeErr != nil {
		t.Fatalf("New: %v", storeErr)
	}
	if s.Format() != object.SHA1 {
		t.Fatalf("Format() = %v, want sha1", s.Format())
	}

	// Build a complete unpersisted subgraph: Blob -> Tree -> Commit -> Tag.
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("hello world\n")))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := object.NewEntry("greeting.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewBytesContent([]byte("initial commit\n")),
	})
	if err != nil {
		t.Fatal(err)
	}
	tag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewBytesContent([]byte("release v1.0.0\n")),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Before Persist, unpersisted objects are not in store membership (REQ-object-store-membership).
	if has, err := s.Has(ctx, tag.ID()); err != nil || has {
		t.Fatalf("Has before Persist got (%v, %v), want (false, nil)", has, err)
	}

	// Persist the root tag; batchplan.CollectPersistBatch persists blob, tree, commit, tag bottom-up.
	if err := s.Persist(ctx, tag); err != nil {
		t.Fatalf("Persist(tag) failed: %v", err)
	}

	// Re-persisting identical objects succeeds idempotently (REQ-object-store-persist-compare).
	if err := s.Persist(ctx, tag, blob); err != nil {
		t.Fatalf("idempotent Persist failed: %v", err)
	}

	// Persisting an object with the same ID but different kind or payload bytes fails with ErrIDCollision.
	spoofedBlob, err := object.NewLazyObject(blob.ID(), object.KindBlob, object.NewBytesContent([]byte("tampered\n")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, spoofedBlob); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist with tampered payload got %v, want ErrIDCollision", err)
	}
	spoofedKind, err := object.NewLazyObject(blob.ID(), object.KindTree, object.NewBytesContent([]byte("hello world\n")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, spoofedKind); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist with mismatched kind got %v, want ErrIDCollision", err)
	}

	// Intra-batch ID collision: two unpersisted objects with the same ID and different payloads or kinds in one Persist call.
	unheldID, _ := object.ParseID(object.SHA1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	dup1, _ := object.NewLazyObject(unheldID, object.KindBlob, object.NewBytesContent([]byte("payload-1")), nil)
	dup2, _ := object.NewLazyObject(unheldID, object.KindBlob, object.NewBytesContent([]byte("payload-2")), nil)
	if err := s.Persist(ctx, dup1, dup2); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("intra-batch Persist collision got %v, want ErrIDCollision", err)
	}

	// Child capability colliding with an already-held object (blob.ID() with tampered payload inside an unpersisted tree).
	spoofedEntry, _ := object.NewEntry("tampered.txt", object.ModeRegular, spoofedBlob)
	treeWithSpoofedChild, _ := object.NewTree(ctx, object.SHA1, []object.Entry{spoofedEntry})
	if err := s.Persist(ctx, treeWithSpoofedChild); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("Persist(treeWithSpoofedChild) got %v, want ErrIDCollision", err)
	}

	// Persisting an object of the wrong hash format fails with ErrFormatMismatch.
	sha256Blob, err := object.NewBlob(ctx, object.SHA256, object.NewBytesContent([]byte("sha256")))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, sha256Blob); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Persist with SHA256 blob got %v, want ErrFormatMismatch", err)
	}

	// Verify SHA-1DC collision attack is rejected and never stored (REQ-object-store-collision-no-store).
	shatteredPrefix, err := base64.StdEncoding.DecodeString(
		"JVBERi0xLjMKJeLjz9MKCgoxIDAgb2JqCjw8L1dpZHRoIDIgMCBSL0hlaWdodCAzIDAgUi9UeXBlIDQgMCBSL1N1YnR5cGUgNSAwIFIvRmlsdGVyIDYgMCBSL0NvbG9yU3BhY2UgNyAwIFIvTGVuZ3RoIDggMCBSL0JpdHNQZXJDb21wb25lbnQgOD4+CnN0cmVhbQr/2P/+ACRTSEEtMSBpcyBkZWFkISEhISGFL+wJIzl1nDmxocY8TJfh//4Bc0bckWa2fhGPApq2IbJWD/nKZ8yox/hbqEx5AwwrPeIY+G2zqQkB1d9FwU8m/t+z3DjpasIv571yjw5FvOBG0jxXD+sUE5i7VS71oKgr4zH+pIA3uLXXHw4zLt+TrDUA603cDezBqGR5DHgsdiFWYN0wl5HQa9CvP5jNpLxGKbE=",
	)
	if err != nil {
		t.Fatal(err)
	}
	rawHasher, err := object.NewRawHasher(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = rawHasher.Write(shatteredPrefix)
	_, rawCollErr := rawHasher.SumID()
	var collDetails *object.CollisionDetectedError
	if !errors.Is(rawCollErr, object.ErrCollisionDetected) || !errors.As(rawCollErr, &collDetails) || !collDetails.SHA1.IsSet() {
		t.Fatalf("expected SHA-1DC collision on shattered prefix, got %v", rawCollErr)
	}
	attackID := collDetails.SHA1
	attackObj, err := object.NewLazyObject(attackID, object.KindBlob, rawSHA1VerifyingContent(shatteredPrefix), nil)
	if err != nil {
		t.Fatal(err)
	}
	bystanderBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("collision-batch-bystander\n")))
	if err != nil {
		t.Fatal(err)
	}
	pErr := s.Persist(ctx, bystanderBlob, attackObj)
	var gotColl *object.CollisionDetectedError
	if !errors.Is(pErr, object.ErrCollisionDetected) || !errors.As(pErr, &gotColl) || gotColl.SHA1 != attackID {
		t.Fatalf("Persist(shattered prefix) = %v, want ErrCollisionDetected for %v", pErr, attackID)
	}
	for _, unheldID := range []object.ID{attackID, bystanderBlob.ID()} {
		if has, hErr := s.Has(ctx, unheldID); hErr != nil || has {
			t.Fatalf("object %v must not be held after ErrCollisionDetected: has=%v err=%v", unheldID, has, hErr)
		}
		if _, oErr := s.Object(ctx, unheldID); !errors.Is(oErr, object.ErrNotFound) {
			t.Fatalf("Object(%v) after ErrCollisionDetected = %v, want ErrNotFound", unheldID, oErr)
		}
	}

	// Verify lazy reading and child navigation through s.Object (REQ-object-source-header, REQ-object-source-content, REQ-object-source-live-read).
	readTagObj, err := s.Object(ctx, tag.ID())
	if err != nil {
		t.Fatalf("Object(tag): %v", err)
	}
	readTag := readTagObj.(object.Tag)
	readTarget, err := readTag.Target(ctx)
	if err != nil {
		t.Fatalf("readTag.Target: %v", err)
	}
	readCommit := readTarget.(object.Commit)
	readTree, err := readCommit.Tree(ctx)
	if err != nil {
		t.Fatalf("readCommit.Tree: %v", err)
	}
	entries, err := readTree.Entries(ctx)
	if err != nil || len(entries) != 1 {
		t.Fatalf("readTree.Entries got (%v, %v)", entries, err)
	}
	entryObj, ok := entries[0].Object()
	if !ok {
		t.Fatalf("expected entry.Object() to return bound lazy blob")
	}
	wholeBytes, err := object.ReadAll(ctx, entryObj)
	if err != nil || string(wholeBytes) != "hello world\n" {
		t.Fatalf("ReadAll got (%q, %v)", string(wholeBytes), err)
	}

	// Test ResolvePrefix and Each (default MinPrefixHexLen=0 allows 0..HexSize prefixes; opt-in MinPrefixHexLen=4 rejects <4).
	resolved, err := s.ResolvePrefix(ctx, blob.ID().String()[:6])
	if err != nil || resolved != blob.ID() {
		t.Fatalf("ResolvePrefix got (%s, %v), want (%s, nil)", resolved, err, blob.ID())
	}
	if _, err := s.ResolvePrefix(ctx, ""); !errors.Is(err, object.ErrAmbiguousPrefix) {
		t.Fatalf("ResolvePrefix(\"\") with MinPrefixHexLen=0 got %v, want ErrAmbiguousPrefix", err)
	}
	if _, err := s.ResolvePrefix(ctx, "zzzz"); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("ResolvePrefix(non-hex) got %v, want ErrInvalidPrefix", err)
	}
	sMin4, err := New(object.SHA1, Options{VerifyDuplicates: true, MinPrefixHexLen: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sMin4.ResolvePrefix(ctx, ""); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("ResolvePrefix(\"\") with MinPrefixHexLen=4 got %v, want ErrInvalidPrefix", err)
	}
	if _, err := sMin4.ResolvePrefix(ctx, "abc"); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("ResolvePrefix(<4 chars with MinPrefixHexLen=4) got %v, want ErrInvalidPrefix", err)
	}
	var allIDs []object.ID
	if err := s.Each(ctx, func(id object.ID) error {
		allIDs = append(allIDs, id)
		return nil
	}); err != nil {
		t.Fatalf("Each failed: %v", err)
	}
	if len(allIDs) != 4 {
		t.Fatalf("Each yielded %d IDs, want 4", len(allIDs))
	}

	// Deleting an object while an open stream is reading from it surfaces ErrStale on subsequent Read.
	tempBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, tempBlob); err != nil {
		t.Fatal(err)
	}
	streamObj, err := s.Object(ctx, tempBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	rc, err := streamObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	buf := make([]byte, 2)
	if _, err := io.ReadFull(rc, buf); err != nil || string(buf) != "ab" {
		t.Fatalf("initial stream read got (%q, %v)", string(buf), err)
	}
	if err := s.Delete(ctx, tempBlob.ID()); err != nil {
		t.Fatalf("Delete(tempBlob): %v", err)
	}
	if _, err := rc.Read(buf); !errors.Is(err, object.ErrStale) {
		t.Fatalf("Read after Delete got %v, want ErrStale", err)
	}
}

func TestMemStoreConcurrentOperations(t *testing.T) {
	ctx := context.Background()
	if !DefaultOptions().VerifyDuplicates {
		t.Fatal("DefaultOptions().VerifyDuplicates = false, want true")
	}
	s, storeErr2 := New(object.SHA1, DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("New: %v", storeErr2)
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			data := []byte{byte(worker), 'c', 'o', 'n', 'c', 'u', 'r', 'r', 'e', 'n', 't'}
			b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(data))
			if err != nil {
				t.Errorf("NewBlob: %v", err)
				return
			}
			if err := s.Persist(ctx, b); err != nil {
				t.Errorf("Persist: %v", err)
				return
			}
			obj, err := s.Object(ctx, b.ID())
			if err != nil {
				t.Errorf("Object: %v", err)
				return
			}
			got, err := object.ReadAll(ctx, obj)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("ReadAll got (%q, %v)", got, err)
				return
			}
		}(i)
	}
	wg.Wait()
}

func FuzzMemStorePrefixAndPersist(f *testing.F) {
	f.Add([]byte("alpha"), "a")
	f.Add([]byte(""), "")
	f.Add([]byte("0123456789abcdef"), "e69d")

	f.Fuzz(func(t *testing.T, payload []byte, prefix string) {
		ctx := context.Background()
		if !DefaultOptions().VerifyDuplicates {
			t.Fatal("DefaultOptions().VerifyDuplicates = false, want true")
		}
		s, storeErr3 := New(object.SHA1, DefaultOptions())
		if storeErr3 != nil {
			t.Fatalf("New: %v", storeErr3)
		}
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}
		if err := s.Persist(ctx, b); err != nil {
			t.Fatalf("Persist: %v", err)
		}
		has, err := s.Has(ctx, b.ID())
		if err != nil || !has {
			t.Fatalf("Has after Persist = (%v, %v)", has, err)
		}
		resolved, err := s.ResolvePrefix(ctx, prefix)
		if err == nil {
			if resolved != b.ID() {
				t.Fatalf("ResolvePrefix(%q) = %s, want %s", prefix, resolved, b.ID())
			}
		} else if !errors.Is(err, object.ErrInvalidPrefix) && !errors.Is(err, object.ErrNotFound) {
			t.Fatalf("unexpected ResolvePrefix error: %v", err)
		}
	})
}

type memStateMachine struct {
	ctx   context.Context
	store *Store
	model map[object.ID][]byte
	pool  []object.Object
}

func (m *memStateMachine) Check(t *rapid.T) {
	var gotIDs []object.ID
	if err := m.store.Each(m.ctx, func(id object.ID) error {
		gotIDs = append(gotIDs, id)
		return nil
	}); err != nil {
		t.Fatalf("Each: %v", err)
	}
	wantIDs := slices.Collect(maps.Keys(m.model))
	object.SortIDs(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("Each = %v, want %v", gotIDs, wantIDs)
	}
	for _, id := range wantIDs {
		ok, err := m.store.Has(m.ctx, id)
		if err != nil || !ok {
			t.Fatalf("Has(%s) = (%v, %v)", id, ok, err)
		}
		obj, err := m.store.Object(m.ctx, id)
		if err != nil {
			t.Fatalf("Object(%s): %v", id, err)
		}
		data, err := object.ReadAll(m.ctx, obj)
		if err != nil || !bytes.Equal(data, m.model[id]) {
			t.Fatalf("ReadAll(%s) = (%q, %v), want %q", id, data, err, m.model[id])
		}
		resolved, err := m.store.ResolvePrefix(m.ctx, id.String())
		if err != nil || resolved != id {
			t.Fatalf("ResolvePrefix(%s) = (%s, %v)", id, resolved, err)
		}
	}
}

func (m *memStateMachine) PersistBlob(t *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")]
	data, _ := object.ReadAll(m.ctx, obj)
	if err := m.store.Persist(m.ctx, obj); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	m.model[obj.ID()] = data
}

func (m *memStateMachine) DeleteBlob(t *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")]
	if err := m.store.Delete(m.ctx, obj.ID()); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	delete(m.model, obj.ID())
}

func TestRapidMemStoreDifferentialStateMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var pool []object.Object
	for i := range 6 {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(strings.Repeat("mem-blob-", i+1))))
		if err != nil {
			t.Fatal(err)
		}
		pool = append(pool, b)
	}
	rapid.Check(t, func(rt *rapid.T) {
		s, err := New(object.SHA1, DefaultOptions())
		if err != nil {
			rt.Fatalf("New: %v", err)
		}
		sm := &memStateMachine{
			ctx:   ctx,
			store: s,
			model: make(map[object.ID][]byte),
			pool:  pool,
		}
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}
