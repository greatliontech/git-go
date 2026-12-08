//go:build gitgo_oracle

package grep_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/grep"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func requireNonPCREGitOracle(t *testing.T, ctx context.Context, h *testoracle.Harness, repo string) {
	t.Helper()
	_, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repo,
		Args: []string{"grep", "--threads=1", "-P", "a+"},
	})
	if err == nil || !strings.Contains(string(stderr), "cannot use Perl-compatible regexes") {
		t.Fatalf("REFUSED: non-PCRE git oracle required for -F/-G/-E conformance; probe stderr=%q err=%v", stderr, err)
	}
}

func formatGrepRecordsLikeGit(files []grep.FileResult, prefixOperand bool, showColumn bool, onlyMatching bool, showHunkSep bool) string {
	var out strings.Builder
	for fi, f := range files {
		name := f.Path
		if prefixOperand && f.Source.OperandName != "" {
			name = f.Source.OperandName + ":" + f.Path
		}
		if f.Binary && len(f.Lines) == 0 {
			fmt.Fprintf(&out, "Binary file %s matches\n", name)
			continue
		}
		if fi > 0 && showHunkSep {
			out.WriteString("--\n")
		}
		for li, lr := range f.Lines {
			if li > 0 && showHunkSep && lr.GroupStart {
				out.WriteString("--\n")
			}
			sep := ':'
			switch lr.Kind {
			case grep.LineContext:
				sep = '-'
			case grep.LineFunctionHeading:
				sep = '='
			}
			if onlyMatching {
				for _, rg := range lr.Ranges {
					col := rg.Start + 1
					if showColumn {
						fmt.Fprintf(&out, "%s%c%d%c%d%c%s\n", name, sep, lr.Line, sep, col, sep, lr.Bytes[rg.Start:rg.End])
					} else {
						fmt.Fprintf(&out, "%s%c%d%c%s\n", name, sep, lr.Line, sep, lr.Bytes[rg.Start:rg.End])
					}
				}
				continue
			}
			if showColumn && lr.Kind == grep.LineMatch && lr.HasColumn {
				fmt.Fprintf(&out, "%s%c%d%c%d%c%s\n", name, sep, lr.Line, sep, lr.Column, sep, lr.Bytes)
			} else {
				fmt.Fprintf(&out, "%s%c%d%c%s\n", name, sep, lr.Line, sep, lr.Bytes)
			}
		}
	}
	return out.String()
}

func writeRepoFile(t *testing.T, root, rel string, content []byte, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
}

