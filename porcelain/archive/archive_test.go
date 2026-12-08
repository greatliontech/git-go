package archive_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	parchive "github.com/greatliontech/git-go/porcelain/archive"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	tarchive "github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func persistTreeMap(t testing.TB, ctx context.Context, objs object.Store, files map[string]string) object.Tree {
	t.Helper()
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	idx := index.New(objs.Format())
	for _, p := range keys {
		b, err := object.NewBlob(ctx, objs.Format(), object.NewStringContent(files[p]))
		if err != nil {
			t.Fatal(err)
		}
		if err := objs.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
		if err := idx.Set(index.Entry{
			Path:  p,
			Mode:  object.ModeRegular,
			ID:    b.ID(),
			Stage: index.StageMerged,
		}); err != nil {
			t.Fatal(err)
		}
	}
	tr, err := idx.BuildTree(ctx, objs)
	if err != nil {
		t.Fatal(err)
	}
	return object.BindReader(tr, objs).(object.Tree)
}

func readTarNamesAndContents(t testing.TB, raw []byte) map[string]string {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(raw))
	out := make(map[string]string)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		data, rErr := io.ReadAll(tr)
		if rErr != nil {
			t.Fatalf("tar read %s: %v", hdr.Name, rErr)
		}
		out[hdr.Name] = string(data)
	}
	return out
}

