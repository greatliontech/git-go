// Package objmem provides an in-memory realization of [object.Store] and
// [object.Deleter].
//
// Read streams returned from [Store] wrap stored payload bytes in
// [object.NewCheckedContentStream] rather than returning bare [bytes.Reader]
// handles so declared-length framing, context cancellation, and post-close read
// behavior match disk-backed object stores identically. Callers constructing a
// quarantined object/multi StagingOverlay can supply [*Store] directly as the
// staging store.
package objmem

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/greatliontech/git-go/object"
)

// Options configures an in-memory [Store].
type Options struct {
	VerifyDuplicates bool
	// MinPrefixHexLen optionally enforces a minimum hexadecimal prefix length
	// for ResolvePrefix (for example, 4 for vanilla Git policy). Zero allows any
	// non-empty hexadecimal prefix up to format.HexSize().
	MinPrefixHexLen int
}

// DefaultOptions returns standard [Options] with duplicate payload verification
// enabled (`VerifyDuplicates: true`).
func DefaultOptions() Options {
	return Options{VerifyDuplicates: true}
}

type storedObject struct {
	kind object.Kind
	data []byte
}

// Store is a concurrency-safe in-memory [object.Store] and [object.Deleter].
type Store struct {
	mu               sync.RWMutex
	format           object.Format
	verifyDuplicates bool
	minPrefixHexLen  int
	objects          map[object.ID]storedObject
}

var (
	_ object.Store            = (*Store)(nil)
	_ object.Deleter          = (*Store)(nil)
	_ object.StoredSizeReader = (*Store)(nil)
)

// New creates an in-memory [Store] for format with opts.
func New(format object.Format, opts Options) (*Store, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if opts.MinPrefixHexLen < 0 || opts.MinPrefixHexLen > format.HexSize() {
		return nil, &object.InvalidPrefixError{
			Format: format,
			Prefix: fmt.Sprintf("min=%d", opts.MinPrefixHexLen),
		}
	}
	return &Store{
		format:           format,
		verifyDuplicates: opts.VerifyDuplicates,
		minPrefixHexLen:  opts.MinPrefixHexLen,
		objects:          make(map[object.ID]storedObject),
	}, nil
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("objmem: nil context.Context is misuse")
	}
	return ctx.Err()
}

// Format returns the hash algorithm configured for this store.
func (s *Store) Format() object.Format { return s.format }

// Has reports whether id is held by the store.
func (s *Store) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objects[id]
	s.mu.RUnlock()
	return ok, nil
}

// StoredSize returns 0 for an in-memory object held by s, or
// [*object.MissingObjectError] when id is absent.
func (s *Store) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return 0, err
	}
	s.mu.RLock()
	_, ok := s.objects[id]
	s.mu.RUnlock()
	if !ok {
		return 0, &object.MissingObjectError{ID: id}
	}
	return 0, nil
}

// Object returns a lazy [object.Object] view for id when held by the store.
func (s *Store) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	rec, ok := s.objects[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.NewLazyObject(id, rec.kind, &memContent{store: s, id: id, kind: rec.kind, size: uint64(len(rec.data))}, s)
}

type memContent struct {
	store *Store
	id    object.ID
	kind  object.Kind
	size  uint64
}

func (c *memContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	c.store.mu.RLock()
	rec, ok := c.store.objects[c.id]
	c.store.mu.RUnlock()
	if !ok {
		return 0, &object.MissingObjectError{ID: c.id}
	}
	return uint64(len(rec.data)), nil
}

func (c *memContent) Open(ctx context.Context) (io.ReadCloser, error) {
	sz, err := c.Size(ctx)
	if err != nil {
		return nil, err
	}
	return object.NewCheckedContentStream(ctx, c.id, sz, &memStream{store: c.store, id: c.id}), nil
}

type memStream struct {
	store  *Store
	id     object.ID
	offset uint64
}

