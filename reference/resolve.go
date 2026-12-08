package reference

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"slices"
)

// Resolution describes the terminal state of [Resolve].
type Resolution struct {
	Name   Name
	ID     object.ID
	Unborn bool
	Chain  []Name
}

// ResolveOptions configures [ResolveWithOptions].
type ResolveOptions struct {
	// MaxSymrefDepth bounds the number of symbolic hops followed by
	// [ResolveWithOptions]. A zero or negative limit means unbounded hops with
	// exact cycle detection.
	MaxSymrefDepth int
	// Validator overrides store-bound name validation during resolution when
	// non-nil. Use [AllowAllValidator] to suppress store-bound policy validation
	// while enforcing wire-framing invariants.
	Validator Validator
}

type allowAllValidator struct{}

func (allowAllValidator) Validate(context.Context, ValidationRequest) error { return nil }

// AllowAllValidator returns a [Validator] that admits all wire-framed reference
// names, targets, and values without delegating to store-bound policy validators.
func AllowAllValidator() Validator { return allowAllValidator{} }

// DefaultResolveOptions returns standard [ResolveOptions] inheriting
// [ValidatorOf](r) with unbounded cycle-checked symbolic depth.
func DefaultResolveOptions() ResolveOptions {
	return ResolveOptions{}
}

// ValidateName checks wire-framing invariants ([NewName]) and, when v is
// non-nil, evaluates v.Validate for op.
func ValidateName(ctx context.Context, op ValidationOp, name Name, v Validator) error {
	if _, err := NewName(name.String()); err != nil {
		return err
	}
	if v != nil {
		return v.Validate(ctx, ValidationRequest{
			Op:           op,
			OriginalName: name,
		})
	}
	return nil
}

type excludeValidator struct {
	base       Validator
	isExcluded func(Name) bool
}

// NewExcludeValidator wraps base (or wire-only admission when base is nil) so
// mutations targeting names matched by isExcluded fail with [*InvalidNameError],
// while preserving base's profile name, NoDeref expectation mode, scan
// membership filter, metadata classification, lookup domain, and stored
// symbolic-target domain.
func NewExcludeValidator(base Validator, isExcluded func(Name) bool) Validator {
	base = NormalizeValidator(base)
	if isExcluded == nil {
		return base
	}
	return &excludeValidator{base: base, isExcluded: isExcluded}
}

func (v *excludeValidator) ProfileName() string {
	if pr, ok := v.base.(ValidationProfileReporter); ok {
		return pr.ProfileName()
	}
	return ""
}

func (v *excludeValidator) CompareResolvedOnNoDeref() bool {
	if nr, ok := v.base.(NoDerefResolvedExpectationer); ok {
		return nr.CompareResolvedOnNoDeref()
	}
	return false
}

func (v *excludeValidator) IncludeInScan(raw string) bool {
	return IncludeInScan(v.base, raw)
}

func (v *excludeValidator) IsNonReferenceMetadata(raw string) bool {
	return IsNonReferenceMetadata(v.base, raw)
}

func (v *excludeValidator) AdmitsNonMemberOperands() bool {
	return AdmitsNonMemberOperands(v.base)
}

func (v *excludeValidator) Validate(ctx context.Context, req ValidationRequest) error {
	if v.base != nil {
		if err := v.base.Validate(ctx, req); err != nil {
			return err
		}
	} else {
		switch req.Op {
		case ValidateOpLookup, ValidateOpHistory:
			if _, err := NewName(req.OriginalName.String()); err != nil {
				return err
			}
		case ValidateOpStoredTarget:
			if _, err := NewName(req.StoredTarget); err != nil {
				return err
			}
		case ValidateOpUpdateOperand:
			if _, err := NewName(req.OriginalName.String()); err != nil {
				return err
			}
			if req.New.Kind() == UpdateSet && req.New.Value().IsSymbolic() {
				if _, err := NewName(req.New.Value().Target().String()); err != nil {
					return &InvalidNewValueError{
						Name:   req.OriginalName,
						Value:  req.New.Value(),
						Reason: "symbolic target fails wire framing",
					}
				}
			}
		case ValidateOpUpdateTarget:
			if !req.TargetName.IsZero() {
				if _, err := NewName(req.TargetName.String()); err != nil {
					return err
				}
			}
		}
	}
	switch req.Op {
	case ValidateOpUpdateOperand, ValidateOpHistory:
		if v.isExcluded(req.OriginalName) {
			return &InvalidNameError{Name: req.OriginalName.String(), Reason: "reference name excluded from store view"}
		}
	case ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() && v.isExcluded(req.TargetName) {
			return &InvalidNameError{Name: req.TargetName.String(), Reason: "reference name excluded from store view"}
		}
	}
	return nil
}

