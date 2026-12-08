package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/bundle"
)

// V2Advertisement holds a decoded or outgoing protocol v2 capability
// advertisement.
type V2Advertisement struct {
	Service      Service
	Format       object.Format
	Capabilities CapabilityList
}

// WriteV2Advertisement validates and writes a complete protocol v2 capability
// advertisement (`version 2`, one `key[=value]` packet per capability, and
// flush).
func WriteV2Advertisement(ctx context.Context, w *pktline.Writer, adv V2Advertisement, limits WireLimits) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV2Advertisement is misuse")
	}
	const phase = "advertisement"
	svc := cmp.Or(adv.Service, ServiceUploadPack)
	if svc != ServiceUploadPack {
		return &ProtocolError{Service: svc, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Service", Reason: fmt.Sprintf("protocol v2 advertisement is not supported for %q", svc)}
	}
	if !adv.Format.Valid() {
		return &ProtocolError{Service: svc, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	caps := adv.Capabilities
	if adv.Format == object.SHA256 && !caps.Has("object-format") {
		var withFmt []Capability
		withFmt = append(withFmt, Capability{Name: "object-format", Value: "sha256", HasValue: true})
		withFmt = append(withFmt, caps.items...)
		caps = CapabilityList{items: withFmt}
	}
	_, primaryFmt, fmtErr := AdvertisedFormats(caps, pktline.DirectionWrite, svc, ProtocolV2, true, phase)
	if fmtErr == nil && primaryFmt != adv.Format {
		return &object.FormatMismatchError{Expected: adv.Format, Actual: primaryFmt}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, svc, opt.Of(ProtocolV2), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: svc, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}
	if fmtErr != nil {
		return fmtErr
	}
	if caps.Len() > limits.MaxCapabilities {
		return &ProtocolError{Service: svc, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "capabilities", Limit: LimitCapabilities, Bound: int64(limits.MaxCapabilities), Observed: int64(caps.Len()), Reason: "v2 capability count exceeds MaxCapabilities"}
	}

	wireLens := make([]int, 0, 2+len(caps.items))
	wireLens = append(wireLens, textPacketWireLength("version 2"))
	totalCapBytes := 0
	for _, it := range caps.items {
		if !isValidV2CapKey(it.Name) || (it.HasValue && !isValidV2CapValue(it.Value)) {
			return &ProtocolError{Service: svc, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "capabilities", Reason: fmt.Sprintf("invalid v2 capability %q", it.String())}
		}
		if (it.Name == "agent" || it.Name == "session-id") && it.HasValue {
			if err := ValidateAgentOrSessionID(it.Name, it.Value, pktline.DirectionWrite, svc, ProtocolV2, true, phase); err != nil {
				return err
			}
		}
		line := it.String()
		totalCapBytes += len(line)
		if totalCapBytes > limits.MaxCapabilityBytes {
			return &ProtocolError{Service: svc, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "capabilities", Limit: LimitCapabilityBytes, Bound: int64(limits.MaxCapabilityBytes), Observed: int64(totalCapBytes), Reason: "v2 capabilities exceed MaxCapabilityBytes"}
		}
		wireLens = append(wireLens, textPacketWireLength(line))
	}
	wireLens = append(wireLens, pktline.HeaderLength)
	if err := preflightWritePackets(w.TotalBytes(), limits, svc, ProtocolV2, true, phase, wireLens); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(svc), opt.Of(int(ProtocolV2)), phase)
	if _, err := w.WriteText(ctx, "version 2"); err != nil {
		return wrapProtocolError(ctx, err, svc, ProtocolV2, true, phase, limits)
	}
	for _, it := range caps.items {
		if _, err := w.WriteText(ctx, it.String()); err != nil {
			return wrapProtocolError(ctx, err, svc, ProtocolV2, true, phase, limits)
		}
	}
	return wrapProtocolError(ctx, w.WriteFlush(ctx), svc, ProtocolV2, true, phase, limits)
}

// ReadV2Advertisement decodes a protocol v2 advertisement (`version 2`,
// capability packets, and flush) from r.
func ReadV2Advertisement(
	ctx context.Context,
	r *pktline.Reader,
	service Service,
	requiredFormat object.Format,
	limits WireLimits,
) (V2Advertisement, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV2Advertisement is misuse")
	}
	const phase = "advertisement"
	if requiredFormat != object.FormatUnset && !requiredFormat.Valid() {
		return V2Advertisement{}, &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, service, opt.Of(ProtocolV2), phase); err != nil {
		return V2Advertisement{}, err
	}
	if service != ServiceUploadPack {
		return V2Advertisement{}, &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Service", Reason: fmt.Sprintf("protocol v2 advertisement is not valid for %q", service)}
	}
	if r == nil {
		return V2Advertisement{}, &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return V2Advertisement{}, err
	}

	r.SetMetadata(string(service), opt.Of(int(ProtocolV2)), phase)
	verOff := r.TotalBytes()
	k, verLine, err := r.ReadText(ctx, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			perr := &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: verOff, Field: "version", Reason: "unexpected EOF before version 2 line", Cause: io.ErrUnexpectedEOF}
			r.Fail(perr)
			return V2Advertisement{}, perr
		}
		return V2Advertisement{}, wrapProtocolError(ctx, err, service, ProtocolV2, true, phase, limits)
	}
	if k != pktline.KindData || verLine != "version 2" {
		perr := &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: verOff, Field: "version", Reason: fmt.Sprintf("expected 'version 2', got %q (%s)", verLine, k)}
		r.Fail(perr)
		return V2Advertisement{}, perr
	}

	var items []Capability
	totalCapBytes := 0
	for {
		pktOff := r.TotalBytes()
		kind, line, lErr := r.ReadText(ctx, true)
		if lErr != nil {
			if errors.Is(lErr, io.EOF) {
				perr := &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "flush", Reason: "unexpected EOF in v2 capability advertisement", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return V2Advertisement{}, perr
			}
			return V2Advertisement{}, wrapProtocolError(ctx, lErr, service, ProtocolV2, true, phase, limits)
		}
		if kind == pktline.KindFlush {
			break
		}
		if kind != pktline.KindData {
			perr := &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: kind.String(), Reason: "unexpected control packet in v2 capability advertisement"}
			r.Fail(perr)
			return V2Advertisement{}, perr
		}
		if len(items)+1 > limits.MaxCapabilities {
			perr := &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Limit: LimitCapabilities, Bound: int64(limits.MaxCapabilities), Observed: int64(len(items) + 1), Reason: "v2 capability count exceeds MaxCapabilities"}
			r.Fail(perr)
			return V2Advertisement{}, perr
		}
		totalCapBytes += len(line)
		if totalCapBytes > limits.MaxCapabilityBytes {
			perr := &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Limit: LimitCapabilityBytes, Bound: int64(limits.MaxCapabilityBytes), Observed: int64(totalCapBytes), Reason: "v2 capabilities exceed MaxCapabilityBytes"}
			r.Fail(perr)
			return V2Advertisement{}, perr
		}
		key, val, hasEq := strings.Cut(line, "=")
		if !isValidV2CapKey(key) || (hasEq && !isValidV2CapValue(val)) {
			perr := &ProtocolError{Service: service, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Reason: fmt.Sprintf("malformed v2 capability packet %q", line)}
			r.Fail(perr)
			return V2Advertisement{}, perr
		}
		if (key == "agent" || key == "session-id") && hasEq {
			if err := ValidateAgentOrSessionID(key, val, pktline.DirectionRead, service, ProtocolV2, true, phase); err != nil {
				r.Fail(err)
				return V2Advertisement{}, err
			}
		}
		items = append(items, Capability{Name: key, Value: val, HasValue: hasEq})
	}

	caps := CapabilityList{items: items}
	advFmts, primaryFmt, err := AdvertisedFormats(caps, pktline.DirectionRead, service, ProtocolV2, true, phase)
	if err != nil {
		r.Fail(err)
		return V2Advertisement{}, err
	}
	if requiredFormat.Valid() && !slices.Contains(advFmts, requiredFormat) {
		mErr := &object.FormatMismatchError{Expected: requiredFormat, Actual: primaryFmt}
		r.Fail(mErr)
		return V2Advertisement{}, mErr
	}
	return V2Advertisement{
		Service:      service,
		Format:       primaryFmt,
		Capabilities: caps,
	}, nil
}

// V2FeatureSet parses space-separated sub-features advertised in a protocol v2
// capability value (for example `fetch=shallow filter ref-in-want`).
func V2FeatureSet(advertised CapabilityList, command string) map[string]bool {
	out := make(map[string]bool)
	for _, it := range advertised.items {
		if it.Name == command && it.HasValue {
			for tok := range strings.FieldsSeq(it.Value) {
				name, _, _ := strings.Cut(tok, "=")
				if name != "" {
					out[name] = true
				}
			}
		}
	}
	return out
}

// PromisorRemoteInfo describes one remote advertised in a protocol v2
// `promisor-remote=<value>` capability.
type PromisorRemoteInfo struct {
	Name               string
	URL                string
	PartialCloneFilter string
	Token              string
}

func encodePromisorToken(s string) string {
	var b strings.Builder
	for i := range len(s) {
		ch := s[i]
		if ch < 33 || ch > 126 || ch == ',' || ch == ';' || ch == '%' {
			fmt.Fprintf(&b, "%%%02X", ch)
		} else {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func decodePromisorToken(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", false
		}
		hi, ok1 := fromHexNibble(s[i+1])
		lo, ok2 := fromHexNibble(s[i+2])
		if !ok1 || !ok2 {
			return "", false
		}
		ch := (hi << 4) | lo
		if ch == 0 {
			return "", false
		}
		b.WriteByte(ch)
		i += 2
	}
	return b.String(), true
}

// FormatPromisorRemoteCapability formats one or more [PromisorRemoteInfo]
// records into a protocol v2 `promisor-remote` capability value.
func FormatPromisorRemoteCapability(remotes []PromisorRemoteInfo) (string, error) {
	if len(remotes) == 0 {
		return "", &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "advertisement", Direction: pktline.DirectionWrite, Field: "promisor-remote", Reason: "promisor-remote capability requires at least one remote"}
	}
	parts := make([]string, 0, len(remotes))
	for _, r := range remotes {
		if r.Name == "" || r.URL == "" || strings.IndexByte(r.Name, 0) >= 0 || strings.IndexByte(r.URL, 0) >= 0 || strings.IndexByte(r.PartialCloneFilter, 0) >= 0 || strings.IndexByte(r.Token, 0) >= 0 {
			return "", &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "advertisement", Direction: pktline.DirectionWrite, Field: "promisor-remote", Reason: "promisor-remote requires non-empty name and url without NUL"}
		}
		fields := []string{
			"name=" + encodePromisorToken(r.Name),
			"url=" + encodePromisorToken(r.URL),
		}
		if r.PartialCloneFilter != "" {
			fields = append(fields, "partialCloneFilter="+encodePromisorToken(r.PartialCloneFilter))
		}
		if r.Token != "" {
			fields = append(fields, "token="+encodePromisorToken(r.Token))
		}
		parts = append(parts, strings.Join(fields, ","))
	}
	return strings.Join(parts, ";"), nil
}

