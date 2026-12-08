package objpolicy_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"pgregory.net/rapid"
)

func TestRapidMalformedRawObjectsAndPolicyPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	badCfg := objpolicy.DefaultOptions()
	badCfg.Overrides = map[check.ID]check.Severity{
		objpolicy.CheckHasDotgit: "warn",
	}
	if err := objpolicy.ValidateSeverityPolicy(badCfg); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("ValidateSeverityPolicy(\"warn\") = %v, want check.ErrInvalidOptions", err)
	}
	if err := objpolicy.ValidateSeverityPolicy(objpolicy.Options{LargePathnameLimit: -5}); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("ValidateSeverityPolicy(LargePathnameLimit=-5) = %v, want check.ErrInvalidOptions", err)
	}

	decls := [][]byte{[]byte("blob"), []byte("tree"), []byte("commit"), []byte("tag"), []byte("unknown")}
	overridableIDs := []check.ID{
		objpolicy.CheckUnknownType,
		objpolicy.CheckExtraHeaderEntry,
		objpolicy.CheckBadTree,
		objpolicy.CheckHasDotgit,
		objpolicy.CheckLargePathname,
		objpolicy.CheckBadFilemode,
		objpolicy.CheckNulInCommit,
		objpolicy.CheckBadTagName,
		objpolicy.CheckMissingTaggerEntry,
	}
	severities := []check.Severity{
		check.SeverityIgnore,
		check.SeverityWarning,
		check.SeverityError,
	}

	rapid.Check(t, func(t *rapid.T) {
		decl := rapid.SampledFrom(decls).Draw(t, "decl")
		payload := rapid.SliceOfBytesMatching(".*").Draw(t, "payload")
		strict := rapid.Bool().Draw(t, "strict")
		overrides := make(map[check.ID]check.Severity)
		for _, id := range overridableIDs {
			if rapid.Bool().Draw(t, "override_"+string(id)) {
				overrides[id] = rapid.SampledFrom(severities).Draw(t, "sev_"+string(id))
			}
		}
		cfg := objpolicy.DefaultOptions()
		cfg.Strict = strict
		cfg.Overrides = overrides
		if rapid.Bool().Draw(t, "hasLimit") {
			cfg.LargePathnameLimit = rapid.Int64Range(0, 64).Draw(t, "limit")
		}

		rep, err := objpolicy.CheckRawObject(ctx, object.SHA1, decl, object.NewBytesContent(payload), cfg)
		if err != nil {
			t.Fatalf("CheckRawObject unexpected error: %v", err)
		}
		hasRefusing := false
		for _, f := range rep.Findings {
			if f.EffectiveSeverity == check.SeverityIgnore {
				t.Fatalf("ignored finding %+v emitted in report", f)
			}
			if ov, ok := overrides[f.Check]; ok {
				if f.EffectiveSeverity != ov {
					t.Fatalf("finding %v EffectiveSeverity = %v, want override %v", f.Check, f.EffectiveSeverity, ov)
				}
			} else if strict && (f.DefaultSeverity == check.SeverityWarning || f.DefaultSeverity == check.SeverityError) {
				if f.EffectiveSeverity != check.SeverityError {
					t.Fatalf("strict finding %v EffectiveSeverity = %v, want error", f.Check, f.EffectiveSeverity)
				}
			}
			if f.EffectiveSeverity == check.SeverityFatal || f.EffectiveSeverity == check.SeverityError {
				hasRefusing = true
			}
		}
		refErr := objpolicy.FirstRefusingFindingError(rep)
		if hasRefusing != (refErr != nil) {
			t.Fatalf("hasRefusing=%v but FirstRefusingFindingError=%v", hasRefusing, refErr)
		}
	})
}
