package config

import (
	"context"
)

// EditBytes applies op to raw configuration wire bytes, preserving all bytes
// outside selected setting records or renamed/removed headers.
func EditBytes(data []byte, origin Origin, op EditOp) ([]byte, error) {
	return EditBytesContext(context.Background(), data, origin, op)
}

// EditBytesContext applies op to raw configuration wire bytes under ctx,
// threading ctx into any regex value selector evaluation.
func EditBytesContext(ctx context.Context, data []byte, origin Origin, op EditOp) ([]byte, error) {
	if ctx == nil {
		panic("config: nil context.Context in EditBytesContext is misuse")
	}
	if err := ValidateEditOp(op); err != nil {
		return nil, err
	}
	if origin.Kind == OriginKindBlob {
		return nil, &InvalidEditError{Reason: "blob configuration source is read-only"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	events, entries, err := ParseEvents(data, origin)
	if err != nil {
		return nil, err
	}

	var out []byte
	switch op.Kind {
	case EditSet, EditAdd, EditUnset, EditUnsetAll, EditReplaceAll:
		out, err = editKeyBytes(ctx, data, origin, events, entries, op)
	case EditRenameSection, EditCopySection, EditRemoveSection:
		out, err = editSectionBytes(data, origin, events, op)
	default:
		return nil, &InvalidEditError{Reason: "unknown edit operation kind"}
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func editKeyBytes(
	ctx context.Context,
	data []byte,
	origin Origin,
	events []SyntaxEvent,
	entries []Entry,
	op EditOp,
) ([]byte, error) {
	targetKey, _ := op.Key.Validate()
	targetSec := targetKey.SectionKey()

	rawSecName := targetKey.Section()
	if op.RawSection != "" {
		rawSecName = op.RawSection
	}
	rawVarName := targetKey.Name()
	if op.RawName != "" {
		rawVarName = op.RawName
	}

	var formattedLine string
	isWrite := op.Kind == EditSet || op.Kind == EditAdd || op.Kind == EditReplaceAll
	if isWrite {
		var err error
		formattedLine, err = FormatEntry(rawVarName, op.Value, op.Valueless, op.Comment)
		if err != nil {
			return nil, err
		}
	}

	lastMatchingSecEvIdx := -1
	lastEntryEvIdxInMatchingSec := -1
	var matchedEntryEvents []SyntaxEvent

	inMatchingSec := false
	for i, ev := range events {
		switch ev.Kind {
		case EventSection:
			if ev.Section.Equal(targetSec) {
				inMatchingSec = true
				lastMatchingSecEvIdx = i
				lastEntryEvIdxInMatchingSec = -1
			} else {
				inMatchingSec = false
			}
		case EventEntry:
			if inMatchingSec {
				lastEntryEvIdxInMatchingSec = i
			}
			if op.Kind != EditAdd && ev.EntryIndex >= 0 && ev.EntryIndex < len(entries) {
				entry := entries[ev.EntryIndex]
				if entry.Key.Equal(targetKey) {
					matched, err := op.Selector.MatchEntry(ctx, entry)
					if err != nil {
						return nil, err
					}
					if matched {
						matchedEntryEvents = append(matchedEntryEvents, ev)
					}
				}
			}
		}
	}

	switch op.Kind {
	case EditSet:
		if len(matchedEntryEvents) > 1 {
			return nil, &ConflictError{
				Origin:  origin,
				Key:     &targetKey,
				Matches: len(matchedEntryEvents),
				Reason:  "key has multiple matching values",
			}
		}
	case EditUnset:
		if len(matchedEntryEvents) != 1 {
			return nil, &ConflictError{
				Origin:  origin,
				Key:     &targetKey,
				Matches: len(matchedEntryEvents),
				Reason:  "unset requires exactly one matching entry",
			}
		}
	case EditUnsetAll:
		if len(matchedEntryEvents) == 0 {
			return nil, &ConflictError{
				Origin:  origin,
				Key:     &targetKey,
				Matches: 0,
				Reason:  "unset-all matched no entries",
			}
		}
	}

	// Case 1: Replacing or removing existing matched entry records.
	if len(matchedEntryEvents) > 0 && op.Kind != EditAdd {
		out := make([]byte, 0, len(data)+len(formattedLine)+1)
		copyBegin := 0
		for i, ev := range matchedEntryEvents {
			copyEnd := ev.RecordBegin
			replaceEnd := ev.End
			isLast := i == len(matchedEntryEvents)-1

			if isWrite && isLast {
				if copyEnd > copyBegin {
					out = append(out, data[copyBegin:copyEnd]...)
				}
				if copyEnd > 0 && data[copyEnd-1] != '\n' {
					out = append(out, '\n')
				}
				out = append(out, formattedLine...)
			} else {
				// Removing this entry record (Unset, UnsetAll, or non-last in ReplaceAll).
				// If the entry was on the same physical line after a [section] header
				// (copyEnd > 0 && data[copyEnd-1] != '\n'), preserve the trailing line
				// ending so the [section] header does not fuse with the next line.
				if copyEnd > 0 && data[copyEnd-1] != '\n' {
					replaceEnd = trimTrailingLineEndingOffset(data, copyEnd, replaceEnd)
				}
				if copyEnd > copyBegin {
					out = append(out, data[copyBegin:copyEnd]...)
				}
			}
			copyBegin = replaceEnd
		}
		if copyBegin < len(data) {
			out = append(out, data[copyBegin:]...)
		}
		return out, nil
	}

	// Case 2: Inserting a new entry (Set/ReplaceAll with 0 matches, or Add).
	if lastMatchingSecEvIdx >= 0 {
		var insertOffset int
		if lastEntryEvIdxInMatchingSec >= 0 {
			insertOffset = events[lastEntryEvIdxInMatchingSec].End
		} else {
			insertOffset = sectionHeaderInsertionEnd(data, events[lastMatchingSecEvIdx].End)
		}
		out := make([]byte, 0, len(data)+len(formattedLine)+1)
		out = append(out, data[:insertOffset]...)
		if insertOffset > 0 && data[insertOffset-1] != '\n' {
			out = append(out, '\n')
		}
		out = append(out, formattedLine...)
		out = append(out, data[insertOffset:]...)
		return out, nil
	}

	// No matching section exists: append a new section header and the entry at EOF.
	secHeader := formatRawSectionHeader(rawSecName, targetKey.Subsection(), targetKey.HasSubsection())
	out := make([]byte, 0, len(data)+len(secHeader)+len(formattedLine)+1)
	out = append(out, data...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, secHeader...)
	out = append(out, formattedLine...)
	return out, nil
}

// sectionHeaderInsertionEnd advances from the closing ']' of a section header
// across any same-line horizontal whitespace and inline comment to include the
// line ending ('\r\n' or '\n') of that section header line.
func sectionHeaderInsertionEnd(data []byte, secCloseOffset int) int {
	i := secCloseOffset
	for i < len(data) && (data[i] == ' ' || data[i] == '\t') {
		i++
	}
	if i < len(data) && (data[i] == '#' || data[i] == ';') {
		for i < len(data) && data[i] != '\n' {
			i++
		}
	}
	if i < len(data) && data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
		return i + 2
	}
	if i < len(data) && data[i] == '\n' {
		return i + 1
	}
	if i == len(data) {
		return i
	}
	return secCloseOffset
}

func trimTrailingLineEndingOffset(data []byte, begin, end int) int {
	if end > begin && data[end-1] == '\n' {
		if end-1 > begin && data[end-2] == '\r' {
			return end - 2
		}
		return end - 1
	}
	return end
}

func editSectionBytes(data []byte, origin Origin, events []SyntaxEvent, op EditOp) ([]byte, error) {
	oldSec, _ := op.OldSection.Validate()

	type sectionSpan struct {
		secEvIdx       int
		nextSecEvIdx   int
		headerLineFrom int
		headerAfterEnd int
		sectionEnd     int
	}

	var matchedSections []sectionSpan
	for i, ev := range events {
		if ev.Kind != EventSection || !ev.Section.Equal(oldSec) {
			continue
		}
		nextSecIdx := -1
		secEnd := len(data)
		for j := i + 1; j < len(events); j++ {
			if events[j].Kind == EventSection {
				nextSecIdx = j
				secEnd = startOfLineForOffset(data, events[j].Begin)
				break
			}
		}
		hdrFrom := startOfSameLineHorizontalSpace(data, ev.Begin)
		hdrAfter := consumeRestOfHeaderLine(data, ev.End)
		matchedSections = append(matchedSections, sectionSpan{
			secEvIdx:       i,
			nextSecEvIdx:   nextSecIdx,
			headerLineFrom: hdrFrom,
			headerAfterEnd: hdrAfter,
			sectionEnd:     secEnd,
		})
	}

	if len(matchedSections) == 0 {
		return nil, &ConflictError{
			Origin:  origin,
			Section: &oldSec,
			Matches: 0,
			Reason:  "no such section",
		}
	}

	switch op.Kind {
	case EditRemoveSection:
		// Remove each matching section header and its EventEntry records, while
		// preserving standalone comments inside the section.
		type byteRange struct{ from, to int }
		var removals []byteRange
		for _, ms := range matchedSections {
			endIdx := len(events)
			if ms.nextSecEvIdx >= 0 {
				endIdx = ms.nextSecEvIdx
			}
			firstEntryInSec := -1
			for k := ms.secEvIdx + 1; k < endIdx; k++ {
				if events[k].Kind == EventEntry {
					firstEntryInSec = k
					break
				}
			}
			if firstEntryInSec >= 0 && events[firstEntryInSec].RecordBegin < ms.headerAfterEnd {
				to := events[firstEntryInSec].End
				if ms.headerLineFrom > 0 && data[ms.headerLineFrom-1] != '\n' {
					to = trimTrailingLineEndingOffset(data, ms.headerLineFrom, to)
				}
				removals = append(removals, byteRange{
					from: ms.headerLineFrom,
					to:   to,
				})
				for k := firstEntryInSec + 1; k < endIdx; k++ {
					if events[k].Kind == EventEntry {
						removals = append(removals, byteRange{
							from: events[k].RecordBegin,
							to:   events[k].End,
						})
					}
				}
			} else {
				to := ms.headerAfterEnd
				if ms.headerLineFrom > 0 && data[ms.headerLineFrom-1] != '\n' {
					to = trimTrailingLineEndingOffset(data, ms.headerLineFrom, to)
				}
				removals = append(removals, byteRange{
					from: ms.headerLineFrom,
					to:   to,
				})
				for k := ms.secEvIdx + 1; k < endIdx; k++ {
					if events[k].Kind == EventEntry {
						removals = append(removals, byteRange{
							from: events[k].RecordBegin,
							to:   events[k].End,
						})
					}
				}
			}
		}

		var out []byte
		pos := 0
		for _, r := range removals {
			if r.from > pos {
				out = append(out, data[pos:r.from]...)
			}
			if r.to > pos {
				pos = r.to
			}
		}
		if pos < len(data) {
			out = append(out, data[pos:]...)
		}
		return out, nil

	case EditRenameSection:
		newSec, _ := op.NewSection.Validate()
		rawNewSec := newSec.Section()
		if op.RawSection != "" {
			rawNewSec = op.RawSection
		}
		newHdr := formatRawSectionHeader(rawNewSec, newSec.Subsection(), newSec.HasSubsection())

		var out []byte
		pos := 0
		for _, ms := range matchedSections {
			secEv := events[ms.secEvIdx]
			if ms.headerLineFrom > pos {
				out = append(out, data[pos:ms.headerLineFrom]...)
			}
			out = append(out, newHdr...)
			afterBracket := secEv.End
			for afterBracket < len(data) && (data[afterBracket] == ' ' || data[afterBracket] == '\t') {
				afterBracket++
			}
			if afterBracket < len(data) && data[afterBracket] == '\r' && afterBracket+1 < len(data) && data[afterBracket+1] == '\n' {
				pos = afterBracket + 2
			} else if afterBracket < len(data) && data[afterBracket] == '\n' {
				pos = afterBracket + 1
			} else if afterBracket < len(data) {
				// Same-line entry or comment after [old]: indent on the new line with '\t'.
				out = append(out, '\t')
				pos = afterBracket
			} else {
				pos = afterBracket
			}
		}
		if pos < len(data) {
			out = append(out, data[pos:]...)
		}
		return out, nil

	case EditCopySection:
		newSec, _ := op.NewSection.Validate()
		rawNewSec := newSec.Section()
		if op.RawSection != "" {
			rawNewSec = op.RawSection
		}
		newHdr := formatRawSectionHeader(rawNewSec, newSec.Subsection(), newSec.HasSubsection())

		var copiedBuf []byte
		for _, ms := range matchedSections {
			secEv := events[ms.secEvIdx]
			if len(copiedBuf) > 0 && copiedBuf[len(copiedBuf)-1] != '\n' {
				copiedBuf = append(copiedBuf, '\n')
			}
			copiedBuf = append(copiedBuf, newHdr...)
			afterBracket := secEv.End
			for afterBracket < len(data) && (data[afterBracket] == ' ' || data[afterBracket] == '\t') {
				afterBracket++
			}
			bodyStart := afterBracket
			if bodyStart < len(data) && data[bodyStart] == '\r' && bodyStart+1 < len(data) && data[bodyStart+1] == '\n' {
				bodyStart += 2
			} else if bodyStart < len(data) && data[bodyStart] == '\n' {
				bodyStart++
			} else if bodyStart < ms.sectionEnd {
				copiedBuf = append(copiedBuf, '\t')
			}
			if bodyStart < ms.sectionEnd {
				copiedBuf = append(copiedBuf, data[bodyStart:ms.sectionEnd]...)
			}
		}
		if len(copiedBuf) > 0 && copiedBuf[len(copiedBuf)-1] != '\n' {
			copiedBuf = append(copiedBuf, '\n')
		}

		insertAt := matchedSections[len(matchedSections)-1].sectionEnd
		var out []byte
		out = append(out, data[:insertAt]...)
		if len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, '\n')
		}
		out = append(out, copiedBuf...)
		out = append(out, data[insertAt:]...)
		return out, nil

	default:
		return nil, &InvalidEditError{Reason: "unknown section edit operation"}
	}
}

func startOfSameLineHorizontalSpace(data []byte, offset int) int {
	for offset > 0 {
		b := data[offset-1]
		if b == ' ' || b == '\t' || b == '\r' {
			offset--
		} else {
			break
		}
	}
	return offset
}

func startOfLineForOffset(data []byte, offset int) int {
	return startOfSameLineHorizontalSpace(data, offset)
}

func consumeRestOfHeaderLine(data []byte, secCloseOffset int) int {
	i := secCloseOffset
	for i < len(data) && (data[i] == ' ' || data[i] == '\t') {
		i++
	}
	if i < len(data) && (data[i] == '#' || data[i] == ';') {
		for i < len(data) && data[i] != '\n' {
			i++
		}
	}
	if i < len(data) && data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
		return i + 2
	}
	if i < len(data) && data[i] == '\n' {
		return i + 1
	}
	return i
}
