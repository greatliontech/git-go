package gitdate_test

import (
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func mustBuildPOSIXDSTLocation(t *testing.T) *time.Location {
	t.Helper()

	buildHeaderAndBlock := func() []byte {
		var b []byte
		b = append(b, "TZif2"...)
		b = append(b, make([]byte, 15)...)
		var counts [6]uint32
		counts[4] = 1 // TZif local time-type count
		counts[5] = 4 // TZif abbreviation byte count
		for _, c := range counts {
			var u [4]byte
			binary.BigEndian.PutUint32(u[:], c)
			b = append(b, u[:]...)
		}
		var utoff [4]byte
		negFiveHours := int32(-5 * 3600)
		binary.BigEndian.PutUint32(utoff[:], uint32(negFiveHours))
		b = append(b, utoff[:]...)
		b = append(b, 0, 0) // isdst=0, desigidx=0
		b = append(b, "EST\x00"...)
		return b
	}

	var tzif []byte
	tzif = append(tzif, buildHeaderAndBlock()...)
	tzif = append(tzif, buildHeaderAndBlock()...)
	tzif = append(tzif, "\nEST5EDT,M3.2.0,M11.1.0\n"...)

	loc, err := time.LoadLocationFromTZData("EST5EDT", tzif)
	if err != nil {
		t.Fatalf("LoadLocationFromTZData: %v", err)
	}
	return loc
}

func TestExpiryKindAndCutoff(t *testing.T) {
	t.Parallel()

	kindCases := []struct {
		kind gitdate.ExpiryKind
		want string
	}{
		{gitdate.ExpiryUnset, "unset"},
		{gitdate.ExpiryInstant, "instant"},
		{gitdate.ExpiryNever, "never"},
		{gitdate.ExpiryAll, "all"},
		{gitdate.ExpiryKind(99), "unknown"},
	}
	for _, tc := range kindCases {
		if got := tc.kind.String(); got != tc.want {
			t.Fatalf("ExpiryKind(%d).String() = %q, want %q", tc.kind, got, tc.want)
		}
	}

	cutoffCases := []struct {
		cutoff   gitdate.ExpiryCutoff
		wantUnix int64
	}{
		{gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 1700000000}, 1700000000},
		{gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: -42}, -42},
		{gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever, Unix: 1700000000}, 0},
		{gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll, Unix: 0}, math.MaxInt64},
		{gitdate.ExpiryCutoff{Kind: gitdate.ExpiryKind(7), Unix: 1234}, 1234},
	}
	for _, tc := range cutoffCases {
		if got := tc.cutoff.WorktreePruneUnix(); got != tc.wantUnix {
			t.Fatalf("(%+v).WorktreePruneUnix() = %d, want %d", tc.cutoff, got, tc.wantUnix)
		}
	}
	if !(gitdate.ExpiryCutoff{}).Valid() ||
		!(gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 10}).Valid() ||
		!(gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever}).Valid() ||
		!(gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}).Valid() ||
		(gitdate.ExpiryCutoff{Kind: gitdate.ExpiryUnset, Unix: 5}).Valid() ||
		(gitdate.ExpiryCutoff{Kind: gitdate.ExpiryKind(99)}).Valid() {
		t.Fatal("ExpiryCutoff.Valid() mismatch")
	}

	allTime := (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}).WorktreePruneTime()
	if !allTime.After(time.Unix(1700000000, 0).UTC()) || !allTime.Equal(time.Unix(1<<62, 999_999_999).UTC()) {
		t.Fatalf("ExpiryAll.WorktreePruneTime() = %v, want far-future infinity without int64 overflow", allTime)
	}
	neverTime := (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever, Unix: 999}).WorktreePruneTime()
	if !neverTime.Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("ExpiryNever.WorktreePruneTime() = %v, want epoch zero", neverTime)
	}
	clampHi := (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: math.MaxInt64}).WorktreePruneTime()
	if !clampHi.Equal(time.Unix(1<<62, 999_999_999).UTC()) {
		t.Fatalf("MaxInt64.WorktreePruneTime() = %v, want clamped infinity", clampHi)
	}
	clampLo := (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: math.MinInt64}).WorktreePruneTime()
	if !clampLo.Equal(time.Unix(-(1 << 62), 0).UTC()) {
		t.Fatalf("MinInt64.WorktreePruneTime() = %v, want clamped minimum", clampLo)
	}

	now := time.Unix(1_700_000_000, 0).UTC()
	if got := gitdate.DaysAgoCutoff(now, 0); got != (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 1_700_000_000}) {
		t.Fatalf("DaysAgoCutoff(0) = %+v", got)
	}
	if got := gitdate.DaysAgoCutoff(now, 15); got != (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 1_700_000_000 - 15*86400}) {
		t.Fatalf("DaysAgoCutoff(15) = %+v", got)
	}
	if got := gitdate.DaysAgoCutoff(now, -2); got != (gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 1_700_000_000 + 2*86400}) {
		t.Fatalf("DaysAgoCutoff(-2) = %+v", got)
	}
	if got := gitdate.DaysAgoCutoff(now, math.MaxInt64); got.Unix != math.MinInt64 {
		t.Fatalf("DaysAgoCutoff(MaxInt64) = %+v, want MinInt64", got)
	}
	if got := gitdate.DaysAgoCutoff(now, math.MinInt64); got.Unix != math.MaxInt64 {
		t.Fatalf("DaysAgoCutoff(MinInt64) = %+v, want MaxInt64", got)
	}
}

