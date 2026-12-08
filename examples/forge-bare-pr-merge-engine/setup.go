package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/signature/sshsig"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

type prDemoEnv struct {
	objs          object.Store
	sharedRefs    reference.Store
	forgeSigner   signature.Signer
	forgeVerifier signature.Verifier
	authorAlice   object.Identity
	forgeWebIdent object.Identity
	baseTree      object.Tree
	mainTipTree   object.Tree
	pr2Tree       object.Tree
	conflictTree  object.Tree
	mainTip       object.Commit
	pr2Commit     object.Commit
	mainRef       reference.Name
	squashRef     reference.Name
	rebaseRef     reference.Name
}

// setupPRDemo builds the bare in-memory repository fixture:
//   - baseCommit: README.md + pkg/router.go
//   - mainTip: adds a license header to pkg/router.go and updates README.md
//   - PR #42 (2 commits): renames pkg/router.go -> internal/router/router.go + Readyz(), then adds a test file
//   - conflictTree: edits the same top header lines of pkg/router.go differently
func setupPRDemo(ctx context.Context) (*prDemoEnv, error) {
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	sharedRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		return nil, err
	}

	forgePrivKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x55}, ed25519.SeedSize))
	forgeSigner, err := sshsig.NewSigner(forgePrivKey, sshsig.DefaultSignOptions())
	if err != nil {
		return nil, err
	}
	forgeVerifier, err := sshsig.NewVerifier(sshsig.TrustAny(), sshsig.DefaultVerifyOptions())
	if err != nil {
		return nil, err
	}

	routerV1 := strings.Join([]string{
		"package router",
		"",
		"type Server struct {",
		"\tAddr string",
		"}",
		"",
		"func NewServer(addr string) *Server {",
		"\treturn &Server{Addr: addr}",
		"}",
		"",
		"func (s *Server) Healthz() string {",
		"\treturn \"ok\"",
		"}",
		"",
	}, "\n")

	readmeBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("# Bare Forge PR Engine\n"))
	if err != nil {
		return nil, err
	}
	routerV1Blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(routerV1))
	if err != nil {
		return nil, err
	}
	baseTree, err := object.PutPaths(
		ctx,
		object.SHA1,
		nil,
		object.MustNewPathEntry("README.md", object.ModeRegular, readmeBlob),
		object.MustNewPathEntry("pkg/router.go", object.ModeRegular, routerV1Blob),
	)
	if err != nil {
		return nil, err
	}

	authorAlice := object.Identity{
		Name:  "Alice Author",
		Email: "alice@acme.example",
		When:  object.RecordedTime{Seconds: 1700020100},
	}
	baseCommit, err := persistCommit(ctx, objs, baseTree, nil, authorAlice, "initial repository commit\n")
	if err != nil {
		return nil, err
	}

	// Advance mainTip: edit top header comment in pkg/router.go and update README.md.
	routerMainBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("// Copyright Acme Corp.\n"+routerV1))
	if err != nil {
		return nil, err
	}
	readmeMainBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("# Bare Forge PR Engine\n\nProduction main branch.\n"))
	if err != nil {
		return nil, err
	}
	mainTipTree, err := object.PutPaths(
		ctx,
		object.SHA1,
		baseTree,
		object.MustNewPathEntry("README.md", object.ModeRegular, readmeMainBlob),
		object.MustNewPathEntry("pkg/router.go", object.ModeRegular, routerMainBlob),
	)
	if err != nil {
		return nil, err
	}
	mainMaintainer := object.Identity{
		Name:  "Bob Maintainer",
		Email: "bob@acme.example",
		When:  object.RecordedTime{Seconds: 1700020200},
	}
	mainTip, err := persistCommit(ctx, objs, mainTipTree, []object.Commit{baseCommit}, mainMaintainer, "add license header on main\n")
	if err != nil {
		return nil, err
	}

	// Build PR #42: rename pkg/router.go -> internal/router/router.go + Readyz(), then add test stub.
	routerPR := routerV1 + "\nfunc (s *Server) Readyz() bool {\n\treturn s.Addr != \"\"\n}\n"
	routerPRBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(routerPR))
	if err != nil {
		return nil, err
	}
	treeWithoutOldRouter, err := object.DeletePaths(ctx, baseTree, "pkg/router.go")
	if err != nil {
		return nil, err
	}
	pr1Tree, err := object.PutPaths(
		ctx,
		object.SHA1,
		treeWithoutOldRouter,
		object.MustNewPathEntry("internal/router/router.go", object.ModeRegular, routerPRBlob),
	)
	if err != nil {
		return nil, err
	}
	pr1Commit, err := persistCommit(ctx, objs, pr1Tree, []object.Commit{baseCommit}, authorAlice, "move router into internal/router and add Readyz\n")
	if err != nil {
		return nil, err
	}

	testBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("package router_test\n"))
	if err != nil {
		return nil, err
	}
	pr2Tree, err := object.PutPaths(
		ctx,
		object.SHA1,
		pr1Tree,
		object.MustNewPathEntry("internal/router/router_test.go", object.ModeRegular, testBlob),
	)
	if err != nil {
		return nil, err
	}
	pr2Commit, err := persistCommit(ctx, objs, pr2Tree, []object.Commit{pr1Commit}, authorAlice, "add router unit test stub\n")
	if err != nil {
		return nil, err
	}

	// Build a conflicting tree modifying the same top lines of pkg/router.go.
	conflictBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("// Conflicting header\n"+routerV1))
	if err != nil {
		return nil, err
	}
	conflictTree, err := object.PutPaths(
		ctx,
		object.SHA1,
		baseTree,
		object.MustNewPathEntry("pkg/router.go", object.ModeRegular, conflictBlob),
	)
	if err != nil {
		return nil, err
	}
	if err := objs.Persist(ctx, conflictTree); err != nil {
		return nil, err
	}

	mainRef := reference.MustNewName("refs/heads/main")
	squashRef := reference.MustNewName("refs/heads/release-squash")
	rebaseRef := reference.MustNewName("refs/heads/release-rebase")
	prHeadRef := reference.MustNewName("refs/pulls/42/head")
	if err := reference.Apply(ctx, sharedRefs,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(mainTip.ID())},
		reference.Update{Name: squashRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(mainTip.ID())},
		reference.Update{Name: rebaseRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(mainTip.ID())},
		reference.Update{Name: prHeadRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(pr2Commit.ID())},
		reference.Update{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(mainRef), NoDeref: true},
	); err != nil {
		return nil, err
	}

	return &prDemoEnv{
		objs:          objs,
		sharedRefs:    sharedRefs,
		forgeSigner:   forgeSigner,
		forgeVerifier: forgeVerifier,
		authorAlice:   authorAlice,
		forgeWebIdent: object.Identity{
			Name:  "Forge Merge Bot",
			Email: "noreply@forge.acme.example",
			When:  object.RecordedTime{Seconds: 1700020500},
		},
		baseTree:     baseTree,
		mainTipTree:  mainTipTree,
		pr2Tree:      pr2Tree,
		conflictTree: conflictTree,
		mainTip:      mainTip,
		pr2Commit:    pr2Commit,
		mainRef:      mainRef,
		squashRef:    squashRef,
		rebaseRef:    rebaseRef,
	}, nil
}

func persistCommit(
	ctx context.Context,
	objs object.Store,
	tree object.Tree,
	parents []object.Commit,
	ident object.Identity,
	msg string,
) (object.Commit, error) {
	c, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		return nil, err
	}
	if err := objs.Persist(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}
