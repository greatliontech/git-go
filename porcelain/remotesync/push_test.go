package remotesync_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

type listCountingPushPeer struct {
	transport.Peer
	listCalls int
}

func (p *listCountingPushPeer) ListRefs(ctx context.Context, opts transport.ListRefsOptions) (transport.ListResult, error) {
	p.listCalls++
	return p.Peer.ListRefs(ctx, opts)
}

func TestPushPrePushHookTrackingAndSubmodulePhases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-push-compose",
		"REQ-porcelain-push-hook",
		"REQ-porcelain-push-guarantee",
	)

	ctx := context.Background()
	remoteFix := newMemRepoFixture(t)

	local := newMemRepoFixture(t)
	c1 := local.writeCommit(t, ctx, map[string]string{"app.txt": "v1\n"}, nil, "initial\n")
	local.setRef(t, ctx, "refs/heads/main", c1.ID())
	local.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	tgt := local.repoTarget(t)

	addOpts := remotesync.DefaultAddOptions()
	addOpts.Config = local.cfg
	addOpts.Name = "origin"
	addOpts.URL = "https://example.com/remote.git"
	if _, err := remotesync.Add(ctx, tgt, addOpts); err != nil {
		t.Fatal(err)
	}

	// 1. Pre-push hook refusal aborts BEFORE transmitting objects or refs (`REQ-porcelain-push-hook`).
	var capturedInput remotesync.PrePushInput
	refuseOpts := remotesync.DefaultPushOptions()
	refuseOpts.Config = local.cfg
	refuseOpts.Target = remotesync.PushOperand("origin")
	refuseOpts.Peer = remoteFix.localPeer(t)
	refuseOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main:refs/heads/main", refspec.ModePush)}
	refuseOpts.PrePush = remotesync.PrePushHookFunc(func(_ context.Context, input remotesync.PrePushInput) (bool, string, error) {
		capturedInput = input
		return false, "policy denied", nil
	})
	if _, err := remotesync.Push(ctx, tgt, refuseOpts); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Push(hook refused) = %v, want ErrPreconditionFailed", err)
	}
	if capturedInput.RemoteName != "origin" || len(capturedInput.Updates) != 1 {
		t.Fatalf("unexpected PrePushInput: %+v", capturedInput)
	}
	if _, lErr := remoteFix.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected remote untouched when pre-push hook refused, got %v", lErr)
	}

	// 2. NoVerifyHook bypasses pre-push hook; SetUpstream + SubmodulePushCheck succeed and persist tracking (`REQ-porcelain-push-compose`, `REQ-porcelain-push-guarantee`).
	var subModeSeen settings.SubmodulePushMode
	pushOpts := refuseOpts
	pushOpts.Peer = remoteFix.localPeer(t)
	pushOpts.NoVerifyHook = true
	pushOpts.SetUpstream = true
	pushOpts.SubmoduleMode = remotesync.SubmodulePushCheck
	pushOpts.SubmodulePusher = remotesync.SubmodulePusherFunc(func(_ context.Context, in remotesync.SubmodulePushInput) ([]string, error) {
		subModeSeen = in.Mode
		return []string{"sub1"}, nil
	})
	pRes, err := remotesync.Push(ctx, tgt, pushOpts)
	if err != nil {
		t.Fatalf("Push(NoVerifyHook+SetUpstream): %v", err)
	}
	if subModeSeen != settings.SubmodulePushCheck || !slices.Equal(pRes.SubmodulePaths, []string{"sub1"}) {
		t.Fatalf("unexpected submodule push phase: mode=%v paths=%v", subModeSeen, pRes.SubmodulePaths)
	}
	if len(pRes.ProposedTracking) != 1 || !pRes.ProposedTracking[0].Applied || pRes.ProposedTracking[0].Branch != "main" || pRes.ProposedTracking[0].Remote != "origin" {
		t.Fatalf("unexpected Push ProposedTracking(Applied=true): %+v", pRes.ProposedTracking)
	}
	remMain, err := remoteFix.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || remMain.TargetID() != c1.ID() {
		t.Fatalf("remote refs/heads/main = (%v, %v), want %s", remMain, err, c1.ID())
	}
	trSnap, err := local.cfg.ResolveBranchTracking(ctx)
	if err != nil || trSnap.BranchRemote["main"] != "origin" || !slices.Equal(trSnap.BranchMerge["main"], []reference.Name{reference.MustNewName("refs/heads/main")}) {
		t.Fatalf("expected branch.main upstream persisted, got snap=%+v err=%v", trSnap, err)
	}

	// 3. Single `ListRefs` call when PrePush + SubmodulePusher are active, and multi-pushurl continuation on error!
	remoteFix2 := newMemRepoFixture(t)
	countingPeer := &listCountingPushPeer{Peer: remoteFix2.localPeer(t)}
	multiRem := remote.Default()
	multiRem.Name = "multi"
	multiRem.PushURLs = []string{"https://unreachable.example/1.git", "inmem://ok"}

	multiOpts := remotesync.DefaultPushOptions()
	multiOpts.Target = remotesync.PushRemote(multiRem)
	multiOpts.PeersByURL = map[string]transport.Peer{
		"inmem://ok": countingPeer,
	}
	multiOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main:refs/heads/main", refspec.ModePush)}
	multiOpts.PrePush = remotesync.PrePushHookFunc(func(_ context.Context, _ remotesync.PrePushInput) (bool, string, error) {
		return true, "", nil
	})
	mRes, mErr := remotesync.Push(ctx, tgt, multiOpts)
	if mErr == nil {
		t.Fatalf("expected error from first unreachable pushurl while second succeeded")
	}
	if countingPeer.listCalls != 1 {
		t.Fatalf("expected exactly 1 ListRefs call on second pushurl with active PrePush hook, got %d", countingPeer.listCalls)
	}
	if got2, lErr := remoteFix2.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || got2.TargetID() != c1.ID() {
		t.Fatalf("expected second pushurl updated despite first pushurl failure, got (%v, %v) res=%+v", got2, lErr, mRes)
	}

	// 4. Partial-result ProposedTracking{Applied: false} when ConfigReader lacks ConfigStore (via push.autoSetupRemote)
	//    or when SetBranchUpstreamConfig returns an error!
	local.setRef(t, ctx, "refs/heads/new-auto", c1.ID())
	local.setSymRef(t, ctx, "HEAD", "refs/heads/new-auto")
	autoCfg := newMemSyncConfigStore()
	autoCfg.remotes["origin"] = memSyncRemoteEntry{urls: []string{"inmem://auto"}}
	autoCfg.autoSetupRemote = true
	roAutoCfg := struct{ remotesync.ConfigReader }{ConfigReader: autoCfg}
	roAutoDest := newMemRepoFixture(t)
	roAutoOpts := remotesync.DefaultPushOptions()
	roAutoOpts.Config = roAutoCfg
	roAutoOpts.Target = remotesync.PushOperand("origin")
	roAutoOpts.Peer = roAutoDest.localPeer(t)
	roAutoRes, roAutoErr := remotesync.Push(ctx, tgt, roAutoOpts)
	if !errors.Is(roAutoErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("Push(read-only ConfigReader with push.autoSetupRemote=true) = %v, want ErrCapabilityUnavailable", roAutoErr)
	}
	if len(roAutoRes.ProposedTracking) != 1 || roAutoRes.ProposedTracking[0].Applied || roAutoRes.ProposedTracking[0].Branch != "new-auto" {
		t.Fatalf("expected ProposedTracking(Applied=false) on read-only ConfigReader error, got %+v", roAutoRes.ProposedTracking)
	}

	writeErr := errors.New("push-upstream-write-failed")
	autoCfg.failSetUpstream = writeErr
	failUpDest := newMemRepoFixture(t)
	failUpPush := remotesync.DefaultPushOptions()
	failUpPush.Config = autoCfg
	failUpPush.Target = remotesync.PushOperand("origin")
	failUpPush.Peer = failUpDest.localPeer(t)
	failUpPush.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/new-auto:refs/heads/new-auto", refspec.ModePush)}
	failUpPush.SetUpstream = true
	failUpRes, failUpErr := remotesync.Push(ctx, tgt, failUpPush)
	if !errors.Is(failUpErr, writeErr) {
		t.Fatalf("Push(SetBranchUpstreamConfig failure) = %v, want %v", failUpErr, writeErr)
	}
	if len(failUpRes.ProposedTracking) != 1 || failUpRes.ProposedTracking[0].Applied || failUpRes.ProposedTracking[0].Branch != "new-auto" {
		t.Fatalf("expected ProposedTracking(Applied=false) on SetBranchUpstreamConfig error, got %+v", failUpRes.ProposedTracking)
	}

	// 5. Typed DeleteRefs []reference.Name, NoSignCert vs Transfer.Cert.Mode mutual exclusion, and custom Target.WithHeadRef!
	badSignOpts := remotesync.DefaultPushOptions()
	badSignOpts.Target = remotesync.PushOperand("origin")
	badSignOpts.NoSignCert = true
	badSignOpts.Transfer.Cert.Mode = transport.PushSignRequired
	if _, err := remotesync.Push(ctx, tgt, badSignOpts); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Push(NoSignCert + Transfer.Cert.Mode) = %v, want ErrInvalidOptions", err)
	}

	remoteFix.setRef(t, ctx, "refs/heads/obsolete", c1.ID())
	delOpts := remotesync.DefaultPushOptions()
	delOpts.Config = local.cfg
	delOpts.Target = remotesync.PushOperand("origin")
	delOpts.Peer = remoteFix.localPeer(t)
	delOpts.NoSignCert = true
	delOpts.DeleteRefs = []reference.Name{reference.MustNewName("refs/heads/obsolete")}
	if _, err := remotesync.Push(ctx, tgt, delOpts); err != nil {
		t.Fatalf("Push(DeleteRefs []reference.Name): %v", err)
	}
	if _, lErr := remoteFix.refs.Lookup(ctx, reference.MustNewName("refs/heads/obsolete")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected refs/heads/obsolete deleted on remote, got %v", lErr)
	}

	local.setRef(t, ctx, "refs/heads/wt-only", c1.ID())
	local.setSymRef(t, ctx, "worktrees/linked/HEAD", "refs/heads/wt-only")
	wtPushDest := newMemRepoFixture(t)
	wtPushOpts := remotesync.DefaultPushOptions()
	wtPushOpts.Target = remotesync.PushOperand("inmem://wt-dest")
	wtPushOpts.Peer = wtPushDest.localPeer(t)
	wtPushOpts.PushDefault = remotesync.PushDefaultCurrent
	wtPushOpts.SetUpstream = true
	wtPushRes, err := remotesync.Push(ctx, tgt.WithHeadRef(reference.MustNewName("worktrees/linked/HEAD")), wtPushOpts)
	if err != nil {
		t.Fatalf("Push(WithHeadRef + PushDefaultCurrent): %v", err)
	}
	if _, lErr := wtPushDest.refs.Lookup(ctx, reference.MustNewName("refs/heads/wt-only")); lErr != nil {
		t.Fatalf("expected refs/heads/wt-only pushed from custom HeadRef: %v", lErr)
	}
	if len(wtPushRes.ProposedTracking) != 1 || wtPushRes.ProposedTracking[0].Branch != "wt-only" {
		t.Fatalf("expected ProposedTracking for wt-only, got %+v", wtPushRes.ProposedTracking)
	}
	_ = object.SHA1
}

