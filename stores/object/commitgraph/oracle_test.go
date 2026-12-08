//go:build gitgo_oracle

package objcommitgraph_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/stipulator/stipulate"
)

func loadOracleObjects(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	format object.Format,
) *objmem.Store {
	t.Helper()
	store, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut == "" {
		return store
	}
	lines := strings.Split(batchOut, "\n")
	objs := make([]object.Object, 0, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("unexpected batch-check line %q", line)
		}
		id, err := object.ParseID(format, fields[0])
		if err != nil {
			t.Fatalf("ParseID(%s): %v", fields[0], err)
		}
		kind, err := object.ParseKind(fields[1])
		if err != nil {
			t.Fatalf("ParseKind(%s): %v", fields[1], err)
		}
		payload := h.Run(ctx, repoDir, "cat-file", fields[1], fields[0])
		obj, err := object.NewLazyObject(id, kind, object.NewBytesContent(payload), nil)
		if err != nil {
			t.Fatalf("NewLazyObject(%s): %v", fields[0], err)
		}
		objs = append(objs, obj)
	}
	if err := store.Persist(ctx, objs...); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	return store
}

func collectOracleRefs(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	format object.Format,
) []object.ID {
	t.Helper()
	out := h.RunTrimmed(ctx, repoDir, "for-each-ref", "--format=%(objectname)")
	if out == "" {
		return nil
	}
	var ids []object.ID
	for _, line := range strings.Split(out, "\n") {
		id, err := object.ParseID(format, strings.TrimSpace(line))
		if err != nil {
			t.Fatalf("ParseID(%q): %v", line, err)
		}
		ids = append(ids, id)
	}
	return ids
}

func writeRepoFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func stepIdent(name string, sec int64) *testoracle.StepIdentity {
	return &testoracle.StepIdentity{
		AuthorName:     name,
		AuthorEmail:    strings.ToLower(name) + "@example.test",
		AuthorDate:     fmt.Sprintf("@%d +0000", sec),
		CommitterName:  "Committer",
		CommitterEmail: "committer@example.test",
		CommitterDate:  fmt.Sprintf("@%d +0000", sec),
	}
}

func assertGraphBytesEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	if bytes.Equal(got, want) {
		return
	}
	diffOff := min(len(got), len(want))
	for i := range diffOff {
		if got[i] != want[i] {
			diffOff = i
			break
		}
	}
	start := max(0, diffOff-16)
	gotEnd := min(len(got), diffOff+16)
	wantEnd := min(len(want), diffOff+16)
	t.Fatalf("%s bytes differ at offset %d (got %d bytes, want %d bytes):\n  got[%d:%d]  = %x\n  want[%d:%d] = %x",
		label, diffOff, len(got), len(want),
		start, gotEnd, got[start:gotEnd],
		start, wantEnd, want[start:wantEnd],
	)
}

