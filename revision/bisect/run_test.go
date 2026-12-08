package bisect_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type panicOnMessageCommit struct {
	format object.Format
	kind   object.Kind
	id     object.ID
}

func (c panicOnMessageCommit) Format() object.Format                       { return c.format }
func (c panicOnMessageCommit) Kind() object.Kind                           { return c.kind }
func (c panicOnMessageCommit) ID() object.ID                               { return c.id }
func (c panicOnMessageCommit) Size(context.Context) (uint64, error)        { panic("unexpected Size") }
func (c panicOnMessageCommit) Open(context.Context) (io.ReadCloser, error) { panic("unexpected Open") }
func (c panicOnMessageCommit) Tree(context.Context) (object.Tree, error)   { panic("unexpected Tree") }
func (c panicOnMessageCommit) Parents(context.Context) ([]object.Commit, error) {
	panic("unexpected Parents")
}
func (c panicOnMessageCommit) Author(context.Context) (object.Identity, error) {
	panic("unexpected Author")
}
func (c panicOnMessageCommit) Committer(context.Context) (object.Identity, error) {
	panic("unexpected Committer")
}
func (c panicOnMessageCommit) Encoding(context.Context) (string, bool, error) {
	panic("unexpected Encoding")
}
func (c panicOnMessageCommit) ExtraHeaders(context.Context) ([]object.Header, error) {
	panic("unexpected ExtraHeaders")
}
func (c panicOnMessageCommit) Message(context.Context) (object.Content, error) {
	panic("Message called before handle validation")
}

