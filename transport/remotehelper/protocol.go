package remotehelper

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/iobound"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ControlBounds holds explicit finite line-byte, record-count, total-byte, and
// idle bounds for helper control exchanges.
//
// Zero values mean literal 0 (admitting no bytes/records/waiting); use
// [DefaultControlBounds] for standard finite limits.
type ControlBounds struct {
	MaxLineBytes  int
	MaxRecords    int
	MaxTotalBytes int64
	IdleTimeout   time.Duration
}

// DefaultControlBounds returns standard finite [ControlBounds].
func DefaultControlBounds() ControlBounds {
	return ControlBounds{
		MaxLineBytes:  65536,
		MaxRecords:    1_000_000,
		MaxTotalBytes: 64 << 20,
		IdleTimeout:   5 * time.Minute,
	}
}

// ValidateControlBounds rejects negative [ControlBounds] fields ahead of
// cancellation or stream I/O.
func ValidateControlBounds(b ControlBounds, helperName, phase string) error {
	mkErr := func(kind transport.CarrierLimitKind, lim int64, idle time.Duration, reason string) error {
		cerr := transport.NewCarrierFailureError(cmp.Or(helperName, "helper"), transport.ConversationUnknown, phase, "", reason, nil)
		cerr.Bound = kind
		cerr.Limit = lim
		cerr.IdleBound = idle
		return cerr
	}
	if b.MaxLineBytes < 0 {
		return mkErr(transport.CarrierLimitHeaderBytes, int64(b.MaxLineBytes), 0, "negative ControlBounds.MaxLineBytes")
	}
	if b.MaxRecords < 0 {
		return mkErr(transport.CarrierLimitHeaderBytes, int64(b.MaxRecords), 0, "negative ControlBounds.MaxRecords")
	}
	if b.MaxTotalBytes < 0 {
		return mkErr(transport.CarrierLimitResponseBytes, b.MaxTotalBytes, 0, "negative ControlBounds.MaxTotalBytes")
	}
	if b.IdleTimeout < 0 {
		return mkErr(transport.CarrierLimitIdle, 0, b.IdleTimeout, "negative ControlBounds.IdleTimeout")
	}
	return nil
}

// HelperInvocationArgs computes the helper executable name
// (`git-remote-<name>`) and exact two-element argument vector
// (`<remote-or-url>`, `<target-address>`) without shell evaluation.
func HelperInvocationArgs(remoteName string, addr transport.Address) (program string, args []string, helperShort string, err error) {
	if addr.IsZero() {
		return "", nil, "", transport.NewCarrierFailureError("helper", transport.ConversationUnknown, "invoke", "", "missing parsed transport.Address", nil)
	}
	switch addr.Kind() {
	case transport.AddressHelper:
		helperShort = addr.Helper()
	case transport.AddressHelperScheme:
		helperShort = cmp.Or(addr.Helper(), addr.Scheme())
	default:
		helperShort = addr.Scheme()
	}
	if helperShort == "" || strings.IndexByte(helperShort, 0) >= 0 || strings.ContainsAny(helperShort, "/\\\n\r ") {
		return "", nil, "", transport.NewCarrierFailureError("helper", transport.ConversationUnknown, "invoke", addr.Raw(), fmt.Sprintf("invalid helper name %q", helperShort), nil)
	}
	arg1 := remoteName
	if arg1 == "" {
		arg1 = addr.Raw()
	}
	arg2 := addr.Raw()
	if addr.Kind() == transport.AddressHelper {
		arg2 = addr.Opaque()
	}
	if strings.IndexByte(arg1, 0) >= 0 || strings.IndexByte(arg2, 0) >= 0 {
		return "", nil, "", transport.NewCarrierFailureError(helperShort, transport.ConversationUnknown, "invoke", addr.Raw(), "helper invocation argument contains NUL byte", nil)
	}
	return "git-remote-" + helperShort, []string{arg1, arg2}, helperShort, nil
}

// BuildHelperEnvironment constructs a clean child environment for a remote
// helper from baseEnv, removing any inherited `GIT_PROTOCOL` entry and setting
// `GIT_DIR` only when `gitDir` is non-empty.
func BuildHelperEnvironment(baseEnv []string, gitDir string) []string {
	out := make([]string, 0, len(baseEnv)+1)
	for _, kv := range baseEnv {
		k, _, _ := strings.Cut(kv, "=")
		if k == "GIT_PROTOCOL" {
			continue
		}
		if gitDir != "" && k == "GIT_DIR" {
			continue
		}
		out = append(out, kv)
	}
	if gitDir != "" {
		out = append(out, "GIT_DIR="+gitDir)
	}
	return out
}

// HelperRefspecMapping represents one ordered `refspec <mapping>` capability
// record mapping remote reference names to helper-private local reference
// names.
type HelperRefspecMapping struct {
	Raw         string
	Force       bool
	Negative    bool
	Source      string
	Destination string
	Wildcard    bool
	SrcPrefix   string
	SrcSuffix   string
	DstPrefix   string
	DstSuffix   string
}

// ParseHelperRefspecMapping parses one `refspec <mapping>` capability value
// (`[+]<src>:<dst>` or `^<src>`).
func ParseHelperRefspecMapping(raw string) (HelperRefspecMapping, error) {
	if raw == "" || strings.IndexByte(raw, 0) >= 0 || strings.ContainsAny(raw, " \t\r\n") {
		return HelperRefspecMapping{}, fmt.Errorf("invalid helper refspec %q", raw)
	}
	m := HelperRefspecMapping{Raw: raw}
	rest := raw
	if strings.HasPrefix(rest, "^") {
		m.Negative = true
		rest = rest[1:]
		if strings.Contains(rest, ":") || rest == "" {
			return HelperRefspecMapping{}, fmt.Errorf("invalid negative helper refspec %q", raw)
		}
		m.Source = rest
		if idx := strings.IndexByte(rest, '*'); idx >= 0 {
			if strings.IndexByte(rest[idx+1:], '*') >= 0 {
				return HelperRefspecMapping{}, fmt.Errorf("multiple '*' wildcards in helper refspec %q", raw)
			}
			m.Wildcard = true
			m.SrcPrefix = rest[:idx]
			m.SrcSuffix = rest[idx+1:]
		}
		return m, nil
	}
	if strings.HasPrefix(rest, "+") {
		m.Force = true
		rest = rest[1:]
	}
	src, dst, ok := strings.Cut(rest, ":")
	if !ok || src == "" || dst == "" || strings.Contains(dst, ":") {
		return HelperRefspecMapping{}, fmt.Errorf("helper refspec %q must have non-empty source:destination", raw)
	}
	m.Source = src
	m.Destination = dst
	srcStar := strings.IndexByte(src, '*')
	dstStar := strings.IndexByte(dst, '*')
	if (srcStar >= 0) != (dstStar >= 0) {
		return HelperRefspecMapping{}, fmt.Errorf("mismatched '*' wildcard in helper refspec %q", raw)
	}
	if srcStar >= 0 {
		if strings.IndexByte(src[srcStar+1:], '*') >= 0 || strings.IndexByte(dst[dstStar+1:], '*') >= 0 {
			return HelperRefspecMapping{}, fmt.Errorf("multiple '*' wildcards in helper refspec %q", raw)
		}
		m.Wildcard = true
		m.SrcPrefix = src[:srcStar]
		m.SrcSuffix = src[srcStar+1:]
		m.DstPrefix = dst[:dstStar]
		m.DstSuffix = dst[dstStar+1:]
	}
	return m, nil
}

// MatchSource tests whether remoteName matches m's source pattern, returning
// the mapped private destination when m is positive.
func (m HelperRefspecMapping) MatchSource(remoteName string) (privateDest string, matched bool) {
	if !m.Wildcard {
		if remoteName != m.Source {
			return "", false
		}
		if m.Negative {
			return "", true
		}
		return m.Destination, true
	}
	if len(remoteName) < len(m.SrcPrefix)+len(m.SrcSuffix) ||
		!strings.HasPrefix(remoteName, m.SrcPrefix) ||
		!strings.HasSuffix(remoteName, m.SrcSuffix) {
		return "", false
	}
	if m.Negative {
		return "", true
	}
	mid := remoteName[len(m.SrcPrefix) : len(remoteName)-len(m.SrcSuffix)]
	return m.DstPrefix + mid + m.DstSuffix, true
}

// MapHelperRefspecs maps remoteName to its helper-private reference name using
// the first matching mapping in specs, or `*:*` identity when `len(specs) == 0`
// and `defaultIdentity` is true.
func MapHelperRefspecs(specs []HelperRefspecMapping, remoteName string, defaultIdentity bool) (string, bool) {
	if len(specs) == 0 {
		if defaultIdentity {
			return remoteName, remoteName != ""
		}
		return "", false
	}
	for _, s := range specs {
		if s.Negative {
			if _, hit := s.MatchSource(remoteName); hit {
				return "", false
			}
		}
	}
	for _, s := range specs {
		if s.Negative {
			continue
		}
		if dst, hit := s.MatchSource(remoteName); hit {
			return dst, true
		}
	}
	return "", false
}