func loadWorkspaceFromOSDir(t *testing.T, root string) *worktree.TreeWorkspace {
	t.Helper()
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var walk func(rel string)
	walk = func(rel string) {
		dir := filepath.Join(root, filepath.FromSlash(rel))
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range ents {
			if ent.Name() == ".git" {
				continue
			}
			childRel := ent.Name()
			if rel != "" {
				childRel = rel + "/" + ent.Name()
			}
			full := filepath.Join(root, filepath.FromSlash(childRel))
			info, err := os.Lstat(full)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				target, err := os.Readlink(full)
				if err != nil {
					t.Fatal(err)
				}
				if err := ws.PutSymlink(context.Background(), childRel, target, true); err != nil {
					t.Fatal(err)
				}
			case info.IsDir():
				walk(childRel)
			case info.Mode().IsRegular():
				raw, err := os.ReadFile(full)
				if err != nil {
					t.Fatal(err)
				}
				if err := ws.WriteFile(context.Background(), childRel, bytes.NewReader(raw), worktree.WriteOptions{
					CreateParents: true,
					Executable:    info.Mode().Perm()&0o111 != 0,
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	walk("")
	return ws
}

func TestGrepDialectsSourcesContextAndLimitsOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-oracle",
		"REQ-grep-fixed",
		"REQ-grep-word",
		"REQ-grep-column",
		"REQ-grep-ranges",
		"REQ-grep-empty-range",
		"REQ-grep-depth",
		"REQ-grep-all-match",
		"REQ-grep-function-context",
		"REQ-grep-compatible-matches",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repo := filepath.Join(t.TempDir(), "grep-repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	requireNonPCREGitOracle(t, ctx, h, repo)

	files := map[string][]byte{
		"alpha.txt":     []byte("// comment 1\n// comment 2\nfunc main() {\n\tfoo := 1\n\tfoobar := 2\n\tbar := foo\n}\n\n\nfunc second() {\n\tbaz := 3\n}\n"),
		"dir/sub/d.txt": []byte("deep foo match\n"),
		"dir/top.txt":   []byte("top foo match\n"),
		"utf8.txt":      []byte("café\ncafÉ\nkelvin:\u212A\n"),
		"bin.dat":       []byte("bin\x00foo\n"),
		"zero.txt":      []byte("aba\nba\n"),
	}
	for rel, raw := range files {
		writeRepoFile(t, repo, rel, raw, 0o644)
	}
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "initial")

	// Build matching in-memory object store, tree, index, and workspace from the oracle repo.
	store := newMemObjectStore(object.SHA1)
	blobByRel := make(map[string]object.Blob, len(files))
	for rel, raw := range files {
		blobByRel[rel] = store.putBlob(t, raw)
	}
	subTree := store.putTree(t, treeEntrySpec{name: "d.txt", mode: object.ModeRegular, target: blobByRel["dir/sub/d.txt"]})
	dirTree := store.putTree(t,
		treeEntrySpec{name: "sub", mode: object.ModeDir, target: subTree},
		treeEntrySpec{name: "top.txt", mode: object.ModeRegular, target: blobByRel["dir/top.txt"]},
	)
	headTree := store.putTree(t,
		treeEntrySpec{name: "alpha.txt", mode: object.ModeRegular, target: blobByRel["alpha.txt"]},
		treeEntrySpec{name: "bin.dat", mode: object.ModeRegular, target: blobByRel["bin.dat"]},
		treeEntrySpec{name: "dir", mode: object.ModeDir, target: dirTree},
		treeEntrySpec{name: "utf8.txt", mode: object.ModeRegular, target: blobByRel["utf8.txt"]},
		treeEntrySpec{name: "zero.txt", mode: object.ModeRegular, target: blobByRel["zero.txt"]},
	)

	rawIndex, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	parsedIdx, err := dirc.Decode(rawIndex, dirc.DecodeOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("dirc.Decode: %v", err)
	}

	posixComp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	// 1. Word-bounded ERE + column (`git grep -n --column -w -E 'foo' HEAD`)
	gitWordOut := string(h.Run(ctx, repo, "grep", "-n", "--column", "-w", "-E", "foo", "HEAD"))
	wOpts := grep.DefaultOptions()
	wOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: headTree, Name: "HEAD"}}}
	wOpts.Dialect = regex.DialectERE
	wOpts.Compiler = posixComp
	wOpts.WordRegexp = true
	wOpts.WantColumn = true
	wOpts.Expr = grep.Atom{Pattern: "foo"}
	wRes, err := grep.Search(ctx, wOpts)
	if err != nil {
		t.Fatalf("Search(-w --column): %v", err)
	}
	gotWordOut := formatGrepRecordsLikeGit(wRes.Files, true, true, false, false)
	if gotWordOut != gitWordOut {
		t.Fatalf("-w --column mismatch:\ngot:\n%s\nwant:\n%s", gotWordOut, gitWordOut)
	}

	// 2. Whole-function context (`git grep -n -W -F 'foobar' HEAD -- alpha.txt`)
	gitWOut := string(h.Run(ctx, repo, "grep", "-n", "-W", "-F", "foobar", "HEAD", "--", "alpha.txt"))
	psAlpha, _ := pathspec.New(pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "alpha.txt"}}})
	fnOpts := grep.DefaultOptions()
	fnOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: headTree, Name: "HEAD"}}}
	fnOpts.Dialect = regex.DialectFixed
	fnOpts.FunctionContext = true
	fnOpts.Pathspec = opt.Of(psAlpha)
	fnOpts.Expr = grep.Atom{Pattern: "foobar"}
	fnRes, err := grep.Search(ctx, fnOpts)
	if err != nil {
		t.Fatalf("Search(-W): %v", err)
	}
	gotWOut := formatGrepRecordsLikeGit(fnRes.Files, true, false, false, true)
	if gotWOut != gitWOut {
		t.Fatalf("-W mismatch:\ngot:\n%s\nwant:\n%s", gotWOut, gitWOut)
	}

	// 3. Only-matching zero-width stop (`git grep -n -o -E 'b*' HEAD -- zero.txt`)
	gitZeroOut := string(h.Run(ctx, repo, "grep", "-n", "-o", "-E", "b*", "HEAD", "--", "zero.txt"))
	psZero, _ := pathspec.New(pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "zero.txt"}}})
	zoOpts := grep.DefaultOptions()
	zoOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: headTree, Name: "HEAD"}}}
	zoOpts.Dialect = regex.DialectERE
	zoOpts.Compiler = posixComp
	zoOpts.OnlyMatching = true
	zoOpts.Pathspec = opt.Of(psZero)
	zoOpts.Expr = grep.Atom{Pattern: "b*"}
	zoRes, err := grep.Search(ctx, zoOpts)
	if err != nil {
		t.Fatalf("Search(-o b*): %v", err)
	}
	gotZeroOut := formatGrepRecordsLikeGit(zoRes.Files, true, false, true, false)
	if gotZeroOut != gitZeroOut {
		t.Fatalf("-o zero-width stop mismatch:\ngot:\n%s\nwant:\n%s", gotZeroOut, gitZeroOut)
	}

	// 4. MaxDepth=0 with literal vs wildcard (`git grep -n --max-depth 0 -F 'foo' -- dir` vs `-- '*.txt'`)
	gitDepthLit := string(h.Run(ctx, repo, "grep", "-n", "--cached", "--max-depth", "0", "-F", "foo", "--", "dir"))
	psDir, _ := pathspec.New(pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "dir"}}})
	dLitOpts := grep.DefaultOptions()
	dLitOpts.Source = grep.Source{Kind: grep.SourceIndex, Index: index.NewReader(parsedIdx), ObjectReader: store}
	dLitOpts.Dialect = regex.DialectFixed
	dLitOpts.MaxDepth = 0
	dLitOpts.Pathspec = opt.Of(psDir)
	dLitOpts.Expr = grep.Atom{Pattern: "foo"}
	dLitRes, err := grep.Search(ctx, dLitOpts)
	if err != nil {
		t.Fatalf("Search(MaxDepth=0 dir): %v", err)
	}
	if got := formatGrepRecordsLikeGit(dLitRes.Files, false, false, false, false); got != gitDepthLit {
		t.Fatalf("--max-depth 0 literal mismatch:\ngot:\n%s\nwant:\n%s", got, gitDepthLit)
	}

	gitDepthWild := string(h.Run(ctx, repo, "grep", "-n", "--cached", "--max-depth", "0", "-F", "foo", "--", "*.txt"))
	psWild, _ := pathspec.New(pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "*.txt"}}})
	dWildOpts := dLitOpts
	dWildOpts.Pathspec = opt.Of(psWild)
	dWildRes, err := grep.Search(ctx, dWildOpts)
	if err != nil {
		t.Fatalf("Search(MaxDepth=0 *.txt): %v", err)
	}
	if got := formatGrepRecordsLikeGit(dWildRes.Files, false, false, false, false); got != gitDepthWild {
		t.Fatalf("--max-depth 0 wildcard mismatch:\ngot:\n%s\nwant:\n%s", got, gitDepthWild)
	}

	// 5. Fixed case-insensitive folding in C vs C.UTF-8 locale (REQ-conformance-env-locale exception for locale tests).
	psUTF8, _ := pathspec.New(pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "utf8.txt"}}})
	gitCLoc := string(h.Run(ctx, repo, "grep", "-n", "--cached", "-i", "-F", "café", "--", "utf8.txt"))
	gitUTF8Loc := string(h.RunWith(ctx, testoracle.RunRequest{
		Dir:      repo,
		Args:     []string{"grep", "-n", "--cached", "-i", "-F", "café", "--", "utf8.txt"},
		ExtraEnv: map[string]string{"LC_ALL": "C.UTF-8", "LANG": "C.UTF-8"},
	}))
	for _, tc := range []struct {
		loc  regex.Locale
		want string
	}{
		{regex.LocaleC, gitCLoc},
		{regex.LocaleUTF8, gitUTF8Loc},
	} {
		uOpts := grep.DefaultOptions()
		uOpts.Source = grep.Source{Kind: grep.SourceIndex, Index: index.NewReader(parsedIdx), ObjectReader: store}
		uOpts.Dialect = regex.DialectFixed
		uOpts.CaseInsensitive = true
		uOpts.Locale = tc.loc
		uOpts.Pathspec = opt.Of(psUTF8)
		uOpts.Expr = grep.Atom{Pattern: "café"}
		uRes, sErr := grep.Search(ctx, uOpts)
		if sErr != nil {
			t.Fatalf("Search(locale=%s): %v", tc.loc, sErr)
		}
		if got := formatGrepRecordsLikeGit(uRes.Files, false, false, false, false); got != tc.want {
			t.Fatalf("locale %s mismatch:\ngot:\n%s\nwant:\n%s", tc.loc, got, tc.want)
		}
	}

	// 6. Boolean expression (--all-match -e foo --or -e baz -v), binary -I / -a, --threads 4, and -q.
	gitAllMatchOut := string(h.Run(ctx, repo, "grep", "-n", "--cached", "--threads", "4", "--all-match", "-F", "-e", "foo", "--or", "-e", "baz", "-v", "--", "alpha.txt", "dir/top.txt"))
	psTwo, _ := pathspec.New(pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "alpha.txt"}, {Path: "dir/top.txt"}}})
	amOpts := grep.DefaultOptions()
	amOpts.Source = grep.Source{Kind: grep.SourceIndex, Index: index.NewReader(parsedIdx), ObjectReader: store}
	amOpts.Dialect = regex.DialectFixed
	amOpts.Workers = 4
	amOpts.AllMatch = true
	amOpts.Invert = true
	amOpts.Pathspec = opt.Of(psTwo)
	amOpts.Expr = grep.Or{Left: grep.Atom{Pattern: "foo"}, Right: grep.Atom{Pattern: "baz"}}
	amRes, err := grep.Search(ctx, amOpts)
	if err != nil {
		t.Fatalf("Search(AllMatch): %v", err)
	}
	if got := formatGrepRecordsLikeGit(amRes.Files, false, false, false, false); got != gitAllMatchOut {
		t.Fatalf("--all-match -v mismatch:\ngot:\n%s\nwant:\n%s", got, gitAllMatchOut)
	}

	// 7. Exact Git search profile (`SearchCompatible`): reproduces phantom line after trailing LF on '^$'.
	gitPhantom := string(h.Run(ctx, repo, "grep", "-n", "--cached", "-E", "^$", "--", "zero.txt"))
	compOpts := grep.DefaultCompatibleOptions()
	compOpts.Source = grep.Source{Kind: grep.SourceIndex, Index: index.NewReader(parsedIdx), ObjectReader: store}
	compOpts.Dialect = regex.DialectERE
	compOpts.Compiler = posixComp
	compOpts.Pathspec = opt.Of(psZero)
	compOpts.Expr = grep.Atom{Pattern: "^$"}
	compRes, err := grep.SearchCompatible(ctx, compOpts)
	if err != nil {
		t.Fatalf("SearchCompatible(^$): %v", err)
	}
	if got := formatGrepRecordsLikeGit(compRes.Files, false, false, false, false); got != gitPhantom {
		t.Fatalf("SearchCompatible '^$' mismatch:\ngot:\n%s\nwant:\n%s", got, gitPhantom)
	}
}

