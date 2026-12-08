package archive

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
)

// Standard archive format names.
const (
	FormatTar   = "tar"
	FormatTGZ   = "tgz"
	FormatTarGZ = "tar.gz"
	FormatZip   = "zip"
)

// Profile selects between default confined export and explicit native
// Git entry/filter semantics.
type Profile uint8

const (
	// ProfileConfinedExport enforces whole-namespace uniqueness, path safety,
	// outbound conversion on all regular blobs, and refusal of external command
	// filters before any byte is written.
	ProfileConfinedExport Profile = 0
	// ProfileNative preserves native Git's repeated-name/descendant emission,
	// big-file unconverted streaming shortcut, and explicit tar stream filters.
	ProfileNative Profile = 1
)

// Valid reports whether p is a defined [Profile].
func (p Profile) Valid() bool {
	return p <= ProfileNative
}

// String returns the canonical profile name ("confined-export" or "native").
func (p Profile) String() string {
	switch p {
	case ProfileConfinedExport:
		return "confined-export"
	case ProfileNative:
		return "native"
	default:
		return fmt.Sprintf("Profile(%d)", p)
	}
}

// EntryAttributes holds resolved archive attributes for a single tree path.
type EntryAttributes struct {
	ExportIgnore bool
	ExportSubst  bool
}

// EntryAttributeResolver resolves `export-ignore` and `export-subst` for one
// root-relative path inside an archived tree.
type EntryAttributeResolver interface {
	ResolveEntryAttributes(ctx context.Context, path string, isDir bool) (EntryAttributes, error)
}

// EntryAttributeResolverFunc adapts a plain function to [EntryAttributeResolver].
type EntryAttributeResolverFunc func(ctx context.Context, path string, isDir bool) (EntryAttributes, error)

// ResolveEntryAttributes invokes f(ctx, path, isDir), returning unset attributes
// when f is nil.
func (f EntryAttributeResolverFunc) ResolveEntryAttributes(ctx context.Context, path string, isDir bool) (EntryAttributes, error) {
	if ctx == nil {
		panic("archive: nil context.Context in EntryAttributeResolverFunc.ResolveEntryAttributes is misuse")
	}
	if f == nil {
		return EntryAttributes{}, nil
	}
	if err := ctx.Err(); err != nil {
		return EntryAttributes{}, err
	}
	return f(ctx, path, isDir)
}

// ContentConvertMetadata carries source commit/tree/blob context for outbound
// archive content conversion.
type ContentConvertMetadata struct {
	TreeID   object.ID
	CommitID object.ID
	BlobID   object.ID
	RefName  string
}

// ContentConverter applies outbound working-tree conversions (`ident`, `crlf`,
// `clean`/`smudge`) to regular-file bytes before `export-subst` expansion.
type ContentConverter interface {
	ConvertArchiveContent(ctx context.Context, path string, content []byte, meta ContentConvertMetadata) ([]byte, error)
}

// ContentConverterFunc adapts a plain function to [ContentConverter].
type ContentConverterFunc func(ctx context.Context, path string, content []byte, meta ContentConvertMetadata) ([]byte, error)

// ConvertArchiveContent invokes f(ctx, path, content, meta), returning content
// unchanged when f is nil.
func (f ContentConverterFunc) ConvertArchiveContent(ctx context.Context, path string, content []byte, meta ContentConvertMetadata) ([]byte, error) {
	if ctx == nil {
		panic("archive: nil context.Context in ContentConverterFunc.ConvertArchiveContent is misuse")
	}
	if f == nil {
		return content, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, path, content, meta)
}

// FormatExpandRequest supplies the originating commit, `<spec>` inside
// `$Format:<spec>$`, and caller-supplied reference inventory to a
// [FormatExpander].
type FormatExpandRequest struct {
	Commit     object.Commit
	Spec       string
	References transport.ReferenceSource
}

// FormatExpander expands one `$Format:<spec>$` placeholder during
// `export-subst` without coupling Tier 1 archive generation to commit
// display-formatting, mailmap, notes, or terminal packages.
type FormatExpander interface {
	ExpandFormat(ctx context.Context, req FormatExpandRequest) ([]byte, error)
}

// FormatExpanderFunc adapts a plain function to [FormatExpander].
type FormatExpanderFunc func(ctx context.Context, req FormatExpandRequest) ([]byte, error)

