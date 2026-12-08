package worktree_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	porcwt "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestSwitchResolveCreateGuessOrphanAndPreviousBranch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-switch-resolve",
		"REQ-porcelain-switch-guess",
		"REQ-porcelain-switch-create",
		"REQ-porcelain-switch-order",
		"REQ-porcelain-switch-history",
		"REQ-porcelain-switch-options",
		"REQ-porcelain-switch-orphan-selection",
		"REQ-porcelain-switch-result",
		"REQ-porcelain-switch-guarantee",
		"REQ-porcelain-no-implicit",
		"REQ-porcelain-live",
	)

	rig := newWTRig(t)
	c1 := rig.seedMainAt(t, map[string]string{"f.txt": "one\n", "keep.txt": "base\n"}, "c1\n", 1700000100)
	c2 := rig.putCommit(t, map[string]string{"f.txt": "two\n", "keep.txt": "base\n"}, []object.Commit{c1}, "c2\n", 1700000200)
	rig.setRef(t, "refs/remotes/origin/topic", c2.ID())

	// Add a second remote to exercise ambiguous guess vs defaultRemote disambiguation.
	rig.cfg.remotePrefixByName["upstream"] = "refs/remotes/upstream/"
	rig.setRef(t, "refs/remotes/upstream/topic", c1.ID())
	tgt := rig.target(t)

	// 1. Already on branch (`SwitchOutcomeAlreadyOnBranch`).
	sameRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{Target: porcwt.SwitchTo("main")})
	if err != nil || sameRes.Outcome != porcwt.SwitchOutcomeAlreadyOnBranch {
		t.Fatalf("Switch(same branch) = (%+v, %v)", sameRes, err)
	}

	// 2. Non-branch revision in SwitchBranchMode requires SwitchDetach, whereas SwitchCheckoutMode detaches implicitly (`REQ-porcelain-switch-resolve`).
	if _, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Mode:   porcwt.SwitchBranchMode,
		Target: porcwt.SwitchTo(c2.ID().String()),
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Switch(SwitchBranchMode, commit without SwitchDetach) = %v, want ErrPreconditionFailed", err)
	}
	coDet, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Mode:   porcwt.SwitchCheckoutMode,
		Target: porcwt.SwitchTo(c2.ID().String()),
	})
	if err != nil || coDet.Outcome != porcwt.SwitchOutcomeDetached || coDet.DetachedCommitID != c2.ID() {
		t.Fatalf("Switch(SwitchCheckoutMode, commit) = (%+v, %v)", coDet, err)
	}

	// Switch back to main via `-` (`@{-1}`).
	backRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{Target: porcwt.SwitchTo("-")})
	if err != nil || backRes.Outcome != porcwt.SwitchOutcomeSwitched || backRes.NewBranch.String() != "refs/heads/main" {
		t.Fatalf("Switch('-') = (%+v, %v)", backRes, err)
	}

	// Verify reflog message `checkout: moving from ... to main` (`REQ-porcelain-switch-history`; History is newest-first).
	entries, err := rig.refs.History(rig.ctx, reference.MustNewName("HEAD"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("History(HEAD) = (%d, %v)", len(entries), err)
	}
	lastMsg := entries[0].Message
	if !strings.HasPrefix(lastMsg, "checkout: moving from ") || !strings.HasSuffix(lastMsg, " to main") {
		t.Fatalf("unexpected HEAD switch reflog message: %q", lastMsg)
	}

	// 3. Ambiguous remote-tracking guess refused without defaultRemote, succeeds with DefaultRemote="origin" (`REQ-porcelain-switch-guess`).
	if _, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{Target: porcwt.SwitchTo("topic")}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Switch(ambiguous topic) = %v, want ErrPreconditionFailed", err)
	}
	if _, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target: porcwt.SwitchTo("topic"),
		Guess:  porcwt.GuessDisabled,
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Switch(Guess=GuessDisabled topic) = %v, want ErrPreconditionFailed", err)
	}

	// Explicit GuessEnabled overrides checkout.guess=false in config (`REQ-porcelain-config`).
	rig.cfg.checkoutGuess = false
	if _, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:        porcwt.SwitchTo("topic"),
		DefaultRemote: "origin",
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Switch(checkout.guess=false with GuessDefault) = %v, want ErrPreconditionFailed", err)
	}
	guessRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:        porcwt.SwitchTo("topic"),
		Guess:         porcwt.GuessEnabled,
		DefaultRemote: "origin",
	})
	rig.cfg.checkoutGuess = true
	if err != nil || guessRes.Outcome != porcwt.SwitchOutcomeCreatedAndSwitched || guessRes.GuessedRemote != "origin" || !guessRes.Tracking.Configured {
		t.Fatalf("Switch(topic with explicit Guess=true, DefaultRemote=origin) = (%+v, %v)", guessRes, err)
	}
	if guessRes.ProposedTracking == nil || !guessRes.ProposedTracking.Applied || guessRes.ProposedTracking.Remote != "origin" {
		t.Fatalf("Switch ProposedTracking = %+v", guessRes.ProposedTracking)
	}
	if rig.readFile(t, "f.txt") != "two\n" {
		t.Fatalf("f.txt after switch = %q, want two", rig.readFile(t, "f.txt"))
	}

	// Default autoSetupMerge="true" must NOT auto-track a local branch start point ("main"),
	// whereas AutoMergeInherit / branch.autoSetupMerge=inherit copies upstream from "topic",
	// and invalid TrackDirect on non-branch ("HEAD~1") fails preflight BEFORE mutating HEAD!
	localChildRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchCreateBranch("from-local"),
		StartPoint: porcwt.StartAtRevision("main"),
	})
	if err != nil || localChildRes.Tracking.Configured {
		t.Fatalf("Switch(CreateBranch from local main) = (%+v, %v), want Tracking.Configured=false", localChildRes, err)
	}
	rig.cfg.autoMerge = settings.AutoMergeInherit
	inhChildRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchCreateBranch("inh-child"),
		StartPoint: porcwt.StartAtRevision("topic"),
	})
	rig.cfg.autoMerge = settings.AutoMergeTrue
	if err != nil || !inhChildRes.Tracking.Configured || inhChildRes.Tracking.Remote != "origin" {
		t.Fatalf("Switch(autoSetupMerge=inherit from topic) = (%+v, %v)", inhChildRes, err)
	}
	if _, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchCreateBranch("bad-track-commit"),
		StartPoint: porcwt.StartAtRevision("HEAD~1"),
		Track:      porcrefs.TrackDirect,
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Switch(TrackDirect on HEAD~1) = %v, want ErrPreconditionFailed", err)
	}
	if _, lErr := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/heads/bad-track-commit")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("failed TrackDirect preflight mutated refs/heads/bad-track-commit: %v", lErr)
	}

	// 4. CreateBranch refuses existing branch; ForceCreateBranch resets unless checked out in another worktree (`REQ-porcelain-switch-create`).
	if _, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchCreateBranch("main"),
		StartPoint: porcwt.StartAtRevision("HEAD"),
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Switch(CreateBranch existing) = %v, want ErrPreconditionFailed", err)
	}

	rig.attachments = []porcrefs.WorktreeAttachment{{
		WorktreeID:       "other-wt",
		CheckedOutBranch: reference.MustNewName("refs/heads/locked-branch"),
	}}
	rig.setRef(t, "refs/heads/locked-branch", c1.ID())
	tgtWithWT := rig.target(t)
	if _, err := porcwt.Switch(rig.ctx, tgtWithWT, porcwt.SwitchOptions{
		Target:     porcwt.SwitchForceCreateBranch("locked-branch"),
		StartPoint: porcwt.StartAtRevision("HEAD"),
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Switch(ForceCreateBranch checked-out elsewhere) = %v, want ErrPreconditionFailed", err)
	}

	// 5. Orphan branch switch: `OrphanEmptyTree` vs `OrphanFromStartPoint` (`REQ-porcelain-switch-orphan-selection`).
	orphanRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target: porcwt.SwitchOrphanBranch("fresh-orphan", porcwt.OrphanEmptyTree),
	})
	if err != nil || orphanRes.Outcome != porcwt.SwitchOutcomeUnborn {
		t.Fatalf("Switch(OrphanEmptyTree) = (%+v, %v)", orphanRes, err)
	}
	if rig.fileExists(t, "f.txt") {
		t.Fatal("f.txt should be removed on OrphanEmptyTree switch")
	}
	headVal, err := rig.refs.Lookup(rig.ctx, reference.MustNewName("HEAD"))
	if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/fresh-orphan" {
		t.Fatalf("HEAD after orphan switch = (%+v, %v)", headVal, err)
	}
	if _, err := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/heads/fresh-orphan")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("refs/heads/fresh-orphan should be unborn, got err=%v", err)
	}

	orphanStartRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchOrphanBranch("seeded-orphan", porcwt.OrphanFromStartPoint),
		StartPoint: porcwt.StartAtRevision("main"),
	})
	if err != nil || orphanStartRes.Outcome != porcwt.SwitchOutcomeUnborn || rig.readFile(t, "f.txt") != "one\n" {
		t.Fatalf("Switch(OrphanFromStartPoint) = (%+v, %v)", orphanStartRes, err)
	}

	// 6. Configless DWIM remote-tracking guess (`target.Config() == nil`):
	//    scans refs/remotes/*/*, disambiguates via DefaultRemote, and populates
	//    ProposedTracking with Applied: false!
	if _, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:       porcwt.SwitchTo("main"),
		LocalChanges: porcwt.LocalChangesDiscard,
	}); err != nil {
		t.Fatal(err)
	}
	cfglessTgt, err := porcwt.ForWorktree(rig.wt)
	if err != nil {
		t.Fatal(err)
	}
	rig.setRef(t, "refs/remotes/origin/cfgless-feat", c2.ID())
	cfglessSw, err := porcwt.Switch(rig.ctx, cfglessTgt, porcwt.SwitchOptions{
		Target: porcwt.SwitchTo("cfgless-feat"),
	})
	if err != nil || cfglessSw.Outcome != porcwt.SwitchOutcomeCreatedAndSwitched || cfglessSw.GuessedRemote != "origin" {
		t.Fatalf("Switch(cfgless DWIM single remote) = (%+v, %v)", cfglessSw, err)
	}
	if cfglessSw.Tracking.Configured || cfglessSw.ProposedTracking == nil || cfglessSw.ProposedTracking.Applied ||
		cfglessSw.ProposedTracking.Branch != "cfgless-feat" || cfglessSw.ProposedTracking.Remote != "origin" ||
		!slices.Equal(cfglessSw.ProposedTracking.MergeRefs, []reference.Name{reference.MustNewName("refs/heads/cfgless-feat")}) {
		t.Fatalf("Switch(cfgless) ProposedTracking = %+v", cfglessSw.ProposedTracking)
	}

	rig.setRef(t, "refs/remotes/origin/cfgless-ambig", c1.ID())
	rig.setRef(t, "refs/remotes/upstream/cfgless-ambig", c2.ID())
	if _, err := porcwt.Switch(rig.ctx, cfglessTgt, porcwt.SwitchOptions{
		Target: porcwt.SwitchTo("cfgless-ambig"),
	}); !errors.Is(err, porcwt.ErrPreconditionFailed) {
		t.Fatalf("Switch(cfgless ambiguous) = %v, want ErrPreconditionFailed", err)
	}
	cfglessDisambig, err := porcwt.Switch(rig.ctx, cfglessTgt, porcwt.SwitchOptions{
		Target:        porcwt.SwitchTo("cfgless-ambig"),
		DefaultRemote: "upstream",
	})
	if err != nil || cfglessDisambig.GuessedRemote != "upstream" || cfglessDisambig.ProposedTracking == nil || cfglessDisambig.ProposedTracking.Applied {
		t.Fatalf("Switch(cfgless DefaultRemote=upstream) = (%+v, %v)", cfglessDisambig, err)
	}

	// 7. Read-only ConfigReader succeeds when no tracking write is needed, and fails
	//    with ErrCapabilityUnavailable (populating ProposedTracking{Applied: false}) when
	//    tracking write is requested; SetBranchTracking error also preserves ProposedTracking{Applied: false}!
	roCfgTgt := cfglessTgt.WithConfig(struct{ porcwt.ConfigReader }{ConfigReader: rig.cfg})
	if _, err := porcwt.Switch(rig.ctx, roCfgTgt, porcwt.SwitchOptions{
		Target: porcwt.SwitchTo("main"),
	}); err != nil {
		t.Fatalf("Switch(read-only ConfigReader without tracking write): %v", err)
	}
	rig.setRef(t, "refs/remotes/origin/ro-guess", c2.ID())
	roSwRes, roSwErr := porcwt.Switch(rig.ctx, roCfgTgt, porcwt.SwitchOptions{
		Target: porcwt.SwitchTo("ro-guess"),
	})
	if !errors.Is(roSwErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("Switch(read-only ConfigReader + DWIM tracking write) = %v, want ErrCapabilityUnavailable", roSwErr)
	}
	if roSwRes.ProposedTracking == nil || roSwRes.ProposedTracking.Applied || roSwRes.ProposedTracking.Branch != "ro-guess" || roSwRes.ProposedTracking.Remote != "origin" {
		t.Fatalf("expected ProposedTracking(Applied=false) on read-only ConfigReader error, got %+v", roSwRes.ProposedTracking)
	}
	if _, lErr := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/heads/ro-guess")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected preflight ErrCapabilityUnavailable not to create refs/heads/ro-guess, got %v", lErr)
	}

	writeTrackErr := errors.New("switch-set-tracking-failed")
	rig.cfg.failSetTracking = writeTrackErr
	failSwRes, failSwErr := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target: porcwt.SwitchTo("ro-guess"),
	})
	if !errors.Is(failSwErr, writeTrackErr) {
		t.Fatalf("Switch(SetBranchTracking failure) = %v, want %v", failSwErr, writeTrackErr)
	}
	if failSwRes.ProposedTracking == nil || failSwRes.ProposedTracking.Applied || failSwRes.ProposedTracking.Branch != "ro-guess" || failSwRes.ProposedTracking.Remote != "origin" {
		t.Fatalf("expected ProposedTracking(Applied=false) on SetBranchTracking error, got %+v", failSwRes.ProposedTracking)
	}
}

