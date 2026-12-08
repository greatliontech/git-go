//go:build gitgo_oracle

package repo_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgrepo "github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func loadOracleRepository(t *testing.T, ctx context.Context, h *testoracle.Harness, repoDir string) *repository.Repository {
	t.Helper()
	objs := newTestObjStore(object.SHA1)
	rawList := h.RunTrimmed(ctx, repoDir, "rev-list", "--objects", "--all")
	for _, line := range strings.Split(rawList, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		hex := fields[0]
		id, err := object.ParseID(object.SHA1, hex)
		if err != nil {
			t.Fatal(err)
		}
		kindStr := h.RunTrimmed(ctx, repoDir, "cat-file", "-t", hex)
		kind, err := object.ParseKind(kindStr)
		if err != nil {
			t.Fatal(err)
		}
		payload := h.Run(ctx, repoDir, "cat-file", kindStr, hex)
		lazy, err := object.NewLazyObject(id, kind, object.NewBytesContent(payload), objs)
		if err != nil {
			t.Fatal(err)
		}
		objs.mu.Lock()
		objs.objs[id] = lazy
		objs.mu.Unlock()
	}
	refs := &testRefStore{
		format: object.SHA1,
		refs:   make(map[reference.Name]reference.Value),
	}
	rawRefs := h.RunTrimmed(ctx, repoDir, "for-each-ref", "--format=%(refname) %(objectname)")
	for _, line := range strings.Split(rawRefs, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		name, err := reference.NewName(fields[0])
		if err != nil {
			t.Fatal(err)
		}
		id, err := object.ParseID(object.SHA1, fields[1])
		if err != nil {
			t.Fatal(err)
		}
		refs.refs[name] = reference.MustDirect(id)
	}
	if symTarget, _, err := h.Execute(ctx, testoracle.RunRequest{Dir: repoDir, Args: []string{"symbolic-ref", "-q", "HEAD"}}); err == nil {
		if targetName, nErr := reference.NewName(strings.TrimSpace(string(symTarget))); nErr == nil {
			refs.refs[reference.MustNewName("HEAD")] = reference.MustSymbolic(targetName)
		}
	}
	repo, err := repository.NewContext(ctx, objs, refs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestApplyConfigOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-config",
		"REQ-patch-apply-whitespace-action",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repo := filepath.Join(t.TempDir(), "cfg-repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)

	cfgRaw := "[apply]\n\twhitespace = strip\n\tignoreWhitespace = change\n[core]\n\twhitespace = tab-in-indent,tabwidth=4\n"
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte(cfgRaw), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("ctx\t\tline\nold\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patchBytes := []byte(
		"diff --git a/f.txt b/f.txt\n" +
			"--- a/f.txt\n" +
			"+++ b/f.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			" ctx  line\n" +
			"-old\n" +
			"+\tnew_indented   \n",
	)
	pFile := filepath.Join(t.TempDir(), "p.patch")
	if err := os.WriteFile(pFile, patchBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Run native `git apply` driven purely by `.git/config` (`strip` + `ignoreWhitespace=change` + `tab-in-indent,tabwidth=4`).
	h.Run(ctx, repo, "apply", pFile)
	gitOut, err := os.ReadFile(filepath.Join(repo, "f.txt"))
	if err != nil {
		t.Fatal(err)
	}

	src, err := config.Parse([]byte(cfgRaw), config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"})
	if err != nil {
		t.Fatal(err)
	}
	view, err := config.NewView(src)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := cfgrepo.TranslatePatchApplyConfig(&view, cfgrepo.DefaultPatchApplyConfigInput())
	if err != nil {
		t.Fatalf("TranslatePatchApplyConfig: %v", err)
	}
	goOut, err := patch.ApplyWireBytes(ctx, patch.FileState{
		Path:    "f.txt",
		Present: true,
		Mode:    object.ModeRegular,
		Content: []byte("ctx\t\tline\nold\n"),
	}, patchBytes, opts)
	if err != nil {
		t.Fatalf("ApplyWireBytes: %v", err)
	}
	if !bytes.Equal(goOut.ResultContent, gitOut) {
		t.Fatalf("translated config apply result = %q, want native Git %q", goOut.ResultContent, gitOut)
	}
}

func TestGrepConfigOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-config",
		"REQ-grep-dialect-selection",
	)
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repo := filepath.Join(t.TempDir(), "grep-cfg-repo")
	h.Run(ctx, filepath.Dir(repo), "init", repo)
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("a+b\naab\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repo, "add", "sample.txt")
	h.Run(ctx, repo, "commit", "-m", "init")

	cfgRaw := "[grep]\n\textendedRegexp = true\n\tpatternType = default\n\tthreads = 2\n"
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte(cfgRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	// Native git with extendedRegexp=true + patternType=default treats "a+b" as ERE (matching "aab").
	gitOut := h.RunTrimmed(ctx, repo, "grep", "-n", "a+b")
	if gitOut != "sample.txt:2:aab" {
		t.Fatalf("unexpected native git grep output: %q", gitOut)
	}

	src, err := config.Parse([]byte(cfgRaw), config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"})
	if err != nil {
		t.Fatal(err)
	}
	view, err := config.NewView(src)
	if err != nil {
		t.Fatal(err)
	}
	gotCfg, err := cfgrepo.TranslateGrepConfig(&view, cfgrepo.DefaultGrepConfigInput())
	if err != nil {
		t.Fatalf("TranslateGrepConfig: %v", err)
	}
	if gotCfg.Dialect != regex.DialectERE || gotCfg.Threads != 2 {
		t.Fatalf("TranslateGrepConfig = %+v, want DialectERE and Threads=2", gotCfg)
	}
}

func TestOracleCustomMergeDriverAndCommentAutoParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-config",
		"REQ-merge-content-command-files",
		"REQ-merge-content-command-placeholders",
		"REQ-merge-content-command-status",
		"REQ-merge-commit-comment",
	)

	_ = testoracle.RequireGit(t)
	ctx := context.Background()
	oracle := testoracle.NewHarness(t)

	repoDir := filepath.Join(t.TempDir(), "repo")
	oracle.Run(ctx, filepath.Dir(repoDir), "init", "--initial-branch=main", repoDir)

	// Configure a custom %O %A %B %L %P %S %X %Y merge driver script and gitattributes rule.
	drvScript := filepath.Join(t.TempDir(), "concatdrv.sh")
	if err := os.WriteFile(drvScript, []byte("#!/bin/sh\nprintf 'DRV(%s,%s):\\n' \"$4\" \"$5\" > \"$2.out\" && cat \"$1\" \"$2\" \"$3\" >> \"$2.out\" && mv \"$2.out\" \"$2\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgAddition := `
[merge "concatdrv"]
	name = Concatenate Base Ours Theirs With Marker Width
	driver = ` + drvScript + ` %O %A %B %L %P %S %X %Y
[core]
	commentChar = auto
`
	cfgPath := filepath.Join(repoDir, ".git", "config")
	origCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append(origCfg, []byte(cfgAddition)...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte("*.custom merge=concatdrv conflict-marker-size=9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "data.custom"), []byte("BASE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oracle.Run(ctx, repoDir, "add", ".gitattributes", "data.custom")
	oracle.Run(ctx, repoDir, "commit", "-m", "base")

	oracle.Run(ctx, repoDir, "checkout", "-b", "side")
	if err := os.WriteFile(filepath.Join(repoDir, "data.custom"), []byte("THEIRS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oracle.Run(ctx, repoDir, "add", "data.custom")
	oracle.Run(ctx, repoDir, "commit", "-m", "theirs")

	oracle.Run(ctx, repoDir, "checkout", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "data.custom"), []byte("OURS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oracle.Run(ctx, repoDir, "add", "data.custom")
	oracle.Run(ctx, repoDir, "commit", "-m", "ours")

	// Run native git merge-tree with the custom driver and compare resulting tree ID!
	wantTreeHex := strings.TrimSpace(string(oracle.Run(ctx, repoDir, "merge-tree", "--write-tree", "main", "side")))
	wantTreeID, err := object.ParseID(object.SHA1, wantTreeHex)
	if err != nil {
		t.Fatal(err)
	}

	rawCfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	parsedCfg, err := config.Parse(rawCfgBytes, config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	cfgView, err := config.NewView(parsedCfg)
	if err != nil {
		t.Fatal(err)
	}

	repo := loadOracleRepository(t, ctx, oracle, repoDir)

	treeBundle, err := cfgrepo.TranslateMergeTreeConfig(&cfgView, repo.Objects(), 0, repo.Format())
	if err != nil {
		t.Fatal(err)
	}
	attrSet, err := attr.NewRuleSet(ctx, attr.Options{
		LocalSources: []attr.Source{
			attr.NewBytesSource(attr.SourceLocal, ".gitattributes", []byte("*.custom merge=concatdrv conflict-marker-size=9\n")),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cmOpts, err := cfgrepo.BuildCommitMergeOptions(treeBundle, cfgrepo.BuildMergeContentOptionsRequest{
		Context:    cfgrepo.AlgorithmContextBasicTree,
		Profile:    mergetext.ProfileTree,
		Attributes: attrSet,
		Authorizer: host.AllowProgramRoles(host.RoleMergeDriver),
		Runner:     host.ExecProgramRunner(),
		WorkingDir: repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	mainVal, err := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	sideVal, err := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/side"))
	if err != nil {
		t.Fatal(err)
	}
	commits, err := merge.LazyCommits(repo.Objects(), mainVal.TargetID(), sideVal.TargetID())
	if err != nil {
		t.Fatal(err)
	}
	gotMerge, err := merge.Commits(ctx, repo.Objects(), commits[0], commits[1], cmOpts)
	if err != nil {
		t.Fatalf("merge.Commits: %v", err)
	}
	if !gotMerge.Clean() || gotMerge.TreeID() != wantTreeID {
		t.Fatalf("custom driver merge tree = %s (clean=%v), want %s", gotMerge.TreeID(), gotMerge.Clean(), wantTreeID)
	}

	// Verify core.commentChar=auto matches native git commit --cleanup=strip!
	commitBundle, err := cfgrepo.TranslateCommitConfig(&cfgView)
	if err != nil {
		t.Fatal(err)
	}
	rawMsg := []byte("# markdown heading\n; semicolon line\n@ kept or comment?\n!bang\n")
	// With `#` and `;` at line starts, auto picks `@`, so `@ kept or comment?` is stripped as a comment while `#` and `;` survive!
	commentPrefix, err := cfgrepo.ResolveCommentPrefix(commitBundle, "", rawMsg)
	if err != nil {
		t.Fatal(err)
	}
	cleaned, err := merge.CleanMessageBytes(rawMsg, merge.CleanupStrip, commentPrefix)
	if err != nil {
		t.Fatal(err)
	}

	msgFile := filepath.Join(t.TempDir(), "msg.txt")
	if err := os.WriteFile(msgFile, rawMsg, 0o644); err != nil {
		t.Fatal(err)
	}
	oracle.Run(ctx, repoDir, "commit", "--allow-empty", "--cleanup=strip", "-F", msgFile)
	wantCommitMsg := oracle.Run(ctx, repoDir, "log", "-1", "--format=%B")
	if !bytes.Equal(bytes.TrimRight(cleaned, "\n"), bytes.TrimRight(wantCommitMsg, "\n")) {
		t.Fatalf("core.commentChar=auto strip mismatch:\ngot:  %q\nwant: %q", cleaned, wantCommitMsg)
	}

	// Verify real external merge strategy (`ours`) succeeds with GitDir == "" and ObjectDirs == nil over repo.Objects()!
	gitBin := testoracle.RequireGit(t)
	execPath := strings.TrimSpace(string(oracle.Run(ctx, repoDir, "--exec-path")))
	oursStrat := cfgrepo.NewExternalStrategy(cfgrepo.ExternalStrategyOptions{
		Name:        "ours",
		Authorizer:  host.AllowProgramRoles(host.RoleMergeStrategy),
		Runner:      host.ExecProgramRunner(),
		ScratchRoot: t.TempDir(),
		Env:         []string{"PATH=" + execPath + string(os.PathListSeparator) + filepath.Dir(gitBin.Binary) + string(os.PathListSeparator) + os.Getenv("PATH")},
	})
	extOpts := merge.DefaultCommitMergeOptions()
	extOpts.Tree.OursLabel = "ours-display-label"
	extRes, err := oursStrat.Merge(ctx, repo.Objects(), merge.StrategyRequest{
		Ours:    commits[0],
		Heads:   []object.Commit{commits[1]},
		Options: extOpts,
	})
	if err != nil || !extRes.Clean() {
		t.Fatalf("oracle external strategy (GitDir==\"\") = (%+v, %v), want clean result", extRes, err)
	}
	oursTree, err := commits[0].Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if extRes.Tree.ID() != oursTree.ID() {
		t.Fatalf("oracle external strategy tree = %s, want ours tree %s", extRes.Tree.ID(), oursTree.ID())
	}
}

func TestTranslateFsckConfigOracleConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-overrides",
		"REQ-integrity-skips",
		"REQ-integrity-skip-config",
		"REQ-integrity-oracle",
	)
	_ = testoracle.RequireGit(t)
	ctx := context.Background()

	oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
		AuthorName:     "Config Fsck Oracle",
		AuthorEmail:    "cfg-fsck@example.com",
		AuthorDate:     "1700000200 +0000",
		CommitterName:  "Config Fsck Oracle",
		CommitterEmail: "cfg-fsck@example.com",
		CommitterDate:  "1700000200 +0000",
	}))

	workDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oracle.Run(ctx, workDir, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(workDir, "longfilename12345.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oracle.Run(ctx, workDir, "add", "longfilename12345.txt")
	oracle.Run(ctx, workDir, "commit", "-m", "c1")
	treeHex := oracle.RunTrimmed(ctx, workDir, "rev-parse", "HEAD^{tree}")

	// 1. Unknown fsck.<msg-id> and fatal demotion fail in both native `git fsck` and `TranslateFsckConfig`.
	for _, badCfg := range []string{"fsck.notARealMsgId=ignore", "fsck.nulInHeader=warn"} {
		_, _, err := oracle.Execute(ctx, testoracle.RunRequest{
			Dir:  workDir,
			Args: []string{"-c", badCfg, "fsck"},
		})
		if err == nil {
			t.Fatalf("expected native git -c %s fsck to fail", badCfg)
		}
		kv := strings.TrimPrefix(badCfg, "fsck.")
		k, v, _ := strings.Cut(kv, "=")
		src, pErr := config.Parse([]byte("[fsck]\n\t"+k+" = "+v+"\n"), config.Origin{Scope: config.ScopeLocal, Name: ".git/config"})
		if pErr != nil {
			t.Fatal(pErr)
		}
		view, _ := config.NewView(src)
		if _, tErr := cfgrepo.TranslateFsckConfig(ctx, &view, cfgrepo.FsckConfigInput{Format: object.SHA1}); tErr == nil {
			t.Fatalf("expected TranslateFsckConfig(%s) to fail", badCfg)
		}
	}

	// 2. fsck.largePathname=error:8 triggers largePathname error, then fsck.skipList suppresses it in both native `git fsck` and `TranslateFsckConfig` + `fsck.CheckRepository`.
	_, stderrNoSkip, errNoSkip := oracle.Execute(ctx, testoracle.RunRequest{
		Dir:  workDir,
		Args: []string{"-c", "fsck.largePathname=error:8", "fsck"},
	})
	if errNoSkip == nil || !strings.Contains(string(stderrNoSkip), "largePathname") {
		t.Fatalf("expected largePathname error from git fsck: err=%v stderr=%s", errNoSkip, stderrNoSkip)
	}

	skipFile := filepath.Join(workDir, "skiplist.txt")
	if err := os.WriteFile(skipFile, []byte("# skip root tree\n"+treeHex+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oracle.Run(ctx, workDir, "-c", "fsck.largePathname=error:8", "-c", "fsck.skipList=skiplist.txt", "fsck")

	osTree, err := filetree.OpenOS(workDir, filetree.OSOptions{Perm: fsio.SharedPerm{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osTree.Close() }()

	repo := loadOracleRepository(t, ctx, oracle, workDir)

	srcNoSkip, _ := config.Parse([]byte("[fsck]\n\tlargePathname = error:8\n"), config.Origin{Scope: config.ScopeLocal, Name: ".git/config"})
	viewNoSkip, _ := config.NewView(srcNoSkip)
	cfgNoSkip, err := cfgrepo.TranslateFsckConfig(ctx, &viewNoSkip, cfgrepo.FsckConfigInput{Format: object.SHA1, HostFiles: cfgfile.NewTreeHostFileReader(osTree)})
	if err != nil {
		t.Fatal(err)
	}
	repNoSkip, err := fsck.CheckRepository(ctx, repo, cfgNoSkip.ApplyTo(fsck.DefaultOptions()))
	if err != nil {
		t.Fatal(err)
	}
	if len(repNoSkip.FindingsFor(objpolicy.CheckLargePathname)) != 1 || !repNoSkip.HasErrors() {
		t.Fatalf("expected largePathname error finding without skipList: %+v", repNoSkip.Findings)
	}

	srcSkip, _ := config.Parse([]byte("[fsck]\n\tlargePathname = error:8\n\tskipList = skiplist.txt\n"), config.Origin{Scope: config.ScopeLocal, Name: ".git/config"})
	viewSkip, _ := config.NewView(srcSkip)
	cfgSkip, err := cfgrepo.TranslateFsckConfig(ctx, &viewSkip, cfgrepo.FsckConfigInput{Format: object.SHA1, HostFiles: cfgfile.NewTreeHostFileReader(osTree)})
	if err != nil {
		t.Fatal(err)
	}
	repSkip, err := fsck.CheckRepository(ctx, repo, cfgSkip.ApplyTo(fsck.DefaultOptions()))
	if err != nil {
		t.Fatal(err)
	}
	if len(repSkip.FindingsFor(objpolicy.CheckLargePathname)) != 0 || len(repSkip.SkippedObjects) != 1 || repSkip.Clean() {
		t.Fatalf("skipList should suppress largePathname while recording SkippedObjects and Clean()=false: %+v", repSkip)
	}
}

func TestOracleEOLAndRoundTripTranslationParity(t *testing.T) {
	stipulate.Covers(t,
		"REQ-content-filter-like-git-options",
		"REQ-content-filter-like-git-safety",
		"REQ-content-filter-like-git-invalid-eol",
		"REQ-content-filter-roundtrip-option",
		"REQ-content-filter-native",
	)

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			h := testoracle.NewHarness(t)
			repoDir := initOracleWorktreeRepo(t, ctx, h, format)

			writeRepoFile(t, repoDir, ".gitattributes", []byte("*.txt text\n*.u16 working-tree-encoding=UTF-16\n"))
			writeRepoFile(t, repoDir, "sample.txt", []byte("line1\nline2\n"))

			// 1. core.autocrlf=true + core.safecrlf=true: git add rejects lone LF on write, whereas git diff succeeds!
			h.Run(ctx, repoDir, "config", "core.autocrlf", "true")
			h.Run(ctx, repoDir, "config", "core.safecrlf", "true")
			h.Run(ctx, repoDir, "config", "core.eol", "bogus-unrecognised")

			_, _, addErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:  repoDir,
				Args: []string{"add", "sample.txt"},
			})
			if addErr == nil {
				t.Fatal("expected git add to fail under core.autocrlf=true + core.safecrlf=true")
			}

			view := loadRepoConfigView(t, repoDir)
			eolCfg, err := cfgrepo.TranslateEOLConfig(view)
			if err != nil {
				t.Fatalf("TranslateEOLConfig: %v", err)
			}
			if eolCfg.EOL != filter.EOLNative {
				t.Fatalf("unrecognised core.eol translated to %v, want EOLNative", eolCfg.EOL)
			}

			objs, idx, ws := snapshotRepoState(t, ctx, h, repoDir, format)
			attrs, err := cfgrepo.AssembleAttrRuleSet(ctx, cfgrepo.AttrAssemblyOptions{
				Profile:   cfgrepo.ProfileIsolated,
				Workspace: ws,
				Index:     idx,
				Objects:   objs,
			})
			if err != nil {
				t.Fatalf("AssembleAttrRuleSet: %v", err)
			}

			writeConv := filter.NewConverter(filter.Options{
				Attrs:  attrs,
				Format: format,
				EOL:    eolCfg.EOLOptionsFor(cfgrepo.SafetyContextWrite, filter.EOLLF, false),
			})
			wStream, wErr := writeConv.ConvertStream(ctx, filter.Request{
				Path:      "sample.txt",
				Direction: worktree.FilterClean,
			}, strings.NewReader("line1\nline2\n"))
			if wErr == nil {
				_, wErr = io.ReadAll(wStream)
				_ = wStream.Close()
			}
			if !errors.Is(wErr, filter.ErrIrreversibleEOL) {
				t.Fatalf("SafetyContextWrite err = %v, want filter.ErrIrreversibleEOL", wErr)
			}

			diffConv := filter.NewConverter(filter.Options{
				Attrs:  attrs,
				Format: format,
				EOL:    eolCfg.EOLOptionsFor(cfgrepo.SafetyContextDiff, filter.EOLLF, false),
			})
			dStream, dErr := diffConv.ConvertStream(ctx, filter.Request{
				Path:           "sample.txt",
				Direction:      worktree.FilterClean,
				ComparisonOnly: true,
			}, strings.NewReader("line1\nline2\n"))
			if dErr != nil {
				t.Fatalf("SafetyContextDiff ConvertStream: %v", dErr)
			}
			dBytes, dErr := io.ReadAll(dStream)
			res, ok := dStream.Result()
			_ = dStream.Close()
			if dErr != nil || !ok || len(res.SafetyFindings) != 1 || string(dBytes) != "line1\nline2\n" {
				t.Fatalf("SafetyContextDiff = (%q, ok=%v, findings=%d, err=%v)", string(dBytes), ok, len(res.SafetyFindings), dErr)
			}

			// 2. core.checkRoundtripEncoding first-occurrence boundary parity on UTF-16BE BOM input ("A\n" = FE FF 00 41 00 0A).
			h.Run(ctx, repoDir, "config", "core.autocrlf", "false")
			h.Run(ctx, repoDir, "config", "core.safecrlf", "false")
			u16BEWithBOM := []byte{0xFE, 0xFF, 0x00, 'A', 0x00, '\n'}
			writeRepoFile(t, repoDir, "be.u16", u16BEWithBOM)

			// When checkRoundtripEncoding = "X-UTF-16, UTF-16", native Git finds "UTF-16" inside "X-UTF-16" first,
			// sees non-boundary '-', and skips round-trip failure!
			h.Run(ctx, repoDir, "config", "core.checkRoundtripEncoding", "X-UTF-16, UTF-16")
			h.Run(ctx, repoDir, "add", "be.u16")
			storedU16 := h.Run(ctx, repoDir, "cat-file", "blob", ":be.u16")

			viewSkipRT := loadRepoConfigView(t, repoDir)
			cfgSkipRT, err := cfgrepo.TranslateEOLConfig(viewSkipRT)
			if err != nil {
				t.Fatalf("TranslateEOLConfig: %v", err)
			}
			rtConvSkip := filter.NewConverter(filter.Options{
				Attrs:     attrs,
				Format:    format,
				EOL:       cfgSkipRT.EOLOptionsFor(cfgrepo.SafetyContextWrite, filter.EOLLF, false),
				Encoding:  filter.DefaultUnicodeConverter(),
				RoundTrip: cfgSkipRT.RoundTripChecker(),
			})
			uStream, err := rtConvSkip.ConvertStream(ctx, filter.Request{
				Path:      "be.u16",
				Direction: worktree.FilterClean,
			}, bytes.NewReader(u16BEWithBOM))
			if err != nil {
				t.Fatalf("rtConvSkip: %v", err)
			}
			gotU16, err := io.ReadAll(uStream)
			_ = uStream.Close()
			if err != nil || !bytes.Equal(gotU16, storedU16) {
				t.Fatalf("X-UTF-16 stored bytes = (%q, %v), want %q", gotU16, err, storedU16)
			}

			// When checkRoundtripEncoding = "UTF-16", both native Git and our RoundTripChecker reject BE BOM on LE platform!
			h.Run(ctx, repoDir, "config", "core.checkRoundtripEncoding", "UTF-16")
			writeRepoFile(t, repoDir, "be2.u16", u16BEWithBOM)
			_, _, rtGitErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:  repoDir,
				Args: []string{"add", "be2.u16"},
			})
			if rtGitErr == nil {
				t.Fatal("expected git add be2.u16 to fail round-trip check under core.checkRoundtripEncoding=UTF-16")
			}

			viewCheckRT := loadRepoConfigView(t, repoDir)
			cfgCheckRT, err := cfgrepo.TranslateEOLConfig(viewCheckRT)
			if err != nil {
				t.Fatalf("TranslateEOLConfig: %v", err)
			}
			rtConvFail := filter.NewConverter(filter.Options{
				Attrs:     attrs,
				Format:    format,
				EOL:       cfgCheckRT.EOLOptionsFor(cfgrepo.SafetyContextWrite, filter.EOLLF, false),
				Encoding:  filter.DefaultUnicodeConverter(),
				RoundTrip: cfgCheckRT.RoundTripChecker(),
			})
			uFailStream, uFailErr := rtConvFail.ConvertStream(ctx, filter.Request{
				Path:      "be2.u16",
				Direction: worktree.FilterClean,
			}, bytes.NewReader(u16BEWithBOM))
			if uFailErr == nil {
				_, uFailErr = io.ReadAll(uFailStream)
				_ = uFailStream.Close()
			}
			if !errors.Is(uFailErr, filter.ErrEncodingFailure) {
				t.Fatalf("UTF-16 roundtrip err = %v, want filter.ErrEncodingFailure", uFailErr)
			}
		})
	}
}

