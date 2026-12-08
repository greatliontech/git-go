package object

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MaxOffsetMinutes is the maximum absolute UTC offset (in minutes) representable
// in Git's "+HHMM" / "-HHMM" identity timestamp encoding (±99:59).
const MaxOffsetMinutes = 99*60 + 59

type (
	// RecordedTime holds a Unix timestamp in seconds paired with a signed UTC
	// offset in minutes as recorded in Git commit and tag headers.
	RecordedTime struct {
		Seconds       int64
		OffsetMinutes int16
	}
	// Identity holds an author, committer, or tagger name, email address, and
	// [RecordedTime].
	Identity struct {
		Name, Email string
		When        RecordedTime
	}
)

// ValidZone reports whether t.OffsetMinutes lies within [MaxOffsetMinutes] minutes of UTC.
func (t RecordedTime) ValidZone() bool {
	return t.OffsetMinutes >= -MaxOffsetMinutes && t.OffsetMinutes <= MaxOffsetMinutes
}

// CheckedTime converts t to a [time.Time] in its fixed UTC offset zone,
// returning [*TimeOutOfRangeError] if !t.ValidZone().
func (t RecordedTime) CheckedTime() (time.Time, error) {
	if !t.ValidZone() {
		return time.Time{}, &TimeOutOfRangeError{Seconds: t.Seconds, OffsetMinutes: int(t.OffsetMinutes)}
	}
	return t.Time(), nil
}

// Time converts t to a [time.Time] in its fixed UTC offset zone.
func (t RecordedTime) Time() time.Time {
	return time.Unix(t.Seconds, 0).In(time.FixedZone("", int(t.OffsetMinutes)*60))
}

// FormatGit formats t in Git's canonical "<seconds> <±HHMM>" wire representation.
func (t RecordedTime) FormatGit() string {
	sign, off := '+', int(t.OffsetMinutes)
	if off < 0 {
		sign, off = '-', -off
	}
	return fmt.Sprintf("%d %c%02d%02d", t.Seconds, sign, off/60, off%60)
}

func validateIdentity(id Identity, field string) error {
	bad := strings.ContainsAny(id.Name, "<>\x00\n") || strings.HasSuffix(id.Name, " ") || strings.HasSuffix(id.Name, "\t") || strings.ContainsAny(id.Email, "<>\x00\n")
	return cmp.Or(checkRule(bad, "unencodableIdentity", field), checkRule(!id.When.ValidZone(), "badTimezone", field))
}
func formatIdentity(id Identity) string {
	return id.Name + " <" + id.Email + "> " + id.When.FormatGit()
}
func interpretIdentity(line, field string) (Identity, error) {
	if strings.ContainsAny(line, "\x00\n") {
		return Identity{}, &MalformedObjectError{Field: field}
	}
	rawName, afterLT, _ := strings.Cut(line, "<")
	email, tail, ok := strings.Cut(afterLT, ">")
	trimmed := strings.TrimLeft(tail, " \t")
	if !ok || strings.Contains(rawName, ">") || strings.Contains(email, "<") || len(trimmed) == len(tail) {
		return Identity{}, &MalformedObjectError{Field: field}
	}
	secToken, rest, _ := strings.Cut(strings.ReplaceAll(trimmed, "\t", " "), " ")
	sec, secErr := strconv.ParseInt(secToken, 10, 64)
	tz := strings.TrimLeft(rest, " ")
	if secErr != nil || len(tz) != 5 || (tz[0] != '+' && tz[0] != '-') {
		return Identity{}, &MalformedObjectError{Field: field}
	}
	hhmm, tzErr := strconv.ParseUint(tz[1:], 10, 16)
	if tzErr != nil || hhmm%100 >= 60 {
		return Identity{}, &MalformedObjectError{Field: field}
	}
	off := int16((hhmm/100)*60 + hhmm%100)
	if tz[0] == '-' {
		off = -off
	}
	return Identity{Name: strings.TrimRight(rawName, " \t"), Email: email, When: RecordedTime{Seconds: sec, OffsetMinutes: off}}, nil
}
