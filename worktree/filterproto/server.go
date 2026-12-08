package filterproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
)

// ResponseStatus represents the wire status reported by a long-running filter
// server.
type ResponseStatus uint8

const (
	// StatusSuccess reports successful conversion ("status=success").
	StatusSuccess ResponseStatus = 1
	// StatusError reports per-invocation conversion failure ("status=error").
	StatusError ResponseStatus = 2
	// StatusAbort reports permanent capability or process abort ("status=abort").
	StatusAbort ResponseStatus = 3
	// StatusDelayed reports deferred smudge completion ("status=delayed").
	StatusDelayed ResponseStatus = 4
)

// Valid reports whether s is a defined non-zero [ResponseStatus].
func (s ResponseStatus) Valid() bool {
	return s >= StatusSuccess && s <= StatusDelayed
}

// String returns the wire status token of s.
func (s ResponseStatus) String() string {
	switch s {
	case StatusSuccess:
		return "success"
	case StatusError:
		return "error"
	case StatusAbort:
		return "abort"
	case StatusDelayed:
		return "delayed"
	default:
		return fmt.Sprintf("ResponseStatus(%d)", s)
	}
}

// KeyValue holds an additional key=value header packet received by a server.
type KeyValue struct {
	Key   string
	Value string
}

// ServerRequest holds the decoded metadata of a clean or smudge request
// received by [Serve].
type ServerRequest struct {
	Direction  Direction
	Pathname   string
	Metadata   CheckoutMetadata
	CanDelay   bool
	Extra      []KeyValue
	Negotiated Capability
}

// Response describes the server response to a clean or smudge [ServerRequest].
//
// When Status is zero or [StatusSuccess], [Serve] writes "status=success",
// streams Content (if non-nil) as data packets terminated by flush, and emits
// FinalStatus in the trailing status list (emitting an empty flushed status
// list when FinalStatus is zero or [StatusSuccess], or "status=error" /
// "status=abort" when FinalStatus is [StatusError] or [StatusAbort]). If
// Content implements [io.Closer], [Serve] closes it across all response and
// error paths once [Handler.HandleFilter] returns.
type Response struct {
	Status      ResponseStatus
	Content     io.Reader
	FinalStatus ResponseStatus
}

// Handler serves clean and smudge requests in [Serve].
type Handler interface {
	HandleFilter(ctx context.Context, req ServerRequest, content io.Reader) (Response, error)
}

// HandlerFunc adapts an ordinary function to [Handler].
type HandlerFunc func(ctx context.Context, req ServerRequest, content io.Reader) (Response, error)

