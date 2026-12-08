//go:build gitgo_oracle

package pathspec_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPathspecOracleNativeSelection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-native-selection", "REQ-pathspec-construction-equivalence")

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	h.Run(ctx, filepath.Dir(repoDir), "init", repoDir)
	h.Run(ctx, repoDir, "config", "user.name", "Oracle Tester")
	h.Run(ctx, repoDir, "config", "user.email", "oracle@example.com")

	// Create a rich repository containing nested directories, case variants,
	// wildcard-looking literal filenames, and .gitattributes rules.
	files := []string{
		"root.txt",
		"[",
		"dir/a.txt",
		"dir/b.bak",
		"dir/[",
		"dir/sub/c.txt",
		"dir/sub/d.md",
		"Dir/upper.txt",
		"other/x.txt",
	}
	for _, rel := range files {
		abs := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte("content of "+rel+"\n"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", abs, err)
		}
	}

	gitattributes := "*.txt text eol=lf\n*.bak -text\n"
	if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte(gitattributes), 0o644); err != nil {
		t.Fatalf("WriteFile(.gitattributes): %v", err)
	}
	files = append([]string{".gitattributes"}, files...)
	slices.Sort(files)

	h.Run(ctx, repoDir, append([]string{"add", "--"}, files...)...)
	h.Run(ctx, repoDir, "commit", "-m", "initial")

	emptyTree := strings.TrimSpace(string(h.Run(ctx, repoDir, "hash-object", "-t", "tree", "/dev/null")))
	headTree := strings.TrimSpace(string(h.Run(ctx, repoDir, "rev-parse", "HEAD^{tree}")))

	// Construct matching in-memory object.Tree hierarchy and verify exact tree OID parity.
	headObjTree := newOracleTree(
		makeOracleBlobEntry(".gitattributes", []byte(gitattributes)),
		makeOracleDirEntry("Dir", newOracleTree(
			makeOracleBlobEntry("upper.txt", []byte("content of Dir/upper.txt\n")),
		)),
		makeOracleBlobEntry("[", []byte("content of [\n")),
		makeOracleDirEntry("dir", newOracleTree(
			makeOracleBlobEntry("[", []byte("content of dir/[\n")),
			makeOracleBlobEntry("a.txt", []byte("content of dir/a.txt\n")),
			makeOracleBlobEntry("b.bak", []byte("content of dir/b.bak\n")),
			makeOracleDirEntry("sub", newOracleTree(
				makeOracleBlobEntry("c.txt", []byte("content of dir/sub/c.txt\n")),
				makeOracleBlobEntry("d.md", []byte("content of dir/sub/d.md\n")),
			)),
		)),
		makeOracleDirEntry("other", newOracleTree(
			makeOracleBlobEntry("x.txt", []byte("content of other/x.txt\n")),
		)),
		makeOracleBlobEntry("root.txt", []byte("content of root.txt\n")),
	)
	if headObjTree.ID().String() != headTree {
		t.Fatalf("headObjTree ID %s != oracle %s", headObjTree.ID(), headTree)
	}

	attrs := attr.ReaderFunc(func(ctx context.Context, path string, names []string) ([]attr.State, error) {
		out := make([]attr.State, len(names))
		for i, name := range names {
			switch name {
			case "text":
				if strings.HasSuffix(path, ".txt") {
					out[i] = attr.SetState()
				} else if strings.HasSuffix(path, ".bak") {
					out[i] = attr.UnsetState()
				}
			case "eol":
				if strings.HasSuffix(path, ".txt") {
					out[i] = attr.ValueState("lf")
				}
			}
		}
		return out, nil
	})

	type treeNode struct {
		base     string
		name     string
		fullPath string
		kind     diff.SubjectKind
		children []treeNode
	}

	repoTree := []treeNode{
		{base: "", name: ".gitattributes", fullPath: ".gitattributes", kind: diff.SubjectRegular},
		{
			base: "", name: "Dir", fullPath: "Dir", kind: diff.SubjectDirectory,
			children: []treeNode{
				{base: "Dir/", name: "upper.txt", fullPath: "Dir/upper.txt", kind: diff.SubjectRegular},
			},
		},
		{base: "", name: "[", fullPath: "[", kind: diff.SubjectRegular},
		{
			base: "", name: "dir", fullPath: "dir", kind: diff.SubjectDirectory,
			children: []treeNode{
				{base: "dir/", name: "[", fullPath: "dir/[", kind: diff.SubjectRegular},
				{base: "dir/", name: "a.txt", fullPath: "dir/a.txt", kind: diff.SubjectRegular},
				{base: "dir/", name: "b.bak", fullPath: "dir/b.bak", kind: diff.SubjectRegular},
				{
					base: "dir/", name: "sub", fullPath: "dir/sub", kind: diff.SubjectDirectory,
					children: []treeNode{
						{base: "dir/sub/", name: "c.txt", fullPath: "dir/sub/c.txt", kind: diff.SubjectRegular},
						{base: "dir/sub/", name: "d.md", fullPath: "dir/sub/d.md", kind: diff.SubjectRegular},
					},
				},
			},
		},
		{
			base: "", name: "other", fullPath: "other", kind: diff.SubjectDirectory,
			children: []treeNode{
				{base: "other/", name: "x.txt", fullPath: "other/x.txt", kind: diff.SubjectRegular},
			},
		},
		{base: "", name: "root.txt", fullPath: "root.txt", kind: diff.SubjectRegular},
	}

	oracleEnv := map[string]string{
		"GIT_LITERAL_PATHSPECS": "0",
		"GIT_GLOB_PATHSPECS":    "0",
		"GIT_NOGLOB_PATHSPECS":  "0",
		"GIT_ICASE_PATHSPECS":   "0",
	}

	testCases := []struct {
		name   string
		prefix string
		items  []string
	}{
		{name: "empty pathspec at root", prefix: "", items: nil},
		{name: "empty pathspec in prefix", prefix: "dir", items: nil},
		{name: "sole colon in prefix", prefix: "dir", items: []string{":"}},
		{name: "literal bracket at root", prefix: "", items: []string{"["}},
		{name: "glob bracket in dir", prefix: "", items: []string{":(glob)dir/["}},
		{name: "malformed wildcard no match", prefix: "", items: []string{"[unclosed"}},
		{name: "default wildcard across slash", prefix: "", items: []string{"*.txt"}},
		{name: "glob single star in dir", prefix: "", items: []string{":(glob)dir/*.txt"}},
		{name: "glob double star in dir", prefix: "", items: []string{":(glob)dir/**/*.txt"}},
		{name: "icase with prefix", prefix: "dir", items: []string{":(icase)SUB/*.TXT"}},
		{name: "top magic from prefix", prefix: "dir", items: []string{":/other/x.txt"}},
		{name: "exclude only in prefix", prefix: "dir", items: []string{":!*.bak"}},
		{name: "dir and exclude dir", prefix: "", items: []string{"dir", ":!dir"}},
		{name: "dir and exclude subdir", prefix: "", items: []string{"dir", ":!dir/sub"}},
		{name: "directory trailing slash", prefix: "", items: []string{"dir/sub/"}},
		{name: "attribute predicates", prefix: "", items: []string{":(attr:text -binary eol=lf)*.txt", ":!other/*"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := repoDir
			if tc.prefix != "" {
				workDir = filepath.Join(repoDir, filepath.FromSlash(tc.prefix))
			}

			// 1. Compare `git ls-files --full-name -z -- <items>` against Pathspec.Match
			// with ScopePrefix (`git ls-files` scopes empty pathspecs to the working prefix),
			// and verify pathspec.New(lsPS.ToSpec()) produces identical matches.
			lsPS := mustParse(t, tc.prefix, pathspec.ScopePrefix, tc.items...)
			lsRebuilt, err := pathspec.New(lsPS.ToSpec())
			if err != nil {
				t.Fatalf("pathspec.New(lsPS.ToSpec()) error: %v", err)
			}
			var gotLS, gotLSRebuilt []string
			for _, f := range files {
				how, mErr := lsPS.Match(ctx, f, diff.SubjectRegular, attrs)
				if mErr != nil {
					t.Fatalf("lsPS.Match(%q) error: %v", f, mErr)
				}
				if how.Matched() {
					gotLS = append(gotLS, f)
				}
				howRebuilt, rErr := lsRebuilt.Match(ctx, f, diff.SubjectRegular, attrs)
				if rErr != nil {
					t.Fatalf("lsRebuilt.Match(%q) error: %v", f, rErr)
				}
				if howRebuilt != how {
					t.Fatalf("lsRebuilt.Match(%q) = %v, want %v", f, howRebuilt, how)
				}
				if howRebuilt.Matched() {
					gotLSRebuilt = append(gotLSRebuilt, f)
				}
			}

			lsArgs := []string{"ls-files", "--full-name", "-z", "--"}
			lsArgs = append(lsArgs, tc.items...)
			lsRaw := h.RunWith(ctx, testoracle.RunRequest{
				Dir:      workDir,
				ExtraEnv: oracleEnv,
				Args:     lsArgs,
			})
			wantLS := parseNulList(lsRaw)
			if !slices.Equal(gotLS, wantLS) || !slices.Equal(gotLSRebuilt, wantLS) {
				t.Fatalf("ls-files mismatch for prefix=%q items=%v:\ngot:     %v\nrebuilt: %v\nwant:    %v",
					tc.prefix, tc.items, gotLS, gotLSRebuilt, wantLS)
			}

			// 2. Compare `git diff-tree --raw -z <emptyTree> <headTree> -- <items>`
			// across all 3 diff.Shapes (ShapeTopLevel, ShapeFilesOnly, ShapeDirectories)
			// with ScopeWholeTree (`git diff-tree` scopes empty pathspecs to the whole tree),
			// verifying SelectTreeEntry, pathspec.New(dtPS.ToSpec()), and tree.Trees + SelectorWithAttrs.
			dtPS := mustParse(t, tc.prefix, pathspec.ScopeWholeTree, tc.items...)
			dtRebuilt, err := pathspec.New(dtPS.ToSpec())
			if err != nil {
				t.Fatalf("pathspec.New(dtPS.ToSpec()) error: %v", err)
			}
			for _, shape := range []diff.Shape{
				diff.ShapeTopLevel,
				diff.ShapeFilesOnly,
				diff.ShapeDirectories,
			} {
				walkWith := func(ps pathspec.Pathspec) []string {
					var walk func(nodes []treeNode) []string
					walk = func(nodes []treeNode) []string {
						var out []string
						for _, n := range nodes {
							sel, sErr := ps.SelectTreeEntry(ctx, n.base, n.name, n.kind, shape, attrs)
							if sErr != nil {
								t.Fatalf("SelectTreeEntry(%q, %v) error: %v", n.fullPath, shape, sErr)
							}
							if sel.StopSiblingScan {
								break
							}
							if sel.Select {
								out = append(out, n.fullPath)
							}
							if diff.ShouldDescend(sel, n.kind, shape) {
								out = append(out, walk(n.children)...)
							}
						}
						return out
					}
					return walk(repoTree)
				}
				gotDT := walkWith(dtPS)
				gotDTRebuilt := walkWith(dtRebuilt)

				treeDiffs, tErr := diff.Trees(ctx, nil, headObjTree, diff.TreeWalkOptions{
					Shape:    shape,
					Selector: dtPS.SelectorWithAttrs(attrs),
				})
				if tErr != nil {
					t.Fatalf("tree.Trees(%v) error: %v", shape, tErr)
				}
				var gotTrees []string
				for _, td := range treeDiffs {
					gotTrees = append(gotTrees, td.Path)
				}

				dtArgs := []string{"diff-tree", "--raw", "-z"}
				switch shape {
				case diff.ShapeFilesOnly:
					dtArgs = append(dtArgs, "-r")
				case diff.ShapeDirectories:
					dtArgs = append(dtArgs, "-r", "-t")
				}
				dtArgs = append(dtArgs, emptyTree, headTree, "--")
				dtArgs = append(dtArgs, tc.items...)
				dtRaw := h.RunWith(ctx, testoracle.RunRequest{
					Dir:      workDir,
					ExtraEnv: oracleEnv,
					Args:     dtArgs,
				})
				wantDT := parseDiffTreeRawZ(dtRaw)
				if !slices.Equal(gotDT, wantDT) || !slices.Equal(gotDTRebuilt, wantDT) || !slices.Equal(gotTrees, wantDT) {
					t.Fatalf("diff-tree (%v) mismatch for prefix=%q items=%v:\ngot:     %v\nrebuilt: %v\ntrees:   %v\nwant:    %v",
						shape, tc.prefix, tc.items, gotDT, gotDTRebuilt, gotTrees, wantDT)
				}
			}
		})
	}

	// 3. Compare tree.Trees + ps.Selector() + MaxDepth against
	// `git diff-tree -r --max-depth=<n> --raw --no-abbrev <emptyTree> <headTree> -- <items>`.
	maxDepthCases := []struct {
		name     string
		prefix   string
		maxDepth int
		items    []string
	}{
		{name: "max-depth=0 at root", prefix: "", maxDepth: 0, items: nil},
		{name: "max-depth=0 in prefix", prefix: "dir", maxDepth: 0, items: nil},
		{name: "max-depth=0 sole colon in prefix", prefix: "dir", maxDepth: 0, items: []string{":"}},
		{name: "max-depth=0 dir anchor", prefix: "", maxDepth: 0, items: []string{"dir"}},
		{name: "max-depth=0 dir/ trailing slash anchor", prefix: "", maxDepth: 0, items: []string{"dir/"}},
		{name: "max-depth=1 dir anchor", prefix: "", maxDepth: 1, items: []string{"dir"}},
		{name: "max-depth=0 nested dir/sub anchor", prefix: "", maxDepth: 0, items: []string{"dir/sub"}},
		{name: "max-depth=0 nested dir/sub/ trailing slash anchor", prefix: "", maxDepth: 0, items: []string{"dir/sub/"}},
		{name: "max-depth=1 nested dir/sub anchor", prefix: "", maxDepth: 1, items: []string{"dir/sub"}},
		{name: "max-depth=0 top magic :/other", prefix: "dir", maxDepth: 0, items: []string{":/other"}},
	}
	for _, mc := range maxDepthCases {
		t.Run(mc.name, func(t *testing.T) {
			workDir := repoDir
			if mc.prefix != "" {
				workDir = filepath.Join(repoDir, filepath.FromSlash(mc.prefix))
			}
			ps := mustParse(t, mc.prefix, pathspec.ScopeWholeTree, mc.items...)
			diffs, err := diff.Trees(ctx, nil, headObjTree, diff.TreeWalkOptions{
				Shape:    diff.ShapeFilesOnly,
				Selector: ps.Selector(),
				MaxDepth: opt.Of(mc.maxDepth),
			})
			if err != nil {
				t.Fatalf("tree.Trees MaxDepth=%d (%s) error: %v", mc.maxDepth, mc.name, err)
			}
			gotRaw := formatOracleRaw(diffs)

			dtArgs := []string{"diff-tree", "-r", fmt.Sprintf("--max-depth=%d", mc.maxDepth), "--raw", "--no-abbrev", emptyTree, headTree, "--"}
			dtArgs = append(dtArgs, mc.items...)
			wantRaw := string(h.RunWith(ctx, testoracle.RunRequest{
				Dir:      workDir,
				ExtraEnv: oracleEnv,
				Args:     dtArgs,
			}))
			if gotRaw != wantRaw {
				t.Fatalf("diff-tree --max-depth=%d (%s) mismatch:\ngot:\n%s\nwant:\n%s", mc.maxDepth, mc.name, gotRaw, wantRaw)
			}
		})
	}
}

