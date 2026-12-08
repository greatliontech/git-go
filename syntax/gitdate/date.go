// Package gitdate parses Git timestamps, approximate date expressions, and maintenance expiry cutoffs without reading ambient clocks or timezones.
package gitdate

import (
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
)

const (
	// minEvalUnix and maxEvalUnix bound evaluation instants to Gregorian years
	// 0001..9999 so calendar arithmetic never overflows Go's time.Time.
	minEvalUnix int64 = -62_135_596_800 // 0001-01-01T00:00:00Z
	maxEvalUnix int64 = 253_402_300_799 // 9999-12-31T23:59:59Z

	// minUnprefixedEpoch prevents 4-digit years and 6/8-digit compact calendar
	// dates from being misread as unprefixed raw object-header timestamps.
	minUnprefixedEpoch int64 = 100_000_000

	// maxCalendarOffsetYears bounds relative calendar offsets so arithmetic
	// stays in O(1) and cannot wrap signed 64-bit timestamps.
	maxCalendarOffsetYears int64 = 1_000_000
	maxRelativeOffsetSec   int64 = maxCalendarOffsetYears * 366 * 86_400

	maxCalendarZoneMinutes = 23*60 + 59
)

// ParseDate parses value under Git's strict timestamp grammar (ISO 8601 / RFC 3339,
// RFC 2822, ANSI C calendar timestamps, `@<epoch> [<tz>]`, and raw object-header
// `<epoch> <tz>` forms) using now's evaluation instant and Location without
// reading the system clock or ambient timezone.
func ParseDate(value string, now time.Time) (object.RecordedTime, error) {
	if now.IsZero() {
		return object.RecordedTime{}, &InvalidDateError{
			Input:  value,
			Reason: "missing evaluation instant",
		}
	}
	if !isSafeEvalTime(now) {
		return object.RecordedTime{}, &InvalidDateError{
			Input:  value,
			Reason: "evaluation instant out of representable range",
		}
	}
	if value == "" {
		return object.RecordedTime{}, &InvalidDateError{
			Input:  value,
			Reason: "empty date value",
		}
	}
	sec, offsetMin, ok := parseStrictDate(value, now, false)
	if !ok {
		return object.RecordedTime{}, &InvalidDateError{
			Input:  value,
			Reason: "invalid date format",
		}
	}
	return object.RecordedTime{
		Seconds:       sec,
		OffsetMinutes: offsetMin,
	}, nil
}

// ParseApproxidate parses value under Git's strict and approximate date
// grammars (trying strict ISO 8601 / RFC 2822 / `@<epoch>` forms first and
// falling back to relative and partial calendar expressions such as
// `"yesterday"`, `"2 weeks ago"`, or `"now"` -> `now.Unix`) using now's
// evaluation instant and Location without reading the system clock or ambient
// timezone.
func ParseApproxidate(value string, now time.Time) (int64, error) {
	if now.IsZero() {
		return 0, &InvalidDateError{
			Input:  value,
			Reason: "missing evaluation instant",
		}
	}
	if !isSafeEvalTime(now) {
		return 0, &InvalidDateError{
			Input:  value,
			Reason: "evaluation instant out of representable range",
		}
	}
	if value == "" {
		return 0, &InvalidDateError{
			Input:  value,
			Reason: "empty date value",
		}
	}
	if sec, _, ok := parseStrictDate(value, now, true); ok {
		return sec, nil
	}
	sec, ok := parseApproxDate(value, now)
	if !ok {
		return 0, &InvalidDateError{
			Input:  value,
			Reason: "invalid date format",
		}
	}
	return sec, nil
}

// DateParser evaluates Git `@{<date>}` date specifications relative to an
// explicit evaluation instant `now`, implicitly satisfying
// `syntax/revparse.DateParser` without importing `syntax/revparse` or reading
// ambient clocks.
type DateParser struct {
	now time.Time
}

// NewDateParser constructs a deterministic, clock-explicit [DateParser] rooted
// at now.
func NewDateParser(now time.Time) DateParser {
	return DateParser{now: now}
}

// ParseDate parses spec into UTC Unix epoch seconds via [ParseApproxidate].
func (p DateParser) ParseDate(spec string) (int64, error) {
	return ParseApproxidate(spec, p.now)
}

func isSafeEvalTime(now time.Time) bool {
	if now.IsZero() {
		return false
	}
	sec := now.Unix()
	return sec >= minEvalUnix && sec <= maxEvalUnix
}

// standardZoneMinutes maps standard UTC/RFC 2822 and common modern timezone
// abbreviations to their signed UTC offset in minutes.
var standardZoneMinutes = map[string]int16{
	"ADT":  -3 * 60,
	"AEDT": 11 * 60,
	"AEST": 10 * 60,
	"AKDT": -8 * 60,
	"AKST": -9 * 60,
	"AST":  -4 * 60,
	"BST":  1 * 60,
	"CDT":  -5 * 60,
	"CEST": 2 * 60,
	"CET":  1 * 60,
	"CST":  -6 * 60,
	"EDT":  -4 * 60,
	"EEST": 3 * 60,
	"EET":  2 * 60,
	"EST":  -5 * 60,
	"GMT":  0,
	"HST":  -10 * 60,
	"IST":  5*60 + 30,
	"JST":  9 * 60,
	"KST":  9 * 60,
	"MDT":  -6 * 60,
	"MST":  -7 * 60,
	"NZDT": 13 * 60,
	"NZST": 12 * 60,
	"PDT":  -7 * 60,
	"PST":  -8 * 60,
	"UT":   0,
	"UTC":  0,
	"WEST": 1 * 60,
	"WET":  0,
	"Z":    0,
}

func parseStrictDate(raw string, now time.Time, allowNegative bool) (int64, int16, bool) {
	if strings.IndexByte(raw, 0) >= 0 {
		return 0, 0, false
	}
	s := trimASCIISpace(raw)
	if s == "" {
		return 0, 0, false
	}

	if s[0] == '@' {
		return parseAtEpoch(s[1:], now)
	}
	if sec, off, ok := parseUnprefixedEpoch(s); ok {
		return sec, off, true
	}
	if sec, off, ok := parseCompactISO(s, now, allowNegative); ok {
		return sec, off, true
	}
	if sec, off, ok := parseNumericDateTime(s, now, allowNegative); ok {
		return sec, off, true
	}
	if sec, off, ok := parseNamedMonthDateTime(s, now, allowNegative); ok {
		return sec, off, true
	}
	return 0, 0, false
}

