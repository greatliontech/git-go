package objpolicy_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

type errContent struct {
	openErr error
}

func (e *errContent) Size(context.Context) (uint64, error) { return 5, nil }
func (e *errContent) Open(context.Context) (io.ReadCloser, error) {
	return nil, e.openErr
}

type stubStore struct {
	format  object.Format
	objects map[object.ID]object.Object
}

func newStubStore(format object.Format) *stubStore {
	return &stubStore{
		format:  format,
		objects: make(map[object.ID]object.Object),
	}
}

func (s *stubStore) Format() object.Format { return s.format }
func (s *stubStore) List(context.Context) ([]object.ID, error) {
	out := make([]object.ID, 0, len(s.objects))
	for id := range s.objects {
		out = append(out, id)
	}
	object.SortIDs(out)
	return out, nil
}

func (s *stubStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	obj, ok := s.objects[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *stubStore) Has(_ context.Context, id object.ID) (bool, error) {
	_, ok := s.objects[id]
	return ok, nil
}

func (s *stubStore) ResolvePrefix(_ context.Context, prefix string) (object.ID, error) {
	var match object.ID
	for id := range s.objects {
		if strings.HasPrefix(id.String(), prefix) {
			if match.IsSet() {
				return object.ID{}, &object.AmbiguousPrefixError{Prefix: prefix}
			}
			match = id
		}
	}
	if !match.IsSet() {
		return object.ID{}, &object.MissingObjectError{}
	}
	return match, nil
}

func (s *stubStore) Each(_ context.Context, fn func(object.ID) error) error {
	for id := range s.objects {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *stubStore) Persist(ctx context.Context, objs ...object.Object) error {
	return object.WalkUnpersisted(ctx, s, func(obj object.Object) error {
		s.objects[obj.ID()] = obj
		return nil
	}, objs...)
}

func (s *stubStore) Delete(_ context.Context, ids ...object.ID) error {
	for _, id := range ids {
		delete(s.objects, id)
	}
	return nil
}

func mustBlob(t *testing.T, format object.Format, data string) object.Blob {
	t.Helper()
	b, err := object.NewBlob(context.Background(), format, object.NewStringContent(data))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	return b
}

type customCapability interface {
	CustomTag() string
}

type customCapStore struct {
	*stubStore
	tag string
}

func (c *customCapStore) CustomTag() string { return c.tag }

type persisterOnlyStub struct {
	persisted []object.Object
	tag       string
}

func (p *persisterOnlyStub) Persist(_ context.Context, objs ...object.Object) error {
	p.persisted = append(p.persisted, objs...)
	return nil
}

func (p *persisterOnlyStub) CustomTag() string { return p.tag }

type stubFullStore struct {
	*stubStore
	shallowPersisted  []object.Object
	promisorPersisted []object.Object
}

func (s *stubFullStore) ShallowBoundary(context.Context) ([]object.ID, error) { return nil, nil }
func (s *stubFullStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if opts.Persist != nil {
		if err := opts.Persist(ctx, s); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	s.shallowPersisted = append(s.shallowPersisted, opts.Objects...)
	return shallow.ChangeResult{}, nil
}
func (s *stubFullStore) PromisorObjects(context.Context) ([]object.ID, error) { return nil, nil }
func (s *stubFullStore) PromisedIDs(context.Context) ([]object.ID, error)     { return nil, nil }
func (s *stubFullStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	s.promisorPersisted = append(s.promisorPersisted, objs...)
	return s.Persist(ctx, objs...)
}

type storeWithoutDeleter struct {
	s *stubStore
}

func (w *storeWithoutDeleter) Format() object.Format { return w.s.Format() }
func (w *storeWithoutDeleter) Has(ctx context.Context, id object.ID) (bool, error) {
	return w.s.Has(ctx, id)
}
func (w *storeWithoutDeleter) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return w.s.Object(ctx, id)
}
func (w *storeWithoutDeleter) ResolvePrefix(ctx context.Context, p string) (object.ID, error) {
	return w.s.ResolvePrefix(ctx, p)
}
func (w *storeWithoutDeleter) Each(ctx context.Context, fn func(object.ID) error) error {
	return w.s.Each(ctx, fn)
}
func (w *storeWithoutDeleter) Persist(ctx context.Context, objs ...object.Object) error {
	return w.s.Persist(ctx, objs...)
}
