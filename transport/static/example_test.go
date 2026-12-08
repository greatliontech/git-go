package static_test

import (
	"bytes"
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/static"
)

func ExampleOpen() {
	ctx := context.Background()
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		panic(err)
	}

	infoRefs := []byte(blob.ID().String() + "\trefs/heads/main\n")
	tree := static.PathReaderFunc(func(_ context.Context, path string) ([]byte, error) {
		switch path {
		case "info/refs":
			return bytes.Clone(infoRefs), nil
		case "HEAD":
			return []byte("ref: refs/heads/main\n"), nil
		default:
			return nil, &static.NoEntryError{Path: path}
		}
	})

	view, err := static.Open(ctx, tree, static.DefaultOpenOptions())
	if err != nil {
		panic(err)
	}
	headVal, resolved, hasHead, unborn := view.Head()
	fmt.Printf("recognized=%v format=%s refs=%d hasHead=%v unborn=%v target=%s match=%v\n",
		view.Recognized(),
		view.Format(),
		len(view.AdvertisedRefs()),
		hasHead,
		unborn,
		headVal.Target(),
		resolved == blob.ID(),
	)
	// Output:
	// recognized=true format=sha1 refs=1 hasHead=true unborn=false target=refs/heads/main match=true
}
