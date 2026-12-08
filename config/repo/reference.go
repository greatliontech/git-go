package repo

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
)

// Default reference lock wait bounds.
const (
	DefaultFilesRefLockTimeout   = 100 * time.Millisecond
	DefaultPackedRefsLockTimeout = 1000 * time.Millisecond
	DefaultReftableLockTimeout   = 100 * time.Millisecond
)

// TranslateLockTimeoutMillis translates `<section>.<name>` (in milliseconds,
// defaulting to defaultTimeout when view is nil or the key is absent, with zero
// meaning one attempt and negative values including -1 refused with
// [config.ErrInvalidConfig]) from view.
func TranslateLockTimeoutMillis(
	view *config.View,
	section, name string,
	defaultTimeout time.Duration,
) (time.Duration, *config.Origin, error) {
	key, err := config.NewKey(section, "", name)
	if err != nil {
		return 0, nil, err
	}
	if view == nil {
		return defaultTimeout, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, key, config.SelectAllValues())
	if err != nil || !ok {
		return defaultTimeout, nil, err
	}
	origin := entry.Origin
	ms, convErr := entry.Int64()
	if convErr != nil {
		return 0, &origin, convErr
	}
	if ms < 0 {
		return 0, &origin, &config.ConversionError{
			Key:    entry.Key,
			Type:   "lockTimeout",
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("%s.%s must be non-negative (got %s; unbounded -1 wait is not permitted)", section, strings.ToLower(name), entry.Value),
		}
	}
	if ms > math.MaxInt64/int64(time.Millisecond) {
		return 0, &origin, &config.ConversionError{
			Key:    entry.Key,
			Type:   "lockTimeout",
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("%s.%s %d ms overflows time.Duration", section, strings.ToLower(name), ms),
		}
	}
	return time.Duration(ms) * time.Millisecond, &origin, nil
}

// TranslatePreferSymlinkRefs translates `core.preferSymlinkRefs` as a boolean
// setting that resolves to the files reference store's textual `ref:` symbolic
// reference encoding, never enabling filesystem symlink creation.
func TranslatePreferSymlinkRefs(view *config.View) (bool, *config.Origin, error) {
	if view == nil {
		return false, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "preferSymlinkRefs"), config.SelectAllValues())
	if err != nil || !ok {
		return false, nil, err
	}
	origin := entry.Origin
	b, bErr := entry.Bool()
	if bErr != nil {
		return false, &origin, bErr
	}
	return b, &origin, nil
}

// FilesRefTimeouts holds the resolved lock wait bounds translated from
// `core.filesRefLockTimeout` and `core.packedRefsTimeout`.
type FilesRefTimeouts struct {
	LooseLockTimeout  time.Duration
	PackedLockTimeout time.Duration
}

// TranslateFilesRefTimeouts translates `core.filesRefLockTimeout` (default
// 100ms) and `core.packedRefsTimeout` (default 1000ms), refusing negative
// values (including -1) with [config.ErrInvalidConfig].
func TranslateFilesRefTimeouts(view *config.View) (FilesRefTimeouts, error) {
	looseWait, _, err := TranslateLockTimeoutMillis(view, "core", "filesRefLockTimeout", DefaultFilesRefLockTimeout)
	if err != nil {
		return FilesRefTimeouts{}, err
	}
	packedWait, _, err := TranslateLockTimeoutMillis(view, "core", "packedRefsTimeout", DefaultPackedRefsLockTimeout)
	if err != nil {
		return FilesRefTimeouts{}, err
	}
	return FilesRefTimeouts{
		LooseLockTimeout:  looseWait,
		PackedLockTimeout: packedWait,
	}, nil
}

// ReftableSettings holds the resolved reftable options translated from
// `reftable.blockSize`, `reftable.restartInterval`, `reftable.indexObjects`,
// `reftable.geometricFactor`, and `reftable.lockTimeout`.
type ReftableSettings struct {
	Writer           reftable.WriterOptions
	CompactionFactor int
	LockTimeout      time.Duration
}

