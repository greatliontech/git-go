// Package refpolicy provides Git reference-name syntax predicates
// ([ParseName], [IsValidRefName], [IsRootName], and worktree-scoped name
// helpers), composable reference-store admission profiles (strict
// check-ref-format, native update-ref, and native symbolic-ref),
// pre-resolution write-footprint classification, protected .git metadata path
// detection, and reference-hiding (hideRefs) rule evaluation.
package refpolicy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Profile selects the reference-name, update-transition, and symbolic-target
// admission rules enforced by a [reference.Validator].
type Profile uint8

const (
	// ProfileStrict enforces Git's strict check-ref-format reference-name
	// and symbolic-target admission rules (admitting canonical root names and
	// multi-level names beneath "refs/").
	ProfileStrict Profile = iota
	// ProfileNativeUpdateRef enforces Git's update-ref one-level operand
	// and symbolic-target admission rules, resolved-ID comparison on NoDeref
	// symbolic updates, and original-name branch commit checks.
	ProfileNativeUpdateRef
	// ProfileNativeSymbolicRef enforces Git's symbolic-ref command
	// admission rules: symbolic-only writes, HEAD symbolic targets confined to
	// "refs/", refusal to delete HEAD, and one-level native syntax on operands
	// and symbolic targets.
	ProfileNativeSymbolicRef
)

// Valid reports whether p is [ProfileStrict], [ProfileNativeUpdateRef], or
// [ProfileNativeSymbolicRef].
func (p Profile) Valid() bool {
	return p <= ProfileNativeSymbolicRef
}

// String returns the canonical profile name.
func (p Profile) String() string {
	switch p {
	case ProfileStrict:
		return "strict"
	case ProfileNativeUpdateRef:
		return "native-update-ref"
	case ProfileNativeSymbolicRef:
		return "native-symbolic-ref"
	default:
		return fmt.Sprintf("Profile(%d)", uint8(p))
	}
}

// Options configures a [reference.Validator] constructed by [NewValidator].
type Options struct {
	Profile            Profile
	Objects            object.Reader
	RequireHeldObjects bool
	// AllowMetadataPaths grants authority under native compatibility profiles
	// to address multi-component paths outside "refs/" or protected .git
	// metadata neighbors.
	AllowMetadataPaths bool
}

// DefaultOptions returns [Options] selecting [ProfileStrict] with plain-value
// defaults.
func DefaultOptions() Options { return Options{Profile: ProfileStrict} }

// NativeUpdateRefOptions returns [Options] selecting [ProfileNativeUpdateRef].
func NativeUpdateRefOptions() Options { return Options{Profile: ProfileNativeUpdateRef} }

// NativeSymbolicRefOptions returns [Options] selecting [ProfileNativeSymbolicRef].
func NativeSymbolicRefOptions() Options { return Options{Profile: ProfileNativeSymbolicRef} }

// IsProtectedMetadataPath reports whether raw names non-reference repository
// metadata (multi-component paths outside "refs/" or standard Git .git
// metadata files and directories such as "config", "index", "shallow",
// "packed-refs", "FETCH_HEAD", "MERGE_HEAD", "locked", or "BISECT_LOG")
// requiring explicit [Options.AllowMetadataPaths] authority under native
// compatibility profiles.
func IsProtectedMetadataPath(raw string) bool {
	if raw == "" || IsValidRefName(raw) {
		return false
	}
	if strings.ContainsRune(raw, '/') && !strings.HasPrefix(raw, "refs/") {
		return true
	}
	return IsGitDirMetadataPath(raw)
}

// ComputeFootprint names the pre-resolution operand footprint of updates,
// marking operands targeting protected repository metadata outside reference
// membership. Post-resolution dereferenced targets are reported in
// [reference.BatchResult.Effects].
func ComputeFootprint(updates []reference.Update) []reference.WriteEffect {
	out := make([]reference.WriteEffect, len(updates))
	for i, u := range updates {
		out[i] = reference.WriteEffect{
			Original:             u.Name,
			Target:               u.Name,
			Value:                u.New.Value(),
			Deleted:              u.New.Kind() == reference.UpdateDelete,
			Unchanged:            u.New.Kind() == reference.UpdateUnchanged,
			NonReferenceMetadata: IsProtectedMetadataPath(u.Name.String()),
		}
	}
	return out
}

type profileValidator struct {
	opts Options
}

