//go:build gitgo_oracle

package describe_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/stipulator/stipulate"
)

func loadOracleObjects(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) *memObjectStore {
	t.Helper()
	store := newMemObjectStore(format)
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
		lazy, err := object.NewLazyObject(id, kind, object.NewBytesContent(raw), nil)
		if err != nil {
			t.Fatalf("NewLazyObject(%s): %v", id, err)
		}
		store.put(lazy)
	}
	return store
}

func loadOracleRefs(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) *memRefView {
	t.Helper()
	view := newMemRefView(format)

	rawOut := strings.TrimSuffix(string(h.Run(ctx, repoDir, "for-each-ref", "--format=%(refname)\t%(objectname)\t%(symref)", "refs/")), "\n")
	if rawOut != "" {
		for _, line := range strings.Split(rawOut, "\n") {
			parts := strings.Split(line, "\t")
			if len(parts) != 3 {
				t.Fatalf("unexpected for-each-ref line %q", line)
			}
			refName, objHex, symTarget := parts[0], parts[1], parts[2]
			if symTarget != "" {
				view.setSymbolic(refName, symTarget)
				continue
			}
			id, err := object.ParseID(format, objHex)
			if err != nil {
				t.Fatalf("ParseID(%s): %v", objHex, err)
			}
			view.setDirect(refName, id)
		}
	}

	// Inspect HEAD (symbolic or detached direct).
	symOut, _, symErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: []string{"symbolic-ref", "-q", "HEAD"},
	})
	if symErr == nil {
		target := strings.TrimSpace(string(symOut))
		if target != "" {
			view.setSymbolic("HEAD", target)
		}
	} else {
		revOut, _, revErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  repoDir,
			Args: []string{"rev-parse", "--verify", "-q", "HEAD"},
		})
		if revErr == nil {
			headHex := strings.TrimSpace(string(revOut))
			if headHex != "" {
				id, err := object.ParseID(format, headHex)
				if err != nil {
					t.Fatalf("ParseID(HEAD=%s): %v", headHex, err)
				}
				view.setDirect("HEAD", id)
			}
		}
	}
	return view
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

func oracleIdent(name string, aSec, cSec int64) *testoracle.StepIdentity {
	return &testoracle.StepIdentity{
		AuthorName:     name,
		AuthorEmail:    strings.ToLower(name) + "@example.test",
		AuthorDate:     fmt.Sprintf("@%d +0000", aSec),
		CommitterName:  name,
		CommitterEmail: strings.ToLower(name) + "@example.test",
		CommitterDate:  fmt.Sprintf("@%d +0000", cSec),
	}
}

func assertOracleCommitDescribeMatches(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	store *memObjectStore,
	refs *memRefView,
	commit object.Commit,
	opts describe.Options,
	cliFlags ...string,
) {
	t.Helper()
	args := append([]string{"describe"}, cliFlags...)
	args = append(args, commit.ID().String())

	stdout, stderr, cliErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: args,
	})

	effOpts := opts
	if !effOpts.SuppressSuffix && effOpts.Abbreviator == nil {
		effOpts.Abbreviator = object.UniqueIDAbbreviator(store, -1, uint64(store.count()), store.Format())
	}
	got, gotErr := describe.Describe(ctx, store, refs, commit, effOpts)

	if cliErr != nil {
		if !errors.Is(gotErr, describe.ErrCannotDescribe) {
			t.Fatalf("Describe(%v, %s) err = %v (res=%+v), oracle failed with stderr=%q",
				cliFlags, commit.ID(), gotErr, got, string(stderr))
		}
		return
	}
	if gotErr != nil {
		t.Fatalf("Describe(%v, %s) failed with %v, oracle succeeded with %q (stderr=%q)",
			cliFlags, commit.ID(), gotErr, strings.TrimSpace(string(stdout)), string(stderr))
	}

	wantIdent := strings.TrimSpace(string(stdout))
	if got.Identifier != wantIdent {
		t.Fatalf("Describe(%v, %s) Identifier = %q, oracle = %q\ngot=%+v\nstderr=%s",
			cliFlags, commit.ID(), got.Identifier, wantIdent, got, string(stderr))
	}

	if !got.FallbackUsed {
		if got.Match == nil || len(got.Candidates) == 0 {
			t.Fatalf("Describe(%v, %s) missing Match/Candidates: %+v", cliFlags, commit.ID(), got)
		}
		if got.Distance != got.Match.Depth || got.Match.RefName != got.Candidates[0].RefName {
			t.Fatalf("Describe(%v, %s) inconsistent Match/Distance: %+v", cliFlags, commit.ID(), got)
		}
		for i := 1; i < len(got.Candidates); i++ {
			prev, cur := got.Candidates[i-1], got.Candidates[i]
			if cur.Depth < prev.Depth || (cur.Depth == prev.Depth && cur.DiscoveryOrder < prev.DiscoveryOrder) {
				t.Fatalf("Describe(%v, %s) unsorted Candidates: %+v", cliFlags, commit.ID(), got.Candidates)
			}
		}
	}
}

