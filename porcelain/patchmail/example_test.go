package patchmail_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/patchmail"
	"github.com/greatliontech/git-go/stores/object/mem"
)

func ExampleFormatPatch() {
	ctx := context.Background()

	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello world\n"))
	if err != nil {
		panic(err)
	}
	ent, err := object.NewEntry("greeting.txt", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("Add greeting\n\nIntroduce initial greeting file.\n"),
	})
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, blob, tree, commit); err != nil {
		panic(err)
	}
	boundCommit := object.BindReader(commit, objs).(object.Commit)

	res, err := patchmail.FormatPatch(ctx, objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{boundCommit},
		Options: patchmail.DefaultFormatPatchOptions(),
	})
	if err != nil {
		panic(err)
	}

	parsed, err := patchmail.ParseMailInfo(ctx, 1, res.Mails[0].Bytes, patchmail.DefaultMailInfoOptions())
	if err != nil {
		panic(err)
	}
	fmt.Println("filename:", res.Mails[0].Filename)
	fmt.Println("subject:", parsed.Subject)
	fmt.Printf("author: %s <%s>\n", parsed.AuthorName, parsed.AuthorEmail)
	// Output:
	// filename: 0001-Add-greeting.patch
	// subject: Add greeting
	// author: Alice <alice@example.com>
}
