package revision_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestObjectFilterConstructorsAndUnencodable(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-filter-value",
		"REQ-object-walk-filter-construct",
		"REQ-object-walk-sparse-direct",
		"REQ-object-walk-filter-provider",
		"REQ-object-walk-filter-unencodable",
		"REQ-object-walk-filter-adapters",
	)

	var zero revision.ObjectFilter
	if !zero.IsZero() || zero.Kind() != revision.FilterKindNone || zero.Kind().String() != "none" {
		t.Fatalf("zero ObjectFilter = (%v, %v)", zero.IsZero(), zero.Kind())
	}
	if _, err := revision.FormatFilterSpec(zero); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("FormatFilterSpec(zero) = %v, want ErrCapabilityUnavailable", err)
	}

	bn := revision.FilterBlobNone()
	if bn.IsZero() || bn.Kind() != revision.FilterKindBlobNone {
		t.Fatalf("FilterBlobNone = %v", bn.Kind())
	}
	if spec, err := revision.FormatFilterSpec(bn); err != nil || spec != "blob:none" {
		t.Fatalf("FormatFilterSpec(blob:none) = (%q, %v)", spec, err)
	}

	if _, err := revision.FilterBlobLimit(-1); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterBlobLimit(-1) = %v, want ErrInvalidObjectFilter", err)
	}
	bl0, err := revision.FilterBlobLimit(0)
	if err != nil {
		t.Fatalf("FilterBlobLimit(0): %v", err)
	}
	if lim, ok := bl0.BlobLimit(); !ok || lim != 0 {
		t.Fatalf("BlobLimit() = (%d, %v), want (0, true)", lim, ok)
	}
	if spec, err := revision.FormatFilterSpec(bl0); err != nil || spec != "blob:limit=0" {
		t.Fatalf("FormatFilterSpec(blob:limit=0) = (%q, %v)", spec, err)
	}

	if _, err := revision.FilterTreeDepth(-1); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterTreeDepth(-1) = %v, want ErrInvalidObjectFilter", err)
	}
	td2, err := revision.FilterTreeDepth(2)
	if err != nil {
		t.Fatalf("FilterTreeDepth(2): %v", err)
	}
	if d, ok := td2.TreeDepth(); !ok || d != 2 {
		t.Fatalf("TreeDepth() = (%d, %v), want (2, true)", d, ok)
	}
	if spec, err := revision.FormatFilterSpec(td2); err != nil || spec != "tree:2" {
		t.Fatalf("FormatFilterSpec(tree:2) = (%q, %v)", spec, err)
	}

	if _, err := revision.FilterObjectType(object.Kind(99)); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterObjectType(invalid) = %v, want ErrInvalidObjectFilter", err)
	}
	otBlob, err := revision.FilterObjectType(object.KindBlob)
	if err != nil {
		t.Fatalf("FilterObjectType(blob): %v", err)
	}
	if k, ok := otBlob.ObjectType(); !ok || k != object.KindBlob {
		t.Fatalf("ObjectType() = (%v, %v), want (blob, true)", k, ok)
	}
	if spec, err := revision.FormatFilterSpec(otBlob); err != nil || spec != "object:type=blob" {
		t.Fatalf("FormatFilterSpec(object:type=blob) = (%q, %v)", spec, err)
	}

	nullID, _ := object.SHA1.NullID()
	if _, err := revision.FilterSparseBlob(object.ID{}); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterSparseBlob(unset) = %v, want ErrInvalidObjectFilter", err)
	}
	if _, err := revision.FilterSparseBlob(nullID); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterSparseBlob(null) = %v, want ErrInvalidObjectFilter", err)
	}
	blobID := mustHexID(t, object.SHA1, 0x42)
	sb, err := revision.FilterSparseBlob(blobID)
	if err != nil {
		t.Fatalf("FilterSparseBlob: %v", err)
	}
	if sid, ok := sb.SparseBlobID(); !ok || sid != blobID {
		t.Fatalf("SparseBlobID = (%s, %v)", sid, ok)
	}
	if spec, err := revision.FormatFilterSpec(sb); err != nil || spec != "sparse:oid="+blobID.String() {
		t.Fatalf("FormatFilterSpec(sparse:oid) = (%q, %v)", spec, err)
	}

	// Nil and typed-nil SparseSelectionFunc / FilterProviderFunc rejected without reflect.
	if _, err := revision.FilterSparseSelection(nil); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterSparseSelection(nil) = %v, want ErrInvalidObjectFilter", err)
	}
	var nilSelFn revision.SparseSelectionFunc
	if _, err := revision.FilterSparseSelection(nilSelFn); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterSparseSelection(typed-nil func) = %v, want ErrInvalidObjectFilter", err)
	}
	sel := revision.NewSparsePatternSelection(wildmatch.ParsePathPatterns([]byte("*.go\n"), wildmatch.PathPatternOptions{}))
	ss, err := revision.FilterSparseSelection(sel)
	if err != nil {
		t.Fatalf("FilterSparseSelection: %v", err)
	}
	if _, err := revision.FormatFilterSpec(ss); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("FormatFilterSpec(SparseSelection) = %v, want ErrCapabilityUnavailable", err)
	}

	if _, err := revision.FilterCustom(nil); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterCustom(nil) = %v, want ErrInvalidObjectFilter", err)
	}
	var nilProvFn revision.FilterProviderFunc
	if _, err := revision.FilterCustom(nilProvFn); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterCustom(typed-nil func) = %v, want ErrInvalidObjectFilter", err)
	}
	cf, err := revision.FilterCustom(revision.FilterProviderFunc(func(_ context.Context, _ object.Reader, _ bool) (revision.FilterSession, error) {
		return revision.FilterSessionFunc(func(_ context.Context, _ revision.FilterEvent) (revision.FilterDecision, error) {
			return revision.FilterDecision{Emit: true, MarkSeen: true}, nil
		}), nil
	}))
	if err != nil {
		t.Fatalf("FilterCustom: %v", err)
	}
	if _, err := revision.FormatFilterSpec(cf); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("FormatFilterSpec(Custom) = %v, want ErrCapabilityUnavailable", err)
	}

	// Combine containing an unencodable subfilter also fails with ErrCapabilityUnavailable.
	combUnencodable, err := revision.FilterCombine(bn, cf)
	if err != nil {
		t.Fatalf("FilterCombine(bn, cf): %v", err)
	}
	if _, err := revision.FormatFilterSpec(combUnencodable); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("FormatFilterSpec(combine with custom) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := revision.FilterCombine(); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterCombine() = %v, want ErrInvalidObjectFilter", err)
	}
	if _, err := revision.FilterCombine(zero); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("FilterCombine(zero) = %v, want ErrInvalidObjectFilter", err)
	}
}

func TestParseAndFormatFilterSpecAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-filter-adapters",
		"REQ-object-walk-blob-limit",
		"REQ-object-walk-sparse-expression",
		"REQ-object-walk-filter-first",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	defOpts := revision.DefaultParseFilterOptions()

	// Invalid filter syntax/values fail BEFORE cancellation (REQ-object-walk-filter-first).
	for _, bad := range []string{
		"",
		"auto",
		"unknown",
		"blob:limit=",
		"blob:limit=-5",
		"blob:limit=k",
		"blob:limit=99999999999999999999g",
		"tree:",
		"tree=-1",
		"tree:-1",
		"object:type=invalid",
		"sparse:path=/etc/passwd",
		"combine:",
		"combine:blob:none+",
		"combine:+blob:none",
		"combine:blob:none+tree:%2",
		"combine:blob:none+tree:%zz",
		"combine:blob:none+tree:%00",
		"combine:blob:none+sparse:oid=HEAD!bad",
	} {
		if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, bad, defOpts); !errors.Is(err, revision.ErrInvalidObjectFilter) {
			t.Fatalf("ParseFilterSpec(%q) on canceled ctx = %v, want ErrInvalidObjectFilter ahead of cancel", bad, err)
		}
	}

	// Binary k/m/g suffixes on decode -> canonical decimal on encode (REQ-object-walk-blob-limit).
	for _, tc := range []struct {
		in   string
		want int64
		wire string
	}{
		{"blob:limit=0", 0, "blob:limit=0"},
		{"blob:limit=512", 512, "blob:limit=512"},
		{"blob:limit=2k", 2048, "blob:limit=2048"},
		{"blob:limit=3K", 3072, "blob:limit=3072"},
		{"blob:limit=4m", 4 * 1024 * 1024, fmt.Sprintf("blob:limit=%d", 4*1024*1024)},
		{"blob:limit=1G", 1024 * 1024 * 1024, fmt.Sprintf("blob:limit=%d", 1024*1024*1024)},
	} {
		f, err := revision.ParseFilterSpec(ctx, object.SHA1, tc.in, defOpts)
		if err != nil {
			t.Fatalf("ParseFilterSpec(%q): %v", tc.in, err)
		}
		got, ok := f.BlobLimit()
		if !ok || got != tc.want {
			t.Fatalf("ParseFilterSpec(%q) BlobLimit = (%d, %v), want %d", tc.in, got, ok, tc.want)
		}
		enc, err := revision.FormatFilterSpec(f)
		if err != nil || enc != tc.wire {
			t.Fatalf("FormatFilterSpec(%q) = (%q, %v), want %q", tc.in, enc, err, tc.wire)
		}
	}

	// Nested combine percent-encoding (+ -> %2b -> %252b).
	bID := mustHexID(t, object.SHA256, 0x55)
	f1, _ := revision.FilterBlobLimit(1024)
	f2, _ := revision.FilterTreeDepth(3)
	inner, err := revision.FilterCombine(f1, f2)
	if err != nil {
		t.Fatal(err)
	}
	f3, _ := revision.FilterSparseBlob(bID)
	outer, err := revision.FilterCombine(inner, f3)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := revision.FormatFilterSpec(outer)
	if err != nil {
		t.Fatalf("FormatFilterSpec(nested combine): %v", err)
	}
	wantWire := "combine:combine:blob:limit=1024%2btree:3+sparse:oid=" + bID.String()
	if wire != wantWire {
		t.Fatalf("nested combine wire = %q, want %q", wire, wantWire)
	}
	reparsed, err := revision.ParseFilterSpec(ctx, object.SHA256, wire, defOpts)
	if err != nil {
		t.Fatalf("ParseFilterSpec(nested combine): %v", err)
	}
	rewire, err := revision.FormatFilterSpec(reparsed)
	if err != nil || rewire != wantWire {
		t.Fatalf("re-encoded nested combine = (%q, %v), want %q", rewire, err, wantWire)
	}

	// Native hex sparse:oid resolution, form restrictions, and missing dependency ahead of cancel.
	hex40 := mustHexID(t, object.SHA1, 0x77).String()
	fHex, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid="+hex40, revision.ParseFilterOptions{
		AllowedForms: revision.FormFullID,
	})
	if err != nil {
		t.Fatalf("ParseFilterSpec(native hex40): %v", err)
	}
	if sid, ok := fHex.SparseBlobID(); !ok || sid.String() != hex40 {
		t.Fatalf("SparseBlobID = (%s, %v), want %s", sid, ok, hex40)
	}

	// Refusing FormFullID fails with ErrFormRefused ahead of cancel.
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid="+hex40, revision.ParseFilterOptions{
		AllowedForms: revision.FormTreePath,
	}); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("disallowed FormFullID = %v, want ErrFormRefused ahead of cancel", err)
	}

	// Non-hex expressions without BlobResolver fail with ErrFormRefused when
	// AllowedForms == 0 and ErrMissingDependency when AllowedForms != 0, ahead of cancel.
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid=HEAD:sp", revision.ParseFilterOptions{}); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("HEAD:sp with AllowedForms=0 = %v, want ErrFormRefused", err)
	}
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid=HEAD:sp", revision.ParseFilterOptions{
		AllowedForms: revision.FormTreePath | revision.FormReferenceName,
	}); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("HEAD:sp without BlobResolver = %v, want ErrMissingDependency", err)
	}
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid=:sp", revision.ParseFilterOptions{
		AllowedForms: revision.FormIndexPath,
	}); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf(":sp without BlobResolver = %v, want ErrMissingDependency", err)
	}
	// Full-hex expression when FormFullID is refused and FormReferenceName is admitted
	// requires BlobResolver (ErrMissingDependency ahead of cancel).
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid="+hex40, revision.ParseFilterOptions{
		AllowedForms: revision.FormReferenceName,
	}); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("hex40 with FormReferenceName only and nil BlobResolver = %v, want ErrMissingDependency", err)
	}

	// Custom non-vanilla expression syntax passes straight through to BlobResolver
	// without Tier 1 imposing vanilla Git revision grammar!
	customBlob := mustHexID(t, object.SHA1, 0x91)
	customFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=db://workspace/default#v2", revision.ParseFilterOptions{
		AllowedForms: revision.FormAll,
		BlobResolver: revision.BlobExpressionResolverFunc(func(_ context.Context, _ object.Format, expr string, _ revision.FormCategory) (revision.BlobExpressionResult, error) {
			if expr != "db://workspace/default#v2" {
				t.Fatalf("unexpected custom expr %q", expr)
			}
			return revision.BlobExpressionResult{ID: customBlob, Kind: object.KindBlob, KindKnown: true}, nil
		}),
	})
	if err != nil {
		t.Fatalf("ParseFilterSpec(custom non-vanilla expr): %v", err)
	}
	if gotID, ok := customFilter.SparseBlobID(); !ok || gotID != customBlob {
		t.Fatalf("custom SparseBlobID = (%s, %v), want %s", gotID, ok, customBlob)
	}

	// Custom BlobExpressionResolver resolving to non-blob fails with ErrInvalidObjectFilter,
	// whereas expression errors (ErrUnknownRevision, ErrAmbiguousID) are preserved.
	if _, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=HEAD", revision.ParseFilterOptions{
		AllowedForms: revision.FormAll,
		BlobResolver: revision.BlobExpressionResolverFunc(func(_ context.Context, _ object.Format, _ string, _ revision.FormCategory) (revision.BlobExpressionResult, error) {
			return revision.BlobExpressionResult{
				ID:        mustHexID(t, object.SHA1, 0x88),
				Kind:      object.KindCommit,
				KindKnown: true,
			}, nil
		}),
	}); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("sparse:oid resolving to commit = %v, want ErrInvalidObjectFilter", err)
	}

	if _, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=dead", revision.ParseFilterOptions{
		AllowedForms: revision.FormAll,
		BlobResolver: revision.BlobExpressionResolverFunc(func(_ context.Context, _ object.Format, expr string, _ revision.FormCategory) (revision.BlobExpressionResult, error) {
			return revision.BlobExpressionResult{}, &revision.AmbiguousIDError{Prefix: expr}
		}),
	}); !errors.Is(err, revision.ErrAmbiguousID) {
		t.Fatalf("sparse:oid ambiguous = %v, want ErrAmbiguousID", err)
	}

	// FETCH_HEAD:sp with AllowedForms=FormReferenceName|FormTreePath is admitted
	// because FETCH_HEAD can resolve via six-rule reference namespaces (e.g. refs/heads/FETCH_HEAD).
	wantFHBlob := mustHexID(t, object.SHA1, 0x99)
	fhFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=FETCH_HEAD:sp", revision.ParseFilterOptions{
		AllowedForms: revision.FormReferenceName | revision.FormTreePath,
		BlobResolver: revision.BlobExpressionResolverFunc(func(_ context.Context, _ object.Format, expr string, allowed revision.FormCategory) (revision.BlobExpressionResult, error) {
			if expr != "FETCH_HEAD:sp" || allowed != (revision.FormReferenceName|revision.FormTreePath) {
				t.Fatalf("unexpected resolver args (%q, %v)", expr, allowed)
			}
			return revision.BlobExpressionResult{ID: wantFHBlob, Kind: object.KindBlob, KindKnown: true}, nil
		}),
	})
	if err != nil {
		t.Fatalf("ParseFilterSpec(sparse:oid=FETCH_HEAD:sp, FormReferenceName|FormTreePath): %v", err)
	}
	if gotID, ok := fhFilter.SparseBlobID(); !ok || gotID != wantFHBlob {
		t.Fatalf("SparseBlobID = (%s, %v), want %s", gotID, ok, wantFHBlob)
	}

	// Braced searches with interior braces/dots and brace-bearing ref spellings
	// pass through ParseFilterSpec cleanly to BlobResolver.
	for _, expr := range []string{
		"HEAD^{/[{]}:sp",
		"HEAD^{/bug{1,2}}:sp",
		"HEAD^{/bug{1,2}: details}",
		"HEAD^{/bug{1,2}: details}~0",
		"HEAD^{/}..fix}",
		"HEAD^{/[}]..fix}",
		"HEAD^{/[}]..fix}:sp",
		"HEAD^{/a}^-1}",
		"rel-{1}:sp",
		"rel-{1}@{0}",
		"rel-{1}@{u}",
	} {
		gotExpr := ""
		fBrace, bErr := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid="+expr, revision.ParseFilterOptions{
			AllowedForms: revision.FormAll,
			BlobResolver: revision.BlobExpressionResolverFunc(func(_ context.Context, _ object.Format, raw string, _ revision.FormCategory) (revision.BlobExpressionResult, error) {
				gotExpr = raw
				return revision.BlobExpressionResult{ID: wantFHBlob, Kind: object.KindBlob, KindKnown: true}, nil
			}),
		})
		if bErr != nil || gotExpr != expr {
			t.Fatalf("ParseFilterSpec(sparse:oid=%s) = (%+v, %v), resolver saw %q", expr, fBrace, bErr, gotExpr)
		}
	}
}

