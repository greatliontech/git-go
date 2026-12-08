package fastimport

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
)

// StreamBounds bounds command count, single control-line length, single data
// payload length, imported object count, active mark count, and total stream
// bytes consumed or produced.
//
// Zero values mean literal 0 (admitting zero commands/bytes/objects/marks); use
// [DefaultStreamBounds] for standard finite bounds.
type StreamBounds struct {
	MaxCommands   int64
	MaxLineBytes  int64
	MaxDataBytes  int64
	MaxObjects    int64
	MaxMarks      int64
	MaxTotalBytes int64
}

// DefaultStreamBounds returns standard finite [StreamBounds] for fast-import
// and fast-export streams.
func DefaultStreamBounds() StreamBounds {
	return StreamBounds{
		MaxCommands:   1 << 24,
		MaxLineBytes:  1 << 20,
		MaxDataBytes:  512 << 20,
		MaxObjects:    1 << 24,
		MaxMarks:      1 << 24,
		MaxTotalBytes: 4 << 30,
	}
}

func validateImportBounds(b StreamBounds) error {
	if b.MaxCommands < 0 {
		return &InvalidImportStreamError{Field: "Bounds.MaxCommands", Bound: "MaxCommands", Limit: b.MaxCommands, Reason: "negative MaxCommands"}
	}
	if b.MaxLineBytes < 0 {
		return &InvalidImportStreamError{Field: "Bounds.MaxLineBytes", Bound: "MaxLineBytes", Limit: b.MaxLineBytes, Reason: "negative MaxLineBytes"}
	}
	if b.MaxDataBytes < 0 {
		return &InvalidImportStreamError{Field: "Bounds.MaxDataBytes", Bound: "MaxDataBytes", Limit: b.MaxDataBytes, Reason: "negative MaxDataBytes"}
	}
	if b.MaxObjects < 0 {
		return &InvalidImportStreamError{Field: "Bounds.MaxObjects", Bound: "MaxObjects", Limit: b.MaxObjects, Reason: "negative MaxObjects"}
	}
	if b.MaxMarks < 0 {
		return &InvalidImportStreamError{Field: "Bounds.MaxMarks", Bound: "MaxMarks", Limit: b.MaxMarks, Reason: "negative MaxMarks"}
	}
	if b.MaxTotalBytes < 0 {
		return &InvalidImportStreamError{Field: "Bounds.MaxTotalBytes", Bound: "MaxTotalBytes", Limit: b.MaxTotalBytes, Reason: "negative MaxTotalBytes"}
	}
	return nil
}

func validateExportBounds(b StreamBounds) error {
	if b.MaxCommands < 0 {
		return &InvalidExportRequestError{Field: "Bounds.MaxCommands", Reason: "negative MaxCommands"}
	}
	if b.MaxLineBytes < 0 {
		return &InvalidExportRequestError{Field: "Bounds.MaxLineBytes", Reason: "negative MaxLineBytes"}
	}
	if b.MaxDataBytes < 0 {
		return &InvalidExportRequestError{Field: "Bounds.MaxDataBytes", Reason: "negative MaxDataBytes"}
	}
	if b.MaxObjects < 0 {
		return &InvalidExportRequestError{Field: "Bounds.MaxObjects", Reason: "negative MaxObjects"}
	}
	if b.MaxMarks < 0 {
		return &InvalidExportRequestError{Field: "Bounds.MaxMarks", Reason: "negative MaxMarks"}
	}
	if b.MaxTotalBytes < 0 {
		return &InvalidExportRequestError{Field: "Bounds.MaxTotalBytes", Reason: "negative MaxTotalBytes"}
	}
	return nil
}

// DateMode selects how fast-import interprets identity timestamps.
type DateMode uint8

const (
	// DateModeUnset leaves the date format open to stream negotiation, defaulting to [DateRaw].
	DateModeUnset DateMode = 0
	// DateRaw parses strict Git raw `<unix-seconds> <+|-hhmm>` timestamps.
	DateRaw DateMode = 1
	// DateRawPermissive parses raw `<unix-seconds> <tz>` timestamps with permissive timezone offsets.
	DateRawPermissive DateMode = 2
	// DateRFC2822 parses RFC 2822 / RFC 5322 email-style timestamps.
	DateRFC2822 DateMode = 3
	// DateNow substitutes the configured clock's current timestamp for `"now"`.
	DateNow DateMode = 4
)

// Valid reports whether m is a concrete [DateMode] constant.
func (m DateMode) Valid() bool {
	return m >= DateRaw && m <= DateNow
}

// String returns the wire feature value ("raw", "raw-permissive", "rfc2822", or
// "now") for m, or "" for [DateModeUnset].
func (m DateMode) String() string {
	switch m {
	case DateModeUnset:
		return ""
	case DateRaw:
		return "raw"
	case DateRawPermissive:
		return "raw-permissive"
	case DateRFC2822:
		return "rfc2822"
	case DateNow:
		return "now"
	default:
		return fmt.Sprintf("DateMode(%d)", m)
	}
}

// ParseDateMode parses a `date-format=<value>` string into a [DateMode].
func ParseDateMode(raw string) (DateMode, error) {
	switch raw {
	case "raw":
		return DateRaw, nil
	case "raw-permissive":
		return DateRawPermissive, nil
	case "rfc2822":
		return DateRFC2822, nil
	case "now":
		return DateNow, nil
	default:
		return 0, &InvalidImportStreamError{
			Field:  "date-format",
			Reason: fmt.Sprintf("unknown date-format %q", raw),
		}
	}
}

// DateParser optionally parses non-raw date strings for [ParseIdentity] when
// callers compose an extended Git date grammar.
type DateParser interface {
	ParseDate(raw string, mode DateMode) (unixSec int64, offsetMinutes int16, err error)
}

// DateParserFunc adapts a plain function to [DateParser].
type DateParserFunc func(raw string, mode DateMode) (int64, int16, error)

// ParseDate invokes f(raw, mode), failing when f is nil.
func (f DateParserFunc) ParseDate(raw string, mode DateMode) (int64, int16, error) {
	if f == nil {
		return 0, 0, &InvalidImportStreamError{Field: "date", Reason: "nil DateParserFunc"}
	}
	return f(raw, mode)
}

