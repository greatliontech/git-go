package midx_test

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
)

func ExampleEncode() {
	idA, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	idB, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	raw, _, err := midx.Encode(object.SHA1, midx.Version1, []string{"pack-a.idx", "pack-b.idx"}, []midx.Entry{
		{ID: idB, PackIndex: 1, Offset: 128},
		{ID: idA, PackIndex: 0, Offset: 12},
	})
	if err != nil {
		panic(err)
	}

	view, err := midx.OpenView(object.SHA1, raw)
	if err != nil {
		panic(err)
	}
	entry, pos, ok := view.Find(idB)
	matches := view.MatchPrefix("1111")
	fmt.Printf("count=%d found=%v pos=%d pack=%s offset=%d prefixMatches=%d\n",
		view.Count(), ok, pos, view.PackNames[entry.PackIndex], entry.Offset, len(matches))
	// Output:
	// count=2 found=true pos=1 pack=pack-b.idx offset=128 prefixMatches=1
}
