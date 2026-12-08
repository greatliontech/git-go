package index

import (
	"context"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func mustID(t testing.TB, format object.Format, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%v, %q): %v", format, hexStr, err)
	}
	return id
}

type memObjectStore struct {
	format object.Format
	mu     sync.RWMutex
	objs   map[object.ID]object.Object
}

func newMemObjectStore(format object.Format) *memObjectStore {
	return &memObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *memObjectStore) Format() object.Format {
	return s.format
}

func (s *memObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.objs[id]
	return ok, nil
}

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *memObjectStore) Persist(ctx context.Context, roots ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, roots...)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range batch {
		s.objs[entry.Object.ID()] = object.BindReader(entry.Object, s)
	}
	return nil
}

func (s *memObjectStore) mustPersistBlob(t testing.TB, content string) object.Blob {
	t.Helper()
	ctx := context.Background()
	b, err := object.NewBlob(ctx, s.format, object.NewStringContent(content))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	if err := s.Persist(ctx, b); err != nil {
		t.Fatalf("Persist(blob): %v", err)
	}
	return b
}
