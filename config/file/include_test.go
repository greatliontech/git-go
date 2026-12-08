package file_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestFileIncludeLoaderAndBoundaryAuthorizers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-include-boundary",
		"REQ-config-include-skip",
		"REQ-config-include-report",
		"REQ-config-include-read-failure",
		"REQ-config-like-git-includes",
		"REQ-config-isolated-profile",
	)

	base := t.TempDir()
	repoGitDir := filepath.Join(base, "repo", ".git")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(repoGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	insideInc := writeTempConfigFile(t, repoGitDir, "inc.cfg", "[user]\n\tname = Inside\n")
	outsideInc := writeTempConfigFile(t, outsideDir, "secret.cfg", "[user]\n\tname = Outside\n")

	// Symlink inside repoGitDir pointing to outsideInc, and dangling symlink
	// inside repoGitDir pointing to a non-existent file in outsideDir.
	escapeLink := filepath.Join(repoGitDir, "escape.cfg")
	if err := os.Symlink(outsideInc, escapeLink); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	danglingEscapeLink := filepath.Join(repoGitDir, "dangling-escape.cfg")
	if err := os.Symlink(filepath.Join(outsideDir, "nonexistent.cfg"), danglingEscapeLink); err != nil {
		t.Fatalf("Symlink dangling: %v", err)
	}

	mainOrigin := config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  filepath.ToSlash(filepath.Join(repoGitDir, "config")),
	}
	mainRaw := []byte("[include]\n\tpath = inc.cfg\n\tpath = escape.cfg\n\tpath = dangling-escape.cfg\n\tpath = missing.cfg\n\tpath = " + filepath.ToSlash(outsideInc) + "\n")
	mainSrc, err := config.Parse(mainRaw, mainOrigin)
	if err != nil {
		t.Fatalf("config.Parse mainRaw: %v", err)
	}

	// 1. Root-confined authorizer (AllowRoots):
	//    - inc.cfg is permitted and read.
	//    - escape.cfg resolves via symlink to outsideDir and is skipped with SkipNotPermitted!
	//    - dangling-escape.cfg resolves via symlink to outsideDir/nonexistent.cfg and is skipped with SkipNotPermitted (not SkipMissing)!
	//    - missing.cfg is inside repoGitDir and is skipped with SkipMissing!
	//    - outsideInc is outside repoGitDir and is skipped with SkipNotPermitted!
	isolatedLoader := cfgfile.NewIncludeLoader(cfgfile.AllowRoots(repoGitDir))
	view, err := config.ExpandView(
		context.Background(),
		[]config.Source{mainSrc},
		isolatedLoader,
		config.StandardConditions(config.StandardConditionContext{CompileGlob: wildmatch.Compiler()}),
		config.PathContext{},
	)
	if err != nil {
		t.Fatalf("ExpandView isolated: %v", err)
	}
	userKey := config.MustNewKey("user", "", "name")
	entry, ok, skips, err := view.Get(userKey, config.SelectAllValues())
	if err != nil || !ok || entry.Value != "Inside" {
		t.Fatalf("view.Get(user.name) = (%+v, %v, %v), want Inside", entry, ok, err)
	}
	if len(skips) != 4 {
		t.Fatalf("skips = %+v, want 4 records", skips)
	}
	if skips[0].Reason != config.SkipNotPermitted || skips[0].RequestedPath != "escape.cfg" {
		t.Fatalf("skips[0] (symlink escape) = %+v, want SkipNotPermitted", skips[0])
	}
	if skips[1].Reason != config.SkipNotPermitted || skips[1].RequestedPath != "dangling-escape.cfg" {
		t.Fatalf("skips[1] (dangling symlink escape) = %+v, want SkipNotPermitted", skips[1])
	}
	if skips[2].Reason != config.SkipMissing || skips[2].RequestedPath != "missing.cfg" {
		t.Fatalf("skips[2] (missing) = %+v, want SkipMissing", skips[2])
	}
	if skips[3].Reason != config.SkipNotPermitted {
		t.Fatalf("skips[3] (outside path) = %+v, want SkipNotPermitted", skips[3])
	}

	// 2. Like-git AllowAnyPath authorizer:
	//    - Both inc.cfg and escape.cfg / outsideInc are permitted and read; dangling-escape.cfg and missing.cfg are SkipMissing.
	likeGitLoader := cfgfile.NewIncludeLoader(cfgfile.AllowAnyPath())
	likeGitView, err := config.ExpandView(
		context.Background(),
		[]config.Source{mainSrc},
		likeGitLoader,
		config.StandardConditions(config.StandardConditionContext{CompileGlob: wildmatch.Compiler()}),
		config.PathContext{},
	)
	if err != nil {
		t.Fatalf("ExpandView like-git: %v", err)
	}
	entry, ok, skips, err = likeGitView.Get(userKey, config.SelectAllValues())
	if err != nil || !ok || entry.Value != "Outside" {
		t.Fatalf("likeGitView.Get(user.name) = (%+v, %v, %v), want Outside", entry, ok, err)
	}
	if len(skips) != 2 || skips[0].Reason != config.SkipMissing || skips[1].Reason != config.SkipMissing {
		t.Fatalf("likeGitView skips = %+v, want 2 SkipMissing", skips)
	}

	// 2b. Including os.DevNull (and a symlink to os.DevNull) under AllowAnyPath succeeds with 0 entries.
	nullLink := filepath.Join(outsideDir, "null-inc.cfg")
	hasNullLink := os.Symlink(os.DevNull, nullLink) == nil
	devNullIncRaw := "[include]\n\tpath = " + filepath.ToSlash(os.DevNull) + "\n"
	if hasNullLink {
		devNullIncRaw += "\tpath = " + filepath.ToSlash(nullLink) + "\n"
	}
	devNullSrc, err := config.Parse([]byte(devNullIncRaw), mainOrigin)
	if err != nil {
		t.Fatalf("config.Parse devNullIncRaw: %v", err)
	}
	devNullView, err := config.ExpandView(
		context.Background(),
		[]config.Source{devNullSrc},
		likeGitLoader,
		config.StandardConditions(config.StandardConditionContext{CompileGlob: wildmatch.Compiler()}),
		config.PathContext{},
	)
	if err != nil {
		t.Fatalf("ExpandView(os.DevNull include): %v", err)
	}
	if _, ok, skips, err := devNullView.Get(userKey, config.SelectAllValues()); err != nil || ok || len(skips) != 0 {
		t.Fatalf("devNullView.Get = (ok=%v, skips=%+v, err=%v), want false, 0 skips, nil", ok, skips, err)
	}

	// 3. Permitted include that is a directory (existing but unreadable as config file)
	//    fails with ErrStorageFailure (REQ-config-include-read-failure).
	dirInc := filepath.Join(repoGitDir, "dir-include")
	if err := os.MkdirAll(dirInc, 0o755); err != nil {
		t.Fatal(err)
	}
	dirSrc, err := config.Parse([]byte("[include]\n\tpath = dir-include\n"), mainOrigin)
	if err != nil {
		t.Fatalf("config.Parse dirSrc: %v", err)
	}
	_, err = config.ExpandView(context.Background(), []config.Source{dirSrc}, isolatedLoader, nil, config.PathContext{})
	if !errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("directory include err = %v, want ErrStorageFailure", err)
	}

	// 4. Symlink chain exceeding 40 hops whose final hop escapes AllowRoots MUST fail
	//    closed with ErrStorageFailure (ELOOP) and NEVER let OS open follow the unexpanded
	//    40th symlink outside AllowRoots.
	const chainHops = 41
	prevTarget := outsideInc
	for i := chainHops; i >= 0; i-- {
		hopName := fmt.Sprintf("hop-%d.cfg", i)
		hopPath := filepath.Join(repoGitDir, hopName)
		if err := os.Symlink(prevTarget, hopPath); err != nil {
			t.Fatalf("Symlink(%s -> %s): %v", hopPath, prevTarget, err)
		}
		prevTarget = hopName
	}
	deepChainSrc, err := config.Parse([]byte("[include]\n\tpath = hop-0.cfg\n"), mainOrigin)
	if err != nil {
		t.Fatalf("config.Parse deepChainSrc: %v", err)
	}
	_, err = config.ExpandView(context.Background(), []config.Source{deepChainSrc}, isolatedLoader, nil, config.PathContext{})
	if !errors.Is(err, config.ErrStorageFailure) || !fsio.IsSymlinkLoop(err) {
		t.Fatalf("41-hop symlink escape err = %v, want ErrStorageFailure wrapping symlink loop", err)
	}

	// 5. Symlink cycle inside AllowRoots fails closed with ErrStorageFailure (ELOOP).
	if err := os.Symlink("loop-b.cfg", filepath.Join(repoGitDir, "loop-a.cfg")); err != nil {
		t.Fatalf("Symlink loop-a: %v", err)
	}
	if err := os.Symlink("loop-a.cfg", filepath.Join(repoGitDir, "loop-b.cfg")); err != nil {
		t.Fatalf("Symlink loop-b: %v", err)
	}
	loopSrc, err := config.Parse([]byte("[include]\n\tpath = loop-a.cfg\n"), mainOrigin)
	if err != nil {
		t.Fatalf("config.Parse loopSrc: %v", err)
	}
	_, err = config.ExpandView(context.Background(), []config.Source{loopSrc}, isolatedLoader, nil, config.PathContext{})
	if !errors.Is(err, config.ErrStorageFailure) || !fsio.IsSymlinkLoop(err) {
		t.Fatalf("symlink loop err = %v, want ErrStorageFailure wrapping symlink loop", err)
	}

	// 6. Uncleaned "sublink/../inc.cfg" where sublink -> outsideDir MUST expand
	//    sublink before "..", rejecting the include under AllowRoots(repoGitDir)
	//    with SkipNotPermitted rather than collapsing lexically to repoGitDir/inc.cfg.
	if err := os.Symlink(outsideDir, filepath.Join(repoGitDir, "sublink")); err != nil {
		t.Fatalf("Symlink sublink: %v", err)
	}
	dotDotSrc, err := config.Parse([]byte("[include]\n\tpath = sublink/../inc.cfg\n"), mainOrigin)
	if err != nil {
		t.Fatalf("config.Parse dotDotSrc: %v", err)
	}
	dotDotView, err := config.ExpandView(context.Background(), []config.Source{dotDotSrc}, isolatedLoader, nil, config.PathContext{})
	if err != nil {
		t.Fatalf("ExpandView(sublink/../inc.cfg): %v", err)
	}
	if _, ok, skips, err := dotDotView.Get(userKey, config.SelectAllValues()); err != nil || ok || len(skips) != 1 || skips[0].Reason != config.SkipNotPermitted {
		t.Fatalf("sublink/../inc.cfg under AllowRoots = (ok=%v, skips=%+v, err=%v), want SkipNotPermitted", ok, skips, err)
	}

	// 7. Uncleaned '//' or '/./' inside Origin.Name under AllowRoots(repoGitDir) is permitted.
	uncleanOrigin := config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  filepath.ToSlash(repoGitDir) + "//./config",
	}
	uncleanOriginSrc, err := config.Parse([]byte("[include]\n\tpath = inc.cfg\n"), uncleanOrigin)
	if err != nil {
		t.Fatalf("config.Parse uncleanOriginSrc: %v", err)
	}
	uncleanView, err := config.ExpandView(context.Background(), []config.Source{uncleanOriginSrc}, isolatedLoader, nil, config.PathContext{})
	if err != nil {
		t.Fatalf("ExpandView(uncleanOriginSrc): %v", err)
	}
	if entry, ok, skips, err := uncleanView.Get(userKey, config.SelectAllValues()); err != nil || !ok || entry.Value != "Inside" || len(skips) != 0 {
		t.Fatalf("uncleanOriginSrc under AllowRoots = (entry=%+v, ok=%v, skips=%+v, err=%v), want Inside with 0 skips", entry, ok, skips, err)
	}

	_ = insideInc
}

