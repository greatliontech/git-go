package gitdir

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/stores/object/loose"
)

func openInternalTestObjects(t testing.TB, ctx context.Context, objectsDir string, format object.Format) (*ObjectStore, error) {
	t.Helper()
	opts := DefaultObjectOptions()
	opts.CreateDirs = true
	st, err := OpenObjects(ctx, objectsDir, format, opts)
	if err == nil {
		t.Cleanup(func() { _ = st.Close() })
	}
	return st, err
}

func openInternalTestObjectsWithOptions(t testing.TB, ctx context.Context, objectsDir string, format object.Format, opts ObjectOptions) (*ObjectStore, error) {
	t.Helper()
	opts.CreateDirs = true
	st, err := OpenObjects(ctx, objectsDir, format, opts)
	if err == nil {
		t.Cleanup(func() { _ = st.Close() })
	}
	return st, err
}

func TestFSStoreAlternatesAdoptionAndTips(t *testing.T) {
	ctx := context.Background()

	// Create alternate repository with objects and refs.
	altRepoDir := filepath.Join(t.TempDir(), "alt-repo.git")
	altObjectsDir := filepath.Join(altRepoDir, "objects")
	altRefsHeads := filepath.Join(altRepoDir, "refs", "heads")
	altRefsTags := filepath.Join(altRepoDir, "refs", "tags")
	_ = os.MkdirAll(altRefsHeads, 0o777)
	_ = os.MkdirAll(altRefsTags, 0o777)

	altStore, err := openInternalTestObjects(t, context.Background(), altObjectsDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewObjectStore alt: %v", err)
	}
	altBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("from lender!\n"))
	if err := altStore.Persist(ctx, altBlob); err != nil {
		t.Fatalf("altStore.Persist: %v", err)
	}
	_ = os.WriteFile(filepath.Join(altRefsHeads, "main"), []byte(altBlob.ID().String()+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(altRefsTags, "v1.0"), []byte(altBlob.ID().String()+"\n"), 0o644)

	// Create borrower store and edit alternates (REQ-object-directory-alternates-edit).
	borrowerDir := filepath.Join(t.TempDir(), "borrower", "objects")
	borrower, err := openInternalTestObjects(t, context.Background(), borrowerDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewObjectStore borrower: %v", err)
	}

	editRes, err := borrower.EditAlternates(ctx, nil, []AlternateEdit{
		{Op: AlternateAdd, Path: altObjectsDir},
	}, time.Second, time.Second)
	if err != nil {
		t.Fatalf("EditAlternates: %v", err)
	}
	if len(editRes.NewEntries) != 1 || editRes.NewEntries[0] != altObjectsDir {
		t.Fatalf("EditAlternates result = %+v", editRes)
	}

	// Wrong expected list must fail with ErrAlternateConflict (REQ-object-directory-alternates-edit-endings).
	if _, err := borrower.EditAlternates(ctx, nil, nil, time.Second, time.Second); !errors.Is(err, multi.ErrAlternateConflict) {
		t.Fatalf("EditAlternates with wrong expected list = %v, want ErrAlternateConflict", err)
	}

	// Borrower sees altBlob via Has/Object, but HasLocal is false (REQ-object-directory-alternates-order, REQ-object-directory-alternates-links).
	if has, err := borrower.Has(ctx, altBlob.ID()); err != nil || !has {
		t.Fatalf("borrower.Has(altBlob) = (%v, %v), want (true, nil)", has, err)
	}
	if hasLocal, err := borrower.HasLocal(ctx, altBlob.ID()); err != nil || hasLocal {
		t.Fatalf("borrower.HasLocal(altBlob) = (%v, %v), want (false, nil)", hasLocal, err)
	}
}

