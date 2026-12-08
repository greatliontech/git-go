//go:build gitgo_oracle

package gitignore_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

type oracleCheckIgnoreRecord struct {
	hasOrigin bool
	source    string
	line      int
	pattern   string
	negative  bool
	ignored   bool
	path      string
}

func writeOracleWorkFile(t *testing.T, repoDir, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func mirrorDirIntoTreeWorkspace(t *testing.T, repoDir string, format object.Format) *worktree.TreeWorkspace {
	t.Helper()
	ws := mustNewTreeWorkspace(t, format)
	err := filepath.WalkDir(repoDir, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if fullPath == repoDir {
			return nil
		}
		relOS, err := filepath.Rel(repoDir, fullPath)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if rel == ".git" || strings.HasPrefix(rel, ".git/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		st, err := os.Lstat(fullPath)
		if err != nil {
			return err
		}
		switch {
		case st.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(fullPath)
			if err != nil {
				return err
			}
			mustSymlinkWS(t, ws, rel, filepath.ToSlash(target))
		case st.IsDir():
			mustMkdirWS(t, ws, rel)
		case st.Mode().IsRegular():
			raw, err := os.ReadFile(fullPath)
			if err != nil {
				return err
			}
			mustWriteWSFile(t, ws, rel, string(raw))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("mirrorDirIntoTreeWorkspace: %v", err)
	}
	return ws
}

func loadOracleObjectsAndIndex(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	format object.Format,
) (object.Reader, index.Reader) {
	t.Helper()
	objs := newMemObjectStore(format)
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut != "" {
		for _, line := range strings.Split(batchOut, "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				t.Fatalf("unexpected cat-file batch line %q", line)
			}
			id, err := object.ParseID(format, fields[0])
			if err != nil {
				t.Fatalf("ParseID(%s): %v", fields[0], err)
			}
			kind, err := object.ParseKind(fields[1])
			if err != nil {
				t.Fatalf("ParseKind(%s): %v", fields[1], err)
			}
			raw := h.Run(ctx, repoDir, "cat-file", fields[1], fields[0])
			objs.putRawOverride(id, kind, raw)
		}
	}

	idxBytes, err := os.ReadFile(filepath.Join(repoDir, ".git", "index"))
	if errors.Is(err, os.ErrNotExist) {
		return objs, index.NewReader(nil)
	}
	if err != nil {
		t.Fatalf("read .git/index: %v", err)
	}
	decodedIdx, splitDelta, err := dirc.DecodeSplit(idxBytes, dirc.DecodeOptions{
		Format: format,
		File:   "index",
	})
	if err != nil {
		t.Fatalf("DecodeSplit(.git/index): %v", err)
	}
	if splitDelta != nil {
		t.Fatalf("unexpected split-index delta in oracle test fixture")
	}
	return objs, index.NewReader(decodedIdx)
}

func runOracleCheckIgnoreVerbose(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	noIndex bool,
	configs map[string]string,
	paths []string,
) []oracleCheckIgnoreRecord {
	t.Helper()
	var stdin bytes.Buffer
	for _, p := range paths {
		stdin.WriteString(p)
		stdin.WriteByte(0)
	}
	args := []string{"check-ignore"}
	if noIndex {
		args = append(args, "--no-index")
	}
	args = append(args, "--stdin", "-z", "-v", "-n")

	stdout, stderr, _ := h.Execute(ctx, testoracle.RunRequest{
		Dir:     repoDir,
		Args:    args,
		Stdin:   stdin.Bytes(),
		Configs: configs,
	})
	for _, errLine := range strings.Split(strings.TrimSpace(string(stderr)), "\n") {
		if errLine == "" {
			continue
		}
		if strings.HasPrefix(errLine, "warning: unable to access ") && strings.Contains(errLine, ".gitignore") {
			continue
		}
		t.Fatalf("unexpected check-ignore stderr:\n%s", string(stderr))
	}
	if len(stdout) == 0 || stdout[len(stdout)-1] != 0 {
		t.Fatalf("unexpected check-ignore -z stdout: %q", string(stdout))
	}
	rawFields := bytes.Split(stdout[:len(stdout)-1], []byte{0})
	if len(rawFields) != 4*len(paths) {
		t.Fatalf("got %d NUL fields for %d paths (%q)", len(rawFields), len(paths), string(stdout))
	}

	out := make([]oracleCheckIgnoreRecord, len(paths))
	for i := range paths {
		src := string(rawFields[4*i])
		lineStr := string(rawFields[4*i+1])
		pat := string(rawFields[4*i+2])
		gotPath := string(rawFields[4*i+3])
		if lineStr == "" && pat == "" && src == "" {
			out[i] = oracleCheckIgnoreRecord{path: gotPath}
			continue
		}
		lineNum, err := strconv.Atoi(lineStr)
		if err != nil {
			t.Fatalf("parse check-ignore line %q: %v", lineStr, err)
		}
		neg := strings.HasPrefix(pat, "!")
		out[i] = oracleCheckIgnoreRecord{
			hasOrigin: true,
			source:    src,
			line:      lineNum,
			pattern:   pat,
			negative:  neg,
			ignored:   !neg,
			path:      gotPath,
		}
	}
	return out
}

func TestOracleGitignoreConformanceSHA1AndSHA256(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-native-ignore",
		"REQ-worktree-rules-ignore-order",
		"REQ-worktree-rules-ignore-file-order",
		"REQ-worktree-rules-ignore-fallback",
		"REQ-worktree-rules-ignore-lines",
		"REQ-worktree-rules-ignore-comments",
		"REQ-worktree-rules-ignore-spaces",
		"REQ-worktree-rules-negation",
		"REQ-worktree-rules-escapes",
		"REQ-worktree-rules-directory-pattern",
		"REQ-worktree-rules-basename",
		"REQ-worktree-rules-anchored",
		"REQ-worktree-rules-prefix-match",
		"REQ-worktree-rules-case",
		"REQ-worktree-rules-parent-exclusion",
		"REQ-worktree-rules-parent-walk",
		"REQ-worktree-rules-ignore-origin",
		"REQ-worktree-rules-ignore-leading-link",
		"REQ-worktree-rules-link",
	)

	for _, tcFmt := range []struct {
		name   string
		format object.Format
		flag   string
	}{
		{"sha1", object.SHA1, "sha1"},
		{"sha256", object.SHA256, "sha256"},
	} {
		t.Run(tcFmt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h := testoracle.NewHarness(t)

			repoDir := filepath.Join(t.TempDir(), "repo")
			if err := os.MkdirAll(repoDir, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, repoDir, "init", "--object-format="+tcFmt.flag)

			// Configure user excludes file and repository info/exclude.
			userIgnorePath := filepath.Join(t.TempDir(), "user-ignore")
			userIgnoreBytes := []byte("*.user-ign\nshared-ext.txt\n")
			if err := os.WriteFile(userIgnorePath, userIgnoreBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			infoExcludeBytes := []byte("!shared-ext.txt\n*.local-ign\n")
			writeOracleWorkFile(t, repoDir, ".git/info/exclude", infoExcludeBytes)

			// Populate root and nested .gitignore files covering BOM, CRLF, escapes, spaces,
			// directory-only rules, parent exclusions, anchored/prefix rules, and final line without LF.
			writeOracleWorkFile(t, repoDir, ".gitignore", []byte(
				"\xef\xbb\xbf# root ignore\r\n"+
					"*.log   \r\n"+
					"!important.log\n"+
					"trailing-space\\   \n"+
					"\\#hashfile\n"+
					"\\!bangfile\n"+
					"build/\n"+
					"onlydir/\n"+
					"/root-anchored.txt\n"+
					"di**/b\n"+
					"dir/**/c",
			))
			writeOracleWorkFile(t, repoDir, "src/.gitignore", []byte(
				"*.tmp\n"+
					"!keep.tmp\n"+
					"sub/local-anchor.txt\n",
			))
			writeOracleWorkFile(t, repoDir, "src/sub/.gitignore", []byte(
				"*.tmp\n"+
					"!special.tmp\n",
			))
			// Child .gitignore inside excluded parent 'build/' must be ignored due to parent exclusion!
			writeOracleWorkFile(t, repoDir, "build/.gitignore", []byte("!rescued.o\n!*\n"))

			// Final .gitignore symlink must NOT be dereferenced as an ignore rule file.
			writeOracleWorkFile(t, repoDir, "secret-target.rules", []byte("*.via-symlink\n"))
			if err := os.MkdirAll(filepath.Join(repoDir, "symrule"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../secret-target.rules", filepath.Join(repoDir, "symrule", ".gitignore")); err != nil {
				t.Fatal(err)
			}

			// Leading symlink directory for refusal verification.
			if err := os.MkdirAll(filepath.Join(repoDir, "realdir"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("realdir", filepath.Join(repoDir, "leadlink")); err != nil {
				t.Fatal(err)
			}

			// Materialize directories and files on disk so check-ignore observes directory subjects.
			for _, dirRel := range []string{"build", "build/nested", "onlydir", "src/onlydir"} {
				if err := os.MkdirAll(filepath.Join(repoDir, filepath.FromSlash(dirRel)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			querySpecs := []struct {
				path  string
				isDir bool
			}{
				{"app.log", false},
				{"important.log", false},
				{"src/debug.log", false},
				{"src/important.log", false},
				{"trailing-space ", false},
				{"#hashfile", false},
				{"!bangfile", false},
				{"build", true},
				{"build/rescued.o", false},
				{"build/nested/file.txt", false},
				{"onlydir", true},
				{"src/onlydir", true},
				{"notdir-file", false},
				{"root-anchored.txt", false},
				{"src/root-anchored.txt", false},
				{"di/b", false},
				{"dir/b", false},
				{"dir/c", false},
				{"dir/x/y/c", false},
				{"src/a.tmp", false},
				{"src/keep.tmp", false},
				{"src/sub/a.tmp", false},
				{"src/sub/keep.tmp", false},
				{"src/sub/special.tmp", false},
				{"src/sub/local-anchor.txt", false},
				{"foo.user-ign", false},
				{"foo.local-ign", false},
				{"shared-ext.txt", false},
				{"symrule/test.via-symlink", false},
				{"APP.LOG", false},
				{"src/A.TMP", false},
				{"src/sub/LOCAL-ANCHOR.TXT", false},
			}
			for _, q := range querySpecs {
				if !q.isDir {
					writeOracleWorkFile(t, repoDir, q.path, []byte("x\n"))
				}
			}

			ws := mirrorDirIntoTreeWorkspace(t, repoDir, tcFmt.format)
			userSrc := gitignore.NewBytesSource(gitignore.SourceUser, userIgnorePath, userIgnoreBytes)
			localSrc := gitignore.NewBytesSource(gitignore.SourceLocal, ".git/info/exclude", infoExcludeBytes)
			stdExts := gitignore.ExpandExternalEntries([]gitignore.ExternalEntry{gitignore.StandardExcludes()}, userSrc, localSrc)

			queryPaths := make([]string, len(querySpecs))
			for i, q := range querySpecs {
				queryPaths[i] = q.path
			}

			for _, caseFold := range []bool{false, true} {
				cfgMap := map[string]string{
					"core.excludesFile": userIgnorePath,
					"core.ignoreCase":   strconv.FormatBool(caseFold),
				}
				oracleRecs := runOracleCheckIgnoreVerbose(t, ctx, h, repoDir, true, cfgMap, queryPaths)

				m, err := gitignore.NewMatcher(ctx, gitignore.Options{
					Tree:            gitignore.WorkspaceTreeSource(ws),
					ExternalSources: stdExts,
					CaseFold:        caseFold,
				})
				if err != nil {
					t.Fatalf("NewMatcher(caseFold=%v): %v", caseFold, err)
				}

				for i, q := range querySpecs {
					want := oracleRecs[i]
					got, err := m.Check(ctx, q.path, q.isDir)
					if err != nil {
						t.Fatalf("caseFold=%v Check(%q, isDir=%v): %v", caseFold, q.path, q.isDir, err)
					}
					if got.Ignored != want.ignored || got.HasOrigin != want.hasOrigin {
						t.Fatalf("caseFold=%v %q: got (ignored=%v, hasOrigin=%v, origin=%+v), oracle=%+v",
							caseFold, q.path, got.Ignored, got.HasOrigin, got.Origin, want)
					}
					if want.hasOrigin {
						if got.Origin.Source != want.source ||
							got.Origin.Line != want.line ||
							got.Origin.Pattern != want.pattern ||
							got.Origin.Negative != want.negative {
							t.Fatalf("caseFold=%v %q origin mismatch:\ngot   =%+v\noracle=%+v",
								caseFold, q.path, got.Origin, want)
						}
					}
				}
			}

			// Leading symlink path must be refused by both oracle check-ignore and Matcher.Check.
			if _, _, lErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:  repoDir,
				Args: []string{"check-ignore", "--no-index", "leadlink/inside.txt"},
			}); lErr == nil {
				t.Fatal("expected oracle check-ignore to refuse path beyond a symbolic link")
			}
			mLink, err := gitignore.NewMatcher(ctx, gitignore.Options{
				Tree: gitignore.WorkspaceTreeSource(ws),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mLink.Check(ctx, "leadlink/inside.txt", false); !errors.Is(err, worktree.ErrNoEntry) {
				t.Fatalf("Matcher.Check(leadlink/inside.txt) = %v, want worktree.ErrNoEntry", err)
			}

			// Interleaved ls-files -o -i -z ordering across -X before, --exclude-standard, -X after, and --exclude.
			beforeFile := filepath.Join(t.TempDir(), "before.ignore")
			afterFile := filepath.Join(t.TempDir(), "after.ignore")
			if err := os.WriteFile(beforeFile, []byte("order-*.dat\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(afterFile, []byte("!order-after.dat\norder-inline.dat\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			orderFiles := []string{"order-before.dat", "order-after.dat", "order-inline.dat", "order-cli-exc.dat"}
			for _, f := range orderFiles {
				writeOracleWorkFile(t, repoDir, f, []byte("data\n"))
			}

			lsOut := h.RunWith(ctx, testoracle.RunRequest{
				Dir: repoDir,
				Configs: map[string]string{
					"core.excludesFile": userIgnorePath,
				},
				Args: []string{
					"ls-files", "-o", "-i", "-z",
					"-X", beforeFile,
					"--exclude-standard",
					"-X", afterFile,
					"--exclude=!order-inline.dat",
					"--exclude=order-cli-exc.dat",
				},
			})
			var oracleIgnoredSet []string
			for _, item := range bytes.Split(lsOut, []byte{0}) {
				if len(item) > 0 {
					oracleIgnoredSet = append(oracleIgnoredSet, string(item))
				}
			}

			wsOrder := mirrorDirIntoTreeWorkspace(t, repoDir, tcFmt.format)
			mOrder, err := gitignore.NewMatcher(ctx, gitignore.Options{
				Tree: gitignore.WorkspaceTreeSource(wsOrder),
				InlineSources: []gitignore.InlineSource{
					{Name: "--exclude option", Patterns: []string{"!order-inline.dat", "order-cli-exc.dat"}},
				},
				ExternalSources: gitignore.ExpandExternalEntries(
					[]gitignore.ExternalEntry{
						gitignore.ExplicitExternal(gitignore.NewBytesSource(gitignore.SourceExternal, beforeFile, []byte("order-*.dat\n"))),
						gitignore.StandardExcludes(),
						gitignore.ExplicitExternal(gitignore.NewBytesSource(gitignore.SourceExternal, afterFile, []byte("!order-after.dat\norder-inline.dat\n"))),
					},
					userSrc,
					localSrc,
				),
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range orderFiles {
				gotIg, err := mOrder.IsIgnored(ctx, f, false)
				if err != nil {
					t.Fatalf("IsIgnored(%s): %v", f, err)
				}
				wantIg := slices.Contains(oracleIgnoredSet, f)
				if gotIg != wantIg {
					t.Fatalf("ls-files order check %q: got %v, oracle %v (all=%v)", f, gotIg, wantIg, oracleIgnoredSet)
				}
			}

			// Skip-worktree .gitignore fallback conformance: stage .gitignore and skipsub/.gitignore,
			// mark --skip-worktree on .gitignore (leaving skipsub/.gitignore without skip-worktree),
			// remove both from working tree, and verify against oracle check-ignore and ls-files!
			skipRepo := filepath.Join(t.TempDir(), "skip-repo")
			if err := os.MkdirAll(skipRepo, 0o755); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, skipRepo, "init", "--object-format="+tcFmt.flag)
			writeOracleWorkFile(t, skipRepo, ".gitignore", []byte("*.skiproot\n!keep.skiproot\n"))
			writeOracleWorkFile(t, skipRepo, "noskip/.gitignore", []byte("*.noskip\n"))
			h.Run(ctx, skipRepo, "add", ".gitignore", "noskip/.gitignore")
			h.Run(ctx, skipRepo, "update-index", "--skip-worktree", ".gitignore")
			if err := os.Remove(filepath.Join(skipRepo, ".gitignore")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(skipRepo, "noskip", ".gitignore")); err != nil {
				t.Fatal(err)
			}
			skipCandidates := []string{"a.skiproot", "keep.skiproot", "noskip/b.noskip", "plain.txt"}
			for _, c := range skipCandidates {
				writeOracleWorkFile(t, skipRepo, c, []byte("u\n"))
			}

			skipObjs, skipIdx := loadOracleObjectsAndIndex(t, ctx, h, skipRepo, tcFmt.format)
			skipWS := mirrorDirIntoTreeWorkspace(t, skipRepo, tcFmt.format)
			mSkip, err := gitignore.NewMatcher(ctx, gitignore.Options{
				Tree: gitignore.FallbackTreeSource(
					gitignore.WorkspaceTreeSource(skipWS),
					gitignore.IndexSkipWorktreeSource(skipIdx, skipObjs),
				),
			})
			if err != nil {
				t.Fatal(err)
			}

			skipOracleRecs := runOracleCheckIgnoreVerbose(t, ctx, h, skipRepo, false, nil, skipCandidates)
			for i, cand := range skipCandidates {
				want := skipOracleRecs[i]
				got, err := mSkip.Check(ctx, cand, false)
				if err != nil {
					t.Fatalf("mSkip.Check(%q): %v", cand, err)
				}
				if got.Ignored != want.ignored || got.HasOrigin != want.hasOrigin {
					t.Fatalf("skip-worktree %q: got %+v, oracle %+v", cand, got, want)
				}
				if want.hasOrigin && (got.Origin.Source != want.source || got.Origin.Line != want.line || got.Origin.Pattern != want.pattern || got.Origin.Negative != want.negative) {
					t.Fatalf("skip-worktree %q origin mismatch: got %+v, oracle %+v", cand, got.Origin, want)
				}
			}
		})
	}
}
