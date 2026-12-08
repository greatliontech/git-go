package content_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/object"
)

func ExampleBytes() {
	res, err := content.Bytes(
		context.Background(),
		[]byte("alpha\nbeta\n"),
		[]byte("alpha\ngamma\n"),
		content.DefaultOptions(),
	)
	fmt.Printf("err=%v binary=%v +%d/-%d\n", err, res.Binary, res.LineDiff.AddedLines, res.LineDiff.RemovedLines)
	// Output:
	// err=<nil> binary=false +1/-1
}

func ExampleFilterByStatus() {
	ctx := context.Background()
	bOld, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	bNew, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello world\n"))
	idOld := bOld.ID()
	idNew := bNew.ID()

	diffs := []diff.TreeDifference{
		{
			Path:   "added.txt",
			New:    diff.Side{Present: true, Path: "added.txt", Mode: object.ModeRegular, ID: idNew},
			Status: diff.StatusAdded,
		},
		{
			Path:   "renamed.txt",
			Old:    diff.Side{Present: true, Path: "old.txt", Mode: object.ModeRegular, ID: idOld},
			New:    diff.Side{Present: true, Path: "renamed.txt", Mode: object.ModeRegular, ID: idNew},
			Status: diff.StatusRenamed,
			Score:  diff.GitScore(54000),
		},
	}
	filtered := content.FilterByStatus(diffs, content.StatusFilter{
		Included: map[diff.Status]bool{diff.StatusRenamed: true},
	})
	for _, d := range filtered {
		pct, _ := diff.GitSimilarityPercent(d.Score, nil)
		fmt.Printf("%s%03d %s -> %s\n", d.Status, pct, d.Old.Path, d.New.Path)
	}
	// Output:
	// R090 old.txt -> renamed.txt
}
