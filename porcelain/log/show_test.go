package log_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/object"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
)

type faultyTag struct {
	object.Tag
	msg object.Content
}

func (tg faultyTag) Message(_ context.Context) (object.Content, error) {
	return tg.msg, nil
}

type faultyTagReader struct {
	object.Reader
	targetID object.ID
	msg      object.Content
}

func (r faultyTagReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Reader.Object(ctx, id)
	if err != nil || id != r.targetID {
		return obj, err
	}
	return faultyTag{Tag: obj.(object.Tag), msg: r.msg}, nil
}

func TestShowCommitAnnotatedTagTreeBlobAndRange(t *testing.T) {
	t.Parallel()
	rig := newLogRig(t)

	blob := rig.putBlob(t, "blob-payload\n")
	t1 := rig.putTree(t, map[string]string{
		"hello.txt": "v1\n",
		"sub/x.txt": "sub\n",
	})
	c1 := rig.putCommit(t, t1, nil, "c1\n", 100)

	t2 := rig.putTree(t, map[string]string{
		"hello.txt": "v2\n",
		"sub/x.txt": "sub\n",
	})
	c2 := rig.putCommit(t, t2, []object.Commit{c1}, "c2\n", 200)
	annTag := rig.putTag(t, "v2.0", c2, "annotated v2.0\n", 250)

	rig.setRef(t, "refs/heads/main", c2.ID())
	rig.setRef(t, "refs/tags/v2.0", annTag.ID())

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

	// Inspect all 4 object kinds in one `Show` call (`REQ-porcelain-show-compose`):
	opts := porclog.DefaultShowOptions()
	opts.Operands = []string{
		"main",
		"v2.0",
		t2.ID().String(),
		blob.ID().String(),
	}
	res, err := porclog.Show(rig.ctx, tgt, opts)
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if len(res.Records) != 4 {
		t.Fatalf("expected 4 ShowRecords, got %d", len(res.Records))
	}

	if res.Records[0].Kind != object.KindCommit || res.Records[0].Commit == nil || len(res.Records[0].Commit.Comparisons) != 1 {
		t.Fatalf("unexpected commit ShowRecord: %+v", res.Records[0])
	}
	if !strings.Contains(string(res.Records[0].Commit.Comparisons[0].PatchBytes), "-v1\n+v2\n") {
		t.Fatalf("unexpected commit patch:\n%s", res.Records[0].Commit.Comparisons[0].PatchBytes)
	}

	tagRec := res.Records[1]
	if tagRec.Kind != object.KindTag || tagRec.Tag == nil || tagRec.Tag.Name != "v2.0" || tagRec.Tag.Target == nil || tagRec.Tag.Target.Kind != object.KindCommit {
		t.Fatalf("unexpected tag ShowRecord: %+v", tagRec)
	}

	treeRec := res.Records[2]
	if treeRec.Kind != object.KindTree || len(treeRec.TreeEntries) != 2 {
		t.Fatalf("unexpected tree ShowRecord: %+v", treeRec)
	}

	blobRec := res.Records[3]
	if blobRec.Kind != object.KindBlob || blobRec.Blob == nil || string(blobRec.Blob.Bytes) != "blob-payload\n" {
		t.Fatalf("unexpected blob ShowRecord: %+v", blobRec)
	}

	// 5. Multi-operand `Show` combining `IDs`, `main@{1}` (via `Target.WithReflogs`), range `c1..c2`, AND trailing `v2.0` without early return!
	multiOpts := porclog.DefaultShowOptions()
	multiOpts.IDs = []object.ID{blob.ID()}
	multiOpts.Operands = []string{
		"main@{1}",
		c1.ID().String() + ".." + c2.ID().String(),
		"v2.0",
	}
	multiRes, err := porclog.Show(rig.ctx, tgt, multiOpts)
	if err != nil {
		t.Fatalf("Show(multi with range): %v", err)
	}
	if len(multiRes.Records) != 4 ||
		multiRes.Records[0].ID != blob.ID() ||
		multiRes.Records[1].ID != c1.ID() ||
		multiRes.Records[2].ID != c2.ID() ||
		multiRes.Records[3].ID != annTag.ID() {
		t.Fatalf("unexpected multi-operand Show records: %+v", multiRes.Records)
	}

	// 6. Mid-stream tag message error surfaces rather than truncating, and invalid options precede canceled ctx!
	closeSentinel := errors.New("tag message close checksum failed")
	faultyTgt, err := porclog.ForStores(faultyTagReader{
		Reader:   rig.objs,
		targetID: annTag.ID(),
		msg:      faultyContent{readErr: io.EOF, closeErr: closeSentinel},
	}, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	tagShow := porclog.DefaultShowOptions()
	tagShow.Operands = []string{"v2.0"}
	if _, err := porclog.Show(rig.ctx, faultyTgt, tagShow); !errors.Is(err, closeSentinel) {
		t.Fatalf("Show(faulty tag close) = %v, want %v", err, closeSentinel)
	}

	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	badOpts := porclog.DefaultShowOptions()
	badOpts.IDs = []object.ID{{}}
	if _, err := porclog.Show(canceledCtx, tgt, badOpts); !errors.Is(err, porclog.ErrInvalidOptions) {
		t.Fatalf("Show(zero ID, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// Malformed Operands fail with revparse.ErrSyntax BEFORE canceled ctx!
	for _, badOp := range []string{"", "a....b", "^^HEAD"} {
		badSyntax := porclog.DefaultShowOptions()
		badSyntax.Operands = []string{badOp}
		if _, err := porclog.Show(canceledCtx, tgt, badSyntax); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("Show(%q, canceledCtx) = %v, want revision.ErrInvalidExpression", badOp, err)
		}
	}

	// Pickaxe `-S` in Show omits non-matching commits (even when IncludePatch=false)!
	pickShow := porclog.DefaultShowOptions()
	pickShow.IncludePatch = false
	pickShow.Operands = []string{"HEAD"}
	pickShow.Pipeline.Search.Kind = content.PickaxeOccurrences
	pickShow.Pipeline.Search.Needle = "DOES_NOT_MATCH"
	pickShowRes, err := porclog.Show(rig.ctx, tgt, pickShow)
	if err != nil || len(pickShowRes.Records) != 0 {
		t.Fatalf("Show(-S unmatched) = (%+v, %v), want 0 records", pickShowRes.Records, err)
	}

	// `FindCopiesHarder: true` with `CopySources == nil` works cleanly in `Show`!
	harderDet := diff.DefaultGitDetectionOptions()
	harderDet.Mode = diff.DetectCopies
	harderDet.FindCopiesHarder = true
	harderShow := porclog.DefaultShowOptions()
	harderShow.Operands = []string{"HEAD"}
	harderShow.Pipeline.Detection.Policy = diff.GitDetectionPolicy(harderDet)
	if harderShowRes, err := porclog.Show(rig.ctx, tgt, harderShow); err != nil || len(harderShowRes.Records) != 1 {
		t.Fatalf("Show(FindCopiesHarder) = (%d records, %v), want 1", len(harderShowRes.Records), err)
	}

	// Default zero-operand `Show` resolves custom `Target.HeadRef()` rather than hardcoded `"HEAD"`!
	cWT := rig.putCommit(t, rig.putTree(t, map[string]string{"wt.txt": "wt\n"}), nil, "wt\n", 300)
	rig.setRef(t, "HEAD_WT", cWT.ID())
	wtShowRes, err := porclog.Show(rig.ctx, tgt.WithHeadRef(reference.MustNewName("HEAD_WT")), porclog.DefaultShowOptions())
	if err != nil || len(wtShowRes.Records) != 1 || wtShowRes.Records[0].ID != cWT.ID() {
		t.Fatalf("Show(default custom HeadRef HEAD_WT) = (%+v, %v), want [cWT]", wtShowRes.Records, err)
	}
}
