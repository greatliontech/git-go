package grep_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/grep"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
)

var benchGrepResultSink grep.Result

func buildBenchGrep1000FileTree(b *testing.B) (*memObjectStore, object.Tree) {
	b.Helper()
	store := newMemObjectStore(object.SHA1)

	const (
		numDirs  = 20
		filesPer = 50
	)
	subSpecs := make([]treeEntrySpec, numDirs)
	for d := range numDirs {
		fileSpecs := make([]treeEntrySpec, filesPer)
		for f := range filesPer {
			var sb strings.Builder
			fmt.Fprintf(&sb, "package pkg%02d\n\n", d)
			for line := range 16 {
				if (d*filesPer+f)%25 == 0 && line == 8 {
					fmt.Fprintf(&sb, "const SentinelMatchToken = %q\n", fmt.Sprintf("MATCH_%02d_%02d", d, f))
				} else {
					fmt.Fprintf(&sb, "func helperLine%02d() int { return %d }\n", line, d*1000+f*10+line)
				}
			}
			blob := store.putBlob(b, []byte(sb.String()))
			fileSpecs[f] = treeEntrySpec{
				name:   fmt.Sprintf("file_%02d.go", f),
				mode:   object.ModeRegular,
				target: blob,
			}
		}
		subTree := store.putTree(b, fileSpecs...)
		subSpecs[d] = treeEntrySpec{
			name:   fmt.Sprintf("pkg%02d", d),
			mode:   object.ModeDir,
			target: subTree,
		}
	}
	root := store.putTree(b, subSpecs...)
	return store, root
}

func BenchmarkSearch1000FilesFixedBytes(b *testing.B) {
	ctx := context.Background()
	store, root := buildBenchGrep1000FileTree(b)

	opts := grep.DefaultOptions()
	opts.Source = grep.Source{
		Kind:         grep.SourceTree,
		Trees:        []grep.TreeOperand{{Tree: root, Name: "HEAD"}},
		ObjectReader: store,
	}
	opts.Dialect = regex.DialectFixed
	opts.Compiler = regex.NewFixedCompiler()
	opts.Expr = grep.Atom{Pattern: "SentinelMatchToken", Dialect: regex.DialectFixed}
	opts.Workers = 1

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := grep.Search(ctx, opts)
		if err != nil {
			b.Fatalf("Search(fixed): %v", err)
		}
		if len(res.Files) != 40 {
			b.Fatalf("Files=%d, want 40", len(res.Files))
		}
		benchGrepResultSink = res
	}
}

func BenchmarkSearch1000FilesRegex(b *testing.B) {
	ctx := context.Background()
	store, root := buildBenchGrep1000FileTree(b)

	opts := grep.DefaultOptions()
	opts.Source = grep.Source{
		Kind:         grep.SourceTree,
		Trees:        []grep.TreeOperand{{Tree: root, Name: "HEAD"}},
		ObjectReader: store,
	}
	opts.Dialect = regex.DialectGo
	opts.Compiler = stdlib.NewCompiler(stdlib.DefaultOptions())
	opts.Expr = grep.Atom{Pattern: `SentinelMatchToken = "MATCH_[0-9]+_[0-9]+"`, Dialect: regex.DialectGo}
	opts.Workers = 1

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := grep.Search(ctx, opts)
		if err != nil {
			b.Fatalf("Search(regex): %v", err)
		}
		if len(res.Files) != 40 {
			b.Fatalf("Files=%d, want 40", len(res.Files))
		}
		benchGrepResultSink = res
	}
}
