package repo

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
)

// AMConfig holds resolved `am.threeWay`, `am.keepcr`, and `am.messageid` values
// alongside composed mail-reading and patch-application options.
type AMConfig struct {
	ThreeWay  bool
	KeepCR    bool
	MessageID bool
	MailInfo  MailInfoConfig
	Apply     patch.ApplyOptions
}

// DefaultAMConfig returns standard `am` configuration defaults
// (`ThreeWay: false`, `KeepCR: false`, `MessageID: false`,
// [DefaultMailInfoConfig], and [patch.DefaultApplyOptions]).
func DefaultAMConfig() AMConfig {
	return AMConfig{
		MailInfo: DefaultMailInfoConfig(),
		Apply:    patch.DefaultApplyOptions(),
	}
}

// AMConfigInput supplies optional caller overrides for [TranslateAMConfig].
type AMConfigInput struct {
	ThreeWay  opt.Toggle
	KeepCR    opt.Toggle
	MessageID opt.Toggle
	MailInfo  MailInfoConfigInput
	Apply     PatchApplyConfigInput
}

// DefaultAMConfigInput returns [AMConfigInput] initialized with
// [DefaultMailInfoConfigInput] and [DefaultPatchApplyConfigInput].
func DefaultAMConfigInput() AMConfigInput {
	return AMConfigInput{
		MailInfo: DefaultMailInfoConfigInput(),
		Apply:    DefaultPatchApplyConfigInput(),
	}
}

// TranslateAMConfig translates `am.threeWay`, `am.keepcr`, and `am.messageid`
// with native defaults and explicit-option precedence, together with
// [TranslateMailInfoConfig] and [TranslatePatchApplyConfig].
func TranslateAMConfig(view *config.View, input AMConfigInput) (AMConfig, error) {
	for _, fld := range [...]struct {
		name string
		val  opt.Toggle
	}{
		{"ThreeWay", input.ThreeWay},
		{"KeepCR", input.KeepCR},
		{"MessageID", input.MessageID},
	} {
		if !fld.val.Valid() {
			return AMConfig{}, &config.ConversionError{
				Type:   fld.name,
				Value:  fld.val.String(),
				Detail: fmt.Sprintf("invalid %s toggle override %v", fld.name, fld.val),
			}
		}
	}

	out := DefaultAMConfig()

	mi, err := TranslateMailInfoConfig(view, input.MailInfo)
	if err != nil {
		return AMConfig{}, err
	}
	out.MailInfo = mi

	app, err := TranslatePatchApplyConfig(view, input.Apply)
	if err != nil {
		return AMConfig{}, err
	}
	out.Apply = app

	if view != nil {
		if entry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("am", "", "threeWay"), config.SelectAllValues()); lErr != nil {
			return AMConfig{}, lErr
		} else if ok {
			b, bErr := entry.Bool()
			if bErr != nil {
				return AMConfig{}, bErr
			}
			out.ThreeWay = b
		}

		if entry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("am", "", "keepcr"), config.SelectAllValues()); lErr != nil {
			return AMConfig{}, lErr
		} else if ok {
			b, bErr := entry.Bool()
			if bErr != nil {
				return AMConfig{}, bErr
			}
			out.KeepCR = b
		}

		if entry, ok, _, lErr := config.LookupEffective(*view, config.MustNewKey("am", "", "messageid"), config.SelectAllValues()); lErr != nil {
			return AMConfig{}, lErr
		} else if ok {
			b, bErr := entry.Bool()
			if bErr != nil {
				return AMConfig{}, bErr
			}
			out.MessageID = b
		}
	}

	if v, ok := input.ThreeWay.Get(); ok {
		out.ThreeWay = v
	}
	if v, ok := input.KeepCR.Get(); ok {
		out.KeepCR = v
	}
	if v, ok := input.MessageID.Get(); ok {
		out.MessageID = v
	}

	if out.ThreeWay && out.Apply.ThreeWay.Policy == patch.ThreeWayNone {
		out.Apply.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
	}
	return out, nil
}
