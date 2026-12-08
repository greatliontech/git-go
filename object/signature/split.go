package signature

import (
	"bytes"
	"context"
	"strings"

	"github.com/greatliontech/git-go/object"
)

func readCommitOrTagBytes(ctx context.Context, obj object.Object) (object.Format, object.Kind, []byte, error) {
	if obj == nil {
		panic(panicNilObject)
	}
	format, kind := obj.Format(), obj.Kind()
	if !format.Valid() {
		return object.FormatUnset, object.KindInvalid, nil, &object.InvalidIDError{Format: format}
	}
	if err := object.ValidateKind(kind); err != nil {
		return object.FormatUnset, object.KindInvalid, nil, err
	}
	if kind != object.KindCommit && kind != object.KindTag {
		return object.FormatUnset, object.KindInvalid, nil, &object.UnexpectedObjectTypeError{ID: obj.ID(), Expected: object.KindCommit, Actual: kind}
	}
	if err := checkContext(ctx); err != nil {
		return object.FormatUnset, object.KindInvalid, nil, err
	}
	data, err := object.ReadAll(ctx, obj)
	return format, kind, data, err
}

// HeaderSignature holds an unfolded cryptographic signature header ("gpgsig" or
// "gpgsig-sha256") preserved in stored header order on a commit or tag.
type HeaderSignature struct {
	Header    string
	Signature []byte
}

// Split represents the result of splitting a commit or tag into its signed
// payload, signature bytes, detected [Format], and unfolded signature headers.
type Split struct {
	Format           object.Format
	Kind             object.Kind
	Signed           bool
	SigFormat        Format
	Payload          []byte
	Signature        []byte
	HeaderSignatures []HeaderSignature
}

func validateSignatureArmor(sig string, offsets []uint64, allowMultipleBlocks bool, specs []armorMarkerSpec) (Format, error) {
	if sig == "" {
		return nil, &AmbiguousError{Reason: "empty signature value", Offsets: offsets}
	}
	firstLine, _, _ := strings.Cut(sig, "\n")
	if _, ok := matchOpeningMarker(strings.TrimSuffix(firstLine, "\r"), specs); !ok {
		return nil, &AmbiguousError{Reason: "signature does not begin with a recognized opening marker", Offsets: offsets}
	}
	var baseOffset, openOffset uint64
	if len(offsets) > 0 {
		baseOffset = offsets[0]
	}
	var inBlock bool
	var curSpec armorMarkerSpec
	var detectedFormat Format
	var blockCount int

	for pos := 0; pos < len(sig); {
		lineOffset := baseOffset + uint64(pos)
		line, _, hasNL := strings.Cut(sig[pos:], "\n")
		trimmed := strings.TrimSuffix(line, "\r")
		if spec, isOpen := matchOpeningMarker(trimmed, specs); isOpen {
			if inBlock {
				return nil, &AmbiguousError{Reason: "opening marker encountered before matching closing marker", Offsets: []uint64{openOffset, lineOffset}}
			}
			if !allowMultipleBlocks && blockCount >= 1 {
				return nil, &AmbiguousError{Reason: "signer result contains multiple opening-marker lines", Offsets: []uint64{baseOffset, lineOffset}}
			}
			if blockCount > 0 && spec.format.Name() != detectedFormat.Name() {
				return nil, &AmbiguousError{Reason: "concatenated signatures use conflicting formats", Offsets: offsets}
			}
			if blockCount == 0 {
				detectedFormat = spec.format
			}
			inBlock, curSpec, openOffset = true, spec, lineOffset
			blockCount++
		} else if inBlock {
			if trimmed == curSpec.closeMarker {
				inBlock = false
			}
		} else if strings.TrimSpace(trimmed) != "" {
			return nil, &AmbiguousError{Reason: "content outside signature armor block", Offsets: []uint64{lineOffset}}
		}
		if !hasNL {
			break
		}
		pos += len(line) + 1
	}
	if inBlock {
		return nil, &AmbiguousError{Reason: "signature armor lacks matching closing-marker line", Offsets: []uint64{openOffset}}
	}
	return detectedFormat, nil
}

