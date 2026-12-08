package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

// ProtocolVersion identifies Git wire protocol versions 0, 1, and 2.
type ProtocolVersion int

const (
	// ProtocolV0 denotes original Git wire protocol version 0.
	ProtocolV0 ProtocolVersion = 0
	// ProtocolV1 denotes Git wire protocol version 1 (version 0 framing with an initial version 1 banner).
	ProtocolV1 ProtocolVersion = 1
	// ProtocolV2 denotes command-oriented Git wire protocol version 2.
	ProtocolV2 ProtocolVersion = 2
)

// Valid reports whether v is a supported protocol version (0, 1, or 2).
func (v ProtocolVersion) Valid() bool {
	return v >= ProtocolV0 && v <= ProtocolV2
}

// String returns "0", "1", "2", or "ProtocolVersion(n)".
func (v ProtocolVersion) String() string {
	switch v {
	case ProtocolV0:
		return "0"
	case ProtocolV1:
		return "1"
	case ProtocolV2:
		return "2"
	default:
		return fmt.Sprintf("ProtocolVersion(%d)", int(v))
	}
}

// EffectiveClientVersion computes the wire protocol version a client offers for
// service, reducing version 2 to version 0 for receive-pack and upload-archive
// while preserving version 1 on stream carriers.
func EffectiveClientVersion(offered ProtocolVersion, service Service) (ProtocolVersion, error) {
	if !service.Valid() {
		return ProtocolV0, &ProtocolError{
			Service:   service,
			Direction: pktline.DirectionWrite,
			Field:     "Service",
			Reason:    fmt.Sprintf("unsupported service %q", service),
		}
	}
	if !offered.Valid() {
		return ProtocolV0, &ProtocolError{
			Service:    service,
			Version:    offered,
			HasVersion: true,
			Direction:  pktline.DirectionWrite,
			Field:      "OfferedVersion",
			Reason:     fmt.Sprintf("invalid offered protocol version %d", offered),
		}
	}
	if offered == ProtocolV2 && (service == ServiceReceivePack || service == ServiceUploadArchive) {
		return ProtocolV0, nil
	}
	return offered, nil
}

