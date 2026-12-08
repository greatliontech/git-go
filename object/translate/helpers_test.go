package translate

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
)

func mustID(t testing.TB, format object.Format, seed byte) object.ID {
	t.Helper()
	raw := bytes.Repeat([]byte{seed}, format.RawSize())
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		t.Fatalf("IDFromRawBytes: %v", err)
	}
	return id
}

func makeRawTreeEntry(t testing.TB, modeChars, name string, id object.ID) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString(modeChars)
	buf.WriteByte(' ')
	buf.WriteString(name)
	buf.WriteByte(0)
	buf.Write(id.RawBytes())
	return buf.Bytes()
}

func testIdent() object.Identity {
	return object.Identity{
		Name:  "Alice Signer",
		Email: "alice@example.com",
		When: object.RecordedTime{
			Seconds:       1700000100,
			OffsetMinutes: 0,
		},
	}
}

type rawEntry struct {
	kind object.Kind
	data []byte
}

// fakeMemStore is a minimal in-package object.Store + ShallowStore +
// PromisorStore + promisor.EvidenceProvider for testing object/translate
// with zero dependency on stores/*.
type fakeMemStore struct {
	mu                 sync.RWMutex
	format             object.Format
	objs               map[object.ID]rawEntry
	promised           map[object.ID]bool
	promisorHeld       []object.ID
	shallow            []object.ID
	promisorConfigured bool
	promisorEvidence   string
	persistErr         error
}

func newFakeMemStore(format object.Format) *fakeMemStore {
	return &fakeMemStore{
		format:   format,
		objs:     make(map[object.ID]rawEntry),
		promised: make(map[object.ID]bool),
	}
}

func (s *fakeMemStore) Format() object.Format { return s.format }

func (s *fakeMemStore) putRaw(id object.ID, kind object.Kind, data []byte) {
	s.mu.Lock()
	s.objs[id] = rawEntry{kind: kind, data: bytes.Clone(data)}
	s.mu.Unlock()
}

func (s *fakeMemStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if id.IsSet() && id.Format() != s.format {
		return false, &object.FormatMismatchError{Expected: s.format, Actual: id.Format(), ID: id}
	}
	if !id.IsSet() || id.IsNull() {
		return false, &object.InvalidLookupArgumentError{ID: id}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *fakeMemStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if id.IsSet() && id.Format() != s.format {
		return nil, &object.FormatMismatchError{Expected: s.format, Actual: id.Format(), ID: id}
	}
	if !id.IsSet() || id.IsNull() {
		return nil, &object.InvalidLookupArgumentError{ID: id}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	e, ok := s.objs[id]
	prom := s.promised[id]
	s.mu.RUnlock()
	if !ok {
		if prom {
			return nil, &promisor.PromisedError{ID: id}
		}
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.NewLazyObject(id, e.kind, object.NewBytesContent(e.data), s)
}

func (s *fakeMemStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if err := object.AdmitPrefix(ctx, s.format, hexPrefix); err != nil {
		return object.ID{}, err
	}
	if len(hexPrefix) < 4 {
		return object.ID{}, &object.InvalidPrefixError{Format: s.format, Prefix: hexPrefix}
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.objs {
		if object.MatchesPrefix(id, hexPrefix) {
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

func (s *fakeMemStore) Each(ctx context.Context, fn func(object.ID) error) error {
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

func (s *fakeMemStore) Persist(ctx context.Context, objs ...object.Object) error {
	s.mu.RLock()
	pErr := s.persistErr
	s.mu.RUnlock()
	if pErr != nil {
		return pErr
	}
	return object.WalkObjectGraph(
		ctx,
		s,
		func(unpersisted object.Object) error {
			data, err := object.ReadAll(ctx, unpersisted)
			if err != nil {
				return err
			}
			s.putRaw(unpersisted.ID(), unpersisted.Kind(), data)
			return nil
		},
		nil,
		objs...,
	)
}

func (s *fakeMemStore) Delete(_ context.Context, ids ...object.ID) error {
	s.mu.Lock()
	for _, id := range ids {
		delete(s.objs, id)
	}
	s.mu.Unlock()
	return nil
}

func (s *fakeMemStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.shallow), nil
}

func (s *fakeMemStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := shallow.AdmitBoundaryInputs(ctx, s.format, opts.Expected, opts.Replacement); err != nil {
		return shallow.ChangeResult{}, err
	}
	if len(opts.Objects) > 0 {
		if err := s.Persist(ctx, opts.Objects...); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	if opts.Persist != nil {
		if err := opts.Persist(ctx, s); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	s.mu.Lock()
	prev := slices.Clone(s.shallow)
	s.shallow = slices.Clone(opts.Replacement)
	s.mu.Unlock()
	return shallow.ChangeResult{
		Previous: prev,
		Boundary: slices.Clone(opts.Replacement),
	}, nil
}

func (s *fakeMemStore) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if id.IsSet() && id.Format() != s.format {
		return object.ID{}, false, &object.FormatMismatchError{Expected: s.format, Actual: id.Format(), ID: id}
	}
	if !id.IsSet() || id.IsNull() {
		return object.ID{}, false, &object.InvalidLookupArgumentError{ID: id}
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.promised[id] {
		return id, true, nil
	}
	if slices.Contains(s.promisorHeld, id) {
		return id, true, nil
	}
	return object.ID{}, false, nil
}

func (s *fakeMemStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.promisorHeld), nil
}

func (s *fakeMemStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []object.ID
	for id, v := range s.promised {
		if v {
			out = append(out, id)
		}
	}
	object.SortIDs(out)
	return out, nil
}

func (s *fakeMemStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	if err := s.Persist(ctx, objs...); err != nil {
		return err
	}
	s.mu.Lock()
	for _, o := range objs {
		s.promisorHeld = append(s.promisorHeld, o.ID())
	}
	s.mu.Unlock()
	return nil
}

func (s *fakeMemStore) HasPromisorEvidence(_ context.Context) (string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.promisorEvidence != "" {
		return s.promisorEvidence, true, nil
	}
	return "", false, nil
}

// plainFakeStore implements ONLY the 6 core methods of object.Store without
// Deleter, ShallowStore/ShallowSource, or PromisorStore/PromisorSource/PromisorChecker.
type plainFakeStore struct {
	inner *fakeMemStore
}

func newPlainFakeStore(format object.Format) *plainFakeStore {
	return &plainFakeStore{inner: newFakeMemStore(format)}
}

func (p *plainFakeStore) Format() object.Format { return p.inner.Format() }
func (p *plainFakeStore) Has(ctx context.Context, id object.ID) (bool, error) {
	return p.inner.Has(ctx, id)
}
func (p *plainFakeStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.inner.Object(ctx, id)
}
func (p *plainFakeStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return p.inner.ResolvePrefix(ctx, hexPrefix)
}
func (p *plainFakeStore) Each(ctx context.Context, fn func(object.ID) error) error {
	return p.inner.Each(ctx, fn)
}
func (p *plainFakeStore) Persist(ctx context.Context, objs ...object.Object) error {
	return p.inner.Persist(ctx, objs...)
}
