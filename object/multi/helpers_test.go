package multi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"

	"github.com/greatliontech/git-go/object"
)

type testMemEntry struct {
	kind object.Kind
	data []byte
}

type testMemStore struct {
	mu      sync.RWMutex
	format  object.Format
	objects map[object.ID]testMemEntry
}

var (
	_ object.Store   = (*testMemStore)(nil)
	_ object.Deleter = (*testMemStore)(nil)
)

func newTestMemStore(format object.Format) *testMemStore {
	return &testMemStore{
		format:  format,
		objects: make(map[object.ID]testMemEntry),
	}
}

func (s *testMemStore) Format() object.Format { return s.format }

func (s *testMemStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objects[id]
	s.mu.RUnlock()
	return ok, nil
}

type testMemContent struct {
	store *testMemStore
	id    object.ID
	data  []byte
}

func (c *testMemContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	c.store.mu.RLock()
	_, ok := c.store.objects[c.id]
	c.store.mu.RUnlock()
	if !ok {
		return 0, &object.StaleError{ID: c.id}
	}
	return uint64(len(c.data)), nil
}

func (c *testMemContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	c.store.mu.RLock()
	_, ok := c.store.objects[c.id]
	c.store.mu.RUnlock()
	if !ok {
		return nil, &object.StaleError{ID: c.id}
	}
	return &testMemStream{store: c.store, id: c.id, r: bytes.NewReader(c.data)}, nil
}

type testMemStream struct {
	store *testMemStore
	id    object.ID
	r     *bytes.Reader
}

func (s *testMemStream) Read(p []byte) (int, error) {
	s.store.mu.RLock()
	_, ok := s.store.objects[s.id]
	s.store.mu.RUnlock()
	if !ok {
		return 0, &object.StaleError{ID: s.id}
	}
	return s.r.Read(p)
}

func (s *testMemStream) Close() error { return nil }

func (s *testMemStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	rec, ok := s.objects[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.NewLazyObject(id, rec.kind, &testMemContent{store: s, id: id, data: rec.data}, s)
}

func (s *testMemStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.objects {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	s.mu.RUnlock()
	object.SortIDs(matches)
	if len(matches) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matches) > 1 {
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
	return matches[0], nil
}

func (s *testMemStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("multi: nil Each callback is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objects))
	for id := range s.objects {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *testMemStore) Persist(ctx context.Context, objs ...object.Object) error {
	rootSet := make(map[object.ID]bool, len(objs))
	for _, obj := range objs {
		if obj == nil {
			panic("multi: nil Object in Persist is misuse")
		}
		rootSet[obj.ID()] = true
	}
	batch, err := object.CollectPersistBatch(ctx, s.format, s, func(ctx context.Context, obj object.Object) error {
		vc := object.NewVerifyingContent(s.format, obj.Kind(), obj.ID(), obj)
		rc, oErr := vc.Open(ctx)
		if oErr != nil {
			if rootSet[obj.ID()] || !errors.Is(oErr, object.ErrNotFound) {
				return object.AttachSourceErrorID(obj.ID(), oErr)
			}
			return nil
		}
		rData, rErr := io.ReadAll(rc)
		cErr := rc.Close()
		if err := errors.Join(rErr, cErr); err != nil {
			return object.AttachSourceErrorID(obj.ID(), err)
		}
		s.mu.RLock()
		held, ok := s.objects[obj.ID()]
		s.mu.RUnlock()
		if ok && (held.kind != obj.Kind() || !bytes.Equal(held.data, rData)) {
			return &object.IDCollisionError{ID: obj.ID(), ExpectedKind: held.kind, ActualKind: obj.Kind()}
		}
		return nil
	}, objs...)
	if err != nil || len(objs) == 0 {
		return err
	}
	for _, rec := range batch {
		id := rec.Object.ID()
		vc := object.NewVerifyingContent(s.format, rec.Kind, id, object.NewBytesContent(rec.Data))
		rc, oErr := vc.Open(ctx)
		if oErr != nil {
			return object.AttachSourceErrorID(id, oErr)
		}
		_, rErr := io.Copy(io.Discard, rc)
		cErr := rc.Close()
		if err := errors.Join(rErr, cErr); err != nil {
			return object.AttachSourceErrorID(id, err)
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range batch {
		id := rec.Object.ID()
		if held, ok := s.objects[id]; ok {
			if held.kind != rec.Kind || !bytes.Equal(held.data, rec.Data) {
				return &object.IDCollisionError{ID: id, ExpectedKind: held.kind, ActualKind: rec.Kind}
			}
			continue
		}
		s.objects[id] = testMemEntry{kind: rec.Kind, data: rec.Data}
	}
	return nil
}

func (s *testMemStore) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if err := object.AdmitLookup(ctx, s.format, id); err != nil {
			return err
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	for _, id := range ids {
		delete(s.objects, id)
	}
	s.mu.Unlock()
	return nil
}

type cancelOnReadTier struct {
	*testMemStore
}

func (t *cancelOnReadTier) Has(_ context.Context, _ object.ID) (bool, error) {
	return false, context.Canceled
}

func (t *cancelOnReadTier) Object(_ context.Context, _ object.ID) (object.Object, error) {
	return nil, context.Canceled
}

type faultyTier struct {
	*testMemStore
	corruptIDs map[object.ID]error
	eachErr    error
}

func (t *faultyTier) Has(ctx context.Context, id object.ID) (bool, error) {
	if err, ok := t.corruptIDs[id]; ok {
		return false, err
	}
	return t.testMemStore.Has(ctx, id)
}

func (t *faultyTier) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err, ok := t.corruptIDs[id]; ok {
		return nil, err
	}
	return t.testMemStore.Object(ctx, id)
}

func (t *faultyTier) Each(ctx context.Context, fn func(object.ID) error) error {
	if t.eachErr != nil {
		return t.eachErr
	}
	return t.testMemStore.Each(ctx, fn)
}

type nonDeletableStore struct {
	base object.Store
}

func (s nonDeletableStore) Format() object.Format { return s.base.Format() }
func (s nonDeletableStore) Has(ctx context.Context, id object.ID) (bool, error) {
	return s.base.Has(ctx, id)
}
func (s nonDeletableStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return s.base.Object(ctx, id)
}
func (s nonDeletableStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return s.base.ResolvePrefix(ctx, hexPrefix)
}
func (s nonDeletableStore) Each(ctx context.Context, fn func(object.ID) error) error {
	return s.base.Each(ctx, fn)
}
func (s nonDeletableStore) Persist(ctx context.Context, objs ...object.Object) error {
	return s.base.Persist(ctx, objs...)
}

func mustNewStore(primary object.Store, fallbacks ...ReadTier) *Store {
	s, err := NewStore(primary, fallbacks...)
	if err != nil {
		panic(err)
	}
	return s
}
