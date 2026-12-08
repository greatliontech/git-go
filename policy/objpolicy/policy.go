package objpolicy

import (
	"maps"
	"strconv"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
)

// ValidationReport carries the findings from raw object checking.
type ValidationReport struct {
	Format       object.Format
	Kind         object.Kind
	DeclaredType string
	Findings     []CheckFinding
}

// FindingsFor returns all findings in r.Findings for id.
func (r ValidationReport) FindingsFor(id check.ID) []CheckFinding {
	var out []CheckFinding
	for _, f := range r.Findings {
		if f.Check == id {
			out = append(out, f)
		}
	}
	return out
}

// Passed reports whether r has no findings.
func (r ValidationReport) Passed() bool { return len(r.Findings) == 0 }

// Options configures strictness, per-check severity overrides, largePathname limits,
// and custom Rules for raw-object checking, object validation, and store admission.
//
// LargePathnameLimit is a plain byte-length threshold where 0 means literal 0
// (rejecting or flagging any non-empty tree entry component). Use [DefaultOptions],
// [GitDefaultOptions], or [StrictFsckOptions] for [DefaultLargePathnameLimit] (4096).
type Options struct {
	Strict             bool
	Overrides          map[check.ID]check.Severity
	LargePathnameLimit int64
	Registry           *Registry
}

// ToCheckPolicy projects o's Strict and Overrides fields into a [check.Policy].
func (o Options) ToCheckPolicy() check.Policy {
	return check.Policy{
		Strict:    o.Strict,
		Overrides: maps.Clone(o.Overrides),
	}
}

type resolvedCheckPolicy struct {
	resolved           check.ResolvedPolicy
	largePathnameLimit int64
	registry           *Registry
}

func lookupCheckDefaultSeverity(id check.ID, reg *Registry) (check.Severity, bool) {
	if sev, ok := DefaultCheckSeverity(id); ok {
		return sev, true
	}
	if rule, ok := reg.LookupCustomRule(id); ok {
		return rule.DefaultSeverity(), true
	}
	return "", false
}

func resolveCheckPolicy(policy Options) (resolvedCheckPolicy, error) {
	if policy.LargePathnameLimit < 0 {
		return resolvedCheckPolicy{}, &check.InvalidOptionsError{
			Check:  CheckLargePathname,
			Detail: "LargePathnameLimit must be non-negative (" + strconv.FormatInt(policy.LargePathnameLimit, 10) + ")",
		}
	}
	var extra func(check.ID) (check.Severity, bool)
	if policy.Registry != nil {
		extra = func(id check.ID) (check.Severity, bool) {
			if rule, ok := policy.Registry.LookupCustomRule(id); ok {
				return rule.DefaultSeverity(), true
			}
			return "", false
		}
	}
	resolved, err := check.Resolve(Catalog(), policy.ToCheckPolicy(), extra)
	if err != nil {
		return resolvedCheckPolicy{}, err
	}
	return resolvedCheckPolicy{
		resolved:           resolved,
		largePathnameLimit: policy.LargePathnameLimit,
		registry:           policy.Registry,
	}, nil
}

func (p resolvedCheckPolicy) effectiveSeverity(id check.ID) (defaultSev, effectiveSev check.Severity) {
	if def, eff := p.resolved.EffectiveSeverity(id); def != "" {
		return def, eff
	}
	defaultSev, ok := lookupCheckDefaultSeverity(id, p.registry)
	if !ok {
		return "", ""
	}
	if p.resolved.Strict() && defaultSev == check.SeverityWarning {
		return defaultSev, check.SeverityError
	}
	return defaultSev, defaultSev
}

// ResolvedPolicy holds pre-validated [Options] ready for per-check severity evaluation.
type ResolvedPolicy struct {
	inner resolvedCheckPolicy
}

// EffectiveSeverity returns the native default and policy-adjusted effective severity for id.
func (p ResolvedPolicy) EffectiveSeverity(id check.ID) (defaultSev, effectiveSev check.Severity) {
	return p.inner.effectiveSeverity(id)
}

// ResolveSeverityPolicy validates policy and returns a [ResolvedPolicy], or [*check.InvalidOptionsError] on invalid options.
func ResolveSeverityPolicy(policy Options) (ResolvedPolicy, error) {
	res, err := resolveCheckPolicy(policy)
	if err != nil {
		return ResolvedPolicy{}, err
	}
	return ResolvedPolicy{inner: res}, nil
}

// ValidateSeverityPolicy validates policy and returns [*check.InvalidOptionsError] on invalid options.
func ValidateSeverityPolicy(policy Options) error {
	_, err := resolveCheckPolicy(policy)
	return err
}
