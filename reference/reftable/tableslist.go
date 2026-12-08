package reftable

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/reference"
)

// FormatTableName formats a canonical reftable filename ("0x%012x-0x%012x-%08x.ref").
func FormatTableName(minUpdateIndex, maxUpdateIndex uint64, rand32 uint32) string {
	return fmt.Sprintf("0x%012x-0x%012x-%08x.ref", minUpdateIndex, maxUpdateIndex, rand32)
}

// FormatTablesList encodes active table basenames into tables.list wire bytes,
// one basename and LF per table in oldest-to-newest stack order.
func FormatTablesList(names []string) ([]byte, error) {
	var buf bytes.Buffer
	for _, name := range names {
		if name == "" || strings.ContainsAny(name, "/\x00\r\n") {
			return nil, &reference.CorruptError{Location: "tables.list", Detail: fmt.Sprintf("invalid table basename %q", name)}
		}
		buf.WriteString(name)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// ParseTablesList decodes tables.list wire bytes in oldest-to-newest stack order,
// ignoring empty lines between newline-terminated basenames and rejecting unterminated
// lines or path-separating names as *reference.CorruptError.
func ParseTablesList(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var names []string
	pos := 0
	for pos < len(data) {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			return nil, &reference.CorruptError{Location: "tables.list", Detail: "unterminated line in tables.list"}
		}
		line := data[pos : pos+nl]
		pos += nl + 1
		if len(line) == 0 {
			continue
		}
		if bytes.IndexByte(line, 0) >= 0 || bytes.IndexByte(line, '/') >= 0 || bytes.IndexByte(line, '\r') >= 0 {
			return nil, &reference.CorruptError{Location: "tables.list", Detail: "invalid basename bytes in tables.list"}
		}
		names = append(names, string(line))
	}
	return names, nil
}

// IsValidTableName reports whether basename has the form
// "<min>-<max>-<suffix>.ref" or "<min>-<max>-<suffix>.log", where each field
// is a non-empty unsigned 64-bit hexadecimal integer (accepting an optional
// "0x" or "0X" prefix) with no whitespace or sign characters.
func IsValidTableName(basename string) bool {
	stem, ok := strings.CutSuffix(basename, ".ref")
	if !ok {
		stem, ok = strings.CutSuffix(basename, ".log")
		if !ok {
			return false
		}
	}
	minStr, rest, ok := strings.Cut(stem, "-")
	if !ok {
		return false
	}
	maxStr, randStr, ok := strings.Cut(rest, "-")
	if !ok {
		return false
	}
	return isHexUint64Field(minStr) && isHexUint64Field(maxStr) && isHexUint64Field(randStr)
}

func isHexUint64Field(s string) bool {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	_, err := strconv.ParseUint(s, 16, 64)
	return err == nil
}
