//go:build gitgo_oracle

package fsck_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/stipulator/stipulate"
)

func nativeOracleFilesOpts(repoDir string) reffiles.Options {
	opts := reffiles.DefaultOptions()
	opts.RepoDir = repoDir
	opts.IgnorePath = func(rel string, _ bool) bool { return refpolicy.IsGitDirMetadataPath(rel) }
	opts.MemberFilter = refpolicy.IsGitDirMember
	opts.SymlinkTargetMatcher = refpolicy.IsSymlinkRefTarget
	opts.VerifyRefName = func(name string, packed bool) bool {
		if packed {
			return refpolicy.IsValidPackedRefName(name)
		}
		return refpolicy.IsRootName(name) || refpolicy.IsValidNativeRefSyntax(name, false)
	}
	return opts
}

func isOracleWorktreePrivateName(n reference.Name) bool {
	raw := n.String()
	return raw == "HEAD" || strings.HasPrefix(raw, "refs/bisect/") || strings.HasPrefix(raw, "refs/worktree/") || strings.HasPrefix(raw, "refs/rewritten/")
}

func openBrickFsckParts(t *testing.T, gitDir string, format object.Format) fsck.Parts {
	t.Helper()
	ctx := context.Background()
	objs := openBrickDirSource(t, filepath.Join(gitDir, "objects"), nil, format)
	refs, err := reffiles.Open(ctx, gitDir, format, nativeOracleFilesOpts(gitDir))
	if err != nil {
		t.Fatal(err)
	}
	idx, err := idxfile.Open(ctx, gitDir, format, idxfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	var wts []fsck.WorktreeTarget
	wts = append(wts, fsck.WorktreeTarget{
		IsMain:     true,
		HeadRef:    reference.MustNewName("HEAD"),
		References: refs,
		Index:      idx,
	})

	wtRoot := filepath.Join(gitDir, "worktrees")
	if entries, err := os.ReadDir(wtRoot); err == nil {
		for _, de := range entries {
			if !de.IsDir() {
				continue
			}
			wtID := de.Name()
			wtGitDir := filepath.Join(wtRoot, wtID)
			wtRefs, rErr := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
				PrivateDir:            wtGitDir,
				SharedDir:             gitDir,
				Format:                format,
				PrivateAccessBoundary: gitDir,
				PrivateNames:          isOracleWorktreePrivateName,
				QualifyPrivate:        func(raw string) string { return "worktrees/" + wtID + "/" + raw },
				SharedUnexamined:      "<common>",
				Files:                 nativeOracleFilesOpts(gitDir),
			})
			if rErr != nil {
				t.Fatal(rErr)
			}
			wtIdx, iErr := idxfile.Open(ctx, wtGitDir, format, idxfile.DefaultOptions())
			if iErr != nil {
				t.Fatal(iErr)
			}
			t.Cleanup(func() { _ = wtIdx.Close() })
			wts = append(wts, fsck.WorktreeTarget{
				ID:         wtID,
				IsMain:     false,
				HeadRef:    reference.MustNewName("HEAD"),
				References: wtRefs,
				Index:      wtIdx,
			})
		}
	}

	return fsck.Parts{
		Format:       format,
		LocalObjects: objs,
		References:   refs,
		Worktrees:    wts,
	}
}

