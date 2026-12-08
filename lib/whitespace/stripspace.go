package whitespace

import "bytes"

func isStripspaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// Stripspace normalizes message bytes using Git's ASCII stripspace rules:
// trailing ' ', '\t', '\r', and '\n' bytes are stripped from each line, leading
// and trailing blank lines are removed, consecutive interior blank lines
// collapse to a single blank line, and non-empty output ends with '\n'.
func Stripspace(data []byte) []byte {
	return StripspaceComments(data, "")
}

// StripspaceComments normalizes message bytes using [Stripspace] rules while
// dropping any line beginning with commentPrefix when commentPrefix is
// non-empty.
func StripspaceComments(data []byte, commentPrefix string) []byte {
	dropComments := commentPrefix != ""
	prefixBytes := []byte(commentPrefix)
	var out []byte
	empties := 0
	for i := 0; i < len(data); {
		var line []byte
		if nl := bytes.IndexByte(data[i:], '\n'); nl >= 0 {
			line = data[i : i+nl+1]
			i += nl + 1
		} else {
			line = data[i:]
			i = len(data)
		}
		if dropComments && len(line) > 0 && bytes.HasPrefix(line, prefixBytes) {
			continue
		}
		end := len(line)
		for end > 0 && isStripspaceByte(line[end-1]) {
			end--
		}
		if end > 0 {
			if empties > 0 && len(out) > 0 {
				out = append(out, '\n')
			}
			empties = 0
			out = append(out, line[:end]...)
			out = append(out, '\n')
		} else {
			empties++
		}
	}
	return out
}