// ParsePromisorRemoteCapability parses a protocol v2 `promisor-remote`
// capability value, skipping pairs without `=`, ignoring unknown fields,
// requiring `name=` then `url=` first with optional `partialCloneFilter=` and
// `token=` at most once, and discarding records whose decoded name or url is
// absent or empty.
func ParsePromisorRemoteCapability(raw string) ([]PromisorRemoteInfo, error) {
	if raw == "" {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "advertisement", Direction: pktline.DirectionRead, Field: "promisor-remote", Reason: "empty promisor-remote capability value"}
	}
	var out []PromisorRemoteInfo
	for recRaw := range strings.SplitSeq(raw, ";") {
		if recRaw == "" {
			continue
		}
		var pairs [][2]string
		for pairRaw := range strings.SplitSeq(recRaw, ",") {
			k, v, hasEq := strings.Cut(pairRaw, "=")
			if !hasEq {
				continue
			}
			pairs = append(pairs, [2]string{k, v})
		}
		if len(pairs) < 2 || pairs[0][0] != "name" || pairs[1][0] != "url" {
			continue
		}
		decName, okName := decodePromisorToken(pairs[0][1])
		decURL, okURL := decodePromisorToken(pairs[1][1])
		if !okName || !okURL || decName == "" || decURL == "" {
			continue
		}
		var info PromisorRemoteInfo
		info.Name = decName
		info.URL = decURL
		seenFilter := false
		seenToken := false
		invalidRecord := false
		for _, kv := range pairs[2:] {
			switch kv[0] {
			case "name", "url":
				invalidRecord = true
			case "partialCloneFilter":
				if seenFilter {
					invalidRecord = true
					break
				}
				seenFilter = true
				decF, okF := decodePromisorToken(kv[1])
				if !okF {
					invalidRecord = true
					break
				}
				info.PartialCloneFilter = decF
			case "token":
				if seenToken {
					invalidRecord = true
					break
				}
				seenToken = true
				decT, okT := decodePromisorToken(kv[1])
				if !okT {
					invalidRecord = true
					break
				}
				info.Token = decT
			default:
				// Ignore unknown fields.
			}
			if invalidRecord {
				break
			}
		}
		if !invalidRecord {
			out = append(out, info)
		}
	}
	return out, nil
}

// FormatPromisorRemoteReply formats accepted promisor remote names for a
// client's `promisor-remote=<names>` capability packet, returning ("", false,
// nil) when acceptedNames is empty so no packet is emitted.
func FormatPromisorRemoteReply(acceptedNames []string) (string, bool, error) {
	if len(acceptedNames) == 0 {
		return "", false, nil
	}
	encoded := make([]string, 0, len(acceptedNames))
	for _, n := range acceptedNames {
		if n == "" || strings.IndexByte(n, 0) >= 0 {
			return "", false, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "command", Direction: pktline.DirectionWrite, Field: "promisor-remote", Reason: "accepted promisor remote name must be non-empty without NUL"}
		}
		encoded = append(encoded, encodePromisorToken(n))
	}
	return strings.Join(encoded, ";"), true, nil
}

// ParsePromisorRemoteReply parses a client's `promisor-remote=<names>`
// selection against the server's advertised promisor remotes, emitting a notice
// on events for any accepted name the server did not advertise.
func ParsePromisorRemoteReply(raw string, advertised []PromisorRemoteInfo, events EventSink) ([]string, error) {
	if raw == "" {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "command", Direction: pktline.DirectionRead, Field: "promisor-remote", Reason: "bare or empty promisor-remote selection"}
	}
	advSet := make(map[string]bool, len(advertised))
	for _, a := range advertised {
		advSet[a.Name] = true
	}
	var accepted []string
	for part := range strings.SplitSeq(raw, ";") {
		dec, ok := decodePromisorToken(part)
		if !ok || dec == "" {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "command", Direction: pktline.DirectionRead, Field: "promisor-remote", Reason: "malformed promisor-remote accepted name"}
		}
		if !advSet[dec] {
			emitEvent(events, Event{
				Kind:    EventNotice,
				Service: ServiceUploadPack,
				Phase:   "promisor-remote",
				Message: []byte("unadvertised promisor remote accepted by client: " + dec),
			})
		}
		accepted = append(accepted, dec)
	}
	return accepted, nil
}

// V2CommandRequest represents one bounded protocol v2 command request
// (`command=<name>`, capabilities, `delim`, arguments, and `flush`), or an end
// of command loop when EOF is true (lone `flush`). `server-option` and
// `promisor-remote` selections live exclusively in ServerOptions and
// AcceptedPromisorNames rather than Capabilities.
type V2CommandRequest struct {
	EOF                   bool
	Command               string
	Format                object.Format
	Capabilities          CapabilityList
	ServerOptions         []string
	AcceptedPromisorNames []string
	Args                  []string
}

// WriteV2CommandRequest validates and writes req onto w through its terminating
// flush packet (or writes a lone flush when req.EOF is true).
func WriteV2CommandRequest(
	ctx context.Context,
	w *pktline.Writer,
	req V2CommandRequest,
	advertised CapabilityList,
	limits WireLimits,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV2CommandRequest is misuse")
	}
	const phase = "command"
	if !req.EOF && req.Format.Valid() {
		probeCaps := CapabilityList{items: slices.Clone(req.Capabilities.items)}
		_, primaryAdv, advErr := AdvertisedFormats(advertised, pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, true, phase)
		if advErr == nil && !probeCaps.Has("object-format") && advertised.Has("object-format") && (req.Format == object.SHA256 || primaryAdv != req.Format) {
			probeCaps.AddValue("object-format", req.Format.String())
		}
		if _, fErr := ResolveSelectedFormat(advertised, probeCaps, req.Format, pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, true, phase); fErr != nil {
			var fme *object.FormatMismatchError
			if errors.As(fErr, &fme) {
				return fErr
			}
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}
	if req.EOF {
		if req.Command != "" || req.Capabilities.Len() > 0 || len(req.ServerOptions) > 0 || len(req.AcceptedPromisorNames) > 0 || len(req.Args) > 0 {
			return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "EOF", Reason: "EOF v2 request must carry no command, capabilities, or arguments"}
		}
		if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, ProtocolV2, true, phase, []int{pktline.HeaderLength}); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		w.ResetPhase(phase)
		w.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)
		return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, ProtocolV2, true, phase, limits)
	}

	if req.Command == "" || !isValidV2CapKey(req.Command) || !advertised.Has(req.Command) {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "command", Reason: fmt.Sprintf("unsupported or unadvertised v2 command %q", req.Command)}
	}

	for _, it := range req.Capabilities.items {
		if it.Name == "server-option" || it.Name == "promisor-remote" {
			return &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      it.Name,
				Reason:     fmt.Sprintf("%s must be passed in V2CommandRequest.ServerOptions / AcceptedPromisorNames rather than Capabilities", it.Name),
			}
		}
	}

	selCaps := CapabilityList{items: slices.Clone(req.Capabilities.items)}
	for _, so := range req.ServerOptions {
		if strings.ContainsAny(so, "\x00\n") || !isValidV2CapValue(so) {
			return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "server-option", Reason: "server-option contains forbidden bytes"}
		}
		selCaps.AddValue("server-option", so)
	}
	if promVal, ok, pErr := FormatPromisorRemoteReply(req.AcceptedPromisorNames); pErr != nil {
		return pErr
	} else if ok {
		selCaps.AddValue("promisor-remote", promVal)
	}
	_, primaryAdv, advErr := AdvertisedFormats(advertised, pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, true, phase)
	if advErr != nil {
		return advErr
	}
	if req.Format.Valid() && !selCaps.Has("object-format") && advertised.Has("object-format") && (req.Format == object.SHA256 || primaryAdv != req.Format) {
		selCaps.AddValue("object-format", req.Format.String())
	}

	if selCaps.Len() > limits.MaxCapabilities {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "capabilities", Limit: LimitCapabilities, Bound: int64(limits.MaxCapabilities), Observed: int64(selCaps.Len()), Reason: "selected v2 capabilities exceed MaxCapabilities"}
	}
	if _, err := ResolveSelectedFormat(advertised, selCaps, req.Format, pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, true, phase); err != nil {
		return err
	}
	if err := ValidateClientCapabilities(advertised, selCaps, pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, true, phase); err != nil {
		return err
	}

	wireLens := make([]int, 0, 3+len(selCaps.items)+len(req.Args))
	wireLens = append(wireLens, textPacketWireLength("command="+req.Command))

	capBytes := 0
	for _, it := range selCaps.items {
		s := it.String()
		if strings.ContainsAny(s, "\x00\n") {
			return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: it.Name, Reason: "capability contains NUL or LF"}
		}
		capBytes += len(s)
		if capBytes > limits.MaxCapabilityBytes {
			return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "capabilities", Limit: LimitCapabilityBytes, Bound: int64(limits.MaxCapabilityBytes), Observed: int64(capBytes), Reason: "selected v2 capabilities exceed MaxCapabilityBytes"}
		}
		wireLens = append(wireLens, textPacketWireLength(s))
	}
	wireLens = append(wireLens, pktline.HeaderLength)
	for _, arg := range req.Args {
		if strings.ContainsAny(arg, "\x00\n") {
			return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "arg", Reason: "v2 command argument contains NUL or LF"}
		}
		wireLens = append(wireLens, textPacketWireLength(arg))
	}
	wireLens = append(wireLens, pktline.HeaderLength)
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, ProtocolV2, true, phase, wireLens); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)
	if _, err := w.WriteText(ctx, "command="+req.Command); err != nil {
		return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
	}
	for _, it := range selCaps.items {
		if _, err := w.WriteText(ctx, it.String()); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
	}
	if err := w.WriteDelim(ctx); err != nil {
		return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
	}
	for _, arg := range req.Args {
		if _, err := w.WriteText(ctx, arg); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
	}
	return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, ProtocolV2, true, phase, limits)
}

