package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/signature/sshsig"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/transport"
)

type pushDemoEnv struct {
	tmpRoot         string
	quarantineDir   string
	serverRepo      *repository.Repository
	clientObjs      object.Store
	sshSigner       signature.Signer
	sshVerifier     signature.Verifier
	baseCommit      object.Commit
	baseTree        object.Tree
	mainRef         reference.Name
	initialObjCount int
}

func (e *pushDemoEnv) Close() {
	if e.serverRepo != nil {
		_ = e.serverRepo.Close()
	}
	if e.tmpRoot != "" {
		_ = os.RemoveAll(e.tmpRoot)
	}
}

func setupPushDemo(ctx context.Context) (*pushDemoEnv, error) {
	tmpRoot, err := os.MkdirTemp("", "forge-push-quarantine-*")
	if err != nil {
		return nil, err
	}
	env := &pushDemoEnv{
		tmpRoot:       tmpRoot,
		quarantineDir: filepath.Join(tmpRoot, "quarantine"),
		mainRef:       reference.MustNewName("refs/heads/main"),
	}
	if err := os.MkdirAll(env.quarantineDir, 0o755); err != nil {
		env.Close()
		return nil, err
	}

	initOpts := git.DefaultInitOptions()
	initOpts.Bare = true
	initOpts.InitialBranch = env.mainRef
	serverRepo, err := git.Init(ctx, filepath.Join(tmpRoot, "acme-core.git"), initOpts)
	if err != nil {
		env.Close()
		return nil, err
	}
	env.serverRepo = serverRepo

	devPrivKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x33}, ed25519.SeedSize))
	sshSigner, err := sshsig.NewSigner(devPrivKey, sshsig.DefaultSignOptions())
	if err != nil {
		env.Close()
		return nil, err
	}
	allowedPubKey, err := sshsig.PublicKeyFromCrypto(devPrivKey.Public())
	if err != nil {
		env.Close()
		return nil, err
	}
	sshVerifier, err := sshsig.NewVerifier(sshsig.TrustEvaluatorFunc(func(_ context.Context, cand sshsig.TrustCandidate) (sshsig.TrustVerdict, error) {
		if !cand.PublicKey.Equal(allowedPubKey) {
			return sshsig.TrustVerdict{Trusted: false}, nil
		}
		return sshsig.TrustVerdict{
			Trusted:    true,
			Principal:  "alice@acme.example",
			KeyID:      cand.PublicKey.Fingerprint(),
			TrustLevel: "ultimate",
		}, nil
	}), sshsig.DefaultVerifyOptions())
	if err != nil {
		env.Close()
		return nil, err
	}
	env.sshSigner = sshSigner
	env.sshVerifier = sshVerifier

	clientObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		env.Close()
		return nil, err
	}
	env.clientObjs = clientObjs

	baseCommit, _, err := buildCommit(
		ctx,
		clientObjs,
		nil,
		nil,
		"README.md",
		"# Acme Core\n",
		"initial signed seed\n",
		1700001000,
		sshSigner,
	)
	if err != nil {
		env.Close()
		return nil, err
	}
	baseTree, err := baseCommit.Tree(ctx)
	if err != nil {
		env.Close()
		return nil, err
	}
	if err := serverRepo.Objects().Persist(ctx, baseCommit); err != nil {
		env.Close()
		return nil, err
	}
	if err := reference.Apply(ctx, serverRepo.References(),
		reference.Update{Name: env.mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(baseCommit.ID())},
		reference.Update{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(env.mainRef), NoDeref: true},
	); err != nil {
		env.Close()
		return nil, err
	}

	initialObjCount, err := countStoredObjects(ctx, serverRepo.Objects())
	if err != nil {
		env.Close()
		return nil, err
	}
	env.baseCommit = baseCommit
	env.baseTree = baseTree
	env.initialObjCount = initialObjCount
	return env, nil
}

