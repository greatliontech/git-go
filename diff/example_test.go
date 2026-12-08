package diff_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
)

func ExampleComputeStructuralStatus() {
	blob, err := object.NewBlob(context.Background(), object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		panic(err)
	}
	oldID := blob.ID()
	d := diff.TreeDifference{
		Path: "bin/deploy",
		Old:  diff.Side{Present: true, Path: "bin/deploy", Mode: object.ModeRegular, ID: oldID},
		New:  diff.Side{Present: true, Path: "bin/deploy", Mode: object.ModeExecutable, ID: oldID},
	}
	pct, _ := diff.GitSimilarityPercent(diff.GitScore(54000), nil)
	fmt.Printf("status=%s path=%s similarity=%d%%\n",
		diff.ComputeStructuralStatus(d),
		diff.StripRelativePrefix("sub/bin/deploy", "sub/"),
		pct,
	)
	// Output:
	// status=M path=bin/deploy similarity=90%
}
