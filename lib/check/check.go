// Package check defines domain-agnostic diagnostic check identifiers, severity
// levels, composable check catalogs, and severity override policy resolution.
package check

import (
	"fmt"
	"maps"
	"slices"
)

// ErrorKind classifies diagnostic check configuration failures via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

// ErrInvalidOptions matches [*InvalidOptionsError] via [errors.Is].
const ErrInvalidOptions ErrorKind = "check: invalid check options"

// ID identifies a diagnostic check (for example, "missingEmail" or "badRefName").
type ID string

// Severity represents the configured or effective severity of a diagnostic check.
type Severity string

const (
	// SeverityIgnore suppresses reporting and enforcement for a check.
	SeverityIgnore Severity = "ignore"
	// SeverityInfo reports a check at informational severity.
	SeverityInfo Severity = "info"
	// SeverityWarning reports a check as a non-fatal warning unless strict mode promotes it.
	SeverityWarning Severity = "warning"
	// SeverityError treats a check violation as an error.
	SeverityError Severity = "error"
	// SeverityFatal treats a check violation as a non-demotable fatal failure.
	SeverityFatal Severity = "fatal"
)

// Valid reports whether s is one of the five canonical check severities.
func (s Severity) Valid() bool {
	switch s {
	case SeverityIgnore, SeverityInfo, SeverityWarning, SeverityError, SeverityFatal:
		return true
	default:
		return false
	}
}

// ParseOverrideSeverity normalizes a non-fatal per-check severity override
// ("error", "warning", or "ignore") to its canonical [Severity].
func ParseOverrideSeverity(raw Severity) (Severity, bool) {
	switch raw {
	case SeverityError, SeverityWarning, SeverityIgnore:
		return raw, true
	default:
		return "", false
	}
}

// InvalidOptionsError reports an unknown check ID, invalid severity override,
// illegal demotion of a fatal check, conflicting catalog merge, or invalid
// check option.
type InvalidOptionsError struct {
	Check    ID
	Severity string
	Detail   string
}

// Error formats the invalid check configuration diagnostic.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	switch {
	case e.Check != "" && e.Severity != "":
		return fmt.Sprintf("invalid check override %q=%q", e.Check, e.Severity)
	case e.Check != "" && e.Detail != "":
		return fmt.Sprintf("invalid check %q: %s", e.Check, e.Detail)
	case e.Detail != "":
		return fmt.Sprintf("invalid check options: %s", e.Detail)
	default:
		return fmt.Sprintf("invalid check options (%q)", e.Check)
	}
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Catalog holds an immutable mapping from known check [ID] values to their
// native default [Severity].
type Catalog struct {
	defaults map[ID]Severity
	ids      []ID
}

