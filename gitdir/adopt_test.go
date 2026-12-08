package gitdir

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/multi"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type sourceSnapshot struct {
	entries map[string]fileMetaSnap
}

type fileMetaSnap struct {
	id      fsio.FileIdentity
	size    int64
	modTime time.Time
	raw     []byte
}

func snapshotDirState(t testing.TB, root string) sourceSnapshot {
	t.Helper()
	snap := sourceSnapshot{entries: make(map[string]fileMetaSnap)}
	err := filepath.Walk(root, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, rErr := filepath.Rel(root, p)
		if rErr != nil {
			return rErr
		}
		_, id, lErr := fsio.LstatWithIdentity(p)
		if lErr != nil {
			return lErr
		}
		ms := fileMetaSnap{
			id:      id,
			size:    info.Size(),
			modTime: info.ModTime(),
		}
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			ms.raw = raw
		}
		snap.entries[filepath.ToSlash(rel)] = ms
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotDirState(%s): %v", root, err)
	}
	return snap
}

func assertSnapshotUnchanged(t testing.TB, root string, before sourceSnapshot) {
	t.Helper()
	after := snapshotDirState(t, root)
	if len(after.entries) != len(before.entries) {
		t.Fatalf("source entry count changed: got %d, want %d", len(after.entries), len(before.entries))
	}
	for rel, want := range before.entries {
		got, ok := after.entries[rel]
		if !ok {
			t.Fatalf("source entry %q disappeared", rel)
		}
		if !got.id.SameAs(want.id) || got.size != want.size || !got.modTime.Equal(want.modTime) || !bytes.Equal(got.raw, want.raw) {
			t.Fatalf("source entry %q mutated during adoption: before=(size=%d mtime=%v) after=(size=%d mtime=%v)",
				rel, want.size, want.modTime, got.size, got.modTime)
		}
	}
}

func seedSourceRepoForAdoption(
	t testing.TB,
	dir string,
	format object.Format,
	bare bool,
	separateGit string,
) (repo *repository.Repository, looseID, packedID object.ID, packName string) {
	t.Helper()
	ctx := context.Background()
	opts := DefaultInitOptions()
	opts.Bare = bare
	opts.SeparateGitDir = separateGit
	opts.Format = format

	created, err := Init(ctx, dir, opts)
	if err != nil {
		t.Fatalf("Init source repo: %v", err)
	}

	looseBlob, err := object.NewBlob(ctx, format, object.NewStringContent("adopted-loose-payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := created.Objects().Persist(ctx, looseBlob); err != nil {
		t.Fatalf("Persist looseBlob: %v", err)
	}

	packBlob, err := object.NewBlob(ctx, format, object.NewStringContent("adopted-packed-payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := object.NewEntry("packed.txt", object.ModeRegular, packBlob)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := object.NewTree(ctx, format, []object.Entry{entry})
	if err != nil {
		t.Fatal(err)
	}

	objStore, ok := object.UnwrapAs[*ObjectStore](created.RawObjects())
	if !ok {
		t.Fatal("expected *ObjectStore on source repository")
	}
	if err := objStore.LooseStore().WriteObject(ctx, packBlob.ID(), object.KindBlob, []byte("adopted-packed-payload\n"), time.Time{}); err != nil {
		t.Fatal(err)
	}
	treeBytes, err := object.ReadAll(ctx, tree)
	if err != nil {
		t.Fatal(err)
	}
	if err := objStore.LooseStore().WriteObject(ctx, tree.ID(), object.KindTree, treeBytes, time.Time{}); err != nil {
		t.Fatal(err)
	}
	wRes, err := corepack.Write(ctx, objStore.LooseStore(), []object.ID{packBlob.ID(), tree.ID()}, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("corepack.Write: %v", err)
	}
	_ = objStore.LooseStore().Delete(ctx, packBlob.ID(), tree.ID())

	tFixed := time.Unix(1700050000, 0).UTC()
	pf, err := objStore.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{
		Keep:              true,
		WriteReverseIndex: true,
		ModTime:           tFixed,
		KeepReason:        "adopted-keep",
	})
	if err != nil {
		t.Fatalf("PublishPackBytes: %v", err)
	}
	if _, err := objStore.WriteMIDX(ctx, midx.CandidateWriteOptions{
		WriteReverseIndex: true,
	}); err != nil {
		t.Fatalf("WriteMIDX: %v", err)
	}
	if _, err := objStore.UpdateInfoPacks(ctx, false); err != nil {
		t.Fatalf("UpdateInfoPacks: %v", err)
	}

	// Seed a branch reference in the source repo so we can prove references are NOT imported (`REQ-repository-create-objects`, `REQ-repository-create-source-state`).
	author := object.Identity{Name: "Test", Email: "test@example.com", When: object.RecordedTime{Seconds: 1700050000}}
	commit, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Author:    author,
		Committer: author,
		Message:   object.NewStringContent("source commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := created.Objects().Persist(ctx, commit); err != nil {
		t.Fatal(err)
	}
	if _, err := created.References().Update(WithAllowCheckedOut(ctx), reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/heads/source-only"),
				New:  reference.SetDirect(commit.ID()),
			},
		},
	}); err != nil {
		t.Fatalf("seed source branch: %v", err)
	}

	// Set a distinct historical mtime on the loose object so copy mode proves mtime preservation.
	layout, _ := LayoutOf(created)
	hex := looseBlob.ID().String()
	loosePath := filepath.Join(layout.ObjectsDir, hex[:2], hex[2:])
	if err := os.Chtimes(loosePath, tFixed, tFixed); err != nil {
		t.Fatalf("Chtimes loosePath: %v", err)
	}

	return created, looseBlob.ID(), packBlob.ID(), pf.Name()
}

