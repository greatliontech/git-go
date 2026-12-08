package patchmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

// QuotedCRAction selects how CRLF line endings produced by MIME transfer
// decoding are handled.
type QuotedCRAction uint8

const (
	// QuotedCRNowarn keeps CRLF without recording a warning (the plain zero value).
	QuotedCRNowarn QuotedCRAction = 0
	// QuotedCRWarn keeps CRLF and records a warning fact (`DefaultMailInfoOptions`).
	QuotedCRWarn QuotedCRAction = 1
	// QuotedCRStrip strips CR before LF on transfer-decoded lines.
	QuotedCRStrip QuotedCRAction = 2
)

// Valid reports whether a is a defined [QuotedCRAction].
func (a QuotedCRAction) Valid() bool {
	return a <= QuotedCRStrip
}

// String returns the canonical action name ("nowarn", "warn", or "strip").
func (a QuotedCRAction) String() string {
	switch a {
	case QuotedCRNowarn:
		return "nowarn"
	case QuotedCRWarn:
		return "warn"
	case QuotedCRStrip:
		return "strip"
	default:
		return fmt.Sprintf("QuotedCRAction(%d)", a)
	}
}

// ParseQuotedCRAction parses a quoted-CR action name ("nowarn", "warn", or "strip").
func ParseQuotedCRAction(raw string) (QuotedCRAction, bool) {
	switch raw {
	case "nowarn":
		return QuotedCRNowarn, true
	case "warn":
		return QuotedCRWarn, true
	case "strip":
		return QuotedCRStrip, true
	default:
		return 0, false
	}
}

// SubjectCleanupMode selects `mailinfo` subject cleanup behavior.
type SubjectCleanupMode uint8

const (
	// SubjectCleanupDefault strips `Re:`, colons, and all leading `[...]` pairs.
	SubjectCleanupDefault SubjectCleanupMode = 0
	// SubjectCleanupKeep (`-k`) preserves the raw subject without cruft stripping.
	SubjectCleanupKeep SubjectCleanupMode = 1
	// SubjectCleanupKeepNonPatch (`-b`) strips only `[...]` pairs containing `PATCH`.
	SubjectCleanupKeepNonPatch SubjectCleanupMode = 2
)

// Valid reports whether m is a defined [SubjectCleanupMode].
func (m SubjectCleanupMode) Valid() bool {
	return m <= SubjectCleanupKeepNonPatch
}

// EncodingConverter recodes bytes from `fromCharset` into `toEncoding` without
// lossy replacement.
type EncodingConverter interface {
	ConvertEncoding(fromCharset, toEncoding string, src []byte) ([]byte, error)
}

// EncodingConverterFunc adapts an ordinary function to [EncodingConverter].
type EncodingConverterFunc func(fromCharset, toEncoding string, src []byte) ([]byte, error)

// ConvertEncoding invokes f(fromCharset, toEncoding, src).
func (f EncodingConverterFunc) ConvertEncoding(fromCharset, toEncoding string, src []byte) ([]byte, error) {
	if f == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "ConvertEncoding",
			Option:    "Converter",
			Reason:    "nil EncodingConverterFunc",
		}
	}
	return f(fromCharset, toEncoding, src)
}

