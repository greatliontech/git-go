package repo

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/git-go/rules/submodule"
)

// PorcelainDiffConfigInput supplies caller-specified overrides that take
// precedence over `diff.*` configuration keys in
// [TranslatePorcelainDiffConfig].
type PorcelainDiffConfigInput struct {
	Render           PatchRenderConfigInput
	Relative         opt.Toggle
	AutoRefreshIndex opt.Toggle
	IgnoreSubmodules opt.Val[submodule.IgnoreMode]
	Algorithm        opt.Val[lines.Algorithm]
	Detection        opt.Val[diff.GitDetectionOptions]
}

// DefaultPorcelainDiffConfigInput returns zero-initialized
// [PorcelainDiffConfigInput].
func DefaultPorcelainDiffConfigInput() PorcelainDiffConfigInput {
	return PorcelainDiffConfigInput{}
}

// PorcelainDiffConfigBundle holds the resolved compatibility diff settings
// translated from `diff.relative`, `diff.ignoreSubmodules`,
// `submodule.<name>.ignore`, `diff.autoRefreshIndex`, and the comparison,
// line-diff, and patch configuration keys.
//
// IgnoreSubmodules carries an explicit caller override (rank 1, zero when not
// explicitly overridden), while ConfiguredIgnoreSubmodules carries the
// `diff.ignoreSubmodules` default (rank 4, overridden by
// `submodule.<name>.ignore` and `.gitmodules`).
type PorcelainDiffConfigBundle struct {
	Relative                      bool
	AutoRefreshIndex              bool
	IgnoreSubmodules              submodule.IgnoreMode
	ConfiguredIgnoreSubmodules    submodule.IgnoreMode
	HasConfiguredIgnoreSubmodules bool
	PerSubmoduleIgnore            map[string]submodule.IgnoreMode
	LineDiff                      LineDiffConfigBundle
	Detection                     diff.GitDetectionOptions
	PatchRender                   patch.RenderOptions
	QuotePath                     bool
	BinaryCompression             int
	Drivers                       map[string]driver.Driver
	Dirstat                       content.DirstatOptions
	WhitespaceRule                whitespace.Rule
}

// DefaultPorcelainDiffConfigBundle returns [PorcelainDiffConfigBundle]
// initialized with standard Git diff defaults (`Relative: false`,
// `AutoRefreshIndex: true`, `IgnoreSubmodules: 0`,
// `ConfiguredIgnoreSubmodules: submodule.IgnoreUntracked`).
func DefaultPorcelainDiffConfigBundle() PorcelainDiffConfigBundle {
	lineDiff, _ := TranslateLineDiffConfig(nil)
	det, _ := TranslateDetectionConfig(nil, false)
	render, quotePath, _ := TranslatePatchRenderConfig(nil, PatchRenderConfigInput{})
	return PorcelainDiffConfigBundle{
		Relative:                   false,
		AutoRefreshIndex:           true,
		ConfiguredIgnoreSubmodules: submodule.IgnoreUntracked,
		PerSubmoduleIgnore:         make(map[string]submodule.IgnoreMode),
		LineDiff:                   lineDiff,
		Detection:                  det,
		PatchRender:                render,
		QuotePath:                  quotePath,
		BinaryCompression:          DefaultLooseBinaryCompression,
		Drivers:                    make(map[string]driver.Driver),
		Dirstat:                    content.DefaultDirstatOptions(),
		WhitespaceRule:             whitespace.DefaultRule(),
	}
}

