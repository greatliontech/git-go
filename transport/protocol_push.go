package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
)

// PushCommand represents one receive-pack reference update command (`<old-oid>
// <new-oid> <ref>`), where a null Old requests creation and a null New requests
// deletion.
type PushCommand struct {
	Old object.ID
	New object.ID
	Ref reference.Name
}

// IsCreation reports whether c creates a new reference (`Old.IsNull()`).
func (c PushCommand) IsCreation() bool { return c.Old.IsNull() && !c.New.IsNull() }

// IsDeletion reports whether c deletes an existing reference (`New.IsNull()`).
func (c PushCommand) IsDeletion() bool { return !c.Old.IsNull() && c.New.IsNull() }

// PushFeatures holds selected receive-pack wire capabilities; hash format
// negotiation is carried on [PushRequest.Format].
type PushFeatures struct {
	ReportStatus   bool
	ReportStatusV2 bool
	Quiet          bool
	Atomic         bool
	PushOptions    bool
	SideBand64k    bool
	OFSDelta       bool
	Agent          string
	SessionID      string
}

func pushFeaturesToCapabilities(f PushFeatures) CapabilityList {
	var c CapabilityList
	if f.ReportStatus {
		c.Add("report-status")
	}
	if f.ReportStatusV2 {
		c.Add("report-status-v2")
	}
	if f.Quiet {
		c.Add("quiet")
	}
	if f.Atomic {
		c.Add("atomic")
	}
	if f.PushOptions {
		c.Add("push-options")
	}
	if f.SideBand64k {
		c.Add("side-band-64k")
	}
	if f.OFSDelta {
		c.Add("ofs-delta")
	}
	if f.Agent != "" {
		c.AddValue("agent", f.Agent)
	}
	if f.SessionID != "" {
		c.AddValue("session-id", f.SessionID)
	}
	return c
}

func buildPushCapabilities(req PushRequest, advertised CapabilityList) CapabilityList {
	c := pushFeaturesToCapabilities(req.Features)
	if advertised.Has("object-format") && req.Format.Valid() {
		_, primaryAdv, err := AdvertisedFormats(advertised, pktline.DirectionWrite, ServiceReceivePack, ProtocolV0, true, "push-commands")
		if err == nil && (req.Format == object.SHA256 || primaryAdv != req.Format) {
			if wireFmt, fErr := FormatWireName(req.Format); fErr == nil {
				c.AddValue("object-format", wireFmt)
			}
		}
	}
	return c
}

func parsePushFeaturesFromCapabilities(caps CapabilityList, dir pktline.Direction, version ProtocolVersion, phase string) (PushFeatures, error) {
	var f PushFeatures
	for _, it := range caps.items {
		switch it.Name {
		case "report-status":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "report-status takes no value"}
			}
			f.ReportStatus = true
		case "report-status-v2":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "report-status-v2 takes no value"}
			}
			f.ReportStatusV2 = true
		case "quiet":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "quiet takes no value"}
			}
			f.Quiet = true
		case "atomic":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "atomic takes no value"}
			}
			f.Atomic = true
		case "push-options":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "push-options takes no value"}
			}
			f.PushOptions = true
		case "side-band-64k":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "side-band-64k takes no value"}
			}
			f.SideBand64k = true
		case "ofs-delta":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "ofs-delta takes no value"}
			}
			f.OFSDelta = true
		case "object-format":
			if !it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "object-format requires value"}
			}
			if _, err := ParseWireFormat(it.Value, dir, ServiceReceivePack, version, true, phase); err != nil {
				return f, err
			}
		case "agent":
			if !it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "agent requires value"}
			}
			if err := ValidateAgentOrSessionID("agent", it.Value, dir, ServiceReceivePack, version, true, phase); err != nil {
				return f, err
			}
			f.Agent = it.Value
		case "session-id":
			if !it.HasValue {
				return f, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "session-id requires value"}
			}
			if err := ValidateAgentOrSessionID("session-id", it.Value, dir, ServiceReceivePack, version, true, phase); err != nil {
				return f, err
			}
			f.SessionID = it.Value
		default:
			return f, &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  dir,
				Field:      it.Name,
				Reason:     fmt.Sprintf("unknown or unselectable push capability %q", it.Name),
			}
		}
	}
	return f, nil
}

// ValidatePushCertNonce validates that nonce is 1..255 ASCII bytes drawn
// exclusively from 0-9, A-Z, a-z, '-', '.', '/', '+', '=', and '_'.
func ValidatePushCertNonce(nonce string, dir pktline.Direction, service Service, version ProtocolVersion, phase string) error {
	if len(nonce) == 0 || len(nonce) > 255 {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Field:      "push-cert",
			Reason:     fmt.Sprintf("push-cert nonce length %d outside [1, 255]", len(nonce)),
		}
	}
	for i := range len(nonce) {
		ch := nonce[i]
		ok := (ch >= '0' && ch <= '9') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= 'a' && ch <= 'z') ||
			ch == '-' || ch == '.' || ch == '/' || ch == '+' || ch == '=' || ch == '_'
		if !ok {
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  dir,
				Field:      "push-cert",
				Reason:     fmt.Sprintf("push-cert nonce contains forbidden byte 0x%02x", ch),
			}
		}
	}
	return nil
}

// PushCertificate is an immutable, validated v0.1 push certificate holding the
// parsed headers, commands, exact signed payload bytes, and exact detached
// signature bytes, constructed via [ParsePushCertificate] or
// [NewPushCertificate].
type PushCertificate struct {
	version         string
	pusher          string
	pushee          string
	hasPushee       bool
	nonce           string
	pushOptions     []string
	commands        []PushCommand
	signedPayload   []byte
	sig             []byte
	signatureFormat signature.Format
}

// IsZero reports whether c is the zero-value [PushCertificate].
func (c PushCertificate) IsZero() bool { return len(c.signedPayload) == 0 }

// Version returns the certificate version string (`"0.1"`).
func (c PushCertificate) Version() string { return c.version }

// Pusher returns the `pusher` header value.
func (c PushCertificate) Pusher() string { return c.pusher }

// Pushee returns the optional `pushee` header value and true if present.
func (c PushCertificate) Pushee() (string, bool) { return c.pushee, c.hasPushee }

// Nonce returns the `nonce` header value.
func (c PushCertificate) Nonce() string { return c.nonce }

// PushOptions returns a defensive copy of the certified `push-option` header values.
func (c PushCertificate) PushOptions() []string { return slices.Clone(c.pushOptions) }

// Commands returns a defensive copy of the certified push commands.
func (c PushCertificate) Commands() []PushCommand { return slices.Clone(c.commands) }

// SignedPayload returns a defensive copy of the exact signed payload bytes
// through the final command LF.
func (c PushCertificate) SignedPayload() []byte { return slices.Clone(c.signedPayload) }

