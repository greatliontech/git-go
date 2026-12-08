package content

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
)

// StatEntry holds the computed diffstat / numstat summary data for a single
// changed file pair.
type StatEntry struct {
	OldPath       string
	NewPath       string
	Status        diff.Status
	OldMode       object.Mode
	NewMode       object.Mode
	Score         diff.Score
	IsRenamed     bool
	IsInteresting bool
	IsUnmerged    bool
	IsBinary      bool
	Added         uint64
	Deleted       uint64
}

// StatSummary holds the ordered list of StatEntry items and aggregate file,
// insertion, and deletion counts.
type StatSummary struct {
	Entries      []StatEntry
	FilesChanged int
	Insertions   uint64
	Deletions    uint64
}

// StatOptions configures diffstat / numstat summary derivation. Zero values
// represent literal zero/off settings; use DefaultStatOptions for standard
// defaults.
type StatOptions struct {
	RelativePrefix   string
	Source           diff.ContentSource
	Content          Options
	InboundConverter diff.InboundConverter
	WorktreeOldSide  bool
	WorktreeNewSide  bool
}

// DefaultStatOptions returns StatOptions populated with standard content and
// line-comparison defaults.
func DefaultStatOptions() StatOptions {
	return StatOptions{
		Content: DefaultOptions(),
	}
}

// ComputeStat derives diffstat / numstat summary data over pairs.
func ComputeStat(ctx context.Context, pairs []diff.TreeDifference, opts StatOptions) (StatSummary, error) {
	if ctx == nil {
		panic("content: nil context.Context in ComputeStat is misuse")
	}
	compiledIgnore, err := validateStatInputs(ctx, pairs, opts.Content, opts.Source)
	if err != nil {
		return StatSummary{}, err
	}
	if err := ctx.Err(); err != nil {
		return StatSummary{}, err
	}

	contentOpts := opts.Content
	// diffstat classifies original comparison content without text conversion and
	// without --text / -a (ForceText), while honoring diff attributes and driver
	// binary settings.
	contentOpts.ForceText = false
	contentOpts.AllowTextconv = false

	loadOpts := SideLoadOptions{
		Source:           opts.Source,
		Content:          contentOpts,
		InboundConverter: opts.InboundConverter,
	}

	var entries []StatEntry
	for _, pair := range pairs {
		if err := ctx.Err(); err != nil {
			return StatSummary{}, err
		}

		entry, keep, err := computeOneStatEntry(ctx, pair, opts, contentOpts, loadOpts, compiledIgnore)
		if err != nil {
			return StatSummary{}, err
		}
		if keep {
			entries = append(entries, entry)
		}
	}

	filesChanged := len(entries)
	var insertions, deletions uint64
	for _, e := range entries {
		if e.IsUnmerged || (!e.IsInteresting && e.Added+e.Deleted == 0) {
			filesChanged--
			continue
		}
		if !e.IsBinary {
			insertions += e.Added
			deletions += e.Deleted
		}
	}

	return StatSummary{
		Entries:      entries,
		FilesChanged: filesChanged,
		Insertions:   insertions,
		Deletions:    deletions,
	}, nil
}