func TestParseExpiryDate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-expiry",
		"REQ-config-expiry-special",
		"REQ-config-expiry-grammar",
		"REQ-config-expiry-calendar",
		"REQ-config-expiry-absolute",
		"REQ-config-expiry-at",
		"REQ-config-expiry-invalid",
		"REQ-config-expiry-shared",
	)

	now := time.Unix(1700000000, 0).UTC()

	t.Run("SpecialValues", func(t *testing.T) {
		t.Parallel()
		for _, s := range []string{"never", "Never", "NEVER", "false", " never ", " false "} {
			c, err := gitdate.ParseExpiryDate(s, now)
			if err != nil {
				t.Fatalf("ParseExpiryDate(%q) unexpected error: %v", s, err)
			}
			if c.Kind != gitdate.ExpiryNever || c.Unix != 0 || c.WorktreePruneUnix() != 0 {
				t.Fatalf("ParseExpiryDate(%q) = %+v", s, c)
			}
		}
		for _, s := range []string{"now", "all", " now ", " all "} {
			c, err := gitdate.ParseExpiryDate(s, now)
			if err != nil {
				t.Fatalf("ParseExpiryDate(%q) unexpected error: %v", s, err)
			}
			if c.Kind != gitdate.ExpiryAll || c.Unix != math.MaxInt64 || c.WorktreePruneUnix() != math.MaxInt64 {
				t.Fatalf("ParseExpiryDate(%q) = %+v", s, c)
			}
		}
		// Capitalized "Now" skips the lowercase "now" expiry keyword and resolves to the evaluation instant.
		cNowCap, err := gitdate.ParseExpiryDate("Now", now)
		if err != nil {
			t.Fatalf("ParseExpiryDate(\"Now\") unexpected error: %v", err)
		}
		if cNowCap.Kind != gitdate.ExpiryInstant || cNowCap.Unix != 1700000000 {
			t.Fatalf("ParseExpiryDate(\"Now\") = %+v, want instant 1700000000", cNowCap)
		}
	})

	t.Run("ProbedSpecAndConfigExpiryAnchors", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			input string
			want  int64
		}{
			// Spec anchors at evaluation time 1700000000 UTC:
			{"@1700000000", 1700000000},
			{"@0", 0},
			{"@100", 100},
			{"@1", 1},
			{"@0 +0000", 0},
			{"@1 +0000", 1},
			{"@100 -0500", 100},
			{"2.weeks.ago", 1698790400},
			{"2 weeks ago", 1698790400},
			{"two weeks ago", 1698790400},
			{"yesterday", 1699913600},
			{"2023-11-14T22:13:20Z", 1700000000},
			{"2023-11-14 22:13:20 +0000", 1700000000},
			{"2023-11-14T22:13:20.987654Z", 1700000000},
			{"Tue, 14 Nov 2023 22:13:20 +0000", 1700000000},
			// Calendar and 12-hour AM/PM anchors (UTC):
			{"Fri Jun 4 15:46:55 2010", 1275666415},
			{"2017/11/11 11:11:11PM", 1510441871},
			{"2017/11/10 09:08:07 PM", 1510348087},
			// Relative units (singular and plural):
			{"1.second.ago", 1700000000 - 1},
			{"10.seconds.ago", 1700000000 - 10},
			{"1.minute.ago", 1700000000 - 60},
			{"5.minutes.ago", 1700000000 - 300},
			{"1.hour.ago", 1700000000 - 3600},
			{"3.hours.ago", 1700000000 - 3*3600},
			{"1.day.ago", 1700000000 - 86400},
			{"4.days.ago", 1700000000 - 4*86400},
			{"1.week.ago", 1700000000 - 7*86400},
			{"1.month.ago", 1697321600}, // 2023-10-14 22:13:20 UTC
			{"1 mon ago", 1697321600},   // "mon" resolves to month, not Monday
			{"2 mons ago", 1694729600},  // 2023-09-14 22:13:20 UTC
			{"3.months.ago", 1692051200},
			{"1 monday ago", 1700000000 - 86400},    // 2023-11-14 is Tuesday -> Monday 2023-11-13
			{"2 mondays ago", 1700000000 - 8*86400}, // Monday 2023-11-06
			{"1.year.ago", 1668464000},              // 2022-11-14 22:13:20 UTC
			{"2.years.ago", 1636928000},
			{"2 years, 3 months ago", 1628979200},
			// Pre-1970 ISO / compact / space consistency in approxidate/expiry:
			{"1969-12-31 23:59:59 Z", -1},
			{"1969-12-31T23:59:59Z", -1},
			{"19691231T235959Z", -1},
			// Date separators:
			{"2023.11.14 22:13:20", 1700000000},
			{"11/14/2023 22:13:20", 1700000000},
			{"14.11.2023 22:13:20", 1700000000},
		}

		for _, tc := range cases {
			c, err := gitdate.ParseExpiryDate(tc.input, now)
			if err != nil {
				t.Fatalf("ParseExpiryDate(%q) unexpected error: %v", tc.input, err)
			}
			if c.Kind != gitdate.ExpiryInstant || c.Unix != tc.want || c.WorktreePruneUnix() != tc.want {
				t.Fatalf("ParseExpiryDate(%q) = %+v, want instant %d", tc.input, c, tc.want)
			}
		}
	})

	t.Run("ApproxidateAnchors", func(t *testing.T) {
		t.Parallel()
		// Fixed evaluation instant: 2009-08-30 19:20:00 UTC.
		refNow := time.Unix(1251660000, 0).UTC()
		cases := []struct {
			input string
			want  string
		}{
			{"today", "2009-08-30T00:00:00Z"},
			{"5 seconds ago", "2009-08-30T19:19:55Z"},
			{"12:34:56.3.days.ago", "2009-08-27T12:34:56Z"},
			{"2.years.3.months.ago", "2007-05-30T19:20:00Z"},
			{"6am yesterday", "2009-08-29T06:00:00Z"},
			{"6 AM yesterday", "2009-08-29T06:00:00Z"},
			{"6pm yesterday", "2009-08-29T18:00:00Z"},
			{"Tue, 14 Nov 2023", "2023-11-14T19:20:00Z"},
			{"3:00", "2009-08-30T03:00:00Z"},
			{"15:00", "2009-08-30T15:00:00Z"},
			{"noon today", "2009-08-30T12:00:00Z"},
			{"noon yesterday", "2009-08-29T12:00:00Z"},
			{"last Friday at noon", "2009-08-28T12:00:00Z"},
			{"midnight", "2009-08-30T00:00:00Z"},
			{"last tuesday", "2009-08-25T19:20:00Z"},
			{"July 5th", "2009-07-05T19:20:00Z"},
			{"06/05/2009", "2009-06-05T19:20:00Z"},
			{"06.05.2009", "2009-05-06T19:20:00Z"},
			{"Jun 6, 5AM", "2009-06-06T05:00:00Z"},
			{"5AM Jun 6", "2009-06-06T05:00:00Z"},
			{"6AM, June 7, 2009", "2009-06-07T06:00:00Z"},
			{"2008-12-01", "2008-12-01T19:20:00Z"},
			{"2000 +0000", "2000-08-30T19:20:00Z"},
			{"@2000 +0000", "1970-01-01T00:33:20Z"},
		}
		for _, tc := range cases {
			wantTime, err := time.Parse(time.RFC3339, tc.want)
			if err != nil {
				t.Fatalf("time.Parse(%q): %v", tc.want, err)
			}
			got, err := gitdate.ParseExpiryDate(tc.input, refNow)
			if err != nil {
				t.Fatalf("ParseExpiryDate(%q): %v", tc.input, err)
			}
			if got.Kind != gitdate.ExpiryInstant || got.Unix != wantTime.Unix() {
				t.Fatalf("ParseExpiryDate(%q) = %+v (%s), want %d (%s)",
					tc.input, got, time.Unix(got.Unix, 0).UTC().Format(time.RFC3339), wantTime.Unix(), tc.want)
			}
		}
	})

	t.Run("TimezoneAndDSTHandling", func(t *testing.T) {
		t.Parallel()
		plusTwo := time.FixedZone("UTC+2", 2*3600)
		nowPlusTwo := time.Unix(1700000000, 0).In(plusTwo)

		// Unzoned timestamp interpreted in now's local timezone (UTC+2):
		c, err := gitdate.ParseExpiryDate("2023-11-15 00:13:20", nowPlusTwo)
		if err != nil {
			t.Fatalf("ParseExpiryDate unexpected error: %v", err)
		}
		if c.Unix != 1700000000 {
			t.Fatalf("Unix = %d, want 1700000000", c.Unix)
		}

		// Named timezone EST (-0500):
		cEST, err := gitdate.ParseExpiryDate("2023-11-14 17:13:20 EST", now)
		if err != nil {
			t.Fatalf("ParseExpiryDate(EST) unexpected error: %v", err)
		}
		if cEST.Unix != 1700000000 {
			t.Fatalf("Unix = %d, want 1700000000", cEST.Unix)
		}

		// DST transition zone (EST5EDT):
		dstLoc := mustBuildPOSIXDSTLocation(t)
		winterNow := time.Date(2023, 11, 14, 12, 0, 0, 0, dstLoc) // EST (-0500)
		oneMonthAgo, err := gitdate.ParseExpiryDate("1.month.ago", winterNow)
		if err != nil {
			t.Fatalf("ParseExpiryDate(1.month.ago in EST5EDT): %v", err)
		}
		wantOctEDT := time.Date(2023, 10, 14, 12, 0, 0, 0, dstLoc) // EDT (-0400)
		if oneMonthAgo.Unix != wantOctEDT.Unix() {
			t.Fatalf("1.month.ago across DST = %d, want %d", oneMonthAgo.Unix, wantOctEDT.Unix())
		}

		summerUnzoned, err := gitdate.ParseExpiryDate("2023-07-15 12:00:00", winterNow)
		if err != nil {
			t.Fatalf("ParseExpiryDate(summer unzoned in EST5EDT): %v", err)
		}
		wantSummerEDT := time.Date(2023, 7, 15, 12, 0, 0, 0, dstLoc)
		if summerUnzoned.Unix != wantSummerEDT.Unix() {
			t.Fatalf("summer unzoned in EST5EDT = %d, want %d", summerUnzoned.Unix, wantSummerEDT.Unix())
		}

		// Bare @N uses the supplied local timezone's offset at instant N (EST at epoch 0, EDT in July).
		atEpoch0, err := gitdate.ParseDate("@0", wantSummerEDT)
		if err != nil || atEpoch0.Seconds != 0 || atEpoch0.OffsetMinutes != -300 {
			t.Fatalf("ParseDate(@0, summerEDT) = (%+v, %v), want Seconds=0 OffsetMinutes=-300", atEpoch0, err)
		}
		atSummer, err := gitdate.ParseDate("@"+strconv.FormatInt(wantSummerEDT.Unix(), 10), winterNow)
		if err != nil || atSummer.Seconds != wantSummerEDT.Unix() || atSummer.OffsetMinutes != -240 {
			t.Fatalf("ParseDate(@summer, winterEST) = (%+v, %v), want OffsetMinutes=-240", atSummer, err)
		}
	})

	t.Run("InvalidExpiryInputs", func(t *testing.T) {
		t.Parallel()
		// Missing evaluation instant (zero time.Time):
		_, zeroErr := gitdate.ParseExpiryDate("2.weeks.ago", time.Time{})
		if !errors.Is(zeroErr, gitdate.ErrInvalidDate) {
			t.Fatalf("ParseExpiryDate(zero now) = %v, want ErrInvalidDate", zeroErr)
		}
		var zeroInv *gitdate.InvalidDateError
		if !errors.As(zeroErr, &zeroInv) || zeroInv.Input != "2.weeks.ago" || zeroInv.Reason == "" {
			t.Fatalf("ParseExpiryDate(zero now) InvalidDateError = %+v", zeroInv)
		}

		// Empty, fractional-relative, slang, malformed punctuation, or unparseable strings:
		for _, bad := range []string{
			"", "abc", "False", "ALL", "---", "   ",
			"1.5.weeks.ago", "tea last saturday", "2..weeks.ago", ".2.weeks.ago", "@-1",
			"12:30.5", "today at", "at at at today at", "2008-12-01 at", "15:00 at",
			",,,today,,,", ",,,2,,,weeks,,,ago,,,", "2,weeks,ago", "2.weeks.ago,", "2 weeks, ago",
			"Tue", "Tue 15:00", "Mon noon", "Mon yesterday", "Fri today", "Mon last Friday", "Tue, 2000",
		} {
			_, err := gitdate.ParseExpiryDate(bad, now)
			if !errors.Is(err, gitdate.ErrInvalidDate) {
				t.Fatalf("ParseExpiryDate(%q) = %v, want ErrInvalidDate", bad, err)
			}
			var invErr *gitdate.InvalidDateError
			if !errors.As(err, &invErr) || invErr.Input != bad || invErr.Reason == "" {
				t.Fatalf("ParseExpiryDate(%q) InvalidDateError = %+v", bad, invErr)
			}
		}
	})
}

func TestExpiryCutoffRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		rawKind := rapid.Uint8().Draw(t, "kind")
		unix := rapid.Int64().Draw(t, "unix")
		k := gitdate.ExpiryKind(rawKind)
		c := gitdate.ExpiryCutoff{Kind: k, Unix: unix}

		switch k {
		case gitdate.ExpiryUnset:
			if k.String() != "unset" || c.IsSet() || !k.Valid() {
				t.Fatalf("ExpiryUnset mismatch: str=%q isSet=%v", k.String(), c.IsSet())
			}
		case gitdate.ExpiryInstant:
			if k.String() != "instant" || !c.IsSet() || c.WorktreePruneUnix() != unix {
				t.Fatalf("ExpiryInstant mismatch: str=%q prune=%d want=%d", k.String(), c.WorktreePruneUnix(), unix)
			}
		case gitdate.ExpiryNever:
			if k.String() != "never" || c.WorktreePruneUnix() != 0 {
				t.Fatalf("ExpiryNever mismatch: str=%q prune=%d", k.String(), c.WorktreePruneUnix())
			}
		case gitdate.ExpiryAll:
			if k.String() != "all" || c.WorktreePruneUnix() != math.MaxInt64 {
				t.Fatalf("ExpiryAll mismatch: str=%q prune=%d", k.String(), c.WorktreePruneUnix())
			}
		default:
			if k.String() != "unknown" || c.WorktreePruneUnix() != unix {
				t.Fatalf("unknown ExpiryKind(%d) mismatch: str=%q prune=%d want=%d", rawKind, k.String(), c.WorktreePruneUnix(), unix)
			}
		}
	})
}

