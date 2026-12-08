package multi

import (
	"bytes"
	"strings"

	"github.com/greatliontech/git-go/lib/quote"
)

// ParseAlternates parses the contents of an objects/info/alternates file into
// ordered alternate directory entries, skipping empty lines and '#'-prefixed
// comment lines and unquoting valid C-style quoted entries.
func ParseAlternates(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	var entries []string
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "\"") {
			line = UnquoteAlternatePath(line)
		}
		if line != "" {
			entries = append(entries, line)
		}
	}
	return entries
}

// FormatAlternates encodes each non-empty alternate directory entry as one
// newline-terminated line, applying C-style quoting when required.
func FormatAlternates(entries []string) []byte {
	if len(entries) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, entry := range entries {
		if entry == "" {
			continue
		}
		buf.WriteString(QuoteAlternatePath(entry))
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// QuoteAlternatePath returns entry enclosed in Git C-style double quotes when
// it starts with '#' or contains bytes requiring C-style escaping, and returns
// entry unchanged otherwise.
func QuoteAlternatePath(entry string) string {
	if strings.HasPrefix(entry, "#") || quote.NeedsCStyle(entry, false) {
		return quote.CStyleAlways(entry, false)
	}
	return entry
}

// UnquoteAlternatePath unquotes a double-quoted C-style alternate line,
// allowing optional trailing horizontal whitespace and a '#'-prefixed comment.
// Malformed quoting or non-comment trailing bytes fall back to literal raw.
func UnquoteAlternatePath(raw string) string {
	if !strings.HasPrefix(raw, "\"") {
		return raw
	}
	unquoted, rest, err := quote.UnquoteCStyle(raw)
	if err != nil {
		return raw
	}
	trimmed := strings.TrimLeft(rest, " \t")
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return unquoted
	}
	return raw
}