// Signature returns a defensive copy of the exact detached signature armor bytes.
func (c PushCertificate) Signature() []byte { return slices.Clone(c.sig) }

// SignatureFormat returns the detected [signature.Format] of the detached signature.
func (c PushCertificate) SignatureFormat() signature.Format { return c.signatureFormat }

// WireBytes returns the concatenated signed payload and detached signature bytes.
func (c PushCertificate) WireBytes() []byte {
	out := make([]byte, 0, len(c.signedPayload)+len(c.sig))
	out = append(out, c.signedPayload...)
	out = append(out, c.sig...)
	return out
}

// NewPushCertificate formats a version 0.1 push certificate payload from
// structured fields and validates its combined payload and detached signature
// via [ParsePushCertificate] so SignedPayload and Commands are always
// consistent.
func NewPushCertificate(
	format object.Format,
	pusher string,
	pushee string,
	hasPushee bool,
	nonce string,
	pushOptions []string,
	commands []PushCommand,
	sig []byte,
	formats []signature.Format,
	version ProtocolVersion,
) (PushCertificate, error) {
	payload, err := FormatPushCertificatePayload(format, pusher, pushee, hasPushee, nonce, pushOptions, commands, version)
	if err != nil {
		return PushCertificate{}, err
	}
	full := make([]byte, 0, len(payload)+len(sig))
	full = append(full, payload...)
	full = append(full, sig...)
	return ParsePushCertificate(full, format, formats, pktline.DirectionWrite, version)
}

// FormatPushCertificatePayload formats the exact signed byte sequence of a
// version 0.1 push certificate through the final command LF (before detached
// signature attachment).
func FormatPushCertificatePayload(
	format object.Format,
	pusher string,
	pushee string,
	hasPushee bool,
	nonce string,
	pushOptions []string,
	commands []PushCommand,
	version ProtocolVersion,
) ([]byte, error) {
	const phase = "push-cert"
	if !format.Valid() {
		return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	for _, cmd := range commands {
		if err := checkIDFormat(format, cmd.Old); err != nil {
			return nil, err
		}
		if err := checkIDFormat(format, cmd.New); err != nil {
			return nil, err
		}
	}
	if pusher == "" || strings.ContainsAny(pusher, "\x00\n") {
		return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Pusher", Reason: "pusher must be non-empty without NUL or LF"}
	}
	if hasPushee && strings.ContainsAny(pushee, "\x00\n") {
		return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Pushee", Reason: "pushee must not contain NUL or LF"}
	}
	if err := ValidatePushCertNonce(nonce, pktline.DirectionWrite, ServiceReceivePack, version, phase); err != nil {
		return nil, err
	}
	for _, opt := range pushOptions {
		if strings.ContainsAny(opt, "\x00\n") {
			return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "PushOptions", Reason: "push-option must not contain NUL or LF"}
		}
	}
	if len(commands) == 0 {
		return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Commands", Reason: "push certificate requires at least one command"}
	}
	var b bytes.Buffer
	b.WriteString("certificate version 0.1\n")
	b.WriteString("pusher ")
	b.WriteString(pusher)
	b.WriteByte('\n')
	if hasPushee {
		b.WriteString("pushee ")
		b.WriteString(pushee)
		b.WriteByte('\n')
	}
	b.WriteString("nonce ")
	b.WriteString(nonce)
	b.WriteByte('\n')
	for _, opt := range pushOptions {
		b.WriteString("push-option ")
		b.WriteString(opt)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	for _, cmd := range commands {
		oldHex, newHex, err := validatePushCommand(format, cmd, pktline.DirectionWrite, version, phase, 0)
		if err != nil {
			return nil, err
		}
		b.WriteString(oldHex)
		b.WriteByte(' ')
		b.WriteString(newHex)
		b.WriteByte(' ')
		b.WriteString(cmd.Ref.String())
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// ParsePushCertificate parses raw push-certificate content bytes against
// expected format and open signature formats (defaulting to
// [signature.DefaultFormats] when empty), preserving the exact SignedPayload
// and detached Signature byte slices without normalization.
func ParsePushCertificate(
	raw []byte,
	format object.Format,
	formats []signature.Format,
	dir pktline.Direction,
	version ProtocolVersion,
) (PushCertificate, error) {
	const phase = "push-cert"
	if !format.Valid() {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "Format", Reason: "invalid format"}
	}
	if err := signature.ValidateFormats(formats...); err != nil {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "SignatureFormats", Reason: err.Error(), Cause: err}
	}
	activeFormats := formats
	if len(activeFormats) == 0 {
		activeFormats = signature.DefaultFormats()
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "push-cert", Reason: "NUL byte in push certificate"}
	}

	readLine := func(pos int) (string, int, bool) {
		nl := bytes.IndexByte(raw[pos:], '\n')
		if nl < 0 {
			return "", pos, false
		}
		return string(raw[pos : pos+nl]), pos + nl + 1, true
	}

	pos := 0
	verLine, next, ok := readLine(pos)
	if !ok || verLine != "certificate version 0.1" {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "certificate version", Reason: "missing or unsupported push certificate version header"}
	}
	pos = next

	pusherLine, next, ok := readLine(pos)
	if !ok || !strings.HasPrefix(pusherLine, "pusher ") || len(pusherLine) <= len("pusher ") {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "pusher", Reason: "missing or malformed pusher header"}
	}
	pusher := strings.TrimPrefix(pusherLine, "pusher ")
	pos = next

	var pushee string
	hasPushee := false
	line, next, ok := readLine(pos)
	if !ok {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "nonce", Reason: "truncated push certificate headers"}
	}
	if strings.HasPrefix(line, "pushee ") {
		pushee = strings.TrimPrefix(line, "pushee ")
		hasPushee = true
		pos = next
		line, next, ok = readLine(pos)
		if !ok {
			return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "nonce", Reason: "missing nonce header after pushee"}
		}
	}

	if !strings.HasPrefix(line, "nonce ") {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "nonce", Reason: "missing nonce header"}
	}
	nonce := strings.TrimPrefix(line, "nonce ")
	if err := ValidatePushCertNonce(nonce, dir, ServiceReceivePack, version, phase); err != nil {
		return PushCertificate{}, err
	}
	pos = next

	var pushOpts []string
	for {
		hdrLine, hdrNext, hdrOK := readLine(pos)
		if !hdrOK {
			return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "push-cert", Reason: "missing blank line separator in push certificate"}
		}
		pos = hdrNext
		if hdrLine == "" {
			break
		}
		if !strings.HasPrefix(hdrLine, "push-option ") {
			return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "push-option", Reason: fmt.Sprintf("unexpected push certificate header %q", hdrLine)}
		}
		pushOpts = append(pushOpts, strings.TrimPrefix(hdrLine, "push-option "))
	}

	var cmds []PushCommand
	sigStart := -1
	for pos < len(raw) {
		lineStart := pos
		cmdLine, cmdNext, cmdOK := readLine(pos)
		if !cmdOK {
			return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "push-cert", Reason: "unterminated line in push certificate body"}
		}
		if signature.HasMarkerPrefix(strings.TrimSuffix(cmdLine, "\r"), activeFormats...) {
			sigStart = lineStart
			break
		}
		cmd, err := parsePushCommandLine(format, cmdLine, dir, version, phase, int64(lineStart))
		if err != nil {
			return PushCertificate{}, err
		}
		cmds = append(cmds, cmd)
		pos = cmdNext
	}

	if len(cmds) == 0 {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "commands", Reason: "push certificate contains no commands"}
	}
	if sigStart < 0 {
		return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "signature", Reason: "push certificate missing detached signature"}
	}

	sigBytes := raw[sigStart:]
	sigFmt, err := validateDetachedCertSignature(sigBytes, activeFormats, dir, version, phase)
	if err != nil {
		return PushCertificate{}, err
	}

	return PushCertificate{
		version:         "0.1",
		pusher:          pusher,
		pushee:          pushee,
		hasPushee:       hasPushee,
		nonce:           nonce,
		pushOptions:     pushOpts,
		commands:        cmds,
		signedPayload:   slices.Clone(raw[:sigStart]),
		sig:             slices.Clone(sigBytes),
		signatureFormat: sigFmt,
	}, nil
}

