package archive

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// Protocol framing constants for `git-upload-archive`.
const (
	DefaultMaxArchiveArguments = 64
	MaxArchiveArgumentBytes    = pktline.MaxPayloadLength - len("argument ") - 1 // 65506 bytes
	maxSidebandChunkBytes      = pktline.Sideband64kMaxDataLength                // 65515 bytes
	unavailableArchiveMessage  = "archive object or reference is unavailable"
	internalArchiveMessage     = "internal archive service error"
)

// SyntaxPolicy selects which tree-ish spellings [ServeUploadArchive]
// admits before consulting served-view object authority.
type SyntaxPolicy uint8

const (
	// SyntaxRefOrRefPath admits only `<ref>` or `<ref>:<subpath>` names
	// resolved within the supplied [*transport.ServedView], refusing raw hex
	// object IDs and revision operators (`^`, `~`, `@{`, `..`) as
	// [*InvalidRemoteArchiveRequestError] (`uploadarchive.allowUnreachable=false`).
	SyntaxRefOrRefPath SyntaxPolicy = 0
	// SyntaxRevisionExpression admits `<ref>`, `<ref>:<subpath>`, full
	// object IDs, and expressions resolved via [ExpressionResolver]
	// confined to [*transport.ServedView] (`uploadarchive.allowUnreachable=true`).
	SyntaxRevisionExpression SyntaxPolicy = 1
)

// Valid reports whether p is a defined [SyntaxPolicy].
func (p SyntaxPolicy) Valid() bool {
	return p <= SyntaxRevisionExpression
}

// String returns the canonical name of p.
func (p SyntaxPolicy) String() string {
	switch p {
	case SyntaxRefOrRefPath:
		return "ref-or-ref-path"
	case SyntaxRevisionExpression:
		return "revision-expression"
	default:
		return fmt.Sprintf("SyntaxPolicy(%d)", p)
	}
}

// WireBounds holds explicit finite packet, argument, request-byte, and
// output-byte limits for `git-upload-archive` client and server exchanges.
//
// Zero count or byte bounds admit none; use [DefaultWireBounds] for
// standard finite bounds.
type WireBounds struct {
	Wire             transport.WireLimits
	MaxArguments     int
	MaxArgumentBytes int
	MaxRequestBytes  int64
	MaxOutputBytes   int64
}

// DefaultWireBounds returns standard finite [WireBounds] capped
// at Git's 64 wire arguments and 65,506 bytes per argument.
func DefaultWireBounds() WireBounds {
	return WireBounds{
		Wire:             transport.DefaultWireLimits(),
		MaxArguments:     DefaultMaxArchiveArguments,
		MaxArgumentBytes: MaxArchiveArgumentBytes,
		MaxRequestBytes:  1 << 20,
		MaxOutputBytes:   2 << 30,
	}
}

// ValidateWireBounds checks `b` for negative or oversized wire limits
// before contact or stream consumption.
func ValidateWireBounds(b WireBounds, dir pktline.Direction) error {
	if err := transport.ValidateWireLimits(b.Wire, dir, transport.ServiceUploadArchive, opt.Of(transport.ProtocolV0), "preflight"); err != nil {
		return err
	}
	if b.MaxArguments < 0 {
		return &InvalidRemoteArchiveRequestError{
			Phase:  "preflight",
			Option: "MaxArguments",
			Reason: "negative MaxArguments",
		}
	}
	if b.MaxArgumentBytes < 0 || b.MaxArgumentBytes > MaxArchiveArgumentBytes {
		return &InvalidRemoteArchiveRequestError{
			Phase:  "preflight",
			Option: "MaxArgumentBytes",
			Reason: fmt.Sprintf("MaxArgumentBytes (%d) must be in 0..%d", b.MaxArgumentBytes, MaxArchiveArgumentBytes),
		}
	}
	if b.MaxRequestBytes < 0 {
		return &InvalidRemoteArchiveRequestError{
			Phase:  "preflight",
			Option: "MaxRequestBytes",
			Reason: "negative MaxRequestBytes",
		}
	}
	if b.MaxOutputBytes < 0 {
		return &InvalidRemoteArchiveRequestError{
			Phase:  "preflight",
			Option: "MaxOutputBytes",
			Reason: "negative MaxOutputBytes",
		}
	}
	return nil
}

// RemoteArchiveRequest specifies the typed archive or format-listing options
// encoded by a remote archive client.
type RemoteArchiveRequest struct {
	ListFormats        bool
	Treeish            string
	Paths              []string
	Format             string
	OutputHint         string
	HintFormats        []string
	Prefix             opt.Val[string]
	MTime              string
	CompressionLevel   opt.Val[int]
	Verbose            bool
	WorktreeAttributes bool
}

// DecodedArchiveArguments holds the server-decoded typed values produced by
// [DecodeArchiveArguments] from wire `argument <token>` packets.
type DecodedArchiveArguments struct {
	ListFormats         bool
	Treeish             string
	Paths               []string
	Format              string
	HasFormat           bool
	Prefix              string
	HasPrefix           bool
	MTime               string
	HasMTime            bool
	CompressionLevel    int
	HasCompressionLevel bool
	Verbose             bool
	WorktreeAttributes  bool
}

// ApprovalRequest carries the grammar-validated archive request submitted
// once to [RequestApprover] before revision resolution, object reads, or
// archive generation.
type ApprovalRequest struct {
	Kind              transport.ConversationKind
	RawArguments      []string
	Decoded           DecodedArchiveArguments
	AuthenticatedUser string
	PeerAddress       string
	RepositoryPath    string
}

// RequestApprover approves or denies a parsed [ApprovalRequest]
// before server revision/object work begins.
type RequestApprover interface {
	ApproveArchive(ctx context.Context, req ApprovalRequest) (transport.UploadApprovalDecision, error)
}

// RequestApproverFunc adapts a plain function to [RequestApprover].
type RequestApproverFunc func(ctx context.Context, req ApprovalRequest) (transport.UploadApprovalDecision, error)

