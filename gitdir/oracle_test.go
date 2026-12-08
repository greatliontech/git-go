//go:build gitgo_oracle

package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func writeOracleFile(t *testing.T, repo, rel string, content []byte, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
}

func TestFSStoreGitOracleInteroperation(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			repoDir := t.TempDir()
			oracle.Run(ctx, repoDir, "init", "--bare", "--object-format="+format.String(), repoDir)

			objectsDir := filepath.Join(repoDir, "objects")
			store, err := gitdir.OpenObjects(ctx, objectsDir, format, gitdir.ObjectOptions{SharedDir: repoDir})
			if err != nil {
				t.Fatalf("gitdir.OpenObjects: %v", err)
			}
			defer func() { _ = store.Close() }()

			// 1. Write loose and packed objects via gitdir.ObjectStore and verify pinned Git oracle fsck and cat-file (REQ-object-directory-git-read).
			looseBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("loose-bytes\n"))
			if err := store.Persist(ctx, looseBlob); err != nil {
				t.Fatalf("Persist looseBlob: %v", err)
			}

			pBlob1, _ := object.NewBlob(ctx, format, object.NewStringContent("packed-bytes\n"))
			pe1, _ := object.NewEntry("file.txt", object.ModeRegular, pBlob1)
			pTree, _ := object.NewTree(ctx, format, []object.Entry{pe1})
			if err := store.Persist(ctx, pTree, pBlob1); err != nil {
				t.Fatalf("Persist packed tree+blob: %v", err)
			}

			if _, err := store.UpdateInfoPacks(ctx, false); err != nil {
				t.Fatalf("UpdateInfoPacks: %v", err)
			}

			oracle.Run(ctx, repoDir, "fsck", "--full")
			if out := oracle.Run(ctx, repoDir, "cat-file", "-p", looseBlob.ID().String()); string(out) != "loose-bytes\n" {
				t.Fatalf("git cat-file looseBlob = %q, want %q", string(out), "loose-bytes\n")
			}

			// 2. Write an object using the pinned Git oracle and verify gitdir.ObjectStore reads it (REQ-object-directory-git-write).
			gitIDRaw := oracle.RunStdin(ctx, repoDir, []byte("written-by-git\n"), "hash-object", "-w", "--stdin")
			gitID, err := object.ParseID(format, strings.TrimSpace(string(gitIDRaw)))
			if err != nil {
				t.Fatalf("ParseID gitID: %v", err)
			}

			gotGitObj, err := store.Object(ctx, gitID)
			if err != nil {
				t.Fatalf("store.Object(gitID): %v", err)
			}
			gotGitBytes, err := object.ReadAll(ctx, gotGitObj)
			if err != nil || string(gotGitBytes) != "written-by-git\n" {
				t.Fatalf("ReadAll(gitID) = (%q, %v)", gotGitBytes, err)
			}
		})
	}
}

func TestTranslatedStoreLooseObjectIdxGitOracle(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name       string
		storageFmt object.Format
		compatFmt  object.Format
	}{
		{name: "sha1_storage_sha256_compat", storageFmt: object.SHA1, compatFmt: object.SHA256},
		{name: "sha256_storage_sha1_compat", storageFmt: object.SHA256, compatFmt: object.SHA1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			gitRepo := t.TempDir()

			oracle.Run(ctx, gitRepo, "init", "--object-format="+tc.storageFmt.String())
			oracle.Run(ctx, gitRepo, "config", "core.repositoryformatversion", "1")
			oracle.Run(ctx, gitRepo, "config", "extensions.objectFormat", tc.storageFmt.String())
			oracle.Run(ctx, gitRepo, "config", "extensions.compatObjectFormat", tc.compatFmt.String())

			gitTS, baseStore, err := gitdir.OpenTranslated(ctx, filepath.Join(gitRepo, ".git", "objects"), tc.storageFmt, gitdir.TranslatedOpenOptions{
				Store: gitdir.ObjectOptions{SharedDir: filepath.Join(gitRepo, ".git")},
			})
			if err != nil {
				t.Fatalf("OpenTranslated gitRepo: %v", err)
			}
			defer func() { _ = baseStore.Close() }()

			interopBlob, _ := object.NewBlob(ctx, tc.storageFmt, object.NewStringContent("written by git-go, read by pinned git oracle\n"))
			if err := gitTS.Persist(ctx, interopBlob); err != nil {
				t.Fatalf("gitTS.Persist: %v", err)
			}
			wantCompat, err := gitTS.MapID(ctx, interopBlob.ID(), tc.compatFmt)
			if err != nil {
				t.Fatalf("MapID: %v", err)
			}

			gotCompat := oracle.RunTrimmed(ctx, gitRepo, "rev-parse", "--output-object-format="+tc.compatFmt.String(), interopBlob.ID().String())
			if gotCompat != wantCompat.String() {
				t.Fatalf("git rev-parse --output-object-format=%s got %q, want %q", tc.compatFmt, gotCompat, wantCompat)
			}
		})
	}
}

func TestFSStoreShallowGitOracleInterop(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			repoDir := t.TempDir()
			oracle.Run(ctx, repoDir, "init", "--bare", "--object-format="+format.String(), repoDir)

			objectsDir := filepath.Join(repoDir, "objects")
			store, err := gitdir.OpenObjects(ctx, objectsDir, format, gitdir.ObjectOptions{SharedDir: repoDir})
			if err != nil {
				t.Fatalf("gitdir.OpenObjects: %v", err)
			}
			defer func() { _ = store.Close() }()

			blob, _ := object.NewBlob(ctx, format, object.NewStringContent("hello shallow\n"))
			entry, _ := object.NewEntry("hello.txt", object.ModeRegular, blob)
			tree, _ := object.NewTree(ctx, format, []object.Entry{entry})
			c1, _ := object.NewCommit(ctx, format, object.CommitSpec{
				Tree: tree, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("c1\n"),
			})
			c2, _ := object.NewCommit(ctx, format, object.CommitSpec{
				Tree: tree, Parents: []object.Commit{c1}, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("c2\n"),
			})
			c3, _ := object.NewCommit(ctx, format, object.CommitSpec{
				Tree: tree, Parents: []object.Commit{c2}, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("c3\n"),
			})
			c2Raw, _ := object.ReadAll(ctx, c2)
			c2Standalone, _ := object.NewLazyObject(c2.ID(), object.KindCommit, object.NewBytesContent(c2Raw), nil)
			c3Raw, _ := object.ReadAll(ctx, c3)
			c3Standalone, _ := object.NewLazyObject(c3.ID(), object.KindCommit, object.NewBytesContent(c3Raw), nil)

			if _, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
				Expected:    nil,
				Replacement: []object.ID{c3.ID()},
				Objects:     []object.Object{blob, tree, c3Standalone},
			}); err != nil {
				t.Fatalf("ChangeShallow initial {c3}: %v", err)
			}

			headRef := filepath.Join(repoDir, "refs", "heads", "main")
			if err := os.MkdirAll(filepath.Dir(headRef), 0o777); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(headRef, []byte(c3.ID().String()+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repoDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			oracle.Run(ctx, repoDir, "fsck", "--full")
			if got := oracle.RunTrimmed(ctx, repoDir, "rev-list", "HEAD"); got != c3.ID().String() {
				t.Fatalf("git rev-list HEAD on shallow repo = %q, want %s", got, c3.ID())
			}

			if _, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
				Expected:    []object.ID{c3.ID()},
				Replacement: []object.ID{c2.ID()},
				Objects:     []object.Object{c2Standalone},
			}); err != nil {
				t.Fatalf("deepen ChangeShallow {c3}->{c2}: %v", err)
			}
			oracle.Run(ctx, repoDir, "fsck", "--full")

			if _, err := store.ChangeShallow(ctx, shallow.ChangeOptions{
				Expected:    []object.ID{c2.ID()},
				Replacement: nil,
				Objects:     []object.Object{c1},
			}); err != nil {
				t.Fatalf("unshallow ChangeShallow: %v", err)
			}

			oracle.Run(ctx, repoDir, "fsck", "--full")
			wantFull := strings.Join([]string{c3.ID().String(), c2.ID().String(), c1.ID().String()}, "\n")
			if got := oracle.RunTrimmed(ctx, repoDir, "rev-list", "HEAD"); got != wantFull {
				t.Fatalf("git rev-list HEAD after unshallow = %q, want %q", got, wantFull)
			}
		})
	}
}

func TestFSStoreMIDXGitOracleInterop(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t, testoracle.WithConfig("core.multiPackIndex", "true"))
			t0 := time.Unix(1700010000, 0).UTC()

			// 1. Single-file MIDX -> incremental 2-layer chain -> compacted v2 chain verified by the pinned Git oracle.
			repoDir := t.TempDir()
			oracle.Run(ctx, repoDir, "init", "--bare", "--object-format="+format.String(), repoDir)
			objectsDir := filepath.Join(repoDir, "objects")
			store, err := openTestObjects(t, context.Background(), objectsDir, format)
			if err != nil {
				t.Fatalf("NewObjectStore: %v", err)
			}
			defer func() { _ = store.Close() }()

			pf1, _ := publishBlobPack(t, ctx, store, []string{"shared-blob\n", "only-in-pf1\n"}, objpack.PackPublishOptions{ModTime: t0})
			_, _ = publishBlobPack(t, ctx, store, []string{"shared-blob\n", "only-in-pf2\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
			if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
				PreferredPack:     pf1.Name() + ".pack",
				WriteReverseIndex: true,
			}); err != nil {
				t.Fatalf("WriteMIDX single: %v", err)
			}
			oracle.Run(ctx, repoDir, "multi-pack-index", "verify")

			_, _ = publishBlobPack(t, ctx, store, []string{"only-in-pf3\n"}, objpack.PackPublishOptions{ModTime: t0.Add(2 * time.Minute)})
			if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
				Incremental:       true,
				WriteReverseIndex: true,
			}); err != nil {
				t.Fatalf("WriteMIDX incremental: %v", err)
			}
			oracle.Run(ctx, repoDir, "multi-pack-index", "verify")

			if _, err := store.WriteMIDX(ctx, midx.CandidateWriteOptions{
				Compact:           true,
				CompactFrom:       0,
				CompactTo:         1,
				WriteReverseIndex: true,
			}); err != nil {
				t.Fatalf("WriteMIDX compact 0..1: %v", err)
			}
			oracle.Run(ctx, repoDir, "multi-pack-index", "verify")

			// 2. Pseudo-pack order in compacted v2 + cross-layer duplicate .rev rewrite verified by the pinned Git oracle.
			dupRepoDir := t.TempDir()
			oracle.Run(ctx, dupRepoDir, "init", "--bare", "--object-format="+format.String(), dupRepoDir)
			dupObjDir := filepath.Join(dupRepoDir, "objects")
			dupStore, err := openTestObjects(t, context.Background(), dupObjDir, format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dupStore.Close() }()

			pA, _ := publishBlobPack(t, ctx, dupStore, []string{"only-pref\n"}, objpack.PackPublishOptions{})
			pB, _ := publishBlobPack(t, ctx, dupStore, []string{"dup-x\n"}, objpack.PackPublishOptions{})
			olderPack, newerPack := pA, pB
			if pA.Name() < pB.Name() {
				olderPack, newerPack = pB, pA
			}
			for _, ext := range []string{".pack", ".idx"} {
				if err := os.Chtimes(filepath.Join(dupObjDir, "pack", olderPack.Name()+ext), t0, t0); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(filepath.Join(dupObjDir, "pack", newerPack.Name()+ext), t0.Add(30*time.Second), t0.Add(30*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			dp1, _ := publishBlobPack(t, ctx, dupStore, []string{"dup-x\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
			dp2, _ := publishBlobPack(t, ctx, dupStore, []string{"only-2\n"}, objpack.PackPublishOptions{ModTime: t0.Add(2 * time.Minute)})

			chainDir := filepath.Join(dupObjDir, "pack", "multi-pack-index.d")
			if err := os.MkdirAll(chainDir, 0o777); err != nil {
				t.Fatal(err)
			}
			sum0Res, err := dupStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
				Incremental:       true,
				PackSubset:        []string{olderPack.Name() + ".idx", newerPack.Name() + ".idx"},
				WriteReverseIndex: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			writeManualLayer := func(pf *objpack.Packfile, prec uint32) object.ID {
				var mEntries []midx.Entry
				for _, ie := range pf.Index().Entries {
					mEntries = append(mEntries, midx.Entry{ID: ie.ID, PackIndex: 0, Offset: ie.Offset})
				}
				mBytes, mSum, mErr := midx.Encode(format, 1, []string{pf.Name() + ".idx"}, mEntries)
				if mErr != nil {
					t.Fatal(mErr)
				}
				rBytes, rErr := midx.EncodeReverseIndex(format, mEntries, 0, prec, mSum)
				if rErr != nil {
					t.Fatal(rErr)
				}
				if err := os.WriteFile(filepath.Join(chainDir, fmt.Sprintf("multi-pack-index-%s.midx", mSum)), mBytes, 0o444); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(chainDir, fmt.Sprintf("multi-pack-index-%s.rev", mSum)), rBytes, 0o444); err != nil {
					t.Fatal(err)
				}
				return mSum
			}
			sum1 := writeManualLayer(dp1, 2)
			sum2 := writeManualLayer(dp2, 3)
			chainFilePath := filepath.Join(chainDir, "multi-pack-index-chain")
			_ = os.Chmod(chainFilePath, 0o644)
			if err := os.WriteFile(chainFilePath, midx.FormatChain([]object.ID{sum0Res.Checksum, sum1, sum2}), 0o444); err != nil {
				t.Fatal(err)
			}
			if _, err := dupStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
				Compact:           true,
				CompactFrom:       0,
				CompactTo:         1,
				WriteReverseIndex: true,
			}); err != nil {
				t.Fatalf("compact [0..1] with cross-layer duplicate: %v", err)
			}
			oracle.Run(ctx, dupRepoDir, "multi-pack-index", "verify")

			// 3. 1-layer ExpireMIDX, RepackMIDXBatch, and reading native `git multi-pack-index write` (REQ-object-directory-git-read, REQ-object-directory-git-write).
			expRepoDir := t.TempDir()
			oracle.Run(ctx, expRepoDir, "init", "--bare", "--object-format="+format.String(), expRepoDir)
			expObjDir := filepath.Join(expRepoDir, "objects")
			expStore, err := openTestObjects(t, context.Background(), expObjDir, format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = expStore.Close() }()

			_, _ = publishBlobPack(t, ctx, expStore, []string{"inc1-shared\n", "inc1-extra\n"}, objpack.PackPublishOptions{ModTime: t0})
			_, _ = publishBlobPack(t, ctx, expStore, []string{"inc1-shared\n"}, objpack.PackPublishOptions{ModTime: t0.Add(time.Minute)})
			_, _ = publishBlobPack(t, ctx, expStore, []string{"inc1-third\n"}, objpack.PackPublishOptions{ModTime: t0.Add(2 * time.Minute)})
			if _, err := expStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
				Incremental:       true,
				WriteReverseIndex: true,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := expStore.ExpireMIDX(ctx, repack.RemovalRoundOptions{}); err != nil {
				t.Fatalf("ExpireMIDX: %v", err)
			}
			oracle.Run(ctx, expRepoDir, "multi-pack-index", "verify")

			if _, err := expStore.RepackMIDXBatch(ctx, 1<<20, repack.RemovalRoundOptions{}); err != nil {
				t.Fatalf("RepackMIDXBatch: %v", err)
			}
			oracle.Run(ctx, expRepoDir, "multi-pack-index", "verify")

			// Remove chain and write a fresh MIDX using the pinned Git oracle, then verify gitdir.ObjectStore reads it cleanly.
			_ = os.RemoveAll(filepath.Join(expObjDir, "pack", "multi-pack-index.d"))
			_ = os.Remove(filepath.Join(expObjDir, "pack", "multi-pack-index"))
			oracle.Run(ctx, expRepoDir, "multi-pack-index", "write")
			rep, err := expStore.VerifyMIDX(ctx)
			if err != nil || len(rep.Findings) != 0 {
				t.Fatalf("VerifyMIDX on git-written MIDX = (%+v, %v), want 0 findings", rep, err)
			}
			unc, err := expStore.MeasureUncovered(ctx)
			if err != nil || unc.Count != 0 {
				t.Fatalf("MeasureUncovered on git-written MIDX = (%+v, %v), want 0 uncovered", unc, err)
			}
		})
	}
}