// SigningMode selects how fast-import or fast-export handles commit and tag
// cryptographic signatures.
type SigningMode uint8

const (
	// SignUnset leaves signature handling open to stream negotiation, defaulting to [SignVerbatim].
	SignUnset SigningMode = 0
	// SignVerbatim preserves embedded commit and tag signatures without verification.
	SignVerbatim SigningMode = 1
	// SignAbort fails whenever a signed commit or tag is encountered.
	SignAbort SigningMode = 2
	// SignWarnVerbatim emits a warning and preserves embedded signatures verbatim.
	SignWarnVerbatim SigningMode = 3
	// SignWarnStrip emits a warning and strips embedded signatures.
	SignWarnStrip SigningMode = 4
	// SignStrip silently strips embedded signatures.
	SignStrip SigningMode = 5
	// SignStripIfInvalid verifies signatures and strips any that fail verification.
	SignStripIfInvalid SigningMode = 6
	// SignSignIfInvalid verifies signatures and re-signs any that fail verification.
	SignSignIfInvalid SigningMode = 7
	// SignAbortIfInvalid verifies signatures and aborts on any invalid signature.
	SignAbortIfInvalid SigningMode = 8
)

// Valid reports whether m is a concrete [SigningMode] constant.
func (m SigningMode) Valid() bool {
	return m >= SignVerbatim && m <= SignAbortIfInvalid
}

// ValidForExport reports whether m is admitted by fast-export (non-verifying
// modes only).
func (m SigningMode) ValidForExport() bool {
	switch m {
	case SignVerbatim, SignAbort, SignWarnVerbatim, SignWarnStrip, SignStrip:
		return true
	default:
		return false
	}
}

// String returns the canonical option spelling of m, or "" for [SignUnset].
func (m SigningMode) String() string {
	switch m {
	case SignUnset:
		return ""
	case SignVerbatim:
		return "verbatim"
	case SignAbort:
		return "abort"
	case SignWarnVerbatim:
		return "warn-verbatim"
	case SignWarnStrip:
		return "warn-strip"
	case SignStrip:
		return "strip"
	case SignStripIfInvalid:
		return "strip-if-invalid"
	case SignSignIfInvalid:
		return "sign-if-invalid"
	case SignAbortIfInvalid:
		return "abort-if-invalid"
	default:
		return fmt.Sprintf("SigningMode(%d)", m)
	}
}

// ParseSigningMode parses an import or export signing mode string (including
// `ignore` -> [SignVerbatim], `warn` -> [SignWarnVerbatim], and
// `sign-if-invalid=<keyid>`).
func ParseSigningMode(raw string) (mode SigningMode, keyID string, err error) {
	if after, ok := strings.CutPrefix(raw, "sign-if-invalid="); ok {
		if after == "" || strings.ContainsAny(after, "\x00\r\n") {
			return 0, "", &InvalidImportStreamError{
				Field:  "signing-mode",
				Reason: "invalid sign-if-invalid key identifier",
			}
		}
		return SignSignIfInvalid, after, nil
	}
	switch raw {
	case "verbatim", "ignore":
		return SignVerbatim, "", nil
	case "abort":
		return SignAbort, "", nil
	case "warn-verbatim", "warn":
		return SignWarnVerbatim, "", nil
	case "warn-strip":
		return SignWarnStrip, "", nil
	case "strip":
		return SignStrip, "", nil
	case "strip-if-invalid":
		return SignStripIfInvalid, "", nil
	case "sign-if-invalid":
		return SignSignIfInvalid, "", nil
	case "abort-if-invalid":
		return SignAbortIfInvalid, "", nil
	default:
		return 0, "", &InvalidImportStreamError{
			Field:  "signing-mode",
			Reason: fmt.Sprintf("unknown signing mode %q", raw),
		}
	}
}

// ParseIdentity parses the value portion after `author `, `committer `, or
// `tagger ` (`[name SP]<email> SP date`) into an [object.Identity].
func ParseIdentity(raw string, mode DateMode, clock object.Clock, custom DateParser) (object.Identity, error) {
	if mode == DateModeUnset {
		mode = DateRaw
	} else if !mode.Valid() {
		return object.Identity{}, &InvalidImportStreamError{Field: "identity", Reason: "invalid DateMode"}
	}
	if strings.IndexByte(raw, 0) >= 0 || strings.IndexByte(raw, '\n') >= 0 {
		return object.Identity{}, &InvalidImportStreamError{Field: "identity", Reason: "identity contains NUL or LF"}
	}
	lt := strings.IndexByte(raw, '<')
	if lt < 0 {
		return object.Identity{}, &InvalidImportStreamError{Field: "identity", Reason: "missing '<' before email"}
	}
	var name string
	if lt > 0 {
		if raw[lt-1] != ' ' {
			return object.Identity{}, &InvalidImportStreamError{Field: "identity", Reason: "missing SP between name and '<'"}
		}
		name = raw[:lt-1]
	}
	if strings.ContainsAny(name, "<>") || strings.HasSuffix(name, " ") || strings.HasSuffix(name, "\t") {
		return object.Identity{}, &InvalidImportStreamError{Field: "identity", Reason: "invalid identity name"}
	}
	afterLT := raw[lt+1:]
	gt := strings.IndexByte(afterLT, '>')
	if gt < 0 {
		return object.Identity{}, &InvalidImportStreamError{Field: "identity", Reason: "missing '>' after email"}
	}
	email := afterLT[:gt]
	if strings.ContainsAny(email, "<>") {
		return object.Identity{}, &InvalidImportStreamError{Field: "identity", Reason: "email contains '<' or '>'"}
	}
	afterGT := afterLT[gt+1:]
	if !strings.HasPrefix(afterGT, " ") {
		return object.Identity{}, &InvalidImportStreamError{Field: "identity", Reason: "missing SP before date"}
	}
	dateStr := afterGT[1:]
	if dateStr == "" {
		return object.Identity{}, &InvalidImportStreamError{Field: "date", Reason: "empty date field"}
	}

	var unixSec int64
	var tzOffsetMin int16
	switch mode {
	case DateNow:
		if dateStr != "now" {
			return object.Identity{}, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("expected 'now' date token, got %q", dateStr)}
		}
		if clock == nil {
			return object.Identity{}, &InvalidImportStreamError{Field: "Clock", Reason: "date-format=now requires a non-nil Clock"}
		}
		now := clock.Now()
		_, offSec := now.Zone()
		unixSec = now.Unix()
		tzOffsetMin = int16(offSec / 60)
	case DateRaw:
		sec, off, err := parseRawDate(dateStr, false)
		if err != nil {
			return object.Identity{}, err
		}
		unixSec, tzOffsetMin = sec, off
	case DateRawPermissive:
		if custom != nil {
			sec, off, err := custom.ParseDate(dateStr, mode)
			if err != nil {
				return object.Identity{}, &InvalidImportStreamError{Field: "date", Reason: err.Error(), Cause: err}
			}
			unixSec, tzOffsetMin = sec, off
		} else {
			sec, off, err := parseRawDate(dateStr, true)
			if err != nil {
				return object.Identity{}, err
			}
			unixSec, tzOffsetMin = sec, off
		}
	case DateRFC2822:
		if custom != nil {
			sec, off, err := custom.ParseDate(dateStr, mode)
			if err != nil {
				return object.Identity{}, &InvalidImportStreamError{Field: "date", Reason: err.Error(), Cause: err}
			}
			unixSec, tzOffsetMin = sec, off
		} else {
			t, err := parseRFC2822Date(dateStr)
			if err != nil {
				return object.Identity{}, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("invalid rfc2822 date %q", dateStr), Cause: err}
			}
			_, offSec := t.Zone()
			unixSec = t.Unix()
			tzOffsetMin = int16(offSec / 60)
		}
	}
	id := object.Identity{
		Name:  name,
		Email: email,
		When: object.RecordedTime{
			Seconds:       unixSec,
			OffsetMinutes: tzOffsetMin,
		},
	}
	if !id.When.ValidZone() {
		return object.Identity{}, &InvalidImportStreamError{Field: "date", Reason: "timezone offset out of range"}
	}
	return id, nil
}