// ExpandFormat invokes f(ctx, req), returning the literal `$Format:<spec>$`
// bytes when f is nil.
func (f FormatExpanderFunc) ExpandFormat(ctx context.Context, req FormatExpandRequest) ([]byte, error) {
	if ctx == nil {
		panic("archive: nil context.Context in FormatExpanderFunc.ExpandFormat is misuse")
	}
	if f == nil {
		return []byte("$Format:" + req.Spec + "$"), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

// TarStreamFilterRequest describes one external tar-filter invocation under
// [ProfileNative]: the filter implementation writes uncompressed tar bytes via
// WriteTar into the filter's stdin and streams filtered output to Output.
type TarStreamFilterRequest struct {
	Name             string
	Command          string
	CompressionLevel opt.Val[int]
	WriteTar         func(ctx context.Context, w io.Writer) error
	Output           io.Writer
	Events           transport.EventSink
}

// TarStreamFilter executes an admitted external tar stream filter under
// [ProfileNative].
type TarStreamFilter interface {
	FilterTarStream(ctx context.Context, req TarStreamFilterRequest) error
}

// TarStreamFilterFunc adapts a plain function to [TarStreamFilter].
type TarStreamFilterFunc func(ctx context.Context, req TarStreamFilterRequest) error

// FilterTarStream invokes f(ctx, req), failing with
// [*object.CapabilityUnavailableError] when f is nil.
func (f TarStreamFilterFunc) FilterTarStream(ctx context.Context, req TarStreamFilterRequest) error {
	if ctx == nil {
		panic("archive: nil context.Context in TarStreamFilterFunc.FilterTarStream is misuse")
	}
	if f == nil {
		return &object.CapabilityUnavailableError{
			Capability: "archive.TarStreamFilter",
			Subject:    req.Name,
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, req)
}

// CustomTarFilter registers a configured `tar.<Name>.command` format for
// [Generate] and [ServeUploadArchive].
type CustomTarFilter struct {
	Name          string
	Command       string
	RemoteEnabled bool
	InProcessGzip bool
	Filter        TarStreamFilter
}

// AddedEntry describes one caller-supplied virtual or added file appended after
// tree entries without opening host filesystem paths inside archive generation.
type AddedEntry struct {
	Path        string
	Mode        object.Mode // 0 defaults to 0100644 (regular file)
	Content     []byte
	ApplyPrefix bool
}

// SequenceFormatKind identifies whether a caller-supplied [SequenceEncoder]
// enforces tar or zip entry/timestamp representation rules in [GenerateSequence].
type SequenceFormatKind uint8

const (
	// SequenceFormatTar applies tar representation rules (rejecting negative timestamps).
	SequenceFormatTar SequenceFormatKind = 0
	// SequenceFormatZip applies zip representation rules (rejecting >65535-byte entry names).
	SequenceFormatZip SequenceFormatKind = 1
)

// Valid reports whether k is a defined [SequenceFormatKind] constant.
func (k SequenceFormatKind) Valid() bool {
	return k <= SequenceFormatZip
}

// String returns `"tar"` or `"zip"`.
func (k SequenceFormatKind) String() string {
	switch k {
	case SequenceFormatTar:
		return FormatTar
	case SequenceFormatZip:
		return FormatZip
	default:
		return fmt.Sprintf("SequenceFormatKind(%d)", k)
	}
}

// GenerateOptions configures [Generate] using plain scalar fields paired with
// [DefaultGenerateOptions].
type GenerateOptions struct {
	Profile                  Profile
	Tree                     object.Tree
	Commit                   object.Commit
	RefName                  string
	Objects                  object.Reader
	Output                   io.Writer
	Format                   string
	CustomFilters            []CustomTarFilter
	Prefix                   string
	Timestamp                opt.Val[int64]
	Clock                    object.Clock
	TarUmask                 int
	CompressionLevel         opt.Val[int]
	ZipTimezoneOffsetMinutes int16
	Paths                    []string
	Selector                 diff.Selector
	PathValidator            index.EntryValidator
	Attributes               EntryAttributeResolver
	Converter                ContentConverter
	Expander                 FormatExpander
	MaxPlaceholderBytes      int
	MaxExpandedBytes         int64
	References               transport.ReferenceSource
	AddedEntries             []AddedEntry
	BigFileThreshold         uint64
	Verbose                  bool
	Events                   transport.EventSink
}

// DefaultGenerateOptions returns [GenerateOptions] initialized with
// [ProfileConfinedExport], format `"tar"`, `TarUmask: 0002`, and finite
// `$Format:<spec>$` placeholder and expansion byte bounds.
func DefaultGenerateOptions() GenerateOptions {
	return GenerateOptions{
		Profile:             ProfileConfinedExport,
		Format:              FormatTar,
		TarUmask:            DefaultTarUmask,
		MaxPlaceholderBytes: 4096,
		MaxExpandedBytes:    64 << 20,
	}
}

// GenerateSequenceOptions configures [GenerateSequence] when driving a
// caller-supplied [SequenceEncoder] directly under [ProfileNative].
type GenerateSequenceOptions struct {
	SequenceFormat      SequenceFormatKind
	Tree                object.Tree
	Commit              object.Commit
	RefName             string
	Objects             object.Reader
	Prefix              string
	Timestamp           opt.Val[int64]
	Clock               object.Clock
	Paths               []string
	Selector            diff.Selector
	Attributes          EntryAttributeResolver
	Converter           ContentConverter
	Expander            FormatExpander
	MaxPlaceholderBytes int
	MaxExpandedBytes    int64
	References          transport.ReferenceSource
	AddedEntries        []AddedEntry
	BigFileThreshold    uint64
	Verbose             bool
	Events              transport.EventSink
}

// DefaultGenerateSequenceOptions returns [GenerateSequenceOptions] initialized
// with [SequenceFormatTar] and standard finite `$Format:<spec>$` bounds.
func DefaultGenerateSequenceOptions() GenerateSequenceOptions {
	return GenerateSequenceOptions{
		SequenceFormat:      SequenceFormatTar,
		MaxPlaceholderBytes: 4096,
		MaxExpandedBytes:    64 << 20,
	}
}

// GenerateResult reports the profile, selected format/filter, delivered byte
// count, and completed entry ordinals and names produced by [Generate].
type GenerateResult struct {
	Profile               Profile
	Format                string
	FilterIdentity        string
	BytesDelivered        int64
	CompletedEntries      []CompletedEntryRecord
	UnconvertedLargePaths []string
}

// InferFormatFromFilename matches `filename`'s extension against `formats`
// (defaulting to `["tar", "tgz", "tar.gz", "zip"]` when `formats` is empty),
// requiring at least one filename byte before the separating `.` so `.tar.gz`
// alone does not match.
func InferFormatFromFilename(filename string, formats ...string) (string, bool) {
	if filename == "" {
		return "", false
	}
	list := formats
	if len(list) == 0 {
		list = []string{FormatTar, FormatTGZ, FormatTarGZ, FormatZip}
	}
	// Check longer extensions (e.g. "tar.gz") if both ".gz" and ".tar.gz" exist;
	// native order checks tar, tgz, tar.gz, zip where none is a suffix of an earlier entry.
	for _, ext := range list {
		if ext == "" {
			continue
		}
		prefixLen := len(filename) - len(ext)
		if prefixLen >= 2 && filename[prefixLen-1] == '.' && filename[prefixLen:] == ext {
			return ext, true
		}
	}
	return "", false
}

type deliveryCounterWriter struct {
	dst   io.Writer
	wrote int64
}

func (w *deliveryCounterWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := w.dst.Write(p)
	w.wrote += int64(n)
	return n, err
}

type plannedArchiveItem struct {
	archivePath string
	treeRelPath string
	mode        object.Mode
	id          object.ID
	added       bool
	addedData   []byte
	exportSubst bool
}

// ValidateGenerateOptions runs all preflight option and supplied `object.ID`
// format/absent-ID validations of [Generate] without checking `ctx.Err`,
// reading objects, or writing output.
func ValidateGenerateOptions(opts GenerateOptions) error {
	_, _, _, _, _, err := validateGeneratePreflight(opts)
	return err
}

func validateGeneratePreflight(opts GenerateOptions) (kind string, filterIdentity string, matchedCustom *CustomTarFilter, isTarEncoding bool, format object.Format, err error) {
	if !opts.Profile.Valid() {
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "Profile",
			Value:  fmt.Sprintf("%d", opts.Profile),
			Reason: "unrecognized ArchiveProfile",
		}
	}
	if opts.Output == nil {
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "Output",
			Reason: "nil Output writer",
		}
	}
	if opts.TarUmask < 0 || opts.TarUmask > 0o777 {
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "TarUmask",
			Value:  fmt.Sprintf("0%o", opts.TarUmask),
			Reason: "tar umask must be in 0..0777",
		}
	}
	if opts.ZipTimezoneOffsetMinutes < -object.MaxOffsetMinutes || opts.ZipTimezoneOffsetMinutes > object.MaxOffsetMinutes {
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "ZipTimezoneOffsetMinutes",
			Value:  fmt.Sprintf("%d", opts.ZipTimezoneOffsetMinutes),
			Reason: "timezone offset out of range",
		}
	}
	if opts.MaxPlaceholderBytes < 0 {
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "MaxPlaceholderBytes",
			Value:  fmt.Sprintf("%d", opts.MaxPlaceholderBytes),
			Reason: "negative MaxPlaceholderBytes",
		}
	}
	if opts.MaxExpandedBytes < 0 {
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "MaxExpandedBytes",
			Value:  fmt.Sprintf("%d", opts.MaxExpandedBytes),
			Reason: "negative MaxExpandedBytes",
		}
	}

	selectedFmt := opts.Format
	for i := range opts.CustomFilters {
		if opts.CustomFilters[i].Name != "" && opts.CustomFilters[i].Name == selectedFmt {
			matchedCustom = &opts.CustomFilters[i]
		}
	}

	switch {
	case matchedCustom != nil:
		if matchedCustom.InProcessGzip || matchedCustom.Command == "git archive gzip" {
			kind = "tar-gzip"
			filterIdentity = "git archive gzip"
		} else {
			if opts.Profile != ProfileNative {
				// default confined export refuses command filters!
				return "", "", nil, false, 0, &InvalidOptionsError{
					Option: "Format",
					Value:  selectedFmt,
					Reason: "external archive command filters require ProfileNative",
				}
			}
			kind = "tar-custom"
			filterIdentity = matchedCustom.Command
			if filterIdentity == "" {
				filterIdentity = matchedCustom.Name
			}
		}
	case selectedFmt == FormatTar:
		kind = "tar"
	case selectedFmt == FormatTGZ || selectedFmt == FormatTarGZ:
		kind = "tar-gzip"
	case selectedFmt == FormatZip:
		kind = "zip"
	default:
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "Format",
			Value:  selectedFmt,
			Reason: fmt.Sprintf("unknown archive format %q", selectedFmt),
		}
	}

	if lvl, hasLvl := opts.CompressionLevel.Get(); hasLvl {
		switch kind {
		case "tar":
			return "", "", nil, false, 0, &InvalidOptionsError{
				Option: "CompressionLevel",
				Value:  fmt.Sprintf("-%d", lvl),
				Reason: "compression level is not supported for format 'tar'",
			}
		case "tar-gzip", "zip":
			if lvl < 0 || lvl > 9 {
				return "", "", nil, false, 0, &InvalidOptionsError{
					Option: "CompressionLevel",
					Value:  fmt.Sprintf("%d", lvl),
					Reason: fmt.Sprintf("compression level %d out of range 0..9 for format %q", lvl, selectedFmt),
				}
			}
		case "tar-custom":
			if lvl < 0 {
				return "", "", nil, false, 0, &InvalidOptionsError{
					Option: "CompressionLevel",
					Value:  fmt.Sprintf("%d", lvl),
					Reason: "negative compression level for custom tar filter",
				}
			}
		}
	}

	if opts.Tree == nil {
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "Tree",
			Reason: "nil Tree",
		}
	}

	var preflightArchiveTime int64
	hasPreflightTime := false
	if ts, hasTS := opts.Timestamp.Get(); hasTS {
		preflightArchiveTime = ts
		hasPreflightTime = true
	} else if opts.Commit == nil {
		if opts.Clock == nil {
			return "", "", nil, false, 0, &InvalidOptionsError{
				Option: "Timestamp",
				Reason: "tree-only archive requires Timestamp or Clock",
			}
		}
		if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
			return "", "", nil, false, 0, &InvalidOptionsError{
				Option: "Clock",
				Reason: "nil ClockFunc for tree-only archive",
			}
		}
		preflightArchiveTime = opts.Clock.Now().Unix()
		hasPreflightTime = true
	}

	isTarEncoding = kind == "tar" || kind == "tar-gzip" || kind == "tar-custom"
	if hasPreflightTime && isTarEncoding && preflightArchiveTime < 0 {
		return "", "", nil, false, 0, &InvalidOptionsError{
			Option: "Timestamp",
			Value:  fmt.Sprintf("%d", preflightArchiveTime),
			Reason: "negative timestamp is unrepresentable in tar archive",
		}
	}

	for idx, ae := range opts.AddedEntries {
		effMode := ae.Mode
		if effMode == 0 {
			effMode = object.ModeRegular
		}
		switch effMode {
		case object.ModeRegular, object.ModeDeprecatedGroupWritable, object.ModeExecutable, object.ModeSymlink, object.ModeDir, 0o040777:
		default:
			return "", "", nil, false, 0, &InvalidOptionsError{
				Option: "AddedEntries",
				Value:  fmt.Sprintf("[%d].Mode=0%o", idx, effMode),
				Reason: "unsupported added entry mode",
			}
		}
	}

	for _, rawP := range opts.Paths {
		if strings.IndexByte(rawP, 0) >= 0 {
			return "", "", nil, false, 0, &InvalidOptionsError{
				Option: "Paths",
				Value:  rawP,
				Reason: "archive path selection contains NUL byte",
			}
		}
	}

	// 2. Supplied object.ID format and absent-ID checks.
	treeID := opts.Tree.ID()
	if treeID.IsAbsent() || !treeID.Format().Valid() {
		return "", "", nil, false, 0, &object.InvalidIDError{Format: treeID.Format()}
	}
	format = treeID.Format()
	if opts.Commit != nil {
		commitID := opts.Commit.ID()
		if commitID.IsAbsent() || !commitID.Format().Valid() {
			return "", "", nil, false, 0, &object.InvalidIDError{Format: commitID.Format()}
		}
		if commitID.Format() != format {
			return "", "", nil, false, 0, &object.FormatMismatchError{Expected: format, Actual: commitID.Format(), ID: commitID}
		}
	}
	if opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && f.Format().Valid() && f.Format() != format {
			return "", "", nil, false, 0, &object.FormatMismatchError{Expected: format, Actual: f.Format()}
		}
	}
	return kind, filterIdentity, matchedCustom, isTarEncoding, format, nil
}

