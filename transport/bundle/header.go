package bundle

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
)

// Version identifies the Git bundle wire version (2 or 3).
type Version uint8

const (
	// VersionAuto selects Version2 for unfiltered SHA-1 bundles and Version3
	// when SHA-256 or an object filter is used.
	VersionAuto Version = 0
	// Version2 is `# v2 git bundle\n` (SHA-1 only, no capability records).
	Version2 Version = 2
	// Version3 is `# v3 git bundle\n` (supports `@object-format` and `@filter`).
	Version3 Version = 3
)

const (
	v2Signature = "# v2 git bundle\n"
	v3Signature = "# v3 git bundle\n"
)

// Valid reports whether v is VersionAuto, Version2, or Version3.
func (v Version) Valid() bool {
	return v == VersionAuto || v == Version2 || v == Version3
}

// String returns "auto", "v2", or "v3".
func (v Version) String() string {
	switch v {
	case VersionAuto:
		return "auto"
	case Version2:
		return "v2"
	case Version3:
		return "v3"
	default:
		return fmt.Sprintf("Version(%d)", v)
	}
}

// HeaderBounds specifies finite line, record-count, and total header byte
// limits for [ReadHeader]. Zero bounds admit none; negative bounds fail
// preflight with [*CarrierFailureError].
type HeaderBounds struct {
	MaxLineBytes   int
	MaxRecords     int
	MaxHeaderBytes int64
}

// DefaultHeaderBounds returns standard finite bounds for bundle headers
// (64 KiB per line, 65,536 records, 16 MiB total header bytes).
func DefaultHeaderBounds() HeaderBounds {
	return HeaderBounds{
		MaxLineBytes:   65536,
		MaxRecords:     65536,
		MaxHeaderBytes: 16 << 20,
	}
}

// ValidateHeaderBounds checks that no field of b is negative.
func ValidateHeaderBounds(b HeaderBounds) error {
	if b.MaxLineBytes < 0 {
		return &CarrierFailureError{
			Phase:  "header",
			Bound:  "MaxLineBytes",
			Limit:  int64(b.MaxLineBytes),
			Reason: "negative MaxLineBytes",
		}
	}
	if b.MaxRecords < 0 {
		return &CarrierFailureError{
			Phase:  "header",
			Bound:  "MaxRecords",
			Limit:  int64(b.MaxRecords),
			Reason: "negative MaxRecords",
		}
	}
	if b.MaxHeaderBytes < 0 {
		return &CarrierFailureError{
			Phase:  "header",
			Bound:  "MaxHeaderBytes",
			Limit:  b.MaxHeaderBytes,
			Reason: "negative MaxHeaderBytes",
		}
	}
	return nil
}

// Capability represents one version-3 `@key[=value]` header record.
type Capability struct {
	Key      string
	Value    string
	HasValue bool
}

// Prerequisite represents one `-<oid>[ <comment>]` bundle prerequisite commit
// record.
type Prerequisite struct {
	ID      object.ID
	Comment string
}

// Head represents one `<oid> <name>` named bundle tip record.
type Head struct {
	ID   object.ID
	Name string
}

// Header holds the parsed or caller-constructed metadata of a v2 or v3 bundle
// with single-source-of-truth Format and FilterSpec fields.
type Header struct {
	Version       Version
	Format        object.Format
	FilterSpec    string
	Prerequisites []Prerequisite
	Heads         []Head
	HeaderBytes   int64
}

// Capabilities derives the canonical version-3 `@key=value` capability records
// represented by h (`object-format` and optional `filter`). It returns nil when
// `h.Version` is [Version2].
func (h Header) Capabilities() []Capability {
	effVer := h.Version
	effFmt := cmp.Or(h.Format, object.SHA1)
	if effVer == VersionAuto {
		if effFmt == object.SHA256 || h.FilterSpec != "" {
			effVer = Version3
		} else {
			effVer = Version2
		}
	}
	if effVer != Version3 {
		return nil
	}
	caps := []Capability{{
		Key:      "object-format",
		Value:    effFmt.String(),
		HasValue: true,
	}}
	if h.FilterSpec != "" {
		caps = append(caps, Capability{
			Key:      "filter",
			Value:    h.FilterSpec,
			HasValue: true,
		})
	}
	return caps
}

