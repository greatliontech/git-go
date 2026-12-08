package archive

import (
	"archive/zip"
	"compress/flate"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/greatliontech/git-go/object"
)

// DefaultZipCompression is the standard default DEFLATE compression level
// used by [DefaultZipEncoderOptions] and [NewZipEncoder].
const DefaultZipCompression = flate.DefaultCompression

const (
	zipExtraMTimeID  = uint16(0x5455)
	zipCopyChunkSize = 32 * 1024
)

// ZipEncoderOptions configures [NewZipEncoder].
//
// Plain `CompressionLevel: 0` selects store (uncompressed) mode; use
// [DefaultZipEncoderOptions] for standard DEFLATE compression (`-1`) in UTC
// (`TimezoneOffsetMinutes: 0`).
type ZipEncoderOptions struct {
	CompressionLevel      int
	TimezoneOffsetMinutes int16
}

// DefaultZipEncoderOptions returns [ZipEncoderOptions] with standard DEFLATE
// compression ([DefaultZipCompression]) and UTC DOS timestamps.
func DefaultZipEncoderOptions() ZipEncoderOptions {
	return ZipEncoderOptions{
		CompressionLevel: DefaultZipCompression,
	}
}

// ZipEncoder writes PKWARE ZIP and ZIP64 archives backed by Go's standard
// `archive/zip` writer with explicit-timezone MS-DOS timestamps, `0x5455`
// extended modification timestamps, POSIX file modes, UTF-8 language flags,
// streaming data descriptors, and optional commit-ID archive comments.
type ZipEncoder struct {
	zw             *zip.Writer
	cw             *zipCountWriter
	compLevel      int
	tzLoc          *time.Location
	headerUnixTime int64
	hasHeaderTime  bool
	commitComment  string
	copyBuf        [zipCopyChunkSize]byte
	bytesWrote     int64
	finished       bool
	failed         bool
}

type zipCountWriter struct {
	dst        io.Writer
	bytesWrote *int64
}

