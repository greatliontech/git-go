package worktree_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestEntryKindString(t *testing.T) {
	t.Parallel()

	cases := []struct {
		kind worktree.EntryKind
		want string
	}{
		{worktree.EntryKind(0), "unknown"},
		{worktree.KindRegular, "regular"},
		{worktree.KindDirectory, "directory"},
		{worktree.KindSymlink, "symlink"},
		{worktree.KindOther, "other"},
		{worktree.EntryKind(99), "unknown"},
	}
	for _, tc := range cases {
		if got := tc.kind.String(); got != tc.want {
			t.Fatalf("EntryKind(%d).String() = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestValidatePathConformance(t *testing.T) {
	t.Parallel()

	if err := worktree.ValidatePath("", true); err != nil {
		t.Fatalf("ValidatePath(\"\", true) = %v, want nil", err)
	}
	if err := worktree.ValidatePath("", false); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("ValidatePath(\"\", false) = %v, want ErrOutsideRoot", err)
	}

	valid := []string{
		"a",
		"a/b/c.txt",
		".gitignore",
		"dir/.../file..name",
	}
	for _, p := range valid {
		for _, allowRoot := range []bool{false, true} {
			if err := worktree.ValidatePath(p, allowRoot); err != nil {
				t.Fatalf("ValidatePath(%q, %v) = %v, want nil", p, allowRoot, err)
			}
		}
	}

	invalid := []string{
		"/",
		"/a",
		"a/",
		"a//b",
		".",
		"..",
		"./a",
		"a/./b",
		"a/../b",
		"a/..",
		"a\x00b",
		"\x00",
	}
	for _, p := range invalid {
		for _, allowRoot := range []bool{false, true} {
			err := worktree.ValidatePath(p, allowRoot)
			if !errors.Is(err, worktree.ErrOutsideRoot) {
				t.Fatalf("ValidatePath(%q, %v) = %v, want ErrOutsideRoot", p, allowRoot, err)
			}
			var wsErr *worktree.WorkspaceError
			if !errors.As(err, &wsErr) || wsErr.Path != p {
				t.Fatalf("ValidatePath(%q, %v) error = %#v, want *WorkspaceError with Path=%q", p, allowRoot, err, p)
			}
		}
	}
}

func TestValidatePathRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		path := rapid.OneOf(
			rapid.String(),
			rapid.StringMatching(`[a-z0-9./\x00_-]{0,24}`),
		).Draw(rt, "path")
		allowRoot := rapid.Bool().Draw(rt, "allowRoot")

		wantValid := false
		if path == "" {
			wantValid = allowRoot
		} else if !strings.ContainsRune(path, '\x00') {
			parts := strings.Split(path, "/")
			wantValid = !slices.ContainsFunc(parts, func(seg string) bool {
				return seg == "" || seg == "." || seg == ".."
			})
		}

		err := worktree.ValidatePath(path, allowRoot)
		if wantValid && err != nil {
			rt.Fatalf("ValidatePath(%q, %v) = %v, want nil", path, allowRoot, err)
		}
		if !wantValid && !errors.Is(err, worktree.ErrOutsideRoot) {
			rt.Fatalf("ValidatePath(%q, %v) = %v, want ErrOutsideRoot", path, allowRoot, err)
		}
	})
}

type workspaceDecorator struct {
	base worktree.Workspace
}

func (d workspaceDecorator) UnwrapWorkspace() worktree.Workspace { return d.base }
func (d workspaceDecorator) Properties() worktree.WorkspaceProperties {
	return d.base.Properties()
}
func (d workspaceDecorator) Lstat(ctx context.Context, path string) (worktree.WorkspaceEntry, error) {
	return d.base.Lstat(ctx, path)
}
func (d workspaceDecorator) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return d.base.Open(ctx, path)
}
func (d workspaceDecorator) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return d.base.ReadFile(ctx, path)
}
func (d workspaceDecorator) Readlink(ctx context.Context, path string) (string, error) {
	return d.base.Readlink(ctx, path)
}
func (d workspaceDecorator) ReadDir(ctx context.Context, path string) ([]worktree.WorkspaceEntry, error) {
	return d.base.ReadDir(ctx, path)
}
func (d workspaceDecorator) WriteFile(ctx context.Context, path string, r io.Reader, opts worktree.WriteOptions) error {
	return d.base.WriteFile(ctx, path, r, opts)
}
func (d workspaceDecorator) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	return d.base.PutSymlink(ctx, path, target, replace)
}
func (d workspaceDecorator) MkdirAll(ctx context.Context, path string) error {
	return d.base.MkdirAll(ctx, path)
}
func (d workspaceDecorator) Remove(ctx context.Context, path string) error {
	return d.base.Remove(ctx, path)
}

