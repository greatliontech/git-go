package fsck_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestReferenceCheckSeveritiesAndPolicy(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-verify")

	cases := []struct {
		id   check.ID
		want check.Severity
	}{
		{fsck.CheckBadRefOid, check.SeverityError},
		{fsck.CheckBadHeadTarget, check.SeverityError},
		{fsck.CheckBadReferentName, check.SeverityError},
		{fsck.CheckSymrefTargetIsNotARef, check.SeverityInfo},
		{fsck.CheckBadRefFiletype, check.SeverityError},
		{fsck.CheckBadRefName, check.SeverityError},
		{fsck.CheckBadRefContent, check.SeverityError},
		{fsck.CheckSymlinkRef, check.SeverityInfo},
		{fsck.CheckRefMissingNewline, check.SeverityInfo},
		{fsck.CheckTrailingRefContent, check.SeverityInfo},
		{fsck.CheckEmptyPackedRefsFile, check.SeverityInfo},
		{fsck.CheckBadPackedRefHeader, check.SeverityError},
		{fsck.CheckPackedRefEntryNotTerminated, check.SeverityError},
		{fsck.CheckBadPackedRefEntry, check.SeverityError},
		{fsck.CheckPackedRefUnsorted, check.SeverityError},
		{fsck.CheckBadReftableTableName, check.SeverityWarning},
	}

	gotIDs := fsck.RefBuiltInCheckIDs()
	if len(gotIDs) != len(cases) {
		t.Fatalf("len(RefBuiltInCheckIDs()) = %d, want %d", len(gotIDs), len(cases))
	}
	for _, tc := range cases {
		got, ok := fsck.RefDefaultSeverity(tc.id)
		if !ok || got != tc.want {
			t.Fatalf("RefDefaultSeverity(%q) = (%q, %v), want (%q, true)", tc.id, got, ok, tc.want)
		}
	}

	// unresolvableRefSymlink is not a configurable fsck message ID.
	if _, ok := fsck.RefDefaultSeverity(fsck.CheckUnresolvableRefSymlink); ok {
		t.Fatalf("RefDefaultSeverity(unresolvableRefSymlink) unexpectedly known")
	}
	if _, err := fsck.ResolveRefPolicy(check.Policy{
		Overrides: map[check.ID]check.Severity{fsck.CheckUnresolvableRefSymlink: check.SeverityIgnore},
	}); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions overriding unresolvableRefSymlink, got %v", err)
	}
	if err := fsck.ValidateRefPolicy(check.Policy{
		Overrides: map[check.ID]check.Severity{fsck.CheckUnresolvableRefSymlink: check.SeverityIgnore},
	}); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("expected ValidateRefPolicy ErrInvalidOptions overriding unresolvableRefSymlink, got %v", err)
	}

	var symlinkFindings []fsck.RefFinding
	rp, err := fsck.ResolveRefPolicy(check.Policy{
		Strict:    true,
		Overrides: map[check.ID]check.Severity{fsck.CheckBadHeadTarget: check.SeverityWarning},
	})
	if err != nil {
		t.Fatalf("ResolveRefPolicy: %v", err)
	}
	if eff := fsck.EmitRefFinding(&symlinkFindings, rp, fsck.CheckUnresolvableRefSymlink, "refs/heads/a", "refs/heads/a", 0, "broken symlink", nil); eff != check.SeverityError || len(symlinkFindings) != 1 || symlinkFindings[0].DefaultSeverity != "" || symlinkFindings[0].EffectiveSeverity != check.SeverityError {
		t.Fatalf("EmitRefFinding(unresolvableRefSymlink) = (%q, %+v), want (error, DefaultSeverity='', EffectiveSeverity=error)", eff, symlinkFindings)
	}
	// Non-reference unified-catalog check IDs must NOT fall back to unified Catalog() default severity.
	var nonRefFindings []fsck.RefFinding
	if eff := fsck.EmitRefFinding(&nonRefFindings, check.ResolvedPolicy{}, fsck.CheckGitmodulesPath, "refs/heads/a", "refs/heads/a", 0, "non-ref check", nil); eff != "" || len(nonRefFindings) != 1 || nonRefFindings[0].DefaultSeverity != "" || nonRefFindings[0].EffectiveSeverity != "" {
		t.Fatalf("EmitRefFinding(non-ref check) = (%q, %+v), want empty default/effective severity", eff, nonRefFindings)
	}
	if def, eff := rp.EffectiveSeverity(fsck.CheckBadReftableTableName); def != check.SeverityWarning || eff != check.SeverityError {
		t.Fatalf("strict EffectiveSeverity(badReftableTableName) = (%q, %q), want (warning, error)", def, eff)
	}
	if def, eff := rp.EffectiveSeverity(fsck.CheckBadHeadTarget); def != check.SeverityError || eff != check.SeverityWarning {
		t.Fatalf("override EffectiveSeverity(badHeadTarget) = (%q, %q), want (error, warning)", def, eff)
	}

	// VerifyResolved supports a combined check.MergeCatalogs policy across another domain catalog.
	otherCat := check.MustCatalog(map[check.ID]check.Severity{"otherDomainCheck": check.SeverityWarning})
	mergedCat, err := check.MergeCatalogs(otherCat, fsck.RefCatalog())
	if err != nil {
		t.Fatalf("MergeCatalogs: %v", err)
	}
	mergedPol, err := check.Resolve(mergedCat, check.Policy{
		Strict: true,
		Overrides: map[check.ID]check.Severity{
			"otherDomainCheck":      check.SeverityIgnore,
			fsck.CheckBadHeadTarget: check.SeverityWarning,
		},
	}, nil)
	if err != nil {
		t.Fatalf("check.Resolve(mergedCat): %v", err)
	}
	ms := &minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD": {Name: "HEAD", ValidName: reference.MustNewName("HEAD"), Value: reference.MustSymbolic(reference.RawName("refs/tags/v1"))},
		},
	}
	vRep, err := fsck.VerifyRefsResolved(context.Background(), ms, mergedPol, fsck.DefaultRefVerifyOptions())
	if err != nil || vRep.HasErrors() || len(vRep.FindingsFor(fsck.CheckBadHeadTarget)) != 1 || vRep.Findings[0].EffectiveSeverity != check.SeverityWarning {
		t.Fatalf("VerifyResolved(mergedPol) = (%+v, %v), want 1 warning finding on HEAD", vRep, err)
	}
}
