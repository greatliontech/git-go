package namespace_test

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
)

type exampleStore map[string]reference.Value

func (exampleStore) Format() object.Format { return object.SHA1 }

func (s exampleStore) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	v, ok := s[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func (s exampleStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	keys := make([]string, 0, len(s))
	for k := range s {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(reference.Ref{Name: k, ValidName: reference.MustNewName(k), Value: s[k]}); err != nil {
			return err
		}
	}
	return nil
}

func (s exampleStore) Update(_ context.Context, batch reference.Batch) (reference.BatchResult, error) {
	for _, u := range batch.Updates {
		switch u.New.Kind() {
		case reference.UpdateSet:
			s[u.Name.String()] = u.New.Value()
		case reference.UpdateDelete:
			delete(s, u.Name.String())
		}
	}
	return reference.BatchResult{}, nil
}

func ExampleWrap() {
	ctx := context.Background()
	backing := exampleStore{}
	tenant := namespace.Wrap(backing, namespace.MustNewPrefix("refs/namespaces/acme"))

	commitID, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")

	if err := reference.Apply(ctx, tenant,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(commitID)},
		reference.Update{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
	); err != nil {
		panic(err)
	}

	res, _ := reference.Resolve(ctx, tenant, headRef)
	fmt.Printf("tenant=%s physicalHead=%s\n", res.Name, backing["refs/namespaces/acme/HEAD"])
	// Output:
	// tenant=refs/heads/main physicalHead=ref: refs/namespaces/acme/refs/heads/main
}
