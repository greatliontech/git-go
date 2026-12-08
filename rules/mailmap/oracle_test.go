//go:build gitgo_oracle

package mailmap_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func writeOracleFile(t *testing.T, dir, rel string, content []byte) string {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

func mirrorWorktreeDir(t *testing.T, repoDir string, format object.Format) *worktree.TreeWorkspace {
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
		t.Fatalf("mirrorWorktreeDir: %v", err)
	}
	return ws
}

func loadOracleObjects(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	format object.Format,
) *memObjectStore {
	t.Helper()
	objs := newMemObjectStore(format)
	batchOut := h.RunTrimmed(ctx, repoDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	if batchOut == "" {
		return objs
	}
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
	return objs
}

func newOracleBlobResolver(
	h *testoracle.Harness,
	repoDir string,
	format object.Format,
	objs *memObjectStore,
) mailmap.BlobResolver {
	return mailmap.BlobResolverFunc(func(ctx context.Context, spec string) (object.Object, bool, error) {
		stdout, _, err := h.Execute(ctx, testoracle.RunRequest{
			Dir:  repoDir,
			Args: []string{"rev-parse", "--verify", "--quiet", spec},
		})
		if err != nil {
			return nil, false, nil
		}
		id, pErr := object.ParseID(format, strings.TrimSpace(string(stdout)))
		if pErr != nil {
			return nil, false, pErr
		}
		obj, oErr := objs.Object(ctx, id)
		if oErr != nil {
			return nil, false, oErr
		}
		return obj, true, nil
	})
}

func newOSFileOpener(path string) mailmap.FileOpener {
	return mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
		f, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return f, true, nil
	})
}

func formatContactLine(id mailmap.Identity) string {
	if id.Name != "" {
		return id.Name + " <" + id.Email + ">"
	}
	return "<" + id.Email + ">"
}

func assertOracleCheckMailmapMatches(
	t *testing.T,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	configs map[string]string,
	m *mailmap.Mailmap,
	queries []mailmap.Identity,
) {
	t.Helper()
	var stdin bytes.Buffer
	wantLines := make([]string, len(queries))
	for i, q := range queries {
		stdin.WriteString(formatContactLine(q))
		stdin.WriteByte('\n')
		wantLines[i] = formatContactLine(m.MapIdentity(q.Name, q.Email))
	}
	stdout := h.RunWith(ctx, testoracle.RunRequest{
		Dir:     repoDir,
		Args:    []string{"check-mailmap", "--stdin"},
		Stdin:   stdin.Bytes(),
		Configs: configs,
	})
	rawOut := strings.TrimSuffix(string(stdout), "\n")
	var gotLines []string
	if rawOut != "" {
		gotLines = strings.Split(rawOut, "\n")
	}
	if !slices.Equal(gotLines, wantLines) {
		t.Fatalf("check-mailmap mismatch:\noracle: %q\ngit-go: %q", gotLines, wantLines)
	}
}