// parseAtEpoch parses "<epoch>" or "<epoch> <±HHMM>" after a leading '@'.
func parseAtEpoch(rest string, now time.Time) (int64, int16, bool) {
	digits, tail := takeDigits(rest)
	if digits == "" {
		return 0, 0, false
	}
	sec, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || sec < 0 {
		return 0, 0, false
	}
	if tail == "" {
		off, okOff := localOffsetMinutesAt(sec, now)
		if !okOff {
			return 0, 0, false
		}
		return sec, off, true
	}
	if !isHorizontalSpace(tail[0]) {
		return 0, 0, false
	}
	tail = trimLeadingHorizontalSpace(tail)
	off, ok := parseRawNumericOffset(tail)
	if !ok {
		return 0, 0, false
	}
	return sec, off, true
}

// parseUnprefixedEpoch parses raw object-header "<epoch> <±HHMM>" timestamps
// whose epoch is at least minUnprefixedEpoch.
func parseUnprefixedEpoch(s string) (int64, int16, bool) {
	digits, tail := takeDigits(s)
	if len(digits) < 9 || tail == "" || !isHorizontalSpace(tail[0]) {
		return 0, 0, false
	}
	sec, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || sec < minUnprefixedEpoch {
		return 0, 0, false
	}
	tail = trimLeadingHorizontalSpace(tail)
	off, ok := parseRawNumericOffset(tail)
	if !ok {
		return 0, 0, false
	}
	return sec, off, true
}

// parseCompactISO parses YYYYMMDD[T|t| ]HH[MM[SS[.frac]]|[:MM[:SS[.frac]]]][tz].
func parseCompactISO(s string, now time.Time, allowNegative bool) (int64, int16, bool) {
	if len(s) < 11 {
		return 0, 0, false
	}
	dateDigits, tail := takeDigits(s)
	if len(dateDigits) != 8 || tail == "" {
		return 0, 0, false
	}
	if tail[0] != 'T' && tail[0] != 't' && !isHorizontalSpace(tail[0]) {
		return 0, 0, false
	}
	year, okY := parseExactInt(dateDigits[0:4])
	mon, okM := parseExactInt(dateDigits[4:6])
	day, okD := parseExactInt(dateDigits[6:8])
	if !okY || !okM || !okD || !validCalendarDate(year, mon, day) {
		return 0, 0, false
	}

	tail = tail[1:]
	if isHorizontalSpace(s[8]) {
		tail = trimLeadingHorizontalSpace(tail)
	}
	hour, min, sec, rest, ok := parseCompactOrColonTime(tail)
	if !ok {
		return 0, 0, false
	}
	offMin, hasZone, ok := parseTrailingCalendarZone(rest)
	if !ok {
		return 0, 0, false
	}
	return resolveStrictCalendarTime(year, time.Month(mon), day, hour, min, sec, offMin, hasZone, now, allowNegative)
}

func parseCompactOrColonTime(s string) (hour, min, sec int, rest string, ok bool) {
	if len(s) >= 5 && isASCIIDigit(s[0]) && isASCIIDigit(s[1]) && s[2] == ':' {
		return parseClockWithOptionalMeridiem(s, false)
	}
	digits, tail := takeDigits(s)
	hasSec := false
	switch len(digits) {
	case 2:
		hour, ok = parseExactInt(digits)
	case 4:
		var ok1, ok2 bool
		hour, ok1 = parseExactInt(digits[0:2])
		min, ok2 = parseExactInt(digits[2:4])
		ok = ok1 && ok2
	case 6:
		var ok1, ok2, ok3 bool
		hour, ok1 = parseExactInt(digits[0:2])
		min, ok2 = parseExactInt(digits[2:4])
		sec, ok3 = parseExactInt(digits[4:6])
		ok = ok1 && ok2 && ok3
		hasSec = true
	default:
		return 0, 0, 0, "", false
	}
	if !ok || !validClock(hour, min, sec) {
		return 0, 0, 0, "", false
	}
	if hasSec {
		tail, ok = skipOptionalFraction(tail)
		if !ok {
			return 0, 0, 0, "", false
		}
	}
	return hour, min, sec, tail, true
}

// parseNumericDateTime parses delimited numeric date + time timestamps
// (YYYY-MM-DD, YYYY.MM.DD, YYYY/MM/DD, MM/DD/YYYY, DD.MM.YYYY followed by time
// and optional timezone).
func parseNumericDateTime(s string, now time.Time, allowNegative bool) (int64, int16, bool) {
	year, mon, day, tail, ok := parseDelimitedDatePrefix(s)
	if !ok || tail == "" {
		return 0, 0, false
	}
	switch tail[0] {
	case 'T', 't':
		tail = tail[1:]
	case ' ', '\t':
		tail = trimLeadingHorizontalSpace(tail)
	default:
		return 0, 0, false
	}
	hour, min, sec, rest, ok := parseClockWithOptionalMeridiem(tail, true)
	if !ok {
		return 0, 0, false
	}
	offMin, hasZone, ok := parseTrailingCalendarZone(rest)
	if !ok {
		return 0, 0, false
	}
	return resolveStrictCalendarTime(year, time.Month(mon), day, hour, min, sec, offMin, hasZone, now, allowNegative)
}

