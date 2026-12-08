package bitmap_test

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
)

type exampleObjectStore struct {
	format    object.Format
	objects   map[object.ID]object.Object
	scanOrder []object.ID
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

func (s *exampleObjectStore) allIDs() []object.ID {
	return slices.Clone(s.scanOrder)
}

func exampleIdentity(name string, sec int64) object.Identity {
	return object.Identity{
		Name:  name,
		Email: strings.ToLower(strings.ReplaceAll(name, " ", ".")) + "@example.test",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
}

func ExampleBuild() {
	ctx := context.Background()
	store := newExampleObjectStore(object.SHA1)

	putObj := func(obj object.Object) {
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			panic(err)
		}
		lazy, err := object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(raw), nil)
		if err != nil {
			panic(err)
		}
		store.objects[obj.ID()] = lazy
		store.scanOrder = append(store.scanOrder, obj.ID())
	}

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1\n"))
	putObj(b1)
	e1, _ := object.NewEntry("readme.txt", object.ModeRegular, b1)
	t1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	putObj(t1)
	cBase, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t1,
		Author:    exampleIdentity("Author", 1000),
		Committer: exampleIdentity("Committer", 1000),
		Message:   object.NewStringContent("initial\n"),
	})
	putObj(cBase)

	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v2\n"))
	putObj(b2)
	e2, _ := object.NewEntry("readme.txt", object.ModeRegular, b2)
	t2, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e2})
	putObj(t2)
	cTip, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      t2,
		Parents:   []object.Commit{cBase},
		Author:    exampleIdentity("Author", 2000),
		Committer: exampleIdentity("Committer", 2000),
		Message:   object.NewStringContent("second\n"),
	})
	putObj(cTip)

	allIDs := store.allIDs()
	idxEntries := make([]pack.IndexEntry, len(allIDs))
	for i, id := range allIDs {
		idxEntries[i] = pack.IndexEntry{ID: id, Offset: uint64(64 + i*128)}
	}
	packSum, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	idxBytes, _ := pack.EncodeIndexV2WithLargeOffsetThreshold(object.SHA1, idxEntries, packSum, 0)
	idx, _ := pack.DecodeIndex(object.SHA1, idxBytes)
	space, _ := bitmap.NewPackPositionSpace(idx)

	cands, _ := bitmap.CollectTargetCandidates(ctx, store, space, []object.ID{cTip.ID()})
	opts := bitmap.DefaultWriteOptions()
	opts.Candidates = cands

	built, err := bitmap.Build(ctx, store, space, opts)
	if err != nil {
		panic(err)
	}

	wrapped, _ := bitmap.WrapReader(store, built.Family, bitmap.DefaultReaderOptions())
	tipCommit, _ := wrapped.Object(ctx, cTip.ID())
	baseCommit, _ := wrapped.Object(ctx, cBase.ID())
	var count int
	rep, err := revision.WalkObjects(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   []object.Commit{tipCommit.(object.Commit)},
			Excludes: []object.Commit{baseCommit.(object.Commit)},
		},
	}, func(revision.ObjectWalkEntry) error {
		count++
		return nil
	})
	if err != nil {
		panic(err)
	}
	fmt.Printf("entries=%d walked=%d paths_unavailable=%v\n", built.File.EntryCount(), count, rep.PathsUnavailable)
	// Output:
	// entries=2 walked=3 paths_unavailable=true
}