func rawHeaderEndOffset(data []byte, headers []object.RawHeader, idx int, body []byte) int {
	if idx+1 < len(headers) {
		return int(headers[idx+1].Offset)
	}
	return len(data) - len(body) - 1
}

// HeaderSeparatorOffset returns the byte offset of the blank LF separator line if present.
func HeaderSeparatorOffset(data []byte) (int, bool, error) {
	_, body, hasSep, err := object.InspectHeaders(data)
	if err != nil || !hasSep {
		return 0, false, err
	}
	return len(data) - len(body) - 1, true, nil
}

func validateCommonSplitInput(format object.Format, kind object.Kind, data []byte) ([]object.RawHeader, []byte, error) {
	if _, err := object.ReadLinks(format, kind, data); err != nil {
		return nil, nil, err
	}
	headers, body, hasSeparator, err := object.InspectHeaders(data)
	if err != nil {
		return nil, nil, err
	}
	if !hasSeparator {
		return nil, nil, &object.MalformedObjectError{Field: kind.String(), Offset: uint64(len(data))}
	}
	return headers, body, nil
}

func unfoldRawHeaderBytes(raw []byte) string {
	_, afterSpace, _ := strings.Cut(string(raw), " ")
	return strings.ReplaceAll(afterSpace, "\n ", "\n")
}

func splitCommitBytes(format object.Format, data []byte, headers []object.RawHeader, body []byte, specs []armorMarkerSpec) (Split, error) {
	selectedName := HeaderName(format)
	var (
		headerSigs      []HeaderSignature
		sigBuilder      strings.Builder
		selectedOffsets []uint64
	)
	for i, h := range headers {
		if !isSignatureHeaderName(h.Name) {
			continue
		}
		endOffset := rawHeaderEndOffset(data, headers, i, body)
		unfolded := unfoldRawHeaderBytes(data[h.Offset:endOffset])
		headerSigs = append(headerSigs, HeaderSignature{
			Header:    h.Name,
			Signature: []byte(unfolded),
		})
		if h.Name == selectedName {
			sigBuilder.WriteString(unfolded)
			selectedOffsets = append(selectedOffsets, h.Offset)
		}
	}
	if len(selectedOffsets) == 0 {
		return Split{
			Format:           format,
			Kind:             object.KindCommit,
			Signed:           false,
			HeaderSignatures: headerSigs,
		}, nil
	}
	sigStr := sigBuilder.String()
	sigFormat, err := validateSignatureArmor(sigStr, selectedOffsets, true, specs)
	if err != nil {
		return Split{}, err
	}
	var payloadBuilder bytes.Buffer
	for i, h := range headers {
		if strings.HasPrefix(h.Name, headerNameGPGSig) {
			continue
		}
		payloadBuilder.Write(data[h.Offset:rawHeaderEndOffset(data, headers, i, body)])
	}
	payloadBuilder.Write(data[len(data)-len(body)-1:])
	return Split{
		Format:           format,
		Kind:             object.KindCommit,
		Signed:           true,
		SigFormat:        sigFormat,
		Payload:          payloadBuilder.Bytes(),
		Signature:        []byte(sigStr),
		HeaderSignatures: headerSigs,
	}, nil
}

func findAllMarkerLineOffsets(data string, startPos int, specs []armorMarkerSpec) []int {
	var offsets []int
	for pos := startPos; pos <= len(data); {
		line, _, hasNL := strings.Cut(data[pos:], "\n")
		if _, ok := matchOpeningMarker(strings.TrimSuffix(line, "\r"), specs); ok {
			offsets = append(offsets, pos)
		}
		if !hasNL {
			break
		}
		pos += len(line) + 1
	}
	return offsets
}

