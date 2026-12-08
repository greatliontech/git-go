package dirc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/object"
)

// ExtensionSignature is the big-endian 4-byte ASCII tag identifying an index
// extension record.
type ExtensionSignature uint32

// Built-in index extension signatures.
const (
	SigTree                  ExtensionSignature = 'T'<<24 | 'R'<<16 | 'E'<<8 | 'E'
	SigResolveUndo           ExtensionSignature = 'R'<<24 | 'E'<<16 | 'U'<<8 | 'C'
	SigLink                  ExtensionSignature = 'l'<<24 | 'i'<<16 | 'n'<<8 | 'k'
	SigSparseDirs            ExtensionSignature = 's'<<24 | 'd'<<16 | 'i'<<8 | 'r'
	SigUntracked             ExtensionSignature = 'U'<<24 | 'N'<<16 | 'T'<<8 | 'R'
	SigFSMonitor             ExtensionSignature = 'F'<<24 | 'S'<<16 | 'M'<<8 | 'N'
	SigEndOfIndexEntries     ExtensionSignature = 'E'<<24 | 'O'<<16 | 'I'<<8 | 'E'
	SigIndexEntryOffsetTable ExtensionSignature = 'I'<<24 | 'E'<<16 | 'O'<<8 | 'T'
)

// ExtensionSignatureFromBytes converts a 4-byte wire tag into an [ExtensionSignature].
func ExtensionSignatureFromBytes(b [4]byte) ExtensionSignature {
	return ExtensionSignature(binary.BigEndian.Uint32(b[:]))
}

// ParseExtensionSignature parses a 4-byte string tag into an [ExtensionSignature].
func ParseExtensionSignature(s string) (ExtensionSignature, bool) {
	if len(s) != 4 {
		return 0, false
	}
	return ExtensionSignature(uint32(s[0])<<24 | uint32(s[1])<<16 | uint32(s[2])<<8 | uint32(s[3])), true
}

// Bytes returns the 4-byte big-endian wire encoding of sig.
func (sig ExtensionSignature) Bytes() [4]byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(sig))
	return b
}

// IsOptional reports whether sig begins with an uppercase ASCII letter 'A'..'Z'.
func (sig ExtensionSignature) IsOptional() bool {
	b0 := byte(sig >> 24)
	return b0 >= 'A' && b0 <= 'Z'
}

// String returns the 4-byte signature as a string.
func (sig ExtensionSignature) String() string {
	b := sig.Bytes()
	return string(b[:])
}

// Extension is an open capability interface for index extension records.
type Extension interface {
	Signature() ExtensionSignature
	EncodeExtension(format object.Format) ([]byte, error)
}

// ExtensionDecoder decodes an index extension payload.
type ExtensionDecoder interface {
	DecodeExtension(sig ExtensionSignature, data []byte, format object.Format) (Extension, error)
}

// ExtensionDecoderFunc adapts a function to [ExtensionDecoder].
type ExtensionDecoderFunc func(sig ExtensionSignature, data []byte, format object.Format) (Extension, error)

// DecodeExtension calls f(sig, data, format), or returns a [RawExtension]
// containing a copy of data when f is nil.
func (f ExtensionDecoderFunc) DecodeExtension(sig ExtensionSignature, data []byte, format object.Format) (Extension, error) {
	if f == nil {
		return RawExtension{Sig: sig, Payload: bytes.Clone(data)}, nil
	}
	return f(sig, data, format)
}

// RawExtensionDecoder returns an [ExtensionDecoder] that retains any custom
// 4-byte extension verbatim as a [RawExtension].
func RawExtensionDecoder() ExtensionDecoder {
	return ExtensionDecoderFunc(func(sig ExtensionSignature, data []byte, _ object.Format) (Extension, error) {
		return RawExtension{Sig: sig, Payload: bytes.Clone(data)}, nil
	})
}

// RawExtension holds an uninterpreted extension payload for custom or retained
// optional extensions.
type RawExtension struct {
	Sig     ExtensionSignature
	Payload []byte
}