// ReadHeaderOptions configures [ReadHeader] using plain scalar fields paired
// with [DefaultReadHeaderOptions].
type ReadHeaderOptions struct {
	ExpectedFormat object.Format
	Bounds         HeaderBounds
}

// DefaultReadHeaderOptions returns [ReadHeaderOptions] with [DefaultHeaderBounds].
func DefaultReadHeaderOptions() ReadHeaderOptions {
	return ReadHeaderOptions{
		Bounds: DefaultHeaderBounds(),
	}
}

func isValidBundleCapKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		ch := key[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isAlpha && !isDigit && ch != '-' {
			return false
		}
	}
	return true
}

func validateBundleFilterSpec(spec string, format object.Format) bool {
	if spec == "" || strings.ContainsAny(spec, "\x00\r\n") {
		return false
	}
	effFmt := cmp.Or(format, object.SHA1)
	if !effFmt.Valid() {
		effFmt = object.SHA1
	}
	raw := make([]byte, effFmt.RawSize())
	raw[0] = 1
	synthID, _ := object.IDFromRawBytes(effFmt, raw)
	pOpts := revision.DefaultParseFilterOptions()
	pOpts.BlobResolver = revision.BlobExpressionResolverFunc(func(_ context.Context, _ object.Format, expr string, _ revision.FormCategory) (revision.BlobExpressionResult, error) {
		if expr == "" || strings.ContainsAny(expr, "\x00\r\n") {
			return revision.BlobExpressionResult{}, errors.New("invalid sparse:oid expression")
		}
		return revision.BlobExpressionResult{
			ID:        synthID,
			Kind:      object.KindBlob,
			KindKnown: true,
		}, nil
	})
	_, err := revision.ParseFilterSpec(context.Background(), effFmt, spec, pOpts)
	return err == nil
}

func trimBundleHeaderRight(raw []byte) string {
	end := len(raw)
	for end > 0 {
		switch raw[end-1] {
		case ' ', '\t', '\r', '\n':
			end--
		default:
			return string(raw[:end])
		}
	}
	return ""
}

func otherBundleFormat(f object.Format) object.Format {
	switch f {
	case object.SHA1:
		return object.SHA256
	case object.SHA256:
		return object.SHA1
	default:
		return object.FormatUnset
	}
}