// ParseGitProtocolEnv splits a colon-separated GIT_PROTOCOL / Git-Protocol
// header string into non-empty key[=value] parameters.
func ParseGitProtocolEnv(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for tok := range strings.SplitSeq(raw, ":") {
		if tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

// FormatGitProtocolEnv builds the colon-separated GIT_PROTOCOL / Git-Protocol
// parameter string for offered, service, and extra parameters, rejecting
// invalid service/version values or parameters containing NUL, CR, LF, or ':'.
func FormatGitProtocolEnv(offered ProtocolVersion, service Service, extras []string) (string, error) {
	eff, err := EffectiveClientVersion(offered, service)
	if err != nil {
		return "", err
	}
	var parts []string
	if eff > ProtocolV0 {
		parts = append(parts, fmt.Sprintf("version=%d", eff))
	}
	for _, ex := range extras {
		if ex == "" {
			continue
		}
		if strings.ContainsAny(ex, "\x00\r\n:") {
			return "", &ProtocolError{
				Service:    service,
				Version:    eff,
				HasVersion: true,
				Direction:  pktline.DirectionWrite,
				Field:      "ExtraParameters",
				Reason:     "extra parameter contains NUL, CR, LF, or ':'",
			}
		}
		parts = append(parts, ex)
	}
	return strings.Join(parts, ":"), nil
}

// SelectServerVersion selects the greatest recognized protocol version (0, 1,
// or 2) offered in extraParams, ignoring unrecognized keys or version values,
// defaulting to version 0 when none is recognized, and reducing selected
// version 2 to version 0 for receive-pack and upload-archive.
func SelectServerVersion(service Service, extraParams []string) ProtocolVersion {
	if service == ServiceUploadArchive {
		return ProtocolV0
	}
	selected := ProtocolV0
	for _, rawParam := range extraParams {
		for tok := range strings.SplitSeq(rawParam, ":") {
			key, val, hasEq := strings.Cut(tok, "=")
			if !hasEq || key != "version" {
				continue
			}
			var v ProtocolVersion
			switch val {
			case "0":
				v = ProtocolV0
			case "1":
				v = ProtocolV1
			case "2":
				v = ProtocolV2
			default:
				continue
			}
			if v > selected {
				selected = v
			}
		}
	}
	if selected == ProtocolV2 && service == ServiceReceivePack {
		return ProtocolV0
	}
	return selected
}

// WriteServerVersionLine emits "version 2\n" or "version 1\n" for versions 2
// and 1 respectively and writes nothing for version 0.
func WriteServerVersionLine(ctx context.Context, w *pktline.Writer, service Service, version ProtocolVersion, limits WireLimits) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteServerVersionLine is misuse")
	}
	if w == nil {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      "version",
			Direction:  pktline.DirectionWrite,
			Field:      "Writer",
			Reason:     "nil pktline.Writer",
		}
	}
	if !service.Valid() || !version.Valid() || (service == ServiceReceivePack && version == ProtocolV2) {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      "version",
			Direction:  pktline.DirectionWrite,
			Field:      "Version",
			Reason:     fmt.Sprintf("version %s is not admitted for %s", version, service),
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, service, opt.Of(version), "version"); err != nil {
		return err
	}
	if version == ProtocolV0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}
	verLine := fmt.Sprintf("version %d", version)
	if err := preflightWritePackets(w.TotalBytes(), limits, service, version, true, "version", []int{pktline.HeaderLength + len(verLine) + 1}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase("version")
	w.SetMetadata(string(service), opt.Of(int(version)), "version")
	_, err := w.WriteText(ctx, verLine)
	return wrapProtocolError(ctx, err, service, version, true, "version", limits)
}

