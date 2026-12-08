package notes_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/notes"
)

func ExampleTree() {
	ctx := context.Background()
	targetID, _ := object.ParseID(object.SHA1, "0123456789abcdef0123456789abcdef01234567")

	msg, _ := notes.PrepareMessage(ctx, object.SHA1, []notes.MessageItem{
		notes.LiteralMessage([]byte("Reviewed-by: Alice <alice@example.com>  ")),
	}, notes.DefaultMessageOptions())

	nt, _ := notes.New(object.SHA1)
	_, _, _ = nt.Add(ctx, targetID, msg, notes.AddOptions{})

	built, _ := nt.Build(ctx)
	reopened, _ := notes.Open(ctx, object.SHA1, built.Root)
	data, ok, _ := reopened.GetBytes(ctx, targetID)
	fmt.Printf("ok=%v empty=%v msg=%q\n", ok, built.Empty, string(data))
	// Output:
	// ok=true empty=false msg="Reviewed-by: Alice <alice@example.com>\n"
}

func ExampleMerge() {
	ctx := context.Background()
	targetID, _ := object.ParseID(object.SHA1, "89abcdef0123456789abcdef0123456789abcdef")

	base, _ := notes.New(object.SHA1)
	ours, _ := notes.New(object.SHA1)
	theirs, _ := notes.New(object.SHA1)

	_, _ = ours.SetBytes(ctx, targetID, []byte("z\na\n"))
	_, _ = theirs.SetBytes(ctx, targetID, []byte("b\na\n"))

	res, _ := notes.Merge(ctx, object.SHA1, base, ours, theirs, notes.MergeOptions{
		Strategy: notes.StrategyCatSortUniq,
	})
	merged, _, _ := res.Tree().GetBytes(ctx, targetID)
	fmt.Printf("conflicts=%v merged=%q\n", res.HasConflicts(), string(merged))
	// Output:
	// conflicts=false merged="a\nb\nz\n"
}
