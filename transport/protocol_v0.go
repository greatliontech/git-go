package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
)

const emptyRepoCapabilitiesSentinel = "capabilities^{}"

// SymrefEntry records one symbolic-reference mapping (`symref=<Name>:<Target>`)
// advertised in v0/v1 capabilities.
type SymrefEntry struct {
	Name   reference.Name
	Target reference.Name
}

// AdvertisedRef represents one reference advertised in a v0/v1 handshake,
// including its optional peeled tag target.
type AdvertisedRef struct {
	Name      reference.Name
	ID        object.ID
	PeeledID  object.ID
	HasPeeled bool
}

// V0Advertisement holds a decoded or outgoing v0/v1 reference and capability
// advertisement. Symbolic-reference mappings live canonically in Capabilities
// (`symref=<name>:<target>`) and are queried via [V0Advertisement.Symrefs] and
// [V0Advertisement.SymrefTarget].
type V0Advertisement struct {
	Version      ProtocolVersion
	Service      Service
	Format       object.Format
	Capabilities CapabilityList
	Refs         []AdvertisedRef
	Shallow      []object.ID
	ExtraHaves   []object.ID
}

// Symrefs extracts all valid `symref=<name>:<target>` entries from
// a.Capabilities in wire order.
func (a V0Advertisement) Symrefs() []SymrefEntry {
	entries, _ := parseSymrefCapabilities(a.Capabilities, pktline.DirectionRead, a.Service, a.Version, "advertisement")
	return entries
}

// SymrefTarget returns the first symbolic-reference target advertised for name
// in a.Capabilities, if any.
func (a V0Advertisement) SymrefTarget(name reference.Name) (reference.Name, bool) {
	for _, sr := range a.Symrefs() {
		if sr.Name == name {
			return sr.Target, true
		}
	}
	return reference.Name{}, false
}

func parseSymrefCapabilities(
	caps CapabilityList,
	dir pktline.Direction,
	service Service,
	version ProtocolVersion,
	phase string,
) ([]SymrefEntry, error) {
	var out []SymrefEntry
	for _, it := range caps.items {
		if it.Name != "symref" {
			continue
		}
		if !it.HasValue {
			return nil, &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  dir,
				Field:      "symref",
				Reason:     "symref capability missing name:target value",
			}
		}
		srcRaw, dstRaw, ok := strings.Cut(it.Value, ":")
		if !ok {
			return nil, &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  dir,
				Field:      "symref",
				Reason:     fmt.Sprintf("malformed symref capability value %q", it.Value),
			}
		}
		srcName, err := ValidateWireRefName(srcRaw, "symref", dir, service, version, true, phase, 0)
		if err != nil {
			return nil, err
		}
		dstName, err := ValidateWireRefName(dstRaw, "symref", dir, service, version, true, phase, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, SymrefEntry{Name: srcName, Target: dstName})
	}
	return out, nil
}

// ReadV0Advertisement decodes a v0 or v1 reference advertisement (after any
// opening "version 1" packet has already been consumed via [DiscoverVersion] or
// when reading directly at version) through its terminating flush packet.
func ReadV0Advertisement(
	ctx context.Context,
	r *pktline.Reader,
	service Service,
	version ProtocolVersion,
	requiredFormat object.Format,
	limits WireLimits,
) (V0Advertisement, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV0Advertisement is misuse")
	}
	const phase = "advertisement"
	if requiredFormat != object.FormatUnset && !requiredFormat.Valid() {
		return V0Advertisement{}, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "Format",
			Reason:     fmt.Sprintf("invalid required object format %v", requiredFormat),
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, service, opt.Of(version), phase); err != nil {
		return V0Advertisement{}, err
	}
	if service != ServiceUploadPack && service != ServiceReceivePack {
		return V0Advertisement{}, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "Service",
			Reason:     fmt.Sprintf("v0/v1 advertisement is not supported for %q", service),
		}
	}
	if version != ProtocolV0 && version != ProtocolV1 {
		return V0Advertisement{}, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "Version",
			Reason:     fmt.Sprintf("invalid v0/v1 advertisement version %s", version),
		}
	}
	if r == nil {
		return V0Advertisement{}, &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "Reader",
			Reason:     "nil pktline.Reader",
		}
	}
	if err := ctx.Err(); err != nil {
		return V0Advertisement{}, err
	}

	r.SetMetadata(string(service), opt.Of(int(version)), phase)

	adv := V0Advertisement{
		Version: version,
		Service: service,
		Format:  cmp.Or(requiredFormat, object.SHA1),
	}

	firstLine := true
	sawEmptySentinel := false
	sawShallow := false
	seenRefs := make(map[string]struct{})

	for {
		pktOff := r.TotalBytes()
		kind, line, err := r.ReadText(ctx, true)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "flush",
					Reason:     "unexpected EOF before advertisement flush",
					Cause:      io.ErrUnexpectedEOF,
				}
				r.Fail(perr)
				return V0Advertisement{}, perr
			}
			return V0Advertisement{}, wrapProtocolError(ctx, err, service, version, true, phase, limits)
		}
		if kind == pktline.KindFlush {
			if firstLine && requiredFormat.Valid() && adv.Format != requiredFormat {
				return V0Advertisement{}, &object.FormatMismatchError{
					Expected: requiredFormat,
					Actual:   adv.Format,
				}
			}
			break
		}
		if kind != pktline.KindData {
			hdr, _ := kind.ControlHeader()
			perr := &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     pktOff,
				Field:      kind.String(),
				PeerBytes:  capPeerBytesToLimits(hdr[:], limits),
				Reason:     fmt.Sprintf("unexpected %s control packet in v0/v1 advertisement", kind),
			}
			r.Fail(perr)
			return V0Advertisement{}, perr
		}

		if strings.HasPrefix(line, "shallow ") {
			if firstLine || (service != ServiceUploadPack && service != ServiceReceivePack) {
				perr := &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "shallow",
					Reason:     "unexpected shallow record in advertisement",
				}
				r.Fail(perr)
				return V0Advertisement{}, perr
			}
			if strings.IndexByte(line, 0) >= 0 {
				perr := &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "shallow",
					Reason:     "NUL byte in shallow advertisement record",
				}
				r.Fail(perr)
				return V0Advertisement{}, perr
			}
			sawShallow = true
			shID, idErr := ParseWireID(adv.Format, strings.TrimPrefix(line, "shallow "), "shallow", pktline.DirectionRead, service, version, true, phase, pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return V0Advertisement{}, idErr
			}
			if shID.IsNull() {
				perr := &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "shallow",
					Reason:     "null shallow object id",
				}
				r.Fail(perr)
				return V0Advertisement{}, perr
			}
			adv.Shallow = append(adv.Shallow, shID)
			continue
		}
		if sawShallow {
			perr := &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     pktOff,
				Field:      "ref",
				Reason:     "reference record after shallow advertisement record",
			}
			r.Fail(perr)
			return V0Advertisement{}, perr
		}

		refPart := line
		if firstLine {
			firstLine = false
			beforeNUL, afterNUL, hasNUL := strings.Cut(line, "\x00")
			if hasNUL {
				if strings.IndexByte(afterNUL, 0) >= 0 {
					perr := &ProtocolError{
						Service:    service,
						Version:    version,
						HasVersion: true,
						Phase:      phase,
						Direction:  pktline.DirectionRead,
						Offset:     pktOff,
						Field:      "capabilities",
						Reason:     "multiple NUL bytes in first advertisement line",
					}
					r.Fail(perr)
					return V0Advertisement{}, perr
				}
				caps, cErr := ParseV1Capabilities(afterNUL, false, limits, pktline.DirectionRead, service, version, true, phase, pktOff)
				if cErr != nil {
					r.Fail(cErr)
					return V0Advertisement{}, cErr
				}
				advFmts, primaryFmt, fErr := AdvertisedFormats(caps, pktline.DirectionRead, service, version, true, phase)
				if fErr != nil {
					r.Fail(fErr)
					return V0Advertisement{}, fErr
				}
				if requiredFormat.Valid() && !slices.Contains(advFmts, requiredFormat) {
					mErr := &object.FormatMismatchError{
						Expected: requiredFormat,
						Actual:   primaryFmt,
					}
					r.Fail(mErr)
					return V0Advertisement{}, mErr
				}
				if _, sErr := parseSymrefCapabilities(caps, pktline.DirectionRead, service, version, phase); sErr != nil {
					r.Fail(sErr)
					return V0Advertisement{}, sErr
				}
				adv.Format = primaryFmt
				adv.Capabilities = caps
				refPart = beforeNUL
			} else if requiredFormat.Valid() && requiredFormat != object.SHA1 {
				mErr := &object.FormatMismatchError{
					Expected: requiredFormat,
					Actual:   object.SHA1,
				}
				r.Fail(mErr)
				return V0Advertisement{}, mErr
			}

			oidHex, rawRef, hasSP := strings.Cut(refPart, " ")
			if !hasSP {
				perr := &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "ref",
					Reason:     "missing space separator in first advertisement record",
				}
				r.Fail(perr)
				return V0Advertisement{}, perr
			}
			parsedID, idErr := ParseWireID(adv.Format, oidHex, "oid", pktline.DirectionRead, service, version, true, phase, pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return V0Advertisement{}, idErr
			}
			if rawRef == emptyRepoCapabilitiesSentinel {
				if !hasNUL || !parsedID.IsNull() {
					perr := &ProtocolError{
						Service:    service,
						Version:    version,
						HasVersion: true,
						Phase:      phase,
						Direction:  pktline.DirectionRead,
						Offset:     pktOff,
						Field:      "capabilities^{}",
						Reason:     "capabilities^{} sentinel requires null oid and NUL capability suffix",
					}
					r.Fail(perr)
					return V0Advertisement{}, perr
				}
				sawEmptySentinel = true
				continue
			}
			if err := appendV0AdvertisedRef(&adv, seenRefs, parsedID, rawRef, service, version, phase, pktOff); err != nil {
				r.Fail(err)
				return V0Advertisement{}, err
			}
			continue
		}

		if strings.IndexByte(refPart, 0) >= 0 {
			perr := &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     pktOff,
				Field:      "capabilities",
				Reason:     "unexpected NUL capability list after first advertisement record",
			}
			r.Fail(perr)
			return V0Advertisement{}, perr
		}
		oidHex, rawRef, hasSP := strings.Cut(refPart, " ")
		if !hasSP {
			perr := &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     pktOff,
				Field:      "ref",
				Reason:     "missing space separator in advertisement record",
			}
			r.Fail(perr)
			return V0Advertisement{}, perr
		}
		parsedID, idErr := ParseWireID(adv.Format, oidHex, "oid", pktline.DirectionRead, service, version, true, phase, pktOff)
		if idErr != nil {
			r.Fail(idErr)
			return V0Advertisement{}, idErr
		}
		if rawRef == emptyRepoCapabilitiesSentinel || sawEmptySentinel {
			perr := &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     pktOff,
				Field:      "capabilities^{}",
				Reason:     "capabilities^{} sentinel is permitted only when no references are advertised",
			}
			r.Fail(perr)
			return V0Advertisement{}, perr
		}
		if err := appendV0AdvertisedRef(&adv, seenRefs, parsedID, rawRef, service, version, phase, pktOff); err != nil {
			r.Fail(err)
			return V0Advertisement{}, err
		}
	}
	return adv, nil
}

