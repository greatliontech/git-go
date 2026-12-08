package text_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOptionEnumsDefaultsAndMergeAttr(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-values",
		"REQ-merge-content-defaults",
	)

	if !text.ProfileStandalone.Valid() || text.ProfileStandalone.String() != "standalone" {
		t.Fatalf("unexpected ProfileStandalone: valid=%v str=%q", text.ProfileStandalone.Valid(), text.ProfileStandalone.String())
	}
	if !text.ProfileTree.Valid() || text.ProfileTree.String() != "tree" {
		t.Fatalf("unexpected ProfileTree: valid=%v str=%q", text.ProfileTree.Valid(), text.ProfileTree.String())
	}
	if text.Profile(99).Valid() || text.Profile(99).String() != "Profile(99)" {
		t.Fatalf("unexpected Profile(99): valid=%v str=%q", text.Profile(99).Valid(), text.Profile(99).String())
	}

	for _, tc := range []struct {
		c    text.Classification
		want string
		ok   bool
	}{
		{text.ClassifyAuto, "auto", true},
		{text.ClassifyText, "text", true},
		{text.ClassifyBinary, "binary", true},
		{text.Classification(7), "Classification(7)", false},
	} {
		if tc.c.Valid() != tc.ok || tc.c.String() != tc.want {
			t.Fatalf("Classification(%v): Valid=%v (want %v), String=%q (want %q)", tc.c, tc.c.Valid(), tc.ok, tc.c.String(), tc.want)
		}
	}

	for _, tc := range []struct {
		s    text.ConflictStyle
		name string
		ok   bool
	}{
		{text.StyleMerge, "merge", true},
		{text.StyleDiff3, "diff3", true},
		{text.StyleZDiff3, "zdiff3", true},
		{text.ConflictStyle(8), "ConflictStyle(8)", false},
	} {
		if tc.s.Valid() != tc.ok || tc.s.String() != tc.name {
			t.Fatalf("ConflictStyle(%v): Valid=%v, String=%q", tc.s, tc.s.Valid(), tc.s.String())
		}
		if tc.ok {
			got, ok := text.ParseConflictStyle(tc.name)
			if !ok || got != tc.s {
				t.Fatalf("ParseConflictStyle(%q) = (%v, %v), want (%v, true)", tc.name, got, ok, tc.s)
			}
		}
	}
	if _, ok := text.ParseConflictStyle("MERGE"); ok {
		t.Fatalf("ParseConflictStyle(\"MERGE\") unexpectedly succeeded")
	}

	for _, tc := range []struct {
		f    text.Favor
		want string
		ok   bool
	}{
		{text.FavorNone, "none", true},
		{text.FavorOurs, "ours", true},
		{text.FavorTheirs, "theirs", true},
		{text.Favor(9), "Favor(9)", false},
	} {
		if tc.f.Valid() != tc.ok || tc.f.String() != tc.want {
			t.Fatalf("Favor(%v): Valid=%v, String=%q", tc.f, tc.f.Valid(), tc.f.String())
		}
	}

	for _, tc := range []struct {
		m    text.MergeAttrMode
		want string
		ok   bool
	}{
		{text.MergeAttrUnspecified, "unspecified", true},
		{text.MergeAttrSet, "set", true},
		{text.MergeAttrUnset, "unset", true},
		{text.MergeAttrValue, "value", true},
		{text.MergeAttrMode(12), "MergeAttrMode(12)", false},
	} {
		if tc.m.Valid() != tc.ok || tc.m.String() != tc.want {
			t.Fatalf("MergeAttrMode(%v): Valid=%v, String=%q", tc.m, tc.m.Valid(), tc.m.String())
		}
	}

	if a := text.UnspecifiedMergeAttr(); a.Mode() != text.MergeAttrUnspecified || a.Value() != "" {
		t.Fatalf("UnspecifiedMergeAttr() = (%v, %q)", a.Mode(), a.Value())
	}
	if a := text.SetMergeAttr(); a.Mode() != text.MergeAttrSet || a.Value() != "" {
		t.Fatalf("SetMergeAttr() = (%v, %q)", a.Mode(), a.Value())
	}
	if a := text.UnsetMergeAttr(); a.Mode() != text.MergeAttrUnset || a.Value() != "" {
		t.Fatalf("UnsetMergeAttr() = (%v, %q)", a.Mode(), a.Value())
	}
	if a := text.ValueMergeAttr("union"); a.Mode() != text.MergeAttrValue || a.Value() != "union" {
		t.Fatalf("ValueMergeAttr(\"union\") = (%v, %q)", a.Mode(), a.Value())
	}

	def := text.DefaultOptions()
	if lines.AlgorithmName(def.Algorithm) != "histogram" {
		t.Fatalf("DefaultOptions().Algorithm = %q, want histogram", lines.AlgorithmName(def.Algorithm))
	}
	if def.IndentHeuristic {
		t.Fatalf("DefaultOptions().IndentHeuristic = true, want false")
	}
	if def.Profile != text.ProfileStandalone {
		t.Fatalf("DefaultOptions().Profile = %v, want standalone", def.Profile)
	}
	if def.Classification != text.ClassifyAuto {
		t.Fatalf("DefaultOptions().Classification = %v, want auto", def.Classification)
	}
	if v, ok := def.MaxInputSize.Get(); !ok || v != 1072693248 {
		t.Fatalf("DefaultOptions().MaxInputSize = (%d, %v), want (1072693248, true)", v, ok)
	}
	if v, ok := def.MaxResultSize.Get(); !ok || v != 1072693248 {
		t.Fatalf("DefaultOptions().MaxResultSize = (%d, %v), want (1072693248, true)", v, ok)
	}
	if def.Style != text.StyleMerge || def.MarkerSize != 7 || def.Favor != text.FavorNone {
		t.Fatalf("DefaultOptions() style/marker/favor = (%v, %d, %v)", def.Style, def.MarkerSize, def.Favor)
	}

	rDef := text.DefaultRenderOptions()
	if v, ok := rDef.MaxResultSize.Get(); rDef.Style != text.StyleMerge || rDef.MarkerSize != 7 || !ok || v != 1072693248 {
		t.Fatalf("DefaultRenderOptions() = %+v", rDef)
	}
}