func validateDetachedCertSignature(sigBytes []byte, formats []signature.Format, dir pktline.Direction, version ProtocolVersion, phase string) (signature.Format, error) {
	if len(sigBytes) == 0 || sigBytes[len(sigBytes)-1] != '\n' {
		return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "signature", Reason: "detached signature lines must terminate with LF"}
	}
	sigFmt, ok := signature.DetectFormat(sigBytes, formats...)
	if !ok {
		return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "signature", Reason: "unrecognized detached signature opening marker"}
	}
	blocks := sigFmt.ArmorBlocks()
	var closeMarker string
	firstLine, _, _ := strings.Cut(string(sigBytes), "\n")
	firstTrim := strings.TrimSuffix(firstLine, "\r")
	for _, b := range blocks {
		if strings.HasPrefix(firstTrim, b.OpenMarker) {
			closeMarker = b.CloseMarker
			break
		}
	}
	inBlock := true
	for pos := len(firstLine) + 1; pos < len(sigBytes); {
		nl := bytes.IndexByte(sigBytes[pos:], '\n')
		if nl < 0 {
			return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "signature", Reason: "signature line missing LF"}
		}
		line := strings.TrimSuffix(string(sigBytes[pos:pos+nl]), "\r")
		pos += nl + 1
		if inBlock {
			if line == closeMarker {
				inBlock = false
			} else if signature.HasMarkerPrefix(line, formats...) {
				return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "signature", Reason: "nested opening signature armor marker inside detached signature"}
			}
		} else if strings.TrimSpace(line) != "" {
			return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "signature", Reason: "trailing content after detached signature armor"}
		}
	}
	if inBlock {
		return nil, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "signature", Reason: "detached signature missing closing armor marker"}
	}
	return sigFmt, nil
}

func validatePushCommand(format object.Format, cmd PushCommand, dir pktline.Direction, version ProtocolVersion, phase string, offset int64) (string, string, error) {
	oldHex, err := FormatWireID(format, cmd.Old, "Old", ServiceReceivePack, version, true, phase)
	if err != nil {
		return "", "", err
	}
	newHex, err := FormatWireID(format, cmd.New, "New", ServiceReceivePack, version, true, phase)
	if err != nil {
		return "", "", err
	}
	if cmd.Old.IsNull() && cmd.New.IsNull() {
		return "", "", &ProtocolError{
			Service:    ServiceReceivePack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Offset:     offset,
			Field:      "command",
			Reason:     "push command old and new object ids must not both be null",
		}
	}
	if _, err := ValidateWireRefName(cmd.Ref.String(), "Ref", dir, ServiceReceivePack, version, true, phase, offset); err != nil {
		return "", "", err
	}
	return oldHex, newHex, nil
}

func parsePushCommandLine(format object.Format, line string, dir pktline.Direction, version ProtocolVersion, phase string, offset int64) (PushCommand, error) {
	oldHex, rest, ok1 := strings.Cut(line, " ")
	newHex, rawRef, ok2 := strings.Cut(rest, " ")
	if !ok1 || !ok2 {
		return PushCommand{}, &ProtocolError{
			Service:    ServiceReceivePack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Offset:     offset,
			Field:      "command",
			Reason:     fmt.Sprintf("malformed push command %q", line),
		}
	}
	oldID, err := ParseWireID(format, oldHex, "Old", dir, ServiceReceivePack, version, true, phase, offset)
	if err != nil {
		return PushCommand{}, err
	}
	newID, err := ParseWireID(format, newHex, "New", dir, ServiceReceivePack, version, true, phase, offset)
	if err != nil {
		return PushCommand{}, err
	}
	if oldID.IsNull() && newID.IsNull() {
		return PushCommand{}, &ProtocolError{
			Service:    ServiceReceivePack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Offset:     offset,
			Field:      "command",
			Reason:     "push command old and new object ids must not both be null",
		}
	}
	refName, err := ValidateWireRefName(rawRef, "Ref", dir, ServiceReceivePack, version, true, phase, offset)
	if err != nil {
		return PushCommand{}, err
	}
	return PushCommand{Old: oldID, New: newID, Ref: refName}, nil
}

// PushRequest represents a decoded or outgoing receive-pack request (commands
// or push certificate + optional push-options), preceding any unframed pack.
type PushRequest struct {
	Empty       bool
	Format      object.Format
	Shallow     []object.ID
	Commands    []PushCommand
	Features    PushFeatures
	PushOptions []string
	Certificate *PushCertificate
}

// EffectiveCommands returns the certified commands when r.Certificate is
// non-nil, and r.Commands otherwise.
func (r PushRequest) EffectiveCommands() []PushCommand {
	if r.Certificate != nil {
		return r.Certificate.Commands()
	}
	return slices.Clone(r.Commands)
}

// NeedsPack reports whether an unframed pack follows req on the wire (true iff
// at least one command has a nonzero New ID).
func (r PushRequest) NeedsPack() bool {
	cmds := r.Commands
	if r.Certificate != nil {
		cmds = r.Certificate.commands
	}
	for _, cmd := range cmds {
		if !cmd.New.IsNull() {
			return true
		}
	}
	return false
}

