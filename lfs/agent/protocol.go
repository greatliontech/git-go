package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ZeroActionExpiry is the wire timestamp sentinel emitted in `expires_at` when
// an action carries no absolute expiration time.
const ZeroActionExpiry = "0001-01-01T00:00:00Z"

// Operation identifies the direction of a custom transfer agent session
// (`upload` or `download`).
type Operation string

const (
	// OperationUpload identifies an upload custom transfer agent session.
	OperationUpload Operation = "upload"
	// OperationDownload identifies a download custom transfer agent session.
	OperationDownload Operation = "download"
)

// Valid reports whether op is `"upload"` or `"download"`.
func (op Operation) Valid() bool {
	return op == OperationUpload || op == OperationDownload
}

// String returns `"upload"` or `"download"`.
func (op Operation) String() string { return string(op) }

// Bounds configures finite control-line, aggregate byte, message-count, stderr,
// idle, and termination wait limits for custom transfer agent sessions.
type Bounds struct {
	MaxLineBytes     int64
	MaxTotalBytes    int64
	MaxMessages      int64
	MaxStderrBytes   int64
	IdleTimeout      time.Duration
	TerminateTimeout time.Duration
}

// DefaultBounds returns finite [Bounds] (`MaxLineBytes: 1 MiB`,
// `MaxTotalBytes: 64 MiB`, `MaxMessages: 1_000_000`, `MaxStderrBytes: 64 KiB`,
// `IdleTimeout: 60s`, `TerminateTimeout: 10s`).
func DefaultBounds() Bounds {
	return Bounds{
		MaxLineBytes:     1 << 20,
		MaxTotalBytes:    64 << 20,
		MaxMessages:      1_000_000,
		MaxStderrBytes:   64 << 10,
		IdleTimeout:      60 * time.Second,
		TerminateTimeout: 10 * time.Second,
	}
}

// ValidateBounds checks that b carries non-negative bounds with MaxTotalBytes
// >= MaxLineBytes. Zero values carry literal zero semantics and trigger
// [ErrLimitExceeded] on non-empty traffic.
func ValidateBounds(op string, b Bounds) error {
	if b.MaxLineBytes < 0 {
		return &InvalidOptionsError{Op: op, Option: "Bounds.MaxLineBytes", Reason: "MaxLineBytes must be non-negative"}
	}
	if b.MaxTotalBytes < 0 || b.MaxTotalBytes < b.MaxLineBytes {
		return &InvalidOptionsError{Op: op, Option: "Bounds.MaxTotalBytes", Reason: "MaxTotalBytes must be >= MaxLineBytes"}
	}
	if b.MaxMessages < 0 {
		return &InvalidOptionsError{Op: op, Option: "Bounds.MaxMessages", Reason: "MaxMessages must be non-negative"}
	}
	if b.MaxStderrBytes < 0 {
		return &InvalidOptionsError{Op: op, Option: "Bounds.MaxStderrBytes", Reason: "MaxStderrBytes must be non-negative"}
	}
	if b.IdleTimeout < 0 {
		return &InvalidOptionsError{Op: op, Option: "Bounds.IdleTimeout", Reason: "IdleTimeout must be non-negative"}
	}
	if b.TerminateTimeout < 0 {
		return &InvalidOptionsError{Op: op, Option: "Bounds.TerminateTimeout", Reason: "TerminateTimeout must be non-negative"}
	}
	return nil
}

// ValidateOID verifies that oid is a 64-character lowercase ASCII hexadecimal
// SHA-256 digest without a `sha256:` prefix.
func ValidateOID(op, oid string) error {
	if len(oid) != 64 {
		return &InvalidOptionsError{
			Op:     op,
			Option: "OID",
			Value:  oid,
			Reason: "agent oid must be 64 lowercase hexadecimal digits without prefix",
		}
	}
	for i := 0; i < 64; i++ {
		c := oid[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return &InvalidOptionsError{
				Op:     op,
				Option: "OID",
				Value:  oid,
				Reason: "agent oid must contain only lowercase ASCII hex digits 0-9a-f",
			}
		}
	}
	return nil
}

// Action represents the optional batch action passed to a custom transfer agent
// on an item request (`null` when nil in standalone mode).
type Action struct {
	Href      string
	Header    map[string]string
	ExpiresAt time.Time
	ExpiresIn int64
}

// WireError represents the `{code, message}` error object exchanged in `init`
// and `complete` replies.
type WireError struct {
	Code    int
	HasCode bool
	Message string
}

// InitRequest represents an `"init"` handshake message.
type InitRequest struct {
	Operation           Operation
	Remote              string
	Concurrent          bool
	ConcurrentTransfers int
}

// ItemRequest represents an `"upload"` or `"download"` item request.
type ItemRequest struct {
	Event  Operation
	OID    string
	Size   int64
	Path   string  // non-empty for upload only; omitted on download
	Action *Action // nil encodes as JSON `null` (standalone mode)
}

// ProgressEvent represents a `"progress"` reply line.
type ProgressEvent struct {
	OID            string
	BytesSoFar     int64
	BytesSinceLast int64
}

// CompleteEvent represents a `"complete"` reply line.
type CompleteEvent struct {
	OID   string
	Path  string
	Error *WireError
}