type checkedBlobResolverStub struct {
	check   func(format object.Format, expr string, allowed revision.FormCategory) error
	resolve func(ctx context.Context, format object.Format, expr string, allowed revision.FormCategory) (revision.BlobExpressionResult, error)
}

func (s checkedBlobResolverStub) CheckBlobExpression(format object.Format, expr string, allowed revision.FormCategory) error {
	if s.check != nil {
		return s.check(format, expr, allowed)
	}
	return nil
}

func (s checkedBlobResolverStub) ResolveBlobExpression(ctx context.Context, format object.Format, expr string, allowed revision.FormCategory) (revision.BlobExpressionResult, error) {
	return s.resolve(ctx, format, expr, allowed)
}

func TestParseFilterSpecAllowlistPreCancelAndZeroHex(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-sparse-expression",
		"REQ-object-walk-filter-first",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	hex40 := mustHexID(t, object.SHA1, 0x33).String()

	// 1. Valid specs check ctx.Err() once pre-cancellation checks pass, including
	// "blob:none" and native full-hex "sparse:oid=<hex>".
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "blob:none", revision.DefaultParseFilterOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("ParseFilterSpec(blob:none) on canceled ctx = %v, want context.Canceled", err)
	}
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid="+hex40, revision.ParseFilterOptions{
		AllowedForms: revision.FormFullID,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ParseFilterSpec(native hex) on canceled ctx = %v, want context.Canceled", err)
	}

	// 2. Empty or NUL-containing sparse:oid expression fails with ErrInvalidExpression ahead of cancel.
	for _, bad := range []string{"sparse:oid=", "sparse:oid=HEAD\x00"} {
		if bad == "sparse:oid=HEAD\x00" {
			if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, bad, revision.DefaultParseFilterOptions()); !errors.Is(err, revision.ErrInvalidObjectFilter) {
				t.Fatalf("NUL filter %q = %v, want ErrInvalidObjectFilter", bad, err)
			}
			continue
		}
		if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, bad, revision.DefaultParseFilterOptions()); !errors.Is(err, revision.ErrInvalidExpression) {
			t.Fatalf("empty sparse:oid %q = %v, want ErrInvalidExpression", bad, err)
		}
	}

	// 3. Combine tree validates syntax, BlobExpressionChecker preconditions, and
	// missing-dependency across ALL subfilters BEFORE checking ctx.Err() and BEFORE
	// invoking ResolveBlobExpression on earlier subfilters!
	resolverCalls := 0
	checkingResolver := checkedBlobResolverStub{
		check: func(_ object.Format, expr string, allowed revision.FormCategory) error {
			if strings.Contains(expr, "~") && !allowed.Has(revision.FormAncestorStep) {
				return &revision.FormRefusedError{
					Expression: expr,
					Operand:    expr,
					Form:       "ancestor-step",
					Categories: revision.FormAncestorStep,
				}
			}
			return nil
		},
		resolve: func(_ context.Context, _ object.Format, _ string, _ revision.FormCategory) (revision.BlobExpressionResult, error) {
			resolverCalls++
			return revision.BlobExpressionResult{ID: mustHexID(t, object.SHA1, 0x55), Kind: object.KindBlob, KindKnown: true}, nil
		},
	}
	combRefused := "combine:sparse:oid=HEAD+sparse:oid=HEAD%7e1"
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, combRefused, revision.ParseFilterOptions{
		AllowedForms: revision.FormReferenceName,
		BlobResolver: checkingResolver,
	}); !errors.Is(err, revision.ErrFormRefused) {
		t.Fatalf("combine second-subfilter FormRefused = %v, want ErrFormRefused", err)
	}
	if resolverCalls != 0 {
		t.Fatalf("ResolveBlobExpression called %d times before second subfilter failed allowlist", resolverCalls)
	}

	combInvalidSyntax := "combine:sparse:oid=HEAD+blob:limit=-1"
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, combInvalidSyntax, revision.ParseFilterOptions{
		AllowedForms: revision.FormAll,
		BlobResolver: checkingResolver,
	}); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("combine second-subfilter InvalidObjectFilter = %v, want ErrInvalidObjectFilter", err)
	}
	if resolverCalls != 0 {
		t.Fatalf("ResolveBlobExpression called %d times before second subfilter failed syntax", resolverCalls)
	}

	combMissingDep := "combine:sparse:oid=" + hex40 + "+sparse:oid=HEAD"
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, combMissingDep, revision.ParseFilterOptions{
		AllowedForms: revision.FormFullID | revision.FormReferenceName,
	}); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("combine second-subfilter MissingDependency = %v, want ErrMissingDependency", err)
	}

	// BlobResolver sub-dependency error (e.g. missing index on ":sp") is returned
	// ahead of ctx.Err() when BlobResolver is supplied!
	if _, err := revision.ParseFilterSpec(canceledCtx, object.SHA1, "sparse:oid=:sp", revision.ParseFilterOptions{
		AllowedForms: revision.FormAll,
		BlobResolver: revision.BlobExpressionResolverFunc(func(_ context.Context, _ object.Format, expr string, _ revision.FormCategory) (revision.BlobExpressionResult, error) {
			return revision.BlobExpressionResult{}, &revision.MissingDependencyError{
				Expression: expr,
				Operand:    expr,
				Form:       "index-path",
				Dependency: "index",
			}
		}),
	}); !errors.Is(err, revision.ErrMissingDependency) {
		t.Fatalf("BlobResolver MissingDependency on canceled ctx = %v, want ErrMissingDependency", err)
	}

	// 4. Native full-hex 40 zeros (SHA-1) and 64 zeros (SHA-256) return context.Canceled
	// on canceled contexts and ErrInvalidObjectFilter (with Spec populated) on active
	// contexts consistently whether BlobResolver is nil or non-nil!
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		nullID, _ := format.NullID()
		spec := "sparse:oid=" + nullID.String()
		nullResolver := revision.BlobExpressionResolverFunc(func(rCtx context.Context, _ object.Format, _ string, _ revision.FormCategory) (revision.BlobExpressionResult, error) {
			if err := rCtx.Err(); err != nil {
				return revision.BlobExpressionResult{}, err
			}
			return revision.BlobExpressionResult{ID: nullID, Kind: object.KindBlob, KindKnown: true}, nil
		})

		if _, err := revision.ParseFilterSpec(canceledCtx, format, spec, revision.ParseFilterOptions{
			AllowedForms: revision.FormFullID,
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s zero hex on canceled ctx with nil BlobResolver = %v, want context.Canceled", format, err)
		}
		if _, err := revision.ParseFilterSpec(canceledCtx, format, spec, revision.ParseFilterOptions{
			AllowedForms: revision.FormFullID,
			BlobResolver: nullResolver,
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s zero hex on canceled ctx with non-nil BlobResolver = %v, want context.Canceled", format, err)
		}

		for _, resolver := range []revision.BlobExpressionResolver{nil, nullResolver} {
			_, err := revision.ParseFilterSpec(ctx, format, spec, revision.ParseFilterOptions{
				AllowedForms: revision.FormFullID,
				BlobResolver: resolver,
			})
			var invErr *revision.InvalidObjectFilterError
			if !errors.As(err, &invErr) || invErr.Spec != spec {
				t.Fatalf("%s zero hex (resolver=%v) = %#v, want InvalidObjectFilterError{Spec:%q}", format, resolver != nil, err, spec)
			}
		}
	}
}

