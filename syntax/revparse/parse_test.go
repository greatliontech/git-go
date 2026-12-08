package revparse_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseGrammarOperatorsBindingAndSelectors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-parse",
		"REQ-revision-grammar",
		"REQ-revision-parse-binding",
		"REQ-revision-search-braces",
		"REQ-revision-form-categories",
		"REQ-revision-no-options",
		"REQ-revision-value",
		"REQ-revision-id-length",
		"REQ-revision-adapter-scope",
		"REQ-revision-date-context",
	)

	validCases := []struct {
		input    string
		format   object.Format
		isRange  bool
		wantCats revision.FormCategory
		wantDeps revparse.Dependency
	}{
		{
			input:    strings.Repeat("a", 40),
			format:   object.SHA1,
			wantCats: revision.FormFullID | revision.FormReferenceName,
			wantDeps: revparse.DepReferences,
		},
		{
			input:    strings.Repeat("a", 41), // Overlong hex is reference-name only (REQ-revision-id-length).
			format:   object.SHA1,
			wantCats: revision.FormReferenceName,
			wantDeps: revparse.DepReferences,
		},
		{
			input:    strings.Repeat("b", 64),
			format:   object.SHA256,
			wantCats: revision.FormFullID | revision.FormReferenceName,
			wantDeps: revparse.DepReferences,
		},
		{
			input:    "cafe",
			format:   object.SHA1,
			wantCats: revision.FormShortID | revision.FormReferenceName,
			wantDeps: revparse.DepObjects | revparse.DepReferences,
		},
		{
			input:    "@",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName,
			wantDeps: revparse.DepReferences,
		},
		{
			input:    "FETCH_HEAD",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName,
			wantDeps: revparse.DepOperationNames | revparse.DepReferences,
		},
		{
			input:    "v1.2-3-gdeadbeef",
			format:   object.SHA1,
			wantCats: revision.FormReferenceName | revision.FormDescribeSpelling,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "@{-1}@{u}@{0}",
			format:   object.SHA1,
			wantCats: revision.FormReferenceHistory | revision.FormTracking,
			wantDeps: revparse.DepHistory | revparse.DepTracking | revparse.DepReferences,
		},
		{
			input:    "side@{u}@{0}",
			format:   object.SHA1,
			wantCats: revision.FormReferenceName | revision.FormTracking | revision.FormReferenceHistory,
			wantDeps: revparse.DepReferences | revparse.DepTracking | revparse.DepHistory,
		},
		{
			input:    "main@{UPSTREAM}@{1}",
			format:   object.SHA1,
			wantCats: revision.FormReferenceName | revision.FormTracking | revision.FormReferenceHistory,
			wantDeps: revparse.DepReferences | revparse.DepTracking | revparse.DepHistory,
		},
		{
			input:    "@{u}@{now}",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormTracking | revision.FormReferenceHistory,
			wantDeps: revparse.DepReferences | revparse.DepTracking | revparse.DepHistory | revparse.DepDateParser,
		},
		{
			input:    "main@{100000000}", // >= 100_000_000 requires NO DateParser (REQ-revision-date-context).
			format:   object.SHA1,
			wantCats: revision.FormReferenceName | revision.FormReferenceHistory,
			wantDeps: revparse.DepReferences | revparse.DepHistory,
		},
		{
			input:    "main@{u}~1^2^{tree}:dir/a..b^!", // Path colon consumes all remaining bytes (REQ-revision-parse-binding).
			format:   object.SHA1,
			wantCats: revision.FormReferenceName | revision.FormTracking | revision.FormAncestorStep | revision.FormParentStep | revision.FormPeeling | revision.FormTreePath,
			wantDeps: revparse.DepReferences | revparse.DepTracking | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/fix: colon}:sub/file.go",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormTreePath,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/bug{1,2}: details}",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/bug{1,2}: details}~0",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormAncestorStep,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[{]}~0",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormAncestorStep,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[{]}~1",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormAncestorStep,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[{]}:root.txt",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormTreePath,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/bug{1,2}}:root.txt",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormTreePath,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/bug{1,2}..fix}",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/}..fix}",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[}]..fix}",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[}]..fix}:root.txt",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormTreePath,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/a}^-1}",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/bug{1,2}^!}",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/bug{1,2}}:path",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormTreePath,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/a}:b}",
			format:   object.SHA1,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "rel-{1}",
			format:   object.SHA1,
			wantCats: revision.FormReferenceName,
			wantDeps: revparse.DepReferences,
		},
		{
			input:    "refs/heads/rel-{1}",
			format:   object.SHA1,
			wantCats: revision.FormReferenceName,
			wantDeps: revparse.DepReferences,
		},
		{
			input:    "rel-{open",
			format:   object.SHA1,
			wantCats: revision.FormReferenceName,
			wantDeps: revparse.DepReferences,
		},
		{
			input:    "rel-{1}@{0}",
			format:   object.SHA1,
			wantCats: revision.FormReferenceName | revision.FormReferenceHistory,
			wantDeps: revparse.DepReferences | revparse.DepHistory,
		},
		{
			input:    "rel-{1}@{u}",
			format:   object.SHA1,
			wantCats: revision.FormReferenceName | revision.FormTracking,
			wantDeps: revparse.DepReferences | revparse.DepTracking,
		},
		{
			input:    ":/[^{]", // Unbraced :/ allows literal ^{ bytes (REQ-revision-search-braces).
			format:   object.SHA1,
			wantCats: revision.FormMessageSearch,
			wantDeps: revparse.DepObjects | revparse.DepReferences,
		},
		{
			input:    ":/!-wip",
			format:   object.SHA1,
			wantCats: revision.FormMessageSearch,
			wantDeps: revparse.DepObjects | revparse.DepReferences,
		},
		{
			input:    ":/!!bang",
			format:   object.SHA1,
			wantCats: revision.FormMessageSearch,
			wantDeps: revparse.DepObjects | revparse.DepReferences,
		},
		{
			input:    ":2:conflict/file.txt",
			format:   object.SHA1,
			wantCats: revision.FormIndexPath,
			wantDeps: revparse.DepIndex,
		},
		{
			input:    ":4:f",
			format:   object.SHA1,
			wantCats: revision.FormIndexPath,
			wantDeps: revparse.DepIndex,
		},
		{
			input:    "...",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormRange,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "..main",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormRange,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "^main~2",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormReferenceName | revision.FormAncestorStep | revision.FormRange,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "main^@",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormReferenceName | revision.FormParentSet,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "main^!",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormReferenceName | revision.FormParentSet,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "main^-",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormReferenceName | revision.FormParentSet,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "main^-2",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormReferenceName | revision.FormParentSet,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[{]}..HEAD",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormRange,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[{]}...HEAD",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormRange,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[{]}^!",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormParentSet,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[{]}^@",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormParentSet,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[{]}^-1",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormParentSet,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "HEAD^{/[}]..fix}^!",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormParentSet,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
		{
			input:    "^HEAD^{/a}..b}",
			format:   object.SHA1,
			isRange:  true,
			wantCats: revision.FormSpecialName | revision.FormReferenceName | revision.FormMessageSearch | revision.FormRange,
			wantDeps: revparse.DepReferences | revparse.DepObjects,
		},
	}

	for _, tc := range validCases {
		expr, err := revparse.Parse(tc.format, tc.input)
		if err != nil {
			t.Fatalf("Parse(%q) unexpected error: %v", tc.input, err)
		}
		if expr.IsRange() != tc.isRange {
			t.Fatalf("Parse(%q).IsRange() = %v, want %v", tc.input, expr.IsRange(), tc.isRange)
		}
		sp, hasSp := expr.Spelling()
		if !hasSp || sp != tc.input {
			t.Fatalf("Parse(%q).Spelling() = (%q, %v)", tc.input, sp, hasSp)
		}
		if expr.Categories() != tc.wantCats {
			t.Fatalf("Parse(%q).Categories() = %v, want %v", tc.input, expr.Categories(), tc.wantCats)
		}
		deps, dErr := expr.RequiredDependencies(revision.FormAll)
		if dErr != nil || deps != tc.wantDeps {
			t.Fatalf("Parse(%q).RequiredDependencies = (%v, %v), want (%v, nil)", tc.input, deps, dErr, tc.wantDeps)
		}
	}

	// ParseBytes must copy input buffer (REQ-revision-value).
	buf := []byte("HEAD~2")
	parsedBuf, err := revparse.ParseBytes(object.SHA1, buf)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	copy(buf, "main^1")
	if sp, _ := parsedBuf.Spelling(); sp != "HEAD~2" {
		t.Fatalf("ParseBytes mutated with caller buffer: got %q", sp)
	}

	// Invalid selector orders, options, NUL, empty, and braced search `^{` delimiters.
	invalidInputs := []string{
		"",
		"HEAD\x00",
		"--all",
		"-n",
		"..",
		"^",
		"^^HEAD",
		"^HEAD^!",
		"^@",
		"^!",
		"^-",
		"HEAD^-0",
		"HEAD^-abc",
		"HEAD~99999999999999999999",
		"HEAD^99999999999999999999",
		"~1",
		"^{commit}",
		"HEAD^{unknown}",
		"HEAD^{/[^{]}",
		"HEAD^{/!bad}",
		":/!bad",
		":/!",
		"HEAD^{commit}@{0}",
		"@{u}@{u}",
		"@{-1}@{u}@{u}",
		"@{u}@{-1}",
		"@{push}@{-1}",
		"@{-1}@{-1}",
		"@{1}@{u}",
		"main@{1}@{1}",
		"main@{u}@{push}",
		"@{0}@{0}",
		"@{-0}",
		"@{-abc}",
		"@{}",
		"main@{0",
		"main@{0}extra",
		"foo..bar..baz",
		"foo?bar",
		"foo*bar",
		"foo[bar",
		"foo\\bar",
		"foo bar",
		"foo.lock",
		"/leading",
		"trailing/",
		"a//b",
	}
	for _, bad := range invalidInputs {
		expr, pErr := revparse.Parse(object.SHA1, bad)
		if !errors.Is(pErr, revision.ErrInvalidExpression) {
			t.Fatalf("Parse(%q) = (%+v, %v), want ErrInvalidExpression", bad, expr, pErr)
		}
		if !expr.IsZero() {
			t.Fatalf("Parse(%q) returned non-zero partial Expression on error", bad)
		}
	}
}