// ReadV2CommandRequest reads a complete bounded protocol v2 command request
// before returning so servers never begin responding before reading the
// request's terminal flush.
func ReadV2CommandRequest(
	ctx context.Context,
	r *pktline.Reader,
	advertised CapabilityList,
	expectedFormat object.Format,
	advertisedPromisors []PromisorRemoteInfo,
	events EventSink,
	limits WireLimits,
) (V2CommandRequest, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV2CommandRequest is misuse")
	}
	const phase = "command"
	if expectedFormat != object.FormatUnset && !expectedFormat.Valid() {
		return V2CommandRequest{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return V2CommandRequest{}, err
	}
	if r == nil {
		return V2CommandRequest{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return V2CommandRequest{}, err
	}

	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)

	firstOff := r.TotalBytes()
	k0, firstLine, err := r.ReadText(ctx, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: firstOff, Field: "command", Reason: "truncated v2 command stream before flush", Cause: io.ErrUnexpectedEOF}
			r.Fail(perr)
			return V2CommandRequest{}, perr
		}
		return V2CommandRequest{}, wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
	}
	if k0 == pktline.KindFlush {
		return V2CommandRequest{EOF: true, Format: expectedFormat}, nil
	}
	if k0 != pktline.KindData || !strings.HasPrefix(firstLine, "command=") {
		perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: firstOff, Field: "command", Reason: fmt.Sprintf("expected 'command=<name>' or flush, got %q (%s)", firstLine, k0)}
		r.Fail(perr)
		return V2CommandRequest{}, perr
	}
	cmdName := strings.TrimPrefix(firstLine, "command=")
	if !isValidV2CapKey(cmdName) || !advertised.Has(cmdName) {
		perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: firstOff, Field: "command", Reason: fmt.Sprintf("unknown or unadvertised v2 command %q", cmdName)}
		r.Fail(perr)
		return V2CommandRequest{}, perr
	}

	var allWireCaps []Capability
	var filteredCapItems []Capability
	var serverOpts []string
	var rawPromisorReply string
	sawPromisorPacket := false
	capBytes := 0
	sawDelim := false

	for {
		pktOff := r.TotalBytes()
		kind, line, lErr := r.ReadText(ctx, true)
		if lErr != nil {
			if errors.Is(lErr, io.EOF) {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "flush", Reason: "unexpected EOF before end of v2 command request", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return V2CommandRequest{}, perr
			}
			return V2CommandRequest{}, wrapProtocolError(ctx, lErr, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		if kind == pktline.KindDelim {
			sawDelim = true
			break
		}
		if kind == pktline.KindFlush {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "delim", Reason: "missing delim packet in v2 command request"}
			r.Fail(perr)
			return V2CommandRequest{}, perr
		}
		if kind != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Reason: "unexpected control packet or NUL in v2 command capabilities"}
			r.Fail(perr)
			return V2CommandRequest{}, perr
		}
		if len(allWireCaps)+1 > limits.MaxCapabilities {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Limit: LimitCapabilities, Bound: int64(limits.MaxCapabilities), Observed: int64(len(allWireCaps) + 1), Reason: "v2 request capability count exceeds MaxCapabilities"}
			r.Fail(perr)
			return V2CommandRequest{}, perr
		}
		capBytes += len(line)
		if capBytes > limits.MaxCapabilityBytes {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Limit: LimitCapabilityBytes, Bound: int64(limits.MaxCapabilityBytes), Observed: int64(capBytes), Reason: "v2 request capability bytes exceed MaxCapabilityBytes"}
			r.Fail(perr)
			return V2CommandRequest{}, perr
		}
		key, val, hasEq := strings.Cut(line, "=")
		if !isValidV2CapKey(key) || (hasEq && !isValidV2CapValue(val)) {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "capabilities", Reason: fmt.Sprintf("malformed v2 request capability %q", line)}
			r.Fail(perr)
			return V2CommandRequest{}, perr
		}
		allWireCaps = append(allWireCaps, Capability{Name: key, Value: val, HasValue: hasEq})
		switch key {
		case "server-option":
			if hasEq {
				serverOpts = append(serverOpts, val)
			}
		case "promisor-remote":
			if !hasEq || val == "" || sawPromisorPacket {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "promisor-remote", Reason: "bare, empty, or duplicate promisor-remote capability packet"}
				r.Fail(perr)
				return V2CommandRequest{}, perr
			}
			sawPromisorPacket = true
			rawPromisorReply = val
		default:
			filteredCapItems = append(filteredCapItems, Capability{Name: key, Value: val, HasValue: hasEq})
		}
	}
	_ = sawDelim

	var args []string
	for {
		pktOff := r.TotalBytes()
		kind, line, lErr := r.ReadText(ctx, true)
		if lErr != nil {
			if errors.Is(lErr, io.EOF) {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "flush", Reason: "unexpected EOF in v2 command arguments", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return V2CommandRequest{}, perr
			}
			return V2CommandRequest{}, wrapProtocolError(ctx, lErr, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		if kind == pktline.KindFlush {
			break
		}
		if kind != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "args", Reason: "unexpected control packet or NUL in v2 command arguments"}
			r.Fail(perr)
			return V2CommandRequest{}, perr
		}
		args = append(args, line)
	}

	wireSelCaps := CapabilityList{items: allWireCaps}
	if err := ValidateClientCapabilities(advertised, wireSelCaps, pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase); err != nil {
		r.Fail(err)
		return V2CommandRequest{}, err
	}
	negotiatedFmt, fErr := ResolveSelectedFormat(advertised, wireSelCaps, expectedFormat, pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase)
	if fErr != nil {
		r.Fail(fErr)
		return V2CommandRequest{}, fErr
	}

	var acceptedPromisors []string
	if sawPromisorPacket {
		names, pErr := ParsePromisorRemoteReply(rawPromisorReply, advertisedPromisors, events)
		if pErr != nil {
			r.Fail(pErr)
			return V2CommandRequest{}, pErr
		}
		acceptedPromisors = names
	}

	return V2CommandRequest{
		Command:               cmdName,
		Format:                negotiatedFmt,
		Capabilities:          CapabilityList{items: filteredCapItems},
		ServerOptions:         serverOpts,
		AcceptedPromisorNames: acceptedPromisors,
		Args:                  args,
	}, nil
}

// V2LsRefsArgs holds arguments for protocol v2 `ls-refs`.
type V2LsRefsArgs struct {
	Symrefs     bool
	Peel        bool
	Unborn      bool
	RefPrefixes []string
}

// EncodeV2LsRefsArgs validates and formats `ls-refs` argument strings against
// advertised capabilities.
func EncodeV2LsRefsArgs(args V2LsRefsArgs, advertised CapabilityList) ([]string, error) {
	lsFeats := V2FeatureSet(advertised, "ls-refs")
	if args.Unborn && !lsFeats["unborn"] {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "ls-refs", Direction: pktline.DirectionWrite, Field: "unborn", Reason: "unborn requested when server did not advertise ls-refs=unborn"}
	}
	var out []string
	if args.Symrefs {
		out = append(out, "symrefs")
	}
	if args.Peel {
		out = append(out, "peel")
	}
	if args.Unborn {
		out = append(out, "unborn")
	}
	for _, pfx := range args.RefPrefixes {
		if strings.ContainsAny(pfx, "\x00\n") {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "ls-refs", Direction: pktline.DirectionWrite, Field: "ref-prefix", Reason: "ref-prefix contains NUL or LF"}
		}
		out = append(out, "ref-prefix "+pfx)
	}
	return out, nil
}

// DecodeV2LsRefsArgs parses `ls-refs` arguments under advertised capabilities.
func DecodeV2LsRefsArgs(rawArgs []string, advertised CapabilityList) (V2LsRefsArgs, error) {
	lsFeats := V2FeatureSet(advertised, "ls-refs")
	var out V2LsRefsArgs
	for _, a := range rawArgs {
		switch {
		case a == "symrefs":
			out.Symrefs = true
		case a == "peel":
			out.Peel = true
		case a == "unborn":
			if !lsFeats["unborn"] {
				return V2LsRefsArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "ls-refs", Direction: pktline.DirectionRead, Field: "unborn", Reason: "unborn argument received without advertised ls-refs=unborn"}
			}
			out.Unborn = true
		case strings.HasPrefix(a, "ref-prefix "):
			pfx := strings.TrimPrefix(a, "ref-prefix ")
			if strings.ContainsAny(pfx, "\x00\n") {
				return V2LsRefsArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "ls-refs", Direction: pktline.DirectionRead, Field: "ref-prefix", Reason: "ref-prefix contains NUL or LF"}
			}
			out.RefPrefixes = append(out.RefPrefixes, pfx)
		default:
			return V2LsRefsArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "ls-refs", Direction: pktline.DirectionRead, Field: "arg", Reason: fmt.Sprintf("unknown ls-refs argument %q", a)}
		}
	}
	return out, nil
}

// V2LsRefRecord represents one reference line in an `ls-refs` response.
type V2LsRefRecord struct {
	Name         reference.Name
	ID           object.ID
	Unborn       bool
	SymrefTarget reference.Name
	HasSymref    bool
	PeeledID     object.ID
	HasPeeled    bool
}

// WriteV2LsRefsReply validates and writes an `ls-refs` response through its
// terminating flush packet.
func WriteV2LsRefsReply(
	ctx context.Context,
	w *pktline.Writer,
	format object.Format,
	allowUnborn bool,
	records []V2LsRefRecord,
	limits WireLimits,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV2LsRefsReply is misuse")
	}
	const phase = "ls-refs"
	if !format.Valid() {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	for _, rec := range records {
		if err := checkIDFormat(format, rec.ID); err != nil {
			return err
		}
		if rec.HasPeeled {
			if err := checkIDFormat(format, rec.PeeledID); err != nil {
				return err
			}
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}

	lines := make([]string, 0, len(records))
	for _, rec := range records {
		if _, err := ValidateWireRefName(rec.Name.String(), "Name", pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, true, phase, 0); err != nil {
			return err
		}
		var b strings.Builder
		if rec.Unborn {
			if !allowUnborn || rec.Name.String() != "HEAD" || rec.HasPeeled {
				return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "unborn", Reason: "unborn ls-refs record requires allowUnborn, HEAD, and no peeled id"}
			}
			b.WriteString("unborn ")
			b.WriteString(rec.Name.String())
		} else {
			hexID, err := FormatWireID(format, rec.ID, "ID", ServiceUploadPack, ProtocolV2, true, phase)
			if err != nil {
				return err
			}
			if rec.ID.IsNull() {
				return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "ID", Reason: "ls-refs record id must be non-null"}
			}
			b.WriteString(hexID)
			b.WriteByte(' ')
			b.WriteString(rec.Name.String())
		}
		if rec.HasSymref {
			if _, err := ValidateWireRefName(rec.SymrefTarget.String(), "SymrefTarget", pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, true, phase, 0); err != nil {
				return err
			}
			b.WriteString(" symref-target:")
			b.WriteString(rec.SymrefTarget.String())
		}
		if rec.HasPeeled {
			peeledHex, err := FormatWireID(format, rec.PeeledID, "PeeledID", ServiceUploadPack, ProtocolV2, true, phase)
			if err != nil {
				return err
			}
			if rec.PeeledID.IsNull() {
				return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "PeeledID", Reason: "peeled id must be non-null"}
			}
			b.WriteString(" peeled:")
			b.WriteString(peeledHex)
		}
		lines = append(lines, b.String())
	}

	wireLens := make([]int, 0, len(lines)+1)
	for _, l := range lines {
		wireLens = append(wireLens, textPacketWireLength(l))
	}
	wireLens = append(wireLens, pktline.HeaderLength)
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, ProtocolV2, true, phase, wireLens); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)
	for _, l := range lines {
		if _, err := w.WriteText(ctx, l); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
	}
	return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, ProtocolV2, true, phase, limits)
}

// ReadV2LsRefsReply decodes an `ls-refs` response through flush, accepting
// extra references outside requested prefixes so exact prefix filtering belongs
// to the caller's listing operation.
func ReadV2LsRefsReply(
	ctx context.Context,
	r *pktline.Reader,
	format object.Format,
	allowUnborn bool,
	limits WireLimits,
) ([]V2LsRefRecord, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV2LsRefsReply is misuse")
	}
	const phase = "ls-refs"
	if !format.Valid() {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)

	var out []V2LsRefRecord
	for {
		pktOff := r.TotalBytes()
		k, line, err := r.ReadText(ctx, true)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "flush", Reason: "unexpected EOF in ls-refs response", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return nil, perr
			}
			return nil, wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		if k == pktline.KindFlush {
			return out, nil
		}
		if k != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ls-refs", Reason: "unexpected control packet or NUL in ls-refs response"}
			r.Fail(perr)
			return nil, perr
		}

		tokens := strings.Split(line, " ")
		if len(tokens) < 2 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ls-refs", Reason: fmt.Sprintf("malformed ls-refs record %q", line)}
			r.Fail(perr)
			return nil, perr
		}
		refName, nErr := ValidateWireRefName(tokens[1], "ref", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, pktOff)
		if nErr != nil {
			r.Fail(nErr)
			return nil, nErr
		}

		var rec V2LsRefRecord
		rec.Name = refName
		if tokens[0] == "unborn" {
			if !allowUnborn || refName.String() != "HEAD" {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "unborn", Reason: "unexpected unborn record"}
				r.Fail(perr)
				return nil, perr
			}
			rec.Unborn = true
		} else {
			id, idErr := ParseWireID(format, tokens[0], "oid", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return nil, idErr
			}
			if id.IsNull() {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "oid", Reason: "null oid in ls-refs response"}
				r.Fail(perr)
				return nil, perr
			}
			rec.ID = id
		}

		for _, attr := range tokens[2:] {
			switch {
			case strings.HasPrefix(attr, "symref-target:"):
				if rec.HasSymref || rec.HasPeeled {
					perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "symref-target", Reason: "duplicate or out-of-order symref-target attribute"}
					r.Fail(perr)
					return nil, perr
				}
				tgt, tErr := ValidateWireRefName(strings.TrimPrefix(attr, "symref-target:"), "symref-target", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, pktOff)
				if tErr != nil {
					r.Fail(tErr)
					return nil, tErr
				}
				rec.SymrefTarget = tgt
				rec.HasSymref = true
			case strings.HasPrefix(attr, "peeled:"):
				if rec.Unborn || rec.HasPeeled {
					perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "peeled", Reason: "invalid or duplicate peeled attribute"}
					r.Fail(perr)
					return nil, perr
				}
				pID, pErr := ParseWireID(format, strings.TrimPrefix(attr, "peeled:"), "peeled", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, pktOff)
				if pErr != nil {
					r.Fail(pErr)
					return nil, pErr
				}
				if pID.IsNull() {
					perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "peeled", Reason: "null peeled oid"}
					r.Fail(perr)
					return nil, perr
				}
				rec.PeeledID = pID
				rec.HasPeeled = true
			default:
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "attr", Reason: fmt.Sprintf("unknown ls-refs attribute %q", attr)}
				r.Fail(perr)
				return nil, perr
			}
		}
		out = append(out, rec)
	}
}