// TranslateReftableOptions translates `reftable.*` configuration keys from view
// into [ReftableSettings].
func TranslateReftableOptions(view *config.View) (ReftableSettings, error) {
	blockSize := 4096
	restartInterval := 16
	indexObjects := true
	geometricFactor := 2

	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("reftable", "", "blockSize"), config.SelectAllValues()); err != nil {
			return ReftableSettings{}, err
		} else if ok {
			v, convErr := entry.Int64()
			if convErr != nil {
				return ReftableSettings{}, convErr
			}
			if v < 0 || v > 16777215 {
				return ReftableSettings{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "reftable.blockSize",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("reftable.blockSize %d out of [0, 16777215]", v),
				}
			}
			if v > 0 {
				blockSize = int(v)
			}
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("reftable", "", "restartInterval"), config.SelectAllValues()); err != nil {
			return ReftableSettings{}, err
		} else if ok {
			v, convErr := entry.Int64()
			if convErr != nil {
				return ReftableSettings{}, convErr
			}
			if v < 0 || v > 65535 {
				return ReftableSettings{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "reftable.restartInterval",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("reftable.restartInterval %d out of [0, 65535]", v),
				}
			}
			if v > 0 {
				restartInterval = int(v)
			}
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("reftable", "", "indexObjects"), config.SelectAllValues()); err != nil {
			return ReftableSettings{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return ReftableSettings{}, convErr
			}
			indexObjects = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("reftable", "", "geometricFactor"), config.SelectAllValues()); err != nil {
			return ReftableSettings{}, err
		} else if ok {
			v, convErr := entry.Int64()
			if convErr != nil {
				return ReftableSettings{}, convErr
			}
			if v < 0 || v > 255 {
				return ReftableSettings{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "reftable.geometricFactor",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("reftable.geometricFactor %d out of [0, 255]", v),
				}
			}
			if v > 0 {
				geometricFactor = int(v)
			}
		}
	}

	lockWait, _, err := TranslateLockTimeoutMillis(view, "reftable", "lockTimeout", DefaultReftableLockTimeout)
	if err != nil {
		return ReftableSettings{}, err
	}

	return ReftableSettings{
		Writer: reftable.WriterOptions{
			BlockSize:        blockSize,
			RestartInterval:  restartInterval,
			WriteObjectIndex: indexObjects,
		},
		CompactionFactor: geometricFactor,
		LockTimeout:      lockWait,
	}, nil
}

// LogAllRefUpdates represents the resolved `core.logAllRefUpdates` mode.
type LogAllRefUpdates uint8

const (
	// LogAllRefUpdatesFalse disables automatic reflog creation (appending only
	// when a reflog already exists).
	LogAllRefUpdatesFalse LogAllRefUpdates = 0
	// LogAllRefUpdatesTrue auto-creates reflogs for `HEAD`, `refs/heads/*`,
	// `refs/remotes/*`, and `refs/notes/*` (and appends to existing reflogs).
	LogAllRefUpdatesTrue LogAllRefUpdates = 1
	// LogAllRefUpdatesAlways creates and appends reflogs for all updated refs.
	LogAllRefUpdatesAlways LogAllRefUpdates = 2
)

// Valid reports whether m is a defined [LogAllRefUpdates] mode.
func (m LogAllRefUpdates) Valid() bool {
	switch m {
	case LogAllRefUpdatesFalse, LogAllRefUpdatesTrue, LogAllRefUpdatesAlways:
		return true
	default:
		return false
	}
}

// String returns the canonical configuration spelling of m.
func (m LogAllRefUpdates) String() string {
	switch m {
	case LogAllRefUpdatesFalse:
		return "false"
	case LogAllRefUpdatesTrue:
		return "true"
	case LogAllRefUpdatesAlways:
		return "always"
	default:
		return "unknown"
	}
}

// TranslateLogAllRefUpdates translates `core.logAllRefUpdates` from view,
// defaulting when unset to [LogAllRefUpdatesFalse] for bare repositories and
// [LogAllRefUpdatesTrue] for worktree repositories.
func TranslateLogAllRefUpdates(view *config.View, bare bool) (LogAllRefUpdates, *config.Origin, error) {
	defMode := LogAllRefUpdatesTrue
	if bare {
		defMode = LogAllRefUpdatesFalse
	}
	if view == nil {
		return defMode, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "logAllRefUpdates"), config.SelectAllValues())
	if err != nil || !ok {
		return defMode, nil, err
	}
	origin := entry.Origin
	if !entry.Valueless && strings.EqualFold(entry.Value, "always") {
		return LogAllRefUpdatesAlways, &origin, nil
	}
	b, bErr := entry.Bool()
	if bErr != nil {
		return 0, &origin, bErr
	}
	if b {
		return LogAllRefUpdatesTrue, &origin, nil
	}
	return LogAllRefUpdatesFalse, &origin, nil
}