func appendV0AdvertisedRef(
	adv *V0Advertisement,
	seenRefs map[string]struct{},
	id object.ID,
	rawRef string,
	service Service,
	version ProtocolVersion,
	phase string,
	offset int64,
) error {
	if id.IsNull() {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Offset:     offset,
			Field:      "oid",
			Reason:     "null object id in reference advertisement",
		}
	}
	if rawRef == ".have" {
		if service != ServiceReceivePack {
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     offset,
				Field:      ".have",
				Reason:     ".have advertisement record is valid only for receive-pack",
			}
		}
		adv.ExtraHaves = append(adv.ExtraHaves, id)
		return nil
	}
	if strings.HasSuffix(rawRef, "^{}") {
		if service != ServiceUploadPack {
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     offset,
				Field:      "peeled",
				Reason:     "tag-peeling advertisement record is not permitted on receive-pack",
			}
		}
		base := strings.TrimSuffix(rawRef, "^{}")
		if len(adv.Refs) == 0 || adv.Refs[len(adv.Refs)-1].Name.String() != base || adv.Refs[len(adv.Refs)-1].HasPeeled {
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     offset,
				Field:      "peeled",
				Reason:     fmt.Sprintf("orphan or duplicate peeled record %q", rawRef),
			}
		}
		adv.Refs[len(adv.Refs)-1].PeeledID = id
		adv.Refs[len(adv.Refs)-1].HasPeeled = true
		return nil
	}
	refName, err := ValidateWireRefName(rawRef, "ref", pktline.DirectionRead, service, version, true, phase, offset)
	if err != nil {
		return err
	}
	if _, dup := seenRefs[rawRef]; dup {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Offset:     offset,
			Field:      "ref",
			Reason:     fmt.Sprintf("duplicate advertised reference %q", rawRef),
		}
	}
	seenRefs[rawRef] = struct{}{}
	adv.Refs = append(adv.Refs, AdvertisedRef{
		Name: refName,
		ID:   id,
	})
	return nil
}

// WriteV0Advertisement validates and writes a complete v0 or v1 advertisement
// (including the opening "version 1" packet when adv.Version == [ProtocolV1])
// and its terminating flush packet.
func WriteV0Advertisement(ctx context.Context, w *pktline.Writer, adv V0Advertisement, limits WireLimits) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV0Advertisement is misuse")
	}
	const phase = "advertisement"
	if !adv.Format.Valid() {
		return &ProtocolError{
			Service:    adv.Service,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Format",
			Reason:     fmt.Sprintf("invalid advertisement object format %v", adv.Format),
		}
	}
	// Check all local IDs and capability format for FormatMismatchError ahead of
	// ProtocolError.
	for _, ref := range adv.Refs {
		if err := checkIDFormat(adv.Format, ref.ID); err != nil {
			return err
		}
		if ref.HasPeeled {
			if err := checkIDFormat(adv.Format, ref.PeeledID); err != nil {
				return err
			}
		}
	}
	if err := checkIDSliceFormat(adv.Format, adv.ExtraHaves); err != nil {
		return err
	}
	if err := checkIDSliceFormat(adv.Format, adv.Shallow); err != nil {
		return err
	}

	caps := adv.Capabilities
	if adv.Format == object.SHA256 && !caps.Has("object-format") {
		var withFmt []Capability
		withFmt = append(withFmt, Capability{Name: "object-format", Value: "sha256", HasValue: true})
		withFmt = append(withFmt, caps.items...)
		caps = CapabilityList{items: withFmt}
	}
	_, primaryFmt, fmtErr := AdvertisedFormats(caps, pktline.DirectionWrite, adv.Service, adv.Version, true, phase)
	if fmtErr == nil && primaryFmt != adv.Format {
		return &object.FormatMismatchError{
			Expected: adv.Format,
			Actual:   primaryFmt,
		}
	}

	if err := ValidateWireLimits(limits, pktline.DirectionWrite, adv.Service, opt.Of(adv.Version), phase); err != nil {
		return err
	}
	if adv.Service != ServiceUploadPack && adv.Service != ServiceReceivePack {
		return &ProtocolError{
			Service:    adv.Service,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Service",
			Reason:     fmt.Sprintf("v0/v1 advertisement is not supported for %q", adv.Service),
		}
	}
	if adv.Version != ProtocolV0 && adv.Version != ProtocolV1 {
		return &ProtocolError{
			Service:    adv.Service,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Version",
			Reason:     fmt.Sprintf("invalid v0/v1 advertisement version %s", adv.Version),
		}
	}
	if w == nil {
		return &ProtocolError{
			Service:    adv.Service,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Writer",
			Reason:     "nil pktline.Writer",
		}
	}
	if adv.Service == ServiceUploadPack && len(adv.ExtraHaves) > 0 {
		return &ProtocolError{
			Service:    adv.Service,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "ExtraHaves",
			Reason:     ".have records are valid only in receive-pack advertisements",
		}
	}
	if fmtErr != nil {
		return fmtErr
	}
	if _, err := parseSymrefCapabilities(caps, pktline.DirectionWrite, adv.Service, adv.Version, phase); err != nil {
		return err
	}
	if nc, hasNonce := caps.Value("push-cert"); hasNonce {
		if err := ValidatePushCertNonce(nc, pktline.DirectionWrite, adv.Service, adv.Version, phase); err != nil {
			return err
		}
	}
	capsWire, err := FormatV1Capabilities(caps, limits, adv.Service, adv.Version, true, phase)
	if err != nil {
		return err
	}

	orderedRefs := slices.Clone(adv.Refs)
	seen := make(map[string]struct{}, len(orderedRefs))
	for _, ref := range orderedRefs {
		if _, err := ValidateWireRefName(ref.Name.String(), "Ref.Name", pktline.DirectionWrite, adv.Service, adv.Version, true, phase, 0); err != nil {
			return err
		}
		if _, dup := seen[ref.Name.String()]; dup {
			return &ProtocolError{
				Service:    adv.Service,
				Version:    adv.Version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "Refs",
				Reason:     fmt.Sprintf("duplicate advertised reference %q", ref.Name),
			}
		}
		seen[ref.Name.String()] = struct{}{}
		hexStr, idErr := FormatWireID(adv.Format, ref.ID, "Ref.ID", adv.Service, adv.Version, true, phase)
		if idErr != nil {
			return idErr
		}
		if ref.ID.IsNull() || hexStr == "" {
			return &ProtocolError{
				Service:    adv.Service,
				Version:    adv.Version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "Ref.ID",
				Reason:     "advertised reference id must be non-null",
			}
		}
		if ref.HasPeeled {
			if adv.Service == ServiceReceivePack {
				return &ProtocolError{
					Service:    adv.Service,
					Version:    adv.Version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionWrite,
					Field:      "Ref.PeeledID",
					Reason:     "receive-pack advertisements must not include peeled tag records",
				}
			}
			if _, pErr := FormatWireID(adv.Format, ref.PeeledID, "Ref.PeeledID", adv.Service, adv.Version, true, phase); pErr != nil {
				return pErr
			}
			if ref.PeeledID.IsNull() {
				return &ProtocolError{
					Service:    adv.Service,
					Version:    adv.Version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionWrite,
					Field:      "Ref.PeeledID",
					Reason:     "peeled tag target id must be non-null",
				}
			}
		}
	}
	for _, h := range adv.ExtraHaves {
		if _, hErr := FormatWireID(adv.Format, h, "ExtraHaves", adv.Service, adv.Version, true, phase); hErr != nil {
			return hErr
		}
		if h.IsNull() {
			return &ProtocolError{
				Service:    adv.Service,
				Version:    adv.Version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "ExtraHaves",
				Reason:     ".have id must be non-null",
			}
		}
	}
	for _, sh := range adv.Shallow {
		if _, sErr := FormatWireID(adv.Format, sh, "Shallow", adv.Service, adv.Version, true, phase); sErr != nil {
			return sErr
		}
		if sh.IsNull() {
			return &ProtocolError{
				Service:    adv.Service,
				Version:    adv.Version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "Shallow",
				Reason:     "shallow id must be non-null",
			}
		}
	}

	if adv.Service == ServiceUploadPack {
		slices.SortFunc(orderedRefs, func(a, b AdvertisedRef) int {
			if a.Name.String() == "HEAD" && b.Name.String() != "HEAD" {
				return -1
			}
			if b.Name.String() == "HEAD" && a.Name.String() != "HEAD" {
				return 1
			}
			return reference.Compare(a.Name, b.Name)
		})
	} else {
		slices.SortFunc(orderedRefs, func(a, b AdvertisedRef) int {
			return reference.Compare(a.Name, b.Name)
		})
	}

	var lines []string
	if len(orderedRefs) == 0 {
		nullID, _ := adv.Format.NullID()
		lines = append(lines, nullID.String()+" "+emptyRepoCapabilitiesSentinel+"\x00"+capsWire)
	} else {
		for i, ref := range orderedRefs {
			line := ref.ID.String() + " " + ref.Name.String()
			if i == 0 {
				line += "\x00" + capsWire
			}
			lines = append(lines, line)
			if ref.HasPeeled {
				lines = append(lines, ref.PeeledID.String()+" "+ref.Name.String()+"^{}")
			}
		}
	}
	for _, h := range adv.ExtraHaves {
		lines = append(lines, h.String()+" .have")
	}
	for _, sh := range adv.Shallow {
		lines = append(lines, "shallow "+sh.String())
	}

	baseOff := w.TotalBytes()
	if adv.Version == ProtocolV1 {
		v1Len := textPacketWireLength("version 1")
		if err := preflightWritePackets(baseOff, limits, adv.Service, ProtocolV1, true, "version", []int{v1Len}); err != nil {
			return err
		}
		baseOff += int64(v1Len)
	}
	wireLens := make([]int, 0, len(lines)+1)
	for _, line := range lines {
		wireLens = append(wireLens, textPacketWireLength(line))
	}
	wireLens = append(wireLens, pktline.HeaderLength)
	if err := preflightWritePackets(baseOff, limits, adv.Service, adv.Version, true, phase, wireLens); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if adv.Version == ProtocolV1 {
		if err := WriteServerVersionLine(ctx, w, adv.Service, ProtocolV1, limits); err != nil {
			return err
		}
		w.ResetPhase(phase)
	}
	w.SetMetadata(string(adv.Service), opt.Of(int(adv.Version)), phase)

	for _, line := range lines {
		if _, err := w.WriteText(ctx, line); err != nil {
			return wrapProtocolError(ctx, err, adv.Service, adv.Version, true, phase, limits)
		}
	}
	if err := w.WriteFlush(ctx); err != nil {
		return wrapProtocolError(ctx, err, adv.Service, adv.Version, true, phase, limits)
	}
	return nil
}