func formatOracleRaw(diffs []diff.TreeDifference) string {
	nullHex := strings.Repeat("0", 40)
	var b strings.Builder
	for _, d := range diffs {
		st := d.Status
		if st == 0 {
			st = diff.ComputeStructuralStatus(d)
		}
		if st == diff.StatusUnknown {
			continue
		}
		oldMode, oldHex := "000000", nullHex
		if d.Old.Present {
			oldMode = fmt.Sprintf("%06o", uint32(d.Old.Mode))
			oldHex = d.Old.ID.String()
		}
		newMode, newHex := "000000", nullHex
		if d.New.Present {
			newMode = fmt.Sprintf("%06o", uint32(d.New.Mode))
			newHex = d.New.ID.String()
		}
		fmt.Fprintf(&b, ":%s %s %s %s %c\t%s\n",
			oldMode, newMode, oldHex, newHex, byte(st), diff.EffectivePath(d))
	}
	return b.String()
}

func computeOracleID(kind object.Kind, payload []byte) object.ID {
	h, err := object.NewRawHasher(object.SHA1)
	if err != nil {
		panic(err)
	}
	hdr := fmt.Sprintf("%s %d\x00", kind.String(), len(payload))
	_, _ = h.Write([]byte(hdr))
	_, _ = h.Write(payload)
	id, err := h.SumID()
	if err != nil {
		panic(err)
	}
	return id
}