func parseRFC2822Date(dateStr string) (time.Time, error) {
	if t, err := mail.ParseDate(dateStr); err == nil {
		return t, nil
	}
	for _, layout := range []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"2 Jan 2006 15:04:05 -0700",
		"Mon Jan 2 15:04:05 2006 -0700",
		"2006-01-02 15:04:05 -0700",
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, dateStr); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("unrecognized rfc2822 date")
}

func parseRawDate(s string, permissive bool) (int64, int16, error) {
	sp := strings.IndexByte(s, ' ')
	if sp <= 0 {
		return 0, 0, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("invalid raw date %q", s)}
	}
	secPart := s[:sp]
	tzPart := s[sp+1:]
	for i := 0; i < len(secPart); i++ {
		if secPart[i] < '0' || secPart[i] > '9' {
			return 0, 0, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("non-decimal epoch %q", secPart)}
		}
	}
	sec, err := strconv.ParseInt(secPart, 10, 64)
	if err != nil {
		return 0, 0, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("invalid epoch %q", secPart), Cause: err}
	}
	if len(tzPart) != 5 || (tzPart[0] != '+' && tzPart[0] != '-') {
		return 0, 0, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("invalid timezone offset %q", tzPart)}
	}
	for i := 1; i < 5; i++ {
		if tzPart[i] < '0' || tzPart[i] > '9' {
			return 0, 0, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("invalid timezone offset %q", tzPart)}
		}
	}
	hhmm, err := strconv.Atoi(tzPart[1:5])
	if err != nil {
		return 0, 0, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("invalid timezone offset %q", tzPart), Cause: err}
	}
	if !permissive && hhmm > 1400 {
		return 0, 0, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("timezone offset %q exceeds strict 1400 bound", tzPart)}
	}
	hh := hhmm / 100
	mm := hhmm % 100
	if hh > 99 || mm >= 60 {
		return 0, 0, &InvalidImportStreamError{Field: "date", Reason: fmt.Sprintf("timezone minutes out of range %q", tzPart)}
	}
	totalMin := int16(hh*60 + mm)
	if tzPart[0] == '-' {
		totalMin = -totalMin
	}
	return sec, totalMin, nil
}

// ParseMarkNumber parses a `:number` mark reference where `number > 0`.
func ParseMarkNumber(raw string) (uint64, error) {
	if len(raw) < 2 || raw[0] != ':' {
		return 0, &InvalidImportStreamError{Field: "mark", Reason: fmt.Sprintf("mark %q must begin with ':'", raw)}
	}
	digits := raw[1:]
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, &InvalidImportStreamError{Field: "mark", Reason: fmt.Sprintf("non-decimal mark %q", raw)}
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || n == 0 {
		return 0, &InvalidImportStreamError{Field: "mark", Reason: fmt.Sprintf("mark %q must be a positive decimal integer", raw)}
	}
	return n, nil
}

// ParseMarks parses `:number SP full-oid LF` marks records in format, letting
// later bindings override earlier bindings of the same mark number.
func ParseMarks(format object.Format, data []byte) (map[uint64]object.ID, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	out := make(map[uint64]object.ID)
	if len(data) == 0 {
		return out, nil
	}
	rest := data
	var offset int64
	for len(rest) > 0 {
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			return nil, &InvalidImportStreamError{
				Command: "marks",
				Offset:  offset,
				Reason:  "marks line lacks terminating LF",
			}
		}
		line := string(rest[:nl])
		sp := strings.IndexByte(line, ' ')
		if sp <= 1 || strings.IndexByte(line[sp+1:], ' ') >= 0 {
			return nil, &InvalidImportStreamError{
				Command: "marks",
				Offset:  offset,
				Reason:  "invalid marks record syntax",
			}
		}
		markNum, err := ParseMarkNumber(line[:sp])
		if err != nil {
			return nil, &InvalidImportStreamError{
				Command: "marks",
				Offset:  offset,
				Field:   "mark",
				Reason:  err.Error(),
			}
		}
		oidHex := line[sp+1:]
		if len(oidHex) != format.HexSize() {
			for _, other := range []object.Format{object.SHA1, object.SHA256} {
				if other != format && len(oidHex) == other.HexSize() {
					if otherID, pErr := object.ParseID(other, oidHex); pErr == nil {
						return nil, &object.FormatMismatchError{Expected: format, Actual: other, ID: otherID}
					}
				}
			}
			return nil, &InvalidImportStreamError{
				Command: "marks",
				Offset:  offset,
				Field:   "oid",
				Reason:  fmt.Sprintf("invalid marks object ID %q", oidHex),
			}
		}
		oid, err := object.ParseID(format, oidHex)
		if err != nil || oid.IsAbsent() {
			return nil, &InvalidImportStreamError{
				Command: "marks",
				Offset:  offset,
				Field:   "oid",
				Reason:  fmt.Sprintf("invalid marks object ID %q", oidHex),
			}
		}
		out[markNum] = oid
		offset += int64(nl + 1)
		rest = rest[nl+1:]
	}
	return out, nil
}

