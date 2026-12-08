package loose

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

func TestLooseShardPathHelpers(t *testing.T) {
	t.Parallel()
	id, err := object.ParseID(object.SHA1, "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	hex := id.String()
	if !IsHexShardDir(hex[:2]) || IsHexShardDir("GG") || IsHexShardDir("0") || IsHexShardDir("AA") {
		t.Fatalf("IsHexShardDir unexpected")
	}
	if !IsLooseSuffix(object.SHA1, hex[2:]) || IsLooseSuffix(object.SHA1, strings.ToUpper(hex[2:])) || IsLooseSuffix(object.FormatUnset, hex[2:]) {
		t.Fatalf("IsLooseSuffix unexpected")
	}
	if rel, err := RelativePath(id); err != nil || rel != hex[:2]+"/"+hex[2:] {
		t.Fatalf("RelativePath = (%q, %v)", rel, err)
	}
	nullID, _ := object.SHA1.NullID()
	if _, err := RelativePath(nullID); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("RelativePath(null) = %v, want ErrInvalidLookupArgument", err)
	}
	if _, err := RelativePath(object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("RelativePath(unset) = %v, want ErrInvalidLookupArgument", err)
	}
	if parsed, ok := ParseObjectPath(object.SHA1, hex[:2], hex[2:]); !ok || parsed != id {
		t.Fatalf("ParseObjectPath = (%v, %v)", parsed, ok)
	}
	if _, ok := ParseObjectPath(object.SHA1, "00", strings.Repeat("0", 38)); ok {
		t.Fatalf("ParseObjectPath accepted null ID")
	}

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		raw := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "raw")
		raw[0] |= 1
		pid, err := object.IDFromRawBytes(format, raw)
		if err != nil {
			rt.Fatal(err)
		}
		rel, err := RelativePath(pid)
		if err != nil {
			rt.Fatalf("RelativePath: %v", err)
		}
		shard, suffix, ok := strings.Cut(rel, "/")
		if !ok || !IsHexShardDir(shard) || !IsLooseSuffix(format, suffix) {
			rt.Fatalf("unexpected RelativePath %q", rel)
		}
		gotID, ok := ParseObjectPath(format, shard, suffix)
		if !ok || gotID != pid {
			rt.Fatalf("ParseObjectPath(%q, %q) = (%v, %v), want %v", shard, suffix, gotID, ok, pid)
		}
	})
}