func TestCommitSubjectAndFormatLog(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-log")

	subjCases := []struct {
		msg  string
		want string
	}{
		{"", ""},
		{"   \n\t\r\n", ""},
		{"single line\n", "single line"},
		{"\n\n  \r\nfirst line   \r\nsecond line\t\n\nbody paragraph\n", "first line second line"},
		{"no trailing newline", "no trailing newline"},
	}
	for _, tc := range subjCases {
		if got := bisect.CommitSubject(tc.msg); got != tc.want {
			t.Errorf("CommitSubject(%q) = %q, want %q", tc.msg, got, tc.want)
		}
	}

	if bisect.FormatLog(nil) != nil {
		t.Fatal("expected nil FormatLog on empty slice")
	}

	for _, lk := range []bisect.LogKind{
		bisect.LogKindInitialCommit, bisect.LogKindStart, bisect.LogKindClassify,
		bisect.LogKindTerms, bisect.LogKindWaiting, bisect.LogKindFirstBad,
		bisect.LogKindOnlySkippedLeft, bisect.LogKindPossibleFirstBad,
	} {
		if !lk.Valid() || lk.String() == "" {
			t.Fatalf("unexpected LogKind(%v)", lk)
		}
	}
	if bisect.LogKind(0).Valid() {
		t.Fatal("zero LogKind reported Valid")
	}

	idA := mustHexID(t, object.SHA1, 0x10)
	idB := mustHexID(t, object.SHA1, 0x20)
	records := []bisect.LogRecord{
		{Kind: bisect.LogKindInitialCommit, Term: "bad", CommitID: idB, Subject: "broken head"},
		{Kind: bisect.LogKindInitialCommit, Term: "good", CommitID: idA, Subject: "clean base"},
		{Kind: bisect.LogKindStart, Args: []string{"HEAD", "v1.0", "--", "a'b!txt"}},
		{Kind: bisect.LogKindTerms, Args: []string{"--term-good"}},
		{Kind: bisect.LogKindWaiting, Term: "bad", GoodTerm: "good", MissingBad: true, MissingGood: true},
		{Kind: bisect.LogKindWaiting, Term: "bad", GoodTerm: "good", MissingBad: true, GoodCount: 1},
		{Kind: bisect.LogKindWaiting, Term: "bad", GoodTerm: "good", MissingBad: true, GoodCount: 2},
		{Kind: bisect.LogKindWaiting, Term: "bad", GoodTerm: "good", MissingGood: true},
		{Kind: bisect.LogKindClassify, Term: "good", CommitID: idA, Subject: "clean base"},
		{Kind: bisect.LogKindFirstBad, Term: "bad", CommitID: idB, Subject: "broken head"},
		{Kind: bisect.LogKindOnlySkippedLeft},
		{Kind: bisect.LogKindPossibleFirstBad, Term: "bad", CommitID: idB, Subject: "broken head"},
	}
	rendered := string(bisect.FormatLog(records))
	wantLines := []string{
		"# bad: [" + idB.String() + "] broken head",
		"# good: [" + idA.String() + "] clean base",
		"git bisect start 'HEAD' 'v1.0' '--' 'a'\\''b'\\!'txt'",
		"git bisect terms '--term-good'",
		"# status: waiting for both 'good' and 'bad' commits",
		"# status: waiting for 'bad' commit, 1 'good' commit known",
		"# status: waiting for 'bad' commit, 2 'good' commits known",
		"# status: waiting for 'good' commit(s), 'bad' commit known",
		"# good: [" + idA.String() + "] clean base",
		"git bisect good " + idA.String(),
		"# first 'bad' commit: [" + idB.String() + "] broken head",
		"# only skipped commits left to test",
		"# possible first 'bad' commit: [" + idB.String() + "] broken head",
		"",
	}
	if want := strings.Join(wantLines, "\n"); rendered != want {
		t.Fatalf("FormatLog mismatch:\ngot:\n%s\nwant:\n%s", rendered, want)
	}

	// ReadCommitSubject validation precedence: nil ctx panics, invalid commit handles
	// fail BEFORE ctx.Err() and BEFORE commit.Message(ctx).
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context in ReadCommitSubject")
			}
		}()
		//nolint:staticcheck // Deliberate nil-context misuse probe.
		_, _ = bisect.ReadCommitSubject(nil, nil)
	}()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	nullSHA1, _ := object.SHA1.NullID()
	sha256ID := mustHexID(t, object.SHA256, 0x33)

	badCommits := []struct {
		name   string
		commit object.Commit
		want   error
	}{
		{"nil commit", nil, object.ErrInvalidLookupArgument},
		{"invalid format", panicOnMessageCommit{format: object.Format(99), kind: object.KindCommit, id: idA}, object.ErrInvalidID},
		{"format mismatch", panicOnMessageCommit{format: object.SHA1, kind: object.KindCommit, id: sha256ID}, object.ErrFormatMismatch},
		{"unset id", panicOnMessageCommit{format: object.SHA1, kind: object.KindCommit}, object.ErrInvalidLookupArgument},
		{"null id", panicOnMessageCommit{format: object.SHA1, kind: object.KindCommit, id: nullSHA1}, object.ErrInvalidLookupArgument},
		{"wrong kind", panicOnMessageCommit{format: object.SHA1, kind: object.KindTag, id: idA}, object.ErrUnexpectedObjectType},
	}
	for _, tc := range badCommits {
		if _, err := bisect.ReadCommitSubject(canceledCtx, tc.commit); !errors.Is(err, tc.want) {
			t.Fatalf("ReadCommitSubject(%s, canceled) = %v, want %v before ctx.Err()/Message", tc.name, err, tc.want)
		}
	}
	if _, err := bisect.ReadCommitSubject(canceledCtx, panicOnMessageCommit{format: object.SHA1, kind: object.KindCommit, id: idA}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadCommitSubject(valid handle, canceled) = %v, want context.Canceled", err)
	}
}

