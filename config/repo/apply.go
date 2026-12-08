package repo

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/whitespace"
)

// ParseApplyWhitespaceAction parses a Git `--whitespace` / `apply.whitespace`
// mode name (`"nowarn"`, `"warn"`, `"fix"`, `"strip"`, `"error"`, or
// `"error-all"`, case-sensitive as in Git) into a [patch.WhitespaceAction].
func ParseApplyWhitespaceAction(value string) (patch.WhitespaceAction, bool) {
	switch value {
	case "nowarn":
		return patch.WhitespaceNowarn, true
	case "warn":
		return patch.WhitespaceWarn, true
	case "fix", "strip":
		return patch.WhitespaceFix, true
	case "error":
		return patch.WhitespaceError, true
	case "error-all":
		return patch.WhitespaceErrorAll, true
	default:
		return patch.WhitespaceNowarn, false
	}
}

// ParseApplyIgnoreWhitespace parses a Git `apply.ignoreWhitespace` value
// (`"no"`, `"false"`, `"never"`, `"none"`, or `"change"`, case-sensitive as in
// Git) into a [patch.WhitespaceMatch].
func ParseApplyIgnoreWhitespace(value string) (patch.WhitespaceMatch, bool) {
	switch value {
	case "no", "false", "never", "none":
		return patch.WhitespaceMatchExact, true
	case "change":
		return patch.WhitespaceMatchSpaceChange, true
	default:
		return patch.WhitespaceMatchExact, false
	}
}

// PatchApplyConfigInput supplies base [patch.ApplyOptions] and optional
// explicit whitespace overrides taking precedence over `apply.*` and
// `core.whitespace` in [TranslatePatchApplyConfig].
type PatchApplyConfigInput struct {
	Base             patch.ApplyOptions
	WhitespaceAction opt.Val[patch.WhitespaceAction]
	WhitespaceMatch  opt.Val[patch.WhitespaceMatch]
	WhitespaceRule   opt.Val[whitespace.Rule]
}

// DefaultPatchApplyConfigInput returns [PatchApplyConfigInput] initialized with
// [patch.DefaultApplyOptions].
func DefaultPatchApplyConfigInput() PatchApplyConfigInput {
	return PatchApplyConfigInput{
		Base: patch.DefaultApplyOptions(),
	}
}

// TranslatePatchApplyConfig translates `apply.whitespace`,
// `apply.ignoreWhitespace`, and `core.whitespace` from view into resolved
// [patch.ApplyOptions], letting explicit caller fields on `input.Base` take
// precedence while preserving `input.Base` when a configuration key is absent
// and retaining configuration origin data on invalid settings.
func TranslatePatchApplyConfig(
	view *config.View,
	input PatchApplyConfigInput,
) (patch.ApplyOptions, error) {
	out := input.Base

	var cfgWSAction patch.WhitespaceAction
	hasCfgWSAction := false
	var cfgWSMatch patch.WhitespaceMatch
	hasCfgWSMatch := false
	cfgWSRule, wsOrigin, err := TranslateWhitespaceCheckConfig(view)
	if err != nil {
		return patch.ApplyOptions{}, err
	}

	if view != nil {
		if entry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("apply", "", "whitespace"), config.SelectAllValues()); lErr != nil {
			return patch.ApplyOptions{}, lErr
		} else if ok {
			val, convErr := entry.StringValue()
			if convErr != nil {
				return patch.ApplyOptions{}, convErr
			}
			act, valid := ParseApplyWhitespaceAction(val)
			if !valid {
				return patch.ApplyOptions{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "apply.whitespace",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("unrecognized whitespace option %q", val),
				}
			}
			cfgWSAction = act
			hasCfgWSAction = true
		}

		if entry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("apply", "", "ignoreWhitespace"), config.SelectAllValues()); lErr != nil {
			return patch.ApplyOptions{}, lErr
		} else if ok {
			val, convErr := entry.StringValue()
			if convErr != nil {
				return patch.ApplyOptions{}, convErr
			}
			matchMode, valid := ParseApplyIgnoreWhitespace(val)
			if !valid {
				return patch.ApplyOptions{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "apply.ignoreWhitespace",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("unrecognized whitespace ignore option %q", val),
				}
			}
			cfgWSMatch = matchMode
			hasCfgWSMatch = true
		}
	}

	if act, ok := input.WhitespaceAction.Get(); ok {
		out.WhitespaceAction = act
	} else if hasCfgWSAction {
		out.WhitespaceAction = cfgWSAction
	} else if out.CheckOnly {
		out.WhitespaceAction = patch.WhitespaceNowarn
	}

	if m, ok := input.WhitespaceMatch.Get(); ok {
		out.WhitespaceMatch = m
	} else if hasCfgWSMatch {
		out.WhitespaceMatch = cfgWSMatch
	}

	if r, ok := input.WhitespaceRule.Get(); ok {
		out.WhitespaceRule = r
	} else if wsOrigin != nil {
		out.WhitespaceRule = cfgWSRule
	}

	if err := patch.ValidateApplyOptions(out); err != nil {
		return patch.ApplyOptions{}, err
	}
	return out, nil
}
