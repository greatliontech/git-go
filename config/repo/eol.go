package repo

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/rules/filter"
)

const defaultRoundTripEncoding = "SHIFT-JIS"

// SafeCRLFSetting represents the configured value of `core.safecrlf`.
type SafeCRLFSetting uint8

const (
	// SafeCRLFFalse disables line-ending reversibility warnings and errors.
	SafeCRLFFalse SafeCRLFSetting = 0
	// SafeCRLFWarn reports irreversible line-ending conversions as findings.
	SafeCRLFWarn SafeCRLFSetting = 1
	// SafeCRLFTrue rejects irreversible line-ending conversions on object writes
	// and reports them on diff comparisons.
	SafeCRLFTrue SafeCRLFSetting = 2
)

// Valid reports whether s is a defined [SafeCRLFSetting].
func (s SafeCRLFSetting) Valid() bool {
	return s <= SafeCRLFTrue
}

// String returns the canonical name of s.
func (s SafeCRLFSetting) String() string {
	switch s {
	case SafeCRLFFalse:
		return "false"
	case SafeCRLFWarn:
		return "warn"
	case SafeCRLFTrue:
		return "true"
	default:
		return fmt.Sprintf("SafeCRLFSetting(%d)", uint8(s))
	}
}

// SafetyContext classifies the operation context for `core.safecrlf` selection.
type SafetyContext uint8

const (
	// SafetyContextReadOnly represents status and comparison-only operations
	// other than diff.
	SafetyContextReadOnly SafetyContext = 0
	// SafetyContextDiff represents worktree diff comparisons.
	SafetyContextDiff SafetyContext = 1
	// SafetyContextWrite represents object-writing inbound conversions.
	SafetyContextWrite SafetyContext = 2
)

// Valid reports whether sc is a defined [SafetyContext].
func (sc SafetyContext) Valid() bool {
	return sc <= SafetyContextWrite
}

// String returns the canonical name of sc.
func (sc SafetyContext) String() string {
	switch sc {
	case SafetyContextReadOnly:
		return "read-only"
	case SafetyContextDiff:
		return "diff"
	case SafetyContextWrite:
		return "write"
	default:
		return fmt.Sprintf("SafetyContext(%d)", uint8(sc))
	}
}

// EOLConfig holds worktree line-ending, encoding round-trip, and path-case
// settings translated from `core.*` configuration keys.
type EOLConfig struct {
	AutoCRLF       filter.AutoCRLFMode
	EOL            filter.EOLStyle
	SafeCRLF       SafeCRLFSetting
	CheckRoundTrip string
	IgnoreCase     bool
}

// DefaultEOLConfig returns the default compatibility [EOLConfig] used when
// `core.autocrlf`, `core.eol`, `core.safecrlf`, `core.checkRoundtripEncoding`,
// and `core.ignoreCase` are absent.
func DefaultEOLConfig() EOLConfig {
	return EOLConfig{
		AutoCRLF:       filter.AutoCRLFFalse,
		EOL:            filter.EOLNative,
		SafeCRLF:       SafeCRLFWarn,
		CheckRoundTrip: defaultRoundTripEncoding,
		IgnoreCase:     false,
	}
}