// ApproveArchive invokes f(ctx, req), approving when f is nil.
func (f RequestApproverFunc) ApproveArchive(ctx context.Context, req ApprovalRequest) (transport.UploadApprovalDecision, error) {
	if ctx == nil {
		panic("archive: nil context.Context in RequestApproverFunc.ApproveArchive is misuse")
	}
	if f == nil {
		return transport.UploadApprovalDecision{Approved: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return transport.UploadApprovalDecision{}, err
	}
	return f(ctx, req)
}

// ExpressionResult holds the resolved target object (and optional
// matched served reference name) returned by an [ExpressionResolver].
type ExpressionResult struct {
	Object  object.Object
	RefName string
}

// ExpressionResolver resolves full revision expressions (when
// [SyntaxRevisionExpression] is enabled) strictly over the supplied
// served view and authorized object reader.
type ExpressionResolver interface {
	ResolveArchiveExpression(ctx context.Context, expr string, view *transport.ServedView, objs object.Reader) (ExpressionResult, error)
}

// ExpressionResolverFunc adapts a plain function to [ExpressionResolver].
type ExpressionResolverFunc func(ctx context.Context, expr string, view *transport.ServedView, objs object.Reader) (ExpressionResult, error)

// ResolveArchiveExpression invokes f(ctx, expr, view, objs).
func (f ExpressionResolverFunc) ResolveArchiveExpression(ctx context.Context, expr string, view *transport.ServedView, objs object.Reader) (ExpressionResult, error) {
	if ctx == nil {
		panic("archive: nil context.Context in ExpressionResolverFunc.ResolveArchiveExpression is misuse")
	}
	if f == nil {
		return ExpressionResult{}, &object.CapabilityUnavailableError{
			Capability: "archive.ExpressionResolver",
			Subject:    expr,
		}
	}
	if err := ctx.Err(); err != nil {
		return ExpressionResult{}, err
	}
	return f(ctx, expr, view, objs)
}

// MTimeParser parses a wire `--mtime=<value>` string into a Unix timestamp in
// seconds (defaulting to decimal integer seconds when nil).
type MTimeParser interface {
	ParseMTime(raw string) (int64, error)
}

// MTimeParserFunc adapts a plain function to [MTimeParser].
type MTimeParserFunc func(raw string) (int64, error)

// ParseMTime invokes f(raw), falling back to base-10 Unix seconds when f is nil.
func (f MTimeParserFunc) ParseMTime(raw string) (int64, error) {
	if f == nil {
		return strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	}
	return f(raw)
}

// ServiceRecord summarizes one server [ServeUploadArchive] call.
type ServiceRecord struct {
	Arguments        []string
	Decoded          DecodedArchiveArguments
	Approved         bool
	ApprovalReason   string
	SelectedFormat   string
	ListFormats      bool
	ResolvedTreeID   object.ID
	ResolvedCommitID object.ID
	ArchiveBytes     int64
	ProgressLines    int
	VisitedObjects   int64
	Membership       []transport.ObjectMembershipRecord
	WireErrorSent    bool
}

// ServeArchiveOptions configures [ServeUploadArchive] with narrow repository,
// served-view, authority, approval, bound, and generator capabilities and zero
// ambient config, host-path, or worktree access.
type ServeArchiveOptions struct {
	Format                   object.Format
	Objects                  object.Reader
	References               transport.ReferenceSource
	IsHidden                 transport.RefPredicate
	SyntaxPolicy             SyntaxPolicy
	IDPolicy                 transport.IDPolicy
	ProofPolicy              transport.ProofPolicy
	MembershipBounds         transport.MembershipBounds
	MembershipProvider       transport.MembershipProvider
	GraphAccelerator         revision.GraphAccelerator
	ReachabilityAccelerator  revision.ObjectReachabilityAccelerator
	ExpressionResolver       ExpressionResolver
	Approver                 RequestApprover
	Bounds                   WireBounds
	OfferedFormats           []string
	CustomFilters            []CustomTarFilter
	Profile                  Profile
	TarUmask                 int
	ZipTimezoneOffsetMinutes int16
	BigFileThreshold         uint64
	Clock                    object.Clock
	MTimeParser              MTimeParser
	PathValidator            index.EntryValidator
	Attributes               EntryAttributeResolver
	WorktreeAttributes       EntryAttributeResolver
	Converter                ContentConverter
	Expander                 FormatExpander
	MaxPlaceholderBytes      int
	MaxExpandedBytes         int64
	StartRefusalReason       string
	Events                   transport.EventSink
}

// DefaultServeArchiveOptions returns [ServeArchiveOptions] initialized with
// [SyntaxRefOrRefPath], [transport.IDPolicyWithinView],
// [transport.DefaultMembershipBounds], [DefaultWireBounds], standard
// remote formats (`tar`, `tgz`, `tar.gz`, `zip`), [ProfileConfinedExport], and
// `TarUmask: 0002`.
func DefaultServeArchiveOptions() ServeArchiveOptions {
	return ServeArchiveOptions{
		SyntaxPolicy:        SyntaxRefOrRefPath,
		IDPolicy:            transport.IDPolicyWithinView,
		ProofPolicy:         transport.ProofPolicyExact,
		MembershipBounds:    transport.DefaultMembershipBounds(),
		Bounds:              DefaultWireBounds(),
		OfferedFormats:      []string{FormatTar, FormatTGZ, FormatTarGZ, FormatZip},
		Profile:             ProfileConfinedExport,
		TarUmask:            DefaultTarUmask,
		MaxPlaceholderBytes: 4096,
		MaxExpandedBytes:    64 << 20,
	}
}

// EncodeArchiveArguments encodes `req` into ordered `git-upload-archive` wire
// tokens (without the `"argument "` prefix or trailing framing LF), prepending
// any inferred `OutputHint` format before an explicit `Format` and keeping
// destination, output path, and remote service program out of the wire list.
func EncodeArchiveArguments(req RemoteArchiveRequest) ([]string, error) {
	checkNoNUL := func(opt, val string) error {
		if strings.IndexByte(val, 0) >= 0 {
			return &InvalidRemoteArchiveRequestError{
				Phase:    "encode",
				Option:   opt,
				Argument: val,
				Reason:   "archive wire argument must not contain NUL",
			}
		}
		return nil
	}

	if err := checkNoNUL("Format", req.Format); err != nil {
		return nil, err
	}
	if err := checkNoNUL("OutputHint", req.OutputHint); err != nil {
		return nil, err
	}
	if pfx, ok := req.Prefix.Get(); ok {
		if err := checkNoNUL("Prefix", pfx); err != nil {
			return nil, err
		}
	}
	if err := checkNoNUL("MTime", req.MTime); err != nil {
		return nil, err
	}
	if err := checkNoNUL("Treeish", req.Treeish); err != nil {
		return nil, err
	}
	for _, p := range req.Paths {
		if err := checkNoNUL("Paths", p); err != nil {
			return nil, err
		}
	}

	if lvl, hasLvl := req.CompressionLevel.Get(); hasLvl && lvl < 0 {
		return nil, &InvalidRemoteArchiveRequestError{
			Phase:  "encode",
			Option: "CompressionLevel",
			Reason: fmt.Sprintf("compression level (%d) must be non-negative on the wire", lvl),
		}
	}

	var args []string
	if req.OutputHint != "" && !req.ListFormats {
		if hinted, ok := InferFormatFromFilename(req.OutputHint, req.HintFormats...); ok {
			args = append(args, "--format="+hinted)
		}
	}
	if req.Format != "" {
		args = append(args, "--format="+req.Format)
	}
	if pfx, hasPfx := req.Prefix.Get(); hasPfx {
		args = append(args, "--prefix="+pfx)
	}
	if req.MTime != "" {
		args = append(args, "--mtime="+req.MTime)
	}
	if lvl, hasLvl := req.CompressionLevel.Get(); hasLvl {
		args = append(args, fmt.Sprintf("-%d", lvl))
	}
	if req.Verbose {
		args = append(args, "-v")
	}
	if req.WorktreeAttributes {
		args = append(args, "--worktree-attributes")
	}

	if req.ListFormats {
		if req.Treeish != "" || len(req.Paths) > 0 {
			return nil, &InvalidRemoteArchiveRequestError{
				Phase:  "encode",
				Option: "--list",
				Reason: "--list does not accept a tree-ish or path operands",
			}
		}
		args = append(args, "--list")
		return args, nil
	}

	if req.Treeish == "" {
		return nil, &InvalidRemoteArchiveRequestError{
			Phase:  "encode",
			Option: "Treeish",
			Reason: "missing tree-ish for remote archive request",
		}
	}
	if strings.HasPrefix(req.Treeish, "-") {
		return nil, &InvalidRemoteArchiveRequestError{
			Phase:    "encode",
			Option:   "Treeish",
			Argument: req.Treeish,
			Reason:   "tree-ish must not begin with '-'",
		}
	}
	args = append(args, req.Treeish)
	if len(req.Paths) > 0 {
		args = append(args, "--")
		args = append(args, req.Paths...)
	}
	return args, nil
}

// WriteArchiveRequest writes `argument <token>\n` pkt-lines followed by `0000`
// flush to w while enforcing `bounds` before emitting bytes.
func WriteArchiveRequest(ctx context.Context, w io.Writer, args []string, bounds WireBounds) error {
	if ctx == nil {
		panic("archive: nil context.Context in WriteArchiveRequest is misuse")
	}
	if w == nil {
		return &InvalidRemoteArchiveRequestError{Phase: "write", Option: "Writer", Reason: "nil io.Writer"}
	}
	if err := ValidateWireBounds(bounds, pktline.DirectionWrite); err != nil {
		return err
	}
	if len(args) > bounds.MaxArguments {
		return &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      "arguments",
			Direction:  pktline.DirectionWrite,
			Field:      "arguments",
			Bound:      int64(bounds.MaxArguments),
			Observed:   int64(len(args)),
			Reason:     fmt.Sprintf("archive argument count (%d) exceeds MaxArguments (%d)", len(args), bounds.MaxArguments),
		}
	}

	var buf bytes.Buffer
	for i, arg := range args {
		if strings.IndexByte(arg, 0) >= 0 {
			return &InvalidRemoteArchiveRequestError{
				Phase:    "write",
				Position: i,
				Argument: arg,
				Option:   "argument",
				Reason:   "archive wire argument contains NUL byte",
			}
		}
		if len(arg) > bounds.MaxArgumentBytes {
			return &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "arguments",
				Direction:  pktline.DirectionWrite,
				Field:      "argument",
				Bound:      int64(bounds.MaxArgumentBytes),
				Observed:   int64(len(arg)),
				Reason:     fmt.Sprintf("archive argument %d length (%d) exceeds MaxArgumentBytes (%d)", i, len(arg), bounds.MaxArgumentBytes),
			}
		}
		payload := "argument " + arg + "\n"
		pkt, pErr := pktline.AppendDataPacket(nil, []byte(payload))
		if pErr != nil {
			return &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "arguments",
				Direction:  pktline.DirectionWrite,
				Field:      "argument",
				Reason:     pErr.Error(),
				Cause:      pErr,
			}
		}
		if int64(buf.Len()+len(pkt)+pktline.HeaderLength) > bounds.MaxRequestBytes {
			return &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "arguments",
				Direction:  pktline.DirectionWrite,
				Field:      "request",
				Bound:      bounds.MaxRequestBytes,
				Observed:   int64(buf.Len() + len(pkt) + pktline.HeaderLength),
				Reason:     "archive request exceeds MaxRequestBytes",
			}
		}
		buf.Write(pkt)
	}
	flush, _ := pktline.AppendControlPacket(nil, pktline.KindFlush)
	if int64(buf.Len()+len(flush)) > bounds.MaxRequestBytes {
		return &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      "arguments",
			Direction:  pktline.DirectionWrite,
			Field:      "request",
			Bound:      bounds.MaxRequestBytes,
			Observed:   int64(buf.Len() + len(flush)),
			Reason:     "archive request exceeds MaxRequestBytes",
		}
	}
	buf.Write(flush)

	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := w.Write(buf.Bytes())
	if err != nil {
		return err
	}
	if n != buf.Len() {
		return io.ErrShortWrite
	}
	return nil
}

// unbufferedExactReader wraps r in a 1-byte/exact-slice pass-through so
// pktline.NewReader never reads ahead past the terminal flush packet of an
// upload-archive argument block.
type exactStreamReader struct {
	r io.Reader
}

func (e exactStreamReader) Read(p []byte) (int, error) {
	return e.r.Read(p)
}

// ReadArchiveArguments reads `argument <token>` pkt-lines from r strictly
// through the first `0000` flush without consuming any bytes beyond that flush,
// stripping one optional final LF per packet and rejecting `0004`, `0001`,
// `0002`, NUL bytes, non-`argument ` records, or bound overflows as
// [*transport.ProtocolError].
func ReadArchiveArguments(ctx context.Context, r io.Reader, bounds WireBounds) ([]string, int64, error) {
	if ctx == nil {
		panic("archive: nil context.Context in ReadArchiveArguments is misuse")
	}
	if r == nil {
		return nil, 0, &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      "arguments",
			Direction:  pktline.DirectionRead,
			Field:      "Reader",
			Reason:     "nil io.Reader",
		}
	}
	if err := ValidateWireBounds(bounds, pktline.DirectionRead); err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	// Read exact 4-byte pkt-line headers and exact payload lengths directly from
	// r so zero bytes beyond the first `0000` flush are ever buffered or consumed!
	var args []string
	var totalBytes int64
	var hdr [pktline.HeaderLength]byte

	mkProtoErr := func(field, reason string, bound, observed int64, cause error) error {
		return &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      "arguments",
			Direction:  pktline.DirectionRead,
			Offset:     totalBytes,
			Field:      field,
			Bound:      bound,
			Observed:   observed,
			Reason:     reason,
			Cause:      cause,
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return args, totalBytes, err
		}
		nHdr, hErr := io.ReadFull(exactStreamReader{r: r}, hdr[:])
		totalBytes += int64(nHdr)
		if hErr != nil {
			if errors.Is(hErr, io.EOF) || errors.Is(hErr, io.ErrUnexpectedEOF) {
				return args, totalBytes, mkProtoErr("packet", "unexpected EOF before upload-archive flush", 0, 0, io.ErrUnexpectedEOF)
			}
			return args, totalBytes, hErr
		}
		if totalBytes > bounds.MaxRequestBytes {
			return args, totalBytes, mkProtoErr("request", "upload-archive request exceeds MaxRequestBytes", bounds.MaxRequestBytes, totalBytes, nil)
		}

		pktLen, okHex := parseFourHex(hdr)
		if !okHex {
			return args, totalBytes, mkProtoErr("header", fmt.Sprintf("invalid pkt-line hex header %q", hdr[:]), 0, 0, nil)
		}
		switch pktLen {
		case 0:
			// `0000` flush ends the argument block cleanly.
			return args, totalBytes, nil
		case 1:
			return args, totalBytes, mkProtoErr("delim", "unexpected delim packet (0001) in upload-archive exchange", 0, 0, nil)
		case 2:
			return args, totalBytes, mkProtoErr("response-end", "unexpected response-end packet (0002) in upload-archive exchange", 0, 0, nil)
		case 3:
			return args, totalBytes, mkProtoErr("header", "invalid pkt-line length 0003", 0, 0, nil)
		case 4:
			// empty data `0004` is rejected as protocol error!
			return args, totalBytes, mkProtoErr("empty-packet", "empty data packet (0004) is forbidden in upload-archive", 0, 0, nil)
		}
		if pktLen > pktline.MaxPacketLength {
			return args, totalBytes, mkProtoErr("length", fmt.Sprintf("pkt-line length %d exceeds maximum %d", pktLen, pktline.MaxPacketLength), int64(pktline.MaxPacketLength), int64(pktLen), nil)
		}

		payloadLen := pktLen - pktline.HeaderLength
		if totalBytes+int64(payloadLen) > bounds.MaxRequestBytes {
			return args, totalBytes, mkProtoErr("request", "upload-archive request exceeds MaxRequestBytes", bounds.MaxRequestBytes, totalBytes+int64(payloadLen), nil)
		}
		if len(args)+1 > bounds.MaxArguments {
			return args, totalBytes, mkProtoErr("arguments", fmt.Sprintf("too many upload-archive arguments (>%d)", bounds.MaxArguments), int64(bounds.MaxArguments), int64(len(args)+1), nil)
		}
		// Bound argument length BEFORE allocating payload buffer! Minimum prefix is 9
		// bytes ("argument "), optional 1 trailing LF.
		minArgLen := payloadLen - len("argument ") - 1
		if minArgLen > bounds.MaxArgumentBytes {
			return args, totalBytes, mkProtoErr("argument", fmt.Sprintf("upload-archive argument exceeds MaxArgumentBytes (%d)", bounds.MaxArgumentBytes), int64(bounds.MaxArgumentBytes), int64(minArgLen), nil)
		}

		payload := make([]byte, payloadLen)
		nPay, pErr := io.ReadFull(exactStreamReader{r: r}, payload)
		totalBytes += int64(nPay)
		if pErr != nil {
			return args, totalBytes, mkProtoErr("payload", "truncated upload-archive packet payload", 0, 0, io.ErrUnexpectedEOF)
		}
		if bytes.IndexByte(payload, 0) >= 0 {
			return args, totalBytes, mkProtoErr("argument", "upload-archive packet contains NUL byte", 0, 0, nil)
		}
		if !bytes.HasPrefix(payload, []byte("argument ")) {
			return args, totalBytes, mkProtoErr("argument", "'argument ' token or flush expected", 0, 0, nil)
		}
		valBytes := payload[len("argument "):]
		if len(valBytes) > 0 && valBytes[len(valBytes)-1] == '\n' {
			valBytes = valBytes[:len(valBytes)-1]
		}
		if len(valBytes) > bounds.MaxArgumentBytes {
			return args, totalBytes, mkProtoErr("argument", fmt.Sprintf("upload-archive argument length (%d) exceeds MaxArgumentBytes (%d)", len(valBytes), bounds.MaxArgumentBytes), int64(bounds.MaxArgumentBytes), int64(len(valBytes)), nil)
		}
		args = append(args, string(valBytes))
	}
}

