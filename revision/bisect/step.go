package bisect

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision"
)

// Terms names the bad (new) and good (old) states of a bisection session.
// A zero Terms value defaults to "bad" and "good".
type Terms struct {
	Bad  string
	Good string
}

// DefaultTerms returns the standard "bad"/"good" bisection term pair.
func DefaultTerms() Terms {
	return Terms{Bad: "bad", Good: "good"}
}

// Effective returns t when custom terms are set, or [DefaultTerms] when t is
// the zero value.
func (t Terms) Effective() Terms {
	if t.Bad == "" && t.Good == "" {
		return DefaultTerms()
	}
	return t
}

func validateTerms(t Terms) error {
	if t.Bad == "" && t.Good == "" {
		return nil
	}
	if t.Bad == "" || t.Good == "" {
		return &InvalidStateError{
			Field:  "Terms",
			Reason: "both Bad and Good terms must be non-empty when custom terms are specified",
		}
	}
	if t.Bad == t.Good {
		return &InvalidStateError{
			Field:  "Terms",
			Reason: "Bad and Good terms must be distinct",
		}
	}
	if hasControlOrSpace(t.Bad) || hasControlOrSpace(t.Good) {
		return &InvalidStateError{
			Field:  "Terms",
			Reason: "terms must not contain whitespace or control characters",
		}
	}
	return nil
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= ' ' || b == 0x7f {
			return true
		}
	}
	return false
}

// State holds the immutable pure domain inputs of a bisection session, free of
// filesystem, reference-store, or worktree handles.
type State struct {
	Bad                object.ID
	Good               []object.ID
	Skipped            []object.ID
	ExpectedTest       object.ID
	AncestorsValidated bool
	FirstParent        bool
	Terms              Terms
}

// Clone returns a deep copy of s with independent Good and Skipped slices.
func (s State) Clone() State {
	s.Good = slices.Clone(s.Good)
	s.Skipped = slices.Clone(s.Skipped)
	return s
}

// Options configures path simplification, empty-good root authorization,
// promisor fetch behavior, and optional log-record formatting for pure
// bisection operations using plain scalar fields whose zero values select
// minimal non-logging graph behavior.
type Options struct {
	// PathSelector restricts candidate commits to those affecting selected
	// tree paths under default history simplification.
	PathSelector diff.Selector
	// AllowEmptyGood explicitly authorizes searching down to visible root
	// commits when State.Good is empty.
	AllowEmptyGood bool
	// AllowPromisorFetch permits dynamic promisor fetches configured on ctx
	// rather than cutting absent promised commits at the visible boundary.
	AllowPromisorFetch bool
	// RecordLog inflates classified and terminal commit message subjects and
	// populates TransitionResult.Log and RunResult.Log. When false (the zero
	// value), Classify and Run skip commit-subject reads and log-record
	// formatting so graph-only bisection executes without decompressing commit
	// payloads.
	RecordLog bool
}

// DefaultOptions returns [Options] with default settings, enabling [Options.RecordLog].
func DefaultOptions() Options {
	return Options{
		RecordLog: true,
	}
}

func hasPathSelector(sel diff.Selector) bool {
	if sel == nil {
		return false
	}
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		return false
	}
	return true
}

// ChoiceKind classifies the tagged outcome of [Choose] and [FindCandidates].
type ChoiceKind uint8

const (
	// ChoiceWaiting indicates that bisection is waiting for a bad commit, at
	// least one good commit, or both before candidate selection can proceed.
	ChoiceWaiting ChoiceKind = iota + 1
	// ChoiceNext indicates that Candidate is the next commit to test.
	ChoiceNext
	// ChoiceFirstBad indicates that Candidate has been isolated as the first
	// bad commit in the searched graph.
	ChoiceFirstBad
	// ChoiceMergeBaseTest indicates that at least one good commit is not an
	// ancestor of bad and Candidate is a merge base that must be tested first.
	ChoiceMergeBaseTest
	// ChoiceBadMergeBase indicates that the tested expected merge base was
	// itself classified as bad.
	ChoiceBadMergeBase
	// ChoiceInconsistentEndpoints indicates that the bad commit is already
	// excluded by good ancestry (or equals a merge base without having been the
	// expected merge-base test).
	ChoiceInconsistentEndpoints
	// ChoiceNoTestableCommit indicates that path selection or boundary cuts
	// left zero testable candidate commits.
	ChoiceNoTestableCommit
	// ChoiceAmbiguousSkipped indicates that only skipped commits (and possibly
	// the bad commit itself) remain as possible first bad commits.
	ChoiceAmbiguousSkipped
)

