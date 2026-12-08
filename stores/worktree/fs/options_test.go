package wtfs_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/worktree"
)

func TestOptionsZeroAndDefaults(t *testing.T) {
	t.Parallel()

	var zero wtfs.Options
	if zero.SupportsSymlinks || zero.SupportsExecutable || zero.CaseInsensitive || zero.UnicodePrecomposed || zero.HasStatIdentity {
		t.Fatalf("expected zero-value Options scalar booleans to be false, got %+v", zero)
	}

	def := wtfs.DefaultOptions()
	if !def.SupportsSymlinks || !def.SupportsExecutable || !def.HasStatIdentity || def.CaseInsensitive || def.UnicodePrecomposed {
		t.Fatalf("unexpected DefaultOptions(): %+v", def)
	}

	custom := wtfs.Options{
		SupportsSymlinks:   false,
		SupportsExecutable: true,
		CaseInsensitive:    true,
		UnicodePrecomposed: true,
		HasStatIdentity:    false,
	}
	ws, err := wtfs.OpenTree(context.Background(), filetree.NewMem(filetree.MemOptions{}), custom)
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	wantProps := worktree.WorkspaceProperties{
		SupportsSymlinks:   false,
		SupportsExecutable: true,
		CaseInsensitive:    true,
		UnicodePrecomposed: true,
		HasStatIdentity:    false,
	}
	if got := ws.Properties(); got != wantProps {
		t.Fatalf("Properties() = %+v, want %+v", got, wantProps)
	}
}
