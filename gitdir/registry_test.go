package gitdir_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRegistryMainLinkedReachabilityLocksAndPayloadRouting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-registry",
		"REQ-repository-directory-main-registration",
		"REQ-repository-directory-backlink",
		"REQ-repository-directory-worktree-lock",
		"REQ-repository-directory-registry-readonly",
		"REQ-repository-directory-ref-worktrees",
		"REQ-worktree-directory-main-paths",
		"REQ-worktree-directory-linked-paths",
		"REQ-worktree-directory-main-refs",
		"REQ-worktree-directory-linked-refs",
		"REQ-worktree-directory-list",
		"REQ-worktree-directory-list-reachability",
		"REQ-worktree-directory-native-write",
		"REQ-worktree-directory-private-leftovers",
	)

	ctx := context.Background()
	root := realTempDir(t)

	mainWTPath := filepath.Join(root, "main-wt")
	commonDir := filepath.Join(mainWTPath, ".git")
	payloadRoot := filepath.Join(commonDir, "alt-ref-store")

	createMinimalGitDir(t, commonDir, `[core]
	repositoryformatversion = 1
	bare = false
[extensions]
	refStorage = files://alt-ref-store
	worktreeConfig = true
`)
	for _, sub := range []string{"refs/heads", "worktrees/wt-ok", "worktrees/wt-missing"} {
		if err := os.MkdirAll(filepath.Join(payloadRoot, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oidA, err := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, "refs", "heads", "main"), []byte(oidA.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Linked worktree 1: reachable, relative backlink with trailing whitespace, locked with exact bytes, private leftovers.
	wtOKPath := filepath.Join(root, "wt-ok")
	wtOKReg := filepath.Join(commonDir, "worktrees", "wt-ok")
	if err := os.MkdirAll(wtOKPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtOKReg, 0o755); err != nil {
		t.Fatal(err)
	}
	relToOKDotGit, err := filepath.Rel(wtOKReg, filepath.Join(wtOKPath, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtOKReg, "gitdir"), []byte(relToOKDotGit+"  \t\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtOKReg, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtOKReg, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtOKReg, "locked"), []byte("usb drive Reason"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Private leftovers (`index.lock`, `ORIG_HEAD`, `FETCH_HEAD`) tolerated without error.
	if err := os.WriteFile(filepath.Join(wtOKReg, "index.lock"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtOKReg, "ORIG_HEAD"), []byte(oidA.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtOKPath, ".git"), []byte("gitdir: "+wtOKReg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, "worktrees", "wt-ok", "HEAD"), []byte("ref: refs/heads/feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Linked worktree 2: missing target (`UnreachableMissingTarget`), `initializing\n` lock, and `removing` marker.
	wtMissingReg := filepath.Join(commonDir, "worktrees", "wt-missing")
	if err := os.MkdirAll(wtMissingReg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMissingReg, "gitdir"), []byte(filepath.Join(root, "gone-wt", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMissingReg, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMissingReg, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMissingReg, "locked"), []byte("initializing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMissingReg, "removing"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, "worktrees", "wt-missing", "HEAD"), []byte(oidA.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Linked worktree 3: backlink mismatch (`UnreachableBacklinkMismatch`).
	wtMismatchPath := filepath.Join(root, "wt-mismatch")
	wtMismatchReg := filepath.Join(commonDir, "worktrees", "wt-mismatch")
	if err := os.MkdirAll(wtMismatchPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtMismatchReg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(payloadRoot, "worktrees", "wt-mismatch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMismatchReg, "gitdir"), []byte(filepath.Join(wtMismatchPath, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMismatchReg, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMismatchReg, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMismatchPath, ".git"), []byte("gitdir: "+wtOKReg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, "worktrees", "wt-mismatch", "HEAD"), []byte("ref: refs/heads/other\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Open FROM the linked worktree (`wtOKPath/.git`) to verify that MainWorktree is STILL
	// discovered from `<commonDir>/config` + `<commonDir>/config.worktree`!
	repo, err := gitdir.Open(ctx, filepath.Join(wtOKPath, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open(linked worktree): %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	reg, ok := gitdir.RegistryOf(repo)
	if !ok || reg == nil {
		t.Fatal("RegistryOf returned false")
	}

	mainWT, err := reg.MainWorktree(ctx)
	if err != nil || mainWT == nil {
		t.Fatalf("MainWorktree from linked repo = (%v, %v)", mainWT, err)
	}
	if mainWT.ID() != "" || mainWT.Path() != mainWTPath || !mainWT.Reachable() {
		t.Fatalf("unexpected MainWorktree: id=%q path=%q reachable=%v", mainWT.ID(), mainWT.Path(), mainWT.Reachable())
	}
	mainHead, err := mainWT.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !mainHead.IsSymbolic() || mainHead.Target().String() != "refs/heads/main" {
		t.Fatalf("MainWorktree HEAD = (%v, %v), want refs/heads/main", mainHead, err)
	}

	linkedWTs, err := reg.LinkedWorktrees(ctx)
	if err != nil || len(linkedWTs) != 3 {
		t.Fatalf("LinkedWorktrees = (%d, %v), want 3", len(linkedWTs), err)
	}

	regs, err := reg.ListRegistrations(ctx)
	if err != nil || len(regs) != 4 {
		t.Fatalf("ListRegistrations = (%d, %v), want 4 (main + 3 linked)", len(regs), err)
	}

	if !regs[0].IsMain || regs[0].WorktreePath != mainWTPath || regs[0].Unreachable {
		t.Fatalf("regs[0] (main) = %+v", regs[0])
	}
	// Sorted linked IDs: wt-mismatch, wt-missing, wt-ok.
	if regs[1].ID != "wt-mismatch" || !regs[1].Unreachable || regs[1].UnreachableReason != gitdir.UnreachableBacklinkMismatch {
		t.Fatalf("regs[1] (wt-mismatch) = %+v", regs[1])
	}
	if regs[2].ID != "wt-missing" || !regs[2].Unreachable || regs[2].UnreachableReason != gitdir.UnreachableMissingTarget || !regs[2].Initializing || !regs[2].Removing {
		t.Fatalf("regs[2] (wt-missing) = %+v", regs[2])
	}
	if regs[3].ID != "wt-ok" || regs[3].Unreachable || !regs[3].Locked || regs[3].LockReason != "usb drive Reason" || regs[3].Head.Target().String() != "refs/heads/feat" {
		t.Fatalf("regs[3] (wt-ok) = %+v", regs[3])
	}

	// Verify inaccessible storage (`UnreachableInaccessible`) when non-root.
	if os.Getuid() > 0 {
		inaccPath := filepath.Join(root, "wt-inaccessible")
		inaccReg := filepath.Join(commonDir, "worktrees", "wt-inaccessible")
		if err := os.MkdirAll(inaccPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inaccPath, ".git"), []byte("gitdir: "+inaccReg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(inaccPath, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(inaccPath, 0o755) }()

		if err := os.MkdirAll(inaccReg, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(payloadRoot, "worktrees", "wt-inaccessible"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inaccReg, "gitdir"), []byte(filepath.Join(inaccPath, ".git")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inaccReg, "commondir"), []byte("../..\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(payloadRoot, "worktrees", "wt-inaccessible", "HEAD"), []byte("ref: refs/heads/inacc\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		regsAfter, err := reg.ListRegistrations(ctx)
		if err != nil {
			t.Fatalf("ListRegistrations with inaccessible worktree: %v", err)
		}
		foundInacc := false
		for _, rg := range regsAfter {
			if rg.ID == "wt-inaccessible" {
				foundInacc = true
				if !rg.Unreachable || rg.UnreachableReason != gitdir.UnreachableInaccessible {
					t.Fatalf("wt-inaccessible = %+v, want UnreachableInaccessible", rg)
				}
			}
		}
		if !foundInacc {
			t.Fatal("wt-inaccessible missing from ListRegistrations")
		}
	}

	// Linked worktree index store enforces RegistrationCheck (`worktree.ErrNotRegistered` when withdrawn).
	var okWT *worktree.Worktree
	for _, w := range linkedWTs {
		if w.ID() == "wt-ok" {
			okWT = w
			break
		}
	}
	if okWT == nil || okWT.IndexStore() == nil {
		t.Fatal("wt-ok missing IndexStore")
	}
	// Absent index file reads as empty snapshot without error (`REQ-worktree-directory-native-write`).
	snap, err := okWT.IndexStore().ReadIndex(ctx)
	if err != nil || snap.Present {
		t.Fatalf("ReadIndex(absent) = (%+v, %v)", snap, err)
	}
	// Withdraw registration and verify LockIndex refuses with worktree.ErrNotRegistered!
	// On Windows, okWT.IndexStore() holds a confined *os.Root on wtOKReg, so mark it
	// removing rather than deleting the live directory under the open handle.
	if runtime.GOOS == "windows" {
		if err := os.WriteFile(filepath.Join(wtOKReg, "removing"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := os.RemoveAll(wtOKReg); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := okWT.IndexStore().LockIndex(ctx, 0); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("LockIndex after registration withdrawal = %v, want worktree.ErrNotRegistered", err)
	}
}

func TestRegistryInquirePruneAndNativeComparison(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-prune-inquiry",
		"REQ-repository-directory-prune-native-count",
		"REQ-repository-directory-prune-inquiry-readonly",
		"REQ-repository-directory-prune-inquiry-endings",
		"REQ-worktree-directory-prune-input",
		"REQ-worktree-directory-prune-select",
		"REQ-worktree-directory-prune-unknown",
		"REQ-worktree-directory-prune-report",
	)

	ctx := context.Background()
	root := realTempDir(t)
	bareDir := filepath.Join(root, "repo.git")
	createMinimalGitDir(t, bareDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")

	worktreesDir := filepath.Join(bareDir, "worktrees")
	if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cutoff := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	oldTime := cutoff.Add(-1 * time.Hour)
	newTime := cutoff.Add(1 * time.Hour)

	// 1. "eligible-no-idx": unlocked, both storage and .git missing, no index -> Eligible + NativeCandidate.
	regEligibleNoIdx := filepath.Join(worktreesDir, "eligible-no-idx")
	if err := os.MkdirAll(regEligibleNoIdx, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regEligibleNoIdx, "gitdir"), []byte(filepath.Join(root, "gone-1", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. "eligible-old-idx": unlocked, both missing, index mtime <= cutoff -> Eligible + NativeCandidate.
	regEligibleOldIdx := filepath.Join(worktreesDir, "eligible-old-idx")
	if err := os.MkdirAll(regEligibleOldIdx, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regEligibleOldIdx, "gitdir"), []byte(filepath.Join(root, "gone-2", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldIdxPath := filepath.Join(regEligibleOldIdx, "index")
	if err := os.WriteFile(oldIdxPath, []byte("DIRC"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldIdxPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 3. "retained-newer": unlocked, both missing, index mtime > cutoff -> Retained(newer-than-cutoff), NOT NativeCandidate.
	regNewer := filepath.Join(worktreesDir, "retained-newer")
	if err := os.MkdirAll(regNewer, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regNewer, "gitdir"), []byte(filepath.Join(root, "gone-3", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	newIdxPath := filepath.Join(regNewer, "index")
	if err := os.WriteFile(newIdxPath, []byte("DIRC"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newIdxPath, newTime, newTime); err != nil {
		t.Fatal(err)
	}

	// 4. "retained-locked": locked, both missing -> Retained(locked), NOT NativeCandidate.
	regLocked := filepath.Join(worktreesDir, "retained-locked")
	if err := os.MkdirAll(regLocked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regLocked, "gitdir"), []byte(filepath.Join(root, "gone-4", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regLocked, "locked"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. "retained-dir-only": worktree storage directory STILL EXISTS, only .git inside it is missing!
	// Library retains as PruneRetainReachable (`REQ-worktree-directory-prune-select`), whereas native Git selects it (`REQ-repository-directory-prune-native-count`)!
	dirOnlyWT := filepath.Join(root, "still-here-wt")
	if err := os.MkdirAll(dirOnlyWT, 0o755); err != nil {
		t.Fatal(err)
	}
	regDirOnly := filepath.Join(worktreesDir, "retained-dir-only")
	if err := os.MkdirAll(regDirOnly, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDirOnly, "gitdir"), []byte(filepath.Join(dirOnlyWT, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 6. "retained-empty-gitdir": empty gitdir file -> Library retains as PruneRetainUnreadable (`REQ-worktree-directory-prune-unknown`), NativeCandidate selects!
	regEmptyGD := filepath.Join(worktreesDir, "retained-empty-gitdir")
	if err := os.MkdirAll(regEmptyGD, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regEmptyGD, "gitdir"), []byte("\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 7. "not-a-dir": regular file under worktrees/ -> Library retains as PruneRetainUnreadable, NativeCandidate selects!
	if err := os.WriteFile(filepath.Join(worktreesDir, "not-a-dir"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}

	repo, err := gitdir.Open(ctx, bareDir, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open(bareDir): %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	reg, ok := gitdir.RegistryOf(repo)
	if !ok {
		t.Fatal("RegistryOf returned false")
	}

	mainWT, err := reg.MainWorktree(ctx)
	if err != nil || mainWT != nil {
		t.Fatalf("bare MainWorktree = (%v, %v), want (nil, nil)", mainWT, err)
	}

	inq, err := reg.InquirePrune(ctx, cutoff)
	if err != nil {
		t.Fatalf("InquirePrune: %v", err)
	}

	var gotEligible []string
	for _, e := range inq.Eligible {
		gotEligible = append(gotEligible, e.ID)
	}
	if !slices.Equal(gotEligible, []string{"eligible-no-idx", "eligible-old-idx"}) {
		t.Fatalf("Eligible = %v, want [eligible-no-idx eligible-old-idx]", gotEligible)
	}

	retainedByID := make(map[string]worktree.PruneRetainKind, len(inq.Retained))
	for _, rt := range inq.Retained {
		retainedByID[rt.ID] = rt.Reason
	}
	wantRetained := map[string]worktree.PruneRetainKind{
		"not-a-dir":             gitdir.PruneRetainUnreadable,
		"retained-dir-only":     gitdir.PruneRetainReachable,
		"retained-empty-gitdir": gitdir.PruneRetainUnreadable,
		"retained-locked":       gitdir.PruneRetainLocked,
		"retained-newer":        gitdir.PruneRetainNewerThanCutoff,
	}
	for id, wantR := range wantRetained {
		if gotR := retainedByID[id]; gotR != wantR {
			t.Fatalf("Retained[%q] = %q, want %q", id, gotR, wantR)
		}
	}

	var gotNative []string
	for _, nc := range inq.NativeCandidates {
		gotNative = append(gotNative, nc.ID)
	}
	wantNative := []string{
		"eligible-no-idx",
		"eligible-old-idx",
		"not-a-dir",
		"retained-dir-only",
		"retained-empty-gitdir",
	}
	if !slices.Equal(gotNative, wantNative) {
		t.Fatalf("NativeCandidates = %v, want %v", gotNative, wantNative)
	}

	// Epoch-zero cutoff (`--expire=never`, `time.Unix(0, 0)`) STILL selects absent-index eligible worktrees!
	inqZero, err := reg.InquirePrune(ctx, time.Unix(0, 0))
	if err != nil {
		t.Fatalf("InquirePrune(epoch zero): %v", err)
	}
	if len(inqZero.Eligible) != 1 || inqZero.Eligible[0].ID != "eligible-no-idx" {
		t.Fatalf("InquirePrune(epoch zero) Eligible = %+v, want [eligible-no-idx]", inqZero.Eligible)
	}
}

func TestRegistryInquirePrunePartitionProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		root := t.TempDir()
		bareDir := filepath.Join(root, "repo.git")
		createMinimalGitDir(t, bareDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
		worktreesDir := filepath.Join(bareDir, "worktrees")
		if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
			rt.Fatal(err)
		}

		n := rapid.IntRange(1, 5).Draw(rt, "n")
		cutoff := time.Unix(1_700_000_000, 0).UTC()

		for i := range n {
			id := "wt" + string(rune('a'+i))
			regDir := filepath.Join(worktreesDir, id)
			if err := os.MkdirAll(regDir, 0o755); err != nil {
				rt.Fatal(err)
			}
			hasGitDir := rapid.Bool().Draw(rt, "hasGitDir")
			locked := rapid.Bool().Draw(rt, "locked")
			wtExists := rapid.Bool().Draw(rt, "wtExists")
			hasIdx := rapid.Bool().Draw(rt, "hasIdx")
			idxNewer := rapid.Bool().Draw(rt, "idxNewer")

			wtPath := filepath.Join(root, "work-"+id)
			if wtExists {
				if err := os.MkdirAll(wtPath, 0o755); err != nil {
					rt.Fatal(err)
				}
			}
			if hasGitDir {
				if err := os.WriteFile(filepath.Join(regDir, "gitdir"), []byte(filepath.Join(wtPath, ".git")+"\n"), 0o644); err != nil {
					rt.Fatal(err)
				}
			}
			if locked {
				if err := os.WriteFile(filepath.Join(regDir, "locked"), []byte("l\n"), 0o644); err != nil {
					rt.Fatal(err)
				}
			}
			if hasIdx {
				idxP := filepath.Join(regDir, "index")
				if err := os.WriteFile(idxP, []byte("DIRC"), 0o644); err != nil {
					rt.Fatal(err)
				}
				ts := cutoff.Add(-time.Minute)
				if idxNewer {
					ts = cutoff.Add(time.Minute)
				}
				if err := os.Chtimes(idxP, ts, ts); err != nil {
					rt.Fatal(err)
				}
			}
		}

		repo, err := gitdir.Open(ctx, bareDir, gitdir.DefaultOpenOptions())
		if err != nil {
			rt.Fatalf("Open: %v", err)
		}
		defer func() { _ = gitdir.Close(repo) }()
		reg, _ := gitdir.RegistryOf(repo)

		inq, err := reg.InquirePrune(ctx, cutoff)
		if err != nil {
			rt.Fatalf("InquirePrune: %v", err)
		}
		if len(inq.Eligible)+len(inq.Retained) != n {
			rt.Fatalf("Eligible(%d) + Retained(%d) != %d", len(inq.Eligible), len(inq.Retained), n)
		}
		// Read-only check: all n entries in worktrees/ remain untouched.
		afterEntries, err := os.ReadDir(worktreesDir)
		if err != nil || len(afterEntries) != n {
			rt.Fatalf("InquirePrune mutated worktrees/: len=%d err=%v", len(afterEntries), err)
		}
	})
}

func TestRegistryOptionsValidationDecoratorsFileNameClosedAndSymlinkPrune(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. DefaultRegistryOptions sets Workspace: wtfs.DefaultOptions().
	defOpts := gitdir.DefaultRegistryOptions()
	if defOpts.Workspace != wtfs.DefaultOptions() {
		t.Fatalf("DefaultRegistryOptions().Workspace = %+v, want %+v", defOpts.Workspace, wtfs.DefaultOptions())
	}

	root := t.TempDir()
	mainPath := filepath.Join(root, "main-wt")
	commonDir := filepath.Join(mainPath, ".git")
	createMinimalGitDir(t, commonDir, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")

	wt1Path := filepath.Join(root, "wt1")
	wt1Reg := filepath.Join(commonDir, "worktrees", "wt1")
	if err := os.MkdirAll(wt1Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt1Reg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "gitdir"), []byte(filepath.Join(wt1Path, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "HEAD"), []byte("ref: refs/heads/wt1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Path, ".git"), []byte("gitdir: "+wt1Reg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	objs, err := gitdir.OpenObjects(ctx, filepath.Join(commonDir, "objects"), object.SHA1, gitdir.DefaultObjectOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = objs.Close() }()

	refOpts := gitdir.DefaultReferenceOptions()
	baseRefs, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, refOpts)
	if err != nil {
		t.Fatal(err)
	}

	layout := gitdir.Layout{
		GitDir:       commonDir,
		CommonDir:    commonDir,
		ObjectsDir:   filepath.Join(commonDir, "objects"),
		WorktreeRoot: mainPath,
	}

	// 2. NewRegistry rejects opts.Index.WorktreeID != "".
	badOpts := gitdir.DefaultRegistryOptions()
	badOpts.Index.WorktreeID = "wt1"
	if _, err := gitdir.NewRegistry(layout, objs, baseRefs, badOpts); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("NewRegistry(Index.WorktreeID != empty) = %v, want ErrInvalidRepositoryInput", err)
	}

	// 3. NewRegistry preserves caller decorators on refs when !layout.IsLinkedWorktree(),
	// wires URLPolicy/TreeSupplier/Trust, and resets custom Index.File.FileName on non-current worktrees!
	rejectValErr := errors.New("decorator validator invoked")
	decoratedRefs := reference.WrapValidator(baseRefs, reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.TargetName.String() == "refs/heads/blocked" || req.OriginalName.String() == "refs/heads/blocked" {
			return &reference.InvalidNameError{Name: "refs/heads/blocked", Reason: rejectValErr.Error()}
		}
		return nil
	}))

	regOpts := gitdir.DefaultRegistryOptions()
	regOpts.URLPolicy = urlpolicy.AllowAll()
	regOpts.TreeSupplier = gitdir.OSTreeSupplier(fsio.SharedPerm{})
	regOpts.Trust = func(_ context.Context, _ gitdir.Candidate) error { return nil }
	regOpts.Index.File.FileName = "custom-main-index"

	reg, err := gitdir.NewRegistry(layout, objs, decoratedRefs, regOpts)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if reg.URLPolicy() == nil || reg.TreeSupplier() == nil || reg.Trust() == nil {
		t.Fatal("Registry did not retain URLPolicy, TreeSupplier, and Trust from RegistryOptions")
	}

	// Concurrent MainWorktree / LinkedWorktrees calls test cache population and duplicate-loser cleanup under -race.
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			_, _ = reg.MainWorktree(ctx)
			_, _ = reg.LinkedWorktrees(ctx)
		})
	}
	wg.Wait()

	mainWT, err := reg.MainWorktree(ctx)
	if err != nil || mainWT == nil {
		t.Fatalf("MainWorktree = (%v, %v)", mainWT, err)
	}
	// Verify decoratedRefs was NOT stripped on MainWorktree!
	if _, err := mainWT.References().Lookup(ctx, reference.MustNewName("refs/heads/blocked")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("MainWorktree.References() stripped caller decorator: err = %v, want ErrInvalidName", err)
	}

	// Write index to mainWT (uses custom-main-index) vs wt1 (must reset FileName to "index"!).
	emptyIdx := index.New(object.SHA1)
	lkMain, err := mainWT.IndexStore().LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("mainWT LockIndex: %v", err)
	}
	if _, err := lkMain.Commit(ctx, emptyIdx); err != nil {
		t.Fatalf("mainWT CommitIndex: %v", err)
	}
	if _, err := os.Stat(filepath.Join(commonDir, "custom-main-index")); err != nil {
		t.Fatalf("expected custom-main-index in main GitDir: %v", err)
	}

	linkedWTs, err := reg.LinkedWorktrees(ctx)
	if err != nil || len(linkedWTs) != 1 {
		t.Fatalf("LinkedWorktrees = (%d, %v)", len(linkedWTs), err)
	}
	lkWT1, err := linkedWTs[0].IndexStore().LockIndex(ctx, 0)
	if err != nil {
		t.Fatalf("wt1 LockIndex: %v", err)
	}
	if _, err := lkWT1.Commit(ctx, emptyIdx); err != nil {
		t.Fatalf("wt1 CommitIndex: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt1Reg, "index")); err != nil {
		t.Fatalf("expected standard 'index' in sibling worktree regDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt1Reg, "custom-main-index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("custom FileName leaked into sibling worktree regDir: %v", err)
	}

	// 4. Dangling symlinks at <regDir>/locked and <wt>/.git use os.Lstat in evaluateNativePruneEntry!
	danglingLockedReg := filepath.Join(commonDir, "worktrees", "wt-dangling-locked")
	if err := os.MkdirAll(danglingLockedReg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(danglingLockedReg, "gitdir"), []byte(filepath.Join(root, "gone-locked", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing-lock-target"), filepath.Join(danglingLockedReg, "locked")); err != nil {
		t.Fatal(err)
	}

	danglingDotGitWT := filepath.Join(root, "wt-dangling-dotgit")
	if err := os.MkdirAll(danglingDotGitWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing-gitdir-target"), filepath.Join(danglingDotGitWT, ".git")); err != nil {
		t.Fatal(err)
	}
	danglingDotGitReg := filepath.Join(commonDir, "worktrees", "wt-dangling-dotgit")
	if err := os.MkdirAll(danglingDotGitReg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(danglingDotGitReg, "gitdir"), []byte(filepath.Join(danglingDotGitWT, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	inq, err := reg.InquirePrune(ctx, gitdir.MaxPruneCutoff())
	if err != nil {
		t.Fatalf("InquirePrune(dangling symlinks): %v", err)
	}
	for _, nc := range inq.NativeCandidates {
		if nc.ID == "wt-dangling-locked" || nc.ID == "wt-dangling-dotgit" {
			t.Fatalf("evaluateNativePruneEntry followed symlink instead of Lstat, selecting %q: %+v", nc.ID, nc)
		}
	}

	// 5. Closing Registry causes subsequent calls to return typed *StorageFailureError (ErrStorageFailure)!
	if err := reg.Close(); err != nil {
		t.Fatalf("reg.Close(): %v", err)
	}
	if _, err := reg.MainWorktree(ctx); !errors.Is(err, gitdir.ErrStorageFailure) {
		t.Fatalf("closed MainWorktree = %v, want ErrStorageFailure", err)
	}
	if _, err := reg.LinkedWorktrees(ctx); !errors.Is(err, gitdir.ErrStorageFailure) {
		t.Fatalf("closed LinkedWorktrees = %v, want ErrStorageFailure", err)
	}
	if _, err := reg.ListRegistrations(ctx); !errors.Is(err, gitdir.ErrStorageFailure) {
		t.Fatalf("closed ListRegistrations = %v, want ErrStorageFailure", err)
	}
	if _, err := reg.InquirePrune(ctx, gitdir.MaxPruneCutoff()); !errors.Is(err, gitdir.ErrStorageFailure) {
		t.Fatalf("closed InquirePrune = %v, want ErrStorageFailure", err)
	}
	if err := reg.BindRepository(nil); !errors.Is(err, gitdir.ErrStorageFailure) {
		t.Fatalf("closed BindRepository = %v, want ErrStorageFailure", err)
	}
}

func TestRegistryBindRepositoryLinkedMainRefsFormatMismatchAndIndexRefresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	root := t.TempDir()
	mainPath := filepath.Join(root, "main-wt")
	commonDir := filepath.Join(mainPath, ".git")
	createMinimalGitDir(t, commonDir, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")

	wt1Path := filepath.Join(root, "wt1")
	wt1Reg := filepath.Join(commonDir, "worktrees", "wt1")
	if err := os.MkdirAll(wt1Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt1Reg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "gitdir"), []byte(filepath.Join(wt1Path, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "HEAD"), []byte("ref: refs/heads/wt1-private\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Path, ".git"), []byte("gitdir: "+wt1Reg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	objs, err := gitdir.OpenObjects(ctx, filepath.Join(commonDir, "objects"), object.SHA1, gitdir.DefaultObjectOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = objs.Close() }()

	refOpts := gitdir.DefaultReferenceOptions()
	mainRefs, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, refOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Construct NewRegistry over wt1Layout (linked layout!) with mainRefs (non-linked store!).
	wt1Layout := gitdir.Layout{
		GitDir:       wt1Reg,
		CommonDir:    commonDir,
		ObjectsDir:   filepath.Join(commonDir, "objects"),
		WorktreeRoot: wt1Path,
		WorktreeID:   "wt1",
	}
	reg, err := gitdir.NewRegistry(wt1Layout, objs, mainRefs, gitdir.DefaultRegistryOptions())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	defer func() { _ = reg.Close() }()

	// Pre-populate cached IndexStore BEFORE BindRepository!
	preWT, err := reg.MainWorktree(ctx)
	if err != nil || preWT == nil {
		t.Fatalf("pre-bind MainWorktree = (%v, %v)", preWT, err)
	}
	preIdx := preWT.IndexStore()

	// 1. Mismatched-format Repository is rejected by BindRepository with repository.ErrInconsistentParts!
	sha256Dir := filepath.Join(t.TempDir(), "sha256.git")
	createMinimalGitDir(t, sha256Dir, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectFormat = sha256\n")
	sha256Repo, err := gitdir.Open(ctx, sha256Dir, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(sha256Repo) }()
	if err := reg.BindRepository(sha256Repo); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("BindRepository(SHA-256 repo onto SHA-1 registry) = %v, want repository.ErrInconsistentParts", err)
	}

	// 2. Bind matching SHA-1 Repository (built over mainRefs with WrapReader decoration).
	wrapCalled := false
	repoOpts := repository.DefaultOptions()
	repoOpts.Registry = reg
	repoOpts.Object.WrapReader = func(r object.Reader) object.Reader {
		wrapCalled = true
		return r
	}
	repo, err := repository.NewContext(ctx, objs, mainRefs, repoOpts)
	if err != nil {
		t.Fatalf("repository.NewContext: %v", err)
	}
	if err := reg.BindRepository(repo); err != nil {
		t.Fatalf("BindRepository: %v", err)
	}

	// Verify cached IndexStore was cleared on BindRepository so subsequent MainWorktree opens a fresh IndexStore!
	postWT, err := reg.MainWorktree(ctx)
	if err != nil || postWT == nil {
		t.Fatalf("post-bind MainWorktree = (%v, %v)", postWT, err)
	}
	if postWT.IndexStore() == preIdx {
		t.Fatal("BindRepository did not clear pre-bind cached IndexStore")
	}
	if !wrapCalled {
		t.Fatal("expected WrapReader on bound Repository.Objects() to be invoked")
	}

	// 3. LinkedWorktrees MUST keep wt1's private HEAD ("refs/heads/wt1-private") distinct from mainRefs ("refs/heads/main")!
	linkedWTs, err := reg.LinkedWorktrees(ctx)
	if err != nil || len(linkedWTs) != 1 {
		t.Fatalf("LinkedWorktrees = (%d, %v)", len(linkedWTs), err)
	}
	wt1Head, err := linkedWTs[0].References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !wt1Head.IsSymbolic() || wt1Head.Target().String() != "refs/heads/wt1-private" {
		t.Fatalf("wt1 HEAD after BindRepository(repo over mainRefs) = (%v, %v), want refs/heads/wt1-private", wt1Head, err)
	}
	mainHead, err := postWT.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !mainHead.IsSymbolic() || mainHead.Target().String() != "refs/heads/main" {
		t.Fatalf("main HEAD = (%v, %v), want refs/heads/main", mainHead, err)
	}
	if commonRefs := reg.CommonReferences(); commonRefs == nil {
		t.Fatal("reg.CommonReferences() returned nil")
	} else if cHead, cErr := commonRefs.Lookup(ctx, reference.MustNewName("HEAD")); cErr != nil || !cHead.IsSymbolic() || cHead.Target().String() != "refs/heads/main" {
		t.Fatalf("CommonReferences().Lookup(HEAD) = (%v, %v), want refs/heads/main", cHead, cErr)
	}
	var nilReg *gitdir.Registry
	if nilReg.CommonReferences() != nil {
		t.Fatal("expected nil CommonReferences() on nil *Registry")
	}
}

func TestRegistryListOptionsZeroSidecarFiles(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-coordination-read",
		"REQ-worktree-directory-coordination-bound",
	)

	ctx := context.Background()
	root := realTempDir(t)
	repoDir := filepath.Join(root, "repo")
	repo, err := gitdir.Init(ctx, repoDir, gitdir.DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	reg, ok := gitdir.RegistryOf(repo)
	if !ok {
		t.Fatal("RegistryOf returned false")
	}

	if gitdir.DefaultListOptions().WaitBound <= 0 {
		t.Fatalf("DefaultListOptions.WaitBound = %v, want > 0", gitdir.DefaultListOptions().WaitBound)
	}
	if _, err := reg.ListRegistrationsWithOptions(ctx, gitdir.ListOptions{WaitBound: -time.Millisecond}); !errors.Is(err, gitdir.ErrInvalidWorktreeInput) {
		t.Fatalf("negative WaitBound = %v, want ErrInvalidWorktreeInput", err)
	}

	beforeEntries, err := os.ReadDir(filepath.Join(repoDir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	regs, err := reg.ListRegistrationsWithOptions(ctx, gitdir.DefaultListOptions())
	if err != nil || len(regs) != 1 || !regs[0].IsMain {
		t.Fatalf("ListRegistrationsWithOptions = (%+v, %v)", regs, err)
	}
	afterEntries, err := os.ReadDir(filepath.Join(repoDir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeEntries) != len(afterEntries) {
		t.Fatalf("ListRegistrationsWithOptions created sidecar files: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}
}

func TestRegistryWorkspaceExcludesDotGitAndSharesCoordination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repoDir := filepath.Join(realTempDir(t), "workspace-scan-repo")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := gitdir.Init(ctx, repoDir, initOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	if err := os.MkdirAll(filepath.Join(repoDir, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "info", "admin-file"), []byte("internal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.bin"), []byte("payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wt1, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wt2, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if wt1.Coordination() != wt2.Coordination() {
		t.Fatal("expected repeated repo.Worktree(ctx) lookups to share Coordination")
	}

	entries, err := wt1.Workspace().ReadDir(ctx, "")
	if err != nil {
		t.Fatalf("Workspace().ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "tracked.bin" {
		t.Fatalf("Workspace().ReadDir = %+v, want only tracked.bin (excluding .git/)", entries)
	}

	reg, ok := gitdir.RegistryOf(repo)
	if !ok {
		t.Fatal("missing Registry")
	}
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.MainWorktree(ctx); !errors.Is(err, gitdir.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed Registry.MainWorktree = %v, want ErrStorageFailure + fs.ErrClosed", err)
	}
	if _, err := reg.ListRegistrations(ctx); !errors.Is(err, gitdir.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed Registry.ListRegistrations = %v, want ErrStorageFailure + fs.ErrClosed", err)
	}
}