func normalizeCharsetKey(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c == '-' || c == '_' || c == ' ' {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isUTF8Charset(s string) bool {
	k := normalizeCharsetKey(s)
	return k == "utf8"
}

func recodeBytesLossless(ordinal int, fromCharset, toEncoding string, src []byte, custom EncodingConverter) ([]byte, error) {
	if fromCharset == "" || toEncoding == "" {
		return bytes.Clone(src), nil
	}
	if normalizeCharsetKey(fromCharset) == normalizeCharsetKey(toEncoding) {
		if isUTF8Charset(toEncoding) && !utf8.Valid(src) {
			return nil, &EncodingFailureError{
				MessageOrdinal: ordinal,
				Charset:        fromCharset,
				TargetEncoding: toEncoding,
				Reason:         "invalid UTF-8 byte sequence",
			}
		}
		return bytes.Clone(src), nil
	}
	if custom != nil {
		if fn, ok := custom.(EncodingConverterFunc); !ok || fn != nil {
			out, err := custom.ConvertEncoding(fromCharset, toEncoding, src)
			if err == nil {
				return out, nil
			}
			return nil, &EncodingFailureError{
				MessageOrdinal: ordinal,
				Charset:        fromCharset,
				TargetEncoding: toEncoding,
				Reason:         err.Error(),
				Cause:          err,
			}
		}
	}

	// Built-in lossless recoding to/from UTF-8, US-ASCII, ISO-8859-1, UTF-16*, UTF-32*:
	utf8Mid, err := decodeToUTF8Lossless(fromCharset, src)
	if err != nil {
		return nil, &EncodingFailureError{
			MessageOrdinal: ordinal,
			Charset:        fromCharset,
			TargetEncoding: toEncoding,
			Reason:         err.Error(),
			Cause:          err,
		}
	}
	out, err := encodeFromUTF8Lossless(toEncoding, utf8Mid)
	if err != nil {
		return nil, &EncodingFailureError{
			MessageOrdinal: ordinal,
			Charset:        fromCharset,
			TargetEncoding: toEncoding,
			Reason:         err.Error(),
			Cause:          err,
		}
	}
	return out, nil
}

func decodeToUTF8Lossless(charset string, src []byte) ([]byte, error) {
	switch normalizeCharsetKey(charset) {
	case "utf8":
		if !utf8.Valid(src) {
			return nil, fmt.Errorf("invalid UTF-8 sequence")
		}
		return bytes.Clone(src), nil
	case "usascii", "ascii", "ansi_x3.41968", "ansix3.41968":
		for _, b := range src {
			if b >= 0x80 {
				return nil, fmt.Errorf("non-ASCII byte 0x%02x in US-ASCII input", b)
			}
		}
		return bytes.Clone(src), nil
	case "iso88591", "latin1", "l1", "cp819", "ibm819":
		var out bytes.Buffer
		out.Grow(len(src))
		for _, b := range src {
			out.WriteRune(rune(b))
		}
		return out.Bytes(), nil
	case "utf16", "utf16be", "utf16le":
		k := normalizeCharsetKey(charset)
		bigEndian := k != "utf16le"
		data := src
		if k == "utf16" && len(data) >= 2 {
			if data[0] == 0xFE && data[1] == 0xFF {
				bigEndian = true
				data = data[2:]
			} else if data[0] == 0xFF && data[1] == 0xFE {
				bigEndian = false
				data = data[2:]
			}
		}
		if len(data)%2 != 0 {
			return nil, fmt.Errorf("odd byte length %d for %s", len(data), charset)
		}
		u16 := make([]uint16, len(data)/2)
		for i := range u16 {
			if bigEndian {
				u16[i] = binary.BigEndian.Uint16(data[2*i:])
			} else {
				u16[i] = binary.LittleEndian.Uint16(data[2*i:])
			}
		}
		var out bytes.Buffer
		for i := 0; i < len(u16); i++ {
			r := rune(u16[i])
			if utf16.IsSurrogate(r) {
				if r >= 0xDC00 || i+1 >= len(u16) || u16[i+1] < 0xDC00 || u16[i+1] > 0xDFFF {
					return nil, fmt.Errorf("unpaired UTF-16 surrogate 0x%04x", uint16(r))
				}
				r = utf16.DecodeRune(r, rune(u16[i+1]))
				i++
			}
			out.WriteRune(r)
		}
		return out.Bytes(), nil
	case "utf32", "utf32be", "utf32le":
		k := normalizeCharsetKey(charset)
		bigEndian := k != "utf32le"
		data := src
		if k == "utf32" && len(data) >= 4 {
			if data[0] == 0 && data[1] == 0 && data[2] == 0xFE && data[3] == 0xFF {
				bigEndian = true
				data = data[4:]
			} else if data[0] == 0xFF && data[1] == 0xFE && data[2] == 0 && data[3] == 0 {
				bigEndian = false
				data = data[4:]
			}
		}
		if len(data)%4 != 0 {
			return nil, fmt.Errorf("non-multiple-of-4 length %d for %s", len(data), charset)
		}
		var out bytes.Buffer
		for i := 0; i < len(data); i += 4 {
			var v uint32
			if bigEndian {
				v = binary.BigEndian.Uint32(data[i:])
			} else {
				v = binary.LittleEndian.Uint32(data[i:])
			}
			if !utf8.ValidRune(rune(v)) {
				return nil, fmt.Errorf("invalid Unicode scalar 0x%x in %s", v, charset)
			}
			out.WriteRune(rune(v))
		}
		return out.Bytes(), nil
	default:
		return nil, fmt.Errorf("unsupported character encoding %q", charset)
	}
}

func encodeFromUTF8Lossless(target string, utf8Src []byte) ([]byte, error) {
	switch normalizeCharsetKey(target) {
	case "utf8":
		return bytes.Clone(utf8Src), nil
	case "usascii", "ascii":
		for _, b := range utf8Src {
			if b >= 0x80 {
				return nil, fmt.Errorf("code point outside US-ASCII")
			}
		}
		return bytes.Clone(utf8Src), nil
	case "iso88591", "latin1":
		var out bytes.Buffer
		for len(utf8Src) > 0 {
			r, sz := utf8.DecodeRune(utf8Src)
			if r > 0xFF {
				return nil, fmt.Errorf("code point U+%04X outside ISO-8859-1", r)
			}
			out.WriteByte(byte(r))
			utf8Src = utf8Src[sz:]
		}
		return out.Bytes(), nil
	default:
		return nil, fmt.Errorf("unsupported target character encoding %q", target)
	}
}

// MailInfoOptions configures [ParseMailInfo]. Zero values mean literal
// off/`nowarn`/raw options (`OutputEncoding: ""` skips metadata charset
// conversion); use [DefaultMailInfoOptions] for Git's standard defaults.
type MailInfoOptions struct {
	// SubjectCleanup controls how leading prefixes and whitespace are stripped
	// from the extracted subject.
	SubjectCleanup SubjectCleanupMode
	// Scissors enables cut-here scissors-line detection in commit message bodies.
	Scissors bool
	// ScissorsMatcher, when non-nil and Scissors is true, replaces the built-in
	// dashed scissors-line recognizer. It is ignored when Scissors is false, and
	// receives each message-body line with trailing CR/LF removed.
	ScissorsMatcher pattern.Matcher
	// IncludeMessageID appends `Message-ID: <value>` to the extracted body when
	// the mail supplies a Message-ID header.
	IncludeMessageID bool
	// QuotedCR selects how CRLF line endings produced by MIME transfer decoding
	// are reported or stripped.
	QuotedCR QuotedCRAction
	// InBodyHeaders enables recognition of leading in-body From, Subject, and
	// Date override headers.
	InBodyHeaders bool
	// OutputEncoding selects the target encoding for decoded metadata and commit
	// message text; empty string skips charset recoding.
	OutputEncoding string
	// Converter optionally supplies custom lossless charset conversion.
	Converter EncodingConverter
}

// DefaultMailInfoOptions returns standard `mailinfo` defaults (`OutputEncoding:
// "UTF-8"`, `QuotedCR: QuotedCRWarn`, `InBodyHeaders: true`).
func DefaultMailInfoOptions() MailInfoOptions {
	return MailInfoOptions{
		SubjectCleanup: SubjectCleanupDefault,
		QuotedCR:       QuotedCRWarn,
		InBodyHeaders:  true,
		OutputEncoding: "UTF-8",
	}
}

// PatchMail holds the extracted metadata, message body, patch payload, and
// provenance of one decoded patch mail.
type PatchMail struct {
	Ordinal          int
	SourceName       string
	RawMail          []byte
	ConvertedMail    []byte
	AuthorName       string
	AuthorEmail      string
	AuthorDateRaw    string
	Author           object.Identity
	HasAuthorTime    bool
	Subject          string
	Body             []byte
	Patch            []byte
	Info             []byte
	MessageID        string
	OriginalCommit   object.ID
	QuotedCRDetected bool
	Warnings         []string
}

const maxMultipartDepth = 24

type transferEncodingKind uint8

const (
	teNone transferEncodingKind = iota
	teQuotedPrintable
	teBase64
)

type partMeta struct {
	mediaType        string
	boundary         string
	charset          string
	formatFlowed     bool
	delsp            bool
	transferEncoding transferEncodingKind
}

const (
	hdrFrom    = 0
	hdrSubject = 1
	hdrDate    = 2
)

type mailParser struct {
	opts         MailInfoOptions
	ordinal      int
	topHdr       [3][]byte
	hasTopHdr    [3]bool
	inbodyHdr    [3][]byte
	hasInbodyHdr [3]bool
	messageID    string
	hasMessageID bool
	headerStage  bool
	inPatch      bool
	inbodyAccum  bytes.Buffer
	logMessage   bytes.Buffer
	patchBuf     bytes.Buffer
	patchLines   int
	anyQuotedCR  bool
	warnings     []string
}

func validateMailInfoOptions(op, prefix string, opts MailInfoOptions) error {
	if !opts.SubjectCleanup.Valid() {
		return &InvalidMailOptionsError{
			Operation: op,
			Option:    prefix + "SubjectCleanup",
			Reason:    "invalid SubjectCleanupMode",
		}
	}
	if !opts.QuotedCR.Valid() {
		return &InvalidMailOptionsError{
			Operation: op,
			Option:    prefix + "QuotedCR",
			Reason:    "invalid QuotedCRAction",
		}
	}
	if fn, ok := opts.ScissorsMatcher.(pattern.Func); ok && fn == nil {
		return &InvalidMailOptionsError{
			Operation: op,
			Option:    prefix + "ScissorsMatcher",
			Reason:    "nil pattern.Func",
		}
	}
	if fn, ok := opts.Converter.(EncodingConverterFunc); ok && fn == nil {
		return &InvalidMailOptionsError{
			Operation: op,
			Option:    prefix + "Converter",
			Reason:    "nil EncodingConverterFunc",
		}
	}
	return nil
}

// ParseMailInfo extracts metadata, commit message body, and patch bytes from a
// single RFC 2822 mail message.
func ParseMailInfo(ctx context.Context, ordinal int, rawMail []byte, opts MailInfoOptions) (PatchMail, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in ParseMailInfo is misuse")
	}
	if err := validateMailInfoOptions("ParseMailInfo", "", opts); err != nil {
		return PatchMail{}, err
	}
	if err := ctx.Err(); err != nil {
		return PatchMail{}, err
	}

	if ordinal <= 0 {
		ordinal = 1
	}
	targetEnc := opts.OutputEncoding

	trimmedStart := bytes.TrimLeftFunc(rawMail, func(r rune) bool {
		return r < 0x80 && isASCIIWhitespace(byte(r))
	})
	if len(trimmedStart) == 0 {
		return PatchMail{}, &MalformedPatchMailError{
			MessageOrdinal: ordinal,
			Reason:         "empty patch mail",
		}
	}

	origCommit := extractEnvelopeCommitID(trimmedStart)

	hdrBlock, body := splitHeaderBlock(trimmedStart)
	topMIMEHdr := parseRFC2822Headers(hdrBlock)

	p := &mailParser{
		opts:        opts,
		ordinal:     ordinal,
		headerStage: true,
	}

	meta, err := p.applyHeaders(topMIMEHdr, true, targetEnc)
	if err != nil {
		return PatchMail{}, err
	}
	if err := p.processPart(ctx, 0, meta, body, targetEnc); err != nil {
		return PatchMail{}, err
	}
	if err := p.flushInbodyAccum(meta.charset, targetEnc); err != nil {
		return PatchMail{}, err
	}

	var authorName, authorEmail, authorDateRaw, subject string
	var infoBuf bytes.Buffer
	hdrNames := [3]string{"From", "Subject", "Date"}
	for i, hName := range hdrNames {
		var hdrBytes []byte
		switch {
		case p.patchLines > 0 && p.hasInbodyHdr[i]:
			hdrBytes = p.inbodyHdr[i]
		case p.hasTopHdr[i]:
			hdrBytes = p.topHdr[i]
		default:
			continue
		}
		if bytes.IndexByte(hdrBytes, 0) >= 0 {
			return PatchMail{}, &MalformedPatchMailError{
				MessageOrdinal: ordinal,
				Reason:         fmt.Sprintf("header %q contains a NUL byte", hName),
			}
		}
		switch i {
		case hdrSubject:
			s := string(hdrBytes)
			if opts.SubjectCleanup != SubjectCleanupKeep {
				s = cleanupSubject(s, opts.SubjectCleanup == SubjectCleanupKeepNonPatch)
				s = cleanupASCIISpace(s)
			}
			subject = s
			for _, ln := range strings.Split(s, "\n") {
				_, _ = fmt.Fprintf(&infoBuf, "Subject: %s\n", ln)
			}
		case hdrFrom:
			cleaned := cleanupASCIISpace(string(hdrBytes))
			authorName, authorEmail = parseMailFrom(cleaned)
			_, _ = fmt.Fprintf(&infoBuf, "Author: %s\nEmail: %s\n", authorName, authorEmail)
		case hdrDate:
			authorDateRaw = cleanupASCIISpace(string(hdrBytes))
			_, _ = fmt.Fprintf(&infoBuf, "Date: %s\n", authorDateRaw)
		}
	}
	_ = infoBuf.WriteByte('\n')

	authorIdent := object.Identity{
		Name:  authorName,
		Email: authorEmail,
	}
	hasTime := false
	if authorDateRaw != "" {
		if rt, dErr := gitdate.ParseDate(authorDateRaw, time.Unix(0, 0).UTC()); dErr == nil {
			authorIdent.When = rt
			hasTime = true
		}
	}

	return PatchMail{
		Ordinal:          ordinal,
		RawMail:          bytes.Clone(rawMail),
		AuthorName:       authorName,
		AuthorEmail:      authorEmail,
		AuthorDateRaw:    authorDateRaw,
		Author:           authorIdent,
		HasAuthorTime:    hasTime,
		Subject:          subject,
		Body:             bytes.Clone(p.logMessage.Bytes()),
		Patch:            bytes.Clone(p.patchBuf.Bytes()),
		Info:             bytes.Clone(infoBuf.Bytes()),
		MessageID:        p.messageID,
		OriginalCommit:   origCommit,
		QuotedCRDetected: p.anyQuotedCR,
		Warnings:         p.warnings,
	}, nil
}

func extractEnvelopeCommitID(data []byte) object.ID {
	firstLine := data
	if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
		firstLine = data[:nl]
	}
	if !bytes.HasPrefix(firstLine, []byte("From ")) && !bytes.HasPrefix(firstLine, []byte(">From ")) {
		return object.ID{}
	}
	fields := strings.Fields(string(firstLine))
	if len(fields) < 2 {
		return object.ID{}
	}
	id, err := parseAnyFormatHexID(fields[1])
	if err != nil || id.IsNull() {
		return object.ID{}
	}
	return id
}

