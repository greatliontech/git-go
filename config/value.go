package config

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
)

// PathContext supplies the explicit host path facts required for config
// pathname expansion and:(optional) existence probing without reading ambient
// process state or the host filesystem.
type PathContext struct {
	Home       opt.Val[string]
	Prefix     opt.Val[string]
	UserHome   func(username string) (string, bool)
	PathExists func(ctx context.Context, path string) (bool, error)
}

func (c PathContext) home() (string, bool) {
	return c.Home.Get()
}

func (c PathContext) prefix() (string, bool) {
	return c.Prefix.Get()
}

// ParseBoolText interprets Git's text-only boolean literals (valueless -> true,
// "" -> false, case-insensitive "true"/"yes"/"on" -> true, and
// "false"/"no"/"off" -> false), returning ok=false when value is not a text
// boolean literal.
func ParseBoolText(value string, valueless bool) (val bool, ok bool) {
	if valueless {
		return true, true
	}
	if value == "" {
		return false, true
	}
	if equalFoldASCII(value, "true") || equalFoldASCII(value, "yes") || equalFoldASCII(value, "on") {
		return true, true
	}
	if equalFoldASCII(value, "false") || equalFoldASCII(value, "no") || equalFoldASCII(value, "off") {
		return false, true
	}
	return false, false
}

// ParseBool interprets a configuration setting as a Git boolean: text boolean
// literals via ParseBoolText, or a valid signed 32-bit Git integer (false when
// 0, true when non-zero).
func ParseBool(value string, valueless bool) (bool, bool) {
	if b, ok := ParseBoolText(value, valueless); ok {
		return b, true
	}
	if n, err := ParseSigned(value, 32); err == nil {
		return n != 0, true
	}
	return false, false
}

// Bool converts e to a boolean value.
func (e Entry) Bool() (bool, error) {
	if b, ok := ParseBool(e.Value, e.Valueless); ok {
		return b, nil
	}
	return false, &ConversionError{
		Key:       e.Key,
		Type:      "bool",
		Value:     e.Value,
		Valueless: e.Valueless,
		Origin:    e.Origin,
		Detail:    "bad boolean config value",
	}
}

// ParseSigned parses value as a signed Git integer of the given bitSize
// (default 64 when bitSize == 0).
//
// The grammar accepts an optional '+' or '-' sign, a base-0 integer (decimal,
// leading-zero octal, or 0x/0X hexadecimal), and an optional case-insensitive
// 'k' (1024), 'm' (1024^2), or 'g' (1024^3) unit suffix.
func ParseSigned(value string, bitSize int) (int64, error) {
	if bitSize == 0 {
		bitSize = 64
	}
	if bitSize < 1 || bitSize > 64 {
		return 0, fmt.Errorf("invalid signed integer bit size %d", bitSize)
	}
	if value == "" {
		return 0, fmt.Errorf("empty integer value")
	}

	neg := false
	s := value
	if s[0] == '+' {
		s = s[1:]
	} else if s[0] == '-' {
		neg = true
		s = s[1:]
	}
	if s == "" {
		return 0, fmt.Errorf("missing digits in integer %q", value)
	}

	factor, numPart, ok := splitUnitFactor(s)
	if !ok || numPart == "" {
		return 0, fmt.Errorf("invalid unit or empty digits in %q", value)
	}

	mag, ok := parseBaseZeroMagnitude(numPart)
	if !ok {
		return 0, fmt.Errorf("invalid digits in %q", value)
	}

	hi, lo := bits.Mul64(mag, factor)
	if hi != 0 {
		return 0, fmt.Errorf("integer overflow in %q", value)
	}

	maxPos := uint64(1)<<(bitSize-1) - 1
	maxNegMag := uint64(1) << (bitSize - 1)
	if !neg {
		if lo > maxPos {
			return 0, fmt.Errorf("integer out of range in %q", value)
		}
		return int64(lo), nil
	}
	if lo > maxNegMag {
		return 0, fmt.Errorf("integer out of range in %q", value)
	}
	if lo == uint64(1)<<63 {
		return math.MinInt64, nil
	}
	return -int64(lo), nil
}