// WritePushRequest validates and encodes req onto w (commands or push-cert +
// optional push-options), stopping right where the caller writes the unframed
// pack when [PushRequest.NeedsPack] is true.
func WritePushRequest(
	ctx context.Context,
	w *pktline.Writer,
	req PushRequest,
	advertised CapabilityList,
	formats []signature.Format,
	version ProtocolVersion,
	limits WireLimits,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in WritePushRequest is misuse")
	}
	const phase = "push-commands"
	if !req.Format.Valid() {
		return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	// Check local IDs and format compatibility FIRST so FormatMismatchError always
	// precedes ProtocolError.
	if err := checkIDSliceFormat(req.Format, req.Shallow); err != nil {
		return err
	}
	for _, cmd := range req.Commands {
		if err := checkIDFormat(req.Format, cmd.Old); err != nil {
			return err
		}
		if err := checkIDFormat(req.Format, cmd.New); err != nil {
			return err
		}
	}
	if req.Certificate != nil {
		for _, cmd := range req.Certificate.commands {
			if err := checkIDFormat(req.Format, cmd.Old); err != nil {
				return err
			}
			if err := checkIDFormat(req.Format, cmd.New); err != nil {
				return err
			}
		}
	}
	if len(req.PushOptions) > 0 {
		req.Features.PushOptions = true
	}
	selCaps := buildPushCapabilities(req, advertised)
	if !req.Empty {
		if _, fErr := ResolveSelectedFormat(advertised, selCaps, req.Format, pktline.DirectionWrite, ServiceReceivePack, version, true, phase); fErr != nil {
			var fme *object.FormatMismatchError
			if errors.As(fErr, &fme) {
				return fErr
			}
		}
	}

	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceReceivePack, opt.Of(version), phase); err != nil {
		return err
	}
	if version != ProtocolV0 && version != ProtocolV1 {
		return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Version", Reason: fmt.Sprintf("receive-pack does not admit version %s", version)}
	}
	if w == nil {
		return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}

	if req.Empty {
		if len(req.Shallow) > 0 || len(req.Commands) > 0 || req.Certificate != nil || len(req.PushOptions) > 0 {
			return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Empty", Reason: "empty push must carry no shallow, commands, certificate, or options"}
		}
		if err := preflightWritePackets(w.TotalBytes(), limits, ServiceReceivePack, version, true, phase, []int{pktline.HeaderLength}); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		w.ResetPhase(phase)
		w.SetMetadata(string(ServiceReceivePack), opt.Of(int(version)), phase)
		return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceReceivePack, version, true, phase, limits)
	}

	for _, shID := range req.Shallow {
		if _, err := FormatWireID(req.Format, shID, "Shallow", ServiceReceivePack, version, true, phase); err != nil {
			return err
		}
		if shID.IsNull() {
			return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Shallow", Reason: "null shallow id"}
		}
	}

	if _, err := ResolveSelectedFormat(advertised, selCaps, req.Format, pktline.DirectionWrite, ServiceReceivePack, version, true, phase); err != nil {
		return err
	}
	if err := ValidateClientCapabilities(advertised, selCaps, pktline.DirectionWrite, ServiceReceivePack, version, true, phase); err != nil {
		return err
	}
	for _, opt := range req.PushOptions {
		if strings.ContainsAny(opt, "\x00\n") {
			return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "PushOptions", Reason: "push-option must not contain NUL or LF"}
		}
	}

	var certWireBytes []byte
	if req.Certificate != nil {
		if len(req.Commands) > 0 {
			return &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "Commands",
				Reason:     "unsigned commands must not accompany a push certificate",
				Cause:      &CertificateMismatchError{Field: "Commands", Reason: "unsigned commands beside push certificate"},
			}
		}
		if req.Certificate.IsZero() {
			return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Certificate", Reason: "uninitialized empty PushCertificate"}
		}
		advNonce, hasAdvNonce := advertised.Value("push-cert")
		if !hasAdvNonce {
			return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "push-cert", Reason: "server did not advertise push-cert=<nonce>"}
		}
		if err := ValidatePushCertNonce(advNonce, pktline.DirectionWrite, ServiceReceivePack, version, phase); err != nil {
			return err
		}
		certWireBytes = req.Certificate.WireBytes()
		parsedCert, cErr := ParsePushCertificate(certWireBytes, req.Format, formats, pktline.DirectionWrite, version)
		if cErr != nil {
			return cErr
		}
		if len(parsedCert.pushOptions) > 0 && !req.Features.PushOptions {
			return &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "push-options",
				Reason:     "certified push-option headers require negotiated push-options",
				Cause:      &CertificateMismatchError{Field: "push-options", Reason: "certified push-option without negotiated push-options"},
			}
		}
		if req.Features.PushOptions && !slices.Equal(req.PushOptions, parsedCert.pushOptions) {
			return &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "push-options",
				Reason:     "outer push-options do not match certified push-option headers",
				Cause:      &CertificateMismatchError{Field: "push-options", Reason: "outer push-options mismatch certified push-option headers"},
			}
		}
		for _, cmd := range parsedCert.commands {
			if cmd.IsDeletion() && !advertised.Has("delete-refs") {
				return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "delete-refs", Reason: "deletion command requires advertised delete-refs"}
			}
		}
	} else {
		if len(req.Commands) == 0 {
			return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Commands", Reason: "non-empty unsigned push requires at least one command"}
		}
		for _, cmd := range req.Commands {
			if _, _, err := validatePushCommand(req.Format, cmd, pktline.DirectionWrite, version, phase, 0); err != nil {
				return err
			}
			if cmd.IsDeletion() && !advertised.Has("delete-refs") {
				return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "delete-refs", Reason: "deletion command requires advertised delete-refs"}
			}
		}
	}

	capsWire, err := FormatV1Capabilities(selCaps, limits, ServiceReceivePack, version, true, phase)
	if err != nil {
		return err
	}

	// Preflight-check every packet in push-commands and push-options BEFORE writing
	// any bytes.
	var cmdWireLens []int
	for _, shID := range req.Shallow {
		cmdWireLens = append(cmdWireLens, textPacketWireLength("shallow "+shID.String()))
	}
	if req.Certificate != nil {
		cmdWireLens = append(cmdWireLens, textPacketWireLength("push-cert\x00"+capsWire))
		for pos := 0; pos < len(certWireBytes); {
			nl := bytes.IndexByte(certWireBytes[pos:], '\n')
			chunkLen := nl + 1
			pos += chunkLen
			cmdWireLens = append(cmdWireLens, dataPacketWireLength(chunkLen))
		}
		cmdWireLens = append(cmdWireLens, textPacketWireLength("push-cert-end"))
		cmdWireLens = append(cmdWireLens, pktline.HeaderLength)
	} else {
		for i, cmd := range req.Commands {
			line := cmd.Old.String() + " " + cmd.New.String() + " " + cmd.Ref.String()
			if i == 0 {
				line += "\x00" + capsWire
			}
			cmdWireLens = append(cmdWireLens, textPacketWireLength(line))
		}
		cmdWireLens = append(cmdWireLens, pktline.HeaderLength)
	}

	baseOff := w.TotalBytes()
	if err := preflightWritePackets(baseOff, limits, ServiceReceivePack, version, true, phase, cmdWireLens); err != nil {
		return err
	}
	if req.Features.PushOptions {
		var cmdSum int64
		for _, wl := range cmdWireLens {
			cmdSum += int64(wl)
		}
		optWireLens := make([]int, 0, len(req.PushOptions)+1)
		for _, opt := range req.PushOptions {
			optWireLens = append(optWireLens, dataPacketWireLength(len(opt)))
		}
		optWireLens = append(optWireLens, pktline.HeaderLength)
		if err := preflightWritePackets(baseOff+cmdSum, limits, ServiceReceivePack, version, true, "push-options", optWireLens); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceReceivePack), opt.Of(int(version)), phase)
	for _, shID := range req.Shallow {
		if _, err := w.WriteText(ctx, "shallow "+shID.String()); err != nil {
			return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
		}
	}

	if req.Certificate != nil {
		if _, err := w.WriteText(ctx, "push-cert\x00"+capsWire); err != nil {
			return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
		}
		for pos := 0; pos < len(certWireBytes); {
			nl := bytes.IndexByte(certWireBytes[pos:], '\n')
			chunk := certWireBytes[pos : pos+nl+1]
			pos += nl + 1
			if _, err := w.WriteData(ctx, chunk); err != nil {
				return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
			}
		}
		if _, err := w.WriteText(ctx, "push-cert-end"); err != nil {
			return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
		}
		if err := w.WriteFlush(ctx); err != nil {
			return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
		}
	} else {
		for i, cmd := range req.Commands {
			line := cmd.Old.String() + " " + cmd.New.String() + " " + cmd.Ref.String()
			if i == 0 {
				line += "\x00" + capsWire
			}
			if _, err := w.WriteText(ctx, line); err != nil {
				return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
			}
		}
		if err := w.WriteFlush(ctx); err != nil {
			return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
		}
	}

	if req.Features.PushOptions {
		w.ResetPhase("push-options")
		for _, opt := range req.PushOptions {
			if _, err := w.WriteTextRaw(ctx, opt); err != nil {
				return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, "push-options", limits)
			}
		}
		if err := w.WriteFlush(ctx); err != nil {
			return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, "push-options", limits)
		}
	}
	return nil
}

