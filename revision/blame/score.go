package blame

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
)

const (
	// DefaultMoveScore is the default minimum Unicode letter and digit count (20)
	// required for an intra-file moved line span to pass to a parent origin.
	DefaultMoveScore = 20

	// DefaultCopyScore is the default minimum Unicode letter and digit count (40)
	// required for a cross-file copied line span to pass to a parent origin.
	DefaultCopyScore = 40
)

// CopyScope selects which parent tree paths are searched for cross-file copied
// lines during attribution.
type CopyScope uint8

const (
	// CopyNone disables cross-file copy detection.
	CopyNone CopyScope = iota
	// CopyModified searches modified and deleted files in the commit diff.
	CopyModified
	// CopyCreatedOrModified searches modified and deleted files in the commit
	// diff, plus all unmodified files in the parent tree when the blamed file
	// had no same-path origin in that parent.
	CopyCreatedOrModified
	// CopyAllFiles searches all files in the parent tree at every commit.
	CopyAllFiles
)

// Valid reports whether s is a recognized [CopyScope].
func (s CopyScope) Valid() bool {
	return s <= CopyAllFiles
}

// String returns the human-readable name of s.
func (s CopyScope) String() string {
	switch s {
	case CopyNone:
		return "none"
	case CopyModified:
		return "modified"
	case CopyCreatedOrModified:
		return "created-or-modified"
	case CopyAllFiles:
		return "all-files"
	default:
		return fmt.Sprintf("CopyScope(%d)", uint8(s))
	}
}

// EntryScore returns the count of Unicode letters and digits in the final-file
// slice spanning [finalStart, finalStart+lineCount). Empty or out-of-bounds
// slices return 0.
func EntryScore(finalData []byte, lineStarts []int, finalStart, lineCount int) int {
	if lineCount <= 0 || finalStart < 0 || finalStart >= len(lineStarts) || lineCount >= len(lineStarts)-finalStart {
		return 0
	}
	startOff := lineStarts[finalStart]
	endOff := lineStarts[finalStart+lineCount]
	if startOff < 0 || endOff > len(finalData) || startOff >= endOff {
		return 0
	}
	count := 0
	chunk := finalData[startOff:endOff]
	for len(chunk) > 0 {
		if chunk[0] < utf8.RuneSelf {
			b := chunk[0]
			chunk = chunk[1:]
			if (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') {
				count++
			}
			continue
		}
		r, w := utf8.DecodeRune(chunk)
		chunk = chunk[w:]
		if r == utf8.RuneError && w == 1 {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			count++
		}
	}
	return count
}

func (s *Stream) suspectScore(e *lineSuspect) int {
	if e.scored {
		return e.score
	}
	e.score = EntryScore(s.finalBuf, s.lineStarts, e.lno, e.numLines)
	e.scored = true
	return e.score
}

type blockMatch struct {
	parent       *originSuspect
	targetOffset int
	parentStart  int
	lineCount    int
	score        int
}

func (s *Stream) findBestBlockMatch(
	ctx context.Context,
	ent *lineSuspect,
	parent *originSuspect,
	parentBytes []byte,
) (blockMatch, error) {
	var best blockMatch
	entryBytes := s.finalBuf[s.lineStarts[ent.lno]:s.lineStarts[ent.lno+ent.numLines]]
	hunks, err := s.diffBytes(ctx, parentBytes, entryBytes)
	if err != nil {
		return best, err
	}

	consider := func(targetOff, parentStart, lineCount int) {
		if lineCount <= 0 {
			return
		}
		sc := EntryScore(s.finalBuf, s.lineStarts, ent.lno+targetOff, lineCount)
		if best.lineCount == 0 || sc > best.score {
			best = blockMatch{
				parent:       parent,
				targetOffset: targetOff,
				parentStart:  parentStart,
				lineCount:    lineCount,
				score:        sc,
			}
		}
	}

	pPos := 0
	tPos := 0
	for _, h := range hunks {
		if h.startB > tPos {
			consider(tPos, pPos, h.startB-tPos)
		}
		pPos = h.startA + h.countA
		tPos = h.startB + h.countB
	}
	if ent.numLines > tPos {
		consider(tPos, pPos, ent.numLines-tPos)
	}
	return best, nil
}

