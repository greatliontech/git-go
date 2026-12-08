package log_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
)

func TestLastModifiedAttributionDepthTreesBoundaryAndValidation(t *testing.T) {
	t.Parallel()
	rig := newLogRig(t)

	t1 := rig.putTree(t, map[string]string{
		"root.txt":  "v1\n",
		"sub/a.txt": "a1\n",
		"sub/b.txt": "b1\n",
	})
	c1 := rig.putCommit(t, t1, nil, "c1\n", 100)

	t2 := rig.putTree(t, map[string]string{
		"root.txt":  "v1\n",
		"sub/a.txt": "a2\n",
		"sub/b.txt": "b1\n",
	})
	c2 := rig.putCommit(t, t2, []object.Commit{c1}, "c2\n", 200)
	rig.setRef(t, "refs/heads/main", c2.ID())

	rl := &memReflogReader{
		entries: map[reference.Name][]reflog.Entry{
			reference.MustNewName("refs/heads/main"): {
				{OldID: c1.ID(), NewID: c2.ID(), Message: "c2"},
				{OldID: object.ID{}, NewID: c1.ID(), Message: "c1"},
			},
		},
	}

	tgt, err := porclog.ForRepository(rig.repo)
	if err != nil {
		t.Fatal(err)
	}
	tgt = tgt.WithReflogs(rl)

	// 1. Default depth 0 (`Recursive: false`, `IncludeTrees: true`) attributes top-level `root.txt` -> `c1` and `sub` -> `c2`!
	topOpts := porclog.DefaultLastModifiedOptions()
	topOpts.IncludeTrees = true
	topRes, err := porclog.LastModified(rig.ctx, tgt, topOpts)
	if err != nil {
		t.Fatalf("LastModified(top): %v", err)
	}
	byPath := make(map[string]object.ID)
	for _, ent := range topRes.Entries {
		byPath[ent.Path] = ent.CommitID
	}
	if byPath["root.txt"] != c1.ID() || byPath["sub"] != c2.ID() {
		t.Fatalf("unexpected top-level attributions: %v", byPath)
	}

	// 2. Recursive leaf attribution (`Recursive: true`) + `WithReflogs` (`main@{1}`) + `CommandPrefix`:
	recOpts := porclog.DefaultLastModifiedOptions()
	recOpts.Recursive = true
	recRes, err := porclog.LastModified(rig.ctx, tgt, recOpts)
	if err != nil {
		t.Fatalf("LastModified(recursive): %v", err)
	}
	byLeaf := make(map[string]object.ID)
	for _, ent := range recRes.Entries {
		byLeaf[ent.Path] = ent.CommitID
	}
	if byLeaf["sub/a.txt"] != c2.ID() || byLeaf["sub/b.txt"] != c1.ID() || byLeaf["root.txt"] != c1.ID() {
		t.Fatalf("unexpected recursive attributions: %v", byLeaf)
	}

	atOpts := porclog.DefaultLastModifiedOptions()
	atOpts.Revision = "main@{1}"
	atOpts.Recursive = true
	atOpts.CommandPrefix = "sub"
	atOpts.Pathspecs = []string{"a.txt"}
	atRes, err := porclog.LastModified(rig.ctx, tgt, atOpts)
	if err != nil || len(atRes.Entries) != 1 || atRes.Entries[0].Path != "sub/a.txt" || atRes.Entries[0].CommitID != c1.ID() {
		t.Fatalf("LastModified(main@{1}, CommandPrefix=sub, a.txt) = (%+v, %v)", atRes.Entries, err)
	}

	// 3. Excluded boundary (`c1..c2`): `sub/b.txt` is attributed to boundary commit `c1` with `Boundary == true`!
	bndOpts := porclog.DefaultLastModifiedOptions()
	bndOpts.Revision = c1.ID().String() + ".." + c2.ID().String()
	bndOpts.Recursive = true
	bndRes, err := porclog.LastModified(rig.ctx, tgt, bndOpts)
	if err != nil {
		t.Fatalf("LastModified(boundary): %v", err)
	}
	foundBoundary := false
	for _, ent := range bndRes.Entries {
		if ent.Path == "sub/b.txt" && ent.CommitID == c1.ID() && ent.Boundary {
			foundBoundary = true
		}
	}
	if !foundBoundary {
		t.Fatalf("expected sub/b.txt attributed to boundary commit c1, got %+v", bndRes.Entries)
	}

	// 4. Validation & error precedence (`REQ-porcelain-precedence`):
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()

	// Valid options + Pathspecs on canceled ctx must return context.Canceled (NOT ErrInvalidOptions!).
	validWithPS := porclog.DefaultLastModifiedOptions()
	validWithPS.Recursive = true
	validWithPS.Pathspecs = []string{"sub/*.txt"}
	if _, err := porclog.LastModified(canceledCtx, tgt, validWithPS); !errors.Is(err, context.Canceled) {
		t.Fatalf("LastModified(validWithPS, canceledCtx) = %v, want context.Canceled", err)
	}

	// Invalid options on canceled ctx must return ErrInvalidOptions BEFORE context.Canceled!
	badMaxCount := porclog.DefaultLastModifiedOptions()
	badMaxCount.MaxCount = -2
	if _, err := porclog.LastModified(canceledCtx, tgt, badMaxCount); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("LastModified(MaxCount=-2, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	bothExcludes := porclog.DefaultLastModifiedOptions()
	bothExcludes.Excludes = []string{"HEAD~1"}
	bothExcludes.ExcludeCommits = []object.Commit{c1}
	if _, err := porclog.LastModified(canceledCtx, tgt, bothExcludes); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("LastModified(Excludes+ExcludeCommits, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// Bounded MaxCount (`0` attributes all active entries at `c2` as boundary commits; `1` blames `sub/a.txt` at `c2` and marks remaining paths at boundary `c1`)!
	zeroMax := porclog.DefaultLastModifiedOptions()
	zeroMax.Recursive = true
	zeroMax.MaxCount = 0
	zeroRes, err := porclog.LastModified(rig.ctx, tgt, zeroMax)
	if err != nil || len(zeroRes.Entries) != 3 {
		t.Fatalf("LastModified(MaxCount=0) = (%+v, %v), want 3 boundary entries", zeroRes.Entries, err)
	}
	for _, ent := range zeroRes.Entries {
		if !ent.Boundary || ent.CommitID != c2.ID() {
			t.Fatalf("LastModified(MaxCount=0) entry = %+v, want Boundary=true at c2", ent)
		}
	}

	oneMax := porclog.DefaultLastModifiedOptions()
	oneMax.Recursive = true
	oneMax.MaxCount = 1
	oneRes, err := porclog.LastModified(rig.ctx, tgt, oneMax)
	if err != nil || len(oneRes.Entries) != 3 {
		t.Fatalf("LastModified(MaxCount=1) = (%+v, %v), want 3 entries", oneRes.Entries, err)
	}
	for _, ent := range oneRes.Entries {
		switch ent.Path {
		case "sub/a.txt":
			if ent.Boundary || ent.CommitID != c2.ID() {
				t.Fatalf("sub/a.txt under MaxCount=1 = %+v, want Boundary=false at c2", ent)
			}
		default:
			if !ent.Boundary || ent.CommitID != c1.ID() {
				t.Fatalf("%s under MaxCount=1 = %+v, want Boundary=true at c1", ent.Path, ent)
			}
		}
	}

	// Custom `Target.HeadRef()` is used when `Revision == ""` and `StartCommit == nil` (including unborn Subject)!
	rig.setRef(t, "HEAD_WT", c1.ID())
	wtLMRes, err := porclog.LastModified(rig.ctx, tgt.WithHeadRef(reference.MustNewName("HEAD_WT")), porclog.DefaultLastModifiedOptions())
	if err != nil || len(wtLMRes.Entries) == 0 || wtLMRes.Entries[0].CommitID != c1.ID() {
		t.Fatalf("LastModified(WithHeadRef(HEAD_WT)) = (%+v, %v), want entries attributed to c1", wtLMRes.Entries, err)
	}

	rig.setSymbolicRef(t, "HEAD_WT_UNBORN", "refs/heads/unborn-lm")
	_, err = porclog.LastModified(rig.ctx, tgt.WithHeadRef(reference.MustNewName("HEAD_WT_UNBORN")), porclog.DefaultLastModifiedOptions())
	var preErr *porclog.PreconditionFailedError
	if !errors.As(err, &preErr) || preErr.Subject != "HEAD_WT_UNBORN" {
		t.Fatalf("LastModified(unborn HEAD_WT_UNBORN) = %v (preErr=%+v), want PreconditionFailedError Subject=HEAD_WT_UNBORN", err, preErr)
	}

	symOpts := porclog.DefaultLastModifiedOptions()
	symOpts.Revision = c1.ID().String() + "..." + c2.ID().String()
	if _, err := porclog.LastModified(rig.ctx, tgt, symOpts); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("LastModified(symmetric) = %v, want ErrInvalidOptions", err)
	}

	blob := rig.putBlob(t, "not-a-commit\n")
	blobOpts := porclog.DefaultLastModifiedOptions()
	blobOpts.Revision = blob.ID().String()
	if _, err := porclog.LastModified(rig.ctx, tgt, blobOpts); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("LastModified(blob) = %v, want ErrInvalidOptions", err)
	}

	// Malformed Revision / Excludes syntax and invalid range Excludes fail BEFORE canceled ctx!
	badRevSyntax := porclog.DefaultLastModifiedOptions()
	badRevSyntax.Revision = "a....b"
	if _, err := porclog.LastModified(canceledCtx, tgt, badRevSyntax); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("LastModified(Revision=a....b, canceledCtx) = %v, want revision.ErrInvalidExpression", err)
	}
	badExSyntax := porclog.DefaultLastModifiedOptions()
	badExSyntax.Excludes = []string{"^^HEAD"}
	if _, err := porclog.LastModified(canceledCtx, tgt, badExSyntax); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("LastModified(Excludes=^^HEAD, canceledCtx) = %v, want revision.ErrInvalidExpression", err)
	}
	badExRange := porclog.DefaultLastModifiedOptions()
	badExRange.Excludes = []string{"HEAD~1..HEAD"}
	if _, err := porclog.LastModified(canceledCtx, tgt, badExRange); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("LastModified(Excludes=HEAD~1..HEAD, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// `@^{commit}` and 1-parent `HEAD^@` succeed, while malformed `^{commit}`, `^`, `^^HEAD`, and empty exclude return ErrInvalidExpression!
	peelOpts := porclog.DefaultLastModifiedOptions()
	peelOpts.Revision = "@^{commit}"
	if peelRes, err := porclog.LastModified(rig.ctx, tgt, peelOpts); err != nil || len(peelRes.Entries) == 0 {
		t.Fatalf("LastModified(@^{commit}) = (%+v, %v)", peelRes, err)
	}
	allParents1 := porclog.DefaultLastModifiedOptions()
	allParents1.Revision = "HEAD^@"
	if apRes, err := porclog.LastModified(rig.ctx, tgt, allParents1); err != nil || len(apRes.Entries) == 0 {
		t.Fatalf("LastModified(HEAD^@ on 1-parent HEAD) = (%+v, %v)", apRes, err)
	}
	for _, badSyntax := range []string{"^{commit}", "^", "^^HEAD"} {
		bs := porclog.DefaultLastModifiedOptions()
		bs.Revision = badSyntax
		if _, err := porclog.LastModified(canceledCtx, tgt, bs); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("LastModified(Revision=%q, canceledCtx) = %v, want ErrInvalidExpression", badSyntax, err)
		}
	}
	for _, badEx := range []string{"", "^"} {
		bs := porclog.DefaultLastModifiedOptions()
		bs.Excludes = []string{badEx}
		if _, err := porclog.LastModified(canceledCtx, tgt, bs); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("LastModified(Excludes=%q, canceledCtx) = %v, want ErrInvalidExpression", badEx, err)
		}
	}
}
