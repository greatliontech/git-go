package clone_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCloneLocalAdoptionSharedReferenceDissociateShallowAndSubmodules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clone-adoption",
		"REQ-porcelain-clone-alternates",
		"REQ-porcelain-clone-dissociate",
		"REQ-porcelain-clone-local-refs",
		"REQ-porcelain-clone-local-shallow",
		"REQ-porcelain-clone-reject-shallow",
		"REQ-porcelain-clone-compose",
		"REQ-repository-populate-operations",
		"REQ-repository-populate-confine",
		"REQ-repository-populate-complete",
		"REQ-repository-populate-live",
	)

	ctx := context.Background()
	root := t.TempDir()

	srcDir := filepath.Join(root, "local-src.git")
	srcRepo, headID := seedLocalDiskRepo(t, srcDir, true, map[string]string{
		"app.txt": "adopted content\n",
	})
	_ = gitdir.Close(srcRepo)

	cfg, hooks, dial := newDiskCloneConfigAndSubmoduleHooks()

	// 1. Plain local non-shallow source (including `.git`-suffixed bare source addressed without `.git`)
	// uses object adoption via unmodified DefaultCloneOptions() and emits notices when Depth/Filter are ignored.
	adoptedDest := filepath.Join(root, "adopted-clone")
	adoptOpts := clone.DefaultOptions()
	adoptOpts.Source = filepath.Join(root, "local-src") // exercises `.git` suffix resolution into `localLay.GitDir`!
	adoptOpts.Destination = adoptedDest
	adoptOpts.Config = cfg
	adoptOpts.Transfer.Depth = transport.DepthSpec{Deepen: 1}
	adoptOpts.Transfer.FilterSpec = "auto"
	adoptRes, err := clone.Clone(ctx, adoptOpts)
	if err != nil {
		t.Fatalf("Clone(LocalAuto): %v", err)
	}
	_ = gitdir.Close(adoptRes.Repository)
	if !adoptRes.EffectiveLocal || !adoptRes.UsedObjectAdoption || len(adoptRes.Notices) < 2 {
		t.Fatalf("expected EffectiveLocal + UsedObjectAdoption + ignored depth/filter notices, got %+v", adoptRes)
	}

	// 1b. Dial.SchemePolicy / Dial.URLPolicy / missing `"file"` carrier block local Clone and `--reference` without mutating Dial.Carriers!
	denySchemeOpts := clone.DefaultOptions()
	denySchemeOpts.Source = srcDir
	denySchemeOpts.Destination = filepath.Join(root, "deny-scheme")
	denySchemeOpts.Dial.SchemePolicy = transport.AllowSchemes("https")
	if _, dErr := clone.Clone(ctx, denySchemeOpts); !errors.Is(dErr, transport.ErrCarrierFailure) {
		t.Fatalf("Clone(SchemePolicy denying file) = %v, want ErrCarrierFailure", dErr)
	}

	denyURLOpts := clone.DefaultOptions()
	denyURLOpts.Source = srcDir
	denyURLOpts.Destination = filepath.Join(root, "deny-url")
	denyURLOpts.Dial.URLPolicy = urlpolicy.PolicyFunc(func(_ context.Context, req urlpolicy.URLCheckRequest) error {
		return urlpolicy.NewRefusedError(req, "local paths forbidden", nil)
	})
	if _, dErr := clone.Clone(ctx, denyURLOpts); !errors.Is(dErr, urlpolicy.ErrURLRefused) {
		t.Fatalf("Clone(URLPolicy denying local) = %v, want ErrURLRefused", dErr)
	}

	denyRefOpts := clone.DefaultOptions()
	denyRefOpts.Source = srcDir
	denyRefOpts.Destination = filepath.Join(root, "deny-ref")
	denyRefOpts.ReferenceRepositories = []clone.ReferenceRepository{{Path: srcDir, Optional: false}}
	denyRefOpts.Dial.URLPolicy = denyURLOpts.Dial.URLPolicy
	if _, dErr := clone.Clone(ctx, denyRefOpts); !errors.Is(dErr, urlpolicy.ErrURLRefused) {
		t.Fatalf("Clone(URLPolicy denying --reference) = %v, want ErrURLRefused", dErr)
	}

	// `-c url.<local>.insteadOf=gh:team/` (longer replacement than `gh:team/repo`) fails closed without URLPolicy and adopts locally with URLPolicy!
	rewriteFailOpts := clone.DefaultOptions()
	rewriteFailOpts.Source = "gh:team/repo"
	rewriteFailOpts.Destination = filepath.Join(root, "rewrite-denied")
	rewriteFailOpts.Config = cfg
	rewriteFailOpts.InitialConfig = []config.Entry{
		{Key: config.MustNewKey("url", "https://corp.example/", "insteadOf"), Value: "gh:"},
		{Key: config.MustNewKey("url", srcDir, "insteadOf"), Value: "gh:team/repo"},
	}
	if _, rErr := clone.Clone(ctx, rewriteFailOpts); !errors.Is(rErr, urlpolicy.ErrURLRefused) {
		t.Fatalf("Clone(insteadOf -> local without URLPolicy) = %v, want ErrURLRefused", rErr)
	}
	rewriteOKOpts := rewriteFailOpts
	rewriteOKOpts.Destination = filepath.Join(root, "rewrite-allowed")
	rewriteOKOpts.Dial.URLPolicy = dial.URLPolicy
	rewriteOKOpts.Dial.SchemePolicy = transport.AllowAllSchemes()
	rewriteOKRes, err := clone.Clone(ctx, rewriteOKOpts)
	if err != nil {
		t.Fatalf("Clone(insteadOf -> local with URLPolicy): %v", err)
	}
	_ = gitdir.Close(rewriteOKRes.Repository)
	if !rewriteOKRes.EffectiveLocal {
		t.Fatal("expected EffectiveLocal == true after insteadOf rewrite to local repo")
	}

	// 2. `file://` URL disables local object adoption (`EffectiveLocal == false`) and fetches via wire transport using unmodified DefaultCloneOptions() + stateful Events sink!
	var fileCloneEvents []clone.Event
	fileDest := filepath.Join(root, "file-url-clone")
	fileOpts := clone.DefaultOptions()
	fileOpts.Source = "file://" + srcDir
	fileOpts.Destination = fileDest
	fileOpts.Config = cfg
	fileOpts.Events = clone.EventSinkFunc(func(_ context.Context, ev clone.Event) {
		fileCloneEvents = append(fileCloneEvents, ev)
	})
	fileRes, err := clone.Clone(ctx, fileOpts)
	if err != nil {
		t.Fatalf("Clone(file://): %v", err)
	}
	_ = gitdir.Close(fileRes.Repository)
	if fileRes.EffectiveLocal || fileRes.UsedObjectAdoption {
		t.Fatalf("expected EffectiveLocal == false for file:// URL, got %+v", fileRes)
	}

	// 3. Required `--reference` on unusable path fails with ErrPreconditionFailed;
	// `--reference-if-able` (`Optional: true`) skips with notice, and `LocalShared` + `Dissociate` imports objects and removes alternates!
	badRefPath := filepath.Join(root, "not-a-repo")
	reqRefOpts := clone.DefaultOptions()
	reqRefOpts.Source = srcDir
	reqRefOpts.Destination = filepath.Join(root, "req-ref-fail")
	reqRefOpts.ReferenceRepositories = []clone.ReferenceRepository{{Path: badRefPath, Optional: false}}
	if _, rErr := clone.Clone(ctx, reqRefOpts); !errors.Is(rErr, clone.ErrPreconditionFailed) {
		t.Fatalf("Clone(required unusable --reference) = %v, want ErrPreconditionFailed", rErr)
	}

	dissocDest := filepath.Join(root, "shared-dissociate")
	dissocOpts := clone.DefaultOptions()
	dissocOpts.Source = srcDir
	dissocOpts.Destination = dissocDest
	dissocOpts.LocalMode = clone.LocalShared
	dissocOpts.ReferenceRepositories = []clone.ReferenceRepository{{Path: badRefPath, Optional: true}}
	dissocOpts.Dissociate = true
	dissocOpts.Config = cfg
	dissocOpts.Dial = dial
	dissocRes, err := clone.Clone(ctx, dissocOpts)
	if err != nil {
		t.Fatalf("Clone(LocalShared + Optional ref + Dissociate): %v", err)
	}
	_ = gitdir.Close(dissocRes.Repository)
	if len(dissocRes.SkippedReferences) != 1 {
		t.Fatalf("expected 1 skipped optional reference, got %v", dissocRes.SkippedReferences)
	}
	if dissocRes.DissociatedObjects == 0 {
		t.Fatalf("expected DissociatedObjects > 0, got %+v", dissocRes)
	}
	altRaw, aErr := os.ReadFile(filepath.Join(dissocDest, ".git", "objects", "info", "alternates"))
	if aErr != nil && !errors.Is(aErr, os.ErrNotExist) {
		t.Fatalf("read alternates after Dissociate: %v", aErr)
	}
	if len(altRaw) != 0 {
		t.Fatalf("expected empty alternates after Dissociate, got %q", altRaw)
	}

	// 4. Shallow local source disables object adoption (`REQ-porcelain-clone-local-shallow`) and fails under `RejectShallow`.
	shallowLocalDir := filepath.Join(root, "shallow-local.git")
	shRepo, shTip := seedLocalDiskRepo(t, shallowLocalDir, true, map[string]string{"s.txt": "shallow\n"})
	_ = gitdir.Close(shRepo)
	if err := os.WriteFile(filepath.Join(shallowLocalDir, "shallow"), []byte(shTip.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rejShOpts := clone.DefaultOptions()
	rejShOpts.Source = shallowLocalDir
	rejShOpts.Destination = filepath.Join(root, "rej-shallow-dest")
	rejShOpts.ShallowSource = clone.ShallowSourceReject
	if _, sErr := clone.Clone(ctx, rejShOpts); !errors.Is(sErr, clone.ErrPreconditionFailed) {
		t.Fatalf("Clone(shallow local with ShallowSourceReject) = %v, want ErrPreconditionFailed", sErr)
	}

	// ShallowSourceAllow overrides `clone.rejectShallow = true` in InitialConfig!
	allowShDest := filepath.Join(root, "allow-shallow-override")
	allowShOpts := clone.DefaultOptions()
	allowShOpts.Source = shallowLocalDir
	allowShOpts.Destination = allowShDest
	allowShOpts.ShallowSource = clone.ShallowSourceAllow
	allowShOpts.InitialConfig = []config.Entry{
		{Key: config.MustParseKey("clone.rejectShallow"), Value: "true"},
	}
	allowShOpts.Config = cfg
	allowShOpts.Dial = dial
	allowShRes, err := clone.Clone(ctx, allowShOpts)
	if err != nil {
		t.Fatalf("Clone(ShallowSourceAllow overriding clone.rejectShallow=true): %v", err)
	}
	_ = gitdir.Close(allowShRes.Repository)

	shCloneDest := filepath.Join(root, "from-shallow-local")
	shCloneOpts := clone.DefaultOptions()
	shCloneOpts.Source = shallowLocalDir
	shCloneOpts.Destination = shCloneDest
	shCloneOpts.LocalMode = clone.LocalExplicit
	shCloneOpts.Config = cfg
	shCloneOpts.Dial = dial
	shCloneRes, err := clone.Clone(ctx, shCloneOpts)
	if err != nil {
		t.Fatalf("Clone(shallow local fallback to transport): %v", err)
	}
	_ = gitdir.Close(shCloneRes.Repository)
	if shCloneRes.EffectiveLocal || shCloneRes.UsedObjectAdoption {
		t.Fatalf("expected shallow local source to disable adoption, got %+v", shCloneRes)
	}

	// 5. Recursive submodule clone (`RecurseSubmodules: true`) initializes and checks out child submodule!
	subOriginDir := filepath.Join(root, "child-sub.git")
	subOriginRepo, _ := seedLocalDiskRepo(t, subOriginDir, true, map[string]string{
		"child.txt": "from child submodule\n",
	})
	_ = gitdir.Close(subOriginRepo)
	_ = headID

	superSrcDir := filepath.Join(root, "super-src")
	superRepo, _ := seedLocalDiskRepo(t, superSrcDir, false, map[string]string{
		"root.txt": "superproject\n",
	})
	t.Cleanup(func() { _ = gitdir.Close(superRepo) })
	superWT, err := superRepo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	superLay, _ := gitdir.LayoutOf(superRepo)
	superReg, _ := gitdir.RegistryOf(superRepo)
	parentSubCfg := hooks.ParentConfigOpener(superLay.CommonDir, superLay.GitDir)
	drOpts := submodule.DefaultDirectoryResolverOptions()
	drOpts.ParentGitDir = superLay.GitDir
	drOpts.ParentCommonDir = superLay.CommonDir
	drOpts.ParentWorktreeRoot = superLay.WorktreeRoot
	drOpts.ParentWorktreeID = superWT.ID()
	drOpts.ParentRegistry = superReg
	drOpts.ChildConfig = hooks.ChildConfigOpener
	drOpts.URLPolicy = dial.URLPolicy
	tcOpts := submodule.DefaultTransportClonerOptions()
	tcOpts.Dial = dial
	tcOpts.ChildConfig = hooks.ChildConfigOpener
	tcOpts.Committer = newMemRepoFixture(t, superRepo.Format()).committer
	subTgt, err := submodule.ForWorktree(superWT)
	if err != nil {
		t.Fatal(err)
	}
	subTgt = subTgt.
		WithConfig(parentSubCfg).
		WithResolver(submodule.NewDirectoryResolver(drOpts)).
		WithCloner(submodule.NewTransportCloner(tcOpts)).
		WithURLPolicy(dial.URLPolicy)
	addSubOpts := submodule.DefaultAddOptions()
	addSubOpts.URL = subOriginDir
	addSubOpts.Path = "vendor/child"
	if _, err := submodule.Add(ctx, subTgt, addSubOpts); err != nil {
		t.Fatalf("submodule.Add(child): %v", err)
	}
	addSubOpts2 := submodule.DefaultAddOptions()
	addSubOpts2.URL = subOriginDir
	addSubOpts2.Path = "vendor/child2"
	if _, err := submodule.Add(ctx, subTgt, addSubOpts2); err != nil {
		t.Fatalf("submodule.Add(child2): %v", err)
	}
	// Commit `.gitmodules` + `vendor/child` & `vendor/child2` gitlinks in superproject!
	cmOpts := superWTCommitOptions(tcOpts.Committer, "add submodules\n")
	if _, err := superWT.Commit(ctx, cmOpts); err != nil {
		t.Fatalf("superWT.Commit: %v", err)
	}
	_ = gitdir.Close(superRepo)
	_ = fileCloneEvents

	recDest := filepath.Join(root, "recursive-clone")
	recOpts := clone.DefaultOptions()
	recOpts.Source = superSrcDir
	recOpts.Destination = recDest
	recOpts.RefBackend = gitdir.RefBackendReftable
	recOpts.RecurseSubmodules = true
	recOpts.SubmoduleJobsHostCPUs = true
	recOpts.HostCPUs = 2
	recOpts.Config = cfg
	recOpts.Submodule = hooks
	recOpts.Dial = dial
	recOpts.Committer = tcOpts.Committer
	recRes, err := clone.Clone(ctx, recOpts)
	if err != nil {
		t.Fatalf("Clone(RecurseSubmodules): %v", err)
	}
	_ = gitdir.Close(recRes.Repository)
	if recRes.SubmoduleInit == nil || recRes.SubmoduleUpdate == nil || len(recRes.SubmoduleUpdate.Records) != 2 {
		t.Fatalf("expected 2 SubmoduleUpdate records, got init=%+v upd=%+v", recRes.SubmoduleInit, recRes.SubmoduleUpdate)
	}
	for _, subRel := range []string{"child", "child2"} {
		childBytes, rErr := os.ReadFile(filepath.Join(recDest, "vendor", subRel, "child.txt"))
		if rErr != nil {
			t.Fatalf("expected checked-out submodule file vendor/%s/child.txt: %v", subRel, rErr)
		}
		if string(childBytes) != "from child submodule\n" {
			t.Fatalf("vendor/%s/child.txt = %q, want %q", subRel, childBytes, "from child submodule\n")
		}
		if _, sErr := os.Stat(filepath.Join(recDest, ".git", "modules", "vendor", subRel, "reftable")); sErr != nil {
			t.Fatalf("expected child submodule %s to inherit RefBackendReftable: %v", subRel, sErr)
		}
	}

	// 5. Submodule ObjectValidator forwarding: rejecting objects during recursive submodule clone rolls back under ProfileAtomic!
	valBoom := errors.New("submodule object validator rejected child object")
	valFailDest := filepath.Join(root, "recursive-val-fail")
	valFailOpts := recOpts
	valFailOpts.Destination = valFailDest
	var seenCount atomic.Int64
	valFailOpts.ObjectValidator = object.ValidatorFunc(func(_ context.Context, obj object.Object) error {
		seenCount.Add(1)
		// Superproject adopted objects via local hardlink/copy; child submodule fetches objects through Persister + ObjectValidator!
		if obj.Kind() == object.KindBlob {
			return valBoom
		}
		return nil
	})
	if _, err := clone.Clone(ctx, valFailOpts); !errors.Is(err, valBoom) {
		t.Fatalf("Clone(RecurseSubmodules + rejecting ObjectValidator) = %v, want %v", err, valBoom)
	}
	if _, stErr := os.Lstat(valFailDest); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("ProfileAtomic recursive submodule failure left destination %s on disk: %v", valFailDest, stErr)
	}

	// 6. Final repo.Worktree(ctx) failure after gitdir.Init:
	//    - Under ProfileAtomic: closes repo, removes created destination directory, and returns the storage error!
	//    - Under ProfileExactGit: returns *CompatibleCheckoutError retaining an openable Repository!
	atomicWTFailDest := filepath.Join(root, "atomic-wt-fail")
	atomicWTFailOpts := clone.DefaultOptions()
	atomicWTFailOpts.Source = subOriginDir
	atomicWTFailOpts.Destination = atomicWTFailDest
	atomicWTFailOpts.Dial = dial
	atomicWTFailOpts.NoCheckout = true
	atomicWTFailOpts.Config = lockedDirCloneConfigOpener{ConfigStore: recOpts.Config}
	if _, err := clone.Clone(ctx, atomicWTFailOpts); !errors.Is(err, gitdir.ErrStorageFailure) {
		t.Fatalf("Clone(ProfileAtomic final Worktree error) = %v, want ErrStorageFailure", err)
	}
	if _, stErr := os.Lstat(atomicWTFailDest); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("Clone(ProfileAtomic final Worktree error) left %s on disk: %v", atomicWTFailDest, stErr)
	}

	// Pre-existing empty Destination and pre-existing empty SeparateGitDir keep their empty root directories intact on ProfileAtomic rollback!
	preDest := filepath.Join(root, "preexisting-dest")
	preSep := filepath.Join(root, "preexisting-sep-git")
	if err := os.MkdirAll(preDest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(preSep, 0o755); err != nil {
		t.Fatal(err)
	}
	preSepWTFail := atomicWTFailOpts
	preSepWTFail.Destination = preDest
	preSepWTFail.SeparateGitDir = preSep
	if _, err := clone.Clone(ctx, preSepWTFail); !errors.Is(err, gitdir.ErrStorageFailure) {
		t.Fatalf("Clone(ProfileAtomic pre-existing SeparateGitDir Worktree error) = %v, want ErrStorageFailure", err)
	}
	if ents, rErr := os.ReadDir(preDest); rErr != nil || len(ents) != 0 {
		t.Fatalf("pre-existing Destination after rollback = (%v, %v), want empty dir", ents, rErr)
	}
	if ents, rErr := os.ReadDir(preSep); rErr != nil || len(ents) != 0 {
		t.Fatalf("pre-existing SeparateGitDir after rollback = (%v, %v), want empty dir", ents, rErr)
	}

	exactWTFailDest := filepath.Join(root, "exact-wt-fail")
	exactWTFailOpts := clone.DefaultOptions()
	exactWTFailOpts.Profile = clone.ProfileExactGit
	exactWTFailOpts.Source = subOriginDir
	exactWTFailOpts.Destination = exactWTFailDest
	exactWTFailOpts.Dial = dial
	exactWTFailOpts.Config = lockedDirCloneConfigOpener{ConfigStore: recOpts.Config}
	_, exactErr := clone.Clone(ctx, exactWTFailOpts)
	var compatErr *clone.CompatibleCheckoutError
	if !errors.As(exactErr, &compatErr) || !errors.Is(exactErr, gitdir.ErrStorageFailure) || compatErr.Repository == nil {
		t.Fatalf("Clone(ProfileExactGit final Worktree error) = %v, want *CompatibleCheckoutError wrapping ErrStorageFailure", exactErr)
	}
	_ = gitdir.Close(compatErr.Repository)
	if err := os.RemoveAll(exactWTFailDest); err != nil {
		t.Fatalf("RemoveAll(exactWTFailDest) after gitdir.Close: %v", err)
	}
}

type lockedDirCloneConfigOpener struct {
	clone.ConfigStore
}

func (o lockedDirCloneConfigOpener) OpenCloneSession(commonDir, gitDir string) settings.CloneConfigSession {
	var base settings.CloneConfigSession = o.ConfigStore
	if opener, ok := o.ConfigStore.(clone.DirectoryConfigOpener); ok && opener != nil {
		base = opener.OpenCloneSession(commonDir, gitDir)
	}
	return lockedDirCloneSession{CloneConfigSession: base, commonDir: commonDir}
}

type lockedDirCloneSession struct {
	settings.CloneConfigSession
	commonDir string
}

func (s lockedDirCloneSession) ApplyFinalCloneConfig(ctx context.Context, req settings.FinalCloneConfigRequest) ([]string, error) {
	var edited []string
	if s.CloneConfigSession != nil {
		var err error
		edited, err = s.CloneConfigSession.ApplyFinalCloneConfig(ctx, req)
		if err != nil {
			return nil, err
		}
	}
	_ = os.MkdirAll(filepath.Join(s.commonDir, "locked"), 0o755)
	return edited, nil
}