// ReadHeader reads and validates a complete v2 or v3 bundle header from r up to
// and including the blank LF terminator, leaving r positioned at the first byte
// of the bundle's pack stream without over-reading into pack bytes.
func ReadHeader(ctx context.Context, r io.Reader, opts ReadHeaderOptions) (Header, error) {
	if ctx == nil {
		panic("transport/bundle: nil context.Context in ReadHeader is misuse")
	}
	if r == nil {
		panic("transport/bundle: nil io.Reader in ReadHeader is misuse")
	}
	if opts.ExpectedFormat != object.FormatUnset && !opts.ExpectedFormat.Valid() {
		return Header{}, &object.InvalidIDError{Format: opts.ExpectedFormat}
	}
	if err := ValidateHeaderBounds(opts.Bounds); err != nil {
		return Header{}, err
	}
	if err := ctx.Err(); err != nil {
		return Header{}, err
	}

	var (
		totalBytes int64
		one        [1]byte
		lineBuf    bytes.Buffer
	)

	readLine := func() ([]byte, int64, error) {
		lineStart := totalBytes
		lineBuf.Reset()
		for {
			if err := ctx.Err(); err != nil {
				return nil, lineStart, err
			}
			n, rErr := r.Read(one[:])
			if n > 0 {
				totalBytes++
				if totalBytes > opts.Bounds.MaxHeaderBytes {
					return nil, lineStart, &CarrierFailureError{
						Phase:    "header",
						Bound:    "MaxHeaderBytes",
						Limit:    opts.Bounds.MaxHeaderBytes,
						Observed: totalBytes,
						Offset:   lineStart,
					}
				}
				lineBuf.WriteByte(one[0])
				if lineBuf.Len() > opts.Bounds.MaxLineBytes {
					return nil, lineStart, &CarrierFailureError{
						Phase:    "header",
						Bound:    "MaxLineBytes",
						Limit:    int64(opts.Bounds.MaxLineBytes),
						Observed: int64(lineBuf.Len()),
						Offset:   lineStart,
					}
				}
				if one[0] == '\n' {
					return slices.Clone(lineBuf.Bytes()), lineStart, nil
				}
			}
			if rErr == io.EOF {
				if lineBuf.Len() == 0 && lineStart == 0 {
					return nil, 0, &InvalidBundleError{
						Offset: 0,
						Field:  "signature",
						Reason: "empty bundle stream",
						Cause:  io.ErrUnexpectedEOF,
					}
				}
				return nil, lineStart, &InvalidBundleError{
					Offset: totalBytes,
					Field:  "header",
					Reason: "unexpected EOF before bundle header blank-line terminator",
					Cause:  io.ErrUnexpectedEOF,
				}
			}
			if rErr != nil {
				return nil, lineStart, &CarrierFailureError{
					Phase:  "header",
					Offset: totalBytes,
					Reason: "bundle header read failed",
					Cause:  rErr,
				}
			}
		}
	}

	sigLine, sigOff, err := readLine()
	if err != nil {
		return Header{}, err
	}
	var ver Version
	switch string(sigLine) {
	case v2Signature:
		ver = Version2
	case v3Signature:
		ver = Version3
	default:
		return Header{}, &InvalidBundleError{
			Offset: sigOff,
			Field:  "signature",
			Value:  string(sigLine),
			Reason: "unrecognized bundle signature (expected '# v2 git bundle\\n' or '# v3 git bundle\\n')",
		}
	}

	curFormat := object.SHA1
	hdr := Header{
		Version: ver,
		Format:  curFormat,
	}
	var recordCount int

	for {
		rawLine, lineOff, lErr := readLine()
		if lErr != nil {
			return Header{}, lErr
		}
		// Exact lone LF terminates the header without trimming pack bytes!
		if len(rawLine) == 1 && rawLine[0] == '\n' {
			break
		}
		if nulIdx := bytes.IndexByte(rawLine, 0); nulIdx >= 0 {
			return Header{}, &InvalidBundleError{
				Offset: lineOff + int64(nulIdx),
				Field:  "record",
				Reason: "bundle header record contains NUL byte",
			}
		}

		recordCount++
		if recordCount > opts.Bounds.MaxRecords {
			return Header{}, &CarrierFailureError{
				Phase:    "header",
				Bound:    "MaxRecords",
				Limit:    int64(opts.Bounds.MaxRecords),
				Observed: int64(recordCount),
				Offset:   lineOff,
			}
		}

		trimmed := trimBundleHeaderRight(rawLine)
		if trimmed == "" {
			return Header{}, &InvalidBundleError{
				Offset: lineOff,
				Field:  "record",
				Reason: "whitespace-only header line before blank LF terminator",
			}
		}

		if strings.HasPrefix(trimmed, "@") {
			if ver == Version2 {
				return Header{}, &InvalidBundleError{
					Offset: lineOff,
					Field:  "capability",
					Value:  trimmed,
					Reason: "version 2 bundles cannot contain capability records",
				}
			}
			capBody := trimmed[1:]
			key, val, hasEq := strings.Cut(capBody, "=")
			if !isValidBundleCapKey(key) {
				return Header{}, &InvalidBundleError{
					Offset: lineOff,
					Field:  "capability",
					Value:  trimmed,
					Reason: fmt.Sprintf("invalid capability key %q", key),
				}
			}
			switch key {
			case "object-format":
				if !hasEq {
					return Header{}, &InvalidBundleError{
						Offset: lineOff,
						Field:  "object-format",
						Value:  trimmed,
						Reason: "object-format capability requires '=sha1' or '=sha256'",
					}
				}
				switch val {
				case "sha1":
					curFormat = object.SHA1
				case "sha256":
					curFormat = object.SHA256
				default:
					return Header{}, &InvalidBundleError{
						Offset: lineOff,
						Field:  "object-format",
						Value:  val,
						Reason: fmt.Sprintf("unknown bundle object-format %q", val),
					}
				}
				hdr.Format = curFormat
			case "filter":
				if !hasEq || !validateBundleFilterSpec(val, curFormat) {
					return Header{}, &InvalidBundleError{
						Offset: lineOff,
						Field:  "filter",
						Value:  val,
						Reason: fmt.Sprintf("invalid bundle filter capability %q", val),
					}
				}
				hdr.FilterSpec = val
			default:
				return Header{}, &InvalidBundleError{
					Offset: lineOff,
					Field:  "capability",
					Value:  key,
					Reason: fmt.Sprintf("unsupported bundle capability %q", key),
				}
			}
			continue
		}

		if strings.HasPrefix(trimmed, "-") {
			rest := trimmed[1:]
			hexLen := curFormat.HexSize()
			if len(rest) < hexLen {
				if otherFmt := otherBundleFormat(curFormat); opts.ExpectedFormat.Valid() && opts.ExpectedFormat != otherFmt && len(rest) >= otherFmt.HexSize() {
					if otherID, oErr := object.ParseID(otherFmt, strings.ToLower(rest[:otherFmt.HexSize()])); oErr == nil {
						return Header{}, &object.FormatMismatchError{Expected: opts.ExpectedFormat, Actual: otherFmt, ID: otherID}
					}
				}
				return Header{}, &InvalidBundleError{
					Offset: lineOff,
					Field:  "prerequisite",
					Value:  trimmed,
					Reason: "prerequisite record shorter than object ID",
				}
			}
			idPart := rest[:hexLen]
			tail := rest[hexLen:]
			if tail != "" && tail[0] != ' ' && tail[0] != '\t' {
				if otherFmt := otherBundleFormat(curFormat); len(rest) >= otherFmt.HexSize() {
					if otherID, oErr := object.ParseID(otherFmt, strings.ToLower(rest[:otherFmt.HexSize()])); oErr == nil && opts.ExpectedFormat.Valid() && opts.ExpectedFormat != otherFmt {
						return Header{}, &object.FormatMismatchError{Expected: opts.ExpectedFormat, Actual: otherFmt, ID: otherID}
					}
				}
				return Header{}, &InvalidBundleError{
					Offset: lineOff,
					Field:  "prerequisite",
					Value:  trimmed,
					Reason: "malformed prerequisite object ID or missing space before comment",
				}
			}
			parsedID, pErr := object.ParseID(curFormat, strings.ToLower(idPart))
			if pErr != nil || parsedID.IsNull() {
				return Header{}, &InvalidBundleError{
					Offset: lineOff,
					Field:  "prerequisite",
					Value:  idPart,
					Reason: "invalid or null prerequisite object ID",
					Cause:  pErr,
				}
			}
			var comment string
			if len(tail) > 0 {
				comment = tail[1:]
			}
			hdr.Prerequisites = append(hdr.Prerequisites, Prerequisite{
				ID:      parsedID,
				Comment: comment,
			})
			continue
		}

		// Reference head record: `<oid> <name>`.
		hexLen := curFormat.HexSize()
		if len(trimmed) <= hexLen+1 || (trimmed[hexLen] != ' ' && trimmed[hexLen] != '\t') {
			if otherFmt := otherBundleFormat(curFormat); opts.ExpectedFormat.Valid() && len(trimmed) > otherFmt.HexSize()+1 && (trimmed[otherFmt.HexSize()] == ' ' || trimmed[otherFmt.HexSize()] == '\t') {
				if otherID, oErr := object.ParseID(otherFmt, strings.ToLower(trimmed[:otherFmt.HexSize()])); oErr == nil && opts.ExpectedFormat != otherFmt {
					return Header{}, &object.FormatMismatchError{Expected: opts.ExpectedFormat, Actual: otherFmt, ID: otherID}
				}
			}
			return Header{}, &InvalidBundleError{
				Offset: lineOff,
				Field:  "head",
				Value:  trimmed,
				Reason: "malformed bundle reference record (expected '<oid> <name>')",
			}
		}
		idPart := trimmed[:hexLen]
		refName := trimmed[hexLen+1:]
		parsedID, pErr := object.ParseID(curFormat, strings.ToLower(idPart))
		if pErr != nil || parsedID.IsNull() || refName == "" {
			return Header{}, &InvalidBundleError{
				Offset: lineOff,
				Field:  "head",
				Value:  trimmed,
				Reason: "invalid or null head object ID or empty head name",
				Cause:  pErr,
			}
		}
		hdr.Heads = append(hdr.Heads, Head{
			ID:   parsedID,
			Name: refName,
		})
	}

	hdr.HeaderBytes = totalBytes
	if opts.ExpectedFormat.Valid() {
		if hdr.Format != opts.ExpectedFormat {
			return hdr, &object.FormatMismatchError{
				Expected: opts.ExpectedFormat,
				Actual:   hdr.Format,
			}
		}
		for _, p := range hdr.Prerequisites {
			if p.ID.Format() != opts.ExpectedFormat {
				return hdr, &object.FormatMismatchError{
					Expected: opts.ExpectedFormat,
					Actual:   p.ID.Format(),
					ID:       p.ID,
				}
			}
		}
		for _, h := range hdr.Heads {
			if h.ID.Format() != opts.ExpectedFormat {
				return hdr, &object.FormatMismatchError{
					Expected: opts.ExpectedFormat,
					Actual:   h.ID.Format(),
					ID:       h.ID,
				}
			}
		}
	}
	return hdr, nil
}

