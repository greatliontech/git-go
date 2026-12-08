package archive

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
)

const (
	tarRecordSize   = 512
	tarBlockRecords = 20
	tarBlockSize    = tarRecordSize * tarBlockRecords // 10,240-byte blocking factor
	ustarMaxSize    = uint64(0o77777777777)           // 8,589,934,591 bytes
	ustarMaxMtime   = int64(0o77777777777)
	// DefaultTarUmask is the default permission mask (0o002) subtracted from tar entry modes.
	DefaultTarUmask = 0o002

	// POSIX ustar typeflag bytes.
	tarTypeReg       = byte('0')
	tarTypeSymlink   = byte('2')
	tarTypeDir       = byte('5')
	tarTypeGlobalPAX = byte('g')
	tarTypeExtPAX    = byte('x')

	// POSIX ustar 512-byte header layout offsets and widths.
	tarNameOff     = 0
	tarNameLen     = 100
	tarModeOff     = 100
	tarUIDOff      = 108
	tarGIDOff      = 116
	tarSizeOff     = 124
	tarMTimeOff    = 136
	tarChecksumOff = 148
	tarChecksumLen = 8
	tarTypeflagOff = 156
	tarLinknameOff = 157
	tarLinknameLen = 100
	tarMagicOff    = 257
	tarVersionOff  = 263
	tarUnameOff    = 265
	tarGnameOff    = 297
	tarDevmajorOff = 329
	tarDevminorOff = 337
	tarPrefixOff   = 345
	tarPrefixLen   = 155
)

var (
	tarZeroRecord [tarRecordSize]byte
	tarEOFRecords [2 * tarRecordSize]byte
)

// SequenceEntry describes one ordered entry written to a [SequenceEncoder]
// ([TarEncoder] or [ZipEncoder]), supporting buffered payloads or streaming
// readers (`Stream != nil`, `Data == nil`, `Size` known).
type SequenceEntry struct {
	Path   string
	Mode   object.Mode
	ID     object.ID
	MTime  int64
	Data   []byte
	Stream io.Reader
	Size   uint64
}

// SequenceEncoder writes an ordered sequence of archive entries and a format
// trailer without collapsing duplicate names.
type SequenceEncoder interface {
	WriteHeader(ctx context.Context, commitID object.ID, mtime int64) error
	WriteEntry(ctx context.Context, entry SequenceEntry) error
	Finish(ctx context.Context) error
	BytesWritten() int64
}

// TarEncoderOptions configures [NewTarEncoder].
//
// Plain `Umask: 0` means literal mask `0000`; use [DefaultTarEncoderOptions]
// for Git's default `0002` mask.
type TarEncoderOptions struct {
	Umask int
}

// DefaultTarEncoderOptions returns [TarEncoderOptions] with Git's default
// `0002` mode mask (`Umask: DefaultTarUmask`).
func DefaultTarEncoderOptions() TarEncoderOptions {
	return TarEncoderOptions{
		Umask: DefaultTarUmask,
	}
}

// TarEncoder writes deterministic POSIX ustar and PAX archive streams padded
// into 10,240-byte blocking records compatible with Git's tar archives.
type TarEncoder struct {
	w             io.Writer
	umask         uint32
	blockBuf      [tarBlockSize]byte
	blockPos      int
	copyBuf       [tarBlockSize]byte
	hdr           [tarRecordSize]byte
	paxHdr        [tarRecordSize]byte
	pax           bytes.Buffer
	headerTime    int64
	hasHeaderTime bool
	bytesWrote    int64
	finished      bool
	failed        bool
}

// NewTarEncoder constructs a standalone [TarEncoder] over w.
func NewTarEncoder(w io.Writer, opts TarEncoderOptions) (*TarEncoder, error) {
	if w == nil {
		return nil, &InvalidOptionsError{Option: "Output", Reason: "nil output writer"}
	}
	if opts.Umask < 0 || opts.Umask > 0o777 {
		return nil, &InvalidOptionsError{
			Option: "Umask",
			Value:  fmt.Sprintf("0%o", opts.Umask),
			Reason: "tar umask must be in 0..0777",
		}
	}
	return &TarEncoder{
		w:     w,
		umask: uint32(opts.Umask),
	}, nil
}