func TestOracleCommitDescribeMatrix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-inputs",
		"REQ-describe-names",
		"REQ-describe-patterns",
		"REQ-describe-same-commit",
		"REQ-describe-display-name",
		"REQ-describe-exact",
		"REQ-describe-candidates",
		"REQ-describe-walk",
		"REQ-describe-depth",
		"REQ-describe-search-stop",
		"REQ-describe-winner",
		"REQ-describe-depth-finish",
		"REQ-describe-search-data",
		"REQ-describe-fallback",
		"REQ-describe-abbreviation",
		"REQ-describe-render",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "false"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, "", "init", "-b", "main", repoDir)

	// Build a rich merge + nested-tag + misnamed-tag + notes + lightweight/annotated DAG:
	//   cRoot (T=1000): annotated tags eq-a (T=1050), eq-b (T=1050), older-ann (T=1010), lw-root
	//   cA1   (T=2000, parent=cRoot): nested annotated tag outer-ref -> inner-tag -> cA1
	//   cB1   (T=2500, parent=cRoot): misnamed ref refs/tags/external-alias -> tag object named "embedded-v2"
	//   cA2   (T=3000, parent=cA1): lightweight tag lw-near
	//   cB2   (T=3500, parent=cB1): branch refs/heads/side-tip
	//   cMerge(T=4000, parents=[cA2, cB2])
	//   cTop  (T=5000, parent=cMerge): git note under refs/notes/commits
	writeRepoFile(t, repoDir, "base.txt", "root\n")
	h.Run(ctx, repoDir, "add", "base.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "cRoot"},
	})
	rootHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Equal-date annotated tags eq-a and eq-b, plus older annotated tag and lightweight tag on cRoot.
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Tagger", 1010, 1010),
		Args:     []string{"tag", "-a", "-m", "older", "z-older", rootHex},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Tagger", 1050, 1050),
		Args:     []string{"tag", "-a", "-m", "equal b", "eq-b", rootHex},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Tagger", 1050, 1050),
		Args:     []string{"tag", "-a", "-m", "equal a", "eq-a", rootHex},
	})
	h.Run(ctx, repoDir, "tag", "lw-root", rootHex)

	// Branch A: cA1 -> cA2
	h.Run(ctx, repoDir, "checkout", "-b", "branch-a", rootHex)
	writeRepoFile(t, repoDir, "a1.txt", "a1\n")
	h.Run(ctx, repoDir, "add", "a1.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 2000, 2000),
		Args:     []string{"commit", "-m", "cA1"},
	})
	cA1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Nested tag on cA1: refs/tags/nested-v1 -> outerTag -> innerTag -> cA1 (delete inner ref after creating outer!).
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Tagger", 2010, 2010),
		Args:     []string{"tag", "-a", "-m", "inner", "inner-temp", cA1Hex},
	})
	innerTagHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/inner-temp")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Tagger", 2020, 2020),
		Args:     []string{"tag", "-a", "-m", "outer", "nested-v1", innerTagHex},
	})
	h.Run(ctx, repoDir, "tag", "-d", "inner-temp")

	writeRepoFile(t, repoDir, "a2.txt", "a2\n")
	h.Run(ctx, repoDir, "add", "a2.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 3000, 3000),
		Args:     []string{"commit", "-m", "cA2"},
	})
	cA2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	h.Run(ctx, repoDir, "tag", "lw-near", cA2Hex)

	// Branch B: cB1 -> cB2
	h.Run(ctx, repoDir, "checkout", "-b", "side-tip", rootHex)
	writeRepoFile(t, repoDir, "b1.txt", "b1\n")
	h.Run(ctx, repoDir, "add", "b1.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 2500, 2500),
		Args:     []string{"commit", "-m", "cB1"},
	})
	cB1Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Misnamed annotated tag on cB1: tag object has embedded name "embedded-v2",
	// stored at "refs/tags/external-alias".
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Tagger", 2510, 2510),
		Args:     []string{"tag", "-a", "-m", "misnamed", "embedded-v2", cB1Hex},
	})
	misnamedObjHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/embedded-v2")
	h.Run(ctx, repoDir, "update-ref", "refs/tags/external-alias", misnamedObjHex)
	h.Run(ctx, repoDir, "tag", "-d", "embedded-v2")

	writeRepoFile(t, repoDir, "b2.txt", "b2\n")
	h.Run(ctx, repoDir, "add", "b2.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Bob", 3500, 3500),
		Args:     []string{"commit", "-m", "cB2"},
	})
	cB2Hex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Merge side-tip into branch-a on main -> cMerge -> cTop
	h.Run(ctx, repoDir, "checkout", "main")
	h.Run(ctx, repoDir, "reset", "--hard", cA2Hex)
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 4000, 4000),
		Args:     []string{"merge", "--no-ff", "-m", "cMerge", cB2Hex},
	})
	cMergeHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	writeRepoFile(t, repoDir, "top.txt", "top\n")
	h.Run(ctx, repoDir, "add", "top.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleIdent("Alice", 5000, 5000),
		Args:     []string{"commit", "-m", "cTop"},
	})
	cTopHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Create a non-head/tag/remote ref under refs/custom/note-like pointing directly to cTop!
	h.Run(ctx, repoDir, "update-ref", "refs/custom/direct-top", cTopHex)

	store := loadOracleObjects(t, ctx, h, repoDir, object.SHA1)
	refs := loadOracleRefs(t, ctx, h, repoDir, object.SHA1)

	mustCommit := func(hex string) object.Commit {
		id, err := object.ParseID(object.SHA1, hex)
		if err != nil {
			t.Fatal(err)
		}
		return store.commit(t, id)
	}

	commits := []object.Commit{
		mustCommit(rootHex),
		mustCommit(cA1Hex),
		mustCommit(cB1Hex),
		mustCommit(cA2Hex),
		mustCommit(cB2Hex),
		mustCommit(cMergeHex),
		mustCommit(cTopHex),
	}

	type optionVariant struct {
		name  string
		mod   func(*describe.Options)
		flags []string
	}
	variants := []optionVariant{
		{"default", func(*describe.Options) {}, nil},
		{"long", func(o *describe.Options) { o.Long = true }, []string{"--long"}},
		{"abbrev-0", func(o *describe.Options) { o.SuppressSuffix = true }, []string{"--abbrev=0"}},
		{"abbrev-12", func(o *describe.Options) {
			o.Abbreviator = object.UniqueIDAbbreviator(store, 12, uint64(store.count()), store.Format())
		}, []string{"--abbrev=12"}},
		{"tags", func(o *describe.Options) { o.Scope = describe.ScopeAllTags }, []string{"--tags"}},
		{"tags-long", func(o *describe.Options) { o.Scope = describe.ScopeAllTags; o.Long = true }, []string{"--tags", "--long"}},
		{"all", func(o *describe.Options) { o.Scope = describe.ScopeAllRefs }, []string{"--all"}},
		{"all-match-star", func(o *describe.Options) {
			o.Scope = describe.ScopeAllRefs
			o.Include = mustCompilePatterns(t, "*")
		}, []string{"--all", "--match", "*"}},
		{"first-parent", func(o *describe.Options) { o.FirstParent = true }, []string{"--first-parent"}},
		{"first-parent-cand-1", func(o *describe.Options) {
			o.FirstParent = true
			o.MaxCandidates = 1
		}, []string{"--first-parent", "--candidates=1"}},
		{"candidates-1", func(o *describe.Options) { o.MaxCandidates = 1 }, []string{"--candidates=1"}},
		{"candidates-2-tags", func(o *describe.Options) {
			o.Scope = describe.ScopeAllTags
			o.MaxCandidates = 2
		}, []string{"--tags", "--candidates=2"}},
		{"exact-match", func(o *describe.Options) { o.MaxCandidates = 0 }, []string{"--exact-match"}},
		{"exact-match-always", func(o *describe.Options) {
			o.MaxCandidates = 0
			o.Fallback = true
		}, []string{"--exact-match", "--always"}},
		{"match-exclude-always", func(o *describe.Options) {
			o.Include = mustCompilePatterns(t, "eq-*", "nested-*")
			o.Exclude = mustCompilePatterns(t, "nested-*")
			o.Fallback = true
		}, []string{"--match", "eq-*", "--match", "nested-*", "--exclude", "nested-*", "--always"}},
		{"no-match-always", func(o *describe.Options) {
			o.Include = mustCompilePatterns(t, "nonexistent-*")
			o.Fallback = true
		}, []string{"--match", "nonexistent-*", "--always"}},
		{"no-match-fail", func(o *describe.Options) {
			o.Include = mustCompilePatterns(t, "nonexistent-*")
		}, []string{"--match", "nonexistent-*"}},
	}

	for _, c := range commits {
		for _, v := range variants {
			opts := describe.DefaultOptions()
			v.mod(&opts)
			assertOracleCommitDescribeMatches(t, ctx, h, repoDir, store, refs, c, opts, v.flags...)
		}
	}

	// Dedicated exact-distance verification (REQ-describe-winner): v2 has true
	// distance 3 ({c5,c4,c3}) while v3 has true distance 4 ({c5,c4,c2,c1}), so
	// exact DAG distance selects v2-3-g<abbrev> even though native git's
	// non-reranked heuristic returns v3-4-g<abbrev> (REQ-conformance-nonwire-heuristics).
	nrDir := filepath.Join(t.TempDir(), "norerank")
	h.Run(ctx, "", "init", "-b", "main", nrDir)
	writeRepoFile(t, nrDir, "f.txt", "0\n")
	h.Run(ctx, nrDir, "add", "f.txt")
	h.RunWith(ctx, testoracle.RunRequest{Dir: nrDir, Identity: oracleIdent("A", 1000, 1000), Args: []string{"commit", "-m", "c0"}})
	nrC0Hex := h.RunTrimmed(ctx, nrDir, "rev-parse", "HEAD")

	writeRepoFile(t, nrDir, "f.txt", "1\n")
	h.Run(ctx, nrDir, "add", "f.txt")
	h.RunWith(ctx, testoracle.RunRequest{Dir: nrDir, Identity: oracleIdent("A", 1010, 1010), Args: []string{"commit", "-m", "c1"}})
	writeRepoFile(t, nrDir, "f.txt", "2\n")
	h.Run(ctx, nrDir, "add", "f.txt")
	h.RunWith(ctx, testoracle.RunRequest{Dir: nrDir, Identity: oracleIdent("A", 1020, 1020), Args: []string{"commit", "-m", "c2"}})
	nrC2Hex := h.RunTrimmed(ctx, nrDir, "rev-parse", "HEAD")
	h.RunWith(ctx, testoracle.RunRequest{Dir: nrDir, Identity: oracleIdent("T", 2002, 2002), Args: []string{"tag", "-a", "-m", "v2", "v2", nrC2Hex}})

	h.Run(ctx, nrDir, "checkout", "-b", "side", nrC0Hex)
	writeRepoFile(t, nrDir, "side.txt", "3\n")
	h.Run(ctx, nrDir, "add", "side.txt")
	h.RunWith(ctx, testoracle.RunRequest{Dir: nrDir, Identity: oracleIdent("A", 1030, 1030), Args: []string{"commit", "-m", "c3"}})
	nrC3Hex := h.RunTrimmed(ctx, nrDir, "rev-parse", "HEAD")
	h.RunWith(ctx, testoracle.RunRequest{Dir: nrDir, Identity: oracleIdent("T", 2003, 2003), Args: []string{"tag", "-a", "-m", "v3", "v3", nrC3Hex}})

	h.Run(ctx, nrDir, "checkout", "main")
	h.RunWith(ctx, testoracle.RunRequest{Dir: nrDir, Identity: oracleIdent("A", 1040, 1040), Args: []string{"merge", "--no-ff", "-m", "c4", nrC3Hex}})
	writeRepoFile(t, nrDir, "top.txt", "5\n")
	h.Run(ctx, nrDir, "add", "top.txt")
	h.RunWith(ctx, testoracle.RunRequest{Dir: nrDir, Identity: oracleIdent("A", 1050, 1050), Args: []string{"commit", "-m", "c5"}})
	nrC5Hex := h.RunTrimmed(ctx, nrDir, "rev-parse", "HEAD")

	nrStore := loadOracleObjects(t, ctx, h, nrDir, object.SHA1)
	nrRefs := loadOracleRefs(t, ctx, h, nrDir, object.SHA1)
	nrC5ID, err := object.ParseID(object.SHA1, nrC5Hex)
	if err != nil {
		t.Fatal(err)
	}
	nrOpts := describe.DefaultOptions()
	nrOpts.Abbreviator = object.UniqueIDAbbreviator(nrStore, -1, uint64(nrStore.count()), nrStore.Format())
	gotNR, err := describe.Describe(ctx, nrStore, nrRefs, nrStore.commit(t, nrC5ID), nrOpts)
	if err != nil {
		t.Fatalf("Describe(exact closer): %v", err)
	}
	wantAbbrev := nrC5Hex[:7]
	if gotNR.Identifier != "v2-3-g"+wantAbbrev || gotNR.Distance != 3 || len(gotNR.Candidates) != 2 ||
		gotNR.Candidates[0].DisplayName != "v2" || gotNR.Candidates[0].Depth != 3 ||
		gotNR.Candidates[1].DisplayName != "v3" || gotNR.Candidates[1].Depth != 4 {
		t.Fatalf("Describe(exact closer) = %+v, want v2-3-g%s ahead of v3(4)", gotNR, wantAbbrev)
	}
	if cntV2 := h.RunTrimmed(ctx, nrDir, "rev-list", "--count", "v2..HEAD"); cntV2 != "3" {
		t.Fatalf("oracle rev-list --count v2..HEAD = %q, want \"3\"", cntV2)
	}
	if cntV3 := h.RunTrimmed(ctx, nrDir, "rev-list", "--count", "v3..HEAD"); cntV3 != "4" {
		t.Fatalf("oracle rev-list --count v3..HEAD = %q, want \"4\"", cntV3)
	}
	if nativeNR := h.RunTrimmed(ctx, nrDir, "describe", nrC5Hex); !strings.HasPrefix(nativeNR, "v3-4-g") {
		t.Fatalf("oracle describe(norerank) = %q, want v3-4-g* confirming documented non-reranked heuristic divergence", nativeNR)
	}
}