func TestChoiceLogRecordsValidationAndFormatting(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-inputs",
		"REQ-bisect-log",
		"REQ-bisect-precedence",
		"REQ-bisect-virtual",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	chain := makeLinearChain(t, store, 4) // c0..c3

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context in ChoiceLogRecords")
			}
		}()
		//nolint:staticcheck // Deliberate nil-context misuse probe.
		_, _ = bisect.ChoiceLogRecords(nil, store, bisect.State{}, bisect.Choice{Kind: bisect.ChoiceWaiting}, bisect.DefaultOptions())
	}()

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := bisect.ChoiceLogRecords(canceledCtx, nil, bisect.State{}, bisect.Choice{Kind: bisect.ChoiceWaiting}, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) {
		t.Fatalf("ChoiceLogRecords(nil objs) = %v, want ErrInvalidOptions", err)
	}
	nullID, _ := object.SHA1.NullID()
	if _, err := bisect.ChoiceLogRecords(canceledCtx, store, bisect.State{Bad: nullID}, bisect.Choice{Kind: bisect.ChoiceWaiting}, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidState) {
		t.Fatalf("ChoiceLogRecords(null Bad) = %v, want ErrInvalidState", err)
	}
	if _, err := bisect.ChoiceLogRecords(canceledCtx, store, bisect.State{}, bisect.Choice{Kind: bisect.ChoiceKind(99)}, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) {
		t.Fatalf("ChoiceLogRecords(invalid ChoiceKind) = %v, want ErrInvalidOptions", err)
	}
	if _, err := bisect.ChoiceLogRecords(canceledCtx, store, bisect.State{Bad: chain[1].ID()}, bisect.Choice{Kind: bisect.ChoiceFirstBad}, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) {
		t.Fatalf("ChoiceLogRecords(ChoiceFirstBad nil Candidate) = %v, want ErrInvalidOptions", err)
	}
	store256 := newMemObjectStore(object.SHA256)
	c256 := makeLinearChain(t, store256, 1)[0]
	if _, err := bisect.ChoiceLogRecords(canceledCtx, store, bisect.State{Bad: chain[1].ID()}, bisect.Choice{Kind: bisect.ChoiceFirstBad, Candidate: c256}, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) || !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ChoiceLogRecords(ChoiceFirstBad mismatched Candidate) = %v, want ErrInvalidOptions+ErrFormatMismatch", err)
	}
	if _, err := bisect.ChoiceLogRecords(canceledCtx, store, bisect.State{}, bisect.Choice{Kind: bisect.ChoiceAmbiguousSkipped}, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidState) {
		t.Fatalf("ChoiceLogRecords(ChoiceAmbiguousSkipped empty Bad) = %v, want ErrInvalidState", err)
	}
	if _, err := bisect.ChoiceLogRecords(canceledCtx, store, bisect.State{}, bisect.Choice{Kind: bisect.ChoiceWaiting, MissingBad: true, MissingGood: true}, bisect.DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("ChoiceLogRecords(valid, canceled) = %v, want context.Canceled", err)
	}

	// Waiting choice deduplicates Good IDs when counting known good commits.
	waitLogs, err := bisect.ChoiceLogRecords(ctx, store, bisect.State{
		Good: []object.ID{chain[0].ID(), chain[0].ID()},
	}, bisect.Choice{
		Kind:       bisect.ChoiceWaiting,
		MissingBad: true,
	}, bisect.DefaultOptions())
	if err != nil || len(waitLogs) != 1 || waitLogs[0].Kind != bisect.LogKindWaiting || waitLogs[0].GoodCount != 1 {
		t.Fatalf("ChoiceLogRecords(Waiting) = (%+v, %v), want GoodCount=1", waitLogs, err)
	}

	// Non-logging choice returns nil, nil.
	nextLogs, err := bisect.ChoiceLogRecords(ctx, store, bisect.State{
		Bad:  chain[3].ID(),
		Good: []object.ID{chain[0].ID()},
	}, bisect.Choice{
		Kind:      bisect.ChoiceNext,
		Candidate: chain[1],
	}, bisect.DefaultOptions())
	if err != nil || nextLogs != nil {
		t.Fatalf("ChoiceLogRecords(ChoiceNext) = (%+v, %v), want (nil, nil)", nextLogs, err)
	}
}

