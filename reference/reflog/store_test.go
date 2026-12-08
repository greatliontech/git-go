package reflog_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
)

type staticPolicyReporter struct {
	policy reflog.HistoryPolicy
}

func (r staticPolicyReporter) HistoryPolicy() reflog.HistoryPolicy { return r.policy }

func TestHistoryModePolicyAndContextMetadata(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-history-policy",
		"REQ-merge-commit-tag-history",
	)
	for _, tc := range []struct {
		mode  reflog.HistoryMode
		valid bool
		str   string
	}{
		{reflog.HistoryDisabled, true, "disabled"},
		{reflog.HistoryIfExists, true, "if-exists"},
		{reflog.HistoryAlways, true, "always"},
		{reflog.HistoryMode(99), false, "unknown"},
	} {
		if tc.mode.Valid() != tc.valid || tc.mode.String() != tc.str {
			t.Fatalf("HistoryMode(%d) = (%v, %q), want (%v, %q)", tc.mode, tc.mode.Valid(), tc.mode.String(), tc.valid, tc.str)
		}
	}

	ctx := context.Background()
	var nilFn reflog.HistoryPolicyFunc
	if ok, err := nilFn.ShouldLog(ctx, reference.MustNewName("refs/heads/main"), true); err != nil || ok {
		t.Fatalf("nil HistoryPolicyFunc = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok := reflog.HistoryPolicyOf(staticPolicyReporter{policy: nilFn}); ok {
		t.Fatalf("HistoryPolicyOf(nil HistoryPolicyFunc) = true, want false")
	}
	activeFn := reflog.HistoryPolicyFunc(func(_ context.Context, n reference.Name, exists bool) (bool, error) {
		return n.String() == "refs/heads/main" && exists, nil
	})
	gotP, ok := reflog.HistoryPolicyOf(staticPolicyReporter{policy: activeFn})
	if !ok {
		t.Fatalf("HistoryPolicyOf(activeFn) = false")
	}
	ok1, err1 := gotP.ShouldLog(ctx, reference.MustNewName("refs/heads/main"), true)
	ok2, err2 := gotP.ShouldLog(ctx, reference.MustNewName("refs/heads/main"), false)
	if err1 != nil || !ok1 || err2 != nil || ok2 {
		t.Fatalf("HistoryPolicyOf(activeFn) ShouldLog = (%v, %v) / (%v, %v)", ok1, err1, ok2, err2)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := gotP.ShouldLog(cancelledCtx, reference.MustNewName("refs/heads/main"), true); err == nil {
		t.Fatalf("expected error on cancelled ctx in HistoryPolicyFunc.ShouldLog")
	}

	if _, _, ok := reflog.LogMetadataFromContext(ctx); ok {
		t.Fatalf("expected empty LogMetadataFromContext")
	}
	if reflog.RecordHistoryFromContext(ctx) {
		t.Fatalf("expected false RecordHistoryFromContext")
	}
	ident := object.Identity{
		Name:  "Test",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	ctx = reflog.WithRecordHistory(reflog.WithLogMetadata(ctx, ident, "commit: msg"))
	gotIdent, gotMsg, ok := reflog.LogMetadataFromContext(ctx)
	if !ok || gotIdent != ident || gotMsg != "commit: msg" || !reflog.RecordHistoryFromContext(ctx) {
		t.Fatalf("context metadata = (%+v, %q, %v, %v)", gotIdent, gotMsg, ok, reflog.RecordHistoryFromContext(ctx))
	}
}

func TestPropertiesOfAndIncludeInHistoryNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	want := reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete, MaxEntryBytes: 1024}
	s := &staticLogPropsStore{props: want}
	got, ok := reflog.PropertiesOf(s)
	if !ok || got != want {
		t.Fatalf("PropertiesOf = (%+v, %v), want (%+v, true)", got, ok, want)
	}
	if _, ok := reflog.PropertiesOf(struct{}{}); ok {
		t.Fatalf("PropertiesOf(empty) = true, want false")
	}
	inc, err := reflog.IncludeInHistoryNames(ctx, reference.MustNewName("refs/heads/main"), nil)
	if err != nil || !inc {
		t.Fatalf("IncludeInHistoryNames = (%v, %v), want (true, nil)", inc, err)
	}
}

func TestHistoryExpectationValueImmutabilityAndMatching(t *testing.T) {
	t.Parallel()
	idA := mustID(t, object.SHA1, 'a')
	idB := mustID(t, object.SHA1, 'b')
	ident := object.Identity{
		Name:  "Tester",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	e1 := reflog.Entry{OldID: idA, NewID: idB, Committer: ident, Message: "one"}
	e2 := reflog.Entry{OldID: idB, NewID: idA, Committer: ident, Message: "two"}

	anyExp := reflog.ExpectAny()
	if anyExp.IsSet() || anyExp.Exists() || anyExp.EntryCount() != 0 || anyExp.Entries() != nil {
		t.Fatalf("ExpectAny() = (%v, %v, %d, %v)", anyExp.IsSet(), anyExp.Exists(), anyExp.EntryCount(), anyExp.Entries())
	}
	if !anyExp.Matches(false, nil) || !anyExp.Matches(true, []reflog.Entry{e1}) {
		t.Fatal("ExpectAny() must match absent and present histories")
	}

	absExp := reflog.ExpectAbsent()
	if !absExp.IsSet() || absExp.Exists() || absExp.EntryCount() != 0 {
		t.Fatalf("ExpectAbsent() = (%v, %v, %d)", absExp.IsSet(), absExp.Exists(), absExp.EntryCount())
	}
	if !absExp.Matches(false, nil) || absExp.Matches(true, nil) {
		t.Fatal("ExpectAbsent() match mismatch")
	}
	if stateAbs := reflog.ExpectState(false, []reflog.Entry{e1}); !stateAbs.IsSet() || stateAbs.Exists() || stateAbs.EntryCount() != 0 {
		t.Fatalf("ExpectState(false, non-empty) must ignore entries: (%v, %v, %d)", stateAbs.IsSet(), stateAbs.Exists(), stateAbs.EntryCount())
	}

	src := []reflog.Entry{e1, e2}
	entExp := reflog.ExpectState(true, src)
	src[0] = e2
	if !entExp.IsSet() || !entExp.Exists() || entExp.EntryCount() != 2 {
		t.Fatalf("ExpectState(true) = (%v, %v, %d)", entExp.IsSet(), entExp.Exists(), entExp.EntryCount())
	}
	got := entExp.Entries()
	if len(got) != 2 || got[0] != e1 || got[1] != e2 {
		t.Fatalf("Entries() mutated via input slice: %+v", got)
	}
	got[0] = e2
	if !entExp.Matches(true, []reflog.Entry{e1, e2}) {
		t.Fatal("Entries() mutation affected stored Expectation")
	}
	if entExp.Matches(false, []reflog.Entry{e1, e2}) || entExp.Matches(true, []reflog.Entry{e1}) {
		t.Fatal("ExpectEntries matched wrong existence or entry list")
	}
}