// Capability represents a single parsed line from a helper's `capabilities`
// response.
type Capability struct {
	Name      string
	Value     string
	HasValue  bool
	Mandatory bool
}

// CapabilitySet is an immutable snapshot of a remote helper's advertised
// capabilities, marks paths, and ordered refspec mappings.
type CapabilitySet struct {
	Connect              bool
	StatelessConnect     bool
	Fetch                bool
	Push                 bool
	Import               bool
	Export               bool
	BidiImport           bool
	SignedTags           bool
	CheckConnectivity    bool
	NoPrivateUpdate      bool
	Get                  bool
	Option               bool
	ObjectFormat         bool
	ImportMarks          string
	HasImportMarks       bool
	ImportMarksMandatory bool
	ExportMarks          string
	HasExportMarks       bool
	ExportMarksMandatory bool
	Refspecs             []HelperRefspecMapping
	All                  []Capability
	UnknownOptional      []Capability
}

// QuoteHelperValue formats an option value using double quotes and C-style
// escapes (`\a`, `\b`, `\t`, `\n`, `\v`, `\f`, `\r`, `\\`, `\"`, or 3-digit
// octal `\ooo`) whenever val contains control bytes (`0x00`–`0x1f`, `0x7f`),
// `"`, `\`, or non-ASCII bytes (`0x80`–`0xff` when quoteNonASCII is true),
// and emits printable ASCII values without `"` or `\` unquoted.
func QuoteHelperValue(val string, quoteNonASCII bool) string {
	needsQuote := false
	for i := range len(val) {
		b := val[i]
		if b < 0x20 || b == 0x7f || b == '"' || b == '\\' || (quoteNonASCII && b >= 0x80) {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return val
	}
	return quoteCString(val, quoteNonASCII)
}

// QuoteHelperMessage formats a helper status message, enclosing it in double
// quotes with C-style escapes whenever it contains `\n`, `\r`, `"`, `\`, or
// control bytes so no literal LF is ever emitted inside the quoted field.
func QuoteHelperMessage(msg string) string {
	needsQuote := strings.HasPrefix(msg, "\"")
	if !needsQuote {
		for i := range len(msg) {
			b := msg[i]
			if b < 0x20 || b == 0x7f || b == '"' || b == '\\' {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return msg
	}
	return quoteCString(msg, false)
}

func quoteCString(s string, quoteNonASCII bool) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	b.WriteByte('"')
	for i := range len(s) {
		ch := s[i]
		switch ch {
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		default:
			if ch < 0x20 || ch == 0x7f || (quoteNonASCII && ch >= 0x80) {
				b.WriteByte('\\')
				b.WriteByte('0' + ((ch >> 6) & 7))
				b.WriteByte('0' + ((ch >> 3) & 7))
				b.WriteByte('0' + (ch & 7))
			} else {
				b.WriteByte(ch)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// UnquoteHelperMessage decodes an optional C-quoted helper message, returning
// unquoted messages verbatim and rejecting malformed quoted strings.
func UnquoteHelperMessage(raw string) (string, error) {
	if !strings.HasPrefix(raw, "\"") {
		return raw, nil
	}
	if len(raw) < 2 || raw[len(raw)-1] != '"' {
		return "", fmt.Errorf("unterminated double-quoted helper message %q", raw)
	}
	var out []byte
	for i := 1; i < len(raw)-1; i++ {
		c := raw[i]
		if c == '"' {
			return "", fmt.Errorf("unescaped quote inside helper message %q", raw)
		}
		if c != '\\' {
			out = append(out, c)
			continue
		}
		i++
		if i >= len(raw)-1 {
			return "", fmt.Errorf("dangling backslash in helper message %q", raw)
		}
		esc := raw[i]
		switch esc {
		case 'a':
			out = append(out, '\a')
		case 'b':
			out = append(out, '\b')
		case 't':
			out = append(out, '\t')
		case 'n':
			out = append(out, '\n')
		case 'v':
			out = append(out, '\v')
		case 'f':
			out = append(out, '\f')
		case 'r':
			out = append(out, '\r')
		case '\\':
			out = append(out, '\\')
		case '"':
			out = append(out, '"')
		default:
			if esc >= '0' && esc <= '3' && i+2 < len(raw)-1 &&
				raw[i+1] >= '0' && raw[i+1] <= '7' &&
				raw[i+2] >= '0' && raw[i+2] <= '7' {
				val := ((esc - '0') << 6) | ((raw[i+1] - '0') << 3) | (raw[i+2] - '0')
				out = append(out, val)
				i += 2
			} else {
				return "", fmt.Errorf("invalid escape \\%c in helper message %q", esc, raw)
			}
		}
	}
	return string(out), nil
}

// HelperControlReader reads LF-terminated helper control lines within
// [ControlBounds] without reading past `\n` so zero bytes are lost across a
// `connect` or `stateless-connect` conversation handoff.
type HelperControlReader struct {
	r             io.Reader
	dl            *iobound.DeadlineReader
	proc          transport.RunningProcess
	events        transport.EventSink
	service       transport.Service
	helperName    string
	rawDest       string
	bounds        ControlBounds
	totalBytes    int64
	stderrCharged int
	recordsRead   int
}

// NewHelperControlReader constructs a bounded [HelperControlReader].
func NewHelperControlReader(
	r io.Reader,
	helperName string,
	bounds ControlBounds,
) *HelperControlReader {
	return &HelperControlReader{
		r:          r,
		helperName: cmp.Or(helperName, "helper"),
		bounds:     bounds,
	}
}

func (cr *HelperControlReader) attachProcess(proc transport.RunningProcess, svc transport.Service, rawDest string, events transport.EventSink) {
	cr.proc = proc
	cr.service = svc
	cr.rawDest = rawDest
	cr.events = events
	if cr.dl != nil {
		cr.dl.Stop()
		cr.dl = nil
	}
}

func (cr *HelperControlReader) ensureDeadlineReader() *iobound.DeadlineReader {
	if cr.dl == nil {
		var owned io.Closer
		if cr.proc != nil {
			owned = cr.proc
		}
		cr.dl = iobound.NewDeadlineReader(cr.r, iobound.ReaderOptions{
			Persistent:  true,
			OwnedCloser: owned,
		})
	}
	return cr.dl
}

func (cr *HelperControlReader) stopWorker() {
	if cr != nil && cr.dl != nil {
		cr.dl.Stop()
	}
}

// Close stops any idle background control-read pump without closing the
// underlying stream.
func (cr *HelperControlReader) Close() error {
	if cr == nil || cr.dl == nil {
		return nil
	}
	cr.dl.Stop()
	return nil
}

func (cr *HelperControlReader) chargeStderr(phase string) error {
	if cr.proc == nil {
		return nil
	}
	raw := cr.proc.Stderr()
	if len(raw) <= cr.stderrCharged {
		return nil
	}
	delta := slices.Clone(raw[cr.stderrCharged:])
	cr.stderrCharged = len(raw)
	cr.totalBytes += int64(len(delta))
	if cr.events != nil {
		if fn, ok := cr.events.(transport.EventSinkFunc); !ok || fn != nil {
			redacted := credential.RedactText(urlpolicy.RedactInlineURLs(string(delta)))
			cr.events.OnEvent(transport.Event{
				Kind:    transport.EventProgramMessage,
				Service: cr.service,
				Carrier: cr.helperName,
				Phase:   "stderr",
				Message: []byte(redacted),
			})
		}
	}
	if cr.totalBytes > cr.bounds.MaxTotalBytes {
		cerr := transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "helper control + stderr output exceeded MaxTotalBytes", nil)
		cerr.Bound = transport.CarrierLimitResponseBytes
		cerr.Limit = cr.bounds.MaxTotalBytes
		cerr.Observed = cr.totalBytes
		return cerr
	}
	return nil
}

// TotalBytes returns the cumulative control + stderr byte count charged so far.
func (cr *HelperControlReader) TotalBytes() int64 {
	if cr == nil {
		return 0
	}
	return cr.totalBytes
}

// RecordsRead returns the cumulative control record count read so far.
func (cr *HelperControlReader) RecordsRead() int {
	if cr == nil {
		return 0
	}
	return cr.recordsRead
}

// ReadLine reads one LF-terminated helper control line (without the trailing
// LF), returning `blank == true` for a lone `\n` and failing on NUL bytes,
// missing terminating LF before EOF, or exhausted [ControlBounds].
func (cr *HelperControlReader) ReadLine(ctx context.Context, phase string) (line string, blank bool, err error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in HelperControlReader.ReadLine is misuse")
	}
	if cr == nil {
		return "", false, transport.NewCarrierFailureError("helper", transport.ConversationUnknown, phase, "", "nil helper control reader", nil)
	}
	if err := ValidateControlBounds(cr.bounds, cr.helperName, phase); err != nil {
		return "", false, err
	}
	if cr.r == nil {
		return "", false, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "nil helper control reader", nil)
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if err := cr.chargeStderr(phase); err != nil {
		return "", false, err
	}
	if cr.recordsRead+1 > cr.bounds.MaxRecords {
		cerr := transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "helper control record count exceeded MaxRecords", nil)
		cerr.Bound = transport.CarrierLimitHeaderBytes
		cerr.Limit = int64(cr.bounds.MaxRecords)
		cerr.Observed = int64(cr.recordsRead + 1)
		return "", false, cerr
	}

	var buf []byte
	var one [1]byte
	for {
		n, rErr := cr.readOneByte(ctx, phase, one[:])
		if n > 0 {
			b := one[0]
			cr.totalBytes++
			if cr.totalBytes > cr.bounds.MaxTotalBytes {
				cerr := transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "helper control output exceeded MaxTotalBytes", nil)
				cerr.Bound = transport.CarrierLimitResponseBytes
				cerr.Limit = cr.bounds.MaxTotalBytes
				cerr.Observed = cr.totalBytes
				return "", false, cerr
			}
			if b == 0 {
				return "", false, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "NUL byte forbidden in helper control line", nil)
			}
			if b == '\n' {
				cr.recordsRead++
				if err := cr.chargeStderr(phase); err != nil {
					return "", false, err
				}
				if len(buf) == 0 {
					return "", true, nil
				}
				return string(buf), false, nil
			}
			if len(buf)+1 > cr.bounds.MaxLineBytes {
				cerr := transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "helper control line exceeded MaxLineBytes", nil)
				cerr.Bound = transport.CarrierLimitHeaderBytes
				cerr.Limit = int64(cr.bounds.MaxLineBytes)
				cerr.Observed = int64(len(buf) + 1)
				return "", false, cerr
			}
			buf = append(buf, b)
		}
		if rErr != nil {
			if ctx.Err() != nil && (errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded)) {
				return "", false, ctx.Err()
			}
			var cerr *transport.CarrierFailureError
			if errors.As(rErr, &cerr) {
				return "", false, rErr
			}
			_ = cr.chargeStderr(phase)
			if errors.Is(rErr, io.EOF) {
				msg := "unexpected EOF in helper control stream"
				if len(buf) > 0 {
					msg = "unterminated helper control line before EOF"
				}
				outErr := transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, msg, io.ErrUnexpectedEOF)
				if cr.proc != nil {
					code, wErr, _ := transport.WaitHelperProcessBounded(ctx, cr.proc, cr.bounds.IdleTimeout)
					_ = cr.chargeStderr(phase)
					if wErr != nil || code != 0 {
						outErr.ExitCode = code
						outErr.HasExitCode = true
					}
				}
				return "", false, outErr
			}
			return "", false, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "helper control read failed", rErr)
		}
	}
}

