package config

import (
	"errors"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/transport/urlpolicy"
)

func mapURLNormError(rawInput string, err error) error {
	redacted := urlpolicy.RedactURL(rawInput)
	var ne *urlpolicy.URLNormalizeError
	if errors.As(err, &ne) && ne != nil {
		return &ConversionError{
			Type:   "url",
			Value:  redacted,
			Detail: ne.Detail,
			Err:    err,
		}
	}
	return &ConversionError{
		Type:   "url",
		Value:  redacted,
		Detail: urlpolicy.RedactInlineURLs(err.Error()),
		Err:    err,
	}
}

// NormalizeURL normalizes rawURL for URL-scoped configuration matching (without
// allowing '*' wildcards in the host).
func NormalizeURL(rawURL string) (urlpolicy.NormalizedURL, error) {
	u, err := urlpolicy.NormalizeURL(rawURL)
	if err != nil {
		return urlpolicy.NormalizedURL{}, mapURLNormError(rawURL, err)
	}
	return u, nil
}

// NormalizeURLPattern normalizes rawPattern as a URL configuration pattern
// (allowing '*' wildcards in the host).
func NormalizeURLPattern(rawPattern string) (urlpolicy.NormalizedURL, error) {
	u, err := urlpolicy.NormalizeURLPattern(rawPattern)
	if err != nil {
		return urlpolicy.NormalizedURL{}, mapURLNormError(rawPattern, err)
	}
	return u, nil
}

// MatchURL matches a normalized configuration pattern URL against a normalized
// target URL using URL-scoped configuration specificity rules.
func MatchURL(target, pattern urlpolicy.NormalizedURL) (urlpolicy.URLMatch, bool) {
	return urlpolicy.MatchURL(target, pattern)
}

// LookupURL resolves section.name against rawURL across entries using URL match
// specificity rules. The returned entry has its Key set to the two-level
// section.name key while preserving the winning entry's Value, Valueless, and
// Origin.
func LookupURL(entries []Entry, k Key, rawURL string) (Entry, bool, error) {
	validKey, err := k.Validate()
	if err != nil {
		return Entry{}, false, err
	}
	if validKey.HasSubsection() {
		return Entry{}, false, &InvalidKeyError{
			Input:  validKey.String(),
			Reason: "URL lookup key must not contain a subsection",
		}
	}
	target, err := NormalizeURL(rawURL)
	if err != nil {
		return Entry{}, false, err
	}

	section := validKey.Section()
	name := validKey.Name()
	synthKey, err := NewKey(section, "", name)
	if err != nil {
		return Entry{}, false, err
	}

	var (
		bestEntry Entry
		bestMatch urlpolicy.URLMatch
		found     bool
	)
	for _, entry := range entries {
		entryKey, kErr := entry.Key.Validate()
		if kErr != nil {
			continue
		}
		if entryKey.Section() != section || entryKey.Name() != name {
			continue
		}
		var matched urlpolicy.URLMatch
		if entryKey.HasSubsection() {
			pat, pErr := NormalizeURLPattern(entryKey.Subsection())
			if pErr != nil {
				continue
			}
			var ok bool
			matched, ok = MatchURL(target, pat)
			if !ok {
				continue
			}
		}
		if !found || matched.Compare(bestMatch) >= 0 {
			found = true
			bestMatch = matched
			bestEntry = Entry{
				Key:       synthKey,
				Value:     entry.Value,
				Valueless: entry.Valueless,
				Origin:    entry.Origin,
			}
		}
	}
	return bestEntry, found, nil
}

