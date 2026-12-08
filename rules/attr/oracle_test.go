//go:build gitgo_oracle

package attr_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

// oracleDirWorkspace implements worktree.Workspace read operations over an OS
// directory for oracle conformance tests without importing Tier 2 stores/*.
type oracleDirWorkspace struct {
	root string
}

func (w *oracleDirWorkspace) Properties() worktree.WorkspaceProperties {
	return worktree.WorkspaceProperties{
		SupportsSymlinks:   true,
		SupportsExecutable: true,
	}
}

func (w *oracleDirWorkspace) resolveConfinedTarget(ctx context.Context, path string, allowRoot bool) (string, error) {
	if err := worktree.ValidatePath(path, allowRoot); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if path == "" {
		return w.root, nil
	}
	parts := strings.Split(path, "/")
	var stack []string
	queue := slices.Clone(parts[:len(parts)-1])
	for hops := 0; len(queue) > 0; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(stack) == 0 {
				return "", &worktree.WorkspaceError{Kind: worktree.ErrOutsideRoot, Path: path}
			}
			stack = stack[:len(stack)-1]
			continue
		}
		curFull := filepath.Join(append([]string{w.root}, append(slices.Clone(stack), comp)...)...)
		st, err := os.Lstat(curFull)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Path: path}
			}
			return "", &worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Path: path, Cause: err}
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			target, lErr := os.Readlink(curFull)
			if lErr != nil {
				return "", &worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Path: path, Cause: lErr}
			}
			hops++
			if hops > 40 || target == "" {
				return "", &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Path: path}
			}
			if filepath.IsAbs(target) || strings.HasPrefix(target, "/") || strings.ContainsRune(target, '\x00') {
				return "", &worktree.WorkspaceError{Kind: worktree.ErrOutsideRoot, Path: path}
			}
			queue = append(strings.Split(filepath.ToSlash(target), "/"), queue...)
			continue
		}
		if !st.IsDir() {
			return "", &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Path: path}
		}
		stack = append(stack, comp)
	}
	leaf := parts[len(parts)-1]
	return filepath.Join(append([]string{w.root}, append(stack, leaf)...)...), nil
}

func (w *oracleDirWorkspace) Lstat(ctx context.Context, path string) (worktree.WorkspaceEntry, error) {
	full, err := w.resolveConfinedTarget(ctx, path, true)
	if err != nil {
		return worktree.WorkspaceEntry{}, err
	}
	st, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return worktree.WorkspaceEntry{}, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Path: path}
		}
		return worktree.WorkspaceEntry{}, &worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Path: path, Cause: err}
	}
	ent := worktree.WorkspaceEntry{
		Name: filepath.Base(full),
		Path: path,
		Size: uint64(max(st.Size(), int64(0))),
	}
	switch {
	case st.Mode()&fs.ModeSymlink != 0:
		ent.Kind = worktree.KindSymlink
	case st.IsDir():
		ent.Kind = worktree.KindDirectory
	case st.Mode().IsRegular():
		ent.Kind = worktree.KindRegular
		ent.Executable = st.Mode().Perm()&0o111 != 0
	default:
		ent.Kind = worktree.KindOther
	}
	return ent, nil
}

func (w *oracleDirWorkspace) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	full, err := w.resolveConfinedTarget(ctx, path, false)
	if err != nil {
		return nil, err
	}
	st, err := os.Lstat(full)
	if err != nil || !st.Mode().IsRegular() {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, &worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Path: path, Cause: err}
		}
		return nil, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Path: path}
	}
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Path: path}
		}
		return nil, &worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Path: path, Cause: err}
	}
	return f, nil
}