func (cr *HelperControlReader) readOneByte(ctx context.Context, phase string, dst []byte) (int, error) {
	if iobound.IsImmediateReader(cr.r) {
		return cr.r.Read(dst)
	}
	if cr.bounds.IdleTimeout <= 0 {
		cerr := transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "zero ControlBounds.IdleTimeout permits no waiting", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = cr.bounds.IdleTimeout
		return 0, cerr
	}
	n, err := cr.ensureDeadlineReader().ReadContext(ctx, cr.bounds.IdleTimeout, dst)
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return 0, ctx.Err()
		}
		if errors.Is(err, iobound.ErrIdleTimeout) {
			cerr := transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, phase, cr.rawDest, "helper control read timed out waiting for line", err)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = cr.bounds.IdleTimeout
			return 0, cerr
		}
	}
	return n, err
}

func writeAllControl(ctx context.Context, w io.Writer, helperName, phase, rawDest string, data []byte) error {
	if ctx == nil {
		panic("remotehelper: nil context.Context in control write is misuse")
	}
	if w == nil {
		return transport.NewCarrierFailureError(cmp.Or(helperName, "helper"), transport.ConversationUnknown, phase, rawDest, "nil helper control writer", nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return ctx.Err()
		}
		var cerr *transport.CarrierFailureError
		if errors.As(err, &cerr) {
			return err
		}
		return transport.NewCarrierFailureError(cmp.Or(helperName, "helper"), transport.ConversationUnknown, phase, rawDest, "helper control write failed", err)
	}
	return nil
}

// WriteCapabilitiesCommand writes `capabilities\n` to w.
func WriteCapabilitiesCommand(ctx context.Context, w io.Writer) error {
	return writeAllControl(ctx, w, "helper", "capabilities", "", []byte("capabilities\n"))
}

// ReadCapabilities reads capability lines from r through the terminating blank
// line.
func ReadCapabilities(ctx context.Context, r io.Reader, helperName string, bounds ControlBounds) (CapabilitySet, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in ReadCapabilities is misuse")
	}
	cr := NewHelperControlReader(r, helperName, bounds)
	defer cr.stopWorker()
	return readCapabilitiesFromControl(ctx, cr)
}

func readCapabilitiesFromControl(ctx context.Context, cr *HelperControlReader) (CapabilitySet, error) {
	var out CapabilitySet
	for {
		line, blank, err := cr.ReadLine(ctx, "capabilities")
		if err != nil {
			return out, err
		}
		if blank {
			return out, nil
		}
		mandatory := false
		body := line
		if strings.HasPrefix(body, "*") {
			mandatory = true
			body = body[1:]
		}
		if body == "" {
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "capabilities", cr.rawDest, fmt.Sprintf("empty capability name in %q", line), nil)
		}
		name, val, hasVal := strings.Cut(body, " ")
		capRec := Capability{
			Name:      name,
			Value:     val,
			HasValue:  hasVal,
			Mandatory: mandatory,
		}
		out.All = append(out.All, capRec)

		known := true
		switch name {
		case "connect":
			if hasVal {
				known = false
			} else {
				out.Connect = true
			}
		case "stateless-connect":
			if hasVal {
				known = false
			} else {
				out.StatelessConnect = true
			}
		case "fetch":
			if hasVal {
				known = false
			} else {
				out.Fetch = true
			}
		case "push":
			if hasVal {
				known = false
			} else {
				out.Push = true
			}
		case "import":
			if hasVal {
				known = false
			} else {
				out.Import = true
			}
		case "export":
			if hasVal {
				known = false
			} else {
				out.Export = true
			}
		case "bidi-import":
			if hasVal {
				known = false
			} else {
				out.BidiImport = true
			}
		case "signed-tags":
			if hasVal {
				known = false
			} else {
				out.SignedTags = true
			}
		case "check-connectivity":
			if hasVal {
				known = false
			} else {
				out.CheckConnectivity = true
			}
		case "no-private-update":
			out.NoPrivateUpdate = true
		case "get":
			if hasVal {
				known = false
			} else {
				out.Get = true
			}
		case "option":
			if hasVal {
				known = false
			} else {
				out.Option = true
			}
		case "object-format":
			out.ObjectFormat = true
		case "import-marks":
			if !hasVal || val == "" {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "capabilities", cr.rawDest, "import-marks capability requires a non-empty file path", nil)
			}
			out.ImportMarks = val
			out.HasImportMarks = true
			out.ImportMarksMandatory = out.ImportMarksMandatory || mandatory
		case "export-marks":
			if !hasVal || val == "" {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "capabilities", cr.rawDest, "export-marks capability requires a non-empty file path", nil)
			}
			out.ExportMarks = val
			out.HasExportMarks = true
			out.ExportMarksMandatory = out.ExportMarksMandatory || mandatory
		case "refspec":
			if !hasVal || val == "" {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "capabilities", cr.rawDest, "refspec capability requires a mapping value", nil)
			}
			parsed, pErr := ParseHelperRefspecMapping(val)
			if pErr != nil {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "capabilities", cr.rawDest, pErr.Error(), pErr)
			}
			out.Refspecs = append(out.Refspecs, parsed)
		default:
			known = false
		}

		if !known {
			if mandatory {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "capabilities", cr.rawDest, fmt.Sprintf("unknown or unsupported mandatory helper capability %q", body), nil)
			}
			out.UnknownOptional = append(out.UnknownOptional, capRec)
		}
	}
}

// OptionReplyStatus classifies a helper's single-line response to `option`.
type OptionReplyStatus uint8

const (
	// OptionAccepted reports that the helper accepted the option (`"ok"`).
	OptionAccepted OptionReplyStatus = 0
	// OptionUnsupported reports that the helper does not support the option (`"unsupported"`).
	OptionUnsupported OptionReplyStatus = 1
	// OptionError reports that the helper rejected the option (`"error"`).
	OptionError OptionReplyStatus = 2
)

// Valid reports whether s is a defined [OptionReplyStatus] constant.
func (s OptionReplyStatus) Valid() bool {
	return s <= OptionError
}

