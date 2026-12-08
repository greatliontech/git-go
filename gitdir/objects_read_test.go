package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestFSStoreLooseObjectsAndHeaderOnlyReads(t *testing.T) {
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			objectsDir := filepath.Join(t.TempDir(), "objects")
			store, err := openTestObjects(t, context.Background(), objectsDir, format)
			if err != nil {
				t.Fatalf("NewStore: %v", err)
			}

			blobPayload := []byte("hello directory loose object\n")
			blob, err := object.NewBlob(ctx, format, object.NewBytesContent(blobPayload))
			if err != nil {
				t.Fatalf("NewBlob: %v", err)
			}

			if err := store.Persist(ctx, blob); err != nil {
				t.Fatalf("Persist single blob: %v", err)
			}

			// Single unmarked object persisted via Persist is written as a loose file (REQ-object-directory-publish-unit).
			loosePath, err := objloose.ObjectPath(objectsDir, blob.ID())
			if err != nil {
				t.Fatalf("LooseObjectPath: %v", err)
			}
			if _, err := os.Stat(loosePath); err != nil {
				t.Fatalf("expected loose file at %s: %v", loosePath, err)
			}

			has, err := store.Has(ctx, blob.ID())
			if err != nil || !has {
				t.Fatalf("Has(%s) = (%v, %v), want (true, nil)", blob.ID(), has, err)
			}

			resolvedID, err := store.ResolvePrefix(ctx, blob.ID().String()[:8])
			if err != nil || resolvedID != blob.ID() {
				t.Fatalf("ResolvePrefix = (%s, %v), want (%s, nil)", resolvedID, err, blob.ID())
			}
			upperResolvedID, err := store.ResolvePrefix(ctx, strings.ToUpper(blob.ID().String()[:8]))
			if err != nil || upperResolvedID != blob.ID() {
				t.Fatalf("ResolvePrefix(uppercase) = (%s, %v), want (%s, nil)", upperResolvedID, err, blob.ID())
			}
			var firstListed object.ID
			var ok bool
			err = store.Each(ctx, func(id object.ID) error {
				if strings.HasPrefix(id.String(), blob.ID().String()[:4]) {
					firstListed = id
					ok = true
				}
				return nil
			})
			if err != nil || !ok || firstListed != blob.ID() {
				t.Fatalf("Each prefix match = (%s, %v, %v), want (%s, true, nil)", firstListed, ok, err, blob.ID())
			}

			gotObj, err := store.Object(ctx, blob.ID())
			if err != nil {
				t.Fatalf("Object: %v", err)
			}
			if gotObj.Kind() != object.KindBlob {
				t.Fatalf("Kind = %v, want blob", gotObj.Kind())
			}
			sz, err := gotObj.Size(ctx)
			if err != nil || sz != uint64(len(blobPayload)) {
				t.Fatalf("Size = (%d, %v), want (%d, nil)", sz, err, len(blobPayload))
			}
			gotBytes, err := object.ReadAll(ctx, gotObj)
			if err != nil || !bytes.Equal(gotBytes, blobPayload) {
				t.Fatalf("ReadAll = (%q, %v), want (%q, nil)", gotBytes, err, blobPayload)
			}

			// ReadStoredEntry on a loose object returns (StoredEntry{}, false, nil) (REQ-object-directory-entry-v1).
			se, avail, err := store.ReadStoredEntry(ctx, blob.ID())
			if err != nil || avail || se.Stream != nil {
				t.Fatalf("ReadStoredEntry on loose = (%+v, %v, %v), want unavailable", se, avail, err)
			}

			// Trailing bytes after the zlib stream must fail content reading as ErrCorrupt (REQ-object-directory-loose-bytes).
			origLooseBytes, err := os.ReadFile(loosePath)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if err := os.Chmod(loosePath, 0o644); err != nil {
				t.Fatalf("Chmod: %v", err)
			}
			if err := os.WriteFile(loosePath, append(slices.Clone(origLooseBytes), 0xfa), 0o444); err != nil {
				t.Fatalf("WriteFile trailing byte: %v", err)
			}
			// Header-only read still succeeds without inflating the full stream (REQ-object-directory-loose-read).
			if _, _, err := objloose.ReadHeader(loosePath, blob.ID()); err != nil {
				t.Fatalf("ReadLooseHeader with trailing byte: %v", err)
			}
			objWithTrailing, err := store.Object(ctx, blob.ID())
			if err != nil {
				t.Fatalf("Object header-only with trailing byte: %v", err)
			}
			if _, err := object.ReadAll(ctx, objWithTrailing); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("ReadAll with trailing byte = %v, want ErrCorrupt", err)
			}

			// Restore valid loose file.
			_ = os.Chmod(loosePath, 0o644)
			if err := os.WriteFile(loosePath, origLooseBytes, 0o444); err != nil {
				t.Fatalf("restore loose: %v", err)
			}

			// Preset dictionary (FDICT bit 5 set in FLG byte: 0x78, 0xbb) must fail as ErrCorrupt (REQ-object-directory-loose-bytes).
			dictBytes := []byte{0x78, 0xbb, 0x00, 0x00, 0x00, 0x01}
			_ = os.Chmod(loosePath, 0o644)
			if err := os.WriteFile(loosePath, dictBytes, 0o444); err != nil {
				t.Fatalf("WriteFile dict: %v", err)
			}
			if _, err := store.Object(ctx, blob.ID()); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("Object with FDICT = %v, want ErrCorrupt", err)
			}

			// Non-canonical decimal size ("05") must fail as ErrCorrupt (REQ-object-directory-loose-bytes).
			nonCanonBytes, err := zlibstream.Deflate([]byte("blob 05\x00hello"), zlibstream.DefaultCompression)
			if err != nil {
				t.Fatalf("Deflate nonCanon: %v", err)
			}
			_ = os.Chmod(loosePath, 0o644)
			_ = os.WriteFile(loosePath, nonCanonBytes, 0o444)
			if _, err := store.Object(ctx, blob.ID()); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("Object with non-canonical size = %v, want ErrCorrupt", err)
			}

			// Unknown declared type ("bogus 5\x00hello") must fail with CorruptError preserving DeclaredType.
			badTypeBytes, err := zlibstream.Deflate([]byte("bogus 5\x00hello"), zlibstream.DefaultCompression)
			if err != nil {
				t.Fatalf("Deflate badType: %v", err)
			}
			_ = os.Chmod(loosePath, 0o644)
			_ = os.WriteFile(loosePath, badTypeBytes, 0o444)
			_, btErr := store.Object(ctx, blob.ID())
			if !errors.Is(btErr, object.ErrCorrupt) {
				t.Fatalf("Object with unknown type = %v, want ErrCorrupt", btErr)
			}
			var ce *object.CorruptError
			if !errors.As(btErr, &ce) || string(ce.DeclaredType) != "bogus" {
				t.Fatalf("CorruptError.DeclaredType = %q, want %q", ce.DeclaredType, "bogus")
			}
		})
	}
}

