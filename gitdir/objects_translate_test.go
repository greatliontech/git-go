package gitdir

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/looseidx"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestOpenTranslatedReadonlyUntrustedIdxAndHistoryRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	gitDir := t.TempDir()
	objectsDir := filepath.Join(gitDir, "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll objectsDir: %v", err)
	}

	// 1. OpenTranslated leaves absent loose-object-idx uncreated (REQ-object-translate-open-readonly, REQ-object-translate-table-empty).
	ts, store, err := OpenTranslated(ctx, objectsDir, object.SHA1, TranslatedOpenOptions{
		Store: ObjectOptions{SharedDir: gitDir, PromisorConfigured: true},
	})
	if err != nil {
		t.Fatalf("OpenTranslated: %v", err)
	}
	if _, statErr := os.Stat(objlooseidx.Path(objectsDir)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("OpenTranslated must not create loose-object-idx on open, got %v", statErr)
	}
	_ = store

	// 2. Pre-existing unverified loose-object-idx record is NOT trusted until ImportLooseObjectIdx verifies content (REQ-object-translate-table-read, REQ-object-translate-derived, REQ-object-translate-derive-verify).
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose verified content\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	if err := store.Persist(ctx, blob); err != nil {
		t.Fatalf("store.Persist: %v", err)
	}
	convBlob, err := translate.ConvertObject(ctx, object.KindBlob, []byte("loose verified content\n"), object.SHA1, object.SHA256, nil)
	if err != nil {
		t.Fatalf("ConvertObject: %v", err)
	}
	rawIdx, err := translate.FormatLooseObjectIdx(object.SHA1, object.SHA256, []translate.Pair{
		{StorageID: blob.ID(), CompatID: convBlob.ID},
	})
	if err != nil {
		t.Fatalf("FormatLooseObjectIdx: %v", err)
	}
	if err := os.WriteFile(objlooseidx.Path(objectsDir), rawIdx, 0o644); err != nil {
		t.Fatalf("WriteFile loose-object-idx: %v", err)
	}

	tsReopen, storeReopen, err := OpenTranslated(ctx, objectsDir, object.SHA1, TranslatedOpenOptions{
		Store: ObjectOptions{SharedDir: gitDir},
	})
	if err != nil {
		t.Fatalf("OpenTranslated reopen: %v", err)
	}
	if _, err := tsReopen.MapID(ctx, blob.ID(), object.SHA256); !errors.Is(err, translate.ErrUnmappedID) {
		t.Fatalf("unverified loose-object-idx record must not be trusted before ImportLooseObjectIdx, got %v", err)
	}

	if err := storeReopen.ImportLooseObjectIdx(ctx, tsReopen); err != nil {
		t.Fatalf("ImportLooseObjectIdx: %v", err)
	}
	gotCompat, err := tsReopen.MapID(ctx, blob.ID(), object.SHA256)
	if err != nil || gotCompat != convBlob.ID {
		t.Fatalf("after ImportLooseObjectIdx MapID = (%v, %v), want %v", gotCompat, err, convBlob.ID)
	}

	// 3. Non-empty shallow file refuses open with ErrTranslationUnavailable (REQ-object-translate-open-history).
	shallowGitDir := t.TempDir()
	shallowObjectsDir := filepath.Join(shallowGitDir, "objects")
	if err := os.MkdirAll(shallowObjectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(shallowGitDir, "shallow"), []byte(blob.ID().String()+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile shallow: %v", err)
	}
	if _, _, err := OpenTranslated(ctx, shallowObjectsDir, object.SHA1, TranslatedOpenOptions{
		Store: ObjectOptions{SharedDir: shallowGitDir},
	}); !errors.Is(err, translate.ErrTranslationUnavailable) {
		t.Fatalf("shallow OpenTranslated err = %v, want ErrTranslationUnavailable", err)
	}

	// 4. Zero-object .promisor pack sidecar evidence refuses open with ErrTranslationUnavailable (REQ-object-translate-open-history).
	promGitDir := t.TempDir()
	promObjectsDir := filepath.Join(promGitDir, "objects")
	if err := os.MkdirAll(promObjectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll promObjectsDir: %v", err)
	}
	promStore, err := OpenObjects(ctx, promObjectsDir, object.SHA1, ObjectOptions{SharedDir: promGitDir})
	if err != nil {
		t.Fatalf("Open promStore: %v", err)
	}
	emptyPackRes, err := corepack.Write(ctx, promStore, nil, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write empty: %v", err)
	}
	if _, err := promStore.PackStore().PublishIndexedPack(ctx, emptyPackRes.PackBytes, nil, emptyPackRes.PackChecksum, objpack.PackPublishOptions{
		Promisor: true,
	}); err != nil {
		t.Fatalf("publishIndexedPack empty promisor: %v", err)
	}
	var tuErr *translate.TranslationUnavailableError
	if _, _, err := OpenTranslated(ctx, promObjectsDir, object.SHA1, TranslatedOpenOptions{
		Store: ObjectOptions{SharedDir: promGitDir},
	}); !errors.As(err, &tuErr) || !strings.HasSuffix(tuErr.PromisorEvidence, ".promisor") {
		t.Fatalf("0-entry .promisor OpenTranslated err = %#v (%v), want TranslationUnavailableError naming .promisor", tuErr, err)
	}
	_ = ts
}

