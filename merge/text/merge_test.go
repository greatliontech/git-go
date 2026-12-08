package text_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubProgramRefusedError struct {
	program string
}

func (e *stubProgramRefusedError) Error() string          { return "program refused: " + e.program }
func (e *stubProgramRefusedError) IsProgramRefusal() bool { return true }

func TestAnalyzeAndRenderSeparationAndMarkerlessStatus(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-analysis-separation",
		"REQ-merge-content-result",
		"REQ-merge-content-status",
		"REQ-merge-content-settlements",
		"REQ-merge-content-count",
	)

	ctx := context.Background()

	for _, sk := range []text.SettlementKind{
		text.SettlementOurs,
		text.SettlementTheirs,
		text.SettlementEqual,
		text.SettlementResolver,
		text.SettlementBinary,
		text.SettlementDriver,
	} {
		if !sk.Valid() || sk.String() != string(sk) {
			t.Fatalf("SettlementKind(%q) invalid", sk)
		}
	}
	if text.SettlementKind("bogus").Valid() {
		t.Fatalf("SettlementKind(\"bogus\").Valid() = true, want false")
	}

	var nilAnalysis *text.Analysis
	if nilAnalysis.UnresolvedCount() != 0 {
		t.Fatalf("nilAnalysis.UnresolvedCount() = %d, want 0", nilAnalysis.UnresolvedCount())
	}
	if _, err := text.Render(ctx, nil, text.DefaultRenderOptions()); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("Render(nil) err = %v, want ErrInvalidMergeOptions", err)
	}

	presenterCalls := 0
	opts := text.DefaultOptions()
	opts.Presenter = text.PresenterFunc(func(_ context.Context, _ text.PresentRequest) ([]lines.Line, error) {
		presenterCalls++
		return rawLines("CUSTOM_MARKERLESS_LINE\n"), nil
	})

	req := text.Request{
		Base:   []byte("keep\nc1\nmid1\nmid2\nmid3\nmid4\nc2\n"),
		Ours:   []byte("keep\nOURS_1\nmid1\nmid2\nmid3\nmid4\nc2\n"),
		Theirs: []byte("keep\nTHEIRS_1\nmid1\nmid2\nmid3\nmid4\nTHEIRS_2\n"),
		Path:   "sep_render.txt",
	}

	analysis, err := text.Analyze(ctx, opts, req)
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}
	if presenterCalls != 0 {
		t.Fatalf("Analyze invoked Presenter %d times; want 0", presenterCalls)
	}
	if analysis.UnresolvedCount() != 1 {
		t.Fatalf("UnresolvedCount = %d, want 1", analysis.UnresolvedCount())
	}

	// Render with invalid RenderOptions fails with ErrInvalidMergeOptions.
	badR := text.DefaultRenderOptions()
	badR.Style = text.ConflictStyle(99)
	if _, err := text.Render(ctx, analysis, badR); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("Render invalid style err = %v", err)
	}
	badR = text.DefaultRenderOptions()
	badR.MarkerSize = 0
	if _, err := text.Render(ctx, analysis, badR); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("Render zero marker size err = %v", err)
	}
	badR = text.DefaultRenderOptions()
	badR.MaxResultSize = opt.Of[int64](-1)
	if _, err := text.Render(ctx, analysis, badR); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("Render negative MaxResultSize err = %v", err)
	}

	// Render with a markerless custom Presenter MUST NOT make the unresolved conflict clean!
	rOpts := text.DefaultRenderOptions()
	rOpts.Presenter = opts.Presenter
	markerlessRes, err := text.Render(ctx, analysis, rOpts)
	if err != nil {
		t.Fatalf("Render markerless failed: %v", err)
	}
	if presenterCalls != 1 {
		t.Fatalf("Presenter calls = %d, want 1", presenterCalls)
	}
	if markerlessRes.Clean || markerlessRes.ConflictCount != 1 {
		t.Fatalf("markerless Render altered conflict status: clean=%v count=%d", markerlessRes.Clean, markerlessRes.ConflictCount)
	}
	if bytes.Contains(markerlessRes.Content, []byte("<<<<<<<")) {
		t.Fatalf("unexpected markers in custom presenter output: %q", markerlessRes.Content)
	}

	// Rendering the same Analysis in StyleMerge vs StyleDiff3 changes markers without retroactively changing conflict count or input ranges.
	rMerge, err := text.Render(ctx, analysis, text.DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Render StyleMerge: %v", err)
	}
	d3Render := text.DefaultRenderOptions()
	d3Render.Style = text.StyleDiff3
	d3Render.BaseLabel = "base"
	rDiff3, err := text.Render(ctx, analysis, d3Render)
	if err != nil {
		t.Fatalf("Render StyleDiff3: %v", err)
	}
	if rMerge.ConflictCount != rDiff3.ConflictCount ||
		rMerge.Conflicts[0].Base != rDiff3.Conflicts[0].Base ||
		rMerge.Conflicts[0].Ours != rDiff3.Conflicts[0].Ours ||
		rMerge.Conflicts[0].Theirs != rDiff3.Conflicts[0].Theirs {
		t.Fatalf("re-rendering changed conflict provenance: merge=%+v diff3=%+v", rMerge.Conflicts, rDiff3.Conflicts)
	}
	if !bytes.Contains(rDiff3.Content, []byte("||||||| base\n")) {
		t.Fatalf("expected base marker in diff3 render, got:\n%s", rDiff3.Content)
	}

	// Caller-constructed out-of-bounds Analysis or invalid settled Favor returns InvalidSeamAnswerError instead of panicking.
	oobAnalysis := &text.Analysis{
		Path:      "oob.txt",
		OursLines: rawLines("a\n"),
		Regions: []text.AnalyzedRegion{{
			Region: text.Region{Kind: text.RegionOurs, Ours: lines.Range{Start: 0, Count: 5}},
		}},
	}
	if _, err := text.Render(ctx, oobAnalysis, text.DefaultRenderOptions()); !errors.Is(err, text.ErrInvalidSeamAnswer) {
		t.Fatalf("Render OOB err = %v, want ErrInvalidSeamAnswer", err)
	}
	badFavAnalysis := &text.Analysis{
		Path:      "fav.txt",
		OursLines: rawLines("a\n"),
		Regions: []text.AnalyzedRegion{{
			Region:  text.Region{Kind: text.RegionConflict, Ours: lines.Range{Start: 0, Count: 1}},
			Settled: true,
			Lines:   rawLines("a\n"),
			Favor:   text.Favor(99),
		}},
	}
	if _, err := text.Render(ctx, badFavAnalysis, text.DefaultRenderOptions()); !errors.Is(err, text.ErrInvalidSeamAnswer) {
		t.Fatalf("Render invalid settled Favor err = %v, want ErrInvalidSeamAnswer", err)
	}
}

