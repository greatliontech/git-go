package gitdir

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func mustPathIdentity(t testing.TB, p string) fsio.FileIdentity {
	t.Helper()
	id, err := fsio.IdentityOfPathLstat(p)
	if err != nil {
		t.Fatalf("IdentityOfPathLstat(%q): %v", p, err)
	}
	return id
}

func mustOwnedEntry(t testing.TB, p string) OwnedEntry {
	t.Helper()
	fi, id, err := fsio.LstatWithIdentity(p)
	if err != nil {
		t.Fatalf("LstatWithIdentity(%q): %v", p, err)
	}
	isDir := fi.Mode()&os.ModeSymlink == 0 && fi.IsDir()
	entry := OwnedEntry{
		Path:     p,
		Identity: id,
		IsDir:    isDir,
	}
	if !isDir {
		entry.Size = fi.Size()
		entry.ModTime = fi.ModTime()
	}
	return entry
}

func TestCleanupResiduePrecedenceAdmissionAndRefusals(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-container",
		"REQ-repository-directory-create-residue-cleanup",
		"REQ-repository-directory-create-residue-endings",
		"REQ-repository-directory-errors-data",
	)

	// Nil context is caller misuse and must panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context in CleanupResidue")
			}
		}()
		//nolint:staticcheck // intentionally testing nil context panic
		_, _ = CleanupResidue(nil, ResidueSpec{})
	}()

	if spec, ok := ResidueOf(nil); ok || spec != nil {
		t.Fatalf("ResidueOf(nil) = (%v, %v), want (nil, false)", spec, ok)
	}
	if spec, ok := ResidueOf(errors.New("plain")); ok || spec != nil {
		t.Fatalf("ResidueOf(plain) = (%v, %v), want (nil, false)", spec, ok)
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tmp := t.TempDir()
	validDir := filepath.Join(tmp, "valid-stage")
	if err := os.MkdirAll(validDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validID := mustPathIdentity(t, validDir)

	// Initial input validity MUST be checked ahead of cancellation.
	invalidSpecs := []struct {
		name string
		spec ResidueSpec
	}{
		{
			name: "staging_nul",
			spec: ResidueSpec{StagingDir: "/tmp/bad\x00stage", StagingIdentity: validID},
		},
		{
			name: "staging_root",
			spec: ResidueSpec{StagingDir: "/", StagingIdentity: validID},
		},
		{
			name: "staging_dot",
			spec: ResidueSpec{StagingDir: ".", StagingIdentity: validID},
		},
		{
			name: "staging_missing_identity",
			spec: ResidueSpec{StagingDir: validDir},
		},
		{
			name: "final_git_dir_empty",
			spec: ResidueSpec{FinalGitDirs: []string{""}},
		},
		{
			name: "final_git_dir_nul",
			spec: ResidueSpec{FinalGitDirs: []string{"/tmp/bad\x00git"}},
		},
		{
			name: "final_git_dir_dotdot",
			spec: ResidueSpec{FinalGitDirs: []string{".."}},
		},
		{
			name: "owned_empty_path",
			spec: ResidueSpec{OwnedEntries: []OwnedEntry{{Path: "", Identity: validID}}},
		},
		{
			name: "owned_root_path",
			spec: ResidueSpec{OwnedEntries: []OwnedEntry{{Path: "/", Identity: validID, IsDir: true}}},
		},
		{
			name: "owned_missing_identity",
			spec: ResidueSpec{OwnedEntries: []OwnedEntry{{Path: filepath.Join(tmp, "f")}}},
		},
		{
			name: "owned_negative_size",
			spec: ResidueSpec{OwnedEntries: []OwnedEntry{{Path: filepath.Join(tmp, "f"), Identity: validID, Size: -1}}},
		},
	}
	for _, tc := range invalidSpecs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := CleanupResidue(cancelledCtx, tc.spec)
			if !errors.Is(err, ErrCreationCleanupRefused) {
				t.Fatalf("CleanupResidue(%s) = %v, want ErrCreationCleanupRefused ahead of context.Canceled", tc.name, err)
			}
		})
	}

	// Valid spec with raised cancellation returns context.Canceled before touching storage.
	if _, err := CleanupResidue(cancelledCtx, ResidueSpec{
		StagingDir:      validDir,
		StagingIdentity: validID,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("CleanupResidue(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(validDir); err != nil {
		t.Fatalf("validDir removed despite pre-cancelled context: %v", err)
	}

	ctx := context.Background()

	// Staging identity mismatch refuses before deleting any owned entry!
	otherDir := filepath.Join(tmp, "other-dir")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	otherID := mustPathIdentity(t, otherDir)

	canaryOwned := filepath.Join(tmp, "canary.txt")
	if err := os.WriteFile(canaryOwned, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canaryEntry := mustOwnedEntry(t, canaryOwned)

	_, err := CleanupResidue(ctx, ResidueSpec{
		StagingDir:      validDir,
		StagingIdentity: otherID,
		OwnedEntries: []OwnedEntry{
			canaryEntry,
		},
	})
	var ccr *CreationCleanupRefusedError
	if !errors.As(err, &ccr) || ccr.Check != "staging-identity" {
		t.Fatalf("mismatched StagingIdentity = %v, want CreationCleanupRefusedError(staging-identity)", err)
	}
	if _, stErr := os.Lstat(canaryOwned); stErr != nil {
		t.Fatalf("canaryOwned deleted despite staging-identity refusal: %v", stErr)
	}

	// Recognizable repository at FinalGitDirs refuses final-destination cleanup
	// without deleting StagingDir or OwnedEntries!
	bareRepo := filepath.Join(tmp, "published.git")
	setupTestGitDir(t, bareRepo, "")

	_, err = CleanupResidue(ctx, ResidueSpec{
		StagingDir:      validDir,
		StagingIdentity: validID,
		FinalGitDirs:    []string{bareRepo},
		OwnedEntries: []OwnedEntry{
			canaryEntry,
		},
	})
	if !errors.As(err, &ccr) || ccr.Check != "recognizable-repository" {
		t.Fatalf("recognizable FinalGitDirs = %v, want CreationCleanupRefusedError(recognizable-repository)", err)
	}
	if _, stErr := os.Lstat(validDir); stErr != nil {
		t.Fatalf("validDir deleted despite recognizable-repository admission failure: %v", stErr)
	}
	if _, stErr := os.Lstat(canaryOwned); stErr != nil {
		t.Fatalf("canaryOwned deleted despite recognizable-repository admission failure: %v", stErr)
	}

	// Recognizable repository via .git pointer file in OwnedEntries also refuses!
	wtWithLink := filepath.Join(tmp, "wt-linked")
	if err := os.MkdirAll(wtWithLink, 0o755); err != nil {
		t.Fatal(err)
	}
	gitLink := filepath.Join(wtWithLink, ".git")
	if err := os.WriteFile(gitLink, []byte("gitdir: "+bareRepo+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitLinkID := mustPathIdentity(t, gitLink)
	if _, err := CleanupResidue(ctx, ResidueSpec{
		OwnedEntries: []OwnedEntry{{Path: gitLink, Identity: gitLinkID}},
	}); !errors.Is(err, ErrCreationCleanupRefused) {
		t.Fatalf("owned .git pointing to recognized repo = %v, want ErrCreationCleanupRefused", err)
	}

	// Dangling .git pointer file pointing to ABSENT separate git dir IS cleaned up!
	danglingWT := filepath.Join(tmp, "wt-dangling")
	if err := os.MkdirAll(danglingWT, 0o755); err != nil {
		t.Fatal(err)
	}
	danglingLink := filepath.Join(danglingWT, ".git")
	if err := os.WriteFile(danglingLink, []byte("gitdir: "+filepath.Join(tmp, "absent.git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := CleanupResidue(ctx, ResidueSpec{
		FinalGitDirs: []string{danglingWT, filepath.Join(tmp, "absent.git")},
		OwnedEntries: []OwnedEntry{
			mustOwnedEntry(t, danglingWT),
			mustOwnedEntry(t, danglingLink),
		},
	})
	if err != nil {
		t.Fatalf("CleanupResidue(dangling .git) = %v", err)
	}
	if _, stErr := os.Lstat(danglingWT); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("danglingWT still exists after cleanup: %v (rep=%+v)", stErr, rep)
	}

	// Separate private StagingDir cleanup succeeds even when StagingDir holds a
	// completed recognizable repository AND bareRepo is published!
	setupTestGitDir(t, filepath.Join(validDir, "staged.git"), "")
	rep, err = CleanupResidue(ctx, ResidueSpec{
		StagingDir:      validDir,
		StagingIdentity: validID,
	})
	if err != nil {
		t.Fatalf("CleanupResidue(private StagingDir only) = %v", err)
	}
	if !slices.Contains(rep.Removed, validDir) {
		t.Fatalf("Removed = %v, missing %q", rep.Removed, validDir)
	}
	if ok, rErr := IsRecognizedGitDir(bareRepo, "", ""); rErr != nil || !ok {
		t.Fatalf("published bareRepo harmed by private StagingDir cleanup: ok=%v err=%v", ok, rErr)
	}
}

func TestCleanupResidueOwnershipSymlinksDurabilityAndIdempotence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-residue-cleanup",
		"REQ-repository-directory-create-residue-guarantee",
		"REQ-repository-directory-create-residue-endings",
	)

	ctx := context.Background()
	tmp := t.TempDir()

	// Victim directory outside staging and owned destinations to prove symlinks are never followed.
	victimDir := filepath.Join(tmp, "victim")
	victimFile := filepath.Join(victimDir, "precious.txt")
	if err := os.MkdirAll(victimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victimFile, []byte("never-touch\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stageDir := filepath.Join(tmp, ".gitdir-init-stage")
	if err := os.MkdirAll(filepath.Join(stageDir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "sub", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(stageDir, "link-to-victim")); err != nil {
		t.Fatal(err)
	}
	stageID := mustPathIdentity(t, stageDir)

	// Owned directory containing:
	// - ownedRemoveFile (unchanged -> removed)
	// - ownedReplacedFile (replaced with new inode -> preserved!)
	// - unownedUserFile (not in OwnedEntries -> preserved, keeping ownedDir preserved!)
	ownedDir := filepath.Join(tmp, "owned-dest")
	if err := os.MkdirAll(ownedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ownedDirEntry := mustOwnedEntry(t, ownedDir)

	ownedRemoveFile := filepath.Join(ownedDir, "remove-me")
	if err := os.WriteFile(ownedRemoveFile, []byte("owned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ownedRemoveEntry := mustOwnedEntry(t, ownedRemoveFile)

	ownedReplacedFile := filepath.Join(ownedDir, "replaced")
	if err := os.WriteFile(ownedReplacedFile, []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ownedReplacedOrigEntry := mustOwnedEntry(t, ownedReplacedFile)
	// Atomically replace ownedReplacedFile with a new inode!
	replTmp := filepath.Join(ownedDir, "replaced.new")
	if err := os.WriteFile(replTmp, []byte("user-replacement\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replTmp, ownedReplacedFile); err != nil {
		t.Fatal(err)
	}

	// Modify an owned file IN PLACE via os.WriteFile (same inode, changed size)
	// and another IN PLACE with same size but bumped ModTime -> both MUST be preserved!
	ownedInPlaceResized := filepath.Join(ownedDir, "inplace-resized")
	if err := os.WriteFile(ownedInPlaceResized, []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ownedInPlaceResizedEntry := mustOwnedEntry(t, ownedInPlaceResized)
	if err := os.WriteFile(ownedInPlaceResized, []byte("modified-in-place-longer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mustPathIdentity(t, ownedInPlaceResized).SameAs(ownedInPlaceResizedEntry.Identity) {
		t.Fatal("expected os.WriteFile to keep same inode on ownedInPlaceResized")
	}

	ownedInPlaceSameSize := filepath.Join(ownedDir, "inplace-same-size")
	if err := os.WriteFile(ownedInPlaceSameSize, []byte("aaaa\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(ownedInPlaceSameSize, baseTime, baseTime); err != nil {
		t.Fatal(err)
	}
	ownedInPlaceSameSizeEntry := mustOwnedEntry(t, ownedInPlaceSameSize)
	if err := os.WriteFile(ownedInPlaceSameSize, []byte("bbbb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	laterTime := baseTime.Add(2 * time.Second)
	if err := os.Chtimes(ownedInPlaceSameSize, laterTime, laterTime); err != nil {
		t.Fatal(err)
	}
	if !mustPathIdentity(t, ownedInPlaceSameSize).SameAs(ownedInPlaceSameSizeEntry.Identity) {
		t.Fatal("expected os.WriteFile to keep same inode on ownedInPlaceSameSize")
	}

	unownedUserFile := filepath.Join(ownedDir, "user-added.txt")
	if err := os.WriteFile(unownedUserFile, []byte("user\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Owned parent directory replaced by a symlink pointing to victimDir!
	swappedDir := filepath.Join(tmp, "swapped-parent")
	if err := os.MkdirAll(swappedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	swappedChild := filepath.Join(swappedDir, "precious.txt")
	if err := os.WriteFile(swappedChild, []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	swappedDirOrigEntry := mustOwnedEntry(t, swappedDir)
	victimFileEntry := mustOwnedEntry(t, victimFile)
	victimFileEntry.Path = swappedChild
	if err := os.RemoveAll(swappedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, swappedDir); err != nil {
		t.Fatal(err)
	}

	spec := ResidueSpec{
		StagingDir:      stageDir,
		StagingIdentity: stageID,
		OwnedEntries: []OwnedEntry{
			ownedDirEntry,
			ownedRemoveEntry,
			ownedReplacedOrigEntry,
			ownedInPlaceResizedEntry,
			ownedInPlaceSameSizeEntry,
			swappedDirOrigEntry,
			victimFileEntry,
		},
	}

	rep, err := CleanupResidue(ctx, spec)
	if err != nil {
		t.Fatalf("CleanupResidue: %v", err)
	}
	if _, stErr := os.Lstat(stageDir); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("stageDir still exists: %v", stErr)
	}
	if _, stErr := os.Lstat(ownedRemoveFile); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("ownedRemoveFile still exists: %v", stErr)
	}
	if !slices.Contains(rep.Removed, ownedRemoveFile) {
		t.Fatalf("Removed = %v, want %q", rep.Removed, ownedRemoveFile)
	}
	for _, wantPreserved := range []string{
		ownedReplacedFile,
		ownedInPlaceResized,
		ownedInPlaceSameSize,
		ownedDir,
		swappedChild,
		swappedDir,
	} {
		if !slices.Contains(rep.Preserved, wantPreserved) {
			t.Fatalf("Preserved = %v, missing %q", rep.Preserved, wantPreserved)
		}
	}
	if got, rErr := os.ReadFile(ownedInPlaceResized); rErr != nil || string(got) != "modified-in-place-longer\n" {
		t.Fatalf("ownedInPlaceResized = (%q, %v), want preserved modified bytes", got, rErr)
	}
	if got, rErr := os.ReadFile(ownedInPlaceSameSize); rErr != nil || string(got) != "bbbb\n" {
		t.Fatalf("ownedInPlaceSameSize = (%q, %v), want preserved modified bytes", got, rErr)
	}
	if got, rErr := os.ReadFile(victimFile); rErr != nil || string(got) != "never-touch\n" {
		t.Fatalf("victimFile = (%q, %v), want untouched", got, rErr)
	}
	if got, rErr := os.ReadFile(unownedUserFile); rErr != nil || string(got) != "user\n" {
		t.Fatalf("unownedUserFile = (%q, %v), want untouched", got, rErr)
	}

	// Second call with the same spec treats already-absent entries as complete!
	rep2, err := CleanupResidue(ctx, ResidueSpec{
		StagingDir:      stageDir,
		StagingIdentity: stageID,
		OwnedEntries: []OwnedEntry{
			ownedRemoveEntry,
		},
	})
	if err != nil || len(rep2.Removed) != 0 || len(rep2.Failed) != 0 {
		t.Fatalf("idempotent CleanupResidue = (%+v, %v), want empty report and nil err", rep2, err)
	}

	// Post-unlink SyncDir failure reports ErrOutcomeUnknown!
	syncFailFile := filepath.Join(tmp, "sync-fail.txt")
	if err := os.WriteFile(syncFailFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	syncFailEntry := mustOwnedEntry(t, syncFailFile)
	_, err = cleanupResidueWithSync(ctx, ResidueSpec{
		OwnedEntries: []OwnedEntry{syncFailEntry},
	}, func(string) error {
		return errors.New("simulated fsync EIO")
	}, false)
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("post-unlink syncDir failure = %v, want ErrOutcomeUnknown", err)
	}

	// TOCTOU symlink replacement between os.Lstat and fsio.OpenRegularNoFollow (`O_NOFOLLOW` -> ELOOP/EMLINK/EFTYPE)
	// succeeds (`err == nil`), preserves the symlink on disk, and records cleanPath in Report.Preserved!
	toctouDir := filepath.Join(tmp, "toctou-symlink-dir")
	if err := os.MkdirAll(toctouDir, 0o755); err != nil {
		t.Fatal(err)
	}
	toctouFile := filepath.Join(toctouDir, "owned.txt")
	if err := os.WriteFile(toctouFile, []byte("owned-before-swap\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	toctouDirEntry := mustOwnedEntry(t, toctouDir)
	toctouFileEntry := mustOwnedEntry(t, toctouFile)
	toctouSymTmp := filepath.Join(toctouDir, "owned.sym.tmp")
	if err := os.Symlink(victimFile, toctouSymTmp); err != nil {
		t.Fatal(err)
	}
	toctouRep, toctouErr := cleanupResidueWithHooks(ctx, ResidueSpec{
		OwnedEntries: []OwnedEntry{toctouDirEntry, toctouFileEntry},
	}, cleanupHooks{
		afterOwnedEntryLstat: func(path string) {
			if path == toctouFile {
				_ = os.Rename(toctouSymTmp, toctouFile)
			}
		},
	}, false)
	if toctouErr != nil {
		t.Fatalf("cleanupResidueWithHooks(TOCTOU symlink swap) = %v, want nil", toctouErr)
	}
	if len(toctouRep.Failed) != 0 {
		t.Fatalf("TOCTOU symlink swap Failed = %v, want empty", toctouRep.Failed)
	}
	for _, wantPreserved := range []string{toctouFile, toctouDir} {
		if !slices.Contains(toctouRep.Preserved, wantPreserved) {
			t.Fatalf("TOCTOU symlink swap Preserved = %v, missing %q", toctouRep.Preserved, wantPreserved)
		}
	}
	if symFI, sErr := os.Lstat(toctouFile); sErr != nil || symFI.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected preserved symlink at %q, got (%v, %v)", toctouFile, symFI, sErr)
	}
	if got, rErr := os.ReadFile(victimFile); rErr != nil || string(got) != "never-touch\n" {
		t.Fatalf("victimFile after TOCTOU symlink swap = (%q, %v), want untouched", got, rErr)
	}

	// Mid-run cancellation stops between steps after completing the active step's durability.
	midCtx, midCancel := context.WithCancel(ctx)
	step1 := filepath.Join(tmp, "step1.txt")
	step2 := filepath.Join(tmp, "step2.txt")
	for _, p := range []string{step1, step2} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entry1 := mustOwnedEntry(t, step1)
	entry2 := mustOwnedEntry(t, step2)
	syncCalls := 0
	midRep, midErr := cleanupResidueWithSync(midCtx, ResidueSpec{
		OwnedEntries: []OwnedEntry{
			entry2,
			entry1,
		},
	}, func(d string) error {
		syncCalls++
		midCancel()
		return fsio.SyncDir(d)
	}, false)
	if !errors.Is(midErr, context.Canceled) {
		t.Fatalf("mid-run cancel = %v, want context.Canceled", midErr)
	}
	if syncCalls != 1 || len(midRep.Removed) != 1 {
		t.Fatalf("mid-run cancel syncCalls=%d Removed=%v, want 1 completed step", syncCalls, midRep.Removed)
	}

	// Storage permission failure when non-root populates Report.Failed and ErrStorageFailure.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		lockedParent := filepath.Join(tmp, "locked-parent")
		if err := os.MkdirAll(lockedParent, 0o755); err != nil {
			t.Fatal(err)
		}
		stuckFile := filepath.Join(lockedParent, "stuck.txt")
		if err := os.WriteFile(stuckFile, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		stuckEntry := mustOwnedEntry(t, stuckFile)
		lockedParentEntry := mustOwnedEntry(t, lockedParent)
		if err := os.Chmod(lockedParent, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedParent, 0o700) })

		failRep, failErr := CleanupResidue(ctx, ResidueSpec{
			OwnedEntries: []OwnedEntry{
				lockedParentEntry,
				stuckEntry,
			},
		})
		var sf *StorageFailureError
		if !errors.As(failErr, &sf) {
			t.Fatalf("cleanup permission failure = %v, want *StorageFailureError", failErr)
		}
		if !slices.Contains(failRep.Failed, stuckFile) || !slices.Contains(sf.RetainedPaths, stuckFile) {
			t.Fatalf("Failed=%v RetainedPaths=%v, want %q", failRep.Failed, sf.RetainedPaths, stuckFile)
		}
	}
}

func TestCleanupResidueProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-residue-cleanup",
		"REQ-repository-directory-create-residue-guarantee",
	)
	ctx := context.Background()
	baseTmp := t.TempDir()
	var iter int

	rapid.Check(t, func(rt *rapid.T) {
		iter++
		caseRoot := filepath.Join(baseTmp, fmt.Sprintf("case-%d", iter))
		stageDir := filepath.Join(caseRoot, ".gitdir-init-prop")
		destDir := filepath.Join(caseRoot, "dest")
		if err := os.MkdirAll(stageDir, 0o700); err != nil {
			rt.Fatal(err)
		}
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			rt.Fatal(err)
		}
		stageID := mustPathIdentity(t, stageDir)
		destID := mustPathIdentity(t, destDir)

		nStageFiles := rapid.IntRange(0, 4).Draw(rt, "nStageFiles")
		for i := range nStageFiles {
			p := filepath.Join(stageDir, fmt.Sprintf("sub-%d", i%2), fmt.Sprintf("f-%d", i))
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				rt.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("stage"), 0o644); err != nil {
				rt.Fatal(err)
			}
		}

		owned := []OwnedEntry{{Path: destDir, Identity: destID, IsDir: true}}
		var wantRemovedFiles, wantKeptFiles []string

		nOwned := rapid.IntRange(1, 5).Draw(rt, "nOwned")
		for i := range nOwned {
			p := filepath.Join(destDir, fmt.Sprintf("owned-%d", i))
			if err := os.WriteFile(p, []byte("v1"), 0o644); err != nil {
				rt.Fatal(err)
			}
			owned = append(owned, mustOwnedEntry(t, p))
			switch rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("mutation-%d", i)) {
			case 1:
				tmpRepl := p + ".repl"
				if err := os.WriteFile(tmpRepl, []byte("v2"), 0o644); err != nil {
					rt.Fatal(err)
				}
				if err := os.Rename(tmpRepl, p); err != nil {
					rt.Fatal(err)
				}
				wantKeptFiles = append(wantKeptFiles, p)
			case 2:
				if err := os.WriteFile(p, []byte("v2-in-place"), 0o644); err != nil {
					rt.Fatal(err)
				}
				wantKeptFiles = append(wantKeptFiles, p)
			default:
				wantRemovedFiles = append(wantRemovedFiles, p)
			}
		}

		hasUnowned := rapid.Bool().Draw(rt, "hasUnowned")
		if hasUnowned {
			u := filepath.Join(destDir, "unowned.txt")
			if err := os.WriteFile(u, []byte("keep"), 0o644); err != nil {
				rt.Fatal(err)
			}
			wantKeptFiles = append(wantKeptFiles, u)
		}

		spec := ResidueSpec{
			StagingDir:      stageDir,
			StagingIdentity: stageID,
			OwnedEntries:    owned,
		}
		rep, err := CleanupResidue(ctx, spec)
		if err != nil {
			rt.Fatalf("CleanupResidue: %v", err)
		}
		if _, stErr := os.Lstat(stageDir); !errors.Is(stErr, os.ErrNotExist) {
			rt.Fatalf("stageDir still present: %v", stErr)
		}
		for _, p := range wantRemovedFiles {
			if _, stErr := os.Lstat(p); !errors.Is(stErr, os.ErrNotExist) {
				rt.Fatalf("owned file %q not removed", p)
			}
			if !slices.Contains(rep.Removed, p) {
				rt.Fatalf("Removed %v missing %q", rep.Removed, p)
			}
		}
		for _, p := range wantKeptFiles {
			if _, stErr := os.Lstat(p); stErr != nil {
				rt.Fatalf("preserved file %q missing: %v", p, stErr)
			}
		}
		if len(wantKeptFiles) == 0 {
			if _, stErr := os.Lstat(destDir); !errors.Is(stErr, os.ErrNotExist) {
				rt.Fatalf("empty owned destDir %q not removed", destDir)
			}
		} else {
			if !slices.Contains(rep.Preserved, destDir) {
				rt.Fatalf("non-empty destDir %q not listed in Preserved=%v", destDir, rep.Preserved)
			}
		}

		// Idempotent repeat!
		if _, err := CleanupResidue(ctx, spec); err != nil {
			rt.Fatalf("second CleanupResidue failed: %v", err)
		}
	})
}
