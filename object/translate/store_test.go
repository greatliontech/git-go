package translate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/signature"
)

func TestOpeningAdmissionAndHistoryPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	base := newFakeMemStore(object.SHA1)

	// Configured promisor remote ALONE without held promisor objects, promised IDs, or .promisor evidence IS ADMITTED (REQ-object-translate-history-admission).
	base.promisorConfigured = true
	tsOn, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatalf("PromisorConfigured alone should be admitted: %v", err)
	}

	// Shallow boundary, promisor objects, promised IDs, and promisor sidecar evidence each fail open with ErrTranslationUnavailable (REQ-object-translate-history-admission),
	// both directly and when wrapped in promisor.NewReader or shallow.WithSource decorators.
	sampleID := mustID(t, object.SHA1, 0x51)
	noopFetcher := promisor.FetcherFunc(func(context.Context, ...object.ID) error { return nil })

	shallowStore := newFakeMemStore(object.SHA1)
	shallowStore.shallow = []object.ID{sampleID}
	if _, err := OpenTranslatingStore(ctx, shallowStore, OpenOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("shallow open err = %v, want ErrTranslationUnavailable", err)
	}
	wrappedShallow := shallow.WithSource(shallowStore, shallowStore)
	if _, err := NewTranslatingReader(ctx, promisor.NewReader(wrappedShallow, noopFetcher), ReaderOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("wrapped shallow NewTranslatingReader err = %v, want ErrTranslationUnavailable", err)
	}

	promObjStore := newFakeMemStore(object.SHA1)
	promObjStore.promisorHeld = []object.ID{sampleID}
	if _, err := OpenTranslatingStore(ctx, promObjStore, OpenOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("promisorHeld open err = %v, want ErrTranslationUnavailable", err)
	}
	wrappedProm := shallow.WithSource(promisor.NewReader(promObjStore, noopFetcher), promObjStore)
	if _, err := NewTranslatingReader(ctx, wrappedProm, ReaderOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("wrapped promisorHeld NewTranslatingReader err = %v, want ErrTranslationUnavailable", err)
	}

	promisedStore := newFakeMemStore(object.SHA1)
	promisedStore.promised[sampleID] = true
	if _, err := OpenTranslatingStore(ctx, promisedStore, OpenOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("promised open err = %v, want ErrTranslationUnavailable", err)
	}
	if _, err := NewTranslatingReader(ctx, promisor.NewReader(promisedStore, noopFetcher), ReaderOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("wrapped promised NewTranslatingReader err = %v, want ErrTranslationUnavailable", err)
	}

	evStore := newFakeMemStore(object.SHA1)
	evStore.promisorEvidence = "pack-empty.promisor"
	if _, err := OpenTranslatingStore(ctx, evStore, OpenOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("promisorEvidence open err = %v, want ErrTranslationUnavailable", err)
	}
	if _, err := NewTranslatingReader(ctx, promisor.NewReader(evStore, noopFetcher), ReaderOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("wrapped promisorEvidence NewTranslatingReader err = %v, want ErrTranslationUnavailable", err)
	}

	// ChangeShallow(non-empty replacement) and PersistPromisor fail with ErrTranslationUnavailable before mutating store (REQ-object-translate-publish-history-refusal).
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("never-persisted"))
	ssOn, ok := object.UnwrapAs[shallow.Store](tsOn)
	if !ok {
		t.Fatalf("expected UnwrapAs[shallow.Store](tsOn) to succeed")
	}
	if _, err := ssOn.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{sampleID},
		Objects:     []object.Object{blob},
	}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("ChangeShallow non-empty err = %v, want ErrTranslationUnavailable", err)
	}
	psOn, ok := object.UnwrapAs[promisor.Persister](tsOn)
	if !ok {
		t.Fatalf("expected UnwrapAs[promisor.Persister](tsOn) to succeed")
	}
	if err := psOn.PersistPromisor(ctx, blob); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("PersistPromisor err = %v, want ErrTranslationUnavailable", err)
	}
	if held, _ := base.Has(ctx, blob.ID()); held {
		t.Fatalf("refused shallow/promisor publish must not persist objects")
	}

	// UnwrapStore returns the underlying native store/reader while CapabilityInterceptor guards write and format-dependent seams.
	if object.UnwrapStore(tsOn) != base || object.UnwrapStore(tsOn.TranslatingReader) != base {
		t.Fatalf("expected UnwrapStore to return base on TranslatingStore and TranslatingReader")
	}
	if tsOn.Store() != base {
		t.Fatalf("tsOn.Store() = %v, want %v", tsOn.Store(), base)
	}
}

func TestTranslatedReadsIdentityLimitsErrorsAndNavigation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	base := newFakeMemStore(object.SHA1)
	ts, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	// Persist a blob -> tree -> commit graph and verify pairs & compatibility child navigation!
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("file content\n"))
	entry, _ := object.NewEntry("readme.md", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    testIdent(),
		Committer: testIdent(),
		Message:   object.NewStringContent("Initial commit\n"),
	})

	if err := ts.Persist(ctx, commit); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	pairs, err := ts.Table().(*MemoryTable).Pairs(ctx)
	if err != nil || len(pairs) != 3 {
		t.Fatalf("expected 3 pairs (blob, tree, commit), got (%v, %v)", pairs, err)
	}

	// Compat IDs are NOT held by Has or yielded by Each/ListPrefix (REQ-object-translate-ordinary, REQ-object-translate-listings, REQ-object-translate-native-boundaries).
	compatCommitID, err := ts.MapID(ctx, commit.ID(), object.SHA256)
	if err != nil {
		t.Fatalf("MapID commit: %v", err)
	}
	if _, err := ts.Has(ctx, compatCommitID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Has(compatID) err = %v, want ErrFormatMismatch", err)
	}
	var listed []object.ID
	if err := ts.Each(ctx, func(id object.ID) error {
		listed = append(listed, id)
		return nil
	}); err != nil || len(listed) != 3 {
		t.Fatalf("Each() = (%v, %v), want 3 native IDs", listed, err)
	}

	// Read compatibility Commit and traverse .Tree(ctx) -> .Entry(ctx, "readme.md") -> Blob content!
	compatCommit, err := ts.Commit(ctx, compatCommitID)
	if err != nil {
		t.Fatalf("ts.Commit(compatCommitID): %v", err)
	}
	compatTree, err := compatCommit.Tree(ctx)
	if err != nil {
		t.Fatalf("compatCommit.Tree: %v", err)
	}
	if compatTree.Format() != object.SHA256 {
		t.Fatalf("compatTree.Format() = %v, want SHA256", compatTree.Format())
	}
	compatEntry, err := compatTree.Entry(ctx, "readme.md")
	if err != nil {
		t.Fatalf("compatTree.Entry: %v", err)
	}
	compatBlobObj, ok := compatEntry.Object()
	if !ok {
		t.Fatalf("expected bound compat blob object")
	}
	gotBlobBytes, err := object.ReadAll(ctx, compatBlobObj)
	if err != nil || string(gotBlobBytes) != "file content\n" {
		t.Fatalf("compat blob ReadAll = (%q, %v)", string(gotBlobBytes), err)
	}

	// Header reports converted size (SHA-256 commit has 64-hex tree vs 40-hex SHA-1 tree, +24 bytes!) (REQ-object-translate-header).
	_, nativeCommitSize, err := ts.Header(ctx, commit.ID())
	if err != nil {
		t.Fatalf("Header native: %v", err)
	}
	_, compatCommitSize, err := ts.Header(ctx, compatCommitID)
	if err != nil {
		t.Fatalf("Header compat: %v", err)
	}
	if compatCommitSize != nativeCommitSize+24 {
		t.Fatalf("compatCommitSize = %d, want nativeCommitSize+24 (%d)", compatCommitSize, nativeCommitSize+24)
	}

	// Absent or null IDs of either format fail with ErrInvalidLookupArgument BEFORE observing cancellation (REQ-object-translate-absent).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	nullSHA256, _ := object.SHA256.NullID()
	for _, badID := range []object.ID{{}, nullSHA256} {
		if _, err := ts.Object(canceledCtx, badID); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("Object(%v) with canceled ctx = %v, want ErrInvalidLookupArgument", badID, err)
		}
	}
	// MapID of absent returns absent without lookup when uncancelled (REQ-object-translate-map-absent).
	if mappedAbsent, err := ts.MapID(ctx, object.ID{}, object.SHA256); err != nil || mappedAbsent.IsSet() {
		t.Fatalf("MapID(unset) = (%v, %v), want unset", mappedAbsent, err)
	}
	if mappedNull, err := ts.MapID(ctx, nullSHA256, object.SHA1); err != nil || !mappedNull.IsNull() || mappedNull.Format() != object.SHA1 {
		t.Fatalf("MapID(null256 -> SHA1) = (%v, %v), want SHA1 null", mappedNull, err)
	}

	// Stream identity when recorded pair disagrees with computed ID (REQ-object-translate-stream-identity).
	forgedNative, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("forged payload"))
	base.putRaw(forgedNative.ID(), object.KindBlob, []byte("forged payload"))
	wrongCompatID := mustID(t, object.SHA256, 0xee)
	if err := ts.Table().PutPairs(ctx, Pair{StorageID: forgedNative.ID(), CompatID: wrongCompatID}); err != nil {
		t.Fatalf("PutPairs forged pair: %v", err)
	}

	// Stream read MUST deliver all 14 converted bytes in order and THEN fail instead of io.EOF!
	rc, err := ts.OpenStream(ctx, wrongCompatID)
	if err != nil {
		t.Fatalf("OpenStream forged: %v", err)
	}
	defer func() { _ = rc.Close() }()
	buf := make([]byte, 64)
	n1, err1 := rc.Read(buf)
	if err1 != nil || string(buf[:n1]) != "forged payload" {
		t.Fatalf("first stream Read = (%d, %q, %v), want 14 bytes of derived payload", n1, string(buf[:n1]), err1)
	}
	n2, err2 := rc.Read(buf)
	if n2 != 0 || !errors.Is(err2, ErrTranslationConflict) {
		t.Fatalf("terminal stream Read = (%d, %v), want (0, ErrTranslationConflict)", n2, err2)
	}

	// Missing and promised native objects preserve ErrNotFound / ErrPromised with CompatID + NativeID (REQ-object-translate-read-missing, REQ-object-translate-read-error-data).
	missingNative := mustID(t, object.SHA1, 0x71)
	missingCompat := mustID(t, object.SHA256, 0x72)
	promisedNative := mustID(t, object.SHA1, 0x73)
	promisedCompat := mustID(t, object.SHA256, 0x74)
	base.promised[promisedNative] = true
	_ = ts.Table().PutPairs(ctx,
		Pair{StorageID: missingNative, CompatID: missingCompat},
		Pair{StorageID: promisedNative, CompatID: promisedCompat},
	)

	_, err = ts.Object(ctx, missingCompat)
	var nfErr *object.MissingObjectError
	if gotNat, ok := ExtractTranslatedNativeID(err); !errors.As(err, &nfErr) || nfErr.ID != missingCompat || !ok || gotNat != missingNative {
		t.Fatalf("missing native Object err = %#v (%v)", nfErr, err)
	}
	_, err = ts.Object(ctx, promisedCompat)
	var pmErr *promisor.PromisedError
	if gotNat, ok := ExtractTranslatedNativeID(err); !errors.As(err, &pmErr) || pmErr.ID != promisedCompat || !ok || gotNat != promisedNative {
		t.Fatalf("promised native Object err = %#v (%v)", pmErr, err)
	}
}

func TestPersistAndRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	base := newFakeMemStore(object.SHA1)
	ts, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	blobA, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alpha\n"))
	entryA, _ := object.NewEntry("a.txt", object.ModeRegular, blobA)
	tree1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entryA})
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree1,
		Author:    testIdent(),
		Committer: testIdent(),
		Message:   object.NewStringContent("c1\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree1,
		Parents:   []object.Commit{c1},
		Author:    testIdent(),
		Committer: testIdent(),
		Message:   object.NewStringContent("c2\n"),
	})

	// Put c1, tree1, blobA directly in base WITHOUT table entries, then Persist c2:
	// Persist must recursively derive pairs for c2 AND its store-held dependencies (c1, tree1, blobA) (REQ-object-translate-publish-dependencies)!
	_ = base.Persist(ctx, c1)
	if err := ts.Persist(ctx, c2); err != nil {
		t.Fatalf("ts.Persist(c2): %v", err)
	}
	pairs, err := ts.Table().(*MemoryTable).Pairs(ctx)
	if err != nil || len(pairs) != 4 {
		t.Fatalf("expected 4 recursively derived pairs (blobA, tree1, c1, c2), got (%v, %v)", pairs, err)
	}

	compatBlobA, _ := ts.MapID(ctx, blobA.ID(), object.SHA256)

	// Repeated Persist repairs a missing pair even when object already exists in store (REQ-object-translate-publish-retry).
	_ = ts.Table().(TableReplacer).ReplaceAll(ctx)
	if _, err := ts.MapID(ctx, blobA.ID(), object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("expected blobA unmapped after clearing table")
	}
	if err := ts.Persist(ctx, blobA); err != nil {
		t.Fatalf("Persist retry on held blobA: %v", err)
	}
	if got, err := ts.MapID(ctx, blobA.ID(), object.SHA256); err != nil || got != compatBlobA {
		t.Fatalf("Persist retry did not repair missing pair: (%v, %v)", got, err)
	}

	// Test Persist failure when store.Persist fails AFTER table union (REQ-object-translate-publish-failure, REQ-object-translate-truthful).
	blobFail, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("store-write-fails\n"))
	base.persistErr = &object.StorageFailureError{Cause: errors.New("disk full")}
	err = ts.Persist(ctx, blobFail)
	base.persistErr = nil
	if !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Persist failure after table union = %v, want ErrStorageFailure", err)
	}
}