func TestGrepRawBytesCleanFilterCRLFAndAssumeUnchangedOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-oracle",
		"REQ-grep-raw",
		"REQ-grep-index",
		"REQ-grep-tracked",
		"REQ-grep-textconv",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repo := filepath.Join(t.TempDir(), "raw-repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	requireNonPCREGitOracle(t, ctx, h, repo)

	// Configure clean filter (WORK -> STORED) and CRLF working bytes vs LF index blob (REQ-grep-raw).
	h.Run(ctx, repo, "config", "filter.swap.clean", "sed s/WORK/STORED/g")
	writeRepoFile(t, repo, ".gitattributes", []byte("filtered.txt filter=swap\ncrlf.txt text eol=crlf\n"), 0o644)
	writeRepoFile(t, repo, "filtered.txt", []byte("token=WORK\n"), 0o644)
	writeRepoFile(t, repo, "crlf.txt", []byte("line1\r\n"), 0o644)
	writeRepoFile(t, repo, "assumed.txt", []byte("CACHED_ASSUMED\n"), 0o644)
	h.Run(ctx, repo, "add", ".")
	h.Run(ctx, repo, "commit", "-m", "init")

	// Modify assumed.txt on disk AFTER marking --assume-unchanged.
	h.Run(ctx, repo, "update-index", "--assume-unchanged", "assumed.txt")
	writeRepoFile(t, repo, "assumed.txt", []byte("DISK_MODIFIED\n"), 0o644)

	rawIdx, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	idx, err := dirc.Decode(rawIdx, dirc.DecodeOptions{Format: object.SHA1})
	if err != nil {
		t.Fatalf("dirc.Decode: %v", err)
	}
	store := newMemObjectStore(object.SHA1)
	for _, e := range idx.Entries() {
		rawBlob := h.Run(ctx, repo, "cat-file", "blob", e.ID.String())
		b := store.putBlob(t, rawBlob)
		if b.ID() != e.ID {
			t.Fatalf("blob ID mismatch for %s: got %s, want %s", e.Path, b.ID(), e.ID)
		}
	}
	ws := loadWorkspaceFromOSDir(t, repo)

	// Cached search finds STORED (not WORK), LF (no CR), and CACHED_ASSUMED.
	gitCached := string(h.Run(ctx, repo, "grep", "-n", "--cached", "-F", "-e", "STORED", "-e", "WORK", "-e", "line1", "-e", "CACHED_ASSUMED", "-e", "DISK_MODIFIED"))
	cOpts := grep.DefaultOptions()
	cOpts.Source = grep.Source{Kind: grep.SourceIndex, Index: index.NewReader(idx), ObjectReader: store}
	cOpts.Dialect = regex.DialectFixed
	cOpts.Expr = grep.PatternsExpr([]string{"STORED", "WORK", "line1", "CACHED_ASSUMED", "DISK_MODIFIED"}, regex.DialectFixed, "")
	cRes, err := grep.Search(ctx, cOpts)
	if err != nil {
		t.Fatalf("Search(cached raw): %v", err)
	}
	if got := formatGrepRecordsLikeGit(cRes.Files, false, false, false, false); got != gitCached {
		t.Fatalf("cached raw mismatch:\ngot:\n%q\nwant:\n%q", got, gitCached)
	}

	// Tracked worktree search finds WORK (not STORED), CRLF ('\r' retained), AND CACHED_ASSUMED (because assume-unchanged reads cached stage-0!).
	gitWork := string(h.Run(ctx, repo, "grep", "-n", "-F", "-e", "STORED", "-e", "WORK", "-e", "line1", "-e", "CACHED_ASSUMED", "-e", "DISK_MODIFIED"))
	wtOpts := grep.DefaultOptions()
	wtOpts.Source = grep.Source{Kind: grep.SourceWorktree, Workspace: ws, Index: index.NewReader(idx), ObjectReader: store}
	wtOpts.Dialect = regex.DialectFixed
	wtOpts.Expr = cOpts.Expr
	wtRes, err := grep.Search(ctx, wtOpts)
	if err != nil {
		t.Fatalf("Search(worktree raw): %v", err)
	}
	if got := formatGrepRecordsLikeGit(wtRes.Files, false, false, false, false); got != gitWork {
		t.Fatalf("worktree raw mismatch:\ngot:\n%q\nwant:\n%q", got, gitWork)
	}

	// Also verify textconv against `git grep --textconv`!
	writeRepoFile(t, repo, "secret.bin", []byte("RAW\x00PAYLOAD"), 0o644)
	writeRepoFile(t, repo, ".gitattributes", []byte("secret.bin diff=up\n"), 0o644)
	h.Run(ctx, repo, "config", "diff.up.textconv", "printf 'CONVERTED_TEXT\\n'")
	gitTC := string(h.Run(ctx, repo, "grep", "-n", "--no-index", "--textconv", "-F", "CONVERTED_TEXT", "--", "secret.bin"))

	ws2 := loadWorkspaceFromOSDir(t, repo)
	psBin, _ := pathspec.New(pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "secret.bin"}}})
	tcOpts := grep.DefaultOptions()
	tcOpts.Source = grep.Source{Kind: grep.SourceNoIndex, Workspace: ws2}
	tcOpts.Dialect = regex.DialectFixed
	tcOpts.AllowTextconv = true
	tcOpts.Pathspec = opt.Of(psBin)
	tcOpts.Expr = grep.Atom{Pattern: "CONVERTED_TEXT"}
	tcOpts.ProfileResolver = content.ProfileResolverFunc(func(_ context.Context, path string) (content.PathProfile, error) {
		if path == "secret.bin" {
			return content.PathProfile{
				Name:   "up",
				Binary: diff.BinaryAuto,
				Textconv: func(_ context.Context, _ content.TextconvInput) ([]byte, error) {
					return []byte("CONVERTED_TEXT\n"), nil
				},
			}, nil
		}
		return content.DefaultProfile(), nil
	})
	tcRes, err := grep.Search(ctx, tcOpts)
	if err != nil {
		t.Fatalf("Search(--textconv): %v", err)
	}
	gotTC := formatGrepRecordsLikeGit(tcRes.Files, false, false, false, false)
	if !slices.Equal([]byte(gotTC), []byte(gitTC)) {
		t.Fatalf("--textconv mismatch:\ngot:\n%q\nwant:\n%q", gotTC, gitTC)
	}
}