// Resolve follows symbolic references starting at name using exact cycle
// detection (visited set) and [DefaultResolveOptions], returning either the
// final Direct ID and its holding reference Name, or the final target Name with
// Unborn=true when a symbolic chain ends at an absent reference.
func Resolve(ctx context.Context, r Reader, name Name) (Resolution, error) {
	return ResolveWithOptions(ctx, r, name, ResolveOptions{})
}

// ResolveWithOptions follows symbolic references starting at name under opts.
func ResolveWithOptions(ctx context.Context, r Reader, name Name, opts ResolveOptions) (Resolution, error) {
	if ctx == nil {
		panic("reference: nil context.Context in Resolve is misuse")
	}
	if r == nil {
		panic("reference: nil Reader in Resolve is misuse")
	}
	if _, err := NewName(name.String()); err != nil {
		return Resolution{}, err
	}
	normVal := NormalizeValidator(opts.Validator)
	val := normVal
	lookupReader := r
	if val == nil {
		val = ValidatorOf(r)
	} else {
		lookupReader = unbindReaderValidator(r)
	}
	if err := ValidateName(ctx, ValidateOpLookup, name, val); err != nil {
		return Resolution{}, err
	}
	if err := checkContext(ctx); err != nil {
		return Resolution{}, err
	}

	visited := map[string]struct{}{name.String(): {}}
	chain := []Name{name}
	cur := name
	steps := 0

	for {
		v, err := lookupReader.Lookup(ctx, cur)
		if err != nil {
			if errors.Is(err, ErrNotExist) {
				if steps == 0 {
					return Resolution{}, err
				}
				return Resolution{Name: cur, Unborn: true, Chain: chain}, nil
			}
			return Resolution{}, err
		}
		if v.IsDirect() {
			return Resolution{Name: cur, ID: v.TargetID(), Chain: chain}, nil
		}
		next := v.Target()
		if err := ValidateStoredSymbolicTarget(ctx, cur, next.String(), val); err != nil {
			return Resolution{}, err
		}
		chain = append(chain, next)
		steps++
		if _, seen := visited[next.String()]; seen {
			return Resolution{}, &UnresolvableError{
				Start:   name,
				Chain:   slices.Clone(chain),
				IsCycle: true,
			}
		}
		if opts.MaxSymrefDepth > 0 && steps > opts.MaxSymrefDepth {
			return Resolution{}, &UnresolvableError{
				Start:    name,
				Chain:    slices.Clone(chain),
				HopLimit: opts.MaxSymrefDepth,
			}
		}
		if err := checkContext(ctx); err != nil {
			return Resolution{}, err
		}
		visited[next.String()] = struct{}{}
		cur = next
	}
}

func unbindReaderValidator(r Reader) Reader {
	target := unbindValidatorLayers(r, func(s Store) Reader { return s })
	_, hasBindable := UnwrapAs[ValidatorBindable](target)
	if ValidatorOf(target) != nil || !hasBindable {
		if rsp, ok := UnwrapAs[RawSourceProvider](target); ok {
			if raw := rsp.RawSource(); raw != nil {
				return raw
			}
		}
		if rvp, ok := UnwrapAs[RawViewProvider](target); ok {
			if raw := rvp.RawStore(); raw != nil {
				return raw
			}
		}
	}
	return target
}
