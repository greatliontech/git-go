package diff_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

type diffRig struct {
	ctx      context.Context
	objs     *objmem.Store
	refs     *refmem.Store
	idxStore *idxmem.Store
	ws       *worktree.TreeWorkspace
	repo     *repository.Repository
	wt       *worktree.Worktree
}

func newDiffRig(t *testing.T) *diffRig {
	t.Helper()
	ctx := context.Background()
	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("HEAD"),
				New:  reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	idxStore, storeErr3 := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := repository.New(objs, refs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.Open(objs, refs, ws, idxStore)
	if err != nil {
		t.Fatal(err)
	}
	return &diffRig{
		ctx:      ctx,
		objs:     objs,
		refs:     refs,
		idxStore: idxStore,
		ws:       ws,
		repo:     repo,
		wt:       wt,
	}
}

func (r *diffRig) putBlob(t *testing.T, content string) object.Blob {
	t.Helper()
	b, err := object.NewBlob(r.ctx, object.SHA1, object.NewStringContent(content))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, b); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(b, r.objs).(object.Blob)
}

type fileSpec struct {
	mode    object.Mode
	content string
	gitlink object.ID
}

func (r *diffRig) putTreeFlat(t *testing.T, files map[string]fileSpec) object.Tree {
	t.Helper()
	return r.buildSubtree(t, files, "")
}

func (r *diffRig) buildSubtree(t *testing.T, files map[string]fileSpec, prefix string) object.Tree {
	t.Helper()
	direct := make(map[string]object.Entry)
	childGroups := make(map[string]map[string]fileSpec)

	for fullPath, spec := range files {
		rel := fullPath
		if prefix != "" {
			rel = fullPath[len(prefix)+1:]
		}
		var seg, rest string
		for i := 0; i < len(rel); i++ {
			if rel[i] == '/' {
				seg = rel[:i]
				rest = rel[i+1:]
				break
			}
		}
		if seg == "" {
			mode := spec.mode
			if mode == 0 {
				mode = object.ModeRegular
			}
			if mode == object.ModeGitlink {
				ent, err := object.NewGitlink(object.SHA1, rel, spec.gitlink)
				if err != nil {
					t.Fatal(err)
				}
				direct[rel] = ent
			} else {
				blob := r.putBlob(t, spec.content)
				ent, err := object.NewEntry(rel, mode, blob)
				if err != nil {
					t.Fatal(err)
				}
				direct[rel] = ent
			}
			continue
		}
		_ = rest
		subPrefix := seg
		if prefix != "" {
			subPrefix = prefix + "/" + seg
		}
		if childGroups[subPrefix] == nil {
			childGroups[subPrefix] = make(map[string]fileSpec)
		}
		childGroups[subPrefix][fullPath] = spec
	}

	entries := make([]object.Entry, 0, len(direct)+len(childGroups))
	for _, ent := range direct {
		entries = append(entries, ent)
	}
	for subPrefix, group := range childGroups {
		subTree := r.buildSubtree(t, group, subPrefix)
		name := subPrefix
		if prefix != "" {
			name = subPrefix[len(prefix)+1:]
		}
		ent, err := object.NewEntry(name, object.ModeDir, subTree)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, ent)
	}
	tr, err := object.NewTree(r.ctx, object.SHA1, entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, tr); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(tr, r.objs).(object.Tree)
}

func (r *diffRig) putCommit(t *testing.T, tr object.Tree, parents []object.Commit, msg string, sec int64) object.Commit {
	t.Helper()
	sig := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: sec},
	}
	cm, err := object.NewCommit(r.ctx, object.SHA1, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    sig,
		Committer: sig,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.objs.Persist(r.ctx, cm); err != nil {
		t.Fatal(err)
	}
	return object.BindReader(cm, r.objs).(object.Commit)
}