// parseDelimitedDatePrefix parses a delimited numeric date token from the start
// of s, returning the date components and unconsumed tail.
func parseDelimitedDatePrefix(s string) (year, mon, day int, rest string, ok bool) {
	p1, t1 := takeDigits(s)
	if p1 == "" || len(t1) < 2 {
		return 0, 0, 0, "", false
	}
	sep := t1[0]
	if sep != '-' && sep != '.' && sep != '/' {
		return 0, 0, 0, "", false
	}
	p2, t2 := takeDigits(t1[1:])
	if p2 == "" || len(t2) < 2 || t2[0] != sep {
		return 0, 0, 0, "", false
	}
	p3, t3 := takeDigits(t2[1:])
	if p3 == "" {
		return 0, 0, 0, "", false
	}
	// Reject additional separators attached directly to the date token.
	if len(t3) > 0 && t3[0] == sep {
		return 0, 0, 0, "", false
	}

	switch {
	case len(p1) == 4 && len(p2) <= 2 && len(p3) <= 2:
		var ok1, ok2, ok3 bool
		year, ok1 = parseExactInt(p1)
		mon, ok2 = parseExactInt(p2)
		day, ok3 = parseExactInt(p3)
		if !ok1 || !ok2 || !ok3 {
			return 0, 0, 0, "", false
		}
	case sep == '/' && len(p1) <= 2 && len(p2) <= 2 && len(p3) == 4:
		var ok1, ok2, ok3 bool
		mon, ok1 = parseExactInt(p1)
		day, ok2 = parseExactInt(p2)
		year, ok3 = parseExactInt(p3)
		if !ok1 || !ok2 || !ok3 {
			return 0, 0, 0, "", false
		}
	case sep == '.' && len(p1) <= 2 && len(p2) <= 2 && len(p3) == 4:
		var ok1, ok2, ok3 bool
		day, ok1 = parseExactInt(p1)
		mon, ok2 = parseExactInt(p2)
		year, ok3 = parseExactInt(p3)
		if !ok1 || !ok2 || !ok3 {
			return 0, 0, 0, "", false
		}
	default:
		return 0, 0, 0, "", false
	}
	if !validCalendarDate(year, mon, day) {
		return 0, 0, 0, "", false
	}
	return year, mon, day, t3, true
}

// parseNamedMonthDateTime parses RFC 2822 ("Tue, 14 Nov 2023 22:13:20 +0000 (UTC)"),
// ANSI C ("Fri Jun 4 15:46:55 2010"), and named-month timestamps.
func parseNamedMonthDateTime(s string, now time.Time, allowNegative bool) (int64, int16, bool) {
	s = stripTrailingRFCComment(s)
	fields := splitSpaceFields(s)
	if len(fields) < 4 {
		return 0, 0, false
	}

	idx := 0
	if _, ok := parseWeekdayToken(strings.TrimSuffix(fields[idx], ",")); ok {
		idx++
		if idx >= len(fields) {
			return 0, 0, false
		}
	}

	var year, day int
	var mon time.Month
	var hour, min, sec int
	var hasTime bool

	rem := fields[idx:]
	if len(rem) < 4 {
		return 0, 0, false
	}

	// Pattern 1: RFC 2822 "<day> <Mon> <YYYY> <time> [AM|PM] [tz]"
	if d, okD := parseDayToken(rem[0], false); okD {
		if m, okM := parseMonthToken(rem[1]); okM {
			if y, okY := parseFourDigitYear(strings.TrimSuffix(rem[2], ",")); okY {
				year, mon, day = y, m, d
				rem = rem[3:]
				var consumed int
				hour, min, sec, consumed, hasTime = parseClockFromFields(rem)
				if !hasTime {
					return 0, 0, false
				}
				rem = rem[consumed:]
			}
		}
	}

	// Pattern 2: ANSI C "<Mon> <day> <time> [AM|PM] <YYYY> [tz]" or
	// "<Mon> <day>, <YYYY> <time> [AM|PM] [tz]"
	if !hasTime {
		m, okM := parseMonthToken(rem[0])
		if !okM {
			return 0, 0, false
		}
		d, okD := parseDayToken(strings.TrimSuffix(rem[1], ","), true)
		if !okD {
			return 0, 0, false
		}
		mon, day = m, d
		afterDay := rem[2:]
		if len(afterDay) >= 2 {
			if y, okY := parseFourDigitYear(strings.TrimSuffix(afterDay[0], ",")); okY {
				year = y
				var consumed int
				hour, min, sec, consumed, hasTime = parseClockFromFields(afterDay[1:])
				if !hasTime {
					return 0, 0, false
				}
				rem = afterDay[1+consumed:]
			} else {
				var consumed int
				hour, min, sec, consumed, hasTime = parseClockFromFields(afterDay)
				if !hasTime || consumed >= len(afterDay) {
					return 0, 0, false
				}
				y, okY := parseFourDigitYear(afterDay[consumed])
				if !okY {
					return 0, 0, false
				}
				year = y
				rem = afterDay[consumed+1:]
			}
		}
	}

	if !hasTime || !validCalendarDate(year, int(mon), day) {
		return 0, 0, false
	}

	var offMin int16
	var hasZone bool
	switch len(rem) {
	case 0:
	case 1:
		var okZ bool
		offMin, okZ = parseCalendarZoneToken(rem[0])
		if !okZ {
			return 0, 0, false
		}
		hasZone = true
	default:
		return 0, 0, false
	}

	return resolveStrictCalendarTime(year, mon, day, hour, min, sec, offMin, hasZone, now, allowNegative)
}

// stripTrailingRFCComment removes an optional trailing balanced RFC 2822
// parenthesized comment preceded by horizontal whitespace, such as " (UTC)".
func stripTrailingRFCComment(s string) string {
	if len(s) < 3 || s[len(s)-1] != ')' {
		return s
	}
	depth := 0
	for i := len(s) - 1; i >= 0; i-- {
		switch s[i] {
		case ')':
			depth++
		case '(':
			depth--
			if depth == 0 {
				if i > 0 && isHorizontalSpace(s[i-1]) {
					return trimASCIISpace(s[:i])
				}
				return s
			}
		}
	}
	return s
}

func resolveStrictCalendarTime(
	year int,
	mon time.Month,
	day, hour, min, sec int,
	offMin int16,
	hasZone bool,
	now time.Time,
	allowNegative bool,
) (int64, int16, bool) {
	if !validCalendarDate(year, int(mon), day) || !validClock(hour, min, sec) {
		return 0, 0, false
	}
	var t time.Time
	if hasZone {
		t = time.Date(year, mon, day, hour, min, sec, 0, time.FixedZone("", int(offMin)*60))
	} else {
		t = time.Date(year, mon, day, hour, min, sec, 0, now.Location())
		_, offSec := t.Zone()
		offMinInt := offSec / 60
		if offMinInt < -object.MaxOffsetMinutes || offMinInt > object.MaxOffsetMinutes {
			return 0, 0, false
		}
		offMin = int16(offMinInt)
	}
	unixSec := t.Unix()
	if !allowNegative && unixSec < 0 {
		return 0, 0, false
	}
	return unixSec, offMin, true
}