func parseFourHex(hdr [4]byte) (int, bool) {
	val := 0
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
		val = (val << 4) | nib
	}
	return val, true
}

// DecodeArchiveArguments decodes ordered wire `argument` values into
// [DecodedArchiveArguments], rejecting forbidden remote/host-path/command flags
// (`--remote`, `--exec`, `-o`/`--output`, `--add-file`, `--add-virtual-file`)
// and unknown options as [*InvalidRemoteArchiveRequestError].
func DecodeArchiveArguments(args []string) (DecodedArchiveArguments, error) {
	var out DecodedArchiveArguments
	var positional []string
	afterDashDash := false

	fail := func(pos int, arg, opt, reason string) (DecodedArchiveArguments, error) {
		return DecodedArchiveArguments{}, &InvalidRemoteArchiveRequestError{
			Phase:    "decode",
			Position: pos,
			Argument: arg,
			Option:   opt,
			Reason:   reason,
		}
	}

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if strings.IndexByte(tok, 0) >= 0 {
			return fail(i, tok, "argument", "wire argument contains NUL byte")
		}
		if afterDashDash {
			positional = append(positional, tok)
			continue
		}
		if tok == "--" {
			afterDashDash = true
			continue
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			positional = append(positional, tok)
			continue
		}

		// Explicitly refuse forbidden host-file/remote/exec options.
		switch {
		case tok == "--remote" || strings.HasPrefix(tok, "--remote=") || tok == "--no-remote":
			return fail(i, tok, "--remote", "unexpected option --remote in upload-archive")
		case tok == "--exec" || strings.HasPrefix(tok, "--exec=") || tok == "--no-exec":
			return fail(i, tok, "--exec", "unexpected option --exec in upload-archive")
		case tok == "-o" || (strings.HasPrefix(tok, "-o") && !strings.HasPrefix(tok, "--")) || tok == "--output" || strings.HasPrefix(tok, "--output=") || tok == "--no-output":
			return fail(i, tok, "--output", "unexpected option --output in upload-archive")
		case tok == "--add-file" || strings.HasPrefix(tok, "--add-file=") || tok == "--no-add-file":
			return fail(i, tok, "--add-file", "--add-file is forbidden in remote upload-archive")
		case tok == "--add-virtual-file" || strings.HasPrefix(tok, "--add-virtual-file=") || tok == "--no-add-virtual-file":
			return fail(i, tok, "--add-virtual-file", "--add-virtual-file is forbidden in remote upload-archive")
		case tok == "--no-mtime":
			return fail(i, tok, "--no-mtime", "unknown option --no-mtime")
		}

		// Supported options.
		switch {
		case tok == "--format":
			if i+1 >= len(args) {
				return fail(i, tok, "--format", "option --format requires a value")
			}
			i++
			out.Format = args[i]
			out.HasFormat = true
		case strings.HasPrefix(tok, "--format="):
			out.Format = strings.TrimPrefix(tok, "--format=")
			out.HasFormat = true
		case tok == "--no-format":
			out.Format = ""
			out.HasFormat = false

		case tok == "--prefix":
			if i+1 >= len(args) {
				return fail(i, tok, "--prefix", "option --prefix requires a value")
			}
			i++
			out.Prefix = args[i]
			out.HasPrefix = true
		case strings.HasPrefix(tok, "--prefix="):
			out.Prefix = strings.TrimPrefix(tok, "--prefix=")
			out.HasPrefix = true
		case tok == "--no-prefix":
			out.Prefix = ""
			out.HasPrefix = false

		case tok == "--mtime":
			if i+1 >= len(args) {
				return fail(i, tok, "--mtime", "option --mtime requires a value")
			}
			i++
			out.MTime = args[i]
			out.HasMTime = true
		case strings.HasPrefix(tok, "--mtime="):
			out.MTime = strings.TrimPrefix(tok, "--mtime=")
			out.HasMTime = true

		case tok == "-v" || tok == "--verbose":
			out.Verbose = true
		case tok == "--no-verbose":
			out.Verbose = false

		case tok == "--worktree-attributes":
			out.WorktreeAttributes = true
		case tok == "--no-worktree-attributes":
			out.WorktreeAttributes = false

		case tok == "-l" || tok == "--list":
			out.ListFormats = true
		case tok == "--no-list":
			out.ListFormats = false

		default:
			if lvl, ok := parseDecimalLevelFlag(tok); ok {
				out.CompressionLevel = lvl
				out.HasCompressionLevel = true
				continue
			}
			// Check clustered short flags `-vv`, `-lv`, `-vl` if composed only of `v` and `l`.
			if len(tok) > 2 && tok[0] == '-' && tok[1] != '-' && isAllShortArchiveFlags(tok[1:]) {
				for j := 1; j < len(tok); j++ {
					switch tok[j] {
					case 'v':
						out.Verbose = true
					case 'l':
						out.ListFormats = true
					}
				}
				continue
			}
			return fail(i, tok, tok, fmt.Sprintf("unknown upload-archive option %q", tok))
		}
	}

	if out.ListFormats {
		if len(positional) > 0 || afterDashDash {
			extra := "--"
			if len(positional) > 0 {
				extra = positional[0]
			}
			return fail(len(args)-1, extra, "--list", fmt.Sprintf("extra parameter %q with --list", extra))
		}
		return out, nil
	}

	if len(positional) == 0 {
		return fail(len(args), "", "tree-ish", "missing tree-ish argument")
	}
	out.Treeish = positional[0]
	if len(positional) > 1 {
		out.Paths = slices.Clone(positional[1:])
	}
	return out, nil
}

func parseDecimalLevelFlag(tok string) (int, bool) {
	if len(tok) < 2 || tok[0] != '-' {
		return 0, false
	}
	digits := tok[1:]
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(digits)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func isAllShortArchiveFlags(s string) bool {
	for i := range len(s) {
		if s[i] != 'v' && s[i] != 'l' {
			return false
		}
	}
	return true
}

// authorizedArchiveObjectReader enforces ServedViewEvaluator object authority
// and `promisor.WithoutFetch` across every object read performed during
// ServeUploadArchive.
type authorizedArchiveObjectReader struct {
	format      object.Format
	base        object.Reader
	eval        *transport.ServedViewEvaluator
	idPolicy    transport.IDPolicy
	proofPolicy transport.ProofPolicy
	maxVisits   int64
}

func (r *authorizedArchiveObjectReader) Format() object.Format {
	return r.format
}

func (r *authorizedArchiveObjectReader) checkAdmitted(ctx context.Context, id object.ID) (object.Object, error) {
	noFetchCtx := promisor.WithoutFetch(ctx)
	obj, disp, err := r.eval.EvaluateNonWantRoute(noFetchCtx, "archive", id, r.idPolicy)
	if err != nil {
		return nil, err
	}
	switch disp {
	case transport.ProofAbsent:
		return nil, &object.MissingObjectError{ID: id}
	case transport.ProofOutsidePolicy:
		return nil, &transport.OutsideViewError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      "authority",
			ID:         id,
			Policy:     r.idPolicy.String(),
			Reason:     "object is outside served view authority",
		}
	case transport.ProofInconclusive:
		return nil, &transport.MembershipUnavailableError{
			Service:     transport.ServiceUploadArchive,
			Version:     transport.ProtocolV0,
			HasVersion:  true,
			Phase:       "authority",
			ID:          id,
			ProofPolicy: r.proofPolicy.String(),
			Bound:       r.maxVisits,
			Observed:    r.eval.VisitedObjects(),
			Reason:      "required membership proof inconclusive",
		}
	default:
		if !disp.Admitted() || obj == nil {
			return nil, &transport.OutsideViewError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "authority",
				ID:         id,
				Policy:     r.idPolicy.String(),
				Reason:     "object denied by served view authority",
			}
		}
		return obj, nil
	}
}

func (r *authorizedArchiveObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if ctx == nil {
		panic("archive: nil context.Context in authorizedArchiveObjectReader.Object is misuse")
	}
	obj, err := r.checkAdmitted(ctx, id)
	if err != nil {
		return nil, err
	}
	// Re-bind lazy object views to `r` so nested Tree.Entries / Commit.Parents /
	// Tag.Target also flow through `r`!
	return object.BindReader(obj, r), nil
}

