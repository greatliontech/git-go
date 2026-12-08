package content_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestContentSearchPickaxeModesAndCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-selection-provider",
		"REQ-tree-compare-selection-adapter",
		"REQ-tree-compare-selection-failure",
		"REQ-tree-compare-selection-capability",
		"REQ-tree-compare-search-inputs",
		"REQ-tree-compare-search-content",
		"REQ-tree-compare-search-occurrences",
		"REQ-tree-compare-search-needle",
		"REQ-tree-compare-search-lines",
		"REQ-tree-compare-search-binary",
		"REQ-tree-compare-search-object",
		"REQ-tree-compare-search-all",
	)
	ctx := context.Background()

	eOld1, _ := makeBlobEntry("a.txt", object.ModeRegular, []byte("needle\nneedle\nkeep\n"))
	eNew1, _ := makeBlobEntry("a.txt", object.ModeRegular, []byte("needle\nkeep\n"))
	eOld2, _ := makeBlobEntry("b.txt", object.ModeRegular, []byte("needle\nother\n"))
	eNew2, _ := makeBlobEntry("b.txt", object.ModeRegular, []byte("needle\nother2\n"))

	diffs := []diff.TreeDifference{
		{
			Path:   "a.txt",
			Old:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: eOld1.TargetID(), Entry: eOld1},
			New:    diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: eNew1.TargetID(), Entry: eNew1},
			Status: diff.StatusModified,
		},
		{
			Path:   "b.txt",
			Old:    diff.Side{Present: true, Path: "b.txt", Mode: object.ModeRegular, ID: eOld2.TargetID(), Entry: eOld2},
			New:    diff.Side{Present: true, Path: "b.txt", Mode: object.ModeRegular, ID: eNew2.TargetID(), Entry: eNew2},
			Status: diff.StatusModified,
		},
	}

	// 1. -S (PickaxeOccurrences) retains only a.txt (count 2 -> 1), dropping b.txt (count 1 -> 1)
	// without requiring a regex compiler for fixed strings (REQ-tree-compare-search-occurrences, REQ-tree-compare-search-needle).
	sRes, err := content.ContentSearch(ctx, diffs, content.ContentSearchOptions{
		Kind:   content.PickaxeOccurrences,
		Needle: "needle",
	})
	if err != nil {
		t.Fatalf("ContentSearch -S fixed failed: %v", err)
	}
	if len(sRes) != 1 || sRes[0].Path != "a.txt" {
		t.Fatalf("expected only a.txt from -S, got %+v", sRes)
	}

	// 2. -S --pickaxe-all retains the entire slice when at least one difference matches
	// (REQ-tree-compare-search-all).
	sAll, err := content.ContentSearch(ctx, diffs, content.ContentSearchOptions{
		Kind:      content.PickaxeOccurrences,
		Needle:    "needle",
		AllOrNone: true,
	})
	if err != nil {
		t.Fatalf("ContentSearch -S --pickaxe-all failed: %v", err)
	}
	if len(sAll) != 2 {
		t.Fatalf("expected both differences retained under AllOrNone, got %+v", sAll)
	}

	// 3. -S --pickaxe-regex with `^needle` tests non-start-of-subject line-anchor semantics across multiple lines
	// (REQ-tree-compare-search-needle).
	regexOpts := content.DefaultContentSearchOptions()
	regexOpts.Kind = content.PickaxeOccurrences
	regexOpts.Needle = "^needle"
	regexOpts.PickaxeRegex = true
	regexOpts.Content.RegexCompiler = newTestRegexCompiler()
	sRegex, err := content.ContentSearch(ctx, diffs, regexOpts)
	if err != nil {
		t.Fatalf("ContentSearch -S --pickaxe-regex failed: %v", err)
	}
	if len(sRegex) != 1 || sRegex[0].Path != "a.txt" {
		t.Fatalf("expected only a.txt from -S --pickaxe-regex ^needle, got %+v", sRegex)
	}

	// 4. Non-ASCII needle with IgnoreCase: true uses BasicRegexQuote + DialectBRE
	// (REQ-tree-compare-search-needle).
	eUTFOld, _ := makeBlobEntry("utf.txt", object.ModeRegular, []byte("café.[x]\n"))
	eUTFNew, _ := makeBlobEntry("utf.txt", object.ModeRegular, []byte("café.[x]\ncafé.[x]\n"))
	utfDiffs := []diff.TreeDifference{
		{
			Path:   "utf.txt",
			Old:    diff.Side{Present: true, Path: "utf.txt", Mode: object.ModeRegular, ID: eUTFOld.TargetID(), Entry: eUTFOld},
			New:    diff.Side{Present: true, Path: "utf.txt", Mode: object.ModeRegular, ID: eUTFNew.TargetID(), Entry: eUTFNew},
			Status: diff.StatusModified,
		},
	}
	utfOpts := content.DefaultContentSearchOptions()
	utfOpts.Kind = content.PickaxeOccurrences
	utfOpts.Needle = "café.[x]"
	utfOpts.IgnoreCase = true
	utfOpts.Content.RegexCompiler = newTestRegexCompiler()
	sUTF, err := content.ContentSearch(ctx, utfDiffs, utfOpts)
	if err != nil {
		t.Fatalf("ContentSearch non-ASCII -S -i failed: %v", err)
	}
	if len(sUTF) != 1 {
		t.Fatalf("expected utf.txt to match non-ASCII -S -i, got %+v", sUTF)
	}

	// 5. Boolean-only regex provider is refused upfront for -S --pickaxe-regex with Capability == "regex_range",
	// whereas boolean-only providers are accepted for -G (PickaxeChangedLines)
	// (REQ-tree-compare-selection-capability, REQ-tree-compare-search-lines).
	baseComp := newTestRegexCompiler()
	boolOnly := regex.CompilerFunc(func(ctx context.Context, pat string, opts regex.CompileOptions) (regex.Matcher, error) {
		m, err := baseComp.Compile(ctx, pat, opts)
		if err != nil {
			return nil, err
		}
		return boolSubjectContextMatcher{inner: m}, nil
	})
	for _, sampleDiffs := range [][]diff.TreeDifference{nil, diffs} {
		opts := content.DefaultContentSearchOptions()
		opts.Kind = content.PickaxeOccurrences
		opts.Needle = "needle"
		opts.PickaxeRegex = true
		opts.Content.RegexCompiler = boolOnly
		_, err = content.ContentSearch(ctx, sampleDiffs, opts)
		var capErr *diff.CapabilityUnavailableError
		if !errors.Is(err, diff.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "regex_range" {
			t.Fatalf("expected ErrCapabilityUnavailable(regex_range) when using boolean-only RegexCompiler for -S (len=%d), got %v", len(sampleDiffs), err)
		}
	}

	// Range-capable provider lacking SubjectContext is refused upfront for -S --pickaxe-regex with Capability == "subject_context".
	noSubjectCtxComp := regex.CompilerFunc(func(ctx context.Context, pat string, opts regex.CompileOptions) (regex.Matcher, error) {
		m, err := baseComp.Compile(ctx, pat, opts)
		if err != nil {
			return nil, err
		}
		return noSubjectContextMatcher{inner: m}, nil
	})
	for _, sampleDiffs := range [][]diff.TreeDifference{nil, diffs} {
		opts := content.DefaultContentSearchOptions()
		opts.Kind = content.PickaxeOccurrences
		opts.Needle = "needle"
		opts.PickaxeRegex = true
		opts.Content.RegexCompiler = noSubjectCtxComp
		_, err = content.ContentSearch(ctx, sampleDiffs, opts)
		var capErr *diff.CapabilityUnavailableError
		if !errors.Is(err, diff.ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "subject_context" {
			t.Fatalf("expected ErrCapabilityUnavailable(subject_context) when matcher lacks SubjectContext for -S (len=%d), got %v", len(sampleDiffs), err)
		}
	}

	// Internal compiler timeout (context.DeadlineExceeded while outer ctx is live) propagates directly instead of wrapping as InvalidPatternError.
	deadlineComp := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, context.DeadlineExceeded
	})
	dlOpts := content.DefaultContentSearchOptions()
	dlOpts.Kind = content.PickaxeOccurrences
	dlOpts.Needle = "needle"
	dlOpts.PickaxeRegex = true
	dlOpts.Content.RegexCompiler = deadlineComp
	_, err = content.ContentSearch(ctx, diffs, dlOpts)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, content.ErrInvalidPattern) {
		t.Fatalf("expected raw context.DeadlineExceeded (not InvalidPatternError) from internal compiler timeout, got %v", err)
	}

	gOpts := content.DefaultContentSearchOptions()
	gOpts.Kind = content.PickaxeChangedLines
	gOpts.Needle = "other2"
	gOpts.Content.RegexCompiler = boolOnly
	gRes, err := content.ContentSearch(ctx, diffs, gOpts)
	if err != nil {
		t.Fatalf("ContentSearch -G with boolean-only RegexCompiler failed: %v", err)
	}
	if len(gRes) != 1 || gRes[0].Path != "b.txt" {
		t.Fatalf("expected only b.txt from -G other2, got %+v", gRes)
	}

	// 6. -G skips binary sides unless ForceText is set, and `-diff` profile skips without calling Source.Size;
	// whereas -S searches binary bytes directly (REQ-tree-compare-search-binary).
	eBinOld, _ := makeBlobEntry("bin.dat", object.ModeRegular, []byte("hdr\x00old_tok\n"))
	eBinNew, _ := makeBlobEntry("bin.dat", object.ModeRegular, []byte("hdr\x00new_tok\n"))
	binDiffs := []diff.TreeDifference{
		{
			Path:   "bin.dat",
			Old:    diff.Side{Present: true, Path: "bin.dat", Mode: object.ModeRegular, ID: eBinOld.TargetID(), Entry: eBinOld},
			New:    diff.Side{Present: true, Path: "bin.dat", Mode: object.ModeRegular, ID: eBinNew.TargetID(), Entry: eBinNew},
			Status: diff.StatusModified,
		},
	}

	gBinOpts := content.DefaultContentSearchOptions()
	gBinOpts.Kind = content.PickaxeChangedLines
	gBinOpts.Needle = "new_tok"
	gBinOpts.Content.RegexCompiler = newTestRegexCompiler()
	gBinSkipped, err := content.ContentSearch(ctx, binDiffs, gBinOpts)
	if err != nil || len(gBinSkipped) != 0 {
		t.Fatalf("expected -G to skip binary pair by default, got (%+v, %v)", gBinSkipped, err)
	}

	// BinaryBinary profile (e.g. `-diff`) skips -G without calling Source.Read.
	readCalled := false
	gAttrOpts := content.DefaultContentSearchOptions()
	gAttrOpts.Kind = content.PickaxeChangedLines
	gAttrOpts.Needle = "needle"
	gAttrOpts.Content.RegexCompiler = newTestRegexCompiler()
	gAttrOpts.Content.Profiles = content.ProfileResolverFunc(func(_ context.Context, path string) (content.PathProfile, error) {
		if path == "a.txt" || path == "b.txt" {
			return content.PathProfile{Binary: diff.BinaryBinary}, nil
		}
		return content.DefaultProfile(), nil
	})
	gAttrOpts.Source = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) {
			return 16, nil
		},
		ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) {
			readCalled = true
			return nil, errors.New("unexpected Read call for BinaryBinary side")
		},
	}
	gAttrBinSkipped, err := content.ContentSearch(ctx, diffs, gAttrOpts)
	if err != nil || len(gAttrBinSkipped) != 0 || readCalled {
		t.Fatalf("expected BinaryBinary profile to skip -G without calling Source.Read, got (%+v, %v, readCalled=%v)", gAttrBinSkipped, err, readCalled)
	}

	// Over-threshold blob (> BinarySizeThreshold) and ModeGitlink submodule diff with FuncContentSource
	// skip ReadFunc cleanly without loading content streams.
	sizeCalls := 0
	overThreshOpts := content.DefaultContentSearchOptions()
	overThreshOpts.Kind = content.PickaxeChangedLines
	overThreshOpts.Needle = "needle"
	overThreshOpts.Content.BinarySizeThreshold = 10
	overThreshOpts.Content.RegexCompiler = newTestRegexCompiler()
	overThreshOpts.Source = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) {
			sizeCalls++
			return 25, nil
		},
		ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) {
			readCalled = true
			return nil, errors.New("unexpected ReadFunc call on over-threshold side")
		},
	}
	subCommit1 := computeObjectID(object.SHA1, object.KindCommit, []byte("sub1"))
	subCommit2 := computeObjectID(object.SHA1, object.KindCommit, []byte("sub2"))
	gitlinkDiff := diff.TreeDifference{
		Path:   "sub",
		Old:    diff.Side{Present: true, Path: "sub", Mode: object.ModeGitlink, ID: subCommit1},
		New:    diff.Side{Present: true, Path: "sub", Mode: object.ModeGitlink, ID: subCommit2},
		Status: diff.StatusModified,
	}
	overThreshRes, err := content.ContentSearch(ctx, []diff.TreeDifference{diffs[0], gitlinkDiff}, overThreshOpts)
	if err != nil || len(overThreshRes) != 0 || sizeCalls == 0 || readCalled {
		t.Fatalf("over-threshold + gitlink -G = (%+v, %v, sizeCalls=%d, readCalled=%v), want ([], nil, >0, false)", overThreshRes, err, sizeCalls, readCalled)
	}

	gForceOpts := content.DefaultContentSearchOptions()
	gForceOpts.Kind = content.PickaxeChangedLines
	gForceOpts.Needle = "new_tok"
	gForceOpts.Content.ForceText = true
	gForceOpts.Content.RegexCompiler = newTestRegexCompiler()
	gBinForced, err := content.ContentSearch(ctx, binDiffs, gForceOpts)
	if err != nil || len(gBinForced) != 1 {
		t.Fatalf("expected -G with ForceText to match binary pair, got (%+v, %v)", gBinForced, err)
	}

	sBinMatched, err := content.ContentSearch(ctx, binDiffs, content.ContentSearchOptions{
		Kind:   content.PickaxeOccurrences,
		Needle: "new_tok",
	})
	if err != nil || len(sBinMatched) != 1 {
		t.Fatalf("expected -S to search binary bytes directly, got (%+v, %v)", sBinMatched, err)
	}

	// 7. Textconv enabled: same-path unmodified pair with equal TextconvIdentity is skipped without invoking Textconv;
	// exact rename with different TextconvIdentity runs Textconv and matches (REQ-tree-compare-search-content).
	tcCalls := 0
	makeTC := func(cmd string) content.PathProfile {
		return content.PathProfile{
			Name:             cmd,
			TextconvIdentity: cmd,
			Textconv: content.TextconvFunc(func(_ context.Context, _ content.TextconvInput) ([]byte, error) {
				tcCalls++
				if cmd == "cmdB" {
					return []byte("converted_hit\n"), nil
				}
				return []byte("converted_miss\n"), nil
			}),
		}
	}
	tcResolver := content.ProfileResolverFunc(func(_ context.Context, path string) (content.PathProfile, error) {
		switch path {
		case "same.bin", "old.bin":
			return makeTC("cmdA"), nil
		case "new.bin":
			return makeTC("cmdB"), nil
		default:
			return content.DefaultProfile(), nil
		}
	})
	sameUnmod := diff.TreeDifference{
		Path:   "same.bin",
		Old:    diff.Side{Present: true, Path: "same.bin", Mode: object.ModeRegular, ID: eBinOld.TargetID(), Entry: eBinOld},
		New:    diff.Side{Present: true, Path: "same.bin", Mode: object.ModeRegular, ID: eBinOld.TargetID(), Entry: eBinOld},
		Status: diff.StatusUnknown,
	}
	exactRenTC := diff.TreeDifference{
		Path:   "new.bin",
		Old:    diff.Side{Present: true, Path: "old.bin", Mode: object.ModeRegular, ID: eBinOld.TargetID(), Entry: eBinOld},
		New:    diff.Side{Present: true, Path: "new.bin", Mode: object.ModeRegular, ID: eBinOld.TargetID(), Entry: eBinOld},
		Status: diff.StatusRenamed,
		Score:  diff.GitScore(diff.MaxGitScore),
	}
	tcSearchOpts := content.DefaultContentSearchOptions()
	tcSearchOpts.Kind = content.PickaxeOccurrences
	tcSearchOpts.Needle = "converted_hit"
	tcSearchOpts.Content.AllowTextconv = true
	tcSearchOpts.Content.Profiles = tcResolver
	tcRes, err := content.ContentSearch(ctx, []diff.TreeDifference{sameUnmod, exactRenTC}, tcSearchOpts)
	if err != nil || len(tcRes) != 1 || tcRes[0].Path != "new.bin" || tcCalls != 2 {
		t.Fatalf("textconv search = (res=%+v, tcCalls=%d, err=%v), want [new.bin] with 2 tcCalls", tcRes, tcCalls, err)
	}

	// 8. --find-object (PickaxeObjects) matches by ID without opening blob streams
	// (REQ-tree-compare-search-object).
	objRes, err := content.ContentSearch(ctx, diffs, content.ContentSearchOptions{
		Kind:    content.PickaxeObjects,
		Objects: []object.ID{eNew2.TargetID()},
	})
	if err != nil {
		t.Fatalf("ContentSearch PickaxeObjects failed: %v", err)
	}
	if len(objRes) != 1 || objRes[0].Path != "b.txt" {
		t.Fatalf("expected only b.txt from PickaxeObjects, got %+v", objRes)
	}

	// 9. Direct DiffPredicate & error propagation (REQ-tree-compare-selection-provider, REQ-tree-compare-selection-failure).
	sentinelErr := errors.New("custom predicate failure")
	_, err = content.ContentSearch(ctx, diffs, content.ContentSearchOptions{
		Predicate: content.DiffPredicateFunc(func(ctx context.Context, d diff.TreeDifference) (bool, error) {
			return false, sentinelErr
		}),
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("expected sentinelErr from custom predicate, got %v", err)
	}

	// 10. Custom BinaryClassifier overrides zero BinarySizeThreshold in -G content search
	// with EntryContentSource (REQ-architecture-substitution).
	customBinRes, err := content.ContentSearch(ctx, diffs, content.ContentSearchOptions{
		Kind:   content.PickaxeChangedLines,
		Needle: "keep",
		Source: diff.EntryContentSource(),
		Content: content.Options{
			Lines:         lines.DefaultOptions(),
			RegexCompiler: newTestRegexCompiler(),
			BinaryClassifier: diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
				return false, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("ContentSearch -G with custom BinaryClassifier failed: %v", err)
	}
	if len(customBinRes) != 0 {
		t.Fatalf("expected 0 changed-line hits for unchanged 'keep', got %+v", customBinRes)
	}
	customHitRes, err := content.ContentSearch(ctx, diffs, content.ContentSearchOptions{
		Kind:   content.PickaxeChangedLines,
		Needle: "other2",
		Source: diff.EntryContentSource(),
		Content: content.Options{
			Lines:         lines.DefaultOptions(),
			RegexCompiler: newTestRegexCompiler(),
			BinaryClassifier: diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
				return false, nil
			}),
		},
	})
	if err != nil || len(customHitRes) != 1 || customHitRes[0].Path != "b.txt" {
		t.Fatalf("expected b.txt hit under custom BinaryClassifier, got (%+v, %v)", customHitRes, err)
	}

	// 11. Composite worktree + reader ContentSource disambiguates old and new sides via SideDirection(ctx).
	oldBlob := newTestBlob(object.SHA1, []byte("alpha\n"))
	baseSrc := diff.ReaderContentSource(newTestObjectReader(object.SHA1, oldBlob))
	mixedDiff := []diff.TreeDifference{{
		Path:   "wt.txt",
		Old:    diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: oldBlob.ID()},
		New:    diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular},
		Status: diff.StatusModified,
	}}
	mixedOpts := content.DefaultContentSearchOptions()
	mixedOpts.Kind = content.PickaxeOccurrences
	mixedOpts.Needle = "beta"
	mixedOpts.WorktreeNewSide = true
	mixedOpts.Source = diff.FuncContentSource{
		SizeFunc: func(sCtx context.Context, s diff.Side) (uint64, error) {
			if isNew, _ := diff.SideDirection(sCtx); isNew {
				return 11, nil
			}
			return baseSrc.Size(sCtx, s)
		},
		ReadFunc: func(sCtx context.Context, s diff.Side) ([]byte, error) {
			if isNew, _ := diff.SideDirection(sCtx); isNew {
				return []byte("alpha\nbeta\n"), nil
			}
			return baseSrc.Read(sCtx, s)
		},
	}
	mixedRes, err := content.ContentSearch(ctx, mixedDiff, mixedOpts)
	if err != nil || len(mixedRes) != 1 || mixedRes[0].Path != "wt.txt" {
		t.Fatalf("composite Source ContentSearch = (%+v, %v), want [wt.txt]", mixedRes, err)
	}

	// 12. ContentSearchOptions.Dialect routes custom/PCRE2 dialects on both -S --pickaxe-regex and -G.
	var seenDialects []regex.Dialect
	perlRouter := regex.NewRouter(map[regex.Dialect]regex.Compiler{
		regex.DialectPerl: regex.CompilerFunc(func(cCtx context.Context, pat string, cOpts regex.CompileOptions) (regex.Matcher, error) {
			seenDialects = append(seenDialects, cOpts.Dialect)
			cOpts.Dialect = regex.DialectERE
			return newTestRegexCompiler().Compile(cCtx, pat, cOpts)
		}),
	}, nil)
	perlSearchS := content.DefaultContentSearchOptions()
	perlSearchS.Kind = content.PickaxeOccurrences
	perlSearchS.PickaxeRegex = true
	perlSearchS.Dialect = regex.DialectPerl
	perlSearchS.Needle = "other[0-9]"
	perlSearchS.Content.RegexCompiler = perlRouter
	perlResS, err := content.ContentSearch(ctx, diffs, perlSearchS)
	if err != nil || len(perlResS) != 1 || perlResS[0].Path != "b.txt" {
		t.Fatalf("ContentSearch(-S, DialectPerl) = (%+v, %v), want [b.txt]", perlResS, err)
	}
	perlSearchG := content.DefaultContentSearchOptions()
	perlSearchG.Kind = content.PickaxeChangedLines
	perlSearchG.Dialect = regex.DialectPerl
	perlSearchG.Needle = "other[0-9]"
	perlSearchG.Content.RegexCompiler = perlRouter
	perlResG, err := content.ContentSearch(ctx, diffs, perlSearchG)
	if err != nil || len(perlResG) != 1 || perlResG[0].Path != "b.txt" {
		t.Fatalf("ContentSearch(-G, DialectPerl) = (%+v, %v), want [b.txt]", perlResG, err)
	}
	if len(seenDialects) != 2 || seenDialects[0] != regex.DialectPerl || seenDialects[1] != regex.DialectPerl {
		t.Fatalf("seenDialects = %v, want [perl perl]", seenDialects)
	}
}

func TestContentSearchOptionValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-search-inputs",
		"REQ-tree-compare-options-first",
	)

	validID := computeObjectID(object.SHA1, object.KindBlob, []byte("x"))

	badOpts := []content.ContentSearchOptions{
		// PickaxeNone with Objects or Needle
		{Kind: content.PickaxeNone, Objects: []object.ID{validID}},
		{Kind: content.PickaxeNone, Needle: "x"},
		// Multiple search kinds (-S + --find-object)
		{Kind: content.PickaxeOccurrences, Needle: "x", Objects: []object.ID{validID}},
		// --pickaxe-regex with -G
		{Kind: content.PickaxeChangedLines, Needle: "x", PickaxeRegex: true},
		// --pickaxe-all with --find-object
		{Kind: content.PickaxeObjects, Objects: []object.ID{validID}, AllOrNone: true},
		// Empty needle for -S
		{Kind: content.PickaxeOccurrences, Needle: ""},
		// Zero object ID for --find-object
		{Kind: content.PickaxeObjects, Objects: []object.ID{{}}},
		// Negative BinarySizeThreshold
		{Content: content.Options{BinarySizeThreshold: -1}},
		// Negative ContextLines
		{Content: content.Options{Lines: lines.Options{ContextLines: -1}}},
	}
	for i, opts := range badOpts {
		if err := content.ValidateContentSearchOptions(opts); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
			t.Fatalf("case %d: expected ErrInvalidComparisonOptions, got %v", i, err)
		}
	}
}

func TestRapidContentSearchOccurrenceProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-search-occurrences",
		"REQ-tree-compare-search-needle",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		needle := rapid.StringMatching(`[a-z]{1,4}`).Draw(rt, "needle")
		oldText := rapid.StringMatching(`[a-z\n]{0,24}`).Draw(rt, "oldText")
		newText := rapid.StringMatching(`[a-z\n]{0,24}`).Draw(rt, "newText")
		ignoreCase := rapid.Bool().Draw(rt, "ignoreCase")
		if ignoreCase {
			newText = strings.ToUpper(newText)
		}

		eOld, _ := makeBlobEntry("f.txt", object.ModeRegular, []byte(oldText))
		eNew, _ := makeBlobEntry("f.txt", object.ModeRegular, []byte(newText))
		d := diff.TreeDifference{
			Path:   "f.txt",
			Old:    diff.Side{Present: true, Path: "f.txt", Mode: object.ModeRegular, ID: eOld.TargetID(), Entry: eOld},
			New:    diff.Side{Present: true, Path: "f.txt", Mode: object.ModeRegular, ID: eNew.TargetID(), Entry: eNew},
			Status: diff.StatusModified,
		}
		if eOld.TargetID() == eNew.TargetID() {
			return
		}

		res, err := content.ContentSearch(ctx, []diff.TreeDifference{d}, content.ContentSearchOptions{
			Kind:       content.PickaxeOccurrences,
			Needle:     needle,
			IgnoreCase: ignoreCase,
		})
		if err != nil {
			rt.Fatalf("ContentSearch: %v", err)
		}

		cmpOld := []byte(oldText)
		cmpNew := []byte(newText)
		cmpNeedle := []byte(needle)
		if ignoreCase {
			cmpOld = bytes.ToLower(cmpOld)
			cmpNew = bytes.ToLower(cmpNew)
			cmpNeedle = bytes.ToLower(cmpNeedle)
		}
		wantKeep := bytes.Count(cmpOld, cmpNeedle) != bytes.Count(cmpNew, cmpNeedle)
		if (len(res) == 1) != wantKeep {
			rt.Fatalf("got len(res)=%d, wantKeep=%v (needle=%q old=%q new=%q)", len(res), wantKeep, needle, oldText, newText)
		}
	})
}