// BytesWritten returns the total byte count delivered to the underlying writer.
func (e *TarEncoder) BytesWritten() int64 {
	if e == nil {
		return 0
	}
	return e.bytesWrote
}

// WriteHeader emits an optional `pax_global_header` record (`comment=<oid>`
// for commit archives and/or `mtime=<sec>` when `mtime > 077777777777`) and
// clamps subsequent ordinary ustar `mtime` fields.
func (e *TarEncoder) WriteHeader(ctx context.Context, commitID object.ID, mtime int64) error {
	if ctx == nil {
		panic("archive: nil context.Context in TarEncoder.WriteHeader is misuse")
	}
	if e == nil || e.w == nil {
		return &InvalidOptionsError{Option: "Output", Reason: "nil output writer"}
	}
	if err := ctx.Err(); err != nil {
		e.failed = true
		return err
	}
	if e.finished || e.failed {
		return &StorageFailureError{Op: "tar.WriteHeader", Cause: io.ErrClosedPipe}
	}
	if mtime < 0 {
		e.failed = true
		return &InvalidOptionsError{
			Option: "MTime",
			Value:  strconv.FormatInt(mtime, 10),
			Reason: "negative archive timestamp cannot be encoded in ustar header",
		}
	}

	e.pax.Reset()
	if !commitID.IsAbsent() && !commitID.IsNull() {
		appendPAXField(&e.pax, "comment", []byte(commitID.String()))
	}
	clampedTime := mtime
	if mtime > ustarMaxMtime {
		appendPAXUint(&e.pax, "mtime", uint64(mtime))
		clampedTime = ustarMaxMtime
	}
	e.headerTime = clampedTime
	e.hasHeaderTime = true
	if e.pax.Len() == 0 {
		return nil
	}

	e.hdr = ustarTemplate
	copy(e.hdr[tarNameOff:tarNameOff+tarNameLen], "pax_global_header")
	e.hdr[tarTypeflagOff] = tarTypeGlobalPAX
	encodeUstarHeader(&e.hdr, 0o100666, uint64(e.pax.Len()), e.headerTime)
	if err := e.writePadded(e.hdr[:]); err != nil {
		return err
	}
	return e.writePadded(e.pax.Bytes())
}