func TestUnchangedScriptShortcutOrder(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-unchanged-script",
		"REQ-merge-content-copy-spelling",
	)

	ctx := context.Background()
	opts := text.DefaultOptions()
	opts.Identity = lines.WhitespaceIdentity(lines.IgnoreSpaceChange)

	// Both base->ours and base->theirs scripts are empty under IgnoreSpaceChange,
	// with distinct bytes: empty base->ours MUST be checked FIRST, returning theirs verbatim —
	// both when RegionPolicy is nil AND when DefaultRegionPolicy() is passed explicitly,
	// AND Analysis.Regions MUST be populated (not nil)!
	for _, explicitPolicy := range []bool{false, true} {
		curOpts := opts
		if explicitPolicy {
			curOpts.RegionPolicy = text.DefaultRegionPolicy()
		}
		req := text.Request{
			Base:   []byte("alpha  1\n"),
			Ours:   []byte("alpha   1\n"),
			Theirs: []byte("alpha\t1\n"),
			Path:   "unchanged_ours.txt",
		}
		analysis, err := text.Analyze(ctx, curOpts, req)
		if err != nil {
			t.Fatalf("Analyze(explicitPolicy=%v) failed: %v", explicitPolicy, err)
		}
		if len(analysis.Regions) != 1 || analysis.Regions[0].Region.Kind != text.RegionUnchanged || !analysis.UnchangedFromTheirs {
			t.Fatalf("Analyze(explicitPolicy=%v) Regions = %+v UnchangedFromTheirs=%v, want 1 RegionUnchanged with UnchangedFromTheirs=true", explicitPolicy, analysis.Regions, analysis.UnchangedFromTheirs)
		}
		// Constructing a fresh Analysis from exported fields alone preserves exact Render behavior.
		reconstructed := &text.Analysis{
			Path:                analysis.Path,
			Inner:               analysis.Inner,
			Depth:               analysis.Depth,
			BaseLines:           analysis.BaseLines,
			OursLines:           analysis.OursLines,
			TheirsLines:         analysis.TheirsLines,
			Regions:             analysis.Regions,
			UnchangedFromTheirs: analysis.UnchangedFromTheirs,
		}
		renderedClone, rErr := text.Render(ctx, reconstructed, text.DefaultRenderOptions())
		if rErr != nil || string(renderedClone.Content) != "alpha\t1\n" {
			t.Fatalf("Render(reconstructed Analysis) = (%q, %v), want \"alpha\\t1\\n\"", renderedClone.Content, rErr)
		}
		resBothEmpty, err := text.Merge(ctx, curOpts, req)
		if err != nil {
			t.Fatalf("Merge(explicitPolicy=%v) failed: %v", explicitPolicy, err)
		}
		if !resBothEmpty.Clean || string(resBothEmpty.Content) != "alpha\t1\n" {
			t.Fatalf("explicitPolicy=%v: got %q, want theirs verbatim \"alpha\\t1\\n\"", explicitPolicy, resBothEmpty.Content)
		}
	}

	// Non-empty base->ours and empty base->theirs returns ours verbatim with populated Analysis.Regions!
	reqTheirsEmpty := text.Request{
		Base:   []byte("alpha  1\nbeta\n"),
		Ours:   []byte("alpha   1\nBETA_CHANGED\n"),
		Theirs: []byte("alpha\t1\nbeta  \n"),
		Path:   "unchanged_theirs.txt",
	}
	anTheirsEmpty, err := text.Analyze(ctx, opts, reqTheirsEmpty)
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}
	if len(anTheirsEmpty.Regions) != 2 || anTheirsEmpty.Regions[0].Region.Kind != text.RegionUnchanged || anTheirsEmpty.Regions[1].Region.Kind != text.RegionOurs {
		t.Fatalf("Analyze(theirs empty) Regions = %+v", anTheirsEmpty.Regions)
	}
	resTheirsEmpty, err := text.Merge(ctx, opts, reqTheirsEmpty)
	if err != nil {
		t.Fatalf("Merge failed: %v", err)
	}
	if !resTheirsEmpty.Clean || string(resTheirsEmpty.Content) != "alpha   1\nBETA_CHANGED\n" {
		t.Fatalf("got %q, want ours verbatim", resTheirsEmpty.Content)
	}
}