func TestPrecompileContentSearchReusesCompiledMatchers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	baseComp := newTestRegexCompiler()
	compiles := 0
	countingComp := regex.CompilerFunc(func(cCtx context.Context, pat string, opts regex.CompileOptions) (regex.Matcher, error) {
		compiles++
		return baseComp.Compile(cCtx, pat, opts)
	})

	eOld, _ := makeBlobEntry("noeol.txt", object.ModeRegular, []byte("keep\n"))
	eNew, _ := makeBlobEntry("noeol.txt", object.ModeRegular, []byte("keep\ntail"))
	pair := diff.TreeDifference{
		Path:   "noeol.txt",
		Old:    diff.Side{Present: true, Path: "noeol.txt", Mode: object.ModeRegular, ID: eOld.TargetID(), Entry: eOld},
		New:    diff.Side{Present: true, Path: "noeol.txt", Mode: object.ModeRegular, ID: eNew.TargetID(), Entry: eNew},
		Status: diff.StatusModified,
	}

	gOpts := content.DefaultContentSearchOptions()
	gOpts.Kind = content.PickaxeChangedLines
	gOpts.Needle = `^tail$`
	gOpts.Content.RegexCompiler = countingComp

	preG, err := content.PrecompileContentSearch(ctx, gOpts)
	if err != nil {
		t.Fatalf("PrecompileContentSearch(-G): %v", err)
	}
	if compiles != 1 {
		t.Fatalf("expected 1 regex compile during PrecompileContentSearch(-G), got %d", compiles)
	}
	for range 3 {
		pipeOpts := content.DefaultPipelineOptions()
		pipeOpts.Search = preG
		pRes, pErr := content.RunPipeline(ctx, []diff.TreeDifference{pair}, pipeOpts)
		if pErr != nil || len(pRes.Diffs) != 1 {
			t.Fatalf("RunPipeline(preG) = (%+v, %v), want 1 diff", pRes.Diffs, pErr)
		}
	}
	if compiles != 1 {
		t.Fatalf("expected 0 extra regex compiles across 3 RunPipeline calls, got total %d", compiles)
	}

	sOpts := content.DefaultContentSearchOptions()
	sOpts.Kind = content.PickaxeOccurrences
	sOpts.Needle = `t[a]il`
	sOpts.PickaxeRegex = true
	sOpts.Content.RegexCompiler = countingComp

	preS, err := content.PrecompileContentSearch(ctx, sOpts)
	if err != nil {
		t.Fatalf("PrecompileContentSearch(-S --pickaxe-regex): %v", err)
	}
	if compiles != 2 {
		t.Fatalf("expected 1 regex compile during PrecompileContentSearch(-S), got total %d", compiles)
	}
	for range 3 {
		res, sErr := content.ContentSearch(ctx, []diff.TreeDifference{pair}, preS)
		if sErr != nil || len(res) != 1 {
			t.Fatalf("ContentSearch(preS) = (%+v, %v), want 1 diff", res, sErr)
		}
	}
	if compiles != 2 {
		t.Fatalf("expected 0 extra regex compiles across 3 ContentSearch calls, got total %d", compiles)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := content.PrecompileContentSearch(canceledCtx, gOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("PrecompileContentSearch(canceledCtx, validOpts) = %v, want context.Canceled", err)
	}
	badOpts := gOpts
	badOpts.Content.RegexCompiler = nil
	if _, err := content.PrecompileContentSearch(canceledCtx, badOpts); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("PrecompileContentSearch(canceledCtx, missing RegexCompiler) = %v, want diff.ErrCapabilityUnavailable ahead of context.Canceled", err)
	}
}

func TestBasicRegexQuotePOSIXBREProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-tree-compare-search-needle")
	ctx := context.Background()
	comp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	// Literal "^*abc" must match only strings containing literal "^*abc".
	patCaretStar, err := comp.Compile(ctx, quote.BasicRegexQuote("^*abc"), regex.CompileOptions{
		Dialect: regex.DialectBRE,
	})
	if err != nil {
		t.Fatalf("Compile(BasicRegexQuote(^*abc)): %v", err)
	}
	for _, wantMatch := range []string{"^*abc", "prefix^*abc", "x^*abcy"} {
		mRes, mErr := patCaretStar.Search(ctx, regex.NewRequest(wantMatch))
		if mErr != nil || !mRes.Matched {
			t.Fatalf("Search(%q) for literal ^*abc = (%+v, %v), want Matched=true", wantMatch, mRes, mErr)
		}
	}
	for _, noMatch := range []string{"abc", "^abc", "^^abc", "xyz"} {
		if mRes, mErr := patCaretStar.Search(ctx, regex.NewRequest(noMatch)); mErr != nil || mRes.Matched {
			t.Fatalf("Search(%q) for literal ^*abc = (%+v, %v), want Matched=false", noMatch, mRes, mErr)
		}
	}

	alphabet := []rune("ab01^$*[].\\(){}+?|-_ ")
	genStr := rapid.Custom(func(rt *rapid.T) string {
		n := rapid.IntRange(1, 12).Draw(rt, "len")
		var sb strings.Builder
		sb.Grow(n)
		for range n {
			sb.WriteRune(rapid.SampledFrom(alphabet).Draw(rt, "ch"))
		}
		return sb.String()
	})

	rapid.Check(t, func(rt *rapid.T) {
		needle := genStr.Draw(rt, "needle")
		quoted := quote.BasicRegexQuote(needle)
		m, cErr := comp.Compile(ctx, quoted, regex.CompileOptions{
			Dialect: regex.DialectBRE,
		})
		if cErr != nil {
			rt.Fatalf("Compile(BasicRegexQuote(%q) -> %q) failed: %v", needle, quoted, cErr)
		}
		// Self-match and embedded match must hold for every needle.
		haySelf := "pre" + needle + "post"
		if mRes, mErr := m.Search(ctx, regex.NewRequest(haySelf)); mErr != nil || !mRes.Matched {
			rt.Fatalf("Search(%q) for literal needle %q (quoted %q) = (%+v, %v), want Matched=true", haySelf, needle, quoted, mRes, mErr)
		}
		other := genStr.Draw(rt, "other")
		want := strings.Contains(other, needle)
		got, mErr := m.Search(ctx, regex.NewRequest(other))
		if mErr != nil || got.Matched != want {
			rt.Fatalf("Search(%q) for literal needle %q (quoted %q) = (%+v, %v), want Matched=%v", other, needle, quoted, got, mErr, want)
		}
	})
}