// DepthSpec describes shallow/deepen arguments in a fetch request.
type DepthSpec struct {
	Deepen         int
	DeepenSince    opt.Val[int64]
	DeepenNot      []string
	DeepenRelative bool
}

func validateDepthSpec(d DepthSpec, dir pktline.Direction, service Service, version ProtocolVersion, phase string) error {
	if d.Deepen < 0 {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Field:      "Deepen",
			Reason:     "deepen count must be non-negative",
		}
	}
	if d.Deepen > 0 && (d.DeepenSince.IsSet() || len(d.DeepenNot) > 0) {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Field:      "Depth",
			Reason:     "deepen is mutually exclusive with deepen-since and deepen-not",
		}
	}
	for _, rev := range d.DeepenNot {
		if rev == "" || strings.ContainsAny(rev, "\x00\r\n") {
			return &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  dir,
				Field:      "DeepenNot",
				Reason:     "deepen-not revision must be non-empty without NUL, CR, or LF",
			}
		}
	}
	return nil
}

// AckMode identifies the negotiated v0/v1 fetch acknowledgment framing.
type AckMode uint8

const (
	// AckModeSingle selects single-ACK v0/v1 negotiation framing.
	AckModeSingle AckMode = 0
	// AckModeMulti selects multi_ack v0/v1 negotiation framing.
	AckModeMulti AckMode = 1
	// AckModeDetailed selects multi_ack_detailed v0/v1 negotiation framing.
	AckModeDetailed AckMode = 2
)

// String returns the canonical name of m.
func (m AckMode) String() string {
	switch m {
	case AckModeSingle:
		return "single"
	case AckModeMulti:
		return "multi_ack"
	case AckModeDetailed:
		return "multi_ack_detailed"
	default:
		return fmt.Sprintf("AckMode(%d)", m)
	}
}

// V0FetchFeatures represents the v0/v1 fetch capability selections on the first
// want line; hash format negotiation is carried on [V0FetchRequest.Format].
type V0FetchFeatures struct {
	Shallow          bool
	DeepenSince      bool
	DeepenNot        bool
	DeepenRelative   bool
	Filter           bool
	ThinPack         bool
	OFSDelta         bool
	NoProgress       bool
	IncludeTag       bool
	MultiAck         bool
	MultiAckDetailed bool
	SideBand         bool
	SideBand64k      bool
	NoDone           bool
	Agent            string
	SessionID        string
}

// EffectiveAckMode returns [AckModeDetailed] when MultiAckDetailed is selected,
// otherwise [AckModeMulti] when MultiAck is selected, otherwise
// [AckModeSingle].
func EffectiveAckMode(f V0FetchFeatures) AckMode {
	if f.MultiAckDetailed {
		return AckModeDetailed
	}
	if f.MultiAck {
		return AckModeMulti
	}
	return AckModeSingle
}

// EffectiveSidebandMode returns the [pktline.SidebandMode] selected by f.
func EffectiveSidebandMode(f V0FetchFeatures) pktline.SidebandMode {
	if f.SideBand64k {
		return pktline.Sideband64k
	}
	if f.SideBand {
		return pktline.Sideband1000
	}
	return pktline.SidebandNone
}

func v0FetchFeaturesToCapabilities(f V0FetchFeatures) CapabilityList {
	var c CapabilityList
	if f.MultiAck {
		c.Add("multi_ack")
	}
	if f.MultiAckDetailed {
		c.Add("multi_ack_detailed")
	}
	if f.NoDone {
		c.Add("no-done")
	}
	if f.ThinPack {
		c.Add("thin-pack")
	}
	if f.SideBand {
		c.Add("side-band")
	}
	if f.SideBand64k {
		c.Add("side-band-64k")
	}
	if f.OFSDelta {
		c.Add("ofs-delta")
	}
	if f.Shallow {
		c.Add("shallow")
	}
	if f.DeepenSince {
		c.Add("deepen-since")
	}
	if f.DeepenNot {
		c.Add("deepen-not")
	}
	if f.DeepenRelative {
		c.Add("deepen-relative")
	}
	if f.NoProgress {
		c.Add("no-progress")
	}
	if f.IncludeTag {
		c.Add("include-tag")
	}
	if f.Filter {
		c.Add("filter")
	}
	if f.Agent != "" {
		c.AddValue("agent", f.Agent)
	}
	if f.SessionID != "" {
		c.AddValue("session-id", f.SessionID)
	}
	return c
}

func parseV0FetchFeaturesFromCapabilities(
	caps CapabilityList,
	convKind ConversationKind,
	dir pktline.Direction,
	version ProtocolVersion,
	phase string,
) (V0FetchFeatures, error) {
	var f V0FetchFeatures
	for _, it := range caps.items {
		switch it.Name {
		case "shallow":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "shallow takes no value"}
			}
			f.Shallow = true
		case "deepen-since":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "deepen-since takes no value"}
			}
			f.DeepenSince = true
		case "deepen-not":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "deepen-not takes no value"}
			}
			f.DeepenNot = true
		case "deepen-relative":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "deepen-relative takes no value"}
			}
			f.DeepenRelative = true
		case "filter":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "filter takes no value"}
			}
			f.Filter = true
		case "thin-pack":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "thin-pack takes no value"}
			}
			f.ThinPack = true
		case "ofs-delta":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "ofs-delta takes no value"}
			}
			f.OFSDelta = true
		case "no-progress":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "no-progress takes no value"}
			}
			f.NoProgress = true
		case "include-tag":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "include-tag takes no value"}
			}
			f.IncludeTag = true
		case "multi_ack":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "multi_ack takes no value"}
			}
			f.MultiAck = true
		case "multi_ack_detailed":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "multi_ack_detailed takes no value"}
			}
			f.MultiAckDetailed = true
		case "side-band":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "side-band takes no value"}
			}
			f.SideBand = true
		case "side-band-64k":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "side-band-64k takes no value"}
			}
			f.SideBand64k = true
		case "no-done":
			if it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "no-done takes no value"}
			}
			f.NoDone = true
		case "object-format":
			if !it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "object-format requires value"}
			}
			if _, err := ParseWireFormat(it.Value, dir, ServiceUploadPack, version, true, phase); err != nil {
				return f, err
			}
		case "agent":
			if !it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "agent requires value"}
			}
			if err := ValidateAgentOrSessionID("agent", it.Value, dir, ServiceUploadPack, version, true, phase); err != nil {
				return f, err
			}
			f.Agent = it.Value
		case "session-id":
			if !it.HasValue {
				return f, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: it.Name, Reason: "session-id requires value"}
			}
			if err := ValidateAgentOrSessionID("session-id", it.Value, dir, ServiceUploadPack, version, true, phase); err != nil {
				return f, err
			}
			f.SessionID = it.Value
		default:
			return f, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  dir,
				Field:      it.Name,
				Reason:     fmt.Sprintf("unknown v0/v1 fetch capability %q", it.Name),
			}
		}
	}
	if err := validateV0FeatureExclusions(f, convKind, dir, version, phase); err != nil {
		return f, err
	}
	return f, nil
}

func validateV0FeatureExclusions(f V0FetchFeatures, convKind ConversationKind, dir pktline.Direction, version ProtocolVersion, phase string) error {
	if f.SideBand && f.SideBand64k {
		return &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Field:      "side-band",
			Reason:     "cannot select both side-band and side-band-64k",
		}
	}
	if f.NoDone && (!f.MultiAckDetailed || convKind != ConversationStateless) {
		return &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Field:      "no-done",
			Reason:     "no-done requires both multi_ack_detailed and a stateless round-based conversation",
		}
	}
	return nil
}

