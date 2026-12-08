package lines_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/diff/lines"
)

func ExampleCompareBytes() {
	opts := lines.DefaultOptions()
	opts.ContextLines = 0
	res, err := lines.CompareBytes(
		context.Background(),
		[]byte("func greet() {\n\tprintln(\"hello\")\n}\n"),
		[]byte("func greet() {\n\tprintln(\"world\")\n}\n"),
		opts,
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("hunks=%d added=%d removed=%d heading=%q\n",
		len(res.Hunks), res.AddedLines, res.RemovedLines, res.Hunks[0].FunctionHeading)
	// Output:
	// hunks=1 added=1 removed=1 heading="func greet() {"
}
