package static

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
)

const streamReadChunkBytes = 32 * 1024

// DecodeBounds specifies finite byte, line, and record limits for static
// advertisement decoding ([DecodeInfoPacks], [DecodeInfoRefs], [Open]).
// Zero limits admit empty inputs only; negative limits fail with
// [*InvalidOptionsError].
type DecodeBounds struct {
	MaxBytes   int64
	MaxLines   int
	MaxRecords int
}

// DefaultDecodeBounds returns explicit default limits for static advertisement
// decoding (8 MiB, 131,072 lines, 65,536 records).
func DefaultDecodeBounds() DecodeBounds {
	return DecodeBounds{
		MaxBytes:   8 << 20,
		MaxLines:   131072,
		MaxRecords: 65536,
	}
}

func validateDecodeBounds(bounds DecodeBounds) error {
	if bounds.MaxBytes < 0 {
		return &InvalidOptionsError{
			Field:  "Bounds.MaxBytes",
			Value:  strconv.FormatInt(bounds.MaxBytes, 10),
			Reason: "must be non-negative",
		}
	}
	if bounds.MaxLines < 0 {
		return &InvalidOptionsError{
			Field:  "Bounds.MaxLines",
			Value:  strconv.Itoa(bounds.MaxLines),
			Reason: "must be non-negative",
		}
	}
	if bounds.MaxRecords < 0 {
		return &InvalidOptionsError{
			Field:  "Bounds.MaxRecords",
			Value:  strconv.Itoa(bounds.MaxRecords),
			Reason: "must be non-negative",
		}
	}
	return nil
}

func readBounded(ctx context.Context, r io.Reader, file string, maxBytes int64) ([]byte, error) {
	var out bytes.Buffer
	chunkSize := int64(streamReadChunkBytes)
	if maxBytes >= 0 && maxBytes+1 < chunkSize {
		chunkSize = maxBytes + 1
	}
	buf := make([]byte, max(1, int(chunkSize)))
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		want := len(buf)
		rem := (maxBytes - total) + 1
		if rem > 0 && int64(want) > rem {
			want = int(rem)
		}
		n, rErr := r.Read(buf[:want])
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				return nil, &CorruptError{
					File:   file,
					Offset: maxBytes,
					Field:  "MaxBytes",
					Reason: fmt.Sprintf("advertisement exceeds MaxBytes (%d)", maxBytes),
				}
			}
			_, _ = out.Write(buf[:n])
		}
		if rErr == io.EOF {
			return out.Bytes(), nil
		}
		if rErr != nil {
			return nil, rErr
		}
	}
}

// DecodeInfoPacks decodes a remote `objects/info/packs` advertisement under
// format and bounds, accepting `P pack-<hex>.pack LF` records (including an
// unterminated final complete record) and blank lines in either hex case,
// normalizing pack names to lowercase, retaining first-seen distinct pack
// names, and ignoring unrecognized lines as Git's HTTP reader does.
func DecodeInfoPacks(ctx context.Context, format object.Format, r io.Reader, bounds DecodeBounds) ([]string, error) {
	if ctx == nil {
		panic("static: nil context.Context in DecodeInfoPacks is misuse")
	}
	if r == nil {
		panic("static: nil io.Reader in DecodeInfoPacks is misuse")
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if err := validateDecodeBounds(bounds); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, err := readBounded(ctx, r, "objects/info/packs", bounds.MaxBytes)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}

	const prefix = "P pack-"
	const suffix = ".pack"
	wantLineLen := len(prefix) + format.HexSize() + len(suffix)

	var (
		out         []string
		seen        = make(map[string]struct{})
		lineCount   int
		recordCount int
	)

	for pos := 0; pos < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lineOffset := int64(pos)
		lineCount++
		if lineCount > bounds.MaxLines {
			return nil, &CorruptError{
				File:   "objects/info/packs",
				Offset: lineOffset,
				Field:  "MaxLines",
				Reason: fmt.Sprintf("advertisement exceeds MaxLines (%d)", bounds.MaxLines),
			}
		}

		var line []byte
		if nlRel := bytes.IndexByte(data[pos:], '\n'); nlRel >= 0 {
			line = data[pos : pos+nlRel]
			pos += nlRel + 1
		} else {
			line = data[pos:]
			pos = len(data)
		}

		if len(line) == 0 {
			continue
		}
		if len(line) != wantLineLen ||
			!bytes.HasPrefix(line, []byte(prefix)) ||
			!bytes.HasSuffix(line, []byte(suffix)) ||
			bytes.IndexByte(line, 0) >= 0 {
			continue
		}
		hexPart := line[len(prefix) : len(line)-len(suffix)]
		id, err := object.ParseIDBytes(format, hexPart)
		if err != nil || id.IsNull() {
			continue
		}

		recordCount++
		if recordCount > bounds.MaxRecords {
			return nil, &CorruptError{
				File:   "objects/info/packs",
				Offset: lineOffset,
				Field:  "MaxRecords",
				Reason: fmt.Sprintf("advertisement exceeds MaxRecords (%d)", bounds.MaxRecords),
			}
		}

		norm := "pack-" + id.String() + suffix
		if _, exists := seen[norm]; !exists {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}

	return out, nil
}

// ParseLocalInfoPacks parses an existing local `objects/info/packs` file for
// server-info maintenance, returning normalized pack basenames in last-seen
// order and whether existing order preservation is permitted (false when legacy
// D or T lines appear).
func ParseLocalInfoPacks(data []byte) (packNames []string, preserveOrder bool) {
	preserveOrder = true
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if strings.HasPrefix(line, "D") || strings.HasPrefix(line, "T") {
			preserveOrder = false
		} else if strings.HasPrefix(line, "P ") {
			trimmed := strings.ReplaceAll(strings.TrimSpace(line[2:]), "\\", "/")
			if name := path.Base(trimmed); name != "" && name != "." && name != "/" {
				packNames = append(slices.DeleteFunc(packNames, func(e string) bool { return e == name }), name)
			}
		}
	}
	return packNames, preserveOrder
}

// OrderInfoPacks orders listedPackNames for local `objects/info/packs`
// generation, preserving existing order from oldData when oldExists is true
// and [ParseLocalInfoPacks] permits order preservation, and appending any newly
// listed packs in lexicographical order.
func OrderInfoPacks(oldData []byte, oldExists bool, listedPackNames []string) []string {
	listedSet := make(map[string]bool, len(listedPackNames))
	lexical := slices.Clone(listedPackNames)
	slices.Sort(lexical)
	for _, name := range lexical {
		listedSet[name] = true
	}
	if !oldExists {
		return lexical
	}
	oldNames, preserve := ParseLocalInfoPacks(oldData)
	if !preserve {
		return lexical
	}
	var ordered []string
	inOrdered := make(map[string]bool, len(lexical))
	for _, list := range [][]string{oldNames, lexical} {
		for _, name := range list {
			if listedSet[name] && !inOrdered[name] {
				inOrdered[name], ordered = true, append(ordered, name)
			}
		}
	}
	return ordered
}

// FormatInfoPacks encodes orderedPackNames as an `objects/info/packs` file with
// a trailing blank line.
func FormatInfoPacks(orderedPackNames []string) []byte {
	var buf bytes.Buffer
	for _, name := range orderedPackNames {
		buf.WriteString("P " + name + "\n")
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}
