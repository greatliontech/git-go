package repo

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/driver"
)

// LogDiffMergesMode classifies the merge parent-comparison mode for
// `log.diffMerges` and explicit caller overrides.
type LogDiffMergesMode uint8

const (
	// LogDiffMergesUnset indicates no explicit merge-comparison override.
	LogDiffMergesUnset LogDiffMergesMode = iota
	// LogDiffMergesOff suppresses parent tree comparisons for merge commits (`off`, `none`).
	LogDiffMergesOff
	// LogDiffMergesFirstParent compares merge commits against their first parent (`first-parent`, `1`).
	LogDiffMergesFirstParent
	// LogDiffMergesSeparate compares merge commits against each parent in order (`separate`, default).
	LogDiffMergesSeparate
	// LogDiffMergesOn enables merge comparison using ConfiguredDiffMerges (`on`, `m`).
	LogDiffMergesOn
)

// Valid reports whether m is a recognized [LogDiffMergesMode].
func (m LogDiffMergesMode) Valid() bool {
	return m <= LogDiffMergesOn
}

// String returns the canonical Git spelling of m.
func (m LogDiffMergesMode) String() string {
	switch m {
	case LogDiffMergesUnset:
		return "unset"
	case LogDiffMergesOff:
		return "off"
	case LogDiffMergesFirstParent:
		return "first-parent"
	case LogDiffMergesSeparate:
		return "separate"
	case LogDiffMergesOn:
		return "on"
	default:
		return fmt.Sprintf("LogDiffMergesMode(%d)", uint8(m))
	}
}

// ParseLogDiffMergesValue parses a `log.diffMerges` string value over the
// current default mode (`currentDefault`, defaulting when unset to
// [LogDiffMergesSeparate]), returning `(resolved, unsupportedCombined, ok)`.
func ParseLogDiffMergesValue(value string, currentDefault LogDiffMergesMode) (mode LogDiffMergesMode, unsupported bool, ok bool) {
	if currentDefault == LogDiffMergesUnset || currentDefault == LogDiffMergesOn {
		currentDefault = LogDiffMergesSeparate
	}
	switch value {
	case "off", "none":
		return LogDiffMergesOff, false, true
	case "first-parent", "1":
		return LogDiffMergesFirstParent, false, true
	case "separate":
		return LogDiffMergesSeparate, false, true
	case "on", "m":
		return currentDefault, false, true
	case "c", "combined", "cc", "dense-combined", "r", "remerge":
		return LogDiffMergesUnset, true, false
	default:
		return LogDiffMergesUnset, false, false
	}
}

// TranslateLogHideRefs enforces the strict log `--exclude-hidden` section
// allowlist (`"fetch"`, `"receive"`, or `"uploadpack"`) and delegates to
// [TranslateHideRefRules] to extract ordered `transfer.hideRefs` and
// `<section>.hideRefs` rules from view.
func TranslateLogHideRefs(view *config.View, section string) ([]refpolicy.HideRefRule, error) {
	switch section {
	case "fetch", "receive", "uploadpack":
	default:
		return nil, &config.ConversionError{
			Type:   "hideRefs",
			Value:  section,
			Detail: fmt.Sprintf("invalid hideRefs section %q (want fetch, receive, or uploadpack)", section),
		}
	}
	return TranslateHideRefRules(view, section)
}

// LogConfigInput supplies store context and explicit caller-specified overrides
// that take precedence over configuration in [TranslateLogConfig].
type LogConfigInput struct {
	PrefixResolver    object.PrefixResolver
	ApproxObjectCount uint64
	Format            object.Format
	RawNamespace      string
	Grep              GrepConfigInput
	Render            PatchRenderConfigInput
	ShowRoot          opt.Toggle
	ShowSignature     opt.Toggle
	DiffMerges        opt.Val[LogDiffMergesMode]
	Follow            opt.Toggle
	Algorithm         opt.Val[lines.Algorithm]
	Detection         opt.Val[diff.GitDetectionOptions]
	AbbrevLen         opt.Val[int]
}

