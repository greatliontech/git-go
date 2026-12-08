package object

import (
	"context"
	"slices"
)

// VerificationStatus classifies a physical object store verification finding.
type VerificationStatus string

const (
	// StatusChecked indicates that the physical subject passed verification.
	StatusChecked VerificationStatus = "checked"
	// StatusDamaged indicates that the physical subject failed an integrity check.
	StatusDamaged VerificationStatus = "damaged"
	// StatusUnavailable indicates that the physical subject could not be inspected.
	StatusUnavailable VerificationStatus = "unavailable"
	// StatusConcurrentlyReplaced indicates that the physical subject was replaced
	// or removed concurrently during verification.
	StatusConcurrentlyReplaced VerificationStatus = "concurrently-replaced"
)

// VerificationFinding describes a single physical verification finding across
// loose object files, packfiles, pack indexes, or MIDX sidecars.
type VerificationFinding struct {
	Subject            PhysicalSubjectKind
	Path               string
	Offset             uint64
	IndexRow           int
	ClaimedID          ID
	Check              string
	Status             VerificationStatus
	Expected, Observed string
	DeclaredType       []byte
}

// VerifyReport aggregates physical verification findings and examined paths
// across object store bricks.
type VerifyReport struct {
	CheckedPacks, CheckedLoose []string
	Findings                   []VerificationFinding
}

// OK reports whether VerifyReport contains no damaged subjects.
func (r VerifyReport) OK() bool {
	return !slices.ContainsFunc(r.Findings, func(f VerificationFinding) bool { return f.Status == StatusDamaged })
}

// Merge appends other's CheckedPacks, CheckedLoose, and Findings onto r.
func (r *VerifyReport) Merge(other VerifyReport) {
	if r == nil {
		return
	}
	r.CheckedPacks = append(r.CheckedPacks, other.CheckedPacks...)
	r.CheckedLoose = append(r.CheckedLoose, other.CheckedLoose...)
	r.Findings = append(r.Findings, other.Findings...)
}

// RawCopyFunc inspects the reconstructed header type and payload bytes of an
// individual stored loose or packed object copy during physical verification.
// Returning a non-nil error aborts verification and propagates that error to
// the caller.
type RawCopyFunc func(ctx context.Context, path string, offset uint64, id ID, declaredType []byte, payload []byte) error

// VerifyOptions configures optional per-copy callbacks during physical
// verification.
type VerifyOptions struct {
	OnRawCopy RawCopyFunc
}

// DefaultVerifyOptions returns standard [VerifyOptions].
func DefaultVerifyOptions() VerifyOptions {
	return VerifyOptions{}
}

// PhysicalVerifier is implemented by object stores that support physical
// verification of their underlying storage artifacts.
type PhysicalVerifier interface {
	VerifyPhysical(ctx context.Context) (VerifyReport, error)
}

// PhysicalOptionsVerifier is implemented by object stores that support physical
// verification with per-copy raw payload inspection.
type PhysicalOptionsVerifier interface {
	VerifyPhysicalWithOptions(ctx context.Context, opts VerifyOptions) (VerifyReport, error)
}

// CompositePhysicalVerifier is optionally implemented by accelerator tiers
// (such as a multi-pack-index brick) whose composite physical verification
// checks only active auxiliary sidecars while deferring primary pack/index
// verification to sibling tiers.
type CompositePhysicalVerifier interface {
	VerifyCompositePhysical(ctx context.Context) (VerifyReport, error)
}

// MIDXVerifier is implemented by directory object stores that support
// standalone multi-pack-index verification.
type MIDXVerifier interface {
	VerifyMIDX(ctx context.Context) (VerifyReport, error)
}

// SourcePartitionProvider is implemented by composite object stores that can
// separate their local object source from borrowed alternate object sources so
// integrity checking can inspect each directory source independently.
type SourcePartitionProvider interface {
	LocalObjectSource() Reader
	AlternateObjectSources() []Reader
}

// VerifyPhysical invokes [PhysicalVerifier.VerifyPhysical] on store (unwrapping
// decorators via [UnwrapAs]), or returns [ErrCapabilityUnavailable]
// when the store does not implement [PhysicalVerifier].
func VerifyPhysical(ctx context.Context, store Reader) (VerifyReport, error) {
	return VerifyPhysicalWithOptions(ctx, store, VerifyOptions{})
}

// VerifyPhysicalWithOptions invokes [PhysicalOptionsVerifier] (or falls back to
// [PhysicalVerifier] when opts.OnRawCopy is nil) on store, or returns
// [ErrCapabilityUnavailable] when unsupported.
func VerifyPhysicalWithOptions(ctx context.Context, store Reader, opts VerifyOptions) (VerifyReport, error) {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	if store == nil {
		panic("object: nil Reader is misuse")
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}
	if pov, ok := UnwrapAs[PhysicalOptionsVerifier](store); ok {
		return pov.VerifyPhysicalWithOptions(ctx, opts)
	}
	if pv, ok := UnwrapAs[PhysicalVerifier](store); ok {
		if opts.OnRawCopy == nil {
			return pv.VerifyPhysical(ctx)
		}
		return VerifyReport{}, &CapabilityUnavailableError{
			Capability: "PhysicalOptionsVerifier",
			Subject:    "VerifyPhysicalWithOptions",
		}
	}
	return VerifyReport{}, &CapabilityUnavailableError{Capability: "PhysicalVerifier", Subject: "VerifyPhysical"}
}
