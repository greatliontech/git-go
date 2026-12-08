package shallow_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

type memShallowValidationStore struct {
	mu       sync.Mutex
	format   object.Format
	objs     map[object.ID]object.Object
	boundary []object.ID
}

func newMemShallowValidationStore(format object.Format) *memShallowValidationStore {
	return &memShallowValidationStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *memShallowValidationStore) Format() object.Format { return s.format }

func (s *memShallowValidationStore) Has(_ context.Context, id object.ID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objs[id]
	return ok, nil
}

func (s *memShallowValidationStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

func (s *memShallowValidationStore) ResolvePrefix(_ context.Context, _ string) (object.ID, error) {
	return object.ID{}, &object.MissingObjectError{}
}

func (s *memShallowValidationStore) Each(_ context.Context, fn func(object.ID) error) error {
	s.mu.Lock()
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *memShallowValidationStore) Persist(_ context.Context, objs ...object.Object) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range objs {
		s.objs[o.ID()] = o
	}
	return nil
}

func (s *memShallowValidationStore) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.boundary), nil
}

func (s *memShallowValidationStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := shallow.AdmitChangeOptions(ctx, s.format, opts); err != nil {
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
	defer s.mu.Unlock()
	prev := slices.Clone(s.boundary)
	s.boundary = object.NormalizeIDSet(opts.Replacement)
	return shallow.ChangeResult{Previous: prev, Boundary: slices.Clone(s.boundary)}, nil
}

type persisterShallowAdapter struct {
	base *memShallowValidationStore
}

func (p persisterShallowAdapter) Format() object.Format { return p.base.Format() }
func (p persisterShallowAdapter) Persist(ctx context.Context, objs ...object.Object) error {
	return p.base.Persist(ctx, objs...)
}
func (p persisterShallowAdapter) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return p.base.ShallowBoundary(ctx)
}
func (p persisterShallowAdapter) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	return p.base.ChangeShallow(ctx, opts)
}

type plainShallowPersister struct {
	base *memShallowValidationStore
}

func (p plainShallowPersister) Persist(ctx context.Context, objs ...object.Object) error {
	return p.base.Persist(ctx, objs...)
}

type plainDstShallowStore struct {
	*memShallowValidationStore
}

func (s plainDstShallowStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := shallow.AdmitChangeOptions(ctx, s.format, opts); err != nil {
		return shallow.ChangeResult{}, err
	}
	if opts.Persist != nil {
		if err := opts.Persist(ctx, plainShallowPersister{base: s.memShallowValidationStore}); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	return shallow.ChangeResult{Boundary: object.NormalizeIDSet(opts.Replacement)}, nil
}

func TestWrapValidatorInterceptsShallowStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rejectSentinel := errors.New("rejected shallow object")
	v := object.ValidatorFunc(func(vCtx context.Context, obj object.Object) error {
		raw, err := object.ReadAll(vCtx, obj)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), "FORBIDDEN") {
			return rejectSentinel
		}
		return nil
	})

	base := newMemShallowValidationStore(object.SHA1)
	wrapped := object.WrapValidator(base, v)

	ss, ok := object.UnwrapAs[shallow.Store](wrapped)
	if !ok {
		t.Fatal("expected UnwrapAs[shallow.Store](WrapValidator(base, v)) == true")
	}

	goodCommit := mustCommit(t, ctx, object.SHA1, "good shallow commit")
	badCommit := mustCommit(t, ctx, object.SHA1, "FORBIDDEN shallow commit")

	if _, err := ss.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{badCommit.ID()},
		Objects:     []object.Object{badCommit},
	}); !errors.Is(err, rejectSentinel) {
		t.Fatalf("ChangeShallow(Objects=badCommit) = %v, want rejectSentinel", err)
	}
	if _, err := ss.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{badCommit.ID()},
		Persist: func(pCtx context.Context, dst object.Persister) error {
			return dst.Persist(pCtx, badCommit)
		},
	}); !errors.Is(err, rejectSentinel) {
		t.Fatalf("ChangeShallow(Persist=badCommit) = %v, want rejectSentinel", err)
	}
	if bounds, err := ss.ShallowBoundary(ctx); err != nil || len(bounds) != 0 {
		t.Fatalf("expected empty boundary after rejected ChangeShallow, got (%v, %v)", bounds, err)
	}

	if _, err := ss.ChangeShallow(ctx, shallow.ChangeOptions{
		Replacement: []object.ID{goodCommit.ID()},
		Objects:     []object.Object{goodCommit},
	}); err != nil {
		t.Fatalf("ChangeShallow(goodCommit) failed: %v", err)
	}
	if bounds, err := ss.ShallowBoundary(ctx); err != nil || !slices.Equal(bounds, []object.ID{goodCommit.ID()}) {
		t.Fatalf("ShallowBoundary = (%v, %v), want [%s]", bounds, err, goodCommit.ID())
	}

	// Non-Store Persister wrapped via WrapPersisterValidator also intercepts ShallowStore.
	baseP := newMemShallowValidationStore(object.SHA1)
	wrappedP := object.WrapPersisterValidator(persisterShallowAdapter{base: baseP}, v)
	ssP, ok := object.UnwrapAs[shallow.Store](wrappedP)
	if !ok {
		t.Fatal("expected UnwrapAs[shallow.Store](WrapPersisterValidator) == true")
	}
	if _, err := ssP.ChangeShallow(ctx, shallow.ChangeOptions{
		Objects: []object.Object{badCommit},
	}); !errors.Is(err, rejectSentinel) {
		t.Fatalf("WrapPersisterValidator ChangeShallow(badCommit) = %v, want rejectSentinel", err)
	}

	// Plain Persister passed by ChangeShallow into opts.Persist preserves store Format() and held-subgraph pruning!
	var seenIDs []object.ID
	countingV := object.ValidatorFunc(func(_ context.Context, obj object.Object) error {
		seenIDs = append(seenIDs, obj.ID())
		return nil
	})
	plainBase := newMemShallowValidationStore(object.SHA1)
	_ = plainBase.Persist(ctx, goodCommit)
	wrappedPlainDst := object.WrapValidator(plainDstShallowStore{memShallowValidationStore: plainBase}, countingV)
	ssPlain, ok := object.UnwrapAs[shallow.Store](wrappedPlainDst)
	if !ok {
		t.Fatal("expected ShallowStore on wrappedPlainDst")
	}
	wrongFmtBlob, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("sha256"))
	if _, err := ssPlain.ChangeShallow(ctx, shallow.ChangeOptions{
		Persist: func(pCtx context.Context, dst object.Persister) error {
			return dst.Persist(pCtx, wrongFmtBlob)
		},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("plain dst Persist(wrong format) = %v, want ErrFormatMismatch", err)
	}
	seenIDs = nil
	if _, err := ssPlain.ChangeShallow(ctx, shallow.ChangeOptions{
		Persist: func(pCtx context.Context, dst object.Persister) error {
			return dst.Persist(pCtx, goodCommit)
		},
	}); err != nil {
		t.Fatalf("plain dst Persist(already-held goodCommit) = %v", err)
	}
	if len(seenIDs) != 0 {
		t.Fatalf("already-held object was re-validated %d times through plain dst, want 0", len(seenIDs))
	}
}
