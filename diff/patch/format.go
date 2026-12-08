package patch

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"weak"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
)

const (
	// DefaultSrcPrefix is Git's default source prefix ("a/").
	DefaultSrcPrefix = "a/"
	// DefaultDstPrefix is Git's default destination prefix ("b/").
	DefaultDstPrefix = "b/"
	// NoNewlineMarker is the LF-terminated marker emitted after a hunk body record
	// that lacks a terminal LF.
	NoNewlineMarker = "\\ No newline at end of file\n"
)

func wrapPatchAbbrevError(err error) error {
	if err == nil {
		return nil
	}
	var ae *object.InvalidAbbrevOptionsError
	if errors.As(err, &ae) {
		return &InvalidPatchOptionsError{
			Option: "Abbrev",
			Role:   "patch_format",
			Value:  ae.Value,
			Reason: ae.Reason,
			Cause:  err,
		}
	}
	return err
}

// RenderOptions configures patch wire rendering without consulting ambient
// configuration. Zero values represent literal empty/off/zero states
// (SrcPrefix: "", DstPrefix: "", QuotePath: false, CompressionLevel: 0); use
// DefaultRenderOptions for Git's standard defaults.
type RenderOptions struct {
	Format             object.Format
	SrcPrefix          string
	DstPrefix          string
	RelativePrefix     string
	QuotePath          bool
	SuppressBlankEmpty bool
	FullIndex          bool
	BinaryPayload      bool
	CompressionLevel   int
	Abbreviator        object.IDAbbreviator
	AbbrevLen          int
	ScoreConverter     diff.ScoreConverter
}

// DefaultRenderOptions returns RenderOptions populated with Git's standard
// rendering defaults ("a/", "b/", QuotePath: true, CompressionLevel: 1).
func DefaultRenderOptions() RenderOptions {
	return RenderOptions{
		SrcPrefix:        DefaultSrcPrefix,
		DstPrefix:        DefaultDstPrefix,
		QuotePath:        true,
		CompressionLevel: DefaultBinaryCompressionLevel,
	}
}

type resolvedRenderConfig struct {
	format             object.Format
	srcPrefix          string
	dstPrefix          string
	relativePrefix     string
	quotePath          bool
	suppressBlankEmpty bool
	fullIndex          bool
	binaryPayload      bool
	compressionLevel   int
	abbreviator        object.IDAbbreviator
	abbrevLen          int
	scoreConverter     diff.ScoreConverter
}

func validatePrefixOption(optionName, val string) error {
	if strings.IndexByte(val, 0) >= 0 || strings.IndexByte(val, '\n') >= 0 {
		return &InvalidPatchOptionsError{
			Option: optionName,
			Role:   "prefix",
			Value:  val,
			Reason: "prefix must not contain NUL or LF",
		}
	}
	return nil
}

func resolveRenderOptions(opts RenderOptions) (resolvedRenderConfig, error) {
	if err := validatePrefixOption("SrcPrefix", opts.SrcPrefix); err != nil {
		return resolvedRenderConfig{}, err
	}
	if err := validatePrefixOption("DstPrefix", opts.DstPrefix); err != nil {
		return resolvedRenderConfig{}, err
	}
	if err := validatePrefixOption("RelativePrefix", opts.RelativePrefix); err != nil {
		return resolvedRenderConfig{}, err
	}

	if err := ValidateCompressionLevel(opts.CompressionLevel); err != nil {
		return resolvedRenderConfig{}, err
	}

	if opts.AbbrevLen != 0 {
		if err := wrapPatchAbbrevError(object.ValidateAbbrevLen(opts.AbbrevLen, opts.Format)); err != nil {
			return resolvedRenderConfig{}, err
		}
	}

	return resolvedRenderConfig{
		format:             opts.Format,
		srcPrefix:          opts.SrcPrefix,
		dstPrefix:          opts.DstPrefix,
		relativePrefix:     opts.RelativePrefix,
		quotePath:          opts.QuotePath,
		suppressBlankEmpty: opts.SuppressBlankEmpty,
		fullIndex:          opts.FullIndex,
		binaryPayload:      opts.BinaryPayload,
		compressionLevel:   opts.CompressionLevel,
		abbreviator:        opts.Abbreviator,
		abbrevLen:          opts.AbbrevLen,
		scoreConverter:     opts.ScoreConverter,
	}, nil
}

func resolvePairAbbrev(
	ctx context.Context,
	td diff.TreeDifference,
	cfg resolvedRenderConfig,
	forceFull bool,
	defaultFormat object.Format,
) (string, string, error) {
	full := cfg.fullIndex || forceFull
	oldAbbrev, err := object.AbbreviateWithLength(ctx, td.Old.ID, cfg.abbrevLen, full, cfg.abbreviator, defaultFormat)
	if err != nil {
		return "", "", wrapPatchAbbrevError(err)
	}
	newAbbrev, err := object.AbbreviateWithLength(ctx, td.New.ID, cfg.abbrevLen, full, cfg.abbreviator, defaultFormat)
	if err != nil {
		return "", "", wrapPatchAbbrevError(err)
	}
	return oldAbbrev, newAbbrev, nil
}

