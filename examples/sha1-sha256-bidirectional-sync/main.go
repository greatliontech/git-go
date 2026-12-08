// Command sha1-sha256-bidirectional-sync demonstrates lossless bidirectional
// mirroring between SHA-1 and SHA-256 repositories using persistent
// loose-object-idx compatibility tables so round-tripped commits and untouched
// subtrees preserve their exact original object IDs.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	objlooseidx "github.com/greatliontech/git-go/stores/object/looseidx"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

// SyncReport captures verified cross-hash lineage and mapping invariants.
type SyncReport struct {
	SHA1Commit1       object.ID
	SHA1Commit2       object.ID
	SHA256Commit2     object.ID
	SHA256Commit3     object.ID
	SHA1Commit3       object.ID
	SHA1Commit3Parent object.ID
	OriginalSubtreeID object.ID
	SyncedSubtreeID   object.ID
	OriginalBlobID    object.ID
	SyncedBlobID      object.ID
	PersistedPairs    int
	DualViewMatches   bool
}

func commitFiles(
	ctx context.Context,
	store object.Store,
	parent object.Commit,
	files map[string]string,
	message string,
	ts int64,
) (object.Commit, error) {
	var baseTree object.Tree
	if parent != nil {
		pt, err := parent.Tree(ctx)
		if err != nil {
			return nil, err
		}
		baseTree = object.BindReader(pt, store).(object.Tree)
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	edits := make([]object.TreeEdit, 0, len(paths))
	for _, path := range paths {
		blob, err := object.NewBlob(ctx, store.Format(), object.NewStringContent(files[path]))
		if err != nil {
			return nil, err
		}
		edit, err := object.NewTreeEdit(path, object.ModeRegular, blob)
		if err != nil {
			return nil, err
		}
		edits = append(edits, edit)
	}
	tree, err := object.ModifyTree(ctx, store.Format(), baseTree, edits...)
	if err != nil {
		return nil, err
	}
	ident := object.Identity{
		Name:  "Sync Maintainer",
		Email: "sync@bridge.internal",
		When:  object.RecordedTime{Seconds: ts, OffsetMinutes: 0},
	}
	var parents []object.Commit
	if parent != nil {
		parents = []object.Commit{parent}
	}
	commit, err := object.NewCommit(ctx, store.Format(), object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(message + "\n"),
	})
	if err != nil {
		return nil, err
	}
	batch, err := object.CollectPersistBatch(ctx, store.Format(), store, nil, commit)
	if err != nil {
		return nil, err
	}
	objs := make([]object.Object, len(batch))
	for i, pe := range batch {
		objs[i] = pe.Object
	}
	if err := store.Persist(ctx, objs...); err != nil {
		return nil, err
	}
	return object.BindReader(commit, store).(object.Commit), nil
}

