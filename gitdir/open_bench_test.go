package gitdir_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
)

var benchGitdirLayoutSink gitdir.Layout

func BenchmarkDiscoverAndOpenClose(b *testing.B) {
	ctx := context.Background()
	root := b.TempDir()
	repo, err := gitdir.Init(ctx, root, gitdir.DefaultInitOptions())
	if err != nil {
		b.Fatalf("gitdir.Init: %v", err)
	}
	if err := gitdir.Close(repo); err != nil {
		b.Fatalf("gitdir.Close: %v", err)
	}

	nested := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		b.Fatalf("MkdirAll(nested): %v", err)
	}

	discOpts := gitdir.DefaultDiscoverOptions()
	openOpts := gitdir.DefaultOpenOptions()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		layout, err := gitdir.Discover(ctx, nested, discOpts)
		if err != nil {
			b.Fatalf("Discover: %v", err)
		}
		opened, err := layout.Open(ctx, openOpts)
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		if err := gitdir.Close(opened); err != nil {
			b.Fatalf("Close: %v", err)
		}
		benchGitdirLayoutSink = layout
	}
}
