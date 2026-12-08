package bisect_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/bisect"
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

func ExampleRun() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)

	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		panic(err)
	}
	store.put(emptyTree)

	commits := make([]object.Commit, 9)
	var parents []object.Commit
	for i := range commits {
		c, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      emptyTree,
			Parents:   parents,
			Author:    exampleIdent("Author", int64(1000+i*60)),
			Committer: exampleIdent("Committer", int64(1000+i*60)),
			Message:   object.NewStringContent(fmt.Sprintf("step %d\n", i)),
		})
		if cErr != nil {
			panic(cErr)
		}
		store.put(c)
		commits[i] = c
		parents = []object.Commit{c}
	}

	brokenFrom := make(map[object.ID]bool)
	for i := 5; i < len(commits); i++ {
		brokenFrom[commits[i].ID()] = true
	}

	res, err := bisect.Run(
		ctx,
		store,
		bisect.State{
			Bad:  commits[8].ID(),
			Good: []object.ID{commits[0].ID()},
		},
		bisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (bisect.TestOutcome, error) {
			if brokenFrom[cand.ID()] {
				return bisect.TestOutcome{Verdict: bisect.VerdictBad}, nil
			}
			return bisect.TestOutcome{Verdict: bisect.VerdictGood}, nil
		}),
		bisect.DefaultOptions(),
	)
	if err != nil {
		panic(err)
	}
	subj, _ := bisect.ReadCommitSubject(ctx, res.FinalChoice.Candidate)
	fmt.Printf("kind=%s steps=%d found=%q\n", res.FinalChoice.Kind, len(res.Steps), subj)
	// Output:
	// kind=first-bad steps=3 found="step 5"
}