// DefaultLogConfigInput returns zero-initialized [LogConfigInput].
func DefaultLogConfigInput() LogConfigInput {
	return LogConfigInput{}
}

// LogConfigBundle holds the resolved compatibility history and inspection
// settings translated from `log.showRoot`, `log.showSignature`,
// `log.diffMerges`, `log.follow`, `grep.*`, `diff.renames`, `diff.renameLimit`,
// `diff.algorithm`, `diff.<driver>.*`, `core.abbrev`, `core.disambiguate`,
// `GIT_NAMESPACE`, and `hideRefs`.
//
// DiffMerges and Follow carry explicit caller overrides (`0` / `false` when not
// explicitly requested), whereas ConfiguredDiffMerges and ConfiguredFollow
// carry `log.diffMerges` and `log.follow` defaults so callers wire 1:1 into
// `porcelain/log.LogOptions` without losing rank.
type LogConfigBundle struct {
	ShowRoot                bool
	ShowSignature           bool
	DiffMerges              LogDiffMergesMode
	ConfiguredDiffMerges    LogDiffMergesMode
	HasConfiguredDiffMerges bool
	Follow                  bool
	ConfiguredFollow        bool
	NamespacePrefix         namespace.Prefix
	Grep                    GrepConfig
	LineDiff                LineDiffConfigBundle
	Detection               diff.GitDetectionOptions
	PatchRender             patch.RenderOptions
	QuotePath               bool
	Drivers                 map[string]driver.Driver
	Abbreviator             object.IDAbbreviator
	AbbrevLen               int
	DisambiguationHint      revision.DisambiguationHint
	HideRefsBySection       map[string][]refpolicy.HideRefRule
}

