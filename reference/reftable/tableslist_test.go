package reftable

import (
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTablesListAndTableNameCodecs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-reftable-list-format",
		"REQ-reftable-list-read-lines",
		"REQ-reftable-list-empty",
		"REQ-reftable-list-names",
		"REQ-reftable-verify",
	)

	// FormatTableName canonical format (REQ-reftable-list-names).
	gotName := FormatTableName(1, 0x123456789abc, 0xdeadbeef)
	if gotName != "0x000000000001-0x123456789abc-deadbeef.ref" {
		t.Fatalf("FormatTableName = %q", gotName)
	}
	wideName := FormatTableName(math.MaxUint64, math.MaxUint64, 1)
	if wideName != "0xffffffffffffffff-0xffffffffffffffff-00000001.ref" {
		t.Fatalf("FormatTableName(MaxUint64) = %q", wideName)
	}

	// FormatTablesList & ParseTablesList (REQ-reftable-list-format, REQ-reftable-list-read-lines, REQ-reftable-list-empty).
	emptyList, err := ParseTablesList(nil)
	if err != nil || len(emptyList) != 0 {
		t.Fatalf("ParseTablesList(nil) = (%v, %v)", emptyList, err)
	}
	encodedList, err := FormatTablesList([]string{"a.ref", "b.ref"})
	if err != nil || string(encodedList) != "a.ref\nb.ref\n" {
		t.Fatalf("FormatTablesList = (%q, %v)", encodedList, err)
	}
	parsedList, err := ParseTablesList([]byte("\n\na.ref\n\nb.ref\n\n"))
	if err != nil || len(parsedList) != 2 || parsedList[0] != "a.ref" || parsedList[1] != "b.ref" {
		t.Fatalf("ParseTablesList with empty lines = (%v, %v)", parsedList, err)
	}
	for _, bad := range []string{"", "sub/a.ref", "a\rb.ref", "a\nb.ref", "a\x00b.ref"} {
		if _, err := FormatTablesList([]string{bad}); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("FormatTablesList(%q) err = %v, want ErrCorrupt", bad, err)
		}
	}
	for _, badRaw := range [][]byte{
		[]byte("unterminated.ref"),
		[]byte("sub/a.ref\n"),
		[]byte("a.ref\r\n"),
		[]byte("a\x00.ref\n"),
	} {
		if _, err := ParseTablesList(badRaw); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("ParseTablesList(%q) err = %v, want ErrCorrupt", badRaw, err)
		}
	}

	// Strict unsigned 64-bit hexadecimal table-name recognition rule (REQ-reftable-verify).
	validTableNames := []string{
		"0x000000000001-0x000000000003-866552d6.ref",
		"1-2-3.log",
		"0X1a-0x2B-00ff.ref",
		"ffffffffffffffff-ffffffffffffffff-ffffffffffffffff.ref",
	}
	for _, n := range validTableNames {
		if !IsValidTableName(n) {
			t.Errorf("IsValidTableName(%q) = false, want true", n)
		}
	}
	invalidTableNames := []string{
		"",
		"odd.ref",
		"1-2.ref",
		"1-2-3.txt",
		"1-2-3.ref.lock",
		"--.ref",
		"--.log",
		"0x-1-2.ref",
		" 1-2-3.ref",
		"\t+1-2-3.ref",
		"-1-2-3.ref",
		"1--2-3.ref",
		"1-2-3-4.ref",
		"10000000000000000-1-1.ref",
		"1-10000000000000000-1.ref",
		"1-1-10000000000000000.ref",
		"1-2-3g.ref",
	}
	for _, n := range invalidTableNames {
		if IsValidTableName(n) {
			t.Errorf("IsValidTableName(%q) = true, want false", n)
		}
	}
}

func TestTablesListRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(0, 8).Draw(rt, "count")
		names := make([]string, count)
		for i := range count {
			minIdx := rapid.Uint64().Draw(rt, "minIdx")
			maxIdx := rapid.Uint64().Draw(rt, "maxIdx")
			rnd := rapid.Uint32().Draw(rt, "rnd")
			name := FormatTableName(minIdx, maxIdx, rnd)
			if !IsValidTableName(name) {
				rt.Fatalf("FormatTableName(%d, %d, %d) = %q failed IsValidTableName", minIdx, maxIdx, rnd, name)
			}
			names[i] = name
		}

		encoded, err := FormatTablesList(names)
		if err != nil {
			rt.Fatalf("FormatTablesList: %v", err)
		}
		decoded, err := ParseTablesList(encoded)
		if err != nil {
			rt.Fatalf("ParseTablesList: %v", err)
		}
		if !slices.Equal(decoded, names) {
			rt.Fatalf("round-trip mismatch: got %v, want %v", decoded, names)
		}
	})
}