// Format renders p into patch wire bytes under opts. Unchanged wire patches
// parsed via Parse reproduce their exact original bytes, while newly
// constructed or modified patches use canonical generation.
func Format(ctx context.Context, p Patch, opts RenderOptions) ([]byte, error) {
	if ctx == nil {
		panic("patch: nil context.Context in Format is misuse")
	}
	if !opts.Format.Valid() && p.Format.Valid() {
		opts.Format = p.Format
	}
	cfg, err := resolveRenderOptions(opts)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	anyModified := p.FromWire && patchIsModified(p)
	if p.FromWire && !anyModified {
		if p.PreservedWireBytes != nil {
			if len(p.PreservedWireBytes) == 0 {
				return nil, nil
			}
			return slices.Clone(p.PreservedWireBytes), nil
		}
		total := len(p.LeadingText) + len(p.TrailingText)
		for i, fp := range p.Files {
			if fp.PreservedWire != nil {
				if i > 0 || p.LeadingText != fp.PreservedWire.LeadingText {
					total += len(fp.PreservedWire.LeadingText)
				}
				total += len(fp.PreservedWire.RawSection)
			}
		}
		if total == 0 {
			return nil, nil
		}
		out := make([]byte, 0, total)
		out = append(out, p.LeadingText...)
		for i, fp := range p.Files {
			if fp.PreservedWire != nil {
				if i > 0 || p.LeadingText != fp.PreservedWire.LeadingText {
					out = append(out, fp.PreservedWire.LeadingText...)
				}
				out = append(out, fp.PreservedWire.RawSection...)
			}
		}
		out = append(out, p.TrailingText...)
		return out, nil
	}

	if p.FromWire && anyModified {
		if err := validateModifiedWireMetadata(p, cfg); err != nil {
			return nil, err
		}
	}

	var dst []byte
	if capHint := approxPatchWireSize(p); capHint > 0 {
		dst = make([]byte, 0, capHint)
	}
	for _, fp := range p.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dst, err = appendFilePatch(ctx, dst, fp, opts, cfg)
		if err != nil {
			return nil, err
		}
	}
	if len(dst) == 0 {
		return nil, nil
	}
	return dst, nil
}

