package object_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

type testCheckerFunc func(context.Context, object.ID) (bool, error)

func (f testCheckerFunc) Has(ctx context.Context, id object.ID) (bool, error) {
	return f(ctx, id)
}

type mapReader struct {
	format  object.Format
	objects map[object.ID]object.Object
}

func newMapReader(format object.Format) *mapReader {
	return &mapReader{
		format:  format,
		objects: make(map[object.ID]object.Object),
	}
}

func (m *mapReader) Format() object.Format { return m.format }

func (m *mapReader) put(obj object.Object) {
	m.objects[obj.ID()] = object.BindReader(obj, m)
}

func (m *mapReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, m.format, id); err != nil {
		return nil, err
	}
	obj, ok := m.objects[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (m *mapReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, m.format, id); err != nil {
		return false, err
	}
	_, ok := m.objects[id]
	return ok, nil
}

func mustLazy(obj object.Object, err error) object.Object {
	if err != nil {
		panic(err)
	}
	return obj
}

type plainObjectStub struct {
	object.Content
	id             object.ID
	formatOverride object.Format
	kind           object.Kind
}

func (p *plainObjectStub) Format() object.Format {
	if p.formatOverride != object.FormatUnset {
		return p.formatOverride
	}
	return p.id.Format()
}
func (p *plainObjectStub) Kind() object.Kind { return p.kind }
func (p *plainObjectStub) ID() object.ID     { return p.id }

type customTreeStub struct {
	object.Object
	entries []object.Entry
}

func (c *customTreeStub) Entries(context.Context) ([]object.Entry, error) {
	return c.entries, nil
}

func (c *customTreeStub) Entry(_ context.Context, name string) (object.Entry, error) {
	for _, e := range c.entries {
		if e.Name() == name {
			return e, nil
		}
	}
	return nil, &object.MissingFieldError{Field: name}
}

type customCommitStub struct {
	object.Object
	tree    object.Tree
	parents []object.Commit
	ident   object.Identity
}

func (c *customCommitStub) Tree(context.Context) (object.Tree, error)          { return c.tree, nil }
func (c *customCommitStub) Parents(context.Context) ([]object.Commit, error)   { return c.parents, nil }
func (c *customCommitStub) Author(context.Context) (object.Identity, error)    { return c.ident, nil }
func (c *customCommitStub) Committer(context.Context) (object.Identity, error) { return c.ident, nil }
func (c *customCommitStub) Encoding(context.Context) (string, bool, error)     { return "", false, nil }
func (c *customCommitStub) ExtraHeaders(context.Context) ([]object.Header, error) {
	return nil, nil
}
func (c *customCommitStub) Message(context.Context) (object.Content, error) {
	return object.NewStringContent(""), nil
}

type customTagStub struct {
	object.Object
	target object.Object
	name   string
}

func (c *customTagStub) Target(context.Context) (object.Object, error) { return c.target, nil }
func (c *customTagStub) Name(context.Context) (string, error)          { return c.name, nil }
func (c *customTagStub) Tagger(context.Context) (object.Identity, bool, error) {
	return object.Identity{}, false, nil
}
func (c *customTagStub) ExtraHeaders(context.Context) ([]object.Header, error) {
	return nil, nil
}
func (c *customTagStub) Message(context.Context) (object.Content, error) {
	return object.NewStringContent(""), nil
}

