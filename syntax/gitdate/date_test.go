package gitdate_test

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"pgregory.net/rapid"
)

func TestParseDateFormatsAndBoundaries(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 11, 9, 15, 30, 0, 0, time.FixedZone("EET", 2*3600))

	validCases := []struct {
		raw        string
		now        time.Time
		wantSec    int64
		wantOffset int16
	}{
		// ISO-8601 standard, compact, reduced precision, and fractional-second forms:
		{"2023-11-14T22:13:20Z", fixedNow, 1700000000, 0},
		{"2023-11-14T22:13:20+02:00", fixedNow, 1700000000 - 2*3600, 120},
		{"2023-11-14 22:13:20 -0500", fixedNow, 1700000000 + 5*3600, -300},
		{"2008.02.14 20:30:45 -0500", fixedNow, 1203039045, -300},
		{"20080214T20:30:45Z", fixedNow, 1203021045, 0},
		{"20080214T20:30Z", fixedNow, 1203021000, 0},
		{"20080214T20Z", fixedNow, 1203019200, 0},
		{"20080214T203045Z", fixedNow, 1203021045, 0},
		{"20080214T2030Z", fixedNow, 1203021000, 0},
		{"20080214T000000.20Z", fixedNow, 1202947200, 0},
		{"20080214T00:00:00.20Z", fixedNow, 1202947200, 0},
		{"20080214T203045-04:00", fixedNow, 1203035445, -240},
		{"20080214T203045.019-04:00", fixedNow, 1203035445, -240},
		{"2008-02-14 20:30:45.019-04:00", fixedNow, 1203035445, -240},
		{"2008-02-14 20:30:45 -0015", fixedNow, 1203021945, -15},
		{"2008-02-14 20:30:45 -05", fixedNow, 1203039045, -300},
		{"2008-02-14 20:30:45 -05:00", fixedNow, 1203039045, -300},

		// RFC 2822 (including trailing parenthesized timezone comments) and named-timezone forms:
		{"Tue, 14 Nov 2023 22:13:20 +0000", fixedNow, 1700000000, 0},
		{"Tue, 14 Nov 2023 22:13:20 +0000 (UTC)", fixedNow, 1700000000, 0},
		{"Mon, 15 Jan 2024 10:00:00 -0800 (PST)", fixedNow, 1705341600, -480},
		{"Tue, 14 Nov 2023 23:13:20 +0100", fixedNow, 1700000000, 60},
		{"Thu, 7 Apr 2005 15:14:13 -0700", fixedNow, 1112912053, -420},
		{"Tue, 14 Nov 2023 17:13:20 EST", fixedNow, 1700000000, -300},
		{"Tue, 14 Nov 2023 18:13:20 EDT", fixedNow, 1700000000, -240},
		{"Wed, 15 Nov 2023 07:13:20 JST", fixedNow, 1700000000, 540},

		// Unzoned timestamps resolve against now.Location() (EET = +0200, UTC = +0000):
		{"2023-11-15 00:13:20", fixedNow, 1700000000, 120},
		{"2008-02-14 20:30:45", time.Unix(1251660000, 0).UTC(), 1203021045, 0},

		// @<epoch>, @<epoch> <tz>, and <epoch> <tz> object-header forms:
		{"@0", fixedNow, 0, 120},
		{"@1", fixedNow, 1, 120},
		{"@99999999", fixedNow, 99999999, 120},
		{"@0 +0000", fixedNow, 0, 0},
		{"@99999999 +0000", fixedNow, 99999999, 0},
		{"@100000000 +0000", fixedNow, 100000000, 0},
		{"100000000 +0000", fixedNow, 100000000, 0},
		{"@1700000000", fixedNow, 1700000000, 120},
		{"@1700000000 -0700", fixedNow, 1700000000, -420},
		{"@100000000 -0001", fixedNow, 100000000, -1},
		{"100000000 -0001", fixedNow, 100000000, -1},
		{"1700000000 +0530", fixedNow, 1700000000, 330},
		{"@1700000000 +0200\n", fixedNow, 1700000000, 120},
		{"@42 +9959", fixedNow, 42, object.MaxOffsetMinutes},
		{"@42 -9959", fixedNow, 42, -object.MaxOffsetMinutes},
		{"@9223372036854775807 +0000", fixedNow, math.MaxInt64, 0},

		// Unix epoch lower bound and post-2099 calendar timestamps:
		{"1970-01-01 00:00:00 +00", fixedNow, 0, 0},
		{"1970-01-01 00:00:00 Z", fixedNow, 0, 0},
		{"1970-01-01 00:00:00 -01", fixedNow, 3600, -60},
		{"1970-01-01 01:00:00 +01", fixedNow, 0, 60},
		{"2099-12-31 23:59:59 +00", fixedNow, 4102444799, 0},
		{"2099-12-31 23:59:59 +01", fixedNow, 4102444799 - 3600, 60},
		{"2099-12-31 22:59:59 -01", fixedNow, 4102444799, -60},
		{"2100-01-01 00:00:00 Z", fixedNow, 4102444800, 0},
	}

	for _, tc := range validCases {
		got, err := gitdate.ParseDate(tc.raw, tc.now)
		if err != nil {
			t.Fatalf("ParseDate(%q) unexpected error: %v", tc.raw, err)
		}
		if got.Seconds != tc.wantSec || got.OffsetMinutes != tc.wantOffset {
			t.Fatalf("ParseDate(%q) = %+v, want Seconds=%d OffsetMinutes=%d",
				tc.raw, got, tc.wantSec, tc.wantOffset)
		}
		if !got.ValidZone() {
			t.Fatalf("ParseDate(%q) returned out-of-range zone %+v", tc.raw, got)
		}
	}

	// Missing evaluation instant (zero time.Time):
	_, zeroErr := gitdate.ParseDate("2023-11-14T22:13:20Z", time.Time{})
	if !errors.Is(zeroErr, gitdate.ErrInvalidDate) {
		t.Fatalf("ParseDate(zero now) = %v, want ErrInvalidDate", zeroErr)
	}
	var zeroInv *gitdate.InvalidDateError
	if !errors.As(zeroErr, &zeroInv) || zeroInv.Input != "2023-11-14T22:13:20Z" || zeroInv.Reason != "missing evaluation instant" {
		t.Fatalf("ParseDate(zero now) InvalidDateError = %+v", zeroInv)
	}

	// Empty date string:
	_, emptyErr := gitdate.ParseDate("", fixedNow)
	if !errors.Is(emptyErr, gitdate.ErrInvalidDate) {
		t.Fatalf("ParseDate(\"\") = %v, want ErrInvalidDate", emptyErr)
	}
	var emptyInv *gitdate.InvalidDateError
	if !errors.As(emptyErr, &emptyInv) || emptyInv.Input != "" || emptyInv.Reason != "empty date value" {
		t.Fatalf("ParseDate(\"\") InvalidDateError = %+v", emptyInv)
	}

	// Relative date expressions, incomplete dates, small unprefixed epochs, and out-of-range offsets
	// must be rejected by strict ParseDate:
	invalidCases := []string{
		"yesterday",
		"2.weeks.ago",
		"now",
		"today",
		"@-1",
		"@abc",
		"99999999 +0000",
		"@0 +9999",
		"@0 +9960",
		"@0 -9960",
		"@18446744073709551615 +0000",
		"@9223372036854775808 +0000",
		"@42 +0000 trailing",
		"2008",
		"2008-02",
		"2008-02-14",
		"2023-02-29 12:00:00 Z",
		"2023-11-14 12:34:60 Z",
		"1969-12-31 23:59:60 Z",
		"20080214T20.5Z",
		"20080214T2030.5Z",
		"2023-11-14T22:13.5Z",
		"Tue, 14 Nov 2023 22:13:20 +0000 (UTC",
		"1970-01-01 00:00:00 +01",
		"1970-01-01 00:59:59 +01",
		"1969-12-31 23:59:59 Z",
		"2100-00-00 00:00:00 Z",
		"135539090000000000",
		"   ",
		"not-a-date",
	}
	for _, bad := range invalidCases {
		_, err := gitdate.ParseDate(bad, fixedNow)
		if !errors.Is(err, gitdate.ErrInvalidDate) {
			t.Fatalf("ParseDate(%q) = %v, want ErrInvalidDate", bad, err)
		}
		var invErr *gitdate.InvalidDateError
		if !errors.As(err, &invErr) || invErr.Input != bad || invErr.Reason == "" {
			t.Fatalf("ParseDate(%q) InvalidDateError = %+v", bad, invErr)
		}
	}
	if _, err := gitdate.ParseDate("2023-11-14T22:13:20Z", time.Unix(1<<60, 0).UTC()); !errors.Is(err, gitdate.ErrInvalidDate) {
		t.Fatalf("ParseDate with extreme evaluation instant = %v, want ErrInvalidDate", err)
	}
	// Extreme FixedZone offset that would wrap int16 (65536*60s) must be rejected rather than truncating to 0.
	wrapNow := time.Unix(1700000000, 0).In(time.FixedZone("wrap", 65536*60))
	for _, expr := range []string{"@1700000000", "2023-11-14 22:13:20"} {
		if _, err := gitdate.ParseDate(expr, wrapNow); !errors.Is(err, gitdate.ErrInvalidDate) {
			t.Fatalf("ParseDate(%q, wrapNow) = %v, want ErrInvalidDate", expr, err)
		}
	}
}

