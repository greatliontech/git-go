package worktree_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleNewTreeWorkspace() {
	ctx := context.Background()
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		panic(err)
	}
	if err := ws.WriteFile(ctx, "src/hello.txt", strings.NewReader("hello worktree\n"), worktree.WriteOptions{
		CreateParents: true,
	}); err != nil {
		panic(err)
	}
	data, err := ws.ReadFile(ctx, "src/hello.txt")
	if err != nil {
		panic(err)
	}
	tree, err := ws.Tree(ctx, nil)
	if err != nil {
		panic(err)
	}
	fmt.Printf("%svalid-tree=%v\n", data, tree.ID().IsSet())
	// Output:
	// hello worktree
	// valid-tree=true
}