// FormatMarks encodes marks as deterministic ascending `:number SP full-oid LF`
// records.
func FormatMarks(marks map[uint64]object.ID) []byte {
	if len(marks) == 0 {
		return nil
	}
	keys := make([]uint64, 0, len(marks))
	for k, id := range marks {
		if k > 0 && !id.IsAbsent() {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var buf bytes.Buffer
	for _, k := range keys {
		fmt.Fprintf(&buf, ":%d %s\n", k, marks[k].String())
	}
	return buf.Bytes()
}

// ParseEOLPath decodes a line-tail path operand (either C-quoted `"..."` or
// literal unquoted remainder) and validates canonical slash-component rules.
func ParseEOLPath(raw string, allowEmptyRoot bool) (string, error) {
	if strings.IndexByte(raw, 0) >= 0 {
		return "", &InvalidImportStreamError{Field: "path", Reason: "path contains NUL"}
	}
	var decoded string
	if len(raw) > 0 && raw[0] == '"' {
		u, rest, err := unquoteOneCString(raw)
		if err != nil {
			return "", err
		}
		if rest != "" {
			return "", &InvalidImportStreamError{Field: "path", Reason: "trailing bytes after quoted path"}
		}
		decoded = u
	} else {
		decoded = raw
	}
	if err := ValidateCanonicalPath(decoded, allowEmptyRoot); err != nil {
		return "", err
	}
	return decoded, nil
}

// ParseSpacePath decodes the source path operand of a `C <source> <dest>` or `R
// <source> <dest>` command and returns the decoded source path and the
// remaining `<dest>` slice after the single separating space.
func ParseSpacePath(raw string) (source string, rest string, err error) {
	if strings.IndexByte(raw, 0) >= 0 {
		return "", "", &InvalidImportStreamError{Field: "source", Reason: "source path contains NUL"}
	}
	if len(raw) > 0 && raw[0] == '"' {
		u, rem, uErr := unquoteOneCString(raw)
		if uErr != nil {
			return "", "", uErr
		}
		if !strings.HasPrefix(rem, " ") {
			return "", "", &InvalidImportStreamError{Field: "source", Reason: "missing SP after quoted source path"}
		}
		if err := ValidateCanonicalPath(u, false); err != nil {
			return "", "", err
		}
		return u, rem[1:], nil
	}
	sp := strings.IndexByte(raw, ' ')
	if sp <= 0 {
		return "", "", &InvalidImportStreamError{Field: "source", Reason: "missing SP after source path"}
	}
	src := raw[:sp]
	if err := ValidateCanonicalPath(src, false); err != nil {
		return "", "", err
	}
	return src, raw[sp+1:], nil
}

func unquoteOneCString(raw string) (string, string, error) {
	unq, rest, err := quote.UnquoteCStyle(raw)
	if err != nil {
		return "", "", &InvalidImportStreamError{Field: "path", Reason: "invalid C escape in path", Cause: err}
	}
	if strings.IndexByte(unq, 0) >= 0 {
		return "", "", &InvalidImportStreamError{Field: "path", Reason: "decoded path contains NUL"}
	}
	return unq, rest, nil
}

// ValidateCanonicalPath checks fast-import's slash-separated canonical path
// invariants.
func ValidateCanonicalPath(p string, allowEmptyRoot bool) error {
	if p == "" {
		if allowEmptyRoot {
			return nil
		}
		return &InvalidImportStreamError{Field: "path", Reason: "empty path not allowed here"}
	}
	if strings.IndexByte(p, 0) >= 0 {
		return &InvalidImportStreamError{Field: "path", Reason: "path contains NUL"}
	}
	if p[0] == '/' || p[len(p)-1] == '/' {
		return &InvalidImportStreamError{Field: "path", Reason: fmt.Sprintf("leading or trailing slash in path %q", p)}
	}
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			comp := p[start:i]
			if comp == "" || comp == "." || comp == ".." {
				return &InvalidImportStreamError{Field: "path", Reason: fmt.Sprintf("non-canonical component %q in path %q", comp, p)}
			}
			start = i + 1
		}
	}
	return nil
}

// FormatExportPath formats p as Git's fast-export writer quotes paths,
// enclosing paths containing spaces in double quotes even when no C escape is
// required.
func FormatExportPath(p string) string {
	if quote.NeedsCStyle(p, true) {
		return quote.CStyle(p, true)
	}
	if strings.IndexByte(p, ' ') >= 0 {
		return `"` + p + `"`
	}
	return p
}

// FormatLSPath formats p using Git's conditional C-style path quoting for `ls`
// query replies.
func FormatLSPath(p string) string {
	return quote.CStyle(p, true)
}

// StreamLine represents one non-comment LF-terminated control record read by
// [StreamReader].
type StreamLine struct {
	Text   string
	Offset int64
}

// StreamReader parses fast-import control lines and binary/delimited `data`
// records over an [io.Reader] within explicit [StreamBounds] without requiring
// a repository or object store.
type StreamReader struct {
	br              *bufio.Reader
	bounds          StreamBounds
	offset          int64
	totalBytes      int64
	commandCount    int64
	allowBlankLines bool
	hasUnread       bool
	unread          StreamLine
	lineBuf         []byte
}

// NewStreamReader constructs a standalone [StreamReader] over r with bounds.
func NewStreamReader(r io.Reader, bounds StreamBounds) (*StreamReader, error) {
	if r == nil {
		return nil, &InvalidImportStreamError{Field: "Reader", Reason: "nil input reader"}
	}
	if err := validateImportBounds(bounds); err != nil {
		return nil, err
	}
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(r, 64*1024)
	}
	return &StreamReader{
		br:     br,
		bounds: bounds,
	}, nil
}

