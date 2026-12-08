package archive_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/archive"
)

type exampleArchiveReader struct {
	objs map[object.ID]object.Object
}

func (r *exampleArchiveReader) Format() object.Format { return object.SHA1 }

func (r *exampleArchiveReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := r.objs[id]; ok {
		return object.BindReader(obj, r), nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func ExampleGenerate() {
	ctx := context.Background()
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello archive\n"))
	if err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("hello.txt", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	rawTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	reader := &exampleArchiveReader{
		objs: map[object.ID]object.Object{
			blob.ID():    blob,
			rawTree.ID(): rawTree,
		},
	}
	tree := object.BindReader(rawTree, reader).(object.Tree)

	var out bytes.Buffer
	opts := archive.DefaultGenerateOptions()
	opts.Tree = tree
	opts.Objects = reader
	opts.Output = &out
	opts.Prefix = "demo/"
	opts.Timestamp = opt.Of(int64(1700000000))

	res, err := archive.Generate(ctx, opts)
	if err != nil {
		panic(err)
	}
	fmt.Printf("profile=%s format=%s entries=%d\n", res.Profile, res.Format, len(res.CompletedEntries))

	tr := tar.NewReader(&out)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			panic(err)
		}
		body, _ := io.ReadAll(tr)
		fmt.Printf("%s size=%d body=%q\n", hdr.Name, hdr.Size, string(body))
	}
	// Output:
	// profile=confined-export format=tar entries=2
	// demo/ size=0 body=""
	// demo/hello.txt size=14 body="hello archive\n"
}