func TestArchiveRulesDefaultInTreeAndWorktreeWithIndexFallback(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-rules",
		"REQ-archive-worktree-rules",
		"REQ-archive-ignore",
		"REQ-archive-convert",
	)
	ctx := context.Background()

	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	archivedTree := persistTreeMap(t, ctx, objs, map[string]string{
		".gitattributes": "secret.txt export-ignore\nval.txt export-ignore=stringval\n",
		"keep.txt":       "from-archived-tree\n",
		"secret.txt":     "hidden-by-tree-attr\n",
		"val.txt":        "string-valued-not-ignored\n",
		"sub/only.txt":   "sub-content\n",
	})

	// Workspace has modified `keep.txt` AND modified `.gitattributes` (un-ignoring `secret.txt` and ignoring `keep.txt`),
	// while Index has `sub/.gitattributes` (`only.txt export-ignore`) that is ABSENT from Workspace!
	ws, err := worktree.NewTreeWorkspace(object.SHA1, archivedTree, objs)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.WriteFile(ctx, "keep.txt", strings.NewReader("MODIFIED-IN-WORKTREE-MUST-NOT-BE-ARCHIVED\n"), worktree.WriteOptions{})
	_ = ws.WriteFile(ctx, ".gitattributes", strings.NewReader("keep.txt export-ignore\n"), worktree.WriteOptions{})

	idxBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("only.txt export-ignore\n"))
	_ = objs.Persist(ctx, idxBlob)
	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{
		Path:  "sub/.gitattributes",
		Mode:  object.ModeRegular,
		ID:    idxBlob.ID(),
		Stage: index.StageMerged,
	})
	idxStore, storeErr2 := idxmem.New(object.SHA1, idxmem.Options{Initial: idx, Present: true})
	if storeErr2 !=

		// 1. Default (`WorktreeAttributes == false`) uses `archivedTree`'s `.gitattributes` ONLY (never consulting `ws` or `idxStore`!):
		//    `secret.txt` is omitted, `keep.txt`, `val.txt` (string-valued export-ignore!), and `sub/only.txt` are emitted with `archivedTree` content!
		nil {
		t.Fatalf("idxmem.New: %v", storeErr2)
	}

	var bufDefault bytes.Buffer
	defOpts := parchive.DefaultOptions()
	defOpts.Tree = archivedTree
	defOpts.Objects = objs
	defOpts.Output = &bufDefault
	defOpts.Timestamp = time.Unix(1_700_000_000, 0).UTC()
	defOpts.Workspace = ws
	defOpts.Index = idxStore
	if _, err := parchive.Generate(ctx, defOpts); err != nil {
		t.Fatalf("Generate(default): %v", err)
	}
	gotDefault := readTarNamesAndContents(t, bufDefault.Bytes())
	if _, ok := gotDefault["secret.txt"]; ok {
		t.Fatalf("expected secret.txt omitted by in-tree .gitattributes")
	}
	if gotDefault["keep.txt"] != "from-archived-tree\n" || gotDefault["val.txt"] != "string-valued-not-ignored\n" || gotDefault["sub/only.txt"] != "sub-content\n" {
		t.Fatalf("unexpected default archive entries: %+v", gotDefault)
	}

	// 2. Explicit `WorktreeAttributes: true`:
	//    - `.gitattributes` comes from `ws` (`keep.txt` omitted, `secret.txt` now INCLUDED with its `archivedTree` bytes!)
	//    - `sub/.gitattributes` is absent in `ws` -> falls back to `idxStore` (`sub/only.txt` omitted!)
	//    - archived content bytes STILL come from `archivedTree` (never `ws`'s modified content)!
	var bufWT bytes.Buffer
	wtOpts := defOpts
	wtOpts.Output = &bufWT
	wtOpts.WorktreeAttributes = true
	if _, err := parchive.Generate(ctx, wtOpts); err != nil {
		t.Fatalf("Generate(WorktreeAttributes): %v", err)
	}
	gotWT := readTarNamesAndContents(t, bufWT.Bytes())
	if _, ok := gotWT["keep.txt"]; ok {
		t.Fatalf("expected keep.txt omitted by workspace .gitattributes")
	}
	if _, ok := gotWT["sub/only.txt"]; ok {
		t.Fatalf("expected sub/only.txt omitted by index fallback sub/.gitattributes")
	}
	if gotWT["secret.txt"] != "hidden-by-tree-attr\n" {
		t.Fatalf("expected secret.txt archived from archivedTree, got %+v", gotWT)
	}

	// 3. Explicit LocalSources (`info/attributes`) outranks in-tree `.gitattributes` (`REQ-archive-rules`),
	//    and WorktreeAttributes without Workspace/Index fails with ErrInvalidArchiveOptions!
	var bufLocal bytes.Buffer
	locOpts := parchive.DefaultOptions()
	locOpts.Tree = archivedTree
	locOpts.Objects = objs
	locOpts.Output = &bufLocal
	locOpts.Timestamp = time.Unix(1_700_000_000, 0).UTC()
	locOpts.LocalSources = []attr.Source{
		attr.NewBytesSource(attr.SourceLocal, "info/attributes", []byte("secret.txt -export-ignore\n")),
	}
	if _, err := parchive.Generate(ctx, locOpts); err != nil {
		t.Fatalf("Generate(LocalSources): %v", err)
	}
	gotLocal := readTarNamesAndContents(t, bufLocal.Bytes())
	if gotLocal["secret.txt"] != "hidden-by-tree-attr\n" {
		t.Fatalf("expected LocalSources -export-ignore to un-ignore secret.txt, got %+v", gotLocal)
	}

	badWT := parchive.DefaultOptions()
	badWT.Tree = archivedTree
	badWT.Objects = objs
	badWT.Output = io.Discard
	badWT.Timestamp = time.Unix(1_700_000_000, 0).UTC()
	badWT.WorktreeAttributes = true
	if _, err := parchive.Generate(ctx, badWT); !errors.Is(err, tarchive.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidArchiveOptions when WorktreeAttributes lacks Workspace and Index, got %v", err)
	}

	// 4. Converter adapter, typed-nil guards, CompressionLevel, and epoch-0 Timestamp semantics.
	if parchive.NewFilterConverter(nil) != nil {
		t.Fatalf("NewFilterConverter(nil) must return nil")
	}
	if parchive.NewFilterConverter(worktree.FilterFunc(nil)) != nil {
		t.Fatalf("NewFilterConverter(FilterFunc(nil)) must return nil")
	}
	badConv := parchive.DefaultOptions()
	badConv.Tree = archivedTree
	badConv.Objects = objs
	badConv.Output = io.Discard
	badConv.Timestamp = time.Unix(1_700_000_000, 0).UTC()
	badConv.Converter = tarchive.ContentConverterFunc(nil)
	var invOptErr *tarchive.InvalidOptionsError
	if _, err := parchive.Generate(ctx, badConv); !errors.As(err, &invOptErr) || invOptErr.Option != "Converter" {
		t.Fatalf("Generate(nil ContentConverterFunc) = %v, want InvalidOptionsError on Converter", err)
	}

	smudgeFilter := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, rErr := io.ReadAll(src)
		if rErr != nil {
			return nil, rErr
		}
		if req.Direction == worktree.FilterSmudge && req.Path == "keep.txt" {
			return io.NopCloser(bytes.NewReader(bytes.ToUpper(raw))), nil
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	})
	var bufEpoch bytes.Buffer
	epochOpts := parchive.DefaultOptions()
	epochOpts.Tree = archivedTree
	epochOpts.Objects = objs
	epochOpts.Output = &bufEpoch
	epochOpts.Timestamp = time.Unix(0, 0).UTC()
	epochOpts.Converter = parchive.NewFilterConverter(smudgeFilter)
	if _, err := parchive.Generate(ctx, epochOpts); err != nil {
		t.Fatalf("Generate(epoch 0 + FilterConverter): %v", err)
	}
	epochTar := tar.NewReader(bytes.NewReader(bufEpoch.Bytes()))
	sawKeep := false
	for {
		hdr, tErr := epochTar.Next()
		if errors.Is(tErr, io.EOF) {
			break
		}
		if tErr != nil {
			t.Fatalf("epoch tar.Next: %v", tErr)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		if hdr.ModTime.Unix() != 0 {
			t.Fatalf("entry %s mtime = %d, want epoch 0", hdr.Name, hdr.ModTime.Unix())
		}
		if hdr.Name == "keep.txt" {
			sawKeep = true
			data, _ := io.ReadAll(epochTar)
			if string(data) != "FROM-ARCHIVED-TREE\n" {
				t.Fatalf("smudged keep.txt = %q, want uppercase", string(data))
			}
		}
	}
	if !sawKeep {
		t.Fatalf("expected keep.txt in epoch archive")
	}

	badComp := parchive.DefaultOptions()
	badComp.Tree = archivedTree
	badComp.Objects = objs
	badComp.Output = io.Discard
	badComp.Format = tarchive.FormatZip
	badComp.Timestamp = time.Unix(1_700_000_000, 0).UTC()
	badComp.CompressionLevel = -2
	if _, err := parchive.Generate(ctx, badComp); !errors.Is(err, tarchive.ErrInvalidOptions) {
		t.Fatalf("Generate(CompressionLevel=-2) = %v, want ErrInvalidArchiveOptions", err)
	}

	var zipBuf bytes.Buffer
	storeZipOpts := parchive.DefaultOptions()
	storeZipOpts.Tree = archivedTree
	storeZipOpts.Objects = objs
	storeZipOpts.Output = &zipBuf
	storeZipOpts.Format = tarchive.FormatZip
	storeZipOpts.Timestamp = time.Unix(1_700_000_000, 0).UTC()
	storeZipOpts.CompressionLevel = 0
	if _, err := parchive.Generate(ctx, storeZipOpts); err != nil {
		t.Fatalf("Generate(zip, CompressionLevel=0): %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	for _, zf := range zr.File {
		if !zf.FileInfo().IsDir() && zf.Method != zip.Store {
			t.Fatalf("zip entry %s method = %v, want zip.Store (0)", zf.Name, zf.Method)
		}
	}

	// 5. REQ-archive-option-error precedence: invalid options and mismatched IDs fail BEFORE ctx.Err()!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	nilOut := parchive.DefaultOptions()
	nilOut.Tree = archivedTree
	nilOut.Objects = objs
	nilOut.Output = nil
	nilOut.Timestamp = time.Unix(1_700_000_000, 0).UTC()
	if _, err := parchive.Generate(canceledCtx, nilOut); !errors.Is(err, tarchive.ErrInvalidOptions) {
		t.Fatalf("Generate(canceledCtx, nil Output) = %v, want ErrInvalidArchiveOptions before context.Canceled", err)
	}
	negClockOpts := parchive.DefaultOptions()
	negClockOpts.Tree = archivedTree
	negClockOpts.Objects = objs
	negClockOpts.Output = io.Discard
	negClockOpts.Clock = object.ClockFunc(func() time.Time { return time.Unix(-1, 0) })
	if _, err := parchive.Generate(canceledCtx, negClockOpts); !errors.Is(err, tarchive.ErrInvalidOptions) {
		t.Fatalf("Generate(canceledCtx, negative Clock tar) = %v, want ErrInvalidArchiveOptions before context.Canceled", err)
	}

	objs256, storeErr3 := objmem.New(object.SHA256, objmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("objmem.New: %v", storeErr3)
	}
	tr256 := persistTreeMap(t, ctx, objs256, map[string]string{"x.txt": "x\n"})
	ident := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1_700_000_000}}
	cm256, _ := object.NewCommit(ctx, object.SHA256, object.CommitSpec{
		Tree:      tr256,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c\n"),
	})
	mismatchOpts := parchive.DefaultOptions()
	mismatchOpts.Tree = archivedTree
	mismatchOpts.Commit = cm256
	mismatchOpts.Objects = objs
	mismatchOpts.Output = io.Discard
	var fmtMismatch *object.FormatMismatchError
	if _, err := parchive.Generate(canceledCtx, mismatchOpts); !errors.As(err, &fmtMismatch) {
		t.Fatalf("Generate(canceledCtx, mismatched Commit) = %v, want *object.FormatMismatchError before context.Canceled", err)
	}
}

func TestArchiveRulesTreeIsolationRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-archive-rules", "REQ-archive-worktree-rules")
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		ignoreInTree := rapid.Bool().Draw(rt, "ignoreInTree")
		ignoreInWT := rapid.Bool().Draw(rt, "ignoreInWT")
		useWT := rapid.Bool().Draw(rt, "useWT")

		treeAttr := ""
		if ignoreInTree {
			treeAttr = "target.txt export-ignore\n"
		}
		wtAttr := ""
		if ignoreInWT {
			wtAttr = "target.txt export-ignore\n"
		}

		objs, storeErr4 := objmem.New(object.SHA1, objmem.DefaultOptions())
		if storeErr4 != nil {
			rt.Fatalf("objmem.New: %v", storeErr4)
		}
		tr := persistTreeMap(t, ctx, objs, map[string]string{
			".gitattributes": treeAttr,
			"target.txt":     "tree-payload\n",
		})
		ws, _ := worktree.NewTreeWorkspace(object.SHA1, tr, objs)
		_ = ws.WriteFile(ctx, ".gitattributes", strings.NewReader(wtAttr), worktree.WriteOptions{})
		_ = ws.WriteFile(ctx, "target.txt", strings.NewReader("ws-payload\n"), worktree.WriteOptions{})

		var buf bytes.Buffer
		opts := parchive.DefaultOptions()
		opts.Tree = tr
		opts.Objects = objs
		opts.Output = &buf
		opts.Timestamp = time.Unix(1_700_000_000, 0).UTC()
		opts.Workspace = ws
		opts.WorktreeAttributes = useWT
		if _, err := parchive.Generate(ctx, opts); err != nil {
			rt.Fatalf("Generate: %v", err)
		}
		entries := readTarNamesAndContents(t, buf.Bytes())
		wantOmitted := ignoreInTree
		if useWT {
			wantOmitted = ignoreInWT
		}
		_, present := entries["target.txt"]
		if present == wantOmitted {
			rt.Fatalf("present=%v wantOmitted=%v (useWT=%v)", present, wantOmitted, useWT)
		}
		if present && entries["target.txt"] != "tree-payload\n" {
			rt.Fatalf("archived content = %q, want tree-payload", entries["target.txt"])
		}
	})
}