// Signature returns r.Sig.
func (r RawExtension) Signature() ExtensionSignature {
	return r.Sig
}

// EncodeExtension returns a defensive copy of r.Payload.
func (r RawExtension) EncodeExtension(_ object.Format) ([]byte, error) {
	out := make([]byte, len(r.Payload))
	copy(out, r.Payload)
	return out, nil
}

// SparseDirExtension represents the `sdir` required marker extension indicating
// that the index contains unexpanded sparse directory entries (`040000` with
// `SkipWorktree` and a trailing `/`).
type SparseDirExtension struct{}

// Signature returns [SigSparseDirs] (`"sdir"`).
func (SparseDirExtension) Signature() ExtensionSignature {
	return SigSparseDirs
}

// EncodeExtension encodes the empty `sdir` marker payload.
func (SparseDirExtension) EncodeExtension(_ object.Format) ([]byte, error) {
	return nil, nil
}

// DecodeSparseDirExtension decodes an `sdir` extension payload, rejecting any
// non-empty payload.
func DecodeSparseDirExtension(data []byte, extOffset int64) (SparseDirExtension, error) {
	if len(data) != 0 {
		return SparseDirExtension{}, &index.CorruptError{
			Offset: extOffset,
			Reason: fmt.Sprintf("non-empty sdir extension payload (%d bytes)", len(data)),
		}
	}
	return SparseDirExtension{}, nil
}

func isZeroID(id object.ID) bool {
	return !id.IsSet() || id.IsAbsent()
}

func decodeIndexVarint(data []byte, offset *int) (uint64, error) {
	if offset == nil || *offset < 0 || *offset >= len(data) {
		start := 0
		if offset != nil && *offset > 0 {
			start = *offset
		}
		return 0, &index.CorruptError{
			Offset: int64(start),
			Reason: "truncated varint",
		}
	}
	start := *offset
	val, n, err := varint.Decode(data[start:])
	if err != nil {
		return 0, &index.CorruptError{
			Offset: int64(start),
			Reason: err.Error(),
		}
	}
	*offset = start + n
	return val, nil
}

// IndexEntryOffset describes one block in an `IEOT` extension.
type IndexEntryOffset struct {
	Offset uint32
	Count  uint32
}

// IndexEntryOffsetTableExtension represents the `IEOT` derived extension.
type IndexEntryOffsetTableExtension struct {
	Version uint32
	Entries []IndexEntryOffset
}

// Signature returns [SigIndexEntryOffsetTable] (`"IEOT"`).
func (IndexEntryOffsetTableExtension) Signature() ExtensionSignature {
	return SigIndexEntryOffsetTable
}

// EncodeExtension encodes the `IEOT` extension payload.
func (ext IndexEntryOffsetTableExtension) EncodeExtension(_ object.Format) ([]byte, error) {
	version := ext.Version
	if version == 0 {
		version = 1
	}
	if version != 1 {
		return nil, &index.InvalidEntryError{Reason: fmt.Sprintf("unsupported IEOT version %d", version)}
	}
	out := make([]byte, 4+8*len(ext.Entries))
	binary.BigEndian.PutUint32(out[0:4], version)
	for i, e := range ext.Entries {
		off := 4 + i*8
		binary.BigEndian.PutUint32(out[off:off+4], e.Offset)
		binary.BigEndian.PutUint32(out[off+4:off+8], e.Count)
	}
	return out, nil
}

// DecodeIndexEntryOffsetTable decodes an `IEOT` extension payload.
func DecodeIndexEntryOffsetTable(data []byte, extOffset int64) (IndexEntryOffsetTableExtension, error) {
	if len(data) < 12 || (len(data)-4)%8 != 0 {
		return IndexEntryOffsetTableExtension{}, &index.CorruptError{
			Offset: extOffset,
			Reason: fmt.Sprintf("invalid IEOT payload length %d", len(data)),
		}
	}
	version := binary.BigEndian.Uint32(data[0:4])
	if version != 1 {
		return IndexEntryOffsetTableExtension{}, &index.CorruptError{
			Offset: extOffset,
			Reason: fmt.Sprintf("unsupported IEOT version %d", version),
		}
	}
	count := (len(data) - 4) / 8
	entries := make([]IndexEntryOffset, count)
	for i := range count {
		off := 4 + i*8
		entries[i] = IndexEntryOffset{
			Offset: binary.BigEndian.Uint32(data[off : off+4]),
			Count:  binary.BigEndian.Uint32(data[off+4 : off+8]),
		}
	}
	return IndexEntryOffsetTableExtension{
		Version: version,
		Entries: entries,
	}, nil
}