// Offset returns the current byte offset in the input stream.
func (sr *StreamReader) Offset() int64 {
	if sr == nil {
		return 0
	}
	if sr.hasUnread {
		return sr.unread.Offset
	}
	return sr.offset
}

// TotalBytes returns the total bytes consumed from the input stream.
func (sr *StreamReader) TotalBytes() int64 {
	if sr == nil {
		return 0
	}
	return sr.totalBytes
}

// CommandCount returns the number of top-level commands counted so far.
func (sr *StreamReader) CommandCount() int64 {
	if sr == nil {
		return 0
	}
	return sr.commandCount
}

// AllowBlankLines enables or disables optional blank separator lines before the
// next control record (admitted after `commit`, `reset`, `alias`, `checkpoint`,
// `progress`, and `data` records).
func (sr *StreamReader) AllowBlankLines(allow bool) {
	if sr == nil {
		return
	}
	sr.allowBlankLines = allow
}

// UnreadLine pushes line back to be returned by the next [StreamReader.ReadLine]
// call.
func (sr *StreamReader) UnreadLine(line StreamLine) {
	if sr == nil {
		return
	}
	sr.unread = line
	sr.hasUnread = true
}

func (sr *StreamReader) checkReady() error {
	if sr == nil || sr.br == nil {
		return &InvalidImportStreamError{Field: "Reader", Reason: "nil input reader"}
	}
	return validateImportBounds(sr.bounds)
}

// CountCommand increments the top-level command counter and enforces
// `Bounds.MaxCommands`.
func (sr *StreamReader) CountCommand(cmdName string, offset int64) error {
	if err := sr.checkReady(); err != nil {
		return err
	}
	if sr.commandCount+1 > sr.bounds.MaxCommands {
		return &InvalidImportStreamError{
			Command:  cmdName,
			Offset:   offset,
			Bound:    "MaxCommands",
			Limit:    sr.bounds.MaxCommands,
			Observed: sr.commandCount + 1,
			Reason:   "command count exceeds MaxCommands",
		}
	}
	sr.commandCount++
	return nil
}

func (sr *StreamReader) chargeBytes(cmd string, offset int64, n int64) error {
	if sr.totalBytes+n > sr.bounds.MaxTotalBytes {
		return &InvalidImportStreamError{
			Command:  cmd,
			Offset:   offset,
			Bound:    "MaxTotalBytes",
			Limit:    sr.bounds.MaxTotalBytes,
			Observed: sr.totalBytes + n,
			Reason:   "stream size exceeds MaxTotalBytes",
		}
	}
	sr.totalBytes += n
	return nil
}

func (sr *StreamReader) readRawLine(cmdContext string) (line []byte, lineOffset int64, eof bool, err error) {
	lineOffset = sr.offset
	buf := sr.lineBuf[:0]
	for {
		b, rErr := sr.br.ReadByte()
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if len(buf) == 0 {
					return nil, lineOffset, true, nil
				}
				return nil, lineOffset, false, &InvalidImportStreamError{
					Command: cmdContext,
					Offset:  lineOffset,
					Reason:  "missing terminating LF before EOF",
				}
			}
			return nil, lineOffset, false, rErr
		}
		if int64(len(buf)+1) > sr.bounds.MaxLineBytes {
			return nil, lineOffset, false, &InvalidImportStreamError{
				Command:  cmdContext,
				Offset:   lineOffset,
				Bound:    "MaxLineBytes",
				Limit:    sr.bounds.MaxLineBytes,
				Observed: int64(len(buf) + 1),
				Reason:   "control line exceeds MaxLineBytes",
			}
		}
		if err := sr.chargeBytes(cmdContext, lineOffset, 1); err != nil {
			return nil, lineOffset, false, err
		}
		sr.offset++
		if b == '\n' {
			sr.lineBuf = buf
			return buf, lineOffset, false, nil
		}
		buf = append(buf, b)
	}
}

// ReadLine reads the next non-comment control line, skipping `#` comment lines
// and skipping at most one blank line when [StreamReader.AllowBlankLines] is
// active.
func (sr *StreamReader) ReadLine(ctx context.Context, cmdContext string) (StreamLine, bool, error) {
	if ctx == nil {
		panic("fastimport: nil context.Context in StreamReader.ReadLine is misuse")
	}
	if err := sr.checkReady(); err != nil {
		return StreamLine{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return StreamLine{}, false, err
	}
	if sr.hasUnread {
		sr.hasUnread = false
		return sr.unread, false, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return StreamLine{}, false, err
		}
		raw, off, eof, err := sr.readRawLine(cmdContext)
		if err != nil {
			return StreamLine{}, false, err
		}
		if eof {
			return StreamLine{}, true, nil
		}
		if len(raw) == 0 {
			if sr.allowBlankLines {
				sr.allowBlankLines = false
				continue
			}
			return StreamLine{}, false, &InvalidImportStreamError{
				Command: cmdContext,
				Offset:  off,
				Reason:  "unexpected blank line",
			}
		}
		if raw[0] == '#' {
			// Comment lines outside data are ignored without changing blank-line eligibility.
			continue
		}
		if bytes.IndexByte(raw, 0) >= 0 {
			return StreamLine{}, false, &InvalidImportStreamError{
				Command: cmdContext,
				Offset:  off,
				Reason:  "control record contains NUL byte",
			}
		}
		sr.allowBlankLines = false
		return StreamLine{Text: string(raw), Offset: off}, false, nil
	}
}

