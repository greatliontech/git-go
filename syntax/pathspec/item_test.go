package pathspec_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDirectConstructionAndMetadata(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-construct", "REQ-pathspec-value")

	if pathspec.ScopeWholeTree.String() != "whole-tree" ||
		pathspec.ScopePrefix.String() != "prefix" ||
		pathspec.Scope(42).String() != "Scope(42)" {
		t.Fatalf("Scope.String() mismatch")
	}
	if pathspec.PatternDefault.String() != "default" ||
		pathspec.PatternLiteral.String() != "literal" ||
		pathspec.PatternGlob.String() != "glob" ||
		pathspec.PatternMode(42).String() != "PatternMode(42)" {
		t.Fatalf("PatternMode.String() mismatch")
	}

	// Direct construction of literal paths containing leading colons, magic
	// lookalikes, and wildcard characters without magic strings or escaping
	// (REQ-pathspec-construct).
	spec := pathspec.Spec{
		Prefix:     "sub/dir",
		EmptyScope: pathspec.ScopePrefix,
		Items: []pathspec.ItemSpec{
			{
				Path:     ":(literal)*?[foo].txt",
				Mode:     pathspec.PatternLiteral,
				CaseFold: true,
				Attrs: []pathspec.AttrPredicate{
					{Name: "text", Mode: attr.Set},
				},
			},
			{
				Path:    "**/*.bak",
				FromTop: true,
				Mode:    pathspec.PatternGlob,
				Exclude: true,
			},
		},
		GlobCompiler: wildmatch.Compiler(),
	}

	ps := mustNew(t, spec)
	if ps.Prefix() != "sub/dir/" {
		t.Fatalf("ps.Prefix() = %q, want \"sub/dir/\"", ps.Prefix())
	}
	if ps.EmptyScope() != pathspec.ScopePrefix {
		t.Fatalf("ps.EmptyScope() = %v, want ScopePrefix", ps.EmptyScope())
	}
	if !ps.HasWildcard() || !ps.HasExclude() || !ps.HasAttrPredicates() {
		t.Fatalf("ps flags = wildcard:%v exclude:%v attrs:%v, want all true",
			ps.HasWildcard(), ps.HasExclude(), ps.HasAttrPredicates())
	}

	attrs := attr.MapReader(map[string]map[string]attr.State{
		"sub/dir/:(literal)*?[FOO].txt": {"text": attr.SetState()},
	})
	how, err := ps.Match(context.Background(), "sub/dir/:(literal)*?[FOO].txt", diff.SubjectRegular, attrs)
	if err != nil || how != pathspec.MatchExact {
		t.Fatalf("Match literal colon/wildcard file = (%v, %v), want (MatchExact, nil)", how, err)
	}

	// Mutating caller's input slices or returned Items() / ToSpec() slices must
	// not mutate the compiled Pathspec (REQ-pathspec-value).
	spec.Items[0].Path = "mutated.txt"
	spec.Items[0].Attrs[0].Name = "mutated"
	itemsCopy := ps.Items()
	itemsCopy[0].Match = "changed"
	itemsCopy[0].Attrs[0].Name = "changed"
	toSpec := ps.ToSpec()
	toSpec.Items[0].Path = "changed"
	toSpec.Items[0].Attrs[0].Name = "changed"

	how2, err := ps.Match(context.Background(), "sub/dir/:(literal)*?[FOO].txt", diff.SubjectRegular, attrs)
	if err != nil || how2 != pathspec.MatchExact {
		t.Fatalf("Match after external mutation = (%v, %v), want (MatchExact, nil)", how2, err)
	}

	// Custom GlobCompiler is used and preserved across ToSpec().
	customCompiler := pattern.GlobCompilerFunc(func(pat string, opts pattern.GlobOptions) (pattern.Matcher, error) {
		return pattern.Func(func(input string) bool {
			return strings.HasSuffix(input, ".custom")
		}), nil
	})
	customPS := mustNew(t, pathspec.Spec{
		Items:        []pathspec.ItemSpec{{Path: "dir/?*", Mode: pathspec.PatternGlob}},
		GlobCompiler: customCompiler,
	})
	customRebuilt := mustNew(t, customPS.ToSpec())
	if howCustom, cErr := customRebuilt.Match(context.Background(), "dir/file.custom", diff.SubjectRegular, nil); cErr != nil || howCustom != pathspec.MatchWildcard {
		t.Fatalf("customRebuilt.Match = (%v, %v), want (MatchWildcard, nil)", howCustom, cErr)
	}

	// Invalid direct construction specifications fail with ErrInvalidPathspec.
	invalidSpecs := []struct {
		name string
		spec pathspec.Spec
	}{
		{
			name: "invalid empty scope",
			spec: pathspec.Spec{EmptyScope: pathspec.Scope(99)},
		},
		{
			name: "invalid prefix escapes root",
			spec: pathspec.Spec{Prefix: "../outside"},
		},
		{
			name: "invalid prefix absolute",
			spec: pathspec.Spec{Prefix: "/abs"},
		},
		{
			name: "invalid prefix nul",
			spec: pathspec.Spec{Prefix: "a\x00b"},
		},
		{
			name: "item nul byte",
			spec: pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "a\x00b"}}},
		},
		{
			name: "invalid pattern mode",
			spec: pathspec.Spec{Items: []pathspec.ItemSpec{{Path: "a", Mode: pathspec.PatternMode(88)}}},
		},
		{
			name: "invalid attr predicate",
			spec: pathspec.Spec{Items: []pathspec.ItemSpec{{
				Path:  "a",
				Attrs: []pathspec.AttrPredicate{{Name: "-bad", Mode: attr.Set}},
			}}},
		},
		{
			name: "from top absolute path",
			spec: pathspec.Spec{
				Items: []pathspec.ItemSpec{{Path: "/a", FromTop: true}},
			},
		},
		{
			name: "from top escapes root",
			spec: pathspec.Spec{
				Items: []pathspec.ItemSpec{{Path: "a/../../b", FromTop: true}},
			},
		},
		{
			name: "relative absolute path",
			spec: pathspec.Spec{
				Items: []pathspec.ItemSpec{{Path: "/a"}},
			},
		},
		{
			name: "relative escapes root",
			spec: pathspec.Spec{
				Prefix: "a",
				Items:  []pathspec.ItemSpec{{Path: "../../b"}},
			},
		},
		{
			name: "nil matcher from glob compiler",
			spec: pathspec.Spec{
				Items: []pathspec.ItemSpec{{Path: "a/?*", Mode: pathspec.PatternGlob}},
				GlobCompiler: pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
					return nil, nil
				}),
			},
		},
	}

	for _, tc := range invalidSpecs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pathspec.New(tc.spec); !errors.Is(err, pathspec.ErrInvalidPathspec) {
				t.Fatalf("New(%+v) = %v, want ErrInvalidPathspec", tc.spec, err)
			}
		})
	}
}

func TestCompiledItemAttrsSliceIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-value")

	predChoices := []pathspec.AttrPredicate{
		{Name: "text", Mode: attr.Set},
		{Name: "binary", Mode: attr.Unset},
		{Name: "custom", Mode: attr.Unspecified},
		{Name: "eol", Mode: attr.Value, Value: "lf"},
	}

	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(1, 3).Draw(rt, "itemCount")
		specItems := make([]pathspec.ItemSpec, count)
		expectedAttrs := make([][]pathspec.AttrPredicate, count)

		for i := range count {
			rawAttrs := rapid.SliceOfN(rapid.SampledFrom(predChoices), 0, 3).Draw(rt, "attrs")
			// Allocate extra capacity to exercise append-into-spare-capacity hazards.
			callerAttrs := make([]pathspec.AttrPredicate, len(rawAttrs), len(rawAttrs)+2)
			copy(callerAttrs, rawAttrs)
			expectedAttrs[i] = slices.Clone(rawAttrs)
			specItems[i] = pathspec.ItemSpec{
				Path:    rapid.SampledFrom([]string{"a.txt", "dir/*.go", "skip.bak"}).Draw(rt, "path"),
				Exclude: rapid.Bool().Draw(rt, "exclude"),
				Attrs:   callerAttrs,
			}
		}

		ps, err := pathspec.New(pathspec.Spec{Items: specItems})
		if err != nil {
			rt.Fatalf("New failed: %v", err)
		}

		// Mutate caller's input Attrs in-place and via append into spare capacity.
		for i := range specItems {
			for j := range specItems[i].Attrs {
				specItems[i].Attrs[j] = pathspec.AttrPredicate{Name: "clobbered", Mode: attr.Value, Value: "x"}
			}
			specItems[i].Attrs = append(specItems[i].Attrs, pathspec.AttrPredicate{Name: "appended", Mode: attr.Set})
		}

		// Mutate first Items() snapshot in-place and via append.
		snap1 := ps.Items()
		for i := range snap1 {
			if !slices.Equal(snap1[i].Attrs, expectedAttrs[i]) {
				rt.Fatalf("snap1[%d].Attrs = %+v, want %+v", i, snap1[i].Attrs, expectedAttrs[i])
			}
			for j := range snap1[i].Attrs {
				snap1[i].Attrs[j] = pathspec.AttrPredicate{Name: "mutated_snap", Mode: attr.Unset}
			}
			snap1[i].Attrs = append(snap1[i].Attrs, pathspec.AttrPredicate{Name: "extra_snap", Mode: attr.Set})
		}

		// Second Items() snapshot and ToSpec() must remain completely untouched.
		snap2 := ps.Items()
		toSpec := ps.ToSpec()
		for i := range snap2 {
			if !slices.Equal(snap2[i].Attrs, expectedAttrs[i]) {
				rt.Fatalf("snap2[%d].Attrs = %+v, want %+v after mutating snap1", i, snap2[i].Attrs, expectedAttrs[i])
			}
			if !slices.Equal(toSpec.Items[i].Attrs, expectedAttrs[i]) {
				rt.Fatalf("toSpec.Items[%d].Attrs = %+v, want %+v", i, toSpec.Items[i].Attrs, expectedAttrs[i])
			}
		}
	})
}

