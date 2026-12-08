package fsck

import "github.com/greatliontech/git-go/lib/check"

// Built-in reference verification check identifiers.
const (
	CheckBadRefOid                   check.ID = "badRefOid"
	CheckBadHeadTarget               check.ID = "badHeadTarget"
	CheckBadReferentName             check.ID = "badReferentName"
	CheckSymrefTargetIsNotARef       check.ID = "symrefTargetIsNotARef"
	CheckBadRefFiletype              check.ID = "badRefFiletype"
	CheckBadRefName                  check.ID = "badRefName"
	CheckBadRefContent               check.ID = "badRefContent"
	CheckSymlinkRef                  check.ID = "symlinkRef"
	CheckRefMissingNewline           check.ID = "refMissingNewline"
	CheckTrailingRefContent          check.ID = "trailingRefContent"
	CheckEmptyPackedRefsFile         check.ID = "emptyPackedRefsFile"
	CheckBadPackedRefHeader          check.ID = "badPackedRefHeader"
	CheckPackedRefEntryNotTerminated check.ID = "packedRefEntryNotTerminated"
	CheckBadPackedRefEntry           check.ID = "badPackedRefEntry"
	CheckPackedRefUnsorted           check.ID = "packedRefUnsorted"
	CheckBadReftableTableName        check.ID = "badReftableTableName"
	CheckUnresolvableRefSymlink      check.ID = "unresolvableRefSymlink"
)

var builtInCheckOrder = []check.ID{
	CheckBadRefOid,
	CheckBadHeadTarget,
	CheckBadReferentName,
	CheckSymrefTargetIsNotARef,
	CheckBadRefFiletype,
	CheckBadRefName,
	CheckBadRefContent,
	CheckSymlinkRef,
	CheckRefMissingNewline,
	CheckTrailingRefContent,
	CheckEmptyPackedRefsFile,
	CheckBadPackedRefHeader,
	CheckPackedRefEntryNotTerminated,
	CheckBadPackedRefEntry,
	CheckPackedRefUnsorted,
	CheckBadReftableTableName,
}

var referenceCatalog = check.MustCatalog(map[check.ID]check.Severity{
	CheckBadRefOid:                   check.SeverityError,
	CheckBadHeadTarget:               check.SeverityError,
	CheckBadReferentName:             check.SeverityError,
	CheckSymrefTargetIsNotARef:       check.SeverityInfo,
	CheckBadRefFiletype:              check.SeverityError,
	CheckBadRefName:                  check.SeverityError,
	CheckBadRefContent:               check.SeverityError,
	CheckSymlinkRef:                  check.SeverityInfo,
	CheckRefMissingNewline:           check.SeverityInfo,
	CheckTrailingRefContent:          check.SeverityInfo,
	CheckEmptyPackedRefsFile:         check.SeverityInfo,
	CheckBadPackedRefHeader:          check.SeverityError,
	CheckPackedRefEntryNotTerminated: check.SeverityError,
	CheckBadPackedRefEntry:           check.SeverityError,
	CheckPackedRefUnsorted:           check.SeverityError,
	CheckBadReftableTableName:        check.SeverityWarning,
})

// RefCatalog returns the immutable [check.Catalog] of configurable reference
// verification checks. [CheckUnresolvableRefSymlink] is a non-configurable
// forensic finding (always effective [check.SeverityError] with empty default
// severity) and is excluded from the configurable catalog.
func RefCatalog() *check.Catalog { return referenceCatalog }

// RefBuiltInCheckIDs returns a copy of all configurable built-in reference [check.ID]s.
func RefBuiltInCheckIDs() []check.ID {
	out := make([]check.ID, len(builtInCheckOrder))
	copy(out, builtInCheckOrder)
	return out
}

// RefDefaultSeverity returns the native default severity for id in [RefCatalog], and
// whether id is a configurable built-in reference check.
func RefDefaultSeverity(id check.ID) (check.Severity, bool) {
	return referenceCatalog.DefaultSeverity(id)
}

// ResolveRefPolicy validates policy against [RefCatalog] and returns a [check.ResolvedPolicy],
// or [*check.InvalidOptionsError] on unknown check IDs or invalid severities.
func ResolveRefPolicy(policy check.Policy) (check.ResolvedPolicy, error) {
	return check.Resolve(referenceCatalog, policy, nil)
}

// ValidateRefPolicy validates policy against [RefCatalog] and returns [*check.InvalidOptionsError]
// on invalid options.
func ValidateRefPolicy(policy check.Policy) error {
	return check.Validate(referenceCatalog, policy, nil)
}

// EmitRefFinding appends a [RefFinding] when id's effective severity under resolved is
// not [check.SeverityIgnore], returning the effective severity.
func EmitRefFinding(
	dst *[]RefFinding,
	resolved check.ResolvedPolicy,
	id check.ID,
	refName, path string,
	line int,
	detail string,
	evidence []byte,
) check.Severity {
	var defSev, effSev check.Severity
	if id == CheckUnresolvableRefSymlink {
		defSev, effSev = "", check.SeverityError
	} else {
		defSev, effSev = resolved.EffectiveSeverity(id)
		if effSev == "" {
			defSev, _ = RefDefaultSeverity(id)
			if ov, ok := resolved.Override(id); ok {
				effSev = ov
			} else if resolved.Strict() && defSev == check.SeverityWarning {
				effSev = check.SeverityError
			} else {
				effSev = defSev
			}
		}
	}
	if effSev == check.SeverityIgnore {
		return effSev
	}
	*dst = append(*dst, RefFinding{
		Check:             id,
		DefaultSeverity:   defSev,
		EffectiveSeverity: effSev,
		RefName:           refName,
		Path:              path,
		Line:              line,
		Detail:            detail,
		Evidence:          evidence,
	})
	return effSev
}
