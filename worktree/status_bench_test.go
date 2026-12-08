package worktree_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/worktree"
)

var benchStatusReportSink worktree.StatusReport

func BenchmarkStatus500FilesTrackedAndUntracked(b *testing.B) {
	ctx := context.Background()
	wt, _, _, _, _ := buildBenchWorktreeFixture(b, 500)
	ws := wt.Workspace()
	for i := range 10 {
		p := fmt.Sprintf("pkg_%02d/sub_%02d/file_%04d.go", (i*17)/25, ((i*17)/5)%5, i*17)
		if err := ws.WriteFile(ctx, p, strings.NewReader("package p\n// modified\n"), worktree.WriteOptions{}); err != nil {
			b.Fatal(err)
		}
		u := fmt.Sprintf("pkg_%02d/untracked_%02d.tmp", i, i)
		if err := ws.WriteFile(ctx, u, strings.NewReader("scratch\n"), worktree.WriteOptions{CreateParents: true}); err != nil {
			b.Fatal(err)
		}
	}

	opts := worktree.DefaultStatusOptions()
	opts.UseStatCache = false

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rep, err := wt.Status(ctx, opts)
		if err != nil {
			b.Fatalf("Status: %v", err)
		}
		if len(rep.Untracked) != 10 {
			b.Fatalf("Status: untracked=%d, want 10", len(rep.Untracked))
		}
		benchStatusReportSink = rep
	}
}

func BenchmarkStatus500FilesStatCacheHit(b *testing.B) {
	ctx := context.Background()
	wt, _, _, _, _ := buildBenchWorktreeFixture(b, 500)
	ws := wt.Workspace()
	fixedMTime := time.Unix(1_700_000_000, 0).UTC()
	for i := range 500 {
		p := fmt.Sprintf("pkg_%02d/sub_%02d/file_%04d.go", i/25, (i/5)%5, i)
		body := fmt.Appendf(nil, "package p\nconst v1_%d = %d\n", i, i)
		if err := ws.WriteFile(ctx, p, bytes.NewReader(body), worktree.WriteOptions{ModTime: fixedMTime}); err != nil {
			b.Fatalf("WriteFile(%s): %v", p, err)
		}
	}
	if _, err := wt.RefreshIndex(ctx, worktree.DefaultRefreshOptions()); err != nil {
		b.Fatalf("RefreshIndex: %v", err)
	}

	opts := worktree.DefaultStatusOptions()
	opts.UseStatCache = true

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rep, err := wt.Status(ctx, opts)
		if err != nil {
			b.Fatalf("Status(stat-cache): %v", err)
		}
		if !rep.IsClean() {
			b.Fatalf("Status(stat-cache): expected clean report, got unstaged=%d untracked=%d", len(rep.Unstaged), len(rep.Untracked))
		}
		benchStatusReportSink = rep
	}
}
