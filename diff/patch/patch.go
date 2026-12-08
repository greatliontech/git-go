package patch

import (
	"context"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
)

// LineKind classifies a line inside an ordinary diff Hunk.
type LineKind uint8

const (
	// LineContext represents an unchanged context line (' ').
	LineContext LineKind = iota
	// LineRemoved represents a line removed from the old side ('-').
	LineRemoved
	// LineAdded represents a line added on the new side ('+').
	LineAdded
)

// HunkLine represents one displayed line within a Hunk.
type HunkLine struct {
	Kind       LineKind
	OldIndex   int
	NewIndex   int
	Text       string
	HasNewline bool
}

// Hunk represents a single unified diff hunk with 1-based wire ranges (or 0 for
// empty ranges at the start of a file), 0-based line indices, optional function
// heading text, constituent edit ranges, and ordered body lines.
type Hunk struct {
	OldStart          int
	OldCount          int
	NewStart          int
	NewCount          int
	OldStartZeroBased int
	NewStartZeroBased int
	Heading           string
	Lines             []HunkLine
	Edits             []lines.EditRange
	PreservedHeader   string
}

// StageProvenance records the comparison, detection, driver, and line-diff
// stages that produced a Patch or FilePatch independently of what wire bytes
// encode.
type StageProvenance struct {
	Available             bool
	AlgorithmName         string
	Whitespace            lines.WhitespaceFlags
	IndentHeuristic       bool
	ContextLines          int
	InterHunkContextLines int
	FunctionContext       bool
	SuppressedEdits       int
	DetectionPolicy       string
	ScoreScheme           diff.ScoreScheme
	DriverName            string
	OldDriverName         string
	NewDriverName         string
	TextConverted         bool
	InboundConverted      bool
}

// SubmoduleMode selects the submodule rendering format in core patch
// operations.
type SubmoduleMode string

const (
	// SubmoduleShort is the core short submodule format ("Subproject commit <id>").
	SubmoduleShort SubmoduleMode = "short"
)

// SequenceSpan maps one line in a validated partition to its byte offset, byte
// length, and terminal-LF state in the source buffer.
type SequenceSpan struct {
	ByteOffset int
	ByteLen    int
	HasNewline bool
}

// SequenceMap provides the explicit coordinate mapping from a line partition's
// 0-based line indices to source bytes and line coordinates. ContextLines == 0
// selects zero surrounding context lines; use DefaultSequenceMap (or
// lines.DefaultContextLines) for standard 3-line context.
type SequenceMap struct {
	OldText      string
	NewText      string
	OldSpans     []SequenceSpan
	NewSpans     []SequenceSpan
	ContextLines int
	Funcname     lines.FuncnameFinder
}

// DefaultSequenceMap returns a SequenceMap configured with
// lines.DefaultContextLines (3).
func DefaultSequenceMap() SequenceMap {
	return SequenceMap{
		ContextLines: lines.DefaultContextLines,
	}
}