// DiscoverVersion inspects the peer's opening packet on r without consuming
// reference records (or consuming the opening "version 1" line when version 1
// is selected, while leaving "version 2" peeked for [ReadV2Advertisement]),
// failing with [*ProtocolError] on unknown version numbers, version 2 on
// receive-pack, unexpected control packets, or premature EOF, and surfacing
// peer "ERR " frames as [*RemoteError].
func DiscoverVersion(ctx context.Context, r *pktline.Reader, service Service, limits WireLimits) (ProtocolVersion, error) {
	if ctx == nil {
		panic("transport: nil context.Context in DiscoverVersion is misuse")
	}
	if !service.Valid() {
		return ProtocolV0, &ProtocolError{
			Service:   service,
			Phase:     "version",
			Direction: pktline.DirectionRead,
			Field:     "Service",
			Reason:    fmt.Sprintf("unsupported service %q", service),
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, service, opt.Unset[ProtocolVersion](), "version"); err != nil {
		return ProtocolV0, err
	}
	if r == nil {
		return ProtocolV0, &ProtocolError{
			Service:   service,
			Phase:     "version",
			Direction: pktline.DirectionRead,
			Field:     "Reader",
			Reason:    "nil pktline.Reader",
		}
	}
	r.SetMetadata(string(service), opt.Unset[int](), "version")
	pkt, err := r.PeekPacket(ctx)
	if err != nil {
		if errors.Is(err, io.EOF) {
			perr := &ProtocolError{
				Service:   service,
				Phase:     "version",
				Direction: pktline.DirectionRead,
				Offset:    r.TotalBytes(),
				Field:     "version",
				Reason:    "unexpected EOF before initial advertisement",
				Cause:     io.ErrUnexpectedEOF,
			}
			r.Fail(perr)
			return ProtocolV0, perr
		}
		return ProtocolV0, wrapProtocolError(ctx, err, service, ProtocolV0, false, "version", limits)
	}
	switch pkt.Kind {
	case pktline.KindFlush:
		r.SetMetadata(string(service), opt.Of(int(ProtocolV0)), "advertisement")
		return ProtocolV0, nil
	case pktline.KindDelim, pktline.KindResponseEnd:
		hdr, _ := pkt.Kind.ControlHeader()
		perr := &ProtocolError{
			Service:   service,
			Phase:     "version",
			Direction: pktline.DirectionRead,
			Field:     pkt.Kind.String(),
			PeerBytes: capPeerBytesToLimits(hdr[:], limits),
			Reason:    fmt.Sprintf("unexpected %s control packet at start of advertisement", pkt.Kind),
		}
		r.Fail(perr)
		return ProtocolV0, perr
	}

	if msg, isErr := pkt.ErrMessage(); isErr {
		_, _, err := r.ReadText(ctx, true)
		if err != nil {
			return ProtocolV0, wrapProtocolError(ctx, err, service, ProtocolV0, false, "version", limits)
		}
		return ProtocolV0, newRemoteError(pktline.RemoteSourceErrPacket, service, "version", 0, msg, pkt.Payload, nil)
	}

	line, _ := pkt.Text()
	// Note: in v0/v1 reference advertisements, the first line contains NUL or
	// "<oid> <ref>", never "version " without NUL.
	if strings.IndexByte(line, 0) < 0 && (line == "version" || strings.HasPrefix(line, "version ")) {
		verStr := strings.TrimPrefix(line, "version")
		verStr = strings.TrimPrefix(verStr, " ")
		switch verStr {
		case "1":
			if _, err := r.ReadPacket(ctx); err != nil {
				return ProtocolV0, wrapProtocolError(ctx, err, service, ProtocolV1, true, "version", limits)
			}
			r.ResetPhase("advertisement")
			r.SetMetadata(string(service), opt.Of(int(ProtocolV1)), "advertisement")
			return ProtocolV1, nil
		case "2":
			if service == ServiceReceivePack {
				perr := &ProtocolError{
					Service:    service,
					Version:    ProtocolV2,
					HasVersion: true,
					Phase:      "version",
					Direction:  pktline.DirectionRead,
					Field:      "version",
					PeerBytes:  capPeerBytesToLimits(pkt.Payload, limits),
					Reason:     "protocol version 2 is not valid for receive-pack",
				}
				r.Fail(perr)
				return ProtocolV0, perr
			}
			r.SetMetadata(string(service), opt.Of(int(ProtocolV2)), "advertisement")
			return ProtocolV2, nil
		default:
			perr := &ProtocolError{
				Service:   service,
				Phase:     "version",
				Direction: pktline.DirectionRead,
				Field:     "version",
				PeerBytes: capPeerBytesToLimits(pkt.Payload, limits),
				Reason:    fmt.Sprintf("unsupported protocol version line %q", line),
			}
			r.Fail(perr)
			return ProtocolV0, perr
		}
	}

	r.SetMetadata(string(service), opt.Of(int(ProtocolV0)), "advertisement")
	return ProtocolV0, nil
}

// Capability represents one protocol capability token (`Name` or `Name=Value`).
type Capability struct {
	Name     string
	Value    string
	HasValue bool
}

// String formats c as "name" or "name=value".
func (c Capability) String() string {
	if c.HasValue {
		return c.Name + "=" + c.Value
	}
	return c.Name
}

// CapabilityList holds an ordered list of advertised or selected protocol
// capabilities, preserving repeated values in wire order.
type CapabilityList struct {
	items []Capability
}

// NewCapabilityList constructs a [CapabilityList] from a defensive copy of items.
func NewCapabilityList(items ...Capability) CapabilityList {
	if len(items) == 0 {
		return CapabilityList{}
	}
	return CapabilityList{items: slices.Clone(items)}
}

// Len returns the number of capability entries in l.
func (l CapabilityList) Len() int { return len(l.items) }

// Items returns a defensive copy of all capabilities in wire order.
func (l CapabilityList) Items() []Capability {
	if len(l.items) == 0 {
		return nil
	}
	return slices.Clone(l.items)
}

// Has reports whether l contains at least one capability named name.
func (l CapabilityList) Has(name string) bool {
	for _, it := range l.items {
		if it.Name == name {
			return true
		}
	}
	return false
}

// Value returns the first value associated with name and true if name is
// present in l (returning ("", true) for a bare capability without '=').
func (l CapabilityList) Value(name string) (string, bool) {
	for _, it := range l.items {
		if it.Name == name {
			return it.Value, true
		}
	}
	return "", false
}

// Values returns all values associated with name in wire order (for entries
// with HasValue=true).
func (l CapabilityList) Values(name string) []string {
	var out []string
	for _, it := range l.items {
		if it.Name == name && it.HasValue {
			out = append(out, it.Value)
		}
	}
	return out
}

// Add appends a bare capability without '=' to l.
func (l *CapabilityList) Add(name string) {
	l.items = append(l.items, Capability{Name: name})
}

// AddValue appends a "name=value" capability to l.
func (l *CapabilityList) AddValue(name, value string) {
	l.items = append(l.items, Capability{Name: name, Value: value, HasValue: true})
}

// AddSymref appends a "symref=<name>:<target>" capability to l.
func (l *CapabilityList) AddSymref(name, target reference.Name) {
	l.AddValue("symref", name.String()+":"+target.String())
}

func isValidV1CapName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		ch := name[i]
		if ch <= ' ' || ch >= 0x7f || ch == '=' {
			return false
		}
	}
	return true
}