func TestClassifyValidationInvalidationAndMergeBaseTransition(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-invalidate",
		"REQ-bisect-virtual",
		"REQ-bisect-result",
		"REQ-bisect-precedence",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	chain := makeLinearChain(t, store, 5) // c0..c4

	// Reject empty classifications, >1 bad, abort verdict, newline in operand.
	badInputs := [][]bisect.Classification{
		nil,
		{{Verdict: bisect.VerdictBad, CommitID: chain[4].ID()}, {Verdict: bisect.VerdictBad, CommitID: chain[3].ID()}},
		{{Verdict: bisect.VerdictAbort, CommitID: chain[2].ID()}},
		{{Verdict: bisect.Verdict("unknown"), CommitID: chain[2].ID()}},
		{{Verdict: bisect.VerdictGood, CommitID: chain[0].ID(), Operand: "bad\nline"}},
	}
	for i, cls := range badInputs {
		if _, err := bisect.Classify(ctx, store, bisect.State{}, cls, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) {
			t.Errorf("case %d: err = %v, want ErrInvalidOptions", i, err)
		}
	}

	// Step-by-step virtual start: classify Good first -> Waiting; then Bad -> Next!
	tr1, err := bisect.Classify(ctx, store, bisect.State{}, []bisect.Classification{
		{Verdict: bisect.VerdictGood, CommitID: chain[0].ID()},
	}, bisect.DefaultOptions())
	if err != nil || tr1.Choice.Kind != bisect.ChoiceWaiting || len(tr1.Log) != 2 {
		t.Fatalf("tr1 = (%+v, %v)", tr1, err)
	}

	tr2, err := bisect.Classify(ctx, store, tr1.State, []bisect.Classification{
		{Verdict: bisect.VerdictBad, CommitID: chain[4].ID()},
	}, bisect.DefaultOptions())
	if err != nil || tr2.Choice.Kind != bisect.ChoiceNext || tr2.Choice.Candidate.ID() != chain[2].ID() {
		t.Fatalf("tr2 = (%+v, %v)", tr2, err)
	}
	if tr2.State.ExpectedTest != chain[2].ID() || !tr2.State.AncestorsValidated {
		t.Fatalf("expected ExpectedTest=c2 and AncestorsValidated=true, got %+v", tr2.State)
	}

	// Classifying a DIFFERENT commit than ExpectedTest (e.g. divergent commit on
	// another branch) MUST invalidate AncestorsValidated before Choose runs, so
	// Choose detects the non-ancestral good commit and returns ChoiceMergeBaseTest!
	divergentGood := makeCommit(t, store, 5000, []object.Commit{chain[1]}, commitOpts{
		message: "divergent good\n",
		files:   map[string]string{"div.txt": "1"},
	})
	trDiv, err := bisect.Classify(ctx, store, tr2.State, []bisect.Classification{
		{Verdict: bisect.VerdictGood, CommitID: divergentGood.ID()},
	}, bisect.DefaultOptions())
	if err != nil || trDiv.Choice.Kind != bisect.ChoiceMergeBaseTest || trDiv.Choice.Candidate.ID() != chain[1].ID() {
		t.Fatalf("expected invalidation to trigger ChoiceMergeBaseTest on c1, got (%+v, %v)", trDiv, err)
	}
	if trDiv.State.AncestorsValidated || trDiv.State.ExpectedTest != chain[1].ID() {
		t.Fatalf("unexpected state after MergeBaseTest: %+v", trDiv.State)
	}

	// Now classifying that expected merge base (c1) as BAD preserves ExpectedTest
	// into Choose and yields ChoiceBadMergeBase (NOT ChoiceInconsistentEndpoints)!
	trBadMB, err := bisect.Classify(ctx, store, trDiv.State, []bisect.Classification{
		{Verdict: bisect.VerdictBad, CommitID: chain[1].ID()},
	}, bisect.DefaultOptions())
	if err != nil || trBadMB.Choice.Kind != bisect.ChoiceBadMergeBase {
		t.Fatalf("expected ChoiceBadMergeBase when expected merge base tested bad, got (%+v, %v)", trBadMB, err)
	}
}

