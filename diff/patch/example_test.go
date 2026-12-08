package patch_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/object"
)

func ExampleApplyWireBytes() {
	wire := []byte(
		"diff --git a/greet.txt b/greet.txt\n" +
			"--- a/greet.txt\n" +
			"+++ b/greet.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			" hello\n" +
			"-world\n" +
			"+git-go\n",
	)
	out, err := patch.ApplyWireBytes(
		context.Background(),
		patch.FileState{
			Path:    "greet.txt",
			Present: true,
			Mode:    object.ModeRegular,
			Content: []byte("hello\nworld\n"),
		},
		wire,
		patch.DefaultApplyOptions(),
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s", out.ResultContent)
	// Output:
	// hello
	// git-go
}