// NormalizeFilterSpec validates a wire filter-spec, accepting Git's k, m, and g
// suffixes as powers of 1024 on scaled integer limits (such as blob:limit=) and
// rewriting them into canonical decimal byte counts for wire output.
func NormalizeFilterSpec(raw string, dir pktline.Direction, service Service, version ProtocolVersion, phase string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return "", &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Field:      "filter",
			Reason:     "filter-spec must be non-empty without NUL, CR, or LF",
		}
	}
	if rest, ok := strings.CutPrefix(raw, "combine:"); ok {
		if rest == "" {
			return "", &ProtocolError{
				Service:    service,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  dir,
				Field:      "filter",
				Reason:     "empty combine: filter-spec",
			}
		}
		parts := strings.Split(rest, "+")
		normParts := make([]string, 0, len(parts))
		for _, sub := range parts {
			normSub, err := normalizeSingleFilterSpec(sub, true, dir, service, version, phase)
			if err != nil {
				return "", err
			}
			normParts = append(normParts, normSub)
		}
		return "combine:" + strings.Join(normParts, "+"), nil
	}
	return normalizeSingleFilterSpec(raw, false, dir, service, version, phase)
}

func normalizeSingleFilterSpec(sub string, inCombine bool, dir pktline.Direction, service Service, version ProtocolVersion, phase string) (string, error) {
	mkErr := func(reason string) error {
		return &ProtocolError{
			Service:    service,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Field:      "filter",
			Reason:     reason,
		}
	}
	if sub == "" {
		return "", mkErr("empty filter sub-spec")
	}
	raw := sub
	if inCombine {
		dec, err := urlUnescapeFilterSub(sub)
		if err != nil {
			return "", mkErr(err.Error())
		}
		raw = dec
	}

	var norm string
	switch {
	case raw == "blob:none":
		norm = "blob:none"
	case strings.HasPrefix(raw, "blob:limit="):
		n, err := parseScaledUint64(strings.TrimPrefix(raw, "blob:limit="))
		if err != nil {
			return "", mkErr("invalid blob:limit value: " + err.Error())
		}
		norm = "blob:limit=" + strconv.FormatUint(n, 10)
	case strings.HasPrefix(raw, "tree:"):
		depStr := strings.TrimPrefix(raw, "tree:")
		dep, err := strconv.ParseUint(depStr, 10, 64)
		if err != nil {
			return "", mkErr("invalid tree:<depth> filter value")
		}
		norm = "tree:" + strconv.FormatUint(dep, 10)
	case strings.HasPrefix(raw, "sparse:oid="):
		oidExpr := strings.TrimPrefix(raw, "sparse:oid=")
		if oidExpr == "" {
			return "", mkErr("empty sparse:oid= value")
		}
		norm = "sparse:oid=" + oidExpr
	case strings.HasPrefix(raw, "object:type="):
		typStr := strings.TrimPrefix(raw, "object:type=")
		if _, err := object.ParseKind(typStr); err != nil {
			return "", mkErr("invalid object:type= value")
		}
		norm = "object:type=" + typStr
	default:
		return "", mkErr(fmt.Sprintf("unsupported filter-spec %q", raw))
	}

	if inCombine {
		return urlEscapeFilterSub(norm), nil
	}
	return norm, nil
}

func parseScaledUint64(raw string) (uint64, error) {
	if raw == "" {
		return 0, errors.New("empty integer")
	}
	var mult uint64 = 1
	last := raw[len(raw)-1]
	switch last {
	case 'k', 'K':
		mult = 1024
		raw = raw[:len(raw)-1]
	case 'm', 'M':
		mult = 1024 * 1024
		raw = raw[:len(raw)-1]
	case 'g', 'G':
		mult = 1024 * 1024 * 1024
		raw = raw[:len(raw)-1]
	}
	if raw == "" {
		return 0, errors.New("missing digits before unit suffix")
	}
	for i := range len(raw) {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, errors.New("non-decimal character")
		}
	}
	val, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, err
	}
	if val > math.MaxUint64/mult {
		return 0, errors.New("scaled integer overflow")
	}
	return val * mult, nil
}

func urlUnescapeFilterSub(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", errors.New("incomplete percent escape in combine filter")
		}
		hi, ok1 := fromHexNibble(s[i+1])
		lo, ok2 := fromHexNibble(s[i+2])
		if !ok1 || !ok2 {
			return "", errors.New("invalid percent escape in combine filter")
		}
		ch := (hi << 4) | lo
		if ch == 0 {
			return "", errors.New("NUL percent escape in combine filter")
		}
		b.WriteByte(ch)
		i += 2
	}
	return b.String(), nil
}

func urlEscapeFilterSub(s string) string {
	var b strings.Builder
	for i := range len(s) {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == ':' || ch == '=' || ch == '-' || ch == '_' || ch == '.' || ch == '/' {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02x", ch)
		}
	}
	return b.String()
}

func fromHexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

// WantPermissions records the server's advertised unadvertised-OID permissions
// (`allow-tip-sha1-in-want` and `allow-reachable-sha1-in-want`), preserved
// independently of hash format.
type WantPermissions struct {
	AllowTipInWant       bool
	AllowReachableInWant bool
}

// ParseWantPermissions extracts [WantPermissions] from advertised v0/v1
// capabilities independently of whether the conversation uses SHA-1 or SHA-256.
func ParseWantPermissions(advertised CapabilityList) WantPermissions {
	return WantPermissions{
		AllowTipInWant:       advertised.Has("allow-tip-sha1-in-want"),
		AllowReachableInWant: advertised.Has("allow-reachable-sha1-in-want"),
	}
}

// V0FetchRequest represents a v0/v1 upload-pack want/shallow/depth/filter phase
// ending at its flush packet, or an abandoned empty-flush fetch when Abandoned
// is true. A non-empty FilterSpec denotes a `filter <spec>` record.
type V0FetchRequest struct {
	Abandoned  bool
	Format     object.Format
	Wants      []object.ID
	Features   V0FetchFeatures
	Shallow    []object.ID
	Depth      DepthSpec
	FilterSpec string
}

func buildV0FetchCapabilities(req V0FetchRequest, advertised CapabilityList) CapabilityList {
	feats := req.Features
	if req.Depth.DeepenRelative {
		feats.DeepenRelative = true
	}
	c := v0FetchFeaturesToCapabilities(feats)
	if advertised.Has("object-format") && req.Format.Valid() {
		_, primaryAdv, err := AdvertisedFormats(advertised, pktline.DirectionWrite, ServiceUploadPack, ProtocolV0, true, "wants")
		if err == nil && (req.Format == object.SHA256 || primaryAdv != req.Format) {
			if wireFmt, fErr := FormatWireName(req.Format); fErr == nil {
				c.AddValue("object-format", wireFmt)
			}
		}
	}
	return c
}

func validateV0FetchFeatureGates(
	req *V0FetchRequest,
	selCaps CapabilityList,
	advertised CapabilityList,
	convKind ConversationKind,
	dir pktline.Direction,
	version ProtocolVersion,
	phase string,
) error {
	mkErr := func(field, reason string) error {
		return &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  dir,
			Field:      field,
			Reason:     reason,
		}
	}
	if req.Depth.DeepenRelative {
		req.Features.DeepenRelative = true
	} else if req.Features.DeepenRelative {
		req.Depth.DeepenRelative = true
	}
	if _, err := ResolveSelectedFormat(advertised, selCaps, req.Format, dir, ServiceUploadPack, version, true, phase); err != nil {
		return err
	}
	if err := validateV0FeatureExclusions(req.Features, convKind, dir, version, phase); err != nil {
		return err
	}
	if err := ValidateClientCapabilities(advertised, selCaps, dir, ServiceUploadPack, version, true, phase); err != nil {
		return err
	}
	if err := validateDepthSpec(req.Depth, dir, ServiceUploadPack, version, phase); err != nil {
		return err
	}

	if (len(req.Shallow) > 0 || req.Depth.Deepen > 0) && !advertised.Has("shallow") {
		return mkErr("shallow", "shallow or deepen record sent without advertised shallow capability")
	}
	if req.Features.DeepenRelative && !advertised.Has("deepen-relative") {
		return mkErr("deepen-relative", "deepen-relative requires advertised deepen-relative capability")
	}
	if req.Depth.DeepenSince.IsSet() && !advertised.Has("deepen-since") {
		return mkErr("deepen-since", "deepen-since record sent without advertised deepen-since capability")
	}
	if len(req.Depth.DeepenNot) > 0 && !advertised.Has("deepen-not") {
		return mkErr("deepen-not", "deepen-not record sent without advertised deepen-not capability")
	}
	if req.FilterSpec != "" {
		if !advertised.Has("filter") || !req.Features.Filter {
			return mkErr("filter", "filter record requires advertised and selected filter capability")
		}
		norm, err := NormalizeFilterSpec(req.FilterSpec, dir, ServiceUploadPack, version, phase)
		if err != nil {
			return err
		}
		req.FilterSpec = norm
	}
	return nil
}

