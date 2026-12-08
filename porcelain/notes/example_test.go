package notes_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/notes"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
)

func ExampleAdd() {
	ctx := context.Background()

	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("hello.txt", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	when := object.RecordedTime{Seconds: 1_700_000_000}
	ident := object.Identity{Name: "Alice", Email: "alice@example.com", When: when}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, blob, tree, commit); err != nil {
		panic(err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commit.ID())},
			{Name: reference.MustNewName("HEAD"), New: reference.SetSymbolic(mainRef), NoDeref: true},
		},
	}); err != nil {
		panic(err)
	}

	target, err := notes.ForRepository(repo)
	if err != nil {
		panic(err)
	}
	actor := &merge.Actor{Name: "Alice", Email: "alice@example.com", When: &when}
	addReq := notes.DefaultAddRequest(notes.LiteralBytes([]byte("Reviewed-by: Alice\n")))
	addReq.Identity = notes.CommitIdentityOptions{Author: actor, Committer: actor}
	editRes, err := notes.Add(ctx, target, addReq)
	if err != nil {
		panic(err)
	}

	showRes, err := notes.Show(ctx, target, notes.ShowRequest{})
	if err != nil {
		panic(err)
	}
	fmt.Println("outcome:", editRes.Outcome)
	fmt.Println("found:", showRes.Found)
	fmt.Println("note:", strings.TrimSpace(string(showRes.Content)))
	// Output:
	// outcome: complete
	// found: true
	// note: Reviewed-by: Alice
}