// WriteFormat renders p to w, ensuring that any failure mid-render returns the
// error without emitting subsequent sections or claiming success.
func WriteFormat(ctx context.Context, w io.Writer, p Patch, opts RenderOptions) error {
	if ctx == nil {
		panic("patch: nil context.Context in WriteFormat is misuse")
	}
	if !opts.Format.Valid() && p.Format.Valid() {
		opts.Format = p.Format
	}
	cfg, err := resolveRenderOptions(opts)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	anyModified := p.FromWire && patchIsModified(p)

	// Unchanged parsed wire data reproduces its original representation
	// byte-for-byte.
	if p.FromWire && !anyModified {
		if p.PreservedWireBytes != nil {
			_, err := w.Write(p.PreservedWireBytes)
			return err
		}
		var sb strings.Builder
		sb.WriteString(p.LeadingText)
		for i, fp := range p.Files {
			if fp.PreservedWire != nil {
				if i > 0 || p.LeadingText != fp.PreservedWire.LeadingText {
					sb.WriteString(fp.PreservedWire.LeadingText)
				}
				sb.WriteString(fp.PreservedWire.RawSection)
			}
		}
		sb.WriteString(p.TrailingText)
		_, err := io.WriteString(w, sb.String())
		return err
	}

	// If p was parsed from wire and then modified, canonical generation applies to
	// the entire replacement, refusing insufficient generation metadata as
	// *InvalidPatchOptionsError.
	if p.FromWire && anyModified {
		if err := validateModifiedWireMetadata(p, cfg); err != nil {
			return err
		}
	}

	var secBuf []byte
	for _, fp := range p.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		secBuf, err = appendFilePatch(ctx, secBuf[:0], fp, opts, cfg)
		if err != nil {
			return err
		}
		if len(secBuf) > 0 {
			if _, err := w.Write(secBuf); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateModifiedWireMetadata(p Patch, cfg resolvedRenderConfig) error {
	for i, fp := range p.Files {
		if err := validateConstructedFilePatch(i, fp); err != nil {
			return err
		}
		td := fp.Diff
		if !td.Old.Present && !td.New.Present {
			return &InvalidPatchOptionsError{
				Option: fmt.Sprintf("Files[%d].Diff", i),
				Role:   "modified_render",
				Reason: "cannot render modified patch entry with neither old nor new side present",
			}
		}
		if td.Old.Present && td.Old.Path == "" && td.New.Path == "" {
			return &InvalidPatchOptionsError{
				Option: fmt.Sprintf("Files[%d].Diff.Old.Path", i),
				Role:   "modified_render",
				Reason: "missing path metadata for canonical replacement rendering",
			}
		}
		if td.Status == diff.StatusAdded && td.New.Mode == 0 {
			return &InvalidPatchOptionsError{
				Option: fmt.Sprintf("Files[%d].Diff.New.Mode", i),
				Role:   "modified_render",
				Value:  td.New.Path,
				Reason: "new file mode is required for canonical replacement rendering of an added file",
			}
		}
		if td.Status == diff.StatusDeleted && td.Old.Mode == 0 {
			return &InvalidPatchOptionsError{
				Option: fmt.Sprintf("Files[%d].Diff.Old.Mode", i),
				Role:   "modified_render",
				Value:  td.Old.Path,
				Reason: "deleted file mode is required for canonical replacement rendering of a deleted file",
			}
		}
		if cfg.fullIndex {
			hasFullSideID := func(side diff.Side, abbrevStr string, fullKnown bool) bool {
				if !side.Present || side.ID.IsSet() || fullKnown {
					return true
				}
				if cfg.format.Valid() {
					return len(abbrevStr) == cfg.format.HexSize()
				}
				return len(abbrevStr) == object.SHA1.HexSize() || len(abbrevStr) == object.SHA256.HexSize()
			}
			oldFull := fp.PreservedWire != nil && fp.PreservedWire.OldFullIDKnown
			newFull := fp.PreservedWire != nil && fp.PreservedWire.NewFullIDKnown
			if !hasFullSideID(td.Old, fp.OldAbbrev, oldFull) || !hasFullSideID(td.New, fp.NewAbbrev, newFull) {
				if fp.PreservedWire != nil {
					return &InvalidPatchOptionsError{
						Option: fmt.Sprintf("Files[%d].Diff.ID", i),
						Role:   "modified_render",
						Value:  diff.EffectivePath(td),
						Reason: "full object IDs are required for full-index canonical replacement rendering",
					}
				}
			}
		}
		if fp.IsBinary && cfg.binaryPayload && !fp.HasBinaryPayload {
			return &InvalidPatchOptionsError{
				Option: fmt.Sprintf("Files[%d].Binary", i),
				Role:   "modified_render",
				Value:  diff.EffectivePath(td),
				Reason: "binary payload data is required for --binary canonical replacement rendering of a binary notice",
			}
		}
	}
	return nil
}

func approxPatchWireSize(p Patch) int {
	total := 0
	for i := range p.Files {
		total += approxFilePatchWireSize(&p.Files[i])
	}
	return total
}

func approxFilePatchWireSize(fp *FilePatch) int {
	if len(fp.SplitHalves) > 0 {
		total := 0
		for i := range fp.SplitHalves {
			total += approxFilePatchWireSize(&fp.SplitHalves[i])
		}
		return total
	}
	total := 128 + 2*len(fp.Diff.Old.Path) + 2*len(fp.Diff.New.Path)
	for i := range fp.Hunks {
		h := &fp.Hunks[i]
		total += 32 + len(h.Heading)
		for j := range h.Lines {
			total += 2 + len(h.Lines[j].Text)
		}
	}
	return total
}

func appendOctalMode(dst []byte, m object.Mode) []byte {
	v := uint32(m)
	if v <= 0o777777 {
		var oct [6]byte
		for i := 5; i >= 0; i-- {
			oct[i] = byte('0' + (v & 7))
			v >>= 3
		}
		return append(dst, oct[:]...)
	}
	return strconv.AppendUint(dst, uint64(v), 8)
}

// FormatFilePatch renders a single FilePatch into patch wire bytes under opts.
func FormatFilePatch(ctx context.Context, fp FilePatch, opts RenderOptions) ([]byte, error) {
	if ctx == nil {
		panic("patch: nil context.Context in FormatFilePatch is misuse")
	}
	cfg, err := resolveRenderOptions(opts)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var dst []byte
	if capHint := approxFilePatchWireSize(&fp); capHint > 0 {
		dst = make([]byte, 0, capHint)
	}
	dst, err = appendFilePatch(ctx, dst, fp, opts, cfg)
	if err != nil {
		return nil, err
	}
	if len(dst) == 0 {
		return nil, nil
	}
	return dst, nil
}

func appendFilePatch(ctx context.Context, dst []byte, fp FilePatch, opts RenderOptions, cfg resolvedRenderConfig) ([]byte, error) {
	if err := validateConstructedFilePatch(0, fp); err != nil {
		return nil, err
	}

	// If this is a split type-change FilePatch, format its two halves in order
	// (deletion then addition).
	if fp.TypeChangeSplit && len(fp.SplitHalves) > 0 {
		var err error
		for _, half := range fp.SplitHalves {
			dst, err = appendFilePatch(ctx, dst, half, opts, cfg)
			if err != nil {
				return nil, err
			}
		}
		return dst, nil
	}

	td := fp.Diff
	if td.Status == diff.StatusUnknown {
		return dst, nil
	}
	if (td.Old.Present && td.Old.Mode == object.ModeDir) || (td.New.Present && td.New.Mode == object.ModeDir) {
		return nil, &InvalidPatchOptionsError{
			Option: "Diff.Mode",
			Role:   "nondirectory",
			Value:  diff.EffectivePath(td),
			Reason: "directory difference rows are not permitted in patch rendering",
		}
	}

	if td.Status == diff.StatusUnmerged {
		name := diff.StripRelativePrefix(diff.EffectivePath(td), cfg.relativePrefix)
		dst = append(dst, "* Unmerged path "...)
		dst = append(dst, name...)
		dst = append(dst, '\n')
		return dst, nil
	}

	// If type change was constructed directly on FilePatch without pre-built
	// SplitHalves, split it on the fly into deletion + addition.
	if td.Status == diff.StatusTypeChanged && td.Old.Present && td.New.Present &&
		!diff.SameInterpretedFileType(td.Old.Mode, td.New.Mode) {
		delFP := fp
		delFP.Diff = diff.TreeDifference{
			Status: diff.StatusDeleted,
			Old:    td.Old,
			New:    diff.Side{Present: false, Path: td.New.Path},
		}
		addFP := fp
		addFP.Diff = diff.TreeDifference{
			Status: diff.StatusAdded,
			Old:    diff.Side{Present: false, Path: td.Old.Path},
			New:    td.New,
		}
		var err error
		dst, err = appendFilePatch(ctx, dst, delFP, opts, cfg)
		if err != nil {
			return nil, err
		}
		return appendFilePatch(ctx, dst, addFP, opts, cfg)
	}

	oldRawPath := td.Old.Path
	newRawPath := td.New.Path
	if !td.Old.Present || oldRawPath == "" {
		oldRawPath = newRawPath
	}
	if !td.New.Present || newRawPath == "" {
		newRawPath = oldRawPath
	}
	nameA := diff.StripRelativePrefix(oldRawPath, cfg.relativePrefix)
	nameB := diff.StripRelativePrefix(newRawPath, cfg.relativePrefix)

	// Format `diff --git <old-label> <new-label>` labels: never /dev/null in `diff
	// --git`.
	trimA := strings.TrimPrefix(nameA, "/")
	trimB := strings.TrimPrefix(nameB, "/")
	aOne := quote.TwoCStyle(cfg.srcPrefix, trimA, cfg.quotePath)
	bTwo := quote.TwoCStyle(cfg.dstPrefix, trimB, cfg.quotePath)

	lbl0 := aOne
	if !td.Old.Present {
		lbl0 = "/dev/null"
	}
	lbl1 := bTwo
	if !td.New.Present {
		lbl1 = "/dev/null"
	}

	startLen := len(dst)
	dst = append(dst, "diff --git "...)
	dst = append(dst, aOne...)
	dst = append(dst, ' ')
	dst = append(dst, bTwo...)
	dst = append(dst, '\n')

	mustShowHeader := false
	if !td.Old.Present {
		if td.New.Mode != 0 {
			dst = append(dst, "new file mode "...)
			dst = appendOctalMode(dst, td.New.Mode)
			dst = append(dst, '\n')
		}
		mustShowHeader = true
	} else if !td.New.Present {
		if td.Old.Mode != 0 {
			dst = append(dst, "deleted file mode "...)
			dst = appendOctalMode(dst, td.Old.Mode)
			dst = append(dst, '\n')
		}
		mustShowHeader = true
	} else if td.Old.Mode != td.New.Mode && td.Old.Mode != 0 && td.New.Mode != 0 {
		dst = append(dst, "old mode "...)
		dst = appendOctalMode(dst, td.Old.Mode)
		dst = append(dst, '\n')
		dst = append(dst, "new mode "...)
		dst = appendOctalMode(dst, td.New.Mode)
		dst = append(dst, '\n')
		mustShowHeader = true
	}

	// Build similarity/rename/copy/dissimilarity metadata and index header lines.
	switch td.Status {
	case diff.StatusCopied:
		mustShowHeader = true
		pct, err := resolveFilePatchPercent(fp, cfg.scoreConverter)
		if err != nil {
			return nil, err
		}
		dst = append(dst, "similarity index "...)
		dst = strconv.AppendInt(dst, int64(pct), 10)
		dst = append(dst, "%\ncopy from "...)
		dst = append(dst, quote.CStyle(nameA, cfg.quotePath)...)
		dst = append(dst, "\ncopy to "...)
		dst = append(dst, quote.CStyle(nameB, cfg.quotePath)...)
		dst = append(dst, '\n')
	case diff.StatusRenamed:
		mustShowHeader = true
		pct, err := resolveFilePatchPercent(fp, cfg.scoreConverter)
		if err != nil {
			return nil, err
		}
		dst = append(dst, "similarity index "...)
		dst = strconv.AppendInt(dst, int64(pct), 10)
		dst = append(dst, "%\nrename from "...)
		dst = append(dst, quote.CStyle(nameA, cfg.quotePath)...)
		dst = append(dst, "\nrename to "...)
		dst = append(dst, quote.CStyle(nameB, cfg.quotePath)...)
		dst = append(dst, '\n')
	case diff.StatusModified, diff.StatusBroken:
		if fp.IsRewrite || td.Score.Value > 0 || td.Score.Provenance != diff.ScoreProvenanceNone {
			mustShowHeader = true
			pct, err := resolveFilePatchPercent(fp, cfg.scoreConverter)
			if err != nil {
				return nil, err
			}
			dst = append(dst, "dissimilarity index "...)
			dst = strconv.AppendInt(dst, int64(pct), 10)
			dst = append(dst, "%\n"...)
		}
	}

	// Index line: emitted when old and new IDs differ (or when one side is absent
	// and the present side has a non-absent ID or preserved index line).
	if shouldEmitIndexLine(fp) {
		oldHex, newHex, err := formatIndexAbbrevs(ctx, fp, cfg)
		if err != nil {
			return nil, err
		}
		dst = append(dst, "index "...)
		dst = append(dst, oldHex...)
		dst = append(dst, ".."...)
		dst = append(dst, newHex...)
		if td.Old.Present && td.New.Present && td.Old.Mode == td.New.Mode && td.Old.Mode != 0 {
			dst = append(dst, ' ')
			dst = appendOctalMode(dst, td.Old.Mode)
		}
		dst = append(dst, '\n')
	}

	// Binary file rendering.
	if fp.IsBinary {
		// If both sides have equal non-zero IDs and no binary payload or notice
		// differs, emit header only when mustShowHeader is true.
		if td.Old.Present && td.New.Present && td.Old.ID.IsSet() && !td.Old.ID.IsAbsent() && td.Old.ID == td.New.ID &&
			!fp.HasBinaryPayload && !fp.BinaryNotice {
			if mustShowHeader {
				return dst, nil
			}
			return dst[:startLen], nil
		}
		if cfg.binaryPayload && fp.HasBinaryPayload {
			preserveWire := fp.PreservedWire != nil && !filePatchIsModified(fp)
			bpStr, err := FormatBinaryPatch(fp.Binary, cfg.compressionLevel, preserveWire)
			if err != nil {
				return nil, err
			}
			dst = append(dst, bpStr...)
		} else if cfg.binaryPayload && !fp.HasBinaryPayload {
			return nil, &InvalidPatchOptionsError{
				Option: "BinaryPayload",
				Role:   "binary_render",
				Value:  diff.EffectivePath(td),
				Reason: "binary payload requested but FilePatch carries only a binary notice without content",
			}
		} else {
			dst = append(dst, "Binary files "...)
			dst = append(dst, lbl0...)
			dst = append(dst, " and "...)
			dst = append(dst, lbl1...)
			dst = append(dst, " differ\n"...)
		}
		return dst, nil
	}

	// Complete rewrite on a text pair.
	if fp.IsRewrite && td.Old.Present && td.New.Present {
		dst = appendFilePairLabels(dst, lbl0, lbl1)
		dst = appendRewriteHunk(dst, fp)
		return dst, nil
	}

	// Ordinary text hunks: if there are no hunks to emit, only emit header when
	// mustShowHeader is true.
	if len(fp.Hunks) == 0 {
		if mustShowHeader {
			return dst, nil
		}
		return dst[:startLen], nil
	}

	dst = appendFilePairLabels(dst, lbl0, lbl1)
	for _, h := range fp.Hunks {
		dst = appendOrdinaryHunk(dst, h, cfg)
	}
	return dst, nil
}

func resolveFilePatchPercent(fp FilePatch, converter diff.ScoreConverter) (int, error) {
	td := fp.Diff
	if td.Score.Provenance != diff.ScoreProvenanceNone || td.Score.Scheme != "" || td.Score.Value != 0 {
		return validatePatchScoreConversion(td.Score, converter)
	}
	if fp.IsRewrite && fp.RewriteDissimilarityPercent >= 0 && fp.RewriteDissimilarityPercent <= 100 {
		return fp.RewriteDissimilarityPercent, nil
	}
	return 0, nil
}

func shouldEmitIndexLine(fp FilePatch) bool {
	td := fp.Diff
	if fp.PreservedWire != nil && !filePatchIsModified(fp) {
		return fp.PreservedWire.HasIndexLine
	}
	if !td.Old.Present && !td.New.Present {
		return false
	}
	if td.Old.Present && td.New.Present {
		if td.Old.ID.IsSet() && td.New.ID.IsSet() {
			return td.Old.ID != td.New.ID
		}
		if fp.OldAbbrev != "" && fp.NewAbbrev != "" {
			return fp.OldAbbrev != fp.NewAbbrev
		}
		return false
	}
	if td.Old.Present {
		return td.Old.ID.IsSet() || fp.OldAbbrev != ""
	}
	return td.New.ID.IsSet() || fp.NewAbbrev != ""
}

func formatIndexAbbrevs(ctx context.Context, fp FilePatch, cfg resolvedRenderConfig) (string, string, error) {
	td := fp.Diff
	forceFull := cfg.fullIndex || (fp.IsBinary && cfg.binaryPayload)
	fmtUse := cfg.format
	if !fmtUse.Valid() {
		if td.Old.ID.Format().Valid() {
			fmtUse = td.Old.ID.Format()
		} else if td.New.ID.Format().Valid() {
			fmtUse = td.New.ID.Format()
		}
	}

	if !forceFull && cfg.abbrevLen == 0 && cfg.abbreviator == nil && fp.OldAbbrev != "" && fp.NewAbbrev != "" {
		return fp.OldAbbrev, fp.NewAbbrev, nil
	}
	oldHex, err := formatOneIndexID(ctx, td.Old.ID, fp.OldAbbrev, forceFull, cfg, fmtUse)
	if err != nil {
		return "", "", err
	}
	newHex, err := formatOneIndexID(ctx, td.New.ID, fp.NewAbbrev, forceFull, cfg, fmtUse)
	if err != nil {
		return "", "", err
	}
	return oldHex, newHex, nil
}

func formatOneIndexID(
	ctx context.Context,
	id object.ID,
	cachedAbbrev string,
	forceFull bool,
	cfg resolvedRenderConfig,
	defaultFormat object.Format,
) (string, error) {
	if !id.IsSet() && cachedAbbrev != "" {
		if !forceFull {
			if cfg.abbrevLen > 0 && cfg.abbrevLen <= len(cachedAbbrev) {
				return cachedAbbrev[:cfg.abbrevLen], nil
			}
			return cachedAbbrev, nil
		}
		if defaultFormat.Valid() && len(cachedAbbrev) == defaultFormat.HexSize() {
			return cachedAbbrev, nil
		}
		if !defaultFormat.Valid() && (len(cachedAbbrev) == object.SHA1.HexSize() || len(cachedAbbrev) == object.SHA256.HexSize()) {
			return cachedAbbrev, nil
		}
	}
	out, err := object.AbbreviateWithLength(ctx, id, cfg.abbrevLen, forceFull, cfg.abbreviator, defaultFormat)
	if err != nil {
		return "", wrapPatchAbbrevError(err)
	}
	return out, nil
}

// appendFilePairLabels appends `--- <lbl0>[\t]\n+++ <lbl1>[\t]\n`, appending a
// tab before LF iff the complete label (after quoting and prefixing) contains
// an ASCII space ' ' (never for /dev/null).
func appendFilePairLabels(dst []byte, lbl0, lbl1 string) []byte {
	dst = appendOneLabelLine(dst, "--- ", lbl0)
	return appendOneLabelLine(dst, "+++ ", lbl1)
}

func appendOneLabelLine(dst []byte, marker, label string) []byte {
	dst = append(dst, marker...)
	dst = append(dst, label...)
	if label != "/dev/null" && strings.IndexByte(label, ' ') >= 0 {
		dst = append(dst, '\t')
	}
	return append(dst, '\n')
}

func appendRewriteRangeCount(dst []byte, count int) []byte {
	switch count {
	case 0:
		return append(dst, "0,0"...)
	case 1:
		return append(dst, '1')
	default:
		dst = append(dst, "1,"...)
		return strconv.AppendInt(dst, int64(count), 10)
	}
}

func appendRewriteHunk(dst []byte, fp FilePatch) []byte {
	oldCount, newCount := 0, 0
	for _, h := range fp.Hunks {
		for _, hl := range h.Lines {
			switch hl.Kind {
			case LineRemoved:
				oldCount++
			case LineAdded:
				newCount++
			}
		}
	}

	dst = append(dst, "@@ -"...)
	dst = appendRewriteRangeCount(dst, oldCount)
	dst = append(dst, " +"...)
	dst = appendRewriteRangeCount(dst, newCount)
	dst = append(dst, " @@\n"...)

	for _, h := range fp.Hunks {
		for _, hl := range h.Lines {
			if hl.Kind == LineRemoved {
				dst = appendBodyLine(dst, '-', hl, false)
			}
		}
	}
	for _, h := range fp.Hunks {
		for _, hl := range h.Lines {
			if hl.Kind == LineAdded {
				dst = appendBodyLine(dst, '+', hl, false)
			}
		}
	}
	return dst
}

// FormatHunkHeader formats an ordinary unified hunk header line (including
// trailing LF):
//
//	@@ -<old-range> +<new-range> @@[ <heading>]\n
//
// representing a positive range by `<start>,<count>` (omitting `,1` when count
// == 1) and an empty range by `<boundary>,0`.
func FormatHunkHeader(oldStart, oldCount, newStart, newCount int, heading string) string {
	var buf [96]byte
	return string(appendHunkHeader(buf[:0], oldStart, oldCount, newStart, newCount, heading))
}

func appendHunkHeader(dst []byte, oldStart, oldCount, newStart, newCount int, heading string) []byte {
	dst = append(dst, "@@ -"...)
	dst = appendUnifiedRange(dst, oldStart, oldCount)
	dst = append(dst, " +"...)
	dst = appendUnifiedRange(dst, newStart, newCount)
	dst = append(dst, " @@"...)
	if heading != "" {
		dst = append(dst, ' ')
		dst = append(dst, heading...)
	}
	return append(dst, '\n')
}

func appendUnifiedRange(dst []byte, start, count int) []byte {
	dst = strconv.AppendInt(dst, int64(start), 10)
	if count != 1 {
		dst = append(dst, ',')
		dst = strconv.AppendInt(dst, int64(count), 10)
	}
	return dst
}

func appendOrdinaryHunk(dst []byte, h Hunk, cfg resolvedRenderConfig) []byte {
	dst = appendHunkHeader(dst, h.OldStart, h.OldCount, h.NewStart, h.NewCount, h.Heading)
	for _, hl := range h.Lines {
		var ind byte
		switch hl.Kind {
		case LineContext:
			ind = ' '
		case LineRemoved:
			ind = '-'
		case LineAdded:
			ind = '+'
		}
		dst = appendBodyLine(dst, ind, hl, cfg.suppressBlankEmpty && hl.Kind == LineContext)
	}
	return dst
}

func appendBodyLine(dst []byte, indicator byte, hl HunkLine, suppressBlankEmpty bool) []byte {
	text := hl.Text
	hasNL := hl.HasNewline
	if len(text) > 0 && text[len(text)-1] == '\n' {
		hasNL = true
		text = text[:len(text)-1]
	}

	// With suppress-blank-empty enabled, ordinary empty context records consisting
	// of LF alone omit their context indicator, preserving LF.
	if suppressBlankEmpty && text == "" && hasNL {
		return append(dst, '\n')
	}

	dst = append(dst, indicator)
	dst = append(dst, text...)
	dst = append(dst, '\n')
	if !hasNL {
		dst = append(dst, NoNewlineMarker...)
	}
	return dst
}

var zeroFilePatchDigests sync.Map // map[weak.Pointer[byte]]uint64

func sealParsedPatch(p *Patch) {
	if p == nil {
		return
	}
	var h patchHasher
	h.init()
	h.patchHeader(p)
	for i := range p.Files {
		h.u64(sealParsedFilePatchTree(&p.Files[i]))
	}
	pd := h.sum64()
	if len(p.Files) == 0 && len(p.PreservedWireBytes) > 0 {
		ptr := &p.PreservedWireBytes[0]
		wp := weak.Make(ptr)
		zeroFilePatchDigests.Store(wp, pd)
		runtime.AddCleanup(ptr, func(k weak.Pointer[byte]) {
			zeroFilePatchDigests.Delete(k)
		}, wp)
	}
	for i := range p.Files {
		setParsedPatchDigest(&p.Files[i], pd)
	}
}

func sealParsedFilePatchTree(fp *FilePatch) uint64 {
	for i := range fp.SplitHalves {
		sealParsedFilePatchTree(&fp.SplitHalves[i])
	}
	if fp.PreservedWire == nil {
		fp.PreservedWire = &PreservedFileWire{}
	}
	fd := computeFilePatchDigest(*fp)
	fp.PreservedWire.fileDigest = fd
	return fd
}

func setParsedPatchDigest(fp *FilePatch, patchDigest uint64) {
	for i := range fp.SplitHalves {
		setParsedPatchDigest(&fp.SplitHalves[i], patchDigest)
	}
	fp.PreservedWire.patchDigest = patchDigest
	fp.PreservedWire.digestSet = true
}

func filePatchFlaggedModified(fp *FilePatch) bool {
	if fp.Modified {
		return true
	}
	for i := range fp.SplitHalves {
		if filePatchFlaggedModified(&fp.SplitHalves[i]) {
			return true
		}
	}
	return false
}

func filePatchIsModified(fp FilePatch) bool {
	if filePatchFlaggedModified(&fp) {
		return true
	}
	if fp.PreservedWire != nil && fp.PreservedWire.digestSet {
		return computeFilePatchDigest(fp) != fp.PreservedWire.fileDigest
	}
	return false
}

func patchIsModified(p Patch) bool {
	if p.Modified {
		return true
	}
	if len(p.Files) == 0 {
		if p.FromWire && p.PreservedWireBytes == nil {
			return true
		}
		if p.PreservedWireBytes != nil {
			if p.LeadingText != string(p.PreservedWireBytes) || p.TrailingText != "" {
				return true
			}
			if len(p.PreservedWireBytes) > 0 {
				saved, ok := zeroFilePatchDigests.Load(weak.Make(&p.PreservedWireBytes[0]))
				runtime.KeepAlive(p.PreservedWireBytes)
				if !ok {
					return p.FromWire
				}
				var h patchHasher
				h.init()
				h.patchHeader(&p)
				return h.sum64() != saved.(uint64)
			}
		}
		return false
	}
	hasSealed := false
	for i := range p.Files {
		fp := &p.Files[i]
		if filePatchFlaggedModified(fp) {
			return true
		}
		if p.FromWire && (fp.PreservedWire == nil || !fp.PreservedWire.digestSet) {
			return true
		}
		if fp.PreservedWire != nil && fp.PreservedWire.digestSet {
			hasSealed = true
		}
	}
	if !hasSealed {
		return false
	}
	var h patchHasher
	h.init()
	h.patchHeader(&p)
	for i := range p.Files {
		fp := &p.Files[i]
		fd := computeFilePatchDigest(*fp)
		if fp.PreservedWire != nil && fp.PreservedWire.digestSet && fd != fp.PreservedWire.fileDigest {
			return true
		}
		h.u64(fd)
	}
	pd := h.sum64()
	for i := range p.Files {
		pw := p.Files[i].PreservedWire
		if pw != nil && pw.digestSet && pw.patchDigest != pd {
			return true
		}
	}
	return false
}

var patchHashSeed = maphash.MakeSeed()

const (
	patchFNVOffset64 uint64 = 14695981039346656037
	patchFNVPrime64  uint64 = 1099511628211
)

type patchHasher uint64

func (h *patchHasher) init() {
	*h = patchHasher(patchFNVOffset64)
}

func (h *patchHasher) sum64() uint64 {
	return uint64(*h)
}

func (h *patchHasher) u64(v uint64) {
	x := uint64(*h)
	x ^= v
	x ^= x >> 33
	x *= patchFNVPrime64
	x ^= x >> 33
	*h = patchHasher(x)
}

func (h *patchHasher) i64(v int) {
	h.u64(uint64(int64(v)))
}

func (h *patchHasher) flag(b bool) {
	if b {
		h.u64(1)
	} else {
		h.u64(0)
	}
}

func (h *patchHasher) str(s string) {
	h.u64(uint64(len(s)))
	h.u64(maphash.String(patchHashSeed, s))
}

func (h *patchHasher) bytes(b []byte) {
	h.u64(uint64(len(b)))
	h.u64(maphash.Bytes(patchHashSeed, b))
}

func (h *patchHasher) id(id object.ID) {
	h.u64(uint64(id.Format()))
	var raw [object.SHA256RawSize]byte
	h.bytes(id.AppendRawBytes(raw[:0]))
}

func (h *patchHasher) stage(st StageProvenance) {
	h.flag(st.Available)
	h.str(st.AlgorithmName)
	h.u64(uint64(st.Whitespace))
	h.flag(st.IndentHeuristic)
	h.i64(st.ContextLines)
	h.i64(st.InterHunkContextLines)
	h.flag(st.FunctionContext)
	h.i64(st.SuppressedEdits)
	h.str(st.DetectionPolicy)
	h.str(string(st.ScoreScheme))
	h.str(st.DriverName)
	h.str(st.OldDriverName)
	h.str(st.NewDriverName)
	h.flag(st.TextConverted)
	h.flag(st.InboundConverted)
}

func (h *patchHasher) score(sc diff.Score) {
	h.i64(sc.Value)
	h.str(string(sc.Scheme))
	h.str(string(sc.OriginalScheme))
	h.u64(uint64(sc.Provenance))
	h.flag(sc.UnroundedKnown)
}

func (h *patchHasher) side(sd diff.Side) {
	h.flag(sd.Present)
	h.str(sd.Path)
	h.u64(uint64(sd.Mode))
	h.id(sd.ID)
	if sd.Entry == nil {
		h.flag(false)
	} else {
		h.flag(true)
		h.u64(uint64(sd.Entry.Format()))
		h.str(sd.Entry.Name())
		h.u64(uint64(sd.Entry.Mode()))
		h.id(sd.Entry.TargetID())
		obj, hasObj := sd.Entry.Object()
		h.flag(hasObj)
		if obj == nil {
			h.flag(false)
		} else {
			h.flag(true)
			h.u64(uint64(obj.Format()))
			h.u64(uint64(obj.Kind()))
			h.id(obj.ID())
		}
	}
	h.flag(sd.Provenance.Available)
	h.str(sd.Provenance.EntryName)
	h.u64(uint64(sd.Provenance.StoredMode))
	h.flag(sd.Provenance.FromReplacement)
	h.str(sd.Provenance.ReplacementRootPath)
}

func (h *patchHasher) treeDiff(td diff.TreeDifference) {
	h.str(td.Path)
	h.side(td.Old)
	h.side(td.New)
	h.u64(uint64(td.Status))
	h.score(td.Score)
	h.flag(td.BrokenPair)
	if td.Evidence == nil {
		h.flag(false)
	} else {
		h.flag(true)
		h.str(td.Evidence.PolicyName)
		h.str(string(td.Evidence.Pass))
		h.i64(td.Evidence.SourceIndex)
		h.flag(td.Evidence.FromCopyInventory)
		h.i64(td.Evidence.DestinationIndex)
		h.side(td.Evidence.Source)
		h.side(td.Evidence.Destination)
		h.score(td.Evidence.Score)
		h.flag(td.Evidence.SourceConsumed)
	}
}

func (h *patchHasher) binaryBody(b BinaryBody) {
	h.str(string(b.Kind))
	h.u64(b.DeclaredSize)
	h.bytes(b.Data)
	h.u64(b.DeltaBaseSize)
	h.u64(b.DeltaResultSize)
	h.bytes(b.PreservedCompressed)
	h.i64(len(b.PreservedLines))
	for _, s := range b.PreservedLines {
		h.str(s)
	}
}

func (h *patchHasher) patchHeader(p *Patch) {
	h.u64(uint64(p.Format))
	h.flag(p.OptionsKnown)
	ro := p.ResolvedOptions
	h.flag(ro.Known)
	h.str(ro.SrcPrefix)
	h.str(ro.DstPrefix)
	h.str(ro.RelativePrefix)
	h.flag(ro.QuotePath)
	h.flag(ro.SuppressBlankEmpty)
	h.flag(ro.FullIndex)
	h.flag(ro.BinaryPayload)
	h.i64(ro.CompressionLevel)
	h.str(string(ro.SubmoduleMode))
	h.str(ro.AlgorithmName)
	h.u64(uint64(ro.Whitespace))
	h.flag(ro.IndentHeuristic)
	h.i64(ro.ContextLines)
	h.i64(ro.InterHunkContextLines)
	h.flag(ro.FunctionContext)
	h.i64(ro.DefaultAbbrevLen)
	h.stage(p.Stage)
	h.u64(uint64(p.Reconstruction))
	h.str(p.LeadingText)
	h.str(p.TrailingText)
	h.i64(len(p.Files))
}

func (h *patchHasher) lineResult(lr lines.Result) {
	h.i64(lr.AddedLines)
	h.i64(lr.RemovedLines)
	h.i64(len(lr.OldLines))
	for i := range lr.OldLines {
		ln := &lr.OldLines[i]
		h.str(ln.Raw)
		h.u64(ln.Hash)
		h.i64(ln.Class)
	}
	h.i64(len(lr.NewLines))
	for i := range lr.NewLines {
		ln := &lr.NewLines[i]
		h.str(ln.Raw)
		h.u64(ln.Hash)
		h.i64(ln.Class)
	}
	h.i64(len(lr.Hunks))
	for i := range lr.Hunks {
		hk := &lr.Hunks[i]
		h.i64(hk.OldRange.Start)
		h.i64(hk.OldRange.Count)
		h.i64(hk.NewRange.Start)
		h.i64(hk.NewRange.Count)
		h.str(hk.FunctionHeading)
		h.i64(len(hk.Edits))
		for j := range hk.Edits {
			ed := &hk.Edits[j]
			h.i64(ed.Old.Start)
			h.i64(ed.Old.Count)
			h.i64(ed.New.Start)
			h.i64(ed.New.Count)
			h.flag(ed.Ignored)
		}
		h.i64(len(hk.Lines))
		for j := range hk.Lines {
			ln := &hk.Lines[j]
			h.u64(uint64(ln.Kind))
			h.i64(ln.OldIndex)
			h.i64(ln.NewIndex)
			h.str(ln.Line.Raw)
		}
	}
}

func computeFilePatchDigest(fp FilePatch) uint64 {
	var h patchHasher
	h.init()
	h.treeDiff(fp.Diff)
	h.stage(fp.Stage)
	h.u64(uint64(fp.Reconstruction))
	h.flag(fp.IsBinary)
	h.flag(fp.HasBinaryPayload)
	h.binaryBody(fp.Binary.Forward)
	h.binaryBody(fp.Binary.Reverse)
	h.flag(fp.BinaryNotice)
	h.flag(fp.HasSizes)
	h.u64(fp.OldSize)
	h.u64(fp.NewSize)
	h.flag(fp.HasLineDiff)
	h.lineResult(fp.LineDiff)
	h.flag(fp.IsRewrite)
	h.i64(fp.RewriteDissimilarityPercent)
	h.flag(fp.OldDirtySubmodule)
	h.flag(fp.NewDirtySubmodule)
	h.flag(fp.TypeChangeSplit)
	h.i64(len(fp.SplitHalves))
	h.str(fp.OldAbbrev)
	h.str(fp.NewAbbrev)
	h.i64(fp.OldAbbrevLen)
	h.i64(fp.NewAbbrevLen)
	h.i64(len(fp.Hunks))
	for i := range fp.Hunks {
		hk := &fp.Hunks[i]
		h.i64(hk.OldStart)
		h.i64(hk.OldCount)
		h.i64(hk.NewStart)
		h.i64(hk.NewCount)
		h.i64(hk.OldStartZeroBased)
		h.i64(hk.NewStartZeroBased)
		h.str(hk.Heading)
		h.str(hk.PreservedHeader)
		h.i64(len(hk.Lines))
		for j := range hk.Lines {
			ln := &hk.Lines[j]
			h.u64(uint64(ln.Kind))
			h.i64(ln.OldIndex)
			h.i64(ln.NewIndex)
			h.flag(ln.HasNewline)
			h.str(ln.Text)
		}
		h.i64(len(hk.Edits))
		for j := range hk.Edits {
			ed := &hk.Edits[j]
			h.i64(ed.Old.Start)
			h.i64(ed.Old.Count)
			h.i64(ed.New.Start)
			h.i64(ed.New.Count)
			h.flag(ed.Ignored)
		}
	}
	for i := range fp.SplitHalves {
		h.u64(computeFilePatchDigest(fp.SplitHalves[i]))
	}
	return h.sum64()
}
