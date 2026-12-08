package gitdir_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestWriteFetchHeadReplaceAppendWorktreeIsolationAndErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-fetch-head-file",
		"REQ-remote-fetch-head-format",
	)

	ctx := context.Background()
	commonDir := t.TempDir()
	linkedWTGitDir := filepath.Join(commonDir, "worktrees", "wt1")
	if err := os.MkdirAll(linkedWTGitDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	id1, err := object.ParseID(object.SHA1, strings.Repeat("11", 20))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	id2, err := object.ParseID(object.SHA1, strings.Repeat("22", 20))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	id3, err := object.ParseID(object.SHA1, strings.Repeat("33", 20))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}

	// 1. Write into linked worktree's gitdir leaves commonDir untouched!
	opts := gitdir.DefaultWriteFetchHeadOptions()
	if err := gitdir.WriteFetchHead(ctx, linkedWTGitDir, []transport.FetchHeadRecord{
		{ID: id1, ForMerge: false, SourceName: "refs/tags/v1.0", RemoteURL: "https://u:secret@example.com/repo.git/"},
		{ID: id2, ForMerge: true, SourceName: "refs/heads/main", RemoteURL: "https://u:secret@example.com/repo.git/"},
	}, opts); err != nil {
		t.Fatalf("WriteFetchHead(replace): %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(commonDir, "FETCH_HEAD")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("linked worktree FETCH_HEAD must NOT write into commonDir, statErr=%v", statErr)
	}
	raw1, err := os.ReadFile(filepath.Join(linkedWTGitDir, "FETCH_HEAD"))
	if err != nil {
		t.Fatalf("ReadFile(FETCH_HEAD): %v", err)
	}
	if strings.Contains(string(raw1), "secret") {
		t.Fatalf("FETCH_HEAD leaked URL secret: %s", raw1)
	}
	parsed1, err := transport.ParseFetchHead(object.SHA1, raw1)
	if err != nil || len(parsed1) != 2 || parsed1[0].ID != id2 || !parsed1[0].ForMerge || parsed1[1].ID != id1 || parsed1[1].ForMerge {
		t.Fatalf("ParseFetchHead(replace) = (%+v, %v)", parsed1, err)
	}

	// 2. Append mode preserves existing bytes and appends new records!
	appendOpts := gitdir.DefaultWriteFetchHeadOptions()
	appendOpts.Mode = gitdir.FetchHeadAppend
	if err := gitdir.WriteFetchHead(ctx, linkedWTGitDir, []transport.FetchHeadRecord{
		{ID: id3, ForMerge: true, SourceName: "refs/heads/topic", RemoteURL: "https://example.com/other.git"},
	}, appendOpts); err != nil {
		t.Fatalf("WriteFetchHead(append): %v", err)
	}
	rawAppend, err := os.ReadFile(filepath.Join(linkedWTGitDir, "FETCH_HEAD"))
	if err != nil {
		t.Fatalf("ReadFile(append): %v", err)
	}
	parsedAppend, err := transport.ParseFetchHead(object.SHA1, rawAppend)
	if err != nil || len(parsedAppend) != 3 || parsedAppend[0].ID != id2 || parsedAppend[1].ID != id1 || parsedAppend[2].ID != id3 {
		t.Fatalf("ParseFetchHead(append) = (%+v, %v)", parsedAppend, err)
	}

	// 3. Subsequent replace via WriteFetchHeadTree over OSTree operates directly on the confined tree and rejects closed OSTree!
	osTree, err := filetree.OpenOS(linkedWTGitDir, filetree.OSOptions{
		Perm: fsio.SharedPerm{Kind: fsio.SharedPermExact, Mode: 0o700},
	})
	if err != nil {
		t.Fatalf("filetree.OpenOS: %v", err)
	}
	treeOpts := gitdir.DefaultWriteFetchHeadTreeOptions()
	if err := gitdir.WriteFetchHeadTree(ctx, osTree, []transport.FetchHeadRecord{
		{ID: id3, ForMerge: false, SourceName: "HEAD", RemoteURL: "https://example.com/only.git"},
	}, treeOpts); err != nil {
		_ = osTree.Close()
		t.Fatalf("WriteFetchHeadTree(OSTree replace): %v", err)
	}
	_ = osTree.Close()
	if err := gitdir.WriteFetchHeadTree(ctx, osTree, []transport.FetchHeadRecord{
		{ID: id1, ForMerge: false, SourceName: "HEAD", RemoteURL: "https://example.com/closed.git"},
	}, treeOpts); !errors.Is(err, gitdir.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("expected ErrStorageFailure + fs.ErrClosed on closed OSTree, got %v", err)
	}
	raw2, err := os.ReadFile(filepath.Join(linkedWTGitDir, "FETCH_HEAD"))
	if err != nil {
		t.Fatalf("ReadFile(second replace): %v", err)
	}
	parsed2, err := transport.ParseFetchHead(object.SHA1, raw2)
	if err != nil || len(parsed2) != 1 || parsed2[0].ID != id3 {
		t.Fatalf("ParseFetchHead(second replace) = (%+v, %v)", parsed2, err)
	}

	// 4. WriteFetchHeadTree over filetree.MemTree serializes concurrent FetchHeadAppend calls via FETCH_HEAD.lock without lost appends!
	memTree := filetree.NewMem(filetree.MemOptions{})
	const numWorkers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, numWorkers)
	concAppend := gitdir.DefaultWriteFetchHeadTreeOptions()
	concAppend.Mode = gitdir.FetchHeadAppend
	concAppend.LockTimeout = 5 * time.Second
	for i := range numWorkers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			wID, pErr := object.ParseID(object.SHA1, fmt.Sprintf("%02x", worker+1)+strings.Repeat("a1", 19))
			if pErr != nil {
				errCh <- pErr
				return
			}
			errCh <- gitdir.WriteFetchHeadTree(ctx, memTree, []transport.FetchHeadRecord{
				{ID: wID, ForMerge: false, SourceName: fmt.Sprintf("refs/heads/w%d", worker), RemoteURL: "https://example.com/mem.git"},
			}, concAppend)
		}(i)
	}
	wg.Wait()
	close(errCh)
	for wErr := range errCh {
		if wErr != nil {
			t.Fatalf("concurrent WriteFetchHeadTree(append): %v", wErr)
		}
	}
	memBytes, err := memTree.ReadFile(ctx, "FETCH_HEAD")
	if err != nil {
		t.Fatalf("memTree.ReadFile(FETCH_HEAD): %v", err)
	}
	memParsed, err := transport.ParseFetchHead(object.SHA1, memBytes)
	if err != nil || len(memParsed) != numWorkers {
		t.Fatalf("concurrent memTree ParseFetchHead len = %d (err=%v), want %d without lost appends", len(memParsed), err, numWorkers)
	}
	// Pre-held FETCH_HEAD.lock with LockTimeout=0 fails immediately with ErrStorageFailure wrapping filetree.ErrLockHeld!
	heldTreeLock, err := memTree.LockFile(ctx, "FETCH_HEAD", filetree.LockOptions{})
	if err != nil {
		t.Fatalf("memTree.LockFile(FETCH_HEAD): %v", err)
	}
	if err := gitdir.WriteFetchHeadTree(ctx, memTree, nil, treeOpts); !errors.Is(err, gitdir.ErrStorageFailure) || !errors.Is(err, filetree.ErrLockHeld) {
		t.Fatalf("expected ErrStorageFailure + filetree.ErrLockHeld when FETCH_HEAD.lock is held and LockTimeout=0, got %v", err)
	}
	_ = heldTreeLock.Rollback()

	// Inode-fenced rollback on OSTree: breaking stale FETCH_HEAD.lock and acquiring a fresh lock must NOT be unlinked by stale rollback!
	fenceDir := t.TempDir()
	fenceTree, err := filetree.OpenOS(fenceDir, filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fenceTree.Close() }()
	lk1, err := fenceTree.LockFile(ctx, "FETCH_HEAD", filetree.LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fenceDir, "FETCH_HEAD.lock")); err != nil {
		t.Fatal(err)
	}
	lk2, err := fenceTree.LockFile(ctx, "FETCH_HEAD", filetree.LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := lk1.Rollback(); err != nil {
		t.Fatalf("stale lk1.Rollback: %v", err)
	}
	if _, stErr := os.Lstat(filepath.Join(fenceDir, "FETCH_HEAD.lock")); stErr != nil {
		t.Fatalf("stale lk1.Rollback unlinked lk2's active FETCH_HEAD.lock: %v", stErr)
	}
	_ = lk2.Rollback()

	// Pre-held host FETCH_HEAD.lock fails WriteFetchHead with ErrStorageFailure wrapping lockfile.ErrLockHeld!
	heldHostLock, err := lockfile.Acquire(ctx, filepath.Join(linkedWTGitDir, "FETCH_HEAD"), lockfile.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := gitdir.WriteFetchHead(ctx, linkedWTGitDir, nil, opts); !errors.Is(err, gitdir.ErrStorageFailure) || !errors.Is(err, lockfile.ErrLockHeld) {
		t.Fatalf("expected ErrStorageFailure + lockfile.ErrLockHeld on WriteFetchHead contention, got %v", err)
	}
	_ = heldHostLock.Rollback()

	// 5. Validation errors:
	if err := gitdir.WriteFetchHead(ctx, "", nil, opts); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("expected ErrInvalidRepositoryInput on empty dir, got %v", err)
	}
	badMode := opts
	badMode.Mode = gitdir.FetchHeadWriteMode(99)
	if err := gitdir.WriteFetchHead(ctx, linkedWTGitDir, nil, badMode); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("expected ErrInvalidRepositoryInput on invalid mode, got %v", err)
	}
	badPerm := opts
	badPerm.Perm = fsio.SharedPerm{Kind: fsio.SharedPermKind(99)}
	if err := gitdir.WriteFetchHead(ctx, linkedWTGitDir, nil, badPerm); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("expected ErrInvalidRepositoryInput on invalid Perm, got %v", err)
	}
	badTreeLock := treeOpts
	badTreeLock.LockTimeout = -1
	if err := gitdir.WriteFetchHeadTree(ctx, memTree, nil, badTreeLock); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("expected ErrInvalidRepositoryInput on negative LockTimeout, got %v", err)
	}
	if err := gitdir.WriteFetchHeadTree(ctx, nil, nil, treeOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable on nil tree, got %v", err)
	}
}