func (r *authorizedArchiveObjectReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if ctx == nil {
		panic("archive: nil context.Context in authorizedArchiveObjectReader.Has is misuse")
	}
	_, err := r.checkAdmitted(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, transport.ErrOutsideView) || errors.Is(err, transport.ErrMembershipUnavailable) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func appendSidebandFrame(band byte, data []byte) ([]byte, error) {
	buf := make([]byte, 1+len(data))
	buf[0] = band
	copy(buf[1:], data)
	return pktline.AppendDataPacket(nil, buf)
}

type sidebandBandWriter struct {
	dst   io.Writer
	band  byte
	wrote int64
}

func (w *sidebandBandWriter) Write(p []byte) (int, error) {
	totalIn := len(p)
	for len(p) > 0 {
		chunk := p
		if len(chunk) > maxSidebandChunkBytes {
			chunk = chunk[:maxSidebandChunkBytes]
		}
		p = p[len(chunk):]
		pkt, err := appendSidebandFrame(w.band, chunk)
		if err != nil {
			return 0, err
		}
		n, wErr := w.dst.Write(pkt)
		if wErr != nil {
			return 0, &StorageFailureError{Op: "upload-archive.Write", Cause: wErr}
		}
		if n != len(pkt) {
			return 0, &StorageFailureError{Op: "upload-archive.Write", Cause: io.ErrShortWrite}
		}
		if w.band == 1 {
			w.wrote += int64(len(chunk))
		}
	}
	return totalIn, nil
}

func writeBand3Message(dst io.Writer, msg string) bool {
	clean := credential.RedactText(urlpolicy.RedactInlineURLs(strings.TrimSpace(msg)))
	if clean == "" {
		clean = internalArchiveMessage
	}
	if len(clean) > maxSidebandChunkBytes-1 {
		clean = clean[:maxSidebandChunkBytes-1]
	}
	pkt, err := appendSidebandFrame(3, []byte(clean+"\n"))
	if err != nil {
		return false
	}
	n, wErr := dst.Write(pkt)
	return wErr == nil && n == len(pkt)
}

func hasArchiveEventSink(ev transport.EventSink) bool {
	if ev == nil {
		return false
	}
	if fn, ok := ev.(transport.EventSinkFunc); ok && fn == nil {
		return false
	}
	return true
}

// NewServiceHandler adapts opts into a [transport.ServiceHandler] serving
// `git-upload-archive` (and delegating `git-upload-pack` / `git-receive-pack`
// to `next` when non-nil) across SSH, Git TCP, HTTP, and local in-process
// carriers.
func NewServiceHandler(opts ServeArchiveOptions, next transport.ServiceHandler) transport.ServiceHandler {
	return transport.ServiceHandlerFunc(func(ctx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		if req.Service != transport.ServiceUploadArchive {
			if next != nil {
				if fn, ok := next.(transport.ServiceHandlerFunc); !ok || fn != nil {
					return next.ServeGitService(ctx, req, streams)
				}
			}
			return transport.NewCarrierFailureError("server", req.Kind, "service", req.RepositoryPath, fmt.Sprintf("service %s is not handled", req.Service), nil)
		}
		if streams == nil {
			return transport.NewCarrierFailureError("server", req.Kind, "streams", req.RepositoryPath, "nil ServiceStreams", nil)
		}
		callOpts := opts
		if !hasArchiveEventSink(callOpts.Events) && hasArchiveEventSink(streams.Events) {
			callOpts.Events = streams.Events
		}
		rec, err := ServeUploadArchive(ctx, transport.ServerExchange{
			Kind:              req.Kind,
			AdvertiseOnly:     req.AdvertiseOnly,
			Version:           opt.Of(req.Version),
			ExtraParameters:   slices.Clone(req.ExtraParameters),
			AuthenticatedUser: req.AuthenticatedUser,
			PeerAddress:       req.PeerAddress,
			RepositoryPath:    req.RepositoryPath,
			Reader:            streams.Reader,
			Writer:            streams.Writer,
		}, callOpts)
		if req.Kind == transport.ConversationStateless && rec.WireErrorSent && ctx.Err() == nil && !errors.Is(err, ErrStorageFailure) {
			return nil
		}
		return err
	})
}

// ServeUploadArchive serves one bounded `git-upload-archive` argument request
// and sideband-64k archive or format-list response over `ex` without modifying
// repository state or fetching promised objects.
func ServeUploadArchive(ctx context.Context, ex transport.ServerExchange, opts ServeArchiveOptions) (rec ServiceRecord, retErr error) {
	if ctx == nil {
		panic("archive: nil context.Context in ServeUploadArchive is misuse")
	}
	defer func() {
		if ex.Closer != nil {
			_ = ex.Closer.Close()
		}
	}()

	wrapServerErr := func(phase string, pos int, pkt, name string, id object.ID, approvalNote, bound string, cause error) (ServiceRecord, error) {
		recCopy := rec
		return rec, &RemoteArchiveError{
			Destination:  ex.RepositoryPath,
			Phase:        phase,
			Position:     pos,
			Packet:       pkt,
			AdmittedName: name,
			AdmittedID:   id,
			ApprovalNote: approvalNote,
			Bound:        bound,
			EmittedBytes: rec.ArchiveBytes,
			Record:       &recCopy,
			Cause:        cause,
		}
	}

	// 1. Preflight format mismatch first, then serving policy / bounds, then
	// already-raised cancellation.
	var resolvedFmt object.Format
	if opts.Objects != nil {
		if fmtHolder, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && fmtHolder.Format().Valid() {
			resolvedFmt = fmtHolder.Format()
		}
	}
	if opts.References != nil {
		if fmtHolder, ok := reference.UnwrapAs[object.Formatter](opts.References); ok && fmtHolder.Format().Valid() {
			if resolvedFmt.Valid() && fmtHolder.Format() != resolvedFmt {
				return rec, &object.FormatMismatchError{Expected: resolvedFmt, Actual: fmtHolder.Format()}
			}
			resolvedFmt = fmtHolder.Format()
		}
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return rec, &transport.InvalidServingPolicyError{
				Service: transport.ServiceUploadArchive,
				Field:   "Format",
				Reason:  "invalid object.Format",
			}
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			return rec, &object.FormatMismatchError{Expected: opts.Format, Actual: resolvedFmt}
		}
		resolvedFmt = opts.Format
	}
	if !resolvedFmt.Valid() {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "Format",
			Reason:  "invalid or unset object.Format",
		}
	}
	opts.Format = resolvedFmt
	if !opts.SyntaxPolicy.Valid() {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "SyntaxPolicy",
			Reason:  "invalid ArchiveSyntaxPolicy",
		}
	}
	if !opts.IDPolicy.Valid() {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "IDPolicy",
			Reason:  "invalid IDPolicy",
		}
	}
	if !opts.ProofPolicy.Valid() {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "ProofPolicy",
			Reason:  "invalid ProofPolicy",
		}
	}
	if opts.MembershipBounds.MaxVisitedObjects < 0 {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "MembershipBounds",
			Reason:  "negative MaxVisitedObjects",
		}
	}
	if !opts.Profile.Valid() {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "Profile",
			Reason:  "invalid ArchiveProfile",
		}
	}
	if opts.TarUmask < 0 || opts.TarUmask > 0o777 {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "TarUmask",
			Reason:  "TarUmask must be in 0..0777",
		}
	}
	if opts.ZipTimezoneOffsetMinutes < -object.MaxOffsetMinutes || opts.ZipTimezoneOffsetMinutes > object.MaxOffsetMinutes {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "ZipTimezoneOffsetMinutes",
			Reason:  "ZipTimezoneOffsetMinutes exceeds [-MaxOffsetMinutes, MaxOffsetMinutes]",
		}
	}
	if opts.MaxPlaceholderBytes < 0 {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "MaxPlaceholderBytes",
			Reason:  "negative MaxPlaceholderBytes",
		}
	}
	if opts.MaxExpandedBytes < 0 {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "MaxExpandedBytes",
			Reason:  "negative MaxExpandedBytes",
		}
	}
	if err := ValidateWireBounds(opts.Bounds, pktline.DirectionRead); err != nil {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "Bounds",
			Reason:  err.Error(),
			Cause:   err,
		}
	}
	if ex.AdvertiseOnly {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "AdvertiseOnly",
			Reason:  "git-upload-archive has no advertisement-only mode",
		}
	}
	if ex.Reader == nil || ex.Writer == nil {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "ServerExchange",
			Reason:  "nil ServerExchange Reader or Writer",
		}
	}
	if opts.Objects == nil || opts.References == nil {
		return rec, &transport.InvalidServingPolicyError{
			Service: transport.ServiceUploadArchive,
			Field:   "Repository",
			Reason:  "ServeUploadArchive requires non-nil Objects and References",
		}
	}

	if err := ctx.Err(); err != nil {
		return rec, err
	}

	// 2. Service startup refusal sends `NACK <message>\n` without ACK.
	if opts.StartRefusalReason != "" {
		cleanReason := credential.RedactText(urlpolicy.RedactInlineURLs(strings.TrimSpace(opts.StartRefusalReason)))
		if cleanReason == "" {
			cleanReason = "unable to start upload-archive service"
		}
		nackPkt, pErr := pktline.AppendTextPacket(nil, "NACK "+cleanReason)
		if pErr == nil {
			if n, wErr := ex.Writer.Write(nackPkt); wErr == nil && n == len(nackPkt) {
				rec.WireErrorSent = true
			}
		}
		return wrapServerErr("start", 0, "", "", object.ID{}, "", "", &RemoteArchiveFailedError{
			Destination:  ex.RepositoryPath,
			Phase:        "start",
			ReplyKind:    "NACK",
			RemoteReason: cleanReason,
		})
	}

	// 3. Read bounded `argument <token>` packets through first `0000` flush.
	rawArgs, _, readErr := ReadArchiveArguments(ctx, ex.Reader, opts.Bounds)
	rec.Arguments = slices.Clone(rawArgs)
	if readErr != nil {
		if ctx.Err() != nil && (errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded)) {
			return rec, ctx.Err()
		}
		return wrapServerErr("read-arguments", len(rawArgs), "", "", object.ID{}, "", "", readErr)
	}

	// 4. Send `0008ACK\n0000` before processing arguments; subsequent request
	// failures use sideband band 3.
	ackBytes := []byte("0008ACK\n0000")
	if n, wErr := ex.Writer.Write(ackBytes); wErr != nil || n != len(ackBytes) {
		if wErr == nil {
			wErr = io.ErrShortWrite
		}
		return wrapServerErr("ack", 0, "", "", object.ID{}, "", "", &StorageFailureError{Op: "upload-archive.ACK", Cause: wErr})
	}

	// 5. Decode wire arguments.
	decoded, decErr := DecodeArchiveArguments(rawArgs)
	if decErr != nil {
		rec.WireErrorSent = writeBand3Message(ex.Writer, decErr.Error())
		var inv *InvalidRemoteArchiveRequestError
		pos := 0
		arg := ""
		if errors.As(decErr, &inv) {
			pos = inv.Position
			arg = inv.Argument
		}
		return wrapServerErr("decode-arguments", pos, arg, "", object.ID{}, "", "", decErr)
	}
	rec.Decoded = decoded
	rec.ListFormats = decoded.ListFormats

	// 6. Request approval once after grammar validation and before revision/object reads.
	if opts.Approver != nil {
		if fn, ok := opts.Approver.(RequestApproverFunc); !ok || fn != nil {
			dec, aErr := opts.Approver.ApproveArchive(ctx, ApprovalRequest{
				Kind:              ex.Kind,
				RawArguments:      slices.Clone(rawArgs),
				Decoded:           decoded,
				AuthenticatedUser: ex.AuthenticatedUser,
				PeerAddress:       ex.PeerAddress,
				RepositoryPath:    ex.RepositoryPath,
			})
			if aErr != nil {
				if ctx.Err() != nil {
					return rec, ctx.Err()
				}
				rec.WireErrorSent = writeBand3Message(ex.Writer, internalArchiveMessage)
				return wrapServerErr("approval", 0, "", "", object.ID{}, "", "", &transport.ServingFunctionFailedError{
					Service:    transport.ServiceUploadArchive,
					Version:    transport.ProtocolV0,
					HasVersion: true,
					Phase:      "approval",
					Role:       "RequestApprover",
					Reason:     aErr.Error(),
					Cause:      aErr,
				})
			}
			rec.ApprovalReason = dec.Reason
			if !dec.Approved {
				clientMsg := cmp.Or(strings.TrimSpace(dec.Reason), "archive request denied")
				rec.WireErrorSent = writeBand3Message(ex.Writer, clientMsg)
				return wrapServerErr("approval", 0, "", "", object.ID{}, dec.Reason, "", &transport.RequestDeniedError{
					Service:    transport.ServiceUploadArchive,
					Version:    transport.ProtocolV0,
					HasVersion: true,
					Phase:      "approval",
					Command:    "upload-archive",
					Path:       ex.RepositoryPath,
					Reason:     clientMsg,
				})
			}
		}
	}
	rec.Approved = true

	band1 := &sidebandBandWriter{dst: ex.Writer, band: 1}
	band2 := &sidebandBandWriter{dst: ex.Writer, band: 2}

	// 7. Handle `--list` without requiring a tree-ish.
	offered := resolveOfferedFormats(opts.OfferedFormats, opts.CustomFilters)
	if decoded.ListFormats {
		var listBuf bytes.Buffer
		for _, f := range offered {
			listBuf.WriteString(f)
			listBuf.WriteByte('\n')
		}
		if int64(listBuf.Len()) > opts.Bounds.MaxOutputBytes {
			rec.WireErrorSent = writeBand3Message(ex.Writer, internalArchiveMessage)
			return wrapServerErr("list-formats", 0, "", "", object.ID{}, "", "MaxOutputBytes", &InvalidRemoteArchiveRequestError{
				Phase:  "list-formats",
				Option: "MaxOutputBytes",
				Reason: "format list exceeds MaxOutputBytes",
			})
		}
		if _, err := band1.Write(listBuf.Bytes()); err != nil {
			rec.ArchiveBytes = band1.wrote
			return wrapServerErr("list-formats", 0, "", "", object.ID{}, "", "", err)
		}
		rec.ArchiveBytes = band1.wrote
		flush, _ := pktline.AppendControlPacket(nil, pktline.KindFlush)
		if n, wErr := ex.Writer.Write(flush); wErr != nil || n != len(flush) {
			if wErr == nil {
				wErr = io.ErrShortWrite
			}
			return wrapServerErr("terminal-flush", 0, "", "", object.ID{}, "", "", &StorageFailureError{Op: "upload-archive.Flush", Cause: wErr})
		}
		return rec, nil
	}

	// 8. Validate offered format BEFORE revision/object lookups.
	selectedFmt := FormatTar
	if decoded.HasFormat && decoded.Format != "" {
		selectedFmt = decoded.Format
	}
	rec.SelectedFormat = selectedFmt
	if !slices.Contains(offered, selectedFmt) {
		fmtErr := &InvalidOptionsError{
			Option: "Format",
			Value:  selectedFmt,
			Reason: fmt.Sprintf("unknown or unoffered remote archive format %q", selectedFmt),
		}
		rec.WireErrorSent = writeBand3Message(ex.Writer, fmt.Sprintf("Unknown archive format '%s'", selectedFmt))
		return wrapServerErr("format", 0, selectedFmt, "", object.ID{}, "", "", fmtErr)
	}

	// Parse `--mtime` if present.
	var explicitMTime int64
	hasMTime := false
	if decoded.HasMTime {
		parser := opts.MTimeParser
		if parser == nil {
			parser = MTimeParserFunc(nil)
		}
		parsedT, mErr := parser.ParseMTime(decoded.MTime)
		if mErr != nil {
			optErr := &InvalidOptionsError{
				Option: "MTime",
				Value:  decoded.MTime,
				Reason: "invalid --mtime value",
				Cause:  mErr,
			}
			rec.WireErrorSent = writeBand3Message(ex.Writer, "invalid --mtime value")
			return wrapServerErr("mtime", 0, decoded.MTime, "", object.ID{}, "", "", optErr)
		}
		explicitMTime = parsedT
		hasMTime = true
	}

	// 9. Snapshot ServedView with `WithoutFetch`.
	noFetchCtx := promisor.WithoutFetch(ctx)
	view, vErr := transport.SnapshotServedView(noFetchCtx, opts.Format, opts.References, opts.Objects, false, opts.IsHidden)
	if vErr != nil {
		if ctx.Err() != nil {
			return rec, ctx.Err()
		}
		rec.WireErrorSent = writeBand3Message(ex.Writer, internalArchiveMessage)
		return wrapServerErr("view", 0, "", "", object.ID{}, "", "", vErr)
	}

	baseObjs := opts.Objects
	if opts.GraphAccelerator != nil {
		baseObjs = attachGraphAccelReader{Reader: baseObjs, accel: opts.GraphAccelerator}
	}
	eval := transport.NewServedViewEvaluator(
		transport.ServiceUploadArchive,
		transport.ProtocolV0,
		true,
		baseObjs,
		view,
		opts.ProofPolicy,
		opts.MembershipBounds,
		opts.MembershipProvider,
		opts.ReachabilityAccelerator,
	)
	authObjs := &authorizedArchiveObjectReader{
		format:      opts.Format,
		base:        baseObjs,
		eval:        eval,
		idPolicy:    cmp.Or(opts.IDPolicy, transport.IDPolicyWithinView),
		proofPolicy: opts.ProofPolicy,
		maxVisits:   opts.MembershipBounds.MaxVisitedObjects,
	}
	syncMembership := func() {
		rec.VisitedObjects = eval.VisitedObjects()
		rec.Membership = eval.Records()
	}

	// 10. Resolve `<tree-ish>` strictly within `view` and `authObjs`.
	resolvedTree, resolvedCommit, matchedRefName, resErr := resolveArchiveTreeish(noFetchCtx, decoded.Treeish, opts.Format, opts.SyntaxPolicy, view, authObjs, opts.ExpressionResolver)
	syncMembership()
	if resErr != nil {
		if ctx.Err() != nil && (errors.Is(resErr, context.Canceled) || errors.Is(resErr, context.DeadlineExceeded)) {
			return rec, ctx.Err()
		}
		var synErr *InvalidRemoteArchiveRequestError
		if errors.As(resErr, &synErr) {
			rec.WireErrorSent = writeBand3Message(ex.Writer, synErr.Reason)
			return wrapServerErr("tree-ish", 0, decoded.Treeish, "", object.ID{}, "", "", synErr)
		}
		if isUnavailableResolutionError(resErr) {
			// Indistinguishable client-visible failure for absent, outside-view, or
			// inconclusive membership!
			rec.WireErrorSent = writeBand3Message(ex.Writer, unavailableArchiveMessage)
			return wrapServerErr("tree-ish", 0, decoded.Treeish, matchedRefName, object.ID{}, "", "", resErr)
		}
		rec.WireErrorSent = writeBand3Message(ex.Writer, internalArchiveMessage)
		return wrapServerErr("tree-ish", 0, decoded.Treeish, matchedRefName, object.ID{}, "", "", resErr)
	}

	rec.ResolvedTreeID = resolvedTree.ID()
	if resolvedCommit != nil {
		rec.ResolvedCommitID = resolvedCommit.ID()
	}

	// 11. Stream archive through bounded band-1 writer.
	boundedBand1 := &maxBytesBandWriter{
		inner: band1,
		limit: opts.Bounds.MaxOutputBytes,
	}
	progressForwarder := transport.EventSinkFunc(func(ev transport.Event) {
		if opts.Events != nil {
			if fn, ok := opts.Events.(transport.EventSinkFunc); !ok || fn != nil {
				opts.Events.OnEvent(ev)
			}
		}
		if decoded.Verbose && ev.Kind == transport.EventProgress && len(ev.Message) > 0 {
			rec.ProgressLines++
			_, _ = band2.Write(ev.Message)
		}
	})

	attrSource := opts.Attributes
	if decoded.WorktreeAttributes && opts.WorktreeAttributes != nil {
		attrSource = opts.WorktreeAttributes
	}

	var mtimeOpt opt.Val[int64]
	if hasMTime {
		mtimeOpt = opt.Of(explicitMTime)
	}
	var compOpt opt.Val[int]
	if decoded.HasCompressionLevel {
		compOpt = opt.Of(decoded.CompressionLevel)
	}

	genOpts := GenerateOptions{
		Profile:                  opts.Profile,
		Tree:                     resolvedTree,
		Commit:                   resolvedCommit,
		RefName:                  matchedRefName,
		Objects:                  authObjs,
		Output:                   boundedBand1,
		Format:                   selectedFmt,
		CustomFilters:            filterRemoteCustomFilters(opts.CustomFilters),
		Prefix:                   decoded.Prefix,
		Timestamp:                mtimeOpt,
		Clock:                    opts.Clock,
		TarUmask:                 opts.TarUmask,
		CompressionLevel:         compOpt,
		ZipTimezoneOffsetMinutes: opts.ZipTimezoneOffsetMinutes,
		Paths:                    decoded.Paths,
		PathValidator:            opts.PathValidator,
		Attributes:               attrSource,
		Converter:                opts.Converter,
		Expander:                 opts.Expander,
		MaxPlaceholderBytes:      opts.MaxPlaceholderBytes,
		MaxExpandedBytes:         opts.MaxExpandedBytes,
		References:               view,
		BigFileThreshold:         opts.BigFileThreshold,
		Verbose:                  decoded.Verbose,
		Events:                   progressForwarder,
	}

	_, genErr := Generate(noFetchCtx, genOpts)
	syncMembership()
	rec.ArchiveBytes = band1.wrote
	if genErr != nil {
		if ctx.Err() != nil && (errors.Is(genErr, context.Canceled) || errors.Is(genErr, context.DeadlineExceeded)) {
			return rec, ctx.Err()
		}
		if boundedBand1.exceeded {
			rec.WireErrorSent = writeBand3Message(ex.Writer, internalArchiveMessage)
			return wrapServerErr("generate", 0, "", matchedRefName, rec.ResolvedTreeID, "", "MaxOutputBytes", boundedBand1.limitErr)
		}
		if isUnavailableResolutionError(genErr) {
			rec.WireErrorSent = writeBand3Message(ex.Writer, unavailableArchiveMessage)
		} else if errors.Is(genErr, ErrInvalidOptions) || errors.Is(genErr, ErrNothingMatched) || errors.Is(genErr, ErrUnsafePath) || errors.Is(genErr, ErrPathConflict) || errors.Is(genErr, ErrNotRepresentable) {
			rec.WireErrorSent = writeBand3Message(ex.Writer, genErr.Error())
		} else {
			rec.WireErrorSent = writeBand3Message(ex.Writer, internalArchiveMessage)
		}
		return wrapServerErr("generate", 0, "", matchedRefName, rec.ResolvedTreeID, "", "", genErr)
	}

	// 12. Terminal `0000` flush.
	flush, _ := pktline.AppendControlPacket(nil, pktline.KindFlush)
	if n, wErr := ex.Writer.Write(flush); wErr != nil || n != len(flush) {
		if wErr == nil {
			wErr = io.ErrShortWrite
		}
		return wrapServerErr("terminal-flush", 0, "", matchedRefName, rec.ResolvedTreeID, "", "", &StorageFailureError{Op: "upload-archive.Flush", Cause: wErr})
	}
	return rec, nil
}