func TestRunAutomatedLoopAbortErrorsAndCancellation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-run",
		"REQ-bisect-virtual",
		"REQ-bisect-outcomes",
		"REQ-bisect-finite",
		"REQ-bisect-cancel",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	chain := makeLinearChain(t, store, 17) // c0..c16

	// Nil predicate and typed-nil TestPredicateFunc fail ahead of ctx.Err().
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := bisect.Run(cancelledCtx, store, bisect.State{}, nil, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) {
		t.Fatalf("nil predicate err = %v, want ErrInvalidOptions", err)
	}
	var nilPredFunc bisect.TestPredicateFunc
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context in TestPredicateFunc.TestCommit")
			}
		}()
		//nolint:staticcheck // Deliberate nil-context misuse probe.
		_, _ = nilPredFunc.TestCommit(nil, chain[0])
	}()
	if _, err := bisect.Run(cancelledCtx, store, bisect.State{}, nilPredFunc, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) {
		t.Fatalf("typed-nil TestPredicateFunc err = %v, want ErrInvalidOptions", err)
	}
	if _, err := nilPredFunc.TestCommit(cancelledCtx, chain[0]); !errors.Is(err, context.Canceled) {
		t.Fatalf("direct call on nil TestPredicateFunc(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := nilPredFunc.TestCommit(ctx, chain[0]); !errors.Is(err, bisect.ErrInvalidOptions) {
		t.Fatalf("direct call on nil TestPredicateFunc err = %v, want ErrInvalidOptions", err)
	}

	// 0. Step-0 terminal or waiting states in Run populate res.Log via ChoiceLogRecords
	//    without invoking the predicate!
	neverCalledPred := bisect.TestPredicateFunc(func(context.Context, object.Commit) (bisect.TestOutcome, error) {
		t.Fatal("predicate must not be called when step-0 Choose is terminal or waiting")
		return bisect.TestOutcome{}, nil
	})
	resWait0, err := bisect.Run(ctx, store, bisect.State{Bad: chain[2].ID()}, neverCalledPred, bisect.DefaultOptions())
	if err != nil || resWait0.FinalChoice.Kind != bisect.ChoiceWaiting || len(resWait0.Steps) != 0 || len(resWait0.Log) != 1 || resWait0.Log[0].Kind != bisect.LogKindWaiting {
		t.Fatalf("step-0 Waiting Run = (%+v, %v), want 1 LogKindWaiting record", resWait0, err)
	}

	resFB0, err := bisect.Run(ctx, store, bisect.State{
		Bad:  chain[1].ID(),
		Good: []object.ID{chain[0].ID()},
	}, neverCalledPred, bisect.DefaultOptions())
	if err != nil || resFB0.FinalChoice.Kind != bisect.ChoiceFirstBad || len(resFB0.Steps) != 0 || len(resFB0.Log) != 1 || resFB0.Log[0].Kind != bisect.LogKindFirstBad || resFB0.Log[0].CommitID != chain[1].ID() {
		t.Fatalf("step-0 FirstBad Run = (%+v, %v), want 1 LogKindFirstBad record for c1", resFB0, err)
	}

	resAmb0, err := bisect.Run(ctx, store, bisect.State{
		Bad:     chain[2].ID(),
		Good:    []object.ID{chain[0].ID()},
		Skipped: []object.ID{chain[1].ID()},
	}, neverCalledPred, bisect.DefaultOptions())
	if err != nil || resAmb0.FinalChoice.Kind != bisect.ChoiceAmbiguousSkipped || len(resAmb0.Steps) != 0 || len(resAmb0.Log) != 3 || resAmb0.Log[0].Kind != bisect.LogKindOnlySkippedLeft {
		t.Fatalf("step-0 AmbiguousSkipped Run = (%+v, %v), want OnlySkippedLeft + 2 PossibleFirstBad records", resAmb0, err)
	}
	if _, err := bisect.ChoiceLogRecords(ctx, store, bisect.State{}, bisect.Choice{Kind: bisect.ChoiceWaiting}, bisect.DefaultOptions()); !errors.Is(err, bisect.ErrInvalidOptions) {
		t.Fatalf("ChoiceLogRecords(ChoiceWaiting with !MissingBad && !MissingGood) = %v, want ErrInvalidOptions", err)
	}

	// 1. Clean automated run isolating chain[11] in 4 binary-search steps!
	initial := bisect.State{
		Bad:   chain[16].ID(),
		Good:  []object.ID{chain[0].ID()},
		Terms: bisect.Terms{Bad: "new", Good: "old"},
	}
	indexOf := make(map[object.ID]int, len(chain))
	for i, c := range chain {
		indexOf[c.ID()] = i
	}
	res, err := bisect.Run(ctx, store, initial, bisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (bisect.TestOutcome, error) {
		if indexOf[cand.ID()] >= 11 {
			return bisect.TestOutcome{Verdict: bisect.VerdictBad}, nil
		}
		return bisect.TestOutcome{Verdict: bisect.VerdictGood}, nil
	}), bisect.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Stopped || res.FinalChoice.Kind != bisect.ChoiceFirstBad || res.FinalChoice.Candidate.ID() != chain[11].ID() {
		t.Fatalf("Run result = %+v, want FirstBad c11", res)
	}
	if len(res.Steps) != 4 {
		t.Fatalf("expected 4 binary-search steps on 16 candidates, got %d", len(res.Steps))
	}
	logText := string(bisect.FormatLog(res.Log))
	if !strings.Contains(logText, "# first 'new' commit: ["+chain[11].ID().String()+"]") {
		t.Fatalf("missing custom-term first-bad comment in log:\n%s", logText)
	}

	// 2. VerdictAbort stops cleanly with Stopped=true, retaining completed steps
	//    and Resumable State! Resuming from resAbort.State finishes isolating c11!
	calls := 0
	resAbort, err := bisect.Run(ctx, store, initial, bisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (bisect.TestOutcome, error) {
		calls++
		if calls == 2 {
			return bisect.TestOutcome{Verdict: bisect.VerdictAbort, Diagnostic: "build infra offline"}, nil
		}
		if indexOf[cand.ID()] >= 11 {
			return bisect.TestOutcome{Verdict: bisect.VerdictBad}, nil
		}
		return bisect.TestOutcome{Verdict: bisect.VerdictGood}, nil
	}), bisect.DefaultOptions())
	if err != nil || !resAbort.Stopped || len(resAbort.Steps) != 2 {
		t.Fatalf("abort Run = (%+v, %v)", resAbort, err)
	}
	if resAbort.Steps[1].Outcome.Diagnostic != "build infra offline" {
		t.Fatalf("missing diagnostic on abort step: %+v", resAbort.Steps[1])
	}
	resumed, err := bisect.Run(ctx, store, resAbort.State, bisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (bisect.TestOutcome, error) {
		if indexOf[cand.ID()] >= 11 {
			return bisect.TestOutcome{Verdict: bisect.VerdictBad}, nil
		}
		return bisect.TestOutcome{Verdict: bisect.VerdictGood}, nil
	}), bisect.DefaultOptions())
	if err != nil || resumed.Stopped || resumed.FinalChoice.Kind != bisect.ChoiceFirstBad || resumed.FinalChoice.Candidate.ID() != chain[11].ID() {
		t.Fatalf("resumed Run = (%+v, %v), want FirstBad c11", resumed, err)
	}

	// 3. Operational error and unrecognized verdict return ErrTestFailed while
	//    preserving completed steps.
	boom := errors.New("compiler segfault")
	stepNum := 0
	resErr, err := bisect.Run(ctx, store, initial, bisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (bisect.TestOutcome, error) {
		stepNum++
		if stepNum == 2 {
			return bisect.TestOutcome{}, boom
		}
		return bisect.TestOutcome{Verdict: bisect.VerdictGood}, nil
	}), bisect.DefaultOptions())
	if !errors.Is(err, bisect.ErrTestFailed) || !errors.Is(err, boom) || len(resErr.Steps) != 1 {
		t.Fatalf("operational predicate error = (%+v, %v), want ErrTestFailed + 1 retained step", resErr, err)
	}

	resBadVerdict, err := bisect.Run(ctx, store, initial, bisect.TestPredicateFunc(func(_ context.Context, _ object.Commit) (bisect.TestOutcome, error) {
		return bisect.TestOutcome{Verdict: bisect.Verdict("invalid")}, nil
	}), bisect.DefaultOptions())
	if !errors.Is(err, bisect.ErrTestFailed) || len(resBadVerdict.Steps) != 0 {
		t.Fatalf("unrecognized verdict = (%+v, %v), want ErrTestFailed", resBadVerdict, err)
	}

	// 4. Mid-run cancellation preserves context.Canceled (NOT ErrTestFailed!) and
	//    retains completed steps and state.
	runCtx, runCancel := context.WithCancel(ctx)
	cancelStep := 0
	resCancel, err := bisect.Run(runCtx, store, initial, bisect.TestPredicateFunc(func(cCtx context.Context, _ object.Commit) (bisect.TestOutcome, error) {
		cancelStep++
		if cancelStep == 2 {
			runCancel()
			return bisect.TestOutcome{}, cCtx.Err()
		}
		return bisect.TestOutcome{Verdict: bisect.VerdictGood}, nil
	}), bisect.DefaultOptions())
	if !errors.Is(err, context.Canceled) || errors.Is(err, bisect.ErrTestFailed) || len(resCancel.Steps) != 1 {
		t.Fatalf("mid-run cancel = (%+v, %v), want context.Canceled with 1 retained step", resCancel, err)
	}
}

