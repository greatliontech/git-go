package content

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
)

// Options configures byte and blob content comparison without consulting
// ambient configuration. Zero values represent literal off/zero/unset states
// (so BinarySizeThreshold == 0 classifies every nonempty automatic input as
// binary and empty input as text); use DefaultOptions for standard defaults.
type Options struct {
	Lines               lines.Options
	OldPath             string
	NewPath             string
	ForceText           bool
	BinarySizeThreshold int64
	BinaryClassifier    diff.BinaryClassifier
	Profiles            ProfileResolver
	ConfiguredAlgorithm lines.Algorithm
	ExplicitFuncname    *FuncnamePattern
	IgnoreLinePatterns  []string
	Locale              string
	RegexCompiler       regex.Compiler
	AllowTextconv       bool
	AllowProgramExec    bool
}

// DefaultOptions returns Options populated with default line-comparison
// settings and diff.DefaultBinarySizeThreshold (512 MiB). Lines.Algorithm is
// left nil so ResolveEffectiveAlgorithm honors explicit caller Lines.Algorithm
// over PathProfile.Algorithm, ConfiguredAlgorithm, and the Myers default.
func DefaultOptions() Options {
	lineOpts := lines.DefaultOptions()
	lineOpts.Algorithm = nil
	return Options{
		Lines:               lineOpts,
		BinarySizeThreshold: diff.DefaultBinarySizeThreshold,
	}
}

// SideLoadOptions configures LoadSideContent for patch, stat, and whitespace
// comparison pipelines.
type SideLoadOptions struct {
	Source           diff.ContentSource
	Content          Options
	InboundConverter diff.InboundConverter
	WorktreeSide     bool
	ForceReadBinary  bool
}

// DefaultSideLoadOptions returns [SideLoadOptions] populated with standard
// content and line-comparison defaults.
func DefaultSideLoadOptions() SideLoadOptions {
	return SideLoadOptions{
		Content: DefaultOptions(),
	}
}

// LoadedSide holds the size-admitted, optionally inbound-normalized and
// textconv-converted content and binary classification for one comparison side.
type LoadedSide struct {
	RawBytes         []byte
	RawLoaded        bool
	TextBytes        []byte
	Size             uint64
	IsBinary         bool
	TextConverted    bool
	InboundConverted bool
}

// ValidateContentWalkInput validates line and content options, rejects
// directory difference rows (object.ModeDir), compiles IgnoreLinePatterns (and
// ExplicitFuncname when checkExplicitFuncname is true), and enforces hash
// format and object ID checks via diff.ValidateDiffFormatsAndIDs ahead of
// cancellation and stream reads.
func ValidateContentWalkInput(
	ctx context.Context,
	diffs []diff.TreeDifference,
	contentOpts Options,
	source diff.ContentSource,
	expectedFmt object.Format,
	checkExplicitFuncname bool,
) ([]lines.LineMatcher, error) {
	if ctx == nil {
		panic("content: nil context.Context in ValidateContentWalkInput is misuse")
	}
	if err := lines.ValidateOptions(contentOpts.Lines); err != nil {
		var invLine *lines.InvalidLineOptionsError
		if errors.As(err, &invLine) {
			return nil, &WalkValidationError{
				Option:    invLine.Option,
				Role:      "lines_options",
				Value:     invLine.Value,
				Reason:    invLine.Reason,
				DiffIndex: -1,
				Cause:     err,
			}
		}
		return nil, err
	}
	if contentOpts.BinarySizeThreshold < 0 {
		val := fmt.Sprintf("%d", contentOpts.BinarySizeThreshold)
		return nil, &WalkValidationError{
			Option:    "BinarySizeThreshold",
			Role:      "content_options",
			Value:     val,
			Reason:    "binary size threshold must be non-negative",
			DiffIndex: -1,
			Cause: &lines.InvalidLineOptionsError{
				Option: "BinarySizeThreshold",
				Value:  val,
				Reason: "binary size threshold must be non-negative",
			},
		}
	}

	for i, d := range diffs {
		if (d.Old.Present && d.Old.Mode == object.ModeDir) || (d.New.Present && d.New.Mode == object.ModeDir) {
			return nil, &WalkValidationError{
				Option:    fmt.Sprintf("Diffs[%d]", i),
				Role:      "nondirectory",
				Value:     diff.EffectivePath(d),
				Reason:    "directory difference rows are not permitted",
				DiffIndex: i,
			}
		}
	}

	if fn, ok := contentOpts.RegexCompiler.(regex.CompilerFunc); ok && fn == nil {
		contentOpts.RegexCompiler = nil
	}
	validateCtx := context.Background()
	if ctx.Err() == nil {
		validateCtx = ctx
	}
	var compiledIgnore []lines.LineMatcher
	if len(contentOpts.IgnoreLinePatterns) > 0 {
		matchers, err := CompileLineMatchers(validateCtx, contentOpts.RegexCompiler, contentOpts.IgnoreLinePatterns, contentOpts.Locale)
		if err != nil {
			return nil, err
		}
		compiledIgnore = matchers
	}
	if checkExplicitFuncname && contentOpts.ExplicitFuncname != nil {
		if _, err := CompileFuncname(validateCtx, contentOpts.RegexCompiler, *contentOpts.ExplicitFuncname, contentOpts.Locale); err != nil {
			return nil, err
		}
	}

	if err := diff.ValidateDiffFormatsAndIDs(diffs, source, expectedFmt); err != nil {
		return nil, err
	}
	return compiledIgnore, nil
}