func parseApproxDate(raw string, now time.Time) (int64, bool) {
	if strings.IndexByte(raw, 0) >= 0 {
		return 0, false
	}
	s := trimASCIISpace(raw)
	if s == "" || s[0] == '@' {
		return 0, false
	}

	if equalFoldASCII(s, "now") {
		return now.Unix(), true
	}
	if equalFoldASCII(s, "never") {
		return 0, true
	}

	if sec, ok := parseRelativeAgo(s, now); ok {
		return sec, true
	}
	return parseApproxCalendarExpr(s, now)
}

// parseRelativeAgo parses "<[time.]><N> <unit> [<N> <unit> ...] ago" with dots
// or whitespace separating components.
func parseRelativeAgo(s string, now time.Time) (int64, bool) {
	tokens, okTok := splitRelativeTokens(s)
	if !okTok || len(tokens) < 3 || !equalFoldASCII(tokens[len(tokens)-1], "ago") {
		return 0, false
	}
	body := tokens[:len(tokens)-1]

	var hasTime bool
	var hour, min, sec int
	if h, m, sc, ok := parseStandaloneClockToken(body[0]); ok {
		hasTime, hour, min, sec = true, h, m, sc
		body = body[1:]
	} else if equalFoldASCII(body[0], "noon") {
		hasTime, hour, min, sec = true, 12, 0, 0
		body = body[1:]
	} else if equalFoldASCII(body[0], "midnight") {
		hasTime, hour, min, sec = true, 0, 0, 0
		body = body[1:]
	}
	if len(body) < 2 {
		return 0, false
	}

	var totalDurSec int64
	var totalMonths int64
	var totalYears int64
	var totalDays int64
	var clauses int

	for i := 0; i < len(body); {
		if equalFoldASCII(body[i], "and") && clauses > 0 && i+2 < len(body) {
			i++
		}
		if i+1 >= len(body) {
			return 0, false
		}
		count, okC := parseRelativeCount(body[i])
		if !okC {
			return 0, false
		}
		unitTok := body[i+1]
		// Allow a single trailing comma between relative clauses (e.g. "2 years, 3 months ago"),
		// never on the final unit immediately preceding "ago" or in comma-glued tokens.
		if strings.HasSuffix(unitTok, ",") {
			if i+2 >= len(body) {
				return 0, false
			}
			unitTok = unitTok[:len(unitTok)-1]
		}
		i += 2
		clauses++

		// Match calendar/duration units before weekday names so "mon"/"mons"
		// resolve to months while "monday"/"mondays" resolve to Monday.
		if kind, okU := parseRelativeUnit(unitTok); okU {
			switch kind {
			case relSecond:
				if count > uint64(maxRelativeOffsetSec-totalDurSec) {
					return 0, false
				}
				totalDurSec += int64(count)
			case relMinute:
				if count > uint64((maxRelativeOffsetSec-totalDurSec)/60) {
					return 0, false
				}
				totalDurSec += int64(count) * 60
			case relHour:
				if count > uint64((maxRelativeOffsetSec-totalDurSec)/3600) {
					return 0, false
				}
				totalDurSec += int64(count) * 3600
			case relDay:
				if count > uint64(maxRelativeOffsetSec/86_400-totalDays) {
					return 0, false
				}
				totalDays += int64(count)
			case relWeek:
				if count > uint64((maxRelativeOffsetSec/86_400-totalDays)/7) {
					return 0, false
				}
				totalDays += int64(count) * 7
			case relMonth:
				maxMonths := maxCalendarOffsetYears * 12
				if count > uint64(maxMonths-totalMonths) {
					return 0, false
				}
				totalMonths += int64(count)
			case relYear:
				if count > uint64(maxCalendarOffsetYears-totalYears) {
					return 0, false
				}
				totalYears += int64(count)
			}
			continue
		}

		if wday, okW := parseRelativeWeekday(unitTok); okW {
			if count == 0 {
				continue
			}
			daysBack := int64((int(now.Weekday()) - int(wday) + 7) % 7)
			if daysBack == 0 {
				daysBack = 7
			}
			extraWeeks := count - 1
			if extraWeeks > uint64(maxRelativeOffsetSec/(7*86_400)) {
				return 0, false
			}
			addDays := daysBack + int64(extraWeeks)*7
			if addDays > maxRelativeOffsetSec/86_400-totalDays {
				return 0, false
			}
			totalDays += addDays
			continue
		}

		return 0, false
	}

	if clauses == 0 {
		return 0, false
	}

	// Pure fixed-duration relative offsets without calendar months/years or a
	// time-of-day override subtract directly in O(1).
	if totalYears == 0 && totalMonths == 0 && !hasTime {
		if totalDays > (maxRelativeOffsetSec-totalDurSec)/86_400 {
			return 0, false
		}
		delta := totalDurSec + totalDays*86_400
		return now.Unix() - delta, true
	}

	loc := now.Location()
	y, m, d := now.Date()
	h, mn, sc := now.Clock()

	// Subtract years and months in O(1) while clamping day-of-month cleanly.
	totalSubMonths := totalYears*12 + totalMonths
	if totalSubMonths > maxCalendarOffsetYears*12 {
		return 0, false
	}
	absMonths := int64(y)*12 + int64(m-1) - totalSubMonths
	newYear := floorDiv(absMonths, 12)
	newMonth := time.Month(absMonths - newYear*12 + 1)
	if newYear < -maxCalendarOffsetYears || newYear > maxCalendarOffsetYears {
		return 0, false
	}
	maxDay := daysInMonth(int(newYear), int(newMonth))
	if d > maxDay {
		d = maxDay
	}

	// Apply explicit time-of-day override or keep now's wall-clock time.
	if hasTime {
		h, mn, sc = hour, min, sec
	}

	if totalDays > maxCalendarOffsetYears*366 {
		return 0, false
	}
	base := time.Date(int(newYear), newMonth, d, h, mn, sc, 0, loc)
	if totalDays != 0 {
		if hasTime {
			// Preserve the requested local wall-clock time across DST boundaries.
			base = time.Date(base.Year(), base.Month(), base.Day()-int(totalDays), h, mn, sc, 0, loc)
		} else {
			base = time.Unix(base.Unix()-totalDays*86_400, 0).In(loc)
		}
	}
	res := base.Unix() - totalDurSec
	if res > now.Unix() && totalYears+totalMonths+totalDays+totalDurSec > 0 && !hasTime {
		return 0, false
	}
	return res, true
}

