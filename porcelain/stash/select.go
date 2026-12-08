package stash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/object"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/git-go/syntax/revparse"
)

// SelectorKind classifies how a [Selector] identifies a stash entry.
type SelectorKind uint8

const (
	// SelectorDefault selects stack ordinal `0` (`stash@{0}`), matching the zero
	// value `Selector{}` and [DefaultSelector].
	SelectorDefault SelectorKind = iota
	// SelectorOrdinal selects an explicit non-negative `refs/stash` stack ordinal.
	SelectorOrdinal
	// SelectorRevision selects a stash entry or commit-ish via revision syntax.
	SelectorRevision
	// SelectorID selects an explicit stash commit [object.ID] (`OnStack: false`).
	SelectorID
)

// Valid reports whether k is a defined [SelectorKind].
func (k SelectorKind) Valid() bool {
	return k <= SelectorID
}

// String returns the canonical name of k.
func (k SelectorKind) String() string {
	switch k {
	case SelectorDefault:
		return "default"
	case SelectorOrdinal:
		return "ordinal"
	case SelectorRevision:
		return "revision"
	case SelectorID:
		return "id"
	default:
		return fmt.Sprintf("SelectorKind(%d)", uint8(k))
	}
}

// Selector identifies a stash entry by default top-of-stack (`stash@{0}`), live
// stack ordinal (`0` = newest), revision expression, or explicit [object.ID].
//
// Zero-value `Selector{}` equals [DefaultSelector] and selects `stash@{0}`.
type Selector struct {
	kind     SelectorKind
	ordinal  int
	revision string
	id       object.ID
}

// DefaultSelector returns the default [Selector] (`stash@{0}`).
func DefaultSelector() Selector { return Selector{} }

// AtOrdinal constructs a [Selector] targeting live `refs/stash` stack ordinal
// (`0` = newest). Negative ordinals are rejected by operations as [ErrInvalidOptions].
func AtOrdinal(ordinal int) Selector {
	return Selector{kind: SelectorOrdinal, ordinal: ordinal}
}

// AtRevision constructs a [Selector] evaluated as a revision expression (such as
// `"stash@{2}"` or a branch/commit spelling). Empty strings are rejected by
// operations as [ErrInvalidOptions].
func AtRevision(revision string) Selector {
	return Selector{kind: SelectorRevision, revision: revision}
}

// AtID constructs a [Selector] targeting an explicit commit [object.ID]
// (`OnStack: false`). Zero or null IDs are rejected as [ErrInvalidOptions].
func AtID(id object.ID) Selector {
	return Selector{kind: SelectorID, id: id}
}

// Kind returns the selection mode of s.
func (s Selector) Kind() SelectorKind { return s.kind }

// Ordinal returns the stack ordinal when `s.Kind() == SelectorOrdinal` (or `0` otherwise).
func (s Selector) Ordinal() int { return s.ordinal }

// Revision returns the revision string when `s.Kind() == SelectorRevision` (or `""` otherwise).
func (s Selector) Revision() string { return s.revision }

// ID returns the explicit commit ID when `s.Kind() == SelectorID` (or zero [object.ID] otherwise).
func (s Selector) ID() object.ID { return s.id }

// ResolvedSelection describes the resolved stash commit and whether the
// caller's [Selector] named a live `refs/stash` stack position.
type ResolvedSelection struct {
	CommitID        object.ID
	OnStack         bool
	StackOrdinal    int
	StackEntry      reflog.Entry
	ExpectedRef     reference.Expectation
	ExpectedHistory reflog.Expectation
}

func parseExplicitStashOrdinalRevision(rev string) (int, bool) {
	if idx, err := strconv.Atoi(rev); err == nil && idx >= 0 && strings.TrimSpace(rev) == rev && len(rev) < 10 {
		return idx, true
	}
	for _, pfx := range []string{"stash@{", "refs/stash@{"} {
		if rest, ok := strings.CutPrefix(rev, pfx); ok {
			if numStr, ok2 := strings.CutSuffix(rest, "}"); ok2 && numStr != "" {
				allDigits := true
				for i := range len(numStr) {
					if numStr[i] < '0' || numStr[i] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					if idx, err := strconv.Atoi(numStr); err == nil {
						return idx, true
					}
				}
			}
		}
	}
	if rev == "stash" || rev == "refs/stash" {
		return 0, true
	}
	return 0, false
}