func TestBinaryDecisionUnionFallbackAndResultBound(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-binary-decision",
		"REQ-merge-content-binary",
		"REQ-merge-content-union-driver",
		"REQ-merge-content-bound",
	)

	ctx := context.Background()

	// 1. NUL at index 7999 (within initial 8000 bytes) selects binary under ClassifyAuto,
	// whereas NUL at index 8000 stays text!
	nulAt7999 := append(bytes.Repeat([]byte("a"), 7999), 0, '\n')
	nulAt8000 := append(bytes.Repeat([]byte("a"), 8000), 0, '\n')

	resBin7999, err := text.Merge(ctx, text.DefaultOptions(), text.Request{
		Base:   []byte("base\n"),
		Ours:   nulAt7999,
		Theirs: []byte("theirs\n"),
		Path:   "nul7999.bin",
	})
	if err != nil {
		t.Fatalf("nul7999 failed: %v", err)
	}
	if resBin7999.Driver != text.DriverBinary || resBin7999.Clean || !bytes.Equal(resBin7999.Content, nulAt7999) {
		t.Fatalf("nul7999 expected conflicted binary ours, got driver=%q clean=%v", resBin7999.Driver, resBin7999.Clean)
	}

	resTxt8000, err := text.Merge(ctx, text.DefaultOptions(), text.Request{
		Base:   []byte("base\n"),
		Ours:   nulAt8000,
		Theirs: []byte("theirs\n"),
		Path:   "nul8000.txt",
	})
	if err != nil {
		t.Fatalf("nul8000 failed: %v", err)
	}
	if resTxt8000.Driver != text.DriverText || !bytes.Contains(resTxt8000.Content, []byte("<<<<<<<")) {
		t.Fatalf("nul8000 expected text conflict markers, got driver=%q", resTxt8000.Driver)
	}

	// 2. ClassifyText bypasses NUL check, while still respecting MaxInputSize!
	forceTxt := text.DefaultOptions()
	forceTxt.Classification = text.ClassifyText
	resForceTxt, err := text.Merge(ctx, forceTxt, text.Request{
		Base:   []byte("b\x00\n"),
		Ours:   []byte("o\x00\n"),
		Theirs: []byte("t\x00\n"),
		Path:   "force_text.bin",
	})
	if err != nil || resForceTxt.Driver != text.DriverText || !bytes.Contains(resForceTxt.Content, []byte("<<<<<<<")) {
		t.Fatalf("ClassifyText expected text markers, got (%+v, %v)", resForceTxt, err)
	}

	forceTxt.MaxInputSize = opt.Of[int64](2)
	resOverInputBound, err := text.Merge(ctx, forceTxt, text.Request{
		Base:   []byte("b\x00\n"),
		Ours:   []byte("o\x00\n"),
		Theirs: []byte("t\x00\n"),
		Path:   "over_input.bin",
	})
	if err != nil || resOverInputBound.Driver != text.DriverBinary {
		t.Fatalf("ClassifyText over MaxInputSize expected binary fallback, got (%+v, %v)", resOverInputBound, err)
	}

	// 3. Binary favor & inner rules:
	// Outer FavorTheirs -> clean theirs; Inner FavorTheirs -> clean base!
	favTheirs := text.DefaultOptions()
	favTheirs.Classification = text.ClassifyBinary
	favTheirs.Favor = text.FavorTheirs
	resBinTheirs, err := text.Merge(ctx, favTheirs, text.Request{
		Base:   []byte("BASE_BIN"),
		Ours:   []byte("OURS_BIN"),
		Theirs: []byte("THEIRS_BIN"),
		Path:   "f.bin",
	})
	if err != nil || !resBinTheirs.Clean || string(resBinTheirs.Content) != "THEIRS_BIN" {
		t.Fatalf("binary outer FavorTheirs = (%+v, %v)", resBinTheirs, err)
	}
	resBinInner, err := text.Merge(ctx, favTheirs, text.Request{
		Base:   []byte("BASE_BIN"),
		Ours:   []byte("OURS_BIN"),
		Theirs: []byte("THEIRS_BIN"),
		Path:   "f.bin",
		Inner:  true,
		Depth:  1,
	})
	if err != nil || !resBinInner.Clean || string(resBinInner.Content) != "BASE_BIN" {
		t.Fatalf("binary inner = (%+v, %v)", resBinInner, err)
	}

	// 4. Built-in union driver binary fallback uses FavorNone EVEN WHEN opts.Favor == FavorTheirs!
	unionBinOpts := text.DefaultOptions()
	unionBinOpts.Favor = text.FavorTheirs
	unionBinOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("union")})
	resUnionBin, err := text.Merge(ctx, unionBinOpts, text.Request{
		Base:   []byte("B\x00"),
		Ours:   []byte("O\x00"),
		Theirs: []byte("T\x00"),
		Path:   "union_bin.dat",
	})
	if err != nil {
		t.Fatalf("union binary fallback failed: %v", err)
	}
	if resUnionBin.Clean || !resUnionBin.BinaryConflict || resUnionBin.ConflictCount != 1 || string(resUnionBin.Content) != "O\x00" {
		t.Fatalf("union binary fallback must use FavorNone (conflicted ours), got clean=%v binConflict=%v count=%d content=%q",
			resUnionBin.Clean, resUnionBin.BinaryConflict, resUnionBin.ConflictCount, resUnionBin.Content)
	}

	// 5. MaxResultSize bound enforced across text, union (reporting Driver="union" and full observed Size!),
	// huge DefaultPresenter MarkerSize (pre-allocation check without allocating gigabytes!), binary, and custom drivers.
	smallOpts := text.DefaultOptions()
	smallOpts.MaxResultSize = opt.Of[int64](5)
	_, err = text.Merge(ctx, smallOpts, text.Request{
		Base:   []byte("same\n"),
		Ours:   []byte("same\n"),
		Theirs: []byte("longer_than_5_bytes\n"),
		Path:   "too_big.txt",
	})
	var boundErr *text.DriverResultTooLargeError
	if !errors.Is(err, text.ErrDriverResultTooLarge) || !errors.As(err, &boundErr) || boundErr.Bound != 5 || boundErr.Size != 20 || boundErr.Driver != "text" {
		t.Fatalf("expected DriverResultTooLargeError(size=20, bound=5, driver=text), got %+v (%v)", boundErr, err)
	}

	unionBoundOpts := text.DefaultOptions()
	unionBoundOpts.MaxResultSize = opt.Of[int64](5)
	unionBoundOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("union")})
	_, err = text.Merge(ctx, unionBoundOpts, text.Request{
		Base:   []byte("a\n"),
		Ours:   []byte("ours_line\n"),
		Theirs: []byte("theirs_line\n"),
		Path:   "u.txt",
	})
	if !errors.Is(err, text.ErrDriverResultTooLarge) || !errors.As(err, &boundErr) || boundErr.Driver != "union" || boundErr.Size != 22 || boundErr.Bound != 5 {
		t.Fatalf("expected DriverResultTooLargeError(driver=union, size=22, bound=5), got %+v (%v)", boundErr, err)
	}

	hugeMarkerOpts := text.DefaultOptions()
	hugeMarkerOpts.MaxResultSize = opt.Of[int64](4096)
	hugeMarkerOpts.Attributes = text.StaticAttributes(text.PathAttributes{MarkerSize: math.MaxInt32})
	_, err = text.Merge(ctx, hugeMarkerOpts, text.Request{
		Base:   []byte("a\n"),
		Ours:   []byte("b\n"),
		Theirs: []byte("c\n"),
		Path:   "huge_marker.txt",
	})
	if !errors.Is(err, text.ErrDriverResultTooLarge) || !errors.As(err, &boundErr) || boundErr.Size <= int64(math.MaxInt32)*3 {
		t.Fatalf("expected pre-allocation DriverResultTooLargeError on huge MarkerSize, got %+v (%v)", boundErr, err)
	}
}