func parseAnyFormatHexID(hexStr string) (object.ID, error) {
	switch len(hexStr) {
	case object.SHA1.HexSize():
		return object.ParseID(object.SHA1, hexStr)
	case object.SHA256.HexSize():
		return object.ParseID(object.SHA256, hexStr)
	default:
		return object.ID{}, fmt.Errorf("not a full hex ID")
	}
}

func isHeaderFieldLine(line []byte) bool {
	colon := bytes.IndexByte(line, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		ch := line[i]
		if ch < 33 || ch > 126 {
			return false
		}
	}
	return true
}

func splitHeaderBlock(data []byte) (hdrBlock, body []byte) {
	var hdr bytes.Buffer
	haveField := false
	pos := 0
	for pos < len(data) {
		lineStart := pos
		nl := bytes.IndexByte(data[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = data[pos:]
			pos = len(data)
		} else {
			line = data[pos : pos+nl]
			pos += nl + 1
		}
		trimmedRight := bytes.TrimRight(line, " \t\r")
		if len(trimmedRight) == 0 {
			return hdr.Bytes(), data[pos:]
		}
		if !haveField && (bytes.HasPrefix(line, []byte("From ")) || bytes.HasPrefix(line, []byte(">From "))) {
			continue
		}
		if haveField && (line[0] == ' ' || line[0] == '\t') {
			hdr.Write(bytes.TrimSuffix(line, []byte("\r")))
			hdr.WriteByte('\n')
			continue
		}
		if isHeaderFieldLine(line) {
			haveField = true
			hdr.Write(bytes.TrimSuffix(line, []byte("\r")))
			hdr.WriteByte('\n')
			continue
		}
		return hdr.Bytes(), data[lineStart:]
	}
	return hdr.Bytes(), nil
}

// parseRFC2822Headers parses and unfolds an RFC 2822 Section 3.6.8 header block
// allowing full RFC 2822 ftext field names (bytes 33..57 and 59..126) while
// preserving raw value bytes for downstream RFC 2047 and charset decoding.
func parseRFC2822Headers(hdrBlock []byte) textproto.MIMEHeader {
	hdr := make(textproto.MIMEHeader)
	var curKey string
	var curVal bytes.Buffer
	flush := func() {
		if curKey != "" {
			hdr.Add(curKey, curVal.String())
			curKey = ""
			curVal.Reset()
		}
	}

	for pos := 0; pos < len(hdrBlock); {
		nl := bytes.IndexByte(hdrBlock[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = hdrBlock[pos:]
			pos = len(hdrBlock)
		} else {
			line = hdrBlock[pos : pos+nl]
			pos += nl + 1
		}
		line = bytes.TrimRight(line, " \t\r")
		if len(line) == 0 {
			continue
		}
		if curKey != "" && (line[0] == ' ' || line[0] == '\t') {
			cont := bytes.TrimLeft(line, " \t")
			if curVal.Len() > 0 && len(cont) > 0 {
				curVal.WriteByte(' ')
			}
			curVal.Write(cont)
			continue
		}
		flush()
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		curKey = textproto.CanonicalMIMEHeaderKey(string(line[:colon]))
		val := bytes.TrimLeft(line[colon+1:], " \t")
		curVal.Write(val)
	}
	flush()
	return hdr
}

func parseContentType(raw string) (mediaType string, params map[string]string) {
	if mt, p, err := mime.ParseMediaType(raw); err == nil {
		return mt, p
	}
	params = make(map[string]string)
	segments := strings.Split(raw, ";")
	if len(segments) > 0 {
		mediaType = strings.ToLower(strings.TrimSpace(segments[0]))
	}
	for _, seg := range segments[1:] {
		k, v, ok := strings.Cut(seg, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			params[k] = v
		}
	}
	return mediaType, params
}

func (p *mailParser) applyHeaders(hdr textproto.MIMEHeader, isTopLevel bool, targetEnc string) (partMeta, error) {
	var meta partMeta

	if cts := hdr.Values("Content-Type"); len(cts) > 0 {
		decoded, err := p.decodeHeaderBytes([]byte(cts[len(cts)-1]), "", targetEnc)
		if err != nil {
			return partMeta{}, err
		}
		mt, params := parseContentType(string(decoded))
		meta.mediaType = mt
		meta.boundary = params["boundary"]
		meta.charset = params["charset"]
		meta.formatFlowed = strings.EqualFold(params["format"], "flowed")
		meta.delsp = strings.EqualFold(params["delsp"], "yes")
	}

	if ctes := hdr.Values("Content-Transfer-Encoding"); len(ctes) > 0 {
		decoded, err := p.decodeHeaderBytes([]byte(ctes[len(ctes)-1]), "", targetEnc)
		if err != nil {
			return partMeta{}, err
		}
		switch strings.ToLower(strings.TrimSpace(string(decoded))) {
		case "base64":
			meta.transferEncoding = teBase64
		case "quoted-printable":
			meta.transferEncoding = teQuotedPrintable
		default:
			meta.transferEncoding = teNone
		}
	}

	keys := [3]string{"From", "Subject", "Date"}
	for i, key := range keys {
		vals := hdr.Values(key)
		if len(vals) == 0 {
			continue
		}
		if !isTopLevel && p.hasTopHdr[i] {
			continue
		}
		decoded, err := p.decodeHeaderBytes([]byte(vals[len(vals)-1]), meta.charset, targetEnc)
		if err != nil {
			return partMeta{}, err
		}
		p.topHdr[i] = decoded
		p.hasTopHdr[i] = true
	}

	if isTopLevel && !p.hasMessageID {
		if mids := hdr.Values("Message-Id"); len(mids) > 0 {
			decoded, err := p.decodeHeaderBytes([]byte(mids[0]), meta.charset, targetEnc)
			if err != nil {
				return partMeta{}, err
			}
			p.messageID = string(decoded)
			p.hasMessageID = true
		}
	}

	return meta, nil
}

func hasNonASCIIBytes(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return true
		}
	}
	return false
}

