package reflog_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func mustHexID(t testing.TB, format object.Format, ch byte) object.ID {
	t.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(ch), format.HexSize()))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
}

func TestReflogCodecAndDamageDetection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-reference-files-log-line",
		"REQ-reference-files-log-order",
		"REQ-reference-files-log-empty-message",
		"REQ-reference-files-log-read-case",
		"REQ-reference-files-log-damage",
	)

	c1 := mustHexID(t, object.SHA1, '1')
	c2 := mustHexID(t, object.SHA1, '2')
	nullID := reference.NullID(object.SHA1)
	head := reference.MustNewName("HEAD")

	oldest := []reflog.Entry{
		{
			OldID: nullID,
			NewID: c1,
			Committer: object.Identity{
				Name:  "Alice Dev",
				Email: "alice@example.com",
				When:  object.RecordedTime{Seconds: 1700000001, OffsetMinutes: -300},
			},
			Message: "commit (initial): init",
		},
		{
			OldID: c1,
			NewID: c2,
			Committer: object.Identity{
				Name:  "Bob",
				Email: "bob@example.com",
				When:  object.RecordedTime{Seconds: 1700000002, OffsetMinutes: 120},
			},
			Message: "",
		},
	}

	raw, err := reflog.FormatLog(object.SHA1, head, oldest)
	if err != nil {
		t.Fatalf("FormatLog: %v", err)
	}
	// ParseLogOldestFirst preserves file insertion order; ParseLog returns newest-first.
	gotOldest, err := reflog.ParseLogOldestFirst(object.SHA1, "logs/HEAD", raw)
	if err != nil || !slices.Equal(gotOldest, oldest) {
		t.Fatalf("ParseLogOldestFirst round-trip = (%+v, %v)", gotOldest, err)
	}
	newest, err := reflog.ParseLog(object.SHA1, "logs/HEAD", raw)
	if err != nil || len(newest) != 2 || newest[0] != oldest[1] || newest[1] != oldest[0] {
		t.Fatalf("ParseLog round-trip = (%+v, %v)", newest, err)
	}
	if empty, err := reflog.ParseLogOldestFirst(object.SHA1, "logs/HEAD", nil); err != nil || empty != nil {
		t.Fatalf("ParseLogOldestFirst(nil) = (%+v, %v)", empty, err)
	}

	// Unset OldID/NewID normalize to format NullID in FormatLogEntry.
	normRaw, err := reflog.FormatLogEntry(object.SHA1, head, reflog.Entry{
		Committer: object.Identity{
			Name:  "Jane",
			Email: "j@e.co",
			When:  object.RecordedTime{Seconds: 42, OffsetMinutes: 0},
		},
		Message: "init",
	})
	if err != nil {
		t.Fatalf("FormatLogEntry unset IDs: %v", err)
	}
	normParsed, err := reflog.ParseLogLine(object.SHA1, "logs/HEAD", normRaw)
	if err != nil || normParsed.OldID != nullID || normParsed.NewID != nullID {
		t.Fatalf("ParseLogLine normalized null IDs = (%+v, %v)", normParsed, err)
	}

	// Native empty-message form without tab and uppercase hex are accepted.
	noTabLine := []byte(strings.ToUpper(c1.String()) + " " + c2.String() + " Jane <j@e.co> 42 +0000\n")
	e, err := reflog.ParseLogLine(object.SHA1, "logs/HEAD", noTabLine)
	if err != nil || e.OldID != c1 || e.Message != "" {
		t.Fatalf("ParseLogLine no-tab = (%+v, %v)", e, err)
	}

	// Missing final newline or malformed lines fail as corrupt (never silently skipped).
	if _, err := reflog.ParseLog(object.SHA1, "logs/HEAD", bytes.TrimSuffix(raw, []byte("\n"))); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("missing final LF = %v, want ErrCorrupt", err)
	}
	for _, badLine := range [][]byte{
		[]byte(c1.String() + " " + c2.String() + " Jane <j@e.co> 42 +0265\tmsg\n"),
		[]byte(c1.String() + " " + c2.String() + " Jane <j@e.co> 0 +0000\tmsg\n"),
		[]byte(c1.String() + " " + c2.String() + " Jane<j@e.co> 42 +0000\tmsg\n"),
		[]byte(c1.String() + " " + c2.String() + " Ja>ne <j@e.co> 42 +0000\tmsg\n"),
		[]byte(c1.String() + " " + c2.String() + " Jane <j<@e.co> 42 +0000\tmsg\n"),
		[]byte(c1.String() + " " + c2.String() + " Jane <j@e.co>42 +0000\tmsg\n"),
		[]byte(c1.String() + " " + c2.String() + " Jane j@e.co 42 +0000\tmsg\n"),
		[]byte(c1.String() + " " + c2.String() + " Jane <j@e.co> 42 +0000\tmsg\x00\n"),
	} {
		if _, err := reflog.ParseLogLine(object.SHA1, "logs/HEAD", badLine); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("ParseLogLine(%q) = %v, want ErrCorrupt", badLine, err)
		}
	}

	// Reflog timestamp boundary: Seconds == 1 is accepted.
	secOneLine := []byte(c1.String() + " " + c2.String() + " Jane <j@e.co> 1 +0000\tmsg\n")
	if e1, err := reflog.ParseLogLine(object.SHA1, "logs/HEAD", secOneLine); err != nil || e1.Committer.When.Seconds != 1 {
		t.Fatalf("timestamp 1 = (%+v, %v), want Seconds=1", e1, err)
	}

	// Invalid object.Format fails with ErrInvalidID.
	if _, err := reflog.FormatLog(object.Format(0), head, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("FormatLog invalid format = %v, want ErrInvalidID", err)
	}
	if _, err := reflog.ParseLogLine(object.Format(0), "logs/HEAD", secOneLine); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ParseLogLine invalid format = %v, want ErrInvalidID", err)
	}
	if _, err := reflog.ParseLogOldestFirst(object.Format(0), "logs/HEAD", secOneLine); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ParseLogOldestFirst invalid format = %v, want ErrInvalidID", err)
	}
}