// Valid reports whether k is a recognized [ChoiceKind].
func (k ChoiceKind) Valid() bool {
	return k >= ChoiceWaiting && k <= ChoiceAmbiguousSkipped
}

// String returns the human-readable identifier of k.
func (k ChoiceKind) String() string {
	switch k {
	case ChoiceWaiting:
		return "waiting"
	case ChoiceNext:
		return "next"
	case ChoiceFirstBad:
		return "first-bad"
	case ChoiceMergeBaseTest:
		return "merge-base-test"
	case ChoiceBadMergeBase:
		return "bad-merge-base"
	case ChoiceInconsistentEndpoints:
		return "inconsistent-endpoints"
	case ChoiceNoTestableCommit:
		return "no-testable-commit"
	case ChoiceAmbiguousSkipped:
		return "ambiguous-skipped"
	default:
		return fmt.Sprintf("ChoiceKind(%d)", uint8(k))
	}
}

// ParentStatus classifies a stored parent of a [ChoiceFirstBad] commit with
// respect to the completed bisection search.
type ParentStatus uint8

const (
	// ParentExplicitGood indicates the parent was explicitly classified good.
	ParentExplicitGood ParentStatus = iota + 1
	// ParentGoodAncestor indicates the parent lies in the excluded ancestry of
	// an explicit good commit.
	ParentGoodAncestor
	// ParentSkipped indicates the parent was explicitly marked skipped.
	ParentSkipped
	// ParentUnknown indicates the parent was cut by a shallow boundary, parent
	// override, or absent promised boundary so its status is unknown.
	ParentUnknown
	// ParentOutsideSearch indicates the parent was omitted from the search by
	// first-parent mode or path simplification.
	ParentOutsideSearch
)

// Valid reports whether s is a recognized [ParentStatus].
func (s ParentStatus) Valid() bool {
	return s >= ParentExplicitGood && s <= ParentOutsideSearch
}

// String returns the human-readable identifier of s.
func (s ParentStatus) String() string {
	switch s {
	case ParentExplicitGood:
		return "explicit-good"
	case ParentGoodAncestor:
		return "good-ancestor"
	case ParentSkipped:
		return "skipped"
	case ParentUnknown:
		return "unknown"
	case ParentOutsideSearch:
		return "outside-search"
	default:
		return fmt.Sprintf("ParentStatus(%d)", uint8(s))
	}
}

// ParentVerdict records the classification of one stored parent of a
// [ChoiceFirstBad] commit in commit-header parent order.
type ParentVerdict struct {
	CommitID object.ID
	Status   ParentStatus
}

// SkippedBaseNotice records a merge base between Bad and Good that was already
// marked skipped during preliminary merge-base examination, leaving uncertainty
// about whether the first bad commit predates that merge base.
type SkippedBaseNotice struct {
	Base object.ID
	Bad  object.ID
	Good []object.ID
}

// Choice represents the tagged result of a bisection selection step alongside
// its candidate, progress counts, tried-commit evidence, parent verdicts,
// skipped-base notices, and inherited shallow/promisor boundary reports.
type Choice struct {
	Kind               ChoiceKind
	Candidate          object.Commit
	Counts             Counts
	Tried              []object.ID
	ParentVerdicts     []ParentVerdict
	SkippedBases       []SkippedBaseNotice
	AncestorsValidated bool
	MissingBad         bool
	MissingGood        bool
	Shallow            bool
	PromisedCuts       []revision.PromisedCut
}

func validateOptionalID(field string, id object.ID, expectedFmt *object.Format) error {
	if id == (object.ID{}) {
		return nil
	}
	return validateRequiredID(field, id, expectedFmt)
}

