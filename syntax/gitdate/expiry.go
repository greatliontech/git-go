package gitdate

import (
	"math"
	"time"
)

// ExpiryKind classifies a Git expiry cutoff.
type ExpiryKind uint8

const (
	// ExpiryUnset leaves an optional expiry cutoff unspecified.
	ExpiryUnset ExpiryKind = iota
	// ExpiryInstant represents a concrete epoch-second cutoff timestamp.
	ExpiryInstant
	// ExpiryNever represents "never" / "false" (never expire; Git timestamp 0).
	ExpiryNever
	// ExpiryAll represents "now" / "all" (expire all entries regardless of age;
	// unbounded maximum cutoff timestamp).
	ExpiryAll
)

// Valid reports whether k is [ExpiryUnset], [ExpiryInstant], [ExpiryNever], or
// [ExpiryAll].
func (k ExpiryKind) Valid() bool {
	return k <= ExpiryAll
}

// String returns a human-readable description of k.
func (k ExpiryKind) String() string {
	switch k {
	case ExpiryUnset:
		return "unset"
	case ExpiryInstant:
		return "instant"
	case ExpiryNever:
		return "never"
	case ExpiryAll:
		return "all"
	default:
		return "unknown"
	}
}

// ExpiryCutoff represents a resolved Git expiry cutoff.
type ExpiryCutoff struct {
	Kind ExpiryKind
	Unix int64
}

// IsZero reports whether c is the unset zero value (`Kind == ExpiryUnset && Unix == 0`).
func (c ExpiryCutoff) IsZero() bool {
	return c.Kind == ExpiryUnset && c.Unix == 0
}

// IsSet reports whether c explicitly specifies [ExpiryInstant], [ExpiryNever],
// or [ExpiryAll].
func (c ExpiryCutoff) IsSet() bool {
	return c.Kind != ExpiryUnset
}

// Valid reports whether c has a defined [ExpiryKind] and does not pair
// [ExpiryUnset] with a non-zero Unix timestamp.
func (c ExpiryCutoff) Valid() bool {
	return c.Kind.Valid() && (c.Kind != ExpiryUnset || c.Unix == 0)
}

// WorktreePruneUnix maps the expiry cutoff to the epoch-second cutoff used by
// integer-epoch consumers (mapping ExpiryNever to epoch 0).
func (c ExpiryCutoff) WorktreePruneUnix() int64 {
	switch c.Kind {
	case ExpiryNever, ExpiryUnset:
		return 0
	case ExpiryAll:
		return math.MaxInt64
	default:
		return c.Unix
	}
}

// WorktreePruneTime maps the expiry cutoff to a UTC [time.Time] suitable for
// worktree pruning without overflowing Go's signed 64-bit internal [time.Time]
// seconds offset: [ExpiryNever] maps to epoch zero (`1970-01-01T00:00:00Z`) and
// [ExpiryAll] maps to `time.Unix(1<<62, 999_999_999).UTC`.
func (c ExpiryCutoff) WorktreePruneTime() time.Time {
	const maxSafeSec int64 = 1 << 62
	switch c.Kind {
	case ExpiryNever, ExpiryUnset:
		return time.Unix(0, 0).UTC()
	case ExpiryAll:
		return time.Unix(maxSafeSec, 999_999_999).UTC()
	default:
		if c.Unix >= maxSafeSec {
			return time.Unix(maxSafeSec, 999_999_999).UTC()
		}
		if c.Unix <= -maxSafeSec {
			return time.Unix(-maxSafeSec, 0).UTC()
		}
		return time.Unix(c.Unix, 0).UTC()
	}
}

// DaysAgoCutoff returns an [ExpiryInstant] cutoff equal to `now.Unix -
// days*86400` (with `days == 0` returning `now.Unix`), clamping to
// `math.MinInt64` or `math.MaxInt64` on signed 64-bit overflow.
func DaysAgoCutoff(now time.Time, days int64) ExpiryCutoff {
	const secondsPerDay int64 = 86400
	nowUnix := now.Unix()
	switch {
	case days == 0:
		return ExpiryCutoff{Kind: ExpiryInstant, Unix: nowUnix}
	case days > 0:
		if days > math.MaxInt64/secondsPerDay {
			return ExpiryCutoff{Kind: ExpiryInstant, Unix: math.MinInt64}
		}
		delta := days * secondsPerDay
		if nowUnix < math.MinInt64+delta {
			return ExpiryCutoff{Kind: ExpiryInstant, Unix: math.MinInt64}
		}
		return ExpiryCutoff{Kind: ExpiryInstant, Unix: nowUnix - delta}
	default:
		if days < math.MinInt64/secondsPerDay {
			return ExpiryCutoff{Kind: ExpiryInstant, Unix: math.MaxInt64}
		}
		negDays := -days
		if negDays > math.MaxInt64/secondsPerDay {
			return ExpiryCutoff{Kind: ExpiryInstant, Unix: math.MaxInt64}
		}
		delta := negDays * secondsPerDay
		if nowUnix > math.MaxInt64-delta {
			return ExpiryCutoff{Kind: ExpiryInstant, Unix: math.MaxInt64}
		}
		return ExpiryCutoff{Kind: ExpiryInstant, Unix: nowUnix + delta}
	}
}

// ParseExpiryDate parses value under Git's maintenance expiry cutoff and
// approximate date grammar using now's instant and Location without reading the
// system clock or ambient timezone.
func ParseExpiryDate(value string, now time.Time) (ExpiryCutoff, error) {
	if now.IsZero() {
		return ExpiryCutoff{}, &InvalidDateError{
			Input:  value,
			Reason: "missing evaluation instant",
		}
	}
	if !isSafeEvalTime(now) {
		return ExpiryCutoff{}, &InvalidDateError{
			Input:  value,
			Reason: "evaluation instant out of representable range",
		}
	}
	trimmed := trimASCIISpace(value)
	if trimmed == "" {
		return ExpiryCutoff{}, &InvalidDateError{
			Input:  value,
			Reason: "empty expiry-date value",
		}
	}

	if trimmed == "false" || equalFoldASCII(trimmed, "never") {
		return ExpiryCutoff{Kind: ExpiryNever, Unix: 0}, nil
	}
	if trimmed == "all" || trimmed == "now" {
		return ExpiryCutoff{Kind: ExpiryAll, Unix: math.MaxInt64}, nil
	}

	if ts, _, ok := parseStrictDate(trimmed, now, true); ok {
		return ExpiryCutoff{Kind: ExpiryInstant, Unix: ts}, nil
	}

	ts, ok := parseApproxDate(trimmed, now)
	if !ok {
		return ExpiryCutoff{}, &InvalidDateError{
			Input:  value,
			Reason: "invalid expiry timestamp",
		}
	}
	return ExpiryCutoff{Kind: ExpiryInstant, Unix: ts}, nil
}
