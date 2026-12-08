package fsck_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestReferencesUnbornHistoryAndWorktreeIndexes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-roots",
		"REQ-integrity-native-empty-roots",
		"REQ-integrity-references",
		"REQ-integrity-unborn",
		"REQ-integrity-history",
		"REQ-integrity-indexes",
		"REQ-integrity-index-exemptions",
		"REQ-integrity-type-producers",
	)
	ctx := context.Background()

	env := newMemFsckEnv(t, object.SHA1)
	blobID := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, []byte("file content\n"))
	treeID := persistRawObject(t, env.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "file.txt", blobID))
	commitID := persistValidCommit(t, env.objs, object.SHA1, treeID, nil, "c1\n")

	// 1. Unborn HEAD (`REQ-integrity-unborn` & `REQ-integrity-native-empty-roots`)
	setSymRef(t, env.refs, "HEAD", "refs/heads/unborn")
	opts := fsck.DefaultOptions()
	opts.ReportUnreachable = true
	unbornRep, err := fsck.Check(ctx, env.parts(), opts)
	if err != nil {
		t.Fatalf("unborn Check error: %v", err)
	}
	if !unbornRep.Clean() || len(unbornRep.UnbornRefs) != 1 || unbornRep.UnbornRefs[0].RefName != "HEAD" {
		t.Fatalf("unborn HEAD must be Clean observation: Clean=%v UnbornRefs=%+v Findings=%+v", unbornRep.Clean(), unbornRep.UnbornRefs, unbornRep.Findings)
	}
	if !unbornRep.NoDefaultRefsNotice || len(unbornRep.Unreachable) != 0 || len(unbornRep.Dangling) != 1 {
		t.Fatalf("LikeGitEmptyRoots must set NoDefaultRefsNotice, suppress Unreachable, and keep Dangling: %+v", unbornRep)
	}

	// 2. Branch pointing to non-commit, direct ref pointing to missing object, and physical ref/reflog checks (`REQ-integrity-references`, `REQ-integrity-history`).
	refDir := t.TempDir()
	refOpts := reffiles.DefaultOptions()
	refOpts.RepoDir = refDir
	refOpts.IgnorePath = func(rel string, _ bool) bool { return refpolicy.IsGitDirMetadataPath(rel) }
	fsRefs, err := reffiles.Open(ctx, refDir, object.SHA1, refOpts)
	if err != nil {
		t.Fatal(err)
	}

	missingOID, _ := object.ParseID(object.SHA1, "9999999999999999999999999999999999999999")
	missingLogOID, _ := object.ParseID(object.SHA1, "8888888888888888888888888888888888888888")
	nullOID, _ := object.SHA1.NullID()

	setDirectRef(t, fsRefs, "refs/heads/main", commitID)
	setDirectRef(t, fsRefs, "refs/heads/not-a-commit", blobID)
	setDirectRef(t, fsRefs, "refs/tags/missing-target", missingOID)
	// Detached HEAD pointing to a tree (`REQ-integrity-references` HEAD commit-type check).
	setDirectRef(t, fsRefs, "HEAD", treeID)

	//Loose ref without trailing newline (`refMissingNewline`).
	if err := os.MkdirAll(filepath.Join(refDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refDir, "refs", "heads", "no-nl"), []byte(commitID.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// Reflog: null OldID sentinel (admitted!), valid NewID, and missing NewID, plus a corrupt reflog file!
	if err := fsRefs.AppendHistory(ctx, reflog.AppendRequest{
		Name:      reference.MustNewName("refs/heads/main"),
		OldID:     nullOID,
		NewID:     commitID,
		Committer: object.Identity{Name: "Ada", Email: "ada@example.com", When: object.RecordedTime{Seconds: 1700000010}},
		Message:   "branch: Created",
	}); err != nil {
		t.Fatal(err)
	}
	if err := fsRefs.AppendHistory(ctx, reflog.AppendRequest{
		Name:      reference.MustNewName("refs/heads/main"),
		OldID:     commitID,
		NewID:     missingLogOID,
		Committer: object.Identity{Name: "Ada", Email: "ada@example.com", When: object.RecordedTime{Seconds: 1700000020}},
		Message:   "commit: lost",
	}); err != nil {
		t.Fatal(err)
	}
	setDirectRef(t, fsRefs, "refs/heads/corrupt-log", commitID)
	if err := os.MkdirAll(filepath.Join(refDir, "logs", "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refDir, "logs", "refs", "heads", "corrupt-log"), []byte("not-a-valid-reflog-line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Indexes: main index with gitlink + intent-to-add exemptions + cache-tree non-tree + REUC missing blob,
	//    plus an UNAVAILABLE linked worktree (`Reachable: false`) with a corrupt DIRC index file (`REQ-integrity-indexes`, `REQ-integrity-index-exemptions`).
	mainIdxStore, storeErr := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr != nil {
		t.Fatalf("idxmem.New: %v", storeErr)
	}
	submodCommit, _ := object.ParseID(object.SHA1, "7777777777777777777777777777777777777777")
	missingIdxBlob, _ := object.ParseID(object.SHA1, "6666666666666666666666666666666666666666")
	missingReucBlob, _ := object.ParseID(object.SHA1, "5555555555555555555555555555555555555555")

	idxModel := index.New(object.SHA1)
	if err := idxModel.Set(index.Entry{Path: "ok.txt", Mode: object.ModeRegular, ID: blobID}); err != nil {
		t.Fatal(err)
	}
	if err := idxModel.Set(index.Entry{Path: "sub", Mode: object.ModeGitlink, ID: submodCommit}); err != nil {
		t.Fatal(err)
	}
	if err := idxModel.Set(index.Entry{
		Path:  "ita.txt",
		Mode:  object.ModeRegular,
		ID:    object.SHA1.EmptyBlobID(), // intentionally unheld in env.objs!
		Flags: index.Flags{IntentToAdd: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := idxModel.Set(index.Entry{Path: "wrong-kind.txt", Mode: object.ModeRegular, ID: treeID}); err != nil {
		t.Fatal(err)
	}
	if err := idxModel.Set(index.Entry{Path: "missing.txt", Mode: object.ModeRegular, ID: missingIdxBlob}); err != nil {
		t.Fatal(err)
	}
	// CacheTree pointing to a blob (`non-tree in cache-tree`)
	idxModel.SetCacheTree(&index.CacheTree{EntryCount: 1, ID: blobID})
	// REUC stage pointing to a missing blob
	if err := idxModel.SetResolveUndo([]index.ResolveUndoEntry{{
		Path: "resolved.txt",
		Stages: [3]index.ResolveUndoStage{
			{Mode: object.ModeRegular, ID: missingReucBlob},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := mainIdxStore.ReplaceIndex(ctx, index.Snapshot{}, idxModel); err != nil {
		t.Fatal(err)
	}

	badIdxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badIdxDir, "index"), []byte("DIRC\x00\x00\x00\x02\x00\x00\x00\x01truncated"), 0o644); err != nil {
		t.Fatal(err)
	}
	unavailableWTIdx, err := idxfile.Open(ctx, badIdxDir, object.SHA1, idxfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unavailableWTIdx.Close() }()

	// 4. Linked worktree partitioned reference store (`reffiles.OpenPartition`): must NOT be dropped by mainStore comparison!
	wtBranchCommit := persistValidCommit(t, env.objs, object.SHA1, treeID, []object.ID{commitID}, "wt-only-commit\n")
	wtGitDir := filepath.Join(refDir, "worktrees", "wt-linked")
	if err := os.MkdirAll(filepath.Join(wtGitDir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	wtRefs, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		PrivateDir:            wtGitDir,
		SharedDir:             refDir,
		Format:                object.SHA1,
		PrivateAccessBoundary: refDir,
		PrivateNames: func(n reference.Name) bool {
			raw := n.String()
			return raw == "HEAD" || strings.HasPrefix(raw, "refs/bisect/") || strings.HasPrefix(raw, "refs/worktree/")
		},
		QualifyPrivate:   func(raw string) string { return "worktrees/wt-linked/" + raw },
		SharedUnexamined: "<common>",
		Files:            refOpts,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Detached HEAD in wt-linked pointing to wtBranchCommit (reachable ONLY via wt-linked/HEAD!).
	setDirectRef(t, wtRefs, "HEAD", wtBranchCommit)
	// Symbolic branch `refs/heads/sym-noncommit -> refs/tags/blob-tag` resolving to a blob (`CategoryInvalidRefTarget`),
	// and symbolic `refs/worktree/missing-sym -> refs/custom/unscanned` resolving to a missing OID without duplicate findings!
	setDirectRef(t, fsRefs, "refs/tags/blob-tag", blobID)
	setSymRef(t, fsRefs, "refs/heads/sym-noncommit", "refs/tags/blob-tag")

	parts := fsck.Parts{
		Format:       object.SHA1,
		LocalObjects: env.objs,
		References:   fsRefs,
		Worktrees: []fsck.WorktreeTarget{
			{ID: "", IsMain: true, References: fsRefs, Index: mainIdxStore},
			{ID: "wt-linked", IsMain: false, References: wtRefs},
			{ID: "wt-offline", IsMain: false, Index: unavailableWTIdx},
		},
	}

	fullRep, err := fsck.Check(ctx, parts, fsck.DefaultOptions())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}

	// wtBranchCommit must NOT be dangling because wt-linked's partitioned HEAD was inspected and seeded!
	for _, d := range fullRep.Dangling {
		if d.ID == wtBranchCommit {
			t.Fatalf("wtBranchCommit reachable via linked worktree HEAD was falsely reported dangling: %+v", fullRep.Dangling)
		}
	}

	// Verify refMissingNewline from reference verification
	if len(fullRep.FindingsFor(fsck.CheckRefMissingNewline)) != 1 {
		t.Fatalf("expected refMissingNewline finding, got %+v", fullRep.Findings)
	}
	// Verify non-commit branch, symbolic non-commit branch, and non-commit detached HEAD
	invRefTargets := fullRep.FindingsByCategory(fsck.CategoryInvalidRefTarget)
	if len(invRefTargets) < 3 {
		t.Fatalf("expected >= 3 CategoryInvalidRefTarget (direct branch + sym branch + detached HEAD), got %+v", invRefTargets)
	}
	// Verify corrupt reflog + missing reflog OID (and NO finding for null OldID!)
	if len(fullRep.FindingsByCategory(fsck.CategoryCorruptHistory)) != 1 {
		t.Fatalf("expected 1 CategoryCorruptHistory, got %+v", fullRep.FindingsByCategory(fsck.CategoryCorruptHistory))
	}
	histMissing := fullRep.FindingsByCategory(fsck.CategoryInvalidHistoryRef)
	if len(histMissing) != 1 || histMissing[0].ObjectID != missingLogOID {
		t.Fatalf("expected exact 1 CategoryInvalidHistoryRef for %s, got %+v", missingLogOID, histMissing)
	}
	// Verify corrupt index in unavailable worktree (`wt-offline`) was checked and reported!
	idxDmg := fullRep.FindingsByCategory(fsck.CategoryIndexDamage)
	if len(idxDmg) != 1 || idxDmg[0].View != "wt-offline" {
		t.Fatalf("expected CategoryIndexDamage on unavailable worktree wt-offline, got %+v", idxDmg)
	}
	// Verify gitlink (`submodCommit`) and IntentToAdd (`EmptyBlobID`) were NOT reported as missing!
	for _, f := range fullRep.FindingsByCategory(fsck.CategoryMissing) {
		if f.ObjectID == submodCommit || f.ObjectID == object.SHA1.EmptyBlobID() {
			t.Fatalf("exempt gitlink or IntentToAdd entry falsely reported missing: %+v", f)
		}
	}
	// Verify wrong-kind index entry & cache-tree non-tree were reported.
	wrongTypes := fullRep.FindingsByCategory(fsck.CategoryWrongTypeInLink)
	if len(wrongTypes) < 2 {
		t.Fatalf("expected wrong-type findings for index entry and cache-tree, got %+v", wrongTypes)
	}

	// 5. Corrupt packed-refs (`packedRefUnsorted`) must:
	//    - NOT abort fsck.Check operationally (`REQ-integrity-references`, `REQ-integrity-data-damage`),
	//    - record PhaseReferences == PhaseBlocked and PhaseHistory == PhaseBlocked,
	//    - still report CategoryMissing when loose `HEAD -> refs/heads/broken-loose` points to a missing OID even though main's Each failed,
	//    - NOT emit a false CategoryCorruptHistory for a packed-only branch (`refs/heads/zeta`) that has a valid reflog!
	missingViaHeadOID, _ := object.ParseID(object.SHA1, "3333333333333333333333333333333333333333")
	setDirectRef(t, fsRefs, "refs/heads/broken-loose", missingViaHeadOID)
	setSymRef(t, fsRefs, "HEAD", "refs/heads/broken-loose")
	validLogLine := "0000000000000000000000000000000000000000 " + commitID.String() + " A <a@example.com> 1700000100 +0000\tcommit: init\n"
	if err := os.MkdirAll(filepath.Join(refDir, "logs", "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refDir, "logs", "refs", "heads", "zeta"), []byte(validLogLine), 0o644); err != nil {
		t.Fatal(err)
	}
	unsortedPacked := "# pack-refs with: peeled fully-peeled sorted \n" +
		commitID.String() + " refs/heads/zeta\n" +
		commitID.String() + " refs/heads/alpha\n"
	if err := os.WriteFile(filepath.Join(refDir, "packed-refs"), []byte(unsortedPacked), 0o644); err != nil {
		t.Fatal(err)
	}
	packedRep, err := fsck.Check(ctx, parts, fsck.DefaultOptions())
	if err != nil {
		t.Fatalf("corrupt packed-refs aborted fsck.Check operationally: %v", err)
	}
	if len(packedRep.FindingsFor(fsck.CheckPackedRefUnsorted)) == 0 {
		t.Fatalf("expected CheckPackedRefUnsorted finding, got %+v", packedRep.Findings)
	}
	if len(packedRep.VerifiedDangling) != 0 {
		t.Fatalf("VerifiedDangling must stay empty when active ref roots are damaged: %+v", packedRep.VerifiedDangling)
	}
	phaseByKind := make(map[fsck.PhaseKind]fsck.PhaseStatus, len(packedRep.Phases))
	for _, ph := range packedRep.Phases {
		phaseByKind[ph.Phase] = ph.Status
	}
	if phaseByKind[fsck.PhaseReferences] != fsck.PhaseBlocked || phaseByKind[fsck.PhaseHistory] != fsck.PhaseBlocked {
		t.Fatalf("phases under corrupt packed-refs = (refs=%q, hist=%q), want both PhaseBlocked", phaseByKind[fsck.PhaseReferences], phaseByKind[fsck.PhaseHistory])
	}
	foundHeadMissing := false
	for _, f := range packedRep.FindingsByCategory(fsck.CategoryMissing) {
		if f.ObjectID == missingViaHeadOID {
			foundHeadMissing = true
			break
		}
	}
	if !foundHeadMissing {
		t.Fatalf("expected CategoryMissing for HEAD -> refs/heads/broken-loose (%s) when Each failed on packed-refs, got %+v", missingViaHeadOID, packedRep.Findings)
	}
	for _, f := range packedRep.FindingsByCategory(fsck.CategoryCorruptHistory) {
		if f.RefName == "refs/heads/zeta" {
			t.Fatalf("packed-refs corruption was falsely blamed as CategoryCorruptHistory on valid reflog refs/heads/zeta: %+v", f)
		}
	}

	// 6. Linked worktree whose private `Each` fails with reference.ErrCorrupt while `HEAD -> refs/worktree/topic`
	//    resolves via Lookup to a missing OID must still emit CategoryMissing for `worktrees/wt-scan-broken/HEAD`!
	missingWTPrivateOID, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	cleanMainDir := filepath.Join(t.TempDir(), "clean-main")
	wtPrivDir := filepath.Join(cleanMainDir, "worktrees", "wt-scan-broken")
	if err := os.MkdirAll(filepath.Join(wtPrivDir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	cleanOpts := reffiles.DefaultOptions()
	cleanOpts.RepoDir = cleanMainDir
	cleanOpts.IgnorePath = func(rel string, _ bool) bool { return refpolicy.IsGitDirMetadataPath(rel) }
	cleanMainRefs, err := reffiles.Open(ctx, cleanMainDir, object.SHA1, cleanOpts)
	if err != nil {
		t.Fatal(err)
	}
	setDirectRef(t, cleanMainRefs, "refs/heads/main", commitID)
	wtBrokenStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
		PrivateDir:            wtPrivDir,
		SharedDir:             cleanMainDir,
		Format:                object.SHA1,
		PrivateAccessBoundary: cleanMainDir,
		PrivateNames: func(n reference.Name) bool {
			raw := n.String()
			return raw == "HEAD" || strings.HasPrefix(raw, "refs/bisect/") || strings.HasPrefix(raw, "refs/worktree/")
		},
		QualifyPrivate:   func(raw string) string { return "worktrees/wt-scan-broken/" + raw },
		SharedUnexamined: "<common>",
		Files:            cleanOpts,
	})
	if err != nil {
		t.Fatal(err)
	}
	setDirectRef(t, wtBrokenStore, "refs/worktree/topic", missingWTPrivateOID)
	setSymRef(t, wtBrokenStore, "HEAD", "refs/worktree/topic")
	// Corrupt wtPrivDir's packed-refs so private Each fails before scanning refs/worktree/topic,
	// while loose Lookup("HEAD") and Lookup("refs/worktree/topic") still succeed!
	if err := os.WriteFile(filepath.Join(wtPrivDir, "packed-refs"), []byte(unsortedPacked), 0o644); err != nil {
		t.Fatal(err)
	}
	wtBrokenRep, err := fsck.Check(ctx, fsck.Parts{
		Format:       object.SHA1,
		LocalObjects: env.objs,
		References:   cleanMainRefs,
		Worktrees: []fsck.WorktreeTarget{
			{ID: "", IsMain: true, References: cleanMainRefs},
			{ID: "wt-scan-broken", IsMain: false, References: wtBrokenStore},
		},
	}, fsck.DefaultOptions())
	if err != nil {
		t.Fatalf("Check with broken linked worktree private scan failed: %v", err)
	}
	foundWTHeadMissing := false
	for _, f := range wtBrokenRep.FindingsByCategory(fsck.CategoryMissing) {
		if f.ObjectID == missingWTPrivateOID && f.View == "wt-scan-broken" {
			foundWTHeadMissing = true
			break
		}
	}
	if !foundWTHeadMissing {
		t.Fatalf("expected CategoryMissing for linked worktree HEAD -> refs/worktree/topic (%s) when private Each failed, got %+v", missingWTPrivateOID, wtBrokenRep.Findings)
	}
}

type privateNameMatcherFunc func(string) bool

func (f privateNameMatcherFunc) Match(s string) bool { return f(s) }

func TestNonPhysicalPartitionedLinkedWorktreeDoesNotDuplicateSharedFindings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newMemFsckEnv(t, object.SHA1)
	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared\n"))
	_ = env.objs.Persist(ctx, b)

	sharedMem, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	privMem, storeErr3 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("refmem.New: %v", storeErr3)
	}
	setDirectRef(t, sharedMem, "refs/heads/main", b.ID())
	// Symbolic ref targeting a non-refs/* name (`symrefTargetIsNotARef`) in sharedMem.
	if _, err := sharedMem.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/heads/alias"),
			Old:  reference.ExpectAny(),
			New:  reference.SetSymbolic(reference.MustNewName("MERGE_HEAD")),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	setSymRef(t, privMem, "HEAD", "refs/heads/main")

	linkedPart := partition.New(sharedMem, partition.Options{
		Private: privMem,
		PrivateNames: privateNameMatcherFunc(func(raw string) bool {
			return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/")
		}),
	})

	opts := fsck.DefaultOptions()
	opts.CheckMultiPackIndex = false
	opts.CheckCommitGraph = false
	opts.CheckBitmaps = false
	rep, err := fsck.Check(ctx, fsck.Parts{
		Format:       object.SHA1,
		LocalObjects: env.objs,
		References:   sharedMem,
		Worktrees: []fsck.WorktreeTarget{
			{ID: "", IsMain: true, References: sharedMem},
			{ID: "wt-mem", IsMain: false, References: linkedPart},
		},
	}, opts)
	if err != nil {
		t.Fatalf("fsck.Check(non-physical partitioned linked worktree): %v", err)
	}
	symFindings := rep.FindingsFor(fsck.CheckBadReferentName)
	if len(symFindings) != 1 || symFindings[0].RefName != "refs/heads/alias" || symFindings[0].View != "main" {
		t.Fatalf("badReferentName findings for shared refs/heads/alias = %+v, want 1 main finding (all=%+v)", symFindings, rep.Findings)
	}
}
