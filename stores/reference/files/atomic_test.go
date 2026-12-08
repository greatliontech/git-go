package reffiles_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestAtomicLooseWriteAndEmptyDirPruning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	name := reference.MustNewName("refs/heads/nested/deep/branch")
	idA := oid(t, object.SHA1, 'a')
	if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
		Name: name,
		New:  reference.SetDirect(idA),
		Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "create"}),
	}); err != nil {
		t.Fatalf("Apply create: %v", err)
	}
	if err := reference.Apply(ctx, s, reference.Update{Name: name, New: reference.Delete()}); err != nil {
		t.Fatalf("Apply delete: %v", err)
	}
	for _, prunedRel := range []string{
		filepath.Join("refs", "heads", "nested"),
		filepath.Join("refs", "heads"),
		"refs",
		filepath.Join("logs", "refs", "heads", "nested"),
		filepath.Join("logs", "refs", "heads"),
		filepath.Join("logs", "refs"),
	} {
		if _, err := os.Stat(filepath.Join(root, prunedRel)); !os.IsNotExist(err) {
			t.Fatalf("expected zero-option empty directory %q to be pruned, stat err = %v", prunedRel, err)
		}
	}
	for _, keptRel := range []string{".", "logs"} {
		if _, err := os.Stat(filepath.Join(root, keptRel)); err != nil {
			t.Fatalf("expected root directory %q to remain intact, stat err = %v", keptRel, err)
		}
	}
}

func TestRetainEmptyDirOptIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
		RetainEmptyDir: func(relPath string) bool {
			return relPath == "refs" || (strings.HasPrefix(relPath, "refs/") && strings.IndexByte(relPath[len("refs/"):], '/') < 0)
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	name := reference.MustNewName("refs/heads/nested/deep/branch")
	idA := oid(t, object.SHA1, 'a')
	if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
		Name: name,
		New:  reference.SetDirect(idA),
		Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "create"}),
	}); err != nil {
		t.Fatalf("Apply create: %v", err)
	}
	if err := reference.Apply(ctx, s, reference.Update{Name: name, New: reference.Delete()}); err != nil {
		t.Fatalf("Apply delete: %v", err)
	}
	for _, prunedRel := range []string{
		filepath.Join("refs", "heads", "nested"),
		filepath.Join("logs", "refs", "heads", "nested"),
	} {
		if _, err := os.Stat(filepath.Join(root, prunedRel)); !os.IsNotExist(err) {
			t.Fatalf("expected unconfigured empty directory %q to be pruned, stat err = %v", prunedRel, err)
		}
	}
	for _, retainedRel := range []string{
		"refs",
		filepath.Join("refs", "heads"),
		"logs",
		filepath.Join("logs", "refs"),
		filepath.Join("logs", "refs", "heads"),
	} {
		if _, err := os.Stat(filepath.Join(root, retainedRel)); err != nil {
			t.Fatalf("expected RetainEmptyDir directory %q to be preserved, stat err = %v", retainedRel, err)
		}
	}
}