// NewCatalog validates defaults and returns an immutable [Catalog].
func NewCatalog(defaults map[ID]Severity) (*Catalog, error) {
	ids := make([]ID, 0, len(defaults))
	for id := range defaults {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	cloned := make(map[ID]Severity, len(defaults))
	for _, id := range ids {
		sev := defaults[id]
		if id == "" {
			return nil, &InvalidOptionsError{Detail: "empty check ID"}
		}
		if !sev.Valid() {
			return nil, &InvalidOptionsError{Check: id, Severity: string(sev)}
		}
		cloned[id] = sev
	}
	return &Catalog{
		defaults: cloned,
		ids:      ids,
	}, nil
}

// MustCatalog returns [NewCatalog](defaults) and panics if defaults is invalid.
func MustCatalog(defaults map[ID]Severity) *Catalog {
	cat, err := NewCatalog(defaults)
	if err != nil {
		panic(err)
	}
	return cat
}

// MergeCatalogs combines multiple [Catalog] values into a single immutable
// [Catalog]. Nil catalogs are ignored. If two catalogs register the same [ID]
// with different default severities, MergeCatalogs fails deterministically with
// [*InvalidOptionsError].
func MergeCatalogs(catalogs ...*Catalog) (*Catalog, error) {
	merged := make(map[ID]Severity)
	for _, cat := range catalogs {
		if cat == nil {
			continue
		}
		for _, id := range cat.ids {
			sev := cat.defaults[id]
			if existing, ok := merged[id]; ok && existing != sev {
				return nil, &InvalidOptionsError{
					Check:  id,
					Detail: fmt.Sprintf("conflicting default severities %q and %q", existing, sev),
				}
			}
			merged[id] = sev
		}
	}
	return NewCatalog(merged)
}

// Len returns the number of checks registered in c.
func (c *Catalog) Len() int {
	if c == nil {
		return 0
	}
	return len(c.ids)
}

// IDs returns a fresh sorted slice of all check IDs registered in c.
func (c *Catalog) IDs() []ID {
	if c == nil {
		return nil
	}
	return slices.Clone(c.ids)
}

// DefaultSeverity returns the native default severity for id in c.
func (c *Catalog) DefaultSeverity(id ID) (Severity, bool) {
	if c == nil {
		return "", false
	}
	sev, ok := c.defaults[id]
	return sev, ok
}

// Policy configures strict warning promotion and per-check severity overrides.
type Policy struct {
	Strict    bool
	Overrides map[ID]Severity
}

// Clone returns an independent copy of p with a cloned Overrides map.
func (p Policy) Clone() Policy {
	return Policy{
		Strict:    p.Strict,
		Overrides: maps.Clone(p.Overrides),
	}
}

// ResolvedPolicy holds a validated [Policy] bound to a [Catalog] (and optional
// custom rule lookup) for deterministic effective-severity evaluation.
type ResolvedPolicy struct {
	cat         *Catalog
	extraLookup func(ID) (Severity, bool)
	strict      bool
	overrides   map[ID]Severity
}

// Strict reports whether warning-to-error promotion is active on p.
func (p ResolvedPolicy) Strict() bool { return p.strict }

// HasOverride reports whether p carries an explicit override for id.
func (p ResolvedPolicy) HasOverride(id ID) bool {
	_, ok := p.overrides[id]
	return ok
}

// Override returns the normalized explicit override for id, if present.
func (p ResolvedPolicy) Override(id ID) (Severity, bool) {
	sev, ok := p.overrides[id]
	return sev, ok
}

func (p ResolvedPolicy) lookupDefault(id ID) (Severity, bool) {
	if id == "" {
		return "", false
	}
	if sev, ok := p.cat.DefaultSeverity(id); ok {
		return sev, true
	}
	if p.extraLookup != nil {
		if sev, ok := p.extraLookup(id); ok && sev.Valid() {
			return sev, true
		}
	}
	return "", false
}

// EffectiveSeverity returns the native default severity and policy-adjusted
// effective severity for id. Unknown check IDs return ("", "").
func (p ResolvedPolicy) EffectiveSeverity(id ID) (defaultSev, effectiveSev Severity) {
	defaultSev, ok := p.lookupDefault(id)
	if !ok {
		return "", ""
	}
	if ov, hasOv := p.overrides[id]; hasOv {
		return defaultSev, ov
	}
	if p.strict && defaultSev == SeverityWarning {
		return defaultSev, SeverityError
	}
	return defaultSev, defaultSev
}

// Resolve validates policy against cat (falling back to extraLookup when
// non-nil) in deterministic sorted ID order and returns a [ResolvedPolicy] or
// [*InvalidOptionsError].
func Resolve(cat *Catalog, policy Policy, extraLookup func(ID) (Severity, bool)) (ResolvedPolicy, error) {
	res := ResolvedPolicy{
		cat:         cat,
		extraLookup: extraLookup,
		strict:      policy.Strict,
		overrides:   make(map[ID]Severity, len(policy.Overrides)),
	}
	if len(policy.Overrides) == 0 {
		return res, nil
	}
	keys := make([]ID, 0, len(policy.Overrides))
	for id := range policy.Overrides {
		keys = append(keys, id)
	}
	slices.Sort(keys)
	for _, id := range keys {
		rawSev := policy.Overrides[id]
		defSev, ok := res.lookupDefault(id)
		if !ok || (defSev == SeverityFatal && rawSev != SeverityFatal) {
			return ResolvedPolicy{}, &InvalidOptionsError{Check: id, Severity: string(rawSev)}
		}
		if defSev == SeverityFatal {
			res.overrides[id] = SeverityFatal
			continue
		}
		norm, valid := ParseOverrideSeverity(rawSev)
		if !valid {
			return ResolvedPolicy{}, &InvalidOptionsError{Check: id, Severity: string(rawSev)}
		}
		res.overrides[id] = norm
	}
	return res, nil
}

// Validate checks that policy is valid against cat and optional extraLookup.
func Validate(cat *Catalog, policy Policy, extraLookup func(ID) (Severity, bool)) error {
	_, err := Resolve(cat, policy, extraLookup)
	return err
}