// ReadPushRequest decodes a receive-pack request (optional shallow lines,
// unsigned command list or push-cert envelope, and optional push-options
// section) from r.
func ReadPushRequest(
	ctx context.Context,
	r *pktline.Reader,
	advertised CapabilityList,
	expectedFormat object.Format,
	formats []signature.Format,
	version ProtocolVersion,
	limits WireLimits,
) (PushRequest, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadPushRequest is misuse")
	}
	const phase = "push-commands"
	if expectedFormat != object.FormatUnset && !expectedFormat.Valid() {
		return PushRequest{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := signature.ValidateFormats(formats...); err != nil {
		return PushRequest{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "SignatureFormats", Reason: err.Error(), Cause: err}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceReceivePack, opt.Of(version), phase); err != nil {
		return PushRequest{}, err
	}
	if r == nil {
		return PushRequest{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return PushRequest{}, err
	}

	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceReceivePack), opt.Of(int(version)), phase)

	out := PushRequest{Format: expectedFormat}
	sawCommands := false

	type rawShallow struct {
		hex string
		off int64
	}
	var pendingShallow []rawShallow
	resolvePendingShallow := func(fmtVal object.Format) error {
		for _, ps := range pendingShallow {
			shID, idErr := ParseWireID(fmtVal, ps.hex, "shallow", pktline.DirectionRead, ServiceReceivePack, version, true, phase, ps.off)
			if idErr != nil {
				return idErr
			}
			if shID.IsNull() {
				return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: ps.off, Field: "shallow", Reason: "null shallow id"}
			}
			out.Shallow = append(out.Shallow, shID)
		}
		pendingShallow = nil
		return nil
	}

	for {
		pktOff := r.TotalBytes()
		pkt, err := r.ReadPacket(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "flush", Reason: "unexpected EOF in push request", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			return PushRequest{}, wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
		}
		if pkt.Kind == pktline.KindFlush {
			if !sawCommands && len(out.Shallow) == 0 && len(pendingShallow) == 0 {
				if out.Format == object.FormatUnset {
					if _, prim, aErr := AdvertisedFormats(advertised, pktline.DirectionRead, ServiceReceivePack, version, true, phase); aErr == nil {
						out.Format = prim
					}
				}
				out.Empty = true
				return out, nil
			}
			if !sawCommands {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "commands", Reason: "shallow lines without push commands"}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			break
		}
		if pkt.Kind != pktline.KindData {
			perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: pkt.Kind.String(), Reason: "unexpected control packet in push request"}
			r.Fail(perr)
			return PushRequest{}, perr
		}
		if msg, isErr := pkt.ErrMessage(); isErr {
			rerr := newRemoteError(pktline.RemoteSourceErrPacket, ServiceReceivePack, phase, pktOff, msg, pkt.Payload, nil)
			r.Fail(rerr)
			return PushRequest{}, rerr
		}

		line, _ := pkt.Text()
		if !sawCommands && strings.HasPrefix(line, "shallow ") && strings.IndexByte(line, 0) < 0 {
			if out.Format == object.FormatUnset {
				pendingShallow = append(pendingShallow, rawShallow{hex: strings.TrimPrefix(line, "shallow "), off: pktOff})
				continue
			}
			shID, idErr := ParseWireID(out.Format, strings.TrimPrefix(line, "shallow "), "shallow", pktline.DirectionRead, ServiceReceivePack, version, true, phase, pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return PushRequest{}, idErr
			}
			if shID.IsNull() {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "shallow", Reason: "null shallow id"}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			out.Shallow = append(out.Shallow, shID)
			continue
		}

		if strings.HasPrefix(line, "push-cert\x00") {
			if sawCommands {
				perr := &ProtocolError{
					Service:    ServiceReceivePack,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "push-cert",
					Reason:     "push-cert envelope after unsigned push commands",
					Cause:      &CertificateMismatchError{Field: "push-cert", Reason: "unsigned commands precede push-cert"},
				}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			advNonce, hasAdvNonce := advertised.Value("push-cert")
			if !hasAdvNonce {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "push-cert", Reason: "push-cert received without advertised push-cert=<nonce>"}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			if err := ValidatePushCertNonce(advNonce, pktline.DirectionRead, ServiceReceivePack, version, phase); err != nil {
				r.Fail(err)
				return PushRequest{}, err
			}
			capsRaw := strings.TrimPrefix(line, "push-cert\x00")
			if strings.IndexByte(capsRaw, 0) >= 0 {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Reason: "multiple NUL bytes in push-cert opening packet"}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			caps, cErr := ParseV1Capabilities(capsRaw, true, limits, pktline.DirectionRead, ServiceReceivePack, version, true, phase, pktOff)
			if cErr != nil {
				r.Fail(cErr)
				return PushRequest{}, cErr
			}
			if err := ValidateClientCapabilities(advertised, caps, pktline.DirectionRead, ServiceReceivePack, version, true, phase); err != nil {
				r.Fail(err)
				return PushRequest{}, err
			}
			negotiatedFmt, fErr := ResolveSelectedFormat(advertised, caps, expectedFormat, pktline.DirectionRead, ServiceReceivePack, version, true, phase)
			if fErr != nil {
				r.Fail(fErr)
				return PushRequest{}, fErr
			}
			feats, featErr := parsePushFeaturesFromCapabilities(caps, pktline.DirectionRead, version, phase)
			if featErr != nil {
				r.Fail(featErr)
				return PushRequest{}, featErr
			}
			out.Format = negotiatedFmt
			out.Features = feats
			if sErr := resolvePendingShallow(out.Format); sErr != nil {
				r.Fail(sErr)
				return PushRequest{}, sErr
			}

			cert, certErr := readPushCertificateBody(ctx, r, out.Format, formats, version, limits)
			if certErr != nil {
				r.Fail(certErr)
				return PushRequest{}, certErr
			}
			if len(cert.pushOptions) > 0 && !out.Features.PushOptions {
				perr := &ProtocolError{
					Service:    ServiceReceivePack,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "push-options",
					Reason:     "certified push-option headers received when push-options was not negotiated",
					Cause:      &CertificateMismatchError{Field: "push-options", Reason: "certified push-option without negotiated push-options"},
				}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			for _, cmd := range cert.commands {
				if cmd.IsDeletion() && !advertised.Has("delete-refs") {
					perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "delete-refs", Reason: "deletion command without advertised delete-refs"}
					r.Fail(perr)
					return PushRequest{}, perr
				}
			}
			out.Certificate = &cert
			sawCommands = true

			// Expect immediate flush after push-cert-end; any trailing unsigned command is a certificate mismatch!
			endOff := r.TotalBytes()
			afterPkt, afterErr := r.ReadPacket(ctx)
			if afterErr != nil {
				if errors.Is(afterErr, io.EOF) {
					perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: endOff, Field: "flush", Reason: "unexpected EOF after push-cert-end", Cause: io.ErrUnexpectedEOF}
					r.Fail(perr)
					return PushRequest{}, perr
				}
				return PushRequest{}, wrapProtocolError(ctx, afterErr, ServiceReceivePack, version, true, phase, limits)
			}
			if afterPkt.Kind != pktline.KindFlush {
				var cause error
				if afterPkt.Kind == pktline.KindData {
					cause = &CertificateMismatchError{Field: "commands", Reason: "unsigned command packet after push-cert-end"}
				}
				perr := &ProtocolError{
					Service:    ServiceReceivePack,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     endOff,
					Field:      "push-cert",
					Reason:     "expected flush packet immediately after push-cert-end",
					Cause:      cause,
				}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			break
		}

		cmdPart := line
		if !sawCommands {
			beforeNUL, afterNUL, hasNUL := strings.Cut(line, "\x00")
			if !hasNUL || strings.IndexByte(afterNUL, 0) >= 0 {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Reason: "first unsigned push command must carry exactly one NUL capability separator"}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			caps, cErr := ParseV1Capabilities(afterNUL, true, limits, pktline.DirectionRead, ServiceReceivePack, version, true, phase, pktOff)
			if cErr != nil {
				r.Fail(cErr)
				return PushRequest{}, cErr
			}
			if err := ValidateClientCapabilities(advertised, caps, pktline.DirectionRead, ServiceReceivePack, version, true, phase); err != nil {
				r.Fail(err)
				return PushRequest{}, err
			}
			negotiatedFmt, fErr := ResolveSelectedFormat(advertised, caps, expectedFormat, pktline.DirectionRead, ServiceReceivePack, version, true, phase)
			if fErr != nil {
				r.Fail(fErr)
				return PushRequest{}, fErr
			}
			feats, featErr := parsePushFeaturesFromCapabilities(caps, pktline.DirectionRead, version, phase)
			if featErr != nil {
				r.Fail(featErr)
				return PushRequest{}, featErr
			}
			out.Format = negotiatedFmt
			out.Features = feats
			if sErr := resolvePendingShallow(out.Format); sErr != nil {
				r.Fail(sErr)
				return PushRequest{}, sErr
			}
			cmdPart = beforeNUL
			sawCommands = true
		} else if strings.IndexByte(cmdPart, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Reason: "unexpected NUL capability list after first push command"}
			r.Fail(perr)
			return PushRequest{}, perr
		}

		cmd, cmdErr := parsePushCommandLine(out.Format, cmdPart, pktline.DirectionRead, version, phase, pktOff)
		if cmdErr != nil {
			r.Fail(cmdErr)
			return PushRequest{}, cmdErr
		}
		if cmd.IsDeletion() && !advertised.Has("delete-refs") {
			perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "delete-refs", Reason: "deletion command without advertised delete-refs"}
			r.Fail(perr)
			return PushRequest{}, perr
		}
		out.Commands = append(out.Commands, cmd)
	}

	if out.Features.PushOptions {
		r.ResetPhase("push-options")
		r.SetMetadata(string(ServiceReceivePack), opt.Of(int(version)), "push-options")
		for {
			optOff := r.TotalBytes()
			optPkt, optErr := r.ReadPacket(ctx)
			if optErr != nil {
				if errors.Is(optErr, io.EOF) {
					perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: "push-options", Direction: pktline.DirectionRead, Offset: optOff, Field: "flush", Reason: "unexpected EOF in push-options", Cause: io.ErrUnexpectedEOF}
					r.Fail(perr)
					return PushRequest{}, perr
				}
				return PushRequest{}, wrapProtocolError(ctx, optErr, ServiceReceivePack, version, true, "push-options", limits)
			}
			if optPkt.Kind == pktline.KindFlush {
				break
			}
			if optPkt.Kind != pktline.KindData {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: "push-options", Direction: pktline.DirectionRead, Offset: optOff, Field: optPkt.Kind.String(), Reason: "unexpected control packet in push-options"}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			// Push-option packets carry exact raw option text without an added trailing
			// LF, rejecting embedded NUL or LF bytes and preserving empty options.
			if bytes.IndexByte(optPkt.Payload, 0) >= 0 || bytes.IndexByte(optPkt.Payload, '\n') >= 0 {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: "push-options", Direction: pktline.DirectionRead, Offset: optOff, Field: "push-option", Reason: "push-option packet contains NUL or LF"}
				r.Fail(perr)
				return PushRequest{}, perr
			}
			out.PushOptions = append(out.PushOptions, string(optPkt.Payload))
		}
		if out.Certificate != nil && !slices.Equal(out.PushOptions, out.Certificate.pushOptions) {
			perr := &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    version,
				HasVersion: true,
				Phase:      "push-options",
				Direction:  pktline.DirectionRead,
				Field:      "push-options",
				Reason:     "outer push-options do not match certified push-option headers",
				Cause:      &CertificateMismatchError{Field: "push-options", Reason: "outer push-options mismatch certified push-option headers"},
			}
			r.Fail(perr)
			return PushRequest{}, perr
		}
	}

	return out, nil
}