// Generate streams an archive of `opts.Tree` (plus `opts.AddedEntries`) to
// `opts.Output` while enforcing strict preflight option/ID/cancellation
// precedence and the selected profile's path-safety, conversion, and
// partial-output guarantees.
func Generate(ctx context.Context, opts GenerateOptions) (GenerateResult, error) {
	if ctx == nil {
		panic("archive: nil context.Context in Generate is misuse")
	}

	res := GenerateResult{
		Profile: opts.Profile,
		Format:  opts.Format,
	}

	// 1 & 2. Validate options and supplied object.IDs BEFORE cancellation or I/O.
	kind, filterIdentity, matchedCustom, isTarEncoding, format, preflightErr := validateGeneratePreflight(opts)
	res.FilterIdentity = filterIdentity
	if preflightErr != nil {
		return res, preflightErr
	}
	treeID := opts.Tree.ID()

	var archiveTime int64
	if ts, hasTS := opts.Timestamp.Get(); hasTS {
		archiveTime = ts
	} else if opts.Commit == nil {
		archiveTime = opts.Clock.Now().Unix()
		if isTarEncoding && archiveTime < 0 {
			return res, &InvalidOptionsError{
				Option: "Timestamp",
				Value:  fmt.Sprintf("%d", archiveTime),
				Reason: "negative timestamp is unrepresentable in tar archive",
			}
		}
	}

	var commitID object.ID
	if opts.Commit != nil {
		commitID = opts.Commit.ID()
	}

	// 3. Check already-raised cancellation.
	if err := ctx.Err(); err != nil {
		return res, err
	}

	// Resolve commit timestamp if not overridden.
	if !opts.Timestamp.IsSet() && opts.Commit != nil {
		cmIdent, err := opts.Commit.Committer(ctx)
		if err != nil {
			return res, err
		}
		archiveTime = cmIdent.When.Seconds
		if isTarEncoding && archiveTime < 0 {
			return res, &InvalidOptionsError{
				Option: "Timestamp",
				Value:  fmt.Sprintf("%d", archiveTime),
				Reason: "negative commit timestamp is unrepresentable in tar archive",
			}
		}
	}

	// Check external filter capability before starting output.
	if kind == "tar-custom" {
		if matchedCustom.Filter == nil {
			return res, &object.CapabilityUnavailableError{
				Capability: "archive.TarStreamFilter",
				Subject:    matchedCustom.Name,
			}
		}
		if fn, ok := matchedCustom.Filter.(TarStreamFilterFunc); ok && fn == nil {
			return res, &object.CapabilityUnavailableError{
				Capability: "archive.TarStreamFilter",
				Subject:    matchedCustom.Name,
			}
		}
	}

	// Validate path selection matches at least one entry in Tree when `opts.Paths` is supplied.
	pathItems := normalizeArchivePaths(opts.Paths)
	if len(pathItems) > 0 {
		for _, item := range pathItems {
			matched, mErr := treeMatchesArchivePathItem(ctx, opts.Objects, opts.Tree, "", item)
			if mErr != nil {
				return res, mErr
			}
			if !matched {
				return res, &NothingMatchedError{Items: []string{item}}
			}
		}
	}

	if opts.Profile == ProfileConfinedExport {
		return generateConfinedExport(ctx, opts, res, format, treeID, commitID, archiveTime, kind, pathItems)
	}
	return generateNativeProfile(ctx, opts, res, format, treeID, commitID, archiveTime, kind, matchedCustom, nil, false, pathItems)
}

// GenerateSequence streams an archive of `opts.Tree` (plus `opts.AddedEntries`)
// directly into the caller-supplied `sink` [SequenceEncoder] under
// [ProfileNative] without requiring an `io.Writer` or container format string.
func GenerateSequence(ctx context.Context, sink SequenceEncoder, opts GenerateSequenceOptions) (GenerateResult, error) {
	if ctx == nil {
		panic("archive: nil context.Context in GenerateSequence is misuse")
	}
	res := GenerateResult{
		Profile: ProfileNative,
		Format:  opts.SequenceFormat.String(),
	}
	if sink == nil {
		return res, &InvalidOptionsError{
			Option: "SequenceEncoder",
			Reason: "nil SequenceEncoder",
		}
	}
	if !opts.SequenceFormat.Valid() {
		return res, &InvalidOptionsError{
			Option: "SequenceFormat",
			Value:  fmt.Sprintf("%d", opts.SequenceFormat),
			Reason: "unrecognized SequenceFormatKind",
		}
	}
	if opts.MaxPlaceholderBytes < 0 {
		return res, &InvalidOptionsError{
			Option: "MaxPlaceholderBytes",
			Value:  fmt.Sprintf("%d", opts.MaxPlaceholderBytes),
			Reason: "negative MaxPlaceholderBytes",
		}
	}
	if opts.MaxExpandedBytes < 0 {
		return res, &InvalidOptionsError{
			Option: "MaxExpandedBytes",
			Value:  fmt.Sprintf("%d", opts.MaxExpandedBytes),
			Reason: "negative MaxExpandedBytes",
		}
	}
	if opts.Tree == nil {
		return res, &InvalidOptionsError{
			Option: "Tree",
			Reason: "nil Tree",
		}
	}

	var archiveTime int64
	if ts, hasTS := opts.Timestamp.Get(); hasTS {
		archiveTime = ts
	} else if opts.Commit == nil {
		if opts.Clock == nil {
			return res, &InvalidOptionsError{
				Option: "Timestamp",
				Reason: "tree-only archive requires Timestamp or Clock",
			}
		}
		if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
			return res, &InvalidOptionsError{
				Option: "Clock",
				Reason: "nil ClockFunc for tree-only archive",
			}
		}
		archiveTime = opts.Clock.Now().Unix()
	}

	isTar := opts.SequenceFormat == SequenceFormatTar
	if isTar && archiveTime < 0 {
		return res, &InvalidOptionsError{
			Option: "Timestamp",
			Value:  fmt.Sprintf("%d", archiveTime),
			Reason: "negative timestamp is unrepresentable in tar archive",
		}
	}
	for idx, ae := range opts.AddedEntries {
		effMode := ae.Mode
		if effMode == 0 {
			effMode = object.ModeRegular
		}
		switch effMode {
		case object.ModeRegular, object.ModeDeprecatedGroupWritable, object.ModeExecutable, object.ModeSymlink, object.ModeDir, 0o040777:
		default:
			return res, &InvalidOptionsError{
				Option: "AddedEntries",
				Value:  fmt.Sprintf("[%d].Mode=0%o", idx, effMode),
				Reason: "unsupported added entry mode",
			}
		}
	}
	for _, rawP := range opts.Paths {
		if strings.IndexByte(rawP, 0) >= 0 {
			return res, &InvalidOptionsError{
				Option: "Paths",
				Value:  rawP,
				Reason: "archive path selection contains NUL byte",
			}
		}
	}

	treeID := opts.Tree.ID()
	if treeID.IsAbsent() || !treeID.Format().Valid() {
		return res, &object.InvalidIDError{Format: treeID.Format()}
	}
	format := treeID.Format()
	var commitID object.ID
	if opts.Commit != nil {
		commitID = opts.Commit.ID()
		if commitID.IsAbsent() || !commitID.Format().Valid() {
			return res, &object.InvalidIDError{Format: commitID.Format()}
		}
		if commitID.Format() != format {
			return res, &object.FormatMismatchError{Expected: format, Actual: commitID.Format(), ID: commitID}
		}
	}
	if opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && f.Format().Valid() && f.Format() != format {
			return res, &object.FormatMismatchError{Expected: format, Actual: f.Format()}
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if !opts.Timestamp.IsSet() && opts.Commit != nil {
		cmIdent, err := opts.Commit.Committer(ctx)
		if err != nil {
			return res, err
		}
		archiveTime = cmIdent.When.Seconds
		if isTar && archiveTime < 0 {
			return res, &InvalidOptionsError{
				Option: "Timestamp",
				Value:  fmt.Sprintf("%d", archiveTime),
				Reason: "negative commit timestamp is unrepresentable in tar archive",
			}
		}
	}

	pathItems := normalizeArchivePaths(opts.Paths)
	if len(pathItems) > 0 {
		for _, item := range pathItems {
			matched, mErr := treeMatchesArchivePathItem(ctx, opts.Objects, opts.Tree, "", item)
			if mErr != nil {
				return res, mErr
			}
			if !matched {
				return res, &NothingMatchedError{Items: []string{item}}
			}
		}
	}

	genOpts := GenerateOptions{
		Profile:             ProfileNative,
		Tree:                opts.Tree,
		Commit:              opts.Commit,
		RefName:             opts.RefName,
		Objects:             opts.Objects,
		Prefix:              opts.Prefix,
		Timestamp:           opts.Timestamp,
		Clock:               opts.Clock,
		Paths:               opts.Paths,
		Selector:            opts.Selector,
		Attributes:          opts.Attributes,
		Converter:           opts.Converter,
		Expander:            opts.Expander,
		MaxPlaceholderBytes: opts.MaxPlaceholderBytes,
		MaxExpandedBytes:    opts.MaxExpandedBytes,
		References:          opts.References,
		AddedEntries:        opts.AddedEntries,
		BigFileThreshold:    opts.BigFileThreshold,
		Verbose:             opts.Verbose,
		Events:              opts.Events,
	}
	return generateNativeProfile(ctx, genOpts, res, format, treeID, commitID, archiveTime, opts.SequenceFormat.String(), nil, sink, opts.SequenceFormat == SequenceFormatZip, pathItems)
}

func normalizeArchivePaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		clean := strings.Trim(p, "/")
		if p != "" && clean == "" {
			// "." / "/" matches everything.
			continue
		}
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func matchesAnyArchivePath(relPath string, isDir bool, items []string) (selected bool, descend bool) {
	if len(items) == 0 {
		return true, true
	}
	for _, it := range items {
		if relPath == it || strings.HasPrefix(relPath, it+"/") {
			return true, true
		}
		if isDir && strings.HasPrefix(it, relPath+"/") {
			descend = true
		}
	}
	return false, descend
}

func treeMatchesArchivePathItem(ctx context.Context, objs object.Reader, t object.Tree, base, item string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	entries, err := t.Entries(ctx)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		rel := e.Name()
		if base != "" {
			rel = base + "/" + e.Name()
		}
		if rel == item || strings.HasPrefix(rel, item+"/") {
			return true, nil
		}
		if e.Mode() == object.ModeDir && strings.HasPrefix(item, rel+"/") {
			sub, sErr := loadChildTree(ctx, objs, e, rel)
			if sErr != nil {
				return false, sErr
			}
			found, fErr := treeMatchesArchivePathItem(ctx, objs, sub, rel, item)
			if fErr != nil || found {
				return found, fErr
			}
		}
	}
	return false, nil
}

func loadChildTree(ctx context.Context, objs object.Reader, e object.Entry, relPath string) (object.Tree, error) {
	if obj, ok := e.Object(); ok && obj != nil {
		if tr, isT := obj.(object.Tree); isT {
			return tr, nil
		}
		return nil, &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: obj.Kind()}
	}
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: relPath}
	}
	loaded, err := objs.Object(ctx, e.TargetID())
	if err != nil {
		return nil, err
	}
	tr, ok := loaded.(object.Tree)
	if !ok {
		wrapped, wErr := object.NewLazyObject(loaded.ID(), loaded.Kind(), loaded, objs)
		if wErr != nil {
			return nil, wErr
		}
		tr, ok = wrapped.(object.Tree)
		if !ok {
			return nil, &object.UnexpectedObjectTypeError{ID: e.TargetID(), Expected: object.KindTree, Actual: loaded.Kind()}
		}
	}
	return tr, nil
}

func loadBlobBytes(ctx context.Context, objs object.Reader, id object.ID, relPath string) ([]byte, error) {
	if objs == nil {
		return nil, &object.CapabilityUnavailableError{Capability: "object.Reader", Subject: relPath}
	}
	obj, err := objs.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	if obj.Kind() != object.KindBlob {
		return nil, &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindBlob, Actual: obj.Kind()}
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

func resolveEntryAttrs(ctx context.Context, r EntryAttributeResolver, relPath string, isDir bool) (EntryAttributes, error) {
	if r == nil {
		return EntryAttributes{}, nil
	}
	if fn, ok := r.(EntryAttributeResolverFunc); ok && fn == nil {
		return EntryAttributes{}, nil
	}
	lookup := relPath
	if isDir && !strings.HasSuffix(lookup, "/") {
		lookup += "/"
	}
	return r.ResolveEntryAttributes(ctx, lookup, isDir)
}

func hasActiveConverter(c ContentConverter) bool {
	if c == nil {
		return false
	}
	if fn, ok := c.(ContentConverterFunc); ok && fn == nil {
		return false
	}
	return true
}

func convertAndExpandContent(
	ctx context.Context,
	raw []byte,
	relPath string,
	blobID object.ID,
	treeID object.ID,
	commitID object.ID,
	exportSubst bool,
	opts GenerateOptions,
) ([]byte, error) {
	out := raw
	if hasActiveConverter(opts.Converter) {
		converted, err := opts.Converter.ConvertArchiveContent(ctx, relPath, out, ContentConvertMetadata{
			TreeID:   treeID,
			CommitID: commitID,
			BlobID:   blobID,
			RefName:  opts.RefName,
		})
		if err != nil {
			return nil, err
		}
		out = converted
	}
	if exportSubst && opts.Commit != nil {
		expanded, err := expandFormatSubst(ctx, out, opts)
		if err != nil {
			return nil, err
		}
		out = expanded
	}
	return out, nil
}

// expandFormatSubst scans `src` once without rescanning replacement bytes.
func expandFormatSubst(ctx context.Context, src []byte, opts GenerateOptions) ([]byte, error) {
	const prefix = "$Format:"
	idx := bytes.Index(src, []byte(prefix))
	if idx < 0 {
		return src, nil
	}

	hasExpander := opts.Expander != nil
	if fn, ok := opts.Expander.(FormatExpanderFunc); ok && fn == nil {
		hasExpander = false
	}

	var out bytes.Buffer
	checkLimit := func(addLen int) error {
		if opts.MaxExpandedBytes > 0 && int64(out.Len()+addLen) > opts.MaxExpandedBytes {
			return &InvalidOptionsError{
				Option: "MaxExpandedBytes",
				Value:  fmt.Sprintf("%d", out.Len()+addLen),
				Reason: "export-subst output exceeds MaxExpandedBytes",
			}
		}
		return nil
	}

	rem := src
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b := bytes.Index(rem, []byte(prefix))
		if b < 0 {
			break
		}
		afterPrefix := rem[b+len(prefix):]
		c := bytes.IndexByte(afterPrefix, '$')
		if c < 0 {
			break
		}
		specBytes := afterPrefix[:c]
		if opts.MaxPlaceholderBytes > 0 && len(specBytes) > opts.MaxPlaceholderBytes {
			// Reject closed $Format:<spec>$ placeholders exceeding MaxPlaceholderBytes.
			return nil, &InvalidOptionsError{
				Option: "MaxPlaceholderBytes",
				Value:  fmt.Sprintf("%d", len(specBytes)),
				Reason: "$Format:<spec>$ placeholder exceeds MaxPlaceholderBytes",
			}
		}
		if err := checkLimit(b); err != nil {
			return nil, err
		}
		out.Write(rem[:b])

		if hasExpander {
			repl, err := opts.Expander.ExpandFormat(ctx, FormatExpandRequest{
				Commit:     opts.Commit,
				Spec:       string(specBytes),
				References: opts.References,
			})
			if err != nil {
				return nil, err
			}
			if err := checkLimit(len(repl)); err != nil {
				return nil, err
			}
			out.Write(repl)
		} else {
			litLen := len(prefix) + len(specBytes) + 1
			if err := checkLimit(litLen); err != nil {
				return nil, err
			}
			out.Write(rem[b : b+litLen])
		}
		rem = afterPrefix[c+1:]
	}
	if err := checkLimit(len(rem)); err != nil {
		return nil, err
	}
	out.Write(rem)
	return out.Bytes(), nil
}

