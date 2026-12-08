package submodule_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDirectoryResolverPopulatedPathConfigBoundaryCollisionAndForeign(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-repository",
		"REQ-submodule-worktree",
		"REQ-submodule-gitdir-path",
		"REQ-submodule-gitdir-one-worktree",
		"REQ-submodule-gitdir-populated",
		"REQ-submodule-gitdir-validation",
		"REQ-submodule-gitdir-boundary",
		"REQ-submodule-gitdir-collision",
		"REQ-submodule-gitdir-default",
		"REQ-submodule-gitdir-case-selection",
		"REQ-submodule-overlap",
		"REQ-submodule-url-policy",
	)

	ctx := context.Background()
	root := t.TempDir()
	parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
	parentCommit := writeRepoFileAndCommit(t, parent, "README.md", "hello\n", "initial")

	// Create an upstream submodule repository to clone from.
	upstream := newOnDiskRepoFixture(t, filepath.Join(root, "upstream"), object.SHA1)
	upCommit := writeRepoFileAndCommit(t, upstream, "lib.txt", "v1\n", "upstream init")

	// 1. NewTransportCloner clones upstream into `<parent>/.git/modules/sub` and checks out HEAD (and writes `refs/remotes/origin/HEAD`).
	clonedGitDir := filepath.Join(parent.GitDir, "modules", "sub")
	clonedWorktree := filepath.Join(parent.Dir, "sub")
	clonedRepo, closeCloned, err := parent.Cloner.CloneSubmodule(ctx, submodule.CloneRequest{
		Submodule:   "sub",
		Path:        "sub",
		URL:         upstream.Dir,
		GitDir:      clonedGitDir,
		WorktreeDir: clonedWorktree,
		Format:      object.SHA1,
	})
	if err != nil {
		t.Fatalf("CloneSubmodule: %v", err)
	}
	if closeCloned != nil {
		_ = closeCloned()
	}
	_ = clonedRepo

	// 2. Populated-first rule (`REQ-submodule-gitdir-populated`):
	// Even with SubmodulePathConfig=true and NO configured mapping, read-only
	// resolution succeeds via `<parent>/sub/.git`!
	popHandle, err := parent.Resolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:                "sub",
		HasDeclaration:      true,
		Path:                "sub",
		ForWrite:            false,
		SubmodulePathConfig: true,
	})
	if err != nil {
		t.Fatalf("ResolveSubmodule(populated read-only): %v", err)
	}
	absPop, ok := popHandle.(submodule.AbsorbableChild)
	if !popHandle.Populated() || !ok || absPop.InPlaceGitDir() {
		t.Fatalf("expected populated absorbed handle, got %+v", popHandle)
	}
	cRepo, cWT, closeChild, err := popHandle.Open(ctx)
	if err != nil || cRepo == nil || cWT == nil {
		t.Fatalf("popHandle.Open: (%v, %v, %v)", cRepo, cWT, err)
	}
	if closeChild != nil {
		_ = closeChild()
	}
	_ = upCommit

	// 2b. Missing mapping in name-based resolution (`SubmodulePathConfig=true && !ConfiguredMapping.IsSet()`) returns `config.ErrInvalidConfig`.
	if _, err := parent.Resolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:                "unpopulated",
		HasDeclaration:      true,
		Path:                "unpopulated",
		ForWrite:            false,
		SubmodulePathConfig: true,
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveSubmodule(missing mapping under SubmodulePathConfig) = %v, want config.ErrInvalidConfig", err)
	}

	// 2c. Nil receiver on (*DirectoryResolver).ScanLegacyModules returns ErrCapabilityUnavailable.
	var nilDirResolver *submodule.DirectoryResolver
	if _, _, err := nilDirResolver.ScanLegacyModules(ctx); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil (*DirectoryResolver).ScanLegacyModules = %v, want ErrCapabilityUnavailable", err)
	}

	// 3. Invalid lexical `submodule.<name>.gitdir` fails `REQ-submodule-gitdir-validation`
	//    including an explicit empty `opt.Of("")` mapping.
	if _, err := parent.Resolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:                "other",
		HasDeclaration:      true,
		Path:                "other",
		ForWrite:            true,
		SubmodulePathConfig: true,
		ConfiguredMapping:   opt.Of(".git/not-modules/other"),
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("expected ErrLifecycleRefused on invalid ConfiguredMapping, got %v", err)
	}
	if _, err := parent.Resolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:                "empty-explicit",
		HasDeclaration:      true,
		Path:                "empty-explicit",
		ForWrite:            true,
		SubmodulePathConfig: true,
		ConfiguredMapping:   opt.Of(""),
	}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("expected ErrLifecycleRefused on explicit empty ConfiguredMapping, got %v", err)
	}
	if h, err := parent.Resolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:                "valid-mapping",
		HasDeclaration:      true,
		Path:                "valid-mapping",
		ForWrite:            false,
		SubmodulePathConfig: true,
		ConfiguredMapping:   opt.Of(".git/modules/valid-mapping"),
	}); err != nil || h == nil {
		t.Fatalf("ResolveSubmodule(valid ConfiguredMapping) = (%v, %v)", h, err)
	}

	// 4. External configured location outside parent GitDir/CommonDir checks URLPolicy (`REQ-submodule-gitdir-boundary`).
	denyExternal := urlpolicy.DenyAll()
	drDenyOpts := submodule.DefaultDirectoryResolverOptions()
	drDenyOpts.ParentGitDir = parent.GitDir
	drDenyOpts.ParentCommonDir = parent.Common
	drDenyOpts.ParentWorktreeRoot = parent.Dir
	drDenyOpts.URLPolicy = denyExternal
	strictResolver := submodule.NewDirectoryResolver(drDenyOpts)

	outsideGitDir := filepath.ToSlash(filepath.Join(root, "external", "modules", "extsub"))
	if _, err := strictResolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:                "extsub",
		HasDeclaration:      true,
		Path:                "extsub",
		ForWrite:            true,
		SubmodulePathConfig: true,
		ConfiguredMapping:   opt.Of(outsideGitDir),
	}); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("expected urlpolicy.ErrURLRefused for external gitdir, got %v", err)
	}

	// 4b. Populated child with `.git` file pointing outside parent GitDir/CommonDir checks URLPolicy on both read-only and write-side resolution.
	extRepo := newOnDiskRepoFixture(t, filepath.Join(root, "external-repo"), object.SHA1)
	writeRepoFileAndCommit(t, extRepo, "f.txt", "ext\n", "ext init")
	popExtWorktree := filepath.Join(parent.Dir, "popext")
	if err := os.MkdirAll(popExtWorktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(popExtWorktree, ".git"), []byte("gitdir: "+filepath.ToSlash(extRepo.GitDir)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := strictResolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:           "popext",
		HasDeclaration: true,
		Path:           "popext",
		ForWrite:       false,
	}); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("ResolveSubmodule(populated external gitfile read-only under DenyAll) = %v, want urlpolicy.ErrURLRefused", err)
	}
	if _, err := strictResolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:           "popext",
		HasDeclaration: true,
		Path:           "popext",
		ForWrite:       true,
	}); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("ResolveSubmodule(populated external gitfile ForWrite under DenyAll) = %v, want urlpolicy.ErrURLRefused", err)
	}
	_ = os.RemoveAll(popExtWorktree)

	// 5. Duplicate mapping collision (`REQ-submodule-gitdir-collision`) returns `ErrOverlap`.
	if _, err := parent.Resolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:                "dup",
		HasDeclaration:      true,
		Path:                "dup",
		ForWrite:            true,
		SubmodulePathConfig: true,
		ConfiguredMapping:   opt.Of(".git/modules/sub"),
		AllMappings: map[string]string{
			"sub": ".git/modules/sub",
		},
	}); !errors.Is(err, rulesub.ErrOverlap) {
		t.Fatalf("expected ErrOverlap on duplicate mapping, got %v", err)
	}

	// 6. Foreign worktree check (`REQ-submodule-gitdir-one-worktree`):
	// Register a linked worktree on parent and verify it refuses reusing main view's absolute module gitdir!
	parentReg, _ := gitdir.RegistryOf(parent.Repo)
	linkedDir := filepath.Join(root, "linked-wt")
	linkedWT, _, err := parentReg.Add(ctx, gitdir.AddOptions{
		Path:      linkedDir,
		Commit:    parentCommit.ID(),
		WaitBound: time.Second,
	})
	if err != nil {
		t.Fatalf("parentReg.Add: %v", err)
	}
	linkedDrOpts := submodule.DefaultDirectoryResolverOptions()
	linkedDrOpts.ParentGitDir = filepath.Join(parent.Common, "worktrees", linkedWT.ID())
	linkedDrOpts.ParentCommonDir = parent.Common
	linkedDrOpts.ParentWorktreeRoot = linkedDir
	linkedDrOpts.ParentWorktreeID = linkedWT.ID()
	linkedDrOpts.ParentRegistry = parentReg
	linkedDrOpts.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
	linkedResolver := submodule.NewDirectoryResolver(linkedDrOpts)

	foreignHandle, err := linkedResolver.ResolveSubmodule(ctx, submodule.ResolveRequest{
		Name:                "sub",
		HasDeclaration:      true,
		Path:                "sub",
		ForWrite:            true,
		SubmodulePathConfig: true,
		ConfiguredMapping:   opt.Of(filepath.ToSlash(clonedGitDir)),
	})
	if err != nil {
		t.Fatalf("linkedResolver.ResolveSubmodule: %v", err)
	}
	if err := foreignHandle.CheckForeign(ctx); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("CheckForeign on main-view-owned submodule repo = %v, want ErrLifecycleRefused", err)
	}

	// 7. Default mapping selection (`SelectDefaultGitDirMapping`) & case-fold sibling conflict (`REQ-submodule-gitdir-default`, `REQ-submodule-gitdir-case-selection`).
	if err := os.MkdirAll(filepath.Join(parent.GitDir, "modules", "Mixed"), 0o755); err != nil {
		t.Fatal(err)
	}
	leaf, mapping, _, err := parent.Resolver.SelectDefaultGitDirMapping(
		ctx,
		"mixed",
		object.SHA1,
		map[string]string{"sub": ".git/modules/sub"},
		true,
	)
	if err != nil {
		t.Fatalf("SelectDefaultGitDirMapping(case conflict): %v", err)
	}
	if leaf == "mixed" || mapping != ".git/modules/"+leaf {
		t.Fatalf("expected case-conflict fallback suffix, got leaf=%q mapping=%q", leaf, mapping)
	}
}

func TestSelectDefaultGitDirMappingProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-gitdir-default",
		"REQ-submodule-gitdir-validation",
	)

	root := t.TempDir()
	parent := newOnDiskRepoFixture(t, filepath.Join(root, "prop-parent"), object.SHA1)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		name := rapid.SampledFrom([]string{
			"alpha",
			"nested/sub",
			"UpperSub",
			"with space",
			"a/b/c",
		}).Draw(rt, "subName")

		_, mapping, _, err := parent.Resolver.SelectDefaultGitDirMapping(ctx, name, object.SHA1, nil, false)
		if err != nil {
			rt.Fatalf("SelectDefaultGitDirMapping(%q): %v", name, err)
		}
		if vErr := rulesub.ValidateConfiguredGitDir(name, "submodule."+name+".gitdir", mapping); vErr != nil {
			rt.Fatalf("selected mapping %q failed ValidateConfiguredGitDir: %v", mapping, vErr)
		}
	})
}

func TestTransportClonerSchemePolicyReferencePolicyAnnotatedTagHeadDissociateAndClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()

	// Create local upstream child repo whose HEAD points directly at an annotated tag!
	upFix := newOnDiskRepoFixture(t, filepath.Join(root, "up-child"), object.SHA1)
	cChild := writeRepoFileAndCommit(t, upFix, "child.txt", "tagged-child\n", "c1\n")
	tagObj, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  cChild,
		Name:    "v1.0",
		Tagger:  opt.Of(testAuthor()),
		Message: object.NewStringContent("release tag\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := upFix.Repo.Objects().Persist(ctx, tagObj); err != nil {
		t.Fatal(err)
	}
	if _, err := upFix.Repo.RawReferences().Update(reference.WithAllowCheckedOut(ctx), reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/tags/v1.0"), Old: reference.ExpectAny(), New: reference.SetDirect(tagObj.ID())},
			{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetDirect(tagObj.ID()), NoDeref: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(upFix.Repo)

	parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
	writeRepoFileAndCommit(t, parent, "README.md", "super\n", "init\n")

	// 1. Default TransportClonerOptions (DefaultGitSchemePolicy, UserInitiated=false) MUST deny local submodule URLs AND local ReferenceRepos!
	strictClOpts := submodule.DefaultTransportClonerOptions()
	strictClOpts.Dial.URLPolicy = urlpolicy.AllowAll()
	strictClOpts.ChildConfig = submodule.ChildConfigOpenerFunc(func(commonDir, gitDir string) submodule.ConfigReader {
		return parent.CfgStore.OpenChildStore(commonDir, gitDir)
	})
	strictClOpts.Committer = testAuthor()
	strictTgt := parent.Target.
		WithCloner(submodule.NewTransportCloner(strictClOpts)).
		WithSchemePolicy(nil)

	addDeny := submodule.DefaultAddOptions()
	addDeny.URL = filepath.Join(root, "up-child")
	addDeny.Path = "denied-sub"
	if _, err := submodule.Add(ctx, strictTgt, addDeny); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("Add(local URL under DefaultGitSchemePolicy) = %v, want ErrCarrierFailure", err)
	}

	addRefDeny := submodule.DefaultAddOptions()
	addRefDeny.URL = "https://git.example/child.git"
	addRefDeny.Path = "denied-ref-sub"
	addRefDeny.ReferenceRepos = []string{filepath.Join(root, "up-child")}
	if _, err := submodule.Add(ctx, strictTgt, addRefDeny); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("Add(local ReferenceRepos under DefaultGitSchemePolicy) = %v, want ErrCarrierFailure", err)
	}

	// 2. With Target.WithURLPolicy (while TransportClonerOptions.Dial.URLPolicy == nil) and SchemePolicy permitting local repositories:
	//    - CloneRequest propagates Target.WithURLPolicy into NewTransportCloner without failing with "no URL policy configured"
	//    - ReferenceRepos are checked against caller Origin (not OriginSubmodule)
	//    - annotated-tag HEAD peels to cChild.ID(), Dissociate imports objects with post-HEAD root-closure verification, and gitdir.Close releases all handles!
	refOnlyDir := filepath.Join(root, "ref-only-store")
	refOnlyFix := newOnDiskRepoFixture(t, refOnlyDir, object.SHA1)
	_ = refOnlyFix.Repo.Objects().Persist(ctx, cChild)
	_ = gitdir.Close(refOnlyFix.Repo)

	nilURLPolClOpts := submodule.DefaultTransportClonerOptions()
	nilURLPolClOpts.Dial.SchemePolicy = transport.SchemePolicyFunc(func(transport.SchemeCheckRequest) bool { return true })
	nilURLPolClOpts.ChildConfig = submodule.ChildConfigOpenerFunc(func(commonDir, gitDir string) submodule.ConfigReader {
		return parent.CfgStore.OpenChildStore(commonDir, gitDir)
	})
	nilURLPolClOpts.Committer = testAuthor()
	selectivePol := urlpolicy.PolicyFunc(func(_ context.Context, req urlpolicy.URLCheckRequest) error {
		if req.Origin.Kind == urlpolicy.OriginSubmodule && req.Target == refOnlyDir {
			return &urlpolicy.URLRefusedError{Target: req.Target, Origin: req.Origin, Reason: "reference repo must not carry OriginSubmodule"}
		}
		return nil
	})
	polTgt := parent.Target.
		WithCloner(submodule.NewTransportCloner(nilURLPolClOpts)).
		WithURLPolicy(selectivePol)

	addOK := submodule.DefaultAddOptions()
	addOK.URL = filepath.Join(root, "up-child")
	addOK.Path = "sub-tag"
	addOK.ReferenceRepos = []string{refOnlyDir}
	addOK.Dissociate = true
	addRes, err := submodule.Add(ctx, polTgt, addOK)
	if err != nil {
		t.Fatalf("Add(Target.WithURLPolicy + ReferenceRepos + annotated-tag HEAD + Dissociate): %v", err)
	}
	if addRes.CommitID != cChild.ID() {
		t.Fatalf("Add CommitID = %s, want peeled commit %s (not tag %s)", addRes.CommitID, cChild.ID(), tagObj.ID())
	}
	// Remove upstream reference repo completely; dissociated child must still read cChild and close/remove cleanly!
	if err := os.RemoveAll(filepath.Join(root, "up-child")); err != nil {
		t.Fatalf("RemoveAll(up-child): %v", err)
	}
	if _, err := submodule.Status(ctx, parent.Target, submodule.DefaultStatusOptions()); err != nil {
		t.Fatalf("Status after dissociate + upstream removal: %v", err)
	}
	_ = gitdir.Close(parent.Repo)
	if err := os.RemoveAll(parent.Dir); err != nil {
		t.Fatalf("RemoveAll(parent.Dir) after gitdir.Close: %v", err)
	}
}