func TestOracleDirectoryWriteVerifyPacksAndTransitions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-paths",
		"REQ-commit-graph-selection-packs",
		"REQ-commit-graph-publish",
		"REQ-commit-graph-publish-chain",
		"REQ-commit-graph-publish-transition",
		"REQ-commit-graph-expire-layers",
		"REQ-commit-graph-expire-layout",
		"REQ-commit-graph-expire-order",
		"REQ-commit-graph-native-bytes",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			h := testoracle.NewHarness(t,
				testoracle.WithConfig("core.commitGraph", "true"),
				testoracle.WithConfig("fetch.writeCommitGraph", "false"),
			)

			repoDir := filepath.Join(t.TempDir(), "repo")
			initArgs := []string{"init", "-b", "main"}
			if format == object.SHA256 {
				initArgs = append(initArgs, "--object-format=sha256")
			}
			initArgs = append(initArgs, repoDir)
			h.Run(ctx, "", initArgs...)

			writeRepoFile(t, repoDir, "src/a.txt", "v1\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: stepIdent("Alice", 1000),
				Args:     []string{"commit", "-m", "c1"},
			})

			writeRepoFile(t, repoDir, "src/café.txt", "v2\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: stepIdent("Bob", 2000),
				Args:     []string{"commit", "-m", "c2"},
			})

			h.Run(ctx, repoDir, "repack", "-ad")
			objDir := filepath.Join(repoDir, ".git", "objects")
			packEntries, err := os.ReadDir(filepath.Join(objDir, "pack"))
			if err != nil {
				t.Fatalf("ReadDir(pack): %v", err)
			}
			var idxNames []string
			for _, e := range packEntries {
				if strings.HasSuffix(e.Name(), ".idx") {
					idxNames = append(idxNames, e.Name())
				}
			}
			if len(idxNames) == 0 {
				t.Fatal("expected at least one .idx after repack")
			}

			// 1. Oracle --stdin-packs --changed-paths vs Store.Write(PackIndexes).
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:   repoDir,
				Stdin: []byte(strings.Join(idxNames, "\n") + "\n"),
				Args:  []string{"-c", "commitGraph.generationVersion=2", "commit-graph", "write", "--stdin-packs", "--changed-paths"},
			})
			wantPackBytes, err := os.ReadFile(filepath.Join(objDir, "info", "commit-graph"))
			if err != nil {
				t.Fatalf("ReadFile(oracle graph): %v", err)
			}

			mem := loadOracleObjects(t, ctx, h, repoDir, format)
			store, err := objcommitgraph.Open(ctx, objDir, nil, format, mem, nil, objcommitgraph.DefaultOptions())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = store.Close() }()

			// Verify oracle-written graph via Store.Verify!
			repOracle, err := store.Verify(ctx, commitgraph.DefaultVerifyOptions())
			if err != nil || !repOracle.Clean() || repOracle.Absent {
				t.Fatalf("Store.Verify(oracle graph) = (%+v, %v)", repOracle, err)
			}

			_ = os.Remove(filepath.Join(objDir, "info", "commit-graph"))
			wPacks := objcommitgraph.DefaultWriteOptions()
			wPacks.PackIndexes = idxNames
			wPacks.ChangedPaths = commitgraph.ChangedPathsEnabled
			resPacks, err := store.Write(ctx, wPacks)
			if err != nil {
				t.Fatalf("Store.Write(PackIndexes): %v", err)
			}
			assertGraphBytesEqual(t, "Store.Write(PackIndexes)", resPacks.File.Bytes(), wantPackBytes)
			h.Run(ctx, repoDir, "commit-graph", "verify")

			// 2. Add a 3rd commit and convert single -> split chain via Store.Write, then verify with oracle!
			writeRepoFile(t, repoDir, "src/c.txt", "v3\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: stepIdent("Carol", 3000),
				Args:     []string{"commit", "-m", "c3"},
			})
			mem2 := loadOracleObjects(t, ctx, h, repoDir, format)
			store2, err := objcommitgraph.Open(ctx, objDir, nil, format, mem2, nil, objcommitgraph.DefaultOptions())
			if err != nil {
				t.Fatalf("Open(store2): %v", err)
			}
			defer func() { _ = store2.Close() }()

			refs := collectOracleRefs(t, ctx, h, repoDir, format)
			wSplit := objcommitgraph.DefaultWriteOptions()
			wSplit.Selection = commitgraph.SelectReachable
			wSplit.Commits = refs
			wSplit.Split = commitgraph.SplitNoMerge
			resSplit, err := store2.Write(ctx, wSplit)
			if err != nil || resSplit.Chain == nil || resSplit.Chain.NumLayers() != 2 {
				t.Fatalf("Store.Write(single->split): (%+v, %v)", resSplit, err)
			}
			h.Run(ctx, repoDir, "commit-graph", "verify")
			h.Run(ctx, repoDir, "commit-graph", "verify", "--shallow")

			gotRevList := h.RunTrimmed(ctx, repoDir, "-c", "core.commitGraph=true", "rev-list", "HEAD")
			wantRevList := h.RunTrimmed(ctx, repoDir, "-c", "core.commitGraph=false", "rev-list", "HEAD")
			if gotRevList != wantRevList {
				t.Fatalf("rev-list with graph = %q, want %q", gotRevList, wantRevList)
			}

			// 3. Split -> single + Expire removes inactive chain and layers cleanly; oracle verify still succeeds!
			wBack := objcommitgraph.DefaultWriteOptions()
			wBack.Selection = commitgraph.SelectReachable
			wBack.Commits = refs
			if _, err := store2.Write(ctx, wBack); err != nil {
				t.Fatalf("Store.Write(split->single): %v", err)
			}
			expSum, err := store2.Expire(ctx, objcommitgraph.DefaultExpireOptions())
			if err != nil || len(expSum.Removed) < 2 {
				t.Fatalf("Store.Expire = (%+v, %v)", expSum, err)
			}
			h.Run(ctx, repoDir, "commit-graph", "verify")
		})
	}
}