type attachGraphAccelReader struct {
	object.Reader
	accel revision.GraphAccelerator
}

func (a attachGraphAccelReader) UnwrapStore() object.Reader { return a.Reader }

func (a attachGraphAccelReader) CommitterTime(ctx context.Context, id object.ID) (int64, bool, error) {
	return a.accel.CommitterTime(ctx, id)
}

func (a attachGraphAccelReader) CommitGeneration(ctx context.Context, id object.ID) (uint32, uint64, bool, error) {
	return a.accel.CommitGeneration(ctx, id)
}

func (a attachGraphAccelReader) MayContainChangedPath(ctx context.Context, id object.ID, path string) (bool, error) {
	return a.accel.MayContainChangedPath(ctx, id, path)
}

type maxBytesBandWriter struct {
	inner    *sidebandBandWriter
	limit    int64
	total    int64
	exceeded bool
	limitErr error
}

func (w *maxBytesBandWriter) Write(p []byte) (int, error) {
	if w.total+int64(len(p)) > w.limit {
		w.exceeded = true
		w.limitErr = &InvalidRemoteArchiveRequestError{
			Phase:  "generate",
			Option: "MaxOutputBytes",
			Reason: fmt.Sprintf("archive output exceeds MaxOutputBytes (%d)", w.limit),
		}
		return 0, w.limitErr
	}
	n, err := w.inner.Write(p)
	w.total += int64(n)
	return n, err
}