func TestOracleRulesIgnoreAndAttrSourceParity(t *testing.T) {
	stipulate.Covers(t,
		"REQ-worktree-rules-user-files",
		"REQ-worktree-rules-default-tree",
		"REQ-worktree-rules-default-tree-invalid",
		"REQ-worktree-rules-native-selection",
		"REQ-worktree-rules-ignore-fallback",
	)

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			h := testoracle.NewHarness(t)
			repoDir := initOracleWorktreeRepo(t, ctx, h, format)

			userExcludes := filepath.Join(h.HomeDir(), "user-excludes")
			userAttrs := filepath.Join(h.HomeDir(), "user-attributes")
			if err := os.WriteFile(userExcludes, []byte("*.user-ign\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(userAttrs, []byte("*.txt role=from-user\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			h.Run(ctx, repoDir, "config", "core.excludesFile", "~/user-excludes")
			h.Run(ctx, repoDir, "config", "core.attributesFile", "~/user-attributes")
			h.Run(ctx, repoDir, "config", "core.ignoreCase", "true")

			writeRepoFile(t, repoDir, ".gitignore", []byte("*.skip-ign\n"))
			writeRepoFile(t, repoDir, ".gitattributes", []byte("*.txt role=committed\n"))
			h.Run(ctx, repoDir, "add", ".gitignore", ".gitattributes")
			h.Run(ctx, repoDir, "commit", "-m", "initial rules")
			commitTreeHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD^{tree}")

			// Mark .gitignore skip-worktree and remove it from the working tree so skip-worktree index fallback applies!
			h.Run(ctx, repoDir, "update-index", "--skip-worktree", ".gitignore")
			if err := os.Remove(filepath.Join(repoDir, ".gitignore")); err != nil {
				t.Fatal(err)
			}
			// Modify working-tree .gitattributes without staging it.
			writeRepoFile(t, repoDir, ".gitattributes", []byte("*.txt role=worktree\n"))

			// Verify git check-ignore agrees on skip-worktree fallback, user excludes, and ignoreCase!
			for _, candidate := range []string{"foo.SKIP-IGN", "bar.USER-IGN", "keep.txt"} {
				_, _, gitIgnErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:  repoDir,
					Args: []string{"check-ignore", "-q", candidate},
				})
				gitIgnored := gitIgnErr == nil

				view := loadRepoConfigView(t, repoDir)
				objs, idx, ws := snapshotRepoState(t, ctx, h, repoDir, format)
				matcher, mErr := cfgrepo.AssembleIgnoreMatcher(ctx, cfgrepo.IgnoreAssemblyOptions{
					Profile:     cfgrepo.ProfileGit,
					View:        view,
					PathContext: config.PathContext{Home: opt.Of(h.HomeDir())},
					Env:         host.NewEnvironment(host.EnvironmentOptions{HomeDir: opt.Of(h.HomeDir())}),
					Workspace:   ws,
					Index:       idx,
					Objects:     objs,
					HostFiles:   osHostFileReader(),
				})
				if mErr != nil {
					t.Fatalf("AssembleIgnoreMatcher: %v", mErr)
				}
				gotIgnored, iErr := matcher.IsIgnored(ctx, candidate, false)
				if iErr != nil || gotIgnored != gitIgnored {
					t.Fatalf("IsIgnored(%q) = (%v, %v), oracle=%v", candidate, gotIgnored, iErr, gitIgnored)
				}
			}

			// Verify attr.tree (invalid ignored vs valid honored) and GIT_ATTR_SOURCE override against git check-attr!
			h.Run(ctx, repoDir, "config", "attr.tree", "nonexistent-treeish")
			oracleBadAttrTree := h.RunTrimmed(ctx, repoDir, "check-attr", "role", "--", "NOTE.TXT")
			if !strings.HasSuffix(oracleBadAttrTree, ": role: worktree") {
				t.Fatalf("unexpected oracle check-attr with bad attr.tree: %q", oracleBadAttrTree)
			}

			objs, idx, ws := snapshotRepoState(t, ctx, h, repoDir, format)
			treeID, err := object.ParseID(format, commitTreeHex)
			if err != nil {
				t.Fatalf("ParseID: %v", err)
			}
			headTreeObj, err := objs.Object(ctx, treeID)
			if err != nil {
				t.Fatalf("objs.Object: %v", err)
			}
			headTree := headTreeObj.(object.Tree)
			resolver := cfgrepo.TreeResolverFunc(func(_ context.Context, spec string) (object.Tree, error) {
				if spec == "HEAD" || spec == commitTreeHex {
					return headTree, nil
				}
				return nil, errors.New("bad treeish " + spec)
			})

			rsBadTree, err := cfgrepo.AssembleAttrRuleSet(ctx, cfgrepo.AttrAssemblyOptions{
				Profile:      cfgrepo.ProfileGit,
				View:         loadRepoConfigView(t, repoDir),
				PathContext:  config.PathContext{Home: opt.Of(h.HomeDir())},
				Env:          host.NewEnvironment(host.EnvironmentOptions{HomeDir: opt.Of(h.HomeDir())}),
				TreeResolver: resolver,
				Workspace:    ws,
				Index:        idx,
				Objects:      objs,
				HostFiles:    osHostFileReader(),
			})
			if err != nil {
				t.Fatalf("AssembleAttrRuleSet(bad attr.tree): %v", err)
			}
			qBad, err := rsBadTree.Query(ctx, "NOTE.TXT", attr.SubjectFile, []string{"role"})
			if err != nil || qBad.Answers[0].State.Value() != "worktree" {
				t.Fatalf("Query(NOTE.TXT with bad attr.tree) = (%+v, %v)", qBad, err)
			}

			// GIT_ATTR_SOURCE=HEAD overrides worktree .gitattributes in both native Git and AssembleAttrRuleSet!
			oracleEnvAttrOut := strings.TrimSpace(string(h.RunWith(ctx, testoracle.RunRequest{
				Dir:      repoDir,
				ExtraEnv: map[string]string{"GIT_ATTR_SOURCE": "HEAD"},
				Args:     []string{"check-attr", "role", "--", "NOTE.TXT"},
			})))
			if !strings.HasSuffix(oracleEnvAttrOut, ": role: committed") {
				t.Fatalf("unexpected oracle check-attr with GIT_ATTR_SOURCE=HEAD: %q", oracleEnvAttrOut)
			}

			rsEnvTree, err := cfgrepo.AssembleAttrRuleSet(ctx, cfgrepo.AttrAssemblyOptions{
				Profile:     cfgrepo.ProfileGit,
				View:        loadRepoConfigView(t, repoDir),
				PathContext: config.PathContext{Home: opt.Of(h.HomeDir())},
				Env: host.NewEnvironment(host.EnvironmentOptions{
					Env:     map[string]string{"GIT_ATTR_SOURCE": "HEAD"},
					HomeDir: opt.Of(h.HomeDir()),
				}),
				TreeResolver: resolver,
				Workspace:    ws,
				Index:        idx,
				Objects:      objs,
				HostFiles:    osHostFileReader(),
			})
			if err != nil {
				t.Fatalf("AssembleAttrRuleSet(GIT_ATTR_SOURCE=HEAD): %v", err)
			}
			qEnv, err := rsEnvTree.Query(ctx, "NOTE.TXT", attr.SubjectFile, []string{"role"})
			if err != nil || qEnv.Answers[0].State.Value() != "committed" {
				t.Fatalf("Query(NOTE.TXT with GIT_ATTR_SOURCE=HEAD) = (%+v, %v)", qEnv, err)
			}
		})
	}
}