func FuzzTranslatingStoreInvariants(f *testing.F) {
	f.Add([]byte("alpha"), []byte("beta"), true, false)
	f.Add([]byte(""), []byte("second\x00blob"), false, true)
	f.Add([]byte("same"), []byte("same"), true, true)

	f.Fuzz(func(t *testing.T, payloadA, payloadB []byte, sha1Storage, injectStoreFail bool) {
		ctx := context.Background()
		storageFmt := object.SHA1
		if !sha1Storage {
			storageFmt = object.SHA256
		}
		compatFmt, err := OppositeFormat(storageFmt)
		if err != nil {
			t.Fatalf("OppositeFormat: %v", err)
		}

		base := newFakeMemStore(storageFmt)
		tbl, err := NewMemoryTable(storageFmt, "fuzz-table")
		if err != nil {
			t.Fatalf("NewMemoryTable: %v", err)
		}
		ts, err := OpenTranslatingStore(ctx, base, OpenOptions{
			Table: tbl,
		})
		if err != nil {
			t.Fatalf("OpenTranslatingStore: %v", err)
		}

		// Opening must leave store and table empty (REQ-object-translate-open-readonly).
		initialPairs, err := tbl.Pairs(ctx)
		if err != nil || len(initialPairs) != 0 {
			t.Fatalf("open mutated table: (%v, %v)", initialPairs, err)
		}

		blobA, err := object.NewBlob(ctx, storageFmt, object.NewBytesContent(payloadA))
		if err != nil {
			t.Fatalf("NewBlob A: %v", err)
		}
		blobB, err := object.NewBlob(ctx, storageFmt, object.NewBytesContent(payloadB))
		if err != nil {
			t.Fatalf("NewBlob B: %v", err)
		}
		entryA, err := object.NewEntry("a.bin", object.ModeRegular, blobA)
		if err != nil {
			t.Fatalf("NewEntry A: %v", err)
		}
		entryB, err := object.NewEntry("b.bin", object.ModeExecutable, blobB)
		if err != nil {
			t.Fatalf("NewEntry B: %v", err)
		}
		tree, err := object.NewTree(ctx, storageFmt, []object.Entry{entryA, entryB})
		if err != nil {
			t.Fatalf("NewTree: %v", err)
		}
		ident := testIdent()
		commit, err := object.NewCommit(ctx, storageFmt, object.CommitSpec{
			Tree:      tree,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent("fuzz commit\n"),
		})
		if err != nil {
			t.Fatalf("NewCommit: %v", err)
		}

		if injectStoreFail {
			base.persistErr = &object.StorageFailureError{Cause: errors.New("simulated persist failure")}
			pErr := ts.Persist(ctx, commit)
			base.persistErr = nil
			if !errors.Is(pErr, object.ErrStorageFailure) {
				t.Fatalf("expected ErrStorageFailure, got %v", pErr)
			}
			// Missing storage object behind written pair must report ErrNotFound with NativeID (REQ-object-translate-truthful).
			cCommitID, mErr := ts.MapID(ctx, commit.ID(), compatFmt)
			if mErr != nil {
				t.Fatalf("MapID after pair write: %v", mErr)
			}
			_, rErr := ts.Object(ctx, cCommitID)
			var nf *object.MissingObjectError
			if gotNat, ok := ExtractTranslatedNativeID(rErr); !errors.As(rErr, &nf) || nf.ID != cCommitID || !ok || gotNat != commit.ID() {
				t.Fatalf("expected MissingObjectError carrying requested+native ID, got %v", rErr)
			}
		}

		if err := ts.Persist(ctx, commit); err != nil {
			t.Fatalf("Persist: %v", err)
		}

		// Native storage format remains unchanged and holds only storage-format IDs (REQ-object-translate-ordinary).
		if ts.Format() != storageFmt {
			t.Fatalf("Format() = %v, want %v", ts.Format(), storageFmt)
		}
		pairsBeforeRead, _ := tbl.Pairs(ctx)
		compatCommitID, err := ts.MapID(ctx, commit.ID(), compatFmt)
		if err != nil {
			t.Fatalf("MapID(commit): %v", err)
		}
		compatCommitObj, err := ts.Object(ctx, compatCommitID)
		if err != nil {
			t.Fatalf("Object(compatCommit): %v", err)
		}
		wholeBytes, err := object.ReadAll(ctx, compatCommitObj)
		if err != nil {
			t.Fatalf("ReadAll(compatCommit): %v", err)
		}
		rc, err := ts.OpenStream(ctx, compatCommitID)
		if err != nil {
			t.Fatalf("OpenStream(compatCommit): %v", err)
		}
		streamBytes, sErr := io.ReadAll(rc)
		_ = rc.Close()
		if sErr != nil || !bytes.Equal(streamBytes, wholeBytes) {
			t.Fatalf("OpenStream mismatch err=%v", sErr)
		}
		// Reads and mappings must not write to the table (REQ-object-translate-table-no-write, REQ-object-translate-table-writers).
		pairsAfterRead, _ := tbl.Pairs(ctx)
		if !slices.Equal(pairsBeforeRead, pairsAfterRead) {
			t.Fatalf("read mutated mapping table")
		}

		// Inject a bogus compat mapping for commit.ID() into a separate table to verify
		// stream-end identity conflict checks (REQ-object-translate-stream-identity).
		wrongCompatID := mustID(t, compatFmt, 0xee)
		if wrongCompatID == compatCommitID {
			wrongCompatID = mustID(t, compatFmt, 0xef)
		}
		badTbl, err := NewMemoryTable(storageFmt, "bad-table", Pair{
			StorageID: commit.ID(),
			CompatID:  wrongCompatID,
		})
		if err != nil {
			t.Fatalf("NewMemoryTable(bad): %v", err)
		}
		// Copy tree/blob pairs so conversion succeeds and reaches final hash identity check.
		for _, p := range pairsAfterRead {
			if p.StorageID != commit.ID() {
				if uErr := badTbl.PutPairs(ctx, p); uErr != nil {
					t.Fatalf("badTbl.PutPairs: %v", uErr)
				}
			}
		}
		badReader, err := NewTranslatingReader(ctx, base, ReaderOptions{
			Format: storageFmt,
			Table:  badTbl,
		})
		if err != nil {
			t.Fatalf("NewTranslatingReader(bad): %v", err)
		}
		badRC, err := badReader.OpenStream(ctx, wrongCompatID)
		if err != nil {
			t.Fatalf("OpenStream(bad): %v", err)
		}
		_, badStreamErr := io.ReadAll(badRC)
		_ = badRC.Close()
		if !errors.Is(badStreamErr, ErrTranslationConflict) {
			t.Fatalf("expected ErrTranslationConflict at stream end, got %v", badStreamErr)
		}
	})
}

func TestLazyCompatLinkErrorsAndPublishStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Underlying store PersistPromisor records promisor provenance, causing subsequent OpenTranslatingStore to refuse with ErrTranslationUnavailable.
	promBase := newFakeMemStore(object.SHA1)
	pBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promisor-blob\n"))
	if err := promBase.PersistPromisor(ctx, pBlob); err != nil {
		t.Fatalf("promBase.PersistPromisor: %v", err)
	}
	if _, err := OpenTranslatingStore(ctx, promBase, OpenOptions{}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("subsequent open after promisor persist = %v, want ErrTranslationUnavailable", err)
	}

	// 2. Build a full graph (sub/file.txt + gitlink + root commit) in TranslatingStore.
	base := newFakeMemStore(object.SHA1)
	ts, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	leafBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("nested leaf payload\n"))
	leafEntry, _ := object.NewEntry("file.txt", object.ModeRegular, leafBlob)
	subTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{leafEntry})
	subEntry, _ := object.NewEntry("sub", object.ModeDir, subTree)
	submodTarget := mustID(t, object.SHA1, 0x42)
	submodCompat := mustID(t, object.SHA256, 0x92)
	if err := ts.Table().PutPairs(ctx, Pair{StorageID: submodTarget, CompatID: submodCompat}); err != nil {
		t.Fatalf("Table.PutPairs gitlink: %v", err)
	}
	gitlinkEntry, _ := object.NewGitlink(object.SHA1, "submod", submodTarget)
	rootTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{leafEntry, subEntry, gitlinkEntry})
	rootCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree,
		Author:    testIdent(),
		Committer: testIdent(),
		Message:   object.NewStringContent("root commit\n"),
	})
	if err := ts.Persist(ctx, leafBlob, subTree, rootTree, rootCommit); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	// 3. Lazy compatibility child links carry NativeID on capability cancellation and type mismatch (REQ-object-translate-read-error-data).
	compatCommitID, _ := ts.MapID(ctx, rootCommit.ID(), object.SHA256)
	compatCommit, err := ts.Commit(ctx, compatCommitID)
	if err != nil {
		t.Fatalf("ts.Commit(compat): %v", err)
	}
	lazyCompatTree, err := compatCommit.Tree(ctx)
	if err != nil {
		t.Fatalf("compatCommit.Tree: %v", err)
	}
	if _, err := lazyCompatTree.Size(ctx); err != nil {
		t.Fatalf("lazyCompatTree.Size: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := object.ReadAll(canceledCtx, lazyCompatTree); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadAll(lazyCompatTree, canceledCtx) = %v, want context.Canceled", err)
	}
	if _, err := compatCommit.Tree(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("compatCommit.Tree(canceledCtx) = %v, want context.Canceled", err)
	}
	streamCtx, streamCancel := context.WithCancel(ctx)
	streamRC, err := lazyCompatTree.Open(streamCtx)
	if err != nil {
		t.Fatalf("lazyCompatTree.Open: %v", err)
	}
	streamCancel()
	var buf [8]byte
	if _, err := streamRC.Read(buf[:]); !errors.Is(err, context.Canceled) {
		t.Fatalf("streamRC.Read(canceled) = %v, want context.Canceled", err)
	}
	_ = streamRC.Close()

	// Persist a commit whose raw "tree <id>" header points at leafBlob.ID(), then
	// navigate cc.Tree(ctx) -> ct.Size(ctx) so lazy child link resolution hits
	// UnexpectedObjectTypeError!
	badCommitWire := "tree " + leafBlob.ID().String() + "\n" +
		"author Alice <a@example.com> 1700000100 +0000\n" +
		"committer Alice <a@example.com> 1700000100 +0000\n\nbad tree kind\n"
	badCommit, err := signature.WrapSignedCommit(ctx, object.SHA1, nil, badCommitWire)
	if err != nil {
		t.Fatalf("WrapSignedCommit(bad): %v", err)
	}
	if err := ts.Persist(ctx, badCommit); err != nil {
		t.Fatalf("Persist(badCommit): %v", err)
	}
	compatBadCommitID, _ := ts.MapID(ctx, badCommit.ID(), object.SHA256)
	compatLeafBlobID, _ := ts.MapID(ctx, leafBlob.ID(), object.SHA256)
	compatBadCommit, err := ts.Commit(ctx, compatBadCommitID)
	if err != nil {
		t.Fatalf("ts.Commit(compatBadCommit): %v", err)
	}
	wrongTreeLink, err := compatBadCommit.Tree(ctx)
	if err != nil {
		t.Fatalf("compatBadCommit.Tree: %v", err)
	}
	var uot *object.UnexpectedObjectTypeError
	if _, err := wrongTreeLink.Size(ctx); !errors.As(err, &uot) || uot.ID != compatLeafBlobID {
		t.Fatalf("wrongTreeLink.Size = %v (%+v), want UnexpectedObjectTypeError", err, uot)
	}

	// 4. SignCommit on TranslatingReader binds CompatCommit so CompatCommit.Tree(ctx).Entries(ctx) resolves cleanly!
	signer := signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		return []byte("-----BEGIN PGP SIGNATURE-----\n" + string(payload[:4]) + "\n-----END PGP SIGNATURE-----\n"), nil
	})
	signedRes, err := ts.TranslatingReader.SignCommit(ctx, rootCommit, signer)
	if err != nil {
		t.Fatalf("TranslatingReader.SignCommit: %v", err)
	}
	cTree, err := signedRes.CompatCommit.Tree(ctx)
	if err != nil {
		t.Fatalf("signed CompatCommit.Tree: %v", err)
	}
	cEntries, err := cTree.Entries(ctx)
	if err != nil || len(cEntries) != 3 {
		t.Fatalf("signed CompatCommit.Tree.Entries = (%v, %v), want 3 entries", cEntries, err)
	}

	// 5. ChangeShallow checks Objects format mismatch before cancellation; pre-write cancellation fails cleanly!
	compatBlobObj, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("compat-blob"))
	ss, ok := object.UnwrapAs[shallow.Store](ts)
	if !ok {
		t.Fatalf("expected UnwrapAs[shallow.Store](ts) to succeed")
	}
	if _, err := ss.ChangeShallow(canceledCtx, shallow.ChangeOptions{
		Objects: []object.Object{compatBlobObj},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ChangeShallow with compat object and canceledCtx = %v, want ErrFormatMismatch", err)
	}
	if _, err := ss.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{rootCommit.ID()},
	}); !errors.Is(err, ErrTranslationUnavailable) {
		t.Fatalf("ChangeShallow with non-empty replacement = %v, want ErrTranslationUnavailable", err)
	}

	if err := ts.Persist(canceledCtx, pBlob); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Persist = %v, want context.Canceled", err)
	}
	if object.UnwrapStore(ts.TranslatingReader) != base {
		t.Fatalf("object.UnwrapStore(ts.TranslatingReader) = %v, want %v", object.UnwrapStore(ts.TranslatingReader), base)
	}
	if object.UnwrapStore(ts) != base {
		t.Fatalf("object.UnwrapStore(ts) = %v, want %v", object.UnwrapStore(ts), base)
	}
}

