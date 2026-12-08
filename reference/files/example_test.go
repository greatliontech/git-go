package files_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

func ExampleFormatPackedRefs() {
	ctx := context.Background()
	commitID, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	mainRef := reference.MustNewName("refs/heads/main")

	looseRaw, _ := files.FormatLoose(object.SHA1, reference.MustSymbolic(mainRef))
	headVal, _ := files.ParseLoose(ctx, object.SHA1, "HEAD", looseRaw, nil)

	packedRaw, _ := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
		{Name: mainRef, ID: commitID},
	}, true, true)
	packed, _ := files.ParsePackedRefs(ctx, object.SHA1, packedRaw, nil)

	fmt.Printf("head=%s sorted=%v records=%d first=%s\n",
		headVal, packed.Traits.Sorted, len(packed.Records), packed.Records[0].Name)
	// Output:
	// head=ref: refs/heads/main sorted=true records=1 first=refs/heads/main
}