func (w *zipCountWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := w.dst.Write(p)
	*w.bytesWrote += int64(n)
	if err != nil {
		return n, err
	}
	if n != len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

// NewZipEncoder constructs a standalone [ZipEncoder] over w.
func NewZipEncoder(w io.Writer, opts ZipEncoderOptions) (*ZipEncoder, error) {
	if w == nil {
		return nil, &InvalidOptionsError{Option: "Output", Reason: "nil output writer"}
	}
	level := opts.CompressionLevel
	if level < flate.DefaultCompression || level > flate.BestCompression {
		return nil, &InvalidOptionsError{
			Option: "CompressionLevel",
			Value:  fmt.Sprintf("%d", level),
			Reason: "zip compression level must be -1 (default) or 0..9",
		}
	}
	if opts.TimezoneOffsetMinutes < -object.MaxOffsetMinutes || opts.TimezoneOffsetMinutes > object.MaxOffsetMinutes {
		return nil, &InvalidOptionsError{
			Option: "TimezoneOffsetMinutes",
			Value:  fmt.Sprintf("%d", opts.TimezoneOffsetMinutes),
			Reason: "timezone offset out of range",
		}
	}

	enc := &ZipEncoder{
		compLevel: level,
		tzLoc:     time.FixedZone("", int(opts.TimezoneOffsetMinutes)*60),
	}
	enc.cw = &zipCountWriter{dst: w, bytesWrote: &enc.bytesWrote}
	enc.zw = zip.NewWriter(enc.cw)
	if level != 0 {
		enc.zw.RegisterCompressor(zip.Deflate, func(dst io.Writer) (io.WriteCloser, error) {
			return acquirePooledFlateWriter(dst, level)
		})
	}
	return enc, nil
}

// BytesWritten returns the total byte count delivered to the underlying writer.
func (e *ZipEncoder) BytesWritten() int64 {
	if e == nil {
		return 0
	}
	return e.bytesWrote
}

// WriteHeader records the archive-wide timestamp (in the configured explicit
// timezone without consulting ambient `TZ`) and optional commit-ID comment.
func (e *ZipEncoder) WriteHeader(ctx context.Context, commitID object.ID, mtime int64) error {
	if ctx == nil {
		panic("archive: nil context.Context in ZipEncoder.WriteHeader is misuse")
	}
	if e == nil || e.zw == nil {
		return &InvalidOptionsError{Option: "Output", Reason: "nil output writer"}
	}
	if err := ctx.Err(); err != nil {
		e.failed = true
		return err
	}
	if e.finished || e.failed {
		return &StorageFailureError{Op: "zip.WriteHeader", Cause: io.ErrClosedPipe}
	}
	e.headerUnixTime = mtime
	e.hasHeaderTime = true
	if !commitID.IsAbsent() && !commitID.IsNull() {
		e.commitComment = commitID.String()
	}
	return nil
}

// WriteEntry writes one entry header and payload through `archive/zip`.
func (e *ZipEncoder) WriteEntry(ctx context.Context, entry SequenceEntry) error {
	if ctx == nil {
		panic("archive: nil context.Context in ZipEncoder.WriteEntry is misuse")
	}
	if e == nil || e.zw == nil {
		return &InvalidOptionsError{Option: "Output", Reason: "nil output writer"}
	}
	if err := ctx.Err(); err != nil {
		e.failed = true
		return err
	}
	if e.finished || e.failed {
		return &StorageFailureError{Op: "zip.WriteEntry", Path: entry.Path, Cause: io.ErrClosedPipe}
	}

	mtime := e.headerUnixTime
	if !e.hasHeaderTime {
		mtime = entry.MTime
	}

	isStreaming := entry.Stream != nil
	size := entry.Size
	if !isStreaming && len(entry.Data) > 0 && size == 0 {
		size = uint64(len(entry.Data))
	}

	entryName := entry.Path
	var (
		isDir   bool
		bufData []byte
	)
	fh := &zip.FileHeader{}
	rawMode := uint32(entry.Mode)
	switch entry.Mode {
	case object.ModeDir, object.ModeGitlink, 0o040777:
		isDir = true
		fh.SetMode(fs.ModeDir | 0o755)
		fh.Method = zip.Store
		isStreaming = false
	case object.ModeSymlink:
		fh.SetMode(fs.ModeSymlink | 0o777)
		fh.Method = zip.Store
		isStreaming = false
		bufData = entry.Data
	case object.ModeRegular, object.ModeDeprecatedGroupWritable, object.ModeExecutable:
		if entry.Mode == object.ModeExecutable {
			fh.SetMode(0o755)
		} else {
			fh.SetMode(0o644)
		}
		if e.compLevel != 0 && size > 0 {
			fh.Method = zip.Deflate
		} else {
			fh.Method = zip.Store
		}
		if !isStreaming && uint64(len(entry.Data)) != size {
			e.failed = true
			return &object.LengthMismatchError{Declared: size, Actual: uint64(len(entry.Data))}
		}
		bufData = entry.Data
	default:
		if (rawMode & 0o170000) == 0o040000 {
			isDir = true
			fh.SetMode(fs.ModeDir | 0o755)
			fh.Method = zip.Store
			isStreaming = false
		} else {
			e.failed = true
			return &InvalidOptionsError{
				Option: "Mode",
				Value:  fmt.Sprintf("0%o", rawMode),
				Reason: "unsupported zip entry mode",
			}
		}
	}

	if isDir {
		if !strings.HasSuffix(entryName, "/") {
			entryName += "/"
		}
	} else if strings.HasSuffix(entryName, "/") {
		e.failed = true
		return &NotRepresentableError{
			Paths:    []string{entry.Path},
			Property: "zip-non-directory-trailing-slash",
			Reason:   "non-directory zip entry path cannot end with '/'",
		}
	}
	if len(entryName) > 0xffff {
		e.failed = true
		return &NotRepresentableError{
			Paths:    []string{entry.Path},
			Property: "zip-path-length",
			Reason:   fmt.Sprintf("path length %d exceeds 65535-byte zip limit", len(entryName)),
		}
	}

	fh.Name = entryName
	// Only set the ZIP UTF-8 language encoding flag for valid non-ASCII UTF-8
	// names; clear it for pure ASCII (including '~' and '\') and invalid UTF-8.
	fh.NonUTF8 = !needsZipUTF8Flag(entryName)
	applyZipTimestamp(fh, mtime, e.tzLoc)

	ew, err := e.zw.CreateHeader(fh)
	if err != nil {
		e.failed = true
		return &StorageFailureError{Op: "zip.Write", Path: entry.Path, Cause: err}
	}
	if isDir {
		return nil
	}
	if isStreaming {
		return e.streamEntry(ctx, ew, entry.Stream, size, entry.Path)
	}
	if len(bufData) > 0 {
		if _, err := ew.Write(bufData); err != nil {
			e.failed = true
			return &StorageFailureError{Op: "zip.Write", Path: entry.Path, Cause: err}
		}
	}
	return nil
}

// Finish writes the central directory, any required ZIP64 trailer records, and
// the end-of-central-directory record with the optional commit-ID comment.
func (e *ZipEncoder) Finish(ctx context.Context) error {
	if ctx == nil {
		panic("archive: nil context.Context in ZipEncoder.Finish is misuse")
	}
	if e == nil || e.zw == nil {
		return &InvalidOptionsError{Option: "Output", Reason: "nil output writer"}
	}
	if err := ctx.Err(); err != nil {
		e.failed = true
		return err
	}
	if e.finished || e.failed {
		return &StorageFailureError{Op: "zip.Finish", Cause: io.ErrClosedPipe}
	}

	if e.commitComment != "" {
		if err := e.zw.SetComment(e.commitComment); err != nil {
			e.failed = true
			return &StorageFailureError{Op: "zip.Finish", Cause: err}
		}
	}
	if err := e.zw.Close(); err != nil {
		e.failed = true
		return &StorageFailureError{Op: "zip.Finish", Cause: err}
	}
	e.finished = true
	return nil
}

func (e *ZipEncoder) streamEntry(ctx context.Context, dst io.Writer, src io.Reader, expectedSize uint64, path string) error {
	var total uint64
	for {
		if err := ctx.Err(); err != nil {
			e.failed = true
			return err
		}
		n, rErr := src.Read(e.copyBuf[:])
		if n > 0 {
			total += uint64(n)
			if total > expectedSize {
				e.failed = true
				return &object.LengthMismatchError{Declared: expectedSize, Actual: total}
			}
			if _, wErr := dst.Write(e.copyBuf[:n]); wErr != nil {
				e.failed = true
				return &StorageFailureError{Op: "zip.Write", Path: path, Cause: wErr}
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
	return nil
}

func needsZipUTF8Flag(s string) bool {
	hasNonASCII := false
	for i := range len(s) {
		if s[i] >= 0x80 {
			hasNonASCII = true
			break
		}
	}
	return hasNonASCII && utf8.ValidString(s)
}

// applyZipTimestamp populates fh with explicit-timezone MS-DOS timestamps and
// the 9-byte 0x5455 extended modification timestamp extra field.
func applyZipTimestamp(fh *zip.FileHeader, unixSec int64, loc *time.Location) {
	t := time.Unix(unixSec, 0).In(loc)
	if year := t.Year(); year >= 1980 && year <= 2107 {
		// archive/zip computes MS-DOS date/time in t's Location and appends
		// the 9-byte 0x5455 extended modification timestamp extra field.
		fh.Modified = t
		return
	}
	// Clamp out-of-range MS-DOS years while preserving the exact low-32 Unix
	// timestamp in the 0x5455 extra field.
	if t.Year() < 1980 {
		fh.ModifiedDate = (1 << 5) | 1 // 1980-01-01
		fh.ModifiedTime = 0
	} else {
		fh.ModifiedDate = ((2107 - 1980) << 9) | (12 << 5) | 31 // 2107-12-31
		fh.ModifiedTime = (23 << 11) | (59 << 5) | 29           // 23:59:58
	}
	var extra [9]byte
	binary.LittleEndian.PutUint16(extra[0:2], zipExtraMTimeID)
	binary.LittleEndian.PutUint16(extra[2:4], 5)
	extra[4] = 1
	binary.LittleEndian.PutUint32(extra[5:9], uint32(unixSec))
	fh.Extra = append(fh.Extra, extra[:]...)
}

var zipFlatePools [flate.BestCompression - flate.DefaultCompression + 1]sync.Pool

type pooledFlateWriteCloser struct {
	fw     *flate.Writer
	level  int
	closed bool
}

func acquirePooledFlateWriter(dst io.Writer, level int) (io.WriteCloser, error) {
	idx := level - flate.DefaultCompression
	if idx >= 0 && idx < len(zipFlatePools) {
		if pooled := zipFlatePools[idx].Get(); pooled != nil {
			fw := pooled.(*flate.Writer)
			fw.Reset(dst)
			return &pooledFlateWriteCloser{fw: fw, level: level}, nil
		}
	}
	fw, err := flate.NewWriter(dst, level)
	if err != nil {
		return nil, err
	}
	return &pooledFlateWriteCloser{fw: fw, level: level}, nil
}

func (p *pooledFlateWriteCloser) Write(b []byte) (int, error) {
	return p.fw.Write(b)
}

func (p *pooledFlateWriteCloser) Close() error {
	if p.closed || p.fw == nil {
		return nil
	}
	p.closed = true
	err := p.fw.Close()
	idx := p.level - flate.DefaultCompression
	if idx >= 0 && idx < len(zipFlatePools) {
		p.fw.Reset(io.Discard)
		zipFlatePools[idx].Put(p.fw)
	}
	p.fw = nil
	return err
}
