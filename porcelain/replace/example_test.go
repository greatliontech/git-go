package replace_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/replace"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
)

func ExampleCreate() {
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

	origBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("original\n"))
	if err != nil {
		panic(err)
	}
	replBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("replacement\n"))
	if err != nil {
		panic(err)
	}
	if err := objs.Persist(ctx, origBlob, replBlob); err != nil {
		panic(err)
	}

	target, err := replace.ForRepository(repo)
	if err != nil {
		panic(err)
	}
	created, err := replace.Create(ctx, target, origBlob.ID(), replBlob.ID(), replace.DefaultCreateOptions())
	if err != nil {
		panic(err)
	}

	listed, err := replace.List(ctx, objs, refs, object.SHA1, replace.ListOptions{InspectKinds: true})
	if err != nil {
		panic(err)
	}
	fmt.Println("kind:", created.Kind)
	fmt.Println("count:", len(listed))
	fmt.Println("matches target:", listed[0].TargetID == replBlob.ID())
	// Output:
	// kind: blob
	// count: 1
	// matches target: true
}