func TestPushCustomHeadRefExplicitHEADForceIfIncludesSetUpstreamAndPolicyEnums(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-push-compose",
		"REQ-porcelain-push-guarantee",
		"REQ-porcelain-precedence",
	)

	ctx := context.Background()
	remoteFix := newMemRepoFixture(t)
	local := newMemRepoFixture(t)

	cBase := local.writeCommit(t, ctx, map[string]string{"f.txt": "base\n"}, nil, "base\n")
	cRemote := local.writeCommit(t, ctx, map[string]string{"f.txt": "remote\n"}, []object.Commit{cBase}, "remote\n")
	cFeature := local.writeCommit(t, ctx, map[string]string{"f.txt": "feature\n"}, []object.Commit{cBase}, "feature\n")
	for _, cm := range []object.Commit{cBase, cRemote, cFeature} {
		_ = remoteFix.objs.Persist(ctx, cm)
	}
	remoteFix.setRef(t, ctx, "refs/heads/feature", cRemote.ID())

	// Root `"HEAD"` -> `refs/heads/main` (reflog does NOT include cRemote).
	// Custom `HeadRef` (`worktrees/wt1/HEAD`) -> `refs/heads/feature` (reflog DOES include cRemote).
	local.setRef(t, ctx, "refs/heads/main", cBase.ID())
	local.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	local.setRef(t, ctx, "refs/heads/feature", cFeature.ID())
	local.setRef(t, ctx, "refs/remotes/origin/feature", cRemote.ID())
	local.setSymRef(t, ctx, "worktrees/wt1/HEAD", "refs/heads/feature")
	if err := local.refs.AppendHistory(ctx, reflog.AppendRequest{
		Name:      reference.MustNewName("refs/heads/feature"),
		OldID:     cBase.ID(),
		NewID:     cRemote.ID(),
		Committer: local.committer,
		Message:   "checkout remote feature",
	}); err != nil {
		t.Fatal(err)
	}
	if err := local.refs.AppendHistory(ctx, reflog.AppendRequest{
		Name:      reference.MustNewName("refs/heads/feature"),
		OldID:     cRemote.ID(),
		NewID:     cFeature.ID(),
		Committer: local.committer,
		Message:   "rebase feature",
	}); err != nil {
		t.Fatal(err)
	}

	tgt := local.repoTarget(t)
	ao := remotesync.DefaultAddOptions()
	ao.Config = local.cfg
	ao.Name = "origin"
	ao.URL = "https://example.com/remote.git"
	if _, err := remotesync.Add(ctx, tgt, ao); err != nil {
		t.Fatal(err)
	}

	// Upfront policy enum validation BEFORE ctx.Err().
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, bad := range []remotesync.PushOptions{
		{PushDefault: remotesync.PushDefaultPolicy(99)},
		{FollowTags: remotesync.PolicyMode(99)},
		{ForceIfIncludes: remotesync.PolicyMode(99)},
		{AutoSetupRemote: remotesync.PolicyMode(99)},
		{SubmoduleMode: remotesync.SubmodulePushPolicy(99)},
	} {
		if _, err := remotesync.Push(cCtx, tgt, bad); !errors.Is(err, remotesync.ErrInvalidOptions) {
			t.Fatalf("Push(cancelled + invalid policy %+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// Pushing `+HEAD:refs/heads/feature` from custom `worktrees/wt1/HEAD` with `ForceIfIncludes: PolicyEnabled`
	// and `SetUpstream: true` resolves `srcSymTarget = "refs/heads/feature"` (NOT `refs/heads/main`)!
	pushOpts := remotesync.DefaultPushOptions()
	pushOpts.Config = local.cfg
	pushOpts.Target = remotesync.PushOperand("origin")
	pushOpts.Peer = remoteFix.localPeer(t)
	pushOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "+HEAD:refs/heads/feature", refspec.ModePush)}
	pushOpts.Leases = []remote.LeaseSpec{{Kind: remote.LeaseFromTracking}}
	pushOpts.ForceIfIncludes = remotesync.PolicyEnabled
	pushOpts.SetUpstream = true
	pushOpts.Committer = local.committer

	wtTgt := tgt.WithHeadRef(reference.MustNewName("worktrees/wt1/HEAD"))
	res, err := remotesync.Push(ctx, wtTgt, pushOpts)
	if err != nil {
		t.Fatalf("Push(custom HeadRef + HEAD:refs/heads/feature + ForceIfIncludes + SetUpstream): %v", err)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].Source != "refs/heads/feature" || res.Outcomes[0].State != remote.CandidateApplied {
		t.Fatalf("expected applied outcome with Source=refs/heads/feature, got %+v", res.Outcomes)
	}
	if len(res.ProposedTracking) != 1 || res.ProposedTracking[0].Branch != "feature" || !res.ProposedTracking[0].Applied {
		t.Fatalf("expected ProposedTracking for branch feature (not main), got %+v", res.ProposedTracking)
	}
	trSnap, err := local.cfg.ResolveBranchTracking(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if trSnap.BranchRemote["feature"] != "origin" || trSnap.BranchRemote["main"] != "" {
		t.Fatalf("expected branch.feature.remote=origin and branch.main untouched, got %+v", trSnap.BranchRemote)
	}

	// Nil SubmodulePusher fails preflight with ErrCapabilityUnavailable before dialing or listing remote refs,
	// both for explicit SubmodulePushPolicy and configured push.recurseSubmodules!
	spyPeer := &listCountingPushPeer{Peer: remoteFix.localPeer(t)}
	for _, mode := range []remotesync.SubmodulePushPolicy{
		remotesync.SubmodulePushCheck,
		remotesync.SubmodulePushOnDemand,
		remotesync.SubmodulePushOnly,
	} {
		missingSubOpts := remotesync.DefaultPushOptions()
		missingSubOpts.Config = local.cfg
		missingSubOpts.Target = remotesync.PushOperand("origin")
		missingSubOpts.Peer = spyPeer
		missingSubOpts.SubmoduleMode = mode
		if _, err := remotesync.Push(ctx, tgt, missingSubOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("Push(mode=%v, nil SubmodulePusher) = %v, want ErrCapabilityUnavailable", mode, err)
		}
	}
	cfgPushLoc := newMemRepoFixture(t)
	cCfgPush := cfgPushLoc.writeCommit(t, ctx, map[string]string{"a.txt": "1\n"}, nil, "p\n")
	cfgPushLoc.setRef(t, ctx, "refs/heads/main", cCfgPush.ID())
	cfgPushLoc.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	appendRawConfig(t, cfgPushLoc.cfgDir, "[remote \"origin\"]\n\turl = https://example.com/origin.git\n[push]\n\trecurseSubmodules = check")
	cfgSubOpts := remotesync.DefaultPushOptions()
	cfgSubOpts.Config = cfgPushLoc.cfg
	cfgSubOpts.Target = remotesync.PushOperand("origin")
	cfgSubOpts.Peer = spyPeer
	if _, err := remotesync.Push(ctx, cfgPushLoc.repoTarget(t), cfgSubOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Push(configured push.recurseSubmodules=check, nil SubmodulePusher) = %v, want ErrCapabilityUnavailable", err)
	}
	if spyPeer.listCalls != 0 {
		t.Fatalf("expected 0 remote ListRefs calls on preflight SubmodulePusher failure, got %d", spyPeer.listCalls)
	}

	// Mid-flight ctx cancellation inside PrePushHook aborts before remote mutation, and credential/program refusals unwrap intact!
	midCtx, cancelMid := context.WithCancel(ctx)
	defer cancelMid()
	cancelPushOpts := remotesync.DefaultPushOptions()
	cancelPushOpts.Config = local.cfg
	cancelPushOpts.Target = remotesync.PushOperand("origin")
	cancelPushOpts.Peer = remoteFix.localPeer(t)
	cancelPushOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "+HEAD:refs/heads/canceled-branch", refspec.ModePush)}
	cancelPushOpts.PrePush = remotesync.PrePushHookFunc(func(hCtx context.Context, _ remotesync.PrePushInput) (bool, string, error) {
		cancelMid()
		return false, "", hCtx.Err()
	})
	if _, err := remotesync.Push(midCtx, wtTgt, cancelPushOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("Push(mid-hook cancel) = %v, want context.Canceled", err)
	}
	if _, lErr := remoteFix.refs.Lookup(ctx, reference.MustNewName("refs/heads/canceled-branch")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("canceled Push mutated remote refs: %v", lErr)
	}

	credErr := &credential.SourceFailedError{Source: "cred-push", Phase: credential.PhaseGet, Reason: "denied"}
	dialCred := transport.DefaultDialOptions()
	dialCred.UserInitiated = true
	dialCred.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "https",
		Carrier: transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
			return nil, credErr
		}),
	})
	credPush := remotesync.DefaultPushOptions()
	credPush.Target = remotesync.PushOperand("https://git.example/push.git")
	credPush.Dial = dialCred
	credPush.ExplicitSpecs = []refspec.Spec{mustSpec(t, "HEAD:refs/heads/main", refspec.ModePush)}
	_, err = remotesync.Push(ctx, wtTgt, credPush)
	var gotCred *credential.SourceFailedError
	if !errors.Is(err, credential.ErrSourceFailed) || !errors.As(err, &gotCred) {
		t.Fatalf("Push(SourceFailedError) = %v, want unwrap *credential.SourceFailedError", err)
	}

	progErr := &transport.ProgramRefusedError{Program: "ssh", Reason: "blocked"}
	dialProg := transport.DefaultDialOptions()
	dialProg.UserInitiated = true
	dialProg.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "ssh",
		Carrier: transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
			return nil, progErr
		}),
	})
	progPush := remotesync.DefaultPushOptions()
	progPush.Target = remotesync.PushOperand("ssh://git.example/push.git")
	progPush.Dial = dialProg
	progPush.ExplicitSpecs = []refspec.Spec{mustSpec(t, "HEAD:refs/heads/main", refspec.ModePush)}
	_, err = remotesync.Push(ctx, wtTgt, progPush)
	var gotProg *transport.ProgramRefusedError
	if !errors.Is(err, transport.ErrProgramRefused) || !errors.As(err, &gotProg) {
		t.Fatalf("Push(ProgramRefusedError) = %v, want unwrap *transport.ProgramRefusedError", err)
	}
}
