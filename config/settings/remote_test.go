package settings_test

import (
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestRemoteModesAndSnapshots(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-config",
		"REQ-porcelain-remote-list",
		"REQ-porcelain-push-compose",
	)

	for _, tc := range []struct {
		raw  string
		want settings.PushDefaultMode
		ok   bool
	}{
		{"simple", settings.PushDefaultSimple, true},
		{"nothing", settings.PushDefaultNothing, true},
		{"matching", settings.PushDefaultMatching, true},
		{"current", settings.PushDefaultCurrent, true},
		{"upstream", settings.PushDefaultUpstream, true},
		{"tracking", settings.PushDefaultUpstream, true},
		{"bad", settings.PushDefaultSimple, false},
	} {
		got, ok := settings.ParsePushDefaultMode(tc.raw)
		if ok != tc.ok || got != tc.want || !got.Valid() {
			t.Fatalf("ParsePushDefaultMode(%q) = (%v, %v), want (%v, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}

	for _, tc := range []struct {
		raw       string
		valueless bool
		want      settings.SubmodulePushMode
		ok        bool
	}{
		{"false", false, settings.SubmodulePushNo, true},
		{"check", false, settings.SubmodulePushCheck, true},
		{"on-demand", false, settings.SubmodulePushOnDemand, true},
		{"only", false, settings.SubmodulePushOnly, true},
		{"true", false, settings.SubmodulePushNo, false},
		{"", true, settings.SubmodulePushNo, false},
	} {
		got, ok := settings.ParseSubmodulePushMode(tc.raw, tc.valueless)
		if ok != tc.ok || got != tc.want || !got.Valid() {
			t.Fatalf("ParseSubmodulePushMode(%q, %v) = (%v, %v), want (%v, %v)", tc.raw, tc.valueless, got, ok, tc.want, tc.ok)
		}
	}

	if !settings.TagsAll.Valid() || settings.TagFollowMode(9).Valid() {
		t.Fatalf("TagFollowMode.Valid mismatch")
	}
	if !settings.FollowRemoteHeadNever.Valid() || settings.FollowRemoteHeadMode(9).Valid() {
		t.Fatalf("FollowRemoteHeadMode.Valid mismatch")
	}
	if !settings.OperandLegacyBranchesFile.Valid() || settings.OperandSourceKind(9).Valid() {
		t.Fatalf("OperandSourceKind.Valid mismatch")
	}
}
