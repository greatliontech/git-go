package config

import (
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
)

// EventKind classifies a contiguous byte span in a parsed configuration file.
type EventKind uint8

const (
	// EventSection marks a section header span ('[' through ']').
	EventSection EventKind = iota + 1
	// EventEntry marks a configuration variable definition span.
	EventEntry
	// EventWhitespace marks horizontal or vertical whitespace between syntax constructs.
	EventWhitespace
	// EventComment marks a standalone '#' or ';' comment span.
	EventComment
	// EventEOF marks the end of the parsed input stream.
	EventEOF
)

// String returns the human-readable event kind name.
func (k EventKind) String() string {
	switch k {
	case EventSection:
		return "section"
	case EventEntry:
		return "entry"
	case EventWhitespace:
		return "whitespace"
	case EventComment:
		return "comment"
	case EventEOF:
		return "eof"
	default:
		return "unknown"
	}
}

// SyntaxEvent records one CST event span in raw configuration bytes.
//
// For EventSection, [Begin:End] spans '[' through ']'. For EventEntry, Begin is
// the byte offset of the first character of the variable name, RecordBegin is
// Begin walked back over any same-line horizontal indentation (' ', '\t',
// '\r'), and End is the byte offset immediately after the entry's final
// physical line ending (including continuation lines and inline comments), or
// len(data) at EOF.
type SyntaxEvent struct {
	Kind        EventKind
	Begin       int
	End         int
	RecordBegin int
	Line        int
	Section     SectionKey
	EntryIndex  int
}

func initWireParser(p *wireParser, data []byte, origin Origin, recordEvents bool) {
	*p = wireParser{
		data:         data,
		origin:       origin,
		line:         1,
		prevEvent:    EventEOF,
		recordEvents: recordEvents,
	}
	p.scratch = p.scratchBuf[:0]
	if len(data) > 0 {
		p.entries = make([]Entry, 0, max(8, len(data)/48))
		if recordEvents {
			p.events = make([]SyntaxEvent, 0, max(16, len(data)/24))
		}
	}
}

// Parse decodes raw configuration wire bytes into a Source carrying the decoded
// entries and their physical line origins.
func Parse(data []byte, origin Origin) (Source, error) {
	var p wireParser
	initWireParser(&p, data, origin, false)
	if err := p.run(); err != nil {
		return Source{}, err
	}
	return Source{
		Origin:  origin.WithoutLine(),
		Entries: p.entries,
	}, nil
}

// ParseEvents decodes raw configuration wire bytes into both the full CST
// event stream and the ordered slice of decoded entries.
func ParseEvents(data []byte, origin Origin) ([]SyntaxEvent, []Entry, error) {
	var p wireParser
	initWireParser(&p, data, origin, true)
	if err := p.run(); err != nil {
		return nil, nil, err
	}
	return p.events, p.entries, nil
}

// ParsePartial decodes raw configuration wire bytes, returning all entries
// parsed prior to any syntax error alongside that error (if any).
func ParsePartial(data []byte, origin Origin) ([]Entry, error) {
	var p wireParser
	initWireParser(&p, data, origin, false)
	err := p.run()
	return p.entries, err
}

type wireParser struct {
	data         []byte
	pos          int
	line         int
	eof          bool
	origin       Origin
	hasSection   bool
	currentSec   SectionKey
	prevEvent    EventKind
	prevOffset   int
	prevSec      SectionKey
	prevEntryIdx int
	recordEvents bool
	events       []SyntaxEvent
	entries      []Entry
	scratch      []byte
	scratchBuf   [128]byte
}

const utf8BOM = "\xef\xbb\xbf"

func (p *wireParser) nextChar() (byte, int) {
	if p.pos >= len(p.data) {
		if !p.eof {
			p.eof = true
			p.line++
		}
		return '\n', len(p.data)
	}
	charStart := p.pos
	c := p.data[p.pos]
	p.pos++
	if c == '\r' {
		if p.pos < len(p.data) && p.data[p.pos] == '\n' {
			p.pos++
			c = '\n'
		}
	}
	if c == '\n' {
		p.line++
	}
	return c, charStart
}

