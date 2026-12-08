package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/iobound"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const (
	// MaxTransferPacketBytes is the maximum pkt-line length (including 4-byte hex
	// header) permitted in LFS pure-SSH v3 framing.
	MaxTransferPacketBytes = pktline.MaxPacketLength // 65520
	// MaxTransferDataBytes is the maximum payload byte count per data packet in LFS
	// pure-SSH v3 framing.
	MaxTransferDataBytes = pktline.MaxPayloadLength // 65516
)

// ParseTransferCommand parses an inbound `git-lfs-transfer '<escaped-path>'
// download|upload` SSH command line without shell evaluation.
func ParseTransferCommand(cmdLine string) (repoPath string, op lfs.TransferOperation, err error) {
	_, pathStr, args, pErr := transport.ParseSSHCustomCommand(cmdLine, "git-lfs-transfer")
	if pErr != nil {
		return "", "", pErr
	}
	if len(args) != 1 {
		return "", "", transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "ssh-command", pathStr, "git-lfs-transfer requires exactly one direction argument (download or upload)", nil)
	}
	dir := lfs.TransferOperation(args[0])
	if !dir.ValidDirection() {
		return "", "", transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "ssh-command", pathStr, fmt.Sprintf("unsupported git-lfs-transfer operation %q", args[0]), nil)
	}
	return pathStr, dir, nil
}

// ActionSpec configures [NewAction].
type ActionSpec struct {
	ID        string
	Token     string
	ExpiresIn opt.Val[int64]
	ExpiresAt time.Time
}

// Action holds the pure-SSH action identifier, private token, and optional
// expiration returned for one payload action (`download`, `upload`, or
// `verify`) in an SSH `batch` exchange.
type Action struct {
	ID        string
	token     string
	ExpiresIn opt.Val[int64]
	ExpiresAt time.Time
	hasExpiry bool
}

// NewAction constructs an [Action] with an optional private token and expiry.
func NewAction(spec ActionSpec) Action {
	return Action{
		ID:        spec.ID,
		token:     spec.Token,
		ExpiresIn: spec.ExpiresIn,
		ExpiresAt: spec.ExpiresAt,
		hasExpiry: spec.ExpiresIn.IsSet() || !spec.ExpiresAt.IsZero(),
	}
}

// IsZero reports whether a holds no ID, token, or expiration metadata.
func (a Action) IsZero() bool {
	return a.ID == "" && a.token == "" && !a.ExpiresIn.IsSet() && a.ExpiresAt.IsZero() && !a.hasExpiry
}

// HasExpiry reports whether a carries an expiration bound.
func (a Action) HasExpiry() bool { return a.hasExpiry }

// Token returns the private action token.
func (a Action) Token() string { return a.token }

// ExpiredAt reports whether a has an expiry at or before now.
func (a Action) ExpiredAt(now time.Time) bool {
	if !a.hasExpiry {
		return false
	}
	return !a.ExpiresAt.After(now)
}

// String formats a with its private token redacted.
func (a Action) String() string {
	hasTok := a.token != ""
	return fmt.Sprintf("Action{id=%q, hasToken=%v, hasExpiry=%v}", lfs.RedactDiagnostic(a.ID), hasTok, a.hasExpiry)
}

// GoString formats a with its private token redacted.
func (a Action) GoString() string { return a.String() }

// Format implements [fmt.Formatter] with private tokens redacted.
func (a Action) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, a.String()) }

// TransferMintRequest describes an SSH batch action minting request for one
// payload in one repository.
type TransferMintRequest struct {
	Repo      lfs.RepositoryID
	Principal lfs.PrincipalID
	Operation lfs.TransferOperation
	Pair      lfs.PayloadPair
	RefName   string
	MaxTTL    time.Duration
	Now       time.Time
}

// TransferMintResult holds the minted SSH actions for one payload.
// For `download`, `Download` is used. For `upload`, `Upload` is used and
// `Verify` is emitted when `!Verify.IsZero()`.
type TransferMintResult struct {
	Download Action
	Upload   Action
	Verify   Action
}

// TransferActionMinter mints host-controlled pure-SSH action tokens without
// library-generated signing secrets.
type TransferActionMinter interface {
	MintTransferActions(ctx context.Context, req TransferMintRequest) (TransferMintResult, error)
}

// TransferActionMinterFunc adapts a function to [TransferActionMinter].
type TransferActionMinterFunc func(ctx context.Context, req TransferMintRequest) (TransferMintResult, error)

// MintTransferActions invokes f(ctx, req), failing with [*transport.RequestDeniedError]
// when f is nil.
func (f TransferActionMinterFunc) MintTransferActions(ctx context.Context, req TransferMintRequest) (TransferMintResult, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in TransferActionMinterFunc.MintTransferActions is misuse")
	}
	if f == nil {
		return TransferMintResult{}, &transport.RequestDeniedError{Reason: "nil TransferActionMinterFunc"}
	}
	if err := ctx.Err(); err != nil {
		return TransferMintResult{}, err
	}
	return f(ctx, req)
}

// TransferValidateRequest carries the repository, principal, operation, payload
// pair, and client-presented `(ID, Token)` passed to [TransferActionValidator]
// before `get-object`, `put-object`, or `verify-object` serves or accepts
// bytes.
type TransferValidateRequest struct {
	Repo      lfs.RepositoryID
	Principal lfs.PrincipalID
	Operation lfs.TransferOperation
	Pair      lfs.PayloadPair
	ID        string
	Token     string
	Now       time.Time
}

// String formats r with Token redacted.
func (r TransferValidateRequest) String() string {
	return fmt.Sprintf(
		"TransferValidateRequest{repo=%q, op=%s, oid=%s, size=%d, id=%q, hasToken=%v}",
		lfs.RedactDiagnostic(string(r.Repo)),
		r.Operation,
		r.Pair.OID.Hex(),
		r.Pair.Size,
		lfs.RedactDiagnostic(r.ID),
		r.Token != "",
	)
}

// GoString formats r with Token redacted.
func (r TransferValidateRequest) GoString() string { return r.String() }

// Format implements [fmt.Formatter] with Token redacted.
func (r TransferValidateRequest) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, r.String()) }

// TransferActionValidator verifies that a client-supplied SSH action `(ID,
// Token)` is valid and bound to `(Repo, Pair, Operation)` at `Now`.
type TransferActionValidator interface {
	ValidateTransferAction(ctx context.Context, req TransferValidateRequest) error
}

// TransferActionValidatorFunc adapts a function to [TransferActionValidator].
type TransferActionValidatorFunc func(ctx context.Context, req TransferValidateRequest) error

// ValidateTransferAction invokes f(ctx, req), failing with
// [*transport.RequestDeniedError] when f is nil.
func (f TransferActionValidatorFunc) ValidateTransferAction(ctx context.Context, req TransferValidateRequest) error {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in TransferActionValidatorFunc.ValidateTransferAction is misuse")
	}
	if f == nil {
		return &transport.RequestDeniedError{Reason: "nil TransferActionValidatorFunc"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, req)
}

// TransferBounds bounds pkt-line control records, batch object counts, lock
// pagination pages, payload bytes, retries, concurrency, and carrier I/O using
// plain scalar fields whose zero values admit none.
type TransferBounds struct {
	MaxControlPackets int64
	MaxControlBytes   int64
	MaxObjects        int
	MaxPages          int
	MaxRetries        int
	MaxRetryDelay     time.Duration
	Concurrency       int
	PayloadBounds     lfs.IOBounds
	CarrierBounds     transport.CarrierBounds
}

// DefaultTransferBounds returns finite [TransferBounds] suitable for standard
// pure-SSH v3 transfer and lock operations.
func DefaultTransferBounds() TransferBounds {
	return TransferBounds{
		MaxControlPackets: 131072,
		MaxControlBytes:   16 << 20,
		MaxObjects:        10000,
		MaxPages:          1000,
		MaxRetries:        3,
		MaxRetryDelay:     30 * time.Second,
		Concurrency:       1,
		PayloadBounds:     lfs.DefaultIOBounds(),
		CarrierBounds:     transport.DefaultCarrierBounds(),
	}
}

// ValidateTransferBounds checks b for negative limits or out-of-domain payload
// bounds ahead of cancellation or network I/O.
func ValidateTransferBounds(op string, b TransferBounds) error {
	if b.MaxControlPackets < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxControlPackets", Reason: "MaxControlPackets must be non-negative"}
	}
	if b.MaxControlBytes < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxControlBytes", Reason: "MaxControlBytes must be non-negative"}
	}
	if b.MaxObjects < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxObjects", Reason: "MaxObjects must be non-negative"}
	}
	if b.MaxPages < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxPages", Reason: "MaxPages must be non-negative"}
	}
	if b.MaxRetries < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxRetries", Reason: "MaxRetries must be non-negative"}
	}
	if b.MaxRetryDelay < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "MaxRetryDelay", Reason: "MaxRetryDelay must be non-negative"}
	}
	if b.Concurrency < 0 {
		return &lfs.InvalidOptionsError{Op: op, Option: "Concurrency", Reason: "Concurrency must be non-negative"}
	}
	if err := lfs.ValidateIOBounds(op, b.PayloadBounds); err != nil {
		return err
	}
	return transport.ValidateCarrierBounds(b.CarrierBounds, "ssh", op, "")
}

// BatchObjectAnswer holds the validated server batch answer for one requested
// [lfs.PayloadPair] over pure SSH.
type BatchObjectAnswer struct {
	Pair           lfs.PayloadPair
	AlreadyPresent bool
	HasDownload    bool
	Download       Action
	HasUpload      bool
	Upload         Action
	HasVerify      bool
	Verify         Action
	Err            error
}

// ObjectTransferOutcome summarizes the result of one payload transfer item in
// [TransferBatchResult].
type ObjectTransferOutcome struct {
	Pair            lfs.PayloadPair
	SkippedExisting bool
	Downloaded      bool
	Uploaded        bool
	Verified        bool
	PutResult       lfs.PutPayloadResult
	Err             error
}

// TransferBatchResult summarizes a completed pure-SSH batch transfer.
type TransferBatchResult struct {
	Endpoint string
	Outcomes []ObjectTransferOutcome
}

// SessionOptions configures [OpenSession] using plain scalar fields paired with
// [DefaultSessionOptions].
type SessionOptions struct {
	Address       transport.Address
	Origin        urlpolicy.Origin
	UserInitiated bool
	Operation     lfs.TransferOperation
	Opener        transport.SSHCommandOpener
	Bounds        TransferBounds
	AddressFamily transport.AddressFamily
	URLPolicy     urlpolicy.Policy
	SchemePolicy  transport.SchemePolicy
	Credentials   []credential.Source
	Events        transport.EventSink
	Clock         object.Clock
}

// DefaultSessionOptions returns [SessionOptions] initialized with
// [DefaultTransferBounds].
func DefaultSessionOptions() SessionOptions {
	return SessionOptions{
		Bounds: DefaultTransferBounds(),
	}
}

// Session is an active client-side pure-SSH v3 (`git-lfs-transfer`) pkt-line
// session.
type Session struct {
	endpoint        string
	op              lfs.TransferOperation
	bounds          TransferBounds
	clock           object.Clock
	conv            transport.Conversation
	idleR           *iobound.DeadlineReader
	idleW           *iobound.DeadlineWriter
	rd              *pktline.Reader
	wr              *pktline.Writer
	capabilities    []string
	supportsLocking bool

	mu     sync.Mutex
	closed bool
}

// OpenSession opens `git-lfs-transfer <quoted-path> upload|download` over
// `opts.Opener`, reads the flushed capability list requiring `version=1`, and
// completes the `version 1` -> `status 200` handshake.
func OpenSession(ctx context.Context, opts SessionOptions) (*Session, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in OpenSession is misuse")
	}
	if opts.Address.IsZero() || opts.Address.Kind() != transport.AddressSSH {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-open", Option: "Address", Reason: "Address must be a non-zero parsed SSH address"}
	}
	if !opts.Operation.ValidDirection() {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-open", Option: "Operation", Value: string(opts.Operation), Reason: "Operation must be download or upload"}
	}
	if opts.Opener == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-open", Option: "Opener", Reason: "SSHCommandOpener is required"}
	}
	if fn, ok := opts.Opener.(transport.SSHCommandOpenerFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-open", Option: "Opener", Reason: "nil SSHCommandOpenerFunc"}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-open", Option: "Clock", Reason: "nil object.ClockFunc"}
	}
	if err := ValidateTransferBounds("ssh-open", opts.Bounds); err != nil {
		return nil, err
	}
	if err := transport.ValidateSSHOptionLookalikes(opts.Address); err != nil {
		return nil, err
	}
	if opts.Bounds.MaxControlPackets == 0 || opts.Bounds.MaxControlBytes == 0 {
		return nil, &lfs.LimitExceededError{
			Op:        "ssh-open",
			LimitName: "MaxControlBytes",
			Limit:     0,
			Reason:    "zero control packet or byte limit admits no SSH handshake",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Origin.Kind != "" {
		if err := urlpolicy.Check(ctx, opts.URLPolicy, urlpolicy.URLCheckRequest{
			Target: opts.Address.Raw(),
			Origin: opts.Origin,
		}); err != nil {
			return nil, err
		}
	}
	if opts.SchemePolicy != nil {
		if fn, ok := opts.SchemePolicy.(transport.SchemePolicyFunc); ok && fn == nil {
			return nil, transport.NewCarrierFailureError("ssh", transport.ConversationUnknown, "ssh-open", opts.Address.Redacted(), `protocol "ssh" is disabled (nil SchemePolicyFunc)`, nil)
		}
		if !opts.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{
			Scheme:        "ssh",
			UserInitiated: opts.UserInitiated && opts.Origin.Kind == "",
		}) {
			return nil, transport.NewCarrierFailureError("ssh", transport.ConversationUnknown, "ssh-open", opts.Address.Redacted(), `protocol "ssh" is disabled by SchemePolicy`, nil)
		}
	}

	conv, err := opts.Opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address:       opts.Address,
		Origin:        opts.Origin,
		UserInitiated: opts.UserInitiated,
		Program:       "git-lfs-transfer",
		Args:          []string{string(opts.Operation)},
		Bounds:        opts.Bounds.CarrierBounds,
		AddressFamily: opts.AddressFamily,
		URLPolicy:     opts.URLPolicy,
		SchemePolicy:  opts.SchemePolicy,
		Credentials:   opts.Credentials,
		Events:        opts.Events,
	})
	if err != nil {
		return nil, err
	}

	s, hErr := NewStreamSession(ctx, conv, opts.Address.Raw(), opts.Operation, opts.Bounds, opts.Clock)
	if hErr != nil {
		_ = conv.Close()
		return nil, hErr
	}
	return s, nil
}

func canReadDeadline(r io.Reader) bool {
	if _, ok := r.(*pktline.MemoryPipe); ok {
		return true
	}
	_, ok := r.(pktline.ReadDeadlineSetter)
	return ok
}

func canWriteDeadline(w io.Writer) bool {
	if _, ok := w.(*pktline.MemoryPipe); ok {
		return true
	}
	_, ok := w.(pktline.WriteDeadlineSetter)
	return ok
}