// TranslateEOLConfig translates `core.autocrlf`, `core.eol`, `core.safecrlf`,
// `core.checkRoundtripEncoding`, and `core.ignoreCase` from view into an
// [EOLConfig].
func TranslateEOLConfig(view *config.View) (EOLConfig, error) {
	cfg := DefaultEOLConfig()
	if view == nil {
		return cfg, nil
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "autocrlf"), config.SelectAllValues()); err != nil {
		return EOLConfig{}, err
	} else if ok {
		if !entry.Valueless && equalFoldASCII(entry.Value, "input") {
			cfg.AutoCRLF = filter.AutoCRLFInput
		} else {
			b, convErr := entry.Bool()
			if convErr != nil {
				return EOLConfig{}, convErr
			}
			if b {
				cfg.AutoCRLF = filter.AutoCRLFTrue
			} else {
				cfg.AutoCRLF = filter.AutoCRLFFalse
			}
		}
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "eol"), config.SelectAllValues()); err != nil {
		return EOLConfig{}, err
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return EOLConfig{}, convErr
		}
		switch {
		case equalFoldASCII(val, "lf"):
			cfg.EOL = filter.EOLLF
		case equalFoldASCII(val, "crlf"):
			cfg.EOL = filter.EOLCRLF
		default:
			cfg.EOL = filter.EOLNative
		}
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "safecrlf"), config.SelectAllValues()); err != nil {
		return EOLConfig{}, err
	} else if ok {
		if !entry.Valueless && equalFoldASCII(entry.Value, "warn") {
			cfg.SafeCRLF = SafeCRLFWarn
		} else {
			b, convErr := entry.Bool()
			if convErr != nil {
				return EOLConfig{}, convErr
			}
			if b {
				cfg.SafeCRLF = SafeCRLFTrue
			} else {
				cfg.SafeCRLF = SafeCRLFFalse
			}
		}
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "checkroundtripencoding"), config.SelectAllValues()); err != nil {
		return EOLConfig{}, err
	} else if ok {
		val, convErr := entry.StringValue()
		if convErr != nil {
			return EOLConfig{}, convErr
		}
		cfg.CheckRoundTrip = val
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "ignorecase"), config.SelectAllValues()); err != nil {
		return EOLConfig{}, err
	} else if ok {
		b, convErr := entry.Bool()
		if convErr != nil {
			return EOLConfig{}, convErr
		}
		cfg.IgnoreCase = b
	}

	return cfg, nil
}

// SafetyModeFor resolves the [filter.SafetyMode] owed for op and renormalize
// according to c.SafeCRLF.
func (c EOLConfig) SafetyModeFor(op SafetyContext, renormalize bool) filter.SafetyMode {
	if renormalize || op == SafetyContextReadOnly || c.SafeCRLF == SafeCRLFFalse {
		return filter.SafetyOff
	}
	if c.SafeCRLF == SafeCRLFWarn {
		return filter.SafetyReport
	}
	if c.SafeCRLF == SafeCRLFTrue {
		switch op {
		case SafetyContextDiff:
			return filter.SafetyReport
		case SafetyContextWrite:
			return filter.SafetyReject
		}
	}
	return filter.SafetyOff
}

// EOLOptionsFor constructs [filter.EOLOptions] for op, native platform line
// endings, and renormalize.
func (c EOLConfig) EOLOptionsFor(op SafetyContext, native filter.EOLStyle, renormalize bool) filter.EOLOptions {
	return filter.EOLOptions{
		AutoCRLF: c.AutoCRLF,
		Output:   c.EOL,
		Native:   native,
		Safety:   c.SafetyModeFor(op, renormalize),
	}
}

// RoundTripChecker returns a [filter.RoundTripChecker] matching codec names
// against c.CheckRoundTrip.
func (c EOLConfig) RoundTripChecker() filter.RoundTripChecker {
	list := c.CheckRoundTrip
	return filter.RoundTripCheckerFunc(func(codec string) bool {
		return MatchRoundTripEncoding(list, codec)
	})
}

// MatchRoundTripEncoding reports whether non-empty codec matches the first
// ASCII case-insensitive substring occurrence of codec in list with start/end,
// comma, or ASCII whitespace boundaries on both sides, without equating
// distinct codec aliases.
func MatchRoundTripEncoding(list, codec string) bool {
	if codec == "" || len(codec) > len(list) {
		return false
	}
	idx := indexFoldASCII(list, codec)
	if idx < 0 {
		return false
	}
	if idx > 0 && !isRoundTripBoundary(list[idx-1]) {
		return false
	}
	end := idx + len(codec)
	if end < len(list) && !isRoundTripBoundary(list[end]) {
		return false
	}
	return true
}

func isRoundTripBoundary(b byte) bool {
	switch b {
	case ',', ' ', '\t', '\n', '\r':
		return true
	default:
		return false
	}
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

func indexFoldASCII(s, sub string) int {
	if sub == "" {
		return 0
	}
	if len(sub) > len(s) {
		return -1
	}
	first := lowerASCII(sub[0])
	limit := len(s) - len(sub)
	for i := 0; i <= limit; i++ {
		if lowerASCII(s[i]) == first && equalFoldASCII(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}
