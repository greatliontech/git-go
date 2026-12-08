// Package filterproto implements the version 2 pkt-line long-running content
// filter process wire protocol for both client and server roles.
package filterproto

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/pktline"
)

const (
	// ProtocolVersion is the long-running content filter wire protocol version.
	ProtocolVersion = 2

	// ClientGreeting is the opening pkt-line identification sent by a filter client.
	ClientGreeting = "git-filter-client"

	// ServerGreeting is the opening pkt-line identification sent by a filter server.
	ServerGreeting = "git-filter-server"
)

// Capability is a bitmask of long-running filter protocol capabilities.
type Capability uint8

const (
	// CapClean enables inbound clean conversions ("capability=clean").
	CapClean Capability = 1 << 0
	// CapSmudge enables outbound smudge conversions ("capability=smudge").
	CapSmudge Capability = 1 << 1
	// CapDelay enables asynchronous delayed smudge responses ("capability=delay").
	CapDelay Capability = 1 << 2
	// AllCapabilities is the union of all defined v2 filter capabilities.
	AllCapabilities Capability = CapClean | CapSmudge | CapDelay
)

// Has reports whether c contains every bit in flag (for non-zero flag).
func (c Capability) Has(flag Capability) bool {
	return flag != 0 && c&flag == flag
}

// Valid reports whether c contains only defined capability bits.
func (c Capability) Valid() bool {
	return c&^AllCapabilities == 0
}

// String returns the canonical pipe-joined capability list or "none".
func (c Capability) String() string {
	if !c.Valid() {
		return fmt.Sprintf("Capability(%#x)", uint8(c))
	}
	if c == 0 {
		return "none"
	}
	var parts []string
	if c.Has(CapClean) {
		parts = append(parts, "clean")
	}
	if c.Has(CapSmudge) {
		parts = append(parts, "smudge")
	}
	if c.Has(CapDelay) {
		parts = append(parts, "delay")
	}
	return strings.Join(parts, "|")
}

// ParseCapability parses a single wire capability name ("clean", "smudge", or
// "delay").
func ParseCapability(name string) (Capability, bool) {
	switch name {
	case "clean":
		return CapClean, true
	case "smudge":
		return CapSmudge, true
	case "delay":
		return CapDelay, true
	default:
		return 0, false
	}
}

// Direction selects the filter conversion direction.
type Direction uint8

const (
	// DirectionClean selects inbound clean conversion ("command=clean").
	DirectionClean Direction = 1
	// DirectionSmudge selects outbound smudge conversion ("command=smudge").
	DirectionSmudge Direction = 2
)

// Valid reports whether d is [DirectionClean] or [DirectionSmudge].
func (d Direction) Valid() bool {
	return d == DirectionClean || d == DirectionSmudge
}

// String returns the wire command name of d ("clean" or "smudge"), or "unknown"
// for zero.
func (d Direction) String() string {
	switch d {
	case DirectionClean:
		return "clean"
	case DirectionSmudge:
		return "smudge"
	case 0:
		return "unknown"
	default:
		return fmt.Sprintf("Direction(%d)", d)
	}
}

// Capability returns the [Capability] bit corresponding to d, or 0 if !d.Valid().
func (d Direction) Capability() Capability {
	switch d {
	case DirectionClean:
		return CapClean
	case DirectionSmudge:
		return CapSmudge
	default:
		return 0
	}
}

// ParseDirection parses a wire filter command direction ("clean" or "smudge").
func ParseDirection(name string) (Direction, bool) {
	switch name {
	case "clean":
		return DirectionClean, true
	case "smudge":
		return DirectionSmudge, true
	default:
		return 0, false
	}
}

var orderedCapabilities = [...]struct {
	bit  Capability
	line string
}{
	{CapClean, "capability=clean"},
	{CapSmudge, "capability=smudge"},
	{CapDelay, "capability=delay"},
}

