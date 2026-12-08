package repo_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestClampDescribeCandidates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-describe-candidates")

	cases := []struct {
		in   int
		want int
	}{
		{-100, 0},
		{-1, 0},
		{0, 0},
		{1, 1},
		{10, 10},
		{28, 28},
		{29, 29},
		{1000, 1000},
	}
	for _, tc := range cases {
		if got := repo.ClampDescribeCandidates(tc.in); got != tc.want {
			t.Fatalf("ClampDescribeCandidates(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.Int().Draw(rt, "n")
		got := repo.ClampDescribeCandidates(n)
		if got < 0 {
			rt.Fatalf("ClampDescribeCandidates(%d) = %d < 0", n, got)
		}
		if n < 0 && got != 0 {
			rt.Fatalf("ClampDescribeCandidates(%d) = %d, want 0", n, got)
		}
		if n >= 0 && got != n {
			rt.Fatalf("ClampDescribeCandidates(%d) = %d, want %d", n, got, n)
		}
	})
}

func TestTranslateDescribeOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-config",
		"REQ-describe-abbreviation",
		"REQ-describe-inputs",
	)

	ctx := context.Background()
	sampleID, err := object.ParseID(object.SHA1, "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	resolver := stubAbbrevPrefixResolver{err: object.ErrNotFound}

	// 1. Nil view returns DefaultOptions with auto Abbreviator and nil origin.
	optsNil, origNil, err := repo.TranslateDescribeOptions(nil, resolver, 0, object.SHA1)
	if err != nil || origNil != nil {
		t.Fatalf("TranslateDescribeOptions(nil) = (%+v, %+v, %v)", optsNil, origNil, err)
	}
	if optsNil.SuppressSuffix || optsNil.MaxCandidates != describe.DefaultMaxCandidates || optsNil.Abbreviator == nil {
		t.Fatalf("TranslateDescribeOptions(nil) unexpected defaults: %+v", optsNil)
	}
	gotNilAbbr, err := optsNil.Abbreviator.AbbreviateID(ctx, sampleID)
	if err != nil || len(gotNilAbbr) != object.DefaultFallbackAbbrevLen {
		t.Fatalf("default Abbreviator = (%q, %v), want len %d", gotNilAbbr, err, object.DefaultFallbackAbbrevLen)
	}

	// 2. describe.abbrev MUST be ignored; only core.abbrev is consulted (REQ-describe-config)!
	viewDescribeIgnored := mustParseConfigView(t, config.ScopeLocal, "[describe]\n\tabbrev = 16\n")
	optsIgnored, origIgnored, err := repo.TranslateDescribeOptions(viewDescribeIgnored, resolver, 0, object.SHA1)
	if err != nil || origIgnored != nil {
		t.Fatalf("TranslateDescribeOptions(describe.abbrev only) = (%+v, %+v, %v)", optsIgnored, origIgnored, err)
	}
	gotIgnoredAbbr, err := optsIgnored.Abbreviator.AbbreviateID(ctx, sampleID)
	if err != nil || len(gotIgnoredAbbr) != object.DefaultFallbackAbbrevLen {
		t.Fatalf("describe.abbrev leaked into abbreviation length: got %q (len %d), want len %d",
			gotIgnoredAbbr, len(gotIgnoredAbbr), object.DefaultFallbackAbbrevLen)
	}

	// 3. core.abbrev = 11 configures Abbreviator to length 11 while ApplyExplicitDescribeAbbrev
	// overrides core.abbrev with explicit > 0 or 0!
	viewCore11 := mustParseConfigView(t, config.ScopeLocal, "[describe]\n\tabbrev = 5\n[core]\n\tabbrev = 11\n")
	opts11, orig11, err := repo.TranslateDescribeOptions(viewCore11, resolver, 0, object.SHA1)
	if err != nil || orig11 == nil || opts11.SuppressSuffix {
		t.Fatalf("TranslateDescribeOptions(core.abbrev=11) = (%+v, %+v, %v)", opts11, orig11, err)
	}
	got11, err := opts11.Abbreviator.AbbreviateID(ctx, sampleID)
	if err != nil || len(got11) != 11 {
		t.Fatalf("core.abbrev=11 AbbreviateID = (%q, %v), want len 11", got11, err)
	}

	// Verify end-to-end precedence in describe.Describe:
	// - Leaving opts11 as translated uses core.abbrev=11.
	// - ApplyExplicitDescribeAbbrev(&optsExplicit6, ..., 6) overrides core.abbrev=11 with length 6.
	// - ApplyExplicitDescribeAbbrev(&optsExplicit0, ..., 0) suppresses suffix on non-exact match.
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ident1 := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1000}}
	c1, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: emptyTree, Author: ident1, Committer: ident1, Message: object.NewStringContent("c1\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ident2 := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 2000}}
	c2, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: emptyTree, Parents: []object.Commit{c1}, Author: ident2, Committer: ident2, Message: object.NewStringContent("c2\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tg, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: c1, Name: "v1.0", Tagger: opt.Of(ident1), Message: object.NewStringContent("v1.0\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	miniObjs := miniDescribeReader{
		format: object.SHA1,
		byID: map[object.ID]object.Object{
			emptyTree.ID(): emptyTree,
			c1.ID():        c1,
			c2.ID():        c2,
			tg.ID():        tg,
		},
	}
	refs := describe.SliceScanner([]reference.Ref{{
		Name:      "refs/tags/v1.0",
		ValidName: reference.MustNewName("refs/tags/v1.0"),
		Value:     reference.MustDirect(tg.ID()),
	}})

	resCfg, err := describe.Describe(ctx, miniObjs, refs, c2, opts11)
	if err != nil || len(resCfg.AbbreviatedID) != 11 {
		t.Fatalf("Describe with core.abbrev=11 = (%+v, %v), want AbbreviatedID len 11", resCfg, err)
	}
	optsExplicit6, err := repo.ApplyExplicitDescribeAbbrev(opts11, resolver, 0, object.SHA1, 6)
	if err != nil {
		t.Fatalf("ApplyExplicitDescribeAbbrev(6): %v", err)
	}
	resExp6, err := describe.Describe(ctx, miniObjs, refs, c2, optsExplicit6)
	if err != nil || len(resExp6.AbbreviatedID) != 6 {
		t.Fatalf("Describe with explicit AbbrevLen=6 = (%+v, %v), want AbbreviatedID len 6", resExp6, err)
	}
	optsExplicit0, err := repo.ApplyExplicitDescribeAbbrev(opts11, resolver, 0, object.SHA1, 0)
	if err != nil {
		t.Fatalf("ApplyExplicitDescribeAbbrev(0): %v", err)
	}
	resExp0, err := describe.Describe(ctx, miniObjs, refs, c2, optsExplicit0)
	if err != nil || resExp0.Identifier != "v1.0" || resExp0.AbbreviatedID != "" {
		t.Fatalf("Describe with explicit AbbrevLen=0 = (%+v, %v), want v1.0 without suffix", resExp0, err)
	}

	// 4. core.abbrev = no produces full-width IDs; invalid core.abbrev fails with ErrInvalidConfig.
	viewNo := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tabbrev = no\n")
	optsNo, _, err := repo.TranslateDescribeOptions(viewNo, resolver, 0, object.SHA256)
	if err != nil {
		t.Fatalf("TranslateDescribeOptions(core.abbrev=no): %v", err)
	}
	sample256, err := object.ParseID(object.SHA256, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	gotFull256, err := optsNo.Abbreviator.AbbreviateID(ctx, sample256)
	if err != nil || len(gotFull256) != object.SHA256HexSize {
		t.Fatalf("core.abbrev=no SHA256 = (%q, %v), want len %d", gotFull256, err, object.SHA256HexSize)
	}

	for _, badCfg := range []string{
		"[core]\n\tabbrev\n",
		"[core]\n\tabbrev = 3\n",
		"[core]\n\tabbrev = 41\n",
		"[core]\n\tabbrev = not-an-int\n",
	} {
		badView := mustParseConfigView(t, config.ScopeLocal, badCfg)
		if _, _, err := repo.TranslateDescribeOptions(badView, resolver, 0, object.SHA1); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateDescribeOptions(%q) = %v, want ErrInvalidConfig", badCfg, err)
		}
	}

	// Property check across valid SHA-1 / SHA-256 core.abbrev lengths.
	rapid.Check(t, func(rt *rapid.T) {
		use256 := rapid.Bool().Draw(rt, "use256")
		format := object.SHA1
		targetID := sampleID
		if use256 {
			format = object.SHA256
			targetID = sample256
		}
		cfgLen := rapid.IntRange(object.MinAbbrevLen, format.HexSize()).Draw(rt, "cfgLen")
		descIgnored := rapid.IntRange(4, 30).Draw(rt, "descIgnored")
		raw := fmt.Sprintf("[describe]\n\tabbrev = %d\n[core]\n\tabbrev = %d\n", descIgnored, cfgLen)
		v := mustParseConfigView(t, config.ScopeLocal, raw)
		opts, orig, err := repo.TranslateDescribeOptions(v, resolver, 0, format)
		if err != nil || orig == nil || opts.SuppressSuffix {
			rt.Fatalf("TranslateDescribeOptions(%q) = (%+v, %+v, %v)", raw, opts, orig, err)
		}
		abbrStr, err := opts.Abbreviator.AbbreviateID(ctx, targetID)
		if err != nil || len(abbrStr) != cfgLen {
			rt.Fatalf("AbbreviateID len = %d (err=%v), want %d", len(abbrStr), err, cfgLen)
		}
	})
}

func TestApplyExplicitDescribeAbbrev(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-abbreviation",
		"REQ-describe-config",
		"REQ-describe-inputs",
	)

	ctx := context.Background()
	sampleID, err := object.ParseID(object.SHA1, "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	resolver := stubAbbrevPrefixResolver{err: object.ErrNotFound}

	// Negative abbrevLen fails with *describe.InvalidOptionsError{Option: "AbbrevLen"}.
	base := describe.DefaultOptions()
	_, err = repo.ApplyExplicitDescribeAbbrev(base, resolver, 0, object.SHA1, -1)
	var invErr *describe.InvalidOptionsError
	if !errors.As(err, &invErr) || invErr.Option != "AbbrevLen" || invErr.Value != "-1" {
		t.Fatalf("ApplyExplicitDescribeAbbrev(-1) = %v, want *describe.InvalidOptionsError{Option:AbbrevLen}", err)
	}

	// Out-of-range positive abbrevLen fails wrapping object.ErrInvalidAbbrevOptions.
	for _, bad := range []int{1, 3, object.SHA1HexSize + 1} {
		_, err := repo.ApplyExplicitDescribeAbbrev(base, resolver, 0, object.SHA1, bad)
		if !errors.Is(err, describe.ErrInvalidOptions) || !errors.Is(err, object.ErrInvalidAbbrevOptions) {
			t.Fatalf("ApplyExplicitDescribeAbbrev(%d) = %v, want describe.ErrInvalidOptions + object.ErrInvalidAbbrevOptions", bad, err)
		}
	}

	// abbrevLen == 0 sets SuppressSuffix = true and clears Abbreviator without mutating base;
	// subsequent > 0 clears SuppressSuffix.
	base.Abbreviator = object.FullIDAbbreviator(object.SHA1)
	opts0, err := repo.ApplyExplicitDescribeAbbrev(base, resolver, 0, object.SHA1, 0)
	if err != nil {
		t.Fatalf("ApplyExplicitDescribeAbbrev(0): %v", err)
	}
	if !opts0.SuppressSuffix || opts0.Abbreviator != nil || base.SuppressSuffix || base.Abbreviator == nil {
		t.Fatalf("after ApplyExplicitDescribeAbbrev(0): opts0=%+v base=%+v", opts0, base)
	}

	// Collision-aware resolver is preserved when abbrevLen > 0.
	ambigResolver := stubAbbrevPrefixResolverFunc(func(_ context.Context, pfx string) (object.ID, error) {
		if len(pfx) < 9 {
			return object.ID{}, &object.AmbiguousPrefixError{Prefix: pfx}
		}
		return sampleID, nil
	})
	opts6, err := repo.ApplyExplicitDescribeAbbrev(opts0, ambigResolver, 1024, object.SHA1, 6)
	if err != nil {
		t.Fatalf("ApplyExplicitDescribeAbbrev(6): %v", err)
	}
	if opts6.SuppressSuffix || opts6.Abbreviator == nil {
		t.Fatalf("after ApplyExplicitDescribeAbbrev(6): %+v", opts6)
	}
	gotCollisionExtended, err := opts6.Abbreviator.AbbreviateID(ctx, sampleID)
	if err != nil || gotCollisionExtended != sampleID.String()[:9] {
		t.Fatalf("collision-extended AbbreviateID = (%q, %v), want %q", gotCollisionExtended, err, sampleID.String()[:9])
	}
}

type stubAbbrevPrefixResolverFunc func(ctx context.Context, hexPrefix string) (object.ID, error)

func (f stubAbbrevPrefixResolverFunc) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return f(ctx, hexPrefix)
}

type miniDescribeReader struct {
	format object.Format
	byID   map[object.ID]object.Object
}

func (m miniDescribeReader) Format() object.Format { return m.format }

func (m miniDescribeReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, m.format, id); err != nil {
		return nil, err
	}
	obj, ok := m.byID[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, m), nil
}