func isValidV1CapValue(val string) bool {
	for i := range len(val) {
		ch := val[i]
		if ch <= ' ' || ch >= 0x7f {
			return false
		}
	}
	return true
}

func isValidV2CapKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		ch := key[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isAlpha && !isDigit && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

func isValidV2CapValue(val string) bool {
	for i := range len(val) {
		ch := val[i]
		if ch < 0x20 || ch > 0x7e {
			return false
		}
	}
	return true
}

// ValidateAgentOrSessionID checks that val is nonempty printable ASCII without
// whitespace (0x21..0x7e) as required for agent and session-id values.
func ValidateAgentOrSessionID(field, val string, dir pktline.Direction, service Service, version ProtocolVersion, hasVersion bool, phase string) error {
	if val == "" {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  dir,
			Field:      field,
			Reason:     field + " value must be non-empty",
		}
	}
	for i := range len(val) {
		ch := val[i]
		if ch < 0x21 || ch > 0x7e {
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  dir,
				Field:      field,
				Reason:     fmt.Sprintf("%s contains whitespace or non-printable ASCII byte 0x%02x", field, ch),
			}
		}
	}
	return nil
}

// ParseV1Capabilities parses space-separated v0/v1 capability tokens while
// enforcing MaxCapabilities and MaxCapabilityBytes bounds.
func ParseV1Capabilities(
	raw string,
	allowLeadingSpace bool,
	limits WireLimits,
	dir pktline.Direction,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
	offset int64,
) (CapabilityList, error) {
	if len(raw) > limits.MaxCapabilityBytes {
		return CapabilityList{}, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  dir,
			Offset:     offset,
			Field:      "capabilities",
			Limit:      LimitCapabilityBytes,
			Bound:      int64(limits.MaxCapabilityBytes),
			Observed:   int64(len(raw)),
			Reason:     "capability byte length exceeds MaxCapabilityBytes",
		}
	}
	if allowLeadingSpace {
		raw = strings.TrimPrefix(raw, " ")
	}
	raw = strings.TrimSuffix(raw, " ")
	if raw == "" {
		return CapabilityList{}, nil
	}

	var items []Capability
	for tok := range strings.FieldsSeq(raw) {
		if len(items)+1 > limits.MaxCapabilities {
			return CapabilityList{}, &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  dir,
				Offset:     offset,
				Field:      "capabilities",
				Limit:      LimitCapabilities,
				Bound:      int64(limits.MaxCapabilities),
				Observed:   int64(len(items) + 1),
				Reason:     "capability count exceeds MaxCapabilities",
			}
		}
		name, val, hasEq := strings.Cut(tok, "=")
		if !isValidV1CapName(name) || (hasEq && !isValidV1CapValue(val)) {
			return CapabilityList{}, &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  dir,
				Offset:     offset,
				Field:      "capabilities",
				Reason:     fmt.Sprintf("malformed capability token %q", tok),
			}
		}
		if name == "agent" || name == "session-id" {
			if !hasEq {
				if dir == pktline.DirectionWrite {
					return CapabilityList{}, &ProtocolError{
						Service:    service,
						Version:    version,
						HasVersion: hasVersion,
						Phase:      phase,
						Direction:  dir,
						Offset:     offset,
						Field:      name,
						Reason:     name + " selection requires a value",
					}
				}
			} else if err := ValidateAgentOrSessionID(name, val, dir, service, version, hasVersion, phase); err != nil {
				return CapabilityList{}, err
			}
		}
		items = append(items, Capability{Name: name, Value: val, HasValue: hasEq})
	}
	return CapabilityList{items: items}, nil
}