// NewStreamSession performs the client-side `version=1` / `version 1` handshake
// over an already-opened [transport.Conversation] (useful for in-memory stream
// composition and conformance testing).
func NewStreamSession(
	ctx context.Context,
	conv transport.Conversation,
	endpoint string,
	op lfs.TransferOperation,
	bounds TransferBounds,
	clock object.Clock,
) (*Session, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in NewStreamSession is misuse")
	}
	if conv == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-open", Option: "Conversation", Reason: "nil Conversation"}
	}
	if !op.ValidDirection() {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-open", Option: "Operation", Value: string(op), Reason: "Operation must be download or upload"}
	}
	if fn, ok := clock.(object.ClockFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-open", Option: "Clock", Reason: "nil object.ClockFunc"}
	}
	if err := ValidateTransferBounds("ssh-open", bounds); err != nil {
		return nil, err
	}
	if bounds.MaxControlPackets == 0 || bounds.MaxControlBytes == 0 {
		return nil, &lfs.LimitExceededError{
			Op:        "ssh-open",
			LimitName: "MaxControlBytes",
			Limit:     0,
			Reason:    "zero control packet or byte limit admits no SSH handshake",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	effR := conv.Reader()
	effW := conv.Writer()
	var idleR *iobound.DeadlineReader
	var idleW *iobound.DeadlineWriter
	if effR != nil && !canReadDeadline(effR) && !iobound.IsImmediateReader(effR) {
		idleR = iobound.NewDeadlineReader(effR, iobound.ReaderOptions{Persistent: true})
		effR = idleR
	}
	if effW != nil && !canWriteDeadline(effW) && !iobound.IsImmediateWriter(effW) {
		idleW = iobound.NewDeadlineWriter(effW, iobound.WriterOptions{Persistent: true})
		effW = idleW
	}

	var rdLim pktline.Limits
	if bounds.PayloadBounds.IdleTimeout > 0 && canReadDeadline(effR) {
		rdLim.IdleTimeout = opt.Of(bounds.PayloadBounds.IdleTimeout)
	}
	rd, rErr := pktline.NewReaderWithOptions(effR, pktline.ReaderOptions{
		Service:         "git-lfs-transfer",
		Phase:           "ssh-transfer",
		MaxPacketLength: opt.Of(MaxTransferPacketBytes),
		Limits:          rdLim,
	})
	if rErr != nil {
		return nil, rErr
	}
	var wrLim pktline.Limits
	if bounds.PayloadBounds.IdleTimeout > 0 && canWriteDeadline(effW) {
		wrLim.IdleTimeout = opt.Of(bounds.PayloadBounds.IdleTimeout)
	}
	wr, wErr := pktline.NewWriterWithOptions(effW, pktline.WriterOptions{
		Service:         "git-lfs-transfer",
		Phase:           "ssh-transfer",
		MaxPacketLength: opt.Of(MaxTransferPacketBytes),
		Limits:          wrLim,
	})
	if wErr != nil {
		return nil, wErr
	}

	sess := &Session{
		endpoint: lfs.RedactEndpoint(endpoint),
		op:       op,
		bounds:   bounds,
		clock:    clock,
		conv:     conv,
		idleR:    idleR,
		idleW:    idleW,
		rd:       rd,
		wr:       wr,
	}
	handshakeOK := false
	defer func() {
		if !handshakeOK {
			sess.teardownIdleAdapters()
		}
	}()

	caps, cErr := sess.readTextLinesUntilFlush(ctx, "capabilities")
	if cErr != nil {
		return nil, cErr
	}
	hasV1 := false
	for _, capLine := range caps {
		sess.capabilities = append(sess.capabilities, capLine)
		switch capLine {
		case "version=1":
			hasV1 = true
		case "locking":
			sess.supportsLocking = true
		}
	}
	if !hasV1 {
		return nil, &lfs.EndpointUnavailableError{
			Op:       "ssh-open",
			Endpoint: sess.endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "server did not advertise version=1 capability",
		}
	}

	if err := sess.writeCommandFlush(ctx, "version 1"); err != nil {
		return nil, err
	}
	st, _, bodyLines, stErr := sess.readStatusMessage(ctx, "version")
	if stErr != nil {
		return nil, stErr
	}
	if st < 200 || st >= 300 {
		return nil, sess.statusToError("ssh-open", st, strings.Join(bodyLines, "\n"), lfs.PayloadPair{}, "")
	}
	handshakeOK = true
	return sess, nil
}

func (s *Session) teardownIdleAdapters() {
	if s.idleR != nil {
		s.idleR.AbortAndWait(s.conv)
	}
	if s.idleW != nil {
		s.idleW.AbortAndWait(s.conv)
	}
}

// Operation returns the direction (`download` or `upload`) of s.
func (s *Session) Operation() lfs.TransferOperation { return s.op }

// SupportsLocking reports whether the peer advertised `locking` during opening.
func (s *Session) SupportsLocking() bool { return s.supportsLocking }

// Capabilities returns a copy of the capability lines advertised by the peer.
func (s *Session) Capabilities() []string { return slices.Clone(s.capabilities) }

func (s *Session) now() time.Time {
	if s.clock != nil {
		return s.clock.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Session) mapReadErr(phase string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var perr *pktline.ProtocolError
	if errors.As(err, &perr) {
		if errors.Is(perr.Cause, io.ErrUnexpectedEOF) {
			return transport.NewCarrierFailureError("ssh", transport.ConversationStream, phase, s.endpoint, "unexpected EOF on git-lfs-transfer stream", err)
		}
		if perr.Limit == pktline.LimitIdle {
			return &lfs.LimitExceededError{
				Op:        phase,
				LimitName: "IdleTimeout",
				Limit:     s.bounds.PayloadBounds.IdleTimeout.Milliseconds(),
				Reason:    "git-lfs-transfer stream idle timeout exceeded",
				Cause:     err,
			}
		}
		return &lfs.EndpointUnavailableError{
			Op:       phase,
			Endpoint: s.endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "malformed pkt-line framing on git-lfs-transfer stream",
			Cause:    credential.RedactError(err),
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return transport.NewCarrierFailureError("ssh", transport.ConversationStream, phase, s.endpoint, "premature EOF on git-lfs-transfer stream", err)
	}
	return err
}

func (s *Session) writeCommandFlush(ctx context.Context, lines ...string) error {
	for _, ln := range lines {
		if _, err := s.wr.WriteText(ctx, ln); err != nil {
			return s.mapReadErr("write", err)
		}
	}
	if err := s.wr.WriteFlush(ctx); err != nil {
		return s.mapReadErr("write-flush", err)
	}
	return nil
}

func (s *Session) readTextLinesUntilFlush(ctx context.Context, phase string) ([]string, error) {
	var lines []string
	var bytesSeen int64
	var pkts int64
	for {
		pkt, err := s.rd.ReadPacket(ctx)
		if err != nil {
			return nil, s.mapReadErr(phase, err)
		}
		pkts++
		if pkts > s.bounds.MaxControlPackets {
			return nil, &lfs.LimitExceededError{
				Op:          phase,
				LimitName:   "MaxControlPackets",
				Limit:       s.bounds.MaxControlPackets,
				Observed:    pkts,
				HasObserved: true,
				Reason:      "control packet count exceeded MaxControlPackets",
			}
		}
		switch pkt.Kind {
		case pktline.KindFlush:
			return lines, nil
		case pktline.KindData:
			bytesSeen += int64(len(pkt.Payload))
			if bytesSeen > s.bounds.MaxControlBytes {
				return nil, &lfs.LimitExceededError{
					Op:          phase,
					LimitName:   "MaxControlBytes",
					Limit:       s.bounds.MaxControlBytes,
					Observed:    bytesSeen,
					HasObserved: true,
					Reason:      "control message bytes exceeded MaxControlBytes",
				}
			}
			lines = append(lines, trimPacketLF(pkt.Payload))
		default:
			return nil, &lfs.EndpointUnavailableError{
				Op:       phase,
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   fmt.Sprintf("unexpected packet kind %v in %s", pkt.Kind, phase),
			}
		}
	}
}

func trimPacketLF(b []byte) string {
	s := string(b)
	s = strings.TrimSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\r")
	return s
}

func parseStatusHeader(lines []string, endpoint, phase string) (code int, args map[string]string, err error) {
	if len(lines) == 0 {
		return 0, nil, &lfs.EndpointUnavailableError{
			Op:       phase,
			Endpoint: endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "missing status line in SSH response",
		}
	}
	first := lines[0]
	rest, ok := strings.CutPrefix(first, "status ")
	if !ok || len(rest) != 3 || rest[0] < '0' || rest[0] > '9' || rest[1] < '0' || rest[1] > '9' || rest[2] < '0' || rest[2] > '9' {
		return 0, nil, &lfs.EndpointUnavailableError{
			Op:       phase,
			Endpoint: endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   fmt.Sprintf("malformed SSH status line %q", lfs.RedactDiagnostic(first)),
		}
	}
	code, _ = strconv.Atoi(rest)
	args = make(map[string]string, len(lines)-1)
	for _, kv := range lines[1:] {
		k, v, hasEq := strings.Cut(kv, "=")
		if !hasEq || k == "" {
			return 0, nil, &lfs.EndpointUnavailableError{
				Op:       phase,
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   fmt.Sprintf("malformed SSH status argument %q", lfs.RedactDiagnostic(kv)),
			}
		}
		args[k] = v
	}
	return code, args, nil
}

func (s *Session) readStatusHead(ctx context.Context, phase string) (code int, args map[string]string, hasBody bool, err error) {
	var hdrLines []string
	var bytesSeen int64
	var pkts int64
	for {
		pkt, rErr := s.rd.ReadPacket(ctx)
		if rErr != nil {
			return 0, nil, false, s.mapReadErr(phase, rErr)
		}
		pkts++
		if pkts > s.bounds.MaxControlPackets {
			return 0, nil, false, &lfs.LimitExceededError{
				Op:          phase,
				LimitName:   "MaxControlPackets",
				Limit:       s.bounds.MaxControlPackets,
				Observed:    pkts,
				HasObserved: true,
				Reason:      "status header exceeded MaxControlPackets",
			}
		}
		switch pkt.Kind {
		case pktline.KindFlush:
			c, a, pErr := parseStatusHeader(hdrLines, s.endpoint, phase)
			return c, a, false, pErr
		case pktline.KindDelim:
			c, a, pErr := parseStatusHeader(hdrLines, s.endpoint, phase)
			return c, a, true, pErr
		case pktline.KindData:
			bytesSeen += int64(len(pkt.Payload))
			if bytesSeen > s.bounds.MaxControlBytes {
				return 0, nil, false, &lfs.LimitExceededError{
					Op:          phase,
					LimitName:   "MaxControlBytes",
					Limit:       s.bounds.MaxControlBytes,
					Observed:    bytesSeen,
					HasObserved: true,
					Reason:      "status header exceeded MaxControlBytes",
				}
			}
			hdrLines = append(hdrLines, trimPacketLF(pkt.Payload))
		default:
			return 0, nil, false, &lfs.EndpointUnavailableError{
				Op:       phase,
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "unexpected response-end packet in SSH status header",
			}
		}
	}
}

func (s *Session) readStatusMessage(ctx context.Context, phase string) (code int, args map[string]string, bodyLines []string, err error) {
	code, args, hasBody, err := s.readStatusHead(ctx, phase)
	if err != nil || !hasBody {
		return code, args, nil, err
	}
	bodyLines, err = s.readTextLinesUntilFlush(ctx, phase+"-body")
	return code, args, bodyLines, err
}

func (s *Session) statusToError(op string, code int, body string, pair lfs.PayloadPair, lockID lfs.LockID) error {
	msg := strings.TrimSpace(lfs.RedactDiagnostic(body))
	if (op == "ssh-get" || op == "ssh-batch-download") && (code == 404 || code == 410) {
		return &lfs.PayloadMissingError{
			Op:   op,
			Pair: pair,
		}
	}
	if op == "ssh-unlock" && code == 404 {
		return &lfs.LockNotFoundError{
			Op:     op,
			LockID: lockID,
		}
	}
	return &lfs.BatchRejectedError{
		Op:         op,
		Endpoint:   s.endpoint,
		Pair:       pair,
		LockID:     lockID,
		StatusCode: code,
		Message:    msg,
		Body:       msg,
	}
}

// Batch sends a pure-SSH `batch` request (`transfer=ssh`, `hash-algo=sha256`,
// optional `refname=<refName>`) and validates exact object correspondence on
// the response.
func (s *Session) Batch(ctx context.Context, pairs []lfs.PayloadPair, refName string) ([]BatchObjectAnswer, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.Batch is misuse")
	}
	if s == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-batch", Option: "Session", Reason: "nil Session"}
	}
	if strings.ContainsAny(refName, "\x00\r\n") {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-batch", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	dedup, err := lfs.ValidateBatchPairs("ssh-batch", pairs)
	if err != nil {
		return nil, err
	}
	if len(dedup) == 0 {
		return nil, nil
	}
	if len(dedup) > s.bounds.MaxObjects {
		return nil, &lfs.LimitExceededError{
			Op:          "ssh-batch",
			LimitName:   "MaxObjects",
			Limit:       int64(s.bounds.MaxObjects),
			Observed:    int64(len(dedup)),
			HasObserved: true,
			Reason:      "batch object count exceeds MaxObjects",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-batch", Option: "Session", Reason: "Session is closed"}
	}

	hdrs := []string{"batch", "transfer=ssh", "hash-algo=sha256"}
	if refName != "" {
		hdrs = append(hdrs, "refname="+refName)
	}
	for _, h := range hdrs {
		if _, wErr := s.wr.WriteText(ctx, h); wErr != nil {
			return nil, s.mapReadErr("ssh-batch", wErr)
		}
	}
	if wErr := s.wr.WriteDelim(ctx); wErr != nil {
		return nil, s.mapReadErr("ssh-batch", wErr)
	}
	for _, p := range dedup {
		line := fmt.Sprintf("%s %d", p.OID.Hex(), p.Size)
		if _, wErr := s.wr.WriteText(ctx, line); wErr != nil {
			return nil, s.mapReadErr("ssh-batch", wErr)
		}
	}
	if wErr := s.wr.WriteFlush(ctx); wErr != nil {
		return nil, s.mapReadErr("ssh-batch", wErr)
	}

	code, _, bodyLines, rErr := s.readStatusMessage(ctx, "ssh-batch")
	if rErr != nil {
		return nil, rErr
	}
	if code < 200 || code >= 300 {
		return nil, s.statusToError("ssh-batch", code, strings.Join(bodyLines, "\n"), lfs.PayloadPair{}, "")
	}

	now := s.now()
	requestedIdx := make(map[lfs.PayloadPair]int, len(dedup))
	answers := make([]BatchObjectAnswer, len(dedup))
	seenRow := make([]bool, len(dedup))
	for i, p := range dedup {
		requestedIdx[p] = i
		answers[i] = BatchObjectAnswer{Pair: p}
	}

	for _, row := range bodyLines {
		if row == "" {
			continue
		}
		fields := strings.Split(row, " ")
		if len(fields) < 3 {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "malformed SSH batch row",
			}
		}
		oid, oErr := lfs.ParseOID(fields[0])
		sz, sErr := strconv.ParseInt(fields[1], 10, 64)
		if oErr != nil || sErr != nil || sz < 0 {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "invalid oid or size in SSH batch row",
			}
		}
		pair := lfs.PayloadPair{OID: oid, Size: sz}
		idx, wanted := requestedIdx[pair]
		if !wanted {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   fmt.Sprintf("unsolicited or mismatched pair %s:%d in SSH batch response", oid.Hex(), sz),
			}
		}
		seenRow[idx] = true
		actionName := fields[2]
		ans := &answers[idx]

		switch actionName {
		case "noop":
			if s.op == lfs.TransferDownload {
				return nil, &lfs.EndpointUnavailableError{
					Op:       "ssh-batch",
					Endpoint: s.endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "actionless noop answer is invalid for SSH download batch",
				}
			}
			if ans.AlreadyPresent || ans.HasUpload || ans.HasVerify || ans.Err != nil {
				return nil, &lfs.EndpointUnavailableError{
					Op:       "ssh-batch",
					Endpoint: s.endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "conflicting or repeated noop row in SSH batch response",
				}
			}
			ans.AlreadyPresent = true
		case "error":
			if ans.Err != nil || ans.AlreadyPresent || ans.HasDownload || ans.HasUpload || ans.HasVerify {
				return nil, &lfs.EndpointUnavailableError{
					Op:       "ssh-batch",
					Endpoint: s.endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "conflicting error row in SSH batch response",
				}
			}
			errCode := 422
			errMsg := ""
			for _, kv := range fields[3:] {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					continue
				}
				switch k {
				case "code", "status":
					if c, cErr := strconv.Atoi(v); cErr == nil {
						errCode = c
					}
				case "message":
					if unesc, uErr := url.PathUnescape(v); uErr == nil {
						errMsg = unesc
					} else {
						errMsg = v
					}
				}
			}
			opLabel := "ssh-batch"
			if s.op == lfs.TransferDownload {
				opLabel = "ssh-batch-download"
			}
			ans.Err = s.statusToError(opLabel, errCode, errMsg, pair, "")
		case "download", "upload", "verify":
			act, aErr := parseSSHActionArgs(s.endpoint, now, fields[3:])
			if aErr != nil {
				return nil, aErr
			}
			switch actionName {
			case "download":
				if s.op != lfs.TransferDownload || ans.HasDownload || ans.Err != nil {
					return nil, &lfs.EndpointUnavailableError{
						Op:       "ssh-batch",
						Endpoint: s.endpoint,
						Scheme:   "ssh",
						Adapter:  "ssh",
						Reason:   "unexpected or duplicate download action in SSH batch response",
					}
				}
				ans.HasDownload = true
				ans.Download = act
			case "upload":
				if s.op != lfs.TransferUpload || ans.HasUpload || ans.AlreadyPresent || ans.Err != nil {
					return nil, &lfs.EndpointUnavailableError{
						Op:       "ssh-batch",
						Endpoint: s.endpoint,
						Scheme:   "ssh",
						Adapter:  "ssh",
						Reason:   "unexpected or duplicate upload action in SSH batch response",
					}
				}
				ans.HasUpload = true
				ans.Upload = act
			case "verify":
				if s.op != lfs.TransferUpload || ans.HasVerify || ans.AlreadyPresent || ans.Err != nil {
					return nil, &lfs.EndpointUnavailableError{
						Op:       "ssh-batch",
						Endpoint: s.endpoint,
						Scheme:   "ssh",
						Adapter:  "ssh",
						Reason:   "unexpected or duplicate verify action in SSH batch response",
					}
				}
				ans.HasVerify = true
				ans.Verify = act
			}
		default:
			return nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   fmt.Sprintf("unknown SSH batch action %q", lfs.RedactDiagnostic(actionName)),
			}
		}
	}

	for i, ok := range seenRow {
		if !ok {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   fmt.Sprintf("missing SSH batch answer for %s:%d", dedup[i].OID.Hex(), dedup[i].Size),
			}
		}
		ans := answers[i]
		if s.op == lfs.TransferDownload && !ans.HasDownload && ans.Err == nil {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "download batch answer missing both download action and error",
			}
		}
		if s.op == lfs.TransferUpload && !ans.AlreadyPresent && !ans.HasUpload && ans.Err == nil {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "upload batch answer missing upload action without noop",
			}
		}
	}

	return answers, nil
}