func TestDecoratorUnwrapAsConditionalCapabilitiesAndDeleterFormatGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Wrapping a pureReaderOnly in NewTranslatingReader exposes zero optional capabilities while unwrapping to pureReaderOnly.
	base := newFakeMemStore(object.SHA1)
	pure := pureReaderOnly{inner: base}
	trPure, err := NewTranslatingReader(ctx, pure, ReaderOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("NewTranslatingReader(pureReaderOnly): %v", err)
	}
	if object.UnwrapStore(trPure) != pure {
		t.Fatalf("object.UnwrapStore(trPure) = %v, want %v", object.UnwrapStore(trPure), pure)
	}
	if _, ok := object.UnwrapAs[object.PrefixResolver](trPure); ok {
		t.Fatalf("expected UnwrapAs[PrefixResolver](trPure) == false")
	}
	if _, ok := object.UnwrapAs[object.Scanner](trPure); ok {
		t.Fatalf("expected UnwrapAs[Scanner](trPure) == false")
	}
	if _, ok := object.UnwrapAs[shallow.Source](trPure); ok {
		t.Fatalf("expected UnwrapAs[ShallowSource](trPure) == false")
	}
	if _, ok := object.UnwrapAs[promisor.Source](trPure); ok {
		t.Fatalf("expected UnwrapAs[PromisorSource](trPure) == false")
	}
	if _, ok := object.UnwrapAs[promisor.Checker](trPure); ok {
		t.Fatalf("expected UnwrapAs[PromisorChecker](trPure) == false")
	}

	// 2. Wrapping a plain object.Store (without Deleter, ShallowStore, PromisorStore) returns false for all optional capabilities!
	plain := newPlainFakeStore(object.SHA1)
	tsPlain, err := OpenTranslatingStore(ctx, plain, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(plain): %v", err)
	}
	if object.UnwrapStore(tsPlain) != plain || object.UnwrapStore(tsPlain.TranslatingReader) != plain {
		t.Fatalf("expected UnwrapStore == plain on tsPlain and tsPlain.TranslatingReader")
	}
	if tsPlain.Store() != plain {
		t.Fatalf("tsPlain.Store() = %v, want %v", tsPlain.Store(), plain)
	}
	if _, ok := object.UnwrapAs[object.Deleter](tsPlain); ok {
		t.Fatalf("expected UnwrapAs[object.Deleter](tsPlain) == false")
	}
	if _, ok := object.UnwrapAs[shallow.Store](tsPlain); ok {
		t.Fatalf("expected UnwrapAs[shallow.Store](tsPlain) == false")
	}
	if _, ok := object.UnwrapAs[shallow.Source](tsPlain); ok {
		t.Fatalf("expected UnwrapAs[shallow.Source](tsPlain) == false")
	}
	if _, ok := object.UnwrapAs[promisor.Persister](tsPlain); ok {
		t.Fatalf("expected UnwrapAs[promisor.Persister](tsPlain) == false")
	}
	if _, ok := object.UnwrapAs[promisor.Source](tsPlain); ok {
		t.Fatalf("expected UnwrapAs[promisor.Source](tsPlain) == false")
	}
	if _, ok := object.UnwrapAs[promisor.Checker](tsPlain); ok {
		t.Fatalf("expected UnwrapAs[promisor.Checker](tsPlain) == false")
	}

	// 3. Wrapping a Deleter-capable store exposes object.Deleter via UnwrapAs and rejects compatibility-format IDs with ErrFormatMismatch!
	tsFull, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(base): %v", err)
	}
	del, ok := object.UnwrapAs[object.Deleter](tsFull)
	if !ok {
		t.Fatalf("expected UnwrapAs[object.Deleter](tsFull) == true")
	}
	if _, ok := object.UnwrapAs[shallow.Store](tsFull); !ok {
		t.Fatalf("expected UnwrapAs[shallow.Store](tsFull) == true")
	}
	if _, ok := object.UnwrapAs[promisor.Persister](tsFull); !ok {
		t.Fatalf("expected UnwrapAs[promisor.Persister](tsFull) == true")
	}
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("delete-target\n"))
	if err := tsFull.Persist(ctx, blob); err != nil {
		t.Fatalf("tsFull.Persist: %v", err)
	}
	compatID, err := tsFull.MapID(ctx, blob.ID(), object.SHA256)
	if err != nil {
		t.Fatalf("MapID: %v", err)
	}
	if err := del.Delete(ctx, compatID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Delete(compatID) = %v, want ErrFormatMismatch", err)
	}
	if err := del.Delete(ctx, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("Delete(unset) = %v, want ErrInvalidLookupArgument", err)
	}
	if _, _, err := promisor.IsPromised(ctx, tsFull, compatID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("IsPromised(compatID) = %v, want ErrFormatMismatch", err)
	}
	// Native ID deletion succeeds and removes the object from underlying store.
	if err := del.Delete(ctx, blob.ID()); err != nil {
		t.Fatalf("Delete(nativeID): %v", err)
	}
	if held, _ := tsFull.Has(ctx, blob.ID()); held {
		t.Fatalf("expected native blob deleted from underlying store")
	}
}

// pureReaderOnly wraps an object.Reader without exposing object.Checker or any optional capability.
type pureReaderOnly struct {
	inner object.Reader
}

func (r pureReaderOnly) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

// minimalExternalTable implements ONLY the 7-method MappingTable interface
// (no PairScanner, no TableReplacer, no MemoryTable methods).
type minimalExternalTable struct {
	mu      sync.RWMutex
	storage object.Format
	compat  object.Format
	forward map[object.ID]object.ID
	reverse map[object.ID]object.ID
}

func newMinimalExternalTable(storage object.Format) *minimalExternalTable {
	compat, _ := OppositeFormat(storage)
	return &minimalExternalTable{
		storage: storage,
		compat:  compat,
		forward: make(map[object.ID]object.ID),
		reverse: make(map[object.ID]object.ID),
	}
}