// ReadLineOrBlank reads the next non-comment line or single blank separator
// line without looping across blank lines, returning `isBlank == true` when an
// empty `LF` line is encountered.
func (sr *StreamReader) ReadLineOrBlank(ctx context.Context, cmdContext string) (line StreamLine, isBlank bool, eof bool, err error) {
	if ctx == nil {
		panic("fastimport: nil context.Context in StreamReader.ReadLineOrBlank is misuse")
	}
	if err := sr.checkReady(); err != nil {
		return StreamLine{}, false, false, err
	}
	if err := ctx.Err(); err != nil {
		return StreamLine{}, false, false, err
	}
	if sr.hasUnread {
		sr.hasUnread = false
		return sr.unread, false, false, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return StreamLine{}, false, false, err
		}
		raw, off, rEOF, rErr := sr.readRawLine(cmdContext)
		if rErr != nil {
			return StreamLine{}, false, false, rErr
		}
		if rEOF {
			sr.allowBlankLines = false
			return StreamLine{}, false, true, nil
		}
		if len(raw) == 0 {
			sr.allowBlankLines = false
			return StreamLine{Offset: off}, true, false, nil
		}
		if raw[0] == '#' {
			continue
		}
		if bytes.IndexByte(raw, 0) >= 0 {
			return StreamLine{}, false, false, &InvalidImportStreamError{
				Command: cmdContext,
				Offset:  off,
				Reason:  "control record contains NUL byte",
			}
		}
		sr.allowBlankLines = false
		return StreamLine{Text: string(raw), Offset: off}, false, false, nil
	}
}

// SkipOptionalLF consumes at most a single optional LF immediately following an
// `alias`, `checkpoint`, `progress`, or `data` record when present.
func (sr *StreamReader) SkipOptionalLF(cmdContext string) error {
	if err := sr.checkReady(); err != nil {
		return err
	}
	if sr.hasUnread {
		return nil
	}
	peek, err := sr.br.Peek(1)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if peek[0] == '\n' {
		off := sr.offset
		if err := sr.chargeBytes(cmdContext, off, 1); err != nil {
			return err
		}
		_, _ = sr.br.ReadByte()
		sr.offset++
	}
	return nil
}

// ReadDataFromHeader parses a `data SP <count|<<delim>` line read by
// [StreamReader.ReadLine] and reads its payload bytes, consuming one optional
// trailing LF after the data record.
func (sr *StreamReader) ReadDataFromHeader(ctx context.Context, hdr StreamLine) ([]byte, error) {
	if ctx == nil {
		panic("fastimport: nil context.Context in StreamReader.ReadDataFromHeader is misuse")
	}
	if err := sr.checkReady(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spec, ok := strings.CutPrefix(hdr.Text, "data ")
	if !ok {
		return nil, &InvalidImportStreamError{
			Command: "data",
			Offset:  hdr.Offset,
			Reason:  fmt.Sprintf("expected 'data <count|<<delim>', got %q", hdr.Text),
		}
	}
	if delim, isHeredoc := strings.CutPrefix(spec, "<<"); isHeredoc {
		var out []byte
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			lineOffset := sr.offset
			var line []byte
			for {
				b, rErr := sr.br.ReadByte()
				if rErr != nil {
					if errors.Is(rErr, io.EOF) {
						return nil, &InvalidImportStreamError{
							Command: "data",
							Offset:  hdr.Offset,
							Reason:  fmt.Sprintf("unterminated delimited data <<%s before EOF", delim),
						}
					}
					return nil, rErr
				}
				if err := sr.chargeBytes("data", lineOffset, 1); err != nil {
					return nil, err
				}
				sr.offset++
				line = append(line, b)
				if b == '\n' {
					break
				}
				if int64(len(out)+len(line)) > sr.bounds.MaxDataBytes {
					return nil, &InvalidImportStreamError{
						Command:  "data",
						Offset:   hdr.Offset,
						Bound:    "MaxDataBytes",
						Limit:    sr.bounds.MaxDataBytes,
						Observed: int64(len(out) + len(line)),
						Reason:   "delimited data exceeds MaxDataBytes",
					}
				}
			}
			withoutLF := line[:len(line)-1]
			if string(withoutLF) == delim {
				if err := sr.SkipOptionalLF("data"); err != nil {
					return nil, err
				}
				return out, nil
			}
			if int64(len(out)+len(line)) > sr.bounds.MaxDataBytes {
				return nil, &InvalidImportStreamError{
					Command:  "data",
					Offset:   hdr.Offset,
					Bound:    "MaxDataBytes",
					Limit:    sr.bounds.MaxDataBytes,
					Observed: int64(len(out) + len(line)),
					Reason:   "delimited data exceeds MaxDataBytes",
				}
			}
			out = append(out, line...)
		}
	}

	if spec == "" {
		return nil, &InvalidImportStreamError{
			Command: "data",
			Offset:  hdr.Offset,
			Field:   "count",
			Reason:  "empty data byte count",
		}
	}
	for i := 0; i < len(spec); i++ {
		if spec[i] < '0' || spec[i] > '9' {
			return nil, &InvalidImportStreamError{
				Command: "data",
				Offset:  hdr.Offset,
				Field:   "count",
				Reason:  fmt.Sprintf("non-decimal data count %q", spec),
			}
		}
	}
	count, err := strconv.ParseInt(spec, 10, 64)
	if err != nil || count < 0 {
		return nil, &InvalidImportStreamError{
			Command: "data",
			Offset:  hdr.Offset,
			Field:   "count",
			Reason:  fmt.Sprintf("invalid data count %q", spec),
			Cause:   err,
		}
	}
	if count > sr.bounds.MaxDataBytes {
		return nil, &InvalidImportStreamError{
			Command:  "data",
			Offset:   hdr.Offset,
			Field:    "count",
			Bound:    "MaxDataBytes",
			Limit:    sr.bounds.MaxDataBytes,
			Observed: count,
			Reason:   "counted data exceeds MaxDataBytes",
		}
	}
	if err := sr.chargeBytes("data", sr.offset, count); err != nil {
		return nil, err
	}
	payload := make([]byte, count)
	if count > 0 {
		n, rErr := io.ReadFull(sr.br, payload)
		sr.offset += int64(n)
		if rErr != nil {
			if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
				return nil, &InvalidImportStreamError{
					Command: "data",
					Offset:  hdr.Offset,
					Reason:  fmt.Sprintf("truncated counted data: got %d of %d bytes", n, count),
				}
			}
			return nil, rErr
		}
	}
	if err := sr.SkipOptionalLF("data"); err != nil {
		return nil, err
	}
	return payload, nil
}

// ExportSignatureRecord describes one commit signature block emitted by
// [StreamWriter] (`gpgsig <algorithm> <format>` + counted `data`).
type ExportSignatureRecord struct {
	Algorithm string
	Format    string
	Armor     []byte
}

