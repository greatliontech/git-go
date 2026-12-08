package mailmap

import (
	"bytes"
	"strings"
)

// Entry represents a single parsed mailmap rule together with its source
// provenance and 1-based line ordinal.
type Entry struct {
	OldEmail    string
	OldName     string
	HasOldName  bool
	NewName     string
	HasNewName  bool
	NewEmail    string
	HasNewEmail bool
	Origin      SourceOrigin
	Unit        int
}

// ParseBytes parses raw mailmap bytes into [Entry] values stamped with origin
// and their 1-based line ordinal.
//
// Input is split on LF without a fixed line-length chunk limit, accepting a
// final line without trailing LF. Each physical line is truncated at its first
// NUL byte while continuing at the next line, and UTF-8 BOM, quotes, and
// backslashes are retained verbatim.
func ParseBytes(data []byte, origin SourceOrigin) []Entry {
	var entries []Entry
	rest := data
	lineOrdinal := 0
	for len(rest) > 0 {
		lineOrdinal++
		var rawLine []byte
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			rawLine = rest[:nl]
			rest = rest[nl+1:]
		} else {
			rawLine = rest
			rest = nil
		}
		if nul := bytes.IndexByte(rawLine, 0); nul >= 0 {
			rawLine = rawLine[:nul]
		}
		if entry, ok := parseUnit(string(rawLine), origin, lineOrdinal); ok {
			entries = append(entries, entry)
		}
	}
	return entries
}

func parseUnit(unit string, origin SourceOrigin, unitOrdinal int) (Entry, bool) {
	if len(unit) == 0 || unit[0] == '#' {
		return Entry{}, false
	}
	name1, hasName1, email1, rest1, ok1 := parsePair(unit, false)
	if !ok1 {
		return Entry{}, false
	}
	if rest1 != "" {
		if name2, hasName2, email2, _, ok2 := parsePair(rest1, true); ok2 {
			return Entry{
				OldEmail:    email2,
				OldName:     name2,
				HasOldName:  hasName2,
				NewName:     name1,
				HasNewName:  hasName1,
				NewEmail:    email1,
				HasNewEmail: true,
				Origin:      origin,
				Unit:        unitOrdinal,
			}, true
		}
	}
	return Entry{
		OldEmail:   email1,
		NewName:    name1,
		HasNewName: hasName1,
		Origin:     origin,
		Unit:       unitOrdinal,
	}, true
}

func parsePair(buf string, allowEmptyEmail bool) (name string, hasName bool, email string, rest string, ok bool) {
	left := strings.IndexByte(buf, '<')
	if left < 0 {
		return "", false, "", "", false
	}
	relRight := strings.IndexByte(buf[left+1:], '>')
	if relRight < 0 {
		return "", false, "", "", false
	}
	right := left + 1 + relRight
	email = buf[left+1 : right]
	if !allowEmptyEmail && email == "" {
		return "", false, "", "", false
	}
	name = trimMailmapSpace(buf[:left])
	hasName = name != ""
	rest = buf[right+1:]
	return name, hasName, email, rest, true
}

func trimMailmapSpace(s string) string {
	start := 0
	for start < len(s) && isMailmapSpace(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isMailmapSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isMailmapSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}