// ValidateHeaderForWrite validates hdr against optional expectedStoreFormat,
// enforcing format-mismatch precedence ahead of invalid-bundle errors.
func ValidateHeaderForWrite(hdr Header, expectedStoreFormat object.Format) (Version, object.Format, error) {
	if expectedStoreFormat != object.FormatUnset && !expectedStoreFormat.Valid() {
		return 0, object.FormatUnset, &object.InvalidIDError{Format: expectedStoreFormat}
	}

	effFmt := cmp.Or(hdr.Format, expectedStoreFormat)
	if !effFmt.Valid() {
		for _, p := range hdr.Prerequisites {
			if p.ID.Format().Valid() {
				effFmt = p.ID.Format()
				break
			}
		}
	}
	if !effFmt.Valid() {
		for _, h := range hdr.Heads {
			if h.ID.Format().Valid() {
				effFmt = h.ID.Format()
				break
			}
		}
	}
	if !effFmt.Valid() {
		effFmt = object.SHA1
	}

	// 1. Format mismatch takes precedence over invalid bundle!
	if expectedStoreFormat.Valid() && effFmt != expectedStoreFormat {
		return 0, object.FormatUnset, &object.FormatMismatchError{
			Expected: expectedStoreFormat,
			Actual:   effFmt,
		}
	}
	for _, p := range hdr.Prerequisites {
		if p.ID.IsSet() && p.ID.Format().Valid() && p.ID.Format() != effFmt {
			return 0, object.FormatUnset, &object.FormatMismatchError{
				Expected: effFmt,
				Actual:   p.ID.Format(),
				ID:       p.ID,
			}
		}
	}
	for _, h := range hdr.Heads {
		if h.ID.IsSet() && h.ID.Format().Valid() && h.ID.Format() != effFmt {
			return 0, object.FormatUnset, &object.FormatMismatchError{
				Expected: effFmt,
				Actual:   h.ID.Format(),
				ID:       h.ID,
			}
		}
	}
	if hdr.Version == Version2 && effFmt == object.SHA256 {
		return 0, object.FormatUnset, &object.FormatMismatchError{
			Expected: object.SHA1,
			Actual:   object.SHA256,
		}
	}

	// 2. Validate version, capabilities, prerequisites, and heads!
	if !hdr.Version.Valid() {
		return 0, object.FormatUnset, &InvalidBundleError{
			Field:  "Version",
			Value:  hdr.Version.String(),
			Reason: "bundle version must be VersionAuto, Version2, or Version3",
		}
	}

	hasFilter := hdr.FilterSpec != ""
	if hdr.Version == Version2 && hasFilter {
		return 0, object.FormatUnset, &InvalidBundleError{
			Field:  "Version",
			Value:  "v2",
			Reason: "version 2 bundles cannot carry @filter capability records",
		}
	}
	if hasFilter && !validateBundleFilterSpec(hdr.FilterSpec, effFmt) {
		return 0, object.FormatUnset, &InvalidBundleError{
			Field:  "FilterSpec",
			Value:  hdr.FilterSpec,
			Reason: "invalid @filter specification",
		}
	}

	for _, p := range hdr.Prerequisites {
		if !p.ID.IsSet() || p.ID.IsNull() {
			return 0, object.FormatUnset, &InvalidBundleError{
				Field:  "Prerequisites",
				Reason: "prerequisite ID must be set and non-null",
			}
		}
		if strings.ContainsAny(p.Comment, "\x00\n\r") {
			return 0, object.FormatUnset, &InvalidBundleError{
				Field:  "Prerequisites.Comment",
				Reason: "prerequisite comment must not contain NUL, CR, or LF",
			}
		}
	}
	for _, h := range hdr.Heads {
		if !h.ID.IsSet() || h.ID.IsNull() {
			return 0, object.FormatUnset, &InvalidBundleError{
				Field:  "Heads",
				Reason: "head ID must be set and non-null",
			}
		}
		if h.Name == "" || strings.ContainsAny(h.Name, "\x00\n\r") || strings.TrimRight(h.Name, " \t") != h.Name {
			return 0, object.FormatUnset, &InvalidBundleError{
				Field:  "Heads.Name",
				Value:  h.Name,
				Reason: "head name must be non-empty without NUL, CR, LF, or trailing whitespace",
			}
		}
	}

	effVer := hdr.Version
	if effVer == VersionAuto {
		if effFmt == object.SHA256 || hasFilter {
			effVer = Version3
		} else {
			effVer = Version2
		}
	}
	return effVer, effFmt, nil
}

