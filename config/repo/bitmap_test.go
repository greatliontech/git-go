package repo_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/regex"
	regexstdlib "github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubBitmapObjReader struct {
	format   object.Format
	objs     map[object.ID]object.Object
	promised map[object.ID]bool
	failures map[object.ID]error
}

func newStubBitmapObjReader(format object.Format, objs ...object.Object) *stubBitmapObjReader {
	r := &stubBitmapObjReader{
		format:   format,
		objs:     make(map[object.ID]object.Object, len(objs)),
		promised: make(map[object.ID]bool),
		failures: make(map[object.ID]error),
	}
	for _, o := range objs {
		r.objs[o.ID()] = object.BindReader(o, r)
	}
	return r
}

func (r *stubBitmapObjReader) Format() object.Format { return r.format }

func (r *stubBitmapObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	if fErr, ok := r.failures[id]; ok {
		return nil, fErr
	}
	if r.promised[id] {
		return nil, &promisor.PromisedError{ID: id, Reason: "promised"}
	}
	obj, ok := r.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, r), nil
}

type rangeOnlyMatcher struct{}

func (rangeOnlyMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{Ranges: true, ConcurrentSafe: true}
}

func (rangeOnlyMatcher) Search(_ context.Context, _ regex.Request) (regex.Match, error) {
	return regex.Match{}, nil
}

func testPOSIXCompiler() regex.Compiler {
	return regexstdlib.NewCompiler(regexstdlib.Options{AllowPOSIXDialects: true})
}

func TestTranslateBitmapReadConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-boundary-traversal",
		"REQ-config-core",
		"REQ-config-typed-options",
	)

	var zero repo.BitmapReadConfig
	if zero.UseBitmaps || zero.BoundaryTraversal {
		t.Fatalf("expected plain scalar zero values, got %+v", zero)
	}
	def := repo.DefaultBitmapReadConfig()
	if !def.UseBitmaps || def.BoundaryTraversal {
		t.Fatalf("unexpected DefaultBitmapReadConfig: %+v", def)
	}

	gotNil, err := repo.TranslateBitmapReadConfig(nil)
	if err != nil || gotNil != def {
		t.Fatalf("TranslateBitmapReadConfig(nil) = (%+v, %v)", gotNil, err)
	}

	for _, tc := range []struct {
		name string
		raw  string
		want repo.BitmapReadConfig
	}{
		{
			name: "default-empty",
			raw:  "[core]\n\tbare = true\n",
			want: repo.BitmapReadConfig{UseBitmaps: true, BoundaryTraversal: false},
		},
		{
			name: "experimental-cascades-to-boundary-traversal",
			raw:  "[feature]\n\texperimental = true\n",
			want: repo.BitmapReadConfig{UseBitmaps: true, BoundaryTraversal: true},
		},
		{
			name: "explicit-boundary-false-overrides-experimental-true",
			raw:  "[feature]\n\texperimental = true\n[pack]\n\tuseBitmapBoundaryTraversal = false\n",
			want: repo.BitmapReadConfig{UseBitmaps: true, BoundaryTraversal: false},
		},
		{
			name: "explicit-boundary-true-without-experimental-and-useBitmaps-false",
			raw:  "[pack]\n\tuseBitmaps = false\n\tuseBitmapBoundaryTraversal = true\n",
			want: repo.BitmapReadConfig{UseBitmaps: false, BoundaryTraversal: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := repo.TranslateBitmapReadConfig(mustParseConfigView(t, config.ScopeLocal, tc.raw))
			if err != nil || got != tc.want {
				t.Fatalf("TranslateBitmapReadConfig = (%+v, %v), want (%+v, nil)", got, err, tc.want)
			}
			rOpts := got.ApplyToReaderOptions(bitmap.DefaultReaderOptions())
			if rOpts.BoundaryTraversal != tc.want.BoundaryTraversal {
				t.Fatalf("ApplyToReaderOptions.BoundaryTraversal = %v, want %v", rOpts.BoundaryTraversal, tc.want.BoundaryTraversal)
			}
		})
	}

	for _, bad := range []string{
		"[pack]\n\tuseBitmaps = invalid-bool\n",
		"[feature]\n\texperimental = invalid-bool\n",
		"[pack]\n\tuseBitmapBoundaryTraversal = invalid-bool\n",
	} {
		if _, err := repo.TranslateBitmapReadConfig(mustParseConfigView(t, config.ScopeLocal, bad)); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateBitmapReadConfig(%q) = %v, want ErrInvalidConfig", bad, err)
		}
	}
}