// String returns "ok", "unsupported", or "error".
func (s OptionReplyStatus) String() string {
	switch s {
	case OptionAccepted:
		return "ok"
	case OptionUnsupported:
		return "unsupported"
	case OptionError:
		return "error"
	default:
		return fmt.Sprintf("OptionReplyStatus(%d)", s)
	}
}

// OptionReply carries the parsed status and optional message of one helper
// `option` response line.
type OptionReply struct {
	Status  OptionReplyStatus
	Message string
}

// FormatOptionCommand validates and encodes `option <name> <value>\n`,
// rejecting invalid option names or values ahead of output.
func FormatOptionCommand(name, value string, quoteNonASCII bool) ([]byte, error) {
	fail := func(reason string) ([]byte, error) {
		return nil, transport.NewCarrierFailureError("helper", transport.ConversationUnknown, "option", "", reason, nil)
	}
	if name == "" || strings.IndexByte(name, 0) >= 0 || strings.ContainsAny(name, " \t\r\n") {
		return fail(fmt.Sprintf("invalid helper option name %q", name))
	}

	isBool := false
	switch name {
	case "progress", "followtags", "dry-run", "atomic",
		"deepen-relative", "check-connectivity", "cloning",
		"update-shallow", "from-promisor", "no-dependents",
		"refetch", "force", "force-if-includes":
		if value != "true" && value != "false" {
			return fail(fmt.Sprintf("boolean helper option %q requires \"true\" or \"false\", got %q", name, value))
		}
		isBool = true

	case "object-format":
		if value != "true" {
			return fail(fmt.Sprintf("helper option object-format requires \"true\", got %q", value))
		}
		isBool = true

	case "verbosity":
		if _, err := strconv.ParseInt(value, 10, 64); err != nil {
			return fail(fmt.Sprintf("helper option verbosity requires signed decimal integer, got %q", value))
		}

	case "depth":
		d, err := strconv.ParseInt(value, 10, 64)
		if err != nil || d <= 0 {
			return fail(fmt.Sprintf("helper option depth requires positive decimal integer, got %q", value))
		}

	case "pushcert":
		if value != "true" && value != "false" && value != "if-asked" {
			return fail(fmt.Sprintf("helper option pushcert requires \"true\", \"false\", or \"if-asked\", got %q", value))
		}

	case "deepen-since":
		if _, err := strconv.ParseInt(value, 10, 64); err != nil {
			return fail(fmt.Sprintf("helper option deepen-since requires decimal timestamp, got %q", value))
		}

	case "deepen-not":
		if value == "" || strings.IndexByte(value, 0) >= 0 || strings.IndexByte(value, '\n') >= 0 {
			return fail("helper option deepen-not requires non-empty revision without NUL or LF")
		}

	case "servpath":
		if value == "" || strings.IndexByte(value, 0) >= 0 {
			return fail("helper option servpath requires non-empty path without NUL")
		}

	case "push-option":
		if strings.IndexByte(value, 0) >= 0 || strings.IndexByte(value, '\n') >= 0 {
			return fail("helper option push-option forbids NUL and LF bytes")
		}

	case "cas":
		refPart, oidPart, ok := strings.Cut(value, ":")
		if !ok || refPart == "" || oidPart == "" || strings.IndexByte(value, 0) >= 0 || strings.IndexByte(value, '\n') >= 0 {
			return fail(fmt.Sprintf("helper option cas requires <ref>:<expected-oid>, got %q", value))
		}
		if !isHexOIDString(oidPart) {
			return fail(fmt.Sprintf("helper option cas carries invalid expected OID %q", oidPart))
		}

	case "filter":
		if value == "" || strings.IndexByte(value, 0) >= 0 || strings.IndexByte(value, '\n') >= 0 {
			return fail("helper option filter requires non-empty filter spec without NUL or LF")
		}

	case "family":
		if value != "ipv4" && value != "ipv6" {
			return fail(fmt.Sprintf("helper option family requires \"ipv4\" or \"ipv6\", got %q", value))
		}

	default:
		return fail(fmt.Sprintf("unsupported helper option %q", name))
	}

	encodedVal := value
	if !isBool {
		encodedVal = QuoteHelperValue(value, quoteNonASCII)
	}
	return fmt.Appendf(nil, "option %s %s\n", name, encodedVal), nil
}

func isHexOIDString(s string) bool {
	if len(s) != object.SHA1.HexSize() && len(s) != object.SHA256.HexSize() {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// WriteOptionCommand validates and writes `option <name> <value>\n` to w ahead
// of checking ctx cancellation.
func WriteOptionCommand(ctx context.Context, w io.Writer, name, value string, quoteNonASCII bool) error {
	if ctx == nil {
		panic("remotehelper: nil context.Context in WriteOptionCommand is misuse")
	}
	raw, err := FormatOptionCommand(name, value, quoteNonASCII)
	if err != nil {
		return err
	}
	return writeAllControl(ctx, w, "helper", "option", "", raw)
}

// ReadOptionReply reads a single-line `ok`, `unsupported`, or `error [msg]`
// option reply without consuming a trailing blank line.
func ReadOptionReply(ctx context.Context, r io.Reader, helperName string, bounds ControlBounds) (OptionReply, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in ReadOptionReply is misuse")
	}
	cr := NewHelperControlReader(r, helperName, bounds)
	defer cr.stopWorker()
	return readOptionReplyFromControl(ctx, cr)
}

func readOptionReplyFromControl(ctx context.Context, cr *HelperControlReader) (OptionReply, error) {
	line, blank, err := cr.ReadLine(ctx, "option")
	if err != nil {
		return OptionReply{}, err
	}
	if blank {
		return OptionReply{}, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "option", cr.rawDest, "unexpected blank line in option reply", nil)
	}
	switch {
	case line == "ok":
		return OptionReply{Status: OptionAccepted}, nil
	case line == "unsupported":
		return OptionReply{Status: OptionUnsupported}, nil
	case line == "error":
		return OptionReply{Status: OptionError}, nil
	case strings.HasPrefix(line, "error "):
		rawMsg := line[len("error "):]
		msg, uErr := UnquoteHelperMessage(rawMsg)
		if uErr != nil {
			return OptionReply{}, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "option", cr.rawDest, uErr.Error(), uErr)
		}
		return OptionReply{Status: OptionError, Message: msg}, nil
	default:
		return OptionReply{}, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "option", cr.rawDest, fmt.Sprintf("unexpected option reply %q", line), nil)
	}
}

// ListEntry represents one reference record decoded from a helper `list` or
// `list for-push` exchange.
type ListEntry struct {
	Name         reference.Name
	ID           object.ID
	Unknown      bool
	SymrefTarget reference.Name
	HasSymref    bool
	Unchanged    bool
	Attributes   []string
	PeeledID     object.ID
	HasPeeled    bool
}

// ListResponse holds the negotiated object format, colon-key metadata, and
// resolved reference entries decoded from a helper `list` response.
type ListResponse struct {
	Format            object.Format
	HasExplicitFormat bool
	Metadata          map[string]string
	Entries           []ListEntry
}

// ToServedRefs converts r.Entries into [transport.ServedRef] records preserving
// `UnknownID`, `Unchanged`, `SymrefTarget`, and peeled tag targets.
func (r ListResponse) ToServedRefs() []transport.ServedRef {
	if len(r.Entries) == 0 {
		return nil
	}
	out := make([]transport.ServedRef, 0, len(r.Entries))
	for _, e := range r.Entries {
		unborn := e.Name.String() == "HEAD" && e.HasSymref && !e.Unknown && !e.ID.IsSet()
		sr := transport.ServedRef{
			Name:            e.Name,
			ID:              e.ID,
			Unborn:          unborn,
			UnknownID:       e.Unknown,
			Unchanged:       e.Unchanged,
			SymrefTarget:    e.SymrefTarget,
			HasSymref:       e.HasSymref,
			PeeledID:        e.PeeledID,
			HasPeeled:       e.HasPeeled,
			PeeledCertified: e.HasPeeled,
		}
		out = append(out, sr)
	}
	return out
}

// WriteListCommand writes `list\n` or `list for-push\n` to w.
func WriteListCommand(ctx context.Context, w io.Writer, forPush bool) error {
	cmd := "list\n"
	if forPush {
		cmd = "list for-push\n"
	}
	return writeAllControl(ctx, w, "helper", "list", "", []byte(cmd))
}

// ReadListResponse reads a helper `list` or `list for-push` response through
// its terminating blank line, negotiating `:object-format` before interpreting
// object IDs (defaulting to SHA-1) and resolving `@target` symbolic references
// against the listed entries without inventing missing IDs.
func ReadListResponse(
	ctx context.Context,
	r io.Reader,
	expectedFormat object.Format,
	helperName string,
	bounds ControlBounds,
) (ListResponse, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in ReadListResponse is misuse")
	}
	if expectedFormat != object.FormatUnset && !expectedFormat.Valid() {
		return ListResponse{}, transport.NewCarrierFailureError(cmp.Or(helperName, "helper"), transport.ConversationUnknown, "list", "", fmt.Sprintf("invalid expected object format %v", expectedFormat), nil)
	}
	cr := NewHelperControlReader(r, helperName, bounds)
	defer cr.stopWorker()
	return readListResponseFromControl(ctx, cr, expectedFormat)
}

