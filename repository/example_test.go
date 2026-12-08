package repository_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
)

type exampleObjectStore struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (s *exampleObjectStore) Format() object.Format { return s.format }

func (s *exampleObjectStore) Has(_ context.Context, id object.ID) (bool, error) {
	_, ok := s.objs[id]
	return ok, nil
}

func (s *exampleObjectStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := s.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (s *exampleObjectStore) ResolvePrefix(_ context.Context, prefix string) (object.ID, error) {
	var matches []object.ID
	for id := range s.objs {
		if object.MatchesPrefix(id, prefix) {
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
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: prefix, Candidates: matches}
	}
}

func (s *exampleObjectStore) Each(_ context.Context, fn func(object.ID) error) error {
	ids := slices.Collect(maps.Keys(s.objs))
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *exampleObjectStore) Persist(_ context.Context, objs ...object.Object) error {
	for _, obj := range objs {
		s.objs[obj.ID()] = obj
	}
	return nil
}

type exampleRefStore struct {
	format object.Format
	refs   map[string]reference.Value
}

func (s *exampleRefStore) Format() object.Format { return s.format }

func (s *exampleRefStore) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	if v, ok := s.refs[name.String()]; ok {
		return v, nil
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func (s *exampleRefStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	names := slices.Collect(maps.Keys(s.refs))
	slices.Sort(names)
	for _, raw := range names {
		if !strings.HasPrefix(raw, prefix) {
			continue
		}
		n, _ := reference.NewName(raw)
		if err := fn(reference.Ref{Name: raw, ValidName: n, Value: s.refs[raw]}); err != nil {
			return err
		}
	}
	return nil
}

func (s *exampleRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	existing := make(map[string]reference.SnapshotEntry, len(s.refs))
	for k, v := range s.refs {
		existing[k] = reference.SnapshotEntry{Value: v}
	}
	planned, err := reference.PlanBatch(ctx, s.format, reference.StoreProperties{AtomicScope: reference.AtomicWholeStore}, existing, batch, nil)
	if err != nil {
		return reference.BatchResult{Profile: planned.Profile}, err
	}
	for _, out := range planned.Outcomes {
		if !out.Applied {
			continue
		}
		switch out.Update.New.Kind() {
		case reference.UpdateSet:
			s.refs[out.Target.String()] = out.Update.New.Value()
		case reference.UpdateDelete:
			delete(s.refs, out.Target.String())
		}
	}
	return reference.BatchResult{Profile: planned.Profile, Outcomes: planned.Outcomes, Effects: planned.Effects}, nil
}

func ExampleNew() {
	ctx := context.Background()
	objs := &exampleObjectStore{format: object.SHA1, objs: make(map[object.ID]object.Object)}
	refs := &exampleRefStore{format: object.SHA1, refs: make(map[string]reference.Value)}

	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		panic(err)
	}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	entry, _ := object.NewEntry("README.md", object.ModeRegular, blob)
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
		Message:   object.NewStringContent("Initial commit\n"),
	})

	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")

	// Publishing a reference to an unpersisted commit is rejected.
	_, unheldErr := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(commit.ID())}},
	})

	// Once persisted, reference updates and symbolic HEAD resolution succeed.
	if err := repo.Objects().Persist(ctx, blob, tree, commit); err != nil {
		panic(err)
	}
	if _, err := repo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, New: reference.SetDirect(commit.ID())},
			{Name: headRef, New: reference.SetSymbolic(mainRef)},
		},
	}); err != nil {
		panic(err)
	}

	headVal, err := repo.ResolveImplicitHead(ctx, "status")
	if err != nil {
		panic(err)
	}
	resolved, err := reference.Resolve(ctx, repo.References(), headRef)
	if err != nil {
		panic(err)
	}
	fmt.Printf("unheldRejected=%v headSym=%s resolved=%v\n",
		errors.Is(unheldErr, repository.ErrUnheldTarget),
		headVal.Target(),
		resolved.ID == commit.ID(),
	)
	// Output:
	// unheldRejected=true headSym=refs/heads/main resolved=true
}
