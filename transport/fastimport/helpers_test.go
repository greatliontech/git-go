package fastimport_test

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

type testMemObjectStore struct {
	mu     sync.RWMutex
	format object.Format
	objs   map[object.ID]object.Object
}

func newTestMemObjectStore(format object.Format) *testMemObjectStore {
	return &testMemObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *testMemObjectStore) Format() object.Format { return s.format }

func (s *testMemObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *testMemObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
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

func (s *testMemObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.objs {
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

func (s *testMemObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *testMemObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range objs {
		s.objs[o.ID()] = o
	}
	return nil
}

type testMemRefStore struct {
	mu      sync.RWMutex
	format  object.Format
	refs    map[reference.Name]reference.Value
	failErr error
}

func newTestMemRefStore(format object.Format) *testMemRefStore {
	return &testMemRefStore{
		format: format,
		refs:   make(map[reference.Name]reference.Value),
	}
}

func (r *testMemRefStore) Format() object.Format { return r.format }

func (r *testMemRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	r.mu.RLock()
	val, ok := r.refs[name]
	r.mu.RUnlock()
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return val, nil
}

func (r *testMemRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.RLock()
	names := make([]reference.Name, 0, len(r.refs))
	cp := maps.Clone(r.refs)
	for n := range cp {
		if prefix == "" || len(n.String()) >= len(prefix) && n.String()[:len(prefix)] == prefix {
			names = append(names, n)
		}
	}
	r.mu.RUnlock()
	slices.SortFunc(names, reference.Compare)
	for _, n := range names {
		if err := fn(reference.Ref{Name: n.String(), Value: cp[n]}); err != nil {
			return err
		}
	}
	return nil
}

func (r *testMemRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return reference.BatchResult{}, r.failErr
	}
	for _, u := range batch.Updates {
		cur, exists := r.refs[u.Name]
		switch u.Old.Kind() {
		case reference.ExpectAbsent:
			if exists {
				return reference.BatchResult{}, &reference.AlreadyExistsError{Name: u.Name}
			}
		case reference.ExpectDirect:
			if !exists || !cur.IsDirect() || cur.TargetID() != u.Old.ID() {
				return reference.BatchResult{}, &reference.WrongOldValueError{Name: u.Name}
			}
		case reference.ExpectSymbolic:
			if !exists || !cur.IsSymbolic() || cur.Target() != u.Old.Target() {
				return reference.BatchResult{}, &reference.WrongOldValueError{Name: u.Name}
			}
		}
	}
	outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
	for i, u := range batch.Updates {
		switch u.New.Kind() {
		case reference.UpdateDelete:
			delete(r.refs, u.Name)
		case reference.UpdateSet:
			r.refs[u.Name] = u.New.Value()
		}
		outcomes[i] = reference.UpdateOutcome{Applied: true}
	}
	return reference.BatchResult{Outcomes: outcomes}, nil
}

type testMemMarksAuthority struct {
	mu    sync.Mutex
	files map[string][]byte
}

func newTestMemMarksAuthority() *testMemMarksAuthority {
	return &testMemMarksAuthority{files: make(map[string][]byte)}
}

func (m *testMemMarksAuthority) key(name string, relative bool) string {
	if relative {
		return "info/fast-import/" + name
	}
	return name
}

func (m *testMemMarksAuthority) ReadMarks(_ context.Context, name string, relative bool, ignoreMissing bool) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[m.key(name, relative)]
	if !ok {
		return nil, false, nil
	}
	_ = ignoreMissing
	return slices.Clone(data), true, nil
}

func (m *testMemMarksAuthority) WriteMarks(_ context.Context, name string, relative bool, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[m.key(name, relative)] = slices.Clone(data)
	return nil
}
