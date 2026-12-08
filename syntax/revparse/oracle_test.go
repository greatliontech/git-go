//go:build gitgo_oracle

package revparse_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/stipulator/stipulate"
)

type oracleSnapshot struct {
	objs    object.Reader
	refs    *memRefStore
	idx     index.Reader
	opNames revparse.OperationNames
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

func oracleStepIdent(name string, sec int64) *testoracle.StepIdentity {
	return &testoracle.StepIdentity{
		AuthorName:     name,
		AuthorEmail:    strings.ToLower(name) + "@example.test",
		AuthorDate:     fmt.Sprintf("@%d +0000", sec),
		CommitterName:  name,
		CommitterEmail: strings.ToLower(name) + "@example.test",
		CommitterDate:  fmt.Sprintf("@%d +0000", sec),
	}
}

func loadOracleSnapshot(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string, format object.Format) oracleSnapshot {
	t.Helper()

	// 1. Load all repository objects via cat-file.
	rawStore := newMemObjectStore(format)
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut != "" {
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
			lazy, err := object.NewLazyObject(id, kind, object.NewBytesContent(raw), rawStore)
			if err != nil {
				t.Fatalf("NewLazyObject(%s): %v", id, err)
			}
			rawStore.objs[id] = lazy
		}
	}

	var objs object.Reader = rawStore
	shallowPath := filepath.Join(repoDir, ".git", "shallow")
	if shallowBytes, err := os.ReadFile(shallowPath); err == nil {
		var boundary []object.ID
		for _, line := range strings.Split(strings.TrimSpace(string(shallowBytes)), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			id, pErr := object.ParseID(format, line)
			if pErr != nil {
				t.Fatalf("parse shallow ID %q: %v", line, pErr)
			}
			boundary = append(boundary, id)
		}
		if len(boundary) > 0 {
			objs = shallow.WithBoundaries(rawStore, boundary)
		}
	}

	// 2. Load references (refs/* + root refs HEAD, ORIG_HEAD).
	refs := newMemRefStore(format)
	forEachOut := h.RunTrimmed(ctx, repoDir, "for-each-ref", "--format=%(refname)\t%(symref)\t%(objectname)")
	if forEachOut != "" {
		for _, line := range strings.Split(forEachOut, "\n") {
			parts := strings.Split(line, "\t")
			if len(parts) != 3 {
				t.Fatalf("unexpected for-each-ref line %q", line)
			}
			refName, symTarget, hexID := parts[0], parts[1], parts[2]
			if symTarget != "" {
				refs.setSymbolic(refName, symTarget)
				continue
			}
			id, err := object.ParseID(format, hexID)
			if err != nil {
				t.Fatalf("ParseID(%s): %v", hexID, err)
			}
			refs.setDirect(refName, id)
		}
	}
	for _, rootRef := range []string{"HEAD", "ORIG_HEAD"} {
		symOut, _, symErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  repoDir,
			Args: []string{"symbolic-ref", "-q", rootRef},
		})
		if symErr == nil {
			target := strings.TrimSpace(string(symOut))
			if target != "" {
				refs.setSymbolic(rootRef, target)
				continue
			}
		}
		revOut, _, revErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  repoDir,
			Args: []string{"rev-parse", "--verify", "-q", rootRef},
		})
		if revErr == nil {
			id, err := object.ParseID(format, strings.TrimSpace(string(revOut)))
			if err == nil {
				refs.setDirect(rootRef, id)
			}
		}
	}

	// 3. Load reflog files from .git/logs into newest-first order.
	logsDir := filepath.Join(repoDir, ".git", "logs")
	if _, err := os.Stat(logsDir); err == nil {
		wErr := filepath.WalkDir(logsDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			rel, rErr := filepath.Rel(logsDir, path)
			if rErr != nil {
				return rErr
			}
			refKey := filepath.ToSlash(rel)
			rawLog, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			var entries []reflog.Entry
			for len(rawLog) > 0 {
				nl := bytes.IndexByte(rawLog, '\n')
				if nl < 0 {
					t.Fatalf("reflog %s missing trailing LF", refKey)
				}
				line := rawLog[:nl+1]
				rawLog = rawLog[nl+1:]
				entry, pErr := reflog.ParseLogLine(format, refKey, line)
				if pErr != nil {
					t.Fatalf("ParseLogLine(%s): %v", refKey, pErr)
				}
				entries = append(entries, entry)
			}
			slices.Reverse(entries)
			refs.setHistoryNewestFirst(refKey, entries)
			return nil
		})
		if wErr != nil {
			t.Fatalf("walk logs: %v", wErr)
		}
	}

	// 4. Load index entries via ls-files --stage -z.
	lsRaw := h.Run(ctx, repoDir, "ls-files", "--stage", "-z")
	var idxEntries []index.Entry
	for _, rec := range bytes.Split(lsRaw, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		tabIdx := bytes.IndexByte(rec, '\t')
		if tabIdx < 0 {
			t.Fatalf("unexpected ls-files record %q", rec)
		}
		meta := strings.Fields(string(rec[:tabIdx]))
		path := string(rec[tabIdx+1:])
		if len(meta) != 3 {
			t.Fatalf("unexpected ls-files meta %q", meta)
		}
		modeBits, err := strconv.ParseUint(meta[0], 8, 32)
		if err != nil {
			t.Fatalf("parse mode %q: %v", meta[0], err)
		}
		id, err := object.ParseID(format, meta[1])
		if err != nil {
			t.Fatalf("parse stage oid %q: %v", meta[1], err)
		}
		stageNum, err := strconv.Atoi(meta[2])
		if err != nil {
			t.Fatalf("parse stage %q: %v", meta[2], err)
		}
		idxEntries = append(idxEntries, index.Entry{
			Path:  path,
			Stage: index.Stage(stageNum),
			Mode:  object.Mode(modeBits),
			ID:    id,
		})
	}
	idx := mustIndexWithEntries(t, format, idxEntries...)

	// 5. Load FETCH_HEAD and MERGE_HEAD if present.
	var opNames revparse.OperationNames
	if fhBytes, err := os.ReadFile(filepath.Join(repoDir, ".git", "FETCH_HEAD")); err == nil {
		for _, line := range strings.Split(strings.TrimSuffix(string(fhBytes), "\n"), "\n") {
			if line == "" {
				continue
			}
			tabIdx := strings.IndexByte(line, '\t')
			if tabIdx < 0 {
				continue
			}
			id, pErr := object.ParseID(format, strings.TrimSpace(line[:tabIdx]))
			if pErr != nil {
				continue
			}
			rest := line[tabIdx+1:]
			notForMerge := strings.HasPrefix(rest, "not-for-merge\t")
			opNames.FetchHead = append(opNames.FetchHead, revparse.FetchHeadRecord{
				ID:          id,
				NotForMerge: notForMerge,
			})
		}
	}
	if mhBytes, err := os.ReadFile(filepath.Join(repoDir, ".git", "MERGE_HEAD")); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(mhBytes)), "\n") {
			if line == "" {
				continue
			}
			if id, pErr := object.ParseID(format, strings.TrimSpace(line)); pErr == nil {
				opNames.MergeHeads = append(opNames.MergeHeads, id)
			}
		}
	}

	return oracleSnapshot{
		objs:    objs,
		refs:    refs,
		idx:     index.NewReader(idx),
		opNames: opNames,
	}
}