func (p *wireParser) emitEvent(kind EventKind, tokenStart int) {
	if kind == EventWhitespace && p.prevEvent == EventWhitespace {
		return
	}
	offset := tokenStart
	if kind == EventEOF {
		offset = len(p.data)
	}
	if p.recordEvents && p.prevEvent != EventEOF {
		recBegin := p.prevOffset
		if p.prevEvent == EventEntry {
			for recBegin > 0 {
				b := p.data[recBegin-1]
				if b == ' ' || b == '\t' || b == '\r' {
					recBegin--
				} else {
					break
				}
			}
		}
		p.events = append(p.events, SyntaxEvent{
			Kind:        p.prevEvent,
			Begin:       p.prevOffset,
			End:         offset,
			RecordBegin: recBegin,
			Line:        p.line,
			Section:     p.prevSec,
			EntryIndex:  p.prevEntryIdx,
		})
	}
	p.prevEvent = kind
	p.prevOffset = offset
	p.prevSec = p.currentSec
	p.prevEntryIdx = -1
}

func (p *wireParser) syntaxErr(detail string) error {
	return &SyntaxError{
		Origin: p.origin.WithLine(p.line),
		Detail: detail,
	}
}

func (p *wireParser) run() error {
	comment := false
	bomIdx := 0
	checkingBOM := true

	for {
		c, tokenStart := p.nextChar()
		if checkingBOM {
			if !p.eof && bomIdx < len(utf8BOM) {
				// If the first byte is '\r' followed by '\n', c was normalized
				// to '\n', which does not match utf8BOM[0] (0xef).
				rawByte := p.data[tokenStart]
				if rawByte == utf8BOM[bomIdx] {
					bomIdx++
					if bomIdx == len(utf8BOM) {
						checkingBOM = false
					}
					continue
				}
			}
			if bomIdx > 0 && bomIdx < len(utf8BOM) {
				if c == '\n' {
					p.line--
				}
				return p.syntaxErr("partial UTF-8 byte-order mark")
			}
			checkingBOM = false
		}

		if c == '\n' {
			if p.eof {
				p.line--
				p.emitEvent(EventEOF, len(p.data))
				if p.recordEvents {
					p.events = append(p.events, SyntaxEvent{
						Kind:        EventEOF,
						Begin:       len(p.data),
						End:         len(p.data),
						RecordBegin: len(p.data),
						Line:        p.line,
						Section:     p.currentSec,
						EntryIndex:  -1,
					})
				}
				return nil
			}
			p.emitEvent(EventWhitespace, tokenStart)
			comment = false
			continue
		}

		if comment {
			continue
		}
		if isConfigSpace(c) {
			p.emitEvent(EventWhitespace, tokenStart)
			continue
		}
		if c == '#' || c == ';' {
			p.emitEvent(EventComment, tokenStart)
			comment = true
			continue
		}
		if c == '[' {
			p.emitEvent(EventSection, tokenStart)
			sec, err := p.parseSectionHeader()
			if err != nil {
				return err
			}
			p.currentSec = sec
			p.prevSec = sec
			p.hasSection = true
			continue
		}
		if !IsASCIILetter(c) {
			return p.syntaxErr("unexpected character outside section or variable name")
		}
		if !p.hasSection {
			return p.syntaxErr("variable assignment outside section")
		}

		p.emitEvent(EventEntry, tokenStart)
		entryIdx := len(p.entries)
		p.prevEntryIdx = entryIdx
		if err := p.parseEntry(c); err != nil {
			return err
		}
	}
}

