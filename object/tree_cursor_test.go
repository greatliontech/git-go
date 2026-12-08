package object

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"pgregory.net/rapid"
)

func appendRawTreeRecord(dst []byte, modeText, name string, id ID) []byte {
	dst = append(dst, modeText...)
	dst = append(dst, ' ')
	dst = append(dst, name...)
	dst = append(dst, 0)
	dst = append(dst, id.RawBytes()...)
	return dst
}

func TestTreeCursorZeroAllocAndModes(t *testing.T) {
	ctx := context.Background()
	id1 := mustParseTestID(t, SHA1, "1111111111111111111111111111111111111111")
	id2 := mustParseTestID(t, SHA1, "2222222222222222222222222222222222222222")
	id256 := mustParseTestID(t, SHA256, "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813")

	// Invalid format fails immediately with *InvalidIDError.
	for _, badFmt := range []Format{FormatUnset, Format(99)} {
		cur := NewTreeCursor(badFmt, nil)
		if cur.Next() {
			t.Fatalf("NewTreeCursor(%v).Next() = true, want false", badFmt)
		}
		var idErr *InvalidIDError
		if !errors.Is(cur.Err(), ErrInvalidID) || !errors.As(cur.Err(), &idErr) || idErr.Format != badFmt {
			t.Fatalf("NewTreeCursor(%v).Err() = %v, want *InvalidIDError{%v}", badFmt, cur.Err(), badFmt)
		}
	}

	// Empty payload finishes cleanly with nil error.
	for _, empty := range [][]byte{nil, {}} {
		cur := NewTreeCursor(SHA1, empty)
		if cur.Next() || cur.Err() != nil {
			t.Fatalf("empty cursor Next=%v Err=%v, want (false, nil)", cur.Next(), cur.Err())
		}
	}

	var sha1Wire []byte
	sha1Wire = appendRawTreeRecord(sha1Wire, "100644", "readme.md", id1)
	sha1Wire = appendRawTreeRecord(sha1Wire, "100755", "run.sh", id2)
	sha1Wire = appendRawTreeRecord(sha1Wire, "40000", "sub", id1)
	sha1Wire = appendRawTreeRecord(sha1Wire, "120000", "link", id2)
	sha1Wire = appendRawTreeRecord(sha1Wire, "160000", "mod", id1)

	var sha256Wire []byte
	sha256Wire = appendRawTreeRecord(sha256Wire, "100644", "file.txt", id256)
	sha256Wire = appendRawTreeRecord(sha256Wire, "040000", "dir", id256)

	for _, tc := range []struct {
		name   string
		format Format
		wire   []byte
		wantN  int
	}{
		{"sha1", SHA1, sha1Wire, 5},
		{"sha256", SHA256, sha256Wire, 2},
	} {
		var sinkOffset uint64
		var sinkMode16 uint16
		var sinkClass, sinkStrict Mode
		var sinkNonCanon bool
		var sinkModeLen, sinkNameLen int
		var sinkID ID

		allocs := testing.AllocsPerRun(100, func() {
			cur := NewTreeCursor(tc.format, tc.wire)
			count := 0
			for cur.Next() {
				count++
				sinkOffset = cur.Offset()
				sinkModeLen = len(cur.RawMode())
				sinkMode16 = cur.Mode16()
				sinkClass = cur.ClassifiedMode()
				var err error
				sinkStrict, sinkNonCanon, err = cur.Mode()
				if err != nil {
					t.Fatalf("unexpected Mode() error: %v", err)
				}
				sinkNameLen = len(cur.NameBytes())
				sinkID = cur.ID()
			}
			if cur.Err() != nil || count != tc.wantN {
				t.Fatalf("%s: count=%d err=%v, want count=%d nil", tc.name, count, cur.Err(), tc.wantN)
			}
		})
		if allocs != 0 {
			t.Fatalf("%s TreeCursor allocated %.2f objects/run, want 0 (sink=%d/%d/%v/%v/%v/%d/%d/%v)",
				tc.name, allocs, sinkOffset, sinkMode16, sinkClass, sinkStrict, sinkNonCanon, sinkModeLen, sinkNameLen, sinkID.IsSet())
		}
	}

	// Verify 16-bit classification vs strict 5-mode admission and record offsets.
	type modeSpec struct {
		octal        string
		name         string
		wantMode16   uint16
		wantClass    Mode
		wantStrict   Mode
		wantNonCanon bool
		wantModeErr  bool
	}
	specs := []modeSpec{
		{"40000", "d1", 0o040000, ModeDir, ModeDir, false, false},
		{"040000", "d2", 0o040000, ModeDir, ModeDir, true, false},
		{"100644", "f1", 0o100644, ModeRegular, ModeRegular, false, false},
		{"0100644", "f2", 0o100644, ModeRegular, ModeRegular, true, false},
		{"100664", "f3", 0o100664, ModeRegular, ModeRegular, true, false},
		{"100755", "x1", 0o100755, ModeExecutable, ModeExecutable, false, false},
		{"120000", "s1", 0o120000, ModeSymlink, ModeSymlink, false, false},
		{"160000", "g1", 0o160000, ModeGitlink, ModeGitlink, false, false},
		{"100600", "bad_reg", 0o100600, ModeRegular, 0, false, true},
		{"100744", "bad_exec", 0o100744, ModeExecutable, 0, false, true},
		{"140000", "sock", 0o140000, ModeGitlink, 0, false, true},
	}

	var mixed []byte
	wantOffsets := make([]uint64, len(specs))
	for i, sp := range specs {
		wantOffsets[i] = uint64(len(mixed))
		mixed = appendRawTreeRecord(mixed, sp.octal, sp.name, id1)
	}

	cur := NewTreeCursor(SHA1, mixed)
	for i, sp := range specs {
		if !cur.Next() {
			t.Fatalf("record %d (%s): Next() = false, err = %v", i, sp.name, cur.Err())
		}
		if cur.Offset() != wantOffsets[i] {
			t.Fatalf("record %d: Offset() = %d, want %d", i, cur.Offset(), wantOffsets[i])
		}
		if string(cur.RawMode()) != sp.octal {
			t.Fatalf("record %d: RawMode() = %q, want %q", i, cur.RawMode(), sp.octal)
		}
		if cur.Mode16() != sp.wantMode16 {
			t.Fatalf("record %d: Mode16() = %#o, want %#o", i, cur.Mode16(), sp.wantMode16)
		}
		if cur.ClassifiedMode() != sp.wantClass {
			t.Fatalf("record %d: ClassifiedMode() = %v, want %v", i, cur.ClassifiedMode(), sp.wantClass)
		}
		if cur.Name() != sp.name || !bytes.Equal(cur.NameBytes(), []byte(sp.name)) {
			t.Fatalf("record %d: Name() = %q, want %q", i, cur.Name(), sp.name)
		}
		if cur.ID() != id1 {
			t.Fatalf("record %d: ID() = %s, want %s", i, cur.ID(), id1)
		}
		strict, nonCanon, err := cur.Mode()
		if sp.wantModeErr {
			assertMalformedObject(t, err, "mode", wantOffsets[i])
		} else if err != nil || strict != sp.wantStrict || nonCanon != sp.wantNonCanon {
			t.Fatalf("record %d (%s): Mode() = (%v, %v, %v), want (%v, %v, nil)",
				i, sp.octal, strict, nonCanon, err, sp.wantStrict, sp.wantNonCanon)
		}
	}
	if cur.Next() || cur.Err() != nil {
		t.Fatalf("after final record: Next()=%v Err()=%v", cur.Next(), cur.Err())
	}
	_ = ctx
}