// ExportFileChange describes one file modification (`M`, `D`, `C`, `R`, or
// `deleteall`) emitted inside a fast-export commit record.
type ExportFileChange struct {
	Kind    byte // 'M', 'D', 'C', 'R', or 'X' for deleteall
	Mode    object.Mode
	DataRef string
	Source  string
	Path    string
}

// ExportCommitRecord describes one `commit` record encoded by [StreamWriter].
type ExportCommitRecord struct {
	Ref             string
	EmitResetBefore bool
	Mark            uint64
	OriginalOID     string
	AuthorLine      string
	CommitterLine   string
	Signatures      []ExportSignatureRecord
	Encoding        string
	Message         []byte
	From            string
	Merges          []string
	Changes         []ExportFileChange
}

// ExportTagRecord describes one `tag` record encoded by [StreamWriter].
type ExportTagRecord struct {
	Name        string
	Mark        uint64
	From        string
	OriginalOID string
	TaggerLine  string
	Message     []byte
}

// StreamWriter encodes fast-export records directly to an [io.Writer] within
// explicit [StreamBounds] without requiring a repository or persistent store.
type StreamWriter struct {
	w          io.Writer
	bounds     StreamBounds
	bytesWrote int64
	cmdsWrote  int64
}

// NewStreamWriter constructs a standalone [StreamWriter] over w with bounds.
func NewStreamWriter(w io.Writer, bounds StreamBounds) (*StreamWriter, error) {
	if w == nil {
		return nil, &InvalidExportRequestError{Field: "Output", Reason: "nil output writer"}
	}
	if err := validateExportBounds(bounds); err != nil {
		return nil, err
	}
	return &StreamWriter{w: w, bounds: bounds}, nil
}

// BytesWritten returns the total byte count written to the underlying writer.
func (sw *StreamWriter) BytesWritten() int64 {
	if sw == nil {
		return 0
	}
	return sw.bytesWrote
}

// CommandsWritten returns the number of top-level records written so far.
func (sw *StreamWriter) CommandsWritten() int64 {
	if sw == nil {
		return 0
	}
	return sw.cmdsWrote
}

func (sw *StreamWriter) checkReady() error {
	if sw == nil || sw.w == nil {
		return &InvalidExportRequestError{Field: "Output", Reason: "nil output writer"}
	}
	return validateExportBounds(sw.bounds)
}

func (sw *StreamWriter) countCmd(name string) error {
	if err := sw.checkReady(); err != nil {
		return err
	}
	if sw.cmdsWrote+1 > sw.bounds.MaxCommands {
		return &InvalidExportRequestError{
			Field:  "Bounds.MaxCommands",
			Value:  name,
			Reason: fmt.Sprintf("export command count exceeds MaxCommands (%d)", sw.bounds.MaxCommands),
		}
	}
	sw.cmdsWrote++
	return nil
}

func (sw *StreamWriter) writeRaw(p []byte) error {
	if sw.bytesWrote+int64(len(p)) > sw.bounds.MaxTotalBytes {
		return &InvalidExportRequestError{
			Field:  "Bounds.MaxTotalBytes",
			Reason: fmt.Sprintf("export output exceeds MaxTotalBytes (%d)", sw.bounds.MaxTotalBytes),
		}
	}
	n, err := sw.w.Write(p)
	sw.bytesWrote += int64(n)
	return err
}

func (sw *StreamWriter) checkDataLen(data []byte) error {
	if err := sw.checkReady(); err != nil {
		return err
	}
	if int64(len(data)) > sw.bounds.MaxDataBytes {
		return &InvalidExportRequestError{
			Field:  "Bounds.MaxDataBytes",
			Reason: fmt.Sprintf("export data payload (%d) exceeds MaxDataBytes (%d)", len(data), sw.bounds.MaxDataBytes),
		}
	}
	return nil
}

// WriteFeature writes `feature <spec>\n`.
func (sw *StreamWriter) WriteFeature(spec string) error {
	if err := sw.checkReady(); err != nil {
		return err
	}
	if strings.ContainsAny(spec, "\x00\r\n") || spec == "" {
		return &InvalidExportRequestError{Field: "feature", Value: spec, Reason: "invalid feature line"}
	}
	if err := sw.countCmd("feature"); err != nil {
		return err
	}
	return sw.writeRaw([]byte("feature " + spec + "\n"))
}

// WriteProgress writes `progress <text>\n`.
func (sw *StreamWriter) WriteProgress(text string) error {
	if err := sw.checkReady(); err != nil {
		return err
	}
	if strings.ContainsAny(text, "\x00\n") {
		return &InvalidExportRequestError{Field: "progress", Reason: "progress contains NUL or LF"}
	}
	if err := sw.countCmd("progress"); err != nil {
		return err
	}
	return sw.writeRaw([]byte("progress " + text + "\n"))
}

// WriteDone writes `done\n`.
func (sw *StreamWriter) WriteDone() error {
	if err := sw.countCmd("done"); err != nil {
		return err
	}
	return sw.writeRaw([]byte("done\n"))
}

// WriteBlob encodes a `blob` record with counted `data` and one trailing LF.
func (sw *StreamWriter) WriteBlob(mark uint64, originalOID string, data []byte) error {
	return sw.WriteBlobStream(mark, originalOID, uint64(len(data)), bytes.NewReader(data))
}