func TestFSStoreResolvePrefixMinPrefixHexLen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	storeDefault, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = storeDefault.Close() }()

	looseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("min-prefix-loose-object\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := storeDefault.Persist(ctx, looseBlob); err != nil {
		t.Fatalf("Persist loose: %v", err)
	}
	_, packedObjs := publishBlobPack(t, ctx, storeDefault, []string{"min-prefix-packed-object\n"}, objpack.PackPublishOptions{})
	packedBlob := packedObjs[0]
	if _, err := storeDefault.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatalf("WriteMIDX: %v", err)
	}

	// Pick whichever object has a distinct 1-character prefix, or test from the first unambiguous prefix length (<= 3).
	checkUnambiguousShort := func(target object.ID) {
		hex := target.String()
		other := packedBlob.ID().String()
		if target == packedBlob.ID() {
			other = looseBlob.ID().String()
		}
		for n := 1; n <= 3; n++ {
			if hex[:n] == other[:n] {
				continue
			}
			got, rErr := storeDefault.ResolvePrefix(ctx, hex[:n])
			if rErr != nil || got != target {
				t.Fatalf("default MinPrefixHexLen=0 ResolvePrefix(%q) = (%s, %v), want (%s, nil)", hex[:n], got, rErr, target)
			}
			u, uErr := storeDefault.Union()
			if uErr != nil {
				t.Fatalf("Union: %v", uErr)
			}
			gotU, uResErr := u.ResolvePrefix(ctx, hex[:n])
			if uResErr != nil || gotU != target {
				t.Fatalf("default Union.ResolvePrefix(%q) = (%s, %v), want (%s, nil)", hex[:n], gotU, uResErr, target)
			}
		}
	}
	checkUnambiguousShort(looseBlob.ID())
	checkUnambiguousShort(packedBlob.ID())

	// Reopen with MinPrefixHexLen: 4 and verify 1..3-char prefixes are rejected with ErrInvalidPrefix across Store, bricks, and Union.
	storeMin4, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:       repoDir,
		MinPrefixHexLen: 4,
	})
	if err != nil {
		t.Fatalf("Open(MinPrefixHexLen=4): %v", err)
	}
	defer func() { _ = storeMin4.Close() }()

	uMin4, err := storeMin4.Union()
	if err != nil {
		t.Fatalf("storeMin4.Union: %v", err)
	}
	for n := 1; n <= 3; n++ {
		short := looseBlob.ID().String()[:n]
		for name, resolver := range map[string]object.PrefixResolver{
			"store": storeMin4,
			"loose": storeMin4.LooseStore(),
			"pack":  storeMin4.PackStore(),
			"midx":  storeMin4.MIDXStore(),
			"union": uMin4,
		} {
			if _, rErr := resolver.ResolvePrefix(ctx, short); !errors.Is(rErr, object.ErrInvalidPrefix) {
				t.Fatalf("%s.ResolvePrefix(%q) with MinPrefixHexLen=4 = %v, want ErrInvalidPrefix", name, short, rErr)
			}
		}
	}
	for _, target := range []object.ID{looseBlob.ID(), packedBlob.ID()} {
		if target == looseBlob.ID() && looseBlob.ID().String()[:4] == packedBlob.ID().String()[:4] {
			continue
		}
		got, rErr := storeMin4.ResolvePrefix(ctx, target.String()[:4])
		if rErr != nil || got != target {
			t.Fatalf("storeMin4.ResolvePrefix(%q) = (%s, %v), want (%s, nil)", target.String()[:4], got, rErr, target)
		}
	}
}