func TestNoPositiveScopeBehavior(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-pathspec-no-positive-scope")

	// Empty pathspec with ScopeWholeTree vs ScopePrefix (REQ-pathspec-no-positive-scope).
	wholeEmpty := mustNew(t, pathspec.Spec{Prefix: "sub", EmptyScope: pathspec.ScopeWholeTree})
	prefixEmpty := mustNew(t, pathspec.Spec{Prefix: "sub", EmptyScope: pathspec.ScopePrefix})

	for _, p := range []string{"root.txt", "sub/in.txt", "other/out.txt"} {
		how, err := wholeEmpty.Match(context.Background(), p, diff.SubjectRegular, nil)
		if err != nil || !how.Matched() {
			t.Fatalf("wholeEmpty.Match(%q) = (%v, %v), want matched", p, how, err)
		}
	}

	if how, err := prefixEmpty.Match(context.Background(), "sub/in.txt", diff.SubjectRegular, nil); err != nil || !how.Matched() {
		t.Fatalf("prefixEmpty.Match(\"sub/in.txt\") = (%v, %v), want matched", how, err)
	}
	if how, err := prefixEmpty.Match(context.Background(), "other/out.txt", diff.SubjectRegular, nil); err != nil || how.Matched() {
		t.Fatalf("prefixEmpty.Match(\"other/out.txt\") = (%v, %v), want MatchNone", how, err)
	}

	// Exclude-only pathspec uses the configured emptyScope (REQ-pathspec-no-positive-scope, REQ-pathspec-positive-union).
	wholeExcludeOnly := mustNew(t, pathspec.Spec{
		Prefix:     "sub",
		EmptyScope: pathspec.ScopeWholeTree,
		Items:      []pathspec.ItemSpec{{Path: "*.bak", Exclude: true}},
	})
	prefixExcludeOnly := mustNew(t, pathspec.Spec{
		Prefix:     "sub",
		EmptyScope: pathspec.ScopePrefix,
		Items:      []pathspec.ItemSpec{{Path: "*.bak", Exclude: true}},
	})

	if how, err := wholeExcludeOnly.Match(context.Background(), "other/ok.txt", diff.SubjectRegular, nil); err != nil || !how.Matched() {
		t.Fatalf("wholeExcludeOnly.Match(\"other/ok.txt\") = (%v, %v), want matched", how, err)
	}
	if how, err := wholeExcludeOnly.Match(context.Background(), "sub/skip.bak", diff.SubjectRegular, nil); err != nil || how.Matched() {
		t.Fatalf("wholeExcludeOnly.Match(\"sub/skip.bak\") = (%v, %v), want MatchNone", how, err)
	}
	if how, err := prefixExcludeOnly.Match(context.Background(), "other/ok.txt", diff.SubjectRegular, nil); err != nil || how.Matched() {
		t.Fatalf("prefixExcludeOnly.Match(\"other/ok.txt\") = (%v, %v), want MatchNone", how, err)
	}
	if how, err := prefixExcludeOnly.Match(context.Background(), "sub/ok.txt", diff.SubjectRegular, nil); err != nil || !how.Matched() {
		t.Fatalf("prefixExcludeOnly.Match(\"sub/ok.txt\") = (%v, %v), want matched", how, err)
	}
	if how, err := prefixExcludeOnly.Match(context.Background(), "sub/skip.bak", diff.SubjectRegular, nil); err != nil || how.Matched() {
		t.Fatalf("prefixExcludeOnly.Match(\"sub/skip.bak\") = (%v, %v), want MatchNone", how, err)
	}
}

