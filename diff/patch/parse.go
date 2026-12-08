package patch

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
)

// DefaultStripComponents is Git's default path-component strip count (-p1) when
// parsing patch labels without explicit SrcPrefix/DstPrefix overrides.
const DefaultStripComponents = 1

// ParseOptions configures wire patch parsing without accessing the filesystem
// or an object store. Zero values represent literal zero/empty states
// (StripComponents == 0 strips zero path components, i.e., -p0 / --no-prefix);
// use DefaultParseOptions for Git's conventional single-component prefix
// interpretation (-p1).
type ParseOptions struct {
	Format             object.Format
	SrcPrefix          string
	DstPrefix          string
	StripComponents    int
	RelativePrefix     string
	SuppressBlankEmpty bool
	Reconstruction     *ReconstructionMetadata
}

// DefaultParseOptions returns ParseOptions configured with Git's conventional
// single-component prefix interpretation (StripComponents: 1).
func DefaultParseOptions() ParseOptions {
	return ParseOptions{
		StripComponents: DefaultStripComponents,
	}
}

type resolvedParseConfig struct {
	format             object.Format
	srcPrefix          string
	dstPrefix          string
	hasExplicitPrefix  bool
	stripComponents    int
	relativePrefix     string
	suppressBlankEmpty bool
}

func resolveParseOptions(opts ParseOptions) (resolvedParseConfig, error) {
	fmtUse := opts.Format
	if fmtUse == object.FormatUnset {
		if opts.Reconstruction != nil && opts.Reconstruction.Format.Valid() {
			fmtUse = opts.Reconstruction.Format
		}
	} else if !fmtUse.Valid() {
		return resolvedParseConfig{}, &InvalidPatchOptionsError{
			Option: "Format",
			Role:   "parse_options",
			Value:  fmt.Sprintf("%d", fmtUse),
			Reason: "unknown object hash format",
		}
	}

	if opts.StripComponents < 0 {
		return resolvedParseConfig{}, &InvalidPatchOptionsError{
			Option: "StripComponents",
			Role:   "parse_options",
			Value:  strconv.Itoa(opts.StripComponents),
			Reason: "strip component count (-p) must be non-negative",
		}
	}

	srcPfx := opts.SrcPrefix
	dstPfx := opts.DstPrefix
	hasExplicitPfx := opts.SrcPrefix != "" || opts.DstPrefix != ""
	relPfx := opts.RelativePrefix
	suppressBlank := opts.SuppressBlankEmpty

	if opts.Reconstruction != nil && opts.Reconstruction.ResolvedOptions.Known {
		ro := opts.Reconstruction.ResolvedOptions
		if !hasExplicitPfx && opts.StripComponents <= DefaultStripComponents {
			srcPfx = ro.SrcPrefix
			dstPfx = ro.DstPrefix
			hasExplicitPfx = true
		}
		if relPfx == "" {
			relPfx = ro.RelativePrefix
		}
		if !suppressBlank {
			suppressBlank = ro.SuppressBlankEmpty
		}
	}

	if err := validatePrefixOption("SrcPrefix", srcPfx); err != nil {
		return resolvedParseConfig{}, err
	}
	if err := validatePrefixOption("DstPrefix", dstPfx); err != nil {
		return resolvedParseConfig{}, err
	}
	if err := validatePrefixOption("RelativePrefix", relPfx); err != nil {
		return resolvedParseConfig{}, err
	}

	return resolvedParseConfig{
		format:             fmtUse,
		srcPrefix:          srcPfx,
		dstPrefix:          dstPfx,
		hasExplicitPrefix:  hasExplicitPfx,
		stripComponents:    opts.StripComponents,
		relativePrefix:     relPfx,
		suppressBlankEmpty: suppressBlank,
	}, nil
}

type rawLine struct {
	raw      string // includes trailing '\n' if present
	stripped string // without trailing '\n'
	hasNL    bool
	offset   int
}

func splitPatchLines(data []byte) []rawLine {
	if len(data) == 0 {
		return nil
	}
	all := string(data)
	n := strings.Count(all, "\n")
	if all[len(all)-1] != '\n' {
		n++
	}
	out := make([]rawLine, 0, n)
	pos := 0
	for pos < len(all) {
		nl := strings.IndexByte(all[pos:], '\n')
		var raw string
		var hasNL bool
		if nl >= 0 {
			raw = all[pos : pos+nl+1]
			hasNL = true
		} else {
			raw = all[pos:]
			hasNL = false
		}
		trimmed := raw
		if hasNL {
			trimmed = trimmed[:len(trimmed)-1]
		}
		out = append(out, rawLine{
			raw:      raw,
			stripped: trimmed,
			hasNL:    hasNL,
			offset:   pos,
		})
		pos += len(raw)
	}
	return out
}

// Parse parses ordinary Git and traditional unified patch wire bytes into a
// structured Patch without accessing the filesystem or an object store.
func Parse(ctx context.Context, data []byte, opts ParseOptions) (Patch, error) {
	if ctx == nil {
		panic("patch: nil context.Context in Parse is misuse")
	}
	cfg, err := resolveParseOptions(opts)
	if err != nil {
		return Patch{}, err
	}
	if err := ctx.Err(); err != nil {
		return Patch{}, err
	}

	if len(data) == 0 {
		p := Patch{
			Format:             cfg.format,
			Reconstruction:     ReconstructionUnknown,
			PreservedWireBytes: []byte{},
			FromWire:           true,
		}
		if opts.Reconstruction != nil {
			res, err := applyReconstructionMetadata(p, *opts.Reconstruction)
			if err != nil {
				return Patch{}, err
			}
			sealParsedPatch(&res)
			return res, nil
		}
		sealParsedPatch(&p)
		return p, nil
	}

	pLines := splitPatchLines(data)

	var files []FilePatch
	var leadingBuf strings.Builder
	idx := 0
	for idx < len(pLines) {
		if err := ctx.Err(); err != nil {
			return Patch{}, err
		}
		line := pLines[idx]
		if strings.HasPrefix(line.stripped, "diff --git ") {
			secLead := leadingBuf.String()
			leadingBuf.Reset()
			fp, nextIdx, err := parseGitDiffSection(pLines, idx, secLead, cfg)
			if err != nil {
				return Patch{}, err
			}
			files = append(files, fp)
			idx = nextIdx
			continue
		}
		if strings.HasPrefix(line.stripped, "diff --cc ") || strings.HasPrefix(line.stripped, "diff --combined ") {
			return Patch{}, &MalformedPatchError{
				Offset:  line.offset,
				Section: "header",
				Reason:  "combined diff section cannot be parsed as an ordinary two-sided patch",
			}
		}
		if isTraditionalUnifiedStart(pLines, idx) {
			secLead := leadingBuf.String()
			leadingBuf.Reset()
			fp, nextIdx, err := parseTraditionalUnifiedSection(pLines, idx, secLead, cfg)
			if err != nil {
				return Patch{}, err
			}
			files = append(files, fp)
			idx = nextIdx
			continue
		}
		if strings.HasPrefix(line.stripped, "@@ ") ||
			strings.HasPrefix(line.stripped, "GIT binary patch") ||
			strings.HasPrefix(line.stripped, "old mode ") ||
			strings.HasPrefix(line.stripped, "new mode ") ||
			strings.HasPrefix(line.stripped, "new file mode ") ||
			strings.HasPrefix(line.stripped, "deleted file mode ") ||
			strings.HasPrefix(line.stripped, "similarity index ") ||
			strings.HasPrefix(line.stripped, "dissimilarity index ") ||
			strings.HasPrefix(line.stripped, "rename from ") ||
			strings.HasPrefix(line.stripped, "rename to ") ||
			strings.HasPrefix(line.stripped, "copy from ") ||
			strings.HasPrefix(line.stripped, "copy to ") ||
			strings.HasPrefix(line.stripped, "index ") {
			return Patch{}, &MalformedPatchError{
				Offset:  line.offset,
				Section: "header",
				Reason:  fmt.Sprintf("unexpected patch header or hunk line %q outside a file section", line.stripped),
			}
		}
		leadingBuf.WriteString(line.raw)
		idx++
	}

	inferredFormat := cfg.format
	if !inferredFormat.Valid() {
		inferred, conflict := inferFilePatchesFormat(files)
		if conflict {
			return Patch{}, &MalformedPatchError{
				Section: "index",
				Reason:  "conflicting object formats across patch sections",
			}
		}
		inferredFormat = inferred
	}

	p := Patch{
		Files:              files,
		Format:             inferredFormat,
		Reconstruction:     ReconstructionUnknown,
		PreservedWireBytes: bytes.Clone(data),
		FromWire:           true,
	}
	if len(files) == 0 {
		p.LeadingText = leadingBuf.String()
	} else {
		if files[0].PreservedWire != nil {
			p.LeadingText = files[0].PreservedWire.LeadingText
		}
		p.TrailingText = leadingBuf.String()
	}

	if opts.Reconstruction != nil {
		res, err := applyReconstructionMetadata(p, *opts.Reconstruction)
		if err != nil {
			return Patch{}, err
		}
		sealParsedPatch(&res)
		return res, nil
	}
	sealParsedPatch(&p)
	return p, nil
}