func TestOracleSingleCommandAndProcessDelayFiltersParity(t *testing.T) {
	stipulate.Covers(t,
		"REQ-content-filter-command-config",
		"REQ-content-filter-single-command",
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-delay",
		"REQ-content-filter-native",
	)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	quotedExe := quote.SQQuote(exe)
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			h := testoracle.NewHarness(t)
			repoDir := initOracleWorktreeRepo(t, ctx, h, format)

			singleClean := fmt.Sprintf("GITGO_WORKTREE_FILTER_HELPER=single %s --mode=clean --path=%%f", quotedExe)
			singleSmudge := fmt.Sprintf("GITGO_WORKTREE_FILTER_HELPER=single %s --mode=smudge --path=%%f", quotedExe)
			procCmd := fmt.Sprintf("GITGO_WORKTREE_FILTER_HELPER=process GITGO_PROCESS_DELAY=1 %s", quotedExe)

			h.Run(ctx, repoDir, "config", "filter.single.clean", singleClean)
			h.Run(ctx, repoDir, "config", "filter.single.smudge", singleSmudge)
			h.Run(ctx, repoDir, "config", "filter.single.required", "true")
			h.Run(ctx, repoDir, "config", "filter.proc.process", procCmd)
			h.Run(ctx, repoDir, "config", "filter.proc.required", "true")

			writeRepoFile(t, repoDir, ".gitattributes", []byte("*.sgl filter=single\n*.prc filter=proc\n"))
			singleRel := "sub/it's spaced.sgl"
			procRel := "sub/delayed-item.prc"
			singleInput := []byte("Single Filter Payload!\n")
			procInput := []byte("Delayed Process Payload!\n")

			writeRepoFile(t, repoDir, singleRel, singleInput)
			writeRepoFile(t, repoDir, procRel, procInput)

			h.Run(ctx, repoDir, "add", ".gitattributes", singleRel, procRel)
			h.Run(ctx, repoDir, "commit", "-m", "filtered files")

			oracleStoredSingle := h.Run(ctx, repoDir, "cat-file", "blob", ":"+singleRel)
			oracleStoredProc := h.Run(ctx, repoDir, "cat-file", "blob", ":"+procRel)

			// Remove and force-checkout via native Git to exercise outbound smudge + delayed protocol!
			if err := os.Remove(filepath.Join(repoDir, filepath.FromSlash(singleRel))); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(repoDir, filepath.FromSlash(procRel))); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, repoDir, "checkout", "-f", "--", singleRel, procRel)
			oracleCheckedOutSingle, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(singleRel)))
			if err != nil {
				t.Fatal(err)
			}
			oracleCheckedOutProc, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(procRel)))
			if err != nil {
				t.Fatal(err)
			}

			// Now run our TranslateFilterDrivers + BuildFilterDrivers + filter.Converter over the exact same repo config!
			view := loadRepoConfigView(t, repoDir)
			drvCfgs, err := cfgrepo.TranslateFilterDrivers(view)
			if err != nil {
				t.Fatalf("TranslateFilterDrivers: %v", err)
			}
			drvSet := cfgrepo.BuildFilterDrivers(drvCfgs, cfgrepo.FilterDriverBuildOptions{
				Auth:       host.AllowProgramRoles(host.RoleFilter),
				Runner:     host.ExecProgramRunner(),
				Streamer:   host.ExecProgramStreamer(),
				WorkingDir: repoDir,
				AllowDelay: true,
			})
			defer func() { _ = drvSet.Close() }()

			objs, idx, ws := snapshotRepoState(t, ctx, h, repoDir, format)
			attrs, err := cfgrepo.AssembleAttrRuleSet(ctx, cfgrepo.AttrAssemblyOptions{
				Profile:   cfgrepo.ProfileIsolated,
				Workspace: ws,
				Index:     idx,
				Objects:   objs,
			})
			if err != nil {
				t.Fatalf("AssembleAttrRuleSet: %v", err)
			}
			conv := filter.NewConverter(filter.Options{
				Attrs:   attrs,
				Format:  format,
				Drivers: drvSet,
			})

			for _, item := range []struct {
				path       string
				orig       []byte
				wantStored []byte
				wantOut    []byte
			}{
				{singleRel, singleInput, oracleStoredSingle, oracleCheckedOutSingle},
				{procRel, procInput, oracleStoredProc, oracleCheckedOutProc},
			} {
				cSt, cErr := conv.ConvertStream(ctx, filter.Request{
					Path:      item.path,
					Direction: worktree.FilterClean,
				}, bytes.NewReader(item.orig))
				if cErr != nil {
					t.Fatalf("clean(%s): %v", item.path, cErr)
				}
				gotStored, rErr := io.ReadAll(cSt)
				_ = cSt.Close()
				if rErr != nil || !bytes.Equal(gotStored, item.wantStored) {
					t.Fatalf("clean(%s) = (%q, %v), oracle=%q", item.path, gotStored, rErr, item.wantStored)
				}

				sSt, sErr := conv.ConvertStream(ctx, filter.Request{
					Path:      item.path,
					Direction: worktree.FilterSmudge,
				}, bytes.NewReader(item.wantStored))
				if sErr != nil {
					t.Fatalf("smudge(%s): %v", item.path, sErr)
				}
				gotOut, rErr := io.ReadAll(sSt)
				_ = sSt.Close()
				if rErr != nil || !bytes.Equal(gotOut, item.wantOut) {
					t.Fatalf("smudge(%s) = (%q, %v), oracle=%q", item.path, gotOut, rErr, item.wantOut)
				}
			}
		})
	}
}