// parseApproxCalendarExpr parses clean approximate expressions such as "today",
// "yesterday", "6am yesterday", "last Friday at noon", "July 5th", "2008-12-01",
// "06/05/2009", "06.05.2009", "Jun 6, 5AM", "15:00", "Tue, 14 Nov 2023", and
// "2000 +0000".
func parseApproxCalendarExpr(s string, now time.Time) (int64, bool) {
	fields, okF := splitApproxFields(s)
	if !okF || len(fields) == 0 {
		return 0, false
	}

	var (
		hasYear           bool
		year              int
		hasMonth          bool
		month             time.Month
		hasDay            bool
		day               int
		hasDayOff         bool
		dayOff            int
		yesterdayInstant  bool
		defaultMidnight   bool
		hasTime           bool
		hour, min, sec    int
		hasZone           bool
		zoneMin           int16
		sawSignificant    bool
		usedAt            bool
		expectTimeAfterAt bool
	)

	startIdx := 0
	hasLeadingWeekday := false
	// Allow an optional leading weekday name before an explicit calendar date
	// (e.g. "Tue, 14 Nov 2023") without treating a lone weekday or weekday +
	// relative/time-only expression ("Tue 15:00", "Mon yesterday") as valid.
	if len(fields) > 1 {
		if _, okW := parseWeekdayToken(fields[0]); okW {
			startIdx = 1
			hasLeadingWeekday = true
		}
	}

	for i := startIdx; i < len(fields); i++ {
		tok := fields[i]

		if expectTimeAfterAt {
			switch {
			case equalFoldASCII(tok, "midnight"):
				hasTime, hour, min, sec = true, 0, 0, 0
				expectTimeAfterAt = false
				continue
			case equalFoldASCII(tok, "noon"):
				hasTime, hour, min, sec = true, 12, 0, 0
				expectTimeAfterAt = false
				continue
			default:
				h, mn, sc, consumed, okC := parseClockFromFields(fields[i:])
				if !okC {
					return 0, false
				}
				hasTime, hour, min, sec = true, h, mn, sc
				expectTimeAfterAt = false
				i += consumed - 1
				continue
			}
		}

		if equalFoldASCII(tok, "at") {
			if !sawSignificant || hasTime || usedAt || i+1 >= len(fields) {
				return 0, false
			}
			usedAt = true
			expectTimeAfterAt = true
			continue
		}
		if equalFoldASCII(tok, "today") {
			if hasDayOff || hasYear || hasMonth || hasDay {
				return 0, false
			}
			hasDayOff = true
			dayOff = 0
			defaultMidnight = true
			sawSignificant = true
			continue
		}
		if equalFoldASCII(tok, "yesterday") {
			if hasDayOff || hasYear || hasMonth || hasDay {
				return 0, false
			}
			hasDayOff = true
			dayOff = -1
			yesterdayInstant = true
			sawSignificant = true
			continue
		}
		if equalFoldASCII(tok, "midnight") {
			if hasTime {
				return 0, false
			}
			hasTime = true
			hour, min, sec = 0, 0, 0
			sawSignificant = true
			continue
		}
		if equalFoldASCII(tok, "noon") {
			if hasTime {
				return 0, false
			}
			hasTime = true
			hour, min, sec = 12, 0, 0
			sawSignificant = true
			continue
		}
		if equalFoldASCII(tok, "last") {
			if i+1 >= len(fields) || hasDayOff || hasYear || hasMonth || hasDay {
				return 0, false
			}
			wday, okW := parseWeekdayToken(fields[i+1])
			if !okW {
				return 0, false
			}
			daysBack := (int(now.Weekday()) - int(wday) + 7) % 7
			if daysBack == 0 {
				daysBack = 7
			}
			hasDayOff = true
			dayOff = -daysBack
			sawSignificant = true
			i++
			continue
		}

		// Delimited numeric date token (YYYY-MM-DD, YYYY.MM.DD, YYYY/MM/DD, MM/DD/YYYY, DD.MM.YYYY).
		if y, m, d, rest, ok := parseDelimitedDatePrefix(tok); ok && rest == "" {
			if hasYear || hasMonth || hasDay || hasDayOff {
				return 0, false
			}
			hasYear, hasMonth, hasDay = true, true, true
			year, month, day = y, time.Month(m), d
			sawSignificant = true
			continue
		}

		// Clock token ("3:00", "15:00", "6am", "6pm", "6 AM", "11:11:11PM", or "<clock> AM/PM").
		if h, mn, sc, consumed, ok := parseClockFromFields(fields[i:]); ok {
			if hasTime {
				return 0, false
			}
			hasTime = true
			hour, min, sec = h, mn, sc
			sawSignificant = true
			i += consumed - 1
			continue
		}

		// Named month ("Jun", "July", "November", ...).
		if m, ok := parseMonthToken(tok); ok {
			if hasMonth || hasDayOff {
				return 0, false
			}
			hasMonth = true
			month = m
			sawSignificant = true
			continue
		}

		// 4-digit year ("2000", "2009").
		if y, ok := parseFourDigitYear(tok); ok {
			if hasYear || hasDayOff {
				return 0, false
			}
			hasYear = true
			year = y
			sawSignificant = true
			continue
		}

		// Day of month ("5th", "6", "7", "14").
		if d, ok := parseDayToken(tok, true); ok {
			if hasDay || hasDayOff {
				return 0, false
			}
			hasDay = true
			day = d
			sawSignificant = true
			continue
		}

		// Timezone token ("Z", "+0000", "-05:00", "EST", ...).
		if z, ok := parseCalendarZoneToken(tok); ok {
			if hasZone {
				return 0, false
			}
			hasZone = true
			zoneMin = z
			continue
		}

		// Unrecognized token: fail closed.
		return 0, false
	}

	if !sawSignificant || expectTimeAfterAt {
		return 0, false
	}
	if hasDay && !hasMonth {
		return 0, false
	}
	if hasLeadingWeekday && (!hasMonth || !hasDay || hasDayOff) {
		return 0, false
	}

	// Bare "yesterday" without a time override or explicit zone subtracts one
	// exact 24-hour day from the evaluation instant.
	if yesterdayInstant && !hasTime && !hasZone {
		return now.Unix() - 86_400, true
	}

	loc := now.Location()
	y, m, d := now.Date()
	h, mn, sc := now.Clock()

	if hasDayOff {
		shifted := time.Date(y, m, d+dayOff, 0, 0, 0, 0, loc)
		y, m, d = shifted.Date()
		if defaultMidnight && !hasTime {
			h, mn, sc = 0, 0, 0
		}
	}
	if hasYear {
		y = year
	}
	if hasMonth {
		m = month
	}
	if hasDay {
		if !validCalendarDate(y, int(m), day) {
			return 0, false
		}
		d = day
	} else {
		maxD := daysInMonth(y, int(m))
		if d > maxD {
			d = maxD
		}
	}
	if hasTime {
		h, mn, sc = hour, min, sec
	}
	if hasZone {
		loc = time.FixedZone("", int(zoneMin)*60)
	}

	return time.Date(y, m, d, h, mn, sc, 0, loc).Unix(), true
}

