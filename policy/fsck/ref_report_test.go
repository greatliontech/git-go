package fsck_test

import (
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/policy/fsck"
	"pgregory.net/rapid"
)

func TestVerifyReportMethodsAndMerge(t *testing.T) {
	t.Parallel()

	empty := fsck.RefVerifyReport{}
	if empty.HasErrors() {
		t.Fatal("empty VerifyReport.HasErrors() = true, want false")
	}
	if got := empty.FindingsFor(fsck.CheckBadRefOid); len(got) != 0 {
		t.Fatalf("empty FindingsFor = %+v, want empty", got)
	}

	warnRep := fsck.RefVerifyReport{
		Findings: []fsck.RefFinding{
			{Check: fsck.CheckBadReftableTableName, EffectiveSeverity: check.SeverityWarning, RefName: "a"},
			{Check: fsck.CheckSymlinkRef, EffectiveSeverity: check.SeverityInfo, RefName: "b"},
		},
		Examined:   []string{"a", "b"},
		Unexamined: []string{"u1"},
	}
	if warnRep.HasErrors() {
		t.Fatal("warn/info VerifyReport.HasErrors() = true, want false")
	}

	errRep := fsck.RefVerifyReport{
		Findings: []fsck.RefFinding{
			{Check: fsck.CheckBadRefOid, EffectiveSeverity: check.SeverityError, RefName: "c"},
			{Check: fsck.CheckBadRefOid, EffectiveSeverity: check.SeverityFatal, RefName: "d"},
		},
		Examined:   []string{"c", "d"},
		Unexamined: []string{"u2"},
	}
	if !errRep.HasErrors() {
		t.Fatal("error/fatal VerifyReport.HasErrors() = false, want true")
	}
	if fatalOnly := (fsck.RefVerifyReport{
		Findings: []fsck.RefFinding{{Check: fsck.CheckBadRefContent, EffectiveSeverity: check.SeverityFatal}},
	}); !fatalOnly.HasErrors() {
		t.Fatal("fatal-only VerifyReport.HasErrors() = false, want true")
	}

	merged := fsck.MergeRefReports(warnRep, errRep)
	if !merged.HasErrors() {
		t.Fatal("merged.HasErrors() = false, want true")
	}
	if got := merged.FindingsFor(fsck.CheckBadRefOid); len(got) != 2 || got[0].RefName != "c" || got[1].RefName != "d" {
		t.Fatalf("merged.FindingsFor(badRefOid) = %+v, want [c, d]", got)
	}
	if !slices.Equal(merged.Examined, []string{"a", "b", "c", "d"}) {
		t.Fatalf("merged.Examined = %v, want [a b c d]", merged.Examined)
	}
	if !slices.Equal(merged.Unexamined, []string{"u1", "u2"}) {
		t.Fatalf("merged.Unexamined = %v, want [u1 u2]", merged.Unexamined)
	}

	// Mutating merged slices never aliases warnRep or errRep.
	merged.Examined[0] = "mutated"
	if warnRep.Examined[0] != "a" {
		t.Fatal("MergeReports aliased warnRep.Examined")
	}
}

func TestVerifyReportMergeProperties(t *testing.T) {
	t.Parallel()

	genSev := rapid.SampledFrom([]check.Severity{
		check.SeverityInfo,
		check.SeverityWarning,
		check.SeverityError,
		check.SeverityFatal,
	})
	genID := rapid.SampledFrom([]check.ID{
		fsck.CheckBadRefOid,
		fsck.CheckBadHeadTarget,
		fsck.CheckBadReferentName,
		fsck.CheckBadRefName,
	})
	genFinding := rapid.Custom(func(rt *rapid.T) fsck.RefFinding {
		return fsck.RefFinding{
			Check:             genID.Draw(rt, "id"),
			EffectiveSeverity: genSev.Draw(rt, "sev"),
			RefName:           rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "ref"),
		}
	})
	genReport := rapid.Custom(func(rt *rapid.T) fsck.RefVerifyReport {
		return fsck.RefVerifyReport{
			Findings:   rapid.SliceOfN(genFinding, 0, 5).Draw(rt, "findings"),
			Examined:   rapid.SliceOfN(rapid.StringMatching(`[a-z]{1,5}`), 0, 4).Draw(rt, "examined"),
			Unexamined: rapid.SliceOfN(rapid.StringMatching(`[a-z]{1,5}`), 0, 4).Draw(rt, "unexamined"),
		}
	})

	rapid.Check(t, func(rt *rapid.T) {
		a := genReport.Draw(rt, "a")
		b := genReport.Draw(rt, "b")
		m := fsck.MergeRefReports(a, b)

		if m.HasErrors() != (a.HasErrors() || b.HasErrors()) {
			rt.Fatalf("MergeReports HasErrors = %v, want %v", m.HasErrors(), a.HasErrors() || b.HasErrors())
		}
		if len(m.Examined) != len(a.Examined)+len(b.Examined) {
			rt.Fatalf("len(m.Examined) = %d, want %d", len(m.Examined), len(a.Examined)+len(b.Examined))
		}
		if len(m.Unexamined) != len(a.Unexamined)+len(b.Unexamined) {
			rt.Fatalf("len(m.Unexamined) = %d, want %d", len(m.Unexamined), len(a.Unexamined)+len(b.Unexamined))
		}
		id := genID.Draw(rt, "queryID")
		if len(m.FindingsFor(id)) != len(a.FindingsFor(id))+len(b.FindingsFor(id)) {
			rt.Fatalf("FindingsFor(%q) count mismatch", id)
		}
	})
}