func (m *minimalExternalTable) Location() string             { return "sql://external-mappings" }
func (m *minimalExternalTable) StorageFormat() object.Format { return m.storage }
func (m *minimalExternalTable) CompatFormat() object.Format  { return m.compat }

func (m *minimalExternalTable) LookupStorage(ctx context.Context, id object.ID) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if c, ok := m.forward[id]; ok {
		return c, nil
	}
	return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: m.compat, Location: m.Location()}
}

func (m *minimalExternalTable) LookupCompat(ctx context.Context, id object.ID) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.reverse[id]; ok {
		return s, nil
	}
	return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: m.storage, Location: m.Location()}
}

func (m *minimalExternalTable) MatchCompatPrefix(ctx context.Context, hexPrefix string) ([]Pair, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Pair
	for s, c := range m.forward {
		if object.MatchesPrefix(c, hexPrefix) {
			out = append(out, Pair{StorageID: s, CompatID: c})
		}
	}
	return out, nil
}

func (m *minimalExternalTable) PutPairs(ctx context.Context, pairs ...Pair) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range pairs {
		if cur, ok := m.forward[p.StorageID]; ok && cur != p.CompatID {
			return &TranslationConflictError{ID: p.StorageID, ExistingCompatID: cur, ConflictingCompatID: p.CompatID, Location: m.Location()}
		}
		if cur, ok := m.reverse[p.CompatID]; ok && cur != p.StorageID {
			return &TranslationConflictError{ID: p.CompatID, ExistingStorageID: cur, ConflictingStorageID: p.StorageID, Location: m.Location()}
		}
		m.forward[p.StorageID] = p.CompatID
		m.reverse[p.CompatID] = p.StorageID
	}
	return nil
}

func TestVerifyAndImportNonCheckerChangeShallowPersistAndExternalTable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. VerifyAndImportPairs over a pure object.Reader without object.Checker imports pairs when object is held and skips unheld candidates cleanly.
	base := newFakeMemStore(object.SHA1)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("non-checker verify payload\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	if err := base.Persist(ctx, blob); err != nil {
		t.Fatalf("base.Persist: %v", err)
	}
	compatBlob, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("non-checker verify payload\n"))
	if err != nil {
		t.Fatalf("NewBlob(SHA256): %v", err)
	}
	importStore, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(importStore): %v", err)
	}
	missingID := mustID(t, object.SHA1, 0x99)
	missingCompat := mustID(t, object.SHA256, 0x99)
	if err := VerifyAndImportPairs(ctx, pureReaderOnly{inner: base}, importStore, []Pair{
		{StorageID: blob.ID(), CompatID: compatBlob.ID()},
		{StorageID: missingID, CompatID: missingCompat},
	}, "test-idx"); err != nil {
		t.Fatalf("VerifyAndImportPairs(pureReaderOnly): %v", err)
	}
	if gotCompat, err := importStore.MapID(ctx, blob.ID(), object.SHA256); err != nil || gotCompat != compatBlob.ID() {
		t.Fatalf("VerifyAndImportPairs did not import held blob on pureReaderOnly: (%v, %v)", gotCompat, err)
	}
	if _, err := importStore.MapID(ctx, missingID, object.SHA256); !errors.Is(err, ErrUnmappedID) {
		t.Fatalf("VerifyAndImportPairs imported missing candidate on pureReaderOnly: %v", err)
	}

	// 2. TranslatingStore.ChangeShallow intercepts opts.Persist callback and derives/records pairs before persisting to underlying store.
	extTable := newMinimalExternalTable(object.SHA1)
	extBase := newFakeMemStore(object.SHA1)
	ts, err := OpenTranslatingStore(ctx, extBase, OpenOptions{
		Table: extTable,
	})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(extTable): %v", err)
	}

	callbackBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("persisted via ChangeShallow.Persist callback\n"))
	if err != nil {
		t.Fatalf("NewBlob(callback): %v", err)
	}
	tsShallow, ok := object.UnwrapAs[shallow.Store](ts)
	if !ok {
		t.Fatalf("expected UnwrapAs[shallow.Store](ts) == true")
	}
	if _, err := tsShallow.ChangeShallow(ctx, shallow.ChangeOptions{
		Persist: func(ctx context.Context, dst object.Persister) error {
			return dst.Persist(ctx, callbackBlob)
		},
	}); err != nil {
		t.Fatalf("tsShallow.ChangeShallow with Persist callback: %v", err)
	}
	mappedCallbackCompat, err := ts.MapID(ctx, callbackBlob.ID(), object.SHA256)
	if err != nil {
		t.Fatalf("expected callbackBlob to be mapped in extTable after ChangeShallow.Persist: %v", err)
	}
	gotCallbackObj, err := ts.Object(ctx, mappedCallbackCompat)
	if err != nil {
		t.Fatalf("ts.Object(mappedCallbackCompat): %v", err)
	}
	gotCallbackBytes, err := object.ReadAll(ctx, gotCallbackObj)
	if err != nil || string(gotCallbackBytes) != "persisted via ChangeShallow.Persist callback\n" {
		t.Fatalf("ReadAll(mappedCallbackCompat) = (%q, %v)", string(gotCallbackBytes), err)
	}

	// 3. TranslatingReader.SignCommit preserves UnknownCommitHeader and Formats hooks.
	tsWithHook, err := OpenTranslatingStore(ctx, extBase, OpenOptions{
		Table: extTable,
		UnknownCommitHeader: func(ctx context.Context, line, continuation []byte, src, dst object.Format, lk LookupFunc) ([]byte, error) {
			if bytes.HasPrefix(line, []byte("x-extra-oid ")) {
				hexStr := string(bytes.TrimPrefix(line, []byte("x-extra-oid ")))
				parsed, err := object.ParseID(src, hexStr)
				if err != nil {
					return nil, err
				}
				mapped, err := lk(ctx, parsed, dst)
				if err != nil {
					return nil, err
				}
				return append([]byte("x-extra-oid "+mapped.String()+"\n"), continuation...), nil
			}
			return append(append([]byte{}, line...), append([]byte("\n"), continuation...)...), nil
		},
	})
	if err != nil {
		t.Fatalf("OpenTranslatingStore(tsWithHook): %v", err)
	}
	entryHook, _ := object.NewEntry("f.txt", object.ModeRegular, callbackBlob)
	treeHook, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entryHook})
	commitHook, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:         treeHook,
		Author:       testIdent(),
		Committer:    testIdent(),
		ExtraHeaders: []object.Header{{Name: "x-extra-oid", Value: callbackBlob.ID().String()}},
		Message:      object.NewStringContent("commit with custom oid header\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit(commitHook): %v", err)
	}
	if err := tsWithHook.Persist(ctx, treeHook, commitHook); err != nil {
		t.Fatalf("tsWithHook.Persist: %v", err)
	}
	signer := signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		return []byte("-----BEGIN PGP SIGNATURE-----\n" + string(payload[:4]) + "\n-----END PGP SIGNATURE-----\n"), nil
	})
	signedCustom, err := tsWithHook.SignCommit(ctx, commitHook, signer)
	if err != nil {
		t.Fatalf("tsWithHook.SignCommit with UnknownCommitHeader failed: %v", err)
	}
	if !bytes.Contains(signedCustom.CompatBytes, []byte("x-extra-oid "+mappedCallbackCompat.String()+"\n")) {
		t.Fatalf("expected CompatBytes to contain mapped x-extra-oid header: %q", string(signedCustom.CompatBytes))
	}
}

func TestDependencyCycleDetection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ts, err := OpenTranslatingStore(ctx, newFakeMemStore(object.SHA1), OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	idA, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xa1}, 20))
	if err != nil {
		t.Fatalf("idA: %v", err)
	}
	idB, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xb2}, 20))
	if err != nil {
		t.Fatalf("idB: %v", err)
	}
	emptyTreeSHA1 := "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

	batch := []stagedNativeObject{
		{
			id:   idA,
			kind: object.KindCommit,
			data: []byte("tree " + emptyTreeSHA1 + "\nparent " + idB.String() + "\n\ncycle A\n"),
		},
		{
			id:   idB,
			kind: object.KindCommit,
			data: []byte("tree " + emptyTreeSHA1 + "\nparent " + idA.String() + "\n\ncycle B\n"),
		},
	}

	err = ts.deriveAndUnionBatch(ctx, batch)
	var uo *UntranslatableObjectError
	if !errors.As(err, &uo) || len(uo.Cycle) != 3 || uo.Cycle[0] != idA || uo.Cycle[1] != idB || uo.Cycle[2] != idA {
		t.Fatalf("expected UntranslatableObjectError with cycle [idA, idB, idA], got %+v (%v)", uo, err)
	}
}

