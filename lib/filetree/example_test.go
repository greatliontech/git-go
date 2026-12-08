package filetree_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/lib/filetree"
)

func ExampleNewMem() {
	ctx := context.Background()
	tree := filetree.NewMem(filetree.DefaultMemOptions())
	defer tree.Close()

	err := tree.AddFile(ctx, "refs/heads/main", []byte("initial\n"), filetree.WriteOptions{CreateParents: true})
	if err != nil {
		panic(err)
	}
	lk, err := tree.LockFile(ctx, "refs/heads/main", filetree.DefaultLockOptions())
	if err != nil {
		panic(err)
	}
	_, _ = lk.Write([]byte("updated\n"))
	if err := lk.Commit(); err != nil {
		panic(err)
	}
	data, _ := tree.ReadFile(ctx, "refs/heads/main")
	_, escapeErr := tree.ReadFile(ctx, "../outside")
	fmt.Printf("escape=%v\n%s", errors.Is(escapeErr, filetree.ErrOutsideRoot), data)
	// Output:
	// escape=true
	// updated
}