func TestFSStoreRemovalGitOracleInterop(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			t0 := time.Unix(1700000000, 0).UTC()

			// 1. Collection round with cruft pack + loosen + repack verified by `git fsck --full`.
			repoDir := t.TempDir()
			oracle.Run(ctx, repoDir, "init", "--bare", "--object-format="+format.String(), repoDir)
			objectsDir := filepath.Join(repoDir, "objects")
			clk := newFSManualClock(t0)
			store, err := gitdir.OpenObjects(ctx, objectsDir, format, gitdir.ObjectOptions{SharedDir: repoDir, Clock: clk})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()

			reachBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("reachable-content\n"))
			entry, _ := object.NewEntry("file.txt", object.ModeRegular, reachBlob)
			reachTree, _ := object.NewTree(ctx, format, []object.Entry{entry})
			reachCommit, _ := object.NewCommit(ctx, format, object.CommitSpec{
				Tree: reachTree, Author: fsTestIdent(), Committer: fsTestIdent(), Message: object.NewStringContent("root commit\n"),
			})
			for _, o := range []object.Object{reachBlob, reachTree, reachCommit} {
				if err := store.Persist(ctx, o); err != nil {
					t.Fatal(err)
				}
			}
			oldExpiredBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("old-expired-unreachable\n"))
			if err := store.Persist(ctx, oldExpiredBlob); err != nil {
				t.Fatal(err)
			}
			clk.Advance(10 * time.Minute)
			youngUnreachBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("young-kept-unreachable\n"))
			if err := store.Persist(ctx, youngUnreachBlob); err != nil {
				t.Fatal(err)
			}

			roots := []gc.RootSource{gc.StaticRoots(reachCommit.ID())}
			clk.Advance(time.Minute)
			if _, err := store.RunRemovalRound(ctx, repack.RemovalRoundOptions{
				RootSources:           roots,
				Retention:             gc.RetentionRemoveRemovable,
				Rewrite:               repack.RewriteAllIntoOne,
				SeparateCruft:         true,
				GracePeriod:           5 * time.Minute,
				PackWriteReverseIndex: true,
			}); err != nil {
				t.Fatalf("GC RunRemovalRound: %v", err)
			}
			refPath := filepath.Join(repoDir, "refs", "heads", "main")
			if err := os.MkdirAll(filepath.Dir(refPath), 0o777); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(refPath, []byte(reachCommit.ID().String()+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, repoDir, "fsck", "--full")

			// 2. Dissociate from alternate repository verified by `git fsck --full`.
			altRepoDir := t.TempDir()
			localRepoDir := t.TempDir()
			oracle.Run(ctx, altRepoDir, "init", "--bare", "--object-format="+format.String(), altRepoDir)
			oracle.Run(ctx, localRepoDir, "init", "--bare", "--object-format="+format.String(), localRepoDir)

			altObjectsDir := filepath.Join(altRepoDir, "objects")
			altStore, err := openTestObjects(t, context.Background(), altObjectsDir, format)
			if err != nil {
				t.Fatal(err)
			}
			localStore, err := openTestObjects(t, context.Background(), filepath.Join(localRepoDir, "objects"), format)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = localStore.Close() }()

			altOrdBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("from-alternate-ordinary\n"))
			altPromBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("from-alternate-promisor\n"))
			if err := altStore.Persist(ctx, altOrdBlob); err != nil {
				t.Fatal(err)
			}
			if err := altStore.PersistPromisor(ctx, altPromBlob); err != nil {
				t.Fatal(err)
			}
			_ = altStore.Close()

			if _, err := localStore.EditAlternates(ctx, nil, []gitdir.AlternateEdit{
				{Op: gitdir.AlternateAdd, Path: altObjectsDir},
			}, time.Second, time.Second); err != nil {
				t.Fatal(err)
			}
			if _, err := localStore.Dissociate(ctx, gitdir.DissociateOptions{}); err != nil {
				t.Fatalf("Dissociate: %v", err)
			}
			if err := os.RemoveAll(altRepoDir); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, localRepoDir, "fsck", "--full")

			// 3. Single-pack GC retiring active MIDX + .rev verified by `git fsck --full`.
			singleRepoDir := t.TempDir()
			oracle.Run(ctx, singleRepoDir, "init", "--bare", "--object-format="+format.String(), singleRepoDir)
			singleClk := newFSManualClock(t0)
			singleStore, err := gitdir.OpenObjects(ctx, filepath.Join(singleRepoDir, "objects"), format, gitdir.ObjectOptions{
				SharedDir: singleRepoDir,
				Clock:     singleClk,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = singleStore.Close() }()

			remBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("single-pack-removable\n"))
			if err := singleStore.Persist(ctx, remBlob); err != nil {
				t.Fatal(err)
			}
			if _, err := singleStore.RunRemovalRound(ctx, repack.RemovalRoundOptions{
				Retention:             gc.RetentionRetainAll,
				Rewrite:               repack.RewriteAllIntoOne,
				PackWriteReverseIndex: true,
				WriteMIDX:             true,
			}); err != nil {
				t.Fatal(err)
			}
			singleClk.Advance(2 * time.Hour)
			gcRes, err := singleStore.RunRemovalRound(ctx, repack.RemovalRoundOptions{
				Retention:   gc.RetentionRemoveRemovable,
				Rewrite:     repack.RewriteNone,
				GracePeriod: time.Hour,
			})
			if err != nil || !slices.Equal(gcRes.Removed, []object.ID{remBlob.ID()}) {
				t.Fatalf("single-pack GC = (%+v, %v)", gcRes, err)
			}
			oracle.Run(ctx, singleRepoDir, "fsck", "--full")
		})
	}
}

func TestGitWorktreeOracleInterop(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		for _, format := range []object.Format{object.SHA1, object.SHA256} {
			t.Run(backend.String()+"/"+format.String(), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
					AuthorName:     "Git Interop",
					AuthorEmail:    "git@example.com",
					AuthorDate:     "1700000100 +0000",
					CommitterName:  "Git Interop",
					CommitterEmail: "git@example.com",
					CommitterDate:  "1700000100 +0000",
				}))

				root := t.TempDir()
				mainWork := filepath.Join(root, "main")
				wtWork := filepath.Join(root, "wt1")
				if err := os.MkdirAll(mainWork, 0o755); err != nil {
					t.Fatalf("mkdir main: %v", err)
				}

				refFmt := "files"
				if backend == gitdir.RefBackendReftable {
					refFmt = "reftable"
				}
				oracle.Run(ctx, mainWork, "init", "--initial-branch=main", "--object-format="+format.String(), "--ref-format="+refFmt)
				if err := os.WriteFile(filepath.Join(mainWork, "f.txt"), []byte("one\n"), 0o644); err != nil {
					t.Fatalf("write f.txt: %v", err)
				}
				oracle.Run(ctx, mainWork, "add", "f.txt")
				oracle.Run(ctx, mainWork, "commit", "-m", "c1")
				c1Hex := oracle.RunTrimmed(ctx, mainWork, "rev-parse", "HEAD")

				if err := os.WriteFile(filepath.Join(mainWork, "f.txt"), []byte("two\n"), 0o644); err != nil {
					t.Fatalf("write f.txt 2: %v", err)
				}
				oracle.Run(ctx, mainWork, "add", "f.txt")
				oracle.Run(ctx, mainWork, "commit", "-m", "c2")
				c2Hex := oracle.RunTrimmed(ctx, mainWork, "rev-parse", "HEAD")

				oracle.Run(ctx, mainWork, "worktree", "add", "-b", "wt-branch", wtWork, c1Hex)

				c1ID, err := object.ParseID(format, c1Hex)
				if err != nil {
					t.Fatalf("ParseID c1: %v", err)
				}
				c2ID, err := object.ParseID(format, c2Hex)
				if err != nil {
					t.Fatalf("ParseID c2: %v", err)
				}

				commonGitDir := filepath.Join(mainWork, ".git")
				wtGitDir := filepath.Join(commonGitDir, "worktrees", "wt1")

				opts := gitdir.DefaultReferenceOptions()
				opts.WorktreeDir = wtGitDir
				opts.WorktreeID = "wt1"
				opts.Backend = backend
				opts.Files = nativeFilesOptions()
				wtStore, err := gitdir.OpenReferences(ctx, commonGitDir, format, opts)
				if err != nil {
					t.Fatalf("OpenReferences wtStore: %v", err)
				}

				// Verify git-go reads linked worktree HEAD -> refs/heads/wt-branch (c1ID).
				res, err := reference.Resolve(ctx, wtStore, reference.MustNewName("HEAD"))
				if err != nil || res.ID != c1ID {
					t.Fatalf("Resolve linked HEAD = %+v, %v, want %s", res, err, c1ID)
				}

				// Advance linked HEAD (dereferencing to shared refs/heads/wt-branch) and write
				// a worktree-private ref refs/worktree/marker via git-go.
				if _, err := mustLogStore(t, wtStore).UpdateWithLog(ctx, reflog.Batch{
					Updates: []reflog.BatchUpdate{
						{
							Name: reference.MustNewName("HEAD"),
							Old:  reference.ExpectID(c1ID),
							New:  reference.SetDirect(c2ID),
							Log:  opt.Of(reflog.Input{Committer: sampleIdent(1_700_000_200), Message: "advance from git-go"}),
						},
						{
							Name: reference.MustNewName("refs/worktree/marker"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(c1ID),
							Log:  opt.Of(reflog.Input{Committer: sampleIdent(1_700_000_200), Message: "wt private marker"}),
						},
					},
				}); err != nil {
					t.Fatalf("wtStore.UpdateWithLog: %v", err)
				}

				// Native git in wtWork sees updated HEAD, wt-branch, HEAD reflog, and private marker;
				// native git in mainWork sees wt-branch but NOT wtWork's private marker.
				if got := oracle.RunTrimmed(ctx, wtWork, "rev-parse", "HEAD"); got != c2Hex {
					t.Fatalf("git -C wt1 rev-parse HEAD = %s, want %s", got, c2Hex)
				}
				if got := oracle.RunTrimmed(ctx, wtWork, "rev-parse", "refs/worktree/marker"); got != c1Hex {
					t.Fatalf("git -C wt1 rev-parse refs/worktree/marker = %s, want %s", got, c1Hex)
				}
				if got := oracle.RunTrimmed(ctx, mainWork, "rev-parse", "refs/heads/wt-branch"); got != c2Hex {
					t.Fatalf("git -C main rev-parse refs/heads/wt-branch = %s, want %s", got, c2Hex)
				}
				if _, _, err := oracle.Execute(ctx, testoracle.RunRequest{
					Dir:  mainWork,
					Args: []string{"rev-parse", "--verify", "refs/worktree/marker"},
				}); err == nil {
					t.Fatalf("main worktree unexpectedly saw wt1's private refs/worktree/marker")
				}

				oracle.Run(ctx, mainWork, "refs", "verify")
				oracle.Run(ctx, wtWork, "refs", "verify")
			})
		}
	}
}

func TestGitNamespaceOracleInterop(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		for _, format := range []object.Format{object.SHA1, object.SHA256} {
			t.Run(backend.String()+"/"+format.String(), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				oracle := testoracle.NewHarness(t,
					testoracle.WithConfig("protocol.file.allow", "always"),
					testoracle.WithIdentity(testoracle.StepIdentity{
						AuthorName:     "Git Namespace Interop",
						AuthorEmail:    "ns@example.com",
						AuthorDate:     "1700000500 +0000",
						CommitterName:  "Git Namespace Interop",
						CommitterEmail: "ns@example.com",
						CommitterDate:  "1700000500 +0000",
					}),
				)

				rootDir := t.TempDir()
				clientWork := filepath.Join(rootDir, "client")
				serverBare := filepath.Join(rootDir, "server.git")
				if err := os.MkdirAll(clientWork, 0o755); err != nil {
					t.Fatalf("mkdir client: %v", err)
				}
				if err := os.MkdirAll(serverBare, 0o755); err != nil {
					t.Fatalf("mkdir server: %v", err)
				}

				refFmt := "files"
				if backend == gitdir.RefBackendReftable {
					refFmt = "reftable"
				}
				oracle.Run(ctx, clientWork, "init", "--initial-branch=main", "--object-format="+format.String(), "--ref-format="+refFmt)
				oracle.Run(ctx, serverBare, "init", "--bare", "--initial-branch=main", "--object-format="+format.String(), "--ref-format="+refFmt)

				if err := os.WriteFile(filepath.Join(clientWork, "f.txt"), []byte("root\n"), 0o644); err != nil {
					t.Fatalf("write f.txt: %v", err)
				}
				oracle.Run(ctx, clientWork, "add", "f.txt")
				oracle.Run(ctx, clientWork, "commit", "-m", "c1")
				c1Hex := oracle.RunTrimmed(ctx, clientWork, "rev-parse", "HEAD")

				if err := os.WriteFile(filepath.Join(clientWork, "f.txt"), []byte("next\n"), 0o644); err != nil {
					t.Fatalf("write f.txt 2: %v", err)
				}
				oracle.Run(ctx, clientWork, "add", "f.txt")
				oracle.Run(ctx, clientWork, "commit", "-m", "c2")
				c2Hex := oracle.RunTrimmed(ctx, clientWork, "rev-parse", "HEAD")

				c1ID, err := object.ParseID(format, c1Hex)
				if err != nil {
					t.Fatalf("ParseID c1: %v", err)
				}
				c2ID, err := object.ParseID(format, c2Hex)
				if err != nil {
					t.Fatalf("ParseID c2: %v", err)
				}

				oracle.RunWith(ctx, testoracle.RunRequest{
					Dir:      clientWork,
					Args:     []string{"push", serverBare, c1Hex + ":refs/heads/main", c2Hex + ":refs/tags/seed-c2"},
					ExtraEnv: map[string]string{"GIT_NAMESPACE": "acme"},
				})
				oracle.Run(ctx, serverBare, "symbolic-ref", "refs/namespaces/acme/HEAD", "refs/namespaces/acme/refs/heads/main")

				strictV := newStrictTestValidator()
				opts := gitdir.DefaultReferenceOptions()
				opts.Backend = backend
				opts.Files = nativeFilesOptions()
				opts.Files.Validator = strictV
				opts.Reftable.Validator = strictV
				gdStore, err := gitdir.OpenReferences(ctx, serverBare, format, opts)
				if err != nil {
					t.Fatalf("gitdir.OpenReferences: %v", err)
				}

				nsAcme := reference.WrapValidator(
					namespace.Wrap(gdStore, namespace.MustNewPrefix("refs/namespaces/acme")),
					strictV,
				)
				headRef := reference.MustNewName("HEAD")
				mainRef := reference.MustNewName("refs/heads/main")
				featRef := reference.MustNewName("refs/heads/feature")
				seedTag := reference.MustNewName("refs/tags/seed-c2")
				tagRef := reference.MustNewName("refs/tags/v1")

				resAcme, err := reference.Resolve(ctx, nsAcme, headRef)
				if err != nil || resAcme.Name != mainRef || resAcme.ID != c1ID {
					t.Fatalf("Resolve(nsAcme, HEAD) = (%+v, %v), want refs/heads/main @ %s", resAcme, err, c1ID)
				}

				hsAcme, ok := reference.UnwrapAs[reflog.Store](nsAcme)
				if !ok {
					t.Fatalf("reflog.Store missing on nsAcme")
				}
				if _, err := hsAcme.UpdateWithLog(ctx, reflog.Batch{
					TrackedSymref: opt.Of(headRef),
					Updates: []reflog.BatchUpdate{
						{
							Name: headRef,
							Old:  reference.ExpectID(c1ID),
							New:  reference.SetDirect(c2ID),
							Log:  opt.Of(reflog.Input{Committer: sampleIdent(1_700_000_600), Message: "acme advance"}),
						},
						{
							Name: featRef,
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(c1ID),
							Log:  opt.Of(reflog.Input{Committer: sampleIdent(1_700_000_600), Message: "acme feature"}),
						},
						{
							Name: seedTag,
							Old:  reference.ExpectID(c2ID),
							New:  reference.Delete(),
						},
					},
				}); err != nil {
					t.Fatalf("hsAcme.UpdateWithLog: %v", err)
				}

				nsNested := reference.WrapValidator(
					namespace.Wrap(
						namespace.Wrap(gdStore, namespace.MustNewPrefix("refs/namespaces/acme")),
						namespace.MustNewPrefix("refs/namespaces/sub"),
					),
					strictV,
				)
				if err := reference.Apply(ctx, nsNested,
					reference.Update{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(featRef), NoDeref: true},
					reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1ID)},
					reference.Update{Name: featRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2ID)},
					reference.Update{Name: tagRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2ID)},
				); err != nil {
					t.Fatalf("nsNested Apply: %v", err)
				}

				nsGlobex := reference.WrapValidator(
					namespace.Wrap(gdStore, namespace.MustNewPrefix("refs/namespaces/globex")),
					strictV,
				)
				globexBranch := reference.MustNewName("refs/heads/globex-only")
				if err := reference.Apply(ctx, nsGlobex,
					reference.Update{Name: globexBranch, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1ID)},
				); err != nil {
					t.Fatalf("nsGlobex Apply: %v", err)
				}

				lsAcme := strings.TrimSpace(string(oracle.RunWith(ctx, testoracle.RunRequest{
					Dir:      clientWork,
					Args:     []string{"ls-remote", "--symref", serverBare},
					ExtraEnv: map[string]string{"GIT_NAMESPACE": "acme"},
				})))
				for _, wantLine := range []string{
					"ref: refs/heads/main\tHEAD",
					c2Hex + "\tHEAD",
					c1Hex + "\trefs/heads/feature",
					c2Hex + "\trefs/heads/main",
					"ref: refs/namespaces/sub/refs/heads/feature\trefs/namespaces/sub/HEAD",
					c2Hex + "\trefs/namespaces/sub/refs/tags/v1",
				} {
					if !strings.Contains(lsAcme, wantLine) {
						t.Fatalf("ls-remote GIT_NAMESPACE=acme missing %q in:\n%s", wantLine, lsAcme)
					}
				}
				if strings.Contains(lsAcme, "refs/namespaces/acme") || strings.Contains(lsAcme, "globex") {
					t.Fatalf("ls-remote GIT_NAMESPACE=acme leaked sibling or unstripped prefix:\n%s", lsAcme)
				}

				lsSub := strings.TrimSpace(string(oracle.RunWith(ctx, testoracle.RunRequest{
					Dir:      clientWork,
					Args:     []string{"ls-remote", "--symref", serverBare},
					ExtraEnv: map[string]string{"GIT_NAMESPACE": "acme/sub"},
				})))
				for _, wantLine := range []string{
					"ref: refs/heads/feature\tHEAD",
					c2Hex + "\tHEAD",
					c2Hex + "\trefs/heads/feature",
					c1Hex + "\trefs/heads/main",
					c2Hex + "\trefs/tags/v1",
				} {
					if !strings.Contains(lsSub, wantLine) {
						t.Fatalf("ls-remote GIT_NAMESPACE=acme/sub missing %q in:\n%s", wantLine, lsSub)
					}
				}
				if strings.Contains(lsSub, "refs/namespaces/") || strings.Contains(lsSub, "globex") || strings.Contains(lsSub, c2Hex+"\trefs/heads/main") {
					t.Fatalf("ls-remote GIT_NAMESPACE=acme/sub leaked parent or sibling refs:\n%s", lsSub)
				}

				for _, protoVer := range []string{"0", "2"} {
					cloneDir := filepath.Join(rootDir, "clone-v"+protoVer)
					oracle.RunWith(ctx, testoracle.RunRequest{
						Dir:      rootDir,
						Configs:  map[string]string{"protocol.version": protoVer},
						Args:     []string{"clone", serverBare, cloneDir},
						ExtraEnv: map[string]string{"GIT_NAMESPACE": "acme/sub"},
					})
					if gotSym := oracle.RunTrimmed(ctx, cloneDir, "symbolic-ref", "HEAD"); gotSym != "refs/heads/feature" {
						t.Fatalf("clone v%s symbolic-ref HEAD = %q, want refs/heads/feature", protoVer, gotSym)
					}
					if gotHead := oracle.RunTrimmed(ctx, cloneDir, "rev-parse", "HEAD"); gotHead != c2Hex {
						t.Fatalf("clone v%s rev-parse HEAD = %s, want %s", protoVer, gotHead, c2Hex)
					}
				}

				if rootHeads := oracle.RunTrimmed(ctx, serverBare, "for-each-ref", "refs/heads/"); rootHeads != "" {
					t.Fatalf("unnamespaced serverBare unexpectedly has refs/heads/*:\n%s", rootHeads)
				}
				oracle.Run(ctx, serverBare, "refs", "verify")
			})
		}
	}
}

func TestIndexGitdirStoreNativeGitOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-order",
		"REQ-index-one-or-stages",
		"REQ-index-paths",
		"REQ-index-mode",
		"REQ-index-snapshot",
		"REQ-index-replace",
		"REQ-index-replace-exclusive",
		"REQ-index-replace-optimistic",
		"REQ-index-replace-evidence",
		"REQ-index-replace-durable",
		"REQ-index-replace-crash",
		"REQ-index-read-no-write",
		"REQ-index-fingerprint-kept",
		"REQ-index-fingerprint-none",
		"REQ-index-fingerprint-use",
		"REQ-index-refresh",
		"REQ-index-fingerprint-weaken",
		"REQ-index-tree",
		"REQ-index-tree-unmerged",
		"REQ-index-outcomes",
		"REQ-index-truthful",
		"REQ-index-kinds",
		"REQ-index-cancel",
		"REQ-index-live",
		"REQ-index-concurrent",
		"REQ-index-file-location",
		"REQ-index-file-inputs",
		"REQ-index-file-config-version",
		"REQ-index-file-version-write",
		"REQ-index-file-header",
		"REQ-index-file-byte-order",
		"REQ-index-file-versions-read",
		"REQ-index-file-entry-fields",
		"REQ-index-file-mode",
		"REQ-index-file-flags",
		"REQ-index-file-extended-flags",
		"REQ-index-file-extended-version",
		"REQ-index-file-path-padding",
		"REQ-index-file-path-v4",
		"REQ-index-file-varint",
		"REQ-index-file-saturated-name",
		"REQ-index-file-checksum-write",
		"REQ-index-file-checksum-read",
		"REQ-index-file-damage",
		"REQ-index-file-extension-envelope",
		"REQ-index-file-optional",
		"REQ-index-file-required",
		"REQ-index-file-unknown-write",
		"REQ-index-file-derived",
		"REQ-index-file-derived-read",
		"REQ-index-file-reuc-format",
		"REQ-index-file-reuc-retain",
		"REQ-index-file-reuc-save",
		"REQ-index-file-reuc-damage",
		"REQ-index-file-sparse-read",
		"REQ-index-file-sparse-errors",
		"REQ-index-file-sparse-write",
		"REQ-index-file-stat-form",
		"REQ-index-file-stat-size",
		"REQ-index-file-stat-options",
		"REQ-index-file-stat-distrust",
		"REQ-index-file-stat-default",
		"REQ-index-file-stat-minimal",
		"REQ-index-file-stat-kind",
		"REQ-index-file-stat-marks",
		"REQ-index-file-racy",
		"REQ-index-file-stat-zero",
		"REQ-index-file-smudge",
		"REQ-index-file-stat-matching-refresh",
		"REQ-index-file-stat-absent",
		"REQ-index-file-stat-blind",
		"REQ-index-file-no-private-sidecars",
		"REQ-index-file-entry-digest",
		"REQ-index-file-registration-check",
		"REQ-index-file-index-exclusion",
		"REQ-index-file-wait",
		"REQ-index-file-snapshot-token",
		"REQ-index-file-replaced-check",
		"REQ-index-file-value-agreement-scope",
		"REQ-index-file-replacement-evidence",
		"REQ-index-file-index-publish",
		"REQ-index-file-index-name-durable",
		"REQ-index-file-record-read",
		"REQ-index-file-no-index",
		"REQ-index-file-abandon",
		"REQ-index-file-late-failure",
		"REQ-index-file-late-cancel",
		"REQ-index-file-success",
		"REQ-index-file-outcomes",
		"REQ-index-file-error-kinds",
		"REQ-index-file-precedence",
		"REQ-index-file-live",
		"REQ-index-file-native-read",
		"REQ-index-file-native-write",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	baseDir := t.TempDir()
	repo := filepath.Join(baseDir, "repo")
	h.Run(ctx, baseDir, "init", repo)
	h.Run(ctx, repo, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repo, "config", "user.email", "oracle@example.com")

	writeOracleFile(t, repo, "a.txt", []byte("alpha\n"), 0o644)
	writeOracleFile(t, repo, "b.txt", []byte("bravo\n"), 0o644)
	writeOracleFile(t, repo, "c.txt", []byte("charlie\n"), 0o644)
	writeOracleFile(t, repo, "d.txt", []byte("delta\n"), 0o644)
	writeOracleFile(t, repo, "e.txt", []byte("echo\n"), 0o644)
	writeOracleFile(t, repo, "scripts/build.sh", []byte("#!/bin/sh\nexit 0\n"), 0o755)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "initial")

	mainGitDir := filepath.Join(repo, ".git")

	// 1. Main worktree: open store, verify ReadIndex matches native git.
	mainOpts := gitdir.DefaultIndexOptions()
	mainOpts.File.WaitBound = 100 * time.Millisecond

	mainStore, err := gitdir.OpenIndex(ctx, mainGitDir, object.SHA1, mainOpts)
	if err != nil {
		t.Fatalf("OpenIndex mainStore: %v", err)
	}
	defer func() { _ = mainStore.Close() }()

	snapMain, err := mainStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex mainStore: %v", err)
	}
	if !snapMain.Present || snapMain.Index.EntryCount() != 6 {
		t.Fatalf("expected 6 entries in main index, got %d", snapMain.Index.EntryCount())
	}

	// 2. Linked worktree (`git worktree add`): private index isolation + fresh & incremental split-index writes.
	wtDir := filepath.Join(baseDir, "wt-linked")
	h.Run(ctx, repo, "worktree", "add", "-b", "wt-branch", wtDir)
	wtGitDir := h.RunTrimmed(ctx, wtDir, "rev-parse", "--git-dir")
	if !filepath.IsAbs(wtGitDir) {
		wtGitDir = filepath.Join(wtDir, wtGitDir)
	}

	wtOpts := gitdir.DefaultIndexOptions()
	wtOpts.File.SplitIndex = true
	wtOpts.File.MaxSplitPercent = 20
	wtOpts.WorktreeID = "wt-linked"

	wtStore, err := gitdir.OpenIndex(ctx, wtGitDir, object.SHA1, wtOpts)
	if err != nil {
		t.Fatalf("OpenIndex wtStore: %v", err)
	}
	defer func() { _ = wtStore.Close() }()

	snapWT0, err := wtStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("ReadIndex wtStore: %v", err)
	}

	// Fresh split-index write (no prior sharedindex.<hex>): publishes sharedindex.<hex> + empty-delta local index.
	snapWT1, err := wtStore.ReplaceIndex(ctx, snapWT0, snapWT0.Index)
	if err != nil {
		t.Fatalf("wtStore fresh split ReplaceIndex: %v", err)
	}
	sharedAfterFresh := listSharedIndexNames(t, wtGitDir)
	if len(sharedAfterFresh) != 1 {
		t.Fatalf("expected 1 sharedindex after fresh split write, got %v", sharedAfterFresh)
	}
	h.Run(ctx, wtDir, "fsck", "--cache")

	// Incremental split-index delta write (`MaxSplitPercent: 20`):
	// Replace 1 of 6 entries (16.6% <= 20%) and set SkipWorktree on it.
	emptyBlobHex := h.RunTrimmed(ctx, wtDir, "hash-object", "-w", "--stdin")
	emptyBlobID, err := object.ParseID(object.SHA1, emptyBlobHex)
	if err != nil {
		t.Fatalf("ParseID emptyBlob: %v", err)
	}
	nextWT := snapWT1.Index.Clone()
	if err := nextWT.Set(index.Entry{
		Path:  "c.txt",
		Mode:  object.ModeRegular,
		ID:    emptyBlobID,
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}); err != nil {
		t.Fatalf("nextWT.Set(c.txt): %v", err)
	}
	if _, err := wtStore.ReplaceIndex(ctx, snapWT1, nextWT); err != nil {
		t.Fatalf("wtStore incremental split ReplaceIndex: %v", err)
	}

	// Verify NO new sharedindex.<hex> was published and local index is an incremental delta.
	if gotShared := listSharedIndexNames(t, wtGitDir); !slices.Equal(gotShared, sharedAfterFresh) {
		t.Fatalf("expected incremental split write to reuse %v, got %v", sharedAfterFresh, gotShared)
	}
	if _, ok := index.UnwrapAs[*idxfile.Store](wtStore); !ok {
		t.Fatalf("expected index.UnwrapAs[*idxfile.Store](wtStore) to succeed")
	}
	rawWTBytes, err := os.ReadFile(filepath.Join(wtGitDir, "index"))
	if err != nil {
		t.Fatalf("ReadFile wt index: %v", err)
	}
	_, decWTSplit, err := dirc.DecodeSplit(rawWTBytes, dirc.DecodeOptions{
		Format: object.SHA1,
		File:   "index",
	})
	if err != nil {
		t.Fatalf("DecodeSplit wtStore: %v", err)
	}
	if decWTSplit == nil || len(decWTSplit.Replacements) != 1 {
		t.Fatalf("expected 1 replacement in incremental split delta, got %+v", decWTSplit)
	}

	// Native `git fsck --cache` and `git ls-files --stage --debug` must accept the incremental split delta.
	h.Run(ctx, wtDir, "fsck", "--cache")
	wtStageOut := h.RunTrimmed(ctx, wtDir, "ls-files", "--stage", "--debug")
	if !strings.Contains(wtStageOut, emptyBlobID.String()+" 0\tc.txt") {
		t.Fatalf("expected native git ls-files to report replaced c.txt digest, got:\n%s", wtStageOut)
	}

	// Main worktree index must remain untouched.
	mainStageOut := h.RunTrimmed(ctx, repo, "ls-files", "--stage")
	if strings.Contains(mainStageOut, emptyBlobID.String()) {
		t.Fatalf("linked worktree split update leaked into main worktree index:\n%s", mainStageOut)
	}

	// 3. `GIT_INDEX_FILE` (`IndexDir` + `IndexName`) outside `GitDir` interop with native git.
	extDir := filepath.Join(baseDir, "ext-idx")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extIndexPath := filepath.Join(extDir, "external.index")
	extEnv := map[string]string{"GIT_INDEX_FILE": extIndexPath}
	h.RunWith(ctx, testoracle.RunRequest{Dir: wtDir, ExtraEnv: extEnv, Args: []string{"read-tree", "HEAD"}})
	h.RunWith(ctx, testoracle.RunRequest{Dir: wtDir, ExtraEnv: extEnv, Args: []string{"update-index", "--split-index"}})

	extOpts := gitdir.DefaultIndexOptions()
	extOpts.IndexDir = extDir
	extOpts.File.FileName = "external.index"
	extOpts.File.SplitIndex = true
	extOpts.File.MaxSplitPercent = 20

	extStore, err := gitdir.OpenIndex(ctx, wtGitDir, object.SHA1, extOpts)
	if err != nil {
		t.Fatalf("OpenIndex extStore: %v", err)
	}
	defer func() { _ = extStore.Close() }()

	snapExt, err := extStore.ReadIndex(ctx)
	if err != nil {
		t.Fatalf("extStore.ReadIndex: %v", err)
	}
	if snapExt.Index.EntryCount() != 6 {
		t.Fatalf("expected 6 entries in GIT_INDEX_FILE split index, got %d", snapExt.Index.EntryCount())
	}

	// Write an incremental delta to GIT_INDEX_FILE and verify native git reads it via GIT_INDEX_FILE.
	nextExt := snapExt.Index.Clone()
	if err := nextExt.Set(index.Entry{
		Path:  "only-in-external.txt",
		Mode:  object.ModeRegular,
		ID:    emptyBlobID,
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatalf("nextExt.Set: %v", err)
	}
	if _, err := extStore.ReplaceIndex(ctx, snapExt, nextExt); err != nil {
		t.Fatalf("extStore.ReplaceIndex: %v", err)
	}
	extStageOut := string(h.RunWith(ctx, testoracle.RunRequest{
		Dir:      wtDir,
		ExtraEnv: extEnv,
		Args:     []string{"ls-files", "--stage", "--debug"},
	}))
	if !strings.Contains(extStageOut, "only-in-external.txt") {
		t.Fatalf("expected native git with GIT_INDEX_FILE to see only-in-external.txt, got:\n%s", extStageOut)
	}
}

func TestOperationStateNativeGitOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-location",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		for _, format := range []object.Format{object.SHA1, object.SHA256} {
			t.Run(backend.String()+"/"+format.String(), func(t *testing.T) {
				t.Parallel()
				oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
					AuthorName:     "OpState Oracle",
					AuthorEmail:    "opstate@example.com",
					AuthorDate:     "1700000100 +0000",
					CommitterName:  "OpState Oracle",
					CommitterEmail: "opstate@example.com",
					CommitterDate:  "1700000100 +0000",
				}))

				root := t.TempDir()
				mainWork := filepath.Join(root, "main")
				wtRebase := filepath.Join(root, "wt-rebase")
				wtClean := filepath.Join(root, "wt-clean")
				if err := os.MkdirAll(mainWork, 0o755); err != nil {
					t.Fatal(err)
				}

				refFmt := "files"
				if backend == gitdir.RefBackendReftable {
					refFmt = "reftable"
				}
				oracle.Run(ctx, mainWork, "init", "--initial-branch=main", "--object-format="+format.String(), "--ref-format="+refFmt)

				writeOracleFile(t, mainWork, "conflict.txt", []byte("base\n"), 0o644)
				oracle.Run(ctx, mainWork, "add", "conflict.txt")
				oracle.Run(ctx, mainWork, "commit", "-m", "base")

				// Create side branch modifying conflict.txt.
				oracle.Run(ctx, mainWork, "checkout", "-b", "side")
				writeOracleFile(t, mainWork, "conflict.txt", []byte("side\n"), 0o644)
				oracle.Run(ctx, mainWork, "add", "conflict.txt")
				oracle.Run(ctx, mainWork, "commit", "-m", "side-change")
				sideHex := oracle.RunTrimmed(ctx, mainWork, "rev-parse", "HEAD")
				sideID, err := object.ParseID(format, sideHex)
				if err != nil {
					t.Fatal(err)
				}

				// Switch back to main and create diverging commit.
				oracle.Run(ctx, mainWork, "checkout", "main")
				writeOracleFile(t, mainWork, "conflict.txt", []byte("main\n"), 0o644)
				oracle.Run(ctx, mainWork, "add", "conflict.txt")
				oracle.Run(ctx, mainWork, "commit", "-m", "main-change")
				mainHex := oracle.RunTrimmed(ctx, mainWork, "rev-parse", "HEAD")
				mainID, err := object.ParseID(format, mainHex)
				if err != nil {
					t.Fatal(err)
				}

				// Add two linked worktrees: wt-rebase (checked out at rb-branch from side) and wt-clean.
				oracle.Run(ctx, mainWork, "worktree", "add", "-b", "rb-branch", wtRebase, sideHex)
				oracle.Run(ctx, mainWork, "worktree", "add", "-b", "clean-branch", wtClean, mainHex)

				// Stop native `git merge --no-commit side` on conflict in main worktree.
				if _, _, mErr := oracle.Execute(ctx, testoracle.RunRequest{
					Dir:  mainWork,
					Args: []string{"merge", "--no-commit", "side"},
				}); mErr == nil {
					t.Fatal("expected native git merge conflict exit status != 0")
				}

				// Stop native `git rebase main` on conflict in wt-rebase linked worktree.
				if _, _, rErr := oracle.Execute(ctx, testoracle.RunRequest{
					Dir:  wtRebase,
					Args: []string{"rebase", "main"},
				}); rErr == nil {
					t.Fatal("expected native git rebase conflict exit status != 0")
				}

				commonGitDir := filepath.Join(mainWork, ".git")
				wtRebaseGitDir := filepath.Join(commonGitDir, "worktrees", "wt-rebase")
				wtCleanGitDir := filepath.Join(commonGitDir, "worktrees", "wt-clean")

				refOpts := gitdir.DefaultReferenceOptions()
				refOpts.Backend = backend
				refOpts.Files = nativeFilesOptions()
				mainRefs, err := gitdir.OpenReferences(ctx, commonGitDir, format, refOpts)
				if err != nil {
					t.Fatalf("OpenReferences main: %v", err)
				}
				wtRebaseRefs, err := mainRefs.OpenWorktree(ctx, wtRebaseGitDir, "wt-rebase")
				if err != nil {
					t.Fatalf("OpenWorktree wt-rebase: %v", err)
				}
				wtCleanRefs, err := mainRefs.OpenWorktree(ctx, wtCleanGitDir, "wt-clean")
				if err != nil {
					t.Fatalf("OpenWorktree wt-clean: %v", err)
				}

				commonTree, err := filetree.OpenOS(commonGitDir, filetree.OSOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = commonTree.Close() }()
				wtRebaseTree, err := filetree.OpenOS(wtRebaseGitDir, filetree.OSOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = wtRebaseTree.Close() }()
				wtCleanTree, err := filetree.OpenOS(wtCleanGitDir, filetree.OSOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = wtCleanTree.Close() }()

				mainSum, err := gitdir.ReadOperationState(ctx, commonTree, mainRefs, gitdir.OperationStateOptions{})
				if err != nil {
					t.Fatalf("ReadOperationState main: %v", err)
				}
				if !slices.Equal(mainSum.Kinds, []worktree.OperationKind{"merge"}) || !mainSum.BlocksCheckout || !slices.Contains(mainSum.ReachabilityRoots, sideID) {
					t.Fatalf("main worktree summary = %+v, want merge with sideID %s", mainSum, sideID)
				}

				rbSum, err := gitdir.ReadOperationState(ctx, wtRebaseTree, wtRebaseRefs, gitdir.OperationStateOptions{})
				if err != nil {
					t.Fatalf("ReadOperationState wt-rebase: %v", err)
				}
				// During rebase conflict stop, Git sets rebase-merge/ AND REBASE_HEAD (+ CHERRY_PICK_HEAD or merge step); rebase must be present, protect refs/heads/rb-branch, and retain mainID/sideID roots without leaking main's unrelated state into wt-clean!
				if !slices.Contains(rbSum.Kinds, worktree.OperationKind("rebase")) || !rbSum.BlocksCheckout {
					t.Fatalf("wt-rebase summary = %+v, want rebase active", rbSum)
				}
				if !slices.Equal(rbSum.ProtectedRefs, []reference.Name{reference.MustNewName("refs/heads/rb-branch")}) {
					t.Fatalf("wt-rebase ProtectedRefs = %v, want [refs/heads/rb-branch]", rbSum.ProtectedRefs)
				}
				if !slices.Contains(rbSum.ReachabilityRoots, mainID) || !slices.Contains(rbSum.ReachabilityRoots, sideID) {
					t.Fatalf("wt-rebase ReachabilityRoots = %v, want mainID %s and sideID %s", rbSum.ReachabilityRoots, mainID, sideID)
				}

				cleanSum, err := gitdir.ReadOperationState(ctx, wtCleanTree, wtCleanRefs, gitdir.OperationStateOptions{})
				if err != nil {
					t.Fatalf("ReadOperationState wt-clean: %v", err)
				}
				if cleanSum.InProgress() || cleanSum.BlocksCheckout {
					t.Fatalf("wt-clean summary = %+v, want idle", cleanSum)
				}
			})
		}
	}
}

func resolveNativeRevParsePath(invDir, raw string) string {
	if raw == "" {
		return ""
	}
	if filepath.IsAbs(raw) {
		return fsio.CanonicalizeBestEffort(raw)
	}
	return fsio.CanonicalizeBestEffort(filepath.Join(invDir, raw))
}

func assertLayoutMatchesGitOracle(t *testing.T, ctx context.Context, oracle *testoracle.Harness, invDir string, extraEnv map[string]string, got gitdir.Layout) {
	t.Helper()
	stdout, _, err := oracle.Execute(ctx, testoracle.RunRequest{
		Dir:      invDir,
		Args:     []string{"rev-parse", "--git-dir", "--git-common-dir", "--is-bare-repository"},
		ExtraEnv: extraEnv,
	})
	if err != nil {
		t.Fatalf("git rev-parse in %s failed: %v", invDir, err)
	}
	lines := strings.Split(strings.TrimSpace(string(stdout)), "\n")
	if len(lines) != 3 {
		t.Fatalf("unexpected rev-parse lines: %q", string(stdout))
	}
	wantGitDir := resolveNativeRevParsePath(invDir, lines[0])
	wantCommonDir := resolveNativeRevParsePath(invDir, lines[1])
	wantBare := lines[2] == "true"

	var wantWorktree string
	if !wantBare {
		topStdout, _, topErr := oracle.Execute(ctx, testoracle.RunRequest{
			Dir:      invDir,
			Args:     []string{"rev-parse", "--show-toplevel"},
			ExtraEnv: extraEnv,
		})
		if topErr == nil {
			wantWorktree = resolveNativeRevParsePath(invDir, strings.TrimSpace(string(topStdout)))
		}
	}

	if got.GitDir != wantGitDir || got.CommonDir != wantCommonDir || got.Bare != wantBare || got.WorktreeRoot != wantWorktree {
		t.Fatalf("layout mismatch at %s:\n  got:  GitDir=%q CommonDir=%q WorktreeRoot=%q Bare=%v\n  want: GitDir=%q CommonDir=%q WorktreeRoot=%q Bare=%v",
			invDir,
			got.GitDir, got.CommonDir, got.WorktreeRoot, got.Bare,
			wantGitDir, wantCommonDir, wantWorktree, wantBare)
	}
}

func TestOracleDiscoverAndResolveParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-recognise",
		"REQ-repository-directory-head-signature",
		"REQ-repository-directory-common",
		"REQ-repository-directory-gitfile",
		"REQ-repository-directory-gitfile-target",
		"REQ-repository-directory-walk",
		"REQ-repository-directory-ceilings",
		"REQ-repository-directory-ceiling-input",
		"REQ-repository-directory-git-dir",
		"REQ-repository-directory-report",
		"REQ-repository-directory-worktree-location",
		"REQ-repository-directory-bare-report",
		"REQ-repository-directory-worktree-settings",
		"REQ-repository-directory-trust-order",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	oracle := testoracle.NewHarness(t)

	root := t.TempDir()

	// 1. Standard repository & nested subdirectory.
	stdRepo := filepath.Join(root, "std")
	oracle.Run(ctx, root, "init", stdRepo)
	writeOracleFile(t, stdRepo, "a/b/file.txt", []byte("hello\n"), 0o644)
	oracle.Run(ctx, stdRepo, "add", "a/b/file.txt")
	oracle.Run(ctx, stdRepo, "commit", "-m", "initial")

	nestedDir := filepath.Join(stdRepo, "a", "b")
	for _, invDir := range []string{stdRepo, nestedDir} {
		layout, err := gitdir.Discover(ctx, invDir, gitdir.DefaultDiscoverOptions())
		if err != nil {
			t.Fatalf("Discover(%s): %v", invDir, err)
		}
		assertLayoutMatchesGitOracle(t, ctx, oracle, invDir, nil, layout)
	}

	// 2. Bare repository.
	bareRepo := filepath.Join(root, "bare.git")
	oracle.Run(ctx, root, "init", "--bare", bareRepo)
	bareLayout, err := gitdir.Discover(ctx, bareRepo, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("Discover(bare): %v", err)
	}
	assertLayoutMatchesGitOracle(t, ctx, oracle, bareRepo, nil, bareLayout)

	// 3. Separate git-dir (.git pointer file).
	sepWork := filepath.Join(root, "sep-work")
	sepGit := filepath.Join(root, "sep-admin.git")
	oracle.Run(ctx, root, "init", "--separate-git-dir="+sepGit, sepWork)
	sepLayout, err := gitdir.Discover(ctx, sepWork, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("Discover(separate-git-dir): %v", err)
	}
	assertLayoutMatchesGitOracle(t, ctx, oracle, sepWork, nil, sepLayout)

	// 4. Linked worktrees (absolute and --relative-paths) and extensions.worktreeConfig.
	wtAbs := filepath.Join(root, "wt-abs")
	oracle.Run(ctx, stdRepo, "worktree", "add", "-b", "feat-abs", wtAbs)
	wtRel := filepath.Join(root, "wt-rel")
	oracle.Run(ctx, stdRepo, "worktree", "add", "--relative-paths", "-b", "feat-rel", wtRel)

	for _, wtDir := range []string{wtAbs, wtRel} {
		wtLayout, err := gitdir.Discover(ctx, wtDir, gitdir.DefaultDiscoverOptions())
		if err != nil {
			t.Fatalf("Discover(%s): %v", wtDir, err)
		}
		assertLayoutMatchesGitOracle(t, ctx, oracle, wtDir, nil, wtLayout)
	}

	oracle.Run(ctx, stdRepo, "config", "extensions.worktreeConfig", "true")
	wtCfgLayout, err := gitdir.Discover(ctx, wtAbs, gitdir.DefaultDiscoverOptions())
	if err != nil || !wtCfgLayout.Format.WorktreeConfig {
		t.Fatalf("Discover(worktreeConfig) = (%+v, %v)", wtCfgLayout, err)
	}
	assertLayoutMatchesGitOracle(t, ctx, oracle, wtAbs, nil, wtCfgLayout)

	// 5. Explicit GIT_DIR (`Resolve` / `DiscoverOptions.GitDir`) parity with native `GIT_DIR`.
	explicitLayout, err := gitdir.Discover(ctx, nestedDir, gitdir.DiscoverOptions{
		GitDir: opt.Of(filepath.Join(stdRepo, ".git")),
	})
	if err != nil {
		t.Fatalf("Discover(explicit GitDir): %v", err)
	}
	assertLayoutMatchesGitOracle(t, ctx, oracle, nestedDir, map[string]string{
		"GIT_DIR": filepath.Join(stdRepo, ".git"),
	}, explicitLayout)

	// 6. Ceiling parity with `GIT_CEILING_DIRECTORIES`.
	if _, _, cErr := oracle.Execute(ctx, testoracle.RunRequest{
		Dir:      nestedDir,
		Args:     []string{"rev-parse", "--git-dir"},
		ExtraEnv: map[string]string{"GIT_CEILING_DIRECTORIES": stdRepo},
	}); cErr == nil {
		t.Fatal("expected native git rev-parse to stop at ceiling")
	}
	if _, err := gitdir.Discover(ctx, nestedDir, gitdir.DiscoverOptions{
		CeilingDirs: []string{stdRepo},
	}); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Discover(ceiling) = %v, want ErrNoRepository", err)
	}
}

func TestOracleRepositoryFormatAndOpenParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-format-versions",
		"REQ-repository-directory-format-v0",
		"REQ-repository-directory-format-v1",
		"REQ-repository-directory-format-hash",
		"REQ-repository-directory-format-refs",
		"REQ-repository-directory-ref-environment",
		"REQ-repository-directory-open-success",
		"REQ-repository-directory-native-leftovers",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
			t.Run(format.String()+"_"+backend.String(), func(t *testing.T) {
				t.Parallel()
				oracle := testoracle.NewHarness(t)
				repoDir := filepath.Join(t.TempDir(), "repo")
				oracle.Run(ctx, filepath.Dir(repoDir), "init",
					"--object-format="+format.String(),
					"--ref-format="+backend.String(),
					repoDir,
				)
				writeOracleFile(t, repoDir, "hello.txt", []byte("oracle-open\n"), 0o644)
				oracle.Run(ctx, repoDir, "add", "hello.txt")
				oracle.Run(ctx, repoDir, "commit", "-m", "c1")

				headHex := strings.TrimSpace(string(oracle.Run(ctx, repoDir, "rev-parse", "HEAD")))
				wantID, err := object.ParseID(format, headHex)
				if err != nil {
					t.Fatal(err)
				}

				// Plant native leftovers in .git (`index.lock`, `gc.pid`, `COMMIT_EDITMSG`).
				dotGit := filepath.Join(repoDir, ".git")
				writeOracleFile(t, dotGit, "index.lock", []byte("stale"), 0o644)
				writeOracleFile(t, dotGit, "gc.pid", []byte("12345 localhost"), 0o644)
				writeOracleFile(t, dotGit, "COMMIT_EDITMSG", []byte("msg\n"), 0o644)

				layout, err := gitdir.Discover(ctx, repoDir, gitdir.DefaultDiscoverOptions())
				if err != nil {
					t.Fatalf("Discover: %v", err)
				}
				repo, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				defer func() { _ = gitdir.Close(repo) }()

				if repo.Format() != format {
					t.Fatalf("repo.Format() = %v, want %v", repo.Format(), format)
				}
				headVal, err := repo.References().Lookup(ctx, reference.MustNewName("HEAD"))
				if err != nil || !headVal.IsSymbolic() {
					t.Fatalf("HEAD = (%v, %v)", headVal, err)
				}
				branchVal, err := repo.References().Lookup(ctx, headVal.Target())
				if err != nil || branchVal.TargetID() != wantID {
					t.Fatalf("branch %s = (%v, %v), want %s", headVal.Target(), branchVal, err, wantID)
				}
				commitObj, err := repo.Objects().Object(ctx, wantID)
				if err != nil || commitObj.Kind() != object.KindCommit {
					t.Fatalf("Objects().Object(HEAD) = (%v, %v)", commitObj, err)
				}
			})
		}
	}

	// External refStorage URI payload initialized by the pinned Git oracle via GIT_REFERENCE_BACKEND and opened by gitdir.Open!
	oracle := testoracle.NewHarness(t)
	extRoot := t.TempDir()
	extRepo := filepath.Join(extRoot, "repo")
	extPayload := filepath.Join(extRoot, "ext-reftable")
	if err := os.MkdirAll(extPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	uri := "reftable://" + extPayload
	if _, _, err := oracle.Execute(ctx, testoracle.RunRequest{
		Dir:      extRoot,
		Args:     []string{"init", extRepo},
		ExtraEnv: map[string]string{"GIT_REFERENCE_BACKEND": uri},
	}); err != nil {
		t.Fatalf("git init with GIT_REFERENCE_BACKEND=%s: %v", uri, err)
	}

	opts := gitdir.DefaultOpenOptions()
	opts.URLPolicy = urlpolicy.AllowAll()
	opts.TreeSupplier = gitdir.OSTreeSupplier(fsio.SharedPerm{})
	opts.RefBackend = gitdir.RefBackendReftable
	opts.RefStoragePayload = opt.Of(extPayload)
	opts.RefStorageOrigin = urlpolicy.Origin{
		Kind:   urlpolicy.OriginEnvironment,
		Source: "GIT_REFERENCE_BACKEND",
		Key:    "GIT_REFERENCE_BACKEND",
	}
	extOpened, err := gitdir.Open(ctx, filepath.Join(extRepo, ".git"), opts)
	if err != nil {
		t.Fatalf("gitdir.Open(GIT_REFERENCE_BACKEND=%s): %v", uri, err)
	}
	_ = gitdir.Close(extOpened)
}

