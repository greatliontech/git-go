package object

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"testing"
)

func TestIdentityAndRecordedTimeBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	emptyTree, err := NewTree(ctx, SHA1, nil)
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}

	// Valid boundary offsets [-5999, +5999] andSeconds >= 0 succeed; outside fails.
	for _, off := range []int16{-MaxOffsetMinutes, 0, MaxOffsetMinutes} {
		rt := RecordedTime{Seconds: 0, OffsetMinutes: off}
		if !rt.ValidZone() {
			t.Fatalf("RecordedTime(%d).ValidZone() = false, want true", off)
		}
		if _, err := rt.CheckedTime(); err != nil {
			t.Fatalf("RecordedTime(%d).CheckedTime() = %v, want nil", off, err)
		}
		ident := Identity{Name: "Alice", Email: "a@b.c", When: rt}
		if _, err := NewCommit(ctx, SHA1, CommitSpec{
			Tree:      emptyTree,
			Author:    ident,
			Committer: ident,
			Message:   NewStringContent("ok\n"),
		}); err != nil {
			t.Fatalf("NewCommit offset %d = %v, want nil", off, err)
		}
	}

	for _, off := range []int16{-MaxOffsetMinutes - 1, MaxOffsetMinutes + 1} {
		rt := RecordedTime{Seconds: 0, OffsetMinutes: off}
		if rt.ValidZone() {
			t.Fatalf("RecordedTime(%d).ValidZone() = true, want false", off)
		}
		if _, err := rt.CheckedTime(); !errors.Is(err, ErrTimeOutOfRange) {
			t.Fatalf("RecordedTime(%d).CheckedTime() = %v, want ErrTimeOutOfRange", off, err)
		}
		ident := Identity{Name: "Alice", Email: "a@b.c", When: rt}
		var invObj *InvalidObjectError
		if _, err := NewCommit(ctx, SHA1, CommitSpec{
			Tree:      emptyTree,
			Author:    ident,
			Committer: ident,
			Message:   NewStringContent("bad offset\n"),
		}); !errors.Is(err, ErrInvalidObject) || !errors.As(err, &invObj) || invObj.Check != "badTimezone" {
			t.Fatalf("NewCommit offset %d = %v, want badTimezone InvalidObjectError", off, err)
		}
	}

	// Reserved structural headers remain rejected while gpgsig* is admitted.
	validIdent := Identity{Name: "Alice", Email: "a@b.c", When: RecordedTime{Seconds: 1, OffsetMinutes: 0}}
	for _, reserved := range []string{"tree", "parent", "author", "committer", "encoding"} {
		_, err := NewCommit(ctx, SHA1, CommitSpec{
			Tree:         emptyTree,
			Author:       validIdent,
			Committer:    validIdent,
			ExtraHeaders: []Header{{Name: reserved, Value: "val"}},
			Message:      NewStringContent("msg\n"),
		})
		if !errors.Is(err, ErrInvalidObject) {
			t.Fatalf("NewCommit reserved header %q = %v, want ErrInvalidObject", reserved, err)
		}
	}
	for _, reserved := range []string{"object", "type", "tag", "tagger"} {
		_, err := NewTag(ctx, SHA1, TagSpec{
			Target:       emptyTree,
			Name:         "v1",
			Tagger:       opt.Of(validIdent),
			ExtraHeaders: []Header{{Name: reserved, Value: "val"}},
			Message:      NewStringContent("msg\n"),
		})
		if !errors.Is(err, ErrInvalidObject) {
			t.Fatalf("NewTag reserved header %q = %v, want ErrInvalidObject", reserved, err)
		}
	}
}