func TestOracleRevParseConformanceSHA1AndSHA256(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-grammar",
		"REQ-revision-parse-binding",
		"REQ-revision-search-braces",
		"REQ-revision-object-result",
		"REQ-revision-full-id",
		"REQ-revision-short-id",
		"REQ-revision-hints",
		"REQ-revision-name-order",
		"REQ-revision-reference-resolution",
		"REQ-revision-operation-names",
		"REQ-revision-at",
		"REQ-revision-describe",
		"REQ-revision-ambiguity-data",
		"REQ-revision-ambiguous-prefix",
		"REQ-revision-parent",
		"REQ-revision-generation",
		"REQ-revision-shallow",
		"REQ-revision-peel",
		"REQ-revision-peel-empty",
		"REQ-revision-peel-object",
		"REQ-revision-range",
		"REQ-revision-symmetric",
		"REQ-revision-negative",
		"REQ-revision-parent-sets",
		"REQ-revision-history-lookup",
		"REQ-revision-history-number",
		"REQ-revision-history-default",
		"REQ-revision-history-date",
		"REQ-revision-history-truncation",
		"REQ-revision-date-context",
		"REQ-revision-prior-checkout",
		"REQ-revision-tracking",
		"REQ-revision-search",
		"REQ-revision-search-pattern",
		"REQ-revision-tree-path",
		"REQ-revision-path-prefix",
		"REQ-revision-index-path",
		"REQ-revision-live",
	)

	_ = testoracle.RequireGit(t)

	for _, tcFmt := range []struct {
		name    string
		format  object.Format
		flagVal string
	}{
		{name: "sha1", format: object.SHA1, flagVal: "sha1"},
		{name: "sha256", format: object.SHA256, flagVal: "sha256"},
	} {
		t.Run(tcFmt.name, func(t *testing.T) {
			t.Parallel()
			runOracleSuiteForFormat(t, tcFmt.format, tcFmt.flagVal)
		})
	}
}