func (r *memStream) Read(p []byte) (int, error) {
	r.store.mu.RLock()
	rec, ok := r.store.objects[r.id]
	r.store.mu.RUnlock()
	if !ok {
		return 0, &object.StaleError{ID: r.id}
	}
	if r.offset >= uint64(len(rec.data)) {
		return 0, io.EOF
	}
	n := copy(p, rec.data[r.offset:])
	r.offset += uint64(n)
	return n, nil
}

func (r *memStream) Close() error { return nil }

// ResolvePrefix resolves an abbreviated hexadecimal prefix to a unique held ID.
func (s *Store) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, s.minPrefixHexLen, hexPrefix)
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

// Each enumerates all held object IDs in canonical sorted order.
func (s *Store) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("objmem: nil Each callback is misuse")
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

// Persist writes objs and any unpersisted child objects they reference into the store bottom-up.
func (s *Store) Persist(ctx context.Context, objs ...object.Object) error {
	rootSet := make(map[object.ID]bool, len(objs))
	for _, obj := range objs {
		if obj == nil {
			panic("objmem: nil Object in Persist is misuse")
		}
		rootSet[obj.ID()] = true
	}
	mustBeHeld := make(map[object.ID]object.Kind)
	batch, err := object.CollectPersistBatch(ctx, s.format, s, func(ctx context.Context, obj object.Object) error {
		var data []byte
		hasData := false
		boundSelf := !rootSet[obj.ID()] && !object.HasInMemoryPayload(obj) && object.HasAuthoritativeReader(obj, func(cur object.Reader) bool {
			br, ok := cur.(*Store)
			return ok && br == s
		})
		if s.verifyDuplicates && !boundSelf {
			var rErr error
			if data, rErr = object.ReadAll(ctx, obj); rErr != nil {
				if rootSet[obj.ID()] || !errors.Is(rErr, object.ErrNotFound) {
					return rErr
				}
			} else {
				hasData = true
			}
		}
		s.mu.RLock()
		held, ok := s.objects[obj.ID()]
		s.mu.RUnlock()
		if ok {
			if held.kind != obj.Kind() {
				if rootSet[obj.ID()] || hasData {
					return &object.IDCollisionError{ID: obj.ID(), ExpectedKind: held.kind, ActualKind: obj.Kind()}
				}
				return &object.UnexpectedObjectTypeError{ID: obj.ID(), Expected: obj.Kind(), Actual: held.kind}
			}
			if hasData && s.verifyDuplicates && !bytes.Equal(held.data, data) {
				return &object.IDCollisionError{ID: obj.ID(), ExpectedKind: held.kind, ActualKind: obj.Kind()}
			}
		}
		if hasData {
			computedID, hErr := object.HashObject(ctx, s.format, obj.Kind(), int64(len(data)), bytes.NewReader(data))
			if hErr != nil {
				return object.AttachSourceErrorID(obj.ID(), hErr)
			}
			if computedID != obj.ID() {
				return &object.CorruptError{ID: obj.ID(), Detail: "persisted object digest mismatch"}
			}
		}
		mustBeHeld[obj.ID()] = obj.Kind()
		return nil
	}, objs...)
	if err != nil || len(objs) == 0 {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, wantKind := range mustBeHeld {
		held, ok := s.objects[id]
		if !ok {
			return &object.MissingObjectError{ID: id}
		}
		if held.kind != wantKind {
			return &object.IDCollisionError{ID: id, ExpectedKind: held.kind, ActualKind: wantKind}
		}
	}
	for _, rec := range batch {
		id := rec.Object.ID()
		if held, ok := s.objects[id]; ok {
			if held.kind != rec.Kind || (s.verifyDuplicates && !bytes.Equal(held.data, rec.Data)) {
				return &object.IDCollisionError{ID: id, ExpectedKind: held.kind, ActualKind: rec.Kind}
			}
			continue
		}
		s.objects[id] = storedObject{kind: rec.Kind, data: rec.Data}
	}
	return nil
}

// Delete removes the specified object IDs from the store. Absent IDs are ignored idempotently.
func (s *Store) Delete(ctx context.Context, ids ...object.ID) error {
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