func TestInnerRecursiveSubstitutionMissingCommandAndSeamErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-context",
		"REQ-merge-content-attribute-error",
		"REQ-merge-content-recursive-driver",
		"REQ-merge-content-command-missing",
		"REQ-merge-content-no-write",
		"REQ-merge-content-live",
		"REQ-merge-content-finite",
		"REQ-merge-content-cancel",
	)

	ctx := context.Background()

	// 1. AttributeResolver error preserved verbatim without fallback!
	attrSentinel := errors.New("attribute rules unavailable for path")
	attrFailOpts := text.DefaultOptions()
	attrFailOpts.Attributes = text.AttributeResolverFunc(func(_ context.Context, path string) (text.PathAttributes, error) {
		if path != "src/x.txt" {
			t.Fatalf("unexpected path %q", path)
		}
		return text.PathAttributes{}, attrSentinel
	})
	if _, err := text.Merge(ctx, attrFailOpts, text.Request{Path: "src/x.txt"}); !errors.Is(err, attrSentinel) {
		t.Fatalf("expected verbatim attribute error, got %v", err)
	}

	// 2. Single-step inner recursive substitution (does NOT chain a second hop!) + MissingCommand checks.
	dset, err := text.DefaultDriverSet(
		// Hop A -> Hop B -> binary: in an inner merge of Hop A, Hop B MUST execute (not binary)!
		text.NamedDriver{
			Name:      "hopA",
			Recursive: opt.Of("hopB"),
			Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
				return text.DriverResult{Content: []byte("OUTER_A\n"), Clean: true}, nil
			}),
		},
		text.NamedDriver{
			Name:      "hopB",
			Recursive: opt.Of("binary"),
			Driver: text.DriverFunc(func(_ context.Context, req text.DriverRequest) (text.DriverResult, error) {
				if !req.Inner || req.Depth != 2 {
					return text.DriverResult{}, errors.New("expected inner depth=2")
				}
				return text.DriverResult{Content: []byte("INNER_B_SINGLE_HOP\n"), Clean: true}, nil
			}),
		},
		// Configured driver lacking command, with Recursive="union":
		// - outer merge -> fails with ErrInvalidMergeOptions!
		// - inner merge -> substitutes "union" and succeeds!
		text.NamedDriver{
			Name:           "no-cmd-outer",
			MissingCommand: true,
			Recursive:      opt.Of("union"),
		},
		// Configured driver shadowing built-in "union" without command:
		text.NamedDriver{
			Name:           "no-cmd-target",
			MissingCommand: true,
		},
	)
	if err != nil {
		t.Fatalf("DefaultDriverSet: %v", err)
	}

	hopOpts := text.DefaultOptions()
	hopOpts.Drivers = dset
	hopOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("hopA")})

	outerRes, err := text.Merge(ctx, hopOpts, text.Request{Path: "h.txt"})
	if err != nil || string(outerRes.Content) != "OUTER_A\n" || outerRes.Driver != "hopA" {
		t.Fatalf("hopA outer = (%+v, %v)", outerRes, err)
	}
	innerRes, err := text.Merge(ctx, hopOpts, text.Request{Path: "h.txt", Inner: true, Depth: 2})
	if err != nil || string(innerRes.Content) != "INNER_B_SINGLE_HOP\n" || innerRes.Driver != "hopB" {
		t.Fatalf("hopA inner single-hop = (%+v, %v)", innerRes, err)
	}

	// MissingCommand refused on outer selection, permitted when inner substitution replaces it with union!
	missOpts := text.DefaultOptions()
	missOpts.Drivers = dset
	missOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("no-cmd-outer")})
	if _, err := text.Merge(ctx, missOpts, text.Request{Path: "m.txt"}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("missing command outer err = %v, want ErrInvalidMergeOptions", err)
	}
	innerSubRes, err := text.Merge(ctx, missOpts, text.Request{
		Base:   []byte("b\n"),
		Ours:   []byte("o\n"),
		Theirs: []byte("t\n"),
		Path:   "m.txt",
		Inner:  true,
		Depth:  1,
	})
	if err != nil || !innerSubRes.Clean || string(innerSubRes.Content) != "o\nt\n" {
		t.Fatalf("inner substitution away from missing command = (%+v, %v)", innerSubRes, err)
	}

	// Non-cancellation seam execution failures wrap in *MergeSeamFailedError (and backfill Role/Seam/Path),
	// while ProgramRefusedError and StorageFailureError (even joined with context.Canceled) pass through unwrapped!
	seamBoom := errors.New("seam exploded")
	refusedErr := &stubProgramRefusedError{program: "ext-merge"}
	storageCleanErr := &text.StorageFailureError{Operation: "cleanup", Paths: []string{"/tmp/m1"}, Reason: "ebusy"}

	failDrvSet, err := text.DefaultDriverSet(
		text.NamedDriver{
			Name: "exploding",
			Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
				return text.DriverResult{}, seamBoom
			}),
		},
		text.NamedDriver{
			Name: "prewrapped",
			Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
				return text.DriverResult{}, &text.MergeSeamFailedError{Program: "my-cmd", ExitCode: 130, HasExit: true, Cause: seamBoom}
			}),
		},
		text.NamedDriver{
			Name: "refused",
			Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
				return text.DriverResult{}, refusedErr
			}),
		},
		text.NamedDriver{
			Name: "cleanup-fail-on-cancel",
			Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
				return text.DriverResult{}, errors.Join(context.Canceled, storageCleanErr)
			}),
		},
		text.NamedDriver{
			Name: "text",
			Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
				return text.DriverResult{Content: []byte("SHADOW_TEXT\n"), Clean: true}, nil
			}),
		},
		text.NamedDriver{
			Name:      "explicit-empty-recursive",
			Recursive: opt.Of(""),
			Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
				return text.DriverResult{Content: []byte("OUTER_CUSTOM\n"), Clean: true}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("DefaultDriverSet: %v", err)
	}
	failOpts := text.DefaultOptions()
	failOpts.Drivers = failDrvSet
	failOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("exploding")})
	_, err = text.Merge(ctx, failOpts, text.Request{Path: "boom.txt"})
	var sfErr *text.MergeSeamFailedError
	if !errors.Is(err, text.ErrMergeSeamFailed) || !errors.Is(err, seamBoom) || !errors.As(err, &sfErr) || sfErr.Role != text.SeamDriver {
		t.Fatalf("expected MergeSeamFailedError(role=driver), got %v", err)
	}

	// Pre-constructed MergeSeamFailedError gets Role, Seam, and Path backfilled.
	failOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("prewrapped")})
	_, err = text.Merge(ctx, failOpts, text.Request{Path: "pre.txt"})
	if !errors.As(err, &sfErr) || sfErr.Role != text.SeamDriver || sfErr.Seam != "prewrapped" || sfErr.Path != "pre.txt" || sfErr.ExitCode != 130 {
		t.Fatalf("expected backfilled MergeSeamFailedError, got %+v", sfErr)
	}

	// ProgramRefusedError passes through WITHOUT wrapping in MergeSeamFailedError!
	failOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("refused")})
	_, err = text.Merge(ctx, failOpts, text.Request{Path: "ref.txt"})
	if !errors.Is(err, refusedErr) || errors.Is(err, text.ErrMergeSeamFailed) {
		t.Fatalf("expected unwrapped program refusal, got %v", err)
	}

	// Cleanup StorageFailureError joined with context.Canceled is preserved even when ctx is cancelled during driver execution!
	cctxJoin, cancelJoin := context.WithCancel(ctx)
	cancelCleanupDrvSet, err := text.DefaultDriverSet(text.NamedDriver{
		Name: "cleanup-fail-on-cancel",
		Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
			cancelJoin()
			return text.DriverResult{}, errors.Join(context.Canceled, storageCleanErr)
		}),
	})
	if err != nil {
		t.Fatalf("DefaultDriverSet: %v", err)
	}
	cancelCleanupOpts := text.DefaultOptions()
	cancelCleanupOpts.Drivers = cancelCleanupDrvSet
	cancelCleanupOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("cleanup-fail-on-cancel")})
	_, err = text.Merge(cctxJoin, cancelCleanupOpts, text.Request{Path: "clean.txt"})
	if !errors.Is(err, text.ErrStorageFailure) || !errors.Is(err, context.Canceled) || errors.Is(err, text.ErrMergeSeamFailed) {
		t.Fatalf("expected joined ErrStorageFailure + context.Canceled preserved, got %v", err)
	}

	// Explicit empty Recursive (HasRecursive=true, Recursive="") substitutes unshadowed built-in "text" even when "text" is shadowed!
	failOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("explicit-empty-recursive")})
	emptyRecInner, err := text.Merge(ctx, failOpts, text.Request{
		Base:   []byte("a\n"),
		Ours:   []byte("a\n"),
		Theirs: []byte("b\n"),
		Path:   "rec.txt",
		Inner:  true,
		Depth:  1,
	})
	if err != nil || string(emptyRecInner.Content) != "b\n" || emptyRecInner.Driver != "text" {
		t.Fatalf("explicit empty Recursive inner = (%+v, %v), want unshadowed built-in text \"b\\n\"", emptyRecInner, err)
	}

	// Cancellation raised inside AttributeResolver stops BEFORE custom DriverSelector runs!
	cancelAfterAttrCtx, cancelAfterAttr := context.WithCancel(ctx)
	selectorInvoked := false
	cancelAttrOpts := text.DefaultOptions()
	cancelAttrOpts.Attributes = text.AttributeResolverFunc(func(_ context.Context, _ string) (text.PathAttributes, error) {
		cancelAfterAttr()
		return text.PathAttributes{}, nil
	})
	cancelAttrOpts.Selector = text.DriverSelectorFunc(func(_ context.Context, _ text.SelectionRequest) (text.DriverChoice, error) {
		selectorInvoked = true
		return text.SelectBuiltinDriver("text"), nil
	})
	if _, err := text.Merge(cancelAfterAttrCtx, cancelAttrOpts, text.Request{Path: "c.txt"}); !errors.Is(err, context.Canceled) || selectorInvoked {
		t.Fatalf("post-attribute cancel: err=%v selectorInvoked=%v", err, selectorInvoked)
	}

	// Attribute marker-size override (5) + ExtraMarkerSize (4) -> 9-char markers ("<<<<<<<<<\n"), plus stateless MarkerSizeNotice propagation!
	notice := text.MarkerSizeNotice{Path: "w.txt", Value: "bad"}
	attrWidthOpts := text.DefaultOptions()
	attrWidthOpts.Attributes = text.StaticAttributes(text.PathAttributes{
		MarkerSize:          5,
		MarkerSizeNotice:    notice,
		HasMarkerSizeNotice: true,
	})
	widthRes, err := text.Merge(ctx, attrWidthOpts, text.Request{
		Base:            []byte("b\n"),
		Ours:            []byte("o\n"),
		Theirs:          []byte("t\n"),
		Path:            "w.txt",
		Inner:           true,
		Depth:           1,
		ExtraMarkerSize: 4,
	})
	if err != nil {
		t.Fatalf("widthRes failed: %v", err)
	}
	if !strings.HasPrefix(string(widthRes.Content), "<<<<<<<<<\n") {
		t.Fatalf("expected 9-char marker (5 + 4), got %q", widthRes.Content)
	}
	if widthRes.MarkerSizeNotice == nil || *widthRes.MarkerSizeNotice != notice {
		t.Fatalf("MarkerSizeNotice = %+v, want %+v", widthRes.MarkerSizeNotice, notice)
	}

	// Input slices are never mutated by Merge.
	bOrig := []byte("base\n")
	oOrig := []byte("ours\n")
	tOrig := []byte("theirs\n")
	resNoMut, err := text.Merge(ctx, text.DefaultOptions(), text.Request{
		Base:   bOrig,
		Ours:   oOrig,
		Theirs: tOrig,
		Path:   "imm.txt",
	})
	if err != nil {
		t.Fatalf("Merge failed: %v", err)
	}
	resNoMut.Content[0] = 'Z'
	if string(bOrig) != "base\n" || string(oOrig) != "ours\n" || string(tOrig) != "theirs\n" {
		t.Fatalf("input slices mutated: %q %q %q", bOrig, oOrig, tOrig)
	}
}