func parseSSHActionArgs(endpoint string, now time.Time, rawArgs []string) (Action, error) {
	endpoint = lfs.RedactEndpoint(endpoint)
	var (
		id          string
		token       string
		expIn       opt.Val[int64]
		expAtRaw    string
		seenKeysSet = make(map[string]bool, len(rawArgs))
	)
	for _, kv := range rawArgs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return Action{}, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "malformed key=value argument in SSH batch action",
			}
		}
		if seenKeysSet[k] {
			return Action{}, &lfs.EndpointUnavailableError{
				Op:       "ssh-batch",
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   fmt.Sprintf("duplicate SSH action argument %q", lfs.RedactDiagnostic(k)),
			}
		}
		seenKeysSet[k] = true
		switch k {
		case "id":
			id = v
		case "token":
			token = v
		case "expires-in":
			iv, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return Action{}, &lfs.EndpointUnavailableError{
					Op:       "ssh-batch",
					Endpoint: endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "invalid expires-in integer in SSH batch action",
				}
			}
			expIn = opt.Of(iv)
		case "expires-at":
			expAtRaw = v
		}
	}
	resolvedExp, hasExp, err := lfs.ResolveActionExpiry("ssh-batch", endpoint, now, expIn, expAtRaw)
	if err != nil {
		return Action{}, err
	}
	return Action{
		ID:        id,
		token:     token,
		ExpiresIn: expIn,
		ExpiresAt: resolvedExp,
		hasExpiry: hasExp,
	}, nil
}

// DownloadPayload executes `get-object <oid>` using `act`, verifies the
// advertised `size` header and complete payload SHA-256 + byte count, and
// atomically publishes the verified payload into `store`.
func (s *Session) DownloadPayload(
	ctx context.Context,
	store lfs.PayloadWriter,
	pair lfs.PayloadPair,
	act Action,
) (lfs.PutPayloadResult, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.DownloadPayload is misuse")
	}
	if s == nil {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{Op: "ssh-get", Option: "Session", Reason: "nil Session"}
	}
	if store == nil {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{Op: "ssh-get", Option: "Store", Reason: "nil PayloadWriter"}
	}
	if s.op != lfs.TransferDownload {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{Op: "ssh-get", Option: "Operation", Value: string(s.op), Reason: "SSH download requires a download exchange"}
	}
	if err := pair.ValidateForStorage("ssh-get"); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if err := lfs.CheckKnownSizeAdmission("ssh-get", pair.Size, s.bounds.PayloadBounds); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if pair.Size == 0 {
		return store.PutPayload(ctx, bytes.NewReader(nil), lfs.PutPayloadOptions{
			Expected: pair,
			Bounds:   s.bounds.PayloadBounds,
			Now:      s.now(),
		})
	}
	if act.ExpiredAt(s.now()) {
		return lfs.PutPayloadResult{}, &lfs.EndpointUnavailableError{
			Op:       "ssh-get",
			Endpoint: s.endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "SSH download action has expired",
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return lfs.PutPayloadResult{}, &lfs.InvalidOptionsError{Op: "ssh-get", Option: "Session", Reason: "Session is closed"}
	}

	cmdLines := []string{"get-object " + pair.OID.Hex()}
	if act.ID != "" {
		cmdLines = append(cmdLines, "id="+act.ID)
	}
	if act.token != "" {
		cmdLines = append(cmdLines, "token="+act.token)
	}
	if err := s.writeCommandFlush(ctx, cmdLines...); err != nil {
		return lfs.PutPayloadResult{}, err
	}

	code, args, hasBody, err := s.readStatusHead(ctx, "ssh-get")
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}
	if code < 200 || code >= 300 {
		var body []string
		if hasBody {
			body, _ = s.readTextLinesUntilFlush(ctx, "ssh-get-err")
		}
		return lfs.PutPayloadResult{}, s.statusToError("ssh-get", code, strings.Join(body, "\n"), pair, "")
	}
	rawSize, hasSize := args["size"]
	if !hasSize {
		if hasBody {
			_ = s.drainUntilFlush(ctx)
		}
		return lfs.PutPayloadResult{}, &lfs.EndpointUnavailableError{
			Op:       "ssh-get",
			Endpoint: s.endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "get-object 200 response missing required size argument",
		}
	}
	gotHeaderSize, szErr := strconv.ParseInt(rawSize, 10, 64)
	if szErr != nil || gotHeaderSize != pair.Size {
		if hasBody {
			_ = s.drainUntilFlush(ctx)
		}
		return lfs.PutPayloadResult{}, &lfs.PayloadCorruptError{
			Op:            "ssh-get",
			Expected:      pair,
			ActualSize:    gotHeaderSize,
			HasActualSize: szErr == nil,
			Reason:        "get-object response size argument does not match expected size",
		}
	}
	if !hasBody && pair.Size > 0 {
		return lfs.PutPayloadResult{}, &lfs.PayloadCorruptError{
			Op:            "ssh-get",
			Expected:      pair,
			ActualSize:    0,
			HasActualSize: true,
			Reason:        "get-object response omitted binary body for positive-size payload",
		}
	}

	bodyReader := &pktBinaryBodyReader{ctx: ctx, s: s, phase: "ssh-get-body", done: !hasBody}
	res, putErr := store.PutPayload(ctx, bodyReader, lfs.PutPayloadOptions{
		Expected: pair,
		Bounds:   s.bounds.PayloadBounds,
		Now:      s.now(),
	})
	var drainErr error
	if !bodyReader.done && bodyReader.readErr == nil && !errors.Is(putErr, lfs.ErrLimitExceeded) {
		drainErr = s.drainUntilFlush(ctx)
	}
	if putErr != nil {
		if bodyReader.readErr != nil {
			return lfs.PutPayloadResult{}, bodyReader.readErr
		}
		return lfs.PutPayloadResult{}, putErr
	}
	if drainErr != nil {
		return lfs.PutPayloadResult{}, drainErr
	}
	return res, nil
}

func (s *Session) drainUntilFlush(ctx context.Context) error {
	var packets int64
	var bytesRead int64
	for {
		pkt, err := s.rd.ReadPacket(ctx)
		if err != nil {
			return s.mapReadErr("drain", err)
		}
		if pkt.Kind == pktline.KindFlush {
			return nil
		}
		packets++
		bytesRead += int64(len(pkt.Payload))
		if packets > s.bounds.MaxControlPackets {
			return &lfs.LimitExceededError{
				Op:          "ssh-drain",
				LimitName:   "MaxControlPackets",
				Limit:       s.bounds.MaxControlPackets,
				Observed:    packets,
				HasObserved: true,
				Reason:      "SSH packet drain exceeded MaxControlPackets",
			}
		}
		if bytesRead > s.bounds.MaxControlBytes {
			return &lfs.LimitExceededError{
				Op:          "ssh-drain",
				LimitName:   "MaxControlBytes",
				Limit:       s.bounds.MaxControlBytes,
				Observed:    bytesRead,
				HasObserved: true,
				Reason:      "SSH packet drain exceeded MaxControlBytes",
			}
		}
	}
}

type pktBinaryBodyReader struct {
	ctx     context.Context
	s       *Session
	phase   string
	rem     []byte
	done    bool
	readErr error
}

func (r *pktBinaryBodyReader) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	if len(r.rem) > 0 {
		n := copy(p, r.rem)
		r.rem = r.rem[n:]
		return n, nil
	}
	if r.done {
		return 0, io.EOF
	}
	for {
		pkt, err := r.s.rd.ReadPacket(r.ctx)
		if err != nil {
			r.readErr = r.s.mapReadErr(r.phase, err)
			return 0, r.readErr
		}
		switch pkt.Kind {
		case pktline.KindFlush:
			r.done = true
			return 0, io.EOF
		case pktline.KindData:
			if len(pkt.Payload) == 0 {
				continue
			}
			n := copy(p, pkt.Payload)
			if n < len(pkt.Payload) {
				r.rem = slices.Clone(pkt.Payload[n:])
			}
			return n, nil
		default:
			r.readErr = &lfs.EndpointUnavailableError{
				Op:       r.phase,
				Endpoint: r.s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "unexpected control packet inside binary payload body",
			}
			return 0, r.readErr
		}
	}
}

// UploadPayload streams verified bytes from `store` via `put-object <oid>`,
// requiring a 2xx status response before returning peer upload acceptance.
func (s *Session) UploadPayload(
	ctx context.Context,
	store lfs.PayloadReader,
	pair lfs.PayloadPair,
	act Action,
) error {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.UploadPayload is misuse")
	}
	if s == nil {
		return &lfs.InvalidOptionsError{Op: "ssh-put", Option: "Session", Reason: "nil Session"}
	}
	if store == nil {
		return &lfs.InvalidOptionsError{Op: "ssh-put", Option: "Store", Reason: "nil PayloadReader"}
	}
	if s.op != lfs.TransferUpload {
		return &lfs.InvalidOptionsError{Op: "ssh-put", Option: "Operation", Value: string(s.op), Reason: "put-object requires an upload SSH session"}
	}
	if err := pair.ValidateForStorage("ssh-put"); err != nil {
		return err
	}
	if err := lfs.CheckKnownSizeAdmission("ssh-put", pair.Size, s.bounds.PayloadBounds); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if act.ExpiredAt(s.now()) {
		return &lfs.EndpointUnavailableError{
			Op:       "ssh-put",
			Endpoint: s.endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "SSH upload action has expired",
		}
	}

	rc, err := store.OpenPayload(ctx, pair, s.bounds.PayloadBounds)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return &lfs.InvalidOptionsError{Op: "ssh-put", Option: "Session", Reason: "Session is closed"}
	}

	hdrs := []string{
		"put-object " + pair.OID.Hex(),
		"size=" + strconv.FormatInt(pair.Size, 10),
	}
	if act.ID != "" {
		hdrs = append(hdrs, "id="+act.ID)
	}
	if act.token != "" {
		hdrs = append(hdrs, "token="+act.token)
	}
	for _, h := range hdrs {
		if _, wErr := s.wr.WriteText(ctx, h); wErr != nil {
			return s.mapReadErr("ssh-put", wErr)
		}
	}
	if wErr := s.wr.WriteDelim(ctx); wErr != nil {
		return s.mapReadErr("ssh-put", wErr)
	}

	buf := make([]byte, MaxTransferDataBytes)
	var sent int64
	for {
		n, rErr := rc.Read(buf)
		if n > 0 {
			sent += int64(n)
			if _, wErr := s.wr.WriteData(ctx, buf[:n]); wErr != nil {
				return &lfs.OutcomeUnknownError{
					Op:     "ssh-put",
					Pair:   pair,
					Reason: "SSH stream failed while transmitting payload bytes",
					Cause:  s.mapReadErr("ssh-put", wErr),
				}
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			_ = s.conv.Close()
			s.closed = true
			return rErr
		}
	}
	if sent != pair.Size {
		_ = s.conv.Close()
		s.closed = true
		return &lfs.PayloadCorruptError{
			Op:            "ssh-put",
			Expected:      pair,
			ActualSize:    sent,
			HasActualSize: true,
			Reason:        "local payload reader yielded unexpected byte count during SSH upload",
		}
	}
	if wErr := s.wr.WriteFlush(ctx); wErr != nil {
		return &lfs.OutcomeUnknownError{
			Op:     "ssh-put",
			Pair:   pair,
			Reason: "SSH stream failed flushing put-object terminator",
			Cause:  s.mapReadErr("ssh-put", wErr),
		}
	}

	code, _, bodyLines, stErr := s.readStatusMessage(ctx, "ssh-put-status")
	if stErr != nil {
		if errors.Is(stErr, context.Canceled) || errors.Is(stErr, context.DeadlineExceeded) {
			return &lfs.OutcomeUnknownError{
				Op:     "ssh-put",
				Pair:   pair,
				Reason: "cancelled while awaiting put-object status after sending payload",
				Cause:  stErr,
			}
		}
		return &lfs.OutcomeUnknownError{
			Op:     "ssh-put",
			Pair:   pair,
			Reason: "lost SSH response after completing put-object upload stream",
			Cause:  stErr,
		}
	}
	if code < 200 || code >= 300 {
		return s.statusToError("ssh-put", code, strings.Join(bodyLines, "\n"), pair, "")
	}
	return nil
}