// LoadSideContent loads, size-admits, inbound-normalizes, text-converts, and
// classifies side under profile and opts, calling Blob.Size before Blob.Open
// and peeking only the initial 8,000 bytes before reading the rest of a large
// automatic blob stream.
func LoadSideContent(ctx context.Context, isNew bool, side diff.Side, profile PathProfile, opts SideLoadOptions) (LoadedSide, error) {
	if ctx == nil {
		panic("content: nil context.Context in LoadSideContent is misuse")
	}
	if err := lines.ValidateOptions(opts.Content.Lines); err != nil {
		return LoadedSide{}, err
	}
	if opts.Content.BinarySizeThreshold < 0 {
		return LoadedSide{}, &lines.InvalidLineOptionsError{
			Option: "BinarySizeThreshold",
			Value:  fmt.Sprintf("%d", opts.Content.BinarySizeThreshold),
			Reason: "binary size threshold must be non-negative",
		}
	}
	loaded, _, err := loadResolvedSide(ctx, isNew, side, nil, profile, opts)
	return loaded, err
}

func loadResolvedSide(
	ctx context.Context,
	isNew bool,
	side diff.Side,
	explicitBlob object.Blob,
	profile PathProfile,
	opts SideLoadOptions,
) (LoadedSide, object.ID, error) {
	if !side.Present {
		return LoadedSide{RawLoaded: true}, object.ID{}, nil
	}
	if err := ctx.Err(); err != nil {
		return LoadedSide{}, object.ID{}, err
	}
	if fn, ok := opts.InboundConverter.(diff.InboundConverterFunc); ok && fn == nil {
		opts.InboundConverter = nil
	}
	if fn, ok := opts.Content.BinaryClassifier.(diff.BinaryClassifierFunc); ok && fn == nil {
		opts.Content.BinaryClassifier = nil
	}
	if fn, ok := opts.Content.Profiles.(ProfileResolverFunc); ok && fn == nil {
		opts.Content.Profiles = nil
	}
	if fn, ok := opts.Content.RegexCompiler.(regex.CompilerFunc); ok && fn == nil {
		opts.Content.RegexCompiler = nil
	}

	threshold := uint64(opts.Content.BinarySizeThreshold)
	classifier := opts.Content.BinaryClassifier
	if classifier == nil {
		classifier = diff.GitBinaryClassifier(opts.Content.BinarySizeThreshold)
	}

	isSymlink := side.Mode == object.ModeSymlink
	allowTC := opts.Content.AllowTextconv && !isSymlink
	hasActiveTC := allowTC && profile.Textconv != nil
	forcedText := opts.Content.ForceText || profile.Binary == diff.BinaryText
	hasWorktreeInbound := opts.WorktreeSide && opts.InboundConverter != nil && !isSymlink && diff.IsRegularOrExecutableMode(side.Mode)
	allowProgExec := opts.Content.AllowProgramExec

	sideCtx := diff.WithSideDirection(ctx, isNew)
	var (
		raw          []byte
		origMetaSize uint64
		resolvedBlob object.Blob
		resolvedID   object.ID
	)

	if explicitBlob != nil || opts.Source == nil {
		b, id, err := resolveInlineSideBlobForLoad(side, explicitBlob)
		if err != nil {
			return LoadedSide{}, object.ID{}, err
		}
		sz, err := b.Size(ctx)
		if err != nil {
			return LoadedSide{}, object.ID{}, object.AttachSourceErrorID(id, err)
		}
		resolvedBlob = b
		resolvedID = id
		origMetaSize = sz
	} else {
		sz, err := opts.Source.Size(sideCtx, side)
		if err != nil {
			return LoadedSide{}, object.ID{}, err
		}
		resolvedID = side.ID
		origMetaSize = sz
	}

	// Pre-conversion binary admission: explicit BinaryBinary and built-in original
	// metadata size > threshold (when no custom BinaryClassifier overrides it)
	// classify the side as binary BEFORE opening content streams or running
	// worktree InboundConverter.
	preClassifiedBinary := !hasActiveTC && !forcedText &&
		(profile.Binary == diff.BinaryBinary || (opts.Content.BinaryClassifier == nil && origMetaSize > threshold))
	if preClassifiedBinary {
		if !opts.ForceReadBinary {
			return LoadedSide{
				Size:     origMetaSize,
				IsBinary: true,
			}, resolvedID, nil
		}
		if resolvedBlob != nil {
			data, rErr := readBlobStreamWithID(ctx, resolvedBlob, resolvedID, origMetaSize)
			if rErr != nil {
				return LoadedSide{}, object.ID{}, rErr
			}
			raw = data
		} else {
			data, rErr := opts.Source.Read(sideCtx, side)
			if rErr != nil {
				return LoadedSide{}, object.ID{}, rErr
			}
			raw = data
		}
		size := origMetaSize
		inboundConverted := false
		if hasWorktreeInbound {
			converted, changed, convErr := opts.InboundConverter.ConvertToGit(ctx, side.Path, raw)
			if convErr != nil {
				return LoadedSide{}, object.ID{}, convErr
			}
			raw = converted
			size = uint64(len(raw))
			inboundConverted = changed
		}
		return LoadedSide{
			RawBytes:         raw,
			RawLoaded:        true,
			Size:             size,
			IsBinary:         true,
			InboundConverted: inboundConverted,
		}, resolvedID, nil
	}

	// Automatic binary peek on >8000-byte blob streams: inspect the initial
	// 8,000 bytes before reading the remainder of the stream.
	if !hasActiveTC && !forcedText && !opts.ForceReadBinary && !hasWorktreeInbound && origMetaSize > diff.BinaryPrefixScanLen {
		if resolvedBlob != nil {
			loaded, err := peekAndLoadAutomaticBlob(ctx, resolvedBlob, resolvedID, origMetaSize, classifier)
			if err != nil {
				return LoadedSide{}, object.ID{}, err
			}
			return loaded, resolvedID, nil
		}
		if opener, ok := diff.UnwrapContentSourceAs[diff.SideOpener](opts.Source); ok {
			loaded, err := peekAndLoadAutomaticStream(sideCtx, opener, side, resolvedID, origMetaSize, classifier)
			if err != nil {
				return LoadedSide{}, object.ID{}, err
			}
			return loaded, resolvedID, nil
		}
	}

	if resolvedBlob != nil {
		data, rErr := readBlobStreamWithID(ctx, resolvedBlob, resolvedID, origMetaSize)
		if rErr != nil {
			return LoadedSide{}, object.ID{}, rErr
		}
		raw = data
	} else {
		data, rErr := opts.Source.Read(sideCtx, side)
		if rErr != nil {
			return LoadedSide{}, object.ID{}, rErr
		}
		raw = data
		if origMetaSize == 0 && len(raw) > 0 {
			origMetaSize = uint64(len(raw))
		}
	}

	size := origMetaSize
	inboundConverted := false
	if hasWorktreeInbound {
		converted, changed, convErr := opts.InboundConverter.ConvertToGit(ctx, side.Path, raw)
		if convErr != nil {
			return LoadedSide{}, object.ID{}, convErr
		}
		raw = converted
		size = uint64(len(raw))
		inboundConverted = changed
	}

	if hasActiveTC {
		tcID := side.ID
		if tcID.IsAbsent() {
			tcID = resolvedID
		}
		converted, convErr := profile.Textconv(ctx, TextconvInput{
			Path:             side.Path,
			SideID:           tcID,
			Content:          raw,
			AllowProgramExec: allowProgExec,
		})
		if convErr != nil {
			return LoadedSide{}, object.ID{}, convErr
		}
		return LoadedSide{
			RawBytes:         raw,
			RawLoaded:        true,
			TextBytes:        converted,
			Size:             size,
			IsBinary:         false,
			TextConverted:    true,
			InboundConverted: inboundConverted,
		}, resolvedID, nil
	}

	if forcedText {
		return LoadedSide{
			RawBytes:         raw,
			RawLoaded:        true,
			TextBytes:        raw,
			Size:             size,
			IsBinary:         false,
			InboundConverted: inboundConverted,
		}, resolvedID, nil
	}

	prefix := raw
	if len(prefix) > diff.BinaryPrefixScanLen {
		prefix = prefix[:diff.BinaryPrefixScanLen]
	}
	// Pass origMetaSize (pre-conversion metadata size) so an expanding
	// InboundConverter cannot alter the BinarySizeThreshold decision.
	bin, err := classifier.IsBinary(ctx, origMetaSize, prefix)
	if err != nil {
		return LoadedSide{}, object.ID{}, err
	}
	var textBytes []byte
	if !bin {
		textBytes = raw
	}
	return LoadedSide{
		RawBytes:         raw,
		RawLoaded:        true,
		TextBytes:        textBytes,
		Size:             size,
		IsBinary:         bin,
		InboundConverted: inboundConverted,
	}, resolvedID, nil
}