func TestRunFiniteAndMonotonicCorrectnessRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bisect-run",
		"REQ-bisect-virtual",
		"REQ-bisect-finite",
	)

	rapid.Check(t, func(rt *rapid.T) {
		dag := drawCommitDAG(rt, 2, 20)
		n := len(dag.commits)

		// Pick a defect-introducing root cause idx > 0; every descendant of
		// rootCauseIdx in the DAG has the bug (monotonic predicate!).
		rootCauseIdx := rapid.IntRange(1, n-1).Draw(rt, "rootCauseIdx")
		isBuggy := make(map[object.ID]bool, n)
		var buggyIndices []int
		var cleanIndices []int
		for i := range n {
			if dag.ancestors[i][rootCauseIdx] {
				isBuggy[dag.commits[i].ID()] = true
				buggyIndices = append(buggyIndices, i)
			} else {
				cleanIndices = append(cleanIndices, i)
			}
		}
		badIdx := buggyIndices[len(buggyIndices)-1]
		goodIdx := cleanIndices[rapid.IntRange(0, len(cleanIndices)-1).Draw(rt, "goodIdx")]

		allowSkips := rapid.Bool().Draw(rt, "allowSkips")
		skipSet := make(map[object.ID]bool)
		if allowSkips {
			for i := range n {
				if i != badIdx && i != goodIdx && rapid.IntRange(0, 4).Draw(rt, "skipNode") == 0 {
					skipSet[dag.commits[i].ID()] = true
				}
			}
		}

		seenCandidates := make(map[object.ID]bool)
		res, err := bisect.Run(
			context.Background(),
			dag.store,
			bisect.State{
				Bad:  dag.commits[badIdx].ID(),
				Good: []object.ID{dag.commits[goodIdx].ID()},
			},
			bisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (bisect.TestOutcome, error) {
				if seenCandidates[cand.ID()] {
					rt.Fatalf("Run evaluated candidate %s more than once!", cand.ID())
				}
				seenCandidates[cand.ID()] = true
				if skipSet[cand.ID()] {
					return bisect.TestOutcome{Verdict: bisect.VerdictSkip}, nil
				}
				if isBuggy[cand.ID()] {
					return bisect.TestOutcome{Verdict: bisect.VerdictBad}, nil
				}
				return bisect.TestOutcome{Verdict: bisect.VerdictGood}, nil
			}),
			bisect.DefaultOptions(),
		)
		if err != nil {
			rt.Fatalf("Run error: %v", err)
		}
		if len(res.Steps) > n {
			rt.Fatalf("Run took %d steps > %d total commits", len(res.Steps), n)
		}

		if !allowSkips {
			// With zero skips and a monotonic DAG predicate where Good is clean and
			// Bad is buggy, Run MUST isolate rootCauseIdx (or a bad merge base if
			// goodIdx happened to be a descendant of a buggy commit, which is
			// impossible since goodIdx was chosen from cleanIndices!).
			if res.FinalChoice.Kind != bisect.ChoiceFirstBad {
				rt.Fatalf("expected ChoiceFirstBad without skips, got %+v", res.FinalChoice)
			}
			foundID := res.FinalChoice.Candidate.ID()
			if !isBuggy[foundID] {
				rt.Fatalf("ChoiceFirstBad %s is not buggy!", foundID)
			}
			// Every stored parent of foundID must be non-buggy!
			parents, pErr := res.FinalChoice.Candidate.Parents(context.Background())
			if pErr != nil {
				rt.Fatal(pErr)
			}
			for _, p := range parents {
				if isBuggy[p.ID()] {
					rt.Fatalf("ChoiceFirstBad %s has buggy parent %s!", foundID, p.ID())
				}
			}
		} else {
			if res.FinalChoice.Kind != bisect.ChoiceFirstBad && res.FinalChoice.Kind != bisect.ChoiceAmbiguousSkipped {
				rt.Fatalf("unexpected terminal kind with skips: %+v", res.FinalChoice)
			}
		}
	})
}

