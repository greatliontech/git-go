package fsck

// RefVerifyOptions configures policy-level reference-name and symbolic-target checks
// during reference verification.
//
// The zero value (RefVerifyOptions{}) disables Git reference-name syntax checks
// ([CheckBadRefName]) and Git symbolic-target policy checks
// ([CheckBadHeadTarget], [CheckSymrefTargetIsNotARef], and non-structural
// [CheckBadReferentName]), running only structural wire-framing and null-OID
// checks alongside physical wire/table integrity checks. Use [DefaultRefVerifyOptions]
// for standard `git refs verify` / `git fsck` behavior.
type RefVerifyOptions struct {
	// CheckNames enables reference-name syntax checks ([CheckBadRefName]).
	CheckNames bool
	// CheckTargets enables Git symbolic-referent policy checks
	// ([CheckBadHeadTarget], native referent syntax in [CheckBadReferentName],
	// and [CheckSymrefTargetIsNotARef]).
	CheckTargets bool
	// VerifyRefName optionally overrides the reference-name syntax predicate when
	// CheckNames is true. packed is true for packed-refs entries and false for
	// loose or value-scanned entries.
	VerifyRefName func(name string, packed bool) bool
}

// DefaultRefVerifyOptions returns Git reference verification options with CheckNames
// and CheckTargets enabled.
func DefaultRefVerifyOptions() RefVerifyOptions {
	return RefVerifyOptions{
		CheckNames:   true,
		CheckTargets: true,
	}
}