func computeOneStatEntry(
	ctx context.Context,
	pair diff.TreeDifference,
	opts StatOptions,
	contentOpts Options,
	loadOpts SideLoadOptions,
	compiledIgnore []lines.LineMatcher,
) (StatEntry, bool, error) {
	isUnmerged := pair.Status == diff.StatusUnmerged || (!pair.Old.Present && !pair.New.Present)
	if isUnmerged {
		path := pair.Old.Path
		if path == "" {
			path = pair.New.Path
		}
		path = diff.StripRelativePrefix(path, opts.RelativePrefix)
		return StatEntry{
			OldPath:       path,
			NewPath:       path,
			Status:        pair.Status,
			IsInteresting: pair.Status != diff.StatusUnknown,
			IsUnmerged:    true,
		}, true, nil
	}

	rawOldPath := pair.Old.Path
	if !pair.Old.Present || rawOldPath == "" {
		rawOldPath = pair.New.Path
	}
	rawNewPath := pair.New.Path
	if !pair.New.Present || rawNewPath == "" {
		rawNewPath = rawOldPath
	}

	attrProf, err := ResolveSideProfile(ctx, contentOpts.Profiles, rawOldPath)
	if err != nil {
		return StatEntry{}, false, err
	}
	oldProf := attrProf
	newProf := attrProf
	if rawNewPath != rawOldPath {
		newProf, err = ResolveSideProfile(ctx, contentOpts.Profiles, rawNewPath)
		if err != nil {
			return StatEntry{}, false, err
		}
	}

	nameA := diff.StripRelativePrefix(rawOldPath, opts.RelativePrefix)
	effNew := nameA
	isRenamed := rawOldPath != rawNewPath
	if isRenamed {
		effNew = diff.StripRelativePrefix(rawNewPath, opts.RelativePrefix)
	}

	entry := StatEntry{
		OldPath:       nameA,
		NewPath:       effNew,
		Status:        pair.Status,
		OldMode:       pair.Old.Mode,
		NewMode:       pair.New.Mode,
		Score:         pair.Score,
		IsRenamed:     isRenamed,
		IsInteresting: pair.Status != diff.StatusUnknown,
	}

	completeRewrite := (pair.Status == diff.StatusModified || pair.Status == diff.StatusBroken) &&
		(pair.Score.Value > 0 || pair.Score.Provenance != diff.ScoreProvenanceNone)
	mayDiffer := !(pair.Old.Present && pair.New.Present && pair.Old.ID.IsSet() && !pair.Old.ID.IsAbsent() && pair.Old.ID == pair.New.ID)

	oldLoadOpts := loadOpts
	oldLoadOpts.WorktreeSide = opts.WorktreeOldSide
	newLoadOpts := loadOpts
	newLoadOpts.WorktreeSide = opts.WorktreeNewSide

	// Fast path for identical-OID pairs on content-addressed sources (exact
	// renames, exact copies, chmod): classify binary via metadata size + at most
	// an 8,000-byte prefix peek without buffering full text payloads into memory.
	if !mayDiffer && !completeRewrite && !opts.WorktreeOldSide && !opts.WorktreeNewSide && isObjectAddressedSource(opts.Source) {
		oldBin, err := classifyStatSideBinaryOnly(ctx, false, pair.Old, oldProf, oldLoadOpts)
		if err != nil {
			return StatEntry{}, false, err
		}
		newBin := oldBin
		canReuseOld := oldProf.Binary == newProf.Binary &&
			(pair.Old.Mode == object.ModeGitlink) == (pair.New.Mode == object.ModeGitlink) &&
			!hasInlineEntryObject(pair.Old.Entry) &&
			!hasInlineEntryObject(pair.New.Entry)
		if !canReuseOld {
			newBin, err = classifyStatSideBinaryOnly(ctx, true, pair.New, newProf, newLoadOpts)
			if err != nil {
				return StatEntry{}, false, err
			}
		}
		entry.IsBinary = oldBin || newBin
		return entry, true, nil
	}

	oldLoaded, err := loadStatSide(ctx, false, pair.Old, oldProf, oldLoadOpts)
	if err != nil {
		return StatEntry{}, false, err
	}
	newLoaded, err := loadStatSide(ctx, true, pair.New, newProf, newLoadOpts)
	if err != nil {
		return StatEntry{}, false, err
	}

	if oldLoaded.IsBinary || newLoaded.IsBinary {
		entry.IsBinary = true
		if mayDiffer {
			entry.Added = newLoaded.Size
			entry.Deleted = oldLoaded.Size
		}
		return entry, true, nil
	}

	if completeRewrite {
		entry.Deleted = uint64(countStatLines(oldLoaded.RawBytes))
		entry.Added = uint64(countStatLines(newLoaded.RawBytes))
		return entry, true, nil
	}

	if mayDiffer {
		lineOpts := contentOpts.Lines
		lineOpts.Algorithm, _ = ResolveEffectiveAlgorithm(
			contentOpts.Lines.Algorithm,
			attrProf.Algorithm,
			contentOpts.ConfiguredAlgorithm,
		)
		if len(compiledIgnore) > 0 {
			combined := make([]lines.LineMatcher, 0, len(lineOpts.IgnoreLines)+len(compiledIgnore))
			combined = append(combined, lineOpts.IgnoreLines...)
			combined = append(combined, compiledIgnore...)
			lineOpts.IgnoreLines = combined
		}
		lineOpts.FunctionContext = false
		lineOpts.Funcname = nil

		lineRes, err := lines.CompareBytes(ctx, oldLoaded.RawBytes, newLoaded.RawBytes, lineOpts)
		if err != nil {
			return StatEntry{}, false, err
		}
		for _, h := range lineRes.Hunks {
			for _, hl := range h.Lines {
				switch hl.Kind {
				case lines.HunkLineAdded:
					entry.Added++
				case lines.HunkLineRemoved:
					entry.Deleted++
				}
			}
		}

		// Omit diffstats of modified files where nothing changed and modes are equal.
		if pair.Old.Present && pair.New.Present &&
			pair.Status == diff.StatusModified &&
			entry.Added == 0 && entry.Deleted == 0 &&
			pair.Old.Mode == pair.New.Mode {
			return StatEntry{}, false, nil
		}
	}

	return entry, true, nil
}

