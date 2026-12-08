package dirc

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
)

// EncodeResolveUndo serializes entries into the `REUC` extension payload wire
// format in sorted path order.
func EncodeResolveUndo(entries []index.ResolveUndoEntry, format object.Format) ([]byte, error) {
	if !format.Valid() {
		return nil, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for REUC encoding", Err: &object.InvalidIDError{Format: format}}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b index.ResolveUndoEntry) int {
		return strings.Compare(a.Path, b.Path)
	})
	var buf bytes.Buffer
	for _, e := range sorted {
		if err := index.ValidateResolveUndoEntry(e, format, nil); err != nil {
			return nil, err
		}
		buf.WriteString(e.Path)
		buf.WriteByte(0)
		for i := range 3 {
			buf.WriteString(strconv.FormatUint(uint64(e.Stages[i].Mode), 8))
			buf.WriteByte(0)
		}
		var rawBuf [object.SHA256RawSize]byte
		for i := range 3 {
			if e.Stages[i].Mode == 0 {
				continue
			}
			buf.Write(e.Stages[i].ID.AppendRawBytes(rawBuf[:0]))
		}
	}
	return buf.Bytes(), nil
}

// DecodeResolveUndo parses a `REUC` extension payload into sorted
// [index.ResolveUndoEntry] records.
func DecodeResolveUndo(data []byte, format object.Format) ([]index.ResolveUndoEntry, error) {
	if !format.Valid() {
		return nil, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for REUC decoding", Err: &object.InvalidIDError{Format: format}}
	}
	rawSz := format.RawSize()
	var byPath []index.ResolveUndoEntry
	offset := int64(0)

	for len(data) > 0 {
		recOffset := offset
		nulIdx := bytes.IndexByte(data, 0)
		if nulIdx <= 0 || len(data) <= nulIdx+1 {
			return nil, &index.CorruptError{
				Offset: recOffset,
				Reason: "truncated or empty path in REUC extension",
			}
		}
		path := string(data[:nulIdx])
		if err := index.ValidateEntryPath(path, false); err != nil {
			return nil, &index.CorruptError{
				Offset: recOffset,
				Reason: fmt.Sprintf("invalid path %q in REUC extension", path),
				Err:    err,
			}
		}
		data = data[nulIdx+1:]
		offset += int64(nulIdx + 1)

		var entry index.ResolveUndoEntry
		entry.Path = path
		hasNonZeroMode := false

		for i := range 3 {
			modeEnd := bytes.IndexByte(data, 0)
			if modeEnd <= 0 || len(data) <= modeEnd+1 {
				return nil, &index.CorruptError{
					Offset: offset,
					Reason: fmt.Sprintf("truncated octal mode for stage %d in REUC extension", i+1),
				}
			}
			modeStr := string(data[:modeEnd])
			for j := 0; j < len(modeStr); j++ {
				if modeStr[j] < '0' || modeStr[j] > '7' {
					return nil, &index.CorruptError{
						Offset: offset,
						Reason: fmt.Sprintf("invalid octal mode %q in REUC extension", modeStr),
					}
				}
			}
			parsed, err := strconv.ParseUint(modeStr, 8, 32)
			if err != nil {
				return nil, &index.CorruptError{
					Offset: offset,
					Reason: fmt.Sprintf("invalid octal mode %q in REUC extension", modeStr),
					Err:    err,
				}
			}
			mode := object.Mode(parsed)
			if mode != 0 {
				if err := index.ValidateEntryMode(mode, false); err != nil {
					return nil, &index.CorruptError{
						Offset: offset,
						Reason: fmt.Sprintf("unsupported mode %06o in REUC extension", uint32(mode)),
						Err:    err,
					}
				}
				hasNonZeroMode = true
			}
			entry.Stages[i].Mode = mode
			data = data[modeEnd+1:]
			offset += int64(modeEnd + 1)
		}

		if !hasNonZeroMode {
			return nil, &index.CorruptError{
				Offset: recOffset,
				Reason: "REUC entry has all-zero stage modes",
			}
		}

		for i := range 3 {
			if entry.Stages[i].Mode == 0 {
				continue
			}
			if len(data) < rawSz {
				return nil, &index.CorruptError{
					Offset: offset,
					Reason: fmt.Sprintf("truncated object ID for stage %d in REUC extension", i+1),
				}
			}
			id, err := object.IDFromRawBytes(format, data[:rawSz])
			if err != nil || id.IsAbsent() {
				return nil, &index.CorruptError{
					Offset: offset,
					Reason: fmt.Sprintf("invalid or zero object ID for stage %d in REUC extension", i+1),
					Err:    err,
				}
			}
			entry.Stages[i].ID = id
			data = data[rawSz:]
			offset += int64(rawSz)
		}

		pos, found := slices.BinarySearchFunc(byPath, entry.Path, func(e index.ResolveUndoEntry, target string) int {
			return strings.Compare(e.Path, target)
		})
		if found {
			// Later records for the same path overwrite earlier ones.
			for i := range 3 {
				if entry.Stages[i].Mode != 0 {
					byPath[pos].Stages[i] = entry.Stages[i]
				} else {
					byPath[pos].Stages[i] = index.ResolveUndoStage{}
				}
			}
		} else {
			byPath = slices.Insert(byPath, pos, entry)
		}
	}
	return byPath, nil
}