type staticShallowBoundarySource []object.ID

func (s staticShallowBoundarySource) ShallowBoundary(context.Context) ([]object.ID, error) {
	return slices.Clone(s), nil
}

func TestDecoratorStackingReplaceShallowAndPromisor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:          repoDir,
		PromisorConfigured: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	bUnrep, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("unreplaced-packed-blob\n"))
	bOrig, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("orig-blob\n"))
	bRep, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("replacement-longer-blob-payload\n"))
	e1, _ := object.NewEntry("f.txt", object.ModeRegular, bUnrep)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	sig := object.Identity{Name: "S", Email: "s@example.com", When: object.RecordedTime{Seconds: 1700000000}}

	cAncient, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Author: sig, Committer: sig, Message: object.NewStringContent("ancient\n"),
	})
	cParent, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Parents: []object.Commit{cAncient}, Author: sig, Committer: sig, Message: object.NewStringContent("parent\n"),
	})
	cAltParent, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Author: sig, Committer: sig, Message: object.NewStringContent("alt-parent\n"),
	})
	cOrig, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Parents: []object.Commit{cAncient}, Author: sig, Committer: sig, Message: object.NewStringContent("orig\n"),
	})
	cRep, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Parents: []object.Commit{cParent}, Author: sig, Committer: sig, Message: object.NewStringContent("rep\n"),
	})

	// Persist as a multi-object batch so all objects land in a packfile (exercising ReadStoredEntry too).
	if err := store.Persist(ctx, bUnrep, bOrig, bRep, tr, cAncient, cParent, cAltParent, cOrig, cRep); err != nil {
		t.Fatalf("Persist batch: %v", err)
	}
	u, err := store.Union()
	if err != nil {
		t.Fatal(err)
	}

	mp, err := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: cOrig.ID(), TargetID: cRep.ID()},
		replace.Entry{OriginalID: bOrig.ID(), TargetID: bRep.ID()},
	)
	if err != nil {
		t.Fatal(err)
	}
	shallowSrc := staticShallowBoundarySource{cOrig.ID()}

	// Both stacking orders with WithBoundaries:
	// 1) promisor(shallow(replace(u)))
	// 2) replace(promisor(shallow(u)))
	for _, tc := range []struct {
		name  string
		stack object.Reader
	}{
		{
			name:  "promisor->shallow->replace",
			stack: promisor.NewClassifierReader(shallow.WithBoundaries(replace.MustNewReader(u, mp), shallowSrc)),
		},
		{
			name:  "replace->promisor->shallow",
			stack: replace.MustNewReader(promisor.NewClassifierReader(shallow.WithBoundaries(u, shallowSrc)), mp),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj, err := tc.stack.Object(ctx, cOrig.ID())
			if err != nil {
				t.Fatalf("Object(cOrig): %v", err)
			}
			if reqID, selID, rep := replace.Provenance(obj); !rep || reqID != cOrig.ID() || selID != cRep.ID() {
				t.Fatalf("ReplacementProvenance = (%s, %s, %v), want (%s, %s, true)", reqID, selID, rep, cOrig.ID(), cRep.ID())
			}
			parents, err := obj.(object.Commit).Parents(ctx)
			if err != nil || len(parents) != 0 {
				t.Fatalf("Parents(shallow cOrig) = (%v, %v), want empty", parents, err)
			}
			seUnrep, availUnrep, err := corepack.ReadStoredEntry(ctx, tc.stack, bUnrep.ID())
			if err != nil || !availUnrep {
				t.Fatalf("ReadStoredEntry(bUnrep) = (avail=%v, err=%v), want (true, nil)", availUnrep, err)
			}
			_ = seUnrep.Close()
			seOrig, availOrig, err := corepack.ReadStoredEntry(ctx, tc.stack, bOrig.ID())
			if err != nil || availOrig || seOrig.Stream != nil {
				t.Fatalf("ReadStoredEntry(bOrig replaced) = (avail=%v, err=%v), want (false, nil)", availOrig, err)
			}
		})
	}

	// Both stacking orders with WithParentOverrides:
	overrides := map[object.ID][]object.ID{cOrig.ID(): {cAltParent.ID()}}
	for _, tc := range []struct {
		name  string
		stack object.Reader
	}{
		{
			name:  "promisor->overrides->replace",
			stack: promisor.NewClassifierReader(shallow.WithParentOverrides(replace.MustNewReader(u, mp), overrides)),
		},
		{
			name:  "replace->promisor->overrides",
			stack: replace.MustNewReader(promisor.NewClassifierReader(shallow.WithParentOverrides(u, overrides)), mp),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj, err := tc.stack.Object(ctx, cOrig.ID())
			if err != nil {
				t.Fatalf("Object(cOrig): %v", err)
			}
			if reqID, selID, rep := replace.Provenance(obj); !rep || reqID != cOrig.ID() || selID != cRep.ID() {
				t.Fatalf("ReplacementProvenance = (%s, %s, %v), want (%s, %s, true)", reqID, selID, rep, cOrig.ID(), cRep.ID())
			}
			parents, err := obj.(object.Commit).Parents(ctx)
			if err != nil || len(parents) != 1 || parents[0].ID() != cAltParent.ID() {
				t.Fatalf("Parents(overridden cOrig) = (%v, %v), want [%s]", parents, err, cAltParent.ID())
			}
		})
	}

	// Passive ShallowSource (store with <repoDir>/shallow containing cOrig, WITHOUT WithSource)
	// MUST NOT truncate replaced cOrig's parents, whereas explicit WithSource DOES truncate!
	if err := os.WriteFile(filepath.Join(repoDir, "shallow"), []byte(cOrig.ID().String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	passiveReplace := replace.MustNewReader(store, mp)
	passiveObj, err := passiveReplace.Object(ctx, cOrig.ID())
	if err != nil {
		t.Fatal(err)
	}
	if passiveParents, err := passiveObj.(object.Commit).Parents(ctx); err != nil || len(passiveParents) != 1 || passiveParents[0].ID() != cParent.ID() {
		t.Fatalf("passive ShallowSource falsely truncated replaced cOrig Parents = (%v, %v), want [%s]", passiveParents, err, cParent.ID())
	}
	activeReplace := replace.MustNewReader(shallow.WithSource(store, store), mp)
	activeObj, err := activeReplace.Object(ctx, cOrig.ID())
	if err != nil {
		t.Fatal(err)
	}
	if activeParents, err := activeObj.(object.Commit).Parents(ctx); err != nil || len(activeParents) != 0 {
		t.Fatalf("explicit WithSource replaced cOrig Parents = (%v, %v), want empty", activeParents, err)
	}

	// Shallow boundary or parent override keyed by cRep (NOT cOrig) MUST NOT leak onto replaced cOrig in either stacking order!
	for _, tc := range []struct {
		name  string
		stack object.Reader
	}{
		{
			name:  "cRep-shallow:shallow->replace",
			stack: shallow.WithBoundaries(replace.MustNewReader(u, mp), []object.ID{cRep.ID()}),
		},
		{
			name:  "cRep-shallow:replace->shallow",
			stack: replace.MustNewReader(shallow.WithBoundaries(u, []object.ID{cRep.ID()}), mp),
		},
		{
			name:  "cRep-override:overrides->replace",
			stack: shallow.WithParentOverrides(replace.MustNewReader(u, mp), map[object.ID][]object.ID{cRep.ID(): {cAltParent.ID()}}),
		},
		{
			name:  "cRep-override:replace->overrides",
			stack: replace.MustNewReader(shallow.WithParentOverrides(u, map[object.ID][]object.ID{cRep.ID(): {cAltParent.ID()}}), mp),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origObj, err := tc.stack.Object(ctx, cOrig.ID())
			if err != nil {
				t.Fatal(err)
			}
			origParents, err := origObj.(object.Commit).Parents(ctx)
			if err != nil || len(origParents) != 1 || origParents[0].ID() != cParent.ID() {
				t.Fatalf("cRep override leaked onto cOrig: Parents(cOrig) = (%v, %v), want [%s]", origParents, err, cParent.ID())
			}
			// Meanwhile direct lookup of unreplaced cRep DOES honor cRep's shallow/override!
			repObj, err := tc.stack.Object(ctx, cRep.ID())
			if err != nil {
				t.Fatal(err)
			}
			repParents, err := repObj.(object.Commit).Parents(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(tc.name, "cRep-shallow") && len(repParents) != 0 {
				t.Fatalf("Parents(cRep) = %v, want empty", repParents)
			}
			if strings.HasPrefix(tc.name, "cRep-override") && (len(repParents) != 1 || repParents[0].ID() != cAltParent.ID()) {
				t.Fatalf("Parents(cRep) = %v, want [%s]", repParents, cAltParent.ID())
			}
		})
	}
}

func TestObjectStoreStoredSizeLoosePackMIDXAndMem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. In-memory store reports 0 stored on-disk bytes for present objects.
	memStore, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	bMem, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("in-memory-blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := memStore.Persist(ctx, bMem); err != nil {
		t.Fatal(err)
	}
	szMem, err := object.StoredSize(ctx, memStore, bMem.ID())
	if err != nil || szMem != 0 {
		t.Fatalf("mem StoredSize = (%d, %v), want (0, nil)", szMem, err)
	}

	// 2. On-disk ObjectStore reports exact loose file size, packed entry byte span, and MIDX entry byte span.
	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	store, err := openTestObjects(t, context.Background(), objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	bLoose, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose-disk-usage-payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, bLoose); err != nil {
		t.Fatal(err)
	}
	hexID := bLoose.ID().String()
	stInfo, err := os.Stat(filepath.Join(objectsDir, hexID[:2], hexID[2:]))
	if err != nil {
		t.Fatal(err)
	}
	szLoose, err := object.StoredSize(ctx, store, bLoose.ID())
	if err != nil || szLoose != uint64(stInfo.Size()) {
		t.Fatalf("loose StoredSize = (%d, %v), want (%d, nil)", szLoose, err, stInfo.Size())
	}

	pf, packedObjs := publishBlobPack(t, ctx, store, []string{
		"packed-disk-usage-one\n",
		"packed-disk-usage-two-slightly-longer-content\n",
	}, objpack.PackPublishOptions{})

	szPack0, err := store.PackStore().StoredSize(ctx, packedObjs[0].ID())
	if err != nil || szPack0 == 0 {
		t.Fatalf("pack StoredSize(0) = (%d, %v), want > 0", szPack0, err)
	}
	szPack1, err := store.PackStore().StoredSize(ctx, packedObjs[1].ID())
	if err != nil || szPack1 == 0 {
		t.Fatalf("pack StoredSize(1) = (%d, %v), want > 0", szPack1, err)
	}
	// Exact pack byte conservation: header (12 bytes) + entry spans + pack checksum trailer == total pack size.
	wantEntrySum := pf.PackSize() - 12 - uint64(object.SHA1.RawSize())
	if szPack0+szPack1 != wantEntrySum {
		t.Fatalf("pack StoredSize sum = %d + %d = %d, want %d", szPack0, szPack1, szPack0+szPack1, wantEntrySum)
	}
	szStore0, err := object.StoredSize(ctx, store, packedObjs[0].ID())
	if err != nil || szStore0 != szPack0 {
		t.Fatalf("store StoredSize(0) = (%d, %v), want (%d, nil)", szStore0, err, szPack0)
	}

	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatalf("WriteMIDX: %v", err)
	}
	szMIDX0, err := store.MIDXStore().StoredSize(ctx, packedObjs[0].ID())
	if err != nil || szMIDX0 != szPack0 {
		t.Fatalf("MIDX StoredSize(0) = (%d, %v), want (%d, nil)", szMIDX0, err, szPack0)
	}
	szMIDX1, err := store.MIDXStore().StoredSize(ctx, packedObjs[1].ID())
	if err != nil || szMIDX1 != szPack1 {
		t.Fatalf("MIDX StoredSize(1) = (%d, %v), want (%d, nil)", szMIDX1, err, szPack1)
	}
	u, err := store.Union()
	if err != nil {
		t.Fatal(err)
	}
	szUnion0, err := object.StoredSize(ctx, u, packedObjs[0].ID())
	if err != nil || szUnion0 != szPack0 {
		t.Fatalf("Union StoredSize(0) = (%d, %v), want (%d, nil)", szUnion0, err, szPack0)
	}

	// 3. Absent promised object in a promisor pack classifies StoredSize miss as *promisor.PromisedError.
	absentPromised, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-absent-disk-usage-blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	promEntry, err := object.NewEntry("promised.txt", object.ModeRegular, absentPromised)
	if err != nil {
		t.Fatal(err)
	}
	promTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{promEntry})
	if err != nil {
		t.Fatal(err)
	}
	promSrc := newTestMemStore(object.SHA1)
	promTreeRaw, err := object.ReadAll(ctx, promTree)
	if err != nil {
		t.Fatal(err)
	}
	promTreeLazy, err := object.NewLazyObject(promTree.ID(), object.KindTree, object.NewBytesContent(promTreeRaw), nil)
	if err != nil {
		t.Fatal(err)
	}
	promSrc.objs[promTree.ID()] = promTreeLazy
	promPackRes, err := corepack.Write(ctx, promSrc, []object.ID{promTree.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishPackBytes(ctx, promPackRes.PackBytes, objpack.PackPublishOptions{Promisor: true}); err != nil {
		t.Fatal(err)
	}
	_, promSzErr := object.StoredSize(ctx, store, absentPromised.ID())
	var promErr *promisor.PromisedError
	if !errors.Is(promSzErr, promisor.ErrPromised) || !errors.As(promSzErr, &promErr) || promErr.SourceID != promTree.ID() {
		t.Fatalf("StoredSize(absentPromised) = %v, want *promisor.PromisedError from %s", promSzErr, promTree.ID())
	}
}

func TestObjectStoreWaitFreePointReadsClosedGuardsAndInvalidateCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilStore *gitdir.ObjectStore
	nilStore.InvalidateCache()

	repoDir := t.TempDir()
	objectsDir := filepath.Join(repoDir, "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := gitdir.OpenObjects(ctx, objectsDir, object.SHA1, gitdir.ObjectOptions{
		SharedDir:        repoDir,
		ReadReverseIndex: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, packedObjs := publishBlobPack(t, ctx, store, []string{"wait-free-point-read-1\n", "wait-free-point-read-2\n"}, objpack.PackPublishOptions{})
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	midxBefore, _ := store.MIDXStore().ActiveMIDX()
	if midxBefore == nil {
		t.Fatal("expected active single-file MIDX")
	}

	// Publishing an additional pack must NOT evict midxStore's cached DecodedMIDX
	// when multi-pack-index on disk was untouched.
	_, extraObjs := publishBlobPack(t, ctx, store, []string{"extra-pack-1\n", "extra-pack-2\n"}, objpack.PackPublishOptions{})
	midxAfterPackWrite, _ := store.MIDXStore().ActiveMIDX()
	if midxAfterPackWrite != midxBefore {
		t.Fatal("notePackWritten unnecessarily invalidated unchanged midxStore snapshot")
	}

	// Point reads on open pack/MIDX handles do not re-scan pack/: removing read
	// permission on objects/pack (on non-root POSIX) would fail os.ReadDir if
	// resolveStoreTiers called Rescan, yet cached point reads still succeed.
	packDir := filepath.Join(objectsDir, "pack")
	if os.PathSeparator == '/' && os.Geteuid() > 0 {
		if err := os.Chmod(packDir, 0o111); err != nil {
			t.Fatal(err)
		}
		if _, rErr := os.ReadDir(packDir); rErr != nil {
			if ok, err := store.Has(ctx, packedObjs[0].ID()); err != nil || !ok {
				_ = os.Chmod(packDir, 0o755)
				t.Fatalf("wait-free Has with unreadable packDir = (%v, %v), want (true, nil)", ok, err)
			}
			if ok, err := store.HasLocal(ctx, extraObjs[0].ID()); err != nil || !ok {
				_ = os.Chmod(packDir, 0o755)
				t.Fatalf("wait-free HasLocal with unreadable packDir = (%v, %v), want (true, nil)", ok, err)
			}
			obj, err := store.Object(ctx, packedObjs[0].ID())
			if err != nil {
				_ = os.Chmod(packDir, 0o755)
				t.Fatalf("wait-free Object with unreadable packDir: %v", err)
			}
			if raw, err := object.ReadAll(ctx, obj); err != nil || string(raw) != "wait-free-point-read-1\n" {
				_ = os.Chmod(packDir, 0o755)
				t.Fatalf("wait-free ReadAll = (%q, %v)", raw, err)
			}
		}
		_ = os.Chmod(packDir, 0o755)
	}

	store.InvalidateCache()

	// Closing ObjectStore blocks all read/scan/age entrypoints without resurrecting pack handles.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	id := packedObjs[0].ID()
	if _, err := store.Has(ctx, id); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Has after Close = %v, want ErrStorageFailure", err)
	}
	if _, err := store.HasLocal(ctx, id); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("HasLocal after Close = %v, want ErrStorageFailure", err)
	}
	if _, _, err := store.ReadStoredEntry(ctx, id); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("ReadStoredEntry after Close = %v, want ErrStorageFailure", err)
	}
	if _, err := store.ResolvePrefix(ctx, id.String()[:8]); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("ResolvePrefix after Close = %v, want ErrStorageFailure", err)
	}
	if err := store.Each(ctx, func(object.ID) error { return nil }); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Each after Close = %v, want ErrStorageFailure", err)
	}
	if err := store.LocalEach(ctx, func(object.ID) error { return nil }); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("LocalEach after Close = %v, want ErrStorageFailure", err)
	}
	if _, err := store.Age(ctx, id); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Age after Close = %v, want ErrStorageFailure", err)
	}
}