func TestRecordedTimeZonesAndCheckedTime(t *testing.T) {
	rt := RecordedTime{Seconds: 1700000000, OffsetMinutes: 120}
	if !rt.ValidZone() {
		t.Fatal("offset 120 should be valid")
	}
	tm, err := rt.CheckedTime()
	if err != nil {
		t.Fatalf("CheckedTime() error: %v", err)
	}
	if tm.Unix() != 1700000000 || tm.Nanosecond() != 0 {
		t.Fatalf("tm.Unix() = %d, nsec = %d", tm.Unix(), tm.Nanosecond())
	}
	zName, zoneSec := tm.Zone()
	if zName != "" || zoneSec != 120*60 {
		t.Fatalf("Zone() = (%q, %d), want (\"\", %d)", zName, zoneSec, 120*60)
	}
	tDirect := rt.Time()
	zName2, zoneSec2 := tDirect.Zone()
	if !tDirect.Equal(tm) || zName2 != "" || zoneSec2 != 120*60 {
		t.Fatalf("Time() = %v (%q, %d), CheckedTime() = %v", tDirect, zName2, zoneSec2, tm)
	}

	maxPos := RecordedTime{Seconds: 0, OffsetMinutes: MaxOffsetMinutes}
	maxNeg := RecordedTime{Seconds: 0, OffsetMinutes: -MaxOffsetMinutes}
	if !maxPos.ValidZone() || !maxNeg.ValidZone() {
		t.Fatal("boundary +-5999 minutes should be valid")
	}
	if _, err := maxPos.CheckedTime(); err != nil {
		t.Fatalf("maxPos.CheckedTime() = %v", err)
	}
	if _, err := maxNeg.CheckedTime(); err != nil {
		t.Fatalf("maxNeg.CheckedTime() = %v", err)
	}

	outPos := RecordedTime{Seconds: 42, OffsetMinutes: MaxOffsetMinutes + 1}
	outNeg := RecordedTime{Seconds: -42, OffsetMinutes: -MaxOffsetMinutes - 1}
	if outPos.ValidZone() || outNeg.ValidZone() {
		t.Fatal("offsets +-6000 should be invalid")
	}
	for _, bad := range []RecordedTime{outPos, outNeg} {
		_, err := bad.CheckedTime()
		if !errors.Is(err, ErrTimeOutOfRange) {
			t.Fatalf("CheckedTime(%+v) = %v, want ErrTimeOutOfRange", bad, err)
		}
		var trErr *TimeOutOfRangeError
		if !errors.As(err, &trErr) || trErr.Seconds != bad.Seconds || trErr.OffsetMinutes != int(bad.OffsetMinutes) {
			t.Fatalf("TimeOutOfRangeError = %+v, want %+v", trErr, bad)
		}
	}
}

