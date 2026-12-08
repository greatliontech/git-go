package merge_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
)

type exampleObjectReader struct {
	format  object.Format
	objects map[object.ID]object.Object
}

func (r *exampleObjectReader) Format() object.Format { return r.format }

func (r *exampleObjectReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := r.objects[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func exampleSingleFileTree(ctx context.Context, r *exampleObjectReader, name, content string) object.Tree {
	blob, err := object.NewBlob(ctx, r.format, object.NewStringContent(content))
	if err != nil {
		panic(err)
	}
	r.objects[blob.ID()] = blob
	entry, err := object.NewEntry(name, object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(ctx, r.format, []object.Entry{entry})
	if err != nil {
		panic(err)
	}
	r.objects[tree.ID()] = tree
	return object.BindReader(tree, r).(object.Tree)
}

func ExampleTrees() {
	ctx := context.Background()
	store := &exampleObjectReader{
		format:  object.SHA1,
		objects: make(map[object.ID]object.Object),
	}

	base := exampleSingleFileTree(ctx, store, "greeting.txt", "hello\nmiddle\nworld\n")
	ours := exampleSingleFileTree(ctx, store, "greeting.txt", "HELLO\nmiddle\nworld\n")
	theirs := exampleSingleFileTree(ctx, store, "greeting.txt", "hello\nmiddle\nWORLD\n")

	res, err := merge.Trees(ctx, store, base, ours, theirs, merge.DefaultTreeOptions())
	if err != nil {
		panic(err)
	}
	entry, err := object.LookupPath(ctx, res.Tree, "greeting.txt")
	if err != nil {
		panic(err)
	}
	blobObj, _ := entry.Object()
	data, err := object.ReadAll(ctx, blobObj)
	if err != nil {
		panic(err)
	}
	fmt.Printf("clean=%v content=%q\n", res.Clean(), string(data))
	// Output:
	// clean=true content="HELLO\nmiddle\nWORLD\n"
}

func ExampleCleanMessageBytes() {
	cleaned, err := merge.CleanMessageBytes(
		[]byte("Add merge engine  \n# editor comment\n\nBody line.\n"),
		merge.CleanupStrip,
		"#",
	)
	if err != nil {
		panic(err)
	}
	fmt.Print(string(cleaned))
	// Output:
	// Add merge engine
	//
	// Body line.
}