// FormatV1Capabilities formats caps as space-separated v0/v1 tokens, enforcing
// MaxCapabilities, MaxCapabilityBytes, and token grammar before emitting bytes.
func FormatV1Capabilities(
	caps CapabilityList,
	limits WireLimits,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
) (string, error) {
	if caps.Len() > limits.MaxCapabilities {
		return "", &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "capabilities",
			Limit:      LimitCapabilities,
			Bound:      int64(limits.MaxCapabilities),
			Observed:   int64(caps.Len()),
			Reason:     "capability count exceeds MaxCapabilities",
		}
	}
	var b strings.Builder
	for i, c := range caps.items {
		if !isValidV1CapName(c.Name) || (c.HasValue && !isValidV1CapValue(c.Value)) {
			return "", &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "capabilities",
				Reason:     fmt.Sprintf("invalid capability %q", c.String()),
			}
		}
		if (c.Name == "agent" || c.Name == "session-id") && c.HasValue {
			if err := ValidateAgentOrSessionID(c.Name, c.Value, pktline.DirectionWrite, service, version, hasVersion, phase); err != nil {
				return "", err
			}
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(c.String())
		if b.Len() > limits.MaxCapabilityBytes {
			return "", &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "capabilities",
				Limit:      LimitCapabilityBytes,
				Bound:      int64(limits.MaxCapabilityBytes),
				Observed:   int64(b.Len()),
				Reason:     "formatted capabilities exceed MaxCapabilityBytes",
			}
		}
	}
	return b.String(), nil
}

// ParseWireFormat parses a wire object-format name ("sha1" or "sha256"),
// failing with [*ProtocolError] on any unknown format name.
func ParseWireFormat(name string, dir pktline.Direction, service Service, version ProtocolVersion, hasVersion bool, phase string) (object.Format, error) {
	switch name {
	case "sha1":
		return object.SHA1, nil
	case "sha256":
		return object.SHA256, nil
	default:
		return object.FormatUnset, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  dir,
			Field:      "object-format",
			Reason:     fmt.Sprintf("unknown object-format %q", name),
		}
	}
}

// FormatWireName returns the canonical wire name ("sha1" or "sha256") for f.
func FormatWireName(f object.Format) (string, error) {
	switch f {
	case object.SHA1:
		return "sha1", nil
	case object.SHA256:
		return "sha256", nil
	default:
		return "", &ProtocolError{
			Direction: pktline.DirectionWrite,
			Field:     "Format",
			Reason:    fmt.Sprintf("invalid object format %v", f),
		}
	}
}