func readPushCertificateBody(
	ctx context.Context,
	r *pktline.Reader,
	format object.Format,
	formats []signature.Format,
	version ProtocolVersion,
	limits WireLimits,
) (PushCertificate, error) {
	const phase = "push-cert"
	var buf bytes.Buffer
	for {
		pktOff := r.TotalBytes()
		pkt, err := r.ReadPacket(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "push-cert-end", Reason: "unexpected EOF before push-cert-end", Cause: io.ErrUnexpectedEOF}
			}
			return PushCertificate{}, wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
		}
		if pkt.Kind != pktline.KindData {
			return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: pkt.Kind.String(), Reason: "unexpected control packet before push-cert-end"}
		}
		if string(pkt.Payload) == "push-cert-end\n" {
			break
		}
		if string(pkt.Payload) == "push-cert-end" {
			return PushCertificate{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "push-cert-end", Reason: "push-cert-end packet missing required trailing LF"}
		}
		buf.Write(pkt.Payload)
	}
	return ParsePushCertificate(buf.Bytes(), format, formats, pktline.DirectionRead, version)
}

// CommandStatusReport describes one `ok <ref>` or `ng <ref> <reason>` entry in
// a receive-pack status report, along with optional report-status-v2 metadata
// bound to an `ok` record.
type CommandStatusReport struct {
	Ref          reference.Name
	OK           bool
	Reason       string
	OptionRef    reference.Name
	HasOptionRef bool
	OldOID       object.ID
	HasOldOID    bool
	NewOID       object.ID
	HasNewOID    bool
	ForcedUpdate bool
}