// ParseUnsigned parses value as an unsigned Git integer of the given bitSize
// (default 64 when bitSize == 0). Negative signs are rejected.
func ParseUnsigned(value string, bitSize int) (uint64, error) {
	if bitSize == 0 {
		bitSize = 64
	}
	if bitSize < 1 || bitSize > 64 {
		return 0, fmt.Errorf("invalid unsigned integer bit size %d", bitSize)
	}
	if value == "" || strings.IndexByte(value, '-') >= 0 {
		return 0, fmt.Errorf("invalid unsigned integer %q", value)
	}

	s := value
	if s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return 0, fmt.Errorf("missing digits in unsigned integer %q", value)
	}

	factor, numPart, ok := splitUnitFactor(s)
	if !ok || numPart == "" {
		return 0, fmt.Errorf("invalid unit or empty digits in %q", value)
	}

	mag, ok := parseBaseZeroMagnitude(numPart)
	if !ok {
		return 0, fmt.Errorf("invalid digits in %q", value)
	}

	hi, lo := bits.Mul64(mag, factor)
	if hi != 0 {
		return 0, fmt.Errorf("unsigned integer overflow in %q", value)
	}
	maxVal := uint64(math.MaxUint64)
	if bitSize < 64 {
		maxVal = (uint64(1) << bitSize) - 1
	}
	if lo > maxVal {
		return 0, fmt.Errorf("unsigned integer out of range in %q", value)
	}
	return lo, nil
}

func splitUnitFactor(s string) (factor uint64, numPart string, ok bool) {
	if len(s) == 0 {
		return 0, "", false
	}
	last := s[len(s)-1]
	switch last {
	case 'k', 'K':
		return 1024, s[:len(s)-1], true
	case 'm', 'M':
		return 1024 * 1024, s[:len(s)-1], true
	case 'g', 'G':
		return 1024 * 1024 * 1024, s[:len(s)-1], true
	default:
		return 1, s, true
	}
}

func parseBaseZeroMagnitude(s string) (uint64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	base := uint64(10)
	if s[0] == '0' {
		if len(s) >= 2 && (s[1] == 'x' || s[1] == 'X') {
			base = 16
			s = s[2:]
			if len(s) == 0 {
				return 0, false
			}
		} else {
			base = 8
		}
	}

	var acc uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			return 0, false
		}
		if d >= base {
			return 0, false
		}
		hi, lo := bits.Mul64(acc, base)
		if hi != 0 {
			return 0, false
		}
		var carry uint64
		acc, carry = bits.Add64(lo, d, 0)
		if carry != 0 {
			return 0, false
		}
	}
	return acc, true
}

// Signed converts e to a signed integer of the requested bitSize (default 64
// when bitSize == 0).
func (e Entry) Signed(bitSize int) (int64, error) {
	if e.Valueless {
		return 0, &ConversionError{
			Key:       e.Key,
			Type:      "int",
			Valueless: true,
			Origin:    e.Origin,
			Detail:    "missing numeric value",
		}
	}
	v, err := ParseSigned(e.Value, bitSize)
	if err != nil {
		return 0, &ConversionError{
			Key:    e.Key,
			Type:   "int",
			Value:  e.Value,
			Origin: e.Origin,
			Detail: err.Error(),
		}
	}
	return v, nil
}

// Int64 converts e to a signed 64-bit integer.
func (e Entry) Int64() (int64, error) {
	return e.Signed(64)
}

// Int32 converts e to a signed 32-bit integer.
func (e Entry) Int32() (int32, error) {
	v, err := e.Signed(32)
	return int32(v), err
}

// Int converts e to a signed platform-width int (64-bit on 64-bit platforms).
func (e Entry) Int() (int, error) {
	v, err := e.Signed(bits.UintSize)
	return int(v), err
}

// Unsigned converts e to an unsigned integer of the requested bitSize (default
// 64 when bitSize == 0).
func (e Entry) Unsigned(bitSize int) (uint64, error) {
	if e.Valueless {
		return 0, &ConversionError{
			Key:       e.Key,
			Type:      "uint",
			Valueless: true,
			Origin:    e.Origin,
			Detail:    "missing numeric value",
		}
	}
	v, err := ParseUnsigned(e.Value, bitSize)
	if err != nil {
		return 0, &ConversionError{
			Key:    e.Key,
			Type:   "uint",
			Value:  e.Value,
			Origin: e.Origin,
			Detail: err.Error(),
		}
	}
	return v, nil
}

