package gitdir

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func initRepoWithEmptyAndFileCommits(
	t testing.TB,
	backend RefBackend,
	refPayload string,
) (
	ctx context.Context,
	root string,
	repo *repository.Repository,
	reg *Registry,
	emptyCommit object.Commit,
	fileCommit object.Commit,
	blobID object.ID,
) {
	t.Helper()
	ctx = context.Background()
	root = realTempDir(t)
	repoPath := filepath.Join(root, "main-repo")

	opts := DefaultInitOptions()
	opts.RefBackend = backend
	if refPayload != "" {
		opts.RefStoragePayload = opt.Of(refPayload)
		opts.Open.URLPolicy = urlpolicy.AllowAll()
		opts.Open.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})
	}
	var err error
	repo, err = Init(ctx, repoPath, opts)
	if err != nil {
		t.Fatalf("Init(%v, %q): %v", backend, refPayload, err)
	}
	var ok bool
	reg, ok = RegistryOf(repo)
	if !ok || reg == nil {
		t.Fatal("RegistryOf returned false")
	}

	ident := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyCommit, err = object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("empty root\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("tracked content\n"))
	if err != nil {
		t.Fatal(err)
	}
	blobID = blob.ID()
	ent, err := object.NewEntry("tracked.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	fileTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		t.Fatal(err)
	}
	fileCommit, err = object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      fileTree,
		Parents:   []object.Commit{emptyCommit},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("add tracked.txt\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, emptyCommit, fileCommit); err != nil {
		t.Fatal(err)
	}

	mainWT, err := reg.MainWorktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.References().Update(worktree.WithOwnUpdate(ctx, mainWT), reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/heads/master"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(emptyCommit.ID()),
			},
			{
				Name: reference.MustNewName("refs/heads/feature"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(emptyCommit.ID()),
			},
			{
				Name: reference.MustNewName("refs/heads/with-file"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(fileCommit.ID()),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	return ctx, root, repo, reg, emptyCommit, fileCommit, blobID
}

func TestRegistryAddFilesReftablePayloadRelativeAndWorktreeConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-add-check",
		"REQ-worktree-directory-add-branch",
		"REQ-worktree-directory-add-validation",
		"REQ-worktree-directory-add-stage",
		"REQ-worktree-directory-add-head",
		"REQ-worktree-directory-add-reftable",
		"REQ-worktree-directory-add-index",
		"REQ-worktree-directory-add-no-checkout",
		"REQ-worktree-directory-add-finish",
		"REQ-worktree-directory-commondir-write",
		"REQ-worktree-directory-gitdir-write",
		"REQ-worktree-directory-dotgit-write",
		"REQ-worktree-directory-relative-format",
		"REQ-worktree-directory-link-input",
		"REQ-worktree-directory-id-input",
		"REQ-worktree-directory-id-choice",
		"REQ-worktree-directory-worktree-config",
		"REQ-worktree-directory-live",
		"REQ-repository-directory-ref-worktree-stubs",
		"REQ-repository-directory-ref-residue",
	)

	for _, tc := range []struct {
		name    string
		backend RefBackend
		payload string
	}{
		{"files", RefBackendFiles, ""},
		{"reftable", RefBackendReftable, ""},
		{"files-payload", RefBackendFiles, "alt-refs"},
		{"reftable-payload", RefBackendReftable, "alt-refs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, root, repo, reg, emptyCommit, _, blobID := initRepoWithEmptyAndFileCommits(t, tc.backend, tc.payload)
			defer func() { _ = Close(repo) }()

			commonDir := reg.Layout().CommonDir

			// 1. Input & refusal validations BEFORE claiming any registration directory.
			for _, badID := range []string{".", "..", ".hidden", "a/b", "a\\b", "nul\x00"} {
				if _, _, err := reg.Add(ctx, AddOptions{
					Path:   filepath.Join(root, "wt-bad-id"),
					ID:     badID,
					Commit: emptyCommit.ID(),
				}); !errors.Is(err, ErrInvalidWorktreeInput) {
					t.Fatalf("Add(badID=%q) = %v, want ErrInvalidWorktreeInput", badID, err)
				}
			}
			for _, badPath := range []string{"", "trailing-space ", "line\nbreak", "cr\rret", "nul\x00"} {
				if _, _, err := reg.Add(ctx, AddOptions{
					Path:   badPath,
					Commit: emptyCommit.ID(),
				}); !errors.Is(err, ErrInvalidWorktreeInput) {
					t.Fatalf("Add(badPath=%q) = %v, want ErrInvalidWorktreeInput", badPath, err)
				}
			}
			// Contradictory Branch + Commit or non-commit object target.
			if _, _, err := reg.Add(ctx, AddOptions{
				Path:   filepath.Join(root, "wt-contra"),
				Branch: reference.MustNewName("refs/heads/feature"),
				Commit: emptyCommit.ID(),
			}); !errors.Is(err, ErrInvalidWorktreeInput) {
				t.Fatalf("Add(Branch+Commit) = %v, want ErrInvalidWorktreeInput", err)
			}
			if _, _, err := reg.Add(ctx, AddOptions{
				Path:   filepath.Join(root, "wt-blob"),
				Commit: blobID,
			}); !errors.Is(err, object.ErrUnexpectedObjectType) {
				t.Fatalf("Add(blobID) = %v, want ErrUnexpectedObjectType", err)
			}
			// Checked-out branch refused before claiming registration!
			if _, _, err := reg.Add(ctx, AddOptions{
				Path:   filepath.Join(root, "wt-checked-out"),
				Branch: reference.MustNewName("refs/heads/master"),
			}); !errors.Is(err, repository.ErrCheckedOutBranch) {
				t.Fatalf("Add(checked-out master) = %v, want ErrCheckedOutBranch", err)
			}
			if _, stErr := os.Stat(filepath.Join(commonDir, "worktrees", "wt-checked-out")); !errors.Is(stErr, os.ErrNotExist) {
				t.Fatalf("rejected Add left registration dir: %v", stErr)
			}

			// 2. If payload-routed, plant unregistered leftover `<refRoot>/worktrees/sanitized`
			// with stale private ref/history and verify Add cleans it before claiming (`REQ-repository-directory-ref-residue`).
			if tc.payload != "" {
				refRoot := reg.Layout().ReferenceStorageRoot()
				staleDir := filepath.Join(refRoot, "worktrees", "---weird-.-")
				if err := os.MkdirAll(filepath.Join(staleDir, "refs", "worktree"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(staleDir, "refs", "worktree", "stale"), []byte(emptyCommit.ID().String()+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// 3. Add inferred sanitized ID (`".  weird*..?.lock.lock"` / `".  weird^..~.lock.lock"` -> `"---weird-.-"`) onto unborn branch!
			unbornBranch := reference.MustNewName("refs/heads/unborn-wt")
			wt1DirName := ".  weird*..?.lock.lock"
			if runtime.GOOS == "windows" {
				wt1DirName = ".  weird^..~.lock.lock"
			}
			wt1Path := filepath.Join(root, wt1DirName)
			if err := os.MkdirAll(wt1Path, 0o755); err != nil {
				t.Fatal(err)
			} // pre-existing EMPTY destination dir is allowed!
			wt1, reg1, err := reg.Add(ctx, AddOptions{
				Path:   wt1Path,
				Branch: unbornBranch,
			})
			if err != nil {
				t.Fatalf("Add wt1: %v", err)
			}
			if reg1.ID != "---weird-.-" || reg1.Locked || reg1.Initializing || !reg1.HasHead || !reg1.Head.IsSymbolic() || reg1.Head.Target() != unbornBranch {
				t.Fatalf("unexpected reg1: %+v", reg1)
			}
			// Verify unbornBranch was NOT created in shared refs.
			if _, err := repo.References().Lookup(ctx, unbornBranch); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("unbornBranch should not exist after Add: %v", err)
			}
			// Verify `commondir`, `gitdir`, `.git`, empty index, zero working files, and removed `locked` marker.
			reg1Dir := filepath.Join(commonDir, "worktrees", reg1.ID)
			commondirBytes, err := os.ReadFile(filepath.Join(reg1Dir, "commondir"))
			if err != nil || string(commondirBytes) != "../..\n" {
				t.Fatalf("commondir = (%q, %v), want \"../..\\n\"", commondirBytes, err)
			}
			gitdirBytes, err := os.ReadFile(filepath.Join(reg1Dir, "gitdir"))
			if err != nil || string(gitdirBytes) != filepath.Join(wt1Path, ".git")+"\n" {
				t.Fatalf("gitdir = (%q, %v)", gitdirBytes, err)
			}
			dotgitBytes, err := os.ReadFile(filepath.Join(wt1Path, ".git"))
			if err != nil || string(dotgitBytes) != "gitdir: "+reg1Dir+"\n" {
				t.Fatalf("dotgit = (%q, %v)", dotgitBytes, err)
			}
			if _, err := os.Lstat(filepath.Join(reg1Dir, "locked")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unlocked Add left locked marker: %v", err)
			}
			wtEntries, err := os.ReadDir(wt1Path)
			if err != nil || len(wtEntries) != 1 || wtEntries[0].Name() != ".git" {
				t.Fatalf("expected only .git in wt1Path (no checkout), got %v (%v)", wtEntries, err)
			}
			idx1, err := wt1.Index(ctx)
			if err != nil || len(idx1.Entries()) != 0 {
				t.Fatalf("expected empty index in wt1, got %v entries=%d", err, len(idx1.Entries()))
			}
			if _, err := os.Stat(filepath.Join(reg1Dir, "index")); err != nil {
				t.Fatalf("expected explicit index file on disk: %v", err)
			}

			// Verify reftable and payload stubs (`REQ-worktree-directory-add-reftable`, `REQ-repository-directory-ref-worktree-stubs`).
			if tc.payload != "" {
				stubHead, err := os.ReadFile(filepath.Join(reg1Dir, "HEAD"))
				if err != nil || string(stubHead) != DummyRecognitionHead {
					t.Fatalf("payload regDir HEAD stub = (%q, %v)", stubHead, err)
				}
				stubHeads, err := os.ReadFile(filepath.Join(reg1Dir, "refs", "heads"))
				wantStub := "this worktree stores references in " + tc.payload + "/worktrees/" + reg1.ID + "\n"
				if err != nil || string(stubHeads) != wantStub {
					t.Fatalf("payload regDir refs/heads stub = (%q, %v), want %q", stubHeads, err, wantStub)
				}
				// Verify stale residue reference did NOT leak into wt1's view!
				if _, err := wt1.References().Lookup(ctx, reference.MustNewName("refs/worktree/stale")); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("stale routed residue leaked into new worktree: %v", err)
				}
			}
			if tc.backend == RefBackendReftable {
				wtRefDir := reg1Dir
				if tc.payload != "" {
					wtRefDir = filepath.Join(reg.Layout().ReferenceStorageRoot(), "worktrees", reg1.ID)
				}
				rtHead, err := os.ReadFile(filepath.Join(wtRefDir, "HEAD"))
				if err != nil || string(rtHead) != DummyRecognitionHead {
					t.Fatalf("reftable HEAD stub = (%q, %v)", rtHead, err)
				}
				rtHeads, err := os.ReadFile(filepath.Join(wtRefDir, "refs", "heads"))
				if err != nil || string(rtHeads) != reftableStubRefsHeads {
					t.Fatalf("reftable refs/heads stub = (%q, %v)", rtHeads, err)
				}
			}

			// 4. Second add with same basename infers suffix `1`, with RelativePaths: true and persistent LockReason!
			subParent := filepath.Join(root, "nested")
			wt2Path := filepath.Join(subParent, wt1DirName)
			_, reg2, err := reg.Add(ctx, AddOptions{
				Path:          wt2Path,
				Commit:        emptyCommit.ID(),
				RelativePaths: true,
				Lock:          true,
				LockReason:    "ci-agent\n",
			})
			if err != nil {
				t.Fatalf("Add wt2 relative+locked: %v", err)
			}
			if reg2.ID != "---weird-.-1" || !reg2.Locked || reg2.LockReason != "ci-agent\n" || reg2.Initializing {
				t.Fatalf("unexpected reg2: %+v", reg2)
			}
			diskFmt, err := ReadRepositoryFormat(filepath.Join(commonDir, "config"))
			if err != nil || diskFmt.Version < 1 || !diskFmt.RelativeWorktrees {
				t.Fatalf("expected format v1 + relativeWorktrees=true, got (%+v, %v)", diskFmt, err)
			}
			reg2Dir := filepath.Join(commonDir, "worktrees", reg2.ID)
			rawRelGitdir, err := os.ReadFile(filepath.Join(reg2Dir, "gitdir"))
			if err != nil || filepath.IsAbs(strings.TrimSpace(string(rawRelGitdir))) {
				t.Fatalf("expected relative gitdir link, got (%q, %v)", rawRelGitdir, err)
			}
			rawRelDotgit, err := os.ReadFile(filepath.Join(wt2Path, ".git"))
			if err != nil || filepath.IsAbs(strings.TrimSpace(strings.TrimPrefix(string(rawRelDotgit), "gitdir: "))) {
				t.Fatalf("expected relative .git link, got (%q, %v)", rawRelDotgit, err)
			}

			// 5. WorktreeConfig refused when disabled, then succeeds once EnableWorktreeConfig is run!
			wtCfgEntries := []config.Entry{
				{Key: config.MustNewKey("user", "", "name"), Value: "WT User"},
			}
			if _, _, err := reg.Add(ctx, AddOptions{
				Path:           filepath.Join(root, "wt-cfg"),
				Commit:         emptyCommit.ID(),
				WorktreeConfig: wtCfgEntries,
			}); !errors.Is(err, ErrInvalidWorktreeInput) {
				t.Fatalf("WorktreeConfig without extension = %v, want ErrInvalidWorktreeInput", err)
			}
			if err := EnableWorktreeConfig(ctx, commonDir, DefaultConfigWriteOptions()); err != nil {
				t.Fatalf("EnableWorktreeConfig: %v", err)
			}
			_, reg3, err := reg.Add(ctx, AddOptions{
				Path:           filepath.Join(root, "wt-cfg"),
				ID:             "wt-cfg",
				Commit:         emptyCommit.ID(),
				WorktreeConfig: wtCfgEntries,
			})
			if err != nil {
				t.Fatalf("Add with WorktreeConfig enabled: %v", err)
			}
			cfgWTBytes, err := os.ReadFile(filepath.Join(reg3.GitDir, "config.worktree"))
			if err != nil || !strings.Contains(string(cfgWTBytes), "WT User") {
				t.Fatalf("config.worktree = (%q, %v)", cfgWTBytes, err)
			}
		})
	}
}

func TestRegistryAddFaultInjectionMarkersRollbackAndCleanupFailure(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-add-marker",
		"REQ-worktree-directory-add-marker-check",
		"REQ-worktree-directory-add-registration",
		"REQ-worktree-directory-add-before-publication",
		"REQ-worktree-directory-add-after-publication",
		"REQ-worktree-directory-add-cleanup-failure",
		"REQ-worktree-directory-add-unknown",
		"REQ-worktree-directory-cancel-before-change",
		"REQ-worktree-directory-cancel-after-change",
	)

	ctx, root, repo, reg, emptyCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "alt-refs")
	defer func() { _ = Close(repo) }()
	commonDir := reg.Layout().CommonDir
	refRoot := reg.Layout().ReferenceStorageRoot()

	// 1. Verify `locked` containing `"initializing\n"` exists immediately inside `afterMarker`
	// BEFORE `commondir`/`gitdir`/`index` are written, and definite failure rolls back cleanly!
	wt1Path := filepath.Join(root, "nested-a", "wt-abort")
	abortBoom := errors.New("abort after marker")
	_, _, err := reg.addWithHooks(ctx, AddOptions{
		Path:   wt1Path,
		ID:     "wt-abort",
		Commit: emptyCommit.ID(),
	}, addHooks{
		afterMarker: func(regDir string) error {
			lockBytes, rErr := os.ReadFile(filepath.Join(regDir, "locked"))
			if rErr != nil || string(lockBytes) != "initializing\n" {
				return fmt.Errorf("expected locked='initializing\\n', got (%q, %v)", lockBytes, rErr)
			}
			if _, cErr := os.Lstat(filepath.Join(regDir, "commondir")); !errors.Is(cErr, os.ErrNotExist) {
				return fmt.Errorf("commondir written before initializing marker: %v", cErr)
			}
			return abortBoom
		},
	})
	if !errors.Is(err, abortBoom) {
		t.Fatalf("addWithHooks(afterMarker abort) = %v, want abortBoom", err)
	}
	for _, checkGone := range []string{
		wt1Path,
		filepath.Dir(wt1Path),
		filepath.Join(commonDir, "worktrees", "wt-abort"),
		filepath.Join(refRoot, "worktrees", "wt-abort"),
	} {
		if _, stErr := os.Lstat(checkGone); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf("abandoned Add left %s behind: %v", checkGone, stErr)
		}
	}

	// 2. Cleanup failure reports StorageFailureError wrapping original cause + ID + RetainedPaths!
	wt2Path := filepath.Join(root, "wt-clean-fail")
	var sfErr *StorageFailureError
	_, _, err = reg.addWithHooks(ctx, AddOptions{
		Path:   wt2Path,
		ID:     "wt-clean-fail",
		Commit: emptyCommit.ID(),
	}, addHooks{
		afterMarker:     func(string) error { return abortBoom },
		cleanupFailPath: filepath.Join(commonDir, "worktrees", "wt-clean-fail"),
	})
	if !errors.Is(err, ErrStorageFailure) || !errors.Is(err, abortBoom) || !errors.As(err, &sfErr) {
		t.Fatalf("cleanup failure = %v, want *StorageFailureError wrapping abortBoom", err)
	}
	if sfErr.ID != "wt-clean-fail" || len(sfErr.RetainedPaths) == 0 {
		t.Fatalf("unexpected StorageFailureError: %+v", sfErr)
	}
	// Abandoning an incomplete pre-backlink `Add` via Unlock + Remove succeeds (`REQ-worktree-add-guarantee`)!
	if err := reg.Unlock(ctx, worktree.TargetID("wt-clean-fail"), LockOptions{}); err != nil {
		t.Fatalf("Unlock(wt-clean-fail): %v", err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-clean-fail"), RemoveOptions{Force: false}); err != nil {
		t.Fatalf("Remove(wt-clean-fail) abandoned skeleton: %v", err)
	}
	if _, stErr := os.Lstat(filepath.Join(commonDir, "worktrees", "wt-clean-fail")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("wt-clean-fail still exists after Unlock+Remove: %v", stErr)
	}

	// 3. Pre-`.git` marker/backlink verification (`REQ-worktree-directory-add-marker-check`):
	// removing `locked` inside `beforeMarkerCheck` aborts BEFORE `.git` is published with OutcomeUnknownError!
	wt3Path := filepath.Join(root, "wt-tampered")
	var ouErr *OutcomeUnknownError
	_, _, err = reg.addWithHooks(ctx, AddOptions{
		Path:   wt3Path,
		ID:     "wt-tampered",
		Commit: emptyCommit.ID(),
	}, addHooks{
		beforeMarkerCheck: func(regDir, _ string) {
			_ = os.Remove(filepath.Join(regDir, "locked"))
		},
	})
	if !errors.Is(err, ErrOutcomeUnknown) || !errors.As(err, &ouErr) {
		t.Fatalf("tampered marker before .git = %v, want *OutcomeUnknownError", err)
	}
	if ouErr.ID != "wt-tampered" || ouErr.MarkerState != "absent" || ouErr.SecondaryPath != wt3Path {
		t.Fatalf("unexpected OutcomeUnknownError: %+v", ouErr)
	}
	if _, stErr := os.Lstat(filepath.Join(wt3Path, ".git")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf(".git must not be published when pre-publish marker check fails: %v", stErr)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-tampered"), RemoveOptions{Force: true}); err != nil {
		t.Fatalf("Remove(wt-tampered): %v", err)
	}

	// 4. Cancellation AFTER `.git` rename (`REQ-worktree-directory-cancel-after-change`)
	// finishes durability and removes `initializing\n`, reporting success!
	lateCtx, lateCancel := context.WithCancel(ctx)
	defer lateCancel()
	wt4Path := filepath.Join(root, "wt-late-cancel")
	_, reg4, err := reg.addWithHooks(lateCtx, AddOptions{
		Path:   wt4Path,
		ID:     "wt-late-cancel",
		Commit: emptyCommit.ID(),
	}, addHooks{
		afterDotGitRename: func(_, _ string) {
			lateCancel()
		},
	})
	if err != nil {
		t.Fatalf("late cancellation after .git rename should complete durably: %v", err)
	}
	if reg4.Locked || reg4.Initializing {
		t.Fatalf("expected initializing marker removed after late-cancel completion: %+v", reg4)
	}
}

