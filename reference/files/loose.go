// Package files implements Git's byte codecs, packed-refs merge state machine,
// control-path predicates, and physical inspection contracts for loose
// references, packed-refs, and transfer recovery temporaries, operating purely
// on in-memory bytes and snapshots.
//
// [MergePackedRefs] treats an existing [PackedRecord] without a "^" peel line
// as verified non-peelable only when [PackedRecord.PeeledID] is set or
// [PackedTraits.FullyPeeled] is true. Because packed-refs headers do not record
// which namespace pattern produced a legacy "peeled" trait, an unpeeled record
// in a non-fully-peeled file cannot be assumed verified when a caller supplies
// a custom [PackedMergeInput.PeelTraitMatch] predicate without an object peeler.
package files

import (
	"bytes"
	"context"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ParsedLoose holds the lexically extracted representation of a loose reference payload.
type ParsedLoose struct {
	IsSymbolic         bool
	DirectID           object.ID
	DirectSuffix       []byte
	SymTarget          string
	SymTrimmedTrailing int
	SymLastByte        byte
}

// FormatLoose encodes val as a loose reference file payload ("<id>\n" or "ref: <target>\n").
func FormatLoose(format object.Format, val reference.Value) ([]byte, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	switch {
	case val.IsDirect():
		id := val.TargetID()
		if !id.IsSet() || id.IsNull() || id.Format() != format {
			return nil, &reference.InvalidNewValueError{Value: val, Reason: "direct loose value requires non-null same-format ID"}
		}
		out := make([]byte, 0, format.HexSize()+1)
		out = append(out, id.String()...)
		out = append(out, '\n')
		return out, nil
	case val.IsSymbolic():
		target := val.Target().String()
		if _, err := reference.NewName(target); err != nil {
			return nil, &reference.InvalidNewValueError{Value: val, Reason: "symbolic loose target fails wire framing"}
		}
		out := make([]byte, 0, 5+len(target)+1)
		out = append(out, "ref: "...)
		out = append(out, target...)
		out = append(out, '\n')
		return out, nil
	default:
		return nil, &reference.InvalidNewValueError{Value: val, Reason: "unset reference value"}
	}
}

// ParseLooseLexical lexically extracts a loose direct or symbolic payload
// without rejecting null IDs or non-default symbolic targets.
func ParseLooseLexical(format object.Format, data []byte) (ParsedLoose, bool) {
	if !format.Valid() || len(data) == 0 {
		return ParsedLoose{}, false
	}
	if bytes.HasPrefix(data, []byte("ref:")) {
		rest := data[4:]
		start := 0
		for start < len(rest) && IsLooseSpace(rest[start]) {
			start++
		}
		after := rest[start:]
		if len(after) == 0 {
			return ParsedLoose{}, false
		}
		end := len(after)
		for end > 0 && IsLooseSpace(after[end-1]) {
			end--
		}
		target := after[:end]
		if len(target) == 0 {
			return ParsedLoose{}, false
		}
		return ParsedLoose{
			IsSymbolic:         true,
			SymTarget:          string(target),
			SymTrimmedTrailing: len(after) - end,
			SymLastByte:        data[len(data)-1],
		}, true
	}

	hexLen := format.HexSize()
	if len(data) < hexLen {
		return ParsedLoose{}, false
	}
	id, err := object.ParseIDBytes(format, data[:hexLen])
	if err != nil {
		return ParsedLoose{}, false
	}
	suffix := data[hexLen:]
	if len(suffix) > 0 && !IsLooseSpace(suffix[0]) {
		return ParsedLoose{}, false
	}
	return ParsedLoose{
		IsSymbolic:   false,
		DirectID:     id,
		DirectSuffix: bytes.Clone(suffix),
	}, true
}

// ParseLoose decodes a loose reference payload under v (or wire-framing
// admission when v is nil), returning *reference.CorruptError on malformed bytes,
// null direct IDs, or inadmissible symbolic targets.
func ParseLoose(ctx context.Context, format object.Format, refName string, data []byte, v reference.Validator) (reference.Value, error) {
	parsed, ok := ParseLooseLexical(format, data)
	if !ok {
		return reference.Value{}, &reference.CorruptError{Location: refName, Detail: "malformed loose reference payload"}
	}
	if !parsed.IsSymbolic {
		if parsed.DirectID.IsNull() {
			return reference.Value{}, &reference.CorruptError{Location: refName, Detail: "loose direct reference has null ID"}
		}
		val, err := reference.NewDirect(parsed.DirectID)
		if err != nil {
			return reference.Value{}, &reference.CorruptError{Location: refName, Detail: err.Error()}
		}
		return val, nil
	}

	if err := reference.ValidateStoredSymbolicTarget(ctx, reference.RawName(refName), parsed.SymTarget, v); err != nil {
		return reference.Value{}, err
	}
	val, err := reference.NewSymbolic(reference.RawName(parsed.SymTarget))
	if err != nil {
		return reference.Value{}, &reference.CorruptError{Location: refName, Detail: err.Error()}
	}
	return val, nil
}

// IsLooseSpace reports whether b is ASCII whitespace recognized by Git's loose
// reference and packed-refs lexical parsers (' ', '\t', '\n', or '\r').
func IsLooseSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