// Uint64 converts e to an unsigned 64-bit integer.
func (e Entry) Uint64() (uint64, error) {
	return e.Unsigned(64)
}

// Uint32 converts e to an unsigned 32-bit integer.
func (e Entry) Uint32() (uint32, error) {
	v, err := e.Unsigned(32)
	return uint32(v), err
}

// Uint converts e to an unsigned platform-width uint.
func (e Entry) Uint() (uint, error) {
	v, err := e.Unsigned(bits.UintSize)
	return uint(v), err
}

// StringValue returns e's string value, rejecting a valueless entry with
// ErrInvalidConfig.
func (e Entry) StringValue() (string, error) {
	if e.Valueless {
		return "", &ConversionError{
			Key:       e.Key,
			Type:      "string",
			Valueless: true,
			Origin:    e.Origin,
			Detail:    "missing value for string config key",
		}
	}
	return e.Value, nil
}

// ExpandPath expands initial "~/", "~user/", or "%(prefix)/" in rawPath using
// pctx without reading ambient environment variables or querying the OS user
// database.
func ExpandPath(rawPath string, pctx PathContext) (string, error) {
	if after, ok := strings.CutPrefix(rawPath, "%(prefix)/"); ok {
		pfx, hasPrefix := pctx.prefix()
		if !hasPrefix {
			return "", fmt.Errorf("missing installation prefix for %q", rawPath)
		}
		if pfx == "" {
			return after, nil
		}
		if strings.HasSuffix(pfx, "/") || strings.HasSuffix(pfx, "\\") {
			return pfx + after, nil
		}
		return pfx + "/" + after, nil
	}

	if strings.HasPrefix(rawPath, "~") {
		slash := strings.IndexByte(rawPath, '/')
		var username, rest string
		if slash < 0 {
			username = rawPath[1:]
			rest = ""
		} else {
			username = rawPath[1:slash]
			rest = rawPath[slash:]
		}
		if username == "" {
			home, hasHome := pctx.home()
			if !hasHome {
				return "", fmt.Errorf("missing home directory for %q", rawPath)
			}
			return home + rest, nil
		}
		if pctx.UserHome == nil {
			return "", fmt.Errorf("missing user-home resolver for %q", rawPath)
		}
		uHome, ok := pctx.UserHome(username)
		if !ok {
			return "", fmt.Errorf("unknown user %q in path %q", username, rawPath)
		}
		return uHome + rest, nil
	}

	return rawPath, nil
}

// Path converts e to a pathname under ctx using pctx.
//
// When e's value begins with ":(optional)" and the expanded path does not exist
// according to pctx.PathExists, Path returns ("", false, nil).
func (e Entry) Path(ctx context.Context, pctx PathContext) (path string, present bool, err error) {
	if ctx == nil {
		panic("config: nil context.Context in Entry.Path is misuse")
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if e.Valueless {
		return "", false, &ConversionError{
			Key:       e.Key,
			Type:      "path",
			Valueless: true,
			Origin:    e.Origin,
			Detail:    "missing value for path config key",
		}
	}

	raw := e.Value
	optional := false
	if after, ok := strings.CutPrefix(raw, ":(optional)"); ok {
		optional = true
		raw = after
	}

	expanded, expErr := ExpandPath(raw, pctx)
	if expErr != nil {
		return "", false, &ConversionError{
			Key:    e.Key,
			Type:   "path",
			Value:  e.Value,
			Origin: e.Origin,
			Detail: expErr.Error(),
		}
	}

	if optional {
		if pctx.PathExists == nil {
			return "", false, &ConversionError{
				Key:    e.Key,
				Type:   "path",
				Value:  e.Value,
				Origin: e.Origin,
				Detail: "missing PathExists probe for :(optional) path",
			}
		}
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		exists, statErr := pctx.PathExists(ctx, expanded)
		if statErr != nil {
			if errors.Is(statErr, context.Canceled) || errors.Is(statErr, context.DeadlineExceeded) {
				return "", false, statErr
			}
			return "", false, &StorageFailureError{
				Path:   expanded,
				Origin: e.Origin,
				Op:     "stat",
				Err:    statErr,
			}
		}
		if !exists {
			return "", false, nil
		}
	}

	return expanded, true, nil
}