// HandleFilter invokes f(ctx, req, content) after validating ctx and f.
func (f HandlerFunc) HandleFilter(ctx context.Context, req ServerRequest, content io.Reader) (Response, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in HandlerFunc.HandleFilter is misuse")
	}
	if f == nil {
		return Response{}, &InvalidOptionsError{
			Field:  "Handler",
			Reason: "nil HandlerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	return f(ctx, req, content)
}

// DelayHandler extends [Handler] with availability polling for servers that
// advertise [CapDelay].
type DelayHandler interface {
	Handler
	ListAvailableBlobs(ctx context.Context) (paths []string, status ResponseStatus, err error)
}

type delayHandlerAdapter struct {
	filterFn func(ctx context.Context, req ServerRequest, content io.Reader) (Response, error)
	listFn   func(ctx context.Context) ([]string, ResponseStatus, error)
}

// NewDelayHandler combines filterFn and listFn into a [DelayHandler].
func NewDelayHandler(
	filterFn func(ctx context.Context, req ServerRequest, content io.Reader) (Response, error),
	listFn func(ctx context.Context) ([]string, ResponseStatus, error),
) (DelayHandler, error) {
	if filterFn == nil {
		return nil, &InvalidOptionsError{Field: "filterFn", Reason: "nil filter function"}
	}
	if listFn == nil {
		return nil, &InvalidOptionsError{Field: "listFn", Reason: "nil list_available_blobs function"}
	}
	return &delayHandlerAdapter{
		filterFn: filterFn,
		listFn:   listFn,
	}, nil
}

func (h *delayHandlerAdapter) HandleFilter(ctx context.Context, req ServerRequest, content io.Reader) (Response, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in DelayHandler.HandleFilter is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	return h.filterFn(ctx, req, content)
}

func (h *delayHandlerAdapter) ListAvailableBlobs(ctx context.Context) ([]string, ResponseStatus, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in DelayHandler.ListAvailableBlobs is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return h.listFn(ctx)
}

// ServerOptions configures [Serve].
//
// The zero value advertises zero capabilities and accepts both SHA-1 and
// SHA-256 metadata object IDs; use [DefaultServerOptions] to advertise
// [CapClean] and [CapSmudge].
type ServerOptions struct {
	Capabilities Capability
	Format       object.Format
}

// DefaultServerOptions returns [ServerOptions] advertising [CapClean] and
// [CapSmudge].
func DefaultServerOptions() ServerOptions {
	return ServerOptions{
		Capabilities: CapClean | CapSmudge,
	}
}

func parseWireObjectID(hexVal string, fixedFormat object.Format) (object.ID, error) {
	if fixedFormat.Valid() {
		return object.ParseID(fixedFormat, hexVal)
	}
	switch len(hexVal) {
	case object.SHA1HexSize:
		return object.ParseID(object.SHA1, hexVal)
	case object.SHA256HexSize:
		return object.ParseID(object.SHA256, hexVal)
	default:
		return object.ID{}, &InvalidOptionsError{
			Field:  "ObjectID",
			Value:  hexVal,
			Reason: "invalid hex object id length",
		}
	}
}

// Serve runs a version 2 long-running content filter server loop over r and w
// until the client closes r cleanly at a command boundary or an error occurs.
func Serve(ctx context.Context, r io.Reader, w io.Writer, handler Handler, opts ServerOptions) error {
	if ctx == nil {
		panic("filterproto: nil context.Context in Serve is misuse")
	}
	if r == nil {
		return &InvalidOptionsError{Field: "Reader", Reason: "nil io.Reader"}
	}
	if w == nil {
		return &InvalidOptionsError{Field: "Writer", Reason: "nil io.Writer"}
	}
	if handler == nil {
		return &InvalidOptionsError{Field: "Handler", Reason: "nil Handler"}
	}
	if fn, ok := handler.(HandlerFunc); ok && fn == nil {
		return &InvalidOptionsError{Field: "Handler", Reason: "nil HandlerFunc"}
	}
	if !opts.Capabilities.Valid() {
		return &InvalidOptionsError{
			Field:  "Capabilities",
			Value:  opts.Capabilities.String(),
			Reason: "unknown capability bits",
		}
	}
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return &InvalidOptionsError{
			Field:  "Format",
			Value:  opts.Format.String(),
			Reason: "invalid object format",
		}
	}
	delayHandler, isDelayHandler := handler.(DelayHandler)
	if opts.Capabilities.Has(CapDelay) && !isDelayHandler {
		return &InvalidOptionsError{
			Field:  "Capabilities",
			Value:  opts.Capabilities.String(),
			Reason: "CapDelay requires Handler implementing DelayHandler",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	pktR := pktline.NewReader(r)
	pktW := pktline.NewWriter(w)
	negotiated, err := HandshakeServer(ctx, pktR, pktW, opts.Capabilities)
	if err != nil {
		return err
	}
	activeCaps := negotiated

	for {
		cmdPkt, err := pktR.ReadPacket(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return classifyWireError("", "", 0, FailureProtocol, err)
		}
		if cmdPkt.IsControl() {
			return &FilterError{
				Reason: FailureProtocol,
				Detail: fmt.Sprintf("expected command packet, got %s", cmdPkt.Kind),
			}
		}
		cmdLine, validLine := parseHeaderLine(cmdPkt)
		if !validLine {
			return &FilterError{
				Reason: FailureProtocol,
				Detail: "command packet contains NUL or embedded LF",
			}
		}
		cmdName, ok := strings.CutPrefix(cmdLine, "command=")
		if !ok || cmdName == "" {
			return &FilterError{
				Reason: FailureProtocol,
				Detail: fmt.Sprintf("expected command=<name> packet, got %q", cmdLine),
			}
		}

		if cmdName == "list_available_blobs" {
			if !activeCaps.Has(CapDelay) || !isDelayHandler {
				return &FilterError{
					Direction: DirectionSmudge,
					Reason:    FailureProtocol,
					Detail:    "list_available_blobs received without negotiated delay capability",
				}
			}
			for {
				pkt, rErr := pktR.ReadPacket(ctx)
				if rErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, rErr)
				}
				if pkt.Kind == pktline.KindFlush {
					break
				}
				if pkt.IsControl() {
					return &FilterError{
						Direction: DirectionSmudge,
						Reason:    FailureProtocol,
						Detail:    fmt.Sprintf("unexpected %s packet in list_available_blobs request", pkt.Kind),
					}
				}
				if _, validExtra := parseHeaderLine(pkt); !validExtra {
					return &FilterError{
						Direction: DirectionSmudge,
						Reason:    FailureProtocol,
						Detail:    "header packet in list_available_blobs request contains NUL or embedded LF",
					}
				}
			}

			paths, listStatus, lErr := delayHandler.ListAvailableBlobs(ctx)
			if lErr != nil {
				return lErr
			}
			if listStatus == 0 {
				listStatus = StatusSuccess
			}
			switch listStatus {
			case StatusSuccess:
				for _, p := range paths {
					if p == "" || strings.ContainsAny(p, "\x00\n") {
						return &InvalidOptionsError{
							Field:  "Pathname",
							Value:  p,
							Reason: "available pathname must be non-empty and free of NUL and LF",
						}
					}
					if len("pathname=")+len(p)+1 > pktline.MaxPayloadLength {
						return &InvalidOptionsError{
							Field:  "Pathname",
							Reason: "available pathname exceeds maximum pkt-line payload length",
						}
					}
				}
				for _, p := range paths {
					if _, wErr := pktW.WriteText(ctx, "pathname="+p); wErr != nil {
						return classifyWireError("", p, DirectionSmudge, FailureProcessBroken, wErr)
					}
				}
				if wErr := pktW.WriteFlush(ctx); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}
				if _, wErr := pktW.WriteText(ctx, "status=success"); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}
				if wErr := pktW.WriteFlush(ctx); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}

			case StatusError:
				if wErr := pktW.WriteFlush(ctx); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}
				if _, wErr := pktW.WriteText(ctx, "status=error"); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}
				if wErr := pktW.WriteFlush(ctx); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}

			case StatusAbort:
				if wErr := pktW.WriteFlush(ctx); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}
				if _, wErr := pktW.WriteText(ctx, "status=abort"); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}
				if wErr := pktW.WriteFlush(ctx); wErr != nil {
					return classifyWireError("", "", DirectionSmudge, FailureProcessBroken, wErr)
				}
				return nil

			default:
				return &InvalidOptionsError{
					Field:  "ResponseStatus",
					Value:  listStatus.String(),
					Reason: "list_available_blobs status must be success, error, or abort",
				}
			}
			continue
		}

		dir, knownDir := ParseDirection(cmdName)
		if !knownDir {
			return &FilterError{
				Reason: FailureProtocol,
				Detail: fmt.Sprintf("unknown filter command %q", cmdName),
			}
		}
		if !activeCaps.Has(dir.Capability()) {
			return &FilterError{
				Direction: dir,
				Reason:    FailureProtocol,
				Detail:    fmt.Sprintf("command %q is not active on this connection", cmdName),
			}
		}

		sreq := ServerRequest{
			Direction:  dir,
			Negotiated: negotiated,
		}
		hasPathname := false
		for {
			pkt, rErr := pktR.ReadPacket(ctx)
			if rErr != nil {
				return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, rErr)
			}
			if pkt.Kind == pktline.KindFlush {
				break
			}
			if pkt.IsControl() {
				return &FilterError{
					Path:      sreq.Pathname,
					Direction: dir,
					Reason:    FailureProtocol,
					Detail:    fmt.Sprintf("unexpected %s packet in request header", pkt.Kind),
				}
			}
			line, validHeader := parseHeaderLine(pkt)
			if !validHeader {
				return &FilterError{
					Path:      sreq.Pathname,
					Direction: dir,
					Reason:    FailureProtocol,
					Detail:    "header packet contains NUL or embedded LF",
				}
			}
			key, val, hasEq := strings.Cut(line, "=")
			if !hasEq || key == "" {
				return &FilterError{
					Path:      sreq.Pathname,
					Direction: dir,
					Reason:    FailureProtocol,
					Detail:    fmt.Sprintf("malformed header packet %q", line),
				}
			}
			switch key {
			case "pathname":
				if hasPathname || val == "" {
					return &FilterError{
						Path:      val,
						Direction: dir,
						Reason:    FailureProtocol,
						Detail:    "invalid or duplicate pathname header",
					}
				}
				hasPathname = true
				sreq.Pathname = val
			case "ref":
				refName, rErr := reference.NewName(val)
				if rErr != nil {
					return &FilterError{
						Path:      sreq.Pathname,
						Direction: dir,
						Reason:    FailureProtocol,
						Detail:    fmt.Sprintf("invalid ref %q", val),
					}
				}
				sreq.Metadata.Ref = refName
			case "treeish":
				id, idErr := parseWireObjectID(val, opts.Format)
				if idErr != nil {
					return &FilterError{
						Path:      sreq.Pathname,
						Direction: dir,
						Reason:    FailureProtocol,
						Detail:    fmt.Sprintf("invalid treeish id %q", val),
					}
				}
				sreq.Metadata.Treeish = id
			case "blob":
				id, idErr := parseWireObjectID(val, opts.Format)
				if idErr != nil {
					return &FilterError{
						Path:      sreq.Pathname,
						Direction: dir,
						Reason:    FailureProtocol,
						Detail:    fmt.Sprintf("invalid blob id %q", val),
					}
				}
				sreq.Metadata.Blob = id
			case "can-delay":
				if val != "1" || dir != DirectionSmudge || !activeCaps.Has(CapDelay) {
					return &FilterError{
						Path:      sreq.Pathname,
						Direction: dir,
						Reason:    FailureProtocol,
						Detail:    fmt.Sprintf("invalid can-delay=%s header", val),
					}
				}
				sreq.CanDelay = true
			default:
				sreq.Extra = append(sreq.Extra, KeyValue{Key: key, Value: val})
			}
		}
		if !hasPathname {
			return &FilterError{
				Direction: dir,
				Reason:    FailureProtocol,
				Detail:    "missing pathname header",
			}
		}

		if err := serveFilterCommand(ctx, pktR, pktW, handler, sreq, &activeCaps); err != nil {
			return err
		}
	}
}