type relUnit uint8

const (
	relSecond relUnit = iota
	relMinute
	relHour
	relDay
	relWeek
	relMonth
	relYear
)

func parseRelativeUnit(tok string) (relUnit, bool) {
	switch strings.ToLower(tok) {
	case "sec", "secs", "second", "seconds":
		return relSecond, true
	case "min", "mins", "minute", "minutes":
		return relMinute, true
	case "hr", "hrs", "hour", "hours":
		return relHour, true
	case "day", "days":
		return relDay, true
	case "wk", "wks", "week", "weeks":
		return relWeek, true
	case "mon", "mons", "month", "months":
		return relMonth, true
	case "yr", "yrs", "year", "years":
		return relYear, true
	default:
		return 0, false
	}
}

func parseRelativeCount(tok string) (uint64, bool) {
	if isAllDigits(tok) {
		n, err := strconv.ParseUint(tok, 10, 64)
		return n, err == nil
	}
	switch strings.ToLower(tok) {
	case "a", "an", "one":
		return 1, true
	case "two":
		return 2, true
	case "three":
		return 3, true
	case "four":
		return 4, true
	case "five":
		return 5, true
	case "six":
		return 6, true
	case "seven":
		return 7, true
	case "eight":
		return 8, true
	case "nine":
		return 9, true
	case "ten":
		return 10, true
	default:
		return 0, false
	}
}

func parseRelativeWeekday(tok string) (time.Weekday, bool) {
	if w, ok := parseWeekdayToken(tok); ok {
		return w, true
	}
	lower := strings.ToLower(tok)
	if strings.HasSuffix(lower, "s") {
		return parseWeekdayToken(lower[:len(lower)-1])
	}
	return 0, false
}

func parseWeekdayToken(tok string) (time.Weekday, bool) {
	switch strings.ToLower(tok) {
	case "sun", "sunday":
		return time.Sunday, true
	case "mon", "monday":
		return time.Monday, true
	case "tue", "tues", "tuesday":
		return time.Tuesday, true
	case "wed", "wednesday":
		return time.Wednesday, true
	case "thu", "thur", "thurs", "thursday":
		return time.Thursday, true
	case "fri", "friday":
		return time.Friday, true
	case "sat", "saturday":
		return time.Saturday, true
	default:
		return 0, false
	}
}

func parseMonthToken(tok string) (time.Month, bool) {
	switch strings.ToLower(tok) {
	case "jan", "january":
		return time.January, true
	case "feb", "february":
		return time.February, true
	case "mar", "march":
		return time.March, true
	case "apr", "april":
		return time.April, true
	case "may":
		return time.May, true
	case "jun", "june":
		return time.June, true
	case "jul", "july":
		return time.July, true
	case "aug", "august":
		return time.August, true
	case "sep", "sept", "september":
		return time.September, true
	case "oct", "october":
		return time.October, true
	case "nov", "november":
		return time.November, true
	case "dec", "december":
		return time.December, true
	default:
		return 0, false
	}
}

func parseFourDigitYear(tok string) (int, bool) {
	if len(tok) != 4 || !isAllDigits(tok) {
		return 0, false
	}
	y, ok := parseExactInt(tok)
	if !ok || y < 1 || y > 9999 {
		return 0, false
	}
	return y, true
}

func parseDayToken(tok string, allowOrdinal bool) (int, bool) {
	s := tok
	if allowOrdinal && len(s) >= 3 {
		lower := strings.ToLower(s)
		for _, suf := range []string{"st", "nd", "rd", "th"} {
			if strings.HasSuffix(lower, suf) {
				s = s[:len(s)-2]
				break
			}
		}
	}
	if len(s) < 1 || len(s) > 2 || !isAllDigits(s) {
		return 0, false
	}
	d, ok := parseExactInt(s)
	if !ok || d < 1 || d > 31 {
		return 0, false
	}
	return d, true
}