func TestAttributeResolversAndStaticAttributes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-inputs",
		"REQ-merge-content-cancel",
	)

	ctx := context.Background()
	want := text.PathAttributes{Merge: text.ValueMergeAttr("union"), MarkerSize: 11}
	sa := text.StaticAttributes(want)
	got, err := sa.ResolveMergeAttributes(ctx, "a.txt")
	if err != nil || got != want {
		t.Fatalf("StaticAttributes = (%+v, %v), want (%+v, nil)", got, err, want)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sa.ResolveMergeAttributes(cctx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled StaticAttributes err = %v, want context.Canceled", err)
	}

	var nilFn text.AttributeResolverFunc
	if _, err := nilFn.ResolveMergeAttributes(ctx, "a.txt"); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("nil AttributeResolverFunc err = %v, want ErrInvalidMergeOptions", err)
	}

	fn := text.AttributeResolverFunc(func(_ context.Context, path string) (text.PathAttributes, error) {
		return text.PathAttributes{Merge: text.SetMergeAttr(), MarkerSize: len(path)}, nil
	})
	if _, err := fn.ResolveMergeAttributes(cctx, "abcd"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled AttributeResolverFunc err = %v, want context.Canceled", err)
	}
	res, err := fn.ResolveMergeAttributes(ctx, "abcd")
	if err != nil || res.MarkerSize != 4 || res.Merge != text.SetMergeAttr() {
		t.Fatalf("AttributeResolverFunc = (%+v, %v)", res, err)
	}
}

