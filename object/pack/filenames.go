package pack

import (
	"strings"

	"github.com/greatliontech/git-go/object"
)

// ParseFilename parses a canonical "pack-<lowercase-hex>.<ext>" filename in format,
// rejecting directory separators, uppercase hexadecimal digits, and null object IDs.
func ParseFilename(format object.Format, name string) (stem string, checksum object.ID, ext string, ok bool) {
	dot := strings.IndexByte(name, '.')
	if !format.Valid() || strings.ContainsAny(name, "/\\") || !strings.HasPrefix(name, "pack-") || dot <= len("pack-") || dot+1 >= len(name) {
		return "", object.ID{}, "", false
	}
	hexPart := name[len("pack-"):dot]
	if len(hexPart) != format.HexSize() || strings.ToLower(hexPart) != hexPart {
		return "", object.ID{}, "", false
	}
	id, err := object.ParseID(format, hexPart)
	if err != nil || id.IsNull() {
		return "", object.ID{}, "", false
	}
	return name[:dot], id, name[dot:], true
}

// ParseListedIdxFilename parses a listed ".idx" filename in format, rejecting
// directory separators and names not starting with "pack-" or ending with ".idx".
// When allowNonCanonicalStem is true, any non-empty suffix after "pack-" is accepted;
// otherwise a canonical non-null "<hex>" stem is required.
func ParseListedIdxFilename(format object.Format, name string, allowNonCanonicalStem bool) (stem string, ok bool) {
	if strings.ContainsAny(name, "/\\") || !strings.HasPrefix(name, "pack-") || !strings.HasSuffix(name, ".idx") {
		return "", false
	}
	if allowNonCanonicalStem {
		stem = strings.TrimSuffix(name, ".idx")
		return stem, len(stem) > len("pack-")
	}
	stem, _, ext, ok := ParseFilename(format, name)
	if !ok || ext != ".idx" {
		return "", false
	}
	return stem, true
}

// TrimStem strips any leading directory prefix ('/' or '\') and any trailing
// ".idx" or ".pack" suffix from name.
func TrimStem(name string) string {
	if i := strings.LastIndexAny(name, "/\\"); i >= 0 {
		name = name[i+1:]
	}
	if strings.HasSuffix(name, ".idx") {
		return strings.TrimSuffix(name, ".idx")
	}
	return strings.TrimSuffix(name, ".pack")
}