func parseHeaderLine(pkt pktline.Packet) (string, bool) {
	line, ok := pkt.Text()
	if !ok || strings.ContainsAny(line, "\x00\n") {
		return "", false
	}
	return line, true
}

func closeIfCloser(r io.Reader) {
	if c, ok := r.(io.Closer); ok {
		_ = c.Close()
	}
}

func serveFilterCommand(
	ctx context.Context,
	pktR *pktline.Reader,
	pktW *pktline.Writer,
	handler Handler,
	sreq ServerRequest,
	activeCaps *Capability,
) error {
	dir := sreq.Direction
	contentSection := pktR.NewSectionReader(ctx, pktline.KindFlush)
	resp, hErr := handler.HandleFilter(ctx, sreq, contentSection)
	defer closeIfCloser(resp.Content)

	// Ensure complete request content and terminating flush are consumed before
	// sending any response packets.
	if _, drainErr := io.Copy(io.Discard, contentSection); drainErr != nil {
		return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, drainErr)
	}
	if hErr != nil {
		return hErr
	}

	status := resp.Status
	if status == 0 {
		status = StatusSuccess
	}
	switch status {
	case StatusError:
		if _, wErr := pktW.WriteText(ctx, "status=error"); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}
		if wErr := pktW.WriteFlush(ctx); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}
		return nil

	case StatusAbort:
		*activeCaps &^= dir.Capability()
		if _, wErr := pktW.WriteText(ctx, "status=abort"); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}
		if wErr := pktW.WriteFlush(ctx); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}
		return nil

	case StatusDelayed:
		if !sreq.CanDelay {
			return &InvalidOptionsError{
				Field:  "Response.Status",
				Value:  "delayed",
				Reason: "StatusDelayed returned when request did not offer can-delay=1",
			}
		}
		if _, wErr := pktW.WriteText(ctx, "status=delayed"); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}
		if wErr := pktW.WriteFlush(ctx); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}
		return nil

	case StatusSuccess:
		finalStatus := resp.FinalStatus
		if finalStatus != 0 && finalStatus != StatusSuccess && finalStatus != StatusError && finalStatus != StatusAbort {
			return &InvalidOptionsError{
				Field:  "Response.FinalStatus",
				Value:  finalStatus.String(),
				Reason: "FinalStatus must be empty, success, error, or abort",
			}
		}
		if _, wErr := pktW.WriteText(ctx, "status=success"); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}
		if wErr := pktW.WriteFlush(ctx); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}

		if resp.Content != nil {
			buf := make([]byte, pktline.MaxPayloadLength)
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				nr, rErr := resp.Content.Read(buf)
				if nr > 0 {
					if _, wErr := pktW.WriteData(ctx, buf[:nr]); wErr != nil {
						return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
					}
				}
				if rErr != nil {
					if errors.Is(rErr, io.EOF) {
						break
					}
					if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
						return rErr
					}
					if finalStatus == 0 || finalStatus == StatusSuccess {
						finalStatus = StatusError
					}
					break
				}
			}
		}
		if wErr := pktW.WriteFlush(ctx); wErr != nil {
			return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
		}

		switch finalStatus {
		case 0, StatusSuccess:
			if wErr := pktW.WriteFlush(ctx); wErr != nil {
				return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
			}
		case StatusError:
			if _, wErr := pktW.WriteText(ctx, "status=error"); wErr != nil {
				return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
			}
			if wErr := pktW.WriteFlush(ctx); wErr != nil {
				return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
			}
		case StatusAbort:
			*activeCaps &^= dir.Capability()
			if _, wErr := pktW.WriteText(ctx, "status=abort"); wErr != nil {
				return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
			}
			if wErr := pktW.WriteFlush(ctx); wErr != nil {
				return classifyWireError("", sreq.Pathname, dir, FailureProcessBroken, wErr)
			}
		}
		return nil

	default:
		return &InvalidOptionsError{
			Field:  "Response.Status",
			Value:  status.String(),
			Reason: "invalid response status",
		}
	}
}
