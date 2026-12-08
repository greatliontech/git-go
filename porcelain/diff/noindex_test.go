package diff_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestDiffNoIndexFilesSymlinksStreamsDirectoriesAndFilters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}

	writeWS := func(path, content string, exec bool) {
		t.Helper()
		if err := ws.WriteFile(ctx, path, bytes.NewReader([]byte(content)), worktree.WriteOptions{
			CreateParents: true,
			Executable:    exec,
		}); err != nil {
			t.Fatal(err)
		}
	}
	writeWS("d1/1", "1\n", false)
	writeWS("d1/2", "2\n", false)
	writeWS("d1/conflict_type", "was-file\n", false)
	writeWS("d2/conflict_type/nested", "now-dir-file\n", false)
	writeWS("exec-tool", "#!/bin/sh\necho hi\n", true)
	writeWS("plain-tool", "#!/bin/sh\necho hi\n", false)
	if err := ws.PutSymlink(ctx, "link", "plain-tool", true); err != nil {
		t.Fatal(err)
	}

	// 1. Equal regular files produce zero differences and empty patch.
	eqRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "d1/1", "d1/1"),
		porcdiff.BytesSide("-", []byte("1\n")),
		porcdiff.DefaultNoIndexOptions(),
	)
	if err != nil {
		t.Fatalf("DiffNoIndex(equal): %v", err)
	}
	if len(eqRes.Diffs) != 0 || len(eqRes.PatchBytes) != 0 {
		t.Fatalf("expected empty diff on identical file vs stream, got %+v / %q", eqRes.Diffs, eqRes.PatchBytes)
	}

	// 2. Executable vs regular mode change (`100755` -> `100644`).
	modeRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "exec-tool", "exec-tool"),
		porcdiff.PathSide(ws, "plain-tool", "plain-tool"),
		porcdiff.DefaultNoIndexOptions(),
	)
	if err != nil {
		t.Fatalf("DiffNoIndex(mode): %v", err)
	}
	if !strings.Contains(string(modeRes.PatchBytes), "old mode 100755\nnew mode 100644\n") {
		t.Fatalf("expected mode change header:\n%s", modeRes.PatchBytes)
	}

	// 3. Regular file vs symlink (`StatusTypeChanged` split into delete `100644` + add `120000`).
	symRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "plain-tool", "plain-tool"),
		porcdiff.PathSide(ws, "link", "link"),
		porcdiff.DefaultNoIndexOptions(),
	)
	if err != nil {
		t.Fatalf("DiffNoIndex(file vs symlink): %v", err)
	}
	if len(symRes.Diffs) != 1 || symRes.Diffs[0].Status != diff.StatusTypeChanged {
		t.Fatalf("expected StatusTypeChanged, got %+v", symRes.Diffs)
	}
	if !strings.Contains(string(symRes.PatchBytes), "deleted file mode 100644") ||
		!strings.Contains(string(symRes.PatchBytes), "new file mode 120000") {
		t.Fatalf("expected split typechange patch:\n%s", symRes.PatchBytes)
	}

	// 4. AbsentSide vs ContentSide (`100644`) and Swap (`-R`).
	streamRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.AbsentSide(),
		porcdiff.ContentSide("-", object.NewStringContent("frotz\n")),
		porcdiff.DefaultNoIndexOptions(),
	)
	if err != nil {
		t.Fatalf("DiffNoIndex(/dev/null vs stream): %v", err)
	}
	if !strings.Contains(string(streamRes.PatchBytes), "new file mode 100644\nindex 0000000..0000000\n--- /dev/null\n+++ b/-\n") {
		t.Fatalf("unexpected /dev/null vs stream patch:\n%s", streamRes.PatchBytes)
	}

	// 5. Directory recursion + file paired with directory (`d1/conflict_type` deleted alongside `d2/conflict_type/nested` added).
	noRenameOpts := porcdiff.DefaultNoIndexOptions()
	noRenameOpts.Pipeline.Detection.Policy = nil
	dirRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "d1", "d1"),
		porcdiff.PathSide(ws, "d2", "d2"),
		noRenameOpts,
	)
	if err != nil {
		t.Fatalf("DiffNoIndex(d1, d2): %v", err)
	}
	var gotSummary []string
	for _, d := range dirRes.Diffs {
		path := d.Old.Path
		if !d.Old.Present {
			path = d.New.Path
		}
		gotSummary = append(gotSummary, string(d.Status)+":"+path)
	}
	wantSummary := []string{"D:d1/1", "D:d1/2", "D:d1/conflict_type", "A:d2/conflict_type/nested"}
	if strings.Join(gotSummary, ",") != strings.Join(wantSummary, ",") {
		t.Fatalf("directory diff summary = %v, want %v", gotSummary, wantSummary)
	}

	// 6. Path-prefix / negative pathspec filtering (`:!2` and `:!conflict_type`).
	filtOpts := noRenameOpts
	filtOpts.PathPrefixes = []string{":!2", ":!conflict_type"}
	filtRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "d1", "d1"),
		porcdiff.PathSide(ws, "d2", "d2"),
		filtOpts,
	)
	if err != nil {
		t.Fatalf("DiffNoIndex(filtered): %v", err)
	}
	if len(filtRes.Diffs) != 1 || filtRes.Diffs[0].Old.Path != "d1/1" {
		t.Fatalf("expected only d1/1 after exclusion filter, got %+v", filtRes.Diffs)
	}

	// 7. Top-level directory + file DWIM (`d1` vs `d1/1` -> `d1/1` vs `d1/1`, clean!).
	dwimRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "d1", "d1"),
		porcdiff.PathSide(ws, "d1/1", "d1/1"),
		porcdiff.DefaultNoIndexOptions(),
	)
	if err != nil || len(dwimRes.Diffs) != 0 {
		t.Fatalf("DWIM D vs F = (%+v, %v), want clean", dwimRes.Diffs, err)
	}

	// 8. Error cases: byte stream vs directory, PathPrefixes on non-directories, absolute PathPrefixes.
	if _, err := porcdiff.NoIndex(
		ctx,
		porcdiff.BytesSide("-", []byte("x\n")),
		porcdiff.PathSide(ws, "d1", "d1"),
		porcdiff.DefaultNoIndexOptions(),
	); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("BytesSide vs directory = %v, want ErrInvalidOptions", err)
	}
	nonDirPF := porcdiff.DefaultNoIndexOptions()
	nonDirPF.PathPrefixes = []string{"1"}
	if _, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "d1/1", "d1/1"),
		porcdiff.PathSide(ws, "d1/2", "d1/2"),
		nonDirPF,
	); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("PathPrefixes on two files = %v, want ErrInvalidOptions", err)
	}
	absPF := porcdiff.DefaultNoIndexOptions()
	absPF.PathPrefixes = []string{"/abs/path"}
	if _, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "d1", "d1"),
		porcdiff.PathSide(ws, "d2", "d2"),
		absPF,
	); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("absolute PathPrefixes = %v, want ErrInvalidOptions", err)
	}

	// 9. Programmatic Selector on NoIndexOptions and mutual exclusion with PathPrefixes.
	selOpts := porcdiff.DefaultNoIndexOptions()
	selOpts.Selector = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Path == "1" {
			return diff.Selection{Select: true}, nil
		}
		return diff.Selection{Select: false, Descendants: diff.DescendantsExclude}, nil
	})
	selRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "d1", "d1"),
		porcdiff.PathSide(ws, "d2", "d2"),
		selOpts,
	)
	if err != nil || len(selRes.Diffs) != 1 || selRes.Diffs[0].Old.Path != "d1/1" {
		t.Fatalf("NoIndex Selector = (%+v, %v), want only d1/1", selRes.Diffs, err)
	}
	selOpts.PathPrefixes = []string{"1"}
	if _, err := porcdiff.NoIndex(ctx, porcdiff.PathSide(ws, "d1", "d1"), porcdiff.PathSide(ws, "d2", "d2"), selOpts); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("simultaneous Selector + PathPrefixes = %v, want ErrInvalidOptions", err)
	}

	// 10. Two same-label "-" streams under active rename detection do not collide in overlayContentSource,
	//     and Filter / NewInboundFilter normalize streams & workspace files while rejecting typed-nil FilterFunc.
	twoStreams, err := porcdiff.NoIndex(
		ctx,
		porcdiff.BytesSide("-", []byte("alpha\nbeta\ngamma\n")),
		porcdiff.BytesSide("-", []byte("alpha\ndelta\ngamma\n")),
		porcdiff.DefaultNoIndexOptions(),
	)
	if err != nil || !strings.Contains(string(twoStreams.PatchBytes), "-beta\n+delta\n") {
		t.Fatalf("two '-' streams diff = (%q, %v)", twoStreams.PatchBytes, err)
	}

	writeWS("crlf.txt", "1\r\n", false)
	inFilterOpts := porcdiff.DefaultNoIndexOptions()
	inFilterOpts.Filter = porcdiff.NewInboundFilter(diff.InboundConverterFunc(func(_ context.Context, _ string, raw []byte) ([]byte, bool, error) {
		norm := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		return norm, !bytes.Equal(norm, raw), nil
	}))
	inFilterRes, err := porcdiff.NoIndex(
		ctx,
		porcdiff.PathSide(ws, "crlf.txt", "crlf.txt"),
		porcdiff.BytesSide("-", []byte("1\r\n")),
		inFilterOpts,
	)
	if err != nil || len(inFilterRes.Diffs) != 0 {
		t.Fatalf("NoIndex NewInboundFilter CRLF->LF = (%+v, %v), want 0 diffs", inFilterRes.Diffs, err)
	}
	badNoIdxFilter := porcdiff.DefaultNoIndexOptions()
	badNoIdxFilter.Filter = worktree.FilterFunc(nil)
	if _, err := porcdiff.NoIndex(ctx, porcdiff.AbsentSide(), porcdiff.AbsentSide(), badNoIdxFilter); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("NoIndex typed-nil FilterFunc = %v, want ErrInvalidOptions", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badNoIdxGlob := porcdiff.DefaultNoIndexOptions()
	badNoIdxGlob.GlobCompiler = pattern.GlobCompilerFunc(nil)
	if _, err := porcdiff.NoIndex(canceledCtx, porcdiff.AbsentSide(), porcdiff.AbsentSide(), badNoIdxGlob); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("NoIndex typed-nil GlobCompilerFunc on canceledCtx = %v, want ErrInvalidOptions", err)
	}
	badNoIdxGlob.PathPrefixes = []string{"1"}
	if _, err := porcdiff.NoIndex(canceledCtx, porcdiff.PathSide(ws, "d1", "d1"), porcdiff.PathSide(ws, "d2", "d2"), badNoIdxGlob); !errors.Is(err, porcdiff.ErrInvalidOptions) {
		t.Fatalf("NoIndex typed-nil GlobCompilerFunc with literal PathPrefixes on canceledCtx = %v, want ErrInvalidOptions", err)
	}
}

func TestDiffNoIndexSwapSymmetryProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		oldPresent := rapid.Bool().Draw(rt, "oldPresent")
		newPresent := rapid.Bool().Draw(rt, "newPresent")
		oldData := rapid.SliceOfBytesMatching("[a-d\n]{0,24}").Draw(rt, "oldData")
		newData := rapid.SliceOfBytesMatching("[a-d\n]{0,24}").Draw(rt, "newData")

		sOld := porcdiff.AbsentSide()
		if oldPresent {
			sOld = porcdiff.BytesSide("old.txt", oldData)
		}
		sNew := porcdiff.AbsentSide()
		if newPresent {
			sNew = porcdiff.BytesSide("new.txt", newData)
		}

		fwdOpts := porcdiff.DefaultNoIndexOptions()
		fwdOpts.Pipeline.Detection.Policy = nil
		// Forward with swapped SrcPrefix="b/", DstPrefix="a/" must match reverse (B, A) with Swap=true!
		fwdOpts.PatchRender.SrcPrefix = "b/"
		fwdOpts.PatchRender.DstPrefix = "a/"

		swpOpts := porcdiff.DefaultNoIndexOptions()
		swpOpts.Pipeline.Detection.Policy = nil
		swpOpts.Swap = true

		fwd, err := porcdiff.NoIndex(ctx, sOld, sNew, fwdOpts)
		if err != nil {
			rt.Fatalf("forward DiffNoIndex: %v", err)
		}
		swp, err := porcdiff.NoIndex(ctx, sNew, sOld, swpOpts)
		if err != nil {
			rt.Fatalf("swapped DiffNoIndex: %v", err)
		}
		if len(fwd.Diffs) != len(swp.Diffs) || !bytes.Equal(fwd.PatchBytes, swp.PatchBytes) {
			rt.Fatalf("DiffNoIndex(A, B, b/->a/) != DiffNoIndex(B, A, Swap=true):\nfwd=%s\nswp=%s", fwd.PatchBytes, swp.PatchBytes)
		}
		if len(swp.PatchBytes) > 0 && !strings.HasPrefix(string(swp.PatchBytes), "diff --git b/") {
			rt.Fatalf("Swap=true must render b/ then a/ header, got:\n%s", swp.PatchBytes)
		}
	})
}