func TestOracleWorktreeRegistryAndPruneInquiryParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-registry",
		"REQ-repository-directory-main-registration",
		"REQ-repository-directory-worktree-lock",
		"REQ-repository-directory-prune-inquiry",
		"REQ-repository-directory-prune-native-count",
		"REQ-worktree-directory-list",
		"REQ-worktree-directory-list-reachability",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	oracle := testoracle.NewHarness(t)

	root := t.TempDir()
	mainDir := filepath.Join(root, "main")
	oracle.Run(ctx, root, "init", mainDir)
	writeOracleFile(t, mainDir, "f.txt", []byte("v1\n"), 0o644)
	oracle.Run(ctx, mainDir, "add", "f.txt")
	oracle.Run(ctx, mainDir, "commit", "-m", "c1")

	wtKeep := filepath.Join(root, "wt-keep")
	wtLockedGone := filepath.Join(root, "wt-locked-gone")
	wtPrunable := filepath.Join(root, "wt-prunable")

	oracle.Run(ctx, mainDir, "worktree", "add", "-b", "b-keep", wtKeep)
	oracle.Run(ctx, mainDir, "worktree", "add", "--lock", "--reason", "pinned reason", "-b", "b-locked", wtLockedGone)
	oracle.Run(ctx, mainDir, "worktree", "add", "-b", "b-prunable", wtPrunable)

	if err := os.RemoveAll(wtLockedGone); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(wtPrunable); err != nil {
		t.Fatal(err)
	}

	porcelainOut := string(oracle.Run(ctx, mainDir, "worktree", "list", "--porcelain"))
	dryStdout, dryStderr, err := oracle.Execute(ctx, testoracle.RunRequest{
		Dir:  mainDir,
		Args: []string{"worktree", "prune", "--dry-run", "--verbose"},
	})
	if err != nil {
		t.Fatalf("git worktree prune --dry-run: %v", err)
	}
	dryRunOut := string(dryStderr) + string(dryStdout)

	layout, err := gitdir.Discover(ctx, mainDir, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	reg, ok := gitdir.RegistryOf(repo)
	if !ok {
		t.Fatal("RegistryOf returned false")
	}

	regs, err := reg.ListRegistrations(ctx)
	if err != nil {
		t.Fatalf("ListRegistrations: %v", err)
	}
	if len(regs) != 4 {
		t.Fatalf("len(regs) = %d, want 4; porcelain:\n%s", len(regs), porcelainOut)
	}
	for _, r := range regs {
		if !strings.Contains(porcelainOut, "worktree "+r.WorktreePath) {
			t.Fatalf("WorktreePath %q missing from git worktree list --porcelain:\n%s", r.WorktreePath, porcelainOut)
		}
	}

	inq, err := reg.InquirePrune(ctx, gitdir.MaxPruneCutoff())
	if err != nil {
		t.Fatalf("InquirePrune: %v", err)
	}
	if len(inq.Eligible) != 1 || inq.Eligible[0].ID != "wt-prunable" {
		t.Fatalf("Eligible = %+v, want [wt-prunable]", inq.Eligible)
	}
	if len(inq.NativeCandidates) != 1 || inq.NativeCandidates[0].ID != "wt-prunable" {
		t.Fatalf("NativeCandidates = %+v, want [wt-prunable] (native dry-run: %q)", inq.NativeCandidates, dryRunOut)
	}
	if !strings.Contains(dryRunOut, "Removing worktrees/wt-prunable") || strings.Contains(dryRunOut, "wt-locked-gone") {
		t.Fatalf("unexpected native git worktree prune --dry-run output: %q", dryRunOut)
	}
}

func TestOracleInitConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-native-files",
		"REQ-repository-directory-create-directories",
		"REQ-repository-directory-create-ref-payload",
		"REQ-repository-directory-create-ref-stubs",
		"REQ-repository-directory-create-head",
		"REQ-repository-directory-create-table",
		"REQ-repository-directory-create-dummies",
		"REQ-repository-directory-create-config",
		"REQ-repository-directory-create-bare",
		"REQ-repository-directory-create-alternates",
		"REQ-repository-directory-create-adoption",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	type initMode struct {
		name            string
		bare            bool
		separate        bool
		externalPayload bool
	}
	modes := []initMode{
		{name: "bare", bare: true},
		{name: "inplace", bare: false},
		{name: "separate", bare: false, separate: true},
		{name: "ext_payload", bare: false, externalPayload: true},
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
			for _, mode := range modes {
				t.Run(fmt.Sprintf("%s_%s_%s", format, backend, mode.name), func(t *testing.T) {
					t.Parallel()
					oracle := testoracle.NewHarness(t)
					root := realTempDir(t)
					targetDir := filepath.Join(root, "repo")

					opts := gitdir.DefaultInitOptions()
					opts.Bare = mode.bare
					opts.Format = format
					opts.RefBackend = backend
					opts.InitialBranch = reference.MustNewName("refs/heads/trunk")
					if mode.separate {
						opts.SeparateGitDir = filepath.Join(root, "sep.git")
					}
					if mode.externalPayload {
						opts.RefStoragePayload = opt.Of(filepath.Join(root, "ext-refs"))
						opts.Open.URLPolicy = urlpolicy.AllowAll()
						opts.Open.TreeSupplier = gitdir.OSTreeSupplier(fsio.SharedPerm{})
					}

					repo, err := gitdir.Init(ctx, targetDir, opts)
					if err != nil {
						t.Fatalf("gitdir.Init: %v", err)
					}
					layout, ok := gitdir.LayoutOf(repo)
					if !ok {
						_ = gitdir.Close(repo)
						t.Fatal("LayoutOf returned false")
					}
					_ = gitdir.Close(repo)

					assertLayoutMatchesGitOracle(t, ctx, oracle, targetDir, nil, layout)

					gotObjFmt := oracle.RunTrimmed(ctx, targetDir, "rev-parse", "--show-object-format")
					if gotObjFmt != format.String() {
						t.Fatalf("git rev-parse --show-object-format = %q, want %q", gotObjFmt, format.String())
					}
					gotRefFmt := oracle.RunTrimmed(ctx, targetDir, "rev-parse", "--show-ref-format")
					if gotRefFmt != backend.String() {
						t.Fatalf("git rev-parse --show-ref-format = %q, want %q", gotRefFmt, backend.String())
					}
					gotSym := oracle.RunTrimmed(ctx, targetDir, "symbolic-ref", "HEAD")
					if gotSym != "refs/heads/trunk" {
						t.Fatalf("git symbolic-ref HEAD = %q, want refs/heads/trunk", gotSym)
					}
					cfgOut := oracle.RunTrimmed(ctx, targetDir, "config", "--list", "--local")
					if !strings.Contains(cfgOut, "core.bare="+fmt.Sprintf("%v", mode.bare)) {
						t.Fatalf("git config --list --local missing core.bare=%v:\n%s", mode.bare, cfgOut)
					}
					oracle.Run(ctx, targetDir, "fsck", "--full")

					if !mode.bare {
						if statusOut := oracle.RunTrimmed(ctx, targetDir, "status", "--porcelain"); statusOut != "" {
							t.Fatalf("git status --porcelain on empty worktree = %q, want empty", statusOut)
						}
						writeOracleFile(t, targetDir, "hello.txt", []byte("written by pinned git\n"), 0o644)
						oracle.Run(ctx, targetDir, "add", "hello.txt")
						oracle.Run(ctx, targetDir, "commit", "-m", "initial from native git")
						oracle.Run(ctx, targetDir, "fsck", "--full")

						wantCommitHex := oracle.RunTrimmed(ctx, targetDir, "rev-parse", "HEAD")
						dLayout, err := gitdir.Discover(ctx, targetDir, gitdir.DefaultDiscoverOptions())
						if err != nil {
							t.Fatalf("Discover after native commit: %v", err)
						}
						reopened, err := dLayout.Open(ctx, opts.Open)
						if err != nil {
							t.Fatalf("Open after native commit: %v", err)
						}
						trunkVal, err := reopened.References().Lookup(ctx, reference.MustNewName("refs/heads/trunk"))
						_ = gitdir.Close(reopened)
						if err != nil || trunkVal.TargetID().String() != wantCommitHex {
							t.Fatalf("reopened refs/heads/trunk = (%v, %v), want %s", trunkVal, err, wantCommitHex)
						}
					}
				})
			}
		}
	}

	// Adoption (hard-link & copy) + Alternates interoperation with the pinned Git oracle!
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		for _, linkMode := range []gitdir.HardLinkMode{gitdir.HardLinkNever, gitdir.HardLinkFallback, gitdir.HardLinkRequire} {
			t.Run(fmt.Sprintf("adoption_%s_hardlink_%s", format, linkMode), func(t *testing.T) {
				t.Parallel()
				oracle := testoracle.NewHarness(t)
				root := t.TempDir()

				altDir := filepath.Join(root, "alt.git")
				oracle.Run(ctx, root, "init", "--bare", "--object-format="+format.String(), altDir)
				altHex := strings.TrimSpace(string(oracle.RunStdin(ctx, altDir, []byte("from-oracle-alt\n"), "hash-object", "-w", "--stdin")))
				altID, err := object.ParseID(format, altHex)
				if err != nil {
					t.Fatal(err)
				}

				srcDir := filepath.Join(root, "src")
				oracle.Run(ctx, root, "init", "--object-format="+format.String(), srcDir)
				writeOracleFile(t, srcDir, "a.txt", []byte("pack-me\n"), 0o644)
				oracle.Run(ctx, srcDir, "add", "a.txt")
				oracle.Run(ctx, srcDir, "commit", "-m", "packed commit")
				oracle.Run(ctx, srcDir, "repack", "-a", "-d", "--write-midx")
				writeOracleFile(t, srcDir, "b.txt", []byte("loose-commit\n"), 0o644)
				oracle.Run(ctx, srcDir, "add", "b.txt")
				oracle.Run(ctx, srcDir, "commit", "-m", "loose commit")
				srcHeadHex := oracle.RunTrimmed(ctx, srcDir, "rev-parse", "HEAD")
				srcHeadID, err := object.ParseID(format, srcHeadHex)
				if err != nil {
					t.Fatal(err)
				}

				dstDir := filepath.Join(root, "adopted.git")
				opts := gitdir.DefaultInitOptions()
				opts.Bare = true
				opts.Format = format
				opts.Alternates = []string{filepath.Join(altDir, "objects")}
				opts.Adoption = gitdir.AdoptionOptions{
					SourceDir:    srcDir,
					HardLinkMode: linkMode,
				}
				opts.InitialRefs = []reference.Update{
					{
						Name: reference.MustNewName("refs/heads/master"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(srcHeadID),
					},
					{
						Name: reference.MustNewName("refs/tags/alt-blob"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(altID),
					},
				}

				adoptedRepo, err := gitdir.Init(ctx, dstDir, opts)
				if err != nil {
					t.Fatalf("gitdir.Init(adoption): %v", err)
				}
				_ = gitdir.Close(adoptedRepo)

				oracle.Run(ctx, dstDir, "fsck", "--full")
				if gotHead := oracle.RunTrimmed(ctx, dstDir, "rev-parse", "HEAD"); gotHead != srcHeadHex {
					t.Fatalf("git rev-parse HEAD = %q, want %q", gotHead, srcHeadHex)
				}
				if gotAlt := string(oracle.Run(ctx, dstDir, "cat-file", "-p", "refs/tags/alt-blob")); gotAlt != "from-oracle-alt\n" {
					t.Fatalf("git cat-file -p refs/tags/alt-blob = %q, want %q", gotAlt, "from-oracle-alt\n")
				}
			})
		}
	}
}

func copyOracleDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, rErr := filepath.Rel(src, path)
		if rErr != nil {
			return rErr
		}
		target := filepath.Join(dst, rel)
		info, iErr := d.Info()
		if iErr != nil {
			return iErr
		}
		if d.Type()&fs.ModeSymlink != 0 {
			link, lErr := os.Readlink(path)
			if lErr != nil {
				return lErr
			}
			return os.Symlink(link, target)
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		data, dErr := os.ReadFile(path)
		if dErr != nil {
			return dErr
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copyOracleDir(%s -> %s): %v", src, dst, err)
	}
}

func seedRichMigrationRepo(t *testing.T, ctx context.Context, oracle *testoracle.Harness, repoDir string, format object.Format, startBackend gitdir.RefBackend) {
	t.Helper()
	oracle.Run(ctx, filepath.Dir(repoDir), "init",
		"--initial-branch=main",
		"--object-format="+format.String(),
		"--ref-format="+startBackend.String(),
		repoDir,
	)
	writeOracleFile(t, repoDir, "file.txt", []byte("one\n"), 0o644)
	oracle.Run(ctx, repoDir, "add", "file.txt")
	oracle.Run(ctx, repoDir, "commit", "-m", "commit one")
	oracle.Run(ctx, repoDir, "tag", "v1")
	oracle.Run(ctx, repoDir, "tag", "-a", "-m", "annotated v1", "v1-ann")

	writeOracleFile(t, repoDir, "file.txt", []byte("two\n"), 0o644)
	oracle.Run(ctx, repoDir, "add", "file.txt")
	oracle.Run(ctx, repoDir, "commit", "-m", "commit two")

	// Pack existing refs (if files backend) and then create additional loose refs and a symref.
	oracle.Run(ctx, repoDir, "pack-refs", "--all")
	oracle.Run(ctx, repoDir, "branch", "loose-branch", "HEAD~1")
	oracle.Run(ctx, repoDir, "symbolic-ref", "refs/heads/sym-alias", "refs/heads/main")
}

func TestOracleMigrateRefFormatConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-migrate-refused",
		"REQ-repository-directory-migrate-dry-run",
		"REQ-repository-directory-migrate-switch",
		"REQ-repository-directory-migrate-guarantee",
		"REQ-repository-directory-migrate-outcomes",
		"REQ-repository-directory-migrate-live",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		for _, startBackend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
			targetBackend := gitdir.RefBackendReftable
			if startBackend == gitdir.RefBackendReftable {
				targetBackend = gitdir.RefBackendFiles
			}

			t.Run(fmt.Sprintf("%s_%s_to_%s", format, startBackend, targetBackend), func(t *testing.T) {
				t.Parallel()
				oracle := testoracle.NewHarness(t)
				root := realTempDir(t)

				seedDir := filepath.Join(root, "seed")
				seedRichMigrationRepo(t, ctx, oracle, seedDir, format, startBackend)

				// 1. Dry-run parity (`DryRun: true` vs `git refs migrate --dry-run`).
				dryGitDir := filepath.Join(root, "dry-git")
				dryLibDir := filepath.Join(root, "dry-lib")
				copyOracleDir(t, seedDir, dryGitDir)
				copyOracleDir(t, seedDir, dryLibDir)

				oracle.Run(ctx, dryGitDir, "refs", "migrate", "--dry-run", "--ref-format="+targetBackend.String())

				dryRepo, err := gitdir.Open(ctx, filepath.Join(dryLibDir, ".git"), gitdir.DefaultOpenOptions())
				if err != nil {
					t.Fatalf("Open dryLibDir: %v", err)
				}
				dryOpts := gitdir.DefaultMigrateRefFormatOptions()
				dryOpts.DryRun = true
				dryRes, err := gitdir.MigrateRefFormat(ctx, dryRepo, targetBackend, dryOpts)
				_ = gitdir.Close(dryRepo)
				if err != nil {
					t.Fatalf("MigrateRefFormat(DryRun): %v", err)
				}
				if dryRes.Migrated || !slices.Equal(dryRes.CompletedPhases, []string{"copy"}) {
					t.Fatalf("unexpected dry-run result: %+v", dryRes)
				}
				baseName := filepath.Base(dryRes.StagingDir)
				if !strings.HasPrefix(baseName, "ref_migration.") || len(strings.TrimPrefix(baseName, "ref_migration.")) != 6 {
					t.Fatalf("dry-run staging directory %q must be ref_migration.<6 chars>", baseName)
				}
				if st, sErr := os.Stat(dryRes.StagingDir); sErr != nil || !st.IsDir() {
					t.Fatalf("expected dry-run staging directory %q to remain on disk: %v", dryRes.StagingDir, sErr)
				}
				if gotFmt := oracle.RunTrimmed(ctx, dryLibDir, "rev-parse", "--show-ref-format"); gotFmt != startBackend.String() {
					t.Fatalf("dry-run changed active ref format to %q, want %q", gotFmt, startBackend)
				}
				oracle.Run(ctx, dryLibDir, "fsck", "--full")
				wantDryRefs := oracle.RunTrimmed(ctx, dryGitDir, "for-each-ref", "--include-root-refs", "--format=%(refname) %(objectname) %(*objectname) %(symref)")
				gotDryRefs := oracle.RunTrimmed(ctx, dryLibDir, "for-each-ref", "--include-root-refs", "--format=%(refname) %(objectname) %(*objectname) %(symref)")
				if gotDryRefs != wantDryRefs {
					t.Fatalf("for-each-ref after dry-run mismatch:\ngot:\n%s\nwant:\n%s", gotDryRefs, wantDryRefs)
				}

				// 2. Full migration preserving reflogs + round-trip back to startBackend, plus live handle update.
				migGitDir := filepath.Join(root, "mig-git")
				migLibDir := filepath.Join(root, "mig-lib")
				copyOracleDir(t, seedDir, migGitDir)
				copyOracleDir(t, seedDir, migLibDir)

				oracle.Run(ctx, migGitDir, "refs", "migrate", "--ref-format="+targetBackend.String())

				migRepo, err := gitdir.Open(ctx, filepath.Join(migLibDir, ".git"), gitdir.DefaultOpenOptions())
				if err != nil {
					t.Fatalf("Open migLibDir: %v", err)
				}
				migRes, err := gitdir.MigrateRefFormat(ctx, migRepo, targetBackend, gitdir.DefaultMigrateRefFormatOptions())
				if err != nil {
					_ = gitdir.Close(migRepo)
					t.Fatalf("MigrateRefFormat(%s -> %s): %v", startBackend, targetBackend, err)
				}
				if !migRes.Migrated || !slices.Equal(migRes.CompletedPhases, []string{"copy", "remove-old-store", "move-new-store", "update-config"}) {
					_ = gitdir.Close(migRepo)
					t.Fatalf("unexpected migration result: %+v", migRes)
				}

				if gotFmt := oracle.RunTrimmed(ctx, migLibDir, "rev-parse", "--show-ref-format"); gotFmt != targetBackend.String() {
					_ = gitdir.Close(migRepo)
					t.Fatalf("migrated ref format = %q, want %q", gotFmt, targetBackend)
				}
				oracle.Run(ctx, migLibDir, "fsck", "--full")

				for _, cmdArgs := range [][]string{
					{"for-each-ref", "--include-root-refs", "--format=%(refname) %(objectname) %(*objectname) %(symref)"},
					{"reflog", "show", "--format=%gd %H %gs", "HEAD"},
					{"reflog", "show", "--format=%gd %H %gs", "refs/heads/main"},
				} {
					wantOut := oracle.RunTrimmed(ctx, migGitDir, cmdArgs...)
					gotOut := oracle.RunTrimmed(ctx, migLibDir, cmdArgs...)
					if gotOut != wantOut {
						_ = gitdir.Close(migRepo)
						t.Fatalf("git %v mismatch after migration:\ngot:\n%s\nwant:\n%s", cmdArgs, gotOut, wantOut)
					}
				}

				// Verify the already-open migRepo handle stays live on the migrated format!
				mainVal, err := migRepo.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
				if err != nil {
					_ = gitdir.Close(migRepo)
					t.Fatalf("Lookup(refs/heads/main) on live migrated handle: %v", err)
				}
				if _, err := migRepo.References().Update(ctx, reference.Batch{
					Updates: []reference.Update{
						{
							Name: reference.MustNewName("refs/heads/post-migrate"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(mainVal.TargetID()),
						},
					},
				}); err != nil {
					_ = gitdir.Close(migRepo)
					t.Fatalf("Update on live migrated handle: %v", err)
				}
				if gotPost := oracle.RunTrimmed(ctx, migLibDir, "rev-parse", "refs/heads/post-migrate"); gotPost != mainVal.TargetID().String() {
					_ = gitdir.Close(migRepo)
					t.Fatalf("native rev-parse refs/heads/post-migrate = %q, want %s", gotPost, mainVal.TargetID())
				}

				// Round-trip back to startBackend on the same live handle!
				if _, err := gitdir.MigrateRefFormat(ctx, migRepo, startBackend, gitdir.DefaultMigrateRefFormatOptions()); err != nil {
					_ = gitdir.Close(migRepo)
					t.Fatalf("round-trip MigrateRefFormat(%s -> %s): %v", targetBackend, startBackend, err)
				}
				_ = gitdir.Close(migRepo)
				if gotFmt := oracle.RunTrimmed(ctx, migLibDir, "rev-parse", "--show-ref-format"); gotFmt != startBackend.String() {
					t.Fatalf("round-trip ref format = %q, want %q", gotFmt, startBackend)
				}
				oracle.Run(ctx, migLibDir, "fsck", "--full")

				// 3. DropHistory (`DropHistory: true` vs `git refs migrate --no-reflog`).
				dropGitDir := filepath.Join(root, "drop-git")
				dropLibDir := filepath.Join(root, "drop-lib")
				copyOracleDir(t, seedDir, dropGitDir)
				copyOracleDir(t, seedDir, dropLibDir)

				oracle.Run(ctx, dropGitDir, "refs", "migrate", "--no-reflog", "--ref-format="+targetBackend.String())

				dropRepo, err := gitdir.Open(ctx, filepath.Join(dropLibDir, ".git"), gitdir.DefaultOpenOptions())
				if err != nil {
					t.Fatalf("Open dropLibDir: %v", err)
				}
				dropOpts := gitdir.DefaultMigrateRefFormatOptions()
				dropOpts.DropHistory = true
				if _, err := gitdir.MigrateRefFormat(ctx, dropRepo, targetBackend, dropOpts); err != nil {
					_ = gitdir.Close(dropRepo)
					t.Fatalf("MigrateRefFormat(DropHistory): %v", err)
				}
				_ = gitdir.Close(dropRepo)

				oracle.Run(ctx, dropLibDir, "fsck", "--full")
				wantDropRefs := oracle.RunTrimmed(ctx, dropGitDir, "for-each-ref", "--include-root-refs", "--format=%(refname) %(objectname) %(*objectname) %(symref)")
				gotDropRefs := oracle.RunTrimmed(ctx, dropLibDir, "for-each-ref", "--include-root-refs", "--format=%(refname) %(objectname) %(*objectname) %(symref)")
				if gotDropRefs != wantDropRefs {
					t.Fatalf("DropHistory for-each-ref mismatch:\ngot:\n%s\nwant:\n%s", gotDropRefs, wantDropRefs)
				}
				gitLogOut, _, gitLogErr := oracle.Execute(ctx, testoracle.RunRequest{
					Dir:  dropGitDir,
					Args: []string{"reflog", "exists", "refs/heads/main"},
				})
				libLogOut, _, libLogErr := oracle.Execute(ctx, testoracle.RunRequest{
					Dir:  dropLibDir,
					Args: []string{"reflog", "exists", "refs/heads/main"},
				})
				if (gitLogErr == nil) != (libLogErr == nil) || string(gitLogOut) != string(libLogOut) {
					t.Fatalf("reflog exists mismatch after DropHistory: git=(%q, %v) lib=(%q, %v)", gitLogOut, gitLogErr, libLogOut, libLogErr)
				}

				// 4. Linked-worktree refusal parity with `git refs migrate`.
				wtMain := filepath.Join(root, "wt-main")
				wtLinked := filepath.Join(root, "wt-linked")
				copyOracleDir(t, seedDir, wtMain)
				oracle.Run(ctx, wtMain, "worktree", "add", "-b", "wt-branch", wtLinked)

				if _, _, wtGitErr := oracle.Execute(ctx, testoracle.RunRequest{
					Dir:  wtMain,
					Args: []string{"refs", "migrate", "--ref-format=" + targetBackend.String()},
				}); wtGitErr == nil {
					t.Fatal("expected native git refs migrate to refuse repository with linked worktree")
				}

				wtRepo, err := gitdir.Open(ctx, filepath.Join(wtMain, ".git"), gitdir.DefaultOpenOptions())
				if err != nil {
					t.Fatalf("Open wtMain: %v", err)
				}
				_, wtMigErr := gitdir.MigrateRefFormat(ctx, wtRepo, targetBackend, gitdir.DefaultMigrateRefFormatOptions())
				_ = gitdir.Close(wtRepo)
				if !errors.Is(wtMigErr, reference.ErrMigrationRefused) {
					t.Fatalf("MigrateRefFormat with linked worktree = %v, want ErrMigrationRefused", wtMigErr)
				}
			})
		}
	}
}

func TestOracleUpdateServerInfoAndStaticViewConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-info-refs-force",
		"REQ-repository-directory-static-preflight",
		"REQ-repository-directory-static-guarantee",
		"REQ-repository-directory-static-rev-cache",
		"REQ-repository-directory-static-readonly-authority",
		"REQ-repository-directory-static-endings",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			root := realTempDir(t)

			workSrc := filepath.Join(root, "work")
			oracle.Run(ctx, root, "init", "--initial-branch=main", "--object-format="+format.String(), workSrc)

			// Create base & delta-compressible blobs across two commits, branches, symref, and tag chain.
			basePayload := bytes.Repeat([]byte("delta-line-for-static-pack-test\n"), 64)
			modPayload := append(slices.Clone(basePayload), []byte("extra-delta-tail\n")...)
			writeOracleFile(t, workSrc, "blob.txt", basePayload, 0o644)
			oracle.Run(ctx, workSrc, "add", "blob.txt")
			oracle.Run(ctx, workSrc, "commit", "-m", "c1")
			c1Hex := oracle.RunTrimmed(ctx, workSrc, "rev-parse", "HEAD")

			writeOracleFile(t, workSrc, "blob.txt", modPayload, 0o644)
			oracle.Run(ctx, workSrc, "add", "blob.txt")
			oracle.Run(ctx, workSrc, "commit", "-m", "c2")
			c2Hex := oracle.RunTrimmed(ctx, workSrc, "rev-parse", "HEAD")
			c2ID, err := object.ParseID(format, c2Hex)
			if err != nil {
				t.Fatal(err)
			}
			modBlobHex := oracle.RunTrimmed(ctx, workSrc, "rev-parse", "HEAD:blob.txt")
			modBlobID, err := object.ParseID(format, modBlobHex)
			if err != nil {
				t.Fatal(err)
			}

			oracle.Run(ctx, workSrc, "branch", "side", c1Hex)
			oracle.Run(ctx, workSrc, "symbolic-ref", "refs/heads/sym", "refs/heads/main")
			oracle.Run(ctx, workSrc, "tag", "light", c1Hex)
			oracle.Run(ctx, workSrc, "tag", "-a", "-m", "inner tag", "ann-inner", c2Hex)
			oracle.Run(ctx, workSrc, "tag", "-a", "-m", "outer tag", "ann-outer", "refs/tags/ann-inner")

			// Pack delta objects, then add one loose object on top.
			oracle.Run(ctx, workSrc, "repack", "-a", "-d", "--window=10", "--depth=10")
			looseContent := []byte("loose-object-for-static-view\n")
			looseHex := strings.TrimSpace(string(oracle.RunStdin(ctx, workSrc, looseContent, "hash-object", "-w", "--stdin")))
			looseID, err := object.ParseID(format, looseHex)
			if err != nil {
				t.Fatal(err)
			}

			gitBare := filepath.Join(root, "git-bare.git")
			libBare := filepath.Join(root, "lib-bare.git")
			copyOracleDir(t, filepath.Join(workSrc, ".git"), gitBare)
			oracle.Run(ctx, gitBare, "config", "--bool", "core.bare", "true")
			// Clear any stale info files before testing update-server-info from scratch, and plant info/rev-cache.
			_ = os.Remove(filepath.Join(gitBare, "info", "refs"))
			_ = os.Remove(filepath.Join(gitBare, "objects", "info", "packs"))
			writeOracleFile(t, gitBare, "info/rev-cache", []byte("obsolete-rev-cache"), 0o644)
			copyOracleDir(t, gitBare, libBare)

			oracle.Run(ctx, gitBare, "update-server-info")

			openedLib, err := gitdir.Open(ctx, libBare, gitdir.DefaultOpenOptions())
			if err != nil {
				t.Fatalf("Open libBare: %v", err)
			}
			report, err := gitdir.UpdateRepositoryServerInfo(ctx, openedLib, gitdir.ServerInfoOptions{})
			if err != nil {
				_ = gitdir.Close(openedLib)
				t.Fatalf("UpdateRepositoryServerInfo: %v", err)
			}
			if !slices.Equal(report.Written, []string{"info/refs", "objects/info/packs"}) ||
				!slices.Equal(report.Removed, []string{"info/rev-cache"}) {
				_ = gitdir.Close(openedLib)
				t.Fatalf("unexpected first ServerInfoReport: %+v", report)
			}

			// Re-run without Force: must report all three steps Unchanged; with Force: rewrites both files.
			reportNoForce, err := gitdir.UpdateRepositoryServerInfo(ctx, openedLib, gitdir.ServerInfoOptions{Force: false})
			if err != nil || !slices.Equal(reportNoForce.Unchanged, []string{"info/refs", "objects/info/packs", "info/rev-cache"}) {
				_ = gitdir.Close(openedLib)
				t.Fatalf("UpdateRepositoryServerInfo(Force=false) = (%+v, %v)", reportNoForce, err)
			}
			reportForce, err := gitdir.UpdateRepositoryServerInfo(ctx, openedLib, gitdir.ServerInfoOptions{Force: true})
			_ = gitdir.Close(openedLib)
			if err != nil || !slices.Equal(reportForce.Written, []string{"info/refs", "objects/info/packs"}) {
				t.Fatalf("UpdateRepositoryServerInfo(Force=true) = (%+v, %v)", reportForce, err)
			}

			for _, rel := range []string{"info/refs", "objects/info/packs"} {
				wantBytes, err := os.ReadFile(filepath.Join(gitBare, filepath.FromSlash(rel)))
				if err != nil {
					t.Fatalf("read git %s: %v", rel, err)
				}
				gotBytes, err := os.ReadFile(filepath.Join(libBare, filepath.FromSlash(rel)))
				if err != nil {
					t.Fatalf("read lib %s: %v", rel, err)
				}
				if !bytes.Equal(gotBytes, wantBytes) {
					t.Fatalf("%s mismatch vs native git update-server-info:\ngot:\n%s\nwant:\n%s", rel, gotBytes, wantBytes)
				}
			}
			if _, err := os.Lstat(filepath.Join(libBare, "info", "rev-cache")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected info/rev-cache removed in libBare, got err=%v", err)
			}
			if _, err := os.Lstat(filepath.Join(gitBare, "info", "rev-cache")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected info/rev-cache removed in gitBare, got err=%v", err)
			}

			// Open libBare via gitdir.OpenStatic and verify advertised refs, peeled tag chains, HEAD, loose object, and packed delta object!
			roTree, err := filetree.OpenOS(libBare, filetree.OSOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = roTree.Close() }()

			staticOpts := static.DefaultOpenOptions()
			staticOpts.Format = format
			view, err := gitdir.OpenStatic(ctx, roTree, staticOpts)
			if err != nil {
				t.Fatalf("OpenStatic: %v", err)
			}

			headVal, headResolved, hasHead, headUnborn := view.Head()
			if !hasHead || headUnborn || !headVal.IsSymbolic() || headVal.Target() != reference.MustNewName("refs/heads/main") || headResolved != c2ID {
				t.Fatalf("StaticView.Head() = (%v, %s, %v, %v), want (symref refs/heads/main, %s, true, false)", headVal, headResolved, hasHead, headUnborn, c2ID)
			}

			advMap := make(map[reference.Name]static.AdvertisedRef)
			for _, adv := range view.AdvertisedRefs() {
				advMap[adv.Name] = adv
			}
			for _, refName := range []string{
				"refs/heads/main",
				"refs/heads/side",
				"refs/heads/sym",
				"refs/tags/light",
				"refs/tags/ann-inner",
				"refs/tags/ann-outer",
			} {
				if _, ok := advMap[reference.MustNewName(refName)]; !ok {
					t.Fatalf("StaticView missing advertised ref %s; got %v", refName, advMap)
				}
			}
			for _, peeledTag := range []string{"refs/tags/ann-inner", "refs/tags/ann-outer"} {
				peeledID, ok := view.PeeledID(reference.MustNewName(peeledTag))
				if !ok || peeledID != c2ID {
					t.Fatalf("%s peeled = (%v, %s), want (true, %s)", peeledTag, ok, peeledID, c2ID)
				}
			}

			looseObj, err := view.Object(ctx, looseID)
			if err != nil {
				t.Fatalf("StaticView.Object(looseID): %v", err)
			}
			gotLooseBytes, err := object.ReadAll(ctx, looseObj)
			if err != nil || !bytes.Equal(gotLooseBytes, looseContent) {
				t.Fatalf("StaticView loose object = (%q, %v)", gotLooseBytes, err)
			}

			packedObj, err := view.Object(ctx, modBlobID)
			if err != nil {
				t.Fatalf("StaticView.Object(modBlobID): %v", err)
			}
			gotPackedBytes, err := object.ReadAll(ctx, packedObj)
			if err != nil || !bytes.Equal(gotPackedBytes, modPayload) {
				t.Fatalf("StaticView packed delta object mismatch (len=%d, err=%v)", len(gotPackedBytes), err)
			}

			// Unborn HEAD parity: bare repo with unborn HEAD and one tag.
			unbornGit := filepath.Join(root, "unborn-git.git")
			unbornLib := filepath.Join(root, "unborn-lib.git")
			oracle.Run(ctx, root, "init", "--bare", "--initial-branch=unborn-main", "--object-format="+format.String(), unbornGit)
			unbornBlobHex := strings.TrimSpace(string(oracle.RunStdin(ctx, unbornGit, []byte("unborn-tag-blob\n"), "hash-object", "-w", "--stdin")))
			oracle.Run(ctx, unbornGit, "update-ref", "refs/tags/only-tag", unbornBlobHex)
			copyOracleDir(t, unbornGit, unbornLib)

			oracle.Run(ctx, unbornGit, "update-server-info")
			openedUnborn, err := gitdir.Open(ctx, unbornLib, gitdir.DefaultOpenOptions())
			if err != nil {
				t.Fatalf("Open unbornLib: %v", err)
			}
			if _, err := gitdir.UpdateRepositoryServerInfo(ctx, openedUnborn, gitdir.ServerInfoOptions{}); err != nil {
				_ = gitdir.Close(openedUnborn)
				t.Fatalf("UpdateRepositoryServerInfo(unborn): %v", err)
			}
			_ = gitdir.Close(openedUnborn)

			wantUnbornRefs, err := os.ReadFile(filepath.Join(unbornGit, "info", "refs"))
			if err != nil {
				t.Fatal(err)
			}
			gotUnbornRefs, err := os.ReadFile(filepath.Join(unbornLib, "info", "refs"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotUnbornRefs, wantUnbornRefs) {
				t.Fatalf("unborn info/refs mismatch:\ngot:\n%s\nwant:\n%s", gotUnbornRefs, wantUnbornRefs)
			}
			unbornTree, err := filetree.OpenOS(unbornLib, filetree.OSOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unbornTree.Close() }()
			unbornView, err := gitdir.OpenStatic(ctx, unbornTree, staticOpts)
			if err != nil {
				t.Fatalf("OpenStatic(unborn): %v", err)
			}
			uVal, _, uHasHead, uUnborn := unbornView.Head()
			if !uHasHead || !uUnborn || !uVal.IsSymbolic() || uVal.Target() != reference.MustNewName("refs/heads/unborn-main") {
				t.Fatalf("unborn StaticView.Head() = (%v, %v, %v)", uVal, uHasHead, uUnborn)
			}
		})
	}
}