type queuedArchiveDir struct {
	relPath string
	oid     object.ID
	mode    object.Mode
}

func collectArchivePlan(
	ctx context.Context,
	opts GenerateOptions,
	format object.Format,
	treeID object.ID,
	pathItems []string,
) ([]plannedArchiveItem, error) {
	var items []plannedArchiveItem

	if opts.Prefix != "" && strings.HasSuffix(opts.Prefix, "/") {
		p := opts.Prefix
		for len(p) > 1 && p[len(p)-2] == '/' {
			p = p[:len(p)-1]
		}
		items = append(items, plannedArchiveItem{
			archivePath: p,
			mode:        0o040777,
			id:          treeID,
		})
	}

	var dirQueue []queuedArchiveDir
	flushDirs := func() {
		for _, q := range dirQueue {
			items = append(items, plannedArchiveItem{
				archivePath: opts.Prefix + q.relPath + "/",
				treeRelPath: q.relPath,
				mode:        q.mode,
				id:          q.oid,
			})
		}
		dirQueue = dirQueue[:0]
	}

	var walkTree func(t object.Tree, base string) error
	walkTree = func(t object.Tree, base string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := t.Entries(ctx)
		if err != nil {
			return err
		}
		for _, e := range entries {
			rel := e.Name()
			if base != "" {
				rel = base + "/" + e.Name()
			}
			isDir := e.Mode() == object.ModeDir
			selected, descend := matchesAnyArchivePath(rel, isDir, pathItems)
			if opts.Selector != nil {
				subjKind := diff.SubjectRegular
				if isDir {
					subjKind = diff.SubjectDirectory
				} else if e.Mode() == object.ModeGitlink {
					subjKind = diff.SubjectSubmodule
				}
				sd, sErr := diff.ApplySelector(ctx, opts.Selector, diff.SelectInput{
					Path:  rel,
					Kind:  subjKind,
					Shape: diff.ShapeFilesOnly,
				})
				if sErr != nil {
					return sErr
				}
				if isDir {
					if !sd.Descendants.PermitsTraversal() {
						continue
					}
				} else if !sd.Select {
					continue
				}
			}

			if isDir {
				if !selected && !descend {
					continue
				}
				attrs, aErr := resolveEntryAttrs(ctx, opts.Attributes, rel, true)
				if aErr != nil {
					return aErr
				}
				if attrs.ExportIgnore {
					continue
				}
				sub, sErr := loadChildTree(ctx, opts.Objects, e, rel)
				if sErr != nil {
					return sErr
				}
				if selected {
					dirQueue = append(dirQueue, queuedArchiveDir{
						relPath: rel,
						oid:     e.TargetID(),
						mode:    e.Mode(),
					})
				}
				qDepthBefore := len(dirQueue)
				if err := walkTree(sub, rel); err != nil {
					return err
				}
				if len(dirQueue) >= qDepthBefore && selected {
					// Directory had no emitted descendants; pop un-flushed entry.
					dirQueue = dirQueue[:qDepthBefore-1]
				}
				continue
			}

			if !selected {
				continue
			}

			// Under native profile semantics, flush queued ancestor directories
			// before evaluating leaf export-ignore attributes.
			flushDirs()

			attrs, aErr := resolveEntryAttrs(ctx, opts.Attributes, rel, false)
			if aErr != nil {
				return aErr
			}
			if attrs.ExportIgnore {
				continue
			}

			archPath := opts.Prefix + rel
			if e.Mode() == object.ModeGitlink {
				archPath += "/"
			}
			items = append(items, plannedArchiveItem{
				archivePath: archPath,
				treeRelPath: rel,
				mode:        e.Mode(),
				id:          e.TargetID(),
				exportSubst: attrs.ExportSubst,
			})
		}
		return nil
	}

	if err := walkTree(opts.Tree, ""); err != nil {
		return nil, err
	}

	for i, ae := range opts.AddedEntries {
		fakeID, err := SyntheticAddedEntryID(format, i)
		if err != nil {
			return nil, err
		}
		effMode := ae.Mode
		if effMode == 0 {
			effMode = object.ModeRegular
		}
		archPath := ae.Path
		if ae.ApplyPrefix {
			archPath = opts.Prefix + archPath
		}
		isDirMode := effMode == object.ModeDir || effMode == 0o040777
		if isDirMode && !strings.HasSuffix(archPath, "/") {
			archPath += "/"
		}
		items = append(items, plannedArchiveItem{
			archivePath: archPath,
			mode:        effMode,
			id:          fakeID,
			added:       true,
			addedData:   slices.Clone(ae.Content),
		})
	}

	return items, nil
}

func isArchiveDirMode(mode object.Mode) bool {
	return mode == object.ModeDir || mode == object.ModeGitlink || mode == 0o040777 || (uint32(mode)&0o170000) == 0o040000
}

func validateConfinedExportPlan(items []plannedArchiveItem, kind string, validator index.EntryValidator) error {
	seenDirs := make(map[string]struct{}, len(items)/4+4)
	seenExplicitDirs := make(map[string]struct{})
	seenGitlinks := make(map[string]struct{})
	seenFiles := make(map[string]struct{}, len(items))
	var conflicts []PathConflict

	for _, it := range items {
		isDirLike := isArchiveDirMode(it.mode)
		clean := it.archivePath
		if isDirLike {
			clean = strings.TrimSuffix(clean, "/")
		}
		checkMode := it.mode
		if isDirLike {
			checkMode = object.ModeRegular
		}
		if err := CheckArchivePath(clean, checkMode, validator); err != nil {
			return err
		}
		zipNameLen := len(it.archivePath)
		if isDirLike && !strings.HasSuffix(it.archivePath, "/") {
			zipNameLen++
		}
		if kind == "zip" && zipNameLen > 0xffff {
			return &NotRepresentableError{
				Paths:    []string{it.archivePath},
				Property: "zip-path-length",
				Reason:   fmt.Sprintf("path length %d exceeds 65535-byte zip limit", zipNameLen),
			}
		}

		if isDirLike {
			if _, dup := seenExplicitDirs[clean]; dup {
				conflicts = append(conflicts, PathConflict{
					Path:   clean,
					Detail: "duplicate directory or gitlink path in archive",
				})
			}
			if _, wasFile := seenFiles[clean]; wasFile {
				conflicts = append(conflicts, PathConflict{
					Path:   clean,
					Detail: "directory collides with regular file or symlink in archive",
				})
			}
			for pos := 0; ; {
				slash := strings.IndexByte(clean[pos:], '/')
				anc := clean
				if slash >= 0 {
					anc = clean[:pos+slash]
				}
				if slash >= 0 {
					if _, wasFile := seenFiles[anc]; wasFile {
						conflicts = append(conflicts, PathConflict{
							Path:   clean,
							Detail: "directory lies beneath regular file or symlink in archive",
						})
					}
				}
				if _, wasGitlink := seenGitlinks[anc]; wasGitlink {
					conflicts = append(conflicts, PathConflict{
						Path:   clean,
						Detail: "directory collides with or lies beneath gitlink in archive",
					})
				}
				seenDirs[anc] = struct{}{}
				if slash < 0 {
					break
				}
				pos += slash + 1
			}
			seenExplicitDirs[clean] = struct{}{}
			if it.mode == object.ModeGitlink {
				seenGitlinks[clean] = struct{}{}
			}
			continue
		}

		if _, dup := seenFiles[clean]; dup {
			conflicts = append(conflicts, PathConflict{
				Path:   clean,
				Detail: "duplicate file path in archive",
			})
		}
		if _, wasDir := seenDirs[clean]; wasDir {
			conflicts = append(conflicts, PathConflict{
				Path:   clean,
				Detail: "file collides with directory in archive",
			})
		}
		for pos := 0; ; {
			slash := strings.IndexByte(clean[pos:], '/')
			if slash < 0 {
				break
			}
			anc := clean[:pos+slash]
			if _, wasFile := seenFiles[anc]; wasFile {
				conflicts = append(conflicts, PathConflict{
					Path:   clean,
					Detail: "path lies beneath regular file or symlink in archive",
				})
			}
			if _, wasGitlink := seenGitlinks[anc]; wasGitlink {
				conflicts = append(conflicts, PathConflict{
					Path:   clean,
					Detail: "path lies beneath gitlink in archive",
				})
			}
			seenDirs[anc] = struct{}{}
			pos += slash + 1
		}
		seenFiles[clean] = struct{}{}
	}

	if len(conflicts) > 0 {
		return &PathConflictError{
			Conflicts: conflicts,
			Reason:    "archive path set contains duplicate or file/descendant collision",
		}
	}
	return nil
}