func TestConstructionEquivalenceAndConcurrentReuseProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-pathspec-construction-equivalence",
		"REQ-pathspec-compiled-reuse",
		"REQ-pathspec-value",
		"REQ-pathspec-attribute-source",
		"REQ-pathspec-finite",
	)

	candidateItems := []pathspec.ItemSpec{
		{Path: "."},
		{Path: ""},
		{Path: "a"},
		{Path: "a/b"},
		{Path: "*.txt"},
		{Path: "**/*.txt", Mode: pathspec.PatternGlob},
		{Path: "a/*.txt", Mode: pathspec.PatternGlob},
		{Path: "*[a].txt", Mode: pathspec.PatternLiteral},
		{Path: "A/B*", CaseFold: true},
		{Path: "b/c", FromTop: true},
		{Path: "*.bak", Exclude: true},
		{Path: "a/**", Mode: pathspec.PatternGlob, Exclude: true},
		{
			Path: "*.txt",
			Attrs: []pathspec.AttrPredicate{
				{Name: "text", Mode: attr.Set},
				{Name: "bin", Mode: attr.Unset},
				{Name: "eol", Mode: attr.Value, Value: "lf"},
			},
		},
	}

	rapid.Check(t, func(t *rapid.T) {
		prefix := rapid.SampledFrom([]string{"", "a", "a/b"}).Draw(t, "prefix")
		emptyScope := rapid.SampledFrom([]pathspec.Scope{pathspec.ScopeWholeTree, pathspec.ScopePrefix}).Draw(t, "emptyScope")
		items := rapid.SliceOfN(rapid.SampledFrom(candidateItems), 0, 4).Draw(t, "items")

		first, err := pathspec.New(pathspec.Spec{
			Prefix:     prefix,
			EmptyScope: emptyScope,
			Items:      items,
		})
		if err != nil {
			t.Fatalf("New(%q, %v, %+v) failed: %v", prefix, emptyScope, items, err)
		}

		// Reconstruct directly from first.ToSpec() (REQ-pathspec-construction-equivalence).
		rebuilt, err := pathspec.New(first.ToSpec())
		if err != nil {
			t.Fatalf("New(first.ToSpec()) failed: %v", err)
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

		selFirst := first.SelectorWithAttrs(attrs)
		selRebuilt := rebuilt.SelectorWithAttrs(attrs)
		for _, s := range subjects {
			for _, k := range kinds {
				m1, err1 := first.Match(context.Background(), s, k, attrs)
				m2, err2 := rebuilt.Match(context.Background(), s, k, attrs)
				if m1 != m2 || (err1 != nil) != (err2 != nil) {
					t.Fatalf("Match(%q, %v): first=(%v, %v) vs rebuilt=(%v, %v)", s, k, m1, err1, m2, err2)
				}
				for _, sh := range shapes {
					sel1, sErr1 := diff.ApplySelector(context.Background(), selFirst, diff.SelectInput{
						Path: s, Kind: k, Shape: sh,
					})
					sel2, sErr2 := diff.ApplySelector(context.Background(), selRebuilt, diff.SelectInput{
						Path: s, Kind: k, Shape: sh,
					})
					if sel1 != sel2 || (sErr1 != nil) != (sErr2 != nil) {
						t.Fatalf("Select(%q, %v, %v): first=(%+v, %v) vs rebuilt=(%+v, %v)",
							s, k, sh, sel1, sErr1, sel2, sErr2)
					}
				}
			}
		}
	})

	// Concurrent reuse and caller buffer mutation test (REQ-pathspec-compiled-reuse, REQ-pathspec-value).
	buf := []byte("src/**/*.go")
	ps := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{
			{Path: string(buf), Mode: pathspec.PatternGlob, CaseFold: true},
		},
	})
	copy(buf, bytes.Repeat([]byte("X"), len(buf)))

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				how, err := ps.Match(context.Background(), "SRC/pkg/main.GO", diff.SubjectRegular, nil)
				if err != nil || how != pathspec.MatchWildcard {
					t.Errorf("concurrent Match = (%v, %v), want (MatchWildcard, nil)", how, err)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Regression checks for command-prefix + CaseFold and root dot normalization
	// round-tripping through ToSpec() / New() (REQ-pathspec-construction-equivalence,
	// REQ-pathspec-prefix, REQ-pathspec-prefix-exact).
	subPrefixPS := mustNew(t, pathspec.Spec{
		Prefix: "Sub",
		Items:  []pathspec.ItemSpec{{Path: "./file.txt", CaseFold: true}},
	})
	subPrefixRebuilt := mustNew(t, subPrefixPS.ToSpec())
	if len(subPrefixRebuilt.Items()) != 1 ||
		subPrefixRebuilt.Items()[0].Match != "Sub/file.txt" ||
		subPrefixRebuilt.Items()[0].PrefixLen != 4 {
		t.Fatalf("subPrefixRebuilt.Items() = %+v, want Match=\"Sub/file.txt\" PrefixLen=4",
			subPrefixRebuilt.Items())
	}
	for _, subject := range []struct {
		path string
		want pathspec.MatchKind
	}{
		{path: "Sub/FILE.TXT", want: pathspec.MatchExact},
		{path: "sub/FILE.TXT", want: pathspec.MatchNone},
	} {
		how1, err1 := subPrefixPS.Match(context.Background(), subject.path, diff.SubjectRegular, nil)
		how2, err2 := subPrefixRebuilt.Match(context.Background(), subject.path, diff.SubjectRegular, nil)
		if err1 != nil || err2 != nil || how1 != subject.want || how2 != subject.want {
			t.Fatalf("Match(%q): first=(%v, %v) rebuilt=(%v, %v), want %v",
				subject.path, how1, err1, how2, err2, subject.want)
		}
	}

	rootDotPS := mustNew(t, pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "a/./b.txt"}},
	})
	rootDotRebuilt := mustNew(t, rootDotPS.ToSpec())
	if rootDotPS.Items()[0].Match != "a/b.txt" || rootDotRebuilt.Items()[0].Match != "a/b.txt" {
		t.Fatalf("root dot normalization: first=%q rebuilt=%q, want \"a/b.txt\"",
			rootDotPS.Items()[0].Match, rootDotRebuilt.Items()[0].Match)
	}

	// Typed-nil GlobCompilerFunc(nil) and typed-nil pattern.Func(nil) return values must be rejected uniformly.
	var nilGlobFn pattern.GlobCompilerFunc
	if _, err := pathspec.New(pathspec.Spec{GlobCompiler: nilGlobFn}); !errors.Is(err, pathspec.ErrInvalidPathspec) {
		t.Fatalf("New(GlobCompilerFunc(nil) empty items) = %v, want ErrInvalidPathspec", err)
	}
	if _, err := pathspec.ParseWithCompiler(context.Background(), "", pathspec.ScopeWholeTree, nilGlobFn, "dir/literal.go"); !errors.Is(err, pathspec.ErrInvalidPathspec) {
		t.Fatalf("ParseWithCompiler(GlobCompilerFunc(nil) literal) = %v, want ErrInvalidPathspec", err)
	}
	nilMatcherComp := pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
		return pattern.Func(nil), nil
	})
	if _, err := pathspec.New(pathspec.Spec{
		GlobCompiler: nilMatcherComp,
		Items:        []pathspec.ItemSpec{{Path: "dir/?*.go"}},
	}); !errors.Is(err, pathspec.ErrInvalidPathspec) {
		t.Fatalf("New(GlobCompiler returning pattern.Func(nil)) = %v, want ErrInvalidPathspec", err)
	}
}
