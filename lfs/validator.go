package lfs

import (
	"context"
	"io"

	"github.com/greatliontech/git-go/object"
)

// ResolvablePointerValidatorOptions configures [NewResolvablePointerValidator]
// using plain scalar fields paired with narrow `lfs` presence or repository
// availability capabilities.
//
// Either `Presence` (for local repository/quarantine checks) or `Availability`
// + `Repo` (for repository-scoped server checks) must be supplied.
type ResolvablePointerValidatorOptions struct {
	Presence     PayloadPresence
	Availability AvailabilityReader
	Repo         RepositoryID
}

// DefaultResolvablePointerValidatorOptions returns zero-valued
// [ResolvablePointerValidatorOptions].
func DefaultResolvablePointerValidatorOptions() ResolvablePointerValidatorOptions {
	return ResolvablePointerValidatorOptions{}
}

// NewResolvablePointerValidator constructs an opt-in [object.Validator]
// composable via [object.WrapValidator] and [object.WrapPersisterValidator] on
// any object or quarantine store while leaving default object admission
// pointer-agnostic.
func NewResolvablePointerValidator(opts ResolvablePointerValidatorOptions) (object.Validator, error) {
	hasAvail := opts.Availability != nil
	pres := opts.Presence
	hasPres := pres != nil
	if fn, ok := pres.(PayloadPresenceFunc); ok && fn == nil {
		hasPres = false
		pres = nil
	}
	if !hasPres && hasAvail {
		if unwrappedPres, ok := UnwrapPayloadAs[PayloadPresence](opts.Availability); ok && unwrappedPres != nil {
			if fn, isFn := unwrappedPres.(PayloadPresenceFunc); !isFn || fn != nil {
				pres = unwrappedPres
				hasPres = true
			}
		}
	}
	if !hasAvail && !hasPres {
		return nil, &InvalidOptionsError{
			Op:     "pointer-validator",
			Option: "Presence",
			Reason: "either Presence or Availability+Repo is required",
		}
	}
	if hasAvail {
		if err := CheckStoreOwner(opts.Availability, opts.Repo, "pointer-validator"); err != nil {
			return nil, err
		}
	} else if !opts.Repo.IsZero() {
		return nil, &InvalidOptionsError{
			Op:     "pointer-validator",
			Option: "Availability",
			Repo:   opts.Repo,
			Reason: "AvailabilityReader is required when Repo is set",
		}
	}

	return object.ValidatorFunc(func(ctx context.Context, obj object.Object) error {
		if obj == nil {
			return &InvalidOptionsError{Op: "pointer-validator", Option: "Object", Reason: "nil object.Object"}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if obj.Kind() != object.KindBlob {
			return nil
		}
		ptr, isPtr, err := InspectBlobPointer(ctx, obj)
		if err != nil || !isPtr || ptr.IsZeroSize() {
			return err
		}
		pair := ptr.Pair()
		if err := pair.ValidateForStorage("pointer-validator"); err != nil {
			return err
		}
		if hasAvail {
			avail, err := opts.Availability.HasAvailability(ctx, opts.Repo, pair)
			if err != nil {
				return err
			}
			if !avail {
				if hasPres {
					phys, pErr := pres.HasPayload(ctx, pair)
					if pErr == nil && phys {
						return NewUnavailableAsMissingError("pointer-validator", opts.Repo, pair, "", "payload exists in shared store without availability for repository")
					}
				}
				return NewUnavailableAsMissingError("pointer-validator", opts.Repo, pair, "", "payload unavailable for repository")
			}
			if hasPres {
				phys, pErr := pres.HasPayload(ctx, pair)
				if pErr != nil {
					return pErr
				}
				if !phys {
					return &PayloadMissingError{Op: "pointer-validator", Repo: opts.Repo, Pair: pair}
				}
			}
			return nil
		}

		ok, err := pres.HasPayload(ctx, pair)
		if err != nil {
			return err
		}
		if !ok {
			return &PayloadMissingError{Op: "pointer-validator", Pair: pair}
		}
		return nil
	}), nil
}

// InspectBlobPointer inspects obj's byte length and bounded content (< 1024
// bytes) to recognize a Git LFS pointer without reading large payloads into
// memory.
func InspectBlobPointer(ctx context.Context, obj object.Object) (Pointer, bool, error) {
	if ctx == nil {
		panic("lfs: nil context.Context in InspectBlobPointer is misuse")
	}
	if obj == nil {
		return Pointer{}, false, &InvalidOptionsError{Op: "inspect-blob", Option: "Object", Reason: "nil object.Object"}
	}
	sz, err := obj.Size(ctx)
	if err != nil {
		return Pointer{}, false, err
	}
	if sz >= MaxPointerBytes {
		return Pointer{}, false, nil
	}
	if sz == 0 {
		ptr, _ := RecognizePointer(nil)
		return ptr, true, nil
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		return Pointer{}, false, err
	}
	raw, rErr := io.ReadAll(io.LimitReader(rc, MaxPointerBytes+1))
	cErr := rc.Close()
	if rErr != nil {
		return Pointer{}, false, rErr
	}
	if cErr != nil {
		return Pointer{}, false, cErr
	}
	ptr, ok := RecognizePointer(raw)
	return ptr, ok, nil
}
