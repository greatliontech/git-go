package wtfs_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	wtfs "github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/worktree"
)

var (
	benchWTFSEntrySink   worktree.WorkspaceEntry
	benchWTFSEntriesSink []worktree.WorkspaceEntry
	benchWTFSBytesSink   []byte
)

func buildBenchWorkspace500Files(b *testing.B) (*wtfs.Workspace, []string, []byte) {
	b.Helper()
	ctx := context.Background()
	opts := wtfs.DefaultOptions()
	opts.ExcludeTopLevelEntry = ".git"
	ws, err := wtfs.Open(ctx, b.TempDir(), opts)
	if err != nil {
		b.Fatalf("wtfs.Open: %v", err)
	}

	payload := []byte(strings.Repeat("workspace line payload 01234567\n", 16))
	paths := make([]string, 500)
	for i := range paths {
		p := fmt.Sprintf("dir_%02d/file_%02d.txt", i/25, i%25)
		paths[i] = p
		if err := ws.WriteFile(ctx, p, bytes.NewReader(payload), worktree.WriteOptions{CreateParents: true, CreateOnly: true}); err != nil {
			_ = ws.Close()
			b.Fatalf("WriteFile(%s): %v", p, err)
		}
	}
	return ws, paths, payload
}

func BenchmarkWorkspaceLstat500Files(b *testing.B) {
	ctx := context.Background()
	ws, paths, _ := buildBenchWorkspace500Files(b)
	defer func() {
		if err := ws.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, p := range paths {
			ent, err := ws.Lstat(ctx, p)
			if err != nil {
				b.Fatalf("Lstat(%s): %v", p, err)
			}
			benchWTFSEntrySink = ent
		}
	}
}

func BenchmarkWorkspaceReadDir20Dirs(b *testing.B) {
	ctx := context.Background()
	ws, _, _ := buildBenchWorkspace500Files(b)
	defer func() {
		if err := ws.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	dirs := make([]string, 20)
	for i := range dirs {
		dirs[i] = fmt.Sprintf("dir_%02d", i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, d := range dirs {
			entries, err := ws.ReadDir(ctx, d)
			if err != nil {
				b.Fatalf("ReadDir(%s): %v", d, err)
			}
			benchWTFSEntriesSink = entries
		}
	}
}

func BenchmarkWorkspaceOpenRead512B(b *testing.B) {
	ctx := context.Background()
	ws, paths, payload := buildBenchWorkspace500Files(b)
	defer func() {
		if err := ws.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		rc, err := ws.Open(ctx, paths[i%len(paths)])
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		raw, rErr := io.ReadAll(rc)
		cErr := rc.Close()
		if rErr != nil || cErr != nil {
			b.Fatalf("ReadAll=%v Close=%v", rErr, cErr)
		}
		benchWTFSBytesSink = raw
	}
}

func BenchmarkWorkspaceWriteFile512B(b *testing.B) {
	ctx := context.Background()
	ws, paths, payload := buildBenchWorkspace500Files(b)
	defer func() {
		if err := ws.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		p := paths[i%len(paths)]
		if err := ws.WriteFile(ctx, p, bytes.NewReader(payload), worktree.WriteOptions{}); err != nil {
			b.Fatalf("WriteFile(%s): %v", p, err)
		}
	}
}