func splitSuspectByMatch(e *lineSuspect, m blockMatch) (prefix, matched, suffix *lineSuspect) {
	if m.targetOffset > 0 {
		prefix = &lineSuspect{
			suspect:    e.suspect,
			ignored:    e.ignored,
			unblamable: e.unblamable,
			lno:        e.lno,
			sLno:       e.sLno,
			numLines:   m.targetOffset,
		}
	}
	matched = &lineSuspect{
		suspect:    m.parent,
		ignored:    e.ignored,
		unblamable: false,
		lno:        e.lno + m.targetOffset,
		sLno:       m.parentStart,
		numLines:   m.lineCount,
		score:      m.score,
		scored:     true,
	}
	afterOff := m.targetOffset + m.lineCount
	if afterOff < e.numLines {
		suffix = &lineSuspect{
			suspect:    e.suspect,
			ignored:    e.ignored,
			unblamable: e.unblamable,
			lno:        e.lno + afterOff,
			sLno:       e.sLno + afterOff,
			numLines:   e.numLines - afterOff,
		}
	}
	return prefix, matched, suffix
}

func sortSuspectsBySourceLine(list []*lineSuspect) {
	if len(list) > 1 {
		slices.SortStableFunc(list, func(a, b *lineSuspect) int {
			return cmp.Compare(a.sLno, b.sLno)
		})
	}
}

func (s *Stream) passMovedLines(
	ctx context.Context,
	blamed *[]*lineSuspect,
	target *originSuspect,
	parent *originSuspect,
) error {
	if len(target.suspects) == 0 {
		return nil
	}
	minScore := s.opts.MoveScore
	var (
		queue    []*lineSuspect
		retained []*lineSuspect
	)
	for _, e := range target.suspects {
		if s.suspectScore(e) < minScore {
			retained = append(retained, e)
		} else {
			queue = append(queue, e)
		}
	}
	if len(queue) == 0 {
		return nil
	}

	parentBytes, err := s.loadOriginBytes(ctx, parent, false)
	if err != nil {
		return err
	}

	for len(queue) > 0 {
		var nextQueue []*lineSuspect
		for _, e := range queue {
			if s.suspectScore(e) < minScore {
				retained = append(retained, e)
				continue
			}
			m, err := s.findBestBlockMatch(ctx, e, parent, parentBytes)
			if err != nil {
				return err
			}
			if m.lineCount > 0 && m.score >= minScore {
				prefix, matched, suffix := splitSuspectByMatch(e, m)
				*blamed = append(*blamed, matched)
				if prefix != nil {
					nextQueue = append(nextQueue, prefix)
				}
				if suffix != nil {
					nextQueue = append(nextQueue, suffix)
				}
			} else {
				retained = append(retained, e)
			}
		}
		queue = nextQueue
	}

	sortSuspectsBySourceLine(retained)
	target.suspects = retained
	return nil
}

type parentCopyFile struct {
	path       string
	blobID     object.ID
	mode       object.Mode
	inlineBlob object.Object
}

