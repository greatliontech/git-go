package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestMovePathsPreservesStagedBlobSkipErrorsSparseAndIndexOnly(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-mv-check",
		"REQ-porcelain-mv-options",
		"REQ-porcelain-mv-compose",
		"REQ-porcelain-mv-submodule",
		"REQ-porcelain-mv-index-only",
		"REQ-porcelain-path-guarantees",
		"REQ-porcelain-submodule-path-guarantees",
	)

	rig := newWTRig(t)
	c1 := rig.seedMainAt(t, map[string]string{
		"a.txt":        "staged-v1\n",
		"occupied.txt": "occ\n",
		"dir/one.txt":  "one\n",
		"dir/two.txt":  "two\n",
		"sparse.txt":   "sp\n",
	}, "c1\n", 1700000100)
	tgt := rig.target(t)

	// 1. Path confinement is NEVER bypassed by SkipErrors (`REQ-porcelain-mv-options`).
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"../escape.txt"},
		Destination: "dest.txt",
		SkipErrors:  true,
	}); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("MovePaths(../escape, SkipErrors=true) = %v, want ErrOutsideRoot", err)
	}

	// 2. Modify `a.txt` on disk WITHOUT staging; moving `a.txt -> moved.txt` must preserve staged blob ID of `staged-v1\n` while renaming the unstaged file on disk (`REQ-porcelain-mv-compose`)!
	beforeIdx, err := rig.wt.Index(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	origA, ok := beforeIdx.Entry("a.txt")
	if !ok {
		t.Fatal("a.txt missing in index")
	}
	rig.writeFile(t, "a.txt", "unstaged-v2\n")

	// DryRun first:
	dryMv, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"a.txt"},
		Destination: "moved.txt",
		DryRun:      true,
	})
	if err != nil || !dryMv.DryRun || !rig.fileExists(t, "a.txt") || rig.fileExists(t, "moved.txt") {
		t.Fatalf("MovePaths(DryRun) = (%+v, %v)", dryMv, err)
	}

	mvRes, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"a.txt"},
		Destination: "moved.txt",
	})
	if err != nil || rig.fileExists(t, "a.txt") || rig.readFile(t, "moved.txt") != "unstaged-v2\n" {
		t.Fatalf("MovePaths(a.txt -> moved.txt) = (%+v, %v)", mvRes, err)
	}
	afterIdx, err := rig.wt.Index(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	movedEnt, ok := afterIdx.Entry("moved.txt")
	if !ok || movedEnt.ID != origA.ID {
		t.Fatalf("moved.txt index ID = %s, want preserved staged ID %s", movedEnt.ID, origA.ID)
	}
	headRes, err := reference.Resolve(rig.ctx, rig.refs, reference.MustNewName("HEAD"))
	if err != nil || headRes.ID != c1.ID() {
		t.Fatalf("HEAD changed during MovePaths: (%+v, %v)", headRes, err)
	}

	// 3. Occupied destination refused without Force, skipped with SkipErrors, overwritten with Force (`REQ-porcelain-mv-check`, `REQ-porcelain-mv-options`).
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"moved.txt"},
		Destination: "occupied.txt",
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("MovePaths(onto occupied without Force) = %v, want ErrPreconditionFailed", err)
	}
	skipRes, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"untracked.txt", "moved.txt"},
		Destination: "occupied.txt",
		SkipErrors:  true,
	})
	// Note: 2 sources to non-directory destination fails destination-directory check; test single skipped source:
	_ = skipRes
	skipOne, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"moved.txt"},
		Destination: "occupied.txt",
		SkipErrors:  true,
	})
	if err != nil || !skipOne.Unchanged || len(skipOne.Skipped) != 1 {
		t.Fatalf("MovePaths(SkipErrors=true) = (%+v, %v)", skipOne, err)
	}

	forceMv, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"moved.txt"},
		Destination: "occupied.txt",
		Force:       true,
	})
	if err != nil || rig.fileExists(t, "moved.txt") || rig.readFile(t, "occupied.txt") != "unstaged-v2\n" || len(forceMv.AppliedRenames) != 1 {
		t.Fatalf("MovePaths(Force=true) = (%+v, %v)", forceMv, err)
	}

	// 4. Directory move into itself refused; directory move to `renamed-dir` expands tracked entries (`REQ-porcelain-mv-check`, `REQ-porcelain-mv-compose`).
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"dir"},
		Destination: "dir/sub",
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("MovePaths(dir into self) = %v, want ErrPreconditionFailed", err)
	}
	dirMv, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"dir"},
		Destination: "renamed-dir",
	})
	if err != nil || !rig.fileExists(t, "renamed-dir/one.txt") || !rig.fileExists(t, "renamed-dir/two.txt") || len(dirMv.IndexMovedEntries) != 2 {
		t.Fatalf("MovePaths(dir -> renamed-dir) = (%+v, %v)", dirMv, err)
	}

	// 5. IndexOnly move & Sparse absent-file move (`REQ-porcelain-mv-index-only`).
	idxOnlyRes, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"occupied.txt"},
		Destination: "idx-renamed.txt",
		IndexOnly:   true,
	})
	if err != nil || !rig.fileExists(t, "occupied.txt") || rig.fileExists(t, "idx-renamed.txt") || len(idxOnlyRes.IndexMovedEntries) != 1 {
		t.Fatalf("MovePaths(IndexOnly) = (%+v, %v)", idxOnlyRes, err)
	}

	// Mark `sparse.txt` skip-worktree and remove its disk file -> refused without IncludeSparse, moves index entry cleanly with IncludeSparse!
	curIdx, _ := rig.wt.Index(rig.ctx)
	spEnt, _ := curIdx.Entry("sparse.txt")
	spEnt.Flags.SkipWorktree = true
	_, _ = rig.wt.SetEntries(rig.ctx, []index.Entry{spEnt}, worktree.DirectSetOptions{})
	_ = rig.ws.Remove(rig.ctx, "sparse.txt")

	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"sparse.txt"},
		Destination: "sparse-moved.txt",
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("MovePaths(sparse without IncludeSparse) = %v, want ErrPreconditionFailed", err)
	}
	spMv, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:       []string{"sparse.txt"},
		Destination:   "sparse-moved.txt",
		IncludeSparse: true,
	})
	if err != nil || !slices.ContainsFunc(spMv.IndexMovedEntries, func(p porcwt.MovePair) bool { return p.Destination == "sparse-moved.txt" }) {
		t.Fatalf("MovePaths(sparse with IncludeSparse) = (%+v, %v)", spMv, err)
	}

	// 6. Cone-boundary Sparse enforcement (`REQ-porcelain-mv-options`, `REQ-porcelain-mv-index-only`):
	// - Moving in-cone file into out-of-cone destination requires IncludeSparse;
	// - Moving into sparse-only directory expands destination path;
	// - Moving out-of-cone file into in-cone destination materializes workspace file and clears SkipWorktree!
	coneMatcher := worktree.SparseMatcherFunc(func(_ context.Context, path string) (bool, error) {
		return !strings.HasPrefix(path, "outcone/"), nil
	})
	rig.writeFile(t, "incone.txt", "cone-body\n")
	if _, err := rig.wt.Add(rig.ctx, worktree.AddOptions{Items: worktree.LiteralAddItems("incone.txt")}); err != nil {
		t.Fatal(err)
	}
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"incone.txt"},
		Destination: "outcone/incone.txt",
		Sparse:      coneMatcher,
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("MovePaths(in-cone -> out-of-cone without IncludeSparse) = %v, want ErrPreconditionFailed", err)
	}
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:       []string{"incone.txt"},
		Destination:   "outcone/incone.txt",
		Sparse:        coneMatcher,
		IncludeSparse: true,
	}); err != nil {
		t.Fatalf("MovePaths(in-cone -> out-of-cone with IncludeSparse): %v", err)
	}
	if rig.fileExists(t, "incone.txt") {
		t.Fatal("clean file moved out of cone should be removed from workspace")
	}
	afterOutIdx, _ := rig.wt.Index(rig.ctx)
	if outEnt, ok := afterOutIdx.Entry("outcone/incone.txt"); !ok || !outEnt.Flags.SkipWorktree {
		t.Fatalf("outcone/incone.txt entry = (%+v, %v), want SkipWorktree=true", outEnt, ok)
	}

	// Move out-of-cone `outcone/incone.txt` back into in-cone `back-incone.txt`: materializes file & clears SkipWorktree!
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:       []string{"outcone/incone.txt"},
		Destination:   "back-incone.txt",
		Sparse:        coneMatcher,
		IncludeSparse: true,
	}); err != nil {
		t.Fatalf("MovePaths(out-of-cone -> in-cone): %v", err)
	}
	if got := rig.readFile(t, "back-incone.txt"); got != "cone-body\n" {
		t.Fatalf("materialized back-incone.txt = %q, want cone-body", got)
	}
	afterInIdx, _ := rig.wt.Index(rig.ctx)
	if inEnt, ok := afterInIdx.Entry("back-incone.txt"); !ok || inEnt.Flags.SkipWorktree {
		t.Fatalf("back-incone.txt entry = (%+v, %v), want SkipWorktree=false", inEnt, ok)
	}

	// 7. Populated `160000` submodule move via `porcelain/submodule.Move` (`REQ-porcelain-mv-submodule`, `REQ-porcelain-submodule-path-guarantees`)!
	subRig := newWTRig(t)
	subRig.seedMainAt(t, map[string]string{"readme.txt": "hi\n"}, "init\n", 1700000100)
	subTgt, subHandle, subCommitID := subRig.seedPopulatedSubmodule(t, "libsub", "subs/old")
	subMvRes, err := porcwt.MovePaths(subRig.ctx, subTgt, porcwt.MovePathsOptions{
		Sources:     []string{"subs/old"},
		Destination: "subs/new",
	})
	if err != nil {
		t.Fatalf("MovePaths(submodule): %v", err)
	}
	if len(subMvRes.SubmoduleMoves) != 1 || subHandle.SubmodulePath() != "subs/new" {
		t.Fatalf("MovePaths(submodule) = %+v, handlePath=%q", subMvRes, subHandle.SubmodulePath())
	}
	subIdx, _ := subRig.wt.Index(subRig.ctx)
	if gl, ok := subIdx.Entry("subs/new"); !ok || gl.Mode != object.ModeGitlink || gl.ID != subCommitID {
		t.Fatalf("moved submodule gitlink = (%+v, %v)", gl, ok)
	}
	if !strings.Contains(subRig.readFile(t, ".gitmodules"), "path = subs/new") {
		t.Fatalf(".gitmodules not updated after submodule MovePaths: %q", subRig.readFile(t, ".gitmodules"))
	}

	// 8. `.git` destination & PathValidator preflight checks must refuse BEFORE any
	//    workspace mutation and must NEVER be suppressed by SkipErrors!
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"back-incone.txt"},
		Destination: ".git",
		Force:       true,
		SkipErrors:  true,
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("MovePaths(Destination=.git) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"back-incone.txt"},
		Destination: ".git/config",
		Force:       true,
		SkipErrors:  true,
	}); !errors.Is(err, porcwt.ErrInvalidOptions) {
		t.Fatalf("MovePaths(Destination=.git/config) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcwt.MovePaths(rig.ctx, tgt, porcwt.MovePathsOptions{
		Sources:     []string{"back-incone.txt"},
		Destination: "forbidden-name.txt",
		SkipErrors:  true,
		PathValidator: index.EntryValidatorFunc(func(path string, _ object.Mode, stage index.Stage) error {
			if path == "forbidden-name.txt" {
				return &index.InvalidEntryError{Path: path, Stage: stage, Reason: "forbidden by policy"}
			}
			return nil
		}),
	}); !errors.Is(err, index.ErrInvalidEntry) {
		t.Fatalf("MovePaths(PathValidator denial with SkipErrors) = %v, want index.ErrInvalidEntry", err)
	}
	if !rig.fileExists(t, "back-incone.txt") || rig.fileExists(t, "forbidden-name.txt") {
		t.Fatal("MovePaths mutated workspace before PathValidator preflight failure")
	}

	// 9. Partially-sparse directory moved into cone + FilterClean/FilterSmudge + ReadOnly!
	crlfFilter := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, r io.Reader) (io.ReadCloser, error) {
		raw, rErr := io.ReadAll(r)
		if rErr != nil {
			return nil, rErr
		}
		if req.Direction == worktree.FilterClean {
			return io.NopCloser(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))), nil
		}
		return io.NopCloser(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\n"), []byte("\r\n")))), nil
	})
	mixRig := newWTRig(t)
	mixRig.seedMainAt(t, map[string]string{
		"mixed/in.txt":  "in-line\n",
		"mixed/out.txt": "out-line\n",
	}, "mixed\n", 1700000100)
	mixTgt := mixRig.target(t)

	// Mark `mixed/out.txt` sparse (`SkipWorktree: true`) and remove it from workspace,
	// while writing smudged CRLF to `mixed/in.txt` on disk:
	_ = mixRig.ws.Remove(mixRig.ctx, "mixed/out.txt")
	mixRig.writeFile(t, "mixed/in.txt", "in-line\r\n")
	mixLease, _ := mixRig.idxStore.LockIndex(mixRig.ctx, 0)
	mixIdx := mixLease.Snapshot().Index.Clone()
	if outE, ok := mixIdx.Entry("mixed/out.txt"); ok {
		outE.Flags.SkipWorktree = true
		_ = mixIdx.Set(outE)
	}
	_, _ = mixLease.Commit(mixRig.ctx, mixIdx)

	// Move partially-sparse `mixed` -> `incone-dir` with Filter + ReadOnly:
	// `incone-dir/out.txt` must be materialized with smudged CRLF and ReadOnly,
	// and `SkipWorktree` cleared on both entries!
	if _, err := porcwt.MovePaths(mixRig.ctx, mixTgt, porcwt.MovePathsOptions{
		Sources:       []string{"mixed"},
		Destination:   "incone-dir",
		Sparse:        coneMatcher,
		IncludeSparse: true,
		Filter:        crlfFilter,
		ReadOnly: worktree.ReadOnlyRuleFunc(func(_ context.Context, p string) (bool, error) {
			return p == "incone-dir/out.txt", nil
		}),
	}); err != nil {
		t.Fatalf("MovePaths(partially-sparse directory -> cone): %v", err)
	}
	if got := mixRig.readFile(t, "incone-dir/out.txt"); got != "out-line\r\n" {
		t.Fatalf("materialized incone-dir/out.txt = %q, want smudged CRLF", got)
	}
	if stEnt, lErr := mixRig.ws.Lstat(mixRig.ctx, "incone-dir/out.txt"); lErr != nil || !stEnt.ReadOnly {
		t.Fatalf("incone-dir/out.txt Lstat = (%+v, %v), want ReadOnly=true", stEnt, lErr)
	}

	// Now move clean smudged `incone-dir` -> `outcone/collapsed` out of cone with Filter:
	// `FilterClean` sees `in-line\r\n` and `out-line\r\n` match clean blobs, removes
	// workspace files, and sets `SkipWorktree = true` on both!
	if _, err := porcwt.MovePaths(mixRig.ctx, mixTgt, porcwt.MovePathsOptions{
		Sources:       []string{"incone-dir"},
		Destination:   "outcone/collapsed",
		Sparse:        coneMatcher,
		IncludeSparse: true,
		Filter:        crlfFilter,
	}); err != nil {
		t.Fatalf("MovePaths(clean directory -> out-of-cone with Filter): %v", err)
	}
	if mixRig.fileExists(t, "incone-dir") || mixRig.fileExists(t, "outcone/collapsed") {
		t.Fatal("clean directory moved out of cone should collapse from workspace")
	}
	finalMixIdx, _ := mixRig.wt.Index(mixRig.ctx)
	for _, p := range []string{"outcone/collapsed/in.txt", "outcone/collapsed/out.txt"} {
		if e, ok := finalMixIdx.Entry(p); !ok || !e.Flags.SkipWorktree {
			t.Fatalf("%s after out-of-cone collapse = (%+v, %v), want SkipWorktree=true", p, e, ok)
		}
	}
}