func hasClosingMarkerInRange(segment, closeMarker string) bool {
	_, rest, hasFirstNL := strings.Cut(segment, "\n")
	if !hasFirstNL {
		return false
	}
	for pos := 0; pos <= len(rest); {
		line, _, hasNL := strings.Cut(rest[pos:], "\n")
		if strings.TrimSuffix(line, "\r") == closeMarker {
			return true
		}
		if !hasNL {
			break
		}
		pos += len(line) + 1
	}
	return false
}

func checkTagSignatureHeaderArrangement(headers []object.RawHeader) error {
	var (
		hasGPGSig, hasGPGSigS2 bool
		gpgSigOff, gpgSigS2Off uint64
		afterStd               bool
		prevStdOffset          uint64
	)
	for _, h := range headers {
		if isSignatureHeaderName(h.Name) {
			if h.Name == headerNameGPGSig {
				if hasGPGSig {
					return &AmbiguousError{Reason: "unsupported tag signature header arrangement", Offsets: []uint64{gpgSigOff, h.Offset}}
				}
				hasGPGSig, gpgSigOff = true, h.Offset
			} else {
				if hasGPGSigS2 {
					return &AmbiguousError{Reason: "unsupported tag signature header arrangement", Offsets: []uint64{gpgSigS2Off, h.Offset}}
				}
				hasGPGSigS2, gpgSigS2Off = true, h.Offset
			}
			if afterStd {
				return &AmbiguousError{Reason: "unsupported tag signature header arrangement", Offsets: []uint64{prevStdOffset, h.Offset}}
			}
			afterStd, prevStdOffset = true, h.Offset
			continue
		}
		if strings.HasPrefix(h.Name, headerNameGPGSig) {
			if afterStd {
				return &AmbiguousError{Reason: "nonstandard gpgsig-prefixed header interleaved after standard tag signature header", Offsets: []uint64{prevStdOffset, h.Offset}}
			}
			continue
		}
		afterStd = false
	}
	return nil
}

func buildTagUnsignedHeaderPrefix(data []byte, headers []object.RawHeader, body []byte) bytes.Buffer {
	var payloadBuilder bytes.Buffer
	for i, h := range headers {
		if isSignatureHeaderName(h.Name) {
			continue
		}
		payloadBuilder.Write(data[h.Offset:rawHeaderEndOffset(data, headers, i, body)])
	}
	return payloadBuilder
}

func splitTagBytes(format object.Format, data []byte, headers []object.RawHeader, body []byte, specs []armorMarkerSpec) (Split, error) {
	if err := checkTagSignatureHeaderArrangement(headers); err != nil {
		return Split{}, err
	}
	selectedName := HeaderName(format)
	var (
		headerSigs     []HeaderSignature
		selectedSig    string
		selectedOffset uint64
		hasSelectedHdr bool
	)
	for i, h := range headers {
		if !isSignatureHeaderName(h.Name) {
			continue
		}
		endOffset := rawHeaderEndOffset(data, headers, i, body)
		unfolded := unfoldRawHeaderBytes(data[h.Offset:endOffset])
		headerSigs = append(headerSigs, HeaderSignature{
			Header:    h.Name,
			Signature: []byte(unfolded),
		})
		if h.Name == selectedName {
			selectedSig = unfolded
			selectedOffset = h.Offset
			hasSelectedHdr = true
		}
	}

	s := string(data)
	msgStart := len(data) - len(body)
	markerOffsets := findAllMarkerLineOffsets(s, msgStart, specs)
	if len(markerOffsets) == 0 {
		if !hasSelectedHdr {
			return Split{
				Format:           format,
				Kind:             object.KindTag,
				Signed:           false,
				HeaderSignatures: headerSigs,
			}, nil
		}
		sigFormat, err := validateSignatureArmor(selectedSig, []uint64{selectedOffset}, true, specs)
		if err != nil {
			return Split{}, err
		}
		payloadBuilder := buildTagUnsignedHeaderPrefix(data, headers, body)
		payloadBuilder.Write(data[msgStart-1:])
		return Split{
			Format:           format,
			Kind:             object.KindTag,
			Signed:           true,
			SigFormat:        sigFormat,
			Payload:          payloadBuilder.Bytes(),
			Signature:        []byte(selectedSig),
			HeaderSignatures: headerSigs,
		}, nil
	}
	for i := 0; i < len(markerOffsets)-1; i++ {
		curStart, nextStart := markerOffsets[i], markerOffsets[i+1]
		firstLine, _, _ := strings.Cut(s[curStart:nextStart], "\n")
		spec, _ := matchOpeningMarker(strings.TrimSuffix(firstLine, "\r"), specs)
		if !hasClosingMarkerInRange(s[curStart:nextStart], spec.closeMarker) {
			return Split{}, &AmbiguousError{Reason: "incomplete signature armor block before selected tag boundary", Offsets: []uint64{uint64(curStart), uint64(nextStart)}}
		}
	}
	boundary := markerOffsets[len(markerOffsets)-1]
	sigStr := s[boundary:]
	sigFormat, err := validateSignatureArmor(sigStr, []uint64{uint64(boundary)}, false, specs)
	if err != nil {
		return Split{}, err
	}
	payloadBuilder := buildTagUnsignedHeaderPrefix(data, headers, body)
	payloadBuilder.WriteString(s[msgStart-1 : boundary])
	return Split{
		Format:           format,
		Kind:             object.KindTag,
		Signed:           true,
		SigFormat:        sigFormat,
		Payload:          payloadBuilder.Bytes(),
		Signature:        []byte(sigStr),
		HeaderSignatures: headerSigs,
	}, nil
}

