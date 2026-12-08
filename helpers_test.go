package git_test

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
)

func realTempDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return real
}

func seedBareRootRepo(t *testing.T, dir string) object.ID {
	t.Helper()
	ctx := context.Background()
	initOpts := git.DefaultInitOptions()
	initOpts.Bare = true
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := git.Init(ctx, dir, initOpts)
	if err != nil {
		t.Fatalf("git.Init(bare): %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("root clone test\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Objects().Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}
	ent, _ := object.NewEntry("HELLO.txt", object.ModeRegular, blob)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	_ = repo.Objects().Persist(ctx, tr)
	actor := object.Identity{Name: "Root", Email: "root@example.com", When: object.RecordedTime{Seconds: 1700000100}}
	cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Author:    actor,
		Committer: actor,
		Message:   object.NewStringContent("seed\n"),
	})
	_ = repo.Objects().Persist(ctx, cm)
	if err := reference.Apply(ctx, repo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(cm.ID()),
	}); err != nil {
		t.Fatal(err)
	}
	return cm.ID()
}

func startSmartHTTPRepoServer(t *testing.T, bareDir string) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	repo, err := git.Open(ctx, bareDir, git.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("git.Open(bareDir): %v", err)
	}
	t.Cleanup(func() { _ = gitdir.Close(repo) })

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = repo.Format()
	upOpts.Objects = repo.Objects()
	upOpts.References = repo.References()
	upOpts.IDPolicy = transport.IDPolicyAnythingInStore

	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = repo.Format()
	rpOpts.Objects = repo.Objects()
	rpOpts.Persister = repo.Objects()
	rpOpts.References = repo.References()
	rpOpts.AllReferences = repo.RawReferences()
	rpOpts.Updater = repo.References()
	rpOpts.IDPolicy = transport.IDPolicyAnythingInStore

	srvOpts := transport.DefaultHTTPServerOptions()
	srvOpts.Services.ReceivePack = true
	srvOpts.SmartHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		switch req.Service {
		case transport.ServiceUploadPack:
			return transport.NewUploadPackHandler(upOpts).ServeGitService(sCtx, req, streams)
		case transport.ServiceReceivePack:
			return transport.NewReceivePackHandler(rpOpts).ServeGitService(sCtx, req, streams)
		default:
			return transport.NewCarrierFailureError("http-server", req.Kind, "dispatch", "", "unsupported service", nil)
		}
	})
	srv := httptest.NewServer(transport.NewHTTPHandler(srvOpts, nil))
	t.Cleanup(srv.Close)
	return srv
}
