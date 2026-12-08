//go:build gitgo_oracle

package submodule_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleGitFsckSubmoduleSafetyAgreement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-declarations",
	)

	cases := []struct {
		label      string
		gitmodules string
		wantSafe   bool
	}{
		{
			label:      "valid-declaration",
			gitmodules: "[submodule \"good/sub\"]\n\tpath = good/sub\n\turl = ./bar/baz/foo.git\n",
			wantSafe:   true,
		},
		{
			label:      "empty-name",
			gitmodules: "[submodule \"\"]\n\tpath = evil\n\turl = https://example.com/evil.git\n",
			wantSafe:   false,
		},
		{
			label:      "dotdot-slash-name",
			gitmodules: "[submodule \"../evil\"]\n\tpath = evil\n\turl = https://example.com/evil.git\n",
			wantSafe:   false,
		},
		{
			label:      "dotdot-backslash-name",
			gitmodules: "[submodule \"..\\\\evil\"]\n\tpath = evil\n\turl = https://example.com/evil.git\n",
			wantSafe:   false,
		},
		{
			label:      "dash-path",
			gitmodules: "[submodule \"evil\"]\n\tpath = -evil\n\turl = https://example.com/evil.git\n",
			wantSafe:   false,
		},
		{
			label:      "dash-url",
			gitmodules: "[submodule \"evil\"]\n\tpath = evil\n\turl = -a./foo\n",
			wantSafe:   false,
		},
		{
			label:      "percent-newline-relative-url",
			gitmodules: "[submodule \"evil\"]\n\tpath = evil\n\turl = ./%0ahost=evil/foo.git\n",
			wantSafe:   false,
		},
		{
			label:      "duplicate-second-unsafe-url",
			gitmodules: "[submodule \"evil\"]\n\tpath = evil\n\turl = https://example.com/good.git\n\turl = ./%0ahost=evil/foo.git\n",
			wantSafe:   false,
		},
		{
			label:      "dotdot-colon-url",
			gitmodules: "[submodule \"evil\"]\n\tpath = evil\n\turl = ../../:localhost:8080/foo.git\n",
			wantSafe:   false,
		},
		{
			label:      "unnormalizable-https-url",
			gitmodules: "[submodule \"evil\"]\n\tpath = evil\n\turl = https:///example.com/foo.git\n",
			wantSafe:   false,
		},
		{
			label:      "command-update",
			gitmodules: "[submodule \"evil\"]\n\tpath = evil\n\turl = https://example.com/evil.git\n\tupdate = !evil\n",
			wantSafe:   false,
		},
	}

	for _, fmtCase := range []struct {
		name   string
		format object.Format
		flag   string
	}{
		{"sha1", object.SHA1, "sha1"},
		{"sha256", object.SHA256, "sha256"},
	} {
		t.Run(fmtCase.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h := testoracle.NewHarness(t)

			for _, tc := range cases {
				repoDir := filepath.Join(t.TempDir(), tc.label)
				if err := os.MkdirAll(repoDir, 0o755); err != nil {
					t.Fatal(err)
				}
				h.Run(ctx, repoDir, "init", "--object-format="+fmtCase.flag)

				blobHex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte(tc.gitmodules), "hash-object", "-w", "--stdin")))
				treeSpec := "100644 blob " + blobHex + "\t.gitmodules\n"
				_ = strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte(treeSpec), "mktree")))

				_, stderr, execErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:  repoDir,
					Args: []string{"fsck", "--full"},
				})
				oracleSafe := execErr == nil

				parsed, err := submodule.ParseDeclarations([]byte(tc.gitmodules), submodule.ParseOptions{FirstWins: true})
				if err != nil {
					t.Fatalf("%s: ParseDeclarations failed: %v", tc.label, err)
				}
				decls := parsed.Declarations()
				if len(decls) != 1 {
					t.Fatalf("%s: got %d declarations, want 1", tc.label, len(decls))
				}
				gotSafe := decls[0].Safe()
				if gotSafe != tc.wantSafe || oracleSafe != tc.wantSafe {
					t.Fatalf("%s: gotSafe=%v, oracleSafe=%v (err=%v, stderr=%s), want %v",
						tc.label, gotSafe, oracleSafe, execErr, string(stderr), tc.wantSafe)
				}
			}
		})
	}
}