func TestFiltersBehaviorInObjectWalk(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-filter-none",
		"REQ-object-walk-provided",
		"REQ-object-walk-blob-none",
		"REQ-object-walk-blob-limit",
		"REQ-object-walk-tree-depth",
		"REQ-object-walk-depth-revisit",
		"REQ-object-walk-type",
		"REQ-object-walk-sparse",
		"REQ-object-walk-sparse-direct-evaluation",
		"REQ-object-walk-sparse-direct-evidence",
		"REQ-object-walk-sparse-source",
		"REQ-object-walk-combine",
		"REQ-object-walk-filter-native",
		"REQ-object-walk-omitted",
		"REQ-object-walk-omitted-type",
		"REQ-object-walk-state",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// Commit 1: base commit without shared subtree.
	c1 := makeCommit(t, store, 100, nil, commitOpts{
		files: map[string]string{
			"base": "base-only",
		},
	})
	// Commit 2: shallow occurrence of the exact same subtree {"leaf": "hello"} at "shared/leaf"!
	// Because WalkObjects traverses c2 (newer) then c1 (older), let's ALSO create c3
	// where c3 has "deep/shared/leaf" (encountered FIRST at depth 2) and parent c2
	// has "shared/leaf" (encountered SECOND at depth 1)!
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, commitOpts{
		files: map[string]string{
			"shared/leaf": "hello",
			"small":       "hi",
		},
	})
	c3 := makeCommit(t, store, 300, []object.Commit{c2}, commitOpts{
		files: map[string]string{
			"a/b/shared/leaf": "hello",
			"big":             "0123456789",
			"small":           "hi",
		},
	})

	sharedRes, err := revision.LookupTreePath(ctx, mustCommitTree(t, c2), "shared")
	if err != nil {
		t.Fatal(err)
	}
	leafRes, err := revision.LookupTreePath(ctx, mustCommitTree(t, c2), "shared/leaf")
	if err != nil {
		t.Fatal(err)
	}
	bigRes, err := revision.LookupTreePath(ctx, mustCommitTree(t, c3), "big")
	if err != nil {
		t.Fatal(err)
	}
	smallRes, err := revision.LookupTreePath(ctx, mustCommitTree(t, c3), "small")
	if err != nil {
		t.Fatal(err)
	}

	// 1. blob:none omits all filtered blobs WITHOUT opening or looking up blobs on objs!
	track := newTrackingObjectReader(store)
	bnEntries, bnRep, err := revision.CollectObjects(ctx, track, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}},
		Options: revision.ObjectWalkOptions{
			Filter:        revision.FilterBlobNone(),
			ReportOmitted: true,
		},
	})
	if err != nil {
		t.Fatalf("blob:none walk: %v", err)
	}
	for _, e := range bnEntries {
		if e.Kind == object.KindBlob {
			t.Fatalf("blob:none emitted unexpected blob %+v", e)
		}
	}
	for _, bid := range []object.ID{leafRes.ID, bigRes.ID, smallRes.ID} {
		if track.lookups[bid] != 0 || track.sizeReads[bid] != 0 || track.openReads[bid] != 0 {
			t.Fatalf("blob:none touched blob %s (lookups=%d, size=%d, open=%d)", bid, track.lookups[bid], track.sizeReads[bid], track.openReads[bid])
		}
		if !slices.Contains(bnRep.Omitted, bid) {
			t.Fatalf("blob:none Omitted %v missing %s", bnRep.Omitted, bid)
		}
	}

	// 2. Explicit positive blob root bypasses blob:none unless FilterProvidedObjects is true (REQ-object-walk-provided).
	provKeep, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}},
		Roots:   []revision.ExplicitRoot{revision.ExplicitPathRoot(bigRes.ID, object.KindBlob, "big")},
		Options: revision.ObjectWalkOptions{Filter: revision.FilterBlobNone()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsObjectID(provKeep, bigRes.ID) {
		t.Fatalf("explicit positive blob root did not bypass blob:none")
	}
	provFiltered, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}},
		Roots:   []revision.ExplicitRoot{revision.ExplicitPathRoot(bigRes.ID, object.KindBlob, "big")},
		Options: revision.ObjectWalkOptions{
			Filter:                revision.FilterBlobNone(),
			FilterProvidedObjects: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if containsObjectID(provFiltered, bigRes.ID) {
		t.Fatalf("explicit positive blob root bypassed blob:none despite FilterProvidedObjects=true")
	}

	// 3. blob:limit=10 omits size >= 10 ("big" has 10 bytes!) and retains smaller ("hello"=5, "hi"=2).
	lim10, _ := revision.FilterBlobLimit(10)
	limEntries, limRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}},
		Options: revision.ObjectWalkOptions{
			Filter:        lim10,
			ReportOmitted: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if containsObjectID(limEntries, bigRes.ID) || !slices.Contains(limRep.Omitted, bigRes.ID) {
		t.Fatalf("blob:limit=10 failed to omit exact-threshold 10-byte blob")
	}
	if !containsObjectID(limEntries, smallRes.ID) || !containsObjectID(limEntries, leafRes.ID) {
		t.Fatalf("blob:limit=10 omitted smaller blobs")
	}

	// 4. tree:3 depth revisit & deduplication (REQ-object-walk-tree-depth, REQ-object-walk-depth-revisit, REQ-object-walk-omitted):
	// In c3 (visited first), "a/b/shared" is at depth 3 (>= 3: omitted!) and "a/b/shared/leaf" is at depth 4 (omitted!).
	// In c2 (visited second), "shared" is at depth 1 (< 3: accepted!) and "shared/leaf" is at depth 2 (< 3: accepted!).
	// Both must be accepted in final output ONCE and REMOVED from Omitted!
	td3, _ := revision.FilterTreeDepth(3)
	tdEntries, tdRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}, Excludes: []object.Commit{c1}},
		Options: revision.ObjectWalkOptions{
			Filter:        td3,
			ReportOmitted: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if countObjectID(tdEntries, sharedRes.ID) != 1 || countObjectID(tdEntries, leafRes.ID) != 1 {
		t.Fatalf("tree:3 revisit failed: shared count=%d, leaf count=%d", countObjectID(tdEntries, sharedRes.ID), countObjectID(tdEntries, leafRes.ID))
	}
	if slices.Contains(tdRep.Omitted, sharedRes.ID) || slices.Contains(tdRep.Omitted, leafRes.ID) {
		t.Fatalf("subsequently accepted IDs remained in Omitted: %v", tdRep.Omitted)
	}

	// 5. Event-wise combine: differs from independent set intersection! (REQ-object-walk-combine)
	// In c3 -> c2: subfilter 0 accepts trees at depth < 4 on first sight and marks them seen,
	// while subfilter 1 is tree:3: event-wise combine suppresses the shallower revisit in c2
	// because subfilter 0 already marked sharedRes seen.
	markSeenFirstSight, _ := revision.FilterCustom(revision.FilterProviderFunc(func(_ context.Context, _ object.Reader, _ bool) (revision.FilterSession, error) {
		return revision.FilterSessionFunc(func(_ context.Context, ev revision.FilterEvent) (revision.FilterDecision, error) {
			if ev.Situation == revision.FilterSituationEndTree {
				return revision.FilterDecision{}, nil
			}
			// Accept depth < 4, and ALWAYS mark seen on first encounter!
			return revision.FilterDecision{
				Emit:     ev.Depth < 4,
				MarkSeen: true,
			}, nil
		}), nil
	}))
	combEventWise, err := revision.FilterCombine(markSeenFirstSight, td3)
	if err != nil {
		t.Fatal(err)
	}
	combEntries, _, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}, Excludes: []object.Commit{c1}},
		Options: revision.ObjectWalkOptions{Filter: combEventWise},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Under independent intersection, markSeenFirstSight alone accepts sharedRes (depth 3 < 4 in c3)
	// and td3 alone accepts sharedRes (revisited at depth 1 < 3 in c2).
	// Under event-wise combine, in c3 td3 rejects sharedRes (depth 3 >= 3) while markSeenFirstSight marks sharedRes seen;
	// in c2 markSeenFirstSight suppresses sharedRes as already-seen, so combine never emits sharedRes.
	aloneFirst, _, _ := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}, Excludes: []object.Commit{c1}},
		Options: revision.ObjectWalkOptions{Filter: markSeenFirstSight},
	})
	if !containsObjectID(aloneFirst, sharedRes.ID) || !containsObjectID(tdEntries, sharedRes.ID) {
		t.Fatalf("precondition failed: both individual filters must accept sharedRes")
	}
	if containsObjectID(combEntries, sharedRes.ID) {
		t.Fatalf("event-wise combine must suppress sharedRes after subfilter 0 marked it seen on deeper encounter")
	}

	// 6. object:type= reports ZERO omissions alone, while combine: unions subfilters' omissions (REQ-object-walk-omitted-type).
	otTree, _ := revision.FilterObjectType(object.KindTree)
	otEntries, otRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}},
		Options: revision.ObjectWalkOptions{
			Filter:                otTree,
			FilterProvidedObjects: true,
			ReportOmitted:         true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range otEntries {
		if e.Kind != object.KindTree {
			t.Fatalf("object:type=tree with FilterProvidedObjects emitted %v", e.Kind)
		}
	}
	if len(otRep.Omitted) != 0 {
		t.Fatalf("object:type=tree reported omissions %v, want empty", otRep.Omitted)
	}
	combTypeLimit, _ := revision.FilterCombine(otTree, lim10)
	_, combRep, err := revision.CollectObjects(ctx, store, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{c3}},
		Options: revision.ObjectWalkOptions{
			Filter:                combTypeLimit,
			FilterProvidedObjects: true,
			ReportOmitted:         true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(combRep.Omitted, []object.ID{bigRes.ID}) {
		t.Fatalf("combine(object:type=tree, blob:limit=10) Omitted = %v, want [%s]", combRep.Omitted, bigRes.ID)
	}

	// 7. Sparse direct blob, direct SparseSelection (with NO blob in store!), wire sparse:oid,
	// and provisional-omission shared-tree revisit (REQ-object-walk-sparse, REQ-object-walk-sparse-direct-evidence).
	spStore := newMemObjectStore(object.SHA1)
	// Shared subtree {"keep.txt": "k", "drop.txt": "d"} mounted at BOTH "excluded_dir/sub" AND "included_dir/sub"!
	spCommit := makeCommit(t, spStore, 100, nil, commitOpts{
		files: map[string]string{
			"excluded_dir/sub/keep.txt": "same-keep",
			"excluded_dir/sub/drop.txt": "same-drop",
			"included_dir/sub/keep.txt": "same-keep",
			"included_dir/sub/drop.txt": "same-drop",
		},
	})
	keepLookup, err := revision.LookupTreePath(ctx, mustCommitTree(t, spCommit), "included_dir/sub/keep.txt")
	if err != nil {
		t.Fatal(err)
	}
	dropLookup, err := revision.LookupTreePath(ctx, mustCommitTree(t, spCommit), "included_dir/sub/drop.txt")
	if err != nil {
		t.Fatal(err)
	}

	patternBytes := []byte("/included_dir/\n!**/drop.txt\n")
	compiledList := wildmatch.ParsePathPatterns(patternBytes, wildmatch.PathPatternOptions{})
	directSelFilter, err := revision.FilterSparseSelection(revision.NewSparsePatternSelection(compiledList))
	if err != nil {
		t.Fatal(err)
	}
	// Run directSelFilter BEFORE any pattern blob even exists in spStore!
	selOut, selRep, err := revision.CollectObjects(ctx, spStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{spCommit}},
		Options: revision.ObjectWalkOptions{
			Filter:        directSelFilter,
			ReportOmitted: true,
		},
	})
	if err != nil {
		t.Fatalf("FilterSparseSelection without blob: %v", err)
	}
	if !containsObjectID(selOut, keepLookup.ID) || containsObjectID(selOut, dropLookup.ID) {
		t.Fatalf("sparse shared-tree revisit failed: keep=%v drop=%v", containsObjectID(selOut, keepLookup.ID), containsObjectID(selOut, dropLookup.ID))
	}
	if slices.Contains(selRep.Omitted, keepLookup.ID) || !slices.Contains(selRep.Omitted, dropLookup.ID) {
		t.Fatalf("sparse Omitted = %v, want drop=%s only", selRep.Omitted, dropLookup.ID)
	}

	// Now store the pattern blob and verify FilterSparseBlob and ParseFilterSpec("sparse:oid=...") produce identical entries & omissions!
	patBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(patternBytes))
	if err != nil {
		t.Fatal(err)
	}
	spStore.put(patBlob)

	directBlobFilter, err := revision.FilterSparseBlob(patBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	wireBlobFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid="+patBlob.ID().String(), revision.DefaultParseFilterOptions())
	if err != nil {
		t.Fatal(err)
	}
	sparseParser := wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions())

	// Missing SparsePatternParser fails preflight with object.ErrCapabilityUnavailable BEFORE ctx.Err() or object reads, including inside CombineFilters!
	canceledSparseCtx, cancelSparse := context.WithCancel(ctx)
	cancelSparse()
	combSparse, err := revision.FilterCombine(revision.FilterBlobNone(), directBlobFilter)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []revision.ObjectFilter{directBlobFilter, combSparse} {
		if _, _, wErr := revision.CollectObjects(canceledSparseCtx, spStore, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{Starts: []object.Commit{spCommit}},
			Options: revision.ObjectWalkOptions{Filter: f},
		}); !errors.Is(wErr, object.ErrCapabilityUnavailable) {
			t.Fatalf("missing SparsePatternParser on canceled ctx = %v, want object.ErrCapabilityUnavailable", wErr)
		}
	}

	for _, f := range []revision.ObjectFilter{directBlobFilter, wireBlobFilter} {
		gotOut, gotRep, wErr := revision.CollectObjects(ctx, spStore, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{Starts: []object.Commit{spCommit}},
			Options: revision.ObjectWalkOptions{
				Filter:              f,
				SparsePatternParser: sparseParser,
				ReportOmitted:       true,
			},
		})
		if wErr != nil {
			t.Fatal(wErr)
		}
		if !slices.Equal(gotOut, selOut) || !slices.Equal(gotRep.Omitted, selRep.Omitted) {
			t.Fatalf("direct/wire sparse blob output differed from SparseSelection: got (%v, %v), want (%v, %v)", gotOut, gotRep.Omitted, selOut, selRep.Omitted)
		}
	}

	// Sparse blob pointing to a tree fails with ErrInvalidObjectFilter, and missing sparse blob fails with ErrNotFound (never reading host files!).
	nonBlobFilter, _ := revision.FilterSparseBlob(mustCommitTree(t, spCommit).ID())
	if _, _, err := revision.CollectObjects(ctx, spStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{spCommit}},
		Options: revision.ObjectWalkOptions{Filter: nonBlobFilter, SparsePatternParser: sparseParser},
	}); !errors.Is(err, revision.ErrInvalidObjectFilter) {
		t.Fatalf("sparse:oid pointing to tree = %v, want ErrInvalidObjectFilter", err)
	}
	missingPatFilter, _ := revision.FilterSparseBlob(mustHexID(t, object.SHA1, 0xfe))
	if _, _, err := revision.CollectObjects(ctx, spStore, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{spCommit}},
		Options: revision.ObjectWalkOptions{Filter: missingPatFilter, SparsePatternParser: sparseParser},
	}); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("missing sparse pattern blob = %v, want ErrNotFound", err)
	}

	// 8. Concurrent reuse of a single ObjectFilter across parallel walks (REQ-object-walk-state).
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, rep, gErr := revision.CollectObjects(ctx, spStore, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{Starts: []object.Commit{spCommit}},
				Options: revision.ObjectWalkOptions{
					Filter:              directBlobFilter,
					SparsePatternParser: sparseParser,
					ReportOmitted:       true,
				},
			})
			if gErr != nil || !slices.Equal(out, selOut) || !slices.Equal(rep.Omitted, selRep.Omitted) {
				t.Errorf("concurrent ObjectFilter reuse mismatch: err=%v", gErr)
			}
		}()
	}
	wg.Wait()
}

func TestFilterWireRoundTripRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-filter-adapters",
		"REQ-object-walk-combine",
	)

	ctx := context.Background()
	opts := revision.DefaultParseFilterOptions()

	var genFilter func(depth int) *rapid.Generator[revision.ObjectFilter]
	genFilter = func(depth int) *rapid.Generator[revision.ObjectFilter] {
		return rapid.Custom(func(rt *rapid.T) revision.ObjectFilter {
			maxChoice := 4
			if depth < 2 {
				maxChoice = 5
			}
			switch rapid.IntRange(0, maxChoice).Draw(rt, "kind") {
			case 0:
				return revision.FilterBlobNone()
			case 1:
				f, _ := revision.FilterBlobLimit(rapid.Int64Range(0, 1<<20).Draw(rt, "limit"))
				return f
			case 2:
				f, _ := revision.FilterTreeDepth(rapid.IntRange(0, 8).Draw(rt, "depth"))
				return f
			case 3:
				kinds := []object.Kind{object.KindTag, object.KindCommit, object.KindTree, object.KindBlob}
				f, _ := revision.FilterObjectType(kinds[rapid.IntRange(0, len(kinds)-1).Draw(rt, "objKind")])
				return f
			case 4:
				seed := byte(rapid.IntRange(1, 250).Draw(rt, "seed"))
				raw := make([]byte, object.SHA1.RawSize())
				raw[0] = seed
				id, _ := object.IDFromRawBytes(object.SHA1, raw)
				f, _ := revision.FilterSparseBlob(id)
				return f
			default:
				n := rapid.IntRange(1, 3).Draw(rt, "nSubs")
				subs := make([]revision.ObjectFilter, n)
				for i := range subs {
					subs[i] = genFilter(depth+1).Draw(rt, fmt.Sprintf("sub_%d", i))
				}
				f, _ := revision.FilterCombine(subs...)
				return f
			}
		})
	}

	rapid.Check(t, func(rt *rapid.T) {
		orig := genFilter(0).Draw(rt, "filter")
		spec, err := revision.FormatFilterSpec(orig)
		if err != nil {
			rt.Fatalf("FormatFilterSpec: %v", err)
		}
		parsed, err := revision.ParseFilterSpec(ctx, object.SHA1, spec, opts)
		if err != nil {
			rt.Fatalf("ParseFilterSpec(%q): %v", spec, err)
		}
		respec, err := revision.FormatFilterSpec(parsed)
		if err != nil || respec != spec {
			rt.Fatalf("round-trip mismatch: got (%q, %v), want %q", respec, err, spec)
		}
	})
}

func mustCommitTree(t testing.TB, c object.Commit) object.Tree {
	t.Helper()
	tr, err := c.Tree(context.Background())
	if err != nil {
		t.Fatalf("c.Tree: %v", err)
	}
	return tr
}

func containsObjectID(entries []revision.ObjectWalkEntry, id object.ID) bool {
	return countObjectID(entries, id) > 0
}

func countObjectID(entries []revision.ObjectWalkEntry, id object.ID) int {
	n := 0
	for _, e := range entries {
		if e.ID == id {
			n++
		}
	}
	return n
}