// AdvertisedFormats extracts all advertised object-format values in wire order
// and returns the primary format (the first advertised format, defaulting to
// [object.SHA1] when object-format is absent).
func AdvertisedFormats(caps CapabilityList, dir pktline.Direction, service Service, version ProtocolVersion, hasVersion bool, phase string) ([]object.Format, object.Format, error) {
	var formats []object.Format
	for _, it := range caps.items {
		if it.Name != "object-format" {
			continue
		}
		if !it.HasValue || it.Value == "" {
			return nil, object.FormatUnset, &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  dir,
				Field:      "object-format",
				Reason:     "object-format capability missing format value",
			}
		}
		// In v2, object-format=sha1 (or space/colon list? Git advertises object-format=<algo>).
		f, err := ParseWireFormat(it.Value, dir, service, version, hasVersion, phase)
		if err != nil {
			return nil, object.FormatUnset, err
		}
		if !slices.Contains(formats, f) {
			formats = append(formats, f)
		}
	}
	if len(formats) == 0 {
		return []object.Format{object.SHA1}, object.SHA1, nil
	}
	return formats, formats[0], nil
}

// ResolveSelectedFormat resolves and validates the client's selected
// object-format capability against advertisedFormats (and optional
// requiredLocalFormat when valid), returning [*object.FormatMismatchError] when
// a known format conflicts with requiredLocalFormat or advertisedFormats and
// [*ProtocolError] for unknown format names or duplicate conflicting
// selections.
func ResolveSelectedFormat(
	advertised CapabilityList,
	selected CapabilityList,
	requiredLocalFormat object.Format,
	dir pktline.Direction,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
) (object.Format, error) {
	advFormats, primaryAdv, err := AdvertisedFormats(advertised, dir, service, version, hasVersion, phase)
	if err != nil {
		return object.FormatUnset, err
	}

	var chosen object.Format
	hasChosen := false
	for _, it := range selected.items {
		if it.Name != "object-format" {
			continue
		}
		if !it.HasValue || it.Value == "" {
			return object.FormatUnset, &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  dir,
				Field:      "object-format",
				Reason:     "selected object-format requires a format name",
			}
		}
		f, fErr := ParseWireFormat(it.Value, dir, service, version, hasVersion, phase)
		if fErr != nil {
			return object.FormatUnset, fErr
		}
		if hasChosen && f != chosen {
			return object.FormatUnset, &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  dir,
				Field:      "object-format",
				Reason:     "multiple conflicting object-format selections",
			}
		}
		chosen = f
		hasChosen = true
	}

	if hasChosen {
		if !advertised.Has("object-format") {
			if requiredLocalFormat.Valid() && chosen != requiredLocalFormat {
				return object.FormatUnset, &object.FormatMismatchError{
					Expected: requiredLocalFormat,
					Actual:   chosen,
				}
			}
			return object.FormatUnset, &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  dir,
				Field:      "object-format",
				Reason:     "object-format selected when server did not advertise object-format",
			}
		}
		if requiredLocalFormat.Valid() && chosen != requiredLocalFormat {
			return object.FormatUnset, &object.FormatMismatchError{
				Expected: requiredLocalFormat,
				Actual:   chosen,
			}
		}
		if !slices.Contains(advFormats, chosen) {
			return object.FormatUnset, &object.FormatMismatchError{
				Expected: primaryAdv,
				Actual:   chosen,
			}
		}
		return chosen, nil
	}

	if requiredLocalFormat.Valid() && primaryAdv != requiredLocalFormat {
		return object.FormatUnset, &object.FormatMismatchError{
			Expected: requiredLocalFormat,
			Actual:   primaryAdv,
		}
	}
	return primaryAdv, nil
}

func otherKnownFormat(f object.Format) object.Format {
	switch f {
	case object.SHA1:
		return object.SHA256
	case object.SHA256:
		return object.SHA1
	default:
		return object.FormatUnset
	}
}

