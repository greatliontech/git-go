package lockfile_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/lib/lockfile"
)

func ExampleAcquire() {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "lockfile-example-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)

	target := filepath.Join(dir, "HEAD")
	lk, err := lockfile.Acquire(ctx, target, lockfile.AcquireOptions{NoSyncDir: true})
	if err != nil {
		panic(err)
	}
	defer lk.Close()

	_, contendedErr := lockfile.Acquire(ctx, target, lockfile.AcquireOptions{})
	if _, err := lk.Write([]byte("ref: refs/heads/main\n")); err != nil {
		panic(err)
	}
	if err := lk.Commit(ctx); err != nil {
		panic(err)
	}
	raw, _ := os.ReadFile(target)
	fmt.Printf("contended=%v\n%s", errors.Is(contendedErr, lockfile.ErrLockHeld), raw)
	// Output:
	// contended=true
	// ref: refs/heads/main
}
