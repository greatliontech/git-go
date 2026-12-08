package settings_test

import (
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestBranchPoliciesAndPullRebaseModes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-config",
		"REQ-porcelain-branch-track",
		"REQ-porcelain-pull-config",
	)

	for _, tc := range []struct {
		raw       string
		valueless bool
		want      settings.AutoMergePolicy
		ok        bool
	}{
		{"", true, settings.AutoMergeTrue, true},
		{"false", false, settings.AutoMergeFalse, true},
		{"yes", false, settings.AutoMergeTrue, true},
		{"always", false, settings.AutoMergeAlways, true},
		{"simple", false, settings.AutoMergeSimple, true},
		{"inherit", false, settings.AutoMergeInherit, true},
		{"bogus", false, settings.AutoMergeDefault, false},
	} {
		got, ok := settings.ParseAutoMergePolicy(tc.raw, tc.valueless)
		if ok != tc.ok || got != tc.want || !got.Valid() {
			t.Fatalf("ParseAutoMergePolicy(%q, %v) = (%v, %v), want (%v, %v)", tc.raw, tc.valueless, got, ok, tc.want, tc.ok)
		}
	}
	if settings.AutoMergePolicy(99).Valid() {
		t.Fatalf("expected invalid AutoMergePolicy(99)")
	}

	for _, tc := range []struct {
		raw       string
		valueless bool
		want      settings.AutoRebasePolicy
		ok        bool
		local     bool
		remote    bool
	}{
		{"never", false, settings.AutoRebaseNever, true, false, false},
		{"local", false, settings.AutoRebaseLocal, true, true, false},
		{"remote", false, settings.AutoRebaseRemote, true, false, true},
		{"always", false, settings.AutoRebaseAlways, true, true, true},
		{"", true, settings.AutoRebaseDefault, false, false, false},
		{"bad", false, settings.AutoRebaseDefault, false, false, false},
	} {
		got, ok := settings.ParseAutoRebasePolicy(tc.raw, tc.valueless)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("ParseAutoRebasePolicy(%q, %v) = (%v, %v), want (%v, %v)", tc.raw, tc.valueless, got, ok, tc.want, tc.ok)
		}
		if got.ShouldSetupRebase(false) != tc.local || got.ShouldSetupRebase(true) != tc.remote {
			t.Fatalf("ShouldSetupRebase(%v) mismatch", got)
		}
	}

	for _, tc := range []struct {
		raw       string
		valueless bool
		want      settings.PullRebaseMode
		ok        bool
	}{
		{"", true, settings.PullRebaseTrue, true},
		{"false", false, settings.PullRebaseFalse, true},
		{"true", false, settings.PullRebaseTrue, true},
		{"merges", false, settings.PullRebaseMerges, true},
		{"interactive", false, settings.PullRebaseInteractive, true},
		{"unknown", false, settings.PullRebaseFalse, false},
	} {
		got, ok := settings.ParsePullRebaseMode(tc.raw, tc.valueless)
		if ok != tc.ok || got != tc.want || !got.Valid() {
			t.Fatalf("ParsePullRebaseMode(%q, %v) = (%v, %v), want (%v, %v)", tc.raw, tc.valueless, got, ok, tc.want, tc.ok)
		}
	}
}