// VerifyPayload sends `verify-object <oid>` with `size` and action arguments
// and requires a 2xx status response.
func (s *Session) VerifyPayload(ctx context.Context, pair lfs.PayloadPair, act Action) error {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.VerifyPayload is misuse")
	}
	if s == nil {
		return &lfs.InvalidOptionsError{Op: "ssh-verify", Option: "Session", Reason: "nil Session"}
	}
	if err := pair.ValidateForStorage("ssh-verify"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if act.ExpiredAt(s.now()) {
		return &lfs.EndpointUnavailableError{
			Op:       "ssh-verify",
			Endpoint: s.endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "SSH verify action has expired",
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return &lfs.InvalidOptionsError{Op: "ssh-verify", Option: "Session", Reason: "Session is closed"}
	}

	cmd := []string{
		"verify-object " + pair.OID.Hex(),
		"size=" + strconv.FormatInt(pair.Size, 10),
	}
	if act.ID != "" {
		cmd = append(cmd, "id="+act.ID)
	}
	if act.token != "" {
		cmd = append(cmd, "token="+act.token)
	}
	if err := s.writeCommandFlush(ctx, cmd...); err != nil {
		return err
	}
	code, _, bodyLines, stErr := s.readStatusMessage(ctx, "ssh-verify")
	if stErr != nil {
		return stErr
	}
	if code < 200 || code >= 300 {
		return s.statusToError("ssh-verify", code, strings.Join(bodyLines, "\n"), pair, "")
	}
	return nil
}

// CreateLock creates a repository lock at `path` over an upload SSH session,
// requiring `locking` capability and status 201 (or retaining a conflicting
// lock from status 409 as [*lfs.LockHeldError]).
func (s *Session) CreateLock(ctx context.Context, path, refName string) (lfs.Lock, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.CreateLock is misuse")
	}
	if s == nil {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-lock", Option: "Session", Reason: "nil Session"}
	}
	if err := lfs.ValidateLockPath(path); err != nil {
		return lfs.Lock{}, err
	}
	if strings.ContainsAny(refName, "\x00\r\n") {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-lock", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	if s.op != lfs.TransferUpload {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-lock", Option: "Operation", Value: string(s.op), Reason: "SSH lock creation requires an upload exchange"}
	}
	if !s.supportsLocking {
		return lfs.Lock{}, &lfs.EndpointUnavailableError{Op: "ssh-lock", Endpoint: s.endpoint, Scheme: "ssh", Adapter: "ssh", Reason: "server did not advertise locking capability"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-lock", Option: "Session", Reason: "Session is closed"}
	}

	cmd := []string{"lock", "path=" + path}
	if refName != "" {
		cmd = append(cmd, "refname="+refName)
	}
	if err := s.writeCommandFlush(ctx, cmd...); err != nil {
		return lfs.Lock{}, &lfs.OutcomeUnknownError{Op: "ssh-lock", Path: path, Reason: "failed sending lock command", Cause: err}
	}

	code, args, bodyLines, stErr := s.readStatusMessage(ctx, "ssh-lock")
	if stErr != nil {
		return lfs.Lock{}, &lfs.OutcomeUnknownError{Op: "ssh-lock", Path: path, Reason: "lost SSH response awaiting lock creation outcome", Cause: stErr}
	}
	switch code {
	case 201:
		lk, pErr := parseSingleSSHLock("ssh-lock", s.endpoint, args, bodyLines)
		if pErr != nil {
			return lfs.Lock{}, pErr
		}
		return lk, nil
	case 409:
		conflictLk, pErr := parseSingleSSHLock("ssh-lock", s.endpoint, args, bodyLines)
		return lfs.Lock{}, &lfs.LockHeldError{
			Op:          "ssh-lock",
			Path:        path,
			LockID:      conflictLk.ID,
			Existing:    conflictLk,
			HasExisting: pErr == nil && !conflictLk.ID.IsZero(),
			Reason:      "path is already locked",
		}
	default:
		return lfs.Lock{}, s.statusToError("ssh-lock", code, strings.Join(bodyLines, "\n"), lfs.PayloadPair{}, "")
	}
}

// Unlock removes `lockID` over an upload SSH session, requiring status 200.
func (s *Session) Unlock(ctx context.Context, lockID lfs.LockID, force bool, refName string) (lfs.Lock, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.Unlock is misuse")
	}
	if s == nil {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-unlock", Option: "Session", Reason: "nil Session"}
	}
	if lockID.IsZero() || strings.ContainsAny(string(lockID), " \t\r\n\x00") {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-unlock", Option: "LockID", Reason: "LockID must be non-empty without whitespace or control bytes"}
	}
	if strings.ContainsAny(refName, "\x00\r\n") {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-unlock", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	if s.op != lfs.TransferUpload {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-unlock", Option: "Operation", Value: string(s.op), Reason: "SSH unlock requires an upload exchange"}
	}
	if !s.supportsLocking {
		return lfs.Lock{}, &lfs.EndpointUnavailableError{Op: "ssh-unlock", Endpoint: s.endpoint, Scheme: "ssh", Adapter: "ssh", Reason: "server did not advertise locking capability"}
	}
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "ssh-unlock", Option: "Session", Reason: "Session is closed"}
	}

	cmd := []string{"unlock " + string(lockID)}
	if force {
		cmd = append(cmd, "force=true")
	}
	if refName != "" {
		cmd = append(cmd, "refname="+refName)
	}
	if err := s.writeCommandFlush(ctx, cmd...); err != nil {
		return lfs.Lock{}, &lfs.OutcomeUnknownError{Op: "ssh-unlock", LockID: lockID, Reason: "failed sending unlock command", Cause: err}
	}

	code, args, bodyLines, stErr := s.readStatusMessage(ctx, "ssh-unlock")
	if stErr != nil {
		return lfs.Lock{}, &lfs.OutcomeUnknownError{Op: "ssh-unlock", LockID: lockID, Reason: "lost SSH response awaiting unlock outcome", Cause: stErr}
	}
	if code == 200 {
		return parseSingleSSHLock("ssh-unlock", s.endpoint, args, bodyLines)
	}
	return lfs.Lock{}, s.statusToError("ssh-unlock", code, strings.Join(bodyLines, "\n"), lfs.PayloadPair{}, lockID)
}

// ListLocksOptions configures [Session.ListLocks] and [Session.VerifyLocks].
type ListLocksOptions struct {
	Path    string
	LockID  lfs.LockID
	Cursor  string
	Limit   int
	RefName string
}

// DefaultListLocksOptions returns zero-valued [ListLocksOptions].
func DefaultListLocksOptions() ListLocksOptions { return ListLocksOptions{} }

// ListLocks executes one `list-lock` page over a `download` or `upload` SSH
// session.
func (s *Session) ListLocks(ctx context.Context, opts ListLocksOptions) (lfs.LockListPage, error) {
	locks, _, _, nextCursor, err := s.listLocksPage(ctx, opts, false)
	if err != nil {
		return lfs.LockListPage{}, err
	}
	return lfs.LockListPage{
		Locks:      locks,
		NextCursor: nextCursor,
	}, nil
}

// VerifyLocks executes one `list-lock` verification page over an `upload` SSH
// session, requiring `owner <id> ours|theirs` on every returned lock.
func (s *Session) VerifyLocks(ctx context.Context, opts ListLocksOptions) (lfs.LockVerifyPage, error) {
	if s != nil && s.op != lfs.TransferUpload {
		return lfs.LockVerifyPage{}, &lfs.InvalidOptionsError{Op: "ssh-verify-locks", Option: "Operation", Value: string(s.op), Reason: "SSH lock verification requires an upload exchange"}
	}
	_, ours, theirs, nextCursor, err := s.listLocksPage(ctx, opts, true)
	if err != nil {
		return lfs.LockVerifyPage{}, err
	}
	return lfs.LockVerifyPage{
		Ours:       ours,
		Theirs:     theirs,
		NextCursor: nextCursor,
	}, nil
}

// ListAllLocks follows `next-cursor` across `list-lock` pages within
// `MaxPages`, rejecting repeated non-empty cursors as malformed protocol data.
func (s *Session) ListAllLocks(ctx context.Context, opts ListLocksOptions) ([]lfs.Lock, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.ListAllLocks is misuse")
	}
	if s == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-list-locks", Option: "Session", Reason: "nil Session"}
	}
	seenCursors := make(map[string]bool)
	curOpts := opts
	if curOpts.Cursor != "" {
		seenCursors[curOpts.Cursor] = true
	}
	var all []lfs.Lock
	pages := 0
	for {
		if pages >= s.bounds.MaxPages {
			return nil, &lfs.LimitExceededError{
				Op:          "ssh-list-locks",
				LimitName:   "MaxPages",
				Limit:       int64(s.bounds.MaxPages),
				Observed:    int64(pages + 1),
				HasObserved: true,
				Reason:      "SSH lock listing exceeded MaxPages",
			}
		}
		page, err := s.ListLocks(ctx, curOpts)
		if err != nil {
			return nil, err
		}
		pages++
		all = append(all, page.Locks...)
		if page.NextCursor == "" {
			return all, nil
		}
		if seenCursors[page.NextCursor] {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-list-locks",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "repeated non-empty next-cursor in SSH list-lock pagination",
			}
		}
		seenCursors[page.NextCursor] = true
		curOpts.Cursor = page.NextCursor
	}
}

// VerifyAllLocks follows `next-cursor` across upload `list-lock` verification
// pages within `MaxPages`, rejecting repeated non-empty cursors as malformed
// protocol data and never returning a partial listing on failure.
func (s *Session) VerifyAllLocks(ctx context.Context, opts ListLocksOptions) (ours, theirs []lfs.Lock, err error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.VerifyAllLocks is misuse")
	}
	if s == nil {
		return nil, nil, &lfs.InvalidOptionsError{Op: "ssh-verify-locks", Option: "Session", Reason: "nil Session"}
	}
	seenCursors := make(map[string]bool)
	curOpts := opts
	if curOpts.Cursor != "" {
		seenCursors[curOpts.Cursor] = true
	}
	ours = []lfs.Lock{}
	theirs = []lfs.Lock{}
	pages := 0
	for {
		if pages >= s.bounds.MaxPages {
			return nil, nil, &lfs.LimitExceededError{
				Op:          "ssh-verify-locks",
				LimitName:   "MaxPages",
				Limit:       int64(s.bounds.MaxPages),
				Observed:    int64(pages + 1),
				HasObserved: true,
				Reason:      "SSH lock verification exceeded MaxPages",
			}
		}
		page, pErr := s.VerifyLocks(ctx, curOpts)
		if pErr != nil {
			return nil, nil, pErr
		}
		pages++
		ours = append(ours, page.Ours...)
		theirs = append(theirs, page.Theirs...)
		if page.NextCursor == "" {
			return ours, theirs, nil
		}
		if seenCursors[page.NextCursor] {
			return nil, nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-verify-locks",
				Endpoint: s.endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "repeated non-empty next-cursor in SSH lock verification",
			}
		}
		seenCursors[page.NextCursor] = true
		curOpts.Cursor = page.NextCursor
	}
}

func (s *Session) listLocksPage(ctx context.Context, opts ListLocksOptions, requireOwner bool) (all, ours, theirs []lfs.Lock, nextCursor string, err error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.ListLocks is misuse")
	}
	if s == nil {
		return nil, nil, nil, "", &lfs.InvalidOptionsError{Op: "ssh-list-locks", Option: "Session", Reason: "nil Session"}
	}
	if opts.Limit < 0 {
		return nil, nil, nil, "", &lfs.InvalidOptionsError{Op: "ssh-list-locks", Option: "Limit", Reason: "Limit must be non-negative"}
	}
	if opts.Path != "" {
		if vErr := lfs.ValidateLockPath(opts.Path); vErr != nil {
			return nil, nil, nil, "", vErr
		}
	}
	if strings.ContainsAny(opts.Cursor, "\x00\r\n") || strings.ContainsAny(opts.RefName, "\x00\r\n") || strings.ContainsAny(string(opts.LockID), "\x00\r\n") {
		return nil, nil, nil, "", &lfs.InvalidOptionsError{Op: "ssh-list-locks", Option: "Filter", Reason: "list-lock arguments contain NUL, CR, or LF"}
	}
	if !s.supportsLocking {
		return nil, nil, nil, "", &lfs.EndpointUnavailableError{Op: "ssh-list-locks", Endpoint: s.endpoint, Scheme: "ssh", Adapter: "ssh", Reason: "server did not advertise locking capability"}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, nil, "", &lfs.InvalidOptionsError{Op: "ssh-list-locks", Option: "Session", Reason: "Session is closed"}
	}

	cmd := []string{"list-lock"}
	if opts.Path != "" {
		cmd = append(cmd, "path="+opts.Path)
	}
	if !opts.LockID.IsZero() {
		cmd = append(cmd, "id="+string(opts.LockID))
	}
	if opts.Cursor != "" {
		cmd = append(cmd, "cursor="+opts.Cursor)
	}
	if opts.Limit > 0 {
		cmd = append(cmd, "limit="+strconv.Itoa(opts.Limit))
	}
	if opts.RefName != "" {
		cmd = append(cmd, "refname="+opts.RefName)
	}
	if wErr := s.writeCommandFlush(ctx, cmd...); wErr != nil {
		return nil, nil, nil, "", wErr
	}

	code, args, bodyLines, stErr := s.readStatusMessage(ctx, "ssh-list-locks")
	if stErr != nil {
		return nil, nil, nil, "", stErr
	}
	if code != 200 {
		return nil, nil, nil, "", s.statusToError("ssh-list-locks", code, strings.Join(bodyLines, "\n"), lfs.PayloadPair{}, "")
	}

	all, ours, theirs, pErr := parseListSSHLockBody(s.endpoint, bodyLines, requireOwner)
	if pErr != nil {
		return nil, nil, nil, "", pErr
	}
	return all, ours, theirs, args["next-cursor"], nil
}

func parseSingleSSHLock(op, endpoint string, args map[string]string, bodyLines []string) (lfs.Lock, error) {
	fields := make(map[string]string, 4)
	for _, k := range []string{"id", "path", "locked-at", "ownername"} {
		if v, ok := args[k]; ok {
			fields[k] = v
		}
	}
	for _, ln := range bodyLines {
		if ln == "" {
			continue
		}
		if k, v, ok := strings.Cut(ln, " "); ok && (k == "id" || k == "path" || k == "locked-at" || k == "ownername") {
			fields[k] = v
			continue
		}
		if k, v, ok := strings.Cut(ln, "="); ok && (k == "id" || k == "path" || k == "locked-at" || k == "ownername") {
			fields[k] = v
		}
	}
	id := fields["id"]
	path := fields["path"]
	lockedAtStr := fields["locked-at"]
	ownerName, hasOwnerName := fields["ownername"]
	if id == "" || path == "" || lockedAtStr == "" || !hasOwnerName {
		return lfs.Lock{}, &lfs.EndpointUnavailableError{
			Op:       op,
			Endpoint: endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "incomplete SSH lock record (requires id, path, locked-at, and ownername)",
		}
	}
	if err := lfs.ValidateLockPath(path); err != nil {
		return lfs.Lock{}, &lfs.EndpointUnavailableError{
			Op:       op,
			Endpoint: endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "invalid lock path in SSH lock reply",
			Cause:    err,
		}
	}
	ts, tErr := time.Parse(time.RFC3339Nano, lockedAtStr)
	if tErr != nil {
		return lfs.Lock{}, &lfs.EndpointUnavailableError{
			Op:       op,
			Endpoint: endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "invalid RFC 3339 locked-at timestamp in SSH lock reply",
		}
	}
	return lfs.Lock{
		ID:        lfs.NewLockID(id),
		Path:      path,
		LockedAt:  ts.UTC(),
		OwnerName: ownerName,
	}, nil
}

type partialSSHLock struct {
	id           string
	path         string
	hasPath      bool
	lockedAt     time.Time
	hasLockedAt  bool
	ownerName    string
	hasOwnerName bool
	ownerSide    string
	hasOwnerSide bool
}