func TestAlternatesLooseObjectIdxScopeAndGitInterop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Set up an alternate SHA-1 object directory and a local SHA-1 object directory borrowing from it.
	altGitDir := t.TempDir()
	altObjDir := filepath.Join(altGitDir, "objects")
	if err := os.MkdirAll(altObjDir, 0o755); err != nil {
		t.Fatalf("MkdirAll altObjDir: %v", err)
	}
	altStore, err := OpenObjects(ctx, altObjDir, object.SHA1, ObjectOptions{SharedDir: altGitDir})
	if err != nil {
		t.Fatalf("Open altStore: %v", err)
	}

	altBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("from alternate\n"))
	if err := altStore.Persist(ctx, altBlob); err != nil {
		t.Fatalf("altStore.Persist: %v", err)
	}
	convAltBlob, _ := translate.ConvertObject(ctx, object.KindBlob, []byte("from alternate\n"), object.SHA1, object.SHA256, nil)

	localGitDir := t.TempDir()
	localObjDir := filepath.Join(localGitDir, "objects")
	if err := os.MkdirAll(filepath.Join(localObjDir, "info"), 0o755); err != nil {
		t.Fatalf("MkdirAll info: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localObjDir, "info", "alternates"), []byte(altObjDir+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile alternates: %v", err)
	}

	ts, localStore, err := OpenTranslated(ctx, localObjDir, object.SHA1, TranslatedOpenOptions{
		Store: ObjectOptions{SharedDir: localGitDir},
	})
	if err != nil {
		t.Fatalf("OpenTranslated local: %v", err)
	}

	// Write a conflicting loose-object-idx in the alternate -> ImportLooseObjectIdx must reject with ErrTranslationConflict (REQ-object-translate-loose-scope, REQ-object-translate-derived).
	wrongCompat, _ := object.IDFromRawBytes(object.SHA256, bytes.Repeat([]byte{0x99}, 32))
	badAltIdx, _ := translate.FormatLooseObjectIdx(object.SHA1, object.SHA256, []translate.Pair{
		{StorageID: altBlob.ID(), CompatID: wrongCompat},
	})
	if err := os.WriteFile(objlooseidx.Path(altObjDir), badAltIdx, 0o644); err != nil {
		t.Fatalf("WriteFile alt idx: %v", err)
	}
	if err := localStore.ImportLooseObjectIdx(ctx, ts); !errors.Is(err, translate.ErrTranslationConflict) {
		t.Fatalf("conflicting alternate loose-object-idx import err = %v, want ErrTranslationConflict", err)
	}

	// Replace alternate loose-object-idx with a directory so ReadFile fails -> ImportLooseObjectIdx must report ErrStorageFailure (REQ-object-translate-loose-scope).
	_ = os.Remove(objlooseidx.Path(altObjDir))
	if err := os.Mkdir(objlooseidx.Path(altObjDir), 0o755); err != nil {
		t.Fatalf("Mkdir unreadable idx: %v", err)
	}
	if err := localStore.ImportLooseObjectIdx(ctx, ts); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("unreadable alternate loose-object-idx import err = %v, want ErrStorageFailure", err)
	}

	// Fix alternate loose-object-idx with matching pair -> ImportLooseObjectIdx succeeds!
	_ = os.Remove(objlooseidx.Path(altObjDir))
	goodAltIdx, _ := translate.FormatLooseObjectIdx(object.SHA1, object.SHA256, []translate.Pair{
		{StorageID: altBlob.ID(), CompatID: convAltBlob.ID},
	})
	if err := os.WriteFile(objlooseidx.Path(altObjDir), goodAltIdx, 0o644); err != nil {
		t.Fatalf("WriteFile good alt idx: %v", err)
	}
	if err := localStore.ImportLooseObjectIdx(ctx, ts); err != nil {
		t.Fatalf("ImportLooseObjectIdx with valid alternate: %v", err)
	}

	// Verify ImportLooseObjectIdx on a commit/tree/blob graph where loose-object-idx lists only the commit
	// (requiring recursive derivation of tree and blob) AND verifies native bytes against their ID (REQ-object-translate-derived, REQ-object-translate-derive-verify).
	graphBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("graph blob\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	graphEntry, err := object.NewEntry("g.txt", object.ModeRegular, graphBlob)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	graphTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{graphEntry})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	treeRaw, err := object.ReadAll(ctx, graphTree)
	if err != nil {
		t.Fatalf("ReadAll graphTree: %v", err)
	}
	graphTree2, _ := object.NewTree(ctx, object.SHA1, []object.Entry{graphEntry})
	graphCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      graphTree2,
		Author:    testFSIdent(),
		Committer: testFSIdent(),
		Message:   object.NewStringContent("graph commit\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	commitRaw, err := object.ReadAll(ctx, graphCommit)
	if err != nil {
		t.Fatalf("ReadAll graphCommit: %v", err)
	}
	graphBlobPersist, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("graph blob\n"))
	graphTreePersist, _ := object.NewTree(ctx, object.SHA1, []object.Entry{graphEntry})
	graphCommitPersist, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      graphTreePersist,
		Author:    testFSIdent(),
		Committer: testFSIdent(),
		Message:   object.NewStringContent("graph commit\n"),
	})
	for _, obj := range []object.Object{graphBlobPersist, graphTreePersist, graphCommitPersist} {
		if err := localStore.Persist(ctx, obj); err != nil {
			t.Fatalf("localStore.Persist %s: %v", obj.ID(), err)
		}
	}
	convGraphBlob, err := translate.ConvertObject(ctx, object.KindBlob, []byte("graph blob\n"), object.SHA1, object.SHA256, nil)
	if err != nil {
		t.Fatalf("ConvertObject blob: %v", err)
	}
	convGraphTree, err := translate.ConvertObject(ctx, object.KindTree, treeRaw, object.SHA1, object.SHA256, func(_ context.Context, _ object.ID, _ object.Format) (object.ID, error) {
		return convGraphBlob.ID, nil
	})
	if err != nil {
		t.Fatalf("ConvertObject tree: %v", err)
	}
	convGraphCommit, err := translate.ConvertObject(ctx, object.KindCommit, commitRaw, object.SHA1, object.SHA256, func(_ context.Context, _ object.ID, _ object.Format) (object.ID, error) {
		return convGraphTree.ID, nil
	})
	if err != nil {
		t.Fatalf("ConvertObject commit: %v", err)
	}
	localIdxBytes, err := translate.FormatLooseObjectIdx(object.SHA1, object.SHA256, []translate.Pair{
		{StorageID: graphCommit.ID(), CompatID: convGraphCommit.ID},
	})
	if err != nil {
		t.Fatalf("FormatLooseObjectIdx: %v", err)
	}
	if err := os.WriteFile(objlooseidx.Path(localObjDir), localIdxBytes, 0o644); err != nil {
		t.Fatalf("WriteFile localIdxBytes: %v", err)
	}

	// Corrupting native loose bytes of graphBlob (replacing with another valid loose blob's bytes so
	// framing is valid but digest mismatches graphBlob.ID()) must fail ImportLooseObjectIdx with ErrCorrupt (REQ-object-translate-derive-verify).
	wrongBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("wrong blob!\n"))
	if err := localStore.Persist(ctx, wrongBlob); err != nil {
		t.Fatalf("Persist wrongBlob: %v", err)
	}
	wrongLoosePath, _ := objloose.ObjectPath(localObjDir, wrongBlob.ID())
	corruptLoose, err := os.ReadFile(wrongLoosePath)
	if err != nil {
		t.Fatalf("ReadFile wrongLoosePath: %v", err)
	}
	blobLoosePath, _ := objloose.ObjectPath(localObjDir, graphBlob.ID())
	origBlobLoose, err := os.ReadFile(blobLoosePath)
	if err != nil {
		t.Fatalf("ReadFile blobLoosePath: %v", err)
	}
	_ = os.Chmod(blobLoosePath, 0o644)
	if err := os.WriteFile(blobLoosePath, corruptLoose, 0o444); err != nil {
		t.Fatalf("WriteFile corruptLoose: %v", err)
	}
	if err := localStore.ImportLooseObjectIdx(ctx, ts); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ImportLooseObjectIdx with corrupt native dependency err = %v, want ErrCorrupt", err)
	}
	_ = os.Chmod(blobLoosePath, 0o644)
	if err := os.WriteFile(blobLoosePath, origBlobLoose, 0o444); err != nil {
		t.Fatalf("WriteFile origBlobLoose: %v", err)
	}

	if err := localStore.ImportLooseObjectIdx(ctx, ts); err != nil {
		t.Fatalf("ImportLooseObjectIdx over commit/tree/blob graph: %v", err)
	}
	if gotC, err := ts.MapID(ctx, graphCommit.ID(), object.SHA256); err != nil || gotC != convGraphCommit.ID {
		t.Fatalf("MapID(graphCommit) = (%v, %v), want %v", gotC, err, convGraphCommit.ID)
	}

	// IngestPack through TranslatingStore installs a real .pack + .idx in localStore AND updates loose-object-idx!
	stageDir := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatalf("MkdirAll stageDir: %v", err)
	}
	stageStore, _ := OpenObjects(ctx, stageDir, object.SHA1, ObjectOptions{})
	entry, _ := object.NewEntry("alt.txt", object.ModeRegular, altBlob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    testFSIdent(),
		Committer: testFSIdent(),
		Message:   object.NewStringContent("Packed commit\n"),
	})
	_ = stageStore.Persist(ctx, tree, commit)
	packRes, err := corepack.Write(ctx, stageStore, []object.ID{tree.ID(), commit.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}

	ingRes, err := translate.IngestPack(ctx, ts, bytes.NewReader(packRes.PackBytes), translate.PackIngestOptions{
		Publish: corepack.PublishOptions{WriteReverseIndex: true},
	})
	if err != nil {
		t.Fatalf("IngestTranslatedPack: %v", err)
	}
	if !strings.HasPrefix(ingRes.PackName, "pack-") {
		t.Fatalf("expected installed PackName, got %q", ingRes.PackName)
	}

	compatCommitID, err := ts.MapID(ctx, commit.ID(), object.SHA256)
	if err != nil {
		t.Fatalf("MapID packed commit: %v", err)
	}
	compatCommitObj, err := ts.Commit(ctx, compatCommitID)
	if err != nil {
		t.Fatalf("ts.Commit(compatCommitID): %v", err)
	}
	msgContent, err := compatCommitObj.Message(ctx)
	if err != nil {
		t.Fatalf("Message: %v", err)
	}
	msgRc, _ := msgContent.Open(ctx)
	var msgBuf bytes.Buffer
	_, _ = msgBuf.ReadFrom(msgRc)
	_ = msgRc.Close()
	if msgBuf.String() != "Packed commit\n" {
		t.Fatalf("unexpected packed compat commit message: %q", msgBuf.String())
	}
	_ = localStore
}