// TranslateLogConfig translates history and inspection settings from view into
// [LogConfigBundle], applying explicit caller overrides on input ahead of
// configuration.
func TranslateLogConfig(
	view *config.View,
	input LogConfigInput,
) (LogConfigBundle, error) {
	format := input.Format
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return LogConfigBundle{}, &object.InvalidIDError{Format: input.Format}
	}
	for _, fld := range [...]struct {
		name string
		val  opt.Toggle
	}{
		{"ShowRoot", input.ShowRoot},
		{"ShowSignature", input.ShowSignature},
		{"Follow", input.Follow},
	} {
		if !fld.val.Valid() {
			return LogConfigBundle{}, &config.ConversionError{
				Type:   fld.name,
				Value:  fld.val.String(),
				Detail: fmt.Sprintf("invalid %s toggle override %v", fld.name, fld.val),
			}
		}
	}
	if dm, ok := input.DiffMerges.Get(); ok && !dm.Valid() {
		return LogConfigBundle{}, &config.ConversionError{
			Type:   "DiffMerges",
			Value:  fmt.Sprint(dm),
			Detail: fmt.Sprintf("invalid DiffMerges override %v", dm),
		}
	}
	nsPrefix, err := ResolveNamespacePrefix(input.RawNamespace)
	if err != nil {
		return LogConfigBundle{}, err
	}

	grepCfg, err := TranslateGrepConfig(view, input.Grep)
	if err != nil {
		return LogConfigBundle{}, err
	}
	lineDiff, err := TranslateLineDiffConfig(view)
	if err != nil {
		return LogConfigBundle{}, err
	}
	det, err := TranslateDetectionConfig(view, false)
	if err != nil {
		return LogConfigBundle{}, err
	}
	render, quotePath, err := TranslatePatchRenderConfig(view, input.Render)
	if err != nil {
		return LogConfigBundle{}, err
	}
	drivers, err := TranslateDiffDriversConfig(view)
	if err != nil {
		return LogConfigBundle{}, err
	}
	abbr, abbrevLen, _, err := TranslateAbbrevConfig(view, input.PrefixResolver, input.ApproxObjectCount, format)
	if err != nil {
		return LogConfigBundle{}, err
	}
	disambig, _, err := TranslateDisambiguateConfig(view)
	if err != nil {
		return LogConfigBundle{}, err
	}

	out := LogConfigBundle{
		ShowRoot:             true,
		ShowSignature:        false,
		ConfiguredDiffMerges: LogDiffMergesSeparate,
		NamespacePrefix:      nsPrefix,
		Grep:                 grepCfg,
		LineDiff:             lineDiff,
		Detection:            det,
		PatchRender:          render,
		QuotePath:            quotePath,
		Drivers:              drivers,
		Abbreviator:          abbr,
		AbbrevLen:            abbrevLen,
		DisambiguationHint:   disambig,
		HideRefsBySection:    make(map[string][]refpolicy.HideRefRule, 3),
	}

	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("log", "", "showRoot"), config.SelectAllValues()); err != nil {
			return LogConfigBundle{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return LogConfigBundle{}, convErr
			}
			out.ShowRoot = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("log", "", "showSignature"), config.SelectAllValues()); err != nil {
			return LogConfigBundle{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return LogConfigBundle{}, convErr
			}
			out.ShowSignature = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("log", "", "follow"), config.SelectAllValues()); err != nil {
			return LogConfigBundle{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return LogConfigBundle{}, convErr
			}
			out.ConfiguredFollow = b
		}

		entries, _, err := config.LookupAllEffective(*view, config.MustNewKey("log", "", "diffMerges"), config.SelectAllValues())
		if err != nil {
			return LogConfigBundle{}, err
		}
		curDefault := LogDiffMergesSeparate
		for _, entry := range entries {
			val, convErr := entry.StringValue()
			if convErr != nil {
				return LogConfigBundle{}, convErr
			}
			m, unsupported, valid := ParseLogDiffMergesValue(val, curDefault)
			if !valid {
				reason := fmt.Sprintf("unknown log.diffMerges value %q", val)
				if unsupported {
					reason = fmt.Sprintf("unsupported multi-parent combined/remerge mode %q in log.diffMerges", val)
				}
				return LogConfigBundle{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "log.diffMerges",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: reason,
				}
			}
			curDefault = m
			out.ConfiguredDiffMerges = m
			out.HasConfiguredDiffMerges = true
		}

		for _, sec := range []string{"fetch", "receive", "uploadpack"} {
			rules, hErr := TranslateLogHideRefs(view, sec)
			if hErr != nil {
				return LogConfigBundle{}, hErr
			}
			if len(rules) > 0 {
				out.HideRefsBySection[sec] = rules
			}
		}
	}

	if v, ok := input.ShowRoot.Get(); ok {
		out.ShowRoot = v
	}
	if v, ok := input.ShowSignature.Get(); ok {
		out.ShowSignature = v
	}
	if v, ok := input.Follow.Get(); ok {
		out.Follow = v
		if !v {
			out.ConfiguredFollow = false
		}
	}
	if dm, ok := input.DiffMerges.Get(); ok {
		if dm == LogDiffMergesUnset {
			out.DiffMerges = LogDiffMergesOn
		} else {
			out.DiffMerges = dm
		}
	}
	if alg, ok := input.Algorithm.Get(); ok {
		out.LineDiff.ConfiguredAlgorithm = alg
	}
	if detOv, ok := input.Detection.Get(); ok {
		out.Detection = detOv
	}
	if abbrevOv, ok := input.AbbrevLen.Get(); ok {
		abbrOverride, aErr := object.NewIDAbbreviator(input.PrefixResolver, abbrevOv, input.ApproxObjectCount, format)
		if aErr != nil {
			return LogConfigBundle{}, aErr
		}
		out.AbbrevLen = abbrevOv
		out.Abbreviator = abbrOverride
	}

	return out, nil
}