func TestTranslatingReaderWrappedDecoratorsPreserveCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	base := newFakeMemStore(object.SHA1)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("wrapped decorator capability check\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	if err := base.Persist(ctx, blob); err != nil {
		t.Fatalf("base.Persist: %v", err)
	}

	// NewTranslatingReader discovers base's Formatter through UnwrapAs even when
	// base is wrapped in a ReaderDecorator that does not directly implement Formatter.
	nonFormattingBase := object.NewVerifyingReader(struct {
		object.Formatter
		object.Reader
	}{Formatter: base, Reader: base})
	if _, direct := nonFormattingBase.(object.Formatter); direct {
		t.Fatal("expected verify.NewVerifyingReader over non-Scanner base not to implement Formatter directly")
	}
	trFromWrappedBase, err := NewTranslatingReader(ctx, nonFormattingBase, ReaderOptions{})
	if err != nil || trFromWrappedBase.Format() != object.SHA1 {
		t.Fatalf("NewTranslatingReader(nonFormattingBase): (%v, %v), want SHA1", trFromWrappedBase, err)
	}
	if _, err := NewTranslatingReader(ctx, nonFormattingBase, ReaderOptions{Format: object.SHA256}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("NewTranslatingReader(nonFormattingBase, SHA256) err = %v, want ErrFormatMismatch", err)
	}

	tr, err := NewTranslatingReader(ctx, base, ReaderOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("NewTranslatingReader: %v", err)
	}

	for _, tc := range []struct {
		name   string
		reader object.Reader
	}{
		{name: "verify", reader: object.NewVerifyingReader(tr)},
		{name: "promisor", reader: promisor.NewReader(tr, nil)},
		{name: "shallow", reader: shallow.WithParentOverrides(tr, nil)},
		{
			name:   "stacked",
			reader: object.NewVerifyingReader(promisor.NewReader(shallow.WithParentOverrides(tr, nil), nil)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, ok := object.UnwrapAs[object.PrefixResolver](tc.reader)
			if !ok {
				t.Fatalf("expected UnwrapAs[object.PrefixResolver](%s) == true", tc.name)
			}
			gotID, err := pr.ResolvePrefix(ctx, blob.ID().String()[:8])
			if err != nil || gotID != blob.ID() {
				t.Fatalf("%s ResolvePrefix = (%v, %v), want (%v, nil)", tc.name, gotID, err, blob.ID())
			}

			sc, ok := object.UnwrapAs[object.Scanner](tc.reader)
			if !ok {
				t.Fatalf("expected UnwrapAs[object.Scanner](%s) == true", tc.name)
			}
			var scanned []object.ID
			if err := sc.Each(ctx, func(id object.ID) error {
				scanned = append(scanned, id)
				return nil
			}); err != nil || !slices.Equal(scanned, []object.ID{blob.ID()}) {
				t.Fatalf("%s Each = (%v, %v), want [%v]", tc.name, scanned, err, blob.ID())
			}

			if del, ok := object.UnwrapAs[object.Deleter](tc.reader); ok {
				if err := del.Delete(ctx, blob.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
					t.Fatalf("%s Delete = %v, want ErrCapabilityUnavailable", tc.name, err)
				}
			}
			if pers, ok := object.UnwrapAs[object.Persister](tc.reader); ok {
				otherBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blocked-write\n"))
				if err := pers.Persist(ctx, otherBlob); !errors.Is(err, object.ErrCapabilityUnavailable) {
					t.Fatalf("%s Persist = %v, want ErrCapabilityUnavailable", tc.name, err)
				}
			}
			if ss, ok := object.UnwrapAs[shallow.Store](tc.reader); ok {
				if _, err := ss.ChangeShallow(ctx, shallow.ChangeOptions{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
					t.Fatalf("%s ChangeShallow = %v, want ErrCapabilityUnavailable", tc.name, err)
				}
			}
			if ps, ok := object.UnwrapAs[promisor.Persister](tc.reader); ok {
				if err := ps.PersistPromisor(ctx, blob); !errors.Is(err, object.ErrCapabilityUnavailable) {
					t.Fatalf("%s PersistPromisor = %v, want ErrCapabilityUnavailable", tc.name, err)
				}
			}
			if held, _ := base.Has(ctx, blob.ID()); !held {
				t.Fatalf("%s read-only guard allowed mutation of base store", tc.name)
			}
		})
	}
}

type fakeStoredEntryStore struct {
	*fakeMemStore
	rawCompressed map[object.ID][]byte
	physicalCalls int
}

func (s *fakeStoredEntryStore) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	if err := ctx.Err(); err != nil {
		return object.VerifyReport{}, err
	}
	s.physicalCalls++
	return object.VerifyReport{}, nil
}

func (s *fakeStoredEntryStore) ReadStoredEntry(ctx context.Context, id object.ID) (pack.StoredEntry, bool, error) {
	if err := pack.AdmitStoredEntryLookup(ctx, s.Format(), id); err != nil {
		return pack.StoredEntry{}, false, err
	}
	obj, err := s.Object(ctx, id)
	if err != nil {
		return pack.StoredEntry{}, false, err
	}
	sz, err := obj.Size(ctx)
	if err != nil {
		return pack.StoredEntry{}, false, err
	}
	comp, ok := s.rawCompressed[id]
	if !ok {
		return pack.StoredEntry{}, false, nil
	}
	return pack.StoredEntry{
		ID:               id,
		Kind:             obj.Kind(),
		ObjectSize:       sz,
		UncompressedSize: sz,
		CompressedSize:   uint64(len(comp)),
		Stream:           io.NopCloser(bytes.NewReader(comp)),
	}, true, nil
}

type compatViewDecorator struct {
	tr *TranslatingReader
}

func (v compatViewDecorator) Format() object.Format { return v.tr.CompatFormat() }
func (v compatViewDecorator) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return v.tr.Object(ctx, id)
}
func (v compatViewDecorator) UnwrapStore() object.Reader { return v.tr }