func readListResponseFromControl(
	ctx context.Context,
	cr *HelperControlReader,
	expectedFormat object.Format,
) (ListResponse, error) {
	out := ListResponse{
		Format:   object.SHA1,
		Metadata: make(map[string]string),
	}
	var seenID bool
	type rawEntry struct {
		val       string
		name      string
		attrs     []string
		unchanged bool
	}
	var raws []rawEntry

	for {
		line, blank, err := cr.ReadLine(ctx, "list")
		if err != nil {
			return out, err
		}
		if blank {
			break
		}
		if strings.HasPrefix(line, ":") {
			keyVal := line[1:]
			key, val, hasVal := strings.Cut(keyVal, " ")
			if key == "" {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("malformed metadata record %q", line), nil)
			}
			if key == "object-format" {
				if seenID {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, ":object-format appeared after reference IDs in list", nil)
				}
				if !hasVal {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, "missing value in :object-format record", nil)
				}
				var gotFmt object.Format
				switch val {
				case "sha1":
					gotFmt = object.SHA1
				case "sha256":
					gotFmt = object.SHA256
				default:
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("unknown helper object format %q", val), nil)
				}
				if expectedFormat.Valid() && gotFmt != expectedFormat {
					return out, &object.FormatMismatchError{Expected: expectedFormat, Actual: gotFmt}
				}
				out.Format = gotFmt
				out.HasExplicitFormat = true
			}
			out.Metadata[key] = val
			continue
		}

		val, rest, ok := strings.Cut(line, " ")
		if !ok || val == "" || rest == "" {
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("malformed helper list record %q", line), nil)
		}
		refStr, attrPart, hasAttrs := strings.Cut(rest, " ")
		if refStr == "" {
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("empty reference name in helper list record %q", line), nil)
		}
		var attrs []string
		unchanged := false
		if hasAttrs {
			for tok := range strings.FieldsSeq(attrPart) {
				attrs = append(attrs, tok)
				if tok == "unchanged" {
					unchanged = true
				}
			}
		}
		if !strings.HasPrefix(val, "@") && val != "?" {
			seenID = true
		}
		raws = append(raws, rawEntry{
			val:       val,
			name:      refStr,
			attrs:     attrs,
			unchanged: unchanged,
		})
	}

	if expectedFormat.Valid() && out.Format != expectedFormat {
		return out, &object.FormatMismatchError{Expected: expectedFormat, Actual: out.Format}
	}

	idxByName := make(map[string]int, len(raws))
	for _, re := range raws {
		if strings.HasSuffix(re.name, "^{}") {
			baseName := strings.TrimSuffix(re.name, "^{}")
			prevIdx, ok := idxByName[baseName]
			if !ok {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("peeled record %q without preceding %q", re.name, baseName), nil)
			}
			pid, pErr := object.ParseID(out.Format, re.val)
			if pErr != nil || pid.IsNull() {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("invalid peeled OID %q for %q", re.val, re.name), pErr)
			}
			out.Entries[prevIdx].PeeledID = pid
			out.Entries[prevIdx].HasPeeled = true
			continue
		}

		rName, nErr := reference.NewName(re.name)
		if nErr != nil {
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("invalid wire reference name %q in helper list", re.name), nErr)
		}
		ent := ListEntry{
			Name:       rName,
			Unchanged:  re.unchanged,
			Attributes: re.attrs,
		}
		switch {
		case re.val == "?":
			ent.Unknown = true
		case strings.HasPrefix(re.val, "@"):
			tgtStr := re.val[1:]
			tgtName, tErr := reference.NewName(tgtStr)
			if tErr != nil {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("invalid symbolic target %q in helper list", tgtStr), tErr)
			}
			ent.SymrefTarget = tgtName
			ent.HasSymref = true
		default:
			oid, oErr := object.ParseID(out.Format, re.val)
			if oErr != nil || oid.IsNull() {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "list", cr.rawDest, fmt.Sprintf("invalid object ID %q for %q in helper list", re.val, re.name), oErr)
			}
			ent.ID = oid
		}
		if _, exists := idxByName[re.name]; !exists {
			idxByName[re.name] = len(out.Entries)
		}
		out.Entries = append(out.Entries, ent)
	}

	// Resolve symbolic `@target` chains against listed entries without inventing
	// missing IDs.
	for i := range out.Entries {
		if !out.Entries[i].HasSymref {
			continue
		}
		cur := out.Entries[i].SymrefTarget.String()
		visited := map[string]bool{out.Entries[i].Name.String(): true}
		for range 16 {
			if visited[cur] {
				break
			}
			visited[cur] = true
			tIdx, ok := idxByName[cur]
			if !ok {
				break
			}
			tEnt := out.Entries[tIdx]
			if tEnt.HasSymref {
				cur = tEnt.SymrefTarget.String()
				continue
			}
			if tEnt.Unknown {
				out.Entries[i].Unknown = true
			} else if tEnt.ID.IsSet() {
				out.Entries[i].ID = tEnt.ID
			}
			break
		}
	}

	return out, nil
}

// HelperFetchItem represents one `fetch <oid> <name>\n` command line in a
// helper fetch batch.
type HelperFetchItem struct {
	ID      object.ID
	Unknown bool
	Name    reference.Name
}

// FormatFetchBatch validates and encodes one non-empty helper `fetch` batch
// terminated by a blank line, using `format.NullID` when `Unknown` is true.
func FormatFetchBatch(format object.Format, items []HelperFetchItem) ([]byte, error) {
	fail := func(reason string) ([]byte, error) {
		return nil, transport.NewCarrierFailureError("helper", transport.ConversationUnknown, "fetch", "", reason, nil)
	}
	if !format.Valid() {
		return fail(fmt.Sprintf("invalid object format %v for helper fetch batch", format))
	}
	if len(items) == 0 {
		return fail("helper fetch batch requires at least one fetch record")
	}
	nullID, _ := format.NullID()
	var b bytes.Buffer
	for i, it := range items {
		if it.Name.IsZero() || strings.IndexByte(it.Name.String(), 0) >= 0 || strings.ContainsAny(it.Name.String(), " \t\r\n") {
			return fail(fmt.Sprintf("invalid fetch item[%d] reference name %q", i, it.Name))
		}
		oid := it.ID
		if it.Unknown {
			oid = nullID
		} else {
			if !oid.IsSet() || oid.IsNull() {
				return fail(fmt.Sprintf("fetch item[%d] (%s) requires non-null ID or Unknown=true", i, it.Name))
			}
			if oid.Format() != format {
				return nil, &object.FormatMismatchError{Expected: format, Actual: oid.Format(), ID: oid}
			}
		}
		fmt.Fprintf(&b, "fetch %s %s\n", oid, it.Name)
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// WriteFetchBatch validates and writes a helper `fetch` batch ahead of ctx
// cancellation.
func WriteFetchBatch(ctx context.Context, w io.Writer, format object.Format, items []HelperFetchItem) error {
	if ctx == nil {
		panic("remotehelper: nil context.Context in WriteFetchBatch is misuse")
	}
	raw, err := FormatFetchBatch(format, items)
	if err != nil {
		return err
	}
	return writeAllControl(ctx, w, "helper", "fetch", "", raw)
}

// HelperFetchReply holds optional `.keep` lock paths and `connectivity-ok`
// evidence decoded from a helper `fetch` reply.
type HelperFetchReply struct {
	LockPaths      []string
	ConnectivityOK bool
}

// ReadFetchReply decodes a helper `fetch` reply through its terminating blank
// line.
func ReadFetchReply(
	ctx context.Context,
	r io.Reader,
	checkConnectivityRequested bool,
	helperName string,
	bounds ControlBounds,
) (HelperFetchReply, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in ReadFetchReply is misuse")
	}
	cr := NewHelperControlReader(r, helperName, bounds)
	defer cr.stopWorker()
	return readFetchReplyFromControl(ctx, cr, checkConnectivityRequested)
}

func readFetchReplyFromControl(
	ctx context.Context,
	cr *HelperControlReader,
	checkConnectivityRequested bool,
) (HelperFetchReply, error) {
	var out HelperFetchReply
	for {
		line, blank, err := cr.ReadLine(ctx, "fetch")
		if err != nil {
			return out, err
		}
		if blank {
			return out, nil
		}
		if strings.HasPrefix(line, "lock ") {
			p := line[len("lock "):]
			if p == "" {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "fetch", cr.rawDest, "empty path in helper lock reply", nil)
			}
			out.LockPaths = append(out.LockPaths, p)
			continue
		}
		if line == "connectivity-ok" {
			if !checkConnectivityRequested {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "fetch", cr.rawDest, "unexpected connectivity-ok without check-connectivity request", nil)
			}
			out.ConnectivityOK = true
			continue
		}
		return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "fetch", cr.rawDest, fmt.Sprintf("unexpected helper fetch reply record %q", line), nil)
	}
}

