package notes

import (
	"bytes"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFanoutPolicyAndCeilingInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-fanout", "REQ-notes-fanout-path")

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		maxFanout := format.RawSize() - 1

		// DefaultFanoutPolicy scales by powers of 256 when no unloaded subtrees remain.
		for _, tc := range []struct {
			stats FanoutStats
			want  int
		}{
			{FanoutStats{Format: format, LoadedNotes: 0}, 0},
			{FanoutStats{Format: format, LoadedNotes: 1}, 0},
			{FanoutStats{Format: format, LoadedNotes: 255}, 0},
			{FanoutStats{Format: format, LoadedNotes: 256}, 1},
			{FanoutStats{Format: format, LoadedNotes: 300}, 1},
			{FanoutStats{Format: format, LoadedNotes: 65535}, 1},
			{FanoutStats{Format: format, LoadedNotes: 65536}, 2},
			{FanoutStats{Format: format, LoadedNotes: 16777215}, 2},
			{FanoutStats{Format: format, LoadedNotes: 16777216}, 3},
			// Untouched lazy subtrees preserve their depth once >=16 active entries/subtrees exist,
			// while tiny sparse collections (<16) collapse cleanly back to flat layout.
			{FanoutStats{Format: format, LoadedNotes: 2, UnloadedSubtrees: 100, MaxSubtreeDepth: 1}, 1},
			{FanoutStats{Format: format, LoadedNotes: 0, UnloadedSubtrees: 16, MaxSubtreeDepth: 2}, 2},
			{FanoutStats{Format: format, LoadedNotes: 2, UnloadedSubtrees: 1, MaxSubtreeDepth: 2}, 0},
			{FanoutStats{Format: format, LoadedNotes: 10, UnloadedSubtrees: 5, MaxSubtreeDepth: 1}, 0},
			// Loaded count deeper than unloaded depth advances further.
			{FanoutStats{Format: format, LoadedNotes: 65536, UnloadedSubtrees: 10, MaxSubtreeDepth: 1}, 2},
			// Depth never reaches rawSize (clamped to rawSize-1).
			{FanoutStats{Format: format, LoadedNotes: 0, UnloadedSubtrees: 16, MaxSubtreeDepth: format.RawSize() + 5}, maxFanout},
			// Unset format clamps to 0.
			{FanoutStats{Format: object.FormatUnset, LoadedNotes: 1000}, 0},
		} {
			if got := DefaultFanoutPolicy(tc.stats); got != tc.want {
				t.Fatalf("%s DefaultFanoutPolicy(%+v) = %d, want %d", format, tc.stats, got, tc.want)
			}
		}

		// Nil FanoutPolicyFunc falls back to DefaultFanoutPolicy.
		var nilPolicy FanoutPolicyFunc
		if got := nilPolicy.SelectFanout(FanoutStats{Format: format, LoadedNotes: 300}); got != 1 {
			t.Fatalf("%s nil FanoutPolicyFunc(300) = %d, want 1", format, got)
		}

		// clampFanout clamps negatives to 0 and oversized depths to rawSize-1.
		if got := clampFanout(-7, format); got != 0 {
			t.Fatalf("%s clampFanout(-7) = %d, want 0", format, got)
		}
		if got := clampFanout(format.RawSize(), format); got != maxFanout {
			t.Fatalf("%s clampFanout(rawSize) = %d, want %d", format, got, maxFanout)
		}
	}
}

func TestConstructFanoutPathAndRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-fanout-path", "REQ-notes-layout")

	sha1Hex := "0123456789abcdef0123456789abcdef01234567"
	if got := formatFanoutPath(sha1Hex, 0); got != sha1Hex {
		t.Fatalf("SHA1 fanout 0 = %q", got)
	}
	if got := formatFanoutPath(sha1Hex, 1); got != "01/23456789abcdef0123456789abcdef01234567" {
		t.Fatalf("SHA1 fanout 1 = %q", got)
	}
	if got := formatFanoutPath(sha1Hex, 2); got != "01/23/456789abcdef0123456789abcdef01234567" {
		t.Fatalf("SHA1 fanout 2 = %q", got)
	}
	if got := formatFanoutPath(sha1Hex, 19); !strings.HasSuffix(got, "/67") || strings.Count(got, "/") != 19 {
		t.Fatalf("SHA1 fanout 19 = %q", got)
	}

	sha256Hex := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if got := formatFanoutPath(sha256Hex, 1); got != "01/23456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("SHA256 fanout 1 = %q", got)
	}
	if got := formatFanoutPath(sha256Hex, 2); got != "01/23/456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("SHA256 fanout 2 = %q", got)
	}

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		id := rapidNonNullID(format).Draw(rt, "id")
		fanout := rapid.IntRange(0, format.RawSize()-1).Draw(rt, "fanout")

		hexID := id.String()
		path := formatFanoutPath(hexID, fanout)
		if strings.Count(path, "/") != fanout {
			rt.Fatalf("fanout %d produced %d slashes in %q", fanout, strings.Count(path, "/"), path)
		}
		if path != strings.ToLower(path) {
			rt.Fatalf("path %q is not lowercase", path)
		}
		parts := strings.Split(path, "/")
		if len(parts) != fanout+1 {
			rt.Fatalf("len(parts) = %d, want %d", len(parts), fanout+1)
		}
		for i := range fanout {
			if len(parts[i]) != 2 {
				rt.Fatalf("dir component %d (%q) length != 2", i, parts[i])
			}
		}
		wantLeafLen := format.HexSize() - 2*fanout
		if len(parts[fanout]) != wantLeafLen || wantLeafLen < 2 {
			rt.Fatalf("leaf %q len = %d, want %d (>=2)", parts[fanout], len(parts[fanout]), wantLeafLen)
		}
		if joined := strings.ReplaceAll(path, "/", ""); joined != hexID {
			rt.Fatalf("rejoined hex %q != id %q", joined, hexID)
		}
		if fanout > 0 {
			prefixPath := formatPrefixHexPath(hexID[:2*fanout])
			if !bytes.Equal([]byte(prefixPath), []byte(strings.Join(parts[:fanout], "/"))) {
				rt.Fatalf("formatPrefixHexPath = %q, want %q", prefixPath, strings.Join(parts[:fanout], "/"))
			}
		}
	})
}