// runRejectedPushes executes three bad pushes (unsafe .gitmodules, oversized blob,
// unsigned commit) and returns their commit/blob IDs so the caller can prove none
// leaked into the backing store.
func runRejectedPushes(
	ctx context.Context,
	env *pushDemoEnv,
	rpOpts transport.ReceivePackOptions,
) ([]object.ID, error) {
	cases := []struct {
		label   string
		ref     string
		relPath string
		content string
		msg     string
		unixSec int64
		signer  signature.Signer
	}{
		{
			label:   "fsck",
			ref:     "refs/heads/bad-fsck",
			relPath: ".gitmodules",
			content: "[submodule \"../escape\"]\n\tpath = escape\n\turl = https://acme.example/escape.git\n",
			msg:     "unsafe submodule name\n",
			unixSec: 1700001100,
			signer:  env.sshSigner,
		},
		{
			label:   "max-blob",
			ref:     "refs/heads/huge-blob",
			relPath: "assets/huge.bin",
			content: strings.Repeat("X", 8192),
			msg:     "oversized blob commit\n",
			unixSec: 1700001200,
			signer:  env.sshSigner,
		},
		{
			label:   "unsigned-commit",
			ref:     "refs/heads/unsigned",
			relPath: "pkg/unsigned.go",
			content: "package pkg\n",
			msg:     "unsigned change\n",
			unixSec: 1700001300,
			signer:  nil,
		},
	}

	rejectedIDs := make([]object.ID, 0, len(cases)*2)
	for _, tc := range cases {
		commit, blobID, err := buildCommit(
			ctx,
			env.clientObjs,
			env.baseTree,
			[]object.Commit{env.baseCommit},
			tc.relPath,
			tc.content,
			tc.msg,
			tc.unixSec,
			tc.signer,
		)
		if err != nil {
			return nil, err
		}
		pOpts := transport.DefaultPushOptions()
		pOpts.Format = object.SHA1
		pOpts.Objects = env.clientObjs
		pOpts.Commands = []transport.ClientPushCommand{{
			Ref:        reference.MustNewName(tc.ref),
			ExpectKind: transport.PushExpectAbsent,
			NewID:      commit.ID(),
		}}
		_, rec, pushErr := runInMemoryPush(ctx, rpOpts, pOpts)
		if !errors.Is(pushErr, transport.ErrPushRejected) || rec.ObjectsPublished {
			return nil, fmt.Errorf("expected %s rejection with zero published objects, got err=%v published=%v",
				tc.label, pushErr, rec.ObjectsPublished)
		}
		rejectedIDs = append(rejectedIDs, blobID, commit.ID())
	}
	return rejectedIDs, nil
}

func runInMemoryPush(
	ctx context.Context,
	rpOpts transport.ReceivePackOptions,
	pOpts transport.PushOptions,
) (transport.PushResult, transport.ReceivePackRecord, error) {
	conv, srv := transport.NewInMemoryStream(transport.ServiceReceivePack)
	var rec transport.ReceivePackRecord
	var srvErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ex := transport.ServerExchangeFromStream(srv)
		ex.AuthenticatedUser = "alice"
		ex.RepositoryPath = "acme/core.git"
		rec, srvErr = transport.ServeReceivePack(ctx, ex, rpOpts)
	}()
	pRes, cliErr := transport.PushConversation(ctx, conv, pOpts)
	_ = conv.Close()
	wg.Wait()
	if cliErr != nil {
		return pRes, rec, cliErr
	}
	return pRes, rec, srvErr
}

func assertNoObjectLeaks(
	ctx context.Context,
	objs object.Reader,
	expectedCount int,
	rejectedIDs []object.ID,
) (int, error) {
	afterCount, err := countStoredObjects(ctx, objs)
	if err != nil {
		return 0, err
	}
	if afterCount != expectedCount {
		return 0, fmt.Errorf("backing object count changed after rejected pushes: got %d, want %d", afterCount, expectedCount)
	}
	for _, id := range rejectedIDs {
		if _, err := objs.Object(ctx, id); !errors.Is(err, object.ErrNotFound) {
			return 0, fmt.Errorf("rejected object %s leaked into backing store (err=%v)", id, err)
		}
	}
	return afterCount, nil
}

func buildCommit(
	ctx context.Context,
	store object.Store,
	baseTree object.Tree,
	parents []object.Commit,
	relPath string,
	content string,
	msg string,
	unixSec int64,
	signer signature.Signer,
) (object.Commit, object.ID, error) {
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(content))
	if err != nil {
		return nil, object.ID{}, err
	}
	tree, err := object.PutPaths(ctx, object.SHA1, baseTree, object.MustNewPathEntry(relPath, object.ModeRegular, blob))
	if err != nil {
		return nil, object.ID{}, err
	}
	ident := object.Identity{
		Name:  "Alice Developer",
		Email: "alice@acme.example",
		When:  object.RecordedTime{Seconds: unixSec},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		return nil, object.ID{}, err
	}
	if signer != nil {
		commit, err = signature.SignCommit(ctx, commit, signer, signature.SSH)
		if err != nil {
			return nil, object.ID{}, err
		}
	}
	if err := store.Persist(ctx, commit); err != nil {
		return nil, object.ID{}, err
	}
	return commit, blob.ID(), nil
}

func countStoredObjects(ctx context.Context, r object.Reader) (int, error) {
	sc, ok := object.UnwrapAs[object.Scanner](r)
	if !ok {
		return 0, errors.New("backing store does not implement object.Scanner")
	}
	seen := make(map[object.ID]struct{})
	if err := sc.Each(ctx, func(id object.ID) error {
		seen[id] = struct{}{}
		return nil
	}); err != nil {
		return 0, err
	}
	return len(seen), nil
}
