package shallow

import (
	"context"

	"github.com/greatliontech/git-go/object"
)

func init() {
	object.RegisterValidatorCapabilities(func(base, wrapped object.Store, v object.Validator) []any {
		ss, ok := object.UnwrapAs[Store](base)
		if !ok {
			return nil
		}
		return []any{&validatedShallowStore{
			ss:      ss,
			target:  base,
			checker: base,
			wrapped: wrapped,
			v:       v,
		}}
	})
	object.RegisterPersisterValidatorCapabilities(func(base, wrapped object.Persister, checker object.Checker, v object.Validator) []any {
		ss, ok := object.UnwrapAs[Store](base)
		if !ok {
			return nil
		}
		return []any{&validatedShallowStore{
			ss:      ss,
			target:  base,
			checker: checker,
			wrapped: wrapped,
			v:       v,
		}}
	})
}

type validatedShallowStore struct {
	ss      Store
	target  any
	checker object.Checker
	wrapped object.Persister
	v       object.Validator
}

func (s *validatedShallowStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("shallow: nil context.Context in ShallowBoundary is misuse")
	}
	return s.ss.ShallowBoundary(ctx)
}

func (s *validatedShallowStore) ChangeShallow(ctx context.Context, opts ChangeOptions) (ChangeResult, error) {
	if ctx == nil {
		panic("shallow: nil context.Context in ChangeShallow is misuse")
	}
	var format object.Format
	if f, ok := object.UnwrapAs[object.Formatter](s.target); ok && f != nil {
		format = f.Format()
	} else if f, ok := object.UnwrapAs[object.Formatter](s.checker); ok && f != nil {
		format = f.Format()
	}
	if format.Valid() {
		if err := AdmitChangeOptions(ctx, format, opts); err != nil {
			return ChangeResult{}, err
		}
	}
	if len(opts.Objects) > 0 {
		if err := object.ValidatePersistBatch(ctx, format, s.checker, s.v, opts.Objects...); err != nil {
			return ChangeResult{}, err
		}
	}
	if opts.Persist != nil {
		origPersist := opts.Persist
		opts.Persist = func(pCtx context.Context, dst object.Persister) error {
			if dst == nil {
				if s.wrapped != nil {
					return origPersist(pCtx, s.wrapped)
				}
				return origPersist(pCtx, nil)
			}
			return origPersist(pCtx, object.WrapPersisterValidatorWithContext(dst, format, s.checker, s.v))
		}
	}
	return s.ss.ChangeShallow(ctx, opts)
}
