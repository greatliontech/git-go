package text_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestDriverSetSelectionAndShadowingRules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-drivers",
		"REQ-merge-content-selection",
		"REQ-merge-content-selector-check",
	)

	ctx := context.Background()

	var nilDrvFn text.DriverFunc
	if _, err := nilDrvFn.MergeContent(ctx, text.DriverRequest{Path: "a.txt"}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("nil DriverFunc err = %v, want ErrInvalidMergeOptions", err)
	}
	var nilSelFn text.DriverSelectorFunc
	if _, err := nilSelFn.SelectDriver(ctx, text.SelectionRequest{Path: "a.txt"}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("nil DriverSelectorFunc err = %v, want ErrInvalidMergeOptions", err)
	}

	// Nil *DriverSet receiver safety.
	var nilSet *text.DriverSet
	if !slices.Equal(nilSet.AvailableNames(), []string{"binary", "text", "union"}) {
		t.Fatalf("nilSet.AvailableNames() = %v", nilSet.AvailableNames())
	}
	if nilSet.ConfiguredNames() != nil {
		t.Fatalf("nilSet.ConfiguredNames() = %v, want nil", nilSet.ConfiguredNames())
	}
	if !nilSet.Has("text") || nilSet.Has("custom") {
		t.Fatalf("nilSet.Has unexpected")
	}

	// Missing required built-in rejected by NewDriverSet.
	if _, err := text.NewDriverSet(map[string]text.Driver{
		text.DriverText:   text.LineDriver(text.DefaultOptions()),
		text.DriverBinary: text.BinaryDriver(),
	}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("missing union built-in err = %v, want ErrInvalidMergeOptions", err)
	}

	// Empty / duplicate / nil configured driver rejected by DefaultDriverSet.
	noopDrv := text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
		return text.DriverResult{Content: []byte("custom\n"), Clean: true}, nil
	})
	if _, err := text.DefaultDriverSet(text.NamedDriver{Name: "", Driver: noopDrv}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("empty configured name err = %v", err)
	}
	if _, err := text.DefaultDriverSet(text.NamedDriver{Name: "dup", Driver: noopDrv}, text.NamedDriver{Name: "dup", Driver: noopDrv}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("duplicate configured name err = %v", err)
	}
	if _, err := text.DefaultDriverSet(text.NamedDriver{Name: "nil_drv"}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("nil Driver without MissingCommand err = %v", err)
	}

	// Configured driver named "text" shadows built-in "text" ONLY on named lookup (`merge=text` or `defaultDriver="text"`),
	// NOT on `merge` (MergeAttrSet), `-merge` (MergeAttrUnset), or unknown `merge=unknown`!
	shadowText := text.NamedDriver{
		Name: "text",
		Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
			return text.DriverResult{Content: []byte("SHADOW_TEXT\n"), Clean: true}, nil
		}),
	}
	customDrv := text.NamedDriver{
		Name: "ours-custom",
		Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
			return text.DriverResult{Content: []byte("CUSTOM\n"), Clean: true}, nil
		}),
	}
	dset, err := text.DefaultDriverSet(shadowText, customDrv)
	if err != nil {
		t.Fatalf("DefaultDriverSet failed: %v", err)
	}
	if !slices.Equal(dset.ConfiguredNames(), []string{"text", "ours-custom"}) {
		t.Fatalf("ConfiguredNames = %v", dset.ConfiguredNames())
	}

	runWithAttr := func(attr text.MergeAttr, selector text.DriverSelector) text.Result {
		t.Helper()
		opts := text.DefaultOptions()
		opts.Drivers = dset
		opts.Selector = selector
		opts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: attr})
		res, mErr := text.Merge(ctx, opts, text.Request{
			Base:   []byte("b\n"),
			Ours:   []byte("o\n"),
			Theirs: []byte("o\n"),
			Path:   "f.txt",
		})
		if mErr != nil {
			t.Fatalf("Merge(%v) failed: %v", attr, mErr)
		}
		return res
	}

	// `merge=text` -> named lookup -> invokes configured shadowText!
	if got := runWithAttr(text.ValueMergeAttr("text"), nil); string(got.Content) != "SHADOW_TEXT\n" {
		t.Fatalf("merge=text got %q, want SHADOW_TEXT", got.Content)
	}
	// `merge` (set) -> direct built-in text -> "o\n"!
	if got := runWithAttr(text.SetMergeAttr(), text.DefaultSelector("ours-custom")); string(got.Content) != "o\n" {
		t.Fatalf("merge (set) got %q, want built-in text \"o\\n\"", got.Content)
	}
	// `-merge` (unset) -> direct built-in binary -> conflicted "o\n"!
	if got := runWithAttr(text.UnsetMergeAttr(), text.DefaultSelector("ours-custom")); got.Clean || got.Driver != "binary" {
		t.Fatalf("-merge got clean=%v driver=%q, want conflicted binary", got.Clean, got.Driver)
	}
	// Unspecified with defaultDriver="ours-custom" -> CUSTOM!
	if got := runWithAttr(text.UnspecifiedMergeAttr(), text.DefaultSelector("ours-custom")); string(got.Content) != "CUSTOM\n" {
		t.Fatalf("unspecified with defaultDriver got %q, want CUSTOM", got.Content)
	}
	// `merge=nonexistent` with defaultDriver="ours-custom" -> falls back directly to built-in text (NOT defaultDriver, NOT shadowText)!
	if got := runWithAttr(text.ValueMergeAttr("nonexistent"), text.DefaultSelector("ours-custom")); string(got.Content) != "o\n" {
		t.Fatalf("merge=nonexistent got %q, want built-in text \"o\\n\"", got.Content)
	}
	// Wrapping DefaultSelector("").SelectDriver in DriverSelectorFunc behaves identically (no private type-assertion asymmetry)!
	wrappedSel := text.DriverSelectorFunc(text.DefaultSelector("").SelectDriver)
	if got := runWithAttr(text.SetMergeAttr(), wrappedSel); string(got.Content) != "o\n" {
		t.Fatalf("wrapped DefaultSelector on merge (set) got %q, want unshadowed built-in text \"o\\n\"", got.Content)
	}
	if got := runWithAttr(text.ValueMergeAttr("nonexistent"), wrappedSel); string(got.Content) != "o\n" {
		t.Fatalf("wrapped DefaultSelector on unknown name got %q, want unshadowed built-in text \"o\\n\"", got.Content)
	}

	// Custom selector returning an unknown driver name -> ErrInvalidSeamAnswer (Role: SeamSelector).
	badSelOpts := text.DefaultOptions()
	badSelOpts.Drivers = dset
	badSelOpts.Selector = text.DriverSelectorFunc(func(_ context.Context, _ text.SelectionRequest) (text.DriverChoice, error) {
		return text.SelectDriverName("not-in-set"), nil
	})
	_, err = text.Merge(ctx, badSelOpts, text.Request{Path: "s.txt"})
	if !errors.Is(err, text.ErrInvalidSeamAnswer) {
		t.Fatalf("bad selector err = %v, want ErrInvalidSeamAnswer", err)
	}
	var seamErr *text.InvalidSeamAnswerError
	if !errors.As(err, &seamErr) || seamErr.Role != text.SeamSelector || seamErr.Answer != "not-in-set" {
		t.Fatalf("InvalidSeamAnswerError = %+v, want role=selector answer=\"not-in-set\"", seamErr)
	}

	// Custom selector returning an unknown built-in slot -> ErrInvalidSeamAnswer.
	badBuiltinSelOpts := text.DefaultOptions()
	badBuiltinSelOpts.Drivers = dset
	badBuiltinSelOpts.Selector = text.DriverSelectorFunc(func(_ context.Context, _ text.SelectionRequest) (text.DriverChoice, error) {
		return text.SelectBuiltinDriver("not-a-builtin"), nil
	})
	if _, err := text.Merge(ctx, badBuiltinSelOpts, text.Request{Path: "s.txt"}); !errors.Is(err, text.ErrInvalidSeamAnswer) {
		t.Fatalf("bad builtin selector err = %v, want ErrInvalidSeamAnswer", err)
	}
}