// WriteV0FetchRequest validates and encodes req onto w through its terminating
// flush packet, or writes a lone flush when req.Abandoned is true.
func WriteV0FetchRequest(
	ctx context.Context,
	w *pktline.Writer,
	req V0FetchRequest,
	advertised CapabilityList,
	convKind ConversationKind,
	version ProtocolVersion,
	limits WireLimits,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV0FetchRequest is misuse")
	}
	const phase = "wants"
	if !req.Format.Valid() {
		return &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Format",
			Reason:     fmt.Sprintf("invalid fetch object format %v", req.Format),
		}
	}
	// Check local IDs and format compatibility FIRST so FormatMismatchError always
	// precedes ProtocolError.
	if err := checkIDSliceFormat(req.Format, req.Wants); err != nil {
		return err
	}
	if err := checkIDSliceFormat(req.Format, req.Shallow); err != nil {
		return err
	}
	selCaps := buildV0FetchCapabilities(req, advertised)
	if !req.Abandoned {
		if _, fErr := ResolveSelectedFormat(advertised, selCaps, req.Format, pktline.DirectionWrite, ServiceUploadPack, version, true, phase); fErr != nil {
			var fme *object.FormatMismatchError
			if errors.As(fErr, &fme) {
				return fErr
			}
		}
	}

	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return err
	}
	if version != ProtocolV0 && version != ProtocolV1 {
		return &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Version",
			Reason:     fmt.Sprintf("invalid v0/v1 fetch version %s", version),
		}
	}
	if w == nil {
		return &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Writer",
			Reason:     "nil pktline.Writer",
		}
	}

	if req.Abandoned {
		if len(req.Wants) > 0 || len(req.Shallow) > 0 || req.Depth.Deepen != 0 || req.Depth.DeepenSince.IsSet() || len(req.Depth.DeepenNot) > 0 || req.Depth.DeepenRelative || req.FilterSpec != "" {
			return &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "Abandoned",
				Reason:     "abandoned fetch request must carry no wants, shallow, depth, or filter records",
			}
		}
		if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, version, true, phase, []int{pktline.HeaderLength}); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		w.ResetPhase(phase)
		w.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)
		return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, version, true, phase, limits)
	}

	if len(req.Wants) == 0 {
		return &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionWrite,
			Field:      "Wants",
			Reason:     "non-abandoned v0/v1 fetch request requires at least one want",
		}
	}

	for _, wantID := range req.Wants {
		if _, err := FormatWireID(req.Format, wantID, "Wants", ServiceUploadPack, version, true, phase); err != nil {
			return err
		}
		if wantID.IsNull() {
			return &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "Wants",
				Reason:     "want object id must be non-null",
			}
		}
	}
	for _, shID := range req.Shallow {
		if _, err := FormatWireID(req.Format, shID, "Shallow", ServiceUploadPack, version, true, phase); err != nil {
			return err
		}
		if shID.IsNull() {
			return &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionWrite,
				Field:      "Shallow",
				Reason:     "shallow object id must be non-null",
			}
		}
	}

	if err := validateV0FetchFeatureGates(&req, selCaps, advertised, convKind, pktline.DirectionWrite, version, phase); err != nil {
		return err
	}
	capsWire, err := FormatV1Capabilities(selCaps, limits, ServiceUploadPack, version, true, phase)
	if err != nil {
		return err
	}

	lines := make([]string, 0, len(req.Wants)+len(req.Shallow)+len(req.Depth.DeepenNot)+4)
	for i, wantID := range req.Wants {
		line := "want " + wantID.String()
		if i == 0 && capsWire != "" {
			line += " " + capsWire
		}
		lines = append(lines, line)
	}
	for _, shID := range req.Shallow {
		lines = append(lines, "shallow "+shID.String())
	}
	if req.Depth.Deepen > 0 {
		lines = append(lines, "deepen "+strconv.Itoa(req.Depth.Deepen))
	}
	if ts, ok := req.Depth.DeepenSince.Get(); ok {
		lines = append(lines, "deepen-since "+strconv.FormatInt(ts, 10))
	}
	for _, rev := range req.Depth.DeepenNot {
		if strings.ContainsAny(rev, "\x00\r\n") || rev == "" {
			return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "deepen-not", Reason: "deepen-not revision must be non-empty without NUL, CR, or LF"}
		}
		lines = append(lines, "deepen-not "+rev)
	}
	if req.FilterSpec != "" {
		lines = append(lines, "filter "+req.FilterSpec)
	}

	wireLens := make([]int, 0, len(lines)+1)
	for _, line := range lines {
		wireLens = append(wireLens, textPacketWireLength(line))
	}
	wireLens = append(wireLens, pktline.HeaderLength)
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, version, true, phase, wireLens); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)

	for _, line := range lines {
		if _, err := w.WriteText(ctx, line); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
	}
	return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, version, true, phase, limits)
}

// ReadV0FetchRequest decodes a v0/v1 upload-pack want/shallow/depth/filter
// phase through its terminating flush packet, validating selected capabilities
// and feature gates against advertised.
func ReadV0FetchRequest(
	ctx context.Context,
	r *pktline.Reader,
	advertised CapabilityList,
	convKind ConversationKind,
	version ProtocolVersion,
	expectedFormat object.Format,
	limits WireLimits,
) (V0FetchRequest, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV0FetchRequest is misuse")
	}
	const phase = "wants"
	if expectedFormat != object.FormatUnset && !expectedFormat.Valid() {
		return V0FetchRequest{}, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "Format",
			Reason:     fmt.Sprintf("invalid expected object format %v", expectedFormat),
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return V0FetchRequest{}, err
	}
	if r == nil {
		return V0FetchRequest{}, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "Reader",
			Reason:     "nil pktline.Reader",
		}
	}
	if err := ctx.Err(); err != nil {
		return V0FetchRequest{}, err
	}

	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)

	out := V0FetchRequest{Format: expectedFormat}
	var readCaps CapabilityList
	sawFilter := false
	stage := 0 // 0=wants, 1=shallow/depth/filter

	for {
		pktOff := r.TotalBytes()
		kind, line, err := r.ReadText(ctx, true)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{
					Service:    ServiceUploadPack,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "flush",
					Reason:     "unexpected EOF in v0/v1 fetch request",
					Cause:      io.ErrUnexpectedEOF,
				}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			return V0FetchRequest{}, wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
		if kind == pktline.KindFlush {
			if len(out.Wants) == 0 {
				out.Abandoned = true
				return out, nil
			}
			break
		}
		if kind != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     pktOff,
				Field:      "packet",
				Reason:     "unexpected control packet or NUL byte in v0/v1 fetch request",
			}
			r.Fail(perr)
			return V0FetchRequest{}, perr
		}

		switch {
		case strings.HasPrefix(line, "want "):
			if stage > 0 {
				perr := &ProtocolError{
					Service:    ServiceUploadPack,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "want",
					Reason:     "want packet after shallow/depth/filter packets",
				}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			rest := strings.TrimPrefix(line, "want ")
			oidHex, capsRaw, hasCaps := strings.Cut(rest, " ")
			if len(out.Wants) > 0 && hasCaps {
				perr := &ProtocolError{
					Service:    ServiceUploadPack,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "capabilities",
					Reason:     "capabilities are permitted only on the first want packet",
				}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			if len(out.Wants) == 0 && hasCaps {
				caps, cErr := ParseV1Capabilities(capsRaw, false, limits, pktline.DirectionRead, ServiceUploadPack, version, true, phase, pktOff)
				if cErr != nil {
					r.Fail(cErr)
					return V0FetchRequest{}, cErr
				}
				if err := ValidateClientCapabilities(advertised, caps, pktline.DirectionRead, ServiceUploadPack, version, true, phase); err != nil {
					r.Fail(err)
					return V0FetchRequest{}, err
				}
				negotiatedFmt, fErr := ResolveSelectedFormat(advertised, caps, expectedFormat, pktline.DirectionRead, ServiceUploadPack, version, true, phase)
				if fErr != nil {
					r.Fail(fErr)
					return V0FetchRequest{}, fErr
				}
				out.Format = negotiatedFmt
				readCaps = caps
				feats, featErr := parseV0FetchFeaturesFromCapabilities(caps, convKind, pktline.DirectionRead, version, phase)
				if featErr != nil {
					r.Fail(featErr)
					return V0FetchRequest{}, featErr
				}
				out.Features = feats
				out.Depth.DeepenRelative = feats.DeepenRelative
			} else if len(out.Wants) == 0 {
				negotiatedFmt, fErr := ResolveSelectedFormat(advertised, CapabilityList{}, expectedFormat, pktline.DirectionRead, ServiceUploadPack, version, true, phase)
				if fErr != nil {
					r.Fail(fErr)
					return V0FetchRequest{}, fErr
				}
				out.Format = negotiatedFmt
			}
			wantID, idErr := ParseWireID(out.Format, oidHex, "want", pktline.DirectionRead, ServiceUploadPack, version, true, phase, pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return V0FetchRequest{}, idErr
			}
			if wantID.IsNull() {
				perr := &ProtocolError{
					Service:    ServiceUploadPack,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "want",
					Reason:     "null want object id",
				}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			out.Wants = append(out.Wants, wantID)

		case strings.HasPrefix(line, "shallow "):
			if len(out.Wants) == 0 {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "shallow", Reason: "shallow packet before first want"}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			stage = 1
			shID, idErr := ParseWireID(out.Format, strings.TrimPrefix(line, "shallow "), "shallow", pktline.DirectionRead, ServiceUploadPack, version, true, phase, pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return V0FetchRequest{}, idErr
			}
			if shID.IsNull() {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "shallow", Reason: "null shallow object id"}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			out.Shallow = append(out.Shallow, shID)

		case strings.HasPrefix(line, "deepen "):
			if len(out.Wants) == 0 || out.Depth.Deepen > 0 {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "deepen", Reason: "duplicate or misplaced deepen packet"}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			stage = 1
			dep, dErr := parsePositiveDecimalInt(strings.TrimPrefix(line, "deepen "))
			if dErr != nil {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "deepen", Reason: dErr.Error(), Cause: dErr}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			out.Depth.Deepen = dep

		case strings.HasPrefix(line, "deepen-since "):
			if len(out.Wants) == 0 || out.Depth.DeepenSince.IsSet() {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "deepen-since", Reason: "duplicate or misplaced deepen-since packet"}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			stage = 1
			ts, tErr := strconv.ParseInt(strings.TrimPrefix(line, "deepen-since "), 10, 64)
			if tErr != nil {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "deepen-since", Reason: "invalid deepen-since timestamp", Cause: tErr}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			out.Depth.DeepenSince = opt.Of(ts)

		case strings.HasPrefix(line, "deepen-not "):
			if len(out.Wants) == 0 {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "deepen-not", Reason: "deepen-not before first want"}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			stage = 1
			out.Depth.DeepenNot = append(out.Depth.DeepenNot, strings.TrimPrefix(line, "deepen-not "))

		case strings.HasPrefix(line, "filter "):
			if len(out.Wants) == 0 || sawFilter {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "filter", Reason: "duplicate or misplaced filter packet"}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			stage = 1
			sawFilter = true
			rawFilter := strings.TrimPrefix(line, "filter ")
			if rawFilter == "" {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "filter", Reason: "empty filter-spec in v0/v1 fetch request"}
				r.Fail(perr)
				return V0FetchRequest{}, perr
			}
			out.FilterSpec = rawFilter

		default:
			perr := &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    version,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Offset:     pktOff,
				Field:      "want",
				Reason:     fmt.Sprintf("unexpected record %q in v0/v1 fetch request", line),
			}
			r.Fail(perr)
			return V0FetchRequest{}, perr
		}
	}

	if err := validateV0FetchFeatureGates(&out, readCaps, advertised, convKind, pktline.DirectionRead, version, phase); err != nil {
		r.Fail(err)
		return V0FetchRequest{}, err
	}
	return out, nil
}

