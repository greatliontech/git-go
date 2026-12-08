package repo

import (
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

// ParseEntryExpiryDate converts e to a [gitdate.ExpiryCutoff] using the
// evaluation instant and timezone carried by now.
func ParseEntryExpiryDate(e config.Entry, now time.Time) (gitdate.ExpiryCutoff, error) {
	if e.Valueless {
		return gitdate.ExpiryCutoff{}, &config.ConversionError{
			Key:       e.Key,
			Type:      "expiry-date",
			Valueless: true,
			Origin:    e.Origin,
			Detail:    "missing value for expiry-date config key",
		}
	}
	cutoff, err := gitdate.ParseExpiryDate(e.Value, now)
	if err != nil {
		return gitdate.ExpiryCutoff{}, &config.ConversionError{
			Key:       e.Key,
			Type:      "expiry-date",
			Value:     e.Value,
			Valueless: e.Valueless,
			Origin:    e.Origin,
			Detail:    err.Error(),
			Err:       err,
		}
	}
	return cutoff, nil
}

// ReflogExpiryRule holds the reachable and unreachable expiry cutoffs for a
// reference name or pattern.
//
// When Matcher is non-nil, Matcher.Match(refName) decides whether the rule
// applies; otherwise Pattern is compared for exact string equality with refName.
type ReflogExpiryRule struct {
	Pattern           string
	Matcher           pattern.Matcher
	Expire            gitdate.ExpiryCutoff
	ExpireUnreachable gitdate.ExpiryCutoff
}

// ReflogExpirySchedule resolves default and per-pattern (`gc.<pattern>.reflogExpire*`)
// reflog expiry cutoffs.
type ReflogExpirySchedule struct {
	DefaultExpire            gitdate.ExpiryCutoff
	DefaultExpireUnreachable gitdate.ExpiryCutoff
	Rules                    []ReflogExpiryRule
}

// ForRef returns the effective reachable and unreachable [gitdate.ExpiryCutoff]
// for refName. Rules are evaluated in order and the first matching rule wins,
// supplying both Expire and ExpireUnreachable; when no rule matches,
// DefaultExpire and DefaultExpireUnreachable are returned.
func (s ReflogExpirySchedule) ForRef(refName reference.Name) (expire, expireUnreachable gitdate.ExpiryCutoff) {
	target := refName.String()
	for _, r := range s.Rules {
		if matchReflogRule(r, target) {
			return r.Expire, r.ExpireUnreachable
		}
	}
	return s.DefaultExpire, s.DefaultExpireUnreachable
}

func matchReflogRule(r ReflogExpiryRule, ref string) bool {
	if r.Matcher != nil {
		return r.Matcher.Match(ref)
	}
	return r.Pattern == ref
}

// TranslateReflogExpiry translates `gc.reflogExpire` (default `"90.days.ago"`),
// `gc.reflogExpireUnreachable` (default `"30.days.ago"`), and per-pattern
// `gc.<pattern>.reflogExpire` / `gc.<pattern>.reflogExpireUnreachable` from
// view.
//
// Multiple settings sharing the exact same `<pattern>` subsection are coalesced
// into a single rule at the first-seen `<pattern>` position, with unset fields
// on a pattern rule defaulting to [gitdate.ExpiryNever]. When no explicit
// `gc."refs/stash"` rule is configured, a trailing exact `"refs/stash"` rule
// with `(ExpiryNever, ExpiryNever)` is appended so unconfigured stash reflogs
// never expire unless matched by an earlier `gc.<pattern>` rule.
func TranslateReflogExpiry(
	view *config.View,
	now time.Time,
) (ReflogExpirySchedule, error) {
	defExp, err := ResolveExpirySetting(view, "gc", "", "reflogExpire", "90.days.ago", now)
	if err != nil {
		return ReflogExpirySchedule{}, err
	}
	defUnreach, err := ResolveExpirySetting(view, "gc", "", "reflogExpireUnreachable", "30.days.ago", now)
	if err != nil {
		return ReflogExpirySchedule{}, err
	}
	sched := ReflogExpirySchedule{
		DefaultExpire:            defExp,
		DefaultExpireUnreachable: defUnreach,
	}
	var ruleIdxByPattern map[string]int
	if view != nil {
		ruleIdxByPattern = make(map[string]int)
		entries, _ := view.Entries()
		for _, entry := range entries {
			if entry.Key.Section() != "gc" || !entry.Key.HasSubsection() {
				continue
			}
			varName := entry.Key.Name()
			if varName != "reflogexpire" && varName != "reflogexpireunreachable" {
				continue
			}
			cutoff, convErr := ParseEntryExpiryDate(entry, now)
			if convErr != nil {
				return ReflogExpirySchedule{}, convErr
			}
			sub := entry.Key.Subsection()
			idx, exists := ruleIdxByPattern[sub]
			if !exists {
				idx = len(sched.Rules)
				ruleIdxByPattern[sub] = idx
				sched.Rules = append(sched.Rules, ReflogExpiryRule{
					Pattern:           sub,
					Matcher:           wildmatch.Compile(sub, wildmatch.Options{}),
					Expire:            gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
					ExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
				})
			}
			if varName == "reflogexpire" {
				sched.Rules[idx].Expire = cutoff
			} else {
				sched.Rules[idx].ExpireUnreachable = cutoff
			}
		}
	}
	if _, hasExplicitStash := ruleIdxByPattern["refs/stash"]; !hasExplicitStash {
		sched.Rules = append(sched.Rules, ReflogExpiryRule{
			Pattern:           "refs/stash",
			Expire:            gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
			ExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever},
		})
	}
	return sched, nil
}

// ResolveExpirySetting looks up `<section>[.<subsection>].<name>` in view and
// converts it via [ParseEntryExpiryDate], falling back to parsing defaultSpec
// via [gitdate.ParseExpiryDate] when view is nil or the key is unset.
func ResolveExpirySetting(
	view *config.View,
	section, subsection, name, defaultSpec string,
	now time.Time,
) (gitdate.ExpiryCutoff, error) {
	key, err := config.NewKey(section, subsection, name)
	if err != nil {
		return gitdate.ExpiryCutoff{}, err
	}
	if view != nil {
		entry, ok, _, err := config.LookupEffective(*view, key, config.SelectAllValues())
		if err != nil {
			return gitdate.ExpiryCutoff{}, err
		}
		if ok {
			return ParseEntryExpiryDate(entry, now)
		}
	}
	cutoff, err := gitdate.ParseExpiryDate(defaultSpec, now)
	if err != nil {
		return gitdate.ExpiryCutoff{}, &config.ConversionError{
			Key:    key,
			Type:   "expiry-date",
			Value:  defaultSpec,
			Detail: err.Error(),
			Err:    err,
		}
	}
	return cutoff, nil
}