func buildInProcessEncoder(
	dst io.Writer,
	kind string,
	opts GenerateOptions,
) (enc SequenceEncoder, closeCompressor func() error, err error) {
	switch kind {
	case "tar":
		te, tErr := NewTarEncoder(dst, TarEncoderOptions{Umask: opts.TarUmask})
		if tErr != nil {
			return nil, nil, tErr
		}
		return te, nil, nil

	case "tar-gzip":
		lvl := gzip.DefaultCompression
		if explicitLvl, ok := opts.CompressionLevel.Get(); ok {
			lvl = explicitLvl
		}
		gw, gErr := gzip.NewWriterLevel(dst, lvl)
		if gErr != nil {
			return nil, nil, &InvalidOptionsError{
				Option: "CompressionLevel",
				Value:  fmt.Sprintf("%d", lvl),
				Reason: gErr.Error(),
				Cause:  gErr,
			}
		}
		// Set RFC 1952 OS header byte 3 (Unix) for reproducible gzip headers.
		gw.Header.OS = 3
		te, tErr := NewTarEncoder(gw, TarEncoderOptions{Umask: opts.TarUmask})
		if tErr != nil {
			return nil, nil, tErr
		}
		closeFn := func() error {
			if cErr := gw.Close(); cErr != nil {
				return &StorageFailureError{Op: "gzip.Close", Cause: cErr}
			}
			return nil
		}
		return te, closeFn, nil

	case "zip":
		lvl := flate.DefaultCompression
		if explicitLvl, ok := opts.CompressionLevel.Get(); ok {
			lvl = explicitLvl
		}
		ze, zErr := NewZipEncoder(dst, ZipEncoderOptions{
			CompressionLevel:      lvl,
			TimezoneOffsetMinutes: opts.ZipTimezoneOffsetMinutes,
		})
		if zErr != nil {
			return nil, nil, zErr
		}
		return ze, nil, nil

	default:
		return nil, nil, &InvalidOptionsError{
			Option: "Format",
			Value:  opts.Format,
			Reason: "unsupported encoder kind",
		}
	}
}

func wrapPartialFailure(
	phase string,
	bytesDelivered int64,
	completed []CompletedEntryRecord,
	current *CompletedEntryRecord,
	err error,
) error {
	if err == nil || bytesDelivered == 0 {
		return err
	}
	var aff *FilterFailedError
	if errors.As(err, &aff) {
		aff.BytesDelivered = bytesDelivered
		aff.CompletedEntries = slices.Clone(completed)
		if current != nil {
			cp := *current
			aff.CurrentEntry = &cp
		}
		return aff
	}
	var curCopy *CompletedEntryRecord
	if current != nil {
		cp := *current
		curCopy = &cp
	}
	return &StreamFailureError{
		Phase:            phase,
		BytesDelivered:   bytesDelivered,
		CompletedEntries: slices.Clone(completed),
		CurrentEntry:     curCopy,
		Cause:            err,
	}
}

func emitVerboseEntryEvent(events transport.EventSink, archivePath string) {
	if events == nil {
		return
	}
	if fn, ok := events.(transport.EventSinkFunc); ok && fn == nil {
		return
	}
	events.OnEvent(transport.Event{
		Kind:    transport.EventProgress,
		Service: transport.ServiceUploadArchive,
		Phase:   "entry",
		Message: []byte(archivePath + "\n"),
	})
}

func generateConfinedExport(
	ctx context.Context,
	opts GenerateOptions,
	res GenerateResult,
	format object.Format,
	treeID object.ID,
	commitID object.ID,
	archiveTime int64,
	kind string,
	pathItems []string,
) (GenerateResult, error) {
	plan, err := collectArchivePlan(ctx, opts, format, treeID, pathItems)
	if err != nil {
		return res, err
	}
	if err := validateConfinedExportPlan(plan, kind, opts.PathValidator); err != nil {
		return res, err
	}

	cw := &deliveryCounterWriter{dst: opts.Output}
	enc, closeComp, err := buildInProcessEncoder(cw, kind, opts)
	if err != nil {
		return res, err
	}

	if err := enc.WriteHeader(ctx, commitID, archiveTime); err != nil {
		res.BytesDelivered = cw.wrote
		return res, wrapPartialFailure("header", cw.wrote, res.CompletedEntries, nil, err)
	}

	for ord, it := range plan {
		if err := ctx.Err(); err != nil {
			res.BytesDelivered = cw.wrote
			return res, wrapPartialFailure("cancel", cw.wrote, res.CompletedEntries, nil, err)
		}
		cur := CompletedEntryRecord{Ordinal: ord, Path: it.archivePath}
		if opts.Verbose {
			emitVerboseEntryEvent(opts.Events, it.archivePath)
		}

		var payload []byte
		if it.added {
			payload = it.addedData
		} else {
			switch it.mode {
			case object.ModeDir, object.ModeGitlink, 0o040777:
				payload = nil
			case object.ModeSymlink:
				raw, bErr := loadBlobBytes(ctx, opts.Objects, it.id, it.treeRelPath)
				if bErr != nil {
					res.BytesDelivered = cw.wrote
					return res, wrapPartialFailure("read-symlink", cw.wrote, res.CompletedEntries, &cur, bErr)
				}
				payload = raw
			case object.ModeRegular, object.ModeDeprecatedGroupWritable, object.ModeExecutable:
				if !it.exportSubst && !hasActiveConverter(opts.Converter) && opts.Objects != nil {
					obj, oErr := opts.Objects.Object(ctx, it.id)
					if oErr != nil {
						res.BytesDelivered = cw.wrote
						return res, wrapPartialFailure("open-blob", cw.wrote, res.CompletedEntries, &cur, oErr)
					}
					if obj.Kind() != object.KindBlob {
						res.BytesDelivered = cw.wrote
						return res, wrapPartialFailure("header-blob", cw.wrote, res.CompletedEntries, &cur, &object.UnexpectedObjectTypeError{
							ID:       it.id,
							Expected: object.KindBlob,
							Actual:   obj.Kind(),
						})
					}
					sz, szErr := obj.Size(ctx)
					if szErr != nil {
						res.BytesDelivered = cw.wrote
						return res, wrapPartialFailure("header-blob", cw.wrote, res.CompletedEntries, &cur, szErr)
					}
					rc, rErr := obj.Open(ctx)
					if rErr != nil {
						res.BytesDelivered = cw.wrote
						return res, wrapPartialFailure("open-blob", cw.wrote, res.CompletedEntries, &cur, rErr)
					}
					wErr := enc.WriteEntry(ctx, SequenceEntry{
						Path:   it.archivePath,
						Mode:   it.mode,
						ID:     it.id,
						MTime:  archiveTime,
						Stream: rc,
						Size:   sz,
					})
					cErr := rc.Close()
					if wErr != nil {
						res.BytesDelivered = cw.wrote
						return res, wrapPartialFailure("stream-blob", cw.wrote, res.CompletedEntries, &cur, wErr)
					}
					if cErr != nil {
						res.BytesDelivered = cw.wrote
						return res, wrapPartialFailure("stream-blob", cw.wrote, res.CompletedEntries, &cur, cErr)
					}
					res.CompletedEntries = append(res.CompletedEntries, cur)
					continue
				}
				raw, bErr := loadBlobBytes(ctx, opts.Objects, it.id, it.treeRelPath)
				if bErr != nil {
					res.BytesDelivered = cw.wrote
					return res, wrapPartialFailure("read-blob", cw.wrote, res.CompletedEntries, &cur, bErr)
				}
				conv, cErr := convertAndExpandContent(ctx, raw, it.treeRelPath, it.id, treeID, commitID, it.exportSubst, opts)
				if cErr != nil {
					res.BytesDelivered = cw.wrote
					return res, wrapPartialFailure("convert", cw.wrote, res.CompletedEntries, &cur, cErr)
				}
				payload = conv
			}
		}

		if wErr := enc.WriteEntry(ctx, SequenceEntry{
			Path:  it.archivePath,
			Mode:  it.mode,
			ID:    it.id,
			MTime: archiveTime,
			Data:  payload,
			Size:  uint64(len(payload)),
		}); wErr != nil {
			res.BytesDelivered = cw.wrote
			return res, wrapPartialFailure("write-entry", cw.wrote, res.CompletedEntries, &cur, wErr)
		}
		res.CompletedEntries = append(res.CompletedEntries, cur)
	}

	if err := enc.Finish(ctx); err != nil {
		res.BytesDelivered = cw.wrote
		return res, wrapPartialFailure("finish", cw.wrote, res.CompletedEntries, nil, err)
	}
	if closeComp != nil {
		if err := closeComp(); err != nil {
			res.BytesDelivered = cw.wrote
			return res, wrapPartialFailure("compress-close", cw.wrote, res.CompletedEntries, nil, err)
		}
	}
	res.BytesDelivered = cw.wrote
	return res, nil
}