type oracleBlob struct {
	id   object.ID
	data []byte
}

func (b *oracleBlob) Format() object.Format { return object.SHA1 }
func (b *oracleBlob) Kind() object.Kind     { return object.KindBlob }
func (b *oracleBlob) ID() object.ID         { return b.id }
func (b *oracleBlob) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(b.data)), nil
}
func (b *oracleBlob) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(b.data)), nil
}

type oracleEntry struct {
	name      string
	mode      object.Mode
	targetID  object.ID
	targetObj object.Object
}

func (e *oracleEntry) Format() object.Format         { return object.SHA1 }
func (e *oracleEntry) Name() string                  { return e.name }
func (e *oracleEntry) Mode() object.Mode             { return e.mode }
func (e *oracleEntry) TargetID() object.ID           { return e.targetID }
func (e *oracleEntry) Object() (object.Object, bool) { return e.targetObj, e.targetObj != nil }

type oracleTree struct {
	id      object.ID
	entries []object.Entry
	rawWire []byte
}

func newOracleTree(entries ...object.Entry) *oracleTree {
	var wire bytes.Buffer
	for _, e := range entries {
		fmt.Fprintf(&wire, "%s %s\x00", e.Mode().OctalText(), e.Name())
		wire.Write(e.TargetID().RawBytes())
	}
	raw := wire.Bytes()
	return &oracleTree{
		id:      computeOracleID(object.KindTree, raw),
		entries: entries,
		rawWire: raw,
	}
}