func TestOracleSubmoduleAndMailmapConfigParity(t *testing.T) {
	stipulate.Covers(t,
		"REQ-submodule-choice",
		"REQ-mailmap-config",
		"REQ-mailmap-order",
	)

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			h := testoracle.NewHarness(t)

			// Create child repository to add as submodules.
			childDir := initOracleWorktreeRepo(t, ctx, h, format)
			writeRepoFile(t, childDir, "lib.txt", []byte("child v1\n"))
			h.Run(ctx, childDir, "add", "lib.txt")
			h.Run(ctx, childDir, "commit", "-m", "child init")

			parentDir := initOracleWorktreeRepo(t, ctx, h, format)
			h.Run(ctx, parentDir, "config", "submodule.active", "deps*")

			// Before adding: verify MatchesAddActivePatterns agrees with `git submodule add`!
			// Pattern "deps*" matches "deps/alpha" (without pathname flag -> '*') so git submodule add does NOT set submodule.deps/alpha.active,
			// whereas "other/beta" does NOT match "deps*" so git submodule add DOES set submodule.other/beta.active=true!
			preView := loadRepoConfigView(t, parentDir)
			cfgAlpha, matchAlpha, err := cfgrepo.MatchesAddActivePatterns(preView, "deps/alpha")
			if err != nil || !cfgAlpha || !matchAlpha {
				t.Fatalf("MatchesAddActivePatterns(deps/alpha) = (%v, %v, %v)", cfgAlpha, matchAlpha, err)
			}
			cfgBeta, matchBeta, err := cfgrepo.MatchesAddActivePatterns(preView, "other/beta")
			if err != nil || !cfgBeta || matchBeta {
				t.Fatalf("MatchesAddActivePatterns(other/beta) = (%v, %v, %v)", cfgBeta, matchBeta, err)
			}

			fileAllow := map[string]string{"protocol.file.allow": "always"}
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:     parentDir,
				Configs: fileAllow,
				Args:    []string{"submodule", "add", childDir, "deps/alpha"},
			})
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:     parentDir,
				Configs: fileAllow,
				Args:    []string{"submodule", "add", childDir, "other/beta"},
			})

			postView := loadRepoConfigView(t, parentDir)
			rawGitmodules, err := os.ReadFile(filepath.Join(parentDir, ".gitmodules"))
			if err != nil {
				t.Fatal(err)
			}
			declSet, err := submodule.ParseDeclarations(rawGitmodules, submodule.DefaultParseOptions())
			if err != nil {
				t.Fatalf("ParseDeclarations: %v", err)
			}
			alphaDecl, ok := declSet.ByPath("deps/alpha")
			if !ok {
				t.Fatal("missing deps/alpha declaration")
			}
			betaDecl, ok := declSet.ByPath("other/beta")
			if !ok {
				t.Fatal("missing other/beta declaration")
			}

			alphaChoice, err := cfgrepo.ResolveSubmoduleChoice(ctx, postView, alphaDecl, alphaDecl.Path, nil)
			if err != nil {
				t.Fatalf("ResolveSubmoduleChoice(alpha): %v", err)
			}
			betaChoice, err := cfgrepo.ResolveSubmoduleChoice(ctx, postView, betaDecl, betaDecl.Path, nil)
			if err != nil {
				t.Fatalf("ResolveSubmoduleChoice(beta): %v", err)
			}
			// Native git submodule add did NOT write submodule.deps/alpha.active (HasActive==false, Active==true via submodule.active),
			// and DID write submodule.other/beta.active=true (HasActive==true, Active==true)!
			if !alphaChoice.Active || alphaChoice.HasActive {
				t.Fatalf("alphaChoice = %+v, want Active=true HasActive=false", alphaChoice)
			}
			if !betaChoice.Active || !betaChoice.HasActive {
				t.Fatalf("betaChoice = %+v, want Active=true HasActive=true", betaChoice)
			}

			// Mailmap config parity (`mailmap.file` + `mailmap.blob` + root `.mailmap`) against `git check-mailmap`.
			extMap := filepath.Join(h.HomeDir(), "ext-authors.map")
			if err := os.WriteFile(extMap, []byte("Ext Name <ext@example.test> <shared@example.test>\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeRepoFile(t, parentDir, ".mailmap", []byte("Root Name <root@example.test> <shared@example.test>\nRoot Only <ro@example.test> <rootonly@example.test>\n"))
			writeRepoFile(t, parentDir, "maps/blob.map", []byte("Blob Name <blob@example.test> <shared@example.test>\nBlob Only <bo@example.test> <blobonly@example.test>\n"))
			h.Run(ctx, parentDir, "add", ".mailmap", "maps/blob.map")
			h.Run(ctx, parentDir, "commit", "-m", "add mailmaps")
			h.Run(ctx, parentDir, "config", "mailmap.file", "~/ext-authors.map")
			h.Run(ctx, parentDir, "config", "mailmap.blob", "HEAD:maps/blob.map")

			mmView := loadRepoConfigView(t, parentDir)
			mc, err := cfgrepo.TranslateMailmapConfig(ctx, mmView, config.PathContext{Home: opt.Of(h.HomeDir())})
			if err != nil {
				t.Fatalf("TranslateMailmapConfig: %v", err)
			}
			objs, _, ws := snapshotRepoState(t, ctx, h, parentDir, format)
			blobIDHex := h.RunTrimmed(ctx, parentDir, "rev-parse", "HEAD:maps/blob.map")
			blobID, err := object.ParseID(format, blobIDHex)
			if err != nil {
				t.Fatal(err)
			}
			blobObj, err := objs.Object(ctx, blobID)
			if err != nil {
				t.Fatal(err)
			}

			mmOpts := mc.ApplyToCompatibility(
				mailmap.CompatibilityOptions{
					Worktree: ws,
					Objects:  objs,
				},
				func(p string) mailmap.FileOpener {
					return mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
						f, oErr := os.Open(p)
						if oErr != nil {
							if errors.Is(oErr, fs.ErrNotExist) {
								return nil, false, nil
							}
							return nil, false, oErr
						}
						return f, true, nil
					})
				},
				mailmap.BlobResolverFunc(func(_ context.Context, spec string) (object.Object, bool, error) {
					if spec == "HEAD:maps/blob.map" {
						return blobObj, true, nil
					}
					return nil, false, nil
				}),
			)
			mm, err := mailmap.AssembleCompatibility(ctx, mmOpts)
			if err != nil {
				t.Fatalf("AssembleCompatibility: %v", err)
			}

			for _, email := range []string{"shared@example.test", "blobonly@example.test", "rootonly@example.test"} {
				oracleOut := h.RunTrimmed(ctx, parentDir, "check-mailmap", "Orig <"+email+">")
				resolved := mm.MapIdentity("Orig", email)
				gotOut := fmt.Sprintf("%s <%s>", resolved.Name, resolved.Email)
				if gotOut != oracleOut {
					t.Fatalf("mailmap(%s) = %q, oracle=%q", email, gotOut, oracleOut)
				}
			}
		})
	}
}