// EncodeJSONString appends s as a JSON string literal obeying the exact custom
// agent escaping rules (`\"`, `\\`, `\b`, `\f`, `\n`, `\r`, `\t`, lowercase
// `\u00xx` for other bytes `< 0x20`,
// `\u003c`/`\u003e`/`\u0026`/`\u2028`/`\u2029`, and unescaped valid UTF-8
// otherwise).
func EncodeJSONString(dst *bytes.Buffer, s string) error {
	if !utf8.ValidString(s) {
		return &InvalidOptionsError{
			Op:     "encode-json",
			Option: "String",
			Reason: "agent JSON string is not valid UTF-8",
		}
	}
	dst.WriteByte('"')
	const hexDigits = "0123456789abcdef"
	for i := 0; i < len(s); {
		r, width := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '"':
			dst.WriteString(`\"`)
		case '\\':
			dst.WriteString(`\\`)
		case '\b':
			dst.WriteString(`\b`)
		case '\f':
			dst.WriteString(`\f`)
		case '\n':
			dst.WriteString(`\n`)
		case '\r':
			dst.WriteString(`\r`)
		case '\t':
			dst.WriteString(`\t`)
		case '<':
			dst.WriteString(`\u003c`)
		case '>':
			dst.WriteString(`\u003e`)
		case '&':
			dst.WriteString(`\u0026`)
		case '\u2028':
			dst.WriteString(`\u2028`)
		case '\u2029':
			dst.WriteString(`\u2029`)
		default:
			if r < 0x20 {
				dst.WriteString(`\u00`)
				dst.WriteByte(hexDigits[(r>>4)&0x0f])
				dst.WriteByte(hexDigits[r&0x0f])
			} else {
				dst.WriteString(s[i : i+width])
			}
		}
		i += width
	}
	dst.WriteByte('"')
	return nil
}

// FormatInitLine encodes `req` as a compact LF-terminated `init` line with keys
// strictly in `event`, `operation`, `remote`, `concurrent`,
// `concurrenttransfers` order.
func FormatInitLine(req InitRequest, standaloneFileWire bool) ([]byte, error) {
	if !req.Operation.Valid() {
		return nil, &InvalidOptionsError{Op: "init", Option: "Operation", Value: string(req.Operation), Reason: "operation must be upload or download"}
	}
	if req.Remote == "" || !utf8.ValidString(req.Remote) {
		return nil, &InvalidOptionsError{Op: "init", Option: "Remote", Reason: "remote must be non-empty valid UTF-8"}
	}
	if req.ConcurrentTransfers < 0 {
		return nil, &InvalidOptionsError{Op: "init", Option: "ConcurrentTransfers", Reason: "ConcurrentTransfers must be non-negative"}
	}
	concurrent := req.Concurrent
	if standaloneFileWire {
		concurrent = false
	}

	var b bytes.Buffer
	b.WriteString(`{"event":"init","operation":`)
	if err := EncodeJSONString(&b, req.Operation.String()); err != nil {
		return nil, err
	}
	b.WriteString(`,"remote":`)
	if err := EncodeJSONString(&b, req.Remote); err != nil {
		return nil, err
	}
	b.WriteString(`,"concurrent":`)
	if concurrent {
		b.WriteString("true")
	} else {
		b.WriteString("false")
	}
	b.WriteString(`,"concurrenttransfers":`)
	b.WriteString(strconv.Itoa(req.ConcurrentTransfers))
	b.WriteString("}\n")
	return b.Bytes(), nil
}