func TestTranslatedPromisorPackPreservesProvenanceAndMaxObjects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objectsDir := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	ts, storeOff, err := OpenTranslated(ctx, objectsDir, object.SHA1, TranslatedOpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslated: %v", err)
	}

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promisor-fs-1\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promisor-fs-2\n"))
	stageDir := filepath.Join(t.TempDir(), "stage-objects")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatalf("MkdirAll stage: %v", err)
	}
	stageStore, err := OpenObjects(ctx, stageDir, object.SHA1, ObjectOptions{})
	if err != nil {
		t.Fatalf("Open stage: %v", err)
	}
	if err := stageStore.Persist(ctx, b1, b2); err != nil {
		t.Fatalf("stage Persist: %v", err)
	}
	wRes, err := corepack.Write(ctx, stageStore, []object.ID{b1.ID(), b2.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}

	// Enforce MaxObjects limit on IngestTranslatedPack.
	if _, err := translate.IngestPack(ctx, ts, bytes.NewReader(wRes.PackBytes), translate.PackIngestOptions{
		Publish: corepack.PublishOptions{MaxObjects: 1},
	}); !errors.Is(err, corepack.ErrWritingOverflow) {
		t.Fatalf("IngestTranslatedPack exceeding MaxObjects = %v, want ErrPackWritingOverflow", err)
	}

	// Promisor publication via IngestTranslatedPack is refused.
	if _, err := translate.IngestPack(ctx, ts, bytes.NewReader(wRes.PackBytes), translate.PackIngestOptions{
		Publish: corepack.PublishOptions{Promisor: true},
	}); !errors.Is(err, translate.ErrTranslationUnavailable) {
		t.Fatalf("IngestTranslatedPack(Promisor=true) = %v, want ErrTranslationUnavailable", err)
	}

	// Publish promisor pack on underlying store with PromisorRefs: must write .promisor sidecar on disk!
	rec, err := storeOff.IngestPack(ctx, bytes.NewReader(wRes.PackBytes), objpack.PackPublishOptions{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{{ID: b1.ID(), RefName: "refs/heads/main"}},
	})
	if err != nil {
		t.Fatalf("IngestPack(Promisor): %v", err)
	}
	promPath := filepath.Join(objectsDir, "pack", rec.Name()+".promisor")
	promRaw, err := os.ReadFile(promPath)
	if err != nil || !strings.Contains(string(promRaw), "refs/heads/main") {
		t.Fatalf("expected .promisor sidecar with ref at %s, got (%q, %v)", promPath, string(promRaw), err)
	}
	if _, present, err := storeOff.HasPromisorEvidence(ctx); err != nil || !present {
		t.Fatalf("HasPromisorEvidence = (%v, %v), want true", present, err)
	}

	// Subsequent OpenTranslated must refuse partial repository (REQ-object-translate-open-history).
	_, _, err = OpenTranslated(ctx, objectsDir, object.SHA1, TranslatedOpenOptions{})
	if !errors.Is(err, translate.ErrTranslationUnavailable) {
		t.Fatalf("OpenTranslated after promisor pack = %v, want ErrTranslationUnavailable", err)
	}

	// Zero-object pack publish failure reports StorageFailureError.
	cleanDir := filepath.Join(t.TempDir(), "clean-objects")
	if err := os.MkdirAll(cleanDir, 0o755); err != nil {
		t.Fatalf("MkdirAll clean: %v", err)
	}
	tsClean, _, err := OpenTranslated(ctx, cleanDir, object.SHA1, TranslatedOpenOptions{})
	if err != nil {
		t.Fatalf("OpenTranslated(clean): %v", err)
	}
	emptyPackRes, err := corepack.Write(ctx, stageStore, nil, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write(empty): %v", err)
	}
	// Block objects/pack creation with a regular file so PublishIndexedPack fails after 0-object derive step.
	if err := os.WriteFile(filepath.Join(cleanDir, "pack"), []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	_, err = translate.IngestPack(ctx, tsClean, bytes.NewReader(emptyPackRes.PackBytes), translate.PackIngestOptions{})
	if !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("0-object pack publish failure = %v, want ErrStorageFailure", err)
	}

	// Post-Close translated/pack-publisher guards unwrap fs.ErrClosed, and mid-open OpenTranslated failure
	// closes opened packfile handles so immediate os.RemoveAll succeeds cleanly.
	if err := stageStore.Close(); err != nil {
		t.Fatalf("stageStore.Close: %v", err)
	}
	if _, err := stageStore.LoadLooseObjectIdx(ctx); !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed LoadLooseObjectIdx = %v, want ErrStorageFailure + fs.ErrClosed", err)
	}
	if _, _, err := stageStore.HasPromisorEvidence(ctx); !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed HasPromisorEvidence = %v, want ErrStorageFailure + fs.ErrClosed", err)
	}
	if _, err := stageStore.PublishPack(ctx, wRes.PackBytes, nil, wRes.PackChecksum, corepack.PublishOptions{}); !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed PublishPack = %v, want ErrStorageFailure + fs.ErrClosed", err)
	}
	if _, err := stageStore.PublishPackStream(ctx, bytes.NewReader(wRes.PackBytes), nil, wRes.PackChecksum, corepack.PublishOptions{}); !errors.Is(err, object.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed PublishPackStream = %v, want ErrStorageFailure + fs.ErrClosed", err)
	}

	midFailDir := filepath.Join(t.TempDir(), "mid-open-translated")
	midFailObjs := filepath.Join(midFailDir, "objects")
	midSeedOpts := DefaultObjectOptions()
	midSeedOpts.CreateDirs = true
	midSeedOpts.SharedDir = midFailDir
	midSeed, err := OpenObjects(ctx, midFailObjs, object.SHA1, midSeedOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := midSeed.IngestPack(ctx, bytes.NewReader(wRes.PackBytes), objpack.PackPublishOptions{Promisor: true}); err != nil {
		t.Fatal(err)
	}
	if err := midSeed.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenTranslated(ctx, midFailObjs, object.SHA1, TranslatedOpenOptions{Store: midSeedOpts}); !errors.Is(err, translate.ErrTranslationUnavailable) {
		t.Fatalf("OpenTranslated(promisor) = %v, want ErrTranslationUnavailable", err)
	}
	if err := os.RemoveAll(midFailDir); err != nil {
		t.Fatalf("os.RemoveAll after failed OpenTranslated: %v", err)
	}
}

func testFSIdent() object.Identity {
	return object.Identity{
		Name:  "FS Translator",
		Email: "fs@example.com",
		When:  object.RecordedTime{Seconds: 1700000900, OffsetMinutes: 0},
	}
}