func executeBidirectionalSync(ctx context.Context) (SyncReport, error) {
	tmpDir, err := os.MkdirTemp("", "git-go-looseidx-*")
	if err != nil {
		return SyncReport{}, err
	}
	defer os.RemoveAll(tmpDir)

	objectsDir := filepath.Join(tmpDir, "objects")
	if err := os.MkdirAll(objectsDir, 0o755); err != nil {
		return SyncReport{}, err
	}

	// Assemble SHA-1 and SHA-256 stores plus a persistent loose-object-idx mapping table.
	sha1Objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		return SyncReport{}, err
	}
	sha1Refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		return SyncReport{}, err
	}

	sha256Objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return SyncReport{}, err
	}
	sha256Refs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return SyncReport{}, err
	}

	mapTable, err := objlooseidx.Open(
		ctx,
		objectsDir,
		object.SHA256,
		object.SHA1,
		objlooseidx.DefaultOptions(),
	)
	if err != nil {
		return SyncReport{}, err
	}

	mainRef := reference.MustNewName("refs/heads/main")
	tagRef := reference.MustNewName("refs/tags/v1.0.0")
	headRef := reference.MustNewName("HEAD")

	// 1. Author two commits and an annotated tag on the SHA-1 repository.
	c1SHA1, err := commitFiles(ctx, sha1Objs, nil, map[string]string{
		"README.md":          "# Service Bridge v1\n",
		"pkg/api/spec.json":  "{\"version\":1,\"protocol\":\"v2\"}\n",
		"pkg/api/routes.txt": "/healthz\n/v1/sync\n",
	}, "initial sha1 import", 1730000000)
	if err != nil {
		return SyncReport{}, err
	}

	c2SHA1, err := commitFiles(ctx, sha1Objs, c1SHA1, map[string]string{
		"README.md": "# Service Bridge v2\n",
	}, "update readme on sha1", 1730000060)
	if err != nil {
		return SyncReport{}, err
	}

	tagIdent := object.Identity{
		Name:  "Sync Maintainer",
		Email: "sync@bridge.internal",
		When:  object.RecordedTime{Seconds: 1730000090, OffsetMinutes: 0},
	}
	v1Tag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c2SHA1,
		Name:    "v1.0.0",
		Tagger:  opt.Of(tagIdent),
		Message: object.NewStringContent("release v1.0.0\n"),
	})
	if err != nil {
		return SyncReport{}, err
	}
	if err := sha1Objs.Persist(ctx, v1Tag); err != nil {
		return SyncReport{}, err
	}
	if err := reference.Apply(ctx, sha1Refs,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2SHA1.ID())},
		reference.Update{Name: tagRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(v1Tag.ID())},
		reference.Update{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
	); err != nil {
		return SyncReport{}, err
	}

	c2TreeSHA1, err := c2SHA1.Tree(ctx)
	if err != nil {
		return SyncReport{}, err
	}
	c2TreeSHA1 = object.BindReader(c2TreeSHA1, sha1Objs).(object.Tree)
	origSubtreeEntry, err := object.LookupPath(ctx, c2TreeSHA1, "pkg/api")
	if err != nil {
		return SyncReport{}, err
	}
	origBlobEntry, err := object.LookupPath(ctx, c2TreeSHA1, "pkg/api/spec.json")
	if err != nil {
		return SyncReport{}, err
	}

	// 2. Mirror SHA-1 -> SHA-256 via git.Copy using remote.FromStores / ToStores.
	toSHA256Opts := git.DefaultCopyOptions()
	toSHA256Opts.MappingTable = mapTable
	if _, err := git.Copy(
		ctx,
		remote.FromStores(sha1Objs, sha1Refs),
		remote.ToStores(sha256Objs, sha256Refs),
		toSHA256Opts,
	); err != nil {
		return SyncReport{}, err
	}

	sha256MainVal, err := sha256Refs.Lookup(ctx, mainRef)
	if err != nil {
		return SyncReport{}, err
	}
	c2SHA256ID := sha256MainVal.TargetID()

	// 3. Author a new commit on the SHA-256 side, touching README.md while leaving
	// pkg/api/* untouched.
	rawC2SHA256, err := sha256Objs.Object(ctx, c2SHA256ID)
	if err != nil {
		return SyncReport{}, err
	}
	c3SHA256, err := commitFiles(
		ctx,
		sha256Objs,
		object.BindReader(rawC2SHA256, sha256Objs).(object.Commit),
		map[string]string{
			"README.md":     "# Service Bridge v3 (authored in SHA-256)\n",
			"MIGRATION.txt": "sha256 primary active\n",
		},
		"author feature on sha256",
		1730000120,
	)
	if err != nil {
		return SyncReport{}, err
	}
	if err := reference.Apply(ctx, sha256Refs, reference.Update{
		Name: mainRef,
		Old:  reference.ExpectID(c2SHA256ID),
		New:  reference.SetDirect(c3SHA256.ID()),
	}); err != nil {
		return SyncReport{}, err
	}

	// 4. Reopen the persisted loose-object-idx mapping table from disk and sync
	// SHA-256 -> SHA-1 back via git.Copy.
	reopenedTable, err := objlooseidx.Open(
		ctx,
		objectsDir,
		object.SHA256,
		object.SHA1,
		objlooseidx.DefaultOptions(),
	)
	if err != nil {
		return SyncReport{}, err
	}

	toSHA1Opts := git.DefaultCopyOptions()
	toSHA1Opts.MappingTable = reopenedTable
	if _, err := git.Copy(
		ctx,
		remote.FromStores(sha256Objs, sha256Refs),
		remote.ToStores(sha1Objs, sha1Refs),
		toSHA1Opts,
	); err != nil {
		return SyncReport{}, err
	}

	sha1MainAfter, err := sha1Refs.Lookup(ctx, mainRef)
	if err != nil {
		return SyncReport{}, err
	}
	c3SHA1ID := sha1MainAfter.TargetID()
	rawC3SHA1, err := sha1Objs.Object(ctx, c3SHA1ID)
	if err != nil {
		return SyncReport{}, err
	}
	boundC3SHA1 := object.BindReader(rawC3SHA1, sha1Objs).(object.Commit)
	c3Parents, err := boundC3SHA1.Parents(ctx)
	if err != nil {
		return SyncReport{}, err
	}
	if len(c3Parents) != 1 {
		return SyncReport{}, fmt.Errorf("expected 1 parent on synced c3, got %d", len(c3Parents))
	}
	c3TreeSHA1, err := boundC3SHA1.Tree(ctx)
	if err != nil {
		return SyncReport{}, err
	}
	c3TreeSHA1 = object.BindReader(c3TreeSHA1, sha1Objs).(object.Tree)
	syncedSubtreeEntry, err := object.LookupPath(ctx, c3TreeSHA1, "pkg/api")
	if err != nil {
		return SyncReport{}, err
	}
	syncedBlobEntry, err := object.LookupPath(ctx, c3TreeSHA1, "pkg/api/spec.json")
	if err != nil {
		return SyncReport{}, err
	}

	// Verify durable loose-object-idx disk entries and dual-ID TranslatingStore lookup.
	diskPairs, err := objlooseidx.Read(objectsDir, object.SHA256, object.SHA1)
	if err != nil {
		return SyncReport{}, err
	}
	trOpts := translate.DefaultOpenOptions()
	trOpts.Table = reopenedTable
	dualStore, err := translate.OpenTranslatingStore(ctx, sha256Objs, trOpts)
	if err != nil {
		return SyncReport{}, err
	}
	compatObj, err := dualStore.Object(ctx, c3SHA1ID)
	if err != nil {
		return SyncReport{}, err
	}
	compatBytes, err := object.ReadAll(ctx, compatObj)
	if err != nil {
		return SyncReport{}, err
	}
	nativeSHA1Bytes, err := object.ReadAll(ctx, boundC3SHA1)
	if err != nil {
		return SyncReport{}, err
	}

	return SyncReport{
		SHA1Commit1:       c1SHA1.ID(),
		SHA1Commit2:       c2SHA1.ID(),
		SHA256Commit2:     c2SHA256ID,
		SHA256Commit3:     c3SHA256.ID(),
		SHA1Commit3:       c3SHA1ID,
		SHA1Commit3Parent: c3Parents[0].ID(),
		OriginalSubtreeID: origSubtreeEntry.TargetID(),
		SyncedSubtreeID:   syncedSubtreeEntry.TargetID(),
		OriginalBlobID:    origBlobEntry.TargetID(),
		SyncedBlobID:      syncedBlobEntry.TargetID(),
		PersistedPairs:    len(diskPairs),
		DualViewMatches:   string(compatBytes) == string(nativeSHA1Bytes),
	}, nil
}

func run(ctx context.Context, out io.Writer) error {
	rep, err := executeBidirectionalSync(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "1. SHA-1 -> SHA-256 sync: sha1=%s -> sha256=%s\n",
		rep.SHA1Commit2, rep.SHA256Commit2)
	fmt.Fprintf(out, "2. SHA-256 -> SHA-1 sync: sha256=%s -> sha1=%s\n",
		rep.SHA256Commit3, rep.SHA1Commit3)
	fmt.Fprintf(out, "3. Lineage preserved:     parent_matches_c2=%v subtree_preserved=%v blob_preserved=%v\n",
		rep.SHA1Commit3Parent == rep.SHA1Commit2,
		rep.SyncedSubtreeID == rep.OriginalSubtreeID,
		rep.SyncedBlobID == rep.OriginalBlobID,
	)
	fmt.Fprintf(out, "4. Durable loose-object-idx: pairs=%d dual_store_exact=%v\n",
		rep.PersistedPairs, rep.DualViewMatches)
	return nil
}

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