func initOracleWorktreeRepo(tb testing.TB, ctx context.Context, h *testoracle.Harness, format object.Format) string {
	tb.Helper()
	repoDir := filepath.Join(tb.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		tb.Fatalf("MkdirAll: %v", err)
	}
	h.Run(ctx, repoDir, "init", "--initial-branch=main", "--object-format="+format.String())
	return repoDir
}

func writeRepoFile(tb testing.TB, repoDir, rel string, content []byte) string {
	tb.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		tb.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		tb.Fatalf("WriteFile: %v", err)
	}
	return full
}

func loadRepoConfigView(tb testing.TB, repoDir string) *config.View {
	tb.Helper()
	cfgPath := filepath.Join(repoDir, ".git", "config")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		tb.Fatalf("ReadFile(%s): %v", cfgPath, err)
	}
	src, err := config.Parse(raw, config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  cfgPath,
	})
	if err != nil {
		tb.Fatalf("config.Parse(%s): %v", cfgPath, err)
	}
	v, err := config.NewView(src)
	if err != nil {
		tb.Fatalf("NewView: %v", err)
	}
	return &v
}

func snapshotRepoState(
	tb testing.TB,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	format object.Format,
) (*memObjectStore, index.Reader, *worktree.TreeWorkspace) {
	tb.Helper()

	objs := newMemObjectStore(format)
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut != "" {
		for _, line := range strings.Split(batchOut, "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				tb.Fatalf("unexpected batch-check line %q", line)
			}
			id, err := object.ParseID(format, fields[0])
			if err != nil {
				tb.Fatalf("ParseID: %v", err)
			}
			kind, err := object.ParseKind(fields[1])
			if err != nil {
				tb.Fatalf("ParseKind: %v", err)
			}
			raw := h.Run(ctx, repoDir, "cat-file", fields[1], fields[0])
			lazy, err := object.NewLazyObject(id, kind, object.NewBytesContent(raw), objs)
			if err != nil {
				tb.Fatalf("NewLazyObject: %v", err)
			}
			objs.objs[id] = lazy
		}
	}

	var idxReader index.Reader
	idxPath := filepath.Join(repoDir, ".git", "index")
	if idxBytes, err := os.ReadFile(idxPath); err == nil {
		decoded, dErr := dirc.Decode(idxBytes, dirc.DecodeOptions{Format: format})
		if dErr != nil {
			tb.Fatalf("dirc.Decode: %v", dErr)
		}
		idxReader = index.NewReader(decoded)
	} else if errors.Is(err, fs.ErrNotExist) {
		idxReader = absentIndexReader{format: format}
	} else {
		tb.Fatalf("ReadFile(%s): %v", idxPath, err)
	}

	ws, err := worktree.NewTreeWorkspace(format, nil, nil)
	if err != nil {
		tb.Fatalf("NewTreeWorkspace: %v", err)
	}
	wErr := filepath.WalkDir(repoDir, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if full == repoDir {
			return nil
		}
		relOS, rErr := filepath.Rel(repoDir, full)
		if rErr != nil {
			return rErr
		}
		rel := filepath.ToSlash(relOS)
		if rel == ".git" || strings.HasPrefix(rel, ".git/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		st, sErr := os.Lstat(full)
		if sErr != nil {
			return sErr
		}
		switch {
		case st.Mode()&fs.ModeSymlink != 0:
			target, lErr := os.Readlink(full)
			if lErr != nil {
				return lErr
			}
			return ws.PutSymlink(ctx, rel, filepath.ToSlash(target), true)
		case st.IsDir():
			return ws.MkdirAll(ctx, rel)
		case st.Mode().IsRegular():
			raw, fErr := os.ReadFile(full)
			if fErr != nil {
				return fErr
			}
			return ws.WriteFile(ctx, rel, bytes.NewReader(raw), worktree.WriteOptions{Executable: st.Mode().Perm()&0o111 != 0})
		default:
			return nil
		}
	})
	if wErr != nil {
		tb.Fatalf("WalkDir(%s): %v", repoDir, wErr)
	}

	return objs, idxReader, ws
}

func osHostFileReader() config.HostFileReader {
	return config.HostFileReaderFunc(func(_ context.Context, path string) ([]byte, bool, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, err
		}
		return raw, true, nil
	})
}
