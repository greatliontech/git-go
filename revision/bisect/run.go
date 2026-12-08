package bisect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision"
)

// Verdict represents a commit classification or automated test outcome.
type Verdict string

const (
	// VerdictGood classifies a commit as good (or custom old term).
	VerdictGood Verdict = "good"
	// VerdictBad classifies a commit as bad (or custom new term).
	VerdictBad Verdict = "bad"
	// VerdictSkip marks a commit as untestable / skipped.
	VerdictSkip Verdict = "skip"
	// VerdictAbort stops an automated [Run] while retaining completed progress
	// and state without recording a classification for the aborted candidate.
	VerdictAbort Verdict = "abort"
)

// Valid reports whether v is one of [VerdictGood], [VerdictBad], [VerdictSkip],
// or [VerdictAbort].
func (v Verdict) Valid() bool {
	switch v {
	case VerdictGood, VerdictBad, VerdictSkip, VerdictAbort:
		return true
	default:
		return false
	}
}

// String returns the string form of v.
func (v Verdict) String() string {
	return string(v)
}

func (t Terms) termFor(v Verdict) string {
	eff := t.Effective()
	switch v {
	case VerdictBad:
		return eff.Bad
	case VerdictGood:
		return eff.Good
	case VerdictSkip:
		return "skip"
	default:
		return string(v)
	}
}

// Classification describes one good, bad, or skip classification to apply in
// [Classify]. When Operand is empty, log formatting uses CommitID.String().
type Classification struct {
	Verdict  Verdict
	CommitID object.ID
	Operand  string
}

// LogKind identifies the record type of a [LogRecord].
type LogKind uint8

const (
	// LogKindInitialCommit formats "# <term>: [<oid>] <subject>\n" emitted for
	// initial endpoints supplied directly to start before the start command line.
	LogKindInitialCommit LogKind = iota + 1
	// LogKindStart formats "git bisect start" followed by single-quoted Args.
	LogKindStart
	// LogKindClassify formats "# <term>: [<oid>] <subject>\ngit bisect <term> <operand>\n".
	LogKindClassify
	// LogKindTerms formats "git bisect terms" followed by single-quoted Args.
	LogKindTerms
	// LogKindWaiting formats the "# status: waiting for ...\n" comment.
	LogKindWaiting
	// LogKindFirstBad formats "# first '<bad>' commit: [<oid>] <subject>\n".
	LogKindFirstBad
	// LogKindOnlySkippedLeft formats "# only skipped commits left to test\n".
	LogKindOnlySkippedLeft
	// LogKindPossibleFirstBad formats "# possible first '<bad>' commit: [<oid>] <subject>\n".
	LogKindPossibleFirstBad
)

// Valid reports whether k is a recognized [LogKind].
func (k LogKind) Valid() bool {
	return k >= LogKindInitialCommit && k <= LogKindPossibleFirstBad
}

// String returns the human-readable identifier of k.
func (k LogKind) String() string {
	switch k {
	case LogKindInitialCommit:
		return "initial-commit"
	case LogKindStart:
		return "start"
	case LogKindClassify:
		return "classify"
	case LogKindTerms:
		return "terms"
	case LogKindWaiting:
		return "waiting"
	case LogKindFirstBad:
		return "first-bad"
	case LogKindOnlySkippedLeft:
		return "only-skipped-left"
	case LogKindPossibleFirstBad:
		return "possible-first-bad"
	default:
		return fmt.Sprintf("LogKind(%d)", uint8(k))
	}
}

// LogRecord represents one structured bisection log entry suitable for exact
// BISECT_LOG formatting and replay inspection.
type LogRecord struct {
	Kind        LogKind
	Args        []string
	Term        string
	GoodTerm    string
	CommitID    object.ID
	Operand     string
	Subject     string
	MissingBad  bool
	MissingGood bool
	GoodCount   int
}

func (r LogRecord) clone() LogRecord {
	r.Args = slices.Clone(r.Args)
	return r
}

func cloneLogRecords(records []LogRecord) []LogRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]LogRecord, len(records))
	for i, r := range records {
		out[i] = r.clone()
	}
	return out
}

func isASCIISpaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\v', '\f':
		return true
	default:
		return false
	}
}