// V2FetchArgs holds parsed or outgoing arguments for protocol v2 `fetch`.
type V2FetchArgs struct {
	Wants                []object.ID
	WantRefs             []reference.Name
	Haves                []object.ID
	Done                 bool
	ThinPack             bool
	NoProgress           bool
	IncludeTag           bool
	OFSDelta             bool
	Shallow              []object.ID
	Depth                DepthSpec
	FilterSpec           string
	SidebandAll          bool
	PackfileURIProtocols []string
	WaitForDone          bool
}

func hasAnyV2Want(a V2FetchArgs) bool {
	return len(a.Wants) > 0 || len(a.WantRefs) > 0
}

// EncodeV2FetchArgs validates client v2 `fetch` invariants and formats wire
// argument strings.
func EncodeV2FetchArgs(format object.Format, args V2FetchArgs, advertised CapabilityList) ([]string, error) {
	const phase = "fetch"
	if !format.Valid() {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	if err := checkIDSliceFormat(format, args.Wants); err != nil {
		return nil, err
	}
	if err := checkIDSliceFormat(format, args.Haves); err != nil {
		return nil, err
	}
	if err := checkIDSliceFormat(format, args.Shallow); err != nil {
		return nil, err
	}
	feats := V2FeatureSet(advertised, "fetch")

	for _, wID := range args.Wants {
		if _, err := FormatWireID(format, wID, "Wants", ServiceUploadPack, ProtocolV2, true, phase); err != nil {
			return nil, err
		}
		if wID.IsNull() {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Wants", Reason: "want id must be non-null"}
		}
	}
	for _, hID := range args.Haves {
		if _, err := FormatWireID(format, hID, "Haves", ServiceUploadPack, ProtocolV2, true, phase); err != nil {
			return nil, err
		}
		if hID.IsNull() {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Haves", Reason: "have id must be non-null"}
		}
	}
	for _, shID := range args.Shallow {
		if _, err := FormatWireID(format, shID, "Shallow", ServiceUploadPack, ProtocolV2, true, phase); err != nil {
			return nil, err
		}
		if shID.IsNull() {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Shallow", Reason: "shallow id must be non-null"}
		}
	}

	if !hasAnyV2Want(args) && !args.WaitForDone {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Wants", Reason: "client must not send v2 fetch with neither wants nor wait-for-done"}
	}
	if args.WaitForDone && !args.Done && len(args.Haves) == 0 {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "WaitForDone", Reason: "client with no haves for wait-for-done must end negotiation locally"}
	}
	if len(args.Haves) == 0 && !args.Done {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Done", Reason: "client v2 fetch with no haves must include done"}
	}

	if err := validateDepthSpec(args.Depth, pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, phase); err != nil {
		return nil, err
	}
	hasShallowExt := len(args.Shallow) > 0 || args.Depth.Deepen > 0 || args.Depth.DeepenRelative || args.Depth.DeepenSince.IsSet() || len(args.Depth.DeepenNot) > 0
	if hasShallowExt && !feats["shallow"] {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "shallow", Reason: "shallow/deepen arguments require advertised fetch=shallow"}
	}
	if args.FilterSpec != "" && !feats["filter"] {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "filter", Reason: "filter argument requires advertised fetch=filter"}
	}
	var normFilter string
	if args.FilterSpec != "" {
		var err error
		normFilter, err = NormalizeFilterSpec(args.FilterSpec, pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, phase)
		if err != nil {
			return nil, err
		}
	}
	if len(args.WantRefs) > 0 && !feats["ref-in-want"] {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "want-ref", Reason: "want-ref requires advertised fetch=ref-in-want"}
	}
	seenWantRefs := make(map[string]struct{}, len(args.WantRefs))
	for _, wr := range args.WantRefs {
		if _, err := ValidateWireRefName(wr.String(), "want-ref", pktline.DirectionWrite, ServiceUploadPack, ProtocolV2, true, phase, 0); err != nil {
			return nil, err
		}
		if _, dup := seenWantRefs[wr.String()]; dup {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "want-ref", Reason: fmt.Sprintf("duplicate want-ref %q", wr)}
		}
		seenWantRefs[wr.String()] = struct{}{}
	}
	if args.SidebandAll && !feats["sideband-all"] {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "sideband-all", Reason: "sideband-all requires advertised fetch=sideband-all"}
	}
	if len(args.PackfileURIProtocols) > 0 {
		if !feats["packfile-uris"] {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "packfile-uris", Reason: "packfile-uris requires advertised fetch=packfile-uris"}
		}
		for _, proto := range args.PackfileURIProtocols {
			if proto != "http" && proto != "https" {
				return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "packfile-uris", Reason: fmt.Sprintf("unsupported packfile-uris protocol %q", proto)}
			}
		}
	}
	if args.WaitForDone && !feats["wait-for-done"] {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "wait-for-done", Reason: "wait-for-done requires advertised fetch=wait-for-done"}
	}

	var out []string
	if args.ThinPack {
		out = append(out, "thin-pack")
	}
	if args.NoProgress {
		out = append(out, "no-progress")
	}
	if args.IncludeTag {
		out = append(out, "include-tag")
	}
	if args.OFSDelta {
		out = append(out, "ofs-delta")
	}
	if args.SidebandAll {
		out = append(out, "sideband-all")
	}
	if args.WaitForDone {
		out = append(out, "wait-for-done")
	}
	for _, wID := range args.Wants {
		out = append(out, "want "+wID.String())
	}
	for _, wr := range args.WantRefs {
		out = append(out, "want-ref "+wr.String())
	}
	for _, shID := range args.Shallow {
		out = append(out, "shallow "+shID.String())
	}
	if args.Depth.Deepen > 0 {
		out = append(out, "deepen "+strconv.Itoa(args.Depth.Deepen))
	}
	if args.Depth.DeepenRelative {
		out = append(out, "deepen-relative")
	}
	if ts, ok := args.Depth.DeepenSince.Get(); ok {
		out = append(out, "deepen-since "+strconv.FormatInt(ts, 10))
	}
	for _, rev := range args.Depth.DeepenNot {
		out = append(out, "deepen-not "+rev)
	}
	if normFilter != "" {
		out = append(out, "filter "+normFilter)
	}
	if len(args.PackfileURIProtocols) > 0 {
		out = append(out, "packfile-uris "+strings.Join(args.PackfileURIProtocols, ","))
	}
	for _, hID := range args.Haves {
		out = append(out, "have "+hID.String())
	}
	if args.Done {
		out = append(out, "done")
	}
	return out, nil
}

// DecodeV2FetchArgs parses server-received v2 `fetch` arguments against
// advertised features. If the parsed request has neither wants nor
// wait-for-done and errWriter is non-nil, DecodeV2FetchArgs emits `ERR empty
// fetch request` before returning [*ProtocolError].
func DecodeV2FetchArgs(
	ctx context.Context,
	rawArgs []string,
	format object.Format,
	advertised CapabilityList,
	errWriter *pktline.Writer,
) (V2FetchArgs, error) {
	if ctx == nil {
		panic("transport: nil context.Context in DecodeV2FetchArgs is misuse")
	}
	const phase = "fetch"
	if !format.Valid() {
		return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	feats := V2FeatureSet(advertised, "fetch")
	var out V2FetchArgs
	seenWantRef := make(map[string]struct{})
	sawPackfileURIs := false

	for _, a := range rawArgs {
		switch {
		case a == "done":
			out.Done = true
		case a == "thin-pack":
			out.ThinPack = true
		case a == "no-progress":
			out.NoProgress = true
		case a == "include-tag":
			out.IncludeTag = true
		case a == "ofs-delta":
			out.OFSDelta = true
		case a == "sideband-all":
			if !feats["sideband-all"] {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "sideband-all", Reason: "sideband-all without advertised fetch=sideband-all"}
			}
			out.SidebandAll = true
		case a == "wait-for-done":
			if !feats["wait-for-done"] {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "wait-for-done", Reason: "wait-for-done without advertised fetch=wait-for-done"}
			}
			out.WaitForDone = true
		case a == "deepen-relative":
			if !feats["shallow"] {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "deepen-relative", Reason: "deepen-relative without advertised fetch=shallow"}
			}
			out.Depth.DeepenRelative = true
		case strings.HasPrefix(a, "want "):
			id, err := ParseWireID(format, strings.TrimPrefix(a, "want "), "want", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, 0)
			if err != nil {
				return V2FetchArgs{}, err
			}
			if id.IsNull() {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "want", Reason: "null want id"}
			}
			out.Wants = append(out.Wants, id)
		case strings.HasPrefix(a, "want-ref "):
			if !feats["ref-in-want"] {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "want-ref", Reason: "want-ref without advertised fetch=ref-in-want"}
			}
			rawRef := strings.TrimPrefix(a, "want-ref ")
			refName, err := ValidateWireRefName(rawRef, "want-ref", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, 0)
			if err != nil {
				return V2FetchArgs{}, err
			}
			if _, dup := seenWantRef[rawRef]; dup {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "want-ref", Reason: fmt.Sprintf("duplicate want-ref %q", rawRef)}
			}
			seenWantRef[rawRef] = struct{}{}
			out.WantRefs = append(out.WantRefs, refName)
		case strings.HasPrefix(a, "have "):
			id, err := ParseWireID(format, strings.TrimPrefix(a, "have "), "have", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, 0)
			if err != nil {
				return V2FetchArgs{}, err
			}
			if id.IsNull() {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "have", Reason: "null have id"}
			}
			out.Haves = append(out.Haves, id)
		case strings.HasPrefix(a, "shallow "):
			if !feats["shallow"] {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "shallow", Reason: "shallow without advertised fetch=shallow"}
			}
			id, err := ParseWireID(format, strings.TrimPrefix(a, "shallow "), "shallow", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, 0)
			if err != nil {
				return V2FetchArgs{}, err
			}
			if id.IsNull() {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "shallow", Reason: "null shallow id"}
			}
			out.Shallow = append(out.Shallow, id)
		case strings.HasPrefix(a, "deepen "):
			if !feats["shallow"] || out.Depth.Deepen > 0 {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "deepen", Reason: "unadvertised or duplicate deepen"}
			}
			dep, err := parsePositiveDecimalInt(strings.TrimPrefix(a, "deepen "))
			if err != nil {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "deepen", Reason: err.Error(), Cause: err}
			}
			out.Depth.Deepen = dep
		case strings.HasPrefix(a, "deepen-since "):
			if !feats["shallow"] || out.Depth.DeepenSince.IsSet() {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "deepen-since", Reason: "unadvertised or duplicate deepen-since"}
			}
			ts, err := strconv.ParseInt(strings.TrimPrefix(a, "deepen-since "), 10, 64)
			if err != nil {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "deepen-since", Reason: "invalid deepen-since timestamp", Cause: err}
			}
			out.Depth.DeepenSince = opt.Of(ts)
		case strings.HasPrefix(a, "deepen-not "):
			if !feats["shallow"] {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "deepen-not", Reason: "deepen-not without advertised fetch=shallow"}
			}
			out.Depth.DeepenNot = append(out.Depth.DeepenNot, strings.TrimPrefix(a, "deepen-not "))
		case strings.HasPrefix(a, "filter "):
			if !feats["filter"] || out.FilterSpec != "" {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "filter", Reason: "unadvertised or duplicate filter"}
			}
			norm, err := NormalizeFilterSpec(strings.TrimPrefix(a, "filter "), pktline.DirectionRead, ServiceUploadPack, ProtocolV2, phase)
			if err != nil {
				return V2FetchArgs{}, err
			}
			out.FilterSpec = norm
		case strings.HasPrefix(a, "packfile-uris "):
			if !feats["packfile-uris"] || sawPackfileURIs {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "packfile-uris", Reason: "unadvertised or duplicate packfile-uris"}
			}
			sawPackfileURIs = true
			rawProtos := strings.TrimPrefix(a, "packfile-uris ")
			if rawProtos == "" {
				return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "packfile-uris", Reason: "empty packfile-uris protocol list"}
			}
			for proto := range strings.SplitSeq(rawProtos, ",") {
				if proto != "http" && proto != "https" {
					return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "packfile-uris", Reason: fmt.Sprintf("unsupported packfile-uris protocol %q", proto)}
				}
				out.PackfileURIProtocols = append(out.PackfileURIProtocols, proto)
			}
		default:
			return V2FetchArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "arg", Reason: fmt.Sprintf("unknown v2 fetch argument %q", a)}
		}
	}

	if err := validateDepthSpec(out.Depth, pktline.DirectionRead, ServiceUploadPack, ProtocolV2, phase); err != nil {
		return V2FetchArgs{}, err
	}
	if !hasAnyV2Want(out) && !out.WaitForDone {
		if errWriter != nil && ctx.Err() == nil {
			_ = errWriter.WriteErr(ctx, "empty fetch request")
		}
		return V2FetchArgs{}, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "wants",
			Reason:     "empty fetch request",
		}
	}
	return out, nil
}

