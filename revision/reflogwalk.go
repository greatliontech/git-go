package revision

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// ReflogSelectorKind classifies the starting selector of a [ReflogStart].
type ReflogSelectorKind uint8

const (
	// ReflogSelectNone begins at the newest reflog entry (position 0) and
	// requires at least one readable entry.
	ReflogSelectNone ReflogSelectorKind = iota
	// ReflogSelectIndex begins at ReflogStart.Index positions from the newest
	// entry ("@{n}"), dropping the start if past the end of the history.
	ReflogSelectIndex
	// ReflogSelectDate begins at the newest entry whose committer moment is not
	// after ReflogStart.Time ("@{<date>}"), dropping the start if none exists.
	ReflogSelectDate
)

// Valid reports whether k is a recognized [ReflogSelectorKind].
func (k ReflogSelectorKind) Valid() bool {
	return k <= ReflogSelectDate
}

// String returns the human-readable name of k.
func (k ReflogSelectorKind) String() string {
	switch k {
	case ReflogSelectNone:
		return "none"
	case ReflogSelectIndex:
		return "index"
	case ReflogSelectDate:
		return "date"
	default:
		return fmt.Sprintf("ReflogSelectorKind(%d)", uint8(k))
	}
}

// ReflogStart specifies one resolved reference history starting point for a
// reference-history commit walk.
type ReflogStart struct {
	Name     reference.Name
	Selector ReflogSelectorKind
	Index    int
	Time     object.RecordedTime
}

// ReflogWalk bundles the starting reference-history selectors, reference-history
// reader, and backing object reader for a reference-history commit walk.
type ReflogWalk struct {
	Starts  []ReflogStart
	Reflogs reflog.Reader
	Objects object.Reader
}

// ReflogWalkInfo carries the reference-history metadata attached to each
// [WalkEntry] emitted during a reference-history walk.
type ReflogWalkInfo struct {
	Name         reference.Name
	Position     int
	Entry        reflog.Entry
	DateSelected bool
}

type reflogCursor struct {
	name         reference.Name
	dateSelected bool
	entries      []reflog.Entry // newest-first (index 0 = newest)
	pos          int
	cachedPos    int
	cachedCommit object.Commit
}

type reflogWalker struct {
	objects object.Reader
	tracker *graphTracker
	cursors []*reflogCursor
}

func validateReflogWalk(rw *ReflogWalk) error {
	if rw == nil {
		return nil
	}
	if rw.Reflogs == nil {
		return &InvalidWalkOptionsError{
			Option: "Reflog.Reflogs",
			Reason: "reference history walk requires Reflogs reader",
		}
	}
	if rw.Objects == nil {
		return &InvalidWalkOptionsError{
			Option: "Reflog.Objects",
			Reason: "reference history walk requires Objects reader",
		}
	}
	for _, st := range rw.Starts {
		if !st.Selector.Valid() {
			return &InvalidWalkOptionsError{
				Option: "Reflog.Starts.Selector",
				Reason: "unknown reflog selector kind",
			}
		}
		if st.Name.String() == "" {
			return &InvalidWalkOptionsError{
				Option: "Reflog.Starts.Name",
				Reason: "empty reference name in direct Tier 1 ReflogStart",
			}
		}
		if st.Selector == ReflogSelectIndex && st.Index < 0 {
			return &InvalidWalkOptionsError{
				Option: "Reflog.Starts.Index",
				Reason: "negative reflog index selector",
			}
		}
		if st.Selector != ReflogSelectIndex && st.Index != 0 {
			return &InvalidWalkOptionsError{
				Option: "Reflog.Starts.Index",
				Reason: "non-zero Index requires ReflogSelectIndex",
			}
		}
		if st.Selector != ReflogSelectDate && st.Time != (object.RecordedTime{}) {
			return &InvalidWalkOptionsError{
				Option: "Reflog.Starts.Time",
				Reason: "non-zero Time requires ReflogSelectDate",
			}
		}
	}
	return nil
}

