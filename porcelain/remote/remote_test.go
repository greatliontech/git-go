package remote_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestRemoteValuesEnumsAndExpressionResolver(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-values",
		"REQ-remote-urls",
		"REQ-remote-policy-boundary",
		"REQ-remote-expression-source",
	)

	def := remote.Default()
	if def.TagMode != settings.TagsAuto || def.FollowRemoteHEAD != settings.FollowRemoteHeadCreate {
		t.Fatalf("unexpected Default: %+v", def)
	}
	def.FetchURLs = []string{"https://example.com/fetch.git"}
	if got := remote.EffectivePushURLs(def); !slices.Equal(got, def.FetchURLs) {
		t.Fatalf("EffectivePushURLs fallback = %v, want %v", got, def.FetchURLs)
	}
	def.PushURLs = []string{"https://example.com/push1.git", "https://example.com/push2.git"}
	if got := remote.EffectivePushURLs(def); !slices.Equal(got, def.PushURLs) {
		t.Fatalf("EffectivePushURLs explicit = %v, want %v", got, def.PushURLs)
	}

	if !remote.MappingPolicyDirect.Valid() || !remote.MappingPolicyGit.Valid() || remote.MappingPolicy(99).Valid() {
		t.Fatalf("MappingPolicy.Valid mismatch")
	}
	if !settings.TagsAuto.Valid() || !settings.TagsNone.Valid() || !settings.TagsAll.Valid() || settings.TagFollowMode(99).Valid() {
		t.Fatalf("TagFollowMode.Valid mismatch")
	}
	if !settings.FollowRemoteHeadCreate.Valid() || !settings.FollowRemoteHeadNever.Valid() || settings.FollowRemoteHeadMode(99).Valid() {
		t.Fatalf("FollowRemoteHeadMode.Valid mismatch")
	}
	if !remote.ChangeNew.Valid() || !remote.ChangeSymbolic.Valid() || remote.ChangeKind(0).Valid() {
		t.Fatalf("ChangeKind.Valid mismatch")
	}
	if !remote.CandidateApplied.Valid() || !remote.CandidateNotApplied.Valid() || remote.CandidateOutcomeState(0).Valid() {
		t.Fatalf("CandidateOutcomeState.Valid mismatch")
	}

	var nilFn remote.ExpressionResolverFunc
	if _, err := nilFn.ResolveExpression(context.Background(), "HEAD~1"); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan on nil ExpressionResolverFunc, got %v", err)
	}
}