// WantedRef records one resolved `<oid> <ref>` entry in a v2 `wanted-refs`
// response section.
type WantedRef struct {
	Name reference.Name
	ID   object.ID
}

// PackfileURI records one `<pack-checksum> <URI>` entry in a v2 `packfile-uris`
// response section.
type PackfileURI struct {
	Checksum object.ID
	URI      string
}

// V2Acknowledgments describes the `acknowledgments` section of a v2 `fetch`
// response.
type V2Acknowledgments struct {
	NAK   bool
	ACKs  []object.ID
	Ready bool
}

// V2FetchResponse holds the parsed metadata sections and optional pack stream
// of a protocol v2 `fetch` response.
type V2FetchResponse struct {
	HasAcknowledgments bool
	Acknowledgments    V2Acknowledgments
	HasShallowInfo     bool
	ShallowInfo        ShallowUpdate
	HasWantedRefs      bool
	WantedRefs         []WantedRef
	HasPackfileURIs    bool
	PackfileURIs       []PackfileURI
	Pack               *PackStream
}

// HasPackfile reports whether r carries a `packfile` section stream (`r.Pack != nil`).
func (r V2FetchResponse) HasPackfile() bool {
	return r.Pack != nil
}

// WriteV2FetchResponse validates and writes a protocol v2 `fetch` response in
// canonical section order (`acknowledgments`, `shallow-info`, `wanted-refs`,
// `packfile-uris`, `packfile`), wrapping all data packets in sideband when
// reqArgs.SidebandAll is true. Callers supply pack bytes via packReader (or
// resp.Pack when packReader is nil, never both).
func WriteV2FetchResponse(
	ctx context.Context,
	w *pktline.Writer,
	format object.Format,
	reqArgs V2FetchArgs,
	resp V2FetchResponse,
	packReader io.Reader,
	limits WireLimits,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV2FetchResponse is misuse")
	}
	const phase = "fetch-response"
	effectivePack := packReader
	if effectivePack == nil && resp.Pack != nil {
		effectivePack = resp.Pack
	}
	if err := validateV2FetchResponseSections(format, reqArgs, resp, effectivePack != nil, pktline.DirectionWrite, phase); err != nil {
		return err
	}
	if packReader != nil && resp.Pack != nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Pack", Reason: "cannot supply both packReader and resp.Pack simultaneously"}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}
	packReader = effectivePack

	// Preflight all metadata section packets BEFORE writing any bytes.
	bandExtra := 0
	if reqArgs.SidebandAll {
		bandExtra = 1
	}
	var preLens []int
	preWroteSec := false
	addPreLine := func(line string) {
		preLens = append(preLens, textPacketWireLength(line)+bandExtra)
	}
	addPreSec := func(name string) {
		if preWroteSec {
			preLens = append(preLens, pktline.HeaderLength)
		}
		preWroteSec = true
		addPreLine(name)
	}
	if resp.HasAcknowledgments {
		addPreSec("acknowledgments")
		if resp.Acknowledgments.NAK {
			addPreLine("NAK")
		}
		for _, id := range resp.Acknowledgments.ACKs {
			addPreLine("ACK " + id.String())
		}
		if resp.Acknowledgments.Ready {
			addPreLine("ready")
		}
	}
	if resp.HasShallowInfo {
		addPreSec("shallow-info")
		for _, id := range resp.ShallowInfo.Shallow {
			addPreLine("shallow " + id.String())
		}
		for _, id := range resp.ShallowInfo.Unshallow {
			addPreLine("unshallow " + id.String())
		}
	}
	if resp.HasWantedRefs {
		addPreSec("wanted-refs")
		for _, wr := range resp.WantedRefs {
			addPreLine(wr.ID.String() + " " + wr.Name.String())
		}
	}
	if resp.HasPackfileURIs {
		addPreSec("packfile-uris")
		for _, u := range resp.PackfileURIs {
			addPreLine(u.Checksum.String() + " " + u.URI)
		}
	}
	if packReader != nil {
		addPreSec("packfile")
	} else {
		preLens = append(preLens, pktline.HeaderLength)
	}
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, ProtocolV2, true, phase, preLens); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)
	var mux *pktline.SidebandMux
	if reqArgs.SidebandAll {
		var err error
		mux, err = pktline.NewSidebandMux(w, pktline.Sideband64k)
		if err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
	}

	writeLine := func(line string) error {
		if mux != nil {
			_, err := mux.WriteText(ctx, pktline.BandData, line)
			return err
		}
		_, err := w.WriteText(ctx, line)
		return err
	}
	writeDelim := func() error {
		if mux != nil {
			return mux.Delim(ctx)
		}
		return w.WriteDelim(ctx)
	}

	wroteSection := false
	nextSection := func(name string) error {
		if wroteSection {
			if err := writeDelim(); err != nil {
				return err
			}
		}
		wroteSection = true
		return writeLine(name)
	}

	if resp.HasAcknowledgments {
		if err := nextSection("acknowledgments"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		if resp.Acknowledgments.NAK {
			if err := writeLine("NAK"); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
		}
		for _, id := range resp.Acknowledgments.ACKs {
			if err := writeLine("ACK " + id.String()); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
		}
		if resp.Acknowledgments.Ready {
			if err := writeLine("ready"); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
		}
	}

	if resp.HasShallowInfo {
		if err := nextSection("shallow-info"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		for _, id := range resp.ShallowInfo.Shallow {
			if err := writeLine("shallow " + id.String()); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
		}
		for _, id := range resp.ShallowInfo.Unshallow {
			if err := writeLine("unshallow " + id.String()); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
		}
	}

	if resp.HasWantedRefs {
		if err := nextSection("wanted-refs"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		for _, wr := range resp.WantedRefs {
			if err := writeLine(wr.ID.String() + " " + wr.Name.String()); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
		}
	}

	if resp.HasPackfileURIs {
		if err := nextSection("packfile-uris"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		for _, u := range resp.PackfileURIs {
			if err := writeLine(u.Checksum.String() + " " + u.URI); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
		}
	}

	if packReader != nil {
		if err := nextSection("packfile"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		packMux := mux
		if packMux == nil {
			var err error
			packMux, err = pktline.NewSidebandMux(w, pktline.Sideband64k)
			if err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
		}
		if _, err := io.Copy(packMux.DataWriter(ctx), packReader); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		return wrapProtocolError(ctx, packMux.Flush(ctx), ServiceUploadPack, ProtocolV2, true, phase, limits)
	}

	return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, ProtocolV2, true, phase, limits)
}

func validateV2FetchResponseSections(
	format object.Format,
	reqArgs V2FetchArgs,
	resp V2FetchResponse,
	hasPack bool,
	dir pktline.Direction,
	phase string,
) error {
	mkErr := func(field, reason string) error {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: dir, Field: field, Reason: reason}
	}
	if !format.Valid() {
		return mkErr("Format", "invalid format")
	}
	// Check all local IDs for FormatMismatchError FIRST ahead of structural section
	// rules.
	if err := checkIDSliceFormat(format, reqArgs.Wants); err != nil {
		return err
	}
	if err := checkIDSliceFormat(format, reqArgs.Haves); err != nil {
		return err
	}
	if err := checkIDSliceFormat(format, reqArgs.Shallow); err != nil {
		return err
	}
	if resp.HasAcknowledgments {
		if err := checkIDSliceFormat(format, resp.Acknowledgments.ACKs); err != nil {
			return err
		}
	}
	if resp.HasShallowInfo {
		if err := checkIDSliceFormat(format, resp.ShallowInfo.Shallow); err != nil {
			return err
		}
		if err := checkIDSliceFormat(format, resp.ShallowInfo.Unshallow); err != nil {
			return err
		}
	}
	if resp.HasWantedRefs {
		for _, wr := range resp.WantedRefs {
			if err := checkIDFormat(format, wr.ID); err != nil {
				return err
			}
		}
	}
	if resp.HasPackfileURIs {
		for _, u := range resp.PackfileURIs {
			if err := checkIDFormat(format, u.Checksum); err != nil {
				return err
			}
		}
	}

	// Wait-for-done without done rule.
	if reqArgs.WaitForDone && !reqArgs.Done {
		if !resp.HasAcknowledgments || resp.Acknowledgments.Ready || hasPack || resp.HasShallowInfo || resp.HasWantedRefs || resp.HasPackfileURIs {
			return mkErr("wait-for-done", "wait-for-done without done must return acknowledgments only without ready or packfile")
		}
	}

	effectiveDone := reqArgs.Done || (hasAnyV2Want(reqArgs) && len(reqArgs.Haves) == 0 && !(reqArgs.WaitForDone && !reqArgs.Done))
	if reqArgs.Done && resp.HasAcknowledgments {
		return mkErr("acknowledgments", "response to v2 fetch containing done must omit acknowledgments")
	}

	if resp.HasAcknowledgments {
		acks := resp.Acknowledgments
		if acks.NAK && len(acks.ACKs) > 0 {
			return mkErr("acknowledgments", "acknowledgments must not contain both NAK and ACK records")
		}
		if !acks.NAK && len(acks.ACKs) == 0 && !acks.Ready {
			return mkErr("acknowledgments", "acknowledgments section must contain NAK, ACK, or ready")
		}
		for _, id := range acks.ACKs {
			if _, err := FormatWireID(format, id, "ACK", ServiceUploadPack, ProtocolV2, true, phase); err != nil {
				return err
			}
			if id.IsNull() {
				return mkErr("ACK", "null ACK id")
			}
		}
		if acks.Ready && !hasPack {
			return mkErr("ready", "ready acknowledgment requires a packfile section in the same response")
		}
	}

	if hasPack {
		if !effectiveDone && (!resp.HasAcknowledgments || !resp.Acknowledgments.Ready) {
			return mkErr("packfile", "packfile without done or wants-with-no-haves requires ready acknowledgment")
		}
	} else {
		if !resp.HasAcknowledgments {
			return mkErr("response", "v2 fetch response without packfile must carry an acknowledgments section")
		}
		if resp.HasShallowInfo || resp.HasWantedRefs || resp.HasPackfileURIs {
			return mkErr("sections", "shallow-info, wanted-refs, and packfile-uris require a packfile section")
		}
	}

	if resp.HasShallowInfo {
		if err := validateShallowUpdate(format, reqArgs.Shallow, resp.ShallowInfo, dir, ProtocolV2, phase); err != nil {
			return err
		}
	}

	if resp.HasWantedRefs {
		if len(reqArgs.WantRefs) == 0 {
			return mkErr("wanted-refs", "unsolicited wanted-refs section")
		}
		wantSet := make(map[string]bool, len(reqArgs.WantRefs))
		for _, wr := range reqArgs.WantRefs {
			wantSet[wr.String()] = true
		}
		seenWanted := make(map[string]bool, len(resp.WantedRefs))
		for _, wr := range resp.WantedRefs {
			if _, err := ValidateWireRefName(wr.Name.String(), "wanted-refs", dir, ServiceUploadPack, ProtocolV2, true, phase, 0); err != nil {
				return err
			}
			if !wantSet[wr.Name.String()] || seenWanted[wr.Name.String()] {
				return mkErr("wanted-refs", fmt.Sprintf("unsolicited or duplicate wanted-ref %q", wr.Name))
			}
			seenWanted[wr.Name.String()] = true
			if _, err := FormatWireID(format, wr.ID, "wanted-refs", ServiceUploadPack, ProtocolV2, true, phase); err != nil {
				return err
			}
			if wr.ID.IsNull() {
				return mkErr("wanted-refs", "null wanted-ref id")
			}
		}
		if len(seenWanted) != len(wantSet) {
			return mkErr("wanted-refs", "wanted-refs missing one or more requested want-ref names")
		}
	}

	if resp.HasPackfileURIs {
		if len(reqArgs.PackfileURIProtocols) == 0 {
			return mkErr("packfile-uris", "unsolicited packfile-uris section")
		}
		allowedSchemes := make(map[string]bool, len(reqArgs.PackfileURIProtocols))
		for _, s := range reqArgs.PackfileURIProtocols {
			allowedSchemes[s] = true
		}
		for _, u := range resp.PackfileURIs {
			if _, err := FormatWireID(format, u.Checksum, "packfile-uris", ServiceUploadPack, ProtocolV2, true, phase); err != nil {
				return err
			}
			if u.Checksum.IsNull() {
				return mkErr("packfile-uris", "null packfile checksum")
			}
			scheme, rest, ok := strings.Cut(u.URI, "://")
			if !ok || rest == "" || !allowedSchemes[strings.ToLower(scheme)] || strings.ContainsAny(u.URI, "\x00\r\n ") {
				return mkErr("packfile-uris", fmt.Sprintf("disallowed or malformed packfile URI %q", u.URI))
			}
		}
	}
	return nil
}

// ReadV2FetchResponse decodes all metadata sections of a protocol v2 `fetch`
// response (accepting `shallow-info` and `wanted-refs` in either order while
// preserving all other section-order constraints) and returns an owned
// [*PackStream] when `packfile` is present.
func ReadV2FetchResponse(
	ctx context.Context,
	r *pktline.Reader,
	format object.Format,
	reqArgs V2FetchArgs,
	events EventSink,
	limits WireLimits,
	releaseFn func() error,
) (V2FetchResponse, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV2FetchResponse is misuse")
	}
	const phase = "fetch-response"
	failRelease := func(err error) (V2FetchResponse, error) {
		if releaseFn != nil {
			_ = releaseFn()
		}
		return V2FetchResponse{}, err
	}
	if !format.Valid() {
		return failRelease(&ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"})
	}
	if err := checkIDSliceFormat(format, reqArgs.Wants); err != nil {
		return failRelease(err)
	}
	if err := checkIDSliceFormat(format, reqArgs.Haves); err != nil {
		return failRelease(err)
	}
	if err := checkIDSliceFormat(format, reqArgs.Shallow); err != nil {
		return failRelease(err)
	}
	for _, id := range reqArgs.Shallow {
		if _, err := FormatWireID(format, id, "Shallow", ServiceUploadPack, ProtocolV2, true, phase); err != nil {
			return failRelease(err)
		}
		if id.IsNull() {
			return failRelease(&ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Shallow", Reason: "null client shallow id"})
		}
	}
	if err := validateDepthSpec(reqArgs.Depth, pktline.DirectionRead, ServiceUploadPack, ProtocolV2, phase); err != nil {
		return failRelease(err)
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return failRelease(err)
	}
	if r == nil {
		return failRelease(&ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"})
	}
	if err := ctx.Err(); err != nil {
		return failRelease(err)
	}

	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)

	var sbDemux *pktline.SidebandDemux
	var activePhase atomic.Value
	activePhase.Store(phase)
	if reqArgs.SidebandAll {
		var err error
		sbDemux, err = pktline.NewSidebandDemux(r, pktline.Sideband64k, progressSinkForDynamicPhase(events, ServiceUploadPack, &activePhase))
		if err != nil {
			return failRelease(wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits))
		}
	}

	readFrame := func() (pktline.Kind, string, int64, error) {
		off := r.TotalBytes()
		if sbDemux != nil {
			k, txt, err := sbDemux.ReadText(ctx)
			if err != nil {
				return k, "", off, wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
			}
			return k, txt, off, nil
		}
		k, txt, err := r.ReadText(ctx, true)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "section", Reason: "unexpected EOF in v2 fetch response", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return pktline.KindData, "", off, perr
			}
			return k, "", off, wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		return k, txt, off, nil
	}

	var resp V2FetchResponse
	// Order Ranks: acknowledgments=1, shallow-info/wanted-refs=2, packfile-uris=3, packfile=4.
	lastRank := 0

	for {
		k, header, hdrOff, err := readFrame()
		if err != nil {
			return failRelease(err)
		}
		if k != pktline.KindData || strings.IndexByte(header, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: hdrOff, Field: "section", Reason: fmt.Sprintf("expected v2 section header, got %s %q", k, header)}
			r.Fail(perr)
			return failRelease(perr)
		}

		switch header {
		case "acknowledgments":
			if lastRank >= 1 || resp.HasAcknowledgments {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: hdrOff, Field: "acknowledgments", Reason: "duplicate or out-of-order acknowledgments section"}
				r.Fail(perr)
				return failRelease(perr)
			}
			lastRank = 1
			resp.HasAcknowledgments = true
			term, acks, aErr := readV2AcknowledgmentsBody(readFrame, format, r)
			if aErr != nil {
				return failRelease(aErr)
			}
			resp.Acknowledgments = acks
			if term == pktline.KindFlush {
				if err := validateV2FetchResponseSections(format, reqArgs, resp, false, pktline.DirectionRead, phase); err != nil {
					r.Fail(err)
					return failRelease(err)
				}
				if releaseFn != nil {
					_ = releaseFn()
				}
				return resp, nil
			}

		case "shallow-info":
			if lastRank > 2 || resp.HasShallowInfo {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: hdrOff, Field: "shallow-info", Reason: "duplicate or out-of-order shallow-info section"}
				r.Fail(perr)
				return failRelease(perr)
			}
			lastRank = 2
			resp.HasShallowInfo = true
			term, shUpd, sErr := readV2ShallowBody(readFrame, format, r)
			if sErr != nil {
				return failRelease(sErr)
			}
			resp.ShallowInfo = shUpd
			if term == pktline.KindFlush {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: r.TotalBytes(), Field: "packfile", Reason: "shallow-info section ended with flush without packfile"}
				r.Fail(perr)
				return failRelease(perr)
			}

		case "wanted-refs":
			if lastRank > 2 || resp.HasWantedRefs {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: hdrOff, Field: "wanted-refs", Reason: "duplicate or out-of-order wanted-refs section"}
				r.Fail(perr)
				return failRelease(perr)
			}
			lastRank = 2
			resp.HasWantedRefs = true
			term, wRefs, wErr := readV2WantedRefsBody(readFrame, format, r)
			if wErr != nil {
				return failRelease(wErr)
			}
			resp.WantedRefs = wRefs
			if term == pktline.KindFlush {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: r.TotalBytes(), Field: "packfile", Reason: "wanted-refs section ended with flush without packfile"}
				r.Fail(perr)
				return failRelease(perr)
			}

		case "packfile-uris":
			if lastRank >= 3 || resp.HasPackfileURIs {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: hdrOff, Field: "packfile-uris", Reason: "duplicate or out-of-order packfile-uris section"}
				r.Fail(perr)
				return failRelease(perr)
			}
			lastRank = 3
			resp.HasPackfileURIs = true
			term, uris, uErr := readV2PackfileURIsBody(readFrame, format, r)
			if uErr != nil {
				return failRelease(uErr)
			}
			resp.PackfileURIs = uris
			if term == pktline.KindFlush {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: r.TotalBytes(), Field: "packfile", Reason: "packfile-uris section ended with flush without packfile"}
				r.Fail(perr)
				return failRelease(perr)
			}

		case "packfile":
			if err := validateV2FetchResponseSections(format, reqArgs, resp, true, pktline.DirectionRead, phase); err != nil {
				r.Fail(err)
				return failRelease(err)
			}
			if sbDemux != nil {
				activePhase.Store("pack")
				r.ResetPhase("pack")
				resp.Pack = &PackStream{
					ctx:        ctx,
					service:    ServiceUploadPack,
					version:    ProtocolV2,
					hasVersion: true,
					phase:      "pack",
					limits:     limits,
					demux:      sbDemux,
					releaseFn:  releaseFn,
				}
				return resp, nil
			}
			ps, pErr := newSidebandPackStream(ctx, r, pktline.Sideband64k, events, ServiceUploadPack, ProtocolV2, true, "pack", limits, releaseFn)
			if pErr != nil {
				return V2FetchResponse{}, pErr
			}
			resp.Pack = ps
			return resp, nil

		default:
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: hdrOff, Field: "section", Reason: fmt.Sprintf("unknown v2 fetch response section %q", header)}
			r.Fail(perr)
			return failRelease(perr)
		}
	}
}