func TestMergeAlgebraicAndStructuralPropertiesRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-result",
		"REQ-merge-content-settlements",
		"REQ-merge-content-count",
		"REQ-merge-content-unchanged-script",
		"REQ-merge-content-analysis-separation",
	)

	ctx := context.Background()
	algs := []lines.Algorithm{lines.Myers(), lines.Minimal(), lines.Patience(), lines.Histogram()}
	styles := []text.ConflictStyle{text.StyleMerge, text.StyleDiff3, text.StyleZDiff3}
	profiles := []text.Profile{text.ProfileStandalone, text.ProfileTree}
	favors := []text.Favor{text.FavorNone, text.FavorOurs, text.FavorTheirs}

	rapid.Check(t, func(rt *rapid.T) {
		sample := genThreeWaySample().Draw(rt, "sample")
		opts := text.DefaultOptions()
		opts.Classification = text.ClassifyText
		opts.Algorithm = rapid.SampledFrom(algs).Draw(rt, "alg")
		opts.Style = rapid.SampledFrom(styles).Draw(rt, "style")
		opts.Profile = rapid.SampledFrom(profiles).Draw(rt, "profile")
		opts.Favor = rapid.SampledFrom(favors).Draw(rt, "favor")
		opts.MarkerSize = rapid.IntRange(4, 11).Draw(rt, "marker")

		req := text.Request{
			Base:        sample.Base,
			Ours:        sample.Ours,
			Theirs:      sample.Theirs,
			Path:        "prop.txt",
			BaseLabel:   "base",
			OursLabel:   "ours",
			TheirsLabel: "theirs",
		}

		res, err := text.Merge(ctx, opts, req)
		if err != nil {
			rt.Fatalf("Merge failed: %v", err)
		}
		assertValidResultInvariants(rt, req, res)

		// Analyze + Render must match Merge byte-for-byte and in ConflictCount.
		analysis, err := text.Analyze(ctx, opts, req)
		if err != nil {
			rt.Fatalf("Analyze failed: %v", err)
		}
		if analysis.UnresolvedCount() != res.ConflictCount {
			rt.Fatalf("UnresolvedCount=%d != ConflictCount=%d", analysis.UnresolvedCount(), res.ConflictCount)
		}
		rendered, err := text.Render(ctx, analysis, text.RenderOptions{
			Style:         opts.Style,
			MarkerSize:    opts.MarkerSize,
			BaseLabel:     req.BaseLabel,
			OursLabel:     req.OursLabel,
			TheirsLabel:   req.TheirsLabel,
			MaxResultSize: opts.MaxResultSize,
		})
		if err != nil {
			rt.Fatalf("Render failed: %v", err)
		}
		if !bytes.Equal(rendered.Content, res.Content) || rendered.ConflictCount != res.ConflictCount {
			rt.Fatalf("Analyze+Render diverged from Merge")
		}

		// Identity properties under exact identity:
		// Merge(B, B, T) == T cleanly; Merge(B, O, B) == O cleanly; Merge(B, X, X) == X cleanly.
		exactOpts := text.DefaultOptions()
		exactOpts.Classification = text.ClassifyText
		rBBT, err := text.Merge(ctx, exactOpts, text.Request{Base: sample.Base, Ours: sample.Base, Theirs: sample.Theirs, Path: "bbt.txt"})
		if err != nil || !rBBT.Clean || !bytes.Equal(rBBT.Content, sample.Theirs) {
			rt.Fatalf("Merge(B, B, T) failed: err=%v clean=%v", err, rBBT.Clean)
		}
		rBOB, err := text.Merge(ctx, exactOpts, text.Request{Base: sample.Base, Ours: sample.Ours, Theirs: sample.Base, Path: "bob.txt"})
		if err != nil || !rBOB.Clean || !bytes.Equal(rBOB.Content, sample.Ours) {
			rt.Fatalf("Merge(B, O, B) failed: err=%v clean=%v", err, rBOB.Clean)
		}
		rBXX, err := text.Merge(ctx, exactOpts, text.Request{Base: sample.Base, Ours: sample.Ours, Theirs: sample.Ours, Path: "bxx.txt"})
		if err != nil || !rBXX.Clean || !bytes.Equal(rBXX.Content, sample.Ours) {
			rt.Fatalf("Merge(B, X, X) failed: err=%v clean=%v", err, rBXX.Clean)
		}
	})
}