func (p *wireParser) parseSectionHeader() (SectionKey, error) {
	var baseBuf [64]byte
	base := baseBuf[:0]
	for {
		c, _ := p.nextChar()
		if p.eof {
			p.line--
			return SectionKey{}, p.syntaxErr("unterminated section header")
		}
		if c == ']' {
			if len(base) == 0 {
				return SectionKey{}, p.syntaxErr("empty section header")
			}
			baseStr := string(base)
			dot := strings.IndexByte(baseStr, '.')
			if dot < 0 {
				sec, err := makeSectionKey(baseStr, "", false)
				if err != nil {
					return SectionKey{}, p.syntaxErr(err.Error())
				}
				return sec, nil
			}
			if dot == 0 {
				return SectionKey{}, p.syntaxErr("empty section name in legacy header")
			}
			sec, err := makeSectionKey(baseStr[:dot], baseStr[dot+1:], true)
			if err != nil {
				return SectionKey{}, p.syntaxErr(err.Error())
			}
			return sec, nil
		}
		if isConfigSpace(c) {
			if len(base) == 0 {
				if c == '\n' {
					p.line--
				}
				return SectionKey{}, p.syntaxErr("empty section name before subsection")
			}
			// In [section "subsection"], the unquoted section name before whitespace
			// must not contain a dot; only [A-Za-z0-9-] is valid for the section name.
			for _, b := range base {
				if b == '.' {
					return SectionKey{}, p.syntaxErr("dot in section name before quoted subsection")
				}
			}
			sub, err := p.parseQuotedSubsection(c)
			if err != nil {
				return SectionKey{}, err
			}
			sec, err := makeSectionKey(string(base), sub, true)
			if err != nil {
				return SectionKey{}, p.syntaxErr(err.Error())
			}
			return sec, nil
		}
		if !IsKeyChar(c) && c != '.' {
			if c == '\n' {
				p.line--
			}
			return SectionKey{}, p.syntaxErr("invalid character in section header")
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		base = append(base, c)
	}
}

func (p *wireParser) parseQuotedSubsection(c byte) (string, error) {
	for isConfigSpace(c) {
		if c == '\n' {
			p.line--
			return "", p.syntaxErr("newline in section header before subsection quote")
		}
		c, _ = p.nextChar()
	}
	if c != '"' {
		if c == '\n' {
			p.line--
		}
		return "", p.syntaxErr("expected '\"' to start subsection")
	}

	sub := p.scratch[:0]
	for {
		c, _ = p.nextChar()
		if c == '\n' {
			p.line--
			return "", p.syntaxErr("newline or EOF in quoted subsection")
		}
		if c == 0 {
			return "", p.syntaxErr("NUL byte in quoted subsection")
		}
		if c == '"' {
			break
		}
		if c == '\\' {
			c, _ = p.nextChar()
			if c == '\n' {
				p.line--
				return "", p.syntaxErr("newline or EOF after backslash in quoted subsection")
			}
			if c == 0 {
				return "", p.syntaxErr("NUL byte after backslash in quoted subsection")
			}
		}
		sub = append(sub, c)
	}
	p.scratch = sub

	closeCh, _ := p.nextChar()
	if closeCh != ']' {
		if closeCh == '\n' {
			p.line--
		}
		return "", p.syntaxErr("expected ']' immediately after quoted subsection")
	}
	return string(sub), nil
}

func (p *wireParser) parseEntry(firstChar byte) error {
	if firstChar >= 'A' && firstChar <= 'Z' {
		firstChar += 'a' - 'A'
	}
	var nameBuf [32]byte
	name := append(nameBuf[:0], firstChar)

	var c byte
	for {
		c, _ = p.nextChar()
		if p.eof {
			break
		}
		if !IsKeyChar(c) {
			break
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		name = append(name, c)
	}

	for c == ' ' || c == '\t' {
		c, _ = p.nextChar()
	}

	valueless := true
	var val string
	if c != '\n' {
		if c != '=' {
			return p.syntaxErr("expected '=' or newline after variable name")
		}
		valueless = false
		parsedVal, err := p.parseValue()
		if err != nil {
			return err
		}
		val = parsedVal
	}

	// We already consumed the terminating '\n' (or EOF); decrement p.line to
	// record the entry's final physical line number.
	entryLine := p.line - 1
	var entryOrigin Origin
	if p.origin.Kind == OriginKindFile || p.origin.Kind == OriginKindBlob || p.origin.HasLine() {
		entryOrigin = p.origin.WithLine(entryLine)
	} else {
		entryOrigin = p.origin.WithoutLine()
	}

	key := Key{
		section:       p.currentSec.section,
		subsection:    p.currentSec.subsection,
		hasSubsection: p.currentSec.hasSubsection,
		name:          string(name),
	}

	p.entries = append(p.entries, Entry{
		Key:       key,
		Value:     val,
		Valueless: valueless,
		Origin:    entryOrigin,
	})
	return nil
}

func (p *wireParser) parseValue() (string, error) {
	quote := false
	comment := false
	trimLen := -1
	val := p.scratch[:0]

	for {
		c, _ := p.nextChar()
		if c == '\n' {
			if quote {
				p.line--
				return "", p.syntaxErr("unterminated quote in value")
			}
			p.scratch = val
			if trimLen >= 0 {
				val = val[:trimLen]
			}
			return string(val), nil
		}
		if comment {
			continue
		}
		if isConfigSpace(c) && !quote {
			if len(val) > 0 {
				if trimLen < 0 {
					trimLen = len(val)
				}
				val = append(val, c)
			}
			continue
		}
		if !quote && (c == ';' || c == '#') {
			comment = true
			continue
		}
		trimLen = -1
		if c == '\\' {
			c, _ = p.nextChar()
			if p.eof {
				p.line--
				return "", p.syntaxErr("trailing backslash at EOF in value")
			}
			switch c {
			case '\n':
				// Line continuation: remove both '\' and the newline.
				continue
			case 't':
				c = '\t'
			case 'b':
				c = '\b'
			case 'n':
				c = '\n'
			case '\\', '"':
				// Escapes as itself.
			default:
				return "", p.syntaxErr("invalid escape sequence in value")
			}
			val = append(val, c)
			continue
		}
		if c == '"' {
			quote = !quote
			continue
		}
		if c == 0 {
			return "", p.syntaxErr("NUL byte in value")
		}
		val = append(val, c)
	}
}

func isConfigSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// FormatSectionHeader encodes sec into its canonical section header line
// ("[section]\n" or "[section \"subsection\"]\n", escaping '"' and '\\' in the
// subsection).
func FormatSectionHeader(sec SectionKey) (string, error) {
	valid, err := sec.Validate()
	if err != nil {
		return "", err
	}
	return formatRawSectionHeader(valid.Section(), valid.Subsection(), valid.HasSubsection()), nil
}

func formatRawSectionHeader(rawSection, subsection string, hasSubsection bool) string {
	if !hasSubsection {
		return "[" + rawSection + "]\n"
	}
	var sb strings.Builder
	sb.Grow(len(rawSection) + len(subsection) + 6)
	sb.WriteByte('[')
	sb.WriteString(rawSection)
	sb.WriteString(` "`)
	for i := 0; i < len(subsection); i++ {
		c := subsection[i]
		if c == '"' || c == '\\' {
			sb.WriteByte('\\')
		}
		sb.WriteByte(c)
	}
	sb.WriteString("\"]\n")
	return sb.String()
}

// PrepareComment validates and formats an inline comment.
//
//   - If comment contains '\n', '\r', or a NUL byte, PrepareComment fails with ErrInvalidConfig.
//   - If comment starts with one or more ' ' or '\t' bytes followed by '#', it is returned as-is.
//   - If comment starts with '#', a single leading space is prepended (" " + comment).
//   - Otherwise, " # " is prepended (" # " + comment).
func PrepareComment(comment string) (string, error) {
	for i := 0; i < len(comment); i++ {
		if comment[i] == '\n' || comment[i] == '\r' || comment[i] == 0 {
			return "", &InvalidEditError{Reason: "comment must not contain newline or NUL byte"}
		}
	}
	blanks := 0
	for blanks < len(comment) && (comment[blanks] == ' ' || comment[blanks] == '\t') {
		blanks++
	}
	if blanks > 0 && blanks < len(comment) && comment[blanks] == '#' {
		return comment, nil
	}
	if len(comment) > 0 && comment[0] == '#' {
		return " " + comment, nil
	}
	return " # " + comment, nil
}

// FormatEntry formats a single configuration entry line ("\tname = value\n" or
// "\tname\n" when valueless) using Git's quoting and escaping rules.
func FormatEntry(name, value string, valueless bool, comment opt.Val[string]) (string, error) {
	if _, ok := CanonicalizeVariableName(name); !ok {
		return "", &InvalidKeyError{
			Input:  name,
			Reason: "invalid variable name",
		}
	}
	var preparedComment string
	if rawComment, ok := comment.Get(); ok {
		var err error
		preparedComment, err = PrepareComment(rawComment)
		if err != nil {
			return "", err
		}
	}
	if valueless {
		if comment.IsSet() {
			return "", &InvalidEditError{Reason: "valueless entry cannot have an inline comment"}
		}
		return "\t" + name + "\n", nil
	}
	if strings.IndexByte(value, 0) >= 0 {
		return "", &InvalidEditError{Reason: "value contains NUL byte"}
	}

	needQuote := false
	if len(value) > 0 {
		first := value[0]
		last := value[len(value)-1]
		if isConfigSpace(first) || isConfigSpace(last) {
			needQuote = true
		}
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == ';' || c == '#' || c == '\r' {
			needQuote = true
			break
		}
	}

	var sb strings.Builder
	sb.Grow(len(name) + len(value) + len(preparedComment) + 8)
	sb.WriteByte('\t')
	sb.WriteString(name)
	sb.WriteString(" = ")
	if needQuote {
		sb.WriteByte('"')
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case '\n':
			sb.WriteString(`\n`)
		case '\t':
			sb.WriteString(`\t`)
		case '\b':
			sb.WriteString(`\b`)
		case '"', '\\':
			sb.WriteByte('\\')
			sb.WriteByte(c)
		default:
			sb.WriteByte(c)
		}
	}
	if needQuote {
		sb.WriteByte('"')
	}
	sb.WriteString(preparedComment)
	sb.WriteByte('\n')
	return sb.String(), nil
}

func makeSectionKey(section, subsection string, hasSubsection bool) (SectionKey, error) {
	if !hasSubsection {
		return NewSection(section, "")
	}
	if subsection == "" {
		return NewSectionWithEmptySubsection(section)
	}
	return NewSection(section, subsection)
}