func readV2AcknowledgmentsBody(
	readFrame func() (pktline.Kind, string, int64, error),
	format object.Format,
	r *pktline.Reader,
) (pktline.Kind, V2Acknowledgments, error) {
	const phase = "acknowledgments"
	var out V2Acknowledgments
	for {
		k, line, off, err := readFrame()
		if err != nil {
			return k, V2Acknowledgments{}, err
		}
		if k == pktline.KindDelim || k == pktline.KindFlush {
			return k, out, nil
		}
		if k != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "acknowledgments", Reason: "unexpected control packet or NUL in acknowledgments"}
			r.Fail(perr)
			return k, V2Acknowledgments{}, perr
		}
		if out.Ready {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "ready", Reason: "unexpected packet after ready in acknowledgments"}
			r.Fail(perr)
			return k, V2Acknowledgments{}, perr
		}
		switch {
		case line == "NAK":
			if out.NAK || len(out.ACKs) > 0 {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "NAK", Reason: "duplicate NAK or NAK combined with ACK"}
				r.Fail(perr)
				return k, V2Acknowledgments{}, perr
			}
			out.NAK = true
		case line == "ready":
			out.Ready = true
		case strings.HasPrefix(line, "ACK "):
			if out.NAK {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "ACK", Reason: "ACK combined with NAK"}
				r.Fail(perr)
				return k, V2Acknowledgments{}, perr
			}
			id, idErr := ParseWireID(format, strings.TrimPrefix(line, "ACK "), "ACK", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, off)
			if idErr != nil {
				r.Fail(idErr)
				return k, V2Acknowledgments{}, idErr
			}
			if id.IsNull() {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "ACK", Reason: "null ACK id"}
				r.Fail(perr)
				return k, V2Acknowledgments{}, perr
			}
			out.ACKs = append(out.ACKs, id)
		default:
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "acknowledgments", Reason: fmt.Sprintf("unknown acknowledgments record %q", line)}
			r.Fail(perr)
			return k, V2Acknowledgments{}, perr
		}
	}
}

