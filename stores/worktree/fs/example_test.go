package wtfs_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleOpenTree() {
	ctx := context.Background()
	tree := filetree.NewMem(filetree.MemOptions{})
	ws, err := wtfs.OpenTree(ctx, tree, wtfs.DefaultOptions())
	if err != nil {
		panic(err)
	}
	defer func() { _ = ws.Close() }()

	if err := ws.WriteFile(ctx, "src/main.go", strings.NewReader("package main\n"), worktree.WriteOptions{
		CreateParents: true,
	}); err != nil {
		panic(err)
	}

	data, err := ws.ReadFile(ctx, "src/main.go")
	if err != nil {
		panic(err)
	}
	fmt.Printf("content=%s", data)
	// Output:
	// content=package main
}
