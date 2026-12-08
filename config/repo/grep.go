package repo

import (
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/repository"
)

// GrepConfig holds resolved grep settings translated from `grep.patternType`,
// `grep.extendedRegexp`, `grep.threads`, and `grep.fallbackToNoIndex`.
//
// Display-only `grep.*` (`grep.lineNumber`, `grep.column`, `grep.fullName`) and
// `color.grep*` presentation keys are ignored.
type GrepConfig struct {
	// Dialect is the resolved pattern dialect (`regex.DialectBRE` by default,
	// `regex.DialectERE` when `grep.extendedRegexp` is true and
	// `grep.patternType` is unset or `"default"`, or the explicit dialect named
	// by `grep.patternType`).
	Dialect regex.Dialect
	// Threads is the resolved worker count from `grep.threads` (`0` means
	// automatic worker selection).
	Threads int
	// FallbackToNoIndex is the resolved boolean value of
	// `grep.fallbackToNoIndex`.
	FallbackToNoIndex bool
}

// DefaultGrepConfig returns [GrepConfig] with standard defaults
// ([regex.DialectBRE], `0` automatic workers, `FallbackToNoIndex: false`).
func DefaultGrepConfig() GrepConfig {
	return GrepConfig{
		Dialect: regex.DialectBRE,
	}
}

// GrepConfigInput supplies caller-specified overrides that take precedence over
// `grep.*` configuration keys in [TranslateGrepConfig].
type GrepConfigInput struct {
	Dialect           opt.Val[regex.Dialect]
	Threads           opt.Val[int]
	FallbackToNoIndex opt.Toggle
}

// DefaultGrepConfigInput returns zero-initialized [GrepConfigInput].
func DefaultGrepConfigInput() GrepConfigInput {
	return GrepConfigInput{}
}

// ParseGrepPatternType parses a `grep.patternType` value (`"default"`,
// `"basic"`, `"extended"`, `"fixed"`, or `"perl"`, case-sensitive) into a
// [regex.Dialect] and reports whether an explicit non-default dialect was
// selected.
func ParseGrepPatternType(value string) (dialect regex.Dialect, explicit bool, valid bool) {
	switch value {
	case "default":
		return "", false, true
	case "basic":
		return regex.DialectBRE, true, true
	case "extended":
		return regex.DialectERE, true, true
	case "fixed":
		return regex.DialectFixed, true, true
	case "perl":
		return regex.DialectPerl, true, true
	default:
		return "", false, false
	}
}

// TranslateGrepConfig translates `grep.patternType`, `grep.extendedRegexp`,
// `grep.threads`, and `grep.fallbackToNoIndex` from view into [GrepConfig],
// letting explicit caller settings on `input` take precedence and ignoring
// display-only `grep.*` and `color.grep*` presentation keys.
func TranslateGrepConfig(view *config.View, input GrepConfigInput) (GrepConfig, error) {
	if !input.FallbackToNoIndex.Valid() {
		return GrepConfig{}, &config.ConversionError{
			Type:   "FallbackToNoIndex",
			Value:  input.FallbackToNoIndex.String(),
			Detail: fmt.Sprintf("invalid FallbackToNoIndex toggle override %v", input.FallbackToNoIndex),
		}
	}
	out := DefaultGrepConfig()

	var cfgPatternDialect regex.Dialect
	hasCfgPatternType := false
	extendedRegexp := false
	cfgThreads := 0
	hasCfgThreads := false
	cfgFallback := false
	hasCfgFallback := false

	if view != nil {
		if entries, _, err := config.LookupAllEffective(*view, config.MustNewKey("grep", "", "extendedRegexp"), config.SelectAllValues()); err != nil {
			return GrepConfig{}, err
		} else {
			for _, entry := range entries {
				b, convErr := entry.Bool()
				if convErr != nil {
					return GrepConfig{}, convErr
				}
				extendedRegexp = b
			}
		}

		if entries, _, err := config.LookupAllEffective(*view, config.MustNewKey("grep", "", "patternType"), config.SelectAllValues()); err != nil {
			return GrepConfig{}, err
		} else {
			for _, entry := range entries {
				val, convErr := entry.StringValue()
				if convErr != nil {
					return GrepConfig{}, convErr
				}
				d, isExplicit, ok := ParseGrepPatternType(val)
				if !ok {
					return GrepConfig{}, &config.ConversionError{
						Key:    entry.Key,
						Type:   "grep.patternType",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: fmt.Sprintf("bad grep.patternType argument %q", val),
					}
				}
				cfgPatternDialect = d
				hasCfgPatternType = isExplicit
			}
		}

		if entries, _, err := config.LookupAllEffective(*view, config.MustNewKey("grep", "", "threads"), config.SelectAllValues()); err != nil {
			return GrepConfig{}, err
		} else {
			for _, entry := range entries {
				v, convErr := entry.Int32()
				if convErr != nil {
					return GrepConfig{}, convErr
				}
				if v < 0 {
					return GrepConfig{}, &config.ConversionError{
						Key:    entry.Key,
						Type:   "grep.threads",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: fmt.Sprintf("invalid number of threads specified (%d) for %s", v, entry.Key.String()),
					}
				}
				cfgThreads = int(v)
				hasCfgThreads = true
			}
		}

		if entries, _, err := config.LookupAllEffective(*view, config.MustNewKey("grep", "", "fallbackToNoIndex"), config.SelectAllValues()); err != nil {
			return GrepConfig{}, err
		} else {
			for _, entry := range entries {
				b, convErr := entry.Bool()
				if convErr != nil {
					return GrepConfig{}, convErr
				}
				cfgFallback = b
				hasCfgFallback = true
			}
		}
	}

	if d, ok := input.Dialect.Get(); ok {
		out.Dialect = d
	} else {
		switch {
		case hasCfgPatternType:
			out.Dialect = cfgPatternDialect
		case extendedRegexp:
			out.Dialect = regex.DialectERE
		default:
			out.Dialect = regex.DialectBRE
		}
	}
	if th, ok := input.Threads.Get(); ok {
		out.Threads = th
	} else if hasCfgThreads {
		out.Threads = cfgThreads
	}
	if fb, ok := input.FallbackToNoIndex.Get(); ok {
		out.FallbackToNoIndex = fb
	} else if hasCfgFallback {
		out.FallbackToNoIndex = cfgFallback
	}
	return out, nil
}

// ShouldFallbackToNoIndex reports whether repository-free file-tree grep should
// be selected after repository discovery returned discoverErr under cfg: true
// only when `cfg.FallbackToNoIndex` is enabled and `discoverErr` matches
// [repository.ErrNoRepository], never concealing a corrupt or unsupported
// repository.
func ShouldFallbackToNoIndex(cfg GrepConfig, discoverErr error) bool {
	return cfg.FallbackToNoIndex && discoverErr != nil && errors.Is(discoverErr, repository.ErrNoRepository)
}