func readStashStackSnapshot(ctx context.Context, target Target) (curVal reference.Value, refExists bool, entries []reflog.Entry, logExists bool, err error) {
	val, lErr := target.refs.Lookup(ctx, stashRefName)
	if lErr == nil {
		curVal = val
		refExists = true
	} else if !errors.Is(lErr, reference.ErrNotExist) {
		return reference.Value{}, false, nil, false, lErr
	}

	if hc, ok := reference.UnwrapAs[reflog.Checker](target.refs); ok {
		has, hErr := hc.HasHistory(ctx, stashRefName)
		if hErr != nil {
			return reference.Value{}, false, nil, false, hErr
		}
		logExists = has
	}
	if hr, ok := reference.UnwrapAs[reflog.Reader](target.refs); ok {
		ents, hErr := hr.History(ctx, stashRefName)
		if hErr == nil {
			entries = ents
			if len(ents) > 0 {
				logExists = true
			}
		} else if !errors.Is(hErr, reference.ErrNotExist) {
			return reference.Value{}, false, nil, false, hErr
		}
	}
	return curVal, refExists, entries, logExists, nil
}

func validateSelector(op string, expectedFmt object.Format, sel Selector) error {
	if !sel.kind.Valid() {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Selector",
			Value:     sel.kind.String(),
			Reason:    "unknown SelectorKind",
		}
	}
	switch sel.kind {
	case SelectorOrdinal:
		if sel.ordinal < 0 {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Selector",
				Value:     strconv.Itoa(sel.ordinal),
				Reason:    "stash stack ordinal must be non-negative",
			}
		}
	case SelectorRevision:
		if sel.revision == "" {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Selector",
				Reason:    "stash revision expression must not be empty",
			}
		}
	case SelectorID:
		if !sel.id.IsSet() || sel.id.IsNull() {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Selector",
				Reason:    "stash commit ID must be non-null",
			}
		}
		if sel.id.Format() != expectedFmt {
			return &object.FormatMismatchError{
				Expected: expectedFmt,
				Actual:   sel.id.Format(),
			}
		}
	}
	return nil
}

