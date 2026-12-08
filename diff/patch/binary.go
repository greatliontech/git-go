package patch

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/lib/base85"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object/delta"
)

// DefaultBinaryCompressionLevel is the default zlib compression level (1,
// fastest speed) for binary patch payloads.
const DefaultBinaryCompressionLevel = 1

// ValidateCompressionLevel validates a binary-patch zlib compression level: -1
// selects zlib's default compression (level 6), and 0..9 select explicit
// compression levels.
func ValidateCompressionLevel(level int) error {
	if err := zlibstream.ValidateLevel(level); err != nil {
		return &InvalidPatchOptionsError{
			Option: "CompressionLevel",
			Role:   "binary_compression",
			Value:  strconv.Itoa(level),
			Reason: "zlib compression level must be -1 or in 0..9",
			Cause:  err,
		}
	}
	return nil
}

// BinaryKind classifies one direction of a `GIT binary patch` body as literal
// or delta.
type BinaryKind string

const (
	// BinaryKindLiteral indicates a `literal <n>` binary body.
	BinaryKindLiteral BinaryKind = "literal"
	// BinaryKindDelta indicates a `delta <n>` pack-delta binary body.
	BinaryKindDelta BinaryKind = "delta"
)

// BinaryBody represents one direction (Forward or Reverse) of a `GIT binary
// patch` payload.
type BinaryBody struct {
	// Kind is BinaryKindLiteral or BinaryKindDelta.
	Kind BinaryKind
	// DeclaredSize is <n> in `literal <n>` (target byte count) or `delta <n>`
	// (uncompressed delta-program byte count).
	DeclaredSize uint64
	// Data holds the uncompressed target bytes (when Kind == BinaryKindLiteral)
	// or the uncompressed pack-delta program bytes (when Kind == BinaryKindDelta).
	Data []byte
	// DeltaBaseSize and DeltaResultSize hold the decoded pack-delta base and result
	// varints when Kind == BinaryKindDelta.
	DeltaBaseSize   uint64
	DeltaResultSize uint64
	// PreservedCompressed retains the original compressed stream bytes so unchanged
	// parsed wire data renders without recompressing.
	PreservedCompressed []byte
	// PreservedLines retains the original base85 lines when parsed from wire.
	PreservedLines []string
}

// BinaryPatch holds both directions of a `GIT binary patch` section.
type BinaryPatch struct {
	Forward BinaryBody
	Reverse BinaryBody
}

func buildOneBinaryBody(base, target []byte, level int) (BinaryBody, error) {
	if err := ValidateCompressionLevel(level); err != nil {
		return BinaryBody{}, err
	}
	litCompressed, err := zlibstream.Deflate(target, level)
	if err != nil {
		return BinaryBody{}, err
	}
	if len(base) > 0 && len(target) > 0 {
		deltaProg := delta.Diff(base, target, len(litCompressed))
		if len(deltaProg) > 0 {
			deltaCompressed, dErr := zlibstream.Deflate(deltaProg, level)
			if dErr != nil {
				return BinaryBody{}, dErr
			}
			if len(deltaCompressed) < len(litCompressed) {
				baseSz, resSz, _, _ := delta.InspectSizes(deltaProg, 0)
				return BinaryBody{
					Kind:                BinaryKindDelta,
					DeclaredSize:        uint64(len(deltaProg)),
					Data:                deltaProg,
					DeltaBaseSize:       baseSz,
					DeltaResultSize:     resSz,
					PreservedCompressed: deltaCompressed,
				}, nil
			}
		}
	}
	return BinaryBody{
		Kind:                BinaryKindLiteral,
		DeclaredSize:        uint64(len(target)),
		Data:                bytes.Clone(target),
		PreservedCompressed: litCompressed,
	}, nil
}

// BuildBinaryPatch constructs a forward (old -> new) and reverse (new -> old)
// BinaryPatch by choosing the smaller compressed delta or literal payload in
// each direction at compression level.
func BuildBinaryPatch(oldBytes, newBytes []byte, level int) (BinaryPatch, error) {
	if err := ValidateCompressionLevel(level); err != nil {
		return BinaryPatch{}, err
	}
	fwd, err := buildOneBinaryBody(oldBytes, newBytes, level)
	if err != nil {
		return BinaryPatch{}, err
	}
	rev, err := buildOneBinaryBody(newBytes, oldBytes, level)
	if err != nil {
		return BinaryPatch{}, err
	}
	return BinaryPatch{Forward: fwd, Reverse: rev}, nil
}

func formatOneBinaryBody(sb *strings.Builder, body BinaryBody, level int, preserveWire bool) error {
	switch body.Kind {
	case BinaryKindLiteral, BinaryKindDelta:
	default:
		return &InvalidPatchOptionsError{
			Option: "BinaryBody.Kind",
			Role:   "binary_render",
			Value:  string(body.Kind),
			Reason: "binary body kind must be 'literal' or 'delta'",
		}
	}
	sb.WriteString(string(body.Kind))
	sb.WriteByte(' ')
	sb.WriteString(strconv.FormatUint(body.DeclaredSize, 10))
	sb.WriteByte('\n')

	if preserveWire && len(body.PreservedLines) > 0 {
		for _, l := range body.PreservedLines {
			sb.WriteString(l)
			sb.WriteByte('\n')
		}
		sb.WriteByte('\n')
		return nil
	}

	compressed := body.PreservedCompressed
	if !preserveWire || len(compressed) == 0 {
		if err := ValidateCompressionLevel(level); err != nil {
			return err
		}
		var err error
		compressed, err = zlibstream.Deflate(body.Data, level)
		if err != nil {
			return err
		}
	}
	sb.WriteString(base85.FormatLines(compressed))
	sb.WriteByte('\n')
	return nil
}