// HelperPushItem represents one `push [+]source:destination\n` command line in
// a helper push batch.
type HelperPushItem struct {
	Force       bool
	Source      string
	Delete      bool
	Destination reference.Name
}

// FormatPushBatch validates and encodes one non-empty helper `push` batch
// terminated by a blank line.
func FormatPushBatch(items []HelperPushItem) ([]byte, error) {
	fail := func(reason string) ([]byte, error) {
		return nil, transport.NewCarrierFailureError("helper", transport.ConversationUnknown, "push", "", reason, nil)
	}
	if len(items) == 0 {
		return fail("helper push batch requires at least one push record")
	}
	var b bytes.Buffer
	for i, it := range items {
		if it.Destination.IsZero() || strings.IndexByte(it.Destination.String(), 0) >= 0 ||
			strings.ContainsAny(it.Destination.String(), " :\t\r\n") {
			return fail(fmt.Sprintf("invalid push item[%d] destination %q", i, it.Destination))
		}
		if it.Delete {
			if it.Source != "" {
				return fail(fmt.Sprintf("delete push item[%d] (%s) must have empty Source", i, it.Destination))
			}
			fmt.Fprintf(&b, "push :%s\n", it.Destination)
			continue
		}
		if it.Source == "" || strings.IndexByte(it.Source, 0) >= 0 || strings.ContainsAny(it.Source, " :\t\r\n") {
			return fail(fmt.Sprintf("invalid push item[%d] source %q", i, it.Source))
		}
		prefix := ""
		if it.Force {
			prefix = "+"
		}
		fmt.Fprintf(&b, "push %s%s:%s\n", prefix, it.Source, it.Destination)
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// WritePushBatch validates and writes a helper `push` batch ahead of ctx
// cancellation.
func WritePushBatch(ctx context.Context, w io.Writer, items []HelperPushItem) error {
	if ctx == nil {
		panic("remotehelper: nil context.Context in WritePushBatch is misuse")
	}
	raw, err := FormatPushBatch(items)
	if err != nil {
		return err
	}
	return writeAllControl(ctx, w, "helper", "push", "", raw)
}

// HelperPushStatusKind classifies decoded helper `ok` / `error` status outcomes
// and special messages.
type HelperPushStatusKind uint8

const (
	// PushStatusAccepted indicates the remote helper reported `ok <dst>`.
	PushStatusAccepted HelperPushStatusKind = 0
	// PushStatusNoMatch indicates `ok <dst> no match` when deleting an absent remote ref.
	PushStatusNoMatch HelperPushStatusKind = 1
	// PushStatusUpToDate indicates `ok <dst> up to date`.
	PushStatusUpToDate HelperPushStatusKind = 2
	// PushStatusNonFastForward indicates `error <dst> non-fast forward`.
	PushStatusNonFastForward HelperPushStatusKind = 3
	// PushStatusAlreadyExists indicates `error <dst> already exists`.
	PushStatusAlreadyExists HelperPushStatusKind = 4
	// PushStatusFetchFirst indicates `error <dst> fetch first`.
	PushStatusFetchFirst HelperPushStatusKind = 5
	// PushStatusNeedsForce indicates `error <dst> needs force`.
	PushStatusNeedsForce HelperPushStatusKind = 6
	// PushStatusStaleInfo indicates `error <dst> stale info`.
	PushStatusStaleInfo HelperPushStatusKind = 7
	// PushStatusRemoteUpdatedSinceCheckout indicates `error <dst> remote ref updated since checkout`.
	PushStatusRemoteUpdatedSinceCheckout HelperPushStatusKind = 8
	// PushStatusRejected indicates any other `error <dst> ...` rejection from the helper.
	PushStatusRejected HelperPushStatusKind = 9
)

// Valid reports whether k is a defined [HelperPushStatusKind] constant.
func (k HelperPushStatusKind) Valid() bool {
	return k <= PushStatusRejected
}

// String returns the canonical diagnostic label of k.
func (k HelperPushStatusKind) String() string {
	switch k {
	case PushStatusAccepted:
		return "ok"
	case PushStatusNoMatch:
		return "no match"
	case PushStatusUpToDate:
		return "up to date"
	case PushStatusNonFastForward:
		return "non-fast forward"
	case PushStatusAlreadyExists:
		return "already exists"
	case PushStatusFetchFirst:
		return "fetch first"
	case PushStatusNeedsForce:
		return "needs force"
	case PushStatusStaleInfo:
		return "stale info"
	case PushStatusRemoteUpdatedSinceCheckout:
		return "remote ref updated since checkout"
	case PushStatusRejected:
		return "rejected"
	default:
		return fmt.Sprintf("HelperPushStatusKind(%d)", k)
	}
}

// HelperPushDestinationStatus records the resolved helper push outcome and
// optional report-status-v2 actual-destination reports for one destination
// reference.
type HelperPushDestinationStatus struct {
	Destination  reference.Name
	Reported     bool
	OK           bool
	Kind         HelperPushStatusKind
	ForcedUpdate bool
	Message      string
	Reports      []transport.TakeoverDestinationReport
}

// ReadPushReply decodes a helper `push` or `export` status batch through its
// terminating blank line, binding `option
// <refname|old-oid|new-oid|forced-update>` lines to their preceding `ok` status
// and mapping special status messages.
func ReadPushReply(
	ctx context.Context,
	r io.Reader,
	format object.Format,
	requested []reference.Name,
	requireAllReported bool,
	helperName string,
	bounds ControlBounds,
) ([]HelperPushDestinationStatus, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in ReadPushReply is misuse")
	}
	if !format.Valid() {
		return nil, transport.NewCarrierFailureError(cmp.Or(helperName, "helper"), transport.ConversationUnknown, "push", "", fmt.Sprintf("invalid object format %v", format), nil)
	}
	cr := NewHelperControlReader(r, helperName, bounds)
	defer cr.stopWorker()
	return readPushReplyFromControl(ctx, cr, format, requested, requireAllReported)
}

func readPushReplyFromControl(
	ctx context.Context,
	cr *HelperControlReader,
	format object.Format,
	requested []reference.Name,
	requireAllReported bool,
) ([]HelperPushDestinationStatus, error) {
	out := make([]HelperPushDestinationStatus, len(requested))
	idxByDest := make(map[reference.Name]int, len(requested))
	pendingReport := make([]bool, len(requested))
	for i, d := range requested {
		out[i].Destination = d
		out[i].Kind = PushStatusNoMatch
		idxByDest[d] = i
	}

	activeIdx := -1
	startNewReport := false
	activeReportIdx := -1

	for {
		line, blank, err := cr.ReadLine(ctx, "push")
		if err != nil {
			return out, err
		}
		if blank {
			break
		}

		if strings.HasPrefix(line, "option ") {
			if activeIdx < 0 || !out[activeIdx].OK || (!startNewReport && activeReportIdx < 0) {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("push option %q without preceding ok directive", line), nil)
			}
			optRest := line[len("option "):]
			key, val, hasVal := strings.Cut(optRest, " ")
			if startNewReport {
				out[activeIdx].Reports = append(out[activeIdx].Reports, transport.TakeoverDestinationReport{})
				activeReportIdx = len(out[activeIdx].Reports) - 1
				startNewReport = false
			}
			rep := &out[activeIdx].Reports[activeReportIdx]
			switch key {
			case "refname":
				if !hasVal || val == "" {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, "empty refname in push option", nil)
				}
				decodedRef, uErr := UnquoteHelperMessage(val)
				if uErr != nil {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, uErr.Error(), uErr)
				}
				rn, nErr := reference.NewName(decodedRef)
				if nErr != nil {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("invalid refname %q in push option", decodedRef), nErr)
				}
				rep.Ref = rn
				rep.HasRef = true
			case "old-oid":
				if !hasVal {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, "missing value in push option old-oid", nil)
				}
				oid, oErr := object.ParseID(format, val)
				if oErr != nil {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("invalid old-oid %q in push option", val), oErr)
				}
				rep.OldOID = oid
				rep.HasOldOID = true
			case "new-oid":
				if !hasVal {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, "missing value in push option new-oid", nil)
				}
				oid, oErr := object.ParseID(format, val)
				if oErr != nil {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("invalid new-oid %q in push option", val), oErr)
				}
				rep.NewOID = oid
				rep.HasNewOID = true
			case "forced-update":
				if hasVal {
					return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, "unexpected value on push option forced-update", nil)
				}
				rep.ForcedUpdate = true
			default:
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("unknown push report option %q", key), nil)
			}
			continue
		}

		activeIdx = -1
		startNewReport = false
		activeReportIdx = -1

		var isOK bool
		var rest string
		switch {
		case strings.HasPrefix(line, "ok "):
			isOK = true
			rest = line[len("ok "):]
		case strings.HasPrefix(line, "error "):
			isOK = false
			rest = line[len("error "):]
		default:
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("expected ok or error in helper push reply, got %q", line), nil)
		}

		dstStr, rawMsg, hasMsg := strings.Cut(rest, " ")
		dstName, nErr := reference.NewName(dstStr)
		if nErr != nil {
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("invalid destination %q in helper push reply", dstStr), nErr)
		}
		targetIdx, matched := idxByDest[dstName]
		if !matched {
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("helper reported unassociated push status for %q", dstName), nil)
		}

		var msg string
		if hasMsg {
			var uErr error
			msg, uErr = UnquoteHelperMessage(rawMsg)
			if uErr != nil {
				return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, uErr.Error(), uErr)
			}
		}

		st := &out[targetIdx]
		if msg == "expecting report" {
			pendingReport[targetIdx] = true
			st.Reported = false
			continue
		}

		if st.Reported && msg == "no match" {
			continue
		}

		pendingReport[targetIdx] = false
		st.Reported = true
		switch msg {
		case "no match":
			st.OK = false
			st.Kind = PushStatusNoMatch
			st.Message = ""
		case "up to date":
			st.OK = true
			st.Kind = PushStatusUpToDate
			st.Message = ""
		case "non-fast forward":
			st.OK = false
			st.Kind = PushStatusNonFastForward
			st.Message = "non-fast forward"
		case "already exists":
			st.OK = false
			st.Kind = PushStatusAlreadyExists
			st.Message = "already exists"
		case "fetch first":
			st.OK = false
			st.Kind = PushStatusFetchFirst
			st.Message = "fetch first"
		case "needs force":
			st.OK = false
			st.Kind = PushStatusNeedsForce
			st.Message = "needs force"
		case "stale info":
			st.OK = false
			st.Kind = PushStatusStaleInfo
			st.Message = "stale info"
		case "remote ref updated since checkout":
			st.OK = false
			st.Kind = PushStatusRemoteUpdatedSinceCheckout
			st.Message = "remote ref updated since checkout"
		case "forced update":
			if isOK {
				st.OK = true
				st.Kind = PushStatusAccepted
				st.ForcedUpdate = true
				st.Message = ""
				activeIdx = targetIdx
				startNewReport = true
			} else {
				st.OK = false
				st.Kind = PushStatusRejected
				st.Message = msg
			}
		default:
			if isOK {
				st.OK = true
				st.Kind = PushStatusAccepted
				st.Message = msg
				activeIdx = targetIdx
				startNewReport = true
			} else {
				st.OK = false
				st.Kind = PushStatusRejected
				st.Message = msg
			}
		}
	}

	for i, pend := range pendingReport {
		if pend {
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("push status for %q remained pending ('expecting report') at blank line", out[i].Destination), nil)
		}
		if requireAllReported && !out[i].Reported {
			return out, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "push", cr.rawDest, fmt.Sprintf("missing helper push status report for %q", out[i].Destination), nil)
		}
	}

	return out, nil
}