func resolveOfferedFormats(base []string, custom []CustomTarFilter) []string {
	var out []string
	for _, f := range base {
		if f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	for _, cf := range custom {
		if cf.Name != "" && cf.RemoteEnabled && !slices.Contains(out, cf.Name) {
			out = append(out, cf.Name)
		}
	}
	return out
}

func filterRemoteCustomFilters(custom []CustomTarFilter) []CustomTarFilter {
	var out []CustomTarFilter
	for _, cf := range custom {
		if cf.RemoteEnabled {
			out = append(out, cf)
		}
	}
	return out
}

func isUnavailableResolutionError(err error) bool {
	return errors.Is(err, object.ErrNotFound) ||
		errors.Is(err, promisor.ErrPromised) ||
		errors.Is(err, reference.ErrNotExist) ||
		errors.Is(err, transport.ErrOutsideView) ||
		errors.Is(err, transport.ErrMembershipUnavailable)
}

func dwimResolveServedRef(view *transport.ServedView, shortOrFull string) (transport.ServedRef, bool) {
	if view == nil || shortOrFull == "" {
		return transport.ServedRef{}, false
	}
	candidates := []string{
		shortOrFull,
		"refs/" + shortOrFull,
		"refs/tags/" + shortOrFull,
		"refs/heads/" + shortOrFull,
		"refs/remotes/" + shortOrFull,
		"refs/remotes/" + shortOrFull + "/HEAD",
	}
	for _, cand := range candidates {
		n, err := reference.NewName(cand)
		if err != nil {
			continue
		}
		if ent, ok := view.Entry(n); ok && !ent.Unborn && ent.ID.IsSet() && !ent.ID.IsNull() {
			return ent, true
		}
	}
	return transport.ServedRef{}, false
}

func looksLikeDisallowedRefOnlySyntax(refPart string, format object.Format) bool {
	if refPart == "" || refPart == "@" {
		return true
	}
	if strings.ContainsAny(refPart, "^~*") || strings.Contains(refPart, "@{") || strings.Contains(refPart, "..") {
		return true
	}
	if len(refPart) == format.HexSize() && isHexToken(refPart) {
		return true
	}
	return false
}

func isHexToken(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func resolveArchiveTreeish(
	noFetchCtx context.Context,
	treeish string,
	format object.Format,
	syntaxPolicy SyntaxPolicy,
	view *transport.ServedView,
	authObjs *authorizedArchiveObjectReader,
	exprResolver ExpressionResolver,
) (object.Tree, object.Commit, string, error) {
	refPart, subPath, hasColon := strings.Cut(treeish, ":")

	if syntaxPolicy == SyntaxRefOrRefPath {
		ent, foundRef := dwimResolveServedRef(view, refPart)
		if !foundRef {
			if looksLikeDisallowedRefOnlySyntax(refPart, format) {
				return nil, nil, "", &InvalidRemoteArchiveRequestError{
					Phase:    "tree-ish",
					Argument: treeish,
					Option:   "tree-ish",
					Reason:   "tree-ish is outside admitted reference-only syntax",
				}
			}
			refName, _ := reference.NewName(refPart)
			return nil, nil, "", &transport.OutsideViewError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "tree-ish",
				Ref:        refName,
				Policy:     authObjs.idPolicy.String(),
				Reason:     fmt.Sprintf("reference %q is absent from served view", refPart),
			}
		}
		baseObj, err := authObjs.Object(noFetchCtx, ent.ID)
		if err != nil {
			return nil, nil, ent.Name.String(), err
		}
		tree, commit, err := peelObjectToTreeAndCommit(noFetchCtx, authObjs, baseObj, hasColon, subPath)
		return tree, commit, ent.Name.String(), err
	}

	// `SyntaxRevisionExpression` (`uploadarchive.allowUnreachable = true`).
	if exprResolver != nil {
		if fn, ok := exprResolver.(ExpressionResolverFunc); !ok || fn != nil {
			res, err := exprResolver.ResolveArchiveExpression(noFetchCtx, treeish, view, authObjs)
			if err != nil {
				return nil, nil, "", err
			}
			if res.Object == nil {
				return nil, nil, "", &object.MissingObjectError{}
			}
			// Ensure returned object is checked against authObjs.
			checkedObj, cErr := authObjs.Object(noFetchCtx, res.Object.ID())
			if cErr != nil {
				return nil, nil, res.RefName, cErr
			}
			// Notice: if `treeish` resolved to a Tree (e.g. via `:path` or `^{tree}`),
			// `peelObjectToTreeAndCommit` returns `commit == nil`; if `treeish` resolved to
			// a Commit or Tag-to-Commit (including `HEAD^{/fix: bug}`), `commit` is
			// retained.
			tree, commit, pErr := peelObjectToTreeAndCommit(noFetchCtx, authObjs, checkedObj, false, "")
			return tree, commit, res.RefName, pErr
		}
	}

	// Built-in expression resolution over `view` + `authObjs`: DWIM ref, full hex ID, `^`/`~` ancestry, and `:subpath`.
	baseObj, matchedRef, err := resolveBuiltInExpression(noFetchCtx, refPart, format, view, authObjs)
	if err != nil {
		return nil, nil, matchedRef, err
	}
	tree, commit, err := peelObjectToTreeAndCommit(noFetchCtx, authObjs, baseObj, hasColon, subPath)
	return tree, commit, matchedRef, err
}

func resolveBuiltInExpression(
	noFetchCtx context.Context,
	expr string,
	format object.Format,
	view *transport.ServedView,
	authObjs *authorizedArchiveObjectReader,
) (object.Object, string, error) {
	if expr == "" {
		return nil, "", &InvalidRemoteArchiveRequestError{
			Phase:  "tree-ish",
			Option: "tree-ish",
			Reason: "empty revision base in tree-ish",
		}
	}

	// Split base atom from `^` / `~` suffix chain.
	opIdx := strings.IndexAny(expr, "^~")
	atom := expr
	ops := ""
	if opIdx >= 0 {
		atom = expr[:opIdx]
		ops = expr[opIdx:]
	}

	var cur object.Object
	var matchedRef string
	if ent, ok := dwimResolveServedRef(view, atom); ok {
		obj, err := authObjs.Object(noFetchCtx, ent.ID)
		if err != nil {
			return nil, ent.Name.String(), err
		}
		cur = obj
		matchedRef = ent.Name.String()
	} else if len(atom) == format.HexSize() && isHexToken(atom) {
		id, err := object.ParseID(format, strings.ToLower(atom))
		if err != nil {
			return nil, "", &InvalidRemoteArchiveRequestError{
				Phase:    "tree-ish",
				Argument: expr,
				Option:   "tree-ish",
				Reason:   err.Error(),
				Cause:    err,
			}
		}
		obj, err := authObjs.Object(noFetchCtx, id)
		if err != nil {
			return nil, "", err
		}
		cur = obj
	} else {
		refName, _ := reference.NewName(atom)
		return nil, "", &transport.OutsideViewError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      "tree-ish",
			Ref:        refName,
			Policy:     authObjs.idPolicy.String(),
			Reason:     fmt.Sprintf("name %q not found in served view", atom),
		}
	}

	// Apply `^` / `~` operators if present.
	for len(ops) > 0 {
		op := ops[0]
		ops = ops[1:]

		if op == '^' && strings.HasPrefix(ops, "{tree}") {
			ops = strings.TrimPrefix(ops, "{tree}")
			tr, _, err := peelObjectToTreeAndCommit(noFetchCtx, authObjs, cur, false, "")
			if err != nil {
				return nil, matchedRef, err
			}
			cur = tr
			matchedRef = ""
			continue
		}
		if op == '^' && strings.HasPrefix(ops, "{commit}") {
			ops = strings.TrimPrefix(ops, "{commit}")
			cm, err := peelObjectToCommit(noFetchCtx, authObjs, cur)
			if err != nil {
				return nil, matchedRef, err
			}
			cur = cm
			continue
		}

		// Parse optional decimal count.
		digitsLen := 0
		for digitsLen < len(ops) && ops[digitsLen] >= '0' && ops[digitsLen] <= '9' {
			digitsLen++
		}
		num := 1
		hasNum := digitsLen > 0
		if hasNum {
			parsedN, err := strconv.Atoi(ops[:digitsLen])
			if err != nil {
				return nil, matchedRef, &InvalidRemoteArchiveRequestError{
					Phase:    "tree-ish",
					Argument: expr,
					Option:   "tree-ish",
					Reason:   "invalid revision ancestry count",
					Cause:    err,
				}
			}
			num = parsedN
			ops = ops[digitsLen:]
		}

		cm, err := peelObjectToCommit(noFetchCtx, authObjs, cur)
		if err != nil {
			return nil, matchedRef, err
		}
		matchedRef = ""

		if op == '^' {
			if num == 0 {
				cur = cm
				continue
			}
			parents, pErr := cm.Parents(noFetchCtx)
			if pErr != nil {
				return nil, "", pErr
			}
			if num < 1 || num > len(parents) {
				return nil, "", &object.MissingObjectError{}
			}
			pObj, oErr := authObjs.Object(noFetchCtx, parents[num-1].ID())
			if oErr != nil {
				return nil, "", oErr
			}
			cur = pObj
		} else {
			// `~N` walks first-parent N times.
			step := cm
			for range num {
				parents, pErr := step.Parents(noFetchCtx)
				if pErr != nil {
					return nil, "", pErr
				}
				if len(parents) == 0 {
					return nil, "", &object.MissingObjectError{}
				}
				pObj, oErr := authObjs.Object(noFetchCtx, parents[0].ID())
				if oErr != nil {
					return nil, "", oErr
				}
				nextCm, ok := pObj.(object.Commit)
				if !ok {
					return nil, "", &object.UnexpectedObjectTypeError{ID: pObj.ID(), Expected: object.KindCommit, Actual: pObj.Kind()}
				}
				step = nextCm
			}
			cur = step
		}
	}

	return cur, matchedRef, nil
}

func peelObjectToCommit(noFetchCtx context.Context, authObjs *authorizedArchiveObjectReader, obj object.Object) (object.Commit, error) {
	cur := obj
	visited := map[object.ID]bool{cur.ID(): true}
	for cur.Kind() == object.KindTag {
		tag, ok := cur.(object.Tag)
		if !ok {
			return nil, &object.UnexpectedObjectTypeError{ID: cur.ID(), Expected: object.KindTag, Actual: cur.Kind()}
		}
		tgt, err := tag.Target(noFetchCtx)
		if err != nil {
			return nil, err
		}
		if visited[tgt.ID()] {
			return nil, &object.CorruptError{ID: cur.ID(), Detail: "tag cycle"}
		}
		visited[tgt.ID()] = true
		nxt, err := authObjs.Object(noFetchCtx, tgt.ID())
		if err != nil {
			return nil, err
		}
		cur = nxt
	}
	cm, ok := cur.(object.Commit)
	if !ok {
		return nil, &object.UnexpectedObjectTypeError{ID: cur.ID(), Expected: object.KindCommit, Actual: cur.Kind()}
	}
	return cm, nil
}