// WriteEntry encodes one directory, gitlink, symlink, or regular file entry
// (preceded by a `<oid>.paxheader` extended header whenever the path, link
// target, or file size exceeds ustar field limits).
func (e *TarEncoder) WriteEntry(ctx context.Context, entry SequenceEntry) error {
	if ctx == nil {
		panic("archive: nil context.Context in TarEncoder.WriteEntry is misuse")
	}
	if e == nil || e.w == nil {
		return &InvalidOptionsError{Option: "Output", Reason: "nil output writer"}
	}
	if err := ctx.Err(); err != nil {
		e.failed = true
		return err
	}
	if e.finished || e.failed {
		return &StorageFailureError{Op: "tar.WriteEntry", Path: entry.Path, Cause: io.ErrClosedPipe}
	}

	e.hdr = ustarTemplate
	e.pax.Reset()

	mtime := e.headerTime
	if !e.hasHeaderTime {
		if entry.MTime < 0 {
			e.failed = true
			return &InvalidOptionsError{
				Option: "MTime",
				Value:  strconv.FormatInt(entry.MTime, 10),
				Reason: "negative archive timestamp cannot be encoded in ustar header",
			}
		}
		mtime = entry.MTime
		if mtime > ustarMaxMtime {
			appendPAXUint(&e.pax, "mtime", uint64(mtime))
			mtime = ustarMaxMtime
		}
	}

	typeflag, permMode, isReg, isSymlink, ok := classifyTarMode(entry.Mode, e.umask)
	if !ok {
		e.failed = true
		return &InvalidOptionsError{
			Option: "Mode",
			Value:  fmt.Sprintf("0%o", uint32(entry.Mode)),
			Reason: "unsupported archive entry mode",
		}
	}

	// Resolve payload size and validate buffered length before writing headers.
	payloadSize := entry.Size
	if entry.Stream == nil && len(entry.Data) > 0 && payloadSize == 0 {
		payloadSize = uint64(len(entry.Data))
	}
	if isReg && entry.Stream == nil && uint64(len(entry.Data)) != payloadSize {
		e.failed = true
		return &object.LengthMismatchError{Declared: payloadSize, Actual: uint64(len(entry.Data))}
	}

	oidHex := ""
	getOIDHex := func() string {
		if oidHex == "" {
			oidHex = entry.ID.String()
			if oidHex == "" {
				oidHex = "0000000000000000000000000000000000000000"
			}
		}
		return oidHex
	}

	e.hdr[tarTypeflagOff] = typeflag

	// Encode path into ustar name/prefix or PAX path record.
	if len(entry.Path) <= tarNameLen {
		copy(e.hdr[tarNameOff:tarNameOff+tarNameLen], entry.Path)
	} else if prefix, name, canSplit := splitUstarPath(entry.Path); canSplit {
		copy(e.hdr[tarPrefixOff:tarPrefixOff+tarPrefixLen], prefix)
		copy(e.hdr[tarNameOff:tarNameOff+tarNameLen], name)
	} else {
		copy(e.hdr[tarNameOff:tarNameOff+tarNameLen], getOIDHex()+".data")
		appendPAXField(&e.pax, "path", []byte(entry.Path))
	}

	// Encode symlink target into ustar linkname or PAX linkpath record.
	if isSymlink {
		if len(entry.Data) <= tarLinknameLen {
			copy(e.hdr[tarLinknameOff:tarLinknameOff+tarLinknameLen], entry.Data)
		} else {
			copy(e.hdr[tarLinknameOff:tarLinknameOff+tarLinknameLen], "see "+getOIDHex()+".paxheader")
			appendPAXField(&e.pax, "linkpath", entry.Data)
		}
	}

	// Resolve ustar vs PAX size encoding for regular files.
	var hdrSize uint64
	if isReg {
		if payloadSize <= ustarMaxSize {
			hdrSize = payloadSize
		} else {
			appendPAXUint(&e.pax, "size", payloadSize)
		}
	}

	encodeUstarHeader(&e.hdr, permMode, hdrSize, mtime)

	// Emit optional per-entry PAX extended header before the entry header.
	if e.pax.Len() > 0 {
		e.paxHdr = ustarTemplate
		copy(e.paxHdr[tarNameOff:tarNameOff+tarNameLen], getOIDHex()+".paxheader")
		e.paxHdr[tarTypeflagOff] = tarTypeExtPAX
		encodeUstarHeader(&e.paxHdr, 0o100666, uint64(e.pax.Len()), mtime)
		if err := e.writePadded(e.paxHdr[:]); err != nil {
			return err
		}
		if err := e.writePadded(e.pax.Bytes()); err != nil {
			return err
		}
	}

	if err := e.writePadded(e.hdr[:]); err != nil {
		return err
	}

	if isReg {
		if entry.Stream != nil {
			return e.streamExact(ctx, entry.Stream, payloadSize)
		}
		if payloadSize > 0 {
			return e.writePadded(entry.Data)
		}
	}
	return nil
}

// Finish writes the POSIX two-record end-of-archive marker and zero-pads the
// output stream to a multiple of the 10,240-byte blocking factor.
func (e *TarEncoder) Finish(ctx context.Context) error {
	if ctx == nil {
		panic("archive: nil context.Context in TarEncoder.Finish is misuse")
	}
	if e == nil || e.w == nil {
		return &InvalidOptionsError{Option: "Output", Reason: "nil output writer"}
	}
	if err := ctx.Err(); err != nil {
		e.failed = true
		return err
	}
	if e.finished || e.failed {
		return &StorageFailureError{Op: "tar.Finish", Cause: io.ErrClosedPipe}
	}

	// Write the mandatory 1,024-byte (two 512-byte zero records) EOF marker,
	// then zero-pad any partially filled 10,240-byte block and flush it.
	if err := e.writeRaw(tarEOFRecords[:]); err != nil {
		return err
	}
	if e.blockPos > 0 {
		clear(e.blockBuf[e.blockPos:])
		if err := e.flushFullBlock(e.blockBuf[:]); err != nil {
			return err
		}
		e.blockPos = 0
	}
	e.finished = true
	return nil
}