func readV2ShallowBody(
	readFrame func() (pktline.Kind, string, int64, error),
	format object.Format,
	r *pktline.Reader,
) (pktline.Kind, ShallowUpdate, error) {
	const phase = "shallow-info"
	var out ShallowUpdate
	for {
		k, line, off, err := readFrame()
		if err != nil {
			return k, ShallowUpdate{}, err
		}
		if k == pktline.KindDelim || k == pktline.KindFlush {
			return k, out, nil
		}
		if k != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: phase, Reason: "unexpected control packet or NUL"}
			r.Fail(perr)
			return k, ShallowUpdate{}, perr
		}
		switch {
		case strings.HasPrefix(line, "shallow "):
			id, idErr := ParseWireID(format, strings.TrimPrefix(line, "shallow "), "shallow", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, off)
			if idErr != nil {
				r.Fail(idErr)
				return k, ShallowUpdate{}, idErr
			}
			out.Shallow = append(out.Shallow, id)
		case strings.HasPrefix(line, "unshallow "):
			id, idErr := ParseWireID(format, strings.TrimPrefix(line, "unshallow "), "unshallow", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, off)
			if idErr != nil {
				r.Fail(idErr)
				return k, ShallowUpdate{}, idErr
			}
			out.Unshallow = append(out.Unshallow, id)
		default:
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: phase, Reason: fmt.Sprintf("unknown shallow-info record %q", line)}
			r.Fail(perr)
			return k, ShallowUpdate{}, perr
		}
	}
}

func readV2WantedRefsBody(
	readFrame func() (pktline.Kind, string, int64, error),
	format object.Format,
	r *pktline.Reader,
) (pktline.Kind, []WantedRef, error) {
	const phase = "wanted-refs"
	var out []WantedRef
	for {
		k, line, off, err := readFrame()
		if err != nil {
			return k, nil, err
		}
		if k == pktline.KindDelim || k == pktline.KindFlush {
			return k, out, nil
		}
		if k != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: phase, Reason: "unexpected control packet or NUL"}
			r.Fail(perr)
			return k, nil, perr
		}
		oidHex, rawRef, ok := strings.Cut(line, " ")
		if !ok {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: phase, Reason: fmt.Sprintf("malformed wanted-refs record %q", line)}
			r.Fail(perr)
			return k, nil, perr
		}
		id, idErr := ParseWireID(format, oidHex, "wanted-refs", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, off)
		if idErr != nil {
			r.Fail(idErr)
			return k, nil, idErr
		}
		refName, nErr := ValidateWireRefName(rawRef, "wanted-refs", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, off)
		if nErr != nil {
			r.Fail(nErr)
			return k, nil, nErr
		}
		out = append(out, WantedRef{Name: refName, ID: id})
	}
}

func readV2PackfileURIsBody(
	readFrame func() (pktline.Kind, string, int64, error),
	format object.Format,
	r *pktline.Reader,
) (pktline.Kind, []PackfileURI, error) {
	const phase = "packfile-uris"
	var out []PackfileURI
	for {
		k, line, off, err := readFrame()
		if err != nil {
			return k, nil, err
		}
		if k == pktline.KindDelim || k == pktline.KindFlush {
			return k, out, nil
		}
		if k != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: phase, Reason: "unexpected control packet or NUL"}
			r.Fail(perr)
			return k, nil, perr
		}
		sumHex, rawURI, ok := strings.Cut(line, " ")
		if !ok || rawURI == "" {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: phase, Reason: fmt.Sprintf("malformed packfile-uris record %q", line)}
			r.Fail(perr)
			return k, nil, perr
		}
		id, idErr := ParseWireID(format, sumHex, "packfile-uris", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, off)
		if idErr != nil {
			r.Fail(idErr)
			return k, nil, idErr
		}
		out = append(out, PackfileURI{Checksum: id, URI: rawURI})
	}
}

// V2ObjectInfoArgs holds arguments for protocol v2 `object-info`.
type V2ObjectInfoArgs struct {
	WantSize bool
	WantType bool
	IDs      []object.ID
}

// AdvertisedObjectInfoAttributes returns whether the server's `object-info`
// capability offers `size` and `type`, treating a bare `object-info`
// advertisement without `=` as offering `size` and ignoring unknown advertised
// attributes.
func AdvertisedObjectInfoAttributes(advertised CapabilityList) (offersCommand, offersSize, offersType bool) {
	for _, it := range advertised.items {
		if it.Name != "object-info" {
			continue
		}
		offersCommand = true
		if !it.HasValue || it.Value == "" {
			offersSize = true
			continue
		}
		for tok := range strings.FieldsSeq(it.Value) {
			switch tok {
			case "size":
				offersSize = true
			case "type":
				offersType = true
			}
		}
	}
	return offersCommand, offersSize, offersType
}

// EncodeV2ObjectInfoArgs validates and formats `object-info` arguments.
func EncodeV2ObjectInfoArgs(format object.Format, args V2ObjectInfoArgs, advertised CapabilityList) ([]string, error) {
	const phase = "object-info"
	if !format.Valid() {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	if err := checkIDSliceFormat(format, args.IDs); err != nil {
		return nil, err
	}
	offersCmd, offersSize, offersType := AdvertisedObjectInfoAttributes(advertised)
	if !offersCmd {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "object-info", Reason: "server did not advertise object-info"}
	}
	if !args.WantSize && !args.WantType {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "attributes", Reason: "object-info request requires size and/or type"}
	}
	if args.WantSize && !offersSize {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "size", Reason: "server did not advertise object-info size"}
	}
	if args.WantType && !offersType {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "type", Reason: "server did not advertise object-info type"}
	}

	var out []string
	if args.WantSize {
		out = append(out, "size")
	}
	if args.WantType {
		out = append(out, "type")
	}
	for _, id := range args.IDs {
		hexStr, err := FormatWireID(format, id, "IDs", ServiceUploadPack, ProtocolV2, true, phase)
		if err != nil {
			return nil, err
		}
		if id.IsNull() {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "IDs", Reason: "null object-info id"}
		}
		out = append(out, "oid "+hexStr)
	}
	return out, nil
}

// DecodeV2ObjectInfoArgs parses `object-info` request arguments.
func DecodeV2ObjectInfoArgs(rawArgs []string, format object.Format, advertised CapabilityList) (V2ObjectInfoArgs, error) {
	const phase = "object-info"
	if !format.Valid() {
		return V2ObjectInfoArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	offersCmd, offersSize, offersType := AdvertisedObjectInfoAttributes(advertised)
	if !offersCmd {
		return V2ObjectInfoArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "object-info", Reason: "object-info not advertised"}
	}
	var out V2ObjectInfoArgs
	for _, a := range rawArgs {
		switch {
		case a == "size":
			if !offersSize {
				return V2ObjectInfoArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "size", Reason: "size attribute not advertised"}
			}
			out.WantSize = true
		case a == "type":
			if !offersType {
				return V2ObjectInfoArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "type", Reason: "type attribute not advertised"}
			}
			out.WantType = true
		case strings.HasPrefix(a, "oid "):
			id, err := ParseWireID(format, strings.TrimPrefix(a, "oid "), "oid", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, 0)
			if err != nil {
				return V2ObjectInfoArgs{}, err
			}
			if id.IsNull() {
				return V2ObjectInfoArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "oid", Reason: "null object-info id"}
			}
			out.IDs = append(out.IDs, id)
		default:
			return V2ObjectInfoArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "arg", Reason: fmt.Sprintf("unknown object-info argument %q", a)}
		}
	}
	if !out.WantSize && !out.WantType {
		return V2ObjectInfoArgs{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "attributes", Reason: "object-info request missing requested attributes"}
	}
	return out, nil
}

// ObjectInfoEntry represents one requested object's metadata in an
// `object-info` response.
type ObjectInfoEntry struct {
	ID        object.ID
	Available bool
	Size      uint64
	Kind      object.Kind
}

// WriteV2ObjectInfoReply writes an `object-info` response (`size` before `type`
// when both are requested, followed by `<oid> <vals>` or `<oid> ` per requested
// ID and flush; or lone flush when reqArgs.IDs is empty).
func WriteV2ObjectInfoReply(
	ctx context.Context,
	w *pktline.Writer,
	format object.Format,
	reqArgs V2ObjectInfoArgs,
	entries []ObjectInfoEntry,
	limits WireLimits,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV2ObjectInfoReply is misuse")
	}
	const phase = "object-info"
	if !format.Valid() {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	if err := checkIDSliceFormat(format, reqArgs.IDs); err != nil {
		return err
	}
	for _, ent := range entries {
		if err := checkIDFormat(format, ent.ID); err != nil {
			return err
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}
	if !reqArgs.WantSize && !reqArgs.WantType {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "attributes", Reason: "no attributes requested"}
	}
	if len(entries) != len(reqArgs.IDs) {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "entries", Reason: "object-info entry count does not match requested IDs"}
	}

	lines := make([]string, 0, 2+len(entries))
	if len(reqArgs.IDs) > 0 {
		if reqArgs.WantSize {
			lines = append(lines, "size")
		}
		if reqArgs.WantType {
			lines = append(lines, "type")
		}
		for i, ent := range entries {
			hexStr, err := FormatWireID(format, ent.ID, "ID", ServiceUploadPack, ProtocolV2, true, phase)
			if err != nil {
				return err
			}
			if ent.ID.IsNull() {
				return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "ID", Reason: "null object-info id"}
			}
			if ent.ID != reqArgs.IDs[i] {
				return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "ID", Reason: "object-info response ID order must match request order"}
			}
			if !ent.Available {
				lines = append(lines, hexStr+" ")
				continue
			}
			var vals []string
			if reqArgs.WantSize {
				vals = append(vals, strconv.FormatUint(ent.Size, 10))
			}
			if reqArgs.WantType {
				if err := object.ValidateKind(ent.Kind); err != nil {
					return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Kind", Reason: err.Error(), Cause: err}
				}
				vals = append(vals, ent.Kind.String())
			}
			lines = append(lines, hexStr+" "+strings.Join(vals, " "))
		}
	}

	wireLens := make([]int, 0, len(lines)+1)
	for _, l := range lines {
		wireLens = append(wireLens, textPacketWireLength(l))
	}
	wireLens = append(wireLens, pktline.HeaderLength)
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, ProtocolV2, true, phase, wireLens); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)
	for _, l := range lines {
		if _, err := w.WriteText(ctx, l); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
	}
	return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, ProtocolV2, true, phase, limits)
}