func parseOracleCommitList(t *testing.T, format object.Format, out []byte) []object.ID {
	t.Helper()
	var ids []object.ID
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		id, err := object.ParseID(format, fields[0])
		if err != nil {
			t.Fatalf("parse oracle object ID %q: %v", fields[0], err)
		}
		ids = append(ids, id)
	}
	return ids
}

func TestOracleCommitGraphAndBitmapInteroperation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-one",
		"REQ-bitmap-alternates",
		"REQ-replace-accelerator",
		"REQ-replace-graph-write",
		"REQ-conformance-graph-evidence",
		"REQ-conformance-graph-native-profile",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			root := t.TempDir()

			// 1. Alternate repository with native-written split commit-graph and MIDX bitmap.
			altWork := filepath.Join(root, "alt")
			oracle.Run(ctx, root, "init", "--initial-branch=main", "--object-format="+format.String(), altWork)
			writeOracleFile(t, altWork, "base.txt", []byte("v1\n"), 0o644)
			oracle.Run(ctx, altWork, "add", "base.txt")
			oracle.Run(ctx, altWork, "commit", "-m", "alt-c1")
			c1ID, _ := object.ParseID(format, strings.TrimSpace(string(oracle.Run(ctx, altWork, "rev-parse", "HEAD"))))

			writeOracleFile(t, altWork, "base.txt", []byte("v2\n"), 0o644)
			oracle.Run(ctx, altWork, "add", "base.txt")
			oracle.Run(ctx, altWork, "commit", "-m", "alt-c2")
			c2ID, _ := object.ParseID(format, strings.TrimSpace(string(oracle.Run(ctx, altWork, "rev-parse", "HEAD"))))

			writeOracleFile(t, altWork, "alt-extra.txt", []byte("alt-3\n"), 0o644)
			oracle.Run(ctx, altWork, "add", "alt-extra.txt")
			oracle.Run(ctx, altWork, "commit", "-m", "alt-c3")

			oracle.Run(ctx, altWork, "repack", "-adb", "--write-midx")
			oracle.Run(ctx, altWork, "-c", "commitGraph.generationVersion=2", "commit-graph", "write", "--reachable", "--changed-paths", "--split")

			// 2. Borrower repository pointing at altWork/.git/objects via info/alternates.
			borrowWork := filepath.Join(root, "borrow")
			oracle.Run(ctx, root, "-c", "protocol.file.allow=always", "clone", "--shared", altWork, borrowWork)
			writeOracleFile(t, borrowWork, "mid.txt", []byte("m1\n"), 0o644)
			oracle.Run(ctx, borrowWork, "add", "mid.txt")
			oracle.Run(ctx, borrowWork, "commit", "-m", "borrow-c4")
			c4ID, _ := object.ParseID(format, strings.TrimSpace(string(oracle.Run(ctx, borrowWork, "rev-parse", "HEAD"))))

			writeOracleFile(t, borrowWork, "local-only.txt", []byte("local-tip\n"), 0o644)
			oracle.Run(ctx, borrowWork, "add", "local-only.txt")
			oracle.Run(ctx, borrowWork, "commit", "-m", "borrow-c5")
			c5ID, _ := object.ParseID(format, strings.TrimSpace(string(oracle.Run(ctx, borrowWork, "rev-parse", "HEAD"))))

			borrowObjsDir := filepath.Join(borrowWork, ".git", "objects")
			borrowStore, err := gitdir.OpenObjects(ctx, borrowObjsDir, format, gitdir.DefaultObjectOptions())
			if err != nil {
				t.Fatalf("OpenObjects(borrow): %v", err)
			}

			// Write a local split commit-graph layer extending the alternate's base layer!
			splitRes, err := borrowStore.WriteCommitGraph(ctx, objcommitgraph.WriteOptions{
				Selection:    commitgraph.SelectCommits,
				Commits:      []object.ID{c5ID},
				ChangedPaths: commitgraph.ChangedPathsEnabled,
				Split:        commitgraph.SplitNoMerge,
			})
			if err != nil || splitRes.NoOp {
				_ = borrowStore.Close()
				t.Fatalf("borrowStore.WriteCommitGraph(split): res=%+v err=%v", splitRes, err)
			}
			vRep, err := borrowStore.VerifyCommitGraph(ctx, commitgraph.VerifyOptions{})
			if err != nil || !vRep.Clean() {
				_ = borrowStore.Close()
				t.Fatalf("borrowStore.VerifyCommitGraph: rep=%+v err=%v", vRep, err)
			}
			// Pinned native git verifies the cross-alternate split commit-graph chain written by gitdir!
			oracle.Run(ctx, borrowWork, "-c", "core.commitGraph=true", "commit-graph", "verify")

			// Compare topological & Bloom-pruned commit walks against native git rev-list.
			bC5, _ := borrowStore.Object(ctx, c5ID)
			bC1, _ := borrowStore.Object(ctx, c1ID)
			gotTopo := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
				Starts:   []object.Commit{bC5.(object.Commit)},
				Excludes: []object.Commit{bC1.(object.Commit)},
				Options:  revision.WalkOptions{Order: revision.OrderTopological},
			})
			wantTopo := parseOracleCommitList(t, format, oracle.Run(ctx, borrowWork, "-c", "core.commitGraph=true", "rev-list", "--topo-order", c5ID.String(), "^"+c1ID.String()))
			if !slices.Equal(gotTopo, wantTopo) {
				_ = borrowStore.Close()
				t.Fatalf("topo walk mismatch: got %v, want %v", gotTopo, wantTopo)
			}

			gotPathWalk := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
				Starts:  []object.Commit{bC5.(object.Commit)},
				Options: revision.WalkOptions{PathSelector: exactBloomPathSelector("local-only.txt")},
			})
			wantPathWalk := parseOracleCommitList(t, format, oracle.Run(ctx, borrowWork, "-c", "core.commitGraph=true", "rev-list", c5ID.String(), "--", "local-only.txt"))
			if !slices.Equal(gotPathWalk, wantPathWalk) {
				_ = borrowStore.Close()
				t.Fatalf("Bloom path walk mismatch: got %v, want %v", gotPathWalk, wantPathWalk)
			}

			// Verify borrower discovers alternate's MIDX bitmap (REQ-bitmap-alternates) and matches native bitmap object walk!
			bC2, _ := borrowStore.Object(ctx, c2ID)
			gotAltBMObjs, altBMRep := collectWalkObjectSet(t, ctx, borrowStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{bC5.(object.Commit)},
					Excludes: []object.Commit{bC2.(object.Commit)},
				},
			})
			if !altBMRep.PathsUnavailable {
				_ = borrowStore.Close()
				t.Fatal("expected borrower to bitmap-accelerate via alternate MIDX bitmap")
			}
			wantAltBMObjs := parseOracleCommitList(t, format, oracle.Run(ctx, borrowWork, "-c", "pack.useBitmaps=true", "rev-list", "--use-bitmap-index", "--objects", c5ID.String(), "^"+c2ID.String()))
			object.SortIDs(wantAltBMObjs)
			wantAltBMObjs = slices.Compact(wantAltBMObjs)
			if !slices.Equal(gotAltBMObjs, wantAltBMObjs) {
				_ = borrowStore.Close()
				t.Fatalf("borrower alternate-bitmap object set mismatch:\ngot:  %v\nwant: %v", gotAltBMObjs, wantAltBMObjs)
			}
			_ = borrowStore.Close()

			// Repack borrower locally with pack .bitmap AND MIDX .bitmap via native git, then verify
			// local MIDX bitmap vs DisableMultiPackIndex pack bitmap selection (REQ-bitmap-one).
			oracle.Run(ctx, borrowWork, "repack", "-adb")
			oracle.Run(ctx, borrowWork, "multi-pack-index", "write", "--bitmap")

			localMIDXStore, err := gitdir.OpenObjects(ctx, borrowObjsDir, format, gitdir.DefaultObjectOptions())
			if err != nil {
				t.Fatal(err)
			}
			bmSrcDefault, _ := object.UnwrapAs[bitmap.Source](localMIDXStore)
			famMIDX, err := bmSrcDefault.BitmapFamily(ctx)
			if err != nil || famMIDX == nil || famMIDX.Space().Kind() != bitmap.TargetMIDX {
				_ = localMIDXStore.Close()
				t.Fatalf("expected local TargetMIDX bitmap family, got (%v, %v)", famMIDX, err)
			}
			_ = localMIDXStore.Close()

			noMIDXOpts := gitdir.DefaultObjectOptions()
			noMIDXOpts.DisableMultiPackIndex = true
			localPackStore, err := gitdir.OpenObjects(ctx, borrowObjsDir, format, noMIDXOpts)
			if err != nil {
				t.Fatal(err)
			}
			bmSrcNoMIDX, _ := object.UnwrapAs[bitmap.Source](localPackStore)
			famPack, err := bmSrcNoMIDX.BitmapFamily(ctx)
			if err != nil || famPack == nil || famPack.Space().Kind() != bitmap.TargetPack {
				_ = localPackStore.Close()
				t.Fatalf("expected local TargetPack bitmap family when DisableMultiPackIndex=true, got (%v, %v)", famPack, err)
			}
			pC5, _ := localPackStore.Object(ctx, c5ID)
			pC2, _ := localPackStore.Object(ctx, c2ID)
			gotPackBMObjs, packBMRep := collectWalkObjectSet(t, ctx, localPackStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{pC5.(object.Commit)},
					Excludes: []object.Commit{pC2.(object.Commit)},
				},
			})
			if !packBMRep.PathsUnavailable || !slices.Equal(gotPackBMObjs, wantAltBMObjs) {
				_ = localPackStore.Close()
				t.Fatalf("DisableMultiPackIndex pack-bitmap walk mismatch: rep=%+v got=%v want=%v", packBMRep, gotPackBMObjs, wantAltBMObjs)
			}
			_ = localPackStore.Close()

			// 3. Replacement refs with active commit-graph and bitmaps (REQ-replace-accelerator, REQ-replace-graph-write).
			oracle.Run(ctx, borrowWork, "checkout", "-q", "-b", "repl-side", c2ID.String())
			writeOracleFile(t, borrowWork, "secret-oracle.txt", []byte("replaced-content\n"), 0o644)
			oracle.Run(ctx, borrowWork, "add", "secret-oracle.txt")
			oracle.Run(ctx, borrowWork, "commit", "-m", "replacement-for-c4")
			cReplID, _ := object.ParseID(format, strings.TrimSpace(string(oracle.Run(ctx, borrowWork, "rev-parse", "HEAD"))))
			oracle.Run(ctx, borrowWork, "checkout", "-q", "main")
			oracle.Run(ctx, borrowWork, "branch", "-D", "repl-side")
			oracle.Run(ctx, borrowWork, "replace", c4ID.String(), cReplID.String())

			openOpts := gitdir.DefaultOpenOptions()
			openOpts.EnableReplacements = true
			replRepo, err := gitdir.Open(ctx, filepath.Join(borrowWork, ".git"), openOpts)
			if err != nil {
				t.Fatalf("gitdir.Open(EnableReplacements=true): %v", err)
			}

			// WriteRepositoryCommitGraph succeeds with refs/replace/* present, writes unwrapped parents,
			// and passes native git commit-graph verify!
			cgReplRes, err := gitdir.WriteRepositoryCommitGraph(ctx, replRepo, objcommitgraph.WriteOptions{
				Selection:    commitgraph.SelectReachable,
				ChangedPaths: commitgraph.ChangedPathsEnabled,
			})
			if err != nil || cgReplRes.NoOp {
				_ = gitdir.Close(replRepo)
				t.Fatalf("WriteRepositoryCommitGraph(replRepo): res=%+v err=%v", cgReplRes, err)
			}
			oracle.Run(ctx, borrowWork, "-c", "core.commitGraph=true", "commit-graph", "verify")

			rC5, err := replRepo.Objects().Object(ctx, c5ID)
			if err != nil {
				_ = gitdir.Close(replRepo)
				t.Fatal(err)
			}
			gotReplCommits := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
				Starts: []object.Commit{rC5.(object.Commit)},
			})
			wantReplCommits := parseOracleCommitList(t, format, oracle.Run(ctx, borrowWork,
				"-c", "core.commitGraph=true",
				"-c", "core.useReplaceRefs=true",
				"rev-list", c5ID.String(),
			))
			if !slices.Equal(gotReplCommits, wantReplCommits) {
				_ = gitdir.Close(replRepo)
				t.Fatalf("replacement commit walk mismatch: got %v, want %v", gotReplCommits, wantReplCommits)
			}

			gotReplPath := collectWalkCommitIDs(t, ctx, revision.WalkDefinition{
				Starts:  []object.Commit{rC5.(object.Commit)},
				Options: revision.WalkOptions{PathSelector: exactBloomPathSelector("secret-oracle.txt")},
			})
			wantReplPath := parseOracleCommitList(t, format, oracle.Run(ctx, borrowWork,
				"-c", "core.commitGraph=true",
				"-c", "core.useReplaceRefs=true",
				"rev-list", c5ID.String(), "--", "secret-oracle.txt",
			))
			if !slices.Equal(gotReplPath, wantReplPath) {
				_ = gitdir.Close(replRepo)
				t.Fatalf("replacement Bloom path walk mismatch: got %v, want %v", gotReplPath, wantReplPath)
			}

			gotReplObjs, replObjRep := collectWalkObjectSet(t, ctx, replRepo.Objects(), revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{rC5.(object.Commit)}},
			})
			if replObjRep.PathsUnavailable {
				_ = gitdir.Close(replRepo)
				t.Fatal("expected bitmap bypass when replacements are active")
			}
			wantReplObjs := parseOracleCommitList(t, format, oracle.Run(ctx, borrowWork,
				"-c", "pack.useBitmaps=true",
				"-c", "core.useReplaceRefs=true",
				"rev-list", "--objects", c5ID.String(),
			))
			object.SortIDs(wantReplObjs)
			wantReplObjs = slices.Compact(wantReplObjs)
			if !slices.Equal(gotReplObjs, wantReplObjs) {
				_ = gitdir.Close(replRepo)
				t.Fatalf("replacement object walk mismatch:\ngot:  %v\nwant: %v", gotReplObjs, wantReplObjs)
			}
			_ = gitdir.Close(replRepo)

			// 4. Native cache-trusting profile (TrustNativeChecksum) vs default TrustVerified on a 34-bit truncated timestamp.
			truncBare := filepath.Join(root, "trunc.git")
			oracle.Run(ctx, root, "init", "--bare", "--object-format="+format.String(), truncBare)
			truncObjsDir := filepath.Join(truncBare, "objects")
			truncWriter, err := gitdir.OpenObjects(ctx, truncObjsDir, format, gitdir.DefaultObjectOptions())
			if err != nil {
				t.Fatal(err)
			}
			const fullLargeSec = (int64(1) << 34) + 900
			cTrunc := persistTestCommit(t, ctx, truncWriter, fullLargeSec, nil, map[string]string{"ts.txt": "overflow\n"}, "large-ts\n")
			truncGraphBytes := buildTruncatedSingleCommitGraphBytes(t, ctx, format, cTrunc)
			_ = truncWriter.Close()
			writeOracleFile(t, truncObjsDir, "info/commit-graph", truncGraphBytes, 0o444)
			if _, _, vErr := oracle.Execute(ctx, testoracle.RunRequest{
				Dir:  truncBare,
				Args: []string{"-c", "core.commitGraph=true", "commit-graph", "verify"},
			}); vErr == nil {
				t.Fatal("expected native commit-graph verify to flag 34-bit truncated committer timestamp mismatch")
			}
			oracleCachedTS := strings.Fields(strings.TrimSpace(string(oracle.Run(ctx, truncBare, "-c", "core.commitGraph=true", "rev-list", "--timestamp", "-1", cTrunc.ID().String()))))
			if len(oracleCachedTS) < 2 || oracleCachedTS[0] != "900" {
				t.Fatalf("expected native cache-trusting rev-list --timestamp = 900, got %v", oracleCachedTS)
			}
			oracleRawTS := strings.Fields(strings.TrimSpace(string(oracle.Run(ctx, truncBare, "-c", "core.commitGraph=false", "rev-list", "--timestamp", "-1", cTrunc.ID().String()))))
			if len(oracleRawTS) < 2 || oracleRawTS[0] != fmt.Sprintf("%d", fullLargeSec) {
				t.Fatalf("expected native unaccelerated rev-list --timestamp = %d, got %v", fullLargeSec, oracleRawTS)
			}

			nativeProfileStore, err := gitdir.OpenObjects(ctx, truncObjsDir, format, gitdir.DefaultObjectOptions())
			if err != nil {
				t.Fatal(err)
			}
			gaNative, _ := object.UnwrapAs[revision.GraphAccelerator](nativeProfileStore)
			if ts, ok, err := gaNative.CommitterTime(ctx, cTrunc.ID()); err != nil || !ok || ts != 900 {
				_ = nativeProfileStore.Close()
				t.Fatalf("TrustNativeChecksum CommitterTime = (%d, %v, %v), want (900, true, nil)", ts, ok, err)
			}
			_ = nativeProfileStore.Close()

			verifiedProfileOpts := gitdir.DefaultObjectOptions()
			verifiedProfileOpts.CommitGraph.Trust = commitgraph.TrustVerified
			verifiedProfileStore, err := gitdir.OpenObjects(ctx, truncObjsDir, format, verifiedProfileOpts)
			if err != nil {
				t.Fatal(err)
			}
			gaVerified, _ := object.UnwrapAs[revision.GraphAccelerator](verifiedProfileStore)
			if ts, ok, err := gaVerified.CommitterTime(ctx, cTrunc.ID()); err != nil || !ok || ts != fullLargeSec {
				_ = verifiedProfileStore.Close()
				t.Fatalf("TrustVerified CommitterTime = (%d, %v, %v), want (%d, true, nil)", ts, ok, err, fullLargeSec)
			}
			_ = verifiedProfileStore.Close()
		})
	}
}

