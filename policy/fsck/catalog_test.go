package fsck_test

import (
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestUnifiedCatalogAndReportInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-check-mapping",
		"REQ-integrity-severity",
		"REQ-integrity-success",
	)

	metaCat := fsck.MetadataCatalog()
	if metaCat.Len() != 12 {
		t.Fatalf("MetadataCatalog().Len() = %d, want 12", metaCat.Len())
	}
	if sev, ok := metaCat.DefaultSeverity(fsck.CheckGitmodulesParse); !ok || sev != check.SeverityInfo {
		t.Fatalf("CheckGitmodulesParse default severity = (%q, %v), want (info, true)", sev, ok)
	}

	cat := fsck.Catalog()
	if cat.Len() != 76 {
		t.Fatalf("Catalog().Len() = %d, want 76 (48 object + 16 reference + 12 metadata)", cat.Len())
	}

	fatalCount := 0
	ignoreCount := 0
	for _, id := range cat.IDs() {
		sev, ok := fsck.DefaultSeverity(id)
		if !ok || !sev.Valid() {
			t.Fatalf("DefaultSeverity(%q) = (%q, %v)", id, sev, ok)
		}
		if fsck.IsFatalCheck(id) {
			fatalCount++
		}
		if sev == check.SeverityIgnore {
			ignoreCount++
		}
		gotID, found := fsck.LookupCheckIDCaseInsensitive(strings.ToUpper(string(id)))
		if !found || gotID != id {
			t.Fatalf("LookupCheckIDCaseInsensitive(upper(%q)) = (%q, %v)", id, gotID, found)
		}
	}
	if fatalCount != 2 || !fsck.IsFatalCheck(objpolicy.CheckNulInHeader) || !fsck.IsFatalCheck(objpolicy.CheckUnterminatedHeader) {
		t.Fatalf("fatal check count = %d, want exact 2 (nulInHeader, unterminatedHeader)", fatalCount)
	}
	if ignoreCount != 1 {
		t.Fatalf("ignore check count = %d, want 1 (extraHeaderEntry)", ignoreCount)
	}
	if _, ok := fsck.LookupCheckIDCaseInsensitive(""); ok {
		t.Fatal("empty LookupCheckIDCaseInsensitive succeeded")
	}
	if _, ok := fsck.LookupCheckIDCaseInsensitive("nonExistentCheckId"); ok {
		t.Fatal("unknown LookupCheckIDCaseInsensitive succeeded")
	}

	// Zero-value Report must NEVER claim repository is Clean (`REQ-integrity-success`).
	var zeroRep fsck.Report
	if zeroRep.Clean() {
		t.Fatal("zero-value Report.Clean() = true, want false")
	}

	onlyOmitted := fsck.Report{
		Phases: []fsck.CheckPhase{{Phase: fsck.PhasePhysicalCopies, Status: fsck.PhaseOmitted}},
	}
	if onlyOmitted.Clean() {
		t.Fatal("Report with only omitted phases must not be Clean")
	}

	cleanWithAbsentOptional := fsck.Report{
		Format: object.SHA1,
		Phases: []fsck.CheckPhase{
			{Phase: fsck.PhaseObjectEnumeration, Status: fsck.PhaseCompleted},
			{Phase: fsck.PhaseMultiPackIndex, Status: fsck.PhaseAbsent},
			{Phase: fsck.PhaseCommitGraph, Status: fsck.PhaseAbsent},
			{Phase: fsck.PhaseBitmaps, Status: fsck.PhaseAbsent},
		},
	}
	if !cleanWithAbsentOptional.Clean() || cleanWithAbsentOptional.HasErrors() {
		t.Fatalf("cleanWithAbsentOptional: Clean=%v HasErrors=%v", cleanWithAbsentOptional.Clean(), cleanWithAbsentOptional.HasErrors())
	}

	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	withSkipped := cleanWithAbsentOptional.Clone()
	withSkipped.SkippedObjects = []object.ID{id1}
	if withSkipped.Clean() {
		t.Fatal("Report with SkippedObjects must not be Clean (`REQ-integrity-success`)")
	}

	withBlocked := cleanWithAbsentOptional.Clone()
	withBlocked.Phases = append(withBlocked.Phases, fsck.CheckPhase{
		Phase:  fsck.PhaseConnectivity,
		Status: fsck.PhaseBlocked,
	})
	if withBlocked.Clean() {
		t.Fatal("Report with PhaseBlocked must not be Clean")
	}

	withFinding := cleanWithAbsentOptional.Clone()
	withFinding.Findings = []fsck.Finding{
		{
			Category:          fsck.CategoryNativeCheck,
			Check:             objpolicy.CheckZeroPaddedFilemode,
			DefaultSeverity:   check.SeverityWarning,
			EffectiveSeverity: check.SeverityWarning,
		},
		{
			Category:          fsck.CategoryBrokenLink,
			DefaultSeverity:   check.SeverityError,
			EffectiveSeverity: check.SeverityError,
		},
	}
	if withFinding.Clean() || !withFinding.HasErrors() {
		t.Fatalf("withFinding: Clean=%v HasErrors=%v", withFinding.Clean(), withFinding.HasErrors())
	}
	if len(withFinding.FindingsFor(objpolicy.CheckZeroPaddedFilemode)) != 1 {
		t.Fatal("FindingsFor mismatch")
	}
	if len(withFinding.FindingsByCategory(fsck.CategoryBrokenLink)) != 1 {
		t.Fatal("FindingsByCategory mismatch")
	}

	rapid.Check(t, func(rt *rapid.T) {
		ids := cat.IDs()
		idx := rapid.IntRange(0, len(ids)-1).Draw(rt, "idx")
		target := ids[idx]
		mixed := toggleCasePattern(string(target), rapid.Uint64().Draw(rt, "mask"))
		got, ok := fsck.LookupCheckIDCaseInsensitive(mixed)
		if !ok || got != target {
			rt.Fatalf("LookupCheckIDCaseInsensitive(%q) = (%q, %v), want %q", mixed, got, ok, target)
		}
	})
}

func toggleCasePattern(s string, mask uint64) string {
	b := []byte(s)
	for i := range b {
		if (mask>>uint(i%64))&1 == 1 {
			if b[i] >= 'a' && b[i] <= 'z' {
				b[i] -= 'a' - 'A'
			} else if b[i] >= 'A' && b[i] <= 'Z' {
				b[i] += 'a' - 'A'
			}
		}
	}
	return string(b)
}