func TestParseAllowlistFirstPrecedenceAndDateCallback(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-allowlist",
		"REQ-revision-parse-outcomes",
		"REQ-revision-date-context",
		"REQ-revision-truthful",
		"REQ-revision-errors",
	)

	rejectingDP := revparse.DateParserFunc(func(spec string) (int64, error) {
		return 0, errors.New("unparseable date " + spec)
	})
	acceptingDP := revparse.DateParserFunc(func(spec string) (int64, error) {
		if spec == "yesterday" {
			return 1700000000, nil
		}
		return 0, errors.New("unexpected date")
	})

	// When both invalid expression and form refusal apply, form refusal MUST win
	// (REQ-revision-parse-outcomes).
	precedenceCases := []struct {
		input   string
		allowed revision.FormCategory
		dp      revparse.DateParser
	}{
		{input: "..", allowed: revision.FormAll &^ revision.FormRange},
		{input: "..", allowed: revision.FormAll &^ revision.FormSpecialName},
		{input: "HEAD@{bad-date}", allowed: revision.FormAll &^ revision.FormReferenceHistory, dp: rejectingDP},
		{input: "HEAD@{bad-date}", allowed: 0, dp: rejectingDP},
		{input: "HEAD^{bogus}", allowed: revision.FormAll &^ revision.FormPeeling},
		{input: "^{commit}", allowed: revision.FormAll &^ revision.FormPeeling},
		{input: "^{/fix}", allowed: revision.FormAll &^ revision.FormMessageSearch},
		{input: "HEAD^{/[^{]}", allowed: revision.FormAll &^ revision.FormMessageSearch},
		{input: "HEAD^{/[^{]}", allowed: revision.FormAll &^ revision.FormPeeling},
		{input: "HEAD^{/!bad}", allowed: revision.FormAll &^ revision.FormMessageSearch},
		{input: ":/!bad", allowed: revision.FormAll &^ revision.FormMessageSearch},
		{input: "HEAD^-0", allowed: revision.FormAll &^ revision.FormParentSet},
		{input: "@{-0}", allowed: revision.FormAll &^ revision.FormReferenceHistory},
		{input: "main@{u}@{u}", allowed: revision.FormAll &^ revision.FormTracking},
		{input: "HEAD~99999999999999999999", allowed: revision.FormAll &^ revision.FormAncestorStep},
		{input: "^HEAD^!", allowed: revision.FormAll &^ revision.FormParentSet},
	}
	for _, tc := range precedenceCases {
		expr, err := revparse.ParseWithOptions(object.SHA1, tc.input, revparse.ParseOptions{
			AllowedForms: tc.allowed,
			DateParser:   tc.dp,
		})
		if !errors.Is(err, revision.ErrFormRefused) {
			t.Fatalf("ParseWithOptions(%q, allowed=%v) = %v, want ErrFormRefused", tc.input, tc.allowed, err)
		}
		if !expr.IsZero() {
			t.Fatalf("ParseWithOptions(%q) returned non-zero partial value on refusal", tc.input)
		}
		// Under FormAll, the exact same input fails as ErrInvalidExpression.
		if _, errAll := revparse.ParseWithOptions(object.SHA1, tc.input, revparse.ParseOptions{
			AllowedForms: revision.FormAll,
			DateParser:   tc.dp,
		}); !errors.Is(errAll, revision.ErrInvalidExpression) {
			t.Fatalf("ParseWithOptions(%q, FormAll) = %v, want ErrInvalidExpression", tc.input, errAll)
		}
	}

	// Supplied DateParser resolves valid date text at parse time and removes DepDateParser.
	parsedDate, err := revparse.ParseWithOptions(object.SHA1, "main@{yesterday}", revparse.ParseOptions{
		AllowedForms: revision.FormAll,
		DateParser:   acceptingDP,
	})
	if err != nil {
		t.Fatalf("ParseWithOptions(main@{yesterday}): %v", err)
	}
	deps, err := parsedDate.RequiredDependencies(revision.FormAll)
	if err != nil || deps.Has(revparse.DepDateParser) {
		t.Fatalf("resolved date selector still requires DepDateParser: (%v, %v)", deps, err)
	}

	// Invalid format or AllowedForms mask fails cleanly.
	if _, err := revparse.Parse(object.Format(99), "HEAD"); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("Parse(bad format) = %v, want ErrInvalidExpression", err)
	}
	if _, err := revparse.ParseWithOptions(object.SHA1, "HEAD", revparse.ParseOptions{AllowedForms: revision.FormAll | (1 << 20)}); !errors.Is(err, revision.ErrInvalidExpression) {
		t.Fatalf("ParseWithOptions(bad AllowedForms) = %v, want ErrInvalidExpression", err)
	}

	// Valid braced-search expressions with interior braces/dots/carets enforce step
	// restrictions cleanly without inventing range or parent-set forms.
	for _, stepRestricted := range []string{"HEAD^{/[{]}~0", "HEAD^{/[{]}~1", "HEAD^{/bug{1,2}: details}~0"} {
		if _, err := revparse.ParseWithOptions(object.SHA1, stepRestricted, revparse.ParseOptions{
			AllowedForms: revision.FormAll &^ revision.FormAncestorStep,
		}); !errors.Is(err, revision.ErrFormRefused) {
			t.Fatalf("ParseWithOptions(%q, without FormAncestorStep) = %v, want ErrFormRefused", stepRestricted, err)
		}
	}
	for _, noRange := range []string{"HEAD^{/}..fix}", "HEAD^{/[}]..fix}", "HEAD^{/[}]..fix}^!"} {
		if _, err := revparse.ParseWithOptions(object.SHA1, noRange, revparse.ParseOptions{
			AllowedForms: revision.FormAll &^ revision.FormRange,
		}); err != nil {
			t.Fatalf("ParseWithOptions(%q, without FormRange) = %v, want nil", noRange, err)
		}
	}
	if _, err := revparse.ParseWithOptions(object.SHA1, "HEAD^{/a}^-1}", revparse.ParseOptions{
		AllowedForms: revision.FormAll &^ revision.FormParentSet,
	}); err != nil {
		t.Fatalf("ParseWithOptions(HEAD^{/a}^-1}, without FormParentSet) = %v, want nil", err)
	}

	// Exhaustive truthful form-collection across malformed cross-operator inputs:
	// every form actually present triggers ErrFormRefused when excluded, while
	// admitting ONLY the forms actually present yields ErrInvalidExpression
	// (proving zero unpresent forms were invented).
	malformedTruthfulCases := []struct {
		input        string
		admitPresent revision.FormCategory
		refusedMasks []revision.FormCategory
	}{
		{
			input:        "HEAD@{2020~1",
			admitPresent: revision.FormSpecialName | revision.FormReferenceHistory,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormReferenceHistory,
			},
		},
		{
			input:        "HEAD^{commit}@{u}",
			admitPresent: revision.FormSpecialName | revision.FormPeeling | revision.FormTracking,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormPeeling,
				revision.FormAll &^ revision.FormTracking,
			},
		},
		{
			input:        "HEAD^{commit}@{0}",
			admitPresent: revision.FormSpecialName | revision.FormPeeling | revision.FormReferenceHistory,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormPeeling,
				revision.FormAll &^ revision.FormReferenceHistory,
			},
		},
		{
			input:        "HEAD^{/[{]}@{0}",
			admitPresent: revision.FormSpecialName | revision.FormMessageSearch | revision.FormReferenceHistory,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormMessageSearch,
				revision.FormAll &^ revision.FormReferenceHistory,
			},
		},
		{
			input:        "^HEAD^!",
			admitPresent: revision.FormSpecialName | revision.FormRange | revision.FormParentSet,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ revision.FormParentSet,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
			},
		},
		{
			input:        "^HEAD^@",
			admitPresent: revision.FormSpecialName | revision.FormRange | revision.FormParentSet,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ revision.FormParentSet,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
			},
		},
		{
			input:        "^HEAD^-1",
			admitPresent: revision.FormSpecialName | revision.FormRange | revision.FormParentSet,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ revision.FormParentSet,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
			},
		},
		{
			input:        "HEAD^-1~1",
			admitPresent: revision.FormSpecialName | revision.FormParentSet | revision.FormAncestorStep,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormParentSet,
				revision.FormAll &^ revision.FormAncestorStep,
			},
		},
		{
			input:        "HEAD^!~1",
			admitPresent: revision.FormSpecialName | revision.FormParentSet | revision.FormAncestorStep,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormParentSet,
				revision.FormAll &^ revision.FormAncestorStep,
			},
		},
		{
			input:        "HEAD^@~1",
			admitPresent: revision.FormSpecialName | revision.FormParentSet | revision.FormAncestorStep,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormParentSet,
				revision.FormAll &^ revision.FormAncestorStep,
			},
		},
		{
			input:        "HEAD..main..side",
			admitPresent: revision.FormReferenceName | revision.FormRange,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormReferenceName,
				revision.FormAll &^ revision.FormRange,
			},
		},
		{
			input:        "HEAD..main^!",
			admitPresent: revision.FormReferenceName | revision.FormParentSet | revision.FormRange,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormReferenceName,
				revision.FormAll &^ revision.FormParentSet,
				revision.FormAll &^ revision.FormRange,
			},
		},
		{
			input:        "HEAD^{/unclosed",
			admitPresent: revision.FormSpecialName | revision.FormMessageSearch,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormMessageSearch,
			},
		},
		{
			input:        "HEAD^{commit",
			admitPresent: revision.FormSpecialName | revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormPeeling,
			},
		},
		{
			input:        "HEAD~1@{0}",
			admitPresent: revision.FormSpecialName | revision.FormAncestorStep | revision.FormReferenceHistory,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormAncestorStep,
				revision.FormAll &^ revision.FormReferenceHistory,
			},
		},
		{
			input:        "HEAD~1@{u}",
			admitPresent: revision.FormSpecialName | revision.FormAncestorStep | revision.FormTracking,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
				revision.FormAll &^ revision.FormAncestorStep,
				revision.FormAll &^ revision.FormTracking,
			},
		},
		{
			input:        "main@{u",
			admitPresent: revision.FormReferenceName | revision.FormTracking,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormReferenceName,
				revision.FormAll &^ revision.FormTracking,
			},
		},
		{
			input:        "main@{UPSTREAM",
			admitPresent: revision.FormReferenceName | revision.FormTracking,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormReferenceName,
				revision.FormAll &^ revision.FormTracking,
			},
		},
		{
			input:        "@{-1",
			admitPresent: revision.FormReferenceHistory,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormReferenceHistory,
			},
		},
		{
			input:        "main@{u}extra",
			admitPresent: revision.FormReferenceName | revision.FormTracking,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormReferenceName,
				revision.FormAll &^ revision.FormTracking,
			},
		},
		{
			input:        "foo?bar",
			admitPresent: revision.FormReferenceName,
			refusedMasks: []revision.FormCategory{0, revision.FormFullID},
		},
		{
			input:        "foo.lock",
			admitPresent: revision.FormReferenceName,
			refusedMasks: []revision.FormCategory{0, revision.FormFullID},
		},
		{
			input:        "a//b",
			admitPresent: revision.FormReferenceName,
			refusedMasks: []revision.FormCategory{0, revision.FormFullID},
		},
		{
			input:        "foo.lock@{0}",
			admitPresent: revision.FormReferenceName | revision.FormReferenceHistory,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormFullID,
				revision.FormReferenceHistory,
				revision.FormReferenceName,
			},
		},
		{
			input:        "^{",
			admitPresent: revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormPeeling,
			},
		},
		{
			input:        "^{commit",
			admitPresent: revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormPeeling,
			},
		},
		{
			input:        "^{/unclosed",
			admitPresent: revision.FormMessageSearch,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormMessageSearch,
			},
		},
		{
			input:        "^{~1",
			admitPresent: revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormPeeling,
			},
		},
		{
			input:        "^{}~1",
			admitPresent: revision.FormPeeling | revision.FormAncestorStep,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormPeeling,
				revision.FormAll &^ revision.FormAncestorStep,
			},
		},
		{
			input:        "^{commit:path",
			admitPresent: revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormPeeling,
			},
		},
		{
			input:        "HEAD..^{commit",
			admitPresent: revision.FormSpecialName | revision.FormRange | revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormPeeling,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
			},
		},
		{
			input:        "^^{commit",
			admitPresent: revision.FormRange | revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ revision.FormPeeling,
			},
		},
		{
			input:        "^^{commit}",
			admitPresent: revision.FormRange | revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ revision.FormPeeling,
			},
		},
		{
			input:        "^^{/fix}",
			admitPresent: revision.FormRange | revision.FormMessageSearch,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ revision.FormMessageSearch,
			},
		},
		{
			input:        "^^!",
			admitPresent: revision.FormRange | revision.FormParentSet,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ revision.FormParentSet,
			},
		},
		{
			input:        "HEAD..^^{commit",
			admitPresent: revision.FormSpecialName | revision.FormRange | revision.FormPeeling,
			refusedMasks: []revision.FormCategory{
				0,
				revision.FormAll &^ revision.FormPeeling,
				revision.FormAll &^ revision.FormRange,
				revision.FormAll &^ (revision.FormSpecialName | revision.FormReferenceName),
			},
		},
	}

	for _, tc := range malformedTruthfulCases {
		for _, refusedMask := range tc.refusedMasks {
			expr, err := revparse.ParseWithOptions(object.SHA1, tc.input, revparse.ParseOptions{
				AllowedForms: refusedMask,
			})
			if !errors.Is(err, revision.ErrFormRefused) || !expr.IsZero() {
				t.Fatalf("ParseWithOptions(%q, allowed=%v) = (%+v, %v), want ErrFormRefused", tc.input, refusedMask, expr, err)
			}
		}
		for _, admitMask := range []revision.FormCategory{tc.admitPresent, revision.FormAll} {
			expr, err := revparse.ParseWithOptions(object.SHA1, tc.input, revparse.ParseOptions{
				AllowedForms: admitMask,
			})
			if !errors.Is(err, revision.ErrInvalidExpression) || !expr.IsZero() {
				t.Fatalf("ParseWithOptions(%q, allowed=%v) = (%+v, %v), want ErrInvalidExpression", tc.input, admitMask, expr, err)
			}
		}
	}
}