// SplitBytes splits commit or tag content bytes under format and kind into
// their signed payload, signature bytes, and detected [Format] against formats
// (defaulting to [DefaultFormats] when empty).
func SplitBytes(ctx context.Context, format object.Format, kind object.Kind, content []byte, formats ...Format) (Split, error) {
	specs, err := resolveArmorSpecs(formats)
	if err != nil {
		return Split{}, err
	}
	if !format.Valid() {
		return Split{}, &object.InvalidIDError{Format: format}
	}
	if err := object.ValidateKind(kind); err != nil {
		return Split{}, err
	}
	if kind != object.KindCommit && kind != object.KindTag {
		return Split{}, &object.UnexpectedObjectTypeError{Expected: object.KindCommit, Actual: kind}
	}
	if err := checkContext(ctx); err != nil {
		return Split{}, err
	}
	headers, body, err := validateCommonSplitInput(format, kind, content)
	if err != nil {
		return Split{}, err
	}
	if kind == object.KindCommit {
		return splitCommitBytes(format, content, headers, body, specs)
	}
	return splitTagBytes(format, content, headers, body, specs)
}

// SplitObject splits a commit or tag [object.Object] into its signed payload,
// signature bytes, and detected [Format] against formats (defaulting to
// [DefaultFormats] when empty).
func SplitObject(ctx context.Context, obj object.Object, formats ...Format) (Split, error) {
	if _, err := resolveArmorSpecs(formats); err != nil {
		if obj == nil {
			panic(panicNilObject)
		}
		return Split{}, err
	}
	format, kind, data, err := readCommitOrTagBytes(ctx, obj)
	if err != nil {
		return Split{}, err
	}
	return SplitBytes(ctx, format, kind, data, formats...)
}

// SplitMergeTag splits an embedded tag in a commit's "mergetag" [object.Header]
// record under format against formats (defaulting to [DefaultFormats] when empty).
func SplitMergeTag(ctx context.Context, format object.Format, header object.Header, formats ...Format) (Split, error) {
	if _, err := resolveArmorSpecs(formats); err != nil {
		return Split{}, err
	}
	if !format.Valid() {
		return Split{}, &object.InvalidIDError{Format: format}
	}
	if header.Name != "mergetag" {
		return Split{}, &object.MalformedObjectError{Field: "mergetag"}
	}
	val := header.Value
	if val != "" {
		val += "\n"
	}
	return SplitBytes(ctx, format, object.KindTag, []byte(val), formats...)
}
