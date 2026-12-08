package objpolicy

import (
	"context"
	"errors"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	_ "github.com/greatliontech/git-go/object/shallow"
)

const panicNilPersister = "objpolicy: nil Persister is misuse"

type emptyChecker struct{}

func (emptyChecker) Has(context.Context, object.ID) (bool, error) { return false, nil }

func checkObjFormatAndKind(obj object.Object, hasStoreFormat bool, storeFormat object.Format) error {
	if !obj.Format().Valid() {
		return &object.InvalidIDError{Format: obj.Format()}
	}
	if hasStoreFormat && obj.Format() != storeFormat {
		return &object.FormatMismatchError{Expected: storeFormat, Actual: obj.Format(), ID: obj.ID()}
	}
	return object.ValidateKind(obj.Kind())
}

func validateUnpersistedSubgraph(ctx context.Context, target any, checker object.Checker, opts Options, objs ...object.Object) error {
	if ctx == nil {
		panic("objpolicy: nil context.Context is misuse")
	}
	var storeFormat object.Format
	var hasStoreFormat bool
	if f, ok := object.UnwrapAs[object.Formatter](target); ok && f != nil {
		storeFormat, hasStoreFormat = f.Format(), true
	} else if f, ok := object.UnwrapAs[object.Formatter](checker); ok && f != nil {
		storeFormat, hasStoreFormat = f.Format(), true
	}
	if hasStoreFormat && !storeFormat.Valid() {
		return &object.InvalidIDError{Format: storeFormat}
	}
	rootSet := make(map[object.ID]struct{}, len(objs))
	for _, obj := range objs {
		if obj == nil {
			panic(panicNilObject)
		}
		if err := checkObjFormatAndKind(obj, hasStoreFormat, storeFormat); err != nil {
			return err
		}
		rootSet[obj.ID()] = struct{}{}
	}
	if err := ValidateSeverityPolicy(opts); err != nil {
		return err
	}
	if checker == nil {
		checker = emptyChecker{}
	}
	localCtx := promisor.WithoutFetch(ctx)
	return object.WalkUnpersisted(localCtx, checker, func(obj object.Object) error {
		if err := checkObjFormatAndKind(obj, hasStoreFormat, storeFormat); err != nil {
			return err
		}
		err := Validate(localCtx, obj, opts)
		if _, isRoot := rootSet[obj.ID()]; !isRoot && (errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised)) {
			if !object.HasInMemoryPayload(obj) {
				return nil
			}
		}
		return err
	}, objs...)
}

type checkedPersister struct {
	base    object.Persister
	checker object.Checker
	opts    Options
}

func (p *checkedPersister) Validator() object.Validator { return p.opts }
func (p *checkedPersister) UnwrapDecorator() any        { return p.base }

func (p *checkedPersister) UnwrapStore() object.Reader {
	if r, ok := p.base.(object.Reader); ok {
		return r
	}
	return object.UnwrapStore(p.base)
}

func (p *checkedPersister) InterceptedCapabilities() []any {
	var caps []any
	if st, ok := object.UnwrapAs[object.Store](p.base); ok {
		caps = append(caps, WrapStore(st, p.opts))
	}
	if ps, ok := object.UnwrapAs[promisor.Persister](p.base); ok {
		cp := &checkedPersisterPromisorStore{persister: p, base: ps}
		if pc, hasPC := object.UnwrapAs[promisor.Checker](p.base); hasPC {
			caps = append(caps, &checkedPersisterPromisorStoreWithChecker{
				checkedPersisterPromisorStore: *cp,
				pc:                            pc,
			})
		} else {
			caps = append(caps, cp)
		}
	}
	caps = append(caps, object.BuildPersisterValidatorCapabilities(p.base, p, p.checker, p.opts)...)
	return caps
}

func (p *checkedPersister) Persist(ctx context.Context, objs ...object.Object) error {
	if err := validateUnpersistedSubgraph(ctx, p.base, p.checker, p.opts, objs...); err != nil {
		return err
	}
	return p.base.Persist(ctx, objs...)
}

type checkedPersisterDel struct {
	checkedPersister
	del object.Deleter
}

func (p *checkedPersisterDel) Delete(ctx context.Context, ids ...object.ID) error {
	return p.del.Delete(ctx, ids...)
}