// ProjectPartitionHunks constructs text Hunks from a validated line partition
// using seq's explicit line-to-byte coordinate mapping, refusing unavailable or
// out-of-bounds mappings as *InvalidPatchOptionsError and downgrading
// ReconstructionStatus when uncompared byte gaps exist.
func ProjectPartitionHunks(
	ctx context.Context,
	partition []lines.RangePair,
	seq SequenceMap,
) ([]Hunk, ReconstructionStatus, error) {
	if ctx == nil {
		panic("patch: nil context.Context in ProjectPartitionHunks is misuse")
	}
	if seq.ContextLines < 0 {
		return nil, ReconstructionUnknown, &InvalidPatchOptionsError{
			Option: "ContextLines",
			Role:   "sequence_projection",
			Value:  fmt.Sprintf("%d", seq.ContextLines),
			Reason: "context line count must be non-negative",
		}
	}

	oldLines, oldGap, err := buildLinesFromSequenceSpans("OldSpans", seq.OldText, seq.OldSpans)
	if err != nil {
		return nil, ReconstructionUnknown, err
	}
	newLines, newGap, err := buildLinesFromSequenceSpans("NewSpans", seq.NewText, seq.NewSpans)
	if err != nil {
		return nil, ReconstructionUnknown, err
	}

	lines.ClassifyLines(oldLines, newLines, nil)
	if err := lines.ValidatePartition(oldLines, newLines, partition); err != nil {
		return nil, ReconstructionUnknown, &InvalidPatchOptionsError{
			Option: "Partition",
			Role:   "sequence_projection",
			Reason: fmt.Sprintf("partition does not match sequence mapping: %v", err),
			Cause:  err,
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, ReconstructionUnknown, err
	}

	lineHunks, added, removed, err := lines.GroupPartitionHunks(ctx, oldLines, newLines, partition, lines.Options{
		ContextLines: seq.ContextLines,
		Funcname:     seq.Funcname,
	})
	if err != nil {
		return nil, ReconstructionUnknown, err
	}

	hunks := convertLineHunks(lineHunks)
	suppressed := countSuppressedEdits(lines.Result{
		OldLines:     oldLines,
		NewLines:     newLines,
		Hunks:        lineHunks,
		AddedLines:   added,
		RemovedLines: removed,
	})

	status := ReconstructionByteExact
	if oldGap || newGap || suppressed > 0 {
		status = ReconstructionLossyOrNormalized
	}
	return hunks, status, nil
}

func buildLinesFromSequenceSpans(optionName, text string, spans []SequenceSpan) ([]lines.Line, bool, error) {
	if len(spans) == 0 {
		if len(text) > 0 {
			return nil, true, &InvalidPatchOptionsError{
				Option: optionName,
				Role:   "sequence_projection",
				Reason: "missing sequence span mapping for non-empty text",
			}
		}
		return nil, false, nil
	}

	out := make([]lines.Line, len(spans))
	prevEnd := 0
	hasGap := false
	for i, sp := range spans {
		if sp.ByteOffset < prevEnd || sp.ByteLen < 0 || sp.ByteOffset+sp.ByteLen > len(text) {
			return nil, false, &InvalidPatchOptionsError{
				Option: fmt.Sprintf("%s[%d]", optionName, i),
				Role:   "sequence_projection",
				Value:  fmt.Sprintf("offset=%d,len=%d", sp.ByteOffset, sp.ByteLen),
				Reason: "sequence span is out of bounds or overlaps previous span",
			}
		}
		if sp.ByteOffset > prevEnd {
			hasGap = true
		}
		seg := text[sp.ByteOffset : sp.ByteOffset+sp.ByteLen]
		if sp.HasNewline && (len(seg) == 0 || seg[len(seg)-1] != '\n') {
			seg += "\n"
		}
		out[i] = lines.Line{
			Raw: seg,
		}
		prevEnd = sp.ByteOffset + sp.ByteLen
	}
	if prevEnd < len(text) {
		hasGap = true
	}
	return out, hasGap, nil
}

// ResolvedPatchOptions records the resolved construction and rendering options
// retained as structured data on a Patch.
type ResolvedPatchOptions struct {
	Known                 bool
	SrcPrefix             string
	DstPrefix             string
	RelativePrefix        string
	QuotePath             bool
	SuppressBlankEmpty    bool
	FullIndex             bool
	BinaryPayload         bool
	CompressionLevel      int
	SubmoduleMode         SubmoduleMode
	AlgorithmName         string
	Whitespace            lines.WhitespaceFlags
	IndentHeuristic       bool
	ContextLines          int
	InterHunkContextLines int
	FunctionContext       bool
	DefaultAbbrevLen      int
}

// PreservedFileWire stores original parsed wire details so unchanged parsed
// FilePatch values reproduce their exact bytes on Format.
type PreservedFileWire struct {
	LeadingText        string
	RawSection         string
	RawOldLabel        string
	RawNewLabel        string
	AmbiguousOldLabel  bool
	AmbiguousNewLabel  bool
	TraditionalUnified bool
	OldModeKnown       bool
	NewModeKnown       bool
	OldFullIDKnown     bool
	NewFullIDKnown     bool
	IndexMode          object.Mode
	HasIndexLine       bool
	hasExplicitNewMode bool
	hasMinusPlus       bool
	rawMinusLabel      string
	rawPlusLabel       string
	hasHeaderPath      bool
	headerPath         string
	fileDigest         uint64
	patchDigest        uint64
	digestSet          bool
}

// FilePatch holds the structured data and wire representation metadata for a
// single path change in a Patch.
type FilePatch struct {
	Diff                        diff.TreeDifference
	Stage                       StageProvenance
	Reconstruction              ReconstructionStatus
	IsBinary                    bool
	HasBinaryPayload            bool
	Binary                      BinaryPatch
	BinaryNotice                bool
	OldSize                     uint64
	NewSize                     uint64
	HasSizes                    bool
	Hunks                       []Hunk
	LineDiff                    lines.Result
	HasLineDiff                 bool
	IsRewrite                   bool
	RewriteDissimilarityPercent int
	OldDirtySubmodule           bool
	NewDirtySubmodule           bool
	TypeChangeSplit             bool
	SplitHalves                 []FilePatch
	OldAbbrev                   string
	NewAbbrev                   string
	OldAbbrevLen                int
	NewAbbrevLen                int
	Modified                    bool
	PreservedWire               *PreservedFileWire
}

// Patch holds an ordered sequence of FilePatches together with resolved options
// and provenance.
type Patch struct {
	Files              []FilePatch
	Format             object.Format
	OptionsKnown       bool
	ResolvedOptions    ResolvedPatchOptions
	Stage              StageProvenance
	Reconstruction     ReconstructionStatus
	LeadingText        string
	TrailingText       string
	PreservedWireBytes []byte
	FromWire           bool
	Modified           bool
}

// NewPatch constructs a Patch directly from caller-supplied FilePatches and
// optional metadata without invoking a text parser or renderer, preserving
// omitted generation metadata as unknown.
func NewPatch(
	files []FilePatch,
	format object.Format,
	resolvedOpts *ResolvedPatchOptions,
	stage *StageProvenance,
) (Patch, error) {
	cloned := make([]FilePatch, len(files))
	overallRecon := ReconstructionByteExact
	for i, fp := range files {
		if fp.Diff.Old.Mode == object.ModeDir || fp.Diff.New.Mode == object.ModeDir {
			return Patch{}, &InvalidPatchOptionsError{
				Option: fmt.Sprintf("Files[%d].Diff", i),
				Role:   "construct_data",
				Value:  diff.EffectivePath(fp.Diff),
				Reason: "directory difference rows are not permitted in patches",
			}
		}
		if err := validateConstructedFilePatch(i, fp); err != nil {
			return Patch{}, err
		}
		cloned[i] = cloneFilePatch(fp)
		if cloned[i].Reconstruction == ReconstructionUnknown {
			overallRecon = ReconstructionUnknown
		} else if cloned[i].Reconstruction == ReconstructionReviewOnly && overallRecon != ReconstructionUnknown {
			overallRecon = ReconstructionReviewOnly
		} else if cloned[i].Reconstruction == ReconstructionLossyOrNormalized && overallRecon == ReconstructionByteExact {
			overallRecon = ReconstructionLossyOrNormalized
		}
	}

	p := Patch{
		Files:          cloned,
		Format:         format,
		Reconstruction: overallRecon,
	}
	if resolvedOpts != nil {
		p.OptionsKnown = resolvedOpts.Known
		p.ResolvedOptions = *resolvedOpts
	}
	if stage != nil {
		p.Stage = *stage
	}
	return p, nil
}

func validateConstructedFilePatch(idx int, fp FilePatch) error {
	for hIdx, h := range fp.Hunks {
		var oldSeen, newSeen int
		for _, hl := range h.Lines {
			switch hl.Kind {
			case LineContext:
				oldSeen++
				newSeen++
			case LineRemoved:
				oldSeen++
			case LineAdded:
				newSeen++
			default:
				return &MalformedPatchError{
					Section: fmt.Sprintf("Files[%d].Hunks[%d]", idx, hIdx),
					Reason:  fmt.Sprintf("unknown hunk line kind %d", hl.Kind),
				}
			}
		}
		if oldSeen != h.OldCount || newSeen != h.NewCount {
			return &MalformedPatchError{
				Section: fmt.Sprintf("Files[%d].Hunks[%d]", idx, hIdx),
				Reason:  fmt.Sprintf("hunk line counts (%d old, %d new) do not match header counts (%d old, %d new)", oldSeen, newSeen, h.OldCount, h.NewCount),
			}
		}
	}
	return nil
}

func cloneBinaryBody(b BinaryBody) BinaryBody {
	out := b
	out.Data = slices.Clone(b.Data)
	out.PreservedCompressed = slices.Clone(b.PreservedCompressed)
	out.PreservedLines = slices.Clone(b.PreservedLines)
	return out
}

func cloneFilePatch(fp FilePatch) FilePatch {
	out := fp
	if fp.PreservedWire != nil {
		pw := *fp.PreservedWire
		out.PreservedWire = &pw
	}
	out.Binary = BinaryPatch{
		Forward: cloneBinaryBody(fp.Binary.Forward),
		Reverse: cloneBinaryBody(fp.Binary.Reverse),
	}
	if len(fp.Hunks) > 0 {
		out.Hunks = make([]Hunk, len(fp.Hunks))
		for i, h := range fp.Hunks {
			hc := h
			hc.Lines = slices.Clone(h.Lines)
			hc.Edits = slices.Clone(h.Edits)
			out.Hunks[i] = hc
		}
	}
	if len(fp.SplitHalves) > 0 {
		out.SplitHalves = make([]FilePatch, len(fp.SplitHalves))
		for i, sh := range fp.SplitHalves {
			out.SplitHalves[i] = cloneFilePatch(sh)
		}
	}
	return out
}