func TestObjectSingleHeaderValidationAcrossLoosePackAndMIDX(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objectsDir := filepath.Join(t.TempDir(), "objects")
	store, err := openTestObjects(t, ctx, objectsDir, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	looseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("single-header-loose\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, looseBlob); err != nil {
		t.Fatal(err)
	}
	gotObj, err := store.Object(ctx, looseBlob.ID())
	if err != nil {
		t.Fatalf("store.Object(loose): %v", err)
	}
	if gotObj.Kind() != object.KindBlob {
		t.Fatalf("gotObj.Kind() = %v, want KindBlob", gotObj.Kind())
	}
	sz, err := gotObj.Size(ctx)
	if err != nil || sz != uint64(len("single-header-loose\n")) {
		t.Fatalf("gotObj.Size(ctx) = (%d, %v), want (%d, nil)", sz, err, len("single-header-loose\n"))
	}

	hexID := looseBlob.ID().String()
	loosePath := filepath.Join(objectsDir, hexID[:2], hexID[2:])
	if err := os.Remove(loosePath); err != nil {
		t.Fatal(err)
	}
	if _, err := gotObj.Size(ctx); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("gotObj.Size(ctx) after unlinking loose file = %v, want object.ErrNotFound", err)
	}

	// Corrupt loose file fails immediately on store.Object and store.LocalObjectSource().Object.
	if err := os.WriteFile(loosePath, []byte("not-zlib-header"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Object(ctx, looseBlob.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("store.Object(corrupt loose) = %v, want object.ErrCorrupt", err)
	}
	if _, err := store.LocalObjectSource().Object(ctx, looseBlob.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("store.LocalObjectSource().Object(corrupt loose) = %v, want object.ErrCorrupt", err)
	}
	if err := os.Remove(loosePath); err != nil {
		t.Fatal(err)
	}

	// Corrupt pack entry header fails immediately on store.Object across both pack and MIDX tiers.
	pf, packedObjs := publishBlobPack(t, ctx, store, []string{"packed-header-check\n"}, objpack.PackPublishOptions{})
	if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{}); err != nil {
		t.Fatalf("WriteMIDX: %v", err)
	}
	packPath := filepath.Join(objectsDir, "pack", pf.Name()+".pack")
	rawPack, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt the first entry header byte right after the 12-byte PACK header (type 5 is invalid).
	rawPack[12] = (5 << 4) | 0x01
	if err := os.Chmod(packPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(packPath, rawPack, 0o444); err != nil {
		t.Fatal(err)
	}
	store.InvalidateCache()
	if _, err := store.Object(ctx, packedObjs[0].ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("store.Object(corrupt MIDX/pack entry header) = %v, want object.ErrCorrupt", err)
	}
	if _, err := store.LocalObjectSource().Object(ctx, packedObjs[0].ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("store.LocalObjectSource().Object(corrupt MIDX/pack entry header) = %v, want object.ErrCorrupt", err)
	}
}