func TestOracleEncodedGitDirSelectionAndNestedSubmodules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-gitdir-default",
		"REQ-submodule-gitdir-validation",
	)

	fileAllow := map[string]string{"protocol.file.allow": "always"}

	for _, fmtCase := range []struct {
		name   string
		format object.Format
		flag   string
	}{
		{"sha1", object.SHA1, "sha1"},
		{"sha256", object.SHA256, "sha256"},
	} {
		t.Run(fmtCase.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h := testoracle.NewHarness(t)

			root := t.TempDir()
			childRepo := filepath.Join(root, "child")
			if err := os.MkdirAll(childRepo, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, childRepo, "init", "-b", "main", "--object-format="+fmtCase.flag)
			if err := os.WriteFile(filepath.Join(childRepo, "f.txt"), []byte("v1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, childRepo, "add", "f.txt")
			h.Run(ctx, childRepo, "commit", "-m", "init")

			superRepo := filepath.Join(root, "super")
			if err := os.MkdirAll(superRepo, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, superRepo, "init", "-b", "main", "--object-format="+fmtCase.flag)
			h.Run(ctx, superRepo, "config", "core.repositoryformatversion", "1")
			h.Run(ctx, superRepo, "config", "extensions.submodulePathConfig", "true")

			existingMappings := make(map[string]string)
			var existingRepos []string

			for _, step := range []struct {
				subName string
				subPath string
			}{
				{"hippo", "thing1"},
				{"hippo/hooks", "thing2"},
				{"nested/sub", "nested/sub"},
				{"nested%2fsub", "nested%2fsub"},
			} {
				selLeaf, selMapping, err := submodule.SelectDefaultGitDir(step.subName, fmtCase.format, submodule.CandidateState{
					ExistingMappings:    existingMappings,
					ExistingModuleRepos: existingRepos,
				}, nil)
				if err != nil {
					t.Fatalf("SelectDefaultGitDir(%q): %v", step.subName, err)
				}
				if err := submodule.ValidateConfiguredGitDir(step.subName, "submodule."+step.subName+".gitdir", selMapping); err != nil {
					t.Fatalf("ValidateConfiguredGitDir(%q): %v", selMapping, err)
				}

				h.RunWith(ctx, testoracle.RunRequest{
					Dir:     superRepo,
					Configs: fileAllow,
					Args:    []string{"submodule", "add", "--name", step.subName, childRepo, step.subPath},
				})

				gotCfg := h.RunTrimmed(ctx, superRepo, "config", "submodule."+step.subName+".gitdir")
				if err := submodule.ValidateConfiguredGitDir(step.subName, "submodule."+step.subName+".gitdir", gotCfg); err != nil {
					t.Fatalf("native config gitdir %q failed ValidateConfiguredGitDir: %v", gotCfg, err)
				}

				helperOut := h.RunTrimmed(ctx, superRepo, "submodule--helper", "gitdir", step.subName)
				realSuper, err := filepath.EvalSymlinks(superRepo)
				if err != nil {
					t.Fatal(err)
				}
				realHelper, err := filepath.EvalSymlinks(filepath.Join(superRepo, helperOut))
				if filepath.IsAbs(helperOut) {
					realHelper, err = filepath.EvalSymlinks(helperOut)
				}
				if err != nil {
					t.Fatalf("EvalSymlinks(helperOut=%q): %v", helperOut, err)
				}

				view := submodule.ViewPaths{
					WorktreeRoot: filepath.ToSlash(realSuper),
					GitDir:       filepath.ToSlash(filepath.Join(realSuper, ".git")),
				}
				resolved, err := submodule.ResolveGitDirMapping(gotCfg, view)
				if err != nil {
					t.Fatalf("ResolveGitDirMapping(%q): %v", gotCfg, err)
				}
				if filepath.ToSlash(realHelper) != resolved {
					t.Fatalf("submodule--helper gitdir(%q) = %q, want %q",
						step.subName, filepath.ToSlash(realHelper), resolved)
				}

				existingMappings[step.subName] = selMapping
				existingRepos = append(existingRepos, selLeaf)
			}

			// Verify reverse interop: a collision-disambiguated mapping chosen by
			// SelectDefaultGitDir (e.g., "hippo-1") written into config is accepted
			// and resolved identically by native `git submodule--helper gitdir`.
			collLeaf, collMapping, err := submodule.SelectDefaultGitDir("hippo", fmtCase.format, submodule.CandidateState{
				ExistingMappings:    map[string]string{"other": ".git/modules/hippo"},
				ExistingModuleRepos: []string{"hippo"},
			}, nil)
			if err != nil || collLeaf != "hippo-1" || collMapping != ".git/modules/hippo-1" {
				t.Fatalf("collision SelectDefaultGitDir(hippo) = (%q, %q, %v)", collLeaf, collMapping, err)
			}
			h.Run(ctx, superRepo, "config", "submodule.collided.gitdir", collMapping)
			collHelper := h.RunTrimmed(ctx, superRepo, "submodule--helper", "gitdir", "collided")
			realSuper, err := filepath.EvalSymlinks(superRepo)
			if err != nil {
				t.Fatal(err)
			}
			wantCollResolved, err := submodule.ResolveGitDirMapping(collMapping, submodule.ViewPaths{
				WorktreeRoot: filepath.ToSlash(realSuper),
				GitDir:       filepath.ToSlash(filepath.Join(realSuper, ".git")),
			})
			if err != nil {
				t.Fatalf("ResolveGitDirMapping(%q): %v", collMapping, err)
			}
			gotCollResolved := filepath.ToSlash(filepath.Clean(filepath.Join(realSuper, collHelper)))
			if filepath.IsAbs(collHelper) {
				gotCollResolved = filepath.ToSlash(filepath.Clean(collHelper))
			}
			if gotCollResolved != wantCollResolved {
				t.Fatalf("reverse interop submodule--helper gitdir(collided) = %q, want %q", gotCollResolved, wantCollResolved)
			}
		})
	}
}