func TestParseMarkerSizeAttribute(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-merge-content-marker-attribute")

	cases := []struct {
		raw        string
		wantSize   int
		wantNotice bool
	}{
		// Valid positive integers -> exact size, nil notice.
		{raw: "1", wantSize: 1, wantNotice: false},
		{raw: "7", wantSize: 7, wantNotice: false},
		{raw: "12", wantSize: 12, wantNotice: false},
		{raw: "+9", wantSize: 9, wantNotice: false},
		{raw: "0005", wantSize: 5, wantNotice: false},
		{raw: " \t\n\v\f\r15", wantSize: 15, wantNotice: false},
		{raw: "2147483647", wantSize: math.MaxInt32, wantNotice: false},

		// In-range zero or negative integers -> silently substitute 7, nil notice.
		{raw: "0", wantSize: 7, wantNotice: false},
		{raw: "+0", wantSize: 7, wantNotice: false},
		{raw: "-0", wantSize: 7, wantNotice: false},
		{raw: "-1", wantSize: 7, wantNotice: false},
		{raw: " \t-42", wantSize: 7, wantNotice: false},
		{raw: "-2147483648", wantSize: 7, wantNotice: false},

		// Invalid syntax, trailing bytes, non-C whitespace, or int32 overflow/underflow -> 7 + notice.
		{raw: "", wantSize: 7, wantNotice: true},
		{raw: "   \t\r\n", wantSize: 7, wantNotice: true},
		{raw: "+", wantSize: 7, wantNotice: true},
		{raw: "-", wantSize: 7, wantNotice: true},
		{raw: "++7", wantSize: 7, wantNotice: true},
		{raw: "abc", wantSize: 7, wantNotice: true},
		{raw: "9 ", wantSize: 7, wantNotice: true},
		{raw: "9px", wantSize: 7, wantNotice: true},
		{raw: "0x10", wantSize: 7, wantNotice: true},
		{raw: "\u00a09", wantSize: 7, wantNotice: true},
		{raw: "2147483648", wantSize: 7, wantNotice: true},
		{raw: "-2147483649", wantSize: 7, wantNotice: true},
		{raw: "99999999999999999999999", wantSize: 7, wantNotice: true},
	}

	for _, tc := range cases {
		gotSize, gotNotice := text.ParseMarkerSizeAttribute("dir/file.txt", tc.raw)
		if gotSize != tc.wantSize {
			t.Fatalf("ParseMarkerSizeAttribute(%q) size = %d, want %d", tc.raw, gotSize, tc.wantSize)
		}
		if (gotNotice != nil) != tc.wantNotice {
			t.Fatalf("ParseMarkerSizeAttribute(%q) notice = %+v, wantNotice=%v", tc.raw, gotNotice, tc.wantNotice)
		}
		if gotNotice != nil && (gotNotice.Path != "dir/file.txt" || gotNotice.Value != tc.raw) {
			t.Fatalf("ParseMarkerSizeAttribute(%q) notice = %+v", tc.raw, gotNotice)
		}
	}
}

func TestValidateOptionsMatrixAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-depth",
		"REQ-merge-content-precedence",
		"REQ-merge-content-error-data",
	)

	// Valid edge cases: unset bounds (1023 MiB default), explicit zero MaxInputSize and MaxResultSize, valid Inner+Depth.
	partialOpts := text.Options{
		Algorithm:  lines.Histogram(),
		Identity:   lines.ExactIdentity(),
		MarkerSize: 7,
	}
	if err := text.ValidateOptions(partialOpts, text.Request{Path: "p.txt"}); err != nil {
		t.Fatalf("expected valid partial Options with unset bounds, got %v", err)
	}
	zeroBounds := text.DefaultOptions()
	zeroBounds.MaxInputSize = opt.Of[int64](0)
	zeroBounds.MaxResultSize = opt.Of[int64](0)
	if err := text.ValidateOptions(zeroBounds, text.Request{Path: "p.txt", Inner: true, Depth: 2, ExtraMarkerSize: 4}); err != nil {
		t.Fatalf("expected valid options, got %v", err)
	}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()

	var (
		nilAlgFn  lines.AlgorithmFunc
		nilPolFn  text.RegionPolicyFunc
		nilResFn  text.ResolverFunc
		nilPresFn text.PresenterFunc
		nilSelFn  text.DriverSelectorFunc
		nilAttrFn text.AttributeResolverFunc
	)

	badCases := []struct {
		name       string
		mutateOpts func(*text.Options)
		req        text.Request
		wantOpt    string
	}{
		{
			name:       "invalid_profile",
			mutateOpts: func(o *text.Options) { o.Profile = text.Profile(9) },
			wantOpt:    "Profile",
		},
		{
			name:       "invalid_classification",
			mutateOpts: func(o *text.Options) { o.Classification = text.Classification(9) },
			wantOpt:    "Classification",
		},
		{
			name:       "invalid_style",
			mutateOpts: func(o *text.Options) { o.Style = text.ConflictStyle(9) },
			wantOpt:    "Style",
		},
		{
			name:       "invalid_favor",
			mutateOpts: func(o *text.Options) { o.Favor = text.Favor(9) },
			wantOpt:    "Favor",
		},
		{
			name:       "nil_algorithm",
			mutateOpts: func(o *text.Options) { o.Algorithm = nil },
			wantOpt:    "Algorithm",
		},
		{
			name:       "typed_nil_algorithm_func",
			mutateOpts: func(o *text.Options) { o.Algorithm = nilAlgFn },
			wantOpt:    "Algorithm",
		},
		{
			name:       "typed_nil_region_policy_func",
			mutateOpts: func(o *text.Options) { o.RegionPolicy = nilPolFn },
			wantOpt:    "RegionPolicy",
		},
		{
			name:       "typed_nil_resolver_func",
			mutateOpts: func(o *text.Options) { o.Resolver = nilResFn },
			wantOpt:    "Resolver",
		},
		{
			name:       "typed_nil_presenter_func",
			mutateOpts: func(o *text.Options) { o.Presenter = nilPresFn },
			wantOpt:    "Presenter",
		},
		{
			name:       "typed_nil_selector_func",
			mutateOpts: func(o *text.Options) { o.Selector = nilSelFn },
			wantOpt:    "Selector",
		},
		{
			name:       "typed_nil_attribute_func",
			mutateOpts: func(o *text.Options) { o.Attributes = nilAttrFn },
			wantOpt:    "Attributes",
		},
		{
			name: "negative_static_attribute_marker_size",
			mutateOpts: func(o *text.Options) {
				o.Attributes = text.StaticAttributes(text.PathAttributes{MarkerSize: -3})
			},
			wantOpt: "Attributes.MarkerSize",
		},
		{
			name:       "negative_max_input_size",
			mutateOpts: func(o *text.Options) { o.MaxInputSize = opt.Of[int64](-1) },
			wantOpt:    "MaxInputSize",
		},
		{
			name:       "negative_max_result_size",
			mutateOpts: func(o *text.Options) { o.MaxResultSize = opt.Of[int64](-1) },
			wantOpt:    "MaxResultSize",
		},
		{
			name:    "invalid_base_present_toggle",
			req:     text.Request{Path: "p.txt", BasePresent: opt.Toggle(9)},
			wantOpt: "BasePresent",
		},
		{
			name:       "zero_marker_size",
			mutateOpts: func(o *text.Options) { o.MarkerSize = 0 },
			wantOpt:    "MarkerSize",
		},
		{
			name:       "negative_marker_size",
			mutateOpts: func(o *text.Options) { o.MarkerSize = -5 },
			wantOpt:    "MarkerSize",
		},
		{
			name:       "marker_size_exceeding_int32",
			mutateOpts: func(o *text.Options) { o.MarkerSize = math.MaxInt32 + 1 },
			wantOpt:    "MarkerSize",
		},
		{
			name:       "invalid_favor_resolver",
			mutateOpts: func(o *text.Options) { o.Resolver = text.FavorResolver(text.Favor(99)) },
			wantOpt:    "Favor",
		},
		{
			name: "static_attributes_marker_size_overflow_with_extra",
			mutateOpts: func(o *text.Options) {
				o.Attributes = text.StaticAttributes(text.PathAttributes{MarkerSize: math.MaxInt32})
			},
			req:     text.Request{Path: "a.txt", ExtraMarkerSize: 2},
			wantOpt: "MarkerSize",
		},
		{
			name:    "negative_extra_marker_size",
			req:     text.Request{Path: "a.txt", ExtraMarkerSize: -1},
			wantOpt: "ExtraMarkerSize",
		},
		{
			name:       "overflow_extra_marker_size",
			mutateOpts: func(o *text.Options) { o.MarkerSize = 10 },
			req:        text.Request{Path: "a.txt", ExtraMarkerSize: math.MaxInt32 - 9},
			wantOpt:    "ExtraMarkerSize",
		},
		{
			name:    "negative_depth",
			req:     text.Request{Path: "a.txt", Depth: -1},
			wantOpt: "Depth",
		},
		{
			name:    "inner_true_depth_zero",
			req:     text.Request{Path: "a.txt", Inner: true, Depth: 0},
			wantOpt: "Inner",
		},
		{
			name:    "inner_false_depth_positive",
			req:     text.Request{Path: "a.txt", Inner: false, Depth: 1},
			wantOpt: "Inner",
		},
		{
			name:       "zero_initialized_driver_set",
			mutateOpts: func(o *text.Options) { o.Drivers = &text.DriverSet{} },
			wantOpt:    "Drivers",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := text.DefaultOptions()
			if tc.mutateOpts != nil {
				tc.mutateOpts(&opts)
			}
			req := tc.req
			if req.Path == "" {
				req.Path = "f.txt"
			}
			// Invalid options MUST precede cancellation (REQ-merge-content-precedence).
			_, err := text.Merge(cctx, opts, req)
			if !errors.Is(err, text.ErrInvalidMergeOptions) {
				t.Fatalf("Merge(cancelled) err = %v, want ErrInvalidMergeOptions", err)
			}
			var optErr *text.InvalidMergeOptionsError
			if !errors.As(err, &optErr) || optErr.Option != tc.wantOpt {
				t.Fatalf("InvalidMergeOptionsError = %+v, want Option=%q", optErr, tc.wantOpt)
			}
		})
	}
}
