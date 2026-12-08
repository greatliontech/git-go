package archive_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	parchive "github.com/greatliontech/git-go/porcelain/archive"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
)

func ExampleGenerate() {
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	idx := index.New(object.SHA1)
	for _, item := range []struct {
		path    string
		content string
	}{
		{path: ".gitattributes", content: "secret.txt export-ignore\n"},
		{path: "hello.txt", content: "hello archive\n"},
		{path: "secret.txt", content: "omitted\n"},
	} {
		blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(item.content))
		if err != nil {
			panic(err)
		}
		if err := objs.Persist(ctx, blob); err != nil {
			panic(err)
		}
		if err := idx.Set(index.Entry{
			Path:  item.path,
			Mode:  object.ModeRegular,
			ID:    blob.ID(),
			Stage: index.StageMerged,
		}); err != nil {
			panic(err)
		}
	}
	rawTree, err := idx.BuildTree(ctx, objs)
	if err != nil {
		panic(err)
	}
	tree := object.BindReader(rawTree, objs).(object.Tree)

	var out bytes.Buffer
	opts := parchive.DefaultOptions()
	opts.Tree = tree
	opts.Objects = objs
	opts.Output = &out
	opts.Format = "tar"
	opts.Prefix = "app/"
	opts.Timestamp = time.Unix(1_700_000_000, 0).UTC()
	if _, err := parchive.Generate(ctx, opts); err != nil {
		panic(err)
	}

	tr := tar.NewReader(&out)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			panic(err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		fmt.Println(hdr.Name)
	}
	// Output:
	// app/
	// app/.gitattributes
	// app/hello.txt
}