// ParseWireID parses a full hexadecimal object ID under expected, accepting
// uppercase or lowercase hex digits, returning [*object.FormatMismatchError]
// when rawHex is a valid full hex ID of the other known hash format, and
// returning [*ProtocolError] otherwise.
func ParseWireID(
	expected object.Format,
	rawHex string,
	field string,
	dir pktline.Direction,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
	offset int64,
) (object.ID, error) {
	if !expected.Valid() {
		return object.ID{}, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  dir,
			Offset:     offset,
			Field:      field,
			Reason:     fmt.Sprintf("invalid expected object format %v", expected),
		}
	}
	if id, err := object.ParseID(expected, rawHex); err == nil {
		return id, nil
	}
	if other := otherKnownFormat(expected); other.Valid() {
		if otherID, err := object.ParseID(other, rawHex); err == nil {
			return object.ID{}, &object.FormatMismatchError{
				Expected: expected,
				Actual:   other,
				ID:       otherID,
			}
		}
	}
	return object.ID{}, &ProtocolError{
		Service:    service,
		Version:    version,
		HasVersion: hasVersion,
		Phase:      phase,
		Direction:  dir,
		Offset:     offset,
		Field:      field,
		Reason:     fmt.Sprintf("invalid %s hexadecimal object id %q", expected, rawHex),
	}
}

// FormatWireID validates id against expected and returns its canonical
// lowercase full hexadecimal representation, failing with
// [*object.FormatMismatchError] ahead of [*ProtocolError] when id belongs to
// the other known hash format.
func FormatWireID(
	expected object.Format,
	id object.ID,
	field string,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
) (string, error) {
	if !expected.Valid() {
		return "", &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      field,
			Reason:     fmt.Sprintf("invalid expected object format %v", expected),
		}
	}
	if id.Format().Valid() && id.Format() != expected {
		return "", &object.FormatMismatchError{
			Expected: expected,
			Actual:   id.Format(),
			ID:       id,
		}
	}
	if !id.Format().Valid() {
		return "", &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      field,
			Reason:     "unset object id",
		}
	}
	return id.String(), nil
}

func checkIDFormat(expected object.Format, id object.ID) error {
	if expected.Valid() && id.Format().Valid() && id.Format() != expected {
		return &object.FormatMismatchError{
			Expected: expected,
			Actual:   id.Format(),
			ID:       id,
		}
	}
	return nil
}

func checkIDSliceFormat(expected object.Format, ids []object.ID) error {
	if !expected.Valid() {
		return nil
	}
	for _, id := range ids {
		if err := checkIDFormat(expected, id); err != nil {
			return err
		}
	}
	return nil
}

func textPacketWireLength(line string) int {
	return pktline.HeaderLength + len(line) + 1
}

func dataPacketWireLength(payloadLen int) int {
	return pktline.HeaderLength + payloadLen
}

// preflightWritePackets checks that every packet wire length in wireLens fits
// within limits.MaxPacketLength, limits.MaxPhasePackets, and
// limits.MaxTotalBytes (starting at baseOffset) BEFORE a single byte is written
// onto w.
func preflightWritePackets(
	baseOffset int64,
	limits WireLimits,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
	wireLens []int,
) error {
	pktCount := int64(len(wireLens))
	if pktCount > limits.MaxPhasePackets {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Offset:     baseOffset,
			Field:      "phase-packets",
			Limit:      LimitPhasePackets,
			Bound:      limits.MaxPhasePackets,
			Observed:   pktCount,
			Reason:     "phase packet limit exceeded",
		}
	}
	maxPkt := limits.MaxPacketLength
	var sum int64
	for _, wl := range wireLens {
		if wl > maxPkt || wl > pktline.MaxPacketLength {
			bound := int64(min(maxPkt, pktline.MaxPacketLength))
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Offset:     baseOffset + sum,
				Field:      "pkt-len",
				Limit:      LimitPacketLength,
				Bound:      bound,
				Observed:   int64(wl),
				Reason:     "packet length exceeds maximum",
			}
		}
		sum += int64(wl)
		if baseOffset+sum > limits.MaxTotalBytes {
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Offset:     baseOffset,
				Field:      "total-bytes",
				Limit:      LimitTotalBytes,
				Bound:      limits.MaxTotalBytes,
				Observed:   baseOffset + sum,
				Reason:     "total byte limit exceeded",
			}
		}
	}
	return nil
}