func TestBuiltInDriversAndValidateDriverResult(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-binary",
		"REQ-merge-content-text-driver",
		"REQ-merge-content-union-driver",
		"REQ-merge-content-driver-contract",
		"REQ-merge-content-driver-trust",
		"REQ-merge-content-driver-conflicts",
		"REQ-merge-content-driver-ranges",
	)

	ctx := context.Background()

	// Direct BinaryDriver invocations.
	bin := text.BinaryDriver()
	if _, err := bin.MergeContent(ctx, text.DriverRequest{Favor: text.Favor(9)}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("BinaryDriver invalid favor err = %v", err)
	}
	if _, err := bin.MergeContent(ctx, text.DriverRequest{Inner: true, Depth: 0}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("BinaryDriver inconsistent inner/depth err = %v", err)
	}
	bRes, err := bin.MergeContent(ctx, text.DriverRequest{
		Base:   []byte("B"),
		Ours:   []byte("O"),
		Theirs: []byte("T"),
		Inner:  true,
		Depth:  1,
	})
	if err != nil || !bRes.Clean || string(bRes.Content) != "B" {
		t.Fatalf("BinaryDriver inner = (%+v, %v)", bRes, err)
	}

	// Direct LineDriver (including zero MarkerSize inheriting d.opts.MarkerSize) and UnionDriver invocations.
	td := text.LineDriver(text.DefaultOptions())
	tRes, err := td.MergeContent(ctx, text.DriverRequest{
		Base:   []byte("a\n"),
		Ours:   []byte("b\n"),
		Theirs: []byte("c\n"),
		Style:  text.StyleMerge,
	})
	if err != nil || tRes.Clean || len(tRes.Conflicts) != 1 {
		t.Fatalf("LineDriver conflict (MarkerSize=0) = (%+v, %v)", tRes, err)
	}
	if _, err := td.MergeContent(ctx, text.DriverRequest{MarkerSize: -1}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("LineDriver negative MarkerSize err = %v, want ErrInvalidMergeOptions", err)
	}

	ud := text.UnionDriver(text.DefaultOptions())
	uRes, err := ud.MergeContent(ctx, text.DriverRequest{
		Base:       []byte("a\n"),
		Ours:       []byte("b\n"),
		Theirs:     []byte("c\n"),
		MarkerSize: 7,
		Style:      text.StyleMerge,
		Inner:      true,
		Depth:      1,
	})
	if err != nil || !uRes.Clean || string(uRes.Content) != "b\nc\n" || len(uRes.Settlements) != 1 {
		t.Fatalf("UnionDriver inner = (%+v, %v)", uRes, err)
	}

	// NewDriverSet MUST honor caller-supplied LineDriver(customOpts) options AND remapped built-in slots!
	oursDrvOpts := text.DefaultOptions()
	oursDrvOpts.Resolver = text.OursResolver()
	customBuiltins, err := text.NewDriverSet(map[string]text.Driver{
		text.DriverText:   text.LineDriver(oursDrvOpts),
		text.DriverBinary: text.BinaryDriver(),
		text.DriverUnion:  text.UnionDriver(text.DefaultOptions()),
	})
	if err != nil {
		t.Fatalf("NewDriverSet custom options: %v", err)
	}
	nbOpts := text.DefaultOptions()
	nbOpts.Drivers = customBuiltins
	nbRes, err := text.Merge(ctx, nbOpts, text.Request{
		Base:   []byte("a\n"),
		Ours:   []byte("OURS_SETTLED\n"),
		Theirs: []byte("THEIRS\n"),
		Path:   "nb.txt",
	})
	if err != nil || !nbRes.Clean || string(nbRes.Content) != "OURS_SETTLED\n" || len(nbRes.Settlements) != 1 || nbRes.Settlements[0].Kind != text.SettlementResolver {
		t.Fatalf("NewDriverSet custom LineDriver(OursResolver) = (%+v, %v)", nbRes, err)
	}

	// Clean zero-change input through NewDriverSet(LineDriver/UnionDriver) MUST
	// report zero settlements (matching DefaultDriverSet), never fabricating a
	// whole-file SettlementDriver on unchanged files.
	unchangedRes, err := text.Merge(ctx, nbOpts, text.Request{
		Base:   []byte("same\n"),
		Ours:   []byte("same\n"),
		Theirs: []byte("same\n"),
		Path:   "same.txt",
	})
	if err != nil || !unchangedRes.Clean || len(unchangedRes.Settlements) != 0 {
		t.Fatalf("NewDriverSet unchanged settlements = (%+v, %v), want 0 settlements", unchangedRes.Settlements, err)
	}

	// Binary fallback inside NewDriverSet(LineDriver / UnionDriver) MUST invoke
	// the DriverSet's "binary" slot (with FavorNone for UnionDriver) and report
	// Result.Driver == "binary".
	var sawBinFavor []text.Favor
	customBinSet, err := text.NewDriverSet(map[string]text.Driver{
		text.DriverText: text.LineDriver(text.DefaultOptions()),
		text.DriverBinary: text.DriverFunc(func(_ context.Context, req text.DriverRequest) (text.DriverResult, error) {
			sawBinFavor = append(sawBinFavor, req.Favor)
			return text.BinaryDriver().MergeContent(ctx, req)
		}),
		text.DriverUnion: text.UnionDriver(text.DefaultOptions()),
	})
	if err != nil {
		t.Fatalf("NewDriverSet custom binary spy: %v", err)
	}
	binSpyOpts := text.DefaultOptions()
	binSpyOpts.Drivers = customBinSet
	binSpyOpts.Favor = text.FavorOurs
	binTextRes, err := text.Merge(ctx, binSpyOpts, text.Request{
		Base:   []byte("a\x00"),
		Ours:   []byte("b\x00"),
		Theirs: []byte("c\x00"),
		Path:   "bin.dat",
	})
	if err != nil || !binTextRes.Clean || binTextRes.Driver != text.DriverBinary || string(binTextRes.Content) != "b\x00" {
		t.Fatalf("NewDriverSet text->binary fallback = (%+v, %v)", binTextRes, err)
	}
	binSpyOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr(text.DriverUnion)})
	binUnionRes, err := text.Merge(ctx, binSpyOpts, text.Request{
		Base:   []byte("a\x00"),
		Ours:   []byte("b\x00"),
		Theirs: []byte("c\x00"),
		Path:   "bin.dat",
	})
	if err != nil || binUnionRes.Clean || !binUnionRes.BinaryConflict || binUnionRes.Driver != text.DriverBinary {
		t.Fatalf("NewDriverSet union->binary fallback = (%+v, %v)", binUnionRes, err)
	}
	if len(sawBinFavor) != 2 || sawBinFavor[0] != text.FavorOurs || sawBinFavor[1] != text.FavorNone {
		t.Fatalf("NewDriverSet binary spy favors = %v, want [ours none]", sawBinFavor)
	}

	// DriverRequest.MaxResultSize, BasePresent, and BaseID/OursID/TheirsID forwarding,
	// plus DriverResultTooLargeError.Driver normalization to the selected NamedDriver alias.
	var sawReq text.DriverRequest
	smallDrvOpts := text.DefaultOptions()
	smallDrvOpts.MaxResultSize = opt.Of[int64](4)
	aliasSet, err := text.DefaultDriverSet(
		text.NamedDriver{
			Name: "bound-spy",
			Driver: text.DriverFunc(func(_ context.Context, req text.DriverRequest) (text.DriverResult, error) {
				sawReq = req
				return text.DriverResult{Content: []byte("ok\n"), Clean: true}, nil
			}),
		},
		text.NamedDriver{
			Name: "alias-too-large",
			Driver: text.DriverFunc(func(c context.Context, req text.DriverRequest) (text.DriverResult, error) {
				req.MaxResultSize = opt.Val[int64]{}
				return text.LineDriver(smallDrvOpts).MergeContent(c, req)
			}),
		},
	)
	if err != nil {
		t.Fatalf("DefaultDriverSet bound-spy: %v", err)
	}
	spyOpts := text.DefaultOptions()
	spyOpts.Drivers = aliasSet
	spyOpts.MaxResultSize = opt.Of[int64](1234)
	spyOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("bound-spy")})
	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	id3, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	if _, err := text.Merge(ctx, spyOpts, text.Request{
		Path:        "spy.txt",
		BasePresent: opt.ToggleFalse,
		BaseID:      id1,
		OursID:      id2,
		TheirsID:    id3,
	}); err != nil {
		t.Fatalf("Merge bound-spy: %v", err)
	}
	if v, ok := sawReq.MaxResultSize.Get(); !ok || v != 1234 || sawReq.BasePresent || sawReq.BaseID != id1 || sawReq.OursID != id2 || sawReq.TheirsID != id3 {
		t.Fatalf("DriverRequest forwarded fields = %+v", sawReq)
	}
	// Default unset BasePresent resolves to true on 3-way merges (including 0-byte empty base).
	if _, err := text.Merge(ctx, spyOpts, text.Request{Path: "spy.txt"}); err != nil || !sawReq.BasePresent {
		t.Fatalf("unset BasePresent expected true, got (%v, err=%v)", sawReq.BasePresent, err)
	}

	// WithDefaultDriver and WithPathDrivers convenience helpers wire Drivers + Selector/Attributes cleanly.
	defHelperOpts, err := text.WithDefaultDriver(text.DefaultOptions(), "def-drv", text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
		return text.DriverResult{Content: []byte("DEFAULT_DRV\n"), Clean: true}, nil
	}))
	if err != nil {
		t.Fatalf("WithDefaultDriver: %v", err)
	}
	if res, err := text.Merge(ctx, defHelperOpts, text.Request{Path: "any.json"}); err != nil || string(res.Content) != "DEFAULT_DRV\n" {
		t.Fatalf("WithDefaultDriver Merge = (%+v, %v)", res, err)
	}
	pathHelperOpts, err := text.WithPathDrivers(
		text.DefaultOptions(),
		func(_ context.Context, path string) (string, bool, error) {
			if path == "pkg/data.json" {
				return "json-drv", true, nil
			}
			return "", false, nil
		},
		text.NamedDriver{
			Name: "json-drv",
			Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
				return text.DriverResult{Content: []byte("JSON_MERGED\n"), Clean: true}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("WithPathDrivers: %v", err)
	}
	if res, err := text.Merge(ctx, pathHelperOpts, text.Request{Path: "pkg/data.json"}); err != nil || string(res.Content) != "JSON_MERGED\n" {
		t.Fatalf("WithPathDrivers(pkg/data.json) = (%+v, %v)", res, err)
	}
	if res, err := text.Merge(ctx, pathHelperOpts, text.Request{Base: []byte("a\n"), Ours: []byte("a\n"), Theirs: []byte("b\n"), Path: "other.txt"}); err != nil || string(res.Content) != "b\n" {
		t.Fatalf("WithPathDrivers(other.txt fallback) = (%+v, %v)", res, err)
	}

	// Chaining WithDefaultDriver -> WithPathDrivers -> WithPathDrivers preserves earlier layers.
	layeredOpts, err := text.WithDefaultDriver(defHelperOpts, "def-drv", text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
		return text.DriverResult{Content: []byte("DEFAULT_LAYER\n"), Clean: true}, nil
	}))
	if err != nil {
		t.Fatalf("WithDefaultDriver(layered): %v", err)
	}
	layeredOpts, err = text.WithPathDrivers(layeredOpts, func(_ context.Context, p string) (string, bool, error) {
		if p == "a.json" {
			return "json-a", true, nil
		}
		return "", false, nil
	}, text.NamedDriver{
		Name: "json-a",
		Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
			return text.DriverResult{Content: []byte("JSON_A\n"), Clean: true}, nil
		}),
	})
	if err != nil {
		t.Fatalf("WithPathDrivers(layer 1): %v", err)
	}
	layeredOpts, err = text.WithPathDrivers(layeredOpts, func(_ context.Context, p string) (string, bool, error) {
		if p == "b.yaml" {
			return "yaml-b", true, nil
		}
		return "", false, nil
	}, text.NamedDriver{
		Name: "yaml-b",
		Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
			return text.DriverResult{Content: []byte("YAML_B\n"), Clean: true}, nil
		}),
	})
	if err != nil {
		t.Fatalf("WithPathDrivers(layer 2): %v", err)
	}
	for _, tc := range []struct {
		path string
		want string
	}{
		{"b.yaml", "YAML_B\n"},
		{"a.json", "JSON_A\n"},
		{"unmatched.txt", "DEFAULT_LAYER\n"},
	} {
		got, mErr := text.Merge(ctx, layeredOpts, text.Request{Path: tc.path})
		if mErr != nil || string(got.Content) != tc.want {
			t.Fatalf("layered WithPathDrivers(%q) = (%q, %v), want %q", tc.path, got.Content, mErr, tc.want)
		}
	}

	spyOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("alias-too-large")})
	_, err = text.Merge(ctx, spyOpts, text.Request{
		Base:   []byte("0123456789\n"),
		Ours:   []byte("0123456789\n"),
		Theirs: []byte("0123456789\n"),
		Path:   "alias.txt",
	})
	var tooLarge *text.DriverResultTooLargeError
	if !errors.As(err, &tooLarge) || tooLarge.Driver != "alias-too-large" || tooLarge.Path != "alias.txt" {
		t.Fatalf("DriverResultTooLargeError = %+v (err=%v), want Driver=\"alias-too-large\" Path=\"alias.txt\"", tooLarge, err)
	}

	// Invalid Options inside LineDriver / UnionDriver are rejected by NewDriverSet
	// and DefaultDriverSet, and direct built-in MergeContent validates bounds ahead of cancellation.
	badDrvOpts := text.DefaultOptions()
	badDrvOpts.MaxInputSize = opt.Of[int64](-1)
	if _, err := text.NewDriverSet(map[string]text.Driver{
		text.DriverText:   text.LineDriver(badDrvOpts),
		text.DriverBinary: text.BinaryDriver(),
		text.DriverUnion:  text.UnionDriver(text.DefaultOptions()),
	}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("NewDriverSet(LineDriver(badOpts)) err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := text.DefaultDriverSet(text.NamedDriver{
		Name:   "bad-cfg",
		Driver: text.UnionDriver(badDrvOpts),
	}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("DefaultDriverSet(UnionDriver(badOpts)) err = %v, want ErrInvalidMergeOptions", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := bin.MergeContent(canceledCtx, text.DriverRequest{Style: text.ConflictStyle(99)}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("BinaryDriver invalid Style on canceled ctx err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := bin.MergeContent(canceledCtx, text.DriverRequest{MaxResultSize: opt.Of[int64](-1)}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("BinaryDriver negative MaxResultSize on canceled ctx err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := bin.MergeContent(ctx, text.DriverRequest{Ours: []byte("abcd"), Favor: text.FavorOurs, MaxResultSize: opt.Of[int64](2)}); !errors.Is(err, text.ErrDriverResultTooLarge) {
		t.Fatalf("BinaryDriver MaxResultSize exceeded err = %v, want ErrDriverResultTooLarge", err)
	}
	if _, err := text.LineDriver(badDrvOpts).MergeContent(canceledCtx, text.DriverRequest{MarkerSize: 7}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("LineDriver(badOpts) on canceled ctx err = %v, want ErrInvalidMergeOptions", err)
	}

	remappedBuiltins, err := text.NewDriverSet(map[string]text.Driver{
		text.DriverText:   text.BinaryDriver(),
		text.DriverBinary: text.BinaryDriver(),
		text.DriverUnion:  text.BinaryDriver(),
	})
	if err != nil {
		t.Fatalf("NewDriverSet remapped: %v", err)
	}
	rmOpts := text.DefaultOptions()
	rmOpts.Drivers = remappedBuiltins
	rmRes, err := text.Merge(ctx, rmOpts, text.Request{
		Base:   []byte("a\n"),
		Ours:   []byte("b\n"),
		Theirs: []byte("c\n"),
		Path:   "rm.txt",
	})
	if err != nil || rmRes.Clean || !rmRes.BinaryConflict || string(rmRes.Content) != "b\n" {
		t.Fatalf("NewDriverSet remapped BinaryDriver in text slot = (%+v, %v)", rmRes, err)
	}

	// Clean custom driver containing marker-like text MUST be trusted without re-scanning markers (REQ-merge-content-driver-trust).
	markerText := []byte("<<<<<<< fake\n=======\n>>>>>>> fake\n")
	dset, err := text.DefaultDriverSet(text.NamedDriver{
		Name: "trusted",
		Driver: text.DriverFunc(func(_ context.Context, _ text.DriverRequest) (text.DriverResult, error) {
			return text.DriverResult{Content: markerText, Clean: true}, nil
		}),
	})
	if err != nil {
		t.Fatalf("DefaultDriverSet: %v", err)
	}
	mOpts := text.DefaultOptions()
	mOpts.Drivers = dset
	mOpts.Attributes = text.StaticAttributes(text.PathAttributes{Merge: text.ValueMergeAttr("trusted")})
	trustedRes, err := text.Merge(ctx, mOpts, text.Request{Path: "trust.txt"})
	if err != nil || !trustedRes.Clean || trustedRes.ConflictCount != 0 || string(trustedRes.Content) != string(markerText) {
		t.Fatalf("trusted clean driver = (%+v, %v)", trustedRes, err)
	}

	// Conflicted driver without ranges yields one whole-file conflict even when inputs/result are empty.
	wholeConflicts, _, err := text.ValidateDriverResult(nil, nil, nil, "ext", "empty.txt", text.DriverResult{
		Content:   nil,
		Clean:     false,
		Conflicts: nil,
	})
	if err != nil || len(wholeConflicts) != 1 || wholeConflicts[0].Result != (lines.Range{Start: 0, Count: 0}) {
		t.Fatalf("whole-file empty conflict = (%+v, %v)", wholeConflicts, err)
	}

	// Range validation failures on ValidateDriverResult.
	baseL := rawLines("b1\n", "b2\n")
	oursL := rawLines("o1\n", "o2\n")
	theirsL := rawLines("t1\n", "t2\n")

	invalidDriverResults := []struct {
		name     string
		res      text.DriverResult
		wantRule string
	}{
		{
			name: "clean_with_conflicts",
			res: text.DriverResult{
				Content:   []byte("x\n"),
				Clean:     true,
				Conflicts: []text.Conflict{{Result: lines.Range{Start: 0, Count: 1}}},
			},
			wantRule: "clean_with_conflicts",
		},
		{
			name: "clean_with_binary_conflict",
			res: text.DriverResult{
				Content:        []byte("x\n"),
				Clean:          true,
				BinaryConflict: true,
			},
			wantRule: "clean_with_binary_conflict",
		},
		{
			name: "invalid_settlement_bounds",
			res: text.DriverResult{
				Content: []byte("x\n"),
				Clean:   true,
				Settlements: []text.Settlement{{
					Kind:   text.SettlementDriver,
					Result: lines.Range{Start: 0, Count: 5},
				}},
			},
			wantRule: "settlement_bounds",
		},
		{
			name: "conflicted_with_empty_non_nil_slice",
			res: text.DriverResult{
				Content:   []byte("x\n"),
				Clean:     false,
				Conflicts: []text.Conflict{},
			},
			wantRule: "conflicted_without_ranges",
		},
		{
			name: "result_out_of_bounds",
			res: text.DriverResult{
				Content:   []byte("x\n"),
				Clean:     false,
				Conflicts: []text.Conflict{{Result: lines.Range{Start: 0, Count: 2}}},
			},
			wantRule: "bounds",
		},
		{
			name: "overlapping_result_ranges",
			res: text.DriverResult{
				Content: []byte("x\ny\nz\n"),
				Clean:   false,
				Conflicts: []text.Conflict{
					{Result: lines.Range{Start: 0, Count: 2}},
					{Result: lines.Range{Start: 1, Count: 2}},
				},
			},
			wantRule: "order",
		},
		{
			name: "duplicate_zero_length_result_ranges",
			res: text.DriverResult{
				Content: []byte("x\n"),
				Clean:   false,
				Conflicts: []text.Conflict{
					{Result: lines.Range{Start: 0, Count: 0}},
					{Result: lines.Range{Start: 0, Count: 0}},
				},
			},
			wantRule: "order",
		},
	}

	for _, tc := range invalidDriverResults {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, vErr := text.ValidateDriverResult(baseL, oursL, theirsL, "drv", "p.txt", tc.res)
			if !errors.Is(vErr, text.ErrInvalidSeamAnswer) {
				t.Fatalf("ValidateDriverResult err = %v, want ErrInvalidSeamAnswer", vErr)
			}
			var seamErr *text.InvalidSeamAnswerError
			if !errors.As(vErr, &seamErr) || seamErr.Role != text.SeamDriver || seamErr.Rule != tc.wantRule || seamErr.Answer == "" {
				t.Fatalf("InvalidSeamAnswerError = %+v, want role=driver rule=%q non-empty Answer", seamErr, tc.wantRule)
			}
		})
	}
}