func resolveSelection(ctx context.Context, target Target, op string, sel Selector, dateParser revparse.DateParser) (ResolvedSelection, error) {
	if err := validateSelector(op, target.format, sel); err != nil {
		return ResolvedSelection{}, err
	}

	wantStackOrd := -1
	switch sel.kind {
	case SelectorDefault:
		wantStackOrd = 0
	case SelectorOrdinal:
		wantStackOrd = sel.ordinal
	case SelectorRevision:
		if parsedOrd, isOrd := parseExplicitStashOrdinalRevision(sel.revision); isOrd {
			wantStackOrd = parsedOrd
		}
	case SelectorID:
		// Explicit object.ID names an unstacked commit (`OnStack: false`)!
		return ResolvedSelection{
			CommitID:     sel.id,
			OnStack:      false,
			StackOrdinal: -1,
		}, nil
	}

	if wantStackOrd >= 0 {
		curVal, refExists, entries, logExists, err := readStashStackSnapshot(ctx, target)
		if err != nil {
			return ResolvedSelection{}, err
		}
		if !refExists && len(entries) == 0 {
			return ResolvedSelection{}, &PreconditionFailedError{
				Operation: op,
				Check:     "stash-present",
				Subject:   fmt.Sprintf("stash@{%d}", wantStackOrd),
				Reason:    "no stash entries found",
			}
		}
		if len(entries) == 0 {
			if wantStackOrd == 0 && refExists && curVal.IsDirect() {
				return ResolvedSelection{
					CommitID:        curVal.TargetID(),
					OnStack:         true,
					StackOrdinal:    0,
					ExpectedRef:     reference.ExpectValue(curVal),
					ExpectedHistory: reflog.ExpectState(logExists, nil),
				}, nil
			}
			return ResolvedSelection{}, &PreconditionFailedError{
				Operation: op,
				Check:     "stash-ordinal",
				Subject:   fmt.Sprintf("stash@{%d}", wantStackOrd),
				Reason:    fmt.Sprintf("stash@{%d} does not exist", wantStackOrd),
			}
		}
		if wantStackOrd >= len(entries) {
			return ResolvedSelection{}, &PreconditionFailedError{
				Operation: op,
				Check:     "stash-ordinal",
				Subject:   fmt.Sprintf("stash@{%d}", wantStackOrd),
				Reason:    fmt.Sprintf("stash@{%d} is out of range (have %d entries)", wantStackOrd, len(entries)),
			}
		}
		var expRef reference.Expectation
		if refExists {
			expRef = reference.ExpectValue(curVal)
		} else {
			expRef = reference.ExpectNoRef()
		}
		return ResolvedSelection{
			CommitID:        entries[wantStackOrd].NewID,
			OnStack:         true,
			StackOrdinal:    wantStackOrd,
			StackEntry:      entries[wantStackOrd],
			ExpectedRef:     expRef,
			ExpectedHistory: reflog.ExpectState(logExists, entries),
		}, nil
	}

	if sel.revision == target.HeadRef().String() {
		res, rErr := reference.Resolve(ctx, target.refs, target.HeadRef())
		if rErr != nil || res.Unborn || !res.ID.IsSet() {
			return ResolvedSelection{}, &PreconditionFailedError{
				Operation: op,
				Check:     "stash-revision",
				Subject:   sel.revision,
				Reason:    fmt.Sprintf("revision %q does not resolve to a commit", sel.revision),
				Cause:     rErr,
			}
		}
		return ResolvedSelection{
			CommitID:     res.ID,
			OnStack:      false,
			StackOrdinal: -1,
		}, nil
	}

	// Arbitrary revision expression (`OnStack: false` unless `refs/stash` reflog
	// expression resolved above).
	rOpts := revparse.DefaultResolveOptions()
	rOpts.Disambiguate = revision.HintCommittish
	rOpts.History = target.historySource()
	rOpts.Tracking = target.tracking
	rOpts.DateParser = dateParser
	if target.wt != nil && target.wt.IndexStore() != nil {
		rOpts.Index = target.wt.IndexStore()
	}
	res, err := revparse.Resolve(ctx, target.objs, target.aliasedRefs(), target.format, sel.revision, rOpts)
	if err != nil {
		return ResolvedSelection{}, &PreconditionFailedError{
			Operation: op,
			Check:     "stash-revision",
			Subject:   sel.revision,
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	if res.IsRange {
		return ResolvedSelection{}, &InvalidOptionsError{
			Operation: op,
			Option:    "Selector",
			Value:     sel.revision,
			Reason:    "stash revision must resolve to a single commit, not a range",
		}
	}
	return ResolvedSelection{
		CommitID:     res.Object.ID,
		OnStack:      false,
		StackOrdinal: -1,
	}, nil
}

// StackEntry describes one retained entry of the newest-first `refs/stash`
// reflog stack.
type StackEntry struct {
	Ordinal   int
	CommitID  object.ID
	OldID     object.ID
	Committer object.Identity
	Message   string
}

// List returns the `refs/stash` stack entries ordered newest-first (`Ordinal ==
// 0` is `stash@{0}`), returning an empty slice without writing when
// `refs/stash` has no stack.
func List(ctx context.Context, target Target) ([]StackEntry, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in List is misuse")
	}
	if err := target.requireStores("List"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, _, entries, _, err := readStashStackSnapshot(ctx, target)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]StackEntry, len(entries))
	for i, e := range entries {
		out[i] = StackEntry{
			Ordinal:   i,
			CommitID:  e.NewID,
			OldID:     e.OldID,
			Committer: e.Committer,
			Message:   e.Message,
		}
	}
	return out, nil
}

// ShowOptions configures read-only [Show].
type ShowOptions struct {
	Selector         Selector
	IncludeUntracked bool
	OnlyUntracked    bool
	IncludeStat      bool
	IncludePatch     bool
	Pipeline         content.PipelineOptions
	Content          content.Options
	PatchRender      patch.RenderOptions
	Attrs            attr.Reader
	Drivers          map[string]driver.Driver
	DateParser       revparse.DateParser
	Events           EventSink
}

// DefaultShowOptions returns Git's default [ShowOptions] (`IncludeStat: true`,
// `IncludePatch: false`, `IncludeUntracked: false`, and standard diff pipeline,
// content, and `"a/"`/`"b/"` patch render options).
func DefaultShowOptions() ShowOptions {
	d := porcdiff.DefaultOptions()
	return ShowOptions{
		IncludeStat: true,
		Pipeline:    d.Pipeline,
		Content:     d.Content,
		PatchRender: d.PatchRender,
	}
}

// ShowResult holds the structured comparison, diffstat, and optional patch
// output of [Show].
type ShowResult struct {
	Selection  ResolvedSelection
	HeadID     object.ID
	Diffs      []diff.TreeDifference
	Stat       *content.StatSummary
	Patch      *patch.Patch
	PatchBytes []byte
	Notices    []string
}