func peekAndLoadAutomaticBlob(
	ctx context.Context,
	blob object.Blob,
	fallbackID object.ID,
	origMetaSize uint64,
	classifier diff.BinaryClassifier,
) (LoadedSide, error) {
	if err := ctx.Err(); err != nil {
		return LoadedSide{}, err
	}
	id := blob.ID()
	if id.IsAbsent() {
		id = fallbackID
	}
	rc, err := blob.Open(ctx)
	if err != nil {
		return LoadedSide{}, object.AttachSourceErrorID(id, err)
	}
	return peekAndLoadFromReadCloser(ctx, rc, id, origMetaSize, classifier)
}

func peekAndLoadAutomaticStream(
	ctx context.Context,
	opener diff.SideOpener,
	side diff.Side,
	fallbackID object.ID,
	origMetaSize uint64,
	classifier diff.BinaryClassifier,
) (LoadedSide, error) {
	if err := ctx.Err(); err != nil {
		return LoadedSide{}, err
	}
	rc, openedSize, err := opener.Open(ctx, side)
	if err != nil {
		return LoadedSide{}, err
	}
	if openedSize > 0 {
		origMetaSize = openedSize
	}
	return peekAndLoadFromReadCloser(ctx, rc, fallbackID, origMetaSize, classifier)
}

