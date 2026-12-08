//go:build gitgo_oracle

package commitgraph_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

func loadOracleMemStore(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) *memStore {
	t.Helper()
	store := newMemStore(format)
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut == "" {
		return store
	}
	for _, line := range strings.Split(batchOut, "\n") {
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
		raw := h.Run(ctx, repoDir, "cat-file", fields[1], fields[0])
		store.putRawBytes(t, id, kind, raw)
	}
	return store
}

func collectOracleRefTargets(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) []object.ID {
	t.Helper()
	out := h.RunTrimmed(ctx, repoDir, "for-each-ref", "--format=%(objectname)")
	if out == "" {
		return nil
	}
	var ids []object.ID
	for _, line := range strings.Split(out, "\n") {
		id, err := object.ParseID(format, strings.TrimSpace(line))
		if err != nil {
			t.Fatalf("ParseID(ref target %q): %v", line, err)
		}
		ids = append(ids, id)
	}
	return ids
}

func writeOracleFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func oracleStepIdent(name string, aSec, cSec int64) *testoracle.StepIdentity {
	return &testoracle.StepIdentity{
		AuthorName:     name,
		AuthorEmail:    strings.ToLower(name) + "@example.test",
		AuthorDate:     fmt.Sprintf("@%d +0000", aSec),
		CommitterName:  "Committer",
		CommitterEmail: "committer@example.test",
		CommitterDate:  fmt.Sprintf("@%d +0000", cSec),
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

func TestOracleCommitGraphStandaloneNativeBytesAndVerify(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-native-bytes",
		"REQ-commit-graph-header",
		"REQ-commit-graph-write-chunks",
		"REQ-commit-graph-write-generation",
		"REQ-commit-graph-write-bloom",
		"REQ-commit-graph-bloom-versions",
		"REQ-commit-graph-bloom-defaults",
		"REQ-commit-graph-bloom-written-parameters",
		"REQ-commit-graph-verify",
		"REQ-commit-graph-verify-objects",
		"REQ-commit-graph-verify-generations",
		"REQ-commit-graph-verify-bloom",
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

			// Root commit (T=1000) with nested directories.
			writeOracleFile(t, repoDir, "dir/sub/base.txt", "root\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleStepIdent("Alice", 1000, 1000),
				Args:     []string{"commit", "-m", "root"},
			})
			rootHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

			// Branch b1 (T=3000) with UTF-8 non-ASCII path (exercises signed vs unsigned MurmurHash3 byte lanes!).
			h.Run(ctx, repoDir, "checkout", "-b", "b1", rootHex)
			writeOracleFile(t, repoDir, "dir/café.txt", "utf8 path\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleStepIdent("Bob", 3000, 3000),
				Args:     []string{"commit", "-m", "branch b1 utf8"},
			})

			// Branch b2 (T=2500).
			h.Run(ctx, repoDir, "checkout", "-b", "b2", rootHex)
			writeOracleFile(t, repoDir, "other/two.txt", "two\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleStepIdent("Carol", 2500, 2500),
				Args:     []string{"commit", "-m", "branch b2"},
			})

			// Branch b3 (T=2600).
			h.Run(ctx, repoDir, "checkout", "-b", "b3", rootHex)
			writeOracleFile(t, repoDir, "third/three.txt", "three\n")
			h.Run(ctx, repoDir, "add", ".")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleStepIdent("Dave", 2600, 2600),
				Args:     []string{"commit", "-m", "branch b3"},
			})

			// Octopus merge on main with clock-skewed timestamp (T=500 < parents 3000/2500/2600),
			// exercising both EDGE (3 parents) and GDA2 corrected-date offsets!
			h.Run(ctx, repoDir, "checkout", "main")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				Identity: oracleStepIdent("Eve", 500, 500),
				Args:     []string{"merge", "--no-ff", "-m", "octopus merge", "b1", "b2", "b3"},
			})

			store := loadOracleMemStore(t, ctx, h, repoDir, format)
			refTargets := collectOracleRefTargets(t, ctx, h, repoDir, format)
			graphPath := filepath.Join(repoDir, ".git", "objects", "info", "commit-graph")

			// 1. Standalone without changed-paths: byte-for-byte identical!
			h.Run(ctx, repoDir, "commit-graph", "write", "--reachable")
			nativeNoBloom, err := os.ReadFile(graphPath)
			if err != nil {
				t.Fatalf("ReadFile(nativeNoBloom): %v", err)
			}
			optsNoBloom := commitgraph.DefaultWriteOptions()
			optsNoBloom.Selection = commitgraph.SelectReachable
			optsNoBloom.Commits = refTargets
			optsNoBloom.ChangedPaths = commitgraph.ChangedPathsDisabled
			builtNoBloom, err := commitgraph.Build(ctx, store, nil, optsNoBloom)
			if err != nil {
				t.Fatalf("Build(noBloom): %v", err)
			}
			assertGraphBytesEqual(t, "standalone no-Bloom", builtNoBloom.Bytes, nativeNoBloom)

			// 2. Standalone with changed-paths Bloom v1 (signed byte widening on dir/café.txt): byte-for-byte identical!
			_ = os.Remove(graphPath)
			h.Run(ctx, repoDir, "-c", "commitGraph.changedPathsVersion=1", "commit-graph", "write", "--reachable", "--changed-paths")
			nativeBloomV1, err := os.ReadFile(graphPath)
			if err != nil {
				t.Fatalf("ReadFile(nativeBloomV1): %v", err)
			}
			optsV1 := commitgraph.DefaultWriteOptions()
			optsV1.Selection = commitgraph.SelectReachable
			optsV1.Commits = refTargets
			optsV1.ChangedPaths = commitgraph.ChangedPathsEnabled
			optsV1.BloomHashVersion = commitgraph.BloomVersion1
			builtV1, err := commitgraph.Build(ctx, store, nil, optsV1)
			if err != nil {
				t.Fatalf("Build(v1): %v", err)
			}
			assertGraphBytesEqual(t, "standalone Bloom v1", builtV1.Bytes, nativeBloomV1)

			// 3. Standalone with changed-paths Bloom v2 (unsigned byte assembly): byte-for-byte identical!
			_ = os.Remove(graphPath)
			h.Run(ctx, repoDir, "-c", "commitGraph.changedPathsVersion=2", "commit-graph", "write", "--reachable", "--changed-paths")
			nativeBloomV2, err := os.ReadFile(graphPath)
			if err != nil {
				t.Fatalf("ReadFile(nativeBloomV2): %v", err)
			}
			optsV2 := commitgraph.DefaultWriteOptions()
			optsV2.Selection = commitgraph.SelectReachable
			optsV2.Commits = refTargets
			optsV2.ChangedPaths = commitgraph.ChangedPathsEnabled
			optsV2.BloomHashVersion = commitgraph.BloomVersion2
			builtV2, err := commitgraph.Build(ctx, store, nil, optsV2)
			if err != nil {
				t.Fatalf("Build(v2): %v", err)
			}
			assertGraphBytesEqual(t, "standalone Bloom v2", builtV2.Bytes, nativeBloomV2)

			// 4. Bidirectional verification: native `commit-graph verify` accepts our bytes,
			// and VerifyBytesAgainstObjects accepts native bytes cleanly!
			_ = os.Remove(graphPath)
			if err := os.WriteFile(graphPath, builtV2.Bytes, 0o644); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, repoDir, "commit-graph", "verify")

			rep, err := commitgraph.VerifyBytesAgainstObjects(ctx, format, nativeBloomV2, graphPath, store, commitgraph.DefaultVerifyOptions())
			if err != nil || !rep.Clean() {
				t.Fatalf("VerifyBytesAgainstObjects(nativeBloomV2) = (%+v, %v)", rep, err)
			}
		})
	}
}

