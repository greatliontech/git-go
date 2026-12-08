package git_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestInitDiscoverAndOpenHermeticFacade(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-root-facade",
		"REQ-architecture-no-implicit-bundle",
		"REQ-architecture-plain-options",
	)

	ctx := context.Background()
	root := realTempDir(t)
	repoDir := filepath.Join(root, "demo")

	initOpts := git.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	customKey, err := config.NewKey("custom", "", "key")
	if err != nil {
		t.Fatal(err)
	}
	initOpts.InitialConfig = []config.Entry{{Key: customKey, Value: "val"}}
	if zeroOpen := (git.OpenOptions{}); zeroOpen.Workspace.SupportsSymlinks || zeroOpen.Workspace.SupportsExecutable || zeroOpen.Workspace.HasStatIdentity {
		t.Fatalf("expected zero-value OpenOptions to keep plain false scalar fields, got %+v", zeroOpen.Workspace)
	}
	repo, err := git.Init(ctx, repoDir, initOpts)
	if err != nil {
		t.Fatalf("git.Init: %v", err)
	}
	if repo.Format() != object.SHA1 {
		t.Fatalf("repo.Format() = %v, want SHA1", repo.Format())
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	nestedDir := filepath.Join(repoDir, "a", "b")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	layout, err := git.Discover(ctx, nestedDir, git.DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("git.Discover: %v", err)
	}
	if layout.WorktreeRoot != repoDir {
		t.Fatalf("layout.WorktreeRoot = %q, want %q", layout.WorktreeRoot, repoDir)
	}

	// Verify explicit ReferenceValidator forwarding (`REQ-architecture-no-implicit-bundle`, `REQ-architecture-provider-evidence`).
	sentinelErr := errors.New("custom validator denied")
	openOpts := git.DefaultOpenOptions()
	openOpts.References.Files.Validator = reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.OriginalName.String() == "refs/heads/forbidden" {
			return sentinelErr
		}
		return nil
	})
	reopened, err := git.Open(ctx, layout.GitDir, openOpts)
	if err != nil {
		t.Fatalf("git.Open: %v", err)
	}
	defer func() { _ = gitdir.Close(reopened) }()

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Objects().Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}
	ent, _ := object.NewEntry("x.txt", object.ModeRegular, blob)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	_ = reopened.Objects().Persist(ctx, tr)
	actor := object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Author:    actor,
		Committer: actor,
		Message:   object.NewStringContent("m\n"),
	})
	_ = reopened.Objects().Persist(ctx, cm)

	if uErr := reference.Apply(ctx, reopened.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/forbidden"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(cm.ID()),
	}); !errors.Is(uErr, sentinelErr) {
		t.Fatalf("expected custom validator sentinelErr, got %v", uErr)
	}
}