func (w *oracleDirWorkspace) ReadFile(ctx context.Context, path string) ([]byte, error) {
	rc, err := w.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

func (w *oracleDirWorkspace) Readlink(ctx context.Context, path string) (string, error) {
	full, err := w.resolveConfinedTarget(ctx, path, false)
	if err != nil {
		return "", err
	}
	return os.Readlink(full)
}

func (w *oracleDirWorkspace) ReadDir(context.Context, string) ([]worktree.WorkspaceEntry, error) {
	return nil, errors.New("unused in attribute oracle tests")
}

func (w *oracleDirWorkspace) WriteFile(context.Context, string, io.Reader, worktree.WriteOptions) error {
	return errors.New("read-only oracle workspace")
}

func (w *oracleDirWorkspace) PutSymlink(context.Context, string, string, bool) error {
	return errors.New("read-only oracle workspace")
}

func (w *oracleDirWorkspace) MkdirAll(context.Context, string) error {
	return errors.New("read-only oracle workspace")
}

func (w *oracleDirWorkspace) Remove(context.Context, string) error {
	return errors.New("read-only oracle workspace")
}

func writeOracleFile(tb testing.TB, repoDir, rel string, content []byte, perm os.FileMode) {
	tb.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(full, content, perm); err != nil {
		tb.Fatal(err)
	}
}

func loadOracleObjectsAndIndex(
	tb testing.TB,
	ctx context.Context,
	h *testoracle.Harness,
	repoDir string,
	format object.Format,
) (*memObjectStore, index.Reader) {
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
				tb.Fatalf("ParseID(%s): %v", fields[0], err)
			}
			kind, err := object.ParseKind(fields[1])
			if err != nil {
				tb.Fatalf("ParseKind(%s): %v", fields[1], err)
			}
			raw := h.Run(ctx, repoDir, "cat-file", fields[1], fields[0])
			lazy, err := object.NewLazyObject(id, kind, object.NewBytesContent(raw), objs)
			if err != nil {
				tb.Fatalf("NewLazyObject(%s): %v", id, err)
			}
			objs.objs[id] = lazy
		}
	}

	lsRaw := h.Run(ctx, repoDir, "ls-files", "--stage", "-z")
	var entries []index.Entry
	for _, rec := range bytes.Split(lsRaw, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		tabIdx := bytes.IndexByte(rec, '\t')
		if tabIdx < 0 {
			tb.Fatalf("unexpected ls-files record %q", rec)
		}
		meta := strings.Fields(string(rec[:tabIdx]))
		p := string(rec[tabIdx+1:])
		if len(meta) != 3 {
			tb.Fatalf("unexpected ls-files meta %q", meta)
		}
		modeBits, err := strconv.ParseUint(meta[0], 8, 32)
		if err != nil {
			tb.Fatalf("parse mode %q: %v", meta[0], err)
		}
		id, err := object.ParseID(format, meta[1])
		if err != nil {
			tb.Fatalf("parse oid %q: %v", meta[1], err)
		}
		stageNum, err := strconv.Atoi(meta[2])
		if err != nil {
			tb.Fatalf("parse stage %q: %v", meta[2], err)
		}
		entries = append(entries, index.Entry{
			Path:  p,
			Stage: index.Stage(stageNum),
			Mode:  object.Mode(modeBits),
			ID:    id,
		})
	}
	return objs, index.NewReader(mustIndex(tb, format, entries...))
}

func parseCheckAttrNUL(tb testing.TB, raw []byte) map[string]attr.State {
	tb.Helper()
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	if len(parts) < 1 || len(parts[len(parts)-1]) != 0 {
		tb.Fatalf("check-attr -z output missing trailing NUL: %q", raw)
	}
	parts = parts[:len(parts)-1]
	if len(parts)%3 != 0 {
		tb.Fatalf("check-attr -z field count %d is not a multiple of 3: %q", len(parts), raw)
	}
	out := make(map[string]attr.State, len(parts)/3)
	for i := 0; i < len(parts); i += 3 {
		name := string(parts[i+1])
		val := string(parts[i+2])
		switch val {
		case "set":
			out[name] = attr.SetState()
		case "unset":
			out[name] = attr.UnsetState()
		case "unspecified":
			out[name] = attr.UnspecifiedState()
		default:
			out[name] = attr.ValueState(val)
		}
	}
	return out
}

func TestOracleCheckAttrParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-worktree-rules-native-attributes")

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, repoDir, "init")

	userAttrFile := filepath.Join(h.HomeDir(), "user-gitattributes")
	if err := os.WriteFile(userAttrFile, []byte("*.usr user_attr=from_user\n*.override src=user\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Commit 1 (tagged v1): root + nested .gitattributes, C-quoted patterns, macros, binary.
	writeOracleFile(t, repoDir, ".gitattributes", []byte(strings.Join([]string{
		"[attr]notest !test",
		"[attr]gen binary -linguist",
		`"[attr]two names" -diff`,
		`"[attr]nul_mac\000ignored" -merge`,
		`"[attr]\000empty_after_nul" -diff`,
		`" d "` + "\ttest=spaced",
		`\!bang test=bang_val`,
		"*.go text eol=lf diff=golang",
		"*.pb.go gen",
		"*.twomac two",
		"*.nulmac nul_mac",
		"bin_then_text binary text",
		"text_then_bin text binary",
		"export_dir/ export-ignore",
		"A/e/F case_attr=upper_pattern",
		"*.override src=root",
		"!negative_ignored bad=1",
		"foo* builtin_reserved=1",
	}, "\n")+"\n"), 0o644)
	writeOracleFile(t, repoDir, "a/.gitattributes", []byte("g test=a/g\nb/g test=a/b/g\n"), 0o644)
	writeOracleFile(t, repoDir, "a/b/.gitattributes", []byte("h test=a/b/h\nd/* test=a/b/d/*\nd/yes notest\n"), 0o644)
	writeOracleFile(t, repoDir, "normal.txt", []byte("hello\n"), 0o644)
	writeOracleFile(t, repoDir, "run.bin", []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if err := os.Symlink("normal.txt", filepath.Join(repoDir, "link.sym")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "plain_dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	h.Run(ctx, repoDir, "add", ".")
	h.Run(ctx, repoDir, "commit", "-m", "commit-1")
	v1TreeHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD^{tree}")

	// Commit 2: update a/.gitattributes in index & HEAD, then modify working-tree .gitattributes
	// (including an in-tree symlinked .gitattributes which worktree ignores and falls back to index!),
	// add .git/info/attributes, and create an unindexed submodule directory with its own HEAD commit.
	writeOracleFile(t, repoDir, "a/.gitattributes", []byte("g test=a/g_v2\nb/g test=a/b/g_v2\n"), 0o644)
	writeOracleFile(t, repoDir, "sym_fallback/.gitattributes", []byte("*.sf from_index_fallback=yes\n"), 0o644)
	h.Run(ctx, repoDir, "add", "a/.gitattributes", "sym_fallback/.gitattributes")
	h.Run(ctx, repoDir, "commit", "-m", "commit-2")

	// Replace sym_fallback/.gitattributes in working tree with a symlink -> live check must NOT follow
	// the symlink and must fall back to the index entry!
	writeOracleFile(t, repoDir, "evil_attr_target", []byte("*.sf from_symlink=bad\n"), 0o644)
	if err := os.Remove(filepath.Join(repoDir, "sym_fallback", ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../evil_attr_target", filepath.Join(repoDir, "sym_fallback", ".gitattributes")); err != nil {
		t.Fatal(err)
	}

	// Add unstaged working-tree-only rule file and .git/info/attributes.
	writeOracleFile(t, repoDir, "wt_only/.gitattributes", []byte("*.wt wt_attr=live_only\n"), 0o644)
	writeOracleFile(t, repoDir, ".git/info/attributes", []byte("*.override src=info\n"), 0o644)

	// Unindexed submodule directory with a valid HEAD commit.
	subDir := filepath.Join(repoDir, "submod")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, subDir, "init")
	writeOracleFile(t, subDir, "sub.txt", []byte("sub\n"), 0o644)
	h.Run(ctx, subDir, "add", "sub.txt")
	h.Run(ctx, subDir, "commit", "-m", "sub-init")

	objs, idxReader := loadOracleObjectsAndIndex(t, ctx, h, repoDir, object.SHA1)
	ws := &oracleDirWorkspace{root: repoDir}

	v1TreeID, err := object.ParseID(object.SHA1, v1TreeHex)
	if err != nil {
		t.Fatal(err)
	}
	v1TreeObj, err := objs.Object(ctx, v1TreeID)
	if err != nil {
		t.Fatal(err)
	}

	infoBytes, err := os.ReadFile(filepath.Join(repoDir, ".git", "info", "attributes"))
	if err != nil {
		t.Fatal(err)
	}
	userBytes, err := os.ReadFile(userAttrFile)
	if err != nil {
		t.Fatal(err)
	}
	localSrcs := []attr.Source{attr.NewBytesSource(attr.SourceLocal, "info/attributes", infoBytes)}
	userSrcs := []attr.Source{attr.NewBytesSource(attr.SourceUser, userAttrFile, userBytes)}

	subProbe := attr.SubmoduleHEADProbeFunc(func(ctx context.Context, rel string) (bool, error) {
		cand := filepath.Join(repoDir, filepath.FromSlash(rel))
		if _, sErr := os.Lstat(filepath.Join(cand, ".git")); sErr != nil {
			return false, nil
		}
		_, _, rErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  cand,
			Args: []string{"rev-parse", "--verify", "-q", "HEAD"},
		})
		return rErr == nil, nil
	})

	queryAttrs := []string{
		"test", "text", "eol", "diff", "merge", "binary", "gen", "linguist",
		"two", "nul_mac", "export-ignore", "case_attr", "user_attr", "src",
		"from_index_fallback", "from_symlink", "wt_attr",
	}
	subjects := []struct {
		cliPath string
		relPath string
		kind    attr.SubjectKind
	}{
		{" d ", " d ", attr.SubjectFile},
		{"!bang", "!bang", attr.SubjectFile},
		{"pkg/srv.go", "pkg/srv.go", attr.SubjectFile},
		{"pkg/srv.pb.go", "pkg/srv.pb.go", attr.SubjectFile},
		{"doc.twomac", "doc.twomac", attr.SubjectFile},
		{"doc.nulmac", "doc.nulmac", attr.SubjectFile},
		{"bin_then_text", "bin_then_text", attr.SubjectFile},
		{"text_then_bin", "text_then_bin", attr.SubjectFile},
		{"export_dir/", "export_dir", attr.SubjectDirectory},
		{"export_dir", "export_dir", attr.SubjectFile},
		{"export_dir/inside.txt", "export_dir/inside.txt", attr.SubjectFile},
		{"a/g", "a/g", attr.SubjectFile},
		{"a/b/g", "a/b/g", attr.SubjectFile},
		{"a/b/d/g", "a/b/d/g", attr.SubjectFile},
		{"a/b/d/yes", "a/b/d/yes", attr.SubjectFile},
		{"a/E/f", "a/E/f", attr.SubjectFile},
		{"doc.usr", "doc.usr", attr.SubjectFile},
		{"x.override", "x.override", attr.SubjectFile},
		{"sym_fallback/x.sf", "sym_fallback/x.sf", attr.SubjectFile},
		{"wt_only/x.wt", "wt_only/x.wt", attr.SubjectFile},
	}

	modes := []struct {
		name      string
		extraArgs []string
		caseFold  bool
		treeSrc   attr.TreeSource
		modeDir   attr.ModeDirection
	}{
		{
			name:      "live-case-sensitive",
			extraArgs: []string{"-c", "core.ignoreCase=false"},
			caseFold:  false,
			treeSrc:   attr.FallbackTreeSource(attr.WorkspaceTreeSource(ws), attr.IndexTreeSource(idxReader, objs)),
			modeDir:   attr.ModeWorkingTree,
		},
		{
			name:      "live-case-fold",
			extraArgs: []string{"-c", "core.ignoreCase=true"},
			caseFold:  true,
			treeSrc:   attr.FallbackTreeSource(attr.WorkspaceTreeSource(ws), attr.IndexTreeSource(idxReader, objs)),
			modeDir:   attr.ModeWorkingTree,
		},
		{
			name:      "cached-index-only",
			extraArgs: []string{"-c", "core.ignoreCase=false"},
			caseFold:  false,
			treeSrc:   attr.IndexTreeSource(idxReader, objs),
			modeDir:   attr.ModeIndex,
		},
		{
			name:      "explicit-tree-v1",
			extraArgs: []string{"-c", "core.ignoreCase=false"},
			caseFold:  false,
			treeSrc:   attr.ObjectTreeSource(v1TreeObj.(object.Tree), objs),
			modeDir:   attr.ModeWorkingTree,
		},
	}

	for _, m := range modes {
		set, sErr := attr.NewRuleSet(ctx, attr.Options{
			Tree:           m.treeSrc,
			LocalSources:   localSrcs,
			UserSources:    userSrcs,
			CaseFold:       m.caseFold,
			CacheSources:   true,
			ModeDirection:  m.modeDir,
			Workspace:      ws,
			Index:          idxReader,
			SubmoduleProbe: subProbe,
		})
		if sErr != nil {
			t.Fatalf("%s NewRuleSet: %v", m.name, sErr)
		}

		for _, subj := range subjects {
			// 1. Named attributes parity (`git check-attr -z <attrs>... -- <path>`).
			var checkArgs []string
			checkArgs = append(checkArgs, m.extraArgs...)
			checkArgs = append(checkArgs, "-c", "core.attributesFile="+userAttrFile, "check-attr", "-z")
			if m.name == "cached-index-only" {
				checkArgs = append(checkArgs, "--cached")
			}
			if m.name == "explicit-tree-v1" {
				checkArgs = append(checkArgs, "--source="+v1TreeHex)
			}
			checkArgs = append(checkArgs, queryAttrs...)
			checkArgs = append(checkArgs, "--", subj.cliPath)

			oracleOut := h.Run(ctx, repoDir, checkArgs...)
			wantNamed := parseCheckAttrNUL(t, oracleOut)

			gotNamed, qErr := set.Query(ctx, subj.relPath, subj.kind, queryAttrs)
			if qErr != nil {
				t.Fatalf("%s Query(%q): %v", m.name, subj.relPath, qErr)
			}
			for i, attrName := range queryAttrs {
				if gotNamed.Answers[i].State != wantNamed[attrName] {
					t.Fatalf("%s Query(%q) attr %q = %v, oracle = %v",
						m.name, subj.cliPath, attrName, gotNamed.Answers[i].State, wantNamed[attrName])
				}
			}

			// 2. All-attributes parity (`git check-attr -z --all -- <path>`).
			var allArgs []string
			allArgs = append(allArgs, m.extraArgs...)
			allArgs = append(allArgs, "-c", "core.attributesFile="+userAttrFile, "check-attr", "-z", "--all")
			if m.name == "cached-index-only" {
				allArgs = append(allArgs, "--cached")
			}
			if m.name == "explicit-tree-v1" {
				allArgs = append(allArgs, "--source="+v1TreeHex)
			}
			allArgs = append(allArgs, "--", subj.cliPath)

			oracleAllOut := h.Run(ctx, repoDir, allArgs...)
			wantAll := parseCheckAttrNUL(t, oracleAllOut)

			gotAll, aErr := set.QueryAll(ctx, subj.relPath, subj.kind)
			if aErr != nil {
				t.Fatalf("%s QueryAll(%q): %v", m.name, subj.relPath, aErr)
			}
			if len(gotAll.Answers) != len(wantAll) {
				t.Fatalf("%s QueryAll(%q) count = %d (%+v), oracle = %d (%+v)",
					m.name, subj.cliPath, len(gotAll.Answers), gotAll.Answers, len(wantAll), wantAll)
			}
			for _, ans := range gotAll.Answers {
				if wantSt, ok := wantAll[ans.Name]; !ok || ans.State != wantSt {
					t.Fatalf("%s QueryAll(%q)[%q] = %v, oracle = (%v, %v)",
						m.name, subj.cliPath, ans.Name, ans.State, wantSt, ok)
				}
			}
		}
	}

	// 3. `builtin_objectmode` parity across live working-tree and `--cached` index modes
	// (including regular 100644, executable 100755, symlink 120000, plain directory 040000,
	// and unindexed submodule 160000 before and after `git add submod`).
	liveModeSet, err := attr.NewRuleSet(ctx, attr.Options{
		Tree:           attr.FallbackTreeSource(attr.WorkspaceTreeSource(ws), attr.IndexTreeSource(idxReader, objs)),
		ModeDirection:  attr.ModeWorkingTree,
		Workspace:      ws,
		Index:          idxReader,
		SubmoduleProbe: subProbe,
	})
	if err != nil {
		t.Fatal(err)
	}
	cachedModeSet, err := attr.NewRuleSet(ctx, attr.Options{
		Tree:          attr.IndexTreeSource(idxReader, objs),
		ModeDirection: attr.ModeIndex,
		Index:         idxReader,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{"normal.txt", "run.bin", "link.sym", "plain_dir", "submod"} {
		liveOracle := parseCheckAttrNUL(t, h.Run(ctx, repoDir, "check-attr", "-z", "builtin_objectmode", "--", p))
		gotLive, lErr := liveModeSet.Query(ctx, p, attr.SubjectFile, []string{"builtin_objectmode"})
		if lErr != nil || gotLive.Answers[0].State != liveOracle["builtin_objectmode"] {
			t.Fatalf("live builtin_objectmode(%q) = (%+v, %v), oracle = %v",
				p, gotLive, lErr, liveOracle["builtin_objectmode"])
		}

		cachedOracle := parseCheckAttrNUL(t, h.Run(ctx, repoDir, "check-attr", "-z", "--cached", "builtin_objectmode", "--", p))
		gotCached, cErr := cachedModeSet.Query(ctx, p, attr.SubjectFile, []string{"builtin_objectmode"})
		if cErr != nil || gotCached.Answers[0].State != cachedOracle["builtin_objectmode"] {
			t.Fatalf("cached builtin_objectmode(%q) = (%+v, %v), oracle = %v",
				p, gotCached, cErr, cachedOracle["builtin_objectmode"])
		}
	}

	// Stage `submod` and verify `--cached builtin_objectmode` transitions from unspecified to 160000!
	h.Run(ctx, repoDir, "add", "submod")
	_, idxReaderAfterSub := loadOracleObjectsAndIndex(t, ctx, h, repoDir, object.SHA1)
	cachedAfterSub, err := attr.NewRuleSet(ctx, attr.Options{
		Tree:          attr.IndexTreeSource(idxReaderAfterSub, objs),
		ModeDirection: attr.ModeIndex,
		Index:         idxReaderAfterSub,
	})
	if err != nil {
		t.Fatal(err)
	}
	oracleSubCached := parseCheckAttrNUL(t, h.Run(ctx, repoDir, "check-attr", "-z", "--cached", "builtin_objectmode", "--", "submod"))
	gotSubCached, err := cachedAfterSub.Query(ctx, "submod", attr.SubjectFile, []string{"builtin_objectmode"})
	if err != nil || gotSubCached.Answers[0].State != oracleSubCached["builtin_objectmode"] || gotSubCached.Answers[0].State != attr.ValueState("160000") {
		t.Fatalf("cached builtin_objectmode(submod after add) = (%+v, %v), oracle = %v",
			gotSubCached, err, oracleSubCached["builtin_objectmode"])
	}

	// Also verify invalid attribute name rejection matches oracle refusal.
	_, _, badAttrErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:  repoDir,
		Args: []string{"check-attr", "-leading", "--", "normal.txt"},
	})
	if badAttrErr == nil {
		t.Fatal("expected oracle check-attr to reject invalid attribute name '-leading'")
	}
	if _, err := liveModeSet.Query(ctx, "normal.txt", attr.SubjectFile, []string{"-leading"}); !errors.Is(err, attr.ErrInvalidName) {
		t.Fatalf("expected ErrInvalidName for '-leading', got %v", err)
	}
}
