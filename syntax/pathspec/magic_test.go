package pathspec_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseLongAndShortMagic(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-long-magic",
		"REQ-pathspec-bare-attr",
		"REQ-pathspec-short-magic",
		"REQ-pathspec-colon",
		"REQ-pathspec-colon-combined",
		"REQ-pathspec-attribute-syntax",
		"REQ-pathspec-parse-success",
	)

	// Long magic combinations, repeated words, empty words, bare attr, and
	// escaped ',' and ')' inside attr values (REQ-pathspec-long-magic,
	// REQ-pathspec-bare-attr, REQ-pathspec-attribute-syntax).
	ps := mustParse(t, "dir", pathspec.ScopeWholeTree,
		":()plain.txt",
		":(,,top,top,icase,glob,,)src/**/*.go",
		":(literal,exclude)*?.bak",
		":(attr)bare_attr.txt",
		":(attr:   )space_only_attr.txt",
		`:(attr:text -bin !unset v=a\,b_1-2)escaped.txt`,
	)

	items := ps.Items()
	if len(items) != 6 {
		t.Fatalf("len(items) = %d, want 6", len(items))
	}
	if items[0].Match != "dir/plain.txt" || items[0].PrefixLen != 4 {
		t.Fatalf("items[0] = %+v", items[0])
	}
	if !items[1].FromTop || !items[1].CaseFold || items[1].Mode != pathspec.PatternGlob || items[1].Match != "src/**/*.go" {
		t.Fatalf("items[1] = %+v", items[1])
	}
	if items[2].Mode != pathspec.PatternLiteral || !items[2].Exclude || items[2].NoWildcardLen != len(items[2].Match) {
		t.Fatalf("items[2] = %+v", items[2])
	}
	if len(items[3].Attrs) != 0 || len(items[4].Attrs) != 0 {
		t.Fatalf("bare attr and all-space attr must have 0 predicates: %+v, %+v", items[3].Attrs, items[4].Attrs)
	}
	if len(items[5].Attrs) != 4 || items[5].Attrs[3].Value != "a,b_1-2" {
		t.Fatalf("items[5].Attrs = %+v", items[5].Attrs)
	}

	// Short magic: :/, :!, :^, sole :, combined :, ::name, and non-magic after :
	// (REQ-pathspec-short-magic, REQ-pathspec-colon, REQ-pathspec-colon-combined).
	shortPS := mustParse(t, "sub", pathspec.ScopeWholeTree,
		":/from_root.txt",
		":!excl1.txt",
		":^excl2.txt",
		":!/:root_excl.txt",
		"::leading_colon_name.txt",
		":*star_pattern.txt",
		":",
	)
	sItems := shortPS.Items()
	if len(sItems) != 7 {
		t.Fatalf("len(sItems) = %d, want 7", len(sItems))
	}
	if !sItems[0].FromTop || sItems[0].Match != "from_root.txt" {
		t.Fatalf("sItems[0] = %+v", sItems[0])
	}
	if !sItems[1].Exclude || sItems[1].Match != "sub/excl1.txt" {
		t.Fatalf("sItems[1] = %+v", sItems[1])
	}
	if !sItems[2].Exclude || sItems[2].Match != "sub/excl2.txt" {
		t.Fatalf("sItems[2] = %+v", sItems[2])
	}
	if !sItems[3].Exclude || !sItems[3].FromTop || sItems[3].Match != "root_excl.txt" {
		t.Fatalf("sItems[3] = %+v", sItems[3])
	}
	if sItems[4].Match != "sub/leading_colon_name.txt" {
		t.Fatalf("sItems[4] = %+v, want sub/leading_colon_name.txt", sItems[4])
	}
	if sItems[5].Match != "sub/*star_pattern.txt" {
		t.Fatalf("sItems[5] = %+v, want sub/*star_pattern.txt", sItems[5])
	}
	if sItems[6].Match != "sub/" {
		t.Fatalf("sItems[6] (sole ':') = %+v, want Match=\"sub/\"", sItems[6])
	}

	// Sole ':' at root selects the whole tree (REQ-pathspec-colon).
	colonRoot := mustParse(t, "", pathspec.ScopeWholeTree, ":")
	if how, err := colonRoot.Match(context.Background(), "any/file.txt", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchRecursive {
		t.Fatalf("colonRoot.Match = (%v, %v), want (MatchRecursive, nil)", how, err)
	}

	// ':' combined with other items supplies a positive match under the command
	// prefix while still honoring exclusions (REQ-pathspec-colon-combined).
	colonCombined := mustParse(t, "sub", pathspec.ScopeWholeTree, ":", ":!*.bak")
	if how, err := colonCombined.Match(context.Background(), "sub/keep.txt", diff.SubjectRegular, nil); err != nil || !how.Matched() {
		t.Fatalf("colonCombined.Match(\"sub/keep.txt\") = (%v, %v), want matched", how, err)
	}
	if how, err := colonCombined.Match(context.Background(), "sub/drop.bak", diff.SubjectRegular, nil); err != nil || how.Matched() {
		t.Fatalf("colonCombined.Match(\"sub/drop.bak\") = (%v, %v), want MatchNone", how, err)
	}
	if how, err := colonCombined.Match(context.Background(), "other/keep.txt", diff.SubjectRegular, nil); err != nil || how.Matched() {
		t.Fatalf("colonCombined.Match(\"other/keep.txt\") = (%v, %v), want MatchNone", how, err)
	}
}