// TranslatePorcelainDiffConfig translates `diff.relative`,
// `diff.ignoreSubmodules`, `submodule.<name>.ignore`, and
// `diff.autoRefreshIndex` together with the comparison, line-diff, and patch
// configuration keys from view, applying explicit caller overrides on input
// ahead of configuration.
func TranslatePorcelainDiffConfig(
	view *config.View,
	input PorcelainDiffConfigInput,
) (PorcelainDiffConfigBundle, error) {
	for _, fld := range [...]struct {
		name string
		val  opt.Toggle
	}{
		{"Relative", input.Relative},
		{"AutoRefreshIndex", input.AutoRefreshIndex},
	} {
		if !fld.val.Valid() {
			return PorcelainDiffConfigBundle{}, &config.ConversionError{
				Type:   fld.name,
				Value:  fld.val.String(),
				Detail: fmt.Sprintf("invalid %s toggle override %v", fld.name, fld.val),
			}
		}
	}
	if ign, ok := input.IgnoreSubmodules.Get(); ok && ign != 0 && !ign.Valid() {
		return PorcelainDiffConfigBundle{}, &config.ConversionError{
			Type:   "IgnoreSubmodules",
			Value:  fmt.Sprint(ign),
			Detail: fmt.Sprintf("invalid IgnoreSubmodules override %v", ign),
		}
	}
	out := DefaultPorcelainDiffConfigBundle()

	lineDiff, err := TranslateLineDiffConfig(view)
	if err != nil {
		return PorcelainDiffConfigBundle{}, err
	}
	out.LineDiff = lineDiff

	det, err := TranslateDetectionConfig(view, false)
	if err != nil {
		return PorcelainDiffConfigBundle{}, err
	}
	out.Detection = det

	render, quotePath, err := TranslatePatchRenderConfig(view, input.Render)
	if err != nil {
		return PorcelainDiffConfigBundle{}, err
	}
	out.PatchRender = render
	out.QuotePath = quotePath

	compLvl, _, err := TranslateBinaryCompressionConfig(view)
	if err != nil {
		return PorcelainDiffConfigBundle{}, err
	}
	out.BinaryCompression = compLvl

	drivers, err := TranslateDiffDriversConfig(view)
	if err != nil {
		return PorcelainDiffConfigBundle{}, err
	}
	out.Drivers = drivers

	dirstatOpts, _, err := TranslateDirstatConfig(view)
	if err != nil {
		return PorcelainDiffConfigBundle{}, err
	}
	out.Dirstat = dirstatOpts

	wsRule, _, err := TranslateWhitespaceCheckConfig(view)
	if err != nil {
		return PorcelainDiffConfigBundle{}, err
	}
	out.WhitespaceRule = wsRule

	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "relative"), config.SelectAllValues()); err != nil {
			return PorcelainDiffConfigBundle{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return PorcelainDiffConfigBundle{}, convErr
			}
			out.Relative = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "autoRefreshIndex"), config.SelectAllValues()); err != nil {
			return PorcelainDiffConfigBundle{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return PorcelainDiffConfigBundle{}, convErr
			}
			out.AutoRefreshIndex = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("diff", "", "ignoreSubmodules"), config.SelectAllValues()); err != nil {
			return PorcelainDiffConfigBundle{}, err
		} else if ok {
			val, convErr := entry.StringValue()
			if convErr != nil {
				return PorcelainDiffConfigBundle{}, convErr
			}
			lvl, valid := submodule.ParseIgnoreMode(val)
			if !valid {
				return PorcelainDiffConfigBundle{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "diff.ignoreSubmodules",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("unknown diff.ignoreSubmodules value %q (want none, untracked, dirty, or all)", val),
				}
			}
			out.ConfiguredIgnoreSubmodules = lvl
			out.HasConfiguredIgnoreSubmodules = true
		}

		entries, _ := view.Entries()
		for _, entry := range entries {
			if entry.Key.Section() != "submodule" || !entry.Key.HasSubsection() || !strings.EqualFold(entry.Key.Name(), "ignore") {
				continue
			}
			val, convErr := entry.StringValue()
			if convErr != nil {
				return PorcelainDiffConfigBundle{}, convErr
			}
			lvl, valid := submodule.ParseIgnoreMode(val)
			if !valid {
				return PorcelainDiffConfigBundle{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "submodule.<name>.ignore",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("unknown %s value %q (want none, untracked, dirty, or all)", entry.Key.String(), val),
				}
			}
			out.PerSubmoduleIgnore[entry.Key.Subsection()] = lvl
		}
	}

	if v, ok := input.Relative.Get(); ok {
		out.Relative = v
	}
	if v, ok := input.AutoRefreshIndex.Get(); ok {
		out.AutoRefreshIndex = v
	}
	if ign, ok := input.IgnoreSubmodules.Get(); ok {
		if ign == 0 {
			out.IgnoreSubmodules = submodule.IgnoreUntracked
		} else {
			out.IgnoreSubmodules = ign
		}
	}
	if alg, ok := input.Algorithm.Get(); ok {
		out.LineDiff.ConfiguredAlgorithm = alg
	}
	if detOv, ok := input.Detection.Get(); ok {
		out.Detection = detOv
	}

	return out, nil
}