// ConnectReply describes the helper's response to `connect` or
// `stateless-connect`.
type ConnectReply struct {
	Connected bool
	Fallback  bool
}

// WriteConnectCommand validates and writes `connect <service>\n` or
// `stateless-connect <service>\n`.
func WriteConnectCommand(ctx context.Context, w io.Writer, stateless bool, svc transport.Service) error {
	if ctx == nil {
		panic("remotehelper: nil context.Context in WriteConnectCommand is misuse")
	}
	if !svc.Valid() {
		return transport.NewCarrierFailureError("helper", transport.ConversationUnknown, "connect", "", fmt.Sprintf("invalid connect service %q", svc), nil)
	}
	if stateless && svc != transport.ServiceUploadPack && svc != transport.ServiceUploadArchive {
		return transport.NewCarrierFailureError("helper", transport.ConversationStateless, "connect", "", fmt.Sprintf("stateless-connect is unsupported for service %q", svc), nil)
	}
	verb := "connect"
	if stateless {
		verb = "stateless-connect"
	}
	return writeAllControl(ctx, w, "helper", "connect", "", fmt.Appendf(nil, "%s %s\n", verb, svc))
}

// ReadConnectReply reads the blank-line (`Connected: true`) or `fallback\n`
// (`Fallback: true`) reply to `connect` or `stateless-connect`.
func ReadConnectReply(ctx context.Context, r io.Reader, helperName string, bounds ControlBounds) (ConnectReply, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in ReadConnectReply is misuse")
	}
	cr := NewHelperControlReader(r, helperName, bounds)
	defer cr.stopWorker()
	return readConnectReplyFromControl(ctx, cr)
}

func readConnectReplyFromControl(ctx context.Context, cr *HelperControlReader) (ConnectReply, error) {
	line, blank, err := cr.ReadLine(ctx, "connect")
	if err != nil {
		return ConnectReply{}, err
	}
	if blank {
		return ConnectReply{Connected: true}, nil
	}
	if line == "fallback" {
		return ConnectReply{Fallback: true}, nil
	}
	return ConnectReply{}, transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "connect", cr.rawDest, fmt.Sprintf("unexpected connect reply %q", line), nil)
}

// FormatGetCommand validates and encodes `get <uri> <path>\n`.
func FormatGetCommand(uri, path string) ([]byte, error) {
	fail := func(reason string) ([]byte, error) {
		return nil, transport.NewCarrierFailureError("helper", transport.ConversationUnknown, "get", uri, reason, nil)
	}
	if uri == "" || strings.IndexByte(uri, 0) >= 0 || strings.ContainsAny(uri, " \n") {
		return fail("helper get URI must be non-empty without NUL, LF, or space")
	}
	if path == "" || strings.IndexByte(path, 0) >= 0 || strings.IndexByte(path, '\n') >= 0 {
		return fail("helper get path must be non-empty without NUL or LF")
	}
	return fmt.Appendf(nil, "get %s %s\n", uri, path), nil
}

// WriteGetCommand validates and writes `get <uri> <path>\n` ahead of ctx
// cancellation.
func WriteGetCommand(ctx context.Context, w io.Writer, uri, path string) error {
	if ctx == nil {
		panic("remotehelper: nil context.Context in WriteGetCommand is misuse")
	}
	raw, err := FormatGetCommand(uri, path)
	if err != nil {
		return err
	}
	return writeAllControl(ctx, w, "helper", "get", uri, raw)
}

// ReadGetReply reads the blank-line completion reply to `get`.
func ReadGetReply(ctx context.Context, r io.Reader, helperName string, bounds ControlBounds) error {
	if ctx == nil {
		panic("remotehelper: nil context.Context in ReadGetReply is misuse")
	}
	cr := NewHelperControlReader(r, helperName, bounds)
	defer cr.stopWorker()
	return readGetReplyFromControl(ctx, cr)
}

func readGetReplyFromControl(ctx context.Context, cr *HelperControlReader) error {
	line, blank, err := cr.ReadLine(ctx, "get")
	if err != nil {
		return err
	}
	if !blank {
		return transport.NewCarrierFailureError(cr.helperName, transport.ConversationUnknown, "get", cr.rawDest, fmt.Sprintf("expected blank line after get, got %q", line), nil)
	}
	return nil
}

// --- Stateless Helper Conversation ---

type statelessHelperConversation struct {
	mu           sync.Mutex
	stderrMu     sync.Mutex
	meta         transport.CarrierMetadata
	rawDest      string
	proc         transport.RunningProcess
	dlR          *iobound.DeadlineReader
	dlW          *iobound.DeadlineWriter
	bounds       transport.CarrierBounds
	events       transport.EventSink
	advBytes     []byte
	stderrSent   int
	bytesRead    int64
	bytesWritten int64
	closed       bool
	closeOnce    sync.Once
	closeErr     error
}

func openStatelessHelperConversation(
	ctx context.Context,
	helperName string,
	svc transport.Service,
	rawDest string,
	proc transport.RunningProcess,
	bounds transport.CarrierBounds,
	events transport.EventSink,
) (transport.Conversation, error) {
	c := &statelessHelperConversation{
		meta: transport.CarrierMetadata{
			Carrier:     helperName,
			Destination: urlpolicy.RedactURL(rawDest),
			Kind:        transport.ConversationStateless,
			Service:     svc,
		},
		rawDest: rawDest,
		proc:    proc,
		dlR: iobound.NewDeadlineReader(proc.Stdout(), iobound.ReaderOptions{
			Persistent:  true,
			OwnedCloser: proc,
		}),
		dlW: iobound.NewDeadlineWriter(proc.Stdin(), iobound.WriterOptions{
			Persistent:  true,
			OwnedCloser: proc,
		}),
		bounds: bounds,
		events: events,
	}
	if svc == transport.ServiceUploadPack {
		adv, err := c.readPktFramesUntil(ctx, "advertisement", false)
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		c.advBytes = adv
	}
	return c, nil
}

