package objlooseidx_test

import (
	"bytes"
	"context"
	"fmt"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/stores/object/looseidx"
)

func ExampleOpenTreeFile() {
	ctx := context.Background()
	tree := filetree.NewMem(filetree.MemOptions{})
	tbl, err := objlooseidx.OpenTreeFile(ctx, tree, "loose-object-idx", object.SHA1, object.SHA256, objlooseidx.DefaultOptions())
	if err != nil {
		panic(err)
	}

	sha1ID, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x11}, object.SHA1.RawSize()))
	if err != nil {
		panic(err)
	}
	sha256ID, err := object.IDFromRawBytes(object.SHA256, bytes.Repeat([]byte{0x22}, object.SHA256.RawSize()))
	if err != nil {
		panic(err)
	}

	if err := tbl.PutPairs(ctx, translate.Pair{StorageID: sha1ID, CompatID: sha256ID}); err != nil {
		panic(err)
	}

	pairs, err := objlooseidx.ReadTreeFile(ctx, tree, "loose-object-idx", object.SHA1, object.SHA256)
	if err != nil {
		panic(err)
	}
	fmt.Printf("pairs=%d match=%v\n", len(pairs), len(pairs) == 1 && pairs[0].CompatID == sha256ID)
	// Output:
	// pairs=1 match=true
}