// parseClockFromFields parses a clock expression starting at fields[0],
// consuming 1 or 2 fields when followed by a separate "AM"/"PM" token.
func parseClockFromFields(fields []string) (hour, min, sec, consumed int, ok bool) {
	if len(fields) == 0 {
		return 0, 0, 0, 0, false
	}
	tok := fields[0]

	// Form 1: "<H>AM" or "<H>PM" (e.g., "5AM", "6pm", "12PM").
	if h, okH := parseMeridiemHourToken(tok); okH {
		return h, 0, 0, 1, true
	}

	// Form 2: "<H> AM" or "<H> PM" (e.g., "6 AM", "12 PM").
	if len(fields) >= 2 && len(tok) >= 1 && len(tok) <= 2 && isAllDigits(tok) {
		if h, okH := parseExactInt(tok); okH {
			if adj, okM := applyMeridiemToken(h, fields[1]); okM {
				return adj, 0, 0, 2, true
			}
		}
	}

	// Form 3: "HH:MM[:SS[.frac]][AM|PM]" or "HH:MM[:SS[.frac]]" + "AM"|"PM".
	h, m, sc, rest, hasMeridiem, okC := parseColonClockPrefix(tok, true)
	if !okC || rest != "" {
		return 0, 0, 0, 0, false
	}
	if !hasMeridiem && len(fields) >= 2 {
		if adj, okM := applyMeridiemToken(h, fields[1]); okM {
			return adj, m, sc, 2, true
		}
	}
	return h, m, sc, 1, true
}

func parseStandaloneClockToken(tok string) (hour, min, sec int, ok bool) {
	if h, okH := parseMeridiemHourToken(tok); okH {
		return h, 0, 0, true
	}
	h, m, sc, rest, _, okC := parseColonClockPrefix(tok, true)
	if !okC || rest != "" {
		return 0, 0, 0, false
	}
	return h, m, sc, true
}

func parseMeridiemHourToken(tok string) (int, bool) {
	if len(tok) < 3 || len(tok) > 4 {
		return 0, false
	}
	suf := tok[len(tok)-2:]
	isAM := equalFoldASCII(suf, "am")
	isPM := equalFoldASCII(suf, "pm")
	if !isAM && !isPM {
		return 0, false
	}
	numStr := tok[:len(tok)-2]
	if !isAllDigits(numStr) {
		return 0, false
	}
	h, ok := parseExactInt(numStr)
	if !ok || h < 1 || h > 12 {
		return 0, false
	}
	if isAM {
		return h % 12, true
	}
	return (h % 12) + 12, true
}

func applyMeridiemToken(hour int, tok string) (int, bool) {
	isAM := equalFoldASCII(tok, "am")
	isPM := equalFoldASCII(tok, "pm")
	if !isAM && !isPM {
		return 0, false
	}
	if hour < 1 || hour > 12 {
		return 0, false
	}
	if isAM {
		return hour % 12, true
	}
	return (hour % 12) + 12, true
}

func parseClockWithOptionalMeridiem(s string, allowMeridiem bool) (hour, min, sec int, rest string, ok bool) {
	h, m, sc, tail, hasMeridiem, okC := parseColonClockPrefix(s, allowMeridiem)
	if !okC {
		return 0, 0, 0, "", false
	}
	if allowMeridiem && !hasMeridiem && len(tail) >= 3 && isHorizontalSpace(tail[0]) {
		trimmed := trimLeadingHorizontalSpace(tail)
		if len(trimmed) >= 2 && (len(trimmed) == 2 || isHorizontalSpace(trimmed[2])) {
			if adj, okM := applyMeridiemToken(h, trimmed[:2]); okM {
				return adj, m, sc, trimmed[2:], true
			}
		}
	}
	return h, m, sc, tail, true
}

func parseColonClockPrefix(s string, allowMeridiem bool) (hour, min, sec int, rest string, hasMeridiem, ok bool) {
	hStr, t1 := takeDigits(s)
	if len(hStr) < 1 || len(hStr) > 2 || len(t1) < 2 || t1[0] != ':' {
		return 0, 0, 0, "", false, false
	}
	mStr, t2 := takeDigits(t1[1:])
	if len(mStr) != 2 {
		return 0, 0, 0, "", false, false
	}
	var okH, okM bool
	hour, okH = parseExactInt(hStr)
	min, okM = parseExactInt(mStr)
	if !okH || !okM {
		return 0, 0, 0, "", false, false
	}

	tail := t2
	hasSec := false
	if len(tail) > 0 && tail[0] == ':' {
		sStr, t3 := takeDigits(tail[1:])
		if len(sStr) != 2 {
			return 0, 0, 0, "", false, false
		}
		var okS bool
		sec, okS = parseExactInt(sStr)
		if !okS {
			return 0, 0, 0, "", false, false
		}
		hasSec = true
		tail = t3
	}

	if hasSec {
		var okFrac bool
		tail, okFrac = skipOptionalFraction(tail)
		if !okFrac {
			return 0, 0, 0, "", false, false
		}
	}

	if allowMeridiem && len(tail) >= 2 &&
		(len(tail) == 2 || isHorizontalSpace(tail[2])) {
		if adj, okM := applyMeridiemToken(hour, tail[:2]); okM {
			hour = adj
			hasMeridiem = true
			tail = tail[2:]
		}
	}

	if !validClock(hour, min, sec) {
		return 0, 0, 0, "", false, false
	}
	return hour, min, sec, tail, hasMeridiem, true
}

func skipOptionalFraction(s string) (string, bool) {
	if len(s) == 0 || (s[0] != '.' && s[0] != ',') {
		return s, true
	}
	digits, tail := takeDigits(s[1:])
	if digits == "" {
		return "", false
	}
	return tail, true
}

// parseTrailingCalendarZone parses an optional trailing timezone (after optional
// whitespace), requiring the entire remainder to be consumed.
func parseTrailingCalendarZone(rest string) (int16, bool, bool) {
	if rest == "" {
		return 0, false, true
	}
	trimmed := trimLeadingHorizontalSpace(rest)
	if trimmed == "" {
		return 0, false, true
	}
	off, ok := parseCalendarZoneToken(trimmed)
	if !ok {
		return 0, false, false
	}
	return off, true, true
}

// parseRawNumericOffset parses a strict 4-digit object-header offset ([+-]HHMM)
// bounded by object.MaxOffsetMinutes (±99:59).
func parseRawNumericOffset(tok string) (int16, bool) {
	if len(tok) != 5 || (tok[0] != '+' && tok[0] != '-') {
		return 0, false
	}
	if !isAllDigits(tok[1:]) {
		return 0, false
	}
	hh, okH := parseExactInt(tok[1:3])
	mm, okM := parseExactInt(tok[3:5])
	if !okH || !okM || mm >= 60 {
		return 0, false
	}
	total := hh*60 + mm
	if total > object.MaxOffsetMinutes {
		return 0, false
	}
	if tok[0] == '-' {
		return int16(-total), true
	}
	return int16(total), true
}