func WithAllowCheckedOut(ctx context.Context) context.Context {
	return reference.WithAllowCheckedOut(ctx)
}

func TestAdoptionAdmissionTrustFormatAndSymlinkRefusals(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-adoption-admission",
		"REQ-repository-directory-adoption-endings",
		"REQ-repository-create-source-state",
	)

	ctx := context.Background()

	// Inactive when SourceDir == "".
	inherited, err := adoptObjectsIntoStaging(ctx, t.TempDir(), object.SHA1, AdoptionOptions{}, adoptHooks{}, DefaultOpenOptions())
	if err != nil || len(inherited) != 0 {
		t.Fatalf("adoptObjectsIntoStaging(empty SourceDir) = (%v, %v), want (nil, nil)", inherited, err)
	}

	// Cancelled context fails before touching storage.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := adoptObjectsIntoStaging(cancelledCtx, "/never-touched", object.SHA1, AdoptionOptions{SourceDir: "/never-touched"}, adoptHooks{}, DefaultOpenOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("adoptObjectsIntoStaging(cancelled) = %v, want context.Canceled", err)
	}

	// NUL byte in SourceDir fails with ErrInvalidRepositoryInput before touching storage.
	targetNUL := filepath.Join(t.TempDir(), "target-nul")
	optsNUL := DefaultInitOptions()
	optsNUL.Adoption.SourceDir = "bad\x00source"
	if _, err := Init(ctx, targetNUL, optsNUL); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("Init(NUL SourceDir) = %v, want ErrInvalidRepositoryInput", err)
	}
	if _, sErr := os.Lstat(targetNUL); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("targetNUL created on invalid input: %v", sErr)
	}

	// Absent or unrecognized source fails with repository.ErrNoRepository (`REQ-repository-directory-adoption-endings`).
	missingSrc := filepath.Join(t.TempDir(), "missing-src")
	targetMissing := filepath.Join(t.TempDir(), "target-missing")
	optsMissing := DefaultInitOptions()
	optsMissing.Adoption.SourceDir = missingSrc
	if _, err := Init(ctx, targetMissing, optsMissing); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Init(missing source) = %v, want repository.ErrNoRepository", err)
	}

	// Single-level source lookup: a nested worktree subdirectory without `.git` is NOT climbed via ancestor discovery.
	wtSrc := filepath.Join(t.TempDir(), "wt-src")
	srcRepo, _, _, _ := seedSourceRepoForAdoption(t, wtSrc, object.SHA1, false, "")
	_ = Close(srcRepo)
	nestedSubdir := filepath.Join(wtSrc, "sub", "nested")
	if err := os.MkdirAll(nestedSubdir, 0o755); err != nil {
		t.Fatal(err)
	}
	optsNested := DefaultInitOptions()
	optsNested.Adoption.SourceDir = nestedSubdir
	if _, err := Init(ctx, filepath.Join(t.TempDir(), "target-nested"), optsNested); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Init(nested subdir source) = %v, want repository.ErrNoRepository", err)
	}

	// HardLinkMode Valid() and String() coverage + invalid HardLinkMode refusal before ctx.Err().
	for _, tc := range []struct {
		mode  HardLinkMode
		valid bool
		str   string
	}{
		{HardLinkNever, true, "never"},
		{HardLinkFallback, true, "fallback"},
		{HardLinkRequire, true, "require"},
		{HardLinkMode(99), false, "HardLinkMode(99)"},
	} {
		if tc.mode.Valid() != tc.valid || tc.mode.String() != tc.str {
			t.Fatalf("HardLinkMode(%d) = (valid=%v, str=%q), want (%v, %q)", uint8(tc.mode), tc.mode.Valid(), tc.mode.String(), tc.valid, tc.str)
		}
	}
	badModeOpts := DefaultInitOptions()
	badModeOpts.Adoption = AdoptionOptions{
		SourceDir:    nestedSubdir,
		HardLinkMode: HardLinkMode(99),
	}
	if _, err := Init(cancelledCtx, filepath.Join(t.TempDir(), "target-bad-linkmode"), badModeOpts); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("Init(invalid HardLinkMode) = %v, want ErrInvalidRepositoryInput ahead of context.Canceled", err)
	}

	// Single Trust seam: InitOptions.Open.Trust governs adoption BEFORE reading <commonDir>/config!
	untrustedRepoDir := filepath.Join(t.TempDir(), "untrusted.git")
	uRepo, _, _, _ := seedSourceRepoForAdoption(t, untrustedRepoDir, object.SHA1, true, "")
	_ = Close(uRepo)
	// Corrupt config version so reading config before Trust would return ErrUnsupportedFormat instead of untrusted error!
	if err := os.WriteFile(filepath.Join(untrustedRepoDir, "config"), []byte("[core]\n\trepositoryformatversion = 99\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	errOpenUntrusted := errors.New("open trust refused adoption source")
	var gotTrustCand Candidate
	optsTrust := DefaultInitOptions()
	optsTrust.Adoption.SourceDir = untrustedRepoDir
	optsTrust.Open.Trust = func(_ context.Context, cand Candidate) error {
		gotTrustCand = cand
		return errOpenUntrusted
	}
	if _, err := Init(ctx, filepath.Join(t.TempDir(), "target-open-trust"), optsTrust); !errors.Is(err, errOpenUntrusted) {
		t.Fatalf("Init(Open.Trust refusal) = %v, want %v", err, errOpenUntrusted)
	}
	if gotTrustCand.GitDir == "" {
		t.Fatalf("Open.Trust did not receive resolved source Candidate: %+v", gotTrustCand)
	}

	// Format mismatch on an empty repository (zero packs, so only declared format check catches it!):
	// SHA-1 source into SHA-256 target (and SHA-256 source into SHA-1 target) -> *repository.InconsistentPartsError.
	emptySha1Src := filepath.Join(t.TempDir(), "empty-sha1-src.git")
	rEmpty1, err := Init(ctx, emptySha1Src, InitOptions{Bare: true, Format: object.SHA1})
	if err != nil {
		t.Fatal(err)
	}
	_ = Close(rEmpty1)

	optsMismatch := DefaultInitOptions()
	optsMismatch.Format = object.SHA256
	optsMismatch.Adoption.SourceDir = emptySha1Src
	targetMismatch := filepath.Join(t.TempDir(), "target-mismatch.git")
	_, err = Init(ctx, targetMismatch, optsMismatch)
	var incErr *repository.InconsistentPartsError
	if !errors.Is(err, repository.ErrInconsistentParts) || !errors.As(err, &incErr) {
		t.Fatalf("Init(format mismatch) = %v, want *repository.InconsistentPartsError", err)
	}
	if incErr.Part != "adoption" || incErr.ExpectedFormat != object.SHA256 || incErr.ActualFormat != object.SHA1 {
		t.Fatalf("InconsistentPartsError = %+v, want Part=adoption Expected=sha256 Actual=sha1", incErr)
	}
	if _, sErr := os.Lstat(targetMismatch); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("targetMismatch left residue: %v", sErr)
	}

	emptySha256Src := filepath.Join(t.TempDir(), "empty-sha256-src.git")
	rEmpty256, err := Init(ctx, emptySha256Src, InitOptions{Bare: true, Format: object.SHA256})
	if err != nil {
		t.Fatal(err)
	}
	_ = Close(rEmpty256)
	optsMismatchRev := DefaultInitOptions()
	optsMismatchRev.Format = object.SHA1
	optsMismatchRev.Adoption.SourceDir = emptySha256Src
	if _, err := Init(ctx, filepath.Join(t.TempDir(), "target-mismatch-rev.git"), optsMismatchRev); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("Init(sha256->sha1 mismatch) = %v, want ErrInconsistentParts", err)
	}

	// Symlinked <source>/objects root -> ErrInvalidRepositoryInput.
	symObjRepo := filepath.Join(t.TempDir(), "sym-obj.git")
	rSymRoot, _, _, _ := seedSourceRepoForAdoption(t, symObjRepo, object.SHA1, true, "")
	_ = Close(rSymRoot)
	realObjBackup := filepath.Join(t.TempDir(), "real-objects-backup")
	if err := os.Rename(filepath.Join(symObjRepo, "objects"), realObjBackup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realObjBackup, filepath.Join(symObjRepo, "objects")); err != nil {
		t.Fatal(err)
	}
	optsSymRoot := DefaultInitOptions()
	optsSymRoot.Adoption.SourceDir = symObjRepo
	if _, err := Init(ctx, filepath.Join(t.TempDir(), "target-sym-root"), optsSymRoot); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("Init(symlinked objects/) = %v, want ErrInvalidRepositoryInput", err)
	}

	// Symlinked descendant file inside <source>/objects -> ErrInvalidRepositoryInput.
	symLeafRepo := filepath.Join(t.TempDir(), "sym-leaf.git")
	rSymLeaf, _, _, _ := seedSourceRepoForAdoption(t, symLeafRepo, object.SHA1, true, "")
	_ = Close(rSymLeaf)
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(symLeafRepo, "objects", "info", "symlinked")); err != nil {
		t.Fatal(err)
	}
	optsSymLeaf := DefaultInitOptions()
	optsSymLeaf.Adoption.SourceDir = symLeafRepo
	targetSymLeaf := filepath.Join(t.TempDir(), "target-sym-leaf")
	if _, err := Init(ctx, targetSymLeaf, optsSymLeaf); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("Init(symlinked descendant in objects/) = %v, want ErrInvalidRepositoryInput", err)
	}
	if _, sErr := os.Lstat(targetSymLeaf); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("targetSymLeaf left residue: %v", sErr)
	}

	// Non-regular FIFO entry inside <source>/objects -> ErrInvalidRepositoryInput.
	fifoRepo := filepath.Join(t.TempDir(), "fifo-src.git")
	rFifo, _, _, _ := seedSourceRepoForAdoption(t, fifoRepo, object.SHA1, true, "")
	_ = Close(rFifo)
	if mErr := fsio.MakeFIFO(filepath.Join(fifoRepo, "objects", "info", "pipe"), 0o600); mErr == nil {
		optsFifo := DefaultInitOptions()
		optsFifo.Adoption.SourceDir = fifoRepo
		if _, err := Init(ctx, filepath.Join(t.TempDir(), "target-fifo"), optsFifo); !errors.Is(err, ErrInvalidRepositoryInput) {
			t.Fatalf("Init(FIFO in objects/) = %v, want ErrInvalidRepositoryInput", err)
		}
	}
}