func isLinearWhitespace(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return false
		}
	}
	return true
}

func isValidRFC2047Charset(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c <= 0x20 || c >= 0x7f || c == '?' || c == '=' {
			return false
		}
	}
	return true
}

func isValidRFC2047Payload(b []byte) bool {
	for _, c := range b {
		if c <= 0x20 || c >= 0x7f || c == '?' {
			return false
		}
	}
	return true
}

func stripRFC2231Language(charset string) (string, bool) {
	if star := strings.IndexByte(charset, '*'); star >= 0 {
		charset = charset[:star]
	}
	return charset, charset != ""
}

func decodeBase64Payload(ordinal int, raw []byte) ([]byte, error) {
	cleaned := make([]byte, 0, len(raw))
	for _, b := range raw {
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		cleaned = append(cleaned, b)
	}
	enc := base64.StdEncoding
	if len(cleaned)%4 != 0 && bytes.IndexByte(cleaned, '=') < 0 {
		enc = base64.RawStdEncoding
	}
	out := make([]byte, enc.DecodedLen(len(cleaned)))
	n, err := enc.Decode(out, cleaned)
	if err != nil {
		return nil, &MalformedPatchMailError{
			MessageOrdinal: ordinal,
			Reason:         fmt.Sprintf("invalid base64 payload: %v", err),
			Cause:          err,
		}
	}
	return out[:n], nil
}

func isASCIIHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func decodeQWordPayload(ordinal int, payload []byte) ([]byte, error) {
	// RFC 2047 Section 4.2 requires every '=' in a Q-encoded word to be followed
	// by two hexadecimal digits (unlike RFC 2045 body QP lenient recovery).
	for i := 0; i < len(payload); i++ {
		if payload[i] == '=' {
			if i+2 >= len(payload) || !isASCIIHexDigit(payload[i+1]) || !isASCIIHexDigit(payload[i+2]) {
				return nil, &MalformedPatchMailError{
					MessageOrdinal: ordinal,
					Reason:         "invalid hex escape in RFC 2047 Q-encoded word",
				}
			}
			i += 2
		}
	}
	// RFC 2047 Q-encoding maps '_' to 0x20 while keeping '=5F' as '_'.
	// Rewriting '_' to '=20' before quotedprintable.NewReader preserves
	// trailing encoded spaces instead of letting RFC 2045 QP strip them.
	escaped := bytes.ReplaceAll(payload, []byte("_"), []byte("=20"))
	out, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(escaped)))
	if err != nil {
		return nil, &MalformedPatchMailError{
			MessageOrdinal: ordinal,
			Reason:         fmt.Sprintf("invalid RFC 2047 Q-encoded word: %v", err),
			Cause:          err,
		}
	}
	return out, nil
}

