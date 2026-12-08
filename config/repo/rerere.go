package repo

import (
	"context"
	"errors"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

const (
	// DefaultRerereResolvedDays is Git's default resolved-recording retention (60 days).
	DefaultRerereResolvedDays = 60
	// DefaultRerereUnresolvedDays is Git's default unresolved-recording retention (15 days).
	DefaultRerereUnresolvedDays = 15
)

// RerereConfigOverrides supplies explicit typed caller overrides for
// [TranslateRerereConfig].
type RerereConfigOverrides struct {
	Enabled    opt.Toggle
	AutoUpdate opt.Toggle
}

// DefaultRerereConfigOverrides returns baseline zero-value [RerereConfigOverrides].
func DefaultRerereConfigOverrides() RerereConfigOverrides {
	return RerereConfigOverrides{}
}

// RerereConfig holds resolved rerere enablement and autoupdate settings.
type RerereConfig struct {
	Enabled    bool
	AutoUpdate bool
}

// TranslateRerereConfig resolves `rerere.enabled` (falling back to whether
// `rr-cache` is an existing directory inside commonTree when unset) and
// `rerere.autoupdate` (default false), giving explicit typed overrides in
// overrides precedence over configuration values.
func TranslateRerereConfig(
	ctx context.Context,
	view *config.View,
	commonTree filetree.Reader,
	overrides RerereConfigOverrides,
) (RerereConfig, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TranslateRerereConfig is misuse")
	}
	if err := ctx.Err(); err != nil {
		return RerereConfig{}, err
	}

	var out RerereConfig
	if en, ok := overrides.Enabled.Get(); ok {
		out.Enabled = en
	} else {
		hasCfgEnabled := false
		if view != nil {
			entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rerere", "", "enabled"), config.SelectAllValues())
			if err != nil {
				return RerereConfig{}, err
			}
			if ok {
				b, bErr := entry.Bool()
				if bErr != nil {
					return RerereConfig{}, bErr
				}
				out.Enabled = b
				hasCfgEnabled = true
			}
		}
		if !hasCfgEnabled && commonTree != nil {
			fi, lErr := commonTree.Lstat(ctx, "rr-cache")
			if lErr == nil {
				out.Enabled = fi.Kind == filetree.KindDirectory
			} else if !errors.Is(lErr, filetree.ErrNoEntry) {
				return RerereConfig{}, lErr
			}
		}
	}

	if au, ok := overrides.AutoUpdate.Get(); ok {
		out.AutoUpdate = au
	} else if view != nil {
		entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("rerere", "", "autoupdate"), config.SelectAllValues())
		if err != nil {
			return RerereConfig{}, err
		}
		if ok {
			b, bErr := entry.Bool()
			if bErr != nil {
				return RerereConfig{}, bErr
			}
			out.AutoUpdate = b
		}
	}

	return out, nil
}

// RerereCutoffOverrides supplies explicit typed cutoff overrides for
// [TranslateRerereCutoffs] using zero-unset [gitdate.ExpiryCutoff] values.
type RerereCutoffOverrides struct {
	Resolved   gitdate.ExpiryCutoff
	Unresolved gitdate.ExpiryCutoff
}

// DefaultRerereCutoffOverrides returns baseline zero-value [RerereCutoffOverrides].
func DefaultRerereCutoffOverrides() RerereCutoffOverrides {
	return RerereCutoffOverrides{}
}

// RerereCutoffs holds the resolved and unresolved staleness cutoffs for rerere
// expiry and maintenance inquiry.
type RerereCutoffs struct {
	Resolved   gitdate.ExpiryCutoff
	Unresolved gitdate.ExpiryCutoff
}

// DefaultRerereCutoffs returns Git's default 60-day resolved and 15-day
// unresolved cutoffs evaluated at now.
func DefaultRerereCutoffs(now time.Time) RerereCutoffs {
	return RerereCutoffs{
		Resolved:   gitdate.DaysAgoCutoff(now, DefaultRerereResolvedDays),
		Unresolved: gitdate.DaysAgoCutoff(now, DefaultRerereUnresolvedDays),
	}
}

// ParseRerereCutoffEntry converts a single `gc.rerereResolved` or
// `gc.rerereUnresolved` configuration entry against now, trying signed integer
// conversion as days first (`now.Unix - days*86400`, with numeric `0` meaning
// cutoff at now) and falling back to [gitdate.ParseExpiryDate] (`"now"` ->
// [gitdate.ExpiryAll], `"never"`/`"false"` -> [gitdate.ExpiryNever]), failing
// with [*config.ConversionError] (`config.ErrInvalidConfig`) when neither
// conversion accepts entry.
func ParseRerereCutoffEntry(entry config.Entry, now time.Time) (gitdate.ExpiryCutoff, error) {
	if entry.Valueless {
		return gitdate.ExpiryCutoff{}, &config.ConversionError{
			Key:       entry.Key,
			Type:      "rerere-expiry",
			Valueless: true,
			Origin:    entry.Origin,
			Detail:    "missing value for rerere expiry cutoff",
		}
	}
	if days, iErr := entry.Int64(); iErr == nil {
		return gitdate.DaysAgoCutoff(now, days), nil
	}
	cutoff, dErr := gitdate.ParseExpiryDate(entry.Value, now)
	if dErr != nil {
		return gitdate.ExpiryCutoff{}, &config.ConversionError{
			Key:       entry.Key,
			Type:      "rerere-expiry",
			Value:     entry.Value,
			Valueless: entry.Valueless,
			Origin:    entry.Origin,
			Detail:    dErr.Error(),
			Err:       dErr,
		}
	}
	return cutoff, nil
}

// TranslateRerereCutoffs resolves `gc.rerereResolved` (default 60 days) and
// `gc.rerereUnresolved` (default 15 days) from view against now, giving
// explicit cutoff overrides in overrides precedence over configuration values.
func TranslateRerereCutoffs(
	view *config.View,
	now time.Time,
	overrides RerereCutoffOverrides,
) (RerereCutoffs, error) {
	out := DefaultRerereCutoffs(now)

	if overrides.Resolved.IsSet() {
		out.Resolved = overrides.Resolved
	} else if view != nil {
		entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("gc", "", "rerereResolved"), config.SelectAllValues())
		if err != nil {
			return RerereCutoffs{}, err
		}
		if ok {
			c, pErr := ParseRerereCutoffEntry(entry, now)
			if pErr != nil {
				return RerereCutoffs{}, pErr
			}
			out.Resolved = c
		}
	}

	if overrides.Unresolved.IsSet() {
		out.Unresolved = overrides.Unresolved
	} else if view != nil {
		entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("gc", "", "rerereUnresolved"), config.SelectAllValues())
		if err != nil {
			return RerereCutoffs{}, err
		}
		if ok {
			c, pErr := ParseRerereCutoffEntry(entry, now)
			if pErr != nil {
				return RerereCutoffs{}, pErr
			}
			out.Unresolved = c
		}
	}

	return out, nil
}
