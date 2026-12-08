package refs_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCreateBranchTrackingAndUpstreamEditing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-branch-create",
		"REQ-porcelain-branch-track",
		"REQ-porcelain-branch-upstream",
		"REQ-porcelain-branch-history",
		"REQ-porcelain-ref-management-guarantee",
	)

	rig := newRefsRig(t)
	c1 := rig.putCommit(t, map[string]string{"a.txt": "v1\n"}, nil, "init\n", 1700000100)
	c2 := rig.putCommit(t, map[string]string{"a.txt": "v2\n"}, []object.Commit{c1}, "second\n", 1700000200)
	rig.setRef(t, "refs/heads/main", c1.ID())
	rig.setRef(t, "refs/remotes/origin/main", c2.ID())

	tgt := rig.target(t)

	// Invalid branch names refused upfront.
	for _, bad := range []string{"", "-dash", "HEAD", "bad..name", "bad.lock"} {
		if _, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{Name: bad}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
			t.Fatalf("CreateBranch(%q) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// Default autoSetupMerge="true" tracks remote-tracking start branch.
	rig.cfg.autoRebase = settings.AutoRebaseRemote
	res, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:         "topic",
		StartPoint:   "origin/main",
		CreateReflog: true,
	})
	if err != nil {
		t.Fatalf("CreateBranch(topic from origin/main): %v", err)
	}
	if res.CommitID != c2.ID() || !res.Tracking.Configured || res.Tracking.Remote != "origin" || !slices.Equal(res.Tracking.MergeRefs, []string{"refs/heads/main"}) || !res.Tracking.Rebase {
		t.Fatalf("unexpected CreateBranch result: %+v", res)
	}
	if res.ProposedTracking == nil || !res.ProposedTracking.Applied || res.ProposedTracking.Branch != "topic" || res.ProposedTracking.Remote != "origin" || !slices.Equal(res.ProposedTracking.MergeRefs, []reference.Name{reference.MustNewName("refs/heads/main")}) || !res.ProposedTracking.Rebase {
		t.Fatalf("unexpected CreateBranch ProposedTracking: %+v", res.ProposedTracking)
	}
	entries, err := rig.refs.History(rig.ctx, reference.MustNewName("refs/heads/topic"))
	if err != nil || len(entries) != 1 || entries[0].Message != "branch: Created from origin/main" {
		t.Fatalf("topic reflog = (%+v, %v)", entries, err)
	}

	// Duplicate without Force is refused; Force replaces with "branch: Reset to ...".
	if _, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:       "topic",
		StartPoint: "main",
	}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("CreateBranch(duplicate without Force) = %v, want ErrPreconditionFailed", err)
	}
	resetRes, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:         "topic",
		StartPoint:   "main",
		Force:        true,
		CreateReflog: true,
	})
	if err != nil || !resetRes.Replaced || resetRes.OldCommitID != c2.ID() || resetRes.CommitID != c1.ID() {
		t.Fatalf("CreateBranch(Force) = (%+v, %v)", resetRes, err)
	}
	entries, _ = rig.refs.History(rig.ctx, reference.MustNewName("refs/heads/topic"))
	if len(entries) != 2 || entries[0].Message != "branch: Reset to main" {
		t.Fatalf("topic reset reflog = %+v", entries)
	}

	// Checked-out branch protection holds even when Force is true.
	if _, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:       "main",
		StartPoint: "origin/main",
		Force:      true,
	}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("CreateBranch(Force on checked-out main) = %v, want ErrPreconditionFailed", err)
	}

	// TrackInherit copies upstream from `topic` (`origin` / `refs/heads/main`).
	inhRes, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:       "child",
		StartPoint: "topic",
		Track:      porcrefs.TrackInherit,
	})
	if err != nil || !inhRes.Tracking.Configured || inhRes.Tracking.Remote != "origin" || !slices.Equal(inhRes.Tracking.MergeRefs, []string{"refs/heads/main"}) {
		t.Fatalf("CreateBranch(TrackInherit) = (%+v, %v)", inhRes, err)
	}

	// SetBranchUpstream & UnsetBranchUpstream without moving branch tip.
	upRes, err := porcrefs.SetBranchUpstream(rig.ctx, tgt, porcrefs.SetBranchUpstreamOptions{
		Branch:   "child",
		Upstream: "main",
	})
	if err != nil || upRes.Tracking.Remote != "." || !slices.Equal(upRes.Tracking.MergeRefs, []string{"refs/heads/main"}) {
		t.Fatalf("SetBranchUpstream = (%+v, %v)", upRes, err)
	}
	if _, err := porcrefs.UnsetBranchUpstream(rig.ctx, tgt, porcrefs.UnsetBranchUpstreamOptions{Branch: "child"}); err != nil {
		t.Fatalf("UnsetBranchUpstream: %v", err)
	}
	if _, err := porcrefs.UnsetBranchUpstream(rig.ctx, tgt, porcrefs.UnsetBranchUpstreamOptions{Branch: "child"}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("second UnsetBranchUpstream = %v, want ErrPreconditionFailed", err)
	}

	// Checked-out branch protection also holds on a store-only Target (without WorktreeSource) by inspecting HEAD.
	storesTgt, err := porcrefs.ForStores(rig.objs, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := porcrefs.CreateBranch(rig.ctx, storesTgt, porcrefs.CreateBranchOptions{
		Name:       "main",
		StartPoint: "origin/main",
		Force:      true,
	}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("CreateBranch(Force on HEAD branch via ForStores) = %v, want ErrPreconditionFailed", err)
	}
	if _, err := porcrefs.DeleteBranch(rig.ctx, storesTgt, porcrefs.DeleteBranchOptions{
		Name:  "main",
		Force: true,
	}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("DeleteBranch(Force on HEAD branch via ForStores) = %v, want ErrPreconditionFailed", err)
	}
	if _, err := porcrefs.RenameBranch(rig.ctx, storesTgt, porcrefs.TransferBranchOptions{
		Source:      "topic",
		Destination: "main",
		Force:       true,
	}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("RenameBranch(Force overwriting HEAD branch via ForStores) = %v, want ErrPreconditionFailed", err)
	}

	// Unrecognized branch.autoSetupRebase from ConfigStore must fail preflight with ErrInvalidOptions!
	rig.cfg.autoRebase = settings.AutoRebasePolicy(99)
	if _, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:       "bad-rebase-branch",
		StartPoint: "origin/main",
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CreateBranch(invalid autoSetupRebase) = %v, want ErrInvalidOptions", err)
	}
	rig.cfg.autoRebase = settings.AutoRebaseAlways
	alwaysRes, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:       "always-rebase-branch",
		StartPoint: "origin/main",
	})
	if err != nil || !alwaysRes.Tracking.Rebase {
		t.Fatalf("CreateBranch(ALWAYS autoSetupRebase) = (%+v, %v), want Rebase=true", alwaysRes, err)
	}

	// Configless Target (Config == nil): TrackDirect and TrackInherit succeed and
	// report ProposedTracking with Applied: false!
	cfglessDirect, err := porcrefs.CreateBranch(rig.ctx, storesTgt, porcrefs.CreateBranchOptions{
		Name:       "cfgless-direct",
		StartPoint: "origin/main",
		Track:      porcrefs.TrackDirect,
		AutoRebase: settings.AutoRebaseRemote,
	})
	if err != nil {
		t.Fatalf("CreateBranch(cfgless TrackDirect origin/main): %v", err)
	}
	if cfglessDirect.Tracking.Configured {
		t.Fatalf("cfgless Tracking.Configured = true, want false")
	}
	if cfglessDirect.ProposedTracking == nil || cfglessDirect.ProposedTracking.Applied ||
		cfglessDirect.ProposedTracking.Branch != "cfgless-direct" ||
		cfglessDirect.ProposedTracking.Remote != "origin" ||
		!slices.Equal(cfglessDirect.ProposedTracking.MergeRefs, []reference.Name{reference.MustNewName("refs/heads/main")}) ||
		!cfglessDirect.ProposedTracking.Rebase {
		t.Fatalf("cfgless ProposedTracking = %+v", cfglessDirect.ProposedTracking)
	}

	cfglessLocal, err := porcrefs.CreateBranch(rig.ctx, storesTgt, porcrefs.CreateBranchOptions{
		Name:       "cfgless-local",
		StartPoint: "main",
		Track:      porcrefs.TrackDirect,
	})
	if err != nil || cfglessLocal.ProposedTracking == nil || cfglessLocal.ProposedTracking.Applied || cfglessLocal.ProposedTracking.Remote != "." {
		t.Fatalf("CreateBranch(cfgless TrackDirect local) = (%+v, %v)", cfglessLocal.ProposedTracking, err)
	}

	// Configless TrackInherit without TrackingSource succeeds with nil ProposedTracking;
	// with TrackingSource it inherits upstream cleanly!
	cfglessInhNone, err := porcrefs.CreateBranch(rig.ctx, storesTgt, porcrefs.CreateBranchOptions{
		Name:       "cfgless-inh-none",
		StartPoint: "main",
		Track:      porcrefs.TrackInherit,
	})
	if err != nil || cfglessInhNone.ProposedTracking != nil {
		t.Fatalf("CreateBranch(cfgless TrackInherit no tracking) = (%+v, %v)", cfglessInhNone.ProposedTracking, err)
	}
	trSrc := revision.TrackingSourceFunc(func(branch string) (revision.BranchTracking, bool) {
		if branch == "main" {
			return revision.BranchTracking{Upstream: reference.MustNewName("refs/remotes/origin/main")}, true
		}
		return revision.BranchTracking{}, false
	})
	cfglessInh, err := porcrefs.CreateBranch(rig.ctx, storesTgt.WithTracking(trSrc), porcrefs.CreateBranchOptions{
		Name:       "cfgless-inh-up",
		StartPoint: "main",
		Track:      porcrefs.TrackInherit,
	})
	if err != nil || cfglessInh.ProposedTracking == nil || cfglessInh.ProposedTracking.Applied || cfglessInh.ProposedTracking.Remote != "origin" {
		t.Fatalf("CreateBranch(cfgless TrackInherit with TrackingSource) = (%+v, %v)", cfglessInh.ProposedTracking, err)
	}

	// SetBranchTracking failure and read-only ConfigReader failure still populate ProposedTracking{Applied: false}!
	trackWriteErr := errors.New("set-branch-tracking-failed")
	rig.cfg.failSetTracking = trackWriteErr
	failTrackRes, failTrackErr := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		Name:       "fail-track-write",
		StartPoint: "origin/main",
		Track:      porcrefs.TrackDirect,
	})
	if !errors.Is(failTrackErr, trackWriteErr) {
		t.Fatalf("CreateBranch(SetBranchTracking failure) = %v, want %v", failTrackErr, trackWriteErr)
	}
	if failTrackRes.ProposedTracking == nil || failTrackRes.ProposedTracking.Applied || failTrackRes.ProposedTracking.Branch != "fail-track-write" || failTrackRes.ProposedTracking.Remote != "origin" {
		t.Fatalf("expected ProposedTracking(Applied=false) on SetBranchTracking error, got %+v", failTrackRes.ProposedTracking)
	}

	roReaderTgt := storesTgt.WithConfig(struct{ porcrefs.ConfigReader }{ConfigReader: rig.cfg})
	roTrackRes, roTrackErr := porcrefs.CreateBranch(rig.ctx, roReaderTgt, porcrefs.CreateBranchOptions{
		Name:       "ro-cfg-track",
		StartPoint: "origin/main",
		Track:      porcrefs.TrackDirect,
	})
	if !errors.Is(roTrackErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("CreateBranch(read-only ConfigReader + TrackDirect) = %v, want ErrCapabilityUnavailable", roTrackErr)
	}
	if roTrackRes.ProposedTracking == nil || roTrackRes.ProposedTracking.Applied || roTrackRes.ProposedTracking.Branch != "ro-cfg-track" {
		t.Fatalf("expected ProposedTracking(Applied=false) on read-only ConfigReader error, got %+v", roTrackRes.ProposedTracking)
	}

	// Direct typed BranchRef, StartRef, UpstreamRef, IdentityResolver, Clock, and deterministic clockless reflog timestamp.
	rig.cfg.autoRebase = settings.AutoRebaseNever
	fixedClock := object.ClockFunc(func() time.Time {
		return time.Unix(1700009999, 0).UTC()
	})
	resolver := merge.IdentityResolverFunc(func(_ context.Context, role merge.IdentityRole) (merge.Actor, error) {
		if role != merge.IdentityReflog {
			t.Fatalf("unexpected IdentityRole: %v", role)
		}
		return merge.Actor{Name: "Resolved Actor", Email: "resolved@example.com"}, nil
	})
	typedRes, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		BranchRef:        reference.MustNewName("refs/heads/typed-branch"),
		StartRef:         reference.MustNewName("refs/remotes/origin/main"),
		CreateReflog:     true,
		IdentityResolver: resolver,
		Clock:            fixedClock,
	})
	if err != nil || typedRes.Branch != "typed-branch" || typedRes.CommitID != c2.ID() || !typedRes.Tracking.Configured || typedRes.Tracking.Remote != "origin" {
		t.Fatalf("CreateBranch(BranchRef + StartRef) = (%+v, %v)", typedRes, err)
	}
	typedLog, err := rig.refs.History(rig.ctx, reference.MustNewName("refs/heads/typed-branch"))
	if err != nil || len(typedLog) != 1 || typedLog[0].Committer.Name != "Resolved Actor" || typedLog[0].Committer.When.Seconds != 1700009999 {
		t.Fatalf("typed-branch reflog = (%+v, %v)", typedLog, err)
	}

	// Clockless fallback uses deterministic epoch+1s (`Seconds: 1`).
	if _, err := porcrefs.CreateBranch(rig.ctx, tgt, porcrefs.CreateBranchOptions{
		BranchRef:    reference.MustNewName("refs/heads/clockless"),
		StartRef:     reference.MustNewName("refs/heads/main"),
		CreateReflog: true,
	}); err != nil {
		t.Fatalf("CreateBranch(clockless): %v", err)
	}
	clocklessLog, err := rig.refs.History(rig.ctx, reference.MustNewName("refs/heads/clockless"))
	if err != nil || len(clocklessLog) != 1 || clocklessLog[0].Committer.When.Seconds != 1 {
		t.Fatalf("clockless reflog = (%+v, %v)", clocklessLog, err)
	}

	// SetBranchUpstream & UnsetBranchUpstream via typed BranchRef + UpstreamRef.
	upTyped, err := porcrefs.SetBranchUpstream(rig.ctx, tgt, porcrefs.SetBranchUpstreamOptions{
		BranchRef:   reference.MustNewName("refs/heads/typed-branch"),
		UpstreamRef: reference.MustNewName("refs/heads/main"),
	})
	if err != nil || upTyped.Tracking.Remote != "." {
		t.Fatalf("SetBranchUpstream(BranchRef + UpstreamRef) = (%+v, %v)", upTyped, err)
	}
	if _, err := porcrefs.UnsetBranchUpstream(rig.ctx, tgt, porcrefs.UnsetBranchUpstreamOptions{
		BranchRef: reference.MustNewName("refs/heads/typed-branch"),
	}); err != nil {
		t.Fatalf("UnsetBranchUpstream(BranchRef): %v", err)
	}

	// Mutual exclusion and typed-nil hook validation.
	badWhen := object.RecordedTime{Seconds: 0}
	for _, bad := range []porcrefs.CreateBranchOptions{
		{Name: "a", BranchRef: reference.MustNewName("refs/heads/a")},
		{BranchRef: reference.MustNewName("refs/tags/not-a-branch")},
		{Name: "a", StartPoint: "main", StartRef: reference.MustNewName("refs/heads/main")},
		{Name: "a", StartRef: reference.MustNewName("refs/heads/main"), StartCommitID: c1.ID()},
		{Name: "a", Clock: object.ClockFunc(nil)},
		{Name: "a", IdentityResolver: merge.IdentityResolverFunc(nil)},
		{Name: "a", Committer: &merge.Actor{Name: "Bad", Email: "b@x", When: &badWhen}},
	} {
		if _, err := porcrefs.CreateBranch(rig.ctx, tgt, bad); !errors.Is(err, porcrefs.ErrInvalidOptions) {
			t.Fatalf("CreateBranch(%+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}
	if _, err := porcrefs.SetBranchUpstream(rig.ctx, tgt, porcrefs.SetBranchUpstreamOptions{
		Branch:    "main",
		BranchRef: reference.MustNewName("refs/heads/main"),
		Upstream:  "origin/main",
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("SetBranchUpstream(Branch + BranchRef) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.SetBranchUpstream(rig.ctx, tgt, porcrefs.SetBranchUpstreamOptions{
		Branch:      "main",
		Upstream:    "origin/main",
		UpstreamRef: reference.MustNewName("refs/remotes/origin/main"),
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("SetBranchUpstream(Upstream + UpstreamRef) = %v, want ErrInvalidOptions", err)
	}

	// Static option validation runs BEFORE canceled ctx and BEFORE IdentityResolver.
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	spyCalls := 0
	spyResolver := merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
		spyCalls++
		return merge.Actor{Name: "Spy", Email: "spy@example.com"}, nil
	})
	sha256ID, _ := object.ParseID(object.SHA256, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	nullSHA1 := reference.NullID(object.SHA1)

	for _, bad := range []porcrefs.CreateBranchOptions{
		{Name: "-bad", IdentityResolver: spyResolver},
		{Name: "a", StartPoint: "main", StartRef: reference.MustNewName("refs/heads/main"), IdentityResolver: spyResolver},
		{Name: "a", StartCommitID: nullSHA1, IdentityResolver: spyResolver},
		{Name: "a", Track: porcrefs.TrackMode(99), IdentityResolver: spyResolver},
		{Name: "a", IdentityResolver: merge.IdentityResolverFunc(nil)},
	} {
		if _, err := porcrefs.CreateBranch(canceledCtx, tgt, bad); !errors.Is(err, porcrefs.ErrInvalidOptions) {
			t.Fatalf("CreateBranch(canceled, %+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}
	if _, err := porcrefs.CreateBranch(canceledCtx, tgt, porcrefs.CreateBranchOptions{
		Name:             "a",
		StartCommitID:    sha256ID,
		IdentityResolver: spyResolver,
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("CreateBranch(canceled, SHA256 StartCommitID) = %v, want ErrFormatMismatch", err)
	}
	if _, err := porcrefs.SetBranchUpstream(canceledCtx, tgt, porcrefs.SetBranchUpstreamOptions{
		Branch:   "-bad",
		Upstream: "origin/main",
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("SetBranchUpstream(canceled, -bad) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.UnsetBranchUpstream(canceledCtx, tgt, porcrefs.UnsetBranchUpstreamOptions{
		Branch: "-bad",
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("UnsetBranchUpstream(canceled, -bad) = %v, want ErrInvalidOptions", err)
	}
	if spyCalls != 0 {
		t.Fatalf("IdentityResolver called %d times on static invalid options, want 0", spyCalls)
	}
}