func (p *mailParser) decodeHeaderBytes(in []byte, fallbackCharset, targetEnc string) ([]byte, error) {
	recodeRaw := func(seg []byte) ([]byte, error) {
		if targetEnc != "" && fallbackCharset != "" && hasNonASCIIBytes(seg) {
			return recodeBytesLossless(p.ordinal, fallbackCharset, targetEnc, seg, p.opts.Converter)
		}
		return seg, nil
	}

	if !bytes.Contains(in, []byte("=?")) {
		out, err := recodeRaw(in)
		if err != nil {
			return nil, err
		}
		return bytes.Clone(out), nil
	}

	var out bytes.Buffer
	prevWasWord := false
	cur := in
	for len(cur) > 0 {
		start := bytes.Index(cur, []byte("=?"))
		if start < 0 {
			rec, err := recodeRaw(cur)
			if err != nil {
				return nil, err
			}
			out.Write(rec)
			break
		}

		// Parse candidate `=?<charset[*lang]>?<B|Q>?<payload>?=`:
		rest := cur[start+2:]
		q1 := bytes.IndexByte(rest, '?')
		if q1 <= 0 || q1+2 >= len(rest) || rest[q1+2] != '?' || !isValidRFC2047Charset(rest[:q1]) {
			rec, err := recodeRaw(cur[:start+2])
			if err != nil {
				return nil, err
			}
			out.Write(rec)
			prevWasWord = false
			cur = cur[start+2:]
			continue
		}
		charset, okCharset := stripRFC2231Language(string(rest[:q1]))
		method := rest[q1+1]
		afterMethod := rest[q1+3:]
		endIdx := bytes.Index(afterMethod, []byte("?="))
		if !okCharset || endIdx < 0 ||
			(method != 'b' && method != 'B' && method != 'q' && method != 'Q') ||
			!isValidRFC2047Payload(afterMethod[:endIdx]) {
			rec, err := recodeRaw(cur[:start+2])
			if err != nil {
				return nil, err
			}
			out.Write(rec)
			prevWasWord = false
			cur = cur[start+2:]
			continue
		}

		// RFC 2047 Section 6.2: linear whitespace between adjacent encoded-words is elided.
		if start > 0 {
			prefix := cur[:start]
			if !prevWasWord || !isLinearWhitespace(prefix) {
				rec, err := recodeRaw(prefix)
				if err != nil {
					return nil, err
				}
				out.Write(rec)
			}
		}

		payload := afterMethod[:endIdx]
		var rawSeg []byte
		var decErr error
		if method == 'b' || method == 'B' {
			rawSeg, decErr = decodeBase64Payload(p.ordinal, payload)
		} else {
			rawSeg, decErr = decodeQWordPayload(p.ordinal, payload)
		}
		if decErr != nil {
			return nil, decErr
		}
		if targetEnc != "" {
			rawSeg, decErr = recodeBytesLossless(p.ordinal, charset, targetEnc, rawSeg, p.opts.Converter)
			if decErr != nil {
				return nil, decErr
			}
		}
		out.Write(rawSeg)
		prevWasWord = true
		cur = afterMethod[endIdx+2:]
	}

	return out.Bytes(), nil
}

type multipartSection struct {
	header textproto.MIMEHeader
	body   []byte
}