func TestOracleMailmapGrammarMatchingAndSourcesSHA1AndSHA256(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-order",
		"REQ-mailmap-bare",
		"REQ-mailmap-absent",
		"REQ-mailmap-source-type",
		"REQ-mailmap-links",
		"REQ-mailmap-file-lines",
		"REQ-mailmap-blob-lines",
		"REQ-mailmap-comment",
		"REQ-mailmap-pair",
		"REQ-mailmap-forms",
		"REQ-mailmap-parse-fallback",
		"REQ-mailmap-match",
		"REQ-mailmap-simple-order",
		"REQ-mailmap-specific-order",
		"REQ-mailmap-specific",
		"REQ-mailmap-once",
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
			baseDir := t.TempDir()
			repoDir := filepath.Join(baseDir, "repo")
			if err := os.MkdirAll(repoDir, 0o755); err != nil {
				t.Fatal(err)
			}

			h.Run(ctx, repoDir, "init", "--initial-branch=main", "--object-format="+tcFmt.flag)
			writeOracleFile(t, repoDir, "README.md", []byte("seed\n"))
			h.Run(ctx, repoDir, "add", "README.md")
			h.Run(ctx, repoDir, "commit", "-m", "initial")

			// 1. Grammar, comments, VT/FF preservation, untrimmed email, empty
			//    second pair, case-insensitivity without Unicode folding,
			//    simple/specific ordering, and single-pass non-transitivity.
			grammarMap := strings.Join([]string{
				"# full-line comment <comment@x>",
				"",
				"  #NotComment <hash@x>",
				"; SemiName <semi@x>",
				"HashEmail <he@x> <#@x>",
				"MidHash <mh@x> <d@e#x>",
				"\vVT Name\f <vt-new@x> \vOld VT\f <vt-old@x>",
				"Untrimmed <untrim@x  > < a@space.x >",
				"InternalSpace <is@x> F  F <f@space.x>",
				"Ah <ah@x> <>",
				"Bee <bee@x> <>",
				"Cee <> <cee@x>",
				"<noop@x>",
				"FallbackName <fb@x> trailing without angle brackets",
				"PreservedCase <CANON@Example.COM> OldCase <oldcase@example.com>",
				"Accented <acc@x> Émile <é@x>",
				"SpecWins <spec@x> Target <order@x>",
				"GenericOrder <gen@x> <order@x>",
				"FirstSimple <fs@x> <merge@x>",
				"OnlySimpleName <merge@x>",
				"OverwrittenSpec <os1@x> SpecDup <dup@x>",
				"<os2@x> specdup <DUP@x>",
				"StepB <b@chain.x> StepA <a@chain.x>",
				"StepC <c@chain.x> StepB <b@chain.x>",
			}, "\n") + "\n"
			writeOracleFile(t, repoDir, ".mailmap", []byte(grammarMap))

			wsGrammar := mirrorWorktreeDir(t, repoDir, tcFmt.format)
			mGrammar, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree: wsGrammar,
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(grammar): %v", err)
			}

			grammarQueries := []mailmap.Identity{
				{Name: "CommentUser", Email: "comment@x"},
				{Name: "Anyone", Email: "hash@x"},
				{Name: "Anyone", Email: "semi@x"},
				{Name: "Anyone", Email: "#@x"},
				{Name: "Anyone", Email: "d@e#x"},
				{Name: "\vOld VT\f", Email: "vt-old@x"},
				{Name: "Plain", Email: "vt-old@x"},
				{Name: "A", Email: "a@space.x"},
				{Name: "A", Email: " a@space.x "},
				{Name: "F  F", Email: "f@space.x"},
				{Name: "F   F", Email: "f@space.x"},
				{Name: "EmptyAddr", Email: ""},
				{Name: "", Email: ""},
				{Name: "CeeInput", Email: "cee@x"},
				{Name: "NoopInput", Email: "noop@x"},
				{Name: "", Email: "noop@x"},
				{Name: "FB", Email: "fb@x"},
				{Name: "OLDCASE", Email: "OLDCASE@EXAMPLE.COM"},
				{Name: "ÉMILE", Email: "é@X"},
				{Name: "émile", Email: "é@x"},
				{Name: "target", Email: "ORDER@X"},
				{Name: "Other", Email: "ORDER@X"},
				{Name: "Anyone", Email: "MERGE@X"},
				{Name: "SpecDup", Email: "dup@x"},
				{Name: "StepA", Email: "a@chain.x"},
			}
			assertOracleCheckMailmapMatches(t, ctx, h, repoDir, nil, mGrammar, grammarQueries)

			// 2. Multi-source compatibility precedence (.mailmap -> mailmap.blob -> mailmap.file),
			//    blobs without trailing newline, missing sources, and long lines (>1023 bytes)
			//    parsed consistently without fixed chunk truncation.
			longName := strings.Repeat("L", 1200)
			longSingleLine := longName + " <long-new@x> LongOld <long-old@x>"

			h.Run(ctx, repoDir, "checkout", "-b", "map")
			writeOracleFile(t, repoDir, "no-newline", []byte("BlobOverride <blob@x> <shared@x>"))
			writeOracleFile(t, repoDir, "long-map", []byte(longSingleLine))
			h.Run(ctx, repoDir, "add", "no-newline", "long-map")
			h.Run(ctx, repoDir, "commit", "-m", "mailmap blobs")
			h.Run(ctx, repoDir, "checkout", "main")

			writeOracleFile(t, repoDir, ".mailmap", []byte("WorktreeBase <wt@x> <shared@x>\nWorktreeOnly <wtonly@x> <wtonly-old@x>\n"))
			extFilePath := writeOracleFile(t, baseDir, "external.map", []byte("ExternalFinal <ext@x> <shared@x>\n"))
			longFilePath := writeOracleFile(t, baseDir, "long-file.map", []byte(longSingleLine))

			objs := loadOracleObjects(t, ctx, h, repoDir, tcFmt.format)
			resolver := newOracleBlobResolver(h, repoDir, tcFmt.format, objs)
			wsMulti := mirrorWorktreeDir(t, repoDir, tcFmt.format)

			// 2a. Worktree + Blob (no trailing LF) without external file: Blob wins.
			mBlobOverWT, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree:     wsMulti,
				Objects:      objs,
				BlobSpec:     opt.Of("map:no-newline"),
				BlobResolver: resolver,
				File:         newOSFileOpener(filepath.Join(baseDir, "missing.map")),
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(blob over wt): %v", err)
			}
			assertOracleCheckMailmapMatches(t, ctx, h, repoDir, map[string]string{
				"mailmap.blob": "map:no-newline",
				"mailmap.file": filepath.Join(baseDir, "missing.map"),
			}, mBlobOverWT, []mailmap.Identity{
				{Name: "Orig", Email: "shared@x"},
				{Name: "Orig", Email: "wtonly-old@x"},
			})

			// 2b. Worktree + Blob + File: File wins over Blob and Worktree.
			mFileOverBlob, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree:     wsMulti,
				Objects:      objs,
				BlobSpec:     opt.Of("map:no-newline"),
				BlobResolver: resolver,
				File:         newOSFileOpener(extFilePath),
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(file over blob): %v", err)
			}
			assertOracleCheckMailmapMatches(t, ctx, h, repoDir, map[string]string{
				"mailmap.blob": "map:no-newline",
				"mailmap.file": extFilePath,
			}, mFileOverBlob, []mailmap.Identity{
				{Name: "Orig", Email: "shared@x"},
				{Name: "Orig", Email: "wtonly-old@x"},
			})

			// 2c. Missing blob expression contributes zero entries.
			mMissingBlob, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree:     wsMulti,
				Objects:      objs,
				BlobSpec:     opt.Of("map:does-not-exist"),
				BlobResolver: resolver,
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(missing blob): %v", err)
			}
			assertOracleCheckMailmapMatches(t, ctx, h, repoDir, map[string]string{
				"mailmap.blob": "map:does-not-exist",
			}, mMissingBlob, []mailmap.Identity{
				{Name: "Orig", Email: "shared@x"},
			})

			// 2d. Long (>1023-byte) lines: verify blob matches oracle and file matches blob
			// without arbitrary 1023-byte chunk truncation.
			mLongBlob, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree:     wsMulti,
				Objects:      objs,
				BlobSpec:     opt.Of("map:long-map"),
				BlobResolver: resolver,
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(long blob): %v", err)
			}
			assertOracleCheckMailmapMatches(t, ctx, h, repoDir, map[string]string{
				"mailmap.blob": "map:long-map",
			}, mLongBlob, []mailmap.Identity{
				{Name: "LongOld", Email: "long-old@x"},
				{Name: "Anyone", Email: "long-new@x"},
			})

			mLongFile, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree: wsMulti,
				File:     newOSFileOpener(longFilePath),
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(long file): %v", err)
			}
			if got, want := mLongFile.MapIdentity("LongOld", "long-old@x"), mLongBlob.MapIdentity("LongOld", "long-old@x"); got != want {
				t.Fatalf("long file vs blob MapIdentity = %+v, want %+v", got, want)
			}

			// 3. Bare default HEAD:.mailmap vs non-bare default off.
			writeOracleFile(t, repoDir, ".mailmap", []byte("CommittedHEAD <head@x> <shared@x>\n"))
			h.Run(ctx, repoDir, "add", ".mailmap")
			h.Run(ctx, repoDir, "commit", "-m", "commit .mailmap")
			if err := os.Remove(filepath.Join(repoDir, ".mailmap")); err != nil {
				t.Fatal(err)
			}

			objsAfterCommit := loadOracleObjects(t, ctx, h, repoDir, tcFmt.format)
			wsDeleted := mirrorWorktreeDir(t, repoDir, tcFmt.format)
			mNonBare, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Bare:         false,
				Worktree:     wsDeleted,
				Objects:      objsAfterCommit,
				BlobResolver: newOracleBlobResolver(h, repoDir, tcFmt.format, objsAfterCommit),
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(non-bare deleted .mailmap): %v", err)
			}
			assertOracleCheckMailmapMatches(t, ctx, h, repoDir, nil, mNonBare, []mailmap.Identity{
				{Name: "Orig", Email: "shared@x"},
			})

			bareDir := filepath.Join(baseDir, "bare.git")
			h.Run(ctx, baseDir, "-c", "protocol.file.allow=always", "clone", "--bare", repoDir, bareDir)
			bareObjs := loadOracleObjects(t, ctx, h, bareDir, tcFmt.format)
			bareResolver := newOracleBlobResolver(h, bareDir, tcFmt.format, bareObjs)

			mBareDefault, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Bare:         true,
				Objects:      bareObjs,
				BlobResolver: bareResolver,
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(bare default HEAD:.mailmap): %v", err)
			}
			assertOracleCheckMailmapMatches(t, ctx, h, bareDir, nil, mBareDefault, []mailmap.Identity{
				{Name: "Orig", Email: "shared@x"},
			})

			// 4. Symlinked worktree .mailmap excluded vs symlinked mailmap.file
			//    respected, and non-blob HEAD: rejected with UnexpectedObjectTypeError.
			symTarget := writeOracleFile(t, baseDir, "sym-target.map", []byte("ViaSymlink <sym@x> <shared@x>\n"))
			symExternal := filepath.Join(baseDir, "sym-external.map")
			if err := os.Symlink(symTarget, symExternal); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(symTarget, filepath.Join(repoDir, ".mailmap")); err != nil {
				t.Fatal(err)
			}

			spySymWS := newSpyWorkspace(mirrorWorktreeDir(t, repoDir, tcFmt.format))
			mSymWorktree, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree: spySymWS,
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(symlink .mailmap): %v", err)
			}
			if len(spySymWS.openedPaths()) != 0 {
				t.Fatalf("expected symlink .mailmap not to be opened, got %v", spySymWS.openedPaths())
			}
			symOut, _, symErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:   repoDir,
				Args:  []string{"check-mailmap", "Orig <shared@x>"},
				Stdin: nil,
			})
			if symErr != nil {
				t.Fatalf("oracle check-mailmap with symlink .mailmap failed: %v", symErr)
			}
			if gotOracle, gotGo := strings.TrimSpace(string(symOut)), formatContactLine(mSymWorktree.MapIdentity("Orig", "shared@x")); gotOracle != gotGo {
				t.Fatalf("symlink worktree .mailmap mismatch: oracle=%q git-go=%q", gotOracle, gotGo)
			}

			if err := os.Remove(filepath.Join(repoDir, ".mailmap")); err != nil {
				t.Fatal(err)
			}
			wsClean := mirrorWorktreeDir(t, repoDir, tcFmt.format)
			mSymExt, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree: wsClean,
				File:     newOSFileOpener(symExternal),
			})
			if err != nil {
				t.Fatalf("AssembleCompatibility(symlink mailmap.file): %v", err)
			}
			assertOracleCheckMailmapMatches(t, ctx, h, repoDir, map[string]string{
				"mailmap.file": symExternal,
			}, mSymExt, []mailmap.Identity{
				{Name: "Orig", Email: "shared@x"},
			})

			// Non-blob mailmap.blob=HEAD: reports not-a-blob in oracle and returns
			// object.ErrUnexpectedObjectType in rules/mailmap.
			_, headTreeStderr, _ := h.Execute(ctx, testoracle.RunRequest{
				Dir:  repoDir,
				Args: []string{"check-mailmap", "Orig <shared@x>"},
				Configs: map[string]string{
					"mailmap.blob": "HEAD:",
				},
			})
			if !strings.Contains(string(headTreeStderr), "mailmap is not a blob") {
				t.Fatalf("expected oracle stderr to report non-blob mailmap, got %q", string(headTreeStderr))
			}
			_, nonBlobErr := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
				Worktree:     wsClean,
				Objects:      objsAfterCommit,
				BlobSpec:     opt.Of("HEAD:"),
				BlobResolver: newOracleBlobResolver(h, repoDir, tcFmt.format, objsAfterCommit),
			})
			if !errors.Is(nonBlobErr, object.ErrUnexpectedObjectType) {
				t.Fatalf("AssembleCompatibility(HEAD:) err = %v, want object.ErrUnexpectedObjectType", nonBlobErr)
			}
		})
	}
}