func isObjectAddressedSource(src diff.ContentSource) bool {
	if src == nil {
		return true
	}
	_, ok := diff.UnwrapContentSourceAs[interface{ UnwrapDecorator() any }](src)
	return ok
}

func hasInlineEntryObject(e object.Entry) bool {
	if e == nil {
		return false
	}
	_, ok := e.Object()
	return ok
}

func countStatLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func validateStatInputs(
	ctx context.Context,
	diffs []diff.TreeDifference,
	contentOpts Options,
	source diff.ContentSource,
) ([]lines.LineMatcher, error) {
	compiledIgnore, err := ValidateContentWalkInput(ctx, diffs, contentOpts, source, 0, false)
	if err != nil {
		var cwErr *WalkValidationError
		if errors.As(err, &cwErr) {
			return nil, &InvalidStatOptionsError{
				Option: cwErr.Option,
				Role:   cwErr.Role,
				Value:  cwErr.Value,
				Reason: cwErr.Reason,
				Cause:  cwErr.Cause,
			}
		}
		return nil, err
	}
	return compiledIgnore, nil
}

func mapLoadSideError(err error) error {
	if err == nil {
		return nil
	}
	var invComp *diff.InvalidComparisonOptionsError
	if errors.As(err, &invComp) {
		role := "content_options"
		if invComp.Option == "Source" {
			role = "content_source"
		}
		return &InvalidStatOptionsError{
			Option: invComp.Option,
			Role:   role,
			Value:  invComp.Value,
			Reason: invComp.Reason,
		}
	}
	var capErr *diff.CapabilityUnavailableError
	if errors.As(err, &capErr) && capErr.Capability == "content_source" {
		return &InvalidStatOptionsError{
			Option: "Source",
			Role:   "content_source",
			Reason: capErr.Reason,
		}
	}
	return err
}

