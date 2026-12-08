package grep_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/grep"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
)

func ExampleSearch() {
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello world\nhello skip\nbye\n"))
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, blob); err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("notes.txt", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	rawTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, rawTree); err != nil {
		panic(err)
	}
	tree := object.BindReader(rawTree, objs).(object.Tree)

	opts := grep.DefaultOptions()
	opts.Source = grep.Source{
		Kind:  grep.SourceTree,
		Trees: []grep.TreeOperand{{Tree: tree, Name: "HEAD"}},
	}
	opts.Expr = grep.And{
		Left:  grep.Atom{Pattern: "hello"},
		Right: grep.Not{Child: grep.Atom{Pattern: "skip"}},
	}

	res, err := grep.Search(ctx, opts)
	if err != nil {
		panic(err)
	}
	for _, file := range res.Files {
		for _, ln := range file.Lines {
			fmt.Printf("%s:%s:%d:%s\n", file.Source.OperandName, file.Path, ln.Line, ln.Bytes)
		}
	}
	// Output:
	// HEAD:notes.txt:1:hello world
}