// FormatInitReplyLine encodes `{}\n` when `wErr == nil`, or `{"error":...}\n`
// otherwise.
func FormatInitReplyLine(wErr *WireError, standaloneFileWire bool) ([]byte, error) {
	if wErr == nil {
		return []byte("{}\n"), nil
	}
	var b bytes.Buffer
	b.WriteString(`{"error":`)
	if err := encodeWireError(&b, *wErr, standaloneFileWire); err != nil {
		return nil, err
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}

func encodeWireError(b *bytes.Buffer, wErr WireError, standaloneFileWire bool) error {
	if !utf8.ValidString(wErr.Message) {
		return &InvalidOptionsError{Op: "error", Option: "Message", Reason: "error message is not valid UTF-8"}
	}
	b.WriteByte('{')
	if !standaloneFileWire {
		b.WriteString(`"code":`)
		b.WriteString(strconv.Itoa(wErr.Code))
		b.WriteString(`,"message":`)
	} else {
		b.WriteString(`"message":`)
	}
	if err := EncodeJSONString(b, wErr.Message); err != nil {
		return err
	}
	b.WriteByte('}')
	return nil
}

// FormatItemRequestLine encodes `req` as a compact LF-terminated `upload` or
// `download` line with keys in exact specification order, refusing invalid
// UTF-8 paths before emitting any wire bytes.
func FormatItemRequestLine(req ItemRequest) ([]byte, error) {
	if !req.Event.Valid() {
		return nil, &InvalidOptionsError{Op: "request", Option: "Event", Value: string(req.Event), Reason: "event must be upload or download"}
	}
	if err := ValidateOID("request", req.OID); err != nil {
		return nil, err
	}
	if req.Size < 0 {
		return nil, &InvalidOptionsError{Op: "request", Option: "Size", Reason: "size must be non-negative"}
	}
	if req.Event == OperationUpload {
		if req.Path == "" {
			return nil, &InvalidOptionsError{Op: "upload", Option: "Path", Reason: "upload request requires a non-empty file path"}
		}
		if !utf8.ValidString(req.Path) {
			return nil, &InvalidOptionsError{Op: "upload", Option: "Path", Reason: "upload path is not valid UTF-8"}
		}
	} else if req.Path != "" {
		return nil, &InvalidOptionsError{Op: "download", Option: "Path", Reason: "download request must not carry a destination path"}
	}

	var b bytes.Buffer
	b.WriteString(`{"event":`)
	if err := EncodeJSONString(&b, req.Event.String()); err != nil {
		return nil, err
	}
	b.WriteString(`,"oid":`)
	_ = EncodeJSONString(&b, req.OID)
	b.WriteString(`,"size":`)
	b.WriteString(strconv.FormatInt(req.Size, 10))
	if req.Event == OperationUpload {
		b.WriteString(`,"path":`)
		if err := EncodeJSONString(&b, req.Path); err != nil {
			return nil, err
		}
	}
	b.WriteString(`,"action":`)
	if req.Action == nil {
		b.WriteString("null")
	} else {
		if err := encodeActionObject(&b, *req.Action); err != nil {
			return nil, err
		}
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}

const maxActionExpiresIn int64 = 2147483647

func encodeActionObject(b *bytes.Buffer, act Action) error {
	if act.Href == "" || !utf8.ValidString(act.Href) {
		return &InvalidOptionsError{Op: "action", Option: "Href", Reason: "action href must be non-empty valid UTF-8"}
	}
	if act.ExpiresIn < -maxActionExpiresIn || act.ExpiresIn > maxActionExpiresIn {
		return &InvalidOptionsError{Op: "action", Option: "ExpiresIn", Reason: "action expires_in must be in [-2147483647, 2147483647]"}
	}
	b.WriteString(`{"href":`)
	if err := EncodeJSONString(b, act.Href); err != nil {
		return err
	}
	if len(act.Header) > 0 {
		keys := make([]string, 0, len(act.Header))
		for k := range act.Header {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		b.WriteString(`,"header":{`)
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := EncodeJSONString(b, k); err != nil {
				return err
			}
			b.WriteByte(':')
			if err := EncodeJSONString(b, act.Header[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	}
	b.WriteString(`,"expires_at":`)
	expAt := ZeroActionExpiry
	if !act.ExpiresAt.IsZero() {
		expAt = act.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	_ = EncodeJSONString(b, expAt)
	if act.ExpiresIn != 0 {
		b.WriteString(`,"expires_in":`)
		b.WriteString(strconv.FormatInt(act.ExpiresIn, 10))
	}
	b.WriteByte('}')
	return nil
}

// FormatProgressLine encodes `ev` as a compact LF-terminated `progress` line.
func FormatProgressLine(ev ProgressEvent) ([]byte, error) {
	if err := ValidateOID("progress", ev.OID); err != nil {
		return nil, err
	}
	if ev.BytesSoFar < 0 || ev.BytesSinceLast < 0 {
		return nil, &InvalidOptionsError{Op: "progress", Option: "Bytes", Reason: "progress byte counts must be non-negative"}
	}
	var b bytes.Buffer
	b.WriteString(`{"event":"progress","oid":`)
	_ = EncodeJSONString(&b, ev.OID)
	b.WriteString(`,"bytesSoFar":`)
	b.WriteString(strconv.FormatInt(ev.BytesSoFar, 10))
	b.WriteString(`,"bytesSinceLast":`)
	b.WriteString(strconv.FormatInt(ev.BytesSinceLast, 10))
	b.WriteString("}\n")
	return b.Bytes(), nil
}

// FormatCompleteLine encodes `ev` as a compact LF-terminated `complete` line
// with keys strictly in `event`, `oid`, optional `path`, optional `error`
// order.
func FormatCompleteLine(ev CompleteEvent, standaloneFileWire bool) ([]byte, error) {
	if err := ValidateOID("complete", ev.OID); err != nil {
		return nil, err
	}
	if ev.Path != "" && ev.Error != nil {
		return nil, &InvalidOptionsError{Op: "complete", Option: "Path", Reason: "complete reply cannot set both path and error"}
	}
	if ev.Path != "" && !utf8.ValidString(ev.Path) {
		return nil, &InvalidOptionsError{Op: "complete", Option: "Path", Reason: "complete path is not valid UTF-8"}
	}
	var b bytes.Buffer
	b.WriteString(`{"event":"complete","oid":`)
	_ = EncodeJSONString(&b, ev.OID)
	if ev.Path != "" {
		b.WriteString(`,"path":`)
		if err := EncodeJSONString(&b, ev.Path); err != nil {
			return nil, err
		}
	}
	if ev.Error != nil {
		b.WriteString(`,"error":`)
		if err := encodeWireError(&b, *ev.Error, standaloneFileWire); err != nil {
			return nil, err
		}
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}

// FormatTerminateLine returns `{"event":"terminate"}\n`.
func FormatTerminateLine() []byte {
	return []byte("{\"event\":\"terminate\"}\n")
}

// ============================================================================
// Bounded JSON Line Reader & Duplicate-Member Validator
// ============================================================================

type linePumpChunk struct {
	data []byte
	err  error
}

func isImmediateAgentReader(r io.Reader) bool {
	switch r.(type) {
	case *bytes.Reader, *bytes.Buffer, *strings.Reader:
		return true
	default:
		return false
	}
}

// LineReader reads LF-delimited UTF-8 JSON object lines within finite [Bounds]
// without closing caller-borrowed streams.
type LineReader struct {
	r           io.Reader
	br          *bufio.Reader
	immediate   bool
	bounds      Bounds
	totalRead   int64
	msgCount    int64
	avail       []byte
	pendingErr  error
	stickyErr   error
	pumpStarted bool
	inFlight    bool
	closed      bool
	reqCh       chan struct{}
	resCh       chan linePumpChunk
	stopCh      chan struct{}
	doneCh      chan struct{}
}

// NewLineReader constructs a bounded [*LineReader] over r.
func NewLineReader(r io.Reader, bounds Bounds) (*LineReader, error) {
	if r == nil {
		return nil, &InvalidOptionsError{Op: "line-reader", Option: "Reader", Reason: "nil input reader"}
	}
	if err := ValidateBounds("line-reader", bounds); err != nil {
		return nil, err
	}
	imm := isImmediateAgentReader(r)
	lr := &LineReader{
		r:         r,
		immediate: imm,
		bounds:    bounds,
	}
	if imm {
		lr.br = bufio.NewReaderSize(r, 8192)
	}
	return lr, nil
}

// Close stops any idle background line-reader pump without closing the
// underlying stream.
func (lr *LineReader) Close() error {
	if lr == nil || lr.closed {
		return nil
	}
	lr.closed = true
	if !lr.pumpStarted {
		return nil
	}
	close(lr.stopCh)
	if !lr.inFlight {
		<-lr.doneCh
		return nil
	}
	select {
	case <-lr.resCh:
		lr.inFlight = false
		<-lr.doneCh
	default:
	}
	return nil
}

func (lr *LineReader) closeAndJoin() {
	if lr == nil {
		return
	}
	_ = lr.Close()
	if lr.pumpStarted {
		<-lr.doneCh
	}
}

// TotalBytes returns the aggregate bytes read from the stream.
func (lr *LineReader) TotalBytes() int64 {
	if lr == nil {
		return 0
	}
	return lr.totalRead
}

// MessageCount returns the number of JSON messages read so far.
func (lr *LineReader) MessageCount() int64 {
	if lr == nil {
		return 0
	}
	return lr.msgCount
}

// ReadObjectLine reads one LF-terminated JSON object line within `lr.bounds`,
// validating UTF-8 and rejecting duplicate JSON object keys.
func (lr *LineReader) ReadObjectLine(ctx context.Context, agentName string) (map[string]json.RawMessage, bool, error) {
	if ctx == nil {
		panic("lfs/agent: nil context.Context in LineReader.ReadObjectLine is misuse")
	}
	if lr == nil || lr.r == nil {
		return nil, false, &InvalidOptionsError{Op: "read", Option: "LineReader", Reason: "nil LineReader"}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if lr.closed {
		return nil, false, &FailedError{
			Op:      "read",
			Agent:   agentName,
			Message: io.ErrClosedPipe.Error(),
			Cause:   io.ErrClosedPipe,
		}
	}
	if lr.stickyErr != nil {
		return nil, false, lr.stickyErr
	}

	rawLine, eof, err := lr.readBoundedLine(ctx, agentName)
	if err != nil || eof {
		return nil, eof, err
	}

	if lr.msgCount+1 > lr.bounds.MaxMessages {
		return nil, false, &LimitExceededError{
			Op:          "read",
			LimitName:   "MaxMessages",
			Limit:       lr.bounds.MaxMessages,
			Observed:    lr.msgCount + 1,
			HasObserved: true,
			Reason:      "agent control message count exceeded MaxMessages",
		}
	}
	lr.msgCount++

	if !utf8.Valid(rawLine) {
		return nil, false, &FailedError{
			Op:      "decode",
			Agent:   agentName,
			Message: "agent JSON line is not valid UTF-8",
		}
	}
	fields, err := decodeSingleJSONObjectNoDup(rawLine, agentName)
	if err != nil {
		return nil, false, err
	}
	return fields, false, nil
}

func (lr *LineReader) ensurePump() {
	if lr.pumpStarted {
		return
	}
	lr.pumpStarted = true
	lr.reqCh = make(chan struct{}, 1)
	lr.resCh = make(chan linePumpChunk, 1)
	lr.stopCh = make(chan struct{})
	lr.doneCh = make(chan struct{})
	r := lr.r
	reqCh := lr.reqCh
	resCh := lr.resCh
	stopCh := lr.stopCh
	doneCh := lr.doneCh
	go func() {
		defer close(doneCh)
		var scratch [4096]byte
		for {
			select {
			case <-stopCh:
				return
			case <-reqCh:
			}
			n, err := r.Read(scratch[:])
			var chunk []byte
			if n > 0 {
				chunk = bytes.Clone(scratch[:n])
			}
			resCh <- linePumpChunk{data: chunk, err: err}
			if err != nil {
				return
			}
		}
	}()
}

func (lr *LineReader) readNextByte(ctx context.Context) (byte, error) {
	if lr.immediate {
		return lr.br.ReadByte()
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for len(lr.avail) == 0 {
		if lr.pendingErr != nil {
			err := lr.pendingErr
			lr.pendingErr = nil
			return 0, err
		}
		if lr.bounds.IdleTimeout <= 0 {
			return 0, &LimitExceededError{
				Op:        "read",
				LimitName: "IdleTimeout",
				Limit:     0,
				Reason:    "zero IdleTimeout permits no waiting on blocking stream",
			}
		}
		lr.ensurePump()
		if !lr.inFlight {
			lr.inFlight = true
			lr.reqCh <- struct{}{}
		}
		if timer == nil {
			timer = time.NewTimer(lr.bounds.IdleTimeout)
		}
		select {
		case res := <-lr.resCh:
			lr.inFlight = false
			lr.avail = res.data
			lr.pendingErr = res.err
		case <-ctx.Done():
			lr.stickyErr = ctx.Err()
			return 0, lr.stickyErr
		case <-timer.C:
			timer = nil
			lr.stickyErr = &LimitExceededError{
				Op:        "read",
				LimitName: "IdleTimeout",
				Limit:     lr.bounds.IdleTimeout.Milliseconds(),
				Reason:    "agent control line read exceeded IdleTimeout",
			}
			return 0, lr.stickyErr
		}
	}
	b := lr.avail[0]
	lr.avail = lr.avail[1:]
	return b, nil
}

func (lr *LineReader) readBoundedLine(ctx context.Context, agentName string) ([]byte, bool, error) {
	var buf []byte
	for {
		b, rErr := lr.readNextByte(ctx)
		if rErr != nil {
			var limErr *LimitExceededError
			if errors.As(rErr, &limErr) || errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
				return nil, false, rErr
			}
			if errors.Is(rErr, io.EOF) {
				if len(buf) == 0 {
					return nil, true, nil
				}
				return nil, false, &FailedError{
					Op:      "read",
					Agent:   agentName,
					Message: "premature EOF without terminating LF on agent control line",
				}
			}
			return nil, false, &FailedError{
				Op:      "read",
				Agent:   agentName,
				Message: rErr.Error(),
				Cause:   rErr,
			}
		}
		if int64(len(buf)+1) > lr.bounds.MaxLineBytes {
			return nil, false, &LimitExceededError{
				Op:          "read",
				LimitName:   "MaxLineBytes",
				Limit:       lr.bounds.MaxLineBytes,
				Observed:    int64(len(buf) + 1),
				HasObserved: true,
				Reason:      "agent JSON line exceeded MaxLineBytes",
			}
		}
		if lr.totalRead+1 > lr.bounds.MaxTotalBytes {
			return nil, false, &LimitExceededError{
				Op:          "read",
				LimitName:   "MaxTotalBytes",
				Limit:       lr.bounds.MaxTotalBytes,
				Observed:    lr.totalRead + 1,
				HasObserved: true,
				Reason:      "agent output exceeded MaxTotalBytes",
			}
		}
		lr.totalRead++
		if b == '\n' {
			return buf, false, nil
		}
		buf = append(buf, b)
	}
}

func decodeSingleJSONObjectNoDup(raw []byte, agentName string) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, &FailedError{Op: "decode", Agent: agentName, Message: "empty agent JSON line"}
	}
	if err := checkNoDuplicateJSONKeys(raw, agentName); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, &FailedError{
			Op:      "decode",
			Agent:   agentName,
			Message: "malformed JSON object on agent line",
			Cause:   err,
		}
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, &FailedError{
			Op:      "decode",
			Agent:   agentName,
			Message: "trailing tokens after JSON object on agent line",
		}
	}
	return obj, nil
}

func checkNoDuplicateJSONKeys(raw []byte, agentName string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var walkValue func() error
	walkValue = func() error {
		tok, err := dec.Token()
		if err != nil {
			return &FailedError{Op: "decode", Agent: agentName, Message: "invalid JSON syntax", Cause: err}
		}
		delim, isDelim := tok.(json.Delim)
		if !isDelim {
			return nil
		}
		switch delim {
		case '{':
			seen := make(map[string]struct{})
			for dec.More() {
				kt, kErr := dec.Token()
				if kErr != nil {
					return &FailedError{Op: "decode", Agent: agentName, Message: "invalid JSON object key", Cause: kErr}
				}
				key, ok := kt.(string)
				if !ok {
					return &FailedError{Op: "decode", Agent: agentName, Message: "non-string JSON object key"}
				}
				if _, dup := seen[key]; dup {
					return &FailedError{
						Op:      "decode",
						Agent:   agentName,
						Message: fmt.Sprintf("duplicate JSON object member %q", key),
					}
				}
				seen[key] = struct{}{}
				if err := walkValue(); err != nil {
					return err
				}
			}
			endTok, eErr := dec.Token()
			if eErr != nil || endTok != json.Delim('}') {
				return &FailedError{Op: "decode", Agent: agentName, Message: "unclosed JSON object"}
			}
		case '[':
			for dec.More() {
				if err := walkValue(); err != nil {
					return err
				}
			}
			endTok, eErr := dec.Token()
			if eErr != nil || endTok != json.Delim(']') {
				return &FailedError{Op: "decode", Agent: agentName, Message: "unclosed JSON array"}
			}
		}
		return nil
	}

	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return &FailedError{Op: "decode", Agent: agentName, Message: "agent line must be a JSON object"}
	}
	seenTop := make(map[string]struct{})
	for dec.More() {
		kt, kErr := dec.Token()
		if kErr != nil {
			return &FailedError{Op: "decode", Agent: agentName, Message: "invalid JSON key", Cause: kErr}
		}
		key, ok := kt.(string)
		if !ok {
			return &FailedError{Op: "decode", Agent: agentName, Message: "non-string JSON key"}
		}
		if _, dup := seenTop[key]; dup {
			return &FailedError{
				Op:      "decode",
				Agent:   agentName,
				Message: fmt.Sprintf("duplicate JSON member %q", key),
			}
		}
		seenTop[key] = struct{}{}
		if err := walkValue(); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return &FailedError{Op: "decode", Agent: agentName, Message: "unclosed top-level JSON object"}
	}
	return nil
}

func decodeWireErrorField(raw json.RawMessage, agentName string) (*WireError, error) {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	obj, err := decodeSingleJSONObjectNoDup(raw, agentName)
	if err != nil {
		return nil, err
	}
	msgRaw, hasMsg := obj["message"]
	if !hasMsg {
		return nil, &FailedError{Op: "decode", Agent: agentName, Message: "agent error object missing string message"}
	}
	var msg string
	if err := json.Unmarshal(msgRaw, &msg); err != nil {
		return nil, &FailedError{Op: "decode", Agent: agentName, Message: "agent error message must be a string", Cause: err}
	}
	code := 0
	codeRaw, hasCode := obj["code"]
	if hasCode {
		c, cErr := parseJSONInt(codeRaw)
		if cErr != nil {
			return nil, &FailedError{Op: "decode", Phase: "decode", Agent: agentName, Message: "agent error code must be an integer", Cause: cErr}
		}
		code = int(c)
	}
	return &WireError{Code: code, HasCode: hasCode, Message: msg}, nil
}

func parseJSONInt(raw json.RawMessage) (int64, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var n json.Number
	if err := dec.Decode(&n); err != nil {
		return 0, err
	}
	return strconv.ParseInt(n.String(), 10, 64)
}

// ParseReplyMessage decodes a reply line from an agent after `init` into either
// a [*ProgressEvent] or [*CompleteEvent].
func ParseReplyMessage(fields map[string]json.RawMessage, agentName string) (*ProgressEvent, *CompleteEvent, error) {
	evRaw, ok := fields["event"]
	if !ok {
		return nil, nil, &FailedError{Op: "decode", Agent: agentName, Message: "agent reply missing event field"}
	}
	var event string
	if err := json.Unmarshal(evRaw, &event); err != nil {
		return nil, nil, &FailedError{Op: "decode", Agent: agentName, Message: "agent event must be a string", Cause: err}
	}

	oidRaw, ok := fields["oid"]
	if !ok {
		return nil, nil, &FailedError{Op: event, Agent: agentName, Message: "agent reply missing oid field"}
	}
	var oid string
	if err := json.Unmarshal(oidRaw, &oid); err != nil || ValidateOID(event, oid) != nil {
		return nil, nil, &FailedError{Op: event, Agent: agentName, Message: "agent reply carries invalid oid"}
	}

	switch event {
	case "progress":
		bsfRaw, ok1 := fields["bytesSoFar"]
		bslRaw, ok2 := fields["bytesSinceLast"]
		if !ok1 || !ok2 {
			return nil, nil, &FailedError{Op: "progress", Agent: agentName, OID: oid, Message: "progress reply missing bytesSoFar or bytesSinceLast"}
		}
		bsf, err1 := parseJSONInt(bsfRaw)
		bsl, err2 := parseJSONInt(bslRaw)
		if err1 != nil || err2 != nil || bsf < 0 || bsl < 0 {
			return nil, nil, &FailedError{Op: "progress", Agent: agentName, OID: oid, Message: "progress byte counts must be non-negative integers"}
		}
		return &ProgressEvent{
			OID:            oid,
			BytesSoFar:     bsf,
			BytesSinceLast: bsl,
		}, nil, nil

	case "complete":
		var path string
		if pathRaw, hasPath := fields["path"]; hasPath && string(bytes.TrimSpace(pathRaw)) != "null" {
			if err := json.Unmarshal(pathRaw, &path); err != nil || !utf8.ValidString(path) {
				return nil, nil, &FailedError{Op: "complete", Agent: agentName, OID: oid, Message: "complete path must be a valid UTF-8 string"}
			}
		}
		var wErr *WireError
		if errRaw, hasErr := fields["error"]; hasErr {
			var dErr error
			wErr, dErr = decodeWireErrorField(errRaw, agentName)
			if dErr != nil {
				return nil, nil, dErr
			}
		}
		return nil, &CompleteEvent{
			OID:   oid,
			Path:  path,
			Error: wErr,
		}, nil

	default:
		return nil, nil, &FailedError{
			Op:      "decode",
			Agent:   agentName,
			OID:     oid,
			Message: fmt.Sprintf("unexpected agent reply event %q", event),
		}
	}
}

// ============================================================================
// Symmetric Custom-Transfer-Agent Server Handler Loop
// ============================================================================

// ProgressReporter emits `"progress"` lines for the active item during
// [ServerHandler.Transfer].
type ProgressReporter func(bytesSoFar, bytesSinceLast int64) error

// ServerItemResult describes the completion of one item handled by
// [ServerHandler.Transfer].
type ServerItemResult struct {
	DownloadPath string // required for successful download; empty for upload
	Error        *WireError
}

// ServerHandler serves custom transfer agent `init` and item (`upload` /
// `download`) requests inside [Serve].
type ServerHandler interface {
	Init(ctx context.Context, req InitRequest) *WireError
	Transfer(ctx context.Context, req ItemRequest, report ProgressReporter) (ServerItemResult, error)
}

// ServeOptions configures [Serve] using plain scalar fields paired with
// [DefaultServeOptions].
type ServeOptions struct {
	AgentName          string
	Bounds             Bounds
	StandaloneFileWire bool
}

// DefaultServeOptions returns [ServeOptions] initialized with [DefaultBounds].
func DefaultServeOptions() ServeOptions {
	return ServeOptions{
		AgentName: "agent-server",
		Bounds:    DefaultBounds(),
	}
}

// Serve runs the symmetric custom-transfer-agent handler loop over `r` and `w`.
func Serve(ctx context.Context, r io.Reader, w io.Writer, handler ServerHandler, opts ServeOptions) error {
	if ctx == nil {
		panic("lfs/agent: nil context.Context in Serve is misuse")
	}
	if r == nil {
		return &InvalidOptionsError{Op: "serve", Option: "Reader", Reason: "nil input reader"}
	}
	if w == nil {
		return &InvalidOptionsError{Op: "serve", Option: "Writer", Reason: "nil output writer"}
	}
	if handler == nil {
		return &InvalidOptionsError{Op: "serve", Option: "Handler", Reason: "nil ServerHandler"}
	}
	if err := ValidateBounds("serve", opts.Bounds); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	agentName := opts.AgentName
	if agentName == "" {
		agentName = "agent-server"
	}
	lr, err := NewLineReader(r, opts.Bounds)
	if err != nil {
		return err
	}
	defer func() { _ = lr.Close() }()

	var writeMu sync.Mutex
	var bytesOut int64
	writeLine := func(line []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if int64(len(line)) > opts.Bounds.MaxLineBytes {
			return &LimitExceededError{
				Op:          "serve-write",
				LimitName:   "MaxLineBytes",
				Limit:       opts.Bounds.MaxLineBytes,
				Observed:    int64(len(line)),
				HasObserved: true,
				Reason:      "emitted agent JSON line exceeded MaxLineBytes",
			}
		}
		if bytesOut+int64(len(line)) > opts.Bounds.MaxTotalBytes {
			return &LimitExceededError{
				Op:          "serve-write",
				LimitName:   "MaxTotalBytes",
				Limit:       opts.Bounds.MaxTotalBytes,
				Observed:    bytesOut + int64(len(line)),
				HasObserved: true,
				Reason:      "emitted agent output exceeded MaxTotalBytes",
			}
		}
		n, wErr := w.Write(line)
		bytesOut += int64(n)
		return wErr
	}

	// Step 1: Require a single valid `init` handshake first.
	initFields, eof, err := lr.ReadObjectLine(ctx, agentName)
	if err != nil {
		return err
	}
	if eof {
		return &FailedError{Op: "serve-init", Agent: agentName, Message: "EOF before init handshake"}
	}
	initReq, err := parseServerInitRequest(initFields, agentName)
	if err != nil {
		return err
	}
	initWireErr := handler.Init(ctx, initReq)
	replyBytes, err := FormatInitReplyLine(initWireErr, opts.StandaloneFileWire)
	if err != nil {
		return err
	}
	if err := writeLine(replyBytes); err != nil {
		return err
	}
	if initWireErr != nil {
		return nil
	}

	// Step 2: Process sequential item requests until `terminate`.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		fields, eof, rErr := lr.ReadObjectLine(ctx, agentName)
		if rErr != nil {
			return rErr
		}
		if eof {
			return &FailedError{Op: "serve", Agent: agentName, Message: "EOF before terminate event"}
		}

		evRaw, hasEv := fields["event"]
		if !hasEv {
			return &FailedError{Op: "serve", Agent: agentName, Message: "request missing event field"}
		}
		var evName string
		if err := json.Unmarshal(evRaw, &evName); err != nil {
			return &FailedError{Op: "serve", Agent: agentName, Message: "request event must be string", Cause: err}
		}
		if evName == "terminate" {
			return nil
		}
		if evName == "init" {
			return &FailedError{Op: "serve", Agent: agentName, Message: "duplicate init event"}
		}

		itemReq, err := parseServerItemRequest(evName, fields, agentName)
		if err != nil {
			return err
		}
		if itemReq.Event != initReq.Operation {
			return &FailedError{
				Op:      "serve",
				Agent:   agentName,
				OID:     itemReq.OID,
				Size:    itemReq.Size,
				Message: fmt.Sprintf("item event %q does not match session operation %q", itemReq.Event, initReq.Operation),
			}
		}

		var itemFinished bool
		reportFn := ProgressReporter(func(bytesSoFar, bytesSinceLast int64) error {
			writeMu.Lock()
			done := itemFinished
			writeMu.Unlock()
			if done {
				return &InvalidOptionsError{Op: "progress", Option: "ProgressReporter", Reason: "progress reported after item completion"}
			}
			pLine, fErr := FormatProgressLine(ProgressEvent{
				OID:            itemReq.OID,
				BytesSoFar:     bytesSoFar,
				BytesSinceLast: bytesSinceLast,
			})
			if fErr != nil {
				return fErr
			}
			return writeLine(pLine)
		})

		itemRes, hErr := handler.Transfer(ctx, itemReq, reportFn)
		writeMu.Lock()
		itemFinished = true
		writeMu.Unlock()
		if hErr != nil {
			if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) {
				return hErr
			}
			itemRes = ServerItemResult{
				Error: &WireError{Code: 1, Message: RedactText(hErr.Error())},
			}
		}

		var comp CompleteEvent
		comp.OID = itemReq.OID
		if itemRes.Error != nil {
			comp.Error = &WireError{
				Code:    itemRes.Error.Code,
				Message: RedactText(itemRes.Error.Message),
			}
		} else if itemReq.Event == OperationDownload {
			if itemRes.DownloadPath == "" {
				comp.Error = &WireError{Code: 1, Message: "download handler returned empty file path"}
			} else {
				comp.Path = itemRes.DownloadPath
			}
		}

		cLine, err := FormatCompleteLine(comp, opts.StandaloneFileWire)
		if err != nil {
			return err
		}
		if err := writeLine(cLine); err != nil {
			return err
		}
	}
}

func parseServerInitRequest(fields map[string]json.RawMessage, agentName string) (InitRequest, error) {
	var ev string
	if raw, ok := fields["event"]; !ok || json.Unmarshal(raw, &ev) != nil || ev != "init" {
		return InitRequest{}, &FailedError{Op: "serve-init", Agent: agentName, Message: "first message must be event=\"init\""}
	}
	var opStr string
	if raw, ok := fields["operation"]; !ok || json.Unmarshal(raw, &opStr) != nil || !Operation(opStr).Valid() {
		return InitRequest{}, &FailedError{Op: "serve-init", Agent: agentName, Message: "init operation must be upload or download"}
	}
	var remote string
	if raw, ok := fields["remote"]; !ok || json.Unmarshal(raw, &remote) != nil || remote == "" {
		return InitRequest{}, &FailedError{Op: "serve-init", Agent: agentName, Message: "init remote must be non-empty string"}
	}
	concurrent := true
	if raw, ok := fields["concurrent"]; ok {
		if err := json.Unmarshal(raw, &concurrent); err != nil {
			return InitRequest{}, &FailedError{Op: "serve-init", Agent: agentName, Message: "init concurrent must be boolean", Cause: err}
		}
	}
	concTransfers := 1
	if raw, ok := fields["concurrenttransfers"]; ok {
		v, err := parseJSONInt(raw)
		if err != nil || v < 0 {
			return InitRequest{}, &FailedError{Op: "serve-init", Agent: agentName, Message: "init concurrenttransfers must be non-negative integer"}
		}
		concTransfers = int(v)
	}
	return InitRequest{
		Operation:           Operation(opStr),
		Remote:              remote,
		Concurrent:          concurrent,
		ConcurrentTransfers: concTransfers,
	}, nil
}

func parseServerItemRequest(evName string, fields map[string]json.RawMessage, agentName string) (ItemRequest, error) {
	op := Operation(evName)
	if !op.Valid() {
		return ItemRequest{}, &FailedError{Op: "serve", Agent: agentName, Message: fmt.Sprintf("unknown request event %q", evName)}
	}
	var oid string
	if raw, ok := fields["oid"]; !ok || json.Unmarshal(raw, &oid) != nil || ValidateOID(evName, oid) != nil {
		return ItemRequest{}, &FailedError{Op: evName, Agent: agentName, Message: "invalid or missing item oid"}
	}
	sizeRaw, hasSize := fields["size"]
	if !hasSize {
		return ItemRequest{}, &FailedError{Op: evName, Agent: agentName, OID: oid, Message: "missing item size"}
	}
	sz, err := parseJSONInt(sizeRaw)
	if err != nil || sz < 0 {
		return ItemRequest{}, &FailedError{Op: evName, Agent: agentName, OID: oid, Message: "item size must be non-negative integer"}
	}

	var path string
	if pathRaw, hasPath := fields["path"]; hasPath && string(bytes.TrimSpace(pathRaw)) != "null" {
		if op == OperationDownload {
			return ItemRequest{}, &FailedError{Op: "download", Agent: agentName, OID: oid, Size: sz, Message: "download request must not contain path"}
		}
		if err := json.Unmarshal(pathRaw, &path); err != nil || path == "" || !utf8.ValidString(path) {
			return ItemRequest{}, &FailedError{Op: "upload", Agent: agentName, OID: oid, Size: sz, Message: "upload path must be non-empty valid UTF-8"}
		}
	} else if op == OperationUpload {
		return ItemRequest{}, &FailedError{Op: "upload", Agent: agentName, OID: oid, Size: sz, Message: "upload request missing path"}
	}

	var act *Action
	if actRaw, hasAct := fields["action"]; hasAct && string(bytes.TrimSpace(actRaw)) != "null" {
		actObj, dErr := decodeSingleJSONObjectNoDup(actRaw, agentName)
		if dErr != nil {
			return ItemRequest{}, dErr
		}
		var href string
		if hrefRaw, ok := actObj["href"]; !ok || json.Unmarshal(hrefRaw, &href) != nil || href == "" {
			return ItemRequest{}, &FailedError{Op: evName, Agent: agentName, OID: oid, Size: sz, Message: "action missing href"}
		}
		parsedAct := &Action{Href: href}
		if hdrRaw, ok := actObj["header"]; ok && string(bytes.TrimSpace(hdrRaw)) != "null" {
			if _, kErr := decodeSingleJSONObjectNoDup(hdrRaw, agentName); kErr != nil {
				return ItemRequest{}, kErr
			}
			var hdr map[string]string
			if err := json.Unmarshal(hdrRaw, &hdr); err != nil {
				return ItemRequest{}, &FailedError{Op: evName, Agent: agentName, OID: oid, Size: sz, Message: "invalid action header map", Cause: err}
			}
			parsedAct.Header = hdr
		}
		if expAtRaw, ok := actObj["expires_at"]; ok && string(bytes.TrimSpace(expAtRaw)) != "null" {
			var expStr string
			if err := json.Unmarshal(expAtRaw, &expStr); err != nil {
				return ItemRequest{}, &FailedError{Op: evName, Agent: agentName, OID: oid, Size: sz, Message: "invalid action expires_at"}
			}
			if expStr != "" && expStr != ZeroActionExpiry {
				ts, tErr := time.Parse(time.RFC3339Nano, expStr)
				if tErr != nil {
					return ItemRequest{}, &FailedError{Op: evName, Agent: agentName, OID: oid, Size: sz, Message: "invalid RFC3339 action expires_at", Cause: tErr}
				}
				parsedAct.ExpiresAt = ts.UTC()
			}
		}
		if expInRaw, ok := actObj["expires_in"]; ok && string(bytes.TrimSpace(expInRaw)) != "null" {
			expIn, iErr := parseJSONInt(expInRaw)
			if iErr != nil || expIn < -maxActionExpiresIn || expIn > maxActionExpiresIn {
				return ItemRequest{}, &FailedError{Op: evName, Phase: "decode", Agent: agentName, OID: oid, Size: sz, Message: "invalid action expires_in"}
			}
			parsedAct.ExpiresIn = expIn
		}
		act = parsedAct
	}
	return ItemRequest{
		Event:  op,
		OID:    oid,
		Size:   sz,
		Path:   path,
		Action: act,
	}, nil
}
