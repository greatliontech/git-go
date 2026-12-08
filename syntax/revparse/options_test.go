package revparse_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type readerOnlyReflogs struct {
	entries map[reference.Name][]reflog.Entry
}

func (r readerOnlyReflogs) History(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
	list, ok := r.entries[name]
	if !ok {
		return nil, &reference.NotExistError{Name: name}
	}
	return list, nil
}

func TestDependencyBitmaskAndDefaults(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-allowlist",
		"REQ-revision-dependency",
		"REQ-revision-date-context",
	)

	if revparse.Dependency(0).String() != "none" {
		t.Fatalf("Dependency(0).String() = %q, want \"none\"", revparse.Dependency(0).String())
	}
	if revparse.DepAll.String() != "all" {
		t.Fatalf("DepAll.String() = %q, want \"all\"", revparse.DepAll.String())
	}
	combo := revparse.DepObjects | revparse.DepReferences | revparse.DepDateParser
	if got := combo.String(); got != "objects|references|date-parser" {
		t.Fatalf("combo.String() = %q", got)
	}
	if !combo.Has(revparse.DepObjects | revparse.DepReferences) {
		t.Fatal("expected combo.Has(DepObjects|DepReferences)")
	}
	if combo.Has(0) || combo.Has(revparse.DepIndex) {
		t.Fatal("unexpected Has match")
	}
	invalid := revparse.DepAll | (1 << 12)
	if invalid.Valid() || !strings.Contains(invalid.String(), "0x") {
		t.Fatalf("invalid Dependency(%v) not detected", invalid)
	}

	var zeroParse revparse.ParseOptions
	if zeroParse.AllowedForms != 0 {
		t.Fatalf("zero ParseOptions.AllowedForms = %v, want 0", zeroParse.AllowedForms)
	}
	if defParse := revparse.DefaultParseOptions(); defParse.AllowedForms != revision.FormAll {
		t.Fatalf("DefaultParseOptions.AllowedForms = %v, want FormAll", defParse.AllowedForms)
	}

	var zeroRes revparse.ResolveOptions
	if zeroRes.AllowedForms != 0 {
		t.Fatalf("zero ResolveOptions.AllowedForms = %v, want 0", zeroRes.AllowedForms)
	}
	if defRes := revparse.DefaultResolveOptions(); defRes.AllowedForms != revision.FormAll {
		t.Fatalf("DefaultResolveOptions.AllowedForms = %v, want FormAll", defRes.AllowedForms)
	}
}