func inferFilePatchesFormat(files []FilePatch) (object.Format, bool) {
	var found object.Format
	record := func(f object.Format) bool {
		if !f.Valid() {
			return false
		}
		if !found.Valid() {
			found = f
			return false
		}
		return found != f
	}
	var inspect func(fp FilePatch) bool
	inspect = func(fp FilePatch) bool {
		if record(fp.Diff.Old.ID.Format()) || record(fp.Diff.New.ID.Format()) {
			return true
		}
		if len(fp.OldAbbrev) > object.SHA1.HexSize() || len(fp.NewAbbrev) > object.SHA1.HexSize() {
			if record(object.SHA256) {
				return true
			}
		}
		if fp.Diff.Old.Mode == object.ModeGitlink || fp.Diff.New.Mode == object.ModeGitlink {
			for _, h := range fp.Hunks {
				for _, hl := range h.Lines {
					s := strings.TrimSuffix(hl.Text, "\n")
					hexStr, ok := strings.CutPrefix(s, "Subproject commit ")
					if !ok {
						continue
					}
					hexStr = strings.TrimSuffix(hexStr, "-dirty")
					switch len(hexStr) {
					case object.SHA256.HexSize():
						if _, err := object.ParseID(object.SHA256, hexStr); err == nil {
							if record(object.SHA256) {
								return true
							}
						}
					case object.SHA1.HexSize():
						if _, err := object.ParseID(object.SHA1, hexStr); err == nil {
							if record(object.SHA1) {
								return true
							}
						}
					}
				}
			}
		}
		for _, sub := range fp.SplitHalves {
			if inspect(sub) {
				return true
			}
		}
		return false
	}
	for _, fp := range files {
		if inspect(fp) {
			return object.FormatUnset, true
		}
	}
	return found, false
}

func isTraditionalUnifiedStart(pLines []rawLine, idx int) bool {
	if idx+1 >= len(pLines) {
		return false
	}
	l0 := pLines[idx].stripped
	l1 := pLines[idx+1].stripped
	if !strings.HasPrefix(l0, "--- ") || !strings.HasPrefix(l1, "+++ ") {
		return false
	}
	// Avoid mistaking a commit message `---` separator for a traditional unified
	// header unless `@@ ` immediately follows `+++ `.
	return idx+2 < len(pLines) && strings.HasPrefix(pLines[idx+2].stripped, "@@ ")
}