func (r *diffRig) setRef(t *testing.T, name string, id object.ID) {
	t.Helper()
	if _, err := r.refs.Update(r.ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName(name), New: reference.SetDirect(id)},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *diffRig) replaceIndex(t *testing.T, idx *index.Index) {
	t.Helper()
	snap, err := r.idxStore.ReadIndex(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.idxStore.ReplaceIndex(r.ctx, snap, idx); err != nil {
		t.Fatal(err)
	}
}

func computeObjectID(format object.Format, kind object.Kind, payload []byte) object.ID {
	if !format.Valid() {
		format = object.SHA1
	}
	h, err := object.NewRawHasher(format)
	if err != nil {
		panic(err)
	}
	hdr := fmt.Sprintf("%s %d\x00", kind.String(), len(payload))
	_, _ = h.Write([]byte(hdr))
	_, _ = h.Write(payload)
	id, err := h.SumID()
	if err != nil {
		panic(err)
	}
	return id
}

type testBlob struct {
	format    object.Format
	id        object.ID
	data      []byte
	openCalls atomic.Int32
}

func newTestBlob(format object.Format, data []byte) *testBlob {
	if !format.Valid() {
		format = object.SHA1
	}
	return &testBlob{
		format: format,
		id:     computeObjectID(format, object.KindBlob, data),
		data:   bytes.Clone(data),
	}
}

func (b *testBlob) Format() object.Format { return b.format }
func (b *testBlob) Kind() object.Kind     { return object.KindBlob }
func (b *testBlob) ID() object.ID         { return b.id }

func (b *testBlob) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(b.data)), nil
}

func (b *testBlob) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.openCalls.Add(1)
	return io.NopCloser(bytes.NewReader(b.data)), nil
}

type testEntry struct {
	format    object.Format
	name      string
	mode      object.Mode
	targetID  object.ID
	targetObj object.Object
}

func (e *testEntry) Format() object.Format { return e.format }
func (e *testEntry) Name() string          { return e.name }
func (e *testEntry) Mode() object.Mode     { return e.mode }
func (e *testEntry) TargetID() object.ID   { return e.targetID }
func (e *testEntry) Object() (object.Object, bool) {
	return e.targetObj, e.targetObj != nil
}

type testTree struct {
	format  object.Format
	id      object.ID
	entries []object.Entry
	rawWire []byte
}

func newTestTree(format object.Format, entries ...object.Entry) *testTree {
	if !format.Valid() {
		format = object.SHA1
	}
	var wire bytes.Buffer
	for _, e := range entries {
		fmt.Fprintf(&wire, "%s %s\x00", e.Mode().OctalText(), e.Name())
		wire.Write(e.TargetID().RawBytes())
	}
	raw := wire.Bytes()
	return &testTree{
		format:  format,
		id:      computeObjectID(format, object.KindTree, raw),
		entries: entries,
		rawWire: raw,
	}
}

func (t *testTree) Format() object.Format { return t.format }
func (t *testTree) Kind() object.Kind     { return object.KindTree }
func (t *testTree) ID() object.ID         { return t.id }

func (t *testTree) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(t.rawWire)), nil
}

func (t *testTree) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(t.rawWire)), nil
}

func (t *testTree) Entries(ctx context.Context) ([]object.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]object.Entry, len(t.entries))
	copy(out, t.entries)
	return out, nil
}

func (t *testTree) Entry(ctx context.Context, name string) (object.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, e := range t.entries {
		if e.Name() == name {
			return e, nil
		}
	}
	return nil, &object.MissingFieldError{Field: name}
}

func makeBlobEntry(name string, mode object.Mode, data []byte) (*testEntry, *testBlob) {
	b := newTestBlob(object.SHA1, data)
	return &testEntry{
		format:    object.SHA1,
		name:      name,
		mode:      mode,
		targetID:  b.ID(),
		targetObj: b,
	}, b
}

func makeDirTreeEntry(name string, tree *testTree) *testEntry {
	return &testEntry{
		format:    object.SHA1,
		name:      name,
		mode:      object.ModeDir,
		targetID:  tree.ID(),
		targetObj: tree,
	}
}

type testObjectReader struct {
	format  object.Format
	objects map[object.ID]object.Object
}

func newTestObjectReader(format object.Format, objs ...object.Object) *testObjectReader {
	if !format.Valid() {
		format = object.SHA1
	}
	r := &testObjectReader{
		format:  format,
		objects: make(map[object.ID]object.Object, len(objs)),
	}
	for _, o := range objs {
		r.objects[o.ID()] = o
	}
	return r
}

func newMemObjectReader() *testObjectReader {
	return newTestObjectReader(object.SHA1)
}

func (r *testObjectReader) putBlob(data []byte) object.ID {
	b := newTestBlob(r.format, data)
	r.objects[b.ID()] = b
	return b.ID()
}

func (r *testObjectReader) Format() object.Format { return r.format }

func (r *testObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if obj, ok := r.objects[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}