func mergeUntrackedIntoTree(ctx context.Context, format object.Format, objs object.Reader, baseTree, uTree object.Tree) (object.Tree, error) {
	if uTree == nil {
		return baseTree, nil
	}
	var uLeaves []object.PathEntry
	var walkU func(tr object.Tree, prefix string) error
	walkU = func(tr object.Tree, prefix string) error {
		bound := object.BindReader(tr, objs).(object.Tree)
		ents, err := bound.Entries(ctx)
		if err != nil {
			return err
		}
		for _, ent := range ents {
			p := ent.Name()
			if prefix != "" {
				p = prefix + "/" + ent.Name()
			}
			if ent.Mode() == object.ModeDir {
				rawSub, sErr := objs.Object(ctx, ent.TargetID())
				if sErr != nil {
					return sErr
				}
				if wErr := walkU(object.BindReader(rawSub, objs).(object.Tree), p); wErr != nil {
					return wErr
				}
				continue
			}
			rawLeaf, lErr := objs.Object(ctx, ent.TargetID())
			if lErr != nil {
				return lErr
			}
			pe, pErr := object.NewPathEntry(p, ent.Mode(), object.BindReader(rawLeaf, objs))
			if pErr != nil {
				return pErr
			}
			uLeaves = append(uLeaves, pe)
		}
		return nil
	}
	if err := walkU(uTree, ""); err != nil {
		return nil, err
	}
	if len(uLeaves) == 0 {
		return baseTree, nil
	}
	merged, err := object.PutPaths(ctx, format, baseTree, uLeaves...)
	if err != nil {
		return nil, err
	}
	return object.BindReader(merged, objs).(object.Tree), nil
}

// Show inspects a stash entry by comparing `H`'s tree against `W`'s tree (or
// against the combined `W + U` tree when `IncludeUntracked` is true, or the
// empty tree against `U` when `OnlyUntracked` is true) without mutating any
// repository state.
func Show(ctx context.Context, target Target, opts ShowOptions) (ShowResult, error) {
	if ctx == nil {
		panic("porcelain/stash: nil context.Context in Show is misuse")
	}
	if err := target.requireStores("Show"); err != nil {
		return ShowResult{}, err
	}
	if opts.IncludeUntracked && opts.OnlyUntracked {
		return ShowResult{}, &InvalidOptionsError{
			Operation: "Show",
			Option:    "OnlyUntracked",
			Reason:    "IncludeUntracked and OnlyUntracked are mutually exclusive",
		}
	}
	if err := validateSelector("Show", target.format, opts.Selector); err != nil {
		return ShowResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ShowResult{}, err
	}

	sel, err := resolveSelection(ctx, target, "Show", opts.Selector, opts.DateParser)
	if err != nil {
		return ShowResult{}, err
	}
	sc, err := inspectStashCommits(ctx, "Show", target.objs, target.format, sel.CommitID, false)
	if err != nil {
		return ShowResult{}, err
	}

	var oldTree, newTree object.Tree
	if opts.OnlyUntracked {
		emp, eErr := object.NewTree(ctx, target.format, nil)
		if eErr != nil {
			return ShowResult{}, eErr
		}
		oldTree = object.BindReader(emp, target.objs).(object.Tree)
		if sc.uTree != nil {
			newTree = sc.uTree
		} else {
			newTree = oldTree
		}
	} else {
		oldTree = sc.hTree
		newTree = sc.wTree
		if opts.IncludeUntracked && sc.uTree != nil {
			combined, mErr := mergeUntrackedIntoTree(ctx, target.format, target.objs, sc.wTree, sc.uTree)
			if mErr != nil {
				return ShowResult{}, mErr
			}
			newTree = combined
		}
	}

	diffTgt, err := porcdiff.ForStores(target.objs, target.refs, target.format)
	if err != nil {
		return ShowResult{}, err
	}
	dOpts := porcdiff.DefaultOptions()
	dOpts.Mode = porcdiff.ModeTreeToTree
	dOpts.Old = porcdiff.TreeEndpoint(oldTree)
	dOpts.New = porcdiff.TreeEndpoint(newTree)
	dOpts.IncludeStat = opts.IncludeStat
	dOpts.IncludeDirstat = false
	dOpts.CheckWhitespace = false
	dOpts.IncludePatch = opts.IncludePatch
	dOpts.Pipeline = opts.Pipeline
	dOpts.Content = opts.Content
	dOpts.PatchRender = opts.PatchRender
	dOpts.Attrs = opts.Attrs
	dOpts.Drivers = opts.Drivers
	dOpts.Events = diffEventSinkAdapter("Show", opts.Events)

	dRes, err := porcdiff.Diff(ctx, diffTgt, dOpts)
	if err != nil {
		return ShowResult{}, err
	}

	return ShowResult{
		Selection:  sel,
		HeadID:     sc.hCommit.ID(),
		Diffs:      dRes.Diffs,
		Stat:       dRes.Stat,
		Patch:      dRes.Patch,
		PatchBytes: dRes.PatchBytes,
		Notices:    slices.Clone(dRes.Notices),
	}, nil
}