func TestOracleOperationStateWriteAndLinkedWorktreeIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-location",
		"REQ-merge-state-operation-lock",
		"REQ-merge-state-native-publish",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			root := t.TempDir()
			mainWork := filepath.Join(root, "main")
			linkedWork := filepath.Join(root, "linked")

			oracle.Run(ctx, root, "init", "--initial-branch=main", "--object-format="+format.String(), mainWork)
			writeOracleFile(t, mainWork, "base.txt", []byte("base\n"), 0o644)
			oracle.Run(ctx, mainWork, "add", "base.txt")
			oracle.Run(ctx, mainWork, "commit", "-m", "base")
			c1Hex := strings.TrimSpace(string(oracle.Run(ctx, mainWork, "rev-parse", "HEAD")))
			c1ID, err := object.ParseID(format, c1Hex)
			if err != nil {
				t.Fatal(err)
			}

			oracle.Run(ctx, mainWork, "branch", "side")
			writeOracleFile(t, mainWork, "side.txt", []byte("side\n"), 0o644)
			oracle.Run(ctx, mainWork, "add", "side.txt")
			oracle.Run(ctx, mainWork, "commit", "-m", "side-change")
			c2Hex := strings.TrimSpace(string(oracle.Run(ctx, mainWork, "rev-parse", "HEAD")))
			c2ID, err := object.ParseID(format, c2Hex)
			if err != nil {
				t.Fatal(err)
			}

			oracle.Run(ctx, mainWork, "worktree", "add", linkedWork, "side")

			// Open repository via gitdir and write native merge state ONLY into the linked worktree.
			repo, err := gitdir.Open(ctx, filepath.Join(mainWork, ".git"), gitdir.DefaultOpenOptions())
			if err != nil {
				t.Fatalf("gitdir.Open: %v", err)
			}
			defer func() { _ = gitdir.Close(repo) }()

			reg, ok := gitdir.RegistryOf(repo)
			if !ok {
				t.Fatal("expected Registry")
			}
			linkedWTs, err := reg.LinkedWorktrees(ctx)
			if err != nil || len(linkedWTs) != 1 {
				t.Fatalf("LinkedWorktrees = (%v, %v)", linkedWTs, err)
			}
			linkedGitDir := filepath.Join(mainWork, ".git", "worktrees", linkedWTs[0].ID())
			sd, err := gitdir.OpenStateDir(ctx, linkedGitDir, gitdir.DefaultWritableStateTreeOptions())
			if err != nil {
				t.Fatalf("OpenStateDir: %v", err)
			}
			defer func() { _ = sd.Close() }()

			if err := statefiles.WriteMergeState(ctx, sd, linkedWTs[0].References(), statefiles.MergeState{
				Heads:    []object.ID{c2ID},
				OrigHead: c1ID,
				Message:  []byte("Merge main into side\n"),
			}, statefiles.WriteOptions{Format: format}); err != nil {
				t.Fatalf("WriteMergeState: %v", err)
			}

			// Native git status in linkedWork recognizes active merge, while mainWork stays idle,
			// and native git merge --abort cleans up our written state cleanly!
			linkedStatus := string(oracle.Run(ctx, linkedWork, "status"))
			if !strings.Contains(linkedStatus, "All conflicts fixed but you are still merging") {
				t.Fatalf("expected native git status in linked worktree to see active merge, got:\n%s", linkedStatus)
			}
			mainStatus := string(oracle.Run(ctx, mainWork, "status"))
			if strings.Contains(mainStatus, "merging") {
				t.Fatalf("expected main worktree to remain idle, got:\n%s", mainStatus)
			}
			oracle.Run(ctx, linkedWork, "merge", "--abort")

			afterSummary, err := linkedWTs[0].OperationState(ctx)
			if err != nil {
				t.Fatalf("OperationState after native merge --abort: %v", err)
			}
			if afterSummary.InProgress() {
				t.Fatalf("expected idle linked worktree after native merge --abort, got %+v", afterSummary)
			}
		})
	}
}

func TestWriteFetchHeadNativeGitOracleParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-fetch-head-file",
		"REQ-remote-fetch-head-format",
	)
	_ = testoracle.RequireGit(t)

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
				AuthorName:     "Fetch Head Oracle",
				AuthorEmail:    "fh@example.com",
				AuthorDate:     "1700000200 +0000",
				CommitterName:  "Fetch Head Oracle",
				CommitterEmail: "fh@example.com",
				CommitterDate:  "1700000200 +0000",
			}))

			srcDir := filepath.Join(t.TempDir(), "remote.git")
			workSrc := filepath.Join(t.TempDir(), "work-src")
			if err := os.MkdirAll(workSrc, 0o755); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workSrc, "init", "--initial-branch=main", "--object-format="+format.String())
			if err := os.WriteFile(filepath.Join(workSrc, "a.txt"), []byte("hello\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workSrc, "add", "a.txt")
			oracle.Run(ctx, workSrc, "commit", "-m", "c1")
			mainHex := oracle.RunTrimmed(ctx, workSrc, "rev-parse", "refs/heads/main")
			mainID, err := object.ParseID(format, mainHex)
			if err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workSrc, "checkout", "-b", "dev")
			if err := os.WriteFile(filepath.Join(workSrc, "b.txt"), []byte("dev\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workSrc, "add", "b.txt")
			oracle.Run(ctx, workSrc, "commit", "-m", "c2")
			devHex := oracle.RunTrimmed(ctx, workSrc, "rev-parse", "refs/heads/dev")
			devID, err := object.ParseID(format, devHex)
			if err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workSrc, "tag", "-a", "-m", "rel", "v1.0")
			tagHex := oracle.RunTrimmed(ctx, workSrc, "rev-parse", "refs/tags/v1.0")
			tagID, err := object.ParseID(format, tagHex)
			if err != nil {
				t.Fatal(err)
			}
			allowFile := map[string]string{"GIT_ALLOW_PROTOCOL": "file"}
			oracle.RunWith(ctx, testoracle.RunRequest{
				ExtraEnv: allowFile,
				Args:     []string{"clone", "--bare", workSrc, srcDir},
			})

			dstDir := filepath.Join(t.TempDir(), "dst")
			if err := os.MkdirAll(dstDir, 0o755); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, dstDir, "init", "--initial-branch=main", "--object-format="+format.String())
			oracle.Run(ctx, dstDir, "remote", "add", "origin", srcDir)
			oracle.Run(ctx, dstDir, "config", "branch.main.remote", "origin")
			oracle.Run(ctx, dstDir, "config", "branch.main.merge", "refs/heads/main")
			oracle.RunWith(ctx, testoracle.RunRequest{
				Dir:      dstDir,
				ExtraEnv: allowFile,
				Args:     []string{"fetch", "origin"},
			})

			nativeBytes, err := os.ReadFile(filepath.Join(dstDir, ".git", "FETCH_HEAD"))
			if err != nil {
				t.Fatalf("read native FETCH_HEAD: %v", err)
			}

			ourGitDir := t.TempDir()
			if err := gitdir.WriteFetchHead(ctx, ourGitDir, []transport.FetchHeadRecord{
				{ID: devID, ForMerge: false, SourceName: "refs/heads/dev", RemoteURL: srcDir},
				{ID: mainID, ForMerge: true, SourceName: "refs/heads/main", RemoteURL: srcDir},
				{ID: tagID, ForMerge: false, SourceName: "refs/tags/v1.0", RemoteURL: srcDir},
			}, gitdir.DefaultWriteFetchHeadOptions()); err != nil {
				t.Fatalf("WriteFetchHead: %v", err)
			}
			ourBytes, err := os.ReadFile(filepath.Join(ourGitDir, "FETCH_HEAD"))
			if err != nil {
				t.Fatalf("read our FETCH_HEAD: %v", err)
			}
			if !bytes.Equal(ourBytes, nativeBytes) {
				t.Fatalf("FETCH_HEAD mismatch:\ngot:\n%s\nwant:\n%s", string(ourBytes), string(nativeBytes))
			}

			// Verify `--append` parity:
			oracle.RunWith(ctx, testoracle.RunRequest{
				Dir:      dstDir,
				ExtraEnv: allowFile,
				Args:     []string{"fetch", "--append", srcDir, "HEAD"},
			})
			nativeAppended, err := os.ReadFile(filepath.Join(dstDir, ".git", "FETCH_HEAD"))
			if err != nil {
				t.Fatal(err)
			}
			headHex := oracle.RunTrimmed(ctx, srcDir, "rev-parse", "HEAD")
			headID, err := object.ParseID(format, headHex)
			if err != nil {
				t.Fatal(err)
			}
			appOpts := gitdir.DefaultWriteFetchHeadOptions()
			appOpts.Mode = gitdir.FetchHeadAppend
			if err := gitdir.WriteFetchHead(ctx, ourGitDir, []transport.FetchHeadRecord{
				{ID: headID, ForMerge: true, SourceName: "HEAD", RemoteURL: srcDir},
			}, appOpts); err != nil {
				t.Fatalf("WriteFetchHead(append): %v", err)
			}
			ourAppended, err := os.ReadFile(filepath.Join(ourGitDir, "FETCH_HEAD"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(ourAppended, nativeAppended) {
				t.Fatalf("FETCH_HEAD --append mismatch:\ngot:\n%s\nwant:\n%s", string(ourAppended), string(nativeAppended))
			}
		})
	}
}

func TestWorktreeRegistryGitOracleInteroperation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-native-read",
		"REQ-worktree-directory-native-write",
		"REQ-repository-directory-ref-worktree-stubs",
		"REQ-repository-directory-ref-lifecycle",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		t.Run(backend.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repoDir := filepath.Join(root, "repo")
			if err := os.MkdirAll(repoDir, 0o755); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, repoDir, "init", "--initial-branch=main", "--ref-format="+backend.String())
			writeOracleFile(t, repoDir, "README.md", []byte("hello worktree\n"), 0o644)
			oracle.Run(ctx, repoDir, "add", "README.md")
			oracle.Run(ctx, repoDir, "commit", "-m", "initial")
			oracle.Run(ctx, repoDir, "branch", "feat")
			oracle.Run(ctx, repoDir, "branch", "lock-br")
			headHex := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
			headID, err := object.ParseID(object.SHA1, headHex)
			if err != nil {
				t.Fatal(err)
			}

			repo, err := gitdir.Open(ctx, filepath.Join(repoDir, ".git"), gitdir.DefaultOpenOptions())
			if err != nil {
				t.Fatalf("gitdir.Open: %v", err)
			}
			defer func() { _ = gitdir.Close(repo) }()
			reg, ok := gitdir.RegistryOf(repo)
			if !ok {
				t.Fatal("RegistryOf returned false")
			}

			// Direction A: gitdir.Registry writes -> pinned Git CLI reads & mutates (`REQ-worktree-directory-native-read`).
			wtSym := filepath.Join(root, "wt-sym")
			if _, _, err := reg.Add(ctx, gitdir.AddOptions{
				Path:   wtSym,
				Branch: reference.MustNewName("refs/heads/feat"),
			}); err != nil {
				t.Fatalf("reg.Add(wt-sym): %v", err)
			}
			wtDet := filepath.Join(root, "wt-det")
			if _, _, err := reg.Add(ctx, gitdir.AddOptions{
				Path:          wtDet,
				Commit:        headID,
				RelativePaths: true,
			}); err != nil {
				t.Fatalf("reg.Add(wt-det relative): %v", err)
			}
			wtLock := filepath.Join(root, "wt-lock")
			if _, _, err := reg.Add(ctx, gitdir.AddOptions{
				Path:       wtLock,
				Branch:     reference.MustNewName("refs/heads/lock-br"),
				Lock:       true,
				LockReason: "usb-drive",
			}); err != nil {
				t.Fatalf("reg.Add(wt-lock): %v", err)
			}
			wtGone := filepath.Join(root, "wt-gone")
			if _, _, err := reg.Add(ctx, gitdir.AddOptions{
				Path:   wtGone,
				Commit: headID,
			}); err != nil {
				t.Fatalf("reg.Add(wt-gone): %v", err)
			}
			if err := os.RemoveAll(wtGone); err != nil {
				t.Fatal(err)
			}

			porcelainOut := oracle.RunTrimmed(ctx, repoDir, "worktree", "list", "--porcelain")
			for _, wantLine := range []string{
				"worktree " + wtSym,
				"branch refs/heads/feat",
				"worktree " + wtDet,
				"detached",
				"worktree " + wtLock,
				"locked usb-drive",
				"worktree " + wtGone,
			} {
				if !strings.Contains(porcelainOut, wantLine) {
					t.Fatalf("native `worktree list --porcelain` missing %q:\n%s", wantLine, porcelainOut)
				}
			}

			// Native git worktree unlock, lock, move, remove (with -f for --no-checkout), and prune!
			oracle.Run(ctx, repoDir, "worktree", "unlock", wtLock)
			oracle.Run(ctx, repoDir, "worktree", "remove", "-f", wtLock)
			oracle.Run(ctx, repoDir, "worktree", "lock", "--reason", "cli-reason", wtSym)
			wtDetMoved := filepath.Join(root, "wt-det-moved")
			oracle.Run(ctx, repoDir, "worktree", "move", wtDet, wtDetMoved)
			oracle.Run(ctx, repoDir, "worktree", "prune", "--expire=now")

			// Direction B: pinned Git CLI writes -> gitdir.Registry reads & mutates (`REQ-worktree-directory-native-write`).
			nativeNoChk := filepath.Join(root, "native-nochk")
			oracle.Run(ctx, repoDir, "worktree", "add", "--no-checkout", "--detach", nativeNoChk, "HEAD")
			nativeRel := filepath.Join(root, "native-rel")
			oracle.Run(ctx, repoDir, "worktree", "add", "--relative-paths", "--lock", "--reason", "", "-b", "native-br", nativeRel, "HEAD")
			oracle.Run(ctx, repoDir, "config", "extensions.worktreeConfig", "true")
			oracle.Run(ctx, nativeRel, "config", "--worktree", "user.name", "NativeWT")

			regs, err := reg.ListRegistrations(ctx)
			if err != nil {
				t.Fatalf("ListRegistrations after native CLI mutations: %v", err)
			}
			byID := make(map[string]gitdir.Registration, len(regs))
			for _, r := range regs {
				if !r.IsMain {
					byID[r.ID] = r
				}
			}
			if _, stillGone := byID["wt-gone"]; stillGone {
				t.Fatalf("expected wt-gone pruned by native git: %+v", regs)
			}
			if rSym, ok := byID["wt-sym"]; !ok || !rSym.Locked || rSym.LockReason != "cli-reason\n" {
				t.Fatalf("unexpected wt-sym after native lock: %+v", rSym)
			}
			if rDet, ok := byID["wt-det"]; !ok || rDet.WorktreePath != wtDetMoved || rDet.Unreachable {
				t.Fatalf("unexpected wt-det after native move: %+v", rDet)
			}
			if rNoChk, ok := byID["native-nochk"]; !ok || rNoChk.Unreachable || !rNoChk.Head.IsDirect() || rNoChk.Head.TargetID() != headID {
				t.Fatalf("unexpected native-nochk registration: %+v", rNoChk)
			}
			if rRel, ok := byID["native-rel"]; !ok || rRel.Unreachable || !rRel.Locked || strings.TrimSuffix(rRel.LockReason, "\n") != "" || rRel.Head.Target().String() != "refs/heads/native-br" {
				t.Fatalf("unexpected native-rel registration: %+v", rRel)
			}

			// Mutate native-created registrations through gitdir.Registry and verify `git fsck --full`!
			if err := reg.Unlock(ctx, worktree.TargetID("native-rel"), gitdir.DefaultLockOptions()); err != nil {
				t.Fatalf("reg.Unlock(native-rel): %v", err)
			}
			nativeRelMoved := filepath.Join(root, "native-rel-moved")
			if _, err := reg.Move(ctx, worktree.TargetID("native-rel"), nativeRelMoved, gitdir.MoveOptions{RelativePaths: true, WaitBound: time.Second}); err != nil {
				t.Fatalf("reg.Move(native-rel): %v", err)
			}
			if err := reg.Remove(ctx, worktree.TargetID("native-nochk"), gitdir.RemoveOptions{Force: true, WaitBound: time.Second}); err != nil {
				t.Fatalf("reg.Remove(native-nochk): %v", err)
			}
			oracle.Run(ctx, repoDir, "fsck", "--full")
		})
	}
}