func trimRightASCIISpace(line string) string {
	end := len(line)
	for end > 0 && isASCIISpaceByte(line[end-1]) {
		end--
	}
	return line[:end]
}

// CommitSubject extracts the single-line commit subject ("%s") from a raw
// commit message: leading blank lines are skipped, and consecutive non-blank
// lines up to the next blank line have trailing ASCII whitespace stripped and
// are joined with single spaces.
func CommitSubject(message string) string {
	if message == "" {
		return ""
	}
	var sb strings.Builder
	started := false
	rest := message
	for len(rest) > 0 {
		var line string
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = ""
		}
		trimmed := trimRightASCIISpace(line)
		if trimmed == "" {
			if !started {
				continue
			}
			break
		}
		if started {
			sb.WriteByte(' ')
		}
		sb.WriteString(trimmed)
		started = true
	}
	return sb.String()
}

func validateCommitHandle(commit object.Commit) error {
	if commit == nil {
		return &object.InvalidLookupArgumentError{}
	}
	cFmt := commit.Format()
	id := commit.ID()
	if !cFmt.Valid() {
		return &object.InvalidIDError{Format: cFmt}
	}
	if id.IsSet() && id.Format() != cFmt {
		return &object.FormatMismatchError{Expected: cFmt, Actual: id.Format(), ID: id}
	}
	if !id.IsSet() || id.IsNull() {
		return &object.InvalidLookupArgumentError{ID: id}
	}
	if err := object.ValidateKind(commit.Kind()); err != nil {
		return err
	}
	if commit.Kind() != object.KindCommit {
		return &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindCommit, Actual: commit.Kind()}
	}
	return nil
}

// ReadCommitSubject reads commit's message content and returns [CommitSubject].
func ReadCommitSubject(ctx context.Context, commit object.Commit) (string, error) {
	assertContext(ctx)
	if err := validateCommitHandle(commit); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	raw, err := object.ReadCommitMessageBytes(ctx, commit)
	if err != nil {
		return "", err
	}
	return CommitSubject(string(raw)), nil
}

// FormatLog encodes structured [LogRecord] values into exact BISECT_LOG wire
// bytes.
func FormatLog(records []LogRecord) []byte {
	if len(records) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, r := range records {
		badTerm := r.Term
		if badTerm == "" {
			badTerm = "bad"
		}
		goodTerm := r.GoodTerm
		if goodTerm == "" {
			goodTerm = "good"
		}
		switch r.Kind {
		case LogKindInitialCommit:
			fmt.Fprintf(&buf, "# %s: [%s] %s\n", r.Term, r.CommitID, r.Subject)
		case LogKindStart:
			buf.WriteString("git bisect start")
			for _, arg := range r.Args {
				buf.WriteByte(' ')
				buf.WriteString(quote.SQQuote(arg))
			}
			buf.WriteByte('\n')
		case LogKindTerms:
			buf.WriteString("git bisect terms")
			for _, arg := range r.Args {
				buf.WriteByte(' ')
				buf.WriteString(quote.SQQuote(arg))
			}
			buf.WriteByte('\n')
		case LogKindClassify:
			op := r.Operand
			if op == "" {
				op = r.CommitID.String()
			}
			fmt.Fprintf(&buf, "# %s: [%s] %s\ngit bisect %s %s\n", r.Term, r.CommitID, r.Subject, r.Term, op)
		case LogKindWaiting:
			switch {
			case r.MissingGood && r.MissingBad:
				fmt.Fprintf(&buf, "# status: waiting for both '%s' and '%s' commits\n", goodTerm, badTerm)
			case r.MissingBad:
				if r.GoodCount == 1 {
					fmt.Fprintf(&buf, "# status: waiting for '%s' commit, 1 '%s' commit known\n", badTerm, goodTerm)
				} else {
					fmt.Fprintf(&buf, "# status: waiting for '%s' commit, %d '%s' commits known\n", badTerm, r.GoodCount, goodTerm)
				}
			case r.MissingGood:
				fmt.Fprintf(&buf, "# status: waiting for '%s' commit(s), '%s' commit known\n", goodTerm, badTerm)
			}
		case LogKindFirstBad:
			fmt.Fprintf(&buf, "# first '%s' commit: [%s] %s\n", badTerm, r.CommitID, r.Subject)
		case LogKindOnlySkippedLeft:
			buf.WriteString("# only skipped commits left to test\n")
		case LogKindPossibleFirstBad:
			fmt.Fprintf(&buf, "# possible first '%s' commit: [%s] %s\n", badTerm, r.CommitID, r.Subject)
		}
	}
	return buf.Bytes()
}

