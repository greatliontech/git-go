package attr_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestWorkspaceTreeSourceRulesLinksDirectoriesAndConcurrency(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-tree-source",
		"REQ-worktree-rules-link",
		"REQ-worktree-rules-file-kind",
		"REQ-worktree-rules-file-directory",
		"REQ-worktree-rules-attr-leading-link",
		"REQ-worktree-rules-optional",
		"REQ-worktree-rules-read-instance",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	ws := mustWorkspace(t, object.SHA1, nil, store)

	// Populate regular rule file, final symlink, directory at .gitattributes,
	// in-root leading directory symlink, and escaping leading directory symlink.
	if err := ws.WriteFile(ctx, "real/.gitattributes", strings.NewReader("*.go text\n"), worktree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "target_rules", strings.NewReader("* binary\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "final_sym"); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "final_sym/.gitattributes", "../target_rules", true); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "dir_rule/.gitattributes"); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "inroot_link", "real", true); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "escape_link", "../../outside", true); err != nil {
		t.Fatal(err)
	}

	src := attr.WorkspaceTreeSource(ws)

	// Absent optional file -> Available: false, nil.
	res, err := src.ReadAttrFile(ctx, ".gitattributes")
	if err != nil || res.Available {
		t.Fatalf("absent .gitattributes = (%+v, %v), want Available=false", res, err)
	}

	// Regular file -> Available: true.
	res, err = src.ReadAttrFile(ctx, "real/.gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.go text\n" {
		t.Fatalf("regular real/.gitattributes = (%+v, %v)", res, err)
	}

	// Final symlink -> Available: false, nil (must NOT dereference target_rules).
	res, err = src.ReadAttrFile(ctx, "final_sym/.gitattributes")
	if err != nil || res.Available || len(res.Data) != 0 {
		t.Fatalf("final symlink .gitattributes = (%+v, %v), want Available=false", res, err)
	}

	// Directory at .gitattributes -> Available: true, empty Data.
	res, err = src.ReadAttrFile(ctx, "dir_rule/.gitattributes")
	if err != nil || !res.Available || len(res.Data) != 0 {
		t.Fatalf("directory .gitattributes = (%+v, %v), want Available=true empty", res, err)
	}

	// Leading symlink inside root -> followed to real/.gitattributes!
	res, err = src.ReadAttrFile(ctx, "inroot_link/.gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.go text\n" {
		t.Fatalf("in-root leading symlink = (%+v, %v)", res, err)
	}

	// Leading symlink escaping root -> worktree.ErrOutsideRoot!
	if _, err := src.ReadAttrFile(ctx, "escape_link/.gitattributes"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("escaping leading symlink = %v, want worktree.ErrOutsideRoot", err)
	}

	// KindOther and concurrent replacement between Lstat and Open.
	lstatCalls := 0
	replacedToDir := &hookWorkspace{
		Workspace: ws,
		lstatHook: func(_ context.Context, path string) (worktree.WorkspaceEntry, error, bool) {
			if path == "other/.gitattributes" {
				return worktree.WorkspaceEntry{Name: ".gitattributes", Path: path, Kind: worktree.KindOther}, nil, true
			}
			if path == "race/.gitattributes" {
				lstatCalls++
				if lstatCalls == 1 {
					return worktree.WorkspaceEntry{Name: ".gitattributes", Path: path, Kind: worktree.KindRegular}, nil, true
				}
				return worktree.WorkspaceEntry{Name: ".gitattributes", Path: path, Kind: worktree.KindDirectory}, nil, true
			}
			return worktree.WorkspaceEntry{}, nil, false
		},
		openHook: func(_ context.Context, path string) (io.ReadCloser, error, bool) {
			if path == "race/.gitattributes" {
				return nil, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Op: "open", Path: path}, true
			}
			return nil, nil, false
		},
	}
	hookSrc := attr.WorkspaceTreeSource(replacedToDir)
	if res, err := hookSrc.ReadAttrFile(ctx, "other/.gitattributes"); err != nil || res.Available {
		t.Fatalf("KindOther .gitattributes = (%+v, %v), want Available=false", res, err)
	}
	if res, err := hookSrc.ReadAttrFile(ctx, "race/.gitattributes"); err != nil || !res.Available || len(res.Data) != 0 {
		t.Fatalf("concurrent regular->directory replacement = (%+v, %v), want Available=true empty", res, err)
	}

	// Concurrent regular -> regular replacement (Open returns ErrNoEntry on attempt 0, succeeds on attempt 1).
	regOpenCalls := 0
	replacedToRegular := &hookWorkspace{
		Workspace: ws,
		lstatHook: func(_ context.Context, path string) (worktree.WorkspaceEntry, error, bool) {
			if path == "race_reg/.gitattributes" {
				return worktree.WorkspaceEntry{Name: ".gitattributes", Path: path, Kind: worktree.KindRegular}, nil, true
			}
			return worktree.WorkspaceEntry{}, nil, false
		},
		openHook: func(_ context.Context, path string) (io.ReadCloser, error, bool) {
			if path == "race_reg/.gitattributes" {
				regOpenCalls++
				if regOpenCalls == 1 {
					return nil, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Op: "open", Path: path}, true
				}
				return io.NopCloser(strings.NewReader("*.go text\n")), nil, true
			}
			return nil, nil, false
		},
	}
	if res, err := attr.WorkspaceTreeSource(replacedToRegular).ReadAttrFile(ctx, "race_reg/.gitattributes"); err != nil || !res.Available || string(res.Data) != "*.go text\n" {
		t.Fatalf("concurrent regular->regular replacement = (%+v, %v), want Available=true *.go text", res, err)
	}

	// Panic on nil Workspace.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on WorkspaceTreeSource(nil)")
			}
		}()
		_ = attr.WorkspaceTreeSource(nil)
	}()
}

