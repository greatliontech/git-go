package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	lfsfs "github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/transport"
	gossh "golang.org/x/crypto/ssh"
)

// forgeBackend owns the shared on-disk bare repository, LFS stores, and a mutex
// serializing multi-protocol access to the same repository directory.
type forgeBackend struct {
	reposRoot   string
	bareRepoDir string
	mu          sync.Mutex
	lfsPayloads *lfsfs.Store
	lfsLocks    *lfsfs.LockStore
}

func initForgeBackend(ctx context.Context, tmpRoot string) (*forgeBackend, object.ID, error) {
	reposRoot := filepath.Join(tmpRoot, "repos")
	bareRepoDir := filepath.Join(reposRoot, "acme", "engine.git")

	initOpts := git.DefaultInitOptions()
	initOpts.Bare = true
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	seedRepo, err := git.Init(ctx, bareRepoDir, initOpts)
	if err != nil {
		return nil, object.ID{}, err
	}

	seedCommitID, err := writeDirectCommit(
		ctx,
		seedRepo.Objects(),
		seedRepo.References(),
		reference.MustNewName("refs/heads/main"),
		object.ID{},
		"README.md",
		"# Acme Engine\n",
		"initial seed commit\n",
		1700000100,
	)
	_ = seedRepo.Close()
	if err != nil {
		return nil, object.ID{}, err
	}

	lfsRoot := filepath.Join(tmpRoot, "lfs-server")
	lfsPayloads, err := lfsfs.Open(ctx, lfsRoot, lfsfs.DefaultOptions())
	if err != nil {
		return nil, object.ID{}, err
	}
	lfsLocks, err := lfsfs.OpenLockStore(ctx, lfsRoot, lfsfs.DefaultLockOptions())
	if err != nil {
		_ = lfsPayloads.Close()
		return nil, object.ID{}, err
	}

	return &forgeBackend{
		reposRoot:   reposRoot,
		bareRepoDir: bareRepoDir,
		lfsPayloads: lfsPayloads,
		lfsLocks:    lfsLocks,
	}, seedCommitID, nil
}

func (b *forgeBackend) Close() error {
	return errors.Join(b.lfsLocks.Close(), b.lfsPayloads.Close())
}

func (b *forgeBackend) resolveDiskRepo(basePath string) (string, bool) {
	if strings.TrimPrefix(basePath, "/") != "acme/engine.git" {
		return "", false
	}
	return b.bareRepoDir, true
}

func (b *forgeBackend) lfsAuthorizer() lfs.ServerAuthorizer {
	return lfs.ServerAuthorizerFunc(func(_ context.Context, req lfs.ServerAuthRequest) (bool, error) {
		return string(req.Repo) == "acme/engine.git" && string(req.Principal) == "user-alice", nil
	})
}

func (b *forgeBackend) serveGitService(
	ctx context.Context,
	req transport.ServiceServerRequest,
	streams *transport.ServiceStreams,
) error {
	diskPath, ok := b.resolveDiskRepo(req.RepositoryPath)
	if !ok {
		return &transport.RequestDeniedError{
			Service: req.Service,
			Path:    req.RepositoryPath,
			Reason:  "repository not found",
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	repo, err := gitdir.Open(ctx, diskPath, gitdir.DefaultOpenOptions())
	if err != nil {
		return err
	}
	defer func() { _ = gitdir.Close(repo) }()

	switch req.Service {
	case transport.ServiceUploadPack:
		upOpts := transport.DefaultUploadPackOptions()
		upOpts.Objects = repo.Objects()
		upOpts.References = repo.References()
		return transport.NewUploadPackHandler(upOpts).ServeGitService(ctx, req, streams)
	case transport.ServiceReceivePack:
		if req.AuthenticatedUser == "" {
			return &transport.RequestDeniedError{
				Service: req.Service,
				Path:    req.RepositoryPath,
				Reason:  "authentication required for push",
			}
		}
		rpOpts := transport.DefaultReceivePackOptions()
		rpOpts.Objects = repo.Objects()
		rpOpts.Persister = repo.Objects()
		rpOpts.References = repo.References()
		rpOpts.Updater = repo.References()
		return transport.NewReceivePackHandler(rpOpts).ServeGitService(ctx, req, streams)
	default:
		return &transport.RequestDeniedError{
			Service: req.Service,
			Path:    req.RepositoryPath,
			Reason:  "service not enabled",
		}
	}
}

func deterministicSSHSigner(seedByte byte) (gossh.Signer, error) {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seedByte}, ed25519.SeedSize))
	return gossh.NewSignerFromKey(priv)
}

func runSSHShellCheck(addr string, hostPub gossh.PublicKey, clientSigner gossh.Signer) (string, error) {
	rawConn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer func() { _ = rawConn.Close() }()

	cConn, chans, reqs, err := gossh.NewClientConn(rawConn, addr, &gossh.ClientConfig{
		User:            "git",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(clientSigner)},
		HostKeyCallback: gossh.FixedHostKey(hostPub),
	})
	if err != nil {
		return "", err
	}
	cli := gossh.NewClient(cConn, chans, reqs)
	defer func() { _ = cli.Close() }()

	sess, err := cli.NewSession()
	if err != nil {
		return "", err
	}
	defer func() { _ = sess.Close() }()

	var stdout bytes.Buffer
	sess.Stdout = &stdout
	if err := sess.Shell(); err != nil {
		return "", err
	}
	if err := sess.Wait(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}

func writeDirectCommit(
	ctx context.Context,
	objs object.Store,
	refs reference.Store,
	branch reference.Name,
	parentID object.ID,
	relPath string,
	fileContent string,
	message string,
	unixSec int64,
) (object.ID, error) {
	var baseTree object.Tree
	var parents []object.Commit
	if parentID.IsSet() {
		rawParent, err := objs.Object(ctx, parentID)
		if err != nil {
			return object.ID{}, err
		}
		parentCommit, ok := rawParent.(object.Commit)
		if !ok {
			return object.ID{}, fmt.Errorf("parent %s is not a commit", parentID)
		}
		parents = []object.Commit{parentCommit}
		baseTree, err = parentCommit.Tree(ctx)
		if err != nil {
			return object.ID{}, err
		}
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fileContent))
	if err != nil {
		return object.ID{}, err
	}
	nextTree, err := object.PutPaths(ctx, object.SHA1, baseTree, object.MustNewPathEntry(relPath, object.ModeRegular, blob))
	if err != nil {
		return object.ID{}, err
	}
	ident := object.Identity{
		Name:  "Alice Developer",
		Email: "alice@acme.example",
		When:  object.RecordedTime{Seconds: unixSec},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      nextTree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(message),
	})
	if err != nil {
		return object.ID{}, err
	}
	if err := objs.Persist(ctx, commit); err != nil {
		return object.ID{}, err
	}

	oldExp := reference.ExpectNoRef()
	if parentID.IsSet() {
		oldExp = reference.ExpectID(parentID)
	}
	updates := []reference.Update{{
		Name: branch,
		Old:  oldExp,
		New:  reference.SetDirect(commit.ID()),
	}}
	if !parentID.IsSet() {
		updates = append(updates, reference.Update{
			Name:    reference.MustNewName("HEAD"),
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(branch),
			NoDeref: true,
		})
	}
	if err := reference.Apply(ctx, refs, updates...); err != nil {
		return object.ID{}, err
	}
	return commit.ID(), nil
}