// PushReport holds the unpack verdict and per-command outcomes of a
// receive-pack status report.
type PushReport struct {
	UnpackStatus string
	Commands     []CommandStatusReport
}

// WritePushReport validates and encodes rep onto w, carrying the inner status
// report pkt-lines + inner flush inside band 1 followed by an outer flush when
// sideband64k is true.
func WritePushReport(
	ctx context.Context,
	w *pktline.Writer,
	format object.Format,
	rep PushReport,
	reportV2 bool,
	sideband64k bool,
	version ProtocolVersion,
	limits WireLimits,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in WritePushReport is misuse")
	}
	const phase = "report-status"
	if !format.Valid() {
		return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	for _, cmd := range rep.Commands {
		if cmd.HasOldOID {
			if err := checkIDFormat(format, cmd.OldOID); err != nil {
				return err
			}
		}
		if cmd.HasNewOID {
			if err := checkIDFormat(format, cmd.NewOID); err != nil {
				return err
			}
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceReceivePack, opt.Of(version), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}
	if rep.UnpackStatus == "" || strings.ContainsAny(rep.UnpackStatus, "\x00\r\n") {
		return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "UnpackStatus", Reason: "unpack status must be non-empty without NUL, CR, or LF"}
	}

	var innerLines []string
	innerLines = append(innerLines, "unpack "+rep.UnpackStatus)

	for _, cmd := range rep.Commands {
		if _, err := ValidateWireRefName(cmd.Ref.String(), "Command.Ref", pktline.DirectionWrite, ServiceReceivePack, version, true, phase, 0); err != nil {
			return err
		}
		hasV2Opts := cmd.HasOptionRef || cmd.HasOldOID || cmd.HasNewOID || cmd.ForcedUpdate
		if hasV2Opts && (!reportV2 || !cmd.OK) {
			return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "option", Reason: "report-status-v2 option lines require report-status-v2 and an ok record"}
		}
		if cmd.OK {
			innerLines = append(innerLines, "ok "+cmd.Ref.String())
			if cmd.HasOptionRef {
				if _, err := ValidateWireRefName(cmd.OptionRef.String(), "OptionRef", pktline.DirectionWrite, ServiceReceivePack, version, true, phase, 0); err != nil {
					return err
				}
				innerLines = append(innerLines, "option refname "+cmd.OptionRef.String())
			}
			if cmd.HasOldOID {
				hexStr, err := FormatWireID(format, cmd.OldOID, "OldOID", ServiceReceivePack, version, true, phase)
				if err != nil {
					return err
				}
				innerLines = append(innerLines, "option old-oid "+hexStr)
			}
			if cmd.HasNewOID {
				hexStr, err := FormatWireID(format, cmd.NewOID, "NewOID", ServiceReceivePack, version, true, phase)
				if err != nil {
					return err
				}
				innerLines = append(innerLines, "option new-oid "+hexStr)
			}
			if cmd.ForcedUpdate {
				innerLines = append(innerLines, "option forced-update")
			}
		} else {
			if strings.ContainsAny(cmd.Reason, "\x00\n") {
				return &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Reason", Reason: "ng reason must not contain NUL or LF"}
			}
			innerLines = append(innerLines, "ng "+cmd.Ref.String()+" "+cmd.Reason)
		}
	}

	if !sideband64k {
		wireLens := make([]int, 0, len(innerLines)+1)
		for _, l := range innerLines {
			wireLens = append(wireLens, textPacketWireLength(l))
		}
		wireLens = append(wireLens, pktline.HeaderLength)
		if err := preflightWritePackets(w.TotalBytes(), limits, ServiceReceivePack, version, true, phase, wireLens); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		w.ResetPhase(phase)
		w.SetMetadata(string(ServiceReceivePack), opt.Of(int(version)), phase)
		for _, l := range innerLines {
			if _, err := w.WriteText(ctx, l); err != nil {
				return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
			}
		}
		return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceReceivePack, version, true, phase, limits)
	}

	var innerBuf bytes.Buffer
	for _, l := range innerLines {
		framed, fErr := pktline.AppendTextPacket(nil, l)
		if fErr != nil {
			return wrapProtocolError(ctx, fErr, ServiceReceivePack, version, true, phase, limits)
		}
		innerBuf.Write(framed)
	}
	flushBytes, _ := pktline.AppendControlPacket(nil, pktline.KindFlush)
	innerBuf.Write(flushBytes)

	var sbLens []int
	maxChunk := pktline.Sideband64k.MaxDataLength()
	for rem := innerBuf.Len(); rem > 0; {
		c := min(rem, maxChunk)
		sbLens = append(sbLens, pktline.HeaderLength+1+c)
		rem -= c
	}
	sbLens = append(sbLens, pktline.HeaderLength)
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceReceivePack, version, true, phase, sbLens); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceReceivePack), opt.Of(int(version)), phase)

	mux, err := pktline.NewSidebandMux(w, pktline.Sideband64k)
	if err != nil {
		return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
	}
	if _, err := mux.WriteBand(ctx, pktline.BandData, innerBuf.Bytes()); err != nil {
		return wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
	}
	return wrapProtocolError(ctx, mux.Flush(ctx), ServiceReceivePack, version, true, phase, limits)
}