func TestGitFsckOracleConformance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-context-checks",
		"REQ-integrity-physical",
		"REQ-integrity-native-empty-roots",
		"REQ-integrity-references",
		"REQ-integrity-unborn",
		"REQ-integrity-bitmaps",
		"REQ-integrity-type-producers",
		"REQ-integrity-oracle",
	)
	_ = testoracle.RequireGit(t)

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
				AuthorName:     "Fsck Oracle",
				AuthorEmail:    "fsck@example.com",
				AuthorDate:     "1700000100 +0000",
				CommitterName:  "Fsck Oracle",
				CommitterEmail: "fsck@example.com",
				CommitterDate:  "1700000100 +0000",
			}))

			workDir := filepath.Join(t.TempDir(), "repo")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workDir, "init", "--initial-branch=main", "--object-format="+format.String())
			gitDir := filepath.Join(workDir, ".git")

			// 1. Empty unborn repository: both native `git fsck --unreachable` and `fsck.Check` report no-default-references and Clean.
			_, unbornStderr, unbornErr := oracle.Execute(ctx, testoracle.RunRequest{
				Dir:  workDir,
				Args: []string{"fsck", "--unreachable"},
			})
			if unbornErr != nil || !strings.Contains(string(unbornStderr), "No default references") {
				t.Fatalf("native unborn fsck: err=%v stderr=%s", unbornErr, unbornStderr)
			}

			unbornOpts := fsck.DefaultOptions()
			unbornOpts.ReportUnreachable = true
			rep0, err := fsck.Check(ctx, openBrickFsckParts(t, gitDir, format), unbornOpts)
			if err != nil || !rep0.Clean() || !rep0.NoDefaultRefsNotice || len(rep0.UnbornRefs) != 1 {
				t.Fatalf("Check unborn = (%+v, %v)", rep0, err)
			}

			// 2. Commit valid baseline + linked worktree + pack + MIDX + bitmap + commit-graph.
			if err := os.WriteFile(filepath.Join(workDir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workDir, "add", "hello.txt")
			oracle.Run(ctx, workDir, "commit", "-m", "initial")
			headHex := oracle.RunTrimmed(ctx, workDir, "rev-parse", "HEAD")
			oracle.Run(ctx, workDir, "repack", "-a", "-d", "--write-midx", "--write-bitmap-index")
			oracle.Run(ctx, workDir, "commit-graph", "write", "--reachable", "--changed-paths")

			wtDir := filepath.Join(t.TempDir(), "wt1")
			oracle.Run(ctx, workDir, "worktree", "add", "-b", "wt-branch", wtDir, headHex)

			oracle.Run(ctx, workDir, "fsck", "--full", "--strict")
			strictOpts := fsck.DefaultOptions()
			strictOpts.Strict = true
			strictOpts.RequirePhysical = true
			strictOpts.RequireMultiPackIndex = true
			strictOpts.RequireCommitGraph = true
			strictOpts.RequireBitmaps = true
			repClean, err := fsck.Check(ctx, openBrickFsckParts(t, gitDir, format), strictOpts)
			if err != nil || !repClean.Clean() {
				t.Fatalf("clean repo Check = (%+v, %v)", repClean, err)
			}

			// Also verify CheckRepository over assembled repository.Repository!
			cleanParts := openBrickFsckParts(t, gitDir, format)
			assembledRepo, err := repository.New(cleanParts.LocalObjects.(*brickDirSource), cleanParts.References.(reference.Store), repository.DefaultOptions())
			if err != nil {
				t.Fatal(err)
			}
			repoCleanRep, err := fsck.CheckRepository(ctx, assembledRepo, fsck.DefaultOptions())
			if err != nil || !repoCleanRep.Clean() {
				t.Fatalf("assembled CheckRepository = (%+v, %v)", repoCleanRep, err)
			}

			// 3. Inject raw semantic defects (.gitmodules unsafe URL/name/path/update/parse, zeroPaddedFilemode, non-commit branch, corrupt loose digest)
			//    and compare native finding IDs / categories / severities (`REQ-integrity-oracle`).
			badModsRaw := []byte("[submodule \"../bad\"]\n\tpath = -opt\n\turl = -bad-url\n\tupdate = !echo pwn\n[unclosed\n")
			objStore := openBrickDirSource(t, filepath.Join(gitDir, "objects"), nil, format)
			badModsID := persistRawObject(t, objStore, format, object.KindBlob, badModsRaw)
			danglingBlobID := persistRawObject(t, objStore, format, object.KindBlob, []byte("dangling payload\n"))
			var badTreeRaw []byte
			badTreeRaw = append(badTreeRaw, buildRawTreeEntry("0100644", ".gitmodules", badModsID)...)
			badTreeID := persistRawObject(t, objStore, format, object.KindTree, badTreeRaw)
			headID, err := object.ParseID(format, headHex)
			if err != nil {
				t.Fatal(err)
			}
			badCommitID := persistValidCommit(t, objStore, format, badTreeID, []object.ID{headID}, "bad commit\n")

			if err := os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), []byte(badCommitID.String()+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(gitDir, "refs", "heads", "not-commit"), []byte(danglingBlobID.String()+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			corruptClaimedID := mustHashRaw(format, object.KindBlob, []byte("expected-bytes\n"))
			shardDir := filepath.Join(gitDir, "objects", corruptClaimedID.String()[:2])
			if err := os.MkdirAll(shardDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(shardDir, corruptClaimedID.String()[2:]), zlibCompress(t, []byte("blob 15\x00tampered-bytes\n")), 0o444); err != nil {
				t.Fatal(err)
			}

			stdoutBytes, stderrBytes, execErr := oracle.Execute(ctx, testoracle.RunRequest{
				Dir:  workDir,
				Args: []string{"fsck", "--full"},
			})
			if execErr == nil {
				t.Fatal("expected native git fsck to report errors on damaged repository")
			}
			combined := string(stdoutBytes) + "\n" + string(stderrBytes)
			for _, token := range []string{
				"gitmodulesName",
				"gitmodulesPath",
				"gitmodulesUrl",
				"gitmodulesUpdate",
				"gitmodulesParse",
				"zeroPaddedFilemode",
				"not a commit",
				"hash-path mismatch",
				corruptClaimedID.String()[2:],
			} {
				if !strings.Contains(combined, token) {
					t.Fatalf("native git fsck output missing %q:\n%s", token, combined)
				}
			}

			dmgRep, err := fsck.Check(ctx, openBrickFsckParts(t, gitDir, format), fsck.DefaultOptions())
			if err != nil {
				t.Fatalf("Check on damaged repo returned operational error: %v", err)
			}
			if dmgRep.Clean() || !dmgRep.HasErrors() {
				t.Fatalf("expected non-clean HasErrors report: %+v", dmgRep)
			}

			for _, wantID := range []check.ID{
				fsck.CheckGitmodulesName,
				fsck.CheckGitmodulesPath,
				fsck.CheckGitmodulesURL,
				fsck.CheckGitmodulesUpdate,
				fsck.CheckGitmodulesParse,
				objpolicy.CheckZeroPaddedFilemode,
			} {
				if len(dmgRep.FindingsFor(wantID)) == 0 {
					t.Fatalf("Check missing native finding %q; findings=%+v", wantID, dmgRep.Findings)
				}
			}
			if zp := dmgRep.FindingsFor(objpolicy.CheckZeroPaddedFilemode)[0]; zp.EffectiveSeverity != check.SeverityWarning {
				t.Fatalf("non-strict zeroPaddedFilemode EffectiveSeverity = %q, want warning", zp.EffectiveSeverity)
			}
			if len(dmgRep.FindingsByCategory(fsck.CategoryInvalidRefTarget)) == 0 {
				t.Fatalf("missing CategoryInvalidRefTarget for refs/heads/not-commit")
			}
			hm := dmgRep.FindingsByCategory(fsck.CategoryHashMismatch)
			if len(hm) == 0 || hm[0].ObjectID != corruptClaimedID {
				t.Fatalf("expected CategoryHashMismatch on %s, got %+v", corruptClaimedID, hm)
			}
		})
	}
}

func TestOracleIndexEntryPolicyParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-paths", "REQ-index-change-set-valid")
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	repoDir := t.TempDir()
	h.Run(ctx, repoDir, "init", "--initial-branch=main", repoDir)
	blobHex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte("oracle index entry\n"), "hash-object", "-w", "--stdin")))

	profiles := []struct {
		name string
		opts fsck.IndexPathOptions
	}{
		{name: "default_both", opts: fsck.DefaultIndexPathOptions()},
		{name: "ntfs_only", opts: fsck.IndexPathOptions{ProtectHFS: false, ProtectNTFS: true}},
		{name: "hfs_only", opts: fsck.IndexPathOptions{ProtectHFS: true, ProtectNTFS: false}},
		{name: "zero_neither", opts: fsck.IndexPathOptions{}},
	}

	type testCase struct {
		name   string
		mode   object.Mode
		path   string
		wantOK func(opts fsck.IndexPathOptions) bool
	}

	always := func(ok bool) func(fsck.IndexPathOptions) bool {
		return func(fsck.IndexPathOptions) bool { return ok }
	}
	allowUnlessHFS := func(opts fsck.IndexPathOptions) bool { return !opts.ProtectHFS }
	allowUnlessNTFS := func(opts fsck.IndexPathOptions) bool { return !opts.ProtectNTFS }
	allowUnlessEither := func(opts fsck.IndexPathOptions) bool { return !opts.ProtectHFS && !opts.ProtectNTFS }

	cases := []testCase{
		// Normal paths.
		{name: "regular_readme", mode: object.ModeRegular, path: "README.md", wantOK: always(true)},
		{name: "regular_nested", mode: object.ModeRegular, path: "dir/sub/file.txt", wantOK: always(true)},
		{name: "symlink_github", mode: object.ModeSymlink, path: ".github/workflows/ci.yml", wantOK: always(true)},

		// Exact ASCII case-folded .git segments (always rejected regardless of protectHFS / protectNTFS).
		{name: "ascii_dotgit_root", mode: object.ModeRegular, path: ".git", wantOK: always(false)},
		{name: "ascii_dotgit_upper", mode: object.ModeRegular, path: ".GIT", wantOK: always(false)},
		{name: "ascii_dotgit_nested", mode: object.ModeRegular, path: "a/.GiT/config", wantOK: always(false)},

		// HFS+ ignorable-codepoint .git spellings (follow core.protectHFS).
		{name: "hfs_zwj_dotgit_root", mode: object.ModeRegular, path: ".g\u200cit", wantOK: allowUnlessHFS},
		{name: "hfs_zwj_dotgit_nested", mode: object.ModeRegular, path: "dir/.g\u200cit/HEAD", wantOK: allowUnlessHFS},
		{name: "hfs_bom_dotgit_nested", mode: object.ModeRegular, path: "\ufeff.git/index", wantOK: allowUnlessHFS},

		// NTFS .git spellings (follow core.protectNTFS).
		{name: "ntfs_shortname_git1", mode: object.ModeRegular, path: "git~1", wantOK: allowUnlessNTFS},
		{name: "ntfs_shortname_nested", mode: object.ModeRegular, path: "dir/GIT~1/config", wantOK: allowUnlessNTFS},
		{name: "ntfs_trailing_dot", mode: object.ModeRegular, path: ".git.", wantOK: allowUnlessNTFS},
		{name: "ntfs_trailing_dot_nested", mode: object.ModeRegular, path: "dir/.git./config", wantOK: allowUnlessNTFS},
		{name: "ntfs_ads_stream", mode: object.ModeRegular, path: ".git:$DATA", wantOK: allowUnlessNTFS},
		{name: "ntfs_backslash_dotgit", mode: object.ModeRegular, path: `sub\.git`, wantOK: allowUnlessNTFS},

		// Hybrid HFS+NTFS spellings.
		{name: "hybrid_single_segment", mode: object.ModeRegular, path: ".g\u200cit.", wantOK: always(true)},
		{name: "hybrid_multi_segment", mode: object.ModeRegular, path: ".g\u200cit/.git.", wantOK: allowUnlessEither},

		// Symlink (120000) .gitmodules spellings.
		{name: "symlink_ascii_gitmodules", mode: object.ModeSymlink, path: ".gitmodules", wantOK: always(false)},
		{name: "symlink_ascii_gitmodules_upper", mode: object.ModeSymlink, path: "sub/.GITMODULES", wantOK: always(false)},
		{name: "symlink_hfs_gitmodules", mode: object.ModeSymlink, path: ".git\u200cmodules", wantOK: allowUnlessHFS},
		{name: "symlink_ntfs_gi7eba", mode: object.ModeSymlink, path: "gi7eba~1", wantOK: allowUnlessNTFS},
		{name: "symlink_ntfs_gitmod", mode: object.ModeSymlink, path: "GITMOD~1", wantOK: allowUnlessNTFS},
		{name: "symlink_ntfs_gitmodules_dot", mode: object.ModeSymlink, path: ".gitmodules.", wantOK: allowUnlessNTFS},
		{name: "symlink_ntfs_backslash_gitmodules", mode: object.ModeSymlink, path: `sub\.gitmodules`, wantOK: allowUnlessNTFS},

		// Regular (100644) .gitmodules / gi7eba~1 / HFS .gitmodules (allowed in all modes).
		{name: "regular_ascii_gitmodules", mode: object.ModeRegular, path: ".gitmodules", wantOK: always(true)},
		{name: "regular_ntfs_gi7eba", mode: object.ModeRegular, path: "gi7eba~1", wantOK: always(true)},
		{name: "regular_hfs_gitmodules", mode: object.ModeRegular, path: ".git\u200cmodules", wantOK: always(true)},

		// Non-ASCII Unicode fold lookalikes (never folded to ASCII by Git).
		{name: "non_ascii_long_s_gitmodules", mode: object.ModeSymlink, path: ".gitmodule\u017f", wantOK: always(true)},
		{name: "non_ascii_dotted_i_dotgit", mode: object.ModeRegular, path: ".g\u0130t", wantOK: always(true)},
	}

	for _, prof := range profiles {
		t.Run(prof.name, func(t *testing.T) {
			t.Parallel()
			validator := fsck.NewIndexEntryValidator(prof.opts)
			idxDir := t.TempDir()
			configs := map[string]string{
				"core.protectHFS":  strconv.FormatBool(prof.opts.ProtectHFS),
				"core.protectNTFS": strconv.FormatBool(prof.opts.ProtectNTFS),
			}

			for i, tc := range cases {
				idxFile := fmt.Sprintf("%s/index-%d", idxDir, i)
				cacheInfo := fmt.Sprintf("%o,%s,%s", tc.mode, blobHex, tc.path)
				_, stderr, gitErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:      repoDir,
					Configs:  configs,
					ExtraEnv: map[string]string{"GIT_INDEX_FILE": idxFile},
					Args:     []string{"update-index", "--add", "--cacheinfo", cacheInfo},
				})
				gitOK := gitErr == nil
				valErr := validator.ValidateEntry(tc.path, tc.mode, index.StageMerged)
				valOK := valErr == nil
				want := tc.wantOK(prof.opts)

				if gitOK != want || valOK != gitOK {
					t.Fatalf("[%s/%s] path=%q mode=%06o: gitOK=%v (stderr=%q) valOK=%v (valErr=%v), want %v",
						prof.name, tc.name, tc.path, tc.mode, gitOK, string(stderr), valOK, valErr, want)
				}
			}
		})
	}
}