func validateNativeEntryName(archivePath string, mode object.Mode, isZip bool) error {
	if archivePath == "" {
		return &InvalidOptionsError{
			Option: "Path",
			Reason: "empty archive entry path",
		}
	}
	if strings.IndexByte(archivePath, 0) >= 0 {
		return &InvalidOptionsError{
			Option: "Path",
			Reason: "archive entry path contains NUL byte",
		}
	}
	if isZip {
		isDir := isArchiveDirMode(mode)
		if !isDir && strings.HasSuffix(archivePath, "/") {
			return &NotRepresentableError{
				Paths:    []string{archivePath},
				Property: "zip-non-directory-trailing-slash",
				Reason:   "non-directory zip entry path cannot end with '/'",
			}
		}
		zipNameLen := len(archivePath)
		if isDir && !strings.HasSuffix(archivePath, "/") {
			zipNameLen++
		}
		if zipNameLen > 0xffff {
			return &NotRepresentableError{
				Paths:    []string{archivePath},
				Property: "zip-path-length",
				Reason:   fmt.Sprintf("path length %d exceeds 65535-byte zip limit", zipNameLen),
			}
		}
	}
	return nil
}

func generateNativeProfile(
	ctx context.Context,
	opts GenerateOptions,
	res GenerateResult,
	format object.Format,
	treeID object.ID,
	commitID object.ID,
	archiveTime int64,
	kind string,
	matchedCustom *CustomTarFilter,
	seqSink SequenceEncoder,
	seqIsZip bool,
	pathItems []string,
) (GenerateResult, error) {
	streamToEncoder := func(sCtx context.Context, enc SequenceEncoder, isZip bool, bytesCount func() int64) error {
		if err := enc.WriteHeader(sCtx, commitID, archiveTime); err != nil {
			return wrapPartialFailure("header", bytesCount(), res.CompletedEntries, nil, err)
		}

		nextOrdinal := 0
		emitPlannedItem := func(it plannedArchiveItem) error {
			if err := sCtx.Err(); err != nil {
				return wrapPartialFailure("cancel", bytesCount(), res.CompletedEntries, nil, err)
			}
			cur := CompletedEntryRecord{Ordinal: nextOrdinal, Path: it.archivePath}
			nextOrdinal++

			if err := validateNativeEntryName(it.archivePath, it.mode, isZip); err != nil {
				return wrapPartialFailure("entry-name", bytesCount(), res.CompletedEntries, &cur, err)
			}
			if opts.Verbose {
				emitVerboseEntryEvent(opts.Events, it.archivePath)
			}

			if it.added {
				if err := enc.WriteEntry(sCtx, SequenceEntry{
					Path:  it.archivePath,
					Mode:  it.mode,
					ID:    it.id,
					MTime: archiveTime,
					Data:  it.addedData,
					Size:  uint64(len(it.addedData)),
				}); err != nil {
					return wrapPartialFailure("write-entry", bytesCount(), res.CompletedEntries, &cur, err)
				}
				res.CompletedEntries = append(res.CompletedEntries, cur)
				return nil
			}

			switch it.mode {
			case object.ModeDir, object.ModeGitlink, 0o040777:
				if err := enc.WriteEntry(sCtx, SequenceEntry{
					Path:  it.archivePath,
					Mode:  it.mode,
					ID:    it.id,
					MTime: archiveTime,
				}); err != nil {
					return wrapPartialFailure("write-entry", bytesCount(), res.CompletedEntries, &cur, err)
				}
				res.CompletedEntries = append(res.CompletedEntries, cur)
				return nil

			case object.ModeSymlink:
				raw, bErr := loadBlobBytes(sCtx, opts.Objects, it.id, it.treeRelPath)
				if bErr != nil {
					return wrapPartialFailure("read-symlink", bytesCount(), res.CompletedEntries, &cur, bErr)
				}
				if err := enc.WriteEntry(sCtx, SequenceEntry{
					Path:  it.archivePath,
					Mode:  it.mode,
					ID:    it.id,
					MTime: archiveTime,
					Data:  raw,
					Size:  uint64(len(raw)),
				}); err != nil {
					return wrapPartialFailure("write-entry", bytesCount(), res.CompletedEntries, &cur, err)
				}
				res.CompletedEntries = append(res.CompletedEntries, cur)
				return nil

			case object.ModeRegular, object.ModeDeprecatedGroupWritable, object.ModeExecutable:
				// Stream regular blobs directly whenever neither export-subst nor a
				// ContentConverter applies, or when a big file bypasses Converter.
				activeConv := hasActiveConverter(opts.Converter)
				if !it.exportSubst && opts.Objects != nil && (!activeConv || opts.BigFileThreshold > 0) {
					obj, oErr := opts.Objects.Object(sCtx, it.id)
					if oErr != nil {
						return wrapPartialFailure("open-blob", bytesCount(), res.CompletedEntries, &cur, oErr)
					}
					if obj.Kind() != object.KindBlob {
						return wrapPartialFailure("header-blob", bytesCount(), res.CompletedEntries, &cur, &object.UnexpectedObjectTypeError{
							ID:       it.id,
							Expected: object.KindBlob,
							Actual:   obj.Kind(),
						})
					}
					sz, szErr := obj.Size(sCtx)
					if szErr != nil {
						return wrapPartialFailure("header-blob", bytesCount(), res.CompletedEntries, &cur, szErr)
					}
					shouldStream := !activeConv || (opts.BigFileThreshold > 0 && sz > opts.BigFileThreshold)
					if shouldStream {
						rc, rErr := obj.Open(sCtx)
						if rErr != nil {
							return wrapPartialFailure("open-blob", bytesCount(), res.CompletedEntries, &cur, rErr)
						}
						wErr := enc.WriteEntry(sCtx, SequenceEntry{
							Path:   it.archivePath,
							Mode:   it.mode,
							ID:     it.id,
							MTime:  archiveTime,
							Stream: rc,
							Size:   sz,
						})
						cErr := rc.Close()
						if wErr != nil {
							return wrapPartialFailure("stream-blob", bytesCount(), res.CompletedEntries, &cur, wErr)
						}
						if cErr != nil {
							return wrapPartialFailure("stream-blob", bytesCount(), res.CompletedEntries, &cur, cErr)
						}
						if activeConv {
							res.UnconvertedLargePaths = append(res.UnconvertedLargePaths, it.archivePath)
						}
						res.CompletedEntries = append(res.CompletedEntries, cur)
						return nil
					}
				}

				raw, bErr := loadBlobBytes(sCtx, opts.Objects, it.id, it.treeRelPath)
				if bErr != nil {
					return wrapPartialFailure("read-blob", bytesCount(), res.CompletedEntries, &cur, bErr)
				}
				conv, cErr := convertAndExpandContent(sCtx, raw, it.treeRelPath, it.id, treeID, commitID, it.exportSubst, opts)
				if cErr != nil {
					return wrapPartialFailure("convert", bytesCount(), res.CompletedEntries, &cur, cErr)
				}
				if err := enc.WriteEntry(sCtx, SequenceEntry{
					Path:  it.archivePath,
					Mode:  it.mode,
					ID:    it.id,
					MTime: archiveTime,
					Data:  conv,
					Size:  uint64(len(conv)),
				}); err != nil {
					return wrapPartialFailure("write-entry", bytesCount(), res.CompletedEntries, &cur, err)
				}
				res.CompletedEntries = append(res.CompletedEntries, cur)
				return nil
			}
			return nil
		}

		// Stream entries directly in native order.
		if opts.Prefix != "" && strings.HasSuffix(opts.Prefix, "/") {
			p := opts.Prefix
			for len(p) > 1 && p[len(p)-2] == '/' {
				p = p[:len(p)-1]
			}
			if err := emitPlannedItem(plannedArchiveItem{
				archivePath: p,
				mode:        0o040777,
				id:          treeID,
			}); err != nil {
				return err
			}
		}

		var dirQueue []queuedArchiveDir
		flushDirs := func() error {
			for len(dirQueue) > 0 {
				q := dirQueue[0]
				dirQueue = dirQueue[1:]
				if err := emitPlannedItem(plannedArchiveItem{
					archivePath: opts.Prefix + q.relPath + "/",
					treeRelPath: q.relPath,
					mode:        q.mode,
					id:          q.oid,
				}); err != nil {
					return err
				}
			}
			return nil
		}

		var walkNative func(t object.Tree, base string) error
		walkNative = func(t object.Tree, base string) error {
			if err := sCtx.Err(); err != nil {
				return wrapPartialFailure("cancel", bytesCount(), res.CompletedEntries, nil, err)
			}
			entries, err := t.Entries(sCtx)
			if err != nil {
				return wrapPartialFailure("read-tree", bytesCount(), res.CompletedEntries, nil, err)
			}
			for _, e := range entries {
				rel := e.Name()
				if base != "" {
					rel = base + "/" + e.Name()
				}
				isDir := e.Mode() == object.ModeDir
				selected, descend := matchesAnyArchivePath(rel, isDir, pathItems)
				if opts.Selector != nil {
					subjKind := diff.SubjectRegular
					if isDir {
						subjKind = diff.SubjectDirectory
					} else if e.Mode() == object.ModeGitlink {
						subjKind = diff.SubjectSubmodule
					}
					sd, sErr := diff.ApplySelector(sCtx, opts.Selector, diff.SelectInput{
						Path:  rel,
						Kind:  subjKind,
						Shape: diff.ShapeFilesOnly,
					})
					if sErr != nil {
						return wrapPartialFailure("selector", bytesCount(), res.CompletedEntries, nil, sErr)
					}
					if isDir {
						if !sd.Descendants.PermitsTraversal() {
							continue
						}
					} else if !sd.Select {
						continue
					}
				}

				if isDir {
					if !selected && !descend {
						continue
					}
					attrs, aErr := resolveEntryAttrs(sCtx, opts.Attributes, rel, true)
					if aErr != nil {
						return wrapPartialFailure("attributes", bytesCount(), res.CompletedEntries, nil, aErr)
					}
					if attrs.ExportIgnore {
						continue
					}
					sub, sErr := loadChildTree(sCtx, opts.Objects, e, rel)
					if sErr != nil {
						return wrapPartialFailure("read-tree", bytesCount(), res.CompletedEntries, nil, sErr)
					}
					if selected {
						dirQueue = append(dirQueue, queuedArchiveDir{
							relPath: rel,
							oid:     e.TargetID(),
							mode:    e.Mode(),
						})
					}
					qDepthBefore := len(dirQueue)
					if err := walkNative(sub, rel); err != nil {
						return err
					}
					if len(dirQueue) >= qDepthBefore && selected {
						dirQueue = dirQueue[:qDepthBefore-1]
					}
					continue
				}

				if !selected {
					continue
				}
				if err := flushDirs(); err != nil {
					return err
				}
				attrs, aErr := resolveEntryAttrs(sCtx, opts.Attributes, rel, false)
				if aErr != nil {
					return wrapPartialFailure("attributes", bytesCount(), res.CompletedEntries, nil, aErr)
				}
				if attrs.ExportIgnore {
					continue
				}
				archPath := opts.Prefix + rel
				if e.Mode() == object.ModeGitlink {
					archPath += "/"
				}
				if err := emitPlannedItem(plannedArchiveItem{
					archivePath: archPath,
					treeRelPath: rel,
					mode:        e.Mode(),
					id:          e.TargetID(),
					exportSubst: attrs.ExportSubst,
				}); err != nil {
					return err
				}
			}
			return nil
		}

		if err := walkNative(opts.Tree, ""); err != nil {
			return err
		}

		for i, ae := range opts.AddedEntries {
			fakeID, err := SyntheticAddedEntryID(format, i)
			if err != nil {
				return wrapPartialFailure("added-id", bytesCount(), res.CompletedEntries, nil, err)
			}
			effMode := ae.Mode
			if effMode == 0 {
				effMode = object.ModeRegular
			}
			archPath := ae.Path
			if ae.ApplyPrefix {
				archPath = opts.Prefix + archPath
			}
			isDirMode := effMode == object.ModeDir || effMode == 0o040777
			if isDirMode && !strings.HasSuffix(archPath, "/") {
				archPath += "/"
			}
			if err := emitPlannedItem(plannedArchiveItem{
				archivePath: archPath,
				mode:        effMode,
				id:          fakeID,
				added:       true,
				addedData:   slices.Clone(ae.Content),
			}); err != nil {
				return err
			}
		}

		if err := enc.Finish(sCtx); err != nil {
			return wrapPartialFailure("finish", bytesCount(), res.CompletedEntries, nil, err)
		}
		return nil
	}

	if seqSink != nil {
		err := streamToEncoder(ctx, seqSink, seqIsZip, seqSink.BytesWritten)
		res.BytesDelivered = seqSink.BytesWritten()
		return res, err
	}

	cw := &deliveryCounterWriter{dst: opts.Output}

	if kind == "tar-custom" {
		var tarGenerationErr error
		fErr := matchedCustom.Filter.FilterTarStream(ctx, TarStreamFilterRequest{
			Name:             matchedCustom.Name,
			Command:          matchedCustom.Command,
			CompressionLevel: opts.CompressionLevel,
			Output:           cw,
			Events:           opts.Events,
			WriteTar: func(tCtx context.Context, filterIn io.Writer) error {
				te, tErr := NewTarEncoder(filterIn, TarEncoderOptions{Umask: opts.TarUmask})
				if tErr != nil {
					tarGenerationErr = tErr
					return tErr
				}
				err := streamToEncoder(tCtx, te, false, func() int64 { return cw.wrote })
				tarGenerationErr = err
				return err
			},
		})
		res.BytesDelivered = cw.wrote
		if fErr == nil && tarGenerationErr == nil {
			return res, nil
		}
		// Preserve program refusal, capability unavailable, cancellation, or specific source/output cause.
		if fErr != nil && (errors.Is(fErr, transport.ErrProgramRefused) || errors.Is(fErr, object.ErrCapabilityUnavailable)) {
			return res, fErr
		}
		if ctx.Err() != nil && (errors.Is(fErr, context.Canceled) || errors.Is(fErr, context.DeadlineExceeded) || errors.Is(tarGenerationErr, context.Canceled) || errors.Is(tarGenerationErr, context.DeadlineExceeded)) {
			return res, wrapPartialFailure("cancel", cw.wrote, res.CompletedEntries, nil, ctx.Err())
		}
		if tarGenerationErr != nil && !errors.Is(tarGenerationErr, ErrStorageFailure) {
			return res, wrapPartialFailure("source", cw.wrote, res.CompletedEntries, nil, tarGenerationErr)
		}
		var aff *FilterFailedError
		if errors.As(fErr, &aff) {
			aff.BytesDelivered = cw.wrote
			aff.CompletedEntries = slices.Clone(res.CompletedEntries)
			return res, aff
		}
		cause := fErr
		if cause == nil {
			cause = tarGenerationErr
		}
		return res, &FilterFailedError{
			Filter:           res.FilterIdentity,
			Phase:            "filter",
			BytesDelivered:   cw.wrote,
			CompletedEntries: slices.Clone(res.CompletedEntries),
			Cause:            cause,
		}
	}

	enc, closeComp, err := buildInProcessEncoder(cw, kind, opts)
	if err != nil {
		return res, err
	}
	if err := streamToEncoder(ctx, enc, kind == "zip", func() int64 { return cw.wrote }); err != nil {
		res.BytesDelivered = cw.wrote
		return res, err
	}
	if closeComp != nil {
		if err := closeComp(); err != nil {
			res.BytesDelivered = cw.wrote
			return res, wrapPartialFailure("compress-close", cw.wrote, res.CompletedEntries, nil, err)
		}
	}
	res.BytesDelivered = cw.wrote
	return res, nil
}