func TestTranslateBitmapConfigPseudoMergesSectionsAndPreferredTips(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-pseudo-config",
		"REQ-bitmap-preferred-tips",
		"REQ-bitmap-boundary-traversal",
		"REQ-bitmap-sections-config",
		"REQ-config-core",
		"REQ-config-typed-options",
		"REQ-config-expiry",
	)

	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	posixCompiler := testPOSIXCompiler()

	// 1. Nil and non-pseudo-merge views succeed even with zero time and typed-nil CompilerFunc.
	var nilCompilerFunc regex.CompilerFunc
	defCfg, notices, err := repo.TranslateBitmapConfig(nil, time.Time{}, nilCompilerFunc)
	if err != nil || len(notices) != 0 || !defCfg.UseBitmaps || defCfg.BoundaryTraversal ||
		!defCfg.WriteHashCache || defCfg.WriteLookupTable || defCfg.HasWriteBitmaps ||
		len(defCfg.PreferBitmapTips) != 0 || len(defCfg.PseudoMergeGroups) != 0 {
		t.Fatalf("TranslateBitmapConfig(nil) = (%+v, %+v, %v)", defCfg, notices, err)
	}

	// 2. WriteBitmaps synonym ordering (`repack.writeBitmaps` <-> `pack.writeBitmaps`),
	//    HASH_CACHE, LOOKUP_TABLE, PreferBitmapTips, lexicographical group ordering,
	//    '^' pattern anchoring, unit-scaled floats, and out-of-range notice resets.
	fullView := mustParseConfigView(t, config.ScopeLocal, `
[feature]
	experimental = true
[pack]
	writeBitmapHashCache = false
	writeBitmapLookupTable = true
	writeBitmaps = true
	preferBitmapTips = refs/heads/main
	preferBitmapTips = refs/tags/
[repack]
	writeBitmaps = false
[bitmapPseudoMerge]
	decay = ignored-without-subsection
[bitmapPseudoMerge ""]
	decay = ignored-empty-subsection
	pattern = [ignored-empty-subsection
[bitmapPseudoMerge "zeta"]
	pattern = refs/tags/
	decay = -0.25
	sampleRate = 0
	maxMerges = -1
	stableSize = 0
	threshold = now
	stableThreshold = never
[bitmapPseudoMerge "alpha"]
	pattern = ^refs/remotes/([^/]+)/heads/(.*)
	decay = 0.5k
	sampleRate = 0.25
	maxMerges = 0
	stableSize = 16
[bitmapPseudoMerge "emptyPat"]
	pattern =
	sampleRate = 1.5
	stableSize = -10
	threshold = 2.weeks.ago
	stableThreshold = 2.weeks.ago
`)
	got, notices, err := repo.TranslateBitmapConfig(fullView, now, posixCompiler)
	if err != nil {
		t.Fatalf("TranslateBitmapConfig(fullView): %v", err)
	}
	if !got.UseBitmaps || !got.BoundaryTraversal || got.WriteHashCache || !got.WriteLookupTable {
		t.Fatalf("unexpected section/read flags: %+v", got)
	}
	if !got.HasWriteBitmaps || got.WriteBitmaps || got.WriteBitmapsOrigin == nil || got.WriteBitmapsOrigin.Name != "test.cfg" {
		t.Fatalf("expected repack.writeBitmaps=false to override pack.writeBitmaps=true, got %+v", got)
	}
	if !slices.Equal(got.PreferBitmapTips, []string{"refs/heads/main", "refs/tags/"}) {
		t.Fatalf("PreferBitmapTips = %v", got.PreferBitmapTips)
	}
	if len(got.PseudoMergeGroups) != 3 {
		t.Fatalf("len(PseudoMergeGroups) = %d, want 3: %+v", len(got.PseudoMergeGroups), got.PseudoMergeGroups)
	}
	// Sorted lexicographically: "alpha", "emptyPat", "zeta".
	gAlpha := got.PseudoMergeGroups[0]
	defAlpha := bitmap.DefaultPseudoMergeGroup("alpha", "^refs/remotes/([^/]+)/heads/(.*)", now)
	if gAlpha.Name != "alpha" ||
		gAlpha.Pattern != "^refs/remotes/([^/]+)/heads/(.*)" ||
		gAlpha.Decay != 512 ||
		gAlpha.SampleRate != 0.25 ||
		gAlpha.MaxMerges != 0 ||
		gAlpha.StableSize != 16 ||
		gAlpha.UnstableCutoff != defAlpha.UnstableCutoff ||
		gAlpha.StableCutoff != defAlpha.StableCutoff {
		t.Fatalf("unexpected alpha group: %+v (want cutoffs %d / %d)", gAlpha, defAlpha.UnstableCutoff, defAlpha.StableCutoff)
	}
	gEmpty := got.PseudoMergeGroups[1]
	if gEmpty.Name != "emptyPat" || gEmpty.Pattern != "^" || gEmpty.SampleRate != 1.0 || gEmpty.StableSize != 512 ||
		gEmpty.UnstableCutoff != gEmpty.StableCutoff || gEmpty.UnstableCutoff == 0 {
		t.Fatalf("unexpected emptyPat group: %+v", gEmpty)
	}
	gZeta := got.PseudoMergeGroups[2]
	if gZeta.Name != "zeta" ||
		gZeta.Pattern != "^refs/tags/" ||
		gZeta.Decay != 1.0 ||
		gZeta.SampleRate != 1.0 ||
		gZeta.MaxMerges != 64 ||
		gZeta.StableSize != 512 ||
		gZeta.UnstableCutoff != math.MaxInt64 ||
		gZeta.StableCutoff != 0 {
		t.Fatalf("unexpected zeta group: %+v", gZeta)
	}
	if len(notices) != 6 {
		t.Fatalf("len(notices) = %d, want 6: %+v", len(notices), notices)
	}
	for _, n := range notices {
		if n.Origin.Name != "test.cfg" || n.Detail == "" {
			t.Fatalf("incomplete notice provenance: %+v", n)
		}
	}

	// Verify reverse synonym order (`repack.writeBitmaps = false` followed by `pack.writeBitmaps = true`).
	revSynonymView := mustParseConfigView(t, config.ScopeLocal, "[repack]\n\twriteBitmaps = false\n[pack]\n\twriteBitmaps = true\n")
	revSynCfg, _, err := repo.TranslateBitmapConfig(revSynonymView, now, nil)
	if err != nil || !revSynCfg.HasWriteBitmaps || !revSynCfg.WriteBitmaps {
		t.Fatalf("TranslateBitmapConfig(pack.writeBitmaps after repack.writeBitmaps) = (%+v, %v)", revSynCfg, err)
	}

	// Verify ApplyToReaderOptions and ApplyToWriteOptions clone PseudoMergeGroups.
	rOpts := got.ApplyToReaderOptions(bitmap.DefaultReaderOptions())
	if !rOpts.BoundaryTraversal {
		t.Fatal("ApplyToReaderOptions did not set BoundaryTraversal")
	}
	wOpts := got.ApplyToWriteOptions(bitmap.DefaultWriteOptions())
	if wOpts.WriteHashCache || !wOpts.WriteLookupTable || len(wOpts.PseudoMergeGroups) != 3 {
		t.Fatalf("ApplyToWriteOptions = %+v", wOpts)
	}
	wOpts.PseudoMergeGroups[0].Name = "mutated"
	if got.PseudoMergeGroups[0].Name != "alpha" {
		t.Fatal("ApplyToWriteOptions aliased PseudoMergeGroups slice")
	}

	// 3. Missing evaluation instant or missing regex.Compiler when pseudo-merge section is present fails truthfully.
	pmSimple := mustParseConfigView(t, config.ScopeLocal, "[bitmapPseudoMerge \"all\"]\n\tpattern = refs/\n")
	if _, _, err := repo.TranslateBitmapConfig(pmSimple, time.Time{}, posixCompiler); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateBitmapConfig(zero now with pseudo-merge group) = %v, want ErrInvalidConfig", err)
	}
	if _, _, err := repo.TranslateBitmapConfig(pmSimple, now, nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("TranslateBitmapConfig(nil compiler with pseudo-merge pattern) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, _, err := repo.TranslateBitmapConfig(pmSimple, now, nilCompilerFunc); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("TranslateBitmapConfig(typed-nil CompilerFunc with pseudo-merge pattern) = %v, want ErrCapabilityUnavailable", err)
	}

	// 4. Invalid bitmap options: missing pattern, unstable < stable cutoff, invalid POSIX ERE regex.
	for _, tc := range []struct {
		name      string
		raw       string
		wantGroup string
	}{
		{
			name:      "missing-pattern",
			raw:       "[bitmapPseudoMerge \"nopat\"]\n\tdecay = 2\n",
			wantGroup: "nopat",
		},
		{
			name:      "unstable-before-stable",
			raw:       "[bitmapPseudoMerge \"inverted\"]\n\tpattern = refs/tags/\n\tthreshold = 2.months.ago\n\tstableThreshold = 1.week.ago\n",
			wantGroup: "inverted",
		},
		{
			name:      "invalid-ere-pattern",
			raw:       "[bitmapPseudoMerge \"badre\"]\n\tpattern = [unclosed\n",
			wantGroup: "badre",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := repo.TranslateBitmapConfig(mustParseConfigView(t, config.ScopeLocal, tc.raw), now, posixCompiler)
			var bmErr *bitmap.InvalidOptionsError
			if !errors.Is(err, bitmap.ErrInvalidOptions) || !errors.As(err, &bmErr) || bmErr.Group != tc.wantGroup {
				t.Fatalf("TranslateBitmapConfig(%s) = %v (%+v), want InvalidOptionsError(group=%q)", tc.name, err, bmErr, tc.wantGroup)
			}
		})
	}

	// Custom regex.Compiler errors: ErrInvalidPattern wraps in *bitmap.InvalidOptionsError,
	// whereas capability/cost/engine failures propagate unwrapped, and insufficient Matcher
	// capabilities fail with *object.CapabilityUnavailableError.
	invalidPatErr := &regex.InvalidPatternError{Engine: "test", Dialect: regex.DialectERE, Detail: "bad syntax"}
	invalidPatCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, invalidPatErr
	})
	_, _, compErr := repo.TranslateBitmapConfig(pmSimple, now, invalidPatCompiler)
	if !errors.Is(compErr, bitmap.ErrInvalidOptions) || !errors.Is(compErr, invalidPatErr) {
		t.Fatalf("ErrInvalidPattern compiler error = %v, want ErrInvalidOptions wrapping cause", compErr)
	}

	noPOSIXCompiler := regexstdlib.NewCompiler(regexstdlib.Options{AllowPOSIXDialects: false})
	_, _, capCompErr := repo.TranslateBitmapConfig(pmSimple, now, noPOSIXCompiler)
	if !errors.Is(capCompErr, regex.ErrCapabilityUnavailable) || errors.Is(capCompErr, bitmap.ErrInvalidOptions) {
		t.Fatalf("POSIX-disabled compiler error = %v, want unwrapped regex.ErrCapabilityUnavailable", capCompErr)
	}

	costlyErr := &regex.PatternTooCostlyError{Engine: "test", Limit: "nesting"}
	costlyCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, costlyErr
	})
	_, _, gotCostlyErr := repo.TranslateBitmapConfig(pmSimple, now, costlyCompiler)
	if !errors.Is(gotCostlyErr, regex.ErrPatternTooCostly) || errors.Is(gotCostlyErr, bitmap.ErrInvalidOptions) {
		t.Fatalf("PatternTooCostly compiler error = %v, want unwrapped regex.ErrPatternTooCostly", gotCostlyErr)
	}

	boolMatcherCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) { return true, nil }), nil
	})
	if _, _, bErr := repo.TranslateBitmapConfig(pmSimple, now, boolMatcherCompiler); !errors.Is(bErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("boolean-only matcher error = %v, want object.ErrCapabilityUnavailable", bErr)
	}

	rangeOnlyCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return rangeOnlyMatcher{}, nil
	})
	if _, _, rOK := repo.TranslateBitmapConfig(pmSimple, now, rangeOnlyCompiler); rOK != nil {
		t.Fatalf("range-only matcher on captureless pattern = %v, want nil", rOK)
	}
	pmCapture := mustParseConfigView(t, config.ScopeLocal, "[bitmapPseudoMerge \"cap\"]\n\tpattern = refs/remotes/([^/]+)/\n")
	if _, _, rCapErr := repo.TranslateBitmapConfig(pmCapture, now, rangeOnlyCompiler); !errors.Is(rCapErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("range-only matcher on capturing pattern = %v, want object.ErrCapabilityUnavailable", rCapErr)
	}

	// Standalone [bitmapPseudoMerge ""] section is completely ignored.
	emptySubView := mustParseConfigView(t, config.ScopeLocal, "[bitmapPseudoMerge \"\"]\n\tpattern = refs/tags/\n")
	emptySubCfg, emptySubNotices, err := repo.TranslateBitmapConfig(emptySubView, time.Time{}, nil)
	if err != nil || len(emptySubNotices) != 0 || len(emptySubCfg.PseudoMergeGroups) != 0 {
		t.Fatalf("TranslateBitmapConfig(empty subsection) = (%+v, %+v, %v), want 0 groups", emptySubCfg, emptySubNotices, err)
	}

	// 5. Invalid config conversions (floats, ints, dates, valueless strings, booleans) fail with ErrInvalidConfig.
	for _, raw := range []string{
		"[pack]\n\twriteBitmapHashCache = bogus\n",
		"[pack]\n\twriteBitmapLookupTable = bogus\n",
		"[pack]\n\twriteBitmaps = bogus\n[repack]\n\twriteBitmaps = true\n",
		"[pack]\n\tpreferBitmapTips\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tdecay\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tdecay =\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tdecay = NaN\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tdecay = Inf\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tdecay = -Inf\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tdecay = 1_0\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tdecay = k\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tdecay = 1e308g\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tsampleRate = bogus\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tthreshold = not-a-date\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tstableThreshold = not-a-date\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tmaxMerges = bogus\n",
		"[bitmapPseudoMerge \"g\"]\n\tpattern = refs/\n\tstableSize = bogus\n",
	} {
		_, _, err := repo.TranslateBitmapConfig(mustParseConfigView(t, config.ScopeLocal, raw), now, posixCompiler)
		var convErr *config.ConversionError
		if !errors.Is(err, config.ErrInvalidConfig) || !errors.As(err, &convErr) || convErr.Origin.Name != "test.cfg" {
			t.Fatalf("TranslateBitmapConfig(%q) = %v, want ConversionError(test.cfg)", raw, err)
		}
	}

	// 6. ResolvePreferredBitmapCommits and MarkPreferredBitmapCandidates (REQ-bitmap-preferred-tips).
	ctx := context.Background()
	ident := object.Identity{
		Name:  "Tester",
		Email: "tester@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}
	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blob-1\n"))
	e1, _ := object.NewEntry("a.txt", object.ModeRegular, b1)
	tr1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})
	c1, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr1,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c1\n"),
	})
	c2, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr1,
		Parents:   []object.Commit{c1},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c2\n"),
	})
	c3, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tr1,
		Parents:   []object.Commit{c2},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c3\n"),
	})
	tagInner, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c3,
		Name:    "v1.0-inner",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("inner tag\n"),
	})
	tagOuter, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  tagInner,
		Name:    "v1.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("outer tag\n"),
	})
	tagAlias, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c3,
		Name:    "v1.0-alias",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("alias tag\n"),
	})
	tagToBlob, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  b1,
		Name:    "blob-tag",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("tag to blob\n"),
	})
	tagReplBlob, _ := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  b1,
		Name:    "v1.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("replacement tag to blob\n"),
	})

	// Build a 2-tag cycle (cycA -> cycB -> cycA).
	cycPlaceholder, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	rawCycA := fmt.Sprintf("object %s\ntype tag\ntag cycA\n\ncycA\n", cycPlaceholder)
	cycAID, _ := object.HashObject(ctx, object.SHA1, object.KindTag, int64(len(rawCycA)), strings.NewReader(rawCycA))
	rawCycB := fmt.Sprintf("object %s\ntype tag\ntag cycB\n\ncycB\n", cycAID)
	cycBID, _ := object.HashObject(ctx, object.SHA1, object.KindTag, int64(len(rawCycB)), strings.NewReader(rawCycB))
	rawCycAFinal := fmt.Sprintf("object %s\ntype tag\ntag cycA\n\ncycA\n", cycBID)
	cycAFinalID, _ := object.HashObject(ctx, object.SHA1, object.KindTag, int64(len(rawCycAFinal)), strings.NewReader(rawCycAFinal))
	rawCycBFinal := fmt.Sprintf("object %s\ntype tag\ntag cycB\n\ncycB\n", cycAFinalID)
	// Self-referential tag cycle: tag payload cannot reference its own hash, so test a forged cyclic tag payload on stub reader!
	cycTagObj, _ := object.NewLazyObject(cycPlaceholder, object.KindTag, object.NewStringContent(
		fmt.Sprintf("object %s\ntype tag\ntag self\n\nself\n", cycPlaceholder),
	), nil)

	missingID, _ := object.ParseID(object.SHA1, strings.Repeat("d", 40))
	promisedID, _ := object.ParseID(object.SHA1, strings.Repeat("e", 40))
	corruptID, _ := object.ParseID(object.SHA1, strings.Repeat("f", 40))
	sha256ID, _ := object.ParseID(object.SHA256, strings.Repeat("9", 64))
	nullID, _ := object.SHA1.NullID()
	_ = cycBID
	_ = rawCycBFinal

	objReader := newStubBitmapObjReader(
		object.SHA1,
		b1, tr1, c1, c2, c3, tagInner, tagOuter, tagAlias, tagToBlob, tagReplBlob, cycTagObj,
	)
	objReader.promised[promisedID] = true
	objReader.failures[corruptID] = &object.CorruptError{ID: corruptID, Detail: "corrupt object"}

	fetchedCalled := false
	promDecorated := promisor.NewReader(objReader, promisor.FetcherFunc(func(_ context.Context, _ ...object.ID) error {
		fetchedCalled = true
		return errors.New("unexpected promisor fetch during preferred-tip peeling")
	}))
	replMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: tagOuter.ID(),
		TargetID:   tagReplBlob.ID(),
	})
	if err != nil {
		t.Fatalf("replace.NewMap: %v", err)
	}
	replDecorated, err := replace.NewReader(promDecorated, replMap)
	if err != nil {
		t.Fatalf("replace.NewReader: %v", err)
	}

	refs := []bitmap.ReferenceTip{
		{Name: "refs/heads/main", TargetID: c1.ID()},
		{Name: "refs/heads/main-dup", TargetID: c1.ID()},
		{Name: "refs/heads/feature", TargetID: c2.ID()},
		{Name: "refs/tags/v1.0", TargetID: tagOuter.ID()},
		{Name: "refs/tags/v1.0-alias", TargetID: tagAlias.ID()},
		{Name: "refs/tags/blob-tag", TargetID: tagToBlob.ID()},
		{Name: "refs/tags/direct-blob", TargetID: b1.ID()},
		{Name: "refs/tags/direct-tree", TargetID: tr1.ID()},
		{Name: "refs/tags/missing", TargetID: missingID},
		{Name: "refs/tags/promised", TargetID: promisedID},
		{Name: "refs/tags/cyclic", TargetID: cycPlaceholder},
		{Name: "refs/tags/null", TargetID: nullID},
		{Name: "refs/tags/unset", TargetID: object.ID{}},
	}

	// Nil ctx panics; nil objs returns ErrCapabilityUnavailable; cancelled ctx returns context.Canceled.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in ResolvePreferredBitmapCommits")
			}
		}()
		_, _ = repo.ResolvePreferredBitmapCommits(nil, objReader, refs, []string{"refs/"}) //nolint:staticcheck // intentional nil-context panic check
	}()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in MarkPreferredBitmapCandidates")
			}
		}()
		_, _ = repo.MarkPreferredBitmapCandidates(nil, objReader, nil, refs, []string{"refs/"}) //nolint:staticcheck // intentional nil-context panic check
	}()
	if _, err := repo.ResolvePreferredBitmapCommits(ctx, nil, refs, []string{"refs/"}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ResolvePreferredBitmapCommits(nil objs) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := repo.MarkPreferredBitmapCandidates(ctx, nil, nil, refs, []string{"refs/"}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("MarkPreferredBitmapCandidates(nil objs) = %v, want ErrCapabilityUnavailable", err)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := repo.ResolvePreferredBitmapCommits(cancelledCtx, objReader, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolvePreferredBitmapCommits(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := repo.MarkPreferredBitmapCandidates(cancelledCtx, objReader, nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("MarkPreferredBitmapCandidates(cancelled) = %v, want context.Canceled", err)
	}

	if gotNilPref, err := repo.ResolvePreferredBitmapCommits(ctx, objReader, refs, nil); err != nil || gotNilPref != nil {
		t.Fatalf("ResolvePreferredBitmapCommits(nil prefixes) = (%v, %v), want (nil, nil)", gotNilPref, err)
	}
	if gotEmptyRefs, err := repo.ResolvePreferredBitmapCommits(ctx, objReader, nil, []string{"refs/"}); err != nil || gotEmptyRefs != nil {
		t.Fatalf("ResolvePreferredBitmapCommits(nil refs) = (%v, %v), want (nil, nil)", gotEmptyRefs, err)
	}

	prefIDs, err := repo.ResolvePreferredBitmapCommits(ctx, replDecorated, refs, []string{"refs/heads/main", "refs/tags/"})
	if err != nil {
		t.Fatalf("ResolvePreferredBitmapCommits: %v", err)
	}
	if fetchedCalled {
		t.Fatal("ResolvePreferredBitmapCommits triggered on-demand promisor Fetcher")
	}
	if !slices.Equal(prefIDs, []object.ID{c1.ID(), c3.ID()}) {
		t.Fatalf("ResolvePreferredBitmapCommits = %v, want [%s, %s]", prefIDs, c1.ID(), c3.ID())
	}

	// Wrong-format and corrupt object errors propagate truthfully.
	if _, err := repo.ResolvePreferredBitmapCommits(ctx, objReader, []bitmap.ReferenceTip{
		{Name: "refs/tags/wrong-fmt", TargetID: sha256ID},
	}, []string{"refs/"}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ResolvePreferredBitmapCommits(wrong format) = %v, want ErrFormatMismatch", err)
	}
	if _, err := repo.ResolvePreferredBitmapCommits(ctx, objReader, []bitmap.ReferenceTip{
		{Name: "refs/tags/corrupt", TargetID: corruptID},
	}, []string{"refs/"}); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ResolvePreferredBitmapCommits(corrupt) = %v, want ErrCorrupt", err)
	}

	origCandidates := []bitmap.CommitCandidate{
		{ID: c1.ID(), CommitterTime: 100},
		{ID: c2.ID(), CommitterTime: 200, Preferred: true},
		{ID: c3.ID(), CommitterTime: 300},
	}
	if gotNilCand, err := repo.MarkPreferredBitmapCandidates(ctx, replDecorated, nil, refs, []string{"refs/"}); err != nil || gotNilCand != nil {
		t.Fatalf("MarkPreferredBitmapCandidates(nil) = (%v, %v), want (nil, nil)", gotNilCand, err)
	}
	marked, err := repo.MarkPreferredBitmapCandidates(ctx, replDecorated, origCandidates, refs, []string{"refs/heads/main", "refs/tags/"})
	if err != nil {
		t.Fatalf("MarkPreferredBitmapCandidates: %v", err)
	}
	if origCandidates[0].Preferred || origCandidates[2].Preferred {
		t.Fatal("MarkPreferredBitmapCandidates mutated caller slice")
	}
	if !marked[0].Preferred || !marked[1].Preferred || !marked[2].Preferred {
		t.Fatalf("MarkPreferredBitmapCandidates = %+v, want all Preferred=true", marked)
	}
}

func TestRapidTranslateBitmapConfigAndPreferredTips(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-pseudo-config",
		"REQ-bitmap-preferred-tips",
		"REQ-bitmap-boundary-traversal",
		"REQ-bitmap-sections-config",
	)

	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	posixCompiler := testPOSIXCompiler()

	rapid.Check(t, func(rt *rapid.T) {
		useBitmaps := rapid.Bool().Draw(rt, "useBitmaps")
		exp := rapid.Bool().Draw(rt, "exp")
		hasExplicitBT := rapid.Bool().Draw(rt, "hasExplicitBT")
		explicitBT := rapid.Bool().Draw(rt, "explicitBT")
		hashCache := rapid.Bool().Draw(rt, "hashCache")
		lookupTable := rapid.Bool().Draw(rt, "lookupTable")
		decay := rapid.SampledFrom([]string{"0", "1.5", "-2", "1k"}).Draw(rt, "decay")
		sampleRate := rapid.SampledFrom([]string{"0.5", "1", "0", "2"}).Draw(rt, "sampleRate")
		maxMerges := rapid.IntRange(-5, 128).Draw(rt, "maxMerges")
		stableSize := rapid.IntRange(-5, 1024).Draw(rt, "stableSize")

		var sb strings.Builder
		fmt.Fprintf(&sb, "[feature]\n\texperimental = %v\n[pack]\n\tuseBitmaps = %v\n\twriteBitmapHashCache = %v\n\twriteBitmapLookupTable = %v\n",
			exp, useBitmaps, hashCache, lookupTable)
		if hasExplicitBT {
			fmt.Fprintf(&sb, "\tuseBitmapBoundaryTraversal = %v\n", explicitBT)
		}
		fmt.Fprintf(&sb, "[bitmapPseudoMerge \"grp\"]\n\tpattern = refs/tags/\n\tdecay = %s\n\tsampleRate = %s\n\tmaxMerges = %d\n\tstableSize = %d\n",
			decay, sampleRate, maxMerges, stableSize)

		view := mustParseConfigView(t, config.ScopeLocal, sb.String())
		cfg, notices, err := repo.TranslateBitmapConfig(view, now, posixCompiler)
		if err != nil {
			rt.Fatalf("TranslateBitmapConfig: %v", err)
		}

		wantBT := exp
		if hasExplicitBT {
			wantBT = explicitBT
		}
		if cfg.UseBitmaps != useBitmaps || cfg.BoundaryTraversal != wantBT ||
			cfg.WriteHashCache != hashCache || cfg.WriteLookupTable != lookupTable {
			rt.Fatalf("flags mismatch: got %+v", cfg)
		}

		wantNotices := 0
		if decay == "-2" {
			wantNotices++
		}
		if sampleRate == "0" || sampleRate == "2" {
			wantNotices++
		}
		if maxMerges < 0 {
			wantNotices++
		}
		if stableSize <= 0 {
			wantNotices++
		}
		if len(notices) != wantNotices {
			rt.Fatalf("len(notices) = %d, want %d (%+v)", len(notices), wantNotices, notices)
		}
		if err := bitmap.ValidatePseudoMergeGroup(cfg.PseudoMergeGroups[0]); err != nil {
			rt.Fatalf("translated PseudoMergeGroup invalid: %v", err)
		}
	})
}