func TestParsePrefixNormalization(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-prefix", "REQ-pathspec-prefix-exact", "REQ-pathspec-top")

	// Command prefix normalization with '.' and '..' (REQ-pathspec-prefix, REQ-pathspec-top).
	ps := mustParse(t, "a/b/../c/./", pathspec.ScopeWholeTree,
		"./x/../y.txt",
		"../d/z.txt",
		"..",
		".",
		":(top)nope/../root.txt",
	)
	items := ps.Items()
	if items[0].Match != "a/c/y.txt" || items[0].PrefixLen != 4 {
		t.Fatalf("items[0] = %+v, want Match=\"a/c/y.txt\" PrefixLen=4", items[0])
	}
	if items[1].Match != "a/d/z.txt" || items[1].PrefixLen != 2 {
		t.Fatalf("items[1] = %+v, want Match=\"a/d/z.txt\" PrefixLen=2", items[1])
	}
	if items[2].Match != "a/" || items[2].PrefixLen != 2 {
		t.Fatalf("items[2] = %+v, want Match=\"a/\" PrefixLen=2", items[2])
	}
	if items[3].Match != "a/c/" || items[3].PrefixLen != 4 {
		t.Fatalf("items[3] = %+v, want Match=\"a/c/\" PrefixLen=4", items[3])
	}
	if items[4].Match != "root.txt" || items[4].PrefixLen != 0 {
		t.Fatalf("items[4] = %+v, want Match=\"root.txt\" PrefixLen=0", items[4])
	}

	// Under icase, the command prefix "Sub/" must remain case-sensitive (REQ-pathspec-prefix-exact).
	icasePrefixPS := mustParse(t, "Sub", pathspec.ScopeWholeTree, ":(icase)file.txt")
	pItems := icasePrefixPS.Items()
	if pItems[0].PrefixLen != 4 || pItems[0].Match != "Sub/file.txt" {
		t.Fatalf("pItems[0] = %+v", pItems[0])
	}
	if how, err := icasePrefixPS.Match(context.Background(), "Sub/FILE.TXT", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchExact {
		t.Fatalf("icasePrefixPS.Match(\"Sub/FILE.TXT\") = (%v, %v), want MatchExact", how, err)
	}
	if how, err := icasePrefixPS.Match(context.Background(), "sub/FILE.TXT", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("icasePrefixPS.Match(\"sub/FILE.TXT\") = (%v, %v), want MatchNone", how, err)
	}
}

func TestParseErrorsAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-parse-errors",
		"REQ-pathspec-attribute-syntax",
		"REQ-pathspec-parse-outcomes",
		"REQ-pathspec-parse-error-data",
		"REQ-pathspec-parse-first",
		"REQ-pathspec-cancel-first",
	)

	invalidCases := []struct {
		name      string
		prefix    string
		scope     pathspec.Scope
		item      string
		wantItem  string
		wantValue string
	}{
		{
			name:      "empty item",
			item:      "",
			wantItem:  "",
			wantValue: "",
		},
		{
			name:      "nul byte in item",
			item:      "a\x00b",
			wantItem:  "a\x00b",
			wantValue: "\x00",
		},
		{
			name:      "nul byte in prefix",
			prefix:    "p\x00q",
			item:      "a",
			wantItem:  "p\x00q",
			wantValue: "\x00",
		},
		{
			name:      "absolute prefix",
			prefix:    "/abs",
			item:      "a",
			wantItem:  "/abs",
			wantValue: "/abs",
		},
		{
			name:      "prefix escapes root",
			prefix:    "a/../../b",
			item:      "c",
			wantItem:  "a/../../b",
			wantValue: "a/../../b",
		},
		{
			name:      "unknown scope",
			scope:     pathspec.Scope(77),
			item:      "a",
			wantItem:  "Scope(77)",
			wantValue: "Scope(77)",
		},
		{
			name:      "unterminated long magic",
			item:      ":(top",
			wantItem:  ":(top",
			wantValue: ":(top",
		},
		{
			name:      "unknown long magic word",
			item:      ":(unknown)foo",
			wantItem:  ":(unknown)foo",
			wantValue: "unknown",
		},
		{
			name:      "incompatible literal and glob",
			item:      ":(literal,glob)foo",
			wantItem:  ":(literal,glob)foo",
			wantValue: "literal,glob",
		},
		{
			name:      "unimplemented short magic",
			item:      ":@foo",
			wantItem:  ":@foo",
			wantValue: "@",
		},
		{
			name:      "empty attr colon",
			item:      ":(attr:)foo",
			wantItem:  ":(attr:)foo",
			wantValue: "attr:",
		},
		{
			name:      "duplicate attr clauses",
			item:      ":(attr:a,attr:b)foo",
			wantItem:  ":(attr:a,attr:b)foo",
			wantValue: "attr:b",
		},
		{
			name:      "invalid attr name",
			item:      ":(attr:--bad)foo",
			wantItem:  ":(attr:--bad)foo",
			wantValue: "--bad",
		},
		{
			name:      "invalid attr value byte",
			item:      ":(attr:k=a/b)foo",
			wantItem:  ":(attr:k=a/b)foo",
			wantValue: "k=a/b",
		},
		{
			name:      "trailing backslash in attr value",
			item:      `:(attr:k=abc\ )foo`,
			wantItem:  `:(attr:k=abc\ )foo`,
			wantValue: `k=abc\`,
		},
		{
			name:      "prefix magic rejected as unknown",
			item:      ":(prefix:2)sub/a",
			wantItem:  ":(prefix:2)sub/a",
			wantValue: "prefix:2",
		},
		{
			name:      "absolute item path",
			item:      "/abs/path",
			wantItem:  "/abs/path",
			wantValue: "/abs/path",
		},
		{
			name:      "item escapes root from prefix",
			prefix:    "sub",
			item:      "../../escape",
			wantItem:  "../../escape",
			wantValue: "../../escape",
		},
		{
			name:      "magic item escapes root from prefix",
			prefix:    "sub",
			item:      ":(icase)../../escape",
			wantItem:  ":(icase)../../escape",
			wantValue: "../../escape",
		},
	}

	// Left-to-right item validation: an earlier prefix-escaping item fails
	// ahead of a later malformed-magic item (REQ-pathspec-parse-error-data).
	if _, orderErr := pathspec.Parse(context.Background(), "sub", pathspec.ScopeWholeTree, "../../escape", ":(unknown)foo"); !errors.Is(orderErr, pathspec.ErrInvalidPathspec) {
		t.Fatalf("Parse multi-item escape order = %v, want ErrInvalidPathspec", orderErr)
	} else {
		var invOrder *pathspec.InvalidPathspecError
		if !errors.As(orderErr, &invOrder) || invOrder.Item != "../../escape" {
			t.Fatalf("Parse multi-item escape order error = %+v, want Item=\"../../escape\"", invOrder)
		}
	}

	// Even with an already-cancelled context, invalid syntax/prefix MUST fail
	// with ErrInvalidPathspec ahead of cancellation (REQ-pathspec-parse-first,
	// REQ-pathspec-parse-error-data).
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pathspec.Parse(cancelCtx, tc.prefix, tc.scope, tc.item)
			if !errors.Is(err, pathspec.ErrInvalidPathspec) {
				t.Fatalf("Parse(%q, %v, %q) = %v, want ErrInvalidPathspec", tc.prefix, tc.scope, tc.item, err)
			}
			var invErr *pathspec.InvalidPathspecError
			if !errors.As(err, &invErr) {
				t.Fatalf("expected *InvalidPathspecError, got %T", err)
			}
			if invErr.Item != tc.wantItem || invErr.Value != tc.wantValue {
				t.Fatalf("InvalidPathspecError = (Item:%q, Value:%q), want (Item:%q, Value:%q)",
					invErr.Item, invErr.Value, tc.wantItem, tc.wantValue)
			}
		})
	}

	// Valid syntax with already-cancelled context fails with context.Canceled
	// (REQ-pathspec-cancel-first, REQ-pathspec-parse-outcomes).
	if _, err := pathspec.Parse(cancelCtx, "sub", pathspec.ScopeWholeTree, "a/b.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Parse valid with cancelled context = %v, want context.Canceled", err)
	}
}

func TestParseNoReadAndMalformedWildcardAccepted(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-parse-no-read", "REQ-pathspec-parse-live")

	// Malformed wildcard expressions must parse without error and simply fail
	// wildcard matching (while still permitting literal equality)
	// (REQ-pathspec-malformed-pattern, REQ-pathspec-literal-first, REQ-pathspec-parse-live).
	ps := mustParse(t, "", pathspec.ScopeWholeTree, "[", ":(glob)[", `a\`, "[[:bogus:]]")
	if how, err := ps.Match(context.Background(), "[", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchExact {
		t.Fatalf("Match(\"[\") = (%v, %v), want (MatchExact, nil)", how, err)
	}
	if how, err := ps.Match(context.Background(), "other", diff.SubjectRegular, nil); err != nil || how != pathspec.MatchNone {
		t.Fatalf("Match(\"other\") = (%v, %v), want (MatchNone, nil)", how, err)
	}

	rapid.Check(t, func(t *rapid.T) {
		pat := rapid.SampledFrom([]string{
			"a/b",
			":(glob)**/*.c",
			":(icase,attr:text)*.md",
			":!vendor/",
			"[unclosed",
		}).Draw(t, "pat")
		got, err := pathspec.Parse(context.Background(), "", pathspec.ScopeWholeTree, pat)
		if err != nil {
			t.Fatalf("Parse(%q) unexpected error: %v", pat, err)
		}
		if len(got.Items()) != 1 {
			t.Fatalf("len(got.Items()) = %d, want 1", len(got.Items()))
		}
	})
}

func TestParseItemAndParseWithCompiler(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-long-magic",
		"REQ-pathspec-short-magic",
		"REQ-pathspec-parse-errors",
		"REQ-pathspec-parse-error-data",
	)

	// Relative '../sibling' parses cleanly via ParseItem because prefix-relative
	// items may ascend within a non-empty command prefix.
	relSpec, err := pathspec.ParseItem("../sibling/*.go")
	if err != nil || relSpec.Path != "../sibling/*.go" || relSpec.FromTop {
		t.Fatalf("ParseItem(\"../sibling/*.go\") = (%+v, %v)", relSpec, err)
	}

	// Top-anchored item escaping the tree root is rejected directly by ParseItem.
	_, err = pathspec.ParseItem(":(top)a/../../escape")
	var invErr *pathspec.InvalidPathspecError
	if !errors.Is(err, pathspec.ErrInvalidPathspec) || !errors.As(err, &invErr) ||
		invErr.Item != ":(top)a/../../escape" || invErr.Value != "a/../../escape" {
		t.Fatalf("ParseItem top escape = %#v", err)
	}

	// Nil context panics as misuse.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic for nil context")
			}
		}()
		var nilCtx context.Context
		_, _ = pathspec.Parse(nilCtx, "", pathspec.ScopeWholeTree, "a")
	}()

	// ParseWithCompiler wires custom GlobCompiler and surfaces nil-matcher failure.
	custom := pattern.GlobCompilerFunc(func(pat string, opts pattern.GlobOptions) (pattern.Matcher, error) {
		return pattern.Func(func(s string) bool {
			return opts.Pathname && opts.CaseFold && strings.HasSuffix(s, ".custom")
		}), nil
	})
	ps, err := pathspec.ParseWithCompiler(context.Background(), "", pathspec.ScopeWholeTree, custom, ":(glob,icase)dir/?*")
	if err != nil {
		t.Fatalf("ParseWithCompiler: %v", err)
	}
	if how, mErr := ps.Match(context.Background(), "DIR/x.custom", diff.SubjectRegular, nil); mErr != nil || how != pathspec.MatchWildcard {
		t.Fatalf("ps.Match = (%v, %v), want (MatchWildcard, nil)", how, mErr)
	}
	if ps.Items()[0].Original != ":(glob,icase)dir/?*" {
		t.Fatalf("CompiledItem.Original = %q, want %q", ps.Items()[0].Original, ":(glob,icase)dir/?*")
	}

	// Verify ToSpec() preserves Original provenance and is safe for concurrent pathspec.New(ps.ToSpec()) reconstruction.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rebuilt, rErr := pathspec.New(ps.ToSpec())
			if rErr != nil {
				t.Errorf("pathspec.New(ps.ToSpec()): %v", rErr)
				return
			}
			if rebuilt.Items()[0].Original != ":(glob,icase)dir/?*" {
				t.Errorf("rebuilt Original = %q, want %q", rebuilt.Items()[0].Original, ":(glob,icase)dir/?*")
			}
		}()
	}
	wg.Wait()

	nilCompiler := pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
		return nil, nil
	})
	_, err = pathspec.ParseWithCompiler(context.Background(), "", pathspec.ScopeWholeTree, nilCompiler, ":(glob)dir/?*", ":(bad")
	if !errors.Is(err, pathspec.ErrInvalidPathspec) || !errors.As(err, &invErr) || invErr.Item != ":(glob)dir/?*" {
		t.Fatalf("ParseWithCompiler(nilCompiler, item0, item1) = %#v, want InvalidPathspecError{Item:\":(glob)dir/?*\"}", err)
	}
}

func TestParsedToSpecRoundTripEquivalenceRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-construction-equivalence",
		"REQ-pathspec-compiled-reuse",
		"REQ-pathspec-value",
		"REQ-pathspec-attribute-source",
		"REQ-pathspec-finite",
	)

	candidateRawItems := []string{
		".",
		":",
		"a",
		"a/b",
		"*.txt",
		":(glob)**/*.txt",
		":(glob)a/*.txt",
		":(literal)*[a].txt",
		":(icase)A/B*",
		":/b/c",
		":!*.bak",
		":^a/x.bak",
		":(glob,exclude)a/**",
		":(attr:text -bin eol=lf)*.txt",
	}

	attrs := attr.MapReader(map[string]map[string]attr.State{
		"a/b.txt":    {"text": attr.SetState(), "bin": attr.UnsetState(), "eol": attr.ValueState("lf")},
		"a/b/c.txt":  {"text": attr.SetState(), "bin": attr.UnsetState(), "eol": attr.ValueState("lf")},
		"*[a].txt":   {"text": attr.SetState(), "bin": attr.UnsetState(), "eol": attr.ValueState("lf")},
		"a/*[a].txt": {"text": attr.SetState(), "bin": attr.UnsetState(), "eol": attr.ValueState("lf")},
	})

	subjects := []string{"a", "a/b", "a/b.txt", "a/b/c.txt", "a/x.bak", "b/c", "b/c/d.txt", "*[a].txt", "a/*[a].txt"}
	kinds := []diff.SubjectKind{diff.SubjectRegular, diff.SubjectDirectory, diff.SubjectSubmodule}
	shapes := []diff.Shape{diff.ShapeTopLevel, diff.ShapeFilesOnly, diff.ShapeDirectories}

	rapid.Check(t, func(t *rapid.T) {
		prefix := rapid.SampledFrom([]string{"", "a", "a/b"}).Draw(t, "prefix")
		emptyScope := rapid.SampledFrom([]pathspec.Scope{pathspec.ScopeWholeTree, pathspec.ScopePrefix}).Draw(t, "emptyScope")
		rawItems := rapid.SliceOfN(rapid.SampledFrom(candidateRawItems), 0, 4).Draw(t, "rawItems")

		parsed, err := pathspec.Parse(context.Background(), prefix, emptyScope, rawItems...)
		if err != nil {
			t.Fatalf("pathspec.Parse(%q, %v, %v) failed: %v", prefix, emptyScope, rawItems, err)
		}
		rebuilt, err := pathspec.New(parsed.ToSpec())
		if err != nil {
			t.Fatalf("pathspec.New(parsed.ToSpec()) failed: %v", err)
		}

		selParsed := parsed.SelectorWithAttrs(attrs)
		selRebuilt := rebuilt.SelectorWithAttrs(attrs)
		for _, s := range subjects {
			for _, k := range kinds {
				m1, err1 := parsed.Match(context.Background(), s, k, attrs)
				m2, err2 := rebuilt.Match(context.Background(), s, k, attrs)
				if m1 != m2 || (err1 != nil) != (err2 != nil) {
					t.Fatalf("Match(%q, %v): parsed=(%v, %v) vs rebuilt=(%v, %v)", s, k, m1, err1, m2, err2)
				}
				for _, sh := range shapes {
					sel1, sErr1 := diff.ApplySelector(context.Background(), selParsed, diff.SelectInput{
						Path: s, Kind: k, Shape: sh,
					})
					sel2, sErr2 := diff.ApplySelector(context.Background(), selRebuilt, diff.SelectInput{
						Path: s, Kind: k, Shape: sh,
					})
					if sel1 != sel2 || (sErr1 != nil) != (sErr2 != nil) {
						t.Fatalf("Select(%q, %v, %v): parsed=(%+v, %v) vs rebuilt=(%+v, %v)",
							s, k, sh, sel1, sErr1, sel2, sErr2)
					}
				}
			}
		}
	})
}
