package dirc_test

import (
	"fmt"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/object"
)

func ExampleEncode() {
	id, err := object.ParseID(object.SHA1, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	if err != nil {
		panic(err)
	}

	idx := index.New(object.SHA1)
	if err := idx.Set(index.Entry{
		Path:  "README.md",
		Mode:  object.ModeRegular,
		ID:    id,
		Stage: index.StageMerged,
	}); err != nil {
		panic(err)
	}

	wire, err := dirc.Encode(idx, dirc.EncodeOptions{Version: 4})
	if err != nil {
		panic(err)
	}
	decoded, err := dirc.Decode(wire, dirc.DecodeOptions{Format: object.SHA1})
	if err != nil {
		panic(err)
	}
	e, ok := decoded.Entry("README.md")
	fmt.Println(ok, e.Path, e.Mode)
	// Output:
	// true README.md 100644
}