func parseGitDiffSection(
	pLines []rawLine,
	startIdx int,
	leadingText string,
	cfg resolvedParseConfig,
) (FilePatch, int, error) {
	hdrLine := pLines[startIdx]
	rest := strings.TrimPrefix(hdrLine.stripped, "diff --git ")
	if rest == "" {
		return FilePatch{}, startIdx, &MalformedPatchError{
			Offset:  hdrLine.offset,
			Section: "header",
			Reason:  "empty diff --git header",
		}
	}

	rawOldHdr, rawNewHdr, hdrAmbiguous, err := parseDiffGitHeaderLabels(rest, hdrLine.offset, cfg)
	if err != nil {
		return FilePatch{}, startIdx, err
	}

	var (
		hasOldMode      bool
		oldMode         object.Mode
		hasNewMode      bool
		newMode         object.Mode
		hasNewFile      bool
		newFileMode     object.Mode
		hasDeletedFile  bool
		deletedFileMode object.Mode
		hasRenameFrom   bool
		renameFrom      string
		hasRenameTo     bool
		renameTo        string
		hasCopyFrom     bool
		copyFrom        string
		hasCopyTo       bool
		copyTo          string
		hasSimIndex     bool
		simPercent      int
		hasDissimIndex  bool
		dissimPercent   int
		hasIndexLine    bool
		oldAbbrev       string
		newAbbrev       string
		indexMode       object.Mode
		hasIndexMode    bool
	)

	idx := startIdx + 1
	for idx < len(pLines) {
		l := pLines[idx]
		s := l.stripped
		if strings.HasPrefix(s, "diff --git ") ||
			strings.HasPrefix(s, "diff --cc ") ||
			strings.HasPrefix(s, "diff --combined ") ||
			strings.HasPrefix(s, "--- ") ||
			strings.HasPrefix(s, "Binary files ") ||
			(strings.HasPrefix(s, "Files ") && strings.HasSuffix(s, " differ")) ||
			s == "GIT binary patch" ||
			strings.HasPrefix(s, "@@ ") {
			break
		}

		switch {
		case strings.HasPrefix(s, "old mode "):
			if hasOldMode || hasNewFile || hasDeletedFile {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "conflicting or duplicate 'old mode' header",
				}
			}
			m, err := parseOctalModeHeader(strings.TrimPrefix(s, "old mode "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasOldMode = true
			oldMode = m

		case strings.HasPrefix(s, "new mode "):
			if hasNewMode || hasNewFile || hasDeletedFile {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "conflicting or duplicate 'new mode' header",
				}
			}
			m, err := parseOctalModeHeader(strings.TrimPrefix(s, "new mode "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasNewMode = true
			newMode = m

		case strings.HasPrefix(s, "new file mode "):
			if hasNewFile || hasDeletedFile || hasOldMode || hasNewMode {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "conflicting or duplicate 'new file mode' header",
				}
			}
			m, err := parseOctalModeHeader(strings.TrimPrefix(s, "new file mode "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasNewFile = true
			newFileMode = m

		case strings.HasPrefix(s, "deleted file mode "):
			if hasDeletedFile || hasNewFile || hasOldMode || hasNewMode {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "conflicting or duplicate 'deleted file mode' header",
				}
			}
			m, err := parseOctalModeHeader(strings.TrimPrefix(s, "deleted file mode "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasDeletedFile = true
			deletedFileMode = m

		case strings.HasPrefix(s, "similarity index "):
			if hasSimIndex || hasDissimIndex {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "duplicate similarity/dissimilarity index header",
				}
			}
			pct, err := parsePercentHeader(strings.TrimPrefix(s, "similarity index "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasSimIndex = true
			simPercent = pct

		case strings.HasPrefix(s, "dissimilarity index "):
			if hasDissimIndex || hasSimIndex {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "duplicate similarity/dissimilarity index header",
				}
			}
			pct, err := parsePercentHeader(strings.TrimPrefix(s, "dissimilarity index "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasDissimIndex = true
			dissimPercent = pct

		case strings.HasPrefix(s, "rename from "):
			if hasRenameFrom || hasCopyFrom || hasCopyTo || hasNewFile || hasDeletedFile {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "conflicting or duplicate 'rename from' header",
				}
			}
			p, err := unquoteHeaderPath(strings.TrimPrefix(s, "rename from "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasRenameFrom = true
			renameFrom = p

		case strings.HasPrefix(s, "rename to "):
			if hasRenameTo || hasCopyFrom || hasCopyTo || hasNewFile || hasDeletedFile {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "conflicting or duplicate 'rename to' header",
				}
			}
			p, err := unquoteHeaderPath(strings.TrimPrefix(s, "rename to "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasRenameTo = true
			renameTo = p

		case strings.HasPrefix(s, "copy from "):
			if hasCopyFrom || hasRenameFrom || hasRenameTo || hasNewFile || hasDeletedFile {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "conflicting or duplicate 'copy from' header",
				}
			}
			p, err := unquoteHeaderPath(strings.TrimPrefix(s, "copy from "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasCopyFrom = true
			copyFrom = p

		case strings.HasPrefix(s, "copy to "):
			if hasCopyTo || hasRenameFrom || hasRenameTo || hasNewFile || hasDeletedFile {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "conflicting or duplicate 'copy to' header",
				}
			}
			p, err := unquoteHeaderPath(strings.TrimPrefix(s, "copy to "), l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasCopyTo = true
			copyTo = p

		case strings.HasPrefix(s, "index "):
			if hasIndexLine {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "header",
					Reason:  "duplicate 'index' header",
				}
			}
			oa, na, im, hasIM, err := parseIndexHeader(strings.TrimPrefix(s, "index "), cfg.format, l.offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			hasIndexLine = true
			oldAbbrev = oa
			newAbbrev = na
			indexMode = im
			hasIndexMode = hasIM

		default:
			return FilePatch{}, idx, &MalformedPatchError{
				Offset:  l.offset,
				Section: "header",
				Reason:  fmt.Sprintf("unrecognized extended header line %q", s),
			}
		}
		idx++
	}

	if hasOldMode != hasNewMode {
		return FilePatch{}, startIdx, &MalformedPatchError{
			Offset:  hdrLine.offset,
			Section: "header",
			Reason:  "'old mode' and 'new mode' headers must appear together",
		}
	}
	if hasRenameFrom != hasRenameTo {
		return FilePatch{}, startIdx, &MalformedPatchError{
			Offset:  hdrLine.offset,
			Section: "header",
			Reason:  "'rename from' and 'rename to' headers must appear together",
		}
	}
	if hasCopyFrom != hasCopyTo {
		return FilePatch{}, startIdx, &MalformedPatchError{
			Offset:  hdrLine.offset,
			Section: "header",
			Reason:  "'copy from' and 'copy to' headers must appear together",
		}
	}
	if hasIndexMode && (hasOldMode || hasNewFile || hasDeletedFile) {
		return FilePatch{}, startIdx, &MalformedPatchError{
			Offset:  hdrLine.offset,
			Section: "header",
			Reason:  "conflicting mode on 'index' line and explicit mode change header",
		}
	}

	var (
		hasMinusPlus bool
		minusLabel   string
		plusLabel    string
		isBinary     bool
		binaryNotice bool
		hasBinBody   bool
		binPatch     BinaryPatch
		hunks        []Hunk
	)

	if idx < len(pLines) {
		s := pLines[idx].stripped
		switch {
		case (strings.HasPrefix(s, "Binary files ") || strings.HasPrefix(s, "Files ")) && strings.HasSuffix(s, " differ"):
			isBinary = true
			binaryNotice = true
			idx++

		case s == "GIT binary patch":
			isBinary = true
			hasBinBody = true
			bp, nextIdx, err := parseGitBinaryBodies(pLines, idx+1, pLines[idx].offset)
			if err != nil {
				return FilePatch{}, idx, err
			}
			binPatch = bp
			idx = nextIdx

		case strings.HasPrefix(s, "--- "):
			if idx+1 >= len(pLines) || !strings.HasPrefix(pLines[idx+1].stripped, "+++ ") {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  pLines[idx].offset,
					Section: "labels",
					Reason:  "expected '+++ <new-label>' immediately after '--- <old-label>'",
				}
			}
			hasMinusPlus = true
			minusLabel = stripTrailingLabelTab(strings.TrimPrefix(pLines[idx].stripped, "--- "))
			plusLabel = stripTrailingLabelTab(strings.TrimPrefix(pLines[idx+1].stripped, "+++ "))
			if hasDeletedFile && plusLabel != "/dev/null" {
				return FilePatch{}, idx + 1, &MalformedPatchError{
					Offset:  pLines[idx+1].offset,
					Section: "labels",
					Reason:  fmt.Sprintf("deleted file must have '+++ /dev/null', got %q", plusLabel),
				}
			}
			if hasNewFile && minusLabel != "/dev/null" {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  pLines[idx].offset,
					Section: "labels",
					Reason:  fmt.Sprintf("new file must have '--- /dev/null', got %q", minusLabel),
				}
			}
			if !hasNewFile && minusLabel == "/dev/null" && (hasOldMode || hasRenameFrom || hasCopyFrom) {
				return FilePatch{}, idx, &MalformedPatchError{
					Offset:  pLines[idx].offset,
					Section: "labels",
					Reason:  "conflicting '--- /dev/null' with present old-side header",
				}
			}
			if !hasDeletedFile && plusLabel == "/dev/null" && (hasNewMode || hasRenameTo || hasCopyTo) {
				return FilePatch{}, idx + 1, &MalformedPatchError{
					Offset:  pLines[idx+1].offset,
					Section: "labels",
					Reason:  "conflicting '+++ /dev/null' with present new-side header",
				}
			}
			idx += 2
			parsedHunks, nextIdx, err := parseSectionHunks(pLines, idx, cfg)
			if err != nil {
				return FilePatch{}, nextIdx, err
			}
			hunks = parsedHunks
			idx = nextIdx

		case strings.HasPrefix(s, "@@ "):
			return FilePatch{}, idx, &MalformedPatchError{
				Offset:  pLines[idx].offset,
				Section: "hunk",
				Reason:  "hunk header '@@' appeared without preceding '---' and '+++' labels",
			}
		}
	}

	// Decode old and new paths and presence.
	var headerPath string
	hasHeaderPath := false
	if !hdrAmbiguous {
		hp1, ha1, hErr1 := decodeLabelPath(rawOldHdr, false, cfg, hdrLine.offset)
		hp2, ha2, hErr2 := decodeLabelPath(rawNewHdr, true, cfg, hdrLine.offset)
		if hErr1 == nil && hErr2 == nil && !ha1 && !ha2 && squashSlashes(hp1) == squashSlashes(hp2) {
			headerPath = hp1
			hasHeaderPath = true
		}
	}

	rawOld := rawOldHdr
	rawNew := rawNewHdr
	if hasMinusPlus {
		if minusLabel != "/dev/null" {
			rawOld = minusLabel
		}
		if plusLabel != "/dev/null" {
			rawNew = plusLabel
		}
		hdrAmbiguous = false
	}

	oldPath, oldAmbig, err := decodeLabelPath(rawOld, false, cfg, hdrLine.offset)
	if err != nil {
		return FilePatch{}, startIdx, err
	}
	newPath, newAmbig, err := decodeLabelPath(rawNew, true, cfg, hdrLine.offset)
	if err != nil {
		return FilePatch{}, startIdx, err
	}
	if hasRenameFrom {
		oldPath = applyRelativePrefix(renameFrom, cfg.relativePrefix)
		newPath = applyRelativePrefix(renameTo, cfg.relativePrefix)
		oldAmbig = false
		newAmbig = false
	} else if hasCopyFrom {
		oldPath = applyRelativePrefix(copyFrom, cfg.relativePrefix)
		newPath = applyRelativePrefix(copyTo, cfg.relativePrefix)
		oldAmbig = false
		newAmbig = false
	}
	if hdrAmbiguous && !hasRenameFrom && !hasCopyFrom {
		oldAmbig = true
		newAmbig = true
	}

	oldPresent := !hasNewFile && (!hasMinusPlus || minusLabel != "/dev/null")
	newPresent := !hasDeletedFile && (!hasMinusPlus || plusLabel != "/dev/null")
	if !oldPresent && !newPresent {
		return FilePatch{}, startIdx, &MalformedPatchError{
			Offset:  hdrLine.offset,
			Section: "header",
			Reason:  "patch section cannot have both sides absent (/dev/null)",
		}
	}

	var resolvedOldMode, resolvedNewMode object.Mode
	oldModeKnown := false
	newModeKnown := false
	switch {
	case hasNewFile:
		resolvedNewMode = newFileMode
		newModeKnown = true
	case hasDeletedFile:
		resolvedOldMode = deletedFileMode
		oldModeKnown = true
	case hasOldMode:
		resolvedOldMode = oldMode
		resolvedNewMode = newMode
		oldModeKnown = true
		newModeKnown = true
	case hasIndexMode:
		resolvedOldMode = indexMode
		resolvedNewMode = indexMode
		oldModeKnown = true
		newModeKnown = true
	}

	oldID, oldFullKnown := parseFullOrAbbrevID(oldAbbrev, cfg.format)
	newID, newFullKnown := parseFullOrAbbrevID(newAbbrev, cfg.format)
	if !oldPresent {
		oldID = object.ID{}
	}
	if !newPresent {
		newID = object.ID{}
	}

	var status diff.Status
	var score diff.Score
	switch {
	case !oldPresent:
		status = diff.StatusAdded
	case !newPresent:
		status = diff.StatusDeleted
	case hasRenameFrom:
		status = diff.StatusRenamed
		if hasSimIndex {
			score = diff.RawAdapterGitScore(simPercent)
		}
	case hasCopyFrom:
		status = diff.StatusCopied
		if hasSimIndex {
			score = diff.RawAdapterGitScore(simPercent)
		}
	default:
		status = diff.StatusModified
		if hasDissimIndex {
			score = diff.RawAdapterGitScore(dissimPercent)
		}
	}

	td := diff.TreeDifference{
		Status: status,
		Score:  score,
	}
	if oldPresent {
		td.Old = diff.Side{
			Present: true,
			Path:    oldPath,
			Mode:    resolvedOldMode,
			ID:      oldID,
		}
	} else {
		td.Old = diff.Side{
			Present: false,
			Path:    newPath,
		}
	}
	if newPresent {
		td.New = diff.Side{
			Present: true,
			Path:    newPath,
			Mode:    resolvedNewMode,
			ID:      newID,
		}
	} else {
		td.New = diff.Side{
			Present: false,
			Path:    oldPath,
		}
	}

	var rawSec strings.Builder
	for i := startIdx; i < idx; i++ {
		rawSec.WriteString(pLines[i].raw)
	}

	fp := FilePatch{
		Diff:                        td,
		Reconstruction:              ReconstructionUnknown,
		IsBinary:                    isBinary,
		HasBinaryPayload:            hasBinBody,
		Binary:                      binPatch,
		BinaryNotice:                binaryNotice,
		Hunks:                       hunks,
		IsRewrite:                   hasDissimIndex,
		RewriteDissimilarityPercent: dissimPercent,
		OldAbbrev:                   oldAbbrev,
		NewAbbrev:                   newAbbrev,
		OldAbbrevLen:                len(oldAbbrev),
		NewAbbrevLen:                len(newAbbrev),
		PreservedWire: &PreservedFileWire{
			LeadingText:        leadingText,
			RawSection:         rawSec.String(),
			RawOldLabel:        rawOld,
			RawNewLabel:        rawNew,
			AmbiguousOldLabel:  oldAmbig,
			AmbiguousNewLabel:  newAmbig,
			OldModeKnown:       oldModeKnown,
			NewModeKnown:       newModeKnown,
			OldFullIDKnown:     oldFullKnown,
			NewFullIDKnown:     newFullKnown,
			IndexMode:          indexMode,
			HasIndexLine:       hasIndexLine,
			hasExplicitNewMode: hasNewFile || hasOldMode,
			hasMinusPlus:       hasMinusPlus,
			rawMinusLabel:      minusLabel,
			rawPlusLabel:       plusLabel,
			hasHeaderPath:      hasHeaderPath,
			headerPath:         headerPath,
		},
	}
	return fp, idx, nil
}

func parseTraditionalUnifiedSection(
	pLines []rawLine,
	startIdx int,
	leadingText string,
	cfg resolvedParseConfig,
) (FilePatch, int, error) {
	minusLine := pLines[startIdx]
	plusLine := pLines[startIdx+1]
	minusLabel := stripTraditionalTimestamp(strings.TrimPrefix(minusLine.stripped, "--- "))
	plusLabel := stripTraditionalTimestamp(strings.TrimPrefix(plusLine.stripped, "+++ "))

	oldPresent := minusLabel != "/dev/null"
	newPresent := plusLabel != "/dev/null"
	if !oldPresent && !newPresent {
		return FilePatch{}, startIdx, &MalformedPatchError{
			Offset:  minusLine.offset,
			Section: "labels",
			Reason:  "traditional unified patch cannot have both sides /dev/null",
		}
	}

	var oldPath, newPath string
	var oldAmbig, newAmbig bool
	var err error
	if oldPresent {
		oldPath, oldAmbig, err = decodeLabelPath(minusLabel, false, cfg, minusLine.offset)
		if err != nil {
			return FilePatch{}, startIdx, err
		}
	}
	if newPresent {
		newPath, newAmbig, err = decodeLabelPath(plusLabel, true, cfg, plusLine.offset)
		if err != nil {
			return FilePatch{}, startIdx + 1, err
		}
	}
	if !oldPresent {
		oldPath = newPath
	}
	if !newPresent {
		newPath = oldPath
	}

	hunks, nextIdx, err := parseSectionHunks(pLines, startIdx+2, cfg)
	if err != nil {
		return FilePatch{}, nextIdx, err
	}
	if len(hunks) == 0 {
		return FilePatch{}, startIdx + 2, &MalformedPatchError{
			Offset:  plusLine.offset,
			Section: "hunk",
			Reason:  "traditional unified section has no hunks",
		}
	}

	status := diff.StatusModified
	if !oldPresent {
		status = diff.StatusAdded
	} else if !newPresent {
		status = diff.StatusDeleted
	}

	td := diff.TreeDifference{
		Status: status,
		Old:    diff.Side{Present: oldPresent, Path: oldPath},
		New:    diff.Side{Present: newPresent, Path: newPath},
	}

	var rawSec strings.Builder
	for i := startIdx; i < nextIdx; i++ {
		rawSec.WriteString(pLines[i].raw)
	}

	return FilePatch{
		Diff:           td,
		Reconstruction: ReconstructionUnknown,
		Hunks:          hunks,
		PreservedWire: &PreservedFileWire{
			LeadingText:        leadingText,
			RawSection:         rawSec.String(),
			RawOldLabel:        minusLabel,
			RawNewLabel:        plusLabel,
			AmbiguousOldLabel:  oldAmbig,
			AmbiguousNewLabel:  newAmbig,
			TraditionalUnified: true,
			rawMinusLabel:      strings.TrimPrefix(minusLine.stripped, "--- "),
			rawPlusLabel:       strings.TrimPrefix(plusLine.stripped, "+++ "),
		},
	}, nextIdx, nil
}

func parseDiffGitHeaderLabels(rest string, offset int, cfg resolvedParseConfig) (rawOld, rawNew string, ambiguous bool, err error) {
	if strings.HasPrefix(rest, "\"") {
		endQuote, err := findClosingCQuote(rest, offset)
		if err != nil {
			return "", "", false, err
		}
		rawOld = rest[:endQuote+1]
		rem := rest[endQuote+1:]
		if !strings.HasPrefix(rem, " ") || len(rem) < 2 {
			return "", "", false, &MalformedPatchError{
				Offset:  offset,
				Section: "header",
				Reason:  "missing second label in 'diff --git' header",
			}
		}
		rawNew = rem[1:]
		if strings.HasPrefix(rawNew, "\"") {
			end2, err := findClosingCQuote(rawNew, offset+endQuote+2)
			if err != nil || end2 != len(rawNew)-1 {
				return "", "", false, &MalformedPatchError{
					Offset:  offset + endQuote + 2,
					Section: "header",
					Reason:  "malformed quoted second label in 'diff --git' header",
				}
			}
		}
		return rawOld, rawNew, false, nil
	}

	// If second label is quoted:
	if qIdx := strings.Index(rest, " \""); qIdx > 0 {
		rawOld = rest[:qIdx]
		rawNew = rest[qIdx+1:]
		end2, err := findClosingCQuote(rawNew, offset+qIdx+1)
		if err != nil || end2 != len(rawNew)-1 {
			return "", "", false, &MalformedPatchError{
				Offset:  offset + qIdx + 1,
				Section: "header",
				Reason:  "malformed quoted second label in 'diff --git' header",
			}
		}
		return rawOld, rawNew, false, nil
	}

	// Both labels are unquoted. Collect all space positions.
	var spaces []int
	for i := 0; i < len(rest); i++ {
		if rest[i] == ' ' {
			spaces = append(spaces, i)
		}
	}
	if len(spaces) == 0 {
		return "", "", false, &MalformedPatchError{
			Offset:  offset,
			Section: "header",
			Reason:  "missing space between old and new labels in 'diff --git' header",
		}
	}
	if len(spaces) == 1 {
		sp := spaces[0]
		if sp == 0 || sp == len(rest)-1 {
			return "", "", false, &MalformedPatchError{
				Offset:  offset,
				Section: "header",
				Reason:  "empty label in 'diff --git' header",
			}
		}
		return rest[:sp], rest[sp+1:], false, nil
	}

	// Multiple spaces: try to find a unique split where old and new decode to the
	// same relative path.
	var matchingSplits []int
	for _, sp := range spaces {
		if sp == 0 || sp == len(rest)-1 {
			continue
		}
		left := rest[:sp]
		right := rest[sp+1:]
		lp, la, lErr := decodeLabelPath(left, false, cfg, offset)
		rp, ra, rErr := decodeLabelPath(right, true, cfg, offset)
		if lErr == nil && rErr == nil && !la && !ra && lp == rp {
			matchingSplits = append(matchingSplits, sp)
		}
	}
	if len(matchingSplits) == 1 {
		sp := matchingSplits[0]
		return rest[:sp], rest[sp+1:], false, nil
	}
	// Ambiguous split: take the middle space and mark ambiguous so "---"/"+++" can
	// disambiguate if present, or retain AmbiguousOldLabel/AmbiguousNewLabel if
	// header-only.
	mid := spaces[len(spaces)/2]
	return rest[:mid], rest[mid+1:], true, nil
}

func findClosingCQuote(s string, offset int) (int, error) {
	if len(s) < 2 || s[0] != '"' {
		return 0, &MalformedPatchError{
			Offset:  offset,
			Section: "quote",
			Reason:  "expected opening double quote",
		}
	}
	i := 1
	for i < len(s) {
		if s[i] == '"' {
			// Verify valid escapes by unquoting.
			if _, _, err := quote.UnquoteCStyle(s[:i+1]); err != nil {
				return 0, &MalformedPatchError{
					Offset:  offset,
					Section: "quote",
					Reason:  err.Error(),
					Cause:   err,
				}
			}
			return i, nil
		}
		if s[i] == '\\' {
			i += 2
			continue
		}
		i++
	}
	return 0, &MalformedPatchError{
		Offset:  offset,
		Section: "quote",
		Reason:  "unterminated C-quoted path",
	}
}

func decodeLabelPath(rawLabel string, isNew bool, cfg resolvedParseConfig, offset int) (path string, ambiguous bool, err error) {
	if rawLabel == "/dev/null" {
		return "/dev/null", false, nil
	}
	unquoted := rawLabel
	if strings.HasPrefix(rawLabel, "\"") {
		u, rest, uErr := quote.UnquoteCStyle(rawLabel)
		if uErr != nil || rest != "" {
			return "", false, &MalformedPatchError{
				Offset:  offset,
				Section: "quote",
				Reason:  fmt.Sprintf("invalid C-quoted path %q: %v", rawLabel, uErr),
				Cause:   uErr,
			}
		}
		unquoted = u
	}

	if cfg.hasExplicitPrefix {
		expPfx := cfg.srcPrefix
		if isNew {
			expPfx = cfg.dstPrefix
		}
		if expPfx == "" {
			return applyRelativePrefix(unquoted, cfg.relativePrefix), false, nil
		}
		if strings.HasPrefix(unquoted, expPfx) {
			return applyRelativePrefix(strings.TrimPrefix(unquoted, expPfx), cfg.relativePrefix), false, nil
		}
		return applyRelativePrefix(unquoted, cfg.relativePrefix), true, nil
	}

	if cfg.stripComponents == 0 {
		return applyRelativePrefix(unquoted, cfg.relativePrefix), false, nil
	}

	p := unquoted
	for k := 0; k < cfg.stripComponents; k++ {
		sl := strings.IndexByte(p, '/')
		if sl < 0 {
			return applyRelativePrefix(unquoted, cfg.relativePrefix), true, nil
		}
		p = p[sl+1:]
	}
	if p == "" {
		return applyRelativePrefix(unquoted, cfg.relativePrefix), true, nil
	}
	return applyRelativePrefix(p, cfg.relativePrefix), false, nil
}

func applyRelativePrefix(path, relPrefix string) string {
	if relPrefix == "" || path == "" || path == "/dev/null" || strings.HasPrefix(path, "/") {
		return path
	}
	rel := strings.TrimRight(relPrefix, "/")
	if rel == "" {
		return path
	}
	return rel + "/" + path
}

func stripTrailingLabelTab(label string) string {
	return strings.TrimSuffix(label, "\t")
}

func stripTraditionalTimestamp(label string) string {
	trimmed := strings.TrimSuffix(label, "\r")
	if strings.HasPrefix(trimmed, "\"") {
		if idx, err := findClosingCQuote(trimmed, 0); err == nil {
			return trimmed[:idx+1]
		}
	}
	if stripped, ok := trimUnifiedTimestampSuffix(trimmed); ok {
		return stripped
	}
	if tab := strings.IndexByte(trimmed, '\t'); tab >= 0 {
		return trimmed[:tab]
	}
	return trimmed
}

func parseOctalModeHeader(val string, offset int) (object.Mode, error) {
	if len(val) != 6 {
		return 0, &MalformedPatchError{
			Offset:  offset,
			Section: "mode",
			Reason:  fmt.Sprintf("mode %q must be 6 octal digits", val),
		}
	}
	u, err := strconv.ParseUint(val, 8, 32)
	if err != nil {
		return 0, &MalformedPatchError{
			Offset:  offset,
			Section: "mode",
			Reason:  fmt.Sprintf("invalid octal mode %q", val),
			Cause:   err,
		}
	}
	m := object.Mode(u)
	if _, ok := diff.InterpretedMode(m); !ok {
		return 0, &MalformedPatchError{
			Offset:  offset,
			Section: "mode",
			Reason:  fmt.Sprintf("unsupported git file mode %06o", u),
		}
	}
	return m, nil
}

func parsePercentHeader(val string, offset int) (int, error) {
	if !strings.HasSuffix(val, "%") {
		return 0, &MalformedPatchError{
			Offset:  offset,
			Section: "similarity",
			Reason:  fmt.Sprintf("percentage header %q must end with '%%'", val),
		}
	}
	numStr := strings.TrimSuffix(val, "%")
	if numStr == "" {
		return 0, &MalformedPatchError{
			Offset:  offset,
			Section: "similarity",
			Reason:  "empty percentage value",
		}
	}
	for i := 0; i < len(numStr); i++ {
		if numStr[i] < '0' || numStr[i] > '9' {
			return 0, &MalformedPatchError{
				Offset:  offset,
				Section: "similarity",
				Reason:  fmt.Sprintf("non-numeric percentage %q", val),
			}
		}
	}
	n, err := strconv.Atoi(numStr)
	if err != nil || n < 0 || n > 100 {
		return 0, &MalformedPatchError{
			Offset:  offset,
			Section: "similarity",
			Reason:  fmt.Sprintf("percentage %q out of range 0..100", val),
		}
	}
	return n, nil
}

func unquoteHeaderPath(val string, offset int) (string, error) {
	if val == "" {
		return "", &MalformedPatchError{
			Offset:  offset,
			Section: "header",
			Reason:  "empty path in rename/copy header",
		}
	}
	if strings.HasPrefix(val, "\"") {
		u, rest, err := quote.UnquoteCStyle(val)
		if err != nil || rest != "" {
			return "", &MalformedPatchError{
				Offset:  offset,
				Section: "quote",
				Reason:  fmt.Sprintf("invalid quoted path %q: %v", val, err),
				Cause:   err,
			}
		}
		return u, nil
	}
	return val, nil
}

func parseIndexHeader(val string, format object.Format, offset int) (oldAbbrev, newAbbrev string, mode object.Mode, hasMode bool, err error) {
	parts := strings.Split(val, " ")
	if len(parts) < 1 || len(parts) > 2 {
		return "", "", 0, false, &MalformedPatchError{
			Offset:  offset,
			Section: "index",
			Reason:  fmt.Sprintf("invalid index header %q", val),
		}
	}
	dots := strings.Index(parts[0], "..")
	if dots <= 0 || dots+2 >= len(parts[0]) || strings.Contains(parts[0][dots+2:], ".") {
		return "", "", 0, false, &MalformedPatchError{
			Offset:  offset,
			Section: "index",
			Reason:  fmt.Sprintf("invalid index range %q", parts[0]),
		}
	}
	oldAbbrev = parts[0][:dots]
	newAbbrev = parts[0][dots+2:]
	maxHex := object.SHA256.HexSize()
	if format.Valid() {
		maxHex = format.HexSize()
	}
	if err := validateHexPrefix(oldAbbrev, maxHex, offset); err != nil {
		return "", "", 0, false, err
	}
	if err := validateHexPrefix(newAbbrev, maxHex, offset); err != nil {
		return "", "", 0, false, err
	}
	if len(parts) == 2 {
		m, mErr := parseOctalModeHeader(parts[1], offset)
		if mErr != nil {
			return "", "", 0, false, mErr
		}
		mode = m
		hasMode = true
	}
	return oldAbbrev, newAbbrev, mode, hasMode, nil
}

func validateHexPrefix(hex string, maxHex int, offset int) error {
	if len(hex) < object.MinAbbrevLen || len(hex) > maxHex {
		return &MalformedPatchError{
			Offset:  offset,
			Section: "index",
			Reason:  fmt.Sprintf("index object ID %q length must be in %d..%d", hex, object.MinAbbrevLen, maxHex),
		}
	}
	for i := 0; i < len(hex); i++ {
		c := hex[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return &MalformedPatchError{
				Offset:  offset,
				Section: "index",
				Reason:  fmt.Sprintf("index object ID %q contains non-lowercase-hex character %q", hex, c),
			}
		}
	}
	return nil
}

func parseFullOrAbbrevID(abbrev string, format object.Format) (object.ID, bool) {
	if !format.Valid() {
		if len(abbrev) == object.SHA256.HexSize() {
			id, err := object.ParseID(object.SHA256, abbrev)
			if err == nil {
				return id, true
			}
		}
		return object.ID{}, false
	}
	if len(abbrev) != format.HexSize() {
		return object.ID{}, false
	}
	id, err := object.ParseID(format, abbrev)
	if err != nil {
		return object.ID{}, false
	}
	return id, true
}

func parseGitBinaryBodies(pLines []rawLine, startIdx int, hdrOffset int) (BinaryPatch, int, error) {
	fwd, nextIdx, err := parseOneGitBinaryBody(pLines, startIdx, hdrOffset)
	if err != nil {
		return BinaryPatch{}, nextIdx, err
	}
	rev, endIdx, err := parseOneGitBinaryBody(pLines, nextIdx, hdrOffset)
	if err != nil {
		return BinaryPatch{}, endIdx, err
	}
	return BinaryPatch{Forward: fwd, Reverse: rev}, endIdx, nil
}

func parseOneGitBinaryBody(pLines []rawLine, startIdx int, fallbackOffset int) (BinaryBody, int, error) {
	if startIdx >= len(pLines) {
		return BinaryBody{}, startIdx, &MalformedPatchError{
			Offset:  fallbackOffset,
			Section: "binary_body",
			Reason:  "unexpected EOF expecting 'literal <n>' or 'delta <n>'",
		}
	}
	hdr := pLines[startIdx]
	var b85Lines []string
	idx := startIdx + 1
	foundBlank := false
	for idx < len(pLines) {
		l := pLines[idx]
		if l.stripped == "" {
			if !l.hasNL {
				return BinaryBody{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "binary_body",
					Reason:  "binary body terminator line lacks LF",
				}
			}
			foundBlank = true
			idx++
			break
		}
		b85Lines = append(b85Lines, l.stripped)
		idx++
	}
	if !foundBlank {
		return BinaryBody{}, idx, &MalformedPatchError{
			Offset:  hdr.offset,
			Section: "binary_body",
			Reason:  "unterminated binary patch body (missing blank separator line)",
		}
	}
	body, err := DecodeBinaryBody(hdr.stripped, b85Lines, hdr.offset)
	if err != nil {
		return BinaryBody{}, startIdx, err
	}
	return body, idx, nil
}

func parseSectionHunks(pLines []rawLine, startIdx int, cfg resolvedParseConfig) ([]Hunk, int, error) {
	var hunks []Hunk
	idx := startIdx
	for idx < len(pLines) {
		l := pLines[idx]
		s := l.stripped
		if strings.HasPrefix(s, "diff --git ") ||
			strings.HasPrefix(s, "diff --cc ") ||
			strings.HasPrefix(s, "diff --combined ") ||
			isTraditionalUnifiedStart(pLines, idx) {
			break
		}
		if !strings.HasPrefix(s, "@@ ") {
			if len(hunks) > 0 && !strings.HasPrefix(s, "@@") &&
				!strings.HasPrefix(s, "old mode ") &&
				!strings.HasPrefix(s, "new mode ") &&
				!strings.HasPrefix(s, "new file mode ") &&
				!strings.HasPrefix(s, "deleted file mode ") &&
				!strings.HasPrefix(s, "similarity index ") &&
				!strings.HasPrefix(s, "dissimilarity index ") &&
				!strings.HasPrefix(s, "rename from ") &&
				!strings.HasPrefix(s, "rename to ") &&
				!strings.HasPrefix(s, "copy from ") &&
				!strings.HasPrefix(s, "copy to ") &&
				!strings.HasPrefix(s, "index ") &&
				!strings.HasPrefix(s, "GIT binary patch") &&
				!strings.HasPrefix(s, "\\ ") {
				break
			}
			return nil, idx, &MalformedPatchError{
				Offset:  l.offset,
				Section: "hunk",
				Reason:  fmt.Sprintf("expected hunk header '@@ ... @@', got %q", s),
			}
		}
		h, nextIdx, err := parseOneHunk(pLines, idx, cfg)
		if err != nil {
			return nil, nextIdx, err
		}
		hunks = append(hunks, h)
		idx = nextIdx
	}
	return hunks, idx, nil
}

func parseOneHunk(pLines []rawLine, startIdx int, cfg resolvedParseConfig) (Hunk, int, error) {
	hdrLine := pLines[startIdx]
	oldStart, oldCount, newStart, newCount, heading, err := parseOrdinaryHunkHeader(hdrLine.stripped, hdrLine.offset)
	if err != nil {
		return Hunk{}, startIdx, err
	}

	idx := startIdx + 1
	remLines := max(len(pLines)-idx, 0)
	capHint := min(max(oldCount, newCount), remLines)
	if oldCount >= 0 && newCount >= 0 && oldCount <= remLines && newCount <= remLines {
		capHint = min(oldCount+newCount, remLines)
	}
	hLines := make([]HunkLine, 0, capHint)
	oldSeen := 0
	newSeen := 0

	for (oldSeen < oldCount || newSeen < newCount) && idx < len(pLines) {
		l := pLines[idx]
		s := l.stripped
		if s == "" && cfg.suppressBlankEmpty && l.hasNL {
			if oldSeen >= oldCount || newSeen >= newCount {
				return Hunk{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "hunk_body",
					Reason:  "context line exceeds declared hunk range count",
				}
			}
			hLines = append(hLines, HunkLine{
				Kind:       LineContext,
				OldIndex:   max(oldStart-1, 0) + oldSeen,
				NewIndex:   max(newStart-1, 0) + newSeen,
				Text:       "\n",
				HasNewline: true,
			})
			oldSeen++
			newSeen++
			idx++
			continue
		}
		if len(s) == 0 {
			return Hunk{}, idx, &MalformedPatchError{
				Offset:  l.offset,
				Section: "hunk_body",
				Reason:  "empty line inside hunk without suppress-blank-empty enabled",
			}
		}

		ind := s[0]
		hasNL := l.hasNL
		lineText := l.raw[1:]
		switch ind {
		case ' ':
			if oldSeen >= oldCount || newSeen >= newCount {
				return Hunk{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "hunk_body",
					Reason:  "context line exceeds declared hunk range count",
				}
			}
			hLines = append(hLines, HunkLine{
				Kind:       LineContext,
				OldIndex:   max(oldStart-1, 0) + oldSeen,
				NewIndex:   max(newStart-1, 0) + newSeen,
				Text:       lineText,
				HasNewline: hasNL,
			})
			oldSeen++
			newSeen++
			idx++

		case '-':
			if oldSeen >= oldCount {
				return Hunk{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "hunk_body",
					Reason:  "removed line exceeds declared old hunk range count",
				}
			}
			hLines = append(hLines, HunkLine{
				Kind:       LineRemoved,
				OldIndex:   max(oldStart-1, 0) + oldSeen,
				NewIndex:   -1,
				Text:       lineText,
				HasNewline: hasNL,
			})
			oldSeen++
			idx++

		case '+':
			if newSeen >= newCount {
				return Hunk{}, idx, &MalformedPatchError{
					Offset:  l.offset,
					Section: "hunk_body",
					Reason:  "added line exceeds declared new hunk range count",
				}
			}
			hLines = append(hLines, HunkLine{
				Kind:       LineAdded,
				OldIndex:   -1,
				NewIndex:   max(newStart-1, 0) + newSeen,
				Text:       lineText,
				HasNewline: hasNL,
			})
			newSeen++
			idx++

		case '\\':
			return Hunk{}, idx, &MalformedPatchError{
				Offset:  l.offset,
				Section: "hunk_body",
				Reason:  "misplaced '\\ No newline at end of file' marker",
			}

		default:
			return Hunk{}, idx, &MalformedPatchError{
				Offset:  l.offset,
				Section: "hunk_body",
				Reason:  fmt.Sprintf("unexpected hunk line indicator %q", ind),
			}
		}

		// Check if the immediately following line is a `\ No newline at end of file`
		// marker applying to the line we just added!
		if idx < len(pLines) && strings.HasPrefix(pLines[idx].stripped, "\\ ") {
			mLine := pLines[idx]
			if len(mLine.stripped) < 12 {
				return Hunk{}, idx, &MalformedPatchError{
					Offset:  mLine.offset,
					Section: "hunk_body",
					Reason:  fmt.Sprintf("malformed no-newline marker %q", mLine.stripped),
				}
			}
			last := &hLines[len(hLines)-1]
			if !last.HasNewline {
				return Hunk{}, idx, &MalformedPatchError{
					Offset:  mLine.offset,
					Section: "hunk_body",
					Reason:  "duplicate no-newline marker on the same line",
				}
			}
			last.HasNewline = false
			last.Text = strings.TrimSuffix(last.Text, "\n")
			idx++
		}
	}

	if oldSeen != oldCount || newSeen != newCount {
		return Hunk{}, idx, &MalformedPatchError{
			Offset:  hdrLine.offset,
			Section: "hunk_body",
			Reason:  fmt.Sprintf("truncated hunk body: got %d old and %d new lines, expected %d old and %d new", oldSeen, newSeen, oldCount, newCount),
		}
	}
	if idx < len(pLines) && strings.HasPrefix(pLines[idx].stripped, "\\ ") {
		return Hunk{}, idx, &MalformedPatchError{
			Offset:  pLines[idx].offset,
			Section: "hunk_body",
			Reason:  "dangling '\\ No newline at end of file' marker after completed hunk",
		}
	}

	oldZero := 0
	if oldStart > 0 {
		oldZero = oldStart - 1
	}
	newZero := 0
	if newStart > 0 {
		newZero = newStart - 1
	}

	return Hunk{
		OldStart:          oldStart,
		OldCount:          oldCount,
		NewStart:          newStart,
		NewCount:          newCount,
		OldStartZeroBased: oldZero,
		NewStartZeroBased: newZero,
		Heading:           heading,
		Lines:             hLines,
		PreservedHeader:   hdrLine.stripped,
	}, idx, nil
}

func parseOrdinaryHunkHeader(line string, offset int) (oldStart, oldCount, newStart, newCount int, heading string, err error) {
	if !strings.HasPrefix(line, "@@ -") {
		return 0, 0, 0, 0, "", &MalformedPatchError{
			Offset:  offset,
			Section: "hunk_header",
			Reason:  fmt.Sprintf("invalid hunk header %q", line),
		}
	}
	rest := line[len("@@ -"):]
	endAt := strings.Index(rest, " @@")
	if endAt < 0 {
		return 0, 0, 0, 0, "", &MalformedPatchError{
			Offset:  offset,
			Section: "hunk_header",
			Reason:  fmt.Sprintf("missing closing ' @@' in hunk header %q", line),
		}
	}
	rangePart := rest[:endAt]
	afterAt := rest[endAt+len(" @@"):]
	if afterAt != "" {
		if !strings.HasPrefix(afterAt, " ") {
			return 0, 0, 0, 0, "", &MalformedPatchError{
				Offset:  offset,
				Section: "hunk_header",
				Reason:  fmt.Sprintf("invalid trailing characters %q after '@@'", afterAt),
			}
		}
		heading = afterAt[1:]
	}

	plusIdx := strings.Index(rangePart, " +")
	if plusIdx <= 0 {
		return 0, 0, 0, 0, "", &MalformedPatchError{
			Offset:  offset,
			Section: "hunk_header",
			Reason:  fmt.Sprintf("missing ' +<new-range>' in hunk header %q", line),
		}
	}
	oldRangeStr := rangePart[:plusIdx]
	newRangeStr := rangePart[plusIdx+2:]

	if oldRangeStr == "?,?" {
		return 0, 0, 0, 0, "", &MalformedPatchError{
			Offset:  offset,
			Section: "hunk_header",
			Reason:  "irreversible rewrite hunk '@@ -?,?' is not supported",
		}
	}
	oldStart, oldCount, err = parseOneUnifiedRange(oldRangeStr, offset)
	if err != nil {
		return 0, 0, 0, 0, "", err
	}
	newStart, newCount, err = parseOneUnifiedRange(newRangeStr, offset)
	if err != nil {
		return 0, 0, 0, 0, "", err
	}
	return oldStart, oldCount, newStart, newCount, heading, nil
}

func parseOneUnifiedRange(s string, offset int) (start, count int, err error) {
	if comma := strings.IndexByte(s, ','); comma >= 0 {
		st, err1 := parseNonNegInt(s[:comma])
		ct, err2 := parseNonNegInt(s[comma+1:])
		if err1 != nil || err2 != nil {
			return 0, 0, &MalformedPatchError{
				Offset:  offset,
				Section: "hunk_header",
				Reason:  fmt.Sprintf("invalid hunk range %q", s),
			}
		}
		if st == 0 && ct > 0 {
			return 0, 0, &MalformedPatchError{
				Offset:  offset,
				Section: "hunk_header",
				Reason:  fmt.Sprintf("impossible hunk range %q (start 0 with non-zero count %d)", s, ct),
			}
		}
		return st, ct, nil
	}
	st, err1 := parseNonNegInt(s)
	if err1 != nil {
		return 0, 0, &MalformedPatchError{
			Offset:  offset,
			Section: "hunk_header",
			Reason:  fmt.Sprintf("invalid hunk range %q", s),
		}
	}
	if st == 0 {
		return 0, 0, &MalformedPatchError{
			Offset:  offset,
			Section: "hunk_header",
			Reason:  fmt.Sprintf("impossible hunk range %q (start 0 implies count 1)", s),
		}
	}
	return st, 1, nil
}

func parseNonNegInt(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty integer")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("non-digit")
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("out of range")
	}
	return v, nil
}
