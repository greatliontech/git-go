package revparse_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
)

func ExampleResolveObject() {
	ctx := context.Background()
	parseOpts := revparse.ParseOptions{
		AllowedForms: revision.FormReferenceName | revision.FormAncestorStep,
	}
	ancExpr, err := revparse.ParseWithOptions(object.SHA1, "main~2", parseOpts)
	if err != nil {
		panic(err)
	}
	deps, err := ancExpr.RequiredDependencies(parseOpts.AllowedForms)
	if err != nil {
		panic(err)
	}

	objs := exampleObjectStore{}
	refs := exampleRefStore{}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	objs[blob.ID()] = blob
	readmeEntry, _ := object.NewEntry("README.md", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{readmeEntry})
	objs[tree.ID()] = object.BindReader(tree, objs)
	ident := object.Identity{
		Name:  "Example",
		Email: "example@example.test",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	commit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("init\n"),
	})
	objs[commit.ID()] = object.BindReader(commit, objs)
	refs[reference.MustNewName("HEAD")] = reference.MustSymbolic(reference.MustNewName("refs/heads/main"))
	refs[reference.MustNewName("refs/heads/main")] = reference.MustDirect(commit.ID())

	expr, err := revparse.Parse(object.SHA1, "HEAD:README.md")
	if err != nil {
		panic(err)
	}
	res, err := revparse.ResolveObject(ctx, objs, refs, expr, revparse.DefaultResolveOptions())
	if err != nil {
		panic(err)
	}
	fmt.Println(ancExpr.Categories(), deps, res.ID == blob.ID())
	// Output:
	// reference-name|ancestor-step objects|references true
}

type exampleObjectStore map[object.ID]object.Object

func (s exampleObjectStore) Format() object.Format { return object.SHA1 }

func (s exampleObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if obj, ok := s[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (s exampleObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, object.SHA1, 4, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	var matches []object.ID
	for id := range s {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	object.SortIDs(matches)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: norm, Candidates: matches}
	}
}

type exampleRefStore map[reference.Name]reference.Value

func (s exampleRefStore) Format() object.Format { return object.SHA1 }

func (s exampleRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	if val, ok := s[name]; ok {
		return val, nil
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}