// WriteHeader encodes hdr in canonical v2 or v3 bundle header order (signature,
// v3 capabilities, prerequisites, reference heads, and terminating blank LF
// line) to w without requiring an object store.
func WriteHeader(ctx context.Context, w io.Writer, hdr Header, expectedStoreFormat object.Format) (int64, error) {
	if ctx == nil {
		panic("transport/bundle: nil context.Context in WriteHeader is misuse")
	}
	if w == nil {
		panic("transport/bundle: nil io.Writer in WriteHeader is misuse")
	}
	effVer, effFmt, err := ValidateHeaderForWrite(hdr, expectedStoreFormat)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	var buf bytes.Buffer
	if effVer == Version2 {
		buf.WriteString(v2Signature)
	} else {
		buf.WriteString(v3Signature)
		buf.WriteString("@object-format=")
		buf.WriteString(effFmt.String())
		buf.WriteByte('\n')
		if hdr.FilterSpec != "" {
			buf.WriteString("@filter=")
			buf.WriteString(hdr.FilterSpec)
			buf.WriteByte('\n')
		}
	}
	for _, p := range hdr.Prerequisites {
		buf.WriteByte('-')
		buf.WriteString(p.ID.String())
		if p.Comment != "" {
			buf.WriteByte(' ')
			buf.WriteString(p.Comment)
		}
		buf.WriteByte('\n')
	}
	for _, h := range hdr.Heads {
		buf.WriteString(h.ID.String())
		buf.WriteByte(' ')
		buf.WriteString(h.Name)
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')

	n, wErr := w.Write(buf.Bytes())
	if wErr != nil {
		return int64(n), &CarrierFailureError{
			Phase:  "write-header",
			Offset: int64(n),
			Reason: "failed writing bundle header",
			Cause:  wErr,
		}
	}
	return int64(n), nil
}