// LookupURLSection resolves all keys under section (a top-level section name
// without subsection) against rawURL across entries, returning the winning
// entry for each key in lexicographical key order.
func LookupURLSection(entries []Entry, section string, rawURL string) ([]Entry, error) {
	secKey, err := ParseSection(section)
	if err != nil {
		return nil, err
	}
	if secKey.HasSubsection() {
		return nil, &InvalidKeyError{
			Input:     section,
			IsSection: true,
			Reason:    "URL section lookup must not contain a subsection",
		}
	}
	target, err := NormalizeURL(rawURL)
	if err != nil {
		return nil, err
	}

	sec := secKey.Section()
	type candidate struct {
		entry Entry
		match urlpolicy.URLMatch
	}
	byKey := make(map[string]candidate)

	for _, entry := range entries {
		entryKey, kErr := entry.Key.Validate()
		if kErr != nil {
			continue
		}
		if entryKey.Section() != sec {
			continue
		}
		var matched urlpolicy.URLMatch
		if entryKey.HasSubsection() {
			pat, pErr := NormalizeURLPattern(entryKey.Subsection())
			if pErr != nil {
				continue
			}
			var ok bool
			matched, ok = MatchURL(target, pat)
			if !ok {
				continue
			}
		}
		varName := entryKey.Name()
		synthKey, kErr := NewKey(sec, "", varName)
		if kErr != nil {
			continue
		}
		existing, exists := byKey[varName]
		if !exists || matched.Compare(existing.match) >= 0 {
			byKey[varName] = candidate{
				entry: Entry{
					Key:       synthKey,
					Value:     entry.Value,
					Valueless: entry.Valueless,
					Origin:    entry.Origin,
				},
				match: matched,
			}
		}
	}

	if len(byKey) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(byKey))
	for name := range byKey {
		names = append(names, name)
	}
	slices.Sort(names)

	out := make([]Entry, 0, len(names))
	for _, name := range names {
		out = append(out, byKey[name].entry)
	}
	return out, nil
}

// URLRewriteRule describes one `url.<base>.insteadOf` or
// `url.<base>.pushInsteadOf` prefix-rewrite rule translated from configuration.
type URLRewriteRule struct {
	Base    string
	Prefix  string
	Key     Key
	Origin  Origin
	ForPush bool
}

// TranslateURLRewrites extracts all `url.<base>.insteadOf` and
// `url.<base>.pushInsteadOf` rules from view grouped by target base in
// first-appearance order, rejecting valueless entries with [*ConversionError]
// (`ErrInvalidConfig`).
func TranslateURLRewrites(view View) (insteadOf, pushInsteadOf []URLRewriteRule, err error) {
	type baseBucket struct {
		base  string
		rules []URLRewriteRule
	}
	var fetchBuckets, pushBuckets []baseBucket
	appendBucket := func(buckets *[]baseBucket, rule URLRewriteRule) {
		for i := range *buckets {
			if (*buckets)[i].base == rule.Base {
				(*buckets)[i].rules = append((*buckets)[i].rules, rule)
				return
			}
		}
		*buckets = append(*buckets, baseBucket{
			base:  rule.Base,
			rules: []URLRewriteRule{rule},
		})
	}

	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "url" || !entry.Key.HasSubsection() {
			continue
		}
		base := entry.Key.Subsection()
		switch entry.Key.Name() {
		case "insteadof":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, nil, vErr
			}
			appendBucket(&fetchBuckets, URLRewriteRule{
				Base:    base,
				Prefix:  val,
				Key:     entry.Key,
				Origin:  entry.Origin,
				ForPush: false,
			})
		case "pushinsteadof":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, nil, vErr
			}
			appendBucket(&pushBuckets, URLRewriteRule{
				Base:    base,
				Prefix:  val,
				Key:     entry.Key,
				Origin:  entry.Origin,
				ForPush: true,
			})
		}
	}
	for _, b := range fetchBuckets {
		insteadOf = append(insteadOf, b.rules...)
	}
	for _, b := range pushBuckets {
		pushInsteadOf = append(pushInsteadOf, b.rules...)
	}
	return insteadOf, pushInsteadOf, nil
}

// RewriteURL applies the longest-matching prefix rule in rules to rawURL (with
// ties broken in favor of the first matching rule in rules), returning the
// rewritten URL, the winning rule's indirect [urlpolicy.Origin] provenance, and
// whether a rule matched.
func RewriteURL(rawURL string, rules []URLRewriteRule) (rewritten string, origin urlpolicy.Origin, changed bool) {
	bestIdx := -1
	bestLen := -1
	for i, rule := range rules {
		if strings.HasPrefix(rawURL, rule.Prefix) && len(rule.Prefix) > bestLen {
			bestIdx = i
			bestLen = len(rule.Prefix)
		}
	}
	if bestIdx < 0 {
		return rawURL, urlpolicy.Origin{}, false
	}
	r := rules[bestIdx]
	keyLabel := "url.*.insteadof"
	if r.ForPush {
		keyLabel = "url.*.pushinsteadof"
	}
	return r.Base + rawURL[len(r.Prefix):], urlpolicy.Origin{
		Kind:   urlpolicy.OriginRemoteConfig,
		Source: r.Origin.Name,
		Key:    keyLabel,
		Base:   rawURL,
	}, true
}