func TestAlternatesUTF8AndCommentQuoting(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// 1. UTF-8 alternate path without control/quote/comment bytes must be written
	// literally without core.quotePath octal escapes (REQ-object-directory-alternates-write).
	utf8AltObjects := filepath.Join(root, "alt-café", "objects")
	utf8AltStore, err := openInternalTestObjects(t, context.Background(), utf8AltObjects, object.SHA1)
	if err != nil {
		t.Fatalf("NewObjectStore utf8Alt: %v", err)
	}
	utf8Blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("utf8 lender\n"))
	if err := utf8AltStore.Persist(ctx, utf8Blob); err != nil {
		t.Fatalf("utf8AltStore.Persist: %v", err)
	}

	borrowerDir := filepath.Join(root, "borrower", "objects")
	borrower, err := openInternalTestObjects(t, context.Background(), borrowerDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewObjectStore borrower: %v", err)
	}
	if _, err := borrower.EditAlternates(ctx, nil, []AlternateEdit{
		{Op: AlternateAdd, Path: utf8AltObjects},
	}, time.Second, time.Second); err != nil {
		t.Fatalf("EditAlternates utf8: %v", err)
	}

	altFile := filepath.Join(borrowerDir, "info", "alternates")
	rawBytes, err := os.ReadFile(altFile)
	if err != nil {
		t.Fatalf("ReadFile alternates: %v", err)
	}
	wantUTF8Line := multi.QuoteAlternatePath(utf8AltObjects)
	if got, want := string(rawBytes), wantUTF8Line+"\n"; got != want {
		t.Fatalf("on-disk UTF-8 alternates = %q, want %q", got, want)
	}
	if !strings.Contains(string(rawBytes), "alt-café") {
		t.Fatalf("on-disk UTF-8 alternates escaped UTF-8 bytes: %q", string(rawBytes))
	}
	if has, err := borrower.Has(ctx, utf8Blob.ID()); err != nil || !has {
		t.Fatalf("borrower.Has(utf8Blob) = (%v, %v), want (true, nil)", has, err)
	}
	_ = borrower.Close()

	// 2. Relative alternate starting with '#' plus UTF-8 bytes must C-quote for '#'
	// without octal-escaping UTF-8 bytes.
	hashRelObjects := filepath.Join(borrowerDir, "#hash-café", "objects")
	if _, err := openInternalTestObjects(t, context.Background(), hashRelObjects, object.SHA1); err != nil {
		t.Fatalf("NewObjectStore hashRel: %v", err)
	}
	borrower2, err := OpenObjects(ctx, borrowerDir, object.SHA1, ObjectOptions{})
	if err != nil {
		t.Fatalf("Open borrower2: %v", err)
	}
	if _, err := borrower2.EditAlternates(ctx, []string{utf8AltObjects}, []AlternateEdit{
		{Op: AlternateAdd, Path: "#hash-café/objects"},
	}, time.Second, time.Second); err != nil {
		t.Fatalf("EditAlternates #hash-café: %v", err)
	}
	rawBytes2, err := os.ReadFile(altFile)
	if err != nil {
		t.Fatalf("ReadFile alternates 2: %v", err)
	}
	wantRaw2 := wantUTF8Line + "\n\"#hash-café/objects\"\n"
	if string(rawBytes2) != wantRaw2 {
		t.Fatalf("on-disk #hash UTF-8 alternates = %q, want %q", string(rawBytes2), wantRaw2)
	}
	_ = borrower2.Close()

	// 3. Quoted lines with trailing '# comment' must unquote cleanly, whereas
	// malformed trailing non-comment text falls back to literal raw line
	// (REQ-object-directory-alternates-quoted, REQ-object-directory-alternates-literal).
	altCommented1 := filepath.Join(root, "alt-comment-1", "objects")
	altCommented2 := filepath.Join(root, "alt-comment-2", "objects")
	st1, err := openInternalTestObjects(t, context.Background(), altCommented1, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	st2, err := openInternalTestObjects(t, context.Background(), altCommented2, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("c1\n"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("c2\n"))
	_ = st1.Persist(ctx, b1)
	_ = st2.Persist(ctx, b2)

	q1 := strings.ReplaceAll(altCommented1, `\`, `\\`)
	q2 := strings.ReplaceAll(altCommented2, `\`, `\\`)
	handcrafted := "\"" + q1 + "\" \t # trailing comment\n" +
		"\"" + q2 + "\"#immediate comment\n" +
		"\"premature\"extra\n"
	if err := os.WriteFile(altFile, []byte(handcrafted), 0o644); err != nil {
		t.Fatal(err)
	}

	borrower3, err := OpenObjects(ctx, borrowerDir, object.SHA1, ObjectOptions{})
	if err != nil {
		t.Fatalf("Open borrower3: %v", err)
	}
	defer func() { _ = borrower3.Close() }()

	for _, id := range []object.ID{b1.ID(), b2.ID()} {
		if has, err := borrower3.Has(ctx, id); err != nil || !has {
			t.Fatalf("borrower3.Has(%s) from commented quoted alternate = (%v, %v), want (true, nil)", id, has, err)
		}
	}

	_, conflictErr := borrower3.EditAlternates(ctx, nil, nil, time.Second, time.Second)
	var altConflict *multi.AlternateConflictError
	if !errors.As(conflictErr, &altConflict) {
		t.Fatalf("expected AlternateConflictError, got %v", conflictErr)
	}
	wantParsed := []string{altCommented1, altCommented2, `"premature"extra`}
	if !slices.Equal(altConflict.Actual, wantParsed) {
		t.Fatalf("parsed alternates = %q, want %q", altConflict.Actual, wantParsed)
	}
}

func FuzzLooseAndAlternates(f *testing.F) {
	f.Add([]byte("blob 5\x00hello"), []byte("/path/to/objects\n\"/quoted/path\\n\"\n# comment\n"))
	f.Add([]byte("invalid"), []byte("\"unclosed quote\n"))

	f.Fuzz(func(t *testing.T, rawLoose []byte, rawAlternates []byte) {
		_, _ = shallow.ParseFile(object.SHA1, rawAlternates, "shallow")

		dir := t.TempDir()
		infoDir := filepath.Join(dir, "info")
		_ = os.MkdirAll(infoDir, 0o777)
		_ = os.WriteFile(filepath.Join(infoDir, "alternates"), rawAlternates, 0o644)
		if st, err := OpenObjects(context.Background(), dir, object.SHA1, ObjectOptions{}); err == nil {
			_ = st.Alternates()
			_ = st.Close()
		}

		loosePath := filepath.Join(dir, "00", strings.Repeat("1", 38))
		_ = os.MkdirAll(filepath.Dir(loosePath), 0o777)
		if err := os.WriteFile(loosePath, rawLoose, 0o644); err != nil {
			return
		}
		id, _ := object.ParseID(object.SHA1, "00"+strings.Repeat("1", 38))
		_, _, _ = objloose.ReadHeader(loosePath, id)
	})
}

func TestFSStoreDissociateAndConcurrentRoundAbandonment(t *testing.T) {
	ctx := context.Background()
	altRepoDir := t.TempDir()
	localRepoDir := t.TempDir()

	altObjectsDir := filepath.Join(altRepoDir, "objects")
	localObjectsDir := filepath.Join(localRepoDir, "objects")
	altStore, err := openInternalTestObjects(t, context.Background(), altObjectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	localStore, err := openInternalTestObjects(t, context.Background(), localObjectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	// Populate altStore with an ordinary blob + a promisor blob.
	altOrdBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("from-alternate-ordinary\n"))
	altPromBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("from-alternate-promisor\n"))
	if err := altStore.Persist(ctx, altOrdBlob); err != nil {
		t.Fatal(err)
	}
	if err := altStore.PersistPromisor(ctx, altPromBlob); err != nil {
		t.Fatal(err)
	}

	// Link altObjectsDir into localStore's info/alternates.
	if _, err := localStore.EditAlternates(ctx, nil, []AlternateEdit{
		{Op: AlternateAdd, Path: altObjectsDir},
	}, time.Second, time.Second); err != nil {
		t.Fatalf("EditAlternates: %v", err)
	}
	localBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("already-local\n"))
	if err := localStore.Persist(ctx, localBlob); err != nil {
		t.Fatal(err)
	}

	// Test alternate conflict detection if info/alternates changes mid-Dissociate (REQ-object-directory-dissociate-endings).
	_, err = localStore.Dissociate(ctx, DissociateOptions{
		beforeEditHook: func(_ context.Context) error {
			// Mutate info/alternates externally before Step 3!
			extraAlt := filepath.Join(t.TempDir(), "objects")
			_ = os.MkdirAll(extraAlt, 0o777)
			return os.WriteFile(filepath.Join(localObjectsDir, "info", "alternates"), []byte(altObjectsDir+"\n"+extraAlt+"\n"), 0o644)
		},
	})
	if !errors.Is(err, multi.ErrAlternateConflict) {
		t.Fatalf("Dissociate with mutated alternates = %v, want ErrAlternateConflict", err)
	}
	// Restore single alternate entry and run clean Dissociate on a fresh store pair so alternate-only import is exercised cleanly.
	localRepoDir2 := t.TempDir()
	localStore2, err := openInternalTestObjects(t, context.Background(), filepath.Join(localRepoDir2, "objects"), object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := localStore2.EditAlternates(ctx, nil, []AlternateEdit{
		{Op: AlternateAdd, Path: altObjectsDir},
	}, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}
	dissocRes, err := localStore2.Dissociate(ctx, DissociateOptions{})
	if err != nil {
		t.Fatalf("Dissociate: %v", err)
	}
	if len(dissocRes.ImportedObjects) != 2 || len(dissocRes.RemovedEntries) == 0 {
		t.Fatalf("unexpected DissociateResult: %+v", dissocRes)
	}
	// Quiescent retirement closes detached alternate handles on localStore2 immediately
	// without waiting for localStore2.Close(). Close only the separate test stores that
	// still reference altRepoDir before deleting altRepoDir.
	localStore2.mu.RLock()
	retCG := len(localStore2.retiredCGStores)
	retAlt := len(localStore2.retiredAlternates)
	localStore2.mu.RUnlock()
	if retCG != 0 || retAlt != 0 || localStore2.retiredCount.Load() != 0 {
		t.Fatalf("expected quiescent Dissociate to drain retired handles, got cg=%d alt=%d count=%d", retCG, retAlt, localStore2.retiredCount.Load())
	}
	if err := altStore.Close(); err != nil {
		t.Fatal(err)
	}
	if err := localStore.Close(); err != nil {
		t.Fatal(err)
	}
	// Verify localStore2 still holds both objects locally with promisor mark preserved even after deleting altRepoDir! (REQ-object-directory-dissociate).
	if err := os.RemoveAll(altRepoDir); err != nil {
		t.Fatal(err)
	}
	for _, id := range []object.ID{altOrdBlob.ID(), altPromBlob.ID()} {
		if has, err := localStore2.HasLocal(ctx, id); err != nil || !has {
			t.Fatalf("HasLocal(%s) after Dissociate = (%v, %v), want true", id, has, err)
		}
	}
	promIDs, err := localStore2.PromisorObjects(ctx)
	if err != nil || !slices.Contains(promIDs, altPromBlob.ID()) {
		t.Fatalf("expected imported promisor blob to retain .promisor mark after Dissociate, got %v (err=%v)", promIDs, err)
	}

	// Test concurrent round abandonment when another round announces a switch after start snapshot (REQ-object-removal-serial, REQ-object-directory-since).
	var overlapOnce1 bool
	_, err = localStore2.RunRemovalRound(ctx, repack.RemovalRoundOptions{
		Retention: gc.RetentionRemoveRemovable,
		Rewrite:   repack.RewriteAllIntoOne,
		RootSources: []gc.RootSource{gc.RootSourceFunc(func(hookCtx context.Context) ([]object.ID, error) {
			if !overlapOnce1 {
				overlapOnce1 = true
				_, innerErr := localStore2.RunRemovalRound(hookCtx, repack.RemovalRoundOptions{
					Retention: gc.RetentionRetainAll,
					Rewrite:   repack.RewriteAllIntoOne,
				})
				return nil, innerErr
			}
			return nil, nil
		})},
	})
	if !errors.Is(err, repack.ErrRoundAbandoned) {
		t.Fatalf("expected outer round to abandon with ErrRoundAbandoned after inner round switch, got %v", err)
	}
}

func TestCompanionPIDAcrossAlternatesShallowMIDXAndTranslated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	for _, sub := range []string{"pack", "info"} {
		if err := os.MkdirAll(filepath.Join(objectsDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	altObjectsDir := filepath.Join(t.TempDir(), "alt", "objects")
	if _, err := openInternalTestObjects(t, context.Background(), altObjectsDir, object.SHA1); err != nil {
		t.Fatalf("openInternalTestObjects(context.Background(), alt): %v", err)
	}

	opts := DefaultObjectOptions()
	opts.SharedDir = repoDir
	opts.CompanionPID = 8765

	ts, store, err := OpenTranslated(ctx, objectsDir, object.SHA1, TranslatedOpenOptions{
		Store: opts,
	})
	if err != nil {
		t.Fatalf("OpenTranslated: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 1. midxStore.AcquireLock creates ~pid.lock while held and cleans up on Close/Rollback.
	midxPIDPath := filepath.Join(objectsDir, "pack", "multi-pack-index~pid.lock")
	lf, err := store.midxStore.AcquireLock(ctx, 0)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	rawMIDXPID, err := os.ReadFile(midxPIDPath)
	if err != nil || string(rawMIDXPID) != "pid 8765\n" {
		t.Fatalf("multi-pack-index~pid.lock while held = %q (%v), want %q", rawMIDXPID, err, "pid 8765\n")
	}
	if err := lf.Close(); err != nil {
		t.Fatalf("lf.Close: %v", err)
	}
	if _, stErr := os.Lstat(midxPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("multi-pack-index~pid.lock survived Close: %v", stErr)
	}

	// 2. Alternates lock accompanies info/alternates.lock with info/alternates~pid.lock on commit and rollback.
	altPIDPath := filepath.Join(objectsDir, "info", "alternates~pid.lock")
	var sawAltCommitPID string
	if err := store.HoldMaintenanceLock(ctx, gc.LockExclusive, time.Second, store.pidLockOpts, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
		_, uErr := store.updateAlternatesLocked(lockCtx, nil, time.Second, "conflict", "test", func(_ context.Context, _ []string) ([]string, error) {
			raw, rErr := os.ReadFile(altPIDPath)
			if rErr == nil {
				sawAltCommitPID = string(raw)
			}
			return []string{altObjectsDir}, nil
		})
		return uErr
	}); err != nil {
		t.Fatalf("updateAlternatesLocked commit: %v", err)
	}
	if sawAltCommitPID != "pid 8765\n" {
		t.Fatalf("alternates~pid.lock while held = %q, want %q", sawAltCommitPID, "pid 8765\n")
	}
	if _, stErr := os.Lstat(altPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("alternates~pid.lock survived commit: %v", stErr)
	}

	// Conflict on EditAlternates triggers non-commit rollback and removes alternates~pid.lock.
	if _, err := store.EditAlternates(ctx, nil, []AlternateEdit{{Op: AlternateRemove, Path: altObjectsDir}}, time.Second, time.Second); err == nil {
		t.Fatal("expected conflict error on mismatched expected alternates")
	}
	if _, stErr := os.Lstat(altPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("alternates~pid.lock survived conflict rollback: %v", stErr)
	}

	// 3. ShallowStore().ChangeShallow forwards CompanionPID and cleans up shallow~pid.lock on commit and conflict rollback.
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	entry, _ := object.NewEntry("hello.txt", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	sig := object.Identity{Name: "Test", Email: "t@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	c0, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    sig,
		Committer: sig,
		Message:   object.NewStringContent("c0\n"),
	})
	commitObj, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   []object.Commit{c0},
		Author:    sig,
		Committer: sig,
		Message:   object.NewStringContent("shallow root\n"),
	})
	// Persisting through TranslatedStore also exercises loose-object-idx~pid.lock!
	if err := ts.Persist(ctx, blob, tree, c0, commitObj); err != nil {
		t.Fatalf("ts.Persist: %v", err)
	}
	looseIdxPIDPath := filepath.Join(objectsDir, "loose-object-idx~pid.lock")
	if _, stErr := os.Lstat(looseIdxPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("loose-object-idx~pid.lock survived translated Persist: %v", stErr)
	}

	shallowPIDPath := filepath.Join(repoDir, "shallow~pid.lock")
	if _, err := store.ShallowStore().ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    nil,
		Replacement: []object.ID{commitObj.ID()},
	}); err != nil {
		t.Fatalf("ChangeShallow commit: %v", err)
	}
	if _, stErr := os.Lstat(shallowPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("shallow~pid.lock survived ChangeShallow commit: %v", stErr)
	}
	if _, err := store.ShallowStore().ChangeShallow(ctx, shallow.ChangeOptions{
		Expected:    nil,
		Replacement: nil,
	}); !errors.Is(err, shallow.ErrConflict) {
		t.Fatalf("ChangeShallow conflict = %v, want ErrShallowConflict", err)
	}
	if _, stErr := os.Lstat(shallowPIDPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("shallow~pid.lock survived ChangeShallow conflict rollback: %v", stErr)
	}
}

func TestUnusableAlternateDoesNotRecurseIntoTransitiveAlternates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rootDir := t.TempDir()
	grandchildDir := filepath.Join(rootDir, "grandchild", "objects")
	grandchild, err := openInternalTestObjects(t, context.Background(), grandchildDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = grandchild.Close() }()

	secretBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("transitive-secret\n"))
	if err := grandchild.Persist(ctx, secretBlob); err != nil {
		t.Fatal(err)
	}

	// Create brokenAlt whose pack directory contains a corrupt .idx + .pack pair so openReadOnlyAlternate fails,
	// while brokenAlt/info/alternates points to grandchildDir!
	brokenAltDir := filepath.Join(rootDir, "broken-alt", "objects")
	if err := os.MkdirAll(filepath.Join(brokenAltDir, "pack"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(brokenAltDir, "info"), 0o777); err != nil {
		t.Fatal(err)
	}
	stem := "pack-" + strings.Repeat("a", 40)
	if err := os.WriteFile(filepath.Join(brokenAltDir, "pack", stem+".pack"), []byte("corrupt-pack"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenAltDir, "pack", stem+".idx"), []byte("corrupt-idx"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenAltDir, "info", "alternates"), []byte(grandchildDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	borrowerDir := filepath.Join(rootDir, "borrower", "objects")
	if err := os.MkdirAll(filepath.Join(borrowerDir, "info"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(borrowerDir, "info", "alternates"), []byte(brokenAltDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	borrower, err := openInternalTestObjects(t, context.Background(), borrowerDir, object.SHA1)
	if err != nil {
		t.Fatalf("openInternalTestObjects(context.Background(), borrower) with unusable alternate failed: %v", err)
	}
	defer func() { _ = borrower.Close() }()

	if alts := borrower.Alternates(); len(alts) != 0 {
		t.Fatalf("borrower.Alternates() = %v, want empty (unusable brokenAlt must not recurse into grandchild)", alts)
	}
	if has, err := borrower.Has(ctx, secretBlob.ID()); err != nil || has {
		t.Fatalf("borrower.Has(secretBlob) = (%v, %v), want (false, nil)", has, err)
	}
}

func TestAlternatesDiamondDFSOrderAndDepth5DiamondSuppression(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Diamond DFS order: root -> [A, C], A -> [C, B] MUST resolve [A, C, B] (NOT [A, B, C]).
	root1 := t.TempDir()
	mkAlt := func(name string) (string, *ObjectStore) {
		dir := filepath.Join(root1, name, "objects")
		st, err := openInternalTestObjects(t, context.Background(), dir, object.SHA1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return dir, st
	}
	dirA, _ := mkAlt("A")
	dirB, _ := mkAlt("B")
	dirC, _ := mkAlt("C")
	if err := os.WriteFile(filepath.Join(dirA, "info", "alternates"), []byte(dirC+"\n"+dirB+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	borrower1Dir := filepath.Join(root1, "borrower", "objects")
	_ = os.MkdirAll(filepath.Join(borrower1Dir, "info"), 0o755)
	if err := os.WriteFile(filepath.Join(borrower1Dir, "info", "alternates"), []byte(dirA+"\n"+dirC+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	borrower1, err := OpenObjects(ctx, borrower1Dir, object.SHA1, ObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = borrower1.Close() }()

	wantDiamond := []string{
		canonicalizePath(dirA),
		canonicalizePath(dirC),
		canonicalizePath(dirB),
	}
	var gotDiamond []string
	for _, p := range borrower1.Alternates() {
		gotDiamond = append(gotDiamond, canonicalizePath(p))
	}
	if !slices.Equal(gotDiamond, wantDiamond) {
		t.Fatalf("diamond Alternates() = %v, want %v", gotDiamond, wantDiamond)
	}

	// 2. Depth-5 diamond suppression: root -> [D0, D5], D0->D1->D2->D3->D4->D5, D5 -> [X].
	// True DFS admits D5 at depth 5 (suppressing X at depth 6) and then suppresses root's duplicate D5!
	root2 := t.TempDir()
	mkChainDir := func(name string) (string, *ObjectStore) {
		dir := filepath.Join(root2, name, "objects")
		st, err := openInternalTestObjects(t, context.Background(), dir, object.SHA1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return dir, st
	}
	dirD0, _ := mkChainDir("D0")
	dirD1, _ := mkChainDir("D1")
	dirD2, _ := mkChainDir("D2")
	dirD3, _ := mkChainDir("D3")
	dirD4, _ := mkChainDir("D4")
	dirD5, _ := mkChainDir("D5")
	dirX, stX := mkChainDir("X")
	xBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("beyond-depth-5-diamond\n"))
	if err := stX.Persist(ctx, xBlob); err != nil {
		t.Fatal(err)
	}
	for parentDir, childDir := range map[string]string{
		dirD0: dirD1,
		dirD1: dirD2,
		dirD2: dirD3,
		dirD3: dirD4,
		dirD4: dirD5,
		dirD5: dirX,
	} {
		if err := os.WriteFile(filepath.Join(parentDir, "info", "alternates"), []byte(childDir+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	borrower2Dir := filepath.Join(root2, "borrower", "objects")
	_ = os.MkdirAll(filepath.Join(borrower2Dir, "info"), 0o755)
	if err := os.WriteFile(filepath.Join(borrower2Dir, "info", "alternates"), []byte(dirD0+"\n"+dirD5+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	borrower2, err := OpenObjects(ctx, borrower2Dir, object.SHA1, ObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = borrower2.Close() }()

	if has, err := borrower2.Has(ctx, xBlob.ID()); err != nil || has {
		t.Fatalf("borrower2.Has(xBlob beyond depth-5 diamond) = (%v, %v), want (false, nil)", has, err)
	}
	if len(borrower2.Alternates()) != 6 {
		t.Fatalf("borrower2.Alternates() len = %d (%v), want 6 (D0..D5 without X)", len(borrower2.Alternates()), borrower2.Alternates())
	}
}

type funcClock struct {
	nowFn func() time.Time
}

func (c funcClock) Now() time.Time      { return c.nowFn() }
func (c funcClock) Step() time.Duration { return time.Nanosecond }

func TestFSStoreDissociateCompactionRootClosureAndSyncObjectsDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sig := object.Identity{Name: "D", Email: "d@example.com", When: object.RecordedTime{Seconds: 1700000000}}

	// 1. Clean Dissociate compacts pre-existing local loose objects + imported alternate objects via Phase 2 all-into-one round!
	altDir1 := filepath.Join(t.TempDir(), "alt1", "objects")
	altSt1, err := openInternalTestObjects(t, context.Background(), altDir1, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = altSt1.Close() }()
	bAlt, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-blob-for-compaction\n"))
	_ = altSt1.Persist(ctx, bAlt)

	locDir1 := filepath.Join(t.TempDir(), "loc1", "objects")
	locSt1, err := openInternalTestObjects(t, context.Background(), locDir1, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locSt1.Close() }()
	bLoose, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local-loose-before-dissociate\n"))
	_ = locSt1.Persist(ctx, bLoose) // written as loose file
	if _, err := locSt1.EditAlternates(ctx, nil, []AlternateEdit{{Op: AlternateAdd, Path: altDir1}}, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}
	dRes, err := locSt1.Dissociate(ctx, DissociateOptions{})
	if err != nil {
		t.Fatalf("Dissociate: %v", err)
	}
	if len(dRes.WrittenPacks) != 1 {
		t.Fatalf("expected Phase 2 all-into-one compaction to produce 1 pack, got %v", dRes.WrittenPacks)
	}
	looseAfter, err := locSt1.LooseStore().ScanLoose(ctx)
	if err != nil || len(looseAfter) != 0 {
		t.Fatalf("expected 0 loose files remaining after Phase 2 retain-all all-into-one round, got %v (err=%v)", looseAfter, err)
	}

	// 2. Root in RootSources updated in beforeEditHook whose tree/blob lives ONLY in alternate fails with ErrMissing and retains info/alternates!
	altDir2 := filepath.Join(t.TempDir(), "alt2", "objects")
	altSt2, _ := openInternalTestObjects(t, context.Background(), altDir2, object.SHA1)
	defer func() { _ = altSt2.Close() }()
	_ = altSt2.Persist(ctx, bAlt)

	locDir2 := filepath.Join(t.TempDir(), "loc2", "objects")
	locSt2, _ := openInternalTestObjects(t, context.Background(), locDir2, object.SHA1)
	defer func() { _ = locSt2.Close() }()
	_, _ = locSt2.EditAlternates(ctx, nil, []AlternateEdit{{Op: AlternateAdd, Path: altDir2}}, time.Second, time.Second)

	bLateOnlyAlt, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("late-only-in-alt\n"))
	eLate, _ := object.NewEntry("late.txt", object.ModeRegular, bLateOnlyAlt)
	trLate, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eLate})
	cLate, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: trLate, Author: sig, Committer: sig, Message: object.NewStringContent("late\n"),
	})
	cLateRaw, _ := object.ReadAll(ctx, cLate)
	cLateStandalone, _ := object.NewLazyObject(cLate.ID(), object.KindCommit, object.NewBytesContent(cLateRaw), nil)

	var lateRoots []object.ID
	_, err = locSt2.Dissociate(ctx, DissociateOptions{
		RootSources: []gc.RootSource{gc.RootSourceFunc(func(context.Context) ([]object.ID, error) {
			return slices.Clone(lateRoots), nil
		})},
		beforeEditHook: func(hCtx context.Context) error {
			_ = altSt2.Persist(hCtx, bLateOnlyAlt, trLate)
			_ = locSt2.Persist(hCtx, cLateStandalone)
			lateRoots = []object.ID{cLateStandalone.ID()}
			return nil
		},
	})
	if !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Dissociate(missing root dependency in local) = %v, want ErrMissing", err)
	}
	if len(locSt2.Alternates()) != 1 {
		t.Fatalf("expected info/alternates retained on failed root closure check, got %v", locSt2.Alternates())
	}

	// 3. Unreadable objectsDir (0o111) during Phase 1 import pack publish fails syncObjectsDirAfterPackPublish with ErrOutcomeUnknown!
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		locDir3 := filepath.Join(t.TempDir(), "loc3", "objects")
		if err := os.MkdirAll(filepath.Join(locDir3, "pack"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(locDir3, "info"), 0o755); err != nil {
			t.Fatal(err)
		}
		armChmod := false
		locSt3, err := OpenObjects(ctx, locDir3, object.SHA1, ObjectOptions{
			Clock: funcClock{nowFn: func() time.Time {
				if armChmod {
					armChmod = false
					_ = os.Chmod(locDir3, 0o111)
				}
				return time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(locDir3, 0o755)
			_ = locSt3.Close()
		})
		if _, err := locSt3.EditAlternates(ctx, nil, []AlternateEdit{{Op: AlternateAdd, Path: altDir1}}, time.Second, time.Second); err != nil {
			t.Fatal(err)
		}
		_, err = locSt3.Dissociate(ctx, DissociateOptions{
			beforeImportHook: func(context.Context) error {
				armChmod = true
				return nil
			},
		})
		if !errors.Is(err, object.ErrOutcomeUnknown) {
			t.Fatalf("Dissociate with unreadable objectsDir during import publish = %v, want ErrOutcomeUnknown", err)
		}
	}
}

func TestConcurrentReadersDuringEditAlternatesAndDissociate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	alt1Dir := filepath.Join(t.TempDir(), "alt1", "objects")
	alt1, err := openInternalTestObjects(t, ctx, alt1Dir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alt1.Close() }()

	alt2Dir := filepath.Join(t.TempDir(), "alt2", "objects")
	alt2, err := openInternalTestObjects(t, ctx, alt2Dir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alt2.Close() }()

	var alt1Blobs []object.Blob
	var alt1Payloads [][]byte
	for i := range 6 {
		payload := []byte("concurrent-alt1-payload-" + strings.Repeat("x", i+1) + "\n")
		b, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
		if bErr != nil {
			t.Fatal(bErr)
		}
		alt1Blobs = append(alt1Blobs, b)
		alt1Payloads = append(alt1Payloads, payload)
	}
	var alt1Objs []object.Object
	for _, b := range alt1Blobs {
		alt1Objs = append(alt1Objs, b)
	}
	if err := alt1.Persist(ctx, alt1Objs...); err != nil {
		t.Fatal(err)
	}

	bAlt2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt2-extra-blob\n"))
	if err := alt2.Persist(ctx, bAlt2); err != nil {
		t.Fatal(err)
	}

	borrowerDir := filepath.Join(t.TempDir(), "borrower", "objects")
	borrower, err := openInternalTestObjects(t, ctx, borrowerDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = borrower.Close() }()

	if _, err := borrower.EditAlternates(ctx, nil, []AlternateEdit{
		{Op: AlternateAdd, Path: alt1Dir},
	}, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}

	localConcurrentBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local-concurrent-persist-blob\n"))
	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for worker := range 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			iter := 0
			for !stop.Load() {
				idx := (w + iter) % len(alt1Blobs)
				targetID := alt1Blobs[idx].ID()
				wantBytes := alt1Payloads[idx]

				has, hErr := borrower.Has(ctx, targetID)
				if hErr != nil {
					errCh <- hErr
					return
				}
				if !has {
					errCh <- errors.New("concurrent borrower.Has returned false for active alternate object")
					return
				}
				obj, oErr := borrower.Object(ctx, targetID)
				if oErr != nil {
					errCh <- oErr
					return
				}
				sz, sErr := obj.Size(ctx)
				if sErr != nil {
					errCh <- sErr
					return
				}
				if sz != uint64(len(wantBytes)) {
					errCh <- errors.New("concurrent borrower.Object size mismatch")
					return
				}
				gotBytes, rErr := object.ReadAll(ctx, obj)
				if rErr != nil {
					errCh <- rErr
					return
				}
				if !bytes.Equal(gotBytes, wantBytes) {
					errCh <- errors.New("concurrent borrower.Object payload mismatch")
					return
				}
				if iter%4 == 0 {
					var seen int
					if eErr := borrower.Each(ctx, func(object.ID) error {
						seen++
						return nil
					}); eErr != nil {
						errCh <- eErr
						return
					}
					if seen < len(alt1Blobs) {
						errCh <- errors.New("concurrent borrower.Each missed alternate objects")
						return
					}
					if _, pErr := borrower.PromisedIDMap(ctx); pErr != nil {
						errCh <- pErr
						return
					}
					if pErr := borrower.Persist(ctx, localConcurrentBlob); pErr != nil {
						errCh <- pErr
						return
					}
				}
				iter++
			}
		}(worker)
	}

	for range 8 {
		cur := borrower.Alternates()
		if _, eErr := borrower.EditAlternates(ctx, cur, []AlternateEdit{
			{Op: AlternateAdd, Path: alt2Dir},
		}, 5*time.Second, 5*time.Second); eErr != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("EditAlternates(add alt2): %v", eErr)
		}
		cur = borrower.Alternates()
		if _, eErr := borrower.EditAlternates(ctx, cur, []AlternateEdit{
			{Op: AlternateRemove, Path: alt2Dir},
		}, 5*time.Second, 5*time.Second); eErr != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("EditAlternates(remove alt2): %v", eErr)
		}
	}

	if _, dErr := borrower.Dissociate(ctx, DissociateOptions{
		MaintWaitBound: 5 * time.Second,
		LockWaitBound:  5 * time.Second,
	}); dErr != nil {
		stop.Store(true)
		wg.Wait()
		t.Fatalf("Dissociate under concurrent readers: %v", dErr)
	}

	stop.Store(true)
	wg.Wait()
	close(errCh)
	for rErr := range errCh {
		if rErr != nil {
			t.Fatalf("concurrent reader error during EditAlternates/Dissociate: %v", rErr)
		}
	}

	// Non-root unreadable/directory info/alternates on a secondary alternate must not drop valid primary alternates,
	// and a root info/alternates read failure must preserve active alternates in memory.
	altBadChildDir := filepath.Join(t.TempDir(), "alt-bad-child", "objects")
	altBadChildStore, err := OpenObjects(ctx, altBadChildDir, object.SHA1, ObjectOptions{CreateDirs: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = altBadChildStore.Close()
	if err := os.RemoveAll(filepath.Join(altBadChildDir, "info", "alternates")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(altBadChildDir, "info", "alternates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := borrower.EditAlternates(ctx, nil, []AlternateEdit{
		{Op: AlternateAdd, Path: alt1Dir},
		{Op: AlternateAdd, Path: altBadChildDir},
	}, 5*time.Second, 5*time.Second); err != nil {
		t.Fatalf("EditAlternates with unreadable nested child info/alternates: %v", err)
	}
	if len(borrower.Alternates()) != 2 {
		t.Fatalf("borrower.Alternates() = %v, want 2 active alternates", borrower.Alternates())
	}

	// Replace root info/alternates with a directory and verify reloadAlternatesLocked fails without wiping borrower.Alternates().
	rootAltFile := filepath.Join(borrowerDir, "info", "alternates")
	if err := os.Remove(rootAltFile); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rootAltFile, 0o755); err != nil {
		t.Fatal(err)
	}
	reloadErr := borrower.reloadAlternates(ctx)
	if !errors.Is(reloadErr, object.ErrStorageFailure) {
		t.Fatalf("reloadAlternatesLocked(root directory) = %v, want ErrStorageFailure", reloadErr)
	}
	if len(borrower.Alternates()) != 2 {
		t.Fatalf("failed reloadAlternatesLocked wiped active alternates: %v", borrower.Alternates())
	}
	_ = os.RemoveAll(rootAltFile)
}

func TestDeferredQuiescentAlternateRetirementAndClosedReload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	alt1Dir := filepath.Join(t.TempDir(), "alt1", "objects")
	alt1, err := openInternalTestObjects(t, ctx, alt1Dir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	alt1Payload := []byte("deferred-retirement-alt1-payload\n")
	alt1Blob, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(alt1Payload))
	if err := alt1.Persist(ctx, alt1Blob); err != nil {
		t.Fatal(err)
	}

	alt2Dir := filepath.Join(t.TempDir(), "alt2", "objects")
	if _, err := openInternalTestObjects(t, ctx, alt2Dir, object.SHA1); err != nil {
		t.Fatal(err)
	}

	borrowerDir := filepath.Join(t.TempDir(), "borrower", "objects")
	borrower, err := openInternalTestObjects(t, ctx, borrowerDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := borrower.EditAlternates(ctx, nil, []AlternateEdit{
		{Op: AlternateAdd, Path: alt1Dir},
	}, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}

	// 1. Holding beginAltOp() across EditAlternates defers closing detached handles until endAltOp().
	borrower.mu.RLock()
	if len(borrower.alternates) != 1 {
		borrower.mu.RUnlock()
		t.Fatalf("expected 1 active alternate, got %d", len(borrower.alternates))
	}
	oldAlt := borrower.alternates[0]
	borrower.mu.RUnlock()

	borrower.beginAltOp()
	if _, err := borrower.EditAlternates(ctx, []string{alt1Dir}, []AlternateEdit{
		{Op: AlternateRemove, Path: alt1Dir},
	}, time.Second, time.Second); err != nil {
		borrower.endAltOp()
		t.Fatal(err)
	}
	if borrower.retiredCount.Load() == 0 {
		borrower.endAltOp()
		t.Fatal("expected retiredCount > 0 while beginAltOp() is held")
	}
	if oldAlt.isClosed() {
		borrower.endAltOp()
		t.Fatal("detached alternate store closed prematurely while altOps > 0")
	}
	borrower.endAltOp()

	borrower.mu.RLock()
	retCG := len(borrower.retiredCGStores)
	retAlt := len(borrower.retiredAlternates)
	borrower.mu.RUnlock()
	if retCG != 0 || retAlt != 0 || borrower.retiredCount.Load() != 0 {
		t.Fatalf("expected endAltOp() to drain retired handles, got cg=%d alt=%d count=%d", retCG, retAlt, borrower.retiredCount.Load())
	}
	if !oldAlt.isClosed() {
		t.Fatal("expected detached alternate store to be closed after endAltOp() drained")
	}

	// 2. Lazy object acquired BEFORE an unrelated EditAlternates reload remains readable afterward.
	if _, err := borrower.EditAlternates(ctx, nil, []AlternateEdit{
		{Op: AlternateAdd, Path: alt1Dir},
	}, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}
	lazyObj, err := borrower.Object(ctx, alt1Blob.ID())
	if err != nil {
		t.Fatalf("Object(alt1Blob): %v", err)
	}
	if _, err := borrower.EditAlternates(ctx, []string{alt1Dir}, []AlternateEdit{
		{Op: AlternateAdd, Path: alt2Dir},
	}, time.Second, time.Second); err != nil {
		t.Fatalf("EditAlternates(add alt2): %v", err)
	}
	sz, err := lazyObj.Size(ctx)
	if err != nil || sz != uint64(len(alt1Payload)) {
		t.Fatalf("lazyObj.Size after EditAlternates = (%d, %v), want (%d, nil)", sz, err, len(alt1Payload))
	}
	got, err := object.ReadAll(ctx, lazyObj)
	if err != nil || !bytes.Equal(got, alt1Payload) {
		t.Fatalf("lazyObj ReadAll after EditAlternates = (%q, %v), want %q", got, err, alt1Payload)
	}

	// 3. reloadAlternates on a closed ObjectStore refuses without leaking newly opened handles.
	if err := borrower.Close(); err != nil {
		t.Fatalf("borrower.Close: %v", err)
	}
	cgAfterClose := borrower.CommitGraphStore()
	if err := borrower.reloadAlternates(ctx); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("reloadAlternates on closed store = %v, want ErrStorageFailure", err)
	}
	borrower.mu.RLock()
	leakedAlts := len(borrower.alternates)
	sameCG := borrower.cgStore == cgAfterClose
	borrower.mu.RUnlock()
	if leakedAlts != 0 || !sameCG {
		t.Fatalf("reloadAlternates on closed store leaked handles: alts=%d sameCG=%v", leakedAlts, sameCG)
	}
}