// ReadV2ObjectInfoReply decodes and validates an `object-info` response in
// requested ID order.
func ReadV2ObjectInfoReply(
	ctx context.Context,
	r *pktline.Reader,
	format object.Format,
	reqArgs V2ObjectInfoArgs,
	limits WireLimits,
) ([]ObjectInfoEntry, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV2ObjectInfoReply is misuse")
	}
	const phase = "object-info"
	if !format.Valid() {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := checkIDSliceFormat(format, reqArgs.IDs); err != nil {
		return nil, err
	}
	if !reqArgs.WantSize && !reqArgs.WantType {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "attributes", Reason: "object-info request missing requested attributes"}
	}
	for _, id := range reqArgs.IDs {
		if _, err := FormatWireID(format, id, "IDs", ServiceUploadPack, ProtocolV2, true, phase); err != nil {
			return nil, err
		}
		if id.IsNull() {
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "IDs", Reason: "null object-info id"}
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)

	if len(reqArgs.IDs) == 0 {
		off := r.TotalBytes()
		k, line, err := r.ReadText(ctx, true)
		if err != nil {
			return nil, wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		if k != pktline.KindFlush {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "flush", Reason: fmt.Sprintf("expected lone flush for empty object-info request, got %q", line)}
			r.Fail(perr)
			return nil, perr
		}
		return nil, nil
	}

	var wantHeaders []string
	if reqArgs.WantSize {
		wantHeaders = append(wantHeaders, "size")
	}
	if reqArgs.WantType {
		wantHeaders = append(wantHeaders, "type")
	}
	for _, wantHdr := range wantHeaders {
		off := r.TotalBytes()
		k, line, err := r.ReadText(ctx, true)
		if err != nil {
			return nil, wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		if k != pktline.KindData || line != wantHdr {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "header", Reason: fmt.Sprintf("expected echoed attribute %q, got %q (%s)", wantHdr, line, k)}
			r.Fail(perr)
			return nil, perr
		}
	}

	wantCount := make(map[object.ID]int, len(reqArgs.IDs))
	for _, id := range reqArgs.IDs {
		wantCount[id]++
	}
	entriesByID := make(map[object.ID][]ObjectInfoEntry, len(wantCount))
	receivedTotal := 0

	for {
		off := r.TotalBytes()
		k, line, err := r.ReadText(ctx, true)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "flush", Reason: "unexpected EOF in object-info response", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return nil, perr
			}
			return nil, wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		if k == pktline.KindFlush {
			break
		}
		if k != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: phase, Reason: "unexpected control packet or NUL in object-info response"}
			r.Fail(perr)
			return nil, perr
		}

		oidHex, rest, hasSP := strings.Cut(line, " ")
		if !hasSP {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "entry", Reason: fmt.Sprintf("malformed or unrequested header/entry %q in object-info response", line)}
			r.Fail(perr)
			return nil, perr
		}
		id, idErr := ParseWireID(format, oidHex, "oid", pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, phase, off)
		if idErr != nil {
			r.Fail(idErr)
			return nil, idErr
		}
		expectedCopies := wantCount[id]
		if expectedCopies == 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "oid", Reason: fmt.Sprintf("unsolicited object-info id %s", id)}
			r.Fail(perr)
			return nil, perr
		}
		if len(entriesByID[id]) >= expectedCopies {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "oid", Reason: fmt.Sprintf("excess object-info entry for id %s", id)}
			r.Fail(perr)
			return nil, perr
		}

		if rest == "" {
			entriesByID[id] = append(entriesByID[id], ObjectInfoEntry{ID: id, Available: false})
			receivedTotal++
			continue
		}

		fields := strings.Split(rest, " ")
		if len(fields) != len(wantHeaders) {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "values", Reason: fmt.Sprintf("expected %d attribute values for %s, got %d", len(wantHeaders), id, len(fields))}
			r.Fail(perr)
			return nil, perr
		}

		ent := ObjectInfoEntry{ID: id, Available: true}
		idx := 0
		if reqArgs.WantSize {
			szStr := fields[idx]
			idx++
			for i := range len(szStr) {
				if szStr[i] < '0' || szStr[i] > '9' {
					perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "size", Reason: fmt.Sprintf("invalid size %q", szStr)}
					r.Fail(perr)
					return nil, perr
				}
			}
			sz, pErr := strconv.ParseUint(szStr, 10, 64)
			if pErr != nil {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "size", Reason: pErr.Error(), Cause: pErr}
				r.Fail(perr)
				return nil, perr
			}
			ent.Size = sz
		}
		if reqArgs.WantType {
			kVal, kErr := object.ParseKind(fields[idx])
			if kErr != nil {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "type", Reason: kErr.Error(), Cause: kErr}
				r.Fail(perr)
				return nil, perr
			}
			ent.Kind = kVal
		}
		entriesByID[id] = append(entriesByID[id], ent)
		receivedTotal++
	}

	if receivedTotal != len(reqArgs.IDs) {
		perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "oid", Reason: "missing requested id in object-info response"}
		r.Fail(perr)
		return nil, perr
	}
	out := make([]ObjectInfoEntry, len(reqArgs.IDs))
	for i, id := range reqArgs.IDs {
		q := entriesByID[id]
		out[i] = q[0]
		entriesByID[id] = q[1:]
	}
	return out, nil
}

// KeyValue holds one `Key=Value` pair from a `bundle-uri` response.
type KeyValue struct {
	Key   string
	Value string
}

// BundleListMode identifies `bundle.mode` in a version-1 bundle list
// (`all` or `any`).
type BundleListMode string

const (
	// BundleModeAll indicates that every advertised bundle in the list is needed.
	BundleModeAll BundleListMode = "all"
	// BundleModeAny indicates that any single advertised bundle in the list suffices.
	BundleModeAny BundleListMode = "any"
)

// BundleURIEntry describes one `bundle.<id>.*` entry parsed from a version-1
// `bundle-uri` response without contacting any URI.
type BundleURIEntry struct {
	ID               string
	URI              string
	CreationToken    uint64
	HasCreationToken bool
}

// BundleURIResponse holds the raw `key=value` pairs and interpreted version-1
// bundle list (when `bundle.version == 1`) of a `bundle-uri` command response.
type BundleURIResponse struct {
	Pairs       []KeyValue
	SupportedV1 bool
	Version     int
	HasVersion  bool
	Mode        BundleListMode
	Heuristic   string
	Bundles     []BundleURIEntry
	UnknownKeys []KeyValue
}

// EncodeV2BundleURIArgs validates that a `bundle-uri` command request carries
// zero arguments and that `bundle-uri` was advertised (ignoring unknown
// advertised `bundle-uri=<val>` values).
func EncodeV2BundleURIArgs(rawArgs []string, advertised CapabilityList) ([]string, error) {
	if !advertised.Has("bundle-uri") {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "bundle-uri", Direction: pktline.DirectionWrite, Field: "bundle-uri", Reason: "server did not advertise bundle-uri"}
	}
	if len(rawArgs) > 0 {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "bundle-uri", Direction: pktline.DirectionWrite, Field: "args", Reason: "bundle-uri takes no arguments"}
	}
	return nil, nil
}

// DecodeV2BundleURIArgs validates server-received `bundle-uri` arguments.
func DecodeV2BundleURIArgs(rawArgs []string, advertised CapabilityList) error {
	if !advertised.Has("bundle-uri") {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "bundle-uri", Direction: pktline.DirectionRead, Field: "bundle-uri", Reason: "bundle-uri not advertised"}
	}
	if len(rawArgs) > 0 {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: "bundle-uri", Direction: pktline.DirectionRead, Field: "args", Reason: "bundle-uri takes no arguments"}
	}
	return nil
}

// WriteV2BundleURIReply writes `key=value` packets followed by flush for a
// `bundle-uri` response.
func WriteV2BundleURIReply(ctx context.Context, w *pktline.Writer, pairs []KeyValue, limits WireLimits) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV2BundleURIReply is misuse")
	}
	const phase = "bundle-uri"
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}
	pktLens := make([]int, 0, len(pairs)+1)
	for _, kv := range pairs {
		if kv.Key == "" || strings.IndexByte(kv.Key, '=') >= 0 || strings.ContainsAny(kv.Key, "\x00\n") || strings.ContainsAny(kv.Value, "\x00\n") {
			return &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "pair", Reason: "invalid bundle-uri key=value pair"}
		}
		pktLens = append(pktLens, pktline.HeaderLength+len(kv.Key)+1+len(kv.Value)+1)
	}
	pktLens = append(pktLens, pktline.HeaderLength)
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, ProtocolV2, true, phase, pktLens); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)
	for _, kv := range pairs {
		if _, err := w.WriteText(ctx, kv.Key+"="+kv.Value); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
	}
	return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, ProtocolV2, true, phase, limits)
}

// ReadV2BundleURIReply decodes `key=value` records from a `bundle-uri` response
// through flush, rejecting malformed lines without `=` as [*ProtocolError] and
// interpreting bundle-list entries only when `bundle.version == 1` without
// contacting any URI.
func ReadV2BundleURIReply(ctx context.Context, r *pktline.Reader, limits WireLimits) (BundleURIResponse, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV2BundleURIReply is misuse")
	}
	const phase = "bundle-uri"
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(ProtocolV2), phase); err != nil {
		return BundleURIResponse{}, err
	}
	if r == nil {
		return BundleURIResponse{}, &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return BundleURIResponse{}, err
	}
	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), phase)

	var pairs []KeyValue
	for {
		off := r.TotalBytes()
		k, line, err := r.ReadText(ctx, true)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "flush", Reason: "unexpected EOF in bundle-uri response", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return BundleURIResponse{}, perr
			}
			return BundleURIResponse{}, wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, phase, limits)
		}
		if k == pktline.KindFlush {
			break
		}
		if k != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: phase, Reason: "unexpected control packet or NUL in bundle-uri response"}
			r.Fail(perr)
			return BundleURIResponse{}, perr
		}
		key, val, hasEq := strings.Cut(line, "=")
		if !hasEq || key == "" {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: ProtocolV2, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: off, Field: "key=value", Reason: fmt.Sprintf("malformed bundle-uri record %q", line)}
			r.Fail(perr)
			return BundleURIResponse{}, perr
		}
		pairs = append(pairs, KeyValue{Key: key, Value: val})
	}

	resp, err := interpretBundleURIPairs(pairs)
	if err != nil {
		r.Fail(err)
		return BundleURIResponse{}, err
	}
	return resp, nil
}

func interpretBundleURIPairs(pairs []KeyValue) (BundleURIResponse, error) {
	const phase = "bundle-uri"
	bPairs := make([]bundle.KeyValue, len(pairs))
	for i, kv := range pairs {
		bPairs[i] = bundle.KeyValue{Key: kv.Key, Value: kv.Value, HasValue: true}
	}
	parsed, err := bundle.InterpretListPairs(bPairs, bundle.StrictInterpretOptions{Strict: true})
	if err != nil {
		var ibErr *bundle.InvalidBundleError
		if errors.As(err, &ibErr) && ibErr != nil {
			return BundleURIResponse{}, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Field:      ibErr.Field,
				Reason:     ibErr.Reason,
			}
		}
		return BundleURIResponse{}, err
	}

	out := BundleURIResponse{
		Pairs:       slices.Clone(pairs),
		SupportedV1: parsed.SupportedV1,
		Version:     parsed.Version,
		HasVersion:  parsed.HasVersion,
		Mode:        BundleListMode(parsed.Mode),
		Heuristic:   parsed.Heuristic,
	}
	for _, uk := range parsed.UnknownKeys {
		// Note: InterpretListPairs records unknown bundle.heuristic values in UnknownKeys
		// for config files, whereas v2 BundleURIResponse preserves out.Heuristic verbatim!
		if strings.EqualFold(uk.Key, "bundle.heuristic") {
			out.Heuristic = uk.Value
			continue
		}
		out.UnknownKeys = append(out.UnknownKeys, KeyValue{Key: uk.Key, Value: uk.Value})
	}
	for _, e := range parsed.Entries {
		out.Bundles = append(out.Bundles, BundleURIEntry{
			ID:               e.ID,
			URI:              e.URI,
			CreationToken:    e.CreationToken,
			HasCreationToken: e.HasCreationToken,
		})
	}
	return out, nil
}