func TestAllowRepoDirs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-include-boundary",
		"REQ-config-isolated-profile",
	)

	ctx := context.Background()
	root := t.TempDir()
	commonDir := filepath.Join(root, "repo", ".git")
	wtGitDir := filepath.Join(commonDir, "worktrees", "wt1")
	separateWtGitDir := filepath.Join(root, "linked-gitdir")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{commonDir, wtGitDir, separateWtGitDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}

	from := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: filepath.Join(commonDir, "config")}

	// Linked worktree with distinct GitDir and CommonDir permits both and denies outsideDir.
	auth := cfgfile.AllowRepoDirs(separateWtGitDir, commonDir)
	if ok, _, err := auth.AuthorizeInclude(ctx, from, "wt.cfg", filepath.Join(separateWtGitDir, "wt.cfg")); err != nil || !ok {
		t.Fatalf("AuthorizeInclude(separateWtGitDir) = (%v, %v), want permitted", ok, err)
	}
	if ok, _, err := auth.AuthorizeInclude(ctx, from, "common.cfg", filepath.Join(commonDir, "common.cfg")); err != nil || !ok {
		t.Fatalf("AuthorizeInclude(commonDir) = (%v, %v), want permitted", ok, err)
	}
	if ok, _, err := auth.AuthorizeInclude(ctx, from, "out.cfg", filepath.Join(outsideDir, "out.cfg")); err != nil || ok {
		t.Fatalf("AuthorizeInclude(outsideDir) = (%v, %v), want denied", ok, err)
	}

	// Main worktree where gitDir == commonDir deduplicates cleanly.
	sameAuth := cfgfile.AllowRepoDirs(commonDir, commonDir)
	if ok, _, err := sameAuth.AuthorizeInclude(ctx, from, "wt.cfg", filepath.Join(wtGitDir, "wt.cfg")); err != nil || !ok {
		t.Fatalf("AllowRepoDirs(commonDir, commonDir) = (%v, %v), want permitted", ok, err)
	}

	// Single non-empty directory in either parameter permits that root.
	onlyGitAuth := cfgfile.AllowRepoDirs(commonDir, "")
	if ok, _, err := onlyGitAuth.AuthorizeInclude(ctx, from, "c.cfg", filepath.Join(commonDir, "c.cfg")); err != nil || !ok {
		t.Fatalf("AllowRepoDirs(commonDir, \"\") = (%v, %v), want permitted", ok, err)
	}
	onlyCommonAuth := cfgfile.AllowRepoDirs("", commonDir)
	if ok, _, err := onlyCommonAuth.AuthorizeInclude(ctx, from, "c.cfg", filepath.Join(commonDir, "c.cfg")); err != nil || !ok {
		t.Fatalf("AllowRepoDirs(\"\", commonDir) = (%v, %v), want permitted", ok, err)
	}

	// Empty roots deny all includes cleanly without probing.
	emptyAuth := cfgfile.AllowRepoDirs("", "")
	if ok, _, err := emptyAuth.AuthorizeInclude(ctx, from, "wt.cfg", filepath.Join(wtGitDir, "wt.cfg")); err != nil || ok {
		t.Fatalf("AllowRepoDirs(\"\", \"\") = (%v, %v), want denied", ok, err)
	}

	// HostFileReader and TreeHostFileReader also implement HostDirReader (`ReadHostDir`) under confinement!
	certsDir := filepath.Join(commonDir, "certs")
	if err := os.MkdirAll(filepath.Join(certsDir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certsDir, "b.pem"), []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certsDir, "a.pem"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	hostReader := cfgfile.NewHostFileReader(cfgfile.AllowRepoDirs(commonDir, commonDir))
	dirReader, ok := hostReader.(config.HostDirReader)
	if !ok {
		t.Fatal("NewHostFileReader must implement config.HostDirReader")
	}
	names, found, err := dirReader.ReadHostDir(ctx, certsDir)
	if err != nil || !found || !slices.Equal(names, []string{"a.pem", "b.pem"}) {
		t.Fatalf("ReadHostDir(certsDir) = (%v, %v, %v), want ([a.pem b.pem], true, nil)", names, found, err)
	}
	if _, found, err := dirReader.ReadHostDir(ctx, filepath.Join(commonDir, "missing-dir")); err != nil || found {
		t.Fatalf("ReadHostDir(missing) = (%v, %v), want (false, nil)", found, err)
	}
	if _, _, err := dirReader.ReadHostDir(ctx, outsideDir); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("ReadHostDir(outsideDir) = %v, want filetree.ErrOutsideRoot", err)
	}

	memTree := filetree.NewMem(filetree.MemOptions{})
	if err := memTree.AddFile(ctx, "certs/z.pem", []byte("Z"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := memTree.AddFile(ctx, "certs/sub/ignored.pem", []byte("I"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := memTree.AddFile(ctx, "certs/c.pem", []byte("C"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	treeReader := cfgfile.NewTreeHostFileReader(memTree)
	treeDirReader, ok := treeReader.(config.HostDirReader)
	if !ok {
		t.Fatal("NewTreeHostFileReader must implement config.HostDirReader")
	}
	tNames, tFound, err := treeDirReader.ReadHostDir(ctx, "certs")
	if err != nil || !tFound || !slices.Equal(tNames, []string{"c.pem", "z.pem"}) {
		t.Fatalf("TreeHostFileReader.ReadHostDir(certs) = (%v, %v, %v), want ([c.pem z.pem], true, nil)", tNames, tFound, err)
	}
}