// parseCalendarZoneToken parses Z, ±HH:MM, ±HHMM, ±HH (bounded by ±23:59), or a
// standard named timezone abbreviation.
func parseCalendarZoneToken(tok string) (int16, bool) {
	if tok == "" {
		return 0, false
	}
	if tok == "Z" || tok == "z" {
		return 0, true
	}
	if tok[0] == '+' || tok[0] == '-' {
		sign := 1
		if tok[0] == '-' {
			sign = -1
		}
		body := tok[1:]
		var hh, mm int
		var okH, okM bool
		switch len(body) {
		case 2:
			if !isAllDigits(body) {
				return 0, false
			}
			hh, okH = parseExactInt(body)
			okM = true
		case 4:
			if !isAllDigits(body) {
				return 0, false
			}
			hh, okH = parseExactInt(body[0:2])
			mm, okM = parseExactInt(body[2:4])
		case 5:
			if body[2] != ':' || !isAllDigits(body[0:2]) || !isAllDigits(body[3:5]) {
				return 0, false
			}
			hh, okH = parseExactInt(body[0:2])
			mm, okM = parseExactInt(body[3:5])
		default:
			return 0, false
		}
		if !okH || !okM || hh > 23 || mm >= 60 {
			return 0, false
		}
		total := hh*60 + mm
		if total > maxCalendarZoneMinutes {
			return 0, false
		}
		return int16(sign * total), true
	}
	if mins, ok := standardZoneMinutes[strings.ToUpper(tok)]; ok {
		return mins, true
	}
	return 0, false
}

func localOffsetMinutesAt(unixSec int64, now time.Time) (int16, bool) {
	var offSec int
	if unixSec >= minEvalUnix && unixSec <= maxEvalUnix {
		_, offSec = time.Unix(unixSec, 0).In(now.Location()).Zone()
	} else {
		_, offSec = now.Zone()
	}
	offMinInt := offSec / 60
	if offMinInt < -object.MaxOffsetMinutes || offMinInt > object.MaxOffsetMinutes {
		return 0, false
	}
	return int16(offMinInt), true
}

func validCalendarDate(year, month, day int) bool {
	if year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 {
		return false
	}
	return day <= daysInMonth(year, month)
}

func validClock(hour, min, sec int) bool {
	return hour >= 0 && hour <= 23 && min >= 0 && min <= 59 && sec >= 0 && sec <= 59
}

func daysInMonth(year, month int) int {
	switch time.Month(month) {
	case time.April, time.June, time.September, time.November:
		return 30
	case time.February:
		if isLeapYear(year) {
			return 29
		}
		return 28
	default:
		return 31
	}
}

func isLeapYear(year int) bool {
	return (year%4 == 0 && year%100 != 0) || year%400 == 0
}

func floorDiv(a, b int64) int64 {
	q := a / b
	r := a % b
	if r < 0 {
		q--
	}
	return q
}

func takeDigits(s string) (digits, rest string) {
	i := 0
	for i < len(s) && isASCIIDigit(s[i]) {
		i++
	}
	return s[:i], s[i:]
}

func parseExactInt(s string) (int, bool) {
	if s == "" || !isAllDigits(s) {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

func isHorizontalSpace(c byte) bool {
	return c == ' ' || c == '\t'
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func trimASCIISpace(s string) string {
	start := 0
	for start < len(s) && isASCIISpace(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isASCIISpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func trimLeadingHorizontalSpace(s string) string {
	i := 0
	for i < len(s) && isHorizontalSpace(s[i]) {
		i++
	}
	return s[i:]
}

func splitSpaceFields(s string) []string {
	var out []string
	i := 0
	for i < len(s) {
		for i < len(s) && isASCIISpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		start := i
		for i < len(s) && !isASCIISpace(s[i]) {
			i++
		}
		out = append(out, s[start:i])
	}
	return out
}

// splitApproxFields splits an approximate calendar expression on ASCII
// whitespace, permitting at most a single trailing comma on non-final tokens
// (such as "Jun 6, 5AM" or "Tue, 14 Nov 2023") while rejecting leading,
// trailing, standalone, repeated, or mid-token commas.
func splitApproxFields(s string) ([]string, bool) {
	raw := splitSpaceFields(s)
	if len(raw) == 0 {
		return nil, false
	}
	out := make([]string, len(raw))
	for i, tok := range raw {
		if tok[0] == ',' {
			return nil, false
		}
		if tok[len(tok)-1] == ',' {
			if i == len(raw)-1 {
				return nil, false
			}
			tok = tok[:len(tok)-1]
			if tok == "" {
				return nil, false
			}
		}
		if strings.IndexByte(tok, ',') >= 0 {
			return nil, false
		}
		out[i] = tok
	}
	return out, true
}

// splitRelativeTokens splits a relative "... ago" expression on ASCII
// whitespace and single dots, rejecting leading, trailing, or repeated dots.
func splitRelativeTokens(s string) ([]string, bool) {
	if s == "" || s[0] == '.' || s[len(s)-1] == '.' {
		return nil, false
	}
	var out []string
	i := 0
	for i < len(s) {
		dots := 0
		for i < len(s) && (isASCIISpace(s[i]) || s[i] == '.') {
			if s[i] == '.' {
				dots++
				if dots > 1 {
					return nil, false
				}
			}
			i++
		}
		if i >= len(s) {
			break
		}
		start := i
		for i < len(s) && !isASCIISpace(s[i]) && s[i] != '.' {
			i++
		}
		tok := s[start:i]
		// A trailing comma may only separate whitespace-delimited clauses, never dots.
		if strings.HasSuffix(tok, ",") && i < len(s) && s[i] == '.' {
			return nil, false
		}
		if strings.IndexByte(strings.TrimSuffix(tok, ","), ',') >= 0 {
			return nil, false
		}
		out = append(out, tok)
	}
	return out, true
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