func TestAdaptersOperationNamesAndHistoryFromReferences(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-operation-names",
		"REQ-revision-date-context",
		"REQ-revision-tracking-input",
		"REQ-revision-tracking-compose",
	)

	// Nil DateParserFunc returns *revision.MissingDependencyError.
	var nilDP revparse.DateParserFunc
	if _, err := nilDP.ParseDate("yesterday"); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("nil DateParserFunc.ParseDate err = %v, want ErrMissingDependency", err)
	}
	dp := revparse.DateParserFunc(func(spec string) (int64, error) {
		if spec == "epoch" {
			return 123456789, nil
		}
		return 0, errors.New("bad date")
	})
	if ts, err := dp.ParseDate("epoch"); err != nil || ts != 123456789 {
		t.Fatalf("dp.ParseDate(\"epoch\") = (%d, %v)", ts, err)
	}

	// OperationName & OperationNames selection precedence.
	if !revparse.OperationFetchHead.Valid() || !revparse.OperationMergeHead.Valid() || revparse.OperationName(0).Valid() || revparse.OperationName(9).Valid() {
		t.Fatal("unexpected OperationName.Valid() behavior")
	}
	if revparse.OperationFetchHead.String() != "FETCH_HEAD" || revparse.OperationMergeHead.String() != "MERGE_HEAD" || !strings.HasPrefix(revparse.OperationName(7).String(), "OperationName(") {
		t.Fatal("unexpected OperationName.String() output")
	}

	var nilOpFn revparse.OperationNameSourceFunc
	if id, ok := nilOpFn.LookupOperationName(revparse.OperationFetchHead); ok || id.IsSet() {
		t.Fatalf("nil OperationNameSourceFunc returned (%v, %v)", id, ok)
	}

	id1 := mustHexID(t, object.SHA1, '1')
	id2 := mustHexID(t, object.SHA1, '2')
	id3 := mustHexID(t, object.SHA1, '3')
	nullID, _ := object.SHA1.NullID()

	// FETCH_HEAD prefers first non-NotForMerge record, falling back to first non-null record if all are NotForMerge.
	ops := revparse.OperationNames{
		FetchHead: []revparse.FetchHeadRecord{
			{ID: nullID, NotForMerge: false},
			{ID: id1, NotForMerge: true},
			{ID: id2, NotForMerge: false},
			{ID: id3, NotForMerge: false},
		},
		MergeHeads: []object.ID{nullID, id3, id1},
	}
	if got, ok := ops.LookupOperationName(revparse.OperationFetchHead); !ok || got != id2 {
		t.Fatalf("FETCH_HEAD = (%v, %v), want (%v, true)", got, ok, id2)
	}
	if got, ok := ops.LookupOperationName(revparse.OperationMergeHead); !ok || got != id3 {
		t.Fatalf("MERGE_HEAD = (%v, %v), want (%v, true)", got, ok, id3)
	}

	onlyNotForMerge := revparse.OperationNames{
		FetchHead: []revparse.FetchHeadRecord{
			{ID: id1, NotForMerge: true},
			{ID: id2, NotForMerge: true},
		},
	}
	if got, ok := onlyNotForMerge.LookupOperationName(revparse.OperationFetchHead); !ok || got != id1 {
		t.Fatalf("FETCH_HEAD fallback = (%v, %v), want (%v, true)", got, ok, id1)
	}
	if got, ok := (revparse.OperationNames{}).LookupOperationName(revparse.OperationFetchHead); ok || got.IsSet() {
		t.Fatalf("empty OperationNames FETCH_HEAD = (%v, %v)", got, ok)
	}

	// HistoryFromReferences extracts HistorySource only when supported.
	refs := newMemRefStore(object.SHA1)
	if revparse.HistoryFromReferences(refs) == nil {
		t.Fatal("expected HistoryFromReferences(memRefStore) != nil")
	}
	if revparse.HistoryFromReferences(lookupOnlyRefs{base: refs}) != nil {
		t.Fatal("expected HistoryFromReferences(lookupOnlyRefs) == nil")
	}
	if revparse.HistoryFromReferences(nil) != nil {
		t.Fatal("expected HistoryFromReferences(nil) == nil")
	}
	if revparse.HistoryFromReflogs(nil) != nil {
		t.Fatal("expected HistoryFromReflogs(nil) == nil")
	}
	headName := reference.MustNewName("HEAD")
	hs := revparse.HistoryFromReflogs(readerOnlyReflogs{
		entries: map[reference.Name][]reflog.Entry{
			headName: {{Message: "checkout"}},
		},
	})
	if ok, err := hs.HasHistory(context.Background(), headName); err != nil || !ok {
		t.Fatalf("HistoryFromReflogs(HEAD) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := hs.HasHistory(context.Background(), reference.MustNewName("refs/heads/missing")); err != nil || ok {
		t.Fatalf("HistoryFromReflogs(missing) = (%v, %v), want (false, nil)", ok, err)
	}
	if ents, err := hs.History(context.Background(), reference.MustNewName("refs/heads/missing")); err != nil || len(ents) != 0 {
		t.Fatalf("HistoryFromReflogs.History(missing) = (%v, %v), want (nil, nil)", ents, err)
	}
}

type refsOnlyValidatorStub struct{}