// HandshakeClient executes the client side of the version 2 long-running filter
// handshake over r and w, offering offered capabilities and returning the
// subset selected by the server.
func HandshakeClient(ctx context.Context, r *pktline.Reader, w *pktline.Writer, driver string, offered Capability) (Capability, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in HandshakeClient is misuse")
	}
	if r == nil {
		return 0, &InvalidOptionsError{Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if w == nil {
		return 0, &InvalidOptionsError{Field: "Writer", Reason: "nil pktline.Writer"}
	}
	if !offered.Valid() {
		return 0, &InvalidOptionsError{
			Field:  "Capabilities",
			Value:  offered.String(),
			Reason: "unknown capability bits",
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	if _, err := w.WriteText(ctx, ClientGreeting); err != nil {
		return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
	}
	if _, err := w.WriteText(ctx, "version=2"); err != nil {
		return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
	}
	if err := w.WriteFlush(ctx); err != nil {
		return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
	}

	greetPkt, err := r.ReadPacket(ctx)
	if err != nil {
		return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
	}
	if greetLine, ok := greetPkt.Text(); !ok || greetLine != ServerGreeting {
		return 0, &FilterError{
			Driver: driver,
			Reason: FailureHandshake,
			Detail: fmt.Sprintf("expected %q greeting, got %s", ServerGreeting, describePacket(greetPkt)),
		}
	}

	verPkt, err := r.ReadPacket(ctx)
	if err != nil {
		return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
	}
	verLine, ok := verPkt.Text()
	if !ok || verLine != "version=2" {
		return 0, &FilterError{
			Driver: driver,
			Reason: FailureHandshake,
			Detail: fmt.Sprintf("expected %q, got %s", "version=2", describePacket(verPkt)),
		}
	}

	flushPkt, err := r.ReadPacket(ctx)
	if err != nil {
		return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
	}
	if flushPkt.Kind != pktline.KindFlush {
		return 0, &FilterError{
			Driver: driver,
			Reason: FailureHandshake,
			Detail: fmt.Sprintf("expected flush after server version, got %s", describePacket(flushPkt)),
		}
	}

	for _, item := range orderedCapabilities {
		if offered.Has(item.bit) {
			if _, err := w.WriteText(ctx, item.line); err != nil {
				return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
			}
		}
	}
	if err := w.WriteFlush(ctx); err != nil {
		return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
	}

	var negotiated Capability
	for {
		pkt, err := r.ReadPacket(ctx)
		if err != nil {
			return 0, classifyWireError(driver, "", 0, FailureHandshake, err)
		}
		if pkt.Kind == pktline.KindFlush {
			break
		}
		if pkt.IsControl() {
			return 0, &FilterError{
				Driver: driver,
				Reason: FailureHandshake,
				Detail: fmt.Sprintf("unexpected %s packet in server capabilities", pkt.Kind),
			}
		}
		line, _ := pkt.Text()
		capName, hasPrefix := strings.CutPrefix(line, "capability=")
		if !hasPrefix {
			continue
		}
		capBit, known := ParseCapability(capName)
		if !known || !offered.Has(capBit) {
			return 0, &FilterError{
				Driver: driver,
				Reason: FailureHandshake,
				Detail: fmt.Sprintf("server selected unsupported capability %q", capName),
			}
		}
		negotiated |= capBit
	}
	return negotiated, nil
}

// HandshakeServer executes the server side of the version 2 long-running filter
// handshake over r and w, intersecting the client's offered capabilities with
// supported and returning the negotiated [Capability] set.
func HandshakeServer(ctx context.Context, r *pktline.Reader, w *pktline.Writer, supported Capability) (Capability, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in HandshakeServer is misuse")
	}
	if r == nil {
		return 0, &InvalidOptionsError{Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if w == nil {
		return 0, &InvalidOptionsError{Field: "Writer", Reason: "nil pktline.Writer"}
	}
	if !supported.Valid() {
		return 0, &InvalidOptionsError{
			Field:  "Capabilities",
			Value:  supported.String(),
			Reason: "unknown capability bits",
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	greetPkt, err := r.ReadPacket(ctx)
	if err != nil {
		return 0, classifyWireError("", "", 0, FailureHandshake, err)
	}
	if greetLine, ok := greetPkt.Text(); !ok || greetLine != ClientGreeting {
		return 0, &FilterError{
			Reason: FailureHandshake,
			Detail: fmt.Sprintf("expected %q greeting, got %s", ClientGreeting, describePacket(greetPkt)),
		}
	}

	sawVersion := false
	sawV2 := false
	for {
		pkt, err := r.ReadPacket(ctx)
		if err != nil {
			return 0, classifyWireError("", "", 0, FailureHandshake, err)
		}
		if pkt.Kind == pktline.KindFlush {
			break
		}
		if pkt.IsControl() {
			return 0, &FilterError{
				Reason: FailureHandshake,
				Detail: fmt.Sprintf("unexpected %s packet in client version list", pkt.Kind),
			}
		}
		line, _ := pkt.Text()
		verStr, ok := strings.CutPrefix(line, "version=")
		if !ok || verStr == "" {
			return 0, &FilterError{
				Reason: FailureHandshake,
				Detail: fmt.Sprintf("expected version=<n> packet, got %q", line),
			}
		}
		vNum, convErr := strconv.Atoi(verStr)
		if convErr != nil || vNum <= 0 {
			return 0, &FilterError{
				Reason: FailureHandshake,
				Detail: fmt.Sprintf("invalid protocol version %q", verStr),
			}
		}
		sawVersion = true
		if vNum == ProtocolVersion {
			sawV2 = true
		}
	}
	if !sawVersion || !sawV2 {
		return 0, &FilterError{
			Reason: FailureHandshake,
			Detail: "client did not offer protocol version 2",
		}
	}

	if _, err := w.WriteText(ctx, ServerGreeting); err != nil {
		return 0, classifyWireError("", "", 0, FailureHandshake, err)
	}
	if _, err := w.WriteText(ctx, "version=2"); err != nil {
		return 0, classifyWireError("", "", 0, FailureHandshake, err)
	}
	if err := w.WriteFlush(ctx); err != nil {
		return 0, classifyWireError("", "", 0, FailureHandshake, err)
	}

	var clientCaps Capability
	for {
		pkt, err := r.ReadPacket(ctx)
		if err != nil {
			return 0, classifyWireError("", "", 0, FailureHandshake, err)
		}
		if pkt.Kind == pktline.KindFlush {
			break
		}
		if pkt.IsControl() {
			return 0, &FilterError{
				Reason: FailureHandshake,
				Detail: fmt.Sprintf("unexpected %s packet in client capability list", pkt.Kind),
			}
		}
		line, _ := pkt.Text()
		capName, ok := strings.CutPrefix(line, "capability=")
		if !ok || capName == "" {
			return 0, &FilterError{
				Reason: FailureHandshake,
				Detail: fmt.Sprintf("expected capability=<name> packet, got %q", line),
			}
		}
		if capBit, known := ParseCapability(capName); known {
			clientCaps |= capBit
		}
	}

	negotiated := clientCaps & supported
	for _, item := range orderedCapabilities {
		if negotiated.Has(item.bit) {
			if _, err := w.WriteText(ctx, item.line); err != nil {
				return 0, classifyWireError("", "", 0, FailureHandshake, err)
			}
		}
	}
	if err := w.WriteFlush(ctx); err != nil {
		return 0, classifyWireError("", "", 0, FailureHandshake, err)
	}
	return negotiated, nil
}

// ReadStatusList reads data pkt-lines from r until [pktline.KindFlush],
// ignoring unknown keys, keeping the last "status=<value>" entry seen, and
// returning defaultStatus when no "status=" entry was sent.
func ReadStatusList(ctx context.Context, r *pktline.Reader, driver, path string, dir Direction, defaultStatus string) (string, error) {
	if ctx == nil {
		panic("filterproto: nil context.Context in ReadStatusList is misuse")
	}
	if r == nil {
		return "", &InvalidOptionsError{Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	status := defaultStatus
	for {
		pkt, err := r.ReadPacket(ctx)
		if err != nil {
			return "", classifyWireError(driver, path, dir, FailureProcessBroken, err)
		}
		if pkt.Kind == pktline.KindFlush {
			return status, nil
		}
		if pkt.IsControl() {
			return "", &FilterError{
				Driver:    driver,
				Path:      path,
				Direction: dir,
				Reason:    FailureProtocol,
				Detail:    fmt.Sprintf("unexpected %s packet in status list", pkt.Kind),
			}
		}
		line, _ := pkt.Text()
		if val, ok := strings.CutPrefix(line, "status="); ok {
			status = val
		}
	}
}

func describePacket(pkt pktline.Packet) string {
	if pkt.IsControl() {
		return fmt.Sprintf("<%s>", pkt.Kind)
	}
	text, _ := pkt.Text()
	return fmt.Sprintf("%q", text)
}