func parseListSSHLockBody(endpoint string, lines []string, requireOwner bool) (all, ours, theirs []lfs.Lock, err error) {
	all = []lfs.Lock{}
	ours = []lfs.Lock{}
	theirs = []lfs.Lock{}

	var cur *partialSSHLock
	seenIDs := make(map[string]bool)

	finalizeCur := func() error {
		if cur == nil {
			return nil
		}
		if !cur.hasPath || !cur.hasLockedAt || !cur.hasOwnerName || (requireOwner && !cur.hasOwnerSide) {
			return &lfs.EndpointUnavailableError{
				Op:       "ssh-list-locks",
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   fmt.Sprintf("incomplete SSH list-lock record for lock %q", cur.id),
			}
		}
		lk := lfs.Lock{
			ID:        lfs.NewLockID(cur.id),
			Path:      cur.path,
			LockedAt:  cur.lockedAt,
			OwnerName: cur.ownerName,
		}
		all = append(all, lk)
		switch cur.ownerSide {
		case "ours":
			ours = append(ours, lk)
		case "theirs":
			theirs = append(theirs, lk)
		}
		cur = nil
		return nil
	}

	for _, ln := range lines {
		if ln == "" {
			continue
		}
		kw, rest, ok := strings.Cut(ln, " ")
		if !ok || rest == "" {
			return nil, nil, nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-list-locks",
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "malformed SSH list-lock record line",
			}
		}
		if kw == "lock" {
			if err := finalizeCur(); err != nil {
				return nil, nil, nil, err
			}
			if seenIDs[rest] || strings.Contains(rest, " ") {
				return nil, nil, nil, &lfs.EndpointUnavailableError{
					Op:       "ssh-list-locks",
					Endpoint: endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "duplicate or invalid lock id in SSH list-lock reply",
				}
			}
			seenIDs[rest] = true
			cur = &partialSSHLock{id: rest}
			continue
		}

		if cur == nil {
			return nil, nil, nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-list-locks",
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "SSH list-lock property preceded lock <id> declaration",
			}
		}
		recID, val, hasVal := strings.Cut(rest, " ")
		if !hasVal && kw != "ownername" {
			return nil, nil, nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-list-locks",
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "missing value in SSH list-lock property record",
			}
		}
		if !hasVal && kw == "ownername" {
			// Allow empty ownername represented as `ownername <id> ` (already hasVal=true) or `ownername <id>`.
			recID = rest
			val = ""
		}
		if recID != cur.id {
			return nil, nil, nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-list-locks",
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "non-contiguous lock id in SSH list-lock records",
			}
		}

		switch kw {
		case "path":
			if err := lfs.ValidateLockPath(val); err != nil {
				return nil, nil, nil, &lfs.EndpointUnavailableError{
					Op:       "ssh-list-locks",
					Endpoint: endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "invalid path in SSH list-lock record",
					Cause:    err,
				}
			}
			cur.path = val
			cur.hasPath = true
		case "locked-at":
			ts, tErr := time.Parse(time.RFC3339Nano, val)
			if tErr != nil {
				return nil, nil, nil, &lfs.EndpointUnavailableError{
					Op:       "ssh-list-locks",
					Endpoint: endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "invalid locked-at timestamp in SSH list-lock record",
				}
			}
			cur.lockedAt = ts.UTC()
			cur.hasLockedAt = true
		case "ownername":
			cur.ownerName = val
			cur.hasOwnerName = true
		case "owner":
			if val != "ours" && val != "theirs" {
				return nil, nil, nil, &lfs.EndpointUnavailableError{
					Op:       "ssh-list-locks",
					Endpoint: endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "SSH list-lock owner field must be ours or theirs",
				}
			}
			cur.ownerSide = val
			cur.hasOwnerSide = true
		default:
			return nil, nil, nil, &lfs.EndpointUnavailableError{
				Op:       "ssh-list-locks",
				Endpoint: endpoint,
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   fmt.Sprintf("unknown SSH list-lock property %q", lfs.RedactDiagnostic(kw)),
			}
		}
	}

	if err := finalizeCur(); err != nil {
		return nil, nil, nil, err
	}
	return all, ours, theirs, nil
}

// CloseGracefully sends a flushed `quit` command and awaits flushed `status
// 200` before closing the underlying SSH conversation, treating premature EOF
// as [*transport.CarrierFailureError] and context cancellation as permission to
// close immediately without completing the `quit` handshake.
func (s *Session) CloseGracefully(ctx context.Context) error {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.CloseGracefully is misuse")
	}
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	if ctx.Err() != nil {
		_ = s.conv.Close()
		s.teardownIdleAdapters()
		return ctx.Err()
	}

	if err := s.writeCommandFlush(ctx, "quit"); err != nil {
		_ = s.conv.Close()
		s.teardownIdleAdapters()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return transport.NewCarrierFailureError("ssh", transport.ConversationStream, "quit", s.endpoint, "failed writing quit command", err)
	}
	code, _, bodyLines, stErr := s.readStatusMessage(ctx, "quit")
	closeErr := s.conv.Close()
	s.teardownIdleAdapters()
	if stErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(stErr, transport.ErrCarrierFailure) {
			return stErr
		}
		return transport.NewCarrierFailureError("ssh", transport.ConversationStream, "quit", s.endpoint, "failed reading quit status 200", stErr)
	}
	if code != 200 {
		return s.statusToError("quit", code, strings.Join(bodyLines, "\n"), lfs.PayloadPair{}, "")
	}
	return closeErr
}

// Close aborts and closes the underlying SSH conversation immediately without
// performing a `quit` round-trip.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	err := s.conv.Close()
	s.teardownIdleAdapters()
	return err
}

// Client executes multi-object pure-SSH v3 downloads and uploads, re-batching
// expired actions within `Bounds.MaxRetries`, preserving per-object errors, and
// retaining uploaded item state across verify retries.
type Client struct {
	base SessionOptions
}

// NewClient constructs a pure-SSH [*Client] from opts.
func NewClient(opts SessionOptions) (*Client, error) {
	if opts.Address.IsZero() || opts.Address.Kind() != transport.AddressSSH {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-client", Option: "Address", Reason: "Address must be a non-zero parsed SSH address"}
	}
	if opts.Opener == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-client", Option: "Opener", Reason: "SSHCommandOpener is required"}
	}
	if fn, ok := opts.Opener.(transport.SSHCommandOpenerFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-client", Option: "Opener", Reason: "nil SSHCommandOpenerFunc"}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return nil, &lfs.InvalidOptionsError{Op: "ssh-client", Option: "Clock", Reason: "nil object.ClockFunc"}
	}
	if err := ValidateTransferBounds("ssh-client", opts.Bounds); err != nil {
		return nil, err
	}
	if err := transport.ValidateSSHOptionLookalikes(opts.Address); err != nil {
		return nil, err
	}
	opts.Credentials = slices.Clone(opts.Credentials)
	return &Client{base: opts}, nil
}

func isTransientSSHStatusError(err error) bool {
	var br *lfs.BatchRejectedError
	if errors.As(err, &br) {
		switch br.StatusCode {
		case 429, 500, 502, 503, 504:
			return true
		}
	}
	return false
}