func (e *TarEncoder) flushFullBlock(block []byte) error {
	n, err := e.w.Write(block)
	e.bytesWrote += int64(n)
	if err != nil {
		e.failed = true
		return &StorageFailureError{Op: "tar.Write", Cause: err}
	}
	if n != len(block) {
		e.failed = true
		return &StorageFailureError{Op: "tar.Write", Cause: io.ErrShortWrite}
	}
	return nil
}

func (e *TarEncoder) writeRaw(data []byte) error {
	for len(data) > 0 {
		if e.blockPos == 0 && len(data) >= tarBlockSize {
			if err := e.flushFullBlock(data[:tarBlockSize]); err != nil {
				return err
			}
			data = data[tarBlockSize:]
			continue
		}
		n := copy(e.blockBuf[e.blockPos:], data)
		e.blockPos += n
		data = data[n:]
		if e.blockPos == tarBlockSize {
			if err := e.flushFullBlock(e.blockBuf[:]); err != nil {
				return err
			}
			e.blockPos = 0
		}
	}
	return nil
}

func (e *TarEncoder) padToRecord() error {
	if rem := e.blockPos % tarRecordSize; rem != 0 {
		return e.writeRaw(tarZeroRecord[:tarRecordSize-rem])
	}
	return nil
}

func (e *TarEncoder) writePadded(data []byte) error {
	if err := e.writeRaw(data); err != nil {
		return err
	}
	return e.padToRecord()
}

func (e *TarEncoder) streamExact(ctx context.Context, r io.Reader, expectedSize uint64) error {
	var total uint64
	for {
		if err := ctx.Err(); err != nil {
			e.failed = true
			return err
		}
		n, rErr := r.Read(e.copyBuf[:])
		if n > 0 {
			total += uint64(n)
			if total > expectedSize {
				e.failed = true
				return &object.LengthMismatchError{Declared: expectedSize, Actual: total}
			}
			if wErr := e.writeRaw(e.copyBuf[:n]); wErr != nil {
				return wErr
			}
		}
		if rErr != nil {
			if rErr == io.EOF {
				break
			}
			e.failed = true
			return rErr
		}
	}
	if total != expectedSize {
		e.failed = true
		return &object.LengthMismatchError{Declared: expectedSize, Actual: total}
	}
	return e.padToRecord()
}

func classifyTarMode(mode object.Mode, umask uint32) (typeflag byte, permMode uint32, isReg, isSymlink, ok bool) {
	raw := uint32(mode)
	switch mode {
	case object.ModeDir, object.ModeGitlink, 0o040777:
		return tarTypeDir, (raw | 0o777) &^ umask, false, false, true
	case object.ModeSymlink:
		return tarTypeSymlink, raw | 0o777, false, true, true
	case object.ModeRegular, object.ModeDeprecatedGroupWritable:
		return tarTypeReg, (uint32(object.ModeRegular) | 0o666) &^ umask, true, false, true
	case object.ModeExecutable:
		return tarTypeReg, (uint32(object.ModeExecutable) | 0o777) &^ umask, true, false, true
	default:
		if (raw & 0o170000) == 0o040000 {
			return tarTypeDir, (raw | 0o777) &^ umask, false, false, true
		}
		return 0, 0, false, false, false
	}
}

