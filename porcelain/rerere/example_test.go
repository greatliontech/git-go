package rerere_test

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
)

func ExampleResolve() {
	ctx := context.Background()

	memTree := filetree.NewMem(filetree.MemOptions{})
	store, err := rerere.NewTreeStore(memTree, rerere.DefaultTreeStoreOptions(object.SHA1))
	if err != nil {
		panic(err)
	}

	conflicted := []byte("header\ncontext\n<<<<<<< ours\nalpha\n=======\nbeta\n>>>>>>> theirs\nfooter\n")
	norm, err := rerere.Normalize(ctx, conflicted, rerere.DefaultNormalizeOptions(object.SHA1))
	if err != nil {
		panic(err)
	}

	recordedAt := time.Unix(1_700_000_000, 0).UTC()
	variant, _, err := store.ClaimPreimage(ctx, norm.Identity, 0, false, norm.Normalized, recordedAt, time.Second)
	if err != nil {
		panic(err)
	}

	resolved := []byte("header\ncontext\nalpha + beta\nfooter\n")
	if _, err := store.PublishPostimage(ctx, norm.Identity, variant, resolved, recordedAt, time.Second); err != nil {
		panic(err)
	}

	reencountered := []byte("updated header\ncontext\n<<<<<<< topic\nbeta\n=======\nalpha\n>>>>>>> main\nfooter\n")
	replayed, err := rerere.Resolve(ctx, store, reencountered, rerere.DefaultResolveOptions())
	if err != nil {
		panic(err)
	}
	fmt.Println("settled:", replayed.Settled)
	fmt.Println(strings.TrimSpace(string(replayed.MergedBytes)))
	// Output:
	// settled: true
	// updated header
	// context
	// alpha + beta
	// footer
}