func TestAdoptionHardLinkCopyFallbackAlternatesAndSourceImmutability(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-adoption",
		"REQ-repository-directory-adoption-admission",
		"REQ-repository-directory-adoption-endings",
		"REQ-repository-create-objects",
		"REQ-repository-create-source-state",
	)

	ctx := context.Background()
	root := realTempDir(t)

	// Create two alternate stores: one shared between explicit Alternates and source alternates,
	// and one inherited exclusively from source's relative `objects/info/alternates`.
	sharedAltRepoDir := filepath.Join(root, "shared-alt.git")
	sharedAltRepo, err := Init(ctx, sharedAltRepoDir, InitOptions{Bare: true, Format: object.SHA1})
	if err != nil {
		t.Fatal(err)
	}
	sharedAltBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared-alt-blob\n"))
	if err := sharedAltRepo.Objects().Persist(ctx, sharedAltBlob); err != nil {
		t.Fatal(err)
	}
	_ = Close(sharedAltRepo)

	inheritedAltRepoDir := filepath.Join(root, "inherited-alt.git")
	inheritedAltRepo, err := Init(ctx, inheritedAltRepoDir, InitOptions{Bare: true, Format: object.SHA1})
	if err != nil {
		t.Fatal(err)
	}
	inheritedAltBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("inherited-alt-blob\n"))
	if err := inheritedAltRepo.Objects().Persist(ctx, inheritedAltBlob); err != nil {
		t.Fatal(err)
	}
	_ = Close(inheritedAltRepo)

	explicitOnlyAltRepoDir := filepath.Join(root, "explicit-only-alt.git")
	explicitOnlyAltRepo, err := Init(ctx, explicitOnlyAltRepoDir, InitOptions{Bare: true, Format: object.SHA1})
	if err != nil {
		t.Fatal(err)
	}
	explicitAltBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("explicit-alt-blob\n"))
	if err := explicitOnlyAltRepo.Objects().Persist(ctx, explicitAltBlob); err != nil {
		t.Fatal(err)
	}
	_ = Close(explicitOnlyAltRepo)

	// Source repo using SeparateGitDir (.git file) to exercise both worktree-dir and .git-file source forms!
	srcWorktree := filepath.Join(root, "src-wt")
	srcSepGit := filepath.Join(root, "src-sep.git")
	srcRepo, looseID, packedID, packName := seedSourceRepoForAdoption(t, srcWorktree, object.SHA1, false, srcSepGit)
	_ = Close(srcRepo)

	// Write relative + absolute entries into <srcSepGit>/objects/info/alternates.
	relInheritedFromSrcObj, err := filepath.Rel(filepath.Join(srcSepGit, "objects"), filepath.Join(inheritedAltRepoDir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	srcAltBytes := multi.FormatAlternates([]string{
		filepath.Join(sharedAltRepoDir, "objects"),
		relInheritedFromSrcObj,
	})
	if err := os.WriteFile(filepath.Join(srcSepGit, "objects", "info", "alternates"), srcAltBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	hexLoose := looseID.String()
	srcLoosePath := filepath.Join(srcSepGit, "objects", hexLoose[:2], hexLoose[2:])
	srcLooseFI, err := os.Lstat(srcLoosePath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Copy mode (`HardLinkNever`) via worktree source directory:
	// source files/mtimes/link-counts untouched, target files have distinct inodes & preserved mtime,
	// source references NOT imported, and alternates merged in order without duplicates!
	beforeCopySnap := snapshotDirState(t, srcSepGit)

	copyTarget := filepath.Join(root, "copy-target.git")
	copyOpts := DefaultInitOptions()
	copyOpts.Bare = true
	copyOpts.Alternates = []string{
		filepath.Join(explicitOnlyAltRepoDir, "objects"),
		filepath.Join(sharedAltRepoDir, "objects"),
	}
	copyOpts.Adoption = AdoptionOptions{
		SourceDir:    srcWorktree,
		HardLinkMode: HardLinkNever,
	}
	copyRepo, err := Init(ctx, copyTarget, copyOpts)
	if err != nil {
		t.Fatalf("Init(copy adoption): %v", err)
	}
	defer func() { _ = Close(copyRepo) }()

	assertSnapshotUnchanged(t, srcSepGit, beforeCopySnap)

	dstCopyLoosePath := filepath.Join(copyTarget, "objects", hexLoose[:2], hexLoose[2:])
	dstCopyFI, err := os.Lstat(dstCopyLoosePath)
	if err != nil {
		t.Fatalf("Lstat copied loose object: %v", err)
	}
	if os.SameFile(srcLooseFI, dstCopyFI) {
		t.Fatal("HardLinkNever created a hard link instead of copying bytes")
	}
	if !dstCopyFI.ModTime().Equal(srcLooseFI.ModTime()) {
		t.Fatalf("copied loose object mtime = %v, want %v", dstCopyFI.ModTime(), srcLooseFI.ModTime())
	}
	// Companion files (.rev, .keep, multi-pack-index, info/packs) must all be imported.
	for _, rel := range []string{
		filepath.Join("objects", "pack", packName+".pack"),
		filepath.Join("objects", "pack", packName+".idx"),
		filepath.Join("objects", "pack", packName+".rev"),
		filepath.Join("objects", "pack", packName+".keep"),
		filepath.Join("objects", "pack", "multi-pack-index"),
		filepath.Join("objects", "info", "packs"),
	} {
		if _, err := os.Lstat(filepath.Join(copyTarget, rel)); err != nil {
			t.Fatalf("expected adopted file %s: %v", rel, err)
		}
	}

	// Source references must NOT be imported (`REQ-repository-create-objects`).
	if _, err := copyRepo.References().Lookup(ctx, reference.MustNewName("refs/heads/source-only")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("source reference leaked into adopted target: %v", err)
	}

	// Adopted local objects AND explicit + inherited alternate objects must all be readable!
	for _, wantID := range []object.ID{looseID, packedID, explicitAltBlob.ID(), sharedAltBlob.ID(), inheritedAltBlob.ID()} {
		if ok, err := copyRepo.Objects().Has(ctx, wantID); err != nil || !ok {
			t.Fatalf("copyRepo.Objects().Has(%s) = (%v, %v), want (true, nil)", wantID, ok, err)
		}
	}

	// Verify exact alternates order and canonical deduplication:
	// [explicitOnlyAlt, sharedAlt, inheritedAlt] (sharedAlt appears once, in its explicit position!).
	rawTargetAlts, err := os.ReadFile(filepath.Join(copyTarget, "objects", "info", "alternates"))
	if err != nil {
		t.Fatalf("read target objects/info/alternates: %v", err)
	}
	gotAlts := multi.ParseAlternates(rawTargetAlts)
	wantAlts := []string{
		fsio.CanonicalizeBestEffort(filepath.Join(explicitOnlyAltRepoDir, "objects")),
		fsio.CanonicalizeBestEffort(filepath.Join(sharedAltRepoDir, "objects")),
		fsio.CanonicalizeBestEffort(filepath.Join(inheritedAltRepoDir, "objects")),
	}
	if !slices.Equal(gotAlts, wantAlts) {
		t.Fatalf("target alternates = %v, want %v", gotAlts, wantAlts)
	}

	// 2. Hard-link mode (`HardLinkFallback` and `HardLinkRequire`) via direct `.git` file path:
	for _, mode := range []HardLinkMode{HardLinkFallback, HardLinkRequire} {
		linkTarget := filepath.Join(root, fmt.Sprintf("hardlink-%s.git", mode))
		linkOpts := DefaultInitOptions()
		linkOpts.Bare = true
		linkOpts.Adoption = AdoptionOptions{
			SourceDir:    filepath.Join(srcWorktree, ".git"),
			HardLinkMode: mode,
		}
		linkRepo, err := Init(ctx, linkTarget, linkOpts)
		if err != nil {
			t.Fatalf("Init(hard-link adoption %s): %v", mode, err)
		}
		dstLinkLooseFI, err := os.Lstat(filepath.Join(linkTarget, "objects", hexLoose[:2], hexLoose[2:]))
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(srcLooseFI, dstLinkLooseFI) {
			t.Fatalf("HardLinkMode=%s on same filesystem did not hard-link loose object", mode)
		}
		_ = Close(linkRepo)
	}

	// 3. `HardLinkFallback` falls back to byte copy preserving mtime on EXDEV / EPERM / ErrUnsupported,
	// whereas `HardLinkRequire` fails with *StorageFailureError and rolls back cleanly!
	for idx, fbErr := range []error{testErrEXDEV(), testErrEPERM(), errors.ErrUnsupported} {
		fbTarget := filepath.Join(root, fmt.Sprintf("fallback-%d.git", idx))
		fbOpts := DefaultInitOptions()
		fbOpts.Bare = true
		fbOpts.Adoption = AdoptionOptions{
			SourceDir:    srcSepGit,
			HardLinkMode: HardLinkFallback,
		}
		fbRepo, err := initWithHooks(ctx, fbTarget, fbOpts, initHooks{
			adopt: adoptHooks{forceHardLinkErr: fbErr},
		})
		if err != nil {
			t.Fatalf("Init(HardLinkFallback %v): %v", fbErr, err)
		}
		fbFI, err := os.Lstat(filepath.Join(fbTarget, "objects", hexLoose[:2], hexLoose[2:]))
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(srcLooseFI, fbFI) {
			t.Fatalf("expected fallback copy on %v, got hard link", fbErr)
		}
		if !fbFI.ModTime().Equal(srcLooseFI.ModTime()) {
			t.Fatalf("fallback mtime = %v, want %v", fbFI.ModTime(), srcLooseFI.ModTime())
		}
		if ok, err := fbRepo.Objects().Has(ctx, packedID); err != nil || !ok {
			t.Fatalf("fbRepo Has(packedID) = (%v, %v)", ok, err)
		}
		_ = Close(fbRepo)

		reqTarget := filepath.Join(root, fmt.Sprintf("require-fail-%d.git", idx))
		reqOpts := DefaultInitOptions()
		reqOpts.Bare = true
		reqOpts.Adoption = AdoptionOptions{
			SourceDir:    srcSepGit,
			HardLinkMode: HardLinkRequire,
		}
		if _, err := initWithHooks(ctx, reqTarget, reqOpts, initHooks{
			adopt: adoptHooks{forceHardLinkErr: fbErr},
		}); !errors.Is(err, ErrStorageFailure) {
			t.Fatalf("Init(HardLinkRequire %v) = %v, want ErrStorageFailure", fbErr, err)
		}
		if _, sErr := os.Lstat(reqTarget); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("reqTarget left residue: %v", sErr)
		}
	}

	// 4. Non-fallback hard-link I/O error fails even in `HardLinkFallback` with *StorageFailureError and rolls back cleanly:
	eioTarget := filepath.Join(root, "eio-target.git")
	eioOpts := DefaultInitOptions()
	eioOpts.Bare = true
	eioOpts.Adoption = AdoptionOptions{
		SourceDir:    srcSepGit,
		HardLinkMode: HardLinkFallback,
	}
	if _, err := initWithHooks(ctx, eioTarget, eioOpts, initHooks{
		adopt: adoptHooks{forceHardLinkErr: testErrEIO()},
	}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("Init(forceHardLinkErr=EIO) = %v, want ErrStorageFailure", err)
	}
	if _, sErr := os.Lstat(eioTarget); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("eioTarget left residue: %v", sErr)
	}
}

func TestAdoptionMidCopyMutationAndCorruptPackMetadata(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-adoption",
		"REQ-repository-directory-adoption-endings",
	)

	ctx := context.Background()

	// 1. Concurrent source mutation during copy, fallback, and require hard-link modes fails with *StorageFailureError and rolls back!
	for _, linkMode := range []HardLinkMode{HardLinkNever, HardLinkFallback, HardLinkRequire} {
		t.Run(fmt.Sprintf("mutate_hardlink_%s", linkMode), func(t *testing.T) {
			t.Parallel()
			mutSrc := filepath.Join(realTempDir(t), "mut-src.git")
			rSrc, looseID, _, _ := seedSourceRepoForAdoption(t, mutSrc, object.SHA1, true, "")
			_ = Close(rSrc)

			hex := looseID.String()
			loosePath := filepath.Join(mutSrc, "objects", hex[:2], hex[2:])
			mutated := false

			mutTarget := filepath.Join(realTempDir(t), "mut-target.git")
			opts := DefaultInitOptions()
			opts.Bare = true
			opts.Adoption = AdoptionOptions{
				SourceDir:    mutSrc,
				HardLinkMode: linkMode,
			}
			_, err := initWithHooks(ctx, mutTarget, opts, initHooks{
				adopt: adoptHooks{
					afterSourceStat: func(srcPath string) {
						if !mutated && srcPath == loosePath {
							mutated = true
							_ = os.Chmod(srcPath, 0o644)
							f, err := os.OpenFile(srcPath, os.O_WRONLY|os.O_APPEND, 0o644)
							if err == nil {
								_, _ = f.Write([]byte("concurrent-append"))
								_ = f.Close()
							}
						}
					},
				},
			})
			if !errors.Is(err, ErrStorageFailure) {
				t.Fatalf("Init(concurrent source mutation, mode=%s) = %v, want ErrStorageFailure", linkMode, err)
			}
			if _, sErr := os.Lstat(mutTarget); !errors.Is(sErr, os.ErrNotExist) {
				t.Fatalf("mutTarget left residue: %v", sErr)
			}
		})
	}

	// 2. Concurrent mutation of source `objects/info/alternates` fails with *StorageFailureError!
	altMutSrc := filepath.Join(realTempDir(t), "alt-mut-src.git")
	rAltSrc, _, _, _ := seedSourceRepoForAdoption(t, altMutSrc, object.SHA1, true, "")
	_ = Close(rAltSrc)
	altFile := filepath.Join(altMutSrc, "objects", "info", "alternates")
	if err := os.WriteFile(altFile, []byte("/some/path\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	optsAltMut := DefaultInitOptions()
	optsAltMut.Bare = true
	optsAltMut.Adoption = AdoptionOptions{
		SourceDir: altMutSrc,
	}
	if _, err := initWithHooks(ctx, filepath.Join(realTempDir(t), "alt-mut-dst.git"), optsAltMut, initHooks{
		adopt: adoptHooks{
			afterSourceStat: func(srcPath string) {
				if srcPath == altFile {
					_ = os.WriteFile(srcPath, []byte("/changed/concurrently/longer\n"), 0o644)
				}
			},
		},
	}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("Init(concurrent alternates mutation) = %v, want ErrStorageFailure", err)
	}

	// 3. Corrupt pack/index trailer association fails with object.ErrCorrupt and leaves no residue!
	corruptSrc := filepath.Join(t.TempDir(), "corrupt-pack-src.git")
	rCorrupt, _, _, packName := seedSourceRepoForAdoption(t, corruptSrc, object.SHA1, true, "")
	_ = Close(rCorrupt)
	// Remove MIDX so pack->idx validation isolates the corrupted .idx pack-checksum trailer.
	_ = os.Remove(filepath.Join(corruptSrc, "objects", "pack", "multi-pack-index"))
	idxPath := filepath.Join(corruptSrc, "objects", "pack", packName+".idx")
	if err := os.Chmod(idxPath, 0o644); err != nil {
		t.Fatal(err)
	}
	idxBytes, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	// Flip a byte in the pack checksum slot of the .idx trailer (40 bytes from EOF for SHA-1).
	idxBytes[len(idxBytes)-35] ^= 0xff
	if err := os.WriteFile(idxPath, idxBytes, 0o444); err != nil {
		t.Fatal(err)
	}

	corruptTarget := filepath.Join(t.TempDir(), "corrupt-target.git")
	optsCorrupt := DefaultInitOptions()
	optsCorrupt.Bare = true
	optsCorrupt.Adoption = AdoptionOptions{
		SourceDir:    corruptSrc,
		HardLinkMode: HardLinkNever,
	}
	if _, err := Init(ctx, corruptTarget, optsCorrupt); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Init(corrupt pack/idx trailer) = %v, want object.ErrCorrupt", err)
	}
	if _, sErr := os.Lstat(corruptTarget); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("corruptTarget left residue: %v", sErr)
	}

	// 4. Corrupt `multi-pack-index` in source (both with valid packs and with zero packs)
	// fails with *object.CorruptError (`object.ErrCorrupt`) and leaves zero residue!
	corruptMidxSrc := filepath.Join(t.TempDir(), "corrupt-midx-src.git")
	rMidx, _, _, _ := seedSourceRepoForAdoption(t, corruptMidxSrc, object.SHA1, true, "")
	_ = Close(rMidx)
	midxFile := filepath.Join(corruptMidxSrc, "objects", "pack", "multi-pack-index")
	if err := os.Chmod(midxFile, 0o644); err != nil {
		t.Fatal(err)
	}
	midxBytes, err := os.ReadFile(midxFile)
	if err != nil {
		t.Fatal(err)
	}
	midxBytes[len(midxBytes)-1] ^= 0xff
	if err := os.WriteFile(midxFile, midxBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	corruptMidxTarget := filepath.Join(t.TempDir(), "corrupt-midx-target.git")
	optsMidx := DefaultInitOptions()
	optsMidx.Bare = true
	optsMidx.Adoption = AdoptionOptions{
		SourceDir:    corruptMidxSrc,
		HardLinkMode: HardLinkNever,
	}
	_, err = Init(ctx, corruptMidxTarget, optsMidx)
	var objCE *object.CorruptError
	if !errors.Is(err, object.ErrCorrupt) || !errors.As(err, &objCE) {
		t.Fatalf("Init(corrupt MIDX) = %v, want *object.CorruptError", err)
	}
	if _, sErr := os.Lstat(corruptMidxTarget); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("corruptMidxTarget left residue: %v", sErr)
	}

	emptyCorruptMidxSrc := filepath.Join(t.TempDir(), "empty-corrupt-midx-src.git")
	rEmptyMidx, err := Init(ctx, emptyCorruptMidxSrc, InitOptions{Bare: true, Format: object.SHA1})
	if err != nil {
		t.Fatal(err)
	}
	_ = Close(rEmptyMidx)
	if err := os.WriteFile(filepath.Join(emptyCorruptMidxSrc, "objects", "pack", "multi-pack-index"), []byte("corrupt-midx"), 0o644); err != nil {
		t.Fatal(err)
	}
	emptyCorruptMidxDst := filepath.Join(t.TempDir(), "empty-corrupt-midx-dst.git")
	optsEmptyMidx := DefaultInitOptions()
	optsEmptyMidx.Bare = true
	optsEmptyMidx.Adoption = AdoptionOptions{SourceDir: emptyCorruptMidxSrc}
	if _, err := Init(ctx, emptyCorruptMidxDst, optsEmptyMidx); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("Init(empty source with corrupt MIDX) = %v, want object.ErrCorrupt", err)
	}
}

func TestAdoptObjectsPropertyRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-adoption",
		"REQ-repository-create-source-state",
	)
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		root := t.TempDir()

		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		linkMode := rapid.SampledFrom([]HardLinkMode{HardLinkNever, HardLinkFallback, HardLinkRequire}).Draw(rt, "linkMode")
		numLoose := rapid.IntRange(0, 3).Draw(rt, "numLoose")
		hasSharedAlt := rapid.Bool().Draw(rt, "hasSharedAlt")

		srcDir := filepath.Join(root, "src.git")
		srcInit := DefaultInitOptions()
		srcInit.Bare = true
		srcInit.Format = format
		srcRepo, err := Init(ctx, srcDir, srcInit)
		if err != nil {
			rt.Fatalf("Init src: %v", err)
		}

		var wantIDs []object.ID
		var sampleLoosePath string
		for i := range numLoose {
			body := fmt.Sprintf("loose-%d-%s\n", i, rapid.StringMatching(`[a-z0-9]{1,12}`).Draw(rt, "body"))
			b, bErr := object.NewBlob(ctx, format, object.NewStringContent(body))
			if bErr != nil {
				rt.Fatal(bErr)
			}
			if err := srcRepo.Objects().Persist(ctx, b); err != nil {
				rt.Fatal(err)
			}
			wantIDs = append(wantIDs, b.ID())
			if sampleLoosePath == "" {
				hex := b.ID().String()
				sampleLoosePath = filepath.Join(srcDir, "objects", hex[:2], hex[2:])
			}
		}
		_ = Close(srcRepo)

		var explicitAlts []string
		if hasSharedAlt {
			altDir := filepath.Join(root, "alt.git")
			altInit := DefaultInitOptions()
			altInit.Bare = true
			altInit.Format = format
			altRepo, err := Init(ctx, altDir, altInit)
			if err != nil {
				rt.Fatal(err)
			}
			ab, _ := object.NewBlob(ctx, format, object.NewStringContent("alt-prop-blob\n"))
			if err := altRepo.Objects().Persist(ctx, ab); err != nil {
				rt.Fatal(err)
			}
			wantIDs = append(wantIDs, ab.ID())
			_ = Close(altRepo)

			altObjDir := filepath.Join(altDir, "objects")
			// Write relative entry into source alternates and same path into explicit Alternates.
			relAlt, err := filepath.Rel(filepath.Join(srcDir, "objects"), altObjDir)
			if err != nil {
				rt.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcDir, "objects", "info", "alternates"), []byte(relAlt+"\n"), 0o644); err != nil {
				rt.Fatal(err)
			}
			if rapid.Bool().Draw(rt, "duplicateExplicitAlt") {
				explicitAlts = append(explicitAlts, altObjDir)
			}
		}

		beforeSnap := snapshotDirState(t, srcDir)

		dstDir := filepath.Join(root, "dst.git")
		dstOpts := DefaultInitOptions()
		dstOpts.Bare = true
		dstOpts.Format = format
		dstOpts.Alternates = explicitAlts
		dstOpts.Adoption = AdoptionOptions{
			SourceDir:    srcDir,
			HardLinkMode: linkMode,
		}
		dstRepo, err := Init(ctx, dstDir, dstOpts)
		if err != nil {
			rt.Fatalf("Init dst: %v", err)
		}
		defer func() { _ = Close(dstRepo) }()

		assertSnapshotUnchanged(t, srcDir, beforeSnap)

		for _, id := range wantIDs {
			if ok, err := dstRepo.Objects().Has(ctx, id); err != nil || !ok {
				rt.Fatalf("dstRepo missing %s: (%v, %v)", id, ok, err)
			}
		}
		if sampleLoosePath != "" {
			rel, _ := filepath.Rel(srcDir, sampleLoosePath)
			srcFI, err := os.Lstat(sampleLoosePath)
			if err != nil {
				rt.Fatal(err)
			}
			dstFI, err := os.Lstat(filepath.Join(dstDir, rel))
			if err != nil {
				rt.Fatal(err)
			}
			wantSame := linkMode != HardLinkNever
			if gotSame := os.SameFile(srcFI, dstFI); gotSame != wantSame {
				rt.Fatalf("SameFile = %v, want %v (mode=%s)", gotSame, wantSame, linkMode)
			}
		}
		if hasSharedAlt {
			raw, err := os.ReadFile(filepath.Join(dstDir, "objects", "info", "alternates"))
			if err != nil {
				rt.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) != 1 {
				rt.Fatalf("expected deduplicated single alternate line, got %v", lines)
			}
		}
	})
}

