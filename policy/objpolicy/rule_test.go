package objpolicy_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
)

func TestCustomRuleRegistryAndRuleSpec(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilReg *objpolicy.Registry
	if _, ok := nilReg.LookupCustomRule("x"); ok || nilReg.CustomRules() != nil || nilReg.HasCustomRulesFor(object.KindBlob) {
		t.Fatal("nil Registry should report no custom rules")
	}
	clonedFromNil := nilReg.Clone()
	if clonedFromNil == nil || len(clonedFromNil.CustomRules()) != 0 {
		t.Fatalf("nilReg.Clone() = %+v", clonedFromNil)
	}

	specNilFn := objpolicy.RuleSpec{
		CheckID:  "customNilCheck",
		Severity: check.SeverityWarning,
	}
	if specNilFn.ID() != "customNilCheck" || specNilFn.DefaultSeverity() != check.SeverityWarning {
		t.Fatalf("RuleSpec metadata = (%q, %q)", specNilFn.ID(), specNilFn.DefaultSeverity())
	}
	if !specNilFn.AppliesTo(object.KindBlob) || !specNilFn.AppliesTo(object.KindCommit) || specNilFn.AppliesTo(object.KindInvalid) {
		t.Fatal("RuleSpec with empty Kinds should apply to all valid Kinds and reject KindInvalid")
	}
	if findings := specNilFn.Check(ctx, object.SHA1, object.KindBlob, []byte("x")); findings != nil {
		t.Fatalf("RuleSpec with nil CheckRaw returned %+v, want nil", findings)
	}

	specBlobOnly := objpolicy.RuleSpec{
		CheckID:  "customBlobOnly",
		Severity: check.SeverityError,
		Kinds:    []object.Kind{object.KindBlob},
		CheckRaw: func(_ context.Context, _ object.Format, _ object.Kind, raw []byte) []objpolicy.RuleFinding {
			if len(raw) == 0 {
				return []objpolicy.RuleFinding{{Field: "blob", Detail: "empty"}}
			}
			return nil
		},
	}
	if !specBlobOnly.AppliesTo(object.KindBlob) || specBlobOnly.AppliesTo(object.KindTree) {
		t.Fatal("RuleSpec.AppliesTo failed to filter by Kinds")
	}
	if f := specBlobOnly.Check(ctx, object.SHA1, object.KindBlob, nil); len(f) != 1 || f[0].Detail != "empty" {
		t.Fatalf("specBlobOnly.Check(empty) = %+v", f)
	}

	reg := objpolicy.DefaultRegistry().Clone()
	reg.MustRegister(specBlobOnly)
	if !reg.HasCustomRulesFor(object.KindBlob) || reg.HasCustomRulesFor(object.KindTree) {
		t.Fatal("Registry.HasCustomRulesFor mismatch")
	}
	if got, ok := reg.LookupCustomRule("customBlobOnly"); !ok || got.ID() != "customBlobOnly" {
		t.Fatalf("LookupCustomRule = (%+v, %v)", got, ok)
	}
	if rules := reg.CustomRules(); len(rules) != 1 || rules[0].ID() != "customBlobOnly" {
		t.Fatalf("CustomRules = %+v", rules)
	}

	for _, badSpec := range []objpolicy.RuleSpec{
		{CheckID: objpolicy.CheckBadTree, Severity: check.SeverityError},
		{CheckID: "customBlobOnly", Severity: check.SeverityError},
		{CheckID: "customBadSev", Severity: "invalid-severity"},
	} {
		if err := reg.Register(badSpec); !errors.Is(err, check.ErrInvalidOptions) {
			t.Fatalf("Register(%+v) = %v, want check.ErrInvalidOptions", badSpec, err)
		}
	}

	for _, panicFn := range []func(){
		func() { _ = nilReg.Register(specNilFn) },
		func() { _ = objpolicy.DefaultRegistry().Register(specNilFn) },
		func() { _ = reg.Register(nil) },
		func() { _ = reg.Register(objpolicy.RuleSpec{CheckID: "", Severity: check.SeverityError}) },
		func() { reg.MustRegister(specBlobOnly) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected misuse/duplicate registration to panic")
				}
			}()
			panicFn()
		}()
	}

	if ids := objpolicy.BuiltInCheckIDs(); len(ids) != 48 {
		t.Fatalf("len(BuiltInCheckIDs()) = %d, want 48", len(ids))
	}
}