func parsePositiveDecimalInt(raw string) (int, error) {
	if raw == "" {
		return 0, errors.New("empty deepen integer")
	}
	for i := range len(raw) {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, errors.New("deepen must be positive decimal digits")
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("deepen must be a positive integer: %w", err)
	}
	if v <= 0 {
		return 0, errors.New("deepen must be a positive integer")
	}
	return v, nil
}

// ShallowUpdate holds shallow and unshallow boundary updates exchanged during a
// shallow fetch.
type ShallowUpdate struct {
	Shallow   []object.ID
	Unshallow []object.ID
}

// WriteShallowReply validates that every Unshallow ID was declared shallow by
// the client and writes the shallow/unshallow lines followed by flush.
func WriteShallowReply(
	ctx context.Context,
	w *pktline.Writer,
	format object.Format,
	clientShallow []object.ID,
	upd ShallowUpdate,
	version ProtocolVersion,
	limits WireLimits,
) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteShallowReply is misuse")
	}
	const phase = "shallow-reply"
	if err := validateShallowUpdate(format, clientShallow, upd, pktline.DirectionWrite, version, phase); err != nil {
		return err
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}
	lines := make([]string, 0, len(upd.Shallow)+len(upd.Unshallow))
	for _, id := range upd.Shallow {
		lines = append(lines, "shallow "+id.String())
	}
	for _, id := range upd.Unshallow {
		lines = append(lines, "unshallow "+id.String())
	}
	wireLens := make([]int, 0, len(lines)+1)
	for _, l := range lines {
		wireLens = append(wireLens, textPacketWireLength(l))
	}
	wireLens = append(wireLens, pktline.HeaderLength)
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, version, true, phase, wireLens); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)
	for _, l := range lines {
		if _, err := w.WriteText(ctx, l); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
	}
	return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, version, true, phase, limits)
}

// ReadShallowReply reads a v0/v1 depth response (`shallow <oid>` and `unshallow
// <oid>` through flush), verifying that unshallow IDs are restricted to IDs
// declared shallow by the client.
func ReadShallowReply(
	ctx context.Context,
	r *pktline.Reader,
	format object.Format,
	clientShallow []object.ID,
	version ProtocolVersion,
	limits WireLimits,
) (ShallowUpdate, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadShallowReply is misuse")
	}
	const phase = "shallow-reply"
	if !format.Valid() {
		return ShallowUpdate{}, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := checkIDSliceFormat(format, clientShallow); err != nil {
		return ShallowUpdate{}, err
	}
	for _, id := range clientShallow {
		if _, err := FormatWireID(format, id, "ClientShallow", ServiceUploadPack, version, true, phase); err != nil {
			return ShallowUpdate{}, err
		}
		if id.IsNull() {
			return ShallowUpdate{}, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "ClientShallow", Reason: "null client shallow id"}
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return ShallowUpdate{}, err
	}
	if r == nil {
		return ShallowUpdate{}, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return ShallowUpdate{}, err
	}

	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)

	clientSet := make(map[object.ID]struct{}, len(clientShallow))
	for _, id := range clientShallow {
		clientSet[id] = struct{}{}
	}

	var out ShallowUpdate
	for {
		pktOff := r.TotalBytes()
		kind, line, err := r.ReadText(ctx, true)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "flush", Reason: "unexpected EOF in shallow reply", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return ShallowUpdate{}, perr
			}
			return ShallowUpdate{}, wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
		if kind == pktline.KindFlush {
			return out, nil
		}
		if kind != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "shallow", Reason: "unexpected control packet or NUL in shallow reply"}
			r.Fail(perr)
			return ShallowUpdate{}, perr
		}
		switch {
		case strings.HasPrefix(line, "shallow "):
			id, idErr := ParseWireID(format, strings.TrimPrefix(line, "shallow "), "shallow", pktline.DirectionRead, ServiceUploadPack, version, true, phase, pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return ShallowUpdate{}, idErr
			}
			if id.IsNull() {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "shallow", Reason: "null shallow id"}
				r.Fail(perr)
				return ShallowUpdate{}, perr
			}
			out.Shallow = append(out.Shallow, id)
		case strings.HasPrefix(line, "unshallow "):
			id, idErr := ParseWireID(format, strings.TrimPrefix(line, "unshallow "), "unshallow", pktline.DirectionRead, ServiceUploadPack, version, true, phase, pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return ShallowUpdate{}, idErr
			}
			if _, ok := clientSet[id]; !ok {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "unshallow", Reason: fmt.Sprintf("unshallow id %s was not declared shallow by client", id)}
				r.Fail(perr)
				return ShallowUpdate{}, perr
			}
			out.Unshallow = append(out.Unshallow, id)
		default:
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "shallow", Reason: fmt.Sprintf("unexpected shallow reply record %q", line)}
			r.Fail(perr)
			return ShallowUpdate{}, perr
		}
	}
}

func validateShallowUpdate(format object.Format, clientShallow []object.ID, upd ShallowUpdate, dir pktline.Direction, version ProtocolVersion, phase string) error {
	if !format.Valid() {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "Format", Reason: "invalid format"}
	}
	if err := checkIDSliceFormat(format, clientShallow); err != nil {
		return err
	}
	if err := checkIDSliceFormat(format, upd.Shallow); err != nil {
		return err
	}
	if err := checkIDSliceFormat(format, upd.Unshallow); err != nil {
		return err
	}
	clientSet := make(map[object.ID]struct{}, len(clientShallow))
	for _, id := range clientShallow {
		if _, err := FormatWireID(format, id, "ClientShallow", ServiceUploadPack, version, true, phase); err != nil {
			return err
		}
		if id.IsNull() {
			return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "ClientShallow", Reason: "null client shallow id"}
		}
		clientSet[id] = struct{}{}
	}
	for _, id := range upd.Shallow {
		if _, err := FormatWireID(format, id, "Shallow", ServiceUploadPack, version, true, phase); err != nil {
			return err
		}
		if id.IsNull() {
			return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "Shallow", Reason: "null shallow id"}
		}
	}
	for _, id := range upd.Unshallow {
		if _, err := FormatWireID(format, id, "Unshallow", ServiceUploadPack, version, true, phase); err != nil {
			return err
		}
		if _, ok := clientSet[id]; !ok {
			return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: dir, Field: "Unshallow", Reason: fmt.Sprintf("unshallow id %s was not declared shallow by client", id)}
		}
	}
	return nil
}

// HaveBatch represents one v0/v1 negotiation batch of zero or more `have <oid>`
// packets terminated by either flush (`Done: false`) or `done` (`Done: true`).
type HaveBatch struct {
	Haves []object.ID
	Done  bool
}

// WriteHaveBatch encodes batch onto w.
func WriteHaveBatch(ctx context.Context, w *pktline.Writer, format object.Format, batch HaveBatch, version ProtocolVersion, limits WireLimits) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteHaveBatch is misuse")
	}
	const phase = "haves"
	if !format.Valid() {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	if err := checkIDSliceFormat(format, batch.Haves); err != nil {
		return err
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}
	for _, h := range batch.Haves {
		if _, err := FormatWireID(format, h, "Haves", ServiceUploadPack, version, true, phase); err != nil {
			return err
		}
		if h.IsNull() {
			return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Haves", Reason: "null have object id"}
		}
	}
	if !batch.Done && len(batch.Haves) == 0 {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Haves", Reason: "non-done have batch must contain at least one have"}
	}
	wireLens := make([]int, 0, len(batch.Haves)+1)
	for _, h := range batch.Haves {
		wireLens = append(wireLens, textPacketWireLength("have "+h.String()))
	}
	if batch.Done {
		wireLens = append(wireLens, textPacketWireLength("done"))
	} else {
		wireLens = append(wireLens, pktline.HeaderLength)
	}
	if err := preflightWritePackets(w.TotalBytes(), limits, ServiceUploadPack, version, true, phase, wireLens); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.ResetPhase(phase)
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)
	for _, h := range batch.Haves {
		if _, err := w.WriteText(ctx, "have "+h.String()); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
	}
	if batch.Done {
		_, err := w.WriteText(ctx, "done")
		return wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
	}
	return wrapProtocolError(ctx, w.WriteFlush(ctx), ServiceUploadPack, version, true, phase, limits)
}