func newReflogWalker(
	ctx context.Context,
	starts []ReflogStart,
	logs reflog.Reader,
	objs object.Reader,
	tracker *graphTracker,
) (*reflogWalker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if info, err := inspectReaderChain(ctx, objs); err != nil {
		return nil, err
	} else if info.shallow {
		tracker.shallow = true
	}

	historyCache := make(map[reference.Name][]reflog.Entry, len(starts))
	cursors := make([]*reflogCursor, 0, len(starts))

	for _, st := range starts {
		entries, cached := historyCache[st.Name]
		if !cached {
			var err error
			entries, err = logs.History(ctx, st.Name)
			if err != nil {
				return nil, err
			}
			historyCache[st.Name] = entries
		}

		switch st.Selector {
		case ReflogSelectNone:
			if len(entries) == 0 {
				return nil, &InvalidWalkOptionsError{
					Option: "ReflogStarts",
					Reason: "absent history selector names no readable history for " + st.Name.String(),
				}
			}
			cursors = append(cursors, &reflogCursor{
				name:      st.Name,
				entries:   entries,
				pos:       0,
				cachedPos: -1,
			})
		case ReflogSelectIndex:
			if st.Index >= len(entries) {
				continue
			}
			cursors = append(cursors, &reflogCursor{
				name:      st.Name,
				entries:   entries,
				pos:       st.Index,
				cachedPos: -1,
			})
		case ReflogSelectDate:
			foundPos := -1
			for i, e := range entries {
				if e.Committer.When.Seconds <= st.Time.Seconds {
					foundPos = i
					break
				}
			}
			if foundPos < 0 {
				continue
			}
			cursors = append(cursors, &reflogCursor{
				name:         st.Name,
				dateSelected: true,
				entries:      entries,
				pos:          foundPos,
				cachedPos:    -1,
			})
		}
	}

	return &reflogWalker{
		objects: objs,
		tracker: tracker,
		cursors: cursors,
	}, nil
}

func (rw *reflogWalker) resolveCursorCurrent(ctx context.Context, cur *reflogCursor) (object.Commit, bool, error) {
	for cur.pos < len(cur.entries) {
		if cur.cachedPos == cur.pos && cur.cachedCommit != nil {
			return cur.cachedCommit, true, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		entry := cur.entries[cur.pos]
		if !entry.NewID.IsSet() || entry.NewID.IsNull() {
			cur.pos++
			continue
		}
		obj, err := rw.objects.Object(ctx, entry.NewID)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) {
				cur.pos++
				continue
			}
			if pid, ok := isPromisedErr(err, entry.NewID); ok {
				rw.tracker.recordPromised(pid, true, false)
				cur.pos++
				continue
			}
			return nil, false, object.AttachSourceErrorID(entry.NewID, err)
		}
		if obj.Kind() != object.KindCommit {
			cur.pos++
			continue
		}
		if err := ensureObjectMaterialized(ctx, obj); err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, object.ErrUnexpectedObjectType) {
				cur.pos++
				continue
			}
			if errors.Is(err, promisor.ErrPromised) {
				pid, _ := isPromisedErr(err, entry.NewID)
				rw.tracker.recordPromised(pid, true, false)
				cur.pos++
				continue
			}
			return nil, false, err
		}
		typed, err := upgradeTypedObject(object.BindReader(obj, rw.objects))
		if err != nil {
			return nil, false, err
		}
		c := typed.(object.Commit)
		cur.cachedPos = cur.pos
		cur.cachedCommit = c
		return c, true, nil
	}
	return nil, false, nil
}

func (rw *reflogWalker) next(ctx context.Context) (object.Commit, *ReflogWalkInfo, bool, error) {
	var (
		bestIdx    = -1
		bestCommit object.Commit
		bestSec    int64
	)
	for i, cur := range rw.cursors {
		c, ok, err := rw.resolveCursorCurrent(ctx, cur)
		if err != nil {
			return nil, nil, false, err
		}
		if !ok {
			continue
		}
		sec := cur.entries[cur.pos].Committer.When.Seconds
		if bestIdx < 0 || sec > bestSec {
			bestIdx = i
			bestCommit = c
			bestSec = sec
		}
	}
	if bestIdx < 0 {
		return nil, nil, false, nil
	}
	winner := rw.cursors[bestIdx]
	pos := winner.pos
	entry := winner.entries[pos]
	winner.pos++
	winner.cachedPos = -1
	winner.cachedCommit = nil
	return bestCommit, &ReflogWalkInfo{
		Name:         winner.name,
		Position:     pos,
		Entry:        entry,
		DateSelected: winner.dateSelected,
	}, true, nil
}