func validateRequiredID(field string, id object.ID, expectedFmt *object.Format) error {
	if !id.Format().Valid() {
		return &InvalidStateError{
			Field:  field,
			Reason: "invalid object id format",
			Cause:  &object.InvalidIDError{Format: id.Format()},
		}
	}
	if !id.IsSet() || id.IsNull() {
		return &InvalidStateError{
			Field:  field,
			Reason: "unset or null object id",
			Cause:  &object.InvalidLookupArgumentError{ID: id},
		}
	}
	if expectedFmt != nil {
		if !expectedFmt.Valid() {
			*expectedFmt = id.Format()
		} else if id.Format() != *expectedFmt {
			return &InvalidStateError{
				Field:  field,
				Reason: "object id hash format mismatch",
				Cause: &object.FormatMismatchError{
					Expected: *expectedFmt,
					Actual:   id.Format(),
					ID:       id,
				},
			}
		}
	}
	return nil
}

func validateInputs(objs object.Reader, state State) (object.Format, error) {
	if objs == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Objects",
			Reason: "nil object.Reader",
		}
	}
	var expectedFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format() != object.FormatUnset {
		rFmt := f.Format()
		if !rFmt.Valid() {
			return object.FormatUnset, &InvalidOptionsError{
				Option: "Objects",
				Reason: "object.Reader has invalid hash format",
				Cause:  &object.InvalidIDError{Format: rFmt},
			}
		}
		expectedFmt = rFmt
	}
	if err := validateTerms(state.Terms); err != nil {
		return object.FormatUnset, err
	}
	if err := validateOptionalID("Bad", state.Bad, &expectedFmt); err != nil {
		return object.FormatUnset, err
	}
	for i, id := range state.Good {
		if err := validateRequiredID(fmt.Sprintf("Good[%d]", i), id, &expectedFmt); err != nil {
			return object.FormatUnset, err
		}
	}
	for i, id := range state.Skipped {
		if err := validateRequiredID(fmt.Sprintf("Skipped[%d]", i), id, &expectedFmt); err != nil {
			return object.FormatUnset, err
		}
	}
	if err := validateOptionalID("ExpectedTest", state.ExpectedTest, &expectedFmt); err != nil {
		return object.FormatUnset, err
	}
	return expectedFmt, nil
}

func canonicalizeIDSet(ids []object.ID) ([]object.ID, map[object.ID]struct{}) {
	if len(ids) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(ids)
	object.SortIDs(sorted)
	sorted = slices.Compact(sorted)
	set := make(map[object.ID]struct{}, len(sorted))
	for _, id := range sorted {
		set[id] = struct{}{}
	}
	return sorted, set
}

func resolveCommitOrPromised(ctx context.Context, objs object.Reader, id object.ID) (object.Commit, error) {
	obj, err := objs.Object(ctx, id)
	if err != nil {
		if errors.Is(err, promisor.ErrPromised) {
			targetID := id
			var pe *promisor.PromisedError
			if errors.As(err, &pe) && pe != nil && pe.ID.IsSet() {
				targetID = pe.ID
			}
			return revision.LazyCommit(targetID, objs)
		}
		return nil, err
	}
	if object.BoundReader(obj) == nil {
		obj = object.BindReader(obj, objs)
	}
	c, err := revision.PeelToCommit(ctx, obj)
	if err != nil {
		if errors.Is(err, promisor.ErrPromised) {
			targetID := id
			var pe *promisor.PromisedError
			if errors.As(err, &pe) && pe != nil && pe.ID.IsSet() {
				targetID = pe.ID
			}
			return revision.LazyCommit(targetID, objs)
		}
		return nil, err
	}
	if object.BoundReader(c) == nil {
		c = object.BindReader(c, objs).(object.Commit)
	}
	return c, nil
}