// ReadHaveBatch reads one v0/v1 negotiation round of `have <oid>` packets
// ending at either flush (`Done: false`) or `done` (`Done: true`).
func ReadHaveBatch(ctx context.Context, r *pktline.Reader, format object.Format, version ProtocolVersion, limits WireLimits) (HaveBatch, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadHaveBatch is misuse")
	}
	const phase = "haves"
	if !format.Valid() {
		return HaveBatch{}, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return HaveBatch{}, err
	}
	if r == nil {
		return HaveBatch{}, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return HaveBatch{}, err
	}
	r.ResetPhase(phase)
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)

	var out HaveBatch
	for {
		pktOff := r.TotalBytes()
		kind, line, err := r.ReadText(ctx, true)
		if err != nil {
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "haves", Reason: "unexpected EOF in have negotiation", Cause: io.ErrUnexpectedEOF}
				r.Fail(perr)
				return HaveBatch{}, perr
			}
			return HaveBatch{}, wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
		if kind == pktline.KindFlush {
			return out, nil
		}
		if kind != pktline.KindData || strings.IndexByte(line, 0) >= 0 {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "haves", Reason: "unexpected control packet or NUL in have negotiation"}
			r.Fail(perr)
			return HaveBatch{}, perr
		}
		if line == "done" {
			out.Done = true
			return out, nil
		}
		if !strings.HasPrefix(line, "have ") {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "have", Reason: fmt.Sprintf("unexpected negotiation record %q", line)}
			r.Fail(perr)
			return HaveBatch{}, perr
		}
		id, idErr := ParseWireID(format, strings.TrimPrefix(line, "have "), "have", pktline.DirectionRead, ServiceUploadPack, version, true, phase, pktOff)
		if idErr != nil {
			r.Fail(idErr)
			return HaveBatch{}, idErr
		}
		if id.IsNull() {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "have", Reason: "null have object id"}
			r.Fail(perr)
			return HaveBatch{}, perr
		}
		out.Haves = append(out.Haves, id)
	}
}

// AckKind classifies a v0/v1 negotiation acknowledgment packet.
type AckKind uint8

const (
	// AckNAK denotes a NAK negotiation response packet.
	AckNAK AckKind = 1
	// AckFinal denotes an unqualified final "ACK <oid>" packet.
	AckFinal AckKind = 2
	// AckContinue denotes an "ACK <oid> continue" packet in multi_ack mode.
	AckContinue AckKind = 3
	// AckCommon denotes an "ACK <oid> common" packet in multi_ack_detailed mode.
	AckCommon AckKind = 4
	// AckReady denotes an "ACK <oid> ready" packet in multi_ack_detailed mode.
	AckReady AckKind = 5
)

// String returns the canonical name of k.
func (k AckKind) String() string {
	switch k {
	case AckNAK:
		return "NAK"
	case AckFinal:
		return "ACK"
	case AckContinue:
		return "ACK continue"
	case AckCommon:
		return "ACK common"
	case AckReady:
		return "ACK ready"
	default:
		return fmt.Sprintf("AckKind(%d)", k)
	}
}

// AckPacket represents one decoded or outgoing v0/v1 negotiation response line.
type AckPacket struct {
	Kind AckKind
	ID   object.ID
}

// WriteAckPacket writes one ACK or NAK packet admitted under mode.
func WriteAckPacket(ctx context.Context, w *pktline.Writer, format object.Format, mode AckMode, pkt AckPacket, version ProtocolVersion, limits WireLimits) error {
	if ctx == nil {
		panic("transport: nil context.Context in WriteAckPacket is misuse")
	}
	const phase = "negotiation"
	if !format.Valid() {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	if pkt.Kind != AckNAK {
		if err := checkIDFormat(format, pkt.ID); err != nil {
			return err
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return err
	}
	if w == nil {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
	}

	var line string
	switch pkt.Kind {
	case AckNAK:
		line = "NAK"
	case AckFinal:
		hexStr, err := FormatWireID(format, pkt.ID, "Ack.ID", ServiceUploadPack, version, true, phase)
		if err != nil {
			return err
		}
		line = "ACK " + hexStr
	case AckContinue:
		if mode != AckModeMulti {
			return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Ack", Reason: "ACK continue is valid only in multi_ack mode"}
		}
		hexStr, err := FormatWireID(format, pkt.ID, "Ack.ID", ServiceUploadPack, version, true, phase)
		if err != nil {
			return err
		}
		line = "ACK " + hexStr + " continue"
	case AckCommon:
		if mode != AckModeDetailed {
			return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Ack", Reason: "ACK common is valid only in multi_ack_detailed mode"}
		}
		hexStr, err := FormatWireID(format, pkt.ID, "Ack.ID", ServiceUploadPack, version, true, phase)
		if err != nil {
			return err
		}
		line = "ACK " + hexStr + " common"
	case AckReady:
		if mode != AckModeDetailed {
			return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Ack", Reason: "ACK ready is valid only in multi_ack_detailed mode"}
		}
		hexStr, err := FormatWireID(format, pkt.ID, "Ack.ID", ServiceUploadPack, version, true, phase)
		if err != nil {
			return err
		}
		line = "ACK " + hexStr + " ready"
	default:
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Ack", Reason: fmt.Sprintf("invalid AckKind %d", pkt.Kind)}
	}
	wireLen := pktline.HeaderLength + len(line) + 1
	if wireLen > limits.MaxPacketLength {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Offset: w.TotalBytes(), Field: "pkt-len", Limit: LimitPacketLength, Bound: int64(limits.MaxPacketLength), Observed: int64(wireLen), Reason: "ACK packet exceeds MaxPacketLength"}
	}
	if w.PhasePackets()+1 > limits.MaxPhasePackets {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Offset: w.TotalBytes(), Field: "phase-packets", Limit: LimitPhasePackets, Bound: limits.MaxPhasePackets, Observed: w.PhasePackets() + 1, Reason: "ACK packet exceeds MaxPhasePackets"}
	}
	if w.TotalBytes()+int64(wireLen) > limits.MaxTotalBytes {
		return &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Offset: w.TotalBytes(), Field: "total-bytes", Limit: LimitTotalBytes, Bound: limits.MaxTotalBytes, Observed: w.TotalBytes() + int64(wireLen), Reason: "ACK packet exceeds MaxTotalBytes"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)
	_, err := w.WriteText(ctx, line)
	return wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
}

// ReadAckPacket reads and validates one ACK or NAK packet under mode.
func ReadAckPacket(ctx context.Context, r *pktline.Reader, format object.Format, mode AckMode, version ProtocolVersion, limits WireLimits) (AckPacket, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadAckPacket is misuse")
	}
	const phase = "negotiation"
	if !format.Valid() {
		return AckPacket{}, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Format", Reason: "invalid format"}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return AckPacket{}, err
	}
	if r == nil {
		return AckPacket{}, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
	}
	if err := ctx.Err(); err != nil {
		return AckPacket{}, err
	}
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)
	pktOff := r.TotalBytes()
	kind, line, err := r.ReadText(ctx, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ACK", Reason: "unexpected EOF waiting for ACK/NAK", Cause: io.ErrUnexpectedEOF}
			r.Fail(perr)
			return AckPacket{}, perr
		}
		return AckPacket{}, wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
	}
	if kind != pktline.KindData {
		perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: kind.String(), Reason: "unexpected control packet waiting for ACK/NAK"}
		r.Fail(perr)
		return AckPacket{}, perr
	}
	if line == "NAK" {
		return AckPacket{Kind: AckNAK}, nil
	}
	if !strings.HasPrefix(line, "ACK ") {
		perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ACK", Reason: fmt.Sprintf("expected ACK or NAK, got %q", line)}
		r.Fail(perr)
		return AckPacket{}, perr
	}
	rest := strings.TrimPrefix(line, "ACK ")
	oidHex, status, hasStatus := strings.Cut(rest, " ")
	id, idErr := ParseWireID(format, oidHex, "ACK.ID", pktline.DirectionRead, ServiceUploadPack, version, true, phase, pktOff)
	if idErr != nil {
		r.Fail(idErr)
		return AckPacket{}, idErr
	}
	if !hasStatus {
		return AckPacket{Kind: AckFinal, ID: id}, nil
	}
	switch status {
	case "continue":
		if mode != AckModeMulti {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ACK", Reason: "received ACK continue outside multi_ack mode"}
			r.Fail(perr)
			return AckPacket{}, perr
		}
		return AckPacket{Kind: AckContinue, ID: id}, nil
	case "common":
		if mode != AckModeDetailed {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ACK", Reason: "received ACK common outside multi_ack_detailed mode"}
			r.Fail(perr)
			return AckPacket{}, perr
		}
		return AckPacket{Kind: AckCommon, ID: id}, nil
	case "ready":
		if mode != AckModeDetailed {
			perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ACK", Reason: "received ACK ready outside multi_ack_detailed mode"}
			r.Fail(perr)
			return AckPacket{}, perr
		}
		return AckPacket{Kind: AckReady, ID: id}, nil
	default:
		perr := &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Offset: pktOff, Field: "ACK", Reason: fmt.Sprintf("unknown ACK modifier %q", status)}
		r.Fail(perr)
		return AckPacket{}, perr
	}
}

// AckResponder enforces server-side v0/v1 negotiation framing across
// single-ack, multi_ack, multi_ack_detailed, and no-done modes.
type AckResponder struct {
	format     object.Format
	mode       AckMode
	noDone     bool
	version    ProtocolVersion
	limits     WireLimits
	rounds     int
	hasCommon  bool
	lastCommon object.ID
	singleSent bool
	readySent  bool
	finished   bool
}

// NewAckResponder constructs a stateful [AckResponder] for a v0/v1 negotiation.
func NewAckResponder(format object.Format, features V0FetchFeatures, convKind ConversationKind, version ProtocolVersion, limits WireLimits) (*AckResponder, error) {
	if !format.Valid() {
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionWrite, Field: "Format", Reason: "invalid format"}
	}
	if err := validateV0FeatureExclusions(features, convKind, pktline.DirectionWrite, version, "negotiation"); err != nil {
		return nil, err
	}
	return &AckResponder{
		format:  format,
		mode:    EffectiveAckMode(features),
		noDone:  features.NoDone,
		version: version,
		limits:  limits,
	}, nil
}