func TestParseDateRecordedTimeRoundTripRapidProperties(t *testing.T) {
	t.Parallel()

	// 1. "@<epoch> <±HHMM>" ("@" + RecordedTime.FormatGit()) round-trips losslessly
	// across the full non-negative int64 epoch range and [-MaxOffsetMinutes, +MaxOffsetMinutes].
	rapid.Check(t, func(t *rapid.T) {
		sec := rapid.Int64Range(0, math.MaxInt64).Draw(t, "sec")
		off := int16(rapid.IntRange(-object.MaxOffsetMinutes, object.MaxOffsetMinutes).Draw(t, "off"))
		nowSec := rapid.Int64Range(1, 2_500_000_000).Draw(t, "nowSec")
		nowOff := rapid.IntRange(-14*60, 14*60).Draw(t, "nowOff")
		now := time.Unix(nowSec, 0).In(time.FixedZone("eval", nowOff*60))

		rt := object.RecordedTime{Seconds: sec, OffsetMinutes: off}
		raw := "@" + rt.FormatGit()
		got, err := gitdate.ParseDate(raw, now)
		if err != nil {
			t.Fatalf("ParseDate(%q) unexpected error: %v", raw, err)
		}
		if got != rt {
			t.Fatalf("ParseDate(%q) = %+v, want %+v", raw, got, rt)
		}
	})

	// 2. Bare RecordedTime.FormatGit() ("<epoch> <±HHMM>") round-trips losslessly across
	// [100_000_000, math.MaxInt64] and [-MaxOffsetMinutes, +MaxOffsetMinutes] (including -0001).
	rapid.Check(t, func(t *rapid.T) {
		sec := rapid.Int64Range(100_000_000, math.MaxInt64).Draw(t, "sec")
		off := int16(rapid.IntRange(-object.MaxOffsetMinutes, object.MaxOffsetMinutes).Draw(t, "off"))
		nowSec := rapid.Int64Range(1, 2_500_000_000).Draw(t, "nowSec")
		nowOff := rapid.IntRange(-14*60, 14*60).Draw(t, "nowOff")
		now := time.Unix(nowSec, 0).In(time.FixedZone("eval", nowOff*60))

		rt := object.RecordedTime{Seconds: sec, OffsetMinutes: off}
		raw := rt.FormatGit()
		got, err := gitdate.ParseDate(raw, now)
		if err != nil {
			t.Fatalf("ParseDate(%q) unexpected error: %v", raw, err)
		}
		if got != rt {
			t.Fatalf("ParseDate(%q) = %+v, want %+v", raw, got, rt)
		}
	})

	// 3. ISO 8601 and RFC 2822 strings formatted from RecordedTime.Time() round-trip
	// to the exact RecordedTime across [1970-01-02, 2200-12-30] and [-23:59, +23:59]
	// (including -0001).
	rapid.Check(t, func(t *rapid.T) {
		sec := rapid.Int64Range(86_400, 7_289_568_000).Draw(t, "sec")
		off := int16(rapid.IntRange(-(23*60+59), 23*60+59).Draw(t, "off"))
		now := time.Unix(1700000000, 0).UTC()

		rt := object.RecordedTime{Seconds: sec, OffsetMinutes: off}
		tm := rt.Time()

		for _, layout := range []string{
			"2006-01-02T15:04:05-07:00",
			"2006-01-02 15:04:05 -0700",
			"Mon, 02 Jan 2006 15:04:05 -0700",
		} {
			formatted := tm.Format(layout)
			got, err := gitdate.ParseDate(formatted, now)
			if err != nil {
				t.Fatalf("ParseDate(%q) [layout=%s] unexpected error: %v", formatted, layout, err)
			}
			if got != rt {
				t.Fatalf("ParseDate(%q) [layout=%s] = %+v, want %+v", formatted, layout, got, rt)
			}
		}
	})
}