func (s *Stream) collectCopyCandidates(
	ctx context.Context,
	target *originSuspect,
	parent object.Commit,
	originPath string,
) ([]parentCopyFile, error) {
	parentTree, err := parent.Tree(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(parent.ID(), err)
	}
	if parentTree == nil {
		return nil, nil
	}
	if bound, ok := object.BindReader(parentTree, s.objs).(object.Tree); ok {
		parentTree = bound
	}

	searchAll := s.opts.CopyScope == CopyAllFiles ||
		(s.opts.CopyScope == CopyCreatedOrModified && originPath != target.path)

	if searchAll {
		sides, err := diff.CollectCopySources(ctx, parentTree, diff.DefaultTreeWalkOptions())
		if err != nil {
			return nil, err
		}
		out := make([]parentCopyFile, 0, len(sides))
		for _, side := range sides {
			if !side.Present || side.Mode == object.ModeGitlink {
				continue
			}
			if originPath != "" && side.Path == originPath {
				continue
			}
			out = append(out, parentCopyFile{
				path:       side.Path,
				blobID:     side.ID,
				mode:       side.Mode,
				inlineBlob: inlineEntryObject(side.Entry),
			})
		}
		return out, nil
	}

	targetTree, err := s.originTree(ctx, target)
	if err != nil {
		return nil, err
	}
	diffs, err := diff.Trees(ctx, parentTree, targetTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return nil, err
	}
	out := make([]parentCopyFile, 0, len(diffs))
	for _, d := range diffs {
		if !d.Old.Present || d.Old.Mode == object.ModeGitlink {
			continue
		}
		if originPath != "" && d.Old.Path == originPath {
			continue
		}
		out = append(out, parentCopyFile{
			path:       d.Old.Path,
			blobID:     d.Old.ID,
			mode:       d.Old.Mode,
			inlineBlob: inlineEntryObject(d.Old.Entry),
		})
	}
	return out, nil
}

func (s *Stream) passCopiedLines(
	ctx context.Context,
	blamed *[]*lineSuspect,
	target *originSuspect,
	parent object.Commit,
	originPath string,
) error {
	if len(target.suspects) == 0 {
		return nil
	}
	minScore := s.opts.CopyScore
	var (
		queue    []*lineSuspect
		retained []*lineSuspect
	)
	for _, e := range target.suspects {
		if s.suspectScore(e) < minScore {
			retained = append(retained, e)
		} else {
			queue = append(queue, e)
		}
	}
	if len(queue) == 0 {
		return nil
	}

	candidates, err := s.collectCopyCandidates(ctx, target, parent, originPath)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}

	for len(queue) > 0 {
		active := make([]*lineSuspect, 0, len(queue))
		for _, e := range queue {
			if s.suspectScore(e) < minScore {
				retained = append(retained, e)
			} else {
				active = append(active, e)
			}
		}
		if len(active) == 0 {
			break
		}

		bestMatches := make([]blockMatch, len(active))
		var touchedOrigins []*originSuspect

		for _, cand := range candidates {
			if err := ctx.Err(); err != nil {
				return err
			}
			norigin := s.getOrigin(parent, cand.path)
			if !norigin.blobID.IsSet() {
				norigin.blobID = cand.blobID
				norigin.mode = cand.mode
			}
			if norigin.inlineBlob == nil && cand.inlineBlob != nil {
				norigin.inlineBlob = cand.inlineBlob
			}
			parentBytes, err := s.loadOriginBytes(ctx, norigin, false)
			if err != nil {
				return err
			}

			selectedAny := false
			for j, ent := range active {
				m, err := s.findBestBlockMatch(ctx, ent, norigin, parentBytes)
				if err != nil {
					return err
				}
				if m.lineCount > 0 && (bestMatches[j].lineCount == 0 || m.score > bestMatches[j].score) {
					bestMatches[j] = m
					selectedAny = true
				}
			}
			if selectedAny {
				touchedOrigins = append(touchedOrigins, norigin)
			} else {
				norigin.dropBlob()
				s.pruneOriginIfUnused(norigin, *blamed)
			}
		}

		var nextQueue []*lineSuspect
		for j, ent := range active {
			m := bestMatches[j]
			if m.lineCount > 0 && m.score >= minScore {
				prefix, matched, suffix := splitSuspectByMatch(ent, m)
				*blamed = append(*blamed, matched)
				if prefix != nil {
					nextQueue = append(nextQueue, prefix)
				}
				if suffix != nil {
					nextQueue = append(nextQueue, suffix)
				}
			} else {
				retained = append(retained, ent)
			}
		}
		for _, o := range touchedOrigins {
			if !s.originReferencedInSlice(o, *blamed) && len(o.suspects) == 0 {
				o.dropBlob()
				s.pruneOriginIfUnused(o, *blamed)
			}
		}
		queue = nextQueue
	}

	sortSuspectsBySourceLine(retained)
	target.suspects = retained
	return nil
}