func peekAndLoadFromReadCloser(
	ctx context.Context,
	rc io.ReadCloser,
	id object.ID,
	origMetaSize uint64,
	classifier diff.BinaryClassifier,
) (LoadedSide, error) {
	peekLen := diff.BinaryPrefixScanLen
	if origMetaSize < diff.BinaryPrefixScanLen {
		peekLen = int(origMetaSize)
	}
	if peekLen == 0 {
		bin, err := classifier.IsBinary(ctx, 0, nil)
		closeErr := rc.Close()
		if err != nil {
			return LoadedSide{}, err
		}
		if closeErr != nil {
			return LoadedSide{}, object.AttachSourceErrorID(id, closeErr)
		}
		if bin {
			return LoadedSide{Size: 0, IsBinary: true}, nil
		}
		return LoadedSide{RawBytes: []byte{}, RawLoaded: true, TextBytes: []byte{}, Size: 0}, nil
	}
	prefix := make([]byte, peekLen)
	n, readErr := io.ReadFull(rc, prefix)
	if readErr != nil {
		closeErr := rc.Close()
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			return LoadedSide{}, &object.CorruptError{
				ID:     id,
				Detail: fmt.Sprintf("blob stream ended after %d bytes, declared size %d", n, origMetaSize),
			}
		}
		return LoadedSide{}, object.AttachSourceErrorID(id, errors.Join(readErr, closeErr))
	}

	bin, err := classifier.IsBinary(ctx, origMetaSize, prefix)
	if err != nil {
		_ = rc.Close()
		return LoadedSide{}, err
	}
	if bin {
		if closeErr := rc.Close(); closeErr != nil {
			return LoadedSide{}, object.AttachSourceErrorID(id, closeErr)
		}
		return LoadedSide{
			Size:     origMetaSize,
			IsBinary: true,
		}, nil
	}

	rest, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return LoadedSide{}, object.AttachSourceErrorID(id, err)
	}
	full := make([]byte, len(prefix)+len(rest))
	copy(full, prefix)
	copy(full[len(prefix):], rest)
	if uint64(len(full)) != origMetaSize {
		return LoadedSide{}, &object.CorruptError{
			ID:     id,
			Detail: fmt.Sprintf("blob stream length %d does not match declared size %d", len(full), origMetaSize),
		}
	}
	return LoadedSide{
		RawBytes:  full,
		RawLoaded: true,
		TextBytes: full,
		Size:      origMetaSize,
		IsBinary:  false,
	}, nil
}