// EndOfIndexEntryExtension represents the `EOIE` derived extension.
type EndOfIndexEntryExtension struct {
	Offset uint32
	Digest object.ID
}

// Signature returns [SigEndOfIndexEntries] (`"EOIE"`).
func (EndOfIndexEntryExtension) Signature() ExtensionSignature {
	return SigEndOfIndexEntries
}

// EncodeExtension encodes the `EOIE` extension payload.
func (ext EndOfIndexEntryExtension) EncodeExtension(format object.Format) ([]byte, error) {
	if !format.Valid() {
		return nil, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for EOIE encoding", Err: &object.InvalidIDError{Format: format}}
	}
	if !isZeroID(ext.Digest) && ext.Digest.Format() != format {
		return nil, &index.InvalidEntryError{Reason: "EOIE digest format mismatch"}
	}
	raw := ext.Digest.RawBytes()
	if len(raw) == 0 {
		raw = make([]byte, format.RawSize())
	}
	out := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(out[0:4], ext.Offset)
	copy(out[4:], raw)
	return out, nil
}

// DecodeEndOfIndexEntries decodes an `EOIE` extension payload.
func DecodeEndOfIndexEntries(data []byte, format object.Format, extOffset int64) (EndOfIndexEntryExtension, error) {
	if !format.Valid() {
		return EndOfIndexEntryExtension{}, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for EOIE decoding", Err: &object.InvalidIDError{Format: format}}
	}
	rawLen := format.RawSize()
	if len(data) != 4+rawLen {
		return EndOfIndexEntryExtension{}, &index.CorruptError{
			Offset: extOffset,
			Reason: fmt.Sprintf("invalid EOIE payload length %d (want %d)", len(data), 4+rawLen),
		}
	}
	offset := binary.BigEndian.Uint32(data[0:4])
	digest, err := object.IDFromRawBytes(format, data[4:])
	if err != nil {
		return EndOfIndexEntryExtension{}, &index.CorruptError{
			Offset: extOffset + 4,
			Reason: "invalid EOIE digest",
			Err:    err,
		}
	}
	return EndOfIndexEntryExtension{
		Offset: offset,
		Digest: digest,
	}, nil
}

// FSMonitorExtension represents the `FSMN` derived extension.
type FSMonitorExtension struct {
	Version         uint32
	TimestampNanos  uint64
	Token           string
	DirtyEntriesMap *ewah.Bitmap
}

// Signature returns [SigFSMonitor] (`"FSMN"`).
func (FSMonitorExtension) Signature() ExtensionSignature {
	return SigFSMonitor
}

// EncodeExtension encodes the `FSMN` extension payload.
func (ext FSMonitorExtension) EncodeExtension(_ object.Format) ([]byte, error) {
	bm := ext.DirtyEntriesMap
	if bm == nil {
		bm = ewah.New()
	}
	bmBytes := bm.Encode()
	if uint64(len(bmBytes)) > math.MaxUint32 {
		return nil, &index.InvalidEntryError{Reason: "FSMN bitmap exceeds uint32"}
	}
	var out []byte
	switch ext.Version {
	case 1:
		out = make([]byte, 4+8+4+len(bmBytes))
		binary.BigEndian.PutUint32(out[0:4], 1)
		binary.BigEndian.PutUint64(out[4:12], ext.TimestampNanos)
		binary.BigEndian.PutUint32(out[12:16], uint32(len(bmBytes)))
		copy(out[16:], bmBytes)
	case 2:
		if bytes.IndexByte([]byte(ext.Token), 0) >= 0 {
			return nil, &index.InvalidEntryError{Reason: "FSMN token contains NUL byte"}
		}
		out = make([]byte, 4+len(ext.Token)+1+4+len(bmBytes))
		binary.BigEndian.PutUint32(out[0:4], 2)
		copy(out[4:], ext.Token)
		out[4+len(ext.Token)] = 0
		off := 4 + len(ext.Token) + 1
		binary.BigEndian.PutUint32(out[off:off+4], uint32(len(bmBytes)))
		copy(out[off+4:], bmBytes)
	default:
		return nil, &index.InvalidEntryError{Reason: fmt.Sprintf("unsupported FSMN version %d", ext.Version)}
	}
	return out, nil
}