// NewValidator constructs a [reference.Validator] for opts. It panics if
// opts.Profile is not a defined [Profile] constant.
func NewValidator(opts Options) reference.Validator {
	if !opts.Profile.Valid() {
		panic(fmt.Sprintf("refpolicy: unknown Profile(%d)", uint8(opts.Profile)))
	}
	return &profileValidator{opts: opts}
}

func (v *profileValidator) ProfileName() string { return v.opts.Profile.String() }

func (v *profileValidator) CompareResolvedOnNoDeref() bool {
	return v.opts.Profile == ProfileNativeUpdateRef || v.opts.Profile == ProfileNativeSymbolicRef
}

func (v *profileValidator) IncludeInScan(raw string) bool {
	return IsReferenceMember(raw)
}

func (v *profileValidator) IsNonReferenceMetadata(raw string) bool {
	return IsProtectedMetadataPath(raw)
}

func (v *profileValidator) AdmitsNonMemberOperands() bool {
	return v.opts.Profile != ProfileStrict
}

func (v *profileValidator) Validate(ctx context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpLookup:
		return v.validateOperandName(req.OriginalName)
	case reference.ValidateOpHistory:
		if err := v.validateOperandName(req.OriginalName); err != nil {
			return err
		}
		return v.validateMetadataAuthority(req.OriginalName)
	case reference.ValidateOpStoredTarget:
		return v.validateStoredTarget(req.StoredTarget)
	case reference.ValidateOpUpdateOperand:
		if err := v.validateOperandName(req.OriginalName); err != nil {
			return err
		}
		if err := v.validateMetadataAuthority(req.OriginalName); err != nil {
			return err
		}
		if v.opts.Profile == ProfileNativeSymbolicRef {
			_, innerSrc, _ := StripWorktreeQualification(req.OriginalName.String())
			switch req.New.Kind() {
			case reference.UpdateDelete:
				if innerSrc == "HEAD" {
					return &reference.InvalidNewValueError{
						Name:   req.OriginalName,
						Reason: "deleting HEAD is not allowed",
					}
				}
			case reference.UpdateSet:
				if !req.New.Value().IsSymbolic() {
					return &reference.InvalidNewValueError{
						Name:   req.OriginalName,
						Value:  req.New.Value(),
						Reason: "symbolic-ref profile requires a symbolic reference value",
					}
				}
			}
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			return v.validateSymbolicTarget(req.OriginalName, req.New.Value())
		}
		return nil
	case reference.ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() {
			if err := v.validateMetadataAuthority(req.TargetName); err != nil {
				return err
			}
		}
		if v.opts.Profile == ProfileNativeSymbolicRef {
			errName := req.TargetName
			if errName.IsZero() {
				errName = req.OriginalName
			}
			_, innerOrig, _ := StripWorktreeQualification(req.OriginalName.String())
			_, innerTgt, _ := StripWorktreeQualification(req.TargetName.String())
			switch req.New.Kind() {
			case reference.UpdateDelete:
				if innerOrig == "HEAD" || innerTgt == "HEAD" {
					return &reference.InvalidNewValueError{
						Name:   errName,
						Reason: "deleting HEAD is not allowed",
					}
				}
			case reference.UpdateSet:
				if !req.New.Value().IsSymbolic() {
					return &reference.InvalidNewValueError{
						Name:   errName,
						Value:  req.New.Value(),
						Reason: "symbolic-ref profile requires a symbolic reference value",
					}
				}
			}
		}
		return v.validateCommitTarget(ctx, req)
	default:
		return nil
	}
}

func (v *profileValidator) validateOperandName(n reference.Name) error {
	raw := n.String()
	switch v.opts.Profile {
	case ProfileNativeUpdateRef, ProfileNativeSymbolicRef:
		if !IsValidNativeRefSyntax(raw, true) {
			return &reference.InvalidNameError{Name: raw, Reason: "fails native write-operand syntax"}
		}
		return nil
	default:
		if !IsValidRefName(raw) {
			return &reference.InvalidNameError{Name: raw, Reason: "fails check-ref-format"}
		}
		return nil
	}
}

func (v *profileValidator) validateMetadataAuthority(n reference.Name) error {
	raw := n.String()
	if IsProtectedMetadataPath(raw) && !v.opts.AllowMetadataPaths {
		return &reference.InvalidNameError{
			Name:   raw,
			Reason: "non-reference repository metadata path requires explicit AllowMetadataPaths authority",
		}
	}
	return nil
}

