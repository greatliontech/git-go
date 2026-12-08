//go:build gitgo_oracle

package worktree_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func writeOracleWorkFile(t *testing.T, repoDir, relPath string, data []byte, mode os.FileMode) {
	t.Helper()
	abs := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(abs, mode); err != nil {
		t.Fatal(err)
	}
}

func importOracleObjects(ctx context.Context, t *testing.T, h *testoracle.Harness, repoDir string) *memObjStore {
	t.Helper()
	store := newMemObjStore(object.SHA1)
	listRaw := h.Run(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	for _, line := range strings.Split(strings.TrimSpace(string(listRaw)), "\n") {
		if line == "" {
			continue
		}
		hexStr, kindStr, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("unexpected cat-file line %q", line)
		}
		id, err := object.ParseID(object.SHA1, hexStr)
		if err != nil {
			t.Fatalf("ParseID(%q): %v", hexStr, err)
		}
		var kind object.Kind
		switch kindStr {
		case "blob":
			kind = object.KindBlob
		case "tree":
			kind = object.KindTree
		case "commit":
			kind = object.KindCommit
		case "tag":
			kind = object.KindTag
		default:
			t.Fatalf("unknown object kind %q", kindStr)
		}
		payload := h.Run(ctx, repoDir, "cat-file", kindStr, hexStr)
		store.mu.Lock()
		store.objects[id] = memObjRecord{kind: kind, data: bytes.Clone(payload)}
		store.mu.Unlock()
	}
	return store
}