func TestSwitchMergeLocalChangesAndDiscardAndOptionValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-switch-merge-selection",
		"REQ-porcelain-switch-merge-stop",
		"REQ-porcelain-switch-options",
		"REQ-porcelain-outcomes",
		"REQ-porcelain-precedence",
	)

	rig := newWTRig(t)
	c1 := rig.seedMainAt(t, map[string]string{"conflict.txt": "line1\n", "other.txt": "v1\n"}, "c1\n", 1700000100)
	c2 := rig.putCommit(t, map[string]string{"conflict.txt": "branch-line\n", "other.txt": "v2\n"}, []object.Commit{c1}, "c2\n", 1700000200)
	rig.setRef(t, "refs/heads/dest", c2.ID())
	tgt := rig.target(t)

	// Invalid option combinations must fail with ErrInvalidOptions (`REQ-porcelain-switch-merge-selection`).
	if !(porcwt.SwitchTarget{}).IsZero() || porcwt.SwitchTo("dest").IsZero() || !(porcwt.SwitchStartPoint{}).IsZero() || porcwt.StartAtRevision("main").IsZero() {
		t.Fatal("unexpected SwitchTarget/SwitchStartPoint IsZero behavior")
	}
	badCases := []porcwt.SwitchOptions{
		{Target: porcwt.SwitchTo("dest"), LocalChanges: porcwt.LocalChangePolicy(99)},
		{Target: porcwt.SwitchTo("")},
		{Target: porcwt.SwitchDetach(), Track: porcrefs.TrackDirect},
		{Mode: porcwt.SwitchMode(99), Target: porcwt.SwitchTo("dest")},
		{Target: porcwt.SwitchOrphanBranch("o", porcwt.OrphanTreeMode(99))},
		{Guess: porcwt.GuessMode(99), Target: porcwt.SwitchTo("dest")},
		{RecurseSubmodules: porcwt.SubmoduleRecurseMode(99), Target: porcwt.SwitchTo("dest")},
		{Target: porcwt.SwitchToBranch(reference.MustNewName("refs/tags/not-branch"))},
		{Target: porcwt.SwitchTo("dest"), StartPoint: porcwt.StartAtRevision("main")},
		{Target: porcwt.SwitchToBranch(reference.MustNewName("refs/heads/dest")), StartPoint: porcwt.StartAtRef(reference.MustNewName("refs/heads/main"))},
		{Target: porcwt.SwitchCreateBranch("a"), StartPoint: porcwt.StartAtRevision("")},
		{Target: porcwt.SwitchCreateBranch("a"), StartPoint: porcwt.StartAtRef(reference.Name{})},
		{Target: porcwt.SwitchCreateBranch("a"), StartPoint: porcwt.StartAtCommit(object.ID{})},
		{Target: porcwt.SwitchTo("dest"), Clock: object.ClockFunc(nil)},
		{Target: porcwt.SwitchTo("dest"), IdentityResolver: merge.IdentityResolverFunc(nil)},
		{},
	}
	for i, tc := range badCases {
		if _, err := porcwt.Switch(rig.ctx, tgt, tc); !errors.Is(err, porcwt.ErrInvalidOptions) {
			t.Fatalf("case %d: Switch(%+v) = %v, want ErrInvalidOptions", i, tc, err)
		}
	}

	// Conflicting local modification on conflict.txt:
	rig.writeFile(t, "conflict.txt", "local-dirty-line\n")

	// Ordinary switch refuses; LocalChangesMerge falls back to autostash and returns a structured stopped result (`REQ-porcelain-switch-merge-stop`)!
	var events []porcwt.Event
	stopRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:       porcwt.SwitchTo("dest"),
		LocalChanges: porcwt.LocalChangesMerge,
		Events: porcwt.EventSinkFunc(func(_ context.Context, ev porcwt.Event) {
			events = append(events, ev)
		}),
	})
	if err != nil {
		t.Fatalf("Switch(LocalChangesMerge conflict) returned error %v, want structured stopped result", err)
	}
	if !stopRes.Stopped || stopRes.Outcome != porcwt.SwitchOutcomeStoppedAutostashConflict {
		t.Fatalf("Switch(LocalChangesMerge conflict) = %+v, want StoppedAutostashConflict", stopRes)
	}
	if !stopRes.AutostashID.IsSet() || !stopRes.HasAutostashStackEntry || !slices.Contains(stopRes.ConflictedPaths, "conflict.txt") {
		t.Fatalf("stopped result missing autostash or conflicted paths: %+v", stopRes)
	}
	if len(events) == 0 {
		t.Fatal("expected events on EventSink")
	}

	// Verify `refs/stash` reflog message `autostash while switching to 'dest'` (`REQ-porcelain-switch-merge-stop`).
	stashLogs, err := rig.refs.History(rig.ctx, reference.MustNewName("refs/stash"))
	if err != nil || len(stashLogs) == 0 {
		t.Fatalf("History(refs/stash) = (%d, %v)", len(stashLogs), err)
	}
	if stashLogs[0].Message != "autostash while switching to 'dest'" {
		t.Fatalf("refs/stash message = %q, want %q", stashLogs[0].Message, "autostash while switching to 'dest'")
	}

	// LocalChangesDiscard (`-f`) switches back cleanly, overwriting conflicts (`REQ-porcelain-switch-options`).
	forceRes, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:       porcwt.SwitchTo("main"),
		LocalChanges: porcwt.LocalChangesDiscard,
	})
	if err != nil || forceRes.Outcome != porcwt.SwitchOutcomeSwitched || rig.readFile(t, "conflict.txt") != "line1\n" {
		t.Fatalf("Switch(LocalChangesDiscard) = (%+v, %v)", forceRes, err)
	}

	// Typed SwitchTarget + SwitchStartPoint (`SwitchCreateBranchRef`, `SwitchToBranch`, `SwitchForceCreateBranchRef`, `SwitchOrphanBranchRef`)
	// and enum String/Valid coverage.
	if !porcwt.GuessDefault.Valid() || porcwt.GuessDefault.String() != "default" ||
		porcwt.GuessDisabled.String() != "disabled" || porcwt.GuessEnabled.String() != "enabled" ||
		porcwt.GuessMode(9).Valid() {
		t.Fatal("unexpected GuessMode Valid/String behavior")
	}
	if !porcwt.SubmoduleRecurseDefault.Valid() || porcwt.SubmoduleRecurseDefault.String() != "default" ||
		porcwt.SubmoduleRecurseFalse.String() != "false" || porcwt.SubmoduleRecurseTrue.String() != "true" ||
		porcwt.SubmoduleRecurseMode(9).Valid() {
		t.Fatal("unexpected SubmoduleRecurseMode Valid/String behavior")
	}
	if !porcwt.LocalChangesPreserve.Valid() || porcwt.LocalChangesPreserve.String() != "preserve" ||
		porcwt.LocalChangesDiscard.String() != "discard" || porcwt.LocalChangesMerge.String() != "merge" ||
		porcwt.LocalChangePolicy(9).Valid() {
		t.Fatal("unexpected LocalChangePolicy Valid/String behavior")
	}

	rig.setRef(t, "refs/remotes/origin/main", c2.ID())
	typedCreate, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchCreateBranchRef(reference.MustNewName("refs/heads/typed-sw")),
		StartPoint: porcwt.StartAtRef(reference.MustNewName("refs/remotes/origin/main")),
	})
	if err != nil || typedCreate.Outcome != porcwt.SwitchOutcomeCreatedAndSwitched || !typedCreate.Tracking.Configured || typedCreate.Tracking.Remote != "origin" {
		t.Fatalf("Switch(SwitchCreateBranchRef + StartAtRef) = (%+v, %v)", typedCreate, err)
	}
	typedExisting, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target: porcwt.SwitchToBranch(reference.MustNewName("refs/heads/main")),
	})
	if err != nil || typedExisting.Outcome != porcwt.SwitchOutcomeSwitched {
		t.Fatalf("Switch(SwitchToBranch) = (%+v, %v)", typedExisting, err)
	}
	typedForce, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchForceCreateBranchRef(reference.MustNewName("refs/heads/typed-sw")),
		StartPoint: porcwt.StartAtRef(reference.MustNewName("refs/heads/main")),
	})
	if err != nil || typedForce.Outcome != porcwt.SwitchOutcomeCreatedAndSwitched || typedForce.NewBranch.String() != "refs/heads/typed-sw" {
		t.Fatalf("Switch(SwitchForceCreateBranchRef) = (%+v, %v)", typedForce, err)
	}
	typedOrphan, err := porcwt.Switch(rig.ctx, tgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchOrphanBranchRef(reference.MustNewName("refs/heads/typed-orphan"), porcwt.OrphanFromStartPoint),
		StartPoint: porcwt.StartAtRef(reference.MustNewName("refs/heads/main")),
	})
	if err != nil || typedOrphan.Outcome != porcwt.SwitchOutcomeUnborn {
		t.Fatalf("Switch(SwitchOrphanBranchRef) = (%+v, %v)", typedOrphan, err)
	}
	// Clockless Switch records deterministic Seconds=1 on HEAD reflog.
	swLogs, err := rig.refs.History(rig.ctx, reference.MustNewName("HEAD"))
	if err != nil || len(swLogs) == 0 || swLogs[0].Committer.When.Seconds != 1 {
		t.Fatalf("clockless Switch HEAD reflog = (%+v, %v)", swLogs, err)
	}

	// Custom HeadRef worktree: explicit StartPoint matching HeadRef ("SESSION_HEAD" / "HEAD_WT")
	// and "@" / "HEAD" start-point tracking setup honor target.HeadRef()!
	sessionHead := reference.MustNewName("HEAD_WT")
	_ = reference.Apply(rig.ctx, rig.refs, reference.Update{
		Name:    reference.MustNewName("refs/heads/session-base"),
		New:     reference.SetDirect(c1.ID()),
		NoDeref: true,
	})
	_ = reference.Apply(rig.ctx, rig.refs, reference.Update{
		Name:    sessionHead,
		New:     reference.SetSymbolic(reference.MustNewName("refs/heads/session-base")),
		NoDeref: true,
	})
	wtCustomOpts := worktree.DefaultOptions()
	wtCustomOpts.HeadRef = sessionHead
	customWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, rig.objs)
	if err != nil {
		t.Fatal(err)
	}
	customIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	customWT, err := worktree.OpenWithOptions(rig.objs, rig.refs, customWS, customIdx, wtCustomOpts)
	if err != nil {
		t.Fatal(err)
	}
	customTgt, err := porcwt.ForWorktree(customWT)
	if err != nil {
		t.Fatal(err)
	}
	customTgt = customTgt.WithConfig(rig.cfg)

	swExplicitHead, err := porcwt.Switch(rig.ctx, customTgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchCreateBranch("from-explicit-wt-head"),
		StartPoint: porcwt.StartAtRevision(sessionHead.String()),
		Track:      porcrefs.TrackDirect,
	})
	if err != nil || !swExplicitHead.Tracking.Configured || swExplicitHead.Tracking.Remote != "." || len(swExplicitHead.Tracking.MergeRefs) != 1 || swExplicitHead.Tracking.MergeRefs[0] != "refs/heads/session-base" {
		t.Fatalf("Switch(StartPoint=HEAD_WT TrackDirect) = (%+v, %v)", swExplicitHead, err)
	}

	// Reset customHead back to session-base and verify "@" and "HEAD" also track session-base (not root HEAD)!
	_ = reference.Apply(rig.ctx, rig.refs, reference.Update{
		Name:    sessionHead,
		New:     reference.SetSymbolic(reference.MustNewName("refs/heads/session-base")),
		NoDeref: true,
	})
	swAtTrack, err := porcwt.Switch(rig.ctx, customTgt, porcwt.SwitchOptions{
		Target:     porcwt.SwitchCreateBranch("from-at-wt-head"),
		StartPoint: porcwt.StartAtRevision("@"),
		Track:      porcrefs.TrackDirect,
	})
	if err != nil || !swAtTrack.Tracking.Configured || swAtTrack.Tracking.MergeRefs[0] != "refs/heads/session-base" {
		t.Fatalf("Switch(StartPoint=@ TrackDirect on HEAD_WT) = (%+v, %v)", swAtTrack, err)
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
	for _, bad := range []porcwt.SwitchOptions{
		{Target: porcwt.SwitchOrphanBranch("-bad", porcwt.OrphanEmptyTree), IdentityResolver: spyResolver},
		{Target: porcwt.SwitchOrphanBranch("HEAD", porcwt.OrphanEmptyTree), IdentityResolver: spyResolver},
		{Target: porcwt.SwitchCreateBranch("-bad"), IdentityResolver: spyResolver},
		{Target: porcwt.SwitchForceCreateBranch("bad..name"), IdentityResolver: spyResolver},
		{Target: porcwt.SwitchDetach(), StartPoint: porcwt.StartAtCommit(reference.NullID(object.SHA1)), IdentityResolver: spyResolver},
	} {
		if _, err := porcwt.Switch(canceledCtx, tgt, bad); !errors.Is(err, porcwt.ErrInvalidOptions) {
			t.Fatalf("Switch(canceled, %+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}
	if _, err := porcwt.Switch(canceledCtx, tgt, porcwt.SwitchOptions{
		Target:           porcwt.SwitchDetach(),
		StartPoint:       porcwt.StartAtCommit(sha256ID),
		IdentityResolver: spyResolver,
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Switch(canceled, SHA256 StartCommitID) = %v, want ErrFormatMismatch", err)
	}
	if spyCalls != 0 {
		t.Fatalf("IdentityResolver called %d times on static invalid Switch options, want 0", spyCalls)
	}
}

func TestSwitchHonorsTargetWithIgnoreAndWithIgnoreNil(t *testing.T) {
	t.Parallel()
	rig := newWTRig(t)
	cBase := rig.seedMainAt(t, map[string]string{"tracked.txt": "1\n"}, "base\n", 1700000100)
	cNext := rig.putCommit(t, map[string]string{
		"tracked.txt":        "1\n",
		"custom-ignored.tmp": "from-branch\n",
		"base-ignored.tmp":   "from-branch\n",
	}, []object.Commit{cBase}, "next\n", 1700000200)
	rig.setRef(t, "refs/heads/next", cNext.ID())

	wtBaseIgn, err := worktree.OpenWithOptions(rig.objs, rig.refs, rig.ws, rig.idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		Ignore: worktree.IgnoreFunc(func(_ context.Context, path string, _ bool) (bool, error) {
			return path == "base-ignored.tmp", nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	baseTgt, err := porcwt.ForWorktree(wtBaseIgn)
	if err != nil {
		t.Fatal(err)
	}

	// 1. WithIgnore(nil) clears wt.Ignore() so OverwriteIgnore=true refuses to clobber untracked base-ignored.tmp!
	rig.writeFile(t, "base-ignored.tmp", "untracked-local\n")
	if _, err := porcwt.Switch(rig.ctx, baseTgt.WithIgnore(nil), porcwt.SwitchOptions{
		Target:          porcwt.SwitchTo("next"),
		OverwriteIgnore: true,
	}); !errors.Is(err, worktree.ErrCheckoutConflict) {
		t.Fatalf("Switch(WithIgnore(nil), OverwriteIgnore=true) = %v, want ErrCheckoutConflict", err)
	}
	_ = rig.ws.Remove(rig.ctx, "base-ignored.tmp")

	// 2. WithIgnore(custom) overrides wt.Ignore() so OverwriteIgnore=true overwrites untracked custom-ignored.tmp!
	rig.writeFile(t, "custom-ignored.tmp", "untracked-custom\n")
	customTgt := baseTgt.WithIgnore(worktree.IgnoreFunc(func(_ context.Context, path string, _ bool) (bool, error) {
		return path == "custom-ignored.tmp", nil
	}))
	if _, err := porcwt.Switch(rig.ctx, customTgt, porcwt.SwitchOptions{
		Target:          porcwt.SwitchTo("next"),
		OverwriteIgnore: true,
	}); err != nil {
		t.Fatalf("Switch(WithIgnore(custom), OverwriteIgnore=true): %v", err)
	}
}
