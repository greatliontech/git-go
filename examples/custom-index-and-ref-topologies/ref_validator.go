package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// topologyValidator enforces a custom non-branch reference state machine:
//   - Only CURRENT_DEPLOYMENT, refs/environments/{staging,prod}, and refs/operations/<id>
//     are admitted (refs/heads/* is rejected).
//   - CURRENT_DEPLOYMENT must be a symbolic reference pointing to refs/environments/*.
//   - refs/environments/prod cannot be deleted, requires an explicit CAS old expectation,
//     and can only advance to the commit currently verified at refs/environments/staging.
//   - refs/operations/<id> records are append-only (creation requires ExpectNoRef;
//     overwrites and deletions are rejected).
type topologyValidator struct {
	objs    object.Reader
	rawRefs reference.Reader
}

func newTopologyValidator(objs object.Reader, rawRefs reference.Reader) reference.Validator {
	v := &topologyValidator{
		objs:    objs,
		rawRefs: rawRefs,
	}
	return reference.ValidatorFunc(v.validate)
}

func (v *topologyValidator) validate(ctx context.Context, req reference.ValidationRequest) error {
	checkName := func(n reference.Name) error {
		s := n.String()
		switch {
		case s == "CURRENT_DEPLOYMENT":
			return nil
		case s == "refs/environments/staging" || s == "refs/environments/prod":
			return nil
		case strings.HasPrefix(s, "refs/operations/"):
			rest := strings.TrimPrefix(s, "refs/operations/")
			if rest == "" || strings.Contains(rest, "/") {
				return &reference.InvalidNameError{
					Name:   s,
					Reason: "operation reference must have flat id refs/operations/<id>",
				}
			}
			return nil
		default:
			return &reference.InvalidNameError{
				Name:   s,
				Reason: "only CURRENT_DEPLOYMENT, refs/environments/{staging,prod}, and refs/operations/<id> are allowed",
			}
		}
	}

	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory:
		return checkName(req.OriginalName)

	case reference.ValidateOpStoredTarget:
		target, err := reference.NewName(req.StoredTarget)
		if err != nil {
			return err
		}
		return checkName(target)

	case reference.ValidateOpUpdateOperand:
		return checkName(req.OriginalName)

	case reference.ValidateOpUpdateTarget:
		target := req.TargetName
		if target.IsZero() {
			target = req.OriginalName
		}
		if err := checkName(target); err != nil {
			return err
		}
		targetStr := target.String()

		if targetStr == "CURRENT_DEPLOYMENT" {
			if req.New.Kind() == reference.UpdateDelete {
				return &reference.InvalidNewValueError{
					Name:   target,
					Reason: "CURRENT_DEPLOYMENT pointer cannot be deleted",
				}
			}
			if req.New.Kind() == reference.UpdateSet {
				val := req.New.Value()
				if !val.IsSymbolic() ||
					!strings.HasPrefix(val.Target().String(), "refs/environments/") ||
					checkName(val.Target()) != nil {
					return &reference.InvalidNewValueError{
						Name:   target,
						Value:  val,
						Reason: "CURRENT_DEPLOYMENT must be a symbolic ref targeting refs/environments/{staging,prod}",
					}
				}
			}
			return nil
		}

		if strings.HasPrefix(targetStr, "refs/operations/") {
			if req.New.Kind() == reference.UpdateDelete {
				return &reference.InvalidNewValueError{
					Name:   target,
					Reason: "operation ledger entries under refs/operations/* are immutable and cannot be deleted",
				}
			}
			if req.New.Kind() == reference.UpdateSet {
				if req.Old.Kind() != reference.ExpectAbsent {
					return &reference.InvalidNewValueError{
						Name:   target,
						Value:  req.New.Value(),
						Reason: "operation ledger creation must use ExpectNoRef() (append-only)",
					}
				}
				if err := v.requireCommitObject(ctx, target, req.New.Value(), req.SkipObjectCheck); err != nil {
					return err
				}
			}
			return nil
		}

		// refs/environments/{staging,prod}
		if req.New.Kind() == reference.UpdateDelete {
			if targetStr == "refs/environments/prod" {
				return &reference.InvalidNewValueError{
					Name:   target,
					Reason: "refs/environments/prod is deletion-protected",
				}
			}
			return nil
		}
		if req.New.Kind() == reference.UpdateSet {
			val := req.New.Value()
			if err := v.requireCommitObject(ctx, target, val, req.SkipObjectCheck); err != nil {
				return err
			}
			if targetStr == "refs/environments/prod" {
				if req.Old.Kind() == reference.ExpectAnything {
					return &reference.InvalidNewValueError{
						Name:   target,
						Value:  val,
						Reason: "promoting refs/environments/prod requires an explicit CAS precondition",
					}
				}
				// Read staging through rawRefs (the unwrapped backing store) so we
				// can check cross-ref invariants without re-entering this validator.
				stagingName := reference.MustNewName("refs/environments/staging")
				stagingVal, err := v.rawRefs.Lookup(ctx, stagingName)
				if err != nil || !stagingVal.IsDirect() || stagingVal.TargetID() != val.TargetID() {
					return &reference.InvalidNewValueError{
						Name:   target,
						Value:  val,
						Reason: "refs/environments/prod may only advance to the commit currently verified in refs/environments/staging",
					}
				}
			}
		}
		return nil
	default:
		return nil
	}
}

func (v *topologyValidator) requireCommitObject(ctx context.Context, name reference.Name, val reference.Value, skip bool) error {
	if !val.IsDirect() {
		return &reference.InvalidNewValueError{
			Name:   name,
			Value:  val,
			Reason: "environment and operation refs must hold direct commit IDs",
		}
	}
	if skip || v.objs == nil {
		return nil
	}
	obj, err := v.objs.Object(ctx, val.TargetID())
	if err != nil {
		return &reference.InvalidNewValueError{
			Name:   name,
			Value:  val,
			Reason: fmt.Sprintf("target commit %s not found in object store", val.TargetID()),
		}
	}
	if obj.Kind() != object.KindCommit {
		return &reference.InvalidNewValueError{
			Name:   name,
			Value:  val,
			Reason: fmt.Sprintf("expected commit target, got %s", obj.Kind()),
		}
	}
	return nil
}