func TestIndexAndObjectTreeSources(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-tree-source",
		"REQ-worktree-rules-blob-source",
		"REQ-worktree-rules-index-attributes",
		"REQ-worktree-rules-nonblob",
		"REQ-worktree-rules-optional",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	bStage0 := mustBlob(t, store, "*.go text\n")
	bStage1 := mustBlob(t, store, "*.go -text\n")
	bStage2 := mustBlob(t, store, "*.go eol=lf\n")
	bStage3 := mustBlob(t, store, "*.go eol=crlf\n")
	bSymlink := mustBlob(t, store, "*.sym linkattr=1\n")
	bSparseAttr := mustBlob(t, store, "*.rs rust\n")
	sparseSubTree := mustTree(t, store, treeEntrySpec{
		Name:   ".gitattributes",
		Mode:   object.ModeRegular,
		Object: bSparseAttr,
	})
	nonBlobCommit := mustCommit(t, store, sparseSubTree)

	// 1. Absent index snapshot -> Available: false.
	absentIdxSrc := attr.IndexTreeSource(index.NewReader(nil), store)
	if res, err := absentIdxSrc.ReadAttrFile(ctx, ".gitattributes"); err != nil || res.Available {
		t.Fatalf("absent index snapshot = (%+v, %v)", res, err)
	}

	// 2. Index with stage 0, conflicted (stages 1,2,3 -> selects stage 2!),
	// conflicted without stage 2 (stages 1,3 -> absent!), symlink entry (reads blob bytes!),
	// gitlink entry (non-blob -> absent!), commit ID on regular mode (non-blob -> absent!),
	// and stage-0 040000 sparse directory entry!
	idx := mustIndex(t, object.SHA1,
		index.Entry{Path: ".gitattributes", Stage: index.StageMerged, Mode: object.ModeRegular, ID: bStage0.ID()},
		index.Entry{Path: "conflicted/.gitattributes", Stage: index.StageBase, Mode: object.ModeRegular, ID: bStage1.ID()},
		index.Entry{Path: "conflicted/.gitattributes", Stage: index.StageOurs, Mode: object.ModeRegular, ID: bStage2.ID()},
		index.Entry{Path: "conflicted/.gitattributes", Stage: index.StageTheirs, Mode: object.ModeRegular, ID: bStage3.ID()},
		index.Entry{Path: "deleted_ours/.gitattributes", Stage: index.StageBase, Mode: object.ModeRegular, ID: bStage1.ID()},
		index.Entry{Path: "deleted_ours/.gitattributes", Stage: index.StageTheirs, Mode: object.ModeRegular, ID: bStage3.ID()},
		index.Entry{Path: "symlinked/.gitattributes", Stage: index.StageMerged, Mode: object.ModeSymlink, ID: bSymlink.ID()},
		index.Entry{Path: "gitlink/.gitattributes", Stage: index.StageMerged, Mode: object.ModeGitlink, ID: nonBlobCommit.ID()},
		index.Entry{Path: "wrongkind/.gitattributes", Stage: index.StageMerged, Mode: object.ModeRegular, ID: nonBlobCommit.ID()},
		index.Entry{Path: "sparsedir/", Stage: index.StageMerged, Mode: object.ModeDir, ID: sparseSubTree.ID(), Flags: index.Flags{SkipWorktree: true}},
	)
	idxSrc := attr.IndexTreeSource(index.NewReader(idx), store)

	res, err := idxSrc.ReadAttrFile(ctx, ".gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.go text\n" {
		t.Fatalf("stage 0 .gitattributes = (%+v, %v)", res, err)
	}
	res, err = idxSrc.ReadAttrFile(ctx, "conflicted/.gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.go eol=lf\n" {
		t.Fatalf("conflicted stage 2 .gitattributes = (%+v, %v)", res, err)
	}
	res, err = idxSrc.ReadAttrFile(ctx, "deleted_ours/.gitattributes")
	if err != nil || res.Available {
		t.Fatalf("stages 1&3 without stage 2 = (%+v, %v), want Available=false", res, err)
	}
	res, err = idxSrc.ReadAttrFile(ctx, "symlinked/.gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.sym linkattr=1\n" {
		t.Fatalf("symlink mode blob in index = (%+v, %v)", res, err)
	}
	res, err = idxSrc.ReadAttrFile(ctx, "gitlink/.gitattributes")
	if err != nil || res.Available {
		t.Fatalf("gitlink in index = (%+v, %v), want Available=false", res, err)
	}
	res, err = idxSrc.ReadAttrFile(ctx, "wrongkind/.gitattributes")
	if err != nil || res.Available {
		t.Fatalf("non-blob object in index = (%+v, %v), want Available=false", res, err)
	}
	res, err = idxSrc.ReadAttrFile(ctx, "sparsedir/.gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.rs rust\n" {
		t.Fatalf("sparse directory .gitattributes in index = (%+v, %v)", res, err)
	}

	// Nil object.Reader fails with ErrCapabilityUnavailable when an index blob must be loaded.
	noObjsIdxSrc := attr.IndexTreeSource(index.NewReader(idx), nil)
	if _, err := noObjsIdxSrc.ReadAttrFile(ctx, ".gitattributes"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("IndexTreeSource(nil objs) = %v, want object.ErrCapabilityUnavailable", err)
	}

	// IndexSnapshotSource handles nil snapshots cleanly and deep-clones caller-owned Index values.
	if res, err := attr.IndexSnapshotSource(nil, store).ReadAttrFile(ctx, ".gitattributes"); err != nil || res.Available {
		t.Fatalf("IndexSnapshotSource(nil) = (%+v, %v), want Available=false", res, err)
	}
	mutIdx := idx.Clone()
	snapSrc := attr.IndexSnapshotSource(mutIdx, store)
	if _, err := mutIdx.Remove(".gitattributes"); err != nil {
		t.Fatal(err)
	}
	if res, err := snapSrc.ReadAttrFile(ctx, ".gitattributes"); err != nil || !res.Available || string(res.Data) != "*.go text\n" {
		t.Fatalf("IndexSnapshotSource after caller mutation = (%+v, %v)", res, err)
	}

	// 3. ObjectTreeSource: nil root, regular/symlink blobs, directory/non-tree entries, and lazy resolution.
	if res, err := attr.ObjectTreeSource(nil, store).ReadAttrFile(ctx, ".gitattributes"); err != nil || res.Available {
		t.Fatalf("ObjectTreeSource(nil root) = (%+v, %v)", res, err)
	}

	subDirAsAttr := mustTree(t, store, treeEntrySpec{Name: "child", Mode: object.ModeRegular, Object: bStage0})
	symDirTree := mustTree(t, store,
		treeEntrySpec{Name: ".gitattributes", Mode: object.ModeSymlink, Object: bSymlink},
	)
	rootTree := mustTree(t, store,
		treeEntrySpec{Name: ".gitattributes", Mode: object.ModeRegular, Object: bStage0},
		treeEntrySpec{Name: "dir_attr", Mode: object.ModeDir, Object: mustTree(t, store,
			treeEntrySpec{Name: ".gitattributes", Mode: object.ModeDir, Object: subDirAsAttr},
		)},
		treeEntrySpec{Name: "file_parent", Mode: object.ModeRegular, Object: bStage1},
		treeEntrySpec{Name: "sym", Mode: object.ModeDir, Object: symDirTree},
	)
	rawRootBytes, err := object.ReadAll(ctx, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	lazyRoot, err := object.NewLazyObject(rootTree.ID(), object.KindTree, object.NewBytesContent(rawRootBytes), nil)
	if err != nil {
		t.Fatal(err)
	}

	treeSrc := attr.ObjectTreeSource(lazyRoot.(object.Tree), store)
	res, err = treeSrc.ReadAttrFile(ctx, ".gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.go text\n" {
		t.Fatalf("ObjectTreeSource root = (%+v, %v)", res, err)
	}
	res, err = treeSrc.ReadAttrFile(ctx, "sym/.gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.sym linkattr=1\n" {
		t.Fatalf("ObjectTreeSource symlink blob = (%+v, %v)", res, err)
	}
	res, err = treeSrc.ReadAttrFile(ctx, "dir_attr/.gitattributes")
	if err != nil || res.Available {
		t.Fatalf("ObjectTreeSource ModeDir at .gitattributes = (%+v, %v), want Available=false", res, err)
	}
	res, err = treeSrc.ReadAttrFile(ctx, "file_parent/.gitattributes")
	if err != nil || res.Available {
		t.Fatalf("ObjectTreeSource non-dir intermediate = (%+v, %v), want Available=false", res, err)
	}
	if _, err := attr.ObjectTreeSource(lazyRoot.(object.Tree), nil).ReadAttrFile(ctx, ".gitattributes"); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ObjectTreeSource(lazy without objs) = %v, want ErrNotFound", err)
	}
}

func TestFallbackBytesAndRootSources(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-sources",
		"REQ-worktree-rules-fallback",
		"REQ-worktree-rules-value-bytes",
		"REQ-worktree-rules-value-stable",
		"REQ-worktree-rules-optional",
	)

	ctx := context.Background()

	// Nil TreeSourceFunc returns Available: false cleanly (and validates path/ctx).
	var nilTreeFn attr.TreeSourceFunc
	if res, err := nilTreeFn.ReadAttrFile(ctx, ".gitattributes"); err != nil || res.Available {
		t.Fatalf("nil TreeSourceFunc = (%+v, %v)", res, err)
	}
	if _, err := nilTreeFn.ReadAttrFile(ctx, "../outside"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("nil TreeSourceFunc(../outside) = %v, want ErrOutsideRoot", err)
	}

	// BytesTreeSource and NewBytesSource deep-clone caller buffers (REQ-worktree-rules-value-stable).
	rawTreeData := []byte("*.go text\n")
	rawMap := map[string]attr.ByteTreeEntry{
		".gitattributes":     {Data: rawTreeData},
		"dir/.gitattributes": {IsDir: true},
	}
	bSrc := attr.BytesTreeSource(rawMap)
	rawTreeData[0] = '#'
	delete(rawMap, ".gitattributes")

	res, err := bSrc.ReadAttrFile(ctx, ".gitattributes")
	if err != nil || !res.Available || string(res.Data) != "*.go text\n" {
		t.Fatalf("BytesTreeSource after caller mutation = (%+v, %v)", res, err)
	}
	res.Data[0] = '#'
	res2, err := bSrc.ReadAttrFile(ctx, ".gitattributes")
	if err != nil || string(res2.Data) != "*.go text\n" {
		t.Fatalf("BytesTreeSource after returned slice mutation = (%+v, %v)", res2, err)
	}

	rawRootBuf := []byte("*.bin binary\n")
	rootSrc := attr.NewBytesSource(attr.SourceLocal, "info/attributes", rawRootBuf)
	rawRootBuf[0] = '#'
	sd, err := rootSrc.ReadSource(ctx)
	if err != nil || !sd.Present || string(sd.Data) != "*.bin binary\n" {
		t.Fatalf("NewBytesSource after caller mutation = (%+v, %v)", sd, err)
	}

	// NewSource supports optional absence and present payloads.
	optAbsent := attr.NewSource(attr.SourceUser, "user/attr", func(context.Context) (attr.SourceData, error) {
		return attr.SourceData{Present: false}, nil
	})
	if sd, err := optAbsent.ReadSource(ctx); err != nil || sd.Present {
		t.Fatalf("optional absent Source = (%+v, %v)", sd, err)
	}
	optPresent := attr.NewSource(attr.SourceUser, "user/attr", func(context.Context) (attr.SourceData, error) {
		return attr.SourceData{Present: true, Data: []byte("*.txt text\n")}, nil
	})
	if sd, err := optPresent.ReadSource(ctx); err != nil || !sd.Present || string(sd.Data) != "*.txt text\n" {
		t.Fatalf("NewSource present payload = (%+v, %v)", sd, err)
	}

	// FallbackTreeSource:
	// - skips absent, final-symlink, and >=100MiB oversized sources (preserving DiagOversizedSource!)
	// - stops at empty readable file or directory
	// - stops immediately on read error without consulting later sources!
	store := newMemObjectStore(object.SHA1)
	ws := mustWorkspace(t, object.SHA1, nil, store)
	if err := ws.WriteFile(ctx, "empty/.gitattributes", bytes.NewReader(nil), worktree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "isdir/.gitattributes"); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "sym"); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "sym/.gitattributes", "../empty/.gitattributes", true); err != nil {
		t.Fatal(err)
	}

	hookWS := &hookWorkspace{
		Workspace: ws,
		lstatHook: func(_ context.Context, path string) (worktree.WorkspaceEntry, error, bool) {
			if path == "huge/.gitattributes" || path == "fail/.gitattributes" {
				return worktree.WorkspaceEntry{Name: ".gitattributes", Path: path, Kind: worktree.KindRegular}, nil, true
			}
			return worktree.WorkspaceEntry{}, nil, false
		},
		openHook: func(_ context.Context, path string) (io.ReadCloser, error, bool) {
			if path == "huge/.gitattributes" {
				return &repeatZeroReadCloser{remaining: attr.MaxAttrSourceSize + 64}, nil, true
			}
			if path == "fail/.gitattributes" {
				return nil, errors.New("permission denied"), true
			}
			return nil, nil, false
		},
	}

	secondCalledFor := make(map[string]int)
	secondSrc := attr.TreeSourceFunc(func(_ context.Context, rel string) (attr.TreeResult, error) {
		secondCalledFor[rel]++
		return attr.TreeResult{
			Available: true,
			Data:      []byte("* from_fallback=1\n"),
		}, nil
	})

	fb := attr.FallbackTreeSource(nil, attr.WorkspaceTreeSource(hookWS), secondSrc)

	// Absent -> falls back to secondSrc.
	if r, err := fb.ReadAttrFile(ctx, "absent/.gitattributes"); err != nil || !r.Available || string(r.Data) != "* from_fallback=1\n" {
		t.Fatalf("fallback on absent = (%+v, %v)", r, err)
	}
	// Final symlink -> falls back to secondSrc.
	if r, err := fb.ReadAttrFile(ctx, "sym/.gitattributes"); err != nil || !r.Available || string(r.Data) != "* from_fallback=1\n" {
		t.Fatalf("fallback on symlink = (%+v, %v)", r, err)
	}
	// Oversized (>=100MiB) -> records DiagOversizedSource AND falls back to secondSrc!
	rHuge, err := fb.ReadAttrFile(ctx, "huge/.gitattributes")
	if err != nil || !rHuge.Available || string(rHuge.Data) != "* from_fallback=1\n" || len(rHuge.Diagnostics) != 1 || rHuge.Diagnostics[0].Kind != attr.DiagOversizedSource {
		t.Fatalf("fallback on oversized = (%+v, %v)", rHuge, err)
	}
	// Empty readable file -> stops at first source (secondSrc NOT called).
	if r, err := fb.ReadAttrFile(ctx, "empty/.gitattributes"); err != nil || !r.Available || len(r.Data) != 0 || secondCalledFor["empty/.gitattributes"] != 0 {
		t.Fatalf("fallback on empty file = (%+v, %v), secondCalls=%d", r, err, secondCalledFor["empty/.gitattributes"])
	}
	// Directory at .gitattributes -> stops at first source (secondSrc NOT called).
	if r, err := fb.ReadAttrFile(ctx, "isdir/.gitattributes"); err != nil || !r.Available || len(r.Data) != 0 || secondCalledFor["isdir/.gitattributes"] != 0 {
		t.Fatalf("fallback on directory = (%+v, %v), secondCalls=%d", r, err, secondCalledFor["isdir/.gitattributes"])
	}
	// Read failure -> fails immediately WITHOUT calling secondSrc!
	if _, err := fb.ReadAttrFile(ctx, "fail/.gitattributes"); err == nil || secondCalledFor["fail/.gitattributes"] != 0 {
		t.Fatalf("fallback on read failure = %v, secondCalls=%d", err, secondCalledFor["fail/.gitattributes"])
	}
}

func TestRapidFallbackTreeSourceProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-worktree-rules-fallback")

	const (
		stepAbsent = iota
		stepEmpty
		stepPopulated
		stepError
	)

	rapid.Check(t, func(rt *rapid.T) {
		steps := rapid.SliceOfN(rapid.IntRange(stepAbsent, stepError), 1, 5).Draw(rt, "steps")
		called := make([]bool, len(steps))
		sources := make([]attr.TreeSource, len(steps))

		var wantErr bool
		var wantAvail bool
		var wantIdx = -1
		decided := false

		for i, kind := range steps {
			idx := i
			k := kind
			if !decided {
				switch k {
				case stepAbsent:
				case stepEmpty, stepPopulated:
					wantAvail = true
					wantIdx = idx
					decided = true
				case stepError:
					wantErr = true
					wantIdx = idx
					decided = true
				}
			}
			sources[i] = attr.TreeSourceFunc(func(_ context.Context, _ string) (attr.TreeResult, error) {
				called[idx] = true
				switch k {
				case stepAbsent:
					return attr.TreeResult{Available: false}, nil
				case stepEmpty:
					return attr.TreeResult{Available: true}, nil
				case stepPopulated:
					return attr.TreeResult{Available: true, Data: []byte("*.txt text\n")}, nil
				default:
					return attr.TreeResult{}, errors.New("io error")
				}
			})
		}

		res, err := attr.FallbackTreeSource(sources...).ReadAttrFile(context.Background(), ".gitattributes")
		if wantErr {
			if err == nil {
				rt.Fatal("expected read error from FallbackTreeSource")
			}
			for j := wantIdx + 1; j < len(called); j++ {
				if called[j] {
					rt.Fatalf("source %d called after error at %d", j, wantIdx)
				}
			}
			return
		}
		if err != nil {
			rt.Fatalf("unexpected error: %v", err)
		}
		if res.Available != wantAvail {
			rt.Fatalf("Available = %v, want %v", res.Available, wantAvail)
		}
		if wantAvail {
			for j := wantIdx + 1; j < len(called); j++ {
				if called[j] {
					rt.Fatalf("source %d called after available source at %d", j, wantIdx)
				}
			}
		}
	})
}
