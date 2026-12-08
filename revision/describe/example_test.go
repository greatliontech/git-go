package describe_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/describe"
)

type exampleObjectStore struct {
	format  object.Format
	objects map[object.ID]object.Object
}

func newExampleObjectStore(format object.Format) *exampleObjectStore {
	return &exampleObjectStore{
		format:  format,
		objects: make(map[object.ID]object.Object),
	}
}

func (s *exampleObjectStore) Format() object.Format { return s.format }

func (s *exampleObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	_, ok := s.objects[id]
	return ok, nil
}

func (s *exampleObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	obj, ok := s.objects[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *exampleObjectStore) ResolvePrefix(ctx context.Context, prefix string) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	norm := strings.ToLower(prefix)
	var matches []object.ID
	for id := range s.objects {
		if strings.HasPrefix(id.String(), norm) {
			matches = append(matches, id)
		}
	}
	if len(matches) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	object.SortIDs(matches)
	return object.ID{}, &object.AmbiguousPrefixError{
		Prefix:     norm,
		Candidates: matches,
	}
}

func (s *exampleObjectStore) put(objs ...object.Object) {
	for _, o := range objs {
		s.objects[o.ID()] = o
	}
}

func exampleIdent(name string, sec int64) object.Identity {
	return object.Identity{
		Name:  name,
		Email: strings.ToLower(strings.ReplaceAll(name, " ", ".")) + "@example.test",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
}

func ExampleDescribe() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)

	emptyTree, _ := object.NewTree(ctx, object.SHA1, nil)
	store.put(emptyTree)

	ident1 := exampleIdent("Author", 1700000000)
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    ident1,
		Committer: ident1,
		Message:   object.NewStringContent("initial release\n"),
	})
	store.put(c1)

	ident2 := exampleIdent("Author", 1700000100)
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Parents:   []object.Commit{c1},
		Author:    ident2,
		Committer: ident2,
		Message:   object.NewStringContent("follow-up fix\n"),
	})
	store.put(c2)

	tagger := exampleIdent("Tagger", 1700000050)
	tagObj, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c1,
		Name:    "v1.0.0",
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent("Release v1.0.0\n"),
	})
	store.put(tagObj)

	refs := describe.SliceScanner([]reference.Ref{{
		Name:      "refs/tags/v1.0.0",
		ValidName: reference.MustNewName("refs/tags/v1.0.0"),
		Value:     reference.MustDirect(tagObj.ID()),
	}})

	opts := describe.DefaultOptions()
	opts.SuppressSuffix = true
	res, err := describe.Describe(ctx, store, refs, c2, opts)
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s distance=%d\n", res.Identifier, res.Distance)
	// Output:
	// v1.0.0 distance=1
}

func ExampleBlob() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("module payload\n"))
	store.put(blob)
	entry, _ := object.NewEntry("README.md", object.ModeRegular, blob)
	tree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{entry})
	store.put(tree)

	ident := exampleIdent("Author", 1700000000)
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("add readme\n"),
	})
	store.put(c1)

	tagger := exampleIdent("Tagger", 1700000010)
	tagObj, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c1,
		Name:    "v0.1.0",
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent("v0.1.0\n"),
	})
	store.put(tagObj)

	refs := describe.SliceScanner([]reference.Ref{{
		Name:      "refs/tags/v0.1.0",
		ValidName: reference.MustNewName("refs/tags/v0.1.0"),
		Value:     reference.MustDirect(tagObj.ID()),
	}})

	res, err := describe.Blob(ctx, store, refs, c1, blob, describe.DefaultOptions())
	if err != nil {
		panic(err)
	}
	fmt.Println(res.Identifier)
	// Output:
	// v0.1.0:README.md
}