func TestOracleRelativeURLAndAbsorbGitDirsAgreement(t *testing.T) {
	t.Parallel()

	fileAllow := map[string]string{"protocol.file.allow": "always"}

	for _, fmtCase := range []struct {
		name   string
		format object.Format
		flag   string
	}{
		{"sha1", object.SHA1, "sha1"},
		{"sha256", object.SHA256, "sha256"},
	} {
		t.Run(fmtCase.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h := testoracle.NewHarness(t)

			root := t.TempDir()
			realRoot, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}

			// 1. Relative URL resolution in `git submodule init` & `git submodule sync` across HTTP, SCP,
			// absolute path, and relative local path with nested submodule "a/b" (upPath = "../../").
			for i, tc := range []struct {
				originURL string
				relURL    string
				subPath   string
			}{
				{"https://example.com/org/super.git", "../sub.git", "a/b"},
				{"user@host:dir/super.git", "../sub.git", "a/b"},
				{"user@host:dir/super.git", "../../sub.git", "sub"},
				{"user@host:/", "./sub.git", "a/b"},
				{"user@host:/", "../sub.git", "sub"},
				{filepath.ToSlash(filepath.Join(realRoot, "srv/super.git")), "./child/sub.git", "a/b"},
				{"../remotes/super.git", "../sub.git", "a/b"},
			} {
				repoDir := filepath.Join(realRoot, "relcase-"+string(rune('a'+i)))
				if err := os.MkdirAll(repoDir, 0o755); err != nil {
					t.Fatal(err)
				}
				h.Run(ctx, repoDir, "init", "-b", "main", "--object-format="+fmtCase.flag)
				h.Run(ctx, repoDir, "config", "remote.origin.url", tc.originURL)

				// Create populated in-place submodule at subPath so `git submodule sync` also writes child remote.origin.url,
				// and `git submodule absorbgitdirs` can relocate it!
				childWT := filepath.Join(repoDir, filepath.FromSlash(tc.subPath))
				if err := os.MkdirAll(childWT, 0o755); err != nil {
					t.Fatal(err)
				}
				h.Run(ctx, childWT, "init", "-b", "main", "--object-format="+fmtCase.flag)
				if err := os.WriteFile(filepath.Join(childWT, "c.txt"), []byte("x\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				h.Run(ctx, childWT, "add", "c.txt")
				h.Run(ctx, childWT, "commit", "-m", "sub")
				h.Run(ctx, childWT, "remote", "add", "origin", "https://placeholder.invalid/old.git")

				h.Run(ctx, repoDir, "add", tc.subPath)
				gmBytes, err := submodule.SetDeclaration(ctx, nil, submodule.DeclarationEdit{
					Name: tc.subPath,
					Path: tc.subPath,
					URL:  tc.relURL,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repoDir, ".gitmodules"), gmBytes, 0o644); err != nil {
					t.Fatal(err)
				}

				h.RunWith(ctx, testoracle.RunRequest{
					Dir:     repoDir,
					Configs: fileAllow,
					Args:    []string{"submodule", "init"},
				})
				h.RunWith(ctx, testoracle.RunRequest{
					Dir:     repoDir,
					Configs: fileAllow,
					Args:    []string{"submodule", "sync"},
				})

				gotParentURL := h.RunTrimmed(ctx, repoDir, "config", "submodule."+tc.subPath+".url")
				wantParentURL, err := submodule.ResolveRelativeURL(tc.originURL, tc.relURL, "")
				if err != nil {
					t.Fatalf("ResolveRelativeURL(parent): %v", err)
				}
				if gotParentURL != wantParentURL {
					t.Fatalf("parent URL (%q, %q) = %q, want %q", tc.originURL, tc.relURL, gotParentURL, wantParentURL)
				}

				upPath, err := submodule.UpPath(tc.subPath)
				if err != nil {
					t.Fatal(err)
				}
				gotChildURL := h.RunTrimmed(ctx, childWT, "config", "remote.origin.url")
				wantChildURL, err := submodule.ResolveRelativeURL(tc.originURL, tc.relURL, upPath)
				if err != nil {
					t.Fatalf("ResolveRelativeURL(child): %v", err)
				}
				if gotChildURL != wantChildURL {
					t.Fatalf("child remote.origin.url (%q, %q, up=%q) = %q, want %q",
						tc.originURL, tc.relURL, upPath, gotChildURL, wantChildURL)
				}

				// 2. Absorb in-place submodule gitdir and compare .git gitfile bytes and core.worktree byte-for-byte!
				h.Run(ctx, repoDir, "submodule", "absorbgitdirs")

				gotGitfile, err := os.ReadFile(filepath.Join(childWT, ".git"))
				if err != nil {
					t.Fatalf("read absorbed .git file: %v", err)
				}
				gotCoreWorktree := h.RunTrimmed(ctx, childWT, "config", "core.worktree")

				absorbedGitDir := filepath.ToSlash(filepath.Join(repoDir, ".git", "modules", filepath.FromSlash(tc.subPath)))
				wantGitfile, wantCoreWorktree, err := submodule.FormatAbsorbedLinks(
					filepath.ToSlash(repoDir),
					tc.subPath,
					absorbedGitDir,
				)
				if err != nil {
					t.Fatalf("FormatAbsorbedLinks: %v", err)
				}
				if string(gotGitfile) != string(wantGitfile) {
					t.Fatalf("absorbed .git file = %q, want %q", string(gotGitfile), string(wantGitfile))
				}
				if gotCoreWorktree != wantCoreWorktree {
					t.Fatalf("absorbed core.worktree = %q, want %q", gotCoreWorktree, wantCoreWorktree)
				}
			}

			// 3. DefaultPathFromURL agrees with `git submodule add <url>` omitting explicit path.
			bareSrc := filepath.Join(realRoot, "derived-lib.git")
			if err := os.MkdirAll(bareSrc, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, bareSrc, "init", "--bare", "-b", "main", "--object-format="+fmtCase.flag)
			seedWT := filepath.Join(realRoot, "seed-wt")
			if err := os.MkdirAll(seedWT, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, seedWT, "init", "-b", "main", "--object-format="+fmtCase.flag)
			if err := os.WriteFile(filepath.Join(seedWT, "s.txt"), []byte("seed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, seedWT, "add", "s.txt")
			h.Run(ctx, seedWT, "commit", "-m", "seed")
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:     seedWT,
				Configs: fileAllow,
				Args:    []string{"push", bareSrc, "HEAD:refs/heads/main"},
			})

			autoPathRepo := filepath.Join(realRoot, "autopath")
			if err := os.MkdirAll(autoPathRepo, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, autoPathRepo, "init", "-b", "main", "--object-format="+fmtCase.flag)
			rawBareURL := filepath.ToSlash(bareSrc) + "/"
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:     autoPathRepo,
				Configs: fileAllow,
				Args:    []string{"submodule", "add", rawBareURL},
			})
			wantDefaultPath, err := submodule.DefaultPathFromURL(rawBareURL)
			if err != nil {
				t.Fatalf("DefaultPathFromURL(%q): %v", rawBareURL, err)
			}
			gotDefaultPath := h.RunTrimmed(ctx, autoPathRepo, "config", "-f", ".gitmodules", "submodule."+wantDefaultPath+".path")
			if gotDefaultPath != wantDefaultPath {
				t.Fatalf("default path from URL = %q, want %q", gotDefaultPath, wantDefaultPath)
			}
		})
	}
}