func TestTranslatingReaderStoredEntryInterceptionAndPhysicalVerifier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	base := &fakeStoredEntryStore{
		fakeMemStore:  newFakeMemStore(object.SHA1),
		rawCompressed: make(map[object.ID][]byte),
	}
	ts, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("cross-format stored entry guard\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	entry, err := object.NewEntry("f.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	if err := ts.Persist(ctx, tree); err != nil {
		t.Fatalf("ts.Persist: %v", err)
	}
	treeRaw, err := object.ReadAll(ctx, tree)
	if err != nil {
		t.Fatalf("ReadAll(tree): %v", err)
	}
	compTree, err := pack.DeflateZlib(treeRaw, -1)
	if err != nil {
		t.Fatalf("DeflateZlib: %v", err)
	}
	// Record SHA-1 wire tree zlib bytes as a stored pack entry on base.
	base.rawCompressed[tree.ID()] = compTree

	// 1. Format-independent VerifyPhysical unwraps through both TranslatingReader and TranslatingStore.
	if _, err := object.VerifyPhysical(ctx, ts.TranslatingReader); err != nil || base.physicalCalls != 1 {
		t.Fatalf("VerifyPhysical(tr) = %v, calls=%d", err, base.physicalCalls)
	}
	if _, err := object.VerifyPhysical(ctx, ts); err != nil || base.physicalCalls != 2 {
		t.Fatalf("VerifyPhysical(ts) = %v, calls=%d", err, base.physicalCalls)
	}

	// 2. Native-format ReadStoredEntry reuses native stored pack entry.
	natEntry, natAvail, err := pack.ReadStoredEntry(ctx, ts.TranslatingReader, tree.ID())
	if err != nil || !natAvail {
		t.Fatalf("ReadStoredEntry(native): avail=%v err=%v", natAvail, err)
	}
	_ = natEntry.Close()

	// 3. Raw stored-entry reads operate strictly in native storageFormat, rejecting compatibility-format IDs
	// as ErrFormatMismatch both directly and through outer decorators (REQ-object-translate-native-methods).
	compatTreeID, err := ts.MapID(ctx, tree.ID(), object.SHA256)
	if err != nil {
		t.Fatalf("MapID(tree): %v", err)
	}
	if _, _, err := pack.ReadStoredEntry(ctx, ts.TranslatingReader, compatTreeID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ReadStoredEntry(tr, compatTreeID) = %v, want ErrFormatMismatch", err)
	}
	if _, _, err := pack.ReadStoredEntry(ctx, ts, compatTreeID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ReadStoredEntry(ts, compatTreeID) = %v, want ErrFormatMismatch", err)
	}
	compatView := compatViewDecorator{tr: ts.TranslatingReader}
	if _, _, err := pack.ReadStoredEntry(ctx, compatView, compatTreeID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ReadStoredEntry(compatView, compatTreeID) = %v, want ErrFormatMismatch via CapabilityInterceptor", err)
	}
	ses, ok := object.UnwrapAs[pack.StoredEntrySource](ts)
	if !ok {
		t.Fatalf("expected UnwrapAs[pack.StoredEntrySource](ts) == true")
	}
	if _, _, err := ses.ReadStoredEntry(ctx, compatTreeID); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ses.ReadStoredEntry(compatTreeID) = %v, want ErrFormatMismatch", err)
	}

	// 4. Read-only TranslatingReader intercepts narrow StagingBase capability queries so callers cannot bypass write guards via UnwrapAs.
	type narrowStagingBase interface {
		object.Formatter
		object.Checker
		object.Reader
		object.Persister
	}
	narrowMutable := struct {
		object.Formatter
		object.Checker
		object.Reader
		object.Persister
	}{Formatter: base, Checker: base, Reader: base, Persister: base}
	trNarrow, err := NewTranslatingReader(ctx, narrowMutable, ReaderOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("NewTranslatingReader(narrowMutable): %v", err)
	}
	if sb, ok := object.UnwrapAs[narrowStagingBase](trNarrow); ok {
		rogueBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("rogue-native-write"))
		if err := sb.Persist(ctx, rogueBlob); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("UnwrapAs[narrowStagingBase](trNarrow).Persist = %v, want ErrCapabilityUnavailable", err)
		}
		if held, _ := base.Has(ctx, rogueBlob.ID()); held {
			t.Fatal("rogue write through UnwrapAs[narrowStagingBase](TranslatingReader) mutated base store")
		}
	}

	// 5. promisor.FetchSizes on TranslatingReader resolves held compatFormat IDs without calling native-only Checker.Has,
	// and never leaks a native SizeFetcher across the translation boundary.
	sizedTr, err := NewTranslatingReader(ctx, promisor.WithSizeFetcher(ts.TranslatingReader, promisor.SizeFetcherFunc(func(context.Context, ...object.ID) (map[object.ID]uint64, error) {
		t.Fatal("native SizeFetcher must not be invoked across TranslatingReader CompatFormat boundary")
		return nil, nil
	})), ReaderOptions{Format: object.SHA1, Table: ts.Table()})
	if err != nil {
		t.Fatalf("NewTranslatingReader(sizedTr): %v", err)
	}
	compatSizes, err := promisor.FetchSizes(ctx, sizedTr, compatTreeID)
	if err != nil {
		t.Fatalf("promisor.FetchSizes(sizedTr, compatTreeID): %v", err)
	}
	compatTreeObj, err := ts.Object(ctx, compatTreeID)
	if err != nil {
		t.Fatal(err)
	}
	wantCompatTreeSz, _ := compatTreeObj.Size(ctx)
	if compatSizes[compatTreeID] != wantCompatTreeSz {
		t.Fatalf("FetchSizes(compatTreeID) = %d, want %d", compatSizes[compatTreeID], wantCompatTreeSz)
	}

	// 6. ReaderOf resolves TranslatingReader across *TranslatingStore, WrapValidator, WrapPersisterValidator, and concrete-restricting CapabilityRestrictor!
	allowAll := object.ValidatorFunc(func(context.Context, object.Object) error { return nil })
	filterOverTS := interfaceOnlyFilterReader{ReaderDecorator: object.ReaderDecorator{Base: ts}}
	for name, candidate := range map[string]any{
		"TranslatingReader":      ts.TranslatingReader,
		"TranslatingStore":       ts,
		"WrapValidator":          object.WrapValidator(ts, allowAll),
		"WrapPersisterValidator": object.WrapPersisterValidator(ts, allowAll),
		"CapabilityRestrictor":   filterOverTS,
	} {
		gotTR, ok := ReaderOf(candidate)
		if !ok || gotTR != ts.TranslatingReader {
			t.Fatalf("ReaderOf(%s) = (%v, %v), want (%v, true)", name, gotTR, ok, ts.TranslatingReader)
		}
	}
}

type interfaceOnlyFilterReader struct {
	object.ReaderDecorator
}

func (interfaceOnlyFilterReader) CapabilityRestrictions() object.CapabilityRestriction {
	return object.RestrictConcrete
}

type openCountingStore struct {
	*fakeMemStore
	opens map[object.ID]int
}

func (s *openCountingStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := s.fakeMemStore.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, obj.Kind(), &translateCountingContent{base: obj, id: id, opens: s.opens}, s)
}

type translateCountingContent struct {
	base  object.Object
	id    object.ID
	opens map[object.ID]int
}

func (c *translateCountingContent) Size(ctx context.Context) (uint64, error) { return c.base.Size(ctx) }
func (c *translateCountingContent) Open(ctx context.Context) (io.ReadCloser, error) {
	c.opens[c.id]++
	return c.base.Open(ctx)
}

