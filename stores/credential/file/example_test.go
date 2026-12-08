package credfile_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/stores/credential/file"
)

func ExampleOpenTree() {
	ctx := context.Background()
	tree := filetree.NewMem(filetree.MemOptions{})
	store, err := credfile.OpenTree(ctx, tree, ".git-credentials", credfile.DefaultOptions())
	if err != nil {
		panic(err)
	}
	defer func() { _ = store.Close() }()

	dest, err := credential.NewDestination("https", "git.example.com", "org/repo.git")
	if err != nil {
		panic(err)
	}
	cred, err := credential.NewBasic(dest, "alice", "s3cr3t", credential.BasicOptions{})
	if err != nil {
		panic(err)
	}
	if err := store.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  cred,
	}); err != nil {
		panic(err)
	}

	got, found, err := store.Get(ctx, credential.Request{Destination: dest})
	if err != nil {
		panic(err)
	}
	fmt.Printf("found=%v user=%s\n", found, got.Username())
	// Output:
	// found=true user=alice
}