func TestOracleAlternatesChainAndShallowNoOp(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-precedence",
		"REQ-commit-graph-alternate-layers",
		"REQ-commit-graph-alternate-readonly",
		"REQ-commit-graph-write-shallow",
		"REQ-commit-graph-shallow-read",
		"REQ-commit-graph-verify-shallow",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "true"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
		testoracle.WithConfig("protocol.file.allow", "always"),
	)

	baseDir := filepath.Join(t.TempDir(), "base")
	h.Run(ctx, "", "init", "-b", "main", baseDir)
	for i := 1; i <= 4; i++ {
		writeRepoFile(t, baseDir, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("v%d\n", i))
		h.Run(ctx, baseDir, "add", ".")
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      baseDir,
			Identity: stepIdent("BaseAuthor", int64(1000*i)),
			Args:     []string{"commit", "-m", fmt.Sprintf("c%d", i)},
		})
	}
	// Write a split chain in baseDir via oracle!
	h.Run(ctx, baseDir, "-c", "commitGraph.generationVersion=2", "commit-graph", "write", "--reachable", "--split", "--changed-paths")
	baseObjDir := filepath.Join(baseDir, ".git", "objects")

	// Create a fork sharing baseObjDir via objects/info/alternates.
	forkDir := filepath.Join(t.TempDir(), "fork")
	h.Run(ctx, "", "clone", "--shared", baseDir, forkDir)
	_ = os.RemoveAll(filepath.Join(forkDir, ".git", "objects", "info", "commit-graphs"))
	_ = os.Remove(filepath.Join(forkDir, ".git", "objects", "info", "commit-graph"))

	writeRepoFile(t, forkDir, "fork.txt", "fork-v1\n")
	h.Run(ctx, forkDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      forkDir,
		Identity: stepIdent("ForkAuthor", 5000),
		Args:     []string{"commit", "-m", "fork-c5"},
	})

	forkObjDir := filepath.Join(forkDir, ".git", "objects")
	forkMem := loadOracleObjects(t, ctx, h, forkDir, object.SHA1)
	forkRefs := collectOracleRefs(t, ctx, h, forkDir, object.SHA1)

	forkStore, err := objcommitgraph.Open(ctx, forkObjDir, []string{baseObjDir}, object.SHA1, forkMem, nil, objcommitgraph.DefaultOptions())
	if err != nil {
		t.Fatalf("Open(forkStore): %v", err)
	}
	defer func() { _ = forkStore.Close() }()

	// Before local write, forkStore discovers baseObjDir's split chain via alternates!
	gBefore, err := forkStore.CommitGraph(ctx)
	if err != nil || gBefore == nil || gBefore.NumCommits() != 4 {
		t.Fatalf("CommitGraph(alternate chain) = (%v, %v), want 4 commits", gBefore, err)
	}

	// Write split tip in forkStore extending baseObjDir's alternate layer without modifying baseObjDir!
	wFork := objcommitgraph.DefaultWriteOptions()
	wFork.Selection = commitgraph.SelectReachable
	wFork.Commits = forkRefs
	wFork.Split = commitgraph.SplitMerge
	resFork, err := forkStore.Write(ctx, wFork)
	if err != nil || resFork.Chain == nil || resFork.Chain.NumLayers() != 2 {
		t.Fatalf("forkStore.Write(split across alternate) = (%+v, %v)", resFork, err)
	}

	// Both oracle and Store.Verify (--shallow and full) must accept the cross-alternate chain!
	h.Run(ctx, forkDir, "commit-graph", "verify")
	h.Run(ctx, forkDir, "commit-graph", "verify", "--shallow")
	repShallow, err := forkStore.Verify(ctx, commitgraph.VerifyOptions{Shallow: true})
	if err != nil || !repShallow.Clean() || len(repShallow.ExaminedLayers) != 1 || len(repShallow.UnexaminedLayers) != 1 {
		t.Fatalf("forkStore.Verify(shallow) = (%+v, %v)", repShallow, err)
	}

	// Walk via forkStore matches git rev-list!
	headHex := h.RunTrimmed(ctx, forkDir, "rev-parse", "HEAD")
	headID, _ := object.ParseID(object.SHA1, headHex)
	headCommit, _ := revision.LazyCommit(headID, forkStore)
	walkEntries, _, err := revision.Collect(ctx, revision.WalkDefinition{Starts: []object.Commit{headCommit}})
	if err != nil || len(walkEntries) != 5 {
		t.Fatalf("Collect(forkStore) = (%d entries, %v), want 5", len(walkEntries), err)
	}

	// Shallow clone write no-op matches oracle!
	shallowDir := filepath.Join(t.TempDir(), "shallow")
	h.Run(ctx, "", "clone", "--depth=1", "file://"+baseDir, shallowDir)
	shallowRaw, err := os.ReadFile(filepath.Join(shallowDir, ".git", "shallow"))
	if err != nil {
		t.Fatalf("ReadFile(.git/shallow): %v", err)
	}
	shallowIDs, err := shallow.ParseFile(object.SHA1, shallowRaw, ".git/shallow")
	if err != nil || len(shallowIDs) == 0 {
		t.Fatalf("ParseShallowFile: (%v, %v)", shallowIDs, err)
	}
	shallowObjDir := filepath.Join(shallowDir, ".git", "objects")
	shallowMem := loadOracleObjects(t, ctx, h, shallowDir, object.SHA1)
	shallowStore, err := objcommitgraph.Open(ctx, shallowObjDir, nil, object.SHA1, shallowMem, shallow.StaticSource(shallowIDs...), objcommitgraph.DefaultOptions())
	if err != nil {
		t.Fatalf("Open(shallowStore): %v", err)
	}
	defer func() { _ = shallowStore.Close() }()

	shWriteRes, err := shallowStore.Write(ctx, objcommitgraph.DefaultWriteOptions())
	if err != nil || !shWriteRes.NoOp || !shWriteRes.ShallowNoOp {
		t.Fatalf("shallowStore.Write = (%+v, %v), want ShallowNoOp", shWriteRes, err)
	}
	h.Run(ctx, shallowDir, "commit-graph", "write", "--reachable")
	if _, err := os.Lstat(filepath.Join(shallowObjDir, "info", "commit-graph")); !os.IsNotExist(err) {
		t.Fatalf("expected no commit-graph in shallow repo, got %v", err)
	}
}