func (t *oracleTree) Format() object.Format { return object.SHA1 }
func (t *oracleTree) Kind() object.Kind     { return object.KindTree }
func (t *oracleTree) ID() object.ID         { return t.id }
func (t *oracleTree) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(t.rawWire)), nil
}
func (t *oracleTree) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(t.rawWire)), nil
}
func (t *oracleTree) Entries(ctx context.Context) ([]object.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slices.Clone(t.entries), nil
}
func (t *oracleTree) Entry(ctx context.Context, name string) (object.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, e := range t.entries {
		if e.Name() == name {
			return e, nil
		}
	}
	return nil, &object.MissingFieldError{Field: name}
}

func makeOracleBlobEntry(name string, data []byte) *oracleEntry {
	b := &oracleBlob{
		id:   computeOracleID(object.KindBlob, data),
		data: bytes.Clone(data),
	}
	return &oracleEntry{
		name:      name,
		mode:      object.ModeRegular,
		targetID:  b.id,
		targetObj: b,
	}
}

func makeOracleDirEntry(name string, sub *oracleTree) *oracleEntry {
	return &oracleEntry{
		name:      name,
		mode:      object.ModeDir,
		targetID:  sub.id,
		targetObj: sub,
	}
}

func parseNulList(raw []byte) []string {
	var out []string
	for _, part := range bytes.Split(raw, []byte{0}) {
		if len(part) > 0 {
			out = append(out, string(part))
		}
	}
	return out
}

func parseDiffTreeRawZ(raw []byte) []string {
	parts := bytes.Split(raw, []byte{0})
	var out []string
	// Each record in `git diff-tree --raw -z` without renames is:
	// ":<oldmode> <newmode> <oldoid> <newoid> <status>\x00<path>\x00"
	for i := 0; i+1 < len(parts); i += 2 {
		if len(parts[i]) == 0 {
			continue
		}
		out = append(out, string(parts[i+1]))
	}
	return out
}