// WrapPersister decorates an [object.Persister] to validate unpersisted objects against opts.
func WrapPersister(base object.Persister, opts Options) object.Persister {
	if base == nil {
		panic(panicNilPersister)
	}
	checker, _ := object.UnwrapAs[object.Checker](base)
	return WrapPersisterWithChecker(base, checker, opts)
}

// WrapPersisterWithChecker decorates base using checker to prune already-held branches.
func WrapPersisterWithChecker(base object.Persister, checker object.Checker, opts Options) object.Persister {
	if base == nil {
		panic(panicNilPersister)
	}
	cp := checkedPersister{base: base, checker: checker, opts: opts}
	if del, ok := object.UnwrapAs[object.Deleter](base); ok {
		return &checkedPersisterDel{checkedPersister: cp, del: del}
	}
	return &cp
}

type checkedStoreBase struct {
	object.Store
	opts Options
}

func (s *checkedStoreBase) Validator() object.Validator { return s.opts }
func (s *checkedStoreBase) UnwrapStore() object.Reader  { return s.Store }

func (s *checkedStoreBase) InterceptedCapabilities() []any {
	var caps []any
	if ps, ok := object.UnwrapAs[promisor.Persister](s.Store); ok {
		cp := &checkedPromisorStore{store: s, base: ps}
		if pc, hasPC := object.UnwrapAs[promisor.Checker](s.Store); hasPC {
			caps = append(caps, &checkedPromisorStoreWithChecker{
				checkedPromisorStore: *cp,
				pc:                   pc,
			})
		} else {
			caps = append(caps, cp)
		}
	}
	caps = append(caps, object.BuildValidatorCapabilities(s.Store, s, s.opts)...)
	return caps
}

func (s *checkedStoreBase) Persist(ctx context.Context, objs ...object.Object) error {
	if err := validateUnpersistedSubgraph(ctx, s.Store, s.Store, s.opts, objs...); err != nil {
		return err
	}
	return s.Store.Persist(ctx, objs...)
}

type checkedPromisorStore struct {
	store *checkedStoreBase
	base  promisor.Persister
}

func (s *checkedPromisorStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return s.base.PromisorObjects(ctx)
}

func (s *checkedPromisorStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	return s.base.PromisedIDs(ctx)
}

func (s *checkedPromisorStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	if err := validateUnpersistedSubgraph(ctx, s.store.Store, s.store.Store, s.store.opts, objs...); err != nil {
		return err
	}
	return s.base.PersistPromisor(ctx, objs...)
}

type checkedPromisorStoreWithChecker struct {
	checkedPromisorStore
	pc promisor.Checker
}

func (s *checkedPromisorStoreWithChecker) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	return s.pc.IsPromised(ctx, id)
}

type checkedPersisterPromisorStore struct {
	persister *checkedPersister
	base      promisor.Persister
}

func (s *checkedPersisterPromisorStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return s.base.PromisorObjects(ctx)
}

func (s *checkedPersisterPromisorStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	return s.base.PromisedIDs(ctx)
}

func (s *checkedPersisterPromisorStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	if err := validateUnpersistedSubgraph(ctx, s.persister.base, s.persister.checker, s.persister.opts, objs...); err != nil {
		return err
	}
	return s.base.PersistPromisor(ctx, objs...)
}

type checkedPersisterPromisorStoreWithChecker struct {
	checkedPersisterPromisorStore
	pc promisor.Checker
}

func (s *checkedPersisterPromisorStoreWithChecker) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	return s.pc.IsPromised(ctx, id)
}

type checkedStoreDel struct {
	checkedStoreBase
	del object.Deleter
}

func (s *checkedStoreDel) Delete(ctx context.Context, ids ...object.ID) error {
	return s.del.Delete(ctx, ids...)
}

// WrapStore decorates an [object.Store] to validate unpersisted objects on Persist,
// ShallowStore.ChangeShallow, and PromisorStore.PersistPromisor while exposing
// UnwrapStore() and InterceptedCapabilities() for capability discovery via
// [object.UnwrapAs].
func WrapStore(base object.Store, opts Options) object.Store {
	if base == nil {
		panic(panicNilStore)
	}
	b := checkedStoreBase{Store: base, opts: opts}
	if del, ok := object.UnwrapAs[object.Deleter](base); ok {
		return &checkedStoreDel{checkedStoreBase: b, del: del}
	}
	return &b
}