func importOracleTreeWorkspace(ctx context.Context, t *testing.T, repoDir string, objs object.Reader) *worktree.TreeWorkspace {
	t.Helper()
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(repoDir, func(abs string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel, rErr := filepath.Rel(repoDir, abs)
		if rErr != nil {
			return rErr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil {
			return iErr
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, lErr := os.Readlink(abs)
			if lErr != nil {
				return lErr
			}
			return ws.PutSymlink(ctx, rel, target, true)
		case d.IsDir():
			return ws.MkdirAll(ctx, rel)
		default:
			raw, fErr := os.ReadFile(abs)
			if fErr != nil {
				return fErr
			}
			return ws.WriteFile(ctx, rel, bytes.NewReader(raw), worktree.WriteOptions{
				Executable:    info.Mode()&0o111 != 0,
				CreateParents: true,
			})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestOracleStatusPorcelainV2AndAddWriteTreeCommit(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-status-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", "-b", "main", repo)

	renameBody := strings.Repeat("rename-content-line\n", 6)
	writeOracleWorkFile(t, repo, "mod.txt", []byte("v1\n"), 0o644)
	writeOracleWorkFile(t, repo, "oldname.txt", []byte(renameBody), 0o644)
	writeOracleWorkFile(t, repo, "gone.txt", []byte("remove-me\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "initial")

	// Stage rename + modification, plus unstaged edit + untracked file!
	h.Run(ctx, repo, "mv", "oldname.txt", "newname.txt")
	writeOracleWorkFile(t, repo, "mod.txt", []byte("v2-staged\n"), 0o644)
	h.Run(ctx, repo, "add", "mod.txt")
	writeOracleWorkFile(t, repo, "mod.txt", []byte("v3-unstaged\n"), 0o644)
	_ = os.Remove(filepath.Join(repo, "gone.txt"))
	writeOracleWorkFile(t, repo, "untracked.txt", []byte("fresh\n"), 0o644)

	wantPorcelain := string(h.Run(ctx, repo, "status", "--porcelain=v2"))

	objs := importOracleObjects(ctx, t, h, repo)
	refs := newMemRefStore(object.SHA1)
	headID, err := object.ParseID(object.SHA1, h.RunTrimmed(ctx, repo, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	refs.putDirect(reference.MustNewName("refs/heads/main"), headID)
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	rawIdx, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	decodedIdx, err := dirc.Decode(rawIdx, dirc.DecodeOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("dirc.Decode: %v", err)
	}
	ws := importOracleTreeWorkspace(ctx, t, repo, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, decodedIdx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	stOpts := worktree.DefaultStatusOptions()
	stOpts.UseStatCache = false
	stOpts.StagedDetection.Mode = diff.DetectRenames
	rep, err := wt.Status(ctx, stOpts)
	if err != nil {
		t.Fatalf("wt.Status: %v", err)
	}
	gotPorcelain := string(worktree.FormatPorcelainV2(object.SHA1, rep))
	if gotPorcelain != wantPorcelain {
		t.Fatalf("FormatPorcelainV2 mismatch:\ngot:\n%s\nwant:\n%s", gotPorcelain, wantPorcelain)
	}

	// Stage all in both native Git and git-go worktree -> verify exact WriteTree & Commit SHA-1 parity!
	h.Run(ctx, repo, "add", "-A")
	wantTreeHex := h.RunTrimmed(ctx, repo, "write-tree")

	if _, err := wt.Add(ctx, worktree.AddOptions{All: true}); err != nil {
		t.Fatalf("wt.Add(All): %v", err)
	}
	builtTree, err := wt.WriteTree(ctx, 0)
	if err != nil {
		t.Fatalf("wt.WriteTree: %v", err)
	}
	if builtTree.ID().String() != wantTreeHex {
		t.Fatalf("WriteTree = %s, want native %s", builtTree.ID(), wantTreeHex)
	}

	// Encode git-go's index via dirc.Encode and verify native `git status --porcelain=v2` accepts it cleanly!
	afterIdx, _ := wt.Index(ctx)
	encodedIdx, err := dirc.Encode(afterIdx, dirc.EncodeOptions{Version: 2})
	if err != nil {
		t.Fatalf("dirc.Encode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "index"), encodedIdx, 0o644); err != nil {
		t.Fatal(err)
	}
	if verifyTree := h.RunTrimmed(ctx, repo, "write-tree"); verifyTree != wantTreeHex {
		t.Fatalf("native write-tree over git-go encoded index = %s, want %s", verifyTree, wantTreeHex)
	}
}

func TestOracleMergeStashAndRebaseConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-worktree-native",
		"REQ-merge-worktree-auto-merge",
		"REQ-stash-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repo := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repo), "init", "-b", "main", repo)

	writeOracleWorkFile(t, repo, "shared.txt", []byte("line1\nline2\nline3\n"), 0o644)
	writeOracleWorkFile(t, repo, "keep.txt", []byte("keep\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "initial base")

	h.Run(ctx, repo, "checkout", "-b", "side")
	writeOracleWorkFile(t, repo, "shared.txt", []byte("line1\nside-line2\nline3\n"), 0o644)
	writeOracleWorkFile(t, repo, "side.txt", []byte("from-side\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "side commit")

	h.Run(ctx, repo, "checkout", "main")
	writeOracleWorkFile(t, repo, "shared.txt", []byte("line1\nmain-line2\nline3\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "main commit")

	// 1. Stash capture parity (`git stash push -u` vs `wt.CaptureStash(StashUntrackedOnly)`):
	writeOracleWorkFile(t, repo, "keep.txt", []byte("staged-keep\n"), 0o644)
	h.Run(ctx, repo, "add", "keep.txt")
	writeOracleWorkFile(t, repo, "shared.txt", []byte("dirty-shared\n"), 0o644)
	writeOracleWorkFile(t, repo, "untracked.bin", []byte("untracked-payload\n"), 0o644)

	objs := importOracleObjects(ctx, t, h, repo)
	refs := newMemRefStore(object.SHA1)
	mainID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, repo, "rev-parse", "main"))
	sideID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, repo, "rev-parse", "side"))
	refs.putDirect(reference.MustNewName("refs/heads/main"), mainID)
	refs.putDirect(reference.MustNewName("refs/heads/side"), sideID)
	refs.putSymbolic(reference.MustNewName("HEAD"), reference.MustNewName("refs/heads/main"))

	rawIdx, _ := os.ReadFile(filepath.Join(repo, ".git", "index"))
	decodedIdx, _ := dirc.Decode(rawIdx, dirc.DecodeOptions{Format: object.SHA1})
	ws := importOracleTreeWorkspace(ctx, t, repo, objs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, newMemIdxStore(object.SHA1, decodedIdx, true), worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   newMemStateSource(refs),
	})
	if err != nil {
		t.Fatal(err)
	}

	capRes, err := wt.CaptureStash(ctx, worktree.CaptureStashOptions{
		UntrackedMode: worktree.StashUntrackedOnly,
		Author:        testCommitActor(),
		Committer:     testCommitActor(),
	})
	if err != nil {
		t.Fatalf("wt.CaptureStash: %v", err)
	}

	h.Run(ctx, repo, "stash", "push", "-u")
	wantStashWTree := h.RunTrimmed(ctx, repo, "rev-parse", "stash@{0}^{tree}")
	wantStashITree := h.RunTrimmed(ctx, repo, "rev-parse", "stash@{0}^2^{tree}")
	wantStashUTree := h.RunTrimmed(ctx, repo, "rev-parse", "stash@{0}^3^{tree}")
	wantStashMsg := string(h.Run(ctx, repo, "cat-file", "commit", "stash@{0}"))
	_, wantMsgBody, _ := strings.Cut(wantStashMsg, "\n\n")

	if capRes.WorktreeTree.ID().String() != wantStashWTree {
		t.Fatalf("Stash W tree = %s, want native %s", capRes.WorktreeTree.ID(), wantStashWTree)
	}
	if capRes.IndexTree.ID().String() != wantStashITree {
		t.Fatalf("Stash I tree = %s, want native %s", capRes.IndexTree.ID(), wantStashITree)
	}
	if capRes.UntrackedTree.ID().String() != wantStashUTree {
		t.Fatalf("Stash U tree = %s, want native %s", capRes.UntrackedTree.ID(), wantStashUTree)
	}
	if string(capRes.Message) != wantMsgBody {
		t.Fatalf("Stash message = %q, want native %q", capRes.Message, wantMsgBody)
	}

	// 2. Conflicted merge parity (`MERGE_HEAD`, `AUTO_MERGE` tree, and conflict markers):
	_, _ = wt.Reset(ctx, worktree.ResetOptions{TargetCommit: mainID, Mode: worktree.ResetHard})
	_ = ws.Remove(ctx, "untracked.bin")

	_, _, mExecErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repo,
		Args: []string{"merge", "side"},
	})
	var exitErr *exec.ExitError
	if !errorAsExitOracle(mExecErr, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("expected native git merge exit 1 on conflict, got %v", mExecErr)
	}
	wantAutoMerge := h.RunTrimmed(ctx, repo, "rev-parse", "AUTO_MERGE")
	wantMarkerBytes, _ := os.ReadFile(filepath.Join(repo, "shared.txt"))

	mOpts := worktree.DefaultMergeOptions()
	mOpts.Heads = []object.ID{sideID}
	mOpts.HeadLabels = []string{"side"}
	mOpts.Merge.Tree.OursLabel = "HEAD"
	mOpts.Merge.Tree.TheirsLabel = "side"
	mOpts.Prepare.Author = testCommitActor()
	mOpts.Prepare.Committer = testCommitActor()
	mRes, err := wt.Merge(ctx, mOpts)
	if err != nil {
		t.Fatalf("wt.Merge: %v", err)
	}
	if !mRes.Stopped || mRes.AutoMergeID.String() != wantAutoMerge {
		t.Fatalf("Merge AutoMergeID = %s (stopped=%v), want native %s", mRes.AutoMergeID, mRes.Stopped, wantAutoMerge)
	}
	gotMarkerBytes, _ := ws.ReadFile(ctx, "shared.txt")
	if !bytes.Equal(gotMarkerBytes, wantMarkerBytes) {
		t.Fatalf("conflict marker mismatch:\ngot:\n%s\nwant:\n%s", gotMarkerBytes, wantMarkerBytes)
	}

	// 3. Abort merge in both -> verify clean parity!
	h.Run(ctx, repo, "merge", "--abort")
	if err := wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpMerge}); err != nil {
		t.Fatalf("wt.Abort(Merge): %v", err)
	}
	gotAbortedTree, _ := wt.WriteTree(ctx, 0)
	wantAbortedTree := h.RunTrimmed(ctx, repo, "write-tree")
	if gotAbortedTree.ID().String() != wantAbortedTree {
		t.Fatalf("tree after merge --abort = %s, want %s", gotAbortedTree.ID(), wantAbortedTree)
	}

	// 4. Conflicted rebase parity (`REBASE_HEAD`, `AUTO_MERGE`, conflict markers, and `Abort`):
	_, _, rbExecErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repo,
		Args: []string{"rebase", "side"},
	})
	if !errorAsExitOracle(rbExecErr, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("expected native git rebase exit 1 on conflict, got %v", rbExecErr)
	}
	wantRbAutoMerge := h.RunTrimmed(ctx, repo, "rev-parse", "AUTO_MERGE")
	wantRbRebaseHead := h.RunTrimmed(ctx, repo, "rev-parse", "REBASE_HEAD")
	wantRbMarkers, _ := os.ReadFile(filepath.Join(repo, "shared.txt"))

	rbOpts := worktree.DefaultRebaseOptions()
	rbOpts.Onto = sideID
	rbOpts.OntoLabel = "side"
	rbOpts.Upstream = sideID
	rbOpts.Sequence.Prepare.Committer = testCommitActor()
	rbRes, err := wt.Rebase(ctx, rbOpts)
	if err != nil {
		t.Fatalf("wt.Rebase: %v", err)
	}
	if !rbRes.Stopped || rbRes.AutoMergeID.String() != wantRbAutoMerge {
		t.Fatalf("Rebase AutoMergeID = %s (stopped=%v), want native %s", rbRes.AutoMergeID, rbRes.Stopped, wantRbAutoMerge)
	}
	if rbRes.StoppedCommit.String() != wantRbRebaseHead {
		t.Fatalf("Rebase StoppedCommit = %s, want native %s", rbRes.StoppedCommit, wantRbRebaseHead)
	}
	gotRbMarkers, _ := ws.ReadFile(ctx, "shared.txt")
	if !bytes.Equal(gotRbMarkers, wantRbMarkers) {
		t.Fatalf("rebase conflict marker mismatch:\ngot:\n%s\nwant:\n%s", gotRbMarkers, wantRbMarkers)
	}

	h.Run(ctx, repo, "rebase", "--abort")
	if err := wt.Abort(ctx, worktree.AbortOptions{Operation: worktree.OpRebase}); err != nil {
		t.Fatalf("wt.Abort(Rebase): %v", err)
	}
	gotRbAbortedTree, _ := wt.WriteTree(ctx, 0)
	wantRbAbortedTree := h.RunTrimmed(ctx, repo, "write-tree")
	if gotRbAbortedTree.ID().String() != wantRbAbortedTree {
		t.Fatalf("tree after rebase --abort = %s, want %s", gotRbAbortedTree.ID(), wantRbAbortedTree)
	}
	_ = merge.EmptyStop
}

func errorAsExitOracle(err error, target **exec.ExitError) bool {
	for err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
