package objpolicy

import (
	"context"
	"github.com/greatliontech/git-go/lib/check"
	"maps"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// RuleFinding describes one diagnostic finding produced by a Rule on raw object bytes.
type RuleFinding struct {
	Field, Detail string
	Offset        uint64
}

// Rule defines a named local object validation check registered in a Registry.
type Rule interface {
	ID() check.ID
	DefaultSeverity() check.Severity
	AppliesTo(kind object.Kind) bool
	Check(ctx context.Context, format object.Format, kind object.Kind, raw []byte) []RuleFinding
}

// RuleSpec constructs a Rule from declarative metadata and a raw-payload check callback.
type RuleSpec struct {
	CheckID  check.ID
	Severity check.Severity
	Kinds    []object.Kind
	CheckRaw func(ctx context.Context, format object.Format, kind object.Kind, raw []byte) []RuleFinding
}

// ID returns s.CheckID.
func (s RuleSpec) ID() check.ID { return s.CheckID }

// DefaultSeverity returns s.Severity.
func (s RuleSpec) DefaultSeverity() check.Severity { return s.Severity }

// AppliesTo reports whether kind is a valid object kind matched by s.Kinds (or any valid kind when s.Kinds is empty).
func (s RuleSpec) AppliesTo(kind object.Kind) bool {
	return kind.Valid() && (len(s.Kinds) == 0 || slices.Contains(s.Kinds, kind))
}

// Check invokes s.CheckRaw on raw when non-nil.
func (s RuleSpec) Check(ctx context.Context, format object.Format, kind object.Kind, raw []byte) []RuleFinding {
	if s.CheckRaw == nil {
		return nil
	}
	return s.CheckRaw(ctx, format, kind, raw)
}

// Registry holds pluggable validation Rules layered over the built-in check catalog.
type Registry struct {
	readOnly    bool
	customOrder []Rule
	customByID  map[check.ID]Rule
}

// NewRegistry returns a new mutable Registry backed by the built-in check catalog.
func NewRegistry() *Registry { return &Registry{customByID: make(map[check.ID]Rule)} }

// DefaultRegistry returns a read-only view of the built-in check catalog.
func DefaultRegistry() *Registry { return &Registry{readOnly: true} }

// Clone returns an independent mutable copy of r.
func (r *Registry) Clone() *Registry {
	out := NewRegistry()
	if r != nil {
		out.customOrder = slices.Clone(r.customOrder)
		maps.Copy(out.customByID, r.customByID)
	}
	return out
}

func isValidRuleDefaultSeverity(sev check.Severity) bool {
	switch sev {
	case check.SeverityFatal, check.SeverityError, check.SeverityWarning, check.SeverityInfo, check.SeverityIgnore:
		return true
	default:
		return false
	}
}

// Register adds rule to r.
func (r *Registry) Register(rule Rule) error {
	if r == nil || r.readOnly {
		panic("objpolicy: cannot Register on nil or DefaultRegistry; call Clone() or NewRegistry()")
	}
	if rule == nil || rule.ID() == "" {
		panic("objpolicy: nil Rule or empty Rule.ID() in Register is misuse")
	}
	id, sev := rule.ID(), rule.DefaultSeverity()
	if _, builtIn := DefaultCheckSeverity(id); builtIn || !isValidRuleDefaultSeverity(sev) {
		return &check.InvalidOptionsError{Check: id, Severity: string(sev)}
	}
	if r.customByID == nil {
		r.customByID = make(map[check.ID]Rule)
	}
	if _, dup := r.customByID[id]; dup {
		return &check.InvalidOptionsError{Check: id, Severity: string(sev)}
	}
	r.customByID[id] = rule
	r.customOrder = append(r.customOrder, rule)
	return nil
}

// MustRegister registers rule on r and panics on error.
func (r *Registry) MustRegister(rule Rule) {
	if err := r.Register(rule); err != nil {
		panic(err)
	}
}

// LookupCustomRule returns the custom Rule registered for id, if any.
func (r *Registry) LookupCustomRule(id check.ID) (Rule, bool) {
	if r == nil {
		return nil, false
	}
	rule, ok := r.customByID[id]
	return rule, ok
}

// CustomRules returns a copy of the custom Rules registered in r in registration order.
func (r *Registry) CustomRules() []Rule {
	if r == nil || len(r.customOrder) == 0 {
		return nil
	}
	return slices.Clone(r.customOrder)
}

// HasCustomRulesFor reports whether r contains any custom Rule applicable to kind.
func (r *Registry) HasCustomRulesFor(kind object.Kind) bool {
	return r != nil && slices.ContainsFunc(r.customOrder, func(rule Rule) bool { return rule.AppliesTo(kind) })
}

var localNativeCheckOrder = []check.ID{
	CheckUnknownType, CheckExtraHeaderEntry, CheckBadTree, CheckEmptyName, CheckFullPathname, CheckHasDot,
	CheckHasDotdot, CheckHasDotgit, CheckLargePathname, CheckNullSha1, CheckZeroPaddedFilemode, CheckBadFilemode,
	CheckDuplicateEntries, CheckTreeNotSorted, CheckGitmodulesSymlink, CheckGitattributesSymlink, CheckGitignoreSymlink, CheckMailmapSymlink,
	CheckNulInHeader, CheckUnterminatedHeader, CheckMissingTree, CheckBadTreeSha1, CheckBadParentSha1, CheckMissingAuthor,
	CheckMultipleAuthors, CheckMissingCommitter, CheckMissingNameBeforeEmail, CheckMissingSpaceBeforeEmail, CheckBadName, CheckMissingEmail,
	CheckBadEmail, CheckMissingSpaceBeforeDate, CheckBadDate, CheckZeroPaddedDate, CheckBadDateOverflow, CheckBadTimezone,
	CheckNulInCommit, CheckMissingObject, CheckBadObjectSha1, CheckMissingTypeEntry, CheckMissingType, CheckBadType,
	CheckMissingTagEntry, CheckMissingTag, CheckBadTagName, CheckMissingTaggerEntry, CheckBadGpgsig, CheckBadHeaderContinuation,
}

// BuiltInCheckIDs returns a copy of all built-in native CheckIDs.
func BuiltInCheckIDs() []check.ID {
	return slices.Clone(localNativeCheckOrder)
}