func resolveInlineSideBlobForLoad(
	side diff.Side,
	explicitBlob object.Blob,
) (object.Blob, object.ID, error) {
	if explicitBlob != nil {
		id := explicitBlob.ID()
		if id.IsAbsent() {
			id = side.ID
		}
		if explicitBlob.Kind() != object.KindBlob {
			return nil, object.ID{}, &object.UnexpectedObjectTypeError{
				ID:       id,
				Expected: object.KindBlob,
				Actual:   explicitBlob.Kind(),
			}
		}
		return explicitBlob, id, nil
	}
	if side.Entry != nil {
		if obj, ok := side.Entry.Object(); ok && obj != nil {
			id := obj.ID()
			if id.IsAbsent() {
				id = side.ID
			}
			if obj.Kind() != object.KindBlob {
				return nil, object.ID{}, &object.UnexpectedObjectTypeError{
					ID:       id,
					Expected: object.KindBlob,
					Actual:   obj.Kind(),
				}
			}
			return obj, id, nil
		}
	}
	return nil, object.ID{}, &diff.InvalidComparisonOptionsError{
		Option: "Source",
		Value:  side.Path,
		Reason: "diff.ContentSource is required to load side content",
	}
}

func readBlobStreamWithID(ctx context.Context, blob object.Blob, fallbackID object.ID, expectedSize uint64) ([]byte, error) {
	return diff.ReadBlobStreamWithID(ctx, blob, fallbackID, expectedSize)
}