// splitMultipartSections parses RFC 2046 Section 5.1.1 multipart framing over
// in-memory bytes without pulling stdlib mime/multipart (and its path/filepath
// dependency) into this pure package.
func splitMultipartSections(ordinal int, rawBody []byte, boundary string) ([]multipartSection, error) {
	dashBoundary := []byte("--" + boundary)
	var sections []multipartSection

	inPart := false
	closed := false
	partStart := 0

	for pos := 0; pos < len(rawBody); {
		lineStart := pos
		nl := bytes.IndexByte(rawBody[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = rawBody[pos:]
			pos = len(rawBody)
		} else {
			line = rawBody[pos : pos+nl]
			pos += nl + 1
		}
		trimmed := bytes.TrimRight(line, " \t\r")
		if !bytes.HasPrefix(trimmed, dashBoundary) {
			continue
		}
		rest := trimmed[len(dashBoundary):]
		isClose := false
		switch {
		case len(rest) == 0:
		case len(rest) == 2 && rest[0] == '-' && rest[1] == '-':
			isClose = true
		default:
			continue
		}

		if inPart {
			partEnd := lineStart
			// RFC 2046 Section 5.1.1: the single CRLF/LF preceding a boundary belongs to the delimiter.
			if partEnd > partStart && rawBody[partEnd-1] == '\n' {
				partEnd--
				if partEnd > partStart && rawBody[partEnd-1] == '\r' {
					partEnd--
				}
			}
			secRaw := rawBody[partStart:partEnd]
			hdrBlock, secBody := splitHeaderBlock(secRaw)
			hdr := parseRFC2822Headers(hdrBlock)
			sections = append(sections, multipartSection{header: hdr, body: secBody})
		}

		if isClose {
			closed = true
			break
		}
		inPart = true
		partStart = pos
	}

	if inPart && !closed {
		return nil, &MalformedPatchMailError{
			MessageOrdinal: ordinal,
			Reason:         "unterminated MIME multipart section",
		}
	}
	return sections, nil
}

func (p *mailParser) processPart(ctx context.Context, depth int, meta partMeta, rawBody []byte, targetEnc string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.HasPrefix(meta.mediaType, "multipart/") && meta.boundary != "" {
		if depth >= maxMultipartDepth {
			return &MalformedPatchMailError{
				MessageOrdinal: p.ordinal,
				Reason:         "too many nested MIME boundaries",
			}
		}
		sections, err := splitMultipartSections(p.ordinal, rawBody, meta.boundary)
		if err != nil {
			return err
		}
		for _, sec := range sections {
			if err := ctx.Err(); err != nil {
				return err
			}
			childMeta, hErr := p.applyHeaders(sec.header, false, targetEnc)
			if hErr != nil {
				return hErr
			}
			if err := p.processPart(ctx, depth+1, childMeta, sec.body, targetEnc); err != nil {
				return err
			}
		}
		return nil
	}

	decoded := rawBody
	switch meta.transferEncoding {
	case teBase64:
		var err error
		decoded, err = decodeBase64Payload(p.ordinal, rawBody)
		if err != nil {
			return err
		}
	case teQuotedPrintable:
		var err error
		decoded, err = io.ReadAll(quotedprintable.NewReader(bytes.NewReader(rawBody)))
		if err != nil {
			return &MalformedPatchMailError{
				MessageOrdinal: p.ordinal,
				Reason:         fmt.Sprintf("invalid quoted-printable payload: %v", err),
				Cause:          err,
			}
		}
	}

	return p.processLeafBody(ctx, meta, decoded, targetEnc)
}

func (p *mailParser) processLeafBody(ctx context.Context, meta partMeta, data []byte, targetEnc string) error {
	var flowedBuf bytes.Buffer
	var flowedEOL []byte
	partQuotedCR := false

	flushFlowed := func() error {
		if flowedBuf.Len() == 0 {
			return nil
		}
		emitted := make([]byte, 0, flowedBuf.Len()+len(flowedEOL))
		emitted = append(emitted, flowedBuf.Bytes()...)
		emitted = append(emitted, flowedEOL...)
		flowedBuf.Reset()
		flowedEOL = nil
		return p.processLine(emitted, meta.charset, targetEnc)
	}

	for pos := 0; pos < len(data); {
		if err := ctx.Err(); err != nil {
			return err
		}
		var line []byte
		if nl := bytes.IndexByte(data[pos:], '\n'); nl < 0 {
			line = data[pos:]
			pos = len(data)
		} else {
			line = data[pos : pos+nl+1]
			pos += nl + 1
		}

		if meta.transferEncoding != teNone && len(line) >= 2 && line[len(line)-2] == '\r' && line[len(line)-1] == '\n' {
			partQuotedCR = true
			if p.opts.QuotedCR == QuotedCRStrip {
				stripped := make([]byte, len(line)-1)
				copy(stripped, line[:len(line)-2])
				stripped[len(stripped)-1] = '\n'
				line = stripped
			}
		}

		if !meta.formatFlowed {
			if err := p.processLine(line, meta.charset, targetEnc); err != nil {
				return err
			}
			continue
		}

		// RFC 3676 format=flowed unfolding preserving actual line endings.
		var eol []byte
		content := line
		if bytes.HasSuffix(content, []byte("\r\n")) {
			eol = []byte("\r\n")
			content = content[:len(content)-2]
		} else if bytes.HasSuffix(content, []byte("\n")) {
			eol = []byte("\n")
			content = content[:len(content)-1]
		}
		if bytes.Equal(content, []byte("-- ")) {
			if err := flushFlowed(); err != nil {
				return err
			}
			if err := p.processLine(line, meta.charset, targetEnc); err != nil {
				return err
			}
			continue
		}
		if len(content) > 0 && content[0] == ' ' {
			content = content[1:]
		}
		if len(content) > 0 && content[len(content)-1] == ' ' {
			if meta.delsp {
				content = content[:len(content)-1]
			}
			flowedBuf.Write(content)
			flowedEOL = eol
			continue
		}
		emitted := make([]byte, 0, flowedBuf.Len()+len(content)+len(eol))
		emitted = append(emitted, flowedBuf.Bytes()...)
		emitted = append(emitted, content...)
		emitted = append(emitted, eol...)
		flowedBuf.Reset()
		flowedEOL = nil
		if err := p.processLine(emitted, meta.charset, targetEnc); err != nil {
			return err
		}
	}

	if err := flushFlowed(); err != nil {
		return err
	}
	if err := p.flushInbodyAccum(meta.charset, targetEnc); err != nil {
		return err
	}
	if partQuotedCR {
		p.anyQuotedCR = true
		if p.opts.QuotedCR == QuotedCRWarn {
			p.warnings = append(p.warnings, "quoted CRLF detected")
		}
	}
	return nil
}

func (p *mailParser) processLine(line []byte, partCharset, targetEnc string) error {
	if p.inPatch {
		p.patchBuf.Write(line)
		p.patchLines++
		return nil
	}

	if p.headerStage {
		if isBlankLine(line) {
			if p.inbodyAccum.Len() > 0 {
				if err := p.flushInbodyAccum(partCharset, targetEnc); err != nil {
					return err
				}
				p.headerStage = false
			}
			return nil
		}
		if p.opts.InBodyHeaders {
			keepHdr, err := p.checkInbodyHeader(line, partCharset, targetEnc)
			if err != nil {
				return err
			}
			p.headerStage = keepHdr
			if p.headerStage {
				return nil
			}
		} else {
			p.headerStage = false
		}
	}

	if p.opts.Scissors && p.matchesScissors(line) {
		p.applyScissorsCut()
		return nil
	}
	if isPatchBreakLine(line) {
		p.enterPatchStage(line)
		return nil
	}

	msgLine := line
	if targetEnc != "" && partCharset != "" {
		recoded, err := recodeBytesLossless(p.ordinal, partCharset, targetEnc, line, p.opts.Converter)
		if err != nil {
			return err
		}
		msgLine = recoded
		if !bytes.Equal(msgLine, line) {
			if p.opts.Scissors && p.matchesScissors(msgLine) {
				p.applyScissorsCut()
				return nil
			}
			if isPatchBreakLine(msgLine) {
				p.enterPatchStage(msgLine)
				return nil
			}
		}
	}

	p.logMessage.Write(msgLine)
	return nil
}

func (p *mailParser) applyScissorsCut() {
	p.logMessage.Reset()
	p.inbodyAccum.Reset()
	p.inbodyHdr = [3][]byte{}
	p.hasInbodyHdr = [3]bool{}
	p.headerStage = true
}

func (p *mailParser) enterPatchStage(line []byte) {
	if p.opts.IncludeMessageID && p.hasMessageID {
		if p.logMessage.Len() > 0 && p.logMessage.Bytes()[p.logMessage.Len()-1] != '\n' {
			_ = p.logMessage.WriteByte('\n')
		}
		_, _ = fmt.Fprintf(&p.logMessage, "Message-ID: %s\n", p.messageID)
	}
	p.inPatch = true
	p.patchBuf.Write(line)
	p.patchLines++
}

func isBlankLine(line []byte) bool {
	return len(line) == 0 ||
		(len(line) == 1 && line[0] == '\n') ||
		(len(line) == 2 && line[0] == '\r' && line[1] == '\n')
}

func (p *mailParser) matchesScissors(line []byte) bool {
	trimmedEOL := string(bytes.TrimRight(line, "\r\n"))
	if p.opts.ScissorsMatcher != nil {
		return p.opts.ScissorsMatcher.Match(trimmedEOL)
	}
	return isScissorsLine(trimmedEOL)
}

func isScissorsLine(line string) bool {
	trimmed := strings.Trim(line, " \t\r\n\v\f")
	if trimmed == "" {
		return false
	}
	scissorsCount := 0
	dashCount := 0
	perfRunes := 0
	nonSpaceRunes := 0

	for i := 0; i < len(trimmed); {
		if i+1 < len(trimmed) {
			pair := trimmed[i : i+2]
			if pair == ">8" || pair == "8<" || pair == ">%" || pair == "%<" {
				scissorsCount++
				perfRunes += 2
				nonSpaceRunes += 2
				i += 2
				continue
			}
		}
		r, sz := utf8.DecodeRuneInString(trimmed[i:])
		i += sz
		if r < 0x80 && isASCIIWhitespace(byte(r)) {
			continue
		}
		nonSpaceRunes++
		switch r {
		case '-':
			dashCount++
			perfRunes++
		case '✂':
			scissorsCount++
			perfRunes++
		}
	}
	return scissorsCount > 0 && dashCount >= 4 && perfRunes*5 >= nonSpaceRunes*2
}

func isFormatPatchEnvelopeLine(line []byte) bool {
	const suffix = " Mon Sep 17 00:00:00 2001"
	trimmed := bytes.TrimRight(line, "\r\n")
	rest, ok := bytes.CutPrefix(trimmed, []byte("From "))
	if !ok {
		return false
	}
	if !bytes.HasSuffix(rest, []byte(suffix)) {
		return false
	}
	hexPart := rest[:len(rest)-len(suffix)]
	if len(hexPart) != object.SHA1.HexSize() && len(hexPart) != object.SHA256.HexSize() {
		return false
	}
	for _, c := range hexPart {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func matchInbodyHeaderSlot(line []byte) (slot int, value []byte, ok bool) {
	names := [3]string{"From", "Subject", "Date"}
	for i, name := range names {
		if len(line) > len(name) && line[len(name)] == ':' && strings.EqualFold(string(line[:len(name)]), name) {
			val := bytes.TrimLeftFunc(line[len(name)+1:], func(r rune) bool {
				return r < 0x80 && isASCIIWhitespace(byte(r))
			})
			return i, val, true
		}
	}
	return -1, nil, false
}

func (p *mailParser) flushInbodyAccum(partCharset, targetEnc string) error {
	if p.inbodyAccum.Len() == 0 {
		return nil
	}
	raw := bytes.TrimRightFunc(p.inbodyAccum.Bytes(), func(r rune) bool {
		return r < 0x80 && isASCIIWhitespace(byte(r))
	})
	p.inbodyAccum.Reset()

	slot, val, ok := matchInbodyHeaderSlot(raw)
	if !ok {
		return nil
	}
	decoded, err := p.decodeHeaderBytes(val, partCharset, targetEnc)
	if err != nil {
		return err
	}
	p.inbodyHdr[slot] = decoded
	p.hasInbodyHdr[slot] = true
	return nil
}

func (p *mailParser) checkInbodyHeader(line []byte, partCharset, targetEnc string) (bool, error) {
	if p.inbodyAccum.Len() > 0 && len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
		if p.opts.Scissors && p.matchesScissors(line) {
			return false, p.flushInbodyAccum(partCharset, targetEnc)
		}
		prev := bytes.TrimRight(p.inbodyAccum.Bytes(), "\r\n")
		p.inbodyAccum.Reset()
		p.inbodyAccum.Write(prev)
		p.inbodyAccum.WriteByte(' ')
		p.inbodyAccum.Write(bytes.TrimLeft(line, " \t"))
		return true, nil
	}
	if err := p.flushInbodyAccum(partCharset, targetEnc); err != nil {
		return false, err
	}
	if len(line) > 5 && bytes.HasPrefix(line, []byte(">From")) && isASCIIWhitespace(line[5]) {
		return isFormatPatchEnvelopeLine(line[1:]), nil
	}
	if len(line) > 7 && bytes.HasPrefix(line, []byte("[PATCH]")) && isASCIIWhitespace(line[7]) {
		trimmed := bytes.TrimRightFunc(line, func(r rune) bool {
			return r < 0x80 && isASCIIWhitespace(byte(r))
		})
		decoded, err := p.decodeHeaderBytes(trimmed, partCharset, targetEnc)
		if err != nil {
			return false, err
		}
		p.inbodyHdr[hdrSubject] = decoded
		p.hasInbodyHdr[hdrSubject] = true
		return true, nil
	}
	if slot, _, ok := matchInbodyHeaderSlot(line); ok && !p.hasInbodyHdr[slot] {
		p.inbodyAccum.Write(line)
		return true, nil
	}
	return false, nil
}

func isPatchBreakLine(line []byte) bool {
	if bytes.HasPrefix(line, []byte("diff -")) || bytes.HasPrefix(line, []byte("Index: ")) {
		return true
	}
	rest, ok := bytes.CutPrefix(line, []byte("---"))
	if !ok {
		return false
	}
	if len(rest) == 0 {
		return true
	}
	if len(rest) >= 2 && rest[0] == ' ' && !isASCIIWhitespace(rest[1]) {
		return true
	}
	for _, b := range rest {
		if !isASCIIWhitespace(b) {
			return false
		}
	}
	return true
}

func cleanupASCIISpace(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	inSpace := false
	for i := 0; i < len(s); i++ {
		if isASCIIWhitespace(s[i]) {
			if !inSpace {
				out.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		out.WriteByte(s[i])
	}
	return out.String()
}

func cleanupSubject(s string, keepNonPatch bool) string {
	const asciiWS = " \t\r\n\v\f"
	var kept strings.Builder
	keptEndsWithSpace := false
	strippedSep := false
	rest := s

	finish := func() string {
		if kept.Len() > 0 && len(rest) > 0 && !keptEndsWithSpace && strippedSep {
			kept.WriteByte(' ')
		}
		kept.WriteString(rest)
		return strings.Trim(kept.String(), asciiWS)
	}

	for len(rest) > 0 {
		ch := rest[0]
		if isASCIIWhitespace(ch) {
			if kept.Len() > 0 {
				strippedSep = true
			}
			rest = rest[1:]
			continue
		}
		switch ch {
		case ':':
			rest = rest[1:]
		case 'r', 'R':
			if len(rest) >= 3 && (rest[1] == 'e' || rest[1] == 'E') && rest[2] == ':' {
				rest = rest[3:]
				continue
			}
			return finish()
		case '[':
			ket := strings.IndexByte(rest, ']')
			if ket < 0 {
				return finish()
			}
			tag := rest[:ket+1]
			rest = rest[ket+1:]
			if !keepNonPatch || strings.Contains(tag, "PATCH") {
				continue
			}
			if kept.Len() > 0 && !keptEndsWithSpace && strippedSep {
				kept.WriteByte(' ')
			}
			kept.WriteString(tag)
			keptEndsWithSpace = false
			strippedSep = false
			if len(rest) > 0 && isASCIIWhitespace(rest[0]) {
				kept.WriteByte(' ')
				keptEndsWithSpace = true
				rest = rest[1:]
			}
		default:
			return finish()
		}
	}
	return strings.Trim(kept.String(), asciiWS)
}

func sanitizeAuthorName(name, email string) string {
	name = strings.TrimSpace(cleanupASCIISpace(name))
	if name == "" || strings.ContainsAny(name, "@<>") {
		return email
	}
	return name
}

func unquoteDisplayName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var b strings.Builder
		inner := s[1 : len(s)-1]
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				i++
			}
			b.WriteByte(inner[i])
		}
		return b.String()
	}
	if len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func parseMailFrom(from string) (name, email string) {
	trimmed := strings.TrimSpace(from)
	if trimmed == "" {
		return "", ""
	}
	// mail.ParseAddress runs an internal RFC 2047 WordDecoder; skip it when the
	// already-decoded header value contains a literal "=?" so encoded markers are
	// never decoded twice.
	if !strings.Contains(trimmed, "=?") {
		if addr, err := mail.ParseAddress(trimmed); err == nil {
			return sanitizeAuthorName(addr.Name, addr.Address), addr.Address
		}
	}

	// Fallback for non-strict display names (such as unquoted dots) or local-only `<user>` addresses.
	if bra := strings.LastIndexByte(trimmed, '<'); bra >= 0 {
		if relKet := strings.IndexByte(trimmed[bra+1:], '>'); relKet >= 0 {
			ket := bra + 1 + relKet
			email = strings.TrimSpace(trimmed[bra+1 : ket])
			before := strings.TrimSpace(trimmed[:bra])
			after := strings.TrimSpace(trimmed[ket+1:])
			rawName := before
			if rawName == "" {
				rawName = after
			} else if after != "" {
				rawName = before + " " + after
			}
			rawName = unquoteDisplayName(rawName)
			return sanitizeAuthorName(rawName, email), email
		}
	}

	fields := strings.Fields(trimmed)
	for i, field := range fields {
		if strings.ContainsRune(field, '@') {
			email = strings.Trim(field, "<>")
			var rest []string
			rest = append(rest, fields[:i]...)
			rest = append(rest, fields[i+1:]...)
			rawName := unquoteDisplayName(strings.Join(rest, " "))
			return sanitizeAuthorName(rawName, email), email
		}
	}

	return "", ""
}

// MailboxSource supplies one ordered input source to [ReadMails].
type MailboxSource struct {
	Name    string
	Kind    SourceKind
	Data    []byte
	Stream  io.Reader
	Maildir MaildirReader
}

// ReadMailsRequest configures [ReadMails] across `mbox`, `mboxrd`, Maildir,
// `stgit`, `stgit-series`, and `hg` inputs.
type ReadMailsRequest struct {
	Format         MailFormat
	Sources        []MailboxSource
	Split          SplitOptions
	MailInfo       MailInfoOptions
	SeriesReader   SeriesSourceReader
	FallbackStream io.Reader
}

// DefaultReadMailsRequest returns [ReadMailsRequest] initialized with
// [FormatAuto], [DefaultSplitOptions], and [DefaultMailInfoOptions].
func DefaultReadMailsRequest(sources ...MailboxSource) ReadMailsRequest {
	return ReadMailsRequest{
		Format:   FormatAuto,
		Sources:  sources,
		Split:    DefaultSplitOptions(),
		MailInfo: DefaultMailInfoOptions(),
	}
}

// ReadMails detects or applies the requested [MailFormat], splits/converts all
// supplied sources in order, and decodes each resulting mail via
// [ParseMailInfo].
func ReadMails(ctx context.Context, req ReadMailsRequest) ([]PatchMail, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in ReadMails is misuse")
	}
	if !req.Format.Valid() {
		return nil, &InvalidMailOptionsError{
			Operation: "ReadMails",
			Option:    "Format",
			Reason:    "invalid MailFormat",
		}
	}
	if err := validateMailInfoOptions("ReadMails", "MailInfo.", req.MailInfo); err != nil {
		return nil, err
	}
	if fn, ok := req.SeriesReader.(SeriesSourceReaderFunc); ok && fn == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "ReadMails",
			Option:    "SeriesReader",
			Reason:    "nil SeriesSourceReaderFunc",
		}
	}
	for i, src := range req.Sources {
		if !src.Kind.Valid() {
			return nil, &InvalidMailOptionsError{
				Operation: "ReadMails",
				Option:    fmt.Sprintf("Sources[%d].Kind", i),
				Reason:    "invalid SourceKind",
			}
		}
		if src.Kind == SourceDirectory {
			if src.Maildir == nil {
				return nil, &InvalidMailOptionsError{
					Operation: "ReadMails",
					Option:    fmt.Sprintf("Sources[%d].Maildir", i),
					Reason:    "MaildirReader is required when Kind == SourceDirectory",
				}
			}
			switch req.Format {
			case FormatStGit:
				return nil, &InvalidMailOptionsError{
					Operation: "ReadMails",
					Option:    "Format",
					Reason:    "stgit format does not accept directory sources",
				}
			case FormatHg:
				return nil, &InvalidMailOptionsError{
					Operation: "ReadMails",
					Option:    "Format",
					Reason:    "hg format does not accept directory sources",
				}
			}
		}
	}
	if req.Format == FormatStGitSeries && len(req.Sources) > 0 && (len(req.Sources) != 1 || req.Sources[0].Kind == SourceDirectory) {
		return nil, &InvalidMailOptionsError{
			Operation: "ReadMails",
			Option:    "Sources",
			Reason:    "stgit-series requires exactly one named series source",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.Sources) == 0 {
		return nil, nil
	}

	// Materialize source bytes once where needed so format detection never consumes bytes from the reader.
	type loadedSrc struct {
		name    string
		kind    SourceKind
		data    []byte
		maildir MaildirReader
	}
	loaded := make([]loadedSrc, len(req.Sources))
	for i, src := range req.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if src.Kind == SourceDirectory {
			if src.Maildir == nil {
				return nil, &InvalidMailOptionsError{
					Operation: "ReadMails",
					Option:    fmt.Sprintf("Sources[%d].Maildir", i),
					Reason:    "MaildirReader is required when Kind == SourceDirectory",
				}
			}
			loaded[i] = loadedSrc{name: src.Name, kind: src.Kind, maildir: src.Maildir}
			continue
		}
		var b []byte
		if src.Stream != nil {
			var rErr error
			b, rErr = io.ReadAll(src.Stream)
			if rErr != nil {
				return nil, rErr
			}
		} else {
			b = bytes.Clone(src.Data)
		}
		loaded[i] = loadedSrc{name: src.Name, kind: src.Kind, data: b}
	}

	fmtUse := req.Format
	if fmtUse == FormatAuto {
		var err error
		fmtUse, err = DetectFormat(ctx, loaded[0].kind, loaded[0].name, loaded[0].data)
		if err != nil {
			return nil, err
		}
	}

	var rawItems []ConvertedMail
	switch fmtUse {
	case FormatMbox, FormatMboxrd:
		spOpts := req.Split
		if fmtUse == FormatMboxrd {
			spOpts.Mboxrd = true
		}
		for _, ls := range loaded {
			var parts [][]byte
			var err error
			if ls.kind == SourceDirectory {
				parts, err = SplitMaildir(ctx, ls.maildir, spOpts)
			} else {
				parts, err = SplitMbox(ctx, bytes.NewReader(ls.data), spOpts)
			}
			if err != nil {
				return nil, err
			}
			for _, p := range parts {
				rawItems = append(rawItems, ConvertedMail{
					SourceName: ls.name,
					Original:   p,
					Mail:       p,
				})
			}
		}

	case FormatStGit:
		for _, ls := range loaded {
			if ls.kind == SourceDirectory {
				return nil, &InvalidMailOptionsError{
					Operation: "ReadMails",
					Option:    "Format",
					Reason:    "stgit format does not accept directory sources",
				}
			}
			cm, err := ConvertStGit(ctx, ls.name, ls.data)
			if err != nil {
				return nil, err
			}
			rawItems = append(rawItems, cm)
		}

	case FormatStGitSeries:
		if len(loaded) != 1 || loaded[0].kind == SourceDirectory {
			return nil, &InvalidMailOptionsError{
				Operation: "ReadMails",
				Option:    "Sources",
				Reason:    "stgit-series requires exactly one named series source",
			}
		}
		cms, err := ConvertStGitSeries(ctx, StGitSeriesRequest{
			SeriesName:     loaded[0].name,
			SeriesData:     loaded[0].data,
			Reader:         req.SeriesReader,
			FallbackStream: req.FallbackStream,
		})
		if err != nil {
			return nil, err
		}
		rawItems = append(rawItems, cms...)

	case FormatHg:
		for _, ls := range loaded {
			if ls.kind == SourceDirectory {
				return nil, &InvalidMailOptionsError{
					Operation: "ReadMails",
					Option:    "Format",
					Reason:    "hg format does not accept directory sources",
				}
			}
			cm, err := ConvertHg(ctx, ls.name, ls.data)
			if err != nil {
				return nil, err
			}
			rawItems = append(rawItems, cm)
		}
	}

	out := make([]PatchMail, 0, len(rawItems))
	for i, item := range rawItems {
		pm, err := ParseMailInfo(ctx, i+1, item.Mail, req.MailInfo)
		if err != nil {
			return nil, err
		}
		pm.SourceName = item.SourceName
		pm.RawMail = bytes.Clone(item.Original)
		pm.ConvertedMail = bytes.Clone(item.Mail)
		out = append(out, pm)
	}
	return out, nil
}