func TestTreeCursorFramingErrorsAndOffsets(t *testing.T) {
	id1 := mustParseTestID(t, SHA1, "1111111111111111111111111111111111111111")
	raw1 := id1.RawBytes()
	validPrefix := appendRawTreeRecord(nil, "100644", "first", id1)

	cases := []struct {
		name      string
		tail      []byte
		wantField string
	}{
		{"missing_space", []byte("100644"), "mode"},
		{"nul_before_space", append([]byte("100\x00644 name"), raw1...), "mode"},
		{"empty_mode", append([]byte(" name\x00"), raw1...), "mode"},
		{"octal_digit_8", append([]byte("100648 name\x00"), raw1...), "mode"},
		{"octal_below_0", append([]byte("10064/ name\x00"), raw1...), "mode"},
		{"missing_nul_after_space", []byte("100644 name-without-nul"), "name"},
		{"trailing_space_only", []byte("100644 "), "name"},
		{"empty_name", append([]byte("100644 \x00"), raw1...), "name"},
		{"short_digest", []byte("100644 short\x001234"), "id"},
	}

	for _, tc := range cases {
		// At offset 0.
		cur0 := NewTreeCursor(SHA1, tc.tail)
		if cur0.Next() {
			t.Fatalf("%s (offset 0): Next() = true, want false", tc.name)
		}
		assertMalformedObject(t, cur0.Err(), tc.wantField, 0)
		if cur0.Next() {
			t.Fatalf("%s (offset 0, repeat): Next() = true after error", tc.name)
		}
		assertMalformedObject(t, cur0.Err(), tc.wantField, 0)

		// At second record after valid first record.
		combined := append(bytes.Clone(validPrefix), tc.tail...)
		cur1 := NewTreeCursor(SHA1, combined)
		if !cur1.Next() {
			t.Fatalf("%s (offset %d): first Next() failed: %v", tc.name, len(validPrefix), cur1.Err())
		}
		if cur1.Next() {
			t.Fatalf("%s (offset %d): second Next() = true, want false", tc.name, len(validPrefix))
		}
		assertMalformedObject(t, cur1.Err(), tc.wantField, uint64(len(validPrefix)))
	}
}

