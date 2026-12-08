package fsck_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestOptionsDefaultsValidationAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-inputs",
		"REQ-integrity-default-scope",
		"REQ-integrity-options",
		"REQ-integrity-excluded-options",
		"REQ-integrity-endings",
		"REQ-integrity-precedence",
	)

	def := fsck.DefaultOptions()
	if err := fsck.ValidateOptions(def); err != nil {
		t.Fatalf("ValidateOptions(DefaultOptions()) = %v", err)
	}
	if !def.IncludeAlternates || !def.CheckObjectIdentity || !def.CheckObjectContent || !def.CheckPhysical ||
		!def.CheckConnectivity || !def.CheckReferences || !def.ReferenceRoots || !def.CheckHistory ||
		!def.HistoryRoots || !def.CheckIndexes || !def.IndexRoots || !def.CheckMultiPackIndex ||
		!def.CheckCommitGraph || !def.CheckBitmaps || !def.ReportDangling || def.Strict || def.NameObjects || def.ReportUnreachable {
		t.Fatalf("DefaultOptions() violates REQ-integrity-default-scope: %+v", def)
	}

	connOnly := fsck.ConnectivityOnlyOptions()
	if err := fsck.ValidateOptions(connOnly); err != nil {
		t.Fatalf("ValidateOptions(ConnectivityOnlyOptions()) = %v", err)
	}

	scoped := fsck.DefaultCheckObjectsOptions()
	if err := fsck.ValidateOptions(scoped); err != nil {
		t.Fatalf("ValidateOptions(DefaultCheckObjectsOptions()) = %v", err)
	}
	if !scoped.CheckObjectIdentity || !scoped.CheckObjectContent || !scoped.CheckConnectivity ||
		scoped.CheckPhysical || scoped.CheckReferences || scoped.CheckHistory || scoped.CheckIndexes ||
		scoped.CheckMultiPackIndex || scoped.CheckCommitGraph || scoped.CheckBitmaps || scoped.ReportDangling {
		t.Fatalf("DefaultCheckObjectsOptions() unexpected flags: %+v", scoped)
	}

	// Zero-value Options has no check phase selected -> rejected before storage reads.
	if err := fsck.ValidateOptions(fsck.Options{}); !errors.Is(err, fsck.ErrInvalidOptions) {
		t.Fatalf("ValidateOptions(zero) = %v, want ErrInvalidOptions", err)
	}

	sha1ID, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	sha256ID, _ := object.ParseID(object.SHA256, "2222222222222222222222222222222222222222222222222222222222222222")
	nullSHA1, _ := object.SHA1.NullID()

	badCases := []struct {
		name   string
		mutate func(*fsck.Options)
	}{
		{"negative-large-pathname", func(o *fsck.Options) { o.LargePathnameLimit = -1 }},
		{"negative-gitmodules-bytes", func(o *fsck.Options) { o.MaxGitmodulesBytes = -1 }},
		{"negative-gitattributes-bytes", func(o *fsck.Options) { o.MaxGitattributesBytes = -1 }},
		{"connectivity-only-without-connectivity", func(o *fsck.Options) {
			*o = fsck.ConnectivityOnlyOptions()
			o.CheckConnectivity = false
		}},
		{"connectivity-only-with-identity", func(o *fsck.Options) {
			*o = fsck.ConnectivityOnlyOptions()
			o.CheckObjectIdentity = true
		}},
		{"connectivity-only-with-content", func(o *fsck.Options) {
			*o = fsck.ConnectivityOnlyOptions()
			o.CheckObjectContent = true
		}},
		{"connectivity-only-with-physical", func(o *fsck.Options) {
			*o = fsck.ConnectivityOnlyOptions()
			o.CheckPhysical = true
		}},
		{"connectivity-only-with-midx", func(o *fsck.Options) {
			*o = fsck.ConnectivityOnlyOptions()
			o.CheckMultiPackIndex = true
		}},
		{"connectivity-only-with-bitmaps", func(o *fsck.Options) {
			*o = fsck.ConnectivityOnlyOptions()
			o.CheckBitmaps = true
		}},
		{"require-physical-without-check", func(o *fsck.Options) {
			o.CheckPhysical = false
			o.RequirePhysical = true
		}},
		{"require-midx-without-check", func(o *fsck.Options) {
			o.CheckMultiPackIndex = false
			o.RequireMultiPackIndex = true
		}},
		{"require-cg-without-check", func(o *fsck.Options) {
			o.CheckCommitGraph = false
			o.RequireCommitGraph = true
		}},
		{"require-bitmaps-without-check", func(o *fsck.Options) {
			o.CheckBitmaps = false
			o.RequireBitmaps = true
		}},
		{"dangling-without-connectivity", func(o *fsck.Options) {
			o.CheckConnectivity = false
			o.ReportDangling = true
		}},
		{"report-tags-without-content-or-conn", func(o *fsck.Options) {
			*o = fsck.Options{CheckReferences: true, ReportTags: true}
		}},
		{"unknown-override-id", func(o *fsck.Options) {
			o.Overrides = map[check.ID]check.Severity{"notARealCheck": check.SeverityError}
		}},
		{"invalid-override-severity", func(o *fsck.Options) {
			o.Overrides = map[check.ID]check.Severity{objpolicy.CheckBadTimezone: "info"}
		}},
		{"demote-fatal-nulInHeader", func(o *fsck.Options) {
			o.Overrides = map[check.ID]check.Severity{objpolicy.CheckNulInHeader: check.SeverityWarning}
		}},
		{"demote-fatal-unterminatedHeader", func(o *fsck.Options) {
			o.Overrides = map[check.ID]check.Severity{objpolicy.CheckUnterminatedHeader: check.SeverityIgnore}
		}},
		{"unset-skip-id", func(o *fsck.Options) {
			o.SkipIDs = []object.ID{{}}
		}},
		{"null-explicit-root", func(o *fsck.Options) {
			o.ExplicitRoots = []object.ID{nullSHA1}
		}},
		{"mixed-format-skip-and-roots", func(o *fsck.Options) {
			o.SkipIDs = []object.ID{sha1ID}
			o.ExplicitRoots = []object.ID{sha256ID}
		}},
	}
	for _, tc := range badCases {
		opts := fsck.DefaultOptions()
		tc.mutate(&opts)
		if err := fsck.ValidateOptions(opts); !errors.Is(err, fsck.ErrInvalidOptions) {
			t.Fatalf("%s: ValidateOptions = %v, want ErrInvalidOptions", tc.name, err)
		}
	}

	// Same-format full-length null ID in SkipIDs is accepted (`REQ-integrity-skip-config`, `REQ-integrity-skips`).
	nullSkipOpts := fsck.DefaultOptions()
	nullSkipOpts.SkipIDs = []object.ID{nullSHA1}
	if err := fsck.ValidateOptions(nullSkipOpts); err != nil {
		t.Fatalf("ValidateOptions(nullSkipOpts) = %v, want nil", err)
	}

	// Cross-domain overrides spanning object, reference, and contextual metadata checks must succeed.
	crossDomain := fsck.DefaultOptions()
	crossDomain.Overrides = map[check.ID]check.Severity{
		objpolicy.CheckNulInHeader:        check.SeverityFatal,
		objpolicy.CheckZeroPaddedFilemode: check.SeverityError,
		fsck.CheckRefMissingNewline:       check.SeverityWarning,
		fsck.CheckGitmodulesParse:         check.SeverityError,
		fsck.CheckGitattributesLineLength: check.SeverityIgnore,
	}
	if err := fsck.ValidateOptions(crossDomain); err != nil {
		t.Fatalf("ValidateOptions(crossDomain) = %v", err)
	}

	cloned := crossDomain.Clone()
	cloned.Overrides[fsck.CheckGitmodulesParse] = check.SeverityIgnore
	if crossDomain.Overrides[fsck.CheckGitmodulesParse] != check.SeverityError {
		t.Fatal("Options.Clone aliased Overrides map")
	}

	rapid.Check(t, func(rt *rapid.T) {
		strict := rapid.Bool().Draw(rt, "strict")
		opts := fsck.DefaultOptions()
		opts.Strict = strict
		opts.LargePathnameLimit = rapid.Int64Range(0, 65536).Draw(rt, "limit")
		if err := fsck.ValidateOptions(opts); err != nil {
			rt.Fatalf("ValidateOptions failed on valid options: %v", err)
		}
	})
}