// ReadPushReport decodes a receive-pack status report (directly from r or
// demultiplexed from band 1 + outer flush when sideband64k is true).
func ReadPushReport(
	ctx context.Context,
	r *pktline.Reader,
	format object.Format,
	reportV2 bool,
	sideband64k bool,
	events EventSink,
	version ProtocolVersion,
	limits WireLimits,
) (PushReport, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadPushReport is misuse")
	}
	const phase = "report-status"
	if !format.Valid() {
		return PushReport{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceReceivePack, opt.Of(version), phase); err != nil {
		return PushReport{}, err
	}
	if r == nil {
		return PushReport{}, &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return PushReport{}, err
	}

	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceReceivePack), opt.Of(int(version)), phase)

	innerReader := r
	var demux *pktline.SidebandDemux
	if sideband64k {
		var err error
		demux, err = pktline.NewSidebandDemux(r, pktline.Sideband64k, progressSinkForEvents(events, ServiceReceivePack, phase))
		if err != nil {
			return PushReport{}, wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
		}
		var innerBuf bytes.Buffer
		var scratch [4096]byte
		for {
			n, rErr := demux.ReadContext(ctx, scratch[:])
			if n > 0 {
				innerBuf.Write(scratch[:n])
			}
			if rErr != nil {
				if errors.Is(rErr, io.EOF) {
					break
				}
				return PushReport{}, wrapProtocolError(ctx, rErr, ServiceReceivePack, version, true, phase, limits)
			}
		}
		innerReader, err = NewProtocolReader(&innerBuf, ServiceReceivePack, opt.Of(version), phase, limits)
		if err != nil {
			return PushReport{}, err
		}
	}

	unpackOff := innerReader.TotalBytes()
	kind, firstLine, err := innerReader.ReadText(ctx, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: unpackOff, Field: "unpack", Reason: "unexpected EOF before unpack status", Cause: io.ErrUnexpectedEOF}
			r.Fail(perr)
			return PushReport{}, perr
		}
		return PushReport{}, wrapProtocolError(ctx, err, ServiceReceivePack, version, true, phase, limits)
	}
	if kind != pktline.KindData || !strings.HasPrefix(firstLine, "unpack ") || len(firstLine) <= len("unpack ") || strings.IndexByte(firstLine, 0) >= 0 {
		perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: unpackOff, Field: "unpack", Reason: fmt.Sprintf("expected 'unpack <status>', got %q", firstLine)}
		r.Fail(perr)
		return PushReport{}, perr
	}
	out := PushReport{
		UnpackStatus: strings.TrimPrefix(firstLine, "unpack "),
	}

	for {
		pktOff := innerReader.TotalBytes()
		k, line, lErr := innerReader.ReadText(ctx, true)
		if lErr != nil {
			if errors.Is(lErr, io.EOF) {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "flush", Reason: "unexpected EOF before status report flush", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return out, perr
			}
			return out, wrapProtocolError(ctx, lErr, ServiceReceivePack, version, true, phase, limits)
		}
		if k == pktline.KindFlush {
			break
		}
		if k != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "report", Reason: "unexpected control packet or NUL in status report"}
			r.Fail(perr)
			return out, perr
		}

		switch {
		case strings.HasPrefix(line, "ok "):
			rawRef := strings.TrimPrefix(line, "ok ")
			refName, rErr := ValidateWireRefName(rawRef, "ok", pktline.DirectionRead, ServiceReceivePack, version, true, phase, pktOff)
			if rErr != nil {
				r.Fail(rErr)
				return out, rErr
			}
			out.Commands = append(out.Commands, CommandStatusReport{
				Ref: refName,
				OK:  true,
			})

		case strings.HasPrefix(line, "ng "):
			rest := strings.TrimPrefix(line, "ng ")
			rawRef, reason, hasSP := strings.Cut(rest, " ")
			if !hasSP {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ng", Reason: fmt.Sprintf("ng record missing reason separator: %q", line)}
				r.Fail(perr)
				return out, perr
			}
			refName, rErr := ValidateWireRefName(rawRef, "ng", pktline.DirectionRead, ServiceReceivePack, version, true, phase, pktOff)
			if rErr != nil {
				r.Fail(rErr)
				return out, rErr
			}
			out.Commands = append(out.Commands, CommandStatusReport{
				Ref:    refName,
				OK:     false,
				Reason: reason,
			})

		case strings.HasPrefix(line, "option "):
			if !reportV2 || len(out.Commands) == 0 || !out.Commands[len(out.Commands)-1].OK {
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "option", Reason: "unexpected report-status-v2 option packet"}
				r.Fail(perr)
				return out, perr
			}
			last := &out.Commands[len(out.Commands)-1]
			optRest := strings.TrimPrefix(line, "option ")
			switch {
			case optRest == "forced-update":
				last.ForcedUpdate = true
			case strings.HasPrefix(optRest, "refname "):
				refName, rErr := ValidateWireRefName(strings.TrimPrefix(optRest, "refname "), "option.refname", pktline.DirectionRead, ServiceReceivePack, version, true, phase, pktOff)
				if rErr != nil {
					r.Fail(rErr)
					return out, rErr
				}
				last.OptionRef = refName
				last.HasOptionRef = true
			case strings.HasPrefix(optRest, "old-oid "):
				id, idErr := ParseWireID(format, strings.TrimPrefix(optRest, "old-oid "), "option.old-oid", pktline.DirectionRead, ServiceReceivePack, version, true, phase, pktOff)
				if idErr != nil {
					r.Fail(idErr)
					return out, idErr
				}
				last.OldOID = id
				last.HasOldOID = true
			case strings.HasPrefix(optRest, "new-oid "):
				id, idErr := ParseWireID(format, strings.TrimPrefix(optRest, "new-oid "), "option.new-oid", pktline.DirectionRead, ServiceReceivePack, version, true, phase, pktOff)
				if idErr != nil {
					r.Fail(idErr)
					return out, idErr
				}
				last.NewOID = id
				last.HasNewOID = true
			default:
				perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "option", Reason: fmt.Sprintf("unknown report-status-v2 option %q", optRest)}
				r.Fail(perr)
				return out, perr
			}

		default:
			perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "report", Reason: fmt.Sprintf("unexpected status report record %q", line)}
			r.Fail(perr)
			return out, perr
		}
	}

	if sideband64k {
		// Ensure no extra trailing inner packets remained after the inner flush inside band-1!
		if extraPkt, extraErr := innerReader.ReadPacket(ctx); !errors.Is(extraErr, io.EOF) {
			perr := &ProtocolError{Service: ServiceReceivePack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: extraPkt.Kind.String(), Reason: "unexpected trailing inner data after status report flush"}
			r.Fail(perr)
			return out, perr
		}
	}
	return out, nil
}