func TestTreeCursorRoundTripRapid(t *testing.T) {
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]Format{SHA1, SHA256}).Draw(rt, "format")
		n := rapid.IntRange(0, 12).Draw(rt, "entryCount")
		entries := make([]Entry, 0, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("entry_%02d_%s", i, rapid.StringMatching(`[a-zA-Z0-9._-]{1,12}`).Draw(rt, "name"))
			mode := rapid.SampledFrom([]Mode{
				ModeRegular, ModeExecutable, ModeSymlink, ModeDir, ModeGitlink,
			}).Draw(rt, "mode")
			if mode == ModeGitlink {
				raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "gitlinkID")
				raw[0] |= 1
				gid, err := IDFromRawBytes(format, raw)
				if err != nil {
					rt.Fatal(err)
				}
				ge, err := NewGitlink(format, name, gid)
				if err != nil {
					rt.Fatal(err)
				}
				entries = append(entries, ge)
				continue
			}
			var target Object
			var err error
			if mode == ModeDir {
				leaf, bErr := NewBlob(ctx, format, NewStringContent(name))
				if bErr != nil {
					rt.Fatal(bErr)
				}
				le, eErr := NewEntry("leaf", ModeRegular, leaf)
				if eErr != nil {
					rt.Fatal(eErr)
				}
				target, err = NewTree(ctx, format, []Entry{le})
			} else {
				target, err = NewBlob(ctx, format, NewStringContent(name))
			}
			if err != nil {
				rt.Fatal(err)
			}
			e, err := NewEntry(name, mode, target)
			if err != nil {
				rt.Fatal(err)
			}
			entries = append(entries, e)
		}

		tree, err := NewTree(ctx, format, entries)
		if err != nil {
			rt.Fatal(err)
		}
		wantEntries, err := tree.Entries(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		wire, err := ReadAll(ctx, tree)
		if err != nil {
			rt.Fatal(err)
		}

		cur := NewTreeCursor(format, wire)
		var idx int
		for cur.Next() {
			if idx >= len(wantEntries) {
				rt.Fatalf("cursor yielded extra entry %q", cur.Name())
			}
			want := wantEntries[idx]
			gotMode, nonCanon, err := cur.Mode()
			if err != nil || nonCanon {
				rt.Fatalf("entry %d Mode() = (%v, %v, %v)", idx, gotMode, nonCanon, err)
			}
			if gotMode != want.Mode() || cur.ClassifiedMode() != want.Mode() {
				rt.Fatalf("entry %d mode = (%v, %v), want %v", idx, gotMode, cur.ClassifiedMode(), want.Mode())
			}
			if cur.Name() != want.Name() {
				rt.Fatalf("entry %d Name() = %q, want %q", idx, cur.Name(), want.Name())
			}
			if cur.ID() != want.TargetID() {
				rt.Fatalf("entry %d ID() = %s, want %s", idx, cur.ID(), want.TargetID())
			}
			idx++
		}
		if err := cur.Err(); err != nil {
			rt.Fatalf("cursor Err() = %v", err)
		}
		if idx != len(wantEntries) {
			rt.Fatalf("cursor count = %d, want %d", idx, len(wantEntries))
		}
	})
}