// TranslateTagHistoryMode translates `core.logAllRefUpdates` and createReflog
// into the [reflog.HistoryMode] consumed by tag creation: tag creation appends
// to an existing reflog by default ([reflog.HistoryIfExists]) and creates a new
// reflog only when createReflog is true or `core.logAllRefUpdates=always`
// ([reflog.HistoryAlways]), never for `true`.
func TranslateTagHistoryMode(view *config.View, bare bool, createReflog bool) (reflog.HistoryMode, *config.Origin, error) {
	mode, origin, err := TranslateLogAllRefUpdates(view, bare)
	if err != nil {
		return reflog.HistoryDisabled, origin, err
	}
	if createReflog || mode == LogAllRefUpdatesAlways {
		return reflog.HistoryAlways, origin, nil
	}
	return reflog.HistoryIfExists, origin, nil
}

// NewHistoryPolicy constructs a [reflog.HistoryPolicy] implementing mode and,
// when checker is non-nil, appending to existing reflogs under `false` and
// `true` modes while propagating ctx and any operational checker errors.
func NewHistoryPolicy(mode LogAllRefUpdates, checker reflog.Checker) reflog.HistoryPolicy {
	return reflog.HistoryPolicyFunc(func(ctx context.Context, name reference.Name, _ bool) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		switch mode {
		case LogAllRefUpdatesAlways:
			return true, nil
		case LogAllRefUpdatesTrue:
			s := name.String()
			if s == "HEAD" ||
				strings.HasPrefix(s, "refs/heads/") ||
				strings.HasPrefix(s, "refs/remotes/") ||
				strings.HasPrefix(s, "refs/notes/") {
				return true, nil
			}
		}
		if checker != nil {
			return checker.HasHistory(ctx, name)
		}
		return false, nil
	})
}

// TranslateHideRefRules extracts ordered `transfer.hideRefs` and
// `<section>.hideRefs` entries from view.
func TranslateHideRefRules(view *config.View, section string) ([]refpolicy.HideRefRule, error) {
	if view == nil {
		return nil, nil
	}
	entries, _ := view.Entries()
	var rules []refpolicy.HideRefRule
	for _, entry := range entries {
		if entry.Key.HasSubsection() || !strings.EqualFold(entry.Key.Name(), "hiderefs") {
			continue
		}
		sec := entry.Key.Section()
		if sec != "transfer" && sec != section {
			continue
		}
		if entry.Valueless {
			return nil, &config.ConversionError{
				Key:       entry.Key,
				Type:      entry.Key.String(),
				Origin:    entry.Origin,
				Valueless: true,
				Detail:    entry.Key.String() + " requires a value",
			}
		}
		raw, sErr := entry.StringValue()
		if sErr != nil {
			return nil, sErr
		}
		rules = append(rules, refpolicy.ParseHideRefRule(raw))
	}
	return rules, nil
}

// ResolveNamespacePrefix expands a raw `GIT_NAMESPACE` value into a validated
// [namespace.Prefix] (`refs/namespaces/<c1>/refs/namespaces/<c2>/.../`),
// verifying that the prefix without its trailing `/` satisfies
// [refpolicy.IsValidRefName] and returning [*config.ConversionError] on invalid
// namespaces.
func ResolveNamespacePrefix(rawNamespace string) (namespace.Prefix, error) {
	if rawNamespace == "" {
		return namespace.Prefix{}, nil
	}
	var b strings.Builder
	for comp := range strings.SplitSeq(rawNamespace, "/") {
		if comp == "" {
			continue
		}
		b.WriteString("refs/namespaces/")
		b.WriteString(comp)
		b.WriteByte('/')
	}
	prefix := b.String()
	if prefix == "" {
		return namespace.Prefix{}, &config.ConversionError{
			Type:   "GIT_NAMESPACE",
			Value:  rawNamespace,
			Detail: "namespace contains no non-empty components",
		}
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if !refpolicy.IsValidRefName(trimmed) {
		return namespace.Prefix{}, &config.ConversionError{
			Type:   "GIT_NAMESPACE",
			Value:  rawNamespace,
			Detail: fmt.Sprintf("namespace prefix %q is not a valid reference name", trimmed),
		}
	}
	pfx, err := namespace.NewPrefix(prefix)
	if err != nil {
		return namespace.Prefix{}, &config.ConversionError{
			Type:   "GIT_NAMESPACE",
			Value:  rawNamespace,
			Detail: err.Error(),
		}
	}
	return pfx, nil
}