func classifyStatSideBinaryOnly(
	ctx context.Context,
	isNew bool,
	side diff.Side,
	profile PathProfile,
	loadOpts SideLoadOptions,
) (bool, error) {
	if !side.Present {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if side.Mode == object.ModeGitlink {
		return !loadOpts.Content.ForceText && profile.Binary == diff.BinaryBinary, nil
	}

	classifier := loadOpts.Content.BinaryClassifier
	if fn, ok := classifier.(diff.BinaryClassifierFunc); ok && fn == nil {
		classifier = nil
	}
	threshold := uint64(loadOpts.Content.BinarySizeThreshold)
	effClassifier := classifier
	if effClassifier == nil {
		effClassifier = diff.GitBinaryClassifier(loadOpts.Content.BinarySizeThreshold)
	}

	sideCtx := diff.WithSideDirection(ctx, isNew)
	var (
		origMetaSize uint64
		resolvedBlob object.Blob
		resolvedID   object.ID
	)
	if loadOpts.Source == nil {
		b, id, err := resolveInlineSideBlobForLoad(side, nil)
		if err != nil {
			return false, mapLoadSideError(err)
		}
		sz, err := b.Size(ctx)
		if err != nil {
			return false, object.AttachSourceErrorID(id, err)
		}
		resolvedBlob = b
		resolvedID = id
		origMetaSize = sz
	} else {
		sz, err := loadOpts.Source.Size(sideCtx, side)
		if err != nil {
			return false, mapLoadSideError(err)
		}
		resolvedID = side.ID
		origMetaSize = sz
	}

	if loadOpts.Content.ForceText || profile.Binary == diff.BinaryText {
		return false, nil
	}
	if profile.Binary == diff.BinaryBinary || (classifier == nil && origMetaSize > threshold) {
		return true, nil
	}
	_, hasOpener := diff.UnwrapContentSourceAs[diff.SideOpener](loadOpts.Source)
	if origMetaSize == 0 && (resolvedBlob != nil || hasOpener) {
		return effClassifier.IsBinary(ctx, 0, nil)
	}

	peekLen := int(min(origMetaSize, diff.BinaryPrefixScanLen))
	if resolvedBlob != nil {
		rc, err := resolvedBlob.Open(ctx)
		if err != nil {
			return false, object.AttachSourceErrorID(resolvedID, err)
		}
		prefix := make([]byte, peekLen)
		n, readErr := io.ReadFull(rc, prefix)
		closeErr := rc.Close()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				return false, &object.CorruptError{
					ID:     resolvedID,
					Detail: fmt.Sprintf("blob stream ended after %d bytes, declared size %d", n, origMetaSize),
				}
			}
			return false, object.AttachSourceErrorID(resolvedID, errors.Join(readErr, closeErr))
		}
		if closeErr != nil {
			return false, object.AttachSourceErrorID(resolvedID, closeErr)
		}
		return effClassifier.IsBinary(ctx, origMetaSize, prefix)
	}
	if opener, ok := diff.UnwrapContentSourceAs[diff.SideOpener](loadOpts.Source); ok {
		rc, openedSz, err := opener.Open(sideCtx, side)
		if err != nil {
			return false, mapLoadSideError(err)
		}
		if openedSz > 0 {
			origMetaSize = openedSz
			peekLen = int(min(origMetaSize, diff.BinaryPrefixScanLen))
		}
		prefix := make([]byte, peekLen)
		n, readErr := io.ReadFull(rc, prefix)
		closeErr := rc.Close()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				return false, &object.CorruptError{
					ID:     resolvedID,
					Detail: fmt.Sprintf("blob stream ended after %d bytes, declared size %d", n, origMetaSize),
				}
			}
			return false, object.AttachSourceErrorID(resolvedID, errors.Join(readErr, closeErr))
		}
		if closeErr != nil {
			return false, object.AttachSourceErrorID(resolvedID, closeErr)
		}
		return effClassifier.IsBinary(ctx, origMetaSize, prefix)
	}

	raw, err := loadOpts.Source.Read(sideCtx, side)
	if err != nil {
		return false, mapLoadSideError(err)
	}
	if origMetaSize == 0 && len(raw) > 0 {
		origMetaSize = uint64(len(raw))
	}
	if len(raw) > diff.BinaryPrefixScanLen {
		raw = raw[:diff.BinaryPrefixScanLen]
	}
	return effClassifier.IsBinary(ctx, origMetaSize, raw)
}

func loadStatSide(
	ctx context.Context,
	isNew bool,
	side diff.Side,
	profile PathProfile,
	loadOpts SideLoadOptions,
) (LoadedSide, error) {
	if side.Present && side.Mode == object.ModeGitlink {
		if err := ctx.Err(); err != nil {
			return LoadedSide{}, err
		}
		raw := []byte("Subproject commit " + side.ID.String() + "\n")
		isBin := !loadOpts.Content.ForceText && profile.Binary == diff.BinaryBinary
		var textBytes []byte
		if !isBin {
			textBytes = raw
		}
		return LoadedSide{
			RawBytes:  raw,
			RawLoaded: true,
			TextBytes: textBytes,
			Size:      uint64(len(raw)),
			IsBinary:  isBin,
		}, nil
	}
	loaded, err := LoadSideContent(ctx, isNew, side, profile, loadOpts)
	if err != nil {
		return LoadedSide{}, mapLoadSideError(err)
	}
	return loaded, nil
}