func (c *statelessHelperConversation) flushStderr() {
	raw := c.proc.Stderr()
	c.stderrMu.Lock()
	if len(raw) <= c.stderrSent {
		c.stderrMu.Unlock()
		return
	}
	delta := slices.Clone(raw[c.stderrSent:])
	c.stderrSent = len(raw)
	c.stderrMu.Unlock()
	if c.events != nil {
		if fn, ok := c.events.(transport.EventSinkFunc); !ok || fn != nil {
			redacted := credential.RedactText(urlpolicy.RedactInlineURLs(string(delta)))
			c.events.OnEvent(transport.Event{
				Kind:    transport.EventProgramMessage,
				Service: c.meta.Service,
				Carrier: c.meta.Carrier,
				Phase:   "stderr",
				Message: []byte(redacted),
			})
		}
	}
}

func (c *statelessHelperConversation) Kind() transport.ConversationKind {
	return transport.ConversationStateless
}
func (c *statelessHelperConversation) Metadata() transport.CarrierMetadata { return c.meta }
func (c *statelessHelperConversation) Advertisement() io.Reader            { return bytes.NewReader(c.advBytes) }
func (c *statelessHelperConversation) Reader() io.Reader                   { return nil }
func (c *statelessHelperConversation) Writer() io.Writer                   { return nil }

func (c *statelessHelperConversation) Round(ctx context.Context, req transport.RoundRequest) (io.ReadCloser, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in stateless Conversation.Round is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "round", c.rawDest, "stateless helper conversation is closed", nil)
	}
	if req.Body == nil {
		return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "round", c.rawDest, "nil RoundRequest.Body", nil)
	}
	reqBytes, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "round", c.rawDest, "failed reading stateless request body", err)
	}
	if c.bytesWritten+int64(len(reqBytes)) > c.bounds.MaxRequestBytes {
		cerr := transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "round", c.rawDest, "stateless helper request exceeded MaxRequestBytes", nil)
		cerr.Bound = transport.CarrierLimitRequestBytes
		cerr.Limit = c.bounds.MaxRequestBytes
		cerr.Observed = c.bytesWritten + int64(len(reqBytes))
		return nil, cerr
	}
	if len(reqBytes) < 4 || string(reqBytes[len(reqBytes)-4:]) != "0000" {
		return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "round", c.rawDest, "stateless helper request must end in flush packet (0000)", nil)
	}
	if c.bounds.IdleTimeout <= 0 {
		cerr := transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "round", c.rawDest, "zero CarrierBounds.IdleTimeout permits no waiting", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = c.bounds.IdleTimeout
		return nil, cerr
	}
	wn, wErr := c.dlW.WriteContext(ctx, c.bounds.IdleTimeout, reqBytes)
	if wErr == nil && wn != len(reqBytes) {
		wErr = io.ErrShortWrite
	}
	if wErr != nil {
		c.flushStderr()
		if ctx.Err() != nil && (errors.Is(wErr, context.Canceled) || errors.Is(wErr, context.DeadlineExceeded)) {
			return nil, ctx.Err()
		}
		if errors.Is(wErr, iobound.ErrIdleTimeout) {
			cerr := transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "round", c.rawDest, "stateless helper write timed out", wErr)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = c.bounds.IdleTimeout
			return nil, cerr
		}
		return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "round", c.rawDest, "helper control write failed", wErr)
	}
	c.bytesWritten += int64(len(reqBytes))
	c.flushStderr()

	respBytes, err := c.readPktFramesUntil(ctx, "round", true)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(respBytes)), nil
}

// readPktFramesUntil reads pkt-line frames from `c.proc.Stdout`. When
// `untilResponseEnd == false` (initial v2 advertisement), it stops at and
// includes `0000` (flush). When `untilResponseEnd == true` (stateless round),
// it stops at `0002` (`response-end`), strips `0002` so the boundary never
// enters pack or archive bytes, and verifies that `0000` (or an `ERR ` / `NACK
// ` frame) preceded `0002`.
func (c *statelessHelperConversation) readPktFramesUntil(
	ctx context.Context,
	phase string,
	untilResponseEnd bool,
) ([]byte, error) {
	var out bytes.Buffer
	lastWasFlushOrTerminal := false

	readExact := func(dst []byte) error {
		off := 0
		for off < len(dst) {
			if c.bounds.IdleTimeout <= 0 {
				cerr := transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "zero CarrierBounds.IdleTimeout permits no waiting", nil)
				cerr.Bound = transport.CarrierLimitIdle
				cerr.IdleBound = c.bounds.IdleTimeout
				return cerr
			}
			rn, rErr := c.dlR.ReadContext(ctx, c.bounds.IdleTimeout, dst[off:])
			if rn > 0 {
				off += rn
				c.bytesRead += int64(rn)
				if c.bytesRead > c.bounds.MaxResponseBytes {
					cerr := transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "stateless helper response exceeded MaxResponseBytes", nil)
					cerr.Bound = transport.CarrierLimitResponseBytes
					cerr.Limit = c.bounds.MaxResponseBytes
					cerr.Observed = c.bytesRead
					return cerr
				}
			}
			if rErr != nil {
				if ctx.Err() != nil && (errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded)) {
					return ctx.Err()
				}
				if errors.Is(rErr, iobound.ErrIdleTimeout) {
					cerr := transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "stateless helper read timed out", rErr)
					cerr.Bound = transport.CarrierLimitIdle
					cerr.IdleBound = c.bounds.IdleTimeout
					return cerr
				}
				if off < len(dst) {
					c.flushStderr()
					if errors.Is(rErr, io.EOF) {
						return transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "truncated pkt-line frame on stateless helper stream", io.ErrUnexpectedEOF)
					}
					return transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "stateless helper read failed", rErr)
				}
			}
		}
		return nil
	}

	var hdr [4]byte
	for {
		if err := readExact(hdr[:]); err != nil {
			return nil, err
		}
		hdrStr := string(hdr[:])
		switch hdrStr {
		case "0000":
			out.Write(hdr[:])
			lastWasFlushOrTerminal = true
			if !untilResponseEnd {
				c.flushStderr()
				return out.Bytes(), nil
			}
		case "0001":
			if !untilResponseEnd {
				return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "unexpected delimiter packet 0001 in stateless advertisement", nil)
			}
			out.Write(hdr[:])
			lastWasFlushOrTerminal = false
		case "0002":
			if !untilResponseEnd {
				return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "unexpected response-end 0002 in stateless advertisement", nil)
			}
			if !lastWasFlushOrTerminal {
				return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "stateless helper response-end 0002 was not preceded by flush 0000", nil)
			}
			c.flushStderr()
			return out.Bytes(), nil
		case "0003":
			return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, "invalid pkt-line header 0003 on stateless helper stream", nil)
		default:
			pktLen, ok := parseHexLen4(hdr)
			if !ok || pktLen < 4 || pktLen > pktline.MaxPacketLength {
				return nil, transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, phase, c.rawDest, fmt.Sprintf("invalid pkt-line length %q on stateless helper stream", hdrStr), nil)
			}
			out.Write(hdr[:])
			payloadLen := pktLen - 4
			if payloadLen > 0 {
				payload := make([]byte, payloadLen)
				if err := readExact(payload); err != nil {
					return nil, err
				}
				out.Write(payload)
				lastWasFlushOrTerminal = bytes.HasPrefix(payload, []byte("ERR ")) ||
					bytes.HasPrefix(payload, []byte("NACK ")) ||
					(len(payload) > 0 && payload[0] == 3)
			} else {
				lastWasFlushOrTerminal = false
			}
		}
	}
}

func parseHexLen4(hdr [4]byte) (int, bool) {
	v := 0
	for i := range 4 {
		c := hdr[i]
		var nib int
		switch {
		case c >= '0' && c <= '9':
			nib = int(c - '0')
		case c >= 'a' && c <= 'f':
			nib = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			nib = int(c-'A') + 10
		default:
			return 0, false
		}
		v = (v << 4) | nib
	}
	return v, true
}

func (c *statelessHelperConversation) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		// After stateless-connect handoff, close stdin WITHOUT sending a helper control
		// blank line.
		_ = c.proc.Stdin().Close()
		code, waitErr, timedOut := transport.WaitHelperProcessBounded(context.Background(), c.proc, c.bounds.IdleTimeout)
		_ = c.proc.Close()
		c.dlR.JoinInFlight()
		c.dlW.JoinInFlight()
		c.flushStderr()
		if timedOut {
			cerr := transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "close", c.rawDest, "timed out waiting for stateless helper exit", waitErr)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = c.bounds.IdleTimeout
			c.closeErr = cerr
			return
		}
		if waitErr != nil || code != 0 {
			cerr := transport.NewCarrierFailureError(c.meta.Carrier, transport.ConversationStateless, "close", c.rawDest, "stateless helper exited unsuccessfully", waitErr)
			cerr.ExitCode = code
			cerr.HasExitCode = true
			c.closeErr = cerr
		}
	})
	return c.closeErr
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}