func sleepSSHRetryBackoff(ctx context.Context, attempt int, maxDelay time.Duration) error {
	if maxDelay <= 0 {
		return ctx.Err()
	}
	base := 50 * time.Millisecond
	shift := min(attempt, 16)
	delay := min(base<<shift, maxDelay)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// DownloadBatch downloads `pairs` into `store` over pure-SSH v3, skipping
// payloads already present in `store` and zero-size payloads without network
// transfers.
func (c *Client) DownloadBatch(
	ctx context.Context,
	store lfs.PayloadWriter,
	pairs []lfs.PayloadPair,
	refName string,
) (TransferBatchResult, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Client.DownloadBatch is misuse")
	}
	if c == nil {
		return TransferBatchResult{}, &lfs.InvalidOptionsError{Op: "ssh-download", Option: "Client", Reason: "nil Client"}
	}
	if store == nil {
		return TransferBatchResult{}, &lfs.InvalidOptionsError{Op: "ssh-download", Option: "Store", Reason: "nil PayloadWriter"}
	}
	dedup, err := lfs.ValidateBatchPairs("ssh-download", pairs)
	if err != nil {
		return TransferBatchResult{}, err
	}
	for _, p := range dedup {
		if err := lfs.CheckKnownSizeAdmission("ssh-download", p.Size, c.base.Bounds.PayloadBounds); err != nil {
			return TransferBatchResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return TransferBatchResult{}, err
	}

	res := TransferBatchResult{
		Endpoint: lfs.RedactEndpoint(c.base.Address.Raw()),
		Outcomes: make([]ObjectTransferOutcome, len(dedup)),
	}
	presence, hasPresence := lfs.UnwrapPayloadAs[lfs.PayloadPresence](store)
	var needed []lfs.PayloadPair
	neededIdx := make(map[lfs.PayloadPair]int, len(dedup))
	for i, p := range dedup {
		res.Outcomes[i] = ObjectTransferOutcome{Pair: p}
		if p.Size == 0 {
			res.Outcomes[i].SkippedExisting = true
			continue
		}
		if hasPresence {
			has, hErr := presence.HasPayload(ctx, p)
			if hErr != nil {
				return res, hErr
			}
			if has {
				res.Outcomes[i].SkippedExisting = true
				continue
			}
		}
		neededIdx[p] = i
		needed = append(needed, p)
	}
	if len(needed) == 0 {
		return res, nil
	}
	if c.base.Bounds.Concurrency == 0 {
		return res, &lfs.LimitExceededError{
			Op:        "ssh-download",
			LimitName: "Concurrency",
			Limit:     0,
			Reason:    "zero Concurrency admits no non-empty payload transfer",
		}
	}

	sOpts := c.base
	sOpts.Operation = lfs.TransferDownload
	sess, err := OpenSession(ctx, sOpts)
	if err != nil {
		return res, err
	}
	defer func() { _ = sess.Close() }()

	answers, err := sess.Batch(ctx, needed, refName)
	if err != nil {
		return res, err
	}

	var firstErr error
	for _, ans := range answers {
		outIdx := neededIdx[ans.Pair]
		rowOut, _, rErr := sess.ExecuteDownloadRow(ctx, store, ans, refName)
		res.Outcomes[outIdx] = rowOut
		if rErr != nil && firstErr == nil {
			firstErr = rErr
		}
	}

	qErr := sess.CloseGracefully(ctx)
	if firstErr != nil {
		return res, firstErr
	}
	if qErr != nil {
		return res, qErr
	}
	return res, nil
}

// ExecuteDownloadRow executes the download of a single already-negotiated
// [BatchObjectAnswer] on s, enforcing `Concurrency`, action expiry re-batching,
// and transient `429`/`5xx` retries with `MaxRetryDelay`.
func (s *Session) ExecuteDownloadRow(
	ctx context.Context,
	store lfs.PayloadWriter,
	row BatchObjectAnswer,
	refName string,
) (outcome ObjectTransferOutcome, mutated bool, err error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.ExecuteDownloadRow is misuse")
	}
	if s == nil {
		return ObjectTransferOutcome{}, false, &lfs.InvalidOptionsError{Op: "ssh-download", Option: "Session", Reason: "nil Session"}
	}
	if store == nil {
		return ObjectTransferOutcome{}, false, &lfs.InvalidOptionsError{Op: "ssh-download", Option: "Store", Reason: "nil PayloadWriter"}
	}
	if s.op != lfs.TransferDownload {
		return ObjectTransferOutcome{}, false, &lfs.InvalidOptionsError{Op: "ssh-download", Option: "Operation", Value: string(s.op), Reason: "SSH download requires a download exchange"}
	}
	if strings.ContainsAny(refName, "\x00\r\n") {
		return ObjectTransferOutcome{}, false, &lfs.InvalidOptionsError{Op: "ssh-download", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	if err := row.Pair.ValidateForStorage("ssh-download"); err != nil {
		return ObjectTransferOutcome{}, false, err
	}
	if err := lfs.CheckKnownSizeAdmission("ssh-download", row.Pair.Size, s.bounds.PayloadBounds); err != nil {
		return ObjectTransferOutcome{}, false, err
	}
	outcome.Pair = row.Pair
	if row.Err == nil && row.Pair.Size > 0 && s.bounds.Concurrency == 0 {
		limErr := &lfs.LimitExceededError{
			Op:        "ssh-download",
			LimitName: "Concurrency",
			Limit:     0,
			Reason:    "zero Concurrency admits no non-empty payload transfer",
		}
		outcome.Err = limErr
		return outcome, false, limErr
	}
	if err := ctx.Err(); err != nil {
		outcome.Err = err
		return outcome, false, err
	}
	if row.Err != nil {
		outcome.Err = row.Err
		return outcome, false, row.Err
	}
	if row.Pair.Size > 0 && !row.HasDownload {
		noActErr := &lfs.EndpointUnavailableError{
			Op:       "ssh-download",
			Endpoint: s.endpoint,
			Scheme:   "ssh",
			Adapter:  "ssh",
			Reason:   "SSH batch answer missing required download action",
		}
		outcome.Err = noActErr
		return outcome, false, noActErr
	}

	act := row.Download
	var putRes lfs.PutPayloadResult
	var dlErr error
	for attempt := 0; attempt <= s.bounds.MaxRetries; attempt++ {
		if cErr := ctx.Err(); cErr != nil {
			dlErr = cErr
			break
		}
		if row.Pair.Size > 0 && act.ExpiredAt(s.now()) {
			if attempt == s.bounds.MaxRetries {
				dlErr = &lfs.EndpointUnavailableError{
					Op:       "ssh-download",
					Endpoint: s.endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "SSH download action remained expired after MaxRetries",
				}
				break
			}
			reAns, rErr := s.Batch(ctx, []lfs.PayloadPair{row.Pair}, refName)
			if rErr != nil {
				dlErr = rErr
				break
			}
			if reAns[0].Err != nil {
				dlErr = reAns[0].Err
				break
			}
			if !reAns[0].HasDownload {
				dlErr = &lfs.EndpointUnavailableError{
					Op:       "ssh-download",
					Endpoint: s.endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "SSH batch answer missing required download action",
				}
				break
			}
			act = reAns[0].Download
			continue
		}
		mutated = true
		putRes, dlErr = s.DownloadPayload(ctx, store, row.Pair, act)
		if dlErr == nil {
			break
		}
		if isTransientSSHStatusError(dlErr) && attempt < s.bounds.MaxRetries {
			if bErr := sleepSSHRetryBackoff(ctx, attempt, s.bounds.MaxRetryDelay); bErr != nil {
				dlErr = bErr
				break
			}
			continue
		}
		break
	}
	if dlErr != nil {
		outcome.Err = dlErr
		return outcome, mutated, dlErr
	}
	outcome.Downloaded = true
	outcome.PutResult = putRes
	return outcome, mutated, nil
}

// UploadBatch uploads `pairs` from `store` over pure-SSH v3, retaining
// peer-accepted upload state across verify retries.
func (c *Client) UploadBatch(
	ctx context.Context,
	store lfs.PayloadReader,
	pairs []lfs.PayloadPair,
	refName string,
) (TransferBatchResult, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Client.UploadBatch is misuse")
	}
	if c == nil {
		return TransferBatchResult{}, &lfs.InvalidOptionsError{Op: "ssh-upload", Option: "Client", Reason: "nil Client"}
	}
	if store == nil {
		return TransferBatchResult{}, &lfs.InvalidOptionsError{Op: "ssh-upload", Option: "Store", Reason: "nil PayloadReader"}
	}
	dedup, err := lfs.ValidateBatchPairs("ssh-upload", pairs)
	if err != nil {
		return TransferBatchResult{}, err
	}
	for _, p := range dedup {
		if err := lfs.CheckKnownSizeAdmission("ssh-upload", p.Size, c.base.Bounds.PayloadBounds); err != nil {
			return TransferBatchResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return TransferBatchResult{}, err
	}

	res := TransferBatchResult{
		Endpoint: lfs.RedactEndpoint(c.base.Address.Raw()),
		Outcomes: make([]ObjectTransferOutcome, len(dedup)),
	}
	var nonZero []lfs.PayloadPair
	idxByPair := make(map[lfs.PayloadPair]int, len(dedup))
	for i, p := range dedup {
		res.Outcomes[i] = ObjectTransferOutcome{Pair: p}
		if p.Size == 0 {
			res.Outcomes[i].SkippedExisting = true
			continue
		}
		idxByPair[p] = i
		nonZero = append(nonZero, p)
	}
	if len(nonZero) == 0 {
		return res, nil
	}

	sOpts := c.base
	sOpts.Operation = lfs.TransferUpload
	sess, err := OpenSession(ctx, sOpts)
	if err != nil {
		return res, err
	}
	defer func() { _ = sess.Close() }()

	answers, err := sess.Batch(ctx, nonZero, refName)
	if err != nil {
		return res, err
	}

	var firstErr error
	for _, ans := range answers {
		outIdx := idxByPair[ans.Pair]
		if ans.Err != nil {
			res.Outcomes[outIdx].Err = ans.Err
			if firstErr == nil {
				firstErr = ans.Err
			}
			continue
		}
		if ans.AlreadyPresent {
			res.Outcomes[outIdx].SkippedExisting = true
			continue
		}
		rowOut, _, rErr := sess.ExecuteUploadRow(ctx, store, ans, refName)
		res.Outcomes[outIdx] = rowOut
		if rErr != nil {
			if firstErr == nil {
				firstErr = rErr
			}
			if errors.Is(rErr, lfs.ErrOutcomeUnknown) {
				return res, firstErr
			}
		}
	}

	qErr := sess.CloseGracefully(ctx)
	if firstErr != nil {
		return res, firstErr
	}
	if qErr != nil {
		return res, qErr
	}
	return res, nil
}

// ExecuteUploadRow executes the upload and optional verification of a single
// already-negotiated [BatchObjectAnswer] on s, enforcing `Concurrency`, action
// expiry re-batching, transient `429`/`5xx` retries with `MaxRetryDelay`, and
// verified-vs-actionless rediscovery.
func (s *Session) ExecuteUploadRow(
	ctx context.Context,
	store lfs.PayloadReader,
	row BatchObjectAnswer,
	refName string,
) (outcome ObjectTransferOutcome, mutated bool, err error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in Session.ExecuteUploadRow is misuse")
	}
	if s == nil {
		return ObjectTransferOutcome{}, false, &lfs.InvalidOptionsError{Op: "ssh-upload", Option: "Session", Reason: "nil Session"}
	}
	if store == nil {
		return ObjectTransferOutcome{}, false, &lfs.InvalidOptionsError{Op: "ssh-upload", Option: "Store", Reason: "nil PayloadReader"}
	}
	if s.op != lfs.TransferUpload {
		return ObjectTransferOutcome{}, false, &lfs.InvalidOptionsError{Op: "ssh-upload", Option: "Operation", Value: string(s.op), Reason: "SSH upload requires an upload exchange"}
	}
	if strings.ContainsAny(refName, "\x00\r\n") {
		return ObjectTransferOutcome{}, false, &lfs.InvalidOptionsError{Op: "ssh-upload", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	if err := row.Pair.ValidateForStorage("ssh-upload"); err != nil {
		return ObjectTransferOutcome{}, false, err
	}
	if err := lfs.CheckKnownSizeAdmission("ssh-upload", row.Pair.Size, s.bounds.PayloadBounds); err != nil {
		return ObjectTransferOutcome{}, false, err
	}
	outcome.Pair = row.Pair
	if row.Err == nil && !row.AlreadyPresent && row.HasUpload && s.bounds.Concurrency == 0 {
		lErr := &lfs.LimitExceededError{
			Op:        "ssh-upload",
			LimitName: "Concurrency",
			Limit:     0,
			Reason:    "zero Concurrency admits no non-empty payload transfer",
		}
		outcome.Err = lErr
		return outcome, false, lErr
	}
	if err := ctx.Err(); err != nil {
		outcome.Err = err
		return outcome, false, err
	}
	if row.Err != nil {
		outcome.Err = row.Err
		return outcome, false, row.Err
	}
	if row.AlreadyPresent || !row.HasUpload {
		outcome.SkippedExisting = true
		return outcome, false, nil
	}

	upAct := row.Upload
	verAct := row.Verify
	hasVer := row.HasVerify
	var upErr error
	for attempt := 0; attempt <= s.bounds.MaxRetries; attempt++ {
		if cErr := ctx.Err(); cErr != nil {
			upErr = cErr
			break
		}
		if upAct.ExpiredAt(s.now()) {
			if attempt == s.bounds.MaxRetries {
				upErr = &lfs.EndpointUnavailableError{
					Op:       "ssh-upload",
					Endpoint: s.endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "SSH upload action remained expired after MaxRetries",
				}
				break
			}
			reAns, rErr := s.Batch(ctx, []lfs.PayloadPair{row.Pair}, refName)
			if rErr != nil {
				upErr = rErr
				break
			}
			if reAns[0].Err != nil {
				upErr = reAns[0].Err
				break
			}
			if reAns[0].AlreadyPresent || !reAns[0].HasUpload {
				outcome.SkippedExisting = true
				return outcome, mutated, nil
			}
			upAct = reAns[0].Upload
			verAct = reAns[0].Verify
			hasVer = reAns[0].HasVerify
			continue
		}
		mutated = true
		upErr = s.UploadPayload(ctx, store, row.Pair, upAct)
		if upErr == nil {
			break
		}
		if isTransientSSHStatusError(upErr) && attempt < s.bounds.MaxRetries {
			if bErr := sleepSSHRetryBackoff(ctx, attempt, s.bounds.MaxRetryDelay); bErr != nil {
				upErr = bErr
				break
			}
			continue
		}
		break
	}
	if upErr != nil {
		outcome.Err = upErr
		return outcome, mutated, upErr
	}
	// Record Uploaded BEFORE verification so verify failure retains uploaded state!
	outcome.Uploaded = true

	if hasVer {
		var vErr error
		for vAttempt := 0; vAttempt <= s.bounds.MaxRetries; vAttempt++ {
			if verAct.ExpiredAt(s.now()) {
				if vAttempt == s.bounds.MaxRetries {
					vErr = &lfs.EndpointUnavailableError{
						Op:       "ssh-verify",
						Endpoint: s.endpoint,
						Scheme:   "ssh",
						Adapter:  "ssh",
						Reason:   "SSH verify action remained expired after MaxRetries",
					}
					break
				}
				reAns, rErr := s.Batch(ctx, []lfs.PayloadPair{row.Pair}, refName)
				if rErr != nil {
					vErr = rErr
					break
				}
				if reAns[0].Err != nil {
					vErr = reAns[0].Err
					break
				}
				if reAns[0].HasVerify {
					verAct = reAns[0].Verify
					continue
				}
				if reAns[0].AlreadyPresent && !reAns[0].HasUpload {
					vErr = nil
					break
				}
				vErr = &lfs.EndpointUnavailableError{
					Op:       "ssh-verify",
					Endpoint: s.endpoint,
					Scheme:   "ssh",
					Adapter:  "ssh",
					Reason:   "SSH verify action rediscovery returned upload without verify",
				}
				break
			}
			vErr = s.VerifyPayload(ctx, row.Pair, verAct)
			if vErr == nil {
				break
			}
			if isTransientSSHStatusError(vErr) && vAttempt < s.bounds.MaxRetries {
				if bErr := sleepSSHRetryBackoff(ctx, vAttempt, s.bounds.MaxRetryDelay); bErr != nil {
					vErr = bErr
					break
				}
				continue
			}
			break
		}
		if vErr != nil {
			outcome.Err = vErr
			return outcome, mutated, vErr
		}
		outcome.Verified = true
	}
	return outcome, mutated, nil
}

// TransferServerOptions configures [ServeTransfer] using plain scalar fields
// paired with [DefaultTransferServerOptions].
type TransferServerOptions struct {
	Repo            lfs.RepositoryID
	Principal       lfs.PrincipalID
	PrincipalName   string
	Operation       lfs.TransferOperation
	Payloads        lfs.ServerPayloadStore
	Locks           lfs.LockStore
	Authorizer      lfs.ServerAuthorizer
	LockAuthorizer  lfs.LockAuthorizer
	ActionMinter    TransferActionMinter
	ActionValidator TransferActionValidator
	Bounds          TransferBounds
	MaxTTL          time.Duration
	Clock           object.Clock
}

// DefaultTransferServerOptions returns [TransferServerOptions] initialized with
// [DefaultTransferBounds] and a 15-minute `MaxTTL`.
func DefaultTransferServerOptions() TransferServerOptions {
	return TransferServerOptions{
		Bounds: DefaultTransferBounds(),
		MaxTTL: 15 * time.Minute,
	}
}

// TransferServerResult summarizes every durable payload upload and lock
// mutation committed during a [ServeTransfer] session, preserved even if a
// subsequent response write fails.
type TransferServerResult struct {
	Uploads       []lfs.PutPayloadResult
	CreatedLocks  []lfs.Lock
	UnlockedLocks []lfs.Lock
}

// ServeTransfer serves a symmetric `git-lfs-transfer` pure-SSH v3 session over
// `(r, w)` without requiring `net/http` or an assembled repository.
func ServeTransfer(
	ctx context.Context,
	r io.Reader,
	w io.Writer,
	opts TransferServerOptions,
) (TransferServerResult, error) {
	if ctx == nil {
		panic("lfs/ssh: nil context.Context in ServeTransfer is misuse")
	}
	var result TransferServerResult
	if r == nil || w == nil {
		return result, &lfs.InvalidOptionsError{Op: "serve-transfer", Option: "Stream", Reason: "nil input or output stream"}
	}
	if opts.Repo.IsZero() {
		return result, &lfs.InvalidOptionsError{Op: "serve-transfer", Option: "Repo", Reason: "repository identity is required"}
	}
	if !opts.Operation.ValidDirection() {
		return result, &lfs.InvalidOptionsError{Op: "serve-transfer", Option: "Operation", Value: string(opts.Operation), Reason: "Operation must be download or upload"}
	}
	if opts.Payloads == nil {
		return result, &lfs.InvalidOptionsError{Op: "serve-transfer", Option: "Payloads", Reason: "ServerPayloadStore is required"}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return result, &lfs.InvalidOptionsError{Op: "serve-transfer", Option: "Clock", Reason: "nil object.ClockFunc"}
	}
	if opts.MaxTTL < 0 {
		return result, &lfs.InvalidOptionsError{Op: "serve-transfer", Option: "MaxTTL", Reason: "MaxTTL must be non-negative"}
	}
	if err := ValidateTransferBounds("serve-transfer", opts.Bounds); err != nil {
		return result, err
	}
	if err := lfs.CheckStoreOwner(opts.Payloads, opts.Repo, "serve-transfer"); err != nil {
		return result, err
	}
	if opts.Bounds.MaxControlPackets == 0 || opts.Bounds.MaxControlBytes == 0 {
		return result, &lfs.LimitExceededError{
			Op:        "serve-transfer",
			LimitName: "MaxControlBytes",
			Limit:     0,
			Reason:    "zero control packet or byte limit admits no SSH handshake",
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	effR := r
	effW := w
	var idleR *iobound.DeadlineReader
	var idleW *iobound.DeadlineWriter
	if opts.Bounds.PayloadBounds.IdleTimeout > 0 || ctx.Done() != nil {
		if !canReadDeadline(r) && !iobound.IsImmediateReader(r) {
			idleR = iobound.NewDeadlineReader(r, iobound.ReaderOptions{Persistent: true})
			effR = idleR
		}
		if !canWriteDeadline(w) && !iobound.IsImmediateWriter(w) {
			idleW = iobound.NewDeadlineWriter(w, iobound.WriterOptions{Persistent: true})
			effW = idleW
		}
	}
	if idleR != nil {
		defer idleR.Stop()
	}
	if idleW != nil {
		defer idleW.Stop()
	}

	var rdLim pktline.Limits
	if opts.Bounds.PayloadBounds.IdleTimeout > 0 && canReadDeadline(effR) {
		rdLim.IdleTimeout = opt.Of(opts.Bounds.PayloadBounds.IdleTimeout)
	}
	rd, rErr := pktline.NewReaderWithOptions(effR, pktline.ReaderOptions{
		Service:         "git-lfs-transfer",
		Phase:           "serve",
		MaxPacketLength: opt.Of(MaxTransferPacketBytes),
		Limits:          rdLim,
	})
	if rErr != nil {
		return result, rErr
	}
	var wrLim pktline.Limits
	if opts.Bounds.PayloadBounds.IdleTimeout > 0 && canWriteDeadline(effW) {
		wrLim.IdleTimeout = opt.Of(opts.Bounds.PayloadBounds.IdleTimeout)
	}
	wr, wErr := pktline.NewWriterWithOptions(effW, pktline.WriterOptions{
		Service:         "git-lfs-transfer",
		Phase:           "serve",
		MaxPacketLength: opt.Of(MaxTransferPacketBytes),
		Limits:          wrLim,
	})
	if wErr != nil {
		return result, wErr
	}

	srv := &transferServer{
		opts:   opts,
		rd:     rd,
		wr:     wr,
		result: &result,
	}
	err := srv.serve(ctx)
	var perr *pktline.ProtocolError
	if errors.As(err, &perr) && perr.Limit == pktline.LimitIdle {
		return result, &lfs.LimitExceededError{
			Op:        "serve-transfer",
			LimitName: "IdleTimeout",
			Limit:     opts.Bounds.PayloadBounds.IdleTimeout.Milliseconds(),
			Reason:    "git-lfs-transfer stream idle timeout exceeded",
			Cause:     err,
		}
	}
	return result, err
}

type transferServer struct {
	opts   TransferServerOptions
	rd     *pktline.Reader
	wr     *pktline.Writer
	result *TransferServerResult
}

func (s *transferServer) now() time.Time {
	if s.opts.Clock != nil {
		return s.opts.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *transferServer) writeStatus(ctx context.Context, code int, args []string, bodyLines []string) error {
	if _, err := s.wr.WriteText(ctx, fmt.Sprintf("status %03d", code)); err != nil {
		return err
	}
	for _, a := range args {
		if _, err := s.wr.WriteText(ctx, a); err != nil {
			return err
		}
	}
	if len(bodyLines) > 0 {
		if err := s.wr.WriteDelim(ctx); err != nil {
			return err
		}
		for _, ln := range bodyLines {
			if _, err := s.wr.WriteText(ctx, ln); err != nil {
				return err
			}
		}
	}
	return s.wr.WriteFlush(ctx)
}

func (s *transferServer) readCommandSection(ctx context.Context) (lines []string, hasBody bool, eof bool, err error) {
	var pkts int64
	var bytesSeen int64
	for {
		pkt, rErr := s.rd.ReadPacket(ctx)
		if rErr != nil {
			if errors.Is(rErr, io.EOF) && pkts == 0 {
				return nil, false, true, nil
			}
			return nil, false, false, rErr
		}
		pkts++
		if pkts > s.opts.Bounds.MaxControlPackets {
			return nil, false, false, &lfs.LimitExceededError{
				Op:          "serve-transfer",
				LimitName:   "MaxControlPackets",
				Limit:       s.opts.Bounds.MaxControlPackets,
				Observed:    pkts,
				HasObserved: true,
				Reason:      "inbound SSH command exceeded MaxControlPackets",
			}
		}
		switch pkt.Kind {
		case pktline.KindFlush:
			return lines, false, false, nil
		case pktline.KindDelim:
			return lines, true, false, nil
		case pktline.KindData:
			bytesSeen += int64(len(pkt.Payload))
			if bytesSeen > s.opts.Bounds.MaxControlBytes {
				return nil, false, false, &lfs.LimitExceededError{
					Op:          "serve-transfer",
					LimitName:   "MaxControlBytes",
					Limit:       s.opts.Bounds.MaxControlBytes,
					Observed:    bytesSeen,
					HasObserved: true,
					Reason:      "inbound SSH command exceeded MaxControlBytes",
				}
			}
			lines = append(lines, trimPacketLF(pkt.Payload))
		default:
			return nil, false, false, &lfs.EndpointUnavailableError{
				Op:     "serve-transfer",
				Scheme: "ssh",
				Reason: "unexpected packet kind in inbound SSH command",
			}
		}
	}
}

func (s *transferServer) readBodyLinesUntilFlush(ctx context.Context) ([]string, error) {
	var lines []string
	var pkts int64
	var bytesSeen int64
	for {
		pkt, rErr := s.rd.ReadPacket(ctx)
		if rErr != nil {
			return nil, rErr
		}
		pkts++
		if pkts > s.opts.Bounds.MaxControlPackets {
			return nil, &lfs.LimitExceededError{
				Op:          "serve-transfer",
				LimitName:   "MaxControlPackets",
				Limit:       s.opts.Bounds.MaxControlPackets,
				Observed:    pkts,
				HasObserved: true,
				Reason:      "inbound SSH body exceeded MaxControlPackets",
			}
		}
		switch pkt.Kind {
		case pktline.KindFlush:
			return lines, nil
		case pktline.KindData:
			bytesSeen += int64(len(pkt.Payload))
			if bytesSeen > s.opts.Bounds.MaxControlBytes {
				return nil, &lfs.LimitExceededError{
					Op:          "serve-transfer",
					LimitName:   "MaxControlBytes",
					Limit:       s.opts.Bounds.MaxControlBytes,
					Observed:    bytesSeen,
					HasObserved: true,
					Reason:      "inbound SSH body exceeded MaxControlBytes",
				}
			}
			lines = append(lines, trimPacketLF(pkt.Payload))
		default:
			return nil, &lfs.EndpointUnavailableError{
				Op:     "serve-transfer",
				Scheme: "ssh",
				Reason: "unexpected packet kind in inbound SSH body",
			}
		}
	}
}

func (s *transferServer) drainBodyToFlush(ctx context.Context) error {
	var packets int64
	var bytesRead int64
	for {
		pkt, err := s.rd.ReadPacket(ctx)
		if err != nil {
			return err
		}
		if pkt.Kind == pktline.KindFlush {
			return nil
		}
		packets++
		bytesRead += int64(len(pkt.Payload))
		if packets > s.opts.Bounds.MaxControlPackets {
			return &lfs.LimitExceededError{
				Op:          "serve-transfer",
				LimitName:   "MaxControlPackets",
				Limit:       s.opts.Bounds.MaxControlPackets,
				Observed:    packets,
				HasObserved: true,
				Reason:      "inbound SSH body drain exceeded MaxControlPackets",
			}
		}
		if bytesRead > s.opts.Bounds.MaxControlBytes {
			return &lfs.LimitExceededError{
				Op:          "serve-transfer",
				LimitName:   "MaxControlBytes",
				Limit:       s.opts.Bounds.MaxControlBytes,
				Observed:    bytesRead,
				HasObserved: true,
				Reason:      "inbound SSH body drain exceeded MaxControlBytes",
			}
		}
	}
}

func (s *transferServer) serve(ctx context.Context) error {
	// 1. Advertise capabilities and negotiate version 1.
	if _, err := s.wr.WriteText(ctx, "version=1"); err != nil {
		return err
	}
	if s.opts.Locks != nil {
		if _, err := s.wr.WriteText(ctx, "locking"); err != nil {
			return err
		}
	}
	if err := s.wr.WriteFlush(ctx); err != nil {
		return err
	}

	verLines, hasVerBody, eof, err := s.readCommandSection(ctx)
	if err != nil {
		return err
	}
	if eof {
		return transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "handshake", "", "client disconnected before version 1 negotiation", io.EOF)
	}
	if hasVerBody {
		if dErr := s.drainBodyToFlush(ctx); dErr != nil {
			return dErr
		}
	}
	if len(verLines) != 1 || verLines[0] != "version 1" {
		_ = s.writeStatus(ctx, 400, nil, []string{"Expected version 1 negotiation"})
		return &lfs.EndpointUnavailableError{
			Op:     "serve-transfer",
			Scheme: "ssh",
			Reason: "client failed to negotiate version 1",
		}
	}
	if err := s.writeStatus(ctx, 200, nil, nil); err != nil {
		return err
	}

	// 2. Command loop until `quit`.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		cmdLines, hasBody, cmdEOF, rErr := s.readCommandSection(ctx)
		if rErr != nil {
			return rErr
		}
		if cmdEOF {
			return transport.NewCarrierFailureError("ssh-server", transport.ConversationStream, "command", "", "premature client EOF before quit", io.EOF)
		}
		if len(cmdLines) == 0 {
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			if wErr := s.writeStatus(ctx, 422, nil, []string{"Empty command"}); wErr != nil {
				return wErr
			}
			continue
		}

		head := cmdLines[0]
		args, argErr := parseServerKVArgs(cmdLines[1:])
		if argErr != nil {
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			if wErr := s.writeStatus(ctx, 422, nil, []string{"Malformed command arguments"}); wErr != nil {
				return wErr
			}
			continue
		}

		switch {
		case head == "quit":
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			return s.writeStatus(ctx, 200, nil, nil)
		case head == "batch":
			if err := s.handleBatch(ctx, args, hasBody); err != nil {
				return err
			}
		case strings.HasPrefix(head, "get-object "):
			oidStr := strings.TrimPrefix(head, "get-object ")
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			if err := s.handleGetObject(ctx, oidStr, args); err != nil {
				return err
			}
		case strings.HasPrefix(head, "put-object "):
			oidStr := strings.TrimPrefix(head, "put-object ")
			if err := s.handlePutObject(ctx, oidStr, args, hasBody); err != nil {
				return err
			}
		case strings.HasPrefix(head, "verify-object "):
			oidStr := strings.TrimPrefix(head, "verify-object ")
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			if err := s.handleVerifyObject(ctx, oidStr, args); err != nil {
				return err
			}
		case head == "lock":
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			if err := s.handleCreateLock(ctx, args); err != nil {
				return err
			}
		case head == "list-lock":
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			if err := s.handleListLock(ctx, args); err != nil {
				return err
			}
		case strings.HasPrefix(head, "unlock "):
			lockID := strings.TrimPrefix(head, "unlock ")
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			if err := s.handleUnlock(ctx, lockID, args); err != nil {
				return err
			}
		default:
			if hasBody {
				if dErr := s.drainBodyToFlush(ctx); dErr != nil {
					return dErr
				}
			}
			if err := s.writeStatus(ctx, 501, nil, []string{"Unsupported command"}); err != nil {
				return err
			}
		}
	}
}

func parseServerKVArgs(lines []string) (map[string]string, error) {
	m := make(map[string]string, len(lines))
	for _, ln := range lines {
		k, v, ok := strings.Cut(ln, "=")
		if !ok || k == "" {
			return nil, errors.New("invalid key=value argument")
		}
		if _, dup := m[k]; dup {
			return nil, errors.New("duplicate key=value argument")
		}
		m[k] = v
	}
	return m, nil
}

func (s *transferServer) handleBatch(ctx context.Context, args map[string]string, hasBody bool) error {
	var bodyLines []string
	if hasBody {
		var err error
		bodyLines, err = s.readBodyLinesUntilFlush(ctx)
		if err != nil {
			return err
		}
	}
	refName := args["refname"]
	hashAlgo := args["hash-algo"]
	if hashAlgo == "" {
		hashAlgo = "sha256"
	}

	// Repository-level authorization check BEFORE existence-dependent lookup.
	if aErr := runServerAuth(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: s.opts.Operation,
		RefName:   refName,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			if s.opts.Operation == lfs.TransferDownload {
				return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
			}
			return s.writeStatus(ctx, 403, nil, []string{"Access denied"})
		}
		if errors.Is(aErr, context.Canceled) || errors.Is(aErr, context.DeadlineExceeded) {
			return aErr
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return aErr
	}

	if len(bodyLines) > s.opts.Bounds.MaxObjects {
		return s.writeStatus(ctx, 413, nil, []string{"Batch exceeds MaxObjects"})
	}

	if hashAlgo != "sha256" {
		var rows []string
		for _, ln := range bodyLines {
			if ln == "" {
				continue
			}
			f := strings.Fields(ln)
			if len(f) != 2 {
				return s.writeStatus(ctx, 422, nil, []string{"Malformed batch object line"})
			}
			rows = append(rows, fmt.Sprintf("%s %s error code=409 message=Unsupported%%20hash%%20algorithm", f[0], f[1]))
		}
		return s.writeStatus(ctx, 200, nil, rows)
	}

	rawPairs := make([]lfs.PayloadPair, 0, len(bodyLines))
	for _, ln := range bodyLines {
		if ln == "" {
			continue
		}
		f := strings.Fields(ln)
		if len(f) != 2 {
			return s.writeStatus(ctx, 422, nil, []string{"Malformed batch object line"})
		}
		oid, oErr := lfs.ParseOID(f[0])
		sz, sErr := strconv.ParseInt(f[1], 10, 64)
		if oErr != nil || sErr != nil {
			return s.writeStatus(ctx, 422, nil, []string{"Invalid batch oid or size"})
		}
		rawPairs = append(rawPairs, lfs.PayloadPair{OID: oid, Size: sz})
	}
	dedup, vErr := lfs.ValidateBatchPairs("serve-batch", rawPairs)
	if vErr != nil {
		return s.writeStatus(ctx, 422, nil, []string{"Invalid or conflicting batch payload pairs"})
	}

	now := s.now()
	var rows []string
	for _, pair := range dedup {
		// Per-payload authorization BEFORE existence-dependent lookup.
		pAuthErr := runServerAuth(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
			Repo:      s.opts.Repo,
			Principal: s.opts.Principal,
			Operation: s.opts.Operation,
			Pair:      pair,
			RefName:   refName,
		})
		if pAuthErr != nil {
			if lfs.IsRequestDenied(pAuthErr) {
				if s.opts.Operation == lfs.TransferDownload {
					rows = append(rows, fmt.Sprintf("%s %d error code=404 message=Object%%20does%%20not%%20exist", pair.OID.Hex(), pair.Size))
				} else {
					rows = append(rows, fmt.Sprintf("%s %d error code=403 message=Access%%20denied", pair.OID.Hex(), pair.Size))
				}
				continue
			}
			if errors.Is(pAuthErr, context.Canceled) || errors.Is(pAuthErr, context.DeadlineExceeded) {
				return pAuthErr
			}
			_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
			return pAuthErr
		}

		avail, avErr := s.opts.Payloads.HasAvailability(ctx, s.opts.Repo, pair)
		if avErr != nil {
			_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
			return avErr
		}
		held := false
		if avail {
			var hErr error
			held, hErr = s.opts.Payloads.HasPayload(ctx, pair)
			if hErr != nil {
				_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
				return hErr
			}
		}

		if s.opts.Operation == lfs.TransferDownload {
			if !avail || !held {
				rows = append(rows, fmt.Sprintf("%s %d error code=404 message=Object%%20does%%20not%%20exist", pair.OID.Hex(), pair.Size))
				continue
			}
			minted, mErr := s.mintActions(ctx, pair, refName, now)
			if mErr != nil {
				if lfs.IsRequestDenied(mErr) {
					rows = append(rows, fmt.Sprintf("%s %d error code=404 message=Object%%20does%%20not%%20exist", pair.OID.Hex(), pair.Size))
					continue
				}
				_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
				return mErr
			}
			rows = append(rows, formatSSHActionRow(pair, "download", minted.Download))
		} else {
			if avail && held {
				rows = append(rows, fmt.Sprintf("%s %d noop", pair.OID.Hex(), pair.Size))
				continue
			}
			if pair.Size > s.opts.Bounds.PayloadBounds.MaxPayloadBytes {
				rows = append(rows, fmt.Sprintf("%s %d error code=413 message=Object%%20exceeds%%20payload%%20size%%20limit", pair.OID.Hex(), pair.Size))
				continue
			}
			minted, mErr := s.mintActions(ctx, pair, refName, now)
			if mErr != nil {
				if lfs.IsRequestDenied(mErr) {
					rows = append(rows, fmt.Sprintf("%s %d error code=403 message=Access%%20denied", pair.OID.Hex(), pair.Size))
					continue
				}
				_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
				return mErr
			}
			rows = append(rows, formatSSHActionRow(pair, "upload", minted.Upload))
			if !minted.Verify.IsZero() {
				rows = append(rows, formatSSHActionRow(pair, "verify", minted.Verify))
			}
		}
	}

	return s.writeStatus(ctx, 200, nil, rows)
}

func (s *transferServer) mintActions(ctx context.Context, pair lfs.PayloadPair, refName string, now time.Time) (TransferMintResult, error) {
	if s.opts.ActionMinter == nil {
		return TransferMintResult{}, nil
	}
	if fn, ok := s.opts.ActionMinter.(TransferActionMinterFunc); ok && fn == nil {
		return TransferMintResult{}, wrapSSHServerError(&lfs.RequestDeniedError{Reason: "nil TransferActionMinterFunc"}, "mint-ssh-action", "TransferActionMinter", "")
	}
	res, err := s.opts.ActionMinter.MintTransferActions(ctx, TransferMintRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: s.opts.Operation,
		Pair:      pair,
		RefName:   refName,
		MaxTTL:    s.opts.MaxTTL,
		Now:       now,
	})
	if err != nil {
		return TransferMintResult{}, wrapSSHServerError(err, "mint-ssh-action", "TransferActionMinter", "")
	}
	return res, nil
}

func formatSSHActionRow(pair lfs.PayloadPair, actionName string, act Action) string {
	var parts []string
	parts = append(parts, pair.OID.Hex(), strconv.FormatInt(pair.Size, 10), actionName)
	if act.ID != "" {
		parts = append(parts, "id="+act.ID)
	}
	if act.token != "" {
		parts = append(parts, "token="+act.token)
	}
	if expIn, ok := act.ExpiresIn.Get(); ok {
		parts = append(parts, "expires-in="+strconv.FormatInt(expIn, 10))
	} else if act.hasExpiry && !act.ExpiresAt.IsZero() {
		parts = append(parts, "expires-at="+act.ExpiresAt.UTC().Format(time.RFC3339Nano))
	}
	return strings.Join(parts, " ")
}

func (s *transferServer) validateActionIfConfigured(ctx context.Context, op lfs.TransferOperation, pair lfs.PayloadPair, args map[string]string) error {
	if s.opts.ActionValidator == nil {
		return nil
	}
	if fn, ok := s.opts.ActionValidator.(TransferActionValidatorFunc); ok && fn == nil {
		return wrapSSHServerError(&lfs.RequestDeniedError{Reason: "nil TransferActionValidatorFunc"}, "validate-ssh-action", "TransferActionValidator", "")
	}
	err := s.opts.ActionValidator.ValidateTransferAction(ctx, TransferValidateRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: op,
		Pair:      pair,
		ID:        args["id"],
		Token:     args["token"],
		Now:       s.now(),
	})
	if err != nil {
		return wrapSSHServerError(err, "validate-ssh-action", "TransferActionValidator", "")
	}
	return nil
}

func (s *transferServer) handleGetObject(ctx context.Context, oidStr string, args map[string]string) error {
	oid, err := lfs.ParseOID(oidStr)
	if err != nil {
		return s.writeStatus(ctx, 422, nil, []string{"Invalid OID"})
	}
	var explicitSize int64
	hasExplicitSize := false
	if szStr, ok := args["size"]; ok {
		sz, sErr := strconv.ParseInt(szStr, 10, 64)
		if sErr != nil || sz < 0 {
			return s.writeStatus(ctx, 422, nil, []string{"Invalid size"})
		}
		explicitSize = sz
		hasExplicitSize = true
	}

	// 1. Repository-level download authorization BEFORE any storage read.
	if repoAuthErr := runServerAuth(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: lfs.TransferDownload,
	}); repoAuthErr != nil {
		if lfs.IsRequestDenied(repoAuthErr) {
			return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
		}
		if errors.Is(repoAuthErr, context.Canceled) || errors.Is(repoAuthErr, context.DeadlineExceeded) {
			return repoAuthErr
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return repoAuthErr
	}

	var pair lfs.PayloadPair
	var avail bool
	if hasExplicitSize {
		pair = lfs.PayloadPair{OID: oid, Size: explicitSize}
		if err := pair.ValidateForStorage("serve-get"); err != nil {
			return s.writeStatus(ctx, 422, nil, []string{"Size outside SHA-256 domain"})
		}
		if aErr := runServerAuth(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
			Repo:      s.opts.Repo,
			Principal: s.opts.Principal,
			Operation: lfs.TransferDownload,
			Pair:      pair,
		}); aErr != nil {
			if lfs.IsRequestDenied(aErr) {
				return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
			}
			if errors.Is(aErr, context.Canceled) || errors.Is(aErr, context.DeadlineExceeded) {
				return aErr
			}
			_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
			return aErr
		}
		if vErr := s.validateActionIfConfigured(ctx, lfs.TransferDownload, pair, args); vErr != nil {
			if lfs.IsRequestDenied(vErr) {
				return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
			}
			if errors.Is(vErr, context.Canceled) || errors.Is(vErr, context.DeadlineExceeded) {
				return vErr
			}
			_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
			return vErr
		}
		var avErr error
		avail, avErr = s.opts.Payloads.HasAvailability(ctx, s.opts.Repo, pair)
		if avErr != nil {
			_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
			return avErr
		}
	} else {
		var avErr error
		pair, avail, avErr = s.opts.Payloads.LookupAvailableByOID(ctx, s.opts.Repo, oid)
		if avErr != nil {
			_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
			return avErr
		}
		authPair := pair
		if !avail {
			authPair = lfs.PayloadPair{OID: oid}
		}
		if aErr := runServerAuth(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
			Repo:      s.opts.Repo,
			Principal: s.opts.Principal,
			Operation: lfs.TransferDownload,
			Pair:      authPair,
		}); aErr != nil {
			if lfs.IsRequestDenied(aErr) {
				return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
			}
			if errors.Is(aErr, context.Canceled) || errors.Is(aErr, context.DeadlineExceeded) {
				return aErr
			}
			_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
			return aErr
		}
		if vErr := s.validateActionIfConfigured(ctx, lfs.TransferDownload, authPair, args); vErr != nil {
			if lfs.IsRequestDenied(vErr) {
				return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
			}
			if errors.Is(vErr, context.Canceled) || errors.Is(vErr, context.DeadlineExceeded) {
				return vErr
			}
			_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
			return vErr
		}
	}
	if !avail {
		return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
	}

	rc, oErr := s.opts.Payloads.OpenPayload(ctx, pair, s.opts.Bounds.PayloadBounds)
	if oErr != nil {
		if errors.Is(oErr, lfs.ErrPayloadMissing) || errors.Is(oErr, lfs.ErrPayloadUnavailable) {
			return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return oErr
	}
	defer func() { _ = rc.Close() }()

	// Stream verified payload chunks; if verification fails mid-stream on
	// OpenPayload, abort without writing the terminating flush packet (`0000`)
	// so the client never observes a completed response.
	if _, err := s.wr.WriteText(ctx, "status 200"); err != nil {
		return err
	}
	if _, err := s.wr.WriteText(ctx, fmt.Sprintf("size=%d", pair.Size)); err != nil {
		return err
	}
	if err := s.wr.WriteDelim(ctx); err != nil {
		return err
	}
	buf := make([]byte, MaxTransferDataBytes)
	for {
		n, rErr := rc.Read(buf)
		if n > 0 {
			if _, wErr := s.wr.WriteData(ctx, buf[:n]); wErr != nil {
				return wErr
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			// Stored payload corrupt or aborted: return error immediately WITHOUT sending Flush `0000`!
			return rErr
		}
	}
	return s.wr.WriteFlush(ctx)
}

func (s *transferServer) handlePutObject(ctx context.Context, oidStr string, args map[string]string, hasBody bool) error {
	if s.opts.Operation != lfs.TransferUpload {
		var dErr error
		if hasBody {
			dErr = s.drainBodyToFlush(ctx)
		}
		wErr := s.writeStatus(ctx, 403, nil, []string{"put-object requires an upload session"})
		if dErr != nil {
			return dErr
		}
		return wErr
	}
	oid, oErr := lfs.ParseOID(oidStr)
	szStr, hasSz := args["size"]
	sz, szErr := strconv.ParseInt(szStr, 10, 64)
	if oErr != nil || !hasSz || szErr != nil || sz < 0 {
		var dErr error
		if hasBody {
			dErr = s.drainBodyToFlush(ctx)
		}
		wErr := s.writeStatus(ctx, 422, nil, []string{"Invalid oid or size"})
		if dErr != nil {
			return dErr
		}
		return wErr
	}
	pair := lfs.PayloadPair{OID: oid, Size: sz}
	if err := pair.ValidateForStorage("serve-put"); err != nil {
		var dErr error
		if hasBody {
			dErr = s.drainBodyToFlush(ctx)
		}
		wErr := s.writeStatus(ctx, 422, nil, []string{"Size outside SHA-256 domain"})
		if dErr != nil {
			return dErr
		}
		return wErr
	}
	// Refuse over-limit uploads BEFORE reading any payload bytes!
	if err := lfs.CheckKnownSizeAdmission("serve-put", pair.Size, s.opts.Bounds.PayloadBounds); err != nil {
		_ = s.writeStatus(ctx, 413, nil, []string{"Payload exceeds size limit"})
		if hasBody {
			return err
		}
		return nil
	}

	if aErr := runServerAuth(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: lfs.TransferUpload,
		Pair:      pair,
	}); aErr != nil {
		var dErr error
		if hasBody {
			dErr = s.drainBodyToFlush(ctx)
		}
		if lfs.IsRequestDenied(aErr) {
			wErr := s.writeStatus(ctx, 403, nil, []string{"Access denied"})
			if dErr != nil {
				return dErr
			}
			return wErr
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return aErr
	}
	if vErr := s.validateActionIfConfigured(ctx, lfs.TransferUpload, pair, args); vErr != nil {
		var dErr error
		if hasBody {
			dErr = s.drainBodyToFlush(ctx)
		}
		if lfs.IsRequestDenied(vErr) {
			wErr := s.writeStatus(ctx, 403, nil, []string{"Invalid or expired upload action"})
			if dErr != nil {
				return dErr
			}
			return wErr
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return vErr
	}

	bodyR := &serverPktBodyReader{ctx: ctx, s: s, done: !hasBody}
	putRes, upErr := s.opts.Payloads.UploadAvailablePayload(
		ctx,
		s.opts.Repo,
		s.opts.Principal,
		bodyR,
		pair,
		s.opts.Bounds.PayloadBounds,
		s.now(),
	)
	if upErr != nil && errors.Is(upErr, lfs.ErrLimitExceeded) {
		_ = s.writeStatus(ctx, 413, nil, []string{"Payload exceeds size limit"})
		if !bodyR.done {
			return upErr
		}
		return nil
	}
	var drainErr error
	if !bodyR.done && bodyR.readErr == nil {
		drainErr = s.drainBodyToFlush(ctx)
	}
	if upErr != nil {
		if bodyR.readErr != nil {
			return bodyR.readErr
		}
		if errors.Is(upErr, lfs.ErrPayloadCorrupt) {
			wErr := s.writeStatus(ctx, 422, nil, []string{"Uploaded payload size or digest mismatch"})
			if drainErr != nil {
				return drainErr
			}
			return wErr
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return upErr
	}
	if drainErr != nil {
		return drainErr
	}

	// Preserve committed upload in s.result BEFORE writing the response!
	s.result.Uploads = append(s.result.Uploads, putRes)
	return s.writeStatus(ctx, 200, nil, nil)
}

type serverPktBodyReader struct {
	ctx     context.Context
	s       *transferServer
	rem     []byte
	done    bool
	readErr error
}

func (r *serverPktBodyReader) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	if len(r.rem) > 0 {
		n := copy(p, r.rem)
		r.rem = r.rem[n:]
		return n, nil
	}
	if r.done {
		return 0, io.EOF
	}
	for {
		pkt, err := r.s.rd.ReadPacket(r.ctx)
		if err != nil {
			r.readErr = err
			return 0, err
		}
		switch pkt.Kind {
		case pktline.KindFlush:
			r.done = true
			return 0, io.EOF
		case pktline.KindData:
			if len(pkt.Payload) == 0 {
				continue
			}
			n := copy(p, pkt.Payload)
			if n < len(pkt.Payload) {
				r.rem = slices.Clone(pkt.Payload[n:])
			}
			return n, nil
		default:
			r.readErr = &lfs.EndpointUnavailableError{Op: "serve-put", Scheme: "ssh", Reason: "unexpected control packet in put-object body"}
			return 0, r.readErr
		}
	}
}

func (s *transferServer) handleVerifyObject(ctx context.Context, oidStr string, args map[string]string) error {
	oid, oErr := lfs.ParseOID(oidStr)
	szStr, hasSz := args["size"]
	sz, szErr := strconv.ParseInt(szStr, 10, 64)
	if oErr != nil || !hasSz || szErr != nil || sz < 0 {
		return s.writeStatus(ctx, 422, nil, []string{"Invalid oid or size"})
	}
	pair := lfs.PayloadPair{OID: oid, Size: sz}
	if err := pair.ValidateForStorage("serve-verify"); err != nil {
		return s.writeStatus(ctx, 422, nil, []string{"Size outside SHA-256 domain"})
	}

	if aErr := runServerAuth(ctx, s.opts.Authorizer, lfs.ServerAuthRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: lfs.TransferVerify,
		Pair:      pair,
	}); aErr != nil {
		if lfs.IsRequestDenied(aErr) {
			return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return aErr
	}
	if vErr := s.validateActionIfConfigured(ctx, lfs.TransferVerify, pair, args); vErr != nil {
		if lfs.IsRequestDenied(vErr) {
			return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return vErr
	}

	avail, avErr := s.opts.Payloads.HasAvailability(ctx, s.opts.Repo, pair)
	if avErr != nil {
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return avErr
	}
	if !avail {
		return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
	}
	held, hErr := s.opts.Payloads.HasPayload(ctx, pair)
	if hErr != nil {
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return hErr
	}
	if !held {
		return s.writeStatus(ctx, 404, nil, []string{"Object does not exist"})
	}
	return s.writeStatus(ctx, 200, nil, nil)
}

func (s *transferServer) handleCreateLock(ctx context.Context, args map[string]string) error {
	if s.opts.Locks == nil {
		return s.writeStatus(ctx, 501, nil, []string{"Locking is not enabled"})
	}
	if s.opts.Operation != lfs.TransferUpload {
		return s.writeStatus(ctx, 403, nil, []string{"Lock creation requires an upload exchange"})
	}
	path := args["path"]
	if err := lfs.ValidateLockPath(path); err != nil {
		return s.writeStatus(ctx, 422, nil, []string{"Invalid lock path"})
	}
	if err := lfs.AuthorizeLockCall(ctx, s.opts.LockAuthorizer, lfs.LockAuthRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: lfs.LockOpCreate,
		Path:      path,
		RefName:   args["refname"],
	}); err != nil {
		if lfs.IsRequestDenied(err) {
			return s.writeStatus(ctx, 403, nil, []string{"Lock creation denied"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return wrapSSHServerError(err, "lock-auth", "LockAuthorizer", path)
	}

	lk, cErr := s.opts.Locks.CreateLock(ctx, lfs.LockCreateRequest{
		Repo:      s.opts.Repo,
		Path:      path,
		RefName:   args["refname"],
		OwnerID:   s.opts.Principal,
		OwnerName: s.opts.PrincipalName,
		LockedAt:  s.now(),
	})
	if cErr != nil {
		var heldErr *lfs.LockHeldError
		if errors.As(cErr, &heldErr) && heldErr.HasExisting {
			ex := heldErr.Existing
			return s.writeStatus(ctx, 409, nil, formatSingleSSHLockLines(ex))
		}
		if errors.Is(cErr, lfs.ErrLockHeld) {
			return s.writeStatus(ctx, 409, nil, []string{"Lock already exists"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return cErr
	}

	s.result.CreatedLocks = append(s.result.CreatedLocks, lk)
	return s.writeStatus(ctx, 201, nil, formatSingleSSHLockLines(lk))
}

func (s *transferServer) handleUnlock(ctx context.Context, lockIDStr string, args map[string]string) error {
	if s.opts.Locks == nil {
		return s.writeStatus(ctx, 501, nil, []string{"Locking is not enabled"})
	}
	if s.opts.Operation != lfs.TransferUpload {
		return s.writeStatus(ctx, 403, nil, []string{"Unlock requires an upload exchange"})
	}
	if lockIDStr == "" {
		return s.writeStatus(ctx, 422, nil, []string{"Missing lock ID"})
	}
	force := args["force"] == "true"
	lockOp := lfs.LockOpUnlock
	if force {
		lockOp = lfs.LockOpForceUnlock
	}
	lockID := lfs.NewLockID(lockIDStr)
	if err := lfs.AuthorizeLockCall(ctx, s.opts.LockAuthorizer, lfs.LockAuthRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: lockOp,
		LockID:    lockID,
		RefName:   args["refname"],
	}); err != nil {
		if lfs.IsRequestDenied(err) {
			return s.writeStatus(ctx, 403, nil, []string{"Unlock denied"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return wrapSSHServerError(err, "lock-auth", "LockAuthorizer", "")
	}

	removed, uErr := s.opts.Locks.Unlock(ctx, lfs.LockUnlockRequest{
		Repo:        s.opts.Repo,
		LockID:      lockID,
		RefName:     args["refname"],
		PrincipalID: s.opts.Principal,
		Force:       force,
	})
	if uErr != nil {
		if errors.Is(uErr, lfs.ErrLockNotFound) {
			return s.writeStatus(ctx, 404, nil, []string{"Lock not found"})
		}
		if errors.Is(uErr, lfs.ErrLockHeld) {
			return s.writeStatus(ctx, 403, nil, []string{"Lock held by another principal"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return uErr
	}

	s.result.UnlockedLocks = append(s.result.UnlockedLocks, removed)
	return s.writeStatus(ctx, 200, nil, formatSingleSSHLockLines(removed))
}

func (s *transferServer) handleListLock(ctx context.Context, args map[string]string) error {
	if s.opts.Locks == nil {
		return s.writeStatus(ctx, 501, nil, []string{"Locking is not enabled"})
	}
	pathFilter := args["path"]
	if pathFilter != "" {
		if err := lfs.ValidateLockPath(pathFilter); err != nil {
			return s.writeStatus(ctx, 422, nil, []string{"Invalid lock path filter"})
		}
	}
	limit := 0
	if rawLim, ok := args["limit"]; ok && rawLim != "" {
		v, lErr := strconv.Atoi(rawLim)
		if lErr != nil || v < 0 {
			return s.writeStatus(ctx, 422, nil, []string{"Invalid limit"})
		}
		limit = v
	}

	lockOp := lfs.LockOpList
	if s.opts.Operation == lfs.TransferUpload {
		lockOp = lfs.LockOpVerify
	}
	if err := lfs.AuthorizeLockCall(ctx, s.opts.LockAuthorizer, lfs.LockAuthRequest{
		Repo:      s.opts.Repo,
		Principal: s.opts.Principal,
		Operation: lockOp,
		Path:      pathFilter,
		LockID:    lfs.NewLockID(args["id"]),
		RefName:   args["refname"],
	}); err != nil {
		if lfs.IsRequestDenied(err) {
			return s.writeStatus(ctx, 403, nil, []string{"Lock listing denied"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return wrapSSHServerError(err, "lock-auth", "LockAuthorizer", pathFilter)
	}

	page, lErr := s.opts.Locks.ListLocks(ctx, lfs.LockListRequest{
		Repo:   s.opts.Repo,
		Path:   pathFilter,
		LockID: lfs.NewLockID(args["id"]),
		Cursor: args["cursor"],
		Limit:  limit,
	})
	if lErr != nil {
		if errors.Is(lErr, lfs.ErrInvalidOptions) {
			return s.writeStatus(ctx, 422, nil, []string{"Invalid pagination cursor"})
		}
		_ = s.writeStatus(ctx, 500, nil, []string{"Internal server error"})
		return lErr
	}

	var statusArgs []string
	if page.NextCursor != "" {
		statusArgs = append(statusArgs, "next-cursor="+page.NextCursor)
	}
	var lines []string
	for _, lk := range page.Locks {
		id := string(lk.ID)
		lines = append(lines,
			"lock "+id,
			"path "+id+" "+lk.Path,
			"locked-at "+id+" "+lk.LockedAt.UTC().Format(time.RFC3339Nano),
			"ownername "+id+" "+lk.OwnerName,
		)
		if s.opts.Operation == lfs.TransferUpload {
			side := "theirs"
			if !s.opts.Principal.IsZero() && lk.OwnerID == s.opts.Principal {
				side = "ours"
			}
			lines = append(lines, "owner "+id+" "+side)
		}
	}
	// Always emit a delimiter + flush body on list-lock!
	if _, err := s.wr.WriteText(ctx, "status 200"); err != nil {
		return err
	}
	for _, sa := range statusArgs {
		if _, err := s.wr.WriteText(ctx, sa); err != nil {
			return err
		}
	}
	if err := s.wr.WriteDelim(ctx); err != nil {
		return err
	}
	for _, ln := range lines {
		if _, err := s.wr.WriteText(ctx, ln); err != nil {
			return err
		}
	}
	return s.wr.WriteFlush(ctx)
}

func formatSingleSSHLockLines(lk lfs.Lock) []string {
	return []string{
		"id " + string(lk.ID),
		"path " + lk.Path,
		"locked-at " + lk.LockedAt.UTC().Format(time.RFC3339Nano),
		"ownername " + lk.OwnerName,
	}
}