func TestIdentityValidationFormattingAndParsing(t *testing.T) {
	valid := Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  RecordedTime{Seconds: -12345, OffsetMinutes: -330},
	}
	if err := validateIdentity(valid, "author"); err != nil {
		t.Fatalf("validateIdentity(valid) = %v", err)
	}
	wire := formatIdentity(valid)
	if wire != "Ada Lovelace <ada@example.com> -12345 -0530" {
		t.Fatalf("formatIdentity = %q", wire)
	}
	parsed, err := interpretIdentity(wire, "author")
	if err != nil {
		t.Fatalf("interpretIdentity(%q) = %v", wire, err)
	}
	if parsed != valid {
		t.Fatalf("interpretIdentity = %+v, want %+v", parsed, valid)
	}

	// Zero-value identity (" <> 0 +0000") must round-trip under REQ-object-builder-ident-empty.
	zeroIdent := Identity{}
	if err := validateIdentity(zeroIdent, "author"); err != nil {
		t.Fatalf("validateIdentity(zero) = %v", err)
	}
	zeroWire := formatIdentity(zeroIdent)
	if zeroWire != " <> 0 +0000" {
		t.Fatalf("formatIdentity(zero) = %q, want \" <> 0 +0000\"", zeroWire)
	}
	parsedZero, err := interpretIdentity(zeroWire, "author")
	if err != nil || parsedZero != zeroIdent {
		t.Fatalf("interpretIdentity(zero) = (%+v, %v), want (%+v, nil)", parsedZero, err, zeroIdent)
	}

	tz59, err := interpretIdentity("Ada <a@b> 42 +0159", "author")
	if err != nil || tz59.When.OffsetMinutes != 119 {
		t.Fatalf("interpretIdentity(+0159) = (%+v, %v), want OffsetMinutes=119", tz59, err)
	}
	tzNeg59, err := interpretIdentity("Ada <a@b> 42 -0159", "author")
	if err != nil || tzNeg59.When.OffsetMinutes != -119 {
		t.Fatalf("interpretIdentity(-0159) = (%+v, %v), want OffsetMinutes=-119", tzNeg59, err)
	}

	badIdentities := []struct {
		id        Identity
		wantCheck string
		wantSev   string
	}{
		{Identity{Name: "bad<name", Email: "a@b"}, "unencodableIdentity", "library"},
		{Identity{Name: "bad>name", Email: "a@b"}, "unencodableIdentity", "library"},
		{Identity{Name: "bad\x00name", Email: "a@b"}, "unencodableIdentity", "library"},
		{Identity{Name: "bad\nname", Email: "a@b"}, "unencodableIdentity", "library"},
		{Identity{Name: "trailing ", Email: "a@b"}, "unencodableIdentity", "library"},
		{Identity{Name: "trailing\t", Email: "a@b"}, "unencodableIdentity", "library"},
		{Identity{Name: "ok", Email: "bad<email"}, "unencodableIdentity", "library"},
		{Identity{Name: "ok", Email: "bad>email"}, "unencodableIdentity", "library"},
		{Identity{Name: "ok", Email: "bad\x00email"}, "unencodableIdentity", "library"},
		{Identity{Name: "ok", Email: "bad\nemail"}, "unencodableIdentity", "library"},
		{Identity{Name: "ok", Email: "a@b", When: RecordedTime{OffsetMinutes: 6000}}, "badTimezone", "error"},
		{Identity{Name: "ok", Email: "a@b", When: RecordedTime{OffsetMinutes: -6000}}, "badTimezone", "error"},
	}
	for _, tc := range badIdentities {
		err := validateIdentity(tc.id, "author")
		assertInvalidObject(t, err, tc.wantCheck, "author", tc.wantSev)
	}

	badLines := []string{
		"no-lt",
		"bad>name <a@b> 0 +0000",
		"unclosed <a@b 0 +0000",
		"nested <a<b@c> 0 +0000",
		"nul\x00 <a@b> 0 +0000",
		"nl\n <a@b> 0 +0000",
		"NoSpaceAfterGT <a@b>0 +0000",
		"MissingDate <a@b>   ",
		"NonDigitDate <a@b> +abc +0000",
		"TrailingJunkDate <a@b> 123abc +0000",
		"OverflowDate <a@b> 999999999999999999999999999 +0000",
		"MissingTZ <a@b> 0",
		"MissingTZ2 <a@b> 0   ",
		"BadTZSign <a@b> 0 00000",
		"BadTZLen <a@b> 0 +000",
		"BadTZDigit <a@b> 0 +00a0",
		"BadTZMin <a@b> 0 +0060",
	}
	for _, line := range badLines {
		_, err := interpretIdentity(line, "author")
		assertMalformedObject(t, err, "author", 0)
	}
}

func FuzzInterpretIdentity(f *testing.F) {
	f.Add("Ada Lovelace <ada@example.com> 1700000000 +0200")
	f.Add(" <> 0 -0000")
	f.Fuzz(func(t *testing.T, line string) {
		ident, err := interpretIdentity(line, "author")
		if err != nil {
			if !errors.Is(err, ErrMalformedObject) {
				t.Fatalf("interpretIdentity error = %v, want ErrMalformedObject", err)
			}
			return
		}
		if err := validateIdentity(ident, "author"); err != nil {
			t.Fatalf("parsed Identity %+v failed validateIdentity: %v", ident, err)
		}
		roundTrip, err := interpretIdentity(formatIdentity(ident), "author")
		if err != nil || roundTrip != ident {
			t.Fatalf("round-trip mismatch: got (%+v, %v), want %+v", roundTrip, err, ident)
		}
	})
}
