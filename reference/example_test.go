package reference_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

type exampleReader map[string]reference.Value

func (r exampleReader) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	v, ok := r[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func ExampleResolve() {
	ctx := context.Background()
	commitID, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")

	store := exampleReader{
		headRef.String(): reference.MustSymbolic(mainRef),
		mainRef.String(): reference.MustDirect(commitID),
	}

	res, err := reference.Resolve(ctx, store, headRef)
	if err != nil {
		panic(err)
	}
	fmt.Printf("target=%s id=%s hops=%d\n", res.Name, res.ID, len(res.Chain)-1)
	// Output:
	// target=refs/heads/main id=1111111111111111111111111111111111111111 hops=1
}