func TestGitRefsVerifyOracleConformance(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)

	for _, refFmt := range []string{"files", "reftable"} {
		for _, format := range []object.Format{object.SHA1, object.SHA256} {
			t.Run(refFmt+"/"+format.String(), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
					AuthorName:     "Verify Oracle",
					AuthorEmail:    "verify@example.com",
					AuthorDate:     "1700000100 +0000",
					CommitterName:  "Verify Oracle",
					CommitterEmail: "verify@example.com",
					CommitterDate:  "1700000100 +0000",
				}))

				root := t.TempDir()
				mainWork := filepath.Join(root, "main")
				wtWork := filepath.Join(root, "wt1")
				if err := os.MkdirAll(mainWork, 0o755); err != nil {
					t.Fatalf("mkdir main: %v", err)
				}

				oracle.Run(ctx, mainWork, "init", "--initial-branch=main", "--object-format="+format.String(), "--ref-format="+refFmt)
				if err := os.WriteFile(filepath.Join(mainWork, "f.txt"), []byte("one\n"), 0o644); err != nil {
					t.Fatalf("write f.txt: %v", err)
				}
				oracle.Run(ctx, mainWork, "add", "f.txt")
				oracle.Run(ctx, mainWork, "commit", "-m", "c1")
				c1Hex := oracle.RunTrimmed(ctx, mainWork, "rev-parse", "HEAD")
				oracle.Run(ctx, mainWork, "tag", "-a", "-m", "annotated", "v1")
				oracle.Run(ctx, mainWork, "pack-refs", "--all")
				oracle.Run(ctx, mainWork, "worktree", "add", "-b", "wt-branch", wtWork, c1Hex)

				commonGitDir := filepath.Join(mainWork, ".git")
				wtGitDir := filepath.Join(commonGitDir, "worktrees", "wt1")

				openView := func(worktreeDir, worktreeID string) reference.Store {
					var qualify func(string) string
					var privLabel string
					if worktreeDir != "" {
						qualify = func(raw string) string { return "worktrees/" + worktreeID + "/" + raw }
						privLabel = "worktrees/" + worktreeID + "/reftable"
					}
					if refFmt == "files" {
						fOpts := nativeFilesOptions()
						fOpts.RepoDir = commonGitDir
						st, oErr := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
							PrivateDir:            worktreeDir,
							SharedDir:             commonGitDir,
							Format:                format,
							Files:                 fOpts,
							PrivateAccessBoundary: commonGitDir,
							PrivateNames:          isWorktreePrivateName,
							QualifyPrivate:        qualify,
							SharedUnexamined:      "<common>",
						})
						if oErr != nil {
							t.Fatalf("reffiles.OpenPartition: %v", oErr)
						}
						return st
					}
					var privStack string
					if worktreeDir != "" {
						privStack = filepath.Join(worktreeDir, "reftable")
					}
					st, oErr := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
						PrivateStackDir:   privStack,
						SharedStackDir:    filepath.Join(commonGitDir, "reftable"),
						Format:            format,
						Reftable:          refreftable.DefaultOptions(),
						PrivateNames:      isWorktreePrivateName,
						QualifyPrivate:    qualify,
						PrivateStackLabel: privLabel,
						SharedUnexamined:  "reftable/<merged-refs>",
					})
					if oErr != nil {
						t.Fatalf("refreftable.OpenPartition: %v", oErr)
					}
					return st
				}

				// 1. Clean repository + linked worktree pass both native `git refs verify` and fsck.VerifyRefs.
				oracle.Run(ctx, mainWork, "refs", "verify")
				oracle.Run(ctx, wtWork, "refs", "verify")

				mainStore := openView("", "")
				wtStore := openView(wtGitDir, "wt1")

				cleanMainRep, err := fsck.VerifyRefs(ctx, mainStore, check.Policy{Strict: true}, fsck.DefaultRefVerifyOptions())
				if err != nil || len(cleanMainRep.Findings) != 0 {
					t.Fatalf("clean main Verify = (%+v, %v), want 0 findings", cleanMainRep, err)
				}
				cleanWTRep, err := fsck.VerifyRefs(ctx, wtStore, check.Policy{Strict: true}, fsck.DefaultRefVerifyOptions())
				if err != nil || len(cleanWTRep.Findings) != 0 {
					t.Fatalf("clean wt1 Verify = (%+v, %v), want 0 findings", cleanWTRep, err)
				}

				// 2. Inject backend-specific damage and verify agreement with native `git refs verify`.
				c1ID, err := object.ParseID(format, c1Hex)
				if err != nil {
					t.Fatal(err)
				}
				nullID := reference.NullID(format)

				if refFmt == "files" {
					// Linked worktree HEAD -> refs/tags/v1 without trailing LF triggers badHeadTarget (error)
					// and refMissingNewline (info -> warning/info under strict).
					if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/tags/v1"), 0o644); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(commonGitDir, "refs", "heads", "null-oid"), []byte(nullID.String()+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					packedUnsorted := fmt.Sprintf("# pack-refs with: sorted \n%s refs/heads/z\n%s refs/heads/a\n", c1ID, c1ID)
					if err := os.WriteFile(filepath.Join(commonGitDir, "packed-refs"), []byte(packedUnsorted), 0o644); err != nil {
						t.Fatal(err)
					}

					_, stderrBytes, execErr := oracle.Execute(ctx, testoracle.RunRequest{
						Dir:  wtWork,
						Args: []string{"refs", "verify"},
					})
					if execErr == nil {
						t.Fatalf("expected native git refs verify to fail on damaged files repo, got nil error")
					}
					stderr := string(stderrBytes)
					for _, wantMsg := range []string{"badHeadTarget", "badRefOid", "packedRefUnsorted", "worktrees/wt1/HEAD"} {
						if !strings.Contains(stderr, wantMsg) {
							t.Fatalf("native git refs verify stderr missing %q:\n%s", wantMsg, stderr)
						}
					}

					dmgRep, err := fsck.VerifyRefs(ctx, wtStore, check.Policy{}, fsck.DefaultRefVerifyOptions())
					if err != nil || !dmgRep.HasErrors() {
						t.Fatalf("Verify damaged files wt = (%+v, %v), want HasErrors", dmgRep, err)
					}
					badHead := dmgRep.FindingsFor(fsck.CheckBadHeadTarget)
					if len(badHead) != 1 || badHead[0].RefName != "worktrees/wt1/HEAD" {
						t.Fatalf("expected worktrees/wt1/HEAD badHeadTarget, got %+v", badHead)
					}
					if len(dmgRep.FindingsFor(fsck.CheckRefMissingNewline)) != 1 {
						t.Fatalf("expected 1 refMissingNewline, got %+v", dmgRep.Findings)
					}
					if len(dmgRep.FindingsFor(fsck.CheckBadRefOid)) != 1 {
						t.Fatalf("expected 1 badRefOid, got %+v", dmgRep.Findings)
					}
					if len(dmgRep.FindingsFor(fsck.CheckPackedRefUnsorted)) != 1 {
						t.Fatalf("expected 1 packedRefUnsorted, got %+v", dmgRep.Findings)
					}
				} else {
					// BackendReftable: write an odd-named table in common stack with null OID and badHeadTarget in wt1.
					if err := reference.Apply(ctx, wtStore,
						reference.Update{
							Name:    reference.MustNewName("HEAD"),
							NoDeref: true,
							New:     reference.SetSymbolic(reference.MustNewName("refs/tags/v1")),
						},
					); err != nil {
						t.Fatal(err)
					}
					commonStack := filepath.Join(commonGitDir, "reftable")
					listRaw, err := os.ReadFile(filepath.Join(commonStack, "tables.list"))
					if err != nil {
						t.Fatal(err)
					}
					curNames, err := reftable.ParseTablesList(listRaw)
					if err != nil {
						t.Fatal(err)
					}
					oddTbl, err := reftable.WriteTable(format, 99, 99, []reftable.RefRecord{
						{Name: "refs/heads/null-oid", UpdateIndex: 99, Type: reftable.RefTypeDirect, ID: nullID},
					}, nil, reftable.WriterOptions{})
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(commonStack, "odd.ref"), oddTbl, 0o644); err != nil {
						t.Fatal(err)
					}
					newList, err := reftable.FormatTablesList(append(curNames, "odd.ref"))
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(commonStack, "tables.list"), newList, 0o644); err != nil {
						t.Fatal(err)
					}

					_, stderrBytes, execErr := oracle.Execute(ctx, testoracle.RunRequest{
						Dir:  wtWork,
						Args: []string{"refs", "verify"},
					})
					if execErr == nil {
						t.Fatalf("expected native git refs verify to fail on damaged reftable repo, got nil error")
					}
					stderr := string(stderrBytes)
					for _, wantMsg := range []string{"badHeadTarget", "badRefOid", "badReftableTableName"} {
						if !strings.Contains(stderr, wantMsg) {
							t.Fatalf("native git refs verify stderr missing %q:\n%s", wantMsg, stderr)
						}
					}

					dmgRep, err := fsck.VerifyRefs(ctx, wtStore, check.Policy{}, fsck.DefaultRefVerifyOptions())
					if err != nil || !dmgRep.HasErrors() {
						t.Fatalf("Verify damaged reftable wt = (%+v, %v), want HasErrors", dmgRep, err)
					}
					badHead := dmgRep.FindingsFor(fsck.CheckBadHeadTarget)
					if len(badHead) != 1 || badHead[0].RefName != "worktrees/wt1/HEAD" {
						t.Fatalf("expected worktrees/wt1/HEAD badHeadTarget, got %+v", badHead)
					}
					if len(dmgRep.FindingsFor(fsck.CheckBadRefOid)) != 1 {
						t.Fatalf("expected 1 badRefOid, got %+v", dmgRep.Findings)
					}
					if len(dmgRep.FindingsFor(fsck.CheckBadReftableTableName)) != 1 {
						t.Fatalf("expected 1 badReftableTableName, got %+v", dmgRep.Findings)
					}
				}
			})
		}
	}
}