type noMessageCommit struct {
	object.Commit
	reader object.Reader
}

func (c noMessageCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	parents, err := c.Commit.Parents(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]object.Commit, len(parents))
	for i, p := range parents {
		out[i] = object.BindReader(noMessageCommit{Commit: p, reader: c.reader}, c.reader).(object.Commit)
	}
	return out, nil
}

func (c noMessageCommit) Message(context.Context) (object.Content, error) {
	return nil, object.ErrStorageFailure
}

type noMessageReader struct {
	base object.Reader
}

func (r noMessageReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.base); ok {
		return f.Format()
	}
	return object.SHA1
}

func (r noMessageReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	if cm, ok := obj.(object.Commit); ok {
		return object.BindReader(noMessageCommit{Commit: cm, reader: r}, r), nil
	}
	return obj, nil
}

func TestRunAndClassifyWithoutRecordLogSkipsMessageReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	chain := makeLinearChain(t, store, 5)
	graphOnly := noMessageReader{base: store}

	// DefaultOptions sets RecordLog: true, which reads commit subjects and surfaces Message errors.
	if _, err := bisect.Classify(ctx, graphOnly, bisect.State{}, []bisect.Classification{
		{Verdict: bisect.VerdictGood, CommitID: chain[0].ID()},
		{Verdict: bisect.VerdictBad, CommitID: chain[4].ID()},
	}, bisect.DefaultOptions()); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("Classify with RecordLog=true on noMessageReader = %v, want ErrStorageFailure", err)
	}

	// Zero-value Options (RecordLog: false) executes both Classify and Run without reading commit messages.
	tr, err := bisect.Classify(ctx, graphOnly, bisect.State{}, []bisect.Classification{
		{Verdict: bisect.VerdictGood, CommitID: chain[0].ID()},
		{Verdict: bisect.VerdictBad, CommitID: chain[4].ID()},
	}, bisect.Options{})
	if err != nil {
		t.Fatalf("Classify(RecordLog=false): %v", err)
	}
	if len(tr.Log) != 0 || tr.Choice.Kind != bisect.ChoiceNext {
		t.Fatalf("Classify(RecordLog=false) = (%+v), want empty Log and ChoiceNext", tr)
	}

	buggy := map[object.ID]bool{
		chain[2].ID(): true,
		chain[3].ID(): true,
		chain[4].ID(): true,
	}
	runRes, err := bisect.Run(ctx, graphOnly, bisect.State{
		Good: []object.ID{chain[0].ID()},
		Bad:  chain[4].ID(),
	}, bisect.TestPredicateFunc(func(_ context.Context, cand object.Commit) (bisect.TestOutcome, error) {
		if buggy[cand.ID()] {
			return bisect.TestOutcome{Verdict: bisect.VerdictBad}, nil
		}
		return bisect.TestOutcome{Verdict: bisect.VerdictGood}, nil
	}), bisect.Options{})
	if err != nil {
		t.Fatalf("Run(RecordLog=false): %v", err)
	}
	if len(runRes.Log) != 0 || runRes.FinalChoice.Kind != bisect.ChoiceFirstBad || runRes.FinalChoice.Candidate.ID() != chain[2].ID() {
		t.Fatalf("Run(RecordLog=false) = (%+v), want empty Log and ChoiceFirstBad=%s", runRes, chain[2].ID())
	}
}