func TestParseAllowlistProperties(t *testing.T) {
	t.Parallel()
	samples := []string{
		"HEAD",
		"@",
		"main",
		"cafe",
		strings.Repeat("1", 40),
		"v1.0-2-g1234",
		"HEAD^2",
		"HEAD~3",
		"HEAD^{tree}",
		"HEAD@{0}",
		"main@{u}",
		"HEAD^{/fix}",
		":/fix",
		":1:file.txt",
		"HEAD:sub/file.txt",
		"main..HEAD",
		"main...HEAD",
		"^main",
		"HEAD^@",
		"HEAD^!",
		"HEAD^-1",
	}
	rapid.Check(t, func(t *rapid.T) {
		in := rapid.SampledFrom(samples).Draw(t, "expr")
		mask := revision.FormCategory(rapid.Uint32Range(0, uint32(revision.FormAll)).Draw(t, "mask"))

		unrestricted, err := revparse.Parse(object.SHA1, in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", in, err)
		}
		wantCheck := unrestricted.CheckAllowed(mask)
		restricted, rErr := revparse.ParseWithOptions(object.SHA1, in, revparse.ParseOptions{AllowedForms: mask})
		if wantCheck == nil {
			if rErr != nil || restricted.IsZero() {
				t.Fatalf("ParseWithOptions(%q, %v) = %v, want nil", in, mask, rErr)
			}
		} else {
			if !errors.Is(rErr, revision.ErrFormRefused) || !restricted.IsZero() {
				t.Fatalf("ParseWithOptions(%q, %v) = (%+v, %v), want ErrFormRefused", in, mask, restricted, rErr)
			}
		}
	})

	tokens := []string{"^", "^{", "{", "}", "~", ":", ".", "..", "...", "/", "@", "@{", "!", "-", "0", "1", "a", "commit", "HEAD"}
	rapid.Check(t, func(t *rapid.T) {
		parts := rapid.SliceOfN(rapid.SampledFrom(tokens), 0, 8).Draw(t, "parts")
		in := strings.Join(parts, "")
		mask := revision.FormCategory(rapid.Uint32Range(0, uint32(revision.FormAll)).Draw(t, "mask"))
		expr, err := revparse.ParseWithOptions(object.SHA1, in, revparse.ParseOptions{AllowedForms: mask})
		if err != nil {
			if !expr.IsZero() {
				t.Fatalf("ParseWithOptions(%q, %v) returned non-zero expr on error %v", in, mask, err)
			}
			if !errors.Is(err, revision.ErrFormRefused) && !errors.Is(err, revision.ErrInvalidExpression) {
				t.Fatalf("ParseWithOptions(%q, %v) unexpected error %v", in, mask, err)
			}
		} else if expr.CheckAllowed(mask) != nil {
			t.Fatalf("ParseWithOptions(%q, %v) succeeded with disallowed form", in, mask)
		}
	})
}