func TestCompatBlobStreamingSizeOpenClosedAndUntouchedSiblingPersist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	base := newFakeMemStore(object.SHA1)
	counting := &openCountingStore{fakeMemStore: base, opens: make(map[object.ID]int)}
	ts, err := OpenTranslatingStore(ctx, counting, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("streaming-translated-blob-payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	leaf1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("leaf-v1\n"))
	if err != nil {
		t.Fatal(err)
	}
	tree1, err := object.PutPaths(ctx, object.SHA1, nil,
		object.MustNewPathEntry("keep/blob.bin", object.ModeRegular, blob),
		object.MustNewPathEntry("edit/leaf.txt", object.ModeRegular, leaf1),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.Persist(ctx, tree1); err != nil {
		t.Fatalf("ts.Persist(tree1): %v", err)
	}

	compatBlobID, err := ts.MapID(ctx, blob.ID(), object.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	compatTree1ID, err := ts.MapID(ctx, tree1.ID(), object.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	clear(counting.opens)

	// 1. Compat KindBlob.Size(ctx) delegates directly to nativeObj.Size(ctx) with 0 Open() calls!
	compatBlobObj, err := ts.Object(ctx, compatBlobID)
	if err != nil {
		t.Fatal(err)
	}
	sz, err := compatBlobObj.Size(ctx)
	if err != nil || sz != uint64(len("streaming-translated-blob-payload\n")) {
		t.Fatalf("compatBlobObj.Size = (%d, %v)", sz, err)
	}
	if counting.opens[blob.ID()] != 0 {
		t.Fatalf("compatBlobObj.Size opened native blob %d times, want 0", counting.opens[blob.ID()])
	}

	// 2. Streaming Open() verifies digests, yields exact bytes, and returns fs.ErrClosed on Read after Close (for both blob and non-blob streams)!
	rcBlob, err := compatBlobObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := io.ReadAll(rcBlob)
	if err != nil || string(gotBytes) != "streaming-translated-blob-payload\n" {
		t.Fatalf("ReadAll(rcBlob) = (%q, %v)", gotBytes, err)
	}
	if err := rcBlob.Close(); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := rcBlob.Read(one[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("rcBlob.Read after Close = %v, want fs.ErrClosed", err)
	}

	compatTreeObj, err := ts.Object(ctx, compatTree1ID)
	if err != nil {
		t.Fatal(err)
	}
	rcTree, err := compatTreeObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := rcTree.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := rcTree.Read(one[:]); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("rcTree.Read after Close = %v, want fs.ErrClosed", err)
	}

	// 3. Modifying only edit/leaf.txt via ModifyTree over lazy native tree and calling ts.Persist makes 0 Open calls on untouched keep/ subtree & blob!
	lazyTree1, err := ts.Object(ctx, tree1.ID())
	if err != nil {
		t.Fatal(err)
	}
	keepEntry, err := lazyTree1.(object.Tree).Entry(ctx, "keep")
	if err != nil {
		t.Fatal(err)
	}
	clear(counting.opens)

	leaf2, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("leaf-v2\n"))
	if err != nil {
		t.Fatal(err)
	}
	tree2, err := object.ModifyTree(ctx, object.SHA1, lazyTree1.(object.Tree), object.MustNewTreeEdit("edit/leaf.txt", object.ModeRegular, leaf2))
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.Persist(ctx, tree2); err != nil {
		t.Fatalf("ts.Persist(tree2): %v", err)
	}
	if counting.opens[keepEntry.TargetID()] != 0 || counting.opens[blob.ID()] != 0 {
		t.Fatalf("untouched keep subtree/blob opened during ts.Persist: keep=%d blob=%d, want 0/0",
			counting.opens[keepEntry.TargetID()], counting.opens[blob.ID()])
	}
	if _, err := ts.MapID(ctx, tree2.ID(), object.SHA256); err != nil {
		t.Fatalf("MapID(tree2): %v", err)
	}
}

type closeTrackingBlobContent struct {
	size   uint64
	data   []byte
	closed *int
}

func (c *closeTrackingBlobContent) Size(context.Context) (uint64, error) { return c.size, nil }
func (c *closeTrackingBlobContent) Open(context.Context) (io.ReadCloser, error) {
	return &closeTrackingRC{r: bytes.NewReader(c.data), closed: c.closed}, nil
}

type closeTrackingRC struct {
	r      *bytes.Reader
	closed *int
}

func (c *closeTrackingRC) Read(p []byte) (int, error) { return c.r.Read(p) }
func (c *closeTrackingRC) Close() error {
	*c.closed++
	return nil
}

type customBlobReaderStore struct {
	*fakeMemStore
	override map[object.ID]object.Content
}

func (s *customBlobReaderStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if cs, ok := s.override[id]; ok {
		return object.NewLazyObject(id, object.KindBlob, cs, s)
	}
	return s.fakeMemStore.Object(ctx, id)
}

func TestCompatBlobStreamReadFullVerificationAndEOFClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	payload := []byte("exact-size-readfull-payload\n")
	goodBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
	if err != nil {
		t.Fatal(err)
	}
	otherCompatBlob, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("different-compat-content\n"))
	if err != nil {
		t.Fatal(err)
	}

	var closeCount int
	base := &customBlobReaderStore{
		fakeMemStore: newFakeMemStore(object.SHA1),
		override:     make(map[object.ID]object.Content),
	}
	if err := base.Persist(ctx, goodBlob); err != nil {
		t.Fatal(err)
	}
	ts, err := OpenTranslatingStore(ctx, base, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.Persist(ctx, goodBlob); err != nil {
		t.Fatal(err)
	}
	compatID, err := ts.MapID(ctx, goodBlob.ID(), object.SHA256)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Exact-size io.ReadFull on valid blob closes underlying stream eagerly and verifies cleanly.
	base.override[goodBlob.ID()] = &closeTrackingBlobContent{size: uint64(len(payload)), data: payload, closed: &closeCount}
	compatObj, err := ts.Object(ctx, compatID)
	if err != nil {
		t.Fatal(err)
	}
	rcValid, err := compatObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exactBuf := make([]byte, len(payload))
	if _, err := io.ReadFull(rcValid, exactBuf); err != nil {
		t.Fatalf("io.ReadFull(valid): %v", err)
	}
	if closeCount != 1 {
		t.Fatalf("underlying rc closeCount after exact ReadFull = %d, want 1", closeCount)
	}
	_ = rcValid.Close()

	// 2. Exact-size io.ReadFull + Close() on corrupted native bytes fails with ErrCorrupt + ExtractTranslatedNativeID == goodBlob.ID()!
	corrupted := slices.Clone(payload)
	corrupted[0] ^= 0xff
	base.override[goodBlob.ID()] = &closeTrackingBlobContent{size: uint64(len(corrupted)), data: corrupted, closed: &closeCount}
	compatCorruptObj, err := ts.Object(ctx, compatID)
	if err != nil {
		t.Fatal(err)
	}
	rcCorrupt, err := compatCorruptObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, rfErr := io.ReadFull(rcCorrupt, exactBuf)
	corruptErr := errors.Join(rfErr, rcCorrupt.Close())
	if !errors.Is(corruptErr, object.ErrCorrupt) {
		t.Fatalf("io.ReadFull + Close(corrupt) = %v, want object.ErrCorrupt", corruptErr)
	}
	if gotNative, ok := ExtractTranslatedNativeID(corruptErr); !ok || gotNative != goodBlob.ID() {
		t.Fatalf("ExtractTranslatedNativeID(corruptErr) = (%s, %v), want (%s, true)", gotNative, ok, goodBlob.ID())
	}

	// 3. Truncated stream (fewer bytes than declared Size) fails io.ReadFull directly and attaches ExtractTranslatedNativeID == goodBlob.ID()!
	base.override[goodBlob.ID()] = &closeTrackingBlobContent{size: uint64(len(payload)), data: payload[:len(payload)-3], closed: &closeCount}
	compatTruncObj, err := ts.Object(ctx, compatID)
	if err != nil {
		t.Fatal(err)
	}
	rcTrunc, err := compatTruncObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, truncErr := io.ReadFull(rcTrunc, exactBuf)
	_ = rcTrunc.Close()
	if !errors.Is(truncErr, object.ErrCorrupt) {
		t.Fatalf("io.ReadFull(truncated) = %v, want object.ErrCorrupt", truncErr)
	}
	if gotNative, ok := ExtractTranslatedNativeID(truncErr); !ok || gotNative != goodBlob.ID() {
		t.Fatalf("ExtractTranslatedNativeID(truncErr) = (%s, %v), want (%s, true)", gotNative, ok, goodBlob.ID())
	}

	// 4. Exact-size io.ReadFull + Close() on poisoned mapping (valid native hash, mismatched compat hash) fails with ErrTranslationConflict!
	poisonTable, err := NewMemoryTable(object.SHA1, "poison-table", Pair{StorageID: goodBlob.ID(), CompatID: otherCompatBlob.ID()})
	if err != nil {
		t.Fatal(err)
	}
	delete(base.override, goodBlob.ID())
	tsPoison, err := OpenTranslatingStore(ctx, base, OpenOptions{Table: poisonTable})
	if err != nil {
		t.Fatal(err)
	}
	poisonObj, err := tsPoison.Object(ctx, otherCompatBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	rcPoison, err := poisonObj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, rfPoisonErr := io.ReadFull(rcPoison, exactBuf)
	poisonErr := errors.Join(rfPoisonErr, rcPoison.Close())
	if !errors.Is(poisonErr, ErrTranslationConflict) {
		t.Fatalf("io.ReadFull + Close(poisoned compat mapping) = %v, want ErrTranslationConflict", poisonErr)
	}
}

func TestTranslatingReaderAndStoreBlockConcreteAndCompositeMutatorUnwrap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	raw := &fakePackPublisherStore{fakeMemStore: newFakeMemStore(object.SHA1)}
	ts, err := OpenTranslatingStore(ctx, raw, OpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}
	tr := ts.TranslatingReader

	for name, subject := range map[string]any{
		"TranslatingReader": tr,
		"TranslatingStore":  ts,
	} {
		if _, ok := object.UnwrapAs[*fakePackPublisherStore](subject); ok {
			t.Fatalf("%s permitted concrete *fakePackPublisherStore unwrap", name)
		}
		if _, ok := object.UnwrapAs[*fakeMemStore](subject); ok {
			t.Fatalf("%s permitted concrete *fakeMemStore unwrap", name)
		}
		if _, ok := object.UnwrapAs[interface {
			object.Formatter
			object.Deleter
		}](subject); ok {
			t.Fatalf("%s permitted composite Formatter+Deleter unwrap", name)
		}
		if _, ok := object.UnwrapAs[interface {
			object.Formatter
			pack.IndexedPackPublisher
		}](subject); ok {
			t.Fatalf("%s permitted composite Formatter+IndexedPackPublisher unwrap", name)
		}
		if _, ok := object.UnwrapAs[interface {
			object.Formatter
			pack.PackStreamPublisher
		}](subject); ok {
			t.Fatalf("%s permitted composite Formatter+PackStreamPublisher unwrap", name)
		}
		if _, ok := object.UnwrapAs[interface {
			object.Formatter
			promisor.Persister
		}](subject); ok {
			t.Fatalf("%s permitted composite Formatter+promisor.Persister unwrap", name)
		}
		if _, ok := object.UnwrapAs[interface {
			object.Formatter
			shallow.Store
		}](subject); ok {
			t.Fatalf("%s permitted composite Formatter+shallow.Store unwrap", name)
		}
	}
}