func TestRegistryLockUnlockAndOperationStatePreservation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-not-registered-first",
		"REQ-worktree-directory-lock-path",
		"REQ-worktree-directory-lock-bytes",
		"REQ-worktree-directory-unlock",
		"REQ-worktree-directory-operation-paths",
		"REQ-worktree-directory-preserve-state",
		"REQ-worktree-directory-file-publication",
		"REQ-worktree-directory-success",
	)

	ctx, root, repo, reg, emptyCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
	defer func() { _ = Close(repo) }()

	// Lock & Unlock on an unregistered target report ErrNotRegistered ahead of cancelled context (`REQ-worktree-not-registered-first`).
	canceledPreCtx, cancelPre := context.WithCancel(ctx)
	cancelPre()
	if err := reg.Lock(canceledPreCtx, worktree.TargetID("missing"), "r", LockOptions{}); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("Lock(missing, canceled) = %v, want ErrNotRegistered", err)
	}
	if err := reg.Unlock(canceledPreCtx, worktree.TargetID("missing"), LockOptions{}); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("Unlock(missing, canceled) = %v, want ErrNotRegistered", err)
	}

	// Lock & unlock main worktree (`<CommonDir>/locked`).
	if err := reg.Lock(ctx, worktree.MainTarget(), "main-hold", LockOptions{}); err != nil {
		t.Fatalf("Lock main: %v", err)
	}
	lockMainBytes, err := os.ReadFile(filepath.Join(reg.Layout().CommonDir, "locked"))
	if err != nil || string(lockMainBytes) != "main-hold" {
		t.Fatalf("main locked bytes = (%q, %v)", lockMainBytes, err)
	}
	if err := reg.Unlock(ctx, worktree.MainTarget(), LockOptions{}); err != nil {
		t.Fatalf("Unlock main: %v", err)
	}
	// Idempotent unlock when absent (`REQ-worktree-directory-unlock`).
	if err := reg.Unlock(ctx, worktree.MainTarget(), LockOptions{}); err != nil {
		t.Fatalf("idempotent Unlock main: %v", err)
	}

	// Add linked worktree and populate `MERGE_HEAD` + `FETCH_HEAD` in `<regDir>`.
	wtPath := filepath.Join(root, "wt-state")
	_, addedReg, err := reg.Add(ctx, AddOptions{
		Path:   wtPath,
		ID:     "wt-state",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	mergeHeadBytes := []byte(emptyCommit.ID().String() + "\n")
	fetchHeadBytes := []byte(emptyCommit.ID().String() + "\t\tbranch 'feature' of https://example.com/repo\n")
	if err := os.WriteFile(filepath.Join(addedReg.GitDir, "MERGE_HEAD"), mergeHeadBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(addedReg.GitDir, "FETCH_HEAD"), fetchHeadBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Empty reason lock -> replace with verbatim multi-line reason -> move -> unlock -> list!
	if err := reg.Lock(ctx, worktree.TargetID("wt-state"), "", LockOptions{}); err != nil {
		t.Fatalf("Lock empty reason: %v", err)
	}
	rawEmpty, err := os.ReadFile(filepath.Join(addedReg.GitDir, "locked"))
	if err != nil || len(rawEmpty) != 0 {
		t.Fatalf("empty reason locked = (%q, %v)", rawEmpty, err)
	}
	verbatimReason := "line 1\nline 2 without trailing newline"
	if err := reg.Lock(ctx, worktree.TargetID("wt-state"), verbatimReason, LockOptions{}); err != nil {
		t.Fatalf("Lock replace reason: %v", err)
	}
	rawReplaced, err := os.ReadFile(filepath.Join(addedReg.GitDir, "locked"))
	if err != nil || string(rawReplaced) != verbatimReason {
		t.Fatalf("replaced locked = (%q, %v), want %q", rawReplaced, err, verbatimReason)
	}
	if err := os.Chmod(filepath.Join(addedReg.GitDir, "locked"), 0o444); err != nil {
		t.Fatalf("Chmod(0o444 locked): %v", err)
	}
	if err := reg.Unlock(ctx, worktree.TargetID("wt-state"), LockOptions{}); err != nil {
		t.Fatalf("Unlock linked: %v", err)
	}

	movedPath := filepath.Join(root, "wt-state-moved")
	if _, err := reg.Move(ctx, worktree.TargetID("wt-state"), movedPath, MoveOptions{}); err != nil {
		t.Fatalf("Move with active state files: %v", err)
	}
	if _, err := reg.ListRegistrations(ctx); err != nil {
		t.Fatal(err)
	}

	// Verify `MERGE_HEAD` and `FETCH_HEAD` bytes are 100% unchanged!
	gotMH, err := os.ReadFile(filepath.Join(addedReg.GitDir, "MERGE_HEAD"))
	if err != nil || !bytes.Equal(gotMH, mergeHeadBytes) {
		t.Fatalf("MERGE_HEAD mutated: (%q, %v)", gotMH, err)
	}
	gotFH, err := os.ReadFile(filepath.Join(addedReg.GitDir, "FETCH_HEAD"))
	if err != nil || !bytes.Equal(gotFH, fetchHeadBytes) {
		t.Fatalf("FETCH_HEAD mutated: (%q, %v)", gotFH, err)
	}
}

func TestRegistryMoveRefusalOrderStepsAndInterruptedPhases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-not-registered-first",
		"REQ-worktree-directory-move-check",
		"REQ-worktree-directory-move-unsupported",
		"REQ-worktree-directory-move-tree",
		"REQ-worktree-directory-move-links",
		"REQ-worktree-directory-move-durable",
		"REQ-worktree-directory-move-interrupted",
		"REQ-worktree-directory-submodules-refuse",
		"REQ-worktree-directory-location-ownership",
		"REQ-worktree-directory-precedence",
		"REQ-worktree-directory-cancel-after-change",
	)

	ctx, root, repo, reg, emptyCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
	defer func() { _ = Close(repo) }()

	wtPath := filepath.Join(root, "wt-move")
	_, addedReg, err := reg.Add(ctx, AddOptions{
		Path:   wtPath,
		ID:     "wt-move",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	occupiedDst := filepath.Join(root, "occupied")
	if err := os.WriteFile(occupiedDst, []byte("busy"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. NotRegistered ahead of cancelled ctx -> cancelled ctx -> Main -> Locked -> Exists -> Submodules -> LocationMismatch!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reg.Move(canceledCtx, worktree.TargetID("missing"), filepath.Join(root, "x"), MoveOptions{}); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("Move(missing, canceled) = %v, want ErrNotRegistered", err)
	}
	if _, err := reg.Move(canceledCtx, worktree.TargetID("wt-move"), filepath.Join(root, "x"), MoveOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Move(registered, canceled) = %v, want context.Canceled", err)
	}
	if _, err := reg.Move(ctx, worktree.MainTarget(), occupiedDst, MoveOptions{}); !errors.Is(err, worktree.ErrMainWorktreeRefused) {
		t.Fatalf("Move(main) = %v, want ErrMainWorktreeRefused", err)
	}

	// Plant submodule under `<regDir>/modules/sub` AND lock `wt-move` AND target `occupiedDst`:
	// Locked -> Exists -> Submodules -> LocationMismatch!
	subModDir := filepath.Join(addedReg.GitDir, "modules", "sub")
	if err := os.MkdirAll(subModDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := reg.Lock(ctx, worktree.TargetID("wt-move"), "locked", LockOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Move(ctx, worktree.TargetID("wt-move"), occupiedDst, MoveOptions{}); !errors.Is(err, worktree.ErrWorktreeLocked) {
		t.Fatalf("locked Move to occupied = %v, want ErrWorktreeLocked", err)
	}
	if err := reg.Unlock(ctx, worktree.TargetID("wt-move"), LockOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Move(ctx, worktree.TargetID("wt-move"), occupiedDst, MoveOptions{}); !errors.Is(err, worktree.ErrWorktreeExists) {
		t.Fatalf("unlocked Move to occupied (with submodules) = %v, want ErrWorktreeExists", err)
	}
	freshDst := filepath.Join(root, "fresh-dst")
	var subErr *WorktreeHasSubmodulesError
	if _, err := reg.Move(ctx, worktree.TargetID("wt-move"), freshDst, MoveOptions{}); !errors.Is(err, ErrWorktreeHasSubmodules) || !errors.As(err, &subErr) {
		t.Fatalf("Move with modules/sub = %v, want *WorktreeHasSubmodulesError", err)
	}
	if err := os.RemoveAll(filepath.Join(addedReg.GitDir, "modules")); err != nil {
		t.Fatal(err)
	}

	// Corrupt `<wtPath>/.git` to point elsewhere -> ErrWorktreeLocationMismatch!
	if err := os.WriteFile(filepath.Join(wtPath, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Move(ctx, worktree.TargetID("wt-move"), freshDst, MoveOptions{}); !errors.Is(err, ErrWorktreeLocationMismatch) {
		t.Fatalf("Move with mismatched .git = %v, want ErrWorktreeLocationMismatch", err)
	}
	// Restore `.git` via Repair!
	if _, err := reg.Repair(ctx, worktree.TargetID("wt-move"), wtPath, RepairOptions{}); err != nil {
		t.Fatalf("Repair wt-move: %v", err)
	}

	// 2. Fault injection between Step 1 (`rename-storage`) and Step 2 (`.git`) -> OutcomeUnknownError + Repair!
	step1Dst := filepath.Join(root, "step1-dst")
	var ouErr *OutcomeUnknownError
	_, err = reg.moveWithHooks(ctx, worktree.TargetID("wt-move"), step1Dst, MoveOptions{}, moveHooks{
		afterStorageRename: func(_, _ string) error {
			return errors.New("interrupted after storage rename")
		},
	})
	if !errors.Is(err, ErrOutcomeUnknown) || !errors.As(err, &ouErr) || !slices.Equal(ouErr.Completed, []string{"rename-storage"}) {
		t.Fatalf("afterStorageRename failure = (%v, %+v), want Completed=[rename-storage]", err, ouErr)
	}
	// Repair completes the links cleanly!
	if _, err := reg.Repair(ctx, worktree.TargetID("wt-move"), step1Dst, RepairOptions{}); err != nil {
		t.Fatalf("Repair after interrupted Step 1: %v", err)
	}

	// 3. Fault injection between Step 2 (`.git`) and Step 3 (`gitdir`) -> OutcomeUnknownError + Relative Repair!
	step2Dst := filepath.Join(root, "sub", "step2-dst")
	ouErr = nil
	_, err = reg.moveWithHooks(ctx, worktree.TargetID("wt-move"), step2Dst, MoveOptions{RelativePaths: true}, moveHooks{
		afterDotGitPublish: func(_, _ string) error {
			return errors.New("interrupted after .git publish")
		},
	})
	if !errors.Is(err, ErrOutcomeUnknown) || !errors.As(err, &ouErr) || !slices.Equal(ouErr.Completed, []string{"rename-storage", ".git"}) {
		t.Fatalf("afterDotGitPublish failure = (%v, %+v), want Completed=[rename-storage .git]", err, ouErr)
	}
	repaired, err := reg.Repair(ctx, worktree.TargetID("wt-move"), step2Dst, RepairOptions{RelativePaths: true})
	if err != nil || repaired.Unreachable || repaired.WorktreePath != step2Dst {
		t.Fatalf("Repair relative after Step 2 = (%+v, %v)", repaired, err)
	}

	// 4. Late cancellation after Step 1 (`rename-storage`) finishes durability and reports success (`REQ-worktree-directory-cancel-after-change`)!
	lateMoveDst := filepath.Join(root, "late-cancel-dst")
	lateMoveCtx, lateMoveCancel := context.WithCancel(ctx)
	defer lateMoveCancel()
	movedLate, err := reg.moveWithHooks(lateMoveCtx, worktree.TargetID("wt-move"), lateMoveDst, MoveOptions{}, moveHooks{
		afterStorageRename: func(_, _ string) error {
			lateMoveCancel()
			return nil
		},
	})
	if err != nil || movedLate.Unreachable || movedLate.WorktreePath != lateMoveDst {
		t.Fatalf("Move with late cancel after Step 1 = (%+v, %v)", movedLate, err)
	}
}

func TestRegistryRemoveHoldOrderSubmodulesOwnershipOrderingAndResume(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-remove-check",
		"REQ-worktree-directory-remove-refresh",
		"REQ-worktree-directory-remove-unavailable",
		"REQ-worktree-directory-refresh-failure",
		"REQ-worktree-directory-remove-exclusion",
		"REQ-worktree-directory-remove-marker",
		"REQ-worktree-directory-remove-order",
		"REQ-worktree-directory-remove-partial",
		"REQ-worktree-directory-hold-order",
		"REQ-repository-directory-ref-lifecycle",
	)

	ctx, root, repo, reg, emptyCommit, fileCommit, blobID := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "alt-refs")
	defer func() { _ = Close(repo) }()
	refRoot := reg.Layout().ReferenceStorageRoot()

	wtPath := filepath.Join(root, "wt-rm")
	wt, addedReg, err := reg.Add(ctx, AddOptions{
		Path:   wtPath,
		ID:     "wt-rm",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	wtRefDir := filepath.Join(refRoot, "worktrees", "wt-rm")

	// 1. Lock contention on `index.lock` and `HEAD.lock` (`REQ-worktree-directory-remove-exclusion`).
	idxLock, err := lockfile.Acquire(ctx, filepath.Join(addedReg.GitDir, "index"), lockfile.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-rm"), RemoveOptions{WaitBound: 0}); !errors.Is(err, index.ErrLockHeld) {
		t.Fatalf("Remove with held index.lock = %v, want index.ErrLockHeld", err)
	}
	_ = idxLock.Rollback()

	headLock, err := lockfile.Acquire(ctx, filepath.Join(wtRefDir, "HEAD"), lockfile.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-rm"), RemoveOptions{WaitBound: 0}); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("Remove with held HEAD.lock = %v, want reference.ErrLockHeld", err)
	}
	_ = headLock.Rollback()

	// 2. Corrupt `index` or `HEAD` aborts BEFORE any deletion even with Force: true (`REQ-worktree-directory-refresh-failure`)!
	origIdx, err := os.ReadFile(filepath.Join(addedReg.GitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(addedReg.GitDir, "index"), []byte("corrupt-dirc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-rm"), RemoveOptions{Force: true}); !errors.Is(err, index.ErrCorrupt) {
		t.Fatalf("Remove(Force:true) with corrupt index = %v, want index.ErrCorrupt", err)
	}
	if err := os.WriteFile(filepath.Join(addedReg.GitDir, "index"), origIdx, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Populated `0160000` gitlink in index refuses Remove EVEN WITH Force: true (`REQ-worktree-directory-submodules-refuse`)!
	subIdx := index.New(object.SHA1)
	if err := subIdx.Set(index.Entry{
		Path:  "submod",
		Mode:  object.ModeGitlink,
		ID:    fileCommit.ID(),
		Stage: index.StageMerged,
	}); err != nil {
		t.Fatal(err)
	}
	idxLease, err := wt.IndexStore().LockIndex(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idxLease.Commit(ctx, subIdx); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtPath, "submod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "submod", ".git"), []byte("gitdir: /tmp/sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-rm"), RemoveOptions{Force: true}); !errors.Is(err, ErrWorktreeHasSubmodules) {
		t.Fatalf("Remove(Force:true) with populated gitlink = %v, want ErrWorktreeHasSubmodules", err)
	}
	// Reset index to empty and leave an untracked file in `wtPath`.
	if err := os.RemoveAll(filepath.Join(wtPath, "submod")); err != nil {
		t.Fatal(err)
	}
	idxLease2, err := wt.IndexStore().LockIndex(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idxLease2.Commit(ctx, index.New(object.SHA1)); err != nil {
		t.Fatal(err)
	}
	_ = blobID

	if err := os.WriteFile(filepath.Join(wtPath, "a-user.txt"), []byte("local work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "z-user.txt"), []byte("more work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Unforced Remove refuses with ErrWouldLoseWork.
	if err := reg.Remove(ctx, worktree.TargetID("wt-rm"), RemoveOptions{Force: false}); !errors.Is(err, worktree.ErrWouldLoseWork) {
		t.Fatalf("unforced Remove with untracked files = %v, want ErrWouldLoseWork", err)
	}

	// 4. Verify removal ordering & resumability (`REQ-worktree-directory-remove-marker`,
	// `REQ-worktree-directory-remove-order`, `REQ-worktree-directory-remove-partial`,
	// `REQ-repository-directory-ref-lifecycle`):
	//   - `removing` marker exists before first unlink
	//   - `.git` in `wtPath` is unlinked AFTER all working files (`a-user.txt`, `z-user.txt`)
	//   - routed `<refRoot>/worktrees/wt-rm` is unlinked BEFORE `<CommonDir>/worktrees/wt-rm`
	//   - interrupting after `.git` is unlinked leaves `wtPath` without `.git` under `removing` marker,
	//     and retrying `Remove` accepts missing `.git` under the marker and completes removal!
	var unlinkOrder []string
	failOnRouted := true
	err = reg.removeWithHooks(ctx, worktree.TargetID("wt-rm"), RemoveOptions{Force: true}, removeHooks{
		afterMarker: func(regDir string) error {
			if _, mErr := os.Stat(filepath.Join(regDir, "removing")); mErr != nil {
				return fmt.Errorf("expected removing marker before unlinks: %v", mErr)
			}
			return nil
		},
		onUnlinkStorage: func(p string) error {
			unlinkOrder = append(unlinkOrder, p)
			if failOnRouted && p == wtRefDir {
				return errors.New("simulated stop before routed-ref rmdir")
			}
			return nil
		},
	})
	var sfErr *StorageFailureError
	if !errors.Is(err, ErrStorageFailure) || !errors.As(err, &sfErr) {
		t.Fatalf("interrupted Remove = %v, want *StorageFailureError", err)
	}
	if sfErr.ID != "wt-rm" || len(sfErr.RemovedPaths) == 0 || !slices.Contains(sfErr.RetainedPaths, addedReg.GitDir) {
		t.Fatalf("unexpected partial StorageFailureError: %+v", sfErr)
	}
	// Verify `.git` was unlinked AFTER both user files!
	idxDotGit := slices.Index(unlinkOrder, filepath.Join(wtPath, ".git"))
	idxUserA := slices.Index(unlinkOrder, filepath.Join(wtPath, "a-user.txt"))
	idxUserZ := slices.Index(unlinkOrder, filepath.Join(wtPath, "z-user.txt"))
	if idxDotGit < 0 || idxUserA < 0 || idxUserZ < 0 || idxDotGit < idxUserA || idxDotGit < idxUserZ {
		t.Fatalf(".git was not unlinked after working files: order=%v", unlinkOrder)
	}
	// Verify `<CommonDir>/worktrees/wt-rm` STILL exists (routed refs are deleted BEFORE registration)!
	if _, stErr := os.Stat(addedReg.GitDir); stErr != nil {
		t.Fatalf("registration deleted before routed refs: %v", stErr)
	}

	// Retry `Remove` without hooks -> completes cleanly!
	failOnRouted = false
	unlinkOrder = nil
	if err := reg.removeWithHooks(ctx, worktree.TargetID("wt-rm"), RemoveOptions{Force: true}, removeHooks{
		onUnlinkStorage: func(p string) error {
			unlinkOrder = append(unlinkOrder, p)
			return nil
		},
	}); err != nil {
		t.Fatalf("resumed Remove failed: %v", err)
	}
	idxRouted := slices.Index(unlinkOrder, wtRefDir)
	idxReg := slices.Index(unlinkOrder, addedReg.GitDir)
	if idxRouted < 0 || idxReg < 0 || idxRouted > idxReg {
		t.Fatalf("expected routed ref dir deleted BEFORE registration dir, got order=%v", unlinkOrder)
	}

	// 5. Removing an unavailable worktree (`REQ-worktree-directory-remove-unavailable`).
	wtGonePath := filepath.Join(root, "wt-gone")
	wtGone, _, err := reg.Add(ctx, AddOptions{
		Path:   wtGonePath,
		ID:     "wt-gone",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := wtGone.Workspace().(interface{ Close() error }); ok {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(wtGonePath); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-gone"), RemoveOptions{Force: false}); err != nil {
		t.Fatalf("unforced Remove of clean unavailable worktree: %v", err)
	}

	// 6. Removing a registered worktree whose `.git` backlink file is marked read-only (`0o444`).
	wtROPath := filepath.Join(root, "wt-ro-dotgit")
	if _, _, err := reg.Add(ctx, AddOptions{
		Path:   wtROPath,
		ID:     "wt-ro-dotgit",
		Commit: emptyCommit.ID(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(wtROPath, ".git"), 0o444); err != nil {
		t.Fatalf("Chmod(0o444 .git): %v", err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-ro-dotgit"), RemoveOptions{Force: false}); err != nil {
		t.Fatalf("Remove worktree with 0o444 .git link: %v", err)
	}
}

func TestRegistryPruneCutoffRetainReasonsResidueAndOrder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-prune-input",
		"REQ-worktree-directory-prune-select",
		"REQ-worktree-directory-prune-report",
		"REQ-worktree-directory-prune-refresh",
		"REQ-worktree-directory-prune-delete",
		"REQ-worktree-directory-prune-guarantee",
		"REQ-worktree-directory-prune-unknown",
		"REQ-worktree-directory-refresh-failure",
		"REQ-worktree-directory-cancel-after-change",
		"REQ-worktree-directory-roots",
		"REQ-repository-directory-ref-lifecycle",
		"REQ-repository-directory-ref-residue",
	)

	ctx, root, repo, reg, emptyCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "alt-refs")
	defer func() { _ = Close(repo) }()
	refRoot := reg.Layout().ReferenceStorageRoot()

	// Create 5 linked worktrees:
	//  1. `wt-reach`: reachable -> retained (`PruneRetainReachable`)
	//  2. `wt-locked`: missing storage, locked -> retained (`PruneRetainLocked`)
	//  3. `wt-recent`: missing storage, index mtime in future -> retained (`PruneRetainNewerThanCutoff`)
	//  4. `wt-corrupt`: missing storage, corrupt index -> retained (`PruneRetainUnreadable`) + error reported
	//  5. `wt-stale`: missing storage, old index + symlink inside `<regDir>` -> withdrawn!
	mkWT := func(id string) (string, Registration, *worktree.Worktree) {
		p := filepath.Join(root, id)
		wt, r, err := reg.Add(ctx, AddOptions{
			Path:   p,
			ID:     id,
			Commit: emptyCommit.ID(),
		})
		if err != nil {
			t.Fatalf("Add(%s): %v", id, err)
		}
		return p, r, wt
	}
	removeWTDir := func(p string, wt *worktree.Worktree) {
		if c, ok := wt.Workspace().(interface{ Close() error }); ok {
			if err := c.Close(); err != nil {
				t.Fatalf("close workspace %s: %v", p, err)
			}
		}
		if err := os.RemoveAll(p); err != nil {
			t.Fatalf("RemoveAll(%s): %v", p, err)
		}
	}
	_, _, _ = mkWT("wt-reach")
	pLocked, _, wtLocked := mkWT("wt-locked")
	if err := reg.Lock(ctx, worktree.TargetID("wt-locked"), "usb", LockOptions{}); err != nil {
		t.Fatal(err)
	}
	removeWTDir(pLocked, wtLocked)

	pRecent, rRecent, wtRecent := mkWT("wt-recent")
	removeWTDir(pRecent, wtRecent)
	futureTime := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(filepath.Join(rRecent.GitDir, "index"), futureTime, futureTime); err != nil {
		t.Fatal(err)
	}

	// Verify ReachabilityRoots while `wt-recent` is unavailable (`REQ-worktree-directory-roots`)!
	orphanBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("unavailable-wt-root"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, orphanBlob); err != nil {
		t.Fatal(err)
	}
	recentIdxStore, err := OpenIndex(ctx, rRecent.GitDir, object.SHA1, DefaultIndexOptions())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := recentIdxStore.LockIndex(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	idxWithOrphan := index.New(object.SHA1)
	_ = idxWithOrphan.Set(index.Entry{Path: "orphan.txt", Mode: object.ModeRegular, ID: orphanBlob.ID(), Stage: index.StageMerged})
	if _, err := lease.Commit(ctx, idxWithOrphan); err != nil {
		t.Fatal(err)
	}
	_ = recentIdxStore.Close()
	if err := os.Chtimes(filepath.Join(rRecent.GitDir, "index"), futureTime, futureTime); err != nil {
		t.Fatal(err)
	}
	liveRoots, err := repo.ReachabilityRoots(ctx)
	if err != nil {
		t.Fatalf("ReachabilityRoots with unavailable worktree: %v", err)
	}
	if !slices.Contains(liveRoots, orphanBlob.ID()) {
		t.Fatalf("expected unavailable worktree index blob in ReachabilityRoots, got %v", liveRoots)
	}

	pCorrupt, rCorrupt, wtCorrupt := mkWT("wt-corrupt")
	removeWTDir(pCorrupt, wtCorrupt)
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.WriteFile(filepath.Join(rCorrupt.GitDir, "index"), []byte("bad-index"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(rCorrupt.GitDir, "index"), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	pStale, rStale, wtStale := mkWT("wt-stale")
	removeWTDir(pStale, wtStale)
	if err := os.Chtimes(filepath.Join(rStale.GitDir, "index"), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	// Plant a symlink inside `rStale.GitDir` pointing to an external canary file
	// to verify `Prune` unlinks the symlink without following it (`REQ-worktree-directory-prune-delete`)!
	canary := filepath.Join(root, "canary.txt")
	if err := os.WriteFile(canary, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canary, filepath.Join(rStale.GitDir, "sym-canary")); err != nil {
		t.Fatal(err)
	}

	// Plant unowned `<refRoot>/worktrees/orphan-residue` (`REQ-repository-directory-ref-residue`).
	orphanResidue := filepath.Join(refRoot, "worktrees", "orphan-residue")
	if err := os.MkdirAll(orphanResidue, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanResidue, "HEAD"), []byte(emptyCommit.ID().String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify InquirePrune matches Prune selection without deleting anything!
	cutoff := time.Now()
	inq, err := reg.InquirePrune(ctx, cutoff)
	if err != nil {
		t.Fatalf("InquirePrune: %v", err)
	}
	var elIDs []string
	for _, e := range inq.Eligible {
		elIDs = append(elIDs, e.ID)
	}
	if !slices.Contains(elIDs, "wt-stale") || slices.Contains(elIDs, "wt-recent") || slices.Contains(elIDs, "wt-locked") || slices.Contains(elIDs, "wt-reach") {
		t.Fatalf("unexpected InquirePrune Eligible: %v", elIDs)
	}

	// Run Prune and verify registration dir is withdrawn BEFORE routed ref dir (`REQ-repository-directory-ref-lifecycle`)!
	var regDeletedBeforeRouted bool
	staleRoutedDir := filepath.Join(refRoot, "worktrees", "wt-stale")
	rep, pruneErr := reg.pruneWithHooks(ctx, cutoff, PruneOptions{}, pruneHooks{
		onUnlink: func(p string) error {
			if p == rStale.GitDir {
				if _, stErr := os.Stat(staleRoutedDir); stErr == nil {
					regDeletedBeforeRouted = true
				}
			}
			return nil
		},
	})
	if !errors.Is(pruneErr, index.ErrCorrupt) {
		t.Fatalf("Prune error = %v, want index.ErrCorrupt from wt-corrupt", pruneErr)
	}
	if !regDeletedBeforeRouted {
		t.Fatal("expected Prune to withdraw <CommonDir>/worktrees/wt-stale BEFORE deleting routed <refRoot>/worktrees/wt-stale")
	}
	if len(rep.Withdrawn) != 1 || rep.Withdrawn[0].ID != "wt-stale" {
		t.Fatalf("unexpected Prune Withdrawn: %+v", rep.Withdrawn)
	}
	if !slices.Contains(rep.RemovedResidue, orphanResidue) {
		t.Fatalf("expected RemovedResidue to contain %q, got %v", orphanResidue, rep.RemovedResidue)
	}
	if _, err := os.Stat(canary); err != nil {
		t.Fatalf("Prune followed symlink and harmed external canary: %v", err)
	}
	reasons := make(map[string]worktree.PruneRetainKind)
	for _, r := range rep.Retained {
		reasons[r.ID] = r.Reason
	}
	if reasons["wt-reach"] != PruneRetainReachable ||
		reasons["wt-locked"] != PruneRetainLocked ||
		reasons["wt-recent"] != PruneRetainNewerThanCutoff ||
		reasons["wt-corrupt"] != PruneRetainUnreadable {
		t.Fatalf("unexpected Retained reasons: %+v", rep.Retained)
	}

	// MaxPruneCutoff (`--expire=now`) + late cancellation after Step 1 stops cleanly between steps
	// reporting Withdrawn + Unattempted (`REQ-worktree-directory-prune-input`, `REQ-worktree-directory-cancel-after-change`)!
	_ = os.Remove(filepath.Join(rCorrupt.GitDir, "index"))
	pruneCancelCtx, pruneCancel := context.WithCancel(ctx)
	defer pruneCancel()
	repMidCancel, midCancelErr := reg.pruneWithHooks(pruneCancelCtx, MaxPruneCutoff(), PruneOptions{}, pruneHooks{
		afterStep: func(_ string) {
			pruneCancel()
		},
	})
	if !errors.Is(midCancelErr, context.Canceled) || len(repMidCancel.Withdrawn) != 1 || len(repMidCancel.Unattempted) != 1 || len(repMidCancel.Failed) != 0 {
		t.Fatalf("Prune mid-step cancel = (withdrawn=%v unattempted=%v failed=%v err=%v), want 1 withdrawn + 1 unattempted + Canceled",
			repMidCancel.Withdrawn, repMidCancel.Unattempted, repMidCancel.Failed, midCancelErr)
	}
	repRem, err := reg.Prune(ctx, MaxPruneCutoff(), PruneOptions{})
	if err != nil {
		t.Fatalf("Prune(MaxPruneCutoff): %v", err)
	}
	allWithdrawn := []string{repMidCancel.Withdrawn[0].ID}
	for _, w := range repRem.Withdrawn {
		allWithdrawn = append(allWithdrawn, w.ID)
	}
	if !slices.Contains(allWithdrawn, "wt-recent") || !slices.Contains(allWithdrawn, "wt-corrupt") {
		t.Fatalf("MaxPruneCutoff Withdrawn = %v, want wt-recent and wt-corrupt", allWithdrawn)
	}
}

func TestRegistryRepairCoordinationAndRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-not-registered-first",
		"REQ-worktree-directory-repair-explicit",
		"REQ-worktree-directory-repair-main",
		"REQ-worktree-directory-repair-check",
		"REQ-worktree-directory-repair-links",
		"REQ-worktree-directory-repair-partial",
		"REQ-worktree-directory-cancel-after-change",
		"REQ-worktree-directory-coordination",
		"REQ-worktree-directory-coordination-read",
		"REQ-worktree-directory-coordination-bound",
		"REQ-worktree-directory-barrier-refs",
		"REQ-worktree-directory-barrier-files",
		"REQ-worktree-directory-barrier-races",
	)

	ctx, root, repo, reg, emptyCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
	defer func() { _ = Close(repo) }()

	// 1. Repair refusals: NotRegistered ahead of cancelled ctx; Main refused with ErrInvalidWorktreeInput;
	// existing `.git` directory or foreign `.git` file refused with ErrWorktreeLocationMismatch!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reg.Repair(canceledCtx, worktree.TargetID("missing"), root, RepairOptions{}); !errors.Is(err, worktree.ErrNotRegistered) {
		t.Fatalf("Repair(missing, canceled) = %v, want ErrNotRegistered", err)
	}
	if _, err := reg.Repair(ctx, worktree.MainTarget(), reg.Layout().WorktreeRoot, RepairOptions{}); !errors.Is(err, ErrInvalidWorktreeInput) {
		t.Fatalf("Repair(main) = %v, want ErrInvalidWorktreeInput", err)
	}

	wtA := filepath.Join(root, "wt-a")
	wtAObj, regA, err := reg.Add(ctx, AddOptions{Path: wtA, ID: "wt-a", Commit: emptyCommit.ID()})
	if err != nil {
		t.Fatal(err)
	}
	wtB := filepath.Join(root, "wt-b")
	if _, _, err := reg.Add(ctx, AddOptions{Path: wtB, ID: "wt-b", Commit: emptyCommit.ID()}); err != nil {
		t.Fatal(err)
	}
	// Attempting to repair `wt-a` pointing at `wt-b`'s storage directory MUST refuse with ErrWorktreeLocationMismatch!
	if _, err := reg.Repair(ctx, worktree.TargetID("wt-a"), wtB, RepairOptions{}); !errors.Is(err, ErrWorktreeLocationMismatch) {
		t.Fatalf("Repair wt-a onto wt-b storage = %v, want ErrWorktreeLocationMismatch", err)
	}
	// Attempting to repair `wt-a` onto a standalone repository directory (`.git` is a directory) MUST refuse!
	if _, err := reg.Repair(ctx, worktree.TargetID("wt-a"), reg.Layout().WorktreeRoot, RepairOptions{}); !errors.Is(err, ErrWorktreeLocationMismatch) {
		t.Fatalf("Repair wt-a onto .git directory = %v, want ErrWorktreeLocationMismatch", err)
	}

	// Manually move `wt-a` externally with `os.Rename` and delete its `.git` file -> Repair restores links!
	if c, ok := wtAObj.Workspace().(interface{ Close() error }); ok {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	manualDst := filepath.Join(root, "wt-a-manual")
	if err := os.Rename(wtA, manualDst); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(manualDst, ".git")); err != nil {
		t.Fatal(err)
	}
	// Partial failure hook after Step 1 (`.git` publish) reports OutcomeUnknownError (`REQ-worktree-directory-repair-partial`).
	if _, err := reg.repairWithHooks(ctx, worktree.TargetID("wt-a"), manualDst, RepairOptions{}, repairHooks{
		afterDotGitPublish: func(_, _ string) error {
			return errors.New("interrupted before gitdir")
		},
	}); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("partial repair = %v, want ErrOutcomeUnknown", err)
	}
	repaired, err := reg.Repair(ctx, worktree.TargetID("wt-a"), manualDst, RepairOptions{})
	if err != nil || repaired.Unreachable || repaired.WorktreePath != manualDst || repaired.GitDir != regA.GitDir {
		t.Fatalf("Repair manualDst = (%+v, %v)", repaired, err)
	}
	// Late cancellation after Step 1 (`.git` publish) finishes Step 2 (`gitdir`) and succeeds (`REQ-worktree-directory-cancel-after-change`)!
	lateRepairCtx, lateRepairCancel := context.WithCancel(ctx)
	defer lateRepairCancel()
	repairedLate, err := reg.repairWithHooks(lateRepairCtx, worktree.TargetID("wt-a"), manualDst, RepairOptions{}, repairHooks{
		afterDotGitPublish: func(_, _ string) error {
			lateRepairCancel()
			return nil
		},
	})
	if err != nil || repairedLate.Unreachable || repairedLate.WorktreePath != manualDst {
		t.Fatalf("Repair with late cancel after .git publish = (%+v, %v)", repairedLate, err)
	}

	// 2. Coherent read retry (`onScan` crossing simulation) & `WaitBound` lock-held timeout
	// (`REQ-worktree-directory-coordination-read`, `REQ-worktree-directory-coordination-bound`).
	attempts := 0
	listed, err := reg.ListRegistrationsWithOptions(ctx, ListOptions{
		WaitBound: time.Second,
		onScan: func(attempt int) {
			attempts = attempt + 1
			if attempt == 0 {
				// Simulate concurrent external writer mutating `locked` mid-scan!
				_ = os.WriteFile(filepath.Join(regA.GitDir, "locked"), []byte("crossed"), 0o644)
			}
		},
	})
	if err != nil || attempts < 2 {
		t.Fatalf("expected ListRegistrationsWithOptions to retry on mid-scan change: attempts=%d err=%v", attempts, err)
	}
	var sawCrossed bool
	for _, r := range listed {
		if r.ID == "wt-a" && r.Locked && r.LockReason == "crossed" {
			sawCrossed = true
		}
	}
	if !sawCrossed {
		t.Fatalf("coherent retry did not observe updated lock state: %+v", listed)
	}
	_ = reg.Unlock(ctx, worktree.TargetID("wt-a"), LockOptions{})

	// Hold exclusive `wtCoord` in-process -> `ListRegistrationsWithOptions` with short `WaitBound`
	// returns `*reference.LockHeldError` carrying obstructing registration path!
	coord := getCommonDirCoord(reg.Layout().CommonDir)
	_, relExcl, err := coord.wtCoord.acquireExclusive(ctx, time.Second, regA.GitDir)
	if err != nil {
		t.Fatal(err)
	}
	var lhErr *reference.LockHeldError
	_, listHeldErr := reg.ListRegistrationsWithOptions(ctx, ListOptions{WaitBound: 5 * time.Millisecond})
	relExcl()
	if !errors.Is(listHeldErr, reference.ErrLockHeld) || !errors.As(listHeldErr, &lhErr) || lhErr.Path != regA.GitDir {
		t.Fatalf("ListRegistrationsWithOptions under exclusive hold = (%v, %+v), want LockHeldError(%q)", listHeldErr, lhErr, regA.GitDir)
	}

	// 3. Concurrent cooperating registry operations (`Add`, `Lock`, `Unlock`, `ListRegistrations`)
	// + `MigrateRefFormat` hold-order safety (`REQ-worktree-directory-coordination`, `REQ-worktree-directory-hold-order`).
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			id := fmt.Sprintf("conc-%d", worker)
			wtDir := filepath.Join(root, id)
			if _, _, err := reg.Add(ctx, AddOptions{
				Path:      wtDir,
				ID:        id,
				Commit:    emptyCommit.ID(),
				WaitBound: 5 * time.Second,
			}); err != nil {
				errCh <- err
				return
			}
			if err := reg.Lock(ctx, worktree.TargetID(id), "w", LockOptions{WaitBound: 5 * time.Second}); err != nil {
				errCh <- err
				return
			}
			if _, err := reg.ListRegistrationsWithOptions(ctx, ListOptions{WaitBound: 5 * time.Second}); err != nil {
				errCh <- err
				return
			}
			if err := reg.Unlock(ctx, worktree.TargetID(id), LockOptions{WaitBound: 5 * time.Second}); err != nil {
				errCh <- err
				return
			}
			if err := reg.Remove(ctx, worktree.TargetID(id), RemoveOptions{WaitBound: 5 * time.Second}); err != nil {
				errCh <- err
				return
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent registry op failed: %v", cErr)
	}

	// 4. Concurrent lockfile barrier serialization on linked worktree references,
	// index, and operation-state files (`REQ-worktree-directory-barrier-refs`,
	// `REQ-worktree-directory-barrier-files`, `REQ-worktree-directory-barrier-races`).
	barrierWT, barrierReg, err := reg.Add(ctx, AddOptions{
		Path:   filepath.Join(root, "wt-barrier"),
		ID:     "wt-barrier",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var bWG sync.WaitGroup
	bErrCh := make(chan error, 8)
	for g := range 4 {
		bWG.Add(1)
		go func(worker int) {
			defer bWG.Done()
			privRef := reference.MustNewName(fmt.Sprintf("refs/worktree/w-%d", worker))
			if _, err := barrierWT.References().Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: privRef,
					Old:  reference.ExpectAny(),
					New:  reference.SetDirect(emptyCommit.ID()),
				}},
			}); err != nil {
				bErrCh <- err
				return
			}
			lease, err := barrierWT.IndexStore().LockIndex(ctx, 5*time.Second)
			if err != nil {
				bErrCh <- err
				return
			}
			nextIdx := lease.Snapshot().Index
			if nextIdx == nil {
				nextIdx = index.New(object.SHA1)
			}
			if _, err := lease.Commit(ctx, nextIdx); err != nil {
				_ = lease.Rollback()
				bErrCh <- err
				return
			}
			stLk, err := lockfile.Acquire(ctx, filepath.Join(barrierReg.GitDir, "MERGE_MSG"), lockfile.AcquireOptions{
				WaitBound: 5 * time.Second,
			})
			if err != nil {
				bErrCh <- err
				return
			}
			if _, err := fmt.Fprintf(stLk, "worker %d\n", worker); err != nil {
				_ = stLk.Rollback()
				bErrCh <- err
				return
			}
			if err := stLk.Commit(ctx); err != nil {
				bErrCh <- err
				return
			}
		}(g)
	}
	bWG.Wait()
	close(bErrCh)
	for bErr := range bErrCh {
		t.Fatalf("concurrent worktree barrier writer failed: %v", bErr)
	}
	_ = reg.Remove(ctx, worktree.TargetID("wt-barrier"), RemoveOptions{Force: true, WaitBound: 5 * time.Second})

	// 5. Rapid property check on `WorktreeManager` adapter methods over `*Registry`.
	rapid.Check(t, func(rt *rapid.T) {
		rCtx, rRoot, rRepo, _, rEmpty, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
		defer func() { _ = Close(rRepo) }()

		n := rapid.IntRange(1, 3).Draw(rt, "n")
		for i := range n {
			id := fmt.Sprintf("rwt-%d", i)
			p := filepath.Join(rRoot, id)
			_, info, err := rRepo.AddWorktree(rCtx, worktree.AddWorktreeOptions{
				Path:   p,
				ID:     id,
				Commit: rEmpty.ID(),
			})
			if err != nil || info.ID != id {
				rt.Fatalf("AddWorktree(%s) = (%+v, %v)", id, info, err)
			}
			if rapid.Bool().Draw(rt, "move-"+id) {
				p2 := filepath.Join(rRoot, id+"-m")
				if _, err := rRepo.MoveWorktree(rCtx, worktree.TargetID(id), p2); err != nil {
					rt.Fatalf("MoveWorktree(%s): %v", id, err)
				}
			}
			if err := rRepo.RemoveWorktree(rCtx, worktree.TargetID(id), worktree.RemoveWorktreeOptions{}); err != nil {
				rt.Fatalf("RemoveWorktree(%s): %v", id, err)
			}
		}
		rem, err := rRepo.ListWorktrees(rCtx)
		if err != nil || len(rem) != 1 || !rem[0].IsMain {
			rt.Fatalf("expected only main worktree remaining, got (%+v, %v)", rem, err)
		}
	})
}

func TestRegistryHoldOrderIsolationConfinementAndZeroCutoff(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-hold-order",
		"REQ-worktree-directory-linked-refs",
		"REQ-worktree-directory-remove-refresh",
		"REQ-worktree-directory-refresh-failure",
		"REQ-worktree-directory-prune-input",
		"REQ-worktree-directory-prune-select",
		"REQ-worktree-directory-repair-check",
		"REQ-worktree-directory-cancel-before-change",
		"REQ-index-file-registration-check",
	)

	// 1. Concurrent `MigrateRefFormat` (#1 -> #4 excl) vs `repo.References().Update`
	// (#4 shared -> MainWorktree/LinkedWorktrees) AND `Worktree.Commit` (`PrepExclusiveHeldIndex`:
	// #3 index.lock -> #4 shared -> MainWorktree/LinkedWorktrees) vs `Registry.Remove`
	// (#1 -> #3 -> #4 excl -> #5) complete with zero AB-BA deadlock!
	ctx, root, repo, reg, emptyCommit, fileCommit, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
	defer func() { _ = Close(repo) }()

	var migWG sync.WaitGroup
	migErrCh := make(chan error, 16)
	migWG.Add(2)
	go func() {
		defer migWG.Done()
		targets := []RefBackend{RefBackendReftable, RefBackendFiles, RefBackendReftable, RefBackendFiles}
		for _, tgt := range targets {
			if _, mErr := MigrateRefFormat(ctx, repo, tgt, MigrateRefFormatOptions{LockTimeout: 10 * time.Second}); mErr != nil {
				migErrCh <- mErr
				return
			}
		}
	}()
	go func() {
		defer migWG.Done()
		for i := range 12 {
			br := reference.MustNewName(fmt.Sprintf("refs/heads/mig-race-%d", i))
			if _, uErr := repo.References().Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: br,
					Old:  reference.ExpectAny(),
					New:  reference.SetDirect(emptyCommit.ID()),
				}},
				LockTimeout: opt.Of(10 * time.Second),
			}); uErr != nil {
				migErrCh <- uErr
				return
			}
		}
	}()
	migWG.Wait()
	close(migErrCh)
	for mErr := range migErrCh {
		t.Fatalf("concurrent MigrateRefFormat + References().Update deadlocked or failed: %v", mErr)
	}

	// Cycle B regression: concurrent held `index.lock` + `References().Update` vs `Registry.Remove`.
	wtHold, _, err := reg.Add(ctx, AddOptions{
		Path:      filepath.Join(root, "wt-cycle-b"),
		ID:        "wt-cycle-b",
		Commit:    emptyCommit.ID(),
		WaitBound: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	var cycWG sync.WaitGroup
	cycErrCh := make(chan error, 4)
	cycWG.Add(2)
	go func() {
		defer cycWG.Done()
		lease, lErr := wtHold.IndexStore().LockIndex(ctx, 5*time.Second)
		if lErr != nil {
			if errors.Is(lErr, worktree.ErrNotRegistered) {
				return
			}
			cycErrCh <- lErr
			return
		}
		_, uErr := repo.References().Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name: reference.MustNewName("refs/heads/cycle-b-probe"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(emptyCommit.ID()),
			}},
		})
		_ = lease.Rollback()
		if uErr != nil {
			cycErrCh <- uErr
		}
	}()
	go func() {
		defer cycWG.Done()
		if rmErr := reg.Remove(ctx, worktree.TargetID("wt-cycle-b"), RemoveOptions{
			Force:     true,
			WaitBound: 5 * time.Second,
		}); rmErr != nil {
			cycErrCh <- rmErr
		}
	}()
	cycWG.Wait()
	close(cycErrCh)
	for cErr := range cycErrCh {
		t.Fatalf("concurrent held index.lock + Update vs Remove failed: %v", cErr)
	}

	// 2. Live `IndexStore` and `ReferenceStore` handles on an unregistered worktree:
	// `LockIndex` / `ReplaceIndex` fail with `worktree.ErrNotRegistered` without recreating
	// `<CommonDir>/worktrees/<id>`, and `References().Update` fails without recreating dirs!
	if _, lErr := wtHold.IndexStore().LockIndex(ctx, time.Second); !errors.Is(lErr, worktree.ErrNotRegistered) {
		t.Fatalf("LockIndex after Remove = %v, want worktree.ErrNotRegistered", lErr)
	}
	if _, rErr := wtHold.IndexStore().ReplaceIndex(ctx, index.Snapshot{}, index.New(object.SHA1)); !errors.Is(rErr, worktree.ErrNotRegistered) {
		t.Fatalf("ReplaceIndex after Remove = %v, want worktree.ErrNotRegistered", rErr)
	}
	if _, uErr := wtHold.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/worktree/after-rm"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(emptyCommit.ID()),
		}},
	}); !errors.Is(uErr, reference.ErrStorageFailure) {
		t.Fatalf("private Update after Remove = %v, want reference.ErrStorageFailure", uErr)
	}
	if _, stErr := os.Lstat(filepath.Join(reg.Layout().CommonDir, "worktrees", "wt-cycle-b")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("unregistered worktree directory was recreated by stale handle: %v", stErr)
	}

	// 3. Missing private `HEAD` on a linked worktree NEVER falls back to main's `HEAD`,
	// and `Remove` refuses with `reference.ErrCorrupt` leaving the registration in place!
	mainWT, err := reg.MainWorktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.References().Update(worktree.WithOwnUpdate(ctx, mainWT), reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/heads/master"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(fileCommit.ID()),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	wtNoHeadPath := filepath.Join(root, "wt-missing-head")
	_, regNoHead, err := reg.Add(ctx, AddOptions{
		Path:   wtNoHeadPath,
		ID:     "wt-missing-head",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(regNoHead.GitDir, "HEAD")); err != nil {
		t.Fatal(err)
	}
	linkedSessions, err := reg.LinkedWorktrees(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range linkedSessions {
		if s.ID() == "wt-missing-head" {
			if _, lkErr := s.References().Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(lkErr, reference.ErrNotExist) {
				t.Fatalf("linked session with missing HEAD leaked main HEAD: %v", lkErr)
			}
		}
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-missing-head"), RemoveOptions{Force: false}); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("Remove with missing linked HEAD = %v, want reference.ErrCorrupt", err)
	}
	// Restore HEAD and remove cleanly.
	if err := os.WriteFile(filepath.Join(regNoHead.GitDir, "HEAD"), []byte(emptyCommit.ID().String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-missing-head"), RemoveOptions{Force: false}); err != nil {
		t.Fatal(err)
	}

	// 4. `<CommonDir>`, main worktree, and ancestor-directory overlap refusals on
	// `Add`, `Move`, and `Repair`, plus `Repair` refusing corrupt `.git` files and
	// another linked worktree's registered path!
	commonDir := reg.Layout().CommonDir
	if _, _, err := reg.Add(ctx, AddOptions{
		Path:   filepath.Join(commonDir, "refs", "tags"),
		Commit: emptyCommit.ID(),
	}); !errors.Is(err, ErrInvalidWorktreeInput) {
		t.Fatalf("Add inside CommonDir = %v, want ErrInvalidWorktreeInput", err)
	}
	if _, _, err := reg.Add(ctx, AddOptions{
		Path:   root,
		Commit: emptyCommit.ID(),
	}); !errors.Is(err, worktree.ErrWorktreeExists) && !errors.Is(err, ErrInvalidWorktreeInput) {
		t.Fatalf("Add onto ancestor of main/CommonDir = %v, want ErrWorktreeExists or ErrInvalidWorktreeInput", err)
	}
	wtOverlap1 := filepath.Join(root, "wt-ov1")
	wtOverlap2 := filepath.Join(root, "wt-ov2")
	if _, _, err := reg.Add(ctx, AddOptions{Path: wtOverlap1, ID: "wt-ov1", Commit: emptyCommit.ID()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.Add(ctx, AddOptions{Path: wtOverlap2, ID: "wt-ov2", Commit: emptyCommit.ID()}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Move(ctx, worktree.TargetID("wt-ov1"), filepath.Join(commonDir, "sub-wt"), MoveOptions{}); !errors.Is(err, ErrInvalidWorktreeInput) {
		t.Fatalf("Move inside CommonDir = %v, want ErrInvalidWorktreeInput", err)
	}
	if _, err := reg.Repair(ctx, worktree.TargetID("wt-ov1"), commonDir, RepairOptions{}); !errors.Is(err, ErrInvalidWorktreeInput) {
		t.Fatalf("Repair onto CommonDir = %v, want ErrInvalidWorktreeInput", err)
	}
	if _, err := reg.Repair(ctx, worktree.TargetID("wt-ov1"), root, RepairOptions{}); !errors.Is(err, ErrInvalidWorktreeInput) && !errors.Is(err, ErrWorktreeLocationMismatch) {
		t.Fatalf("Repair onto ancestor directory containing CommonDir and main worktree = %v, want ErrInvalidWorktreeInput or ErrWorktreeLocationMismatch", err)
	}
	// Separate-git-dir layout where main worktree does not contain CommonDir:
	// Repair onto an ancestor directory containing main worktree MUST still refuse!
	sepTmp := realTempDir(t)
	sepParent := filepath.Join(sepTmp, "sep-parent")
	sepMain := filepath.Join(sepParent, "main-wt")
	sepGit := filepath.Join(sepTmp, "sep-common.git")
	sepInitOpts := DefaultInitOptions()
	sepInitOpts.SeparateGitDir = sepGit
	sepRepo, err := Init(ctx, sepMain, sepInitOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Close(sepRepo) }()
	sepReg, ok := RegistryOf(sepRepo)
	if !ok || sepReg == nil {
		t.Fatal("RegistryOf(sepRepo) returned false")
	}
	if _, _, err := sepReg.Add(ctx, AddOptions{
		Path:   filepath.Join(sepTmp, "sep-wt1"),
		ID:     "sep-wt1",
		Branch: reference.MustNewName("refs/heads/sep-wt1"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sepReg.Repair(ctx, worktree.TargetID("sep-wt1"), sepParent, RepairOptions{}); !errors.Is(err, ErrWorktreeLocationMismatch) {
		t.Fatalf("Repair onto ancestor directory containing separate-git-dir main worktree = %v, want ErrWorktreeLocationMismatch", err)
	}

	// Remove `.git` from `wt-ov2`: `Repair("wt-ov1", wtOverlap2)` still refuses because `wt-ov2`'s `gitdir` claims `wtOverlap2`!
	if err := os.Remove(filepath.Join(wtOverlap2, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Repair(ctx, worktree.TargetID("wt-ov1"), wtOverlap2, RepairOptions{}); !errors.Is(err, ErrWorktreeLocationMismatch) {
		t.Fatalf("Repair onto another linked registration's path = %v, want ErrWorktreeLocationMismatch", err)
	}
	// Corrupt `.git` regular file in a candidate directory is refused by Repair!
	corruptDotGitDir := filepath.Join(root, "corrupt-dotgit-dir")
	if err := os.MkdirAll(corruptDotGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDotGitDir, ".git"), []byte("not-a-gitfile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Repair(ctx, worktree.TargetID("wt-ov1"), corruptDotGitDir, RepairOptions{}); !errors.Is(err, ErrWorktreeLocationMismatch) {
		t.Fatalf("Repair onto corrupt .git file = %v, want ErrWorktreeLocationMismatch", err)
	}
	_, _ = reg.Repair(ctx, worktree.TargetID("wt-ov2"), wtOverlap2, RepairOptions{})
	_ = reg.Remove(ctx, worktree.TargetID("wt-ov1"), RemoveOptions{Force: true})
	_ = reg.Remove(ctx, worktree.TargetID("wt-ov2"), RemoveOptions{Force: true})

	// Crash after `os.Mkdir(worktreePath)` & before `HEAD` leaves `<regDir>/gitdir`
	// recording `worktreePath` so `Unlock` + `Remove` removes BOTH `<regDir>` and
	// `worktreePath` without orphaning storage (`REQ-worktree-add-guarantee`)!
	crashWTPath := filepath.Join(root, "wt-crash-after-mkdir")
	crashBoom := errors.New("simulated hard crash after mkdir")
	_, _, crashErr := reg.addWithHooks(ctx, AddOptions{
		Path:   crashWTPath,
		ID:     "wt-crash-after-mkdir",
		Commit: emptyCommit.ID(),
	}, addHooks{
		crashAfterStorage: func(_, _ string) error {
			return crashBoom
		},
	})
	if !errors.Is(crashErr, crashBoom) {
		t.Fatalf("crashAfterStorage = %v, want crashBoom", crashErr)
	}
	crashRegDir := filepath.Join(commonDir, "worktrees", "wt-crash-after-mkdir")
	if _, stErr := os.Stat(filepath.Join(crashRegDir, "gitdir")); stErr != nil {
		t.Fatalf("expected gitdir published before worktreePath mkdir: %v", stErr)
	}
	if _, stErr := os.Lstat(filepath.Join(crashRegDir, "HEAD")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected HEAD absent at crashAfterStorage: %v", stErr)
	}
	if _, stErr := os.Stat(crashWTPath); stErr != nil {
		t.Fatalf("expected worktreePath created at crashAfterStorage: %v", stErr)
	}
	if err := reg.Unlock(ctx, worktree.TargetID("wt-crash-after-mkdir"), LockOptions{}); err != nil {
		t.Fatalf("Unlock(wt-crash-after-mkdir): %v", err)
	}
	if err := reg.Remove(ctx, worktree.TargetID("wt-crash-after-mkdir"), RemoveOptions{Force: false}); err != nil {
		t.Fatalf("Remove(wt-crash-after-mkdir): %v", err)
	}
	if _, stErr := os.Lstat(crashWTPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("worktreePath orphaned after Unlock+Remove of crashed Add: %v", stErr)
	}
	if _, stErr := os.Lstat(crashRegDir); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("regDir still present after Unlock+Remove of crashed Add: %v", stErr)
	}

	// Policy `ReferenceValidator` on bound Repository rejects custom branch patterns
	// in `Registry.Add` with `repository.ErrPublicationDenied` (`REQ-repository-writes-through`).
	valTmp := realTempDir(t)
	valRepoDir := filepath.Join(valTmp, "val-repo")
	valInitOpts := DefaultInitOptions()
	valInitOpts.Open.Repository.ReferenceValidator = reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if strings.HasSuffix(req.OriginalName.String(), "/forbidden") {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "forbidden suffix"}
		}
		return nil
	})
	valRepo, err := Init(ctx, valRepoDir, valInitOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Close(valRepo) }()
	valReg, ok := RegistryOf(valRepo)
	if !ok || valReg == nil {
		t.Fatal("RegistryOf(valRepo) returned false")
	}
	if _, _, err := valReg.Add(ctx, AddOptions{
		Path:   filepath.Join(valTmp, "wt-forbidden"),
		Branch: reference.MustNewName("refs/heads/forbidden"),
	}); !errors.Is(err, repository.ErrPublicationDenied) || !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Registry.Add with validator-rejected branch = %v, want ErrPublicationDenied + ErrInvalidName", err)
	}

	// 5. Pre-publication cancellation in `Add(RelativePaths: true)` leaves `<CommonDir>/config`
	// (`extensions.relativeWorktrees`) untouched (`REQ-worktree-directory-cancel-before-change`).
	preCancelCtx, preCancel := context.WithCancel(ctx)
	_, _, addCancelErr := reg.addWithHooks(preCancelCtx, AddOptions{
		Path:          filepath.Join(root, "wt-rel-cancel"),
		ID:            "wt-rel-cancel",
		Commit:        emptyCommit.ID(),
		RelativePaths: true,
	}, addHooks{
		afterMarker: func(string) error {
			preCancel()
			return nil
		},
	})
	if !errors.Is(addCancelErr, context.Canceled) {
		t.Fatalf("pre-publication cancelled Add(RelativePaths:true) = %v, want context.Canceled", addCancelErr)
	}
	fmtAfterCancel, err := ReadRepositoryFormat(filepath.Join(commonDir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if fmtAfterCancel.RelativeWorktrees || fmtAfterCancel.Version != 0 {
		t.Fatalf("cancelled Add mutated common config format: %+v", fmtAfterCancel)
	}

	// 6. Zero `time.Time{}` cutoff in `Prune` admits epoch-zero (`1970-01-01T00:00:00Z`)
	// indexes while retaining `1970-01-01T00:00:01Z` (`REQ-worktree-directory-prune-select`).
	wtEpoch0 := filepath.Join(root, "wt-epoch0")
	wtEpoch0Obj, regEpoch0, err := reg.Add(ctx, AddOptions{Path: wtEpoch0, ID: "wt-epoch0", Commit: emptyCommit.ID()})
	if err != nil {
		t.Fatal(err)
	}
	wtEpoch1 := filepath.Join(root, "wt-epoch1")
	wtEpoch1Obj, regEpoch1, err := reg.Add(ctx, AddOptions{Path: wtEpoch1, ID: "wt-epoch1", Commit: emptyCommit.ID()})
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		p  string
		wt *worktree.Worktree
	}{{wtEpoch0, wtEpoch0Obj}, {wtEpoch1, wtEpoch1Obj}} {
		if c, ok := pair.wt.Workspace().(interface{ Close() error }); ok {
			if err := c.Close(); err != nil {
				t.Fatalf("close workspace %s: %v", pair.p, err)
			}
		}
		if err := os.RemoveAll(pair.p); err != nil {
			t.Fatalf("RemoveAll(%s): %v", pair.p, err)
		}
	}
	t0 := time.Unix(0, 0).UTC()
	t1 := time.Unix(1, 0).UTC()
	if err := os.Chtimes(filepath.Join(regEpoch0.GitDir, "index"), t0, t0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(regEpoch1.GitDir, "index"), t1, t1); err != nil {
		t.Fatal(err)
	}
	zeroRep, err := reg.Prune(ctx, time.Time{}, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune(zero time.Time{}): %v", err)
	}
	if len(zeroRep.Withdrawn) != 1 || zeroRep.Withdrawn[0].ID != "wt-epoch0" {
		t.Fatalf("Prune(zero) Withdrawn = %+v, want [wt-epoch0]", zeroRep.Withdrawn)
	}
	if len(zeroRep.Retained) != 1 || zeroRep.Retained[0].ID != "wt-epoch1" || zeroRep.Retained[0].Reason != PruneRetainNewerThanCutoff {
		t.Fatalf("Prune(zero) Retained = %+v, want [wt-epoch1 newer-than-cutoff]", zeroRep.Retained)
	}
}

func TestRegistryLiveWorktreeLockfileAndLockMarkerConcurrency(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-directory-coordination-read",
		"REQ-worktree-directory-barrier-refs",
		"REQ-worktree-directory-barrier-files",
		"REQ-worktree-directory-barrier-races",
	)

	ctx, root, repo, reg, emptyCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
	defer func() { _ = Close(repo) }()

	livePath := filepath.Join(root, "wt-live")
	liveWT, liveReg, err := reg.Add(ctx, AddOptions{
		Path:   livePath,
		ID:     "wt-live",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(livePath, "probe.txt"), []byte("live\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	backdateRegDir := func() {
		t.Helper()
		past := time.Now().Add(-10 * time.Second)
		if cErr := os.Chtimes(liveReg.GitDir, past, past); cErr != nil {
			t.Fatalf("Chtimes(%q): %v", liveReg.GitDir, cErr)
		}
	}
	commitStateLockfile := func(content string) {
		t.Helper()
		stLk, lErr := lockfile.Acquire(ctx, filepath.Join(liveReg.GitDir, "MERGE_MSG"), lockfile.AcquireOptions{
			WaitBound: time.Second,
		})
		if lErr != nil {
			t.Fatalf("lockfile.Acquire(MERGE_MSG): %v", lErr)
		}
		if _, wErr := stLk.Write([]byte(content)); wErr != nil {
			_ = stLk.Rollback()
			t.Fatalf("lockfile.Write(MERGE_MSG): %v", wErr)
		}
		if cErr := stLk.Commit(ctx); cErr != nil {
			t.Fatalf("lockfile.Commit(MERGE_MSG): %v", cErr)
		}
	}
	assertLiveHandlesUsable := func(step string) {
		t.Helper()
		lease, iErr := liveWT.IndexStore().LockIndex(ctx, time.Second)
		if iErr != nil {
			t.Fatalf("%s: liveWT.IndexStore().LockIndex: %v", step, iErr)
		}
		nextIdx := lease.Snapshot().Index
		if nextIdx == nil {
			nextIdx = index.New(object.SHA1)
		}
		if _, cErr := lease.Commit(ctx, nextIdx); cErr != nil {
			_ = lease.Rollback()
			t.Fatalf("%s: liveWT.IndexStore().Commit: %v", step, cErr)
		}
		if _, sErr := liveWT.Workspace().ReadFile(ctx, "probe.txt"); sErr != nil {
			t.Fatalf("%s: liveWT.Workspace().ReadFile(probe.txt): %v", step, sErr)
		}
	}

	// 1. Deterministic `ListRegistrationsWithOptions(WaitBound: 0)` with backdated
	// `regDir` mtime: mid-scan state lockfile commit bumps `regDir` mtime without
	// replacing `regDir` or touching registration markers, succeeding on attempt 0.
	backdateRegDir()
	scanAttempts := 0
	regs, err := reg.ListRegistrationsWithOptions(ctx, ListOptions{
		WaitBound: 0,
		onScan: func(attempt int) {
			scanAttempts = attempt + 1
			commitStateLockfile("mid-scan list state write\n")
		},
	})
	if err != nil || scanAttempts != 1 || len(regs) != 2 {
		t.Fatalf("ListRegistrationsWithOptions(WaitBound:0) under mid-scan state write = (len=%d, attempts=%d, err=%v), want (2, 1, nil)", len(regs), scanAttempts, err)
	}

	// 2a. Deterministic mid-session (`linkedWorktreesWithHook`) state lockfile write
	// with backdated `regDir` mtime: succeeds on attempt 0 with zero cache eviction.
	backdateRegDir()
	midStateAttempts := 0
	linked, err := reg.linkedWorktreesWithHook(ctx, func(attempt int, id, _, _ string) {
		if id == "wt-live" {
			midStateAttempts = attempt + 1
			commitStateLockfile("mid-session linked state write\n")
		}
	})
	if err != nil || midStateAttempts != 1 || len(linked) != 1 {
		t.Fatalf("linkedWorktreesWithHook mid-session state write = (len=%d, attempts=%d, err=%v), want (1, 1, nil)", len(linked), midStateAttempts, err)
	}
	assertLiveHandlesUsable("after mid-session state write")

	// 2b. Deterministic mid-session `Lock` crossing: retries once and preserves
	// live `IndexStore` and `Workspace` handles without closing them.
	lockCrossAttempts := 0
	linkedLocked, err := reg.linkedWorktreesWithHook(ctx, func(attempt int, id, _, _ string) {
		if id == "wt-live" {
			lockCrossAttempts = attempt + 1
			if attempt == 0 {
				if lErr := reg.Lock(ctx, worktree.TargetID("wt-live"), "mid-session", LockOptions{WaitBound: time.Second}); lErr != nil {
					t.Fatalf("mid-session Lock: %v", lErr)
				}
			}
		}
	})
	if err != nil || lockCrossAttempts != 2 || len(linkedLocked) != 1 {
		t.Fatalf("linkedWorktreesWithHook mid-session Lock = (len=%d, attempts=%d, err=%v)", len(linkedLocked), lockCrossAttempts, err)
	}
	if isLocked, _ := linkedLocked[0].Locked(); !isLocked {
		t.Fatal("expected mid-session Locked() == true")
	}
	if err := reg.Unlock(ctx, worktree.TargetID("wt-live"), LockOptions{WaitBound: time.Second}); err != nil {
		t.Fatalf("Unlock after mid-session Lock: %v", err)
	}
	if linkedLocked[0].IndexStore() != liveWT.IndexStore() || linkedLocked[0].Workspace() != liveWT.Workspace() {
		t.Fatal("mid-session Lock crossing evicted live IndexStore or Workspace")
	}
	assertLiveHandlesUsable("after mid-session Lock crossing")

	// 2c. Deterministic mid-session in-place `Repair(RelativePaths: true)` crossing:
	// `<regDir>/gitdir` is rewritten while `worktreePath` stays unchanged; `liveWT.Workspace()`
	// must NOT be closed or evicted.
	repairCrossAttempts := 0
	linkedRepaired, err := reg.linkedWorktreesWithHook(ctx, func(attempt int, id, _, _ string) {
		if id == "wt-live" {
			repairCrossAttempts = attempt + 1
			if attempt == 0 {
				if _, rErr := reg.Repair(ctx, worktree.TargetID("wt-live"), livePath, RepairOptions{
					RelativePaths: true,
					WaitBound:     time.Second,
				}); rErr != nil {
					t.Fatalf("mid-session in-place Repair: %v", rErr)
				}
			}
		}
	})
	if err != nil || repairCrossAttempts != 2 || len(linkedRepaired) != 1 {
		t.Fatalf("linkedWorktreesWithHook mid-session in-place Repair = (len=%d, attempts=%d, err=%v)", len(linkedRepaired), repairCrossAttempts, err)
	}
	if linkedRepaired[0].Workspace() != liveWT.Workspace() || linkedRepaired[0].IndexStore() != liveWT.IndexStore() {
		t.Fatal("mid-session in-place Repair evicted live Workspace or IndexStore")
	}
	assertLiveHandlesUsable("after mid-session in-place Repair")

	// 2d. Identity-fenced eviction (`evictWorktreeCachesFenced`) with a stale or
	// zero (unreachable-scan) directory identity must leave a replacement
	// worktree's handles untouched.
	otherDir := filepath.Join(root, "other-ident")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, otherIdent, err := fsio.StatWithIdentity(otherDir)
	if err != nil {
		t.Fatal(err)
	}
	reg.evictWorktreeCachesFenced("wt-live", liveReg.WorktreePath, true, otherIdent, liveReg.GitDir, true, otherIdent)
	assertLiveHandlesUsable("after mismatched-identity fenced eviction")
	reg.evictWorktreeCachesFenced("wt-live", liveReg.WorktreePath, true, fsio.FileIdentity{}, liveReg.GitDir, true, fsio.FileIdentity{})
	assertLiveHandlesUsable("after zero-identity fenced eviction")

	// 3. Multi-goroutine contention across `LinkedWorktrees`, `Lock`/`Unlock`,
	// per-worktree ref updates, and index lease commits.
	reg.opts.Index.File.WaitBound = 10 * time.Second
	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			privRef := reference.MustNewName(fmt.Sprintf("refs/worktree/live-%d", worker))
			for iter := range 16 {
				if _, uErr := liveWT.References().Update(ctx, reference.Batch{
					LockTimeout: opt.Of(10 * time.Second),
					Updates: []reference.Update{{
						Name: privRef,
						Old:  reference.ExpectAny(),
						New:  reference.SetDirect(emptyCommit.ID()),
					}},
				}); uErr != nil {
					errCh <- fmt.Errorf("worker %d iter %d ref update: %w", worker, iter, uErr)
					return
				}
				lease, iErr := liveWT.IndexStore().LockIndex(ctx, 10*time.Second)
				if iErr != nil {
					errCh <- fmt.Errorf("worker %d iter %d lock index: %w", worker, iter, iErr)
					return
				}
				nextIdx := lease.Snapshot().Index
				if nextIdx == nil {
					nextIdx = index.New(object.SHA1)
				}
				if _, cErr := lease.Commit(ctx, nextIdx); cErr != nil {
					_ = lease.Rollback()
					errCh <- fmt.Errorf("worker %d iter %d commit index: %w", worker, iter, cErr)
					return
				}
			}
		}(g)
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		for iter := range 24 {
			if _, lErr := reg.LinkedWorktrees(ctx); lErr != nil {
				errCh <- fmt.Errorf("LinkedWorktrees iter %d: %w", iter, lErr)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for iter := range 12 {
			if lErr := reg.Lock(ctx, worktree.TargetID("wt-live"), "transient", LockOptions{WaitBound: 10 * time.Second}); lErr != nil {
				errCh <- fmt.Errorf("Lock iter %d: %w", iter, lErr)
				return
			}
			if uErr := reg.Unlock(ctx, worktree.TargetID("wt-live"), LockOptions{WaitBound: 10 * time.Second}); uErr != nil {
				errCh <- fmt.Errorf("Unlock iter %d: %w", iter, uErr)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatal(cErr)
	}

	reopened, err := reg.LinkedWorktrees(ctx)
	if err != nil || len(reopened) != 1 {
		t.Fatalf("LinkedWorktrees after contention = (%d, %v), want 1", len(reopened), err)
	}
	if reopened[0].IndexStore() != liveWT.IndexStore() {
		t.Fatal("live worktree IndexStore was evicted despite unchanged registration directory")
	}
	if reopened[0].Workspace() != liveWT.Workspace() {
		t.Fatal("live worktree Workspace was evicted despite unchanged worktree path")
	}
}

func TestRegistryLinkedReftablePeerRefLifecycle(t *testing.T) {
	t.Parallel()
	ctx, root, repo, reg, emptyCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendReftable, "")
	defer func() { _ = Close(repo) }()

	wt1Path := filepath.Join(root, "wt-one")
	wt2Path := filepath.Join(root, "wt-two")
	wt1, _, err := reg.Add(ctx, AddOptions{
		Path:   wt1Path,
		ID:     "wt-one",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatalf("Add(wt-one): %v", err)
	}
	wt2, _, err := reg.Add(ctx, AddOptions{
		Path:   wt2Path,
		ID:     "wt-two",
		Commit: emptyCommit.ID(),
	})
	if err != nil {
		t.Fatalf("Add(wt-two): %v", err)
	}

	rs1, ok1 := reference.UnwrapAs[*ReferenceStore](wt1.References())
	rs2, ok2 := reference.UnwrapAs[*ReferenceStore](wt2.References())
	if !ok1 || rs1 == nil || !ok2 || rs2 == nil {
		t.Fatal("expected *ReferenceStore on linked worktrees")
	}

	// Repeated LinkedWorktrees calls must reuse the cached peer *ReferenceStore rather
	// than opening leaked copies per scan.
	linkedA, err := reg.LinkedWorktrees(ctx)
	if err != nil || len(linkedA) != 2 {
		t.Fatalf("LinkedWorktrees #1 = (%d, %v), want 2", len(linkedA), err)
	}
	linkedB, err := reg.LinkedWorktrees(ctx)
	if err != nil || len(linkedB) != 2 {
		t.Fatalf("LinkedWorktrees #2 = (%d, %v), want 2", len(linkedB), err)
	}
	gotRS1A, _ := reference.UnwrapAs[*ReferenceStore](linkedA[0].References())
	gotRS1B, _ := reference.UnwrapAs[*ReferenceStore](linkedB[0].References())
	if gotRS1A != rs1 || gotRS1B != rs1 {
		t.Fatal("LinkedWorktrees did not reuse cached peer *ReferenceStore for wt-one")
	}

	// ListRegistrations uses ephemeral peer views and must neither grow reg.wtRefs
	// nor leak open .ref FDs for linked worktrees.
	wt1RTDir := fsio.CanonicalizeBestEffort(filepath.Join(reg.linkedPrivateRefDir("wt-one"), "reftable"))
	countOpenFDsInDir := func(dir string) int {
		if runtime.GOOS != "linux" {
			return -1
		}
		ents, rErr := os.ReadDir("/proc/self/fd")
		if rErr != nil {
			return -1
		}
		prefix := dir + string(filepath.Separator)
		n := 0
		for _, e := range ents {
			target, lErr := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
			if lErr != nil {
				continue
			}
			cleanTarget := strings.TrimSuffix(target, " (deleted)")
			if strings.HasPrefix(cleanTarget, prefix) {
				n++
			}
		}
		return n
	}
	fdsBeforeList := countOpenFDsInDir(wt1RTDir)
	for range 5 {
		if regs, err := reg.ListRegistrations(ctx); err != nil || len(regs) != 3 {
			t.Fatalf("ListRegistrations = (%d, %v), want 3", len(regs), err)
		}
	}
	if runtime.GOOS == "linux" {
		if fdsAfterList := countOpenFDsInDir(wt1RTDir); fdsAfterList != fdsBeforeList {
			t.Fatalf("open .ref FDs under %s after 5 ListRegistrations = %d, want %d (leaked ephemeral peer views)", wt1RTDir, fdsAfterList, fdsBeforeList)
		}
	}
	reg.mu.Lock()
	cachedBeforeRemove := len(reg.wtRefs)
	reg.mu.Unlock()
	if cachedBeforeRemove != 2 {
		t.Fatalf("len(reg.wtRefs) before Remove = %d, want 2", cachedBeforeRemove)
	}

	// Remove(wt-one) via a SECOND Registry handle while a standalone linked-worktree
	// ReferenceStore also holds cached .ref handles must evict wt-one across both
	// registries AND evict the standalone linked-worktree private reftable cache so
	// zero open .ref FDs remain under wt1RTDir.
	var nilRefStore *ReferenceStore
	nilRefStore.InvalidateCache()
	rs1.InvalidateCache()

	regLayout := reg.Layout()
	reg2, err := NewRegistry(regLayout, repo.Objects(), repo.References(), RegistryOptions{})
	if err != nil {
		t.Fatalf("NewRegistry(reg2): %v", err)
	}
	defer func() { _ = reg2.Close() }()
	if _, err := reg2.LinkedWorktrees(ctx); err != nil {
		t.Fatalf("reg2.LinkedWorktrees: %v", err)
	}
	standaloneWT1, err := OpenReferences(ctx, regLayout.CommonDir, object.SHA1, ReferenceOptions{
		WorktreeDir: reg.linkedPrivateRefDir("wt-one"),
		WorktreeID:  "wt-one",
		Backend:     RefBackendReftable,
	})
	if err != nil {
		t.Fatalf("OpenReferences(standaloneWT1): %v", err)
	}
	defer func() { _ = standaloneWT1.Close() }()
	if _, err := standaloneWT1.Lookup(ctx, reference.MustNewName("HEAD")); err != nil {
		t.Fatalf("standaloneWT1.Lookup(HEAD): %v", err)
	}

	if err := reg2.Remove(ctx, worktree.TargetID("wt-one"), RemoveOptions{Force: true}); err != nil {
		t.Fatalf("reg2.Remove(wt-one): %v", err)
	}
	if runtime.GOOS == "linux" {
		if fdsAfterRemove := countOpenFDsInDir(wt1RTDir); fdsAfterRemove != 0 {
			t.Fatalf("open .ref FDs under %s after Remove = %d, want 0", wt1RTDir, fdsAfterRemove)
		}
	}
	headName := reference.MustNewName("HEAD")
	if _, err := rs1.Lookup(ctx, headName); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("removed wt-one peer Lookup(HEAD) = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if val, err := rs2.Lookup(ctx, headName); err != nil || val.TargetID() != emptyCommit.ID() {
		t.Fatalf("live wt-two peer Lookup(HEAD) after removing wt-one = (%v, %v), want %s", val, err, emptyCommit.ID())
	}

	// Missing regDir while checkPath still exists must evict and close any stale
	// cached entry under cacheKey in openOrReuseLinkedReferenceView.
	ghostStore, err := reg.peerRefStore.OpenWorktree(ctx, reg.linkedPrivateRefDir("wt-two"), "wt-two")
	if err != nil {
		t.Fatalf("OpenWorktree(ghost): %v", err)
	}
	missingRegDir := filepath.Join(root, "vanished-regdir")
	ghostKey := "wt-two\x00" + missingRegDir
	reg.mu.Lock()
	reg.wtRefs[ghostKey] = cachedRefStore{rs: ghostStore}
	reg.mu.Unlock()
	if _, _, _, err := reg.openOrReuseLinkedReferenceView(ctx, "wt-two", missingRegDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("openOrReuseLinkedReferenceView(missingRegDir) = %v, want ErrNotExist", err)
	}
	if _, err := ghostStore.Lookup(ctx, headName); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("ghostStore.Lookup after missing regDir eviction = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}

	// Closing Registry must close all remaining cached peer *ReferenceStore views.
	if err := reg.Close(); err != nil {
		t.Fatalf("reg.Close: %v", err)
	}
	if _, err := rs2.Lookup(ctx, headName); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("wt-two peer Lookup(HEAD) after reg.Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
}

func TestPublishAtomicFileDotPrefixNoLockfileSentinelAndDevNullConfig(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()

	// 1. publishAtomicFile failure strips Tier 0 lockfile sentinels.
	missingTarget := filepath.Join(root, "missing-parent", "locked")
	renamed, pErr := publishAtomicFile(missingTarget, []byte("maintenance\n"), fsio.SharedPerm{}, nil)
	if renamed || !errors.Is(pErr, ErrStorageFailure) || !errors.Is(pErr, os.ErrNotExist) {
		t.Fatalf("publishAtomicFile(missing parent) = (renamed=%v, err=%v), want (false, ErrStorageFailure + os.ErrNotExist)", renamed, pErr)
	}
	if errors.Is(pErr, lockfile.ErrStorageFailure) || errors.Is(pErr, lockfile.ErrBrokenFence) {
		t.Fatalf("publishAtomicFile leaked lockfile sentinel in %v", pErr)
	}

	// 2. Concurrent main-worktree Lock/Unlock (writing <CommonDir>/locked via publishAtomicFile)
	// alongside files-backend Each and WalkPhysical never exposes non-dot tmp_* entries.
	repoDir := filepath.Join(root, "main-wt")
	repo, err := Init(ctx, repoDir, DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Close(repo) }()

	regLayout, err := Discover(ctx, repoDir, DefaultDiscoverOptions())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(regLayout, repo.Objects(), repo.References(), RegistryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reg.Close() }()

	filesStore, err := OpenReferences(ctx, filepath.Join(repoDir, ".git"), object.SHA1, DefaultReferenceOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = filesStore.Close() }()

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 30 {
			if err := reg.Lock(ctx, worktree.MainTarget(), "maint", LockOptions{WaitBound: 5 * time.Second}); err != nil {
				errCh <- err
				return
			}
			if err := reg.Unlock(ctx, worktree.MainTarget(), LockOptions{WaitBound: 5 * time.Second}); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		spec := filesStore.PhysicalViewSpec()
		physInsp, ok := reference.UnwrapAs[files.PhysicalInspector](spec.Shared)
		if !ok {
			errCh <- errors.New("expected files.PhysicalInspector on filesStore.PhysicalViewSpec().Shared")
			return
		}
		for range 30 {
			if err := filesStore.Each(ctx, "", func(r reference.Ref) error {
				if strings.HasPrefix(r.Name, "tmp_") {
					return fmt.Errorf("unexpected staging ref entry: %s", r.Name)
				}
				return nil
			}); err != nil {
				errCh <- err
				return
			}
			var badExamined string
			if err := physInsp.WalkPhysical(ctx, &files.PhysicalVisitor{
				OnExamined: func(relPath string) {
					if strings.HasPrefix(relPath, "tmp_") || strings.Contains(relPath, ".tmp-") {
						badExamined = relPath
					}
				},
			}); err != nil {
				errCh <- err
				return
			}
			if badExamined != "" {
				errCh <- fmt.Errorf("unexpected staging physical entry examined: %s", badExamined)
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent Lock/Unlock vs filesStore.Each: %v", cErr)
	}

	// 3. Symlinked <gitDir>/config -> os.DevNull succeeds in ReadRepoCoreWorktree
	// and PrecheckSubmodulePathConfig (matching ReadRepositoryFormat).
	devNullGitDir := filepath.Join(root, "devnull-cfg.git")
	if err := os.MkdirAll(devNullGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.DevNull, filepath.Join(devNullGitDir, "config")); err == nil {
		wtVal, hasWT, cwErr := ReadRepoCoreWorktree(ctx, devNullGitDir)
		if cwErr != nil || hasWT || wtVal != "" {
			t.Fatalf("ReadRepoCoreWorktree(symlink -> DevNull) = (%q, %v, %v), want (\"\", false, nil)", wtVal, hasWT, cwErr)
		}
	}

	// 4. SharedPermGroup on PublishSparseCheckoutPatterns and Registry.Add applies
	// group-write + setgid without making directories world-writable (0o002 == 0).
	if runtime.GOOS != "windows" && runtime.GOOS != "js" && runtime.GOOS != "wasip1" {
		sparseGitDir := filepath.Join(root, "sparse-perm.git")
		if err := os.MkdirAll(sparseGitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		grpPerm := fsio.SharedPerm{Kind: fsio.SharedPermGroup}
		if err := PublishSparseCheckoutPatterns(ctx, sparseGitDir, []byte("/*\n"), ConfigWriteOptions{
			Perm:      grpPerm,
			WaitBound: time.Second,
		}); err != nil {
			t.Fatalf("PublishSparseCheckoutPatterns(SharedPermGroup): %v", err)
		}
		infoFI, err := os.Lstat(filepath.Join(sparseGitDir, "info"))
		if err != nil {
			t.Fatal(err)
		}
		if infoFI.Mode().Perm()&0o070 != 0o070 || infoFI.Mode().Perm()&0o002 != 0 {
			t.Fatalf("sparse info/ perm = %04o, want group rwx without world-write", infoFI.Mode().Perm())
		}

		_, grpRoot, grpRepo, baseReg, grpCommit, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
		defer func() { _ = Close(grpRepo) }()
		regOpts := DefaultRegistryOptions()
		regOpts.Index.File.Perm = grpPerm
		grpReg, err := NewRegistry(baseReg.Layout(), grpRepo.Objects(), grpRepo.References(), regOpts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = grpReg.Close() }()
		wtGrpPath := filepath.Join(grpRoot, "grp-parent", "grp-wt")
		_, grpAddRes, err := grpReg.Add(ctx, AddOptions{
			Path:      wtGrpPath,
			ID:        "wt-grp",
			Commit:    grpCommit.ID(),
			WaitBound: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("grpReg.Add(SharedPermGroup): %v", err)
		}
		for _, checkDir := range []string{grpAddRes.GitDir, filepath.Dir(wtGrpPath), wtGrpPath} {
			dFI, sErr := os.Lstat(checkDir)
			if sErr != nil {
				t.Fatal(sErr)
			}
			if dFI.Mode().Perm()&0o070 != 0o070 || dFI.Mode().Perm()&0o002 != 0 {
				t.Fatalf("SharedPermGroup dir %s perm = %04o, want group rwx without world-write", checkDir, dFI.Mode().Perm())
			}
		}
	}
}

func TestEnableWorktreeConfigAtomicRollbackLinkPathValidationAndReadOnlyRemove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. EnableWorktreeConfig does NOT strand <commonDir>/config.worktree when common/config commit is blocked or cancelled!
	root := t.TempDir()
	bareDir := filepath.Join(root, "bare-wtcfg.git")
	bareInit := DefaultInitOptions()
	bareInit.Bare = true
	bareRepo, err := Init(ctx, bareDir, bareInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = Close(bareRepo)

	wtLock, err := lockfile.Acquire(ctx, filepath.Join(bareDir, "config.worktree"), lockfile.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := EnableWorktreeConfig(ctx, bareDir, ConfigWriteOptions{WaitBound: 0}); !errors.Is(err, reference.ErrLockHeld) {
		_ = wtLock.Rollback()
		t.Fatalf("EnableWorktreeConfig with held config.worktree.lock = %v, want reference.ErrLockHeld", err)
	}
	_ = wtLock.Rollback()

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := EnableWorktreeConfig(canceledCtx, bareDir, ConfigWriteOptions{WaitBound: time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("EnableWorktreeConfig(canceled) = %v, want context.Canceled", err)
	}
	if _, stErr := os.Lstat(filepath.Join(bareDir, "config.worktree")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("canceled EnableWorktreeConfig stranded config.worktree: %v", stErr)
	}

	// Block common/config replacement by replacing common/config with a non-empty directory right after read?
	// Even cleaner: verify full atomic enablement relocates core.bare=true to config.worktree and invokes syncDir once.
	var syncCalls int
	if err := EnableWorktreeConfig(ctx, bareDir, ConfigWriteOptions{
		WaitBound: time.Second,
		syncDir: func(p string) error {
			syncCalls++
			return fsio.SyncDir(p)
		},
	}); err != nil {
		t.Fatalf("EnableWorktreeConfig(clean): %v", err)
	}
	if syncCalls != 1 {
		t.Fatalf("EnableWorktreeConfig syncDir calls = %d, want 1", syncCalls)
	}
	if _, stErr := os.Lstat(filepath.Join(bareDir, "config.worktree")); stErr != nil {
		t.Fatalf("expected config.worktree published after EnableWorktreeConfig: %v", stErr)
	}

	// 2. Windows drive-root, backslash-root, and trailing-whitespace-before-backslash link inputs are rejected!
	for _, badLink := range []string{"/", `\\\`, `C:\`, "C:/", `D:///`, "/tmp/wt   /", `C:\worktrees\wt   \`, "/tmp/wt\t/"} {
		if vErr := validateLinkPathInput(badLink, "Path", bareDir); !errors.Is(vErr, ErrInvalidWorktreeInput) {
			t.Fatalf("validateLinkPathInput(%q) = %v, want ErrInvalidWorktreeInput", badLink, vErr)
		}
	}

	// 3. Backlink parsing parity between readBacklinkGitDir (`List`) and evaluateNativePruneEntry (`Prune`),
	// plus 0o444 read-only file/subdir cleanup during `Registry.Remove(..., Force: true)`.
	_, wtRoot, repo, reg, c1, _, _ := initRepoWithEmptyAndFileCommits(t, RefBackendFiles, "")
	defer func() { _ = Close(repo) }()

	linkedPath := filepath.Join(wtRoot, "ro-linked")
	_, addRes, err := reg.Add(ctx, AddOptions{
		Path:      linkedPath,
		ID:        "ro1",
		Commit:    c1.ID(),
		WaitBound: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("reg.Add: %v", err)
	}
	roSubDir := filepath.Join(linkedPath, "ro-sub")
	if err := os.MkdirAll(roSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	roFile := filepath.Join(roSubDir, "readonly.bin")
	if err := os.WriteFile(roFile, []byte("readonly\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roSubDir, 0o555); err != nil {
		t.Fatal(err)
	}
	// Also place a 0o444 file inside the admin registration directory.
	if err := os.WriteFile(filepath.Join(addRes.GitDir, "ro-admin-note"), []byte("note\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(ctx, worktree.Target{ID: "ro1"}, RemoveOptions{
		Force:     true,
		WaitBound: 5 * time.Second,
	}); err != nil {
		_ = os.Chmod(roSubDir, 0o755)
		t.Fatalf("reg.Remove(Force=true on 0o444 files + 0o555 dir): %v", err)
	}
	if _, stErr := os.Lstat(linkedPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected linked worktree removed cleanly, got %v", stErr)
	}

	// Corrupt multi-line gitdir backlink is treated identically as corrupt/invalid by both List and Prune!
	corruptRegDir := filepath.Join(reg.Layout().CommonDir, "worktrees", "corrupt-nl")
	if err := os.MkdirAll(corruptRegDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptRegDir, "gitdir"), []byte("/line1/.git\n/line2/.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptRegDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptRegDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, blErr := readBacklinkGitDir(corruptRegDir)
	if !errors.Is(blErr, ErrCorrupt) {
		t.Fatalf("readBacklinkGitDir(multi-line) = %v, want ErrCorrupt", blErr)
	}
	cand, prunable := evaluateNativePruneEntry("corrupt-nl", corruptRegDir, time.Now().Add(time.Hour))
	if !prunable || cand.Reason != "invalid gitdir file" {
		t.Fatalf("evaluateNativePruneEntry(multi-line) = (%+v, %v), want invalid gitdir file", cand, prunable)
	}
}