// OnCommonHave records id as a common ancestor and emits the mode-appropriate
// intermediate ACK packet (remaining silent after the first ACK in single-ack
// mode).
func (a *AckResponder) OnCommonHave(ctx context.Context, w *pktline.Writer, id object.ID, ready bool) (packReadyNow bool, err error) {
	if a.finished {
		return false, &ProtocolError{Service: ServiceUploadPack, Version: a.version, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionWrite, Field: "AckResponder", Reason: "negotiation already finished"}
	}
	a.hasCommon = true
	a.lastCommon = id

	switch a.mode {
	case AckModeSingle:
		if !a.singleSent {
			a.singleSent = true
			if err := WriteAckPacket(ctx, w, a.format, a.mode, AckPacket{Kind: AckFinal, ID: id}, a.version, a.limits); err != nil {
				return false, err
			}
		}
		return false, nil

	case AckModeMulti:
		return false, WriteAckPacket(ctx, w, a.format, a.mode, AckPacket{Kind: AckContinue, ID: id}, a.version, a.limits)

	case AckModeDetailed:
		kind := AckCommon
		if ready {
			kind = AckReady
			a.readySent = true
		}
		if err := WriteAckPacket(ctx, w, a.format, a.mode, AckPacket{Kind: kind, ID: id}, a.version, a.limits); err != nil {
			return false, err
		}
		if ready && a.noDone {
			a.finished = true
			if err := WriteAckPacket(ctx, w, a.format, a.mode, AckPacket{Kind: AckFinal, ID: id}, a.version, a.limits); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, nil
	default:
		return false, &ProtocolError{Service: ServiceUploadPack, Version: a.version, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionWrite, Field: "AckMode", Reason: "invalid AckMode"}
	}
}

// EndBatch completes a flushed or done have batch, enforcing
// MaxNegotiationRounds and emitting NAK or the final ACK as required by the
// negotiated mode.
func (a *AckResponder) EndBatch(ctx context.Context, w *pktline.Writer, done bool) (sendPack bool, err error) {
	if a.finished {
		return false, &ProtocolError{Service: ServiceUploadPack, Version: a.version, HasVersion: true, Phase: "negotiation", Direction: pktline.DirectionWrite, Field: "AckResponder", Reason: "negotiation already finished"}
	}
	a.rounds++
	if a.rounds > a.limits.MaxNegotiationRounds {
		return false, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    a.version,
			HasVersion: true,
			Phase:      "negotiation",
			Direction:  pktline.DirectionWrite,
			Field:      "negotiation-rounds",
			Limit:      LimitNegotiationRounds,
			Bound:      int64(a.limits.MaxNegotiationRounds),
			Observed:   int64(a.rounds),
			Reason:     "negotiation round limit exceeded",
		}
	}

	if !done {
		if a.mode == AckModeSingle && a.singleSent {
			return false, nil
		}
		return false, WriteAckPacket(ctx, w, a.format, a.mode, AckPacket{Kind: AckNAK}, a.version, a.limits)
	}

	a.finished = true
	if a.mode == AckModeSingle {
		if !a.singleSent {
			if err := WriteAckPacket(ctx, w, a.format, a.mode, AckPacket{Kind: AckNAK}, a.version, a.limits); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	if a.hasCommon {
		if err := WriteAckPacket(ctx, w, a.format, a.mode, AckPacket{Kind: AckFinal, ID: a.lastCommon}, a.version, a.limits); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := WriteAckPacket(ctx, w, a.format, a.mode, AckPacket{Kind: AckNAK}, a.version, a.limits); err != nil {
		return false, err
	}
	return true, nil
}

// ReadV0PackStream opens a forward-only [*PackStream] for a v0/v1 fetch
// response, using sideband demultiplexing + required terminal flush when
// sideband is active or raw bounded stream delivery otherwise.
func ReadV0PackStream(
	ctx context.Context,
	r *pktline.Reader,
	rawFallback io.Reader,
	sideband pktline.SidebandMode,
	events EventSink,
	version ProtocolVersion,
	limits WireLimits,
	releaseFn func() error,
) (*PackStream, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ReadV0PackStream is misuse")
	}
	const phase = "pack"
	if err := ValidateWireLimits(limits, pktline.DirectionRead, ServiceUploadPack, opt.Of(version), phase); err != nil {
		if releaseFn != nil {
			_ = releaseFn()
		}
		return nil, err
	}
	if !sideband.Valid() {
		if releaseFn != nil {
			_ = releaseFn()
		}
		return nil, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "SidebandMode", Reason: "invalid sideband mode"}
	}
	if err := ctx.Err(); err != nil {
		if releaseFn != nil {
			_ = releaseFn()
		}
		return nil, err
	}
	if sideband != pktline.SidebandNone {
		if r == nil {
			if releaseFn != nil {
				_ = releaseFn()
			}
			return nil, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "Reader", Reason: "nil pktline.Reader"}
		}
		return newSidebandPackStream(ctx, r, sideband, events, ServiceUploadPack, version, true, phase, limits, releaseFn)
	}
	var already int64
	if r != nil {
		already = r.TotalBytes()
	}
	return newRawPackStream(ctx, rawFallback, already, ServiceUploadPack, version, true, phase, limits, releaseFn)
}

// WriteV0PackStream streams pack bytes onto w (using sideband + terminal flush
// when sideband != [pktline.SidebandNone], or writing raw bytes to rawOut with
// wire-limit accounting when sideband == [pktline.SidebandNone]).
func WriteV0PackStream(
	ctx context.Context,
	w *pktline.Writer,
	rawOut io.Writer,
	pack io.Reader,
	sideband pktline.SidebandMode,
	version ProtocolVersion,
	limits WireLimits,
) (int64, error) {
	if ctx == nil {
		panic("transport: nil context.Context in WriteV0PackStream is misuse")
	}
	const phase = "pack"
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceUploadPack, opt.Of(version), phase); err != nil {
		return 0, err
	}
	if pack == nil || !sideband.Valid() {
		return 0, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Pack", Reason: "nil pack reader or invalid sideband mode"}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if sideband != pktline.SidebandNone {
		if w == nil {
			return 0, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil pktline.Writer"}
		}
		w.ResetPhase(phase)
		w.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), phase)
		mux, err := pktline.NewSidebandMux(w, sideband)
		if err != nil {
			return 0, wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
		n, err := io.Copy(mux.DataWriter(ctx), pack)
		if err != nil {
			return n, wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
		if err := mux.Flush(ctx); err != nil {
			return n, wrapProtocolError(ctx, err, ServiceUploadPack, version, true, phase, limits)
		}
		return n, nil
	}

	if rawOut == nil {
		return 0, &ProtocolError{Service: ServiceUploadPack, Version: version, HasVersion: true, Phase: phase, Direction: pktline.DirectionWrite, Field: "Writer", Reason: "nil raw output writer"}
	}
	var startBytes int64
	if w != nil {
		startBytes = w.TotalBytes()
	}
	return copyRawPackBounded(ctx, rawOut, pack, startBytes, ServiceUploadPack, version, phase, limits)
}

func copyRawPackBounded(
	ctx context.Context,
	dst io.Writer,
	src io.Reader,
	startBytes int64,
	service Service,
	version ProtocolVersion,
	phase string,
	limits WireLimits,
) (int64, error) {
	wrappedDst := wrapWriterForDeadlines(dst)
	wds, _ := wrappedDst.(pktline.WriteDeadlineSetter)

	buf := make([]byte, 32*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			if startBytes+written+int64(nr) > limits.MaxTotalBytes {
				return written, &ProtocolError{
					Service:    service,
					Version:    version,
					HasVersion: true,
					Phase:      phase,
					Direction:  pktline.DirectionWrite,
					Offset:     startBytes + written,
					Field:      "total-bytes",
					Limit:      LimitTotalBytes,
					Bound:      limits.MaxTotalBytes,
					Observed:   startBytes + written + int64(nr),
					Reason:     "pack write exceeded total byte limit",
				}
			}
			var stopCancel func() bool
			var afterDone chan struct{}
			if wds != nil {
				if dErr := wds.SetWriteDeadline(time.Now().Add(limits.IdleTimeout)); dErr != nil {
					return written, wrapProtocolError(ctx, dErr, service, version, true, phase, limits)
				}
				if ctx.Done() != nil {
					afterDone = make(chan struct{})
					stopCancel = context.AfterFunc(ctx, func() {
						defer close(afterDone)
						_ = wds.SetWriteDeadline(time.Now())
					})
				}
			}
			nw, werr := wrappedDst.Write(buf[:nr])
			if stopCancel != nil {
				if !stopCancel() {
					<-afterDone
				}
			}
			if wds != nil {
				_ = wds.SetWriteDeadline(time.Time{})
			}
			if nw > 0 {
				written += int64(nw)
			}
			if werr == nil && nw != nr {
				werr = io.ErrShortWrite
			}
			if werr != nil {
				if ctx.Err() != nil {
					return written, ctx.Err()
				}
				var te interface{ Timeout() bool }
				if errors.As(werr, &te) && te.Timeout() {
					return written, &ProtocolError{
						Service:    service,
						Version:    version,
						HasVersion: true,
						Phase:      phase,
						Direction:  pktline.DirectionWrite,
						Offset:     startBytes + written,
						Field:      "pack",
						Limit:      LimitIdle,
						IdleBound:  limits.IdleTimeout,
						Reason:     "pack write idle timeout exceeded",
					}
				}
				return written, wrapProtocolError(ctx, werr, service, version, true, phase, limits)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return written, nil
			}
			return written, wrapProtocolError(ctx, rerr, service, version, true, phase, limits)
		}
	}
}