func TestExpiryRelativeUnitsRapidProperties(t *testing.T) {
	t.Parallel()

	now := time.Unix(1700000000, 0).UTC()
	rapid.Check(t, func(t *rapid.T) {
		unitIdx := rapid.IntRange(0, 4).Draw(t, "unitIdx")
		plural := rapid.Bool().Draw(t, "plural")
		singularUnits := []string{"second", "minute", "hour", "day", "week"}
		pluralUnits := []string{"seconds", "minutes", "hours", "days", "weeks"}
		mults := []int64{1, 60, 3600, 86400, 7 * 86400}
		n := rapid.Int64Range(1, min(9_999_999, now.Unix()/mults[unitIdx])).Draw(t, "n")
		sep := rapid.SampledFrom([]string{".", " "}).Draw(t, "sep")

		unit := pluralUnits[unitIdx]
		if !plural {
			unit = singularUnits[unitIdx]
		}
		expr := strconv.FormatInt(n, 10) + sep + unit + sep + "ago"
		c, err := gitdate.ParseExpiryDate(expr, now)
		if err != nil {
			t.Fatalf("ParseExpiryDate(%q) unexpected error: %v", expr, err)
		}
		want := now.Unix() - n*mults[unitIdx]
		if c.Kind != gitdate.ExpiryInstant || c.Unix != want {
			t.Fatalf("ParseExpiryDate(%q) = %+v, want instant %d", expr, c, want)
		}
	})

	// Months, years, and weekdays across moderate and huge N never hang and never
	// wrap signed int64 into a future timestamp (> now.Unix()).
	allUnits := []string{
		"second", "seconds", "minute", "minutes", "hour", "hours",
		"day", "days", "week", "weeks", "month", "months", "year", "years",
		"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday",
	}
	rapid.Check(t, func(t *rapid.T) {
		unit := rapid.SampledFrom(allUnits).Draw(t, "unit")
		sep := rapid.SampledFrom([]string{".", " "}).Draw(t, "sep")
		huge := rapid.Bool().Draw(t, "huge")
		var numStr string
		if huge {
			u := rapid.Uint64Range(1_000_000_000_000, math.MaxUint64).Draw(t, "u")
			numStr = strconv.FormatUint(u, 10)
		} else {
			n := rapid.Int64Range(1, 50_000).Draw(t, "n")
			numStr = strconv.FormatInt(n, 10)
		}
		expr := numStr + sep + unit + sep + "ago"
		c, err := gitdate.ParseExpiryDate(expr, now)
		if err != nil {
			if !errors.Is(err, gitdate.ErrInvalidDate) {
				t.Fatalf("ParseExpiryDate(%q) error = %v, want ErrInvalidDate", expr, err)
			}
			return
		}
		if c.Kind != gitdate.ExpiryInstant || c.Unix > now.Unix() {
			t.Fatalf("ParseExpiryDate(%q) = %+v wrapped into future (> %d)", expr, c, now.Unix())
		}
	})
}