// FormatBinaryPatch formats bp as `GIT binary patch\n` followed by its forward
// and reverse bodies.
func FormatBinaryPatch(bp BinaryPatch, level int, preserveWire bool) (string, error) {
	if !preserveWire {
		if err := ValidateCompressionLevel(level); err != nil {
			return "", err
		}
	}
	var sb strings.Builder
	sb.WriteString("GIT binary patch\n")
	if err := formatOneBinaryBody(&sb, bp.Forward, level, preserveWire); err != nil {
		return "", err
	}
	if err := formatOneBinaryBody(&sb, bp.Reverse, level, preserveWire); err != nil {
		return "", err
	}
	return sb.String(), nil
}

// DecodeBinaryBody parses and validates one `literal <n>` or `delta <n>` body
// from its header line and base85 payload lines.
func DecodeBinaryBody(headerLine string, b85Lines []string, offset int) (BinaryBody, error) {
	var kind BinaryKind
	var sizeStr string
	switch {
	case strings.HasPrefix(headerLine, "literal "):
		kind = BinaryKindLiteral
		sizeStr = strings.TrimPrefix(headerLine, "literal ")
	case strings.HasPrefix(headerLine, "delta "):
		kind = BinaryKindDelta
		sizeStr = strings.TrimPrefix(headerLine, "delta ")
	default:
		return BinaryBody{}, &MalformedPatchError{
			Offset:  offset,
			Section: "binary_body",
			Reason:  fmt.Sprintf("expected 'literal <n>' or 'delta <n>', got %q", headerLine),
		}
	}
	if sizeStr == "" {
		return BinaryBody{}, &MalformedPatchError{
			Offset:  offset,
			Section: "binary_body",
			Reason:  "missing binary body length",
		}
	}
	for i := 0; i < len(sizeStr); i++ {
		if sizeStr[i] < '0' || sizeStr[i] > '9' {
			return BinaryBody{}, &MalformedPatchError{
				Offset:  offset,
				Section: "binary_body",
				Reason:  fmt.Sprintf("non-numeric binary body length %q", sizeStr),
			}
		}
	}
	declaredSize, err := strconv.ParseUint(sizeStr, 10, 64)
	if err != nil {
		return BinaryBody{}, &MalformedPatchError{
			Offset:  offset,
			Section: "binary_body",
			Reason:  fmt.Sprintf("binary body length %q out of range", sizeStr),
			Cause:   err,
		}
	}

	compressed, err := base85.ParseLines(b85Lines)
	if err != nil {
		return BinaryBody{}, &MalformedPatchError{
			Offset:  offset,
			Section: "binary_body",
			Reason:  fmt.Sprintf("invalid base85 data: %v", err),
			Cause:   err,
		}
	}
	inflated, err := zlibstream.InflateBytesExact(compressed, declaredSize)
	if err != nil {
		return BinaryBody{}, &MalformedPatchError{
			Offset:  offset,
			Section: "binary_body",
			Reason:  fmt.Sprintf("invalid zlib binary payload: %v", err),
			Cause:   err,
		}
	}

	body := BinaryBody{
		Kind:                kind,
		DeclaredSize:        declaredSize,
		Data:                inflated,
		PreservedCompressed: compressed,
		PreservedLines:      append([]string(nil), b85Lines...),
	}
	if kind == BinaryKindDelta {
		baseSz, resSz, dErr := delta.ValidateWithoutBase(inflated, uint64(offset))
		if dErr != nil {
			errOff := offset
			reason := dErr.Error()
			var invErr *delta.InvalidError
			if errors.As(dErr, &invErr) {
				errOff = int(invErr.Offset)
				reason = invErr.Reason
			}
			return BinaryBody{}, &MalformedPatchError{
				Offset:  errOff,
				Section: "binary_delta",
				Reason:  reason,
				Cause:   dErr,
			}
		}
		body.DeltaBaseSize = baseSz
		body.DeltaResultSize = resSz
	}
	return body, nil
}

// ApplyBinaryBody applies a parsed or constructed BinaryBody (literal or delta)
// to base and returns the resulting target bytes.
func ApplyBinaryBody(base []byte, body BinaryBody) ([]byte, error) {
	switch body.Kind {
	case BinaryKindLiteral:
		return bytes.Clone(body.Data), nil
	case BinaryKindDelta:
		return delta.Apply(base, body.Data, 0, body.DeltaResultSize)
	default:
		return nil, &InvalidPatchOptionsError{
			Option: "BinaryBody.Kind",
			Role:   "binary_apply",
			Value:  string(body.Kind),
			Reason: "binary body kind must be 'literal' or 'delta'",
		}
	}
}
