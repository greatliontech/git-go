package pack_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"pgregory.net/rapid"
)

func TestPackFilenameListedIdxAndTrimHelpers(t *testing.T) {
	t.Parallel()

	sha1ID, err := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0xab}, 20))
	if err != nil {
		t.Fatal(err)
	}
	sha256ID, err := object.IDFromRawBytes(object.SHA256, bytes.Repeat([]byte{0xcd}, 32))
	if err != nil {
		t.Fatal(err)
	}
	nullSHA1, _ := object.SHA1.NullID()

	// 1. ParsePackFilename valid cases across SHA-1 and SHA-256 and extensions.
	for _, ext := range []string{".pack", ".idx", ".rev", ".mtimes", ".keep", ".promisor", ".idx.lock"} {
		name := "pack-" + sha1ID.String() + ext
		stem, gotID, gotExt, ok := pack.ParseFilename(object.SHA1, name)
		if !ok || stem != "pack-"+sha1ID.String() || gotID != sha1ID || gotExt != ext {
			t.Fatalf("ParsePackFilename(SHA1, %q) = (%q, %s, %q, %v)", name, stem, gotID, gotExt, ok)
		}
	}
	stem256, got256, ext256, ok := pack.ParseFilename(object.SHA256, "pack-"+sha256ID.String()+".idx")
	if !ok || stem256 != "pack-"+sha256ID.String() || got256 != sha256ID || ext256 != ".idx" {
		t.Fatalf("ParsePackFilename(SHA256) = (%q, %s, %q, %v)", stem256, got256, ext256, ok)
	}

	// Reject invalid format, uppercase hex, null ID, wrong length, directory separators, missing/empty ext.
	invalidPackNames := []struct {
		format object.Format
		name   string
	}{
		{object.FormatUnset, "pack-" + sha1ID.String() + ".pack"},
		{object.SHA1, "pack-" + strings.ToUpper(sha1ID.String()) + ".pack"},
		{object.SHA1, "pack-" + nullSHA1.String() + ".pack"},
		{object.SHA1, "pack-deadbeef.pack"},
		{object.SHA1, "pack-" + sha256ID.String() + ".pack"},
		{object.SHA1, "dir/pack-" + sha1ID.String() + ".pack"},
		{object.SHA1, "dir\\pack-" + sha1ID.String() + ".pack"},
		{object.SHA1, sha1ID.String() + ".pack"},
		{object.SHA1, "pack-" + sha1ID.String()},
		{object.SHA1, "pack-" + sha1ID.String() + "."},
		{object.SHA1, "pack-.pack"},
	}
	for _, tc := range invalidPackNames {
		if s, id, e, ok := pack.ParseFilename(tc.format, tc.name); ok || s != "" || id.IsSet() || e != "" {
			t.Fatalf("ParsePackFilename(%v, %q) = (%q, %v, %q, %v), want false", tc.format, tc.name, s, id, e, ok)
		}
	}

	// 2. ParseListedIdxFilename (canonical vs allowNonCanonicalStem).
	canonIdx := "pack-" + sha1ID.String() + ".idx"
	if gotStem, ok := pack.ParseListedIdxFilename(object.SHA1, canonIdx, false); !ok || gotStem != "pack-"+sha1ID.String() {
		t.Fatalf("ParseListedIdxFilename(canonical) = (%q, %v)", gotStem, ok)
	}
	if _, ok := pack.ParseListedIdxFilename(object.SHA1, "pack-custom.idx", false); ok {
		t.Fatal("expected non-canonical stem rejected when allowNonCanonicalStem=false")
	}
	if gotStem, ok := pack.ParseListedIdxFilename(object.SHA1, "pack-custom.idx", true); !ok || gotStem != "pack-custom" {
		t.Fatalf("ParseListedIdxFilename(non-canonical allowed) = (%q, %v), want (pack-custom, true)", gotStem, ok)
	}
	for _, badIdx := range []string{
		"tmp_pack_123.idx",
		".tmp_pack.idx",
		"incoming-pack-123.idx",
		"pack-.idx",
		"other.idx",
		"pack-" + sha1ID.String() + ".pack",
		"pack-" + sha1ID.String() + ".idx.lock",
		"sub/pack-custom.idx",
		"sub\\pack-custom.idx",
	} {
		if _, ok := pack.ParseListedIdxFilename(object.SHA1, badIdx, true); ok {
			t.Fatalf("ParseListedIdxFilename(%q, true) = true, want false", badIdx)
		}
		if _, ok := pack.ParseListedIdxFilename(object.SHA1, badIdx, false); ok {
			t.Fatalf("ParseListedIdxFilename(%q, false) = true, want false", badIdx)
		}
	}

	// 3. TrimPackStem.
	trimCases := []struct {
		in, want string
	}{
		{"", ""},
		{"dir/", ""},
		{"pack-abc", "pack-abc"},
		{"pack-abc.idx", "pack-abc"},
		{"pack-abc.pack", "pack-abc"},
		{"objects/pack/pack-abc.idx", "pack-abc"},
		{"objects\\pack\\pack-abc.pack", "pack-abc"},
		{"a/b\\c/pack-abc.pack.idx", "pack-abc.pack"},
	}
	for _, tc := range trimCases {
		if got := pack.TrimStem(tc.in); got != tc.want {
			t.Fatalf("TrimPackStem(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRapidPackFilenameHelpers(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "raw")
		raw[0] |= 1
		id, err := object.IDFromRawBytes(format, raw)
		if err != nil {
			rt.Fatal(err)
		}
		ext := rapid.SampledFrom([]string{".pack", ".idx", ".rev", ".mtimes"}).Draw(rt, "ext")
		wantStem := "pack-" + id.String()
		filename := wantStem + ext

		gotStem, gotID, gotExt, ok := pack.ParseFilename(format, filename)
		if !ok || gotStem != wantStem || gotID != id || gotExt != ext {
			rt.Fatalf("ParsePackFilename(%q) = (%q, %s, %q, %v)", filename, gotStem, gotID, gotExt, ok)
		}
		listedStem, listedOK := pack.ParseListedIdxFilename(format, filename, false)
		if ext == ".idx" {
			if !listedOK || listedStem != wantStem {
				rt.Fatalf("ParseListedIdxFilename(%q) = (%q, %v), want (%q, true)", filename, listedStem, listedOK, wantStem)
			}
		} else if listedOK {
			rt.Fatalf("ParseListedIdxFilename(%q) = true for non-.idx", filename)
		}
		dirPrefix := rapid.SampledFrom([]string{"", "objects/pack/", "objects\\pack\\"}).Draw(rt, "dir")
		if ext == ".pack" || ext == ".idx" {
			if trimmed := pack.TrimStem(dirPrefix + filename); trimmed != wantStem {
				rt.Fatalf("TrimPackStem(%q) = %q, want %q", dirPrefix+filename, trimmed, wantStem)
			}
		}
	})
}