// ValidateWireRefName checks that raw is "HEAD" or a valid "refs/..." wire
// reference name under the reference-name contract.
func ValidateWireRefName(
	raw string,
	field string,
	dir pktline.Direction,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
	offset int64,
) (reference.Name, error) {
	if raw == "HEAD" {
		return reference.MustNewName("HEAD"), nil
	}
	if !strings.HasPrefix(raw, "refs/") || len(raw) <= len("refs/") || !isValidWireRefsPath(raw) {
		return reference.Name{}, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: hasVersion,
			Phase:      phase,
			Direction:  dir,
			Offset:     offset,
			Field:      field,
			Reason:     fmt.Sprintf("invalid wire reference name %q", raw),
		}
	}
	return reference.MustNewName(raw), nil
}

func isValidWireRefsPath(raw string) bool {
	if _, err := reference.NewName(raw); err != nil {
		return false
	}
	if !files.IsSafeRelativeRefPath(raw) {
		return false
	}
	if raw == "@" || strings.HasSuffix(raw, ".") || strings.IndexByte(raw, '/') <= 0 {
		return false
	}
	for i := range len(raw) {
		ch := raw[i]
		if ch <= 0x20 || ch == 0x7f {
			return false
		}
		switch ch {
		case ':', '?', '[', '\\', '^', '~', '*':
			return false
		case '.':
			if i > 0 && raw[i-1] == '.' {
				return false
			}
		case '{':
			if i > 0 && raw[i-1] == '@' {
				return false
			}
		}
	}
	return true
}

// ValidateClientCapabilities checks that every capability selected by a client
// was advertised by the server and uses a valid client-supplied value rather
// than an unadvertised feature or invalid informational value.
func ValidateClientCapabilities(
	advertised CapabilityList,
	selected CapabilityList,
	dir pktline.Direction,
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	phase string,
) error {
	for _, sel := range selected.items {
		if !advertised.Has(sel.Name) {
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: hasVersion,
				Phase:      phase,
				Direction:  dir,
				Field:      sel.Name,
				Reason:     fmt.Sprintf("selected capability %q was not advertised by server", sel.Name),
			}
		}
		switch sel.Name {
		case "agent", "session-id":
			if !sel.HasValue {
				return &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: hasVersion,
					Phase:      phase,
					Direction:  dir,
					Field:      sel.Name,
					Reason:     sel.Name + " selection requires a value",
				}
			}
			if err := ValidateAgentOrSessionID(sel.Name, sel.Value, dir, service, version, hasVersion, phase); err != nil {
				return err
			}
		case "object-format":
			if !sel.HasValue {
				return &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: hasVersion,
					Phase:      phase,
					Direction:  dir,
					Field:      sel.Name,
					Reason:     "object-format selection requires a value",
				}
			}
			if _, err := ParseWireFormat(sel.Value, dir, service, version, hasVersion, phase); err != nil {
				return err
			}
		case "server-option":
			if version != ProtocolV2 || !sel.HasValue {
				return &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: hasVersion,
					Phase:      phase,
					Direction:  dir,
					Field:      sel.Name,
					Reason:     "server-option requires protocol v2 and a value",
				}
			}
		case "promisor-remote":
			if version != ProtocolV2 || !sel.HasValue || sel.Value == "" {
				return &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: hasVersion,
					Phase:      phase,
					Direction:  dir,
					Field:      sel.Name,
					Reason:     "promisor-remote selection requires protocol v2 and non-empty accepted names",
				}
			}
		default:
			if sel.HasValue {
				return &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: hasVersion,
					Phase:      phase,
					Direction:  dir,
					Field:      sel.Name,
					Reason:     fmt.Sprintf("capability %q does not accept a client value", sel.Name),
				}
			}
		}
	}
	return nil
}
