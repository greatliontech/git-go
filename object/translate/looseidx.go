package translate

import (
	"bytes"
	"encoding/hex"

	"github.com/greatliontech/git-go/object"
)

// LooseObjectIdxHeader is the exact header line beginning a Git loose-object-idx file.
const LooseObjectIdxHeader = "# loose-object-idx\n"

// ParseLooseObjectIdx parses a Git loose-object-idx file and returns validated,
// sorted, deduplicated non-null pairs.
func ParseLooseObjectIdx(data []byte, storageFormat, compatFormat object.Format, tablePath string) ([]Pair, error) {
	if err := validateTableFormats(storageFormat, compatFormat); err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, []byte(LooseObjectIdxHeader)) {
		return nil, &object.CorruptError{Location: tablePath, Detail: "missing exact # loose-object-idx header line"}
	}
	sHex, kHex := storageFormat.HexSize(), compatFormat.HexSize()
	body := data[len(LooseObjectIdxHeader):]
	lineWidth := sHex + 1 + kHex + 1
	var rawPairs []Pair
	if est := len(body) / lineWidth; est > 0 {
		rawPairs = make([]Pair, 0, est)
	}
	for rest := body; len(rest) > 0; {
		line, after, _ := bytes.Cut(rest, []byte{'\n'})
		rest = after
		if len(line) != sHex+1+kHex || line[sHex] != ' ' {
			return nil, &object.CorruptError{Location: tablePath, Detail: "malformed loose-object-idx record width or delimiter"}
		}
		sID, sErr := object.ParseIDBytes(storageFormat, line[:sHex])
		kID, kErr := object.ParseIDBytes(compatFormat, line[sHex+1:])
		if sErr != nil || kErr != nil {
			return nil, &object.CorruptError{Location: tablePath, Detail: "invalid hexadecimal digest in loose-object-idx record"}
		}
		if sID.IsNull() != kID.IsNull() {
			return nil, &object.CorruptError{Location: tablePath, Detail: "loose-object-idx record contains only one null id"}
		}
		if !sID.IsNull() {
			rawPairs = append(rawPairs, Pair{StorageID: sID, CompatID: kID})
		}
	}
	return ValidatePairs(storageFormat, compatFormat, rawPairs, tablePath)
}

func encodeHexPairLine(dst []byte, p Pair) int {
	var rawBuf [32]byte
	sRaw := p.StorageID.AppendRawBytes(rawBuf[:0])
	n := hex.Encode(dst, sRaw)
	dst[n] = ' '
	n++
	cRaw := p.CompatID.AppendRawBytes(rawBuf[:0])
	n += hex.Encode(dst[n:], cRaw)
	dst[n] = '\n'
	return n + 1
}

// FormatLooseObjectIdx encodes pairs into canonical Git loose-object-idx wire format.
func FormatLooseObjectIdx(storageFormat, compatFormat object.Format, pairs []Pair) ([]byte, error) {
	sorted, err := ValidatePairs(storageFormat, compatFormat, pairs, "")
	if err != nil {
		return nil, err
	}
	lineWidth := storageFormat.HexSize() + 1 + compatFormat.HexSize() + 1
	out := make([]byte, len(LooseObjectIdxHeader)+len(sorted)*lineWidth)
	pos := copy(out, LooseObjectIdxHeader)
	for _, p := range sorted {
		pos += encodeHexPairLine(out[pos:], p)
	}
	return out, nil
}

// FormatLooseObjectIdxAppendLine validates p for storageFormat and compatFormat
// and encodes a single loose-object-idx record line terminated by LF.
func FormatLooseObjectIdxAppendLine(storageFormat, compatFormat object.Format, p Pair) ([]byte, error) {
	if _, err := ValidatePairs(storageFormat, compatFormat, []Pair{p}, ""); err != nil {
		return nil, err
	}
	lineWidth := storageFormat.HexSize() + 1 + compatFormat.HexSize() + 1
	out := make([]byte, lineWidth)
	encodeHexPairLine(out, p)
	return out, nil
}