func TestOracleCommitGraphSplitChainNativeBytes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-native-bytes",
		"REQ-commit-graph-chain",
		"REQ-commit-graph-base",
		"REQ-commit-graph-write-split",
		"REQ-commit-graph-verify-shallow",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "true"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	// Step 1: 4 initial commits -> initial `--split --changed-paths` layer.
	for i := 1; i <= 4; i++ {
		writeOracleFile(t, repoDir, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("v%d\n", i))
		h.Run(ctx, repoDir, "add", ".")
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      repoDir,
			Identity: oracleStepIdent("Alice", int64(1000*i), int64(1000*i)),
			Args:     []string{"commit", "-m", fmt.Sprintf("c%d", i)},
		})
	}

	readDiskSplitChain := func() (chainBytes []byte, layers []commitgraph.LayerInput) {
		chainsDir := filepath.Join(repoDir, ".git", "objects", "info", "commit-graphs")
		rawChain, err := os.ReadFile(filepath.Join(chainsDir, "commit-graph-chain"))
		if err != nil {
			t.Fatalf("ReadFile(commit-graph-chain): %v", err)
		}
		ids, err := commitgraph.ParseChainFile(object.SHA1, rawChain, "commit-graph-chain")
		if err != nil {
			t.Fatalf("ParseChainFile: %v", err)
		}
		out := make([]commitgraph.LayerInput, len(ids))
		for i, id := range ids {
			layerPath := filepath.Join(chainsDir, fmt.Sprintf("graph-%s.graph", id))
			lb, err := os.ReadFile(layerPath)
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", layerPath, err)
			}
			f, err := commitgraph.OpenFileAt(object.SHA1, lb, layerPath)
			if err != nil {
				t.Fatalf("OpenFileAt(%s): %v", layerPath, err)
			}
			out[i] = commitgraph.LayerInput{File: f, Location: layerPath, Local: true}
		}
		return rawChain, out
	}

	h.Run(ctx, repoDir, "commit-graph", "write", "--reachable", "--split", "--changed-paths")
	nativeChain1, nativeLayers1 := readDiskSplitChain()

	store1 := loadOracleMemStore(t, ctx, h, repoDir, object.SHA1)
	s1Opts := commitgraph.DefaultWriteOptions()
	s1Opts.Selection = commitgraph.SelectReachable
	s1Opts.Commits = collectOracleRefTargets(t, ctx, h, repoDir, object.SHA1)
	s1Opts.Split = commitgraph.SplitMerge
	s1Opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	s1, err := commitgraph.BuildSplit(ctx, store1, nil, s1Opts)
	if err != nil {
		t.Fatalf("BuildSplit(step1): %v", err)
	}
	assertGraphBytesEqual(t, "step 1 split chain", s1.ChainBytes, nativeChain1)
	assertGraphBytesEqual(t, "step 1 split layer", s1.NewLayerBytes, nativeLayers1[0].File.Bytes())

	// Step 2: Add 1 commit -> `--split=no-merge --changed-paths` (4 > 2*1 anyway, explicit no-merge).
	writeOracleFile(t, repoDir, "f5.txt", "v5\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 5000, 5000),
		Args:     []string{"commit", "-m", "c5"},
	})
	h.Run(ctx, repoDir, "commit-graph", "write", "--reachable", "--split=no-merge", "--changed-paths")
	nativeChain2, nativeLayers2 := readDiskSplitChain()

	store2 := loadOracleMemStore(t, ctx, h, repoDir, object.SHA1)
	s2Opts := commitgraph.DefaultWriteOptions()
	s2Opts.Selection = commitgraph.SelectReachable
	s2Opts.Commits = collectOracleRefTargets(t, ctx, h, repoDir, object.SHA1)
	s2Opts.Split = commitgraph.SplitNoMerge
	s2Opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	s2, err := commitgraph.BuildSplit(ctx, store2, nativeLayers1, s2Opts)
	if err != nil {
		t.Fatalf("BuildSplit(step2 no-merge): %v", err)
	}
	assertGraphBytesEqual(t, "step 2 split=no-merge chain", s2.ChainBytes, nativeChain2)
	assertGraphBytesEqual(t, "step 2 split=no-merge layer", s2.NewLayerBytes, nativeLayers2[1].File.Bytes())

	// Step 3: Add 1 commit -> `--split --size-multiple=2 --changed-paths`
	// Pending=1; top layer has 1 commit (1 <= 2*1 -> merges top layer -> pending=2; base layer has 4 <= 2*2 -> merges base too!).
	writeOracleFile(t, repoDir, "f6.txt", "v6\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 6000, 6000),
		Args:     []string{"commit", "-m", "c6"},
	})
	h.Run(ctx, repoDir, "commit-graph", "write", "--reachable", "--split", "--size-multiple=2", "--changed-paths")
	nativeChain3, nativeLayers3 := readDiskSplitChain()

	store3 := loadOracleMemStore(t, ctx, h, repoDir, object.SHA1)
	s3Opts := commitgraph.DefaultWriteOptions()
	s3Opts.Selection = commitgraph.SelectReachable
	s3Opts.Commits = collectOracleRefTargets(t, ctx, h, repoDir, object.SHA1)
	s3Opts.Split = commitgraph.SplitMerge
	s3Opts.SizeMultiple = 2
	s3Opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	s3, err := commitgraph.BuildSplit(ctx, store3, nativeLayers2, s3Opts)
	if err != nil {
		t.Fatalf("BuildSplit(step3 cascade merge): %v", err)
	}
	assertGraphBytesEqual(t, "step 3 split cascade-merge chain", s3.ChainBytes, nativeChain3)
	assertGraphBytesEqual(t, "step 3 split cascade-merge layer", s3.NewLayerBytes, nativeLayers3[0].File.Bytes())

	// Step 4: Add 1 commit with `--split=no-merge`, then `--split=replace` -> byte-for-byte identical!
	writeOracleFile(t, repoDir, "f7.txt", "v7\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 7000, 7000),
		Args:     []string{"commit", "-m", "c7"},
	})
	h.Run(ctx, repoDir, "commit-graph", "write", "--reachable", "--split=no-merge", "--changed-paths")
	_, beforeReplace := readDiskSplitChain()
	h.Run(ctx, repoDir, "commit-graph", "write", "--reachable", "--split=replace", "--changed-paths")
	nativeChain4, nativeLayers4 := readDiskSplitChain()

	store4 := loadOracleMemStore(t, ctx, h, repoDir, object.SHA1)
	s4Opts := commitgraph.DefaultWriteOptions()
	s4Opts.Selection = commitgraph.SelectReachable
	s4Opts.Commits = collectOracleRefTargets(t, ctx, h, repoDir, object.SHA1)
	s4Opts.Split = commitgraph.SplitReplace
	s4Opts.ChangedPaths = commitgraph.ChangedPathsEnabled
	s4, err := commitgraph.BuildSplit(ctx, store4, beforeReplace, s4Opts)
	if err != nil {
		t.Fatalf("BuildSplit(step4 replace): %v", err)
	}
	assertGraphBytesEqual(t, "step 4 split=replace chain", s4.ChainBytes, nativeChain4)
	assertGraphBytesEqual(t, "step 4 split=replace layer", s4.NewLayerBytes, nativeLayers4[0].File.Bytes())
	h.Run(ctx, repoDir, "commit-graph", "verify", "--shallow")
	h.Run(ctx, repoDir, "commit-graph", "verify")
}