func TestParseApproxidateAndDateParser(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 3, 15, 14, 30, 0, 0, time.UTC)
	parser := gitdate.NewDateParser(fixedNow)

	// "now" resolves to fixedNow.Unix() (NOT ExpiryAll / MaxInt64).
	gotNow, err := gitdate.ParseApproxidate("now", fixedNow)
	if err != nil || gotNow != fixedNow.Unix() {
		t.Fatalf("ParseApproxidate(now) = (%d, %v), want (%d, nil)", gotNow, err, fixedNow.Unix())
	}
	if dpNow, dErr := parser.ParseDate("now"); dErr != nil || dpNow != fixedNow.Unix() {
		t.Fatalf("DateParser.ParseDate(now) = (%d, %v), want (%d, nil)", dpNow, dErr, fixedNow.Unix())
	}

	// Relative approxidate ("yesterday" = fixedNow - 24h) and explicit ISO date.
	wantYesterday := fixedNow.Add(-24 * time.Hour).Unix()
	if gotYest, yErr := parser.ParseDate("yesterday"); yErr != nil || gotYest != wantYesterday {
		t.Fatalf("DateParser.ParseDate(yesterday) = (%d, %v), want (%d, nil)", gotYest, yErr, wantYesterday)
	}
	wantISO := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	if gotISO, iErr := parser.ParseDate("2026-01-01T00:00:00Z"); iErr != nil || gotISO != wantISO {
		t.Fatalf("DateParser.ParseDate(ISO) = (%d, %v), want (%d, nil)", gotISO, iErr, wantISO)
	}

	// Approximate keyword "never" resolves to Unix epoch 0; expiry-only sentinels ("false", "all") and malformed inputs are rejected.
	if gotNever, nErr := parser.ParseDate("never"); nErr != nil || gotNever != 0 {
		t.Fatalf("DateParser.ParseDate(never) = (%d, %v), want (0, nil)", gotNever, nErr)
	}
	for _, bad := range []string{"", "   ", "false", "all", "not-a-date"} {
		if _, bErr := parser.ParseDate(bad); !errors.Is(bErr, gitdate.ErrInvalidDate) {
			t.Fatalf("DateParser.ParseDate(%q) = %v, want ErrInvalidDate", bad, bErr)
		}
	}
}