func FuzzReflogCodecRoundTripAndDamage(f *testing.F) {
	f.Add([]byte("corrupt-bytes"), "hello world")
	f.Add([]byte(""), "")
	f.Add([]byte("0000000000000000000000000000000000000000 1111111111111111111111111111111111111111 Jane <j@e.co> 42 +0000\tcommit: msg\n"), "commit: msg")

	f.Fuzz(func(t *testing.T, raw []byte, msg string) {
		_, _ = reflog.ParseLog(object.SHA1, "logs/HEAD", raw)
		_, _ = reflog.ParseLogOldestFirst(object.SHA1, "logs/HEAD", raw)
		_, _ = reflog.ParseLogLine(object.SHA1, "logs/HEAD", raw)

		if !strings.ContainsAny(msg, "\x00\n\r") && len(msg) <= 1024 {
			c1 := mustHexID(t, object.SHA1, 'a')
			entry := reflog.Entry{
				OldID: reference.NullID(object.SHA1),
				NewID: c1,
				Committer: object.Identity{
					Name:  "Tester",
					Email: "t@e.co",
					When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 60},
				},
				Message: msg,
			}
			encoded, ferr := reflog.FormatLog(object.SHA1, reference.MustNewName("HEAD"), []reflog.Entry{entry})
			if ferr != nil {
				t.Fatalf("FormatLog(%q): %v", msg, ferr)
			}
			decoded, perr := reflog.ParseLog(object.SHA1, "logs/HEAD", encoded)
			if perr != nil || len(decoded) != 1 || decoded[0] != entry {
				t.Fatalf("reflog round-trip mismatch: got (%+v, %v), want %+v", decoded, perr, entry)
			}
		}
	})
}

func TestReflogCodecRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		format := object.SHA1
		if rapid.Bool().Draw(rt, "sha256") {
			format = object.SHA256
		}
		count := rapid.IntRange(0, 6).Draw(rt, "count")
		entries := make([]reflog.Entry, count)
		for i := range count {
			chOld := byte('0' + rapid.IntRange(0, 9).Draw(rt, "oldDigit"))
			chNew := byte('a' + rapid.IntRange(0, 5).Draw(rt, "newDigit"))
			oldID, err := object.ParseID(format, strings.Repeat(string(chOld), format.HexSize()))
			if err != nil {
				rt.Fatal(err)
			}
			newID, err := object.ParseID(format, strings.Repeat(string(chNew), format.HexSize()))
			if err != nil {
				rt.Fatal(err)
			}
			name := rapid.StringMatching(`[a-zA-Z0-9 ._-]{1,24}`).Draw(rt, "name")
			name = strings.TrimSpace(name)
			if name == "" {
				name = "Tester"
			}
			email := rapid.StringMatching(`[a-z0-9._-]{1,12}@[a-z0-9.-]{1,12}`).Draw(rt, "email")
			msg := rapid.StringMatching(`[a-zA-Z0-9 _.:/\t-]{0,64}`).Draw(rt, "msg")
			sec := rapid.Int64Range(1, 2_000_000_000).Draw(rt, "sec")
			tzMin := int16(rapid.IntRange(-720, 840).Draw(rt, "tzMin"))
			entries[i] = reflog.Entry{
				OldID: oldID,
				NewID: newID,
				Committer: object.Identity{
					Name:  name,
					Email: email,
					When:  object.RecordedTime{Seconds: sec, OffsetMinutes: tzMin},
				},
				Message: msg,
			}
		}

		refName := reference.MustNewName("refs/heads/main")
		encoded, err := reflog.FormatLog(format, refName, entries)
		if err != nil {
			rt.Fatalf("FormatLog: %v", err)
		}
		gotOldest, err := reflog.ParseLogOldestFirst(format, "logs/refs/heads/main", encoded)
		if err != nil {
			rt.Fatalf("ParseLogOldestFirst: %v", err)
		}
		if !slices.Equal(gotOldest, entries) {
			rt.Fatalf("oldest-first mismatch: got %+v, want %+v", gotOldest, entries)
		}

		gotNewest, err := reflog.ParseLog(format, "logs/refs/heads/main", encoded)
		if err != nil {
			rt.Fatalf("ParseLog: %v", err)
		}
		wantNewest := slices.Clone(entries)
		slices.Reverse(wantNewest)
		if !slices.Equal(gotNewest, wantNewest) {
			rt.Fatalf("newest-first mismatch: got %+v, want %+v", gotNewest, wantNewest)
		}
	})
}
