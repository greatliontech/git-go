package remote_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func TestRepositoryConfigStoreBranchOperationsAndCheckoutGuess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	initial := `[remote "origin"]
	url = https://example.com/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[remote "upstream"]
	url = https://example.com/upstream.git
	fetch = +refs/heads/*:refs/remotes/upstream/*
[checkout]
	defaultRemote = origin
[branch]
	autoSetupMerge = inherit
	autoSetupRebase = always
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	store := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		CommonDir: dir,
		GitDir:    dir,
	})

	brSettings, err := store.ReadBranchSettings(ctx)
	if err != nil || brSettings.AutoMerge != settings.AutoMergeInherit || brSettings.AutoRebase != settings.AutoRebaseAlways {
		t.Fatalf("ReadBranchSettings = (%+v, %v)", brSettings, err)
	}

	matches, err := store.ResolveRemoteTrackingMatches(ctx, reference.MustNewName("refs/remotes/origin/main"), object.SHA1)
	wantMatches := []settings.RemoteTrackingMatch{
		{RemoteName: "origin", SourceRef: reference.MustNewName("refs/heads/main")},
	}
	if err != nil || !slices.Equal(matches, wantMatches) {
		t.Fatalf("ResolveRemoteTrackingMatches = (%+v, %v)", matches, err)
	}

	guessRes, err := store.GuessCheckoutRemoteBranches(ctx, "feat", object.SHA1)
	if err != nil || !guessRes.Guess || guessRes.DefaultRemote != "origin" || guessRes.RecurseSubmodules || len(guessRes.Candidates) != 2 {
		t.Fatalf("GuessCheckoutRemoteBranches = (%+v, %v)", guessRes, err)
	}

	if err := store.SetBranchTracking(ctx, settings.SetBranchTrackingRequest{
		Branch:     "main",
		RemoteName: "origin",
		MergeRefs:  []reference.Name{reference.MustNewName("refs/heads/main")},
		SetRebase:  true,
	}); err != nil {
		t.Fatalf("SetBranchTracking: %v", err)
	}
	trk, err := store.LookupBranchTracking(ctx, "main", object.SHA1, nil)
	if err != nil || !trk.HasTracking || trk.RemoteName != "origin" ||
		!slices.Equal(trk.MergeRefs, []reference.Name{reference.MustNewName("refs/heads/main")}) ||
		!trk.HasRebaseMode || trk.RebaseMode != settings.PullRebaseTrue ||
		trk.UpstreamRef.String() != "refs/remotes/origin/main" || !trk.PushesToUpstream {
		t.Fatalf("LookupBranchTracking = (%+v, %v)", trk, err)
	}

	copied, err := store.CopyBranchSection(ctx, "main", "copy", 0)
	if err != nil || !copied {
		t.Fatalf("CopyBranchSection = (%v, %v)", copied, err)
	}
	renamed, err := store.RenameBranchSection(ctx, "copy", "renamed", 0)
	if err != nil || !renamed {
		t.Fatalf("RenameBranchSection = (%v, %v)", renamed, err)
	}
	existed, err := store.UnsetBranchUpstream(ctx, "renamed", 0)
	if err != nil || !existed {
		t.Fatalf("UnsetBranchUpstream = (%v, %v)", existed, err)
	}
	existed2, err := store.UnsetBranchUpstream(ctx, "renamed", 0)
	if err != nil || existed2 {
		t.Fatalf("second UnsetBranchUpstream = (%v, %v), want false", existed2, err)
	}
	removed, err := store.RemoveBranchSection(ctx, "renamed", 0)
	if err != nil || !removed {
		t.Fatalf("RemoveBranchSection = (%v, %v)", removed, err)
	}

	// Verify pushesToUpstream depends strictly on the branch's upstream remote's
	// push+fetch refspecs, never on remote.pushDefault or push.default.
	triangular := `[remote "origin"]
	url = https://example.com/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[remote "fork"]
	url = https://example.com/fork.git
	fetch = +refs/heads/*:refs/remotes/fork/*
[remote]
	pushDefault = fork
[push]
	default = nothing
[branch "main"]
	remote = origin
	merge = refs/heads/main
[branch "feature"]
	remote = origin
	merge = refs/heads/main
`
	if err := os.WriteFile(cfgPath, []byte(triangular), 0o600); err != nil {
		t.Fatalf("WriteFile triangular: %v", err)
	}
	trkMain, err := store.LookupBranchTracking(ctx, "main", object.SHA1, nil)
	if err != nil || trkMain.UpstreamRef.String() != "refs/remotes/origin/main" || !trkMain.PushesToUpstream {
		t.Fatalf("LookupBranchTracking(main triangular+nothing) = (%+v, %v), want (refs/remotes/origin/main, true, nil)", trkMain, err)
	}
	trkFeat, err := store.LookupBranchTracking(ctx, "feature", object.SHA1, nil)
	if err != nil || trkFeat.UpstreamRef.String() != "refs/remotes/origin/main" || trkFeat.PushesToUpstream {
		t.Fatalf("LookupBranchTracking(feature) = (%+v, %v), want (refs/remotes/origin/main, false, nil)", trkFeat, err)
	}

	// Even with push.default = upstream, feature (whose upstream remote maps
	// refs/heads/feature -> refs/remotes/origin/feature != refs/remotes/origin/main)
	// must report PushesToUpstream == false.
	pushUpstreamCfg := `[remote "origin"]
	url = https://example.com/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[push]
	default = upstream
[branch "feature"]
	remote = origin
	merge = refs/heads/main
`
	if err := os.WriteFile(cfgPath, []byte(pushUpstreamCfg), 0o600); err != nil {
		t.Fatalf("WriteFile pushUpstream: %v", err)
	}
	trkFeatUp, err := store.LookupBranchTracking(ctx, "feature", object.SHA1, nil)
	if err != nil || trkFeatUp.PushesToUpstream {
		t.Fatalf("LookupBranchTracking(feature with push.default=upstream) = (%+v, %v), want PushesToUpstream=false", trkFeatUp, err)
	}
}
