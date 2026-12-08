package repo

import (
	"strconv"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/describe"
)

// ClampDescribeCandidates clamps an integer candidate limit to a non-negative
// value, mapping negative values to 0 (exact-match mode) while preserving all
// non-negative candidate limits.
func ClampDescribeCandidates(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// TranslateDescribeOptions constructs [describe.Options] initialized from
// [describe.DefaultOptions] with `core.abbrev` resolved via
// [TranslateAbbrevConfig].
//
// Only `core.abbrev` is consulted (`describe.abbrev` is ignored); callers can
// apply an explicit abbreviation-length override on top via
// [ApplyExplicitDescribeAbbrev].
func TranslateDescribeOptions(
	view *config.View,
	resolver object.PrefixResolver,
	approxObjectCount uint64,
	format object.Format,
) (describe.Options, *config.Origin, error) {
	abbr, _, origin, err := TranslateAbbrevConfig(view, resolver, approxObjectCount, format)
	if err != nil {
		return describe.Options{}, origin, err
	}
	opts := describe.DefaultOptions()
	opts.Abbreviator = abbr
	return opts, origin, nil
}

// ApplyExplicitDescribeAbbrev returns a copy of base with an explicit
// non-negative abbreviation length override applied.
//
// When abbrevLen == 0, it sets SuppressSuffix = true and Abbreviator = nil.
// When abbrevLen > 0, it validates abbrevLen against format via
// [object.NewIDAbbreviator] (preserving resolver and approxObjectCount),
// setting SuppressSuffix = false and Abbreviator to the resulting abbreviator.
// Negative abbrevLen fails with [*describe.InvalidOptionsError].
func ApplyExplicitDescribeAbbrev(
	base describe.Options,
	resolver object.PrefixResolver,
	approxObjectCount uint64,
	format object.Format,
	abbrevLen int,
) (describe.Options, error) {
	if abbrevLen < 0 {
		return describe.Options{}, &describe.InvalidOptionsError{
			Option: "AbbrevLen",
			Value:  strconv.Itoa(abbrevLen),
			Reason: "explicit abbreviation length must be non-negative",
		}
	}
	out := base
	if abbrevLen == 0 {
		out.SuppressSuffix = true
		out.Abbreviator = nil
		return out, nil
	}
	abbr, err := object.NewIDAbbreviator(resolver, abbrevLen, approxObjectCount, format)
	if err != nil {
		return describe.Options{}, &describe.InvalidOptionsError{
			Option: "AbbrevLen",
			Value:  strconv.Itoa(abbrevLen),
			Reason: err.Error(),
			Cause:  err,
		}
	}
	out.SuppressSuffix = false
	out.Abbreviator = abbr
	return out, nil
}