func TestWalkObjectGraph(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cctx, cancel := context.WithCancel(ctx)
	cancel()

	ident := object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 120},
	}

	blob1, _ := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("hello world\n")))
	blob2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("#!/bin/sh\necho hi\n"))
	submodID, _ := object.ParseID(object.SHA1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	eSubFile, _ := object.NewEntry("run.sh", object.ModeExecutable, blob2)
	subTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eSubFile})
	eReadme, _ := object.NewEntry("README.md", object.ModeRegular, blob1)
	eSubDir, _ := object.NewEntry("bin", object.ModeDir, subTree)
	eGitlink, _ := object.NewGitlink(object.SHA1, "vendor", submodID)
	rootTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eGitlink, eSubDir, eReadme})

	parentCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      subTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("initial\n"),
	})
	childCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      rootTree,
		Parents:   []object.Commit{parentCommit},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("second\n"),
	})
	tag, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  childCommit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("release v1.0.0\n"),
	})

	store := newMapReader(object.SHA1)
	var visitedOrder []object.ID
	if err := object.WalkUnpersisted(ctx, store, func(obj object.Object) error {
		visitedOrder = append(visitedOrder, obj.ID())
		store.put(obj)
		return nil
	}, tag); err != nil {
		t.Fatalf("WalkUnpersisted error: %v", err)
	}

	wantOrder := []object.ID{
		blob1.ID(),
		blob2.ID(),
		subTree.ID(),
		rootTree.ID(),
		parentCommit.ID(),
		childCommit.ID(),
		tag.ID(),
	}
	if !slices.Equal(visitedOrder, wantOrder) {
		t.Fatalf("WalkUnpersisted order = %v, want %v", visitedOrder, wantOrder)
	}

	var secondVisit []object.ID
	if err := object.WalkUnpersisted(ctx, store, func(obj object.Object) error {
		secondVisit = append(secondVisit, obj.ID())
		return nil
	}, tag); err != nil {
		t.Fatalf("second WalkUnpersisted error: %v", err)
	}
	if len(secondVisit) != 0 {
		t.Fatalf("second WalkUnpersisted visited %v, want empty", secondVisit)
	}

	partialStore := newMapReader(object.SHA1)
	partialStore.put(blob1)
	var heldEvents, dupEvents []object.ID
	if err := object.WalkObjectGraph(ctx, partialStore, func(object.Object) error {
		return nil
	}, func(obj object.Object, alreadyHeld bool) error {
		if alreadyHeld {
			heldEvents = append(heldEvents, obj.ID())
		} else {
			dupEvents = append(dupEvents, obj.ID())
		}
		return nil
	}, childCommit); err != nil {
		t.Fatalf("WalkObjectGraph(partialStore) = %v", err)
	}
	if !slices.Equal(heldEvents, []object.ID{blob1.ID()}) {
		t.Fatalf("heldEvents = %v, want [%v]", heldEvents, blob1.ID())
	}
	if !slices.Equal(dupEvents, []object.ID{subTree.ID()}) {
		t.Fatalf("dupEvents = %v, want [%v]", dupEvents, subTree.ID())
	}

	altBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("alt-parent\n"))
	altEntry, _ := object.NewEntry("alt.txt", object.ModeRegular, altBlob)
	altTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{altEntry})
	altParent, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      altTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("alt\n"),
	})
	overriddenChild := &customCommitStub{
		Object:  childCommit,
		tree:    rootTree,
		parents: []object.Commit{altParent},
		ident:   ident,
	}
	neverChecker := testCheckerFunc(func(context.Context, object.ID) (bool, error) { return false, nil })
	var overriddenWalked []object.ID
	if err := object.WalkUnpersisted(ctx, neverChecker, func(o object.Object) error {
		overriddenWalked = append(overriddenWalked, o.ID())
		return nil
	}, overriddenChild); err != nil {
		t.Fatalf("WalkUnpersisted(overriddenChild) = %v", err)
	}
	if !slices.Contains(overriddenWalked, altParent.ID()) || !slices.Contains(overriddenWalked, altBlob.ID()) {
		t.Fatalf("WalkUnpersisted(overriddenChild) missed overridden parent subgraph: %v", overriddenWalked)
	}
	if slices.Contains(overriddenWalked, parentCommit.ID()) {
		t.Fatalf("WalkUnpersisted(overriddenChild) unexpectedly visited replaced parent %v", parentCommit.ID())
	}

	idA, _ := object.ParseID(object.SHA1, "a111111111111111111111111111111111111111")
	idB, _ := object.ParseID(object.SHA1, "b222222222222222222222222222222222222222")
	idC, _ := object.ParseID(object.SHA1, "c333333333333333333333333333333333333333")
	customLeaf, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("custom leaf"))
	customLeafEntry, _ := object.NewEntry("leaf", object.ModeRegular, customLeaf)
	extTree := &customTreeStub{
		Object:  &plainObjectStub{Content: object.NewStringContent(""), id: idA, kind: object.KindTree},
		entries: []object.Entry{customLeafEntry},
	}
	extCommit := &customCommitStub{
		Object:  &plainObjectStub{Content: object.NewStringContent(""), id: idB, kind: object.KindCommit},
		tree:    extTree,
		parents: []object.Commit{altParent},
		ident:   ident,
	}
	extTag := &customTagStub{
		Object: &plainObjectStub{Content: object.NewStringContent(""), id: idC, kind: object.KindTag},
		target: extCommit,
		name:   "ext-tag",
	}
	var extWalked []object.ID
	if err := object.WalkUnpersisted(ctx, neverChecker, func(o object.Object) error {
		extWalked = append(extWalked, o.ID())
		return nil
	}, extTag); err != nil {
		t.Fatalf("WalkUnpersisted(extTag) = %v", err)
	}
	wantExt := []object.ID{customLeaf.ID(), idA, altBlob.ID(), altTree.ID(), altParent.ID(), idB, idC}
	if !slices.Equal(extWalked, wantExt) {
		t.Fatalf("WalkUnpersisted(extTag) = %v, want %v", extWalked, wantExt)
	}

	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	nullSHA1, _ := object.SHA1.NullID()
	cyclicTagBytes := []byte("object " + id1.String() + "\ntype tag\ntag self\n\n")
	cyclicTag, _ := object.NewLazyObject(id1, object.KindTag, object.NewBytesContent(cyclicTagBytes), nil)
	badObjTag, _ := object.NewLazyObject(id1, object.KindTag, object.NewStringContent("object bad\ntype blob\ntag v1\n\n"), nil)

	assertPanics(t, func() { _ = object.WalkUnpersisted(ctx, nil, func(object.Object) error { return nil }) })
	assertPanics(t, func() { _ = object.WalkUnpersisted(ctx, store, nil) })
	assertPanics(t, func() { _ = object.WalkUnpersisted(ctx, store, func(object.Object) error { return nil }, nil) })
	if err := object.WalkUnpersisted(cctx, neverChecker, func(object.Object) error { return nil }, blob1); !errors.Is(err, context.Canceled) {
		t.Fatalf("WalkUnpersisted(cancelled) = %v, want context.Canceled", err)
	}
	if err := object.WalkUnpersisted(ctx, neverChecker, func(object.Object) error { return nil }, &plainObjectStub{id: object.ID{}, kind: object.KindBlob}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("WalkUnpersisted(unset ID) = %v, want ErrInvalidLookupArgument", err)
	}
	if err := object.WalkUnpersisted(ctx, neverChecker, func(object.Object) error { return nil }, &plainObjectStub{id: nullSHA1, kind: object.KindBlob}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("WalkUnpersisted(null ID) = %v, want ErrInvalidLookupArgument", err)
	}
	if err := object.WalkUnpersisted(ctx, neverChecker, func(object.Object) error { return nil }, &plainObjectStub{id: id1, kind: object.KindInvalid}); !errors.Is(err, object.ErrInvalidKind) {
		t.Fatalf("WalkUnpersisted(invalid Kind) = %v, want ErrInvalidKind", err)
	}

	emptyStore := newMapReader(object.SHA1)
	cyclicTagBound := object.BindReader(cyclicTag, emptyStore)
	emptyStore.objects[id1] = cyclicTagBound
	if err := object.WalkUnpersisted(ctx, neverChecker, func(object.Object) error { return nil }, cyclicTagBound); !errors.Is(err, object.ErrMalformedObject) {
		t.Fatalf("WalkUnpersisted(cyclicTagBound) = %v, want ErrMalformedObject", err)
	}

	tagA, _ := object.NewLazyObject(id1, object.KindTag, object.NewStringContent("object "+id2.String()+"\ntype tag\ntag tA\n\n"), emptyStore)
	tagB, _ := object.NewLazyObject(id2, object.KindTag, object.NewStringContent("object "+id1.String()+"\ntype tag\ntag tB\n\n"), emptyStore)
	emptyStore.objects[id1] = tagA
	emptyStore.objects[id2] = tagB
	if err := object.WalkUnpersisted(ctx, neverChecker, func(object.Object) error { return nil }, tagA); !errors.Is(err, object.ErrMalformedObject) {
		t.Fatalf("WalkUnpersisted(2-node cycle) = %v, want ErrMalformedObject", err)
	}

	lazyCommitPayload, _ := object.ReadAll(ctx, parentCommit)
	lazyTreePayload, _ := object.ReadAll(ctx, subTree)
	lazyStore := newMapReader(object.SHA1)
	lazyStore.put(blob2)
	lazyStore.objects[subTree.ID()] = mustLazy(object.NewLazyObject(subTree.ID(), object.KindTree, object.NewBytesContent(lazyTreePayload), lazyStore))
	lazyStore.objects[parentCommit.ID()] = mustLazy(object.NewLazyObject(parentCommit.ID(), object.KindCommit, object.NewBytesContent(lazyCommitPayload), lazyStore))
	tagOnParent, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{Target: parentCommit, Name: "v0", Tagger: opt.Of(ident), Message: object.NewStringContent("m\n")})
	tagOnParentBytes, _ := object.ReadAll(ctx, tagOnParent)
	boundLazyTag, _ := object.NewLazyObject(tagOnParent.ID(), object.KindTag, object.NewBytesContent(tagOnParentBytes), lazyStore)
	var walkedLazy []object.ID
	if err := object.WalkUnpersisted(ctx, neverChecker, func(o object.Object) error {
		walkedLazy = append(walkedLazy, o.ID())
		return nil
	}, boundLazyTag); err != nil {
		t.Fatalf("WalkUnpersisted(boundLazyTag) = %v", err)
	}
	if !slices.Equal(walkedLazy, []object.ID{blob2.ID(), subTree.ID(), parentCommit.ID(), tagOnParent.ID()}) {
		t.Fatalf("walkedLazy = %v, want [blob2, subTree, parentCommit, tagOnParent]", walkedLazy)
	}

	for _, k := range []object.Kind{object.KindTree, object.KindCommit, object.KindTag} {
		unboundRaw, _ := object.NewLazyObject(id1, k, object.NewStringContent("raw-bytes"), nil)
		var walkedRaw []object.ID
		if err := object.WalkUnpersisted(ctx, newMapReader(object.SHA1), func(o object.Object) error {
			walkedRaw = append(walkedRaw, o.ID())
			return nil
		}, unboundRaw); err != nil || !slices.Equal(walkedRaw, []object.ID{id1}) {
			t.Fatalf("WalkUnpersisted(unbound %v) = (%v, %v)", k, walkedRaw, err)
		}
	}

	errChecker := testCheckerFunc(func(context.Context, object.ID) (bool, error) { return false, &object.StorageFailureError{} })
	if err := object.WalkUnpersisted(ctx, errChecker, func(object.Object) error { return nil }, blob1); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("WalkUnpersisted(errChecker) = %v, want ErrStorageFailure", err)
	}
	fnSentinel := errors.New("fn-stop")
	if err := object.WalkUnpersisted(ctx, neverChecker, func(o object.Object) error {
		if o.ID() == blob2.ID() {
			return fnSentinel
		}
		return nil
	}, subTree); !errors.Is(err, fnSentinel) {
		t.Fatalf("WalkUnpersisted(fn child err) = %v", err)
	}
	if err := object.WalkUnpersisted(ctx, neverChecker, func(o object.Object) error {
		if o.ID() == subTree.ID() {
			return fnSentinel
		}
		return nil
	}, subTree); !errors.Is(err, fnSentinel) {
		t.Fatalf("WalkUnpersisted(fn root err) = %v", err)
	}

	lazyBadModeTree, _ := object.NewLazyObject(id1, object.KindTree, object.NewBytesContent(append([]byte("100600 bad\x00"), id1.RawBytes()...)), store)
	badTreeCommit, _ := object.NewLazyObject(id1, object.KindCommit, object.NewStringContent("tree bad\nauthor A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"), store)
	badLazyCommitParents, _ := object.NewLazyObject(id1, object.KindCommit, object.NewStringContent("tree "+subTree.ID().String()+"\nparent bad\nauthor A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"), store)
	for _, badWalkRoot := range []object.Object{
		lazyBadModeTree,
		badTreeCommit,
		badLazyCommitParents,
		object.BindReader(badObjTag, store),
	} {
		if err := object.WalkUnpersisted(ctx, neverChecker, func(object.Object) error { return nil }, badWalkRoot); err == nil {
			t.Fatalf("WalkUnpersisted(%T %v) expected error", badWalkRoot, badWalkRoot.Kind())
		}
	}
}

func TestCollectPersistBatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMapReader(object.SHA1)
	neverChecker := testCheckerFunc(func(context.Context, object.ID) (bool, error) { return false, nil })

	assertPanics(t, func() {
		_, _ = object.CollectPersistBatch(ctx, object.SHA1, store, nil, nil)
	})

	emptyBatch, err := object.CollectPersistBatch(ctx, object.SHA1, store, nil)
	if err != nil || emptyBatch != nil {
		t.Fatalf("CollectPersistBatch(empty) = (%+v, %v), want (nil, nil)", emptyBatch, err)
	}

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("one"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("two"))
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("sha256"))

	if _, err := object.CollectPersistBatch(ctx, object.SHA1, store, nil, b256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("CollectPersistBatch(format mismatch) = %v, want ErrFormatMismatch", err)
	}

	tr, err := object.PutPaths(ctx, object.SHA1, nil,
		object.MustNewPathEntry("a", object.ModeRegular, b1),
		object.MustNewPathEntry("b", object.ModeRegular, b2),
	)
	if err != nil {
		t.Fatal(err)
	}

	store.put(b1)
	var heldSeen []object.ID
	batch, err := object.CollectPersistBatch(ctx, object.SHA1, store, func(_ context.Context, obj object.Object) error {
		heldSeen = append(heldSeen, obj.ID())
		return nil
	}, tr, b2)
	if err != nil {
		t.Fatalf("CollectPersistBatch failed: %v", err)
	}
	if !slices.Equal(heldSeen, []object.ID{b1.ID()}) {
		t.Fatalf("heldSeen = %v, want [%s]", heldSeen, b1.ID())
	}
	if len(batch) != 2 || batch[0].Object.ID() != b2.ID() || batch[1].Object.ID() != tr.ID() {
		t.Fatalf("batch = %+v, want [b2, tr]", batch)
	}

	// Digest mismatch fails with ErrCorrupt.
	forged := &plainObjectStub{
		Content: object.NewStringContent("tampered"),
		id:      b2.ID(),
		kind:    object.KindBlob,
	}
	if _, err := object.CollectPersistBatch(ctx, object.SHA1, neverChecker, nil, forged); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("CollectPersistBatch(forged) = %v, want ErrCorrupt", err)
	}

	// Intra-batch kind collision on same ID fails with ErrIDCollision.
	collideKind := &plainObjectStub{
		Content: object.NewBytesContent(batch[0].Data),
		id:      b2.ID(),
		kind:    object.KindTree,
	}
	if _, err := object.CollectPersistBatch(ctx, object.SHA1, neverChecker, nil, b2, collideKind); !errors.Is(err, object.ErrIDCollision) {
		t.Fatalf("CollectPersistBatch(collideKind) = %v, want ErrIDCollision", err)
	}

	// Regression: WalkObjectGraph & CollectPersistBatch skip omitted non-root Tree/Commit/Tag link stubs cleanly.
	emptyStore := newMapReader(object.SHA1)
	missingTreeID, _ := object.ParseID(object.SHA1, "dddddddddddddddddddddddddddddddddddddddd")
	missingSubTree, _ := object.NewLazyObject(missingTreeID, object.KindTree, nil, emptyStore)
	subEnt, _ := object.NewEntry("missing-sub", object.ModeDir, missingSubTree)
	parentTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{subEnt})
	if err != nil {
		t.Fatalf("NewTree(missingSubTree): %v", err)
	}
	partialBatch, err := object.CollectPersistBatch(ctx, object.SHA1, emptyStore, nil, parentTree)
	if err != nil {
		t.Fatalf("CollectPersistBatch(parentTree with omitted subtree stub): %v", err)
	}
	if len(partialBatch) != 1 || partialBatch[0].Object.ID() != parentTree.ID() {
		t.Fatalf("CollectPersistBatch(parentTree) = %v, want single parentTree entry", partialBatch)
	}

	// Regression: navigated child at depth >= 1 with malformed/invalid wire bytes in source Reader MUST NOT be swallowed!
	srcWithMalformedChild := newMapReader(object.SHA1)
	malChildBytes := []byte("100644 no-nul-or-digest")
	malChildID, err := object.ComputeID(ctx, object.SHA1, object.KindTree, object.NewBytesContent(malChildBytes))
	if err != nil {
		t.Fatal(err)
	}
	malChildObj, err := object.NewLazyObject(malChildID, object.KindTree, object.NewBytesContent(malChildBytes), srcWithMalformedChild)
	if err != nil {
		t.Fatal(err)
	}
	srcWithMalformedChild.objects[malChildID] = malChildObj
	malSubStub, _ := object.NewLazyObject(malChildID, object.KindTree, nil, srcWithMalformedChild)
	malSubEnt, _ := object.NewEntry("bad-sub", object.ModeDir, malSubStub)
	rootOverMalformed, err := object.NewTree(ctx, object.SHA1, []object.Entry{malSubEnt})
	if err != nil {
		t.Fatal(err)
	}
	srcWithMalformedChild.objects[rootOverMalformed.ID()] = rootOverMalformed
	lazyRootOverMalformed, _ := object.NewLazyObject(rootOverMalformed.ID(), object.KindTree, nil, srcWithMalformedChild)
	if _, err := object.CollectPersistBatch(ctx, object.SHA1, emptyStore, nil, lazyRootOverMalformed); !errors.Is(err, object.ErrMalformedObject) {
		t.Fatalf("CollectPersistBatch(lazyRootOverMalformed) = %v, want ErrMalformedObject", err)
	}
	if err := object.WalkUnpersisted(ctx, emptyStore, func(object.Object) error { return nil }, lazyRootOverMalformed); !errors.Is(err, object.ErrMalformedObject) {
		t.Fatalf("WalkUnpersisted(lazyRootOverMalformed) = %v, want ErrMalformedObject", err)
	}
}

func TestCollectPersistBatchRapidTopologicalOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		store := newMapReader(format)

		commitCount := rapid.IntRange(1, 5).Draw(rt, "commitCount")
		commits := make([]object.Commit, 0, commitCount)
		for i := 0; i < commitCount; i++ {
			b, err := object.NewBlob(ctx, format, object.NewStringContent(fmt.Sprintf("blob-%d-%d", i, rapid.IntRange(0, 3).Draw(rt, "v"))))
			if err != nil {
				rt.Fatal(err)
			}
			var base object.Tree
			if len(commits) > 0 {
				base, err = commits[len(commits)-1].Tree(ctx)
				if err != nil {
					rt.Fatal(err)
				}
			}
			tr, err := object.ModifyTree(ctx, format, base, object.MustNewTreeEdit(fmt.Sprintf("dir/f%d.txt", i), object.ModeRegular, b))
			if err != nil {
				rt.Fatal(err)
			}
			var parents []object.Commit
			if len(commits) > 0 {
				parents = append(parents, commits[len(commits)-1])
			}
			cm, err := object.NewCommit(ctx, format, object.CommitSpec{
				Tree:      tr,
				Parents:   parents,
				Author:    ident,
				Committer: ident,
				Message:   object.NewStringContent(fmt.Sprintf("c%d\n", i)),
			})
			if err != nil {
				rt.Fatal(err)
			}
			if rapid.Bool().Draw(rt, fmt.Sprintf("preseed_%d", i)) {
				preBatch, err := object.CollectPersistBatch(ctx, format, store, nil, cm)
				if err != nil {
					rt.Fatal(err)
				}
				for _, pe := range preBatch {
					store.put(pe.Object)
				}
			}
			commits = append(commits, cm)
		}

		tip := commits[len(commits)-1]
		batch, err := object.CollectPersistBatch(ctx, format, store, nil, tip)
		if err != nil {
			rt.Fatalf("CollectPersistBatch: %v", err)
		}

		// Every link target in each PersistEntry must already be in store OR precede the entry in batch.
		known := make(map[object.ID]bool)
		for id := range store.objects {
			known[id] = true
		}
		for idx, entry := range batch {
			if known[entry.Object.ID()] {
				rt.Fatalf("batch[%d] (%s) was already held or duplicated", idx, entry.Object.ID())
			}
			links, err := object.ReadLinks(format, entry.Kind, entry.Data)
			if err != nil {
				rt.Fatalf("ReadLinks(batch[%d]): %v", idx, err)
			}
			for _, l := range links {
				if !known[l.ID] {
					rt.Fatalf("batch[%d] (%s, %s) precedes dependency %s (%s)",
						idx, entry.Kind, entry.Object.ID(), l.ID, l.ExpectedKind)
				}
			}
			known[entry.Object.ID()] = true
		}
	})
}