func (refsOnlyValidatorStub) ProfileName() string            { return "refs-only-test" }
func (refsOnlyValidatorStub) CompareResolvedOnNoDeref() bool { return true }
func (refsOnlyValidatorStub) IncludeInScan(raw string) bool {
	return strings.HasPrefix(raw, "refs/")
}
func (refsOnlyValidatorStub) IsNonReferenceMetadata(raw string) bool {
	return raw == "MERGE_MSG"
}
func (refsOnlyValidatorStub) AdmitsNonMemberOperands() bool { return true }

func (refsOnlyValidatorStub) Validate(_ context.Context, req reference.ValidationRequest) error {
	checkRefs := func(name string) error {
		if !strings.HasPrefix(name, "refs/") {
			return &reference.InvalidNameError{Name: name, Reason: "only refs/* names admitted"}
		}
		return nil
	}
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory, reference.ValidateOpUpdateOperand:
		return checkRefs(req.OriginalName.String())
	case reference.ValidateOpStoredTarget:
		if err := checkRefs(req.OriginalName.String()); err != nil {
			return err
		}
		return checkRefs(req.StoredTarget)
	case reference.ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() {
			return checkRefs(req.TargetName.String())
		}
	}
	return nil
}

func TestAliasHeadValidatorAndCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjectStore(object.SHA1)
	b1 := mustBlob(t, objs, "v1\n")
	b2 := mustBlob(t, objs, "v2\n")
	t1 := mustTree(t, objs, treeSpec{Name: "f.txt", Mode: object.ModeRegular, Object: b1})
	t2 := mustTree(t, objs, treeSpec{Name: "f.txt", Mode: object.ModeRegular, Object: b2})
	c1 := mustCommit(t, objs, t1, 100, "first\n\ninitial body\n")
	c2 := mustCommit(t, objs, t2, 200, "second\n\nsession-needle-msg\n", c1)

	rawRefs := newMemRefStore(object.SHA1)
	sessionHead := reference.MustNewName("refs/sessions/s1/head")
	mainRef := reference.MustNewName("refs/heads/main")
	rawRefs.setDirect(mainRef.String(), c2.ID())
	rawRefs.setSymbolic(sessionHead.String(), mainRef.String())
	rawRefs.setHistoryNewestFirst(sessionHead.String(), []reflog.Entry{
		{OldID: c1.ID(), NewID: c2.ID(), Committer: testIdent("Tester", 200, 0), Message: "checkout: moving from main to main"},
		{OldID: object.ID{}, NewID: c1.ID(), Committer: testIdent("Tester", 100, 0), Message: "commit: first"},
	})

	// No-op pass-throughs for nil / zero / "HEAD".
	if revparse.AliasHead(nil, sessionHead) != nil {
		t.Fatal("AliasHead(nil, ...) != nil")
	}
	if revparse.AliasHead(rawRefs, reference.Name{}) != rawRefs || revparse.AliasHead(rawRefs, reference.MustNewName("HEAD")) != rawRefs {
		t.Fatal("AliasHead with zero or HEAD did not return base unchanged")
	}
	if revparse.AliasHeadHistory(nil, sessionHead) != nil {
		t.Fatal("AliasHeadHistory(nil, ...) != nil")
	}
	if revparse.AliasHeadHistory(rawRefs, reference.Name{}) != rawRefs || revparse.AliasHeadHistory(rawRefs, reference.MustNewName("HEAD")) != rawRefs {
		t.Fatal("AliasHeadHistory with zero or HEAD did not return base unchanged")
	}
	if revparse.AliasHeadReflogs(nil, sessionHead) != nil {
		t.Fatal("AliasHeadReflogs(nil, ...) != nil")
	}
	if revparse.AliasHeadReflogs(rawRefs, reference.Name{}) != rawRefs || revparse.AliasHeadReflogs(rawRefs, reference.MustNewName("HEAD")) != rawRefs {
		t.Fatal("AliasHeadReflogs with zero or HEAD did not return base unchanged")
	}
	if reference.ValidatorOf(revparse.AliasHead(rawRefs, sessionHead)) != nil {
		t.Fatal("AliasHead over unvalidated reader must report nil Validator()")
	}

	// Reader-only reflogs preserve non-Checker capability reporting while aliasing "HEAD".
	roLogs := readerOnlyReflogs{
		entries: map[reference.Name][]reflog.Entry{
			sessionHead: {{OldID: c1.ID(), NewID: c2.ID(), Message: "session"}},
		},
	}
	aliasedRO := revparse.AliasHeadReflogs(roLogs, sessionHead)
	if _, hasChk := reference.UnwrapAs[reflog.Checker](aliasedRO); hasChk {
		t.Fatal("AliasHeadReflogs over reader-only reflogs must not fabricate reflog.Checker")
	}
	if ents, err := aliasedRO.History(ctx, reference.MustNewName("HEAD")); err != nil || len(ents) != 1 || ents[0].NewID != c2.ID() {
		t.Fatalf("AliasHeadReflogs(HEAD) = (%+v, %v), want c2", ents, err)
	}

	// Wrap rawRefs with a validator admitting ONLY "refs/*" (rejecting root "HEAD"
	// across Lookup, History, and StoredTarget with ErrInvalidName).
	validatedRefs := reference.WrapValidator(rawRefs, refsOnlyValidatorStub{})
	aliased := revparse.AliasHead(validatedRefs, sessionHead)

	v := reference.ValidatorOf(aliased)
	if v == nil {
		t.Fatal("expected non-nil Validator() on AliasHead over WrapValidator store")
	}
	if pr, ok := v.(reference.ValidationProfileReporter); !ok || pr.ProfileName() != "refs-only-test" {
		t.Fatalf("ProfileName = (%v, %v)", pr, ok)
	}
	if nr, ok := v.(reference.NoDerefResolvedExpectationer); !ok || !nr.CompareResolvedOnNoDeref() {
		t.Fatalf("CompareResolvedOnNoDeref = (%v, %v)", nr, ok)
	}
	if !reference.IncludeInScan(v, "refs/heads/main") || reference.IncludeInScan(v, "HEAD") {
		t.Fatal("IncludeInScan delegation mismatch")
	}
	if !reference.IsNonReferenceMetadata(v, "MERGE_MSG") || reference.IsNonReferenceMetadata(v, "refs/heads/main") {
		t.Fatal("IsNonReferenceMetadata delegation mismatch")
	}
	if !reference.AdmitsNonMemberOperands(v) {
		t.Fatal("AdmitsNonMemberOperands delegation mismatch")
	}

	opts := revparse.DefaultResolveOptions()
	opts.History = revparse.HistoryFromReferences(aliased)
	opts.RegexCompiler = testERECompiler()
	if opts.History == nil {
		t.Fatal("HistoryFromReferences(aliased) == nil")
	}

	for _, tc := range []struct {
		expr string
		want object.ID
	}{
		{"HEAD", c2.ID()},
		{"@", c2.ID()},
		{"HEAD~1", c1.ID()},
		{":/session-needle-msg", c2.ID()},
		{"HEAD@{0}", c2.ID()},
		{"HEAD@{1}", c1.ID()},
		{"@{-1}", c2.ID()},
	} {
		res, err := revparse.Resolve(ctx, objs, aliased, object.SHA1, tc.expr, opts)
		if err != nil {
			t.Fatalf("Resolve(%q) under refs/*-only validator failed: %v", tc.expr, err)
		}
		if res.IsRange || res.Object.ID != tc.want {
			t.Fatalf("Resolve(%q) = %+v, want %s", tc.expr, res, tc.want)
		}
	}

	// reference.UnwrapAs[reference.Source] preserves HEAD aliasing while mutating/concrete unwraps are blocked.
	srcCap, hasSrc := reference.UnwrapAs[reference.Source](aliased)
	if !hasSrc {
		t.Fatal("expected reference.UnwrapAs[reference.Source](aliased) to succeed")
	}
	headVal, err := srcCap.Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != mainRef.String() {
		t.Fatalf("aliased Source.Lookup(HEAD) = (%+v, %v), want symbolic %s", headVal, err, mainRef)
	}
	if _, hasMut := reference.UnwrapAs[reference.Store](aliased); hasMut {
		t.Fatal("AliasHead must not unwrap mutating reference.Store")
	}
	if _, hasMut := reference.UnwrapAs[reference.Updater](aliased); hasMut {
		t.Fatal("AliasHead must not unwrap mutating reference.Updater")
	}
	if _, hasRV := reference.UnwrapAs[reference.RawViewProvider](aliased); hasRV {
		t.Fatal("AliasHead must not unwrap RawViewProvider")
	}
	if _, hasVB := reference.UnwrapAs[reference.ValidatorBindable](aliased); hasVB {
		t.Fatal("AliasHead must not unwrap ValidatorBindable")
	}
	rawAliasedSrc := reference.RawSource(srcCap)
	rawHeadVal, err := rawAliasedSrc.Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !rawHeadVal.IsSymbolic() || rawHeadVal.Target().String() != mainRef.String() {
		t.Fatalf("RawSource(aliased Source).Lookup(HEAD) = (%+v, %v), want aliased symbolic %s", rawHeadVal, err, mainRef)
	}

	// AliasHeadHistory and AliasHeadReflogs preserve read-only optional capabilities (e.g. reflog.Lister, reference.Formatter)
	// and wrap Validator() with HEAD aliasing.
	aliasedValidatedHist := revparse.AliasHeadHistory(revparse.HistoryFromReferences(validatedRefs), sessionHead)
	if hv := reference.ValidatorOf(aliasedValidatedHist); hv == nil {
		t.Fatal("expected non-nil aliased Validator() on AliasHeadHistory over validated refs")
	} else if vErr := reference.ValidateName(ctx, reference.ValidateOpHistory, reference.MustNewName("HEAD"), hv); vErr != nil {
		t.Fatalf("ValidatorOf(AliasHeadHistory) rejected HEAD instead of aliasing to %s: %v", sessionHead, vErr)
	}
	aliasedHist := revparse.AliasHeadHistory(rawRefs, sessionHead)
	if _, hasLister := reference.UnwrapAs[reflog.Lister](aliasedHist); !hasLister {
		t.Fatal("AliasHeadHistory stripped reflog.Lister capability")
	}
	if _, hasFmt := reference.UnwrapAs[reference.Formatter](aliasedHist); !hasFmt {
		t.Fatal("AliasHeadHistory stripped reference.Formatter capability")
	}
	if hr, hasHR := reference.UnwrapAs[reflog.HistoryReader](aliasedHist); !hasHR {
		t.Fatal("AliasHeadHistory stripped reflog.HistoryReader capability")
	} else if ents, hErr := hr.History(ctx, reference.MustNewName("HEAD")); hErr != nil || len(ents) == 0 || ents[0].NewID != c2.ID() {
		t.Fatalf("unwrapped HistoryReader.History(HEAD) = (%+v, %v), want sessionHead entries", ents, hErr)
	}
	if _, hasDel := reference.UnwrapAs[reflog.Deleter](aliasedHist); hasDel {
		t.Fatal("AliasHeadHistory must not unwrap mutating reflog.Deleter")
	}
}

func TestDependencyProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		raw := revparse.Dependency(rapid.Uint16Range(0, uint16(revparse.DepAll)).Draw(t, "dep"))
		if !raw.Valid() {
			t.Fatalf("expected %v to be Valid()", raw)
		}
		if raw == 0 {
			if raw.Has(revparse.DepObjects) || raw.String() != "none" {
				t.Fatalf("zero Dependency misbehaved: %q", raw.String())
			}
			return
		}
		if !raw.Has(raw) {
			t.Fatalf("expected %v.Has(%v) == true", raw, raw)
		}
		s := raw.String()
		if s == "" || s == "none" {
			t.Fatalf("non-zero Dependency formatted as %q", s)
		}
	})
}
