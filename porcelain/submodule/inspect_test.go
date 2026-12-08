package submodule_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/submodule"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestListStatusIgnoreHandlerAndSummary(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-list",
		"REQ-submodule-relation",
		"REQ-submodule-unsafe-scoped",
		"REQ-submodule-status",
		"REQ-submodule-status-recursive",
		"REQ-submodule-summary-inputs",
		"REQ-submodule-summary",
		"REQ-submodule-summary-commits",
		"REQ-submodule-summary-limit",
		"REQ-submodule-summary-missing",
		"REQ-submodule-inspect-readonly",
	)

	ctx := context.Background()
	root := t.TempDir()

	// Create grandchild upstream, child upstream (embedding grandchild), and parent.
	grandUp := newOnDiskRepoFixture(t, filepath.Join(root, "grand-up"), object.SHA1)
	grandC1 := writeRepoFileAndCommit(t, grandUp, "g.txt", "g1\n", "grand commit 1")

	childUp := newOnDiskRepoFixture(t, filepath.Join(root, "child-up"), object.SHA1)
	childC1 := writeRepoFileAndCommit(t, childUp, "c.txt", "c1\n", "child commit 1")
	addGrandRes, err := submodule.Add(ctx, childUp.Target, submodule.AddOptions{
		URL:  grandUp.Dir,
		Path: "nested/grand",
	})
	if err != nil {
		t.Fatalf("child Add(nested/grand): %v", err)
	}
	if addGrandRes.CommitID != grandC1.ID() {
		t.Fatalf("grand commit mismatch: got %s, want %s", addGrandRes.CommitID, grandC1.ID())
	}
	childC2 := commitStagedWorktree(t, childUp, "child commit 2 adding grand")
	childC3 := writeRepoFileAndCommit(t, childUp, "c.txt", "c3\n", "child commit 3")

	parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
	writeRepoFileAndCommit(t, parent, "README.md", "parent\n", "parent init")

	// Add childUp into parent at `libs/child`, then rewind parent's recorded gitlink to `childC2`
	// and commit so HEAD records `childC2` while child worktree is at `childC3`!
	if _, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  childUp.Dir,
		Path: "libs/child",
	}); err != nil {
		t.Fatalf("parent Add(libs/child): %v", err)
	}
	// Populate grandchild inside `parent/libs/child/nested/grand` via recursive Update --init!
	if _, err := submodule.Update(ctx, parent.Target, submodule.UpdateOptions{
		Init:         true,
		Recursive:    true,
		Declarations: submodule.SourceAuto,
	}); err != nil {
		t.Fatalf("parent Update --init --recursive: %v", err)
	}

	// Stage `childC2` in parent index and commit parent HEAD, while leaving child HEAD at `childC3`.
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{
			Path:  "libs/child",
			Mode:  object.ModeGitlink,
			ID:    childC2.ID(),
			Stage: index.StageMerged,
		},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	parentBase := commitStagedWorktree(t, parent, "record childC2")
	_ = childC1

	// Also add an undeclared gitlink and a scoped unsafe declaration in `.gitmodules` to prove
	// `REQ-submodule-list` & `REQ-submodule-unsafe-scoped` leave safe siblings usable!
	gmRaw, err := os.ReadFile(filepath.Join(parent.Dir, ".gitmodules"))
	if err != nil {
		t.Fatal(err)
	}
	unsafeSuffix := "\n[submodule \"../evil\"]\n\tpath = evil\n\turl = https://example.com/evil.git\n"
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), append(gmRaw, []byte(unsafeSuffix)...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{
			Path:  "undeclared",
			Mode:  object.ModeGitlink,
			ID:    grandC1.ID(),
			Stage: index.StageMerged,
		},
		{
			Path:  "evil",
			Mode:  object.ModeGitlink,
			ID:    grandC1.ID(),
			Stage: index.StageMerged,
		},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}

	listEntries, err := submodule.List(ctx, parent.Target, submodule.DefaultListOptions())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listEntries) != 3 {
		t.Fatalf("expected 3 list entries, got %d: %+v", len(listEntries), listEntries)
	}
	byPath := make(map[string]submodule.Entry, len(listEntries))
	for _, e := range listEntries {
		byPath[e.Path] = e
	}
	if !byPath["evil"].Declared || byPath["evil"].Safe || byPath["evil"].Relation != submodule.RelationUninitialized {
		t.Fatalf("expected evil entry to be unsafe & uninitialized, got %+v", byPath["evil"])
	}
	if !byPath["undeclared"].Undeclared() || byPath["undeclared"].Relation != submodule.RelationUninitialized {
		t.Fatalf("expected undeclared entry to be marked Undeclared, got %+v", byPath["undeclared"])
	}
	if byPath["libs/child"].Relation != submodule.RelationCheckoutMismatch || byPath["libs/child"].ActualHeadID != childC3.ID() {
		t.Fatalf("expected libs/child RelationCheckoutMismatch at childC3, got %+v", byPath["libs/child"])
	}

	// Recursive Status (`REQ-submodule-status`, `REQ-submodule-status-recursive`):
	// `libs/child` precedes `libs/child/nested/grand`, and cached mode reports RecordedID (`childC2`) while keeping RelationCheckoutMismatch!
	stOpts := submodule.DefaultStatusOptions()
	stOpts.Paths = []string{"libs/child"}
	stOpts.Recursive = true
	stOpts.Cached = true
	stRecs, err := submodule.Status(ctx, parent.Target, stOpts)
	if err != nil {
		t.Fatalf("Status(recursive, cached): %v", err)
	}
	if len(stRecs) != 2 {
		t.Fatalf("expected 2 recursive status records, got %d: %+v", len(stRecs), stRecs)
	}
	if stRecs[0].DisplayPath != "libs/child" || stRecs[0].ReportedCommitID != childC2.ID() || stRecs[0].Relation != submodule.RelationCheckoutMismatch {
		t.Fatalf("unexpected parent status record: %+v", stRecs[0])
	}
	if stRecs[1].DisplayPath != "libs/child/nested/grand" || stRecs[1].ParentPath != "libs/child" || stRecs[1].Relation != submodule.RelationRecordedMatch {
		t.Fatalf("unexpected nested status record: %+v", stRecs[1])
	}

	// Restore clean `.gitmodules` and remove `evil` + `undeclared` from index before Summary tests.
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), gmRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Worktree.RemoveEntries(ctx, []string{"evil", "undeclared"}, time.Second); err != nil {
		t.Fatal(err)
	}

	// Test NewWorktreeStatusHandler with `ignore = none`, `ignore = dirty`, and `ignore = all`.
	untrackedFile := filepath.Join(parent.Dir, "libs", "child", "untracked.tmp")
	if err := os.WriteFile(untrackedFile, []byte("scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	handler := submodule.NewWorktreeStatusHandler(parent.Target, submodule.DefaultListOptions())
	wtSt, err := handler.InspectSubmodule(ctx, "libs/child", childC2.ID())
	if err != nil {
		t.Fatalf("InspectSubmodule(none): %v", err)
	}
	if !wtSt.NewCommits || !wtSt.UntrackedContent {
		t.Fatalf("expected NewCommits & UntrackedContent under ignore=none, got %+v", wtSt)
	}

	gmDirty := string(gmRaw) + "\tignore = dirty\n"
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), []byte(gmDirty), 0o644); err != nil {
		t.Fatal(err)
	}
	wtDirty, err := handler.InspectSubmodule(ctx, "libs/child", childC2.ID())
	if err != nil {
		t.Fatalf("InspectSubmodule(dirty): %v", err)
	}
	if !wtDirty.NewCommits || wtDirty.ModifiedContent || wtDirty.UntrackedContent {
		t.Fatalf("expected NewCommits=true and file dirtiness suppressed under ignore=dirty, got %+v", wtDirty)
	}

	gmAll := string(gmRaw) + "\tignore = all\n"
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), []byte(gmAll), 0o644); err != nil {
		t.Fatal(err)
	}
	wtAll, err := handler.InspectSubmodule(ctx, "libs/child", childC2.ID())
	if err != nil {
		t.Fatalf("InspectSubmodule(all): %v", err)
	}
	if wtAll.NewCommits || wtAll.ModifiedContent || wtAll.UntrackedContent {
		t.Fatalf("expected all flags suppressed under ignore=all, got %+v", wtAll)
	}
	if err := os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), gmRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(untrackedFile)

	// Summary option validation (`REQ-submodule-summary-inputs`):
	if _, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{Files: true, Cached: true}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Summary(Files+Cached) = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{Files: true, Commit: parentBase}); !errors.Is(err, rulesub.ErrLifecycleRefused) {
		t.Fatalf("Summary(Files+Commit) = %v, want ErrLifecycleRefused", err)
	}

	// Zero-value SummaryOptions (`Limit == 0`) returns no records (`REQ-submodule-summary-limit`).
	zeroRecs, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{})
	if err != nil || len(zeroRecs) != 0 {
		t.Fatalf("Summary(Limit=0) = (%v, %v), want empty", zeroRecs, err)
	}

	// Live summary from HEAD (`childC2`) to child worktree (`childC3`) (`REQ-submodule-summary`, `REQ-submodule-summary-commits`).
	sumRecs, err := submodule.Summary(ctx, parent.Target, submodule.DefaultSummaryOptions())
	if err != nil {
		t.Fatalf("Summary(default): %v", err)
	}
	if len(sumRecs) != 1 {
		t.Fatalf("expected 1 summary record, got %+v", sumRecs)
	}
	if sumRecs[0].Path != "libs/child" || sumRecs[0].Status != submodule.SummaryModified ||
		!sumRecs[0].HasTotalCount || sumRecs[0].TotalCommits != 1 ||
		len(sumRecs[0].Commits) != 1 || sumRecs[0].Commits[0].ID != childC3.ID() ||
		sumRecs[0].Commits[0].Direction != submodule.DirectionDestinationOnly {
		t.Fatalf("unexpected Summary record: %+v", sumRecs[0])
	}

	// Files mode (`Files: true`, `Limit: -1`) compares index gitlink (`childC2`) to child worktree (`childC3`).
	filesSum, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{Files: true, Limit: -1})
	if err != nil || len(filesSum) != 1 || filesSum[0].SourceID != childC2.ID() || filesSum[0].DestID != childC3.ID() {
		t.Fatalf("unexpected Summary(Files=true): (%+v, %v)", filesSum, err)
	}

	// Stage `childC1` behind HEAD (`childC2`) and verify `DirectionSourceOnly` (`<`)!
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "libs/child", Mode: object.ModeGitlink, ID: childC1.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	backSum, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{Cached: true, Limit: -1})
	if err != nil {
		t.Fatalf("Summary(cached behind): %v", err)
	}
	if len(backSum) != 1 || len(backSum[0].Commits) != 1 ||
		backSum[0].Commits[0].ID != childC2.ID() || backSum[0].Commits[0].Direction != submodule.DirectionSourceOnly {
		t.Fatalf("expected DirectionSourceOnly at childC2, got %+v", backSum)
	}

	// Missing commit warning (`REQ-submodule-summary-missing`): stage an unreachable commit ID in cached mode.
	missingID, err := object.ParseID(object.SHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "libs/child", Mode: object.ModeGitlink, ID: missingID, Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	cachedSum, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{Cached: true, Limit: -1})
	if err != nil {
		t.Fatalf("Summary(cached missing): %v", err)
	}
	if len(cachedSum) != 1 || cachedSum[0].Warning == nil || !cachedSum[0].Warning.MissingDestination || cachedSum[0].HasTotalCount {
		t.Fatalf("expected missing destination warning without count, got %+v", cachedSum)
	}

	// Conflicted index stages produce `SummaryConflicted` with stages preserved (`REQ-submodule-summary-commits`).
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "libs/child", Mode: object.ModeGitlink, ID: childC1.ID(), Stage: index.StageOurs},
		{Path: "libs/child", Mode: object.ModeGitlink, ID: childC3.ID(), Stage: index.StageTheirs},
	}, worktree.DirectSetOptions{ReplaceDirectoryFile: true, LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	confSum, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{Cached: true, Limit: -1})
	if err != nil || len(confSum) != 1 || confSum[0].Status != submodule.SummaryConflicted || len(confSum[0].Stages) != 2 {
		t.Fatalf("expected SummaryConflicted with 2 stages, got (%+v, %v)", confSum, err)
	}

	// Deleted gitlink carries NO count, NO commits, and NO missing-commit warning (`REQ-submodule-summary-commits`, `REQ-submodule-summary-missing`).
	if _, err := parent.Worktree.RemoveEntries(ctx, []string{"libs/child"}, time.Second); err != nil {
		t.Fatal(err)
	}
	delSum, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{Cached: true, Limit: -1})
	if err != nil {
		t.Fatalf("Summary(deleted): %v", err)
	}
	if len(delSum) != 1 || delSum[0].Status != submodule.SummaryDeleted || delSum[0].HasTotalCount || len(delSum[0].Commits) != 0 || delSum[0].Warning != nil {
		t.Fatalf("unexpected deleted Summary record: %+v", delSum)
	}

	// Unpopulated added gitlink is omitted (`REQ-submodule-summary`), populated added gitlink emits `SummaryAdded`,
	// and unpopulated blob->gitlink typechange in non-cached mode emits `SummaryTypeChanged` preserving `DestID`.
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "added-unpop", Mode: object.ModeGitlink, ID: missingID, Stage: index.StageMerged},
		{Path: "README.md", Mode: object.ModeGitlink, ID: missingID, Stage: index.StageMerged},
	}, worktree.DirectSetOptions{ReplaceDirectoryFile: true, LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	unpopAdded, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{
		Paths:  []string{"added-unpop"},
		Cached: true,
		Limit:  -1,
	})
	if err != nil || len(unpopAdded) != 0 {
		t.Fatalf("expected unpopulated added gitlink omitted, got (%+v, %v)", unpopAdded, err)
	}
	typeLive, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{
		Paths: []string{"README.md"},
		Limit: -1,
	})
	if err != nil || len(typeLive) != 1 || typeLive[0].Status != submodule.SummaryTypeChanged ||
		typeLive[0].DestID != missingID || typeLive[0].Warning == nil || typeLive[0].Warning.DestinationID != missingID {
		t.Fatalf("expected unpopulated blob->gitlink SummaryTypeChanged to retain DestID=%s, got (%+v, %v)", missingID, typeLive, err)
	}
	// Restore README.md in index so `submodule.Add` sees clean `.gitmodules`/index, then add a populated submodule `added-pop`!
	if _, err := parent.Worktree.RemoveEntries(ctx, []string{"added-unpop", "README.md"}, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{
		URL:  grandUp.Dir,
		Path: "added-pop",
	}); err != nil {
		t.Fatalf("Add(added-pop): %v", err)
	}
	popAdded, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{
		Paths:  []string{"added-pop"},
		Cached: true,
		Limit:  -1,
	})
	if err != nil || len(popAdded) != 1 || popAdded[0].Status != submodule.SummaryAdded || popAdded[0].DestID != grandC1.ID() ||
		!popAdded[0].HasTotalCount || popAdded[0].TotalCommits != 1 || len(popAdded[0].Commits) != 1 {
		t.Fatalf("unexpected populated SummaryAdded record: (%+v, %v)", popAdded, err)
	}

	// Under `extensions.submodulePathConfig = true`, an unpopulated uninitialized submodule (with active choice via `submodule.active`
	// and NO `submodule.<name>.gitdir` entry) reports `RelationUninitialized` in `List`/`Status` and is omitted in `Summary` without `ErrInvalidConfig`,
	// and `Summary(Cached: true)` / `Summary(Limit: 0)` ignore an unchanged sibling with an unsafe declaration (`REQ-submodule-unsafe-scoped`).
	pathCfgParent := newOnDiskRepoFixture(t, filepath.Join(root, "pathcfg-parent"), object.SHA1)
	writeRepoFileAndCommit(t, pathCfgParent, "README.md", "p\n", "p0")
	if err := pathCfgParent.CfgStore.EnableSubmodulePathConfigExtension(ctx, time.Second); err != nil {
		t.Fatal(err)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(pathCfgParent.Common, "config"))
	if err != nil {
		t.Fatal(err)
	}
	cfgBytes = append(cfgBytes, []byte("[submodule]\n\tactive = .\n")...)
	if err := os.WriteFile(filepath.Join(pathCfgParent.Common, "config"), cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	gmPathCfg := "[submodule \"uninit\"]\n\tpath = deps/uninit\n\turl = https://example.com/uninit.git\n[submodule \"../evil\"]\n\tpath = deps/evil\n\turl = https://example.com/evil.git\n"
	stageGitlinkAndGitmodules(t, pathCfgParent, "deps/uninit", grandC1.ID(), gmPathCfg)
	if _, err := pathCfgParent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "deps/evil", Mode: object.ModeGitlink, ID: grandC1.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	commitStagedWorktree(t, pathCfgParent, "commit uninit + unchanged unsafe sibling")

	pcList, err := submodule.List(ctx, pathCfgParent.Target, submodule.DefaultListOptions())
	if err != nil || len(pcList) != 2 {
		t.Fatalf("List(submodulePathConfig with uninitialized submodule) = (%+v, %v)", pcList, err)
	}
	var sawUninit bool
	for _, ent := range pcList {
		if ent.Path == "deps/uninit" {
			sawUninit = true
			if !ent.Choice.Active || ent.Relation != submodule.RelationUninitialized {
				t.Fatalf("expected active RelationUninitialized for deps/uninit, got %+v", ent)
			}
		}
	}
	if !sawUninit {
		t.Fatalf("missing deps/uninit in List: %+v", pcList)
	}
	pcStatus, err := submodule.Status(ctx, pathCfgParent.Target, submodule.StatusOptions{Paths: []string{"deps/uninit"}})
	if err != nil || len(pcStatus) != 1 || pcStatus[0].Relation != submodule.RelationUninitialized {
		t.Fatalf("Status(deps/uninit under submodulePathConfig) = (%+v, %v)", pcStatus, err)
	}
	if zeroRecs, zErr := submodule.Summary(ctx, pathCfgParent.Target, submodule.SummaryOptions{Limit: 0}); zErr != nil || len(zeroRecs) != 0 {
		t.Fatalf("Summary(Limit=0 with unsafe sibling) = (%+v, %v), want empty nil", zeroRecs, zErr)
	}
	if cachedClean, cErr := submodule.Summary(ctx, pathCfgParent.Target, submodule.SummaryOptions{Cached: true, Limit: -1}); cErr != nil || len(cachedClean) != 0 {
		t.Fatalf("Summary(Cached=true with unchanged unsafe sibling) = (%+v, %v), want empty nil", cachedClean, cErr)
	}
}

func TestSummaryLimitTruncationProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-summary-limit",
	)

	ctx := context.Background()
	root := t.TempDir()
	childUp := newOnDiskRepoFixture(t, filepath.Join(root, "child"), object.SHA1)
	c1 := writeRepoFileAndCommit(t, childUp, "f.txt", "1\n", "m1")
	_ = writeRepoFileAndCommit(t, childUp, "f.txt", "2\n", "m2")
	_ = writeRepoFileAndCommit(t, childUp, "f.txt", "3\n", "m3")
	c4 := writeRepoFileAndCommit(t, childUp, "f.txt", "4\n", "m4")

	parent := newOnDiskRepoFixture(t, filepath.Join(root, "parent"), object.SHA1)
	writeRepoFileAndCommit(t, parent, "README.md", "p\n", "p0")
	if _, err := submodule.Add(ctx, parent.Target, submodule.AddOptions{URL: childUp.Dir, Path: "sub"}); err != nil {
		t.Fatal(err)
	}
	// Commit `c1` as HEAD, then stage `c4` in index (3 first-parent commits apart: m4, m3, m2).
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "sub", Mode: object.ModeGitlink, ID: c1.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}
	commitStagedWorktree(t, parent, "sub at c1")
	if _, err := parent.Worktree.SetEntries(ctx, []index.Entry{
		{Path: "sub", Mode: object.ModeGitlink, ID: c4.ID(), Stage: index.StageMerged},
	}, worktree.DirectSetOptions{LockWaitBound: time.Second}); err != nil {
		t.Fatal(err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		lim := rapid.IntRange(-2, 5).Draw(rt, "limit")
		recs, err := submodule.Summary(ctx, parent.Target, submodule.SummaryOptions{
			Cached: true,
			Limit:  lim,
		})
		if err != nil {
			rt.Fatalf("Summary(limit=%d): %v", lim, err)
		}
		if lim == 0 {
			if len(recs) != 0 {
				rt.Fatalf("expected 0 records at Limit=0, got %d", len(recs))
			}
			return
		}
		if len(recs) != 1 || !recs[0].HasTotalCount || recs[0].TotalCommits != 3 {
			rt.Fatalf("expected untruncated TotalCommits=3, got %+v", recs)
		}
		wantLen := 3
		if lim > 0 && lim < 3 {
			wantLen = lim
		}
		if len(recs[0].Commits) != wantLen {
			rt.Fatalf("limit=%d: got %d commits, want %d", lim, len(recs[0].Commits), wantLen)
		}
	})
}