// DecodeFSMonitor decodes an `FSMN` extension payload.
func DecodeFSMonitor(data []byte, extOffset int64) (FSMonitorExtension, error) {
	if len(data) < 9 {
		return FSMonitorExtension{}, &index.CorruptError{
			Offset: extOffset,
			Reason: "truncated FSMN extension",
		}
	}
	version := binary.BigEndian.Uint32(data[0:4])
	pos := 4
	var ts uint64
	var token string
	switch version {
	case 1:
		if pos+8+4 > len(data) {
			return FSMonitorExtension{}, &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "truncated FSMN v1 header",
			}
		}
		ts = binary.BigEndian.Uint64(data[pos : pos+8])
		token = fmt.Sprintf("%d", ts)
		pos += 8
	case 2:
		nul := bytes.IndexByte(data[pos:], 0)
		if nul < 0 || pos+nul+1+4 > len(data) {
			return FSMonitorExtension{}, &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "truncated FSMN v2 token",
			}
		}
		token = string(data[pos : pos+nul])
		pos += nul + 1
	default:
		return FSMonitorExtension{}, &index.CorruptError{
			Offset: extOffset,
			Reason: fmt.Sprintf("unsupported FSMN version %d", version),
		}
	}

	ewahSize := binary.BigEndian.Uint32(data[pos : pos+4])
	pos += 4
	if uint64(len(data)-pos) != uint64(ewahSize) {
		return FSMonitorExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: fmt.Sprintf("FSMN bitmap size mismatch: header=%d remaining=%d", ewahSize, len(data)-pos),
		}
	}
	bm, n, err := ewah.Decode(data[pos:])
	if err != nil || n != int(ewahSize) {
		return FSMonitorExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "corrupt FSMN EWAH bitmap",
			Err:    err,
		}
	}
	return FSMonitorExtension{
		Version:         version,
		TimestampNanos:  ts,
		Token:           token,
		DirtyEntriesMap: bm,
	}, nil
}

// UntrackedCacheDir represents one directory block inside an `UNTR` extension.
type UntrackedCacheDir struct {
	Name       string
	Untracked  []string
	Valid      bool
	CheckOnly  bool
	Stat       index.Stat
	ExcludeOID object.ID
	Dirs       []UntrackedCacheDir
}

// UntrackedCacheExtension represents the `UNTR` derived extension.
type UntrackedCacheExtension struct {
	Ident            []byte
	InfoExcludeStat  index.Stat
	ExcludesFileStat index.Stat
	DirFlags         uint32
	InfoExcludeOID   object.ID
	ExcludesFileOID  object.ID
	ExcludePerDir    string
	Root             *UntrackedCacheDir
}

// Signature returns [SigUntracked] (`"UNTR"`).
func (UntrackedCacheExtension) Signature() ExtensionSignature {
	return SigUntracked
}

const untrackedStatBytes = 36

func encodeUntrackedStat(dst []byte, st index.Stat) []byte {
	var buf [untrackedStatBytes]byte
	putStatParts(buf[0:24], buf[24:36], st)
	return append(dst, buf[:]...)
}

func decodeUntrackedStat(data []byte) index.Stat {
	return readStatParts(data[0:24], data[24:36])
}