func peelObjectToTreeAndCommit(
	noFetchCtx context.Context,
	authObjs *authorizedArchiveObjectReader,
	obj object.Object,
	hasSubpath bool,
	subPath string,
) (object.Tree, object.Commit, error) {
	cur := obj
	visited := map[object.ID]bool{cur.ID(): true}
	for cur.Kind() == object.KindTag {
		tag, ok := cur.(object.Tag)
		if !ok {
			return nil, nil, &object.UnexpectedObjectTypeError{ID: cur.ID(), Expected: object.KindTag, Actual: cur.Kind()}
		}
		tgt, err := tag.Target(noFetchCtx)
		if err != nil {
			return nil, nil, err
		}
		if visited[tgt.ID()] {
			return nil, nil, &object.CorruptError{ID: cur.ID(), Detail: "tag cycle"}
		}
		visited[tgt.ID()] = true
		nxt, err := authObjs.Object(noFetchCtx, tgt.ID())
		if err != nil {
			return nil, nil, err
		}
		cur = nxt
	}

	var origCommit object.Commit
	var rootTree object.Tree
	switch cur.Kind() {
	case object.KindCommit:
		cm, ok := cur.(object.Commit)
		if !ok {
			return nil, nil, &object.UnexpectedObjectTypeError{ID: cur.ID(), Expected: object.KindCommit, Actual: cur.Kind()}
		}
		tr, err := cm.Tree(noFetchCtx)
		if err != nil {
			return nil, nil, err
		}
		checkedTr, err := authObjs.Object(noFetchCtx, tr.ID())
		if err != nil {
			return nil, nil, err
		}
		rootTree = checkedTr.(object.Tree)
		if !hasSubpath {
			origCommit = cm
		}
	case object.KindTree:
		rootTree = cur.(object.Tree)
	default:
		return nil, nil, &InvalidRemoteArchiveRequestError{
			Phase:  "tree-ish",
			Option: "tree-ish",
			Reason: fmt.Sprintf("object %s (%s) is not a tree-ish", cur.ID(), cur.Kind()),
		}
	}

	if !hasSubpath || subPath == "" {
		return rootTree, origCommit, nil
	}

	cleanSub := strings.Trim(subPath, "/")
	if cleanSub == "" {
		return rootTree, nil, nil
	}
	curTree := rootTree
	for seg := range strings.SplitSeq(cleanSub, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return nil, nil, &InvalidRemoteArchiveRequestError{
				Phase:    "tree-ish",
				Argument: subPath,
				Option:   "tree-ish",
				Reason:   fmt.Sprintf("invalid tree subpath segment %q", seg),
			}
		}
		ent, ok, err := lookupDirectTreeEntry(noFetchCtx, curTree, seg)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, &object.MissingObjectError{}
		}
		if ent.Mode() != object.ModeDir {
			return nil, nil, &InvalidRemoteArchiveRequestError{
				Phase:    "tree-ish",
				Argument: subPath,
				Option:   "tree-ish",
				Reason:   fmt.Sprintf("path %q is not a tree object", subPath),
			}
		}
		subObj, err := authObjs.Object(noFetchCtx, ent.TargetID())
		if err != nil {
			return nil, nil, err
		}
		nextTree, ok := subObj.(object.Tree)
		if !ok {
			return nil, nil, &object.UnexpectedObjectTypeError{ID: ent.TargetID(), Expected: object.KindTree, Actual: subObj.Kind()}
		}
		curTree = nextTree
	}
	return curTree, nil, nil
}

func lookupDirectTreeEntry(ctx context.Context, t object.Tree, name string) (object.Entry, bool, error) {
	entries, err := t.Entries(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, e := range entries {
		if e.Name() == name {
			return e, true, nil
		}
	}
	return nil, false, nil
}

// ClientOptions configures client [Fetch] and [ListFormats] calls
// without requiring a local repository.
type ClientOptions struct {
	Carriers        transport.CarrierSet
	Origin          urlpolicy.Origin
	UserInitiated   bool
	OfferedVersion  transport.ProtocolVersion
	ExtraParameters []string
	RemoteProgram   string
	CarrierBounds   transport.CarrierBounds
	WireBounds      WireBounds
	AddressFamily   transport.AddressFamily
	URLPolicy       urlpolicy.Policy
	SchemePolicy    transport.SchemePolicy
	Credentials     []credential.Source
	Output          io.Writer
	CloseOutput     bool
	Events          transport.EventSink
}

// DefaultClientOptions returns [ClientOptions] with
// `RemoteProgram: "git-upload-archive"`, `OfferedVersion: ProtocolV2`,
// [transport.DefaultCarrierBounds], [DefaultWireBounds], and
// [transport.DefaultGitSchemePolicy].
func DefaultClientOptions() ClientOptions {
	return ClientOptions{
		OfferedVersion: transport.ProtocolV2,
		RemoteProgram:  string(transport.ServiceUploadArchive),
		CarrierBounds:  transport.DefaultCarrierBounds(),
		WireBounds:     DefaultWireBounds(),
		SchemePolicy:   transport.DefaultGitSchemePolicy(),
	}
}

// ClientResult reports the archive byte count, wire arguments sent, and
// any HTTP ignored custom service program notice produced by [Fetch] or
// [ListFormats].
type ClientResult struct {
	BytesWritten         int64
	SentArguments        []string
	Formats              []string
	IgnoredRemoteProgram string
}

// Fetch executes one remote `git-upload-archive` archive-generation request
// against `destination` and delivers band-1 archive bytes to `opts.Output`.
func Fetch(
	ctx context.Context,
	destination string,
	opts ClientOptions,
	req RemoteArchiveRequest,
) (ClientResult, error) {
	if ctx == nil {
		panic("archive: nil context.Context in Fetch is misuse")
	}
	if req.ListFormats {
		if opts.CloseOutput && opts.Output != nil {
			if c, ok := opts.Output.(io.Closer); ok {
				_ = c.Close()
			}
		}
		return ClientResult{}, &InvalidRemoteArchiveRequestError{
			Destination: destination,
			Phase:       "preflight",
			Option:      "--list",
			Reason:      "use ListFormats for remote format listing",
		}
	}
	if opts.Output == nil {
		return ClientResult{}, &InvalidRemoteArchiveRequestError{
			Destination: destination,
			Phase:       "preflight",
			Option:      "Output",
			Reason:      "nil Output writer",
		}
	}
	return executeRemoteArchive(ctx, destination, opts, req)
}

// ListFormats executes one remote `git-upload-archive --list` request against
// `destination` and returns the peer's offered archive format names.
func ListFormats(
	ctx context.Context,
	destination string,
	opts ClientOptions,
) (ClientResult, error) {
	if ctx == nil {
		panic("archive: nil context.Context in ListFormats is misuse")
	}
	var listBuf bytes.Buffer
	callOpts := opts
	callOpts.Output = &listBuf
	callOpts.CloseOutput = false
	res, err := executeRemoteArchive(ctx, destination, callOpts, RemoteArchiveRequest{ListFormats: true})
	if err != nil {
		return res, err
	}
	for line := range strings.SplitSeq(listBuf.String(), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line != "" {
			res.Formats = append(res.Formats, line)
		}
	}
	return res, nil
}

func executeRemoteArchive(
	ctx context.Context,
	destination string,
	opts ClientOptions,
	req RemoteArchiveRequest,
) (res ClientResult, retErr error) {
	defer func() {
		if opts.CloseOutput && opts.Output != nil {
			if c, ok := opts.Output.(io.Closer); ok {
				if cErr := c.Close(); cErr != nil && retErr == nil {
					retErr = cErr
				}
			}
		}
	}()

	wrapClientErr := func(phase string, pos int, pkt, bound string, cause error) (ClientResult, error) {
		return res, &RemoteArchiveError{
			Destination:  destination,
			Phase:        phase,
			Position:     pos,
			Packet:       pkt,
			Bound:        bound,
			EmittedBytes: res.BytesWritten,
			Cause:        cause,
		}
	}

	// 1. Local preflight BEFORE cancellation, callbacks, or carrier open.
	if err := transport.ValidateCarrierBounds(opts.CarrierBounds, "archive", "preflight", destination); err != nil {
		return wrapClientErr("preflight", 0, "", "", err)
	}
	if err := ValidateWireBounds(opts.WireBounds, pktline.DirectionWrite); err != nil {
		return res, err
	}
	if !opts.OfferedVersion.Valid() {
		return res, &InvalidRemoteArchiveRequestError{
			Destination: destination,
			Phase:       "preflight",
			Option:      "OfferedVersion",
			Reason:      fmt.Sprintf("invalid OfferedVersion %v", opts.OfferedVersion),
		}
	}
	if !opts.AddressFamily.Valid() {
		return res, &InvalidRemoteArchiveRequestError{
			Destination: destination,
			Phase:       "preflight",
			Option:      "AddressFamily",
			Reason:      fmt.Sprintf("invalid AddressFamily %v", opts.AddressFamily),
		}
	}
	addr, aErr := transport.ParseAddress(destination)
	if aErr != nil {
		return wrapClientErr("address", 0, "", "", aErr)
	}

	wireArgs, encErr := EncodeArchiveArguments(req)
	if encErr != nil {
		var inv *InvalidRemoteArchiveRequestError
		if errors.As(encErr, &inv) {
			inv.Destination = destination
		}
		return res, encErr
	}

	var reqBuf bytes.Buffer
	if wErr := WriteArchiveRequest(context.Background(), &reqBuf, wireArgs, opts.WireBounds); wErr != nil {
		return wrapClientErr("encode", 0, "", "", wErr)
	}
	res.SentArguments = slices.Clone(wireArgs)

	// 2. Check already-raised cancellation.
	if err := ctx.Err(); err != nil {
		return res, err
	}

	// 3. Handle custom RemoteProgram over smart HTTP.
	remoteProg := cmp.Or(opts.RemoteProgram, string(transport.ServiceUploadArchive))
	scheme := strings.ToLower(addr.PolicyScheme())
	if (scheme == "http" || scheme == "https") && remoteProg != string(transport.ServiceUploadArchive) {
		res.IgnoredRemoteProgram = remoteProg
		if opts.Events != nil {
			if fn, ok := opts.Events.(transport.EventSinkFunc); !ok || fn != nil {
				opts.Events.OnEvent(transport.Event{
					Kind:    transport.EventNotice,
					Service: transport.ServiceUploadArchive,
					Carrier: scheme,
					Phase:   "servpath",
					Message: []byte(fmt.Sprintf("custom remote upload-archive program %q is ignored over HTTP; using /git-upload-archive", remoteProg)),
				})
			}
		}
		remoteProg = string(transport.ServiceUploadArchive)
	}

	// 4. Open carrier conversation.
	conv, openErr := opts.Carriers.Open(ctx, transport.ServiceRequest{
		Address:         addr,
		Origin:          opts.Origin,
		UserInitiated:   opts.UserInitiated,
		Service:         transport.ServiceUploadArchive,
		RemoteProgram:   remoteProg,
		OfferedVersion:  opts.OfferedVersion,
		ExtraParameters: slices.Clone(opts.ExtraParameters),
		Bounds:          opts.CarrierBounds,
		AddressFamily:   opts.AddressFamily,
		URLPolicy:       opts.URLPolicy,
		SchemePolicy:    opts.SchemePolicy,
		Credentials:     slices.Clone(opts.Credentials),
		Events:          opts.Events,
	})
	if openErr != nil {
		var sfb *transport.StaticFallbackError
		if errors.As(openErr, &sfb) && sfb != nil {
			_ = sfb.Close()
		}
		if ctx.Err() != nil && (errors.Is(openErr, context.Canceled) || errors.Is(openErr, context.DeadlineExceeded)) {
			return res, ctx.Err()
		}
		return wrapClientErr("connect", 0, "", "", openErr)
	}

	var respReader io.Reader
	var roundCloser io.Closer
	cleanupDone := false
	defer func() {
		if !cleanupDone {
			if roundCloser != nil {
				_ = roundCloser.Close()
			}
			_ = conv.Close()
		}
	}()

	if conv.Kind() == transport.ConversationStateless {
		rc, rErr := conv.Round(ctx, transport.NewBytesRoundRequest("upload-archive", reqBuf.Bytes(), false))
		if rErr != nil {
			if ctx.Err() != nil && (errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded)) {
				return res, ctx.Err()
			}
			return wrapClientErr("round", 0, "", "", rErr)
		}
		roundCloser = rc
		respReader = rc
	} else {
		n, wErr := conv.Writer().Write(reqBuf.Bytes())
		if wErr == nil && n != reqBuf.Len() {
			wErr = io.ErrShortWrite
		}
		if wErr != nil {
			if ctx.Err() != nil && (errors.Is(wErr, context.Canceled) || errors.Is(wErr, context.DeadlineExceeded)) {
				return res, ctx.Err()
			}
			return wrapClientErr("write-request", 0, "", "", wErr)
		}
		if hc, ok := conv.(transport.HalfCloser); ok {
			_ = hc.CloseWrite()
		}
		respReader = conv.Reader()
	}

	// 5. Read `ACK\n` + `0000` (or `NACK <msg>` / `ERR <msg>`).
	if err := readClientArchiveAck(ctx, respReader, destination); err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return res, ctx.Err()
		}
		var raf *RemoteArchiveFailedError
		if errors.As(err, &raf) {
			return res, raf
		}
		return wrapClientErr("ack", 0, "", "", err)
	}

	// 6. Demultiplex sideband-64k response through terminal `0000` flush.
	demuxErr := readClientArchiveSideband(ctx, respReader, opts.Output, opts.Events, opts.WireBounds.MaxOutputBytes, destination, &res.BytesWritten)
	if demuxErr == nil && conv.Kind() == transport.ConversationStream {
		var trail [1]byte
		nTrail, eofErr := respReader.Read(trail[:])
		if nTrail > 0 {
			demuxErr = &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "terminal",
				Direction:  pktline.DirectionRead,
				Reason:     "unexpected trailing bytes after terminal flush",
			}
		} else if eofErr != nil && !errors.Is(eofErr, io.EOF) {
			demuxErr = eofErr
		}
	}
	if roundCloser != nil {
		_ = roundCloser.Close()
		roundCloser = nil
	}
	closeErr := conv.Close()
	cleanupDone = true

	if demuxErr != nil {
		if ctx.Err() != nil && (errors.Is(demuxErr, context.Canceled) || errors.Is(demuxErr, context.DeadlineExceeded)) {
			return res, ctx.Err()
		}
		var raf *RemoteArchiveFailedError
		if errors.As(demuxErr, &raf) {
			return res, raf
		}
		var rae *RemoteArchiveError
		if errors.As(demuxErr, &rae) {
			return res, rae
		}
		return wrapClientErr("sideband", 0, "", "", demuxErr)
	}

	// retain carrier or service-exit failure even after terminal flush!
	if closeErr != nil {
		if ctx.Err() != nil && (errors.Is(closeErr, context.Canceled) || errors.Is(closeErr, context.DeadlineExceeded)) {
			return res, ctx.Err()
		}
		return wrapClientErr("close", 0, "", "", closeErr)
	}
	return res, nil
}

