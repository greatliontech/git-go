package describe_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDescribeBlobAndFromHEAD(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-unsupported",
		"REQ-describe-blob",
		"REQ-describe-blob-head",
		"REQ-describe-precedence",
		"REQ-describe-read-only",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	c1 := makeCommit(t, store, 1000, "c1", map[string]string{
		"dir/orig.txt": "hello-blob\n",
	})
	// Rename dir/orig.txt -> dir/renamed.txt in c2 (same blob content/ID!).
	c2 := makeCommit(t, store, 2000, "c2", map[string]string{
		"dir/renamed.txt": "hello-blob\n",
	}, c1)
	// Unreachable branch commit introducing another blob.
	otherCommit := makeCommit(t, store, 1500, "other", map[string]string{
		"other.txt": "other-content\n",
	})

	targetBlob := makeBlob(t, store, "hello-blob\n")
	unreachableBlob := makeBlob(t, store, "other-content\n")

	tSec := int64(1100)
	tg := makeAnnotatedTag(t, store, "v1.0", c1, &tSec, "v1.0")
	refView := newMemRefView(object.SHA1)
	refView.setDirect("refs/tags/v1.0", tg.ID())
	refView.setDirect("refs/heads/main", c2.ID())
	refView.setDirect("refs/heads/other", otherCommit.ID())

	// 1. Precedence & unsupported worktree options on DescribeBlob and DescribeBlobFromHEAD.
	mustPanicNilContext(t, "DescribeBlob(nil ctx)", func() {
		_, _ = describe.Blob(nil, store, refView, c2, targetBlob, describe.DefaultOptions())
	})
	mustPanicNilContext(t, "DescribeBlobFromHEAD(nil ctx)", func() {
		_, _ = describe.BlobFromHEAD(nil, store, refView, targetBlob, describe.DefaultOptions())
	})

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	for _, mod := range []func(*describe.Options){
		func(o *describe.Options) {
			o.StatusProbe = describe.StatusProbeFunc(func(context.Context) (bool, error) { return false, nil })
		},
		func(o *describe.Options) {
			o.StatusProbe = describe.StatusProbeFunc(nil)
		},
		func(o *describe.Options) {
			o.CheckBroken = true
		},
		func(o *describe.Options) {
			o.CheckBroken = true
			o.StatusProbe = describe.StatusProbeFunc(func(context.Context) (bool, error) { return false, nil })
		},
	} {
		bad := describe.DefaultOptions()
		mod(&bad)
		if _, err := describe.Blob(canceledCtx, store, refView, c2, targetBlob, bad); !errors.Is(err, describe.ErrInvalidOptions) {
			t.Fatalf("DescribeBlob(worktree opt, canceled) = %v, want ErrInvalidOptions", err)
		}
		if _, err := describe.BlobFromHEAD(canceledCtx, store, refView, targetBlob, bad); !errors.Is(err, describe.ErrInvalidOptions) {
			t.Fatalf("DescribeBlobFromHEAD(worktree opt, canceled) = %v, want ErrInvalidOptions", err)
		}
	}

	if _, err := describe.Blob(canceledCtx, store, refView, nil, targetBlob, describe.DefaultOptions()); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("DescribeBlob(nil start, canceled) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.Blob(canceledCtx, store, refView, c2, nil, describe.DefaultOptions()); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("DescribeBlob(nil blob, canceled) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.BlobFromHEAD(canceledCtx, store, nil, targetBlob, describe.DefaultOptions()); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("DescribeBlobFromHEAD(nil refs, canceled) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.Blob(canceledCtx, store, refView, c2, targetBlob, describe.DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("DescribeBlob(valid, canceled) = %v, want context.Canceled", err)
	}

	// 2. Unborn / absent HEAD fails with ReasonUnbornHEAD without searching other refs!
	var cdErr *describe.CannotDescribeError
	_, err := describe.BlobFromHEAD(ctx, store, refView, targetBlob, describe.DefaultOptions())
	if !errors.As(err, &cdErr) || cdErr.Reason != describe.ReasonUnbornHEAD || cdErr.Subject != targetBlob.ID() {
		t.Fatalf("absent HEAD = (%+v, %v), want ReasonUnbornHEAD", cdErr, err)
	}

	refView.setSymbolic("HEAD", "refs/heads/unborn")
	_, err = describe.BlobFromHEAD(ctx, store, refView, targetBlob, describe.DefaultOptions())
	if !errors.As(err, &cdErr) || cdErr.Reason != describe.ReasonUnbornHEAD {
		t.Fatalf("unborn HEAD = (%+v, %v), want ReasonUnbornHEAD", cdErr, err)
	}

	// 3. Point HEAD -> refs/heads/main (c2). Reversed default walk visits c1 FIRST,
	// so it chooses introducing commit c1 ("v1.0") and original path "dir/orig.txt"
	// rather than c2's renamed path "dir/renamed.txt"!
	refView.setSymbolic("HEAD", "refs/heads/main")
	gotBlob, err := describe.BlobFromHEAD(ctx, store, refView, targetBlob, describe.DefaultOptions())
	if err != nil {
		t.Fatalf("DescribeBlobFromHEAD: %v", err)
	}
	if gotBlob.Identifier != "v1.0:dir/orig.txt" ||
		gotBlob.Path != "dir/orig.txt" ||
		gotBlob.BlobID != targetBlob.ID() ||
		gotBlob.IntroducingCommit.CommitID != c1.ID() {
		t.Fatalf("DescribeBlobFromHEAD = %+v, want v1.0:dir/orig.txt", gotBlob)
	}

	// 4. Unreachable blob (present on refs/heads/other, NOT reachable from HEAD)
	// fails with ReasonBlobNotReachable!
	_, err = describe.BlobFromHEAD(ctx, store, refView, unreachableBlob, describe.DefaultOptions())
	if !errors.As(err, &cdErr) || cdErr.Reason != describe.ReasonBlobNotReachable || cdErr.Subject != unreachableBlob.ID() {
		t.Fatalf("unreachable blob = (%+v, %v), want ReasonBlobNotReachable", cdErr, err)
	}

	// 5. Canonical tree entry tie-breaking within a single commit ("a/x.txt" vs "a_file.txt"):
	// Directory "a" sorts as "a/" (0x2f) BEFORE regular file "a_file.txt" ('_' = 0x5f),
	// and gitlink entries with the same target ID are ignored!
	dupBlob := makeBlob(t, store, "dup-payload\n")
	subTree := buildTreeFromFiles(t, store, map[string]string{"x.txt": "dup-payload\n"})
	eGitlink, err := object.NewGitlink(object.SHA1, "00-gitlink", dupBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	eDir, err := object.NewEntry("a", object.ModeDir, subTree)
	if err != nil {
		t.Fatal(err)
	}
	eFile, err := object.NewEntry("a_file.txt", object.ModeRegular, dupBlob)
	if err != nil {
		t.Fatal(err)
	}
	customTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{eGitlink, eDir, eFile})
	if err != nil {
		t.Fatal(err)
	}
	store.put(customTree)
	ident3 := testIdent("Committer", 3000)
	c3, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      customTree,
		Parents:   []object.Commit{c2},
		Author:    ident3,
		Committer: ident3,
		Message:   object.NewStringContent("c3\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(c3)

	noAbbrev := describe.DefaultOptions()
	noAbbrev.SuppressSuffix = true
	gotDup, err := describe.Blob(ctx, store, refView, c3, dupBlob, noAbbrev)
	if err != nil {
		t.Fatalf("DescribeBlob(dup): %v", err)
	}
	if gotDup.Path != "a/x.txt" || gotDup.Identifier != "v1.0:a/x.txt" {
		t.Fatalf("same-commit tree-order tie-break = %+v, want v1.0:a/x.txt", gotDup)
	}

	// 6. Shallow wrapper propagates Shallow = true onto BlobResult.
	shallowStore := shallow.WithBoundaries(store, []object.ID{c2.ID()})
	fbOpts := describe.DefaultOptions()
	fbOpts.Fallback = true
	gotShallow, err := describe.Blob(ctx, shallowStore, describe.SliceScanner(nil), c2, targetBlob, fbOpts)
	if err != nil || !gotShallow.Shallow || gotShallow.Path != "dir/renamed.txt" {
		t.Fatalf("shallow DescribeBlob = (%+v, %v), want Shallow=true path=dir/renamed.txt", gotShallow, err)
	}

	// 7. Detached HEAD pointing to an annotated tag peels to commit in DescribeBlobFromHEAD
	// (including via SliceScanner returning ReferenceView directly), and PromisedCuts from
	// history cuts are merged onto BlobResult!
	sliceRefs := describe.SliceScanner([]reference.Ref{
		{
			Name:      "HEAD",
			ValidName: reference.MustNewName("HEAD"),
			Value:     reference.MustSymbolic(reference.MustNewName("refs/heads/main")),
		},
		makeDirectRef("refs/heads/main", c2.ID()),
		makeDirectRef("refs/tags/v1.0", tg.ID()),
	})
	gotSliceHEAD, err := describe.BlobFromHEAD(ctx, store, sliceRefs, targetBlob, describe.DefaultOptions())
	if err != nil || gotSliceHEAD.Identifier != "v1.0:dir/orig.txt" {
		t.Fatalf("DescribeBlobFromHEAD(SliceScanner) = (%+v, %v), want v1.0:dir/orig.txt", gotSliceHEAD, err)
	}

	refView.setDirect("HEAD", tg.ID())
	gotDetachedTag, err := describe.BlobFromHEAD(ctx, store, refView, targetBlob, describe.DefaultOptions())
	if err != nil || gotDetachedTag.Identifier != "v1.0:dir/orig.txt" {
		t.Fatalf("DescribeBlobFromHEAD(HEAD->tag) = (%+v, %v), want v1.0:dir/orig.txt", gotDetachedTag, err)
	}

	// Corrupt HEAD (or symbolic HEAD targeting a broken ref) propagates reference.ErrCorrupt
	// rather than misclassifying as ReasonUnbornHEAD.
	corruptHeadRefs := describe.SliceScanner([]reference.Ref{
		{Name: "HEAD", Broken: true, BrokenDetail: "corrupt loose HEAD"},
	})
	if _, err := describe.BlobFromHEAD(ctx, store, corruptHeadRefs, targetBlob, describe.DefaultOptions()); !errors.Is(err, reference.ErrCorrupt) || errors.Is(err, describe.ErrCannotDescribe) {
		t.Fatalf("DescribeBlobFromHEAD(corrupt HEAD) = %v, want reference.ErrCorrupt", err)
	}
	corruptSymRefs := describe.SliceScanner([]reference.Ref{
		makeSymbolicRef("HEAD", "refs/heads/main"),
		{Name: "refs/heads/main", Broken: true, BrokenDetail: "corrupt loose branch"},
	})
	if _, err := describe.BlobFromHEAD(ctx, store, corruptSymRefs, targetBlob, describe.DefaultOptions()); !errors.Is(err, reference.ErrCorrupt) || errors.Is(err, describe.ErrCannotDescribe) {
		t.Fatalf("DescribeBlobFromHEAD(HEAD->corrupt branch) = %v, want reference.ErrCorrupt", err)
	}

	promStore := newMemObjectStore(object.SHA1)
	promBlob := makeBlob(t, promStore, "prom-blob\n")
	promTree := buildTreeFromFiles(t, promStore, map[string]string{"pb.txt": "prom-blob\n"})
	cutID := mustHexID(t, object.SHA1, 0x61)
	tipID := mustHexID(t, object.SHA1, 0x62)
	rawPromTip := fmt.Sprintf("tree %s\nparent %s\nauthor A <a@b> 200 +0000\ncommitter A <a@b> 200 +0000\n\nprom-tip\n", promTree.ID(), cutID)
	lazyPromTip, _ := object.NewLazyObject(tipID, object.KindCommit, object.NewStringContent(rawPromTip), promStore)
	otherC := makeCommit(t, promStore, 50, "other", nil)
	otherTg := makeAnnotatedTag(t, promStore, "v-unrel", otherC, &tSec, "u")
	promStore.put(lazyPromTip)
	promStore.markPromised(cutID, "origin")
	promRefs := describe.SliceScanner([]reference.Ref{makeDirectRef("refs/tags/v-unrel", otherTg.ID())})
	gotPromBlob, err := describe.Blob(ctx, promStore, promRefs, lazyPromTip.(object.Commit), promBlob, fbOpts)
	if err != nil || len(gotPromBlob.PromisedCuts) != 1 || gotPromBlob.PromisedCuts[0].ID != cutID {
		t.Fatalf("promised DescribeBlob = (%+v, %v), want PromisedCuts=[%s]", gotPromBlob, err, cutID)
	}
}

func TestDescribeBlobIntroducingCommitRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-describe-blob")

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		store := newMemObjectStore(object.SHA1)

		numCommits := rapid.IntRange(2, 8).Draw(rt, "numCommits")
		introIdx := rapid.IntRange(0, numCommits-1).Draw(rt, "introIdx")
		introPath := rapid.SampledFrom([]string{"alpha.txt", "dir/beta.txt", "nested/sub/gamma.txt"}).Draw(rt, "introPath")
		uniquePayload := fmt.Sprintf("target-blob-%d-%s\n", introIdx, introPath)

		var prev object.Commit
		commits := make([]object.Commit, numCommits)
		for i := range numCommits {
			files := map[string]string{
				"noise.txt": fmt.Sprintf("step-%d\n", i),
			}
			if i == introIdx {
				files[introPath] = uniquePayload
			} else if i > introIdx {
				// Rename or duplicate in later commits; first encounter in reversed walk MUST still win!
				files[fmt.Sprintf("later_%d/copy.txt", i)] = uniquePayload
			}
			var parents []object.Commit
			if prev != nil {
				parents = []object.Commit{prev}
			}
			c := makeCommit(t, store, int64(1000+i*100), fmt.Sprintf("c%d", i), files, parents...)
			commits[i] = c
			prev = c
		}

		tSec := int64(900)
		tg := makeAnnotatedTag(t, store, "v0", commits[0], &tSec, "v0")
		refs := describe.SliceScanner([]reference.Ref{makeDirectRef("refs/tags/v0", tg.ID())})
		targetBlob := makeBlob(t, store, uniquePayload)

		res, err := describe.Blob(ctx, store, refs, commits[numCommits-1], targetBlob, describe.DefaultOptions())
		if err != nil {
			rt.Fatalf("DescribeBlob: %v", err)
		}
		if res.IntroducingCommit.CommitID != commits[introIdx].ID() || res.Path != introPath {
			rt.Fatalf("got commit=%s path=%q, want commit=%s path=%q",
				res.IntroducingCommit.CommitID, res.Path, commits[introIdx].ID(), introPath)
		}
		if res.Identifier != res.IntroducingCommit.Identifier+":"+introPath {
			rt.Fatalf("Identifier = %q, want %q", res.Identifier, res.IntroducingCommit.Identifier+":"+introPath)
		}
	})
}
