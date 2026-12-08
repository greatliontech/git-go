package fsck_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

func ExampleCheck() {
	ctx := context.Background()
	objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	refs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	entry, _ := object.NewEntry("README", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	ident := object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	if err := objs.Persist(ctx, blob, tree, commit); err != nil {
		panic(err)
	}

	mainName := reference.MustNewName("refs/heads/main")
	headName := reference.MustNewName("HEAD")
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainName, New: reference.SetValue(reference.MustDirect(commit.ID()))},
			{Name: headName, New: reference.SetValue(reference.MustSymbolic(mainName))},
		},
	}); err != nil {
		panic(err)
	}

	rep, err := fsck.Check(ctx, fsck.Parts{
		Format:       object.SHA1,
		LocalObjects: objs,
		References:   refs,
	}, fsck.DefaultOptions())
	if err != nil {
		panic(err)
	}
	fmt.Println(rep.Clean(), rep.HasErrors(), len(rep.CheckedObjects))
	// Output:
	// true false 3
}
