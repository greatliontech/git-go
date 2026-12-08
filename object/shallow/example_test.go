package shallow_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

type exampleCommitReader struct {
	format  object.Format
	objects map[object.ID]object.Object
}

func (r *exampleCommitReader) Format() object.Format { return r.format }

func (r *exampleCommitReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := r.objects[id]; ok {
		return object.BindReader(obj, r), nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func ExampleWithBoundaries() {
	ctx := context.Background()
	tree, _ := object.NewTree(ctx, object.SHA1, nil)
	ident := object.Identity{Name: "Alice", Email: "alice@example.com", When: object.RecordedTime{Seconds: 1700000000}}

	root, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tree, Author: ident, Committer: ident, Message: object.NewStringContent("root\n"),
	})
	child, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tree, Parents: []object.Commit{root}, Author: ident, Committer: ident, Message: object.NewStringContent("child\n"),
	})

	base := &exampleCommitReader{
		format:  object.SHA1,
		objects: map[object.ID]object.Object{root.ID(): root, child.ID(): child},
	}
	encoded, _ := shallow.FormatFile(object.SHA1, []object.ID{child.ID()})
	boundary, _ := shallow.ParseFile(object.SHA1, encoded, "shallow")

	truncated := shallow.WithBoundaries(base, boundary)
	obj, _ := truncated.Object(ctx, child.ID())
	parents, _ := obj.(object.Commit).Parents(ctx)
	fmt.Printf("boundaryCount=%d truncatedParents=%d\n", len(boundary), len(parents))
	// Output:
	// boundaryCount=1 truncatedParents=0
}