func TestDefaultAdoptionOptionsAndChunkedAlternatesStreaming(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if def := DefaultAdoptionOptions(); def != (AdoptionOptions{HardLinkMode: HardLinkNever}) {
		t.Fatalf("DefaultAdoptionOptions() = %+v, want zero inactive AdoptionOptions", def)
	}

	root := realTempDir(t)
	altRepoDir := filepath.Join(root, "alt-repo.git")
	altOpts := DefaultInitOptions()
	altOpts.Bare = true
	altRepo, err := Init(ctx, altRepoDir, altOpts)
	if err != nil {
		t.Fatal(err)
	}
	_ = altRepo.Close()
	altObjectsDir := filepath.Join(altRepoDir, "objects")

	altRepo2Name := `alt repo "quoted".git`
	if runtime.GOOS == "windows" {
		altRepo2Name = "alt repo 'quoted'.git"
	}
	altRepo2Dir := filepath.Join(root, altRepo2Name)
	alt2Opts := DefaultInitOptions()
	alt2Opts.Bare = true
	altRepo2, err := Init(ctx, altRepo2Dir, alt2Opts)
	if err != nil {
		t.Fatal(err)
	}
	_ = altRepo2.Close()
	altObjects2Dir := filepath.Join(altRepo2Dir, "objects")

	srcDir := filepath.Join(root, "src.git")
	srcRepo, _, _, _ := seedSourceRepoForAdoption(t, srcDir, object.SHA1, true, "")
	_ = srcRepo.Close()

	// Build a >96 KiB objects/info/alternates file exercising:
	// 1. Exact CRLF split across the first 32 KiB boundary ('\r' at byte 32767, '\n' at byte 32768),
	// 2. A C-quoted path straddling the second 32 KiB boundary (65536),
	// 3. A >40 KiB '#' comment line, and
	// 4. A trailing alternate entry without a final '\n'.
	var sb strings.Builder
	padLen := 32767 - 1 - len(altObjectsDir) - 1
	sb.WriteByte('#')
	sb.WriteString(strings.Repeat("a", padLen))
	sb.WriteByte('\n')
	sb.WriteString(altObjectsDir)
	sb.WriteString("\r\n") // '\r' lands at index 32767, '\n' at index 32768!
	if sb.Len() != 32769 {
		t.Fatalf("chunk1 CRLF alignment len = %d, want 32769", sb.Len())
	}

	quotedLine := fmt.Sprintf("%q\n", altObjects2Dir)
	pad2Len := 65536 - sb.Len() - 1 - len(quotedLine)/2
	sb.WriteByte('#')
	sb.WriteString(strings.Repeat("b", pad2Len))
	sb.WriteByte('\n')
	sb.WriteString(quotedLine) // straddles byte 65536!

	sb.WriteByte('#')
	sb.WriteString(strings.Repeat("c", 40*1024))
	sb.WriteByte('\n')
	sb.WriteString(altObjectsDir) // trailing entry without final '\n'

	altFile := filepath.Join(srcDir, "objects", "info", "alternates")
	if err := os.WriteFile(altFile, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	dstDir := filepath.Join(root, "dst.git")
	dstInit := DefaultInitOptions()
	dstInit.Bare = true
	dstInit.Adoption = DefaultAdoptionOptions()
	dstInit.Adoption.SourceDir = srcDir
	dstRepo, err := Init(ctx, dstDir, dstInit)
	if err != nil {
		t.Fatalf("Init with chunked alternates adoption: %v", err)
	}
	defer func() { _ = dstRepo.Close() }()

	dstAltBytes, err := os.ReadFile(filepath.Join(dstDir, "objects", "info", "alternates"))
	if err != nil {
		t.Fatal(err)
	}
	gotParsed := multi.ParseAlternates(dstAltBytes)
	wantParsed := []string{altObjectsDir, altObjects2Dir}
	if !slices.Equal(gotParsed, wantParsed) {
		t.Fatalf("adopted alternates = %v, want %v", gotParsed, wantParsed)
	}

	// Post-link Lstat failure on a 0o444 source object unlinks the hard-linked staged file cleanly
	// without leaving staging residue or stripping source 0o444 permissions.
	roSrcDir := filepath.Join(root, "ro-unlink-src.git")
	roSrcRepo, roLooseID, _, _ := seedSourceRepoForAdoption(t, roSrcDir, object.SHA1, true, "")
	_ = roSrcRepo.Close()
	roHex := roLooseID.String()
	roLoosePath := filepath.Join(roSrcDir, "objects", roHex[:2], roHex[2:])
	if err := os.Chmod(roLoosePath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roLoosePath, 0o644) })
	backupLoose, err := os.ReadFile(roLoosePath)
	if err != nil {
		t.Fatal(err)
	}
	roDstDir := filepath.Join(root, "ro-unlink-dst.git")
	roDstInit := DefaultInitOptions()
	roDstInit.Bare = true
	roDstInit.Adoption = AdoptionOptions{
		SourceDir:    roSrcDir,
		HardLinkMode: HardLinkRequire,
	}
	removedOnce := false
	_, err = initWithHooks(ctx, roDstDir, roDstInit, initHooks{
		adopt: adoptHooks{
			afterSourceStat: func(srcPath string) {
				if !removedOnce && srcPath == roLoosePath {
					removedOnce = true
					_, id, _ := fsio.LstatWithIdentity(srcPath)
					_ = fsio.UnlinkOwnedOpenFile(srcPath, nil, id)
				}
			},
		},
	})
	if !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("Init(0o444 source vanished mid-adopt) = %v, want ErrStorageFailure", err)
	}
	if _, stErr := os.Lstat(roDstDir); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("roDstDir left residue after rollback: %v", stErr)
	}
	_ = os.WriteFile(roLoosePath, backupLoose, 0o444)
}