type disabledRenamerWorkspace struct {
	workspaceDecorator
}

func (d disabledRenamerWorkspace) CanRename() bool { return false }
func (d disabledRenamerWorkspace) Rename(context.Context, string, string, bool) error {
	return &object.CapabilityUnavailableError{Capability: "worktree.WorkspaceRenamer"}
}

func TestWorkspaceUnwrapAndResolveRenamer(t *testing.T) {
	t.Parallel()

	treeWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	decorated := workspaceDecorator{base: workspaceDecorator{base: treeWS}}

	if got, ok := worktree.UnwrapWorkspaceAs[*worktree.TreeWorkspace](decorated); !ok || got != treeWS {
		t.Fatalf("UnwrapWorkspaceAs = (%v, %v), want (%v, true)", got, ok, treeWS)
	}
	if _, ok := worktree.UnwrapWorkspaceAs[*worktree.TreeWorkspace](nil); ok {
		t.Fatal("UnwrapWorkspaceAs(nil) = true, want false")
	}
	if ren, ok := worktree.ResolveWorkspaceRenamer(decorated); !ok || ren == nil {
		t.Fatalf("ResolveWorkspaceRenamer(decorated) = (%v, %v), want non-nil true", ren, ok)
	}

	noRen := disabledRenamerWorkspace{workspaceDecorator: workspaceDecorator{base: workspaceDecorator{base: nil}}}
	if ren, ok := worktree.ResolveWorkspaceRenamer(noRen); ok || ren != nil {
		t.Fatalf("ResolveWorkspaceRenamer(disabled) = (%v, %v), want (nil, false)", ren, ok)
	}
	if ren, ok := worktree.UnwrapWorkspaceAs[worktree.WorkspaceRenamer](noRen); ok || ren != nil {
		t.Fatalf("UnwrapWorkspaceAs[WorkspaceRenamer](disabled) = (%v, %v), want (nil, false)", ren, ok)
	}

	// Disabled outer WorkspaceRenameChecker wrapping an inner rename-capable TreeWorkspace
	// must skip the disabled outer layer for WorkspaceRenamer queries while still matching
	// the concrete outer decorator type directly!
	disabledOverTree := disabledRenamerWorkspace{workspaceDecorator: workspaceDecorator{base: treeWS}}
	if gotConcrete, ok := worktree.UnwrapWorkspaceAs[disabledRenamerWorkspace](disabledOverTree); !ok || gotConcrete.base != treeWS {
		t.Fatalf("UnwrapWorkspaceAs[disabledRenamerWorkspace](disabledOverTree) = (%v, %v), want match", gotConcrete, ok)
	}
	if ren, ok := worktree.UnwrapWorkspaceAs[worktree.WorkspaceRenamer](disabledOverTree); !ok || ren != treeWS {
		t.Fatalf("UnwrapWorkspaceAs[WorkspaceRenamer](disabledOverTree) = (%v, %v), want (%v, true)", ren, ok, treeWS)
	}

	// OpenWithOptions discovers object.Formatter through WorkspaceUnwrapper decorators!
	sha256TreeWS, err := worktree.NewTreeWorkspace(object.SHA256, nil, nil)
	if err != nil {
		t.Fatalf("NewTreeWorkspace(SHA256): %v", err)
	}
	decoratedSHA256WS := workspaceDecorator{base: sha256TreeWS}
	if _, err := worktree.Open(newMemObjStore(object.SHA1), newMemRefStore(object.SHA1), decoratedSHA256WS, nil); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Open(decorated SHA256 Workspace with SHA1 stores) = %v, want ErrFormatMismatch", err)
	}
}