func readClientArchiveAck(ctx context.Context, r io.Reader, destination string) error {
	pktLen, payload, err := readOneArchivePacket(ctx, r, "ack")
	if err != nil {
		return err
	}
	switch pktLen {
	case 0:
		return &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      "ack",
			Direction:  pktline.DirectionRead,
			Field:      "ack",
			Reason:     "expected ACK/NACK packet, got flush (0000)",
		}
	case 1, 2:
		return &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      "ack",
			Direction:  pktline.DirectionRead,
			Field:      "ack",
			Reason:     fmt.Sprintf("unexpected control packet %04x before ACK", pktLen),
		}
	}

	text := string(payload)
	text = strings.TrimSuffix(text, "\n")
	if text == "ACK" {
		nextLen, _, fErr := readOneArchivePacket(ctx, r, "ack-flush")
		if fErr != nil {
			return fErr
		}
		if nextLen != 0 {
			return &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "ack-flush",
				Direction:  pktline.DirectionRead,
				Field:      "flush",
				Reason:     "expected 0000 flush immediately after ACK",
			}
		}
		return nil
	}
	if strings.HasPrefix(text, "NACK ") {
		return &RemoteArchiveFailedError{
			Destination:  destination,
			Phase:        "ack",
			ReplyKind:    "NACK",
			RemoteReason: strings.TrimPrefix(text, "NACK "),
		}
	}
	if strings.HasPrefix(text, "ERR ") {
		return &RemoteArchiveFailedError{
			Destination:  destination,
			Phase:        "ack",
			ReplyKind:    "ERR",
			RemoteReason: strings.TrimPrefix(text, "ERR "),
		}
	}
	return &transport.ProtocolError{
		Service:    transport.ServiceUploadArchive,
		Version:    transport.ProtocolV0,
		HasVersion: true,
		Phase:      "ack",
		Direction:  pktline.DirectionRead,
		Field:      "ack",
		Reason:     fmt.Sprintf("expected ACK or NACK, got %q", credential.RedactText(urlpolicy.RedactInlineURLs(text))),
	}
}

func readClientArchiveSideband(
	ctx context.Context,
	r io.Reader,
	out io.Writer,
	events transport.EventSink,
	maxOutputBytes int64,
	destination string,
	emitted *int64,
) error {
	hasEvents := events != nil
	if fn, ok := events.(transport.EventSinkFunc); ok && fn == nil {
		hasEvents = false
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pktLen, payload, err := readOneArchivePacket(ctx, r, "sideband")
		if err != nil {
			return err
		}
		switch pktLen {
		case 0:
			// Terminal `0000` flush.
			return nil
		case 1, 2:
			return &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "sideband",
				Direction:  pktline.DirectionRead,
				Field:      "control",
				Reason:     fmt.Sprintf("unexpected control packet %04x in archive sideband", pktLen),
			}
		}
		if len(payload) == 0 {
			return &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "sideband",
				Direction:  pktline.DirectionRead,
				Field:      "band",
				Reason:     "empty packet missing sideband channel byte",
			}
		}
		band := payload[0]
		data := payload[1:]
		switch band {
		case 1:
			if len(data) == 0 {
				continue
			}
			if *emitted+int64(len(data)) > maxOutputBytes {
				return &RemoteArchiveError{
					Destination:  destination,
					Phase:        "sideband",
					Bound:        "MaxOutputBytes",
					EmittedBytes: *emitted,
					Cause: &InvalidRemoteArchiveRequestError{
						Destination: destination,
						Phase:       "sideband",
						Option:      "MaxOutputBytes",
						Reason:      fmt.Sprintf("remote archive output exceeds MaxOutputBytes (%d)", maxOutputBytes),
					},
				}
			}
			n, wErr := out.Write(data)
			*emitted += int64(n)
			if wErr == nil && n != len(data) {
				wErr = io.ErrShortWrite
			}
			if wErr != nil {
				return &RemoteArchiveError{
					Destination:  destination,
					Phase:        "output",
					EmittedBytes: *emitted,
					Cause:        &StorageFailureError{Op: "archive.Output", Cause: wErr},
				}
			}

		case 2:
			sanitized := credential.RedactText(urlpolicy.RedactInlineURLs(string(data)))
			if hasEvents {
				events.OnEvent(transport.Event{
					Kind:    transport.EventProgress,
					Service: transport.ServiceUploadArchive,
					Phase:   "sideband-2",
					Message: []byte(sanitized),
				})
			}

		case 3:
			sanitized := credential.RedactText(urlpolicy.RedactInlineURLs(strings.TrimSuffix(string(data), "\n")))
			if hasEvents {
				events.OnEvent(transport.Event{
					Kind:    transport.EventRemoteError,
					Service: transport.ServiceUploadArchive,
					Phase:   "sideband-3",
					Message: []byte(sanitized),
				})
			}
			return &RemoteArchiveFailedError{
				Destination:  destination,
				Phase:        "sideband",
				ReplyKind:    "band-3",
				RemoteReason: sanitized,
				EmittedBytes: *emitted,
			}

		default:
			return &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      "sideband",
				Direction:  pktline.DirectionRead,
				Field:      "band",
				Reason:     fmt.Sprintf("invalid sideband channel %d", band),
			}
		}
	}
}

func readOneArchivePacket(ctx context.Context, r io.Reader, phase string) (int, []byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	var hdr [pktline.HeaderLength]byte
	if _, err := io.ReadFull(exactStreamReader{r: r}, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, nil, &transport.ProtocolError{
				Service:    transport.ServiceUploadArchive,
				Version:    transport.ProtocolV0,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Field:      "packet",
				Reason:     fmt.Sprintf("unexpected EOF during %s", phase),
				Cause:      io.ErrUnexpectedEOF,
			}
		}
		return 0, nil, err
	}
	pktLen, ok := parseFourHex(hdr)
	if !ok {
		return 0, nil, &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "header",
			Reason:     fmt.Sprintf("invalid pkt-line header %q", hdr[:]),
		}
	}
	switch pktLen {
	case 0, 1, 2:
		return pktLen, nil, nil
	case 3:
		return 0, nil, &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "header",
			Reason:     "invalid pkt-line length 0003",
		}
	case 4:
		return 0, nil, &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "empty-packet",
			Reason:     "empty data packet (0004) is forbidden in upload-archive",
		}
	}
	if pktLen > pktline.MaxPacketLength {
		return 0, nil, &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "length",
			Bound:      int64(pktline.MaxPacketLength),
			Observed:   int64(pktLen),
			Reason:     fmt.Sprintf("pkt-line length %d exceeds %d", pktLen, pktline.MaxPacketLength),
		}
	}
	payload := make([]byte, pktLen-pktline.HeaderLength)
	if _, err := io.ReadFull(exactStreamReader{r: r}, payload); err != nil {
		return 0, nil, &transport.ProtocolError{
			Service:    transport.ServiceUploadArchive,
			Version:    transport.ProtocolV0,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "payload",
			Reason:     "truncated pkt-line payload",
			Cause:      io.ErrUnexpectedEOF,
		}
	}
	return pktLen, payload, nil
}