func TestExpiryLargeRelativeOverflowAndMonthBoundaries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-expiry-grammar",
		"REQ-config-expiry-calendar",
		"REQ-config-expiry-invalid",
		"REQ-config-termination",
	)

	now := time.Date(2024, time.January, 15, 12, 0, 0, 0, time.UTC)

	// 1. Exact O(1) month subtraction across year boundaries (including Jan -> Dec).
	for _, tc := range []struct {
		months int
		want   time.Time
	}{
		{1, time.Date(2023, time.December, 15, 12, 0, 0, 0, time.UTC)},
		{12, time.Date(2023, time.January, 15, 12, 0, 0, 0, time.UTC)},
		{13, time.Date(2022, time.December, 15, 12, 0, 0, 0, time.UTC)},
		{24, time.Date(2022, time.January, 15, 12, 0, 0, 0, time.UTC)},
		{25, time.Date(2021, time.December, 15, 12, 0, 0, 0, time.UTC)},
	} {
		expr := strconv.Itoa(tc.months) + ".months.ago"
		got, err := gitdate.ParseExpiryDate(expr, now)
		if err != nil {
			t.Fatalf("ParseExpiryDate(%q): %v", expr, err)
		}
		if got.Kind != gitdate.ExpiryInstant || got.Unix != tc.want.Unix() {
			t.Fatalf("ParseExpiryDate(%q) = %+v, want %d (%v)", expr, got, tc.want.Unix(), tc.want)
		}
	}

	// 2. Pre-1900 relative dates (where years-since-1900 < 0, including 1899 AD where years-since-1900 == -1)
	//    preserve their computed past year rather than being mistaken for unset year (-1) and
	//    reset into the current/future year.
	eval1700 := time.Unix(1700000000, 0).UTC()
	for _, tc := range []struct {
		expr string
		want int64
	}{
		{"6464.week.ago", 1700000000 - 6464*7*86400},
		{"1000006899201.second.ago", 1700000000 - 1000006899201},
	} {
		got, err := gitdate.ParseExpiryDate(tc.expr, eval1700)
		if err != nil {
			t.Fatalf("ParseExpiryDate(%q): %v", tc.expr, err)
		}
		if got.Kind != gitdate.ExpiryInstant || got.Unix != tc.want {
			t.Fatalf("ParseExpiryDate(%q) = %+v, want instant %d", tc.expr, got, tc.want)
		}
	}

	// 3. Overflowing relative counts fail closed with ErrInvalidDate in O(1) time
	//    without hanging in month normalization or wrapping into future timestamps.
	for _, bad := range []string{
		"9223372036854775807.months.ago",
		"9999999999999999999.months.ago",
		"99999999999999999999999999.months.ago",
		"30505079641898.weeks.ago",
		"20000000000000.weeks.ago",
		"9223372036854775807.days.ago",
		"20000000000000.monday.ago",
		"300000000000.years.ago",
		"224100655721.weeks.ago",
		"135539090000000000.weeks.ago",
		"99999999999999999999999999.seconds.ago",
	} {
		got, err := gitdate.ParseExpiryDate(bad, now)
		if !errors.Is(err, gitdate.ErrInvalidDate) {
			t.Fatalf("ParseExpiryDate(%q) = (%+v, %v), want ErrInvalidDate", bad, got, err)
		}
	}
	for _, expr := range []string{"2.weeks.ago", "2023-11-14T22:13:20Z", "never"} {
		if _, err := gitdate.ParseExpiryDate(expr, time.Unix(1<<60, 0).UTC()); !errors.Is(err, gitdate.ErrInvalidDate) {
			t.Fatalf("ParseExpiryDate(%q) with extreme evaluation instant = %v, want ErrInvalidDate", expr, err)
		}
	}
}