func runOracleSuiteForFormat(t *testing.T, format object.Format, hashFlag string) {
	t.Helper()
	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo-"+hashFlag)
	h.Run(ctx, "", "init", "--object-format="+hashFlag, "-b", "main", repoDir)

	// Commit 1 (root) at T=1700000100
	writeOracleFile(t, repoDir, "root.txt", "root-v1\n")
	writeOracleFile(t, repoDir, "sub/nested.txt", "nested-v1\n")
	writeOracleFile(t, repoDir, "sub/sibling.txt", "sibling-v1\n")
	writeOracleFile(t, repoDir, "4:f", "stage-zero-colon\n")
	h.Run(ctx, repoDir, "add", ".")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000100),
		Args:     []string{"commit", "-m", "initial root commit\n\nbody details [^{] literal"},
	})
	rootHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Annotated tag v1.0 on root
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000150),
		Args:     []string{"tag", "-a", "-m", "release v1.0", "v1.0", rootHex},
	})

	// Side branch at T=1700000200
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Bob", 1700000200),
		Args:     []string{"checkout", "-b", "side"},
	})
	writeOracleFile(t, repoDir, "side.txt", "side-branch\n")
	h.Run(ctx, repoDir, "add", "side.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Bob", 1700000200),
		Args:     []string{"commit", "-m", "!bang side feature"},
	})
	sideHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	// Checkout detached at rootHex, then back to main so @{-1} is detached and @{-2} is side!
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000250),
		Args:     []string{"checkout", rootHex},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000300),
		Args:     []string{"checkout", "main"},
	})

	// Advance main at T=1700000400 and merge side at T=1700000500
	writeOracleFile(t, repoDir, "root.txt", "root-v2\n")
	h.Run(ctx, repoDir, "add", "root.txt")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000400),
		Args:     []string{"commit", "-m", "main progress\n\nbugg: details and bugg--fix and bugg? and {brace} and }--fix and a}--b"},
	})
	mainStepHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")

	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000500),
		Args:     []string{"merge", "--no-ff", "-m", "merge side into main", "side"},
	})
	mergeHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	describeSpec := h.RunTrimmed(ctx, repoDir, "describe", "--tags", "HEAD")

	// Set up remote tracking refs & competing tag/branch name "ambig-ref".
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000520),
		Args:     []string{"update-ref", "-m", "fetch origin main", "refs/remotes/origin/main", mainStepHex},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000530),
		Args:     []string{"update-ref", "-m", "push target", "refs/remotes/publish/main", sideHex},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000540),
		Args:     []string{"update-ref", "-m", "fetch origin side", "refs/remotes/origin/side", rootHex},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000545),
		Args:     []string{"update-ref", "-m", "fetch origin side 2", "refs/remotes/origin/side", sideHex},
	})
	h.Run(ctx, repoDir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	h.Run(ctx, repoDir, "config", "remote.origin.url", "https://example.invalid/origin.git")
	h.Run(ctx, repoDir, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	h.Run(ctx, repoDir, "config", "remote.publish.url", "https://example.invalid/publish.git")
	h.Run(ctx, repoDir, "config", "remote.publish.fetch", "+refs/heads/*:refs/remotes/publish/*")
	h.Run(ctx, repoDir, "config", "push.default", "current")
	h.Run(ctx, repoDir, "config", "branch.main.remote", "origin")
	h.Run(ctx, repoDir, "config", "branch.main.merge", "refs/heads/main")
	h.Run(ctx, repoDir, "config", "branch.main.pushRemote", "publish")
	h.Run(ctx, repoDir, "config", "branch.side.remote", "origin")
	h.Run(ctx, repoDir, "config", "branch.side.merge", "refs/heads/side")

	// Brace-bearing branch name ("rel-{1}") with reflog and upstream tracking.
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000548),
		Args:     []string{"update-ref", "--create-reflog", "-m", "create brace branch", "refs/heads/rel-{1}", mainStepHex},
	})
	h.Run(ctx, repoDir, "config", "branch.rel-{1}.remote", "origin")
	h.Run(ctx, repoDir, "config", "branch.rel-{1}.merge", "refs/heads/side")

	h.Run(ctx, repoDir, "update-ref", "refs/tags/ambig-ref", rootHex)
	h.Run(ctx, repoDir, "update-ref", "refs/heads/ambig-ref", sideHex)

	// Branches with 0-byte reflog vs absent reflog to verify @{0}, <name>@{0}, <name>@{1}, <name>@{date}.
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:     repoDir,
		Configs: map[string]string{"core.logAllRefUpdates": "false"},
		Args:    []string{"update-ref", "--no-create-reflog", "refs/heads/nolog", mainStepHex},
	})
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:     repoDir,
		Configs: map[string]string{"core.logAllRefUpdates": "false"},
		Args:    []string{"update-ref", "--no-create-reflog", "refs/heads/emptylog", sideHex},
	})
	writeOracleFile(t, repoDir, ".git/logs/refs/heads/emptylog", "")

	// Populate FETCH_HEAD in canonical fetch order (for-merge entries before not-for-merge) and MERGE_HEAD.
	writeOracleFile(t, repoDir, ".git/FETCH_HEAD",
		sideHex+"\t\tbranch 'side' of https://example.invalid/repo\n"+
			rootHex+"\tnot-for-merge\tbranch 'root' of https://example.invalid/repo\n")
	writeOracleFile(t, repoDir, ".git/MERGE_HEAD", mainStepHex+"\n")

	// Inject stages 1, 2, 3 on conflicted.txt in the index via update-index --index-info.
	blob1Hex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte("base\n"), "hash-object", "-w", "--stdin")))
	blob2Hex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte("ours\n"), "hash-object", "-w", "--stdin")))
	blob3Hex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte("theirs\n"), "hash-object", "-w", "--stdin")))
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repoDir,
		Identity: oracleStepIdent("Alice", 1700000550),
		Args:     []string{"tag", "-a", "-m", "tagged blob", "v-blob", blob1Hex},
	})
	indexInfo := fmt.Sprintf("100644 %s 1\tconflicted.txt\n100644 %s 2\tconflicted.txt\n100644 %s 3\tconflicted.txt\n",
		blob1Hex, blob2Hex, blob3Hex)
	h.RunStdin(ctx, repoDir, []byte(indexInfo), "update-index", "--index-info")

	snap := loadOracleSnapshot(t, ctx, h, repoDir, format)

	opts := revparse.DefaultResolveOptions()
	opts.History = snap.refs
	opts.Index = snap.idx
	opts.OperationNames = snap.opNames
	opts.RegexCompiler = testERECompiler()
	opts.Tracking = revision.TrackingMap{
		"main": {
			Upstream: reference.MustNewName("refs/remotes/origin/main"),
			Push:     reference.MustNewName("refs/remotes/publish/main"),
		},
		"side": {
			Upstream: reference.MustNewName("refs/remotes/origin/side"),
		},
		"rel-{1}": {
			Upstream: reference.MustNewName("refs/remotes/origin/side"),
		},
	}
	opts.DateParser = revparse.DateParserFunc(func(spec string) (int64, error) {
		switch spec {
		case "2023-11-14T22:17:30Z":
			return 1700000250, nil
		case "2020-01-01T00:00:00Z":
			return 1577836800, nil
		default:
			return 0, errors.New("unsupported date in test callback: " + spec)
		}
	})

	// 1. Single-object expressions verified 1:1 against `git rev-parse --verify <expr>`.
	absentFullHex := strings.Repeat("9", format.HexSize())
	singleExprs := []string{
		mergeHex,
		absentFullHex,
		mergeHex[:7],
		rootHex[:7],
		"HEAD",
		"@",
		"main",
		"refs/heads/main",
		"v1.0",
		"origin",
		"ambig-ref",
		"FETCH_HEAD",
		"MERGE_HEAD",
		describeSpec,
		"@{-1}",
		"@{-2}",
		"@{u}",
		"main@{UPSTREAM}",
		"main@{push}",
		"@{-2}@{u}@{0}",
		"@{-2}@{u}@{1}",
		"@{0}",
		"@{1}",
		"@@{0}",
		"@@{1}",
		"main@{0}",
		"main@{1}",
		"main@{2}", // oldest entry's OldID (n == len(entries))!
		"main@{1700000400}",
		"main@{2023-11-14T22:17:30Z}",
		"main@{2020-01-01T00:00:00Z}", // precedes retained history (truncation fallback)!
		"HEAD^0",
		"HEAD^",
		"HEAD^1",
		"HEAD^2",
		"HEAD~0",
		"HEAD~1",
		"HEAD~2",
		"v1.0^{}",
		"v1.0^{object}",
		"v1.0^{tag}",
		"v1.0^{commit}",
		"v1.0^{tree}",
		"v-blob^{blob}",
		"HEAD^{/initial root}",
		"HEAD^{/[{]}~0",
		"HEAD^{/[{]}~1",
		"HEAD^{/[{]}:root.txt",
		"HEAD^{/bug{1,2}: details}",
		"HEAD^{/bug{1,2}: details}~0",
		"HEAD^{/bug{1,2}..fix}",
		"HEAD^{/}..fix}",
		"HEAD^{/[}]..fix}",
		"HEAD^{/[}]..fix}:root.txt",
		"HEAD^{/!-a}^-1}",
		"HEAD^{/bug{1,2}[^!]}",
		"HEAD^{/!-bug{1,2}^!}",
		"HEAD^{/bug{1,2}}:root.txt",
		"rel-{1}",
		"refs/heads/rel-{1}",
		"rel-{1}@{0}",
		"rel-{1}@{u}",
		"emptylog@{0}",
		"HEAD^{/!-merge}",
		"HEAD^{/}",
		":/initial root",
		":/!!bang side",
		":/!-merge",
		":/[^{]",
		"HEAD:",
		"HEAD:root.txt",
		"HEAD:sub",
		"HEAD:sub/",
		"HEAD:sub/nested.txt",
		":root.txt",
		":0:root.txt",
		":4:f",
		":1:conflicted.txt",
		":2:conflicted.txt",
		":3:conflicted.txt",
	}

	for _, expr := range singleExprs {
		wantHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "--verify", expr)
		gotRes, err := revparse.Resolve(ctx, snap.objs, snap.refs, format, expr, opts)
		if err != nil {
			t.Fatalf("Resolve(%q) failed: %v (oracle resolved %s)", expr, err, wantHex)
		}
		if gotRes.IsRange || gotRes.Object.ID.String() != wantHex {
			t.Fatalf("Resolve(%q) = %s, oracle = %s", expr, gotRes.Object.ID, wantHex)
		}
	}

	// Verify truncation metadata was populated on date preceding reflog.
	truncRes, err := revparse.Resolve(ctx, snap.objs, snap.refs, format, "main@{2020-01-01T00:00:00Z}", opts)
	if err != nil || !truncRes.Object.HistoryTruncation.Truncated || truncRes.Object.HistoryTruncation.EarliestTimestamp != 1700000100 {
		t.Fatalf("expected HistoryTruncation on 2020-01-01, got (%+v, %v)", truncRes.Object.HistoryTruncation, err)
	}

	// Verify ambig-ref reported refs/heads/ambig-ref as an Alternative while choosing refs/tags/ambig-ref.
	ambigRefRes, err := revparse.Resolve(ctx, snap.objs, snap.refs, format, "ambig-ref", opts)
	if err != nil || ambigRefRes.Object.MatchedReference.String() != "refs/tags/ambig-ref" || len(ambigRefRes.Object.Alternatives) != 1 {
		t.Fatalf("ambig-ref result = (%+v, %v)", ambigRefRes.Object, err)
	}

	// 2. Relative `./` and `../` tree & index paths under `-C sub` (`CommandPrefix: "sub/"`),
	//    plus bare `.` and `..` rejection even under `-C sub`.
	subOpts := opts
	subOpts.CommandPrefix = "sub/"
	for _, relExpr := range []string{
		"HEAD:./nested.txt",
		"HEAD:../root.txt",
		"HEAD:./",
		":./nested.txt",
		":../4:f",
	} {
		wantHex := h.RunTrimmed(ctx, filepath.Join(repoDir, "sub"), "rev-parse", "--verify", relExpr)
		gotRes, rErr := revparse.Resolve(ctx, snap.objs, snap.refs, format, relExpr, subOpts)
		if rErr != nil || gotRes.Object.ID.String() != wantHex {
			t.Fatalf("Resolve(%q, prefix=sub/) = (%+v, %v), oracle = %s", relExpr, gotRes.Object, rErr, wantHex)
		}
	}
	for _, badDotSub := range []string{"HEAD:.", "HEAD:..", ":.", ":.."} {
		if _, _, oErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  filepath.Join(repoDir, "sub"),
			Args: []string{"rev-parse", "--verify", badDotSub},
		}); oErr == nil {
			t.Fatalf("expected oracle in sub/ to reject %q, but it succeeded", badDotSub)
		}
		if _, gErr := revparse.Resolve(ctx, snap.objs, snap.refs, format, badDotSub, subOpts); gErr == nil {
			t.Fatalf("expected revparse.Resolve(%q, prefix=sub/) to fail", badDotSub)
		}
	}

	// 3. Invalid & unknown single-object expressions rejected by BOTH oracle and revparse.
	failingSingleExprs := []string{
		"@{u}@{u}",
		"@{-1}@{u}@{u}",
		"@{u}@{-1}",
		"@{push}@{-1}",
		"@{-1}@{-1}",
		"@{1}@{u}",
		"main@{1}@{1}",
		"main@{u}@{push}",
		"@{0}@{0}",
		"@{-0}",
		"HEAD^{/[^{]}",
		"HEAD^{/[{]}@{0}",
		"HEAD^{/a}^-1}",
		"emptylog@{1}",
		"emptylog@{2023-11-14T22:17:30Z}",
		"nolog@{0}",
		"nolog@{1}",
		"nolog@{2023-11-14T22:17:30Z}",
		"HEAD:.",
		"HEAD:..",
		":.",
		":..",
		"HEAD:root.txt^{blob}", // ':' consumes remaining bytes as literal path!
		"HEAD:root.txt/",
		"HEAD:sub//",
		"HEAD:/",
		"HEAD:../../escape",
		":conflicted.txt",
		"HEAD^3",
		"HEAD~9",
	}
	for _, bad := range failingSingleExprs {
		if _, _, oErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  repoDir,
			Args: []string{"rev-parse", "--verify", bad},
		}); oErr == nil {
			t.Fatalf("expected oracle to reject %q, but it succeeded", bad)
		}
		if _, gErr := revparse.Resolve(ctx, snap.objs, snap.refs, format, bad, opts); gErr == nil {
			t.Fatalf("expected revparse.Resolve(%q) to fail, but it succeeded", bad)
		}
	}

	// Bare `..` must be rejected (`rev-parse --revs-only ..` yields empty output in Git).
	if revsOut := h.RunTrimmed(ctx, repoDir, "rev-parse", "--revs-only", ".."); revsOut != "" {
		t.Fatalf("oracle rev-parse --revs-only .. = %q, want empty", revsOut)
	}
	if _, err := revparse.Parse(format, ".."); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("Parse(\"..\") = %v, want ErrInvalidExpression", err)
	}

	// 4. Ranges & parent-set expressions compared 1:1 against `git rev-list`.
	rangeExprs := []string{
		"side..main",
		"..side",
		"side..",
		"main...side",
		"...",
		"HEAD^@",
		"HEAD^!",
		"HEAD^-",
		"HEAD^-2",
		"HEAD^{/[{]}..HEAD",
		"HEAD^{/[{]}...HEAD",
		"HEAD^{/[{]}^!",
		"HEAD^{/[{]}^@",
		"HEAD^{/[{]}^-1",
		"HEAD^{/[}]..fix}^!",
	}
	for _, rExpr := range rangeExprs {
		wantLines := strings.Fields(h.RunTrimmed(ctx, repoDir, "rev-list", rExpr))
		parsedRange, pErr := revparse.Parse(format, rExpr)
		if pErr != nil {
			t.Fatalf("Parse(%q): %v", rExpr, pErr)
		}
		rRes, rErr := revparse.ResolveRange(ctx, snap.objs, snap.refs, parsedRange, opts)
		if rErr != nil {
			t.Fatalf("ResolveRange(%q): %v", rExpr, rErr)
		}
		walkEntries, _, wErr := revision.Collect(ctx, rRes.Walk)
		if wErr != nil {
			t.Fatalf("Collect(%q): %v", rExpr, wErr)
		}
		gotLines := make([]string, len(walkEntries))
		for i, e := range walkEntries {
			gotLines[i] = e.Commit.ID().String()
		}
		if !slices.Equal(gotLines, wantLines) {
			t.Fatalf("range %q walk mismatch:\ngot:  %v\nwant: %v", rExpr, gotLines, wantLines)
		}
	}

	// Leading `^side` exclusion combined with `main` matches `git rev-list main ^side`.
	negParsed, err := revparse.Parse(format, "^side")
	if err != nil {
		t.Fatalf("Parse(^side): %v", err)
	}
	negRange, err := revparse.ResolveRange(ctx, snap.objs, snap.refs, negParsed, opts)
	if err != nil {
		t.Fatalf("ResolveRange(^side): %v", err)
	}
	mainCommit, _, err := revparse.ResolveCommit(ctx, snap.objs, snap.refs, func() revparse.Expression {
		e, _ := revparse.Parse(format, "main")
		return e
	}(), opts)
	if err != nil {
		t.Fatalf("ResolveCommit(main): %v", err)
	}
	negWalk := negRange.Walk
	negWalk.Starts = []object.Commit{mainCommit}
	negEntries, _, err := revision.Collect(ctx, negWalk)
	if err != nil {
		t.Fatalf("Collect(main ^side): %v", err)
	}
	gotNeg := make([]string, len(negEntries))
	for i, e := range negEntries {
		gotNeg[i] = e.Commit.ID().String()
	}
	wantNeg := strings.Fields(h.RunTrimmed(ctx, repoDir, "rev-list", "main", "^side"))
	if !slices.Equal(gotNeg, wantNeg) {
		t.Fatalf("^side walk = %v, oracle = %v", gotNeg, wantNeg)
	}

	// Leading `^HEAD^{/a}..b}` exclusion combined with `main` matches `git rev-list main ^HEAD^{/a}..b}`.
	negBracedParsed, err := revparse.Parse(format, "^HEAD^{/a}..b}")
	if err != nil {
		t.Fatalf("Parse(^HEAD^{/a}..b}): %v", err)
	}
	negBracedRange, err := revparse.ResolveRange(ctx, snap.objs, snap.refs, negBracedParsed, opts)
	if err != nil {
		t.Fatalf("ResolveRange(^HEAD^{/a}..b}): %v", err)
	}
	negBracedWalk := negBracedRange.Walk
	negBracedWalk.Starts = []object.Commit{mainCommit}
	negBracedEntries, _, err := revision.Collect(ctx, negBracedWalk)
	if err != nil {
		t.Fatalf("Collect(main ^HEAD^{/a}..b}): %v", err)
	}
	gotNegBraced := make([]string, len(negBracedEntries))
	for i, e := range negBracedEntries {
		gotNegBraced[i] = e.Commit.ID().String()
	}
	wantNegBraced := strings.Fields(h.RunTrimmed(ctx, repoDir, "rev-list", "main", "^HEAD^{/a}..b}"))
	if !slices.Equal(gotNegBraced, wantNegBraced) {
		t.Fatalf("^HEAD^{/a}..b} walk = %v, oracle = %v", gotNegBraced, wantNegBraced)
	}

	// 5. Disambiguation hints, context overrides, and ambiguous candidate order vs oracle.
	commitPfx := mergeHex[:4]
	var collidingBlobHex string
	for i := 0; ; i++ {
		payload := fmt.Sprintf("oracle-collide-%s-%d\n", hashFlag, i)
		b, bErr := object.NewBlob(ctx, format, object.NewStringContent(payload))
		if bErr != nil {
			t.Fatalf("NewBlob: %v", bErr)
		}
		if strings.HasPrefix(b.ID().String(), commitPfx) && b.ID().String() != mergeHex {
			collidingBlobHex = strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte(payload), "hash-object", "-w", "--stdin")))
			break
		}
	}
	hintSnap := loadOracleSnapshot(t, ctx, h, repoDir, format)

	// Unhinted 4-char prefix fails in both oracle and revparse, with commit ordered before blob.
	if _, _, aErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: []string{"rev-parse", "--verify", commitPfx},
	}); aErr == nil {
		t.Fatalf("expected oracle ambiguity failure on %s", commitPfx)
	}
	_, gAmbErr := revparse.Resolve(ctx, hintSnap.objs, hintSnap.refs, format, commitPfx, opts)
	var ambTyped *revision.AmbiguousIDError
	if !errors.As(gAmbErr, &ambTyped) || len(ambTyped.Candidates) < 2 {
		t.Fatalf("expected AmbiguousIDError on %s, got %v", commitPfx, gAmbErr)
	}
	// Verify tag < commit < tree < blob ordering across candidates.
	for i := 1; i < len(ambTyped.Candidates); i++ {
		prev, cur := ambTyped.Candidates[i-1], ambTyped.Candidates[i]
		if prev.Kind == object.KindBlob && cur.Kind == object.KindCommit {
			t.Fatalf("candidates out of kind order: %+v", ambTyped.Candidates)
		}
	}

	// core.disambiguate=blob selects the colliding blob, while <pfx>^0 and <pfx>:root.txt
	// override core.disambiguate=blob with committish / treeish context!
	blobHintOpts := opts
	blobHintOpts.Disambiguate = revision.HintBlob
	wantBlobOut := strings.TrimSpace(string(h.RunWith(ctx, testoracle.RunRequest{
		Dir:     repoDir,
		Configs: map[string]string{"core.disambiguate": "blob"},
		Args:    []string{"rev-parse", "--verify", commitPfx},
	})))
	gotBlobRes, err := revparse.Resolve(ctx, hintSnap.objs, hintSnap.refs, format, commitPfx, blobHintOpts)
	if err != nil || gotBlobRes.Object.ID.String() != wantBlobOut || wantBlobOut != collidingBlobHex {
		t.Fatalf("HintBlob(%s) = (%+v, %v), oracle = %s (blob=%s)", commitPfx, gotBlobRes.Object, err, wantBlobOut, collidingBlobHex)
	}
	for _, overrideExpr := range []string{
		commitPfx + "^0",
		commitPfx + "~1",
		commitPfx + ":root.txt",
		commitPfx + "^{blob}", // clears outer context and falls back to HintBlob!
	} {
		wantOv := strings.TrimSpace(string(h.RunWith(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Configs: map[string]string{"core.disambiguate": "blob"},
			Args:    []string{"rev-parse", "--verify", overrideExpr},
		})))
		gotOv, ovErr := revparse.Resolve(ctx, hintSnap.objs, hintSnap.refs, format, overrideExpr, blobHintOpts)
		if ovErr != nil || gotOv.Object.ID.String() != wantOv {
			t.Fatalf("context override %q = (%+v, %v), oracle = %s", overrideExpr, gotOv.Object, ovErr, wantOv)
		}
	}

	// 6. Nameless @{0} on a branch with no reflog file (and 0-byte reflog file) vs @{1} / @@{0}.
	h.Run(ctx, repoDir, "symbolic-ref", "HEAD", "refs/heads/nolog")
	if err := os.Remove(filepath.Join(repoDir, ".git", "logs", "HEAD")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	noLogHeadSnap := loadOracleSnapshot(t, ctx, h, repoDir, format)
	noLogHeadOpts := opts
	noLogHeadOpts.History = noLogHeadSnap.refs
	wantNoLogAt0 := h.RunTrimmed(ctx, repoDir, "rev-parse", "--verify", "@{0}")
	gotNoLogAt0, err := revparse.Resolve(ctx, noLogHeadSnap.objs, noLogHeadSnap.refs, format, "@{0}", noLogHeadOpts)
	if err != nil || gotNoLogAt0.Object.ID.String() != wantNoLogAt0 {
		t.Fatalf("nameless @{0} on nolog branch = (%+v, %v), oracle = %s", gotNoLogAt0.Object, err, wantNoLogAt0)
	}
	for _, failExpr := range []string{"@{1}", "@{2023-11-14T22:17:30Z}", "@@{0}"} {
		if _, _, oErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  repoDir,
			Args: []string{"rev-parse", "--verify", failExpr},
		}); oErr == nil {
			t.Fatalf("expected oracle to reject %q on nolog HEAD", failExpr)
		}
		if _, gErr := revparse.Resolve(ctx, noLogHeadSnap.objs, noLogHeadSnap.refs, format, failExpr, noLogHeadOpts); !errors.Is(gErr, revision.ErrUnknownRevision) {
			t.Fatalf("Resolve(%q) on nolog HEAD = %v, want ErrUnknownRevision", failExpr, gErr)
		}
	}
	h.Run(ctx, repoDir, "symbolic-ref", "HEAD", "refs/heads/main")

	// 7. Shallow clone parent-hiding conformance (`HEAD^1` fails even when parent object is present!).
	writeOracleFile(t, repoDir, ".git/shallow", mergeHex+"\n")
	shallowSnap := loadOracleSnapshot(t, ctx, h, repoDir, format)
	if _, _, sErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: []string{"rev-parse", "--verify", "HEAD^1"},
	}); sErr == nil {
		t.Fatal("expected oracle shallow HEAD^1 to fail")
	}
	if _, sErr := revparse.Resolve(ctx, shallowSnap.objs, shallowSnap.refs, format, "HEAD^1", opts); !errors.Is(sErr, revision.ErrUnknownRevision) {
		t.Fatalf("revparse shallow HEAD^1 = %v, want ErrUnknownRevision", sErr)
	}
}
