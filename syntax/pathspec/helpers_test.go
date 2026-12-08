package pathspec_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/syntax/pathspec"
)

func mustNew(tb testing.TB, spec pathspec.Spec) pathspec.Pathspec {
	tb.Helper()
	ps, err := pathspec.New(spec)
	if err != nil {
		tb.Fatalf("New(%+v) unexpected error: %v", spec, err)
	}
	return ps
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
	format object.Format
	id     object.ID
	data   []byte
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
	return io.NopCloser(bytes.NewReader(b.data)), nil
}

type testEntry struct {
	format    object.Format
	name      string
	mode      object.Mode
	targetID  object.ID
	targetObj object.Object
}

func (e *testEntry) Format() object.Format         { return e.format }
func (e *testEntry) Name() string                  { return e.name }
func (e *testEntry) Mode() object.Mode             { return e.mode }
func (e *testEntry) TargetID() object.ID           { return e.targetID }
func (e *testEntry) Object() (object.Object, bool) { return e.targetObj, e.targetObj != nil }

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

func makeBlobEntry(name string, mode object.Mode, data []byte) *testEntry {
	b := newTestBlob(object.SHA1, data)
	return &testEntry{
		format:    object.SHA1,
		name:      name,
		mode:      mode,
		targetID:  b.ID(),
		targetObj: b,
	}
}

func makeDirEntry(name string, sub *testTree) *testEntry {
	return &testEntry{
		format:    sub.Format(),
		name:      name,
		mode:      object.ModeDir,
		targetID:  sub.ID(),
		targetObj: sub,
	}
}

type wrappingSelector struct {
	inner diff.Selector
}

func (w wrappingSelector) UnwrapSelector() diff.Selector {
	return w.inner
}

func (w wrappingSelector) Select(ctx context.Context, in diff.SelectInput) (diff.Selection, error) {
	return w.inner.Select(ctx, in)
}

func mustParse(t *testing.T, prefix string, scope pathspec.Scope, items ...string) pathspec.Pathspec {
	t.Helper()
	ps, err := pathspec.Parse(context.Background(), prefix, scope, items...)
	if err != nil {
		t.Fatalf("pathspec.Parse(%q, %v, %v) failed: %v", prefix, scope, items, err)
	}
	return ps
}

func mustParseWithCompiler(t *testing.T, prefix string, scope pathspec.Scope, compiler pattern.GlobCompiler, items ...string) pathspec.Pathspec {
	t.Helper()
	ps, err := pathspec.ParseWithCompiler(context.Background(), prefix, scope, compiler, items...)
	if err != nil {
		t.Fatalf("pathspec.ParseWithCompiler(%q, %v, %v) failed: %v", prefix, scope, items, err)
	}
	return ps
}