func (v *profileValidator) validateStoredTarget(raw string) error {
	switch v.opts.Profile {
	case ProfileNativeUpdateRef, ProfileNativeSymbolicRef:
		if !IsValidNativeRefSyntax(raw, true) {
			return &reference.InvalidNameError{Name: raw, Reason: "fails native symbolic target syntax"}
		}
		return nil
	default:
		if !IsValidRefName(raw) {
			return &reference.InvalidNameError{Name: raw, Reason: "fails check-ref-format"}
		}
		return nil
	}
}

func (v *profileValidator) validateSymbolicTarget(src reference.Name, val reference.Value) error {
	tRaw := val.Target().String()
	switch v.opts.Profile {
	case ProfileNativeUpdateRef:
		if !IsValidNativeRefSyntax(tRaw, true) {
			return &reference.InvalidNewValueError{
				Name:   src,
				Value:  val,
				Reason: "symbolic target fails native syntax",
			}
		}
	case ProfileNativeSymbolicRef:
		_, innerSrc, _ := StripWorktreeQualification(src.String())
		if innerSrc == "HEAD" && !strings.HasPrefix(tRaw, "refs/") {
			return &reference.InvalidNewValueError{
				Name:   src,
				Value:  val,
				Reason: "refusing to point HEAD outside of refs/",
			}
		}
		if !IsValidNativeRefSyntax(tRaw, true) {
			return &reference.InvalidNewValueError{
				Name:   src,
				Value:  val,
				Reason: "symbolic target fails native syntax",
			}
		}
	default:
		if !IsValidRefName(tRaw) {
			return &reference.InvalidNewValueError{
				Name:   src,
				Value:  val,
				Reason: "symbolic target fails check-ref-format",
			}
		}
		return nil
	}
	if IsProtectedMetadataPath(tRaw) && !v.opts.AllowMetadataPaths {
		return &reference.InvalidNewValueError{
			Name:   src,
			Value:  val,
			Reason: "symbolic target addresses protected repository metadata without AllowMetadataPaths authority",
		}
	}
	return nil
}

func (v *profileValidator) validateCommitTarget(ctx context.Context, req reference.ValidationRequest) error {
	if req.SkipObjectCheck || v.opts.Objects == nil || req.New.Kind() != reference.UpdateSet || !req.New.Value().IsDirect() {
		return nil
	}
	var needsCommit bool
	switch v.opts.Profile {
	case ProfileNativeUpdateRef, ProfileNativeSymbolicRef:
		needsCommit = isBranchOrHead(req.OriginalName.String())
	default:
		needsCommit = isBranchOrHead(req.TargetName.String())
	}
	if !needsCommit && !v.opts.RequireHeldObjects {
		return nil
	}
	errName := req.TargetName
	if errName.IsZero() {
		errName = req.OriginalName
	}
	val := req.New.Value()
	obj, err := v.readValidatedObject(ctx, val.TargetID(), errName, val)
	if err != nil {
		return err
	}
	if obj != nil && needsCommit && obj.Kind() != object.KindCommit {
		return &reference.InvalidNewValueError{
			Name:   errName,
			Value:  val,
			Reason: "HEAD and refs/heads/* direct targets must be commits",
		}
	}
	if v.opts.RequireHeldObjects {
		if peeled, ok := val.PeeledID(); ok {
			if _, pErr := v.readValidatedObject(ctx, peeled, errName, val); pErr != nil {
				return pErr
			}
		}
	}
	return nil
}

func (v *profileValidator) readValidatedObject(
	ctx context.Context,
	id object.ID,
	errName reference.Name,
	val reference.Value,
) (object.Object, error) {
	obj, err := v.opts.Objects.Object(ctx, id)
	if err == nil {
		return obj, nil
	}
	if errors.Is(err, object.ErrNotFound) {
		if !v.opts.RequireHeldObjects {
			return nil, nil
		}
		return nil, &reference.InvalidNewValueError{
			Name:   errName,
			Value:  val,
			Reason: "target object does not exist",
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, reference.ErrCorrupt) {
		return nil, err
	}
	if errors.Is(err, object.ErrStorageFailure) {
		return nil, &reference.StorageFailureError{
			Path: id.String(),
			Op:   "read target object",
			Err:  errors.New(err.Error()),
		}
	}
	return nil, &reference.CorruptError{
		Location: id.String(),
		Detail:   err.Error(),
	}
}

func isBranchOrHead(raw string) bool {
	_, inner, _ := StripWorktreeQualification(raw)
	return inner == "HEAD" || strings.HasPrefix(inner, "refs/heads/")
}
