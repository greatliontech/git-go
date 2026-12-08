package fastimport_test

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/fastimport"
)

func ExampleImport() {
	ctx := context.Background()
	stream := strings.Join([]string{
		"blob",
		"mark :1",
		"data 6",
		"hello\n",
		"commit refs/heads/main",
		"mark :2",
		"committer Example <example@example.com> 1700000000 +0000",
		"data 15",
		"initial import\n",
		"M 100644 :1 greeting.txt",
		"",
	}, "\n")

	opts := fastimport.DefaultImportOptions()
	opts.Format = object.SHA1
	opts.Input = strings.NewReader(stream)
	opts.UnpromotedDelivery = true

	res, err := fastimport.Import(ctx, opts)
	if err != nil {
		panic(err)
	}
	defer func() { _ = res.Unpromoted.Close() }()

	commitObj, err := res.Unpromoted.UnionView().Object(ctx, res.Marks[2])
	if err != nil {
		panic(err)
	}
	msgContent, err := commitObj.(object.Commit).Message(ctx)
	if err != nil {
		panic(err)
	}
	rc, err := msgContent.Open(ctx)
	if err != nil {
		panic(err)
	}
	msgBytes, _ := io.ReadAll(rc)
	_ = rc.Close()

	pending := res.Unpromoted.PendingRefs()
	fmt.Printf("staged=%d marks=%d ref=%s summary=%q\n",
		len(res.Unpromoted.StagedObjects()),
		len(res.Marks),
		pending[0].Name,
		strings.TrimSpace(string(msgBytes)),
	)
	// Output:
	// staged=3 marks=2 ref=refs/heads/main summary="initial import"
}