// TransitionResult bundles the updated immutable [State], resulting [Choice],
// and appended [LogRecord] slice produced by [Classify].
type TransitionResult struct {
	State  State
	Choice Choice
	Log    []LogRecord
}

type resolvedClassification struct {
	verdict  Verdict
	commitID object.ID
	operand  string
	subject  string
}

// Classify applies one or more good, bad, or skip classifications to state
// without mutating caller inputs, invalidating ancestry validation and the
// expected test commit when any classified commit differs from
// state.ExpectedTest, then computes the resulting [Choice] and log records.
func Classify(
	ctx context.Context,
	objs object.Reader,
	state State,
	classifications []Classification,
	opts Options,
) (TransitionResult, error) {
	assertContext(ctx)
	expectedFmt, err := validateInputs(objs, state)
	if err != nil {
		return TransitionResult{}, err
	}
	if len(classifications) == 0 {
		return TransitionResult{}, &InvalidOptionsError{
			Option: "Classifications",
			Reason: "at least one classification is required",
		}
	}

	badCount := 0
	for i, cl := range classifications {
		switch cl.Verdict {
		case VerdictBad:
			badCount++
			if badCount > 1 {
				return TransitionResult{}, &InvalidOptionsError{
					Option: "Classifications",
					Reason: "at most one bad commit may be classified per transition",
				}
			}
		case VerdictGood, VerdictSkip:
		default:
			return TransitionResult{}, &InvalidOptionsError{
				Option: fmt.Sprintf("Classifications[%d].Verdict", i),
				Value:  string(cl.Verdict),
				Reason: "classification verdict must be good, bad, or skip",
			}
		}
		if err := validateRequiredID(fmt.Sprintf("Classifications[%d].CommitID", i), cl.CommitID, &expectedFmt); err != nil {
			return TransitionResult{}, &InvalidOptionsError{
				Option: fmt.Sprintf("Classifications[%d].CommitID", i),
				Value:  cl.CommitID.String(),
				Reason: "invalid classification commit id",
				Cause:  err,
			}
		}
		if strings.ContainsAny(cl.Operand, "\r\n\x00") {
			return TransitionResult{}, &InvalidOptionsError{
				Option: fmt.Sprintf("Classifications[%d].Operand", i),
				Value:  cl.Operand,
				Reason: "classification operand must not contain line breaks or NUL",
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return TransitionResult{}, err
	}

	readCtx := ctx
	if !opts.AllowPromisorFetch {
		readCtx = promisor.WithoutFetch(ctx)
	}

	// Verify all classified objects peel to commits and read their subjects
	// before applying any transition.
	resolved := make([]resolvedClassification, len(classifications))
	for i, cl := range classifications {
		obj, oErr := objs.Object(readCtx, cl.CommitID)
		if oErr != nil {
			return TransitionResult{}, oErr
		}
		if object.BoundReader(obj) == nil {
			obj = object.BindReader(obj, objs)
		}
		commit, pErr := revision.PeelToCommit(readCtx, obj)
		if pErr != nil {
			return TransitionResult{}, pErr
		}
		if object.BoundReader(commit) == nil {
			commit = object.BindReader(commit, objs).(object.Commit)
		}
		var subj string
		if opts.RecordLog {
			var sErr error
			subj, sErr = ReadCommitSubject(readCtx, commit)
			if sErr != nil {
				return TransitionResult{}, sErr
			}
		}
		op := cl.Operand
		if op == "" {
			op = commit.ID().String()
		}
		resolved[i] = resolvedClassification{
			verdict:  cl.Verdict,
			commitID: commit.ID(),
			operand:  op,
			subject:  subj,
		}
	}

	nextState := state.Clone()
	nextState.Good, _ = canonicalizeIDSet(nextState.Good)
	nextState.Skipped, _ = canonicalizeIDSet(nextState.Skipped)
	terms := nextState.Terms.Effective()

	var logs []LogRecord
	expected := nextState.ExpectedTest
	for _, item := range resolved {
		switch item.verdict {
		case VerdictBad:
			nextState.Bad = item.commitID
		case VerdictGood:
			nextState.Good = insertUniqueSortedID(nextState.Good, item.commitID)
		case VerdictSkip:
			nextState.Skipped = insertUniqueSortedID(nextState.Skipped, item.commitID)
		}
		if !expected.IsSet() || item.commitID != expected {
			nextState.AncestorsValidated = false
			nextState.ExpectedTest = object.ID{}
			expected = object.ID{}
		}
		if opts.RecordLog {
			logs = append(logs, LogRecord{
				Kind:     LogKindClassify,
				Term:     terms.termFor(item.verdict),
				CommitID: item.commitID,
				Operand:  item.operand,
				Subject:  item.subject,
			})
		}
	}

	choice, err := Choose(ctx, objs, nextState, opts)
	if err != nil {
		return TransitionResult{}, err
	}
	if choice.AncestorsValidated {
		nextState.AncestorsValidated = true
	}
	if choice.Kind == ChoiceNext || choice.Kind == ChoiceMergeBaseTest {
		nextState.ExpectedTest = choice.Candidate.ID()
	}

	if opts.RecordLog {
		postLogs, err := ChoiceLogRecords(ctx, objs, nextState, choice, opts)
		if err != nil {
			return TransitionResult{}, err
		}
		logs = append(logs, postLogs...)
	}

	return TransitionResult{
		State:  nextState,
		Choice: choice,
		Log:    logs,
	}, nil
}

func insertUniqueSortedID(sorted []object.ID, id object.ID) []object.ID {
	pos, found := slices.BinarySearchFunc(sorted, id, object.CompareID)
	if found {
		return sorted
	}
	return slices.Insert(sorted, pos, id)
}

// ChoiceLogRecords builds the trailing status, first-bad, or ambiguous-skipped
// [LogRecord] entries corresponding to choice over state and objs without
// mutating repository state. Non-logging choices ([ChoiceNext],
// [ChoiceMergeBaseTest], [ChoiceBadMergeBase], [ChoiceInconsistentEndpoints],
// and [ChoiceNoTestableCommit]) return nil, nil.
func ChoiceLogRecords(
	ctx context.Context,
	objs object.Reader,
	state State,
	choice Choice,
	opts Options,
) ([]LogRecord, error) {
	assertContext(ctx)
	expectedFmt, err := validateInputs(objs, state)
	if err != nil {
		return nil, err
	}
	if !choice.Kind.Valid() {
		return nil, &InvalidOptionsError{
			Option: "Choice.Kind",
			Value:  choice.Kind.String(),
			Reason: "unrecognized choice kind",
		}
	}
	if choice.Kind == ChoiceWaiting && !choice.MissingBad && !choice.MissingGood {
		return nil, &InvalidOptionsError{
			Option: "Choice",
			Reason: "ChoiceWaiting requires MissingBad or MissingGood",
		}
	}
	if choice.Kind == ChoiceFirstBad {
		if err := validateCommitHandle(choice.Candidate); err != nil {
			return nil, &InvalidOptionsError{
				Option: "Choice.Candidate",
				Reason: "ChoiceFirstBad requires a valid candidate commit",
				Cause:  err,
			}
		}
		if expectedFmt.Valid() && choice.Candidate.Format() != expectedFmt {
			return nil, &InvalidOptionsError{
				Option: "Choice.Candidate",
				Value:  choice.Candidate.ID().String(),
				Reason: "candidate commit hash format mismatch",
				Cause: &object.FormatMismatchError{
					Expected: expectedFmt,
					Actual:   choice.Candidate.Format(),
					ID:       choice.Candidate.ID(),
				},
			}
		}
	}
	if choice.Kind == ChoiceAmbiguousSkipped && state.Bad == (object.ID{}) {
		return nil, &InvalidStateError{
			Field:  "Bad",
			Reason: "ChoiceAmbiguousSkipped requires a Bad commit",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	readCtx := ctx
	if !opts.AllowPromisorFetch {
		readCtx = promisor.WithoutFetch(ctx)
	}
	terms := state.Terms.Effective()
	goodIDs, _ := canonicalizeIDSet(state.Good)

	switch choice.Kind {
	case ChoiceWaiting:
		return []LogRecord{{
			Kind:        LogKindWaiting,
			Term:        terms.Bad,
			GoodTerm:    terms.Good,
			MissingBad:  choice.MissingBad,
			MissingGood: choice.MissingGood,
			GoodCount:   len(goodIDs),
		}}, nil

	case ChoiceFirstBad:
		subj, err := ReadCommitSubject(readCtx, choice.Candidate)
		if err != nil {
			return nil, err
		}
		return []LogRecord{{
			Kind:     LogKindFirstBad,
			Term:     terms.Bad,
			CommitID: choice.Candidate.ID(),
			Subject:  subj,
		}}, nil

	case ChoiceAmbiguousSkipped:
		badCommit, err := resolveCommitOrPromised(readCtx, objs, state.Bad)
		if err != nil {
			return nil, err
		}
		goodCommits := make([]object.Commit, 0, len(goodIDs))
		for _, gid := range goodIDs {
			gc, gErr := resolveCommitOrPromised(readCtx, objs, gid)
			if gErr != nil {
				return nil, gErr
			}
			goodCommits = append(goodCommits, gc)
		}
		entries, _, err := revision.Collect(readCtx, revision.WalkDefinition{
			Starts:   []object.Commit{badCommit},
			Excludes: goodCommits,
		})
		if err != nil {
			return nil, err
		}
		records := make([]LogRecord, 0, 1+len(entries))
		records = append(records, LogRecord{Kind: LogKindOnlySkippedLeft})
		for _, entry := range entries {
			subj, sErr := ReadCommitSubject(readCtx, entry.Commit)
			if sErr != nil {
				return nil, sErr
			}
			records = append(records, LogRecord{
				Kind:     LogKindPossibleFirstBad,
				Term:     terms.Bad,
				CommitID: entry.Commit.ID(),
				Subject:  subj,
			})
		}
		return records, nil

	default:
		return nil, nil
	}
}

// TestOutcome holds the structured [Verdict] and optional caller diagnostic
// returned by a [TestPredicate].
type TestOutcome struct {
	Verdict    Verdict
	Diagnostic string
}

// TestPredicate evaluates a candidate commit without requiring a worktree or
// external shell interpreter.
type TestPredicate interface {
	TestCommit(ctx context.Context, candidate object.Commit) (TestOutcome, error)
}

// TestPredicateFunc adapts an ordinary function to [TestPredicate].
type TestPredicateFunc func(ctx context.Context, candidate object.Commit) (TestOutcome, error)

// TestCommit implements [TestPredicate].
func (f TestPredicateFunc) TestCommit(ctx context.Context, candidate object.Commit) (TestOutcome, error) {
	assertContext(ctx)
	if f == nil {
		if err := ctx.Err(); err != nil {
			return TestOutcome{}, err
		}
		return TestOutcome{}, &InvalidOptionsError{
			Option: "Predicate",
			Reason: "nil TestPredicateFunc",
		}
	}
	return f(ctx, candidate)
}

func hasTestPredicate(p TestPredicate) bool {
	if p == nil {
		return false
	}
	if fn, ok := p.(TestPredicateFunc); ok && fn == nil {
		return false
	}
	return true
}

// StepRecord records one candidate evaluation and resulting transition during
// an automated [Run].
type StepRecord struct {
	Candidate object.ID
	Outcome   TestOutcome
	Choice    Choice
}

// RunResult summarizes a completed, stopped, or partially completed [Run],
// retaining all completed steps, logs, updated immutable [State], and boundary
// reports even when stopped by [VerdictAbort] or interrupted by cancellation or
// error.
type RunResult struct {
	Stopped      bool
	FinalChoice  Choice
	State        State
	Steps        []StepRecord
	Log          []LogRecord
	Shallow      bool
	PromisedCuts []revision.PromisedCut
}

// Run repeatedly selects a candidate commit, evaluates predicate, applies its
// good, bad, or skip verdict, and advances until a terminal choice, waiting
// state, [VerdictAbort], cancellation, or error occurs.
func Run(
	ctx context.Context,
	objs object.Reader,
	state State,
	predicate TestPredicate,
	opts Options,
) (RunResult, error) {
	assertContext(ctx)
	if objs == nil {
		return RunResult{}, &InvalidOptionsError{
			Option: "Objects",
			Reason: "nil object.Reader",
		}
	}
	if !hasTestPredicate(predicate) {
		return RunResult{}, &InvalidOptionsError{
			Option: "Predicate",
			Reason: "nil TestPredicate",
		}
	}
	if _, err := validateInputs(objs, state); err != nil {
		return RunResult{}, err
	}

	curState := state.Clone()
	curState.Good, _ = canonicalizeIDSet(curState.Good)
	curState.Skipped, _ = canonicalizeIDSet(curState.Skipped)

	var (
		steps      []StepRecord
		logs       []LogRecord
		allShallow bool
		allCuts    []revision.PromisedCut
		lastChoice Choice
	)
	tested := make(map[object.ID]struct{})

	snapshot := func(stopped bool, final Choice) RunResult {
		return RunResult{
			Stopped:      stopped,
			FinalChoice:  final,
			State:        curState.Clone(),
			Steps:        slices.Clone(steps),
			Log:          cloneLogRecords(logs),
			Shallow:      allShallow,
			PromisedCuts: slices.Clone(allCuts),
		}
	}

	if err := ctx.Err(); err != nil {
		return snapshot(false, lastChoice), err
	}

	choice, err := Choose(ctx, objs, curState, opts)
	if err != nil {
		return snapshot(false, lastChoice), err
	}
	allShallow = allShallow || choice.Shallow
	allCuts = mergePromisedCuts(allCuts, choice.PromisedCuts)
	if choice.AncestorsValidated {
		curState.AncestorsValidated = true
	}
	if choice.Kind != ChoiceNext && choice.Kind != ChoiceMergeBaseTest {
		if opts.RecordLog {
			postLogs, lErr := ChoiceLogRecords(ctx, objs, curState, choice, opts)
			if lErr != nil {
				return snapshot(false, choice), lErr
			}
			logs = append(logs, postLogs...)
		}
		return snapshot(false, choice), nil
	}
	curState.ExpectedTest = choice.Candidate.ID()
	lastChoice = choice

	for {
		if err := ctx.Err(); err != nil {
			return snapshot(false, lastChoice), err
		}

		candID := choice.Candidate.ID()
		if _, dup := tested[candID]; dup {
			return snapshot(false, choice), &InvalidStateError{
				Field:  "Candidate",
				Reason: "candidate commit was already classified in this run",
			}
		}
		tested[candID] = struct{}{}

		outcome, err := predicate.TestCommit(ctx, choice.Candidate)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return snapshot(false, choice), err
			}
			return snapshot(false, choice), &TestFailedError{
				Candidate: candID,
				Verdict:   outcome.Verdict,
				Reason:    "test predicate returned error",
				Cause:     err,
			}
		}

		switch outcome.Verdict {
		case VerdictAbort:
			steps = append(steps, StepRecord{
				Candidate: candID,
				Outcome:   outcome,
				Choice:    choice,
			})
			return snapshot(true, choice), nil

		case VerdictGood, VerdictBad, VerdictSkip:
			tr, cErr := Classify(ctx, objs, curState, []Classification{{
				Verdict:  outcome.Verdict,
				CommitID: candID,
			}}, opts)
			if cErr != nil {
				return snapshot(false, choice), cErr
			}
			curState = tr.State
			allShallow = allShallow || tr.Choice.Shallow
			allCuts = mergePromisedCuts(allCuts, tr.Choice.PromisedCuts)
			logs = append(logs, tr.Log...)
			steps = append(steps, StepRecord{
				Candidate: candID,
				Outcome:   outcome,
				Choice:    tr.Choice,
			})
			lastChoice = tr.Choice
			if tr.Choice.Kind != ChoiceNext && tr.Choice.Kind != ChoiceMergeBaseTest {
				return snapshot(false, tr.Choice), nil
			}
			choice = tr.Choice

		default:
			return snapshot(false, choice), &TestFailedError{
				Candidate: candID,
				Verdict:   outcome.Verdict,
				Reason:    "unrecognized test verdict",
			}
		}
	}
}