func TestOracleCommitGraphDivergencesTruncatedTimeAndPrunedMembership(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-truncated-time",
		"REQ-commit-graph-membership",
		"REQ-commit-graph-write-time",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)

	// Part 1: >= 2^34 committer timestamp truncation divergence.
	repoTime := filepath.Join(t.TempDir(), "repo-time")
	h.Run(ctx, "", "init", "-b", "main", repoTime)
	writeOracleFile(t, repoTime, "a.txt", "hello\n")
	h.Run(ctx, repoTime, "add", "a.txt")
	treeHex := h.RunTrimmed(ctx, repoTime, "write-tree")

	const fullSec = int64(1<<34) + 123
	const low34Sec = uint64(123)
	rawCommitPayload := fmt.Sprintf(
		"tree %s\nauthor Alice <alice@example.test> 1000 +0000\ncommitter Alice <alice@example.test> %d +0000\n\nfar future\n",
		treeHex, fullSec,
	)
	commitHex := strings.TrimSpace(string(h.RunWith(ctx, testoracle.RunRequest{
		Dir:   repoTime,
		Stdin: []byte(rawCommitPayload),
		Args:  []string{"hash-object", "-t", "commit", "-w", "--stdin"},
	})))
	h.Run(ctx, repoTime, "update-ref", "refs/heads/main", commitHex)

	storeTime := loadOracleMemStore(t, ctx, h, repoTime, object.SHA1)
	commitID, _ := object.ParseID(object.SHA1, commitHex)
	treeID, _ := object.ParseID(object.SHA1, treeHex)

	// Our Build refuses >= 2^34 with UnrepresentableGraphError rather than silently truncating!
	if _, err := commitgraph.Build(ctx, storeTime, nil, commitgraph.DefaultWriteOptions()); !errors.Is(err, commitgraph.ErrUnrepresentableGraph) {
		t.Fatalf("Build(>= 2^34) = %v, want ErrUnrepresentableGraph", err)
	}

	// Write a trailer-valid CGPH v1 file storing the low 34 bits (123) into .git/objects/info/commit-graph.
	var oidf [1024]byte
	for b := int(commitID.RawBytes()[0]); b < 256; b++ {
		binary.BigEndian.PutUint32(oidf[b*4:(b+1)*4], 1)
	}
	var cdat [36]byte
	copy(cdat[0:20], treeID.RawBytes())
	binary.BigEndian.PutUint32(cdat[20:24], commitgraph.ParentNone)
	binary.BigEndian.PutUint32(cdat[24:28], commitgraph.ParentNone)
	binary.BigEndian.PutUint32(cdat[28:32], 1<<2)
	binary.BigEndian.PutUint32(cdat[32:36], uint32(low34Sec))
	truncGraph := assembleCustomCGPH(t, object.SHA1, 1, 1, 0, []customChunk{
		{id: commitgraph.ChunkOIDFanout, data: oidf[:]},
		{id: commitgraph.ChunkOIDLookup, data: commitID.RawBytes()},
		{id: commitgraph.ChunkCommitData, data: cdat[:]},
	})
	graphPath := filepath.Join(repoTime, ".git", "objects", "info", "commit-graph")
	if err := os.MkdirAll(filepath.Dir(graphPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(graphPath, truncGraph, 0o644); err != nil {
		t.Fatal(err)
	}

	// Native Git with core.commitGraph=false reads authoritative 17179869307,
	// whereas core.commitGraph=true reads truncated 123 from CDAT!
	nativeOff := h.RunTrimmed(ctx, repoTime, "-c", "core.commitGraph=false", "rev-list", "--timestamp", "-1", commitHex)
	nativeOn := h.RunTrimmed(ctx, repoTime, "-c", "core.commitGraph=true", "rev-list", "--timestamp", "-1", commitHex)
	wantOff := fmt.Sprintf("%d %s", fullSec, commitHex)
	wantOn := fmt.Sprintf("%d %s", low34Sec, commitHex)
	if nativeOff != wantOff || nativeOn != wantOn {
		t.Fatalf("native truncation probe: off=%q (want %q) on=%q (want %q)", nativeOff, wantOff, nativeOn, wantOn)
	}

	// Our TrustVerified preserves fullSec; default TrustNativeChecksum reproduces low34Sec!
	extFile, err := commitgraph.OpenFile(object.SHA1, truncGraph)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	verOpts := commitgraph.DefaultReaderOptions()
	verOpts.Trust = commitgraph.TrustVerified
	rVer, _ := commitgraph.WrapReader(storeTime, extFile, verOpts)
	objVer, _ := rVer.Object(ctx, commitID)
	commVer, err := objVer.(object.Commit).Committer(ctx)
	if err != nil || commVer.When.Seconds != fullSec {
		t.Fatalf("TrustVerified Committer.When.Seconds = %d, want %d", commVer.When.Seconds, fullSec)
	}
	rNat, _ := commitgraph.WrapReader(storeTime, extFile, commitgraph.DefaultReaderOptions())
	objNat, _ := rNat.Object(ctx, commitID)
	secNat, okNat, err := rNat.CommitterTime(ctx, objNat.ID())
	if err != nil || !okNat || secNat != int64(low34Sec) {
		t.Fatalf("TrustNativeChecksum CommitterTime = (%d, %v, %v), want %d", secNat, okNat, err, low34Sec)
	}

	// Part 2: Missing loose parent commit membership divergence during parent traversal.
	repoPrune := filepath.Join(t.TempDir(), "repo-prune")
	h.Run(ctx, "", "init", "-b", "main", repoPrune)
	writeOracleFile(t, repoPrune, "m.txt", "root\n")
	h.Run(ctx, repoPrune, "add", "m.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoPrune,
		Identity: oracleStepIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "root"},
	})
	rootPruneHex := h.RunTrimmed(ctx, repoPrune, "rev-parse", "HEAD")
	rootPruneID, _ := object.ParseID(object.SHA1, rootPruneHex)

	writeOracleFile(t, repoPrune, "e.txt", "child\n")
	h.Run(ctx, repoPrune, "add", "e.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoPrune,
		Identity: oracleStepIdent("Alice", 2000, 2000),
		Args:     []string{"commit", "-m", "child"},
	})
	childHex := h.RunTrimmed(ctx, repoPrune, "rev-parse", "HEAD")
	childID, _ := object.ParseID(object.SHA1, childHex)

	// Write commit-graph covering both commits, load remaining objects minus rootPruneID,
	// then delete rootPruneHex's loose object on disk while leaving childHex intact!
	h.Run(ctx, repoPrune, "-c", "core.commitGraph=true", "commit-graph", "write", "--reachable")
	storeAfterPrune := loadOracleMemStore(t, ctx, h, repoPrune, object.SHA1)
	storeAfterPrune.deleteObject(rootPruneID)

	loosePath := filepath.Join(repoPrune, ".git", "objects", rootPruneHex[:2], rootPruneHex[2:])
	if err := os.Remove(loosePath); err != nil {
		t.Fatalf("Remove(loose commit %s): %v", loosePath, err)
	}

	// Native Git with core.commitGraph=true walks from childHex into deleted rootPruneHex via
	// the stale commit-graph without checking object membership, whereas core.commitGraph=false fails!
	nativeStaleOn := h.RunTrimmed(ctx, repoPrune, "-c", "core.commitGraph=true", "rev-list", childHex)
	wantStaleWalk := childHex + "\n" + rootPruneHex
	if nativeStaleOn != wantStaleWalk {
		t.Fatalf("expected native commit-graph walk %q, got %q", wantStaleWalk, nativeStaleOn)
	}
	_, _, errOff := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoPrune,
		Args: []string{"-c", "core.commitGraph=false", "rev-list", childHex},
	})
	if errOff == nil {
		t.Fatalf("expected core.commitGraph=false rev-list over deleted parent to fail")
	}

	// WrapReader gates every commit lookup on Has(ctx, id), refusing to resurrect deleted rootPruneID!
	staleGraphBytes, err := os.ReadFile(filepath.Join(repoPrune, ".git", "objects", "info", "commit-graph"))
	if err != nil {
		t.Fatal(err)
	}
	staleFile, err := commitgraph.OpenFile(object.SHA1, staleGraphBytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, trust := range []commitgraph.TrustMode{commitgraph.TrustVerified, commitgraph.TrustNativeChecksum} {
		opts := commitgraph.DefaultReaderOptions()
		opts.Trust = trust
		rPrune, err := commitgraph.WrapReader(storeAfterPrune, staleFile, opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rPrune.Object(ctx, rootPruneID); !errors.Is(err, object.ErrNotFound) {
			t.Fatalf("WrapReader(trust=%s) resurrected deleted commit %s: err=%v", trust, rootPruneID, err)
		}
		childObj, err := rPrune.Object(ctx, childID)
		if err != nil {
			t.Fatalf("WrapReader(trust=%s) Object(child): %v", trust, err)
		}
		if _, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts: []object.Commit{childObj.(object.Commit)},
		}); !errors.Is(err, object.ErrNotFound) {
			t.Fatalf("revision.Collect(trust=%s) over deleted parent = %v, want ErrNotFound", trust, err)
		}
	}
}