func mergePromisedCuts(a, b []revision.PromisedCut) []revision.PromisedCut {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	merged := make(map[object.ID]revision.PromisedCut, len(a)+len(b))
	for _, cut := range a {
		prev := merged[cut.ID]
		prev.ID = cut.ID
		prev.Started = prev.Started || cut.Started
		prev.Excluded = prev.Excluded || cut.Excluded
		merged[cut.ID] = prev
	}
	for _, cut := range b {
		prev := merged[cut.ID]
		prev.ID = cut.ID
		prev.Started = prev.Started || cut.Started
		prev.Excluded = prev.Excluded || cut.Excluded
		merged[cut.ID] = prev
	}
	ids := make([]object.ID, 0, len(merged))
	for id := range merged {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	out := make([]revision.PromisedCut, len(ids))
	for i, id := range ids {
		out[i] = merged[id]
	}
	return out
}

// Choose computes the next bisection [Choice] for state over objs without
// mutating state, repository references, administrative files, or worktrees.
func Choose(ctx context.Context, objs object.Reader, state State, opts Options) (Choice, error) {
	_, choice, err := chooseInternal(ctx, objs, state, opts, false)
	return choice, err
}

// FindCandidates computes both the distance-sorted [Candidate] list (ordered by
// descending Distance then ascending full [object.ID]) and the corresponding
// [Choice] for state over objs. When Choose returns a waiting, merge-base, or
// empty-candidate result before ordinary candidate ranking, the returned
// candidate slice is nil.
func FindCandidates(ctx context.Context, objs object.Reader, state State, opts Options) ([]Candidate, Choice, error) {
	return chooseInternal(ctx, objs, state, opts, true)
}

func chooseInternal(
	ctx context.Context,
	objs object.Reader,
	state State,
	opts Options,
	wantAll bool,
) ([]Candidate, Choice, error) {
	assertContext(ctx)
	if _, err := validateInputs(objs, state); err != nil {
		return nil, Choice{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, Choice{}, err
	}

	if state.Bad == (object.ID{}) {
		return nil, Choice{
			Kind:        ChoiceWaiting,
			MissingBad:  true,
			MissingGood: len(state.Good) == 0,
		}, nil
	}
	if len(state.Good) == 0 && !opts.AllowEmptyGood {
		return nil, Choice{
			Kind:        ChoiceWaiting,
			MissingGood: true,
		}, nil
	}

	readCtx := ctx
	if !opts.AllowPromisorFetch {
		readCtx = promisor.WithoutFetch(ctx)
	}

	badCommit, err := resolveCommitOrPromised(readCtx, objs, state.Bad)
	if err != nil {
		return nil, Choice{}, err
	}

	rawGoodIDs, _ := canonicalizeIDSet(state.Good)
	goodCommits := make([]object.Commit, 0, len(rawGoodIDs))
	seenGoodCommit := make(map[object.ID]struct{}, len(rawGoodIDs))
	for _, gid := range rawGoodIDs {
		gc, gErr := resolveCommitOrPromised(readCtx, objs, gid)
		if gErr != nil {
			return nil, Choice{}, gErr
		}
		if _, dup := seenGoodCommit[gc.ID()]; dup {
			continue
		}
		seenGoodCommit[gc.ID()] = struct{}{}
		goodCommits = append(goodCommits, gc)
	}
	slices.SortFunc(goodCommits, func(a, b object.Commit) int {
		return object.CompareID(a.ID(), b.ID())
	})
	goodIDs := make([]object.ID, len(goodCommits))
	goodSet := make(map[object.ID]struct{}, len(goodCommits))
	for i, gc := range goodCommits {
		goodIDs[i] = gc.ID()
		goodSet[gc.ID()] = struct{}{}
	}

	_, skipSet := canonicalizeIDSet(state.Skipped)

	var (
		shallow            bool
		cuts               []revision.PromisedCut
		notices            []SkippedBaseNotice
		ancestorsValidated = state.AncestorsValidated
	)

	// Preliminary all-parent ancestry and ordered many-tip merge-base check.
	if !ancestorsValidated {
		if len(goodCommits) == 0 {
			ancestorsValidated = true
		} else {
			earlyChoice, hasEarly, aShallow, aCuts, aNotices, err := checkAncestorsAndMergeBases(
				readCtx,
				badCommit,
				goodCommits,
				goodIDs,
				goodSet,
				skipSet,
				state.ExpectedTest,
			)
			if err != nil {
				return nil, Choice{}, err
			}
			shallow = shallow || aShallow
			cuts = mergePromisedCuts(cuts, aCuts)
			notices = aNotices
			if hasEarly {
				earlyChoice.Shallow = shallow
				earlyChoice.PromisedCuts = cuts
				return nil, earlyChoice, nil
			}
			ancestorsValidated = true
		}
	}

	hasPath := hasPathSelector(opts.PathSelector)
	entries, walkRep, err := revision.Collect(readCtx, revision.WalkDefinition{
		Starts:   []object.Commit{badCommit},
		Excludes: goodCommits,
		Options: revision.WalkOptions{
			FirstParent:    state.FirstParent,
			PathSelector:   opts.PathSelector,
			RetainTreeSame: hasPath,
		},
	})
	if err != nil {
		return nil, Choice{}, err
	}
	shallow = shallow || walkRep.Shallow
	cuts = mergePromisedCuts(cuts, walkRep.PromisedCuts)

	if len(entries) == 0 {
		kind := ChoiceInconsistentEndpoints
		if !hasID(goodSet, badCommit.ID()) && (len(goodCommits) == 0 || hasPromisedCut(cuts, badCommit.ID())) {
			kind = ChoiceNoTestableCommit
		}
		return nil, Choice{
			Kind:               kind,
			SkippedBases:       notices,
			AncestorsValidated: ancestorsValidated,
			Shallow:            shallow,
			PromisedCuts:       cuts,
		}, nil
	}

	hasSkips := len(skipSet) > 0
	var (
		allCandidates []Candidate
		selCandidates []Candidate
		total         int
	)
	if wantAll {
		allCandidates, total = ComputeCandidates(entries, state.FirstParent, true)
		selCandidates = allCandidates
	} else {
		selCandidates, total = ComputeCandidates(entries, state.FirstParent, hasSkips)
	}

	if total == 0 {
		return nil, Choice{
			Kind:               ChoiceNoTestableCommit,
			SkippedBases:       notices,
			AncestorsValidated: ancestorsValidated,
			Shallow:            shallow,
			PromisedCuts:       cuts,
		}, nil
	}

	preSkipBestWeight := selCandidates[0].Weight
	var (
		unskipped    []Candidate
		tried        []object.ID
		skippedFirst bool
	)
	if !hasSkips {
		unskipped = selCandidates
	} else {
		for i, cand := range selCandidates {
			cid := cand.Commit.ID()
			if _, skipped := skipSet[cid]; skipped {
				if i == 0 {
					skippedFirst = true
				}
				tried = append(tried, cid)
			} else {
				unskipped = append(unskipped, cand)
			}
		}
	}

	if len(unskipped) == 0 {
		return allCandidates, Choice{
			Kind:               ChoiceAmbiguousSkipped,
			Tried:              tried,
			SkippedBases:       notices,
			AncestorsValidated: ancestorsValidated,
			Shallow:            shallow,
			PromisedCuts:       cuts,
		}, nil
	}

	badID := badCommit.ID()
	chosen := unskipped[0]
	if hasSkips && skippedFirst {
		idx := SkipAwayIndex(len(unskipped))
		if idx >= 0 && idx < len(unskipped) {
			if unskipped[idx].Commit.ID() != badID {
				chosen = unskipped[idx]
			} else if idx > 0 {
				chosen = unskipped[idx-1]
			} else {
				chosen = unskipped[0]
			}
		}
	}

	if chosen.Commit.ID() == badID {
		if len(tried) > 0 {
			triedWithBad := append(slices.Clone(tried), badID)
			return allCandidates, Choice{
				Kind:               ChoiceAmbiguousSkipped,
				Tried:              triedWithBad,
				SkippedBases:       notices,
				AncestorsValidated: ancestorsValidated,
				Shallow:            shallow,
				PromisedCuts:       cuts,
			}, nil
		}
		verdicts, vShallow, vCuts, err := computeParentVerdicts(
			readCtx,
			chosen.Commit,
			goodCommits,
			goodSet,
			skipSet,
			state.FirstParent,
			hasPath,
		)
		if err != nil {
			return nil, Choice{}, err
		}
		shallow = shallow || vShallow
		cuts = mergePromisedCuts(cuts, vCuts)
		return allCandidates, Choice{
			Kind:               ChoiceFirstBad,
			Candidate:          chosen.Commit,
			ParentVerdicts:     verdicts,
			SkippedBases:       notices,
			AncestorsValidated: ancestorsValidated,
			Shallow:            shallow,
			PromisedCuts:       cuts,
		}, nil
	}

	counts := ComputeCounts(total, chosen.Weight, preSkipBestWeight)
	return allCandidates, Choice{
		Kind:               ChoiceNext,
		Candidate:          chosen.Commit,
		Counts:             counts,
		SkippedBases:       notices,
		AncestorsValidated: ancestorsValidated,
		Shallow:            shallow,
		PromisedCuts:       cuts,
	}, nil
}

func checkAncestorsAndMergeBases(
	ctx context.Context,
	badCommit object.Commit,
	goodCommits []object.Commit,
	goodIDs []object.ID,
	goodSet map[object.ID]struct{},
	skipSet map[object.ID]struct{},
	expectedTest object.ID,
) (early Choice, hasEarly bool, shallow bool, cuts []revision.PromisedCut, notices []SkippedBaseNotice, err error) {
	gt := revision.NewGraphTracker()
	endpoints := make([]object.Commit, 0, 1+len(goodCommits))
	endpoints = append(endpoints, badCommit)
	endpoints = append(endpoints, goodCommits...)
	if err := gt.InspectCommits(ctx, endpoints...); err != nil {
		return Choice{}, false, false, nil, nil, err
	}

	badAncestors, err := expandVisibleReachable(ctx, gt, []object.Commit{badCommit}, true, false)
	if err != nil {
		return Choice{}, false, false, nil, nil, err
	}

	anyNotAncestor := false
	for _, gc := range goodCommits {
		_, pres, gErr := gt.ExpandParents(ctx, gc, revision.ExpandParentsOptions{
			Excluded:    true,
			CheckCycles: true,
		})
		if gErr != nil {
			return Choice{}, false, false, nil, nil, gErr
		}
		if !pres {
			anyNotAncestor = true
			continue
		}
		if _, isAnc := badAncestors[gc.ID()]; !isAnc {
			anyNotAncestor = true
		}
	}
	shallow = gt.Shallow()
	cuts = gt.PromisedCuts()
	if !anyNotAncestor {
		return Choice{}, false, shallow, cuts, nil, nil
	}

	mbRes, err := revision.MergeBasesMany(ctx, badCommit, goodCommits...)
	if err != nil {
		return Choice{}, false, false, nil, nil, err
	}
	shallow = shallow || mbRes.Shallow
	cuts = mergePromisedCuts(cuts, mbRes.PromisedCuts)

	badID := badCommit.ID()
	for _, mb := range mbRes.Bases {
		mbID := mb.ID()
		if mbID == badID {
			if expectedTest.IsSet() && expectedTest == badID {
				return Choice{
					Kind:         ChoiceBadMergeBase,
					Candidate:    badCommit,
					SkippedBases: notices,
				}, true, shallow, cuts, notices, nil
			}
			return Choice{
				Kind:         ChoiceInconsistentEndpoints,
				SkippedBases: notices,
			}, true, shallow, cuts, notices, nil
		}
		if _, isGood := goodSet[mbID]; isGood {
			continue
		}
		if _, isSkip := skipSet[mbID]; isSkip {
			notices = append(notices, SkippedBaseNotice{
				Base: mbID,
				Bad:  badID,
				Good: slices.Clone(goodIDs),
			})
			continue
		}
		return Choice{
			Kind:         ChoiceMergeBaseTest,
			Candidate:    mb,
			SkippedBases: notices,
		}, true, shallow, cuts, notices, nil
	}

	return Choice{}, false, shallow, cuts, notices, nil
}

func expandVisibleReachable(
	ctx context.Context,
	gt *revision.GraphTracker,
	seeds []object.Commit,
	started, excluded bool,
) (map[object.ID]struct{}, error) {
	reached := make(map[object.ID]struct{}, len(seeds))
	enqueued := make(map[object.ID]struct{}, len(seeds))
	queue := make([]object.Commit, 0, len(seeds))
	for _, s := range seeds {
		sid := s.ID()
		if _, dup := enqueued[sid]; dup {
			continue
		}
		enqueued[sid] = struct{}{}
		queue = append(queue, s)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		cid := cur.ID()
		if _, done := reached[cid]; done {
			continue
		}
		parents, present, err := gt.ExpandParents(ctx, cur, revision.ExpandParentsOptions{
			Started:     started,
			Excluded:    excluded,
			CheckCycles: true,
		})
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		reached[cid] = struct{}{}
		for _, p := range parents {
			pid := p.ID()
			if _, done := reached[pid]; done {
				continue
			}
			if _, dup := enqueued[pid]; dup {
				continue
			}
			enqueued[pid] = struct{}{}
			queue = append(queue, p)
		}
	}
	return reached, nil
}

func computeParentVerdicts(
	ctx context.Context,
	badCommit object.Commit,
	goodCommits []object.Commit,
	goodSet map[object.ID]struct{},
	skipSet map[object.ID]struct{},
	firstParent bool,
	hasPath bool,
) ([]ParentVerdict, bool, []revision.PromisedCut, error) {
	storedParents, err := revision.StoredParents(ctx, badCommit)
	if err != nil {
		return nil, false, nil, err
	}
	if len(storedParents) == 0 {
		return nil, false, nil, nil
	}

	gt := revision.NewGraphTracker()
	inspectList := make([]object.Commit, 0, 1+len(goodCommits))
	inspectList = append(inspectList, badCommit)
	inspectList = append(inspectList, goodCommits...)
	if err := gt.InspectCommits(ctx, inspectList...); err != nil {
		return nil, false, nil, err
	}

	var goodAncestors map[object.ID]struct{}
	if len(goodCommits) > 0 {
		needAnc := false
		for _, p := range storedParents {
			if _, isGood := goodSet[p.ID()]; !isGood {
				needAnc = true
				break
			}
		}
		if needAnc {
			goodAncestors, err = expandVisibleReachable(ctx, gt, goodCommits, false, true)
			if err != nil {
				return nil, false, nil, err
			}
		}
	}

	effParents, _, err := gt.ExpandParents(ctx, badCommit, revision.ExpandParentsOptions{
		Started:         true,
		FirstParentOnly: firstParent,
		CheckCycles:     true,
	})
	if err != nil {
		return nil, false, nil, err
	}
	visibleEffSet := make(map[object.ID]struct{}, len(effParents))
	for _, ep := range effParents {
		present, pErr := gt.ProbePresent(ctx, ep, true, false)
		if pErr != nil {
			return nil, false, nil, pErr
		}
		if present {
			visibleEffSet[ep.ID()] = struct{}{}
		}
	}

	verdicts := make([]ParentVerdict, len(storedParents))
	for i, sp := range storedParents {
		pid := sp.ID()
		var status ParentStatus
		switch {
		case hasID(goodSet, pid):
			status = ParentExplicitGood
		case hasID(goodAncestors, pid):
			status = ParentGoodAncestor
		case hasID(skipSet, pid):
			status = ParentSkipped
		case firstParent && i > 0:
			status = ParentOutsideSearch
		case !hasID(visibleEffSet, pid):
			status = ParentUnknown
		case hasPath:
			status = ParentOutsideSearch
		default:
			status = ParentUnknown
		}
		verdicts[i] = ParentVerdict{
			CommitID: pid,
			Status:   status,
		}
	}
	return verdicts, gt.Shallow(), gt.PromisedCuts(), nil
}

func hasID(set map[object.ID]struct{}, id object.ID) bool {
	if len(set) == 0 {
		return false
	}
	_, ok := set[id]
	return ok
}

func hasPromisedCut(cuts []revision.PromisedCut, id object.ID) bool {
	for _, cut := range cuts {
		if cut.ID == id {
			return true
		}
	}
	return false
}
