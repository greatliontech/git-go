package loose

import "github.com/greatliontech/git-go/object"

// IsHexShardDir reports whether name is a two-character lowercase hexadecimal
// loose object directory name ("00" through "ff").
func IsHexShardDir(name string) bool {
	return len(name) == 2 && isLowerHexChar(name[0]) && isLowerHexChar(name[1])
}

// IsLooseSuffix reports whether name is a valid lowercase hexadecimal loose
// object filename suffix (38 characters for SHA-1, 62 characters for SHA-256).
func IsLooseSuffix(format object.Format, name string) bool {
	if !format.Valid() || len(name) != format.HexSize()-2 {
		return false
	}
	for i := range len(name) {
		if !isLowerHexChar(name[i]) {
			return false
		}
	}
	return true
}

func isLowerHexChar(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')
}

// RelativePath returns the slash-separated relative path `<hex[:2]>/<hex[2:]>`
// for a non-absent, non-null id.
func RelativePath(id object.ID) (string, error) {
	if !id.IsSet() || id.IsNull() {
		return "", &object.InvalidLookupArgumentError{ID: id}
	}
	hex := id.String()
	return hex[:2] + "/" + hex[2:], nil
}

// ParseObjectPath parses a shard directory ("00".."ff") and filename suffix
// into an object.ID of format, rejecting null digests and non-canonical hex.
func ParseObjectPath(format object.Format, shard, suffix string) (object.ID, bool) {
	if !IsHexShardDir(shard) || !IsLooseSuffix(format, suffix) {
		return object.ID{}, false
	}
	id, err := object.ParseID(format, shard+suffix)
	if err != nil || id.IsNull() {
		return object.ID{}, false
	}
	return id, true
}