// WriteBlobStream streams a `blob` record of declared byte length size from r
// with counted `data` and one trailing LF without buffering the payload in memory.
func (sw *StreamWriter) WriteBlobStream(mark uint64, originalOID string, size uint64, r io.Reader) error {
	if err := sw.checkReady(); err != nil {
		return err
	}
	if size > 0 && r == nil {
		return &InvalidExportRequestError{Field: "data", Reason: "nil blob stream reader"}
	}
	if size > uint64(math.MaxInt64) || int64(size) > sw.bounds.MaxDataBytes {
		return &InvalidExportRequestError{
			Field:  "Bounds.MaxDataBytes",
			Reason: fmt.Sprintf("export data payload (%d) exceeds MaxDataBytes (%d)", size, sw.bounds.MaxDataBytes),
		}
	}
	var hdr bytes.Buffer
	hdr.WriteString("blob\n")
	if mark > 0 {
		fmt.Fprintf(&hdr, "mark :%d\n", mark)
	}
	if originalOID != "" {
		fmt.Fprintf(&hdr, "original-oid %s\n", originalOID)
	}
	fmt.Fprintf(&hdr, "data %d\n", size)

	totalRecordBytes := int64(hdr.Len()) + int64(size) + 1
	if totalRecordBytes < int64(hdr.Len()) || sw.bytesWrote+totalRecordBytes > sw.bounds.MaxTotalBytes {
		return &InvalidExportRequestError{
			Field:  "Bounds.MaxTotalBytes",
			Reason: fmt.Sprintf("export output exceeds MaxTotalBytes (%d)", sw.bounds.MaxTotalBytes),
		}
	}
	if err := sw.countCmd("blob"); err != nil {
		return err
	}
	if err := sw.writeRaw(hdr.Bytes()); err != nil {
		return err
	}
	if size > 0 {
		var buf [32 * 1024]byte
		var copied uint64
		for {
			n, rErr := r.Read(buf[:])
			if n > 0 {
				if copied+uint64(n) > size {
					return &object.CorruptError{Detail: fmt.Sprintf("blob stream exceeded declared size %d", size)}
				}
				if wErr := sw.writeRaw(buf[:n]); wErr != nil {
					return wErr
				}
				copied += uint64(n)
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				return rErr
			}
		}
		if copied != size {
			return &object.CorruptError{Detail: fmt.Sprintf("blob stream truncated at %d of %d bytes", copied, size)}
		}
	}
	return sw.writeRaw([]byte("\n"))
}

// WriteReset encodes a reference-only `reset <ref>\n` record with optional
// `from <target>\n` and blank line.
func (sw *StreamWriter) WriteReset(ref string, fromTarget string, blankAfter bool) error {
	if err := sw.checkReady(); err != nil {
		return err
	}
	if strings.ContainsAny(ref, "\x00\n ") || ref == "" {
		return &InvalidExportRequestError{Field: "ref", Value: ref, Reason: "invalid reset ref"}
	}
	if err := sw.countCmd("reset"); err != nil {
		return err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "reset %s\n", ref)
	if fromTarget != "" {
		fmt.Fprintf(&buf, "from %s\n", fromTarget)
	}
	if blankAfter {
		buf.WriteByte('\n')
	}
	return sw.writeRaw(buf.Bytes())
}

// WriteCommit encodes a `commit` record using native Git's exact framing:
// optional `reset <ref>\n` for root commits, counted `data` without an extra LF
// after message bytes, `from` + `merge` lines, file change lines, and one LF to
// end the commit.
func (sw *StreamWriter) WriteCommit(rec ExportCommitRecord) error {
	if err := sw.checkDataLen(rec.Message); err != nil {
		return err
	}
	for _, sig := range rec.Signatures {
		if err := sw.checkDataLen(sig.Armor); err != nil {
			return err
		}
	}
	if rec.EmitResetBefore {
		if err := sw.WriteReset(rec.Ref, "", false); err != nil {
			return err
		}
	}
	if err := sw.countCmd("commit"); err != nil {
		return err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "commit %s\n", rec.Ref)
	if rec.Mark > 0 {
		fmt.Fprintf(&buf, "mark :%d\n", rec.Mark)
	}
	if rec.OriginalOID != "" {
		fmt.Fprintf(&buf, "original-oid %s\n", rec.OriginalOID)
	}
	if rec.AuthorLine != "" {
		fmt.Fprintf(&buf, "%s\n", rec.AuthorLine)
	}
	fmt.Fprintf(&buf, "%s\n", rec.CommitterLine)
	for _, sig := range rec.Signatures {
		fmt.Fprintf(&buf, "gpgsig %s %s\ndata %d\n", sig.Algorithm, sig.Format, len(sig.Armor))
		buf.Write(sig.Armor)
		buf.WriteByte('\n')
	}
	if rec.Encoding != "" {
		fmt.Fprintf(&buf, "encoding %s\n", rec.Encoding)
	}
	fmt.Fprintf(&buf, "data %d\n", len(rec.Message))
	buf.Write(rec.Message)
	if rec.From != "" {
		fmt.Fprintf(&buf, "from %s\n", rec.From)
	}
	for _, m := range rec.Merges {
		fmt.Fprintf(&buf, "merge %s\n", m)
	}
	for _, ch := range rec.Changes {
		switch ch.Kind {
		case 'X':
			buf.WriteString("deleteall\n")
		case 'D':
			fmt.Fprintf(&buf, "D %s\n", FormatExportPath(ch.Path))
		case 'C', 'R':
			fmt.Fprintf(&buf, "%c %s %s\n", ch.Kind, FormatExportPath(ch.Source), FormatExportPath(ch.Path))
		case 'M':
			fmt.Fprintf(&buf, "M %06o %s %s\n", uint32(ch.Mode), ch.DataRef, FormatExportPath(ch.Path))
		default:
			return &InvalidExportRequestError{Field: "FileChange.Kind", Reason: fmt.Sprintf("unknown file change kind %q", ch.Kind)}
		}
	}
	buf.WriteByte('\n')
	return sw.writeRaw(buf.Bytes())
}

// WriteTag encodes a `tag` record ending with one LF after its counted `data`.
func (sw *StreamWriter) WriteTag(rec ExportTagRecord) error {
	if err := sw.checkDataLen(rec.Message); err != nil {
		return err
	}
	if err := sw.countCmd("tag"); err != nil {
		return err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "tag %s\n", rec.Name)
	if rec.Mark > 0 {
		fmt.Fprintf(&buf, "mark :%d\n", rec.Mark)
	}
	fmt.Fprintf(&buf, "from %s\n", rec.From)
	if rec.OriginalOID != "" {
		fmt.Fprintf(&buf, "original-oid %s\n", rec.OriginalOID)
	}
	if rec.TaggerLine != "" {
		fmt.Fprintf(&buf, "%s\n", rec.TaggerLine)
	}
	fmt.Fprintf(&buf, "data %d\n", len(rec.Message))
	buf.Write(rec.Message)
	buf.WriteByte('\n')
	return sw.writeRaw(buf.Bytes())
}
