package reflog

import (
	"bytes"
	"slices"
	"strconv"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// MaxHistoryEntryBytes is the maximum combined byte length of committer name,
// email, and message recorded by the files reference layout.
const MaxHistoryEntryBytes = 65536

// FormatLogEntry encodes one reflog entry line in Git's files reflog wire format
// ("<old> <new> <name> <<email>> <sec> <zone>\t<msg>\n").
func FormatLogEntry(format object.Format, name reference.Name, entry Entry) ([]byte, error) {
	if err := ValidateEntry(format, name, entry, MaxHistoryEntryBytes); err != nil {
		return nil, err
	}
	oldID := entry.OldID
	if !oldID.IsSet() {
		oldID = reference.NullID(format)
	}
	newID := entry.NewID
	if !newID.IsSet() {
		newID = reference.NullID(format)
	}

	var buf bytes.Buffer
	buf.Grow(2*format.HexSize() + len(entry.Committer.Name) + len(entry.Committer.Email) + len(entry.Message) + 32)
	buf.WriteString(oldID.String())
	buf.WriteByte(' ')
	buf.WriteString(newID.String())
	buf.WriteByte(' ')
	buf.WriteString(entry.Committer.Name)
	buf.WriteString(" <")
	buf.WriteString(entry.Committer.Email)
	buf.WriteString("> ")
	buf.WriteString(entry.Committer.When.FormatGit())
	buf.WriteByte('\t')
	buf.WriteString(entry.Message)
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// FormatLog encodes oldestFirst entries in file insertion order.
func FormatLog(format object.Format, name reference.Name, oldestFirst []Entry) ([]byte, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	var buf bytes.Buffer
	for _, e := range oldestFirst {
		line, err := FormatLogEntry(format, name, e)
		if err != nil {
			return nil, err
		}
		buf.Write(line)
	}
	return buf.Bytes(), nil
}

// ParseLogLine decodes a single LF-terminated reflog line, accepting either hex
// case and empty messages without a tab.
func ParseLogLine(format object.Format, location string, line []byte) (Entry, error) {
	if !format.Valid() {
		return Entry{}, &object.InvalidIDError{Format: format}
	}
	if len(line) == 0 || line[len(line)-1] != '\n' {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog line lacks final LF"}
	}
	body := line[:len(line)-1]
	if bytes.IndexByte(body, 0) >= 0 || bytes.IndexByte(body, '\n') >= 0 {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog line contains NUL or embedded LF"}
	}

	hexLen := format.HexSize()
	if len(body) < 2*hexLen+6 || body[hexLen] != ' ' || body[2*hexLen+1] != ' ' {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog line missing old/new object IDs"}
	}
	oldID, err := object.ParseIDBytes(format, body[:hexLen])
	if err != nil {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "invalid old object ID in reflog"}
	}
	newID, err := object.ParseIDBytes(format, body[hexLen+1:2*hexLen+1])
	if err != nil {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "invalid new object ID in reflog"}
	}

	rest := body[2*hexLen+2:]
	lt := bytes.IndexByte(rest, '<')
	if lt < 0 {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog line missing '<'"}
	}
	var cName string
	if lt > 0 {
		if rest[lt-1] != ' ' {
			return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog line missing space before '<'"}
		}
		nameBytes := rest[:lt-1]
		if bytes.IndexByte(nameBytes, '>') >= 0 {
			return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog name contains '>'"}
		}
		cName = string(nameBytes)
	}

	afterLT := rest[lt+1:]
	gt := bytes.IndexByte(afterLT, '>')
	if gt < 0 {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog line missing '>'"}
	}
	emailBytes := afterLT[:gt]
	if bytes.IndexByte(emailBytes, '<') >= 0 {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog email contains '<'"}
	}
	cEmail := string(emailBytes)

	afterGT := afterLT[gt+1:]
	if len(afterGT) == 0 || afterGT[0] != ' ' {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "reflog line missing space after '>'"}
	}
	afterIdent := afterGT[1:]

	var tzPart []byte
	var message string
	if tab := bytes.IndexByte(afterIdent, '\t'); tab >= 0 {
		tzPart = afterIdent[:tab]
		message = string(afterIdent[tab+1:])
	} else {
		tzPart = afterIdent
	}

	when, ok := parseReflogWhen(tzPart)
	if !ok {
		return Entry{}, &reference.CorruptError{Location: location, Detail: "invalid reflog timestamp or timezone"}
	}

	return Entry{
		OldID: oldID,
		NewID: newID,
		Committer: object.Identity{
			Name:  cName,
			Email: cEmail,
			When:  when,
		},
		Message: message,
	}, nil
}

func parseReflogWhen(raw []byte) (object.RecordedTime, bool) {
	sp := bytes.IndexByte(raw, ' ')
	if sp <= 0 {
		return object.RecordedTime{}, false
	}
	secBytes := raw[:sp]
	for _, c := range secBytes {
		if c < '0' || c > '9' {
			return object.RecordedTime{}, false
		}
	}
	// Reflog timestamps require positive Unix seconds in [1, 2^63-1];
	// native Git's files reflog parser treats timestamp 0 as malformed and
	// drops such lines.
	sec, err := strconv.ParseInt(string(secBytes), 10, 64)
	if err != nil || sec < 1 {
		return object.RecordedTime{}, false
	}

	tz := raw[sp+1:]
	if len(tz) != 5 || (tz[0] != '+' && tz[0] != '-') {
		return object.RecordedTime{}, false
	}
	for i := 1; i < 5; i++ {
		if tz[i] < '0' || tz[i] > '9' {
			return object.RecordedTime{}, false
		}
	}
	hh := int16(tz[1]-'0')*10 + int16(tz[2]-'0')
	mm := int16(tz[3]-'0')*10 + int16(tz[4]-'0')
	if mm >= 60 {
		return object.RecordedTime{}, false
	}
	offset := hh*60 + mm
	if tz[0] == '-' {
		offset = -offset
	}
	rt := object.RecordedTime{Seconds: sec, OffsetMinutes: offset}
	if !rt.ValidZone() {
		return object.RecordedTime{}, false
	}
	return rt, true
}

// ParseLogOldestFirst decodes an entire reflog file in file order (oldest-to-newest),
// failing with *reference.CorruptError on any malformed or unterminated line.
func ParseLogOldestFirst(format object.Format, location string, data []byte) ([]Entry, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if len(data) == 0 {
		return nil, nil
	}
	var entries []Entry
	pos := 0
	for pos < len(data) {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			return nil, &reference.CorruptError{Location: location, Detail: "unterminated reflog line"}
		}
		line := data[pos : pos+nl+1]
		pos += nl + 1
		e, err := ParseLogLine(format, location, line)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// ParseLog decodes an entire reflog file and returns entries newest-first.
func ParseLog(format object.Format, location string, data []byte) ([]Entry, error) {
	entries, err := ParseLogOldestFirst(format, location, data)
	if err != nil {
		return nil, err
	}
	slices.Reverse(entries)
	return entries, nil
}