// EncodeExtension encodes the `UNTR` extension payload.
func (ext UntrackedCacheExtension) EncodeExtension(format object.Format) ([]byte, error) {
	if !format.Valid() {
		return nil, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for UNTR encoding", Err: &object.InvalidIDError{Format: format}}
	}
	if !isZeroID(ext.InfoExcludeOID) && ext.InfoExcludeOID.Format() != format {
		return nil, &index.InvalidEntryError{Reason: "UNTR info/exclude OID format mismatch"}
	}
	if !isZeroID(ext.ExcludesFileOID) && ext.ExcludesFileOID.Format() != format {
		return nil, &index.InvalidEntryError{Reason: "UNTR excludesFile OID format mismatch"}
	}
	if bytes.IndexByte([]byte(ext.ExcludePerDir), 0) >= 0 {
		return nil, &index.InvalidEntryError{Reason: "UNTR exclude_per_dir contains NUL byte"}
	}

	rawLen := format.RawSize()
	var out []byte
	out = varint.Append(out, uint64(len(ext.Ident)))
	out = append(out, ext.Ident...)
	out = encodeUntrackedStat(out, ext.InfoExcludeStat)
	out = encodeUntrackedStat(out, ext.ExcludesFileStat)
	var flagsBuf [4]byte
	binary.BigEndian.PutUint32(flagsBuf[:], ext.DirFlags)
	out = append(out, flagsBuf[:]...)

	writeOID := func(id object.ID) {
		if isZeroID(id) {
			var zeros [object.SHA256RawSize]byte
			out = append(out, zeros[:rawLen]...)
		} else {
			out = id.AppendRawBytes(out)
		}
	}
	writeOID(ext.InfoExcludeOID)
	writeOID(ext.ExcludesFileOID)
	out = append(out, ext.ExcludePerDir...)
	out = append(out, 0)

	if ext.Root == nil {
		out = varint.Append(out, 0)
		return out, nil
	}

	var dirBlocks []byte
	var statBlocks []byte
	var oidBlocks []byte
	validBM := ewah.New()
	checkOnlyBM := ewah.New()
	sha1ValidBM := ewah.New()
	dirIdx := 0

	var walk func(d UntrackedCacheDir) error
	walk = func(d UntrackedCacheDir) error {
		if bytes.IndexByte([]byte(d.Name), 0) >= 0 {
			return &index.InvalidEntryError{Reason: "UNTR directory name contains NUL byte"}
		}
		idx := uint64(dirIdx)
		dirIdx++
		if d.CheckOnly {
			_ = checkOnlyBM.Set(idx)
		}
		if d.Valid {
			_ = validBM.Set(idx)
			statBlocks = encodeUntrackedStat(statBlocks, d.Stat)
		}
		if !isZeroID(d.ExcludeOID) {
			if d.ExcludeOID.Format() != format {
				return &index.InvalidEntryError{Reason: "UNTR directory exclude OID format mismatch"}
			}
			_ = sha1ValidBM.Set(idx)
			oidBlocks = d.ExcludeOID.AppendRawBytes(oidBlocks)
		}
		dirBlocks = varint.Append(dirBlocks, uint64(len(d.Untracked)))
		dirBlocks = varint.Append(dirBlocks, uint64(len(d.Dirs)))
		dirBlocks = append(dirBlocks, d.Name...)
		dirBlocks = append(dirBlocks, 0)
		for _, u := range d.Untracked {
			if bytes.IndexByte([]byte(u), 0) >= 0 {
				return &index.InvalidEntryError{Reason: "UNTR file name contains NUL byte"}
			}
			dirBlocks = append(dirBlocks, u...)
			dirBlocks = append(dirBlocks, 0)
		}
		for _, child := range d.Dirs {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(*ext.Root); err != nil {
		return nil, err
	}

	out = varint.Append(out, uint64(dirIdx))
	out = append(out, dirBlocks...)
	for _, bm := range []*ewah.Bitmap{validBM, checkOnlyBM, sha1ValidBM} {
		out = append(out, bm.Encode()...)
	}
	out = append(out, statBlocks...)
	out = append(out, oidBlocks...)
	out = append(out, 0)
	return out, nil
}

// DecodeUntrackedCache decodes a `UNTR` extension payload.
func DecodeUntrackedCache(data []byte, format object.Format, extOffset int64) (UntrackedCacheExtension, error) {
	if !format.Valid() {
		return UntrackedCacheExtension{}, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for UNTR decoding", Err: &object.InvalidIDError{Format: format}}
	}
	rawLen := format.RawSize()
	if len(data) <= 1 || data[len(data)-1] != 0 {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset,
			Reason: "UNTR payload missing trailing NUL",
		}
	}
	body := data[:len(data)-1]
	pos := 0
	identLen, err := decodeIndexVarint(body, &pos)
	if err != nil || identLen > uint64(len(body)-pos) {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "truncated UNTR ident block",
			Err:    err,
		}
	}
	ident := make([]byte, int(identLen))
	copy(ident, body[pos:pos+int(identLen)])
	pos += int(identLen)

	fixedHeaderLen := 2*untrackedStatBytes + 4 + 2*rawLen
	if pos+fixedHeaderLen+1 > len(body) {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "truncated UNTR fixed header",
		}
	}
	infoStat := decodeUntrackedStat(body[pos : pos+untrackedStatBytes])
	pos += untrackedStatBytes
	exclStat := decodeUntrackedStat(body[pos : pos+untrackedStatBytes])
	pos += untrackedStatBytes
	dirFlags := binary.BigEndian.Uint32(body[pos : pos+4])
	pos += 4

	readOptionalOID := func(raw []byte) (object.ID, error) {
		allZero := true
		for _, b := range raw {
			if b != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			return object.ID{}, nil
		}
		return object.IDFromRawBytes(format, raw)
	}
	infoOID, err := readOptionalOID(body[pos : pos+rawLen])
	if err != nil {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "invalid UNTR info/exclude OID",
			Err:    err,
		}
	}
	pos += rawLen
	exclOID, err := readOptionalOID(body[pos : pos+rawLen])
	if err != nil {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "invalid UNTR core.excludesFile OID",
			Err:    err,
		}
	}
	pos += rawLen

	nul := bytes.IndexByte(data[pos:], 0)
	if nul < 0 {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "unterminated UNTR exclude_per_dir string",
		}
	}
	excludePerDir := string(data[pos : pos+nul])
	pos += nul + 1

	ext := UntrackedCacheExtension{
		Ident:            ident,
		InfoExcludeStat:  infoStat,
		ExcludesFileStat: exclStat,
		DirFlags:         dirFlags,
		InfoExcludeOID:   infoOID,
		ExcludesFileOID:  exclOID,
		ExcludePerDir:    excludePerDir,
	}

	if pos >= len(body) {
		return ext, nil
	}
	dirCount, err := decodeIndexVarint(body, &pos)
	if err != nil {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "invalid UNTR directory count",
			Err:    err,
		}
	}
	if dirCount == 0 {
		if pos != len(body) {
			return UntrackedCacheExtension{}, &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "trailing bytes in empty UNTR extension",
			}
		}
		return ext, nil
	}
	if dirCount > uint64(len(body)-pos) {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "UNTR directory count exceeds payload",
		}
	}

	flat := make([]*UntrackedCacheDir, 0, int(dirCount))
	var readDir func() (UntrackedCacheDir, error)
	readDir = func() (UntrackedCacheDir, error) {
		if uint64(len(flat)) >= dirCount {
			return UntrackedCacheDir{}, &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "UNTR directory tree exceeds declared directory count",
			}
		}
		untrackedNr, err := decodeIndexVarint(body, &pos)
		if err != nil || untrackedNr > uint64(len(body)-pos) {
			return UntrackedCacheDir{}, &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "invalid UNTR untracked entry count",
				Err:    err,
			}
		}
		dirsNr, err := decodeIndexVarint(body, &pos)
		if err != nil || dirsNr > uint64(len(body)-pos) {
			return UntrackedCacheDir{}, &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "invalid UNTR subdirectory count",
				Err:    err,
			}
		}
		nameNul := bytes.IndexByte(body[pos:], 0)
		if nameNul < 0 {
			return UntrackedCacheDir{}, &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "unterminated UNTR directory name",
			}
		}
		d := UntrackedCacheDir{
			Name:      string(body[pos : pos+nameNul]),
			Untracked: make([]string, int(untrackedNr)),
			Dirs:      make([]UntrackedCacheDir, int(dirsNr)),
		}
		pos += nameNul + 1
		for i := range int(untrackedNr) {
			uNul := bytes.IndexByte(body[pos:], 0)
			if uNul < 0 {
				return UntrackedCacheDir{}, &index.CorruptError{
					Offset: extOffset + int64(pos),
					Reason: "unterminated UNTR file name",
				}
			}
			d.Untracked[i] = string(body[pos : pos+uNul])
			pos += uNul + 1
		}
		slot := len(flat)
		flat = append(flat, nil)
		for i := range int(dirsNr) {
			child, err := readDir()
			if err != nil {
				return UntrackedCacheDir{}, err
			}
			d.Dirs[i] = child
		}
		flat[slot] = &d
		return d, nil
	}

	root, err := readDir()
	if err != nil {
		return UntrackedCacheExtension{}, err
	}
	if uint64(len(flat)) != dirCount {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: fmt.Sprintf("UNTR directory count mismatch: read %d, want %d", len(flat), dirCount),
		}
	}

	flat = flat[:0]
	var collectPtrs func(d *UntrackedCacheDir)
	collectPtrs = func(d *UntrackedCacheDir) {
		flat = append(flat, d)
		for i := range d.Dirs {
			collectPtrs(&d.Dirs[i])
		}
	}
	collectPtrs(&root)

	decodeBM := func(label string) (*ewah.Bitmap, error) {
		bm, n, err := ewah.DecodeBounded(body[pos:], ewah.DecodeOptions{MaxBits: opt.Of(dirCount)})
		if err != nil {
			return nil, &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "corrupt UNTR " + label + " bitmap",
				Err:    err,
			}
		}
		pos += n
		return bm, nil
	}
	validBM, err := decodeBM("valid")
	if err != nil {
		return UntrackedCacheExtension{}, err
	}
	checkOnlyBM, err := decodeBM("check_only")
	if err != nil {
		return UntrackedCacheExtension{}, err
	}
	sha1ValidBM, err := decodeBM("sha1_valid")
	if err != nil {
		return UntrackedCacheExtension{}, err
	}

	checkOnlyBM.EachBit(func(bit uint64) bool {
		if int(bit) < len(flat) {
			flat[int(bit)].CheckOnly = true
		}
		return true
	})

	var bitErr error
	validBM.EachBit(func(bit uint64) bool {
		if int(bit) >= len(flat) || pos+untrackedStatBytes > len(body) {
			bitErr = &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "truncated UNTR stat array",
			}
			return false
		}
		flat[int(bit)].Valid = true
		flat[int(bit)].Stat = decodeUntrackedStat(body[pos : pos+untrackedStatBytes])
		pos += untrackedStatBytes
		return true
	})
	if bitErr != nil {
		return UntrackedCacheExtension{}, bitErr
	}

	sha1ValidBM.EachBit(func(bit uint64) bool {
		if int(bit) >= len(flat) || pos+rawLen > len(body) {
			bitErr = &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "truncated UNTR exclude OID array",
			}
			return false
		}
		id, err := readOptionalOID(body[pos : pos+rawLen])
		if err != nil {
			bitErr = &index.CorruptError{
				Offset: extOffset + int64(pos),
				Reason: "invalid UNTR directory exclude OID",
				Err:    err,
			}
			return false
		}
		flat[int(bit)].ExcludeOID = id
		pos += rawLen
		return true
	})
	if bitErr != nil {
		return UntrackedCacheExtension{}, bitErr
	}
	if pos != len(body) {
		return UntrackedCacheExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "trailing bytes in UNTR extension",
		}
	}

	ext.Root = &root
	return ext, nil
}