func TestOracleBlobDescribeAndSHA256(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-blob",
		"REQ-describe-blob-head",
		"REQ-describe-render",
		"REQ-describe-abbreviation",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	h := testoracle.NewHarness(t,
		testoracle.WithConfig("core.commitGraph", "false"),
		testoracle.WithConfig("fetch.writeCommitGraph", "false"),
	)

	// 1. Unborn HEAD refuses blob description cleanly in both oracle and DescribeBlobFromHEAD.
	unbornDir := filepath.Join(t.TempDir(), "unborn")
	h.Run(ctx, "", "init", "-b", "main", unbornDir)
	blobHexUnborn := strings.TrimSpace(string(h.RunStdin(ctx, unbornDir, []byte("unborn-blob\n"), "hash-object", "-w", "--stdin")))
	unbornStore := loadOracleObjects(t, ctx, h, unbornDir, object.SHA1)
	unbornRefs := loadOracleRefs(t, ctx, h, unbornDir, object.SHA1)
	unbornBlobID, err := object.ParseID(object.SHA1, blobHexUnborn)
	if err != nil {
		t.Fatal(err)
	}
	_, _, cliUnbornErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  unbornDir,
		Args: []string{"describe", "--always", blobHexUnborn},
	})
	if cliUnbornErr == nil {
		t.Fatal("expected git describe <blob> on unborn branch to fail")
	}
	fbOpts := describe.DefaultOptions()
	fbOpts.Fallback = true
	_, gotUnbornErr := describe.BlobFromHEAD(ctx, unbornStore, unbornRefs, unbornStore.blob(t, unbornBlobID), fbOpts)
	var cdErr *describe.CannotDescribeError
	if !errors.As(gotUnbornErr, &cdErr) || cdErr.Reason != describe.ReasonUnbornHEAD {
		t.Fatalf("DescribeBlobFromHEAD(unborn) = %v, want ReasonUnbornHEAD", gotUnbornErr)
	}

	// 2. SHA-256 repository with blob introduction, duplicate canonical tree paths
	// ("a/nested.txt" vs "a_root.txt"), later rename, and unreachable blob!
	sha256Dir := filepath.Join(t.TempDir(), "repo256")
	h.Run(ctx, "", "init", "--object-format=sha256", "-b", "main", sha256Dir)

	writeRepoFile(t, sha256Dir, "dir/first.txt", "alpha-content\n")
	writeRepoFile(t, sha256Dir, "a/nested.txt", "tie-break-content\n")
	writeRepoFile(t, sha256Dir, "a_root.txt", "tie-break-content\n")
	h.Run(ctx, sha256Dir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      sha256Dir,
		Identity: oracleIdent("Alice", 1000, 1000),
		Args:     []string{"commit", "-m", "c1"},
	})
	c1Hex := h.RunTrimmed(ctx, sha256Dir, "rev-parse", "HEAD")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      sha256Dir,
		Identity: oracleIdent("Tagger", 1050, 1050),
		Args:     []string{"tag", "-a", "-m", "v1.0", "v1.0", c1Hex},
	})

	// Rename dir/first.txt -> moved/second.txt in c2.
	if err := os.Remove(filepath.Join(sha256Dir, "dir", "first.txt")); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, sha256Dir, "moved/second.txt", "alpha-content\n")
	h.Run(ctx, sha256Dir, "add", "-A")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      sha256Dir,
		Identity: oracleIdent("Alice", 2000, 2000),
		Args:     []string{"commit", "-m", "c2"},
	})

	alphaBlobHex := h.RunTrimmed(ctx, sha256Dir, "rev-parse", "HEAD:moved/second.txt")
	tieBlobHex := h.RunTrimmed(ctx, sha256Dir, "rev-parse", "HEAD:a_root.txt")
	danglingBlobHex := strings.TrimSpace(string(h.RunStdin(ctx, sha256Dir, []byte("dangling-blob\n"), "hash-object", "-w", "--stdin")))

	store256 := loadOracleObjects(t, ctx, h, sha256Dir, object.SHA256)
	refs256 := loadOracleRefs(t, ctx, h, sha256Dir, object.SHA256)

	for _, bHex := range []string{alphaBlobHex, tieBlobHex} {
		bid, pErr := object.ParseID(object.SHA256, bHex)
		if pErr != nil {
			t.Fatal(pErr)
		}
		want := h.RunTrimmed(ctx, sha256Dir, "describe", bHex)
		opts := describe.DefaultOptions()
		opts.Abbreviator = object.UniqueIDAbbreviator(store256, -1, uint64(store256.count()), object.SHA256)
		got, dErr := describe.BlobFromHEAD(ctx, store256, refs256, store256.blob(t, bid), opts)
		if dErr != nil {
			t.Fatalf("DescribeBlobFromHEAD(%s): %v", bHex, dErr)
		}
		if got.Identifier != want {
			t.Fatalf("DescribeBlobFromHEAD(%s) = %q, oracle = %q", bHex, got.Identifier, want)
		}
	}

	// Unreachable dangling blob fails in both oracle and DescribeBlobFromHEAD.
	danglingID, err := object.ParseID(object.SHA256, danglingBlobHex)
	if err != nil {
		t.Fatal(err)
	}
	_, _, cliDanglingErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  sha256Dir,
		Args: []string{"describe", danglingBlobHex},
	})
	if cliDanglingErr == nil {
		t.Fatal("expected git describe on dangling blob to fail")
	}
	_, gotDanglingErr := describe.BlobFromHEAD(ctx, store256, refs256, store256.blob(t, danglingID), describe.DefaultOptions())
	if !errors.As(gotDanglingErr, &cdErr) || cdErr.Reason != describe.ReasonBlobNotReachable {
		t.Fatalf("DescribeBlobFromHEAD(dangling) = %v, want ReasonBlobNotReachable", gotDanglingErr)
	}
}