var ustarTemplate = func() [tarRecordSize]byte {
	var hdr [tarRecordSize]byte
	copy(hdr[tarUIDOff:tarUIDOff+8], "0000000\x00")
	copy(hdr[tarGIDOff:tarGIDOff+8], "0000000\x00")
	copy(hdr[tarMagicOff:tarMagicOff+6], "ustar\x00")
	copy(hdr[tarVersionOff:tarVersionOff+2], "00")
	copy(hdr[tarUnameOff:tarUnameOff+32], "root")
	copy(hdr[tarGnameOff:tarGnameOff+32], "root")
	copy(hdr[tarDevmajorOff:tarDevmajorOff+8], "0000000\x00")
	copy(hdr[tarDevminorOff:tarDevminorOff+8], "0000000\x00")
	for i := tarChecksumOff; i < tarChecksumOff+tarChecksumLen; i++ {
		hdr[i] = ' '
	}
	return hdr
}()

// splitUstarPath splits path (> 100 bytes) into a NUL-terminable ustar prefix
// (< 155 bytes) and name (1..100 bytes) at the rightmost non-trailing '/'.
func splitUstarPath(path string) (prefix, name string, ok bool) {
	end := len(path)
	if end > 1 && path[end-1] == '/' {
		end--
	}
	limit := min(end, tarPrefixLen)
	if limit <= 1 {
		return "", "", false
	}
	sep := strings.LastIndexByte(path[:limit], '/')
	if sep <= 0 {
		return "", "", false
	}
	rest := path[sep+1:]
	if len(rest) == 0 || len(rest) > tarNameLen {
		return "", "", false
	}
	return path[:sep], rest, true
}

// encodeUstarHeader populates mode, size, mtime, and the unsigned byte-sum
// checksum on a header initialized from ustarTemplate.
func encodeUstarHeader(hdr *[tarRecordSize]byte, mode uint32, size uint64, mtime int64) {
	writeOctal(hdr[tarModeOff:tarModeOff+8], uint64(mode&0o7777), 7)
	writeOctal(hdr[tarSizeOff:tarSizeOff+12], size, 11)
	writeOctal(hdr[tarMTimeOff:tarMTimeOff+12], uint64(mtime), 11)

	var sum uint32
	for _, b := range hdr {
		sum += uint32(b)
	}
	writeOctal(hdr[tarChecksumOff:tarChecksumOff+tarChecksumLen], uint64(sum), 7)
}

func writeOctal(dst []byte, val uint64, digits int) {
	for i := digits - 1; i >= 0; i-- {
		dst[i] = byte('0' + val&7)
		val >>= 3
	}
	if digits < len(dst) {
		dst[digits] = 0
	}
}

func appendPAXField(buf *bytes.Buffer, keyword string, value []byte) {
	// POSIX PAX extended record: "<length> <keyword>=<value>\n", where <length>
	// counts the entire record including its own decimal digits.
	var numBuf [24]byte
	bodyLen := len(keyword) + len(value) + 3 // ' ', '=', '\n'
	total := bodyLen + 1
	for {
		n := len(strconv.AppendInt(numBuf[:0], int64(total), 10))
		if n+bodyLen == total {
			break
		}
		total = n + bodyLen
	}
	buf.Write(strconv.AppendInt(numBuf[:0], int64(total), 10))
	buf.WriteByte(' ')
	buf.WriteString(keyword)
	buf.WriteByte('=')
	buf.Write(value)
	buf.WriteByte('\n')
}

func appendPAXUint(buf *bytes.Buffer, keyword string, val uint64) {
	var valBuf [24]byte
	appendPAXField(buf, keyword, strconv.AppendUint(valBuf[:0], val, 10))
}

// SyntheticAddedEntryID constructs a deterministic synthetic object ID for the
// zero-based added entry index (`big-endian uint64(index + 1)` in the leading 8
// digest bytes, remaining bytes zero).
func SyntheticAddedEntryID(format object.Format, index int) (object.ID, error) {
	if !format.Valid() {
		return object.ID{}, &object.InvalidIDError{Format: format}
	}
	if index < 0 {
		return object.ID{}, &InvalidOptionsError{
			Option: "Index",
			Value:  strconv.Itoa(index),
			Reason: "added entry index must be non-negative",
		}
	}
	var raw [object.SHA256RawSize]byte
	binary.BigEndian.PutUint64(raw[:8], uint64(index+1))
	return object.IDFromRawBytes(format, raw[:format.RawSize()])
}
